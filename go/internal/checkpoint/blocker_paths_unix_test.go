//go:build unix

package checkpoint

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestMoveKeepBlockerPathsVisible(t *testing.T) {
	name := "a\x1b[2Jb\r\n\t\u009b\u202e"

	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	keep, err := core.NewMoveKeep(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := moveKeepBlockers(keep)[0].Remedy; core.VisibleText(got) != got || !strings.Contains(got, strconv.Quote(dir)) {
		t.Errorf("%q", got)
	}
}
