package checkpoint

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func fetchedFrom(t *testing.T, kind FetchedKind, source core.SshHostOs, path, content string) *FetchedPath {
	t.Helper()
	fetched, err := FetchedPathFromReader(kind, path, strings.NewReader(content), fetchTestFile(t))
	if err != nil {
		t.Fatal(err)
	}
	fetched.SourceOS = source
	return fetched
}

func TestFetchSourceMapsEveryRouteToStorageNames(t *testing.T) {
	t.Parallel()
	win, posix := core.SshHostOsWindows, core.SshHostOsPosix
	for _, tc := range []struct {
		source   string
		from, to core.SshHostOs
		want     string
	}{
		{`C:\repo\file`, win, posix, "C:/repo/file"},
		{`D:/repo\file`, win, posix, "D:/repo/file"},
		{`\\?\C:\repo\file`, win, posix, "C:/repo/file"},
		{`\\server\share\file`, win, posix, "//server/share/file"},
		{`//server/share/file`, win, posix, "//server/share/file"},
		{`\\?\UNC\server\share\file`, win, posix, "//server/share/file"},
		{`C:\repo\file`, win, win, `C:\repo\file`},
		{`C:\w/a\b.txt`, win, win, `C:\w/a\b.txt`},
		{`\\server\share\file`, win, win, `mj-fetch-unc\server\share\file`},
		{`//server/share/file`, win, win, `mj-fetch-unc\server\share\file`},
		{`\\?\UNC\server\share\file`, win, win, `mj-fetch-unc\server\share\file`},
		{`\\server\other\file`, win, win, `mj-fetch-unc\server\other\file`},
		{`\\server\share`, win, win, `mj-fetch-unc\server\share`},
		{`/repo/back\slash`, posix, posix, `/repo/back\slash`},
		{`/repo/notes.txt`, posix, win, `/repo/notes.txt`},
		{`/repo/my file.txt`, posix, win, `/repo/my file.txt`},
		// A structural . or .. is neither digested nor kept by the copy.
		{`/a/../../etc/passwd`, posix, win, `/a/../../etc/passwd`},
	} {
		got, err := (&FetchedPath{Path: tc.source, SourceOS: tc.from}).SourceForStore(tc.to)
		if err != nil || got != tc.want {
			t.Fatalf("%q: got %q, %v; want %q", tc.source, got, err, tc.want)
		}
	}
	// A Windows source on no drive or share, such as a volume GUID path the
	// worker resolved, keeps its components on a Windows worker, as before
	// network paths, and never reads as a share below mj-fetch-unc. A POSIX
	// worker refuses it, as before.
	for _, source := range []string{`\\?\Volume{0b2c6e4a-1f3d-4c5e-9a7b-2d8f6e1c3b5a}\notes.txt`, `\\.\pipe\name`, `\\server`} {
		fetched := &FetchedPath{Path: source, SourceOS: win}
		if got, err := fetched.SourceForStore(win); err != nil || got != FetchComponents(source, `/\`) || strings.Contains(got, fetchNetworkName) {
			t.Fatalf("%q mapped to %q, %v for a Windows worker", source, got, err)
		}
		if got, err := fetched.SourceForStore(posix); err == nil {
			t.Fatalf("%q mapped to %q for a POSIX worker; want a refusal", source, got)
		}
	}
	// The save on this machine keeps such a copy, at the name LocalPath gives.
	temp := t.TempDir()
	volume := fetchedFrom(t, FetchedKindFile, win, `\\?\Volume{0b2c6e4a-1f3d-4c5e-9a7b-2d8f6e1c3b5a}\notes.txt`, "on a volume")
	local, err := volume.LocalPath(temp, "s")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := volume.Save(temp, "s")
	if err != nil || saved.Path != local || saved.Source != volume.Path {
		t.Fatalf("saved %+v, %v; want %s", saved, err, local)
	}
	if data, err := os.ReadFile(saved.Path); err != nil || string(data) != "on a volume" {
		t.Fatalf("%s holds %q, %v", saved.Path, data, err)
	}
	// A Windows destination keeps a share's lowercase, safe names as they are
	// and digests every other one, each to its own name.
	if got, err := (&FetchedPath{Path: `\\server\share\notes.txt`, SourceOS: win}).SourceForStore(win); err != nil || got != `mj-fetch-unc\server\share\notes.txt` {
		t.Fatalf("a safe share path mapped to %q, %v", got, err)
	}
	digested := map[string]string{}
	for _, name := range []string{"Report.txt", "report.TXT", "CON", "nul.txt", "COM1", "lpt9", "COM¹.txt", "lpt².txt", "CONIN$", "conout$", "dir.", "name ", "a:b", strings.Repeat("a", 252), strings.Repeat("a", 255)} {
		got, err := (&FetchedPath{Path: `\\server\share\` + name + `\notes.txt`, SourceOS: win}).SourceForStore(win)
		mapped := FetchComponentDigest(name)
		if want := `mj-fetch-unc\server\share\` + mapped + `\notes.txt`; err != nil || got != want {
			t.Fatalf("%q: got %q, %v; want %q", name, got, err, want)
		}
		if other, taken := digested[mapped]; taken {
			t.Fatalf("%q and %q map to one name", name, other)
		}
		digested[mapped] = name
	}
	if got, err := (&FetchedPath{Path: `\\Server\CON\notes.txt`, SourceOS: win}).SourceForStore(win); err != nil || got != `mj-fetch-unc\`+FetchComponentDigest("Server")+`\`+FetchComponentDigest("CON")+`\notes.txt` {
		t.Fatalf("a mixed-case server and a reserved share mapped to %q, %v", got, err)
	}
	for _, name := range []string{"Report.md", `a\b.txt`, "CON", "CON.txt", "con.txt", "NUL.tar.gz", "file.", "file ", "é.txt", "mj-fetch-" + strings.Repeat("a", 64)} {
		if mapped := windowsStoreFetchComponent(name); mapped == name || !strings.HasPrefix(mapped, FetchDigestPrefix) {
			t.Fatalf("unsafe Windows component %q mapped to %q", name, mapped)
		}
	}
}

// Whatever system the source ran, a copy saved here is named for the system
// this machine is, and two shares with one tail never replace each other.
func TestAFetchedWindowsNetworkPathIsSavedUnderItsServerAndShare(t *testing.T) {
	t.Parallel()
	win := core.SshHostOsWindows
	temp := t.TempDir()
	first := fetchedFrom(t, FetchedKindFile, win, `\\s\one\x`, "first share")
	second := fetchedFrom(t, FetchedKindFile, win, `//s/two/x`, "second share")
	var saved []SavedFetch
	for _, fetched := range []*FetchedPath{first, second} {
		local, err := fetched.LocalPath(temp, "session")
		if err != nil {
			t.Fatal(err)
		}
		copied, err := fetched.Save(temp, "session")
		if err != nil {
			t.Fatal(err)
		}
		if local != copied.Path || copied.Source != fetched.Path {
			t.Fatalf("expected %s, saved %+v, source %q", local, copied, fetched.Path)
		}
		saved = append(saved, copied)
	}
	if saved[0].Path == saved[1].Path {
		t.Fatalf("two shares both saved at %s", saved[0].Path)
	}
	for index, want := range []string{"first share", "second share"} {
		if data, err := os.ReadFile(saved[index].Path); err != nil || string(data) != want {
			t.Fatalf("%s holds %q, %v; want %q", saved[index].Path, data, err, want)
		}
	}

	// A directory fetch of a share root is named after the share.
	root := fetchedFrom(t, FetchedKindDirectory, win, `\\s\share`, "zip")
	copied, err := root.Save(temp, "session")
	if err != nil || filepath.Base(copied.Path) != "share.zip" || copied.Source != `\\s\share` {
		t.Fatalf("share root saved as %+v, %v", copied, err)
	}

	// Short names that add up to more than one file name can hold.
	short := strings.Repeat("a", 50)
	long := `\\s\` + strings.Join([]string{short, short, short, short, short, short, "file"}, `\`)
	fetched := fetchedFrom(t, FetchedKindFile, win, long, "long")
	copied, err = fetched.Save(temp, "session")
	if err != nil || copied.Source != long {
		t.Fatalf("long path saved as %+v, %v", copied, err)
	}
	if data, err := os.ReadFile(copied.Path); err != nil || !bytes.Equal(data, []byte("long")) {
		t.Fatalf("long path holds %q, %v", data, err)
	}
}

// A name the destination cannot hold is replaced by its digest once, here,
// because the digest of a digest is another name.
func TestAReservedFetchNameIsDigestedOnceWhateverTheSource(t *testing.T) {
	t.Parallel()
	const reserved = "MJ-FETCH-x"
	for _, fetched := range []*FetchedPath{
		fetchedFrom(t, FetchedKindFile, core.SshHostOsWindows, `\\s\share\`+reserved+`\f`, "x"),
		fetchedFrom(t, FetchedKindFile, core.SshHostOsWindows, `C:\w\`+reserved+`\f`, "x"),
		fetchedFrom(t, FetchedKindFile, core.SshHostOsPosix, `/w/`+reserved+`/f`, "x"),
	} {
		copied, err := fetched.Save(t.TempDir(), "session")
		if err != nil {
			t.Fatalf("%q: %v", fetched.Path, err)
		}
		want := FetchComponentDigest(reserved)
		if got := filepath.Base(filepath.Dir(copied.Path)); got != want && got != strings.ToLower(want) {
			t.Fatalf("%q saved at %s, want a directory named %s", fetched.Path, copied.Path, want)
		}
	}
}
