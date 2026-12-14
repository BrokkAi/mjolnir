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
	ownership, err := captureWindowsProbe(t, workerCommandWindowsProbe{root: root, mode: "ownership"})
	if err != nil {
		t.Fatal(err)
	}
	if ownership != `{"version":1}` {
		t.Fatalf("ownership = %q", ownership)
	}
}
