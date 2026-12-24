package workerbin

import (
	"os"
	"path/filepath"
	"testing"
)

// The controller reads "absent" as leave to remove a managed checkout.
func TestWindowsDirectoryProbeFailsForAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("unsaved"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(file, "below")} {
		if err := runWindowsProbe(workerCommandWindowsProbe{root: path, mode: "directory"}); err == nil {
			t.Errorf("%s: the probe reported an answer", path)
		}
	}
}
