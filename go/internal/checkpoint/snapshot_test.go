// Port of the tests in mj-checkpoint/src/snapshot.rs.

package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// fileGit is the system Git with file-protocol submodules allowed and a
// fixed test identity.
type fileGit struct{}

func prepareFileGit(command *GitCommand) *GitCommand {
	prepared := GitCommand{
		Arguments: append([]string{"-c", "protocol.file.allow=always"}, command.Arguments...),
		Stdin:     command.Stdin,
		Env: append(slices.Clone(command.Env),
			[2]string{"GIT_AUTHOR_NAME", "Snapshot Test"},
			[2]string{"GIT_AUTHOR_EMAIL", "snapshot@example.test"},
			[2]string{"GIT_COMMITTER_NAME", "Snapshot Test"},
			[2]string{"GIT_COMMITTER_EMAIL", "snapshot@example.test"},
		),
	}
	return &prepared
}

// refusedRevisionInput is whether Git before 2.42 refuses the command: its
// `rev-list --stdin` and `bundle create --stdin` take no option lines. A
// blank line or `--` ends the revisions.
func refusedRevisionInput(command *GitCommand) bool {
	readsRevisions := slices.Contains(command.Arguments, "rev-list") || slices.Contains(command.Arguments, "bundle")
	if !readsRevisions || !slices.Contains(command.Arguments, "--stdin") {
		return false
	}
	for line := range strings.Lines(string(command.Stdin)) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" || line == "--" {
			return false
		}
		if strings.HasPrefix(line, "-") {
			return true
		}
	}
	return false
}

// Run fails as the oldest supported Git does, whichever Git runs the tests
// (#2256).
func (fileGit) Run(path string, command *GitCommand) (GitOutput, error) {
	if refusedRevisionInput(command) {
		return GitOutput{Status: 128, Stderr: []byte("fatal: options not supported in --stdin mode\n")}, nil
	}
	return SystemGit{}.Run(path, prepareFileGit(command))
}

// tracingGit is fileGit with Git's performance trace on, which Git writes to
// stderr after a fatal message too.
type tracingGit struct{ fileGit }

func (g tracingGit) Run(path string, command *GitCommand) (GitOutput, error) {
	traced := *command
	traced.Env = append(slices.Clone(command.Env), [2]string{"GIT_TRACE_PERFORMANCE", "1"})
	return g.fileGit.Run(path, &traced)
}

func (fileGit) RunToFile(path string, command *GitCommand, output *os.File) (GitOutput, error) {
	return runToFile(SystemGit{}, path, prepareFileGit(command), output)
}

// snapGit runs Git through fileGit and returns its output without trailing
// newlines; it panics when Git fails.
func snapGit(path string, args ...string) string {
	output, err := fileGit{}.Run(path, &GitCommand{Arguments: args})
	if err != nil {
		panic(err)
	}
	if output.Status != 0 {
		panic(fmt.Sprintf("git %q: %s", args, checkpointLossy(output.Stderr)))
	}
	return strings.TrimRight(string(output.Stdout), "\n")
}

func snapMust[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func snapMustDo(err error) {
	if err != nil {
		panic(err)
	}
}

type snapRepo struct {
	temp     string
	origin   string
	checkout string
}

func newSnapRepo(t *testing.T) *snapRepo { return newSnapRepoWithFormat(t, "sha1") }

func newSnapRepoWithFormat(t *testing.T, format string) *snapRepo {
	return newSnapRepoIn(t.TempDir(), format)
}

// newSnapRepoIn is newSnapRepo in temp, cloned with options.
func newSnapRepoIn(temp string, format string, options ...string) *snapRepo {
	origin := filepath.Join(temp, "origin.git")
	checkout := filepath.Join(temp, "source")
	snapGit(temp, "init", "--bare", "--initial-branch=main", "--object-format="+format, origin)
	snapGit(temp, append(append([]string{"clone"}, options...), origin, checkout)...)
	snapMustDo(os.WriteFile(filepath.Join(checkout, "file"), []byte("first\nsecond\nthird\n"), 0o644))
	snapGit(checkout, "add", "file")
	snapGit(checkout, "commit", "-m", "base")
	snapGit(checkout, "push", "origin", "main")
	return &snapRepo{temp: temp, origin: origin, checkout: checkout}
}

func anyConsent() CaptureConsent {
	return CaptureConsent{
		Untracked:  true,
		Operations: true,
	}
}

func (r *snapRepo) capture(ownership CheckoutOwnership) WorkspaceSnapshot {
	return snapMust(CaptureWorkspaceSnapshot(fileGit{}, r.checkout, ownership, filepath.Join(r.temp, "snapshot"), anyConsent(), nil))
}

func (r *snapRepo) provision(name string) string {
	path := filepath.Join(r.temp, name)
	snapGit(r.temp, "clone", "--no-checkout", r.origin, path)
	return path
}

func (r *snapRepo) restore(snapshot WorkspaceSnapshot) string {
	restored, _ := r.restoreWithBaseline(snapshot)
	return restored
}

func (r *snapRepo) restoreWithBaseline(snapshot WorkspaceSnapshot) (string, map[string]string) {
	staging := r.provision("staging")
	baseline := snapshotState(staging, nil).refs
	notices := snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, staging))
	if len(notices) != 0 {
		panic(fmt.Sprintf("%q", notices))
	}
	published := filepath.Join(r.temp, "restored")
	snapMustDo(os.Rename(staging, published))
	snapMustDo(RepairWorkspaceSnapshot(fileGit{}, snapshot, staging, published))
	return published, baseline
}

func (r *snapRepo) commit(text string) {
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte(text), 0o644))
	snapGit(r.checkout, "commit", "-am", "change")
}

func (r *snapRepo) conflict() {
	snapGit(r.checkout, "branch", "side")
	r.commit("main version\n")
	snapGit(r.checkout, "checkout", "side")
	r.commit("side version\n")
	snapGit(r.checkout, "checkout", "main")
}

func (r *snapRepo) startConflict(kind string) {
	output := snapMust(runGit(fileGit{}, r.checkout, []string{kind, "side"}, nil))
	if output.Status == 0 {
		panic(kind + " side unexpectedly succeeded")
	}
}

func TestUnreadableCheckoutRefusalRoundTrip(t *testing.T) {
	t.Parallel()
	want := SnapshotRefusedUnreadableCheckout{Checkout: repositoryKey("workspace"), Folders: []string{"d"}, Problems: "Git warning\nsecond warning"}
	got := snapMust(DecodeSnapshotRefused(snapMust(want.MarshalJSON())))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded refusal %#v, want %#v", got, want)
	}
}

func TestLocalSnapshotRefExcludesCutoffPins(t *testing.T) {
	t.Parallel()
	if localSnapshotRef("refs/mj/cutoff/sess-1/0123456789abcdef0123456789abcdef01234567") {
		t.Fatal("a source cutoff pin must not be a local snapshot ref")
	}
	if !localSnapshotRef("refs/mj/base") {
		t.Fatal("an ordinary refs/mj/ ref must remain a local snapshot ref")
	}
}

func TestLiveCaptureDirtyAndStashRestore(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("stashed"), 0o644))
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "secret"), []byte("secret"), 0o644))
	snapGit(r.checkout, "stash", "push", "-u")
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("working"), 0o644))
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "untracked"), []byte("untracked"), 0o644))
	index := snapMust(os.ReadFile(filepath.Join(r.checkout, ".git/index")))
	refs := snapMust(readAllRefs(fileGit{}, r.checkout))
	snap := snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil))
	if !bytes.Equal(index, snapMust(os.ReadFile(filepath.Join(r.checkout, ".git/index")))) {
		t.Fatal("live capture rewrote the index")
	}
	if !maps.Equal(refs, snapMust(readAllRefs(fileGit{}, r.checkout))) {
		t.Fatal("live capture changed the refs")
	}
	if got := string(snapMust(os.ReadFile(filepath.Join(r.checkout, "file")))); got != "working" {
		t.Fatalf("file %q", got)
	}
	restored := r.provision("live-restored")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snap, restored))
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != "working" {
		t.Fatalf("restored file %q", got)
	}
	if _, err := os.Stat(filepath.Join(restored, "untracked")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("untracked file was restored: %v", err)
	}
	snapGit(restored, "reset", "--hard")
	snapGit(restored, "stash", "apply")
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != "stashed" {
		t.Fatalf("applied stash %q", got)
	}
	if _, err := os.Stat(filepath.Join(restored, "secret")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stash untracked file was restored: %v", err)
	}
}

func TestLiveCaptureExcludesUnchangedRawLaunchBranches(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapGit(r.checkout, "checkout", "-b", "unrelated")
	r.commit("unrelated history")
	unrelated := snapGit(r.checkout, "rev-parse", "HEAD")
	snapGit(r.checkout, "checkout", "main")
	snapMustDo(RecordLaunchIfAbsent(fileGit{}, r.checkout, "session-a"))
	r.commit("session work")
	sessionID := "session-a"
	snap := snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, &sessionID))
	if _, ok := snap.Metadata.Refs["refs/heads/unrelated"]; ok {
		t.Fatalf("the unchanged launch branch was captured: %v", snap.Metadata.Refs)
	}
	restored := r.provision("launch-baseline")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snap, restored))
	if output := snapMust(runGit(fileGit{}, restored, []string{"cat-file", "-e", unrelated}, nil)); output.Status == 0 {
		t.Fatal("the unrelated launch branch's commit was restored")
	}
}

func TestLiveCaptureRebasePreservesOperation(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	r.conflict()
	r.startConflict("rebase")
	index := snapMust(os.ReadFile(filepath.Join(r.checkout, ".git/index")))
	file := snapMust(os.ReadFile(filepath.Join(r.checkout, "file")))
	head := snapMust(os.ReadFile(filepath.Join(r.checkout, ".git/HEAD")))
	refs := snapMust(readAllRefs(fileGit{}, r.checkout))
	snap := snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil))
	if snap.Metadata.WorkingStateSkipped || snap.Metadata.WorkingState == nil {
		t.Fatal("the working state of a rebase in progress was not captured")
	}
	if _, err := os.Stat(filepath.Join(r.checkout, ".git/rebase-merge")); err != nil {
		t.Fatalf("the rebase was aborted: %v", err)
	}
	if !bytes.Equal(index, snapMust(os.ReadFile(filepath.Join(r.checkout, ".git/index")))) {
		t.Fatal("live capture rewrote the index")
	}
	if !bytes.Equal(file, snapMust(os.ReadFile(filepath.Join(r.checkout, "file")))) {
		t.Fatal("live capture rewrote the file")
	}
	if !bytes.Equal(head, snapMust(os.ReadFile(filepath.Join(r.checkout, ".git/HEAD")))) {
		t.Fatal("live capture rewrote HEAD")
	}
	if !maps.Equal(refs, snapMust(readAllRefs(fileGit{}, r.checkout))) {
		t.Fatal("live capture changed the refs")
	}
	restored := r.provision("rebase-restored")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snap, restored))
	if got := snapMust(readHead(fileGit{}, restored)); got != snap.Metadata.Head {
		t.Fatalf("restored head %+v != %+v", got, snap.Metadata.Head)
	}
}

// pickConflict commits ours and theirs side by side on top of HEAD and applies
// theirs with `cherry-pick -n`, which stops in a conflict and leaves no
// operation in progress.
func pickConflict(t *testing.T, checkout string, theirs, ours func()) {
	t.Helper()
	base := snapGit(checkout, "rev-parse", "HEAD")
	snapGit(checkout, "checkout", "--detach")
	theirs()
	snapGit(checkout, "commit", "-am", "theirs")
	picked := snapGit(checkout, "rev-parse", "HEAD")
	snapGit(checkout, "checkout", "--detach", base)
	ours()
	snapGit(checkout, "commit", "-am", "ours")
	expectConflict(t, checkout, "cherry-pick", "-n", picked)
}

// expectConflict runs a Git command that stops in a conflict with no
// operation in progress.
func expectConflict(t *testing.T, checkout string, arguments ...string) {
	t.Helper()
	if output := snapMust(runGit(fileGit{}, checkout, arguments, nil)); output.Status == 0 {
		t.Fatalf("git %q did not conflict", arguments)
	}
	if op, err := operation(fileGit{}, checkout, CheckoutKey{}); err != nil || op != nil {
		t.Fatalf("operation in progress: %v, %v", op, err)
	}
	if snapGit(checkout, "ls-files", "--unmerged") == "" {
		t.Fatalf("git %q left no conflict", arguments)
	}
}

// replaceWithDirectory puts a directory with a new file where path was a file.
func replaceWithDirectory(checkout string, path string) {
	snapMustDo(os.RemoveAll(filepath.Join(checkout, path)))
	snapMustDo(os.Mkdir(filepath.Join(checkout, path), 0o777))
	snapMustDo(os.WriteFile(filepath.Join(checkout, path, "nested"), []byte("nested\n"), 0o644))
}

// Hard-won: #2477: git stash create keeps a file that a directory has replaced, so the capture failed or brought the file back.
func TestADirectoryThatReplacesATrackedFileStaysOutOfALiveCapture(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]struct {
		staged bool
		status string
	}{"unstaged": {false, " D file"}, "after a staged edit": {true, "MD file"}} {
		for _, live := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/live=%v", name, live), func(t *testing.T) {
				t.Parallel()
				r := newSnapRepo(t)
				if change.staged {
					snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("staged\n"), 0o644))
					snapGit(r.checkout, "add", "file")
				}
				replaceWithDirectory(r.checkout, "file")
				restored, err := captureAndRestore(r, live, func(string) {})
				snapMustDo(err)
				if got := snapGit(restored, "status", "--porcelain"); got != change.status {
					t.Fatalf("restored status %q, want %q", got, change.status)
				}
			})
		}
	}
}

// Git lists an untracked repository, but not one that stands where the index
// holds a file, so a suspend would have discarded it without asking.
func TestARepositoryThatReplacesATrackedFileNeedsConsent(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(t *testing.T, checkout string){
		"tracked":    func(*testing.T, string) {},
		"conflicted": func(t *testing.T, checkout string) { conflictPaths(t, checkout, "file") },
	} {
		// Git reports the file as deleted if the repository has no commit, and
		// as changed to a submodule if it has one.
		for _, commit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/commit=%v", name, commit), func(t *testing.T) {
				t.Parallel()
				r := newSnapRepo(t)
				touched := filepath.Join(r.checkout, "touched")
				snapMustDo(os.WriteFile(touched, []byte("touched\n"), 0o644))
				snapGit(r.checkout, "add", "touched")
				snapGit(r.checkout, "commit", "-m", "touched")
				prepare(t, r.checkout)
				replaceWithDirectory(r.checkout, "file")
				nested := filepath.Join(r.checkout, "file")
				snapGit(nested, "init")
				if commit {
					snapGit(nested, "add", "nested")
					snapGit(nested, "commit", "-m", "nested")
				}
				snapMustDo(os.Chtimes(touched, time.Unix(1, 0), time.Unix(1, 0)))
				index := snapMust(os.ReadFile(filepath.Join(r.checkout, ".git/index")))
				inventory := snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged()))
				if len(inventory.Untracked) != 1 || inventory.Untracked[0].Path != "file/" {
					t.Fatalf("untracked %+v", inventory.Untracked)
				}
				if !bytes.Equal(index, snapMust(os.ReadFile(filepath.Join(r.checkout, ".git/index")))) {
					t.Fatal("the inventory rewrote the index")
				}
			})
		}
	}
}

// A capture records the commit of a submodule, so it does not need a submodule
// whose Git directory is missing or damaged.
func TestLiveCaptureOfARawCheckoutWithADamagedSubmodule(t *testing.T) {
	t.Parallel()
	for name, gitfile := range map[string]string{"missing": "gitdir: missing\n", "damaged": "nonsense\n"} {
		for content, status := range map[string]string{"first\nsecond\nthird\n": "", "edited\n": " M file"} {
			t.Run(fmt.Sprintf("%s/edited=%v", name, status != ""), func(t *testing.T) {
				t.Parallel()
				r := newSnapRepo(t)
				directory := addSubmodule(r, newSnapRepo(t))
				want := snapGit(r.checkout, "rev-parse", ":sub")
				snapMustDo(os.WriteFile(filepath.Join(directory, ".git"), []byte(gitfile), 0o644))
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte(content), 0o644))

				snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"),
					nil, nil, nil, false, false))

				restored := r.provision("restored")
				snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))
				if got := snapGit(restored, "status", "--porcelain"); got != status {
					t.Fatalf("restored status %q, want %q", got, status)
				}
				if got := snapGit(restored, "rev-parse", ":sub"); got != want {
					t.Fatalf("restored gitlink %s, want %s", got, want)
				}
				want = content
				if status == "" {
					want = checkedOut(t, restored, "file", []byte(content))
				}
				if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != want {
					t.Fatalf("restored file %q, want %q", got, want)
				}
			})
		}
	}
}

// Git refuses to stash an unmerged index, so these checkouts could not be
// captured, and a final sync kept a session from being suspended (#2393). The
// restored checkout has the files as they were on disk, as ordinary edits.
func TestCaptureKeepsConflictsWithNoOperationInProgress(t *testing.T) {
	t.Parallel()
	type conflict struct {
		// make leaves checkout in conflict.
		make func(t *testing.T, checkout string, write func(name, content string))
		// status is the restored checkout's, and files are the paths whose
		// bytes on disk must survive.
		status string
		files  []string
		notice string
	}
	conflicts := map[string]conflict{
		"squash without autostash": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				write("file", "side\n")
				snapGit(checkout, "commit", "-am", "side")
				side := snapGit(checkout, "rev-parse", "HEAD")
				snapGit(checkout, "reset", "--hard", "HEAD~1")
				write("file", "ours\n")
				snapGit(checkout, "commit", "-am", "ours")
				expectConflict(t, checkout, "merge", "--squash", side)
			},
			status: " M file",
			files:  []string{"file"},
			notice: "file",
		},
		"stash pop": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				write("file", "stashed\n")
				snapGit(checkout, "stash", "push")
				write("file", "head\n")
				snapGit(checkout, "commit", "-am", "head")
				write("staged", "staged\n")
				snapGit(checkout, "add", "staged")
				expectConflict(t, checkout, "stash", "pop")
				write("other", "unstaged\r\nmixed\n")
			},
			status: " M file\n M other\nM  staged",
			files:  []string{"file", "other", "staged"},
			notice: "file",
		},
		"modified by them and deleted by us": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				pickConflict(t, checkout, func() { write("file", "theirs\n") }, func() { snapGit(checkout, "rm", "file") })
				write("file", "theirs\r\nedited\n")
			},
			status: "AM file",
			files:  []string{"file"},
			notice: "file",
		},
		// The new file is untracked, so the snapshot leaves it out (#2387).
		"deleted by us and below a new file": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				snapMustDo(os.Mkdir(filepath.Join(checkout, "directory"), 0o777))
				write("directory/file", "base\n")
				snapGit(checkout, "add", "directory")
				snapGit(checkout, "commit", "-m", "directory")
				pickConflict(t, checkout, func() { write("directory/file", "theirs\n") }, func() { snapGit(checkout, "rm", "directory/file") })
				snapMustDo(os.RemoveAll(filepath.Join(checkout, "directory")))
				write("directory", "a file\n")
			},
			status: "",
			notice: "directory/file",
		},
		"file on disk is ours": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				pickConflict(t, checkout, func() { write("binary", "theirs\x00") }, func() { write("binary", "ours\x00") })
			},
			status: "",
			files:  []string{"binary"},
			notice: "binary",
		},
		// The files in the directory are untracked, so the snapshot leaves them out.
		"a directory replaces a file after a stash pop": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				write("file", "stashed\n")
				snapGit(checkout, "stash", "push")
				write("file", "head\n")
				snapGit(checkout, "commit", "-am", "head")
				expectConflict(t, checkout, "stash", "pop")
				replaceWithDirectory(checkout, "file")
			},
			status: " D file",
			notice: "file",
		},
		"a directory replaces a file with an edit in its entry": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				conflictPaths(t, checkout, "file")
				replaceWithDirectory(checkout, "file")
			},
			status: "MD file",
			notice: "file",
		},
		"a directory replaces a file deleted by us": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				pickConflict(t, checkout, func() { write("file", "theirs\n") }, func() { snapGit(checkout, "rm", "file") })
				replaceWithDirectory(checkout, "file")
			},
			status: "",
			notice: "file",
		},
		// The old name is deleted on both sides, and a file is there again.
		"renamed on both sides": {
			make: func(t *testing.T, checkout string, write func(name, content string)) {
				pickConflict(t, checkout,
					func() { snapGit(checkout, "mv", "file", "theirs name") }, func() { snapGit(checkout, "mv", "file", "ours name") })
				write("file", "written again\n")
			},
			status: "AM file\nA  \"theirs name\"",
			files:  []string{"file", "theirs name"},
			notice: "file (and 2 more)",
		},
	}
	for name, conflict := range conflicts {
		for _, mode := range []string{"live", "live linked worktree with autocrlf", "stopped"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := newSnapRepo(t)
				linked := mode == "live linked worktree with autocrlf"
				for file, content := range map[string]string{"other": "other\n", "staged": "base\n", "binary": "base\x00"} {
					snapMustDo(os.WriteFile(filepath.Join(r.checkout, file), []byte(content), 0o644))
				}
				snapGit(r.checkout, "add", ".")
				snapGit(r.checkout, "commit", "-m", "files")
				snapGit(r.checkout, "push", "origin", "main")
				tree := ""
				if linked {
					snapGit(r.checkout, "config", "core.autocrlf", "true")
					tree = "linked"
					snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, tree))
				}
				checkout := filepath.Join(r.checkout, tree)
				conflict.make(t, checkout, func(name, content string) {
					snapMustDo(os.WriteFile(filepath.Join(checkout, name), []byte(content), 0o644))
				})
				indexPath := snapMust(gitPath(fileGit{}, checkout, "index"))
				index := snapMust(os.ReadFile(indexPath))

				var snapshot WorkspaceSnapshot
				if mode == "stopped" {
					snapshot = r.capture(CheckoutOwnershipManaged())
				} else {
					snapshot = snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"),
						nil, nil, nil, false, true))
				}

				if !bytes.Equal(index, snapMust(os.ReadFile(indexPath))) {
					t.Fatal("capture rewrote the index")
				}
				uncommitted, skipped := snapshot.Metadata.HasUncommittedState, snapshot.Metadata.WorkingStateSkipped
				if linked {
					uncommitted, skipped = snapshot.Metadata.Worktrees[0].HasUncommittedState, snapshot.Metadata.Worktrees[0].WorkingStateSkipped
				}
				if !uncommitted || skipped {
					t.Fatalf("uncommitted %v, skipped %v", uncommitted, skipped)
				}
				notice := "conflicted: " + conflict.notice
				if linked {
					notice = "conflicted: " + gitJoin(tree, conflict.notice)
				}
				if !slices.ContainsFunc(snapshot.Metadata.Notices, func(text string) bool { return strings.HasSuffix(text, notice) }) {
					t.Fatalf("no notice ends with %q: %q", notice, snapshot.Metadata.Notices)
				}
				restored := r.provision("restored")
				if linked {
					snapGit(restored, "config", "core.autocrlf", "true")
				}
				if notices := snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored)); len(notices) != 0 {
					t.Fatalf("%q", notices)
				}
				restored = filepath.Join(restored, tree)
				if got := snapGit(restored, "status", "--porcelain", "--untracked-files=no"); got != conflict.status {
					t.Fatalf("restored status:\n%s\nwant:\n%s", got, conflict.status)
				}
				for _, file := range conflict.files {
					want := snapMust(os.ReadFile(filepath.Join(checkout, file)))
					if got := snapMust(os.ReadFile(filepath.Join(restored, file))); !bytes.Equal(got, want) {
						t.Fatalf("restored %s is %q, want %q", file, got, want)
					}
				}
			})
		}
	}
}

// A capture during a Git operation (#2505) keeps the uncommitted changes to
// tracked files, and the edits Git set aside, but not the operation.
func TestCaptureKeepsEditsDuringAGitOperation(t *testing.T) {
	t.Parallel()
	write := func(checkout, name, content string) {
		snapMustDo(os.WriteFile(filepath.Join(checkout, name), []byte(content), 0o644))
	}
	stop := func(arguments ...string) func(string) {
		return func(checkout string) {
			if snapMust(runGit(fileGit{}, checkout, arguments, nil)).Status == 0 {
				panic(fmt.Sprintf("git %q did not stop", arguments))
			}
		}
	}
	patch := func(checkout string) string {
		return snapGit(checkout, "format-patch", "-1", "-o", filepath.Join(filepath.Dir(checkout), "patches"), "side")
	}
	// Git has the reftable format since 2.45. An older Git runs the same steps
	// on the files format.
	var inReftable []string
	version, known := core.ParseGitVersion(snapGit(t.TempDir(), "version"))
	if known && slices.Compare(version[:], []uint32{2, 45, 0}) >= 0 {
		inReftable = []string{"--ref-format=reftable"}
	}
	orphan := func(checkout string) {
		snapGit(checkout, "checkout", "--orphan", "unborn")
		snapGit(checkout, "rm", "-rf", ".")
	}
	for name, test := range map[string]struct {
		kind  GitOperationKind
		start func(checkout string)
		// conflict is the restored status of the conflicted "file".
		conflict string
		// before is an edit that Git sets aside when the operation starts.
		before bool
		// format is how the repository keeps its refs.
		format []string
	}{
		"merge":           {kind: core.GitOperationKindMerge, start: stop("merge", "side"), conflict: " M file"},
		"merge autostash": {kind: core.GitOperationKindMerge, start: stop("merge", "--autostash", "side"), conflict: " M file", before: true},
		// #2695: a squash leaves MERGE_AUTOSTASH without MERGE_HEAD, even on success.
		"squash autostash":               {kind: core.GitOperationKindMerge, start: stop("merge", "--squash", "--autostash", "side"), conflict: " M file", before: true},
		"squash autostash in a reftable": {kind: core.GitOperationKindMerge, start: stop("merge", "--squash", "--autostash", "side"), conflict: " M file", before: true, format: inReftable},
		"clean squash autostash": {kind: core.GitOperationKindMerge, before: true, start: func(checkout string) {
			snapGit(checkout, "merge", "--squash", "--autostash", "side~1")
		}},
		"merge with a directory at the conflict": {kind: core.GitOperationKindMerge, conflict: " D file", start: func(checkout string) {
			stop("merge", "side")(checkout)
			replaceWithDirectory(checkout, "file")
		}},
		"rebase merge": {kind: core.GitOperationKindRebase, start: stop("rebase", "--merge", "side"), conflict: " M file"},
		"rebase apply": {kind: core.GitOperationKindRebase, start: stop("rebase", "--apply", "side"), conflict: " M file"},
		"rebase merge autostash": {kind: core.GitOperationKindRebase, start: stop("rebase", "--merge", "--autostash", "side"),
			conflict: " M file", before: true},
		"rebase apply autostash": {kind: core.GitOperationKindRebase, start: stop("rebase", "--apply", "--autostash", "side"),
			conflict: " M file", before: true},
		"cherry-pick":        {kind: core.GitOperationKindCherryPick, start: stop("cherry-pick", "side", "side~1"), conflict: " M file"},
		"cherry-pick unborn": {kind: core.GitOperationKindCherryPick, conflict: "A  file", start: func(checkout string) { orphan(checkout); stop("cherry-pick", "side")(checkout) }},
		"revert":             {kind: core.GitOperationKindRevert, start: stop("revert", "HEAD~1"), conflict: " M file"},
		"merge autostash in a reftable": {kind: core.GitOperationKindMerge, start: stop("merge", "--autostash", "side"),
			conflict: " M file", before: true, format: inReftable},
		"cherry-pick in a reftable": {kind: core.GitOperationKindCherryPick, start: stop("cherry-pick", "side"), conflict: " M file", format: inReftable},
		"revert in a reftable":      {kind: core.GitOperationKindRevert, start: stop("revert", "HEAD~1"), conflict: " M file", format: inReftable},
		"am":                        {kind: core.GitOperationKindAm, start: func(checkout string) { stop("am", patch(checkout))(checkout) }},
		"am three-way":              {kind: core.GitOperationKindAm, conflict: " M file", start: func(checkout string) { stop("am", "--3way", patch(checkout))(checkout) }},
		"am unborn":                 {kind: core.GitOperationKindAm, start: func(checkout string) { path := patch(checkout); orphan(checkout); stop("am", path)(checkout) }},
		"bisect": {kind: core.GitOperationKindBisect, start: func(checkout string) {
			snapGit(checkout, "bisect", "start", "HEAD", "HEAD~3")
		}},
	} {
		for _, mode := range []string{"live", "live linked worktree", "live raw", "stopped raw"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				// Short, for the linked worktree's Git directory on Windows.
				r := newSnapRepoIn(core.ShortTempDir(t), "sha1", test.format...)
				for _, file := range []string{"other", "both", "gone", "dropped"} {
					write(r.checkout, file, "base\n")
				}
				snapGit(r.checkout, "add", ".")
				snapGit(r.checkout, "commit", "-m", "files")
				snapGit(r.checkout, "push", "origin", "main")
				snapGit(r.checkout, "checkout", "-b", "side")
				write(r.checkout, "clean", "clean\n")
				snapGit(r.checkout, "add", "clean")
				snapGit(r.checkout, "commit", "-m", "clean")
				r.commit("side\n")
				snapGit(r.checkout, "checkout", "main")
				r.commit("one\n")
				r.commit("two\n")
				// Operations that leave file clean restore it through Git checkout.
				r.commit(checkedOut(t, r.checkout, "file", []byte("three\n")))
				tree := ""
				if mode == "live linked worktree" {
					tree = "lane"
					snapGit(r.checkout, "worktree", "add", "-b", "lane", filepath.Join(r.checkout, tree))
				}
				checkout := filepath.Join(r.checkout, tree)
				// A branch or tag with the name of an operation's own ref says
				// nothing about an operation, even when it could be a stash.
				unrelated := snapGit(checkout, "commit-tree", "-p", "main", "-p", "side", "-m", "unrelated", "main^{tree}")
				for _, own := range []string{"MERGE_AUTOSTASH", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
					snapGit(checkout, "update-ref", "refs/heads/"+own, unrelated)
					snapGit(checkout, "update-ref", "refs/tags/"+own, unrelated)
				}
				if op, err := operation(fileGit{}, checkout, CheckoutKey{}); err != nil || op != nil {
					t.Fatalf("operation %v %v before one started", op, err)
				}
				if test.before {
					write(checkout, "other", "set aside\n")
				}
				test.start(checkout)
				head := snapMust(readHead(fileGit{}, checkout))
				if head.Commit == "" {
					write(checkout, "other", "base\n")
					write(checkout, "gone", "base\n")
					snapGit(checkout, "add", "other", "gone")
				} else {
					snapGit(checkout, "rm", "--cached", "dropped")
					write(checkout, "dropped", "edited after it was dropped\n")
				}
				write(checkout, "other", "unstaged\r\nmixed\n")
				write(checkout, "new", "staged\n")
				write(checkout, "both", "staged\n")
				snapGit(checkout, "add", "new", "both")
				write(checkout, "both", "staged and edited\n")
				snapMustDo(os.Remove(filepath.Join(checkout, "gone")))

				status := func(checkout string) string {
					var lines []string
					for line := range strings.SplitSeq(snapGit(checkout, "status", "--porcelain", "--untracked-files=no"), "\n") {
						if !strings.HasSuffix(line, " file") {
							lines = append(lines, line)
						}
					}
					return strings.Join(lines, "\n")
				}
				files := func(checkout string) map[string]string {
					contents := map[string]string{}
					for _, file := range []string{"file", "other", "both", "gone", "dropped", "new", "clean"} {
						contents[file] = string(readOptional(filepath.Join(checkout, file)))
					}
					return contents
				}
				wantStatus, wantFiles := status(checkout), files(checkout)
				before := rawState(r.checkout, []string{tree})

				var snapshot WorkspaceSnapshot
				if mode == "stopped raw" {
					snapshot = r.capture(CheckoutOwnershipRaw(nil))
				} else {
					snapshot = snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"),
						nil, nil, nil, false, mode != "live raw"))
				}

				if !reflect.DeepEqual(rawState(r.checkout, []string{tree}), before) {
					t.Fatal("capture changed the checkout")
				}
				if op, err := operation(fileGit{}, checkout, CheckoutKey{}); err != nil || op == nil || op.Kind != test.kind {
					t.Fatalf("operation %v %v, want %v", op, err, test.kind)
				}
				uncommitted, skipped := snapshot.Metadata.HasUncommittedState, snapshot.Metadata.WorkingStateSkipped
				if tree != "" {
					uncommitted, skipped = snapshot.Metadata.Worktrees[0].HasUncommittedState, snapshot.Metadata.Worktrees[0].WorkingStateSkipped
				}
				if !uncommitted || skipped {
					t.Fatalf("uncommitted %v, skipped %v", uncommitted, skipped)
				}
				key := CheckoutKey{CheckoutPath: tree}
				if mode == "stopped raw" {
					key.RepositoryID = "workspace"
				}
				named := "(" + key.DisplayLabel(test.kind.String()) + ")"
				if !slices.ContainsFunc(snapshot.Metadata.Notices, func(text string) bool { return strings.Contains(text, named) }) {
					t.Fatalf("no notice names %q: %q", named, snapshot.Metadata.Notices)
				}
				if len(snapshot.Metadata.Stash) != 0 != test.before {
					t.Fatalf("stash %+v", snapshot.Metadata.Stash)
				}
				if test.before {
					origin := snapGit(r.checkout, "rev-parse", "origin/main")
					_, count, err := PreviewSnapshotHistory(fileGit{}, r.checkout, CheckoutOwnershipRaw(nil), []string{origin})
					// The unrelated commit reaches both branches. The captured
					// autostash adds its own commit and its index parent (#2573).
					want := snapGit(r.checkout, "rev-list", "--count", unrelated, snapshot.Metadata.Stash[0].Commit, "^"+origin)
					if err != nil || fmt.Sprint(count) != want {
						t.Fatalf("preview commits outside origin = %d, %v, want %s including autostash and index", count, err, want)
					}
				}
				restored := r.provision("restored")
				if notices := snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored)); len(notices) != 0 {
					t.Fatalf("%q", notices)
				}
				restored = filepath.Join(restored, tree)
				if got := snapMust(readHead(fileGit{}, restored)); got != head {
					t.Fatalf("restored HEAD %+v, want %+v", got, head)
				}
				if got := files(restored); !maps.Equal(got, wantFiles) {
					t.Fatalf("restored files %q, want %q", got, wantFiles)
				}
				if got := status(restored); got != wantStatus {
					t.Fatalf("restored status:\n%s\nwant:\n%s", got, wantStatus)
				}
				if got := snapGit(restored, "status", "--porcelain", "--untracked-files=no", "file"); got != test.conflict {
					t.Fatalf("restored conflict %q, want %q", got, test.conflict)
				}
				if op, err := operation(fileGit{}, restored, CheckoutKey{}); err != nil || op != nil {
					t.Fatalf("restored operation %v %v", op, err)
				}
				stash := ""
				if test.before {
					if !strings.Contains(snapGit(restored, "stash", "list"), "autostash") || !strings.Contains(strings.Join(snapshot.Metadata.Notices, "\n"), "autostash") {
						t.Fatalf("missing autostash or notice: %q", snapshot.Metadata.Notices)
					}
					stash = snapGit(restored, "show", "stash@{0}:other")
				}
				if test.before != (stash == "set aside") {
					t.Fatalf("restored stash %q", stash)
				}
			})
		}
	}
}

// MERGE_AUTOSTASH names the edits Git set aside for a merge in progress. It can
// also hold nothing usable, which must fail neither the capture nor the restore.
func TestCaptureKeepsOnlyUsableEditsThatGitSetAside(t *testing.T) {
	t.Parallel()
	const notice = "Edits that Git set aside when the operation started were saved in the stash, as \"autostash\"."
	stopMerge := func(checkout string) {
		if snapMust(runGit(fileGit{}, checkout, []string{"merge", "--autostash", "side"}, nil)).Status == 0 {
			panic("the merge did not stop")
		}
	}
	for name, test := range map[string]struct {
		// content is what MERGE_AUTOSTASH holds; nil leaves Git's own.
		content func(r *snapRepo, commit string) string
		// prepare changes the checkout once Git set the edits aside.
		prepare func(r *snapRepo, commit string)
		runner  GitCommandRunner
		message string
		noticed bool
		skipped bool
	}{
		"set aside":                  {message: "autostash", noticed: true},
		"set aside while HEAD moves": {message: "autostash", noticed: true, skipped: true, runner: &liveCaptureWriter{}},
		"set aside in two checkouts": {message: "autostash", noticed: true, prepare: func(r *snapRepo, commit string) {
			lane := filepath.Join(r.checkout, "lane")
			snapGit(r.checkout, "worktree", "add", "-b", "lane", lane)
			stopMerge(lane)
			snapMustDo(os.WriteFile(snapGit(lane, "rev-parse", "--path-format=absolute", "--git-path", "MERGE_AUTOSTASH"), []byte(commit+"\n"), 0o644))
		}},
		"stashed already": {message: "kept", prepare: func(r *snapRepo, commit string) {
			snapGit(r.checkout, "stash", "store", "-m", "kept", commit)
		}},
		"empty":          {content: func(*snapRepo, string) string { return "" }},
		"cut short":      {content: func(_ *snapRepo, commit string) string { return commit[:20] }},
		"a branch name":  {content: func(*snapRepo, string) string { return "main\n" }},
		"not a commit":   {content: func(r *snapRepo, _ string) string { return snapGit(r.checkout, "rev-parse", "main:other") + "\n" }},
		"not a stash":    {content: func(r *snapRepo, _ string) string { return snapGit(r.checkout, "rev-parse", "main") + "\n" }},
		"removed commit": {content: func(*snapRepo, string) string { return strings.Repeat("a", 40) + "\n" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepoIn(core.ShortTempDir(t), "sha1")
			other := filepath.Join(r.checkout, "other")
			snapMustDo(os.WriteFile(other, []byte("base\n"), 0o644))
			snapGit(r.checkout, "add", "other")
			snapGit(r.checkout, "commit", "-m", "other")
			snapGit(r.checkout, "push", "origin", "main")
			r.conflict()
			snapMustDo(os.WriteFile(other, []byte("set aside\n"), 0o644))
			stopMerge(r.checkout)
			path := filepath.Join(r.checkout, ".git", "MERGE_AUTOSTASH")
			commit := strings.TrimSpace(string(snapMust(os.ReadFile(path))))
			if test.prepare != nil {
				test.prepare(r, commit)
			}
			if test.content != nil {
				snapMustDo(os.WriteFile(path, []byte(test.content(r, commit)), 0o644))
			}
			runner := test.runner
			if runner == nil {
				runner = fileGit{}
			}
			snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(runner, r.checkout, filepath.Join(r.temp, "live"),
				nil, nil, nil, false, true))
			want := []SnapshotStashEntry{}
			if test.message != "" {
				want = append(want, SnapshotStashEntry{Commit: commit, Message: test.message})
			}
			if !slices.Equal(snapshot.Metadata.Stash, want) {
				t.Fatalf("stash %+v, want %+v", snapshot.Metadata.Stash, want)
			}
			if got := slices.Contains(snapshot.Metadata.Notices, notice); got != test.noticed || snapshot.Metadata.WorkingStateSkipped != test.skipped {
				t.Fatalf("skipped %v, notices %q", snapshot.Metadata.WorkingStateSkipped, snapshot.Metadata.Notices)
			}
			restored := r.provision("restored")
			snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))
			if test.message != "" && snapGit(restored, "show", "stash@{0}:other") != "set aside" {
				t.Fatal("the restored stash lost the edits")
			}
		})
	}
}

func TestLiveCaptureKeepsAConflictedSubmodule(t *testing.T) {
	t.Parallel()
	for name, deleted := range map[string]bool{"moved on both sides": false, "deleted by us and moved by them": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			module := newSnapRepo(t)
			directory := addSubmodule(r, module)
			// Neither commit contains the other, so Git cannot choose one.
			base := snapGit(directory, "rev-parse", "HEAD")
			commit := func(name string) string {
				snapGit(directory, "checkout", "--detach", base)
				snapGit(directory, "commit", "--allow-empty", "-m", name)
				snapGit(directory, "push", "origin", "HEAD:refs/heads/"+name)
				return snapGit(directory, "rev-parse", "HEAD")
			}
			theirs, want := commit("theirs"), commit("ours")
			move := func(commit string) func() {
				return func() { snapGit(directory, "checkout", "--detach", commit) }
			}
			// Deleting the submodule also deletes its registration, so a
			// restore keeps its commit but cannot check it out.
			ours, status := move(want), ""
			if deleted {
				ours, want, status = func() {
					snapGit(directory, "checkout", "--detach", base)
					snapGit(r.checkout, "rm", "sub")
				}, theirs, "AD sub"
			}
			pickConflict(t, r.checkout, move(theirs), ours)

			snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"),
				nil, nil, nil, false, true))

			if !snapshot.Metadata.HasUncommittedState {
				t.Fatal("a conflicted submodule counts as clean")
			}
			restored := r.provision("restored")
			if notices := snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored)); len(notices) != 0 {
				t.Fatalf("%q", notices)
			}
			if got := snapGit(restored, "status", "--porcelain"); got != status {
				t.Fatalf("restored status %q, want %q", got, status)
			}
			if got := snapGit(restored, "rev-parse", ":sub"); got != want {
				t.Fatalf("restored gitlink %s, want %s", got, want)
			}
			if !deleted {
				if got := snapGit(filepath.Join(restored, "sub"), "rev-parse", "HEAD"); got != want {
					t.Fatalf("restored submodule at %s, want %s", got, want)
				}
			}
		})
	}
}

// Hard-won: #2403: restoring a live copy of a raw checkout staged the deletion of every submodule.
func TestLiveCaptureRestoresTheSubmodulesOfTheIndex(t *testing.T) {
	t.Parallel()
	edit := func(checkout string) {
		snapMustDo(os.WriteFile(filepath.Join(checkout, "file"), []byte("edited\n"), 0o644))
	}
	for name, change := range map[string]struct {
		make func(checkout, next string)
		// ignored is whether .gitmodules tells Git to ignore the submodule.
		ignored bool
		// lost is whether a 3.15.0 capture left no trace of the change.
		lost bool
	}{
		"unchanged":         {make: func(string, string) {}},
		"file edited":       {make: func(checkout, _ string) { edit(checkout) }},
		"submodule deleted": {make: func(checkout, _ string) { snapGit(checkout, "rm", "sub") }},
		"only the gitlink deleted": {lost: true, make: func(checkout, _ string) {
			snapGit(checkout, "rm", "--cached", "sub")
		}},
		"only the gitlink moved": {lost: true, make: func(checkout, next string) {
			snapGit(checkout, "update-index", "--cacheinfo", "160000,"+next+",sub")
		}},
		// Git leaves an ignored submodule's change out of a stash it applies.
		"ignored gitlink deleted and edit staged": {ignored: true, make: func(checkout, _ string) {
			snapGit(checkout, "rm", "--cached", "sub")
			edit(checkout)
			snapGit(checkout, "add", "file")
		}},
	} {
		for mode, capture := range map[string]struct{ managed, cutoff, old bool }{
			"raw":                   {},
			"raw, saved by 3.15.0":  {old: true},
			"raw with a cutoff":     {cutoff: true},
			"managed":               {managed: true},
			"managed with a cutoff": {managed: true, cutoff: true},
		} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				// Windows limits the length of a Git directory's path.
				r := newSnapRepoIn(core.ShortTempDir(t), "sha1")
				module := newSnapRepoIn(core.ShortTempDir(t), "sha1")
				addSubmodule(r, module)
				if change.ignored {
					snapGit(r.checkout, "config", "-f", ".gitmodules", "submodule.sub.ignore", "all")
					snapGit(r.checkout, "commit", "-am", "ignore the submodule")
					snapGit(r.checkout, "push", "origin", "main")
				}
				snapGit(module.checkout, "commit", "--allow-empty", "-m", "next")
				next := snapGit(module.checkout, "rev-parse", "HEAD")
				snapGit(r.checkout, "worktree", "add", "--detach", "linked")
				trees := []string{".", "linked"}
				index := func(checkout string) string { return snapGit(checkout, "ls-files", "--stage") }
				want := map[string]string{}
				for _, tree := range trees {
					checkout := filepath.Join(r.checkout, tree)
					want[tree] = index(checkout)
					change.make(checkout, next)
					if !capture.old || !change.lost {
						want[tree] = index(checkout)
					}
				}
				var cutoff *[]string
				if capture.cutoff {
					cutoff = &[]string{snapGit(r.checkout, "rev-parse", "HEAD")}
				}
				snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"),
					nil, nil, cutoff, false, capture.managed))
				if capture.old {
					metadata := &snapshot.Metadata
					metadata.IndexGitlinks, metadata.HasUncommittedState = nil, metadata.WorkingState != nil
					for number := range metadata.Worktrees {
						tree := &metadata.Worktrees[number]
						tree.IndexGitlinks, tree.HasUncommittedState = nil, tree.WorkingState != nil
					}
				}
				saved := snapMust(json.Marshal(snapshot.Metadata))
				snapshot.Metadata = WorkspaceSnapshotMetadata{}
				snapMustDo(json.Unmarshal(saved, &snapshot.Metadata))

				restored := r.provision("restored")
				snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))

				for _, tree := range trees {
					if got := index(filepath.Join(restored, tree)); got != want[tree] {
						t.Errorf("the restored index of %s:\n%s\nwant:\n%s", tree, got, want[tree])
					}
				}
			})
		}
	}
}

// captureAndRestore restores a stopped or a live capture of r into a new
// clone that configure has set up.
func captureAndRestore(r *snapRepo, live bool, configure func(checkout string)) (string, error) {
	var snapshot WorkspaceSnapshot
	if live {
		snapshot = snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"),
			nil, nil, nil, false, true))
	} else {
		snapshot = r.capture(CheckoutOwnershipManaged())
	}
	restored := r.provision("restored")
	configure(restored)
	_, err := RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored)
	return restored, err
}

// Hard-won: #2437: with a staged change to an ignored submodule and nothing else staged, git stash apply made an empty patch and refused it.
func TestAStagedChangeToAnIgnoredSubmoduleRestoresWithAnUnstagedEdit(t *testing.T) {
	t.Parallel()
	const edited = "first\r\nsecond\nedited\n"
	for change, stage := range map[string]func(checkout, next string){
		"moved": func(checkout, next string) {
			snapGit(checkout, "update-index", "--cacheinfo", "160000,"+next+",sub")
		},
		"removed": func(checkout, _ string) { snapGit(checkout, "rm", "--cached", "sub") },
	} {
		for _, tracked := range []bool{true, false} {
			for _, live := range []bool{false, true} {
				for _, autocrlf := range []string{"false", "true"} {
					t.Run(fmt.Sprintf("%s/in .gitmodules=%t/live=%t/autocrlf=%s", change, tracked, live, autocrlf), func(t *testing.T) {
						t.Parallel()
						// Windows limits the length of a Git directory's path.
						r := newSnapRepoIn(core.ShortTempDir(t), "sha1")
						module := newSnapRepoIn(core.ShortTempDir(t), "sha1")
						addSubmodule(r, module)
						configure := func(checkout string) {
							snapGit(checkout, "config", "core.autocrlf", autocrlf)
							if !tracked {
								snapGit(checkout, "config", "submodule.sub.ignore", "all")
							}
						}
						if tracked {
							snapGit(r.checkout, "config", "-f", ".gitmodules", "submodule.sub.ignore", "all")
							snapGit(r.checkout, "commit", "-am", "ignore the submodule")
							snapGit(r.checkout, "push", "origin", "main")
						}
						configure(r.checkout)
						snapGit(module.checkout, "commit", "--allow-empty", "-m", "next")
						snapGit(module.checkout, "push", "origin", "main")
						next := snapGit(module.checkout, "rev-parse", "HEAD")
						snapGit(r.checkout, "worktree", "add", "--detach", "linked")
						trees := []string{".", "linked"}
						state := func(checkout string) string {
							return snapGit(checkout, "ls-files", "--stage") + "\n" +
								snapGit(checkout, "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=all")
						}
						want := map[string]string{}
						for _, tree := range trees {
							checkout := filepath.Join(r.checkout, tree)
							stage(checkout, next)
							snapMustDo(os.WriteFile(filepath.Join(checkout, "file"), []byte(edited), 0o644))
							want[tree] = state(checkout)
						}

						restored, err := captureAndRestore(r, live, configure)
						if err != nil {
							t.Fatal(err)
						}

						for _, tree := range trees {
							checkout := filepath.Join(restored, tree)
							if got := state(checkout); got != want[tree] {
								t.Errorf("the restored index and status of %s:\n%s\nwant:\n%s", tree, got, want[tree])
							}
							if got := string(snapMust(os.ReadFile(filepath.Join(checkout, "file")))); got != edited {
								t.Errorf("the restored file of %s = %q, want %q", tree, got, edited)
							}
						}
					})
				}
			}
		}
	}
}

// Hard-won: #2437: Git reports a committed CRLF file under eol=crlf as modified straight after checkout, so git stash apply refused an unstaged edit of it.
func TestAnUnstagedEditOfACommittedCrlfFileRestores(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("live=%t", live), func(t *testing.T) {
			t.Parallel()
			r := newSnapRepoIn(core.ShortTempDir(t), "sha1")
			file := filepath.Join(r.checkout, "file")
			snapGit(r.checkout, "config", "core.autocrlf", "false")
			snapMustDo(os.WriteFile(file, []byte("first\r\nsecond\r\n"), 0o644))
			snapGit(r.checkout, "commit", "-am", "commit CRLF")
			snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".gitattributes"), []byte("file text eol=crlf\n"), 0o644))
			snapGit(r.checkout, "add", ".gitattributes")
			snapGit(r.checkout, "commit", "-m", "attributes")
			snapGit(r.checkout, "push", "origin", "main")
			const edited = "first\r\nedited\r\n"
			snapMustDo(os.WriteFile(file, []byte(edited), 0o644))

			restored, err := captureAndRestore(r, live, func(string) {})
			if err != nil {
				t.Fatal(err)
			}
			if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != edited {
				t.Fatalf("the restored file = %q, want %q", got, edited)
			}
			if got, want := snapGit(restored, "status", "--porcelain"), snapGit(r.checkout, "status", "--porcelain"); got != want {
				t.Fatalf("the restored status = %q, want %q", got, want)
			}
		})
	}
}

func TestLiveCaptureOriginExclusionsAndOfflineNotice(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	r.commit("upstream")
	snapGit(r.checkout, "push", "origin", "main")
	old := snapGit(r.checkout, "rev-parse", "HEAD")
	snapGit(r.origin, "update-ref", "refs/heads/main", snapGit(r.checkout, "rev-parse", "HEAD^"))
	snap := snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil))
	if slices.Contains(snap.Metadata.Prerequisites, old) {
		t.Fatalf("prerequisites %q contain the commit origin no longer has", snap.Metadata.Prerequisites)
	}
	restored := r.provision("rewritten")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snap, restored))
	snapGit(r.checkout, "remote", "set-url", "origin", "/missing-origin")
	snap = snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "offline"), nil, nil))
	if !slices.ContainsFunc(snap.Metadata.Notices, func(notice string) bool { return strings.Contains(notice, "stale") }) {
		t.Fatalf("notices %q", snap.Metadata.Notices)
	}
	snapGit(r.checkout, "remote", "set-url", "origin", "../origin.git")
	snap = snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "relative"), nil, nil))
	// `..` resolves through the filesystem, so compare canonical paths (a
	// temporary directory can sit under a symlink, as on macOS).
	origin := snapMust(core.Canonicalize(r.origin))
	if snap.Metadata.OriginURL == nil || *snap.Metadata.OriginURL != origin {
		t.Fatalf("origin URL %v, want %q", snap.Metadata.OriginURL, origin)
	}
	snapMustDo(os.Rename(r.checkout, filepath.Join(r.temp, "retired")))
	relativeRestored := r.provision("relative-restored")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snap, relativeRestored))
}

func captureRecordedOrigin(r *snapRepo, live bool) (WorkspaceSnapshot, error) {
	dir := filepath.Join(r.temp, "snapshot")
	if live {
		return CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, dir, nil, nil)
	}
	return CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), dir, anyConsent(), nil)
}

func TestCaptureRecordsAliasForGlobalHomeRelativeInsteadOf(t *testing.T) {
	t.Run("literal tilde directory", func(t *testing.T) {
		// Only live capture can keep a mirror inside the checkout.
		r := newSnapRepo(t)
		mirror := filepath.Join(r.checkout, "~", "mirror.git")
		snapMustDo(os.Mkdir(filepath.Dir(mirror), 0o755))
		snapMustDo(os.Rename(r.origin, mirror))
		snapGit(r.checkout, "remote", "set-url", "origin", "./~/mirror.git")
		snapshot, err := captureRecordedOrigin(r, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshot.Metadata.OriginURL; got == nil || !filepath.IsAbs(*got) || snapMust(core.Canonicalize(*got)) != snapMust(core.Canonicalize(mirror)) {
			t.Fatalf("origin %v should point to %q", got, mirror)
		}
	})
	for _, alias := range []string{"mirror:mirror.git", "mirror"} {
		for _, live := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/live=%t", alias, live), func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
				r := newSnapRepoIn(home, "sha1")
				mirror := filepath.Join(home, "mirror.git")
				snapMustDo(os.Rename(r.origin, mirror))
				r.origin = mirror
				want := alias
				const resolved = "~/mirror.git"
				if alias == "mirror" {
					snapGit(r.checkout, "config", "--global", "url.~/mirror.git.insteadOf", alias)
					want = resolved
				} else {
					snapGit(r.checkout, "config", "--global", "url.~/.insteadOf", "mirror:")
				}
				snapGit(r.checkout, "remote", "set-url", "origin", alias)
				if got := snapGit(r.checkout, "remote", "get-url", "origin"); got != resolved {
					t.Fatalf("Git resolved origin to %q, want %q", got, resolved)
				}
				main := snapGit(r.checkout, "ls-remote", "--exit-code", "origin", "refs/heads/main")
				snapshot, err := captureRecordedOrigin(r, live)
				if err != nil {
					t.Fatal(err)
				}
				if got := snapshot.Metadata.OriginURL; got == nil {
					t.Fatal("capture omitted origin")
				} else if *got != want {
					t.Fatalf("capture recorded %q, want %q", *got, want)
				}
				restored := r.restore(snapshot)
				if got := snapGit(restored, "ls-remote", "--exit-code", "origin", "refs/heads/main"); got != main {
					t.Fatalf("restored origin main %q, want %q", got, main)
				}
			})
		}
	}
}

func requireRewriteRefusal(t *testing.T, err error) {
	t.Helper()
	var refusal core.Refusal
	if !errors.As(err, &refusal) || refusal.Kind() != core.RefusalKindUnusable || !strings.Contains(err.Error(), "rewrites") {
		t.Fatalf("want unusable origin refusal naming rewrites, got %v", err)
	}
}

func TestCaptureRecordsAbsoluteOriginWithParentTraversal(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		t.Run(fmt.Sprintf("redirect=%t", redirect), func(t *testing.T) {
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), ".gitconfig"))
			r := newSnapRepo(t)
			// Preserve the literal .. and let Git find origin.git by suffix.
			literal := r.checkout + filepath.FromSlash("/../origin")
			snapGit(r.checkout, "remote", "set-url", "origin", literal)
			if redirect {
				origin := filepath.Join(snapMust(core.Canonicalize(r.temp)), "origin")
				snapGit(r.checkout, "config", "--global", "url."+origin+".other.insteadOf", origin)
			}
			_, err := captureRecordedOrigin(r, true)
			if redirect {
				requireRewriteRefusal(t, err)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCaptureRecordsAbsoluteOriginForRelativeInsteadOf(t *testing.T) {
	for _, rewrite := range []string{"relative", "self", "local redirect", "global redirect", "helper redirect"} {
		for _, live := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/live=%t", rewrite, live), func(t *testing.T) {
				t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), ".gitconfig"))
				r := newSnapRepo(t)
				origin := snapMust(core.Canonicalize(r.origin))
				snapGit(r.checkout, "remote", "set-url", "origin", "mirror:origin.git")
				scope := "--local"
				if rewrite == "global redirect" {
					scope = "--global"
				}
				snapGit(r.checkout, "config", scope, "url.../.insteadOf", "mirror:")
				if rewrite == "helper redirect" {
					t.Setenv("GIT_CONFIG_COUNT", "1")
					t.Setenv("GIT_CONFIG_KEY_0", "url.https::https://host/repo?token=secret.insteadOf")
					t.Setenv("GIT_CONFIG_VALUE_0", origin)
				} else if rewrite != "relative" {
					destination := origin
					if rewrite != "self" {
						destination = origin + ".other"
					}
					snapGit(r.checkout, "config", scope, "url."+destination+".insteadOf", origin)
				}
				if got := snapGit(r.checkout, "remote", "get-url", "origin"); got != "../origin.git" {
					t.Fatalf("Git resolved origin to %q", got)
				}
				snapshot, err := captureRecordedOrigin(r, live)
				if strings.HasSuffix(rewrite, " redirect") {
					requireRewriteRefusal(t, err)
					if rewrite == "helper redirect" && (strings.Contains(err.Error(), "https") || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "origin.git")) {
						t.Fatal("rewrite refusal exposed an origin URL or secret")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := snapshot.Metadata.OriginURL; got == nil {
					t.Fatal("capture omitted origin")
				} else if *got != origin {
					t.Fatalf("capture recorded %q, want %q", *got, origin)
				}
				restored := r.restore(snapshot)
				if got := snapMust(core.Canonicalize(snapGit(restored, "remote", "get-url", "origin"))); got != origin {
					t.Fatalf("restored origin %q, want %q", got, origin)
				}
			})
		}
	}
}

func TestRecordedOriginResolutionKeepsNetworkURLsVerbatim(t *testing.T) {
	t.Parallel()
	checkout := "/srv/session/checkout"
	origin := "https://example.invalid/repo.git"
	got, err := ResolveRecordedOrigin(origin, checkout)
	if err != nil {
		t.Fatal(err)
	}
	if want := (RecordedOriginNetwork{Value: origin}); got != want {
		t.Fatalf("%+v != %+v", got, want)
	}
}

// liveCaptureWriter commits to the repository once, right after the first
// commit of the working state, the way a running agent writes during a live capture.
type liveCaptureWriter struct{ written atomic.Bool }

func (w *liveCaptureWriter) Run(repo string, command *GitCommand) (GitOutput, error) {
	output, err := fileGit{}.Run(repo, command)
	if err != nil {
		return GitOutput{}, err
	}
	if slices.Contains(command.Arguments, "commit-tree") && !w.written.Swap(true) {
		snapMustDo(os.WriteFile(filepath.Join(repo, "file"), []byte("writer"), 0o644))
		snapGit(repo, "commit", "-am", "writer")
	}
	return output, nil
}

func (w *liveCaptureWriter) RunToFile(repo string, command *GitCommand, file *os.File) (GitOutput, error) {
	return fileGit{}.RunToFile(repo, command, file)
}

type liveIndexWriter struct {
	fileGit
	written atomic.Bool
}

func (w *liveIndexWriter) Run(repo string, command *GitCommand) (GitOutput, error) {
	out, err := w.fileGit.Run(repo, command)
	if err == nil && slices.Contains(command.Arguments, "ls-files") && slices.Contains(command.Arguments, "--stage") && !w.written.Swap(true) {
		snapGit(repo, "rm", "--cached", "-f", "file")
	}
	return out, err
}

// Hard-won: #2316. The index can change between reading the gitlinks and recording the staged tree.
func TestLiveCaptureUsesOneIndexForGitlinksAndEdits(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("staged"), 0o644))
	snapGit(r.checkout, "add", "file")
	writer := &liveIndexWriter{}
	snapshot := snapMust(CaptureLiveWorkspaceSnapshot(writer, r.checkout, filepath.Join(r.temp, "live"), nil, nil))
	if !writer.written.Load() {
		t.Fatal("the writer did not replace the index")
	}
	restored := r.provision("index-restored")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))
	if got := snapGit(restored, "show", ":file"); got != "staged" {
		t.Fatalf("restored staged contents = %q", got)
	}
}

func TestLiveCaptureWriterKeepsPinnedRefs(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("dirty"), 0o644))
	head := snapMust(readHead(fileGit{}, r.checkout))
	snap := snapMust(CaptureLiveWorkspaceSnapshot(&liveCaptureWriter{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil))
	if snap.Metadata.Head != head {
		t.Fatalf("head %+v != %+v", snap.Metadata.Head, head)
	}
	if !snap.Metadata.WorkingStateSkipped {
		t.Fatal("a HEAD that moved during capture kept its working state")
	}
	if snap.Metadata.WorkingState != nil {
		t.Fatalf("working state %q", *snap.Metadata.WorkingState)
	}
	restored := r.provision("writer-restored")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snap, restored))
	if got := snapMust(readHead(fileGit{}, restored)); got != head {
		t.Fatalf("restored head %+v != %+v", got, head)
	}
}

func addSubmodule(root *snapRepo, module *snapRepo) string {
	snapGit(root.checkout, "submodule", "add", module.origin, "sub")
	snapGit(root.checkout, "commit", "-am", "registered submodule")
	snapGit(root.checkout, "push", "origin", "main")
	return filepath.Join(root.checkout, "sub")
}

type checkoutState struct {
	head    SnapshotHead
	index   string
	tracked string
}

type snapState struct {
	refs      map[string]string
	stash     [][3]string
	checkouts map[string]checkoutState
}

func trackedFiles(path string) string {
	// Compare canonical tracked file data through a private index. Module
	// commit positions and missing/uninitialized directory placeholders
	// follow native update/checkout and are declared topology losses.
	links := snapMust(snapshotIndexGitlinks(fileGit{}, path))
	index := snapMust(privateIndex(fileGit{}, path))
	defer index.remove()
	env := [][2]string{{"GIT_INDEX_FILE", index.path}}
	run := func(arguments []string, stdin []byte) []byte {
		output := snapMust(fileGit{}.Run(path, &GitCommand{Arguments: arguments, Env: env, Stdin: stdin}))
		if output.Status != 0 {
			panic(checkpointLossy(output.Stderr))
		}
		return output.Stdout
	}
	run([]string{"add", "-u"}, nil)
	var normalized []byte
	for _, link := range links {
		topology := true
		metadata, err := os.Lstat(filepath.Join(path, link.Path))
		switch {
		case err == nil:
			topology = metadata.IsDir()
		case errors.Is(err, os.ErrNotExist):
		default:
			panic(err)
		}
		if topology {
			normalized = append(normalized, fmt.Sprintf("160000 %s\t%s\x00", link.Commit, snapMust(slashPath(link.Path)))...)
		}
	}
	if len(normalized) > 0 {
		run([]string{"update-index", "-z", "--index-info"}, normalized)
	}
	return strings.TrimRight(string(run([]string{"write-tree"}, nil)), "\n")
}

func snapshotState(path string, checkoutPaths []string) snapState {
	refs := map[string]string{}
	for _, line := range gitLines(snapGit(path, "for-each-ref", "--format=%(refname) %(objectname)")) {
		name, oid, _ := strings.Cut(line, " ")
		if name != "refs/stash" {
			refs[name] = oid
		}
	}
	stash := [][3]string{}
	for _, entry := range snapMust(readStash(fileGit{}, path)) {
		stash = append(stash, [3]string{
			snapGit(path, "rev-parse", entry.Commit+"^{tree}"),
			snapGit(path, "rev-parse", entry.Commit+"^2^{tree}"),
			entry.Message,
		})
	}
	checkouts := map[string]checkoutState{}
	for _, relative := range checkoutPaths {
		directory := gitJoin(path, relative)
		checkouts[relative] = checkoutState{
			head:    snapMust(readHead(fileGit{}, directory)),
			index:   snapGit(directory, "write-tree"),
			tracked: trackedFiles(directory),
		}
	}
	return snapState{refs: refs, stash: stash, checkouts: checkouts}
}

type rawSnapState struct {
	refs      []byte
	indexes   [][]byte
	stash     []SnapshotStashEntry
	fetchHead []byte
}

func readOptional(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

func rawState(root string, paths []string) rawSnapState {
	state := rawSnapState{
		refs:  snapMust(runGit(fileGit{}, root, []string{"for-each-ref", "--format=%(refname) %(objectname) %(symref)"}, nil)).Stdout,
		stash: snapMust(readStash(fileGit{}, root)),
	}
	for _, path := range paths {
		state.indexes = append(state.indexes, readOptional(snapMust(gitPath(fileGit{}, gitJoin(root, path), "index"))))
	}
	state.fetchHead = readOptional(snapMust(gitPath(fileGit{}, root, "FETCH_HEAD")))
	return state
}

type snapGenerator uint64

func (g *snapGenerator) next() uint64 {
	*g ^= *g << 13
	*g ^= *g >> 7
	*g ^= *g << 17
	return uint64(*g)
}

func generatedCommands(root string, paths []string, seed uint64) {
	generator := snapGenerator(seed)
	for step := 0; step < 18; step++ {
		directory := gitJoin(root, paths[generator.next()%uint64(len(paths))])
		switch generator.next() % 11 {
		case 0, 1:
			snapMustDo(os.WriteFile(filepath.Join(directory, "file"), fmt.Appendf(nil, "seed %d step %d\nsecond\nthird\n", seed, step), 0o644))
			snapGit(directory, "add", "file")
			if step%2 == 0 {
				snapMustDo(os.WriteFile(filepath.Join(directory, "file"), fmt.Appendf(nil, "seed %d step %d\nsecond\nunstaged\n", seed, step), 0o644))
			}
		case 2:
			snapGit(directory, "add", "-u")
			snapGit(directory, "commit", "--allow-empty", "-m", fmt.Sprintf("generated %d", step))
		case 3:
			snapStash(directory, step%3 == 0, fmt.Sprintf("seed %d stash %d", seed, step))
		case 4:
			snapGit(directory, "tag", "-a", fmt.Sprintf("tag-%d", step), "-m", fmt.Sprintf("seed %d", seed))
		case 5:
			snapGit(directory, "branch", fmt.Sprintf("branch-%d", step))
		case 6:
			snapGit(directory, "notes", "add", "-f", "-m", fmt.Sprintf("note %d %d", seed, step))
		case 7:
			snapMustDo(os.WriteFile(filepath.Join(directory, fmt.Sprintf("untracked-%d", step)), []byte("declared loss\n"), 0o644))
		case 8:
			snapGit(directory, "push", "--force", "origin", "HEAD:refs/heads/published")
		case 9:
			name := fmt.Sprintf("added-%d", step)
			snapMustDo(os.WriteFile(filepath.Join(directory, name), fmt.Appendf(nil, "added %d %d\n", seed, step), 0o644))
			snapGit(directory, "add", name)
			snapMustDo(os.Chmod(filepath.Join(directory, name), 0o755))
		default:
			snapGit(directory, "rm", "-f", "--ignore-unmatch", "file")
		}
	}
	snapGit(root, "remote", "add", "discarded", "https://example.invalid/extra.git")
	snapGit(root, "config", "url.https://example.invalid/.insteadOf", "never-matches:")
	snapGit(root, "config", "remote.origin.pushurl", "https://example.invalid/publication.git")
	if seed%11 == 0 {
		snapGit(root, "config", "--unset-all", "branch.main.merge")
	}
}

// assertProjectedState compares a restored checkout with its source.
// Allowed differences are deliberately closed: untracked/ignored files and
// stash third parents never travel; raw launch-baseline refs/stashes do not
// travel; operations in progress do not travel; symbolic ref aliases are
// materialized at their resolved OID. Initialized modules retain checkout
// gitlinks; native update selects the parent's pin. Module local refs,
// branch attachment, configuration other than origin/upstreams, extra
// remotes and rewrite rules are declared losses. Submodule update failure
// is a notice and an uninitialized path. Gitlink working positions and
// missing/uninitialized directory placeholders follow Git; regular-file
// data and the exact index remain compared. The provisioner contributes
// origin tracking refs, origin tags, and its initial branch only when that
// branch is absent from the projected source. No other extras pass.
func assertProjectedState(t *testing.T, source snapState, restored snapState, launch *LaunchRecord, baseline map[string]string) {
	t.Helper()
	maps.DeleteFunc(source.refs, func(name, _ string) bool { return strings.HasPrefix(name, "refs/remotes/") })
	if launch != nil {
		maps.DeleteFunc(source.refs, func(name, oid string) bool {
			head := false
			for _, tree := range source.checkouts {
				if tree.head.Kind != core.SnapshotHeadDetached && tree.head.Name == name {
					head = true
				}
			}
			launched, ok := launch.Refs[name]
			return !(head || !ok || launched != oid)
		})
		source.stash = slices.DeleteFunc(source.stash, func(entry [3]string) bool {
			return slices.ContainsFunc(launch.Stash, func(old SnapshotStashEntry) bool { return old.Message == entry[2] })
		})
	}
	actual := maps.Clone(restored.refs)
	for name, oid := range baseline {
		if _, ok := source.refs[name]; !ok &&
			(strings.HasPrefix(name, "refs/remotes/origin/") || strings.HasPrefix(name, "refs/tags/") || name == "refs/heads/main") {
			got, present := actual[name]
			if !present || got != oid {
				t.Fatalf("provisioner baseline %s: got %q (present %v), want %q", name, got, present, oid)
			}
			delete(actual, name)
		}
	}
	if !reflect.DeepEqual(actual, source.refs) {
		t.Fatalf("saved refs and all unexpected extras:\n got %v\nwant %v", actual, source.refs)
	}
	if !reflect.DeepEqual(restored.stash, source.stash) {
		t.Fatalf("stash trees, index trees and messages:\n got %v\nwant %v", restored.stash, source.stash)
	}
	if !reflect.DeepEqual(restored.checkouts, source.checkouts) {
		t.Fatalf("HEAD, index and tracked worktree:\n got %+v\nwant %+v", restored.checkouts, source.checkouts)
	}
}

func refusedAs[T SnapshotRefused](err error) (T, bool) {
	var refused SnapshotRefused
	var zero T
	if !errors.As(err, &refused) {
		return zero, false
	}
	typed, ok := refused.(T)
	return typed, ok
}

// The private index copy once had a fresh mtime, so an unstaged edit made
// in the same timestamp tick as the staged edit to the same file, at the
// same size, was missing from the snapshot.
func TestWorkingStateKeepsAnUnstagedEditThatLooksRacilyClean(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	checkout := r.checkout
	// Make the stat match decide, as it does within one coarse timestamp.
	snapGit(checkout, "config", "core.checkStat", "minimal")
	snapGit(checkout, "config", "core.trustctime", "false")
	// Whole seconds, which every file system stores exactly.
	tick := time.Unix(time.Now().Unix()-5, 0)
	setMtime := func(path string) {
		file, err := os.OpenFile(path, os.O_WRONLY, 0)
		snapMustDo(err)
		snapMustDo(file.Close())
		snapMustDo(os.Chtimes(path, time.Time{}, tick))
	}
	file := filepath.Join(checkout, "file")
	snapMustDo(os.WriteFile(file, []byte("FIRST\nsecond\nthird\n"), 0o644))
	setMtime(file)
	snapGit(checkout, "add", "file")
	// The same size as the staged content, so only content tells them
	// apart, and the same timestamp as the entry Git just recorded.
	snapMustDo(os.WriteFile(file, []byte("FIRST\nsecond\nTHIRD\n"), 0o644))
	setMtime(file)
	setMtime(filepath.Join(checkout, ".git/index"))
	// Git itself still sees the edit, because the entry is racily clean.
	if got := snapGit(checkout, "diff", "--name-only"); got != "file" {
		t.Fatalf("git diff --name-only = %q, want %q", got, "file")
	}

	frozen := snapMust(freezeCheckout(fileGit{}, checkout))
	defer frozen.index.remove()
	state, _, err := frozen.workingState()
	snapMustDo(err)
	if state == nil {
		t.Fatal("working state is absent")
	}
	if got := snapGit(checkout, "show", *state+":file"); got != "FIRST\nsecond\nTHIRD" {
		t.Fatalf("snapshot content = %q", got)
	}
}

// samePath compares worktree paths the way the inventory reports them.
// Discovery canonicalizes each registered directory, which on macOS turns the
// tempdir's `/var` into `/private/var`.
func samePath(left, right string) bool {
	canonicalLeft, leftErr := core.Canonicalize(left)
	canonicalRight, rightErr := core.Canonicalize(right)
	if leftErr == nil && rightErr == nil {
		return canonicalLeft == canonicalRight
	}
	return left == right
}

// forEachSeed runs body once for every seed from first to last inclusive,
// spread over the machine's cores. Each seed builds its own repositories in
// its own temporary directory, so seeds share nothing but the `git` binary; a
// failing seed fails its subtest.
func forEachSeed(t *testing.T, first, last uint64, body func(t *testing.T, seed uint64)) {
	t.Helper()
	for seed := first; seed <= last; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			body(t, seed)
		})
	}
}

// gitClonesEmptySHA256 is whether this Git clones an empty SHA-256
// repository as SHA-256. Git 2.39 clones it as SHA-1 and cannot build the
// fixture, so the property matrix runs those seeds as SHA-1 there.
var gitClonesEmptySHA256 = sync.OnceValue(func() bool {
	directory, err := os.MkdirTemp("", "sha256-clone-probe")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(directory)
	origin := filepath.Join(directory, "origin.git")
	checkout := filepath.Join(directory, "source")
	snapGit(directory, "init", "--bare", "--initial-branch=main", "--object-format=sha256", origin)
	snapGit(directory, "clone", origin, checkout)
	if snapGit(checkout, "rev-parse", "--show-object-format") == "sha256" {
		return true
	}
	fmt.Fprintln(os.Stderr, "this git cannot clone an empty SHA-256 repository; running those seeds as SHA-1")
	return false
})

// snapStash saves the changes in directory as `git stash push -m message`
// does, with -u when untracked is set. In a SHA-256 repository it uses
// `stash create` and `update-ref` instead (#3049). From Git 2.43 on,
// do_store_stash in builtin/stash.c writes the 65-byte hex name of a SHA-256
// commit into a 64-byte buffer. In Ubuntu's Git 2.43.0 the stray NUL clears
// the first byte of the stash commit ID that `stash push` then stores, so the
// push fails with "Cannot save the current status" unless the ID starts with
// 00. `stash create` cannot save untracked files, so a SHA-256 stash holds
// tracked changes only.
func snapStash(directory string, untracked bool, message string) {
	if snapGit(directory, "rev-parse", "--show-object-format") != "sha256" {
		arguments := []string{"stash", "push", "-m", message}
		if untracked {
			arguments = []string{"stash", "push", "-u", "-m", message}
		}
		snapGit(directory, arguments...)
		return
	}
	commit := snapGit(directory, "stash", "create", message)
	if commit == "" {
		return
	}
	subject := snapGit(directory, "show", "-s", "--format=%s", commit)
	snapGit(directory, "update-ref", "--create-reflog", "-m", subject, "refs/stash", commit)
	snapGit(directory, "reset", "--hard", "--quiet")
}

func TestSeededGitRoundTripAfterSourceDeletionAndRawImmutability(t *testing.T) {
	t.Parallel()
	forEachSeed(t, 1, 32, func(t *testing.T, seed uint64) {
		t.Logf("snapshot property seed=%d", seed)
		format := "sha1"
		if seed%8 == 0 && gitClonesEmptySHA256() {
			format = "sha256"
		}
		r := newSnapRepoWithFormat(t, format)
		snapGit(r.checkout, "fetch", "origin")
		snapGit(r.checkout, "branch", "user-before-launch")
		snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("baseline stash\n"), 0o644))
		snapStash(r.checkout, false, "baseline stash")
		snapMustDo(RecordLaunch(fileGit{}, r.checkout, "property"))
		launch := snapMust(ReadLaunchRecord(fileGit{}, r.checkout, "property"))
		if launch == nil {
			t.Fatal("launch record missing")
		}
		raw := seed%2 == 0
		ownership := CheckoutOwnershipManaged()
		if raw {
			copied := *launch
			ownership = CheckoutOwnershipRaw(&copied)
		}
		paths := []string{""}
		if seed%3 != 0 {
			relative := "lanes/nested lane"
			snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, relative))
			paths = append(paths, relative)
		}
		if seed%5 == 0 && len(paths) > 1 {
			relative := gitJoin(paths[1], "inner")
			snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, relative))
			paths = append(paths, relative)
		}
		generatedCommands(r.checkout, paths, seed)
		var overrideOrigin *string
		if seed%7 == 0 {
			snapGit(r.checkout, "remote", "remove", "origin")
			origin := r.origin
			overrideOrigin = &origin
		}
		expected := snapshotState(r.checkout, paths)
		originUpstream := snapMust(configValues(fileGit{}, r.checkout, "branch.main.merge"))
		invariant := rawState(r.checkout, paths)
		var snapshot WorkspaceSnapshot
		if raw || overrideOrigin != nil {
			untracked := core.DiscardConsent(true)
			if raw {
				untracked = false
			}
			snapshot = snapMust(CaptureWorkspaceSnapshot(fileGit{}, r.checkout, ownership, filepath.Join(r.temp, "raw.pack"),
				CaptureConsent{Untracked: untracked}, overrideOrigin))
		} else {
			snapshot = r.capture(ownership)
		}
		if raw && !reflect.DeepEqual(rawState(r.checkout, paths), invariant) {
			t.Fatalf("seed %d: capture mutated raw state", seed)
		}
		encoded := snapMust(json.Marshal(snapshot))
		var decoded WorkspaceSnapshot
		snapMustDo(json.Unmarshal(encoded, &decoded))
		snapshot = decoded
		snapMustDo(os.RemoveAll(r.checkout))
		staging := r.provision("staging")
		if overrideOrigin != nil {
			snapGit(staging, "remote", "remove", "origin")
		}
		baseline := snapshotState(staging, nil).refs
		snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, staging))
		restored := filepath.Join(r.temp, "published")
		snapMustDo(os.Rename(staging, restored))
		snapMustDo(RepairWorkspaceSnapshot(fileGit{}, snapshot, staging, restored))
		if remotes := snapGit(restored, "remote"); remotes != "origin" {
			t.Fatalf("seed %d: remotes %q", seed, remotes)
		}
		if got := snapMust(configValues(fileGit{}, restored, "branch.main.merge")); !reflect.DeepEqual(got, originUpstream) {
			t.Fatalf("seed %d: origin upstream must replace the provisioner's value: %q != %q", seed, got, originUpstream)
		}
		if len(snapMust(configValues(fileGit{}, restored, "remote.origin.pushurl"))) != 0 {
			t.Fatalf("seed %d: push URL survived", seed)
		}
		if status := snapMust(runGit(fileGit{}, restored, []string{"config", "--local", "--get-regexp", `^url\.`}, nil)).Status; status != 1 {
			t.Fatalf("seed %d: url rewrite survived (status %d)", seed, status)
		}
		var launchRecord *LaunchRecord
		if raw {
			launchRecord = launch
		}
		assertProjectedState(t, expected, snapshotState(restored, paths), launchRecord, baseline)
		for _, relative := range paths {
			for step := 0; step < 18; step++ {
				if checkpointExists(filepath.Join(gitJoin(restored, relative), fmt.Sprintf("untracked-%d", step))) {
					t.Fatalf("untracked file survived seed %d, step %d", seed, step)
				}
			}
		}
	})
}

func TestSeededFullyPushedSessionsHaveEmptyPacks(t *testing.T) {
	t.Parallel()
	forEachSeed(t, 33, 40, func(t *testing.T, seed uint64) {
		r := newSnapRepo(t)
		generatedCommands(r.checkout, []string{""}, seed)
		snapGit(r.checkout, "config", "--unset-all", "remote.origin.pushurl")
		snapGit(r.checkout, "add", "-u")
		snapGit(r.checkout, "commit", "--allow-empty", "-m", "publish tracked state")
		for index, entry := range snapMust(readStash(fileGit{}, r.checkout)) {
			snapGit(r.checkout, "tag", fmt.Sprintf("published-stash-%d", index), snapMust(trackedStash(fileGit{}, r.checkout, entry)).Commit)
		}
		snapGit(r.checkout, "push", "origin", "--all")
		if snapMust(runGit(fileGit{}, r.checkout, []string{"show-ref", "--verify", "refs/notes/commits"}, nil)).Status == 0 {
			snapGit(r.checkout, "tag", "published-notes", "refs/notes/commits")
		}
		snapGit(r.checkout, "push", "origin", "--tags")
		notes := snapMust(runGit(fileGit{}, r.checkout, []string{"show-ref", "--verify", "refs/notes/commits"}, nil))
		if notes.Status == 0 {
			snapGit(r.checkout, "push", "origin", "refs/notes/commits")
		}
		expected := snapshotState(r.checkout, []string{""})
		snapshot := r.capture(CheckoutOwnershipManaged())
		if snapshot.Pack != nil {
			t.Fatalf("fully pushed seed %d has a pack", seed)
		}
		snapMustDo(os.RemoveAll(r.checkout))
		restored, baseline := r.restoreWithBaseline(snapshot)
		assertProjectedState(t, expected, snapshotState(restored, []string{""}), nil, baseline)
	})
}

// hostGit is the system Git with empty global and system configuration.
type hostGit struct {
	global string
}

func (g hostGit) prepareCommand(command *GitCommand) *GitCommand {
	prepared := GitCommand{
		Arguments: command.Arguments,
		Stdin:     command.Stdin,
		Env: append(slices.Clone(command.Env),
			[2]string{"GIT_CONFIG_GLOBAL", g.global},
			[2]string{"GIT_CONFIG_SYSTEM", strings.TrimSuffix(g.global, filepath.Ext(g.global)) + ".system"},
			[2]string{"GIT_CONFIG_NOSYSTEM", "1"},
		),
	}
	return &prepared
}

func (g hostGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	return SystemGit{}.Run(repository, g.prepareCommand(command))
}

func (g hostGit) RunToFile(repository string, command *GitCommand, output *os.File) (GitOutput, error) {
	return runToFile(SystemGit{}, repository, g.prepareCommand(command), output)
}

func newHostGit(path string, name string) hostGit {
	global := filepath.Join(path, name)
	snapMustDo(os.WriteFile(global, nil, 0o644))
	snapMustDo(os.WriteFile(strings.TrimSuffix(global, filepath.Ext(global))+".system", nil, 0o644))
	return hostGit{global: global}
}

func scopedItemPath(checkout CheckoutKey, path string) UntrackedItem {
	return core.UntrackedItem{Kind: core.UntrackedItemPath, Checkout: checkout, Path: path}
}

func itemStash(commit string, message string) UntrackedItem {
	return core.UntrackedItem{Kind: core.UntrackedItemStash, Checkout: core.DefaultCheckoutKey(), Commit: commit, Message: message}
}

// snapCommitWithMessage writes a commit of HEAD's tree and parents with
// message, given on standard input so it reaches Git as bytes on every
// platform.
func snapCommitWithMessage(checkout string, message string) string {
	raw := snapMust(fileGit{}.Run(checkout, &GitCommand{Arguments: []string{"cat-file", "commit", "HEAD"}})).Stdout
	header, _, _ := bytes.Cut(raw, []byte("\n\n"))
	object := append(append(slices.Clone(header), "\n\n"...), message...)
	output := snapMust(fileGit{}.Run(checkout, &GitCommand{Arguments: []string{"hash-object", "-t", "commit", "-w", "--stdin"}, Stdin: object}))
	return strings.TrimSpace(string(output.Stdout))
}

// A snapshot records stash messages as JSON text, which cannot hold one that
// is not UTF-8, so capture refuses such an entry by name, and a launch
// record leaves it out. Dropping it lets capture go on. A refs/stash that Git
// does not list has no message of its own and is saved under its commit's
// subject (#3396).
func TestCaptureRefusesStashMessagesThatAreNotUTF8(t *testing.T) {
	t.Parallel()
	// `git stash` names an entry after HEAD's subject, which an old commit
	// can hold in Latin-1 with no encoding header.
	latin1Stash := func(r *snapRepo, text string) string {
		base := snapGit(r.checkout, "rev-parse", "HEAD")
		snapGit(r.checkout, "reset", "--soft", snapCommitWithMessage(r.checkout, "caf\xe9 "+text+"\n"))
		snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte(text+"\n"), 0o644))
		snapGit(r.checkout, "stash", "push")
		snapGit(r.checkout, "reset", "--hard", base)
		return snapGit(r.checkout, "rev-parse", "refs/stash")
	}
	t.Run("listed", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("kept\n"), 0o644))
		snapGit(r.checkout, "stash", "push", "-m", "kept")
		older := latin1Stash(r, "older")
		snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("valid\n"), 0o644))
		snapGit(r.checkout, "stash", "push", "-m", "valid café")
		newer := latin1Stash(r, "newer")
		_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil)
		for _, refused := range []string{"stash@{0} " + newer, "stash@{2} " + older} {
			if err == nil || !strings.Contains(err.Error(), refused) {
				t.Fatalf("capture error %v", err)
			}
		}
		if strings.Contains(err.Error(), "stash@{1}") || strings.Contains(err.Error(), "stash@{3}") {
			t.Fatalf("capture error names a UTF-8 entry: %v", err)
		}
	})
	// The repair the refusal gives keeps every commit, whatever else the
	// stash holds: a tip Git does not list, a commit in two entries, and an
	// entry that names no commit, which Git skips in its selectors.
	t.Run("repair", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		bad4 := latin1Stash(r, "oldest")
		snapGit(r.checkout, "update-ref", "-m", "tree", "refs/stash", "HEAD^{tree}")
		snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("kept\n"), 0o644))
		kept := snapGit(r.checkout, "stash", "create")
		snapMustDo(storeStash(fileGit{}, r.checkout, kept, "kept"))
		bad1 := latin1Stash(r, "repeated")
		snapMustDo(storeStash(fileGit{}, r.checkout, bad1, "repeated"))
		snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("unlisted\n"), 0o644))
		tip := snapGit(r.checkout, "stash", "create")
		snapGit(r.checkout, "reset", "--hard", "--quiet")
		snapMustDo(storeStash(fileGit{}, r.checkout, tip, "unlisted"))
		snapGit(r.checkout, "reflog", "delete", "refs/stash@{0}")

		_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "refused"), anyConsent(), nil)
		for _, text := range []string{"stash@{1} " + bad1 + " ", "stash@{4} " + bad4 + " ", "`git branch <name> <commit>`", "`git reflog delete --rewrite 'refs/stash@{N}'`"} {
			if err == nil || !strings.Contains(err.Error(), text) {
				t.Fatalf("capture error %v does not hold %q", err, text)
			}
		}
		for _, text := range []string{"stash@{0}", "stash@{2}", "stash@{3}"} {
			if strings.Contains(err.Error(), text) {
				t.Fatalf("capture error names %s: %v", text, err)
			}
		}
		snapGit(r.checkout, "branch", "keep-oldest", bad4)
		snapGit(r.checkout, "branch", "keep-repeated", bad1)
		snapGit(r.checkout, "reflog", "delete", "--rewrite", "refs/stash@{4}")
		snapGit(r.checkout, "reflog", "delete", "--rewrite", "refs/stash@{1}")

		if got := snapGit(r.checkout, "rev-parse", "refs/stash"); got != tip {
			t.Fatalf("refs/stash moved to %s", got)
		}
		left := snapMust(readStash(fileGit{}, r.checkout))
		if len(left) != 3 || left[0].Commit != tip || left[1] != (SnapshotStashEntry{Commit: bad1, Message: "repeated"}) ||
			left[2] != (SnapshotStashEntry{Commit: kept, Message: "kept"}) {
			t.Fatalf("stash after repair %+v", left)
		}
		snapshot := r.capture(CheckoutOwnershipManaged())
		restored := r.restore(snapshot)
		if got := snapMust(readStash(fileGit{}, restored)); !reflect.DeepEqual(got, left) {
			t.Fatalf("restored stash %+v != %+v", got, left)
		}
		for branch, commit := range map[string]string{"keep-oldest": bad4, "keep-repeated": bad1} {
			if got := snapGit(restored, "rev-parse", branch); got != commit {
				t.Fatalf("restored %s names %s, not %s", branch, got, commit)
			}
		}
	})
	t.Run("raw launch", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		commit := latin1Stash(r, "before launch")
		snapMustDo(RecordLaunchIfAbsent(fileGit{}, r.checkout, "session-a"))
		launch := snapMust(ReadLaunchRecord(fileGit{}, r.checkout, "session-a"))
		if len(launch.Stash) != 0 {
			t.Fatalf("launch record holds %+v", launch.Stash)
		}
		_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipRaw(launch), filepath.Join(r.temp, "snapshot"), anyConsent(), nil)
		if err == nil || !strings.Contains(err.Error(), "stash@{0} "+commit) {
			t.Fatalf("capture error %v", err)
		}
	})
	t.Run("refs/stash without reflog", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		commit := snapCommitWithMessage(r.checkout, "caf\xe9\n")
		snapGit(r.checkout, "update-ref", "refs/stash", commit)
		snapshot := r.capture(CheckoutOwnershipManaged())
		want := []SnapshotStashEntry{{Commit: commit, Message: "caf\uFFFD"}}
		if !reflect.DeepEqual(snapshot.Metadata.Stash, want) {
			t.Fatalf("saved stash %+v", snapshot.Metadata.Stash)
		}
		if got := snapMust(readStash(fileGit{}, r.restore(snapshot))); !reflect.DeepEqual(got, want) {
			t.Fatalf("restored stash %+v", got)
		}
	})
	// Git would print a UTF-8 message in the configured log encoding.
	t.Run("log output encoding", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		snapGit(r.checkout, "config", "i18n.logOutputEncoding", "ISO-8859-1")
		snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("listed\n"), 0o644))
		snapGit(r.checkout, "stash", "push", "-m", "café")
		want := []SnapshotStashEntry{{Commit: snapGit(r.checkout, "rev-parse", "refs/stash"), Message: "On main: café"}}
		if got := r.capture(CheckoutOwnershipManaged()).Metadata.Stash; !reflect.DeepEqual(got, want) {
			t.Fatalf("saved stash %+v", got)
		}
		snapGit(r.checkout, "reflog", "expire", "--expire=all", "refs/stash")
		want[0].Message = snapGit(r.checkout, "show", "-s", "--encoding=UTF-8", "--format=%s", want[0].Commit)
		if got := snapMust(CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "unlisted"), anyConsent(), nil)).Metadata.Stash; !reflect.DeepEqual(got, want) || !strings.Contains(want[0].Message, "café") {
			t.Fatalf("saved stash %+v", got)
		}
	})
}

// Hard-won: ffd652c27: reflog expiration hid the still-applicable root stash ref.
func TestExpiredRootStashRefSurvivesWithoutReflogEntries(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(root.checkout, "file"), []byte("stash retained by ref\n"), 0o644))
	snapGit(root.checkout, "stash", "push", "-m", "retained stash")
	stash := snapGit(root.checkout, "rev-parse", "refs/stash")
	snapGit(root.checkout, "reflog", "expire", "--expire=all", "refs/stash")
	if snapGit(root.checkout, "stash", "list") != "" {
		t.Fatal("stash list is not empty")
	}
	snapshot := root.capture(CheckoutOwnershipManaged())
	if snapshot.Metadata.Stash[0].Commit != stash {
		t.Fatalf("stash %s != %s", snapshot.Metadata.Stash[0].Commit, stash)
	}
	restored := root.restore(snapshot)
	snapGit(restored, "stash", "apply")
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != checkedOut(t, restored, "file", []byte("stash retained by ref\n")) {
		t.Fatalf("file %q", got)
	}
}

// Hard-won: 227e874ea: retained source/configuration regression.
func TestUnreachableOriginUsesStaleRemoteTrackingRefs(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	r.commit("unpushed\n")
	away := filepath.Join(r.temp, "away.git")
	snapMustDo(os.Rename(r.origin, away))
	snapshot := r.capture(CheckoutOwnershipManaged())
	if !snapshot.Metadata.RemoteRefsStale {
		t.Fatal("remote refs not stale")
	}
	snapMustDo(os.Mkdir(r.origin, 0o755))
	unresolvable := r.capture(CheckoutOwnershipManaged())
	if !unresolvable.Metadata.RemoteRefsStale {
		t.Fatal("unresolvable remote refs not stale")
	}
	if !slices.ContainsFunc(unresolvable.Metadata.Notices, func(notice string) bool {
		return strings.Contains(notice, "could not inspect local origin object storage")
	}) {
		t.Fatalf("notices %q", unresolvable.Metadata.Notices)
	}
	snapMustDo(os.Remove(r.origin))
	snapMustDo(os.Rename(away, r.origin))
	restored := r.restore(snapshot)
	if snapGit(restored, "rev-parse", "HEAD") != snapGit(r.checkout, "rev-parse", "HEAD") {
		t.Fatal("restored HEAD differs")
	}
}

// Hard-won: d7c636759: intent-to-add could fail capture after an already-approved managed abort.
func TestIntentToAddRefusesDuringAManagedMerge(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	root.conflict()
	root.startConflict("merge")
	snapMustDo(os.WriteFile(filepath.Join(root.checkout, "draft"), []byte("intent payload\n"), 0o644))
	snapGit(root.checkout, "add", "-N", "draft")
	index := snapMust(os.ReadFile(filepath.Join(root.checkout, ".git/index")))
	merge := snapMust(os.ReadFile(filepath.Join(root.checkout, ".git/MERGE_HEAD")))
	_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused.pack"), anyConsent(), nil)
	if err == nil {
		t.Fatal("capture succeeded")
	}
	if _, ok := refusedAs[SnapshotRefusedIntentToAdd](err); !ok {
		t.Fatalf("%v", err)
	}
	for _, step := range []string{"draft", "git add", "git reset --"} {
		if !strings.Contains(err.Error(), step) {
			t.Fatalf("%q missing from %v", step, err)
		}
	}
	if !reflect.DeepEqual(snapMust(os.ReadFile(filepath.Join(root.checkout, ".git/index"))), index) {
		t.Fatal("index changed")
	}
	if !reflect.DeepEqual(snapMust(os.ReadFile(filepath.Join(root.checkout, ".git/MERGE_HEAD"))), merge) {
		t.Fatal("MERGE_HEAD changed")
	}
	if got := string(snapMust(os.ReadFile(filepath.Join(root.checkout, "draft")))); got != "intent payload\n" {
		t.Fatalf("draft %q", got)
	}
}

// Hard-won: 227e874ea: retained source/configuration regression.
func TestStashUntrackedParentRequiresConsentAndNeverRestores(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	ownership := CheckoutOwnershipManaged()
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("tracked stash\n"), 0o644))
	state := uint32(0xabcdef01)
	scratch := make([]byte, 262_144)
	for index := range scratch {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		scratch[index] = byte(state)
	}
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "secret"), scratch, 0o644))
	snapGit(r.checkout, "stash", "push", "-u", "-m", "mixed stash")
	original := snapMust(readStash(fileGit{}, r.checkout))
	estimate := snapMust(EstimateDelta(fileGit{}, r.checkout, ownership, nil))
	if *estimate.TotalBytes >= 65_536 {
		t.Fatalf("scratch must not inflate the real transfer pack: %d", *estimate.TotalBytes)
	}
	_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, ownership, filepath.Join(r.temp, "snapshot.pack"), CaptureConsent{}, nil)
	items, ok := refusedAs[SnapshotRefusedUntracked](err)
	if !ok || !reflect.DeepEqual([]UntrackedItem(items), []UntrackedItem{itemStash(original[0].Commit, original[0].Message)}) {
		t.Fatalf("%v", err)
	}
	snapshot := snapMust(CaptureWorkspaceSnapshot(fileGit{}, r.checkout, ownership, filepath.Join(r.temp, "snapshot.pack"), CaptureConsent{
		Untracked: true,
	}, nil))
	packInfo := snapMust(os.Stat(*snapshot.Pack))
	if *estimate.TotalBytes != uint64(packInfo.Size()) {
		t.Fatalf("estimate %d != pack %d", *estimate.TotalBytes, packInfo.Size())
	}
	if snapshot.Metadata.Stash[0].Commit == original[0].Commit {
		t.Fatal("stash was not rebuilt")
	}
	if !reflect.DeepEqual(snapMust(readStash(fileGit{}, r.checkout)), original) {
		t.Fatal("source stash changed")
	}
	restored := r.restore(snapshot)
	if snapMust(stashHasUntracked(fileGit{}, restored, snapshot.Metadata.Stash[0].Commit)) {
		t.Fatal("restored stash has untracked parent")
	}
	missing := snapMust(runGit(fileGit{}, restored, []string{"cat-file", "-e", original[0].Commit}, nil))
	if missing.Status == 0 {
		t.Fatal("original untracked stash must not travel")
	}
	snapGit(restored, "stash", "apply")
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != checkedOut(t, restored, "file", []byte("tracked stash\n")) {
		t.Fatalf("file %q", got)
	}
	if checkpointExists(filepath.Join(restored, "secret")) {
		t.Fatal("secret restored")
	}
}

// Hard-won: 227e874ea: retained source/configuration regression.
func TestEmbeddedHTTPCredentialsNeverEnterSnapshot(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	credentialed := "http://token:secret@127.0.0.1:1/unreachable.git"
	snapGit(r.checkout, "remote", "set-url", "origin", credentialed)
	snapGit(r.checkout, "config", "remote.origin.pushurl", credentialed)
	snapshot := r.capture(CheckoutOwnershipManaged())
	if snapshot.Metadata.OriginURL == nil || *snapshot.Metadata.OriginURL != "http://127.0.0.1:1/unreachable.git" {
		t.Fatalf("origin %v", snapshot.Metadata.OriginURL)
	}
	encoded := string(snapMust(json.Marshal(snapshot)))
	if strings.Contains(encoded, "secret") || strings.Contains(encoded, "token") {
		t.Fatalf("credentials in %s", encoded)
	}
}

// Hard-won: 227e874ea: retained source/configuration regression.
func TestRawCaptureNeverPrunesUserRemoteTrackingRefs(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapGit(r.checkout, "branch", "deleted")
	snapGit(r.checkout, "push", "origin", "deleted")
	tracked := snapGit(r.checkout, "rev-parse", "refs/remotes/origin/deleted")
	snapGit(r.origin, "update-ref", "-d", "refs/heads/deleted")
	r.capture(CheckoutOwnershipRaw(nil))
	if snapGit(r.checkout, "rev-parse", "refs/remotes/origin/deleted") != tracked {
		t.Fatal("tracking ref changed")
	}
}

func TestCheckpointTransportConfigStaysPrivate(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	config := filepath.Join(r.temp, "private.config")
	const proxy = "https://user:secret@example.invalid"
	snapMustDo(os.WriteFile(config, []byte(`[remote "origin"]
	proxy = `+proxy+`
	serverOption = first
	serverOption = second
	skipDefaultUpdate
	pushurl = ignored
[remote "origin.extra"]
	proxy = ignored
`), 0o600))
	snapGit(r.checkout, "config", "include.path", config)
	remote := snapMust(readExclusionOrigin(fileGit{}, r.checkout))
	// Ask Git to show just the command-local remote's settings.
	cmd := remote.command("config", "--null", "--get-regexp")
	if strings.Contains(strings.Join(cmd.Arguments, " "), "secret") {
		t.Fatal("proxy credentials exposed on argv")
	}
	name := cmd.Arguments[len(cmd.Arguments)-1]
	cmd.Arguments[len(cmd.Arguments)-1] = `^remote\.` + name + `\.`
	out := snapMust(gitSuccess(fileGit{}, r.checkout, cmd, "read private remote"))
	got := strings.ReplaceAll(string(out), "remote."+name+".", "")
	origin := snapGit(r.checkout, "config", "--get", "remote.origin.url")
	want := "url\n" + origin + "\x00proxy\n" + proxy + "\x00serveroption\nfirst\x00serveroption\nsecond\x00skipdefaultupdate\x00"
	if got != want {
		t.Fatal("private remote lost transport settings or copied unrelated keys")
	}
}

func TestPreparedCaptureKeepsInventoriedOriginForExclusions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		configuredOrigin string
	}{
		{name: "absolute origin"},
		{name: "insteadOf origin", configuredOrigin: "origin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			origin := snapGit(r.checkout, "remote", "get-url", "origin")
			if tc.configuredOrigin != "" {
				snapGit(r.checkout, "config", "url."+origin+".insteadOf", tc.configuredOrigin)
				snapGit(r.checkout, "remote", "set-url", "origin", tc.configuredOrigin)
			}
			r.commit("local change\n")
			head := snapGit(r.checkout, "rev-parse", "HEAD")
			other := filepath.Join(r.temp, "other.git")
			snapGit(r.temp, "clone", "--bare", r.checkout, other)

			repository := RawSnapshotInput("workspace", r.checkout, nil, nil, filepath.Join(r.temp, "snapshot.pack"))
			inventory := snapMust(repositoryInventory(fileGit{}, repository, false))
			// Only the replacement remote has HEAD. Restore will clone the original.
			snapGit(r.checkout, "remote", "set-url", "origin", other)
			var packs []string
			snapshot := snapMust(capturePreparedWorkspace(fileGit{}, repository, anyConsent(), nil, repositoryKey(repository.ID), &packs, inventory))
			if got := snapshot.Metadata.OriginURL; got == nil || *got != origin {
				t.Fatalf("snapshot recorded origin %v, want original remote %q", got, origin)
			}
			restored := r.provision("restored")
			if _, err := RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored); err != nil {
				t.Fatalf("restore from original remote: %v", err)
			}
			if got := snapGit(restored, "rev-parse", "HEAD"); got != head {
				t.Fatalf("restored HEAD %s, want %s", got, head)
			}
		})
	}
}

// Hard-won: 227e874ea: retained source/configuration regression.
func TestRawReachableOriginDoesNotExcludeForcePushedTrackingTip(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	r.commit("old published branch\n")
	snapGit(r.checkout, "push", "origin", "main")
	base := snapGit(r.checkout, "rev-parse", "HEAD~")
	snapGit(r.origin, "update-ref", "refs/heads/main", base)
	snapGit(r.origin, "gc", "--prune=now")
	snapshot := r.capture(CheckoutOwnershipRaw(nil))
	if snapshot.Pack == nil {
		t.Fatal("no pack")
	}
	restored := r.restore(snapshot)
	if snapGit(restored, "rev-parse", "HEAD") != snapGit(r.checkout, "rev-parse", "HEAD") {
		t.Fatal("restored HEAD differs")
	}
}

// Hard-won: 227e874ea: retained source/configuration regression.
func TestSessionConsentChecksAllRepositoriesBeforeCapture(t *testing.T) {
	t.Parallel()
	a := newSnapRepo(t)
	b := newSnapRepo(t)
	a.conflict()
	a.startConflict("merge")
	snapMustDo(os.WriteFile(filepath.Join(b.checkout, "notes.txt"), []byte("not approved"), 0o644))
	var repositories []RepositoryInput
	for _, entry := range []struct {
		id   string
		repo *snapRepo
	}{{"a", a}, {"b", b}} {
		repositories = append(repositories, RepositoryInput{
			ID:        entry.id,
			Checkout:  entry.repo.checkout,
			Ownership: CheckoutOwnershipManaged(),
			PackPath:  filepath.Join(entry.repo.temp, "snapshot.pack"),
		})
	}
	consent := SessionCaptureConsent{Repositories: map[string]CaptureConsent{
		"a": {Operations: true},
		"b": {Operations: true},
	}}
	_, err := CaptureSessionSnapshot(fileGit{}, repositories, consent)
	items, ok := refusedAs[SnapshotRefusedUntracked](err)
	if !ok || !reflect.DeepEqual([]UntrackedItem(items), []UntrackedItem{scopedItemPath(repositoryKey("b"), "notes.txt")}) {
		t.Fatalf("%v", err)
	}
	if !checkpointExists(filepath.Join(a.checkout, ".git/MERGE_HEAD")) {
		t.Fatal("merge was aborted")
	}
	c := newSnapRepo(t)
	c.commit("shallow blocker\n")
	snapGit(c.checkout, "push", "origin", "main")
	snapGit(c.checkout, "fetch", "--depth=1", "origin")
	repositories = append(repositories, RepositoryInput{
		ID:        "c",
		Checkout:  c.checkout,
		Ownership: CheckoutOwnershipManaged(),
		PackPath:  filepath.Join(c.temp, "blocked.pack"),
	})
	inventory := snapMust(SessionInventory(fileGit{}, repositories))
	if !slices.ContainsFunc(inventory["c"].Blockers, func(blocker InventoryBlocker) bool {
		_, ok := blocker.Kind.(SnapshotRefusedUnrepresentedGitState)
		return ok
	}) {
		t.Fatalf("blockers %+v", inventory["c"].Blockers)
	}
	_, err = CaptureSessionSnapshot(fileGit{}, repositories, SessionCaptureConsent{})
	state, ok := refusedAs[SnapshotRefusedUnrepresentedGitState](err)
	if !ok || !slices.ContainsFunc(state.Directories, func(row Scoped[string]) bool {
		return row.Checkout.RepositoryID == "c" && checkpointPathEndsWith(row.Value, "shallow")
	}) {
		t.Fatalf("%v", err)
	}
	if !checkpointExists(filepath.Join(a.checkout, ".git/MERGE_HEAD")) {
		t.Fatal("merge was aborted")
	}
}

// fileDirectoryURL is url::Url::from_directory_path(path).to_string().
func fileDirectoryURL(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path) + "/"}).String()
}

// Hard-won: 3a4aef552: Git's configured pack splitting produced multiple snapshot artifacts.
func TestSnapshotAndEstimateOverrideConfiguredPackSplitting(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	snapGit(root.checkout, "config", "pack.packSizeLimit", "1m")
	state := uint64(0x34ab_9812_76ff_1229)
	for _, name := range []string{"a", "b", "c", "d"} {
		data := make([]byte, 600_000)
		for index := range data {
			state ^= state << 13
			state ^= state >> 7
			state ^= state << 17
			data[index] = byte(state)
		}
		snapMustDo(os.WriteFile(filepath.Join(root.checkout, name), data, 0o644))
	}
	snapGit(root.checkout, "add", "a", "b", "c", "d")
	snapGit(root.checkout, "commit", "-m", "incompressible delta")
	split := snapGit(root.checkout, "pack-objects", "--all", filepath.Join(root.temp, "split"))
	if len(gitLines(split)) <= 1 {
		t.Fatal("fixture did not exercise splitting")
	}
	estimate := snapMust(EstimateDelta(fileGit{}, root.checkout, CheckoutOwnershipManaged(), nil))
	snapshot := root.capture(CheckoutOwnershipManaged())
	if *estimate.TotalBytes != uint64(snapMust(os.Stat(*snapshot.Pack)).Size()) {
		t.Fatalf("estimate %d differs from pack", *estimate.TotalBytes)
	}
	restored := root.restore(snapshot)
	if snapGit(restored, "rev-parse", "HEAD^{tree}") != snapGit(root.checkout, "rev-parse", "HEAD^{tree}") {
		t.Fatal("restored tree differs")
	}
	snapGit(restored, "fsck", "--full")
}

// Hard-won: 227e874ea: retained source/configuration regression.
func TestIntegrationSnapshotFetchHonorsRepositorySSHCommand(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	staging := root.provision("staging")
	root.commit("published after the seed was cloned\n")
	snapGit(root.checkout, "push", "origin", "main")
	ssh := filepath.Join(root.temp, "ssh.sh")
	snapMustDo(os.WriteFile(ssh, fmt.Appendf(nil, "exec git-upload-pack '%s'\n", root.origin), 0o644))
	for _, checkout := range []string{root.checkout, staging} {
		snapGit(checkout, "config", "core.sshCommand", fmt.Sprintf("sh '%s'", ssh))
	}
	snapGit(root.checkout, "remote", "set-url", "origin", "ssh://snapshot.invalid/repo")
	snapshot := root.capture(CheckoutOwnershipManaged())
	if snapshot.Metadata.RemoteRefsStale {
		t.Fatal("remote refs stale")
	}
	if snapshot.Pack != nil {
		t.Fatal("unexpected pack")
	}
	notices := snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, staging))
	if len(notices) != 0 {
		t.Fatalf("notices %q", notices)
	}
	if snapGit(staging, "rev-parse", "HEAD") != snapGit(root.checkout, "rev-parse", "HEAD") {
		t.Fatal("restored HEAD differs")
	}
}

// Hard-won: 227e874ea: retained source/configuration regression.
func TestIntegrationReviewLegacyGitPreservesQuotedNestedWorktreePaths(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	relative := "lanes/tab\tquote\"slash\\café"
	if runtime.GOOS == "windows" {
		// A Windows file name holds no tab, `"` or `\`. It may hold DEL and
		// non-ASCII bytes, which Git still quotes (as octal escapes).
		relative = "lanes/del\x7fquote'café"
	}
	nested := filepath.Join(root.checkout, relative)
	snapGit(root.checkout, "worktree", "add", "--detach", nested)
	snapMustDo(os.WriteFile(filepath.Join(nested, "file"), []byte("unpublished nested commit\n"), 0o644))
	snapGit(nested, "commit", "-am", "nested commit")
	snapMustDo(os.WriteFile(filepath.Join(nested, "file"), []byte("nested working edits\n"), 0o644))
	snapshot := snapMust(CaptureWorkspaceSnapshot(git231{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "quoted.pack"), anyConsent(), nil))
	if len(snapshot.Metadata.Worktrees) != 1 {
		t.Fatalf("worktrees %+v", snapshot.Metadata.Worktrees)
	}
	if !checkpointPathEqual(snapshot.Metadata.Worktrees[0].RelativePath, relative) {
		t.Fatalf("relative path %q", snapshot.Metadata.Worktrees[0].RelativePath)
	}
	restored := gitJoin(root.restore(snapshot), relative)
	if snapGit(restored, "rev-parse", "HEAD") != snapGit(nested, "rev-parse", "HEAD") {
		t.Fatal("nested HEAD differs")
	}
	if snapGit(restored, "diff") != snapGit(nested, "diff") {
		t.Fatal("nested diff differs")
	}
}

// Hard-won: 1d7cc60a7: consecutive identical stash OIDs did not create consecutive reflog entries.
func TestRestoreEdgeAdjacentStashEntriesPreserveEveryOIDAndMessage(t *testing.T) {
	t.Parallel()
	formats := []string{"sha1"}
	if gitClonesEmptySHA256() {
		formats = append(formats, "sha256")
	}
	for _, format := range formats {
		t.Run(format, func(t *testing.T) {
			t.Parallel()
			root := newSnapRepoWithFormat(t, format)
			snapMustDo(os.WriteFile(filepath.Join(root.checkout, "file"), []byte("stash A\n"), 0o644))
			a := snapGit(root.checkout, "stash", "create")
			snapMustDo(os.WriteFile(filepath.Join(root.checkout, "file"), []byte("stash B\n"), 0o644))
			b := snapGit(root.checkout, "stash", "create")
			// `git stash store` cannot store a SHA-256 stash (#3049).
			store := func(message, commit string) {
				arguments := []string{"update-ref", "--create-reflog"}
				if message != "" {
					arguments = append(arguments, "-m", message)
				}
				snapGit(root.checkout, append(arguments, "refs/stash", commit)...)
			}
			store("oldest A", a)
			for _, message := range []string{"", "newest A"} {
				store("temporary B", b)
				store(message, a)
				snapGit(root.checkout, "stash", "drop", "stash@{1}")
			}
			snapGit(root.checkout, "reset", "--hard", "HEAD")
			before := snapMust(readStash(fileGit{}, root.checkout))
			if len(before) != 3 || before[1].Message != "" {
				t.Fatalf("stash %+v", before)
			}
			for _, entry := range before {
				if entry.Commit != a {
					t.Fatalf("stash %+v", before)
				}
			}
			snapshot := root.capture(CheckoutOwnershipManaged())
			restored := root.restore(snapshot)
			if got := snapMust(readStash(fileGit{}, restored)); !reflect.DeepEqual(got, before) {
				t.Fatalf("restored stash %+v != %+v", got, before)
			}
			// update-ref stores any object; one that is no commit would hide
			// the whole stash from Git.
			if err := storeStash(fileGit{}, restored, snapGit(restored, "rev-parse", "HEAD^{tree}"), "a tree"); err == nil {
				t.Fatal("stored a tree in the stash")
			}
			if got := snapMust(readStash(fileGit{}, restored)); !reflect.DeepEqual(got, before) {
				t.Fatalf("stash after a refused entry %+v != %+v", got, before)
			}
		})
	}
}

// stoppedGit is the system Git without an identity and with signed commits
// configured, as a user's repository can be. The command that stop matches
// fails without running, as it does when the process is killed or the ref is
// locked.
type stoppedGit struct {
	global string
	stop   func(arguments []string) bool
}

func (g stoppedGit) Run(path string, command *GitCommand) (GitOutput, error) {
	if g.stop != nil && g.stop(command.Arguments) {
		return GitOutput{Status: 1, Stderr: []byte("fatal: stopped by the test\n")}, nil
	}
	configured := *command
	configured.Arguments = append([]string{"-c", "commit.gpgsign=true", "-c", "gpg.program=false"}, command.Arguments...)
	configured.Env = append([][2]string{
		{"GIT_CONFIG_GLOBAL", g.global},
		{"GIT_CONFIG_NOSYSTEM", "1"},
		{"GIT_AUTHOR_NAME", ""},
		{"GIT_AUTHOR_EMAIL", ""},
		{"GIT_COMMITTER_NAME", ""},
		{"GIT_COMMITTER_EMAIL", ""},
	}, command.Env...)
	return SystemGit{}.Run(path, &configured)
}

// A submodule has its own refs/stash, so a refusal that tells the person to
// repair it names the submodule: run in the workspace, the repair would delete
// the workspace's stash instead (#3411).
func TestSubmoduleStashRefusalNamesTheSubmodule(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, checkout string
		prepare        func(r *snapRepo) string
	}{
		{"submodule", "sub", func(r *snapRepo) string { return filepath.Join(r.checkout, "sub") }},
		{"submodule of a linked worktree", "lane/sub", func(r *snapRepo) string {
			snapGit(r.checkout, "worktree", "add", "--detach", "lane")
			lane := filepath.Join(r.checkout, "lane")
			snapGit(lane, "submodule", "update", "--init")
			return filepath.Join(lane, "sub")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			// Short, for the Git directories of the submodules on Windows.
			temp := core.ShortTempDir(t)
			r := newSnapRepoIn(temp, "sha1")
			addSubmodule(r, newSnapRepoIn(core.ShortTempDir(t), "sha1"))
			snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("stashed\n"), 0o644))
			snapGit(r.checkout, "stash", "push", "-m", "workspace stash")
			sub := test.prepare(r)
			tree := snapGit(sub, "rev-parse", "HEAD^{tree}")
			snapGit(sub, "update-ref", "refs/stash", tree)
			keep := CheckoutKeepDir(r.checkout)
			_, preflight := SuspendPreflight(&core.WorkerSuspendPreflightSpec{Repositories: []core.WorkerPreflightRepo{
				{ID: "project", Path: r.checkout, KeepDir: &keep},
			}}, fileGit{})
			_, managed := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(temp, "managed"), anyConsent(), nil)
			for name, capture := range map[string]struct {
				err        error
				repository string
			}{"suspend preflight": {preflight, "project"}, "managed capture": {managed, "workspace"}} {
				want := "in checkout " + test.checkout + " of repository " + capture.repository + ", refs/stash names " + tree + ", which is not a commit, and holds no stash; run `git update-ref -d refs/stash`"
				if err := capture.err; err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), temp) {
					t.Errorf("%s: %v\nwant it to hold %q", name, err, want)
				}
			}
		})
	}
}

// Each repository of a session has its own refs and its own working tree, so
// an error from one names it in the layer that holds the cause: readers that
// keep one layer of the chain (the dry-run estimate reason, a worker's last
// "Caused by") must still say where to run the repair (#3438).
func TestSessionRefusalNamesTheRepository(t *testing.T) {
	t.Parallel()
	temp := core.ShortTempDir(t)
	frontend := newSnapRepoIn(core.ShortTempDir(t), "sha1")
	backend := newSnapRepoIn(temp, "sha1")
	tree := snapGit(backend.checkout, "rev-parse", "HEAD^{tree}")
	snapGit(backend.checkout, "update-ref", "refs/stash", tree)
	want := "in repository backend, refs/stash names " + tree + ", which is not a commit, and holds no stash; run `git update-ref -d refs/stash`"
	var inputs []RepositoryInput
	var repos []core.WorkerPreflightRepo
	for _, entry := range []struct {
		id   string
		repo *snapRepo
	}{{"frontend", frontend}, {"backend", backend}} {
		input := snapMust(ManagedCloneSnapshotInput(entry.id, entry.repo.checkout, nil, filepath.Join(entry.repo.temp, "snapshot.pack"), nil))
		inputs = append(inputs, input)
		repos = append(repos, core.WorkerPreflightRepo{ID: entry.id, Path: entry.repo.checkout, KeepDir: input.KeepDir})
	}
	_, preflight := SuspendPreflight(&core.WorkerSuspendPreflightSpec{Repositories: repos, DryRun: true}, fileGit{})
	_, inventory := SessionInventory(fileGit{}, inputs)
	_, resolve := ResolveSafeSuspendBlockers(fileGit{}, inputs)
	consent := SessionCaptureConsent{Repositories: map[string]CaptureConsent{"frontend": anyConsent(), "backend": anyConsent()}}
	_, capture := CaptureSessionSnapshot(fileGit{}, inputs, consent)
	for name, err := range map[string]error{"suspend preflight": preflight, "session inventory": inventory, "resolve blockers": resolve, "session capture": capture} {
		if err == nil || !strings.Contains(core.ErrorChain(err)[0], want) || strings.Contains(err.Error(), temp) {
			t.Errorf("%s: %v\nwant its first layer to hold %q", name, err, want)
		}
	}
}

// failingGit fails the fail-th Git command it runs inside directory.
type failingGit struct {
	directories []string
	fail        int64
	calls       *atomic.Int64
}

var errInjectedGit = errors.New("injected Git failure")

func (g failingGit) Run(path string, command *GitCommand) (GitOutput, error) {
	for _, directory := range g.directories {
		if _, ok := checkpointStripPrefix(path, directory); ok && g.calls.Add(1) == g.fail {
			return GitOutput{}, errInjectedGit
		}
	}
	return fileGit{}.Run(path, command)
}

// Whichever Git command fails in one repository of a session, and whichever
// session operation runs it, the error names that repository in the layer
// that holds the cause (#3438).
func TestSessionErrorsNameTheRepositoryAtEveryGitFailure(t *testing.T) {
	t.Parallel()
	type fixture struct {
		inputs []RepositoryInput
		repos  []core.WorkerPreflightRepo
	}
	modes := map[string]func(id string, r *snapRepo) (RepositoryInput, core.WorkerPreflightRepo){
		"managed": func(id string, r *snapRepo) (RepositoryInput, core.WorkerPreflightRepo) {
			input := snapMust(ManagedCloneSnapshotInput(id, r.checkout, nil, filepath.Join(r.temp, "snapshot.pack"), nil))
			return input, core.WorkerPreflightRepo{ID: id, Path: r.checkout, KeepDir: input.KeepDir}
		},
		"cutoff": func(id string, r *snapRepo) (RepositoryInput, core.WorkerPreflightRepo) {
			base := []string{snapGit(r.checkout, "rev-parse", "HEAD")}
			r.commit("after the cutoff\n")
			input := snapMust(CutoffSnapshotInput(id, r.checkout, nil, base, filepath.Join(r.temp, "snapshot.pack")))
			return input, core.WorkerPreflightRepo{ID: id, Path: r.checkout, ExcludeCommits: &base, KeepDir: input.KeepDir}
		},
		"raw": func(id string, r *snapRepo) (RepositoryInput, core.WorkerPreflightRepo) {
			return RawSnapshotInput(id, r.checkout, nil, nil, filepath.Join(r.temp, "snapshot.pack")), core.WorkerPreflightRepo{ID: id, Path: r.checkout, Raw: true}
		},
		"raw in place": func(id string, r *snapRepo) (RepositoryInput, core.WorkerPreflightRepo) {
			snapGit(r.checkout, "remote", "remove", "origin")
			return RawSnapshotInput(id, r.checkout, nil, nil, filepath.Join(r.temp, "snapshot.pack")), core.WorkerPreflightRepo{ID: id, Path: r.checkout, Raw: true}
		},
	}
	// An operation that changes neither repository runs every Git failure
	// against the same fixture.
	type operation struct {
		readOnly bool
		run      func(git GitCommandRunner, f fixture) error
	}
	operations := map[string]operation{
		"capture": {false, func(git GitCommandRunner, f fixture) error {
			_, err := CaptureSessionSnapshot(git, f.inputs, SessionCaptureConsent{Repositories: map[string]CaptureConsent{"frontend": anyConsent(), "backend": anyConsent()}})
			return err
		}},
		"inventory": {true, func(git GitCommandRunner, f fixture) error {
			_, err := SessionInventory(git, f.inputs)
			return err
		}},
		"resolve blockers": {false, func(git GitCommandRunner, f fixture) error {
			_, err := ResolveSafeSuspendBlockers(git, f.inputs)
			return err
		}},
		"suspend preflight": {true, func(git GitCommandRunner, f fixture) error {
			result, err := SuspendPreflight(&core.WorkerSuspendPreflightSpec{Repositories: f.repos, DryRun: true}, git)
			if err == nil && result.DryRun.GitDeltaUnavailableReason != nil {
				return errors.New(*result.DryRun.GitDeltaUnavailableReason)
			}
			return err
		}},
	}
	for modeName, mode := range modes {
		for operationName, operation := range operations {
			t.Run(modeName+"/"+operationName, func(t *testing.T) {
				t.Parallel()
				var f fixture
				var directories []string
				for fail := int64(1); ; fail++ {
					if fail == 1 || !operation.readOnly {
						frontend := newSnapRepoIn(core.ShortTempDir(t), "sha1")
						backend := newSnapRepoIn(core.ShortTempDir(t), "sha1")
						f = fixture{}
						for _, entry := range []struct {
							id   string
							repo *snapRepo
						}{{"frontend", frontend}, {"backend", backend}} {
							input, repo := mode(entry.id, entry.repo)
							f.inputs = append(f.inputs, input)
							f.repos = append(f.repos, repo)
						}
						directories = []string{backend.temp}
						if resolved, err := filepath.EvalSymlinks(backend.temp); err == nil && resolved != backend.temp {
							directories = append(directories, resolved)
						}
					}
					calls := &atomic.Int64{}
					err := operation.run(failingGit{directories: directories, fail: fail, calls: calls}, f)
					if calls.Load() < fail {
						if err != nil {
							t.Fatalf("without a failure: %v", err)
						}
						return
					}
					if err == nil {
						continue
					}
					first := core.ErrorChain(err)[0]
					if !strings.Contains(first, "repository backend") || !strings.Contains(first, errInjectedGit.Error()) {
						t.Errorf("Git command %d: %v\nwant its first layer to name repository backend and hold the cause", fail, err)
					}
				}
			})
		}
	}
}

// A repeated stash entry first moves refs/stash away from the commit. A
// restore that stops after that move must leave every earlier entry listed
// and refs/stash on a commit (#3082).
func TestRepeatedStashEntryStoppedMidwayKeepsEveryEntryListed(t *testing.T) {
	t.Parallel()
	formats := []string{"sha1"}
	if gitClonesEmptySHA256() {
		formats = append(formats, "sha256")
	}
	stops := map[string]func([]string) bool{
		"finished":                 nil,
		"stopped at the re-add":    func(arguments []string) bool { return slices.Contains(arguments, "--create-reflog") },
		"stopped at reflog delete": func(arguments []string) bool { return slices.Contains(arguments, "reflog") },
	}
	for _, format := range formats {
		for _, tip := range []string{"stash", "root commit"} {
			for _, stop := range slices.Sorted(maps.Keys(stops)) {
				t.Run(format+"/"+tip+"/"+stop, func(t *testing.T) {
					t.Parallel()
					root := newSnapRepoWithFormat(t, format)
					checkout := root.checkout
					// `git stash store` cannot store a SHA-256 stash (#3049).
					store := func(message, commit string) {
						snapGit(checkout, "update-ref", "--create-reflog", "-m", message, "refs/stash", commit)
					}
					for _, content := range []string{"stash A\n", "stash B\n"} {
						snapMustDo(os.WriteFile(filepath.Join(checkout, "file"), []byte(content), 0o644))
						store(content, snapGit(checkout, "stash", "create"))
					}
					if tip == "root commit" {
						store("root", snapGit(checkout, "rev-parse", "HEAD"))
					}
					snapGit(checkout, "reset", "--hard", "HEAD")
					repeated := snapGit(checkout, "rev-parse", "refs/stash")
					before := snapMust(readStash(fileGit{}, checkout))
					global := filepath.Join(t.TempDir(), "gitconfig")
					snapMustDo(os.WriteFile(global, nil, 0o644))

					err := storeStash(stoppedGit{global: global, stop: stops[stop]}, checkout, repeated, "")
					if stops[stop] == nil {
						if err != nil {
							t.Fatal(err)
						}
						want := append([]SnapshotStashEntry{{Commit: repeated}}, before...)
						if got := snapMust(readStash(fileGit{}, checkout)); !reflect.DeepEqual(got, want) {
							t.Fatalf("stash %+v, want %+v", got, want)
						}
						return
					}
					if err == nil {
						t.Fatal("a stopped store succeeded")
					}
					tip := snapGit(checkout, "rev-parse", "refs/stash")
					if !snapMust(namesCommit(fileGit{}, checkout, tip)) {
						t.Fatalf("refs/stash names %s, which is not a commit", tip)
					}
					listed := strings.Fields(snapGit(checkout, "stash", "list", "--format=%H"))
					if len(listed) < len(before) {
						t.Fatalf("stash list %q hides entries of %+v", listed, before)
					}
					for index, entry := range before {
						if got := listed[len(listed)-len(before)+index]; got != entry.Commit {
							t.Fatalf("stash list %q, want it to end with %+v", listed, before)
						}
					}
					if _, err := readStash(fileGit{}, checkout); err != nil {
						t.Fatalf("stash after a stopped store cannot be read: %v", err)
					}
				})
			}
		}
	}
}

// Hard-won: 1548f4aa4: Unicode whitespace was stripped from symbolic HEAD ref names.
func TestReviewEighthSymbolicHeadPreservesUnicodeWhitespace(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	snapGit(root.checkout, "branch", "topic")
	name := "topic "
	snapGit(root.checkout, "checkout", "-b", name)
	root.commit("distinct branch with Unicode whitespace\n")
	snapshot := root.capture(CheckoutOwnershipManaged())
	if want := (SnapshotHead{Kind: core.SnapshotHeadBranch, Name: "refs/heads/" + name, Commit: snapGit(root.checkout, "rev-parse", "HEAD")}); snapshot.Metadata.Head != want {
		t.Fatalf("head %+v != %+v", snapshot.Metadata.Head, want)
	}
	restored := root.restore(snapshot)
	if got := snapGit(restored, "symbolic-ref", "HEAD"); got != "refs/heads/"+name {
		t.Fatalf("symbolic HEAD %q", got)
	}
	if snapGit(restored, "rev-parse", "HEAD") != snapshot.Metadata.Head.Commit {
		t.Fatal("restored HEAD differs")
	}
	if snapGit(restored, "rev-parse", "topic") == snapshot.Metadata.Head.Commit {
		t.Fatal("topic moved")
	}
}

// Hard-won: 58c5ca099: name-only ITA subtraction missed tracked nonempty and empty HEAD paths.
func TestReviewTenthExistingHeadPathsWithIntentToAddRefuseCapture(t *testing.T) {
	t.Parallel()
	for _, empty := range []bool{false, true} {
		root := newSnapRepo(t)
		if empty {
			snapMustDo(os.WriteFile(filepath.Join(root.checkout, "file"), nil, 0o644))
			snapGit(root.checkout, "commit", "-am", "empty HEAD path")
		}
		snapGit(root.checkout, "checkout", "-b", "side")
		snapMustDo(os.WriteFile(filepath.Join(root.checkout, "other"), []byte("side\n"), 0o644))
		snapGit(root.checkout, "add", "other")
		snapGit(root.checkout, "commit", "-m", "side path")
		snapGit(root.checkout, "checkout", "main")
		snapMustDo(os.WriteFile(filepath.Join(root.checkout, "other"), []byte("main\n"), 0o644))
		snapGit(root.checkout, "add", "other")
		snapGit(root.checkout, "commit", "-m", "main path")
		root.startConflict("merge")
		snapGit(root.checkout, "rm", "--cached", "file")
		snapGit(root.checkout, "add", "-N", "file")
		index := snapMust(os.ReadFile(filepath.Join(root.checkout, ".git/index")))
		inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
		if !slices.ContainsFunc(inventory.IntentToAdd, func(entry Scoped[string]) bool { return entry.Value == "file" }) {
			t.Fatalf("intent to add %+v", inventory.IntentToAdd)
		}
		_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused.pack"), anyConsent(), nil)
		if _, ok := refusedAs[SnapshotRefusedIntentToAdd](err); !ok {
			t.Fatalf("%v", err)
		}
		if !reflect.DeepEqual(snapMust(os.ReadFile(filepath.Join(root.checkout, ".git/index"))), index) {
			t.Fatal("index changed")
		}
		if !checkpointExists(filepath.Join(root.checkout, ".git/MERGE_HEAD")) {
			t.Fatal("merge aborted")
		}
	}
}

// Hard-won: 58c5ca099: primary-scope reads dropped upstreams defined by the branch's linked worktree.
func TestReviewTenthNestedBranchUpstreamsComeFromTheOwningWorktree(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	snapGit(root.checkout, "config", "extensions.worktreeConfig", "true")
	nested := filepath.Join(root.checkout, "lanes/upstream")
	snapGit(root.checkout, "worktree", "add", "-b", "lane", nested)
	snapGit(nested, "config", "--worktree", "branch.lane.remote", "origin")
	snapGit(nested, "config", "--worktree", "branch.lane.merge", "refs/heads/main")
	snapshot := root.capture(CheckoutOwnershipManaged())
	origin := "origin"
	if got := snapshot.Metadata.BranchTracking["lane"]; !reflect.DeepEqual(got, BranchTracking{Remote: &origin, Merge: []string{"refs/heads/main"}}) {
		t.Fatalf("tracking %+v", got)
	}
	restored := root.restore(snapshot)
	restoredLane := filepath.Join(restored, "lanes/upstream")
	if got := snapGit(restoredLane, "rev-parse", "--abbrev-ref", "@{upstream}"); got != "origin/main" {
		t.Fatalf("upstream %q", got)
	}
	snapGit(restoredLane, "pull", "--ff-only")
	if got := snapGit(restoredLane, "symbolic-ref", "HEAD"); got != "refs/heads/lane" {
		t.Fatalf("HEAD %q", got)
	}
}

// Hard-won: ecc543144: an origin pull mapping could contaminate its own ordinary tracking namespace.
func TestReviewEleventhOfflineOriginMixedSourcesKeepPullOnlyHistoryInPack(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	root.commit("pull-only unpublished branch history\n")
	tip := snapGit(root.checkout, "rev-parse", "HEAD")
	snapGit(root.checkout, "push", "origin", "HEAD:refs/pull/1/head")
	snapGit(root.checkout, "config", "--add", "remote.origin.fetch", "+refs/pull/1/head:refs/remotes/origin/pull-cache")
	snapGit(root.checkout, "fetch", "origin")
	evidence := snapMust(originTrackingObjects(fileGit{}, root.checkout, snapMust(readAllRefs(fileGit{}, root.checkout))))
	if !evidence.ambiguous {
		t.Fatal("evidence not ambiguous")
	}
	if slices.Contains(evidence.objects, tip) {
		t.Fatal("evidence contains the pull-only tip")
	}
	away := filepath.Join(root.temp, "offline.git")
	snapMustDo(os.Rename(root.origin, away))
	snapshot := root.capture(CheckoutOwnershipManaged())
	if snapshot.Pack == nil || !snapshot.Metadata.RemoteRefsStale {
		t.Fatalf("pack %v stale %v", snapshot.Pack, snapshot.Metadata.RemoteRefsStale)
	}
	snapMustDo(os.Rename(away, root.origin))
	snapGit(root.origin, "update-ref", "-d", "refs/pull/1/head")
	snapGit(root.origin, "reflog", "expire", "--expire=now", "--all")
	snapGit(root.origin, "gc", "--prune=now")
	if snapMust(runGit(fileGit{}, root.origin, []string{"cat-file", "-e", tip}, nil)).Status == 0 {
		t.Fatal("origin still has the tip")
	}
	snapMustDo(os.RemoveAll(root.checkout))
	restored := root.restore(snapshot)
	if snapGit(restored, "rev-parse", "HEAD") != tip {
		t.Fatal("restored HEAD differs")
	}
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != checkedOut(t, restored, "file", []byte("pull-only unpublished branch history\n")) {
		t.Fatalf("file %q", got)
	}
}

func TestSeededPublishedSubmodulePositionsRoundTripAfterSourceDeletion(t *testing.T) {
	t.Parallel()
	forEachSeed(t, 41, 48, func(t *testing.T, seed uint64) {
		t.Logf("snapshot module property seed=%d", seed)
		r := newSnapRepo(t)
		module := newSnapRepo(t)
		directory := addSubmodule(r, module)
		modulePath := "sub"
		literalPath := seed == 44
		if literalPath {
			modulePath = "sub[0]"
			snapGit(r.checkout, "mv", "sub", modulePath)
			snapGit(r.checkout, "submodule", "add", module.origin, "sub0")
			snapGit(r.checkout, "commit", "-am", "literal module path and uninitialized sibling")
			snapGit(r.checkout, "push", "origin", "main")
			snapGit(r.checkout, "submodule", "deinit", "-f", "sub0")
			snapMustDo(os.RemoveAll(filepath.Join(r.checkout, ".git/modules/sub0")))
			directory = filepath.Join(r.checkout, modulePath)
		}
		old := snapGit(directory, "rev-parse", "HEAD")
		module.commit(fmt.Sprintf("published module %d\n", seed))
		snapGit(module.checkout, "push", "origin", "main")
		snapGit(directory, "fetch", "origin")
		updated := snapGit(module.checkout, "rev-parse", "HEAD")
		position := updated
		if seed%2 == 0 {
			position = old
		}
		snapGit(directory, "checkout", "--detach", position)
		if seed%3 == 0 {
			snapGit(r.checkout, "update-index", "--cacheinfo", fmt.Sprintf("160000,%s,%s", updated, modulePath))
		}
		generatedCommands(r.checkout, []string{""}, seed)
		paths := []string{"", modulePath}
		snapshot := r.capture(CheckoutOwnershipManaged())
		// Native update selects the parent's saved gitlink, not the module's
		// previous branch attachment or checkout position.
		savedPin := snapGit(r.checkout, "rev-parse", ":"+modulePath)
		snapGit(directory, "checkout", "--detach", savedPin)
		expected := snapshotState(r.checkout, paths)
		snapMustDo(os.RemoveAll(r.checkout))
		restored, baseline := r.restoreWithBaseline(snapshot)
		assertProjectedState(t, expected, snapshotState(restored, paths), nil, baseline)
		if strings.HasPrefix(snapGit(restored, "submodule", "status", "--", ":(literal)"+modulePath), "-") {
			t.Fatalf("seed %d: module not initialized", seed)
		}
		if literalPath && checkpointExists(filepath.Join(restored, "sub0/.git")) {
			t.Fatal("literal path initialized an unrelated module")
		}
	})
}

func TestRawOperationSavesLiteralHeadAndRefsWithoutMutatingTheCheckout(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"merge", "rebase", "cherry-pick"} {
		r := newSnapRepo(t)
		r.conflict()
		r.startConflict(kind)
		paths := []string{""}
		before := rawState(r.checkout, paths)
		head := snapMust(readHead(fileGit{}, r.checkout))
		refs := snapMust(readRefs(fileGit{}, r.checkout))
		snapshot := r.capture(CheckoutOwnershipRaw(nil))
		if !reflect.DeepEqual(rawState(r.checkout, paths), before) {
			t.Fatalf("%s: capture mutated raw state", kind)
		}
		if snapshot.Metadata.Head != head {
			t.Fatalf("%s: head %+v != %+v", kind, snapshot.Metadata.Head, head)
		}
		if snapshot.Metadata.WorkingStateSkipped || snapshot.Metadata.WorkingState == nil {
			t.Fatalf("%s: working state %v skipped %v", kind, snapshot.Metadata.WorkingState, snapshot.Metadata.WorkingStateSkipped)
		}
		conflicted := snapMust(os.ReadFile(filepath.Join(r.checkout, "file")))
		count := 0
		for _, notice := range snapshot.Metadata.Notices {
			if notice == rawNotice {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("%s: raw notices %q", kind, snapshot.Metadata.Notices)
		}
		snapMustDo(os.RemoveAll(r.checkout))
		restored := r.restore(snapshot)
		if got := snapMust(readHead(fileGit{}, restored)); got != head {
			t.Fatalf("%s: restored head %+v", kind, got)
		}
		for name, oid := range snapshot.Metadata.Refs {
			if refs[name] != oid {
				t.Fatalf("%s: ref %s %s != %s", kind, name, refs[name], oid)
			}
		}
		if got := snapMust(os.ReadFile(filepath.Join(restored, "file"))); !bytes.Equal(got, conflicted) {
			t.Fatalf("%s: restored file %q, want %q", kind, got, conflicted)
		}
	}
	r := newSnapRepo(t)
	r.conflict()
	r.startConflict("merge")
	conflict := snapMust(os.ReadFile(filepath.Join(r.checkout, "file")))
	snapshot := r.capture(CheckoutOwnershipManaged())
	if op, err := operation(fileGit{}, r.checkout, CheckoutKey{}); err != nil || op == nil {
		t.Fatalf("capture ended the merge: %v", err)
	}
	snapMustDo(os.RemoveAll(r.checkout))
	restored := r.restore(snapshot)
	if got := snapMust(os.ReadFile(filepath.Join(restored, "file"))); !bytes.Equal(got, conflict) {
		t.Fatalf("restored file %q, want %q", got, conflict)
	}
}

// Git's diff leaves out an edit that an index flag hides, and a capture cannot
// keep `git add -N`. A Move whose checkout has one must stop and name the file
// while a Git operation is in progress too, because the capture's notice says
// that the edits were saved.
func TestARawCheckoutsHiddenEditsBlockDuringAGitOperation(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	linked := filepath.Join(r.temp, "linked")
	snapGit(r.checkout, "worktree", "add", "-q", "--detach", linked, "HEAD")
	for _, checkout := range []string{r.checkout, linked} {
		snapGit(checkout, "bisect", "start")
		snapGit(checkout, "update-index", "--assume-unchanged", "--", "file")
		snapMustDo(os.WriteFile(filepath.Join(checkout, "file"), []byte("hidden edit\n"), 0o644))
		snapMustDo(os.WriteFile(filepath.Join(checkout, "intended"), []byte("intended\n"), 0o644))
		snapGit(checkout, "add", "-N", "intended")
		inventory := snapMust(WorkspaceInventoryOf(fileGit{}, checkout, CheckoutOwnershipRaw(nil)))
		if inventory.Operation == nil {
			t.Fatalf("%s: no operation in progress", checkout)
		}
		var named []string
		for _, blocker := range snapMust(inventoryBlockers(&inventory)) {
			for _, path := range blocker.Paths {
				named = append(named, path.Value)
			}
		}
		if !slices.Equal(named, []string{"intended", "file"}) {
			t.Fatalf("%s: blockers name %q", checkout, named)
		}
		fixed := snapMust(ResolveSafeSuspendBlockers(fileGit{}, []RepositoryInput{RawSnapshotInput("project", checkout, nil, nil, "")}))
		if len(fixed.ClearedHiddenPaths) != 1 {
			t.Fatalf("%s: %+v", checkout, fixed)
		}
		if status := snapGit(checkout, "status", "--porcelain", "--", "file"); status != " M file" {
			t.Fatalf("%s: the edit is still hidden: %q", checkout, status)
		}
	}
}

func TestBoundaryPrerequisitesRecoverBySHAAndNameRewrittenHistory(t *testing.T) {
	t.Parallel()
	for _, discard := range []bool{false, true} {
		r := newSnapRepo(t)
		r.commit("published boundary\n")
		snapGit(r.checkout, "push", "origin", "main")
		boundary := snapGit(r.checkout, "rev-parse", "HEAD")
		r.commit("local child\n")
		snapshot := r.capture(CheckoutOwnershipManaged())
		if !slices.Contains(snapshot.Metadata.Prerequisites, boundary) {
			t.Fatalf("prerequisites %q", snapshot.Metadata.Prerequisites)
		}
		base := snapGit(r.checkout, "rev-parse", "HEAD~2")
		snapGit(r.origin, "update-ref", "refs/heads/main", base)
		if discard {
			snapGit(r.origin, "reflog", "expire", "--expire=now", "--all")
			snapGit(r.origin, "gc", "--prune=now")
		}
		snapMustDo(os.RemoveAll(r.checkout))
		staging := r.provision("staging")
		_, err := RestoreWorkspaceSnapshot(git231{}, snapshot, staging)
		if discard {
			if err == nil {
				t.Fatal("restore succeeded")
			}
			message := err.Error()
			if !strings.Contains(message, boundary) || !strings.Contains(message, core.RustDebugString(*snapshot.Metadata.OriginURL)) || !strings.Contains(message, "origin may have rewritten history") {
				t.Fatal(message)
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			if snapGit(staging, "rev-parse", "HEAD") != snapshot.Metadata.Head.Commit {
				t.Fatal("restored HEAD differs")
			}
		}
	}
}

func TestLegacyGitRepairsNestedWorktreesAfterTheStagingRename(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	relative := "lanes/legacy"
	snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, relative))
	snapshot := r.capture(CheckoutOwnershipManaged())
	snapMustDo(os.RemoveAll(r.checkout))
	staging := r.provision("staging")
	snapMust(RestoreWorkspaceSnapshot(git231{}, snapshot, staging))
	finalPath := filepath.Join(r.temp, "final")
	snapMustDo(os.Rename(staging, finalPath))
	snapMustDo(RepairWorkspaceSnapshot(git231{}, snapshot, staging, finalPath))
	if snapMust(core.Canonicalize(snapGit(filepath.Join(finalPath, relative), "rev-parse", "--show-toplevel"))) != snapMust(core.Canonicalize(filepath.Join(finalPath, relative))) {
		t.Fatal("nested worktree was not repaired")
	}
}

// Hard-won: 227e874ea: retained Git fidelity regression.
func TestRawOriginRefreshFetchesObjectsWithoutChangingRefsOrFetchHead(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapMustDo(RecordLaunch(fileGit{}, r.checkout, "raw-refresh"))
	launch := snapMust(ReadLaunchRecord(fileGit{}, r.checkout, "raw-refresh"))
	before := snapMust(readAllRefs(fileGit{}, r.checkout))
	fetchHead := filepath.Join(r.checkout, ".git/FETCH_HEAD")
	snapMustDo(os.WriteFile(fetchHead, []byte("unchanged sentinel\n"), 0o644))
	publisher := filepath.Join(r.temp, "publisher")
	snapGit(r.temp, "clone", r.origin, publisher)
	snapMustDo(os.WriteFile(filepath.Join(publisher, "published"), []byte("published after raw launch\n"), 0o644))
	snapGit(publisher, "add", "published")
	snapGit(publisher, "commit", "-m", "published")
	snapGit(publisher, "push", "origin", "main")
	published := snapGit(publisher, "rev-parse", "HEAD")
	r.commit("raw session\n")
	expectedRefs := snapMust(readAllRefs(fileGit{}, r.checkout))
	snapshot := r.capture(CheckoutOwnershipRaw(launch))
	if !reflect.DeepEqual(snapMust(readAllRefs(fileGit{}, r.checkout)), expectedRefs) {
		t.Fatal("refs changed")
	}
	if got := string(snapMust(os.ReadFile(fetchHead))); got != "unchanged sentinel\n" {
		t.Fatalf("FETCH_HEAD %q", got)
	}
	for name := range snapshot.Metadata.Refs {
		if strings.HasPrefix(name, "refs/remotes/") {
			t.Fatalf("snapshot ref %s", name)
		}
	}
	if snapshot.Metadata.RemoteRefsStale {
		t.Fatal("remote refs stale")
	}
	snapGit(r.checkout, "cat-file", "-e", published)
	if before["refs/remotes/origin/main"] != expectedRefs["refs/remotes/origin/main"] {
		t.Fatal("tracking ref moved")
	}
	restored := r.restore(snapshot)
	if snapGit(restored, "rev-parse", "origin/main") != published {
		t.Fatal("restored origin/main differs")
	}
}

// Hard-won: a2932eae2: failed tip downloads reused force-pushed-away tracking refs.
func TestAdvertisedButUnservableTipsNeverUseStaleTrackingEvidence(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	unavailable := "1234567890123456789012345678901234567890"
	// ls-remote advertises a loose ref without reading its object;
	// upload-pack cannot serve it. This exercises a successful query and a
	// real fetch failure.
	snapMustDo(os.WriteFile(filepath.Join(r.origin, "refs/heads/main"), []byte(unavailable+"\n"), 0o644))
	if !strings.Contains(snapGit(r.checkout, "ls-remote", "origin"), unavailable) {
		t.Fatal("origin does not advertise the unavailable tip")
	}
	snapshot := r.capture(CheckoutOwnershipManaged())
	if snapshot.Metadata.RemoteRefsStale {
		t.Fatal("remote refs stale")
	}
	if snapshot.Pack == nil {
		t.Fatal("no pack")
	}
	// Restore receives a fresh provisioned clone, after origin is usable.
	snapGit(r.origin, "update-ref", "refs/heads/main", snapshot.Metadata.Head.Commit)
	restored := filepath.Join(r.temp, "fresh")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, r.provision("fresh")))
	if snapGit(restored, "rev-parse", "HEAD") != snapshot.Metadata.Head.Commit {
		t.Fatal("restored HEAD differs")
	}
	snapGit(restored, "fsck", "--no-reflogs")

	root := newSnapRepo(t)
	module := newSnapRepo(t)
	directory := addSubmodule(root, module)
	snapMustDo(os.WriteFile(filepath.Join(module.origin, "refs/heads/main"), []byte(unavailable+"\n"), 0o644))
	if !strings.Contains(snapGit(directory, "ls-remote", "origin"), unavailable) {
		t.Fatal("module origin does not advertise the unavailable tip")
	}
	_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused.pack"), anyConsent(), nil)
	if _, ok := refusedAs[SnapshotRefusedDirtySubmodule](err); !ok {
		t.Fatalf("%v", err)
	}
}

// Hard-won: bae1ae4d3: custom origin refs excluded trees absent from a normal clone.
func TestCustomOriginRefsDoNotExcludeSharedTrees(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	r.commit("only in custom origin ref\n")
	snapGit(r.checkout, "push", "origin", "HEAD:refs/pull/1/head")
	snapGit(r.checkout, "commit", "--amend", "-m", "distinct commit sharing tree")
	// A drive path follows a third slash in a file URL: file:///C:/...
	fileOrigin := "file://" + r.origin
	if runtime.GOOS == "windows" {
		fileOrigin = "file:///" + filepath.ToSlash(r.origin)
	}
	snapGit(r.checkout, "remote", "set-url", "origin", fileOrigin)
	snapshot := r.capture(CheckoutOwnershipManaged())
	restored := r.restore(snapshot)
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != checkedOut(t, restored, "file", []byte("only in custom origin ref\n")) {
		t.Fatalf("file %q", got)
	}
	snapGit(restored, "fsck", "--no-reflogs")
}

// Hard-won: bae1ae4d3: raw stash filtering discarded a newly stored old object.
func TestRawNewStashMessageKeepsAReusedLaunchObject(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("old stash\n"), 0o644))
	snapGit(r.checkout, "stash", "push", "-m", "old")
	old := snapGit(r.checkout, "rev-parse", "refs/stash")
	snapMustDo(RecordLaunch(fileGit{}, r.checkout, "stash-session"))
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("new stash\n"), 0o644))
	snapGit(r.checkout, "stash", "push", "-m", "new")
	snapGit(r.checkout, "stash", "store", "-m", "reused object", old)
	snapshot := r.capture(CheckoutOwnershipRaw(snapMust(ReadLaunchRecord(fileGit{}, r.checkout, "stash-session"))))
	if len(snapshot.Metadata.Stash) != 2 || snapshot.Metadata.Stash[0].Message != "reused object" {
		t.Fatalf("stash %+v", snapshot.Metadata.Stash)
	}
	restored := r.restore(snapshot)
	if got := snapMust(readStash(fileGit{}, restored)); !reflect.DeepEqual(got, snapshot.Metadata.Stash) {
		t.Fatalf("restored stash %+v", got)
	}
}

// Hard-won: d00d140bd: even fully published leftover state is not represented by a snapshot.
func TestStructuralGitStateRefusesPublishedLeftoversAndCleanModuleWorktreesAndWarnsRaw(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	module := newSnapRepo(t)
	addSubmodule(root, module)
	snapGit(root.checkout, "-c", "protocol.file.allow=always", "submodule", "add", module.origin, "retired")
	snapGit(root.checkout, "commit", "-am", "published retired module")
	snapGit(root.checkout, "push", "origin", "main")
	snapGit(root.checkout, "submodule", "deinit", "-f", "retired")
	leftover := filepath.Join(root.checkout, ".git/modules/retired")
	source := filepath.Join(root.checkout, "sub")
	linked := filepath.Join(source, "local-lane")
	snapGit(source, "worktree", "add", "--detach", linked, "HEAD")
	snapMustDo(os.WriteFile(snapMust(gitPath(fileGit{}, source, "info/exclude")), []byte("local-lane/\n"), 0o644))
	snapGit(source, "worktree", "lock", linked)
	outside := filepath.Join(root.temp, "outside-root-with-module")
	snapGit(root.checkout, "worktree", "add", "--detach", outside)
	snapGit(outside, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "sub")
	locked := filepath.Join(root.temp, "locked-external")
	snapGit(root.checkout, "worktree", "add", "--detach", locked)
	snapGit(root.checkout, "worktree", "lock", locked)
	_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "structure.pack"), anyConsent(), nil)
	if _, ok := refusedAs[SnapshotRefusedUnrepresentedGitState](err); !ok {
		t.Fatalf("%v", err)
	}
	message := err.Error()
	for _, path := range []string{leftover, linked, locked} {
		if !strings.Contains(message, path) {
			t.Fatalf("%s missing from %s", path, message)
		}
	}
	if strings.Contains(message, outside) {
		t.Fatalf("%s is in %s", outside, message)
	}
	if !strings.Contains(message, "worktree remove --force") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "locked") || !strings.Contains(message, "worktree unlock") || !strings.Contains(message, "once it is available") {
		t.Fatal(message)
	}
	if strings.Contains(message, "move it inside") {
		t.Fatal(message)
	}
	raw := root.capture(CheckoutOwnershipRaw(nil))
	if !slices.Contains(raw.Metadata.Notices, rawNotice) {
		t.Fatalf("notices %q", raw.Metadata.Notices)
	}
	if !checkpointExists(filepath.Join(linked, ".git")) || !checkpointExists(leftover) {
		t.Fatal("raw capture removed structural state")
	}
}

// Hard-won: 8251715a1: inactive submodule branches and stashes escaped snapshot loss checks.
func TestInactiveSubmoduleWorkRefusesManagedCaptureAndWarnsRaw(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	module := newSnapRepo(t)
	directory := addSubmodule(root, module)
	published := snapGit(directory, "rev-parse", "HEAD")
	snapGit(directory, "switch", "-c", "private")
	snapMustDo(os.WriteFile(filepath.Join(directory, "file"), []byte("inactive unpublished work\n"), 0o644))
	snapGit(directory, "commit", "-am", "private work")
	snapGit(directory, "checkout", "--detach", published)
	snapMustDo(os.WriteFile(filepath.Join(directory, "file"), []byte("stashed work\n"), 0o644))
	snapGit(directory, "stash", "push", "-m", "private stash")
	capture := func(ownership CheckoutOwnership) (WorkspaceSnapshot, error) {
		return CaptureWorkspaceSnapshot(fileGit{}, root.checkout, ownership, filepath.Join(root.temp, "work.pack"), anyConsent(), nil)
	}
	_, refused := capture(CheckoutOwnershipManaged())
	if _, ok := refusedAs[SnapshotRefusedDirtySubmodule](refused); !ok {
		t.Fatalf("%v", refused)
	}
	if !strings.Contains(refused.Error(), "submodule workspace:sub") {
		t.Fatal(refused)
	}
	raw := snapMust(capture(CheckoutOwnershipRaw(nil)))
	if !slices.Contains(raw.Metadata.Notices, rawNotice) {
		t.Fatalf("notices %q", raw.Metadata.Notices)
	}
	snapGit(directory, "push", "origin", "private")
	if _, err := capture(CheckoutOwnershipManaged()); err == nil {
		t.Fatal("capture with a module stash succeeded")
	}
	snapGit(directory, "stash", "drop")
	snapMust(capture(CheckoutOwnershipManaged()))
}

func TestOriginDependenciesFollowBothSidesOfCredentialRedaction(t *testing.T) {
	const configured = "http://token:secret@127.0.0.1:1/repo.git"
	const recorded = "http://127.0.0.1:1/repo.git"
	for _, tc := range []struct{ name, match string }{
		{"exclusion origin", configured},
		{"recorded origin", recorded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			mirror := filepath.Join(r.checkout, "hidden.git")
			snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".git/info/exclude"), []byte("hidden.git\n"), 0o644))
			snapGit(r.temp, "clone", "-q", "--bare", r.origin, mirror)
			snapGit(r.checkout, "config", "--unset", "remote.origin.url")
			config := filepath.Join(r.temp, "private.config")
			data := fmt.Sprintf("[remote \"origin\"]\nurl = %s\n[url %q]\ninsteadOf = %s\n", configured, mirror, tc.match)
			snapMustDo(os.WriteFile(config, []byte(data), 0o600))
			snapGit(r.checkout, "config", "include.path", config)

			inventory, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			if tc.match == recorded {
				// Only the redacted spelling redirects. Refuse before teardown checks.
				requireRewriteRefusal(t, err)
				_, err = captureRecordedOrigin(r, false)
				requireRewriteRefusal(t, err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			origins := inventory.OriginsRemovedByTeardown
			if len(origins) != 1 || origins[0].Value.ObjectProvider != nil {
				t.Error("inventory missed the mirror inside the checkout")
			}
			_, err = captureRecordedOrigin(r, false)
			if _, ok := refusedAs[SnapshotRefusedOriginRemovedByTeardown](err); !ok {
				t.Errorf("expected teardown refusal, got %T", err)
			}
		})
	}
}

func TestUnavailableHomeOriginInventoryAndCapture(t *testing.T) {
	const origin = "~nonexistent-mj-user-3309/mirror.git"
	r := newSnapRepo(t)
	snapGit(r.checkout, "remote", "set-url", "origin", origin)
	t.Run("managed inventory", func(t *testing.T) {
		inventory, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
		if err != nil {
			t.Fatal(err)
		}
		if inventory.ObservedOrigin == nil || *inventory.ObservedOrigin != origin {
			t.Fatalf("expected inventory to retain %q", origin)
		}
	})
	for name, ownership := range map[string]CheckoutOwnership{"managed": CheckoutOwnershipManaged(), "raw": CheckoutOwnershipRaw(nil)} {
		t.Run(name+" capture", func(t *testing.T) {
			snapshot, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, ownership, filepath.Join(r.temp, name), anyConsent(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !snapshot.Metadata.RemoteRefsStale {
				t.Fatal("expected offline capture using cached origin refs")
			}
		})
	}
}

func TestOriginDependenciesFollowHomeRelativeMirror(t *testing.T) {
	r := newSnapRepo(t)
	t.Setenv("HOME", r.temp)
	snapGit(r.temp, "clone", "--shared", "--bare", r.checkout, "borrow.git")
	snapGit(r.checkout, "remote", "set-url", "origin", "~/borrow.git")
	origins := snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())).OriginsRemovedByTeardown
	if !slices.ContainsFunc(origins, func(origin Scoped[OriginDependency]) bool {
		return origin.Value.ObjectProvider != nil && checkpointPathStartsWith(*origin.Value.ObjectProvider, r.checkout)
	}) {
		t.Fatalf("home mirror's dependency on the checkout was missed: %+v", origins)
	}
}

// Git adds the .git suffixes to the origin as spelled: for `mirror/.` it
// opens `mirror/..git`, not `mirror.git`. A route cleaned to `mirror` would
// inspect the wrong repository, and one inventory holding both spellings must
// inspect both.
func TestOriginDependenciesFollowTheOriginAsSpelled(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	root.commit("only source owns this commit\n")
	mirror := filepath.Join(root.temp, "mirror")
	snapMustDo(os.Mkdir(mirror, 0o755))
	snapGit(root.temp, "clone", "-q", "--bare", root.origin, mirror+".git")
	snapGit(root.temp, "clone", "-q", "--shared", "--bare", root.checkout, filepath.Join(mirror, "..git"))
	borrows := func(origins []Scoped[OriginDependency]) bool {
		return slices.ContainsFunc(origins, func(origin Scoped[OriginDependency]) bool {
			return origin.Value.ObjectProvider != nil && checkpointPathStartsWith(*origin.Value.ObjectProvider, root.checkout)
		})
	}
	snapGit(root.checkout, "remote", "set-url", "origin", mirror+"/.")
	if origins := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged())).OriginsRemovedByTeardown; !borrows(origins) {
		t.Fatalf("origin %s/.: %+v", mirror, origins)
	}
	snapGit(root.checkout, "remote", "set-url", "origin", "../mirror/.")
	if origins := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged())).OriginsRemovedByTeardown; !borrows(origins) {
		t.Fatalf("relative mirror/.: %+v", origins)
	}
	// The checkout's origin names the independent repository and is
	// inspected first; a submodule's names the borrowing one.
	snapGit(root.checkout, "remote", "set-url", "origin", mirror)
	snapGit(root.checkout, "-c", "protocol.file.allow=always", "submodule", "add", "-q", newSnapRepo(t).origin, "sub")
	snapGit(filepath.Join(root.checkout, "sub"), "remote", "set-url", "origin", mirror+"/.")
	if origins := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged())).OriginsRemovedByTeardown; !borrows(origins) {
		t.Fatalf("origins %s and %s/.: %+v", mirror, mirror, origins)
	}
	// A regular file where Git looks first ends its search, as upload-pack
	// fails on it: no repository is inspected, even one that borrows.
	snapGit(filepath.Join(root.checkout, "sub"), "remote", "set-url", "origin", mirror)
	stray := filepath.Join(root.temp, "stray")
	snapMustDo(os.Mkdir(stray, 0o755))
	snapMustDo(os.WriteFile(filepath.Join(stray, ".git"), []byte("not a gitfile\n"), 0o644))
	snapGit(root.temp, "clone", "-q", "--shared", "--bare", root.checkout, stray+".git")
	snapGit(root.checkout, "remote", "set-url", "origin", stray)
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
	if borrows(inventory.OriginsRemovedByTeardown) || !slices.ContainsFunc(inventory.Notices, func(notice string) bool {
		return strings.Contains(notice, "Git's transport opens no repository there")
	}) {
		t.Fatalf("origins %+v, notices %q", inventory.OriginsRemovedByTeardown, inventory.Notices)
	}
}

// An origin whose repository Git opens inside the teardown set must move:
// repacking it would not help. Git can reach that repository through the
// path it opens, a link in that path, or a gitfile.
func TestOriginRepositoryInTheTeardownMustMove(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	hidden := filepath.Join(root.checkout, "hidden.git")
	snapMustDo(os.WriteFile(filepath.Join(root.checkout, ".git/info/exclude"), []byte("hidden.git\n"), 0o644))
	snapGit(root.temp, "clone", "-q", "--bare", root.origin, hidden)
	for _, tc := range []struct {
		name    string
		arrange func(origin string)
	}{
		{"origin.git is a link into the checkout", func(origin string) {
			snapMustDo(os.Symlink(hidden, origin+".git"))
		}},
		{"origin/.git is a link into the checkout", func(origin string) {
			snapMustDo(os.Mkdir(origin, 0o755))
			snapMustDo(os.Symlink(hidden, filepath.Join(origin, ".git")))
		}},
		{"origin.git is a gitfile naming the checkout", func(origin string) {
			snapMustDo(os.WriteFile(origin+".git", []byte("gitdir: "+hidden+"\n"), 0o644))
		}},
	} {
		if runtime.GOOS == "windows" && strings.Contains(tc.name, "link") {
			continue
		}
		origin := filepath.Join(snapMust(os.MkdirTemp(root.temp, "origin-")), "mirror")
		tc.arrange(origin)
		snapGit(root.checkout, "remote", "set-url", "origin", origin)
		origins := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged())).OriginsRemovedByTeardown
		if len(origins) == 0 || slices.ContainsFunc(origins, func(origin Scoped[OriginDependency]) bool { return origin.Value.ObjectProvider != nil }) {
			t.Errorf("%s: origins %+v", tc.name, origins)
		}
		_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused.pack"), anyConsent(), nil)
		if _, ok := refusedAs[SnapshotRefusedOriginRemovedByTeardown](err); !ok || !strings.Contains(err.Error(), "remote set-url origin") || strings.Contains(err.Error(), "repack") {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func requireCheckpointRefusal(t *testing.T, err error) core.Refusal {
	t.Helper()
	refusal, ok := errors.AsType[core.Refusal](err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition || refusal.Unwrap() == nil {
		t.Fatalf("expected a repairable checkpoint refusal with a cause, got %v", err)
	}
	return refusal
}

func requireScopedPreflightRefusal(t *testing.T, checkout, scope, remedy string, private ...string) {
	t.Helper()
	_, err := SuspendPreflight(&core.WorkerSuspendPreflightSpec{Repositories: []core.WorkerPreflightRepo{
		{ID: "first", Path: newSnapRepoIn(core.ShortTempDir(t), "sha1").checkout},
		{ID: "project", Path: checkout},
	}}, SystemGit{})
	requireLocalizedRefusal(t, err, scope, remedy, private...)
}

func requireLocalizedRefusal(t *testing.T, err error, scope, remedy string, private ...string) {
	t.Helper()
	refusal := requireCheckpointRefusal(t, err)
	seen := map[string]bool{}
	for _, language := range []l10n.Language{"en", "es", "fr", "pt-BR"} {
		message := refusal.MessageIn(l10n.For(language))
		if !utf8.ValidString(message) || seen[message] {
			t.Errorf("invalid or untranslated %s message: %q", language, message)
		}
		seen[message] = true
		for _, hidden := range private {
			if strings.Contains(message, hidden) {
				t.Errorf("%s message shows %q: %q", language, hidden, message)
			}
		}
		if !strings.Contains(message, scope) || !strings.Contains(message, remedy) {
			t.Errorf("%s message should name %q and %q: %q", language, scope, remedy, message)
		}
	}
}

// Hard-won: 58c5ca099: an external shared origin lost its only objects during source teardown.
func TestReviewTenthSharedOriginAndRecursiveAlternatesMustBeIndependent(t *testing.T) {
	t.Parallel()
	// The refusal names paths as Git resolves them.
	root := newSnapRepoIn(snapMust(filepath.EvalSymlinks(t.TempDir())), "sha1")
	name := "checkout-owned"
	if runtime.GOOS != "windows" {
		name = "checkout\towned"
	}
	moved := filepath.Join(root.temp, name)
	snapMustDo(os.Rename(root.checkout, moved))
	root.checkout = moved
	root.commit("only source owns this commit\n")
	first := filepath.Join(root.temp, "shared-first.git")
	last := filepath.Join(root.temp, "shared-recursive.git")
	snapGit(root.temp, "clone", "--shared", "--bare", root.checkout, first)
	snapGit(root.temp, "clone", "--shared", "--bare", first, last)
	physicalLast := snapMust(core.Canonicalize(last))
	snapGit(root.checkout, "remote", "set-url", "origin", last)
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
	if !slices.ContainsFunc(inventory.OriginsRemovedByTeardown, func(origin Scoped[OriginDependency]) bool {
		return origin.Value.ObjectProvider != nil && checkpointPathStartsWith(*origin.Value.ObjectProvider, root.checkout)
	}) {
		t.Fatalf("origins %+v", inventory.OriginsRemovedByTeardown)
	}
	_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused.pack"), anyConsent(), nil)
	if _, ok := refusedAs[SnapshotRefusedOriginRemovedByTeardown](err); !ok {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), "repack -a -d") || !strings.Contains(err.Error(), "objects/info/alternates") || !strings.Contains(err.Error(), last) {
		t.Fatal(err)
	}
	// Git's transport opens the same repository for the origin without its
	// .git suffix, and the remedy names that repository.
	snapGit(root.checkout, "remote", "set-url", "origin", strings.TrimSuffix(last, ".git"))
	_, err = CaptureWorkspaceSnapshot(tracingGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "shorthand.pack"), anyConsent(), nil)
	if _, ok := refusedAs[SnapshotRefusedOriginRemovedByTeardown](err); !ok {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), "git -C "+core.PosixQuote(physicalLast)+" repack -a -d") {
		t.Fatal(err)
	}
	snapGit(root.checkout, "remote", "set-url", "origin", last)
	if len(snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipRaw(nil))).OriginsRemovedByTeardown) != 0 {
		t.Fatal("raw inventory reports teardown dependencies")
	}
	alternates := filepath.Join(first, "objects/info/alternates")
	original := snapMust(os.ReadFile(alternates))
	malformed := append(slices.Clone(original), []byte("\"unterminated\n")...)
	snapMustDo(os.WriteFile(alternates, malformed, 0o644))
	_, err = CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "invalid-provider.pack"), anyConsent(), nil)
	message := requireCheckpointRefusal(t, err).Unwrap().Error()
	if !strings.Contains(message, "cannot inspect local origin object storage") || !strings.Contains(message, last) ||
		!strings.Contains(message, "repair its objects/info/alternates") || !strings.Contains(message, filepath.Base(first)) {
		t.Fatal(message)
	}
	requireScopedPreflightRefusal(t, root.checkout, core.CheckoutKey{RepositoryID: "project"}.ScopedPath("origin"),
		"objects/info/alternates", root.temp, filepath.Base(last), filepath.Base(first), "unterminated")
	// Spelled without its .git suffix, the origin is still repaired in the
	// repository Git's transport opens.
	snapGit(root.checkout, "remote", "set-url", "origin", strings.TrimSuffix(last, ".git"))
	_, err = CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "invalid-provider-shorthand.pack"), anyConsent(), nil)
	if !strings.Contains(requireCheckpointRefusal(t, err).Unwrap().Error(), "git -C "+core.PosixQuote(last)+" repack -a -d") {
		t.Fatalf("%v", err)
	}
	// A read error does not establish that an entry is malformed.
	snapMustDo(os.Remove(alternates))
	snapMustDo(os.Mkdir(alternates, 0o755))
	_, err = SuspendPreflight(&core.WorkerSuspendPreflightSpec{Repositories: []core.WorkerPreflightRepo{{ID: "project", Path: root.checkout}}}, SystemGit{})
	if _, refused := core.RefusalOf(err); err == nil || refused {
		t.Fatalf("an unreadable alternates file was classified: %v", err)
	}
	snapMustDo(os.Remove(alternates))
	snapGit(root.checkout, "remote", "set-url", "origin", last)
	snapMustDo(os.WriteFile(alternates, original, 0o644))
	snapGit(last, "repack", "-a", "-d")
	snapMustDo(os.Remove(filepath.Join(last, "objects/info/alternates")))
	if runtime.GOOS != "windows" {
		// Native provider names are canonical. The literal route can still
		// cross a deleted symlink even when its target survives.
		route := filepath.Join(root.checkout, "borrowed-objects")
		snapMustDo(os.Symlink(filepath.Join(root.origin, "objects"), route))
		snapMustDo(os.WriteFile(filepath.Join(last, "objects/info/alternates"), []byte(route+"\n"), 0o644))
		inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
		if !slices.ContainsFunc(inventory.OriginsRemovedByTeardown, func(origin Scoped[OriginDependency]) bool {
			return origin.Value.ObjectProvider != nil && checkpointPathEqual(*origin.Value.ObjectProvider, route)
		}) {
			t.Fatalf("origins %+v", inventory.OriginsRemovedByTeardown)
		}
		snapMustDo(os.Remove(filepath.Join(last, "objects/info/alternates")))
		snapMustDo(os.Remove(route))
	}
	snapshot := root.capture(CheckoutOwnershipManaged())
	if snapshot.Pack != nil {
		t.Fatal("unexpected pack")
	}
	saved := snapshot.Metadata.Head.Commit
	snapMustDo(os.RemoveAll(root.checkout))
	restored := root.restore(snapshot)
	if snapGit(restored, "rev-parse", "HEAD") != saved {
		t.Fatal("restored HEAD differs")
	}
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != checkedOut(t, restored, "file", []byte("only source owns this commit\n")) {
		t.Fatalf("file %q", got)
	}
}

func TestSeededSubmoduleFailuresAreNoticesAndConfigurationIsADeclaredLoss(t *testing.T) {
	t.Parallel()
	forEachSeed(t, 49, 56, func(t *testing.T, seed uint64) {
		t.Logf("snapshot notice property seed=%d", seed)
		r := newSnapRepo(t)
		module := newSnapRepo(t)
		addSubmodule(r, module)
		generatedCommands(r.checkout, []string{""}, seed)
		if seed%2 == 0 {
			// A root-owned gitlink can lie below an old initialized module.
			// Its path prefix must never move it to that module's index.
			pin := snapGit(module.checkout, "rev-parse", "HEAD")
			snapGit(r.checkout, "update-index", "--force-remove", "sub")
			snapGit(r.checkout, "update-index", "--add", "--cacheinfo", fmt.Sprintf("160000,%s,sub/child", pin))
		}
		expected := snapshotState(r.checkout, []string{""})
		snapshot := r.capture(CheckoutOwnershipManaged())
		snapMustDo(os.RemoveAll(r.checkout))
		snapMustDo(os.Rename(module.origin, filepath.Join(module.temp, "offline.git")))
		staging := r.provision("staging")
		baseline := snapshotState(staging, nil).refs
		notices := snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, staging))
		if !slices.ContainsFunc(notices, func(notice string) bool {
			return strings.Contains(notice, "submodule sub") && strings.Contains(notice, "not initialized")
		}) {
			t.Fatalf("seed %d: %q", seed, notices)
		}
		if snapGit(staging, "remote") != "origin" {
			t.Fatal("remotes differ")
		}
		if len(snapMust(configValues(fileGit{}, staging, "remote.origin.pushurl"))) != 0 {
			t.Fatal("push URL survived")
		}
		if snapMust(runGit(fileGit{}, staging, []string{"config", "--local", "--get-regexp", `^url\.`}, nil)).Status != 1 {
			t.Fatal("url rewrite survived")
		}
		assertProjectedState(t, expected, snapshotState(staging, []string{""}), nil, baseline)
	})
}

// Hard-won: 227e874ea: managed origins must survive the complete teardown.
func TestReviewFourteenthLocalShallowOriginsRefuseManagedCapture(t *testing.T) {
	t.Parallel()
	for _, operation := range []bool{false, true} {
		root := newSnapRepo(t)
		root.commit("history below the shallow origin tip\n")
		snapGit(root.checkout, "push", "origin", "main")
		uri := fileDirectoryURL(root.origin)
		shallow := filepath.Join(root.temp, "shallow.git")
		snapGit(root.temp, "clone", "--bare", "--depth", "1", uri, shallow)
		snapGit(root.checkout, "remote", "set-url", "origin", shallow)
		if snapGit(root.checkout, "rev-parse", "--is-shallow-repository") != "false" {
			t.Fatal("source is shallow")
		}
		if operation {
			root.conflict()
			root.startConflict("merge")
		}
		index := snapMust(os.ReadFile(filepath.Join(root.checkout, ".git/index")))
		file := snapMust(os.ReadFile(filepath.Join(root.checkout, "file")))
		_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused.pack"), anyConsent(), nil)
		state, ok := refusedAs[SnapshotRefusedUnrepresentedGitState](err)
		if !ok || !slices.ContainsFunc(state.Directories, func(row Scoped[string]) bool { return checkpointPathEndsWith(row.Value, "shallow") }) {
			t.Fatalf("%v", err)
		}
		if !reflect.DeepEqual(snapMust(os.ReadFile(filepath.Join(root.checkout, ".git/index"))), index) {
			t.Fatal("index changed")
		}
		if !reflect.DeepEqual(snapMust(os.ReadFile(filepath.Join(root.checkout, "file"))), file) {
			t.Fatal("file changed")
		}
		if checkpointExists(filepath.Join(root.checkout, ".git/MERGE_HEAD")) != operation {
			t.Fatal("merge state changed")
		}
	}
	root := newSnapRepo(t)
	module := newSnapRepo(t)
	module.commit("module ancestry\n")
	snapGit(module.checkout, "push", "origin", "main")
	directory := addSubmodule(root, module)
	shallow := filepath.Join(module.temp, "shallow.git")
	uri := fileDirectoryURL(module.origin)
	snapGit(module.temp, "clone", "--bare", "--depth", "1", uri, shallow)
	snapGit(directory, "remote", "set-url", "origin", shallow)
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
	if !slices.ContainsFunc(inventory.Presence, func(row Scoped[string]) bool { return checkpointPathStartsWith(row.Value, shallow) }) {
		t.Fatalf("%+v", inventory)
	}
}

// Hard-won: 227e874ea: managed origins must survive the complete teardown.
func TestReviewSeventhUninitializedModuleMirrorsMustSurviveTeardown(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	module := newSnapRepo(t)
	addSubmodule(root, module)
	snapGit(root.checkout, "submodule", "deinit", "-f", "sub")
	snapMustDo(os.RemoveAll(filepath.Join(root.checkout, ".git/modules")))
	mirror := filepath.Join(root.checkout, "mirror.git")
	snapGit(root.temp, "clone", "--bare", module.origin, mirror)
	snapMustDo(os.WriteFile(filepath.Join(root.checkout, ".git/info/exclude"), []byte("mirror.git\n"), 0o644))
	host := newHostGit(root.temp, "module-routes")
	snapGit(root.temp, "config", "--file", host.global, fmt.Sprintf("url.%s.insteadOf", mirror), "module-mirror:")
	snapGit(root.checkout, "config", fmt.Sprintf("url.%s.insteadOf", module.origin), "module-mirror:")
	snapGit(root.checkout, "config", "-f", ".gitmodules", "submodule.sub.url", "module-mirror:")
	for _, changedPin := range []bool{false, true} {
		if changedPin {
			module.commit("new pin\n")
			snapGit(module.checkout, "push", mirror, "main")
			snapGit(root.checkout, "update-index", "--cacheinfo", fmt.Sprintf("160000,%s,sub", snapGit(module.checkout, "rev-parse", "HEAD")))
		}
		inventory := snapMust(WorkspaceInventoryOf(host, root.checkout, CheckoutOwnershipManaged()))
		if len(inventory.OriginsRemovedByTeardown) != 1 {
			t.Fatalf("origins %+v", inventory.OriginsRemovedByTeardown)
		}
		dependency := inventory.OriginsRemovedByTeardown[0]
		if dependency.Value.CanonicalPath != snapMust(core.Canonicalize(mirror)) {
			t.Fatalf("canonical %q", dependency.Value.CanonicalPath)
		}
		if dependency.Value.ModuleURLKey == nil || *dependency.Value.ModuleURLKey != "submodule.sub.url" {
			t.Fatalf("module key %v", dependency.Value.ModuleURLKey)
		}
		_, err := CaptureWorkspaceSnapshot(host, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused.pack"), anyConsent(), nil)
		if _, ok := refusedAs[SnapshotRefusedOriginRemovedByTeardown](err); !ok {
			t.Fatalf("%v", err)
		}
		if !strings.Contains(err.Error(), "config -f .gitmodules") {
			t.Fatal(err)
		}
		if len(snapMust(WorkspaceInventoryOf(host, root.checkout, CheckoutOwnershipRaw(nil))).OriginsRemovedByTeardown) != 0 {
			t.Fatal("raw inventory reports teardown dependencies")
		}
	}
	// Updating .gitmodules to an independent origin removes the dependency.
	snapGit(root.checkout, "config", "-f", ".gitmodules", "submodule.sub.url", mirror)
	snapGit(root.checkout, "config", "-f", ".gitmodules", "submodule.sub.url", module.origin)
	if len(snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged())).OriginsRemovedByTeardown) != 0 {
		t.Fatal("independent origin still reported")
	}
}

// Hard-won: 227e874ea: managed origins must survive the complete teardown.
func TestReviewTenthModuleOriginsCannotBorrowFromInitializedOrCachedAdmins(t *testing.T) {
	t.Parallel()
	for _, initialized := range []bool{true, false} {
		root := newSnapRepo(t)
		module := newSnapRepo(t)
		directory := addSubmodule(root, module)
		mirror := filepath.Join(root.temp, "module-shared.git")
		snapGit(root.temp, "clone", "--shared", "--bare", directory, mirror)
		snapGit(directory, "remote", "set-url", "origin", mirror)
		if !initialized {
			snapGit(root.checkout, "config", "-f", ".gitmodules", "submodule.sub.url", mirror)
			snapGit(root.checkout, "add", ".gitmodules")
			snapGit(root.checkout, "submodule", "deinit", "-f", "sub")
		}
		inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
		expectedModules := snapMust(core.Canonicalize(filepath.Join(root.checkout, ".git/modules")))
		if !slices.ContainsFunc(inventory.OriginsRemovedByTeardown, func(origin Scoped[OriginDependency]) bool {
			if origin.Value.ObjectProvider == nil {
				return false
			}
			provider := *origin.Value.ObjectProvider
			if canonical, err := core.Canonicalize(provider); err == nil {
				provider = canonical
			}
			return checkpointPathStartsWith(provider, expectedModules)
		}) {
			t.Fatalf("initialized %v: origins %+v", initialized, inventory.OriginsRemovedByTeardown)
		}
		_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused.pack"), anyConsent(), nil)
		if _, ok := refusedAs[SnapshotRefusedOriginRemovedByTeardown](err); !ok {
			t.Fatalf("%v", err)
		}
		snapGit(mirror, "repack", "-a", "-d")
		snapMustDo(os.Remove(filepath.Join(mirror, "objects/info/alternates")))
		if !initialized {
			snapMustDo(os.RemoveAll(filepath.Join(root.checkout, ".git/modules")))
		}
		root.capture(CheckoutOwnershipManaged())
	}
}

// Hard-won: 227e874ea: managed origins must survive the complete teardown.
func TestReviewEdgeManagedOriginsMustSurviveAllSelectedTeardownRoots(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	mirror := filepath.Join(root.checkout, "hidden.git")
	snapMustDo(os.WriteFile(filepath.Join(root.checkout, ".git/info/exclude"), []byte("hidden.git\n"), 0o644))
	snapGit(root.temp, "clone", "--bare", root.origin, mirror)
	root.conflict()
	root.startConflict("merge")
	firstBlocker := func(checkout string) SnapshotRefused {
		inventory := snapMust(WorkspaceInventoryOf(fileGit{}, checkout, CheckoutOwnershipManaged()))
		if len(inventory.Blockers) == 0 {
			t.Fatal("no blockers")
		}
		return inventory.Blockers[0].Kind
	}
	for _, origin := range []string{mirror, fileDirectoryURL(mirror)} {
		snapGit(root.checkout, "remote", "set-url", "origin", origin)
		if _, ok := firstBlocker(root.checkout).(SnapshotRefusedOriginRemovedByTeardown); !ok {
			t.Fatalf("%s: blocker %v", origin, firstBlocker(root.checkout))
		}
		_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "refused"), anyConsent(), nil)
		if _, ok := refusedAs[SnapshotRefusedOriginRemovedByTeardown](err); !ok {
			t.Fatalf("%v", err)
		}
		if !strings.Contains(err.Error(), "git remote set-url origin <new path>") {
			t.Fatal(err)
		}
		if !checkpointExists(filepath.Join(root.checkout, ".git/MERGE_HEAD")) {
			t.Fatal("merge aborted")
		}
	}
	if runtime.GOOS != "windows" {
		alias := filepath.Join(root.temp, "outside-alias.git")
		snapMustDo(os.Symlink(mirror, alias))
		snapGit(root.checkout, "remote", "set-url", "origin", alias)
		if _, ok := firstBlocker(root.checkout).(SnapshotRefusedOriginRemovedByTeardown); !ok {
			t.Fatal("symlinked alias not refused")
		}
	}
	snapGit(root.checkout, "config", fmt.Sprintf("url.%s.insteadOf", mirror), "internal:")
	snapGit(root.checkout, "remote", "set-url", "origin", "internal:")
	if _, ok := firstBlocker(root.checkout).(SnapshotRefusedOriginRemovedByTeardown); !ok {
		t.Fatal("rewritten origin not refused")
	}
	if len(snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipRaw(nil))).OriginsRemovedByTeardown) != 0 {
		t.Fatal("raw inventory reports teardown dependencies")
	}

	parent := newSnapRepo(t)
	module := newSnapRepo(t)
	directory := addSubmodule(parent, module)
	moduleMirror := filepath.Join(parent.checkout, "module-mirror.git")
	snapMustDo(os.WriteFile(filepath.Join(parent.checkout, ".git/info/exclude"), []byte("module-mirror.git\n"), 0o644))
	snapGit(parent.temp, "clone", "--bare", module.origin, moduleMirror)
	snapGit(parent.checkout, "config", "submodule.sub.url", moduleMirror)
	snapGit(directory, "remote", "set-url", "origin", moduleMirror)
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, parent.checkout, CheckoutOwnershipManaged()))
	if len(inventory.OriginsRemovedByTeardown) == 0 || !checkpointPathEqual(inventory.OriginsRemovedByTeardown[0].Checkout.CheckoutPath, "sub") {
		t.Fatalf("origins %+v", inventory.OriginsRemovedByTeardown)
	}

	dependent := newSnapRepo(t)
	snapGit(dependent.checkout, "remote", "set-url", "origin", moduleMirror)
	var inputs []RepositoryInput
	for _, entry := range []struct {
		id   string
		repo *snapRepo
	}{{"dependent", dependent}, {"parent", parent}} {
		inputs = append(inputs, RepositoryInput{
			ID:        entry.id,
			Checkout:  entry.repo.checkout,
			Ownership: CheckoutOwnershipManaged(),
			PackPath:  filepath.Join(entry.repo.temp, "cross-root"),
		})
	}
	sessionInventory := snapMust(SessionInventory(fileGit{}, inputs))
	if blockers := sessionInventory["dependent"].Blockers; len(blockers) == 0 {
		t.Fatal("dependent has no blockers")
	} else if _, ok := blockers[0].Kind.(SnapshotRefusedOriginRemovedByTeardown); !ok {
		t.Fatalf("blocker %v", blockers[0].Kind)
	}
	_, err := CaptureSessionSnapshot(fileGit{}, inputs, SessionCaptureConsent{})
	if _, ok := refusedAs[SnapshotRefusedOriginRemovedByTeardown](err); !ok {
		t.Fatalf("%v", err)
	}
}

// Hard-won: 3f919bd96: capture inherited the archival runner's lazy-promisor-fetch prohibition.
func TestIntegrationReviewPartialCloneHydratesRemovedOriginHistoryForPack(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	originalSource := root.checkout
	historical := strings.Repeat("promised historical content\n", 4000)
	snapMustDo(os.WriteFile(filepath.Join(root.checkout, "historical"), []byte(historical), 0o644))
	snapGit(root.checkout, "add", "historical")
	snapGit(root.checkout, "commit", "-m", "history retained only locally")
	snapGit(root.checkout, "push", "origin", "main")
	blob := snapGit(root.checkout, "rev-parse", "HEAD:historical")
	snapGit(root.origin, "config", "uploadpack.allowFilter", "true")
	snapGit(root.origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	partial := filepath.Join(root.temp, "partial")
	snapGit(root.temp, "clone", "--filter=blob:none", "--no-checkout", fileDirectoryURL(root.origin), partial)
	snapGit(partial, "branch", "retained", "HEAD")
	snapGit(root.checkout, "checkout", "--orphan", "replacement")
	snapGit(root.checkout, "rm", "-rf", ".")
	snapMustDo(os.WriteFile(filepath.Join(root.checkout, "current"), []byte("new origin root\n"), 0o644))
	snapGit(root.checkout, "add", "current")
	snapGit(root.checkout, "commit", "-m", "replace origin history")
	snapGit(root.checkout, "push", "--force", "origin", "HEAD:main")
	snapGit(partial, "fetch", "origin")
	snapMust(gitText(newCaptureGit(fileGit{}), partial, []string{"checkout", "-B", "main", "origin/main"}))
	absent := snapMust(runGit(fileGit{}, partial, []string{"cat-file", "-e", blob}, nil))
	if absent.Status == 0 {
		t.Fatal("fixture unexpectedly hydrated the historical blob")
	}
	root.checkout = partial
	snapshot := root.capture(CheckoutOwnershipManaged())
	if snapshot.Pack == nil {
		t.Fatal("no pack")
	}
	snapMustDo(os.RemoveAll(root.checkout))
	snapMustDo(os.RemoveAll(originalSource))
	snapGit(root.origin, "reflog", "expire", "--expire=now", "--all")
	snapGit(root.origin, "gc", "--prune=now")
	restored := root.restore(snapshot)
	if got := snapGit(restored, "show", "retained:historical"); got != strings.TrimRight(historical, "\n") {
		t.Fatal("historical content differs")
	}
	snapGit(restored, "fsck", "--full")
}

func TestRawCaptureWithoutLaunchRecordKeepsAllLocalRefsAndStashes(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapGit(r.checkout, "branch", "extra-branch")
	snapGit(r.checkout, "tag", "v-local")
	snapGit(r.checkout, "notes", "add", "-m", "local note")
	head := snapGit(r.checkout, "rev-parse", "HEAD")
	snapGit(r.checkout, "update-ref", "refs/mj/durable-keep", head)
	r.commit("base tracked\n")
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "a.txt"), []byte("stashed change\n"), 0o644))
	snapGit(r.checkout, "add", "a.txt")
	snapGit(r.checkout, "stash", "push", "-m", "raw stash")

	snapshot := r.capture(CheckoutOwnershipRaw(nil))
	for _, name := range []string{"refs/heads/main", "refs/heads/extra-branch", "refs/tags/v-local", "refs/notes/commits", "refs/mj/durable-keep"} {
		if _, ok := snapshot.Metadata.Refs[name]; !ok {
			t.Fatalf("missing %s", name)
		}
	}
	if _, ok := snapshot.Metadata.Refs["refs/stash"]; ok {
		t.Fatal("refs/stash saved as a ref")
	}
	if len(snapshot.Metadata.Stash) != 1 {
		t.Fatalf("stash %+v", snapshot.Metadata.Stash)
	}
}

func TestRecordLaunchIfAbsentFromSubdirectoryIsIdempotentAndRemovable(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	sub := filepath.Join(r.checkout, "nested/sub")
	snapMustDo(os.MkdirAll(sub, 0o755))
	snapMustDo(RecordLaunchIfAbsent(SystemGit{}, sub, "session-a"))
	snapMustDo(RecordLaunchIfAbsent(SystemGit{}, sub, "session-b"))

	snapGit(r.checkout, "branch", "post-launch")
	snapMustDo(RecordLaunchIfAbsent(SystemGit{}, sub, "session-a"))

	a := snapMust(ReadLaunchRecord(SystemGit{}, r.checkout, "session-a"))
	if a == nil {
		t.Fatal("session-a launch record")
	}
	if _, ok := a.Refs["refs/heads/post-launch"]; ok {
		t.Fatal("launch record was rewritten")
	}

	snapMustDo(RemoveLaunchRecord(SystemGit{}, sub, "session-a"))
	if snapMust(ReadLaunchRecord(SystemGit{}, r.checkout, "session-a")) != nil {
		t.Fatal("session-a still recorded")
	}
	if snapMust(ReadLaunchRecord(SystemGit{}, r.checkout, "session-b")) == nil {
		t.Fatal("session-b removed")
	}
}

func TestPrepareLaunchRecordWritesNothingAndKeepsTheStateItRead(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("stashed\n"), 0o644))
	snapGit(r.checkout, "stash", "push", "-m", "before launch")
	head := snapGit(r.checkout, "rev-parse", "HEAD")
	common := filepath.Join(r.checkout, ".git")

	prepared := snapMust(PrepareLaunchRecord(SystemGit{}, r.checkout, "session-a"))
	if prepared == nil {
		t.Fatal("no prepared record")
	}
	if _, err := os.Lstat(filepath.Join(common, "mj")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("preparing created %s: %v", filepath.Join(common, "mj"), err)
	}

	snapGit(r.checkout, "branch", "post-launch")
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "later"), []byte("later\n"), 0o644))
	snapGit(r.checkout, "stash", "push", "--include-untracked", "-m", "after launch")
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("moved\n"), 0o644))
	snapGit(r.checkout, "commit", "-am", "moved head")
	snapMustDo(prepared.WriteIfAbsent(context.Background()))

	record := snapMust(ReadLaunchRecord(SystemGit{}, r.checkout, "session-a"))
	if record == nil {
		t.Fatal("session-a launch record")
	}
	if record.Base != head {
		t.Fatalf("base %s, want the HEAD read while preparing %s", record.Base, head)
	}
	if _, ok := record.Refs["refs/heads/post-launch"]; ok {
		t.Fatal("record holds a ref created after preparing")
	}
	if len(record.Stash) != 1 || !strings.Contains(record.Stash[0].Message, "before launch") {
		t.Fatalf("stash %+v", record.Stash)
	}
	entries := snapMust(os.ReadDir(filepath.Join(common, "mj/sessions/session-a")))
	if len(entries) != 1 || entries[0].Name() != "launch" {
		t.Fatalf("leftover files beside the record: %v", entries)
	}
}

func TestPreparedLaunchRecordDoesNotReplaceAnExistingRecord(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	first := snapMust(PrepareLaunchRecord(SystemGit{}, r.checkout, "session-a"))
	snapGit(r.checkout, "branch", "winner")
	winner := snapMust(PrepareLaunchRecord(SystemGit{}, r.checkout, "session-a"))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := winner.WriteIfAbsent(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write returned %v", err)
	}
	if _, err := os.Lstat(filepath.Join(r.checkout, ".git/mj")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("canceled write created files: %v", err)
	}
	snapMustDo(winner.WriteIfAbsent(context.Background()))

	// The first record was prepared before the winner landed.
	snapMustDo(first.WriteIfAbsent(context.Background()))
	record := snapMust(ReadLaunchRecord(SystemGit{}, r.checkout, "session-a"))
	if _, ok := record.Refs["refs/heads/winner"]; !ok {
		t.Fatalf("the first writer replaced the winner: %+v", record.Refs)
	}
	if again := snapMust(PrepareLaunchRecord(SystemGit{}, r.checkout, "session-a")); again != nil {
		t.Fatal("prepared a record for a session that has one")
	}
	entries := snapMust(os.ReadDir(filepath.Join(r.checkout, ".git/mj/sessions/session-a")))
	if len(entries) != 1 {
		t.Fatalf("leftover files beside the record: %v", entries)
	}
}

func TestHistoryCutoffCaptureAndRestoreWithoutOriginOrLaterHistory(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	cutoff := snapGit(r.checkout, "rev-parse", "HEAD")
	// Add a later commit to origin that must never leak into the cutoff
	// session.
	r.commit("later upstream commit\n")
	later := snapGit(r.checkout, "rev-parse", "HEAD")
	snapGit(r.checkout, "push", "origin", "main")

	// Provision a cutoff checkout with no origin and only history up to
	// cutoff.
	cutoffCheckout := filepath.Join(r.temp, "cutoff-checkout")
	snapMustDo(os.MkdirAll(cutoffCheckout, 0o755))
	snapGit(cutoffCheckout, "init", "-b", "main")
	snapGit(cutoffCheckout, "config", "user.name", "Test")
	snapGit(cutoffCheckout, "config", "user.email", "test@example.com")
	snapGit(cutoffCheckout, "fetch", r.origin, cutoff)
	snapGit(cutoffCheckout, "checkout", "-B", "main", "FETCH_HEAD")

	// Agent work beyond cutoff: commit, branch, stash, staged+unstaged
	// edits, and even a manually added origin remote pointing at the full
	// repo.
	snapGit(cutoffCheckout, "remote", "add", "origin", fileDirectoryURL(r.origin))
	snapGit(cutoffCheckout, "checkout", "-b", "work")
	snapMustDo(os.WriteFile(filepath.Join(cutoffCheckout, "a.txt"), []byte("cutoff work commit\n"), 0o644))
	snapGit(cutoffCheckout, "add", "a.txt")
	snapGit(cutoffCheckout, "commit", "-m", "cutoff work")
	workHead := snapGit(cutoffCheckout, "rev-parse", "HEAD")
	snapMustDo(os.WriteFile(filepath.Join(cutoffCheckout, "a.txt"), []byte("stashed change\n"), 0o644))
	snapGit(cutoffCheckout, "stash", "push", "-m", "cutoff stash")
	snapMustDo(os.WriteFile(filepath.Join(cutoffCheckout, "a.txt"), []byte("staged change\n"), 0o644))
	snapGit(cutoffCheckout, "add", "a.txt")
	snapMustDo(os.WriteFile(filepath.Join(cutoffCheckout, "a.txt"), []byte("unstaged change\n"), 0o644))

	input := RepositoryInput{
		ID:         "repo",
		Checkout:   cutoffCheckout,
		Ownership:  CheckoutOwnershipManaged(),
		PackPath:   filepath.Join(r.temp, "cutoff.pack"),
		Exclusions: ExclusionSource{Kind: ExclusionSourceCommits, Commits: []string{cutoff}},
	}
	snapshot := snapMust(CaptureSessionSnapshot(fileGit{}, []RepositoryInput{input}, SessionCaptureConsent{})).Repositories["repo"]

	if !snapshot.Metadata.HistoryCutoff || snapshot.Metadata.OriginURL != nil || len(snapshot.Metadata.BranchTracking) != 0 {
		t.Fatalf("metadata %+v", snapshot.Metadata)
	}
	if snapshot.Pack == nil || len(snapshot.Metadata.Stash) != 1 || snapshot.Metadata.WorkingState == nil {
		t.Fatalf("snapshot %+v", snapshot)
	}

	// Restore onto a fresh cutoff clone that has no origin remote.
	fresh := filepath.Join(r.temp, "cutoff-fresh")
	snapMustDo(os.MkdirAll(fresh, 0o755))
	snapGit(fresh, "init", "-b", "main")
	snapGit(fresh, "config", "user.name", "Test")
	snapGit(fresh, "config", "user.email", "test@example.com")
	snapGit(fresh, "fetch", r.origin, cutoff)
	snapGit(fresh, "checkout", "-B", "main", "FETCH_HEAD")

	notices := snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, fresh))
	if len(notices) != 0 {
		t.Fatalf("notices %q", notices)
	}
	if snapGit(fresh, "rev-parse", "HEAD") != workHead {
		t.Fatal("restored HEAD differs")
	}
	if snapGit(fresh, "branch", "--show-current") != "work" {
		t.Fatal("restored branch differs")
	}
	if got := string(snapMust(os.ReadFile(filepath.Join(fresh, "a.txt")))); got != "unstaged change\n" {
		t.Fatalf("a.txt %q", got)
	}
	if snapGit(fresh, "show", ":a.txt") != "staged change" {
		t.Fatal("staged change differs")
	}
	if len(gitLines(snapGit(fresh, "stash", "list"))) != 1 {
		t.Fatal("stash list differs")
	}
	// No origin remote was created and later upstream history was never
	// fetched.
	if snapMust(runGit(fileGit{}, fresh, []string{"remote", "get-url", "origin"}, nil)).Status == 0 {
		t.Fatal("origin was created")
	}
	if snapMust(runGit(fileGit{}, fresh, []string{"cat-file", "-e", later}, nil)).Status == 0 {
		t.Fatal("later history was fetched")
	}

	// Live capture obeys the same cutoff even if the agent added an origin.
	originURL := fileDirectoryURL(r.origin)
	live := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, cutoffCheckout, filepath.Join(r.temp, "live-cutoff.pack"),
		&originURL, nil, &[]string{cutoff}, false, false))
	if !live.Metadata.HistoryCutoff {
		t.Fatal("the live capture is not a history cutoff")
	}
	if live.Metadata.OriginURL != nil {
		t.Fatalf("the live capture kept the origin %q", *live.Metadata.OriginURL)
	}
	if len(live.Metadata.BranchTracking) != 0 {
		t.Fatalf("branch tracking %v", live.Metadata.BranchTracking)
	}
	liveFresh := filepath.Join(r.temp, "live-cutoff-fresh")
	snapMustDo(os.MkdirAll(liveFresh, 0o755))
	snapGit(liveFresh, "init", "-b", "main")
	snapGit(liveFresh, "config", "user.name", "Test")
	snapGit(liveFresh, "config", "user.email", "test@example.com")
	snapGit(liveFresh, "fetch", r.origin, cutoff)
	snapGit(liveFresh, "checkout", "-B", "main", "FETCH_HEAD")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, live, liveFresh))
	if snapGit(liveFresh, "rev-parse", "HEAD") != workHead {
		t.Fatal("the live restore's HEAD differs")
	}
	if got := string(snapMust(os.ReadFile(filepath.Join(liveFresh, "a.txt")))); got != "unstaged change\n" {
		t.Fatalf("a.txt %q", got)
	}
	if snapMust(runGit(fileGit{}, liveFresh, []string{"cat-file", "-e", later}, nil)).Status == 0 {
		t.Fatal("later history was fetched by the live restore")
	}
	if snapMust(runGit(fileGit{}, liveFresh, []string{"remote", "get-url", "origin"}, nil)).Status == 0 {
		t.Fatal("the live restore created an origin")
	}
}

func TestHistoryCutoffRestoreFailsVisiblyWhenPrerequisiteMissingWithoutFetching(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	cutoff := snapGit(r.checkout, "rev-parse", "HEAD")
	snapGit(r.checkout, "remote", "remove", "origin")
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "a.txt"), []byte("after cutoff\n"), 0o644))
	snapGit(r.checkout, "add", "a.txt")
	snapGit(r.checkout, "commit", "-m", "after cutoff")

	input := RepositoryInput{
		ID:         "repo",
		Checkout:   r.checkout,
		Ownership:  CheckoutOwnershipManaged(),
		PackPath:   filepath.Join(r.temp, "cutoff-missing-prereq.pack"),
		Exclusions: ExclusionSource{Kind: ExclusionSourceCommits, Commits: []string{cutoff}},
	}
	snapshot := snapMust(CaptureSessionSnapshot(fileGit{}, []RepositoryInput{input}, SessionCaptureConsent{})).Repositories["repo"]
	if !slices.Contains(snapshot.Metadata.Prerequisites, cutoff) {
		t.Fatalf("prerequisites %q", snapshot.Metadata.Prerequisites)
	}

	// Destination is an unrelated empty repo that DOES have origin pointing
	// to r.origin (which contains cutoff). Restore must still refuse to
	// fetch.
	dest := filepath.Join(r.temp, "dest-missing-prereq")
	snapMustDo(os.MkdirAll(dest, 0o755))
	snapGit(dest, "init", "-b", "main")
	snapGit(dest, "remote", "add", "origin", fileDirectoryURL(r.origin))

	_, err := RestoreWorkspaceSnapshot(fileGit{}, snapshot, dest)
	if err == nil || !strings.Contains(err.Error(), cutoff) || !strings.Contains(err.Error(), "refusing to fetch later history") {
		t.Fatalf("unexpected error: %v", err)
	}
	if snapMust(runGit(fileGit{}, dest, []string{"cat-file", "-e", cutoff}, nil)).Status == 0 {
		t.Fatal("restore must not fetch missing prerequisites")
	}
}

func TestHistoryCutoffRefusesInitializedSubmodulesBeforeTeardown(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	subOrigin := filepath.Join(r.temp, "sub.git")
	subSource := filepath.Join(r.temp, "sub-src")
	snapGit(r.temp, "init", "--bare", "-b", "main", subOrigin)
	snapGit(r.temp, "clone", subOrigin, subSource)
	snapMustDo(os.WriteFile(filepath.Join(subSource, "s.txt"), []byte("sub\n"), 0o644))
	snapGit(subSource, "add", "s.txt")
	snapGit(subSource, "commit", "-m", "sub base")
	snapGit(subSource, "push", "origin", "main")

	cutoff := snapGit(r.checkout, "rev-parse", "HEAD")
	snapGit(r.checkout, "remote", "remove", "origin")
	snapGit(r.checkout, "-c", "protocol.file.allow=always", "submodule", "add", subOrigin, "vendor/sub")
	snapGit(r.checkout, "commit", "-m", "add submodule")
	// Create a local unpushed commit inside the initialized submodule and
	// stage it.
	subPath := filepath.Join(r.checkout, "vendor/sub")
	snapMustDo(os.WriteFile(filepath.Join(subPath, "s.txt"), []byte("local sub commit\n"), 0o644))
	snapGit(subPath, "add", "s.txt")
	snapGit(subPath, "commit", "-m", "local submodule commit")
	snapGit(r.checkout, "add", "vendor/sub")

	input := RepositoryInput{
		ID:         "repo",
		Checkout:   r.checkout,
		Ownership:  CheckoutOwnershipManaged(),
		PackPath:   filepath.Join(r.temp, "cutoff-sub.pack"),
		Exclusions: ExclusionSource{Kind: ExclusionSourceCommits, Commits: []string{cutoff}},
	}
	_, err := CaptureSessionSnapshot(fileGit{}, []RepositoryInput{input}, SessionCaptureConsent{})
	if _, ok := refusedAs[SnapshotRefusedDirtySubmodule](err); !ok {
		t.Fatalf("expected DirtySubmodule refusal, got: %v", err)
	}
}

func TestConsentStalenessRefusesNewUntrackedOrKeepDirFileAfterCleanPreflight(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	keepDir := filepath.Join(r.checkout, ".mj/keep")
	input := RepositoryInput{
		ID:        "workspace",
		Checkout:  r.checkout,
		Ownership: CheckoutOwnershipManaged(),
		PackPath:  filepath.Join(r.temp, "stale.pack"),
		KeepDir:   &keepDir,
	}
	inputs := []RepositoryInput{input}
	// 1. Preflight sees a clean workspace (no untracked files, no keep-dir
	// files).
	inventory := snapMust(SessionInventory(fileGit{}, inputs))
	if len(inventory["workspace"].Untracked) != 0 {
		t.Fatalf("untracked %+v", inventory["workspace"].Untracked)
	}
	snapMustDo(CheckKeepDirConsent(inventory["workspace"].Checkout, keepDir, false, nil))

	// 2. A file appears before the capture cut. Capture with no untracked
	// consent refuses.
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "late-scratch.txt"), []byte("created after preflight\n"), 0o644))
	_, err := CaptureSessionSnapshot(fileGit{}, inputs, SessionCaptureConsent{})
	if _, ok := refusedAs[SnapshotRefusedUntracked](err); !ok {
		t.Fatalf("expected Untracked refusal, got: %v", err)
	}

	// 3. A file created in `.mj/keep/` after preflight is owned solely by
	// keep_dir scanning (never duplicated into inventory.untracked), and is
	// refused directly by CaptureSessionSnapshot as well as
	// CheckKeepDirConsent.
	snapMustDo(os.Remove(filepath.Join(r.checkout, "late-scratch.txt")))
	snapMustDo(os.MkdirAll(keepDir, 0o755))
	snapMustDo(os.WriteFile(filepath.Join(keepDir, "note.txt"), []byte("keep note\n"), 0o644))
	inventoryWithKeep := snapMust(SessionInventory(fileGit{}, inputs))
	if len(inventoryWithKeep["workspace"].Untracked) != 0 {
		t.Fatalf("keep_dir files must not be duplicated into inventory.untracked: %+v", inventoryWithKeep["workspace"].Untracked)
	}
	_, err = CaptureSessionSnapshot(fileGit{}, inputs, SessionCaptureConsent{})
	if _, ok := refusedAs[SnapshotRefusedUntracked](err); !ok {
		t.Fatalf("expected Untracked refusal from CaptureSessionSnapshot, got: %v", err)
	}
	err = CheckKeepDirConsent(inventory["workspace"].Checkout, keepDir, false, nil)
	if _, ok := refusedAs[SnapshotRefusedUntracked](err); !ok {
		t.Fatalf("expected Untracked refusal for keep-dir file, got: %v", err)
	}
	// Blanket discard consent covers the final inventory, and the resulting
	// manifest can report what was omitted after preflight.
	snapMustDo(os.WriteFile(filepath.Join(r.checkout, "late-scratch.txt"), []byte("new scratch\n"), 0o644))
	consent := SessionCaptureConsent{Repositories: map[string]CaptureConsent{
		"workspace": {Untracked: true},
	}}
	snapshot := snapMust(CaptureSessionSnapshot(fileGit{}, inputs, consent))
	index := slices.IndexFunc(snapshot.Repositories["workspace"].Metadata.Notices, func(notice string) bool {
		return strings.HasPrefix(notice, DroppedUntrackedNoticePrefix)
	})
	if index < 0 {
		t.Fatalf("notices %q", snapshot.Repositories["workspace"].Metadata.Notices)
	}
	notice := snapshot.Repositories["workspace"].Metadata.Notices[index]
	if !strings.HasPrefix(notice, "Dropped untracked items: 2") {
		t.Fatal(notice)
	}
	if !strings.Contains(notice, "late-scratch.txt") || !strings.Contains(notice, ".mj/keep/") {
		t.Fatal(notice)
	}
}

func TestHiddenTrackedFlagsAreDetectedAndRemedyUsesSeparateCommands(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	snapGit(root.checkout, "update-index", "--skip-worktree", "--", "file")
	hidden := snapMust(HiddenTrackedPaths(fileGit{}, root.checkout))
	if len(hidden) == 0 {
		t.Fatal("no hidden tracked path")
	}
	checkout := CheckoutKey{RepositoryID: "project", CheckoutPath: root.checkout}
	var paths []Scoped[string]
	for _, path := range hidden {
		paths = append(paths, scoped(checkout, path))
	}
	remedy := SnapshotRefusedHiddenTrackedEdits(paths).Error()
	for _, wanted := range []string{" update-index --no-skip-worktree -- ", " update-index --no-assume-unchanged -- ", " then `git -C "} {
		if !strings.Contains(remedy, wanted) {
			t.Fatalf("%q lacks %q", remedy, wanted)
		}
	}
	if strings.Contains(remedy, "--no-skip-worktree --no-assume-unchanged") {
		t.Fatal(remedy)
	}
}

func TestExternalWorktreesGroupUnlockedAndCallOutLocked(t *testing.T) {
	t.Parallel()
	var trees []Scoped[UnrepresentedWorktree]
	for i := range 4 {
		trees = append(trees, scoped(CheckoutKey{}, UnrepresentedWorktree{
			Locked:        i == 3,
			CanMoveInside: true,
			GitDir:        "/clone/.git",
			Path:          fmt.Sprintf("/outside/%d", i),
		}))
	}
	remedy := SnapshotRefusedUnrepresentedGitState{Directories: nil, Worktrees: trees}.Error()
	for _, wanted := range []string{
		"3 unrepresented worktrees",
		"locked unrepresented worktree /outside/3",
		"git -C '/clone' worktree unlock '/outside/3'",
		"git -C '/clone' worktree remove --force <path>",
	} {
		if !strings.Contains(remedy, wanted) {
			t.Fatalf("%q lacks %q", remedy, wanted)
		}
	}
	if strings.Contains(remedy, "--work-tree") {
		t.Fatal(remedy)
	}
	var q remedyQuoter
	if got := q.worktreeGitInvocation("/bare.git"); got != "git --git-dir '/bare.git'" {
		t.Fatal(got)
	}
}

func TestSafeSuspendRemediationPreservesSparseAndMissingPaths(t *testing.T) {
	t.Parallel()
	for _, sparse := range []bool{true, false} {
		repo := newSnapRepo(t)
		snapMustDo(os.WriteFile(filepath.Join(repo.checkout, "present"), []byte("content"), 0o644))
		snapGit(repo.checkout, "add", "present")
		snapGit(repo.checkout, "commit", "-m", "present")
		snapGit(repo.checkout, "config", "core.sparseCheckout", strconv.FormatBool(sparse))
		snapGit(repo.checkout, "update-index", "--skip-worktree", "--", "file", "present")
		snapMustDo(os.Remove(filepath.Join(repo.checkout, "file")))
		input := snapMust(ManagedCloneSnapshotInput("project", repo.checkout, nil, "", nil))
		fixed := snapMust(ResolveSafeSuspendBlockers(fileGit{}, []RepositoryInput{input}))
		want := 1
		if sparse {
			want = 0
		}
		if len(fixed.ClearedHiddenPaths) != want {
			t.Fatalf("sparse %v: %+v", sparse, fixed)
		}
		flags := snapGit(repo.checkout, "ls-files", "-v")
		if !strings.Contains(flags, "S file") || (!sparse && !strings.Contains(flags, "H present")) {
			t.Fatal(flags)
		}
		if status := snapGit(repo.checkout, "status", "--porcelain"); status != "" {
			t.Fatal(status)
		}
	}
}

func TestSafeSuspendRemediationSkipsWorktreesWhenManagedDestinationEscapes(t *testing.T) {
	t.Parallel()
	for _, symlinkDotMj := range []bool{false, true} {
		repo := newSnapRepo(t)
		// Git reports canonical worktree paths, including macOS /private/var.
		fixtureRoot := snapMust(core.EvalSymlinks(repo.temp))
		outside := filepath.Join(fixtureRoot, "outside-target")
		snapMustDo(os.Mkdir(outside, 0o777))
		external := filepath.Join(fixtureRoot, "external/lane")
		snapMustDo(os.MkdirAll(filepath.Dir(external), 0o777))
		snapGit(repo.checkout, "worktree", "add", "--detach", external, "HEAD")
		if symlinkDotMj {
			snapMustDo(core.InstallDirectoryLink(outside, filepath.Join(repo.checkout, ".mj")))
		} else {
			snapMustDo(os.Mkdir(filepath.Join(repo.checkout, ".mj"), 0o777))
			snapMustDo(core.InstallDirectoryLink(outside, filepath.Join(repo.checkout, ".mj/worktrees")))
		}

		input := snapMust(ManagedCloneSnapshotInput("project", repo.checkout, nil, "", nil))
		if _, err := ResolveSafeSuspendBlockers(fileGit{}, []RepositoryInput{input}); err == nil {
			t.Fatal("a managed destination that escapes the clone was accepted")
		}
		if info, err := os.Stat(external); err != nil || !info.IsDir() {
			t.Fatal("external worktree must stay in place")
		}
		if entries := snapMust(os.ReadDir(outside)); len(entries) != 0 {
			t.Fatal("symlink target must remain empty")
		}
	}
}

// nonUTF8Index answers `git ls-files -v -z` with one hidden entry whose
// name is not UTF-8.
type nonUTF8Index struct{ t *testing.T }

func (r nonUTF8Index) Run(_ string, command *GitCommand) (GitOutput, error) {
	if !slices.Equal(command.Arguments, []string{"ls-files", "-v", "-z"}) {
		r.t.Errorf("unexpected git %q", command.Arguments)
	}
	return GitOutput{Status: 0, Stdout: []byte("S non-utf8-\xff\x00"), Stderr: []byte{}}, nil
}

func TestSafeSuspendRemediationPreservesNonUTF8PathBytes(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("raw path bytes are a Unix property")
	}
	listed := snapMust(HiddenTrackedPaths(nonUTF8Index{t}, "/"))
	if len(listed) != 1 || listed[0] != "non-utf8-\xff" {
		t.Fatalf("%q", listed)
	}

	repo := newSnapRepo(t)
	name := "non-utf8-\xff"
	if err := os.WriteFile(filepath.Join(repo.checkout, name), []byte("content"), 0o644); errors.Is(err, syscall.EILSEQ) {
		// Some filesystems require valid UTF-8 names. Still exercise
		// remediation with a real Unicode path after checking raw Git bytes.
		name = "unicode-資料"
		snapMustDo(os.WriteFile(filepath.Join(repo.checkout, name), []byte("content"), 0o644))
	} else if err != nil {
		t.Fatalf("create non-UTF-8 fixture: %v", err)
	}
	snapGit(repo.checkout, "add", name)
	snapGit(repo.checkout, "commit", "-m", "non utf8")
	snapGit(repo.checkout, "update-index", "--skip-worktree", "--", name)
	snapGit(repo.checkout, "update-index", "--assume-unchanged", "--", name)
	input := snapMust(ManagedCloneSnapshotInput("project", repo.checkout, nil, "", nil))
	fixed := snapMust(ResolveSafeSuspendBlockers(fileGit{}, []RepositoryInput{input}))
	if len(fixed.ClearedHiddenPaths) != 1 {
		t.Fatalf("%+v", fixed)
	}
	if hidden := snapMust(HiddenTrackedPaths(fileGit{}, repo.checkout)); len(hidden) != 0 {
		t.Fatalf("%q", hidden)
	}
	if status := snapGit(repo.checkout, "status", "--porcelain"); status != "" {
		t.Fatal(status)
	}
}

func TestSafeSuspendRemediationClearsEachIndexAndMovesCollidingWorktrees(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	fixtureRoot := snapMust(core.EvalSymlinks(root.temp))
	module := newSnapRepo(t)
	sub := addSubmodule(root, module)
	inside := filepath.Join(root.checkout, ".mj/worktrees/inside")
	snapMustDo(os.MkdirAll(filepath.Dir(inside), 0o777))
	snapGit(root.checkout, "worktree", "add", "--detach", inside, "HEAD")
	// Each index owns two flagged entries; both flags on one entry also
	// survive detection.
	for _, checkout := range []string{root.checkout, inside, sub} {
		snapMustDo(os.WriteFile(filepath.Join(checkout, "another"), []byte("content"), 0o644))
		snapGit(checkout, "add", "another")
		snapGit(checkout, "update-index", "--skip-worktree", "--", "file")
		snapGit(checkout, "update-index", "--assume-unchanged", "--", "another")
	}
	external := []string{
		filepath.Join(fixtureRoot, "a/lane"),
		filepath.Join(fixtureRoot, "b/lane"),
		filepath.Join(fixtureRoot, "locked"),
	}
	for _, path := range external {
		snapMustDo(os.MkdirAll(filepath.Dir(path), 0o777))
		snapGit(root.checkout, "worktree", "add", "--detach", path, "HEAD^")
	}
	snapGit(root.checkout, "worktree", "lock", external[2])
	input := snapMust(ManagedCloneSnapshotInput("project", root.checkout, nil, "", nil))
	fixed := snapMust(ResolveSafeSuspendBlockers(fileGit{}, []RepositoryInput{input}))
	if len(fixed.ClearedHiddenPaths) != 6 || len(fixed.MovedWorktrees) != 0 || len(fixed.SkippedWorktrees) != 1 {
		t.Fatalf("%+v", fixed)
	}
	for _, path := range external {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	if _, err := os.Stat(external[2]); err != nil {
		t.Fatal("the locked worktree moved")
	}
	for _, checkout := range []string{root.checkout, inside, sub} {
		flags := snapGit(checkout, "ls-files", "-v")
		for _, line := range strings.Split(flags, "\n") {
			if strings.HasPrefix(line, "S") || strings.HasPrefix(line, "s") || strings.HasPrefix(line, "h") {
				t.Fatalf("%s: %s", checkout, flags)
			}
		}
	}
	inventory := snapMust(SessionInventory(fileGit{}, []RepositoryInput{input}))
	if len(inventory["project"].HiddenTrackedEdits) != 0 || len(inventory["project"].UnrepresentedWorktrees) != 1 || len(inventory["project"].Worktrees) != 3 {
		t.Fatalf("%+v", inventory["project"])
	}
	again := snapMust(ResolveSafeSuspendBlockers(fileGit{}, []RepositoryInput{input}))
	if len(again.ClearedHiddenPaths) != 0 || len(again.MovedWorktrees) != 0 {
		t.Fatalf("%+v", again)
	}
}

// The retained preview lists repositories that replace tracked files even
// when Git skips those files. Checked-out submodules stay out of the list.
func TestRetainedPreviewListsRepositoriesReplacingHiddenFiles(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	var want []string
	for _, flag := range []string{"visible", "skip-worktree", "assume-unchanged"} {
		dir, separate := flag+"-directory", flag+"-separate"
		for _, name := range []string{dir, separate} {
			snapMustDo(os.WriteFile(filepath.Join(r.checkout, name), nil, 0o644))
			want = append(want, name+"/")
		}
		snapGit(r.checkout, "add", dir, separate)
		if flag != "visible" {
			sub := flag + "-sub"
			snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, sub)
			snapGit(r.checkout, "update-index", "--"+flag, dir, separate, sub)
		}
	}
	snapGit(r.checkout, "commit", "-m", "tracked files and submodules")
	for _, dir := range want {
		path := filepath.Join(r.checkout, strings.TrimSuffix(dir, "/"))
		snapMustDo(os.Remove(path))
		if strings.HasSuffix(path, "-separate") {
			snapGit(r.checkout, "init", "-q", "--separate-git-dir", t.TempDir(), path)
		} else {
			snapGit(r.checkout, "init", "-q", path)
		}
	}
	snapGit(r.checkout, "remote", "rename", "origin", "kept")
	inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: CheckoutOwnershipRaw(nil)}}
	kept := snapMust(SessionInventory(fileGit{}, inputs))["root"]
	var got []string
	for _, path := range kept.Untracked {
		got = append(got, path.Path)
	}
	slices.Sort(want)
	if !kept.InPlaceOnly || !slices.Equal(got, want) {
		t.Fatalf("in place %t, untracked %q, want in place with %q", kept.InPlaceOnly, got, want)
	}
}

// Hard-won: #1762: external linked worktrees could not move across filesystems.
func TestExternalWorktreesCaptureInPlaceAndRestoreUnderStableNames(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	paths := []string{
		filepath.Join(root.temp, "a/lane"),
		filepath.Join(root.temp, "b/lane"),
	}
	for _, path := range paths {
		snapMustDo(os.MkdirAll(filepath.Dir(path), 0o777))
		snapGit(root.checkout, "worktree", "add", "--detach", path, "HEAD")
	}
	snapMustDo(os.WriteFile(filepath.Join(paths[0], "unique"), []byte("commit\n"), 0o644))
	snapGit(paths[0], "add", "unique")
	snapGit(paths[0], "commit", "-m", "detached")
	head := snapGit(paths[0], "rev-parse", "HEAD")
	snapMustDo(os.WriteFile(filepath.Join(paths[0], "file"), []byte("staged\n"), 0o644))
	snapGit(paths[0], "add", "file")
	snapMustDo(os.WriteFile(filepath.Join(paths[0], "file"), []byte("unstaged\n"), 0o644))
	snapMustDo(os.WriteFile(filepath.Join(paths[0], "untracked"), []byte("secret"), 0o644))
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
	if len(inventory.Worktrees) != 2 {
		t.Fatalf("worktrees %d", len(inventory.Worktrees))
	}
	if len(inventory.UnrepresentedWorktrees) != 0 {
		t.Fatalf("unrepresented worktrees %v", inventory.UnrepresentedWorktrees)
	}
	if len(inventory.Notices) != 2 {
		t.Fatalf("notices %q", inventory.Notices)
	}
	findTree := func(directory string) NestedInventory {
		index := slices.IndexFunc(inventory.Worktrees, func(nested NestedInventory) bool {
			return samePath(nested.Inventory.sourceDirectory, directory)
		})
		if index < 0 {
			t.Fatalf("no inventory for %s", directory)
		}
		return inventory.Worktrees[index]
	}
	first := findTree(paths[0])
	relative := first.Path
	other := findTree(paths[1]).Path
	if inventory.Worktrees[0].Path == inventory.Worktrees[1].Path {
		t.Fatal("two external worktrees share a destination")
	}
	if len(first.Inventory.Untracked) != 1 {
		t.Fatalf("untracked %v", first.Inventory.Untracked)
	}
	consent := CaptureConsent{
		Untracked:  false,
		Operations: false,
	}
	if _, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
		filepath.Join(root.temp, "refused"), consent, nil); err == nil {
		t.Fatal("capture without consent succeeded")
	}
	snapMustDo(os.WriteFile(filepath.Join(paths[0], "untracked"), []byte("changed secret and size"), 0o644))
	discard := CaptureConsent{
		Untracked:  true,
		Operations: false,
	}
	if _, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
		filepath.Join(root.temp, "changed"), discard, nil); err != nil {
		t.Fatal(err)
	}
	staged := snapGit(paths[0], "diff", "--cached")
	unstaged := snapGit(paths[0], "diff")
	snapshot := root.capture(CheckoutOwnershipManaged())
	for _, path := range paths {
		if !checkpointExists(path) {
			t.Fatalf("%s was removed", path)
		}
	}
	if !checkpointExists(filepath.Join(paths[0], "untracked")) {
		t.Fatal("capture removed the untracked file")
	}
	restoredRoot := root.restore(snapshot)
	if !checkpointExists(filepath.Join(restoredRoot, other, "file")) {
		t.Fatal("the second worktree was not restored")
	}
	restored := filepath.Join(restoredRoot, relative)
	if got := snapGit(restored, "rev-parse", "HEAD"); got != head {
		t.Fatalf("restored HEAD %s, want %s", got, head)
	}
	if got := snapGit(restored, "diff", "--cached"); got != staged {
		t.Fatalf("restored staged diff %q, want %q", got, staged)
	}
	if got := snapGit(restored, "diff"); got != unstaged {
		t.Fatalf("restored diff %q, want %q", got, unstaged)
	}
	if checkpointExists(filepath.Join(restored, "untracked")) {
		t.Fatal("the untracked file was restored")
	}
}

// Hard-won: #1762: a legacy linked session must not capture or abort sibling worktrees.
func TestLegacyLinkedCheckoutExcludesSiblingWorktree(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	session := filepath.Join(root.temp, "session-wt")
	sibling := filepath.Join(root.temp, "sibling-wt")
	for _, path := range []string{session, sibling} {
		snapGit(root.checkout, "worktree", "add", "--detach", path, "HEAD")
	}
	snapMustDo(os.WriteFile(filepath.Join(sibling, "file"), []byte("sibling secret\n"), 0o644))
	admin := strings.TrimSpace(snapGit(sibling, "rev-parse", "--absolute-git-dir"))
	head := snapGit(sibling, "rev-parse", "HEAD")
	snapMustDo(os.WriteFile(filepath.Join(admin, "MERGE_HEAD"), []byte(head), 0o644))
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, session, CheckoutOwnershipManaged()))
	if len(inventory.Worktrees) != 0 {
		t.Fatalf("worktrees %v", inventory.Worktrees)
	}
	snapshot := snapMust(CaptureWorkspaceSnapshot(fileGit{}, session, CheckoutOwnershipManaged(),
		filepath.Join(root.temp, "session-pack"), anyConsent(), nil))
	if len(snapshot.Metadata.Worktrees) != 0 {
		t.Fatalf("worktrees %v", snapshot.Metadata.Worktrees)
	}
	if got := checkpointReadFile(t, filepath.Join(sibling, "file")); string(got) != "sibling secret\n" {
		t.Fatalf("sibling file %q", got)
	}
	if !checkpointExists(filepath.Join(admin, "MERGE_HEAD")) {
		t.Fatal("the sibling's operation was aborted")
	}
	restored := root.restore(snapshot)
	if got := checkpointReadFile(t, filepath.Join(restored, "file")); string(got) == "sibling secret\n" {
		t.Fatal("the sibling's file was captured")
	}

	// A legacy session can also link directly to a bare source. Git
	// advertises its own branch even when the source omits the .git suffix.
	linked := filepath.Join(root.temp, "bare-linked")
	snapGit(root.origin, "worktree", "add", "-b", "session", linked, "HEAD")
	snapGit(linked, "commit", "--allow-empty", "-m", "session work")
	tip := snapGit(linked, "rev-parse", "HEAD")
	selected := map[string]string{"refs/heads/session": tip}
	exclusions := snapMust(snapshotExclusions(fileGit{}, linked, exclusionRemote{url: strings.TrimSuffix(root.origin, ".git")},
		nil, selected, ExclusionSource{Kind: ExclusionSourceRemote}))
	if slices.Contains(exclusions.objects, tip) || !slices.Contains(exclusions.objects, head) {
		t.Fatalf("excluded %v, want base %s but not session %s", exclusions.objects, head, tip)
	}
}

// Hard-won: #1762: linked checkout remediation must target the external index.
func TestExternalWorktreeCollisionLiveAndHiddenIndex(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	outside := filepath.Join(root.temp, "outside")
	snapGit(root.checkout, "worktree", "add", "--detach", outside, "HEAD")
	first := snapMust(discoverLinkedWorktreesScoped(fileGit{}, root.checkout, worktreeScopeIncludeExternalRoot))
	occupied := filepath.Join(root.checkout, first[0].relative)
	snapMustDo(os.MkdirAll(occupied, 0o777))
	second := snapMust(discoverLinkedWorktreesScoped(fileGit{}, root.checkout, worktreeScopeIncludeExternalRoot))
	if first[0].relative == second[0].relative {
		t.Fatal("an occupied destination was reused")
	}
	if !strings.HasSuffix(second[0].relative, "-2") {
		t.Fatalf("relative %q", second[0].relative)
	}
	live := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, root.checkout, filepath.Join(root.temp, "live"),
		nil, nil, nil, false, true))
	if live.Metadata.Worktrees[0].RelativePath != second[0].relative {
		t.Fatalf("relative path %q, want %q", live.Metadata.Worktrees[0].RelativePath, second[0].relative)
	}
	snapGit(outside, "update-index", "--skip-worktree", "--", "file")
	input := snapMust(ManagedCloneSnapshotInput("project", root.checkout, nil, "", nil))
	fixed := snapMust(ResolveSafeSuspendBlockers(fileGit{}, []RepositoryInput{input}))
	if len(fixed.ClearedHiddenPaths) != 1 {
		t.Fatalf("cleared %v", fixed.ClearedHiddenPaths)
	}
	hidden := snapMust(HiddenTrackedPaths(fileGit{}, outside))
	if len(hidden) != 0 {
		t.Fatalf("hidden %v", hidden)
	}
	if !checkpointExists(outside) {
		t.Fatal("the external worktree was removed")
	}
}

// Hard-won: #1762: operation consent must name the physical checkout.
func TestExternalOperationRequiresConsent(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"merge", "squash autostash"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			squash := name == "squash autostash"
			root := newSnapRepo(t)
			if squash {
				snapMustDo(os.WriteFile(filepath.Join(root.checkout, "other"), []byte("base\n"), 0o644))
				snapGit(root.checkout, "add", "other")
				snapGit(root.checkout, "commit", "-m", "other")
			}
			root.conflict()
			outside := filepath.Join(root.temp, "operation")
			snapGit(root.checkout, "worktree", "add", "--detach", outside, "HEAD")
			args := []string{"merge", "side"}
			if squash {
				snapMustDo(os.WriteFile(filepath.Join(outside, "other"), []byte("set aside\n"), 0o644))
				args = []string{"merge", "--squash", "--autostash", "side"}
			}
			if snapMust(runGit(fileGit{}, outside, args, nil)).Status == 0 {
				t.Fatal("the merge succeeded")
			}
			before := rawState(outside, []string{""})
			preview := snapMust(SuspendPreflight(&core.WorkerSuspendPreflightSpec{
				SessionID: "s", DryRun: true, Repositories: []core.WorkerPreflightRepo{{ID: "workspace", Path: root.checkout}},
			}, fileGit{}))
			if len(preview.Operations) != 1 || preview.Operations[0].Kind != core.GitOperationKindMerge || preview.DryRun.GitDeltaBytes != nil || preview.DryRun.GitDeltaUnavailableReason == nil {
				t.Fatalf("operations %+v, dry run %+v", preview.Operations, preview.DryRun)
			}
			if _, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
				filepath.Join(root.temp, "no-operation"), CaptureConsent{}, nil); err == nil {
				t.Fatal("capture without operation consent succeeded")
			}
			if record, err := operation(fileGit{}, outside, CheckoutKey{}); err != nil || record == nil {
				t.Fatal("the operation was aborted without consent")
			}
			yes := CaptureConsent{
				Untracked:  false,
				Operations: true,
			}
			snapshot := snapMust(CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
				filepath.Join(root.temp, "operation-pack"), yes, nil))
			if squash {
				if !reflect.DeepEqual(rawState(outside, []string{""}), before) || snapGit(outside, "show", "MERGE_AUTOSTASH:other") != "set aside" {
					t.Fatal("capture changed the squash checkout")
				}
				if got := snapGit(root.restore(snapshot), "show", "stash@{0}:other"); got != "set aside" {
					t.Fatalf("restored stash %q", got)
				}
			} else if record, err := operation(fileGit{}, outside, CheckoutKey{}); err != nil || record == nil {
				t.Fatalf("capture ended the operation: %+v", record)
			}
			if len(snapshot.Metadata.Worktrees) != 1 {
				t.Fatalf("worktrees %d", len(snapshot.Metadata.Worktrees))
			}
			if !checkpointExists(outside) {
				t.Fatal("the external worktree was removed")
			}
		})
	}
}

// Hard-won: #1762: external worktrees nested physically were inventoried twice.
func TestExternalNestedWorktreesInventoryPhysicalChildrenAndRestore(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	parent := filepath.Join(root.temp, "parent")
	child := filepath.Join(parent, "child")
	for _, path := range []string{parent, child} {
		snapGit(root.checkout, "worktree", "add", "--detach", path, "HEAD")
	}
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
	if len(inventory.Worktrees) != 2 {
		t.Fatalf("worktrees %d", len(inventory.Worktrees))
	}
	index := slices.IndexFunc(inventory.Worktrees, func(nested NestedInventory) bool {
		return samePath(nested.Inventory.sourceDirectory, parent)
	})
	if index < 0 {
		t.Fatal("no inventory for the parent worktree")
	}
	parentTree := inventory.Worktrees[index]
	for _, entry := range parentTree.Inventory.Untracked {
		if checkpointPathStartsWith(entry.Path, "child") {
			t.Fatalf("the parent inventoried %s", entry.Path)
		}
	}
	for _, entry := range parentTree.Inventory.NestedRepositories {
		if checkpointPathStartsWith(entry.Path, "child") {
			t.Fatalf("the parent inventoried the nested repository %s", entry.Path)
		}
	}
	var relatives []string
	for _, nested := range inventory.Worktrees {
		relatives = append(relatives, nested.Path)
	}
	snapshot := root.capture(CheckoutOwnershipManaged())
	restored := root.restore(snapshot)
	for _, path := range relatives {
		if !checkpointExists(filepath.Join(restored, path, "file")) {
			t.Fatalf("%s was not restored", path)
		}
	}
	if !checkpointExists(parent) || !checkpointExists(child) {
		t.Fatal("capture removed an external worktree")
	}
}

func TestExternalNamedBranchTrackingIsCapturedFromPhysicalCheckout(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	path := filepath.Join(root.temp, "outside-branch")
	snapGit(root.checkout, "worktree", "add", "-b", "topic", path, "HEAD")
	snapGit(root.checkout, "config", "branch.topic.remote", "origin")
	snapGit(root.checkout, "config", "branch.topic.merge", "refs/heads/topic")
	snapshot := root.capture(CheckoutOwnershipManaged())
	tracking := snapshot.Metadata.BranchTracking["topic"]
	if tracking.Remote == nil || *tracking.Remote != "origin" {
		t.Fatalf("tracking remote %v", tracking.Remote)
	}
	if !slices.Equal(tracking.Merge, []string{"refs/heads/topic"}) {
		t.Fatalf("tracking merge %q", tracking.Merge)
	}
	relative := snapshot.Metadata.Worktrees[0].RelativePath
	restored := root.restore(snapshot)
	if got := snapGit(filepath.Join(restored, relative), "branch", "--show-current"); got != "topic" {
		t.Fatalf("restored branch %q", got)
	}
	if got := snapGit(restored, "config", "branch.topic.merge"); got != "refs/heads/topic" {
		t.Fatalf("restored merge %q", got)
	}
}

func TestLiveCaptureRawWithoutLaunchExcludesExternalWorktree(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	outside := filepath.Join(root.temp, "outside-raw")
	snapGit(root.checkout, "worktree", "add", "--detach", outside, "HEAD")
	snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, root.checkout, filepath.Join(root.temp, "raw-live"),
		nil, nil, nil, false, false))
	if len(snapshot.Metadata.Worktrees) != 0 {
		t.Fatalf("worktrees %v", snapshot.Metadata.Worktrees)
	}
	if !slices.ContainsFunc(snapshot.Metadata.Notices, func(notice string) bool { return strings.Contains(notice, "were omitted") }) {
		t.Fatalf("notices %q", snapshot.Metadata.Notices)
	}
}

func TestLiveCaptureManagedSubmodulesRestoreInExternalWorktree(t *testing.T) {
	t.Parallel()
	// A short directory: the restore adds the external worktree as
	// .mj/worktrees/external-<64 hex digits>, so its Git directory under a
	// directory named after the test is about 229 characters on a Windows
	// runner, and Git refuses a $GIT_DIR longer than PATH_MAX - 40 (setup.c,
	// setup_explicit_git_dir), 220 on Windows whatever core.longpaths says.
	root := newSnapRepoIn(core.ShortTempDir(t), "sha1")
	module := newSnapRepo(t)
	addSubmodule(root, module)
	commit := snapGit(filepath.Join(root.checkout, "sub"), "rev-parse", "HEAD")
	outside := filepath.Join(root.temp, "outside-submodule")
	snapGit(root.checkout, "worktree", "add", "--detach", outside, "HEAD")
	snapGit(outside, "submodule", "update", "--init")
	snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, root.checkout, filepath.Join(root.temp, "managed-live"),
		nil, nil, nil, false, true))
	if len(snapshot.Metadata.InitializedSubmodules) == 0 || len(snapshot.Metadata.IndexGitlinks) == 0 {
		t.Fatalf("primary submodules %+v", snapshot.Metadata)
	}
	if len(snapshot.Metadata.Worktrees[0].InitializedSubmodules) == 0 || len(snapshot.Metadata.Worktrees[0].IndexGitlinks) == 0 {
		t.Fatalf("worktree submodules %+v", snapshot.Metadata.Worktrees[0])
	}
	restored := root.provision("managed-live-restored")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))
	if got := snapGit(filepath.Join(restored, "sub"), "rev-parse", "HEAD"); got != commit {
		t.Fatalf("restored submodule %s, want %s", got, commit)
	}
	if got := snapGit(filepath.Join(restored, snapshot.Metadata.Worktrees[0].RelativePath, "sub"), "rev-parse", "HEAD"); got != commit {
		t.Fatalf("restored worktree submodule %s, want %s", got, commit)
	}
	cutoff := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, root.checkout, filepath.Join(root.temp, "managed-cutoff"),
		nil, nil, &[]string{}, false, true))
	if len(cutoff.Metadata.InitializedSubmodules) != 0 {
		t.Fatalf("cutoff submodules %v", cutoff.Metadata.InitializedSubmodules)
	}
	for _, tree := range cutoff.Metadata.Worktrees {
		if len(tree.InitializedSubmodules) != 0 {
			t.Fatalf("cutoff worktree submodules %v", tree.InitializedSubmodules)
		}
	}
}

func TestLiveCaptureUsesAcceptedOriginAfterRemoteIsRemoved(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	r.commit("upstream")
	snapGit(r.checkout, "push", "origin", "main")
	r.commit("local work")
	head := snapGit(r.checkout, "rev-parse", "HEAD")
	fallback := "/fallback-origin"
	input := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", &fallback))
	inventory := snapMust(SessionInventory(fileGit{}, []RepositoryInput{input}))
	observed := inventory["project"].ObservedOrigin
	if observed == nil {
		t.Fatal("no observed origin")
	}
	accepted := *observed
	if accepted != r.origin {
		t.Fatalf("accepted origin %q, want %q", accepted, r.origin)
	}
	snapGit(r.checkout, "remote", "remove", "origin")
	snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "accepted-origin.pack"),
		&accepted, nil, nil, true, false))
	restored := r.provision("accepted-origin-restored")
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))
	if got := snapGit(restored, "rev-parse", "HEAD"); got != head {
		t.Fatalf("restored HEAD %s, want %s", got, head)
	}
	snapGit(r.checkout, "remote", "add", "origin", "/incorrect-origin")
	pinnedInput := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", &accepted))
	pinned := snapMust(SessionInventoryWithAcceptedOrigin(fileGit{}, []RepositoryInput{pinnedInput}, true))
	if got := pinned["project"].ObservedOrigin; got == nil || *got != accepted {
		t.Fatalf("pinned origin %v, want %q", got, accepted)
	}
	changedOrigin := r.origin
	changed := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "changed-origin.pack"),
		&changedOrigin, nil, nil, true, false))
	if changed.Metadata.OriginURL == nil || *changed.Metadata.OriginURL != r.origin {
		t.Fatalf("changed origin %v, want %q", changed.Metadata.OriginURL, r.origin)
	}
}

func TestAcceptedOriginInventoryPreservesConfiguredTransport(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	accepted := "https://accepted.example/repo.git"
	configured := "https://user:remote-secret@accepted.example/repo.git"
	proxy := "https://proxy-user:proxy-secret@proxy.example"
	config := filepath.Join(r.temp, "private.config")
	snapGit(r.checkout, "config", "--unset-all", "remote.origin.url")
	snapMustDo(os.WriteFile(config, []byte("[remote \"origin\"]\nurl = "+configured+"\nproxy = "+proxy+"\n"), 0o600))
	snapGit(r.checkout, "config", "include.path", config)
	input := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", &accepted))
	inventory := snapMust(SessionInventoryWithAcceptedOrigin(fileGit{}, []RepositoryInput{input}, true))["project"]
	if got := inventory.ObservedOrigin; got == nil || *got != accepted {
		t.Fatal("accepted origin was not stored redacted")
	}
	if inventory.originRemote.url != configured || !slices.Contains(inventory.originRemote.transportConfig, remoteConfigEntry{key: "proxy", value: proxy, hasValue: true}) {
		t.Fatal("configured origin transport was not retained")
	}
	snapMustDo(os.WriteFile(config, []byte("[remote \"origin\"]\nurl = https://repointed.example/other.git\nproxy = https://different-proxy.example\n"), 0o600))
	repointed := snapMust(SessionInventoryWithAcceptedOrigin(fileGit{}, []RepositoryInput{input}, true))["project"]
	if got := repointed.ObservedOrigin; got == nil || *got != accepted {
		t.Fatal("repointed configured origin replaced the accepted origin")
	}
	if repointed.originRemote.url != accepted || len(repointed.originRemote.transportConfig) != 0 {
		t.Fatal("repointed origin retained discarded configuration")
	}
}

func TestLiveCaptureUsesAcceptedOriginDespiteRelativeRewrite(t *testing.T) {
	r := newSnapRepo(t)
	accepted := r.origin
	configureCollidingRelativeOrigin(t, r)
	t.Run("inventory", func(t *testing.T) {
		input := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", &accepted))
		inventory, err := SessionInventoryWithAcceptedOrigin(fileGit{}, []RepositoryInput{input}, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := inventory["project"].ObservedOrigin; got == nil || *got != accepted {
			t.Fatalf("inventory origin %v, want %q", got, accepted)
		}
	})
	t.Run("capture", func(t *testing.T) {
		snapshot, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "accepted.pack"),
			&accepted, nil, nil, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := snapshot.Metadata.OriginURL; got == nil || *got != accepted {
			t.Fatalf("capture origin %v, want %q", got, accepted)
		}
	})
}

func TestExplicitRemoteExclusionInventoryOverridesCollidingOrigin(t *testing.T) {
	r := newSnapRepo(t)
	configureCollidingRelativeOrigin(t, r)

	t.Run("explicit remote", func(t *testing.T) {
		input := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", nil))
		input.Exclusions = ExclusionSource{Kind: ExclusionSourceRemote, Remote: r.origin}
		inventory, err := SessionInventory(fileGit{}, []RepositoryInput{input})
		if err != nil {
			t.Fatalf("inventory with explicit remote: %v", err)
		}
		if got := inventory["project"].ObservedOrigin; got == nil || *got != r.origin {
			t.Fatalf("inventory origin %v, want explicit remote %q", got, r.origin)
		}
	})
	t.Run("default origin control", func(t *testing.T) {
		input := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", nil))
		if _, err := SessionInventory(fileGit{}, []RepositoryInput{input}); err == nil || !strings.Contains(err.Error(), "Git rewrites the checkpoint origin after relocation") {
			t.Fatalf("origin inventory error %v, want relative rewrite refusal", err)
		}
	})
}

func TestExplicitRemoteExclusionDeltaOverridesCollidingOrigin(t *testing.T) {
	r := newSnapRepo(t)
	configureCollidingRelativeOrigin(t, r)

	t.Run("explicit remote", func(t *testing.T) {
		input := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", nil))
		input.Exclusions = ExclusionSource{Kind: ExclusionSourceRemote, Remote: r.origin}
		estimate, err := EstimateRepositoryDelta(fileGit{}, input)
		if err != nil {
			t.Fatalf("delta estimate with explicit remote: %v", err)
		}
		if estimate.CommittedBytes != 0 {
			t.Fatalf("committed bytes %d, want zero with selected remote %q", estimate.CommittedBytes, r.origin)
		}
	})
	t.Run("default origin control", func(t *testing.T) {
		input := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", nil))
		if _, err := EstimateRepositoryDelta(fileGit{}, input); err == nil || !strings.Contains(err.Error(), "Git rewrites the checkpoint origin after relocation") {
			t.Fatalf("origin delta estimate error %v, want relative rewrite refusal", err)
		}
	})
}

func TestMalformedExclusionRemoteDoesNotBlameTheCheckoutOrigin(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	for _, ownership := range []CheckoutOwnership{CheckoutOwnershipRaw(nil), CheckoutOwnershipManaged()} {
		input := RepositoryInput{
			ID:         "project",
			Checkout:   r.checkout,
			Ownership:  ownership,
			Exclusions: ExclusionSource{Kind: ExclusionSourceRemote, Remote: "file://missing-path"},
		}
		_, err := EstimateRepositoryDelta(fileGit{}, input)
		if _, refused := core.RefusalOf(err); refused || err == nil || err.Error() != "local file origin has no path" {
			t.Errorf("raw=%t: want the file URL parse error, got %v", ownership.Raw, err)
		}
	}
}

func TestExplicitRemoteRawCaptureWithoutConfiguredOrigin(t *testing.T) {
	r := newSnapRepo(t)
	snapGit(r.checkout, "remote", "remove", "origin")

	input := RepositoryInput{
		ID:         "raw",
		Checkout:   r.checkout,
		Ownership:  CheckoutOwnershipRaw(nil),
		PackPath:   filepath.Join(r.temp, "raw-explicit-remote.pack"),
		Exclusions: ExclusionSource{Kind: ExclusionSourceRemote, Remote: r.origin},
	}
	session, err := CaptureSessionSnapshot(fileGit{}, []RepositoryInput{input}, SessionCaptureConsent{
		Repositories: map[string]CaptureConsent{"raw": anyConsent()},
	})
	if err != nil {
		t.Fatalf("raw capture with explicit remote and no configured origin: %v", err)
	}
	if got := session.Repositories["raw"].Metadata.OriginURL; got == nil || *got != r.origin {
		t.Fatalf("captured origin %v, want explicit remote %q", got, r.origin)
	}
}

func configureCollidingRelativeOrigin(t *testing.T, r *snapRepo) {
	t.Helper()
	other := filepath.Join(snapMust(core.Canonicalize(r.temp)), "other.git")
	snapGit(r.checkout, "remote", "set-url", "origin", "mirror:other.git")
	snapGit(r.checkout, "config", "url.../.insteadOf", "mirror:")
	snapGit(r.checkout, "config", "url."+other+".redirect.insteadOf", other)
	if got := snapGit(r.checkout, "remote", "get-url", "origin"); got != "../other.git" {
		t.Fatalf("Git resolved origin to %q, want colliding relative path", got)
	}
}

func TestLiveCaptureAcceptedOriginHandlesOfflineRepointAndUnfetchedTips(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	r.commit("published work")
	snapGit(r.checkout, "push", "origin", "main")
	accepted := r.origin
	upstream := filepath.Join(r.temp, "upstream")
	snapGit(r.temp, "clone", accepted, upstream)
	snapGit(upstream, "config", "user.name", "Test")
	snapGit(upstream, "config", "user.email", "test@example.invalid")
	snapMustDo(os.WriteFile(filepath.Join(upstream, "upstream-only"), []byte("new"), 0o644))
	snapGit(upstream, "add", "upstream-only")
	snapGit(upstream, "commit", "-m", "unfetched")
	snapGit(upstream, "push", "origin", "main")
	snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "unfetched.pack"),
		&accepted, nil, nil, true, false))

	head := snapGit(r.checkout, "rev-parse", "HEAD")
	snapGit(r.checkout, "remote", "set-url", "origin", "/unrelated-origin")
	snapMustDo(os.Rename(r.origin, filepath.Join(r.temp, "offline-origin")))
	snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "offline-accepted.pack"),
		&accepted, nil, nil, true, false))
	if len(snapshot.Metadata.Prerequisites) != 0 {
		t.Fatalf("prerequisites %q", snapshot.Metadata.Prerequisites)
	}
	restored := filepath.Join(r.temp, "offline-restored")
	snapGit(r.temp, "init", restored)
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))
	if got := snapGit(restored, "rev-parse", "HEAD"); got != head {
		t.Fatalf("restored HEAD %s, want %s", got, head)
	}
}

// Hard-won: #2478: preflight omitted untracked files in linked worktrees.
func TestSuspendPreflightLinkedWorktreeConsent(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	const linked = ".claude/worktrees/x"
	tree := filepath.Join(root.checkout, linked)
	snapGit(root.checkout, "worktree", "add", "--detach", tree)
	snapMustDo(os.WriteFile(filepath.Join(tree, "notes.txt"), []byte("scratch"), 0o600))
	spec := core.WorkerSuspendPreflightSpec{SessionID: "s", Repositories: []core.WorkerPreflightRepo{{ID: "workspace", Path: root.checkout}}}
	result := snapMust(SuspendPreflight(&spec, fileGit{}))
	if len(result.Untracked) != 1 || result.Untracked[0].Checkout.CheckoutPath != linked || result.Untracked[0].Path != "notes.txt" {
		t.Fatalf("linked inventory: %+v", result)
	}
	preflight := core.SuspendPreflight{Untracked: result.Untracked}
	capture := func(consent CaptureConsent) error {
		_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "snapshot"), consent, nil)
		return err
	}
	if items, ok := refusedAs[SnapshotRefusedUntracked](capture(CaptureConsent{})); !ok || len(items) != 1 || items[0].Checkout.DisplayPath(items[0].Path) != linked+"/notes.txt" {
		t.Fatalf("linked worktree refusal: %+v", items)
	}
	shown := preflight.ShownConsent()
	snapMustDo(capture(shown.CaptureConsent()))
}

func TestKeepDirScanDistinguishesFilesAndLinks(t *testing.T) {
	t.Parallel()
	checkout := core.DefaultCheckoutKey()
	base := t.TempDir()
	parent := filepath.Join(base, ".mj")
	root := filepath.Join(parent, "keep")
	check := func(want bool) {
		t.Helper()
		for _, dry := range []bool{false, true} {
			keep := NewKeepInventory(nil)
			keep.Scan(checkout, root, dry)
			if want && (len(keep.Dirs) != 1 || keep.Dirs[0].Path != root || keep.Dirs[0].SessionID != "") || !want && len(keep.Dirs) != 0 {
				t.Fatalf("dry=%v, want loose=%v, got %+v", dry, want, keep.Dirs)
			}
		}
	}
	snapMustDo(os.WriteFile(parent, []byte("file"), 0o600))
	check(false)
	snapMustDo(os.Remove(parent))
	snapMustDo(os.Mkdir(parent, 0o700))
	snapMustDo(os.WriteFile(root, []byte("loose"), 0o600))
	check(true)
	snapMustDo(os.Remove(root))
	outside := t.TempDir()
	snapMustDo(core.InstallDirectoryLink(outside, root))
	check(true)
	snapMustDo(os.Remove(root))
	snapMustDo(os.Remove(parent))
	// The link's target can be ignored scratch elsewhere in the clone.
	snapMustDo(core.InstallDirectoryLink(outside, parent))
	check(false)
	snapMustDo(os.WriteFile(filepath.Join(outside, "keep"), []byte("scratch"), 0o600))
	check(true)
}

func worktreeFiles(root string) map[string]string {
	result := map[string]string{}
	snapMustDo(filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		result[name] = string(raw)
		return err
	}))
	return result
}

func occupyRegistration(t *testing.T, repo, published, kind string) func() {
	temp := t.TempDir()
	other := filepath.Join(temp, "other")
	occupied := filepath.Join(temp, "occupied")
	snapGit(repo, "worktree", "add", "--detach", occupied)
	snapMustDo(os.Rename(occupied, filepath.Join(temp, "moved")))
	snapGit(temp, "clone", repo, other)
	if kind == "linked" {
		snapGit(other, "worktree", "add", "--detach", occupied)
	} else {
		snapGit(temp, "clone", other, occupied)
	}
	// Compare the whole registration and either the foreign .git file
	// or the regular clone's entire .git directory.
	dotGit := filepath.Join(occupied, ".git")
	const registration = ".git/worktrees/occupied"
	before, old := worktreeFiles(dotGit), worktreeFiles(filepath.Join(repo, registration))
	admin := snapGit(occupied, "rev-parse", "--absolute-git-dir")
	return func() {
		if got := snapGit(occupied, "rev-parse", "--absolute-git-dir"); got != admin || !reflect.DeepEqual(worktreeFiles(dotGit), before) {
			t.Error("recovery changed unrelated checkout")
		}
		if !reflect.DeepEqual(worktreeFiles(filepath.Join(published, registration)), old) {
			t.Error("recovery changed unrelated registration")
		}
	}
}

func checkPublishedNested(t *testing.T, root string, trees []core.SnapshotWorktree) {
	t.Helper()
	list := snapGit(root, "worktree", "list", "--porcelain")
	common := func(path string) string {
		return snapGit(path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	}
	want := common(root)
	paths := []string{root}
	for _, tree := range trees {
		paths = append(paths, filepath.Join(root, tree.RelativePath))
	}
	for _, path := range paths {
		snapGit(path, "status", "--porcelain")
		if !strings.Contains(list, "worktree "+filepath.ToSlash(snapMust(core.Canonicalize(path)))+"\n") {
			t.Fatalf("missing %s in %s", path, list)
		}
		if !core.HostPathEqual(common(path), want) {
			t.Fatalf("wrong common directory for %s", path)
		}
	}
}

func TestScopedWorktreePublication(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	for _, mode := range []string{"snapshot", "publication"} {
		for _, kind := range []string{"linked", "clone"} {
			t.Run(mode+"-"+kind, func(t *testing.T) {
				r := newSnapRepo(t)
				temp, repo := r.temp, r.checkout
				staged, dest := repo, filepath.Join(temp, "published")
				published := dest
				if mode == "publication" {
					staged = filepath.Join(temp, "staged")
					snapGit(repo, "worktree", "add", "--detach", staged)
					published = repo
				}
				var snapshot WorkspaceSnapshot
				for _, rel := range []string{"nested", "deeper/two"} {
					snapGit(staged, "worktree", "add", "--detach", rel)
					snapshot.Metadata.Worktrees = append(snapshot.Metadata.Worktrees, core.SnapshotWorktree{RelativePath: rel})
					// Shared modes that the rewritten links must keep.
					snapMustDo(os.Chmod(filepath.Join(staged, rel, ".git"), 0o640))
					snapMustDo(os.Chmod(filepath.Join(snapGit(filepath.Join(staged, rel), "rev-parse", "--absolute-git-dir"), "gitdir"), 0o664))
				}
				check := occupyRegistration(t, repo, published, kind)
				git := fileGit{}
				if mode == "publication" {
					snapMustDo(PrepareCheckoutPublication(git, temp, staged))
				}
				snapMustDo(os.Rename(staged, dest))
				for range 2 {
					if mode == "publication" {
						snapMustDo(FinishCheckoutPublication(git, temp, staged, dest))
					} else {
						snapMustDo(RepairWorkspaceSnapshot(git, snapshot, staged, dest))
					}
					check()
					checkPublishedNested(t, dest, snapshot.Metadata.Worktrees)
					if runtime.GOOS != "windows" {
						for _, tree := range snapshot.Metadata.Worktrees {
							nested := filepath.Join(dest, tree.RelativePath)
							admin := snapGit(nested, "rev-parse", "--absolute-git-dir")
							for file, want := range map[string]fs.FileMode{filepath.Join(nested, ".git"): 0o640, filepath.Join(admin, "gitdir"): 0o664} {
								if got := snapMust(os.Stat(file)).Mode().Perm(); got != want {
									t.Errorf("%s has mode %v, want %v", file, got, want)
								}
							}
						}
					}
				}
			})
		}
	}
}

func TestRelinkWorktreesRefusesConflictingRegistrations(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	for _, tc := range []struct{ name, want string }{
		{"live owner", "already claimed"},
		{"foreign worktree", "not a registration of"},
		{"missing foreign worktree", "not a registration of"},
		{"foreign worktree with an unknown extension", "not a registration of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			live := filepath.Join(r.temp, "live")
			snapGit(r.checkout, "worktree", "add", "--detach", live)
			admin := snapGit(live, "rev-parse", "--absolute-git-dir")
			moved := filepath.Join(t.TempDir(), "live")
			if tc.name == "live owner" {
				snapMustDo(os.Mkdir(moved, 0755))
				live = moved // No move authorizes taking the live worktree’s registration.
				snapMustDo(os.WriteFile(filepath.Join(moved, ".git"), []byte("gitdir: "+filepath.ToSlash(admin)+"\r\n"), 0644))
			} else {
				// A stale registration has the same basename as a valid foreign one.
				snapMustDo(os.Rename(live, filepath.Join(r.temp, "old")))
				other := newSnapRepo(t)
				snapGit(other.checkout, "worktree", "add", "--detach", moved)
				if tc.name == "missing foreign worktree" {
					snapMustDo(os.RemoveAll(other.checkout))
				} else if tc.name != "foreign worktree" {
					// Git refuses to open this repository, but its worktree
					// is still a Git directory and not stale.
					snapGit(other.checkout, "config", "core.repositoryFormatVersion", "1")
					snapGit(other.checkout, "config", "extensions.mjolnirUnknown", "true")
				}
			}
			dotGit := filepath.Join(moved, ".git")
			before, registration := worktreeFiles(dotGit), worktreeFiles(admin)
			if err := RelinkWorktrees(fileGit{}, r.checkout, live, moved, []string{""}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
			if !reflect.DeepEqual(before, worktreeFiles(dotGit)) || !reflect.DeepEqual(registration, worktreeFiles(admin)) {
				t.Fatal("refusal changed worktree links")
			}
		})
	}
}

// A relative .git pointer moved one level deeper can name a directory that
// exists but is not a Git directory. Resolve the pointer in its original
// location to identify the registration.
func TestRelinkWorktreesInfersTheRegistrationWhenARelativePointerNamesAnotherDirectory(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	r := newSnapRepo(t)
	live := filepath.Join(r.temp, "live")
	snapGit(r.checkout, "worktree", "add", "--detach", live)
	admin := snapGit(live, "rev-parse", "--absolute-git-dir")
	pointer := snapMust(filepath.Rel(snapMust(core.Canonicalize(live)), admin))
	snapMustDo(os.WriteFile(filepath.Join(live, ".git"), []byte("gitdir: "+filepath.ToSlash(pointer)+"\n"), 0o644))
	moved := filepath.Join(r.temp, "deeper", "live")
	snapMustDo(os.MkdirAll(filepath.Dir(moved), 0o755))
	snapMustDo(os.Rename(live, moved))
	decoy := filepath.Join(moved, pointer)
	snapMustDo(os.MkdirAll(decoy, 0o755))
	snapMustDo(os.WriteFile(filepath.Join(decoy, "kept"), []byte("not Git\n"), 0o644))
	before := worktreeFiles(decoy)
	for range 2 {
		snapMustDo(RelinkWorktrees(fileGit{}, r.checkout, live, moved, []string{""}))
	}
	if got := snapGit(moved, "rev-parse", "--absolute-git-dir"); !core.HostPathEqual(got, admin) {
		t.Fatalf("Git reads %s, want %s", got, admin)
	}
	backlink := strings.TrimSpace(string(snapMust(os.ReadFile(filepath.Join(admin, "gitdir")))))
	if want := filepath.ToSlash(filepath.Join(snapMust(core.Canonicalize(moved)), ".git")); backlink != want {
		t.Fatalf("gitdir file names %s, want %s", backlink, want)
	}
	if !reflect.DeepEqual(before, worktreeFiles(decoy)) {
		t.Fatal("relink changed the directory the old pointer named")
	}
}

// A .git file can name a separate Git directory instead of a registration;
// publishing such a checkout has no worktree link to repair.
func TestFinishCheckoutPublicationLeavesASeparateGitDirectoryAlone(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	temp := t.TempDir()
	staged, dest := filepath.Join(temp, "staged"), filepath.Join(temp, "published")
	snapGit(temp, "init", "--separate-git-dir="+filepath.Join(temp, "separate.git"), staged)
	snapGit(staged, "commit", "--allow-empty", "-m", "base")
	snapMustDo(PrepareCheckoutPublication(fileGit{}, temp, staged))
	before := snapMust(os.ReadFile(filepath.Join(staged, ".git")))
	snapMustDo(os.Rename(staged, dest))
	for range 2 {
		snapMustDo(FinishCheckoutPublication(fileGit{}, temp, staged, dest))
	}
	if !bytes.Equal(before, snapMust(os.ReadFile(filepath.Join(dest, ".git")))) {
		t.Fatal("publication rewrote the .git file")
	}
	snapGit(dest, "status", "--porcelain")
}

// An origin-delta restore in place adds each nested worktree at a path whose
// old registration can still be there. Git refuses a path it still lists,
// and when the folder above it is gone too, adds a second registration that
// `git worktree prune` then takes for the live one's duplicate (#3264). All
// are removed before the first is added, so a refusal for one leaves them all.
func TestAnInPlaceSnapshotRestoreReplacesTheStaleRegistrationsAtItsNestedWorktreePaths(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"parent present", "missing parent", "locked", "live worktree", "submodules"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			root := filepath.Join(r.temp, "root")
			snapGit(r.checkout, "worktree", "add", "-b", "managed", root)
			lane := filepath.Join(root, ".mj", "lanes", "a")
			snapGit(root, "worktree", "add", "-b", "lane", lane)
			snapMustDo(os.WriteFile(filepath.Join(lane, "file"), []byte("lane work\n"), 0o644))
			second := filepath.Join(root, ".mj", "lanes", "b")
			snapGit(root, "worktree", "add", "--detach", second)
			snapshot := snapMust(CaptureWorkspaceSnapshot(fileGit{}, root, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil))
			if len(snapshot.Metadata.Worktrees) != 2 {
				t.Fatalf("captured worktrees = %d", len(snapshot.Metadata.Worktrees))
			}
			head := snapGit(lane, "rev-parse", "HEAD")
			admins := registrationsAt(t, root, lane)
			if len(admins) != 1 {
				t.Fatalf("registrations at %s = %q", lane, admins)
			}
			admin := admins[0]
			secondAdmin := registrationsAt(t, root, second)[0]
			modules := filepath.Join(secondAdmin, "modules")
			switch name {
			case "locked":
				snapGit(root, "worktree", "lock", "--reason", "kept", lane)
			case "submodules":
				snapMustDo(os.Mkdir(modules, 0o755))
			}
			switch name {
			case "parent present":
				snapMustDo(os.RemoveAll(lane))
				snapMustDo(os.RemoveAll(second))
			case "live worktree":
			default:
				snapMustDo(os.RemoveAll(filepath.Join(root, ".mj")))
			}

			_, err := RestoreWorkspaceSnapshot(fileGit{}, snapshot, root)
			switch name {
			case "live worktree":
				if err == nil {
					t.Fatal("expected the restore to refuse the live worktree")
				}
			case "submodules":
				if err == nil || !strings.Contains(err.Error(), modules) {
					t.Fatalf("expected an error naming %s, got %v", modules, err)
				}
				if got := registrationsAt(t, root, second); !slices.Equal(got, []string{secondAdmin}) || !checkpointExists(modules) || checkpointExists(lane) {
					t.Fatalf("the refusal changed a worktree: registrations at %s = %q", second, got)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			if got := registrationsAt(t, root, lane); len(got) != 1 {
				t.Fatalf("registrations at %s = %q", lane, got)
			} else if (name == "live worktree" || name == "submodules") && got[0] != admin {
				t.Fatalf("the registration %s was replaced by %s", admin, got[0])
			}
			if name == "live worktree" || name == "submodules" {
				return
			}
			ref := "refs/mj/recovery/restore/" + head
			if got := snapGit(root, "for-each-ref", "--format=%(objectname)", ref); got != head {
				t.Fatalf("%s = %q, want %s", ref, got, head)
			}
			snapGit(root, "worktree", "prune")
			if got := snapGit(lane, "branch", "--show-current"); got != "lane" {
				t.Fatalf("restored branch = %q", got)
			}
			if got := snapMust(os.ReadFile(filepath.Join(lane, "file"))); string(got) != "lane work\n" {
				t.Fatalf("restored file = %q", got)
			}
			if got := registrationsAt(t, root, second); len(got) != 1 {
				t.Fatalf("registrations at %s = %q", second, got)
			}
			snapGit(second, "rev-parse", "--git-dir")
		})
	}
}

// restoreOverChangedOrigin restores a snapshot of r into a seed whose origin
// URL is another remote's, after seed prepares the seed's refs and remotes.
func restoreOverChangedOrigin(t *testing.T, r *snapRepo, seed func(staging string, base string)) string {
	t.Helper()
	snapshot := r.capture(CheckoutOwnershipManaged())
	staging := r.provision("staging")
	snapGit(staging, "remote", "set-url", "origin", filepath.Join(r.temp, "seed-origin.git"))
	seed(staging, snapGit(staging, "rev-parse", "refs/remotes/origin/main"))
	snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, staging))
	if got := snapGit(staging, "config", "--get", "remote.origin.url"); got != r.origin {
		t.Fatalf("origin URL = %q", got)
	}
	return staging
}

// refPresent tells whether name is a ref in checkout, as a symbolic ref
// (dangling or not) or as one that holds an object.
func refPresent(checkout string, name string) bool {
	if snapMust(runGit(fileGit{}, checkout, []string{"show-ref", "--verify", "--quiet", name}, nil)).Status == 0 {
		return true
	}
	return snapMust(runGit(fileGit{}, checkout, []string{"symbolic-ref", "--quiet", name}, nil)).Status == 0
}

// Restore clears stale refs under refs/remotes/origin/ and tracking refs
// mapped elsewhere by the old origin (#3326).
func TestRestoreOverChangedOriginClearsOnlyTheOldOriginsTrackingRefs(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		seed func(staging string, base string)
		kept []string
		gone []string
	}{
		{
			name: "origin narrowed after a fetch",
			seed: func(staging string, base string) {
				snapGit(staging, "update-ref", "refs/remotes/origin/feature", base)
				snapGit(staging, "remote", "set-branches", "origin", "main")
			},
			gone: []string{"refs/remotes/origin/feature", "refs/remotes/origin/main", "refs/remotes/origin/HEAD"},
		},
		{
			name: "origin moved to another namespace after a fetch",
			seed: func(staging string, base string) {
				snapGit(staging, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/custom/*")
				snapGit(staging, "update-ref", "refs/remotes/custom/main", base)
			},
			gone: []string{"refs/remotes/custom/main", "refs/remotes/origin/main", "refs/remotes/origin/HEAD"},
		},
		{
			name: "origin fetched into another namespace",
			seed: func(staging string, base string) {
				snapGit(staging, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/custom/*")
				snapGit(staging, "config", "--add", "remote.origin.fetch", "+refs/tags/*:refs/tags/*")
				snapGit(staging, "update-ref", "refs/remotes/custom/main", base)
				snapGit(staging, "update-ref", "refs/tags/seed-tag", base)
				// Origin's cached HEAD dangles once its target is gone.
				snapGit(staging, "update-ref", "-d", "refs/remotes/origin/main")
			},
			kept: []string{"refs/tags/seed-tag", "refs/heads/main"},
			gone: []string{"refs/remotes/custom/main", "refs/remotes/origin/HEAD"},
		},
		{
			name: "origin's tags and pull requests under refs/remotes/origin/",
			seed: func(staging string, base string) {
				snapGit(staging, "config", "--add", "remote.origin.fetch", "+refs/tags/*:refs/remotes/origin/tags/*")
				snapGit(staging, "config", "--add", "remote.origin.fetch", "+refs/pull/*/head:refs/remotes/origin/pr/*")
				snapGit(staging, "update-ref", "refs/remotes/origin/tags/v1", base)
				snapGit(staging, "update-ref", "refs/remotes/origin/pr/1", base)
			},
			gone: []string{"refs/remotes/origin/tags/v1", "refs/remotes/origin/pr/1", "refs/remotes/origin/main", "refs/remotes/origin/HEAD"},
		},
		{
			name: "a symbolic alias under refs/remotes/origin/",
			seed: func(staging string, base string) {
				snapGit(staging, "symbolic-ref", "refs/remotes/origin/default", "refs/heads/main")
			},
			kept: []string{"refs/heads/main"},
			gone: []string{"refs/remotes/origin/default", "refs/remotes/origin/main", "refs/remotes/origin/HEAD"},
		},
		{
			name: "another remote",
			seed: func(staging string, base string) {
				snapGit(staging, "remote", "add", "upstream", filepath.Join(filepath.Dir(staging), "upstream.git"))
				snapGit(staging, "update-ref", "refs/remotes/upstream/main", base)
			},
			kept: []string{"refs/remotes/upstream/main"},
			gone: []string{"refs/remotes/origin/main", "refs/remotes/origin/HEAD"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			restored := restoreOverChangedOrigin(t, r, test.seed)
			for _, name := range test.kept {
				if !refPresent(restored, name) {
					t.Errorf("%s was removed", name)
				}
			}
			for _, name := range test.gone {
				if refPresent(restored, name) {
					t.Errorf("%s survived", name)
				}
			}
			if snapMust(HasOriginRefs(fileGit{}, restored)) {
				t.Error("a ref survived that the restored checkout reads as origin's")
			}
		})
	}
}

// A submodule clone cannot read the parent repository's core.sshCommand.
func TestRestoreSubmoduleUsesParentSSHCommand(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", "")
	snapMustDo(os.Unsetenv("GIT_SSH_COMMAND"))
	t.Setenv("GIT_SSH", "false")
	root, module := newSnapRepo(t), newSnapRepo(t)
	addSubmodule(root, module)
	parent := root.provision("parent")
	snapGit(parent, "reset", "--hard", "HEAD")
	snapGit(parent, "config", "submodule.sub.url", "ssh://snapshot.invalid/module")
	t.Setenv("MODULE_SOURCE", module.origin)
	snapGit(parent, "config", "core.sshCommand", `sh -c 'exec git-upload-pack "$MODULE_SOURCE"'`)
	var notices []string
	snapMustDo(updateSubmodules(SystemGit{}, parent, []SnapshotSubmodule{{Path: "sub", Commit: snapGit(module.checkout, "rev-parse", "HEAD")}}, &notices))
	if len(notices) != 0 {
		t.Fatal(notices)
	}
	if snapGit(filepath.Join(parent, "sub"), "rev-parse", "HEAD") != snapGit(module.checkout, "rev-parse", "HEAD") {
		t.Fatal("wrong submodule HEAD")
	}
}

func TestCheckpointSSHCommandIgnoresGitConfig(t *testing.T) {
	for _, key := range []string{"GIT_SSH_COMMAND", "GIT_SSH"} {
		t.Setenv(key, "")
		snapMustDo(os.Unsetenv(key))
	}
	root := newSnapRepo(t)
	snapGit(root.checkout, "remote", "set-url", "origin", "ssh://snapshot.invalid/repo")
	t.Setenv("CHECKPOINT_ORIGIN", root.origin)
	ssh := `sh -c 'exec "$CHECKPOINT_SERVICE" "$CHECKPOINT_ORIGIN"'`
	snapGit(root.checkout, "config", "core.sshCommand", ssh)
	for _, name := range []string{"missing", "different"} {
		t.Run(name, func(t *testing.T) {
			config := filepath.Join(root.temp, name)
			snapMustDo(os.WriteFile(config, nil, 0o600))
			if name == "different" {
				snapGit(root.checkout, "config", "--file", config, "core.sshCommand", "false")
			}
			t.Setenv("GIT_CONFIG", config)
			t.Run("push", func(t *testing.T) {
				t.Setenv("CHECKPOINT_SERVICE", "git-receive-pack")
				if _, err := PushBranch(SystemGit{}, root.checkout, "main"); err != nil {
					t.Fatal(err)
				}
			})
			t.Run("repair", func(t *testing.T) {
				snapGit(root.checkout, "update-ref", "-d", "refs/remotes/origin/main")
				t.Setenv("CHECKPOINT_SERVICE", "git-upload-pack")
				if err := RepairOriginRefs(SystemGit{}, root.checkout, "app"); err != nil {
					t.Fatal(err)
				}
			})
			got := snapMust(configuredSSHCommand(SystemGit{}, root.checkout, [][2]string{{"GIT_CONFIG", config}}))
			if got == nil || *got != ssh {
				t.Fatal("explicit GIT_CONFIG changed SSH lookup")
			}
		})
	}
}

func TestInventoryAndRestoreUseFirstOriginURL(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapGit(r.checkout, "config", "--add", "remote.origin.url", "mirror:project.git")
	snapGit(r.checkout, "config", "remote.origin.pushurl", "publish:project.git")
	input := snapMust(ManagedCloneSnapshotInput("project", r.checkout, nil, "", nil))
	inventory := snapMust(SessionInventory(fileGit{}, []RepositoryInput{input}))
	if got := inventory["project"].ObservedOrigin; got == nil {
		t.Error("inventory missed origin")
	} else if *got != r.origin {
		t.Errorf("inventory observed origin %q, want %q", *got, r.origin)
	}

	recorded := snapMust(ResolveRecordedOrigin(r.origin, r.checkout))
	if snapMust(SettleRecordedOrigin(fileGit{}, r.checkout, recorded)) {
		t.Error("restore treated the same fetch origin as changed")
	}
	if !snapMust(HasOriginRefs(fileGit{}, r.checkout)) {
		t.Error("restore removed origin tracking refs")
	}
	if got := snapMust(collectGitPushURLs(fileGit{}, r.checkout)); !slices.Equal(got, []string{"publish:project.git"}) {
		t.Errorf("restore changed push URLs to %q", got)
	}
}

func TestLiveCheckoutOriginAndPushURLResets(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapGit(r.checkout, "config", "--add", "remote.origin.url", "")
	if snapMust(LiveCheckoutHasOrigin(fileGit{}, r.checkout)) {
		t.Error("origin still present after final empty URL")
	}
	if !snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipRaw(nil))).InPlaceOnly {
		t.Error("raw checkout still uses origin after a final URL reset")
	}
	for _, url := range []string{"old:project.git", "", "first:project.git", "second:project.git"} {
		snapGit(r.checkout, "config", "--add", "remote.origin.pushurl", url)
	}
	if got := snapMust(collectGitPushURLs(fileGit{}, r.checkout)); !slices.Equal(got, []string{"first:project.git", "second:project.git"}) {
		t.Errorf("push URLs after reset = %q", got)
	}
}

type checkoutRaceWriter struct {
	fileGit
	target, original            string
	dirty, replaceIndex         bool
	sawIndex, changed, returned atomic.Bool
}

func (w *checkoutRaceWriter) Run(repo string, command *GitCommand) (GitOutput, error) {
	args := command.Arguments
	if slices.Contains(args, "--git-path") && slices.Contains(args, "index") && samePath(repo, w.target) && !w.sawIndex.Swap(true) {
		if !w.replaceIndex {
			snapGit(repo, "switch", "--discard-changes", "B")
			if w.dirty {
				snapMustDo(os.WriteFile(filepath.Join(repo, "file"), []byte("dirty"), 0o644))
			}
			w.changed.Store(true)
		}
	}
	if w.replaceIndex && w.sawIndex.Load() && slices.Contains(args, "symbolic-ref") && samePath(repo, w.target) && !w.changed.Swap(true) {
		snapGit(repo, "add", "file")
	}
	// Hide the move from the final live refs and HEAD comparison.
	if !w.replaceIndex && w.changed.Load() && slices.Contains(args, "for-each-ref") && slices.Contains(args, "refs/mj/") && !w.returned.Swap(true) {
		snapGit(w.target, "switch", "--discard-changes", w.original)
	}
	return w.fileGit.Run(repo, command)
}

func TestCaptureHeadIndexRace(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"live", "prepared"} {
		for _, change := range []string{"clean", "dirty", "replace index"} {
			for _, tree := range []string{"primary", "linked"} {
				t.Run(mode+"/"+change+"/"+tree, func(t *testing.T) {
					t.Parallel()
					r := newSnapRepoIn(core.ShortTempDir(t), "sha1")
					managed := mode == "live" && change == "replace index"
					var modules []SnapshotSubmodule
					var links []SnapshotGitlink
					if managed {
						sub := addSubmodule(r, newSnapRepoIn(core.ShortTempDir(t), "sha1"))
						commit := snapGit(sub, "rev-parse", "HEAD")
						modules = []SnapshotSubmodule{{Path: "sub", Commit: commit}}
						links = []SnapshotGitlink{{Path: "sub", Commit: commit}}
					}
					target := r.checkout
					if tree == "linked" {
						target = filepath.Join(r.checkout, "lane")
						snapGit(r.checkout, "worktree", "add", "-b", "lane", target)
						if managed {
							snapGit(target, "submodule", "update", "--init")
						}
					}
					w := &checkoutRaceWriter{target: target, dirty: change == "dirty", replaceIndex: change == "replace index"}
					if w.replaceIndex {
						snapMustDo(os.WriteFile(filepath.Join(target, "file"), []byte("to stage"), 0o644))
					} else {
						w.original = snapGit(target, "branch", "--show-current")
						snapGit(target, "switch", "-c", "B")
						snapMustDo(os.WriteFile(filepath.Join(target, "file"), []byte("B"), 0o644))
						snapGit(target, "add", "file")
						snapGit(target, "update-index", "--add", "--cacheinfo", "160000,"+snapGit(target, "rev-parse", "HEAD")+",module")
						snapGit(target, "commit", "-m", "B")
						snapGit(target, "switch", "--discard-changes", w.original)
					}
					pack := filepath.Join(r.temp, "snapshot.pack")
					if mode == "prepared" {
						repository := RawSnapshotInput("workspace", r.checkout, nil, nil, pack)
						inventory := snapMust(repositoryInventory(fileGit{}, repository, false))
						var packs []string
						_, err := capturePreparedWorkspace(w, repository, anyConsent(), nil, repositoryKey(repository.ID), &packs, inventory)
						if !w.changed.Load() || err == nil || !strings.Contains(err.Error(), "retry") {
							t.Fatalf("changed=%v, want retry error, got %v", w.changed.Load(), err)
						}
						return
					}
					m := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(w, r.checkout, pack, nil, nil, nil, false, managed)).Metadata
					if !w.changed.Load() {
						t.Fatal("writer did not run")
					}
					if !w.replaceIndex && !w.returned.Load() {
						t.Fatal("writer did not return to the original branch")
					}
					if !m.WorkingStateSkipped || m.WorkingState != nil || !slices.Contains(m.Notices, "HEAD or refs changed during capture; tracked working state was omitted.") || !m.HasUncommittedState {
						t.Errorf("expected omission, got %+v", m)
					}
					if managed && (!slices.Equal(m.IndexGitlinks, links) || !slices.Equal(m.InitializedSubmodules, modules) || !slices.Contains(m.Notices, "Submodule sub commits, including unpushed commits, were omitted.")) {
						t.Errorf("missing primary submodule metadata or notice: %+v", m)
					}
					if tree == "linked" {
						if len(m.Worktrees) != 1 {
							t.Fatalf("worktrees: %+v", m.Worktrees)
						}
						lane := m.Worktrees[0]
						if managed && (!slices.Equal(lane.IndexGitlinks, links) || !slices.Equal(lane.InitializedSubmodules, modules)) {
							t.Errorf("missing linked submodule metadata: %+v", lane)
						}
						if !lane.WorkingStateSkipped || lane.WorkingState != nil || !lane.HasUncommittedState {
							t.Errorf("expected linked omission, got %+v", lane)
						}
					}
				})
			}
		}
	}
}

// A first git add can create an index while an unborn HEAD is being read.
func TestArchiveRejectsIndexCreatedDuringHeadRead(t *testing.T) {
	t.Parallel()
	checkout := t.TempDir()
	snapGit(checkout, "init", "-b", "main")
	snapMustDo(os.WriteFile(filepath.Join(checkout, "file"), []byte("staged"), 0o644))
	writer := &checkoutRaceWriter{target: checkout, replaceIndex: true}
	_, err := CollectGitSnapshot(writer, checkout, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{},
	})
	if !writer.changed.Load() || !errors.Is(err, errCheckoutMoved) {
		t.Fatalf("index created=%v, want retry error, got %v", writer.changed.Load(), err)
	}
}

func TestPreparedSubmodulePositions(t *testing.T) {
	t.Parallel()
	for _, tree := range []string{".", "linked"} {
		for _, change := range []string{"add", "index", "advance and stage", "child HEAD", "stable divergence"} {
			t.Run(tree+"/"+change, func(t *testing.T) {
				t.Parallel()
				r := newSnapRepoIn(core.ShortTempDir(t), "sha1")
				module := newSnapRepoIn(core.ShortTempDir(t), "sha1")
				base := snapGit(module.checkout, "rev-parse", "HEAD")
				if change != "add" {
					addSubmodule(r, module)
				}
				target := filepath.Join(r.checkout, tree)
				if tree == "linked" {
					snapGit(r.checkout, "worktree", "add", "--detach", target)
					if change != "add" {
						snapGit(target, "submodule", "update", "--init")
					}
				}
				sub := filepath.Join(target, "sub")
				module.commit("next\n")
				snapGit(module.checkout, "push", "origin", "main")
				next := snapGit(module.checkout, "rev-parse", "HEAD")
				stage := func() {
					snapGit(target, "update-index", "--cacheinfo", "160000,"+next+",sub")
				}
				if change == "stable divergence" {
					stage()
				}
				pack := filepath.Join(r.temp, "snapshot.pack")
				repository := RawSnapshotInput("workspace", r.checkout, nil, nil, pack)
				inventory := snapMust(repositoryInventory(fileGit{}, repository, false))
				switch change {
				case "add":
					snapGit(target, "submodule", "add", module.origin, "sub")
				case "index":
					stage()
				case "advance and stage", "child HEAD":
					snapGit(sub, "fetch", "origin")
					snapGit(sub, "checkout", "--detach", next)
					if change == "advance and stage" {
						snapGit(target, "add", "sub")
					}
				}
				var packs []string
				snapshot, err := capturePreparedWorkspace(fileGit{}, repository, anyConsent(), nil, repositoryKey(repository.ID), &packs, inventory)
				if change != "stable divergence" {
					if !errors.Is(err, errCheckoutMoved) {
						t.Errorf("want checkout moved, got %v", err)
					}
					if _, statErr := os.Stat(pack); !errors.Is(statErr, os.ErrNotExist) || len(packs) != 0 {
						t.Errorf("unexpected pack: stat=%v, pending=%v", statErr, packs)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				dirty := snapshot.Metadata.HasUncommittedState
				if tree == "linked" {
					dirty = snapshot.Metadata.Worktrees[0].HasUncommittedState
				}
				if !dirty {
					t.Error("staged gitlink change recorded as clean")
				}
				restored := filepath.Join(r.restore(snapshot), tree)
				if got := snapGit(restored, "rev-parse", ":sub"); got != next {
					t.Errorf("restored gitlink %s, want %s", got, next)
				}
				if got := snapGit(filepath.Join(restored, "sub"), "rev-parse", "HEAD"); got != base {
					t.Errorf("restored child HEAD %s, want %s", got, base)
				}
			})
		}
	}
}

// A file URL that names no absolute path, or a path with a NUL byte, is the
// person's to correct in the checkout's origin or .gitmodules. The refusal
// names that setting and the `file://` form, never the URL.
func TestSuspendPreflightExplainsAMalformedLocalFileOrigin(t *testing.T) {
	t.Parallel()
	for name, url := range map[string]string{
		"host without a path": "file://secrethost",
		"NUL byte in path":    "file:///secret%00path",
	} {
		t.Run("origin "+name, func(t *testing.T) {
			t.Parallel()
			root := newSnapRepo(t)
			snapGit(root.checkout, "remote", "set-url", "origin", url)
			requireScopedPreflightRefusal(t, root.checkout, core.CheckoutKey{RepositoryID: "project"}.ScopedPath("origin"),
				"file://", root.temp, "secret")
		})
		t.Run("deinitialized submodule "+name, func(t *testing.T) {
			t.Parallel()
			root, module := newSnapRepo(t), newSnapRepo(t)
			snapGit(root.checkout, "submodule", "add", "--force", module.origin, "sub")
			snapGit(root.checkout, "config", "-f", ".gitmodules", "submodule.sub.url", url)
			snapGit(root.checkout, "add", ".gitmodules")
			snapGit(root.checkout, "commit", "-m", "submodule")
			snapGit(root.checkout, "submodule", "deinit", "-f", "sub")
			snapMustDo(os.RemoveAll(filepath.Join(root.checkout, ".git/modules")))
			requireScopedPreflightRefusal(t, root.checkout, core.CheckoutKey{RepositoryID: "project"}.ScopedPath(".gitmodules"),
				"file://", root.temp, "secret")
		})
	}
}

func TestSuspendPreflightKeepsAValidLocalFileOriginAndUnclassifiedGitFailures(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	snapGit(root.checkout, "remote", "set-url", "origin", "file://"+filepath.ToSlash(root.origin))
	spec := &core.WorkerSuspendPreflightSpec{Repositories: []core.WorkerPreflightRepo{{ID: "project", Path: root.checkout}}}
	if _, err := SuspendPreflight(spec, SystemGit{}); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"ls-remote", "worktree"} {
		_, err := SuspendPreflight(spec, failPreflightCommand(command))
		if _, refused := core.RefusalOf(err); !errors.Is(err, errInjectedGit) || refused {
			t.Fatalf("%s failure should stay a Git error: %v", command, err)
		}
	}
}

type failPreflightCommand string

func (g failPreflightCommand) Run(repository string, command *GitCommand) (GitOutput, error) {
	if slices.Contains(command.Arguments, string(g)) {
		return GitOutput{}, errInjectedGit
	}
	return SystemGit{}.Run(repository, command)
}

func TestResolveRecordedOriginRefusesAMalformedFileURLInSafeWords(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{"file:/secret/path", "file://secrethost", "file:///secret%00path", "file:///secret%ffpath"} {
		_, err := ResolveRecordedOrigin(origin, "/srv/session/checkout")
		requireLocalizedRefusal(t, err, "", "file://", "secret", "/srv/session")
	}
	local, err := ResolveRecordedOrigin("file:///srv/origin.git", "/srv/session/checkout")
	if err != nil {
		t.Fatal(err)
	}
	if want := (RecordedOriginLocal{Origin: LocalRecordedOrigin{URL: "file:///srv/origin.git", Path: "/srv/origin.git"}}); runtime.GOOS != "windows" && local != want {
		t.Fatalf("%+v != %+v", local, want)
	}
	if _, err := ResolveRecordedOrigin("https://example.invalid/repo.git", "/srv/session/checkout"); err != nil {
		t.Fatal(err)
	}
}
