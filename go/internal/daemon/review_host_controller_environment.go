// Port of mj-daemon/src/review_host/controller_environment.rs.

// The review host's environment in the daemon: reviews run against the
// controller's store and the daemon's own runtime state.

package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The production environment: the controller as it is on disk right now.
//
// It is reloaded per call rather than held, because a review is rare and the
// answer must reflect the config as it stands when the review starts -- the
// daemon reloads config.toml every 500 ms for the same reason.
//
// Rust derives: Default
type ControllerEnvironment struct {
	manager      *sessionruntime.SessionManagerControl
	runtimeField sharedReviewerRuntime
	// The daemon's gate for recovery copies and worker upgrades, which a
	// review waits behind instead of racing for the session's lease.
	Background *core.RecoveryGate
}

var _ reviewhost.ReviewEnvironment = (*ControllerEnvironment)(nil)

// The daemon installs its profile catalog after the review host starts.
type sharedProfileCatalog = *async.OnceLock[*profilecatalog.ProfileCatalog]

type sharedReviewerRuntime = *async.OnceLock[*RuntimeState]

// alternateError is Rust's `map_err(|error| format!("{error:#}"))`: the
// error's whole chain as one message, which is how the review host's
// environment reports a failure.
func alternateError(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(alternateText(err))
}

// subagentBackendOf is the daemon's profile service as the review code reads
// it: Rust coerces `Arc<ApiBackend>` to `Arc<dyn SubagentBackend>`.
//
// The declarations of ApiBackend (server_runtime_api.go, not yet filled in)
// still differ from server.SubagentBackend in about forty signatures, so the
// compiler cannot check the conversion yet; it is checked here, where a
// failure is reported to the review, until the ApiBackend units reconcile them.
func subagentBackendOf(backend *ApiBackend) (server.SubagentBackend, error) {
	asserted, ok := any(backend).(server.SubagentBackend)
	if !ok {
		return nil, errors.New("the reviewer profile service does not implement the sub-agent backend")
	}
	return asserted, nil
}

// reviewerStartWait is how long the environment waits for the daemon to
// install its runtime and its profile service after the review host starts
// (Rust's 10 second timeouts of `runtime` and `profile_backend`).
const reviewerStartWait = 10 * time.Second

// The daemon's reviewer profile service, once it has started.
func (c *ControllerEnvironment) profileBackend(ctx context.Context) (*ApiBackend, error) {
	runtimeArg, err := c.runtime(ctx)
	if err != nil {
		return nil, err
	}
	timed, cancel := context.WithTimeout(ctx, reviewerStartWait)
	defer cancel()
	for {
		if backend := runtimeArg.quotaReportBackend(); backend != nil {
			return backend, nil
		}
		select {
		case <-timed.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("reviewer profile service did not start")
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (c *ControllerEnvironment) runtime(ctx context.Context) (*RuntimeState, error) {
	timed, cancel := context.WithTimeout(ctx, reviewerStartWait)
	defer cancel()
	for {
		// Rust holds a `Weak` and reports a runtime that is gone; Go's
		// runtime lives as long as anything holds it.
		if runtimeArg, ok := c.runtimeField.Get(); ok {
			if runtimeArg == nil {
				return nil, errors.New("reviewer runtime stopped")
			}
			return runtimeArg, nil
		}
		select {
		case <-timed.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("reviewer runtime did not start")
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// Rust: `ReviewEnvironment::review_refusal`.
func (c *ControllerEnvironment) ReviewRefusal(sessionID string) error {
	controllerArg, err := controller.ControllerLoad()
	if err != nil {
		return alternateError(err)
	}
	session := controllerArg.State.Sessions.GetShared(sessionID)
	if session == nil {
		return fmt.Errorf("unknown session %s", core.RustDebugString(sessionID))
	}
	_, recordedPlain := session.ReviewUnavailable()
	// Sessions created before plain directories became an accepted project
	// shape have no snapshot to consult. Classify their current directory
	// when they still name a local bare target, so they cannot silently
	// bypass review either.
	legacyPlain := false
	if session.Project == nil {
		_, localBare := controllerArg.Config.Targets[session.TargetTemplateID].(core.TargetTemplateLocalBare)
		if localBare {
			if checkout, checkoutErr := controllerArg.State.Checkout(sessionID); checkoutErr == nil {
				if directory, ok := checkout.ProjectDirectory(); ok {
					resolved, resolveErr := core.ResolveLocalDirectory(directory, core.NewBoundedProcessExecutor(5*time.Second))
					if resolveErr != nil {
						return alternateError(resolveErr)
					}
					legacyPlain = resolved.IsPlain()
				}
			}
		}
	}
	if recordedPlain || legacyPlain {
		return errors.New("this session works in a directory without a committed Git checkout, so Mjolnir cannot capture changes to review")
	}
	return nil
}

// Rust: `ReviewEnvironment::reviewer_children`.
func (c *ControllerEnvironment) ReviewerChildren() ([]reviewhost.ReviewerChildRelation, error) {
	controllerArg, err := controller.ControllerLoad()
	if err != nil {
		return nil, alternateError(err)
	}
	var relations []reviewhost.ReviewerChildRelation
	for _, child := range controllerArg.State.Subagents.All() {
		if child.Kind != core.SubagentKindReviewer {
			continue
		}
		// Older releases suspended finished reviewers. Keep their transcripts.
		if record := controllerArg.State.Sessions.GetShared(child.ChildSessionID); record != nil && record.State == core.SessionStateStopped {
			continue
		}
		relations = append(relations, reviewhost.ReviewerChildRelation{
			ParentSessionID: child.ParentSessionID,
			RequestKey:      child.Kind.RequestKey(child.RequestKey),
			ChildSessionID:  child.ChildSessionID,
		})
	}
	return relations, nil
}

func (c *ControllerEnvironment) ReviewerOutcomes(sessionID, reviewID string) ([]core.ReviewerOutcomeSlot, error) {
	finished, err := store.FinishedReviewOf(sessionID, &reviewID)
	if err != nil || finished == nil {
		return nil, err
	}
	roles := make([]core.ReviewerOutcomeSlot, len(finished.Roles))
	for i, role := range finished.Roles {
		roles[i] = core.ReviewerOutcomeSlot{Role: role.Role, CommandID: role.CommandID, Outcome: role.Verdict}
	}
	return roles, nil
}

// Rust: `ReviewEnvironment::reviewer_child_standing`.
func (c *ControllerEnvironment) ReviewerChildStanding(child string) (reviewhost.ChildStanding, error) {
	var ended *l10n.Message
	record, err := store.LoadSessionRecord(child)
	if err != nil {
		return reviewhost.ChildStanding{}, alternateError(err)
	}
	switch {
	case record == nil:
		removed := l10n.MsgC("session end", "removed")
		ended = &removed
	case sessionruntime.SessionHasEnded(record.State):
		reason := record.State.EndWords()
		if record.LastError != nil {
			reason = l10n.Msg("%s: %s", reason, *record.LastError)
		}
		ended = &reason
	}
	report, err := store.LoadSubagentReport(child)
	if err != nil {
		return reviewhost.ChildStanding{}, alternateError(err)
	}
	return reviewhost.ChildStanding{Ended: ended, Handback: report.Handback}, nil
}

// Rust: `ReviewEnvironment::session_exists`.
func (c *ControllerEnvironment) SessionExists(sessionID string) (bool, error) {
	record, err := store.LoadSessionRecord(sessionID)
	if err != nil {
		return false, alternateError(err)
	}
	return record != nil, nil
}

// Rust: `ReviewEnvironment::register_child`.
func (c *ControllerEnvironment) RegisterChild(sessionID string, reviewer *reviewhost.ReviewerIdentity, role core.ReviewChildRole, prompt string, requestKey string, workingDirectory *string) (string, error) {
	child, err := c.registerChild(sessionID, reviewer, role, prompt, requestKey, workingDirectory)
	if err != nil {
		reviewer.Reservation.Release()
		return "", err
	}
	return child, nil
}

func (c *ControllerEnvironment) registerChild(sessionID string, reviewer *reviewhost.ReviewerIdentity, role core.ReviewChildRole, prompt string, requestKey string, workingDirectory *string) (string, error) {
	if runtimeArg, ok := c.runtimeField.Get(); ok && runtimeArg != nil {
		if gate := runtimeArg.borrowerRegistrationGate(sessionID); gate != nil {
			if _, acquired := gate.TryRLock(); !acquired {
				return "", errors.New(core.RepairRefusal(core.SubagentKindReviewer).Error())
			}
			defer gate.RUnlock()
		}
	}
	controllerArg, err := controller.ControllerLoad()
	if err != nil {
		return "", alternateError(err)
	}
	launch, err := controllerArg.ReviewerLaunchConfig(sessionID, reviewer.Profile, 0, nil)
	if err != nil {
		return "", alternateError(err)
	}
	launch.Role = role
	launch.Model = reviewer.Main.Model
	launch.Effort = reviewer.Main.Effort
	if reviewer.Main.FastMode {
		fast := true
		launch.FastMode = &fast
	}
	if c.manager == nil {
		return "", errors.New("review session manager is unavailable")
	}
	category := "reviewer"
	if role == core.ReviewChildRoleBriefWriter {
		category = "brief_writer"
	}
	var directory string
	if workingDirectory != nil {
		directory = *workingDirectory
	}
	child, err := controllerArg.RegisterSubagentWithManager(sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindReviewer,
		Orchestrator:        false,
		ReviewerLaunch:      &launch,
		ParentSessionID:     sessionID,
		TaskName:            "review",
		ProfileID:           reviewer.Profile,
		ExpectedHarness:     core.CloneHarness(reviewer.Harness),
		Model:               reviewer.Main.Model,
		Effort:              reviewer.Main.Effort,
		FastMode:            reviewer.Main.FastMode,
		WorkingDirectory:    directory,
		InitialPrompt:       prompt,
		RequestKey:          requestKey,
		ReportRoot:          nil,
		Category:            category,
	}, c.manager)
	if err != nil {
		return "", alternateError(err)
	}
	reviewer.Reservation.Commit(child.ChildSessionID)
	return child.ChildSessionID, nil
}

// Rust: `ReviewEnvironment::start_child`.
func (c *ControllerEnvironment) StartChild(ctx context.Context, child string) error {
	runtimeArg, err := c.runtime(ctx)
	if err != nil {
		return err
	}
	return alternateError(runtimeArg.startReviewerChild(ctx, child))
}

// Rust: `ReviewEnvironment::close_child`.
func (c *ControllerEnvironment) CloseChild(ctx context.Context, child string) error {
	runtimeArg, err := c.runtime(ctx)
	if err != nil {
		return err
	}
	// Cleanup is complete if the child is gone or was already suspended.
	if record, ok := runtimeArg.SessionRecord(child); !ok || record.State == core.SessionStateStopped {
		return nil
	}
	// A reviewer's verdict lives in the review's own state, and its
	// usage in the accounting table, so nothing needs the child's
	// session once its role has an outcome. Destroying it, rather
	// than suspending it, keeps finished reviewers from piling up as
	// sub-agents of the session that asked for the review.
	return alternateError(runtimeArg.destroyReviewerChild(ctx, child))
}

// Rust: `ReviewEnvironment::check`.
func (c *ControllerEnvironment) Check(sessionID string, profile string) error {
	controllerArg, err := controller.ControllerLoad()
	if err != nil {
		return alternateError(err)
	}
	reviewer, ok := controllerArg.Config.Profiles[profile]
	if !ok {
		return fmt.Errorf("code review needs a reviewer: [review] profile %s is not a profile in config.toml", core.RustDebugString(profile))
	}
	if !reviewer.Enabled {
		return fmt.Errorf("code review needs an enabled reviewer: [review] profile %s is disabled", core.RustDebugString(profile))
	}
	return validateReviewProfile(sessionID, controllerArg.State.Sessions.GetShared(sessionID), profile)
}

// Rust: `ReviewEnvironment::resolve`.
func (c *ControllerEnvironment) Resolve(ctx context.Context, handle *sessionruntime.ManagedSessionHandle, config core.ReviewConfig) ([]core.ResolvedReviewSettings, error) {
	backend, err := c.profileBackend(ctx)
	if err != nil {
		return nil, err
	}
	subagentBackend, err := subagentBackendOf(backend)
	if err != nil {
		return nil, err
	}
	return resolve(ctx, handle, &config, subagentBackend)
}

// Rust: `ReviewEnvironment::resolve_choice`.
func (c *ControllerEnvironment) ResolveChoice(ctx context.Context, sessionID string, choice core.SubagentChoice) (core.ResolvedReviewSettings, error) {
	backend, err := c.profileBackend(ctx)
	if err != nil {
		return core.ResolvedReviewSettings{}, err
	}
	subagentBackend, err := subagentBackendOf(backend)
	if err != nil {
		return core.ResolvedReviewSettings{}, err
	}
	return resolveChoice(ctx, server.CandidateHost{SessionID: sessionID}, subagentBackend, choice)
}

// Rust: `ReviewEnvironment::load_state`.
func (c *ControllerEnvironment) LoadState(sessionID string) (core.TurnReviewState, error) {
	state, err := store.TurnReviewState(sessionID)
	return state, alternateError(err)
}

// Rust: `ReviewEnvironment::save_state`.
func (c *ControllerEnvironment) SaveState(sessionID string, state *core.TurnReviewState, update *core.ReviewRunOverrideUpdate) error {
	return alternateError(store.SaveTurnReviewStateWithOverride(sessionID, state, update))
}

// Rust: `ReviewEnvironment::save_reviewer_outcome`.
func (c *ControllerEnvironment) SaveReviewerOutcome(sessionID string, state *core.TurnReviewState, reports []store.AcceptedReport) error {
	return alternateError(store.SaveReviewerOutcome(sessionID, state, reports))
}

// Rust: `ReviewEnvironment::close_review`.
func (c *ControllerEnvironment) CloseReview(sessionID string, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution) error {
	return alternateError(store.CloseTurnReviewState(sessionID, reviewID, state, resolution))
}

// Rust: `ReviewEnvironment::clear_interrupted`.
func (c *ControllerEnvironment) ClearInterrupted() ([]string, error) {
	sessions, err := store.ClearInterruptedTurnReviews()
	return sessions, alternateError(err)
}

// Rust: `ReviewEnvironment::active_groups`.
func (c *ControllerEnvironment) ActiveGroups() ([]reviewhost.SessionReviewRow, error) {
	groups, err := store.ActiveReviewGroups()
	if err != nil {
		return nil, alternateError(err)
	}
	rows := make([]reviewhost.SessionReviewRow, 0, len(groups))
	for _, group := range groups {
		rows = append(rows, reviewhost.SessionReviewRow{SessionID: group.SessionID, State: group.State})
	}
	return rows, nil
}

// Rust: `ReviewEnvironment::hold_background_work`.
//
// The caller bounds this wait by its preparation deadline. When the wait
// ends first, the caller drops the pending reservation and reports a
// refusal: a nil hold here is what it sees for an environment that holds
// nothing, and it checks its own deadline before using it.
func (c *ControllerEnvironment) HoldBackgroundWork(ctx context.Context, sessionID string, deadline time.Time) reviewhost.BackgroundHold {
	if c.Background == nil {
		return nil
	}
	reservation, err := c.Background.ReserveWhenIdle(ctx, sessionID)
	if err != nil {
		return nil
	}
	return reservation
}

func validateReviewProfile(sessionID string, session *core.SessionRecord, profile string) error {
	if session == nil {
		return fmt.Errorf("session %s is not in the controller store", core.RustDebugString(sessionID))
	}
	if session.Archived {
		return errors.New("this session is archived")
	}
	return nil
}

func (c *ControllerEnvironment) DeliverVerdict(sessionID, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution, events []core.MailboxEvent, runs []core.ReviewRunRecord) (map[string]core.ReviewChainState, error) {
	supportsCard := true
	r, hasRuntime := c.runtimeField.Get()
	if hasRuntime && r != nil {
		supportsCard = r.sessionSupportsReviewCheckinCard(sessionID)
	}
	changed, chains, err := store.DeliverReviewVerdict(sessionID, reviewID, state, resolution, events, supportsCard, runs)
	if err == nil && changed && hasRuntime && r != nil {
		r.publishRevision()
	}
	return chains, err
}
func (c *ControllerEnvironment) CommitSupervisorCheckin(sessionID string, state *core.TurnReviewState) ([]string, error) {
	return store.CommitSupervisorCheckin(sessionID, state)
}

func (c *ControllerEnvironment) RespondReviewCheckinDecision(in store.RespondDecisionInput, state *core.TurnReviewState) (store.RespondDecisionOutcome, error) {
	return store.RespondReviewCheckinDecision(in, state)
}

func (c *ControllerEnvironment) LoadDecisionCard(sessionID, decisionID string) (core.DecisionCard, bool, error) {
	card, err := store.LoadDecisionCard(sessionID, decisionID)
	if errors.Is(err, sql.ErrNoRows) {
		return card, false, nil
	}
	return card, err == nil, err
}
func (c *ControllerEnvironment) ProposeReviewCheckinDecision(in store.ProposeDecisionInput, root string, round uint32, state *core.TurnReviewState) (store.ProposeDecisionOutcome, error) {
	return store.ProposeReviewCheckinDecision(in, root, round, state)
}
func (c *ControllerEnvironment) WithdrawReviewCheckinDecision(sessionID, decisionID string, state *core.TurnReviewState) (store.WithdrawDecisionOutcome, error) {
	return store.WithdrawReviewCheckinDecision(sessionID, decisionID, state)
}
