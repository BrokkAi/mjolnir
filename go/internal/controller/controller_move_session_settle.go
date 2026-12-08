// Port of mj-controller/src/controller/move_session.rs: in-place settlement, source cleanup and destination validation.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func (c *Controller) moveNativeContinuity(operation *core.MoveOperation) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_native_continuity")
}

func (c *Controller) applyInPlaceDestination(operation *core.MoveOperation) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::apply_in_place_destination")
}

func (c *Controller) settleInPlaceReloadFailure(operation *core.MoveOperation, failure committedReloadFailure) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::settle_in_place_reload_failure")
}

func (c *Controller) committedInPlaceLaunch(operation *core.MoveOperation, executor core.CommandExecutor) (core.WorkerLaunchConfig, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::committed_in_place_launch")
}

func (c *Controller) committedInPlaceFailure(operation *core.MoveOperation, executor core.CommandExecutor) (committedReloadFailure, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::committed_in_place_failure")
}

// Close takes over only after the Move owner has actually stopped. A
// placement published during cloning is not a destination worker.
func (c *Controller) CleanupRetainedMoveSource(sessionID string, operationID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::cleanup_retained_move_source")
}

func (c *Controller) SettleSupersededMoveForClose(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, beforeClose BeforeClose, settlement SuspendSettlement) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::settle_superseded_move_for_close")
}

// Returns the planned conversion when this move turns a local checkout
// into an isolated workspace, so the caller can describe it without
// reading Git a second time.
func (c *Controller) validateMoveDestinationPaths(source *core.SessionRecord, targetID string, executor core.CommandExecutor) (rawToWorkspaceConversion, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_destination_paths")
}

func (c *Controller) moveConfirmation(selection *core.MoveSelection, conversion *core.RawConversionPreview) (bool, []core.MaterializedQueuedPrompt, string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_confirmation")
}

func (c *Controller) moveConfigurationFingerprint(selection *core.MoveSelection) (string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_configuration_fingerprint")
}

func (c *Controller) validateMoveDestinationConfiguration(ctx context.Context, selection *core.MoveSelection, sourceHarness core.HarnessKind, operational *core.RelayOperationalState) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_destination_configuration")
}
