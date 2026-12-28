// Port of mj-server/src/server/api/subagent_backend.rs.
//
// Rust's `SubagentBackend` is a trait with about ninety methods, most of them
// with default bodies. In Go the interface lists every method; a backend
// embeds SubagentBackendDefaults for the defaults that need nothing else from
// the backend, and the defaults that call other trait methods
// (UnrestrictedProfileConfig, ReviewerCandidatesForModel,
// ReviewerAutoconfigureCandidates, ReviewerReadyCandidates, SubagentHandedBack,
// ReadContextFile, SetConfig, SubmitHumanPromptWithID, PromptWithID) are the
// package functions DefaultXxx below, which an implementation calls from its
// own method (a Go embedded struct cannot dispatch to the embedding type).
// Every `BoxFuture<'_, T>` method takes a context.Context first. The nested
// `Result<Result<T, E>, ApiFailure>` is `(InnerResult[T, E], error)`.

package server

import (
	"context"
	"errors"
	"io"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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

// CandidateHost is where a selected profile will run, so candidate checks
// read its variables by that runtime's rules: SessionID names the session
// whose runtime it shares (a sub-agent's or oracle's parent, a reviewed
// session, a session moved in place), TargetTemplateID the template a new
// session starts from. The zero value means the target is not chosen yet; a
// profile is then checked by this machine's rules, and checked again where it
// runs once its target is known.
//
// A profile whose harness cannot open the host's workspace is left out
// (core.WorkspaceLaunchRefusal). A session host's workspace is that
// session's own roots (core.SessionRecord.WorkspaceRoots), which its
// sub-agents, oracle and reviewers borrow. BundleID and HasAdditionalMounts
// describe a new session's workspace; they are empty for every other host.
// Only directories that the selected target attaches count as roots.
// Placed, when set, is the launch site and workspace already resolved for a
// Move, and the check reads it instead of looking anything up again.
type CandidateHost struct {
	// Placed carries a Move's request-local snapshot. Its launch environment
	// may contain resolved secrets. Never log or serialize it.
	Placed              *PlacedHost `json:"-"`
	SessionID           string
	TargetTemplateID    string
	BundleID            string
	HasAdditionalMounts bool
	// NoGithubCredentials is the GitHub credential policy the request asks
	// for the session it launches, on top of the policy SessionID's record
	// holds (LaunchSite.NoGithubCredentials).
	NoGithubCredentials bool
}

// PlacedHost is a launch and workspace resolved from one snapshot.
type PlacedHost struct {
	Config   core.Config
	Site     core.LaunchSite
	Bundle   *core.ProjectBundle
	Attached bool
}

// NewSessionHost is the host of a new session launched on target with bundle
// and mounts, asking to withhold GitHub credentials when noGithubCredentials.
// A session that works in directory (a bare target) opens that folder, not
// the bundle, as registration does.
func NewSessionHost(target, bundle string, directory *string, mounts []core.AdditionalMount, noGithubCredentials bool) CandidateHost {
	if directory != nil {
		bundle = ""
	}
	return CandidateHost{TargetTemplateID: target, BundleID: bundle, HasAdditionalMounts: len(mounts) > 0, NoGithubCredentials: noGithubCredentials}
}

// Bundle is the configured bundle the host's new session works in, or nil
// when it works in a folder or names no configured bundle.
func (h CandidateHost) Bundle(config *core.Config) *core.ProjectBundle {
	if bundle, ok := config.Bundles[h.BundleID]; h.BundleID != "" && ok {
		return &bundle
	}
	return nil
}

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
	// CreateProject releases admission when it is done. A refusal is worded
	// for the person who asked.
	CreateProject(ctx context.Context, request core.CreateProjectRequest, admission *core.UpgradeWork) (InnerResult[core.CreatedProject, core.Refusal], error)
	PreflightNew(ctx context.Context, request client.NewSessionPreflightRequest, direct bool, admission *core.UpgradeWork, shutdown context.Context) (InnerResult[client.PreflightNew, PreflightFailure], error)
	PreflightResume(ctx context.Context, sessionID string, profileID *string, targetID string) (InnerResult[PreflightResume, PreflightFailure], error)
	CompletePath(ctx context.Context, host core.CompletionHost, prefix string, kind core.CompletionKind) (InnerResult[core.PathCompletion, string], error)
	// DiscoverProjects, ProjectCatalog, ContainerUpgradePreview,
	// ResolveSuspendBlockers and SuspendPreflight answer a refusal the
	// caller can act on, a daemon handoff, and any failure of a direct
	// (loopback-authenticated) request as its error; any other failure is
	// one the controller could not complete, whose detail stays in the
	// daemon log.
	DiscoverProjects(ctx context.Context, request core.ProjectDiscoveryRequest, direct bool) (InnerResult[core.ProjectDiscovery, PreflightFailureController], error)
	ProjectCatalog(ctx context.Context, refresh, retry, direct bool) (InnerResult[core.ProjectCatalogView, PreflightFailureController], error)
	// PrepareMove: a refusal is `Err(Some(refusal))`; a failure with no
	// refusal is `Err(None)`.
	PrepareMove(ctx context.Context, selection core.MoveSelection, direct bool) (InnerResult[core.MovePreparation, *core.Refusal], error)
	MarkConversationRead(ctx context.Context, clientID, sessionID string, through uint64) (InnerResult[unit, string], error)
	ClientState(ctx context.Context, clientID, sessionID string) (InnerResult[ViewerClientState, string], error)
	SaveDraft(ctx context.Context, clientID, sessionID, draft string) (InnerResult[unit, string], error)
	MarkWorkspaceRead(ctx context.Context, clientID, workspaceID string) (InnerResult[unit, string], error)
	PromptHistory(ctx context.Context, sessionID, query, scope string) (InnerResult[ViewerPromptHistory, string], error)
	SetContainerSettings(ctx context.Context, sessionID string, resourceAllocation *core.SessionResourceAllocation, mounts []core.AdditionalMount) (InnerResult[*core.ContainerUpgradePreview, ActionOutcome], error)
	ContainerUpgradePreview(ctx context.Context, sessionID string, direct bool) (InnerResult[core.ContainerUpgradePreview, PreflightFailureController], error)
	ResolveSuspendBlockers(ctx context.Context, sessionID string, direct bool) (InnerResult[core.ResolveSuspendBlockersResponse, PreflightFailureController], error)
	SuspendPreflight(ctx context.Context, sessionID string, dryRun, withoutCheckpoint, historyOnly, direct bool) (InnerResult[core.SuspendPreflight, PreflightFailureController], error)
	PurgeUntracked(ctx context.Context, request PurgeUntrackedRequest) (InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure], error)
	StopBackgroundTask(ctx context.Context, sessionID, backgroundTaskID string) (InnerResult[unit, BackgroundTaskStopFailure], error)
	PushNotice(sessionID string, message l10n.Message)
	// PushNoticef is PushNotice for a notice each client's language words.
	PushNoticef(sessionID string, format l10n.Text, args ...any)
	// ProfileLoginErrors are the current login failures from the daemon's
	// publication; memory only.
	ProfileLoginErrors() (map[string]string, error)
	SubagentConfig(ctx context.Context) (core.SubagentConfig, error)
	// QuotaTelemetry is the current trailing-60-minute velocity and durable
	// placement reservations.
	QuotaTelemetry(ctx context.Context) (accounts.QuotaTelemetrySnapshot, error)
	QuotaTelemetryStore() *accounts.QuotaTelemetryStore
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
	// SubagentCandidates is every enabled profile a parent
	// may use for a sub-agent, with its discovered choices and
	// remaining quota. It waits for pending discovery; a profile whose
	// discovery fails is reported as unavailable rather than failing the whole
	// answer.
	SubagentCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error)
	// ReviewerCandidates are the enabled profiles available to review
	// children, with current quota and health.
	ReviewerCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error)
	// ReviewerCandidatesForModel waits for a profile not in tried to report
	// that it offers model, then returns the ready candidates that were not
	// tried. A profile whose capability check fails is reported in
	// `unavailable` with its reason, and not tried again. It fails when no
	// further profile does and none could be checked, or when no profile
	// returned a capability list (DefaultReviewerCandidatesForModel).
	ReviewerCandidatesForModel(ctx context.Context, host CandidateHost, model string, tried []string, choice *core.SubagentChoice) (accounts.SubagentCandidates, error)
	ReviewerAutoconfigureCandidates(ctx context.Context, host CandidateHost) (accounts.SubagentCandidates, error)
	// CachedModelEfforts are the efforts profile offers for model from
	// completed discovery, without starting a probe; nil is unknown.
	CachedModelEfforts(profile, model string) *[]core.SessionConfigChoice
	ReviewerReadyCandidates(ctx context.Context, host CandidateHost, model string, harness *core.HarnessKind) (accounts.SubagentCandidates, error)
	// SessionProfileCandidates is every enabled profile usable for a
	// user-created session, with its discovered choices and remaining quota.
	// This is independent of the enabled profile set available for sub-agent
	// use.
	SessionProfileCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error)
	// ReplaySubagent returns (nil, nil) when the key has no registration.
	ReplaySubagent(ctx context.Context, parentSessionID string, kind core.SubagentKind, requestKey string) (*core.SubagentRecord, error)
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
	// EnsureSessionAwakeForInput starts a parked session and keeps it from being
	// parked again until release is called, once its worker has the input.
	EnsureSessionAwakeForInput(ctx context.Context, sessionID string) (release func(), err error)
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
	HistoryQuery(ctx context.Context, query core.HistoryQuery) (any, error)
	UsageRollup(ctx context.Context, query core.UsageRollupQuery) (*core.UsageRollupReport, error)
	Usage(ctx context.Context, sessionID string, afterSeq uint64, limit int) (*core.UsagePage, error)
	// FinishedReview is one finished review's per-role output, or the latest
	// when reviewID is nil. The rows outlive the reviewer child sessions.
	FinishedReview(ctx context.Context, sessionID string, reviewID *string) (*store.FinishedReview, error)
	UsageTree(ctx context.Context, parent string) (*core.UsageTree, error)
	GuardianStats(ctx context.Context) (core.GuardianStatsResponse, error)
	UsageReport(ctx context.Context, query core.SessionUsageQuery) (core.SessionUsageReport, error)
	// Diff, ReadFile, WriteFile, PushBranch, ExportPatch and Bundle answer
	// a refusal the caller can act on, a daemon handoff, a cancelled request
	// and any failure of a direct (loopback-authenticated) request as the
	// error, which is an ExportErrorFailed or carries its own answer; any other
	// failure is one the controller could not complete, whose detail stays
	// in the daemon log.
	//
	// Diff is a unified diff of the session's work.
	Diff(ctx context.Context, sessionID string, options DiffOptions, direct bool) (InnerResult[string, PreflightFailureController], error)
	// ReadFile is one file, a directory as a zip archive, or a listing of
	// either, from the session's target.
	ReadFile(ctx context.Context, sessionID, path string, mode checkpoint.FetchMode, direct bool) (InnerResult[checkpoint.FetchedPath, PreflightFailureController], error)
	// WriteFile writes body to path on the session's target.
	WriteFile(ctx context.Context, sessionID, path string, body UploadBody, expectedLen *uint64, overwrite, direct bool) (InnerResult[uint64, PreflightFailureController], error)
	// PushBranch pushes the session's branch to its repository's default
	// remote.
	PushBranch(ctx context.Context, sessionID, branch string, direct bool) (InnerResult[PushedBranch, PreflightFailureController], error)
	// ExportPatch is the session's whole tracked work as a patch, from its
	// target while it has one and from its checkpoint after it stopped.
	ExportPatch(ctx context.Context, sessionID string, direct bool) (InnerResult[ExportPatch, PreflightFailureController], error)
	// Bundle is a git bundle of the session's committed work.
	Bundle(ctx context.Context, sessionID string, direct bool) (InnerResult[BundleExport, PreflightFailureController], error)
	WikiSyncRequest(native bool) (history.SyncRequest, error)
	WikiSyncWatch(ctx context.Context, epoch string, after uint64) (client.WikiSyncStatus, error)
	WikiSearch(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error)
	// RequestUI publishes a dashboard request (`mj ui`) to the attached
	// dashboards; the refusal is nil on success.
	RequestUI(body wiretypes.UiRequestBody) (wiretypes.UiRequestReceipt, wiretypes.UiRequestRefusal)
	// WikiBrief is nil when the index holds no session with that id.
	WikiBrief(ctx context.Context, wikiID string, maxChars int) (*string, error)
	// WikiHits are the passages of one indexed session that match a query; nil
	// when the index holds no session with that id.
	WikiHits(ctx context.Context, wikiID, query string, contextMessages, perMessageChars int, userOnly bool) (*client.WikiHitTranscript, error)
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
// here: a backend implements those itself, by calling the DefaultXxx function
// of the same name (a Go embedded struct cannot dispatch to the embedding
// type).
type SubagentBackendDefaults struct{}

// controllerUnavailable is `ApiError::controller_unavailable().into()`.
func controllerUnavailable() *ApiFailure {
	return apiFailureFromApiError(apiErrorControllerUnavailable())
}

func (SubagentBackendDefaults) LiveCheckpointPublishedAt(ctx context.Context, sessionID string) (*string, error) {
	return nil, nil
}

func (SubagentBackendDefaults) DashboardBackend() DashboardBackend { return nil }

// EnsureSessionAwakeForInput: a backend without a daemon parks nothing.
func (SubagentBackendDefaults) EnsureSessionAwakeForInput(ctx context.Context, sessionID string) (release func(), err error) {
	return func() {}, nil
}

func (SubagentBackendDefaults) CreateBundle(ctx context.Context, source string, exactSources *[]string, discovered, includeProject bool, admission *core.UpgradeWork) (InnerResult[CreateBundleResponse, BundleFailure], error) {
	return InnerResult[CreateBundleResponse, BundleFailure]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) CreateProject(ctx context.Context, request core.CreateProjectRequest, admission *core.UpgradeWork) (InnerResult[core.CreatedProject, core.Refusal], error) {
	admission.Release()
	return InnerResult[core.CreatedProject, core.Refusal]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) PreflightNew(ctx context.Context, request client.NewSessionPreflightRequest, direct bool, admission *core.UpgradeWork, shutdown context.Context) (InnerResult[client.PreflightNew, PreflightFailure], error) {
	return InnerResult[client.PreflightNew, PreflightFailure]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) PreflightResume(ctx context.Context, sessionID string, profileID *string, targetID string) (InnerResult[PreflightResume, PreflightFailure], error) {
	return InnerResult[PreflightResume, PreflightFailure]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) CompletePath(ctx context.Context, host core.CompletionHost, prefix string, kind core.CompletionKind) (InnerResult[core.PathCompletion, string], error) {
	return InnerResult[core.PathCompletion, string]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) DiscoverProjects(ctx context.Context, request core.ProjectDiscoveryRequest, direct bool) (InnerResult[core.ProjectDiscovery, PreflightFailureController], error) {
	return InnerResult[core.ProjectDiscovery, PreflightFailureController]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) ProjectCatalog(ctx context.Context, refresh, retry, direct bool) (InnerResult[core.ProjectCatalogView, PreflightFailureController], error) {
	return InnerResult[core.ProjectCatalogView, PreflightFailureController]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) PrepareMove(ctx context.Context, selection core.MoveSelection, direct bool) (InnerResult[core.MovePreparation, *core.Refusal], error) {
	return InnerResult[core.MovePreparation, *core.Refusal]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) MarkConversationRead(ctx context.Context, clientID, sessionID string, through uint64) (InnerResult[unit, string], error) {
	return InnerResult[unit, string]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) ClientState(ctx context.Context, clientID, sessionID string) (InnerResult[ViewerClientState, string], error) {
	return InnerResult[ViewerClientState, string]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) SaveDraft(ctx context.Context, clientID, sessionID, draft string) (InnerResult[unit, string], error) {
	return InnerResult[unit, string]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) MarkWorkspaceRead(ctx context.Context, clientID, workspaceID string) (InnerResult[unit, string], error) {
	return InnerResult[unit, string]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) PromptHistory(ctx context.Context, sessionID, query, scope string) (InnerResult[ViewerPromptHistory, string], error) {
	return InnerResult[ViewerPromptHistory, string]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) SetContainerSettings(ctx context.Context, sessionID string, resourceAllocation *core.SessionResourceAllocation, mounts []core.AdditionalMount) (InnerResult[*core.ContainerUpgradePreview, ActionOutcome], error) {
	return InnerResult[*core.ContainerUpgradePreview, ActionOutcome]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) ContainerUpgradePreview(ctx context.Context, sessionID string, direct bool) (InnerResult[core.ContainerUpgradePreview, PreflightFailureController], error) {
	return InnerResult[core.ContainerUpgradePreview, PreflightFailureController]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) ResolveSuspendBlockers(ctx context.Context, sessionID string, direct bool) (InnerResult[core.ResolveSuspendBlockersResponse, PreflightFailureController], error) {
	return InnerResult[core.ResolveSuspendBlockersResponse, PreflightFailureController]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) SuspendPreflight(ctx context.Context, sessionID string, dryRun, withoutCheckpoint, historyOnly, direct bool) (InnerResult[core.SuspendPreflight, PreflightFailureController], error) {
	return InnerResult[core.SuspendPreflight, PreflightFailureController]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) PurgeUntracked(ctx context.Context, request PurgeUntrackedRequest) (InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure], error) {
	return InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure]{}, ApiFailureUnavailablef("the controller is unavailable")
}

func (SubagentBackendDefaults) StopBackgroundTask(ctx context.Context, sessionID, backgroundTaskID string) (InnerResult[unit, BackgroundTaskStopFailure], error) {
	return InnerResult[unit, BackgroundTaskStopFailure]{}, controllerUnavailable()
}

func (SubagentBackendDefaults) PushNotice(sessionID string, message l10n.Message) {}

func (SubagentBackendDefaults) PushNoticef(sessionID string, format l10n.Text, args ...any) {}

func (SubagentBackendDefaults) ProfileLoginErrors() (map[string]string, error) {
	return map[string]string{}, nil
}

func (SubagentBackendDefaults) SubagentConfig(ctx context.Context) (core.SubagentConfig, error) {
	return core.SubagentConfig{}, errors.New("sub-agent configuration unavailable")
}

func (SubagentBackendDefaults) QuotaTelemetry(ctx context.Context) (accounts.QuotaTelemetrySnapshot, error) {
	return accounts.QuotaTelemetrySnapshot{}, nil
}

func (SubagentBackendDefaults) QuotaTelemetryStore() *accounts.QuotaTelemetryStore {
	return accounts.NewQuotaTelemetryStore()
}

func (SubagentBackendDefaults) PowerRanking(ctx context.Context) (accounts.PowerRankingSnapshot, error) {
	return *accounts.PowerRankingSnapshotBaseline(), nil
}

func (SubagentBackendDefaults) RecordPlacement(profileID, category string) {}

func (SubagentBackendDefaults) WaitRevision(sessionID string) (*uint64, error) { return nil, nil }

func (SubagentBackendDefaults) ValidateGithubBundle(ctx context.Context, bundleID string) error {
	return nil
}

func (SubagentBackendDefaults) GithubToken(ctx context.Context, owner *string, repositories [][2]string) (string, error) {
	return "", errors.New("GitHub App credentials are not configured; set [github.app] in config.toml")
}

func (SubagentBackendDefaults) TranscriptHistory(ctx context.Context, sessionID string, before *core.TranscriptCursor) (core.TranscriptHistoryPage, error) {
	page, err := store.LoadTranscriptHistory(sessionID, before, 128)
	if err != nil {
		return core.TranscriptHistoryPage{}, err
	}
	if page == nil {
		return core.TranscriptHistoryPage{}, errors.New("session history is unavailable")
	}
	return *page, nil
}

func (SubagentBackendDefaults) NativeAgentToolCallDetail(ctx context.Context, owner, child, stableID string) (core.ToolCallDetailResult, error) {
	return store.LoadNativeAgentToolCallDetail(owner, child, stableID)
}

func (SubagentBackendDefaults) ToolCallDetail(ctx context.Context, sessionID, stableID string) (core.ToolCallDetailResult, error) {
	return sessionruntime.LoadToolCallDetailWithCheckpointFallback(sessionID, stableID)
}

func (SubagentBackendDefaults) NativeAgentHistory(ctx context.Context, owner, child string, before *NativeAgentHistoryCursor) (core.NativeAgentHistoryPage, error) {
	var cursor *core.TranscriptCursor
	if before != nil {
		cursor = &core.TranscriptCursor{Position: before.Position, StableID: before.ID}
	}
	return store.NativeAgentHistory(owner, child, cursor)
}

func (SubagentBackendDefaults) Events(ctx context.Context, filter core.ApiEventFilter, afterSeq *uint64) (core.ApiEventPage, error) {
	return loadEvents(ctx, filter, afterSeq)
}

func (SubagentBackendDefaults) ProfileConfig(ctx context.Context, profile string, model *string, refresh bool) (core.ProfileConfig, error) {
	return profilecatalog.Discover(ctx, profile, model, refresh)
}

func (SubagentBackendDefaults) WarmProfileCapabilities(config *core.Config) {}

func (SubagentBackendDefaults) ProfileCapabilitiesSnapshot() *core.ProfileCapabilitiesSnapshot {
	return nil
}

func (SubagentBackendDefaults) SubagentCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, errors.New("sub-agent profiles are unavailable")
}

func (SubagentBackendDefaults) ReviewerCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, errors.New("reviewer profiles are unavailable")
}

func (SubagentBackendDefaults) CachedModelEfforts(profile, model string) *[]core.SessionConfigChoice {
	return nil
}

func (SubagentBackendDefaults) SessionProfileCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, errors.New("session profile selection is unavailable")
}

func (SubagentBackendDefaults) ReplaySubagent(ctx context.Context, parent string, kind core.SubagentKind, key string) (*core.SubagentRecord, error) {
	return nil, errors.New("sub-agent creation is unavailable")
}

func (SubagentBackendDefaults) StartSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	return core.SubagentRecord{}, errors.New("sub-agent creation is unavailable")
}

func (SubagentBackendDefaults) ListSubagents(ctx context.Context, parentSessionID string) ([]core.SubagentRecord, error) {
	return store.ListSubagents(parentSessionID)
}

// SubagentWorkLiveness publishes none: the store does not carry it, so a
// backend without live sessions has nothing to say.
func (SubagentBackendDefaults) SubagentWorkLiveness(ctx context.Context, childSessionID string) core.Liveness {
	return core.Liveness{Known: true}
}

func (SubagentBackendDefaults) ListWorkspaces(ctx context.Context) ([]core.WorkspaceRecord, error) {
	return store.ListWorkspaces()
}

func (SubagentBackendDefaults) Workspace(ctx context.Context, id string) (*core.WorkspaceRecord, error) {
	return store.WorkspaceRecord(id)
}

func (SubagentBackendDefaults) CreateWorkspace(ctx context.Context, name string) (core.WorkspaceRecord, error) {
	return store.CreateOrGetWorkspace(name)
}

func (SubagentBackendDefaults) RefreshWorkspaces(ctx context.Context) error { return nil }

func (SubagentBackendDefaults) CloseWorkspace(ctx context.Context, id string, admission *core.UpgradeWork) error {
	return ApiFailureUnavailablef("workspace close is unavailable")
}

func (SubagentBackendDefaults) ListWorkspaceDrafts(ctx context.Context) ([]client.WorkspaceDrafts, error) {
	return nil, errors.New("terminal drafts are unavailable")
}

func (SubagentBackendDefaults) RemoveProject(ctx context.Context, id string) error {
	return errors.New("project removal is unavailable")
}

func (SubagentBackendDefaults) CancelStart(ctx context.Context, sessionID string) error { return nil }

func (SubagentBackendDefaults) ResolveMessageTarget(ctx context.Context, requestedID string) (string, error) {
	return "", errors.New("session messaging is unavailable")
}

func (SubagentBackendDefaults) DeliverMessage(ctx context.Context, senderSessionID, targetSessionID, text, requestID string, createdAtMs int64) (SessionMessageResponse, error) {
	return SessionMessageResponse{}, errors.New("session messaging is unavailable")
}

func (SubagentBackendDefaults) RecordUserPrompt(ctx context.Context, sessionID, commandID, text string) {
}

func (SubagentBackendDefaults) SubagentReport(ctx context.Context, sessionID string) (*SubagentReportRecord, error) {
	return nil, nil
}

func (SubagentBackendDefaults) Usage(ctx context.Context, sessionID string, afterSeq uint64, limit int) (*core.UsagePage, error) {
	return store.LoadSessionUsage(sessionID, afterSeq, limit)
}

func (SubagentBackendDefaults) FinishedReview(ctx context.Context, sessionID string, reviewID *string) (*store.FinishedReview, error) {
	return store.FinishedReviewOf(sessionID, reviewID)
}

func (SubagentBackendDefaults) UsageTree(ctx context.Context, parent string) (*core.UsageTree, error) {
	return store.LoadUsageTree(parent)
}

func (SubagentBackendDefaults) GuardianStats(ctx context.Context) (core.GuardianStatsResponse, error) {
	return core.GuardianStatsResponse{}, nil
}

func (SubagentBackendDefaults) UsageReport(ctx context.Context, query core.SessionUsageQuery) (core.SessionUsageReport, error) {
	return store.LoadSessionUsageReport(&query, profilecatalog.AdvertisedModels(), map[string]string{})
}

func (SubagentBackendDefaults) WriteFile(ctx context.Context, sessionID, path string, body UploadBody, expectedLen *uint64, overwrite, direct bool) (InnerResult[uint64, PreflightFailureController], error) {
	return InnerResult[uint64, PreflightFailureController]{}, core.RefusalPreconditionf("file injection is unavailable")
}

func (SubagentBackendDefaults) WikiSyncRequest(native bool) (history.SyncRequest, error) {
	return history.SyncRequest{}, errors.New("session history sync is unavailable")
}

func (SubagentBackendDefaults) WikiSyncWatch(ctx context.Context, epoch string, after uint64) (client.WikiSyncStatus, error) {
	return client.WikiSyncStatus{}, errors.New("session history sync is unavailable")
}

func (SubagentBackendDefaults) WikiSearch(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error) {
	return client.WikiSearchPage{}, errors.New("session history search is unavailable")
}

func (SubagentBackendDefaults) RequestUI(body wiretypes.UiRequestBody) (wiretypes.UiRequestReceipt, wiretypes.UiRequestRefusal) {
	return wiretypes.UiRequestReceipt{}, wiretypes.UiRequestRefusalNoDashboard{}
}

func (SubagentBackendDefaults) WikiBrief(ctx context.Context, wikiID string, maxChars int) (*string, error) {
	return nil, errors.New("session history briefings are unavailable")
}

func (SubagentBackendDefaults) WikiHits(ctx context.Context, wikiID, query string, contextMessages, perMessageChars int, userOnly bool) (*client.WikiHitTranscript, error) {
	return nil, errors.New("session history transcript hits are unavailable")
}

func (SubagentBackendDefaults) WikiSession(ctx context.Context, wikiID string) (*client.WikiSessionInfo, error) {
	return nil, errors.New("session history lookups are unavailable")
}

func (SubagentBackendDefaults) SessionWorkingContext(ctx context.Context, sessionID string) (*client.SessionWorkingContext, error) {
	return nil, errors.New("working context probes are unavailable")
}

func (SubagentBackendDefaults) SessionGitStatus(ctx context.Context, sessionID string) (*core.SessionGitStatus, error) {
	return nil, errors.New("git status probes are unavailable")
}

func (SubagentBackendDefaults) WikiRestore(ctx context.Context, request client.WikiRestoreRequest) (*client.RegisteredSession, error) {
	return nil, errors.New("session history restore is unavailable")
}

// DefaultUnrestrictedProfileConfig is the default of UnrestrictedProfileConfig:
// the ordinary ProfileConfig(profile, nil, false).
func DefaultUnrestrictedProfileConfig(ctx context.Context, backend SubagentBackend, profile string) (core.ProfileConfig, error) {
	return backend.ProfileConfig(ctx, profile, nil, false)
}

// DefaultReviewerCandidatesForModel is the default of
// ReviewerCandidatesForModel: ReviewerCandidates.
func DefaultReviewerCandidatesForModel(ctx context.Context, host CandidateHost, backend SubagentBackend, model string, tried []string, choice *core.SubagentChoice) (accounts.SubagentCandidates, error) {
	var harnesses []core.HarnessKind
	if choice != nil && choice.Harness != nil {
		harnesses = []core.HarnessKind{*choice.Harness}
	}
	return backend.ReviewerCandidates(ctx, host, harnesses)
}

// DefaultReviewerAutoconfigureCandidates is the default of
// ReviewerAutoconfigureCandidates: ReviewerCandidates.
func DefaultReviewerAutoconfigureCandidates(ctx context.Context, host CandidateHost, backend SubagentBackend) (accounts.SubagentCandidates, error) {
	return backend.ReviewerCandidates(ctx, host, nil)
}

// DefaultReviewerReadyCandidates is the default of ReviewerReadyCandidates:
// ReviewerCandidates.
func DefaultReviewerReadyCandidates(ctx context.Context, host CandidateHost, backend SubagentBackend, model string, harness *core.HarnessKind) (accounts.SubagentCandidates, error) {
	var harnesses []core.HarnessKind
	if harness != nil {
		harnesses = []core.HarnessKind{*harness}
	}
	return backend.ReviewerCandidates(ctx, host, harnesses)
}

// DefaultSubagentHandedBack is the default of SubagentHandedBack: it reads the
// child's liveness from the backend, then asks the store whether the child
// handed back its report (`store.SubagentHasHandedBack`).
func DefaultSubagentHandedBack(ctx context.Context, backend SubagentBackend, childSessionID string) (bool, error) {
	liveness := backend.SubagentWorkLiveness(ctx, childSessionID)
	return store.SubagentHasHandedBack(childSessionID, &liveness)
}

// DefaultReadContextFile is the default of ReadContextFile: the file's
// content, read through ReadFile. A directory is refused.
func DefaultReadContextFile(ctx context.Context, backend SubagentBackend, sessionID, path string) ([]byte, error) {
	// A sub-agent handoff reads the parent's file for its worker, which
	// words the failure itself, so every failure answers as the error.
	read, err := backend.ReadFile(ctx, sessionID, path, checkpoint.FetchMode{}, true)
	if err != nil {
		return nil, err
	}
	fetched := read.Value
	defer fetched.Close() //nolint:errcheck // anonymous fetch spool: discarded on close, nothing to keep
	if fetched.Kind != checkpoint.FetchedKindFile {
		return nil, core.RefusalPreconditionf("%s is a directory, not a file", path)
	}
	content, err := io.ReadAll(fetched.Reader())
	if err != nil {
		return nil, ExportErrorFailed{Err: err}
	}
	return content, nil
}

// DefaultSetConfig is the default of SetConfig: the live actor's handle, or
// "session has no live actor".
func DefaultSetConfig(ctx context.Context, backend SubagentBackend, sessionID, key, value string) error {
	handle, err := backend.SessionHandle(ctx, sessionID)
	if err != nil {
		return err
	}
	if handle == nil {
		return errors.New("session has no live actor")
	}
	return handle.SetConfig(ctx, key, value)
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
	if commandID == nil {
		return backend.Prompt(ctx, sessionID, text)
	}
	handle, err := backend.SessionHandle(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if handle == nil {
		return 0, errors.New("session has no live worker")
	}
	block := acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}
	return handle.Submit(ctx, *commandID, core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{block}})
}

// backend is the installed SubagentBackend, or a 503 failure when the server
// has none.
func backend(state *serverState) (SubagentBackend, error) {
	if state.subagent == nil {
		return nil, ApiFailureUnavailablef("this server has no subagent backend installed")
	}
	return state.subagent, nil
}

func (SubagentBackendDefaults) UsageRollup(ctx context.Context, query core.UsageRollupQuery) (*core.UsageRollupReport, error) {
	return store.LoadUsageRollup(ctx, query, store.UsagePricingContext{}, nil)
}

func (SubagentBackendDefaults) HistoryQuery(ctx context.Context, query core.HistoryQuery) (any, error) {
	return nil, errors.New("history unavailable")
}
