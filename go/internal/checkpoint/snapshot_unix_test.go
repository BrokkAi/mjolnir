//go:build unix

// Port of the Unix-only tests in mj-checkpoint/src/snapshot.rs.

package checkpoint

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1762: external source paths may contain non-UTF-8 bytes.
func TestExternalNonUTF8WorktreeRestoresAndRawExcludesIt(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "darwin" {
		t.Skip("Git on macOS rejects non-UTF-8 worktree paths; Linux covers the capture path")
	}
	root := newSnapRepo(t)
	outside := filepath.Join(root.temp, "outside-\xff")
	output := snapMust(fileGit{}.Run(root.checkout, &GitCommand{
		Arguments: []string{"worktree", "add", "--detach", outside, "HEAD"},
	}))
	if output.Status != 0 {
		t.Fatalf("worktree add: %s", checkpointLossy(output.Stderr))
	}
	raw := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipRaw(nil)))
	if len(raw.Worktrees) != 0 {
		t.Fatalf("raw worktrees %v", raw.Worktrees)
	}
	snapshot := root.capture(CheckoutOwnershipManaged())
	relative := snapshot.Metadata.Worktrees[0].RelativePath
	for _, character := range []byte(relative) {
		if character >= 0x80 {
			t.Fatalf("relative path %q is not ASCII", relative)
		}
	}
	restored := root.restore(snapshot)
	if !checkpointExists(filepath.Join(restored, relative, "file")) {
		t.Fatal("the external worktree was not restored")
	}
	if !checkpointExists(outside) {
		t.Fatal("the external worktree was removed")
	}
}

// Hard-won: #1762: symlinked checkout paths produced false live worktree notices.
func TestLiveCaptureSymlinkedCheckoutNoticesUseCanonicalLocations(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	internal := filepath.Join(root.checkout, "internal")
	external := filepath.Join(root.temp, "external")
	for _, path := range []string{internal, external} {
		snapGit(root.checkout, "worktree", "add", "--detach", path, "HEAD")
	}
	alias := filepath.Join(root.temp, "alias")
	snapMustDo(os.Symlink(root.checkout, alias))
	snapshot := snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, alias, filepath.Join(root.temp, "live"),
		nil, nil, nil, false, true))
	if len(snapshot.Metadata.Worktrees) != 2 {
		t.Fatalf("worktrees %d", len(snapshot.Metadata.Worktrees))
	}
	var notices []string
	for _, notice := range snapshot.Metadata.Notices {
		if strings.HasPrefix(notice, "External linked worktree ") {
			notices = append(notices, notice)
		}
	}
	if len(notices) != 1 {
		t.Fatalf("%d notices: %q", len(notices), snapshot.Metadata.Notices)
	}
	if !strings.Contains(notices[0], external) {
		t.Fatalf("notice %q does not name %s", notices[0], external)
	}
	if slices.ContainsFunc(snapshot.Metadata.Notices, func(notice string) bool { return strings.Contains(notice, "were omitted") }) {
		t.Fatalf("notices %q", snapshot.Metadata.Notices)
	}
}

func TestLegacyGitIgnoresExternalNewlineRegistrationOnlyForInCloneScope(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	outside := filepath.Join(root.temp, "line\nbreak")
	output := snapMust(fileGit{}.Run(root.checkout, &GitCommand{
		Arguments: []string{"worktree", "add", "--detach", outside, "HEAD"},
	}))
	if output.Status != 0 {
		t.Fatalf("worktree add: %s", checkpointLossy(output.Stderr))
	}
	inClone := snapMust(discoverLinkedWorktreesScoped(legacyGit{}, root.checkout, worktreeScopeInCloneOnly))
	if len(inClone) != 0 {
		t.Fatalf("worktrees %v", inClone)
	}
	_, err := discoverLinkedWorktreesScoped(legacyGit{}, root.checkout, worktreeScopeIncludeExternalRoot)
	if err == nil || !strings.Contains(err.Error(), "Git cannot list newline worktree paths") {
		t.Fatalf("error = %v", err)
	}
}

func TestUntrackedRawInventoryNamesUnreadableEntries(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	file := filepath.Join(root.checkout, "unreadable")
	snapMustDo(os.WriteFile(file, []byte("secret"), 0o644))
	nested := filepath.Join(root.checkout, "nested")
	snapMustDo(os.Mkdir(nested, 0o777))
	snapGit(nested, "init")
	locked := filepath.Join(nested, "locked")
	snapMustDo(os.Mkdir(locked, 0o777))
	snapMustDo(os.WriteFile(filepath.Join(locked, "secret"), []byte("secret"), 0o644))
	defer func() {
		for _, path := range []string{file, locked} {
			if err := os.Chmod(path, 0o700); err != nil {
				t.Error(err)
			}
		}
	}()
	for _, path := range []string{file, locked} {
		snapMustDo(os.Chmod(path, 0o000))
	}
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipRaw(nil)))
	entries := append(slices.Clone(inventory.Untracked), inventory.NestedRepositories...)
	for _, path := range []string{file, nested} {
		index := slices.IndexFunc(entries, func(item UntrackedPath) bool {
			return filepath.Join(root.checkout, item.Path) == path
		})
		if index < 0 {
			t.Fatalf("no inventory entry for %s", path)
		}

	}
}

// Hard-won: #1765: unreadable untracked files must be discardable with explicit consent.
func TestUntrackedUnreadableFileAcceptsConsent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode   os.FileMode
		nested bool
	}{{0o000, false}, {0o200, false}, {0o200, true}} {
		root := newSnapRepo(t)
		directory := root.checkout
		if tc.nested {
			directory = filepath.Join(root.checkout, "nested")
			snapMustDo(os.Mkdir(directory, 0o777))
			snapGit(directory, "init")
		}
		path := filepath.Join(directory, "unreadable")
		snapMustDo(os.WriteFile(path, []byte("secret"), 0o644))
		snapMustDo(os.Chmod(path, tc.mode))
		if opened, err := os.Open(path); err == nil {
			// Permissions are not enforced for this user (for example root).
			opened.Close()
			snapMustDo(os.Chmod(path, 0o600))
			return
		}
		inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
		if len(inventory.Untracked)+len(inventory.NestedRepositories) == 0 {
			t.Fatal("no untracked items")
		}
		capture := func(untracked core.DiscardConsent) error {
			_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
				filepath.Join(root.temp, "unreadable-pack"),
				CaptureConsent{Untracked: untracked, Operations: false}, nil)
			return err
		}
		if _, ok := refusedAs[SnapshotRefusedUntracked](capture(false)); !ok {
			t.Fatal("accepted without consent")
		}

		snapMustDo(capture(true))
		snapMustDo(os.Chmod(path, 0o600))
	}
}

func TestUntrackedNestedRepositoryUnreadableDirectoryAcceptsConsent(t *testing.T) {
	t.Parallel()
	for _, mode := range []os.FileMode{0o000, 0o444} {
		root := newSnapRepo(t)
		nested := filepath.Join(root.checkout, "nested")
		snapMustDo(os.Mkdir(nested, 0o777))
		snapGit(nested, "init")
		locked := filepath.Join(nested, "locked")
		snapMustDo(os.Mkdir(locked, 0o777))
		inner := filepath.Join(locked, "secret.txt")
		snapMustDo(os.WriteFile(inner, []byte("secret"), 0o644))
		defer func() {
			if err := os.Chmod(locked, 0o700); err != nil {
				t.Error(err)
			}
		}()
		snapMustDo(os.Chmod(locked, mode))
		var enforced bool
		if mode == 0o000 {
			_, err := os.ReadDir(locked)
			enforced = err != nil
		} else {
			_, err := os.Lstat(inner)
			enforced = err != nil
		}
		if !enforced {
			// Permissions are not enforced for this user (for example root).
			return
		}
		inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
		if len(inventory.Untracked)+len(inventory.NestedRepositories) == 0 {
			t.Fatal("no untracked items")
		}
		capture := func(untracked core.DiscardConsent) error {
			_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
				filepath.Join(root.temp, "unreadable-dir-pack"),
				CaptureConsent{Untracked: untracked, Operations: false}, nil)
			return err
		}
		if _, ok := refusedAs[SnapshotRefusedUntracked](capture(false)); !ok {
			t.Fatal("accepted without consent")
		}

		snapMustDo(capture(true))
	}
}

// Hard-won: #1765: discard consent used to depend on content changes.
func TestUnreadableKeepDirectoryNeedsConsentButDoesNotBlock(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	for _, mode := range []os.FileMode{0o000, 0o444} {
		keepDir := t.TempDir()
		locked := filepath.Join(keepDir, "session")
		if mode == 0o444 {
			locked = filepath.Join(locked, "locked")
		}
		snapMustDo(os.MkdirAll(filepath.Join(locked, "nested"), 0o755))
		snapMustDo(os.Chmod(locked, mode))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		checkout := core.DefaultCheckoutKey()
		for _, dryRun := range []bool{false, true} {
			keep := NewKeepInventory(nil)
			keep.Scan(checkout, keepDir, dryRun)
			if len(keep.Dirs) != 1 || filepath.Base(keep.Dirs[0].Path) != "session" {
				t.Fatalf("mode %o, dry run %v: %+v", mode, dryRun, keep.Dirs)
			}
			if !keep.Incomplete {
				t.Fatalf("mode %o, dry run %v: the size was reported as exact", mode, dryRun)
			}
		}
		if _, ok := refusedAs[SnapshotRefusedUntracked](CheckKeepDirConsent(checkout, keepDir, false, nil)); !ok {
			t.Fatal("accepted without consent")
		}
		// A Move without exclusions discards nothing, so it reads nothing here.
		move := snapMust((&core.MoveKeepSpec{Directory: filepath.Join(keepDir, "session")}).OnSource())
		snapMustDo(CheckKeepDirConsent(checkout, keepDir, false, move))
	}
	testMoveKeepSizesWithUnreadableFiles(t)
}

func testMoveKeepSizesWithUnreadableFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".mj", "keep")
	session := filepath.Join(root, "session")
	for _, file := range []string{"build/a", "build/locked/b", "sealed/c", "parent/cache/d", "open/e", "carried/f"} {
		path := filepath.Join(session, file)
		snapMustDo(os.MkdirAll(filepath.Dir(path), 0o755))
		snapMustDo(os.WriteFile(path, []byte("x"), 0o600))
	}
	lock := func(path string, mode os.FileMode) {
		snapMustDo(os.Chmod(path, mode))
		t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	}
	scan := func(skipped ...string) KeepInventory {
		keep := NewKeepInventory(snapMust((&core.MoveKeepSpec{Directory: session, Skipped: skipped}).OnSource()))
		keep.Scan(core.DefaultCheckoutKey(), root, true)
		return keep
	}
	lock(filepath.Join(session, "build/locked"), 0)
	lock(filepath.Join(session, "sealed"), 0)
	lock(filepath.Join(session, "parent"), 0o111)
	lock(filepath.Join(session, "carried"), 0)

	keep := scan("build", "sealed", "parent/cache", "open")
	slices.Sort(keep.IncompleteSkips)
	if want := []string{"build", "parent/cache", "sealed"}; !keep.Incomplete || keep.Bytes != 2 || !slices.Equal(keep.IncompleteSkips, want) {
		t.Fatalf("%+v", keep)
	}
	// What the Move carries is not part of the size.
	for _, skipped := range [][]string{{"open"}, nil} {
		if keep := scan(skipped...); keep.Incomplete || len(keep.IncompleteSkips) != 0 {
			t.Fatalf("skipping %v: %+v", skipped, keep)
		}
	}
	// Another session's directory is discarded, but holds no excluded path.
	other := filepath.Join(root, "other")
	snapMustDo(os.Mkdir(other, 0o755))
	lock(other, 0)
	if keep := scan("open"); !keep.Incomplete || len(keep.IncompleteSkips) != 0 {
		t.Fatalf("%+v", keep)
	}
	// Nothing below an unreadable session or keep directory was measured.
	for _, path := range []string{session, root} {
		lock(path, 0)
		if keep := scan("build", "open"); !slices.Equal(keep.IncompleteSkips, []string{"build", "open"}) {
			t.Fatalf("%+v", keep)
		}
	}
}

// Hard-won: #2525: the preview did not name a path that ended the copy after
// the source had stopped. Root reads and lists everything whatever the mode
// bits say, so the cases that set modes need an ordinary user. The link and
// pipe cases run for every user. An exclusion cannot help with the session's
// directory or the ones above it, so the advice for those must not offer one.
func TestMovePreviewNamesEveryKeepPathTheCopyRefuses(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "archive")
	snapMustDo(os.WriteFile(archive, nil, 0o600))
	for _, tc := range []struct {
		name string
		// modes change the fixture's permissions.
		modes   map[string]os.FileMode
		special bool
		// replaced puts a link or a file where a directory belongs.
		replaced map[string]string
		skip     []string
		// want is relative to the session's keep directory.
		want []string
	}{
		{name: "nothing in the way"},
		{name: "unreadable directory", modes: map[string]os.FileMode{"parent": 0}, want: []string{"parent"}},
		{name: "unreadable directory, excluded", modes: map[string]os.FileMode{"parent": 0}, skip: []string{"parent"}},
		{name: "exclusion inside a directory that cannot be listed", modes: map[string]os.FileMode{"parent": 0o111}, skip: []string{"parent/cache"}, want: []string{"parent"}},
		{name: "unreadable file", modes: map[string]os.FileMode{"parent/note": 0}, want: []string{"parent/note"}},
		{name: "unreadable file, excluded", modes: map[string]os.FileMode{"parent/note": 0}, skip: []string{"parent/note"}},
		{name: "directory that cannot be searched", modes: map[string]os.FileMode{"parent": 0o444}, want: []string{"parent"}},
		{name: "unreadable session directory", modes: map[string]os.FileMode{".": 0}, want: []string{"."}},
		{name: "session directory that cannot be searched", modes: map[string]os.FileMode{".": 0o444}, want: []string{"."}},
		{name: "keep directory that cannot be searched", modes: map[string]os.FileMode{"..": 0}, want: []string{".."}},
		{name: ".mj that cannot be searched", modes: map[string]os.FileMode{"../..": 0}, want: []string{"../.."}},
		{name: "session directory is a link", replaced: map[string]string{".": "link"}, want: []string{"."}},
		{name: "keep directory is a link", replaced: map[string]string{"..": "link"}, want: []string{".."}},
		{name: ".mj is a file", replaced: map[string]string{"../..": "file"}, want: []string{"../.."}},
		{name: "link and pipe", special: true, want: []string{"parent/link", "pipe"}},
		{name: "link and pipe, excluded", special: true, skip: []string{"parent/link", "pipe"}},
		{name: "every kind", modes: map[string]os.FileMode{"parent/cache": 0, "parent/note": 0}, special: true, want: []string{"parent/cache", "parent/note", "parent/link", "pipe"}},
	} {
		if len(tc.modes) > 0 && os.Geteuid() == 0 {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			keep := filepath.Join(t.TempDir(), ".mj", "keep", "session")
			snapMustDo(os.MkdirAll(filepath.Join(keep, "parent", "cache"), 0o755))
			snapMustDo(os.WriteFile(filepath.Join(keep, "parent", "note"), []byte("x"), 0o600))
			if tc.special {
				snapMustDo(os.Symlink("note", filepath.Join(keep, "parent", "link")))
				snapMustDo(syscall.Mkfifo(filepath.Join(keep, "pipe"), 0o600))
			}
			for path, kind := range tc.replaced {
				path = filepath.Join(keep, path)
				snapMustDo(os.Rename(path, path+"-moved"))
				if kind == "link" {
					snapMustDo(os.Symlink(path+"-moved", path))
				} else {
					snapMustDo(os.WriteFile(path, nil, 0o600))
				}
			}
			for path, mode := range tc.modes {
				path = filepath.Join(keep, path)
				snapMustDo(os.Chmod(path, mode))
				t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
			}
			spec := core.MoveKeepSpec{Directory: keep, Skipped: tc.skip}
			preview := snapMust(SuspendPreflight(&core.WorkerSuspendPreflightSpec{SessionID: "session", MoveKeep: &spec}, fileGit{}))
			var named []string
			for _, blocker := range preview.Blockers {
				var wantSkips []string
				for _, path := range blocker.Paths {
					relative := snapMust(filepath.Rel(keep, path))
					named = append(named, relative)
					inside := relative != "." && filepath.IsLocal(relative)
					if inside {
						wantSkips = append(wantSkips, relative)
					}
					if blocker.Kind != core.SuspendBlockerUncopyableKeepFiles || strings.Contains(strings.ToLower(blocker.Remedy), "skip") != inside {
						t.Fatalf("%+v", blocker)
					}
				}
				if !slices.Equal(blocker.SkipPaths, wantSkips) {
					t.Fatalf("skip paths %q, want %q", blocker.SkipPaths, wantSkips)
				}
			}
			if !slices.Equal(named, tc.want) {
				t.Fatalf("named %q, want %q", named, tc.want)
			}
			if _, err := WriteMoveStream(io.Discard, archive, &keep, tc.skip); (err != nil) != (len(named) > 0) {
				t.Fatalf("the preview named %q, but the copy returned %v", named, err)
			}
		})
	}
}

// A suspend discards `.mj/keep/`, so only a Move is stopped by what cannot be
// copied from it.
func TestSuspendIsNotBlockedByKeepFilesAMoveCannotCopy(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	snapMustDo(os.WriteFile(filepath.Join(root.checkout, ".git", "info", "exclude"), []byte("/.mj/keep/\n"), 0o600))
	keepRoot := filepath.Join(root.checkout, ".mj", "keep")
	session := filepath.Join(keepRoot, "session")
	snapMustDo(os.MkdirAll(session, 0o755))
	snapMustDo(os.WriteFile(filepath.Join(session, "locked"), []byte("x"), 0))
	snapMustDo(os.Symlink("locked", filepath.Join(session, "link")))
	snapMustDo(syscall.Mkfifo(filepath.Join(session, "pipe"), 0o600))
	for _, dryRun := range []bool{false, true} {
		spec := core.WorkerSuspendPreflightSpec{
			SessionID:    "session",
			Repositories: []core.WorkerPreflightRepo{{ID: "workspace", Path: root.checkout, KeepDir: &keepRoot}},
			DryRun:       dryRun,
		}
		suspend := snapMust(SuspendPreflight(&spec, fileGit{}))
		if len(suspend.Blockers) != 0 || len(suspend.KeepDirs) != 1 || suspend.KeepDirs[0].SessionID != "session" {
			t.Fatalf("dry run %v: %+v", dryRun, suspend)
		}
		spec.MoveKeep = &core.MoveKeepSpec{Directory: session}
		move := snapMust(SuspendPreflight(&spec, fileGit{}))
		if len(move.Blockers) == 0 || move.Blockers[0].Kind != core.SuspendBlockerUncopyableKeepFiles {
			t.Fatalf("dry run %v: the Move was not blocked: %+v", dryRun, move)
		}
	}
}

// A running agent can replace a listed directory before the scan opens it.
func TestKeepScanDoesNotWaitOnAPipeThatReplacedADirectory(t *testing.T) {
	t.Parallel()
	pipe := filepath.Join(t.TempDir(), "session")
	snapMustDo(syscall.Mkfifo(pipe, 0o600))
	found := make(chan bool, 1)
	go func() {
		keep := NewKeepInventory(nil)
		found <- keep.scanSession(pipe, false, false)
	}()
	select {
	case present := <-found:
		if !present {
			t.Fatal("the pipe was not reported as something to discard")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the scan waited for a writer")
	}
}

// A pipe or a directory that replaces a file after the walk looked at its name
// must stop the copy. Its size is zero, so it would arrive as an empty file.
func TestKeepCopyRefusesWhatReplacedAFile(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	pipe := filepath.Join(directory, "pipe")
	snapMustDo(syscall.Mkfifo(pipe, 0o600))
	for _, path := range []string{pipe, directory} {
		refused := make(chan error, 1)
		go func() {
			_, _, err := openKeepFile(path)
			refused <- err
		}()
		select {
		case err := <-refused:
			if err == nil || !strings.Contains(err.Error(), "unsupported file type") {
				t.Fatalf("%s: %v", path, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the copy waited for a writer")
		}
	}
}

func TestRecordedOriginResolutionPreservesFileURLDotSegments(t *testing.T) {
	t.Parallel()
	checkout := "/srv/session/checkout"
	origin := "file:///srv/session/../origin.git"
	resolved, err := ResolveRecordedOrigin(origin, checkout)
	if err != nil {
		t.Fatal(err)
	}
	local, ok := resolved.(RecordedOriginLocal)
	if !ok {
		t.Fatal("expected a local origin")
	}
	if local.Origin.URL != origin {
		t.Fatalf("url %q", local.Origin.URL)
	}
	if local.Origin.Path != "/srv/session/../origin.git" {
		t.Fatalf("path %q", local.Origin.Path)
	}
}

func TestRecordedOriginResolutionNormalizesALegacyRelativePath(t *testing.T) {
	t.Parallel()
	checkout := "/srv/a/b/final"
	resolved, err := ResolveRecordedOrigin("../../../origin.git", checkout)
	if err != nil {
		t.Fatal(err)
	}
	local, ok := resolved.(RecordedOriginLocal)
	if !ok {
		t.Fatal("expected a local origin")
	}
	if local.Origin.URL != "/srv/origin.git" {
		t.Fatalf("url %q", local.Origin.URL)
	}
	if local.Origin.Path != "/srv/origin.git" {
		t.Fatalf("path %q", local.Origin.Path)
	}
}

func TestRecordedOriginPreservesASpellingOutsideTheCheckout(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	checkout := filepath.Join(temp, "checkout")
	snapMustDo(os.Mkdir(checkout, 0o755))
	real := filepath.Join(temp, "real")
	snapMustDo(os.Mkdir(real, 0o755))
	snapMustDo(os.Mkdir(filepath.Join(real, "origin.git"), 0o755))
	snapMustDo(os.Symlink(real, filepath.Join(temp, "link")))
	spelling := temp + "/link/../real/origin.git"
	got, err := recordedOrigin(checkout, spelling)
	if err != nil {
		t.Fatal(err)
	}
	if got != spelling {
		t.Fatalf("%q != %q", got, spelling)
	}
}

func TestRestoreAnchorsALegacyRelativeOriginAtTheFinalCheckout(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	snapshot := r.capture(CheckoutOwnershipManaged())
	// This generation predates absolute recording. The checkout does not
	// exist yet while the staging clone is restored, so resolution must be
	// anchored at the path where the clone will be published.
	legacy := "../../../origin.git"
	snapshot.Metadata.OriginURL = &legacy
	finalRoot := filepath.Join(r.temp, "a/b/final")
	staging := filepath.Join(r.temp, "stage")
	snapGit(r.temp, "init", "--quiet", staging)
	snapMust(RestoreWorkspaceSnapshotAt(fileGit{}, snapshot, staging, finalRoot))
	if got, want := snapGit(staging, "config", "--get", "remote.origin.url"), filepath.Join(r.temp, "origin.git"); got != want {
		t.Fatalf("%q != %q", got, want)
	}
	if got := snapGit(staging, "rev-parse", "HEAD"); got != snapshot.Metadata.Head.Commit {
		t.Fatalf("%q != %q", got, snapshot.Metadata.Head.Commit)
	}
}

// Resolving ".." before following a symlink inspects a different checkout.
func TestKeepDirScanPreservesParentAfterLink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	target := filepath.Join(base, "target")
	snapMustDo(os.MkdirAll(filepath.Join(target, "child"), 0o755))
	snapMustDo(os.Symlink(filepath.Join(target, "child"), filepath.Join(base, "link")))
	actual := filepath.Join(target, ".mj/keep/session")
	snapMustDo(os.MkdirAll(actual, 0o755))
	snapMustDo(os.WriteFile(filepath.Join(actual, "scratch"), []byte("data"), 0o600))
	root := base + "/link/../.mj/keep"
	keep := NewKeepInventory(nil)
	keep.Scan(core.DefaultCheckoutKey(), root, true)
	if len(keep.Dirs) != 1 || keep.Dirs[0].Path != root+"/session" || keep.Bytes != 4 {
		t.Fatalf("wrong checkout: %+v", keep)
	}
}

// Hard-won: #2476: Git refuses to record a path below a symbolic link, so the capture failed when a link had taken the place of a tracked directory.
func TestALinkReplacesATrackedDirectoryInALiveCapture(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]struct {
		target string
		// stage runs after the link is in place, and before runs first.
		before, stage func(t *testing.T, checkout string)
		status        string
	}{
		"to a directory with the same file": {target: "target", status: " D foo/bar\n D foo/deep/baz"},
		"to a directory without it":         {target: "other", status: " D foo/bar\n D foo/deep/baz"},
		"dangling":                          {target: "nowhere", status: " D foo/bar\n D foo/deep/baz"},
		"staged": {target: "target", status: "A  foo\nD  foo/bar\nD  foo/deep/baz",
			stage: func(_ *testing.T, checkout string) { snapGit(checkout, "add", "-A") }},
		"deletion staged": {target: "target", status: "D  foo/bar\nD  foo/deep/baz",
			before: func(_ *testing.T, checkout string) { snapGit(checkout, "rm", "-r", "foo") }},
		"over a staged edit": {target: "target", status: "MD foo/bar\n D foo/deep/baz",
			before: func(_ *testing.T, checkout string) {
				snapMustDo(os.WriteFile(filepath.Join(checkout, "foo/bar"), []byte("staged\n"), 0o644))
				snapGit(checkout, "add", "foo")
			}},
		"over a conflict": {target: "target", status: "MD foo/bar\n D foo/deep/baz",
			before: func(t *testing.T, checkout string) { conflictPaths(t, checkout, "foo/bar") }},
	} {
		for _, live := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/live=%v", name, live), func(t *testing.T) {
				t.Parallel()
				r := newSnapRepo(t)
				for file, content := range map[string]string{
					"foo/bar": "bar\n", "foo/deep/baz": "baz\n", "target/bar": "behind the link\n", "other/x": "x\n",
				} {
					removedTestFile(t, filepath.Join(r.checkout, file), content)
				}
				snapGit(r.checkout, "add", ".")
				snapGit(r.checkout, "commit", "-m", "files")
				snapGit(r.checkout, "push", "origin", "main")
				if change.before != nil {
					change.before(t, r.checkout)
				}
				removedTestLink(t, change.target, filepath.Join(r.checkout, "foo"))
				if change.stage != nil {
					change.stage(t, r.checkout)
				}
				restored, err := captureAndRestore(r, live, func(string) {})
				snapMustDo(err)
				// The link is untracked until it is staged, so it does not travel.
				if got := snapGit(restored, "status", "--porcelain"); got != change.status {
					t.Fatalf("restored status:\n%s\nwant:\n%s", got, change.status)
				}
				if change.stage != nil {
					requireSameEntry(t, r.checkout, restored, "foo")
				} else if _, err := os.Lstat(filepath.Join(restored, "foo")); !os.IsNotExist(err) {
					t.Fatalf("foo was restored (%v)", err)
				}
				want := checkedOut(t, restored, "target/bar", archiveReadFile(t, filepath.Join(r.checkout, "target/bar")))
				if got := string(archiveReadFile(t, filepath.Join(restored, "target/bar"))); got != want {
					t.Fatalf("restored target/bar %q, want %q", got, want)
				}
			})
		}
	}
}

// Git reports the files of a directory that a link replaced as deleted. What
// stands behind the link is not in the checkout, so a suspend leaves it alone.
func TestARepositoryBehindALinkNeedsNoConsent(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	removedTestFile(t, filepath.Join(r.checkout, "foo/bar"), "bar\n")
	snapGit(r.checkout, "add", ".")
	snapGit(r.checkout, "commit", "-m", "foo")
	outside := filepath.Join(r.temp, "outside")
	snapMustDo(os.MkdirAll(filepath.Join(outside, "bar"), 0o777))
	snapGit(filepath.Join(outside, "bar"), "init")
	removedTestLink(t, outside, filepath.Join(r.checkout, "foo"))
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged()))
	if len(inventory.Untracked) != 1 || inventory.Untracked[0].Path != "foo" || len(inventory.NestedRepositories) != 0 {
		t.Fatalf("untracked %+v, nested %+v; want only the link", inventory.Untracked, inventory.NestedRepositories)
	}
}

// Git takes a submodule whose .git link is dangling as never checked out,
// so the submodule checks must not run Git there, where it finds the
// enclosing repository instead.
func TestSubmoduleWithADanglingGitLinkIsNotCheckedOut(t *testing.T) {
	r := newSnapRepo(t)
	sub := addSubmodule(r, newSnapRepo(t))
	snapMustDo(os.Remove(filepath.Join(sub, ".git")))
	snapMustDo(os.Symlink("missing", filepath.Join(sub, ".git")))
	modules, err := inspectSnapshotSubmodules(fileGit{}, r.checkout, CheckoutKey{}, nil, true)
	if err != nil || len(modules.initialized) != 0 {
		t.Fatalf("initialized %v, error %v", modules.initialized, err)
	}
	inspection, err := InspectSubmodules(fileGit{}, r.checkout)
	if err != nil || len(inspection.Dirty) != 0 {
		t.Fatalf("dirty %v, error %v", inspection.Dirty, err)
	}
}

func TestRelinkWorktreesRefusesFIFO(t *testing.T) {
	r := newSnapRepo(t)
	live, moved := filepath.Join(r.temp, "live"), filepath.Join(r.temp, "moved")
	snapGit(r.checkout, "worktree", "add", "--detach", live)
	backlink := filepath.Join(snapGit(live, "rev-parse", "--absolute-git-dir"), "gitdir")
	snapMustDo(os.Remove(backlink))
	snapMustDo(syscall.Mkfifo(backlink, 0600))
	snapMustDo(os.Rename(live, moved))
	dot := filepath.Join(moved, ".git")
	before := string(snapMust(os.ReadFile(dot)))
	done := make(chan error, 1)
	go func() { done <- RelinkWorktrees(fileGit{}, r.checkout, live, moved, []string{""}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), backlink) {
			t.Fatalf("expected error naming %s, got %v", backlink, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked reading FIFO")
	}
	if string(snapMust(os.ReadFile(dot))) != before || snapMust(os.Lstat(backlink)).Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("changed worktree links")
	}
}

func TestRelinkWorktreesSymlinkedRegistration(t *testing.T) {
	r := newSnapRepo(t)
	live, moved := filepath.Join(r.temp, "live"), filepath.Join(r.temp, "moved")
	snapGit(r.checkout, "worktree", "add", "--detach", live)
	admin := snapGit(live, "rev-parse", "--absolute-git-dir")
	external := filepath.Join(r.temp, "external")
	snapMustDo(os.Rename(admin, external))
	snapMustDo(os.Symlink(external, admin))
	snapMustDo(os.WriteFile(filepath.Join(admin, "commondir"), []byte(filepath.Dir(filepath.Dir(admin))+"\n"), 0644))
	snapMustDo(os.Rename(live, moved))
	for _, target := range []string{admin, external} {
		snapMustDo(os.WriteFile(filepath.Join(moved, ".git"), []byte("gitdir: "+target+"\n"), 0644))
		for range 2 {
			snapMustDo(RelinkWorktrees(fileGit{}, r.checkout, live, moved, []string{""}))
			snapGit(moved, "status", "--porcelain")
		}
	}
}

func TestRelinkWorktreesThroughSymlinkedParent(t *testing.T) {
	r := newSnapRepo(t)
	alias := filepath.Join(t.TempDir(), "alias")
	snapMustDo(os.Symlink(r.temp, alias))
	live, moved := filepath.Join(alias, "live"), filepath.Join(r.temp, "moved")
	snapGit(r.checkout, "worktree", "add", "--detach", live)
	snapMustDo(os.Rename(live, moved))
	snapMustDo(RelinkWorktrees(fileGit{}, r.checkout, live, moved, []string{""}))
	snapGit(moved, "status", "--porcelain")
}

// inPlaceRestoreCase sets up one case of the in-place restore tests below in
// checkout, whose two nested worktrees, A at .mj/lanes/a on branch lane and
// B at sub/b, were captured and are registered in repository. It returns
// what to check after the restore.
func inPlaceRestoreCase(t *testing.T, repository, checkout, temp, name string) func(error) {
	t.Helper()
	a, b := filepath.Join(checkout, ".mj", "lanes", "a"), filepath.Join(checkout, "sub", "b")
	gitDirOf := func(path string) string {
		return gitLine(path, "rev-parse", "--path-format=absolute", "--git-dir")
	}
	aAdmin, bAdmin := gitDirOf(a), gitDirOf(b)
	// The registration of another worktree of the repository, with its
	// gitdir file as it was.
	kept := func(admin string) func() {
		gitdir := checkpointReadFile(t, filepath.Join(admin, "gitdir"))
		return func() {
			if got := checkpointReadFile(t, filepath.Join(admin, "gitdir")); !bytes.Equal(got, gitdir) {
				t.Fatalf("%s/gitdir = %q, want %q", admin, got, gitdir)
			}
		}
	}
	// A missing worktree at the same path below the folder outside names.
	sibling := func(outside string) (string, func()) {
		path := filepath.Join(outside, "lanes", "a")
		gitLine(repository, "worktree", "add", "--detach", path)
		admin := gitDirOf(path)
		checkpointNoError(t, os.RemoveAll(path))
		return admin, kept(admin)
	}
	commit := func(paths ...string) {
		gitLine(checkout, append([]string{"add", "--"}, paths...)...)
		gitLine(checkout, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-qm", "seed")
	}
	gitLine(checkout, "checkout", "-q", "-b", "seed")
	restored := func(err error) {
		checkpointNoError(t, err)
		gitLine(repository, "worktree", "prune")
		if got := gitLine(a, "branch", "--show-current"); got != "lane" {
			t.Fatalf("restored branch = %q", got)
		}
		gitLine(b, "rev-parse", "--git-dir")
	}
	refused := func(err error, want string) {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected an error naming %q, got %v", want, err)
		}
	}
	outside := filepath.Join(temp, "outside")
	switch name {
	case "tracked file":
		// No folder above A to look into.
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, ".mj")))
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, "sub")))
		checkpointWriteFile(t, filepath.Join(checkout, ".mj"), []byte("a file\n"))
		commit(".mj")
		return restored
	case "tracked link", "untracked link":
		// The checkout replaces the tracked link; the untracked one stays,
		// and A is not added through it.
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, ".mj")))
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, "sub")))
		_, siblingKept := sibling(outside)
		checkpointNoError(t, os.Symlink(outside, filepath.Join(checkout, ".mj")))
		if name == "tracked link" {
			commit(".mj")
			return func(err error) { siblingKept(); restored(err) }
		}
		return func(err error) { siblingKept(); refused(err, "traverses a symlink") }
	case "alias registration":
		// Another missing worktree, whose folder above is now a link to the
		// folder above A, names a different path and is not A's.
		checkpointNoError(t, os.RemoveAll(a))
		checkpointNoError(t, os.RemoveAll(b))
		alias := filepath.Join(temp, "alias")
		aliasAdmin, aliasKept := sibling(alias)
		modules := filepath.Join(aliasAdmin, "modules")
		checkpointMkdirAll(t, modules)
		checkpointNoError(t, os.RemoveAll(alias))
		checkpointNoError(t, os.Symlink(filepath.Join(checkout, ".mj"), alias))
		return func(err error) {
			aliasKept()
			if !checkpointExists(modules) {
				t.Fatalf("%s was removed", modules)
			}
			// Git itself finds that registration at A's path through the
			// link and refuses to add A there, which the restore reports.
			if err != nil && strings.Contains(err.Error(), modules) {
				t.Fatalf("refused for another worktree's submodules: %v", err)
			}
		}
	case "live behind a link":
		// A is still there, reached through a link where its folder was.
		moved := filepath.Join(temp, "moved")
		checkpointNoError(t, os.Rename(filepath.Join(checkout, ".mj"), moved))
		checkpointNoError(t, os.Symlink(moved, filepath.Join(checkout, ".mj")))
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, "sub")))
		aKept := kept(aAdmin)
		return func(err error) {
			refused(err, "traverses a symlink")
			aKept()
			gitLine(filepath.Join(moved, "lanes", "a"), "rev-parse", "--git-dir")
		}
	case "tracked link loop":
		// A link to itself above A reaches nothing, and the checkout
		// replaces it.
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, ".mj")))
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, "sub")))
		checkpointNoError(t, os.Symlink(".mj", filepath.Join(checkout, ".mj")))
		commit(".mj")
		return restored
	case "foreign file behind a tracked link", "foreign folder behind a tracked link":
		// The link leads to another repository's checkout at A's path: a
		// .git is there, but not A's, so A's registration is stale.
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, ".mj")))
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, "sub")))
		foreign := filepath.Join(outside, "lanes", "a")
		if name == "foreign folder behind a tracked link" {
			checkpointMkdirAll(t, foreign)
			gitLine(foreign, "init", "-q")
		} else {
			other := filepath.Join(temp, "other")
			checkpointMkdirAll(t, other)
			gitLine(other, "init", "-q")
			gitLine(other, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "other")
			gitLine(other, "worktree", "add", "-q", "--detach", foreign)
		}
		checkpointNoError(t, os.Symlink(outside, filepath.Join(checkout, ".mj")))
		commit(".mj")
		return func(err error) {
			restored(err)
			if got := registrationsAt(t, checkout, a); len(got) != 1 {
				t.Fatalf("registrations at %s = %q", a, got)
			}
			gitLine(foreign, "rev-parse", "--git-dir")
		}
	case "live behind a tracked link", "relative live behind a tracked link":
		// A is still there, reached only through a tracked link that the
		// checkout replaces: its registration stays, and A is not added
		// again beside it.
		moved := filepath.Join(temp, "moved")
		checkpointNoError(t, os.Rename(filepath.Join(checkout, ".mj"), moved))
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, "sub")))
		if name == "relative live behind a tracked link" {
			// Relative to where A now is, as the system resolves it.
			from := checkpointMust(filepath.EvalSymlinks(filepath.Join(moved, "lanes", "a")))(t)
			to := checkpointMust(filepath.EvalSymlinks(aAdmin))(t)
			pointer := checkpointMust(filepath.Rel(from, to))(t)
			checkpointWriteFile(t, filepath.Join(from, ".git"), []byte("gitdir: "+pointer+"\n"))
		}
		checkpointNoError(t, os.Symlink(moved, filepath.Join(checkout, ".mj")))
		commit(".mj")
		aKept := kept(aAdmin)
		return func(err error) {
			refused(err, "is still registered")
			aKept()
			gitLine(filepath.Join(moved, "lanes", "a"), "rev-parse", "--git-dir")
		}
	case "submodules below a tracked link":
		// B's registration holds submodule repositories: the restore refuses
		// before it changes anything, A's registration and the checkout's
		// HEAD included.
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, ".mj")))
		checkpointNoError(t, os.RemoveAll(filepath.Join(checkout, "sub")))
		modules := filepath.Join(bAdmin, "modules")
		checkpointMkdirAll(t, modules)
		checkpointMkdirAll(t, outside)
		checkpointNoError(t, os.Symlink(outside, filepath.Join(checkout, "sub")))
		commit("sub")
		aKept := kept(aAdmin)
		return func(err error) {
			refused(err, modules)
			aKept()
			if got := gitLine(checkout, "symbolic-ref", "HEAD"); got != "refs/heads/seed" {
				t.Fatalf("HEAD = %s after the refusal", got)
			}
		}
	}
	t.Fatalf("unknown case %s", name)
	return nil
}

var inPlaceRestoreCases = []string{
	"tracked file", "tracked link", "tracked link loop", "untracked link", "alias registration", "live behind a link",
	"foreign file behind a tracked link", "foreign folder behind a tracked link",
	"live behind a tracked link", "relative live behind a tracked link", "submodules below a tracked link",
}

// The stale registrations are removed before the checkout is restored, when
// what stands above a nested worktree's path may still be what the checkout
// replaces. They are matched by the path their gitdir file names, as Git
// matches a duplicate, and never through a link, so a link cannot make
// another worktree's registration match, and a refusal comes before any
// change (#3264).
func TestAnInPlaceLegacyRestoreReplacesStaleRegistrationsBelowWhatTheCheckoutReplaces(t *testing.T) {
	t.Parallel()
	for _, name := range inPlaceRestoreCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			temp := t.TempDir()
			spec, _ := checkpointFixture(t, temp)
			repo := filepath.Join(spec.WorkspaceRoot, "app")
			gitLine(repo, "worktree", "add", "-b", "lane", filepath.Join(repo, ".mj", "lanes", "a"))
			gitLine(repo, "worktree", "add", "--detach", filepath.Join(repo, "sub", "b"))
			snapshot := checkpointMust(CollectGitSnapshot(SystemGit{}, repo, &GitCollectionSpec{
				ID: "repo", RelativeDestination: "app", History: GitHistoryModeNoBundle{},
			}))(t)
			if len(snapshot.LinkedWorktrees) != 2 {
				t.Fatalf("captured worktrees = %d", len(snapshot.LinkedWorktrees))
			}
			check := inPlaceRestoreCase(t, repo, repo, temp, name)
			check(RestoreGitSnapshot(SystemGit{}, repo, &snapshot))
		})
	}
}

// TestAnInPlaceLegacyRestoreReplacesStaleRegistrationsBelowWhatTheCheckoutReplaces
// for an origin-delta snapshot.
func TestAnInPlaceSnapshotRestoreReplacesStaleRegistrationsBelowWhatTheCheckoutReplaces(t *testing.T) {
	t.Parallel()
	for _, name := range inPlaceRestoreCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			root := filepath.Join(r.temp, "root")
			snapGit(r.checkout, "worktree", "add", "-b", "managed", root)
			snapGit(root, "worktree", "add", "-b", "lane", filepath.Join(root, ".mj", "lanes", "a"))
			snapGit(root, "worktree", "add", "--detach", filepath.Join(root, "sub", "b"))
			snapshot := snapMust(CaptureWorkspaceSnapshot(fileGit{}, root, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil))
			if len(snapshot.Metadata.Worktrees) != 2 {
				t.Fatalf("captured worktrees = %d", len(snapshot.Metadata.Worktrees))
			}
			check := inPlaceRestoreCase(t, r.checkout, root, r.temp, name)
			_, err := RestoreWorkspaceSnapshot(fileGit{}, snapshot, root)
			check(err)
		})
	}
}

func TestCheckpointTransportUploadPack(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"configured", "explicit", "accepted"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			other := filepath.Join(r.temp, "other.git")
			snapGit(r.temp, "clone", "--bare", r.origin, other)
			// Only the selected remote has this tip, forcing an object fetch.
			tip := snapGit(r.origin, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "upstream")
			snapGit(r.origin, "update-ref", "refs/heads/main", tip)

			log := logOriginUploadPack(r)
			input := RawSnapshotInput("workspace", r.checkout, nil, nil, filepath.Join(r.temp, "snapshot.pack"))
			if source != "configured" {
				snapGit(r.checkout, "remote", "set-url", "origin", other)
				if source == "explicit" {
					input.Exclusions = ExclusionSource{Kind: ExclusionSourceRemote, Remote: r.origin}
				} else {
					input.OriginOverride = &r.origin
				}
			}
			inventory := snapMust(repositoryInventory(fileGit{}, input, source == "accepted"))
			var want string
			if source == "configured" {
				snapGit(r.checkout, "remote", "set-url", "origin", other)
				snapGit(r.checkout, "config", "remote.origin.uploadpack", "false")
				want = strings.Repeat(r.origin+"\n", 2) // ls-remote and fetch
			}
			var packs []string
			snapMust(capturePreparedWorkspace(fileGit{}, input, anyConsent(), nil, repositoryKey(input.ID), &packs, inventory))
			if got := string(snapMust(os.ReadFile(log))); got != want {
				t.Errorf("origin upload-pack calls %q, want %q", got, want)
			}
			snapGit(r.checkout, "cat-file", "-e", tip)
		})
	}
}

func logOriginUploadPack(r *snapRepo) string {
	wrapper := filepath.Join(r.temp, "upload pack")
	log := wrapper + ".log"
	snapMustDo(os.WriteFile(log, nil, 0o600))
	snapMustDo(os.WriteFile(wrapper, []byte(`echo "$1" >> "$0.log"
exec git-upload-pack "$@"
`), 0o600))
	snapGit(r.checkout, "config", "remote.origin.uploadpack", "sh "+core.PosixQuote(wrapper))
	return log
}

func TestLiveCaptureRedirectedAcceptedOrigin(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	log := logOriginUploadPack(r)
	redirected := filepath.Join(r.temp, "redirected.git")
	snapGit(r.temp, "init", "--bare", redirected)

	snapGit(r.checkout, "remote", "set-url", "origin", "alias:repo.git")
	snapGit(r.checkout, "config", "url."+r.origin+".insteadOf", "alias:repo.git")
	snapGit(r.checkout, "config", "url."+redirected+".insteadOf", r.origin)

	accepted := r.origin
	snapshot, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout,
		filepath.Join(r.temp, "accepted.pack"), &accepted, nil, nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot.Metadata.OriginURL; got == nil || *got != accepted {
		t.Errorf("recorded origin = %v, want %q", got, accepted)
	}
	if got := string(snapMust(os.ReadFile(log))); got != "" {
		t.Errorf("origin upload-pack calls %q, want none", got)
	}

	fresh := filepath.Join(r.temp, "fresh")
	snapGit(r.temp, "init", "--initial-branch=main", fresh)
	snapGit(fresh, "config", "url."+redirected+".insteadOf", accepted)
	checkFreshRestore(t, r, snapshot, fresh)
}

func checkFreshRestore(t *testing.T, r *snapRepo, snapshot WorkspaceSnapshot, fresh string) {
	t.Helper()
	if _, err := RestoreWorkspaceSnapshot(fileGit{}, snapshot, fresh); err != nil {
		t.Fatalf("restore into fresh repository: %v", err)
	}
	if got, want := snapGit(fresh, "rev-parse", "HEAD"), snapGit(r.checkout, "rev-parse", "HEAD"); got != want {
		t.Errorf("restored HEAD = %s, want checkout HEAD %s", got, want)
	}
}

func configurePrivateOrigin(r *snapRepo, url, rules string) {
	snapGit(r.checkout, "config", "--unset", "remote.origin.url")
	config := filepath.Join(r.temp, "private.config")
	data := fmt.Sprintf("[remote \"origin\"]\nurl = %s\n%s", url, rules)
	snapMustDo(os.WriteFile(config, []byte(data), 0o600))
	snapGit(r.checkout, "config", "include.path", config)
}

func TestLiveCaptureCredentialedRewrite(t *testing.T) {
	t.Parallel()
	for _, preferOverride := range []bool{true, false} {
		t.Run(fmt.Sprintf("preferOverride=%t", preferOverride), func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			log := logOriginUploadPack(r)
			redirected := filepath.Join(r.temp, "redirected.git")
			snapGit(r.temp, "init", "--bare", redirected)
			accepted := "http://127.0.0.1:1/repo.git"
			const configured = "http://token:secret@127.0.0.1:1/repo.git"
			configurePrivateOrigin(r, configured, fmt.Sprintf("[url %q]\ninsteadOf = %s\n", r.origin, configured))
			snapGit(r.checkout, "config", "url."+redirected+".insteadOf", accepted)

			var override *string
			wantOrigin, wantCalls := r.origin, r.origin+"\n"
			if preferOverride {
				override = &accepted
				wantOrigin, wantCalls = accepted, ""
			}
			snapshot, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout,
				filepath.Join(r.temp, "accepted.pack"), override, nil, nil, preferOverride, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := snapshot.Metadata.OriginURL; got == nil || *got != wantOrigin {
				t.Errorf("expected recorded origin %q", wantOrigin)
			}
			if got := string(snapMust(os.ReadFile(log))); got != wantCalls {
				t.Errorf("origin upload-pack calls %q, want %q", got, wantCalls)
			}

			fresh := filepath.Join(r.temp, "fresh")
			snapGit(r.temp, "init", "--initial-branch=main", fresh)
			snapGit(fresh, "config", "url."+redirected+".insteadOf", accepted)
			checkFreshRestore(t, r, snapshot, fresh)
		})
	}
}

func configureLocalSSH(r *snapRepo, repo string) {
	host, upload := "token@example.invalid", "git-upload-pack"
	if repo == r.checkout {
		host = "token:secret@example.invalid"
		upload = snapGit(repo, "config", "remote.origin.uploadpack")
	}
	wrapper := filepath.Join(repo, ".git", "ssh")
	script := fmt.Sprintf(`set -eu
test "$1" = %s
test "$2" = %s
exec %s %s
`, core.PosixQuote(host), core.PosixQuote(upload+" '/repo.git'"), upload, core.PosixQuote(r.origin))
	snapMustDo(os.WriteFile(wrapper, []byte(script), 0o600))
	snapGit(repo, "config", "ssh.variant", "simple")
	snapGit(repo, "config", "core.sshCommand", "sh "+core.PosixQuote(wrapper))
}

func TestLiveCaptureAcceptedTransport(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"matching", "credentials", "alias", "repointed", "relative collision"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			log := logOriginUploadPack(r)
			accepted := r.origin
			want := r.origin + "\n"
			switch source {
			case "credentials":
				accepted = "ssh://token@example.invalid/repo.git"
				configurePrivateOrigin(r, "ssh://token:secret@example.invalid/repo.git", "")
				configureLocalSSH(r, r.checkout)
			case "alias":
				snapGit(r.checkout, "remote", "set-url", "origin", "mirror:repo.git")
				snapGit(r.checkout, "config", "url."+r.origin+".insteadOf", "mirror:repo.git")
			case "repointed":
				snapGit(r.checkout, "remote", "set-url", "origin", filepath.Join(r.temp, "other.git"))
				want = ""
			case "relative collision":
				configureCollidingRelativeOrigin(t, r)
				want = ""
			}
			snapshot, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "accepted.pack"),
				&accepted, nil, nil, true, false)
			if got := string(snapMust(os.ReadFile(log))); got != want {
				t.Errorf("origin upload-pack calls %q, want %q", got, want)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := snapshot.Metadata.OriginURL; got == nil || *got != accepted {
				t.Errorf("expected recorded origin %q", accepted)
			}
			if source == "credentials" {
				fresh := filepath.Join(r.temp, "fresh")
				snapGit(r.temp, "init", "--initial-branch=main", fresh)
				configureLocalSSH(r, fresh)
				checkFreshRestore(t, r, snapshot, fresh)
			}
		})
	}
}

func TestManagedCapturesWithReadOnlySubmoduleGitDirectory(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	r := newSnapRepo(t)
	sub := addSubmodule(r, newSnapRepo(t))
	want := []SnapshotSubmodule{{Path: "sub", Commit: snapGit(sub, "rev-parse", "HEAD")}}
	dir := filepath.Join(r.checkout, ".git", "modules", "sub")
	t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
	snapMustDo(os.Chmod(dir, 0555))
	check := func(t *testing.T, s WorkspaceSnapshot, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if s.Metadata.HasUncommittedState || !slices.Equal(s.Metadata.InitializedSubmodules, want) {
			t.Fatalf("dirty=%t modules=%v, want clean with %v", s.Metadata.HasUncommittedState, s.Metadata.InitializedSubmodules, want)
		}
	}
	t.Run("live", func(t *testing.T) {
		s, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
		check(t, s, err)
	})
	t.Run("prepared", func(t *testing.T) {
		s, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "pack"), CaptureConsent{}, nil)
		check(t, s, err)
	})
}

// Windows can prevent Git from replacing an open index.
func TestCaptureHeadIndexRaceReplacement(t *testing.T) {
	t.Parallel()
	testCaptureHeadIndexRace(t, "replace index")
}
