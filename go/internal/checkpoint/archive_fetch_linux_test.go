package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Every file in a fetched directory's zip has its own entry name, also where
// letter case is ignored, and a reader finds each file's exact name.
func TestAFetchedZipNamesEveryFileAndSaysItsExactName(t *testing.T) {
	digest := FetchComponentDigest("bad\xff")
	files := []string{
		"bad\xff", "bad\xfe", "bad\uFFFD", "bad", digest, strings.ToUpper(digest), "50%FF+ &", "é",
		"dir\xff/same", "dir\xff/in\xff", "dir\xfe/same", "dir\uFFFD/same",
	}
	links := map[string]string{"link": "bad\xff", "link\xff": "../\xfe\xff/é", "plain link": "bad"}
	for _, top := range []string{"work", "work\xff"} {
		root := filepath.Join(t.TempDir(), top)
		want := map[string]string{top + "/": ""}
		for _, name := range files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
				t.Fatal(err)
			}
			archiveWriteFile(t, filepath.Join(root, name), []byte(name))
			want[top+"/"+name] = name
			if dir, _, nested := strings.Cut(name, "/"); nested {
				want[top+"/"+dir+"/"] = ""
			}
		}
		for name, target := range links {
			if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			want[top+"/"+name] = target
		}
		fetched, err := FetchSessionPath(root, []string{root}, nil, FetchMode{}, fetchTestFile(t))
		if err != nil {
			t.Fatal(err)
		}
		archive := openFetchedZip(t, fetched)
		if len(archive.File) != len(want) {
			t.Errorf("%d entries, want %d", len(archive.File), len(want))
		}
		taken := map[string]string{}
		for _, entry := range archive.File {
			exact := entry.Name
			if entry.Comment != "" {
				if exact, err = core.DecodePath(entry.Comment); err != nil {
					t.Fatal(err)
				}
			}
			if other, found := taken[strings.ToLower(entry.Name)]; found {
				t.Errorf("%q and %q share the entry name %s", other, exact, entry.Name)
			}
			taken[strings.ToLower(entry.Name)] = exact
			if entry.NonUTF8 {
				t.Errorf("the entry name %q is not text", entry.Name)
			}
			content, found := want[exact]
			if !found {
				t.Errorf("no file is named %q", exact)
			} else if got := string(readFetchedZipEntry(t, archive, entry.Name)); got != content {
				t.Errorf("%q holds %q, want %q", exact, got, content)
			}
		}
	}
}
