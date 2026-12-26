package workerbin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func captureWindowsProbe(t *testing.T, command workerCommandWindowsProbe) (string, error) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "probe-stdout")
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	os.Stdout = file
	probeErr := runWindowsProbe(command)
	os.Stdout = original
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(data), probeErr
}

func TestWindowsProbeListsRecoveryMarkersAndReadsOwnership(t *testing.T) {
	workers := t.TempDir()
	root := filepath.Join(workers, "0123456789abcdef0123456789abcdef")
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "ownership.json")
	if err := os.WriteFile(marker, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "nested", "ownership.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	listed, err := captureWindowsProbe(t, workerCommandWindowsProbe{root: workers, mode: "recovery-markers"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(listed) != marker {
		t.Fatalf("markers = %q, want %q", listed, marker)
	}
	// The helper reads the files as the POSIX probe does, saying what the
	// root holds of peer.json, and leaves decoding them to the controller. A
	// peer.json that is there but cannot be read never costs the marker
	// (#3117).
	ownership, err := captureWindowsProbe(t, workerCommandWindowsProbe{root: root, mode: "ownership"})
	if err != nil || ownership != "{\"version\":1}\n\"absent\"\n" {
		t.Fatalf("ownership = %q, err = %v", ownership, err)
	}
	peer := filepath.Join(root, "peer.json")
	for _, contents := range []string{`{"session_id":"a"}`, `{"session_id":`, ""} {
		if err := os.WriteFile(peer, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		both, err := captureWindowsProbe(t, workerCommandWindowsProbe{root: root, mode: "ownership"})
		if err != nil || both != "{\"version\":1}\n\"present\"\n"+contents+"\n\"ok\"\n" {
			t.Fatalf("ownership beside peer metadata %q = %q, err = %v", contents, both, err)
		}
	}
	if err := os.Remove(peer); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(peer, 0o700); err != nil {
		t.Fatal(err)
	}
	if unreadable, err := captureWindowsProbe(t, workerCommandWindowsProbe{root: root, mode: "ownership"}); err != nil || unreadable != "{\"version\":1}\n\"unreadable\"\n" {
		t.Fatalf("ownership beside unreadable metadata = %q, err = %v", unreadable, err)
	}
}

func TestSavedClaudeScheduleSurvivesUnreadableContents(t *testing.T) {
	root := t.TempDir()
	probe := workerCommandWindowsProbe{root: root, mode: "claude-jobs"}
	if result, err := captureWindowsProbe(t, probe); err != nil || result != "absent\n" {
		t.Fatalf("no schedule: %q, %v", result, err)
	}
	path := filepath.Join(root, ".claude", "scheduled_tasks.json")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if result, err := captureWindowsProbe(t, probe); err != nil || result != "present\n" {
		t.Fatalf("incomplete schedule: %q, %v", result, err)
	}
	probe.root = filepath.Join(root, "missing")
	if result, err := captureWindowsProbe(t, probe); err == nil {
		t.Fatalf("missing workspace reported %q", result)
	}
}
