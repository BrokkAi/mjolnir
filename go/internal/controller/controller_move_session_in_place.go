// Port of mj-controller/src/controller/move_session/in_place.rs.

// Compatibility checks and notices for same-target in-place Move.

package controller

import (
	"context"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// User-facing refusal when a manual same-target Move targets a worker that
// predates Relay Protocol 93 (`RELAY_RETIRED_LOGIN_AND_CONTINUITY_PROTOCOL`).
func PreReleaseWorkerManualRefusal(sessionID string) l10n.Message {
	return l10n.Msg("this session's worker predates credential-preserving in-place Move (relay protocol 93). Restart the agent first; that restarts its worker and stops every process it is running. Then move. (Run `%s` or choose Restart agent in the UI.)",
		core.MjCommand("restart --session "+sessionID))
}

// Unattended reloads need a worker that checks for work at bridge retirement.
func PreReleaseWorkerQuotaNotice(sessionID string) l10n.Message {
	return l10n.Msg("automatic quota Move skipped for %s: this session's worker predates the final activity check for in-place Move (relay protocol %d required). Waiting for quota reset, or run `%s` first.",
		sessionID, core.RelayIdleMoveProtocol, core.MjCommand("restart --session "+sessionID))
}

// Only a worker that checks login recovery Moves, and for this harness names the
// login the retry is bound to, can carry the owed retry.
func PreReleaseWorkerLoginRecoveryNotice(sessionID string, harness core.HarnessKind) l10n.Message {
	return l10n.Msg("automatic login recovery Move skipped for %s: this session's worker predates the login recovery Move check (relay protocol %d required). Run `%s` first.",
		sessionID, harness.LoginRecoveryMoveProtocol(), core.MjCommand("restart --session "+sessionID))
}

// Format a deferred environment change notice for a same-target Move.
func DeferredEnvironmentChangeNotice(change string) l10n.Message {
	return l10n.Msg("%s takes effect when this session's environment is next recreated", change)
}

// Validate that a worker supports the requested in-place Move. harness is the
// session's: it decides the protocol a login recovery Move needs.
func EnsureWorkerSupportsInPlaceMove(sessionID string, harness core.HarnessKind, workerProtocol uint32, idleFor core.MovePurpose) error {
	if idleFor == core.MovePurposeQuotaRetry && workerProtocol < core.RelayIdleMoveProtocol {
		return l10n.NewError("%s", PreReleaseWorkerQuotaNotice(sessionID))
	}
	if idleFor == core.MovePurposeLoginRecovery && workerProtocol < harness.LoginRecoveryMoveProtocol() {
		return l10n.NewError("%s", PreReleaseWorkerLoginRecoveryNotice(sessionID, harness))
	}
	if workerProtocol < core.RelayRetiredLoginAndContinuityProtocol {
		return l10n.NewError("%s", PreReleaseWorkerManualRefusal(sessionID))
	}
	if idleFor != "" && workerProtocol < core.RelayIdleMoveProtocol {
		return l10n.NewError("this worker cannot check for new work during Move. Prepare Move again and confirm interruption")
	}
	return nil
}

// CheckMoveActivity binds the interruption warning to the same worker
// capability and activity checks at preparation and acceptance. Older
// in-place workers may interrupt work that starts during staging. automatic
// is the purpose of an unattended Move (quota_retry or login_recovery), or ""
// for a person's Move.
func CheckMoveActivity(preparation *core.MovePreparation, state *core.RelayOperationalState, harness core.HarnessKind, automatic core.MovePurpose) core.MovePurpose {
	purpose := core.MovePurposeManual
	if automatic != "" && preparation.InPlace && !preparation.CrossHarness {
		purpose = automatic
	}
	if preparation.InPlace && purpose == core.MovePurposeManual &&
		(state.RelayProtocolVersion == nil || *state.RelayProtocolVersion < core.RelayIdleMoveProtocol) {
		preparation.Active = true
	}
	preparation.Active = preparation.Active || !state.SafeToMove(harness, purpose)
	return purpose
}

// PrepareMoveWorker prepares, outside the session's admission, what an
// accepted Move asked its worker for through LifecycleWorker.Request: the wake
// of a parked session, a source checkpoint upgrade, or the Windows helper
// for staging memory or reading a committed launch after a daemon upgrade.
func (c *Controller) PrepareMoveWorker(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) *PreparedWorker {
	sessionID := operation.Selection.SessionID
	if session := c.State.Sessions.GetShared(sessionID); session != nil && session.State == core.SessionStateParked {
		return c.PrepareWake(ctx, sessionID, executor)
	}
	if !operation.InPlace {
		return c.PrepareSuspendUpgradeWorker(ctx, sessionID, executor)
	}
	backend, _, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	seed, err := workerstaging.PrepareWindowsMemorySeedRunner(executor, &backend)
	if err != nil {
		return &PreparedWorker{Err: err}
	}
	return &PreparedWorker{Backend: backend, Seed: seed}
}

// A surviving worker may predate the daemon's pinned Windows executable.
// Request publication only when the read proves the helper unavailable.
func (worker LifecycleWorker) moveLaunchReadError(err error) error {
	if !errors.Is(err, targets.ErrWindowsHelperUnavailable) {
		return err
	}
	if worker.Prepared != nil && worker.Prepared.Err != nil {
		return worker.Prepared.Err
	}
	if worker.Prepared == nil && worker.Request != nil {
		return worker.Request
	}
	return err
}

func (c *Controller) inPlaceMemorySeed(id string, worker LifecycleWorker) (*workerstaging.WindowsStoreRunner, error) {
	session := c.State.Sessions.GetShared(id)
	if session == nil || session.Target == nil {
		return nil, nil
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return nil, err
	}
	if !c.windowsMemorySeedNeeded(id, &backend) {
		return nil, nil
	}
	if worker.Prepared == nil {
		if worker.Request != nil {
			return nil, worker.Request
		}
		return nil, errors.New("in-place Move requires its Windows project memory helper to be prepared first")
	}
	if err := worker.Prepared.checkPlacement(backend, "session"); err != nil {
		return nil, err
	}
	return worker.Prepared.Seed, nil
}
