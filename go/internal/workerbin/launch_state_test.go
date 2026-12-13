package workerbin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLaunchStateCommandsParse(t *testing.T) {
	for _, args := range [][]string{
		{"hel", "worker", "run", "--root", "root", "--config", "boot"},
		{"hel", "worker", "run", "--root", "root", "--config", "boot", "--launch-id", "id", "--launch-revision", "1"},
		{"hel", "worker", "read-launch", "--root", "root"},
		{"hel", "worker", "publish-launch", "--root", "root", "--operation-id", "id", "--expected-revision", "0", "--expected-state", "", "--build-id", "digest", "--settings-digest", "digest"},
		{"hel", "worker", "revoke-launch", "--root", "root", "--operation-id", "id", "--expected-revision", "1", "--expected-state", "pending"},
	} {
		parsed, err := parseCli(args)
		if err != nil {
			t.Fatal(err)
		}
		if parsed == nil {
			t.Fatal("missing command")
		}
	}
	if runtime.GOOS == "windows" {
		parsed, err := parseCli([]string{"hel", "worker", "launch", "--root", "root", "--config", "boot", "--launch-id", "id", "--launch-revision", "1"})
		if err != nil {
			t.Fatal(err)
		}
		launch := parsed.command.(commandWorker).command.(workerCommandLaunch)
		if launch.launchID != "id" || launch.launchRevision != "1" {
			t.Fatalf("launch identity = %q / %q", launch.launchID, launch.launchRevision)
		}
	}
}

func TestPublishLaunchDrainsLargeInput(t *testing.T) {
	const rootKey = "MJ_TEST_PUBLISH_INPUT_ROOT"
	const digestKey = "MJ_TEST_PUBLISH_INPUT_DIGEST"
	if root, ok := os.LookupEnv(rootKey); ok {
		status := workerMain([]string{"hel", "worker", "publish-launch", "--root", root,
			"--operation-id", "worker-owner-pipe", "--expected-revision", "0", "--expected-state", "", "--build-id", "fixture", "--settings-digest", os.Getenv(digestKey)})
		if status != 0 {
			t.Fatalf("publish returned %d", status)
		}
		return
	}
	root := filepath.Join(t.TempDir(), "root")
	input := []byte(`{"session_id":"session","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{"blob":"` + strings.Repeat("x", 128*1024) + `"},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	digest := sha256.Sum256(input)
	output := runSelf(t, t.Name(), input, map[string]string{rootKey: root, digestKey: hex.EncodeToString(digest[:])})
	if output.Status != 0 || !bytes.Contains(output.Stdout, []byte("published")) {
		t.Fatalf("publish status %d, stdout %q, stderr %q", output.Status, output.Stdout, output.Stderr)
	}
	boot, err := os.ReadFile(filepath.Join(root, "worker-boot-worker-owner-pipe.json"))
	if err != nil || !bytes.Equal(boot, input) {
		t.Fatalf("boot snapshot mismatch: %v", err)
	}
}

func TestPublishLaunchRejectsTruncatedInput(t *testing.T) {
	const rootKey = "MJ_TEST_TRUNCATED_PUBLISH_ROOT"
	const digestKey = "MJ_TEST_TRUNCATED_PUBLISH_DIGEST"
	if root, ok := os.LookupEnv(rootKey); ok {
		status := workerMain([]string{"hel", "worker", "publish-launch", "--root", root,
			"--operation-id", "worker-owner-pipe", "--expected-revision", "0", "--expected-state", "", "--build-id", "fixture", "--settings-digest", os.Getenv(digestKey)})
		if status == 0 {
			t.Fatal("truncated settings were accepted")
		}
		return
	}
	root := filepath.Join(t.TempDir(), "root")
	full := []byte(`{"session_id":"session","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	digest := sha256.Sum256(full)
	output := runSelf(t, t.Name(), full[:len(full)/2], map[string]string{rootKey: root, digestKey: hex.EncodeToString(digest[:])})
	if output.Status != 0 {
		t.Fatalf("child status %d: %s", output.Status, output.Stderr)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("truncated publication touched root: %v", err)
	}
}

func TestFinishCutoverCommand(t *testing.T) {
	const rootKey = "MJ_TEST_FINISH_CUTOVER_ROOT"
	if root, ok := os.LookupEnv(rootKey); ok {
		if status := workerMain([]string{"hel", "worker", "finish-cutover", "--root", root}); status != 0 {
			t.Fatalf("finish-cutover: %d", status)
		}
		return
	}
	root := t.TempDir()
	settings := []byte(`{"session_id":"legacy"}`)
	if err := os.WriteFile(filepath.Join(root, "launch.json"), settings, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "worker-launch-state.json"), []byte(`{"revision":1,"state":"cutover"}`), 0600); err != nil {
		t.Fatal(err)
	}
	output := runSelf(t, t.Name(), nil, map[string]string{rootKey: root})
	if output.Status != 0 || !bytes.Contains(output.Stdout, []byte("published")) {
		t.Fatalf("finish status %d: %s", output.Status, output.Stderr)
	}
	got, err := os.ReadFile(filepath.Join(root, "worker-settings.json"))
	if err != nil || !bytes.Equal(got, settings) {
		t.Fatalf("settings %s: %v", got, err)
	}
}
