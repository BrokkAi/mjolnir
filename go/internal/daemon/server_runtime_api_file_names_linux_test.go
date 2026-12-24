package daemon

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// fileNameSession is a session whose worker is this test binary's real worker
// entry point, and the checkout its paths resolve in.
func fileNameSession(t *testing.T) (testHTTPAPI, string, string) {
	t.Helper()
	checkout := t.TempDir()
	root := filepath.Join(t.TempDir(), workerCommandTestSession)
	requireNoError(t, os.Mkdir(root, 0700))
	executable, err := os.Executable()
	requireNoError(t, err)
	requireNoError(t, os.Symlink(executable, filepath.Join(root, "hel")))
	session := store.CheckpointTestSession(workerCommandTestSession)
	session.State = core.SessionStateError
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &checkout
	requireNoError(t, store.SaveSession(&session))
	return startTestHTTPAPI(t, testRuntimeStateLoadingTheStore(t)), session.ID, checkout
}

// A listing says how to open every entry, one whose name is not UTF-8
// included, and never opens a sibling whose name reads the same.
func TestListedEntriesOpenWhenTheirNamesAreNotUTF8(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	api, session, checkout := fileNameSession(t)
	keep := filepath.Join(checkout, ".mj", "keep")
	want := map[string]string{checkpoint.FetchComponentDigest("bad\xff"): "digest", "bad\xff": "first", "bad\xfe": "second", "bad\uFFFD": "sibling", "50%FF+ &": "plain", " end ": "spaces"}
	for name, inside := range want {
		requireNoError(t, os.MkdirAll(filepath.Join(keep, name), 0700))
		requireNoError(t, os.WriteFile(filepath.Join(keep, name, inside), []byte(inside), 0600))
	}
	listing, err := api.HTTP.ListSessionFiles(t.Context(), session, keep, "newest", true, 0, 30)
	requireNoError(t, err)
	if len(listing.Entries) != len(want) {
		t.Fatalf("%+v", listing)
	}
	opened := map[string]string{}
	saved := map[string]bool{}
	for _, entry := range listing.Entries {
		path := filepath.Join(keep, entry.Name)
		encoded := entry.EncodedPath != ""
		if encoded {
			path, err = core.DecodePath(entry.EncodedPath)
			requireNoError(t, err)
		}
		inner, err := api.HTTP.ListSessionFiles(t.Context(), session, path, "newest", true, 0, 30)
		requireNoError(t, err)
		opened[filepath.Base(path)] = inner.Entries[0].Name
		if encoded != (inner.Entries[0].EncodedPath != "") {
			t.Errorf("%q: inner entry %+v", path, inner.Entries[0])
		}
		// What `mj fetch` does with the same file.
		file := filepath.Join(path, inner.Entries[0].Name)
		fetched, err := read(t.Context(), session, file, checkpoint.FetchMode{})
		requireNoError(t, err)
		if fetched.Path != file {
			t.Errorf("resolved %q, want %q", fetched.Path, file)
		}
		copied, err := fetched.Save(t.TempDir(), session)
		requireNoError(t, err)
		body, err := os.ReadFile(copied.Path)
		requireNoError(t, err)
		local := filepath.Base(filepath.Dir(copied.Path))
		if string(body) != inner.Entries[0].Name || saved[local] {
			t.Errorf("saved %q to %s", body, copied.Path)
		}
		saved[local] = true
		// What the tools do: the path passes through JSON.
		arguments, err := json.Marshal(core.SubagentToolActionReadRemote{SessionID: session, Path: core.EncodePath(file), Encoded: true})
		requireNoError(t, err)
		decoded, err := core.DecodeSubagentToolAction(arguments)
		requireNoError(t, err)
		action := decoded.(core.SubagentToolActionReadRemote)
		named, err := agentPath(action.Path, action.Encoded)
		requireNoError(t, err)
		layout, err := exportLayout(t.Context(), session)
		requireNoError(t, err)
		lines, err := readLinesArguments(&layout, named, &action)
		requireNoError(t, err)
		slice, err := readLinesRemote(t.Context(), layout, session, lines)
		requireNoError(t, err)
		if !strings.Contains(string(slice), `"content":"`+inner.Entries[0].Name+`"`) {
			t.Errorf("read-lines of %q: %s", file, slice)
		}
	}
	for name, inside := range want {
		if opened[name] != inside {
			t.Errorf("%q opened %q, want %q", name, opened[name], inside)
		}
	}
	for _, path := range []string{keep + "/x\x00y", keep + "/\x00"} {
		if _, err := api.HTTP.ListSessionFiles(t.Context(), session, path, "newest", false, 0, 30); err == nil || !strings.Contains(err.Error(), "400") {
			t.Errorf("%q: %v", path, err)
		}
	}
	for _, path := range []string{"../bad\xff", "/etc\xff/../etc/passwd", "/etc/passwd"} {
		if _, err := read(t.Context(), session, path, checkpoint.FetchMode{}); err == nil {
			t.Errorf("read %q", path)
		} else {
			t.Logf("%q: %v", path, err)
		}
	}
}

// A keep directory listing never shows what a symlink leads to: Suspend
// deletes the link alone.
func TestKeepListingRefusesSymlinks(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	api, session, checkout := fileNameSession(t)
	requireNoError(t, os.MkdirAll(filepath.Join(checkout, "src", "keep", "s1"), 0700))
	link := filepath.Join(checkout, ".mj")
	list := func(path string) error {
		_, err := api.HTTP.ListSessionFiles(t.Context(), session, path, "newest", true, 0, 30)
		return err
	}
	refused := func(path, reason string) {
		t.Helper()
		if err := list(path); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: %v", path, err)
		}
	}
	requireNoError(t, os.Symlink("src", link))
	refused(filepath.Join(link, "keep"), ".mj is a symbolic link")
	refused(filepath.Join(link, "keep", "s1"), ".mj is a symbolic link")
	requireNoError(t, os.Remove(link))
	requireNoError(t, os.Mkdir(link, 0700))
	requireNoError(t, os.Symlink("../src/keep", filepath.Join(link, "keep")))
	refused(filepath.Join(link, "keep"), "keep is a symbolic link")
	refused(link+"/keep/", "keep is a symbolic link")
	refused(".mj/keep", "keep is a symbolic link")
	refused(".mj/keep/", "keep is a symbolic link")
	refused(filepath.Join(link, "keep", "s1"), "keep is a symbolic link")
	requireNoError(t, os.Remove(filepath.Join(link, "keep")))
	requireNoError(t, os.MkdirAll(filepath.Join(link, "keep", "s1", "deep"), 0700))
	requireNoError(t, os.Symlink("deep", filepath.Join(link, "keep", "s1", "link")))
	refused(filepath.Join(link, "keep", "s1", "link"), "link is a symbolic link")
	refused(filepath.Join(link, "keep", "s1", "link")+"/", "link is a symbolic link")
	for _, path := range []string{".mj/keep/s1/link/../deep", ".mj/keep/s1/../s1", ".mj/keep/.."} {
		refused(path, "not in a .mj/keep directory")
		refused(checkout+"/"+path, "not in a .mj/keep directory")
	}
	refused(link+"/keep/../keep", "not in a .mj/keep directory")
	refused(filepath.Join(checkout, "src"), "not in a .mj/keep directory")
	for _, path := range []string{"keep", "keep/s1", "keep/s1/deep"} {
		requireNoError(t, list(filepath.Join(link, path)))
		requireNoError(t, list(filepath.Join(link, path)+"/"))
		requireNoError(t, list(".mj/"+path))
	}
	// The worker is also given a path relative to its own directory.
	t.Chdir(checkout)
	for path, reason := range map[string]string{".mj/keep/s1/link/": "link is a symbolic link", ".mj/keep/s1/": "", ".mj/": "not in a .mj/keep directory"} {
		payload, err := os.CreateTemp(t.TempDir(), "payload")
		requireNoError(t, err)
		fetched, err := checkpoint.FetchSessionPath(path, []string{checkout}, false, checkpoint.FetchMode{List: true, Keep: true}, payload)
		if err == nil {
			requireNoError(t, fetched.Close())
		}
		if (err == nil) != (reason == "") || err != nil && !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// A worker from before these options answers a usage failure, and the read
// is repeated through a staged worker.
func TestEncodedAndKeepOptionsStageAWorkerOverAnOlderOne(t *testing.T) {
	root := filepath.Join(t.TempDir(), workerCommandTestSession)
	requireNoError(t, os.Mkdir(root, 0700))
	layout := localBareLayout(root)
	layout.WorkspaceRoot = t.TempDir()
	layout.Repositories = []checkpoint.CheckpointRepositorySpec{{ID: "project", RelativeDestination: "project"}}
	layout.ReportRoot = layout.WorkspaceRoot
	core.InstallScriptOnlyFake(root, "hel", `case "$*" in *--encoded*|*--keep*) exit 2 ;; esac; exit 1`)
	for _, test := range []struct {
		path string
		mode checkpoint.FetchMode
		flag string
	}{{"/w/bad\xff", checkpoint.FetchMode{List: true}, "--encoded"}, {"/w/.mj/keep", checkpoint.FetchMode{List: true, Keep: true}, "--keep"}} {
		args, err := fetchArguments(&layout, test.path, test.mode)
		requireNoError(t, err)
		if !slices.Contains(args, test.flag) {
			t.Fatalf("%q", args)
		}
		stager := controlStager{staged: new(atomic.Int64), script: `printf '%s\n' '{"kind":"listing","path":"/w/bad\ufffd","length":0,"encoded_path":"/w/bad%FF"}'`}
		fetched, err := fetchWithStager(&layout, workerCommandTestSession, args, fetchExecutor(t.Context()), stager)
		requireNoError(t, err)
		if fetched.Path != "/w/bad\xff" || stager.staged.Load() != 1 {
			t.Fatalf("%q, staged %d", fetched.Path, stager.staged.Load())
		}
		_, err = io.ReadAll(fetched.Reader())
		requireNoError(t, err)
		requireNoError(t, fetched.Close())
	}
}

// The directories a preflight offers to browse keep their exact paths.
func TestKeepDirectoryPathSurvivesJSON(t *testing.T) {
	want := core.KeepDir{Path: "/w/.mj/keep/bad\xff", SessionID: "x", Title: "t"}
	encoded, err := json.Marshal(want)
	requireNoError(t, err)
	var got core.KeepDir
	requireNoError(t, json.Unmarshal(encoded, &got))
	if got != want {
		t.Fatalf("%q from %s", got.Path, encoded)
	}
}

// Whatever mix of machines a fetch crosses, two sources never share a copy,
// also when one is named like the other's digest.
func TestFetchedCopiesNeverShareAPath(t *testing.T) {
	digest := checkpoint.FetchComponentDigest("bad\xff")
	names := []string{"bad\xff", "bad\xfe", "bad\uFFFD", digest, checkpoint.FetchComponentDigest(digest)}
	posix, windows := core.SshHostOsPosix, core.SshHostOsWindows
	for _, route := range []struct {
		prefix              string
		source, destination core.SshHostOs
	}{{"/w/", posix, posix}, {"/w/", posix, windows}, {`C:\w\`, windows, posix}, {`C:\w\`, windows, windows}} {
		sources, copies := map[string]bool{}, map[string]bool{}
		for _, name := range names {
			source, err := fetchSourceForStore(route.prefix+name, route.source, route.destination)
			requireNoError(t, err)
			if !utf8.ValidString(source) {
				t.Errorf("%q is not text", source)
			}
			sources[source] = true
			saved, err := checkpoint.FetchedPathStore(checkpoint.FetchedKindFile, source, t.TempDir(), "child", 0, strings.NewReader(""))
			requireNoError(t, err)
			copies[filepath.Base(saved.Path)] = true
		}
		if len(sources) != len(names) || len(copies) != len(names) {
			t.Errorf("%+v: sources %v, copies %v", route, sources, copies)
		}
	}
	if got, err := fetchSourceForStore(`C:\w/a\b.txt`, windows, windows); err != nil || got != `C:\w/a\b.txt` {
		t.Errorf("an ordinary path changed: %q, %v", got, err)
	}
}
