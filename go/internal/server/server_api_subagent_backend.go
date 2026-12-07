// Port of mj-server/src/server/api/subagent_backend.rs.
//
// Rust's `SubagentBackend` is a trait with about ninety methods, most of them
// with default bodies. In Go the interface lists every method; a backend
// embeds SubagentBackendDefaults for the defaults that need nothing else from
// the backend, and the eight defaults that call other trait methods are the
// package functions DefaultXxx below, which an implementation calls from its
// own method (a Go embedded struct cannot dispatch to the embedding type).
// Every `BoxFuture<'_, T>` method takes a context.Context first. The nested
// `Result<Result<T, E>, ApiFailure>` is `(InnerResult[T, E], error)`.

package server

import (
	"context"
	"io"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// unit is Rust's `()` in an InnerResult.
type unit = struct{}

// UploadBody is a streaming upload body whose blocking `Read` end can be woken
// and closed immediately when cancellation starts or the target subprocess
// exits early.
type UploadBody struct {
	reader io.Reader
	abort  func()
}

// NewUploadBody is `UploadBody::new`.
func NewUploadBody(reader io.Reader, abort func()) UploadBody {
	return UploadBody{reader: reader, abort: abort}
}

// IntoParts is `UploadBody::into_parts`.
func (b UploadBody) IntoParts() (io.Reader, func()) { return b.reader, b.abort }

// SubagentBackend is everything the API needs from the daemon: live session
// actors, the durable projection, and the target-side git operations.
//
// The daemon's implementation lives in `server_runtime::api`; route tests
// supply a fake.
type SubagentBackend interface {
	LiveCheckpointPublishedAt(ctx context.Context, sessionID string) (*string, error)
	// DashboardBackend is nil when the backend has none.
	DashboardBackend() DashboardBackend
	CreateBundle(ctx context.Context, source string, exactSources *[]string, discovered, includeProject bool, admission *core.UpgradeWork) (InnerResult[CreateBundleResponse, BundleFailure], error)
	PreflightNew(ctx context.Context, request client.NewSessionPreflightRequest, direct bool, admission *core.UpgradeWork, shutdown context.Context) (InnerResult[client.PreflightNew, PreflightFailure], error)
	PreflightResume(ctx context.Context, sessionID, targetID string) (InnerResult[PreflightResume, PreflightFailure], error)
	CompletePath(ctx context.Context, host core.CompletionHost, prefix string, kind core.CompletionKind) (InnerResult[core.PathCompletion, string], error)
	DiscoverProjects(ctx context.Context, request core.ProjectDiscoveryRequest) (InnerResult[core.ProjectDiscovery, string], error)
	ProjectCatalog(ctx context.Context, refresh, retry bool) (InnerResult[core.ProjectCatalogView, string], error)
	// PrepareMove: a refusal is `Err(Some(refusal))`; a failure with no
	// refusal is `Err(None)`.
	PrepareMove(ctx context.Context, selection core.MoveSelection, direct bool) (InnerResult[core.MovePreparation, *core.Refusal], error)
	MarkConversationRead(ctx context.Context, clientID, sessionID string, through uint64) (InnerResult[unit, string], error)
	ClientState(ctx context.Context, clientID, sessionID string) (InnerResult[ViewerClientState, string], error)
	SaveDraft(ctx context.Context, clientID, sessionID, draft string) (InnerResult[unit, string], error)
	MarkWorkspaceRead(ctx context.Context, clientID, workspaceID string) (InnerResult[unit, string], error)
	PromptHistory(ctx context.Context, sessionID, query, scope string) (InnerResult[ViewerPromptHistory, string], error)
	SetContainerSettings(ctx context.Context, sessionID string, resourceAllocation *core.SessionResourceAllocation, mounts []core.AdditionalMount) (InnerResult[*core.ContainerUpgradePreview, ActionOutcome], error)
	ContainerUpgradePreview(ctx context.Context, sessionID string) (InnerResult[core.ContainerUpgradePreview, string], error)
	ResolveSuspendBlockers(ctx context.Context, sessionID string) (InnerResult[core.ResolveSuspendBlockersResponse, string], error)
	SuspendPreflight(ctx context.Context, sessionID string, dryRun, withoutCheckpoint, historyOnly bool) (InnerResult[core.SuspendPreflight, string], error)
	PurgeUntracked(ctx context.Context, request PurgeUntrackedRequest) (InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure], error)
	StopBackgroundTask(ctx context.Context, sessionID, backgroundTaskID string) (InnerResult[unit, BackgroundTaskStopFailure], error)
	PushNotice(sessionID, message string)
	// ProfileLoginErrors are the current login failures from the daemon's
	// publication; memory only.
	ProfileLoginErrors() (map[string]string, error)
	SubagentConfig(ctx context.Context) (core.SubagentConfig, error)
	// QuotaTelemetry is the current trailing-60-minute velocity and durable
	// placement reservations.
	QuotaTelemetry(ctx context.Context) (accounts.QuotaTelemetrySnapshot, error)
	QuotaTelemetryStore() accounts.QuotaTelemetryStore
	// PowerRanking is the current power-ranking snapshot (compiled baseline or
	// cached fetch).
	PowerRanking(ctx context.Context) (accounts.PowerRankingSnapshot, error)
	// RecordPlacement records an accepted placement in the daemon's in-memory
	// telemetry so burst spawns before the next 10-minute poll see its
	// reservation.
	RecordPlacement(profileID, category string)
	// WaitRevision is a cheap token for this session's durable wait inputs.
	// Backends without a committed publication leave filtering to the
	// detailed observation (nil).
	WaitRevision(sessionID string) (*uint64, error)
	// ValidateGithubBundle confirms before session admission that the
	// configured bundle selects at most one GitHub App installation. The
	// error is a *sessionruntime.GithubBundleSelectionError.
	ValidateGithubBundle(ctx context.Context, bundleID string) error
	// GithubToken returns one currently valid token for an owner installation
	// or a set of repositories (owner, name pairs) that resolve to one
	// installation.
	GithubToken(ctx context.Context, owner *string, repositories [][2]string) (string, error)
	TranscriptHistory(ctx context.Context, sessionID string, before *core.TranscriptCursor) (core.TranscriptHistoryPage, error)
	// NativeAgentToolCallDetail is nil-valued (detail absent) when there is no
	// such row.
	NativeAgentToolCallDetail(ctx context.Context, owner, child, stableID string) (core.ToolCallDetailResult, error)
	ToolCallDetail(ctx context.Context, sessionID, stableID string) (core.ToolCallDetailResult, error)
	// NativeAgentHistory pages a native agent's history; before is
	// (position, id) when set.
	NativeAgentHistory(ctx context.Context, owner, child string, before *NativeAgentHistoryCursor) (core.NativeAgentHistoryPage, error)
	Events(ctx context.Context, filter core.ApiEventFilter, afterSeq *uint64) (core.ApiEventPage, error)
	ProfileConfig(ctx context.Context, profile string, model *string, refresh bool) (core.ProfileConfig, error)
	// UnrestrictedProfileConfig is what profile's harness advertises before the
	// profile's `models` allow-list, for `mj doctor`. Backends without the
	// daemon's catalogue answer with the ordinary choices
	// (DefaultUnrestrictedProfileConfig).
	UnrestrictedProfileConfig(ctx context.Context, profile string) (core.ProfileConfig, error)
	// WarmProfileCapabilities starts discovering what config selects, such as
	// a Settings draft's sub-agent models. Results arrive through the
	// capability publication.
	WarmProfileCapabilities(config *core.Config)
	ProfileCapabilitiesSnapshot() *core.ProfileCapabilitiesSnapshot
	// SubagentCandidates is every enabled profile a parent running on
	// parentProfile may use for a sub-agent, with its discovered choices and
	// remaining quota. It waits for pending discovery; a profile whose
	// discovery fails is reported as unavailable rather than failing the whole
	// answer.
	SubagentCandidates(ctx context.Context, parentProfile string) (accounts.SubagentCandidates, error)
	// ReviewerCandidates are the enabled profiles available to review
	// children, with current quota and health.
	ReviewerCandidates(ctx context.Context) (accounts.SubagentCandidates, error)
	// ReviewerCandidatesForModel waits for a profile not in tried to report
	// that it offers model, then returns the ready candidates that were not
	// tried. A profile whose capability check fails is reported in
	// `unavailable` with its reason, and not tried again. It fails when no
	// further profile does and none could be checked, or when no profile
	// returned a capability list (DefaultReviewerCandidatesForModel).
	ReviewerCandidatesForModel(ctx context.Context, model string, tried []string) (accounts.SubagentCandidates, error)
	ReviewerAutoconfigureCandidates(ctx context.Context) (accounts.SubagentCandidates, error)
	// CachedModelEfforts are the efforts profile offers for model from
	// completed discovery, without starting a probe; nil is unknown.
	CachedModelEfforts(profile, model string) *[]core.SessionConfigChoice
	ReviewerReadyCandidates(ctx context.Context, model string) (accounts.SubagentCandidates, error)
	// SessionProfileCandidates is every enabled profile usable for a
	// user-created session, with its discovered choices and remaining quota.
	// This is independent of the enabled profile set available for sub-agent
	// use.
	SessionProfileCandidates(ctx context.Context) (accounts.SubagentCandidates, error)
	StartSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error)
	ListSubagents(ctx context.Context, parentSessionID string) ([]core.SubagentRecord, error)
	// SubagentHandedBack is whether a sub-agent child has handed back its
	// report for its parent's newest task (DefaultSubagentHandedBack).
	SubagentHandedBack(ctx context.Context, childSessionID string) (bool, error)
	// SubagentWorkLiveness is whether the processes a child's last turn left
	// are still alive, as its worker published it. The store does not carry
	// it, so a backend without live sessions publishes none.
	SubagentWorkLiveness(ctx context.Context, childSessionID string) core.Liveness
	ReadContextFile(ctx context.Context, sessionID, path string) ([]byte, error)
	// ListWorkspaces are the workspaces the store holds, in the order the
	// terminal's tabs and the viewer's list show them.
	ListWorkspaces(ctx context.Context) ([]core.WorkspaceRecord, error)
	// Workspace is one listed workspace, read from the store. nil means the
	// list would not contain it. Action validation asks this instead of the
	// published copy of the list, which can lag behind the store (#1334).
	Workspace(ctx context.Context, id string) (*core.WorkspaceRecord, error)
	// CreateWorkspace is the workspace with this name, creating it when the
	// store holds none.
	//
	// This is the daemon's own `CreateWorkspace` operation: create-or-get, so
	// two callers that both saw an empty list attach to the same normalized
	// name instead of one of them meeting a SQLite conflict. The daemon
	// overrides it to republish the list afterwards.
	CreateWorkspace(ctx context.Context, name string) (core.WorkspaceRecord, error)
	RefreshWorkspaces(ctx context.Context) error
	CloseWorkspace(ctx context.Context, id string, admission *core.UpgradeWork) error
	CancelWorkspaceClose(id string) error
	ListWorkspaceDrafts(ctx context.Context) ([]client.WorkspaceDrafts, error)
	RemoveProject(ctx context.Context, id string) error
	// SetConfig changes one setting on the session's live actor
	// (DefaultSetConfig).
	SetConfig(ctx context.Context, sessionID, key, value string) error
	CancelStart(ctx context.Context, sessionID string) error
	// SessionHandle is the live actor for a session, or nil when none holds it.
	SessionHandle(ctx context.Context, sessionID string) (*client.SessionHandle, error)
	// Prompt submits a prompt, returning its relay acceptance ordinal.
	Prompt(ctx context.Context, sessionID, text string) (uint64, error)
	// ResolveMessageTarget is the full session ID a message from the user
	// names: the ID itself, or the one session whose ID starts with this
	// hexadecimal prefix.
	ResolveMessageTarget(ctx context.Context, requestedID string) (string, error)
	// DeliverMessage delivers one session's message to another session, or to
	// one of its own sub-agents, using the daemon's shared authorization and
	// mailbox/turn routing operation. A message from the user is a prompt and
	// does not come here.
	DeliverMessage(ctx context.Context, senderSessionID, targetSessionID, text, requestID string, createdAtMs int64) (SessionMessageResponse, error)
	// RecordUserPrompt records a prompt a person is about to send as commandID
	// in their prompt history. Agent messages, which also use PromptWithID,
	// are not recorded.
	RecordUserPrompt(ctx context.Context, sessionID, commandID, text string)
	SubmitHumanPromptWithID(ctx context.Context, sessionID, text string, commandID *string) (uint64, error)
	// PromptWithID submits under a producer-owned identity, preserving the
	// receipt on retries (DefaultPromptWithID).
	PromptWithID(ctx context.Context, sessionID, text string, commandID *string) (uint64, error)
	// TurnState is the durable turn state for a session with no live actor;
	// nil when there is none.
	TurnState(ctx context.Context, sessionID string) (*TurnState, error)
	// SubagentReport is a sub-agent child's recorded report, and whether it
	// has the handback tool. nil for a session that is not a Mjolnir
	// sub-agent.
	SubagentReport(ctx context.Context, sessionID string) (*SubagentReportRecord, error)
	// TurnSummary summarizes the turn that covers these transcript positions.
	TurnSummary(ctx context.Context, sessionID string, turn sessionruntime.TurnSpan) (core.TurnSummary, error)
	// StartFollowup applies model, effort, and the first prompt once a new
	// session is ready.
	StartFollowup(ctx context.Context, sessionID string, followup store.StartFollowup) error
	// StartStatus is how far a created session's follow-up has got; nil when
	// none.
	StartStatus(ctx context.Context, sessionID string) (sessionruntime.StartStatus, error)
	// Transcript is a page of transcript items after afterSeq; nil when the
	// session has none.
	Transcript(ctx context.Context, sessionID string, afterSeq uint64, limit int, roles []core.TranscriptRole, finishedOnly bool) (*core.TranscriptPage, error)
	Usage(ctx context.Context, sessionID string, afterSeq uint64, limit int) (*core.UsagePage, error)
	// FinishedReview is one finished review's per-role output, or the latest
	// when reviewID is nil. The rows outlive the reviewer child sessions.
	FinishedReview(ctx context.Context, sessionID string, reviewID *string) (*store.FinishedReview, error)
	UsageTree(ctx context.Context, parent string) (*core.UsageTree, error)
	GuardianStats(ctx context.Context) (core.GuardianStatsResponse, error)
	UsageReport(ctx context.Context, query core.SessionUsageQuery) (core.SessionUsageReport, error)
	// Diff is a unified diff of the session's work. The error is an
	// ExportError.
	Diff(ctx context.Context, sessionID string, options DiffOptions) (string, error)
	// ReadFile is one file, a directory as a zip archive, or a listing of
	// either, from the session's target. The error is an ExportError.
	ReadFile(ctx context.Context, sessionID, path string, mode checkpoint.FetchMode) (checkpoint.FetchedPath, error)
	WriteFile(ctx context.Context, sessionID, path string, body UploadBody, expectedLen *uint64, overwrite bool) (uint64, error)
	// PushBranch pushes the session's branch to its repository's default
	// remote.
	PushBranch(ctx context.Context, sessionID, branch string) (PushedBranch, error)
	// ExportPatch is the session's whole tracked work as a patch, from its
	// target while it has one and from its checkpoint after it stopped.
	ExportPatch(ctx context.Context, sessionID string) (ExportPatch, error)
	// Bundle is a git bundle of the session's committed work.
	Bundle(ctx context.Context, sessionID string) (BundleExport, error)
	WikiSyncRequest() (client.WikiSyncStatus, error)
	WikiSyncWatch(ctx context.Context, epoch string, after uint64) (client.WikiSyncStatus, error)
	WikiSearch(ctx context.Context, query string, limit int) (client.WikiSearchPage, error)
	// RequestUI publishes a dashboard request (`mj ui`) to the attached
	// dashboards; the refusal is nil on success.
	RequestUI(body client.UiRequestBody) (client.UiRequestReceipt, client.UiRequestRefusal)
	// WikiBrief is nil when the index holds no session with that id.
	WikiBrief(ctx context.Context, wikiID string, maxChars int) (*string, error)
	// WikiHits are the passages of one indexed session that match a query; nil
	// when the index holds no session with that id.
	WikiHits(ctx context.Context, wikiID, query string, contextMessages, perMessageChars int) (*client.WikiHitTranscript, error)
	// WikiSession is what one indexed session is, and what continuing it would
	// mean; nil when the index holds no session with that id.
	WikiSession(ctx context.Context, wikiID string) (*client.WikiSessionInfo, error)
	SessionWorkingContext(ctx context.Context, sessionID string) (*client.SessionWorkingContext, error)
	SessionGitStatus(ctx context.Context, sessionID string) (*core.SessionGitStatus, error)
	// WikiRestore starts a session from an archived transcript, answering with
	// its registration, or nil when the index holds no session with that id.
	WikiRestore(ctx context.Context, request client.WikiRestoreRequest) (*client.RegisteredSession, error)
}

// NativeAgentHistoryCursor is the `(position, id)` a native agent history page
// resumes before.
type NativeAgentHistoryCursor struct {
	Position uint64
	ID       string
}

// SubagentReportRecord is Rust's `(bool, SubagentReport)`: whether the child
// has the handback tool, and its recorded report.
type SubagentReportRecord struct {
	HasHandback bool
	Report      core.SubagentReport
}

// SubagentBackendDefaults implements, with Rust's default bodies, the trait
// methods that need nothing else from the backend: embed it, and override what
// the backend provides. The defaults that call other trait methods are not
// here; see the DefaultXxx functions.
type SubagentBackendDefaults struct{}

func (SubagentBackendDefaults) LiveCheckpointPublishedAt(ctx context.Context, sessionID string) (*string, error) {
	return nil, nil
}

func (SubagentBackendDefaults) DashboardBackend() DashboardBackend { return nil }

func (SubagentBackendDefaults) CreateBundle(ctx context.Context, source string, exactSources *[]string, discovered, includeProject bool, admission *core.UpgradeWork) (InnerResult[CreateBundleResponse, BundleFailure], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::create_bundle")
}

func (SubagentBackendDefaults) PreflightNew(ctx context.Context, request client.NewSessionPreflightRequest, direct bool, admission *core.UpgradeWork, shutdown context.Context) (InnerResult[client.PreflightNew, PreflightFailure], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::preflight_new")
}

func (SubagentBackendDefaults) PreflightResume(ctx context.Context, sessionID, targetID string) (InnerResult[PreflightResume, PreflightFailure], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::preflight_resume")
}

func (SubagentBackendDefaults) CompletePath(ctx context.Context, host core.CompletionHost, prefix string, kind core.CompletionKind) (InnerResult[core.PathCompletion, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::complete_path")
}

func (SubagentBackendDefaults) DiscoverProjects(ctx context.Context, request core.ProjectDiscoveryRequest) (InnerResult[core.ProjectDiscovery, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::discover_projects")
}

func (SubagentBackendDefaults) ProjectCatalog(ctx context.Context, refresh, retry bool) (InnerResult[core.ProjectCatalogView, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::project_catalog")
}

func (SubagentBackendDefaults) PrepareMove(ctx context.Context, selection core.MoveSelection, direct bool) (InnerResult[core.MovePreparation, *core.Refusal], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::prepare_move")
}

func (SubagentBackendDefaults) MarkConversationRead(ctx context.Context, clientID, sessionID string, through uint64) (InnerResult[unit, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::mark_conversation_read")
}

func (SubagentBackendDefaults) ClientState(ctx context.Context, clientID, sessionID string) (InnerResult[ViewerClientState, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::client_state")
}

func (SubagentBackendDefaults) SaveDraft(ctx context.Context, clientID, sessionID, draft string) (InnerResult[unit, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::save_draft")
}

func (SubagentBackendDefaults) MarkWorkspaceRead(ctx context.Context, clientID, workspaceID string) (InnerResult[unit, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::mark_workspace_read")
}

func (SubagentBackendDefaults) PromptHistory(ctx context.Context, sessionID, query, scope string) (InnerResult[ViewerPromptHistory, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::prompt_history")
}

func (SubagentBackendDefaults) SetContainerSettings(ctx context.Context, sessionID string, resourceAllocation *core.SessionResourceAllocation, mounts []core.AdditionalMount) (InnerResult[*core.ContainerUpgradePreview, ActionOutcome], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::set_container_settings")
}

func (SubagentBackendDefaults) ContainerUpgradePreview(ctx context.Context, sessionID string) (InnerResult[core.ContainerUpgradePreview, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::container_upgrade_preview")
}

func (SubagentBackendDefaults) ResolveSuspendBlockers(ctx context.Context, sessionID string) (InnerResult[core.ResolveSuspendBlockersResponse, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::resolve_suspend_blockers")
}

func (SubagentBackendDefaults) SuspendPreflight(ctx context.Context, sessionID string, dryRun, withoutCheckpoint, historyOnly bool) (InnerResult[core.SuspendPreflight, string], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::suspend_preflight")
}

func (SubagentBackendDefaults) PurgeUntracked(ctx context.Context, request PurgeUntrackedRequest) (InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::purge_untracked")
}

func (SubagentBackendDefaults) StopBackgroundTask(ctx context.Context, sessionID, backgroundTaskID string) (InnerResult[unit, BackgroundTaskStopFailure], error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::stop_background_task")
}

func (SubagentBackendDefaults) PushNotice(sessionID, message string) {}

func (SubagentBackendDefaults) ProfileLoginErrors() (map[string]string, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::profile_login_errors")
}

func (SubagentBackendDefaults) SubagentConfig(ctx context.Context) (core.SubagentConfig, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::subagent_config")
}

func (SubagentBackendDefaults) QuotaTelemetry(ctx context.Context) (accounts.QuotaTelemetrySnapshot, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::quota_telemetry")
}

func (SubagentBackendDefaults) QuotaTelemetryStore() accounts.QuotaTelemetryStore {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::quota_telemetry_store")
}

func (SubagentBackendDefaults) PowerRanking(ctx context.Context) (accounts.PowerRankingSnapshot, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::power_ranking")
}

func (SubagentBackendDefaults) RecordPlacement(profileID, category string) {}

func (SubagentBackendDefaults) WaitRevision(sessionID string) (*uint64, error) { return nil, nil }

func (SubagentBackendDefaults) ValidateGithubBundle(ctx context.Context, bundleID string) error {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::validate_github_bundle")
}

func (SubagentBackendDefaults) GithubToken(ctx context.Context, owner *string, repositories [][2]string) (string, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::github_token")
}

func (SubagentBackendDefaults) TranscriptHistory(ctx context.Context, sessionID string, before *core.TranscriptCursor) (core.TranscriptHistoryPage, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::transcript_history")
}

func (SubagentBackendDefaults) NativeAgentToolCallDetail(ctx context.Context, owner, child, stableID string) (core.ToolCallDetailResult, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::native_agent_tool_call_detail")
}

func (SubagentBackendDefaults) ToolCallDetail(ctx context.Context, sessionID, stableID string) (core.ToolCallDetailResult, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::tool_call_detail")
}

func (SubagentBackendDefaults) NativeAgentHistory(ctx context.Context, owner, child string, before *NativeAgentHistoryCursor) (core.NativeAgentHistoryPage, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::native_agent_history")
}

func (SubagentBackendDefaults) Events(ctx context.Context, filter core.ApiEventFilter, afterSeq *uint64) (core.ApiEventPage, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::events")
}

func (SubagentBackendDefaults) ProfileConfig(ctx context.Context, profile string, model *string, refresh bool) (core.ProfileConfig, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::profile_config")
}

func (SubagentBackendDefaults) WarmProfileCapabilities(config *core.Config) {}

func (SubagentBackendDefaults) ProfileCapabilitiesSnapshot() *core.ProfileCapabilitiesSnapshot {
	return nil
}

func (SubagentBackendDefaults) SubagentCandidates(ctx context.Context, parentProfile string) (accounts.SubagentCandidates, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::subagent_candidates")
}

func (SubagentBackendDefaults) ReviewerCandidates(ctx context.Context) (accounts.SubagentCandidates, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::reviewer_candidates")
}

func (SubagentBackendDefaults) ReviewerAutoconfigureCandidates(ctx context.Context) (accounts.SubagentCandidates, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::reviewer_autoconfigure_candidates")
}

func (SubagentBackendDefaults) CachedModelEfforts(profile, model string) *[]core.SessionConfigChoice {
	return nil
}

func (SubagentBackendDefaults) SessionProfileCandidates(ctx context.Context) (accounts.SubagentCandidates, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::session_profile_candidates")
}

func (SubagentBackendDefaults) StartSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::start_subagent")
}

func (SubagentBackendDefaults) ListSubagents(ctx context.Context, parentSessionID string) ([]core.SubagentRecord, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::list_subagents")
}

func (SubagentBackendDefaults) SubagentWorkLiveness(ctx context.Context, childSessionID string) core.Liveness {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::subagent_work_liveness")
}

func (SubagentBackendDefaults) ReadContextFile(ctx context.Context, sessionID, path string) ([]byte, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::read_context_file")
}

func (SubagentBackendDefaults) ListWorkspaces(ctx context.Context) ([]core.WorkspaceRecord, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::list_workspaces")
}

func (SubagentBackendDefaults) Workspace(ctx context.Context, id string) (*core.WorkspaceRecord, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::workspace")
}

func (SubagentBackendDefaults) CreateWorkspace(ctx context.Context, name string) (core.WorkspaceRecord, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::create_workspace")
}

func (SubagentBackendDefaults) RefreshWorkspaces(ctx context.Context) error {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::refresh_workspaces")
}

func (SubagentBackendDefaults) CloseWorkspace(ctx context.Context, id string, admission *core.UpgradeWork) error {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::close_workspace")
}

func (SubagentBackendDefaults) CancelWorkspaceClose(id string) error {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::cancel_workspace_close")
}

func (SubagentBackendDefaults) ListWorkspaceDrafts(ctx context.Context) ([]client.WorkspaceDrafts, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::list_workspace_drafts")
}

func (SubagentBackendDefaults) RemoveProject(ctx context.Context, id string) error {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::remove_project")
}

func (SubagentBackendDefaults) CancelStart(ctx context.Context, sessionID string) error {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::cancel_start")
}

func (SubagentBackendDefaults) ResolveMessageTarget(ctx context.Context, requestedID string) (string, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::resolve_message_target")
}

func (SubagentBackendDefaults) DeliverMessage(ctx context.Context, senderSessionID, targetSessionID, text, requestID string, createdAtMs int64) (SessionMessageResponse, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::deliver_message")
}

func (SubagentBackendDefaults) RecordUserPrompt(ctx context.Context, sessionID, commandID, text string) {
}

func (SubagentBackendDefaults) SubagentReport(ctx context.Context, sessionID string) (*SubagentReportRecord, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::subagent_report")
}

func (SubagentBackendDefaults) Usage(ctx context.Context, sessionID string, afterSeq uint64, limit int) (*core.UsagePage, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::usage")
}

func (SubagentBackendDefaults) FinishedReview(ctx context.Context, sessionID string, reviewID *string) (*store.FinishedReview, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::finished_review")
}

func (SubagentBackendDefaults) UsageTree(ctx context.Context, parent string) (*core.UsageTree, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::usage_tree")
}

func (SubagentBackendDefaults) GuardianStats(ctx context.Context) (core.GuardianStatsResponse, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::guardian_stats")
}

func (SubagentBackendDefaults) UsageReport(ctx context.Context, query core.SessionUsageQuery) (core.SessionUsageReport, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::usage_report")
}

func (SubagentBackendDefaults) WriteFile(ctx context.Context, sessionID, path string, body UploadBody, expectedLen *uint64, overwrite bool) (uint64, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::write_file")
}

func (SubagentBackendDefaults) WikiSyncRequest() (client.WikiSyncStatus, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::wiki_sync_request")
}

func (SubagentBackendDefaults) WikiSyncWatch(ctx context.Context, epoch string, after uint64) (client.WikiSyncStatus, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::wiki_sync_watch")
}

func (SubagentBackendDefaults) WikiSearch(ctx context.Context, query string, limit int) (client.WikiSearchPage, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::wiki_search")
}

func (SubagentBackendDefaults) RequestUI(body client.UiRequestBody) (client.UiRequestReceipt, client.UiRequestRefusal) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::request_ui")
}

func (SubagentBackendDefaults) WikiBrief(ctx context.Context, wikiID string, maxChars int) (*string, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::wiki_brief")
}

func (SubagentBackendDefaults) WikiHits(ctx context.Context, wikiID, query string, contextMessages, perMessageChars int) (*client.WikiHitTranscript, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::wiki_hits")
}

func (SubagentBackendDefaults) WikiSession(ctx context.Context, wikiID string) (*client.WikiSessionInfo, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::wiki_session")
}

func (SubagentBackendDefaults) SessionWorkingContext(ctx context.Context, sessionID string) (*client.SessionWorkingContext, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::session_working_context")
}

func (SubagentBackendDefaults) SessionGitStatus(ctx context.Context, sessionID string) (*core.SessionGitStatus, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::session_git_status")
}

func (SubagentBackendDefaults) WikiRestore(ctx context.Context, request client.WikiRestoreRequest) (*client.RegisteredSession, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::wiki_restore")
}

// DefaultUnrestrictedProfileConfig is the default of UnrestrictedProfileConfig:
// the ordinary ProfileConfig(profile, nil, false).
func DefaultUnrestrictedProfileConfig(ctx context.Context, backend SubagentBackend, profile string) (core.ProfileConfig, error) {
	return backend.ProfileConfig(ctx, profile, nil, false)
}

// DefaultReviewerCandidatesForModel is the default of
// ReviewerCandidatesForModel: ReviewerCandidates.
func DefaultReviewerCandidatesForModel(ctx context.Context, backend SubagentBackend, model string, tried []string) (accounts.SubagentCandidates, error) {
	return backend.ReviewerCandidates(ctx)
}

// DefaultReviewerReadyCandidates is the default of ReviewerReadyCandidates:
// ReviewerCandidates.
func DefaultReviewerReadyCandidates(ctx context.Context, backend SubagentBackend, model string) (accounts.SubagentCandidates, error) {
	return backend.ReviewerCandidates(ctx)
}

// DefaultSubagentHandedBack is the default of SubagentHandedBack: it reads the
// child's liveness from the backend, then asks the store whether the child
// handed back its report (`store.SubagentHasHandedBack`).
func DefaultSubagentHandedBack(ctx context.Context, backend SubagentBackend, childSessionID string) (bool, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::subagent_handed_back")
}

// DefaultSetConfig is the default of SetConfig: the live actor's handle, or
// "session has no live actor".
func DefaultSetConfig(ctx context.Context, backend SubagentBackend, sessionID, key, value string) error {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::set_config")
}

// DefaultSubmitHumanPromptWithID is the default of SubmitHumanPromptWithID:
// PromptWithID.
func DefaultSubmitHumanPromptWithID(ctx context.Context, backend SubagentBackend, sessionID, text string, commandID *string) (uint64, error) {
	return backend.PromptWithID(ctx, sessionID, text, commandID)
}

// DefaultPromptWithID is the default of PromptWithID: Prompt without a
// command id, otherwise the live handle's submit under that id, answering its
// acceptance ordinal ("session has no live worker" when there is none).
func DefaultPromptWithID(ctx context.Context, backend SubagentBackend, sessionID, text string, commandID *string) (uint64, error) {
	panic("unported: mj-server/src/server/api/subagent_backend.rs SubagentBackend::prompt_with_id")
}

// backend is the installed SubagentBackend, or a 503 failure when the server
// has none.
func backend(state *serverState) (SubagentBackend, error) {
	if state.subagent == nil {
		return nil, ApiFailureUnavailable("this server has no subagent backend installed")
	}
	return state.subagent, nil
}
