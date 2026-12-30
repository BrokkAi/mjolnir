//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// A retained-environment Resume that the daemon accepted must finish under the
// next daemon when a handoff stops the first one while it prepares the worker.
// The Resume of a session that only lacks its worker acknowledges acceptance
// first (repairExistingEnvironment returns prep.Request) and prepares the
// worker between two passes (prepareBetweenPasses). Before #3457 nothing
// durable recorded the acceptance, so the next daemon found an ordinary Error
// session whose environment was kept, and the Resume was dropped.
//
// The first daemon is stopped as a handoff stops it: the lifecycle is
// interrupted for shutdown (cancelAndWaitLifecycles) and its session manager
// is shut down. The process gate stays open because closing it is permanent
// for the test process; the second daemon is a new RuntimeState over the same
// store, relay and worker root.
func TestAcceptedRetainedResumeSurvivesHandoffDuringPreparation(t *testing.T) {
	exerciseResumeHandoff(t, "prepare")
}
func TestAcceptedRetainedResumeAfterLaunch(t *testing.T) { exerciseResumeHandoff(t, "launch") }
func TestAcceptedRetainedResumeCancelledBeforeAcceptance(t *testing.T) {
	exerciseResumeHandoff(t, "before")
}
func TestAcceptedRetainedResumeCancelledDuringPreparation(t *testing.T) {
	exerciseResumeHandoff(t, "cancel")
}
func TestAcceptedRetainedResumePreemptedByDestroy(t *testing.T) { exerciseResumeHandoff(t, "destroy") }
func TestAcceptedRetainedResumeWithDormantMove(t *testing.T)    { exerciseResumeHandoff(t, "move") }
func TestAcceptedRetainedResumeOfReopenedChild(t *testing.T)    { exerciseResumeHandoff(t, "child") }

// After container recreation the record may still be Running even though
// its worker has not yet launched. Replay must finish the accepted repair.
func TestAcceptedRetainedResumeOfDisconnectedRunningSession(t *testing.T) {
	exerciseResumeHandoff(t, "running")
}

func TestAcceptedRetainedResumeAfterCheckoutStagingRemoval(t *testing.T) {
	exerciseResumeHandoff(t, "published-checkout")
}
func TestInitialResumeRecoveryProbeYieldsToHandoff(t *testing.T) {
	exerciseResumeHandoff(t, "initial-probe")
}
func TestPublishedResumeReconnectYieldsToHandoff(t *testing.T) {
	exerciseResumeHandoff(t, "published-handoff")
}
func TestAcceptedRetainedResumeAfterPublication(t *testing.T) { exerciseResumeHandoff(t, "published") }
func TestAcceptedRetainedResumeParentAfterPublication(t *testing.T) {
	exerciseResumeHandoff(t, "published-parent")
}
func exerciseResumeHandoff(t *testing.T, at string) {
	t.Helper()
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	clone := restartableQuiescedClone(t)
	root := filepath.Join(clone.directory, core.LatchRelaySession)
	entered := filepath.Join(root, "prepare-entered")
	release := filepath.Join(root, "prepare-release")
	launched := filepath.Join(root, "worker-launched")
	prepare := ": > " + entered + "; while [ ! -f " + release + " ]; do sleep 0.05; done; "
	proxy := ""
	if at == "initial-probe" {
		// Stall the target's first recovery receipt probe after worker launch.
		bin := t.TempDir()
		script := "#!/bin/sh\n" + `case "$*" in *resume-checkout-recovery.json*) ` +
			"if [ -f " + launched + " ]; then : > " + entered + "; while [ -f " + entered + " ]; do sleep 0.05; done; exit 1; fi;; esac\n" +
			"PATH=" + core.PosixQuote(os.Getenv("PATH")) + ` exec find "$@"`
		resumeMust(t, os.WriteFile(filepath.Join(bin, "find"), []byte(script), 0700))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		prepare = ""
		// The fixture proxy must not report readiness before its detached worker launches.
		proxy = "[ \"$2\" = proxy ] && [ ! -f " + launched + " ] && exit 1\n"
	}
	if at == "published-handoff" {
		proxy = "[ \"$2\" = proxy ] && { touch " + entered + "; exit 1; }\n"
	}
	if at == "launch" {
		// The worker runs detached. Block the relay handshake the controller
		// actually awaits, so Running cannot be published before shutdown.
		ready := filepath.Join(root, "prepared")
		proxy = "[ \"$2\" = proxy ] && [ -f " + ready + " ] && [ ! -f " + release + " ] && exit 1\n"
		prepare = ": > " + ready + "; "
		entered = launched
	}
	// The worker is missing until a launch, and its preparation waits for
	// the test, so the handoff lands while the accepted Resume prepares it.
	// The script shares its inode with the dispatcher's copy.
	resumeMust(t, os.WriteFile(filepath.Join(root, "hel.script"), []byte(
		"[ \"$2\" = prepare-harness ] && { "+prepare+"exit 0; }\n"+
			"[ \"$2\" = liveness ] && { if [ -f "+launched+" ]; then echo alive; else echo dead; fi; exit 0; }\n"+
			"[ \"$2\" = stop ] && exit 0\n"+
			"[ \"$2\" = run ] && { ps -p $$ -o pgid= > "+launched+".tmp && mv "+launched+".tmp "+launched+"; exit $?; }\n"+proxy+
			restartableLatchProxy(clone.relayRoot)+
			"echo unexpected command \"$@\" >&2; exit 1\n"), 0600))
	// Relay state in the worker root makes the environment "recoverable", so
	// the Resume repairs the missing worker in place instead of restoring the
	// parent from a checkpoint.
	resumeMust(t, os.WriteFile(filepath.Join(root, core.RelayStateFile), []byte("{}"), 0600))
	// Local detached workers inherit the launch shell's group. Record it
	// before publishing the launch marker and stop it before removing files.
	t.Cleanup(func() {
		if data, err := os.ReadFile(launched); err == nil {
			group, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Errorf("read worker process group: %v", err)
			} else {
				core.NewProcessGroupGuard(group).Kill()
			}
		} else if !os.IsNotExist(err) {
			t.Error(err)
		}
		_ = os.WriteFile(release, nil, 0600)
	})

	session := resumeDurableRecord(t, core.LatchRelaySession)
	session.State = core.SessionStateError
	if at == "running" {
		session.State = core.SessionStateRunning
	}
	session.ManagedWorktree = nil
	session.Checkout = nil
	session.ProjectDirectory = &clone.checkout
	resumeSaveSession(t, session)
	request := resumeRequest(session.ID, session.WorkspaceID, session.LastProfile, session.TargetTemplateID)
	if strings.HasPrefix(at, "published") {
		origin := store.SessionResumeOriginOrdinary
		if at == "published-parent" {
			origin = store.SessionResumeOriginParent
		}
		env, err := store.SessionEnvironment(session.ID)
		resumeMust(t, err)
		data, err := json.Marshal(request)
		resumeMust(t, err)
		op := "post-publication"
		resumeMust(t, store.AcceptSessionResumeIntent(store.SessionResumeIntent{SessionID: session.ID, OperationID: op, Origin: origin, Phase: store.SessionResumePhaseRepairing, BindingEnvironmentID: env.ID, RequestJSON: data}, nil))
		receipt := filepath.Join(root, "resume-parent-recovery.json")
		spec, err := json.Marshal(checkpoint.CheckpointRestoreSpec{QueuePolicy: checkpoint.QueueRestorePolicyRestore})
		resumeMust(t, err)
		seed, err := json.Marshal(core.RestoredRelaySeed{EventFrontierDigest: core.RelayEventGenesisDigest, QueuedPrompts: []core.CanonicalQueuedPrompt{}})
		resumeMust(t, err)
		if at == "published-checkout" {
			// The old daemon already removed the stage when it stopped before removing the receipt.
			receipt = filepath.Join(root, "resume-checkout-recovery.json")
			spec, err = json.Marshal(checkpoint.CheckoutRecoverySpec{Version: 1, Restore: checkpoint.CheckpointRestoreSpec{QueuePolicy: checkpoint.QueueRestorePolicyRestore}, CheckpointSha256: strings.Repeat("a", 64), DestinationCheckout: clone.checkout, StagingRoot: filepath.Join(filepath.Dir(clone.checkout), ".mj-resume-"+session.ID+"-gone")})
			resumeMust(t, err)
		}
		resumeMust(t, os.WriteFile(receipt, spec, 0600))
		resumeMust(t, os.WriteFile(filepath.Join(root, "resume-parent-current-seed.json"), seed, 0600))
		resumeMust(t, store.WorkerTestScope(t.Context(), session.ID, func(ctx context.Context) error {
			if err := store.BeginWorkerRestart(ctx, session.ID, &store.WorkerRestartIntent{OperationID: store.Current(ctx, session.ID).OperationID(), Target: session.Target}); err != nil {
				return err
			}
			_, err := store.MarkSessionWorkerConnectedInWorkspace(ctx, session.ID, nil, session.UpdatedAt, nil, &op)
			return err
		}))
		if at == "published-handoff" {
			state := testRuntimeStateLoadingTheStore(t)
			_, _, err = state.recoverResumes(t.Context(), nil, nil)
			resumeMust(t, err)
			pollDaemonTest(t, 10*time.Second, "reconnect attempt", func() bool {
				_, err := os.Stat(entered)
				return err == nil
			})
			gate := core.UpgradeGate()
			gate.BeginDraining()
			if !gate.TryClose() {
				t.Fatalf("reconnect held admission: %v", gate.ActiveLabels())
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			resumeMust(t, state.cancelAndWaitLifecycles(ctx))
			row, err := store.LoadSessionResumeIntent(session.ID)
			resumeMust(t, err)
			if row == nil || row.OperationID != op || row.Phase != store.SessionResumePhasePostRunning {
				t.Fatalf("handoff lost published intent: %+v", row)
			}
			return
		}
		channels, state := serveLiveSession(t, clone.relayRoot, false)
		defer func() { resumeMust(t, channels.Shutdown.Shutdown(t.Context())) }()
		_, _, err = state.recoverResumes(t.Context(), nil, nil)
		resumeMust(t, err)
		pollDaemonTest(t, 10*time.Second, "post-publication retirement", func() bool {
			row, err := store.LoadSessionResumeIntent(session.ID)
			resumeMust(t, err)
			return row == nil
		})
		restart, err := store.LoadWorkerRestart(session.ID)
		resumeMust(t, err)
		if _, err := os.Stat(receipt); !os.IsNotExist(err) || restart != nil {
			t.Fatalf("unsettled receipt %v restart %+v", err, restart)
		}
		if at == "published-checkout" {
			rows, err := store.LoadSessionResumeIntents()
			resumeMust(t, err)
			if len(rows) != 0 || resumeDurableRecord(t, session.ID).State != core.SessionStateRunning {
				t.Fatalf("checkout replay did not settle: %+v", rows)
			}
			return
		}
		events, err := worker.ReadRelayEvents(clone.relayRoot)
		resumeMust(t, err)
		for _, event := range events {
			if _, notice := event.Observation.(core.RelayObservationNotice); notice && event.CommandID != nil && *event.CommandID == "resume-parent-store-"+core.RelayEventGenesisDigest {
				return
			}
		}
		t.Fatal("missing parent recovery notice")
		return
	}
	if at == "prepare" {
		workspace, err := store.CreateWorkspace("Rebound by Resume")
		resumeMust(t, err)
		request.WorkspaceID = workspace.ID
	}
	if at == "move" {
		move := retainedStartupTestMove(session)
		move.InPlace = true
		move.RecoverySession = nil
		move.InPlaceState.FenceDispatch("store")
		move.Phase = core.MovePhaseFailed
		resumeMust(t, store.SaveMoveOperation(&move))
		defer sessionruntime.ReleaseMoveQueueHold(session.ID)
	}

	// First daemon: the client receives acceptance, then the daemon is
	// handed off while the worker is being prepared.
	channels, first := serveLiveSession(t, clone.relayRoot, false)
	acceptCtx, cancelAccept := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancelAccept()
	if at == "child" || at == "running" {
		origin := store.SessionResumeOriginOrdinary
		if at == "child" {
			origin = store.SessionResumeOriginParent
		}
		env, err := store.SessionEnvironment(session.ID)
		resumeMust(t, err)
		requestJSON, err := json.Marshal(request)
		resumeMust(t, err)
		resumeMust(t, store.AcceptSessionResumeIntent(store.SessionResumeIntent{
			SessionID: session.ID, OperationID: "accepted-repair", Origin: origin,
			Phase: store.SessionResumePhaseRepairing, RequestJSON: requestJSON, BindingEnvironmentID: env.ID, ReopenedKept: at == "child",
		}, nil))
	} else {
		cancelled := make(chan error, 1)
		if at == "before" {
			hook := func(context.Context) { cancelled <- first.CancelLifecycleWithIntent(acceptCtx, session.ID) }
			resumeProvisioningTestHook.Store(&hook)
			defer resumeProvisioningTestHook.Store(nil)
		}
		started, err := first.startResumeSession(acceptCtx, request, NewLifecycleControl())
		resumeMust(t, err)
		if at != "before" {
			pollDaemonTest(t, 30*time.Second, "accepted Resume", func() bool {
				_, err := os.Stat(entered)
				return err == nil
			})
			if accepted := started.acceptance.Borrow(); accepted == nil || accepted.Err != nil {
				t.Fatal("not accepted")
			}
			row, err := store.LoadSessionResumeIntent(session.ID)
			resumeMust(t, err)
			if row == nil || row.OperationID != started.receipt.OperationID {
				t.Fatalf("accepted operation %s has unexpected intent %+v", started.receipt.OperationID, row)
			}
		}
		if at == "initial-probe" {
			gate := core.UpgradeGate()
			gate.BeginDraining()
			pollDaemonTest(t, 10*time.Second, "handoff while the recovery probe is stalled", func() bool {
				// This fixture has no daemon event loop to release session update admission.
				_, pending := channels.Updates.PopPending()
				return !pending && gate.TryClose()
			})
			resumeMust(t, os.Remove(entered))
			_, err := waitStartedLifecycle(acceptCtx, started)
			resumeMust(t, channels.Shutdown.Shutdown(t.Context()))
			if !isUpgradeHandoffRefusal(err) {
				t.Fatalf("expected handoff refusal, got %v", err)
			}
			row, err := store.LoadSessionResumeIntent(session.ID)
			resumeMust(t, err)
			if row == nil || row.OperationID != started.receipt.OperationID || row.Phase != store.SessionResumePhasePostRunning || resumeDurableRecord(t, session.ID).State != core.SessionStateRunning {
				t.Fatalf("handoff lost published Resume: %+v", row)
			}
			return
		}
		switch at {
		case "before":
			select {
			case err := <-cancelled:
				resumeMust(t, err)
			case <-acceptCtx.Done():
				t.Fatal(acceptCtx.Err())
			}
		case "cancel":
			resumeMust(t, first.CancelLifecycleWithIntent(acceptCtx, session.ID))
		case "destroy":
			resumeMust(t, first.ForceDestroySession(acceptCtx, session.ID, controller.BranchDispositionKeep))
		}
		if at == "cancel" || at == "destroy" {
			row, err := store.LoadSessionResumeIntent(session.ID)
			resumeMust(t, err)
			if row != nil {
				t.Fatal(row)
			}
		}
		resumeMust(t, first.cancelAndWaitLifecycles(acceptCtx))
		if _, err := waitStartedLifecycle(acceptCtx, started); err == nil {
			t.Fatal("the Resume finished although the handoff interrupted its worker preparation")
		}
		if accepted := started.acceptance.Borrow(); at == "before" && accepted != nil && accepted.Err == nil {
			t.Fatal("cancelled Resume accepted")
		}
	}
	resumeMust(t, channels.Shutdown.Shutdown(t.Context()))
	if _, err := os.Stat(launched); err == nil && at != "launch" {
		t.Fatal("the worker was launched before the handoff; the fixture did not interrupt preparation")
	}

	if at == "before" || at == "cancel" || at == "destroy" {
		for range 2 {
			next := testRuntimeStateLoadingTheStore(t)
			owned, _, err := next.recoverResumes(t.Context(), nil, nil)
			resumeMust(t, err)
			if len(owned) != 0 {
				t.Fatal(owned)
			}
		}
		return
	}
	// Second daemon over the same store.
	if at != "move" {
		resumeMust(t, os.WriteFile(release, nil, 0600))
	}
	secondChannels, second := serveLiveSession(t, clone.relayRoot, false)
	moves, _, err := store.LoadMoveRecovery()
	resumeMust(t, err)
	owned, remaining, err := second.recoverResumes(t.Context(), moves, nil)
	resumeMust(t, err)
	if at == "move" {
		if len(remaining) != 0 || !sessionruntime.MoveHasPendingQueue(session.ID) {
			t.Fatal("lost dormant Move ownership")
		}
		row, err := store.LoadSessionResumeIntent(session.ID)
		resumeMust(t, err)
		joined, err := second.startResumeSession(acceptCtx, request, NewLifecycleControl())
		resumeMust(t, err)
		if row == nil || joined.receipt.OperationID != row.OperationID {
			t.Fatalf("retry got %+v for %+v", joined.receipt, row)
		}
		resumeMust(t, os.WriteFile(release, nil, 0600))
	}
	if len(owned) != 1 {
		t.Fatal(owned)
	}
	stored := resumeDurableRecord(t, session.ID)
	deadline := time.Now().Add(20 * time.Second)
	for stored.State != core.SessionStateRunning && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		stored = resumeDurableRecord(t, session.ID)
	}
	if stored.State != core.SessionStateRunning {
		lastError := "<none>"
		if stored.LastError != nil {
			lastError = *stored.LastError
		}
		t.Fatalf("the accepted Resume was dropped by the handoff: the session is %v (target kept: %v, last error %q), want Running under the second daemon", stored.State, stored.Target != nil, lastError)
	}
	if stored.WorkspaceID != request.WorkspaceID {
		t.Fatal(stored.WorkspaceID)
	}
	if at == "running" {
		pollDaemonTest(t, 20*time.Second, "worker launch for an accepted Running repair", func() bool { _, err := os.Stat(launched); return err == nil })
	}
	clone.requireHarnessLaunch(t)
	pollDaemonTest(t, 10*time.Second, "Resume retirement", func() bool {
		rows, err := store.LoadSessionResumeIntents()
		resumeMust(t, err)
		return len(rows) == 0
	})
	resumeMust(t, secondChannels.Shutdown.Shutdown(t.Context()))
	thirdChannels, third := serveLiveSession(t, clone.relayRoot, false)
	owned, _, err = third.recoverResumes(t.Context(), nil, nil)
	resumeMust(t, err)
	if len(owned) != 0 {
		t.Fatal(owned)
	}
	resumeMust(t, thirdChannels.Shutdown.Shutdown(t.Context()))
}

func TestAcceptedRetainedResumeAfterRunningOnlyContinuesChildren(t *testing.T) {
	exercisePostRunning(t, store.SessionResumeOriginOrdinary)
}

func TestAcceptedChildResumeAfterRunningFinishesWithoutFanOut(t *testing.T) {
	exercisePostRunning(t, store.SessionResumeOriginParent)
}

func exercisePostRunning(t *testing.T, origin store.SessionResumeOrigin) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Resume children")
	resumeMust(t, err)
	parent := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), parent.ID)}
	if origin == store.SessionResumeOriginParent {
		owner := runtimeTestSession("33333333333333333333333333333333", workspace.ID, core.SessionStateRunning)
		resumeSaveSession(t, &owner)
		rel := runtimeTestSubagent(parent.ID, owner.ID)
		rel.Orchestrator = true
		resumeRegisterSubagent(t, &parent, rel, true)
		resumeMust(t, store.SetSubagentResumeWithParent(parent.ID, true))
		move := retainedStartupTestMove(&parent)
		move.Phase = core.MovePhaseFailed
		move.QueueAdmissionStarted = false
		resumeMust(t, store.SaveMoveOperation(&move))
	} else {
		resumeSaveSession(t, &parent)
	}
	child := runtimeTestSession("22222222222222222222222222222222", workspace.ID, core.SessionStateStopped)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), true)
	resumeMust(t, store.SetSubagentResumeWithParent(child.ID, true))
	env, err := store.SessionEnvironment(parent.ID)
	resumeMust(t, err)
	// Neither revalidating this old destination nor clearing the parent's
	// queue is allowed after publication. Only ordinary Resume attempts the child.
	request := resumeRequest(parent.ID, workspace.ID, parent.LastProfile, "retired-target")
	request.DiscardQueue = true
	requestJSON, err := json.Marshal(request)
	resumeMust(t, err)
	resumeMust(t, store.AcceptSessionResumeIntent(store.SessionResumeIntent{
		SessionID: parent.ID, OperationID: "post-running", Origin: origin,
		Phase: store.SessionResumePhasePostRunning, RequestJSON: requestJSON, BindingEnvironmentID: env.ID}, nil))
	state := testRuntimeStateLoadingTheStore(t)
	attempted := make(chan struct{}, 1)
	lifecycleCommitDecided = func(id string) {
		if id == child.ID {
			select {
			case attempted <- struct{}{}:
			default:
			}
		}
	}
	t.Cleanup(func() { lifecycleCommitDecided = nil })
	_, _, err = state.recoverResumes(t.Context(), nil, nil)
	resumeMust(t, err)
	pollDaemonTest(t, 10*time.Second, "parent retirement", func() bool {
		row, err := store.LoadSessionResumeIntent(parent.ID)
		resumeMust(t, err)
		return row == nil
	})
	if origin == store.SessionResumeOriginParent {
		relation, err := store.LoadSubagent(parent.ID)
		resumeMust(t, err)
		move, err := store.LoadMoveOperation(parent.ID)
		resumeMust(t, err)
		if relation.ResumeWithParent || !move.IsResolved() || len(attempted) != 0 || resumeDurableRecord(t, child.ID).State != core.SessionStateStopped {
			t.Fatalf("resume with parent=%v move=%v descendant attempts=%d", relation.ResumeWithParent, move.Phase, len(attempted))
		}
		return
	}
	pollDaemonTest(t, 10*time.Second, "child attempt", func() bool {
		return len(attempted) > 0
	})
}
