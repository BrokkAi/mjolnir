//go:build unix

package launchfence

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestPosixLayoutProbeDistinguishesMissingAndInvalidRoots(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "worker root")
	probe := func(root string, want int) {
		t.Helper()
		command := core.NewCommandSpec("sh", []string{"-c", posixLayoutProbe, "sh", root, core.WorkerLaunchStateFile})
		output, err := (core.ProcessExecutor{}).Execute(&command)
		if err != nil || output.Status != want {
			t.Fatalf("root %q: status=%d err=%v, want %d", root, output.Status, err, want)
		}
	}
	probe(filepath.Join(root, "nested"), 1)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	probe(root, 1)
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"state":"cutover"}`), 0600); err != nil {
		t.Fatal(err)
	}
	probe(root, 0)
	file := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	probe(filepath.Join(file, "nested"), 2)
}
