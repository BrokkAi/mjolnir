//go:build windows

package workerbin

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestPrivateWriterHelper(t *testing.T) {
	if os.Getenv("MJ_PRIVATE_WRITER_HELPER") != "1" {
		return
	}
	if err := writePrivateFile(os.Getenv("MJ_PRIVATE_WRITER_PATH"), os.Getenv("MJ_PRIVATE_WRITER_SIZE"), os.Stdin); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWindowsPrivateWriterAtomicReplacement(t *testing.T) {
	dir := t.TempDir()
	for range 4 {
		dir = filepath.Join(dir, strings.Repeat("longpath", 8))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "launch.json")
	old := []byte("old config")
	if err := os.WriteFile(dest, old, 0600); err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("new config"), 10000)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(data []byte, expected int) core.ProcessOutput {
		command := exec.Command(exe, "-test.run=^TestPrivateWriterHelper$")
		command.Env = append(os.Environ(), "MJ_PRIVATE_WRITER_HELPER=1", "MJ_PRIVATE_WRITER_PATH="+dest, "MJ_PRIVATE_WRITER_SIZE="+strconv.Itoa(expected))
		output, err := core.RunWithInput(command, data)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	output := run(body, len(body))
	if !output.Status.Success() {
		t.Fatalf("replace: %s", output.Stderr)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("config: %v", err)
	}
	output = run(nil, len(body))
	if output.Status.Success() {
		t.Fatal("missing input succeeded")
	}
	got, err = os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("failed write changed config: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "launch.json" {
		t.Fatalf("temporary file remains: %v", entries)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	output = run(body, len(body))
	if !output.Status.Success() {
		t.Fatalf("initial write: %s", output.Stderr)
	}
	got, err = os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("initial config: %v", err)
	}
}
