package checkpoint

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Every file in a fetched directory's zip has its own entry name, also where
// letter case is ignored. A reader finds each file's exact name and each
// link's exact target, and an unpacked link opens the file it opened before,
// also when it leads through another link or out of the directory.
func TestAFetchedZipNamesEveryFileAndSaysItsExactName(t *testing.T) {
	digest := FetchComponentDigest("bad\xff")
	files := []string{
		"bad\xff", "bad\xfe", "bad\uFFFD", "bad", digest, strings.ToUpper(digest), "50%FF+ &", "é",
		"dir\xff/same", "dir\xff/in\xff", "dir\xfe/same", "dir\uFFFD/same", "sub/mj-fetch-notes",
	}
	report := FetchComponentDigest("report")
	links := map[string]struct {
		target string
		// opens is the content of the file that path, below the link, opens.
		path, opens string
	}{
		"plain":          {"bad", "", "bad"},
		"to-bad":         {"bad\xff", "", "bad\xff"},
		"link -> \xff":   {"./bad\xfe", "", "bad\xfe"},
		"to-notes":       {"sub/mj-fetch-notes", "", "sub/mj-fetch-notes"},
		"to-digest":      {digest, "", digest},
		"to-file":        {"dir\xff//in\xff", "", "dir\xff/in\xff"},
		"to-directory":   {"dir\xff/", "/same", "dir\xff/same"},
		"sub/up":         {"../bad\xff", "", "bad\xff"},
		"dir\xff/across": {"../dir\xfe/same", "", "dir\xfe/same"},
		"deep":           {"dir\xff/deeper", "", ""},
		"through deep":   {"deep/../../bad\xff", "", "bad\xff"},
		"beside":         {"../beside", "", ""},
		"to beside":      {"beside/mj-fetch-notes", "", "beside notes"},
		"out and in":     {"dir\xff/../../beside/mj-fetch-notes", "", "beside notes"},
		"lost":           {"/abs/bad\xff", "", ""},
		"lost digest":    {"../" + report, "", ""},
	}
	for _, top := range []string{"work", "work\xff"} {
		root := filepath.Join(t.TempDir(), top)
		want := map[string]string{top + "/": "", top + "/dir\xff/deeper/": ""}
		if err := os.MkdirAll(filepath.Join(root, "dir\xff/deeper"), 0o700); err != nil {
			t.Fatal(err)
		}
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
		for name, link := range links {
			if err := os.Symlink(link.target, filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			want[top+"/"+name] = link.target
		}
		fetched, err := FetchSessionPath(root, []string{root}, nil, FetchMode{}, fetchTestFile(t))
		if err != nil {
			t.Fatal(err)
		}
		archive := openFetchedZip(t, fetched)
		if len(archive.File) != len(want) {
			t.Errorf("%d entries, want %d", len(archive.File), len(want))
		}
		unpacked := t.TempDir()
		if err := os.Mkdir(filepath.Join(unpacked, "beside"), 0o700); err != nil {
			t.Fatal(err)
		}
		archiveWriteFile(t, filepath.Join(unpacked, "beside", "mj-fetch-notes"), []byte("beside notes"))
		taken := map[string]string{}
		for _, entry := range archive.File {
			stored := readFetchedZipEntry(t, archive, entry.Name)
			exact, content := entry.Name, string(stored)
			if entry.Comment != "" {
				name, target, changed := strings.Cut(entry.Comment, " -> ")
				if exact, err = core.DecodePath(name); err != nil {
					t.Fatal(err)
				}
				if changed {
					if content, err = core.DecodePath(target); err != nil {
						t.Fatal(err)
					}
				}
			}
			if other, found := taken[strings.ToLower(entry.Name)]; found {
				t.Errorf("%q and %q share the entry name %s", other, exact, entry.Name)
			}
			taken[strings.ToLower(entry.Name)] = exact
			if entry.NonUTF8 {
				t.Errorf("the entry name %q is not text", entry.Name)
			}
			if wanted, found := want[exact]; !found {
				t.Errorf("no file is named %q", exact)
			} else if content != wanted {
				t.Errorf("%q holds %q, want %q", exact, content, wanted)
			}
			local := filepath.Join(unpacked, entry.Name)
			switch {
			case entry.Mode().IsDir():
				err = os.MkdirAll(local, 0o700)
			case entry.Mode()&fs.ModeSymlink != 0:
				err = os.Symlink(string(stored), local)
			default:
				err = os.WriteFile(local, stored, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		for name, link := range links {
			if link.opens == "" {
				continue
			}
			got, err := os.ReadFile(filepath.Join(unpacked, fetchedZipNames(top+"/"+name+link.path, "/")))
			if err != nil || string(got) != link.opens {
				t.Errorf("the unpacked link %q opens %q, want %q: %v", name, got, link.opens, err)
			}
		}
	}
}
