// Port of mj-controller/src/controller/move_session.rs: Move recovery and the interrupted source stop.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func (c *Controller) RecoverMoveManagedControlled(ctx context.Context, admission *core.SessionAdmission, operation core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::recover_move_managed_controlled")
}

// Finish an in-place Move whose daemon stopped after the source was
// sealed: right after the seal, before the swap, or during it. First give
// the record the shape a failed attempt leaves (`Error`, source identity,
// worker stopped, environment retained), then run the same restore the
// manual retry runs from that shape. A failure of this attempt ends the
// Move as `Failed`, where Destroy and a manual retry still work, and a
// `Failed` Move is not recovered again, so each interruption gets one
// automatic attempt.
func (c *Controller) retryInterruptedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, previous *core.SessionRecord, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	id := operation.Selection.SessionID
	// Record the destination phase before the record leaves `Closing`, so
	// a daemon that stops during this retry leaves a state that startup
	// retries again: `ClosingSource` with an `Error` record does not.
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindRestoreStarted})
	recoverySession := *previous
	operation.RecoverySession = &recoverySession
	operation.UpdatedAt = now()
	if err := store.SaveMoveOperation(operation); err != nil {
		return err
	}
	if _, err := c.retainFailedInPlaceMove(
		ctx,
		id,
		previous,
		errors.New("the daemon stopped during this in-place Move; retrying it"),
	); err != nil {
		return err
	}
	slog.Info("retrying an in-place Move the daemon stopped after sealing its source",
		"session_id", id,
		"reference", operation.OperationID,
		"phase", operation.Phase,
	)
	return c.ExecuteMove(ctx, admission, operation, nil, executor, manager, MoveSourceRelay{})
}

func (c *Controller) recoverMoveSourceStop(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::recover_move_source_stop")
}

// `source_relay` is the source connection the Move confirmed against,
// held until the checkpoint that seals the source takes it over.
func (c *Controller) prepareInPlaceHandoff(ctx context.Context, id string, previousSession *core.SessionRecord, sourceBackend *core.TargetsTargetLocator, destProfile *core.HarnessProfile, includeNativePrior bool, executor core.CommandExecutor) (string, error) {
	materialized, err := store.LoadMaterializedSession(id)
	if err != nil {
		return "", err
	}
	if materialized == nil {
		return "", errors.New("cross-harness in-place Move session projection is missing")
	}
	canonical, err := transcript.CanonicalSessionFromMaterializedOwned(*materialized)
	if err != nil {
		return "", err
	}
	var nativePrior *mjimport.PriorCompaction
	if includeNativePrior {
		prior, found, err := nativePriorFromTargetWhileCancellable(
			ctx,
			id,
			sourceBackend,
			previousSession.HarnessKind,
			previousSession.NativeSessionID,
			&canonical,
			executor,
		)
		if err != nil {
			return "", err
		}
		if found {
			nativePrior = &prior
		}
	}
	contextBytes := mjimport.ProfileHandoffBytes(destProfile)
	handoff, err := utilityHandoffWhileCancellable(
		ctx,
		id,
		&c.Config,
		&canonical,
		nativePrior,
		contextBytes,
		executor,
		context.Background(),
	)
	if err != nil {
		return "", fmt.Errorf("prepare cross-harness in-place handoff: %w", err)
	}
	return handoff, nil
}

func (c *Controller) finishParkedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor) error {
	id := operation.Selection.SessionID
	if err := c.settlePendingParkedMoveBoot(ctx, admission, id, executor); err != nil {
		return err
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindHandoffInstalled})
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindParkedMoveCompleted})
	operation.UpdatedAt = now()
	return store.SaveMoveOperation(operation)
}
