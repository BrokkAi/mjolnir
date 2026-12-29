//go:build !windows

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// swapObservingExecutor notes that a command ran while the repair held its
// worker swap.
type swapObservingExecutor struct {
	*RecordingProcessExecutor
	swapped atomic.Bool
}

func (e *swapObservingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if slices.Contains(core.UpgradeActiveLabels(), checkoutSwapLabel) {
		e.swapped.Store(true)
	}
	return e.RecordingProcessExecutor.Execute(command)
}

// A drain that lapses without a handoff leaves the checkout repair running:
// it waits for the lapse, takes the swap and finishes, where it used to give
// up on the first refusal.
func TestCheckoutRestartResumesAfterALapsedDrain(t *testing.T) { exerciseCheckoutDrain(t, "expire") }
func TestCheckoutRestartCancelledDuringDrain(t *testing.T)     { exerciseCheckoutDrain(t, "cancel") }
func TestCheckoutRestartInterruptedDuringDrain(t *testing.T)   { exerciseCheckoutDrain(t, "close") }

func exerciseCheckoutDrain(t *testing.T, end string) {
	// Closing the process gate is permanent; run alone with a private store.
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	c := &fixture.Controller
	const id = core.LatchRelaySession
	stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, worker.SeedSourceRelay(fixture.WorkerRoot))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var repair resumeRepair
	if end == "close" {
		env, err := store.SessionEnvironment(id)
		requireNoError(t, err)
		intent := store.SessionResumeIntent{SessionID: id, OperationID: "swap-handoff", Phase: store.SessionResumePhaseRepairing, BindingEnvironmentID: env.ID, Origin: store.SessionResumeOriginOrdinary, CheckoutSwapBootID: ctlStr("old-boot")}
		requireNoError(t, store.AcceptSessionResumeIntent(intent, nil))
		repair.durable = &durableRepair{intent: intent, replay: true}
	}
	gate := core.UpgradeGate()
	gate.BeginDraining()
	executor := &swapObservingExecutor{RecordingProcessExecutor: stagedMoveExecutor()}
	result := make(chan error, 1)
	go func() {
		result <- store.WorkerTestScope(ctx, id, func(ctx context.Context) error {
			_, err := c.restartWorkerAfterCheckoutRecovery(ctx, id, repair, &workerlaunch.StagedWorkerProfile{}, executor)
			return err
		})
	}()
	requireNoError(t, gate.WaitForResumableWaiterForTest(ctx))
	select {
	case err := <-result:
		t.Fatalf("the repair ended while the drain was still in force: %v", err)
	default:
	}
	if end != "expire" {
		if end == "cancel" {
			cancel()
		} else if !gate.TryClose() {
			t.Fatal("gate still busy")
		}
		select {
		case err := <-result:
			if end == "cancel" && !errors.Is(err, context.Canceled) || end == "close" && !repairInterrupted(executor, err) {
				t.Fatalf("%s: %v", end, err)
			}
			if end == "close" {
				row, err := store.LoadSessionResumeIntent(id)
				requireNoError(t, err)
				if row == nil || row.OperationID != repair.durable.intent.OperationID || row.CheckoutSwapBootID == nil {
					t.Fatalf("handoff lost the pending swap: %+v", row)
				}
			}
		case <-time.After(3 * time.Second):
			gate.ExpireDrainForTest()
			t.Fatalf("swap did not unwind during drain: %v", <-result)
		}
		return
	}
	gate.ExpireDrainForTest()
	select {
	case err := <-result:
		// The fixture's worker cannot be replaced, so the repair ends in the
		// replacement; what matters is that it got the swap and went on.
		reason, _ := core.RefusalOf(err)
		if code, _ := reason.Code(); code == core.HandoffRefusalCode {
			t.Fatalf("the lapsed drain still ended the repair: %v", err)
		}
		if !executor.swapped.Load() {
			t.Fatalf("the repair never held its worker swap: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the repair did not resume after the drain lapsed")
	}
}

func queuedPromptIDs(t *testing.T, connection *sessionruntime.StandaloneSession) []string {
	t.Helper()
	snapshot, err := connection.Sync(t.Context())
	requireNoError(t, err)
	ids := []string{}
	for _, prompt := range snapshot.Operational.Get().QueuedPrompts {
		ids = append(ids, prompt.CommandID)
	}
	return ids
}

// A Resume that asked to discard the queue and is replayed after a handoff
// submits the clear again. A durable Resume derives the clear's command ID from
// its operation, so the relay journal drops the repeat and the prompt queued
// since the first clear survives; any other Resume clears again.
func TestReplayedResumeKeepsPromptsQueuedAfterItsQueueClear(t *testing.T) {
	for _, durable := range []bool{true, false} {
		t.Run(map[bool]string{true: "durable replay", false: "unrelated repeat"}[durable], func(t *testing.T) {
			if !stagedIsolated(t) {
				return
			}
			installIsolatedWriter(t)
			fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
			defer fixture.Drop()
			c := &fixture.Controller
			const id = core.LatchRelaySession
			relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
			stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
			tbSeedSessionError(t, &fixture, nil)
			ctx := t.Context()
			backend, root, err := c.workerPlacement(ctx, id)
			requireNoError(t, err)
			plan, err := targets.ReconnectPlan(&backend, id)
			requireNoError(t, err)
			connection, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, &plan.Commands[0], id, stagedMoveExecutor(), &backend, root, 10*time.Second)
			requireNoError(t, err)
			defer connection.Close()
			queue := func(commandID string) {
				_, err := connection.Submit(ctx, commandID, core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{
					{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: commandID}},
				}})
				requireNoError(t, err)
			}
			repair := resumeRepair{discardQueue: true}
			if durable {
				repair.durable = &durableRepair{intent: store.SessionResumeIntent{SessionID: id, OperationID: "resume-operation"}}
			}
			resume := func() {
				admission := store.SessionAdmission(id)
				defer admission.Release()
				owner, err := store.WorkerPermitAcquire(ctx, id, &admission)
				requireNoError(t, err)
				defer owner.Release()
				_, err = c.repairExistingEnvironment(owner.Scope(ctx), id, retainedWorkerLive{}, repair, stagedMoveExecutor(), LifecycleWorker{}, nil)
				requireNoError(t, err)
			}
			queue("queued-before")
			resume()
			if ids := queuedPromptIDs(t, connection); len(ids) != 0 {
				t.Fatalf("the Resume left %v queued", ids)
			}
			queue("queued-after")
			resume()
			ids := queuedPromptIDs(t, connection)
			if durable != slices.Equal(ids, []string{"queued-after"}) {
				t.Fatalf("durable = %v: queue after the second Resume = %v", durable, ids)
			}
		})
	}
}

// bootReportingExecutor answers the probe of the live parent worker with the
// launch that wrote its startup record.
type bootReportingExecutor struct {
	*swapObservingExecutor
	boot atomic.Value
}

func (e *bootReportingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "probe worker state" {
		record := fmt.Sprintf(`{"startup":{"launch_id":%q,"step":"ready","steps":[]},"exit":null,"pids":[1]}`, e.boot.Load())
		return core.CommandOutput{Stdout: []byte(record)}, nil
	}
	return e.swapObservingExecutor.Execute(command)
}

// Checkout recovery that published a checkout under a busy parent left that
// parent owing a swap. A Resume replayed after a handoff finds the parent
// healthy; it still swaps the boot that predates the checkout, and treats any
// other boot as the replacement already launched.
func TestReplayedCheckoutRecoverySwapsOnlyTheBootThatPredatesIt(t *testing.T) {
	for _, replacementLaunched := range []bool{false, true} {
		name := "old boot still live"
		if replacementLaunched {
			name = "replacement already launched"
		}
		t.Run(name, func(t *testing.T) {
			if !stagedIsolated(t) {
				return
			}
			installIsolatedWriter(t)
			fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
			defer fixture.Drop()
			c := &fixture.Controller
			const id = core.LatchRelaySession
			stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, worker.SeedSourceRelay(fixture.WorkerRoot))
			environment, err := store.SessionEnvironment(id)
			requireNoError(t, err)
			intent := store.SessionResumeIntent{
				SessionID: id, OperationID: "resume-operation", Phase: store.SessionResumePhaseRepairing,
				BindingEnvironmentID: environment.ID, Origin: store.SessionResumeOriginOrdinary,
				CheckoutSwapBootID: ctlStr("old-boot"),
			}
			requireNoError(t, store.AcceptSessionResumeIntent(intent, nil))
			executor := &bootReportingExecutor{swapObservingExecutor: &swapObservingExecutor{RecordingProcessExecutor: stagedMoveExecutor()}}
			executor.boot.Store("old-boot")
			if replacementLaunched {
				executor.boot.Store("replacement-boot")
			}
			durable := &durableRepair{intent: intent, replay: true}
			var owed bool
			prepare := errors.New("the daemon prepares the replacement worker first")
			err = store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
				var err error
				if !replacementLaunched {
					options := store.SessionResumeOptions{Durable: &store.SessionResumeDurable{OperationID: intent.OperationID, Origin: intent.Origin}}
					receipt := checkoutArchivePreflight(t, c, id)
					_, err = c.ResumeSessionWithConfirmedLoss(ctx, id, "", "", options, receipt, nil, executor, func() {}, nil, LifecycleWorker{Request: prepare}, nil)
					return err
				}
				_, owed, err = c.owedCheckoutSwap(ctx, id, resumeRepair{durable: durable}, LifecycleWorker{Request: prepare}, executor)
				return err
			})
			stored, loadErr := store.LoadSessionResumeIntent(id)
			requireNoError(t, loadErr)
			if replacementLaunched {
				requireNoError(t, err)
				if owed || stored.CheckoutSwapBootID != nil || durable.swapBoot() != nil {
					t.Fatalf("a replacement boot still owes a swap: owed=%v stored=%v", owed, stored.CheckoutSwapBootID)
				}
				return
			}
			// The old boot is not healthy: the swap goes on, here as far as asking
			// for the replacement worker, and stays owed.
			if !errors.Is(err, prepare) || stored.CheckoutSwapBootID == nil || *stored.CheckoutSwapBootID != "old-boot" {
				t.Fatalf("swap preparation was not requested: stored=%+v err=%v", stored.CheckoutSwapBootID, err)
			}
		})
	}
}

// shutdownExecutor is an executor whose daemon is handing off.
type shutdownExecutor struct {
	*ctlTestExecutor
	shutdown bool
}

func (e shutdownExecutor) ShutdownInterrupted() bool { return e.shutdown }

// A Resume that replaces a removed container and is interrupted by a handoff
// is not a failed repair: the session keeps the reason it had and the intent
// stays for the next daemon. Any other failure is recorded as before.
func TestRemovedContainerResumeInterruptedByHandoffKeepsItsRecordAndIntent(t *testing.T) {
	for _, handoff := range []bool{true, false} {
		name := "ordinary failure"
		if handoff {
			name = "handoff"
		}
		t.Run(name, func(t *testing.T) {
			if !taInChild(t, "MJ_MOVE_REFUSAL_CHILD", core.TestWorkerExecutable()) {
				return
			}
			installIsolatedWriter(t)
			fixture := TestFixturesInPlaceFixtureInContainer(core.HarnessKindClaude, core.HarnessKindClaude, t.TempDir())
			defer fixture.Drop()
			c := &fixture.Controller
			const id = core.LatchRelaySession
			session := c.State.Sessions.GetMut(id)
			session.ProjectDirectory = nil
			session.AdditionalMounts = []core.AdditionalMount{{Source: fixture.Checkout, Destination: core.ContainerWorkspaceRoot(nil), Access: core.MountAccessRw}}
			tbSeedSessionError(t, &fixture, ctlStr("worker disappeared"))
			before := tbLoadSession(t)
			executor := shutdownExecutor{shutdown: handoff, ctlTestExecutor: &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				switch cmd.Purpose {
				case "check for Mjolnir Docker session container":
					return core.CommandOutput{}, nil
				case "inspect retained session container":
					return core.CommandOutput{}, errors.New("container inspection failed")
				}
				return core.CommandOutput{Stdout: []byte("present")}, nil
			}}}
			options := store.SessionResumeOptions{Durable: &store.SessionResumeDurable{OperationID: "resume-operation", Origin: store.SessionResumeOriginOrdinary}}
			accepted := false
			ctx := t.Context()
			_, err := store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
				result, err := c.ResumeSessionWithConfirmedLoss(ctx, id, before.LastProfile, before.TargetTemplateID, options, nil, nil, executor, func() { accepted = true }, nil, LifecycleWorker{}, nil)
				return preflightResumeOutcome{materialized: result, err: err}
			}).unpack()
			if err == nil || !strings.Contains(err.Error(), "container inspection failed") {
				t.Fatalf("the replacement ended with %v", err)
			}
			intent, loadErr := store.LoadSessionResumeIntent(id)
			requireNoError(t, loadErr)
			if !accepted || intent == nil || intent.OperationID != "resume-operation" {
				t.Fatalf("accepted = %v, intent = %+v: the accepted Resume left no intent", accepted, intent)
			}
			after := tbLoadSession(t)
			kept := after.State == before.State && optionalStringsEqual(after.LastError, before.LastError)
			if kept != handoff {
				t.Fatalf("handoff = %v: the session is %v with %q, was %v with %q", handoff, after.State, optionalString(after.LastError), before.State, optionalString(before.LastError))
			}
		})
	}
}

// The first pass accepts profile A before discovering the worker's committed
// launch for B. A handoff after adoption leaves the request naming A.
func TestReplayedResumeAfterInPlaceMoveAdoption(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	c := &fixture.Controller
	const id = core.LatchRelaySession
	operation := InPlaceOperation(c, InPlaceDestinationProfile)
	relay := worker.SeedSourceRelay(fixture.WorkerRoot)
	worker.SeedInPlaceHold(relay, operation.OperationID, true)
	operation.Phase = core.MovePhaseFailed
	operation.InPlaceState.FenceDispatch(*tbRelayStoreID(t, relay))
	stagedWriteCommittedLaunch(t, fixture.WorkerRoot, operation.OperationID)
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile), tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json")), 0600))
	requireNoError(t, store.SaveMoveOperation(&operation))
	tbSeedSessionError(t, &fixture, ctlStr("worker died after reload"))
	stagedInstallSeededRelayScript(t, fixture.WorkerRoot, relay)
	before := tbLoadSession(t)
	executor := newFenceFixtureExecutor(t, stagedMoveExecutor())
	options := store.SessionResumeOptions{Durable: &store.SessionResumeDurable{OperationID: "resume-operation", Origin: store.SessionResumeOriginOrdinary}}
	requireNoError(t, store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		d, err := loadDurableRepair(id, &options)
		if err != nil {
			return err
		}
		if err := d.accept(id); err != nil {
			return err
		}
		changed, err := c.settleCommittedInPlaceReload(id, executor)
		if err != nil {
			return err
		}
		if !changed || tbLoadSession(t).LastProfile != InPlaceDestinationProfile {
			t.Fatal("Move did not adopt destination before handoff")
		}
		return nil
	}))
	requireNoError(t, store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
		backend, _, err := c.workerPlacement(ctx, id)
		if err != nil {
			return err
		}
		_, err = c.ResumeSessionWithConfirmedLoss(ctx, id, before.LastProfile, before.TargetTemplateID, options, nil, nil, executor, func() {}, nil, LifecycleWorker{Prepared: &PreparedWorker{Backend: backend}}, nil)
		return err
	}))
	if after := tbLoadSession(t); after.State != core.SessionStateRunning || after.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("after replay state=%v profile=%q", after.State, after.LastProfile)
	}
}

func checkoutArchivePreflight(t *testing.T, c *Controller, id string) *core.ResumeRepositorySourceReceipt {
	t.Helper()
	session := c.State.Sessions.GetMut(id)
	input := CheckpointArchiveInput(id, 10, []checkpoint.RepositorySnapshot{NetworkCheckpointRepository(id)}, nil)
	archive := WriteCheckpointArchiveInput(t.TempDir(), id, input)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	session.Checkpoint = &archive
	requireNoError(t, store.SaveSession(session))
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	requireNoError(t, os.MkdirAll(root, 0700))
	fields, err := core.SerdeJSON(core.SyncWorkerFields{})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "fields"), fields, 0600))
	manifest := checkpoint.Manifest{Files: []checkpoint.ManifestFile{wholeFileManifestEntry("fields.json", "fields", fields)}, HistoryOnly: true, Git: core.GitCaptureBorrowed{}, Trigger: "test"}
	publishTestGeneration(t, id, 1, "one", mustMarshalManifest(t, &manifest))
	git, err := selectRestoreSource(session, &c.Config, restoreScopeGitOnly, nil)
	requireNoError(t, err)
	full, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if !git.HistoryOnlyFallback || full.Mirror == nil {
		t.Fatalf("want archive for checkout and mirror for history: git=%+v full=%+v", git, full)
	}
	return &core.ResumeRepositorySourceReceipt{CheckpointSha256: restoreSourceIdReceiptKey(resumeRestoreSourceId(git.Source))}
}
