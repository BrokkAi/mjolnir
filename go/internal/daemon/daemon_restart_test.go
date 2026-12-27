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
	"os"
	"reflect"
	"slices"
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
	if !restartIntentWasSuperseded(&stopped, store.SessionRestartPhaseStopping, false) {
		t.Fatal("a stopped session supersedes a Stopping intent")
	}
	if !restartIntentWasSuperseded(&destroying, store.SessionRestartPhaseFallback, false) {
		t.Fatal("a destroying session supersedes a Fallback intent")
	}
	if restartIntentWasSuperseded(&stopped, store.SessionRestartPhaseFallback, true) {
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
		// Resume refuses StartupCleanup unless it is a failed first launch, so
		// a recovery copy must not bring Resume advice before cleanup ends.
		{"cleanup-copy", core.SessionStateStartupCleanup, kept, archive, []string{"still cleaning up", "Wait for the cleanup to finish"}},
		{"cleanup-nothing", core.SessionStateStartupCleanup, kept, nil, []string{"still cleaning up", "Wait for the cleanup to finish"}},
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
			// With nothing to upgrade to, the answer is a final refusal too,
			// and it comes before anything else about the session is asked.
			sameImageErr := state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{
				Selection:                    core.ContainerUpgradePreview{SessionID: tc.id},
				AcknowledgeWritableLayerLoss: true,
			})
			if refusal, refused := core.RefusalOf(sameImageErr); !refused || !refusal.IsFinal() || refusal.Kind() != core.RefusalKindPrecondition ||
				!strings.Contains(refusal.Message(), "already uses the selected image") {
				t.Fatalf("upgrade to the same image error = %v, want a final precondition refusal", sameImageErr)
			}
			missingAcknowledgmentErr := state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{
				Selection: core.ContainerUpgradePreview{SessionID: tc.id, Available: true},
			})
			if refusal, refused := core.RefusalOf(missingAcknowledgmentErr); !refused || refusal.Kind() != core.RefusalKindUnusable {
				t.Fatalf("upgrade without acknowledgment error = %v, want an unusable-request refusal", missingAcknowledgmentErr)
			}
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
				// Cleanup can still leave a resumable session, so only its
				// refusal invites a retry; every other answer is final.
				if retryable := strings.HasPrefix(tc.id, "cleanup-"); refusal.IsFinal() == retryable {
					t.Fatalf("%s refusal final = %v, want %v", operation, refusal.IsFinal(), !retryable)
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
// Its refusal offers Resume only where Resume can go on: from a recovery copy
// of the session's own environment, or in a failed session's container that is
// still there. Where the session admits a new Restart, the refusal offers that
// instead. An engine that cannot answer gets no advice, because the container
// may or may not exist.
func TestLegacyRestartFallbackOffersResumeOnlyWhereResumeCanGoOn(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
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
	// "subagent-1" is a sub-agent that works in the container of "session-1".
	// Resume cannot restore it from a recovery copy of its own.
	parent := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("subagent-1", core.DefaultWorkspaceID, core.SessionStateStopped)
	if err := store.SaveSubagentSession(&child, &core.SubagentRecord{
		Kind:             core.SubagentKindWorker,
		ChildSessionID:   child.ID,
		ParentSessionID:  id,
		TaskName:         "inspect",
		ProfileID:        child.LastProfile,
		WorkingDirectory: ".",
		InitialPrompt:    "inspect",
		RequestKey:       "inspect",
		CreatedAt:        child.CreatedAt,
	}); err != nil {
		t.Fatal(err)
	}
	if owner, err := store.SessionEnvironmentOwner(child.ID); err != nil || owner == nil || *owner != id {
		t.Fatalf("environment owner of the sub-agent = %v (%v), want %s", owner, err, id)
	}
	borrowedAdvice := core.BorrowedRecoveryRefusal().Message()
	for _, tc := range []struct {
		name       string
		borrowed   bool
		state      core.SessionState
		status     int
		stdout     []byte
		checkpoint *core.CheckpointMetadata
		want       string
	}{
		{"borrowed missing with copy", true, core.SessionStateStopped, 1, nil, recoveryCopy, borrowedAdvice},
		{"borrowed still there suspended with copy", true, core.SessionStateStopped, 0, stopped, recoveryCopy, borrowedAdvice},
		{"missing with copy", false, core.SessionStateClosing, 1, nil, recoveryCopy, "Resume the session to continue from its latest recovery copy"},
		{"missing without copy", false, core.SessionStateClosing, 1, nil, nil, "Start a new session"},
		{"unreachable", false, core.SessionStateClosing, 125, nil, recoveryCopy, "check the session's container"},
		{"still there", false, core.SessionStateClosing, 0, stopped, nil, "Restart cannot continue in it. Resume the session to continue."},
		{"still there after a failure", false, core.SessionStateError, 0, stopped, nil, "Restart cannot continue in it. Resume the session to continue."},
		{"still there suspended with copy", false, core.SessionStateStopped, 0, stopped, recoveryCopy, "Resume the session to continue from its latest recovery copy"},
		{"still there suspended without copy", false, core.SessionStateStopped, 0, stopped, nil, "Start a new session"},
		{"still there while provisioning", false, core.SessionStateProvisioning, 0, stopped, nil, "Restart cannot continue in it. Resume the session to continue."},
		{"still there lost with copy", false, core.SessionStateLost, 0, stopped, recoveryCopy, "`mj resume --session session-1`"},
		{"still there lost without copy", false, core.SessionStateLost, 0, stopped, nil, "Mjolnir kept its container. Start a new session"},
		{"borrowed still there lost with copy", true, core.SessionStateLost, 0, stopped, recoveryCopy, borrowedAdvice},
		{"still there after data loss", false, core.SessionStateDestroyedWithDataLoss, 0, stopped, recoveryCopy, "This session cannot be resumed. Mjolnir kept its container."},
		{"removal interrupted with copy", false, core.SessionStateClosing, core.ContainerExistsRemovalInterrupted, nil, recoveryCopy, "Resume removes the rest of the container"},
		{"removal interrupted without copy", false, core.SessionStateClosing, core.ContainerExistsRemovalInterrupted, nil, nil, "Start a new session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projection := state.controllerProjection()
			session := runtimeTestSession(id, "workspace", tc.state)
			session.TargetTemplateID = "podman"
			target := core.TargetLocatorLocalPodman{ContainerID: containerID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
			if tc.borrowed {
				session.ID = child.ID
				target.BorrowedFrom = &parent.ID
			}
			session.Target = target
			session.Checkpoint = tc.checkpoint
			projection.State.Sessions.Insert(session.ID, session)
			err := state.restartFallback(t.Context(), new(core.SessionAdmission), session.ID, "restart-1", &projection, statusExecutor{status: tc.status, stdout: tc.stdout}, new(atomic.Bool))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("fallback error = %v, want %q", err, tc.want)
			}
			message := err.Error()
			if tc.borrowed {
				if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || strings.Contains(message, "Resume") || strings.Contains(message, "mj resume") {
					t.Fatalf("a sub-agent in its parent's container was told to resume: %v", err)
				}
				return
			}
			if tc.status == 125 {
				if _, refused := core.RefusalOf(err); refused || strings.Contains(message, "Resume") {
					t.Fatalf("a container that may still exist was refused with advice: %v", err)
				}
				return
			}
			if tc.state == core.SessionStateStopped || tc.status != 0 {
				if tc.checkpoint == nil && (!strings.Contains(message, "no recovery copy") || strings.Contains(message, "Resume")) {
					t.Fatalf("wrong advice without a recovery copy: %v", err)
				}
			}
			interrupted, missing := tc.status == core.ContainerExistsRemovalInterrupted, tc.status == 1
			if errors.Is(err, targets.ErrContainerRemovalInterrupted) != interrupted || strings.Contains(message, "no longer exists") != missing {
				t.Fatalf("container missing %v, removal interrupted %v, reported as %v", missing, interrupted, err)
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

// A Restart that an older daemon left in its fallback phase can never finish
// on a container session, because Restart never replaces a container. Once it
// is refused with guidance that replaces a retry, it is retired: the refusal
// stays on the session, and the next daemon start has nothing to replay. One
// that fails without such a refusal is kept for the next start, and so is one
// whose daemon shut down before it saved the refusal. Where a later owner has
// the session, startup discards the intent without telling anyone, and leaves
// the session to that owner.
func TestLegacyRestartFallbackRefusedForGoodIsNotReplayedOnTheNextStart(t *testing.T) {
	const thereAdvice = "Restart cannot continue in it. Resume the session to continue."
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	// The older daemon's fallback suspended "session-gone" and removed its
	// container, and nothing is left to resume from. "session-there" stopped
	// while closing and kept its container, which Restart cannot replace.
	// "session-kept" has a target that is not a container, which the fallback
	// cannot inspect. "session-starting" was provisioning and "session-lost"
	// was lost, and both kept their containers too. So did "session-offline",
	// which is disconnected and whose relay actor reconnects it, and
	// "session-cleanup", which failed to start and whose startup cleanup owns
	// its container.
	keptStates := map[string]core.SessionState{
		"session-there":    core.SessionStateClosing,
		"session-offline":  core.SessionStateDisconnected,
		"session-starting": core.SessionStateProvisioning,
		"session-lost":     core.SessionStateLost,
		"session-cleanup":  core.SessionStateStartupCleanup,
	}
	containers := map[string]string{}
	listing := ""
	fake := "for argument in \"$@\"; do name=$argument; done\ncase \"$name\" in\n"
	for id := range keptStates {
		name, err := core.ResourceName(id)
		if err != nil {
			t.Fatal(err)
		}
		containers[id] = name
		listing += fmt.Sprintf("%064x %s|exited\n", len(containers), name)
		fake += fmt.Sprintf("  %s) id=%s;;\n", name, id)
	}
	fake = "if [ \"$1 $2\" = \"container ls\" ]; then printf '%s' '" + listing + "'; exit 0; fi\n" +
		fake + "  *) exit 1;;\nesac\n" + fmt.Sprintf("printf '[{\"Config\":{\"Labels\":{\"%s\":\"true\",\"%s\":\"%%s\"}},\"State\":{\"Status\":\"exited\"}}]' \"$id\"\n", core.ManagedLabel, core.SessionLabel)
	bin := t.TempDir()
	core.InstallFakeCommand(bin, "docker", fake)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, id := range []string{"session-gone", "session-kept", "session-there", "session-offline", "session-starting", "session-lost", "session-cleanup"} {
		state, keptContainer := keptStates[id]
		if !keptContainer {
			state = core.SessionStateStopped
		}
		session := runtimeTestSession(id, core.DefaultWorkspaceID, state)
		session.TargetTemplateID = "docker"
		native := "native-" + id
		session.NativeSessionID = &native
		if id == "session-cleanup" {
			startupFailure := "the harness exited before it was ready"
			session.LastError = &startupFailure
		}
		switch {
		case id == "session-kept":
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(id)}
		case keptContainer:
			session.Target = core.TargetLocatorLocalDocker{ContainerID: containers[id]}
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
	kept, err := store.LoadSessionRestart("session-kept")
	if err != nil || kept == nil {
		t.Fatalf("kept intent = %+v (%v)", kept, err)
	}
	stillThere := []store.SessionRestartIntent{}
	for id := range keptStates {
		intent, err := store.LoadSessionRestart(id)
		if err != nil || intent == nil {
			t.Fatalf("still-there intent of %s = %+v (%v)", id, intent, err)
		}
		stillThere = append(stillThere, *intent)
	}
	// startDaemon runs the restart recovery of one daemon start, waits for it,
	// and returns the sessions it recovered and the daemon that recovered
	// them. Each recovery saves its outcome before its lifecycle stops running.
	startDaemon := func() (map[string]struct{}, *RuntimeState) {
		t.Helper()
		state := testRuntimeStateFollowingStore(t)
		intents, err := store.LoadSessionRestarts()
		if err != nil {
			t.Fatal(err)
		}
		owned, err := state.recoverRestarts(t.Context(), intents)
		if err != nil {
			t.Fatal(err)
		}
		lifecycleRegistryWait(t, "Restart recovery", func() bool {
			_, busy := state.anyLifecycleBusy()
			return !busy
		})
		return owned, state
	}

	// Shutdown stops this daemon after the refusal but before it is saved.
	stopping := testRuntimeStateFollowingStore(t)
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
	_, stoppedErr := waitStartedLifecycle(t.Context(), started)
	if refusal, ok := core.RefusalOf(stoppedErr); !ok || !refusal.IsFinal() {
		t.Fatalf("stopped Restart error = %v, want the final refusal", stoppedErr)
	}
	before := append([]store.SessionRestartIntent{*legacy, *kept}, stillThere...)
	slices.SortFunc(before, func(a, b store.SessionRestartIntent) int { return strings.Compare(a.SessionID, b.SessionID) })
	assertRestartIntents(t, before)
	if saved, err := store.LoadSessionRecord("session-gone"); err != nil || saved == nil || saved.LastError != nil {
		t.Fatalf("record after shutdown = %+v (%v), want no recorded failure", saved, err)
	}
	if notices, err := store.LoadSessionNotices("session-gone"); err != nil || len(notices) != 0 {
		t.Fatalf("notices after shutdown = %+v (%v), want none", notices, err)
	}

	untouched := map[string]*core.SessionRecord{}
	for _, id := range []string{"session-offline", "session-cleanup"} {
		record, err := store.LoadSessionRecord(id)
		if err != nil || record == nil {
			t.Fatalf("record of %s = %+v (%v)", id, record, err)
		}
		untouched[id] = record
	}
	all := map[string]struct{}{"session-gone": {}, "session-kept": {}, "session-there": {}, "session-starting": {}, "session-lost": {}}
	recovered, first := startDaemon()
	if !reflect.DeepEqual(recovered, all) {
		t.Fatalf("the first start recovered %v, want %v", recovered, all)
	}
	// Startup left those sessions to their owners: no lifecycle claimed them,
	// and their records, the startup failure included, are as they were.
	for id, want := range untouched {
		if after, err := store.LoadSessionRecord(id); err != nil || !reflect.DeepEqual(after, want) {
			t.Fatalf("the first start changed the record of %s\nbefore %+v\n after %+v (%v)", id, want, after, err)
		}
		if notices, err := store.LoadSessionNotices(id); err != nil || len(notices) != 0 {
			t.Fatalf("notices of %s = %+v (%v), want none", id, notices, err)
		}
	}
	// The recovery's waiter forgets the retired Restart only after it has
	// seen the refusal. By then the refusal is told once, in last_error and
	// the conversation notice below, and not again as a passing notice.
	refusals := map[string]string{
		"session-gone":     "Start a new session",
		"session-there":    thereAdvice,
		"session-starting": thereAdvice,
		"session-lost":     "Mjolnir kept its container. Start a new session",
	}
	lifecycleRegistryWait(t, "the recovery's waiter", func() bool {
		return withOwner(first, func(owner *runtimeStateOwner) bool {
			for id := range refusals {
				if _, waiting := owner.lifecycle[id]; waiting {
					return false
				}
			}
			return true
		})
	})
	surface := first.notices.Lock()
	for _, notice := range *surface {
		if _, refused := refusals[notice.notice.SessionID]; refused {
			t.Errorf("passing notice %q repeats the recorded refusal", notice.notice.Text)
		}
	}
	first.notices.Unlock()
	assertRestartIntents(t, []store.SessionRestartIntent{*kept})
	records := map[string]*core.SessionRecord{}
	noticesOf := map[string][]store.SessionNotice{}
	for id, advice := range refusals {
		refused, err := store.LoadSessionRecord(id)
		if err != nil || refused == nil || refused.LastError == nil || !strings.Contains(*refused.LastError, advice) {
			t.Fatalf("saved record of %s = %+v (%v), want the refusal in last_error", id, refused, err)
		}
		notices, err := store.LoadSessionNotices(id)
		if err != nil || len(notices) != 1 {
			t.Fatalf("notices of %s = %+v (%v), want the one refusal", id, notices, err)
		}
		// Both tell each reader the refusal itself in their language, not
		// only the sentence around it.
		for name, words := range map[string]*l10n.Message{"last_error": refused.LastErrorWords(), "notice": notices[0].Words} {
			if words == nil {
				t.Fatalf("%s of %s has no words", name, id)
			}
			for _, language := range []l10n.Language{"fr", "es", "pt-BR"} {
				if text := words.In(l10n.For(language)); strings.Contains(text, advice) {
					t.Errorf("%s %s of %s = %q, want the refusal translated", language, name, id, text)
				}
			}
		}
		if advice == thereAdvice && !refused.HasResumeSource(nil) {
			t.Errorf("the refusal advises Resume, but %+v has nothing to resume from", refused)
		}
		records[id], noticesOf[id] = refused, notices
	}
	if failed, err := store.LoadSessionRecord("session-kept"); err != nil || failed == nil || failed.LastError == nil {
		t.Fatalf("kept record = %+v (%v), want its failure recorded", failed, err)
	}

	only := map[string]struct{}{"session-kept": {}}
	if recovered, _ := startDaemon(); !reflect.DeepEqual(recovered, only) {
		t.Fatalf("the next start recovered %v, want %v", recovered, only)
	}
	assertRestartIntents(t, []store.SessionRestartIntent{*kept})
	for id := range refusals {
		again, err := store.LoadSessionRecord(id)
		if err != nil || !reflect.DeepEqual(again, records[id]) {
			t.Fatalf("the next start changed the record of %s\nbefore %+v\n after %+v (%v)", id, records[id], again, err)
		}
		if after, err := store.LoadSessionNotices(id); err != nil || !reflect.DeepEqual(after, noticesOf[id]) {
			t.Fatalf("notices of %s after the next start = %+v (%v), want %+v", id, after, err, noticesOf[id])
		}
	}
}
