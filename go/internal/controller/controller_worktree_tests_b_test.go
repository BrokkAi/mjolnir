// The tests of mj-controller/src/controller/worktree/tests.rs lines 1483-2117
// and 3241-3806.

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// checkoutPositionExecutor answers the two Git reads that locate a checkout,
// and nothing else.
func checkoutPositionExecutor(headCommit string, branch *string) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		var stdout string
		switch {
		case slices.Contains(command.Args, "rev-parse"):
			stdout = headCommit
		case slices.Contains(command.Args, "symbolic-ref"):
			if branch == nil {
				return core.CommandOutput{Status: 1}, nil
			}
			stdout = *branch
		default:
			panic(fmt.Sprintf("unexpected command %v", command.Args))
		}
		return core.CommandOutput{Status: 0, Stdout: []byte(stdout + "\n"), Stderr: []byte{}}, nil
	}}
}

func recordedRepository(headCommit string, branch *string) *core.RepositoryMetadata {
	return &core.RepositoryMetadata{
		OriginDelta:            nil,
		ReviewBaselineRef:      nil,
		ReviewRefsMetadataOnly: false,
		SavedRefs:              nil,
		StashStack:             nil,
		GitOperation:           nil,
		PushURLs:               nil,
		RemoteWorkspace:        false,
		PlainDirectory:         false,
		ID:                     "project",
		RelativeDestination:    "project",
		CheckoutSubdirectory:   nil,
		Origin:                 "mj-local:project",
		BaseCommit:             "",
		HeadCommit:             headCommit,
		Branch:                 branch,
	}
}

// A raw checkout can advance while stopped; that stale position must be reported on resume.
func TestARawCheckoutThatMovedWhileStoppedGetsAConversationLine(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	directory := *session.ProjectDirectory
	executor := checkoutPositionExecutor(strings.Repeat("b", 40), ctlStr("refs/heads/mj/0123456789abcdef0123456789abcdef"))

	live, err := rawCheckoutPosition(&session, &config, directory, executor)
	requireNoError(t, err)
	notice, ok := rawCheckoutDivergenceNotice(directory, recordedRepository(strings.Repeat("a", 40), ctlStr("main")), &live)
	if !ok {
		t.Fatal("a moved checkout is reported")
	}

	if !strings.Contains(notice.English(), directory) {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice.English(), "aaaaaaaaaaaa (main)") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice.English(), "bbbbbbbbbbbb (mj/0123456789abcdef0123456789abcdef)") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice.English(), "while this session was stopped") {
		t.Fatalf("%s", notice)
	}
}

func TestARawCheckoutThatStayedPutGetsNoConversationLine(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	directory := *session.ProjectDirectory
	executor := checkoutPositionExecutor(strings.Repeat("a", 40), ctlStr("refs/heads/main"))

	live, err := rawCheckoutPosition(&session, &config, directory, executor)
	requireNoError(t, err)

	if notice, ok := rawCheckoutDivergenceNotice(directory, recordedRepository(strings.Repeat("a", 40), ctlStr("main")), &live); ok {
		t.Fatalf("a checkout that stayed put was reported: %q", notice)
	}

	unborn := checkoutPosition{branch: ctlStr("pages")}
	if notice, ok := rawCheckoutDivergenceNotice(directory, recordedRepository("", ctlStr("pages")), &unborn); ok {
		t.Fatalf("a checkout that stayed on a branch with no commit was reported: %q", notice)
	}
}

// Older origin deltas stored the full ref in Branch and newer ones the short
// name. Both must agree with the checkout.
func TestARawCheckoutComparesBranchNamesForOriginDeltaCheckpoints(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	store.TestGit(checkout, []string{"switch", "-c", "feature/export"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested/file.txt"), []byte("session commit\n"), 0o666))
	store.TestGit(checkout, []string{"commit", "-am", "session commit"})
	store.TestGit(checkout, []string{"tag", "feature/export"})
	source, err := core.ResolveLocalRepository(checkout, core.ProcessExecutor{})
	requireNoError(t, err)
	git := executorGitLocal(&FixtureRemoteExecutor{remote: remote})
	captured, err := captureLegacyRawCheckoutSnapshot(checkout, "project", &source.Network, "project", &git)
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, captured.cleanup()) })
	metadata := captured.repository.Metadata
	if metadata.OriginDelta == nil || stringOrEmpty(metadata.Branch) != "feature/export" {
		t.Fatalf("captured branch = %q, want an origin delta on feature/export", stringOrEmpty(metadata.Branch))
	}
	session := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	read := func(metadata core.RepositoryMetadata, branch string) *core.RepositoryMetadata {
		t.Helper()
		metadata.Branch = &branch
		data, err := json.Marshal(&metadata)
		requireNoError(t, err)
		var decoded core.RepositoryMetadata
		requireNoError(t, json.Unmarshal(data, &decoded))
		return &decoded
	}
	live, err := readCheckoutPosition(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}, checkout)
	requireNoError(t, err)

	for _, stored := range []string{"refs/heads/feature/export", "feature/export"} {
		recorded := read(metadata, stored)
		if stringOrEmpty(recorded.Branch) != "feature/export" || recorded.OriginDelta.Head.Name != "refs/heads/feature/export" {
			t.Fatalf("stored %q read as branch %q on %q", stored, stringOrEmpty(recorded.Branch), recorded.OriginDelta.Head.Name)
		}
		if scratch := scratchWorktree(&session, t.TempDir(), checkout, recorded); scratch.Branch != "feature/export" {
			t.Errorf("stored %q: export scratch branch = %q", stored, scratch.Branch)
		}
		if notice, ok := rawCheckoutDivergenceNotice(*session.ProjectDirectory, recorded, &live); ok {
			t.Errorf("stored %q: unchanged checkout reported: %s", stored, notice.English())
		}
		moved := checkoutPosition{headCommit: live.headCommit, branch: ctlStr("other")}
		if notice, ok := rawCheckoutDivergenceNotice(*session.ProjectDirectory, recorded, &moved); !ok || !strings.Contains(notice.English(), "(feature/export) to "+live.headCommit[:12]+" (other)") {
			t.Errorf("stored %q: branch change: %q", stored, notice.English())
		}
	}

	// Without a delta, refs/heads/ can be part of the branch name itself.
	legacy := read(*recordedRepository(live.headCommit, nil), "refs/heads/main")
	if notice, ok := rawCheckoutDivergenceNotice(*session.ProjectDirectory, legacy, &live); !ok || !strings.Contains(notice.English(), "(refs/heads/main)") {
		t.Fatalf("legacy branch name lost: %s", notice.English())
	}
}

func TestACheckpointWithoutRecordedGitIdentityReportsNothing(t *testing.T) {
	live := checkoutPosition{
		headCommit: strings.Repeat("b", 40),
		branch:     nil,
	}

	if notice, ok := rawCheckoutDivergenceNotice("/home/dev/project", nil, &live); ok {
		t.Fatalf("no recorded repository was reported: %q", notice)
	}
	if notice, ok := rawCheckoutDivergenceNotice("/home/dev/project", recordedRepository("", nil), &live); ok {
		t.Fatalf("a recorded repository without a head was reported: %q", notice)
	}
}

func TestADetachedCheckoutIsNamedAsDetached(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	directory := *session.ProjectDirectory
	executor := checkoutPositionExecutor(strings.Repeat("c", 40), nil)

	live, err := rawCheckoutPosition(&session, &config, directory, executor)
	requireNoError(t, err)
	notice, ok := rawCheckoutDivergenceNotice(directory, recordedRepository(strings.Repeat("a", 40), ctlStr("main")), &live)
	if !ok {
		t.Fatal("a moved checkout is reported")
	}

	if !strings.Contains(notice.English(), "cccccccccccc (detached)") {
		t.Fatalf("%s", notice)
	}
}

func TestAGithubProjectCannotBecomeACheckout(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.BundleID = "project"
	bundle := store.LocalBundle("/home/dev/project")
	bundle.Repositories[0].Local = nil
	bundle.Repositories[0].Github = ctlStr("example/project")
	config.Bundles["project"] = bundle

	_, err := client.ResumeCompatibility(&session, &config, "local-bare")
	if err == nil {
		t.Fatal("a GitHub project became a checkout")
	}
	reason := err.Error()

	if !strings.Contains(reason, "came from GitHub") {
		t.Fatalf("%s", reason)
	}
	if !strings.Contains(reason, "resume it on a container, SSH, or EC2 target") {
		t.Fatalf("%s", reason)
	}
}

func TestAMultiRepositoryProjectCannotBecomeACheckout(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.BundleID = "project"
	bundle := store.LocalBundle("/home/dev/project")
	bundle.Repositories = append(bundle.Repositories, core.ProjectRepository{
		ID:           "tools",
		Github:       nil,
		Local:        ctlStr("/home/dev/tools"),
		Destination:  "tools",
		GitRef:       nil,
		MbxNamespace: nil,
	})
	config.Bundles["project"] = bundle

	_, err := client.ResumeCompatibility(&session, &config, "local-bare")
	if err == nil {
		t.Fatal("a multi-repository project became a checkout")
	}
	reason := err.Error()

	if !strings.Contains(reason, "2 repositories") {
		t.Fatalf("%s", reason)
	}
	if !strings.Contains(reason, "one checkout") {
		t.Fatalf("%s", reason)
	}
}

func TestBundleSessionsRefuseALocalBareTargetWithAReason(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")

	_, err := client.ResumeCompatibility(&session, &config, "local-bare")
	if err == nil {
		t.Fatal("a bundle session resumed on a local bare target")
	}
	reason := err.Error()

	if !strings.Contains(reason, "created from a project bundle") {
		t.Fatalf("%s", reason)
	}
	if !strings.Contains(reason, "resume it on a container, SSH, or EC2 target") {
		t.Fatalf("%s", reason)
	}
}

func TestManagedRawSessionsRefuseABareTargetOnAnotherHost(t *testing.T) {
	config := ResumeCompatibilityConfig()

	local := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	_, err := client.ResumeCompatibility(&local, &config, "ssh-bare")
	if err == nil {
		t.Fatal("a local managed raw session resumed on an SSH bare target")
	}
	if reason := err.Error(); !strings.Contains(reason, "this machine") {
		t.Fatalf("%s", reason)
	}

	remote := ManagedRawSession(SSHWorktreeTarget())
	_, err = client.ResumeCompatibility(&remote, &config, "local-bare")
	if err == nil {
		t.Fatal("an SSH managed raw session resumed on a local bare target")
	}
	if reason := err.Error(); !strings.Contains(reason, "dev@builder") {
		t.Fatalf("%s", reason)
	}
}

func TestACheckoutWithoutANetworkRemoteCannotBePlannedForATarget(t *testing.T) {
	repository := CommittedRepository(t)
	session := RawSessionOn("local-bare", repository)

	_, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	if err == nil {
		t.Fatal("a checkout without a network remote was planned")
	}

	detail := err.Error()
	if !strings.Contains(detail, "has no network source") {
		t.Fatalf("%s", detail)
	}
	if !strings.Contains(detail, "git remote add origin") {
		t.Fatalf("%s", detail)
	}
	if !strings.Contains(detail, "bare target") {
		t.Fatalf("%s", detail)
	}
}

func TestPlanningAConversionRecordsTheCheckoutsNetworkRemote(t *testing.T) {
	checkout, _, _ := CheckoutWithNetworkRemote(t)
	session := RawSessionOn("local-bare", checkout)

	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	if conversion.source.Network.FetchURL != FixtureFetchURL {
		t.Fatalf("fetch URL = %q, want %q", conversion.source.Network.FetchURL, FixtureFetchURL)
	}
	if !slices.Equal(conversion.source.Network.PushURLs, []string{FixtureFetchURL}) {
		t.Fatalf("push URLs = %v, want [%s]", conversion.source.Network.PushURLs, FixtureFetchURL)
	}
	canonical, err := core.EvalSymlinks(checkout)
	requireNoError(t, err)
	// Rust compares the two paths component by component.
	if !core.HostPathEqual(conversion.checkout, canonical) {
		t.Fatalf("checkout = %q, want %q", conversion.checkout, canonical)
	}
	if conversion.retire != nil {
		t.Fatalf("retire = %+v, want none", conversion.retire)
	}
}

func TestARawCheckoutSnapshotRestoresIntoAFreshCloneOfItsRemote(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	// The pushed base: a session commit on top of it has to travel in the
	// snapshot, and its prerequisite has to stay on the remote.
	_ = store.TestGit(checkout, []string{"rev-parse", "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested/file.txt"), []byte("session commit\n"), 0o666))
	store.TestGit(checkout, []string{"commit", "-am", "session commit"})
	head := store.TestGit(checkout, []string{"rev-parse", "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "staged.txt"), []byte("staged\n"), 0o666))
	store.TestGit(checkout, []string{"add", "staged.txt"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested/file.txt"), []byte("unstaged\n"), 0o666))
	// Larger than a pipe buffer, so a truncated untracked capture cannot
	// pass on a toy fixture.
	untracked := strings.Repeat("u", 100*1024)
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "untracked.txt"), []byte(untracked), 0o666))
	source, err := core.ResolveLocalRepository(checkout, core.ProcessExecutor{})
	requireNoError(t, err)

	captured, err := captureLegacyRawCheckoutSnapshot(checkout, "project", &source.Network, "project", checkpoint.SystemGit{})
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, captured.cleanup()) })

	if captured.repository.Metadata.Origin != FixtureFetchURL {
		t.Fatalf("origin = %q, want %q", captured.repository.Metadata.Origin, FixtureFetchURL)
	}
	if captured.repository.Metadata.HeadCommit != head {
		t.Fatalf("head commit = %q, want %q", captured.repository.Metadata.HeadCommit, head)
	}
	if branch := captured.repository.Metadata.Branch; branch == nil {
		t.Fatal("missing branch")
	} else if *branch != "master" {
		t.Errorf("branch = %q, want master", *branch)
	}
	if !slices.Equal(captured.untrackedPaths, []string{"untracked.txt"}) {
		t.Fatalf("untracked paths = %v, want [untracked.txt]", captured.untrackedPaths)
	}
	if info, err := os.Stat(filepath.Join(checkout, "untracked.txt")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("raw checkout must remain untouched")
	}

	// A fresh clone of the remote is what the container really gets.
	freshParent := t.TempDir()
	fresh := filepath.Join(freshParent, "workspace")
	store.TestGit(freshParent, []string{"clone", remote, fresh})
	originDelta := captured.repository.Metadata.OriginDelta
	if originDelta == nil {
		t.Fatal("the captured snapshot has no origin delta")
	}
	if originDelta.Head.Name != "refs/heads/master" {
		t.Fatalf("delta head = %q, want refs/heads/master", originDelta.Head.Name)
	}
	wsSnapshot := checkpoint.WorkspaceSnapshot{
		Metadata: *originDelta,
		Pack:     captured.repository.OriginDeltaPack,
	}
	_, err = checkpoint.RestoreWorkspaceSnapshot(checkpoint.SystemGit{}, wsSnapshot, fresh)
	requireNoError(t, err)

	if got := store.TestGit(fresh, []string{"rev-parse", "HEAD"}); got != head {
		t.Fatalf("restored head = %q, want %q", got, head)
	}
	if got := store.TestGit(fresh, []string{"branch", "--show-current"}); got != "master" {
		t.Fatalf("restored branch = %q, want master", got)
	}
	if got := store.TestGit(fresh, []string{"diff", "--cached", "--name-only"}); got != "staged.txt" {
		t.Fatalf("staged files = %q, want staged.txt", got)
	}
	if got := store.TestGit(fresh, []string{"diff", "--name-only"}); got != "nested/file.txt" {
		t.Fatalf("unstaged files = %q, want nested/file.txt", got)
	}
	content, err := os.ReadFile(filepath.Join(fresh, "nested/file.txt"))
	requireNoError(t, err)
	if string(content) != "unstaged\n" {
		t.Fatalf("restored file = %q, want unstaged", content)
	}
	if _, err := os.Lstat(filepath.Join(fresh, "untracked.txt")); err == nil {
		t.Fatal("untracked files are omitted from the workspace and left in the raw checkout")
	}
	content, err = os.ReadFile(filepath.Join(checkout, "untracked.txt"))
	requireNoError(t, err)
	if string(content) != untracked {
		t.Fatal("the raw checkout's untracked file changed")
	}
}

func TestConversionPreviewNamesTheRepositoryWithAnEmptyRemote(t *testing.T) {
	checkout, _, _ := CheckoutWithNetworkRemote(t)
	empty := t.TempDir()
	store.TestGit(empty, []string{"init", "--bare"})
	session := RawSessionOn("local-bare", checkout)
	executor := &FixtureRemoteExecutor{remote: empty}
	conversion, err := planRawToWorkspace(&session, executor)
	requireNoError(t, err)
	_, err = rawConversionPreview(&session, &conversion, executor)
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(refusal.Message(), core.RustDebugString(conversion.repositoryID)) || strings.Contains(refusal.Message(), FixtureFetchURL) {
		t.Fatalf("expected a refusal naming only the repository, got %v", err)
	}
	if !strings.Contains(alternateErrorText(err), "symbolic HEAD") {
		t.Errorf("lost the private HEAD diagnostic: %v", err)
	}
}

func TestAConversionPreviewCountsUnpushedCommitsAndDirtyFiles(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested/file.txt"), []byte("session commit\n"), 0o666))
	store.TestGit(checkout, []string{"commit", "-am", "session commit"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "staged.txt"), []byte("staged\n"), 0o666))
	store.TestGit(checkout, []string{"add", "staged.txt"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested/file.txt"), []byte("unstaged\n"), 0o666))
	untracked := strings.Repeat("u", 100*1024)
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "untracked.txt"), []byte(untracked), 0o666))
	session := RawSessionOn("local-bare", checkout)
	executor := &FixtureRemoteExecutor{remote: remote}
	conversion, err := planRawToWorkspace(&session, executor)
	requireNoError(t, err)

	preview, err := rawConversionPreview(&session, &conversion, executor)
	requireNoError(t, err)

	if preview.FetchURL != FixtureFetchURL {
		t.Fatalf("fetch URL = %q, want %q", preview.FetchURL, FixtureFetchURL)
	}
	if preview.DefaultBranch != "master" {
		t.Fatalf("default branch = %q, want master", preview.DefaultBranch)
	}
	if preview.Branch == nil || *preview.Branch != "master" {
		t.Fatalf("branch = %v, want master", preview.Branch)
	}
	if preview.UnpushedCommits != 1 {
		t.Fatalf("unpushed commits = %d, want 1", preview.UnpushedCommits)
	}
	if preview.StagedFiles != 1 {
		t.Fatalf("staged files = %d, want 1", preview.StagedFiles)
	}
	if preview.UnstagedFiles != 1 {
		t.Fatalf("unstaged files = %d, want 1", preview.UnstagedFiles)
	}
	if preview.UntrackedFiles != 1 {
		t.Fatalf("untracked files = %d, want 1", preview.UntrackedFiles)
	}
	if preview.UntrackedBytes != uint64(len(untracked)) {
		t.Fatalf("untracked bytes = %d, want %d", preview.UntrackedBytes, len(untracked))
	}
	if !preview.HostCheckoutRetained {
		t.Fatal("the user's own checkout stays on this machine")
	}
	workspace, err := core.NewContainerWorkspace(session.ID)
	requireNoError(t, err)
	// The destination is a path in the container, joined as the preview joins it.
	if want := core.Join(workspace, filepath.Base(checkout)); preview.Destination != want {
		t.Fatalf("destination = %q, want %q", preview.Destination, want)
	}
}

// The conversion preview missed unpushed commits outside HEAD.
func TestAConversionPreviewCountsUnpushedCommitsOutsideHEADOnce(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	session := RawSessionOn("local-bare", checkout)
	commit := func(dir, message string) {
		store.TestGit(dir, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", message})
	}
	store.TestGit(checkout, []string{"checkout", "-b", "old"})
	commit(checkout, "unchanged since launch")
	store.TestGit(checkout, []string{"checkout", "master"})
	requireNoError(t, checkpoint.RecordLaunch(checkpoint.SystemGit{}, checkout, session.ID))

	store.TestGit(checkout, []string{"checkout", "-b", "main"})
	commit(checkout, "only on main")
	store.TestGit(checkout, []string{"checkout", "master"})

	checkPreview := func(t *testing.T, branch string, want uint64) {
		t.Helper()
		executor := &FixtureRemoteExecutor{remote: remote}
		conversion, err := planRawToWorkspace(&session, executor)
		requireNoError(t, err)
		preview, err := rawConversionPreview(&session, &conversion, executor)
		requireNoError(t, err)
		if preview.Branch == nil || *preview.Branch != branch || preview.UnpushedCommits != want {
			t.Fatalf("want %d unpushed commits while on %s, got %+v", want, branch, preview)
		}
	}
	t.Run("clean master", func(t *testing.T) { checkPreview(t, "master", 1) })
	store.TestGit(checkout, []string{"checkout", "--orphan", "pages"})
	t.Run("unborn pages", func(t *testing.T) { checkPreview(t, "pages", 1) })
	store.TestGit(checkout, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "tag", "-a", "snapshot", "-m", "snapshot", "main"})
	t.Run("annotated tag also points at main", func(t *testing.T) { checkPreview(t, "pages", 1) })

	linked := filepath.Join(checkout, "linked")
	store.TestGit(checkout, []string{"worktree", "add", "--detach", linked, "master"})
	commit(linked, "only in linked worktree")
	t.Run("detached linked worktree", func(t *testing.T) { checkPreview(t, "pages", 2) })
	store.TestGit(checkout, []string{"branch", "-D", "main"})
	t.Run("annotated tag alone", func(t *testing.T) { checkPreview(t, "pages", 2) })

	requireNoError(t, os.WriteFile(filepath.Join(linked, "nested/file.txt"), []byte("stash me"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(linked, "extra"), []byte("leave behind"), 0o666))
	store.TestGit(linked, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "stash", "push", "-u"})
	// The stash and its index travel, but its untracked parent stays behind.
	t.Run("tracked stash parents", func(t *testing.T) { checkPreview(t, "pages", 4) })
}

// Hard-won: #2517: a branch with no commit stopped the preview of a Move.
func TestAConversionPreviewDescribesABranchWithNoCommit(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	session := RawSessionOn("local-bare", checkout)
	requireNoError(t, checkpoint.RecordLaunch(checkpoint.SystemGit{}, checkout, session.ID))
	store.TestGit(checkout, []string{"checkout", "-q", "--orphan", "pages"})
	executor := &FixtureRemoteExecutor{remote: remote}
	conversion, err := planRawToWorkspace(&session, executor)
	requireNoError(t, err)
	preview, err := rawConversionPreview(&session, &conversion, executor)
	requireNoError(t, err)
	if preview.Branch == nil || *preview.Branch != "pages" || preview.UnpushedCommits != 0 || preview.StagedFiles != 1 {
		t.Fatalf("preview = %+v", preview)
	}
}

func TestAConversionPreviewReportsAManagedWorktreeAsNotRetained(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	session := ManagedWorktreeSession(checkout, sessionID)
	executor := &FixtureRemoteExecutor{remote: remote}
	conversion, err := planRawToWorkspace(&session, executor)
	requireNoError(t, err)

	preview, err := rawConversionPreview(&session, &conversion, executor)
	requireNoError(t, err)

	if preview.HostCheckoutRetained {
		t.Fatal("a managed worktree is retired by the move")
	}
	if preview.Branch == nil || *preview.Branch != "mj/"+sessionID {
		t.Fatalf("branch = %v, want mj/%s", preview.Branch, sessionID)
	}
	if preview.UnpushedCommits != 0 {
		t.Fatalf("unpushed commits = %d, want 0", preview.UnpushedCommits)
	}
	if preview.StagedFiles != 0 {
		t.Fatalf("staged files = %d, want 0", preview.StagedFiles)
	}
	if preview.UnstagedFiles != 0 {
		t.Fatalf("unstaged files = %d, want 0", preview.UnstagedFiles)
	}
	workspace, err := core.NewContainerWorkspace(sessionID)
	requireNoError(t, err)
	// A path in the container, which is POSIX on every controller.
	if want := core.Join(workspace, sessionID); preview.Destination != want {
		t.Fatalf("destination = %q, want %q", preview.Destination, want)
	}
}

// A history-only Suspend removes a managed clone and saves no Git, so moving
// the session into a container takes the network remotes of the repository
// the clone was made from (#2657).
func TestAHistoryOnlyManagedCloneConvertsWithItsSourceRepositoryRemotes(t *testing.T) {
	repository, _, _ := CheckoutWithNetworkRemote(t)
	const pushURL = "https://push.example.test/repo.git"
	store.TestGit(repository, []string{"remote", "set-url", "--push", "origin", pushURL})
	session := ManagedCloneSession(repository, "0123456789abcdef0123456789abcdef")
	project, err := mjimport.Snapshot(&core.ProjectBundle{
		PrimaryRepo:  "project",
		Repositories: []core.ProjectRepository{{ID: "project", Local: &repository, Destination: "project"}},
	}, core.ProcessExecutor{}, false)
	requireNoError(t, err)
	session.Project = &project
	clone := session.ManagedWorktree.WorktreeRoot
	requireNoError(t, os.RemoveAll(clone))
	checkout := session.RecordCheckout()
	config := core.Config{}
	// The clone copied only origin. The source checkout has since moved to a
	// branch that tracks a fork and pushes there.
	const forkURL = "https://fork.example.test/repo.git"
	store.TestGit(repository, []string{"remote", "add", "fork", forkURL})
	store.TestGit(repository, []string{"checkout", "-q", "-b", "feature"})
	store.TestGit(repository, []string{"config", "branch.feature.remote", "fork"})
	store.TestGit(repository, []string{"config", "branch.feature.merge", "refs/heads/feature"})
	store.TestGit(repository, []string{"config", "remote.pushDefault", "fork"})
	if live, err := core.ResolveLocalRepository(repository, core.ProcessExecutor{}); err != nil || live.Network.FetchURL != forkURL {
		t.Fatalf("the source checkout's own remote = %+v, %v; want the fork", live, err)
	}

	// A live conversion reads the clone itself, which is gone.
	if _, err := planRawToWorkspaceForSession(&session, checkout, &config, core.ProcessExecutor{}); err == nil {
		t.Fatal("a live conversion planned without the clone")
	}
	conversion, err := planHistoryOnlyRawConversion(&session, checkout, client.ResumePlanRawToWorkspace, &config, core.ProcessExecutor{})
	requireNoError(t, err)
	if conversion.source.Network.FetchURL != FixtureFetchURL || !slices.Equal(conversion.source.Network.PushURLs, []string{pushURL}) {
		t.Fatalf("source = %+v, want fetch %s and push %s", conversion.source.Network, FixtureFetchURL, pushURL)
	}
	if conversion.repositoryID != "project" || conversion.destination != "project" || conversion.checkout != clone {
		t.Fatalf("conversion = %s %s %s", conversion.repositoryID, conversion.destination, conversion.checkout)
	}
	if conversion.retire == nil || conversion.retire.WorktreeRoot != clone {
		t.Fatal("the session's managed clone is not retired with the conversion")
	}

	// Without origin the clone would have had no network remote at all.
	store.TestGit(repository, []string{"remote", "remove", "origin"})
	_, err = planHistoryOnlyRawConversion(&session, checkout, client.ResumePlanRawToWorkspace, &config, core.ProcessExecutor{})
	var refusal core.Refusal
	if !errors.As(err, &refusal) || refusal.Kind() != core.RefusalKindUnusable || !strings.Contains(refusal.Error(), "no remote named origin") {
		t.Fatalf("without origin: %v", err)
	}
}

func TestAConversionPreviewRefusesADirtySubmoduleButNotAnUnregisteredGitlink(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	submodule := CommittedRepository(t)
	store.TestGit(checkout, []string{"-c", "protocol.file.allow=always", "submodule", "add", submodule, "sub"})
	// A nested repository committed without `git submodule add` leaves a
	// gitlink that `.gitmodules` does not register.
	nested := CommittedRepository(t)
	nestedHead := store.TestGit(nested, []string{"rev-parse", "HEAD"})
	store.TestGit(checkout, []string{"update-index", "--add", "--cacheinfo", fmt.Sprintf("160000,%s,vendor/nested", nestedHead)})
	store.TestGit(checkout, []string{"commit", "-m", "add submodule"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "sub/nested/file.txt"), []byte("dirty\n"), 0o666))
	session := RawSessionOn("local-bare", checkout)
	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	_, err = rawConversionPreview(&session, &conversion, core.ProcessExecutor{})
	if err == nil {
		t.Fatal("a dirty submodule did not block the preview")
	}

	// Committing or stashing the work lets the same Move go ahead, so the
	// refusal is not final.
	if refusal, ok := core.RefusalOf(err); !ok || refusal.IsFinal() || !strings.Contains(refusal.Message(), "submodules before moving this session: sub.") || strings.Contains(refusal.Message(), checkout) {
		t.Fatalf("%v", err)
	}
	store.TestGit(filepath.Join(checkout, "sub"), []string{"checkout", "--", "nested/file.txt"})
	if _, err := rawConversionPreview(&session, &conversion, &FixtureRemoteExecutor{remote: remote}); err != nil {
		t.Fatalf("an unregistered gitlink never blocks the move: %v", err)
	}
}

func TestTreeSizeSkipsOnlyMissingPathsAndPreviewPermissionErrors(t *testing.T) {
	for _, tc := range []struct {
		err                error
		preview, migration bool
	}{
		{fs.ErrPermission, true, false},
		{fs.ErrNotExist, true, true},
		{errors.New("I/O failure"), false, false},
	} {
		err := &fs.PathError{Op: "open", Path: "inner", Err: tc.err}
		if preview, migration := checkpoint.SkipTreeSizeError(err, true), checkpoint.SkipTreeSizeError(err, false); preview != tc.preview || migration != tc.migration {
			t.Errorf("%v skipped in preview=%t migration=%t, want %t and %t", err, preview, migration, tc.preview, tc.migration)
		}
	}
}

func TestRawConversionPreviewIncludesNestedRepositoryBytes(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	store.TestGit(checkout, []string{"init", "inner"})
	inner := filepath.Join(checkout, "inner")
	target := filepath.Join(inner, "files")
	requireNoError(t, os.Mkdir(target, 0o755))
	requireNoError(t, core.InstallDirectoryLink(target, filepath.Join(inner, "link")))
	data := filepath.Join(target, "data")
	session := RawSessionOn("local-bare", checkout)
	executor := &FixtureRemoteExecutor{remote: remote}
	conversion, err := planRawToWorkspace(&session, executor)
	requireNoError(t, err)

	// The initial size includes Git's own files and the link. Growing its
	// target should add the payload exactly once.
	before, err := rawConversionPreview(&session, &conversion, executor)
	requireNoError(t, err)
	// This subtree sorts before files. A denied read must still leave the
	// readable sibling in the total. Privileged users may read both.
	blocked := filepath.Join(inner, "blocked")
	requireNoError(t, os.Mkdir(blocked, 0o755))
	hidden := []byte("hidden")
	requireNoError(t, os.WriteFile(filepath.Join(blocked, "data"), hidden, 0o644))
	requireNoError(t, os.Chmod(blocked, 0))
	t.Cleanup(func() { requireNoError(t, os.Chmod(blocked, 0o755)) })
	_, readErr := os.ReadDir(blocked)
	_, migrationErr := checkpoint.TreeSize(inner, false)
	if errors.Is(readErr, fs.ErrPermission) {
		if !errors.Is(migrationErr, fs.ErrPermission) {
			t.Fatalf("migration size error = %v, want permission denied", migrationErr)
		}
	} else {
		requireNoError(t, readErr)
		requireNoError(t, migrationErr)
	}
	payload := make([]byte, 5_000_000)
	requireNoError(t, os.WriteFile(data, payload, 0o644))
	after, err := rawConversionPreview(&session, &conversion, executor)
	requireNoError(t, err)
	want := before.UntrackedBytes + uint64(len(payload))
	if readErr == nil {
		want += uint64(len(hidden))
	}
	if after.UntrackedFiles != 1 || after.UntrackedBytes != want {
		t.Fatalf("got %d items with %d bytes, want one nested repository with %d bytes", after.UntrackedFiles, after.UntrackedBytes, want)
	}
}

func TestAConversionPreviewCountsFilesGitConfigurationHides(t *testing.T) {
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	store.TestGit(checkout, []string{"config", "status.showUntrackedFiles", "no"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "new.txt"), []byte("unsaved\n"), 0o666))
	session := RawSessionOn("local-bare", checkout)
	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	preview, err := rawConversionPreview(&session, &conversion, &FixtureRemoteExecutor{remote: remote})
	requireNoError(t, err)

	if preview.UntrackedFiles != 1 || preview.UntrackedBytes != uint64(len("unsaved\n")) {
		t.Fatalf("untracked files = %d with %d bytes, want 1 with 8", preview.UntrackedFiles, preview.UntrackedBytes)
	}
}

// Cleanup deletes a managed worktree that counts as clean. A repository can
// commit an ignore setting for its submodule, and the submodule reads the
// user's settings and its own; none of them may hide unsaved files (#2392).
func TestAManagedWorktreeWithHiddenSubmoduleWorkIsDirty(t *testing.T) {
	repository := CommittedRepository(t)
	submodule := CommittedRepository(t)
	store.TestGit(repository, []string{"-c", "protocol.file.allow=always", "submodule", "add", submodule, "sub"})
	store.TestGit(repository, []string{"config", "-f", ".gitmodules", "submodule.sub.ignore", "all"})
	store.TestGit(repository, []string{"add", ".gitmodules"})
	store.TestGit(repository, []string{"commit", "-m", "add an ignored submodule"})
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: repository,
		SourceRepository:       repository,
		WorktreeRoot:           filepath.Join(repository, ".mj/worktrees/hidden"),
		Branch:                 "mj/hidden",
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementClean, nil))
	store.TestGit(worktree.WorktreeRoot, []string{"-c", "protocol.file.allow=always", "submodule", "update", "--init"})
	checked := filepath.Join(worktree.WorktreeRoot, "sub")
	dirty := func() bool {
		t.Helper()
		dirty, err := managedWorktreeCheckoutIsDirty(core.ProcessExecutor{}, &worktree)
		requireNoError(t, err)
		return dirty
	}
	if dirty() {
		t.Fatal("a clean worktree counts as dirty")
	}

	requireNoError(t, os.WriteFile(filepath.Join(checked, "new.txt"), []byte("unsaved\n"), 0o666))
	if !dirty() {
		t.Fatal("the ignore setting in .gitmodules hid the file")
	}
	store.TestGit(checked, []string{"config", "status.showUntrackedFiles", "no"})
	if !dirty() {
		t.Fatal("the submodule's own setting hid the file")
	}
	store.TestGit(checked, []string{"config", "--unset", "status.showUntrackedFiles"})
	global := filepath.Join(t.TempDir(), "gitconfig")
	requireNoError(t, os.WriteFile(global, []byte("[status]\n\tshowUntrackedFiles = no\n"), 0o666))
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	if !dirty() {
		t.Fatal("the user's setting hid the file")
	}
}

func TestAManagedWorktreeWithHiddenNestedSubmoduleWorkIsNotClean(t *testing.T) {
	hiddenNestedSubmoduleWorkIsNotClean(t, core.ManagedWorktreeTargetLocal{})
}

// A submodule can hide the changes in a submodule of its own, and that Git
// cannot read it. Cleanup must neither delete such work nor take the failure
// for a clean checkout (#2410).
func hiddenNestedSubmoduleWorkIsNotClean(t *testing.T, target core.ManagedWorktreeTarget) {
	t.Helper()
	inner, outer, repository := CommittedRepository(t), CommittedRepository(t), CommittedRepository(t)
	store.TestGit(outer, []string{"-c", "protocol.file.allow=always", "submodule", "add", inner, "in ner"})
	store.TestGit(outer, []string{"config", "-f", ".gitmodules", "submodule.in ner.ignore", "all"})
	store.TestGit(outer, []string{"commit", "-a", "-m", "add an ignored submodule"})
	store.TestGit(repository, []string{"-c", "protocol.file.allow=always", "submodule", "add", outer, "outer"})
	store.TestGit(repository, []string{"commit", "-m", "add a submodule"})
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: repository,
		SourceRepository:       repository,
		WorktreeRoot:           filepath.Join(repository, ".mj/worktrees/nested"),
		Branch:                 "mj/nested",
		Target:                 target,
	}
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementClean, nil))
	checked := filepath.Join(worktree.WorktreeRoot, "outer", "in ner")
	expect := func(want bool, state string) {
		t.Helper()
		dirty, err := managedWorktreeCheckoutIsDirty(core.ProcessExecutor{}, &worktree)
		requireNoError(t, err)
		if dirty != want {
			t.Fatalf("%s: dirty = %t", state, dirty)
		}
	}
	expect(false, "no submodule checked out")
	store.TestGit(worktree.WorktreeRoot, []string{"-c", "protocol.file.allow=always", "submodule", "update", "--init"})
	expect(false, "nested submodule not checked out")
	outerCheckout := filepath.Dir(checked)
	store.TestGit(outerCheckout, []string{"sparse-checkout", "set", "--no-cone", "/nested/"})
	if _, err := os.Lstat(checked); !os.IsNotExist(err) {
		t.Fatalf("the sparse checkout kept the nested submodule's directory: %v", err)
	}
	expect(false, "nested submodule left out by a sparse checkout")
	// Git reports nothing about a file someone puts there.
	requireNoError(t, os.Mkdir(checked, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(checked, "new.txt"), []byte("unsaved\n"), 0o666))
	expect(true, "a file where a sparse checkout left the nested submodule out")
	requireNoError(t, os.Remove(filepath.Join(checked, "new.txt")))
	expect(false, "that file removed")
	store.TestGit(outerCheckout, []string{"sparse-checkout", "disable"})
	// In a sparse checkout, Git would notice the file below.
	requireNoError(t, os.Remove(checked))
	store.TestGit(outerCheckout, []string{"update-index", "--skip-worktree", "in ner"})
	requireNoError(t, os.WriteFile(checked, []byte("unsaved\n"), 0o666))
	expect(true, "a file in place of the nested submodule that was left out")
	requireNoError(t, os.Remove(checked))
	store.TestGit(outerCheckout, []string{"update-index", "--no-skip-worktree", "in ner"})
	requireNoError(t, os.Mkdir(checked, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(checked, "new.txt"), []byte("unsaved\n"), 0o666))
	expect(true, "a file where the nested submodule is not checked out")
	requireNoError(t, os.Remove(filepath.Join(checked, "new.txt")))
	store.TestGit(worktree.WorktreeRoot, []string{"-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive"})
	expect(false, "everything checked out")
	requireNoError(t, os.WriteFile(filepath.Join(checked, "new.txt"), []byte("unsaved\n"), 0o666))
	expect(true, "a new file in the nested submodule")
	requireNoError(t, os.Remove(filepath.Join(checked, "new.txt")))

	// Git would answer for the outer submodule, which is clean.
	requireNoError(t, os.Remove(filepath.Join(checked, ".git")))
	requireNoError(t, os.Mkdir(filepath.Join(checked, ".git"), 0o777))
	if dirty, err := managedWorktreeCheckoutIsDirty(core.ProcessExecutor{}, &worktree); err == nil {
		t.Fatalf("a nested submodule with a damaged Git directory: dirty = %t, want an error", dirty)
	}
}

// A managed worktree is inside its source repository, so Git run in a plain
// folder in its place answers for the source repository. Neither the dirty check
// nor removal may take that answer for the checkout's: the user's files in the
// folder are neither counted as clean nor deleted (#3360).
func TestAFolderInPlaceOfAManagedWorktreeIsNeitherCleanNorRemoved(t *testing.T) {
	for _, state := range []string{"clean source", "dirty source", "bare repository in the folder"} {
		t.Run(state, func(t *testing.T) {
			repository := CommittedRepository(t)
			worktree := core.ManagedWorktree{
				Kind:                   core.ManagedCheckoutKindWorktree,
				SourceProjectDirectory: repository,
				SourceRepository:       repository,
				WorktreeRoot:           filepath.Join(repository, ".mj/worktrees/replaced"),
				Branch:                 "mj/replaced",
				Target:                 core.ManagedWorktreeTargetLocal{},
			}
			requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementClean, nil))
			requireNoError(t, os.RemoveAll(worktree.WorktreeRoot))
			requireNoError(t, os.Mkdir(worktree.WorktreeRoot, 0o777))
			userFile := filepath.Join(worktree.WorktreeRoot, "notes.txt")
			requireNoError(t, os.WriteFile(userFile, []byte("mine\n"), 0o666))
			switch state {
			case "dirty source":
				requireNoError(t, os.WriteFile(filepath.Join(repository, "unsaved.txt"), []byte("unsaved\n"), 0o666))
			case "bare repository in the folder":
				store.TestGit(worktree.WorktreeRoot, []string{"init", "--quiet"})
				store.TestGit(worktree.WorktreeRoot, []string{"config", "core.bare", "true"})
			}
			if dirty, err := managedWorktreeCheckoutIsDirty(core.ProcessExecutor{}, &worktree); err == nil {
				t.Fatalf("dirty = %t, want an error", dirty)
			}
			if _, err := removeManagedWorktreeCheckout(core.ProcessExecutor{}, &worktree); err == nil {
				t.Fatal("removal succeeded, want an error")
			}
			if contents, err := os.ReadFile(userFile); err != nil || string(contents) != "mine\n" {
				t.Fatalf("the user's file = %q, %v", contents, err)
			}
		})
	}
}

func TestAManagedWorktreeWhoseSubmoduleHoldsTheOnlyCopyOfWorkIsNotClean(t *testing.T) {
	onlyCopyInASubmoduleIsNotClean(t, core.ManagedWorktreeTargetLocal{})
}

// Which commits are saved is the same question on every host. These states cover
// how an SSH host lists Git directories and joins their paths.
var sshStates = []string{
	"untouched submodules",
	"a commit the source repository also has",
	"a commit in a nested submodule",
	"a commit in a repository that keeps its Git directory in the checkout",
}

// Removing a worktree deletes the repositories of its submodules, though Git
// calls it clean once the parent records the commits they are at (#2548).
func onlyCopyInASubmoduleIsNotClean(t *testing.T, target core.ManagedWorktreeTarget) {
	t.Helper()
	git := func(directory string, args ...string) string {
		return store.TestGit(directory, append([]string{"-c", "protocol.file.allow=always", "-c", "user.name=Hel Tests", "-c", "user.email=hel@example.invalid"}, args...))
	}
	commit := func(directory string) string {
		git(directory, "commit", "--allow-empty", "-a", "-m", "work")
		return git(directory, "rev-parse", "HEAD")
	}
	stash := func(directory string) {
		requireNoError(t, os.WriteFile(filepath.Join(directory, "nested/file.txt"), []byte("stashed\n"), 0o666))
		git(directory, "stash")
	}
	// The source repository has "lib/outer" checked out, but not the
	// submodule "in ner" inside it.
	type checkouts struct{ upstream, source, worktree, outer, inner string }
	_, local := target.(core.ManagedWorktreeTargetLocal)
	for _, test := range []struct {
		state string
		keep  bool
		work  func(at checkouts)
	}{
		{"untouched submodules", false, func(checkouts) {}},
		{"a stash in the worktree itself", false, func(at checkouts) { stash(at.worktree) }},
		{"a pushed commit", false, func(at checkouts) {
			commit(at.outer)
			git(at.outer, "push", "origin", "HEAD:refs/heads/pushed")
			commit(at.worktree)
		}},
		{"a commit the source repository also has", false, func(at checkouts) {
			commit(at.outer)
			made := commit(at.outer)
			commit(at.worktree)
			git(filepath.Join(at.source, "outer"), "fetch", at.outer, "HEAD")
			git(filepath.Join(at.source, "outer"), "branch", "kept", made)
		}},
		{"an upstream tag that no branch contains", false, func(at checkouts) {
			git(at.upstream, "checkout", "--detach")
			commit(at.upstream)
			git(at.upstream, "tag", "released")
			git(at.outer, "fetch", "--tags")
		}},
		{"a submodule with no remote, at a commit the source repository has", false, func(at checkouts) {
			git(at.outer, "remote", "remove", "origin")
		}},
		{"submodules with the names Git uses in a repository", false, func(at checkouts) {
			for _, name := range []string{"HEAD", "objects", "refs"} {
				git(at.worktree, "submodule", "add", "--name", name, at.upstream, "named-"+name)
			}
			commit(at.worktree)
		}},
		{"a submodule that borrows the source repository's Git directory", false, func(at checkouts) {
			borrowed := filepath.Join(at.source, ".git/modules/lib/outer")
			commit(filepath.Join(at.source, "outer"))
			requireNoError(t, os.WriteFile(filepath.Join(at.outer, ".git"), []byte("gitdir: "+filepath.ToSlash(borrowed)+"\n"), 0o666))
			commit(at.worktree)
		}},
		{"a commit the parent records", true, func(at checkouts) {
			commit(at.outer)
			commit(at.worktree)
		}},
		{"a detached commit with no reflog", true, func(at checkouts) {
			git(at.outer, "config", "core.logAllRefUpdates", "false")
			commit(at.outer)
			commit(at.worktree)
			git(at.outer, "reflog", "expire", "--expire=now", "--all")
			if branch := git(at.outer, "branch", "--show-current"); branch != "" {
				t.Fatalf("the submodule is on branch %s", branch)
			}
		}},
		{"a submodule on a branch with no commit yet", false, func(at checkouts) {
			git(at.inner, "symbolic-ref", "HEAD", "refs/heads/unborn")
			git(at.inner, "rm", "-r", "--cached", ".")
			git(at.worktree, "submodule", "deinit", "--force", "outer")
		}},
		{"a commit in a submodule with no remote", true, func(at checkouts) {
			git(at.outer, "remote", "remove", "origin")
			commit(at.outer)
			commit(at.worktree)
		}},
		{"a branch that is not checked out", true, func(at checkouts) {
			git(at.outer, "checkout", "-b", "side")
			commit(at.outer)
			git(at.outer, "checkout", "--detach", "HEAD~")
		}},
		{"a commit only a tag holds", true, func(at checkouts) {
			commit(at.outer)
			git(at.outer, "tag", "mine")
			git(at.outer, "checkout", "HEAD~")
		}},
		{"a commit in a submodule named HEAD", true, func(at checkouts) {
			git(at.worktree, "submodule", "add", "--name", "HEAD", at.upstream, "named")
			commit(filepath.Join(at.worktree, "named"))
			git(at.worktree, "add", "named")
			commit(at.worktree)
		}},
		{"a stash", true, func(at checkouts) { stash(at.outer) }},
		{"a commit in a nested submodule", true, func(at checkouts) {
			commit(at.inner)
			commit(at.outer)
			git(at.outer, "push", "origin", "HEAD:refs/heads/pushed")
			commit(at.worktree)
		}},
		{"a stash in a nested submodule", true, func(at checkouts) { stash(at.inner) }},
		{"a stash in a submodule of a worktree of the submodule", true, func(at checkouts) {
			side := filepath.Join(t.TempDir(), "side")
			git(at.outer, "worktree", "add", "--detach", side, "HEAD")
			git(side, "submodule", "update", "--init")
			stash(filepath.Join(side, "in ner"))
		}},
		{"a commit only another branch of the parent records", true, func(at checkouts) {
			commit(at.outer)
			commit(at.worktree)
			git(at.worktree, "checkout", "--detach", "HEAD~")
			git(at.worktree, "submodule", "update")
		}},
		{"a commit in a submodule that is no longer checked out", true, func(at checkouts) {
			commit(at.inner)
			git(at.worktree, "submodule", "deinit", "--force", "outer")
		}},
		{"a commit in a repository that keeps its Git directory in the checkout", true, func(at checkouts) {
			git(at.worktree, "clone", at.upstream, "vendored")
			commit(filepath.Join(at.worktree, "vendored"))
			git(at.worktree, "add", "vendored")
			commit(at.worktree)
		}},
	} {
		if !local && !slices.Contains(sshStates, test.state) {
			continue
		}
		t.Run(test.state, func(t *testing.T) {
			if local {
				t.Parallel()
			}
			inner, upstream, repository := CommittedRepository(t), CommittedRepository(t), CommittedRepository(t)
			git(upstream, "submodule", "add", inner, "in ner")
			commit(upstream)
			git(repository, "submodule", "add", "--name", "lib/outer", upstream, "outer")
			commit(repository)
			worktree := core.ManagedWorktree{
				Kind:                   core.ManagedCheckoutKindWorktree,
				SourceProjectDirectory: repository,
				SourceRepository:       repository,
				WorktreeRoot:           filepath.Join(repository, ".mj/worktrees/only"),
				Branch:                 "mj/only",
				Target:                 target,
			}
			requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementClean, nil))
			git(worktree.WorktreeRoot, "submodule", "update", "--init", "--recursive")
			outer := filepath.Join(worktree.WorktreeRoot, "outer")
			test.work(checkouts{upstream, repository, worktree.WorktreeRoot, outer, filepath.Join(outer, "in ner")})
			if status := git(worktree.WorktreeRoot, "status", "--porcelain", "--ignore-submodules=none"); status != "" {
				t.Fatalf("Git sees the work itself: %s", status)
			}

			keep, err := managedWorktreeCheckoutIsDirty(core.ProcessExecutor{}, &worktree)
			requireNoError(t, err)
			if keep != test.keep {
				t.Fatalf("keep = %t, want %t", keep, test.keep)
			}
		})
	}
}

// A folder status could not open can become readable before the follow-up
// listings, which then find its files without a warning (#2740).
func TestFilesFoundAfterAStatusWarningAreUnsaved(t *testing.T) {
	for _, test := range []struct {
		name string
		// The listing that finds a file, and what it prints.
		listing, found string
	}{
		{name: "a new file", listing: " --others ", found: "new/\xffile\n"},
		{name: "a changed tracked file", listing: " --modified", found: "nested/file.txt\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				args := strings.Join(command.Args, " ") + " "
				switch {
				case strings.Contains(args, " status "):
					return core.CommandOutput{Stderr: []byte("warning: could not open directory 'new/': Permission denied\n")}, nil
				case strings.Contains(args, test.listing):
					return core.CommandOutput{Stdout: []byte(test.found)}, nil
				}
				return core.CommandOutput{}, nil
			}}
			dirty, err := checkoutHasUnsavedWork(executor, core.ManagedWorktreeTargetLocal{}, "/srv/checkout")
			if !dirty && err == nil {
				t.Fatal("a file the listing found was called clean")
			}
		})
	}
}

// A backslash is part of a name on a POSIX host, whatever machine asks (#2410).
func TestNestedSubmoduleNamesOnAnSSHHostKeepTheirBackslashes(t *testing.T) {
	oid := strings.Repeat("a", 40)
	var listed []string
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := command.Args[len(command.Args)-1]
		switch {
		case strings.Contains(line, "ls-files"):
			return core.CommandOutput{Stdout: []byte("160000 " + oid + " 0\ta/b\x00160000 " + oid + " 0\ta\\b\x00")}, nil
		case strings.Contains(line, "mj-git-problems"):
			return core.CommandOutput{Stdout: []byte{0}}, nil
		case strings.Contains(line, "mj-list-path"):
			listed = append(listed, line)
		}
		return core.CommandOutput{}, nil
	}}
	dirty, err := checkoutHasUnsavedWork(executor, SSHWorktreeTarget(), "/srv/checkout")
	requireNoError(t, err)
	if dirty || len(listed) != 2 || !strings.Contains(listed[0], "/srv/checkout/a/b") || !strings.Contains(listed[1], `/srv/checkout/a\b`) {
		t.Fatalf("dirty = %t, listed %q", dirty, listed)
	}
}

func TestARawCheckoutOnAnSSHHostCannotConvert(t *testing.T) {
	config := ResumeCompatibilityConfig()

	managed := ManagedRawSession(SSHWorktreeTarget())
	_, err := client.ResumeCompatibility(&managed, &config, "podman")
	if err == nil {
		t.Fatal("a managed raw session on an SSH host resumed on podman")
	}
	reason := err.Error()
	if !strings.Contains(reason, "works directly in") {
		t.Fatalf("%s", reason)
	}
	if !strings.Contains(reason, "dev@builder") {
		t.Fatalf("%s", reason)
	}

	remote := RawSessionOn("ssh-bare", "/srv/project")
	_, err = client.ResumeCompatibility(&remote, &config, "podman")
	if err == nil {
		t.Fatal("a raw session on an SSH host resumed on podman")
	}
	if reason := err.Error(); reason != "this session opens /srv/project on the machine it last ran on; resume it on a bare target on that machine" {
		t.Fatalf("reason = %q", reason)
	}
	mirrored := RawSessionOn("ssh-bare", "/srv/project")
	mirroredAt := int64(1)
	mirrored.PublishedMirrorAtMs = &mirroredAt
	plan, err := client.ResumeCompatibility(&mirrored, &config, "podman")
	if err != nil || plan != client.ResumePlanNeedsDaemonDecision {
		t.Fatalf("mirrored resume = (%v, %v), want NeedsDaemonDecision", plan, err)
	}
}

func TestASessionThatOpensASubdirectoryOfItsWorktreeCannotConvert(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	worktree := session.ManagedWorktree
	worktree.SourceProjectDirectory = filepath.Join(worktree.SourceRepository, "crate")
	directory := filepath.Join(worktree.WorktreeRoot, "crate")
	session.ProjectDirectory = &directory

	_, err := client.ResumeCompatibility(&session, &config, "podman")
	if err == nil {
		t.Fatal("a session opening a subdirectory of its worktree converted")
	}

	if reason := err.Error(); !strings.Contains(reason, "subdirectory of its checkout") {
		t.Fatalf("%s", reason)
	}
}

func TestUnmanagedRawSessionsExplainWhereTheyCanResume(t *testing.T) {
	config := ResumeCompatibilityConfig()
	local := RawSessionOn("local-bare", "/home/dev/project")
	remote := RawSessionOn("ssh-bare", "/srv/project")
	localRuntime := core.TargetRuntimeSettingsFromTemplate(config.Targets["local-bare"])
	remoteRuntime := core.TargetRuntimeSettingsFromTemplate(config.Targets["ssh-bare"])
	local.TargetRuntime = &localRuntime
	remote.TargetRuntime = &remoteRuntime
	oldRemote := remote
	oldRemote.TargetRuntime = nil
	oldRemote.Checkpoint = nil
	repointed := ResumeCompatibilityConfig()
	repointedSSH := repointed.Targets["ssh-bare"].(core.TargetTemplateSshBare)
	repointedSSH.SSH.Host = "other-builder"
	repointed.Targets["ssh-bare"] = repointedSSH
	liveRemote := remote
	liveRemote.Target = core.TargetLocatorSshBare{Host: "locator@builder", Workspace: "/srv/project"}

	if plan, err := client.ResumeCompatibility(&local, &config, "local-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("local on local-bare = (%v, %v), want InPlace", plan, err)
	}
	if plan, err := client.ResumeCompatibility(&remote, &config, "ssh-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("remote on ssh-bare = (%v, %v), want InPlace", plan, err)
	}
	for _, row := range []struct {
		session *core.SessionRecord
		config  *core.Config
		target  string
		plan    client.ResumePlan
		want    string
	}{
		{&local, &config, "ssh-bare", 0, "this session opens /home/dev/project on this machine; resume it on a local bare target"},
		{&remote, &config, "local-bare", 0, "this session opens /srv/project on dev@builder; resume it on a bare target on that host"},
		{&oldRemote, &config, "local-bare", 0, "this session opens /srv/project on the machine it last ran on; resume it on a bare target on that machine"},
		{&remote, &repointed, "local-bare", 0, "this session opens /srv/project on dev@builder; resume it on a bare target on that host"},
		{&liveRemote, &repointed, "local-bare", 0, "this session opens /srv/project on locator@builder; resume it on a bare target on that host"},
	} {
		plan, err := client.ResumeCompatibility(row.session, row.config, row.target)
		if err == nil {
			t.Fatalf("a raw session resumed on %s", row.target)
		}
		if plan != row.plan {
			t.Fatalf("plan on %s = %v, want %v", row.target, plan, row.plan)
		}
		if _, ok := core.RefusalOf(err); !ok {
			t.Fatalf("refusal for %s is not a core.Refusal: %T", row.target, err)
		}
		refusal, _ := core.RefusalOf(err)
		if got := refusal.Words().English(); got != row.want {
			t.Fatalf("worded refusal = %q, want %q", got, row.want)
		}
	}

	const generic = "this session opens /srv/project on the machine it last ran on; resume it on a bare target on that machine"
	nonSSHRuntime := remote
	nonSSHRuntime.TargetRuntime = &core.TargetRuntimeSettings{Connection: core.TargetConnectionLocal{}}
	plan, err := client.ResumeCompatibility(&nonSSHRuntime, &config, "local-bare")
	if err == nil || plan != client.ResumePlanInPlace {
		t.Fatalf("non-SSH runtime fallback = (%v, %v), want InPlace and refusal", plan, err)
	}
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Words().English() != generic {
		t.Fatalf("non-SSH runtime refusal = %v, want %q", err, generic)
	}
}

// A target ID repointed after a session last ran must not move the checkout:
// the picker decides from the placement the session recorded, not the
// template that ID names today.
func TestARepointedTargetDoesNotMoveARawCheckoutsPlacement(t *testing.T) {
	config := ResumeCompatibilityConfig()
	localRuntime := core.TargetRuntimeSettingsFromTemplate(config.Targets["local-bare"])
	sshRuntime := core.TargetRuntimeSettingsFromTemplate(config.Targets["ssh-bare"])

	local := RawSessionOn("box", "/home/dev/project")
	local.TargetRuntime = &localRuntime
	config.Targets["box"] = config.Targets["ssh-bare"]

	if _, err := client.ResumeCompatibility(&local, &config, "box"); err == nil {
		t.Fatal("a local raw checkout resumed on the repointed SSH bare target")
	}
	if plan, err := client.ResumeCompatibility(&local, &config, "local-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("local checkout on local-bare = (%v, %v), want InPlace", plan, err)
	}
	if plan, err := client.ResumeCompatibility(&local, &config, "podman"); err != nil || plan != client.ResumePlanRawToWorkspace {
		t.Fatalf("local checkout on podman = (%v, %v), want RawToWorkspace", plan, err)
	}

	remote := RawSessionOn("box", "/srv/project")
	remote.TargetRuntime = &sshRuntime
	config.Targets["box"] = config.Targets["local-bare"]

	if _, err := client.ResumeCompatibility(&remote, &config, "box"); err == nil {
		t.Fatal("an SSH raw checkout resumed on the repointed local bare target")
	}
	if plan, err := client.ResumeCompatibility(&remote, &config, "ssh-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("SSH checkout on ssh-bare = (%v, %v), want InPlace", plan, err)
	}
	if _, err := client.ResumeCompatibility(&remote, &config, "podman"); err == nil {
		t.Fatal("SSH checkout on podman resumed")
	} else if refusal, ok := core.RefusalOf(err); !ok || refusal.Words().English() != "this session opens /srv/project on dev@builder; resume it on a bare target on that host" {
		t.Fatalf("SSH checkout on podman refusal = %v", err)
	}

	mirroredAt := int64(1)
	localMirrored := local
	localMirrored.PublishedMirrorAtMs = &mirroredAt
	config.Targets["box"] = config.Targets["ssh-bare"]
	if plan, err := client.ResumeCompatibility(&localMirrored, &config, "podman"); err != nil || plan != client.ResumePlanRawToWorkspace {
		t.Fatalf("mirrored local checkout on podman = (%v, %v), want RawToWorkspace", plan, err)
	}
	remoteMirrored := remote
	remoteMirrored.PublishedMirrorAtMs = &mirroredAt
	config.Targets["box"] = config.Targets["local-bare"]
	if plan, err := client.ResumeCompatibility(&remoteMirrored, &config, "podman"); err != nil || plan != client.ResumePlanNeedsDaemonDecision {
		t.Fatalf("mirrored SSH checkout on podman = (%v, %v), want NeedsDaemonDecision", plan, err)
	}

	// A recorded runtime still identifies the placement when its target ID
	// was removed rather than repointed.
	localMissing := RawSessionOn("gone", "/home/dev/project")
	localMissing.TargetRuntime = &localRuntime
	localMissing.PublishedMirrorAtMs = &mirroredAt
	config.Targets = maps.Clone(config.Targets)
	delete(config.Targets, "gone")
	if plan, err := client.ResumeCompatibility(&localMissing, &config, "local-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("local checkout with removed target on local-bare = (%v, %v), want InPlace", plan, err)
	}
	if plan, err := client.ResumeCompatibility(&localMissing, &config, "podman"); err != nil || plan != client.ResumePlanRawToWorkspace {
		t.Fatalf("mirrored local checkout with removed target on podman = (%v, %v), want RawToWorkspace", plan, err)
	}

	// A live locator from a not-yet-backfilled legacy record is placement
	// evidence too.
	legacy := RawSessionOn("box", "/home/dev/project")
	legacy.Target = core.TargetLocatorLocalBare{WorkerRoot: "/workers/legacy"}
	config.Targets["box"] = config.Targets["ssh-bare"]
	if plan, err := client.ResumeCompatibility(&legacy, &config, "local-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("legacy local checkout on local-bare = (%v, %v), want InPlace", plan, err)
	}

	// Container targets also carry local and SSH connections; the connection
	// alone does not make one a bare project target.
	container := RawSessionOn("box", "/home/dev/project")
	containerRuntime := core.TargetRuntimeSettingsFromTemplate(config.Targets["podman"])
	container.TargetRuntime = &containerRuntime
	config.Targets["box"] = config.Targets["ssh-bare"]
	if _, err := client.ResumeCompatibility(&container, &config, "ssh-bare"); err == nil {
		t.Fatal("an attached checkout on a local container resumed on an SSH bare target")
	}
	sshContainerRuntime := core.TargetRuntimeSettingsFromTemplate(config.Targets["ssh-bare"])
	sshContainerRuntime.Kind = "ssh-podman"
	container.TargetRuntime = &sshContainerRuntime
	if _, err := client.ResumeCompatibility(&container, &config, "ssh-bare"); err == nil {
		t.Fatal("an attached checkout on an SSH container resumed on an SSH bare target")
	}
}

// A suspended SSH-bare session stays where its worktree lives. Editing the
// machine's ssh options (a ControlPath, a key, a keepalive) must not strand
// it; only a change to the host, the login user, or the port does.
func TestSSHOptionChangesDoNotBlockAResumeButANewLocationDoes(t *testing.T) {
	session := ManagedRawSession(SSHWorktreeTarget())
	withArgs := func(extraArgs []string, host string) core.Config {
		config := ResumeCompatibilityConfig()
		template, ok := config.Targets["ssh-bare"].(core.TargetTemplateSshBare)
		if !ok {
			panic("ssh-bare is not an SSH bare target")
		}
		template.SSH.ExtraArgs = extraArgs
		template.SSH.Host = host
		config.Targets["ssh-bare"] = template
		return config
	}

	changedOptions := withArgs([]string{"-o", "ControlPath=/tmp/mine", "-o", "ServerAliveInterval=30"}, "builder")
	if plan, err := client.ResumeCompatibility(&session, &changedOptions, "ssh-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("changed options = (%v, %v), want InPlace", plan, err)
	}
	for _, row := range []struct {
		extraArgs []string
		host      string
	}{
		{[]string{}, "other-builder"},
		{[]string{"-p", "2222"}, "builder"},
		{[]string{"-oPort=2222"}, "builder"},
		{[]string{"-l", "root"}, "builder"},
	} {
		config := withArgs(slices.Clone(row.extraArgs), row.host)
		if _, err := client.ResumeCompatibility(&session, &config, "ssh-bare"); err == nil {
			t.Fatalf("%q on %s is a different location", row.extraArgs, row.host)
		}
	}
}

func TestResumeCompatibilityNamesATargetThatIsGone(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")

	_, err := client.ResumeCompatibility(&session, &config, "retired")
	if err == nil {
		t.Fatal("a session resumed on a target that is gone")
	}

	if reason := err.Error(); !strings.Contains(reason, "retired") {
		t.Fatalf("%s", reason)
	}
}

// worktreeTestsBArchiveInput is the archive the origin-seeded clone test writes:
// one repository, an idle session at the genesis event frontier.
func worktreeTestsBArchiveInput(repository checkpoint.RepositorySnapshot) checkpoint.ArchiveInput {
	return checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              "sess-origin-seed",
			Title:           "Origin Seed",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex",
			NativeSessionID: "native-1",
			CreatedAt:       "2026-11-21T00:00:00Z",
			CheckpointedAt:  "2026-11-21T00:00:00Z",
			HelVersion:      core.PackageVersion,
			RelayVersion:    "",
			AdapterVersion:  "",
		},
		Target: core.TargetManifest{
			TemplateID: "local-bare",
			TargetKind: "local-bare",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "project",
			PrimaryRepository: "project",
		},
		CanonicalSession: core.CanonicalSessionSnapshot{
			UncertainSteering:    nil,
			PendingPromptContext: nil,
			CommandLedger:        nil,
			AssessmentState:      nil,
			NotificationStack:    nil,
			EventFrontier:        0,
			EventFrontierDigest:  core.EventFrontierGenesisDigest,
			Session: core.CanonicalSessionState{
				Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				LastActivityAtMs: nil,
				SessionTitle:     nil,
				Configuration:    core.SessionConfiguration{},
			},
			Transcript:        []core.CanonicalTranscriptItem{},
			QueuedPrompts:     []core.CanonicalQueuedPrompt{},
			Mailbox:           nil,
			NativeUseEvidence: nil,
		},
		NativeArtifacts: []core.NativeArtifact{},
		Repositories:    []checkpoint.RepositorySnapshot{repository},
	}
}

func TestOriginSeededCloneRestoresAndRetiresAfterSourceRepositoryDeletion(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	requireNoError(t, os.MkdirAll(origin, 0o777))
	store.TestGit(origin, []string{"init", "--bare", "--initial-branch=main"})

	source := filepath.Join(temp, "source")
	store.TestGit(temp, []string{"clone", origin, source})
	store.TestGit(source, []string{"config", "user.name", "Test"})
	store.TestGit(source, []string{"config", "user.email", "test@example.com"})
	requireNoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("base\n"), 0o666))
	store.TestGit(source, []string{"add", "README.md"})
	store.TestGit(source, []string{"commit", "-m", "initial"})
	store.TestGit(source, []string{"push", "-u", "origin", "main"})
	baseCommit := store.TestGit(source, []string{"rev-parse", "HEAD"})

	worktreeRoot := filepath.Join(temp, "clones", "sess-origin-seed")
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           worktreeRoot,
		Branch:                 "main",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &baseCommit,
	}
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementAny, nil))

	// Create an unpushed branch, stash, staged edit, and unstaged edit in the managed clone.
	store.TestGit(worktreeRoot, []string{"config", "user.name", "Test"})
	store.TestGit(worktreeRoot, []string{"config", "user.email", "test@example.com"})
	store.TestGit(worktreeRoot, []string{"checkout", "-b", "feature/origin-seed"})
	requireNoError(t, os.WriteFile(filepath.Join(worktreeRoot, "feature.txt"), []byte("committed\n"), 0o666))
	store.TestGit(worktreeRoot, []string{"add", "feature.txt"})
	store.TestGit(worktreeRoot, []string{"commit", "-m", "unpushed commit"})
	requireNoError(t, os.WriteFile(filepath.Join(worktreeRoot, "README.md"), []byte("stashed\n"), 0o666))
	store.TestGit(worktreeRoot, []string{"stash", "push", "-m", "saved stash"})
	requireNoError(t, os.WriteFile(filepath.Join(worktreeRoot, "feature.txt"), []byte("staged\n"), 0o666))
	store.TestGit(worktreeRoot, []string{"add", "feature.txt"})
	requireNoError(t, os.WriteFile(filepath.Join(worktreeRoot, "README.md"), []byte("unstaged\n"), 0o666))

	// Capture an OriginDelta archive from the managed clone.
	originURL := origin
	captured, err := checkpoint.CaptureSessionSnapshot(
		checkpoint.SystemGit{},
		[]checkpoint.RepositoryInput{{
			ID:             "project",
			Checkout:       worktreeRoot,
			Ownership:      checkpoint.CheckoutOwnershipManaged(),
			OriginOverride: &originURL,
			PackPath:       filepath.Join(temp, "origin-seed.pack"),
			Exclusions:     checkpoint.ExclusionSource{Kind: checkpoint.ExclusionSourceOrigin},
			KeepDir:        nil,
		}},
		checkpoint.SessionCaptureConsent{},
	)
	requireNoError(t, err)
	snapshot, ok := captured.Repositories["project"]
	if !ok {
		t.Fatal("the capture holds no snapshot for the project")
	}
	archivePath := filepath.Join(temp, "origin-seed.hel.zip")
	originDelta := snapshot.Metadata
	branch := "refs/heads/feature/origin-seed"
	archiveInput := worktreeTestsBArchiveInput(checkpoint.RepositorySnapshot{
		OriginDeltaPack: snapshot.Pack,
		Metadata: core.RepositoryMetadata{
			ID:                     "project",
			RelativeDestination:    "project",
			CheckoutSubdirectory:   nil,
			Origin:                 originURL,
			PushURLs:               []string{},
			RemoteWorkspace:        false,
			PlainDirectory:         false,
			BaseCommit:             "",
			HeadCommit:             snapshot.Metadata.Head.Commit,
			Branch:                 &branch,
			ReviewRefsMetadataOnly: false,
			ReviewBaselineRef:      nil,
			SavedRefs:              nil,
			StashStack:             []core.SavedStashEntry{},
			GitOperation:           nil,
			OriginDelta:            &originDelta,
		},
		CommittedBundle:   []byte{},
		StagedPatch:       []byte{},
		UnstagedPatch:     []byte{},
		UntrackedTar:      []byte{},
		OperationPayloads: nil,
		LinkedWorktrees:   []checkpoint.LinkedWorktreeSnapshot{},
	})
	_, err = checkpoint.WriteArchiveHashed(archivePath, &archiveInput)
	requireNoError(t, err)
	verified, err := checkpoint.VerifyArchiveStreaming(archivePath)
	requireNoError(t, err)

	// First prove that when source_repository still exists but worktree.base_commit
	// is no longer reachable there, OriginDelta restore still succeeds without
	// requiring the legacy launch commit.
	requireNoError(t, os.RemoveAll(worktreeRoot))
	worktreeMissingBase := worktree
	missingBase := "0000000000000000000000000000000000000001"
	worktreeMissingBase.BaseCommit = &missingBase
	_, err = restoreManagedCloneOriginDelta(core.ProcessExecutor{}, &worktreeMissingBase, archivePath, &verified.Manifest, nil)
	requireNoError(t, err)
	if got := store.TestGit(worktreeRoot, []string{"symbolic-ref", "--short", "HEAD"}); got != "feature/origin-seed" {
		t.Fatalf("restored branch = %q, want feature/origin-seed", got)
	}
	content, err := os.ReadFile(filepath.Join(worktreeRoot, "feature.txt"))
	requireNoError(t, err)
	if string(content) != "staged\n" {
		t.Fatalf("feature.txt = %q, want staged", content)
	}
	store.TestGit(worktreeRoot, []string{"fsck", "--full"})

	// Retire the clone and completely delete the source repository!
	requireNoError(t, os.RemoveAll(worktreeRoot))
	requireNoError(t, os.RemoveAll(source))
	if _, err := os.Stat(source); err == nil {
		t.Fatal("the source repository still exists")
	}

	// Restore must seed directly from origin_url and recover all state.
	_, err = restoreManagedCloneOriginDelta(core.ProcessExecutor{}, &worktree, archivePath, &verified.Manifest, nil)
	requireNoError(t, err)
	if got := store.TestGit(worktreeRoot, []string{"symbolic-ref", "--short", "HEAD"}); got != "feature/origin-seed" {
		t.Fatalf("restored branch = %q, want feature/origin-seed", got)
	}
	content, err = os.ReadFile(filepath.Join(worktreeRoot, "feature.txt"))
	requireNoError(t, err)
	if string(content) != "staged\n" {
		t.Fatalf("feature.txt = %q, want staged", content)
	}
	content, err = os.ReadFile(filepath.Join(worktreeRoot, "README.md"))
	requireNoError(t, err)
	if string(content) != "unstaged\n" {
		t.Fatalf("README.md = %q, want unstaged", content)
	}
	if !strings.Contains(store.TestGit(worktreeRoot, []string{"stash", "list"}), "saved stash") {
		t.Fatal("stash should be restored")
	}
	store.TestGit(worktreeRoot, []string{"fsck", "--full"})

	// Verify SSH managed clone origin-delta resume seeds the empty clone via
	// the remote executor and delegates snapshot unpacking to target-side
	// `restore_repositories` (rather than refusing non-local targets). This
	// machine plays the SSH host: its scripts run in a POSIX shell, and the
	// SSH worktree's paths are spelled with `/`, as a POSIX host's are.
	localSSHShim := newLocalSSH(t.TempDir())
	sshCloneRoot := filepath.Join(temp, "ssh-clone-root")
	sshWorktree := worktree
	sshWorktree.SourceRepository = filepath.ToSlash(worktree.SourceRepository)
	sshWorktree.WorktreeRoot = filepath.ToSlash(sshCloneRoot)
	sshWorktree.Target = core.ManagedWorktreeTargetSsh{Destination: "remote-box", SSHArgs: []string{}}
	sshOutcome, err := restoreManagedCloneOriginDelta(localSSHShim, &sshWorktree, archivePath, &verified.Manifest, nil)
	requireNoError(t, err)
	if _, seeded := sshOutcome.(managedCloneRestoreOutcomeSeededForRemoteRestore); !seeded {
		t.Fatalf("SSH outcome = %T, want SeededForRemoteRestore", sshOutcome)
	}
	if _, err := os.Stat(filepath.Join(sshCloneRoot, ".git")); err != nil {
		t.Fatalf("the SSH clone has no .git: %v", err)
	}
	sshRelayRoot := filepath.Join(temp, "ssh-relay-root")
	sshHarnessHome := filepath.Join(temp, "ssh-harness-home")
	workspaceRoot := filepath.Dir(sshCloneRoot)
	primaryRoot := sshCloneRoot
	sshRestoreSpec := checkpoint.CheckpointRestoreSpec{
		ArchivePath:           archivePath,
		WorkspaceRoot:         workspaceRoot,
		ReportRoot:            nil,
		RelayRoot:             sshRelayRoot,
		HarnessHome:           sshHarnessHome,
		RestoreRepositories:   true,
		RestoreNative:         false,
		QueuePolicy:           checkpoint.QueueRestorePolicyDiscard,
		PrimaryRepositoryRoot: &primaryRoot,
	}
	requireNoError(t, os.MkdirAll(sshRelayRoot, 0o777))
	requireNoError(t, os.MkdirAll(sshHarnessHome, 0o777))
	requireNoError(t, checkpoint.RestoreCheckpoint(&sshRestoreSpec, checkpoint.SystemGit{}))
	if got := store.TestGit(sshCloneRoot, []string{"symbolic-ref", "--short", "HEAD"}); got != "feature/origin-seed" {
		t.Fatalf("SSH restored branch = %q, want feature/origin-seed", got)
	}
	content, err = os.ReadFile(filepath.Join(sshCloneRoot, "feature.txt"))
	requireNoError(t, err)
	if string(content) != "staged\n" {
		t.Fatalf("SSH feature.txt = %q, want staged", content)
	}
	content, err = os.ReadFile(filepath.Join(sshCloneRoot, "README.md"))
	requireNoError(t, err)
	if string(content) != "unstaged\n" {
		t.Fatalf("SSH README.md = %q, want unstaged", content)
	}
	if !strings.Contains(store.TestGit(sshCloneRoot, []string{"stash", "list"}), "saved stash") {
		t.Fatal("stash should be restored on SSH managed clone")
	}
	store.TestGit(sshCloneRoot, []string{"fsck", "--full"})

	// Legacy checkpoints still require base_commit in source_repository before
	// deleting a managed clone, so retiring with LegacySourceCommit must refuse
	// and leave the clone intact when source_repository is absent.
	originDeltaCheckpoint := core.CheckpointMetadata{
		CreatedAt:     "2026-11-21T00:00:00Z",
		ArchivePath:   archivePath,
		Sha256:        verified.ArchiveSha256,
		EventFrontier: 0,
	}
	if got := cloneRetirementPrerequisiteForCheckpoint(&originDeltaCheckpoint); got != cloneRetirementPrerequisiteNone {
		t.Fatalf("origin-delta prerequisite = %v, want None", got)
	}
	legacyCheckpoint := originDeltaCheckpoint
	legacyCheckpoint.ArchivePath = filepath.Join(temp, "legacy-or-unreadable.hel.zip")
	if got := cloneRetirementPrerequisiteForCheckpoint(&legacyCheckpoint); got != cloneRetirementPrerequisiteLegacySourceCommit {
		t.Fatalf("legacy prerequisite = %v, want LegacySourceCommit", got)
	}
	legacyError := retireCheckoutForTest(core.ProcessExecutor{}, &worktree, cloneRetirementPrerequisiteLegacySourceCommit)
	if legacyError == nil {
		t.Fatal("a legacy retirement succeeded without its source repository")
	}
	if !strings.Contains(legacyError.Error(), "verify clone recovery prerequisite") {
		t.Fatalf("expected legacy source prerequisite failure, got: %v", legacyError)
	}
	if _, err := os.Stat(worktreeRoot); err != nil {
		t.Fatal("failed legacy prerequisite check must leave the clone intact")
	}

	// Retiring after an OriginDelta checkpoint skips the source_repository
	// check and removes the managed clone even with source_repository absent.
	requireNoError(t, retireCheckoutForTest(core.ProcessExecutor{}, &worktree, cloneRetirementPrerequisiteForCheckpoint(&originDeltaCheckpoint)))
	requireDetachedClone(t, worktreeRoot)
}

func requireDetachedClone(t *testing.T, clone string) string {
	t.Helper()
	if _, err := os.Lstat(clone); !os.IsNotExist(err) {
		t.Fatalf("retired clone at %s: %v", clone, err)
	}
	paths, err := store.ListPendingTreeRemovals()
	requireNoError(t, err)
	if len(paths) != 1 || !strings.HasPrefix(paths[0], filepath.Join(filepath.Dir(clone), ".removing-"+filepath.Base(clone)+"-")) || !isDirectory(paths[0]) {
		t.Fatalf("pending removals = %v", paths)
	}
	return paths[0]
}

// Hard-won: 90fc17a2b: managed clone removal left files in owner-read-only directories.
func TestCloneRetirementRemovesReadOnlyDirectoriesWithoutFollowingSymlinks(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	clone := filepath.Join(temp, "managed clone")
	readOnly := filepath.Join(clone, "nested", "read only")
	outside := filepath.Join(temp, "outside")
	requireNoError(t, os.MkdirAll(readOnly, 0o777))
	requireNoError(t, os.Mkdir(outside, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(readOnly, "file"), []byte("remove me"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(outside, "file"), []byte("keep me"), 0o666))
	requireNoError(t, core.InstallDirectoryLink(outside, filepath.Join(readOnly, "link")))
	requireNoError(t, os.Chmod(outside, 0o500))
	requireNoError(t, os.Chmod(readOnly, 0o500))
	// The mode the platform gives `outside`: 0500 on Unix, read-only (0555)
	// on Windows, where a mode sets only the read-only attribute.
	before, err := os.Stat(outside)
	requireNoError(t, err)
	// Whatever happens, leave nothing the temporary directory cannot remove.
	t.Cleanup(func() {
		_ = os.Chmod(outside, 0o700)
		_ = os.Chmod(readOnly, 0o700)
	})
	worktree := core.ManagedWorktree{
		SourceRepository:       filepath.Join(temp, "source"),
		SourceProjectDirectory: filepath.Join(temp, "source"),
		WorktreeRoot:           clone,
		Branch:                 "main",
		BaseCommit:             nil,
		Target:                 core.ManagedWorktreeTargetLocal{},
		Kind:                   core.ManagedCheckoutKindClone,
	}

	requireNoError(t, retireCheckoutForTest(core.ProcessExecutor{}, &worktree, cloneRetirementPrerequisiteNone))
	retired := requireDetachedClone(t, clone)
	removed, err := targets.RemoveTreeOnManagedTarget(core.ProcessExecutor{}, worktree.Target, retired, "delete retired clone")
	requireNoError(t, err)
	if !removed {
		t.Fatal("missing retired tree")
	}
	info, err := os.Stat(outside)
	requireNoError(t, err)
	outsideMode := info.Mode().Perm()
	requireNoError(t, os.Chmod(outside, 0o700))
	if outsideMode != before.Mode().Perm() {
		t.Fatalf("outside mode = %o, want %o: the retirement changed a directory behind a link", outsideMode, before.Mode().Perm())
	}
	content, err := os.ReadFile(filepath.Join(outside, "file"))
	requireNoError(t, err)
	if string(content) != "keep me" {
		t.Fatalf("outside file = %q, want keep me", content)
	}
}

func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func TestScopedLinkedWorktreeRemovalPreservesSiblingsAndLockedRegistrations(t *testing.T) {
	temp := t.TempDir()
	source := filepath.Join(temp, "source")
	requireNoError(t, os.MkdirAll(source, 0o777))
	store.TestGit(source, []string{"init", "-b", "main"})
	store.TestGit(source, []string{"config", "user.name", "Test"})
	store.TestGit(source, []string{"config", "user.email", "test@example.com"})
	requireNoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("base\n"), 0o666))
	store.TestGit(source, []string{"add", "README.md"})
	store.TestGit(source, []string{"commit", "-m", "initial"})

	worktreesAdmin := filepath.Join(source, ".git/worktrees")

	// Create a prunable (missing-checkout) sibling and a locked missing-checkout sibling.
	prunableSibling := filepath.Join(temp, "sibling-prunable")
	store.TestGit(source, []string{"worktree", "add", "-b", "sibling-prunable", prunableSibling})
	prunableAdmin := filepath.Join(worktreesAdmin, "sibling-prunable")
	if !isDirectory(prunableAdmin) {
		t.Fatal("the prunable sibling has no admin directory")
	}
	requireNoError(t, os.RemoveAll(prunableSibling))

	lockedSibling := filepath.Join(temp, "sibling-locked")
	store.TestGit(source, []string{"worktree", "add", "-b", "sibling-locked", lockedSibling})
	store.TestGit(source, []string{"worktree", "lock", lockedSibling})
	lockedSiblingAdmin := filepath.Join(worktreesAdmin, "sibling-locked")
	if !isDirectory(lockedSiblingAdmin) {
		t.Fatal("the locked sibling has no admin directory")
	}
	requireNoError(t, os.RemoveAll(lockedSibling))

	makeWorktree := func(name string, branch string) core.ManagedWorktree {
		return core.ManagedWorktree{
			Kind:                   core.ManagedCheckoutKindWorktree,
			SourceProjectDirectory: source,
			SourceRepository:       source,
			WorktreeRoot:           filepath.Join(source, ".mj/worktrees", name),
			Branch:                 branch,
			Target:                 core.ManagedWorktreeTargetLocal{},
			BaseCommit:             nil,
		}
	}

	// Case 1: present checkout is removed without pruning siblings.
	present := makeWorktree("sess-present", "mj/sess-present")
	requireNoError(t, os.MkdirAll(filepath.Dir(present.WorktreeRoot), 0o777))
	store.TestGit(source, []string{"worktree", "add", "-b", present.Branch, present.WorktreeRoot})
	if !isDirectory(filepath.Join(worktreesAdmin, "sess-present")) {
		t.Fatal("the present checkout has no admin directory")
	}
	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, &present, BranchDispositionKeep))
	if _, err := os.Lstat(present.WorktreeRoot); err == nil {
		t.Fatal("the present checkout survived")
	}
	if _, err := os.Lstat(filepath.Join(worktreesAdmin, "sess-present")); err == nil {
		t.Fatal("the present checkout's admin directory survived")
	}
	if !isDirectory(prunableAdmin) {
		t.Fatal("prunable sibling admin dir must not be pruned")
	}
	if !isDirectory(lockedSiblingAdmin) {
		t.Fatal("locked sibling admin dir must not be pruned")
	}

	// Case 2: already-missing unlocked checkout removes only its own admin dir.
	missing := makeWorktree("sess-missing", "mj/sess-missing")
	requireNoError(t, os.MkdirAll(filepath.Dir(missing.WorktreeRoot), 0o777))
	store.TestGit(source, []string{"worktree", "add", "-b", missing.Branch, missing.WorktreeRoot})
	if !isDirectory(filepath.Join(worktreesAdmin, "sess-missing")) {
		t.Fatal("the missing checkout has no admin directory")
	}
	requireNoError(t, os.RemoveAll(missing.WorktreeRoot))
	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, &missing, BranchDispositionKeep))
	if _, err := os.Lstat(filepath.Join(worktreesAdmin, "sess-missing")); err == nil {
		t.Fatal("the missing checkout's admin directory survived")
	}
	if !isDirectory(prunableAdmin) {
		t.Fatal("prunable sibling admin dir must survive missing-checkout cleanup")
	}
	if !isDirectory(lockedSiblingAdmin) {
		t.Fatal("locked sibling admin dir must survive missing-checkout cleanup")
	}

	// Case 3: already-missing LOCKED checkout preserves its admin dir.
	missingLocked := makeWorktree("sess-locked", "mj/sess-locked")
	requireNoError(t, os.MkdirAll(filepath.Dir(missingLocked.WorktreeRoot), 0o777))
	store.TestGit(source, []string{"worktree", "add", "-b", missingLocked.Branch, missingLocked.WorktreeRoot})
	store.TestGit(source, []string{"worktree", "lock", missingLocked.WorktreeRoot})
	requireNoError(t, os.RemoveAll(missingLocked.WorktreeRoot))
	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, &missingLocked, BranchDispositionKeep))
	if !isDirectory(filepath.Join(worktreesAdmin, "sess-locked")) {
		t.Fatal("locked missing worktree admin dir must be preserved")
	}
	if !isDirectory(prunableAdmin) {
		t.Fatal("the prunable sibling admin dir was pruned")
	}
	if !isDirectory(lockedSiblingAdmin) {
		t.Fatal("the locked sibling admin dir was pruned")
	}
}
