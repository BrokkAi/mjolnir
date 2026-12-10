package checkpoint

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScratchIndexCloseRemovesIndexAndSidecars(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hel-review-index-test")
	for _, suffix := range []string{"", ".lock", ".stash.12345", ".stash.12345.lock"} {
		if err := os.WriteFile(path+suffix, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	(&scratchIndex{path: path}).close()

	for _, suffix := range []string{"", ".lock", ".stash.12345", ".stash.12345.lock"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Errorf("scratch index artifact %q remains: %v", path+suffix, err)
		}
	}
}
