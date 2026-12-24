//go:build unix

// Port of the Unix-only tests in mj-checkpoint/src/snapshot.rs.

package checkpoint

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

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

// untrackedItems is every untracked path and nested repository of the
// inventory as the items a person's consent names.
func untrackedItems(inventory *WorkspaceInventory) []UntrackedItem {
	var items []UntrackedItem
	for _, item := range inventory.Untracked {
		items = append(items, core.UntrackedItem{Kind: core.UntrackedItemPath, Checkout: item.Checkout, Path: item.Path})
	}
	for _, item := range inventory.NestedRepositories {
		items = append(items, core.UntrackedItem{Kind: core.UntrackedItemNestedRepository, Checkout: item.Checkout, Path: item.Path})
	}
	return items
}

// Hard-won: #1765: unreadable untracked files must be discardable with explicit consent.
func TestUntrackedUnreadableFileAcceptsShownConsent(t *testing.T) {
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
		items := untrackedItems(&inventory)
		if len(items) == 0 {
			t.Fatal("no untracked items")
		}
		capture := func(untracked UntrackedConsent) error {
			_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
				filepath.Join(root.temp, "unreadable-pack"),
				CaptureConsent{Untracked: untracked, Operations: OperationConsent{Kind: core.ConsentNone}}, nil)
			return err
		}
		if _, ok := refusedAs[SnapshotRefusedUntracked](capture(UntrackedConsent{})); !ok {
			t.Fatal("accepted without consent")
		}
		snapMustDo(capture(UntrackedConsent{Kind: core.ConsentShown, Shown: items}))
		snapMustDo(capture(UntrackedConsent{Kind: core.ConsentAny}))
		snapMustDo(os.Chmod(path, 0o600))
	}
}

func TestUntrackedNestedRepositoryUnreadableDirectoryAcceptsShownConsent(t *testing.T) {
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
		items := untrackedItems(&inventory)
		if len(items) == 0 {
			t.Fatal("no untracked items")
		}
		capture := func(untracked UntrackedConsent) error {
			_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
				filepath.Join(root.temp, "unreadable-dir-pack"),
				CaptureConsent{Untracked: untracked, Operations: OperationConsent{Kind: core.ConsentNone}}, nil)
			return err
		}
		if _, ok := refusedAs[SnapshotRefusedUntracked](capture(UntrackedConsent{})); !ok {
			t.Fatal("accepted without consent")
		}
		snapMustDo(capture(UntrackedConsent{Kind: core.ConsentShown, Shown: items}))
		snapMustDo(capture(UntrackedConsent{Kind: core.ConsentAny}))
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
		}
		if _, ok := refusedAs[SnapshotRefusedUntracked](CheckKeepDirConsent(checkout, keepDir, UntrackedConsent{}, nil)); !ok {
			t.Fatal("accepted without consent")
		}
	}
}

func TestUntrackedSymlinkTargetChangePreservesShownDiscardConsent(t *testing.T) {
	t.Parallel()
	root := newSnapRepo(t)
	path := filepath.Join(root.checkout, "link")
	snapMustDo(os.Symlink("first", path))
	inventory := snapMust(WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()))
	item := inventory.Untracked[0]
	consent := CaptureConsent{
		Untracked: UntrackedConsent{Kind: core.ConsentShown, Shown: []UntrackedItem{{
			Kind: core.UntrackedItemPath, Checkout: item.Checkout, Path: item.Path,
		}}},
		Operations: OperationConsent{Kind: core.ConsentNone},
	}
	snapMustDo(os.Remove(path))
	snapMustDo(os.Symlink("other", path))
	_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(),
		filepath.Join(root.temp, "symlink-pack"), consent, nil)
	snapMustDo(err)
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

// Consent travels as JSON, which cannot carry these names as they are.
func TestShownPathsStayDistinctWhenNamesAreNotUTF8(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the file system may refuse names that are not UTF-8")
	}
	root := newSnapRepo(t)
	shown := filepath.Join(root.checkout, "n-\xff")
	snapMustDo(os.WriteFile(shown, []byte("scratch"), 0o600))
	spec := core.WorkerSuspendPreflightSpec{SessionID: "s", Repositories: []core.WorkerPreflightRepo{{ID: "workspace", Path: root.checkout}}}
	result := snapMust(SuspendPreflight(&spec, fileGit{}))
	preflight := core.SuspendPreflight{Untracked: result.Untracked}
	consent := preflight.ShownConsent()
	encoded := snapMust(json.Marshal(consent.CaptureConsent()))
	var received CaptureConsent
	snapMustDo(json.Unmarshal(encoded, &received))
	capture := func() error {
		_, err := CaptureWorkspaceSnapshot(fileGit{}, root.checkout, CheckoutOwnershipManaged(), filepath.Join(root.temp, "snapshot"), received, nil)
		return err
	}
	snapMustDo(capture())
	for _, name := range []string{"n-\xfe", "n-\uFFFD", `"n-\xFF"`} {
		other := filepath.Join(root.checkout, name)
		snapMustDo(os.Rename(shown, other))
		if _, ok := refusedAs[SnapshotRefusedUntracked](capture()); !ok {
			t.Fatalf("consent for n-\\xff also covered %q", name)
		}
		snapMustDo(os.Rename(other, shown))
	}
}
