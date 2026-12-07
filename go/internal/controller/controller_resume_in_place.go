// Port of mj-controller/src/controller/resume/in_place.rs.

// Replacing only the harness of a session that keeps its environment.
//
// A move whose destination target, attached resources, and resource
// allocation are unchanged does not rebuild anything: the source is
// checkpointed and sealed but its target is kept (the record stays `Closing`
// with its target), and this module then takes the old harness out of that
// target and puts the new one in. The container or worker root, the
// workspace, untracked files, and any build caches survive.
// A compatible profile switch also keeps its executable and native home;
// only profile configuration and the relay continuation seed are replaced.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// What an in-place swap verified before it changes the record.
type inPlaceRestorePlan struct {
	verifiedArchive  verifiedResumeArchive
	transientArchive *checkpoint.TransientArchive
	mirrorMailbox    *struct {
		V0 core.CanonicalMailbox
		V1 uint64
	}
	resumeNotices       []string
	profile             core.HarnessProfile
	nativeContinuity    bool
	retainNative        bool
	targetTemplate      core.TargetTemplate
	previousProfileRoot string
}

type inPlaceRestoreMode interface{ isInPlaceRestoreMode() }

type inPlaceRestoreModeRestart struct{}

type inPlaceRestoreModeLegacyRecovery struct {
	restoreRepositories bool
}

func (inPlaceRestoreModeRestart) isInPlaceRestoreMode()        {}
func (inPlaceRestoreModeLegacyRecovery) isInPlaceRestoreMode() {}

type InPlaceRestartError interface{ isInPlaceRestartError() }

// The target was only read or probed; fallback can still destroy it.
type InPlaceRestartErrorPreflight struct {
	Value error
}

// A requested cancellation or daemon handoff stopped the operation.
type InPlaceRestartErrorCancelled struct {
	Value error
}

// The session record or worker root changed; keep the target for retry.
type InPlaceRestartErrorRestore struct {
	Value error
}

func (InPlaceRestartErrorPreflight) isInPlaceRestartError() {}
func (InPlaceRestartErrorCancelled) isInPlaceRestartError() {}
func (InPlaceRestartErrorRestore) isInPlaceRestartError()   {}

// Rust: `Debug::fmt` for `InPlaceRestartError`.
func InPlaceRestartErrorGoString(self InPlaceRestartError) string {
	panic("unported: mj-controller/src/controller/resume/in_place.rs InPlaceRestartError::fmt")
}

// Rust: `Display::fmt` for `InPlaceRestartError`.
func InPlaceRestartErrorError(self InPlaceRestartError) string {
	panic("unported: mj-controller/src/controller/resume/in_place.rs InPlaceRestartError::fmt")
}

// Rust: `Error::source` for `InPlaceRestartError`.
func InPlaceRestartErrorUnwrap(self InPlaceRestartError) error {
	panic("unported: mj-controller/src/controller/resume/in_place.rs InPlaceRestartError::source")
}

func (c *Controller) RestoreSessionInPlaceForRestart(ctx context.Context, sessionID string, profileID string, targetTemplateID string, executor core.CommandExecutor) (core.MaterializedSession, error, error) {
	panic("unported: mj-controller/src/controller/resume/in_place.rs Controller::restore_session_in_place_for_restart")
}

func (c *Controller) restoreLegacyContainer(ctx context.Context, sessionID string, restoreRepositories bool, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/resume/in_place.rs Controller::restore_legacy_container")
}

func (c *Controller) restoreSessionInPlaceWithMode(ctx context.Context, sessionID string, profileID string, targetTemplateID string, executor core.CommandExecutor, mode inPlaceRestoreMode) (core.MaterializedSession, error, error) {
	panic("unported: mj-controller/src/controller/resume/in_place.rs Controller::restore_session_in_place_with_mode")
}

// Everything an in-place swap checks before it changes the record. It
// reads the target but changes nothing on it.
func (c *Controller) planInPlaceRestore(previous *core.SessionRecord, profileID string, targetTemplateID string, executor core.CommandExecutor, mode inPlaceRestoreMode, syncExclusion *core.ProjectMemorySyncGuard) (inPlaceRestorePlan, error) {
	panic("unported: mj-controller/src/controller/resume/in_place.rs Controller::plan_in_place_restore")
}

// The Move owns this environment; cleanup may stop its worker, never retire
// its checkout or destroy the container. Error keeps ordinary recovery out.
func (c *Controller) retainFailedInPlaceMove(sessionID string, previous *core.SessionRecord, errorArg error) (error, error) {
	panic("unported: mj-controller/src/controller/resume/in_place.rs Controller::retain_failed_in_place_move")
}

func (c *Controller) retainFailedInPlaceMoveWithPersist(sessionID string, previous *core.SessionRecord, errorArg error, persist func(*core.SessionRecord) error) (error, error) {
	panic("unported: mj-controller/src/controller/resume/in_place.rs Controller::retain_failed_in_place_move_with_persist")
}

func (c *Controller) retainFailedInPlaceRestart(sessionID string, previous *core.SessionRecord, errorArg error) (error, error) {
	panic("unported: mj-controller/src/controller/resume/in_place.rs Controller::retain_failed_in_place_restart")
}

func (c *Controller) retainFailedInPlaceRestore(sessionID string, previous *core.SessionRecord, errorArg error, owner string, persist func(*core.SessionRecord) error) (error, error) {
	panic("unported: mj-controller/src/controller/resume/in_place.rs Controller::retain_failed_in_place_restore")
}
