// Port of mj-controller/src/controller/move_session.rs: source retirement, legacy recovery, queue admission and bundle validation.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Retire the source environment for a Move that has crossed `DestinationOwns`,
// persisting `MovePhase::SourceRetired` once done. Idempotent across recovery.
//
// Changed from the generated declaration: `ctx` carries the worker permit that
// Rust reads from its task-local in `retire_owned_environment`.
func (c *Controller) retireMoveSourceIfNeeded(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::retire_move_source_if_needed")
}

// Recover a pre-149 `LegacyMoveOperation` BEFORE deleting its durable row:
//   - `MoveOwnership::Source`: tear down any prepared destination environment,
//     recover any `Closing`/`Destroying` source session (reopening only when
//     the worker is live, otherwise marking `Error`/`Stopped`), and return a
//     rerun notice.
//   - `MoveOwnership::Destination`: retire any remaining source environment,
//     complete pending queue admission when `!queue_admission_finished`, and
//     return a finish-forward notice.
func (c *Controller) RecoverLegacyMoveOperation(ctx context.Context, sessionID string, legacy *core.LegacyMoveOperation, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::recover_legacy_move_operation")
}

func (c *Controller) admitMoveQueue(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::admit_move_queue")
}

func (c *Controller) moveMirrorQueue(operation *core.MoveOperation) ([]core.CanonicalQueuedPrompt, *core.CanonicalMailbox, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_mirror_queue")
}

// A captured Move still clones the recorded origin before unpacking the
// transfer. Check it while the source barrier can still be released.
func (c *Controller) validateMoveBundleSources(operation *core.MoveOperation, manifest *core.ArchiveManifest, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_bundle_sources")
}

func (c *Controller) validateMoveGeneration(ctx context.Context, operation *core.MoveOperation, preparation *core.MovePreparation, manager *sessionruntime.SessionManagerControl, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_generation")
}

func (c *Controller) validateMoveCheckpoint(operation *core.MoveOperation, preparation *core.MovePreparation, githubToken *string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_checkpoint")
}
