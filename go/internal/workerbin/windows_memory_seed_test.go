package workerbin

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func init() {
	if os.Getenv("MJ_TEST_MEMORY_SEED_WORKER") == "1" {
		os.Exit(Main())
	}
}

func TestWindowsMemorySeedWorkerSubcommandStreamsAndFrames(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	content := bytes.Repeat([]byte("seed bytes\n"), 16*1024)
	for _, entry := range []struct {
		name string
		data []byte
	}{{"nested/note.md", content}, {core.ProjectMemorySeedCompleteMarker, nil}} {
		if err := writer.WriteHeader(&tar.Header{Name: entry.name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(entry.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	worker, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "profile with spaces", ".hel-memory-seed")
	run := func(operation, sequence string, input []byte, wantStatus int) {
		t.Helper()
		command := exec.Command(worker, "worker", "--hel-run", "windows-memory-seed", "--operation", operation,
			"--destination", destination, "--boot", "0123456789abcdef", "--sequence", sequence)
		command.Env = append(os.Environ(), "MJ_TEST_MEMORY_SEED_WORKER=1")
		output, err := core.RunWithInput(command, input)
		if err != nil || output.Status.ExitCode() != wantStatus {
			t.Fatalf("%s: %v %s", operation, err, output.Stderr)
		}
		if !strings.HasPrefix(string(output.Stderr), "hel-run-start\n") || !strings.HasSuffix(string(output.Stderr), fmt.Sprintf("\nhel-run-exit: %d\n", wantStatus)) {
			t.Fatalf("%s missing worker framing: %q", operation, output.Stderr)
		}
	}
	run("stage", "1", archive.Bytes(), 0)
	run("publish", "1", nil, 0)
	run("stage", "2", archive.Bytes()[:archive.Len()-512], 1)
	got, err := os.ReadFile(filepath.Join(destination, "nested", "note.md"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("published seed length %d: %v", len(got), err)
	}
}
