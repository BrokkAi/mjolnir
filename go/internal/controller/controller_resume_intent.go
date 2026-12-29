// What an accepted Resume of a retained environment carries into its repair,
// and the durable intent (store.SessionResumeIntent) that outlives a daemon
// handoff. The row is the single owner of "this repair was accepted and is
// unfinished"; this file only reads and writes it at the points the repair
// reaches. The daemon owns the operation ID, and retires the row when the
// lifecycle ends without Running.

package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// resumeRepair is what one Resume decided before it repairs a retained
// environment, passed down every repair path in place of loose arguments.
type resumeRepair struct {
	discardQueue      bool
	rebindWorkspaceID *string
	// durable is nil where no daemon accepted the Resume durably: restart
	// recovery, container upgrade, and callers that make no such record.
	durable *durableRepair
}

// withoutQueueClear is the repair of a worker whose queue the caller already
// cleared.
func (r resumeRepair) withoutQueueClear() resumeRepair {
	r.discardQueue = false
	return r
}

// clearQueueID is the command ID of this Resume's clear of the queued
// prompts. A durable Resume derives it from (session, operation), so a replay
// after a handoff submits the same command and the relay journal drops it
// instead of clearing prompts queued since the first clear took effect.
func (r resumeRepair) clearQueueID(sessionID string) (string, error) {
	const prefix = "resume-clear-queue"
	if r.durable == nil {
		return core.NewCommandID(prefix)
	}
	digest := sha256.Sum256([]byte(sessionID + "\x00" + r.durable.intent.OperationID))
	return prefix + "-" + core.LowerHex(digest[:16]), nil
}

// connectedSettlement is what the write that publishes Running does with the
// Resume's row: delete it, or with keepPostRunning move it to post_running.
func (r resumeRepair) connectedSettlement() (operationID *string, keepPostRunning bool) {
	if r.durable == nil {
		return nil, false
	}
	return &r.durable.intent.OperationID, r.durable.keepPostRunning
}

// durableRepair is one Resume operation's view of its intent row.
type durableRepair struct {
	intent store.SessionResumeIntent
	// grant decides, inside the transaction that inserts the row, whether the
	// Resume still goes ahead (false: a cancel won). Nil grants.
	grant           func() bool
	keepPostRunning bool
	// replay: an earlier pass (of this daemon or the last) already stored the
	// row, so the environment it names is the one this pass must repair.
	replay bool
}

// loadDurableRepair reads the operation's stored row, if an earlier pass wrote
// one; a row another operation owns is left for acceptance to refuse. Nil when
// the options ask for no durable record.
func loadDurableRepair(sessionID string, options *store.SessionResumeOptions) (*durableRepair, error) {
	asked := options.Durable
	if asked == nil {
		return nil, nil
	}
	d := &durableRepair{
		intent: store.SessionResumeIntent{
			SessionID:   sessionID,
			OperationID: asked.OperationID,
			Phase:       store.SessionResumePhaseRepairing,
			Origin:      asked.Origin,
			RequestJSON: asked.RequestJSON,
		},
		grant:           options.CommitGrant,
		keepPostRunning: asked.HasPostRunningChildren,
	}
	stored, err := store.LoadSessionResumeIntent(sessionID)
	if err != nil {
		return nil, err
	}
	if stored != nil && stored.OperationID == asked.OperationID {
		d.intent, d.replay = *stored, true
	}
	return d, nil
}

// replaying reports whether an earlier pass already accepted this operation,
// so only a repair of the environment it recorded may follow.
func (d *durableRepair) replaying() bool { return d != nil && d.replay }

// reopenedKept reports whether this operation's accepting write reopened the
// session's kept target, which a replay finds already in Error.
func (d *durableRepair) reopenedKept() bool { return d != nil && d.intent.ReopenedKept }

// swapBoot is the parent boot checkout recovery still owes a swap, or nil.
func (d *durableRepair) swapBoot() *string {
	if d == nil {
		return nil
	}
	return d.intent.CheckoutSwapBootID
}

// bind names the environment the session is bound to now as the one this
// operation repairs. A replay keeps the environment its row names, and the
// store refuses acceptance if the session is bound to another.
func (d *durableRepair) bind(sessionID string) error {
	if d.intent.BindingEnvironmentID != "" {
		return nil
	}
	environment, err := store.SessionEnvironment(sessionID)
	if err != nil {
		return err
	}
	if environment == nil {
		return store.ErrSessionResumeIntentStale
	}
	d.intent.BindingEnvironmentID = environment.ID
	return nil
}

// accept records the operation's row (idempotent for the same operation) and
// refuses, with nothing recorded, when a cancel won or the retained
// environment is no longer the one the operation repairs.
func (d *durableRepair) accept(sessionID string) error {
	if err := d.bind(sessionID); err != nil {
		return d.refusal(err)
	}
	return d.refusal(store.AcceptSessionResumeIntent(d.intent, d.grant))
}

// reopenIntent is the row the reopen of a kept stopped target records in the
// same transaction. Call reopened once that transaction committed.
func (d *durableRepair) reopenIntent(sessionID string) (*store.SessionResumeIntent, error) {
	if d == nil {
		return nil, nil
	}
	if err := d.bind(sessionID); err != nil {
		return nil, d.refusal(err)
	}
	intent := d.intent
	intent.ReopenedKept = true
	return &intent, nil
}

func (d *durableRepair) reopened() {
	if d != nil {
		d.intent.ReopenedKept = true
	}
}

// recordSwapBoot persists the parent boot that checkout recovery must still
// swap (nil: none owed) before the recovery changes what a later classification
// of that boot sees.
func (d *durableRepair) recordSwapBoot(sessionID string, boot *string) error {
	if err := store.RecordSessionResumeCheckoutSwapBoot(sessionID, d.intent.OperationID, boot); err != nil {
		return d.refusal(err)
	}
	d.intent.CheckoutSwapBootID = boot
	return nil
}

// changedRetainedEnvironment is the refusal of a Resume whose recorded environment is gone or
// replaced: nothing is repaired, restored or recreated in its place.
func changedRetainedEnvironment() error {
	return core.RefusalPreconditionf("The session's retained environment changed while Resume was waiting. Resume again.")
}

// refusal words the store's refusals of a Resume's row; other errors pass.
func (d *durableRepair) refusal(err error) error {
	switch {
	case errors.Is(err, store.ErrSessionResumeIntentStale):
		return changedRetainedEnvironment()
	case errors.Is(err, store.ErrSessionResumeIntentConflict):
		return core.RefusalPreconditionf("Another Resume of this session is already accepted.")
	}
	return err
}

// Legacy live workers lack startup evidence. Every replacement writes a
// LaunchID, so this sentinel matches only the original legacy boot.
const unidentifiedParentBoot = "legacy-without-startup"

// liveParentBoot is the launch that wrote the startup record of the live
// parent worker: its identity as a boot, which a replacement does not share.
func liveParentBoot(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID, root string) (string, error) {
	probe, err := workerstaging.ProbeWorker(executor, backend, sessionID, root)
	if err != nil {
		return "", err
	}
	if probe.Startup == nil {
		return unidentifiedParentBoot, nil
	}
	return probe.Startup.LaunchID, nil
}

// owedCheckoutSwap finishes the swap checkout recovery recorded before it
// published the restored checkout, and reports whether it did. A live worker
// that is still the recorded boot predates the checkout and must be replaced
// once idle, even though a fresh classification now finds it healthy. Any
// other live boot already is the replacement.
func (c *Controller) owedCheckoutSwap(ctx context.Context, sessionID string, resume resumeRepair, prep LifecycleWorker, executor core.CommandExecutor) (core.MaterializedSession, bool, error) {
	owed := resume.durable.swapBoot()
	if owed == nil {
		return core.MaterializedSession{}, false, nil
	}
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, false, err
	}
	boot, err := liveParentBoot(executor, &backend, sessionID, root)
	if err != nil {
		return core.MaterializedSession{}, false, err
	}
	if boot != *owed {
		return core.MaterializedSession{}, false, resume.durable.recordSwapBoot(sessionID, nil)
	}
	if prep.Request != nil {
		return core.MaterializedSession{}, true, prep.Request
	}
	staged, err := prep.stage(ctx, c, sessionID, &backend, root, executor, workerstaging.WorkerFilePreparationInstall, workerstaging.LaunchHistoryStored{})
	if err != nil {
		return core.MaterializedSession{}, true, fmt.Errorf("stage the worker that replaces the parent after checkout recovery: %w", err)
	}
	result, err := c.restartWorkerAfterCheckoutRecovery(ctx, sessionID, resume, staged, executor)
	return result, true, err
}

// recordCheckoutSwapOwed records, before checkout recovery publishes the
// restored checkout, the live parent boot that predates it. A parent that is
// not running owes nothing: its repair starts a worker on the new checkout.
func (c *Controller) recordCheckoutSwapOwed(sessionID string, resume resumeRepair, backend *core.TargetsTargetLocator, root string, executor core.CommandExecutor) error {
	liveness, err := workerstaging.ProbeWorkerLiveness(executor, backend, sessionID, root)
	if err != nil {
		return err
	}
	if liveness.Status != 0 {
		return core.RefusalPreconditionf("Could not check the parent worker before checkout recovery. Everything was kept. Try Resume again.")
	}
	status := strings.TrimSpace(core.LossyUTF8(liveness.Stdout))
	switch status {
	case "alive", "starting":
	default:
		if resume.durable.swapBoot() != nil {
			return resume.durable.recordSwapBoot(sessionID, nil)
		}
		return nil
	}
	boot, err := liveParentBoot(executor, backend, sessionID, root)
	if err != nil {
		return err
	}
	if boot == unidentifiedParentBoot && status == "starting" {
		return core.RefusalPreconditionf("The parent worker is starting. Try Resume again once it starts.")
	}
	return resume.durable.recordSwapBoot(sessionID, &boot)
}
