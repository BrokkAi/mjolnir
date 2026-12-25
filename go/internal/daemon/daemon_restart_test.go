// Port of the inline test module `tests` of mj-daemon/src/daemon/restart.rs,
// and of the tests of mj-daemon/src/daemon/tests.rs that exercise only
// restart.rs (restart_checkpoint_matches, restart_intent_was_superseded and
// the target probe).

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestRestartFallbackRequiresConfirmedTargetAbsence(t *testing.T) {
	if !fallbackIsSafe(targets.TargetAvailabilityMissing) {
		t.Fatal("a missing target is a safe fallback")
	}
	if !fallbackIsSafe(targets.TargetAvailabilityUnreachable) {
		t.Fatal("an unreachable target is a safe fallback")
	}
	if fallbackIsSafe(targets.TargetAvailabilityReachable) {
		t.Fatal("a reachable target is not a safe fallback")
	}
}

func TestRestartRecoveryRequiresTheCheckpointBoundToItsIntent(t *testing.T) {
	record := runtimeTestSession("session-1", "workspace", core.SessionStateClosing)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: "/tmp/session-1"}
	record.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "/tmp/session-1.tar",
		Sha256:        "fresh-checkpoint",
		CreatedAt:     "2026-10-03T00:00:00Z",
		EventFrontier: 7,
	}
	intent := store.SessionRestartIntent{
		SessionID:                       "session-1",
		OperationID:                     "restart-1",
		Phase:                           store.SessionRestartPhaseStopping,
		CheckpointStarted:               true,
		ContainerRecreationAcknowledged: true,
	}

	if restartCheckpointMatches(&record, &intent) {
		t.Fatal("an intent without a checkpoint identity matched")
	}
	older := "older-checkpoint"
	intent.CheckpointSHA256 = &older
	if restartCheckpointMatches(&record, &intent) {
		t.Fatal("an intent bound to an older checkpoint matched")
	}
	fresh := "fresh-checkpoint"
	intent.CheckpointSHA256 = &fresh
	if !restartCheckpointMatches(&record, &intent) {
		t.Fatal("an intent bound to the record's checkpoint did not match")
	}
	handoff := *record.Checkpoint
	handoff.Sha256 = "handoff"
	intent.Handoff = &handoff
	if restartCheckpointMatches(&record, &intent) {
		t.Fatal("a handoff takes precedence over the record's checkpoint")
	}
	named := "handoff"
	intent.CheckpointSHA256 = &named
	if !restartCheckpointMatches(&record, &intent) {
		t.Fatal("an intent bound to its handoff did not match")
	}
	record.Checkpoint = nil
	if !restartCheckpointMatches(&record, &intent) {
		t.Fatal("a handoff stands without a checkpoint on the record")
	}
}

func TestRestartRecoveryDiscardsIntentsSupersededBySuspendOrDestroy(t *testing.T) {
	stopped, destroying := core.SessionStateStopped, core.SessionStateDestroying
	if !restartIntentWasSuperseded(&stopped, store.SessionRestartPhaseStopping) {
		t.Fatal("a stopped session supersedes a Stopping intent")
	}
	if !restartIntentWasSuperseded(&destroying, store.SessionRestartPhaseFallback) {
		t.Fatal("a destroying session supersedes a Fallback intent")
	}
	if restartIntentWasSuperseded(&stopped, store.SessionRestartPhaseFallback) {
		t.Fatal("a stopped session does not supersede a Fallback intent")
	}
}

// statusExecutor answers every command with one exit status and stdout.
type statusExecutor struct {
	core.CommandExecutorDefaults
	status int
	stdout []byte
}

func (statusExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e statusExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e statusExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e statusExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e statusExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e statusExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e statusExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{Status: e.status, Stdout: append([]byte{}, e.stdout...), Stderr: []byte{}}, nil
}

func TestRestartTargetProbeOnlyAllowsFallbackForAProvenMissingTarget(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	projection := state.controllerProjection()
	containerID, err := core.ResourceName("session-1")
	if err != nil {
		t.Fatal(err)
	}
	missing := runtimeTestSession("session-1", "workspace", core.SessionStateClosing)
	missing.Target = core.TargetLocatorLocalPodman{
		ContainerID:      containerID,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	projection.State.Sessions.Insert(missing.ID, missing)
	unavailable, err := restartTargetAvailability(&projection, "session-1", statusExecutor{status: 1})
	if err != nil {
		t.Fatal(err)
	}
	if unavailable != targets.TargetAvailabilityMissing {
		t.Fatalf("availability = %v, want Missing", unavailable)
	}
	if !fallbackIsSafe(unavailable) {
		t.Fatal("a proven missing target must allow the fallback")
	}

	reachable := runtimeTestSession("bare-session", "workspace", core.SessionStateClosing)
	reachable.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/tmp/bare-session")}
	projection.State.Sessions.Insert(reachable.ID, reachable)
	availability, err := restartTargetAvailability(&projection, "bare-session", statusExecutor{status: 0})
	if err != nil {
		t.Fatal(err)
	}
	if availability != targets.TargetAvailabilityReachable {
		t.Fatalf("availability = %v, want Reachable", availability)
	}
	if fallbackIsSafe(availability) {
		t.Fatal("a reachable target must refuse the fallback")
	}

	apple := runtimeTestSession("apple-session", "workspace", core.SessionStateClosing)
	apple.TargetTemplateID = "mac-apple"
	appleID, err := core.ResourceName("apple-session")
	if err != nil {
		t.Fatal(err)
	}
	apple.Target = core.TargetLocatorSshAppleContainer{Host: "mac.test", ContainerID: appleID}
	template, err := core.UnmarshalTargetTemplateJSON([]byte(`{
		"kind": "ssh-apple-container",
		"host": "mac.test",
		"image": "example.invalid/agent:latest"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	projection.Config.Targets["mac-apple"] = template
	projection.State.Sessions.Insert(apple.ID, apple)
	// Hard-won: f6b68bcc9: SSH failure during Apple Restart was not classified as unreachable.
	unreachable, err := restartTargetAvailability(&projection, "apple-session", statusExecutor{status: 255})
	if err != nil {
		t.Fatal(err)
	}
	if unreachable != targets.TargetAvailabilityUnreachable {
		t.Fatalf("a lost SSH connection must preserve the retained Apple container: availability = %v", unreachable)
	}
}

// A session can stop while a Restart waits, and `mj restart` does not read the
// published offer, so the admitted Restart refuses an inactive session itself.
// A stopped session keeps its target while cleanup is deferred, which must not
// let the Restart reach that environment. An active session without a relay
// actor is refused the same way (#2378), and so is a new container upgrade,
// which must not leave an intent that then blocks Resume.
func TestRestartWithoutAWorkerIsRefusedWithWhatToDoInstead(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := testRuntimeStateWithStoppedManager(t)
	archive := &core.CheckpointMetadata{ArchivePath: "sessions/copy.hel.zip", Sha256: strings.Repeat("a", 64), CreatedAt: "2026-09-03T00:00:00Z"}
	kept := core.TargetLocatorLocalPodman{ContainerID: "kept", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	for _, tc := range []struct {
		id     string
		state  core.SessionState
		target core.TargetLocator
		copy   *core.CheckpointMetadata
		want   []string
	}{
		{"stopped", core.SessionStateStopped, nil, archive, []string{"is suspended", "`mj resume --session stopped`"}},
		{"stopped-target", core.SessionStateStopped, kept, archive, []string{"is suspended", "`mj resume --session stopped-target`"}},
		{"stopped-no-copy", core.SessionStateStopped, nil, nil, []string{"cannot be resumed", "`mj destroy --session stopped-no-copy`"}},
		{"lost", core.SessionStateLost, nil, archive, []string{"was lost", "`mj resume --session lost`"}},
		{"data-loss", core.SessionStateDestroyedWithDataLoss, nil, archive, []string{"cannot be resumed", "`mj destroy --session data-loss`"}},
		{"error-copy", core.SessionStateError, nil, archive, []string{"session failed", "`mj resume --session error-copy`"}},
		{"error-target", core.SessionStateError, kept, nil, []string{"session failed", "`mj resume --session error-target`"}},
		{"error-nothing", core.SessionStateError, nil, nil, []string{"cannot be resumed", "`mj destroy --session error-nothing`"}},
		{"failed-launch", core.SessionStateStartupCleanup, kept, nil, []string{"session failed", "`mj resume --session failed-launch`"}},
		{"destroying", core.SessionStateDestroying, kept, archive, []string{"cannot be resumed", "`mj destroy --session destroying`"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			session := runtimeTestSession(tc.id, "default", tc.state)
			session.Target, session.Checkpoint = tc.target, tc.copy
			if tc.id != "failed-launch" {
				// A session that opened its conversation is not a failed launch.
				native := "native-" + tc.id
				session.NativeSessionID = &native
			}
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			insertTestSession(state, session)
			before, err := store.LoadSessionRecord(tc.id)
			if err != nil {
				t.Fatal(err)
			}
			started, err := state.startRestartSession(t.Context(), tc.id, false, nil)
			if err != nil {
				t.Fatalf("start the restart: %v", err)
			}
			_, restartErr := started.confirmAcceptance(t.Context())
			upgradeErr := state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{
				Selection:                    core.ContainerUpgradePreview{SessionID: tc.id, Available: true},
				AcknowledgeWritableLayerLoss: true,
			})
			for operation, err := range map[string]error{"restart": restartErr, "container upgrade": upgradeErr} {
				refusal, refused := core.RefusalOf(err)
				if !refused {
					t.Fatalf("%s error = %v, want a refusal", operation, err)
				}
				for _, want := range tc.want {
					if !strings.Contains(refusal.Message(), want) {
						t.Fatalf("%s refusal = %q, want %q", operation, refusal.Message(), want)
					}
				}
			}
			if intent, err := store.LoadSessionRestart(tc.id); err != nil || intent != nil {
				t.Fatalf("the refusal left intent %+v, error %v", intent, err)
			}
			after, err := store.LoadSessionRecord(tc.id)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("the refusal changed the record\nbefore %+v\n after %+v", before, after)
			}
			notices, err := store.LoadSessionNotices(tc.id)
			if err != nil || len(notices) != 0 {
				t.Fatalf("the refusal left notices %+v, error %v", notices, err)
			}
		})
	}
}

// Older daemons persisted the Fallback phase for restart recovery at startup.
func TestLegacyRestartFallbackOffersResumeOnlyForMissingContainersWithARecoveryCopy(t *testing.T) {
	isolateTestStore(t)
	cfg := core.DefaultConfig()
	cfg.Targets["podman"] = core.TargetTemplateLocalPodman{}
	state := testRuntimeStateWith(t, controller.Controller{Config: cfg, State: core.NewStateState()})
	id := "session-1"
	containerID, err := core.ResourceName(id)
	if err != nil {
		t.Fatal(err)
	}
	recoveryCopy := &core.CheckpointMetadata{ArchivePath: "session.tar"}
	stopped := fmt.Appendf(nil, `[{"Config":{"Labels":{%q:"true",%q:%q}},"State":{"Status":"exited"}}]`, core.ManagedLabel, core.SessionLabel, id)
	for _, tc := range []struct {
		name       string
		status     int
		stdout     []byte
		checkpoint *core.CheckpointMetadata
		want       string
	}{
		{"missing with copy", 1, nil, recoveryCopy, "Resume the session"},
		{"missing without copy", 1, nil, nil, "Start a new session"},
		{"unreachable", 125, nil, recoveryCopy, "check the session's container"},
		{"still there", 0, stopped, recoveryCopy, "still exists"},
		{"removal interrupted with copy", core.ContainerExistsRemovalInterrupted, nil, recoveryCopy, "Resume removes the rest of the container"},
		{"removal interrupted without copy", core.ContainerExistsRemovalInterrupted, nil, nil, "Start a new session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projection := state.controllerProjection()
			session := runtimeTestSession(id, "workspace", core.SessionStateClosing)
			session.TargetTemplateID = "podman"
			session.Target = core.TargetLocatorLocalPodman{ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
			session.Checkpoint = tc.checkpoint
			projection.State.Sessions.Insert(id, session)
			err := state.restartFallback(t.Context(), new(core.SessionAdmission), id, "restart-1", &projection, statusExecutor{status: tc.status, stdout: tc.stdout}, new(atomic.Bool))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("fallback error = %v, want %q", err, tc.want)
			}
			message := err.Error()
			if tc.status == 125 || tc.status == 0 {
				if _, refused := core.RefusalOf(err); refused || strings.Contains(message, "Resume") {
					t.Fatalf("a container that may still exist was refused as gone: %v", err)
				}
				return
			}
			if tc.checkpoint == nil && (!strings.Contains(message, "no recovery copy") || strings.Contains(message, "Resume")) {
				t.Fatalf("wrong advice without a recovery copy: %v", err)
			}
			interrupted := tc.status == core.ContainerExistsRemovalInterrupted
			if errors.Is(err, targets.ErrContainerRemovalInterrupted) != interrupted || strings.Contains(message, "no longer exists") == interrupted {
				t.Fatalf("interrupted removal %v reported as %v", interrupted, err)
			}
			refusal, ok := core.RefusalOf(err)
			if !ok || refusal.Kind() != core.RefusalKindPrecondition || !refusal.IsFinal() {
				t.Fatalf("want a final precondition refusal, got %v", err)
			}
			if words := refusal.Words(); words.In(l10n.For("fr")) == words.English() {
				t.Fatalf("missing French translation for %v", err)
			}
		})
	}
}

// A Restart recovered after a daemon replacement that the fallback refuses
// tells each reader why in their language: the refusal inside the notice too,
// not only the sentence around it. An error that is not a refusal keeps its
// whole English chain, and the log keeps the chain either way.
func TestRestartRecoveryNoticeWordsTheRefusalInEachReadersLanguage(t *testing.T) {
	isolateTestStore(t)
	cfg := core.DefaultConfig()
	cfg.Targets["podman"] = core.TargetTemplateLocalPodman{}
	state := testRuntimeStateWith(t, controller.Controller{Config: cfg, State: core.NewStateState()})
	id := "session-1"
	containerID, err := core.ResourceName(id)
	if err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"removal interrupted", core.ContainerExistsRemovalInterrupted},
		{"engine unreachable", 125},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			projection := state.controllerProjection()
			session := runtimeTestSession(id, "workspace", core.SessionStateClosing)
			session.TargetTemplateID = "podman"
			session.Target = core.TargetLocatorLocalPodman{ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
			session.Checkpoint = &core.CheckpointMetadata{ArchivePath: "session.tar"}
			projection.State.Sessions.Insert(id, session)
			refused := state.restartFallback(t.Context(), new(core.SessionAdmission), id, "restart-1", &projection, statusExecutor{status: tc.status}, new(atomic.Bool))
			// What the recovery's waiter reads back from the lifecycle result.
			failure := lifecycleFailureOf(fmt.Errorf("restart session %s: %w", id, refused))
			waited := lifecycleResultError(&failure)
			chain := errorChainText(waited)

			state.reportRestartRecoveryFailure(id, waited)
			notices := state.notices.Lock()
			notice := (*notices)[len(*notices)-1].notice
			state.notices.Unlock()

			if !strings.Contains(logs.String(), chain) {
				t.Fatalf("log = %q, want the whole chain %q", logs.String(), chain)
			}
			refusal, isRefusal := core.RefusalOf(waited)
			if !isRefusal {
				if want := "Restart could not recover automatically: " + chain; notice.Text != want {
					t.Fatalf("notice = %q, want %q", notice.Text, want)
				}
				return
			}
			for _, language := range []l10n.Language{"fr", "es", "pt-BR"} {
				l := l10n.For(language)
				want := l.F("Restart could not recover automatically: %s", refusal.Words().In(l))
				if got := notice.In(l).Text; got != want {
					t.Fatalf("%s notice = %q, want %q", language, got, want)
				}
				if strings.Contains(want, refusal.Message()) {
					t.Fatalf("%s has no translation of the refusal %q", language, refusal.Message())
				}
			}
		})
	}
}

// A Restart that an older daemon left in its fallback phase can never finish
// on a container session, because Restart never replaces a container. Once it
// is refused with guidance that replaces a retry, it is retired: the refusal
// stays on the session, and the next daemon start has nothing to replay. One
// that could not inspect the container is kept for the next start, and so is
// one whose daemon shut down before it saved the refusal.
func TestLegacyRestartFallbackRefusedForGoodIsNotReplayedOnTheNextStart(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	// No engine can run, so the container of "session-unknown" cannot be inspected.
	t.Setenv("PATH", t.TempDir())
	cfg := core.DefaultConfig()
	cfg.Targets["podman"] = core.TargetTemplateLocalPodman{}
	// The older daemon's fallback suspended "session-gone" and removed its
	// container, and nothing is left to resume from.
	for _, id := range []string{"session-gone", "session-unknown"} {
		session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateStopped)
		session.TargetTemplateID = "podman"
		native := "native-" + id
		session.NativeSessionID = &native
		if id == "session-unknown" {
			containerID, err := core.ResourceName(id)
			if err != nil {
				t.Fatal(err)
			}
			session.Target = core.TargetLocatorLocalPodman{ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		}
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		if _, err := store.BeginSessionRestart(id, "legacy-"+id, new(atomic.Bool), false); err != nil {
			t.Fatal(err)
		}
		if err := store.AdvanceSessionRestart(id, "legacy-"+id, store.SessionRestartPhaseFallback); err != nil {
			t.Fatal(err)
		}
	}
	// startDaemon runs the restart recovery of one daemon start. It returns
	// the sessions it recovered and the error of each whose lifecycle it could
	// still wait on. A recovery that finished and removed its lifecycle first
	// has committed its outcome to the store.
	startDaemon := func() (map[string]struct{}, map[string]error) {
		t.Helper()
		loaded, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		state := testRuntimeStateWith(t, controller.Controller{Config: cfg, State: loaded})
		intents, err := store.LoadSessionRestarts()
		if err != nil {
			t.Fatal(err)
		}
		owned, err := state.recoverRestarts(t.Context(), intents)
		if err != nil {
			t.Fatal(err)
		}
		waited := map[string]error{}
		for id := range owned {
			result := withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch {
				if active, ok := owner.lifecycle[id]; ok {
					return active.result.Clone()
				}
				return nil
			})
			if result == nil {
				continue
			}
			_, waited[id] = runtimeStateWaitLifecycleResult(t.Context(), result)
			result.Close()
		}
		return owned, waited
	}

	// Shutdown stops this daemon after the refusal but before it is saved.
	loaded, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	stopping := testRuntimeStateWith(t, controller.Controller{Config: cfg, State: loaded})
	legacy, err := store.LoadSessionRestart("session-gone")
	if err != nil || legacy == nil {
		t.Fatalf("legacy intent = %+v (%v)", legacy, err)
	}
	key := "recovery:" + legacy.OperationID
	started, err := stopping.admitLifecycleMode(t.Context(), "session-gone", lifecycleKindRestart, lifecycleStart{
		origin:     core.LifecycleOriginAutomatic,
		requestKey: &key,
		phase:      lifecyclePhaseExecuting{},
	}, nil, admissionModeReplay, false, func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, admission core.SessionAdmission, prepared *controller.PreparedWorker) (daemonLifecycleResult, error) {
		// Shutdown stops the operation without cancelling the work.
		control.interruptCancelledCleanup()
		return state.restartAdmittedInner(ctx, &admission, sessionID, control, *legacy, prepared)
	})
	if err != nil {
		t.Fatal(err)
	}
	started.destroyAdmission.Release()
	_, stoppedErr := runtimeStateWaitLifecycleResult(t.Context(), started.result)
	started.result.Close()
	if refusal, ok := core.RefusalOf(stoppedErr); !ok || !refusal.IsFinal() {
		t.Fatalf("stopped Restart error = %v, want the final refusal", stoppedErr)
	}
	if intent, err := store.LoadSessionRestart("session-gone"); err != nil || !reflect.DeepEqual(intent, legacy) {
		t.Fatalf("intent after shutdown = %+v (%v), want %+v kept", intent, err, legacy)
	}
	if saved, err := store.LoadSessionRecord("session-gone"); err != nil || saved == nil || saved.LastError != nil {
		t.Fatalf("record after shutdown = %+v (%v), want no recorded failure", saved, err)
	}
	if notices, err := store.LoadSessionNotices("session-gone"); err != nil || len(notices) != 0 {
		t.Fatalf("notices after shutdown = %+v (%v), want none", notices, err)
	}

	recovered, first := startDaemon()
	if len(recovered) != 2 {
		t.Fatalf("the first start recovered %v, want both legacy intents", recovered)
	}
	if err, ok := first["session-gone"]; ok {
		if refusal, refused := core.RefusalOf(err); !refused || !refusal.IsFinal() {
			t.Fatalf("recovered Restart error = %v, want a final refusal", err)
		}
	}
	if intent, err := store.LoadSessionRestart("session-gone"); err != nil || intent != nil {
		t.Fatalf("the refused intent was kept: %+v (%v)", intent, err)
	}
	refused, err := store.LoadSessionRecord("session-gone")
	if err != nil || refused == nil || refused.LastError == nil || !strings.Contains(*refused.LastError, "Start a new session") {
		t.Fatalf("saved record = %+v (%v), want the refusal in last_error", refused, err)
	}
	notices, err := store.LoadSessionNotices("session-gone")
	if err != nil || len(notices) != 1 {
		t.Fatalf("notices = %+v (%v), want the one refusal", notices, err)
	}
	if _, refused := core.RefusalOf(first["session-unknown"]); refused || first["session-unknown"] == nil {
		t.Fatalf("uninspected container error = %v, want a failure that is not a refusal", first["session-unknown"])
	}

	recoveredAgain, second := startDaemon()
	if _, replayed := recoveredAgain["session-gone"]; replayed || len(recoveredAgain) != 1 || second["session-unknown"] == nil {
		t.Fatalf("the next start recovered %v (%v), want only the uninspected container again", recoveredAgain, second)
	}
	again, err := store.LoadSessionRecord("session-gone")
	if err != nil || !reflect.DeepEqual(again, refused) {
		t.Fatalf("the next start changed the record\nbefore %+v\n after %+v (%v)", refused, again, err)
	}
	if after, err := store.LoadSessionNotices("session-gone"); err != nil || !reflect.DeepEqual(after, notices) {
		t.Fatalf("notices after the next start = %+v (%v), want %+v", after, err, notices)
	}
}
