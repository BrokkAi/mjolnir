//go:build windows

package workerbin

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCrashFileReadsWhileOpen(t *testing.T) {
	if root := os.Getenv("MJ_TEST_CRASH_READ_ROOT"); root != "" {
		os.Args = []string{"hel.exe", "crash-file", root}
		os.Exit(Main())
	}
	root := t.TempDir()
	held, err := os.OpenFile(filepath.Join(root, "worker-crash.txt"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	sample := bytes.Repeat([]byte("x"), 5000)
	if _, err := held.Write(sample); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashFileReadsWhileOpen$")
	cmd.Env = append(os.Environ(), "MJ_TEST_CRASH_READ_ROOT="+root)
	output, err := core.RunCapturingStdout(cmd)
	if err != nil {
		t.Fatalf("read crash file: %v: %s", err, output.Stderr)
	}
	if !bytes.Equal(output.Stdout, sample[:4096]) {
		t.Fatalf("read %d bytes, want 4096", len(output.Stdout))
	}
}
