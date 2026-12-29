package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

func TestWindowsFetchSourceMapping(t *testing.T) {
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
		{`\\server\share\file`, win, win, `mj-fetch-unc\server\share\file`},
		{`//server/share/file`, win, win, `mj-fetch-unc\server\share\file`},
		{`\\?\UNC\server\share\file`, win, win, `mj-fetch-unc\server\share\file`},
		{`\\server\other\file`, win, win, `mj-fetch-unc\server\other\file`},
		{`\\server\share`, win, win, `mj-fetch-unc\server\share`},
		{`/repo/back\slash`, posix, posix, `/repo/back\slash`},
		{`/repo/notes.txt`, posix, win, `/repo/notes.txt`},
		{`/repo/my file.txt`, posix, win, `/repo/my file.txt`},
	} {
		got, err := fetchSourceForStore(tc.source, tc.from, tc.to)
		if err != nil || got != tc.want {
			t.Fatalf("%q: got %q, %v; want %q", tc.source, got, err, tc.want)
		}
	}
	for _, source := range []string{`\\.\pipe\name`, `\\?\Volume{1}\file`, `relative\file`, `\\`, `\\server`, `1:\file`} {
		if got, err := fetchSourceForStore(source, win, posix); err == nil {
			t.Fatalf("%q mapped to %q; want a refusal", source, got)
		}
	}
}

func TestPosixFetchSourceToWindowsWorkerKeepsWindowsCollisionsApart(t *testing.T) {
	win, posix := core.SshHostOsWindows, core.SshHostOsPosix
	pairs := [][2]string{
		{`/work/a\b.txt`, "/work/a/b.txt"},
		{`/work/a\b/c.txt`, "/work/a/b/c.txt"},
		{"/work/Report.md", "/work/report.md"},
		{"/Work/file.txt", "/work/file.txt"},
		{"/work/CON.txt", "/work/con.txt"},
		{"/work/file.", "/work/file"},
		{"/work/file ", "/work/file"},
		{"/work/NUL.tar.gz", "/work/nul.tar.gz"},
	}
	for _, pair := range pairs {
		mapped := [2]string{}
		body := [2]string{}
		for index, original := range pair {
			got, err := fetchSourceForStore(original, posix, win)
			if err != nil {
				t.Fatal(err)
			}
			mapped[index] = got
			line, err := core.WindowsDirectCommandLine([]string{`C:\hel.exe`, "worker", "store-fetch", "--source", got})
			if err != nil {
				t.Fatalf("%q mapped to %q is not a Windows command argument: %v", original, got, err)
			}
			if !strings.Contains(line, got) {
				t.Fatalf("command line %q lacks source %q", line, got)
			}
			body[index] = "content for " + original
		}
		if mapped[0] == mapped[1] {
			t.Fatalf("colliding sources %q and %q both mapped to %q", pair[0], pair[1], mapped[0])
		}
		root := t.TempDir()
		saved := [2]checkpoint.SavedFetch{}
		for index := range pair {
			content := []byte(body[index])
			savedPath, err := checkpoint.FetchedPathStore(
				checkpoint.FetchedKindFile,
				mapped[index],
				root,
				"windows-session",
				uint64(len(content)),
				bytes.NewReader(content),
			)
			if err != nil {
				t.Fatalf("store %q: %v", mapped[index], err)
			}
			saved[index] = savedPath
			data, err := os.ReadFile(savedPath.Path)
			if err != nil || string(data) != body[index] {
				t.Fatalf("stored %q = %q, %v; want %q", savedPath.Path, data, err, body[index])
			}
		}
		if saved[0].Path == saved[1].Path {
			t.Fatalf("colliding sources %q and %q both stored at %q", pair[0], pair[1], saved[0].Path)
		}
		for index, original := range pair {
			encoded, err := json.Marshal(saved[index])
			if err != nil {
				t.Fatal(err)
			}
			encoded, err = restoreFetchSource(encoded, original)
			if err != nil {
				t.Fatal(err)
			}
			var restored checkpoint.SavedFetch
			if err := json.Unmarshal(encoded, &restored); err != nil || restored.Source != original {
				t.Fatalf("restored source = %q, %v; want %q", restored.Source, err, original)
			}
		}
	}
	unsafe := []string{"Report.md", `a\b.txt`, "CON", "CON.txt", "con.txt", "NUL.tar.gz", "file.", "file ", "é.txt", "mj-fetch-" + strings.Repeat("a", 64)}
	for _, name := range unsafe {
		if mapped := windowsStoreFetchComponent(name); mapped == name || !strings.HasPrefix(mapped, checkpoint.FetchDigestPrefix) {
			t.Fatalf("unsafe Windows component %q mapped to %q", name, mapped)
		}
	}
}

// Hard-won: #2053: a fetch from a Windows checkout whose path has `%` was refused.
func TestWindowsFetchKeepsAPercentPath(t *testing.T) {
	const session = "0123456789abcdef"
	const checkout = `C:\work\100% complete`
	layout := &controller.SessionExportLayout{
		Backend:       core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "win.test", Os: core.SshHostOsWindows}, Workspace: `.local\share\hel\workspaces\` + session},
		WorkspaceRoot: checkout, PrimaryRepository: "app",
		Repositories: []checkpoint.CheckpointRepositorySpec{{ID: "app", RelativeDestination: "."}},
		ReportRoot:   `C:\Users\dev\reports`,
	}
	arguments, err := fetchArguments(layout, checkout+`\%TEMP%\notes.txt`, checkpoint.FetchMode{})
	if err != nil {
		t.Fatal(err)
	}
	command, err := workerCommandSpec(*layout, session, arguments, "session file fetch")
	if err != nil {
		t.Fatal(err)
	}
	if err := command.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
		t.Fatal(err)
	}
	commands, err := core.FakeWindowsCommandLine(command.Args[len(command.Args)-1], map[string]string{"TEMP": "EXPANDED"})
	if err != nil {
		t.Fatal(err)
	}
	got := commands[len(commands)-1]
	if len(got) < 2 || !slices.Equal(got[2:], arguments) || !slices.Contains(got, core.EncodePath(checkout+`\%TEMP%\notes.txt`)) || !slices.Contains(got, checkout) {
		t.Fatalf("ran %q, want arguments %q", got, arguments)
	}
}

func TestWindowsFetchSourceToPosixWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the destination fixture requires a POSIX filesystem")
	}
	component := strings.Repeat("a", 80)
	original := `C:\` + strings.Join([]string{component, component, component, component, "file"}, `\`)
	converted, err := fetchSourceForStore(original, core.SshHostOsWindows, core.SshHostOsPosix)
	if err != nil || len(original) <= 255 {
		t.Fatalf("fixture: %q, %v", converted, err)
	}
	fetched := fetchTransferFetched(t, checkpoint.FetchedKindFile)
	command, err := storeCommand(fetchTransferSSHLayout("parent-session"), "parent-session", "child-session", fetched, converted)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(command.Args, " ")
	if !strings.Contains(args, "--source") || !strings.Contains(args, converted) || strings.Contains(args, "--source-os") {
		t.Fatalf("old worker must receive the existing source argument: %q", args)
	}
	content := []byte("fetched content")
	root := t.TempDir()
	saved, err := checkpoint.FetchedPathStore(checkpoint.FetchedKindFile, converted, root, "child-session", uint64(len(content)), bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(saved.Path)
	if err != nil || !bytes.Equal(data, content) {
		t.Fatalf("saved payload: %v, %v", data, err)
	}
	want := filepath.Join(root, "mjolnir", "child-session", "C:", component, component, component, component, "file")
	if saved.Path != want {
		t.Fatalf("destination %q, want %q", saved.Path, want)
	}
	body, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	body, err = restoreFetchSource(body, original)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &saved); err != nil || saved.Source != original {
		t.Fatalf("reported source %q, %v", saved.Source, err)
	}
}

func fetchTransferSSHLayout(session string) controller.SessionExportLayout {
	return controller.SessionExportLayout{
		Backend: core.TargetsTargetLocator{
			Kind: core.TargetsTargetLocatorSshBare,
			SSH: &core.SshTarget{
				Destination: "ubuntu@203.0.113.9",
				SSHArgs:     []string{},
			},
			Workspace: fmt.Sprintf(".local/share/hel/workspaces/%s", session),
			WorkerID:  nil,
		},
		WorkspaceRoot:     "/w",
		PrimaryRepository: "project",
		Repositories:      nil,
		ReportRoot:        "/reports",
		ManagedWorktree:   nil,
	}
}

func fetchTransferFetched(t *testing.T, kind checkpoint.FetchedKind) *checkpoint.FetchedPath {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "fetched")
	if err != nil {
		t.Fatal(err)
	}
	fetched, err := checkpoint.FetchedPathFromFile(kind, "/w/out", file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fetched.Close() })
	return fetched
}

func TestRemoteFetchCompressesTheReadAndOnlyAFileStore(t *testing.T) {
	skipWhenUnported(t, func() {
		hostBare := core.TargetsTargetLocator{
			Kind: core.TargetsTargetLocatorSshHostBare,
			SSH: &core.SshTarget{
				Destination: "ubuntu@203.0.113.9",
				SSHArgs:     []string{},
			},
			DataRoot: "/old",
		}
		if got := sameHostPipelineSSH(&hostBare); got == nil || got.Destination != "ubuntu@203.0.113.9" {
			t.Fatalf("remote_ssh = %v", got)
		}
		read, err := readCommand(fetchTransferSSHLayout("child-session"), "child-session", "hel", []string{"fetch"})
		if err != nil {
			t.Fatal(err)
		}
		if !read.SSHGzipStdout || read.SSHGzipStdin {
			t.Fatalf("the read compresses stdout only: %+v", read)
		}
		for _, test := range []struct {
			kind       checkpoint.FetchedKind
			compressed bool
		}{{checkpoint.FetchedKindFile, true}, {checkpoint.FetchedKindDirectory, false}} {
			store, err := storeCommand(
				fetchTransferSSHLayout("parent-session"),
				"parent-session",
				"child-session",
				fetchTransferFetched(t, test.kind),
				"/w/out",
			)
			if err != nil {
				t.Fatal(err)
			}
			if store.SSHGzipStdin != test.compressed {
				t.Fatalf("%v: ssh_gzip_stdin = %v", test.kind, store.SSHGzipStdin)
			}
			if store.SSHGzipStdout {
				t.Fatalf("%v: the store does not compress stdout", test.kind)
			}
		}
	})
}

// runSameHostScript runs the same-host script on this machine, which plays the
// SSH host, with `TMPDIR` pointing at `scratch` so the test can see what the
// script leaves behind.
func runSameHostScript(t *testing.T, source string, destination string, scratch string) core.ProcessOutput {
	t.Helper()
	return runSameHostScriptWithPath(t, source, destination, scratch, nil)
}

// runSameHostScriptWithPath is [`runSameHostScript`] with `PATH` replaced by
// the directory path, to model a host without perl.
//
// The script runs where an SSH host runs it, in a POSIX shell
// (core.POSIXShell), and paths on this machine reach it spelled
// with `/`. The shell sets `PATH` itself: Git for Windows' `sh` puts its own
// tools, perl among them, ahead of the `PATH` it inherits, and the shell
// spells the directory as its `PATH` needs it.
func runSameHostScriptWithPath(t *testing.T, source string, destination string, scratch string, path *string) core.ProcessOutput {
	t.Helper()
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	sh := func(body string) []string { return []string{"sh", "-c", body, "w"} }
	script := sameHostFetchScript(sh(source), sh(destination))
	arguments := []string{"-c", script, "mj-same-host-fetch"}
	if path != nil {
		arguments = []string{"-c", "PATH=$(cd -- \"$1\" && pwd) || exit 1\nexport PATH\n" + script,
			"mj-same-host-fetch", filepath.ToSlash(*path)}
	}
	command := exec.Command(shell, arguments...)
	scratch = filepath.ToSlash(scratch)
	command.Env = append(os.Environ(), "TMPDIR="+scratch, "MJ_TEST_SCRATCH="+scratch)
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// sameHostSourceOf is a source that writes a header line and then a payload
// file.
func sameHostSourceOf(kind string, length *uint64, payload string) string {
	lengthMember := ""
	if length != nil {
		lengthMember = fmt.Sprintf(`,"length":%d`, *length)
	}
	return fmt.Sprintf(`printf '%%s\n' '{"kind":"%s","path":"/w/it'\''s ünï.bin"%s}'; cat '%s'`, kind, lengthMember, filepath.ToSlash(payload))
}

// sameHostStore is a destination that keeps its stdin and arguments where the
// test can read them.
const sameHostStore = `cat >"$MJ_TEST_SCRATCH/stored" && printf '%s\n' "$@" >"$MJ_TEST_SCRATCH/args"; printf '{"saved":true}'`

func sameHostLeftover(t *testing.T, scratch string) []string {
	t.Helper()
	entries, err := os.ReadDir(scratch)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "mj-fetch-") {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	return names
}

func TestSameHostFetchHandsThePayloadToTheStoreWithoutLeavingASpool(t *testing.T) {
	dir := t.TempDir()
	// More than a pipe buffer, with bytes a text-mode copy would damage.
	payload := make([]byte, 200_000)
	for i := range payload {
		payload[i] = byte(uint32(i) % 251)
	}
	file := filepath.Join(dir, "payload")
	if err := os.WriteFile(file, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()

	for _, test := range []struct {
		kind      string
		directory bool
	}{{"file", false}, {"directory", true}} {
		length := uint64(len(payload))
		output := runSameHostScript(t,
			sameHostSourceOf(test.kind, &length, file),
			// `w` is `$0`, so the store sees only the appended arguments.
			sameHostStore,
			scratch,
		)
		if !output.Status.Success() {
			t.Fatalf("%s: %s", test.kind, output.Stderr)
		}
		if string(output.Stdout) != `{"saved":true}` {
			t.Fatalf("%s: stdout = %q", test.kind, output.Stdout)
		}
		stored, err := os.ReadFile(filepath.Join(scratch, "stored"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(stored, payload) {
			t.Fatalf("%s: the store did not receive the payload (%d bytes)", test.kind, len(stored))
		}
		args, err := os.ReadFile(filepath.Join(scratch, "args"))
		if err != nil {
			t.Fatal(err)
		}
		directoryFlag := ""
		if test.directory {
			directoryFlag = "--directory\n"
		}
		expected := fmt.Sprintf("--source\n/w/it's ünï.bin\n--length\n%d\n%s", len(payload), directoryFlag)
		if string(args) != expected {
			t.Fatalf("%s: args = %q, want %q", test.kind, args, expected)
		}
		if left := sameHostLeftover(t, scratch); len(left) != 0 {
			t.Fatalf("%s: leftover %v", test.kind, left)
		}
	}
}

func TestSameHostFetchPassesARefusalThrough(t *testing.T) {
	scratch := t.TempDir()
	refused := runSameHostScript(t,
		fmt.Sprintf("echo 'path is outside the export root'; exit %d", checkpoint.ExportRefusedExitCode),
		sameHostStore,
		scratch,
	)
	if refused.Status.ExitCode() != checkpoint.ExportRefusedExitCode {
		t.Fatalf("refused exit = %d", refused.Status.ExitCode())
	}
	if string(refused.Stdout) != "path is outside the export root\n" {
		t.Fatalf("refused stdout = %q", refused.Stdout)
	}
	if _, err := os.Stat(filepath.Join(scratch, "stored")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the store never ran")
	}
	if left := sameHostLeftover(t, scratch); len(left) != 0 {
		t.Fatalf("leftover %v", left)
	}
}

// Only the daemon's route can decide whether a failed source's worker is
// missing or too old for the fetch, and stage one, so every source failure
// is handed to it: clap's usage status, a shell's 126 and 127, and any other.
// The same statuses from the store are failures: it may already have saved
// the copy.
func TestSameHostFetchHandsAFailedSourceToTheDaemon(t *testing.T) {
	outcome := func(source, store, scratch string) ([]byte, bool, error) {
		output := runSameHostScript(t, source, store, scratch)
		return sameHostOutcome(core.CommandOutput{Status: output.Status.ExitCode(), Stdout: output.Stdout, Stderr: output.Stderr})
	}
	for _, status := range []int32{2, 7, 126, 127} {
		scratch := t.TempDir()
		body, found, err := outcome(fmt.Sprintf("echo \"error: unexpected argument '--encoded' found\" >&2; exit %d", status), sameHostStore, scratch)
		if body != nil || found || err != nil {
			t.Fatalf("source exit %d: %q %v %v", status, body, found, err)
		}
		if _, err := os.Stat(filepath.Join(scratch, "stored")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("source exit %d: the store ran", status)
		}
		if left := sameHostLeftover(t, scratch); len(left) != 0 {
			t.Fatalf("source exit %d: leftover %v", status, left)
		}
		if _, found, err := outcome(`printf '%s\n' '{"kind":"file","path":"/w/a","length":0}'`, fmt.Sprintf("exit %d", status), t.TempDir()); found || err == nil {
			t.Fatalf("store exit %d: %v %v", status, found, err)
		}
	}
}

func TestSameHostFetchRejectsAShortOrMalformedSpoolBeforeStoring(t *testing.T) {
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, bytes.Repeat([]byte{7}, 100_000), 0o644); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	short, none := uint64(100_001), (*uint64)(nil)
	for _, test := range []struct{ source, message string }{
		// The source exited cleanly but the spool is shorter than it promised.
		{sameHostSourceOf("file", &short, payload), "incomplete fetch transfer"},
		{sameHostSourceOf("listing", none, payload), "unexpected fetched kind"},
		{`printf 'not json\n'`, "decode fetched path header"},
		{":", "no header line"},
	} {
		output := runSameHostScript(t, test.source, sameHostStore, scratch)
		if output.Status.ExitCode() != 70 {
			t.Fatalf("%s: exit = %d", test.message, output.Status.ExitCode())
		}
		if !strings.Contains(string(output.Stderr), test.message) {
			t.Fatalf("%s: stderr = %q", test.message, output.Stderr)
		}
		if _, err := os.Stat(filepath.Join(scratch, "stored")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: the store ran", test.message)
		}
		if left := sameHostLeftover(t, scratch); len(left) != 0 {
			t.Fatalf("%s: leftover %v", test.message, left)
		}
	}
}

// The host's own store would save such a name under another name than the
// daemon does, where it could replace a sibling's copy.
func TestSameHostFetchLeavesNamesTheDaemonMapsToTheDaemon(t *testing.T) {
	scratch := t.TempDir()
	for _, header := range []string{
		`{"kind":"file","path":"/w/bad\ufffd","length":0,"encoded_path":"/w/bad%FF"}`,
		`{"kind":"file","path":"/w/` + checkpoint.FetchComponentDigest("bad\xff") + `","length":0}`,
		`{"kind":"file","path":"/w/MJ-FETCH-x/a","length":0}`,
	} {
		output := runSameHostScript(t, "printf '%s\\n' '"+header+"'", sameHostStore, scratch)
		body, found, err := sameHostOutcome(core.CommandOutput{Status: output.Status.ExitCode(), Stdout: output.Stdout, Stderr: output.Stderr})
		if body != nil || found || err != nil {
			t.Fatalf("%s: %q %v %v", header, body, found, err)
		}
		if _, err := os.Stat(filepath.Join(scratch, "stored")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: the store ran", header)
		}
		if left := sameHostLeftover(t, scratch); len(left) != 0 {
			t.Fatalf("%s: leftover %v", header, left)
		}
	}
}

func TestHostWithoutPerlIsRefusedBeforeAnythingIsSpooledAndFallsBack(t *testing.T) {
	scratch := t.TempDir()
	noTools := t.TempDir()
	output := runSameHostScriptWithPath(t,
		`touch "$MJ_TEST_SCRATCH/source-ran"`,
		sameHostStore,
		scratch,
		&noTools,
	)
	if output.Status.ExitCode() != int(noPerlExit) {
		t.Fatalf("exit = %d, want %d", output.Status.ExitCode(), noPerlExit)
	}
	if !strings.Contains(string(output.Stderr), noPerlSentinel) {
		t.Fatalf("stderr = %q", output.Stderr)
	}
	if _, err := os.Stat(filepath.Join(scratch, "source-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the source never ran")
	}
	if _, err := os.Stat(filepath.Join(scratch, "stored")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the store never ran")
	}
	if left := sameHostLeftover(t, scratch); len(left) != 0 {
		t.Fatalf("no temp dir: %v", left)
	}

	outcome := func(status int, stderr string) ([]byte, bool, error) {
		return sameHostOutcome(core.CommandOutput{Status: status, Stdout: []byte("payload"), Stderr: []byte(stderr)})
	}
	if body, found, err := outcome(int(noPerlExit), noPerlSentinel); body != nil || found || err != nil {
		t.Fatalf("a host without perl falls back: %q %v %v", body, found, err)
	}
	skipWhenUnported(t, func() {
		// A source or store that happens to exit 71 is a real failure.
		_, _, err := outcome(int(noPerlExit), "worker exploded")
		var failed server.ExportErrorFailed
		if !errors.As(err, &failed) {
			t.Fatalf("exit 71 without the sentinel is a failure: %v", err)
		}
		body, found, err := outcome(0, "")
		if err != nil || !found || string(body) != "payload" {
			t.Fatalf("a clean exit carries the body: %q %v %v", body, found, err)
		}
	})
}
