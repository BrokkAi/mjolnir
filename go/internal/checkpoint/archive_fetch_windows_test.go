package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Windows opens a keep directory by a name in another letter case than the
// stored one, and resolves it to the stored one. That is not a link, and a
// link in it is still refused.
func TestKeepListingIgnoresLetterCaseButNotLinks(t *testing.T) {
	checkout := t.TempDir()
	kept := filepath.Join(checkout, ".MJ", "Keep", "Session")
	outside := filepath.Join(checkout, "src")
	for _, directory := range []string{kept, outside} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := core.InstallDirectoryLink(outside, filepath.Join(kept, "Link")); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ path, refusal string }{
		{`.mj\keep`, ""},
		{`.mj\keep\session`, ""},
		{`.MJ\Keep\Session`, ""},
		{`.mj\keep\session\link`, "goes through a symbolic link"},
		{`.MJ\Keep\Session\Link`, "goes through a symbolic link"},
		{`SRC`, "is not in a .mj/keep directory"},
	} {
		payload, err := CreateFetchSpool()
		if err != nil {
			t.Fatal(err)
		}
		fetched, err := FetchSessionPath(filepath.Join(checkout, test.path), "", []string{checkout}, nil, FetchMode{List: true, Keep: true}, payload)
		if err == nil {
			if err := fetched.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if (err == nil) != (test.refusal == "") || err != nil && !strings.Contains(err.Error(), test.refusal) {
			t.Errorf("%s: %v", test.path, err)
		}
	}
}

func TestPrivateFetchSpoolDisappearsOnClose(t *testing.T) {
	file, err := fetchAnonymousFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := core.CheckOwnerOnlyFile(file); err != nil {
		t.Error(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file.Name()); !os.IsNotExist(err) {
		t.Fatalf("closed spool: %v", err)
	}
}
