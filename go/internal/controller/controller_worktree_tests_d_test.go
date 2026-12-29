// The tests of mj-controller/src/controller/worktree/tests.rs lines 3807-4837.

package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// worktreeTestsCanonicalIdle is the canonical session of an idle session with
// an empty conversation.
func worktreeTestsCanonicalIdle(eventFrontier uint64, digest string, lastActivityAtMs *int64) core.CanonicalSessionSnapshot {
	return core.CanonicalSessionSnapshot{
		UncertainSteering:    nil,
		PendingPromptContext: nil,
		CommandLedger:        nil,
		AssessmentState:      nil,
		NotificationStack:    nil,
		NativeUseEvidence:    nil,
		EventFrontier:        eventFrontier,
		EventFrontierDigest:  digest,
		Session: core.CanonicalSessionState{
			Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
			LastActivityAtMs: lastActivityAtMs,
			SessionTitle:     nil,
			Configuration:    core.SessionConfiguration{},
		},
		Transcript:    []core.CanonicalTranscriptItem{},
		QueuedPrompts: []core.CanonicalQueuedPrompt{},
		Mailbox:       nil,
	}
}

// worktreeTestsArchiveInput is the archive these tests write: one local-bare
// target, a bundle named bundleID, and the given repositories.
func worktreeTestsArchiveInput(session core.SessionManifest, bundleID string, canonical core.CanonicalSessionSnapshot, repositories []checkpoint.RepositorySnapshot) checkpoint.ArchiveInput {
	return checkpoint.ArchiveInput{
		Session: session,
		Target: core.TargetManifest{
			TemplateID: "local-bare",
			TargetKind: "local-bare",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                bundleID,
			PrimaryRepository: bundleID,
		},
		CanonicalSession: canonical,
		NativeArtifacts:  []core.NativeArtifact{},
		Repositories:     repositories,
	}
}

func TestLegacyLinkedWorktreeOriginDeltaCaptureAndRestoreAsClone(t *testing.T) {
	for _, withOrigin := range []bool{true, false} {
		temp := t.TempDir()
		source := filepath.Join(temp, "source")
		requireNoError(t, os.MkdirAll(source, 0o777))
		store.TestGit(source, []string{"init", "-b", "main"})
		store.TestGit(source, []string{"config", "user.name", "Test"})
		store.TestGit(source, []string{"config", "user.email", "test@example.com"})
		requireNoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("base\n"), 0o666))
		store.TestGit(source, []string{"add", "README.md"})
		store.TestGit(source, []string{"commit", "-m", "initial"})

		if withOrigin {
			origin := filepath.Join(temp, "origin.git")
			store.TestGit(temp, []string{"clone", "--bare", source, origin})
			store.TestGit(source, []string{"remote", "add", "origin", origin})
			store.TestGit(source, []string{"fetch", "origin"})
		}

		// Create an unrelated branch and a repo-global stash in the source repo.
		store.TestGit(source, []string{"branch", "unrelated-source-branch"})
		requireNoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("stashed in source\n"), 0o666))
		store.TestGit(source, []string{"stash", "push", "-m", "source global stash"})

		// Create a legacy linked worktree for the session.
		sessionID := "0123456789abcdef0123456789abcdef"
		worktreeRoot := filepath.Join(source, ".mj/worktrees", sessionID)
		requireNoError(t, os.MkdirAll(filepath.Dir(worktreeRoot), 0o777))
		store.TestGit(source, []string{"worktree", "add", "-b", "mj/" + sessionID, worktreeRoot})
		requireNoError(t, os.WriteFile(filepath.Join(worktreeRoot, "session.txt"), []byte("committed\n"), 0o666))
		store.TestGit(worktreeRoot, []string{"add", "session.txt"})
		store.TestGit(worktreeRoot, []string{"commit", "-m", "session commit"})
		requireNoError(t, os.WriteFile(filepath.Join(worktreeRoot, "README.md"), []byte("unstaged edit\n"), 0o666))

		legacyWorktree := core.ManagedWorktree{
			Kind:                   core.ManagedCheckoutKindWorktree,
			SourceProjectDirectory: source,
			SourceRepository:       source,
			WorktreeRoot:           worktreeRoot,
			Branch:                 "mj/" + sessionID,
			Target:                 core.ManagedWorktreeTargetLocal{},
			BaseCommit:             nil,
		}
		if !legacyWorktree.UsesOriginDeltaSuspend() {
			t.Fatal("a legacy linked worktree does not suspend as an origin delta")
		}

		var originOverride *string
		if override, ok := managedOriginOverride(&legacyWorktree); ok {
			originOverride = &override
		}
		if withOrigin {
			if originOverride != nil {
				t.Fatalf("origin override = %q, want none", *originOverride)
			}
		} else if originOverride == nil || *originOverride != source {
			t.Fatalf("origin override = %v, want %q", originOverride, source)
		}

		// Capture OriginDelta from the linked worktree.
		packPath := filepath.Join(temp, "workspace.pack")
		input, err := checkpoint.ManagedCloneSnapshotInput("workspace", worktreeRoot, nil, packPath, originOverride)
		requireNoError(t, err)
		captured, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{input}, checkpoint.SessionCaptureConsent{})
		requireNoError(t, err)
		snapshot, ok := captured.Repositories["workspace"]
		if !ok {
			t.Fatal("the capture has no workspace repository")
		}
		if snapshot.Metadata.OriginURL == nil {
			t.Fatal("the capture has no origin URL")
		}
		originURL := *snapshot.Metadata.OriginURL

		archivePath := filepath.Join(temp, "worktree-origin-delta.hel.zip")
		branch := "mj/" + sessionID
		originDelta := snapshot.Metadata
		archiveInput := worktreeTestsArchiveInput(
			core.SessionManifest{
				ID:              sessionID,
				Title:           "worktree origin-delta",
				HarnessKind:     core.HarnessKindCodex,
				ProfileID:       "codex",
				NativeSessionID: "",
				CreatedAt:       "2026-11-21T00:00:00Z",
				CheckpointedAt:  "2026-11-21T00:00:00Z",
				HelVersion:      "",
				RelayVersion:    "",
				AdapterVersion:  "",
			},
			"workspace",
			worktreeTestsCanonicalIdle(0, strings.Repeat("0", 64), nil),
			[]checkpoint.RepositorySnapshot{{
				Metadata: core.RepositoryMetadata{
					ID:                     "workspace",
					RelativeDestination:    "workspace",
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
				OriginDeltaPack:   snapshot.Pack,
				CommittedBundle:   []byte{},
				StagedPatch:       []byte{},
				UnstagedPatch:     []byte{},
				UntrackedTar:      []byte{},
				OperationPayloads: nil,
				LinkedWorktrees:   []checkpoint.LinkedWorktreeSnapshot{},
			}},
		)
		_, err = checkpoint.WriteArchiveAtomic(archivePath, &archiveInput)
		requireNoError(t, err)
		usesOriginDelta, err := checkpoint.CheckpointArchiveUsesOriginDelta(archivePath)
		requireNoError(t, err)
		if !usesOriginDelta {
			t.Fatal("the archive does not use an origin delta")
		}

		// Retire the linked worktree via scoped removal.
		requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, &legacyWorktree, BranchDispositionKeep))
		if _, err := os.Stat(worktreeRoot); err == nil {
			t.Fatal("the retired worktree still exists")
		}

		// Even if the retained session branch is subsequently deleted and
		// pruned from the source repository, the OriginDelta pack must carry
		// the session's commits independently so restore still recovers them.
		store.TestGit(source, []string{"branch", "-D", "mj/" + sessionID})
		store.TestGit(source, []string{"reflog", "expire", "--expire=now", "--all"})
		store.TestGit(source, []string{"gc", "--prune=now"})

		// Restore into a fresh ManagedCheckoutKind::Clone (matching in-place resume upgrade).
		upgradedClone := legacyWorktree
		upgradedClone.Kind = core.ManagedCheckoutKindClone
		upgradedClone.WorktreeRoot = filepath.Join(source, ".mj/clones", sessionID)
		upgradedClone.BaseCommit = nil
		manifest, err := checkpoint.ReadCheckpointManifest(archivePath)
		requireNoError(t, err)
		_, err = restoreManagedCloneOriginDelta(core.ProcessExecutor{}, &upgradedClone, archivePath, &manifest, nil)
		requireNoError(t, err)

		if got := store.TestGit(upgradedClone.WorktreeRoot, []string{"branch", "--show-current"}); got != "mj/"+sessionID {
			t.Fatalf("branch = %q, want %q", got, "mj/"+sessionID)
		}
		session, err := os.ReadFile(filepath.Join(upgradedClone.WorktreeRoot, "session.txt"))
		requireNoError(t, err)
		if string(session) != "committed\n" && string(session) != "committed\r\n" {
			t.Fatalf("session.txt = %q", session)
		}
		readme, err := os.ReadFile(filepath.Join(upgradedClone.WorktreeRoot, "README.md"))
		requireNoError(t, err)
		if string(readme) != "unstaged edit\n" && string(readme) != "unstaged edit\r\n" {
			t.Fatalf("README.md = %q", readme)
		}
		if stashes := store.TestGit(upgradedClone.WorktreeRoot, []string{"stash", "list"}); stashes != "" {
			t.Fatalf("repo-global stash from source must not be captured from a linked worktree: %q", stashes)
		}
		branches := store.TestGit(upgradedClone.WorktreeRoot, []string{"for-each-ref", "--format=%(refname:short)", "refs/heads"})
		if strings.Contains(branches, "unrelated-source-branch") {
			t.Fatalf("unrelated source branches must not be captured from a linked worktree: %s", branches)
		}
	}
}

func TestPlanWorkspaceToRawOriginDeltaSkipsSourceOriginRefreshAndLaunchBranch(t *testing.T) {
	temp := t.TempDir()
	source := filepath.Join(temp, "source")
	requireNoError(t, os.MkdirAll(source, 0o777))
	store.TestGit(source, []string{"init", "-b", "main"})
	store.TestGit(source, []string{"config", "user.name", "Test"})
	store.TestGit(source, []string{"config", "user.email", "test@example.com"})
	requireNoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("base\n"), 0o666))
	store.TestGit(source, []string{"add", "README.md"})
	store.TestGit(source, []string{"commit", "-m", "initial"})
	// Point origin at an unreachable local path so refresh_source_origin would fail if called.
	store.TestGit(source, []string{"remote", "add", "origin", filepath.Join(temp, "missing-origin.git")})

	sessionID := "0123456789abcdef0123456789abcdef"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.BundleID = "project"
	session.LaunchBranch = ctlStr("deleted-launch-branch")
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = store.LocalBundle(source)
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: config, State: state}

	planned, err := controller.planWorkspaceToRaw(&session, "local-bare", true, core.ProcessExecutor{})
	requireNoError(t, err)
	if planned.reuseExistingBranch {
		t.Fatal("the plan reuses an existing branch")
	}
	if planned.worktree.Kind != core.ManagedCheckoutKindClone {
		t.Fatalf("kind = %q, want %q", planned.worktree.Kind, core.ManagedCheckoutKindClone)
	}
	if want := filepath.Join(source, ".mj/clones", session.ID); planned.worktree.WorktreeRoot != want {
		t.Fatalf("worktree root = %q, want %q", planned.worktree.WorktreeRoot, want)
	}
	if want := "mj/" + session.ID; planned.worktree.Branch != want {
		t.Fatalf("branch = %q, want %q", planned.worktree.Branch, want)
	}
	if planned.worktree.BaseCommit != nil {
		t.Fatalf("base commit = %q, want none", *planned.worktree.BaseCommit)
	}
}

func TestLegacyWorktreeArchiveResumesOntoFreshManagedCloneFetchingMissingBaseAndDetachingOnBranchCollision(t *testing.T) {
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	source := filepath.Join(temp, "source")
	store.TestGit(temp, []string{"init", "--bare", "-b", "main", origin})
	store.TestGit(temp, []string{"clone", origin, source})
	store.TestGit(source, []string{"config", "user.name", "Test"})
	store.TestGit(source, []string{"config", "user.email", "test@example.com"})
	requireNoError(t, os.WriteFile(filepath.Join(source, "file.txt"), []byte("base\n"), 0o666))
	store.TestGit(source, []string{"add", "file.txt"})
	store.TestGit(source, []string{"commit", "-m", "initial"})
	originMain := store.TestGit(source, []string{"rev-parse", "HEAD"})
	store.TestGit(source, []string{"push", "-u", "origin", "HEAD:main"})

	// Create a local-only base commit in source_repository that is NOT on origin.
	requireNoError(t, os.WriteFile(filepath.Join(source, "local-base.txt"), []byte("local base\n"), 0o666))
	store.TestGit(source, []string{"add", "local-base.txt"})
	store.TestGit(source, []string{"commit", "-m", "local-only base"})
	localBase := store.TestGit(source, []string{"rev-parse", "HEAD"})

	// Simulate a legacy linked worktree checked out on branch `main` at a commit
	// built on top of `local_base`, with staged, unstaged, and untracked work.
	legacyWT := filepath.Join(source, ".mj/worktrees/legacy-sess")
	requireNoError(t, os.MkdirAll(filepath.Dir(legacyWT), 0o777))
	store.TestGit(source, []string{"worktree", "add", "-b", "mj/legacy-sess", legacyWT, localBase})
	requireNoError(t, os.WriteFile(filepath.Join(legacyWT, "session.txt"), []byte("session commit\n"), 0o666))
	store.TestGit(legacyWT, []string{"add", "session.txt"})
	store.TestGit(legacyWT, []string{"commit", "-m", "session work"})
	sessionHead := store.TestGit(legacyWT, []string{"rev-parse", "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(legacyWT, "staged.txt"), []byte("staged\n"), 0o666))
	store.TestGit(legacyWT, []string{"add", "staged.txt"})
	requireNoError(t, os.WriteFile(filepath.Join(legacyWT, "session.txt"), []byte("unstaged edit\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(legacyWT, "untracked.txt"), []byte("untracked\n"), 0o666))

	store.TestGit(legacyWT, []string{"worktree", "add", "--detach", "nested"})
	// Capture a legacy DeltaFrom snapshot whose saved branch is `main`
	// (which already exists on origin at a different commit -> collision!).
	snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, legacyWT, &checkpoint.GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             checkpoint.GitHistoryModeDeltaFrom(localBase),
		OriginOverride:      nil,
	})
	requireNoError(t, err)
	snapshot.Metadata.Branch = ctlStr("main")
	snapshot.Metadata.BaseCommit = localBase
	if snapshot.Metadata.SavedRefs == nil {
		snapshot.Metadata.SavedRefs = map[string]string{}
	}
	snapshot.Metadata.SavedRefs["refs/heads/main"] = sessionHead

	archivePath := filepath.Join(temp, "legacy-worktree.hel.zip")
	archiveInput := worktreeTestsArchiveInput(
		core.SessionManifest{
			ID:              "legacy-sess",
			Title:           "Legacy",
			HarnessKind:     core.HarnessKindClaude,
			ProfileID:       "default",
			NativeSessionID: "native-1",
			CreatedAt:       "2026-11-21T00:00:00Z",
			CheckpointedAt:  "2026-11-21T00:00:00Z",
			HelVersion:      core.PackageVersion,
			RelayVersion:    "",
			AdapterVersion:  "",
		},
		"repo",
		worktreeTestsCanonicalIdle(0, core.EventFrontierGenesisDigest, nil),
		[]checkpoint.RepositorySnapshot{snapshot},
	)
	_, err = checkpoint.WriteArchiveAtomic(archivePath, &archiveInput)
	requireNoError(t, err)
	verified, err := checkpoint.ReadArchiveVerified(archivePath)
	requireNoError(t, err)

	// Upgrade the legacy Worktree record to a fresh Clone under .mj/clones/<id>.
	legacyRecord := core.ManagedWorktree{
		SourceRepository:       source,
		WorktreeRoot:           legacyWT,
		Branch:                 "mj/legacy-sess",
		BaseCommit:             ctlStr(localBase),
		SourceProjectDirectory: source,
		Kind:                   core.ManagedCheckoutKindWorktree,
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	for _, kind := range []string{"linked", "clone"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("LC_ALL", "C")
			clone := upgradeLegacyWorktreeToClone(&legacyRecord, "legacy-"+kind)
			var check func()
			executor := &staleRegistrationExecutor{afterClone: func(staging string) {
				check = occupyLegacyRegistration(t, staging, clone.WorktreeRoot, kind)
			}}
			_, err := restoreLegacyWorktreeAsManagedClone(executor, &clone, archivePath, &verified.Manifest, nil)
			requireNoError(t, err)
			check()
			checkLegacyNested(t, clone.WorktreeRoot)
		})
	}
	upgradedClone := upgradeLegacyWorktreeToClone(&legacyRecord, "legacy-sess")
	if upgradedClone.Kind != core.ManagedCheckoutKindClone {
		t.Fatalf("kind = %q, want %q", upgradedClone.Kind, core.ManagedCheckoutKindClone)
	}
	wantRoot := filepath.Join(source, ".mj/clones/legacy-sess")
	if !core.HostPathEqual(upgradedClone.WorktreeRoot, wantRoot) {
		t.Fatalf("worktree root = %q, want %q", upgradedClone.WorktreeRoot, wantRoot)
	}
	if directory, ok := upgradedClone.CheckoutDirectory(); !ok || !core.HostPathEqual(directory, wantRoot) {
		t.Fatalf("checkout directory = %q, %v; want %q", directory, ok, wantRoot)
	}

	notices, err := restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &upgradedClone, archivePath, &verified.Manifest, nil)
	requireNoError(t, err)

	// Fresh independent clone (not a linked worktree: .git is a directory).
	if info, err := os.Stat(filepath.Join(upgradedClone.WorktreeRoot, ".git")); err != nil || !info.IsDir() {
		t.Fatalf(".git of the restored clone is not a directory: %v", err)
	}
	if got := store.TestGit(upgradedClone.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != sessionHead {
		t.Fatalf("HEAD = %q, want %q", got, sessionHead)
	}
	// Detached HEAD on branch collision with a clear resume notice, and the
	// clone's existing `main` branch must NOT be overwritten by saved_refs.
	if got := store.TestGit(upgradedClone.WorktreeRoot, []string{"branch", "--show-current"}); got != "" {
		t.Fatalf("branch = %q, want a detached HEAD", got)
	}
	if got := store.TestGit(upgradedClone.WorktreeRoot, []string{"rev-parse", "refs/heads/main"}); got != originMain {
		t.Fatalf("refs/heads/main = %q, want %q", got, originMain)
	}
	collision := false
	for _, notice := range notices {
		if strings.Contains(notice, "detached HEAD") && strings.Contains(notice, "main") {
			collision = true
		}
	}
	if !collision {
		t.Fatalf("expected detached-HEAD branch collision notice, got: %q", notices)
	}
	// Staged, unstaged, and untracked files all survived.
	if got := store.TestGit(upgradedClone.WorktreeRoot, []string{"diff", "--cached", "--name-only"}); got != "staged.txt" {
		t.Fatalf("staged files = %q, want %q", got, "staged.txt")
	}
	session, err := os.ReadFile(filepath.Join(upgradedClone.WorktreeRoot, "session.txt"))
	requireNoError(t, err)
	if string(session) != "unstaged edit\n" && string(session) != "unstaged edit\r\n" {
		t.Fatalf("session.txt = %q", session)
	}
	untracked, err := os.ReadFile(filepath.Join(upgradedClone.WorktreeRoot, "untracked.txt"))
	requireNoError(t, err)
	if string(untracked) != "untracked\n" && string(untracked) != "untracked\r\n" {
		t.Fatalf("untracked.txt = %q", untracked)
	}

	// Also test empty-origin legacy worktree archive (clones source_repository).
	archiveInput.Repositories[0].Metadata.Origin = ""
	archiveInput.Repositories[0].Metadata.Branch = ctlStr("mj/legacy-sess-2")
	originlessArchive := filepath.Join(temp, "legacy-originless.hel.zip")
	_, err = checkpoint.WriteArchiveAtomic(originlessArchive, &archiveInput)
	requireNoError(t, err)
	verifiedOriginless, err := checkpoint.ReadArchiveVerified(originlessArchive)
	requireNoError(t, err)
	upgradedOriginless := upgradeLegacyWorktreeToClone(&legacyRecord, "legacy-sess-2")
	noticesOriginless, err := restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &upgradedOriginless, originlessArchive, &verifiedOriginless.Manifest, nil)
	requireNoError(t, err)
	if len(noticesOriginless) != 0 {
		t.Fatalf("notices = %q, want none", noticesOriginless)
	}
	if info, err := os.Stat(filepath.Join(upgradedOriginless.WorktreeRoot, ".git")); err != nil || !info.IsDir() {
		t.Fatalf(".git of the originless clone is not a directory: %v", err)
	}
	if got := store.TestGit(upgradedOriginless.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != sessionHead {
		t.Fatalf("originless HEAD = %q, want %q", got, sessionHead)
	}
	if got := store.TestGit(upgradedOriginless.WorktreeRoot, []string{"branch", "--show-current"}); got != "mj/legacy-sess-2" {
		t.Fatalf("originless branch = %q, want %q", got, "mj/legacy-sess-2")
	}

	// Cross-target refusal when origin is empty / non-network: exact ExecPlan message.
	crossTargetSession := RawSessionOn("local-bare", legacyWT)
	refusal := ensureLegacyWorktreeCrossTargetBaseOnOrigin(&crossTargetSession, &legacyRecord, originlessArchive, &verifiedOriginless.Manifest, core.ProcessExecutor{}, core.FixedGithubToken(nil))
	if refusal == nil {
		t.Fatal("the cross-target resume of an originless legacy archive was not refused")
	}
	expected := "this older session's starting commit exists only in " + source + " on " + crossTargetSession.TargetTemplateID + "; resume it there, push, then move it"
	if !strings.Contains(refusal.Error(), expected) {
		t.Fatalf("expected refusal '%s', got: %v", expected, refusal)
	}
}

func TestLegacyCloneRestoreRepairsNestedLinkedWorktreeAfterPublishAndPreservesUntracked(t *testing.T) {
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	source := filepath.Join(temp, "source")
	store.TestGit(temp, []string{"init", "--bare", "-b", "main", origin})
	store.TestGit(temp, []string{"clone", origin, source})
	store.TestGit(source, []string{"config", "user.name", "Test"})
	store.TestGit(source, []string{"config", "user.email", "test@example.com"})
	requireNoError(t, os.WriteFile(filepath.Join(source, "file.txt"), []byte("base\n"), 0o666))
	store.TestGit(source, []string{"add", "file.txt"})
	store.TestGit(source, []string{"commit", "-m", "initial"})
	store.TestGit(source, []string{"push", "-u", "origin", "HEAD:main"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})

	// Add a nested linked worktree inside `source` and an untracked file.
	nestedSrc := filepath.Join(source, ".nested/lane")
	requireNoError(t, os.MkdirAll(filepath.Dir(nestedSrc), 0o777))
	store.TestGit(source, []string{"worktree", "add", "-b", "nested-lane", nestedSrc, base})
	requireNoError(t, os.WriteFile(filepath.Join(nestedSrc, "lane.txt"), []byte("lane work\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(source, "kept-untracked.txt"), []byte("precious\n"), 0o666))

	snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, source, &checkpoint.GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             checkpoint.GitHistoryModeCloneFrom(base),
		OriginOverride:      nil,
	})
	requireNoError(t, err)
	if len(snapshot.LinkedWorktrees) != 1 {
		t.Fatalf("linked worktrees = %d, want 1", len(snapshot.LinkedWorktrees))
	}

	archivePath := filepath.Join(temp, "legacy-nested.hel.zip")
	archiveInput := worktreeTestsArchiveInput(
		core.SessionManifest{
			ID:              "nested-sess",
			Title:           "Nested",
			HarnessKind:     core.HarnessKindClaude,
			ProfileID:       "default",
			NativeSessionID: "native-1",
			CreatedAt:       "2026-11-21T00:00:00Z",
			CheckpointedAt:  "2026-11-21T00:00:00Z",
			HelVersion:      core.PackageVersion,
			RelayVersion:    "",
			AdapterVersion:  "",
		},
		"repo",
		worktreeTestsCanonicalIdle(0, core.EventFrontierGenesisDigest, nil),
		[]checkpoint.RepositorySnapshot{snapshot},
	)
	_, err = checkpoint.WriteArchiveAtomic(archivePath, &archiveInput)
	requireNoError(t, err)
	verified, err := checkpoint.ReadArchiveVerified(archivePath)
	requireNoError(t, err)

	restoredRoot := filepath.Join(temp, "restored/.mj/clones/nested-sess")
	cloneRecord := core.ManagedWorktree{
		SourceRepository:       source,
		WorktreeRoot:           restoredRoot,
		Branch:                 "main",
		BaseCommit:             &base,
		SourceProjectDirectory: source,
		Kind:                   core.ManagedCheckoutKindClone,
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	_, err = restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &cloneRecord, archivePath, &verified.Manifest, nil)
	requireNoError(t, err)

	// The nested linked worktree must be repaired to point at `restored_root`,
	// not the deleted `.provisioning` staging directory.
	restoredNested := filepath.Join(restoredRoot, ".nested/lane")
	toplevel := store.TestGit(restoredNested, []string{"rev-parse", "--show-toplevel"})
	canonicalTop, err := core.EvalSymlinks(toplevel)
	requireNoError(t, err)
	canonicalNested, err := core.EvalSymlinks(restoredNested)
	requireNoError(t, err)
	if canonicalTop != canonicalNested {
		t.Fatalf("nested toplevel = %q, want %q", canonicalTop, canonicalNested)
	}
	statusOut := store.TestGit(restoredNested, []string{"status", "--short"})
	if !strings.Contains(statusOut, "lane.txt") {
		t.Fatalf("expected nested worktree status to work and list lane.txt, got: %q", statusOut)
	}
	// Archived untracked file is preserved.
	kept, err := os.ReadFile(filepath.Join(restoredRoot, "kept-untracked.txt"))
	requireNoError(t, err)
	if string(kept) != "precious\n" {
		t.Fatalf("kept-untracked.txt = %q", kept)
	}
}

func TestLegacyRawConversionPacksAgainstSelectedNonOriginRemote(t *testing.T) {
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	upstream := filepath.Join(temp, "upstream.git")
	checkout := filepath.Join(temp, "checkout")

	store.TestGit(temp, []string{"init", "--bare", "-b", "main", origin})
	store.TestGit(temp, []string{"init", "--bare", "-b", "main", upstream})
	store.TestGit(temp, []string{"clone", "-c", "core.autocrlf=false", origin, checkout})
	store.TestGit(checkout, []string{"config", "user.name", "Test"})
	store.TestGit(checkout, []string{"config", "user.email", "test@example.com"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "base.txt"), []byte("base\n"), 0o666))
	store.TestGit(checkout, []string{"add", "base.txt"})
	store.TestGit(checkout, []string{"commit", "-m", "base"})
	store.TestGit(checkout, []string{"push", "-u", "origin", "HEAD:main"})
	store.TestGit(checkout, []string{"remote", "add", "upstream", upstream})
	store.TestGit(checkout, []string{"push", "upstream", "HEAD:main"})

	// Advance HEAD and push ONLY to `origin`, NOT to `upstream`.
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "origin-only.txt"), []byte("only on origin\n"), 0o666))
	store.TestGit(checkout, []string{"add", "origin-only.txt"})
	store.TestGit(checkout, []string{"commit", "-m", "origin-only commit"})
	head := store.TestGit(checkout, []string{"rev-parse", "HEAD"})
	store.TestGit(checkout, []string{"push", "origin", "HEAD:main"})

	// The unused origin rewrites to a relative path; its absolute spelling
	// rewrites to a decoy if resolved before Git applies insteadOf.
	decoy := filepath.Join(temp, "decoy.git")
	store.TestGit(temp, []string{"init", "--bare", "-b", "main", decoy})
	relativeOrigin := filepath.Join("..", "origin.git")
	store.TestGit(checkout, []string{"remote", "set-url", "origin", "alias:repo"})
	store.TestGit(checkout, []string{"config", "url." + relativeOrigin + ".insteadOf", "alias:repo"})
	relocatedOrigin, err := filepath.EvalSymlinks(filepath.Join(checkout, relativeOrigin))
	requireNoError(t, err)
	store.TestGit(checkout, []string{"config", "url." + decoy + ".insteadOf", relocatedOrigin})

	source := core.NetworkGitSource{
		FetchURL: upstream,
		PushURLs: []string{upstream},
	}
	captured, err := captureLegacyRawCheckoutSnapshot(checkout, "workspace", &source, "workspace", checkpoint.SystemGit{})
	requireNoError(t, err)
	defer func() { requireNoError(t, captured.cleanup()) }()

	// Restore into a fresh clone of `upstream` (which does NOT have `origin-only commit`).
	restored := filepath.Join(temp, "restored")
	store.TestGit(temp, []string{"clone", "-c", "core.autocrlf=false", upstream, restored})
	if captured.repository.Metadata.OriginDelta == nil {
		t.Fatal("origin_delta metadata")
	}
	if got := captured.repository.Metadata.OriginDelta.OriginURL; got == nil || *got != upstream {
		t.Fatalf("snapshot origin URL = %v, want selected upstream %q", got, upstream)
	}
	snapshot := checkpoint.WorkspaceSnapshot{
		Metadata: *captured.repository.Metadata.OriginDelta,
		Pack:     captured.repository.OriginDeltaPack,
	}
	_, err = checkpoint.RestoreWorkspaceSnapshot(checkpoint.SystemGit{}, snapshot, restored)
	requireNoError(t, err)

	if got := store.TestGit(restored, []string{"rev-parse", "HEAD"}); got != head {
		t.Fatalf("HEAD = %q, want %q", got, head)
	}
	originOnly, err := os.ReadFile(filepath.Join(restored, "origin-only.txt"))
	requireNoError(t, err)
	if string(originOnly) != "only on origin\n" {
		t.Fatalf("origin-only.txt = %q", originOnly)
	}
}

func TestHistoryOnlyArchivePreservesConversationAndRestoresFreshCloneDespiteBlockers(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_HISTORY_ONLY_FRESH_CLONE", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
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
	// Keep the fixture's committed and checked-out bytes identical on every host.
	requireNoError(t, os.WriteFile(filepath.Join(source, ".gitattributes"), []byte("README.md text eol=lf\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("base\n"), 0o666))
	store.TestGit(source, []string{"add", ".gitattributes", "README.md"})
	store.TestGit(source, []string{"commit", "-m", "initial"})
	store.TestGit(source, []string{"push", "-u", "origin", "main"})
	baseCommit := store.TestGit(source, []string{"rev-parse", "HEAD"})

	sessionID := "0123456789abcdef0123456789abcdef"
	worktreeRoot := filepath.Join(source, ".mj", "clones", sessionID)
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           worktreeRoot,
		Branch:                 "mj/" + sessionID,
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &baseCommit,
	}
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementAny, nil))

	store.TestGit(worktreeRoot, []string{"update-index", "--skip-worktree", "README.md"})
	requireNoError(t, os.WriteFile(filepath.Join(worktreeRoot, "README.md"), []byte("discard this edit\n"), 0o666))
	external := filepath.Join(temp, "external")
	store.TestGit(worktreeRoot, []string{"worktree", "add", "--detach", external})
	originURL := origin
	snapshot, err := checkpoint.CollectGitMetadataSnapshot(checkpoint.SystemGit{}, worktreeRoot, &checkpoint.GitCollectionSpec{
		ID:                  "project",
		RelativeDestination: "project",
		History:             checkpoint.GitHistoryModeNoBundle{},
		OriginOverride:      &originURL,
	})
	requireNoError(t, err)
	if !snapshot.Metadata.ReviewRefsMetadataOnly {
		t.Fatal("the snapshot is not metadata only")
	}
	if len(snapshot.CommittedBundle) != 0 {
		t.Fatal("the snapshot carries a committed bundle")
	}
	if len(snapshot.StagedPatch) != 0 {
		t.Fatal("the snapshot carries a staged patch")
	}
	if len(snapshot.UnstagedPatch) != 0 {
		t.Fatal("the snapshot carries an unstaged patch")
	}
	if len(snapshot.LinkedWorktrees) != 0 {
		t.Fatal("the snapshot carries linked worktrees")
	}
	archivePath := filepath.Join(temp, "history.hel.zip")
	lastActivity := int64(1)
	canonical := worktreeTestsCanonicalIdle(1, strings.Repeat("a", 64), &lastActivity)
	canonical.Transcript = []core.CanonicalTranscriptItem{{
		StableID:                  "system:history",
		Position:                  1,
		LatestContentEventOrdinal: nil,
		CreatedAtMs:               1,
		LastChangedAtMs:           1,
		Body:                      core.CanonicalTranscriptBodySystem{Text: "Conversation survives"},
	}}
	archiveInput := worktreeTestsArchiveInput(
		core.SessionManifest{
			ID:              sessionID,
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
		"project",
		canonical,
		[]checkpoint.RepositorySnapshot{snapshot},
	)
	_, err = checkpoint.WriteArchiveHashed(archivePath, &archiveInput)
	requireNoError(t, err)
	verified, err := checkpoint.VerifyArchiveStreaming(archivePath)
	requireNoError(t, err)

	if !verified.Manifest.Repositories[0].Metadata.ReviewRefsMetadataOnly {
		t.Fatal("the archived repository is not metadata only")
	}
	archive, err := checkpoint.ReadArchiveVerified(archivePath)
	requireNoError(t, err)
	restoredCanonical, err := archive.CanonicalSession()
	requireNoError(t, err)
	// Go decodes an absent optional raw field (serde's `None`) as the JSON
	// text `null`, and an empty configuration map as an empty map rather than
	// nil; each pair spells the same value.
	for _, raw := range []*json.RawMessage{&restoredCanonical.CommandLedger, &restoredCanonical.AssessmentState} {
		if string(*raw) == "null" {
			*raw = nil
		}
	}
	if len(restoredCanonical.Session.Configuration.Values) == 0 {
		restoredCanonical.Session.Configuration.Values = nil
	}
	if !reflect.DeepEqual(restoredCanonical, canonical) {
		t.Fatalf("canonical session = %+v, want %+v", restoredCanonical, canonical)
	}
	requireNoError(t, os.WriteFile(filepath.Join(source, "next.txt"), []byte("new upstream head\n"), 0o666))
	store.TestGit(source, []string{"add", "next.txt"})
	store.TestGit(source, []string{"commit", "-m", "advance source"})
	freshHead := store.TestGit(source, []string{"rev-parse", "HEAD"})

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	persistedWorktree := worktree
	recorded := persistedWorktree
	session.ManagedWorktree = &recorded
	requireNoError(t, store.SaveSession(&session))
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	controller := Controller{Config: core.DefaultConfig(), State: state}

	// Retiring the owning clone deliberately leaves external checkouts alone.
	requireNoError(t, os.RemoveAll(worktreeRoot))
	missingBase := worktree
	missingBase.BaseCommit = ctlStr("0000000000000000000000000000000000000001")
	restoredHead, restored, err := restoreManagedCloneFreshHead(core.ProcessExecutor{}, &missingBase, nil)
	requireNoError(t, err)
	if !restored || restoredHead != freshHead {
		t.Fatalf("restored head = %q, %v; want %q", restoredHead, restored, freshHead)
	}
	if again, restoredAgain, err := restoreManagedCloneFreshHead(core.ProcessExecutor{}, &missingBase, nil); err != nil || restoredAgain {
		t.Fatalf("a second restore = %q, %v, %v; want none", again, restoredAgain, err)
	}
	requireNoError(t, controller.recordFreshManagedCloneHead(sessionID, restoredHead))
	recordedRecord := controller.State.Sessions.GetShared(sessionID)
	if recordedRecord == nil || recordedRecord.ManagedWorktree == nil ||
		recordedRecord.ManagedWorktree.BaseCommit == nil || *recordedRecord.ManagedWorktree.BaseCommit != freshHead {
		t.Fatalf("the recorded base commit is not %q: %+v", freshHead, recordedRecord)
	}
	persisted, err := store.LoadSessionRecord(sessionID)
	requireNoError(t, err)
	if persisted == nil || persisted.ManagedWorktree == nil {
		t.Fatal("the session was not persisted with its checkout")
	}
	persistedCheckout := persisted.ManagedWorktree
	if persistedCheckout.SourceRepository != persistedWorktree.SourceRepository {
		t.Fatalf("source repository = %q, want %q", persistedCheckout.SourceRepository, persistedWorktree.SourceRepository)
	}
	if persistedCheckout.WorktreeRoot != persistedWorktree.WorktreeRoot {
		t.Fatalf("worktree root = %q, want %q", persistedCheckout.WorktreeRoot, persistedWorktree.WorktreeRoot)
	}
	if persistedCheckout.BaseCommit == nil || *persistedCheckout.BaseCommit != freshHead {
		t.Fatalf("persisted base commit = %v, want %q", persistedCheckout.BaseCommit, freshHead)
	}
	requireNoError(t, checkpoint.RestoreGitSnapshot(checkpoint.SystemGit{}, worktreeRoot, &snapshot))
	if got := store.TestGit(worktreeRoot, []string{"rev-parse", "HEAD"}); got != freshHead {
		t.Fatalf("HEAD = %q, want %q", got, freshHead)
	}
	readme, err := os.ReadFile(filepath.Join(worktreeRoot, "README.md"))
	requireNoError(t, err)
	if string(readme) != "base\n" && string(readme) != "base\r\n" {
		t.Fatalf("README.md = %q", readme)
	}
	if _, err := os.Stat(external); err != nil {
		t.Fatalf("the external checkout is gone: %v", err)
	}
}

// A fresh legacy clone has no other registrations unless another process
// creates one while the clone is being restored.
type staleRegistrationExecutor struct {
	core.ProcessExecutor
	afterClone func(string)
}

func (e *staleRegistrationExecutor) Execute(c *core.CommandSpec) (core.CommandOutput, error) {
	out, err := e.ProcessExecutor.Execute(c)
	if err == nil && out.Status == 0 && c.Purpose == "clone origin for legacy worktree resume" {
		e.afterClone(c.Args[len(c.Args)-1])
	}
	return out, err
}

func occupyLegacyRegistration(t *testing.T, repo, published, kind string) func() {
	temp := t.TempDir()
	other := filepath.Join(temp, "other")
	occupied := filepath.Join(temp, "occupied")
	repairGit(t, repo, "worktree", "add", "--detach", occupied)
	requireNoError(t, os.Rename(occupied, filepath.Join(temp, "moved")))
	repairGit(t, temp, "clone", repo, other)
	if kind == "linked" {
		repairGit(t, other, "worktree", "add", "--detach", occupied)
	} else {
		repairGit(t, temp, "clone", other, occupied)
	}
	// Compare the whole registration and either the foreign .git file
	// or the regular clone's entire .git directory.
	files := func(root string) map[string]string {
		result := map[string]string{}
		requireNoError(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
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
	dotGit := filepath.Join(occupied, ".git")
	const registration = ".git/worktrees/occupied"
	before, old := files(dotGit), files(filepath.Join(repo, registration))
	admin := repairGit(t, occupied, "rev-parse", "--absolute-git-dir")
	return func() {
		if got := repairGit(t, occupied, "rev-parse", "--absolute-git-dir"); got != admin || !reflect.DeepEqual(files(dotGit), before) {
			t.Error("recovery changed unrelated checkout")
		}
		if !reflect.DeepEqual(files(filepath.Join(published, registration)), old) {
			t.Error("recovery changed unrelated registration")
		}
	}
}

func checkLegacyNested(t *testing.T, root string) {
	nested := filepath.Join(root, "nested")
	list := repairGit(t, root, "worktree", "list", "--porcelain")
	for _, path := range []string{root, nested} {
		repairGit(t, path, "status", "--porcelain")
		real, err := core.Canonicalize(path)
		requireNoError(t, err)
		if !strings.Contains(list, "worktree "+filepath.ToSlash(real)+"\n") {
			t.Fatalf("missing %s in %s", real, list)
		}
	}
	common := func(path string) string {
		return repairGit(t, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	}
	if !core.HostPathEqual(common(nested), common(root)) {
		t.Fatal("wrong common directory")
	}
}

// Both source-repository checks ask about the source repository itself, not
// a repository in a parent directory (#3331). The origin override is what
// Git's local transport opens for the path, so it agrees with `git ls-remote`
// and accepts a bare repository and a sibling `<path>.git`; the clone
// exclusion is written with `git -C <path>` in a working tree, so only a
// working-tree top level holds one; a checkout configured bare has none.
func TestSourceRepositoryChecksIgnoreTheRepositoryAroundIt(t *testing.T) {
	outer := CommittedRepository(t)
	checkout := filepath.Join(outer, "nested checkout")
	store.TestGit(outer, []string{"init", checkout})
	linked := filepath.Join(outer, "linked worktree")
	store.TestGit(outer, []string{"worktree", "add", "--detach", linked})
	bare := filepath.Join(outer, "bare repository")
	store.TestGit(outer, []string{"init", "--bare", bare})
	configuredBare := filepath.Join(outer, "checkout configured bare")
	store.TestGit(outer, []string{"init", configuredBare})
	store.TestGit(configuredBare, []string{"config", "core.bare", "true"})
	plain := filepath.Join(outer, "plain directory")
	requireNoError(t, os.Mkdir(plain, 0o777))
	sibling := filepath.Join(outer, "sibling")
	requireNoError(t, os.Mkdir(sibling, 0o777))
	store.TestGit(outer, []string{"init", "--bare", sibling + ".git"})
	broken := filepath.Join(outer, "broken gitfile")
	requireNoError(t, os.Mkdir(broken, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(broken, ".git"), []byte("gitdir: "+filepath.Join(outer, "missing")+"\n"), 0o666))

	targetShell, err := core.POSIXShell()
	requireNoError(t, err)
	sshShim := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "ssh" || len(command.Args) == 0 {
			t.Fatalf("expected an ssh command: %+v", command)
		}
		shell := core.NewCommandSpec(targetShell, []string{"-c", command.Args[len(command.Args)-1]})
		return core.ProcessExecutor{}.Execute(&shell)
	}}
	clone := CommittedRepository(t)
	for _, c := range []struct {
		source   string
		override bool
		holdsGit bool
	}{
		{checkout, true, true},
		{linked, true, true},
		{bare, true, false},
		{configuredBare, true, false},
		{sibling, true, false},
		{plain, false, false},
		{filepath.Join(outer, "nested"), false, false},
		{broken, false, false},
		{filepath.Join(outer, "removed"), false, false},
	} {
		worktree := core.ManagedWorktree{
			Kind:             core.ManagedCheckoutKindClone,
			SourceRepository: c.source,
			WorktreeRoot:     clone,
			Target:           core.ManagedWorktreeTargetLocal{},
		}
		override, overridden := managedOriginOverride(&worktree)
		if overridden != c.override || (overridden && override != c.source) {
			t.Errorf("origin override for %s = %q, %v; want %v", c.source, override, overridden, c.override)
		}
		lsRemote := core.NewCommandSpec("git", []string{"ls-remote", "--", c.source})
		answer, err := core.ProcessExecutor{}.Execute(&lsRemote)
		requireNoError(t, err)
		if (answer.Status == 0) != c.override {
			t.Errorf("git ls-remote %s exited with status %d, but the origin override is %v", c.source, answer.Status, c.override)
		}
		holdsGit, err := sourceRepositoryHoldsGit(core.ProcessExecutor{}, &worktree)
		requireNoError(t, err)
		if holdsGit != c.holdsGit {
			t.Errorf("source repository %s holds Git = %v, want %v", c.source, holdsGit, c.holdsGit)
		}
		worktree.SourceRepository = filepath.ToSlash(c.source)
		worktree.Target = core.ManagedWorktreeTargetSsh{Destination: "remote-box", SSHArgs: []string{}}
		holdsGit, err = sourceRepositoryHoldsGit(sshShim, &worktree)
		requireNoError(t, err)
		if holdsGit != c.holdsGit {
			t.Errorf("source repository %s on an SSH target holds Git = %v, want %v", c.source, holdsGit, c.holdsGit)
		}
	}
}

func TestPinnedProjectDirectory(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PINNED_PROJECT_DIRECTORY_CHILD") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	controller := launchController(t, config)
	executor := core.ProcessExecutor{}
	source := CommittedRepository(t)
	sourceGit := func(args ...string) string { return store.TestGit(source, args) }
	base := sourceGit("rev-parse", "HEAD")
	sourceGit("commit", "--allow-empty", "-m", "pin")
	at := sourceGit("rev-parse", "HEAD")
	sourceGit("commit", "--allow-empty", "-m", "later")
	later := sourceGit("rev-parse", "HEAD")
	sourceGit("tag", "later")
	sourceGit("remote", "add", "origin", wtcBareRepository(t))
	sourceGit("push", "-u", "origin", "master", "--tags")

	const pins = "refs/mj/cutoff/"
	other := pins + "other-session/" + base
	sourceGit("update-ref", other, base)
	checkPins := func(t *testing.T, id string) {
		t.Helper()
		want := map[string]string{other: base}
		if id != "" {
			for _, root := range []string{at, base} {
				want[pins+id+"/"+root] = root
			}
		}
		got := make(map[string]string)
		for line := range strings.SplitSeq(sourceGit("for-each-ref", "--format=%(refname) %(objectname)", pins), "\n") {
			ref, oid, _ := strings.Cut(line, " ")
			got[ref] = oid
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("source pins = %v, want %v", got, want)
		}
	}

	t.Run("cutoff requires a commit as base", func(t *testing.T) {
		sourceGit("-c", "user.name=Test", "-c", "user.email=test@example.com", "tag", "-a", "tagged", "-m", "tag", base)
		tag := sourceGit("rev-parse", "tagged")
		options := launchOptions(nil)
		options.ProjectDirectory, options.At, options.Base, options.NoLaterHistory = &source, &at, &tag, true
		reg, err := controller.RegisterSessionReportingReview("codex", "", "local", "tag base", options)
		requireNoError(t, err)
		if _, err := controller.prepareManagedRawWorktree(reg.ID, executor); err == nil || !strings.Contains(err.Error(), "not a commit object") {
			t.Fatalf("expected refusal for tag object, got %v", err)
		}
		checkPins(t, "")

		// A valid base lets launch create the pins before checkout rejects the tag.
		options.At, options.Base = &tag, &base
		reg, err = controller.RegisterSessionReportingReview("codex", "", "local", "tag checkout", options)
		requireNoError(t, err)
		if _, err := controller.prepareManagedRawWorktree(reg.ID, executor); err == nil || !strings.Contains(err.Error(), "exact checkout object is not a commit") {
			t.Fatalf("expected checkout to reject tag object, got %v", err)
		}
		checkPins(t, "")
	})

	for _, tc := range []struct {
		name   string
		branch string
		cutoff bool
	}{
		{"detached", "", false},
		{"private branch", "private", false},
		{"reuse source branch name", "master", false},
		{"limited history", "limited", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := launchOptions(nil)
			options.ProjectDirectory = &source
			options.At = &at
			options.NoLaterHistory = tc.cutoff
			wantBase := at
			if tc.branch != "" {
				options.Branch = &tc.branch
				options.Base = &base
				wantBase = base
			}
			reg, err := controller.RegisterSessionReportingReview("codex", "", "local", tc.name, options)
			requireNoError(t, err)
			prepared, err := controller.prepareManagedRawWorktree(reg.ID, executor)
			requireNoError(t, err)
			if !prepared {
				t.Fatal("pin did not create a managed clone")
			}
			requireNoError(t, controller.Reload())
			session := controller.State.Sessions.GetMut(reg.ID)
			managed := *session.ManagedWorktree
			if managed.BaseCommit == nil || *managed.BaseCommit != wantBase {
				t.Fatalf("expected base %s in %+v", wantBase, managed)
			}
			check := func(head string) {
				t.Helper()
				git := func(args ...string) string { return store.TestGit(managed.WorktreeRoot, args) }
				if got := git("rev-parse", "HEAD"); got != head {
					t.Fatalf("HEAD = %s, want %s", got, head)
				}
				if got := git("branch", "--show-current"); got != tc.branch {
					t.Fatalf("branch = %q, want %q", got, tc.branch)
				}
				if tc.branch != "" {
					if tc.branch == "master" {
						if got := sourceGit("rev-parse", "refs/heads/master"); got != later {
							t.Fatalf("source master = %s, want %s", got, later)
						}
					} else if got := sourceGit("branch", "--list", tc.branch); got != "" {
						t.Fatalf("private branch leaked to source: %s", got)
					}
					if got := git("for-each-ref", "--format=%(upstream)", "refs/heads/"+tc.branch); got != "" {
						t.Fatalf("private branch tracks %s", got)
					}
				}
				if tc.cutoff {
					checkPins(t, reg.ID)
					if git("remote") != "" || git("tag", "-l", "later") != "" ||
						strings.Contains(git("cat-file", "--batch-all-objects", "--batch-check=%(objectname)"), later) {
						t.Fatal("limited clone exposes a remote, later tag or later commit")
					}
				}
			}
			check(at)
			if !tc.cutoff {
				return
			}

			// Leave only the session's source pin keeping at reachable.
			sourceGit("reset", "--hard", base)
			sourceGit("tag", "-d", "later")
			sourceGit("remote", "remove", "origin")
			sourceGit("reflog", "expire", "--expire=now", "--all")
			sourceGit("gc", "--prune=now")
			if got := sourceGit("cat-file", "-t", at); got != "commit" {
				t.Fatalf("source pin %s after gc has type %q, want commit", at, got)
			}

			session.State = core.SessionStateRunning
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: t.TempDir()}
			policy, err := controller.exportPolicyWithDirectory(reg.ID, executor)
			requireNoError(t, err)
			if policy != checkpointExportPolicyOriginDeltaCutoff {
				t.Fatalf("suspend policy = %v, want history cutoff", policy)
			}
			repos, err := controller.LiveSyncRepositories(reg.ID, executor)
			requireNoError(t, err)
			if len(repos) != 1 || repos[0].ID != HostCheckoutRepository || repos[0].Cutoff == nil || repos[0].OriginOverride != nil {
				t.Fatalf("unexpected live capture layout %+v", repos)
			}
			repo := repos[0]
			// The next capture still needs both cutoff roots even when the
			// session's commit depends only on the base.
			store.TestGit(managed.WorktreeRoot, []string{"reset", "--hard", base})
			store.TestGit(managed.WorktreeRoot, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "session work"})
			head := store.TestGit(managed.WorktreeRoot, []string{"rev-parse", "HEAD"})
			dir := t.TempDir()
			snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshotWithCutoff(checkpoint.SystemGit{}, repo.Checkout, filepath.Join(dir, "work.pack"), repo.OriginOverride, &reg.ID, repo.Cutoff, false, repo.Managed)
			requireNoError(t, err)
			input := worktreeTestsBArchiveInput(checkpoint.RepositorySnapshot{
				OriginDeltaPack: snapshot.Pack,
				Metadata: core.RepositoryMetadata{
					ID:                  repo.ID,
					RelativeDestination: repo.ID,
					HeadCommit:          head,
					Branch:              &tc.branch,
					OriginDelta:         &snapshot.Metadata,
				},
			})
			path := filepath.Join(dir, "session.zip")
			_, err = checkpoint.WriteArchiveHashed(path, &input)
			requireNoError(t, err)
			manifest, err := checkpoint.ReadCheckpointManifest(path)
			requireNoError(t, err)
			requireNoError(t, os.RemoveAll(managed.WorktreeRoot))
			_, err = restoreManagedCloneOriginDelta(executor, &managed, path, &manifest, nil, (*repo.Cutoff)...)
			requireNoError(t, err)
			check(head)
			for _, oid := range []string{head, at, base} {
				if got := store.TestGit(managed.WorktreeRoot, []string{"cat-file", "-t", oid}); got != "commit" {
					t.Fatalf("restored object %s has type %q, want commit", oid, got)
				}
			}
			requireNoError(t, removeCutoffSourcePins(session, executor))
			checkPins(t, "")
		})
	}
}

func TestDestroyAfterInterruptedCutoffCreate(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	c := launchController(t, config)
	executor := core.ProcessExecutor{}
	source := CommittedRepository(t)
	git := func(args ...string) string { return store.TestGit(source, args) }
	at := git("rev-parse", "HEAD")
	const pins = "refs/mj/cutoff/"
	sibling := pins + "sibling/" + at
	git("update-ref", sibling, at)

	options := launchOptions(nil)
	options.ProjectDirectory, options.At, options.NoLaterHistory = &source, &at, true
	reg, err := c.RegisterSessionReportingReview("codex", "", "local", "interrupted", options)
	requireNoError(t, err)
	checkout, _, err := c.planManagedRawWorktree(reg.ID, executor, core.FixedGithubToken(nil))
	requireNoError(t, err)
	requireNoError(t, c.reserveProvisioningTarget(reg.ID, core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), reg.ID)}))
	requireNoError(t, checkout.Execute(executor))

	// Recovery retires the clone, then fails before planning its replacement.
	delete(c.Config.Profiles, "codex")
	err = store.WorkerTestScopeAsync(t.Context(), reg.ID, func(ctx context.Context) error {
		return c.RunCreate(ctx, reg.ID, executor, false, true, func() error { panic("unexpected commit") }, func() bool { return false })
	})
	if err == nil || !strings.Contains(err.Error(), "harness profile disappeared before provisioning") {
		t.Fatalf("expected retry to fail before checkout planning, got %v", err)
	}
	requireNoError(t, c.Reload())
	if c.State.Sessions.GetShared(reg.ID).ManagedWorktree != nil {
		t.Fatal("interrupted create retained its checkout plan")
	}
	if got := git("rev-parse", pins+reg.ID+"/"+at); got != at {
		t.Fatalf("source pin before destroy = %s, want %s", got, at)
	}
	requireNoError(t, store.WorkerTestScopeAsync(t.Context(), reg.ID, func(ctx context.Context) error {
		_, err := c.ForceDestroySession(ctx, reg.ID, executor, BranchDispositionDelete)
		return err
	}))
	if got := git("for-each-ref", "--format=%(refname)", pins); got != sibling {
		t.Fatalf("source pins after destroy = %q, want only %q", got, sibling)
	}
}
