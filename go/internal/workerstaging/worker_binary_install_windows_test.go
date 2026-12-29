//go:build windows

package workerstaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestProfileArchiveSpoolDeletesOnCloseBeyondMaxPath(t *testing.T) {
	component := strings.Repeat("long-directory-", 10)
	root := filepath.Join(t.TempDir(), component, component)
	t.Setenv("MJ_DATA_DIR", root)
	file, err := profileArchiveSpool()
	if err != nil {
		t.Fatal(err)
	}
	path := file.Name()
	if err := core.CheckOwnerOnlyFile(file); err != nil {
		t.Error(err)
	}
	if _, err := core.InspectSecretStaging(); err != nil {
		t.Error(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if want := core.DataLayoutAt(root).StagingDir(); filepath.Dir(path) != want {
		t.Fatalf("spool path = %q, expected a file in %q", path, want)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected spool to disappear on close, got %v", err)
	}
}
