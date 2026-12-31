// Port of mj-controller/src/controller/move_session.rs: source retirement, legacy recovery, queue admission and bundle validation.

package controller

import (
	"context"

	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Retire the source environment for a Move that has crossed `DestinationOwns`,
// persisting `MovePhase::SourceRetired` once done. Idempotent across recovery.
//
// Changed from the generated declaration: `ctx` carries the worker permit that
// Rust reads from its task-local in `retire_owned_environment`.
func (c *Controller) retireMoveSourceIfNeeded(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) error {
	switch operation.Phase {
	case core.MovePhaseSourceRetired, core.MovePhaseQueueAdmitted, core.MovePhaseCompleted:
		c.cleanupSettledMoveKeepS3(ctx, operation.Selection.SessionID, executor)
		return nil
	default:
	}
	id := operation.Selection.SessionID
	sourceEnvironment, err := store.MoveSourceEnvironment(operation.OperationID)
	if err != nil {
		return err
	}
	if sourceEnvironment != nil {
		executor.NotifyNotice(l10n.Msg("Retiring source environment"))
		// The timer ends with the retirement, before the phase is recorded.
		err := func() error {
			timing := newMovePhaseTimer(id, "source environment retirement")
			defer timing.Drop()
			if err := executor.BeginResumableWork(); err != nil {
				return err
			}
			_, _, retired := retireOwnedEnvironment(ctx, *sourceEnvironment, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove)
			if err := executor.EndResumableWork("record Move source retirement"); err != nil {
				return err
			}
			return retired
		}()
		if err != nil {
			return err
		}
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindSourceRetired})
	operation.UpdatedAt = now()
	if err := store.CommitMoveSourceRetired(operation); err != nil {
		return err
	}
	c.cleanupSettledMoveKeepS3(ctx, id, executor)
	return nil
}

// Recover a pre-149 `LegacyMoveOperation` BEFORE deleting its durable row:
//   - `MoveOwnership::Source`: tear down any prepared destination environment,
//     recover any `Closing`/`Destroying` source session (reopening only when
//     the worker is live, otherwise marking `Error`/`Stopped`), and return a
//     rerun notice.
//   - `MoveOwnership::Destination`: retire any remaining source environment,
//     complete pending queue admission when `!queue_admission_finished`, and
//     return a finish-forward notice.
func (c *Controller) RecoverLegacyMoveOperation(ctx context.Context, sessionID string, legacy *core.LegacyMoveOperation, executor core.CommandExecutor) (l10n.Message, error) {
	var session *core.SessionRecord
	if found, ok := c.State.Sessions.Get(sessionID); ok {
		session = &found
	}
	switch ClassifyLegacyMoveOwnership(legacy, session) {
	case MoveOwnershipSource:
		if legacy.PreparedDestination != nil && legacy.PreparedDestination.OwnsResource() {
			shim := legacyShimMoveOperation(sessionID, legacy, session)
			if err := c.CleanupPreparedMoveDestination(ctx, &shim, executor); err != nil {
				return l10n.Message{}, err
			}
		}
		if record, ok := c.State.Sessions.Get(sessionID); ok &&
			(record.State == core.SessionStateClosing || record.State == core.SessionStateDestroying) {
			workerAlive := false
			if record.Target != nil {
				// A backend, root or probe that cannot be resolved counts as a
				// worker that is not alive, as Rust's `is_ok_and` does.
				if backend, err := targets.BackendLocator(record.Target, &record, &c.Config); err == nil {
					if root, err := core.WorkerRoot(&backend, sessionID); err == nil {
						if out, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, root); err == nil {
							workerAlive = out.Status == 0 &&
								(string(out.Stdout) == "alive\n" || string(out.Stdout) == "starting\n")
						}
					}
				}
			}
			notice := LegacySourceRollbackNotice(legacy.OperationID).English()
			updated := record
			switch {
			case workerAlive:
				updated.State = core.SessionStateRunning
				updated.LastError = nil
			case updated.Target != nil:
				updated.State = core.SessionStateError
				updated.LastError = &notice
			case updated.Checkpoint != nil:
				updated.State = core.SessionStateStopped
				updated.LastError = &notice
			default:
				updated.State = core.SessionStateLost
				updated.LastError = &notice
			}
			updated.UpdatedAt = now()
			if err := store.SaveResumedSession(&updated, nil); err != nil {
				return l10n.Message{}, err
			}
			c.State.Sessions.Insert(sessionID, updated)
		}
		return LegacySourceRollbackNotice(legacy.OperationID), nil
	default:
		sourceEnvironment, err := store.MoveSourceEnvironment(legacy.OperationID)
		if err != nil {
			return l10n.Message{}, err
		}
		if sourceEnvironment != nil {
			if _, _, err := retireOwnedEnvironment(ctx, *sourceEnvironment, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove); err != nil {
				return l10n.Message{}, err
			}
		}
		if record := c.State.Sessions.GetShared(sessionID); !legacy.QueueAdmissionFinished &&
			record != nil && record.State == core.SessionStateRunning {
			forward := legacyShimMoveOperation(sessionID, legacy, record)
			forward.Phase = core.MovePhaseSourceRetired
			forward.QueueAdmissionStarted = true
			forward.QueueAdmissionFinished = false
			forward.DestinationTarget = legacy.DestinationTarget
			if forward.DestinationTarget == nil {
				forward.DestinationTarget = record.Target
			}
			forward.DestinationNativeSessionID = legacy.DestinationNativeSessionID
			if forward.DestinationNativeSessionID == nil {
				forward.DestinationNativeSessionID = record.NativeSessionID
			}
			if forward.Checkpoint != nil || forward.Queue == core.ResumeQueueDispositionDiscard {
				if err := c.admitMoveQueue(ctx, &forward, executor); err != nil {
					return l10n.Message{}, err
				}
			}
		}
		return l10n.Msg("Finished forward recovery for upgraded Move %s on destination.", legacy.OperationID), nil
	}
}

func (c *Controller) admitMoveQueue(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) error {
	timingID := operation.Selection.SessionID
	timing := newMovePhaseTimer(timingID, "queue admission")
	defer timing.Drop()
	id := timingID
	relay, err := func() (*sessionruntime.StandaloneSession, error) {
		checkingDestination := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageVerifying})
		defer checkingDestination.End()
		destination := c.State.Sessions.GetShared(id)
		if destination == nil {
			return nil, fmt.Errorf("unknown session %s", id)
		}
		if !(destination.State == core.SessionStateRunning &&
			reflect.DeepEqual(destination.Target, operation.DestinationTarget) &&
			reflect.DeepEqual(destination.NativeSessionID, operation.DestinationNativeSessionID)) {
			return nil, errors.New("cannot prove the same ready destination; refusing to replay potentially executed work")
		}
		spec, err := c.ReconnectCommand(id)
		if err != nil {
			return nil, err
		}
		pinStore := func(operation *core.MoveOperation, storeID *string) error {
			switch core.DestinationStoreDecisionOf(operation.DestinationStoreID, storeID) {
			case core.DestinationStoreDecisionMissing:
				return errors.New("destination worker does not expose its durable store identity; upgrade the worker before admitting queued work")
			case core.DestinationStoreDecisionChanged:
				return errors.New("destination relay storage was replaced; refusing to replay potentially executed work")
			case core.DestinationStoreDecisionAlreadyPinned:
			case core.DestinationStoreDecisionPin:
				// No command can be admitted until this identity is durable.
				core.MoveMachineStep(operation, core.MoveMachineEventDestinationStorePinned(*storeID))
				if err := store.SaveMoveOperation(operation); err != nil {
					return err
				}
			}
			return nil
		}
		// Prove the store before the session connection syncs the
		// projection: a replaced store's older frontier is refused by
		// projection repair (ba25f8468), which would hide this cause.
		probe, err := sessionruntime.ConnectRelayClient(ctx, &spec, id)
		if err != nil {
			return nil, err
		}
		probed, probeErr := probe.Status(ctx)
		if err := probe.Detach(ctx); err != nil {
			return nil, err
		}
		if probeErr != nil {
			return nil, probeErr
		}
		if err := pinStore(operation, probed.StoreID); err != nil {
			return nil, err
		}
		relay, err := sessionruntime.ConnectCommand(ctx, &spec, id)
		if err != nil {
			return nil, err
		}
		keep := false
		defer func() {
			if !keep {
				relay.Close()
			}
		}()
		if err := pinStore(operation, relay.OperationalState().StoreID); err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(relay.OperationalState().NativeSessionID, operation.DestinationNativeSessionID) {
			return nil, errors.New("destination relay native identity changed; refusing queue replay")
		}
		keep = true
		return relay, nil
	}()
	if err != nil {
		return err
	}
	// The relay is dropped on every path out, as Rust drops it.
	defer relay.Close()
	if err := recordMoveSettingsNotice(ctx, relay, operation); err != nil {
		return err
	}
	// The destination's restore left the archived source's pending mail
	// for this point, after the ownership commit: until then a failed Move
	// hands the session back to a source that still holds it.
	var captured *capturedMoveQueue
	switch {
	case operation.QueueAdmissionFinished:
	case operation.SourceSnapshot != nil:
		snapshot := operation.SourceSnapshot
		var mailbox *core.CanonicalMailbox
		if snapshot.Mailbox != nil {
			cloned := *snapshot.Mailbox
			mailbox = &cloned
		}
		captured = splitCapturedMoveQueue(slices.Clone(snapshot.QueuedPrompts), mailbox, operation.AcceptedPreparation)
	case operation.RestoreArtifact() != nil:
		checkpointMetadata := operation.RestoreArtifact()
		verified, err := checkpoint.VerifyArchiveStreaming(checkpointMetadata.ArchivePath)
		if err != nil {
			return err
		}
		if !(verified.ArchiveSha256 == checkpointMetadata.Sha256 && verified.Manifest.Session.ID == id) {
			return errors.New("move queue checkpoint verification failed")
		}
		captured = splitCapturedMoveQueue(verified.CanonicalSession.QueuedPrompts, verified.CanonicalSession.Mailbox, operation.AcceptedPreparation)
	default:
		generation, err := store.LoadSuspendGeneration(id)
		if err != nil {
			return err
		}
		switch {
		case generation != nil:
			queue, err := c.moveMirrorQueue(operation)
			if err != nil {
				return err
			}
			captured = &queue
		case operation.Queue == core.ResumeQueueDispositionDiscard:
			if preparation := operation.AcceptedPreparation; preparation != nil && len(preparation.CarriedCommands) != 0 {
				return errors.New("Move has started work to carry but no capture to take it from")
			}
			captured = &capturedMoveQueue{queuedPrompts: []core.CanonicalQueuedPrompt{}}
		default:
			return errors.New("move queue snapshot is missing")
		}
	}
	if captured != nil && (operation.Queue == core.ResumeQueueDispositionStart || len(captured.carried) != 0) {
		if err := func() error {
			startingQueue := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageStarting})
			defer startingQueue.End()
			executor.NotifyNotice(l10n.Msg("Starting queued work"))
			submitted := captured.submitted(operation.Queue)
			retained := operation.QueueCommandIDsFromPrompts(submitted)
			if operation.InPlaceContinuationCommandID != nil {
				retained[*operation.InPlaceContinuationCommandID] = struct{}{}
			}
			operationID := operation.OperationID
			if err := relay.UpdateCommandRetention(ctx, &operationID, retained, false); err != nil {
				return err
			}
			if operation.Queue == core.ResumeQueueDispositionStart && operation.QuotaStopReason != nil && !operation.QueueAdmissionFinished {
				if executor.CancellationRequested() {
					return core.OperationCancelled("move cancelled during queue admission; destination retained")
				}
				commandID, command, err := quotaMoveContinuationCommand(operation)
				if err != nil {
					return err
				}
				// The destination store is pinned above before any submission.
				// Its durable ledger deduplicates this operation across retries,
				// including a crash after acceptance but before our next save.
				if _, err := relay.SubmitAccepted(ctx, commandID, command); err != nil {
					if !isSupersededChildQuotaContinuation(c.State.Subagents.ContainsKey(id), err) {
						return err
					}
					slog.Info("worker rejected superseded child quota continuation", "session_id", id, "error", err.Error())
				}
			}
			heldPrompt := ""
			hasHeldPrompt := false
			if steering := relay.OperationalState().Steering; steering != nil {
				heldPrompt, hasHeldPrompt = steering.UncertainHeldPrompt()
			}
			for i := range submitted {
				queued := &submitted[i]
				if hasHeldPrompt && heldPrompt == queued.CommandID {
					continue
				}
				if executor.CancellationRequested() {
					return core.OperationCancelled("move cancelled during queue admission; destination retained")
				}
				command, err := queued.RelayCommand()
				if err != nil {
					return err
				}
				if _, err := relay.SubmitAccepted(ctx, queued.CommandID, command); err != nil {
					return err
				}
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	// Mail joins behind the admitted queue, whichever way the queue went:
	// discarding queued prompts never discards messages sent to the session.
	if captured != nil {
		for _, mail := range deferredMailCommandsFromMailbox(captured.mailbox) {
			if executor.CancellationRequested() {
				return core.OperationCancelled("move cancelled during queue admission; destination retained")
			}
			if _, err := relay.SubmitAccepted(ctx, mail.V0, mail.V1); err != nil {
				return err
			}
		}
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindQueueAdmissionFinished})
	if err := store.FinishMoveQueueAdmission(operation); err != nil {
		return err
	}
	RestoreMoveQueueHold(operation)
	// The store queued an in-place Move's line as it finished the queue.
	if !operation.InPlace {
		words := moveCompletionWords(operation)
		if _, err := relay.Submit(ctx, operation.NoticeCommandID(), core.RecordNoticeOf(words)); err != nil {
			return err
		}
	}
	// Queue completion is already durable. Pin release is cleanup, retried
	// by ordinary attachment from this operation's finished record.
	operationID := operation.OperationID
	if err := relay.UpdateCommandRetention(ctx, &operationID, map[string]struct{}{}, false); err != nil {
		slog.Warn("Move completed; receipt-pin cleanup will retry on attachment",
			"operation_id", operation.OperationID,
			"session_id", operation.Selection.SessionID,
			"error", err.Error())
	}
	return nil
}

// moveCompletionWords is the conversation's line for a finished Move to a new
// environment. The accepted preparation decides whether work was carried, so a
// retry words the line the same way.
func moveCompletionWords(operation *core.MoveOperation) l10n.Message {
	carried := operation.AcceptedPreparation != nil && len(operation.AcceptedPreparation.CarriedCommands) != 0
	source, destination := operation.SourceProfileID, *operation.Selection.ProfileID
	sourceTarget, destinationTarget := operation.SourceTargetTemplateID, *operation.Selection.TargetTemplateID
	discard := operation.Queue == core.ResumeQueueDispositionDiscard
	switch {
	case carried && discard:
		return l10n.Msg("Moved from %s / %s to %s / %s in a fresh environment. Work the agent had not received was carried over; queued work was discarded.",
			source, sourceTarget, destination, destinationTarget)
	case carried:
		return l10n.Msg("Moved from %s / %s to %s / %s in a fresh environment. Work the agent had not received was carried over, and queued work was accepted.",
			source, sourceTarget, destination, destinationTarget)
	case discard:
		return l10n.Msg("Moved from %s / %s to %s / %s in a fresh environment. Queued work was discarded; ready and idle. The interrupted prompt was not replayed.",
			source, sourceTarget, destination, destinationTarget)
	default:
		return l10n.Msg("Moved from %s / %s to %s / %s in a fresh environment. Queued work was accepted. The interrupted prompt was not replayed.",
			source, sourceTarget, destination, destinationTarget)
	}
}

// recordMoveSettingsNotice records the line about the settings the Move removed
// before the destination takes any work, so the conversation shows it first.
// The daemon delivers whatever is still queued after a Move; the command ID
// keeps the line single when both do.
func recordMoveSettingsNotice(ctx context.Context, relay *sessionruntime.StandaloneSession, operation *core.MoveOperation) error {
	notices, err := store.LoadSessionNotices(operation.Selection.SessionID)
	if err != nil {
		return err
	}
	for _, notice := range notices {
		if notice.CommandID != operation.SettingsNoticeCommandID() {
			continue
		}
		if _, err := relay.Submit(ctx, notice.CommandID, notice.Command()); err != nil {
			return err
		}
		if err := store.DeleteSessionNotice(notice.CommandID); err != nil {
			slog.Warn("notice was recorded but its store row remains; the daemon delivers it again under the same command ID",
				"session_id", notice.SessionID, "error", err)
		}
	}
	return nil
}

// capturedMoveQueue is what a Move's capture leaves for the destination.
type capturedMoveQueue struct {
	// carried is work the source started but never finished. The destination
	// takes it whatever the queue choice, which governs queuedPrompts only.
	carried       []core.CanonicalQueuedPrompt
	queuedPrompts []core.CanonicalQueuedPrompt
	mailbox       *core.CanonicalMailbox
}

// submitted is the commands admission sends the destination, in order. The
// queue choice governs the queued commands only: the work the source started
// and never finished goes to the destination either way.
func (q *capturedMoveQueue) submitted(queue core.ResumeQueueDisposition) []core.CanonicalQueuedPrompt {
	if queue == core.ResumeQueueDispositionStart {
		return slices.Concat(q.carried, q.queuedPrompts)
	}
	return q.carried
}

// splitCapturedMoveQueue splits a capture without a mirror cut (a legacy
// snapshot or a retained archive) by the rule moveConfirmation shows: only
// the work the confirmation names as carried is carried.
func splitCapturedMoveQueue(queued []core.CanonicalQueuedPrompt, mailbox *core.CanonicalMailbox, confirmed *core.MovePreparation) *capturedMoveQueue {
	carried, rest := splitMoveHead(nil, queued, confirmed)
	return &capturedMoveQueue{carried: carried, queuedPrompts: rest, mailbox: mailbox}
}

func (c *Controller) moveMirrorQueue(operation *core.MoveOperation) (capturedMoveQueue, error) {
	id := operation.Selection.SessionID
	published, err := store.LoadSuspendGeneration(id)
	if err != nil {
		return capturedMoveQueue{}, err
	}
	if published == nil {
		return capturedMoveQueue{}, errors.New("Move generation intent is missing")
	}
	generation := published.Generation
	source := operation.RecoverySession
	if source == nil {
		return capturedMoveQueue{}, errors.New("Move source session is missing")
	}
	selection, err := selectRestoreSource(source, &c.Config, restoreScopeFullRestore, &generation)
	if err != nil {
		return capturedMoveQueue{}, err
	}
	if selection.MirrorFields == nil {
		return capturedMoveQueue{}, errors.New("Move generation has no worker fields")
	}
	return mirrorMoveQueue(operation, operation.AcceptedPreparation, selection.MirrorFields)
}

// mirrorMoveQueue reads a Move's queue from the mirror cut in fields, split
// against what the person confirmed. It changes nothing.
func mirrorMoveQueue(operation *core.MoveOperation, confirmed *core.MovePreparation, fields *core.SyncWorkerFields) (capturedMoveQueue, error) {
	id := operation.Selection.SessionID
	mailbox := cloneCanonicalMailbox(fields.Mailbox.Mailbox)
	if fields.QueuedPrompts == nil {
		if confirmed != nil && len(confirmed.CarriedCommands) != 0 {
			return capturedMoveQueue{}, errors.New("Move generation has no queue to carry started work from")
		}
		materialized, err := store.LoadSessionQueuedPrompts(id)
		if err != nil {
			return capturedMoveQueue{}, err
		}
		queued, err := transcript.CanonicalQueuedPromptsFromMaterialized(materialized)
		if err != nil {
			return capturedMoveQueue{}, err
		}
		restoreQueue(&queued, fields.Mailbox.WakePrompts)
		return capturedMoveQueue{queuedPrompts: queued, mailbox: &mailbox}, nil
	}
	if operation.QueueAdmissionStarted {
		if confirmed == nil {
			// Forward recovery of a legacy Move starts admission without a
			// confirmation. Discarding needs only the cut's mail; starting
			// work needs the confirmed commands and their IDs.
			if operation.Queue == core.ResumeQueueDispositionDiscard {
				return capturedMoveQueue{queuedPrompts: []core.CanonicalQueuedPrompt{}, mailbox: &mailbox}, nil
			}
			return capturedMoveQueue{}, errors.New("Move queue admission started without a confirmed queue")
		}
		queued := cloneCanonicalQueuedPrompts(*fields.QueuedPrompts)
		restoreQueue(&queued, fields.Mailbox.WakePrompts)
		selected, err := selectConfirmedMirrorQueue(slices.Concat(confirmed.CarriedCommands, confirmed.QueuedCommands), queued, &mailbox)
		if err != nil {
			return capturedMoveQueue{}, err
		}
		carried := len(confirmed.CarriedCommands)
		return capturedMoveQueue{carried: selected[:carried:carried], queuedPrompts: selected[carried:], mailbox: &mailbox}, nil
	}
	cut, err := loadMirrorCut(id, fields)
	if err != nil {
		return capturedMoveQueue{}, err
	}
	carried, queued := splitMoveHead(&cut, cut.restoredQueue(fields, &mailbox), confirmed)
	return capturedMoveQueue{carried: carried, queuedPrompts: queued, mailbox: &mailbox}, nil
}

// A captured Move still clones the recorded origin before unpacking the
// transfer. Check it while the source barrier can still be released.
func (c *Controller) validateMoveBundleSources(operation *core.MoveOperation, manifest *core.ArchiveManifest, executor core.CommandExecutor) error {
	var target core.TargetTemplate
	if operation.Selection.TargetTemplateID != nil {
		target = c.Config.Targets[*operation.Selection.TargetTemplateID]
	}
	if target == nil || target.Container() == nil {
		return nil
	}
	origin := ""
	found := false
	for i := range manifest.Repositories {
		candidate := manifest.Repositories[i].Metadata.Origin
		if candidate != "" && core.IsHostOnlyGitSource(candidate) {
			origin, found = candidate, true
			break
		}
	}
	if !found {
		return nil
	}
	display := core.DisplayURL(origin)
	// Without a name for the host, the refusal is a sentence of its own, so
	// that each language words the unnamed host itself.
	host := ""
	unnamed := l10n.Msg("Git source %s is reachable only from the source host, and Move clones from the source. Keep the existing environment on the source host for an in-place Move, or set the checkout's origin to a URL the destination can reach and retry.", display)
	switch {
	case operation.SourceTarget == nil:
	case core.LocatorNeedsConnection(operation.SourceTarget):
		host = core.SessionStorageHost(operation.SourceTarget, operation.Selection.SessionID)
	default:
		// Read the name of the engine host, outside the source container.
		command := core.NewCommandSpec("hostname", nil).WithPurpose("identify the source container host")
		unnamed = l10n.Msg("Git source %s is reachable only from the local container host, and Move clones from the source. Keep the existing environment on the local container host for an in-place Move, or set the checkout's origin to a URL the destination can reach and retry.", display)
		if output, err := executor.Execute(&command); err == nil && output.Status == 0 && utf8.Valid(output.Stdout) {
			host = strings.TrimSpace(string(output.Stdout))
		}
	}
	if host == "" {
		return core.RefusalPreconditionMsg(unnamed)
	}
	return core.RefusalPreconditionf(
		"Git source %s is reachable only from %s, and Move clones from the source. Keep the existing environment on %s for an in-place Move, or set the checkout's origin to a URL the destination can reach and retry.",
		display, host, host)
}

func (c *Controller) validateMoveGeneration(ctx context.Context, operation *core.MoveOperation, preparation *core.MovePreparation, manager *sessionruntime.SessionManagerControl, executor core.CommandExecutor) error {
	id := operation.Selection.SessionID
	published, err := store.LoadSuspendGeneration(id)
	if err != nil {
		return err
	}
	if published == nil {
		return errors.New("Move generation intent is missing")
	}
	generation := published.Generation
	source := operation.RecoverySession
	if source == nil {
		return errors.New("Move source session is missing")
	}
	guard, err := manager.HoldLiveSync(ctx, id)
	if err != nil {
		return err
	}
	defer guard.Release()
	selection, err := selectRestoreSource(source, &c.Config, restoreScopeFullRestore, &generation)
	if err != nil {
		return err
	}
	if operation.Selection.TargetTemplateID == nil {
		return errors.New("Move destination target is missing")
	}
	if selection.Mirror == nil {
		return errors.New("selected mirror was not verified")
	}
	if err := validateMirrorRestoreLocation(source, &c.Config, *operation.Selection.TargetTemplateID, &selection, executor); err != nil {
		return err
	}
	// Decide what the Move carries before the archive settles the source's
	// unsent prompt, and refuse a changed queue before anything is committed.
	if preparation == nil {
		preparation = operation.AcceptedPreparation
	}
	if preparation != nil {
		if err := stampMoveCarriedCommands(operation, preparation, selection.MirrorFields); err != nil {
			return err
		}
	}
	prepared, err := c.prepareMirrorArchive(source, &selection, false, nil, guard, false)
	if err != nil {
		return err
	}
	defer func() {
		if err := prepared.Archive.Close(); err != nil {
			slog.Warn("could not remove the transient mirror archive", "session_id", id, "error", err.Error())
		}
	}()
	validation := *operation
	mirror, ok := selection.Source.(restoreSourceMirror)
	if !ok {
		return errors.New("selected recovery copy is not a mirror")
	}
	validation.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   prepared.Archive.Path,
		Sha256:        prepared.Archive.Sha256,
		CreatedAt:     mirror.value.PublishedAt,
		EventFrontier: prepared.Frontier,
	}
	githubToken := c.lazySessionGithubToken(ctx, id)
	return c.validateMoveCheckpoint(&validation, githubToken, executor)
}

// stampMoveCarriedCommands checks that the queue the capture left is the one
// the person confirmed, and records the started work the Move carries. It
// reads the cut and changes nothing but the operation: a refusal must leave
// the source as it was, so nothing the restore settles is committed first.
func stampMoveCarriedCommands(operation *core.MoveOperation, preparation *core.MovePreparation, fields *core.SyncWorkerFields) error {
	if fields == nil {
		return errors.New("Move generation has no worker fields")
	}
	// The queue is read as it stands, before this attempt stamps it.
	queue, err := mirrorMoveQueue(operation, preparation, fields)
	if err != nil {
		return err
	}
	actual := make([]string, 0, len(queue.queuedPrompts))
	for i := range queue.queuedPrompts {
		actual = append(actual, queue.queuedPrompts[i].CommandID)
	}
	expected := make([]string, 0, len(preparation.QueuedCommands))
	for i := range preparation.QueuedCommands {
		expected = append(expected, preparation.QueuedCommands[i].CommandID)
	}
	if !slices.Equal(actual, expected) {
		return errors.New("pending queue changed before checkpoint capture; source retained, confirm Move again")
	}
	carried := transcript.MaterializedQueuedPromptsFromCanonical(queue.carried)
	ReplaceQueuedImagesWithPlaceholders(carried)
	accepted := operation.AcceptedPreparation
	// preparation may be the accepted one itself, so compare before stamping.
	changed := accepted != nil && !reflect.DeepEqual(accepted.CarriedCommands, carried)
	preparation.CarriedCommands = carried
	if !changed {
		return nil
	}
	accepted.CarriedCommands = carried
	// The next attempt cannot tell the carried prompt from the cut once the
	// restore settles it, so the stamp is durable before that.
	return store.SaveMoveOperation(operation)
}

func (c *Controller) validateMoveCheckpoint(operation *core.MoveOperation, githubToken core.GithubTokenSource, executor core.CommandExecutor) error {
	verifying := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageVerifying})
	defer verifying.End()
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	current := Controller{Config: config, State: c.State}
	fingerprint, err := current.moveConfigurationFingerprint(&operation.Selection)
	if err != nil {
		return err
	}
	if fingerprint != operation.ConfigurationFingerprint {
		return errors.New("destination configuration changed during move")
	}
	id := operation.Selection.SessionID
	// Rust indexes `self.state.sessions[id]` where it needs the record, which
	// panics for a missing session; here that is the same point's error.
	sessionOf := func() (*core.SessionRecord, error) {
		session := c.State.Sessions.GetShared(id)
		if session == nil {
			return nil, fmt.Errorf("unknown session %s", id)
		}
		return session, nil
	}
	bundleMove := !operation.InPlace
	skipDaemonCheckpointPreflight := false
	if bundleMove {
		if snapshot := operation.SourceSnapshot; snapshot != nil {
			if snapshot.Manifest != nil {
				manifest := snapshot.Manifest
				if err := current.validateMoveBundleSources(operation, manifest, executor); err != nil {
					return err
				}
				skipDaemonCheckpointPreflight = true
				for i := range manifest.Repositories {
					metadata := &manifest.Repositories[i].Metadata
					if !(metadata.OriginDelta != nil || metadata.RemoteWorkspace) {
						skipDaemonCheckpointPreflight = false
						break
					}
				}
			} else {
				skipDaemonCheckpointPreflight = true
			}
		} else {
			session, err := sessionOf()
			if err != nil {
				return err
			}
			checkpointMetadata := operation.RestoreArtifact()
			if checkpointMetadata == nil {
				checkpointMetadata = session.Checkpoint
			}
			if checkpointMetadata == nil {
				return errors.New("no move checkpoint")
			}
			verified, err := checkpoint.VerifyArchiveStreaming(checkpointMetadata.ArchivePath)
			if err != nil {
				return err
			}
			if err := current.validateMoveBundleSources(operation, &verified.Manifest, executor); err != nil {
				return err
			}
		}
	}
	session, err := sessionOf()
	if err != nil {
		return err
	}
	if _, _, err := current.validateMoveDestinationPaths(session, *operation.Selection.TargetTemplateID, executor); err != nil {
		return err
	}
	// A remote checkout's verified Move generation supersedes any older
	// session checkpoint. Resume preflight would probe the stopped host.
	if !operation.InPlace && !skipDaemonCheckpointPreflight && session.Checkpoint != nil &&
		!current.resumeLeavesHostToDaemon(session, *operation.Selection.TargetTemplateID) {
		targetID := *operation.Selection.TargetTemplateID
		preflight, err := c.preflightMoveRepositorySources(session, targetID, githubToken, executor)
		if err != nil {
			return err
		}
		if moved, ok := preflight.(core.ResumeRepositorySourcePreflightRepositoryMoved); ok {
			return fmt.Errorf("destination repository source is missing checkpoint commit %s; source retained", moved.Value.MissingCommit)
		}
	}
	return nil
}

func (c *Controller) preflightMoveRepositorySources(session *core.SessionRecord, targetID string, githubToken core.GithubTokenSource, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	environment := c.resumeRetainedEnvironment(context.Background(), session, targetID, nil, executor)
	// Move checks the checkout after selecting a recovery copy. Only
	// confirmed absence requires verifying repository sources.
	observeCheckout := func() resumeObservation {
		if available, err := resumeCheckoutAvailable(context.Background(), c, session.ID, executor); err == nil && !available {
			return observationAbsent
		}
		return observationUnknown
	}
	return c.preflightRepositorySources(session.ID, targetID, githubToken, resumeObservationOf(environment).repositoryScope(), observeCheckout, executor)
}
