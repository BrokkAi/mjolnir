package daemon

import (
	"encoding/json"
	"math"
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
	const linked = "goes through a symbolic link"
	api, session, checkout := fileNameSession(t)
	requireNoError(t, os.MkdirAll(filepath.Join(checkout, "src", "keep", "s1"), 0700))
	requireNoError(t, os.MkdirAll(filepath.Join(checkout, "src", ".mj", "keep", "s1"), 0700))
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
	refused(filepath.Join(link, "keep"), linked)
	refused(filepath.Join(link, "keep", "s1"), linked)
	requireNoError(t, os.Remove(link))
	requireNoError(t, os.Mkdir(link, 0700))
	requireNoError(t, os.Symlink("../src/keep", filepath.Join(link, "keep")))
	refused(filepath.Join(link, "keep"), linked)
	refused(link+"/keep/", linked)
	refused(".mj/keep", linked)
	refused(".mj/keep/", linked)
	refused(filepath.Join(link, "keep", "s1"), linked)
	requireNoError(t, os.Remove(filepath.Join(link, "keep")))
	requireNoError(t, os.MkdirAll(filepath.Join(link, "keep", "s1", "deep"), 0700))
	requireNoError(t, os.Symlink("deep", filepath.Join(link, "keep", "s1", "link")))
	refused(filepath.Join(link, "keep", "s1", "link"), linked)
	refused(filepath.Join(link, "keep", "s1", "link")+"/", linked)
	// The keep directory a link leads to is not the one Suspend deletes.
	requireNoError(t, os.Symlink("../../../src", filepath.Join(link, "keep", "s1", "out")))
	refused(filepath.Join(link, "keep", "s1", "out", ".mj", "keep"), linked)
	refused(".mj/keep/s1/out/.mj/keep/s1/", linked)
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
	// A link above `.mj`, as macOS's /var is, leads to the same keep directory.
	alias := filepath.Join(t.TempDir(), "alias")
	requireNoError(t, os.Symlink(checkout, alias))
	requireNoError(t, list(filepath.Join(alias, ".mj/keep/s1")))
	refused(filepath.Join(alias, ".mj/keep/s1/link"), linked)
	// The worker is also given a path relative to its own directory.
	t.Chdir(checkout)
	for path, reason := range map[string]string{".mj/keep/s1/link/": linked, ".mj/keep/s1/": "", ".mj/": "not in a .mj/keep directory"} {
		payload, err := os.CreateTemp(t.TempDir(), "payload")
		requireNoError(t, err)
		fetched, err := checkpoint.FetchSessionPath(path, "", []string{checkout}, nil, checkpoint.FetchMode{List: true, Keep: true}, payload)
		if err == nil {
			requireNoError(t, fetched.Close())
		}
		if (err == nil) != (reason == "") || err != nil && !strings.Contains(err.Error(), reason) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// A project's report root is inside the project, where a process in the session
// can replace it. No surface reads through the link it plants there.
func TestReadsDoNotFollowAReportRootThatBecameALink(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const outside = "outside the directories a session shares"
	api, session, checkout := fileNameSession(t)
	reports := filepath.Join(checkout, filepath.FromSlash(core.ProjectReportRootDir))
	requireNoError(t, os.MkdirAll(reports, 0700))
	requireNoError(t, os.WriteFile(filepath.Join(reports, "passwd"), []byte("report"), 0600))
	layout, err := exportLayout(t.Context(), session)
	requireNoError(t, err)
	reads := func(path string) map[string]error {
		fetched, fetchErr := read(t.Context(), session, path, checkpoint.FetchMode{})
		if fetchErr == nil {
			requireNoError(t, fetched.Close())
		}
		arguments, err := readLinesArguments(&layout, path, &core.SubagentToolActionReadRemote{})
		requireNoError(t, err)
		_, linesErr := readLinesRemote(t.Context(), layout, session, arguments)
		_, listErr := api.HTTP.ListSessionFiles(t.Context(), session, filepath.Dir(path), "newest", false, 0, 30)
		return map[string]error{"fetch": fetchErr, "read-lines": linesErr, "list": listErr}
	}
	for name, err := range reads(filepath.Join(reports, "passwd")) {
		if err != nil {
			t.Errorf("%s of a report: %v", name, err)
		}
	}
	requireNoError(t, os.RemoveAll(reports))
	requireNoError(t, os.Symlink("/etc", reports))
	for name, err := range reads(filepath.Join(reports, "passwd")) {
		if err == nil || !strings.Contains(err.Error(), outside) {
			t.Errorf("%s through a planted link: %v", name, err)
		}
	}
}

// A worker from before `--encoded` cannot say that a path it resolved is not
// UTF-8. It answers the option with a usage failure, and the read is repeated
// through a staged worker, also when the requested path is text.
func TestAWorkerThatCannotSayAnExactPathIsNeverAsked(t *testing.T) {
	root := filepath.Join(t.TempDir(), workerCommandTestSession)
	requireNoError(t, os.Mkdir(root, 0700))
	layout := localBareLayout(root)
	layout.WorkspaceRoot = t.TempDir()
	layout.Repositories = []checkpoint.CheckpointRepositorySpec{{ID: "project", RelativeDestination: "project"}}
	layout.ReportRoot = layout.WorkspaceRoot
	core.InstallScriptOnlyFake(root, "hel", `case "$*" in *--encoded*) echo "error: unexpected argument '--encoded' found" >&2; exit 2 ;; esac
printf '%s\n' '{"kind":"file","path":"/w/bad\ufffd","length":0,"total_lines":0,"start_line":1,"end_line":0,"content":"","truncated":false}'`)
	const exact = `"path":"/w/bad\ufffd","encoded_path":"/w/bad%FF"`
	for _, test := range []struct {
		path, sent string
		mode       checkpoint.FetchMode
	}{
		{"/w/link", "/w/link", checkpoint.FetchMode{}},
		{"/w/bad\xff", "/w/bad%FF", checkpoint.FetchMode{}},
		{"/w/50%FF", "/w/50%25FF", checkpoint.FetchMode{List: true}},
		{"/w/.mj/keep", "/w/.mj/keep", checkpoint.FetchMode{List: true, Keep: true}},
	} {
		args, err := fetchArguments(&layout, test.path, test.mode)
		requireNoError(t, err)
		if !slices.Contains(args, test.sent) {
			t.Fatalf("%q", args)
		}
		stager := controlStager{staged: new(atomic.Int64), script: `printf '%s\n' '{"kind":"file","length":0,` + exact + `}'`}
		fetched, err := fetchWithStager(&layout, workerCommandTestSession, args, fetchExecutor(t.Context()), stager)
		requireNoError(t, err)
		if fetched.Path != "/w/bad\xff" || stager.staged.Load() != 1 {
			t.Fatalf("%q, staged %d", fetched.Path, stager.staged.Load())
		}
		requireNoError(t, fetched.Close())
	}
	args, err := readLinesArguments(&layout, "/w/link", &core.SubagentToolActionReadRemote{})
	requireNoError(t, err)
	stager := controlStager{staged: new(atomic.Int64), script: `printf '%s' '{` + exact + `,"total_lines":0,"start_line":1,"end_line":0,"content":"","truncated":false}'`}
	body, err := readLinesRemoteStaged(t.Context(), layout, workerCommandTestSession, args, stager)
	requireNoError(t, err)
	var result checkpoint.ReadLinesResult
	requireNoError(t, json.Unmarshal(body, &result))
	if result.EncodedPath != "/w/bad%FF" || stager.staged.Load() != 1 {
		t.Fatalf("%+v, staged %d", result, stager.staged.Load())
	}
}

// The path a read reports opens the file that was read, also when a link with
// an ordinary name led to it.
func TestReadThroughALinkReportsAPathThatOpensTheSameFile(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	_, session, checkout := fileNameSession(t)
	for name, content := range map[string]string{"bad\xff": "exact", "bad\uFFFD": "sibling"} {
		requireNoError(t, os.WriteFile(filepath.Join(checkout, name), []byte(content), 0600))
	}
	requireNoError(t, os.Symlink("bad\xff", filepath.Join(checkout, "link")))
	layout, err := exportLayout(t.Context(), session)
	requireNoError(t, err)
	readLines := func(action core.SubagentToolActionReadRemote) checkpoint.ReadLinesResult {
		t.Helper()
		path, err := agentPath(action.Path, action.Encoded)
		requireNoError(t, err)
		arguments, err := readLinesArguments(&layout, path, &action)
		requireNoError(t, err)
		body, err := readLinesRemote(t.Context(), layout, session, arguments)
		requireNoError(t, err)
		var result checkpoint.ReadLinesResult
		requireNoError(t, json.Unmarshal(body, &result))
		return result
	}
	first := readLines(core.SubagentToolActionReadRemote{Path: "link"})
	if first.Content != "exact" || first.EncodedPath != core.EncodePath(filepath.Join(checkout, "bad\xff")) {
		t.Fatalf("%+v", first)
	}
	if next := readLines(core.SubagentToolActionReadRemote{Path: first.EncodedPath, Encoded: true}); next.Content != "exact" {
		t.Errorf("%+v", next)
	}
	if sibling := readLines(core.SubagentToolActionReadRemote{Path: "bad\uFFFD"}); sibling.Content != "sibling" || sibling.EncodedPath != "" {
		t.Errorf("%+v", sibling)
	}
	fetched, err := read(t.Context(), session, "link", checkpoint.FetchMode{})
	requireNoError(t, err)
	if fetched.Path != filepath.Join(checkout, "bad\xff") {
		t.Errorf("fetched %q", fetched.Path)
	}
	requireNoError(t, fetched.Close())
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

// Whatever mix of machines a fetch crosses, and whether the daemon or
// `mj fetch` stores the copy, two sources never share one, also when one is
// named like the other's digest or the destination ignores letter case.
func TestFetchedCopiesNeverShareAPath(t *testing.T) {
	digest := checkpoint.FetchComponentDigest("bad\xff")
	names := []string{"bad\xff", "bad\xfe", "bad\uFFFD", digest, strings.ToUpper(digest), checkpoint.FetchComponentDigest(digest)}
	posix, windows := core.SshHostOsPosix, core.SshHostOsWindows
	for _, route := range []struct {
		prefix              string
		source, destination core.SshHostOs
	}{{"/w/", posix, posix}, {"/w/", posix, windows}, {`C:\w\`, windows, posix}, {`C:\w\`, windows, windows}} {
		temp, copies := t.TempDir(), map[string]string{}
		store := func(name, copied string) {
			t.Helper()
			if other, taken := copies[strings.ToLower(copied)]; taken && other != name {
				t.Errorf("%+v: %q and %q share %s", route, other, name, copied)
			}
			copies[strings.ToLower(copied)] = name
		}
		for _, name := range names {
			source, err := fetchSourceFor(route.prefix+name, route.source, route.destination)
			requireNoError(t, err)
			if !utf8.ValidString(source) {
				t.Errorf("%q is not text", source)
			}
			saved, err := checkpoint.FetchedPathStore(checkpoint.FetchedKindFile, source, temp, "child", 0, strings.NewReader(""))
			requireNoError(t, err)
			// The worker keeps the names it is given, as older ones do.
			if !strings.HasSuffix(saved.Path, source) {
				t.Errorf("%q stored at %s", source, saved.Path)
			}
			store(name, saved.Path)
			// `mj fetch` names the copy for the machine it runs on, from the
			// same mapping.
			if route.destination != core.ThisMachineOS() {
				continue
			}
			payload, err := os.CreateTemp(t.TempDir(), "payload")
			requireNoError(t, err)
			fetched, err := checkpoint.FetchedPathFromFile(checkpoint.FetchedKindFile, route.prefix+name, payload)
			requireNoError(t, err)
			fetched.SourceOS = route.source
			direct, err := fetched.Save(temp, "child")
			requireNoError(t, err)
			requireNoError(t, fetched.Close())
			if local, err := fetched.LocalPath(temp, "child"); err != nil || local != direct.Path || direct.Source != route.prefix+name {
				t.Errorf("%+v, expected at %s: %v", direct, local, err)
			}
			if direct.Path != saved.Path {
				t.Errorf("%q is at %s and %s", name, direct.Path, saved.Path)
			}
			store(name, direct.Path)
		}
	}
	if got, err := fetchSourceFor(`C:\w/a\b.txt`, windows, windows); err != nil || got != `C:\w/a\b.txt` {
		t.Errorf("an ordinary path changed: %q, %v", got, err)
	}
}

func TestWorkerRefusalsPreserveRequestedPathsAndUnsignedLineNumbers(t *testing.T) {
	root := filepath.Join(t.TempDir(), workerCommandTestSession)
	requireNoError(t, os.Mkdir(root, 0700))
	executable, err := os.Executable()
	requireNoError(t, err)
	requireNoError(t, os.Symlink(executable, filepath.Join(root, "hel")))
	layout := localBareLayout(root)
	layout.WorkspaceRoot = t.TempDir()
	layout.ReportRoot = t.TempDir()
	layout.PrimaryRepository = "app"
	layout.Repositories = []checkpoint.CheckpointRepositorySpec{
		{ID: "app", RelativeDestination: "app"},
		{ID: "other", RelativeDestination: "other"},
	}
	for _, repo := range layout.Repositories {
		requireNoError(t, os.Mkdir(filepath.Join(layout.WorkspaceRoot, repo.RelativeDestination), 0700))
	}
	check := func(args []string, want string) {
		t.Helper()
		_, err := workerCommand(t.Context(), layout, workerCommandTestSession, args, "read file")
		if got, ok := exportErrorReason(t, err); !ok || got != want {
			t.Errorf("%q: got %v, want refusal %q", args, err, want)
		}
	}
	for _, path := range []string{"missing.txt", "../other/file", "--a % file"} {
		want := path + " does not exist on the session's target"
		fetch, err := fetchArguments(&layout, path, checkpoint.FetchMode{})
		requireNoError(t, err)
		check(fetch, want)
		lines, err := readLinesArguments(&layout, path, &core.SubagentToolActionReadRemote{})
		requireNoError(t, err)
		check(lines, want)
	}
	requireNoError(t, os.WriteFile(filepath.Join(layout.WorkspaceRoot, "app", "file"), []byte("one\n"), 0600))
	start := uint64(math.MaxUint64)
	lines, err := readLinesArguments(&layout, "file", &core.SubagentToolActionReadRemote{StartLine: &start})
	requireNoError(t, err)
	check(lines, "start_line 18446744073709551615 is past the end of the file (total_lines=1)")
}
