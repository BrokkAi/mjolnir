// The tests of mj-controller/src/controller/worktree/tests.rs lines 1483-2117
// and 3241-3806.

package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
			switch {
			case branch != nil && slices.Contains(command.Args, "--short"):
				stdout = strings.TrimPrefix(*branch, "refs/heads/")
			case branch != nil:
				stdout = *branch
			default:
				return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte{}}, nil
			}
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
	executor := checkoutPositionExecutor(strings.Repeat("b", 40), ctlStr("mj/0123456789abcdef0123456789abcdef"))

	live, err := rawCheckoutPosition(&session, &config, directory, executor)
	requireNoError(t, err)
	notice, ok := rawCheckoutDivergenceNotice(directory, recordedRepository(strings.Repeat("a", 40), ctlStr("main")), &live)
	if !ok {
		t.Fatal("a moved checkout is reported")
	}

	if !strings.Contains(notice, directory) {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "aaaaaaaaaaaa (main)") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "bbbbbbbbbbbb (mj/0123456789abcdef0123456789abcdef)") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "while this session was stopped") {
		t.Fatalf("%s", notice)
	}
}

func TestARawCheckoutThatStayedPutGetsNoConversationLine(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	directory := *session.ProjectDirectory
	executor := checkoutPositionExecutor(strings.Repeat("a", 40), ctlStr("main"))

	live, err := rawCheckoutPosition(&session, &config, directory, executor)
	requireNoError(t, err)

	if notice, ok := rawCheckoutDivergenceNotice(directory, recordedRepository(strings.Repeat("a", 40), ctlStr("main")), &live); ok {
		t.Fatalf("a checkout that stayed put was reported: %q", notice)
	}
}

func TestARawCheckoutComparesFullBranchRefsForOriginDeltaCheckpoints(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	directory := *session.ProjectDirectory
	checkout := session.RecordCheckout()
	headCommit := strings.Repeat("a", 40)
	executor := checkoutPositionExecutor(headCommit, ctlStr("refs/heads/main"))
	live, err := rawCheckoutPositionWithCheckout(&session, checkout, &config, directory, true, executor)
	requireNoError(t, err)

	recorded := recordedRepository(headCommit, ctlStr("refs/heads/main"))
	if notice, ok := rawCheckoutDivergenceNotice(directory, recorded, &live); ok {
		t.Fatalf("the same full branch ref was reported: %q", notice)
	}

	recorded = recordedRepository(headCommit, ctlStr("refs/heads/other"))
	if _, ok := rawCheckoutDivergenceNotice(directory, recorded, &live); !ok {
		t.Fatal("a different full branch ref is reported")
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

	if !strings.Contains(notice, "cccccccccccc (detached)") {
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

	if conversion.source.FetchURL != FixtureFetchURL {
		t.Fatalf("fetch URL = %q, want %q", conversion.source.FetchURL, FixtureFetchURL)
	}
	if !slices.Equal(conversion.source.PushURLs, []string{FixtureFetchURL}) {
		t.Fatalf("push URLs = %v, want [%s]", conversion.source.PushURLs, FixtureFetchURL)
	}
	canonical, err := filepath.EvalSymlinks(checkout)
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
	checkpointTestsSkipOnWindows(t, "#1300: fails on a Windows controller")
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

	captured, err := captureLegacyRawCheckoutSnapshot(checkout, "project", &source, "project", checkpoint.SystemGit{})
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, captured.cleanup()) })

	if captured.repository.Metadata.Origin != FixtureFetchURL {
		t.Fatalf("origin = %q, want %q", captured.repository.Metadata.Origin, FixtureFetchURL)
	}
	if captured.repository.Metadata.HeadCommit != head {
		t.Fatalf("head commit = %q, want %q", captured.repository.Metadata.HeadCommit, head)
	}
	if branch := captured.repository.Metadata.Branch; branch == nil || *branch != "refs/heads/master" {
		t.Fatalf("branch = %v, want refs/heads/master", branch)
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
	if want := filepath.Join(workspace, filepath.Base(checkout)); preview.Destination != want {
		t.Fatalf("destination = %q, want %q", preview.Destination, want)
	}
}

func TestAConversionPreviewReportsAManagedWorktreeAsNotRetained(t *testing.T) {
	checkpointTestsSkipOnWindows(t, "#1292: a local managed checkout runs mkdir and requires POSIX paths")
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
	if want := filepath.Join(workspace, sessionID); preview.Destination != want {
		t.Fatalf("destination = %q, want %q", preview.Destination, want)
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

	if !strings.Contains(err.Error(), "submodule sub has uncommitted changes") {
		t.Fatalf("%v", err)
	}
	store.TestGit(filepath.Join(checkout, "sub"), []string{"checkout", "--", "nested/file.txt"})
	if _, err := rawConversionPreview(&session, &conversion, &FixtureRemoteExecutor{remote: remote}); err != nil {
		t.Fatalf("an unregistered gitlink never blocks the move: %v", err)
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
	if reason := err.Error(); !strings.Contains(reason, "on an SSH host") {
		t.Fatalf("%s", reason)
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

func TestUnmanagedRawSessionsRequireTheSameBareTargetKind(t *testing.T) {
	config := ResumeCompatibilityConfig()
	local := RawSessionOn("local-bare", "/home/dev/project")
	remote := RawSessionOn("ssh-bare", "/srv/project")

	if plan, err := client.ResumeCompatibility(&local, &config, "local-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("local on local-bare = (%v, %v), want InPlace", plan, err)
	}
	if plan, err := client.ResumeCompatibility(&remote, &config, "ssh-bare"); err != nil || plan != client.ResumePlanInPlace {
		t.Fatalf("remote on ssh-bare = (%v, %v), want InPlace", plan, err)
	}
	for _, row := range []struct {
		session *core.SessionRecord
		target  string
	}{{&local, "ssh-bare"}, {&remote, "local-bare"}} {
		_, err := client.ResumeCompatibility(row.session, &config, row.target)
		if err == nil {
			t.Fatalf("a raw session resumed on %s", row.target)
		}
		if reason := err.Error(); !strings.Contains(reason, "directly on its host") {
			t.Fatalf("%s", reason)
		}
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
