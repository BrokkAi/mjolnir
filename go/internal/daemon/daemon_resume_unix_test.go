//go:build !windows

package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func holdForVerification(state *RuntimeState, profile string) {
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	state.installReportBackend(&backend)
	reports := backend.quotaReports.Lock()
	defer backend.quotaReports.Unlock()
	report := quotaReport(profile, core.HarnessKindCodex, 60, 55)
	failure, page := "account verification required", "https://accounts.google.com/v3/signin/continue"
	report.Windows, report.Error, report.AccountVerificationURL = nil, &failure, &page
	(*reports)[profile] = accounts.QuotaReportPublication{CacheIdentity: "held-identity", Report: &report}
}

// Resume checks the selected account before accepting a new launch.
func TestResumeRefusesHeldProfile(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	repository := controller.CommittedRepository(t)
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["resume-local"] = core.TargetTemplateLocalBare{}
		config.Bundles["project"] = store.LocalBundle(repository)
		for _, id := range []string{"codex", "other"} {
			home := t.TempDir()
			seedCodexLogin(t, home)
			config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindCodex, home)
		}
		return struct{}{}, nil
	})
	resumeMust(t, err)
	session := store.CheckpointTestSession("11111111111111111111111111111111")
	session.State = core.SessionStateStopped
	session.TargetTemplateID = "resume-local"
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	session.TargetRuntime = &runtime
	session.ProjectDirectory = &repository
	input := controller.CheckpointArchiveInput(session.ID, 0, nil, nil)
	cp := controller.WriteCheckpointArchiveInput(t.TempDir(), session.ID, input)
	session.Checkpoint = &cp
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	raw, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw&_pragma=busy_timeout(5000)")
	resumeMust(t, err)
	defer func() { resumeMust(t, raw.Close()) }()
	// Fail at the first durable transition, before provisioning can launch a worker.
	_, err = raw.Exec("CREATE TRIGGER forbid_resume BEFORE UPDATE OF state ON sessions WHEN OLD.state='stopped' AND NEW.state!='stopped' BEGIN SELECT RAISE(ABORT, 'Resume accepted a held account'); END;")
	resumeMust(t, err)
	for _, profile := range []string{session.LastProfile, "other"} {
		holdForVerification(state, profile)
		err := state.ResumeSession(t.Context(), resumeRequest(session.ID, session.WorkspaceID, profile, session.TargetTemplateID))
		if hint := "mj quota --profile " + profile; err == nil || !strings.Contains(err.Error(), hint) {
			t.Errorf("Resume with held profile %s: %v, want %q", profile, err, hint)
		}
		if got := resumeDurableRecord(t, session.ID); got.State != core.SessionStateStopped || got.Target != nil || got.LastProfile != session.LastProfile {
			t.Fatalf("Resume left session %s with profile %s and target %+v", got.State, got.LastProfile, got.Target)
		}
	}
	// Retry must leave the failed create available for a later attempt.
	retry := session
	retry.ID = "33333333333333333333333333333333"
	retry.State, retry.NativeSessionID, retry.Checkpoint = core.SessionStateError, nil, nil
	resumeSaveSession(t, &retry)
	_, err = raw.Exec("CREATE TRIGGER forbid_retry BEFORE UPDATE OF state ON sessions WHEN OLD.state='error' AND NEW.state='provisioning' BEGIN SELECT RAISE(ABORT, 'Retry accepted a held account'); END;")
	resumeMust(t, err)
	holdForVerification(state, retry.LastProfile)
	err = state.ResumeSession(t.Context(), resumeRequest(retry.ID, retry.WorkspaceID, retry.LastProfile, retry.TargetTemplateID))
	if err == nil || !strings.Contains(err.Error(), "mj quota --profile codex") {
		t.Errorf("Retry with held profile: %v, want mj quota --profile codex", err)
	}
	failed, err := store.ReadFailedLaunchRecord(retry.ID)
	resumeMust(t, err)
	if failed == nil {
		t.Fatal("lost failed launch record")
	}
	// A missing worker in a retained checkout also needs a fresh launch.
	session.ID = "22222222222222222222222222222222"
	root := filepath.Join(t.TempDir(), session.ID)
	resumeMust(t, os.Mkdir(root, 0700))
	// The launcher resolves symlinks, so keep the dispatcher beside its script.
	worker := filepath.Join(root, "hel")
	resumeMust(t, os.Link(core.FakeWorkerDispatcher(), worker))
	resumeMust(t, os.WriteFile(worker+".script", []byte("echo 'unexpected repair with held profile:' \"$@\" >&2; exit 1\n"), 0600))
	t.Setenv("MJ_WORKER_BINARY", worker)
	session.State = core.SessionStateError
	session.NativeSessionID, session.Checkpoint = nil, nil
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	resumeSaveSession(t, &session)
	holdForVerification(state, session.LastProfile)
	err = state.ResumeSession(t.Context(), resumeRequest(session.ID, session.WorkspaceID, session.LastProfile, session.TargetTemplateID))
	if err == nil || !strings.Contains(err.Error(), "mj quota --profile codex") {
		t.Errorf("repair with held profile: %v, want mj quota --profile codex, notices %v", err, resumeNoticeTexts(state))
	}
}

// Retry asks again where it is accepted, so a hold published while it waited
// for capacity refuses it before the failed launch is replaced.
func TestRetryRefusesHoldPublishedWhileWaiting(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := newCapacityCommitFixture(t, core.SessionStateStartupCleanup)
	const hook = "failed_create_retry_after_capacity"
	root := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_TEST_HOOK_DIR", root)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.resume(ctx) }()
	pollDaemonTest(t, daemonTestWait, "retry admission", func() bool {
		select {
		case err := <-done:
			t.Fatalf("retry ended before capacity hook: %v", err)
		default:
		}
		_, err := os.Stat(filepath.Join(root, hook+".reached"))
		return err == nil
	})
	holdForVerification(f.state, "codex")
	resumeMust(t, os.WriteFile(filepath.Join(root, hook+".continue"), nil, 0600))
	if err := <-done; err == nil || !strings.Contains(err.Error(), "mj quota --profile codex") {
		t.Fatalf("Retry with a hold published while it waited: %v, want mj quota --profile codex", err)
	}
	failed, err := store.ReadFailedLaunchRecord(f.session.ID)
	resumeMust(t, err)
	if failed == nil {
		t.Fatal("lost failed launch record")
	}
}

func TestMissingAttachedDirectoryResumesWhenRestored(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	clone := restartableQuiescedClone(t)
	session := resumeDurableRecord(t, core.LatchRelaySession)
	session.State = core.SessionStateRunning
	session.ManagedWorktree = nil
	session.Checkout = nil
	session.ProjectDirectory = &clone.checkout
	resumeSaveSession(t, session)
	channels, state := serveLiveSession(t, clone.relayRoot, false)
	moved := clone.checkout + ".moved"
	resumeMust(t, os.Rename(clone.checkout, moved))
	state.persistMissingWorkspace(t.Context(), session.ID, resumeDurableRecord(t, session.ID).UpdatedAt)
	stored := resumeDurableRecord(t, session.ID)
	if stored.State != core.SessionStateError || stored.HasRecoveryCopy() || stored.Target == nil {
		t.Fatalf("missing attached directory left state %v, copy %v, target %T", stored.State, stored.HasRecoveryCopy(), stored.Target)
	}
	notices := resumeNoticeTexts(state)
	if stored.LastError == nil || !strings.Contains(*stored.LastError, "restore") || !strings.Contains(*stored.LastError, "original path") || len(notices) != 1 || notices[0] != *stored.LastError {
		t.Fatalf("want matching directory restoration instructions in error and notice, got notices %q", notices)
	}
	request := resumeRequest(session.ID, session.WorkspaceID, session.LastProfile, session.TargetTemplateID)
	if err := state.ResumeSession(t.Context(), request); err == nil {
		t.Fatal("Resume succeeded while the directory was missing")
	}
	if got := resumeDurableRecord(t, session.ID).State; got != core.SessionStateError {
		t.Fatalf("failed Resume left session %v, want Error", got)
	}
	resumeMust(t, os.Rename(moved, clone.checkout))
	resumeMust(t, state.ResumeSession(t.Context(), request))
	clone.requireHarnessLaunch(t)
	if got := resumeDurableRecord(t, session.ID).State; got != core.SessionStateRunning {
		t.Fatalf("Resume left session %v, want Running", got)
	}
	resumeMust(t, channels.Shutdown.Shutdown(t.Context()))
}

func TestParkedWakeRefusesHoldPublishedWhileQueued(t *testing.T) {
	for _, action := range []string{"Resume", "Restart", "Unpark", "ResumeDuringMove"} {
		t.Run(action, func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			const id = core.LatchRelaySession
			dir := fakeUpgradeEngine(t, id, "parked-stopped")
			resumeMust(t, os.WriteFile(filepath.Join(dir, "continue"), nil, 0600))
			configureTopLevel(t, core.HarnessKindCodex)
			locator, template := upgradeTestTarget(t, id)
			_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
				config.Targets["local"] = template
				return struct{}{}, nil
			})
			resumeMust(t, err)
			record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateParked)
			record.Target = locator
			runtime := core.TargetRuntimeSettingsFromTemplate(template)
			record.TargetRuntime = &runtime
			resumeSaveSession(t, &record)
			state := testRuntimeStateLoadingTheStore(t)
			ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
			defer cancel()
			ahead := &lifecycleIntent{state: state, sessionID: id, ticket: &lifecycleTicket{origin: core.LifecycleOriginAutomatic}}
			withOwner(state, func(owner *runtimeStateOwner) struct{} { ahead.enqueueLocked(owner, false); return struct{}{} })
			done := make(chan error, 1)
			go func() {
				switch action {
				case "Restart":
					done <- state.RestartSession(ctx, id, false)
				case "Unpark":
					done <- state.UnparkSession(ctx, id)
				default:
					done <- state.ResumeSession(ctx, resumeRequest(id, record.WorkspaceID, record.LastProfile, record.TargetTemplateID))
				}
			}()
			lifecycleRegistryWait(t, "queued "+action, func() bool {
				select {
				case err := <-done:
					t.Fatalf("ended before queuing: %v", err)
				default:
				}
				return lifecycleRegistryIntents(state, id) == 2
			})
			if action == "ResumeDuringMove" {
				operation := retainedStartupTestMove(&record)
				operation.SourceTarget = record.Target
				operation.Phase, operation.QueueAdmissionStarted = core.MovePhaseFailed, false
				resumeMust(t, store.SaveMoveOperation(&operation))
			} else {
				holdForVerification(state, record.LastProfile)
			}
			ahead.Drop()
			err = waitForResult(t, done, action)
			if action == "ResumeDuringMove" {
				if refusal, ok := core.RefusalOf(err); !ok || !refusal.Equal(core.MoveEnvironmentHeldRefusal()) {
					t.Errorf("Resume returned %v, want unfinished Move refusal", err)
				}
				move, err := store.LoadMoveOperation(id)
				resumeMust(t, err)
				if move == nil || !move.HoldsSourceEnvironment() {
					t.Error("Resume released the Move source")
				}
			} else if err == nil || !strings.Contains(err.Error(), "mj quota --profile codex") {
				t.Errorf("%s returned %v, want mj quota --profile codex", action, err)
			}
			stored := resumeDurableRecord(t, id)
			intent, err := store.LoadWorkerRestart(id)
			resumeMust(t, err)
			if notices := resumePublicNotices(state); stored.State != core.SessionStateParked || intent != nil || len(notices) != 0 {
				t.Errorf("state %s, boot intent %+v, notices %v", stored.State, intent, notices)
			}
			for _, marker := range []string{"log", "started", "start"} {
				if parkedFileExists(filepath.Join(dir, marker)) {
					t.Errorf("unexpected Podman marker %s", marker)
				}
			}
		})
	}
}

func TestUnparkRunningSessionWithHeldProfile(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	record := saveTopLevel(t, "running-held", core.SessionStateRunning)
	state := testRuntimeStateLoadingTheStore(t)
	holdForVerification(state, record.LastProfile)
	resumeMust(t, state.UnparkSession(t.Context(), record.ID))
	if got := resumeDurableRecord(t, record.ID); got.State != core.SessionStateRunning {
		t.Fatalf("Unpark left running session %s", got.State)
	}
}

func TestRetainedMoveCleanupReportsPrivateCacheFailure(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	source := cacheFailureSession(t, "moved-session")
	root := source.ManagedWorktree.SourceRepository
	state := testRuntimeState(t)
	requireNoError(t, store.SaveSession(&source))
	env, err := store.SessionEnvironment(source.ID)
	requireNoError(t, err)
	if env == nil {
		t.Fatal("missing source environment")
	}
	// Retain the old environment while binding the session to its destination.
	body, err := json.Marshal(source)
	requireNoError(t, err)
	db, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer db.Close()
	op := "old-move"
	_, err = db.Exec("INSERT INTO retained_move_sources(operation_id,session_id,source_json,exclusions_json,created_at,environment_id) VALUES (?,?,?,'[]','now',?)", op, source.ID, string(body), env.ID)
	requireNoError(t, err)
	_, err = db.Exec("DELETE FROM environment_bindings WHERE session_id=?", source.ID)
	requireNoError(t, err)
	current := runtimeTestSession(source.ID, core.DefaultWorkspaceID, core.SessionStateRunning)
	current.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, "new", source.ID)}
	requireNoError(t, store.SaveResumedSession(&current, nil))
	remaining, err := state.TerminalMoveSources(t.Context(), source.ID, client.MoveSourcesRequest{CleanupOperationID: &op})
	requireNoError(t, err)
	if len(remaining) != 0 {
		t.Fatal("source still retained")
	}
	requirePrivateCacheWarning(t, state, source.ID, cacheDiagnostic)
}

const cacheDiagnostic = "private-cache-diagnostic"

func cacheFailureSession(t *testing.T, id string) core.SessionRecord {
	t.Helper()
	root := t.TempDir()

	core.InstallScriptOnlyFake(root, "mbx", `[ "$1" = --version ] && exit 0
echo `+cacheDiagnostic+` >&2
exit 1
`)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(buildcache.EnableForTest())

	source := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateStopped)
	source.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, "old", source.ID)}
	clone := filepath.Join(root, ".mj", "clones", source.ID)
	requireNoError(t, os.MkdirAll(clone, 0700))
	source.ProjectDirectory = &clone
	source.ManagedWorktree = &core.ManagedWorktree{Kind: core.ManagedCheckoutKindClone, SourceProjectDirectory: root, SourceRepository: root, WorktreeRoot: clone, Branch: "main", Target: core.ManagedWorktreeTargetLocal{}}
	return source
}

func TestRollbackRetainsPrivateCacheWarning(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	for _, kind := range []lifecycleKind{lifecycleKindResume, lifecycleKindMove} {
		t.Run(kind.logLabel(), func(t *testing.T) {
			session := cacheFailureSession(t, "rollback-"+kind.logLabel())
			requireNoError(t, store.SaveSession(&session))
			state := testRuntimeStateLoadingTheStore(t)
			cause := errors.New("restore failed")
			if kind == lifecycleKindMove {
				cause = core.ErrOperationCancelled
			}
			result, err := state.startOrJoinLifecycle(t.Context(), session.ID, kind, func(ctx context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				c, err := controller.ControllerLoad()
				if err != nil {
					return nil, err
				}
				source, err := store.SessionEnvironment(id)
				if err != nil {
					return nil, err
				}
				current := c.State.Sessions.GetMut(id)
				previous := *current
				current.State = core.SessionStateProvisioning
				executor := newDaemonStageReportingExecutor(control.executor(), state, id)
				executor.NotifyNotice(l10n.Msg("restoring checkout"))
				if kind == lifecycleKindMove {
					if err := state.CancelLifecycleWithIntent(ctx, id); err != nil {
						return nil, err
					}
				}
				failure, err := c.RollbackFailedResume(ctx, id, &previous, source, true, cause, executor.ShutdownInterrupted(), func(words l10n.Message) { core.NotifySessionNotice(&executor, words) })
				return nil, errors.Join(failure, err)
			})
			requireNoError(t, err)
			_, err = runtimeStateWaitLifecycleResult(t.Context(), result)
			if err == nil || !strings.Contains(err.Error(), cause.Error()) {
				t.Fatalf("rollback: %v", err)
			}
			if len(state.ActiveLifecycles()) != 0 {
				t.Fatal("lifecycle still present")
			}
			requirePrivateCacheWarning(t, state, session.ID, cacheDiagnostic)
		})
	}
}

func TestKeptWorktreeNoticeSurvivesSessionRemoval(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	for i, action := range []string{"delete", "archive", "lost", "retired", "startup"} {
		t.Run(action, func(t *testing.T) {
			id := fmt.Sprintf("%032x", i+1)
			repository := controller.CommittedRepository(t)
			session := controller.ManagedWorktreeSession(repository, id)
			root := session.ManagedWorktree.WorktreeRoot
			registration := store.TestGit(root, []string{"rev-parse", "--absolute-git-dir"})
			locked := action == "archive" || action == "retired"
			if locked {
				store.TestGit(repository, []string{"worktree", "lock", root})
			} else {
				store.TestGit(repository, []string{"init", "--bare", filepath.Join(registration, "modules", "sub")})
			}
			resumeMust(t, os.RemoveAll(root))
			session.Checkpoint = nil
			switch action {
			case "lost":
				session.State = core.SessionStateLost
			case "startup":
				session.State = core.SessionStateDestroying
			}
			resumeSaveSession(t, &session)
			if action == "retired" {
				resumeMust(t, store.RetireTestHarness(id))
			}
			state := testRuntimeStateLoadingTheStore(t)
			ctx := t.Context()
			switch action {
			case "archive":
				resumeMust(t, state.archiveStoppedSession(ctx, resumeArchiveCandidate(t, id)))
			case "lost":
				state.discardLostSession(ctx, id)
			case "startup":
				skipped, err := state.recoverDestruction(ctx, id, nil)
				resumeMust(t, err)
				if skipped {
					t.Fatal("startup skipped the interrupted destroy")
				}
			default:
				resumeMust(t, state.ForceDestroySession(ctx, id, controller.BranchDispositionKeep))
			}

			stored, err := store.LoadState()
			resumeMust(t, err)
			retired, err := store.LoadRetiredHarnessSession(id)
			resumeMust(t, err)
			if stored.Sessions.ContainsKey(id) || retired != nil {
				t.Fatal("session still present after teardown")
			}
			_, err = os.Stat(registration)
			resumeMust(t, err)

			var kept []surfaceNotice
			state.notices.With(func(notices *[]surfaceNotice) {
				for _, entry := range *notices {
					if entry.notice.SessionID == id && strings.Contains(entry.notice.Text, "unpushed commits or stashes") {
						kept = append(kept, entry)
					}
				}
			})
			if len(kept) != 1 {
				t.Fatalf("want one notice about kept Git data, got %v", resumeNoticeTexts(state))
			}
			entry := kept[0]
			text := entry.notice.Text
			if entry.publicWords == nil || entry.publicWords.English() != text || strings.Contains(text, repository) {
				t.Fatalf("expected the same public-safe notice on both surfaces, got %+v", entry)
			}
			fr := l10n.For("fr")
			if translated := entry.notice.In(fr).Text; translated == text || translated != entry.publicWords.In(fr) {
				t.Fatalf("expected matching French notices, got %q and %q", translated, entry.publicWords.In(fr))
			}
			if !strings.Contains(strings.ReplaceAll(text, ".mj/worktrees/"+id, ""), "worktrees/"+filepath.Base(registration)) ||
				!strings.Contains(text, "git worktree remove .mj/worktrees/"+id) ||
				strings.Contains(text, "git worktree unlock .mj/worktrees/"+id) != locked {
				t.Fatalf("missing registration or incorrect cleanup instructions in %q", text)
			}
		})
	}
}

// A stopped session whose Podman container Suspend kept, because no recovery
// copy covers its checkout, restarts that container on Resume instead of
// refusing: the stop's wire files are removed, the session is recorded in
// Error with its target, and its environment is active again. The repair that
// follows starts the container and removes the wire files in the same pass;
// the fake host cannot stage a worker, so that repair ends in a failure that
// keeps the environment.
func TestResumeRestartsAStoppedKeptTargetInPlace(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	var container core.ContainerTemplate
	resumeMust(t, json.Unmarshal([]byte("{}"), &container))
	target := core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder.test", ExtraArgs: []string{}}, ContainerTemplate: container}
	profileHome := t.TempDir()
	resumeMust(t, os.WriteFile(filepath.Join(profileHome, "auth.json"), []byte("{}"), 0o600))
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["remote"] = target
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
		github := "https://github.com/example/p1.git"
		config.Bundles["project"] = core.ProjectBundle{
			PrimaryRepo:  "app",
			Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		}
		return struct{}{}, nil
	})
	resumeMust(t, err)
	session := runtimeTestSession(strings.Repeat("1", 32), core.DefaultWorkspaceID, core.SessionStateStopped)
	session.TargetTemplateID = "remote"
	settings := core.TargetRuntimeSettingsFromTemplate(target)
	session.TargetRuntime = &settings
	containerID, err := core.ResourceName(session.ID)
	resumeMust(t, err)
	session.Target = core.TargetLocatorSshPodman{Host: "builder.test", ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	session.SetLastFailure(core.SessionFailureDeferredCleanupKeptCheckout, "deferred target cleanup failed: kept")
	resumeSaveSession(t, &session)
	environment, err := store.SessionEnvironment(session.ID)
	resumeMust(t, err)
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	resumeMust(t, err)

	// A Podman host with the session's one container, stopped until started.
	host := t.TempDir()
	log := filepath.Join(host, "commands")
	for _, state := range []string{"exited", "running"} {
		listing := podmanTestListing(containerID, session.ID, state)
		inspect := fmt.Sprintf(`[{"Id":"%064x","Name":"/%s","Config":{"Labels":{%q:"true",%q:%q}},"State":{"Status":%q}}]`, 1, containerID, core.ManagedLabel, core.SessionLabel, session.ID, state)
		resumeMust(t, os.WriteFile(filepath.Join(host, "listing-"+state), listing, 0o600))
		resumeMust(t, os.WriteFile(filepath.Join(host, "inspect-"+state), []byte(inspect), 0o600))
	}
	resumeMust(t, os.WriteFile(filepath.Join(host, "state"), []byte("exited\n"), 0o600))
	t.Setenv("KEPT_HOST", host)
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	core.InstallFakeCommand(bin, "ssh", `#!/bin/sh
for arg do remote=$arg; done
echo "$remote" >> "$KEPT_HOST/commands"
state=$(cat "$KEPT_HOST/state")
case "$remote" in
 *"{{json .Mounts}}"*) echo '[]' ;;
 *"'container' 'ls'"*) cat "$KEPT_HOST/listing-$state" ;;
 *"'container' 'inspect'"*) cat "$KEPT_HOST/inspect-$state" ;;
 *"'start' '"*) echo running > "$KEPT_HOST/state" ;;
 *"'rm' '-f'"*|*"'sh' '-c' ':'"*) ;;
 *"worker liveness"*) echo dead ;;
 *"resume-checkout-recovery.json"*) echo recoverable ;;
 *"present"*) echo present ;;
 *) echo "unexpected command: $remote" >&2; exit 1 ;;
esac
`)

	state := testRuntimeStateLoadingTheStore(t)
	resumeErr := state.ResumeSession(t.Context(), resumeRequest(session.ID, session.WorkspaceID, session.LastProfile, session.TargetTemplateID))

	// The host's script creates its log when the first command reaches it.
	commands, readErr := os.ReadFile(log)
	if !errors.Is(readErr, os.ErrNotExist) {
		resumeMust(t, readErr)
	}
	if resumeErr != nil && (strings.Contains(resumeErr.Error(), "deferred target cleanup failed") || strings.Contains(resumeErr.Error(), session.KeptCheckoutRefusal().Error())) {
		t.Fatalf("Resume refused a kept target it can restart: %v\ncommands:\n%s", resumeErr, commands)
	}
	started, err := os.ReadFile(filepath.Join(host, "state"))
	resumeMust(t, err)
	if strings.TrimSpace(string(started)) != "running" {
		t.Fatalf("the stopped container was not started; commands:\n%s", commands)
	}
	// The repair starts the container, then removes the stop's wire files.
	if removed, startedAt := strings.Index(string(commands), "'rm' '-f'"), strings.Index(string(commands), "'podman' 'start'"); removed < 0 || removed < startedAt {
		t.Fatalf("the stop's wire files were not removed after the start; commands:\n%s", commands)
	}
	stored := resumeDurableRecord(t, session.ID)
	// The fake host cannot stage a worker, so the repair that follows the
	// reopen ends in a failure that keeps the environment: Error, same target.
	if stored.State != core.SessionStateError || !reflect.DeepEqual(stored.Target, session.Target) {
		t.Fatalf("stored record = %s, target %#v; want Error with the kept target", stored.State, stored.Target)
	}
	reopened, err := store.SessionEnvironment(session.ID)
	resumeMust(t, err)
	if reopened.ID != environment.ID || reopened.Phase != store.EnvironmentPhaseActive {
		t.Fatalf("environment = %+v, want %s active", reopened, environment.ID)
	}
}
