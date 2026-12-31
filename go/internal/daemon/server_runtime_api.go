// Port of mj-daemon/src/server_runtime/api.rs.

// The daemon half of the documented HTTP API.
//
// `server::api` serves the `/api/v1` routes against the
// [`SubagentBackend`](crate::server::api::SubagentBackend) trait, so its
// route tests can use a fake. This module is the daemon's implementation.
//
// Every database read runs on `spawn_blocking`: the web server's handlers run
// on the async runtime, and a synchronous SQLite read on that thread would
// stall unrelated requests.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/githubwatch"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// The imports of the second half of this file (dmn-a2), kept apart so the
// first half's can change without touching them.
import (
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type delegationQueueConnecting struct{}

// Rust: `Display::fmt`.
func (d *delegationQueueConnecting) Error() string {
	return core.DelegationQueueConnecting
}

// Legacy constructor input. Startup state now comes from the durable owner;
// retain the argument so existing backend callers do not need a second path.
type SessionStateSource = func(string) (core.SessionState, bool)

// GithubSubscription is what a `gh_subscribe` call asks to follow.
//
//sumtype:decl
type GithubSubscription interface{ isGithubSubscription() }

// GithubSubscriptionItem follows one issue or pull request.
type GithubSubscriptionItem struct{ Target string }

// GithubSubscriptionQuery follows every new item that matches a GitHub search.
type GithubSubscriptionQuery struct {
	Query  string
	Follow bool
	// RequestID is the delegation request, which a replay repeats.
	RequestID string
}

func (GithubSubscriptionItem) isGithubSubscription()  {}
func (GithubSubscriptionQuery) isGithubSubscription() {}

// What the export operations need from the daemon beyond a session's live
// actor: the durable record, and a checkpoint on demand.
//
// It is a trait rather than the daemon runtime itself so the backend can be
// built in a test without one. Startup admission and status also go through
// this runtime, keeping their durable owner shared by every control surface.
type ExportRuntime interface {
	ProposeDecision(context.Context, store.ProposeDecisionInput) (store.ProposeDecisionOutcome, error)
	AppendDecisionContext(context.Context, store.AppendDecisionContextInput) (core.DecisionCard, error)
	WithdrawDecision(context.Context, string, string) (store.WithdrawDecisionOutcome, error)
	AskDecisionQuestion(context.Context, store.AskDecisionQuestionInput) (store.AskDecisionQuestionOutcome, error)
	RespondDecision(context.Context, store.RespondDecisionInput) (store.RespondDecisionOutcome, error)
	// (Rust provides a default body.)
	RecordSupervisorCheckin(sessionID string)
	// (Rust provides a default body.)
	SubmitHumanPrompt(ctx context.Context, handle *client.SessionHandle, commandID string, prompt []schema.ContentBlock, historyText *string) (uint64, error)
	// (Rust provides a default body.)
	CheckpointForExport(ctx context.Context, sessionID string) (controller.ExportSource, error)
	// ResumeWithoutRestore is RuntimeState.ResumeWithoutRestore.
	ResumeWithoutRestore(sessionID string, profileID *string, targetID string, projection *wiretypes.RuntimeProjection) (*core.SessionRecord, error)
	// StoppedCheckoutKept is controller.Controller.StoppedCheckoutKept for
	// the session's current record.
	StoppedCheckoutKept(ctx context.Context, sessionID string) (bool, error)
	// (Rust provides a default body.)
	SubscribeGithub(ctx context.Context, session string, subscription GithubSubscription, requestedAtMs int64) (any, error)
	// (Rust provides a default body.)
	UnsubscribeGithub(ctx context.Context, session string, subscriptionID string) (any, error)
	// (Rust provides a default body.)
	ListGithubSubscriptions(ctx context.Context, session string) (any, error)
	// Fetch `path` of `session` into `parent` entirely on one remote SSH host,
	// when both sessions run there. `Ok(None)` means they do not, so the caller
	// moves the payload through the daemon. On success: the destination
	// worker's `store-fetch` output.
	// (Rust provides a default body.)
	TryFetchSameHost(ctx context.Context, parent string, session string, path string) ([]byte, bool, error)
	// (Rust provides a default body.)
	DashboardBackend() (server.DashboardBackend, bool)
	// (Rust provides a default body.)
	StopViewerBackgroundTask(ctx context.Context, sessionID string, backgroundTaskID string) error
	// (Rust provides a default body.)
	PurgeUntracked(ctx context.Context, request server.PurgeUntrackedRequest, cancelled *atomic.Bool) (server.PurgeUntrackedResponse, error)
	// (Rust provides a default body.)
	ResolveSuspendBlockers(ctx context.Context, sessionID string) (core.ResolveSuspendBlockersResponse, error)
	// (Rust provides a default body.)
	SuspendPreflight(ctx context.Context, sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool) (core.SuspendPreflight, error)
	// (Rust provides a default body.)
	PreviewContainerUpgrade(ctx context.Context, sessionID string) (core.ContainerUpgradePreview, error)
	// (Rust provides a default body.)
	SetContainerSettings(ctx context.Context, sessionID string, settings core.ContainerSettingsChange) (core.ContainerUpgradePreview, bool, error)
	// (Rust provides a default body.)
	ProjectCatalog(ctx context.Context, refresh bool, retry bool) (core.ProjectCatalogView, error)
	// (Rust provides a default body.)
	PrepareMove(ctx context.Context, selection core.MoveSelection) (core.MovePreparation, error)
	// (Rust provides a default body.)
	CreateBundleFromSources(ctx context.Context, sources []string, discovered bool, creation *core.UpgradeWork) (controller.QuickBundleCreation, error)
	// (Rust provides a default body.)
	PushNotice(sessionID string, message l10n.Message)
	// PushNoticef is PushNotice for a notice each client's language words:
	// format and args are what l10n.F takes.
	PushNoticef(sessionID string, format l10n.Text, args ...any)
	// (Rust provides a default body.)
	WorkspaceAdmission(ctx context.Context, sessionID string, cancelled *atomic.Bool) (core.SessionAdmission, error)
	// (Rust provides a default body.)
	RequestReview(ctx context.Context, sessionID string, paths []string, defaultBase bool) (any, error)
	// (Rust provides a default body.)
	OverrideReview(ctx context.Context, sessionID string, path *string, overrides []core.ReviewOverride) (any, error)
	// (Rust provides a default body.)
	SetReviewBaseline(ctx context.Context, sessionID string, commit string, path *string) (any, error)
	// (Rust provides a default body.)
	SubagentConfig() core.SubagentConfig
	// GithubConfig is the daemon's current `[github]` settings: the source of
	// each session's GitHub token. A sync target built from other settings is
	// no longer current (pollableWorkerInputs.sessionConfigIsCurrent).
	GithubConfig() (core.GithubConfig, error)
	// (Rust provides a default body.)
	QuotaTelemetry() accounts.QuotaTelemetrySnapshot
	// (Rust provides a default body.)
	QuotaTelemetryStore() *accounts.QuotaTelemetryStore
	// (Rust provides a default body.)
	PowerRanking() accounts.PowerRankingSnapshot
	// (Rust provides a default body.)
	RecordPlacement(profileID string, category string)
	// Whether a child is still waiting for its review's verdict. A child's
	// handback or ended turn is not final while it is.
	// (Rust provides a default body.)
	ChildReview(ctx context.Context, childSessionID string) childReview
	// ChildReview, and when closed, a hold that keeps a review from opening
	// until release; call release after the settling action has committed.
	HoldChildSettlement(ctx context.Context, childSessionID string) (childReview, func())
	// (Rust provides a default body.)
	QueueStartup(ctx context.Context, sessionID string, groupID string, followup store.StartFollowup) error
	// Hold one peer message until `session_id` finishes starting. The default
	// has no startup queue, so a backend that can deliver the message now
	// must override this.
	// (Rust provides a default body.)
	QueueStartupSessionMessage(ctx context.Context, sessionID string, message queuedSessionMessage) error
	// (Rust provides a default body.)
	StartupStatus(ctx context.Context, sessionID string) (sessionruntime.StartStatus, error)
	// (Rust provides a default body.)
	StartupContext(ctx context.Context, sessionID string) (*string, sessionruntime.StartStatus, error)
	// (Rust provides a default body.)
	DismissStartupStatus(ctx context.Context, sessionID string, groupID *string) error
	// (Rust provides a default body.)
	CancelStartup(ctx context.Context, sessionID string) error
	// The in-memory record for a session, or `None` when the daemon holds
	// none.
	SessionRecord(sessionID string) (core.SessionRecord, bool)
	// CheckoutRecord is SessionRecord with whether the session has a live
	// checkout (core.SessionRecord.HasLiveCheckout), decided under the
	// configuration held in the same snapshot.
	CheckoutRecord(sessionID string) (record core.SessionRecord, live, found bool)
	CheckPushLifecycle(sessionID string) error
	// ObserveFailedCheckoutRead looks for a failed session's managed target
	// after a read of its checkout failed, and reports whether it recorded the
	// target as missing, so the session no longer has a live checkout.
	ObserveFailedCheckoutRead(ctx context.Context, sessionID string) bool
	// CandidatePlacement is what a candidate check for host reads, in one
	// snapshot.
	CandidatePlacement(host server.CandidateHost) (CandidatePlacing, error)
	// (Rust provides a default body.)
	RuntimeProjection() (wiretypes.RuntimeProjection, bool, error)
	// Whether a close the daemon admitted is still running for this session.
	//
	// The record alone cannot answer this: a close cancels the previous owner
	// of the session before it writes `Closing`, so between admission and that
	// write the record still says whatever it said. A backend without a daemon
	// has no close in flight.
	// (Rust provides a default body.)
	InProgressCloseKind(sessionID string) (core.CloseKind, bool)
	// (Rust provides a default body.)
	CloseIsRequested(sessionID string) bool
	// (Rust provides a default body.)
	WorkspaceSession(ctx context.Context, sessionID string) (sessionruntime.ManagedSessionHandle, error)
	// (Rust provides a default body.)
	SpawnSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error)
	ReplaySubagent(ctx context.Context, parent string, kind core.SubagentKind, key string) (*core.SubagentRecord, error)
	// (Rust provides a default body.)
	SpawnOrchestrator(ctx context.Context, parent string, request core.SubagentToolRequest, prepared *store.PreparedDelegation) (controller.OrchestratorRegistration, error)
	// (Rust provides a default body.)
	CloseOrchestrator(ctx context.Context, sessionID string) (any, error)
	// (Rust provides a default body.)
	CloseSubagentRequest(ctx context.Context, sessionID string, parent string, request string) error
	// (Rust provides a default body.)
	CloseSubagent(ctx context.Context, sessionID string) error
	// The child's record, whether it is parked or parking, and whether
	// a close is requested, read together under the owner lock.
	// A backend without a daemon parks nothing.
	// (Rust provides a default body.)
	ChildParkSnapshot(sessionID string) (core.SessionRecord, core.ChildLife, bool, bool)
	// Stop an idle child's worker and keep everything else, once its parent
	// has been told its turn ended (#1161).
	// (Rust provides a default body.)
	ParkSubagent(ctx context.Context, sessionID string, completedOrdinal uint64) (core.ParkOutcome, error)
	// Start a parked session's worker again. A session that is not parked needs
	// nothing.
	// (Rust provides a default body.)
	UnparkSession(ctx context.Context, sessionID string) error
	// Hold the session's park off while input for it is routed, from before
	// any wake until the input is in its outbox or worker; call the result
	// to release. A backend without a daemon parks nothing.
	HoldSessionInput(sessionID string) func()
	// Both of the above, for input that goes straight to the worker.
	EnsureSessionAwakeForInput(ctx context.Context, sessionID string) (release func(), err error)
	CancelOrWaitIdleAutoSuspend(ctx context.Context, sessionID string)
	// Refresh the daemon's shared workspace feed after a successful write.
	RefreshWorkspaces()
	// (Rust provides a default body.)
	CloseWorkspace(ctx context.Context, id string) error
	// (Rust provides a default body.)
	// (Rust provides a default body.)
	ListWorkspaceDrafts(ctx context.Context) ([]client.WorkspaceDrafts, error)
	// (Rust provides a default body.)
	RemoveProject(ctx context.Context, id string) error
	// (Rust provides a default body.)
	SessionWorkingContext(ctx context.Context, sessionID string) (client.SessionWorkingContext, bool, error)
	// (Rust provides a default body.)
	SessionGitStatus(ctx context.Context, sessionID string) (core.SessionGitStatus, bool, error)
	// (Rust provides a default body.)
	WikiSyncRequest(native bool) (history.SyncRequest, error)
	// (Rust provides a default body.)
	WikiSyncWatch(ctx context.Context, epoch string, after uint64) (client.WikiSyncStatus, error)
	// (Rust provides a default body.)
	WikiSearch(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error)
	// (Rust provides a default body.)
	WikiBrief(ctx context.Context, wikiID string, maxChars int) (string, bool, error)
	// (Rust provides a default body.)
	WikiHits(ctx context.Context, wikiID string, query string, contextMessages int, perMessageChars int, userOnly bool) (client.WikiHitTranscript, bool, error)
	// (Rust provides a default body.)
	WikiSession(ctx context.Context, wikiID string) (client.WikiSessionInfo, bool, error)
	// (Rust provides a default body.)
	WikiRestore(ctx context.Context, request client.WikiRestoreRequest) (client.RegisteredSession, bool, error)
	// Publish a dashboard request (`mj ui`) to the attached dashboards.
	// (Rust provides a default body.)
	RequestUI(body wiretypes.UiRequestBody) (wiretypes.UiRequestReceipt, error)
}

// Rust: `ExportRuntime::record_supervisor_checkin`.
func (r *RuntimeState) RecordSupervisorCheckin(sessionID string) {
	r.reviewHost.RecordSupervisorCheckin(sessionID)
}

// Rust: `ExportRuntime::submit_human_prompt`.
func (r *RuntimeState) SubmitHumanPrompt(ctx context.Context, handle *client.SessionHandle, commandID string, prompt []schema.ContentBlock, historyText *string) (uint64, error) {
	return r.submitHumanPrompt(ctx, handle.SessionID(), handle, commandID, prompt, historyText, nil)
}

// CheckpointForExport runs inside the blocking task that consumes the archive.
func (r *RuntimeState) CheckpointForExport(ctx context.Context, sessionID string) (controller.ExportSource, error) {
	return withStoredCopiesHeld(ctx, r, sessionID, (*controller.Controller).CheckpointForExport)
}

func (r *RuntimeState) StoppedCheckoutKept(ctx context.Context, sessionID string) (bool, error) {
	return apiBlocking(ctx, "check a stopped session's checkout", func() (bool, error) {
		return withStoredCopiesHeld(ctx, r, sessionID, func(current *controller.Controller, ctx context.Context, session *core.SessionRecord, _ *core.ProjectMemorySyncGuard) (bool, error) {
			return current.StoppedCheckoutKept(ctx, session)
		})
	})
}

// withStoredCopiesHeld reads the current session and excludes publication
// while work selects a recovery copy. Its caller runs on a blocking task.
func withStoredCopiesHeld[T any](ctx context.Context, r *RuntimeState, sessionID string, work func(*controller.Controller, context.Context, *core.SessionRecord, *core.ProjectMemorySyncGuard) (T, error)) (T, error) {
	var zero T
	slot := r.sessionGate().ProjectMemorySyncSlot(sessionID)
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		return zero, err
	}
	defer guard.Release()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	current := withOwner(r, func(owner *runtimeStateOwner) controller.Controller {
		held := owner.controller()
		return controller.Controller{Config: held.Config, State: held.State}
	})
	session, found := current.State.Sessions.Get(sessionID)
	if !found {
		return zero, errors.New("session disappeared during export")
	}
	return work(&current, ctx, &session, guard)
}

// Rust: `ExportRuntime::subscribe_github`.
func (r *RuntimeState) SubscribeGithub(ctx context.Context, session string, subscription GithubSubscription, requestedAtMs int64) (any, error) {
	var requestedAt *int64
	if requestedAtMs > 0 {
		requestedAt = &requestedAtMs
	}
	switch subscription := subscription.(type) {
	case GithubSubscriptionItem:
		subscribed, err := githubwatch.SubscribeSessionAt(ctx, r, session, subscription.Target, requestedAt)
		if err != nil {
			return nil, err
		}
		return subscribed, nil
	case GithubSubscriptionQuery:
		subscribed, err := githubwatch.SubscribeSessionQuery(ctx, r, session, subscription.Query, subscription.Follow, subscription.RequestID, requestedAt)
		if err != nil {
			return nil, err
		}
		return subscribed, nil
	}
	panic(fmt.Sprintf("unclassified GitHub subscription %T", subscription))
}

// Rust: `ExportRuntime::unsubscribe_github`.
func (r *RuntimeState) UnsubscribeGithub(ctx context.Context, session string, subscriptionID string) (any, error) {
	if err := githubwatch.UnsubscribeSessionQuery(session, subscriptionID); err != nil {
		return nil, err
	}
	return map[string]any{"unsubscribed": strings.TrimSpace(subscriptionID)}, nil
}

// Rust: `ExportRuntime::list_github_subscriptions`.
func (r *RuntimeState) ListGithubSubscriptions(ctx context.Context, session string) (any, error) {
	queries, err := githubwatch.ListSessionQueries(session)
	if err != nil {
		return nil, err
	}
	return map[string]any{"subscriptions": queries}, nil
}

// Rust: `ExportRuntime::try_fetch_same_host`.
func (r *RuntimeState) TryFetchSameHost(ctx context.Context, parent string, session string, path string) ([]byte, bool, error) {
	return tryTransferSameSSHHost(ctx, parent, session, path)
}

// Rust: `ExportRuntime::dashboard_backend`.
func (r *RuntimeState) DashboardBackend() (server.DashboardBackend, bool) {
	return r.asDashboardBackend(), true
}

// Rust: `ExportRuntime::stop_viewer_background_task`.
func (r *RuntimeState) StopViewerBackgroundTask(ctx context.Context, sessionID string, backgroundTaskID string) error {
	return r.stopViewerBackgroundTask(ctx, sessionID, backgroundTaskID)
}

// Rust: `ExportRuntime::purge_untracked`.
func (r *RuntimeState) PurgeUntracked(ctx context.Context, request server.PurgeUntrackedRequest, cancelled *atomic.Bool) (server.PurgeUntrackedResponse, error) {
	return r.purgeUntracked(ctx, request, cancelled)
}

// Rust: `ExportRuntime::resolve_suspend_blockers`.
func (r *RuntimeState) ResolveSuspendBlockers2(ctx context.Context, sessionID string) (core.ResolveSuspendBlockersResponse, error) {
	return r.ResolveSuspendBlockers(ctx, sessionID)
}

// Rust: `ExportRuntime::suspend_preflight`.
func (r *RuntimeState) SuspendPreflight2(ctx context.Context, sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool) (core.SuspendPreflight, error) {
	return r.SuspendPreflight(ctx, sessionID, dryRun, withoutCheckpoint, historyOnly)
}

// Rust: `ExportRuntime::preview_container_upgrade`.
func (r *RuntimeState) PreviewContainerUpgrade2(ctx context.Context, sessionID string) (core.ContainerUpgradePreview, error) {
	return r.PreviewContainerUpgrade(ctx, sessionID)
}

// Rust: `ExportRuntime::set_container_settings`.
func (r *RuntimeState) SetContainerSettings(ctx context.Context, sessionID string, settings core.ContainerSettingsChange) (core.ContainerUpgradePreview, bool, error) {
	result, err := r.setContainerSettings(ctx, sessionID, settings, nil)
	if result.preview != nil {
		return *result.preview, true, nil
	}
	return core.ContainerUpgradePreview{}, false, err
}

// Rust: `ExportRuntime::project_catalog`.
func (r *RuntimeState) ProjectCatalog2(ctx context.Context, refresh bool, retry bool) (core.ProjectCatalogView, error) {
	return r.ProjectCatalog(ctx, refresh, retry)
}

// Rust: `ExportRuntime::prepare_move`.
func (r *RuntimeState) PrepareMove(ctx context.Context, selection core.MoveSelection) (core.MovePreparation, error) {
	return r.PrepareMoveSession(ctx, selection)
}

// Rust: `ExportRuntime::push_notice`.
func (r *RuntimeState) PushNotice(sessionID string, message l10n.Message) {
	r.pushNoticeMsg(sessionID, message)
}

// PushNoticef is PushNotice for a notice each client's language words.
func (r *RuntimeState) PushNoticef(sessionID string, format l10n.Text, args ...any) {
	r.pushNoticef(sessionID, format, args...)
}

// Rust: `ExportRuntime::workspace_admission`.
func (r *RuntimeState) WorkspaceAdmission(ctx context.Context, sessionID string, cancelled *atomic.Bool) (core.SessionAdmission, error) {
	admission, err := r.sessionGate().EnterForegroundWithProgress(ctx, sessionID, "workspace file upload", cancelled.Load, r.sessionWait(sessionID))
	if err != nil {
		return core.SessionAdmission{}, err
	}
	// `SessionAdmission::Foreground(admission)` moves the admission: the
	// wrapper holds a new handle and the one it came from is given up.
	wrapped := admission.Admission()
	admission.Release()
	return wrapped, nil
}

// Rust: `ExportRuntime::request_review`.
func (r *RuntimeState) RequestReview(ctx context.Context, sessionID string, paths []string, defaultBase bool) (any, error) {
	var scope reviewhost.ReviewScope = reviewhost.ReviewScopeWorkingDirectory{}
	if len(paths) != 0 {
		scope = reviewhost.ReviewScopePaths{Paths: paths}
	}
	accepted, err := r.reviewHost.BeginPushWithBase(ctx, sessionID, scope, defaultBase)
	if err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			return nil, fmt.Errorf("request_review refused: %s", refusal.Message())
		}
		return nil, err
	}
	// The review is open in the host now. The host is the single
	// serialized publisher of `review_open`, so this waits through any
	// publication already in flight and for `true` to commit before
	// the caller can hand back.
	r.reviewHost.ConfirmReviewOpen(ctx, sessionID)
	return accepted, nil
}

// Rust: `ExportRuntime::override_review`.
func (r *RuntimeState) OverrideReview(ctx context.Context, sessionID string, path *string, overrides []core.ReviewOverride) (any, error) {
	overridden, err := r.reviewHost.OverridePush(ctx, sessionID, path, overrides)
	if err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			return nil, fmt.Errorf("override_review refused: %s", refusal.Message())
		}
		return nil, err
	}
	return overridden, nil
}

// Rust: `ExportRuntime::set_review_baseline`.
func (r *RuntimeState) SetReviewBaseline(ctx context.Context, sessionID string, commit string, path *string) (any, error) {
	moved, err := r.reviewHost.SetPushBase(ctx, sessionID, commit, path)
	if err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			return nil, fmt.Errorf("set_baseline refused: %s", refusal.Message())
		}
		return nil, err
	}
	return moved, nil
}

// Rust: `ExportRuntime::subagent_config`.
func (r *RuntimeState) GithubConfig() (core.GithubConfig, error) {
	type answer struct {
		github core.GithubConfig
		err    error
	}
	read := withOwner(r, func(owner *runtimeStateOwner) answer {
		// As credentialTargetIsCurrent: a store that could not be loaded
		// answers nothing.
		if err := owner.ensureAvailable(); err != nil {
			return answer{err: err}
		}
		return answer{github: owner.controller().Config.Github}
	})
	return read.github, read.err
}

func (r *RuntimeState) SubagentConfig() core.SubagentConfig {
	return withOwner(r, func(owner *runtimeStateOwner) core.SubagentConfig {
		config := owner.controller().Config.Subagents
		config.Primary = slices.Clone(config.Primary)
		config.Straightforward = slices.Clone(config.Straightforward)
		config.Subtle = slices.Clone(config.Subtle)
		config.Oracle = slices.Clone(config.Oracle)
		return config
	})
}

// Rust: `ExportRuntime::quota_telemetry`.
func (r *RuntimeState) QuotaTelemetry() accounts.QuotaTelemetrySnapshot {
	return r.quotaTelemetry.Snapshot()
}

// Rust: `ExportRuntime::quota_telemetry_store`.
func (r *RuntimeState) QuotaTelemetryStore() *accounts.QuotaTelemetryStore {
	return r.quotaTelemetry
}

// Rust: `ExportRuntime::power_ranking`.
func (r *RuntimeState) PowerRanking() accounts.PowerRankingSnapshot {
	return r.powerRanking.Snapshot()
}

// Rust: `ExportRuntime::record_placement`.
func (r *RuntimeState) RecordPlacement(profileID string, category string) {
	r.quotaTelemetry.RecordPlacement(profileID, category, int64(core.EpochSeconds()))
}

// Rust: `ExportRuntime::child_review`.
func (r *RuntimeState) ChildReview(ctx context.Context, childSessionID string) childReview {
	return r.childReview(ctx, childSessionID)
}

// Rust: `ExportRuntime::queue_startup`.
func (r *RuntimeState) QueueStartup(ctx context.Context, sessionID string, groupID string, followup store.StartFollowup) error {
	return r.queueAPIFollowup(ctx, sessionID, groupID, followup)
}

// Rust: `ExportRuntime::queue_startup_session_message`.
func (r *RuntimeState) QueueStartupSessionMessage(ctx context.Context, sessionID string, message queuedSessionMessage) error {
	return r.queueStartupSessionMessage(ctx, sessionID, message)
}

// Rust: `ExportRuntime::startup_status`.
func (r *RuntimeState) StartupStatus(ctx context.Context, sessionID string) (sessionruntime.StartStatus, error) {
	return loadStartupStatus(ctx, sessionID)
}

// Rust: `ExportRuntime::startup_context`.
func (r *RuntimeState) StartupContext(ctx context.Context, sessionID string) (*string, sessionruntime.StartStatus, error) {
	return loadStartupContext(ctx, sessionID)
}

// Rust: `ExportRuntime::dismiss_startup_status`.
func (r *RuntimeState) DismissStartupStatus(ctx context.Context, sessionID string, groupID *string) error {
	if groupID != nil {
		group := *groupID
		if _, err := apiBlocking(ctx, "dismiss completed startup status", func() (struct{}, error) {
			return struct{}{}, store.DismissStartupGroup(sessionID, group)
		}); err != nil {
			return err
		}
	}
	return nil
}

// Rust: `ExportRuntime::cancel_startup`.
func (r *RuntimeState) CancelStartup(ctx context.Context, sessionID string) error {
	return r.cancelAPIFollowup(ctx, sessionID)
}

// Rust: `ExportRuntime::session_record`.
func (r *RuntimeState) SessionRecord2(sessionID string) (core.SessionRecord, bool) {
	return r.SessionRecord(sessionID)
}

// Rust: `ExportRuntime::runtime_projection`.
func (r *RuntimeState) RuntimeProjection() (wiretypes.RuntimeProjection, bool, error) {
	projection, err := r.runtimePublication()
	if err != nil {
		return wiretypes.RuntimeProjection{}, false, err
	}
	return projection, true, nil
}

// Rust: `ExportRuntime::close_is_requested`.
func (r *RuntimeState) CloseIsRequested2(sessionID string) bool {
	return r.CloseIsRequested(sessionID)
}

// Rust: `ExportRuntime::workspace_session`.
func (r *RuntimeState) WorkspaceSession(ctx context.Context, sessionID string) (sessionruntime.ManagedSessionHandle, error) {
	return r.WorkspaceSessionHandle(ctx, sessionID)
}

// Rust: `ExportRuntime::spawn_subagent`.
func (r *RuntimeState) SpawnSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	return r.StartSubagentSession(ctx, request)
}

// Rust: `ExportRuntime::spawn_orchestrator`.
func (r *RuntimeState) SpawnOrchestrator(ctx context.Context, parent string, request core.SubagentToolRequest, prepared *store.PreparedDelegation) (controller.OrchestratorRegistration, error) {
	return r.startOrchestratorSession(ctx, parent, request, prepared)
}

// Rust: `ExportRuntime::close_orchestrator`.
func (r *RuntimeState) CloseOrchestrator(ctx context.Context, sessionID string) (any, error) {
	return r.closeOrchestrator(ctx, sessionID)
}

// Rust: `ExportRuntime::close_subagent_request`.
func (r *RuntimeState) CloseSubagentRequest2(ctx context.Context, sessionID string, parent string, request string) error {
	return r.CloseSubagentRequest(ctx, sessionID, parent, request)
}

// Rust: `ExportRuntime::close_subagent`.
func (r *RuntimeState) CloseSubagent(ctx context.Context, sessionID string) error {
	return r.SuspendSession(ctx, sessionID)
}

// Rust: `ExportRuntime::park_subagent`.
func (r *RuntimeState) ParkSubagent2(ctx context.Context, sessionID string, completedOrdinal uint64) (core.ParkOutcome, error) {
	return r.ParkSubagent(ctx, sessionID, completedOrdinal)
}

// Rust: `ExportRuntime::list_workspace_drafts`.
func (r *RuntimeState) ListWorkspaceDrafts(ctx context.Context) ([]client.WorkspaceDrafts, error) {
	return r.listWorkspaceDrafts(ctx)
}

// Rust: `ExportRuntime::remove_project`.
func (r *RuntimeState) RemoveProject2(ctx context.Context, id string) error {
	return r.RemoveProject(ctx, id)
}

// How long the working context and git status probes, and the target check
// after one of them fails, wait for their commands.
const (
	workingContextTimeout = 3 * time.Second
	gitStatusTimeout      = 8 * time.Second
)

// Rust: `ExportRuntime::session_working_context`.
func (r *RuntimeState) SessionWorkingContext(ctx context.Context, sessionID string) (client.SessionWorkingContext, bool, error) {
	current := withOwner(r, func(owner *runtimeStateOwner) controller.Controller {
		held := owner.controller()
		return controller.Controller{Config: held.Config, State: held.State}
	})
	type probed struct {
		context client.SessionWorkingContext
		found   bool
		unread  bool
	}
	result, err := apiBlocking(ctx, "session_working_context probe", func() (probed, error) {
		if !current.State.Sessions.ContainsKey(sessionID) {
			return probed{}, nil
		}
		executor := core.CancellableProcessExecutorWithTimeout(workingContextTimeout)
		working, unread, err := current.SessionWorkingContext(sessionID, executor)
		if err != nil {
			return probed{}, err
		}
		return probed{working, true, unread}, nil
	})
	if checkoutReadFailed(ctx, err, result.unread) {
		r.observeFailedCheckoutRead(ctx, sessionID, workingContextTimeout)
	}
	if err != nil {
		return client.SessionWorkingContext{}, false, err
	}
	return result.context, result.found, nil
}

// Rust: `ExportRuntime::session_git_status`.
func (r *RuntimeState) SessionGitStatus(ctx context.Context, sessionID string) (core.SessionGitStatus, bool, error) {
	current := withOwner(r, func(owner *runtimeStateOwner) controller.Controller {
		held := owner.controller()
		return controller.Controller{Config: held.Config, State: held.State}
	})
	type probed struct {
		status core.SessionGitStatus
		found  bool
		unread bool
	}
	result, err := apiBlocking(ctx, "session_git_status probe", func() (probed, error) {
		if !current.State.Sessions.ContainsKey(sessionID) {
			return probed{}, nil
		}
		executor := core.CancellableProcessExecutorWithTimeout(gitStatusTimeout)
		status, unread, err := current.SessionGitStatus(sessionID, executor)
		if err != nil {
			return probed{}, err
		}
		return probed{status, true, unread}, nil
	})
	if checkoutReadFailed(ctx, err, result.unread) {
		r.observeFailedCheckoutRead(ctx, sessionID, gitStatusTimeout)
	}
	if err != nil {
		return core.SessionGitStatus{}, false, err
	}
	return result.status, result.found, nil
}

// Rust: `ExportRuntime::wiki_sync_request`.
func (r *RuntimeState) WikiSyncRequest(native bool) (history.SyncRequest, error) {
	return r.wiki.RequestSync(native), nil
}

// Rust: `ExportRuntime::wiki_sync_watch`.
func (r *RuntimeState) WikiSyncWatch(ctx context.Context, epoch string, after uint64) (client.WikiSyncStatus, error) {
	return r.wiki.WatchAfter(ctx, epoch, after, func(d time.Duration) { server.RecordRequestWait(ctx, d) })
}

// Rust: `ExportRuntime::wiki_search`.
func (r *RuntimeState) WikiSearch2(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error) {
	return r.WikiSearch(ctx, query, limit, userOnly, recent, tab, importable...)
}

// Rust: `ExportRuntime::wiki_brief`.
func (r *RuntimeState) WikiBrief2(ctx context.Context, wikiID string, maxChars int) (string, bool, error) {
	return r.WikiBrief(ctx, wikiID, maxChars)
}

// Rust: `ExportRuntime::wiki_hits`.
func (r *RuntimeState) WikiHits2(ctx context.Context, wikiID string, query string, contextMessages int, perMessageChars int, userOnly bool) (client.WikiHitTranscript, bool, error) {
	return r.WikiHits(ctx, wikiID, query, contextMessages, perMessageChars, userOnly)
}

// Rust: `ExportRuntime::wiki_session`.
func (r *RuntimeState) WikiSession2(ctx context.Context, wikiID string) (client.WikiSessionInfo, bool, error) {
	return r.WikiSession(ctx, wikiID)
}

// Rust: `ExportRuntime::wiki_restore`.
func (r *RuntimeState) WikiRestore(ctx context.Context, request client.WikiRestoreRequest) (client.RegisteredSession, bool, error) {
	return r.RestoreWikiSession(ctx, request)
}

// Rust: `ExportRuntime::request_ui`.
func (r *RuntimeState) RequestUI(body wiretypes.UiRequestBody) (wiretypes.UiRequestReceipt, error) {
	return r.requestUI(body)
}

// How long one worker export command may run. A diff of a large checkout over
// SSH is slow; a target that has stopped answering must not hold the caller's
// HTTP request open indefinitely.
const exportTimeout time.Duration = 5 * 60 * time.Second

// How long a restarted sub-agent's session actor has to connect to the
// worker the restart already proved ready.
const unparkAttachTimeout time.Duration = 60 * time.Second

// The daemon accepted a parked child's wake, so its record is `Running` with
// a durable boot intent, but the session was not ready for a prompt within
// [`UNPARK_ATTACH_TIMEOUT`]. The child is still starting; the wake did not
// fail. A caller with a delivery deadline keeps waiting for readiness
// instead of reporting the delivery as failed (#1395).
type wakeNotReady struct {
	value string
}

// Rust: `Display::fmt`.
func (w *wakeNotReady) Error() string {
	return w.value
}

type launchBackend struct {
	config  *core.Config
	runtime *RuntimeState
}

// Only the request-local copy has a launch. Reports and reservations
// remain shared across concurrent requests.
func (a ApiBackend) forLaunch(r *RuntimeState, config *core.Config) *ApiBackend {
	a.launch = &launchBackend{config, r}
	return &a
}

// The backend the `/api/v1` routes drive sessions through.
type ApiBackend struct {
	launch *launchBackend
	// The trait's default bodies, for the methods ApiBackend does not
	// override (Rust's `impl SubagentBackend for ApiBackend`).
	server.SubagentBackendDefaults
	sessions       client.SessionControl
	bundleSlots    *async.Semaphore
	preflightSlots *async.Semaphore
	// The daemon operations the export path needs: session records, and the
	// checkpoint a bundle export is read from.
	exports ExportRuntime
	// Latest background-refreshed quota reports, used to rank configured
	// session and sub-agent profile choices without exposing credential
	// aliases to their callers.
	quotaReports      *async.Mutex[accounts.QuotaReportMap]
	quotaPublications *async.WatchReceiver[accounts.QuotaReportMap]
	quotaRefresh      *async.Unbounded[quotaRefreshIntent]
	// Profiles whose login the credential sync found refused; session and
	// sub-agent selection refuse them until their login file changes.
	rejectedLogins *sessionruntime.DeliveryRegistry
	// The capabilities user-facing selection and sub-agent operations use.
	// The catalogue discovers them in the background, so a call waits for a
	// profile the pass has not published instead of starting another probe.
	profileCatalogField *profilecatalog.ProfileCatalog
}

type childObservation struct {
	record *core.SessionRecord
	// life is nil for a child with no record.
	life   *core.ChildLife
	active bool
	view   *client.ManagedSessionView
}

// childLifecycleObservation is one lifecycle read for a child: the
// record and park life read together, and whether a close was
// requested at that moment. life is nil when the park snapshot did
// not know the child. A caller that decides visibility from this
// observation threads it into childSnapshotsWithDeliveries and its
// own rendering, so no second lifecycle read can pair states that
// never coexisted.
type childLifecycleObservation struct {
	record         *core.SessionRecord
	life           *core.ChildLife
	closeRequested bool
}

func (o childLifecycleObservation) isAutoSuspended() bool {
	return o.life != nil && (*o.life == core.ChildLifeAutoSuspended || *o.life == core.ChildLifeAutoSuspending)
}
func (o childLifecycleObservation) isTransparentlyParked() bool {
	return o.life != nil && o.life.IsTransparentlyParked()
}

type notificationChildSnapshot struct {
	relation    core.SubagentRecord
	progress    childProgress
	observation childLifecycleObservation
	record      *core.SessionRecord
	state       string
	output      *string
	finished    bool
	identity    *core.SubagentFinishIdentity
}

//sumtype:decl
type quotaRead interface{ isQuotaRead() }

type quotaReadReady struct {
	value wiretypes.ProfileQuota
}

type quotaReadPending struct {
	value quotaWait
}

func (quotaReadReady) isQuotaRead()   {}
func (quotaReadPending) isQuotaRead() {}

type quotaWait struct {
	receiver *async.WatchReceiver[accounts.QuotaReportMap]
}

func (q *quotaWait) wait(ctx context.Context) error {
	if err := q.receiver.Changed(ctx); err != nil {
		return fmt.Errorf("quota publication owner stopped before the profile was checked: %w", err)
	}
	return nil
}

// candidatePlacement is what a candidate check for host reads: the
// configuration that places launches, and the launch site host names. A host
// with no target chosen yet is checked by this machine's rules. The runtime
// that places the launch answers it (ExportRuntime.CandidatePlacement), not
// the profile catalogue's adopted copy of the configuration, which can lag
// behind a runtime or profile just added or edited; the catalogue answers only
// for capabilities.
//
// The workspace a profile drawn for host opens is the session's, read from
// the same snapshot, for a session host, and the one host describes for a
// new session. kind says whether a session host's draw is for that session
// itself or for a new child of it (resolveCandidateSite).
func (a *ApiBackend) candidatePlacement(host server.CandidateHost, kind candidateKind) (candidateCheck, error) {
	if p := host.Placed; p != nil {
		return candidateCheck{config: p.Config, site: p.Site, placed: true, bundle: p.Bundle, attached: p.Attached}, nil
	}
	var placing CandidatePlacing
	var err error
	if a.launch != nil && host.SessionID == "" {
		placing.Config = *a.launch.config
	} else {
		placing, err = a.exports.CandidatePlacement(host)
	}
	if err != nil {
		return candidateCheck{}, err
	}
	check := candidateCheck{config: placing.Config, bundle: placing.Bundle, attached: placing.Attached}
	if host.SessionID == "" {
		check.bundle, check.attached = host.Bundle(&check.config), host.HasAdditionalMounts
		if host.TargetTemplateID == "" {
			check.site = core.LaunchSite{OS: core.ThisMachineOS(), NoGithubCredentials: check.config.Github.WithholdsCredentials(host.NoGithubCredentials)}
			return check, nil
		}
		check.attached = core.AttachesDirectories(check.config.Targets[host.TargetTemplateID], host.HasAdditionalMounts)
	}
	site, err := resolveCandidateSite(host, kind, placing.Session, placing.Found, &check.config)
	if err != nil {
		return candidateCheck{}, err
	}
	check.site, check.placed = *site, true
	return check, nil
}

// candidateCheck is what filterEligibleProfiles checks profiles against: the
// configuration that places the launch, where it runs (placed when the host
// names a session or a target, not only this machine's rules), and the
// workspace it opens (bundle nil for a folder), as core.WorkspaceLaunchRefusal
// reads it.
type candidateCheck struct {
	config   core.Config
	site     core.LaunchSite
	placed   bool
	bundle   *core.ProjectBundle
	attached bool
}

// launchRefusal is why a launch of harness for this check's host would refuse
// it whatever the profile: the workspace it opens
// (core.WorkspaceLaunchRefusal) or, once the host names where it runs, that
// host's system (core.TargetLaunchRefusal).
func (c candidateCheck) launchRefusal(harness core.HarnessKind) (core.Refusal, bool) {
	if words, refused := core.WorkspaceLaunchRefusal(harness, c.bundle, c.attached); refused {
		return core.RefusalUnusableMsg(words).WithCode(core.WorkspaceLaunchRefusedCode), true
	}
	if c.placed {
		if words, refused := core.TargetLaunchRefusal(harness, c.site.OS); refused {
			return core.RefusalUnusableMsg(words), true
		}
	}
	return core.Refusal{}, false
}

// resolveCandidateSite is where a profile chosen for host runs, read from
// record (the session host.SessionID names, when found) and config, the
// configuration that places the launch. A session's site is its runtime as its
// launches use it; a template's is checked the way a launch from it is, so a
// turned-off or unknown runtime is refused with the reason the launch would
// give.
//
// Its GitHub credential policy is the one the launched session records. A
// session draw (configuredPool) relaunches the session itself, which keeps
// its record's; a sub-agent or reviewer draw on a session host launches a
// child, which also withholds credentials when the configuration does, as
// sub-agent registration records it.
func resolveCandidateSite(host server.CandidateHost, kind candidateKind, record core.SessionRecord, found bool, config *core.Config) (*core.LaunchSite, error) {
	if host.SessionID != "" {
		if !found {
			return nil, core.RefusalPreconditionf("Session %s is missing", host.SessionID)
		}
		runtime, err := record.TargetRuntimeSettings(config)
		if err != nil {
			return nil, err
		}
		withholds := record.NoGithubCredentials || host.NoGithubCredentials
		if kind != configuredPool {
			withholds = config.Github.WithholdsCredentials(withholds)
		}
		site, err := runtime.LaunchSite(withholds)
		if err != nil {
			return nil, err
		}
		return &site, nil
	}
	target, err := config.EnsureTargetEnabled(host.TargetTemplateID)
	if err != nil {
		return nil, err
	}
	site := core.TemplateSite(target)
	site.NoGithubCredentials = config.Github.WithholdsCredentials(host.NoGithubCredentials)
	return &site, nil
}

// CandidatePlacing is what a candidate check for a host reads: the
// configuration that places launches and, when the host names a session,
// that session's record (Found) and the workspace roots it opens
// (core.SessionRecord.WorkspaceRoots).
type CandidatePlacing struct {
	Config   core.Config
	Session  core.SessionRecord
	Found    bool
	Bundle   *core.ProjectBundle
	Attached bool
}

// CandidatePlacement reads the configuration, the session host names and
// its workspace in one owner snapshot. Resolving the site happens outside the
// lock, as a target's secret references may need reading.
func (r *RuntimeState) CandidatePlacement(host server.CandidateHost) (CandidatePlacing, error) {
	return withOwner2(r, func(owner *runtimeStateOwner) (CandidatePlacing, error) {
		ctl := owner.controller()
		placing := CandidatePlacing{Config: ctl.Config}
		record, found := ctl.State.Sessions.Get(host.SessionID)
		if !found {
			return placing, nil
		}
		checkout, err := ctl.State.Checkout(record.ID)
		if err != nil {
			return CandidatePlacing{}, err
		}
		placing.Session, placing.Found = record, true
		placing.Bundle, placing.Attached = candidateWorkspace(&record, checkout, &placing.Config)
		return placing, nil
	})
}

func candidateWorkspace(record *core.SessionRecord, checkout core.Checkout, config *core.Config) (*core.ProjectBundle, bool) {
	bundle, attached := record.WorkspaceRoots(checkout, config)
	if bundle != nil {
		// Read our own copy of the shared project snapshot outside the owner lock.
		copied := *bundle
		bundle = &copied
	}
	return bundle, attached
}

// filterEligibleProfiles partitions ids into eligible profiles and those
// unavailable (partitionEligibleProfiles). When every profile is refused for
// its harness with the same reason, the answer is that refusal; refusals that
// differ stay each profile's own reason, so none is hidden.
func (a *ApiBackend) filterEligibleProfiles(ctx context.Context, host server.CandidateHost, kind candidateKind, ids []struct {
	V0 string
	V1 core.HarnessKind
}) ([]struct {
	V0 string
	V1 core.HarnessKind
}, []accounts.UnavailableProfile, error) {
	eligible, unavailable, shared, err := a.partitionEligibleProfiles(ctx, host, kind, ids)
	if err != nil {
		return nil, nil, err
	}
	if shared != nil {
		return nil, unavailable, shared
	}
	return eligible, unavailable, nil
}

// sessionProfileEligible is whether a session draw for host would consider
// profileID: it comes from the same source as SessionProfileCandidates and
// passes the same checks (partitionEligibleProfiles). Discovery, quota and
// health, which the draw then weighs, are not asked.
func (a *ApiBackend) sessionProfileEligible(ctx context.Context, host server.CandidateHost, profileID string) (bool, error) {
	candidates, err := a.configuredCandidates()
	if err != nil {
		return false, err
	}
	index := slices.IndexFunc(candidates, func(candidate profilecatalog.ProfileCandidate) bool { return candidate.ID == profileID })
	if index < 0 {
		return false, nil
	}
	eligible, _, _, err := a.partitionEligibleProfiles(ctx, host, configuredPool, profileKindPairs(candidates[index:index+1]))
	return len(eligible) == 1, err
}

// partitionEligibleProfiles partitions ids into eligible profiles and those
// unavailable because the profile is no longer enabled or no longer has the
// harness the catalogue gave it, its harness cannot open the workspace host
// opens or launch on the system host runs on (candidateCheck.launchRefusal),
// its login was refused, the provider
// refuses the account until its owner verifies it, or a launch where host
// places it would refuse the profile itself (core.HarnessProfile.RefusalAt): a
// key or reference that runtime's system does not read, or a missing login
// file. shared is the refusal every profile shares when each was refused for
// its harness with the same reason, and nil otherwise. The file checks run on
// a blocking goroutine so they never hold up the caller's context.
func (a *ApiBackend) partitionEligibleProfiles(ctx context.Context, host server.CandidateHost, kind candidateKind, ids []struct {
	V0 string
	V1 core.HarnessKind
}) (eligible []struct {
	V0 string
	V1 core.HarnessKind
}, unavailable []accounts.UnavailableProfile, shared error, err error) {
	check, err := a.candidatePlacement(host, kind)
	if err != nil {
		return nil, nil, nil, err
	}
	placing, site := check.config, check.site
	type profileKind = struct {
		V0 string
		V1 core.HarnessKind
	}
	type pendingCheck struct {
		profileID string
		harness   core.HarnessKind
		profile   core.HarnessProfile
	}
	// launchErr is the refusal every profile refused so far shares, nil once
	// two differ.
	var launchErr *core.Refusal
	refusedCount := 0
	eligible = make([]profileKind, 0, len(ids))
	var toCheck []pendingCheck
	for _, id := range ids {
		profileID, harness := id.V0, id.V1
		// The profile comes from the same configuration as the site, so a
		// profile just edited is checked as it now is, and one whose harness
		// changed since the catalogue saw it is not drawn.
		profile, enabled := placing.EnabledProfile(profileID)
		if !enabled {
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: profileID, Reason: l10n.Msg("it is no longer an enabled profile")})
			continue
		}
		if profile.Kind != harness {
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: profileID, Reason: l10n.Msg("its harness changed from %s to %s", harness, profile.Kind)})
			continue
		}
		if refusal, refused := check.launchRefusal(profile.Kind); refused {
			if refusedCount == 0 {
				launchErr = &refusal
			} else if launchErr != nil && !launchErr.Equal(refusal) {
				launchErr = nil
			}
			refusedCount++
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: profileID, Reason: refusal.Words()})
			continue
		}
		if reason, refused := a.accountRefusal(profileID); refused {
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: profileID, Reason: reason})
			continue
		}
		toCheck = append(toCheck, pendingCheck{profileID, harness, profile})
	}
	if launchErr != nil && refusedCount == len(ids) {
		return nil, unavailable, *launchErr, nil
	}
	type checkedProfile struct {
		profileID string
		harness   core.HarnessKind
		missing   *l10n.Message
	}
	checked, err := core.SpawnBlockingIn(ctx, func() []checkedProfile {
		out := make([]checkedProfile, 0, len(toCheck))
		for _, pending := range toCheck {
			var missing *l10n.Message
			if refusal, refused := pending.profile.RefusalAt(pending.profileID, site); refused {
				reason := refusal.Words()
				missing = &reason
			}
			out = append(out, checkedProfile{pending.profileID, pending.harness, missing})
		}
		return out
	}).Join(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("profile login check task failed: %w", err)
	}
	for _, profile := range checked {
		if profile.missing != nil {
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: profile.profileID, Reason: *profile.missing})
		} else {
			eligible = append(eligible, profileKind{profile.profileID, profile.harness})
		}
	}
	return eligible, unavailable, nil, nil
}

// accountRefusal is why no launch may use profileID, wherever it runs: the
// provider refused its login, or holds its account until its owner verifies
// it. A draw leaves such a profile out (partitionEligibleProfiles), and a Move
// that would launch one is refused (controller.AccountHolds).
func (a *ApiBackend) accountRefusal(profileID string) (l10n.Message, bool) {
	rejected := a.rejectedLogins.Lock()
	reason, refused := rejected.RefusalWords(profileID)
	a.rejectedLogins.Unlock()
	if refused {
		return reason, true
	}
	reports := a.quotaReports.Lock()
	defer a.quotaReports.Unlock()
	publication, found := (*reports)[profileID]
	if !found {
		return l10n.Message{}, false
	}
	return publication.VerificationRefusalWords(profileID)
}

// accountHolds is the daemon's source of account holds for Move preparation,
// nil before the report backend is installed, when none can be known.
func (r *RuntimeState) accountHolds() controller.AccountHolds {
	if backend := r.quotaReportBackend(); backend != nil {
		return backend.accountRefusal
	}
	return nil
}

// addCandidate adds a profile whose choices are known to candidates. The
// publication that supplies its quota also decides whether it is offered, so
// a check that finished during discovery cannot leave the two disagreeing.
func addCandidate(candidates *accounts.SubagentCandidates, reports accounts.QuotaReportMap, health *accounts.ProfileHealth, config *core.Config, profileID string, harness core.HarnessKind, choices core.ProfileConfig) {
	candidate := accounts.SubagentCandidate{
		ProfileID: profileID,
		Harness:   harness,
		Choices:   choices,
		Unhealthy: map[string]accounts.Unhealthy{},
	}
	var publication *accounts.QuotaReportPublication
	if held, ok := reports[profileID]; ok {
		if reason, refused := held.VerificationRefusalWords(profileID); refused {
			candidates.Unavailable = append(candidates.Unavailable, accounts.UnavailableProfile{ProfileID: profileID, Reason: reason})
			return
		}
		publication = &held
		candidate.CacheIdentity = &held.CacheIdentity
	}
	candidate.Quota = accounts.CandidateQuotaFromPublication(publication, harness, int64(core.EpochSeconds()))
	now := time.Now()
	for _, model := range choices.Models {
		if mark := health.Unhealthy(profileID, model.Value, now); mark != nil {
			candidate.Unhealthy[model.Value] = *mark
		}
	}
	if profile, ok := config.EnabledProfile(profileID); ok {
		candidate.MayConsumeCredits = profile.LoadBalancingMayConsumeCredits
	}
	candidates.Offered = append(candidates.Offered, candidate)
}

func (a *ApiBackend) discoverProfileCandidates(ctx context.Context, host server.CandidateHost, ids []struct {
	V0 string
	V1 core.HarnessKind
}, candidateKind candidateKind) (accounts.SubagentCandidates, error) {
	var config core.Config
	var err error
	if a.launch != nil {
		config = *a.launch.config
	} else {
		config, err = a.profileCatalogField.Live()
	}
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	// A profile whose login the provider has refused or whose required
	// login file was removed would fail at launch, so exclude it before
	// discovery or cached capability lookup.
	eligible, unavailable, err := a.filterEligibleProfiles(ctx, host, candidateKind, ids)
	candidates := accounts.SubagentCandidates{Unavailable: unavailable}
	if err != nil {
		// A copied session can widen the pool. Keep each profile's reason
		// even if this subset shares a single launch refusal.
		return candidates, err
	}
	// One discovery per profile, so a profile whose harness cannot be
	// discovered drops out on its own instead of failing the whole answer.
	type discovered struct {
		choices core.ProfileConfig
		err     error
	}
	discoveries := make([]discovered, len(eligible))
	var group sync.WaitGroup
	for index, entry := range eligible {
		group.Add(1)
		go func() {
			defer group.Done()
			choices, err := a.profileChoices(ctx, entry.V0, nil, false)
			discoveries[index] = discovered{choices, err}
		}()
	}
	group.Wait()
	for _, discovery := range discoveries {
		if a.launch != nil && profilecatalog.IsStaleConfiguration(discovery.err) {
			a.launch.runtime.reloadAfterStaleConfiguration(ctx, discovery.err)
			return accounts.SubagentCandidates{}, discovery.err
		}
	}
	reports := a.quotaReports.Lock()
	defer a.quotaReports.Unlock()
	health := accounts.ProfileHealthShared()
	health.Lock()
	defer health.Unlock()
	for index, entry := range eligible {
		profileID, harness := entry.V0, entry.V1
		discovery := discoveries[index]
		if discovery.err != nil {
			slog.Warn("profile left out of model selection", "profile_id", profileID, "error", discovery.err)
			candidates.Unavailable = append(candidates.Unavailable, accounts.UnavailableProfile{ProfileID: profileID, Reason: discoveryFailureWords(discovery.err), DiscoveryFailed: profilecatalog.DiscoveryIsTransient(discovery.err)})
			continue
		}
		choices := discovery.choices
		addCandidate(&candidates, *reports, &health.Health, &config, profileID, harness, choices)
	}
	if len(candidates.Offered) == 0 && len(candidates.Unavailable) != 0 {
		return accounts.SubagentCandidates{}, noAvailableProfiles(candidateKind, candidates.Unavailable)
	}
	return candidates, nil
}

func (a *ApiBackend) reviewerCandidates(ctx context.Context, host server.CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	candidates, err := a.profileCatalogField.Candidates()
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	ids := make([]struct {
		V0 string
		V1 core.HarnessKind
	}, 0, len(candidates))
	for _, candidate := range candidates {
		if len(harnesses) > 0 && !slices.Contains(harnesses, candidate.Kind) {
			continue
		}
		ids = append(ids, struct {
			V0 string
			V1 core.HarnessKind
		}{candidate.ID, candidate.Kind})
	}
	return a.discoverProfileCandidates(ctx, host, ids, reviewerPool)
}

func (a *ApiBackend) startFollowupWithID(ctx context.Context, sessionID string, followup store.StartFollowup, groupID string) error {
	if followup.Model == nil && followup.Effort == nil && followup.Prompt == nil && !followup.FastMode {
		return nil
	}
	return a.exports.QueueStartup(ctx, sessionID, groupID, followup)
}

// Rust: `ApiBackend::new`.
func NewApiBackend(sessions client.SessionControl, sessionStates SessionStateSource, exports ExportRuntime) ApiBackend {
	return ApiBackend{
		sessions:       sessions,
		bundleSlots:    async.NewSemaphore(maxConcurrentBundleCreations),
		preflightSlots: async.NewSemaphore(maxConcurrentPreflights),
		exports:        exports,
		quotaReports:   async.NewMutex(accounts.QuotaReportMap{}),
		rejectedLogins: &sessionruntime.DeliveryRegistry{},
		// Nothing is adopted until the daemon hands its configuration
		// over, so a backend built without one — every test that does not
		// care about profiles — reports that `list_profiles` has nothing
		// to answer from instead of discovering on the call.
		profileCatalogField: profilecatalog.NewProfileCatalog(context.Background()),
	}
}

func (a *ApiBackend) withQuotaReports(quotaReports *async.Mutex[accounts.QuotaReportMap]) ApiBackend {
	a.quotaReports = quotaReports
	return *a
}

func (a *ApiBackend) withQuotaPublications(publications *async.WatchReceiver[accounts.QuotaReportMap]) ApiBackend {
	a.quotaPublications = publications
	return *a
}

func (a *ApiBackend) withQuotaRefresh(refresh *async.Unbounded[quotaRefreshIntent]) ApiBackend {
	a.quotaRefresh = refresh
	return *a
}

// Full poller-owned report, including model-scoped allowances omitted
// from user-facing quota projections.
func (a *ApiBackend) quotaReport(profileID string, wantedIdentity string) (quotaRead, error) {
	if a.quotaPublications == nil {
		return nil, errors.New("quota publication source is unavailable")
	}
	receiver := a.quotaPublications.Clone()
	// Inspect one versioned owner snapshot. A later publication wakes the
	// returned waiter even if it arrived before the wait started.
	current := receiver.BorrowAndUpdate()
	config, err := a.profileCatalogField.Live()
	if err != nil {
		return nil, err
	}
	if _, enabled := config.EnabledProfile(profileID); !enabled {
		return nil, fmt.Errorf("quota profile %s is missing or disabled", core.RustDebugString(profileID))
	}
	if publication, found := current[profileID]; found && publication.CacheIdentity == wantedIdentity {
		if report := publication.EffectiveReport(profileID); report != nil {
			return quotaReadReady{value: *report}, nil
		}
		return quotaReadPending{value: quotaWait{receiver: receiver}}, nil
	}
	if a.quotaRefresh == nil {
		return nil, errors.New("quota source reconciliation is unavailable")
	}
	if err := a.quotaRefresh.Send(quotaRefreshIntentReconcileSources{}); err != nil {
		return nil, errors.New("quota owner stopped before source reconciliation")
	}
	return quotaReadPending{value: quotaWait{receiver: receiver}}, nil
}

func (a *ApiBackend) WithRejectedLogins(rejectedLogins *sessionruntime.DeliveryRegistry) ApiBackend {
	a.rejectedLogins = rejectedLogins
	return *a
}

func (a *ApiBackend) WithProfileCatalog(profileCatalog *profilecatalog.ProfileCatalog) ApiBackend {
	a.profileCatalogField = profileCatalog
	return *a
}

func (a *ApiBackend) profileCatalog() *profilecatalog.ProfileCatalog {
	return a.profileCatalogField
}

// Durably claim a dispatched sub-agent request before any side effect.
//
// Claiming at the dispatcher's single pending-to-executing transition
// covers actions without side effects, which leave no row, too. A worker that has
// already withdrawn the request is reported as not claimed, and the
// caller retires it without executing anything.
func (a *ApiBackend) claimSubagentRequests(ctx context.Context, parent string, requestIDs []string) (client.SubagentRequestClaim, error) {
	handle, err := a.sessions.Session(ctx, parent)
	if err != nil {
		return client.SubagentRequestClaim{}, fmt.Errorf("session %s is not running: %w", parent, err)
	}
	return handle.ClaimSubagentRequests(ctx, requestIDs)
}

// Recover the immutable effect selection before doing any external work.
//
// `peer_accepted` says a colocated target worker already accepted this
// request before the daemon caught up. Its mailbox route must then be
// preserved even when the target's relay protocol is not published yet:
// otherwise the catch-up would submit a second turn under another command
// ID.
func (a *ApiBackend) executeSubagentToolDurableWithPeer(ctx context.Context, parent string, request core.SubagentToolRequest, peerAccepted core.PeerEvidence, peerEventKey *string) (delegationResult, error) {
	type loadedDelegation struct {
		prepared *store.PreparedDelegation
		result   *store.StoredDelegationResult
	}
	loaded, err := apiBlocking(ctx, "load delegation effect", func() (loadedDelegation, error) {
		prepared, result, err := store.LoadDelegation(parent, request.RequestID)
		return loadedDelegation{prepared, result}, err
	})
	if err != nil {
		return delegationResult{}, err
	}
	// An action without side effects has no effect to record: a daemon that
	// stops midway leaves nothing behind, and the request either runs again
	// or was withdrawn by its worker. Each run resolves a session prefix for
	// itself, since the caller saw nothing of an earlier one. A request an
	// older daemon recorded settles its row below.
	if loaded.prepared == nil && request.Action.SideEffectFree() {
		result := a.executeSubagentToolPrepared(ctx, parent, request, nil, nil, peerAccepted, peerEventKey)
		// The cancellation of this daemon is not the request's answer.
		if err := ctx.Err(); err != nil {
			return delegationResult{}, err
		}
		return delegationResult{result: result, persisted: false}, nil
	}
	var prepared store.PreparedDelegation
	if loaded.prepared != nil {
		if loaded.result != nil {
			switch loaded.prepared.Request.Action.(type) {
			case core.SubagentToolActionLegacyWaitAgents, core.SubagentToolActionLegacyAwaitChildren:
				retired, err := apiBlocking(ctx, "retire legacy wait", func() (*store.StoredDelegationResult, error) {
					return store.RetireLegacyWait(parent, request.RequestID)
				})
				if err != nil {
					return delegationResult{}, err
				}
				if retired == nil {
					return delegationResult{}, errors.New("legacy wait result disappeared before conversion")
				}
				return delegationResultFromStoredDelegationResult(*retired), nil
			default:
			}
			return delegationResultFromStoredDelegationResult(*loaded.result), nil
		}
		prepared = *loaded.prepared
	} else {
		if err := a.canonicalizeSubagentTarget(ctx, parent, &request); err != nil {
			return delegationResult{}, err
		}
		var turnTarget *string
		if _, isHandback := request.Action.(core.SubagentToolActionHandback); isHandback {
			turnTarget = request.OriginatingCommandID
		}
		prepared, err = apiBlocking(ctx, "prepare delegation effect", func() (store.PreparedDelegation, error) {
			return store.PrepareDelegation(parent, store.PreparedDelegation{Request: request, TurnTarget: turnTarget, Spawn: nil})
		})
		if err != nil {
			return delegationResult{}, err
		}
	}
	// A report already kept by the worker is final even while review recovery
	// is unavailable. Unsettled calls still pass through the review gate.
	var result core.SubagentToolResult
	var outcomeErr error
	settled := false
	if action, ok := prepared.Request.Action.(core.SubagentToolActionHandback); ok && prepared.TurnTarget != nil {
		relation, err := apiBlocking(ctx, "load sub-agent record", func() (*core.SubagentRecord, error) {
			return store.LoadSubagent(parent)
		})
		if err != nil {
			return delegationResult{}, err
		}
		if relation != nil && relation.HandbackTool {
			started := time.Now()
			handback := core.SubagentHandback{CommandID: *prepared.TurnTarget, Message: action.Message, RecordedAtMs: prepared.Request.CreatedAtMs}
			var delivered bool
			settled, delivered, prepared.HandbackJournalChecked, err = a.handbackFromJournal(ctx, parent, false, &handback)
			if err != nil {
				return delegationResult{}, err
			}
			if settled {
				outcome := handbackReply(delivered)
				logSubagentToolCall(parent, &prepared.Request, started, outcome, nil)
				result = subagentToolOutcomeResult(&prepared.Request, outcome, nil)
			}
		}
	}
	if !settled {
		// A new handback waits for the review host's answer. An unknown
		// state stays unanswered so the dispatcher retries it.
		review, hasReview, err := a.handbackReview(ctx, parent, &prepared.Request)
		if err != nil {
			return delegationResult{}, err
		}
		if hasReview && review == childReviewUnknown {
			return delegationResult{}, errors.New("the review host cannot yet say whether this child's review is open; the handback will be retried")
		}
		requestID := prepared.Request.RequestID
		resumed, err := apiBlocking(ctx, "mark delegation delivering", func() (bool, error) {
			return store.DelegationDelivering(parent, requestID)
		})
		if err != nil {
			return delegationResult{}, err
		}
		prepared.ExecutionResumed = resumed
		var handbackReview *childReview
		if hasReview {
			handbackReview = &review
		}
		result, outcomeErr = a.executeSubagentToolPreparedOutcome(ctx, parent, prepared.Request, &prepared, handbackReview, peerAccepted, peerEventKey)
	}
	// A retryable execution has no durable answer yet. Leave the request
	// queued so the dispatcher resumes the same effect with backoff.
	var retryable *retryableDelegationError
	if errors.As(outcomeErr, &retryable) {
		return delegationResult{}, outcomeErr
	}
	// Rust's task is dropped at the await a cancellation interrupts, so a
	// cancelled caller records nothing and the next daemon replays the request
	// from its durable effect. Here the cancellation came back as an error
	// result, which must not be stored as the request's answer.
	if err := ctx.Err(); err != nil {
		return delegationResult{}, err
	}
	storedResult := store.StoredDelegationResult{Result: result, ReportedFinishes: nil}
	if _, err := apiBlocking(ctx, "persist delegation result", func() (struct{}, error) {
		return struct{}{}, store.RecordStoredDelegationResult(parent, storedResult)
	}); err != nil {
		return delegationResult{}, err
	}
	return delegationResultFromStoredDelegationResult(storedResult), nil
}

// Store a resolved target in durable MCP requests so a replay does not
// reinterpret a prefix after the session set changes.
func (a *ApiBackend) canonicalizeSubagentTarget(ctx context.Context, parentSessionID string, request *core.SubagentToolRequest) error {
	var requestedID string
	switch action := request.Action.(type) {
	case core.SubagentToolActionSendMessage:
		requestedID = action.ChildSessionID
	case core.SubagentToolActionCloseAgent:
		requestedID = action.ChildSessionID
	case core.SubagentToolActionFetch:
		requestedID = action.SessionID
	default:
		return nil
	}
	_, childManagement := request.Action.(core.SubagentToolActionCloseAgent)
	resolved, err := apiBlocking(ctx, "resolve durable sub-agent target", func() (string, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return "", err
		}
		var scope targetResolutionScope = targetResolutionScopeAgentPeer{}
		if childManagement {
			scope = targetResolutionScopeAgentChild{owner: parentSessionID}
		}
		return resolveSessionTarget(&loaded.State, scope, requestedID)
	})
	if err != nil {
		// Keep refused requests in their original form so the normal
		// execution path can persist and return the same refusal.
		if _, refused := core.RefusalOf(err); refused {
			return nil
		}
		return err
	}
	switch action := request.Action.(type) {
	case core.SubagentToolActionSendMessage:
		action.ChildSessionID = resolved
		request.Action = action
	case core.SubagentToolActionCloseAgent:
		action.ChildSessionID = resolved
		request.Action = action
	case core.SubagentToolActionFetch:
		action.SessionID = resolved
		request.Action = action
	case core.SubagentToolActionReadRemote, core.SubagentToolActionListProfiles, core.SubagentToolActionSubscribeGithub, core.SubagentToolActionRequestReview,
		core.SubagentToolActionUnsubscribeGithub, core.SubagentToolActionListGithubSubscriptions,
		core.SubagentToolActionAskOracle, core.SubagentToolActionOverrideReview, core.SubagentToolActionSetReviewBaseline,
		core.SubagentToolActionSpawn, core.SubagentToolActionSpawnOrchestrator, core.SubagentToolActionListAgents,
		core.SubagentToolActionListTargets, core.SubagentToolActionSendInput, core.SubagentToolActionLegacyWaitAgents,
		core.SubagentToolActionLegacyAwaitChildren, core.SubagentToolActionLegacyInterruptAgent, core.SubagentToolActionHandback, core.SubagentToolActionProposeDecision, core.SubagentToolActionAppendDecisionContext, core.SubagentToolActionWithdrawDecision:
		panic("only target-bearing actions are canonicalized")
	default:
		panic(fmt.Sprintf("unclassified subagent tool action %T", action))
	}
	return nil
}

// Whether the child's worker still queues a handback the daemon has not
// executed, by the rule child completion uses. A child that is not live
// has published no queue, so nothing of its is pending here.
func (a *ApiBackend) childHandbackPending(ctx context.Context, childID string) (bool, error) {
	handle, err := a.sessions.Session(ctx, childID)
	if err != nil {
		return false, nil
	}
	view := handle.View()
	observation, found := sessionruntime.DelegationObservationFromView(&view)
	if !found {
		return false, nil
	}
	return handbackPending(ctx, childID, observation)
}

// For an ordinary worker child's handback, whether its review is open,
// asked once so the decision rests on one answer. `None` for any other
// action and for reviewers and oracles, which have no review of their
// own and so never wait for the review host.
func (a *ApiBackend) handbackReview(ctx context.Context, requester string, request *core.SubagentToolRequest) (childReview, bool, error) {
	if _, isHandback := request.Action.(core.SubagentToolActionHandback); !isHandback {
		return childReviewClosed, false, nil
	}
	relation, err := apiBlocking(ctx, "load sub-agent kind", func() (*core.SubagentRecord, error) {
		return store.LoadSubagent(requester)
	})
	if err != nil {
		return childReviewClosed, false, err
	}
	if relation == nil || relation.Kind != core.SubagentKindWorker {
		return childReviewClosed, false, nil
	}
	return a.exports.ChildReview(ctx, requester), true, nil
}

// logSubagentToolCall writes the one line every executed session tool call
// leaves in the daemon log: the tool, the calling session, how long the daemon
// took and whether it succeeded. It is the single place for this, so a tool
// added to the dispatch is logged without further work. Tool calls are made by
// models, a few per turn at most, so Info is the level; the line carries no
// arguments and no result, which can hold prompts, messages and file text.
// A call that returns a stored result executes nothing and is not logged here.
func logSubagentToolCall(sessionID string, request *core.SubagentToolRequest, started time.Time, outcome any, outcomeErr error) {
	attributes := []any{
		"tool", core.SubagentToolActionToolName(request.Action),
		"session_id", sessionID,
		"request_id", request.RequestID,
		"duration_ms", time.Since(started).Milliseconds(),
	}
	if outcomeErr != nil {
		attributes = append(attributes, "outcome", "error", "error", errorChainText(outcomeErr))
	} else {
		attributes = append(attributes, "outcome", "ok")
		// A listing's size says how much work it did; the other tools return
		// no collection worth counting.
		if _, isListing := request.Action.(core.SubagentToolActionListAgents); isListing {
			if listing, ok := outcome.(jsonvalue.Object); ok {
				if agents, found := listing.Get("agents"); found {
					if entries, ok := agents.([]any); ok {
						attributes = append(attributes, "agents", len(entries))
					}
				}
			}
		}
	}
	slog.Info("session tool call", attributes...)
}

func (a *ApiBackend) executeSubagentToolPrepared(ctx context.Context, parentSessionID string, request core.SubagentToolRequest, prepared *store.PreparedDelegation, handbackReview *childReview, peerAccepted core.PeerEvidence, peerEventKey *string) core.SubagentToolResult {
	result, _ := a.executeSubagentToolPreparedOutcome(ctx, parentSessionID, request, prepared, handbackReview, peerAccepted, peerEventKey)
	return result
}

// retryableDelegationError leaves a durable request queued for another attempt.
type retryableDelegationError struct{ err error }

func (e *retryableDelegationError) Error() string { return e.err.Error() }
func (e *retryableDelegationError) Unwrap() error { return e.err }

// Handoff refusals at replay-safe delegation boundaries leave the request queued.
func retryDelegationAfterHandoff(err error) error {
	if isUpgradeHandoffRefusal(err) {
		return &retryableDelegationError{err}
	}
	return err
}

// executeSubagentToolPreparedOutcome is executeSubagentToolPrepared that also
// returns the action's own error, so a durable caller can tell an answer
// from an outcome that is not known yet.
func (a *ApiBackend) executeSubagentToolPreparedOutcome(ctx context.Context, parentSessionID string, request core.SubagentToolRequest, prepared *store.PreparedDelegation, handbackReview *childReview, peerAccepted core.PeerEvidence, peerEventKey *string) (core.SubagentToolResult, error) {
	started := time.Now()
	outcome, outcomeErr := a.executeSubagentToolInner(ctx, parentSessionID, &request, prepared, handbackReview, peerAccepted, peerEventKey)
	logSubagentToolCall(parentSessionID, &request, started, outcome, outcomeErr)
	return subagentToolOutcomeResult(&request, outcome, outcomeErr), outcomeErr
}

func subagentToolOutcomeResult(request *core.SubagentToolRequest, outcome any, outcomeErr error) core.SubagentToolResult {
	var childSessionID, kind string
	switch action := request.Action.(type) {
	case core.SubagentToolActionSendInput:
		childSessionID, kind = action.ChildSessionID, "input"
	case core.SubagentToolActionSendMessage:
		childSessionID, kind = action.ChildSessionID, "message"
	default:
	}
	if kind != "" {
		var value *jsonvalue.Object
		isError := false
		if outcomeErr != nil {
			isError = true
			via := "turn"
			var failure *inputDeliveryFailure
			if errors.As(outcomeErr, &failure) {
				via = failure.Via
			}
			value = &jsonvalue.Object{
				{Key: "status", Value: "failed"},
				{Key: "via", Value: via},
				{Key: "error", Value: errorChainText(outcomeErr)},
			}
		} else {
			value = apiValueObject(outcome)
		}
		resultSessionID := childSessionID
		if kind == "message" && !isError {
			if member, found := value.Get("child_session_id"); found {
				if text, ok := member.(string); ok {
					resultSessionID = text
				}
			} else if member, found := value.Get("session_id"); found {
				if text, ok := member.(string); ok {
					resultSessionID = text
				}
			}
		}
		value.Set("child_session_id", resultSessionID)
		value.Set("request_id", request.RequestID)
		value.Set("created_at_ms", request.CreatedAtMs)
		value.Set("kind", kind)
		message, err := core.SerdeJSON(value)
		if err != nil {
			panic(fmt.Sprintf("a JSON value always encodes: %v", err))
		}
		return core.SubagentToolResult{
			RequestID:     request.RequestID,
			CompletedAtMs: core.EpochMillis(),
			IsError:       isError,
			Message:       string(message),
		}
	}
	if outcomeErr != nil {
		return core.SubagentToolResult{
			RequestID:     request.RequestID,
			CompletedAtMs: core.EpochMillis(),
			IsError:       true,
			Message:       errorChainText(outcomeErr),
		}
	}
	// The parent's MCP server parses a listing and lays it out again, so
	// indentation would only fill the relay frame (#1871).
	encode := core.SerdeJSONPretty
	if _, listing := request.Action.(core.SubagentToolActionListAgents); listing {
		encode = core.SerdeJSON
	}
	message, err := encode(outcome)
	if err != nil {
		compact, compactErr := core.SerdeJSON(outcome)
		if compactErr != nil {
			panic(fmt.Sprintf("a JSON value always encodes: %v", compactErr))
		}
		message = compact
	}
	return core.SubagentToolResult{
		RequestID:     request.RequestID,
		CompletedAtMs: core.EpochMillis(),
		IsError:       false,
		Message:       string(message),
	}
}

func (a *ApiBackend) executeSubagentToolInner(ctx context.Context, parentSessionID string, request *core.SubagentToolRequest, prepared *store.PreparedDelegation, handbackReview *childReview, peerAccepted core.PeerEvidence, peerEventKey *string) (any, error) {
	requestCreatedAtMs := request.CreatedAtMs
	switch action := request.Action.(type) {
	case core.SubagentToolActionSubscribeGithub:
		var subscription GithubSubscription
		switch {
		case action.Target != nil && action.Query == nil:
			subscription = GithubSubscriptionItem{Target: *action.Target}
		case action.Target == nil && action.Query != nil:
			subscription = GithubSubscriptionQuery{Query: *action.Query, Follow: action.Follow, RequestID: request.RequestID}
		default:
			return nil, errors.New("gh_subscribe needs exactly one of target or query")
		}
		return a.exports.SubscribeGithub(ctx, parentSessionID, subscription, requestCreatedAtMs)
	case core.SubagentToolActionUnsubscribeGithub:
		return a.exports.UnsubscribeGithub(ctx, parentSessionID, action.SubscriptionID)
	case core.SubagentToolActionListGithubSubscriptions:
		return a.exports.ListGithubSubscriptions(ctx, parentSessionID)
	case core.SubagentToolActionFetch:
		return a.executeFetch(ctx, parentSessionID, &action)
	case core.SubagentToolActionReadRemote:
		return a.executeReadRemote(ctx, &action)
	case core.SubagentToolActionRequestReview:
		return a.exports.RequestReview(ctx, parentSessionID, action.Paths, action.DefaultBase)
	case core.SubagentToolActionAskOracle:
		return a.askOracle(ctx, parentSessionID, request, prepared, action.Message)
	case core.SubagentToolActionOverrideReview:
		return a.exports.OverrideReview(ctx, parentSessionID, action.Path, action.Overrides)
	case core.SubagentToolActionSetReviewBaseline:
		return a.exports.SetReviewBaseline(ctx, parentSessionID, action.Commit, action.Path)
	case core.SubagentToolActionListProfiles:
		return nil, errors.New("list_profiles is no longer available")
	case core.SubagentToolActionSpawn:
		return a.executeSpawn(ctx, parentSessionID, request, prepared, &action)
	case core.SubagentToolActionSpawnOrchestrator:
		registered, err := a.exports.SpawnOrchestrator(ctx, parentSessionID, *request, prepared)
		if err != nil {
			return nil, retryDelegationAfterHandoff(err)
		}
		relation := registered.Relation
		reply := jsonvalue.Object{
			{Key: "child_session_id", Value: relation.ChildSessionID},
			{Key: "task_name", Value: relation.TaskName},
			{Key: "name", Value: relation.TaskName},
			{Key: "profile_id", Value: relation.ProfileID},
			{Key: "model", Value: optionalValue(relation.Model)},
			{Key: "effort", Value: optionalValue(relation.Effort)},
		}
		if notice := registered.ProjectNoticeWords; notice != nil {
			reply.Set("notice", notice.English())
		}
		return reply, nil
	case core.SubagentToolActionListTargets:
		projection, found, err := a.exports.RuntimeProjection()
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errors.New("target listing is unavailable")
		}
		return listTargets(&projection, parentSessionID, core.EpochSeconds())
	case core.SubagentToolActionListAgents:
		return a.executeListAgents(ctx, parentSessionID, action)
	case core.SubagentToolActionSendInput:
		if err := a.requireOwnedChild(ctx, parentSessionID, action.ChildSessionID); err != nil {
			return nil, err
		}
		delivery, err := a.deliverToOwnChild(ctx, action.ChildSessionID, action.Message, request.RequestID, requestCreatedAtMs, peerAccepted)
		if err != nil {
			return nil, err
		}
		if delivery.TurnID != nil {
			child, ordinal := delivery.SessionID, *delivery.TurnID
			if _, err := apiBlocking(ctx, "record legacy sub-agent prompt", func() (struct{}, error) {
				return struct{}{}, store.RecordSubagentPrompt(child, ordinal)
			}); err != nil {
				return nil, err
			}
		}
		return subagentMessageResult(ctx, delivery, request.RequestID)
	case core.SubagentToolActionSendMessage:
		delivery, err := a.deliverSessionMessageWithPeerEventKey(ctx, parentSessionID, action.ChildSessionID, action.Message, request.RequestID, requestCreatedAtMs, peerAccepted, peerEventKey)
		if err != nil {
			return nil, err
		}
		return subagentMessageResult(ctx, delivery, request.RequestID)
	case core.SubagentToolActionLegacyWaitAgents, core.SubagentToolActionLegacyAwaitChildren:
		return jsonvalue.Object{
			{Key: "status", Value: "reports_arrive_as_messages"},
			{Key: "next_action", Value: core.ReportNotificationNextAction},
		}, nil
	case core.SubagentToolActionLegacyInterruptAgent:
		return nil, errors.New("the legacy interrupt action is no longer supported; use send_message")
	case core.SubagentToolActionCloseAgent:
		childSessionID, err := a.resolveOwnedChild(ctx, parentSessionID, action.ChildSessionID)
		if err != nil {
			return nil, err
		}
		ownsEnvironment, err := apiBlocking(ctx, "read child environment ownership", func() (bool, error) {
			return store.SessionOwnsEnvironment(childSessionID)
		})
		if err != nil {
			return nil, err
		}
		if action.DryRun {
			// A dry-run close changes nothing and admits no lifecycle. It
			// reports the route a real close takes (controller.CloseRouteFor on
			// the durable record) and, for the graceful route, the
			// suspend preflight `mj suspend --dry-run` prints. The other
			// routes report only their name: interrupted-close recovery
			// may only clean up a target whose checkout is already gone,
			// and whether it captures again depends on recovery state the
			// route does not show. The preview does not describe routes in
			// prose: what each one does is the close's to say.
			record, err := apiBlocking(ctx, "read child for close preview", func() (*core.SessionRecord, error) {
				return store.ReadDurableSessionRecord(childSessionID)
			})
			if err != nil {
				return nil, err
			}
			if record == nil {
				return nil, fmt.Errorf("unknown session %s", childSessionID)
			}
			route := controller.CloseRouteFor(record, ownsEnvironment)
			response := jsonvalue.Object{
				{Key: "child_session_id", Value: childSessionID},
				{Key: "closed", Value: false},
				{Key: "dry_run", Value: true},
				{Key: "route", Value: route.String()},
			}
			switch route {
			case controller.CloseRouteGraceful:
				preflight, err := a.exports.SuspendPreflight(ctx, childSessionID, true, false, false)
				if err != nil {
					return nil, err
				}
				response.Set("preflight", *apiValueObject(preflight))
			case controller.CloseRouteBorrower, controller.CloseRouteRecoverInterrupted, controller.CloseRouteSettleWithoutCheckpoint, controller.CloseRouteDeferredCleanup, controller.CloseRouteDone:
			}
			return response, nil
		}
		if ownsEnvironment {
			result, err := a.exports.CloseOrchestrator(ctx, childSessionID)
			if err != nil {
				return nil, parentUnsealedMoveGuidance(ctx, childSessionID, err)
			}
			return result, nil
		}
		var closeErr error
		if prepared != nil {
			closeErr = a.exports.CloseSubagentRequest(ctx, childSessionID, parentSessionID, request.RequestID)
		} else {
			closeErr = a.exports.CloseSubagent(ctx, childSessionID)
		}
		if closeErr != nil {
			return nil, retryDelegationAfterHandoff(parentUnsealedMoveGuidance(ctx, childSessionID, closeErr))
		}
		return jsonvalue.Object{
			{Key: "child_session_id", Value: childSessionID},
			{Key: "closed", Value: true},
		}, nil
	case core.SubagentToolActionProposeDecision:
		out, err := a.exports.ProposeDecision(ctx, store.ProposeDecisionInput{SessionID: parentSessionID, RequestID: request.RequestID, Proposal: action.Proposal})
		if err != nil {
			return nil, err
		}
		note := decisionProposalNote(out)
		return jsonvalue.Object{{Key: "decision_id", Value: out.Card.DecisionID}, {Key: "status", Value: out.Card.Status}, {Key: "operator_away", Value: out.OperatorAway}, {Key: "note", Value: note}}, nil
	case core.SubagentToolActionAppendDecisionContext:
		card, err := a.exports.AppendDecisionContext(ctx, store.AppendDecisionContextInput{SessionID: parentSessionID, RequestID: request.RequestID, DecisionID: action.DecisionID, Append: action.Append})
		if err != nil {
			return nil, err
		}
		return jsonvalue.Object{{Key: "decision_id", Value: card.DecisionID}, {Key: "status", Value: card.Status}, {Key: "updated_at_ms", Value: card.UpdatedAtMs}}, nil
	case core.SubagentToolActionWithdrawDecision:
		out, err := a.exports.WithdrawDecision(ctx, parentSessionID, action.DecisionID)
		if err != nil {
			return nil, err
		}
		result := jsonvalue.Object{{Key: "decision_id", Value: out.Card.DecisionID}, {Key: "status", Value: out.Status}}
		if out.Card.ChosenOptionID != "" {
			result.Set("chosen_option_id", out.Card.ChosenOptionID)
		}
		if out.Card.ResponseNote != "" {
			result.Set("response_note", out.Card.ResponseNote)
		}
		if out.Card.ResponseKind != "" {
			result.Set("response_kind", out.Card.ResponseKind)
		}
		return result, nil
	case core.SubagentToolActionHandback:
		// The requester is the child itself: only a child's worker serves
		// this action.
		return a.executeHandback(ctx, parentSessionID, request, prepared, handbackReview, &action)
	}
	panic(fmt.Sprintf("unhandled sub-agent tool action %T", request.Action))
}

// Start a parked child's worker again and wait until its session can
// take a prompt. Returns whether there was a park to wait for or undo; a
// running child with no park in progress needs nothing and returns
// false. A failed wake reports the outcome of the lifecycle operation.
func (a *ApiBackend) unparkChild(ctx context.Context, childID string) (bool, error) {
	_, life, _, found := a.exports.ChildParkSnapshot(childID)
	if !found || !life.WantsWake() {
		return false, nil
	}
	if _, err := apiBlocking(ctx, "admit parked child restart", func() (struct{}, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, loaded.EnsureSubagentRestartSlot(childID)
	}); err != nil {
		return false, err
	}
	if err := a.exports.UnparkSession(ctx, childID); err != nil {
		detail := "could not start the parked sub-agent again"
		if record, life, _, found := a.exports.ChildParkSnapshot(childID); found {
			switch record.State {
			case core.SessionStateParked:
				detail = "could not start the parked sub-agent again; it is still parked, so you can retry"
			case core.SessionStateStopped:
				if life == core.ChildLifeAutoSuspended {
					detail = "could not resume the auto-suspended sub-agent; it is still suspended, so you can retry"
				}
			case core.SessionStateRunning:
				detail = "could not finish starting the sub-agent; an accepted wake remains recoverable"
			default:
			}
		}
		return false, fmt.Errorf("%s: %w", detail, err)
	}
	if record, found := a.exports.SessionRecord(childID); !found || record.State != core.SessionStateRunning {
		return false, nil
	}
	if err := waitForStartedWorker(ctx, a.sessions, childID); err != nil {
		return false, err
	}
	return true, nil
}

// waitForStartedWorker waits until the actor of a session that was just started
// shows a worker that takes prompts.
func waitForStartedWorker(ctx context.Context, sessions client.SessionControl, sessionID string) error {
	deadline := time.Now().Add(unparkAttachTimeout)
	handle, err := sessions.WaitForSession(ctx, sessionID, unparkAttachTimeout)
	for {
		if err != nil {
			return &wakeNotReady{value: fmt.Sprintf("the restarted session did not reattach: %s", errorChainText(err))}
		}
		view := handle.View()
		// A retired actor's last view stays readable. The actor stops before its
		// view closes and never starts again, so an actor that still runs after
		// the view was read was running when it was read.
		if view.Connected && view.Snapshot != nil && view.Snapshot.Operational.Get().NativeSessionIsReady() && !handle.IsStopped() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return &wakeNotReady{value: fmt.Sprintf("the restarted session was not ready for a prompt within %d seconds", int64(unparkAttachTimeout/time.Second))}
		}
		wait, cancel := context.WithDeadline(ctx, deadline)
		_, changedErr := handle.Changed(wait)
		retired := changedErr != nil && wait.Err() == nil
		cancel()
		if !retired {
			continue
		}
		// This actor was retired; its replacement shows the worker.
		remaining := time.Until(deadline)
		if remaining <= 0 {
			continue
		}
		handle, err = sessions.WaitForSession(ctx, sessionID, remaining)
	}
}

// What the store says about each requested child's turns, startup, and reports.
func (a *ApiBackend) childSnapshots(ctx context.Context, ids []string) ([]struct {
	V0 string
	V1 *core.MaterializedSessionSummary
	V2 childProgress
}, map[string]sessionruntime.StartStatus, error) {
	summaries, starts, _, err := a.childSnapshotsWithDeliveries(ctx, ids, nil)
	return summaries, starts, err
}

// childSnapshotsWithDeliveries is childSnapshots plus each child's
// projected mailbox deliveries, from the same store snapshot that
// supplied the turns and handbacks, so a caller that needs both reads
// each child's turns at most once. lifecycle, when it holds an id's
// observation captured by the caller, replaces the ChildParkSnapshot
// read for that id; a nil map (childSnapshots) reads it here as
// before.
func (a *ApiBackend) childSnapshotsWithDeliveries(ctx context.Context, ids []string, lifecycle map[string]childLifecycleObservation) ([]struct {
	V0 string
	V1 *core.MaterializedSessionSummary
	V2 childProgress
}, map[string]sessionruntime.StartStatus, map[string][]store.ProjectedMailboxDelivery, error) {
	// The worker owns whether the processes a finished turn left are still
	// alive, so each child's liveness is read before its report is judged.
	observations := make([]childObservation, 0, len(ids))
	for _, id := range ids {
		var record *core.SessionRecord
		var life *core.ChildLife
		if captured, ok := lifecycle[id]; ok {
			record, life = captured.record, captured.life
		} else if found, foundLife, _, ok := a.exports.ChildParkSnapshot(id); ok {
			record, life = &found, &foundLife
		}
		active := record != nil && recordMayBeRunning(record.State)
		var view *client.ManagedSessionView
		if active {
			handle, found, err := a.sessionHandleOf(ctx, id)
			if err != nil {
				return nil, nil, nil, err
			}
			if found {
				held := handle.View()
				view = &held
			}
		}
		// The child's worker records a local handback before the daemon
		// sees it. Store it before anything judges the child's report.
		var operational *core.RelayOperationalState
		if view != nil && view.Snapshot != nil {
			held := *view.Snapshot.Operational.Get()
			operational = &held
		}
		if err := syncChildHandbacksFromView(ctx, id, operational); err != nil {
			return nil, nil, nil, err
		}
		observations = append(observations, childObservation{record: record, life: life, active: active, view: view})
	}
	live := make(map[string]core.Liveness, len(ids))
	for index, id := range ids {
		observation := &observations[index]
		if observation.active {
			live[id] = livenessOf(observation.view)
		} else {
			live[id] = core.Liveness{Known: true, Liveness: nil}
		}
	}
	type childSummary = struct {
		V0 string
		V1 *core.MaterializedSessionSummary
		V2 childProgress
	}
	// The store reads child facts from one SQLite snapshot, using published
	// startup summaries only to reuse immutable step decoding.
	snapshots, err := apiBlocking(ctx, "read child progress snapshots", func() (map[string]store.ChildProgressSnapshot, error) {
		return store.LoadChildProgressSnapshots(ids)
	})
	if err != nil {
		return nil, nil, nil, err
	}
	deliveries := make(map[string][]store.ProjectedMailboxDelivery, len(ids))
	starts := map[string]sessionruntime.StartStatus{}
	summaries := make([]childSummary, 0, len(ids))
	for index, id := range ids {
		snapshot, found := snapshots[id]
		if !found {
			return nil, nil, nil, fmt.Errorf("missing child snapshot for %s", id)
		}
		deliveries[id] = snapshot.MailboxDeliveries
		_, status, err := startupContext(snapshot.StartupStatus)
		if err != nil {
			return nil, nil, nil, err
		}
		if status != nil {
			starts[id] = status
		}
		var summary *core.MaterializedSessionSummary
		if snapshot.TurnState != nil {
			synthesized := synthesizedChildSummary(id, snapshot.TurnState.Execution)
			summary = &synthesized
		}
		liveness := live[id]
		progress := childProgressFromSnapshot(&snapshot, &liveness)
		progress.parkedHostLossSuppressed = snapshot.ParkedHostLossSuppressed
		// A caller that decided from a captured lifecycle
		// observation (list_agents or notificationChildren) reads the
		// wake error from that observation's record, not from the store
		// record the snapshot loaded; the two may disagree if the record
		// changed since the observation was taken.
		if captured, ok := lifecycle[id]; ok {
			progress.wakeError = nil
			if message, found := childWakeErrorObserved(captured.record, captured.isAutoSuspended()); found {
				progress.wakeError = &message
			}
		} else if obs := observations[index]; obs.life != nil && *obs.life == core.ChildLifeAutoSuspended {
			if message, found := childWakeErrorObserved(snapshot.Session, true); found {
				progress.wakeError = &message
			}
		}
		applyProjectedChildReport(&progress, snapshot.ReportView, snapshot.MailboxDeliveries)
		summaries = append(summaries, childSummary{id, summary, progress})
	}
	if err := a.resolveChildStates(ctx, summaries, observations); err != nil {
		return nil, nil, nil, err
	}
	// The store can see a quota stop before the worker settles it.
	// Hold only that turn's deliveries under the same decision as its finish.
	for i := range summaries {
		child := &summaries[i]
		if _, waiting := child.V2.state.(childStateWaitingForWorker); !waiting {
			continue
		}
		rows := deliveries[child.V0]
		for j := range rows {
			delivery := &rows[j]
			if delivery.QuotaFailureOrdinal != nil && equalOptions(delivery.QuotaFailureOrdinal, child.V2.LastCompletedOrdinal) {
				delivery.Status, delivery.Reason = core.ProjectedMailboxStatusSent, nil
			}
		}
	}
	return summaries, starts, deliveries, nil
}

// What the child's worker says about the processes its last turn left.
// A session that cannot be running has no such processes to wait for; one
// that may be running but has no connected worker view is unknown, which
// is not the same as none.
func (a *ApiBackend) liveWork(ctx context.Context, childSessionID string) (core.Liveness, error) {
	if record, found := a.exports.SessionRecord(childSessionID); !found || !recordMayBeRunning(record.State) {
		return core.Liveness{Known: true, Liveness: nil}, nil
	}
	handle, found, err := a.sessionHandleOf(ctx, childSessionID)
	if err != nil {
		return core.Liveness{}, err
	}
	var view *client.ManagedSessionView
	if found {
		held := handle.View()
		view = &held
	}
	return livenessOf(view), nil
}

func (a *ApiBackend) resolveChildStates(ctx context.Context, children []struct {
	V0 string
	V1 *core.MaterializedSessionSummary
	V2 childProgress
}, observations []childObservation) error {
	for index := range children {
		id, progress := children[index].V0, &children[index].V2
		observation := observations[index]
		record, view := observation.record, observation.view
		if record == nil || observation.active ||
			(observation.life != nil && (*observation.life == core.ChildLifeParking || *observation.life == core.ChildLifeClosing)) {
			progress.memoryDependent = true
		}
		if record != nil && record.State == core.SessionStateParked && observation.life != nil && *observation.life == core.ChildLifeParking {
			progress.state = childStateWaitingForWorker{}
			continue
		}
		var connected *core.ManagedSessionSnapshot
		if view != nil && view.Connected {
			connected = view.Snapshot
		}
		// A projection commit can precede the actor publication for that
		// completion. Resolve the turn from one view; the retry and the
		// delivery are read together from the registry.
		if connected != nil {
			wait := sessionruntime.WaitObservation{Subagent: true}
			wait.ObserveWorkerTurn(connected)
			var decision *sessionruntime.WaitDecision
			_, idle := wait.Execution.(core.MaterializedExecutionStateIdle)
			if turn := wait.LastTurnOutcome; turn != nil &&
				progress.LastCompletedOrdinal != nil && turn.CompletedOrdinal == *progress.LastCompletedOrdinal && idle {
				decision = wait.TurnEnd(turn)
			}
			if decision == nil {
				progress.state = childStateWaitingForWorker{}
				continue
			}
			if recovery := wait.QuotaRecovery; recovery != nil &&
				progress.Answer != nil && progress.Answer.CommandID == recovery.CompletedCommandID &&
				!reportCoversRecovery(progress, recovery) {
				progress.state = childStateFailed{
					state:           "failed",
					reason:          recovery.Notice,
					providerFailure: true,
				}
				continue
			}
		}
		state, memoryDependent, err := a.childState(ctx, id, progress, record, connected != nil)
		if err != nil {
			return err
		}
		progress.memoryDependent = progress.memoryDependent || memoryDependent
		_, noFailure := state.(childStateNoFailure)
		_, failed := state.(childStateFailed)
		if observation.active && connected == nil && (noFailure || failed) {
			progress.state = childStateWaitingForWorker{}
		} else {
			progress.state = state
		}
	}
	return nil
}

// childState also says whether the verdict read the daemon's memory (a
// rejected login, the login on disk, a profile's health), which a stored
// counter cannot see change.
func (a *ApiBackend) childState(ctx context.Context, id string, progress *childProgress, record *core.SessionRecord, actorConnected bool) (childState, bool, error) {
	if progress.wakeError != nil {
		detail, evidence := core.WakeFailureDecode(*progress.wakeError)
		if evidence != nil && evidence.Kind == core.WakeFailureAuthentication {
			current, err := a.currentChildProfileLogin(ctx, record, evidence.ProfileID)
			if err != nil {
				return nil, false, err
			}
			// Evidence stored by an earlier release names a stripped harness's
			// login by its whole file. The same login is not a renewal.
			var whole core.LoginFingerprint
			if _, file := evidence.StagedLogin.(core.LoginFingerprintFile); file && evidence.StagedLogin != current {
				if whole, err = a.currentChildProfileLoginBy(ctx, record, evidence.ProfileID, core.LoginFingerprintReadFileWhole); err != nil {
					return nil, false, err
				}
			}
			rejected := a.rejectedLogins.Lock()
			verdict := rejected.WakeVerdict(evidence.StagedLogin, current)
			if whole != nil {
				if _, refused := rejected.WakeVerdict(evidence.StagedLogin, whole).(core.LoginFailureVerdictRefused); refused {
					verdict = core.LoginFailureVerdictRefused{}
				}
			}
			a.rejectedLogins.Unlock()
			return childStateFromLoginVerdict(evidence.ProfileID, verdict, detail), true, nil
		}
		// Any other failed wake is a plain failure: its verdict reads only the
		// stored error.
		return childStateRetryableFailure{reason: detail}, false, nil
	}
	var turn *core.MaterializedTurnOutcome
	var failureMessage *string
	handback := false
	switch selection := progress.reportView.(type) {
	case childReportSelectionSelected:
		if selection.value != nil {
			turn = &selection.value.Turn
			failureMessage = selection.value.FinalMessage
			handback = selection.value.Handback != nil
		}
	case childReportSelectionUnloaded:
		turn = progress.Answer
		failureMessage = progress.failureMessage
		_, handback = progress.Report.(core.ReportStateDelivered)
	}
	if turn == nil {
		return childStateNoFailure{}, false, nil
	}
	if completed, ok := turn.Outcome.(core.TurnOutcomeKindCompleted); handback && ok &&
		(completed.StopReason == core.PromptUnansweredStopReason ||
			core.ClassifyPromptCompletion(completed.StopReason) == core.PromptCompletionQuotaLimit) {
		return childStateNoFailure{}, false, nil
	}
	state, reason, failed := core.FailedTurn(turn, failureMessage)
	if !failed {
		return childStateNoFailure{}, false, nil
	}
	if cause := core.CredentialSyncCauseForFailedTurn(id, turn); record != nil && cause != nil {
		command := turn.CommandID
		selection, err := apiBlocking(ctx, "load the failed turn's login profile", func() (loadedTurnProfile, error) {
			profile, model, found, err := store.LoadSessionTurnProfileModel(id, command)
			return loadedTurnProfile{profile, model, found}, err
		})
		if err != nil {
			return nil, true, err
		}
		loginProfile := record.LastProfile
		if selection.found {
			loginProfile = selection.profile
		}
		current, err := a.currentChildProfileLogin(ctx, record, loginProfile)
		if err != nil {
			return nil, true, err
		}
		rejected := a.rejectedLogins.Lock()
		verdict := rejected.FailureVerdict(loginProfile, cause, current, actorConnected)
		a.rejectedLogins.Unlock()
		return childStateFromLoginVerdict(loginProfile, verdict, reason), true, nil
	}
	providerFailure := false
	if diagnostic := turn.Diagnostic; diagnostic != nil && state == "failed" {
		if _, faulted := accounts.ProfileFaultOf(diagnostic); faulted {
			description, described, err := a.describeChildProfileFailure(ctx, id, turn.CommandID, *diagnostic)
			if err != nil {
				return nil, false, err
			}
			if described {
				reason = description
			}
			providerFailure = true
		}
	}
	// A provider fault's reason reads the profile's health, which only the
	// daemon holds, but only the report's text depends on it: the state, and
	// so the finish identity, does not.
	return childStateFailed{state: state, reason: reason, providerFailure: providerFailure}, false, nil
}

// currentChildProfileLogin is the login profileID's store holds now for the
// child in record, whose host decides how the profile signs in there. A child
// without a record is read by this machine's rules. A login that cannot be
// read counts as none: the caller wants a best effort (see
// currentChildProfileLoginStrict).
func (a *ApiBackend) currentChildProfileLogin(ctx context.Context, record *core.SessionRecord, profileID string) (core.LoginFingerprint, error) {
	return a.currentChildProfileLoginBy(ctx, record, profileID, core.LoginFingerprintReadFile)
}

func (a *ApiBackend) currentChildProfileLoginBy(ctx context.Context, record *core.SessionRecord, profileID string, read func(core.HarnessKind, string) (core.LoginFingerprint, error)) (core.LoginFingerprint, error) {
	current, err := a.currentChildProfileLoginStrictBy(ctx, record, profileID, read)
	if err != nil {
		slog.Warn("failed to read the child's current profile login", "profile_id", profileID, "error", err)
		return nil, nil
	}
	return current, nil
}

// currentChildProfileLoginStrict is currentChildProfileLogin that reports a
// catalog or store read failure as the error. An absent login, or a profile
// that no longer exists, is a nil login with a nil error.
func (a *ApiBackend) currentChildProfileLoginStrict(ctx context.Context, record *core.SessionRecord, profileID string) (core.LoginFingerprint, error) {
	return a.currentChildProfileLoginStrictBy(ctx, record, profileID, core.LoginFingerprintReadFile)
}

func (a *ApiBackend) currentChildProfileLoginStrictBy(ctx context.Context, record *core.SessionRecord, profileID string, read func(core.HarnessKind, string) (core.LoginFingerprint, error)) (core.LoginFingerprint, error) {
	config, err := a.profileCatalogField.Live()
	if err != nil {
		return nil, err
	}
	profile, found := config.Profiles[profileID]
	if !found {
		return nil, nil
	}
	target := core.ThisMachineOS()
	if record != nil {
		target = record.HostOS(&config)
	}
	return currentProfileLoginBy(ctx, &profile, target, read)
}

func (a *ApiBackend) describeChildProfileFailure(ctx context.Context, id string, command string, diagnostic core.TurnDiagnostic) (string, bool, error) {
	type described struct {
		profile string
		model   *string
		oracle  bool
		found   bool
	}
	selection, err := apiBlocking(ctx, "load failed child turn profile", func() (described, error) {
		profile, model, selected, err := store.LoadSessionTurnProfileModel(id, command)
		if err != nil {
			return described{}, err
		}
		// Older turns may predate stored selections. Prefer the
		// session's current profile, with the child model as fallback.
		child, err := store.LoadSubagent(id)
		if err != nil {
			return described{}, err
		}
		oracle := child != nil && child.Kind == core.SubagentKindOracle
		switch {
		case selected && model != nil:
			return described{profile, model, oracle, true}, nil
		case selected:
			if child == nil {
				return described{}, nil
			}
			return described{profile, child.Model, oracle, true}, nil
		case child != nil:
			return described{child.ProfileID, child.Model, oracle, true}, nil
		}
		return described{}, nil
	})
	if err != nil {
		return "", false, err
	}
	if !selection.found {
		return "", false, nil
	}
	profile, model, oracle := selection.profile, selection.model, selection.oracle
	health := accounts.ProfileHealthShared()
	health.Lock()
	defer health.Unlock()
	var mark *accounts.Unhealthy
	if model != nil {
		mark = health.Health.Unhealthy(profile, *model, time.Now())
	}
	var text string
	if mark != nil {
		text = mark.Describe(profile).English()
	} else {
		fault := "failed at the provider"
		if kind, faulted := accounts.ProfileFaultOf(&diagnostic); faulted {
			switch kind {
			case accounts.ProfileFaultRateLimited:
				fault = "was rate-limited"
			case accounts.ProfileFaultQuotaExhausted:
				fault = "ran out of quota"
			default:
			}
		}
		text = fmt.Sprintf("profile %s %s: %s", profile, fault, diagnostic.Message)
	}
	text = strings.TrimRight(text, ".")
	if oracle {
		return fmt.Sprintf("%s. Ask again with ask_oracle to start a fresh oracle.", text), true, nil
	}
	return fmt.Sprintf("%s.", text), true, nil
}

// Resolve every child that can still be reported, and the existing
// finished predicate, from one current observation for a parent
// notification. A cleanly stopped child is never news (see
// [`subagent_status`]), so neither its record nor its mailbox deliveries
// are read; a parent can hold thousands of them.
//
// `among` names the children to resolve; nil resolves every child of the
// parent. A parent can hold thousands, so the reconcile names only those it
// must examine.
func (a *ApiBackend) observeChildLifecycle(id string) childLifecycleObservation {
	parkRecord, parkLife, closeRequested, known := a.exports.ChildParkSnapshot(id)
	if known {
		return childLifecycleObservation{record: &parkRecord, life: &parkLife, closeRequested: closeRequested}
	}
	var record *core.SessionRecord
	if held, found := a.exports.SessionRecord(id); found {
		record = &held
	}
	closeRequested = a.exports.CloseIsRequested(id)
	var lifePtr *core.ChildLife
	if record != nil {
		_, derived := childParkView(*record, false, closeRequested)
		lifePtr = &derived
	}
	return childLifecycleObservation{record: record, life: lifePtr, closeRequested: closeRequested}
}

func (a *ApiBackend) notificationChildren(ctx context.Context, parentID string, among []string) (inputProgress, []notificationChildSnapshot, error) {
	listed := among
	if listed == nil {
		var err error
		listed, err = apiBlocking(ctx, "list the parent's children", func() ([]string, error) {
			return store.ListSubagentIDs(parentID)
		})
		if err != nil {
			return inputProgress{}, nil, err
		}
	}
	ids := make([]string, 0, len(listed))
	lifecycle := make(map[string]childLifecycleObservation, len(listed))
	for _, id := range listed {
		obs := a.observeChildLifecycle(id)
		if obs.record != nil && obs.record.IsCleanlyStopped() && !obs.isAutoSuspended() {
			continue
		}
		ids = append(ids, id)
		lifecycle[id] = obs
	}
	relations, err := apiBlocking(ctx, "load the parent's reportable children", func() ([]core.SubagentRecord, error) {
		return store.ListSubagentsAmong(parentID, ids)
	})
	if err != nil {
		return inputProgress{}, nil, err
	}
	reportable := make([]string, 0, len(relations))
	for _, relation := range relations {
		reportable = append(reportable, relation.ChildSessionID)
	}
	snapshot, found, err := a.subagentQueueSnapshot(ctx, parentID)
	if err != nil {
		return inputProgress{}, nil, err
	}
	inputs := inputProgress{}
	if found {
		inputs = inputProgressFromSnapshot(&snapshot)
	}
	observed, starts, deliveries, err := a.childSnapshotsWithDeliveries(ctx, reportable, lifecycle)
	if err != nil {
		return inputProgress{}, nil, err
	}
	var messages []store.SubagentMailboxMessage
	if deliveriesNeedTimestamps(deliveries) {
		messages, err = apiBlocking(ctx, "read sub-agent mailbox messages", func() ([]store.SubagentMailboxMessage, error) {
			return store.SubagentMailboxMessages(parentID)
		})
		if err != nil {
			return inputProgress{}, nil, err
		}
	}
	inputs.addMailboxMessages(messages, deliveries)
	type observedChild struct {
		summary  *core.MaterializedSessionSummary
		progress childProgress
	}
	byID := make(map[string]observedChild, len(observed))
	for _, child := range observed {
		byID[child.V0] = observedChild{child.V1, child.V2}
	}
	children := make([]notificationChildSnapshot, 0, len(relations))
	for _, relation := range relations {
		id := relation.ChildSessionID
		child, found := byID[id]
		if !found {
			panic("child snapshots include every registered child")
		}
		delete(byID, id)
		obs := lifecycle[id]
		record := obs.record
		state, output, finished := inputs.childStatus(id, obs, child.summary, starts[id], &child.progress, deliveries[id], a.accountRefusal)
		var identity *core.SubagentFinishIdentity
		if finished {
			held := finishIdentity(state, output, &child.progress)
			identity = &held
		}
		children = append(children, notificationChildSnapshot{
			relation:    relation,
			progress:    child.progress,
			observation: obs,
			record:      record,
			state:       state,
			output:      output,
			finished:    finished,
			identity:    identity,
		})
	}
	return inputs, children, nil
}

// Commit each new finish and its durable mailbox event together.
func (a *ApiBackend) reconcileParentReports(ctx context.Context, parentID string) error {
	_, err := a.reconcileChildren(ctx, parentID)
	return err
}

// Reconcile the parent's reports and say, for one child's finish at
// `ordinal`, whether the parent has been told. The report and the
// `reported_finish` marker it moves are written in one transaction, so that
// marker is the fact: it is read from the store after the reconcile, not
// from the committed snapshot, which refreshes after the write returns.
func (a *ApiBackend) reconcileChildReport(ctx context.Context, parentID string, childID string, ordinal uint64) (childReport, error) {
	reconciledChildren, err := a.reconcileChildren(ctx, parentID, childID)
	if err != nil {
		return nil, err
	}
	if reconciledChildren.parentClosing {
		return childReportNotNews{value: "the parent is closing"}, nil
	}
	disposition, found := reconciledChildren.children[childID]
	if !found {
		return a.unreconciledChildReport(ctx, parentID, childID)
	}
	switch disposition := disposition.(type) {
	case childDispositionAwaitingReview:
		return childReportAwaiting{}, nil
	case childDispositionNotNews:
		return childReportNotNews{value: disposition.value}, nil
	case childDispositionNotFinished:
		return childReportNotFinished{}, nil
	case childDispositionReported:
		relation, err := apiBlocking(ctx, "read the child's reported finish", func() (*core.SubagentRecord, error) {
			return store.LoadSubagent(childID)
		})
		if err != nil {
			return nil, err
		}
		if relation != nil && relation.ReportedFinish != nil && relation.ReportedFinish.Covers(ordinal) {
			return childReportTold{}, nil
		}
		return childReportAwaiting{}, nil
	}
	panic("unhandled child disposition")
}

type activeChildSummary struct {
	ChildSessionID string
	TaskName       string
	Oracle         bool
}

// orchestratorChild is one child as an orchestrator's wait reads it.
type orchestratorChild struct {
	id       string
	taskName string
	kind     core.SubagentKind
	// state is empty for a child without a session record.
	state    core.SessionState
	reported *core.SubagentFinishIdentity
}

// orchestratorWaits reports whether an orchestrator whose turn ended is
// waiting rather than finished: a child is still active, or it has a turn to
// come, such as the one that reads an answer. Such an orchestrator is not
// reminded to hand back, reported to its parent, or parked.
//
// ended says the orchestrator handed back for that turn or has no worker any
// more. Only its workers hold it then: nobody can close an oracle that never
// answers, so an oracle must not hold back a report.
func (a *ApiBackend) orchestratorWaits(ctx context.Context, orchestratorID string, ended bool) (bool, error) {
	active, err := a.orchestratorActiveChildren(ctx, orchestratorID)
	if err != nil {
		return false, err
	}
	for _, child := range active {
		if !ended || !child.Oracle {
			return true, nil
		}
	}
	if ended {
		return false, nil
	}
	// The combined answer of several oracles names no child, and it is queued
	// after the last of them was reported.
	return apiBlocking(ctx, "read the orchestrator's next turn", func() (bool, error) {
		return store.SessionHasTurnToCome(orchestratorID)
	})
}

// orchestratorActiveChildren is the workers that may still be running, the
// oracles that still owe an answer, and the stopped children whose report the
// orchestrator has yet to receive.
func (a *ApiBackend) orchestratorActiveChildren(ctx context.Context, orchestratorID string) ([]activeChildSummary, error) {
	return apiBlocking(ctx, "load orchestrator active children", func() ([]activeChildSummary, error) {
		exports, ok := a.exports.(delegationExports)
		if !ok || exports.RuntimeState == nil || exports.ownerField == nil || exports.committed == nil {
			return orchestratorActiveChildrenSync(orchestratorID)
		}
		if err := store.SettleCommittedPublication(); err != nil {
			return nil, err
		}
		children := withOwner(exports.RuntimeState, func(owner *runtimeStateOwner) []orchestratorChild {
			ids, ok := owner.indexes.children.Get(orchestratorID)
			if !ok {
				return nil
			}
			var children []orchestratorChild
			state := &owner.controller().State
			for id := range ids.Keys() {
				relation := state.Subagents.GetShared(id)
				if relation == nil {
					continue
				}
				child := orchestratorChild{id: id, taskName: relation.TaskName, kind: relation.Kind, reported: relation.ReportedFinish}
				if session := state.Sessions.GetShared(id); session != nil {
					child.state = session.State
				}
				children = append(children, child)
			}
			return children
		})
		return classifyActiveChildren(orchestratorID, children)
	})
}

// Offline callers have no runtime owner; use individual session reads.
func orchestratorActiveChildrenSync(orchestratorID string) ([]activeChildSummary, error) {
	relations, err := store.ListSubagents(orchestratorID)
	if err != nil {
		return nil, err
	}
	children := make([]orchestratorChild, 0, len(relations))
	for _, relation := range relations {
		state, _, err := store.LoadSessionState(relation.ChildSessionID)
		if err != nil {
			return nil, err
		}
		children = append(children, orchestratorChild{id: relation.ChildSessionID, taskName: relation.TaskName,
			kind: relation.Kind, state: state, reported: relation.ReportedFinish})
	}
	return classifyActiveChildren(orchestratorID, children)
}

func classifyActiveChildren(orchestratorID string, children []orchestratorChild) ([]activeChildSummary, error) {
	var active, stopped []activeChildSummary
	for _, child := range children {
		if child.kind == core.SubagentKindReviewer {
			continue
		}
		oracle := child.kind == core.SubagentKindOracle
		isActive := child.state.HasLiveWorker()
		if oracle {
			var err error
			if isActive, err = oracleOwesAnswer(&child); err != nil {
				return nil, err
			}
		}
		summary := activeChildSummary{ChildSessionID: child.id, TaskName: child.taskName, Oracle: oracle}
		if isActive {
			active = append(active, summary)
		} else {
			stopped = append(stopped, summary)
		}
	}
	return includePendingFinished(orchestratorID, active, stopped)
}

// oracleOwesAnswer reports whether the oracle has a turn to come or its last
// turn is unreported. The turn to come is read first: a turn that ends in
// between is then read as unreported. A live worker does not say so: an oracle
// that answered can keep running until the turn that reads its answer ends.
func oracleOwesAnswer(oracle *orchestratorChild) (bool, error) {
	if !oracle.state.CanReceiveChildWork() {
		return false, nil
	}
	coming, err := store.SessionHasTurnToCome(oracle.id)
	if err != nil || coming {
		return coming, err
	}
	turns, err := store.LoadMaterializedTurnOutcome(oracle.id)
	if err != nil {
		return false, err
	}
	return turns == nil || turns.LastTurnOutcome == nil || oracle.reported == nil ||
		!oracle.reported.Covers(turns.LastTurnOutcome.CompletedOrdinal), nil
}

func includePendingFinished(orchestratorID string, active, stopped []activeChildSummary) ([]activeChildSummary, error) {
	if len(stopped) == 0 {
		return active, nil
	}
	pending, err := store.PendingSubagentFinishedChildren(orchestratorID)
	if err != nil {
		return nil, err
	}
	for _, child := range stopped {
		if _, ok := pending[child.ChildSessionID]; ok {
			active = append(active, child)
		}
	}
	return active, nil
}

// The children of the parent that the parent's worker queue names, whether as
// a message still waiting or as a failed delivery. The queue lives in the
// parent's worker, so a change to it moves no counter in the store.
func (a *ApiBackend) queuedChildren(ctx context.Context, parentID string) ([]string, error) {
	snapshot, found, err := a.subagentQueueSnapshot(ctx, parentID)
	if err != nil || !found {
		return nil, err
	}
	progress := inputProgressFromSnapshot(&snapshot)
	named := map[string]struct{}{}
	for id := range progress.pending {
		named[id] = struct{}{}
	}
	for id := range progress.deliveries {
		for range progress.FailedDeliveries(id) {
			named[id] = struct{}{}
			break
		}
	}
	return slices.Sorted(maps.Keys(named)), nil
}

// Reconcile the parent's reports for the children that can have news: those
// whose stored inputs changed since a reconcile last checked them, those the
// parent's worker queue names, and `asked`. Every other child was checked at
// its current stored inputs, and a check is recorded only for a conclusion
// that rests on those inputs and the queue alone, so it still holds.
//
// Each examined child's counter is read before anything the decision reads,
// and the committed in-memory records are settled to at least that read (the
// writer publishes a commit after it becomes visible to readers). A check is
// recorded at the counter value read, so a write that lands after the read
// leaves the child unchecked and it is examined again.
func (a *ApiBackend) reconcileChildren(ctx context.Context, parentID string, asked ...string) (reconciled, error) {
	return a.reconcileChildrenScope(ctx, parentID, false, asked...)
}

func (a *ApiBackend) reconcileChildrenScope(ctx context.Context, parentID string, scoped bool, asked ...string) (reconciled, error) {
	if a.exports.CloseIsRequested(parentID) {
		return reconciled{children: map[string]childDisposition{}, parentClosing: true}, nil
	}
	var queued []string
	var err error
	if !scoped {
		queued, err = a.queuedChildren(ctx, parentID)
		if err != nil {
			return reconciled{}, err
		}
	}
	also := append(slices.Clone(asked), queued...)
	marks, err := apiBlocking(ctx, "read the parent's changed children", func() ([]store.SubagentReportMark, error) {
		if scoped {
			return store.ReadSubagentReportMarksForChildren(parentID, also)
		}
		return store.ReadSubagentReportMarks(parentID, also)
	})
	if err != nil {
		return reconciled{}, err
	}
	if len(marks) == 0 {
		return reconciled{children: map[string]childDisposition{}}, nil
	}
	if _, err := apiBlocking(ctx, "settle committed records", func() (struct{}, error) {
		return struct{}{}, store.SettleCommittedPublication()
	}); err != nil {
		return reconciled{}, err
	}
	ids := make([]string, 0, len(marks))
	for _, mark := range marks {
		ids = append(ids, mark.ChildSessionID)
	}
	result, err := a.reconcileExamined(ctx, parentID, ids)
	if err != nil {
		return reconciled{}, err
	}
	// A child the examination left out (cleanly stopped, or no longer the
	// parent's) rests on its stored row alone.
	var checks []store.SubagentReportMark
	for _, mark := range marks {
		if _, memory := result.memory[mark.ChildSessionID]; !memory {
			checks = append(checks, mark)
		}
	}
	if len(checks) != 0 {
		if _, err := apiBlocking(ctx, "record checked children", func() (struct{}, error) {
			return struct{}{}, store.RecordSubagentReportChecks(checks)
		}); err != nil {
			// The reports are enqueued; an unrecorded check only means the
			// children are examined again.
			slog.Warn("could not record the checked sub-agent reports; they will be examined again",
				"parent_session_id", parentID, "children", len(checks), "error", errorChainText(err))
		}
	}
	return result, nil
}

// The decision for the named children. `memory` of the result holds each
// child whose disposition read what the store cannot say has changed.
func (a *ApiBackend) reconcileExamined(ctx context.Context, parentID string, among []string) (reconciled, error) {
	reconciledChildren := reconciled{children: map[string]childDisposition{}, memory: map[string]struct{}{}}
	inputs, children, err := a.notificationChildren(ctx, parentID, among)
	if err != nil {
		return reconciled{}, err
	}
	// Each child has one of a few ends here: not news (and why), not seen as
	// finished, held for its facts, or its finish is reported (by an earlier
	// reconcile or by this one). Whatever its finish, every message to a
	// child that is news and failed is a notice of its own.
	//
	// A finish is decided without the parent's actor: its report waits in
	// the durable outbox, and a child's park must not wait on the parent
	// (3c8973b87). Failed deliveries are decided only from a parent queue
	// that was read: an unread queue holds failures that are not absent.
	var ready []notificationChildSnapshot
	var failures []store.FailedDeliveryNotice
	for index := range children {
		child := &children[index]
		id := child.relation.ChildSessionID
		var disposition childDisposition
		// A report still owed waits on the clock (the reminder's grace
		// period) and on the worker's liveness, which no counter records.
		switch child.progress.Report.(type) {
		case core.ReportStatePending, core.ReportStateHeld:
			reconciledChildren.memory[id] = struct{}{}
			if child.progress.recheckAtMs > 0 {
				if scheduler, ok := a.exports.(interface {
					ScheduleMailboxRecheck(time.Time, string, string)
				}); ok {
					scheduler.ScheduleMailboxRecheck(time.UnixMilli(child.progress.recheckAtMs), parentID, id)
				}
			}
		case core.ReportStateDelivered, core.ReportStateFallback:
			// A delivered or fallen-back report is settled: it rests on
			// the stored handback and last turn, which the counters cover.
		}
		// A pending worker-queue request holds an unchecked change until it
		// leaves the queue; durable queued outbox rows already move report
		// marks when they settle. An already checked child needs no
		// invalidation: without a store write its settled inputs remain the
		// same when the request clears.
		if child.progress.memoryDependent || inputs.hasPendingQueueRequest(id) {
			reconciledChildren.memory[id] = struct{}{}
		}
		switch {
		case child.relation.Kind == core.SubagentKindReviewer:
			disposition = childDispositionNotNews{value: "a reviewer is reported by its review"}
		case child.observation.closeRequested:
			reconciledChildren.memory[id] = struct{}{}
			disposition = childDispositionNotNews{value: "a close of the child was requested"}
		case child.state == "stopping" || child.state == "stopped":
			disposition = childDispositionNotNews{value: "the child is stopping or stopped"}
		case a.exports.ChildReview(ctx, id).holds():
			// A child whose review is open is still pending: it may end
			// turns while it waits, and handback refuses until the verdict.
			reconciledChildren.memory[id] = struct{}{}
			disposition = childDispositionAwaitingReview{}
		default:
			if child.relation.Orchestrator {
				_, handedBack := child.progress.Report.(core.ReportStateDelivered)
				ended := handedBack || child.record == nil || !child.record.State.HasLiveWorker()
				waits, err := a.orchestratorWaits(ctx, id, ended)
				if err != nil {
					return reconciled{}, err
				}
				if waits {
					reconciledChildren.memory[id] = struct{}{}
					reconciledChildren.children[id] = childDispositionNotNews{value: "the orchestrator awaits its sub-agents"}
					continue
				}
			}
			for failed := range inputs.FailedDeliveries(id) {
				notice, err := failedDeliveryNotice(&inputs, child, &failed)
				if err != nil {
					return reconciled{}, err
				}
				failures = append(failures, notice)
			}
			// The store suppresses this finish until the child leaves lost.
			// That transition clears suppression and moves the report mark.
			if child.progress.parkedHostLossSuppressed && child.record != nil && child.record.State == core.SessionStateLost {
				disposition = childDispositionNotNews{value: "the parent was told before the parked host was lost"}
				break
			}
			// A queued handback holds only the finish, and only as "not
			// finished yet": its report is still to come, so completion
			// retries the park rather than settling the child, while failed
			// messages to the child are reported as usual.
			handbackPending := false
			if child.identity != nil && !finishIdentityEqual(child.relation.ReportedFinish, child.identity) {
				handbackPending, err = a.childHandbackPending(ctx, id)
				if err != nil {
					return reconciled{}, err
				}
				if handbackPending {
					reconciledChildren.memory[id] = struct{}{}
				}
			}
			switch core.FinishDispositionOf(
				child.identity != nil,
				child.identity != nil && finishIdentityEqual(child.relation.ReportedFinish, child.identity),
				handbackPending,
			) {
			case core.FinishDispositionNotFinished:
				disposition = childDispositionNotFinished{}
			case core.FinishDispositionReported:
				disposition = childDispositionReported{}
			case core.FinishDispositionReady:
				// Its report is written below, which moves its counter.
				reconciledChildren.memory[id] = struct{}{}
				ready = append(ready, *child)
				continue
			}
		}
		reconciledChildren.children[id] = disposition
	}
	// A marker stored before #1459 can hold this very finish with a failed
	// delivery folded into it. Its own report row says so, whatever the
	// parent's queue shows now.
	var folded []store.FoldedMarkerCandidate
	for _, child := range ready {
		reported := child.relation.ReportedFinish
		if reported == nil || reported.Kind != core.SubagentFinishIdentityTerminal || reported.Detail == nil || child.identity == nil {
			continue
		}
		folded = append(folded, store.FoldedMarkerCandidate{Child: child.relation.ChildSessionID, Reported: *reported, Finish: *child.identity})
	}
	if len(folded) != 0 {
		told, err := apiBlocking(ctx, "recognize finishes told before #1459", func() (map[string]struct{}, error) {
			return store.FinishesToldByFoldedMarkers(parentID, folded)
		})
		if err != nil {
			return reconciled{}, err
		}
		ready = slices.DeleteFunc(ready, func(child notificationChildSnapshot) bool {
			id := child.relation.ChildSessionID
			_, alreadyTold := told[id]
			if alreadyTold {
				reconciledChildren.children[id] = childDispositionReported{}
			}
			return alreadyTold
		})
	}
	// A child's worker may already have delivered a completed turn's
	// report straight to a colocated parent. A confirmed clean finish is
	// recorded as an already-accepted outbox row (nothing is re-sent); a
	// finish whose unanswered messages the parent has not been told about
	// gets a distinct correction key. A finish that may already have
	// reached the parent over the peer socket before the daemon observed
	// its receipt also gets the correction, never the plain key.
	localFinishes := store.LocalFinishReconcile{Confirmed: map[string]uint64{}, PeerDeliveryPossible: map[string]struct{}{}}
	for _, child := range ready {
		identity := child.identity
		if identity == nil {
			continue
		}
		if child.state != "completed" || child.relation.Kind != core.SubagentKindWorker || child.relation.Orchestrator {
			continue
		}
		if identity.Kind != core.SubagentFinishIdentityTurn {
			continue
		}
		completedOrdinal := identity.CompletedOrdinal
		id := child.relation.ChildSessionID
		var operational *core.RelayOperationalState
		handle, found, err := a.sessionHandleOf(ctx, id)
		if err != nil {
			return reconciled{}, err
		}
		if found {
			if view := handle.View(); view.Snapshot != nil {
				held := *view.Snapshot.Operational.Get()
				operational = &held
			}
		}
		peerDeliveryPossible := operational == nil || operational.RelayProtocolVersion == nil ||
			*operational.RelayProtocolVersion >= core.RelayColocatedP2PProtocol
		var confirmed *uint64
		if operational != nil {
			for _, receipt := range operational.LocallyReportedFinishes {
				if receipt.CompletedOrdinal == completedOrdinal && finishIdentityEqual(&receipt.Identity, identity) &&
					receipt.EventKey == core.SubagentReportKey(parentID, id, identity) && receipt.ParentAcceptedOrdinal != nil {
					confirmed = receipt.ParentAcceptedOrdinal
					break
				}
			}
		}
		if confirmed != nil {
			// Requiring the parent's acceptance ordinal guarantees an
			// incomplete receipt can neither bypass nor wedge the
			// parent-turn parking gate.
			localFinishes.Confirmed[id] = *confirmed
		} else if peerDeliveryPossible && len(child.progress.unansweredEventKeys) != 0 {
			localFinishes.PeerDeliveryPossible[id] = struct{}{}
		}
	}
	// Told failures stay listed until they leave the delivery window, so
	// the store, not this snapshot, says which are news.
	if len(failures) != 0 {
		pending := failures
		failures, err = apiBlocking(ctx, "find untold failed child messages", func() ([]store.FailedDeliveryNotice, error) {
			return store.UntoldFailedDeliveries(parentID, pending)
		})
		if err != nil {
			return reconciled{}, err
		}
	}
	for _, notice := range failures {
		reconciledChildren.memory[notice.Report.ChildSessionID] = struct{}{}
	}
	if !inputs.QueueKnown() {
		// Failed deliveries are emitted only once the parent's worker queue is
		// read; keeping children with untold projected failures in memory
		// ensures they are revisited when that snapshot returns.
		failures = nil
	}
	if len(ready) == 0 && len(failures) == 0 {
		return reconciledChildren, nil
	}
	spans := make([]store.ChildAnswerSpan, 0, len(ready))
	for index := range ready {
		child := &ready[index]
		var span *[2]uint64
		if start, end, found := child.progress.reportSpan(); found {
			span = &[2]uint64{start, end}
		}
		spans = append(spans, store.ChildAnswerSpan{SessionID: child.relation.ChildSessionID, Span: span})
	}
	reports := map[string]*string{}
	if len(spans) != 0 {
		reports, err = apiBlocking(ctx, "load finished child reports", func() (map[string]*string, error) {
			return store.LoadChildAnswerMessages(spans)
		})
		if err != nil {
			return reconciled{}, err
		}
	}
	notifications := make([]store.SubagentFinishReport, 0, len(ready))
	for index := range ready {
		child := &ready[index]
		id := child.relation.ChildSessionID
		var output *string
		if child.state == "completed" {
			if delivered, ok := child.progress.Report.(core.ReportStateDelivered); ok {
				message := delivered.Message
				output = &message
			} else {
				switch selection := child.progress.reportView.(type) {
				case childReportSelectionSelected:
					if selection.value != nil {
						output = selection.value.FinalMessage
					}
				case childReportSelectionUnloaded:
					output = reports[id]
					if output == nil {
						output = child.output
					}
				}
			}
		} else {
			output = child.output
		}
		oracle := child.relation.Kind == core.SubagentKindOracle
		// The builder is for a plain completed report; #1717's unanswered
		// mailbox events must go through `wait_agent_entry` to be named.
		var entry *jsonvalue.Object
		if !oracle && child.finished && child.state == "completed" && len(child.progress.unansweredEventKeys) == 0 {
			source, found := reportSource(child.state, child.progress.Report)
			if !found {
				panic("completed report has a source")
			}
			report := core.BuildCompletedWorkerReport(core.CompletedWorkerReportInput{
				ChildSessionID: id,
				TaskName:       child.relation.TaskName,
				ReportDir:      child.progress.ReportDir,
				Output:         output,
				ReportSource:   source,
				Facts:          finishFacts(&child.progress),
			})
			value, err := serdeValue(report)
			if err != nil {
				return reconciled{}, err
			}
			entry = apiValueObject(value)
		} else {
			entry = apiValueObject(waitAgentEntry(id, child.state, output, child.finished, &child.progress, oracle))
		}
		entry.Set("child_name", liveChildName(child.record, child.relation.TaskName))
		entry.Set("task_name", child.relation.TaskName)
		inputs.Annotate(id, entry)
		markParkedObserved(entry, child.observation)
		markPromptable(entry, child.state, &child.progress, child.record, child.observation.isAutoSuspended())
		reportHasFacts := child.finished && !oracle
		encoded, err := jsonvalue.Marshal(*entry)
		if err != nil {
			return reconciled{}, err
		}
		var report core.SubagentFinishedReport
		if err := json.Unmarshal(encoded, &report); err != nil {
			return reconciled{}, err
		}
		// What the child's worker observed when the turn ended is part of the
		// outcome that ended it, so the report reads it from the same snapshot
		// as the finish, and nothing waits on it.
		if reportHasFacts {
			facts := finishFacts(&child.progress)
			report.Facts = &facts
		}
		if child.identity == nil {
			panic("ready report has a finish identity")
		}
		finished := store.SubagentFinishReport{Identity: *child.identity, Report: report}
		// Interrupt All cancels parent and child concurrently. Keep the report
		// for the next turn without letting the cancellation restart the parent.
		// An empty cancelled mailbox turn can still show a previous completed
		// report. Use the latest turn's reason, leaving failures actionable.
		if turn := child.progress.Answer; turn != nil && (child.state == "interrupted" || child.state == "completed") {
			reason := turn.Outcome.Result().Reason
			if reason != nil && *reason == core.OutcomeReasonRequestedCancellation {
				finished.CancelledTurn = turn
			}
		}
		if child.record != nil {
			finished.ObservedState = child.record.State
			finished.ObservedUpdatedAt = child.record.UpdatedAt
		}
		notifications = append(notifications, finished)
	}
	pendingFailures := failures
	if _, err := apiBlocking(ctx, "enqueue finished child reports", func() (struct{}, error) {
		// Join may return on cancellation while this job still owns the write.
		admitted := notifications[:0]
		for _, finish := range notifications {
			id := finish.Report.ChildSessionID
			review, release := a.exports.HoldChildSettlement(ctx, id)
			defer release()
			if review.holds() {
				delete(localFinishes.Confirmed, id)
				delete(localFinishes.PeerDeliveryPossible, id)
				reconciledChildren.memory[id] = struct{}{}
				reconciledChildren.children[id] = childDispositionAwaitingReview{}
				continue
			}
			admitted = append(admitted, finish)
			reconciledChildren.children[id] = childDispositionReported{}
		}
		if len(admitted) == 0 && len(pendingFailures) == 0 {
			return struct{}{}, nil
		}
		return struct{}{}, store.EnqueueSubagentReportsWithLocallyReported(parentID, admitted, pendingFailures, localFinishes)
	}); err != nil {
		return reconciled{}, err
	}
	return reconciledChildren, nil
}

// What `reconcile_children` would have said about a child it skipped:
// one that is cleanly stopped, or that is not this parent's child at all.
// The checks keep `reconcile_children`'s order.
func (a *ApiBackend) unreconciledChildReport(ctx context.Context, parentID string, childID string) (childReport, error) {
	relation, found, err := a.ownedRelation(ctx, parentID, childID)
	if err != nil {
		return nil, err
	}
	switch {
	case !found:
		return childReportNotNews{value: "the child is not a worker of this parent"}, nil
	case relation.Kind == core.SubagentKindReviewer:
		return childReportNotNews{value: "a reviewer is reported by its review"}, nil
	case a.exports.CloseIsRequested(childID):
		return childReportNotNews{value: "a close of the child was requested"}, nil
	}
	return childReportNotNews{value: "the child is stopping or stopped"}, nil
}

// The child's relation when it belongs to this parent.
func (a *ApiBackend) ownedRelation(ctx context.Context, parentID string, childID string) (core.SubagentRecord, bool, error) {
	relation, err := apiBlocking(ctx, "read the child's relation", func() (*core.SubagentRecord, error) {
		return store.LoadSubagent(childID)
	})
	if err != nil {
		return core.SubagentRecord{}, false, err
	}
	if relation == nil || relation.ParentSessionID != parentID {
		return core.SubagentRecord{}, false, nil
	}
	return *relation, true, nil
}

func (a *ApiBackend) requireOwnedChild(ctx context.Context, parentID string, childID string) error {
	relation, found, err := a.ownedRelation(ctx, parentID, childID)
	if err != nil {
		return err
	}
	if !found || relation.Kind != core.SubagentKindWorker {
		return fmt.Errorf("session %s does not belong to parent %s", childID, parentID)
	}
	return nil
}

func (a *ApiBackend) resolveOwnedChild(ctx context.Context, parentID string, requestedID string) (string, error) {
	return apiBlocking(ctx, "resolve sub-agent close target", func() (string, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return "", err
		}
		childID, err := resolveSessionTarget(&loaded.State, targetResolutionScopeAgentChild{owner: parentID}, requestedID)
		if err != nil {
			return "", err
		}
		// The state snapshot omits relations with an unavailable parent.
		relation, err := store.LoadSubagent(childID)
		if err != nil {
			return "", err
		}
		if relation != nil && relation.Kind.IsHiddenFromAgents() {
			return "", core.RefusalUnusablef("target session %s does not exist or was destroyed", requestedID)
		}
		if owned, found := loaded.State.Subagents.Get(childID); !found || owned.ParentSessionID != parentID || owned.Kind != core.SubagentKindWorker {
			return "", fmt.Errorf("session %s does not belong to parent %s", requestedID, parentID)
		}
		return childID, nil
	})
}

// resolveListedChild resolves a list_agents child_session_id: the
// same exact-or-unique-prefix rule as close, scoped to the parent's
// own worker children only, so a top-level peer sharing the prefix
// neither resolves nor makes the lookup ambiguous. The scope
// itself enforces ownership and kind, so no post-check is needed.
func (a *ApiBackend) resolveListedChild(ctx context.Context, parentID string, requestedID string) (string, error) {
	return apiBlocking(ctx, "resolve list_agents child", func() (string, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return "", err
		}
		return resolveSessionTarget(&loaded.State, targetResolutionScopeOwnChildren{owner: parentID}, requestedID)
	})
}

// Decide what a child that ended its turn owes before its report can go
// to the parent, and send the one prompt that decision calls for: a
// handback reminder, or, for a child held while processes it started
// run, the follow-up that is due. The parent's completion report waits
// for that prompt's turn, including after daemon recovery.
//
// The caller passes the turn, the worker's liveness, what is queued or
// running and whether a harness turn of the worker's own may be about to
// open, all from the live snapshot it just saw: the store's copy can lag
// it, and deciding from an older turn could skip a prompt the parent
// needs.
func (a *ApiBackend) RemindSubagentToHandBack(ctx context.Context, childSessionID string, handbackTool bool, lastTurn *core.MaterializedTurnOutcome, liveness *core.Liveness, inFlight []string, turnImminent bool) (ReportNudge, error) {
	switch core.ReminderAdmissionOf(handbackTool, inFlight) {
	case core.ReminderAdmissionFollowUpSent:
		return ReportNudgeFollowUpSent{}, nil
	case core.ReminderAdmissionNotOwed:
		return ReportNudgeNotOwed{}, nil
	case core.ReminderAdmissionInspectReport:
	}
	report, err := apiBlocking(ctx, "load sub-agent report", func() (core.SubagentReport, error) {
		return store.LoadSubagentReport(childSessionID)
	})
	if err != nil {
		return nil, err
	}
	nowMs := core.EpochMillis()
	state := core.ReportStateOf(handbackTool, &report, lastTurn, liveness, nil, nowMs)
	var commandID string
	var command core.RelayCommand
	var followUpKind *core.HoldFollowUpKind
	switch decision := core.ReminderStep(state, turnImminent).(type) {
	case core.ReminderDecisionRemind:
		commandID = core.HandbackReminderCommandID(lastTurn.CompletedOrdinal)
		command = core.RelayCommandHandbackReminder{
			CompletedCommandID: lastTurn.CommandID,
			CompletedOrdinal:   lastTurn.CompletedOrdinal,
			Running:            a.reminderRunningLines(ctx, childSessionID, lastTurn),
		}
	case core.ReminderDecisionPending:
		return ReportNudgePending{}, nil
	case core.ReminderDecisionHold:
		return ReportNudgeHolding{}, nil
	case core.ReminderDecisionFollowUp:
		kind := decision.Kind
		commandID = core.HoldFollowUpCommandID(kind, lastTurn.CompletedOrdinal)
		command = core.RelayCommandHoldFollowUp{
			CompletedCommandID: lastTurn.CommandID,
			CompletedOrdinal:   lastTurn.CompletedOrdinal,
			Kind:               kind,
			Running:            decision.Running,
		}
		followUpKind = &kind
	case core.ReminderDecisionNotOwed:
		return ReportNudgeNotOwed{}, nil
	}
	isFollowUp := followUpKind != nil
	submit := func() error {
		handle, err := a.sessions.Session(ctx, childSessionID)
		if err != nil {
			return fmt.Errorf("session %s is not running: %w", childSessionID, err)
		}
		_, err = handle.Submit(ctx, commandID, command)
		return err
	}
	submitted := submit()
	forCommandID := lastTurn.CommandID
	var unconfirmedErr client.DeliveryUnconfirmed
	var refusedErr client.Refused
	unconfirmed := submitted != nil && errors.As(submitted, &unconfirmedErr)
	refused := submitted != nil && errors.As(submitted, &refusedErr)
	imminent := unconfirmed && followUpKind != nil && *followUpKind == core.HoldFollowUpKindProcessesExited &&
		a.liveTurnImminent(ctx, childSessionID)
	switch core.ReminderSubmissionOf(submitted == nil, isFollowUp, unconfirmed, refused, imminent).(type) {
	case core.ReminderSubmissionFollowUpSent:
		return ReportNudgeFollowUpSent{}, nil
	case core.ReminderSubmissionRecordReminder:
		reminder := core.HandbackReminder{
			CommandID:    commandID,
			ForCommandID: forCommandID,
			SentAtMs:     core.EpochMillis(),
		}
		if _, err := apiBlocking(ctx, "record handback reminder", func() (struct{}, error) {
			return struct{}{}, store.RecordHandbackReminder(childSessionID, &reminder)
		}); err != nil {
			return nil, err
		}
		return ReportNudgePending{}, nil
	case core.ReminderSubmissionHold:
		return ReportNudgeHolding{}, nil
	case core.ReminderSubmissionRetry:
		return nil, submitted
	case core.ReminderSubmissionRetryFollowUp:
		return nil, fmt.Errorf("could not prompt a held sub-agent: %w", submitted)
	case core.ReminderSubmissionRecordFailed:
		if isFollowUp {
			slog.Info("a held sub-agent moved on before its follow-up; its last turn is reported", "child_session_id", childSessionID, "error", errorChainText(submitted))
		} else {
			slog.Warn("could not prompt a sub-agent to hand back its report", "child_session_id", childSessionID, "error", errorChainText(submitted))
		}
		label := "record failed handback reminder"
		if isFollowUp {
			label = "record refused hold follow-up"
		}
		if _, err := apiBlocking(ctx, label, func() (struct{}, error) {
			return struct{}{}, store.RecordHandbackReminderFailed(childSessionID, forCommandID)
		}); err != nil {
			return nil, err
		}
		return ReportNudgeNotOwed{}, nil
	}
	panic("unclassified reminder submission")
}

// The worker's own answer, read now, to whether a harness turn of its own
// may be about to open. A submitted wake can be refused on that fact
// before the observation that decided the wake caught up with it.
func (a *ApiBackend) liveTurnImminent(ctx context.Context, childSessionID string) bool {
	handle, found, err := a.sessionHandleOf(ctx, childSessionID)
	if err != nil || !found {
		return false
	}
	view := handle.View()
	if view.Snapshot == nil || !view.Connected {
		return false
	}
	return view.Snapshot.Operational.Get().TurnImminent
}

// The processes a handback reminder names, for a child whose worker can
// carry them (relay protocol 67 or later).
func (a *ApiBackend) reminderRunningLines(ctx context.Context, childSessionID string, lastTurn *core.MaterializedTurnOutcome) []string {
	if lastTurn.WorkFacts == nil {
		return []string{}
	}
	supported := false
	if handle, found, err := a.sessionHandleOf(ctx, childSessionID); err == nil && found {
		if snapshot := handle.View().Snapshot; snapshot != nil {
			version := snapshot.Operational.Get().RelayProtocolVersion
			supported = version != nil && *version >= core.RelayWorkLivenessProtocol
		}
	}
	if supported {
		return core.RunningProcessLines(lastTurn.WorkFacts)
	}
	return []string{}
}

// Whether the park of a child that was just reported waits for its
// parent's turn. It does while the processes the child's last turn left
// are alive and the parent is still running the turn that received (or
// will receive) the child's report: the parent may tell the child to
// continue, and a park stops those processes.
//
// The parent's worker owns the delivery facts, read from its live
// snapshot each time; the outbox row says whether it accepted the report.
// A parent that is not running, or a child whose processes are gone,
// opens the gate.
func (a *ApiBackend) ParkWaitsForParentTurn(ctx context.Context, parentSessionID string, childSessionID string, completedOrdinal uint64, liveness *core.WorkLiveness) (bool, error) {
	if liveness == nil || liveness.CompletedOrdinal != completedOrdinal || liveness.Alive == 0 {
		return false, nil
	}
	if record, found := a.exports.SessionRecord(parentSessionID); !found || record.State != core.SessionStateRunning {
		return false, nil
	}
	mail, err := apiBlocking(ctx, "load child report mail", func() (*store.ReportMail, error) {
		return store.LoadReportMail(parentSessionID, childSessionID)
	})
	if err != nil {
		return false, err
	}
	if mail == nil {
		return false, nil
	}
	handle, found, err := a.sessionHandleOf(ctx, parentSessionID)
	if err != nil {
		return false, err
	}
	var parent *core.ManagedSessionSnapshot
	if found {
		parent = handle.View().Snapshot
	}
	return !reportTurnEnded(mail.Key, mail.AcceptedOrdinal, parent), nil
}

// Return the worker's atomic idle reservation outcome. The coordinator
// retains a busy park separately from the already delivered notice.
func (a *ApiBackend) ParkSubagent(ctx context.Context, childSessionID string, completedOrdinal uint64) (core.ParkOutcome, error) {
	return a.exports.ParkSubagent(ctx, childSessionID, completedOrdinal)
}

// liveTargetFacts is what requireLiveTarget reads: ExportRuntime's, and the
// runtime's own for the session terminal.
type liveTargetFacts interface {
	CheckoutRecord(sessionID string) (record core.SessionRecord, live, found bool)
	StoppedCheckoutKept(ctx context.Context, sessionID string) (bool, error)
	ChildParkSnapshot(sessionID string) (core.SessionRecord, core.ChildLife, bool, bool)
}

// Refuse a request that needs the session's checkout or its worker when the
// session has no checkout to read (core.SessionRecord.HasLiveCheckout),
// rather than run a command on a target that no longer holds its work or
// cannot be addressed at all, or reach a resource that now has its name. A
// stopped session whose target may still hold a checkout no verified recovery
// copy covers (controller.Controller.StoppedCheckoutKept) is told where that
// checkout is, since Resume runs the same refused cleanup first.
func requireLiveTarget(ctx context.Context, exports liveTargetFacts, sessionID string) error {
	record, live, found := exports.CheckoutRecord(sessionID)
	if !found {
		return core.RefusalPreconditionf("unknown session %s", sessionID)
	}
	return liveTargetRefusal(ctx, exports, &record, live)
}

// liveTargetRefusal is requireLiveTarget's decision on a record the caller
// already read, and live is HasLiveCheckout of it under the configuration of
// the same snapshot, so a caller that goes on to use that snapshot decides
// and acts on one record. The other facts only choose the refusal's words.
func liveTargetRefusal(ctx context.Context, exports liveTargetFacts, record *core.SessionRecord, live bool) error {
	if live {
		return nil
	}
	if record.State == core.SessionStateStopped && record.Target != nil {
		kept, err := exports.StoppedCheckoutKept(ctx, record.ID)
		if err != nil {
			return err
		}
		if kept {
			return record.KeptCheckoutRefusal()
		}
	}
	if _, life, _, found := exports.ChildParkSnapshot(record.ID); found && (life == core.ChildLifeAutoSuspended || life == core.ChildLifeAutoSuspending) {
		return core.RefusalPreconditionf("session %s was auto-suspended while idle and has no live target; send_message to it or run `%s` first", record.ID, core.MjCommand("resume --session "+record.ID))
	}
	return core.RefusalPreconditionf("session %s has no live target; resume it first", record.ID)
}

// lostCheckoutRefusal is what a failed read of a session's checkout returns:
// the refusal of a session with no checkout when the failure found its
// target gone (ExportRuntime.ObserveFailedCheckoutRead), else err.
func (a *ApiBackend) lostCheckoutRefusal(ctx context.Context, sessionID string, err error) error {
	if !a.checkoutLost(ctx, sessionID, err) {
		return err
	}
	if refusal := requireLiveTarget(ctx, a.exports, sessionID); refusal != nil {
		return refusal
	}
	return err
}

// checkoutLost is whether a failed read of a session's checkout found its
// target gone (ExportRuntime.ObserveFailedCheckoutRead).
func (a *ApiBackend) checkoutLost(ctx context.Context, sessionID string, err error) bool {
	return checkoutReadFailed(ctx, err, false) && a.exports.ObserveFailedCheckoutRead(ctx, sessionID)
}

func pushTurnActive(session *core.MaterializedSession) bool {
	_, running := session.Execution.(core.MaterializedExecutionStateRunning)
	return running || session.ActiveTurn != nil
}

// Check the daemon's lifecycle decision even before the worker or record
// reflects it. The worker snapshot still owns the latest turn state.
func (a *ApiBackend) requirePushReady(ctx context.Context, sessionID string) error {
	if err := a.exports.CheckPushLifecycle(sessionID); err != nil {
		return err
	}
	if err := requireLiveTarget(ctx, a.exports, sessionID); err != nil {
		return err
	}
	handle, err := a.sessions.Session(ctx, sessionID)
	if err != nil {
		return nil
	}
	snapshot := handle.View().Snapshot
	if snapshot == nil {
		return nil
	}
	if pushTurnActive(&snapshot.Materialized) {
		return core.RefusalPreconditionf("this session is running a turn; cancel or wait for it before pushing")
	}
	return nil
}

// Whether a session in this state may have a worker running its turn.
func recordMayBeRunning(state core.SessionState) bool {
	switch state {
	case core.SessionStateProvisioning, core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateCheckpointing:
		return true
	default:
		return false
	}
}

func pendingSpawnEntries(ctx context.Context, parent string, snapshot *core.ManagedSessionSnapshot, onlyRequestID *string) (map[string]any, error) {
	type spawnRequest struct {
		id       string
		taskName string
	}
	var requests []spawnRequest
	if snapshot != nil {
		for _, request := range *snapshot.SubagentRequests.Get() {
			switch action := request.Action.(type) {
			case core.SubagentToolActionSpawn:
				requests = append(requests, spawnRequest{request.RequestID, action.TaskName})
			case core.SubagentToolActionSpawnOrchestrator:
				requests = append(requests, spawnRequest{request.RequestID, action.TaskName})
			default:
			}
		}
	}
	// A spawn_request_id lookup loads only that spawn's delegation:
	// unrelated pending spawns are not read at all.
	if onlyRequestID != nil {
		requests = slices.DeleteFunc(requests, func(request spawnRequest) bool {
			return request.id != *onlyRequestID
		})
	}
	if len(requests) == 0 {
		return map[string]any{}, nil
	}
	return apiBlocking(ctx, "read pending spawns", func() (map[string]any, error) {
		pending := map[string]any{}
		for _, request := range requests {
			entry := jsonvalue.Object{
				{Key: "request_id", Value: request.id},
				{Key: "task_name", Value: request.taskName},
				{Key: "status", Value: "pending_registration"},
			}
			if _, stored, err := store.LoadDelegation(parent, request.id); err != nil {
				return nil, err
			} else if stored != nil {
				if !stored.Result.IsError {
					continue
				}
				entry.Set("status", "failed")
				entry.Set("error", stored.Result.Message)
			}
			pending[request.id] = entry
		}
		return pending, nil
	})
}

// The liveness a connected worker view publishes; without one it is unknown.
func livenessOf(view *client.ManagedSessionView) core.Liveness {
	if view != nil && view.Connected && view.Snapshot != nil {
		return core.Liveness{Known: true, Liveness: view.Snapshot.Operational.Get().WorkLiveness}
	}
	return core.Liveness{Known: false}
}

// Whether the parent turn that received a child's report has ended: the
// parent's worker accepted the event, the snapshot shows that acceptance, the
// event is no longer waiting for the agent, and the parent is idle. A parent
// that is idle with the event delivered ended the turn it was delivered in;
// one with the event still waiting is about to run it.
func reportTurnEnded(key string, acceptedOrdinal *uint64, parent *core.ManagedSessionSnapshot) bool {
	return core.ReportTurnEnded(key, acceptedOrdinal, parent)
}

// What a child owes before its report can go to the parent, after the prompt
// that was due has been sent.
//
//sumtype:decl
type ReportNudge interface{ isReportNudge() }

// Nothing is owed: report the turn as it stands.
type ReportNudgeNotOwed struct{}

// A reminder is on its way or already ran; the child's next turn is what
// will be judged.
type ReportNudgePending struct{}

// A hold follow-up is queued or was just sent. Unlike a reminder it is
// not marked done: a queue that drops it is seen on the next observation
// and it is sent again under the same id.
type ReportNudgeFollowUpSent struct{}

// The child waits on processes it started, or on a harness turn of its
// own that may be about to open. Nothing is reported or stopped until the
// worker publishes a change.
type ReportNudgeHolding struct{}

func (ReportNudgeNotOwed) isReportNudge()      {}
func (ReportNudgePending) isReportNudge()      {}
func (ReportNudgeFollowUpSent) isReportNudge() {}
func (ReportNudgeHolding) isReportNudge()      {}

// The notice that tells a parent one message to its child was not delivered:
// the child's own state, whether it can take the message again, what is still
// queued for it, and that one failed delivery. What the child's finish says
// (its output, facts and failure) is its finish report's to tell.
//
// A question to the oracle takes the oracle's report path, which names no
// session and points to `ask_oracle`; `send_message` refuses the oracle.
// Every worker's oracle path heads a report "answered" only for the state
// `completed`, so the notice carries the question's outcome as its state.
func failedDeliveryNotice(inputs *inputProgress, child *notificationChildSnapshot, failed *failedDelivery) (store.FailedDeliveryNotice, error) {
	id := child.relation.ChildSessionID
	if child.relation.Kind == core.SubagentKindOracle {
		entry := jsonvalue.Object{
			{Key: "oracle", Value: true},
			{Key: "child_session_id", Value: id},
			{Key: "task_name", Value: child.relation.TaskName},
			{Key: "state", Value: "not-delivered"},
			{Key: "finished", Value: false},
			{Key: "failure", Value: jsonvalue.Object{
				{Key: "kind", Value: "question_not_delivered"},
				{Key: "summary", Value: fmt.Sprintf("Your question was not delivered: %s. Ask again with ask_oracle.", strings.TrimRight(failed.Error, "."))},
			}},
			{Key: "message_deliveries", Value: []any{failed.Delivery}},
			{Key: "output", Value: nil},
			{Key: "report_dir", Value: nil},
		}
		report, err := finishedReportOf(&entry)
		if err != nil {
			return store.FailedDeliveryNotice{}, err
		}
		return store.FailedDeliveryNotice{RequestID: failed.RequestID, Report: report}, nil
	}
	entry := &jsonvalue.Object{
		{Key: "child_session_id", Value: id},
		{Key: "child_name", Value: liveChildName(child.record, child.relation.TaskName)},
		{Key: "task_name", Value: child.relation.TaskName},
		{Key: "state", Value: child.state},
		{Key: "finished", Value: false},
		{Key: "message_deliveries", Value: []any{failed.Delivery}},
		{Key: "output", Value: nil},
		{Key: "report_dir", Value: nil},
	}
	inputs.AnnotatePending(id, entry)
	markParkedObserved(entry, child.observation)
	markPromptable(entry, child.state, &child.progress, child.record, child.observation.isAutoSuspended())
	report, err := finishedReportOf(entry)
	if err != nil {
		return store.FailedDeliveryNotice{}, err
	}
	return store.FailedDeliveryNotice{RequestID: failed.RequestID, Report: report}, nil
}

// statusProgress is the child's progress as the pure status projection reads
// it.
func statusProgress(progress *childProgress) core.Progress {
	var reportView core.ReportView
	switch selection := progress.reportView.(type) {
	case childReportSelectionUnloaded:
		reportView = core.ReportViewUnloaded{}
	case childReportSelectionSelected:
		if selection.value == nil {
			reportView = core.ReportViewAbsent{}
		} else {
			reportView = core.ReportViewPresent{View: selection.value.FinalMessage}
		}
	default:
		panic(fmt.Sprintf("unclassified child report selection %T", progress.reportView))
	}
	var finishedSpan *[2]uint64
	if progress.FinishedSpan != nil {
		finishedSpan = &[2]uint64{progress.FinishedSpan.V0, progress.FinishedSpan.V1}
	}
	waitingForWorker := false
	switch progress.state.(type) {
	case childStateWaitingForWorker, childStateDeciding, childStateRetryOwed:
		waitingForWorker = true
	default:
	}
	var failure *core.ProgressFailure
	if state, reason, found := childStateFailureOutput(progress.state); found {
		failure = &core.ProgressFailure{State: state, Reason: reason}
	}
	return core.Progress{
		FinishedSpan:         finishedSpan,
		LastCompletedOrdinal: progress.LastCompletedOrdinal,
		Report:               progress.Report,
		AwaitedOrdinal:       progress.AwaitedOrdinal,
		Answer:               progress.Answer,
		WaitingForWorker:     waitingForWorker,
		Failure:              failure,
		WakeError:            progress.wakeError != nil || progress.accountHeld(),
		ReportView:           reportView,
	}
}

// What makes a child's finish new for its parent. A failed message delivery
// is not part of it: it keeps the child's own state (#1381) and is told by a
// notice of its own (#1459), so a failure never hides, moves or repeats a
// finish.
func finishIdentity(state string, output *string, progress *childProgress) core.SubagentFinishIdentity {
	status := statusProgress(progress)
	return core.FinishIdentity(state, output, &status)
}

// Queued input predicts a running child only if its wake can proceed.
// Account holds can change without a write to the child's record or mail.
func (i *inputProgress) childStatus(id string, obs childLifecycleObservation, summary *core.MaterializedSessionSummary, start sessionruntime.StartStatus, progress *childProgress, deliveries []store.ProjectedMailboxDelivery, holds controller.AccountHolds) (string, *string, bool) {
	auto := obs.isAutoSuspended()
	_, pending := start.(sessionruntime.StartStatusPending)
	_, failed := start.(sessionruntime.StartStatusFailed)
	if !obs.closeRequested && !pending && !failed && obs.record != nil && obs.life != nil &&
		(*obs.life == core.ChildLifeParked || *obs.life == core.ChildLifeAutoSuspended) &&
		slices.ContainsFunc(deliveries, func(d store.ProjectedMailboxDelivery) bool { return d.WakesRecipient }) {
		progress.memoryDependent = true
		if reason, held := holds(obs.record.LastProfile); held {
			progress.state = childStateFailed{state: "failed", reason: reason.English(), accountHeld: true}
			return subagentStatus(obs.record, summary, start, nil, false, progress, auto)
		}
	}
	state, output, finished := subagentStatus(obs.record, summary, start, nil, obs.closeRequested, progress, auto)
	return i.Status(id, obs.record, struct {
		V0 string
		V1 *string
		V2 bool
	}{state, output, finished}, auto)
}

// subagentStatus classifies a child session and chooses the output its parent
// reads; the rule is `core.SubagentStatusFor`.
func subagentStatus(record *core.SessionRecord, summary *core.MaterializedSessionSummary, start sessionruntime.StartStatus, finishedTurnMessage *string, closing bool, progress *childProgress, auto ...bool) (string, *string, bool) {
	var statusStart core.Start
	switch start := start.(type) {
	case sessionruntime.StartStatusPending:
		statusStart = core.StartPending{}
	case sessionruntime.StartStatusSubmitted:
		statusStart = core.StartSubmitted{TurnID: start.TurnID}
	case sessionruntime.StartStatusFailed:
		statusStart = core.StartFailed{Message: start.Message}
	}
	status := statusProgress(progress)
	isAuto := len(auto) > 0 && auto[0]
	result := core.SubagentStatusForObserved(record, summary, statusStart, finishedTurnMessage, closing, &status, isAuto)
	return result.State, result.Output, result.Done
}

// A child's turns as the readers see them (the committed snapshot, or the
// store in a process without the writer): the completion ordinal of its last
// finished turn, and whether a turn is running now.
func loadChildTurns(childID string) (*uint64, bool, error) {
	var state *store.MaterializedTurnState
	committed, err := store.WriterCommittedState()
	if err != nil {
		return nil, false, err
	}
	if committed != nil {
		session := committed.State.Sessions.GetShared(childID)
		if session == nil {
			return nil, false, nil
		}
		if store.SessionRuntimeStateRetained(session) {
			if turn := committed.Turns.GetShared(childID); turn != nil {
				held := turn.State
				state = &held
			}
		} else {
			state, err = store.LoadMaterializedTurnOutcome(childID)
			if err != nil {
				return nil, false, err
			}
		}
	} else {
		state, err = store.LoadMaterializedTurnOutcome(childID)
		if err != nil {
			return nil, false, err
		}
	}
	if state == nil {
		return nil, false, nil
	}
	var last *uint64
	if state.LastTurnOutcome != nil {
		ordinal := state.LastTurnOutcome.CompletedOrdinal
		last = &ordinal
	}
	return last, state.ActiveTurn != nil, nil
}

// What a reconcile found for each of a parent's children.
//
// Rust derives: Default
type reconciled struct {
	parentClosing bool
	children      map[string]childDisposition
	// The children whose disposition read something the store cannot say has
	// changed (see childProgress.memoryDependent), or that this reconcile
	// wrote a report for. None of them can be recorded as checked.
	memory map[string]struct{}
}

//sumtype:decl
type childDisposition interface{ isChildDisposition() }

// The child's finish is reported, now or earlier.
type childDispositionReported struct{}

// Review can end without a new child observation, so retry this finish.
type childDispositionAwaitingReview struct{}

// There is no report to make, and why.
type childDispositionNotNews struct {
	value string
}

// The reconcile's view of the child is that it has not finished. That is not
// "not news": it can be a child that did finish seen through a view that is
// behind, or one that went on to a newer turn; the caller, which holds the
// ending it asks about, tells which.
type childDispositionNotFinished struct{}

func (childDispositionAwaitingReview) isChildDisposition() {}
func (childDispositionReported) isChildDisposition()       {}
func (childDispositionNotNews) isChildDisposition()        {}
func (childDispositionNotFinished) isChildDisposition()    {}

// Whether the parent has been told of one child's finish.
//
//sumtype:decl
type childReport interface{ isChildReport() }

// The report is enqueued and the child's marker covers the finish.
type childReportTold struct{}

// There is nothing to tell, for the reason given: the finish is not news.
type childReportNotNews struct {
	value string
}

// The reconcile does not see the child as finished.
type childReportNotFinished struct{}

// News, but not reported yet: the readers' snapshot has not caught up with
// the finish, or the enqueue skipped it. Ask again.
type childReportAwaiting struct{}

func (childReportTold) isChildReport()        {}
func (childReportNotNews) isChildReport()     {}
func (childReportNotFinished) isChildReport() {}
func (childReportAwaiting) isChildReport()    {}

//sumtype:decl
type childReportSelection interface{ isChildReportSelection() }

type childReportSelectionUnloaded struct{}

type childReportSelectionSelected struct {
	value *store.ChildReportView
}

func (childReportSelectionUnloaded) isChildReportSelection() {}
func (childReportSelectionSelected) isChildReportSelection() {}

// What the store says about a child's answer to its parent's newest prompt.
type childProgress struct {
	parkedHostLossSuppressed bool
	// The completed turn observed here owns only this transcript span.
	FinishedSpan *struct {
		V0 uint64
		V1 uint64
	}
	reportView          childReportSelection
	unansweredEventKeys []string
	// Stable terminal-failure generation even when the turn has no span.
	LastCompletedOrdinal *uint64
	// Where the child's report stands after its last finished turn.
	Report      core.ReportState
	recheckAtMs int64
	// The newest prompt the parent gave the child, by acceptance ordinal.
	AwaitedOrdinal *uint64
	// The outcome owning the child's answer.
	Answer         *core.MaterializedTurnOutcome
	state          childState
	failureMessage *string
	wakeError      *string
	// Whether the decision about this child read something the store cannot
	// say has changed: a live worker, a close or park in flight, or the
	// daemon's record of rejected logins and profile health. The conclusion
	// then cannot be recorded as checked (see reconcileChildren).
	memoryDependent bool
	// The directory on the parent's target where the child writes the
	// details its report points to.
	ReportDir *string
}

// The one verdict shared by reports, their metadata, and park admission.
//
//sumtype:decl
type childState interface{ isChildState() }

type childStateNoFailure struct{}

// The matching worker publication is still pending or resolves this turn.
type childStateWaitingForWorker struct{}

type childStateDeciding struct{}

type childStateRefused struct {
	profileID string
}

type childStateRetryOwed struct{}

type childStateRetryableFailure struct {
	reason string
}

type childStateFailed struct {
	state           string
	reason          string
	providerFailure bool
	accountHeld     bool
}

func (childStateNoFailure) isChildState()        {}
func (childStateWaitingForWorker) isChildState() {}
func (childStateDeciding) isChildState()         {}
func (childStateRefused) isChildState()          {}
func (childStateRetryOwed) isChildState()        {}
func (childStateRetryableFailure) isChildState() {}
func (childStateFailed) isChildState()           {}

// Rust: `ChildState::from_login_verdict`.
func childStateFromLoginVerdict(profileID string, verdict core.LoginFailureVerdict, detail string) childState {
	var reason string
	switch verdict := verdict.(type) {
	case core.LoginFailureVerdictDeciding:
		return childStateDeciding{}
	case core.LoginFailureVerdictRefused:
		return childStateRefused{profileID: profileID}
	case core.LoginFailureVerdictRetryOwed:
		return childStateRetryOwed{}
	case core.LoginFailureVerdictRenewed:
		reason = "the login was renewed after this authentication failure"
	case core.LoginFailureVerdictUnrefused:
		reason = fmt.Sprintf("a refusal of the current login was not established (%s)", verdict.Reason)
	default:
		panic(fmt.Sprintf("unhandled login failure verdict %T", verdict))
	}
	return childStateRetryableFailure{
		reason: fmt.Sprintf("For profile %s, %s. Use `send_message` to continue the child with its current credentials. The original error was %s", profileID, reason, detail),
	}
}

// Rust: `ChildState::failure_output`.
func childStateFailureOutput(self childState) (string, string, bool) {
	switch state := self.(type) {
	case childStateRefused:
		return "failed", fmt.Sprintf("profile %s: %s", state.profileID, core.LoginInvalidReason(state.profileID)), true
	case childStateRetryableFailure:
		return "failed", state.reason, true
	case childStateFailed:
		return state.state, state.reason, true
	case childStateNoFailure, childStateWaitingForWorker, childStateDeciding, childStateRetryOwed:
		return "", "", false
	default:
		panic(fmt.Sprintf("unclassified child state %T", self))
	}
}

// Whether the child still owes its initial answer or the parent's newest
// prompt. Registration publishes an idle child before startup or prompt
// acceptance exists; only a recorded finished turn can end that wait.
// `submitted` is the first prompt's ordinal while startup remembers it.
func (c *childProgress) awaitingPrompt(submitted *uint64) bool {
	status := statusProgress(c)
	return status.AwaitingPrompt(submitted)
}

func (c *childProgress) reportSpan() (uint64, uint64, bool) {
	switch selection := c.reportView.(type) {
	case childReportSelectionSelected:
		if selection.value == nil {
			return 0, 0, false
		}
		return selection.value.TurnStartPosition, selection.value.CompletedOrdinal, true
	case childReportSelectionUnloaded:
		if c.FinishedSpan == nil {
			return 0, 0, false
		}
		return c.FinishedSpan.V0, c.FinishedSpan.V1, true
	}
	return 0, 0, false
}

func applyProjectedChildReport(progress *childProgress, view *store.ChildReportView, deliveries []store.ProjectedMailboxDelivery) {
	progress.unansweredEventKeys = nil
	for _, delivery := range deliveries {
		if delivery.Status == core.ProjectedMailboxStatusUnanswered && delivery.FromParent {
			progress.unansweredEventKeys = append(progress.unansweredEventKeys, delivery.EventKey)
		}
	}
	if view != nil {
		isCurrent := progress.Answer != nil && progress.Answer.CommandID == view.CommandID
		if view.Handback != nil {
			progress.Report = core.ReportStateDelivered{Message: view.Handback.Message}
		} else if !isCurrent {
			progress.Report = core.ReportStateFallback{}
		}
		held := *view
		progress.reportView = childReportSelectionSelected{value: &held}
		return
	}
	progress.reportView = childReportSelectionSelected{value: nil}
}

func synthesizedChildSummary(id string, execution core.MaterializedExecutionState) core.MaterializedSessionSummary {
	return core.MaterializedSessionSummary{
		SessionID:                         id,
		AppliedEventOrdinal:               0,
		LastActivityAtMs:                  nil,
		Execution:                         execution,
		SessionTitle:                      nil,
		LastAgentMessage:                  nil,
		LastUserMessage:                   nil,
		LastAgentMessageFollowsLastUser:   false,
		AgentMessageLatestContentOrdinals: []uint64{},
		InterruptionEventOrdinals:         []uint64{},
	}
}

// The facts a child's progress reads, whichever snapshot they came from.
type childProgressFacts struct {
	handbackTool   bool
	report         *core.SubagentReport
	active         *core.MaterializedTurn
	last           *core.MaterializedTurnOutcome
	wakeError      *string
	failureMessage *string
}

// The one assembly rule for a child's progress. Committed records and store
// snapshots both supply the same facts, so the two paths cannot disagree.
func assembleChildProgress(facts childProgressFacts, liveness *core.Liveness) childProgress {
	var inFlight []string
	if facts.active != nil {
		inFlight = append(inFlight, facts.active.CommandID)
	}
	var finishedSpan *struct {
		V0 uint64
		V1 uint64
	}
	var lastCompleted *uint64
	if facts.last != nil {
		if facts.last.TurnStartPosition != nil {
			finishedSpan = &struct {
				V0 uint64
				V1 uint64
			}{*facts.last.TurnStartPosition, facts.last.CompletedOrdinal}
		}
		ordinal := facts.last.CompletedOrdinal
		lastCompleted = &ordinal
	}
	var answer *core.MaterializedTurnOutcome
	if facts.last != nil {
		held := *facts.last
		answer = &held
	}
	evaluatedAtMs := core.EpochMillis()
	report := core.ReportStateOf(facts.handbackTool, facts.report, facts.last, liveness, inFlight, evaluatedAtMs)
	var recheckAtMs int64
	switch state := report.(type) {
	case core.ReportStatePending:
		if !state.Remind && facts.report.Reminder != nil && !slices.Contains(inFlight, facts.report.Reminder.CommandID) {
			if deadline := core.SaturatingAddInt64(facts.report.Reminder.SentAtMs, core.HandbackReminderGraceMs); deadline > evaluatedAtMs {
				recheckAtMs = deadline
			}
		}
	case core.ReportStateHeld:
		// The child's worker publishes every end of the hold.
	case core.ReportStateDelivered, core.ReportStateFallback:
		// A delivered or fallen-back report is settled: no clock decides it
		// again, so there is nothing to recheck.
	}
	return childProgress{
		recheckAtMs:          recheckAtMs,
		reportView:           childReportSelectionUnloaded{},
		unansweredEventKeys:  nil,
		FinishedSpan:         finishedSpan,
		LastCompletedOrdinal: lastCompleted,
		Report:               report,
		AwaitedOrdinal:       facts.report.AwaitedOrdinal,
		Answer:               answer,
		state:                childStateNoFailure{},
		wakeError:            facts.wakeError,
		failureMessage:       facts.failureMessage,
		ReportDir:            facts.report.ReportDir,
	}
}

// Derive one child's progress from a store snapshot.
func childProgressFromSnapshot(snapshot *store.ChildProgressSnapshot, liveness *core.Liveness) childProgress {
	var active *core.MaterializedTurn
	var last *core.MaterializedTurnOutcome
	if snapshot.TurnState != nil {
		active, last = snapshot.TurnState.ActiveTurn, snapshot.TurnState.LastTurnOutcome
	}
	var wakeError *string
	if message, found := childWakeError(snapshot.Session); found {
		wakeError = &message
	}
	return assembleChildProgress(childProgressFacts{
		handbackTool: snapshot.Subagent != nil && snapshot.Subagent.HandbackTool,
		report:       &snapshot.Report,
		active:       active,
		last:         last,
		wakeError:    wakeError,
		// `child_snapshots` immediately applies
		// `ChildReportSelection::Selected`, so `resolve_child_states` reads
		// `view.final_message` from `ChildReportView` directly; duplicating
		// the failed turn's body here would retain a second copy on every
		// listing and reconciliation.
		failureMessage: nil,
	}, liveness)
}

// A failed wake owns the failure even if an earlier turn delivered a report.
func childWakeError(record *core.SessionRecord) (string, bool) {
	return childWakeErrorObserved(record, false)
}

func childWakeErrorObserved(record *core.SessionRecord, autoSuspended bool) (string, bool) {
	if record == nil || record.LastError == nil {
		return "", false
	}
	if record.State != core.SessionStateParked && !(autoSuspended && record.State == core.SessionStateStopped) {
		return "", false
	}
	return *record.LastError, true
}

// One child's entry in a parent notification. A handback is already within the
// cap; a last message that stands in for one is not, so every output is
// bounded here and marked when it was cut.
func waitAgentEntry(id string, state string, output *string, finished bool, progress *childProgress, oracle bool) any {
	var bounded *string
	truncated := false
	if output != nil {
		var text string
		if oracle {
			text, truncated = core.BoundedOracleReport(*output)
		} else {
			text, truncated = core.BoundedReport(*output)
		}
		bounded = &text
	}
	var source any
	if found, ok := reportSource(state, progress.Report); ok {
		source = found
	}
	agent := &jsonvalue.Object{
		{Key: "child_session_id", Value: id},
		{Key: "report_source", Value: source},
		{Key: "state", Value: state},
		{Key: "finished", Value: finished},
		{Key: "output", Value: optionalValue(bounded)},
		{Key: "report_dir", Value: optionalValue(progress.ReportDir)},
	}
	if truncated {
		agent.Set("truncated", true)
	}
	if oracle {
		agent.Set("oracle", true)
	}
	if state == "failed" {
		switch failure := progress.state.(type) {
		case childStateRefused:
			agent.Set("failure", jsonvalue.Object{
				{Key: "kind", Value: "login_invalid"},
				{Key: "profile_id", Value: failure.profileID},
			})
		case childStateFailed:
			if failure.providerFailure {
				agent.Set("failure", jsonvalue.Object{
					{Key: "kind", Value: "provider_failure"},
					{Key: "summary", Value: failure.reason},
				})
			}
		default:
		}
	}
	if len(progress.unansweredEventKeys) != 0 {
		agent.Set("unanswered_event_keys", stringsValue(progress.unansweredEventKeys))
	}
	return agent
}

// The `facts` object of a `list_agents` entry: the lines of what the child's
// worker observed when its last turn ended, rendered by the same code as the
// mailbox report.
func workFactsEntry(facts *core.WorkFacts, nowMs uint64) any {
	var observedAgo uint64
	if nowMs > facts.ObservedAtMs {
		observedAgo = (nowMs - facts.ObservedAtMs) / 1000
	}
	return jsonvalue.Object{
		{Key: "finish", Value: jsonvalue.Object{
			{Key: "observed_secs_ago", Value: observedAgo},
			{Key: "lines", Value: stringsValue(facts.RenderLines())},
		}},
	}
}

// The facts a finished child's report carries: what its worker recorded in the
// outcome that ended its last turn, or why there are none. A prompt outcome
// without them is from a worker that predates the capture; an ending that was
// not a completed prompt took no observation.
func finishFacts(progress *childProgress) core.WorkFacts {
	if progress.Answer == nil {
		return core.WorkFactsUnavailable("the child ended without a completed turn, so its worker did not observe it")
	}
	turn := progress.Answer
	if turn.WorkFacts != nil {
		return *turn.WorkFacts
	}
	if _, completed := turn.Outcome.(core.TurnOutcomeKindCompleted); completed {
		return core.WorkFactsUnavailable("the child's worker predates this version")
	}
	return core.WorkFactsUnavailable("the turn ended without completing, so its worker took no observation")
}

// What the session list calls a child now, bounded to one line, or the task
// name it was spawned with when the daemon holds no record. A person may
// have renamed the child since it was spawned.
func listTargets(projection *wiretypes.RuntimeProjection, parentID string, now uint64) (any, error) {
	parent := projection.Records.GetShared(parentID)
	if parent == nil {
		return nil, errors.New("parent session disappeared")
	}
	if !(parent.Subagents != nil && parent.Subagents.OrchestratorsEnabled() && !projection.Subagents.ContainsKey(parentID)) {
		return nil, errors.New("list_targets requires orchestrators enabled on a parent using Mjolnir delegation")
	}
	metadata := &projection.Metadata
	config := metadata.Config.Get()
	activeSessions := map[string]uint64{}
	for session := range projection.Records.Values() {
		if session.State.IsActive() {
			activeSessions[session.TargetTemplateID]++
		}
	}
	gib := func(bytes uint64) float64 { return float64(bytes) / float64(uint64(1)<<30) }
	bundleSize := config.BundleContainerSize(parent.BundleID)
	targets := []any{}
	for id, template := range config.EnabledTargets() {
		host := hostCapacityForTarget(metadata, id)
		var reading *core.HostCapacityRow
		if host != nil {
			reading = &host.Reading
		}
		var memory *core.HostMemoryUsage
		if reading != nil {
			if usage, found := reading.HostMemory(); found {
				memory = &usage
			}
		}
		sizing, hasSizing := snapshotTargetContainerSizing(template, metadata, id, bundleSize)
		var defaultContainerSize any
		var defaultContainerSizeSource any
		var capacity any
		if hasSizing {
			defaultContainerSize = jsonvalue.Object{
				{Key: "cpus", Value: sizing.def.Cpus},
				{Key: "memory_gib", Value: gib(sizing.def.MemoryBytes)},
			}
			defaultContainerSizeSource = string(sizing.source)
			if sizing.capacity != nil {
				var remainingMemory any
				if sizing.capacity.Complete {
					remainingMemory = gib(sizing.capacity.Remaining.MemoryBytes)
				}
				capacity = jsonvalue.Object{
					{Key: "committed_cpus", Value: sizing.capacity.Committed.Cpus},
					{Key: "remaining_cpus", Value: sizing.capacity.Remaining.Cpus},
					{Key: "committed_memory_gib", Value: gib(sizing.capacity.Committed.MemoryBytes)},
					{Key: "remaining_memory_gib", Value: remainingMemory},
				}
			}
		}
		var recent any
		if reading != nil && reading.HasReading {
			var sampledAge, cpuPercent, memoryUsed, memoryTotal any
			if reading.SampledAtEpochSeconds != nil {
				sampled := *reading.SampledAtEpochSeconds
				if now > sampled {
					sampledAge = now - sampled
				} else {
					sampledAge = uint64(0)
				}
			}
			if reading.CPUPercent != nil {
				cpuPercent = *reading.CPUPercent
			}
			if memory != nil {
				memoryUsed = gib(memory.UsedBytes)
				memoryTotal = gib(memory.TotalBytes)
			}
			recent = jsonvalue.Object{
				{Key: "sampled_age_seconds", Value: sampledAge},
				{Key: "cpu_percent", Value: cpuPercent},
				{Key: "memory_used_gib", Value: memoryUsed},
				{Key: "memory_total_gib", Value: memoryTotal},
			}
		}
		var last1h any
		if host != nil && host.Last1h != nil {
			window := host.Last1h
			var cpuAverage, cpuMaximum any
			if window.CPUPercentAvg != nil {
				cpuAverage = *window.CPUPercentAvg
			}
			if window.CPUPercentMax != nil {
				cpuMaximum = *window.CPUPercentMax
			}
			last1h = jsonvalue.Object{
				{Key: "window_seconds", Value: window.WindowSeconds},
				{Key: "sample_count", Value: window.SampleCount},
				{Key: "cpu_percent_avg", Value: cpuAverage},
				{Key: "cpu_percent_max", Value: cpuMaximum},
				{Key: "memory_used_gib_avg", Value: gib(window.MemoryUsedBytesAvg)},
				{Key: "memory_used_gib_max", Value: gib(window.MemoryUsedBytesMax)},
			}
		}
		permissions := "guardian"
		if template.IsYolo() {
			permissions = "yolo"
		}
		var machineID, ec2InstanceType, totalCPUs, totalMemory, probeError any
		if machine, found := core.TargetMachineID(template, config.Machines); found {
			machineID = string(machine)
		}
		if reading != nil {
			if reading.EC2InstanceType != nil {
				ec2InstanceType = *reading.EC2InstanceType
			}
			if reading.HasReading {
				totalCPUs = reading.LogicalCores
			}
			if reading.ProbeError != nil {
				probeError = *reading.ProbeError
			}
		}
		if memory != nil {
			totalMemory = gib(memory.TotalBytes)
		}
		targets = append(targets, jsonvalue.Object{
			{Key: "target_id", Value: id},
			{Key: "kind", Value: template.KindName()},
			{Key: "permissions", Value: permissions},
			{Key: "is_current_target", Value: id == parent.TargetTemplateID},
			{Key: "host", Value: jsonvalue.Object{
				{Key: "machine_id", Value: machineID},
				{Key: "ec2_instance_type", Value: ec2InstanceType},
				{Key: "total_cpus", Value: totalCPUs},
				{Key: "total_memory_gib", Value: totalMemory},
			}},
			{Key: "default_container_size", Value: defaultContainerSize},
			{Key: "default_container_size_source", Value: defaultContainerSizeSource},
			{Key: "active_sessions", Value: activeSessions[id]},
			{Key: "capacity", Value: capacity},
			{Key: "usage", Value: jsonvalue.Object{
				{Key: "recent", Value: recent},
				{Key: "last_1h", Value: last1h},
				{Key: "probe_error", Value: probeError},
			}},
		})
	}
	return jsonvalue.Object{{Key: "targets", Value: targets}}, nil
}

func listedAgentRole(relation *core.SubagentRecord, category *string) string {
	return relation.Role(category)
}

func liveDirectChildren(projection *wiretypes.RuntimeProjection) map[string]int {
	counts := map[string]int{}
	for relation := range projection.Subagents.Values() {
		// Use the same live-worker states that count against delegation slots.
		if relation.Kind == core.SubagentKindWorker {
			if record := projection.Records.GetShared(relation.ChildSessionID); record != nil && record.State.HasLiveWorker() {
				counts[relation.ParentSessionID]++
			}
		}
	}
	return counts
}

// agentRepoURLs is the repository links of a session's project, in bundle
// order: a GitHub repository as its web page, another network source
// without credentials, userinfo or query alike. A session without an accepted project reads its
// configured bundle.
func agentRepoURLs(record *core.SessionRecord, projection *wiretypes.RuntimeProjection) []string {
	urls := []string{}
	if record == nil || record.ProjectDirectory != nil || record.ManagedWorktree != nil || projection == nil {
		return urls
	}
	project := record.Project
	if project == nil {
		bundle, found := projection.Metadata.Config.Get().Bundles[record.BundleID]
		if !found {
			return urls
		}
		project = &core.ProjectBundleSnapshot{Bundle: bundle}
	}
	for index := range project.Bundle.Repositories {
		repository := &project.Bundle.Repositories[index]
		if github, ok := project.GithubRepositoryOf(repository); ok {
			urls = append(urls, "https://github.com/"+github.Owner+"/"+github.Repository)
			continue
		}
		source, recorded := project.RecordedSource(repository)
		if !recorded || strings.TrimSpace(source) == "" {
			continue
		}
		if expanded, err := core.ExpandGithubSource(source); err == nil {
			urls = append(urls, core.DisplayURL(expanded))
		}
	}
	return urls
}

func liveAgentSelection(projection *wiretypes.RuntimeProjection, detail *store.SubagentListingDetails, currentProfile *string) core.UsageSelection {
	var current core.EffectiveSessionConfig
	if projection != nil {
		if view := projection.Sessions.GetShared(detail.Relation.ChildSessionID); view != nil && view.Connected && view.Operational != nil {
			operational := view.Operational.Get()
			current = core.EffectiveSessionConfigFromOperational(operational.Config, operational.ConfigOptions)
		}
	}
	sameProfile := currentProfile != nil && *currentProfile == detail.Relation.ProfileID
	// The stored selection belongs to the profile that ran that turn; it may
	// differ from the profile the listing displays when a profile switch and
	// a new turn landed after the projection was captured. A nil
	// SelectionProfile is a legacy turn with no recorded profile.
	selectionMatchesProfile := detail.SelectionProfile == nil ||
		(currentProfile != nil && *detail.SelectionProfile == *currentProfile)
	choose := func(live *string, stored *string, relation *string) *string {
		if live != nil {
			return live
		}
		if selectionMatchesProfile && stored != nil {
			value := *stored
			return &value
		}
		if sameProfile && relation != nil {
			value := *relation
			return &value
		}
		return nil
	}
	return core.UsageSelection{
		Model:  choose(current.Model, detail.Selection.Model, detail.Relation.Model),
		Effort: choose(current.Effort, detail.Selection.Effort, detail.Relation.Effort),
	}
}

func liveChildName(record *core.SessionRecord, taskName string) string {
	if record == nil {
		return core.BoundedOneLine(taskName, core.MessageNameChars)
	}
	return record.MessageName()
}

// markParkedObserved says in a notification or `list_agents` entry that the
// child is parked (or transparently auto-suspended), using the one lifecycle
// observation captured for the child: its turn ended and it holds no
// processes, and the next `send_message` starts it again. The entry is parked
// only when that observation's record is parked or transparently auto-suspended
// with no close requested, so a child whose close is registered reads stopping
// without also carrying parked, and a child merely parking (record still
// running) is not parked yet.
func markParkedObserved(entry any, observation childLifecycleObservation) {
	if observation.record != nil && (observation.isTransparentlyParked() || observation.record.State == core.SessionStateParked) && !observation.closeRequested {
		jsonObjectSet(entry, "parked", true)
	}
}

func (c *childProgress) accountHeld() bool {
	failure, ok := c.state.(childStateFailed)
	return ok && failure.accountHeld
}

// Say in a notification or `list_agents` entry that a child whose last turn
// failed or was interrupted can still be given work: `send_message` runs it
// again. [`SessionState::can_receive_child_work`] decides this for every
// delivery, so this statement and a later `send_message` cannot disagree. A
// child whose login the provider refused is repaired first, so it is not
// marked.
func markPromptable(entry any, state string, progress *childProgress, record *core.SessionRecord, auto ...bool) {
	if (state != "failed" && state != "interrupted") || progress.accountHeld() {
		return
	}
	switch progress.state.(type) {
	case childStateFailed, childStateRetryableFailure:
	default:
		return
	}
	if record != nil && (record.State.CanReceiveChildWork() || (len(auto) > 0 && auto[0])) {
		jsonObjectSet(entry, "promptable", true)
	}
}

// Where a finished child's `output` came from: its handback, or the last
// message of its turn when it handed nothing back. Unfinished and failed
// children have no report.
func reportSource(state string, report core.ReportState) (string, bool) {
	if state != "completed" {
		return "", false
	}
	if _, delivered := report.(core.ReportStateDelivered); delivered {
		return "handback", true
	}
	return "last_message", true
}

func loadStartupStatus(ctx context.Context, sessionID string) (sessionruntime.StartStatus, error) {
	_, status, err := loadStartupContext(ctx, sessionID)
	return status, err
}

func loadStartupContext(ctx context.Context, sessionID string) (*string, sessionruntime.StartStatus, error) {
	// A retained session's latest group is already published, so a `mj wait`
	// status read costs no store connection. Historical groups stay in SQLite
	// until requested. A session absent from the committed catalog has no
	// startup result, even if an orphaned startup row remains.
	committed, err := store.WriterCommittedState()
	if err != nil {
		return nil, nil, err
	}
	if status, known := committed.StartupStatus(sessionID); known {
		return startupContext(status)
	}
	status, err := apiBlocking(ctx, "read durable startup status", func() (*store.StartupGroupStatus, error) {
		return store.LoadLatestStartupStatus(sessionID)
	})
	if err != nil {
		return nil, nil, err
	}
	return startupContext(status)
}

func startupContext(status *store.StartupGroupStatus) (*string, sessionruntime.StartStatus, error) {
	if status == nil {
		return nil, nil, nil
	}
	groupID := status.GroupID
	if status.Failure != nil {
		message := "session startup was rejected"
		if *status.Failure != nil {
			message = **status.Failure
		}
		return groupID, sessionruntime.StartStatusFailed{Message: message}, nil
	}
	if status.Pending {
		return groupID, sessionruntime.StartStatusPending{}, nil
	}
	if done := status.LastDone; done != nil {
		if done.ParseError != "" {
			return nil, nil, errors.New(done.ParseError)
		}
		if done.APIPrompt {
			if done.AcceptedOrdinal == nil {
				return nil, nil, errors.New("completed startup prompt has no acceptance ordinal")
			}
			return groupID, sessionruntime.StartStatusSubmitted{TurnID: *done.AcceptedOrdinal}, nil
		}
	}
	return groupID, nil, nil
}

func submitPromptWithID(ctx context.Context, handle *client.SessionHandle, text string, commandID *string) (uint64, error) {
	var id string
	if commandID != nil {
		id = *commandID
	} else {
		generated, err := core.NewCommandID("api")
		if err != nil {
			return 0, err
		}
		id = generated
	}
	return handle.Submit(ctx, id, core.RelayCommandPrompt{
		Prompt: []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}},
	})
}

// Run one blocking database read off the async runtime, keeping its context.
func apiBlocking[T any](ctx context.Context, label string, job func() (T, error)) (T, error) {
	return blockingTask(ctx, label+" task panicked", job)
}

// Run one blocking export step off the async runtime.
func exportBlocking[T any](ctx context.Context, label string, job func() (T, error)) (T, error) {
	type finished struct {
		value T
		err   error
	}
	var zero T
	joined, joinErr := core.SpawnBlockingIn(ctx, func() finished {
		value, err := job()
		return finished{value, err}
	}).Join(ctx)
	if joinErr != nil {
		if ctx.Err() != nil && errors.Is(joinErr, ctx.Err()) {
			return zero, server.ExportErrorFailed{Err: joinErr}
		}
		return zero, server.ExportErrorFailed{Err: fmt.Errorf("%s task panicked: %w", label, joinErr)}
	}
	if joined.err != nil {
		return zero, server.ExportErrorFailed{Err: joined.err}
	}
	return joined.value, nil
}

// Where one session's work lives on its target.
func exportLayout(ctx context.Context, sessionID string) (controller.SessionExportLayout, error) {
	return exportBlocking(ctx, "resolve the session export layout", func() (controller.SessionExportLayout, error) {
		executor := core.CancellableProcessExecutorWithTimeout(exportTimeout)
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return controller.SessionExportLayout{}, err
		}
		return loaded.SessionExportLayout(sessionID, executor)
	})
}

// The directory on the target the session's agent runs in.
//
// It is the primary repository's directory for every target kind: a bundle
// session's harness is launched in `<workspace root>/<primary destination>`,
// and a bare project session's in its selected project directory, whose
// parent is the layout's workspace root. A relative export path resolves
// here so it means what it meant to the agent that wrote the file (#1079).
func agentWorkingDirectory(layout *controller.SessionExportLayout) (string, error) {
	primary, err := primaryRepository(layout)
	if err != nil {
		return "", err
	}
	return targets.AgentWorkingDirectoryAt(layout.WorkspaceRoot, primary.RelativeDestination), nil
}

// The arguments of `worker diff` for a live session: the repository it works
// in and the base to compare against.
func sessionDiffArguments(layout *controller.SessionExportLayout, options server.DiffOptions) ([]string, error) {
	repository, err := agentWorkingDirectory(layout)
	if err != nil {
		return nil, err
	}
	arguments := []string{"diff", "--repository", repository}
	arguments = append(arguments, sessionBaseArguments(layout, options.Base)...)
	if options.Base == nil && layout.LaunchRecordSession != "" {
		arguments = append(arguments, "--session-id", layout.LaunchRecordSession)
	}
	if options.JSON {
		arguments = append(arguments, "--json")
	}
	for _, path := range options.Paths {
		arguments = append(arguments, "--path="+path)
	}
	return arguments, nil
}

// The arguments naming the commit an export compares against: the caller's
// own, else the session's recorded launch base.
func sessionBaseArguments(layout *controller.SessionExportLayout, requested *string) []string {
	if requested != nil {
		return []string{"--base=" + *requested}
	}
	if worktree := layout.BaseWorktree; worktree != nil {
		if worktree.BaseCommit != nil {
			return []string{"--base", *worktree.BaseCommit}
		}
		// Sessions created before the base was recorded still name
		// their branch, whose reflog says where it started.
		return []string{"--branch", worktree.Branch}
	}
	return nil
}

func primaryRepository(layout *controller.SessionExportLayout) (*checkpoint.CheckpointRepositorySpec, error) {
	for i := range layout.Repositories {
		if layout.Repositories[i].ID == layout.PrimaryRepository {
			return &layout.Repositories[i], nil
		}
	}
	return nil, server.ExportErrorFailed{Err: fmt.Errorf("session workspace has no repository %s", core.RustDebugString(layout.PrimaryRepository))}
}

// The root a file export hands the target, and the path to look up inside it.
//
// A path resolves in the directory the agent runs in, so a plain `secret.txt`
// means the file the agent wrote (#1079). What bounds it depends on the
// layout:
//
//   - With more than one repository, the others sit beside the primary one under
//     the workspace root, so `..` has to reach them. `../other/file` names what
//     `other/file` named when paths resolved at the workspace root, and the
//     workspace root is the boundary.
//   - With one repository there is no sibling to reach, and the workspace root
//     is not a boundary Hel owns: for a bare project session it is the parent
//     directory holding the user's other projects. The agent's own directory is
//     the boundary there, so `../other-project/.env` is refused.
//
// The returned path carries no `..` of its own, so the target-side read keeps
// both its own refusal of a path that tries to leave the root it is handed and
// its canonicalizing check against symlinks out of that root. Nothing on the
// target has to know about this, which keeps older installed workers working.
func exportRootAndPath(layout *controller.SessionExportLayout, relative string) (string, string, error) {
	primary, err := primaryRepository(layout)
	if err != nil {
		return "", "", err
	}
	agentDirectory := targets.TargetJoin(layout.WorkspaceRoot, primary.RelativeDestination)
	var root string
	var resolved []string
	if len(layout.Repositories) > 1 {
		for _, component := range core.PathComponents(primary.RelativeDestination) {
			if pathComponentIsNormal(component) {
				resolved = append(resolved, component)
			}
		}
		root = layout.WorkspaceRoot
	} else {
		root = agentDirectory
	}
	for _, component := range core.PathComponents(relative) {
		switch {
		case component == ".":
		case component == "..":
			if len(resolved) == 0 {
				if len(layout.Repositories) == 1 {
					return "", "", core.RefusalPreconditionf("%s climbs above the directory the agent runs in", relative)
				}
				return "", "", core.RefusalPreconditionf("%s climbs above the session workspace; it was resolved in %s", relative, primary.RelativeDestination)
			}
			resolved = resolved[:len(resolved)-1]
		case pathComponentIsNormal(component):
			resolved = append(resolved, component)
		default:
			return "", "", core.RefusalPreconditionf("%s must be relative to the directory the agent runs in", relative)
		}
	}
	return root, strings.Join(resolved, "/"), nil
}

// The worker `fetch` invocation for a path a caller asked to read.
//
// A relative path resolves in the agent's directory, bounded as
// [`export_root_and_path`] describes. An absolute path is taken as the target
// spells it. Either way the target resolves symlinks and accepts the result
// only inside the export root, the session's sub-agent report root, or the
// target's temporary directory (#1327): the places a session's evidence lives.
func fetchArguments(layout *controller.SessionExportLayout, path string, mode checkpoint.FetchMode) ([]string, error) {
	// Resolving a `..` here would hide a link before it from the worker's check.
	if mode.Keep && core.HasParentDirForSSH(layout.Backend.HostOS(), path) {
		return nil, core.RefusalPreconditionf("%s is not in a .mj/keep directory", strings.ToValidUTF8(path, "\ufffd"))
	}
	root, targetPath, err := fetchTargetPath(layout, path)
	if err != nil {
		return nil, err
	}
	arguments := append([]string{"fetch"}, pathArguments(targetPath, path)...)
	arguments = append(arguments, "--root", root, "--root", layout.ReportRoot, "--temp")
	if mode.Keep {
		arguments = append(arguments, "--keep")
	}
	if mode.List {
		arguments = append(arguments, "--list")
	}
	if mode.Sort != nil {
		arguments = append(arguments, "--sort", *mode.Sort)
	}
	if mode.Offset != nil {
		arguments = append(arguments, "--offset", strconv.FormatUint(*mode.Offset, 10))
	}
	if mode.MaxBytes != 0 {
		arguments = append(arguments, "--max-bytes", strconv.FormatUint(mode.MaxBytes, 10))
	}
	if mode.Limit != nil {
		arguments = append(arguments, "--limit", strconv.FormatUint(*mode.Limit, 10))
	}
	return arguments, nil
}

// The worker `read-lines` invocation for a path a caller asked to read:
// fetch's roots, plus the line range the caller asked for. Only the slice
// crosses back, so the result may be read from standard output directly.
func readLinesArguments(layout *controller.SessionExportLayout, path string, action *core.SubagentToolActionReadRemote) ([]string, error) {
	root, targetPath, err := fetchTargetPath(layout, path)
	if err != nil {
		return nil, err
	}
	arguments := append([]string{"read-lines"}, pathArguments(targetPath, path)...)
	arguments = append(arguments, "--root", root, "--root", layout.ReportRoot, "--temp")
	if action.StartLine != nil {
		arguments = append(arguments, "--start-line", strconv.FormatUint(*action.StartLine, 10))
	}
	if action.EndLine != nil {
		arguments = append(arguments, "--end-line", strconv.FormatUint(*action.EndLine, 10))
	}
	if action.ByteOffset != nil {
		arguments = append(arguments, "--byte-offset", strconv.FormatUint(*action.ByteOffset, 10))
	}
	return arguments, nil
}

// pathArguments names path to the worker, and requested, the path as the
// caller spelled it, which the worker names in a refusal. Both are encoded: a
// container engine takes the command as JSON, which would change a path that
// is not UTF-8. requested is joined to its option so a leading dash cannot
// start another one. A worker older than `--encoded` or `--requested-path`
// answers with a usage failure, and the read is repeated through a staged
// worker.
func pathArguments(path, requested string) []string {
	return []string{"--path", core.EncodePath(path), "--encoded", "--requested-path=" + core.EncodePath(requested)}
}

// fetchTargetPath resolves a caller path to the export root it resolves
// under and the target-side path the worker receives.
func fetchTargetPath(layout *controller.SessionExportLayout, path string) (string, string, error) {
	// The path belongs to the target, not the daemon: the target's own rules
	// say whether it is absolute (a drive, network or verbatim path on Windows).
	var root, targetPath string
	if core.IsAbsoluteForSSH(layout.Backend.HostOS(), path) {
		exportRoot, _, err := exportRootAndPath(layout, ".")
		if err != nil {
			return "", "", err
		}
		root, targetPath = exportRoot, path
	} else {
		exportRoot, relative, err := exportRootAndPath(layout, path)
		if err != nil {
			return "", "", err
		}
		root, targetPath = exportRoot, targets.TargetJoin(exportRoot, relative)
	}
	return root, targetPath, nil
}

type countingReader struct {
	inner io.Reader
	bytes uint64
}

// Rust: `Read::read`.
func (c *countingReader) Read(buf []byte) (int, error) {
	count, err := c.inner.Read(buf)
	if count > 0 {
		if sum := c.bytes + uint64(count); sum >= c.bytes {
			c.bytes = sum
		} else {
			c.bytes = math.MaxUint64
		}
	}
	return count, err
}

func writeWorkspaceFile(ctx context.Context, exports ExportRuntime, sessionID string, path string, body server.UploadBody, expectedLen *uint64, overwrite bool, cancelled *atomic.Bool) (uint64, error) {
	sessionAdmission, err := exports.WorkspaceAdmission(ctx, sessionID, cancelled)
	if err != nil {
		return 0, err
	}
	defer sessionAdmission.Release()
	record, found := exports.SessionRecord(sessionID)
	if !found {
		return 0, core.RefusalPreconditionf("unknown session")
	}
	handle, err := exports.WorkspaceSession(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	layout, err := exportLayout(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	// An upload lands where a read of the same relative path finds it: resolved
	// in the directory the agent runs in, under the same boundary (#1079).
	root, relative, err := exportRootAndPath(&layout, path)
	if err != nil {
		return 0, err
	}
	if cancelled.Load() {
		return 0, core.RefusalPreconditionf("file upload cancelled")
	}
	lease, err := controller.IdleWorkspaceLeaseAcquire(ctx, &sessionAdmission, &handle, record.HarnessKind)
	if err != nil {
		return 0, err
	}
	if cancelled.Load() {
		lease.Drop()
		return 0, core.RefusalPreconditionf("file upload cancelled")
	}
	reader, uploadAbort := body.IntoParts()
	if uploadAbort == nil {
		uploadAbort = func() {}
	}
	type transferred struct {
		output core.CommandOutput
		bytes  uint64
	}
	transfer := core.SpawnBlockingIn(ctx, func() async.Result[transferred] {
		arguments := []string{"write-file", "--root", root, "--path", relative}
		if expectedLen != nil {
			arguments = append(arguments, "--length", strconv.FormatUint(*expectedLen, 10))
		}
		if overwrite {
			arguments = append(arguments, "--overwrite")
		}
		command, err := workerCommandSpec(layout, sessionID, arguments, "session file write")
		if err != nil {
			return async.Result[transferred]{Err: err}
		}
		counting := &countingReader{inner: reader}
		output, err := core.NewCancellableProcessExecutor(cancelled).ExecuteWithAbortableStdin(&command, counting, uploadAbort)
		if err != nil {
			return async.Result[transferred]{Err: err}
		}
		return async.Result[transferred]{Value: transferred{output: output, bytes: counting.bytes}}
	})
	var finished transferred
	for waiting := true; waiting; {
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-transfer.Done():
			timer.Stop()
			joined, joinErr := transfer.Join(context.Background())
			if joinErr != nil {
				lease.Drop()
				return 0, server.ExportErrorFailed{Err: joinErr}
			}
			if joined.Err != nil {
				lease.Drop()
				return 0, server.ExportErrorFailed{Err: joined.Err}
			}
			finished = joined.Value
			waiting = false
		case <-timer.C:
			verifyCtx, cancelVerify := context.WithTimeout(ctx, 10*time.Second)
			err := lease.Verify(verifyCtx)
			if err != nil && ctx.Err() == nil && verifyCtx.Err() != nil {
				err = fmt.Errorf("checking file write barrier timed out: %w", errors.New("deadline has elapsed"))
			}
			cancelVerify()
			if err != nil {
				cancelled.Store(true)
				uploadAbort()
				// Do not release ownership while a subprocess can still write.
				joined, joinErr := transfer.Join(context.Background())
				switch {
				case joinErr != nil:
					slog.Warn("file transfer task failed", "error", joinErr)
				case errors.Is(joined.Err, context.Canceled):
					slog.Debug("cancelled file transfer", "error", joined.Err)
				case joined.Err != nil:
					slog.Warn("cancelled file transfer failed", "error", joined.Err)
				}
				lease.Drop()
				return 0, server.ExportErrorFailed{Err: err}
			}
		}
	}
	bytesWritten := finished.bytes
	_, outputErr := workerOutput(finished.output, "session file write")
	if err := lease.Release(ctx); err != nil {
		return 0, server.ExportErrorFailed{Err: fmt.Errorf("file transfer ended but the workspace barrier could not be released: %w", err)}
	}
	if outputErr != nil {
		return 0, outputErr
	}
	return bytesWritten, nil
}

// Run one `hel worker ...` command on the session's target and return its
// standard output.
func workerCommand(ctx context.Context, layout controller.SessionExportLayout, sessionID string, arguments []string, purpose string) ([]byte, error) {
	return workerCommandWithInput(ctx, layout, sessionID, arguments, purpose, nil)
}

func workerCommandWithInput(ctx context.Context, layout controller.SessionExportLayout, sessionID string, arguments []string, purpose string, input *[]byte) ([]byte, error) {
	return workerCommandStaging(ctx, layout, sessionID, arguments, purpose, input, workerstaging.ControlWorker{})
}

// Whether a worker command must be retried through the staged control
// worker because the root's own `hel` could not run it: it is missing, or too
// old to know the subcommand or one of its options. launchfence owns that
// fact. A failure to check is an error, never a reason to stage.
func shouldStageControlWorker(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string, purpose string, result async.Result[core.CommandOutput]) (bool, error) {
	unavailable, err := launchfence.InstalledUnavailable(executor, locator, root, result.Value, result.Err)
	if err != nil && result.Err == nil {
		return false, fmt.Errorf("%s failed with status %d (%s), and checking for its installed worker failed: %w", purpose, result.Value.Status, strings.TrimSpace(core.LossyUTF8(result.Value.Stderr)), err)
	}
	return unavailable, err
}

// Make a session hold token, or no token when it is nil, through its live
// actor when attached. An unreachable worker's actor uses the same root
// operation as a retained checkout. The caller holds the delivery turn.
//
// A session in `Error` keeps its target and worker root; an export such as a
// branch push must still be able to authenticate there. A failure is the
// caller's to report: a branch push still runs and lets Git decide, with the
// credential it resolved rather than the copy left behind (#3156).
func deliverSessionGithubToken(ctx context.Context, sessions *client.SessionControl, sessionID string, layout *controller.SessionExportLayout, token *string, stager targets.ControlWorkerStager) error {
	handle, err := sessions.FindSession(ctx, sessionID)
	if err != nil {
		return server.ExportErrorFailed{Err: err}
	}
	writeRoot := func(actorCtx context.Context, admission *core.ForegroundAdmission) error {
		runCtx := ctx
		if actorCtx != nil && actorCtx != ctx {
			var cancel context.CancelFunc
			runCtx, cancel = context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(actorCtx, cancel)
			defer stop()
		}
		// On cancellation, keep ownership until the target command exits.
		var work sync.WaitGroup
		defer work.Wait()
		return core.TrackBlockingWork(runCtx, &work, func(ctx context.Context) error {
			return writeSessionGithubToken(ctx, sessionID, layout, token, stager, admission)
		})
	}
	if handle == nil {
		return writeRoot(ctx, nil)
	}
	if err := handle.SyncGithubToken(ctx, token, writeRoot); err != nil {
		return server.ExportErrorFailed{Err: err}
	}
	return nil
}

func writeSessionGithubToken(ctx context.Context, sessionID string, layout *controller.SessionExportLayout, token *string, stager targets.ControlWorkerStager, admission *core.ForegroundAdmission) error {
	root, err := core.WorkerRoot(&layout.Backend, sessionID)
	if err != nil {
		return server.ExportErrorFailed{Err: err}
	}
	if admission != nil {
		owner, err := store.WorkerPermitAcquire(ctx, sessionID, admission)
		if err != nil {
			return err
		}
		defer owner.Release()
		ctx = owner.Scope(ctx)
		if err := workerstaging.VerifyLaunchPlacement(ctx, owner, &layout.Backend, root); err != nil {
			return err
		}
	}
	if token == nil {
		// The worker that runs the push removes the copy, so the removal
		// works wherever the push can run: it stages the current build when
		// the root's own cannot serve it.
		_, err := workerCommandStaging(ctx, *layout, sessionID, []string{
			"remove-worker-root-file", "--root", root, "--name", "github-token",
		}, "session GitHub token removal", nil, stager)
		return err
	}
	locator := layout.Backend
	_, err = exportBlocking(ctx, "write the session GitHub token", func() (struct{}, error) {
		executor := core.CancellableProcessExecutorWithTimeout(exportTimeout).WithCancellation(ctx)
		return struct{}{}, workerstaging.WriteSessionGithubToken(*token, executor, &locator, root)
	})
	return err
}

// Run a worker command, staging `stager`'s control worker beside a root
// whose own `hel` is too old to know the subcommand, or is missing.
func workerCommandStaging(ctx context.Context, layout controller.SessionExportLayout, sessionID string, arguments []string, purpose string, input *[]byte, stager targets.ControlWorkerStager) ([]byte, error) {
	// Cancelling `ctx` (the client left, or the server is stopping) cancels
	// the target command instead of leaving it to run to its timeout.
	output, err := exportBlocking(ctx, purpose, func() (core.CommandOutput, error) {
		executor := core.CancellableProcessExecutorWithTimeout(exportTimeout).WithCancellation(ctx)
		run := func(binary string) async.Result[core.CommandOutput] {
			command, err := workerCommandSpecFor(&layout, sessionID, binary, slices.Clone(arguments), purpose)
			if err != nil {
				return async.Result[core.CommandOutput]{Err: err}
			}
			if input != nil {
				command = command.WithSensitiveStdin(slices.Clone(*input))
			}
			output, err := executor.Execute(&command)
			return async.Result[core.CommandOutput]{Value: output, Err: err}
		}
		first := run("hel")
		if executor.CancellationRequested() {
			return first.Value, first.Err
		}
		root, err := core.WorkerRoot(&layout.Backend, sessionID)
		if err != nil {
			return core.CommandOutput{}, err
		}
		// A worker installed before this command line existed stays until
		// the session is next resumed, and a root kept for an `Error`
		// session can lose its `hel`. The current build's worker serves the
		// call from the control name beside it: staging it replaces nothing,
		// so no swap admission is needed.
		stage, err := shouldStageControlWorker(executor, &layout.Backend, root, purpose, first)
		if err != nil || !stage || executor.CancellationRequested() {
			return first.Value, err
		}
		if err := stager.StageControlWorker(executor, &layout.Backend, sessionID, root); err != nil {
			return core.CommandOutput{}, fmt.Errorf("stage the current worker in %s for the %s: %w", root, purpose, err)
		}
		second := run(targets.ControlWorkerName)
		return second.Value, second.Err
	})
	if err != nil {
		return nil, err
	}
	return workerOutput(output, purpose)
}

func workerCommandSpec(layout controller.SessionExportLayout, session string, arguments []string, purpose string) (core.CommandSpec, error) {
	return workerCommandSpecFor(&layout, session, "hel", arguments, purpose)
}

// `worker <arguments>` run by `binary`, a file in the session's worker root.
func workerCommandSpecFor(layout *controller.SessionExportLayout, session string, binaryArg string, arguments []string, purpose string) (core.CommandSpec, error) {
	root, err := core.WorkerRoot(&layout.Backend, session)
	if err != nil {
		return core.CommandSpec{}, err
	}
	if windows, ok := targets.WindowsTargetOf(&layout.Backend); ok {
		if binaryArg == "hel" {
			return windows.WorkerCommand(core.SshTrafficClassBulk, root, arguments).WithPurpose(purpose), nil
		}
		binary := targets.WindowsWorkerFile(root, workerstaging.WorkerBinaryNameForTarget(&layout.Backend, binaryArg))
		if windows.Local() {
			return core.NewCommandSpec(binary, append([]string{"worker"}, arguments...)).WithPurpose(purpose), nil
		}
		return targets.WindowsWorkerSubcommand(core.SshTrafficClassBulk, windows.SSH, binary, arguments).WithPurpose(purpose), nil
	}
	argv := append([]string{root + "/" + binaryArg, "worker"}, arguments...)
	return core.CommandOnLocator(core.SshTrafficClassBulk, &layout.Backend, session, argv, purpose)
}

func workerOutput(output core.CommandOutput, purpose string) ([]byte, error) {
	// A worker installed before this command line existed answers clap's
	// usage failure. That is not a failed export: resuming the session
	// reinstalls the worker and the same call then works.
	if launchfence.RejectedCommandLine(output) {
		return nil, core.RefusalPreconditionf("the worker on this target does not support this request; resume the session to upgrade it")
	}
	switch output.Status {
	case 0:
		return output.Stdout, nil
	// The worker met a precondition it could not satisfy — no recorded
	// base, no push remote, a path outside the workspace — and printed the
	// reason. That is the caller's to fix, so it is a refusal, not a
	// failed export.
	case checkpoint.ExportRefusedExitCode:
		refusal := refusalReason(output.Stdout, output.Stderr)
		reason := refusal.Message()
		// A refusal whose standard error does not repeat its reason carries
		// a diagnostic there instead, such as Git's output, which the caller
		// does not read; this is its one log line. A refusal is expected, so
		// it is not a WARN.
		if detail := strings.TrimSpace(core.LossyUTF8(output.Stderr)); detail != "" && !strings.Contains(detail, reason) {
			slog.Info("a worker command refused with a diagnostic", "purpose", purpose, "reason", reason, "detail", detail)
		}
		return nil, refusal
	}
	return nil, server.ExportErrorFailed{Err: fmt.Errorf("%s failed with status %d: %s", purpose, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))}
}

// The worker's own words for why it refused, or a plain statement when it
// said nothing.
//
// A refusing worker prints its reason on standard output, where nothing else
// is written once it has refused: the JSON object {"refusal": <l10n.Message>},
// which each reader's language words. Only that whole object is read as
// words; anything else is an older worker's English sentence, which stays as
// it is. Standard error also carries the worker's log, so reading the reason
// from there put a DEBUG line in front of it whenever `RUST_LOG` was set
// (F-13). A worker from before that change prints the reason only on standard
// error, which is still read then.
func refusalReason(stdout, stderr []byte) core.Refusal {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(stdout, &envelope) == nil && len(envelope) == 1 {
		var words l10n.Message
		if json.Unmarshal(envelope["refusal"], &words) == nil && !words.IsZero() {
			return core.RefusalPreconditionMsg(words)
		}
	}
	for _, stream := range [][]byte{stdout, stderr} {
		if reason := strings.TrimSpace(core.LossyUTF8(stream)); reason != "" {
			return core.RefusalPrecondition(reason)
		}
	}
	return core.RefusalPreconditionf("the target refused this request")
}

func (a *ApiBackend) viewerProjection() (wiretypes.RuntimeProjection, error) {
	projection, found, err := a.exports.RuntimeProjection()
	if err != nil {
		if server.IsOperationalFailure(err) {
			slog.Error("viewer could not read daemon publication", "error", err)
		}
		return wiretypes.RuntimeProjection{}, viewerUnavailable()
	}
	if !found {
		return wiretypes.RuntimeProjection{}, viewerUnavailable()
	}
	return projection, nil
}

func (a *ApiBackend) preflightSlot(ctx context.Context) (*async.SemaphorePermit, error) {
	// The semaphore stays open: acquiring fails only when `ctx` ends, which
	// is the caller's future being dropped in Rust.
	return a.preflightSlots.Acquire(ctx)
}

func viewerUnavailable() *server.ApiFailure {
	return server.ApiFailureUnavailablef("controller unavailable")
}

func viewerActivity(label string) (*core.UpgradeWork, error) {
	work, err := core.UpgradeActivity(label)
	if err != nil {
		return nil, viewerUnavailable()
	}
	return work, nil
}

// Joining adds no context to a panic already logged with its stack. Routes
// that add a reference or operation still log it locally. The telemetry
// handler recognizes the panic and sends just the original event.
func shouldLogViewerTaskFailure(err error) bool {
	return server.IsOperationalFailure(err) && !async.IsReportedTaskPanic(err)
}

func joinViewerTask[T any](result async.Result[T]) (T, error) {
	if result.Err != nil {
		if shouldLogViewerTaskFailure(result.Err) {
			slog.Error("viewer request task failed", "error", result.Err)
		}
		var zero T
		return zero, viewerUnavailable()
	}
	return result.Value, nil
}

func storedViewerWork[T any](ctx context.Context, label string, work func() (T, error)) (server.InnerResult[T, string], error) {
	admission, err := viewerActivity(label)
	if err != nil {
		return server.InnerResult[T, string]{}, err
	}
	joined, joinErr := core.SpawnBlockingIn(ctx, func() async.Result[T] {
		defer admission.Release()
		value, err := work()
		return async.Result[T]{Value: value, Err: err}
	}).Join(ctx)
	value, err := flattenStored(async.Result[async.Result[T]]{Value: joined, Err: joinErr})
	if err != nil {
		return server.InnerErr[T, string](err.Error()), nil
	}
	return server.InnerOk[T, string](value), nil
}

// bundleFailure is what a browser learns of a failed bundle creation: a
// refusal it can act on, or that the controller failed. The source
// interpreter decides which; the detail of a controller failure stays here.
func bundleFailure(err error) server.BundleFailure {
	if refusal, ok := server.ExpectedFailureRefusal(err); ok {
		slog.Debug("phone bundle creation was refused", "error", err.Error())
		return server.BundleFailureRefused{Refusal: refusal}
	}
	slog.Error("phone bundle creation failed", "error", err)
	return server.BundleFailureController{}
}

// Rust: `SubagentBackend::live_checkpoint_published_at`.
// Rust: `SubagentBackend::live_checkpoint_published_at`.
func (a *ApiBackend) LiveCheckpointPublishedAt(ctx context.Context, sessionID string) (*string, error) {
	record, err := joinBlocking(ctx, func() (*store.MirrorPublication, error) {
		return store.LoadMirrorPublication(sessionID)
	})
	if err != nil {
		return nil, err
	}
	if record == nil {
		return nil, nil
	}
	publishedAt := record.PublishedAt
	return &publishedAt, nil
}

// Rust: `SubagentBackend::dashboard_backend`.
// Rust: `SubagentBackend::dashboard_backend`.
func (a *ApiBackend) DashboardBackend() server.DashboardBackend {
	backend, found := a.exports.DashboardBackend()
	if !found {
		return nil
	}
	return backend
}

// The store's report plus the weekly quota each enabled quota-bearing
// profile consumed over its span. The quota poller's publications give
// the identities its history is stored under; nothing is cached here.
// Rust: `SubagentBackend::guardian_stats`.
func (a *ApiBackend) GuardianStats(ctx context.Context) (core.GuardianStatsResponse, error) {
	return joinBlocking(ctx, func() (core.GuardianStatsResponse, error) {
		stats, err := store.LoadGuardianStats()
		if err != nil {
			return core.GuardianStatsResponse{}, err
		}
		return core.GuardianStatsResponse{Stats: stats}, nil
	})
}

// Rust: `SubagentBackend::usage_report`.
func (a *ApiBackend) UsageReport(ctx context.Context, query core.SessionUsageQuery) (core.SessionUsageReport, error) {
	config, err := a.profileCatalog().Live()
	if err != nil {
		return core.SessionUsageReport{}, err
	}
	reports := maps.Clone(*a.quotaReports.Lock())
	a.quotaReports.Unlock()
	models := profilecatalog.AdvertisedModels()
	projections := a.QuotaTelemetryStore().ProjectionsMatching(projectionStamps(activeProjectionStamps(reports, &config)))
	return joinBlocking(ctx, func() (core.SessionUsageReport, error) {
		profileProviders := map[string]string{}
		for id, profile := range config.Profiles {
			profileProviders[id] = profile.QuotaProvider().DisplayName()
		}
		report, err := store.LoadSessionUsageReport(&query, models, profileProviders)
		if err != nil {
			return core.SessionUsageReport{}, err
		}
		includesProfile := func(id string) bool { return query.IncludesProfile(&id, report.ProfileProviders) }
		report.QuotaProjections = nil
		for _, projection := range projections {
			if config.Profiles[projection.ProfileID].Enabled && includesProfile(projection.ProfileID) {
				report.QuotaProjections = append(report.QuotaProjections, projection)
			}
		}
		snapshots, err := store.LoadQuotaSnapshots()
		if err != nil {
			return core.SessionUsageReport{}, err
		}
		// The cache indexes histories by login. Membership and plan
		// weights for past hours come from the selected readings.
		histories := map[string][]string{}
		for _, identity := range slices.Sorted(maps.Keys(snapshots)) {
			id := snapshots[identity].ProfileID
			histories[id] = append(histories[id], identity)
		}
		// Discover profiles before applying the picker filters so switching
		// profiles never hides another profile from the same hours.
		visible := map[string]bool{}
		for id := range config.Profiles {
			visible[id] = true
		}
		for _, id := range report.Profiles {
			visible[id] = true
		}
		for id := range visible {
			if _, ok := histories[id]; !ok {
				histories[id] = nil
			}
		}
		var profiles []accounts.QuotaUsageProfile
		for _, id := range slices.Sorted(maps.Keys(histories)) {
			usage := accounts.QuotaUsageProfile{ProfileID: id, CacheIdentities: histories[id], KeepUnmeasured: visible[id]}
			if pub, ok := reports[id]; config.Profiles[id].Enabled && ok && includesProfile(id) {
				usage.Current = &pub
			}
			profiles = append(profiles, usage)
		}
		report.QuotaUsage, report.LiveQuotaUsage = accounts.WeeklyQuotaUsage(profiles, query.SelectedIntervals(report.UntilMs), report.Hours)
		for _, row := range report.QuotaUsage {
			visible[row.Profile] = true
		}
		report.Profiles = slices.Sorted(maps.Keys(visible))
		// A parent can still carry selected work from another profile.
		report.Sessions = slices.DeleteFunc(report.Sessions, func(session core.SessionUsageEstimate) bool {
			return !visible[session.Profile] && session.Coverage.RecordedTurns == 0 && session.Coverage.UnfinishedTurns == 0
		})
		report.QuotaUsage = slices.DeleteFunc(report.QuotaUsage, func(row core.ProfileQuotaUsage) bool {
			return !includesProfile(row.Profile)
		})
		return report, nil
	})
}

// Rust: `SubagentBackend::create_bundle`.
func (a *ApiBackend) CreateBundle(ctx context.Context, source string, exactSources *[]string, includeProject bool, admission *core.UpgradeWork) (server.InnerResult[server.CreateBundleResponse, server.BundleFailure], error) {
	type result = server.InnerResult[server.CreateBundleResponse, server.BundleFailure]
	defer admission.Release()
	failed := func(err error) (result, error) {
		err = creationPreparationError(err)
		if ctx.Err() != nil && !isUpgradeHandoffRefusal(err) {
			return result{}, ctx.Err()
		}
		return server.InnerErr[server.CreateBundleResponse, server.BundleFailure](bundleFailure(err)), nil
	}
	slot, err := a.bundleSlots.Acquire(ctx)
	if err != nil {
		return failed(err)
	}
	defer slot.Release()
	if err := ctx.Err(); err != nil {
		return failed(err)
	}
	sources := []string{source}
	if exactSources != nil {
		sources = *exactSources
	}
	// A started save finishes before we release the slot and admission.
	created, err := a.exports.CreateBundleFromSources(ctx, sources, false, nil)
	if err != nil {
		return failed(err)
	}
	var project *core.SavedProject
	if includeProject {
		shown := mjimport.ShownProject(created.BundleID, created.Project)
		project = &shown
	}
	return server.InnerOk[server.CreateBundleResponse, server.BundleFailure](server.CreateBundleResponse{BundleID: created.BundleID, Project: project, Notices: created.Notices}), nil
}

// projectCreationTimeout covers a few GitHub requests and the clone of a
// repository that holds one README. An upgrade can wait this long for it, and
// longer only while a Windows SSH host gets its helper for the first time.
const projectCreationTimeout = 60 * time.Second

func answerCreateProject(created core.CreatedProject, err error) server.InnerResult[core.CreatedProject, core.Refusal] {
	if err == nil {
		return server.InnerOk[core.CreatedProject, core.Refusal](created)
	}
	if refusal, ok := server.ExpectedFailureRefusal(err); ok {
		slog.Debug("project creation was refused", "error", errorChainText(err))
		return server.InnerErr[core.CreatedProject, core.Refusal](refusal)
	}
	slog.Error("project creation failed", "error", err)
	return server.InnerErr[core.CreatedProject, core.Refusal](core.RefusalPreconditionf("The project could not be created. The daemon log has the reason."))
}

func (a *ApiBackend) CreateProject(ctx context.Context, request core.CreateProjectRequest, admission *core.UpgradeWork) (server.InnerResult[core.CreatedProject, core.Refusal], error) {
	type result = server.InnerResult[core.CreatedProject, core.Refusal]
	projection, err := a.viewerProjection()
	if err != nil {
		admission.Release()
		return result{}, err
	}
	configured := controller.ConfigOnlyController(projection.Metadata.InstalledConfig())
	if request.UseExisting && request.TargetID == "" && request.Directory == "" {
		defer admission.Release()
		// The lookup is restartable. Its drain watcher must end before a
		// successful save could be mistaken for a refused request.
		lookup := func(_ context.Context, executor core.CancellableProcessExecutor) (core.CreatedProject, error) {
			return configured.CreateProjectRepository(request, &executor)
		}
		created, err := prepareBeforeAdmission(ctx, nil, nil, projectCreationTimeout, lookup)
		if err == nil {
			created, err = a.saveProject(ctx, created, request.UseExisting, nil)
		}
		err = creationPreparationError(err)
		if err != nil && ctx.Err() != nil && !isUpgradeHandoffRefusal(err) {
			return result{}, ctx.Err()
		}
		return answerCreateProject(created, err), nil
	}
	// Neither creating a repository nor moving a checkout into place can
	// be rolled back. Finish both even if the HTTP client disconnects.
	detached := context.WithoutCancel(ctx)
	joined, joinErr := core.Spawn(func() result {
		defer admission.Release()
		executor := core.CancellableProcessExecutorWithTimeout(projectCreationTimeout).WithCancellation(detached)
		created, err := configured.CreateProjectRepository(request, &executor)
		if err != nil || created.Directory != nil {
			return answerCreateProject(created, err)
		}
		return answerCreateProject(a.saveProject(detached, created, request.UseExisting, admission))
	}).Join(ctx)
	return joinViewerTask(async.Result[result]{Value: joined, Err: joinErr})
}

// saveProject saves a folderless repository for isolated sessions. Only a
// newly created GitHub repository carries its admission through the save.
func (a *ApiBackend) saveProject(ctx context.Context, created core.CreatedProject, useExisting bool, creation *core.UpgradeWork) (core.CreatedProject, error) {
	// As a URL, because a folder on this computer can have the same
	// relative path as `owner/name`.
	bundle, err := a.exports.CreateBundleFromSources(ctx, []string{"https://github.com/" + created.Repository}, true, creation)
	if err != nil {
		if useExisting && (isUpgradeHandoffRefusal(err) || ctx.Err() != nil) {
			return core.CreatedProject{}, err
		}
		// bundleFailure logs the save's own error, which can name host paths.
		var words l10n.Message
		switch failure := bundleFailure(err).(type) {
		case server.BundleFailureRefused:
			// The refusal itself, not its words: one made without words
			// reads as its English text.
			words = l10n.Msg("%s is on GitHub, but it could not be saved as a project: %s", created.Repository, failure.Refusal)
		case server.BundleFailureController:
			words = l10n.Msg("%s is on GitHub, but it could not be saved as a project. Check the daemon log, then use the existing repository.", created.Repository)
		default:
			panic(fmt.Sprintf("unclassified bundle failure %T", failure))
		}
		return core.CreatedProject{}, core.RefusalPreconditionMsg(words).WithCode(core.GithubRepositoryExistsCode)
	}
	project := mjimport.ShownProject(bundle.BundleID, bundle.Project)
	created.Project = &project
	return created, nil
}

func newPreflightFailure(err error, direct, projectValidation bool) server.PreflightFailure {
	if direct {
		return server.PreflightFailureTerminal{Err: err}
	}
	if !server.IsCallerFailure(err) {
		message := errorChainText(err)
		if server.IsOperationalFailure(err) {
			slog.Error("new-session preflight could not check the project", "error", err)
		}
		return server.PreflightFailureController{Message: message}
	}
	var invalidMount *invalidNewMount
	switch {
	case errors.As(err, &invalidMount):
		return server.PreflightFailureInvalidMount{}
	case projectValidation:
		return server.PreflightFailureValidation{}
	}
	return server.PreflightFailureInvalidRepository{}
}

// Rust: `SubagentBackend::preflight_new`.
func (a *ApiBackend) PreflightNew(ctx context.Context, request client.NewSessionPreflightRequest, direct bool, admission *core.UpgradeWork, shutdown context.Context) (server.InnerResult[client.PreflightNew, server.PreflightFailure], error) {
	type preflightResult = server.InnerResult[client.PreflightNew, server.PreflightFailure]
	slots := a.preflightSlots
	projection, err := a.viewerProjection()
	if err != nil {
		admission.Release()
		return preflightResult{}, err
	}
	config := projection.Metadata.InstalledConfig()
	projectValidation := request.ProjectDirectory != nil
	admitted := admission != nil
	work := func(cancelled *atomic.Bool) preflightResult {
		running := core.NewCancellableProcessExecutor(cancelled).WithDeadline(30 * time.Second)
		executor := running.WithIdentityProbeTimeout(30 * time.Second)
		if admitted {
			executor = repairExecutor{running}
		}
		preflight, err := preflightNewRequest(config, request, executor)
		if err == nil {
			return server.InnerOk[client.PreflightNew, server.PreflightFailure](preflight)
		}
		return server.InnerErr[client.PreflightNew, server.PreflightFailure](newPreflightFailure(err, direct, projectValidation))
	}
	operation := func(ctx context.Context) (preflightResult, error) {
		// Daemon shutdown (`shutdown`) ends the wait for a slot and the
		// blocking work alike, and cancels its process.
		bounded, stop := context.WithCancel(ctx)
		defer stop()
		watch := context.AfterFunc(shutdown, stop)
		defer watch()
		var drained <-chan struct{}
		if !admitted {
			var stopDrain func()
			drained, stopDrain = cancelOnDrain(bounded, stop)
			defer stopDrain()
		}
		interruption := func() error {
			if shutdown.Err() != nil {
				// An immediate handoff can stop the server before the drain watcher runs.
				if !admitted && !core.UpgradeGate().IsOpen() {
					return core.UpgradeHandoffWaitingRefusal()
				}
				return viewerUnavailable()
			}
			select {
			case <-drained:
				return core.UpgradeHandoffWaitingRefusal()
			default:
				return nil
			}
		}
		slot, err := slots.Acquire(bounded)
		if err == nil && bounded.Err() != nil {
			// The blocking work would not start, so it would never give the
			// upgrade admission back.
			slot.Release()
			err = bounded.Err()
		}
		if err != nil {
			admission.Release()
			if reason := interruption(); reason != nil {
				return preflightResult{}, reason
			}
			return preflightResult{}, err
		}
		answer, err := cancellableBlocking(bounded, slot, func(cancelled *atomic.Bool) preflightResult {
			defer admission.Release()
			return work(cancelled)
		})
		if err == nil && !answer.Failed {
			return answer, nil
		}
		if reason := interruption(); reason != nil {
			return preflightResult{}, reason
		}
		if err != nil {
			if shouldLogViewerTaskFailure(err) {
				slog.Error("phone preflight task failed", "error", err)
			}
			return server.InnerErr[client.PreflightNew, server.PreflightFailure](server.PreflightFailureController{Message: fmt.Sprintf("preflight task failed: %v", err)}), nil
		}
		return answer, nil
	}
	// An admitted remote repair survives HTTP disconnect. Daemon
	// shutdown still cancels its process and the blocking closure
	// retains the upgrade permit until it exits.
	if admitted {
		detached := context.WithoutCancel(ctx)
		type finished struct {
			answer preflightResult
			err    error
		}
		joined, joinErr := core.Spawn(func() finished {
			answer, err := operation(detached)
			return finished{answer, err}
		}).Join(ctx)
		outcome, err := joinViewerTask(async.Result[finished]{Value: joined, Err: joinErr})
		if err != nil {
			return preflightResult{}, err
		}
		return outcome.answer, outcome.err
	}
	return operation(ctx)
}

// Rust: `SubagentBackend::preflight_resume`.
// Rust: `SubagentBackend::preflight_resume`.
func (a *ApiBackend) PreflightResume(ctx context.Context, sessionID string, profileID *string, targetID string) (server.InnerResult[server.PreflightResume, server.PreflightFailure], error) {
	slot, err := a.preflightSlot(ctx)
	if err != nil {
		return server.InnerResult[server.PreflightResume, server.PreflightFailure]{}, err
	}
	publication, err := a.viewerProjection()
	if err != nil {
		slot.Release()
		return server.InnerResult[server.PreflightResume, server.PreflightFailure]{}, err
	}
	config := publication.Metadata.InstalledConfig()
	state := core.StateState{
		Sessions:          publication.Records,
		EnvironmentOwners: publication.EnvironmentOwners,
	}
	resume, err := cancellableBlocking(ctx, slot, func(cancelled *atomic.Bool) resumePreflightResult {
		// Once teardown begins, only Destroy can continue; say so before any
		// host is probed, as Resume itself does.
		if err := refuseAfterTeardown(sessionID); err != nil {
			return resumePreflightFailure(sessionID, err)
		}
		decided, err := a.exports.ResumeWithoutRestore(sessionID, profileID, targetID, &publication)
		if err != nil {
			return resumePreflightFailure(sessionID, err)
		}
		return runResumePreflight(ctx, config, state, sessionID, profileID, targetID, decided != nil, cancelled)
	})
	if err != nil {
		if ctx.Err() != nil {
			// The caller went away; nobody reads the answer.
			return resumePreflightResult{}, err
		}
		if shouldLogViewerTaskFailure(err) {
			slog.Error("phone resume preflight task failed", "error", err)
		}
		return server.InnerErr[server.PreflightResume, server.PreflightFailure](server.PreflightFailureController{Message: fmt.Sprintf("resume preflight task failed: %v", err)}), nil
	}
	return resume, nil
}

// Rust: `SubagentBackend::complete_path`.
// Rust: `SubagentBackend::complete_path`.
func (a *ApiBackend) CompletePath(ctx context.Context, host core.CompletionHost, prefix string, kind core.CompletionKind) (server.InnerResult[core.PathCompletion, string], error) {
	slot, err := a.preflightSlot(ctx)
	if err != nil {
		return server.InnerResult[core.PathCompletion, string]{}, err
	}
	projection, err := a.viewerProjection()
	if err != nil {
		slot.Release()
		return server.InnerResult[core.PathCompletion, string]{}, err
	}
	config := projection.Metadata.InstalledConfig()
	answer, err := cancellableBlocking(ctx, slot, func(cancelled *atomic.Bool) server.InnerResult[core.PathCompletion, string] {
		executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(5 * time.Second)
		configOnly := controller.ConfigOnlyController(config)
		completion, err := configOnly.CompletePath(host, prefix, kind, executor)
		if err != nil {
			return server.InnerErr[core.PathCompletion, string](alternateText(err))
		}
		return server.InnerOk[core.PathCompletion, string](completion)
	})
	if err != nil {
		if shouldLogViewerTaskFailure(err) {
			slog.Error("phone path completion task failed", "error", err)
		}
		return server.InnerErr[core.PathCompletion, string](fmt.Sprintf("path completion task failed: %v", err)), nil
	}
	return answer, nil
}

// Rust: `SubagentBackend::discover_projects`.
// Rust: `SubagentBackend::discover_projects`.
func (a *ApiBackend) DiscoverProjects(ctx context.Context, request core.ProjectDiscoveryRequest, direct bool) (server.InnerResult[core.ProjectDiscovery, server.PreflightFailureController], error) {
	slot, err := a.preflightSlot(ctx)
	if err != nil {
		return server.InnerResult[core.ProjectDiscovery, server.PreflightFailureController]{}, err
	}
	discovery, err := discover(ctx, slot, request)
	return controllerAnswer(ctx, discovery, err, direct, "project discovery", "")
}

// Rust: `SubagentBackend::project_catalog`.
// Rust: `SubagentBackend::project_catalog`.
func (a *ApiBackend) ProjectCatalog(ctx context.Context, refresh bool, retry bool, direct bool) (server.InnerResult[core.ProjectCatalogView, server.PreflightFailureController], error) {
	catalog, err := a.exports.ProjectCatalog(ctx, refresh, retry)
	return controllerAnswer(ctx, catalog, err, direct, "project catalog", "")
}

// Rust: `SubagentBackend::prepare_move`.
// Rust: `SubagentBackend::prepare_move`.
func (a *ApiBackend) PrepareMove(ctx context.Context, selection core.MoveSelection, direct bool) (server.InnerResult[core.MovePreparation, *core.Refusal], error) {
	exports := a.exports
	admission, err := viewerActivity("move preparation")
	if err != nil {
		return server.InnerResult[core.MovePreparation, *core.Refusal]{}, err
	}
	detached := context.WithoutCancel(ctx)
	joined, joinErr := core.Spawn(func() server.InnerResult[core.MovePreparation, *core.Refusal] {
		defer admission.Release()
		preparation, err := exports.PrepareMove(detached, selection)
		if err == nil {
			return server.InnerOk[core.MovePreparation, *core.Refusal](preparation)
		}
		slog.Debug("move preparation rejected", "error", err)
		if refusal, ok := core.RefusalOf(err); ok {
			return server.InnerErr[core.MovePreparation, *core.Refusal](&refusal)
		}
		if direct {
			refusal := core.RefusalPrecondition(alternateText(err))
			return server.InnerErr[core.MovePreparation, *core.Refusal](&refusal)
		}
		return server.InnerErr[core.MovePreparation, *core.Refusal](nil)
	}).Join(ctx)
	return joinViewerTask(async.Result[server.InnerResult[core.MovePreparation, *core.Refusal]]{Value: joined, Err: joinErr})
}

// Rust: `SubagentBackend::mark_conversation_read`.
// Rust: `SubagentBackend::mark_conversation_read`.
func (a *ApiBackend) MarkConversationRead(ctx context.Context, clientID string, sessionID string, through uint64) (server.InnerResult[struct{}, string], error) {
	record, found := a.exports.SessionRecord(sessionID)
	if !found {
		return server.InnerErr[struct{}, string]("unknown session"), nil
	}
	admission, err := viewerActivity("read receipt")
	if err != nil {
		return server.InnerResult[struct{}, string]{}, err
	}
	joined, joinErr := core.SpawnBlockingIn(ctx, func() async.Result[uint64] {
		defer admission.Release()
		persisted, err := store.PersistReadReceipt(clientID, record.WorkspaceID, sessionID, through)
		return async.Result[uint64]{Value: persisted, Err: err}
	}).Join(ctx)
	if joinErr != nil {
		joined.Err = fmt.Errorf("phone read receipt task failed: %w", joinErr)
	}
	if joined.Err != nil {
		if server.IsOperationalFailure(joined.Err) {
			slog.Error("could not persist a phone read receipt", "session_id", sessionID, "error", joined.Err)
		}
		return server.InnerErr[struct{}, string](alternateText(joined.Err)), nil
	}
	return server.InnerOk[struct{}, string](struct{}{}), nil
}

// Rust: `SubagentBackend::client_state`.
// Rust: `SubagentBackend::client_state`.
func (a *ApiBackend) ClientState(ctx context.Context, clientID string, sessionID string) (server.InnerResult[server.ViewerClientState, string], error) {
	record, found := a.exports.SessionRecord(sessionID)
	return storedViewerWork(ctx, "viewer state read", func() (server.ViewerClientState, error) {
		if !found {
			return server.ViewerClientState{}, errors.New("unknown session")
		}
		state, err := store.ClientSessionState(clientID, record.WorkspaceID, sessionID)
		if err != nil {
			return server.ViewerClientState{}, err
		}
		return server.ViewerClientState{Draft: state.Draft, ThroughEventOrdinal: state.ThroughEventOrdinal}, nil
	})
}

// Rust: `SubagentBackend::save_draft`.
// Rust: `SubagentBackend::save_draft`.
func (a *ApiBackend) SaveDraft(ctx context.Context, clientID string, sessionID string, draft string) (server.InnerResult[struct{}, string], error) {
	record, found := a.exports.SessionRecord(sessionID)
	return storedViewerWork(ctx, "draft save", func() (struct{}, error) {
		if !found {
			return struct{}{}, errors.New("unknown session")
		}
		return struct{}{}, store.PersistClientDraft(clientID, record.WorkspaceID, sessionID, draft)
	})
}

// Rust: `SubagentBackend::mark_workspace_read`.
// Rust: `SubagentBackend::mark_workspace_read`.
func (a *ApiBackend) MarkWorkspaceRead(ctx context.Context, clientID string, workspaceID string) (server.InnerResult[struct{}, string], error) {
	projection, err := a.viewerProjection()
	if err != nil {
		return server.InnerResult[struct{}, string]{}, err
	}
	records := projection.Records
	return storedViewerWork(ctx, "workspace read marker", func() (struct{}, error) {
		for session := range records.Values() {
			if session.WorkspaceID != workspaceID {
				continue
			}
			// A receipt can be behind the frontier this viewer already read.
			_, _ = store.PersistReadReceipt(clientID, workspaceID, session.ID, session.ViewedThroughEventOrdinal)
		}
		return struct{}{}, nil
	})
}

// Rust: `SubagentBackend::prompt_history`.
// Rust: `SubagentBackend::prompt_history`.
func (a *ApiBackend) PromptHistory(ctx context.Context, sessionID string, query string, scope string) (server.InnerResult[server.ViewerPromptHistory, string], error) {
	record, found := a.exports.SessionRecord(sessionID)
	return storedViewerWork(ctx, "history search", func() (server.ViewerPromptHistory, error) {
		if !found {
			return server.ViewerPromptHistory{}, errors.New("unknown session")
		}
		var historyScope core.HistoryScope
		switch scope {
		case "session":
			historyScope = core.HistoryScopeSession
		case "all":
			historyScope = core.HistoryScopeAll
		default:
			historyScope = core.HistoryScopeProject
		}
		page, err := store.SearchPromptPage(ctx, sessionID, record.BundleID, historyScope, query, nil, server.MaxHistoryMatches)
		if err != nil {
			return server.ViewerPromptHistory{}, err
		}
		entries := make([]string, 0, len(page.Entries))
		drawn := make([]string, 0, len(page.Entries))
		for _, entry := range page.Entries {
			entries = append(entries, entry.Text)
			drawn = append(drawn, core.SanitizeTerminalText(entry.Text))
		}
		return server.ViewerPromptHistory{Entries: entries, Drawn: drawn, Truncated: page.Next != nil}, nil
	})
}

// Rust: `SubagentBackend::set_container_settings`.
// Rust: `SubagentBackend::set_container_settings`.
func (a *ApiBackend) SetContainerSettings(ctx context.Context, sessionID string, resourceAllocation *core.SessionResourceAllocation, mounts []core.AdditionalMount) (server.InnerResult[*core.ContainerUpgradePreview, server.ActionOutcome], error) {
	exports := a.exports
	reference, err := core.NewCommandID("container-settings")
	if err != nil {
		return server.InnerResult[*core.ContainerUpgradePreview, server.ActionOutcome]{}, viewerUnavailable()
	}
	var allocation core.SessionResourceAllocation
	if resourceAllocation != nil {
		allocation = *resourceAllocation
	}
	settings := core.ContainerSettingsChange{
		ResourceAllocation:    allocation,
		Mounts:                mounts,
		ForgottenMountSources: nil,
	}
	preview, previewed, err := exports.SetContainerSettings(ctx, sessionID, settings)
	if err == nil {
		if !previewed {
			return server.InnerOk[*core.ContainerUpgradePreview, server.ActionOutcome](nil), nil
		}
		return server.InnerOk[*core.ContainerUpgradePreview, server.ActionOutcome](&preview), nil
	}
	if refusal, ok := server.ExpectedFailureRefusal(err); ok {
		return server.InnerErr[*core.ContainerUpgradePreview, server.ActionOutcome](server.ActionOutcomeRefused{Refusal: refusal}), nil
	}
	slog.Error("container settings request failed", "reference", reference, "error", err)
	return server.InnerErr[*core.ContainerUpgradePreview, server.ActionOutcome](server.ActionOutcomeFailed{Reference: reference}), nil
}

// Rust: `SubagentBackend::container_upgrade_preview`.
// Rust: `SubagentBackend::container_upgrade_preview`.
func (a *ApiBackend) ContainerUpgradePreview(ctx context.Context, sessionID string, direct bool) (server.InnerResult[core.ContainerUpgradePreview, server.PreflightFailureController], error) {
	preview, err := a.exports.PreviewContainerUpgrade(ctx, sessionID)
	return controllerAnswer(ctx, preview, err, direct, "container upgrade preview", sessionID)
}

// Rust: `SubagentBackend::resolve_suspend_blockers`.
// Rust: `SubagentBackend::resolve_suspend_blockers`.
func (a *ApiBackend) ResolveSuspendBlockers(ctx context.Context, sessionID string, direct bool) (server.InnerResult[core.ResolveSuspendBlockersResponse, server.PreflightFailureController], error) {
	resolved, err := a.exports.ResolveSuspendBlockers(ctx, sessionID)
	return controllerAnswer(ctx, resolved, err, direct, "resolve suspend blockers", sessionID)
}

// Rust: `SubagentBackend::suspend_preflight`.
func (a *ApiBackend) SuspendPreflight(ctx context.Context, sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool, direct bool) (server.InnerResult[core.SuspendPreflight, server.PreflightFailureController], error) {
	preflight, err := a.exports.SuspendPreflight(ctx, sessionID, dryRun, withoutCheckpoint, historyOnly)
	return controllerAnswer(ctx, preflight, err, direct, "suspend preflight", sessionID)
}

// controllerAnswer is what a request reads of an operation's value and err.
// The request answers the error itself, as new-session preflight decides
// (newPreflightFailure), when it is direct (loopback-authenticated, so a
// terminal prints the whole chain), when its caller went away, when it is a
// refusal the person can act on, whose words each reader's language words,
// and when it is a handoff refusal, which keeps its retry marks. Any other
// failure means the controller could not complete the operation: it is
// logged once at ERROR, and its detail (host paths, Git output, SSH
// diagnostics) stays in the log, not in the browser. sessionID is empty when
// the operation has no session.
func controllerAnswer[T any](ctx context.Context, value T, err error, direct bool, operation, sessionID string) (server.InnerResult[T, server.PreflightFailureController], error) {
	if err == nil {
		return server.InnerOk[T, server.PreflightFailureController](value), nil
	}
	if direct || ctx.Err() != nil || isUpgradeHandoffRefusal(err) || server.IsCallerFailure(err) {
		return server.InnerResult[T, server.PreflightFailureController]{}, err
	}
	message := errorChainText(err)
	if server.IsOperationalFailure(err) {
		attrs := []any{"operation", operation, "error", err}
		if sessionID != "" {
			attrs = append([]any{"session_id", sessionID}, attrs...)
		}
		slog.Error("the controller could not complete a viewer request", attrs...)
	}
	return server.InnerErr[T](server.PreflightFailureController{Message: message}), nil
}

// Rust: `SubagentBackend::purge_untracked`.
// Rust: `SubagentBackend::purge_untracked`.
func (a *ApiBackend) PurgeUntracked(ctx context.Context, request server.PurgeUntrackedRequest) (server.InnerResult[server.PurgeUntrackedResponse, server.PurgeUntrackedFailure], error) {
	exports := a.exports
	cancelled := new(atomic.Bool)
	cancellation := processCancellationGuard{value: cancelled}
	// The rewrite must finish observing cancellation before releasing session admission.
	type finished struct {
		response server.PurgeUntrackedResponse
		err      error
	}
	sessionID := request.SessionID
	joined, joinErr := core.Spawn(func() finished {
		response, err := exports.PurgeUntracked(context.WithoutCancel(ctx), request, cancelled)
		return finished{response, err}
	}).Join(context.WithoutCancel(ctx))
	cancellation.Drop()
	if joinErr != nil {
		return server.InnerErr[server.PurgeUntrackedResponse, server.PurgeUntrackedFailure](server.PurgeUntrackedFailureInternal{Message: "purge untracked panicked: " + strings.TrimPrefix(joinErr.Error(), "task panicked: ")}), nil
	}
	if joined.err == nil {
		return server.InnerOk[server.PurgeUntrackedResponse, server.PurgeUntrackedFailure](joined.response), nil
	}
	var failure server.PurgeUntrackedFailure = server.PurgeUntrackedFailureInternal{Message: alternateText(joined.err)}
	if typed, ok := errors.AsType[*PurgeUntrackedError](joined.err); ok {
		failure = typed.Failure
	}
	if _, internal := failure.(server.PurgeUntrackedFailureInternal); internal && server.IsOperationalFailure(joined.err) {
		attrs := []any{"error", joined.err}
		if sessionID != nil {
			attrs = append(attrs, "session_id", *sessionID)
		}
		slog.Error("purge untracked failed", attrs...)
	}
	return server.InnerErr[server.PurgeUntrackedResponse](failure), nil
}

// Rust: `SubagentBackend::stop_background_task`.
// Rust: `SubagentBackend::stop_background_task`.
func (a *ApiBackend) StopBackgroundTask(ctx context.Context, sessionID string, backgroundTaskID string) (server.InnerResult[struct{}, server.BackgroundTaskStopFailure], error) {
	exports := a.exports
	admission, err := viewerActivity("background task stop")
	if err != nil {
		return server.InnerResult[struct{}, server.BackgroundTaskStopFailure]{}, err
	}
	// Keep the upgrade activity through the worker's acknowledgement.
	detached := context.WithoutCancel(ctx)
	joined, joinErr := core.Spawn(func() server.InnerResult[struct{}, server.BackgroundTaskStopFailure] {
		defer admission.Release()
		err := exports.StopViewerBackgroundTask(detached, sessionID, backgroundTaskID)
		if err == nil {
			return server.InnerOk[struct{}, server.BackgroundTaskStopFailure](struct{}{})
		}
		var stopFailure *BackgroundTaskStopError
		if errors.As(err, &stopFailure) {
			return server.InnerErr[struct{}, server.BackgroundTaskStopFailure](stopFailure.Failure)
		}
		return server.InnerErr[struct{}, server.BackgroundTaskStopFailure](server.BackgroundTaskStopFailureInternal)
	}).Join(ctx)
	return joinViewerTask(async.Result[server.InnerResult[struct{}, server.BackgroundTaskStopFailure]]{Value: joined, Err: joinErr})
}

// Rust: `SubagentBackend::push_notice`.
func (a *ApiBackend) PushNoticef(sessionID string, format l10n.Text, args ...any) {
	a.exports.PushNoticef(sessionID, format, args...)
}

func (a *ApiBackend) PushNotice(sessionID string, message l10n.Message) {
	a.exports.PushNotice(sessionID, message)
}

// Rust: `SubagentBackend::subagent_work_liveness`.
func (a *ApiBackend) SubagentWorkLiveness(ctx context.Context, childSessionID string) core.Liveness {
	// A lookup that fails says nothing about the child's processes.
	liveness, err := a.liveWork(ctx, childSessionID)
	if err != nil {
		return core.Liveness{}
	}
	return liveness
}

// Rust: `SubagentBackend::profile_login_errors`.
func (a *ApiBackend) ProfileLoginErrors() (map[string]l10n.Message, error) {
	reports := a.quotaReports.Lock()
	defer a.quotaReports.Unlock()
	errorsByProfile := map[string]l10n.Message{}
	for id, publication := range *reports {
		if blocked := publication.ExpiredLoginBlockedSessions(); blocked > 0 {
			errorsByProfile[id] = wiretypes.ExpiredLoginWords(id, blocked)
		} else if publication.LoginError != nil {
			errorsByProfile[id] = wiretypes.RefusedLoginWords(id)
		}
	}
	return errorsByProfile, nil
}

// Rust: `SubagentBackend::subagent_config`.
func (a *ApiBackend) SubagentConfig(ctx context.Context) (core.SubagentConfig, error) {
	if a.launch != nil {
		return a.launch.config.Subagents, nil
	}
	return a.exports.SubagentConfig(), nil
}

// Rust: `SubagentBackend::quota_telemetry`.
func (a *ApiBackend) QuotaTelemetry(ctx context.Context) (accounts.QuotaTelemetrySnapshot, error) {
	return a.exports.QuotaTelemetry(), nil
}

// Rust: `SubagentBackend::quota_telemetry_store`.
// Rust: `SubagentBackend::quota_telemetry_store`.
func (a *ApiBackend) QuotaTelemetryStore() *accounts.QuotaTelemetryStore {
	return a.exports.QuotaTelemetryStore()
}

// Rust: `SubagentBackend::power_ranking`.
func (a *ApiBackend) PowerRanking(ctx context.Context) (accounts.PowerRankingSnapshot, error) {
	return a.exports.PowerRanking(), nil
}

// Rust: `SubagentBackend::record_placement`.
func (a *ApiBackend) RecordPlacement(profileID string, category string) {
	a.exports.RecordPlacement(profileID, category)
}

// Rust: `SubagentBackend::wait_revision`.
// Rust: `SubagentBackend::wait_revision`.
func (a *ApiBackend) WaitRevision(sessionID string) (*uint64, error) {
	committed, err := store.WriterCommittedState()
	if err != nil {
		return nil, err
	}
	if committed == nil {
		return nil, nil
	}
	revision := uint64(0)
	if found, ok := committed.WaitRevisions.Get(sessionID); ok {
		revision = found
	}
	return &revision, nil
}

// Rust: `SubagentBackend::github_token`.
// Rust: `SubagentBackend::github_token`.
func (a *ApiBackend) GithubToken(ctx context.Context, owner *string, repositories [][2]string) (string, error) {
	// Rust's `.await.context(..)??` names only a failed task; the load's own
	// error passes through as it is.
	config, err := blockingTask(ctx, "GitHub token configuration task failed", core.ConfigLoad)
	if err != nil {
		return "", err
	}
	if config.Github.App == nil {
		return "", errors.New("GitHub App credentials are not configured; set [github.app] in config.toml")
	}
	provider, err := sessionruntime.SharedGithubAppTokenProvider(config.Github.App)
	if err != nil {
		return "", err
	}
	switch {
	case owner != nil && len(repositories) == 0:
		return provider.TokenForOwner(ctx, *owner)
	case owner != nil:
		return "", errors.New("choose an owner or repositories, not both")
	}
	pairs := make([]core.GithubRepository, len(repositories))
	for i, pair := range repositories {
		pairs[i] = core.GithubRepository{Owner: pair[0], Repository: pair[1]}
	}
	return provider.TokenForRepositories(ctx, pairs)
}

// Rust: `SubagentBackend::subagent_report`.
// Rust: `SubagentBackend::subagent_report`.
func (a *ApiBackend) SubagentReport(ctx context.Context, sessionID string) (*server.SubagentReportRecord, error) {
	// As for startup status: the daemon answers from its published
	// records, and only a process without the writer reads the store.
	committed, err := store.WriterCommittedState()
	if err != nil {
		return nil, err
	}
	if committed != nil {
		record := committed.State.Subagents.GetShared(sessionID)
		if record == nil {
			return nil, nil
		}
		if store.SessionRuntimeStateRetained(committed.State.Sessions.GetShared(sessionID)) {
			var report core.SubagentReport
			if recorded := committed.SubagentReports.GetShared(sessionID); recorded != nil {
				report = *recorded
			}
			return &server.SubagentReportRecord{HasHandback: record.HandbackTool, Report: report}, nil
		}
	}
	return apiBlocking(ctx, "load sub-agent report", func() (*server.SubagentReportRecord, error) {
		record, report, err := store.LoadSubagentWithReport(sessionID)
		if err != nil {
			return nil, err
		}
		if record == nil {
			return nil, nil
		}
		return &server.SubagentReportRecord{HasHandback: record.HandbackTool, Report: report}, nil
	})
}

// Wake terminal and browser subscribers after the writer publishes the list.
// Rust: `SubagentBackend::create_workspace`.
func (a *ApiBackend) CreateWorkspace(ctx context.Context, name string) (core.WorkspaceRecord, error) {
	workspace, err := joinBlocking(ctx, func() (core.WorkspaceRecord, error) {
		return store.CreateOrGetWorkspace(name)
	})
	if err != nil {
		return core.WorkspaceRecord{}, err
	}
	a.RefreshWorkspaces()
	return workspace, nil
}

// Rust: `SubagentBackend::refresh_workspaces`.
func (a *ApiBackend) RefreshWorkspaces() {
	a.exports.RefreshWorkspaces()
}

// Rust: `SubagentBackend::close_workspace`.
func (a *ApiBackend) CloseWorkspace(ctx context.Context, id string) error {
	return a.exports.CloseWorkspace(ctx, id)
}

// Rust: `SubagentBackend::list_workspace_drafts`.
func (a *ApiBackend) ListWorkspaceDrafts(ctx context.Context) ([]client.WorkspaceDrafts, error) {
	return a.exports.ListWorkspaceDrafts(ctx)
}

// Rust: `SubagentBackend::remove_project`.
func (a *ApiBackend) RemoveProject(ctx context.Context, id string) error {
	return a.exports.RemoveProject(ctx, id)
}

// Rust: `SubagentBackend::profile_config`.
func (a *ApiBackend) ProfileConfig(ctx context.Context, profile string, model *string, refresh bool) (core.ProfileConfig, error) {
	choices, err := a.profileChoices(ctx, profile, model, refresh)
	if a.launch != nil {
		a.launch.runtime.reloadAfterStaleConfiguration(ctx, err)
	}
	return choices, err
}

func (a *ApiBackend) profileChoices(ctx context.Context, profile string, model *string, refresh bool) (core.ProfileConfig, error) {
	if a.launch == nil && !refresh {
		if model != nil {
			return a.profileCatalogField.ModelCapabilities(ctx, profile, *model)
		}
		choices, err := a.profileCatalogField.Capabilities(ctx, []string{profile})
		if err != nil {
			return core.ProfileConfig{}, err
		}
		return choices[0], nil
	}
	// Only the default probe grants a model an exemption from the offer.
	choices, defaultModel, err := refreshedProfileChoices(ctx, model, func(ctx context.Context, model *string) (core.ProfileConfig, error) {
		if a.launch != nil {
			return a.profileCatalogField.AdmissionCapabilities(ctx, a.launch.config, profile, model, refresh)
		}
		return profilecatalog.Discover(ctx, profile, model, refresh)
	})
	if err != nil {
		return core.ProfileConfig{}, err
	}
	selected := choices.Model
	choices.Model = defaultModel
	var offer core.ModelOffer
	if a.launch != nil {
		offer = a.launch.config.Profiles[profile].ModelOffer()
	} else {
		offer = a.profileCatalogField.ModelOffer(profile)
	}
	choices = choices.RestrictedTo(&offer)
	choices.Model = selected
	return choices, nil
}

// Rust: `SubagentBackend::unrestricted_profile_config`.
func (a *ApiBackend) UnrestrictedProfileConfig(ctx context.Context, profile string) (core.ProfileConfig, error) {
	return a.profileCatalogField.UnrestrictedCapabilities(ctx, profile)
}

// Rust: `SubagentBackend::warm_profile_capabilities`.
func (a *ApiBackend) WarmProfileCapabilities(config *core.Config) {
	a.profileCatalogField.Ensure(config)
}

// Rust: `SubagentBackend::profile_capabilities_snapshot`.
// Rust: `SubagentBackend::profile_capabilities_snapshot`.
func (a *ApiBackend) ProfileCapabilitiesSnapshot() *core.ProfileCapabilitiesSnapshot {
	snapshot := a.profileCatalogField.Snapshot().IntoInner()
	return &snapshot
}

// Rust: `SubagentBackend::subagent_candidates`.
func (a *ApiBackend) SubagentCandidates(ctx context.Context, host server.CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	ids, err := a.profileCatalogField.Candidates()
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	ids = slices.DeleteFunc(ids, func(candidate profilecatalog.ProfileCandidate) bool {
		return len(harnesses) > 0 && !slices.Contains(harnesses, candidate.Kind)
	})
	return a.discoverProfileCandidates(ctx, host, profileKindPairs(ids), subagentPool)
}

// Rust: `SubagentBackend::reviewer_candidates`.
func (a *ApiBackend) ReviewerCandidates(ctx context.Context, host server.CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	return a.reviewerCandidates(ctx, host, harnesses)
}

// Rust: `SubagentBackend::reviewer_candidates_for_model`.
func (a *ApiBackend) ReviewerCandidatesForModel(ctx context.Context, host server.CandidateHost, model string, tried []string, choice *core.SubagentChoice) (accounts.SubagentCandidates, error) {
	candidates, err := a.profileCatalogField.Candidates()
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	candidates = slices.DeleteFunc(candidates, func(candidate profilecatalog.ProfileCandidate) bool {
		return slices.Contains(tried, candidate.ID) || (choice != nil && choice.Harness != nil && candidate.Kind != *choice.Harness)
	})
	// Refused logins and missing login files fail at launch, so they
	// are reported instead of probed.
	ids, unavailable, err := a.filterEligibleProfiles(ctx, host, reviewerPool, profileKindPairs(candidates))
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}

	stream, stop := a.capabilityStream(ctx, ids)
	defer stop()
	checkedWithoutMatch := false
	for range ids {
		var found capabilityAnswer
		select {
		case found = <-stream:
		case <-ctx.Done():
			return accounts.SubagentCandidates{}, ctx.Err()
		}
		switch {
		case found.err == nil && slices.ContainsFunc(found.choices, func(choice core.ProfileConfig) bool {
			_, offered := core.ModelCatalogResolve(choice.Models, model)
			return offered
		}):
			stop()
			var harness *core.HarnessKind
			if choice != nil {
				harness = choice.Harness
			}
			ready, err := a.ReviewerReadyCandidates(ctx, host, model, harness)
			if err != nil {
				return accounts.SubagentCandidates{}, err
			}
			ready.Offered = slices.DeleteFunc(ready.Offered, func(candidate accounts.SubagentCandidate) bool {
				return slices.Contains(tried, candidate.ProfileID) || (choice != nil && choice.Harness != nil && candidate.Harness != *choice.Harness)
			})
			ready.Unavailable = slices.DeleteFunc(ready.Unavailable, func(entry accounts.UnavailableProfile) bool {
				return slices.Contains(tried, entry.ProfileID)
			})
			return ready, nil
		case found.err == nil && len(found.choices) == 0:
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: found.id, Reason: l10n.Msg("its discovery returned nothing")})
		case found.err == nil:
			checkedWithoutMatch = true
		default:
			slog.Warn("reviewer profile left out of model selection", "profile_id", found.id, "error", errorChainText(found.err))
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: found.id, Reason: discoveryFailureWords(found.err)})
		}
	}
	if len(unavailable) == 0 {
		return accounts.SubagentCandidates{}, fmt.Errorf("no further enabled reviewer profile offers model %s", core.RustDebugString(model))
	}
	if len(tried) == 0 && !checkedWithoutMatch {
		return accounts.SubagentCandidates{}, noAvailableProfiles(reviewerPool, unavailable)
	}
	return accounts.SubagentCandidates{Offered: nil, Unavailable: unavailable}, nil
}

// Rust: `SubagentBackend::reviewer_autoconfigure_candidates`.
func (a *ApiBackend) ReviewerAutoconfigureCandidates(ctx context.Context, host server.CandidateHost) (accounts.SubagentCandidates, error) {
	candidates, err := a.profileCatalogField.Candidates()
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	config, err := a.profileCatalogField.Live()
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	ids, unavailable, err := a.filterEligibleProfiles(ctx, host, reviewerPool, profileKindPairs(candidates))
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}

	stream, stop := a.capabilityStream(ctx, ids)
	defer stop()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	var answered, failed []string
	var profiles []core.AutoconfigureProfileModels
	timedOut := false
	for received := 0; received < len(ids) && !timedOut; received++ {
		var found capabilityAnswer
		select {
		case found = <-stream:
		case <-deadline.C:
			timedOut = true
			continue
		case <-ctx.Done():
			return accounts.SubagentCandidates{}, ctx.Err()
		}
		if found.err == nil && len(found.choices) == 0 {
			failed = append(failed, found.id)
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: found.id, Reason: l10n.Msg("its discovery returned nothing")})
		} else if found.err == nil {
			for _, choice := range found.choices {
				profiles = append(profiles, core.AutoconfigureProfileModels{
					Harness: config.Profiles[found.id].Kind, Models: choice.Models,
				})
			}
			answered = append(answered, found.id)
			if _, configured := core.Autoconfigure(core.ModelOffers(profiles), func(core.HarnessKind, string) ([]core.SessionConfigChoice, bool) {
				return nil, false
			}); configured {
				break
			}
		} else {
			slog.Warn("reviewer profile left out of autoconfigure", "profile_id", found.id, "error", errorChainText(found.err))
			failed = append(failed, found.id)
			unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: found.id, Reason: discoveryFailureWords(found.err)})
		}
	}
	stop()
	if timedOut {
		for _, entry := range ids {
			if !slices.Contains(answered, entry.V0) && !slices.Contains(failed, entry.V0) {
				unavailable = append(unavailable, accounts.UnavailableProfile{ProfileID: entry.V0, Reason: l10n.Msg("capability discovery timed out")})
			}
		}
	}
	if len(answered) == 0 && len(unavailable) != 0 {
		return accounts.SubagentCandidates{}, noAvailableProfiles(reviewerPool, unavailable)
	}
	answeredIDs := slices.DeleteFunc(slices.Clone(ids), func(entry struct {
		V0 string
		V1 core.HarnessKind
	}) bool {
		return !slices.Contains(answered, entry.V0)
	})
	discovered, err := a.discoverProfileCandidates(ctx, host, answeredIDs, reviewerPool)
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	for _, entry := range unavailable {
		if !slices.ContainsFunc(discovered.Unavailable, func(known accounts.UnavailableProfile) bool { return known.ProfileID == entry.ProfileID }) {
			discovered.Unavailable = append(discovered.Unavailable, entry)
		}
	}
	return discovered, nil
}

// Rust: `SubagentBackend::cached_model_efforts`.
// Rust: `SubagentBackend::cached_model_efforts`.
func (a *ApiBackend) CachedModelEfforts(profile string, model string) *[]core.SessionConfigChoice {
	efforts, found := a.profileCatalogField.CachedModelEfforts(profile, model)
	if !found {
		return nil
	}
	return &efforts
}

// Rust: `SubagentBackend::reviewer_ready_candidates`.
func (a *ApiBackend) ReviewerReadyCandidates(ctx context.Context, host server.CandidateHost, model string, harness *core.HarnessKind) (accounts.SubagentCandidates, error) {
	// Remove refused logins and missing native login files before the
	// shared selector resolves the requested alias once over the
	// remaining ready profiles.
	candidates, err := a.profileCatalogField.ReadyCandidates("")
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	candidates = slices.DeleteFunc(candidates, func(candidate profilecatalog.ProfileCandidate) bool {
		return harness != nil && candidate.Kind != *harness
	})
	config, err := a.profileCatalogField.Live()
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	ids, unavailable, err := a.filterEligibleProfiles(ctx, host, reviewerPool, profileKindPairs(candidates))
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	snapshot := a.profileCatalogField.Snapshot()
	reports := a.quotaReports.Lock()
	defer a.quotaReports.Unlock()
	health := accounts.ProfileHealthShared()
	health.Lock()
	defer health.Unlock()
	ready := accounts.SubagentCandidates{Unavailable: unavailable}
	for _, entry := range ids {
		profileID, harness := entry.V0, entry.V1
		profile, enabled := config.EnabledProfile(profileID)
		if !enabled {
			continue
		}
		capabilities, found := snapshot.Get().Profiles[profile.CapabilitiesKey(profileID)]
		if !found || capabilities.Choices.Kind != core.CapabilityStateReady {
			continue
		}
		addCandidate(&ready, *reports, &health.Health, &config, profileID, harness, capabilities.Choices.Value)
	}
	return ready, nil
}

func (a *ApiBackend) configuredCandidates() ([]profilecatalog.ProfileCandidate, error) {
	if a.launch != nil {
		return profilecatalog.ConfiguredCandidates(a.launch.config), nil
	}
	return a.profileCatalogField.ConfiguredCandidates()
}

// Rust: `SubagentBackend::session_profile_candidates`.
func (a *ApiBackend) SessionProfileCandidates(ctx context.Context, host server.CandidateHost, filter server.SessionProfileFilter) (accounts.SubagentCandidates, error) {
	ids, err := a.configuredCandidates()
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	ids = slices.DeleteFunc(ids, func(candidate profilecatalog.ProfileCandidate) bool {
		_, included := filter.ProfileIDs[candidate.ID]
		return (filter.ProfileIDs != nil && !included) || (len(filter.Harnesses) > 0 && !slices.Contains(filter.Harnesses, candidate.Kind))
	})
	return a.discoverProfileCandidates(ctx, host, profileKindPairs(ids), configuredPool)
}

// Rust: `SubagentBackend::session_working_context`.
// Rust: `SubagentBackend::session_working_context`.
func (a *ApiBackend) SessionWorkingContext(ctx context.Context, sessionID string) (*client.SessionWorkingContext, error) {
	working, found, err := a.exports.SessionWorkingContext(ctx, sessionID)
	if err != nil || !found {
		return nil, err
	}
	return &working, nil
}

// Rust: `SubagentBackend::session_git_status`.
// Rust: `SubagentBackend::session_git_status`.
func (a *ApiBackend) SessionGitStatus(ctx context.Context, sessionID string) (*core.SessionGitStatus, error) {
	status, found, err := a.exports.SessionGitStatus(ctx, sessionID)
	if err != nil || !found {
		return nil, err
	}
	return &status, nil
}

// Rust: `SubagentBackend::wiki_sync_request`.
func (a *ApiBackend) WikiSyncRequest(native bool) (history.SyncRequest, error) {
	return a.exports.WikiSyncRequest(native)
}

// Rust: `SubagentBackend::wiki_sync_watch`.
func (a *ApiBackend) WikiSyncWatch(ctx context.Context, epoch string, after uint64) (client.WikiSyncStatus, error) {
	return a.exports.WikiSyncWatch(ctx, epoch, after)
}

// Rust: `SubagentBackend::wiki_search`.
func (a *ApiBackend) WikiSearch(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error) {
	return a.exports.WikiSearch(ctx, query, limit, userOnly, recent, tab, importable...)
}

// Rust: `SubagentBackend::request_ui`.
// Rust: `SubagentBackend::request_ui`.
func (a *ApiBackend) RequestUI(body wiretypes.UiRequestBody) (wiretypes.UiRequestReceipt, wiretypes.UiRequestRefusal) {
	receipt, err := a.exports.RequestUI(body)
	if err == nil {
		return receipt, nil
	}
	var refusal wiretypes.UiRequestRefusal
	if errors.As(err, &refusal) {
		return wiretypes.UiRequestReceipt{}, refusal
	}
	return wiretypes.UiRequestReceipt{}, wiretypes.UiRequestRefusalInvalid{Reason: err.Error()}
}

// Rust: `SubagentBackend::wiki_brief`.
// Rust: `SubagentBackend::wiki_brief`.
func (a *ApiBackend) WikiBrief(ctx context.Context, wikiID string, maxChars int) (*string, error) {
	brief, found, err := a.exports.WikiBrief(ctx, wikiID, maxChars)
	if err != nil || !found {
		return nil, err
	}
	return &brief, nil
}

// Rust: `SubagentBackend::wiki_hits`.
// Rust: `SubagentBackend::wiki_hits`.
func (a *ApiBackend) WikiHits(ctx context.Context, wikiID string, query string, contextMessages int, perMessageChars int, userOnly bool) (*client.WikiHitTranscript, error) {
	hits, found, err := a.exports.WikiHits(ctx, wikiID, query, contextMessages, perMessageChars, userOnly)
	if err != nil || !found {
		return nil, err
	}
	return &hits, nil
}

// Rust: `SubagentBackend::wiki_session`.
// Rust: `SubagentBackend::wiki_session`.
func (a *ApiBackend) WikiSession(ctx context.Context, wikiID string) (*client.WikiSessionInfo, error) {
	info, found, err := a.exports.WikiSession(ctx, wikiID)
	if err != nil || !found {
		return nil, err
	}
	return &info, nil
}

// Rust: `SubagentBackend::wiki_restore`.
// Rust: `SubagentBackend::wiki_restore`.
func (a *ApiBackend) WikiRestore(ctx context.Context, request client.WikiRestoreRequest) (*client.RegisteredSession, error) {
	registered, found, err := a.exports.WikiRestore(ctx, request)
	if err != nil || !found {
		return nil, err
	}
	return &registered, nil
}

func (a *ApiBackend) ReplaySubagent(ctx context.Context, parent string, kind core.SubagentKind, key string) (*core.SubagentRecord, error) {
	record, err := a.exports.ReplaySubagent(ctx, parent, kind, key)
	return record, retryDelegationAfterHandoff(err)
}

// Rust: `SubagentBackend::start_subagent`.
func (a *ApiBackend) StartSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	record, err := a.exports.SpawnSubagent(ctx, request)
	return record, retryDelegationAfterHandoff(err)
}

// Rust: `SubagentBackend::cancel_start`.
func (a *ApiBackend) CancelStart(ctx context.Context, sessionID string) error {
	return a.exports.CancelStartup(ctx, sessionID)
}

// Rust: `SubagentBackend::set_config`.
func (a *ApiBackend) SetConfig(ctx context.Context, sessionID string, key string, value string) error {
	groupID, status, err := a.exports.StartupContext(ctx, sessionID)
	if err != nil {
		return err
	}
	if _, pending := status.(sessionruntime.StartStatusPending); pending {
		return errors.New("session initialization is still running")
	}
	handle, err := a.sessions.Session(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := handle.SetConfig(ctx, key, value); err != nil {
		return err
	}
	return a.exports.DismissStartupStatus(ctx, sessionID, groupID)
}

// Rust: `SubagentBackend::session_handle`.
// Rust: `SubagentBackend::session_handle`.
func (a *ApiBackend) SessionHandle(ctx context.Context, sessionID string) (*client.SessionHandle, error) {
	handle, err := a.sessions.Session(ctx, sessionID)
	if err != nil {
		return nil, nil
	}
	return &handle, nil
}

// Rust: `SubagentBackend::prompt`.
func (a *ApiBackend) Prompt(ctx context.Context, sessionID string, text string) (uint64, error) {
	return a.PromptWithID(ctx, sessionID, text, nil)
}

// Rust: `SubagentBackend::prompt_with_id`.
func (a *ApiBackend) PromptWithID(ctx context.Context, sessionID string, text string, commandID *string) (uint64, error) {
	groupID, status, err := a.exports.StartupContext(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if _, pending := status.(sessionruntime.StartStatusPending); pending {
		return 0, errors.New("session initialization is still running")
	}
	handle, err := a.sessions.Session(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("session %s is not running: %w", sessionID, err)
	}
	turn, err := submitPromptWithID(ctx, &handle, text, commandID)
	if err != nil {
		return 0, promptSubmissionError(err)
	}
	if err := a.exports.DismissStartupStatus(ctx, sessionID, groupID); err != nil {
		return 0, err
	}
	return turn, nil
}

// EnsureSessionAwakeForInput starts a parked top-level session for an API
// prompt and keeps it from being parked until release.
func (a *ApiBackend) EnsureSessionAwakeForInput(ctx context.Context, sessionID string) (release func(), err error) {
	return a.exports.EnsureSessionAwakeForInput(ctx, sessionID)
}

// Rust: `SubagentBackend::submit_human_prompt_with_id`.
func (a *ApiBackend) SubmitHumanPromptWithID(ctx context.Context, sessionID string, text string, commandID *string) (uint64, error) {
	groupID, status, err := a.exports.StartupContext(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if _, pending := status.(sessionruntime.StartStatusPending); pending {
		return 0, errors.New("session initialization is still running")
	}
	handle, err := a.sessions.Session(ctx, sessionID)
	if err != nil {
		return 0, fmt.Errorf("session %s is not running: %w", sessionID, err)
	}
	var id string
	if commandID != nil {
		id = *commandID
	} else {
		id, err = core.NewCommandID("api")
		if err != nil {
			return 0, err
		}
	}
	prompt := []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}}
	turn, err := a.exports.SubmitHumanPrompt(ctx, &handle, id, prompt, nil)
	if err != nil {
		return 0, promptSubmissionError(err)
	}
	if err := a.exports.DismissStartupStatus(ctx, sessionID, groupID); err != nil {
		return 0, err
	}
	return turn, nil
}

// Rust: `SubagentBackend::record_user_prompt`.
func (a *ApiBackend) RecordUserPrompt(ctx context.Context, sessionID string, commandID string, text string) {
	recordUserPrompt(ctx, sessionID, commandID, text)
}

// Rust: `SubagentBackend::resolve_message_target`.
func (a *ApiBackend) ResolveMessageTarget(ctx context.Context, requestedID string) (string, error) {
	return apiBlocking(ctx, "resolve the user's message target", func() (string, error) {
		state, err := store.LoadState()
		if err != nil {
			return "", err
		}
		return resolveSessionTarget(&state, targetResolutionScopeHuman{}, requestedID)
	})
}

// Rust: `SubagentBackend::deliver_message`.
func (a *ApiBackend) DeliverMessage(ctx context.Context, senderSessionID string, targetSessionID string, text string, requestID string, createdAtMs int64) (server.SessionMessageResponse, error) {
	return a.deliverSessionMessage(ctx, senderSessionID, targetSessionID, text, requestID, createdAtMs, core.PeerEvidenceFromMailbox(false))
}

// Rust: `SubagentBackend::turn_state`.
// Rust: `SubagentBackend::turn_state`.
func (a *ApiBackend) TurnState(ctx context.Context, sessionID string) (*server.TurnState, error) {
	committed, err := store.WriterCommittedState()
	if err != nil {
		return nil, err
	}
	if committed != nil {
		session := committed.State.Sessions.GetShared(sessionID)
		if session == nil {
			return nil, nil
		}
		if store.SessionRuntimeStateRetained(session) {
			turn := committed.Turns.GetShared(sessionID)
			if turn == nil {
				return nil, nil
			}
			return &server.TurnState{
				Execution:         turn.State.Execution,
				ActiveTurn:        turn.State.ActiveTurn,
				LastTurnOutcome:   turn.State.LastTurnOutcome,
				QueuedCommandIDs:  slices.Clone(turn.QueuedCommandIDs),
				LastCommandResult: turn.LastCommandResult,
			}, nil
		}
	}
	loaded, err := apiBlocking(ctx, "load turn outcome", func() (*store.MaterializedTurnWithQueue, error) {
		return store.LoadMaterializedTurnWithQueue(sessionID)
	})
	if err != nil || loaded == nil {
		return nil, err
	}
	return &server.TurnState{
		Execution:         loaded.State.Execution,
		ActiveTurn:        loaded.State.ActiveTurn,
		LastTurnOutcome:   loaded.State.LastTurnOutcome,
		QueuedCommandIDs:  loaded.QueuedCommandIDs,
		LastCommandResult: loaded.LastCommandResult,
	}, nil
}

// Rust: `SubagentBackend::turn_summary`.
func (a *ApiBackend) TurnSummary(ctx context.Context, sessionID string, turn sessionruntime.TurnSpan) (core.TurnSummary, error) {
	return apiBlocking(ctx, "load turn summary", func() (core.TurnSummary, error) {
		return store.LoadMaterializedTurnSummary(sessionID, turn.StartPosition, turn.CompletedPosition)
	})
}

// Rust: `SubagentBackend::start_followup`.
func (a *ApiBackend) StartFollowup(ctx context.Context, sessionID string, followup store.StartFollowup) error {
	commandID, err := core.NewCommandID("api-startup")
	if err != nil {
		return err
	}
	return a.startFollowupWithID(ctx, sessionID, followup, commandID)
}

// Rust: `SubagentBackend::start_status`.
func (a *ApiBackend) StartStatus(ctx context.Context, sessionID string) (sessionruntime.StartStatus, error) {
	return a.exports.StartupStatus(ctx, sessionID)
}

func (a *ApiBackend) TranscriptHistory(ctx context.Context, sessionID string, before *core.TranscriptCursor) (core.TranscriptHistoryPage, error) {
	page, err := a.SubagentBackendDefaults.TranscriptHistory(ctx, sessionID, before)
	if err == nil {
		err = nameStoredMessages(page.Items)
	}
	return page, err
}

// Rust: `SubagentBackend::transcript`.
func (a *ApiBackend) Transcript(ctx context.Context, sessionID string, afterSeq uint64, limit int, roles []core.TranscriptRole, finishedOnly bool) (*core.TranscriptPage, error) {
	return apiBlocking(ctx, "load transcript page", func() (*core.TranscriptPage, error) {
		page, err := store.LoadMaterializedTranscriptFiltered(sessionID, afterSeq, limit, roles, finishedOnly)
		if err == nil && page != nil {
			err = nameStoredMessages(page.Items)
		}
		return page, err
	})
}

// Rust: `SubagentBackend::diff`.
func (a *ApiBackend) Diff(ctx context.Context, sessionID string, options server.DiffOptions, direct bool) (server.InnerResult[string, server.PreflightFailureController], error) {
	diff, err := a.diff(ctx, sessionID, options)
	return controllerAnswer(ctx, diff, err, direct, "session diff", sessionID)
}

func (a *ApiBackend) diff(ctx context.Context, sessionID string, options server.DiffOptions) (string, error) {
	if err := requireLiveTarget(ctx, a.exports, sessionID); err != nil {
		return "", err
	}
	layout, err := exportLayout(ctx, sessionID)
	if err != nil {
		return "", a.lostCheckoutRefusal(ctx, sessionID, err)
	}
	arguments, err := sessionDiffArguments(&layout, options)
	if err != nil {
		return "", err
	}
	stdout, err := workerCommand(ctx, layout, sessionID, arguments, "session diff")
	if err != nil {
		return "", a.lostCheckoutRefusal(ctx, sessionID, err)
	}
	if reason := rustUTF8Error(stdout); reason != "" {
		return "", server.ExportErrorFailed{Err: fmt.Errorf("the session diff was not UTF-8: %s", reason)}
	}
	return string(stdout), nil
}

// Rust: `SubagentBackend::export_patch`.
func (a *ApiBackend) ExportPatch(ctx context.Context, sessionID string, direct bool) (server.InnerResult[server.ExportPatch, server.PreflightFailureController], error) {
	patch, err := a.exportPatch(ctx, sessionID)
	return controllerAnswer(ctx, patch, err, direct, "session patch export", sessionID)
}

func (a *ApiBackend) exportPatch(ctx context.Context, sessionID string) (server.ExportPatch, error) {
	patch, err := a.exportPatchOnce(ctx, sessionID)
	if a.checkoutLost(ctx, sessionID, err) {
		// The session has no checkout now, so it exports its recovery copy.
		return a.exportPatchOnce(ctx, sessionID)
	}
	return patch, err
}

// checkpointExportGithubToken is the token a checkpoint export's scratch
// checkout fetches the session's origin with, looked up only if it does
// (controller.ManagedCheckoutGithubToken). The lookup reads the same GitHub
// settings as that rule, so it cannot fall back to the daemon's own login.
func (a *ApiBackend) checkpointExportGithubToken(ctx context.Context, sessionID string) (core.GithubTokenSource, error) {
	github, err := a.exports.GithubConfig()
	if err != nil {
		return nil, err
	}
	return controller.ManagedCheckoutGithubToken(github, core.GithubTokenSource(func() (*string, error) {
		return sessionruntime.GithubTokenForSession(ctx, sessionID, github)
	}).Once()), nil
}

func (a *ApiBackend) exportPatchOnce(ctx context.Context, sessionID string) (server.ExportPatch, error) {
	patch, notice, stored, err := exportFromCheckpoint(ctx, a, sessionID, controller.ExportCheckpointPatch)
	if err != nil {
		return server.ExportPatch{}, err
	}
	if stored {
		return server.ExportPatch{Bytes: patch.Bytes, Notice: patch.Notice, RecoveryNotice: notice}, nil
	}
	layout, err := exportLayout(ctx, sessionID)
	if err != nil {
		return server.ExportPatch{}, err
	}
	arguments, err := sessionDiffArguments(&layout, server.DiffOptions{})
	if err != nil {
		return server.ExportPatch{}, err
	}
	arguments = append(arguments, "--patch")
	bytes, err := workerCommand(ctx, layout, sessionID, arguments, "session diff")
	if err != nil {
		return server.ExportPatch{}, err
	}
	return server.ExportPatch{Bytes: bytes}, nil
}

// Rust: `SubagentBackend::read_file`.
func (a *ApiBackend) ReadFile(ctx context.Context, sessionID string, path string, mode checkpoint.FetchMode, direct bool) (server.InnerResult[checkpoint.FetchedPath, server.PreflightFailureController], error) {
	fetched, err := a.readFile(ctx, sessionID, path, mode)
	return controllerAnswer(ctx, fetched, err, direct, "session file read", sessionID)
}

func (a *ApiBackend) readFile(ctx context.Context, sessionID string, path string, mode checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
	if err := requireLiveTarget(ctx, a.exports, sessionID); err != nil {
		return checkpoint.FetchedPath{}, err
	}
	fetched, err := read(ctx, sessionID, path, mode)
	if err != nil {
		return checkpoint.FetchedPath{}, a.lostCheckoutRefusal(ctx, sessionID, err)
	}
	return fetched, nil
}

// Rust: `SubagentBackend::read_context_file`.
func (a *ApiBackend) ReadContextFile(ctx context.Context, sessionID string, path string) ([]byte, error) {
	if err := requireLiveTarget(ctx, a.exports, sessionID); err != nil {
		return nil, err
	}
	layout, err := exportLayout(ctx, sessionID)
	if err != nil {
		return nil, a.lostCheckoutRefusal(ctx, sessionID, err)
	}
	root, err := agentWorkingDirectory(&layout)
	if err != nil {
		return nil, err
	}
	arguments := []string{
		"read-file",
		"--root",
		root,
		"--path",
		strings.TrimLeft(targets.TargetJoin("", path), "/"),
	}
	bytes, err := workerCommand(ctx, layout, sessionID, arguments, "sub-agent context file read")
	if err != nil {
		return nil, a.lostCheckoutRefusal(ctx, sessionID, err)
	}
	return bytes, nil
}

// Rust: `SubagentBackend::write_file`.
func (a *ApiBackend) WriteFile(ctx context.Context, sessionID string, path string, body server.UploadBody, expectedLen *uint64, overwrite bool, direct bool) (server.InnerResult[uint64, server.PreflightFailureController], error) {
	written, err := a.writeFile(ctx, sessionID, path, body, expectedLen, overwrite)
	return controllerAnswer(ctx, written, err, direct, "workspace file upload", sessionID)
}

func (a *ApiBackend) writeFile(ctx context.Context, sessionID string, path string, body server.UploadBody, expectedLen *uint64, overwrite bool) (uint64, error) {
	status, err := a.StartStatus(ctx, sessionID)
	if err != nil {
		return 0, server.ExportErrorFailed{Err: err}
	}
	if _, pending := status.(sessionruntime.StartStatusPending); pending {
		return 0, core.RefusalPreconditionf("session initialization is still running")
	}
	// The supervised task owns the lease until the subprocess exits,
	// even if the request is cancelled while stdin is streaming.
	cancelled := new(atomic.Bool)
	cancellation := processCancellationGuard{value: cancelled}
	defer cancellation.Drop()
	detached := context.WithoutCancel(ctx)
	type written struct {
		bytes uint64
		err   error
	}
	task := core.Spawn(func() written {
		bytes, err := writeWorkspaceFile(detached, a.exports, sessionID, path, body, expectedLen, overwrite, cancelled)
		return written{bytes, err}
	})
	joined, joinErr := task.Join(ctx)
	if joinErr != nil {
		if ctx.Err() != nil && errors.Is(joinErr, ctx.Err()) {
			// The requester left, so the request's answer reports nothing; the
			// task still holds the lease and ends on the cancellation. Whoever
			// receives its result reports it, and here that is this waiter. A
			// panic is already logged by the task.
			core.Spawn(func() struct{} {
				if late, err := task.Join(context.Background()); err == nil && late.err != nil && server.IsOperationalFailure(late.err) {
					slog.Error("a workspace file upload failed after its request ended", "session_id", sessionID, "error", late.err)
				}
				return struct{}{}
			})
		}
		return 0, server.ExportErrorFailed{Err: joinErr}
	}
	return joined.bytes, joined.err
}

// refreshSessionGithubToken gives the session the token it should hold now,
// or removes its copy when it should hold none: a session with no live actor
// never receives another, and a live one may push before the next sync pass.
// The token is resolved afresh and delivered in the session's delivery turn,
// the one a sync pass takes, so a pass that read the previous token cannot
// overwrite it. Its source is the daemon's current GitHub settings, read in
// that turn.
//
// It returns the credential the push itself uses, and the token when that is
// core.BranchPushGithubToken. The push takes them from this resolution, not
// from the session's copy, which a failed delivery leaves as it was (#3156).
// When the token cannot be resolved, the push gets no GitHub credential.
func (a *ApiBackend) refreshSessionGithubToken(ctx context.Context, sessionID string, layout *controller.SessionExportLayout, stager targets.ControlWorkerStager) (core.BranchPushGithubCredential, *string, error) {
	credential, resolved := core.BranchPushGithubNone, (*string)(nil)
	err := a.rejectedLogins.DeliverGithubToken(ctx, sessionID, a.exports.GithubConfig, func(ctx context.Context, token *string) error {
		credential, resolved = core.BranchPushGithubTargetLogin, token
		if token != nil {
			credential = core.BranchPushGithubToken
		}
		return deliverSessionGithubToken(ctx, &a.sessions, sessionID, layout, token, stager)
	})
	return credential, resolved, err
}

// Rust: `SubagentBackend::push_branch`.
func (a *ApiBackend) PushBranch(ctx context.Context, sessionID string, branch string, direct bool) (server.InnerResult[server.PushedBranch, server.PreflightFailureController], error) {
	pushed, err := a.pushBranch(ctx, sessionID, branch, workerstaging.ControlWorker{})
	return controllerAnswer(ctx, pushed, err, direct, "session branch push", sessionID)
}

// pushBranch is PushBranch with the stager that installs the current build's
// worker when the root's own cannot serve the push.
func (a *ApiBackend) pushBranch(ctx context.Context, sessionID string, branch string, stager targets.ControlWorkerStager) (server.PushedBranch, error) {
	if err := a.requirePushReady(ctx, sessionID); err != nil {
		return server.PushedBranch{}, err
	}
	record, found := a.exports.SessionRecord(sessionID)
	// Load the layout once; a session with no live actor still needs
	// its target to receive a current token.
	layout, err := exportLayout(ctx, sessionID)
	if err != nil {
		return server.PushedBranch{}, a.lostCheckoutRefusal(ctx, sessionID, err)
	}
	// Git decides whether this push is authorized. The GitHub token does not
	// matter to a push over SSH or to a directory, and the App may not cover
	// the repository, so failing to refresh it does not stop the push. A
	// credential-free session never holds a token.
	var refreshErr error
	var credential core.BranchPushGithubCredential
	var input *[]byte
	if found && !record.NoGithubCredentials {
		var token *string
		credential, token, refreshErr = a.refreshSessionGithubToken(ctx, sessionID, &layout, stager)
		if err := ctx.Err(); err != nil {
			return server.PushedBranch{}, server.ExportErrorFailed{Err: err}
		}
		if token != nil {
			bare := []byte(*token)
			input = &bare
		}
	}
	repository, err := agentWorkingDirectory(&layout)
	if err != nil {
		return server.PushedBranch{}, err
	}
	root, err := core.WorkerRoot(&layout.Backend, sessionID)
	if err != nil {
		return server.PushedBranch{}, server.ExportErrorFailed{Err: err}
	}
	arguments := []string{
		"push-branch",
		"--root",
		root,
		"--repository",
		repository,
		"--branch",
		branch,
	}
	if layout.Backend.HostOS().IsWindows() {
		// A Windows worker from before #2639 pushes with the account's own
		// Git sign-in, even for a credential-free session. It refuses this
		// option, so the push runs on the current build's worker instead.
		arguments = append(arguments, "--session-git-environment")
	}
	if credential != "" {
		// A worker from before #3156 refuses the option, so the push runs
		// on the current build's worker instead, with the same input.
		arguments = append(arguments, "--github-credential", string(credential))
	}
	stdout, err := workerCommandStaging(ctx, layout, sessionID, arguments, "session branch push", input, stager)
	if err != nil {
		if a.checkoutLost(ctx, sessionID, err) {
			if refusal := requireLiveTarget(ctx, a.exports, sessionID); refusal != nil {
				return server.PushedBranch{}, refusal
			}
		}
		var failed server.ExportErrorFailed
		if refreshErr != nil && errors.As(err, &failed) {
			// %v: a refusal inside the refresh error is not this push's.
			return server.PushedBranch{}, server.ExportErrorFailed{Err: fmt.Errorf("%w (the session's GitHub token could not be refreshed before the push: %v)", failed.Err, refreshErr)}
		}
		return server.PushedBranch{}, err
	}
	if refreshErr != nil {
		slog.Info("pushed a session branch without refreshing its GitHub token", "session_id", sessionID, "error", refreshErr)
	}
	var pushed checkpoint.PushedBranch
	if err := json.Unmarshal(stdout, &pushed); err != nil {
		return server.PushedBranch{}, server.ExportErrorFailed{Err: fmt.Errorf("the worker's push result was unreadable: %w", err)}
	}
	return server.PushedBranch{Branch: pushed.Branch, Remote: pushed.Remote}, nil
}

// Rust: `SubagentBackend::bundle`.
func (a *ApiBackend) Bundle(ctx context.Context, sessionID string, direct bool) (server.InnerResult[server.BundleExport, server.PreflightFailureController], error) {
	bundle, err := a.bundle(ctx, sessionID)
	return controllerAnswer(ctx, bundle, err, direct, "session bundle export", sessionID)
}

func (a *ApiBackend) bundle(ctx context.Context, sessionID string) (server.BundleExport, error) {
	bundle, err := a.bundleOnce(ctx, sessionID)
	if a.checkoutLost(ctx, sessionID, err) {
		// The session has no checkout now, so it bundles its recovery copy.
		return a.bundleOnce(ctx, sessionID)
	}
	return bundle, err
}

func (a *ApiBackend) bundleOnce(ctx context.Context, sessionID string) (server.BundleExport, error) {
	bundle, notice, stored, err := exportFromCheckpoint(ctx, a, sessionID, controller.ExportCheckpointBundle)
	if err != nil {
		return server.BundleExport{}, err
	}
	if stored {
		return server.BundleExport{Repository: bundle.Repository, Bytes: bundle.Bytes, RecoveryNotice: notice}, nil
	}
	layout, err := exportLayout(ctx, sessionID)
	if err != nil {
		return server.BundleExport{}, err
	}
	primary, err := primaryRepository(&layout)
	if err != nil {
		return server.BundleExport{}, err
	}
	repository := primary.ID
	workingDirectory, err := agentWorkingDirectory(&layout)
	if err != nil {
		return server.BundleExport{}, err
	}
	arguments := []string{"bundle", "--repository", workingDirectory}
	arguments = append(arguments, sessionBaseArguments(&layout, nil)...)
	bytes, err := workerCommand(ctx, layout, sessionID, arguments, "session bundle")
	if err != nil {
		return server.BundleExport{}, err
	}
	return server.BundleExport{Repository: repository, Bytes: bytes}, nil
}

// exportFromCheckpoint returns stored=false to use the live worker.
// A live checkout can bypass the sync slot without interrupting a turn
// sync. Only the record read under the slot can select a stored copy.
// Rebuilding it may take minutes, so this cancellable read holds no
// upgrade admission.
func exportFromCheckpoint[T any](ctx context.Context, a *ApiBackend, sessionID string, export func(*core.SessionRecord, core.CommandExecutor, core.GithubTokenSource) (T, error)) (T, l10n.Message, bool, error) {
	var zero T
	_, live, found := a.exports.CheckoutRecord(sessionID)
	if !found {
		return zero, l10n.Message{}, false, core.RefusalPreconditionf("unknown session %s", sessionID)
	}
	if live {
		return zero, l10n.Message{}, false, nil
	}
	type exported struct {
		stored bool
		value  T
		notice l10n.Message
	}
	// Selection and consumption share one task so even a cancelled request
	// releases the transient mirror archive only after the reader finishes.
	result, err := exportBlocking(ctx, "checkpoint export", func() (exported, error) {
		source, err := a.exports.CheckpointForExport(ctx, sessionID)
		if err != nil {
			return exported{}, err
		}
		var selected controller.ExportCheckpoint
		switch source := source.(type) {
		case controller.ExportSourceLiveCheckout:
			return exported{}, nil
		case controller.ExportSourceStoredCopy:
			selected = source.Checkpoint
		}
		if selected.Archive != nil {
			defer func() {
				if err := selected.Archive.Close(); err != nil {
					slog.Warn("could not remove the temporary export archive", "session_id", sessionID, "error", err)
				}
			}()
		}
		githubToken, err := a.checkpointExportGithubToken(ctx, sessionID)
		if err != nil {
			return exported{}, err
		}
		executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
		value, err := export(&selected.Record, &executor, githubToken)
		return exported{stored: true, value: value, notice: selected.Notice}, err
	})
	if err != nil {
		var refused controller.CheckpointExportErrorRefused
		if errors.As(err, &refused) {
			err = core.RefusalPreconditionMsg(refused.Words)
		}
		var failed controller.CheckpointExportErrorFailed
		if errors.As(err, &failed) {
			err = server.ExportErrorFailed{Err: failed.Value}
		}
	}
	return result.value, result.notice, result.stored, err
}

func refreshedProfileChoices(ctx context.Context, model *string, discover func(context.Context, *string) (core.ProfileConfig, error)) (core.ProfileConfig, *string, error) {
	choices, err := discover(ctx, nil)
	if err != nil {
		return core.ProfileConfig{}, nil, err
	}
	defaultModel := clonedPointer(choices.Model)
	if model != nil {
		choices, err = discover(ctx, model)
		if err != nil {
			return core.ProfileConfig{}, nil, err
		}
	}
	return choices, defaultModel, nil
}

func subagentMessageResult(ctx context.Context, delivery server.SessionMessageResponse, requestID string) (any, error) {
	var eventKey *string
	if delivery.Via == "mailbox" {
		if delivery.EventKey != nil {
			key := *delivery.EventKey
			eventKey = &key
		} else {
			prefix := "session-message"
			if delivery.ManagedChild {
				prefix = "subagent-message"
			}
			key := fmt.Sprintf("%s-%s", prefix, requestID)
			eventKey = &key
		}
	}
	var accepted store.MailboxDeliveryState
	var uncertainty *string
	if delivery.UncertainReason != nil {
		reason := *delivery.UncertainReason
		accepted, uncertainty = store.MailboxDeliveryStatePending{}, &reason
	} else if eventKey != nil {
		session, key := delivery.SessionID, *eventKey
		receipt, err := apiBlocking(ctx, "read mailbox receipt", func() (mailboxReceipt, error) {
			state, uncertain, err := store.MailboxDeliveryStateAndUncertainty(session, key)
			return mailboxReceipt{state, uncertain}, err
		})
		if err != nil {
			return nil, err
		}
		accepted, uncertainty = receipt.state, receipt.uncertainty
	} else {
		accepted = store.MailboxDeliveryStatePending{}
	}
	if failed, ok := accepted.(store.MailboxDeliveryStateFailed); ok {
		return nil, fmt.Errorf("message delivery failed: %s", failed.Value)
	}
	if _, discarded := accepted.(store.MailboxDeliveryStateDiscarded); discarded {
		return nil, errors.New("message was discarded by /clear")
	}
	var status string
	_, isAccepted := accepted.(store.MailboxDeliveryStateAccepted)
	switch {
	case uncertainty != nil:
		status = "uncertain"
	case isAccepted:
		status = "accepted"
	case delivery.Via == "mailbox" || delivery.Via == "queued":
		status = "queued"
	default:
		status = "submitted"
	}
	result := jsonvalue.Object{{Key: "status", Value: status}, {Key: "via", Value: delivery.Via}}
	if uncertainty != nil {
		result.Set("note", fmt.Sprintf("Delivery is uncertain: %s. The worker may have accepted this message; do not automatically resend it.", *uncertainty))
	}
	if eventKey != nil {
		result.Set("event_key", *eventKey)
	}
	if delivery.ManagedChild {
		result.Set("child_session_id", delivery.SessionID)
		if delivery.TurnID != nil {
			result.Set("turn_id", *delivery.TurnID)
		}
	} else {
		result.Set("session_id", delivery.SessionID)
		if delivery.TurnID != nil {
			result.Set("turn_id", *delivery.TurnID)
		} else {
			result.Set("turn_id", nil)
		}
	}
	if delivery.SessionTitle != nil && strings.TrimSpace(*delivery.SessionTitle) != "" {
		result.Set("session_title", *delivery.SessionTitle)
	}
	if delivery.MailboxDelivery != nil {
		mode, err := json.Marshal(delivery.MailboxDelivery)
		if err != nil {
			return nil, err
		}
		decoded, err := jsonvalue.Parse(mode)
		if err != nil {
			return nil, err
		}
		result.Set("mailbox_delivery", decoded)
	}
	if delivery.Note != nil {
		if _, hasNote := result.Get("note"); !hasNote {
			result.Set("note", *delivery.Note)
		}
	}
	return result, nil
}

func decisionProposalNote(out store.ProposeDecisionOutcome) string {
	switch out.Card.Status {
	case core.DecisionCardStatusAnswered:
		return "This card has already been answered; check your mailbox for the user's response."
	case core.DecisionCardStatusWithdrawn:
		if out.Card.IsReviewCheckin() {
			return "This review check-in card was already withdrawn; the review gate remains paused until a replacement card is proposed and answered."
		}
		return "This card was already withdrawn; propose a new card if a decision is still needed."
	case core.DecisionCardStatusOpen:
		// The card still waits: the note below says where.
	}
	if out.Card.IsReviewCheckin() {
		if out.OperatorAway {
			return "The operator is currently away. The review check-in card remains open for their return; reviews for the paused root stay blocked until they answer. Continue independent work while waiting."
		}
		return "Review check-in card is open in Priority (Notifications). Freeze edits to the paused root and continue independent work while waiting for the mailbox reply."
	}
	if out.OperatorAway {
		return "The operator is currently away. The card remains open for their return. You may proceed with a safe reversible recommendation then call withdraw_decision, or continue independent work while waiting."
	}
	return "Card is open in Priority (Notifications). Continue independent work while waiting for the mailbox reply."
}

// usagePricingSnapshot captures live billing and catalog inputs before store I/O.
func (a *ApiBackend) usagePricingSnapshot() (store.UsagePricingContext, core.Config, error) {
	config, err := a.profileCatalog().Live()
	if err != nil {
		return store.UsagePricingContext{}, core.Config{}, err
	}
	catalogs := core.ModelCatalogs(profilecatalog.AdvertisedModels())
	pricing := store.UsagePricingContext{Targets: config.Targets, Catalogs: &catalogs, ProfileBilling: make(map[string]wiretypes.QuotaBilling, len(config.Profiles)), ProfileHarness: make(map[string]core.HarnessKind, len(config.Profiles))}
	reports := a.quotaReports.Lock()
	for id, profile := range config.Profiles {
		var report *wiretypes.ProfileQuota
		if publication, ok := (*reports)[id]; ok {
			report = publication.EffectiveReport(id)
		}
		pricing.ProfileBilling[id] = wiretypes.ProfileQuotaBillingFor(profile.Kind, report)
		pricing.ProfileHarness[id] = profile.Kind
	}
	a.quotaReports.Unlock()
	return pricing, config, nil
}

func (a *ApiBackend) Usage(ctx context.Context, sessionID string, afterSeq uint64, limit int) (*core.UsagePage, error) {
	pricing, _, err := a.usagePricingSnapshot()
	if err != nil {
		return nil, err
	}
	return joinBlocking(ctx, func() (*core.UsagePage, error) {
		return store.LoadSessionUsageWithPricing(sessionID, afterSeq, limit, pricing)
	})
}

func (a *ApiBackend) UsageTree(ctx context.Context, parent string) (*core.UsageTree, error) {
	pricing, _, err := a.usagePricingSnapshot()
	if err != nil {
		return nil, err
	}
	return joinBlocking(ctx, func() (*core.UsageTree, error) { return store.LoadUsageTreeWithPricing(ctx, parent, pricing) })
}

func (a *ApiBackend) UsageRollup(ctx context.Context, query core.UsageRollupQuery) (*core.UsageRollupReport, error) {
	return joinBlocking(ctx, func() (*core.UsageRollupReport, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pricing, config, err := a.usagePricingSnapshot()
		if err != nil {
			return nil, err
		}
		var providers map[string]string
		if query.Provider != nil {
			providers = make(map[string]string, len(config.Profiles))
			for id, profile := range config.Profiles {
				provider := profile.QuotaProvider()
				if _, known := provider.LaunchPreferenceKey(); known {
					providers[id] = provider.DisplayName()
				}
			}
		}
		return store.LoadUsageRollup(ctx, query, pricing, providers)
	})
}

func (a *ApiBackend) HistoryQuery(ctx context.Context, query core.HistoryQuery) (any, error) {
	return joinBlocking(ctx, func() (any, error) {
		pricing, _, err := a.usagePricingSnapshot()
		if err != nil {
			return nil, err
		}
		return history.Query(ctx, query, nil, pricing)
	})
}

func discoveryFailureWords(err error) l10n.Message {
	detail := errorChainText(err)
	var worded l10n.Worded
	if errors.As(err, &worded) {
		if words := worded.Words(); !words.IsZero() && words.English() == detail {
			return words
		}
	}
	return l10n.Msg("%s", detail)
}

type candidateKind int

const (
	reviewerPool candidateKind = iota
	subagentPool
	configuredPool
)

func noAvailableProfiles(kind candidateKind, unavailable []accounts.UnavailableProfile) error {
	list := accounts.UnavailableReasons(unavailable)
	var words l10n.Message
	switch kind {
	case reviewerPool:
		words = l10n.Msg("no reviewer profile is available: %s", list)
	case subagentPool:
		words = l10n.Msg("no sub-agent profile is available: %s", list)
	case configuredPool:
		words = l10n.Msg("no configured profile is available: %s", list)
	}
	return &server.NoAvailableProfilesError{Unavailable: unavailable, Message: words}
}
