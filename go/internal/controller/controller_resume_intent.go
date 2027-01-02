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
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// resumeRepair is what one Resume decided before it repairs a retained
// environment, passed down every repair path in place of loose arguments.
type resumeRepair struct {
	edits             *replacementEdits
	discardQueue      bool
	rebindWorkspaceID *string
	// durable is nil where no daemon accepted the Resume durably: restart
	// recovery, container upgrade, and callers that make no such record.
	durable *durableRepair
	// selection is the native-history selection this Resume already verified for
	// a retained environment. It is nil where nothing selected one: replay,
	// restart recovery and container upgrade. repairSelection selects then.
	selection *restoreSelection
	// replacement is prospective until the old worker stops and the parent
	// recovery receipt is durable. Retries then read just the launch prefix.
	replacement     *PreparedDirectoryProject
	directoryChange *core.ResumeDirectoryLaunch
}

// repairSelection is the recovery copy a repair of record restores from: the
// one this Resume verified, or a fresh native-history selection.
func (c *Controller) repairSelection(resume resumeRepair, record *core.SessionRecord) (restoreSelection, error) {
	if resume.selection != nil {
		return *resume.selection, nil
	}
	return selectRestoreSource(record, &c.Config, restoreScopeNativeHistory, nil)
}

// A parent that names a native conversation can recover without a copy,
// but cannot ignore a copy that failed verification without a usable fallback.
func (c *Controller) parentRecoverySelection(resume resumeRepair, record *core.SessionRecord) (restoreSelection, error) {
	selection, err := c.repairSelection(resume, record)
	if err == nil && record.NativeSessionID != nil {
		_, err = selection.intoSource()
	}
	return selection, err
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

func (r resumeRepair) connectedSettlement() *string {
	if r.durable == nil {
		return nil
	}
	return &r.durable.intent.OperationID
}

// durableRepair is one Resume operation's view of its intent row.
type durableRepair struct {
	intent store.SessionResumeIntent
	// grant decides, inside the transaction that inserts the row, whether the
	// Resume still goes ahead (false: a cancel won). Nil grants.
	grant func() bool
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
		grant: options.CommitGrant,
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
	liveness, err := workerstaging.ProbeWorkerLiveness(executor, backend, sessionID, root)
	if err != nil {
		return "", err
	}
	status := strings.TrimSpace(core.LossyUTF8(liveness.Stdout))
	if liveness.Status != 0 || (status != "alive" && status != "starting" && status != "dead") {
		return "", core.RefusalPreconditionf("Could not check the parent worker before checkout recovery. Everything was kept. Try Resume again.")
	}
	if status == "dead" {
		return "", nil
	}
	probe, err := workerstaging.ProbeWorker(executor, backend, sessionID, root)
	if err != nil {
		return "", err
	}
	if probe.Startup != nil && strings.TrimSpace(probe.Startup.LaunchID) != "" {
		return probe.Startup.LaunchID, nil
	}
	if status == "starting" {
		return "", core.RefusalPreconditionf("The parent worker is starting. Try Resume again once it starts.")
	}
	return unidentifiedParentBoot, nil
}

// A pending rebind must stop any old boot before publication. After checkout
// publication only the recorded old boot can still need a swap.
func (c *Controller) continueCheckoutRepair(ctx context.Context, sessionID string, resume resumeRepair, before *string, prep LifecycleWorker, executor core.CommandExecutor, holds AccountHolds) (core.MaterializedSession, error) {
	fail := func(err error) (core.MaterializedSession, error) {
		// Both kinds of preparation yield to the lifecycle for another pass.
		if errors.Is(err, prep.Request) || errors.Is(err, prep.CheckoutRequest) {
			return core.MaterializedSession{}, err
		}
		return core.MaterializedSession{}, c.settleRepairFailure(sessionID, executor, err)
	}
	if resume.replacement != nil {
		// Decide before yielding for preparation, clearing the queue or
		// stopping a live worker. Recovery uses this same verified selection.
		if resume.durable == nil {
			return fail(errors.New("a directory change needs a durable Resume"))
		}
		selection, err := c.parentRecoverySelection(resume, c.State.Sessions.Index(sessionID))
		if err != nil {
			return fail(err)
		}
		resume.selection = &selection
	}
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return fail(err)
	}
	boot, err := liveParentBoot(executor, &backend, sessionID, root)
	if err != nil {
		return fail(err)
	}
	if resume.replacement == nil && boot != "" && (before == nil || boot != *before) {
		// The new boot is observed before any yield, as in Resume's own live
		// repair.
		live := prep
		live.Request = nil
		return c.repairExistingEnvironment(ctx, sessionID, retainedWorkerLive{}, resume, executor, live, holds)
	}
	if err := holds.Refusal(c.State.Sessions.Index(sessionID).LastProfile); err != nil {
		return fail(err)
	}
	if boot == "" {
		result, err := c.recoverMissingParentData(ctx, sessionID, resume, executor, prep)
		if err != nil {
			return fail(err)
		}
		return result, nil
	}
	live := prep.forLiveCheckout()
	if err := c.validateLiveCheckoutPrepared(ctx, sessionID, &backend, live); err != nil {
		return fail(err)
	}
	result, err := c.restartWorkerAfterCheckoutRecovery(ctx, sessionID, resume, live.Prepared, executor)
	if err != nil {
		return fail(err)
	}
	return result, nil
}

// A failure after reading the launch applies only to that launch. Without a
// launch there is nothing to compare, and another pass would repeat the error.
func (c *Controller) validateLiveCheckoutPrepared(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, prep LifecycleWorker) error {
	if prep.Request != nil {
		return prep.Request
	}
	p := prep.Prepared
	if p.Err != nil && p.Launch == nil {
		return p.Err
	}
	if _, _, err := workerlaunch.AdmitWorkerProfile(ctx, &c.Config, &c.State, sessionID, backend); err != nil {
		return err
	}
	current, err := c.currentWorkerLaunchConfig(sessionID, backend)
	if err != nil {
		return err
	}
	matches, err := p.matchesLaunch(*backend, &current)
	if err != nil {
		return err
	}
	if !matches {
		if prep.CheckoutRequest != nil {
			return prep.CheckoutRequest
		}
		return errors.New("worker placement or launch settings changed during checkout recovery")
	}
	if p.Err != nil {
		return p.Err
	}
	if p.Candidate == nil {
		return errors.New("missing prepared checkout worker")
	}
	return nil
}

func (checkout resumeEnvironmentCheckoutMissing) worker(prep LifecycleWorker) LifecycleWorker {
	if checkout.live {
		return prep.forLiveCheckout()
	}
	return prep
}

// A retained-binary refresh alone cannot replace a live parent. Re-enter
// through the same lifecycle when the observed placement needs a full swap.
func (r LifecycleWorker) forLiveCheckout() LifecycleWorker {
	if p := r.Prepared; p == nil || (p.Err == nil && p.Launch == nil) {
		r.Request = r.CheckoutRequest
		if r.Request == nil {
			r.Request = errors.New("no replacement prepared for the live checkout worker")
		}
	}
	return r
}
