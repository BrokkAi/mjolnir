package checkpoint

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// unpackFetchedZip fetches root and unpacks it into directory. It returns each
// file's content and each link's target by exact path, as the comments give
// them, and the entry name for each exact path.
func unpackFetchedZip(t *testing.T, root, directory string) (contents, entries map[string]string) {
	t.Helper()
	fetched, err := FetchSessionPath(root, "", []string{root}, nil, FetchMode{}, fetchTestFile(t))
	if err != nil {
		t.Fatal(err)
	}
	archive := openFetchedZip(t, fetched)
	contents, entries = map[string]string{}, map[string]string{}
	exactDirectories, taken := map[string]string{".": ""}, map[string]bool{}
	for _, entry := range archive.File {
		if folded := strings.ToLower(entry.Name); entry.NonUTF8 || taken[folded] {
			t.Errorf("the entry name %q is not text, or not the only one", entry.Name)
		} else {
			taken[folded] = true
		}
		stored := string(readFetchedZipEntry(t, archive, entry.Name))
		name, content := path.Base(entry.Name), stored
		if entry.Comment != "" {
			encoded, target, changed := strings.Cut(entry.Comment, " -> ")
			if name, err = core.DecodePath(encoded); err == nil && changed {
				content, err = core.DecodePath(target)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		exact := exactDirectories[path.Dir(path.Clean(entry.Name))] + name
		local := filepath.Join(directory, entry.Name)
		switch {
		case entry.Mode().IsDir():
			exactDirectories[path.Clean(entry.Name)] = exact + "/"
			err = os.Mkdir(local, 0o700)
		case entry.Mode()&fs.ModeSymlink != 0:
			err = os.Symlink(stored, local)
		default:
			err = os.WriteFile(local, []byte(stored), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		contents[exact], entries[exact] = content, entry.Name
	}
	return contents, entries
}

// Every file in a fetched directory's zip has its own entry name, a reader
// finds each file's exact name and each link's exact target, and an unpacked
// link opens the file it opened before, wherever it leads. A name that is text
// never changes.
func TestAFetchedZipNamesEveryFileAndSaysItsExactName(t *testing.T) {
	digest := FetchComponentDigest("bad\xff")
	files := []string{
		"bad\xff", "bad\xfe", "bad\uFFFD", "bad", "50%FF+ &", "é", "dir\xff/same", "dir\xff/in\xff",
		"dir\xfe/same", "dir\uFFFD/same", "dir\xff/deeper/file", "text/mj-fetch-notes", "text/" + digest,
		"clash/bad\xff", "clash/bad\xfe", "clash/" + digest, "clash/" + FetchComponentDigest(digest),
		"clash/" + strings.ToUpper(FetchComponentDigest("bad\xfe")),
	}
	links := map[string]struct {
		target string
		// opens is the content of the file that path, below the link, opens.
		path, opens string
	}{
		"plain":          {"bad", "", "bad"},
		"to-bad":         {"bad\xff", "", "bad\xff"},
		"link -> \xff":   {"./bad\xfe", "", "bad\xfe"},
		"to-notes":       {"text/mj-fetch-notes", "", "text/mj-fetch-notes"},
		"to-digest":      {"text/" + digest, "", "text/" + digest},
		"to-file":        {"dir\xff//in\xff", "", "dir\xff/in\xff"},
		"to-directory":   {"dir\xff/", "/same", "dir\xff/same"},
		"text/up":        {"../bad\xff", "", "bad\xff"},
		"dir\xff/across": {"../dir\xfe/same", "", "dir\xfe/same"},
		"deep":           {"dir\xff/deeper", "/file", "dir\xff/deeper/file"},
		"through deep":   {"deep/../../bad\xff", "", "bad\xff"},
		"beside":         {"../beside", "/" + digest, "beside"},
		"to beside":      {"beside/" + digest, "", "beside"},
		"out and in":     {"dir\xff/../../beside/" + digest, "", "beside"},
		"lost":           {"/abs/bad\xff", "", ""},
	}
	for _, top := range []string{"work", "work\xff"} {
		root := filepath.Join(t.TempDir(), top)
		want := map[string]string{top: ""}
		for _, name := range files {
			for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
				want[top+"/"+dir] = ""
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700); err != nil {
				t.Fatal(err)
			}
			archiveWriteFile(t, filepath.Join(root, name), []byte(name))
			want[top+"/"+name] = name
		}
		for name, link := range links {
			if err := os.Symlink(link.target, filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			want[top+"/"+name] = link.target
		}
		unpacked := t.TempDir()
		contents, entries := unpackFetchedZip(t, root, unpacked)
		if err := os.Mkdir(filepath.Join(unpacked, "beside"), 0o700); err != nil {
			t.Fatal(err)
		}
		archiveWriteFile(t, filepath.Join(unpacked, "beside", digest), []byte("beside"))
		for exact, content := range want {
			if got, found := contents[exact]; !found || got != content {
				t.Errorf("%q holds %q, want %q", exact, got, content)
			}
			if name := path.Base(exact); path.Base(entries[exact]) != name && strings.ToValidUTF8(name, "") == name {
				t.Errorf("%q is renamed to %s", exact, entries[exact])
			}
		}
		if len(contents) != len(want) {
			t.Errorf("%d entries, want %d", len(contents), len(want))
		}
		for name, link := range links {
			got, err := os.ReadFile(filepath.Join(unpacked, entries[top+"/"+name]) + link.path)
			if link.opens != "" && (err != nil || string(got) != link.opens) {
				t.Errorf("the unpacked link %q opens %q, want %q: %v", name, got, link.opens, err)
			}
		}
	}
}

// A path can be longer than a zip comment, because the walk opens one name at
// a time.
func TestAFetchedZipOfAVeryDeepDirectoryCanBeRead(t *testing.T) {
	const depth = 90
	name := strings.Repeat("\xff", 255)
	root := filepath.Join(t.TempDir(), "work")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	for range depth {
		if err := dir.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
		child, err := dir.OpenRoot(name)
		dir.Close()
		if err != nil {
			t.Fatal(err)
		}
		dir = child
	}
	dir.Close()
	fetched, err := FetchSessionPath(root, "", []string{root}, nil, FetchMode{}, fetchTestFile(t))
	if err != nil {
		t.Fatal(err)
	}
	if entries := openFetchedZip(t, fetched).File; len(entries) != depth+1 {
		t.Errorf("%d entries, want %d", len(entries), depth+1)
	}
}
