//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsStoreCandidateVerifiesBeforeMutation(t *testing.T) {
	scratch := t.TempDir()
	store := filepath.Join(scratch, "store")
	root := filepath.Join(scratch, "root.exe")
	wrong := strings.Repeat("0", 64)
	cmd := exec.Command(workerExecutable, "worker", "windows-store", "--operation", "publish", "--store", store, "--upload", workerExecutable, "--expected-digest", wrong, "--root", root, "--sweep-root", scratch)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 77 {
		t.Fatalf("wrong digest: %s %v", output, err)
	}
	if _, err := os.Stat(store); !os.IsNotExist(err) {
		t.Fatalf("store touched on mismatch: %v", err)
	}
	digest, err := core.WorkerExecutableDigest(workerExecutable)
	if err != nil {
		t.Fatal(err)
	}
	output, err = exec.Command(workerExecutable, "worker", "windows-store", "--operation", "verify", "--expected-digest", digest).CombinedOutput()
	if err != nil {
		t.Fatalf("correct digest: %s %v", output, err)
	}
}

func TestWindowsStoreReadsRecordsAndDigest(t *testing.T) {
	root := t.TempDir()
	startup := []byte(`{"cwd":"C:\\Users\\café"}`)
	if err := os.WriteFile(filepath.Join(root, core.WorkerStartupFile), startup, 0600); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(workerExecutable, "worker", "windows-store", "--operation", "probe", "--root", root).CombinedOutput()
	if err != nil {
		t.Fatalf("probe: %s %v", output, err)
	}
	var document struct {
		Startup json.RawMessage `json:"startup"`
		Exit    json.RawMessage `json:"exit"`
		Pids    []uint32        `json:"pids"`
	}
	if err := json.Unmarshal(output, &document); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(document.Startup, startup) || string(document.Exit) != "null" || len(document.Pids) != 0 {
		t.Fatalf("probe: %s", output)
	}
	file := filepath.Join(root, "launch.json")
	data := []byte("config")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	output, err = exec.Command(workerExecutable, "worker", "windows-store", "--operation", "digest", "--root", file).CombinedOutput()
	if err != nil {
		t.Fatalf("digest: %s %v", output, err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(data))
	if strings.TrimSpace(string(output)) != want {
		t.Fatalf("digest %q, want %s", output, want)
	}
}
