// Port of the test support of mj-server/src/server/api/tests.rs: FakeBackend,
// FakeSession, FakeWorkspaces, live_view, and the api_app helpers that build a
// server around a FakeBackend; and of the call types of mj-server/src/server/
// tests.rs they use (BundleCall, PurgeCall, capture_viewer_call).
//
// FakeBackend is a hand-written SubagentBackend: it returns the exact
// observations each test sets and records what the handlers asked for. The
// tests of every API handler are driven by it.
//
// Reading the Go form of a Rust test:
//
//   - A Rust `FakeBackend { field: value, ..FakeBackend::default() }` is a
//     `&FakeBackend{field: value}`; the zero value is Rust's default, except
//     for the three things Rust's default builds itself: the workspaces (one,
//     named "existing"; fakeWorkspacesEmpty() for none), the upgrade gate (one
//     of its own: backend.gate()) and the shutdown token
//     (backend.cancelShutdown()).
//   - A `Mutex<Vec<..>>` that the handler fills and the test reads is a
//     recorder[T]: backend.prompts.All(). A `Mutex<..>` field a test sets or
//     changes (turnStates, transcript, childReport, events, ...) is a plain
//     field guarded by backend.mu: a test sets it in the literal and, to
//     change it later, holds backend.mu.
//   - `Arc<AtomicUsize>` counters are atomic.Int64 (turnStateReads,
//     startupReads, reportReads) and atomic.Uint64 (waitRevision).
//   - A tokio oneshot reply is a *oneshotSender[T]; a reply a test drops
//     instead of answering is oneshotSender.Drop().

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// recorder is a `Mutex<Vec<T>>` a fake appends to and a test reads.
type recorder[T any] struct {
	mu    sync.Mutex
	items []T
}

// Add records one item.
func (r *recorder[T]) Add(item T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, item)
}

// All is a copy of what was recorded, oldest first.
func (r *recorder[T]) All() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]T(nil), r.items...)
}

// Len is how many items were recorded.
func (r *recorder[T]) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.items)
}

// oneshotSender is tokio's `oneshot::Sender`: it answers once. Dropping it
// without an answer fails the receiver, as dropping the Rust sender does.
type oneshotSender[T any] struct {
	once sync.Once
	ch   chan T
}

// oneshotReceiver is tokio's `oneshot::Receiver`.
type oneshotReceiver[T any] struct{ ch <-chan T }

func newOneshot[T any]() (*oneshotSender[T], *oneshotReceiver[T]) {
	ch := make(chan T, 1)
	return &oneshotSender[T]{ch: ch}, &oneshotReceiver[T]{ch: ch}
}

// Send answers the receiver; a second answer, or one after Drop, is ignored.
func (s *oneshotSender[T]) Send(value T) {
	s.once.Do(func() {
		s.ch <- value
		close(s.ch)
	})
}

// Drop abandons the reply: the receiver fails.
func (s *oneshotSender[T]) Drop() {
	s.once.Do(func() { close(s.ch) })
}

// Recv waits for the answer; false when the sender was dropped or ctx ended.
func (r *oneshotReceiver[T]) Recv(ctx context.Context) (T, bool) {
	select {
	case value, ok := <-r.ch:
		return value, ok
	case <-ctx.Done():
		var zero T
		return zero, false
	}
}

// captureViewerCall is `capture_viewer_call`: it sends the call a test
// answers through its reply, and waits for the answer. A closed channel or a
// dropped reply is the 503 `controller unavailable`.
func captureViewerCall[T, E, R any](
	ctx context.Context,
	calls async.MpscSender[R],
	build func(reply *oneshotSender[InnerResult[T, E]]) R,
) (InnerResult[T, E], error) {
	reply, answer := newOneshot[InnerResult[T, E]]()
	if err := calls.Send(ctx, build(reply)); err != nil {
		return InnerResult[T, E]{}, controllerUnavailable()
	}
	result, ok := answer.Recv(ctx)
	if !ok {
		return InnerResult[T, E]{}, controllerUnavailable()
	}
	return result, nil
}

// BundleCall is a bundle creation a test answers through Reply.
type BundleCall struct {
	Source string
	Reply  *oneshotSender[InnerResult[CreateBundleResponse, BundleFailure]]
}

// PurgeCall is a purge a test answers through Reply.
type PurgeCall struct {
	Request PurgeUntrackedRequest
	Reply   *oneshotSender[InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure]]
}

// fakeWorkspaces is `FakeWorkspaces`: the workspaces the fake store holds.
//
// It holds one by default, because the interesting case is the other one: an
// instance with no workspace at all, which is what a fresh `mj -i <name>` is.
type fakeWorkspaces struct {
	mu      sync.Mutex
	records []core.WorkspaceRecord
}

// fakeWorkspacesEmpty is `FakeWorkspaces::empty`.
func fakeWorkspacesEmpty() *fakeWorkspaces { return &fakeWorkspaces{} }

// fakeWorkspacesOf is `FakeWorkspaces(Mutex::new(vec![..]))`.
func fakeWorkspacesOf(records ...core.WorkspaceRecord) *fakeWorkspaces {
	return &fakeWorkspaces{records: records}
}

// fakeWorkspacesDefault is `FakeWorkspaces::default`: one workspace.
func fakeWorkspacesDefault() *fakeWorkspaces {
	return fakeWorkspacesOf(fakeWorkspaceRecord("existing"))
}

// fakeWorkspaceRecord is `FakeWorkspaces::record`.
func fakeWorkspaceRecord(name string) core.WorkspaceRecord {
	return core.WorkspaceRecord{
		ID:           "id-of-" + name,
		Name:         name,
		CreatedAt:    "now",
		LastOpenedAt: "now",
		SessionCount: 0,
	}
}

// All is a copy of the workspaces.
func (w *fakeWorkspaces) All() []core.WorkspaceRecord {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]core.WorkspaceRecord{}, w.records...)
}

// spawnedChild is `SPAWNED_CHILD`: the child id the fake backend reports for a
// spawn.
const spawnedChild = "spawned-child-1"

// fakeSubmission is one command a FakeSession accepted.
type fakeSubmission struct {
	CommandID string
	Command   core.RelayCommand
}

// fakeSession is `FakeSession`: a live session actor that reports one view
// and accepts every command. Hand-written rather than mocked so a handler
// test runs the real path from the route through the backend to the session's
// own configuration.
type fakeSession struct {
	sessionID   string
	view        client.ManagedSessionView
	liveRx      *async.WatchReceiver[client.ManagedSessionView]
	submissions *recorder[fakeSubmission]
}

var _ client.SessionHandleBackend = (*fakeSession)(nil)

func (s *fakeSession) ToolCallDetail(ctx context.Context, stableID string) (core.ToolCallDetailResult, error) {
	return nil, nil
}

func (s *fakeSession) SearchPrompts(ctx context.Context, bundleID string, scope core.HistoryScope, query string, after *core.HistoryCursor, limit int) (core.PromptHistoryPage, error) {
	return core.PromptHistoryPage{}, nil
}

func (s *fakeSession) SessionPrompts(ctx context.Context) ([]core.PromptHistoryEntry, error) {
	return []core.PromptHistoryEntry{}, nil
}

// ConfigResult is done (accepted) exactly while the view is connected.
func (s *fakeSession) ConfigResult(ctx context.Context, commandID string) (*l10n.Message, bool, error) {
	return nil, s.View().Connected, nil
}

func (s *fakeSession) CloneBox() client.SessionHandleBackend {
	clone := *s
	if s.liveRx != nil {
		clone.liveRx = s.liveRx.Clone()
	}
	return &clone
}

func (s *fakeSession) SessionID() string { return s.sessionID }

func (s *fakeSession) View() client.ManagedSessionView {
	if s.liveRx != nil {
		return s.liveRx.Borrow()
	}
	return s.view
}

func (s *fakeSession) IsStopped() bool { return false }

func (s *fakeSession) HasChanged() (bool, error) {
	if s.liveRx == nil {
		return false, nil
	}
	return s.liveRx.HasChanged()
}

// Changed waits for the live view to change; a session with no live view
// never changes.
func (s *fakeSession) Changed(ctx context.Context) (client.ManagedSessionView, error) {
	if s.liveRx == nil {
		<-ctx.Done()
		return client.ManagedSessionView{}, ctx.Err()
	}
	if err := s.liveRx.Changed(ctx); err != nil {
		return client.ManagedSessionView{}, err
	}
	return s.liveRx.Borrow(), nil
}

func (s *fakeSession) EnqueueSubmit(ctx context.Context, commandID string, command core.RelayCommand) (client.PendingRelaySubmit, error) {
	s.submissions.Add(fakeSubmission{CommandID: commandID, Command: command})
	return client.NewPendingRelaySubmit(func(context.Context) (uint64, error) { return 1, nil }), nil
}

func (s *fakeSession) EnqueueSync(ctx context.Context) (client.PendingRelaySync, error) {
	return client.NewPendingRelaySync(func(context.Context) error { return nil }), nil
}

func (s *fakeSession) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	return nil
}

func (s *fakeSession) StopBackgroundTask(ctx context.Context, backgroundTaskID string, ifIdle *core.StopBackgroundTaskIfIdle) error {
	return nil
}

func (s *fakeSession) Reviewer(ctx context.Context, role *string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	return nil, errors.New("no reviewer in this fake")
}

// capturedSessionMessageRequest is `CapturedSessionMessageRequest`.
type capturedSessionMessageRequest struct {
	SenderSessionID string
	TargetSessionID string
	Text            string
	RequestID       string
	CreatedAtMs     int64
}

// fakeToolDetailKey is the `(String, Option<String>, String)` key of
// `FakeToolDetails`: a session's tool call, or, with Child set, a native
// agent's.
type fakeToolDetailKey struct {
	Session  string
	Child    string
	Native   bool
	StableID string
}

// fakeFollowup is one `(session id, StartFollowup)` the start handler asked
// for.
type fakeFollowup struct {
	SessionID string
	Followup  store.StartFollowup
}

// fakePrompt is one `(session id, text)` passed to `prompt`.
type fakePrompt struct {
	SessionID string
	Text      string
}

// fakeTranscriptFilter is the `(roles, finished_only)` the transcript handler
// asked for.
type fakeTranscriptFilter struct {
	Roles        []core.TranscriptRole
	FinishedOnly bool
}

// fakeFilePath is the path and mode the file handler asked the backend for.
type fakeFilePath struct {
	Path string
	Mode checkpoint.FetchMode
}

// fakeFileWrite is one write the file handler passed to the backend.
type fakeFileWrite struct {
	Path      string
	Bytes     []byte
	Overwrite bool
}

// fakeEventQuery is one `events` read.
type fakeEventQuery struct {
	Filter   core.ApiEventFilter
	AfterSeq *uint64
}

// recordGate is `record_gate`: a history write announces itself on Started
// and waits for Release before it finishes. Started and Release are tokio
// `Notify` values: a notification stored with no waiter is kept for the next
// one.
type recordGate struct {
	Started chan struct{}
	Release chan struct{}
}

// newRecordGate makes a gate with both notifications empty.
func newRecordGate() *recordGate {
	return &recordGate{Started: make(chan struct{}, 1), Release: make(chan struct{}, 1)}
}

func notifyOne(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// FakeBackend is `FakeBackend`. See the file comment for how its fields read
// in Go.
type FakeBackend struct {
	SubagentBackendDefaults
	// wakeInput answers EnsureSessionAwakeForInput; nil parks nothing.
	wakeInput func(ctx context.Context, sessionID string) (func(), error)
	// controllerAnswer answers ProjectCatalog, ContainerUpgradePreview,
	// ResolveSuspendBlockers, SuspendPreflight, WriteFile, Diff, ReadFile,
	// PushBranch, ExportPatch and Bundle with failure or err, or with each
	// one's value when both are nil; nil answers as each does without it.
	controllerAnswer func(direct bool) (failure *PreflightFailureController, err error)
	// projectCatalog, when set and controllerAnswer is nil, is the view
	// ProjectCatalog answers with every time, sharing its slices as the
	// controller's catalog would if a handler wrote through them.
	projectCatalog *core.ProjectCatalogView

	// mu guards the fields a test may change while a handler reads them:
	// turnStates, transcript, childReport, events, bundleCalls, purgeCalls
	// and the lazily built defaults.
	mu sync.Mutex

	cancelledStarts           recorder[string]
	liveCheckpointPublishedAt *string
	// profileBackend makes DashboardBackend answer the shared profile
	// backend fake (profile()).
	profileBackend     bool
	profileBackendFake *profileBackend
	// dashboardBackend, when set, is the DashboardBackend instead of the
	// profile backend fake (Go-only: a test that needs the dashboard
	// operations answered).
	dashboardBackend     DashboardBackend
	bundleCalls          *async.MpscSender[BundleCall]
	purgeCalls           *async.MpscSender[PurgeCall]
	wikiRestoreRequests  recorder[client.WikiRestoreRequest]
	wikiProjectNotice    *l10n.Message
	nativeHistoryCursors recorder[*NativeAgentHistoryCursor]
	// nativeHistory is the native agent history page's items; nil is none.
	nativeHistory []*core.TranscriptItem
	loginErrors   map[string]l10n.Message
	// profileDiscoveryFailure: when set, profile discovery fails with this error.
	profileDiscoveryFailure func() error
	// recordGate: when set, a history write announces itself and waits.
	recordGate   *recordGate
	usageQueries recorder[core.SessionUsageQuery]
	usageResult  core.SessionUsageReport
	// workspaces is nil for Rust's default (one workspace, "existing").
	workspaces *fakeWorkspaces
	// turnStates are the successive answers to turn_state, newest last; the
	// final entry repeats once exhausted, so a wait loop settles rather than
	// spinning. A nil entry is `None`.
	turnStates     []*TurnState
	promptOrdinal  uint64
	promptRefusal  *core.Refusal
	prompts        recorder[fakePrompt]
	messageTitle   *string
	messageRequest recorder[capturedSessionMessageRequest]
	submissions    recorder[fakeSubmission]
	summary        *core.TurnSummary
	spawns         recorder[core.SubagentRecord]

	// followups are the follow-ups the start handler asked for.
	followups recorder[fakeFollowup]
	// Candidate sets stay distinct to model session and sub-agent scope.
	sessionModelCandidates  *accounts.SubagentCandidates
	subagentModelCandidates *accounts.SubagentCandidates
	subagentCandidateReads  atomic.Int64
	subagentConfiguration   *core.SubagentConfig
	startStatus             sessionruntime.StartStatus
	// transcript is the page the transcript handler is answered with.
	transcript        *core.TranscriptPage
	toolDetails       map[fakeToolDetailKey]core.ToolCallDetailResult
	transcriptLimits  recorder[int]
	transcriptFilters recorder[fakeTranscriptFilter]
	history           *core.TranscriptHistoryPage
	historyCursors    recorder[*core.TranscriptCursor]
	// diff is what diff answers; nil stands for a refusal, which is what an
	// export that cannot be produced looks like to a handler.
	diff        *string
	diffOptions recorder[DiffOptions]
	file        *checkpoint.FetchedPath
	filePending bool
	pushed      *PushedBranch
	bundle      *BundleExport
	// patch is what exportPatch answers; nil is a refusal.
	patch         *ExportPatch
	patchRequests recorder[string]
	// patchPending makes exportPatch wait forever, and records when its
	// context ends (Rust: when its future is dropped).
	patchPending   *atomic.Bool
	bundleRequests recorder[string]
	// bundlePending makes bundle wait forever, and records when its context
	// ends.
	bundlePending     *atomic.Bool
	installationToken *string
	// diffFails makes the diff fail outright rather than be refused.
	diffFails           bool
	bundleFails         bool
	targetAccessMissing bool
	// filePaths are the paths the file handler asked the backend for.
	filePaths                  recorder[fakeFilePath]
	fileWrites                 recorder[fakeFileWrite]
	fileWriteRoot              *string
	abortUploadAfterReadStarts bool
	events                     []core.ApiEvent
	// liveView is what the live session actor reports, when this fake has
	// one. The controller snapshot deliberately disagrees with it in the
	// tests that set this, which is the lag a configuration change has to
	// survive.
	liveView   *client.ManagedSessionView
	liveViewRx *async.WatchReceiver[client.ManagedSessionView]
	// shutdown and upgradeGate are built on first use: initShutdownLocked,
	// cancelShutdown and gate.
	shutdown       context.Context
	shutdownStop   context.CancelFunc
	upgradeGate    *core.Gate
	eventQueries   recorder[fakeEventQuery]
	handedBack     map[string]bool
	turnStateReads atomic.Int64
	startupReads   atomic.Int64
	reportReads    atomic.Int64
	waitRevision   atomic.Uint64
	// childReport is what subagentReport answers; tests change it as a
	// report lands.
	childReport *SubagentReportRecord
}

var _ SubagentBackend = (*FakeBackend)(nil)

func (b *FakeBackend) initShutdownLocked() {
	if b.shutdown == nil {
		b.shutdown, b.shutdownStop = context.WithCancel(context.Background())
	}
}

// cancelShutdown is `backend.shutdown.cancel()`.
func (b *FakeBackend) cancelShutdown() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initShutdownLocked()
	b.shutdownStop()
}

// gate is this server's own upgrade admission (`backend.upgrade_gate`), so a
// test can close it without closing the process-wide gate every other test
// shares.
func (b *FakeBackend) gate() *core.Gate {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.upgradeGate == nil {
		b.upgradeGate = core.NewGate()
	}
	return b.upgradeGate
}

// workspaceStore is the fake store's workspaces.
func (b *FakeBackend) workspaceStore() *fakeWorkspaces {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.workspaces == nil {
		b.workspaces = fakeWorkspacesDefault()
	}
	return b.workspaces
}

// profile is the profile backend fake DashboardBackend hands out; its
// recorded cancel_moves and preferred_profiles are what the tests read.
func (b *FakeBackend) profile() *profileBackend {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.profileBackendFake == nil {
		b.profileBackendFake = &profileBackend{}
	}
	return b.profileBackendFake
}

// nextTurnState is `next_turn_state`.
func (b *FakeBackend) nextTurnState() *TurnState {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.turnStates) > 1 {
		first := b.turnStates[0]
		b.turnStates = b.turnStates[1:]
		return first
	}
	if len(b.turnStates) == 1 {
		return b.turnStates[0]
	}
	return nil
}

func (b *FakeBackend) CancelStart(ctx context.Context, sessionID string) error {
	b.cancelledStarts.Add(sessionID)
	return nil
}

func (b *FakeBackend) LiveCheckpointPublishedAt(ctx context.Context, sessionID string) (*string, error) {
	return b.liveCheckpointPublishedAt, nil
}

func (b *FakeBackend) DashboardBackend() DashboardBackend {
	if b.dashboardBackend != nil {
		return b.dashboardBackend
	}
	if !b.profileBackend {
		return nil
	}
	return b.profile()
}

func (b *FakeBackend) ResolveSuspendBlockers(ctx context.Context, sessionID string, direct bool) (InnerResult[core.ResolveSuspendBlockersResponse, PreflightFailureController], error) {
	resolved := core.ResolveSuspendBlockersResponse{
		ClearedHiddenPaths: []string{"linked/file"},
		MovedWorktrees:     []core.MovedWorktreeSummary{},
		SkippedWorktrees:   []string{},
		Preflight:          core.SuspendPreflight{SessionID: sessionID},
	}
	if b.controllerAnswer == nil {
		return InnerOk[core.ResolveSuspendBlockersResponse, PreflightFailureController](resolved), nil
	}
	return fakeControllerAnswer(b.controllerAnswer, direct, resolved)
}

// fakeControllerAnswer is value, or the failure or error answer gives.
func fakeControllerAnswer[T any](answer func(direct bool) (*PreflightFailureController, error), direct bool, value T) (InnerResult[T, PreflightFailureController], error) {
	failure, err := answer(direct)
	switch {
	case err != nil:
		return InnerResult[T, PreflightFailureController]{}, err
	case failure != nil:
		return InnerErr[T](*failure), nil
	}
	return InnerOk[T, PreflightFailureController](value), nil
}

// fakeExportAnswer is an export's value or error as a request answers it
// that reads every failure itself.
func fakeExportAnswer[T any](value T, err error) (InnerResult[T, PreflightFailureController], error) {
	if err != nil {
		return InnerResult[T, PreflightFailureController]{}, err
	}
	return InnerOk[T, PreflightFailureController](value), nil
}

func (b *FakeBackend) ProjectCatalog(ctx context.Context, refresh, retry, direct bool) (InnerResult[core.ProjectCatalogView, PreflightFailureController], error) {
	if b.controllerAnswer == nil {
		if b.projectCatalog != nil {
			return InnerOk[core.ProjectCatalogView, PreflightFailureController](*b.projectCatalog), nil
		}
		return b.SubagentBackendDefaults.ProjectCatalog(ctx, refresh, retry, direct)
	}
	return fakeControllerAnswer(b.controllerAnswer, direct, core.ProjectCatalogView{})
}

func (b *FakeBackend) ContainerUpgradePreview(ctx context.Context, sessionID string, direct bool) (InnerResult[core.ContainerUpgradePreview, PreflightFailureController], error) {
	if b.controllerAnswer == nil {
		return b.SubagentBackendDefaults.ContainerUpgradePreview(ctx, sessionID, direct)
	}
	return fakeControllerAnswer(b.controllerAnswer, direct, core.ContainerUpgradePreview{SessionID: sessionID})
}

func (b *FakeBackend) NativeAgentHistory(ctx context.Context, owner, child string, before *NativeAgentHistoryCursor) (core.NativeAgentHistoryPage, error) {
	b.nativeHistoryCursors.Add(before)
	items := b.nativeHistory
	if items == nil {
		items = []*core.TranscriptItem{}
	}
	return core.NativeAgentHistoryPage{GenerationOrdinal: 7, Items: items, HasMore: true}, nil
}

func (b *FakeBackend) CreateBundle(ctx context.Context, source string, exactSources *[]string, includeProject bool, admission *core.UpgradeWork) (InnerResult[CreateBundleResponse, BundleFailure], error) {
	b.mu.Lock()
	calls := b.bundleCalls
	b.mu.Unlock()
	if admission != nil {
		defer admission.Release()
	}
	if calls == nil {
		return InnerResult[CreateBundleResponse, BundleFailure]{}, controllerUnavailable()
	}
	return captureViewerCall(ctx, *calls, func(reply *oneshotSender[InnerResult[CreateBundleResponse, BundleFailure]]) BundleCall {
		return BundleCall{Source: source, Reply: reply}
	})
}

func (b *FakeBackend) PurgeUntracked(ctx context.Context, request PurgeUntrackedRequest) (InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure], error) {
	b.mu.Lock()
	calls := b.purgeCalls
	b.mu.Unlock()
	unavailable := func() error { return ApiFailureUnavailable("the controller is unavailable") }
	if calls == nil {
		return InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure]{}, unavailable()
	}
	result, err := captureViewerCall(ctx, *calls, func(reply *oneshotSender[InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure]]) PurgeCall {
		return PurgeCall{Request: request, Reply: reply}
	})
	if err != nil {
		return InnerResult[PurgeUntrackedResponse, PurgeUntrackedFailure]{}, unavailable()
	}
	return result, nil
}

func (b *FakeBackend) WikiRestore(ctx context.Context, request client.WikiRestoreRequest) (*client.RegisteredSession, error) {
	_, state := sampleConfigState()
	b.wikiRestoreRequests.Add(request)
	session, ok := state.Sessions.Get("session-1")
	if !ok {
		return nil, errors.New("the sample state has no session-1")
	}
	return &client.RegisteredSession{
		Session:            session,
		ProjectNoticeWords: b.wikiProjectNotice,
		RememberedContainerSize: &wiretypes.DaemonPair[string, core.HostContainerSize]{
			First:  "host-1",
			Second: core.HostContainerSize{Cpus: 4, MemoryBytes: 8192},
		},
	}, nil
}

func (b *FakeBackend) SessionWorkingContext(ctx context.Context, sessionID string) (*client.SessionWorkingContext, error) {
	if sessionID != "session-1" {
		return nil, nil
	}
	return &client.SessionWorkingContext{Cwd: "/remote/project", Branch: "detached HEAD"}, nil
}

func (b *FakeBackend) SessionGitStatus(ctx context.Context, sessionID string) (*core.SessionGitStatus, error) {
	if sessionID != "session-1" {
		return nil, nil
	}
	return &core.SessionGitStatus{Checkout: "/remote/project", Branch: "detached HEAD"}, nil
}

func (b *FakeBackend) ToolCallDetail(ctx context.Context, sessionID, stableID string) (core.ToolCallDetailResult, error) {
	return b.toolDetails[fakeToolDetailKey{Session: sessionID, StableID: stableID}], nil
}

func (b *FakeBackend) NativeAgentToolCallDetail(ctx context.Context, owner, child, stableID string) (core.ToolCallDetailResult, error) {
	return b.toolDetails[fakeToolDetailKey{Session: owner, Child: child, Native: true, StableID: stableID}], nil
}

func (b *FakeBackend) ProfileLoginErrors() (map[string]l10n.Message, error) {
	if b.loginErrors == nil {
		return map[string]l10n.Message{}, nil
	}
	return b.loginErrors, nil
}

func (b *FakeBackend) UsageReport(ctx context.Context, query core.SessionUsageQuery) (core.SessionUsageReport, error) {
	b.usageQueries.Add(query)
	return b.usageResult, nil
}

func (b *FakeBackend) SubagentConfig(ctx context.Context) (core.SubagentConfig, error) {
	if b.subagentConfiguration != nil {
		return *b.subagentConfiguration, nil
	}
	return core.SubagentConfig{
		Straightforward: []core.SubagentChoice{{Model: "kimi-code/k3"}},
		Subtle:          []core.SubagentChoice{{Model: "kimi-code/k3"}},
	}, nil
}

func (b *FakeBackend) GithubToken(ctx context.Context, owner *string, repositories [][2]string) (string, error) {
	if b.installationToken == nil {
		return "", errors.New("GitHub App credentials are not configured; set [github.app] in config.toml")
	}
	return *b.installationToken, nil
}

func (b *FakeBackend) WaitRevision(sessionID string) (*uint64, error) {
	revision := b.waitRevision.Load()
	return &revision, nil
}

func (b *FakeBackend) TranscriptHistory(ctx context.Context, sessionID string, before *core.TranscriptCursor) (core.TranscriptHistoryPage, error) {
	b.historyCursors.Add(before)
	if b.history == nil {
		return core.TranscriptHistoryPage{}, errors.New("history unavailable")
	}
	return *b.history, nil
}

func (b *FakeBackend) Events(ctx context.Context, filter core.ApiEventFilter, afterSeq *uint64) (core.ApiEventPage, error) {
	b.eventQueries.Add(fakeEventQuery{Filter: filter, AfterSeq: afterSeq})
	b.mu.Lock()
	events := append([]core.ApiEvent(nil), b.events...)
	b.mu.Unlock()
	var latestSeq uint64
	if len(events) > 0 {
		latestSeq = events[len(events)-1].Seq
	}
	cursor := latestSeq
	if afterSeq != nil {
		cursor = *afterSeq
	}
	page := []core.ApiEvent{}
	for _, event := range events {
		if event.Seq > cursor && (filter.SessionID == nil || *filter.SessionID == event.SessionID) {
			page = append(page, event)
			if len(page) == 200 {
				break
			}
		}
	}
	next := max(latestSeq, cursor)
	if len(page) > 0 {
		next = page[len(page)-1].Seq
	}
	return core.ApiEventPage{NextAfterSeq: next, LatestSeq: latestSeq, Events: page}, nil
}

func (b *FakeBackend) ProfileConfig(ctx context.Context, profile string, model *string, refresh bool) (core.ProfileConfig, error) {
	if b.profileDiscoveryFailure != nil {
		return core.ProfileConfig{}, b.profileDiscoveryFailure()
	}
	k3 := "kimi-code/k3"
	return core.ProfileConfig{
		Model:      &k3,
		Models:     []core.SessionConfigChoice{{Value: "kimi-code/k3", Name: "K3"}},
		Efforts:    []core.SessionConfigChoice{{Value: "high", Name: "High"}},
		ObservedAt: 1,
	}, nil
}

func (b *FakeBackend) UnrestrictedProfileConfig(ctx context.Context, profile string) (core.ProfileConfig, error) {
	return DefaultUnrestrictedProfileConfig(ctx, b, profile)
}

func (b *FakeBackend) ReviewerCandidatesForModel(ctx context.Context, host CandidateHost, model string, tried []string, choice *core.SubagentChoice) (accounts.SubagentCandidates, error) {
	return DefaultReviewerCandidatesForModel(ctx, host, b, model, tried, choice)
}

func (b *FakeBackend) ReviewerAutoconfigureCandidates(ctx context.Context, host CandidateHost) (accounts.SubagentCandidates, error) {
	return DefaultReviewerAutoconfigureCandidates(ctx, host, b)
}

func (b *FakeBackend) ReviewerReadyCandidates(ctx context.Context, host CandidateHost, model string, harness *core.HarnessKind) (accounts.SubagentCandidates, error) {
	return DefaultReviewerReadyCandidates(ctx, host, b, model, harness)
}

func (b *FakeBackend) ReadContextFile(ctx context.Context, sessionID, path string) ([]byte, error) {
	return DefaultReadContextFile(ctx, b, sessionID, path)
}

func (b *FakeBackend) SetConfig(ctx context.Context, sessionID, key, value string) error {
	return DefaultSetConfig(ctx, b, sessionID, key, value)
}

func (b *FakeBackend) PromptWithID(ctx context.Context, sessionID, text string, commandID *string) (uint64, error) {
	return DefaultPromptWithID(ctx, b, sessionID, text, commandID)
}

func (b *FakeBackend) SubmitHumanPromptWithID(ctx context.Context, sessionID, text string, commandID *string) (uint64, error) {
	return DefaultSubmitHumanPromptWithID(ctx, b, sessionID, text, commandID)
}

// SubagentCandidates is the parent's own profile, offering what ProfileConfig
// reports.
func (b *FakeBackend) SubagentCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	b.subagentCandidateReads.Add(1)
	if b.subagentModelCandidates != nil {
		return *b.subagentModelCandidates, nil
	}
	parentProfile := "codex-1"
	choices, err := b.ProfileConfig(ctx, parentProfile, nil, false)
	if err != nil {
		return accounts.SubagentCandidates{}, err
	}
	return accounts.SubagentCandidates{
		Offered: []accounts.SubagentCandidate{{
			ProfileID:         parentProfile,
			Harness:           core.HarnessKindCodex,
			Choices:           choices,
			Quota:             accounts.CandidateQuota{Kind: accounts.CandidateQuotaUnknown},
			MayConsumeCredits: false,
		}},
		Unavailable: []accounts.UnavailableProfile{},
	}, nil
}

func (b *FakeBackend) SessionProfileCandidates(ctx context.Context, host CandidateHost, filter SessionProfileFilter) (accounts.SubagentCandidates, error) {
	if b.sessionModelCandidates == nil {
		return accounts.SubagentCandidates{}, errors.New("session profile candidates are unavailable")
	}
	return *b.sessionModelCandidates, nil
}

func (b *FakeBackend) SessionHandle(ctx context.Context, sessionID string) (*client.SessionHandle, error) {
	if b.liveViewRx != nil {
		handle := client.NewSessionHandle(&fakeSession{
			sessionID:   sessionID,
			view:        b.liveViewRx.Borrow(),
			liveRx:      b.liveViewRx.Clone(),
			submissions: &b.submissions,
		})
		return &handle, nil
	}
	if b.liveView == nil {
		return nil, nil
	}
	handle := client.NewSessionHandle(&fakeSession{sessionID: sessionID, view: *b.liveView, submissions: &b.submissions})
	return &handle, nil
}

func (b *FakeBackend) Prompt(ctx context.Context, sessionID, text string) (uint64, error) {
	b.prompts.Add(fakePrompt{SessionID: sessionID, Text: text})
	if b.promptRefusal != nil {
		return 0, *b.promptRefusal
	}
	return b.promptOrdinal, nil
}

func (b *FakeBackend) RecordUserPrompt(ctx context.Context, sessionID, commandID, text string) {
	if gate := b.recordGate; gate != nil {
		notifyOne(gate.Started)
		select {
		case <-gate.Release:
		case <-ctx.Done():
		}
	}
}

func (b *FakeBackend) ResolveMessageTarget(ctx context.Context, requestedID string) (string, error) {
	return requestedID, nil
}

func (b *FakeBackend) DeliverMessage(ctx context.Context, senderSessionID, targetSessionID, text, requestID string, createdAtMs int64) (SessionMessageResponse, error) {
	b.messageRequest.Add(capturedSessionMessageRequest{
		SenderSessionID: senderSessionID,
		TargetSessionID: targetSessionID,
		Text:            text,
		RequestID:       requestID,
		CreatedAtMs:     createdAtMs,
	})
	return SessionMessageResponse{SessionID: targetSessionID, Via: "mailbox", SessionTitle: b.messageTitle}, nil
}

func (b *FakeBackend) TurnState(ctx context.Context, sessionID string) (*TurnState, error) {
	b.turnStateReads.Add(1)
	return b.nextTurnState(), nil
}

func (b *FakeBackend) SubagentReport(ctx context.Context, sessionID string) (*SubagentReportRecord, error) {
	b.reportReads.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.childReport == nil {
		return nil, nil
	}
	report := *b.childReport
	return &report, nil
}

func (b *FakeBackend) SubagentHandedBack(ctx context.Context, childSessionID string) (bool, error) {
	return b.handedBack[childSessionID], nil
}

func (b *FakeBackend) TurnSummary(ctx context.Context, sessionID string, turn sessionruntime.TurnSpan) (core.TurnSummary, error) {
	if b.summary == nil {
		return core.TurnSummary{}, errors.New("this fake has no turn summary")
	}
	return *b.summary, nil
}

func (b *FakeBackend) ReplaySubagent(ctx context.Context, parentSessionID string, kind core.SubagentKind, requestKey string) (*core.SubagentRecord, error) {
	for _, child := range b.spawns.All() {
		if child.ParentSessionID == parentSessionID && child.Kind == kind && child.RequestKey == requestKey {
			return &child, nil
		}
	}
	return nil, nil
}

func (b *FakeBackend) StartSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	child := core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ResumeWithParent: false,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		ChildSessionID:   spawnedChild,
		ParentSessionID:  request.ParentSessionID,
		TaskName:         request.TaskName,
		ProfileID:        request.ProfileID,
		Model:            request.Model,
		Effort:           request.Effort,
		WorkingDirectory: request.WorkingDirectory,
		InitialPrompt:    request.InitialPrompt,
		RequestKey:       request.RequestKey,
		CreatedAt:        "2026-09-18T00:00:00Z",
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     false,
		Orchestrator:     false,
	}
	b.spawns.Add(child)
	return child, nil
}

func (b *FakeBackend) StartFollowup(ctx context.Context, sessionID string, followup store.StartFollowup) error {
	b.followups.Add(fakeFollowup{SessionID: sessionID, Followup: followup})
	return nil
}

func (b *FakeBackend) StartStatus(ctx context.Context, sessionID string) (sessionruntime.StartStatus, error) {
	b.startupReads.Add(1)
	return b.startStatus, nil
}

func (b *FakeBackend) Transcript(ctx context.Context, sessionID string, afterSeq uint64, limit int, roles []core.TranscriptRole, finishedOnly bool) (*core.TranscriptPage, error) {
	b.transcriptLimits.Add(limit)
	b.transcriptFilters.Add(fakeTranscriptFilter{Roles: roles, FinishedOnly: finishedOnly})
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.transcript == nil {
		return nil, nil
	}
	page := *b.transcript
	return &page, nil
}

func (b *FakeBackend) Diff(ctx context.Context, sessionID string, options DiffOptions, direct bool) (InnerResult[string, PreflightFailureController], error) {
	if b.controllerAnswer != nil {
		return fakeControllerAnswer(b.controllerAnswer, direct, "")
	}
	return fakeExportAnswer(b.answerDiff(options))
}

func (b *FakeBackend) answerDiff(options DiffOptions) (string, error) {
	b.diffOptions.Add(options)
	if b.diffFails {
		return "", ExportErrorFailed{Err: errors.New("git exploded")}
	}
	if b.diff == nil {
		return "", core.RefusalPrecondition("this session has no live target")
	}
	return *b.diff, nil
}

func (b *FakeBackend) ReadFile(ctx context.Context, sessionID, path string, mode checkpoint.FetchMode, direct bool) (InnerResult[checkpoint.FetchedPath, PreflightFailureController], error) {
	if b.controllerAnswer != nil {
		return fakeControllerAnswer(b.controllerAnswer, direct, checkpoint.FetchedPath{})
	}
	return fakeExportAnswer(b.answerReadFile(ctx, sessionID, path, mode))
}

func (b *FakeBackend) answerReadFile(ctx context.Context, sessionID, path string, mode checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
	b.filePaths.Add(fakeFilePath{Path: path, Mode: mode})
	if b.filePending {
		<-ctx.Done()
		return checkpoint.FetchedPath{}, ctx.Err()
	}
	if b.file == nil {
		return checkpoint.FetchedPath{}, core.RefusalPreconditionf("session %s has no live target; resume it first", sessionID)
	}
	// Every read answers its own copy of the payload, as the daemon's backend
	// does: the handler owns what it is given and closes it when the response
	// ends. (A Rust FetchedPath is a clone of one shared file, which closes
	// when its last clone drops.)
	return copyFetchedPath(b.file)
}

// copyFetchedPath is an independent FetchedPath over a copy of the payload.
func copyFetchedPath(source *checkpoint.FetchedPath) (checkpoint.FetchedPath, error) {
	file, err := os.CreateTemp("", "fetched-payload-")
	if err != nil {
		return checkpoint.FetchedPath{}, err
	}
	// `tempfile::tempfile()`: nothing is left behind once the file closes.
	_ = os.Remove(file.Name())
	copied, err := checkpoint.FetchedPathFromReader(source.Kind, source.Path, source.Reader(), file)
	if err != nil {
		return checkpoint.FetchedPath{}, err
	}
	copied.SourceOS = source.SourceOS
	return *copied, nil
}

func (b *FakeBackend) WriteFile(ctx context.Context, sessionID, path string, body UploadBody, expectedLen *uint64, overwrite, direct bool) (InnerResult[uint64, PreflightFailureController], error) {
	if b.controllerAnswer != nil {
		return fakeControllerAnswer(b.controllerAnswer, direct, uint64(0))
	}
	return fakeExportAnswer(b.writeFile(path, body, expectedLen, overwrite))
}

func (b *FakeBackend) writeFile(path string, body UploadBody, expectedLen *uint64, overwrite bool) (uint64, error) {
	reader, abort := body.IntoParts()
	if b.abortUploadAfterReadStarts {
		buf := make([]byte, 64)
		first, err := reader.Read(buf)
		if first == 0 {
			return 0, fmt.Errorf("expected initial chunk before blocking: %v", err)
		}
		// The second read blocks in the upload channel's reader until abort()
		// fires.
		second := make(chan error, 1)
		go func() {
			_, err := reader.Read(buf)
			second <- err
		}()
		abort()
		// Rust's `expect_err` and `assert_eq!` panic and fail the test.
		err = <-second
		if err == nil {
			panic("abort must unblock reader with an error")
		}
		if !errors.Is(err, errUploadInterrupted) {
			panic(fmt.Sprintf("abort must interrupt the reader (ErrorKind::Interrupted), got %v", err))
		}
		return 0, ExportErrorFailed{Err: errors.New("simulated workspace barrier failure")}
	}
	if b.fileWriteRoot != nil {
		written, err := checkpoint.WriteSessionFileFromReader(*b.fileWriteRoot, path, reader, expectedLen, overwrite)
		var refused checkpoint.SessionExportErrorRefused
		var failed checkpoint.SessionExportErrorFailed
		switch {
		case err == nil:
			return written, nil
		case errors.As(err, &refused):
			return 0, core.RefusalPreconditionMsg(refused.Words)
		case errors.As(err, &failed):
			return 0, ExportErrorFailed{Err: failed.Err}
		}
		return 0, ExportErrorFailed{Err: err}
	}
	content, err := io.ReadAll(reader)
	if err != nil {
		return 0, ExportErrorFailed{Err: err}
	}
	b.fileWrites.Add(fakeFileWrite{Path: path, Bytes: content, Overwrite: overwrite})
	return uint64(len(content)), nil
}

func (b *FakeBackend) PushBranch(ctx context.Context, sessionID, branch string, direct bool) (InnerResult[PushedBranch, PreflightFailureController], error) {
	if b.controllerAnswer != nil {
		return fakeControllerAnswer(b.controllerAnswer, direct, PushedBranch{})
	}
	return fakeExportAnswer(b.answerPushBranch(branch))
}

func (b *FakeBackend) answerPushBranch(branch string) (PushedBranch, error) {
	if b.targetAccessMissing {
		return PushedBranch{}, missingTargetAccessError()
	}
	if b.pushed == nil {
		return PushedBranch{}, core.RefusalPrecondition("this session is running a turn")
	}
	pushed := *b.pushed
	pushed.Branch = branch
	return pushed, nil
}

func (b *FakeBackend) ListWorkspaces(ctx context.Context) ([]core.WorkspaceRecord, error) {
	return b.workspaceStore().All(), nil
}

func (b *FakeBackend) Workspace(ctx context.Context, id string) (*core.WorkspaceRecord, error) {
	for _, workspace := range b.workspaceStore().All() {
		if workspace.ID == id {
			found := workspace
			return &found, nil
		}
	}
	return nil, nil
}

func (b *FakeBackend) CreateWorkspace(ctx context.Context, name string) (core.WorkspaceRecord, error) {
	workspaces := b.workspaceStore()
	workspaces.mu.Lock()
	defer workspaces.mu.Unlock()
	for _, workspace := range workspaces.records {
		if asciiEqualFold(workspace.Name, name) {
			return workspace, nil
		}
	}
	created := fakeWorkspaceRecord(name)
	workspaces.records = append(workspaces.records, created)
	return created, nil
}

// asciiEqualFold is Rust's `eq_ignore_ascii_case`.
func asciiEqualFold(a, b string) bool {
	return len(a) == len(b) && asciiLower(a) == asciiLower(b)
}

func asciiLower(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, text)
}

func (b *FakeBackend) ExportPatch(ctx context.Context, sessionID string, direct bool) (InnerResult[ExportPatch, PreflightFailureController], error) {
	if b.controllerAnswer != nil {
		return fakeControllerAnswer(b.controllerAnswer, direct, ExportPatch{})
	}
	return fakeExportAnswer(b.answerExportPatch(ctx, sessionID))
}

func (b *FakeBackend) answerExportPatch(ctx context.Context, sessionID string) (ExportPatch, error) {
	b.patchRequests.Add(sessionID)
	if b.patchPending != nil {
		<-ctx.Done()
		b.patchPending.Store(true)
		return ExportPatch{}, ctx.Err()
	}
	if b.patch == nil {
		return ExportPatch{}, core.RefusalPrecondition("this session has no checkpoint")
	}
	return *b.patch, nil
}

func (b *FakeBackend) Bundle(ctx context.Context, sessionID string, direct bool) (InnerResult[BundleExport, PreflightFailureController], error) {
	if b.controllerAnswer != nil {
		return fakeControllerAnswer(b.controllerAnswer, direct, BundleExport{})
	}
	return fakeExportAnswer(b.answerBundle(ctx, sessionID))
}

func (b *FakeBackend) answerBundle(ctx context.Context, sessionID string) (BundleExport, error) {
	b.bundleRequests.Add(sessionID)
	if b.bundlePending != nil {
		<-ctx.Done()
		b.bundlePending.Store(true)
		return BundleExport{}, ctx.Err()
	}
	if b.targetAccessMissing {
		return BundleExport{}, missingTargetAccessError()
	}
	if b.bundleFails {
		return BundleExport{}, ExportErrorFailed{Err: errors.New("checkpoint storage failed")}
	}
	if b.bundle == nil {
		return BundleExport{}, core.RefusalPrecondition("no commits beyond the session base")
	}
	return *b.bundle, nil
}

// missingTargetAccessError is `missing_target_access_error`: the failure
// resolving an export target for a session whose target cannot be reached.
func missingTargetAccessError() error {
	record := store.CheckpointTestSession("session-1")
	config := core.DefaultConfig()
	_, err := record.TargetRuntimeSettings(&config)
	if err == nil {
		panic("the checkpoint test session unexpectedly resolved its target runtime")
	}
	return ExportErrorFailed{Err: fmt.Errorf("resolve export target: %w", err)}
}

// liveView is `live_view`: the choices a running session offers, as a live
// view the fake reports.
func liveView(t testing.TB, model string, efforts []string) client.ManagedSessionView {
	t.Helper()
	materialized := core.MaterializedSessionEmpty("session-1")
	relaySnapshot := core.NewRelaySnapshot("session-1")
	operational := relaySnapshot.OperationalState()
	options := []any{
		map[string]any{
			"id": "model", "name": "Model", "category": "model", "type": "select",
			"currentValue": model,
			"options": []any{
				map[string]any{"value": "slow", "name": "Slow"},
				map[string]any{"value": "flash", "name": "Flash"},
			},
		},
	}
	effortOptions := make([]any, len(efforts))
	for i, value := range efforts {
		effortOptions[i] = map[string]any{"value": value, "name": value}
	}
	options = append(options, map[string]any{
		"id": "thinking", "name": "Effort", "category": "thought_level", "type": "select",
		"currentValue": efforts[0],
		"options":      effortOptions,
	})
	encoded, err := core.SerdeJSON(options)
	if err != nil {
		t.Fatal(err)
	}
	var configOptions []acpschema.SessionConfigOption
	if err := json.Unmarshal(encoded, &configOptions); err != nil {
		t.Fatalf("the fixture describes selects the schema accepts: %v", err)
	}
	operational.ConfigOptions = configOptions
	return client.ManagedSessionView{
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(operational),
		},
		Connected:            true,
		ConnectionGeneration: 1,
	}
}

// absentPreferencesPath is `absent_preferences_path`: a path that cannot hold
// fast-start preferences, so a test that does not name one never reads the
// developer's real `go.json`. The directory does not exist, which is the
// ordinary "nothing saved yet" case.
func absentPreferencesPath(t testing.TB) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "mjolnir-api-options-absent", "go.json")
}

// apiOptionsWithClientState is `api_options_with_client_state`: the server
// options around the backend, a snapshot adjusted by adjust, and the channels
// the backend's bundle and purge calls arrive on (server.bundles,
// server.purges).
func apiOptionsWithClientState(
	t *testing.T,
	backend *FakeBackend,
	adjust func(*ViewerSnapshot),
	preferencesPath string,
	workerCheck WorkerSourceCheck,
) *testServer {
	t.Helper()
	// The sample record carries a recorded error. It is left in place: a
	// session-scoped error must not answer a wait about one turn, so every
	// wait test below runs against a session that is carrying one.
	snapshot := sampleSnapshot()
	// The fake viewer represents an attached idle worker unless overridden.
	idle := core.DefaultActivityState()
	firstSession(&snapshot).ActivityState = &idle
	if adjust != nil {
		adjust(&snapshot)
	}
	server := newTestServer(t, snapshot)
	options := &server.options
	backend.mu.Lock()
	backend.initShutdownLocked()
	options.Shutdown = backend.shutdown
	options.ShutdownCancel = backend.shutdownStop
	backend.mu.Unlock()
	options.upgradeGate = backend.gate()
	bundleCalls, bundles := async.NewMpsc[BundleCall](8)
	purgeCalls, purges := async.NewMpsc[PurgeCall](8)
	backend.mu.Lock()
	backend.bundleCalls = &bundleCalls
	backend.purgeCalls = &purgeCalls
	backend.mu.Unlock()
	options.SetSubagentBackend(backend)
	options.SetPreferencesPath(preferencesPath)
	if workerCheck != nil {
		options.SetWorkerSourceCheck(workerCheck)
	}
	server.bundles, server.purges = bundles, purges
	return server
}

// firstSession is Rust's `snapshot.sessions[0]`: the first session in id
// order.
func firstSession(snapshot *ViewerSnapshot) *ViewerSession {
	if first := snapshot.Sessions.Rows.FirstValueMut(); first != nil {
		return first
	}
	panic("the snapshot holds no session")
}

// apiAppWithClientState is `api_app_with_client_state`: the router and the
// server around the backend.
func apiAppWithClientState(
	t *testing.T,
	backend *FakeBackend,
	adjust func(*ViewerSnapshot),
	preferencesPath string,
	workerCheck WorkerSourceCheck,
) (http.Handler, *testServer) {
	t.Helper()
	server := apiOptionsWithClientState(t, backend, adjust, preferencesPath, workerCheck)
	return serve(server.options), server
}

// apiAppWithWorkerCheck is `api_app_with_worker_check`.
func apiAppWithWorkerCheck(
	t *testing.T,
	backend *FakeBackend,
	adjust func(*ViewerSnapshot),
	preferencesPath string,
	workerCheck WorkerSourceCheck,
) (http.Handler, *testServer) {
	t.Helper()
	return apiAppWithClientState(t, backend, adjust, preferencesPath, workerCheck)
}

// apiAppWithPreferences is `api_app_with_preferences`.
func apiAppWithPreferences(
	t *testing.T,
	backend *FakeBackend,
	adjust func(*ViewerSnapshot),
	preferencesPath string,
) (http.Handler, *testServer) {
	t.Helper()
	return apiAppWithWorkerCheck(t, backend, adjust, preferencesPath, nil)
}

// apiApp is `api_app`: the router around the backend, and the server whose
// actions, snapshot sender, bundles and purges the test reads and drives.
func apiApp(t *testing.T, backend *FakeBackend, adjust func(*ViewerSnapshot)) (http.Handler, *testServer) {
	t.Helper()
	return apiAppWithPreferences(t, backend, adjust, absentPreferencesPath(t))
}

func (b *FakeBackend) SuspendPreflight(ctx context.Context, sessionID string, dryRun, withoutCheckpoint, historyOnly, direct bool) (InnerResult[core.SuspendPreflight, PreflightFailureController], error) {
	if b.controllerAnswer == nil {
		return b.SubagentBackendDefaults.SuspendPreflight(ctx, sessionID, dryRun, withoutCheckpoint, historyOnly, direct)
	}
	return fakeControllerAnswer(b.controllerAnswer, direct, core.SuspendPreflight{SessionID: sessionID})
}

func (b *FakeBackend) EnsureSessionAwakeForInput(ctx context.Context, sessionID string) (func(), error) {
	if b.wakeInput == nil {
		return b.SubagentBackendDefaults.EnsureSessionAwakeForInput(ctx, sessionID)
	}
	return b.wakeInput(ctx, sessionID)
}
