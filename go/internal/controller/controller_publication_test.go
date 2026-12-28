package controller

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestPublicationRetryWindow(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	workspace := core.CheckoutManagedWorkspace{}
	session := core.SessionRecord{
		State: core.SessionStateStopped, Project: &core.ProjectBundleSnapshot{},
		Checkpoint: &core.CheckpointMetadata{Sha256: strings.Repeat("1", 64)},
	}
	p := &core.PublicationAssessment{RecoverySHA256: session.PublicationSHA256(), State: core.PublicationStateUnknown}
	session.Publication = p
	for _, tc := range []struct {
		last string
		due  bool
	}{
		{"", true}, {"invalid", true}, {"2026-12-19T12:00:00Z", true},
		{"2026-12-17T12:00:00Z", true}, {"2026-12-17T12:00:01Z", false},
	} {
		p.CheckedAt = tc.last
		if NeedsPublicationCheck(&session, workspace, now) != tc.due {
			t.Errorf("check at %q should have due=%t", tc.last, tc.due)
		}
	}
	session.Project.NetworkSources = map[string]core.NetworkGitSource{"project": {FetchURL: "git@example.org:fixed.git"}}
	if !NeedsPublicationCheck(&session, workspace, now) || NeedsPublicationCheck(&session, core.CheckoutBorrowed{Checkout: workspace}, now) {
		t.Fatal("a repaired source must immediately qualify the owner alone")
	}
}

func TestPublicationUsesOnlyAvailableAdvertisedTips(t *testing.T) {
	source := CommittedRepository(t)
	saved := store.TestGit(source, []string{"rev-parse", "HEAD"})
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "new remote tip"})
	tip := store.TestGit(source, []string{"rev-parse", "HEAD"})
	missing := strings.Repeat("a", len(tip))
	refs := map[string]string{"refs/heads/master": tip, "refs/heads/unrelated": missing}
	check := func(head string) error {
		_, err := verifyPublishedRefs(core.ProcessExecutor{}, []publicationEvidence{{heads: []string{head}}}, refs, core.ManagedWorktreeTargetLocal{}, source)
		return err
	}
	requireNoError(t, check(saved))
	if check(strings.Repeat("b", len(tip))) == nil {
		t.Fatal("absent saved commit silently skipped")
	}
	delete(refs, "refs/heads/master")
	if check(saved) == nil {
		t.Fatal("unadvertised local branch proved publication")
	}
}

// sshHostExecutor runs an SSH command's remote line on this machine.
type sshHostExecutor struct{ core.ProcessExecutor }

func (e sshHostExecutor) local(command *core.CommandSpec) *core.CommandSpec {
	line := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
	if input, ok := command.SensitiveStdin(); ok {
		line = line.WithSensitiveStdin(input)
	}
	line.KeepStdinOpen = command.KeepStdinOpen
	return &line
}

func (e sshHostExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.ProcessExecutor.Execute(e.local(command))
}

func (e sshHostExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ProcessExecutor.ExecuteWithStdin(e.local(command), input)
}

// Hard-won: #2241: Git 2.43 rejects --no-lazy-fetch, so no publication check could finish.
func TestPublicationCheckNeverFetchesFromAPromisorRemote(t *testing.T) {
	origin := CommittedRepository(t)
	saved := store.TestGit(origin, []string{"rev-parse", "HEAD"})
	store.TestGit(origin, []string{"config", "uploadpack.allowFilter", "true"})
	store.TestGit(origin, []string{"config", "uploadpack.allowAnySHA1InWant", "true"})
	// A gitlink makes Git expect this commit from the remote (a "promised"
	// object) although the clone never receives it.
	promised := store.TestGit(origin, []string{"commit-tree", "HEAD^{tree}", "-m", "promised tip"})
	store.TestGit(origin, []string{"update-index", "--add", "--cacheinfo", "160000," + promised + ",linked"})
	store.TestGit(origin, []string{"commit", "-m", "fetched tip"})
	fetched := store.TestGit(origin, []string{"rev-parse", "HEAD"})
	clone := filepath.Join(t.TempDir(), "clone")
	// A drive path follows a third slash in a file URL: file:///C:/...
	url := "file:///" + strings.TrimPrefix(filepath.ToSlash(origin), "/")
	store.TestGit(origin, []string{"clone", "--no-checkout", "--filter=blob:none", url, clone})
	// A repository may allow the protocol explicitly.
	store.TestGit(clone, []string{"config", "protocol.file.allow", "always"})
	store.TestGit(origin, []string{"commit", "--allow-empty", "-m", "tip the clone never fetched"})
	absent := store.TestGit(origin, []string{"rev-parse", "HEAD"})
	refs := map[string]string{"refs/heads/master": fetched, "refs/heads/new": absent, "refs/heads/promised": promised}
	packs := func() int {
		found, err := filepath.Glob(filepath.Join(clone, ".git/objects/pack/*.pack"))
		requireNoError(t, err)
		return len(found)
	}
	before := packs()
	check := func(executor core.CommandExecutor, target core.ManagedWorktreeTarget) {
		t.Helper()
		_, err := verifyPublishedRefs(executor, []publicationEvidence{{heads: []string{saved}}}, refs, target, clone)
		requireNoError(t, err)
		_, err = verifyPublishedRefs(executor, []publicationEvidence{{heads: []string{saved, promised}}}, map[string]string{"refs/heads/master": fetched}, target, clone)
		if err == nil {
			t.Fatal("an absent saved commit was skipped")
		}
		if packs() != before {
			t.Fatal("the publication check downloaded objects")
		}
	}
	check(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{})
	if runtime.GOOS != "windows" {
		check(sshHostExecutor{}, core.ManagedWorktreeTargetSsh{Destination: "host.test"})
	}
}

// strictRevListExecutor fails the test on an input line that `rev-list
// --stdin` refuses before Git 2.42 (#2256), whichever Git runs the test.
type strictRevListExecutor struct {
	core.CommandExecutor
	t *testing.T
}

func (e strictRevListExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	data, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "-") {
			e.t.Errorf("Git before 2.42 refuses the input line %q", line)
		}
	}
	return e.CommandExecutor.ExecuteWithStdin(command, strings.NewReader(string(data)))
}

// #2262: one argument per branch tip overflowed the 128 KiB that Linux allows
// for an SSH command line and the 32,767 characters of a Windows one.
func TestPublicationCheckWithThousandsOfBranches(t *testing.T) {
	source := CommittedRepository(t)
	saved := store.TestGit(source, []string{"rev-parse", "HEAD"})
	var stream strings.Builder
	const branches = 4000
	for i := range branches {
		fmt.Fprintf(&stream, "commit refs/heads/b%d\ncommitter t <t@example.test> %d +0000\ndata 0\nfrom %s\n\n", i, 1700000000+i, saved)
	}
	imported := core.NewCommandSpec("git", []string{"-C", source, "fast-import", "--quiet"})
	output, err := core.ProcessExecutor{}.ExecuteWithStdin(&imported, strings.NewReader(stream.String()))
	requireNoError(t, err)
	if output.Status != 0 {
		t.Fatalf("fast-import: %s", output.Stderr)
	}
	refs := map[string]string{}
	for _, line := range rustLines(store.TestGit(source, []string{"for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/b*"})) {
		oid, name, _ := strings.Cut(line, " ")
		refs[name] = oid
	}
	if len(refs) != branches {
		t.Fatalf("%d branches", len(refs))
	}
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "never pushed"})
	unpublished := store.TestGit(source, []string{"rev-parse", "HEAD"})
	check := func(executor core.CommandExecutor, target core.ManagedWorktreeTarget) {
		t.Helper()
		verify := func(heads ...string) error {
			_, err := verifyPublishedRefs(strictRevListExecutor{executor, t}, []publicationEvidence{{heads: heads}}, refs, target, source)
			return err
		}
		if err := verify(saved); err != nil {
			t.Errorf("published: %.200s", err.Error())
		}
		if err := verify(saved, unpublished); err == nil || !strings.Contains(err.Error(), "not confirmed on the remote") {
			t.Errorf("unpublished: %.200v", err)
		}
		if err := verify(saved, strings.Repeat("b", len(saved))); err == nil || !strings.Contains(err.Error(), "status 128") {
			t.Errorf("absent: %.200v", err)
		}
	}
	check(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{})
	if runtime.GOOS != "windows" {
		check(sshHostExecutor{}, core.ManagedWorktreeTargetSsh{Destination: "host.test"})
	}
}

func TestPublicationRequiresEveryWorkspaceRepository(t *testing.T) {
	// Route the two accepted URLs to separate repositories with no network.
	const one, two = "git@one.invalid:test/one.git", "git@two.invalid:test/two.git"
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	t.Setenv("GIT_SSH_COMMAND", `sh -c 'case "$*" in *one.invalid*) exec git upload-pack "$PUB_ONE";; *two.invalid*) exec git upload-pack "$PUB_TWO";; *) exit 1;; esac' fixture`)
	a, b := CommittedRepository(t), CommittedRepository(t)
	t.Setenv("PUB_ONE", a)
	t.Setenv("PUB_TWO", b)
	store.TestGit(a, []string{"commit", "--allow-empty", "-m", "only on first"})
	first := store.TestGit(a, []string{"rev-parse", "HEAD"})
	second := store.TestGit(b, []string{"rev-parse", "HEAD"})
	session := core.SessionRecord{Project: &core.ProjectBundleSnapshot{
		Bundle:         core.ProjectBundle{PrimaryRepo: "a", Repositories: []core.ProjectRepository{{ID: "a", Local: &a}, {ID: "b", Local: &b}}},
		NetworkSources: map[string]core.NetworkGitSource{"a": {FetchURL: one}, "b": {FetchURL: two}},
	}}
	delta := &core.WorkspaceSnapshotMetadata{OriginURL: ctlStr(two), Head: core.SnapshotHead{Commit: second}}
	archive := &verifiedResumeArchive{Manifest: core.ArchiveManifest{
		Bundle: core.BundleManifest{PrimaryRepository: "a"},
		Repositories: []core.RepositoryManifest{
			{Metadata: core.RepositoryMetadata{ID: "a", Origin: one, HeadCommit: first}, CommittedBundlePath: "a.bundle"},
			{Metadata: core.RepositoryMetadata{ID: "b", OriginDelta: delta}},
		},
	}}
	check := func(want bool) {
		t.Helper()
		var result core.PublicationAssessment
		err := checkPublicationCopies(t.Context(), &session, core.CheckoutManagedWorkspace{}, []restoreCandidate{{archive: archive}}, &result)
		if ok := err == nil && !result.Dirty && !result.Stashed && result.SourceTags == nil; ok != want {
			t.Fatalf("workspace proof=%t, want %t, err=%v, result=%+v", ok, want, err, result)
		}
	}
	check(true)
	delta.Head.Commit = first
	check(false)
	delta.Head.Commit = second
	delta.HasUncommittedState = true
	check(false)
	delta.HasUncommittedState = false
	delta.Refs = map[string]string{"refs/tags/private": second}
	check(false)
	delta.Refs = nil
	session.Project.NetworkSources["b"] = core.NetworkGitSource{FetchURL: two, PushURLs: []string{one}}
	check(false)
	session.Project.NetworkSources["b"] = core.NetworkGitSource{FetchURL: two}
	archive.Manifest.Repositories[1].Metadata.ID = "a"
	check(false)
	archive.Manifest.Repositories = archive.Manifest.Repositories[:1]
	check(false)
	if !sameWorkspaceURL("git@github.com:Test/Repo.git", "https://github.com/test/repo") ||
		sameWorkspaceURL("http://github.com/test/repo", "https://github.com/test/repo") ||
		sameWorkspaceURL("git@github.com:fork/repo", "https://github.com/test/repo") ||
		sameWorkspaceURL("ssh://git@github.com:22/test/repo", "https://github.com/test/repo") {
		t.Fatal("only equivalent default GitHub endpoints should match")
	}
}

func publicationClone(t *testing.T) core.SessionRecord {
	t.Helper()
	t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	source, origin := CommittedRepository(t), t.TempDir()
	store.TestGit(origin, []string{"init", "--bare", "--initial-branch=master"})
	store.TestGit(source, []string{"remote", "add", "origin", origin})
	store.TestGit(source, []string{"push", "-u", "origin", "master"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	id := "0123456789abcdef0123456789abcdef"
	root := filepath.Join(source, ".mj/clones", id)
	session := RawSessionOn("localhost", root)
	session.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           root,
		Branch:                 "master",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &base,
	}
	return session
}

func checkPublication(t *testing.T, session *core.SessionRecord, want core.PublicationState) core.PublicationAssessment {
	t.Helper()
	config := core.DefaultConfig()
	result, err := AssessPublication(t.Context(), session, session.RecordCheckout(), &config)
	requireNoError(t, err)
	if result.State != want || result.RecoverySHA256 != session.PublicationSHA256() || result.CheckedAt == "" {
		reason := ""
		if result.Reason != nil {
			reason = *result.Reason
		}
		t.Fatalf("assessment = %+v (%s), want %s for %s", result, reason, want, session.RecoverySHA256())
	}
	return result
}

// Hard-won: plan review of d8b2a19: legacy publication reader judged OriginDelta archives by empty legacy fields
func TestStoppedOriginDeltaWithStagedChangesAtAPublishedHead(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	PublicationTestDeltaArchive(t.TempDir(), &session)
	checkPublication(t, &session, core.PublicationStatePublished)
	requireNoError(t, os.WriteFile(filepath.Join(source, "nested/file.txt"), []byte("staged draft\n"), 0o666))
	store.TestGit(source, []string{"add", "nested/file.txt"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	if !checkPublication(t, &session, core.PublicationStateUnpublished).Dirty {
		t.Fatal("staged changes were missed")
	}
}

func TestPublicationFollowsRemoteAncestryButRequiresTheSavedTag(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	store.TestGit(source, []string{"tag", "keep"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	// A pushed commit doesn't prove that its local tag was published.
	checkPublication(t, &session, core.PublicationStateUnknown)
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "advance master"})
	store.TestGit(source, []string{"push", "origin", "master", "refs/tags/keep"})
	checkPublication(t, &session, core.PublicationStatePublished)
	store.TestGit(source, []string{"push", "--force", "origin", "HEAD:refs/tags/keep"})
	checkPublication(t, &session, core.PublicationStateUnknown)
}

func TestPublicationIgnoresLocalReplacementAncestry(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "published tip"})
	store.TestGit(source, []string{"push"})
	store.TestGit(source, []string{"checkout", "-b", "private", "HEAD~1"})
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "local work"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	// A replacement in the source checkout makes private look like
	// an ancestor of master without publishing it to the remote.
	store.TestGit(source, []string{"replace", "--graft", "master", "private"})
	store.TestGit(source, []string{"merge-base", "--is-ancestor", "private", "master"})
	checkPublication(t, &session, core.PublicationStateUnknown)

	// Git still reads legacy grafts even with --no-replace-objects.
	store.TestGit(source, []string{"replace", "-d", "master"})
	tip := store.TestGit(source, []string{"rev-parse", "master"})
	local := store.TestGit(source, []string{"rev-parse", "private"})
	info := filepath.Join(source, ".git", "info")
	requireNoError(t, os.MkdirAll(info, 0o755))
	requireNoError(t, os.WriteFile(filepath.Join(info, "grafts"), []byte(tip+" "+local+"\n"), 0o600))
	checkPublication(t, &session, core.PublicationStateUnknown)
}

func TestPublicationRejectsAmbiguousOrigin(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	origin := store.TestGit(source, []string{"remote", "get-url", "origin"})
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "absent from saved origin"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	// ls-remote contacts the first URL, while config --get returns the last.
	other := t.TempDir()
	store.TestGit(other, []string{"init", "--bare"})
	store.TestGit(source, []string{"push", other, "master"})
	store.TestGit(source, []string{"remote", "set-url", "origin", other})
	store.TestGit(source, []string{"remote", "set-url", "--add", "origin", origin})
	checkPublication(t, &session, core.PublicationStateUnknown)
}

func TestPublicationKeepsEditsInLinkedWorktrees(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	linked := filepath.Join(t.TempDir(), "linked")
	store.TestGit(source, []string{"worktree", "add", "-b", "lane", linked, "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(linked, "nested/file.txt"), []byte("linked draft\n"), 0o666))
	PublicationTestDeltaArchive(t.TempDir(), &session)
	if !checkPublication(t, &session, core.PublicationStateUnpublished).Dirty {
		t.Fatal("local changes in a linked worktree were missed")
	}
}

// Hard-won: #2517: a branch with no commit has no HEAD to look for on the remote.
func TestPublicationOfABranchWithNoCommitDependsOnTheOtherBranches(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	store.TestGit(source, []string{"symbolic-ref", "HEAD", "refs/heads/pages"})
	store.TestGit(source, []string{"rm", "-r", "-q", "-f", "."})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	checkPublication(t, &session, core.PublicationStatePublished)
	// An import writes the other archive format.
	importArchive := func() {
		imported, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, source, &checkpoint.GitCollectionSpec{
			ID: "project", RelativeDestination: "project", History: checkpoint.GitHistoryModeDeltaFrom("master"),
		})
		requireNoError(t, err)
		input := CheckpointArchiveInput(session.ID, 0, []checkpoint.RepositorySnapshot{imported}, nil)
		record := WriteCheckpointArchiveInput(t.TempDir(), session.ID, input)
		session.Checkpoint = &record
	}
	importArchive()
	checkPublication(t, &session, core.PublicationStatePublished)
	// So can a linked worktree inside the checkout.
	store.TestGit(source, []string{"worktree", "add", "-q", "--detach", "nested", "master"})
	store.TestGit(filepath.Join(source, "nested"), []string{"switch", "-q", "--orphan", "lane"})
	importArchive()
	checkPublication(t, &session, core.PublicationStatePublished)
	commit := store.TestGit(source, []string{"commit-tree", "master^{tree}", "-p", "master", "-m", "not pushed"})
	store.TestGit(source, []string{"branch", "topic", commit})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	checkPublication(t, &session, core.PublicationStateUnknown)
}

func TestPublicationRequiresTheSavedSubmodulePosition(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	source := session.ManagedWorktree.SourceRepository
	module := CommittedRepository(t)
	store.TestGit(module, []string{"commit", "--allow-empty", "-m", "new module tip"})
	store.TestGit(source, []string{"-c", "protocol.file.allow=always", "submodule", "add", module, "sub"})
	store.TestGit(source, []string{"commit", "-am", "pin module"})
	store.TestGit(source, []string{"push"})
	// Both commits are on the module remote, but the suspended checkout
	// points to a different commit than the published parent records.
	store.TestGit(filepath.Join(source, "sub"), []string{"checkout", "--detach", "HEAD~1"})
	PublicationTestDeltaArchive(t.TempDir(), &session)
	if !checkPublication(t, &session, core.PublicationStateUnpublished).Dirty {
		t.Fatal("submodule position diverged from the published parent")
	}
}

func TestPublicationChecksTheArchiveEvenWhenResumeChoosesTheMirror(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() { requireNoError(t, writer.Shutdown()) })
	session := publicationClone(t)
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	requireNoError(t, store.SaveState(&state))
	source := session.ManagedWorktree.SourceRepository
	manifest := PublicationTestMirror(&session)
	body := mustMarshalManifest(t, &manifest)
	// An upgraded store may have only the inline manifest. Restore it
	// without a manifest file, then replace it with a disk publication.
	_, err := store.DatabaseWriterExecute(writer.Writer(), "seed legacy mirror", func(conn *store.Connection) (bool, error) {
		_, err := conn.Exec(`INSERT INTO session_mirrors
			(session_id,generation,capture_ordinal,published_at,build_dir,manifest_json)
			VALUES (?1,1,0,'2026-01-01T00:00:00Z','legacy',?2)`, session.ID, body)
		return true, err
	})
	requireNoError(t, err)
	config := core.DefaultConfig()
	legacy, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if requireMirrorSource(t, legacy).ManifestSHA256 != store.MirrorManifestSHA256([]byte(body)) {
		t.Fatal("legacy restore identity changed")
	}
	publishTestGeneration(t, session.ID, 2, "build", body)
	record, err := store.ReadDurableSessionRecord(session.ID)
	requireNoError(t, err)
	checkPublication(t, record, core.PublicationStateUnknown)
	sealed, err := store.DatabaseWriterExecute(writer.Writer(), "seal test mirror", func(conn *store.Connection) (bool, error) {
		return store.SealPublishedGeneration(conn, session.ID, 2)
	})
	requireNoError(t, err)
	if !sealed {
		t.Fatal("mirror was not sealed")
	}
	record, err = store.ReadDurableSessionRecord(session.ID)
	requireNoError(t, err)
	checkPublication(t, record, core.PublicationStatePublished)

	// Both copies are discarded together. A clean, newer mirror cannot
	// authorize losing a stash held only by the older archive.
	requireNoError(t, os.WriteFile(filepath.Join(source, "nested/file.txt"), []byte("only in stash\n"), 0o600))
	store.TestGit(source, []string{"stash", "push", "-m", "draft"})
	PublicationTestDeltaArchive(t.TempDir(), record)
	record.Checkpoint.CreatedAt = "2000-01-01T00:00:00Z"
	selection, err := selectRestoreSource(record, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	if !checkPublication(t, record, core.PublicationStateUnpublished).Stashed {
		t.Fatal("stash held by older archive was missed")
	}
	// A different encoding of the same JSON still violates the sealed
	// identity. Only unpinned Resume may fall back to the valid archive.
	path := filepath.Join(core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "build"), "manifest.json")
	data, err := os.ReadFile(path)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(path, append(data, ' '), 0o600))
	selection, err = selectRestoreSource(record, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, selection)
	checkPublication(t, record, core.PublicationStateUnknown)
	if _, err := selectRestoreSource(record, &config, restoreScopeFullRestore, &record.PublishedMirror.Generation); err == nil {
		t.Fatal("pinned restore accepted a changed manifest")
	}
	requireNoError(t, os.WriteFile(path, data, 0o600))
	requireNoError(t, os.WriteFile(record.Checkpoint.ArchivePath, []byte("damaged"), 0o600))
	selection, err = selectRestoreSource(record, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	checkPublication(t, record, core.PublicationStateUnknown)
}

func TestRetainedClonePublicationRechecksRemoteAndUncommittedFiles(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		session := publicationClone(t)
		checkout := session.ManagedWorktree
		archiveDir := t.TempDir()
		requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, checkout, nil, primaryCheckoutRequirementAny, nil))
		assess := func(want core.PublicationState) core.PublicationAssessment {
			snapshot, err := checkpoint.CollectGitSnapshot(
				checkpoint.SystemGit{},
				checkout.WorktreeRoot,
				&checkpoint.GitCollectionSpec{
					ID:                  "project",
					RelativeDestination: "project",
					History:             checkpoint.GitHistoryModeCloneFrom(*checkout.BaseCommit),
					OriginOverride:      nil,
				},
			)
			requireNoError(t, err)
			input := CheckpointArchiveInput(session.ID, 0, []checkpoint.RepositorySnapshot{snapshot}, nil)
			checkpointArg := WriteCheckpointArchiveInput(archiveDir, session.ID, input)
			session.Checkpoint = &checkpointArg
			return checkPublication(t, &session, want)
		}
		assess(core.PublicationStatePublished)
		requireNoError(t, os.WriteFile(filepath.Join(checkout.WorktreeRoot, "nested/file.txt"), []byte("new work\n"), 0o666))
		store.TestGit(checkout.WorktreeRoot, []string{"commit", "-am", "new work"})
		assess(core.PublicationStateUnknown)
		store.TestGit(checkout.WorktreeRoot, []string{"push"})
		assess(core.PublicationStatePublished)
		separatePush := t.TempDir()
		store.TestGit(separatePush, []string{"init", "--bare", "--initial-branch=master"})
		store.TestGit(checkout.WorktreeRoot, []string{"config", "remote.origin.pushurl", separatePush})
		assess(core.PublicationStateUnknown)
		store.TestGit(checkout.WorktreeRoot, []string{"push"})
		assess(core.PublicationStateUnknown)
		requireNoError(t, os.WriteFile(filepath.Join(checkout.WorktreeRoot, "new-untracked.txt"), []byte("draft\n"), 0o666))
		dirty := assess(core.PublicationStateUnpublished)
		if !dirty.Dirty {
			t.Fatal("an untracked file is not dirty")
		}
		store.TestGit(checkout.WorktreeRoot, []string{"stash", "push", "--include-untracked", "-m", "draft"})
		stashed := assess(core.PublicationStateUnpublished)
		if !stashed.Stashed {
			t.Fatal("a stash is not stashed")
		}
	})
}

func TestClonePublicationWorkerProbe(t *testing.T) {
	clone := publicationClone(t).ManagedWorktree
	source := clone.SourceRepository
	origin := store.TestGit(source, []string{"remote", "get-url", "origin"})
	check := func(t *testing.T, executor core.CommandExecutor, target core.ManagedWorktreeTarget) {
		cmd := publicationProbeCommand(target, core.TestWorkerExecutable(), source, origin, false)
		if strings.Contains(strings.Join(cmd.Args, " "), origin) {
			t.Fatal("origin traveled in argv")
		}
		out, err := executor.Execute(&cmd)
		requireNoError(t, err)
		if out.Status != 0 || strings.TrimSpace(string(out.Stdout)) != *clone.BaseCommit+"\trefs/heads/master" {
			t.Fatalf("publication probe exited %d, stdout %q, stderr %q", out.Status, out.Stdout, out.Stderr)
		}
		store.TestGit(source, []string{"remote", "set-url", "origin", "https://user:secret@example.invalid/repo"})
		defer store.TestGit(source, []string{"remote", "set-url", "origin", origin})
		out, err = executor.Execute(&cmd)
		requireNoError(t, err)
		if out.Status == 0 || len(out.Stdout) != 0 || strings.Contains(string(out.Stderr), "secret") {
			t.Fatal("a mismatched credential-bearing source was accepted or exposed")
		}
	}
	t.Run("local", func(t *testing.T) { check(t, core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}) })
	if runtime.GOOS != "windows" {
		t.Run("ssh", func(t *testing.T) {
			check(t, sshHostExecutor{}, core.ManagedWorktreeTargetSsh{Destination: "host.test"})
		})
	}
}

type publicationProbeObserver struct {
	core.CommandExecutor
	t *testing.T
}

const publicationSecret = "publication-secret-sentinel"

func (e publicationProbeObserver) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	out, err := e.CommandExecutor.Execute(cmd)
	for _, value := range []string{strings.Join(cmd.Args, " "), string(out.Stdout), string(out.Stderr), fmt.Sprint(err)} {
		if strings.Contains(value, publicationSecret) {
			e.t.Fatal("publication worker exposed a credential")
		}
	}
	return out, err
}

func TestPublicationProbeFailureReasons(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	const credentialURL = "https://user:" + publicationSecret + "@example.invalid/repo"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"changed", []string{"config", "remote.origin.url", credentialURL}, "source origin changed since checkpoint"},
		{"multiple", []string{"config", "--add", "remote.origin.url", credentialURL}, "source lacks a single origin URL"},
		{"missing", []string{"config", "--unset-all", "remote.origin.url"}, "source lacks a single origin URL"},
		{"unreadable", nil, "could not verify source origin"},
		{"transport", []string{"config", "remote.origin.uploadpack", "echo " + credentialURL + " >&2; exit 1 #"}, "could not read published Git refs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := publicationClone(t)
			source := session.ManagedWorktree.SourceRepository
			origin := store.TestGit(source, []string{"remote", "get-url", "origin"})
			PublicationTestDeltaArchive(t.TempDir(), &session)
			if tc.args == nil {
				// A malformed include fails even when the test runs as root.
				bad := filepath.Join(t.TempDir(), publicationSecret)
				requireNoError(t, os.WriteFile(bad, []byte("[broken\n"), 0o600))
				store.TestGit(source, []string{"config", "include.path", filepath.ToSlash(bad)})
			} else {
				store.TestGit(source, tc.args)
			}

			result := checkPublication(t, &session, core.PublicationStateUnknown)
			if result.Reason == nil {
				t.Fatal("missing assessment reason")
			}
			if *result.Reason != tc.want {
				t.Errorf("assessment reason = %q, want %q", *result.Reason, tc.want)
			}
			check := func(t *testing.T, executor core.CommandExecutor, target core.ManagedWorktreeTarget) {
				cmd := publicationProbeCommand(target, core.TestWorkerExecutable(), source, origin, false)
				_, err := clonePublicationRefs(publicationProbeObserver{executor, t}, cmd)
				if err == nil || err.Error() != tc.want {
					t.Errorf("probe error = %v, want %q", err, tc.want)
				}
			}
			t.Run("local", func(t *testing.T) { check(t, core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}) })
			if runtime.GOOS != "windows" {
				t.Run("ssh", func(t *testing.T) {
					check(t, sshHostExecutor{}, core.ManagedWorktreeTargetSsh{Destination: "host.test"})
				})
			}
		})
	}
}
