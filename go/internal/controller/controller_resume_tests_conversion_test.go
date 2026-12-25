// Port of the conversion tests of
// mj-controller/src/controller/resume/tests.rs: the archive a converting
// resume writes, what a failed raw conversion leaves behind, and the
// cross-target resumes of origin-delta archives.
//
// The helpers carry the `conv` prefix because the other units that port
// tests.rs define helpers of their own.

package controller

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// convNativeEntry is one native payload of an archive: (path, mode, bytes).
type convNativeEntry struct {
	path  string
	mode  uint32
	bytes []byte
}

// convNativeState is every native payload of an archive.
func convNativeState(t *testing.T, archive *checkpoint.VerifiedArchive) []convNativeEntry {
	t.Helper()
	entries := []convNativeEntry{}
	for index := range archive.Manifest.Payloads {
		descriptor := &archive.Manifest.Payloads[index]
		if descriptor.Role.Kind != core.PayloadRoleNativeArtifact {
			continue
		}
		payload, err := archive.Payload(descriptor)
		requireNoError(t, err)
		entries = append(entries, convNativeEntry{
			path:  descriptor.Role.RelativePath,
			mode:  descriptor.Mode,
			bytes: append([]byte(nil), payload...),
		})
	}
	return entries
}

// convGit runs Git in directory with a committer identity and returns its
// trimmed output. A failing command fails the test with Git's message.
func convGit(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, args...)...)
	command.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("git %q: %s", args, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func TestAConversionArchiveCarriesTheCheckoutsRemoteAndTheConversation(t *testing.T) {
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	previous := WriteCheckpointArchiveWithNativeState(directory, sessionID, 7)
	checkout, _, _ := CheckoutWithNetworkRemote(t)
	source, err := core.ResolveLocalRepository(checkout, core.ProcessExecutor{})
	requireNoError(t, err)
	repositoryID := "bifrost-source"
	destination := "accepted/layout"
	captured, err := captureLegacyRawCheckoutSnapshot(checkout, repositoryID, &source, destination, checkpoint.SystemGit{})
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, captured.cleanup()) })

	output := filepath.Join(directory, "converted.hel.zip")
	converted, convertedManifest, err := conversionCheckpoint(previous.ArchivePath, captured.repository, output)
	requireNoError(t, err)
	if convertedManifest.Bundle.PrimaryRepository != repositoryID {
		t.Fatalf("returned manifest primary repository = %q, want %q", convertedManifest.Bundle.PrimaryRepository, repositoryID)
	}

	// The archive provisioning will read: a real network clone of the
	// checkout's own remote, landing where the archive says.
	verified, err := checkpoint.ReadArchiveVerified(output)
	requireNoError(t, err)
	if converted.ArchivePath != output {
		t.Fatalf("archive path = %q, want %q", converted.ArchivePath, output)
	}
	if converted.Sha256 != verified.ArchiveSha256 {
		t.Fatalf("sha256 = %q, want %q", converted.Sha256, verified.ArchiveSha256)
	}
	if converted.EventFrontier != previous.EventFrontier {
		t.Fatalf("event frontier = %d, want %d", converted.EventFrontier, previous.EventFrontier)
	}
	if verified.Manifest.Repositories[0].Metadata.OriginDelta == nil {
		t.Fatal("the converted repository has no origin delta")
	}
	bundle, err := bundleFromManifest(&verified.Manifest)
	requireNoError(t, err)
	if verified.Manifest.Bundle.PrimaryRepository != repositoryID {
		t.Fatalf("primary repository = %q, want %q", verified.Manifest.Bundle.PrimaryRepository, repositoryID)
	}
	if bundle.Primary != destination {
		t.Fatalf("primary = %q, want %q", bundle.Primary, destination)
	}
	if len(bundle.Repositories) != 1 {
		t.Fatalf("repositories = %d, want 1", len(bundle.Repositories))
	}
	if verified.Manifest.Repositories[0].Metadata.ID != repositoryID {
		t.Fatalf("repository id = %q, want %q", verified.Manifest.Repositories[0].Metadata.ID, repositoryID)
	}
	if url := bundle.Repositories[0].URL; url == nil || *url != FixtureFetchURL {
		t.Fatalf("url = %v, want %q", url, FixtureFetchURL)
	}
	if bundle.Repositories[0].Destination != destination {
		t.Fatalf("destination = %q, want %q", bundle.Repositories[0].Destination, destination)
	}

	// Everything the conversation is made of comes across untouched.
	original, err := checkpoint.ReadArchiveVerified(previous.ArchivePath)
	requireNoError(t, err)
	verifiedSession, err := verified.CanonicalSession()
	requireNoError(t, err)
	originalSession, err := original.CanonicalSession()
	requireNoError(t, err)
	if !reflect.DeepEqual(verifiedSession, originalSession) {
		t.Fatalf("canonical session = %+v, want %+v", verifiedSession, originalSession)
	}
	if !reflect.DeepEqual(verified.Manifest.Session, original.Manifest.Session) {
		t.Fatalf("session = %+v, want %+v", verified.Manifest.Session, original.Manifest.Session)
	}
	if !reflect.DeepEqual(convNativeState(t, &original), convNativeState(t, &verified)) {
		t.Fatalf("native state = %+v, want %+v", convNativeState(t, &verified), convNativeState(t, &original))
	}
	if len(convNativeState(t, &verified)) == 0 {
		t.Fatal("the fixture has native state")
	}
}

const convRawConversionTestChild = "MJ_RAW_CONVERSION_TEST_CHILD"

func TestAFailedRawConversionPreservesBundleContextAndCheckpoint(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("local Podman is unavailable on macOS; Linux provides the target proof")
	}
	if runtime.GOOS == "windows" {
		t.Skip("#1957: converting a local Windows session to the Linux podman target is a cross-OS resume")
	}
	// MJ_DATA_DIR and MJ_CONFIG_DIR are process-global, so run the half
	// that writes them in an exact child test.
	if _, inChild := os.LookupEnv(convRawConversionTestChild); !inChild {
		directory := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
			Env(convRawConversionTestChild, "1").
			// A remote target needs a portable worker; any existing file
			// satisfies the preflight so the test reaches provisioning.
			Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).
			Env("MJ_DATA_DIR", filepath.Join(directory, "data")).
			Env("MJ_CONFIG_DIR", filepath.Join(directory, "config")).
			Env("GH_TOKEN", "test-token"))
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	// Real Git, no container runtime. Provisioning fails at preflight,
	// after the conversion has already reshaped the record.
	gitWithoutPodman := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "git" {
			return core.ProcessExecutor{}.Execute(command)
		}
		return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte("podman is temporarily unavailable")}, nil
	}}

	dataDirectory := os.Getenv("MJ_DATA_DIR")
	archiveDirectory := filepath.Join(dataDirectory, "archives")
	requireNoError(t, os.MkdirAll(archiveDirectory, 0o777))
	requireNoError(t, os.MkdirAll(core.CurrentConfigLayout().Root(), 0o777))
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteCheckpointGateArchive(archiveDirectory, sessionID, 7)

	repository := CommittedRepository(t)
	// An isolated workspace is a clone of a network remote, so the
	// checkout that converts has to have one, with its base pushed.
	NetworkRemoteFor(t, repository)
	session := ManagedWorktreeSession(repository, sessionID)
	canonicalRepository, err := core.EvalSymlinks(repository)
	requireNoError(t, err)
	bundle := core.ProjectBundle{
		PrimaryRepo: "bifrost-source",
		Repositories: []core.ProjectRepository{{
			ID:           "bifrost-source",
			Github:       nil,
			Local:        &canonicalRepository,
			Destination:  "accepted/layout",
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	}
	session.BundleID = "bifrost"
	project, err := mjimport.Snapshot(&bundle, core.ProcessExecutor{}, false)
	requireNoError(t, err)
	session.Project = &project
	sessionCheckpoint := checkpointMetadata
	session.Checkpoint = &sessionCheckpoint
	worktree := *session.ManagedWorktree
	session.ManagedWorktree = nil
	previous := core.DeepClone(session)

	profileHome := filepath.Join(dataDirectory, "profile")
	requireNoError(t, os.MkdirAll(profileHome, 0o777))
	config := ResumeCompatibilityConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	requireNoError(t, config.Save())
	originalConfig := core.DeepClone(config)
	originalPersistedConfig, err := core.ConfigLoadFrom(core.ConfigPath())
	requireNoError(t, err)
	controller := preflightController(config, session)
	requireNoError(t, store.SaveState(&controller.State))
	historyBinding := func() (string, []string) {
		t.Helper()
		connection, err := sql.Open("sqlite", store.DatabasePath())
		requireNoError(t, err)
		defer connection.Close()
		var bundleContext string
		requireNoError(t, connection.QueryRow(
			"SELECT bundle_id FROM session_contexts WHERE session_id = ?1", sessionID).Scan(&bundleContext))
		rows, err := connection.Query(
			"SELECT bundle_id FROM project_session_aliases WHERE session_id = ?1 ORDER BY bundle_id", sessionID)
		requireNoError(t, err)
		defer rows.Close()
		aliases := []string{}
		for rows.Next() {
			var alias string
			requireNoError(t, rows.Scan(&alias))
			aliases = append(aliases, alias)
		}
		requireNoError(t, rows.Err())
		return bundleContext, aliases
	}
	contextBefore, aliasesBefore := historyBinding()
	if contextBefore != "bifrost" {
		t.Fatalf("context before = %q, want bifrost", contextBefore)
	}
	if len(aliasesBefore) != 0 {
		t.Fatalf("aliases before = %v, want none", aliasesBefore)
	}

	_, err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) preflightResumeOutcome {
		materialized, err := controller.ResumeSessionControlled(
			ctx, sessionID, "codex", "podman", store.SessionResumeOptions{}, gitWithoutPodman)
		return preflightResumeOutcome{materialized: materialized, err: err}
	}).unpack()
	if err == nil {
		t.Fatal("called unwrap_err on an Ok value: the conversion resume succeeded")
	}
	// The conversion archive was written, then the destination could not be
	// provisioned and rollback restored the accepted session state.
	if !strings.Contains(alternateErrorText(err), "podman is temporarily unavailable") {
		t.Fatalf("%s", alternateErrorText(err))
	}
	if strings.Contains(alternateErrorText(err), "returned to stopped") {
		t.Fatalf("%s", alternateErrorText(err))
	}

	// A checkout transition does not edit shared bundle configuration.
	if !reflect.DeepEqual(controller.Config, originalConfig) {
		t.Fatalf("config = %+v, want %+v", controller.Config, originalConfig)
	}
	persisted, err := core.ConfigLoadFrom(core.ConfigPath())
	requireNoError(t, err)
	if !reflect.DeepEqual(persisted, originalPersistedConfig) {
		t.Fatalf("persisted config = %+v, want %+v", persisted, originalPersistedConfig)
	}

	retained := controller.State.Sessions.GetShared(sessionID)
	if retained == nil {
		t.Fatal("the session was dropped")
	}
	if retained.State != core.SessionStateStopped {
		t.Fatalf("state = %v, want Stopped", retained.State)
	}
	if !reflect.DeepEqual(retained.Checkpoint, &checkpointMetadata) {
		t.Fatalf("checkpoint = %+v, want %+v", retained.Checkpoint, &checkpointMetadata)
	}
	if !reflect.DeepEqual(retained.ProjectDirectory, previous.ProjectDirectory) {
		t.Fatalf("project directory = %v, want %v", retained.ProjectDirectory, previous.ProjectDirectory)
	}
	if !reflect.DeepEqual(retained.ManagedWorktree, previous.ManagedWorktree) {
		t.Fatalf("managed worktree = %+v, want %+v", retained.ManagedWorktree, previous.ManagedWorktree)
	}
	if retained.BundleID != previous.BundleID {
		t.Fatalf("bundle id = %q, want %q", retained.BundleID, previous.BundleID)
	}
	if !reflect.DeepEqual(retained.Project, previous.Project) {
		t.Fatalf("project = %+v, want %+v", retained.Project, previous.Project)
	}
	contextAfter, aliasesAfter := historyBinding()
	if contextAfter != contextBefore || !reflect.DeepEqual(aliasesAfter, aliasesBefore) {
		t.Fatalf("history binding = (%q, %v), want (%q, %v)", contextAfter, aliasesAfter, contextBefore, aliasesBefore)
	}
	if info, err := os.Stat(worktree.WorktreeRoot); err != nil || !info.IsDir() {
		t.Fatal("the checkout stays put")
	}
	if info, err := os.Stat(checkpointMetadata.ArchivePath); err != nil || !info.Mode().IsRegular() {
		t.Fatal("the previous archive is what the rolled-back record names")
	}
	durable, err := store.LoadState()
	requireNoError(t, err)
	durableSession := durable.Sessions.GetShared(sessionID)
	if durableSession == nil {
		t.Fatal("the durable state has no session")
	}
	if !reflect.DeepEqual(durableSession.Checkpoint, &checkpointMetadata) {
		t.Fatalf("durable checkpoint = %+v, want %+v", durableSession.Checkpoint, &checkpointMetadata)
	}
	// Legacy raw-to-workspace conversion no longer writes a persistent
	// conversion archive into sessions_dir().
	sessions := core.CurrentDataLayout().SessionsDir()
	leftover := []string{}
	if entries, err := os.ReadDir(sessions); err == nil {
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".hel.zip") {
				leftover = append(leftover, entry.Name())
			}
		}
	}
	if len(leftover) != 0 {
		t.Fatalf("%v in %s", leftover, sessions)
	}
}

func TestCrossTargetResumeRefusesOriginlessAndOriginBackedRawOriginDeltaArchives(t *testing.T) {
	const child = "MJ_TEST_RAW_ORIGIN_DELTA_CROSS_TARGET_RESUME_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	temp := t.TempDir()

	repo := filepath.Join(temp, "repo")
	requireNoError(t, os.MkdirAll(repo, 0o777))
	convGit(t, repo, "init", "--initial-branch=main")
	requireNoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o666))
	convGit(t, repo, "add", "README.md")
	convGit(t, repo, "commit", "-m", "initial")

	profileHome := filepath.Join(temp, "profile")
	requireNoError(t, os.MkdirAll(profileHome, 0o777))

	localOrigin := fmt.Sprintf("file://%s", repo)
	httpsOrigin := "https://example.com/repo.git"
	for _, tc := range []struct {
		caseName            string
		originURL           *string
		expectPreflightPass bool
		expectedMessage     string
	}{
		{"originless", nil, false, "no Git origin remote"},
		{"local-origin", &localOrigin, false, "network Git URL"},
		{"origin-backed", &httpsOrigin, true, "resume before rejecting cross-target origin-delta"},
	} {
		caseName := tc.caseName
		sessionID := fmt.Sprintf("raw-resume-%s", caseName)
		captured, err := checkpoint.CaptureSessionSnapshot(
			checkpoint.SystemGit{},
			[]checkpoint.RepositoryInput{checkpoint.RawSnapshotInput(
				"project", repo, nil, tc.originURL, filepath.Join(temp, caseName+".pack"))},
			checkpoint.SessionCaptureConsent{},
		)
		requireNoError(t, err)
		snapshot, ok := captured.Repositories["project"]
		if !ok {
			t.Fatalf("%s: the snapshot has no project repository", caseName)
		}

		archivePath := filepath.Join(temp, sessionID+".hel.zip")
		session := store.CheckpointTestSession(sessionID)
		session.TargetTemplateID = "local-bare"
		absent := filepath.Join(temp, "absent-retired-clone")
		session.ProjectDirectory = &absent
		session.State = core.SessionStateStopped
		bundle := core.ProjectBundle{
			PrimaryRepo: "repo",
			Repositories: []core.ProjectRepository{{
				ID:           "repo",
				Github:       nil,
				Local:        &repo,
				Destination:  "repo",
				GitRef:       nil,
				MbxNamespace: nil,
			}},
		}
		session.Project = &core.ProjectBundleSnapshot{
			Bundle: bundle,
			Identities: map[string]core.RepositoryIdentity{
				"repo": core.RepositoryIdentityLocal{Root: repo},
			},
			NetworkSources:   map[string]core.NetworkGitSource{},
			PlainDirectories: nil,
		}
		canonical := core.CanonicalSessionSnapshot{
			UncertainSteering:    nil,
			PendingPromptContext: nil,
			CommandLedger:        nil,
			AssessmentState:      nil,
			NotificationStack:    nil,
			NativeUseEvidence:    nil,
			EventFrontier:        0,
			EventFrontierDigest:  core.RelayEventGenesisDigest,
			Session: core.CanonicalSessionState{
				Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				LastActivityAtMs: nil,
				SessionTitle:     nil,
				Configuration:    core.SessionConfiguration{},
			},
			Transcript:    []core.CanonicalTranscriptItem{},
			QueuedPrompts: []core.CanonicalQueuedPrompt{},
			Mailbox:       nil,
		}
		origin := ""
		if snapshot.Metadata.OriginURL != nil {
			origin = *snapshot.Metadata.OriginURL
		}
		delta := snapshot.Metadata
		input := checkpoint.ArchiveInput{
			Session: core.SessionManifest{
				ID:              sessionID,
				Title:           session.Title,
				HarnessKind:     session.HarnessKind,
				ProfileID:       session.LastProfile,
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
			CanonicalSession: canonical,
			NativeArtifacts:  nil,
			Repositories: []checkpoint.RepositorySnapshot{{
				Metadata: core.RepositoryMetadata{
					ID:                     "project",
					RelativeDestination:    "project",
					CheckoutSubdirectory:   nil,
					Origin:                 origin,
					PushURLs:               nil,
					RemoteWorkspace:        false,
					PlainDirectory:         false,
					BaseCommit:             "",
					HeadCommit:             snapshot.Metadata.Head.Commit,
					Branch:                 ctlStr("refs/heads/main"),
					ReviewRefsMetadataOnly: false,
					ReviewBaselineRef:      nil,
					SavedRefs:              nil,
					StashStack:             nil,
					GitOperation:           nil,
					OriginDelta:            &delta,
				},
				OriginDeltaPack:   snapshot.Pack,
				CommittedBundle:   []byte{},
				StagedPatch:       []byte{},
				UnstagedPatch:     []byte{},
				UntrackedTar:      []byte{},
				OperationPayloads: nil,
				LinkedWorktrees:   nil,
			}},
		}
		sha256, err := checkpoint.WriteArchiveHashed(archivePath, &input)
		requireNoError(t, err)
		session.Checkpoint = &core.CheckpointMetadata{
			ArchivePath:   archivePath,
			Sha256:        sha256,
			EventFrontier: 0,
			CreatedAt:     "2026-11-21T00:00:00Z",
		}

		config := ResumeCompatibilityConfig()
		podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","image":"session-base:latest"}`))
		requireNoError(t, err)
		config.Targets["podman"] = podman
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
		controller := preflightController(config, session)
		_, err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) preflightResumeOutcome {
			materialized, err := controller.ResumeSessionControlled(
				ctx, sessionID, "codex", "podman", store.SessionResumeOptions{},
				&RefusingExecutor{Value: "resume before rejecting cross-target origin-delta"})
			return preflightResumeOutcome{materialized: materialized, err: err}
		}).unpack()
		if err == nil {
			t.Fatal("cross-target resume must be refused")
		}
		detail := alternateErrorText(err)
		if tc.expectPreflightPass {
			if strings.Contains(detail, "original target") || strings.Contains(detail, "no Git origin remote") {
				t.Fatalf("%s: origin-backed OriginDelta should pass cross-target preflight: %s", caseName, detail)
			}
			resumed := controller.State.Sessions.GetShared(sessionID)
			if resumed == nil || resumed.Checkpoint == nil {
				t.Fatalf("%s: the resumed session has no checkpoint", caseName)
			}
			verified, err := checkpoint.VerifyArchiveStreaming(resumed.Checkpoint.ArchivePath)
			requireNoError(t, err)
			derived, err := bundleFromManifestForSession(&verified.Manifest, resumed, &controller.Config)
			requireNoError(t, err)
			if derived.Primary != "repo" {
				t.Fatalf("primary = %q, want repo", derived.Primary)
			}
			if url := derived.Repositories[0].URL; url == nil || *url != "https://example.com/repo.git" {
				t.Fatalf("url = %v, want https://example.com/repo.git", url)
			}
			if derived.Repositories[0].Destination != "repo" {
				t.Fatalf("destination = %q, want repo", derived.Repositories[0].Destination)
			}
		} else if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), tc.expectedMessage) {
			t.Fatalf("%s: unexpected error: %s", caseName, detail)
		}
	}
}

func TestWorkspaceToRawOriginDeltaCreatesManagedCloneInsteadOfReusingLinkedWorktree(t *testing.T) {
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	requireNoError(t, os.MkdirAll(origin, 0o777))
	convGit(t, origin, "init", "--bare", "--initial-branch=main")
	source := filepath.Join(temp, "source")
	clone := exec.Command("git", "clone", origin, source)
	if output, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("git clone: %s", output)
	}
	requireNoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("hello\n"), 0o666))
	convGit(t, source, "add", "README.md")
	convGit(t, source, "commit", "-m", "initial")
	convGit(t, source, "push", "-u", "origin", "main")

	sessionID := "w2r-origin-delta"
	// Create a legacy retained linked-worktree branch that non-OriginDelta would reuse.
	convGit(t, source, "branch", fmt.Sprintf("mj/%s", sessionID))

	session := store.CheckpointTestSession(sessionID)
	session.Project = &core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{
			PrimaryRepo: "repo",
			Repositories: []core.ProjectRepository{{
				ID:           "repo",
				Github:       nil,
				Local:        &source,
				Destination:  "repo",
				GitRef:       nil,
				MbxNamespace: nil,
			}},
		},
		Identities: map[string]core.RepositoryIdentity{
			"repo": core.RepositoryIdentityLocal{Root: source},
		},
		NetworkSources:   map[string]core.NetworkGitSource{},
		PlainDirectories: nil,
	}

	config := ResumeCompatibilityConfig()
	controller := &Controller{Config: config, State: core.NewStateState()}
	conversion, err := controller.planWorkspaceToRaw(&session, "local-bare", true, core.ProcessExecutor{})
	requireNoError(t, err)
	if conversion.reuseExistingBranch {
		t.Fatal("OriginDelta WorkspaceToRaw must never reuse a legacy linked-worktree branch")
	}
	if conversion.worktree.Kind != core.ManagedCheckoutKindClone {
		t.Fatalf("kind = %v, want Clone", conversion.worktree.Kind)
	}
}

func TestCrossTargetResumeRefusesLegacyManagedCloneStillOnDisk(t *testing.T) {
	const child = "MJ_TEST_LEGACY_CLONE_ON_DISK_REFUSAL_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	checkout, _, _ := CheckoutWithNetworkRemote(t)
	base := convGit(t, checkout, "rev-parse", "HEAD")
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "untracked-local.txt"), []byte("precious\n"), 0o666))

	snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, checkout, &checkpoint.GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             checkpoint.GitHistoryModeCloneFrom(base),
		OriginOverride:      nil,
	})
	requireNoError(t, err)

	sessionID := "legacy-clone-on-disk"
	archivePath := filepath.Join(temp, "legacy-clone.hel.zip")
	canonical := core.CanonicalSessionSnapshot{
		UncertainSteering:    nil,
		PendingPromptContext: nil,
		CommandLedger:        nil,
		AssessmentState:      nil,
		NotificationStack:    nil,
		NativeUseEvidence:    nil,
		EventFrontier:        0,
		EventFrontierDigest:  core.RelayEventGenesisDigest,
		Session: core.CanonicalSessionState{
			Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
			LastActivityAtMs: nil,
			SessionTitle:     nil,
			Configuration:    core.SessionConfiguration{},
		},
		Transcript:    []core.CanonicalTranscriptItem{},
		QueuedPrompts: []core.CanonicalQueuedPrompt{},
		Mailbox:       nil,
	}
	written, err := checkpoint.WriteArchiveHashed(archivePath, &checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              sessionID,
			Title:           "Legacy Clone",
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
			ID:                "repo",
			PrimaryRepository: "repo",
		},
		CanonicalSession: canonical,
		Repositories:     []checkpoint.RepositorySnapshot{snapshot},
		NativeArtifacts:  nil,
	})
	requireNoError(t, err)

	session := RawSessionOn("local-bare", checkout)
	session.ID = sessionID
	session.State = core.SessionStateStopped
	session.ManagedWorktree = &core.ManagedWorktree{
		SourceRepository:       checkout,
		WorktreeRoot:           checkout,
		Branch:                 "master",
		BaseCommit:             &base,
		SourceProjectDirectory: checkout,
		Kind:                   core.ManagedCheckoutKindClone,
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	session.Checkpoint = &core.CheckpointMetadata{
		CreatedAt:     "2026-11-21T00:00:00Z",
		ArchivePath:   archivePath,
		Sha256:        written,
		EventFrontier: 0,
	}

	config := core.DefaultConfig()
	config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
	podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","image":"session-base:latest"}`))
	requireNoError(t, err)
	config.Targets["podman"] = podman
	profileHome := filepath.Join(temp, "codex-home")
	requireNoError(t, os.MkdirAll(profileHome, 0o777))
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	controller := preflightController(config, session)

	_, err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) preflightResumeOutcome {
		materialized, err := controller.ResumeSessionControlled(
			ctx, sessionID, "codex", "podman", store.SessionResumeOptions{}, core.ProcessExecutor{})
		return preflightResumeOutcome{materialized: materialized, err: err}
	}).unpack()
	if err == nil {
		t.Fatal("legacy managed clone still on disk must be refused before acceptance")
	}
	detail := alternateErrorText(err)
	if !strings.Contains(detail, "This older session still has a local managed checkout on disk; resume it on its original target first, then suspend or move it.") {
		t.Fatalf("unexpected refusal: %s", detail)
	}
	if info, err := os.Stat(filepath.Join(checkout, "untracked-local.txt")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("refused resume must leave the local managed checkout and its untracked files intact")
	}
}
