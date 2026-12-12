package workerbin

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestTakeCrashFile(t *testing.T) {
	if root := os.Getenv("MJ_TEST_CRASH_TAKE_ROOT"); root != "" {
		os.Args = append([]string{"hel.exe", "worker", "--hel-run"}, workerstaging.TakeCrashFileArgs(root)...)
		os.Exit(Main())
	}
	root := t.TempDir()
	crash := filepath.Join(root, "worker-crash.txt")
	previous := filepath.Join(root, "worker-crash.previous.txt")
	sample := bytes.Repeat([]byte("x"), 5000)
	if err := os.WriteFile(crash, sample, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(previous, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	take := func() []byte {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestTakeCrashFile$")
		cmd.Env = append(os.Environ(), "MJ_TEST_CRASH_TAKE_ROOT="+root)
		output, err := core.RunWithInput(cmd, nil)
		if err != nil {
			t.Fatalf("take crash file: %v: %s", err, output.Stderr)
		}
		if string(output.Stderr) != "hel-run-start\n\nhel-run-exit: 0\n" {
			t.Fatalf("runner markers: %q", output.Stderr)
		}
		return output.Stdout
	}
	if output := take(); !bytes.Equal(output, sample[:4096]) {
		t.Fatalf("read %d bytes, want 4096", len(output))
	}
	if data, err := os.ReadFile(previous); err != nil || !bytes.Equal(data, sample) {
		t.Fatalf("retired crash: %d bytes: %v", len(data), err)
	}
	if _, err := os.Stat(crash); !os.IsNotExist(err) {
		t.Fatalf("crash file remains: %v", err)
	}
	if output := take(); len(output) != 0 {
		t.Fatalf("absent crash produced %q", output)
	}
	// A header-only file is deleted and keeps the earlier crash's evidence.
	if err := os.WriteFile(crash, []byte("mj-crash {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if output := take(); string(output) != "mj-crash {}\n" {
		t.Fatalf("header-only take printed %q", output)
	}
	if data, err := os.ReadFile(previous); err != nil || !bytes.Equal(data, sample) {
		t.Fatalf("header-only take replaced the evidence: %d bytes: %v", len(data), err)
	}
	if _, err := os.Stat(crash); !os.IsNotExist(err) {
		t.Fatalf("header-only crash file remains: %v", err)
	}
}
