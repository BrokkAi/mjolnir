// Port of mj-cli/src/dashboard.rs.
//
// The interactive session dashboard.
//
// One loop owns the terminal. It waits on every background feed at once,
// then batches whatever queued behind the message that woke it, so a burst
// of updates costs one draw. Nothing in this loop blocks: filesystem,
// database, process, and network work all run as the tasks in
// dashboard_io.go and pollers.go, and answer over channels.
//
// dashboardContext holds everything the loop owns, which is what lets the
// wait, the drains, and the action handling in dashboard_actions.go be
// separate functions over the same state.
//
// Terminal input is Bubble Tea's: crossterm's Event becomes a tea.Msg
// (tea.KeyPressMsg, tea.MouseMsg, tea.PasteMsg, tea.WindowSizeMsg, ...),
// read by the terminal guard and delivered over terminalEvents. Rust's
// tokio watch receivers are *core.Watch, unbounded senders
// *core.Unbounded, bounded ones Go channels, CancellationToken a
// context.Context with its CancelFunc, and DropGuard a CancelFunc called on
// release.

package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemon"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// dashboardClockTick is the redraw cadence for displays that move with the
// wall clock: turn timers, countdowns, and elapsed times.
const dashboardClockTick = time.Second

// startupSessionWait is how long the surface waits for stored session
// summaries before it opens a conversation anyway. The summaries decide
// which session has the newest activity; a stalled read must not leave the
// screen without a conversation.
const startupSessionWait = 2 * time.Second

// startupSession is whether the surface still gets to choose which
// conversation it opens on.
//
// It waits for the stored summaries, because those carry the activity times
// the choice compares — but only for startupSessionWait, and only until the
// user makes the choice themselves.
type startupSession struct {
	// pendingSummaries are live sessions whose stored summary has not come
	// back yet.
	pendingSummaries map[string]struct{}
	// openPending is false once the choice has been made, or taken away.
	openPending bool
	deadline    time.Time
}

// idleStartupSession has nothing to choose: the workspace has no live
// session, or one is already open.
func idleStartupSession() startupSession {
	return startupSession{pendingSummaries: map[string]struct{}{}, deadline: time.Now()}
}

func beginStartupSession(sessionIDs []string, now time.Time) startupSession {
	pending := make(map[string]struct{}, len(sessionIDs))
	for _, id := range sessionIDs {
		pending[id] = struct{}{}
	}
	return startupSession{
		pendingSummaries: pending,
		openPending:      len(pending) > 0,
		deadline:         now.Add(startupSessionWait),
	}
}

// summaryArrived: one session has answered, whether its summary loaded or
// failed.
func (s *startupSession) summaryArrived(sessionID string) {
	delete(s.pendingSummaries, sessionID)
}

// cancel: the user acted, so the choice is theirs now.
func (s *startupSession) cancel() { s.openPending = false }

// pickPending reports whether the pick is still to come. While it is,
// nothing else may open a conversation on the surface's behalf.
func (s *startupSession) pickPending() bool { return s.openPending }

// ready reports whether the pick should run now. Answering true once
// retires the choice, so a later tick cannot open a second conversation.
func (s *startupSession) ready(now time.Time) bool {
	if !s.openPending {
		return false
	}
	if len(s.pendingSummaries) > 0 && now.Before(s.deadline) {
		return false
	}
	s.openPending = false
	return true
}

// startupSessionChoice is the live session the surface should open on: the
// one with the newest recorded activity.
//
// Ties break by newest creation time and then by the larger session id, so
// the choice is the same on every run. When no summary carried an activity
// time — none is stored yet, or every read failed — every session ranks
// equal on the first key and creation time decides, which is the intended
// fallback rather than an accident.
func startupSessionChoice(workspaceID *string, sessions []*core.SessionRecord, activityAtMs func(string) (uint64, bool)) *string {
	// Rust's `.unwrap_or(0)`: a session with no recorded activity ranks 0.
	activity := func(id string) uint64 {
		if at, ok := activityAtMs(id); ok {
			return at
		}
		return 0
	}
	var best *core.SessionRecord
	for _, session := range sessions {
		if workspaceID == nil || session.WorkspaceID != *workspaceID ||
			!session.State.IsActive() ||
			// A failed target has no worker: opening it is a decision for
			// the person, not a place to start.
			session.State == core.SessionStateError {
			continue
		}
		if best == nil {
			best = session
			continue
		}
		order := cmp.Compare(activity(session.ID), activity(best.ID))
		if order == 0 {
			// compare_by_creation orders oldest first, so the newer of the
			// two is the greater under max_by.
			order = session.CompareByCreation(best)
		}
		if order == 0 {
			order = cmp.Compare(session.ID, best.ID)
		}
		// Rust's max_by keeps the later of equal elements.
		if order >= 0 {
			best = session
		}
	}
	if best == nil {
		return nil
	}
	id := best.ID
	return &id
}

// animationTick is the fastest activity animation; individual styles
// advance from monotonic time.
const animationTick = time.Duration(chat.SpinnerRedrawIntervalMs) * time.Millisecond

// selectionAutoscrollTick is the scroll cadence while a drag is held past a
// scrollable surface's edge.
const selectionAutoscrollTick = 80 * time.Millisecond

const quotaRefreshNotice = "Refreshing targets and quotas…"
const quotaRefreshedNotice = "Targets and quotas refreshed."

// dashboardExit is how a dashboard run ended.
type dashboardExit interface{ isDashboardExit() }

type dashboardExitNormal struct{}

type dashboardExitDetached struct{ sessions detachedSessions }

type dashboardExitInterrupted struct{}

// dashboardExitRestart hands the terminal to an upgraded executable.
type dashboardExitRestart struct {
	target UpgradeTarget
	resume *upgradeResume
}

func (dashboardExitNormal) isDashboardExit()      {}
func (dashboardExitDetached) isDashboardExit()    {}
func (dashboardExitInterrupted) isDashboardExit() {}
func (dashboardExitRestart) isDashboardExit()     {}

// detachedSessions is what a detaching terminal knows about the sessions it
// leaves running.
type detachedSessions interface{ isDetachedSessions() }

type detachedSessionsKnown struct{ count int }

type detachedSessionsDaemonNotRunning struct{}

type detachedSessionsUnknown struct{}

func (detachedSessionsKnown) isDetachedSessions()            {}
func (detachedSessionsDaemonNotRunning) isDetachedSessions() {}
func (detachedSessionsUnknown) isDetachedSessions()          {}

// Rust re-exports mj_client::operations::CriticalOperationTracker here; Go
// callers use client.CriticalOperationTracker.

// shutdownWaitNotice names what a quit is still waiting for; nil when
// nothing.
func shutdownWaitNotice(blockers []string) *string {
	var notice string
	switch len(blockers) {
	case 0:
		return nil
	case 1:
		notice = fmt.Sprintf("Waiting for %s to complete before exiting", blockers[0])
	default:
		notice = fmt.Sprintf("Waiting for %d operations to complete before exiting", len(blockers))
	}
	return &notice
}

// quitTimings is when each step of the last dashboard exit began. The
// dashboard records its steps; `main` adds the runtime shutdown and logs
// them all in one line just before the process exits, so a slow quit names
// the step that waited.
type quitTimings struct {
	// requestedAt is nil when the loop ended without a quit request.
	requestedAt              *time.Time
	loopEndedAt              time.Time
	autoAfkStartedAt         time.Time
	autoAfkFinishedAt        time.Time
	savesStartedAt           time.Time
	savesFinishedAt          time.Time
	sessionManagerStartedAt  time.Time
	sessionManagerFinishedAt time.Time
	dashboardDropStartedAt   time.Time
	dashboardDropFinishedAt  time.Time
	returnedAt               time.Time
	attachmentShutdown       time.Duration
	detachConnect            time.Duration
	detachRequest            time.Duration
}

// lastQuitTimings is Rust's QUIT_TIMINGS static.
var lastQuitTimings struct {
	mu      sync.Mutex
	timings *quitTimings
}

// logQuitTimings logs the last dashboard exit's steps.
// runtimeShutdownStarted is when `main` began shutting the runtime down,
// which ends the teardown step.
func logQuitTimings(runtimeShutdownStarted time.Time) {
	lastQuitTimings.mu.Lock()
	timings := lastQuitTimings.timings
	lastQuitTimings.timings = nil
	lastQuitTimings.mu.Unlock()
	if timings == nil {
		return
	}
	// saturating_duration_since: a step that ended before it began is zero.
	ms := func(from, to time.Time) int64 { return max(to.Sub(from), 0).Milliseconds() }
	exitedAt := time.Now()
	startedAt := timings.loopEndedAt
	if timings.requestedAt != nil {
		startedAt = *timings.requestedAt
	}
	cleanupStarted := timings.savesStartedAt
	if timings.sessionManagerStartedAt.Before(cleanupStarted) {
		cleanupStarted = timings.sessionManagerStartedAt
	}
	cleanupFinished := timings.savesFinishedAt
	if timings.sessionManagerFinishedAt.After(cleanupFinished) {
		cleanupFinished = timings.sessionManagerFinishedAt
	}
	slog.Info("the dashboard exited",
		"total_ms", ms(startedAt, exitedAt),
		"pending_writes_ms", ms(startedAt, timings.loopEndedAt),
		"detach_count_ms", ms(timings.loopEndedAt, timings.autoAfkStartedAt),
		"auto_afk_ms", ms(timings.autoAfkStartedAt, timings.autoAfkFinishedAt),
		"terminal_restore_ms", ms(timings.autoAfkFinishedAt, timings.savesStartedAt),
		"final_saves_ms", ms(timings.savesStartedAt, timings.savesFinishedAt),
		"session_manager_ms", ms(timings.sessionManagerStartedAt, timings.sessionManagerFinishedAt),
		"cleanup_ms", ms(cleanupStarted, cleanupFinished),
		"dashboard_drop_ms", ms(timings.dashboardDropStartedAt, timings.dashboardDropFinishedAt),
		"attachment_shutdown_ms", timings.attachmentShutdown.Milliseconds(),
		"detach_connect_ms", timings.detachConnect.Milliseconds(),
		"detach_request_ms", timings.detachRequest.Milliseconds(),
		"teardown_ms", ms(timings.returnedAt, runtimeShutdownStarted),
		"runtime_shutdown_ms", ms(runtimeShutdownStarted, exitedAt),
		"quit_requested", timings.requestedAt != nil,
	)
}

// recordAttachmentTeardown records main's sequential attachment teardown in
// the same exit record as the dashboard-owned cleanup stages.
func recordAttachmentTeardown(dashboardDropFinishedAt time.Time, attachmentShutdown, detachConnect, detachRequest time.Duration) {
	lastQuitTimings.mu.Lock()
	defer lastQuitTimings.mu.Unlock()
	if timings := lastQuitTimings.timings; timings != nil {
		timings.dashboardDropFinishedAt = dashboardDropFinishedAt
		timings.attachmentShutdown = attachmentShutdown
		timings.detachConnect = detachConnect
		timings.detachRequest = detachRequest
	}
}

// finishShutdownSave bounds acknowledgements, not the daemon's accepted
// mutation. A timeout must report uncertain durability and must not replay
// the mutation.
//
// Rust's timeout_at drops the save future when the deadline passes. Here the
// save's context is cancelled only once the timeout has been decided, so a
// save that returns the context's error cannot pass for an acknowledgement
// failure; the save is told to stop, and its result is ignored.
func finishShutdownSave(label string, deadline time.Time, save func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- save(ctx) }()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var result error
	select {
	case result = <-done:
	case <-timer.C:
		// timeout_at polls the save first, so a save that finished with the
		// deadline wins.
		select {
		case result = <-done:
		default:
			return fmt.Errorf("The daemon did not acknowledge %s before exit; the save may still complete", label)
		}
	}
	if result != nil {
		return fmt.Errorf("Could not save %s before exit: %w", label, result)
	}
	return nil
}

// activeDashboardImport is the import task the dashboard is running.
type activeDashboardImport struct {
	taskID    uint64
	cancelled *atomic.Bool
}

// cachedQuestionDraft is a local form snapshot together with the relay
// frontier at which it was captured. A projection older than that frontier
// must not invalidate a freshly saved draft while an attachment is still
// settling. It is part of the terminal upgrade handoff, so its JSON is
// serde's.
type cachedQuestionDraft struct {
	Draft                chat.ChatElicitationDraft `json:"draft"`
	CapturedEventOrdinal uint64                    `json:"captured_event_ordinal"`
}

// importProfileUpdate is one profile the import discovery found, for the
// discovery run it belongs to (Rust's `(u64, ImportProfileOption)`).
type importProfileUpdate struct {
	discoveryID uint64
	option      tui.ImportProfileOption
}

// generationTask is a background task the dashboard cancels by releasing
// it, with the request generation it serves (Rust's
// `(u64, DropGuard)`).
type generationTask struct {
	generation uint64
	cancel     context.CancelFunc
}

// goContextRefresh is the session whose fast-start context is due for a
// refresh, and when (Rust's `(String, Instant)`).
type goContextRefresh struct {
	sessionID string
	at        time.Time
}

// pathInputJob is the path completion in flight and the draft it was asked
// for (Rust's `(String, Arc<AtomicBool>)`).
type pathInputJob struct {
	draft     string
	cancelled *atomic.Bool
}

// sessionPreflight is the cancellable worker resolving an isolated
// session's network clone plan, keyed by the TUI generation that requested
// it (Rust's `(u64, Arc<AtomicBool>)`).
type sessionPreflight struct {
	generation uint64
	cancelled  *atomic.Bool
}

// sessionThrough is how far one session has been read (Rust's
// `(String, u64)`).
type sessionThrough struct {
	sessionID string
	through   uint64
}

// dashboardContext is everything one dashboard run owns.
type dashboardContext struct {
	terminal               *terminalGuard
	controller             controller.Controller
	workspaceID            string
	clientID               string
	dashboard              *tui.DashboardState
	paneSizePersistence    workspaceSettingPersistence[core.PaneSizes]
	sidebarSizePersistence workspaceSettingPersistence[core.PaneSize]
	layoutPersistence      workspaceSettingPersistence[core.ConversationLayout]
	knownWorkspaceLayouts  map[string]struct{}
	// workspaceLayouts is the conversation pane arrangement loaded for each
	// workspace. M4 hands these to the terminal UI; until then they are
	// only stored and saved.
	workspaceLayouts map[string]core.ConversationLayout
	// notices is one notifications bar for the whole process: the dashboard
	// and every chat view opened from it report through this shared handle.
	notices chat.Notices
	// daemonRunningAgainSince is when the "daemon is running again" notice
	// went up, so the clock tick can take it down again. Nothing else clears
	// it on an idle dashboard.
	daemonRunningAgainSince *time.Time
	// events is the terminal input, which remains owned by this event loop,
	// including during Setup. Nil while the setup dialog owns the terminal.
	events terminalEvents
	login  *activeLogin
	// splash is the startup splash, drawn in place of the dashboard until it
	// has played out. Everything behind it is already running.
	splash *splashPlayback
	// chats is every warm conversation, keyed by session id: one for each
	// pane that shows a session. All of them are pumped on every loop
	// iteration, so a conversation stays current whether or not it is the
	// one with the keyboard, and moving between panes is a redraw rather
	// than a rebuild.
	chats map[string]*chat.ActiveChat
	// runtimeSessions are the live session views published by the
	// controller runtime feed.
	runtimeSessions core.SnapshotMap[string, client.RuntimeSessionView]
	// departedRecords is the last record of each session that left the
	// runtime feed while a chat still showed it. The feed carries only live
	// sessions, but the chat still detaches, and this says where its draft
	// and read position belong. Kept only while the chat exists.
	departedRecords map[string]core.SessionRecord
	// questionDrafts are in-memory form drafts for sessions that are not
	// currently attached. Each value retains its complete request identity
	// (and may contain one primary and one deferred reviewer form), so an id
	// reused by a changed form cannot inherit old answers.
	questionDrafts      map[string][]cachedQuestionDraft
	transcriptPositions map[string]chat.TranscriptPosition
	questionTargetsSeen map[string]map[string]struct{}
	// composerDrafts: composer text is owned by this terminal once a session
	// is opened. The inherited shared value is retained only as a
	// compare-and-clear baseline for the detach persistence task.
	composerDrafts         composerDraftCache
	composerDaemonRequests map[string]chat.ChatDaemonSender
	// draftSaveFailures are retained so quitting cannot erase their notice
	// before it is read.
	draftSaveFailures      map[string]string
	pendingDraftRecoveries map[string][]pendingDraftRecovery
	// openingChatSessions: session-manager attachment is asynchronous; an
	// actor may need to answer from a worker or relay before a chat can be
	// built. Each pane runs its own attach, so opening one conversation
	// never cancels another.
	openingChatSessions map[tui.PaneId]string
	attachments         map[string]*sessionAttachment
	// drawnChatSessions are the sessions the last frame drew a conversation
	// for. Read receipts follow what was on screen.
	drawnChatSessions []string
	// startup is which conversation the surface opens on, and whether it is
	// still the surface's choice to make.
	startup           startupSession
	goContextRefresh  *goContextRefresh
	goContextInFlight bool
	// gitProbesInFlight are sessions whose checkout is being read right now,
	// so a slow target is asked once rather than once per tick.
	gitProbesInFlight    map[string]struct{}
	goSelectionRequested *string
	goSelectionInFlight  bool
	// drawnNoticeGeneration is the notice generation the frame on screen was
	// drawn from. Background work writes the shared notice slot without
	// waking the loop, so the once-a-second clock compares against this to
	// notice one.
	drawnNoticeGeneration uint64
	// controllerChanged: the poll targets are recomputed only after the
	// controller may have changed.
	controllerChanged bool
	quitDetached      bool
	// shutdownRequestedAt is when the person asked to quit; the quit timing
	// log measures from here.
	shutdownRequestedAt       *time.Time
	criticalOperations        client.CriticalOperationTracker
	criticalOperationsChanged *core.Watch[uint64]
	// loopStalls is built here because it reads the scheduler statistics of
	// the thread that opens the dashboard, which is the thread that runs its
	// loop.
	loopStalls loopStallsMeter
	// daemonPresence is what the two-second keep-alive last saw. It never
	// starts a daemon, so a daemon that goes away stays away until the user
	// asks for it back.
	daemonPresence *core.Watch[DaemonPresence]
	autoAfk        autoAfkReporter

	// quota is what the daemon says about quota. The daemon is the only
	// prober; this process never asks a provider.
	quota               *daemon.Feed[client.QuotaSnapshot]
	profileCapabilities *daemon.Feed[core.ProfileCapabilitiesSnapshot]
	// manualQuotaRefreshCycles is the daemon's finished-cycle count when the
	// person last pressed Refresh, until a later cycle ends.
	manualQuotaRefreshCycles *uint64
	// quotaCycles is the daemon's finished-cycle count in the latest
	// snapshot.
	quotaCycles      uint64
	targetTestCancel *atomic.Bool
	pathInputJob     *pathInputJob
	// completionJob is the completion request in flight, with the draft it
	// was asked for. A newer request or a changed draft cancels it.
	completionJob *pathInputJob
	// sessionPreflightCancel is the cancellable worker resolving an isolated
	// session's network clone plan, keyed by the TUI generation that
	// requested it.
	sessionPreflightCancel *sessionPreflight

	worker                 *daemon.Feed[sessionruntime.SessionManagerUpdate]
	runtimeState           *daemon.Feed[daemon.RuntimeStateUpdate]
	runtimeAlerts          *daemon.Feed[daemon.AlertBatch]
	runtimeSubagentParents *core.Watch[map[string]struct{}]
	runtimeHealth          *daemon.Feed[daemon.RuntimeFeedHealth]
	// runtimeReviews are the reviews the daemon is running. The chat renders
	// one of these rather than driving a review of its own.
	runtimeReviews *daemon.Feed[[]client.RuntimeReviewView]
	// runtimeNotices are background events the daemon reported. Only ones
	// newer than reportedNoticeID reach the notice bar, so a surface that
	// attaches late does not replay a backlog.
	runtimeNotices   *daemon.Feed[[]client.RuntimeNotice]
	reportedNoticeID *uint64
	// runtimeUIRequests are dashboard requests made on the person's behalf
	// (`mj ui`). Only ones newer than those present at attach are applied.
	runtimeUIRequests *daemon.Feed[[]client.UiRequest]
	uiRequestCursor   client.UiRequestCursor
	// uiRequestActions are what the applied requests asked of the host, run
	// after the frame's own action.
	uiRequestActions []tui.DashboardAction
	// runtimeReviewViews is the last complete review projection, retained
	// even while the session list is on screen so a subsequently opened chat
	// starts in the right state.
	runtimeReviewViews        map[string][]client.RuntimeReviewView
	runtimeConfig             *daemon.Feed[daemon.RuntimeLaunchConfig]
	pendingRuntimeUpdates     []pendingRuntimeUpdate
	remoteLifecycleOperations map[string]remoteLifecycleObservation
	// pendingWorkspaceSelection is a workspace the user just created, opened
	// once the feed carries it.
	pendingWorkspaceSelection *string
	workerCommandsTx          sessionruntime.SessionManagerControl
	workerShutdown            *sessionruntime.SessionManagerShutdown
	workerDiagnoses           daemon.WorkerDiagnosisTracker

	lifecycleUpdatesTx  *core.Unbounded[dashboardLifecycleUpdate]
	lifecycle           *daemon.Feed[dashboardLifecycleUpdate]
	lifecycleOperations map[string]*activeLifecycleOperation

	importUpdatesTx   chan<- importProfileUpdate
	importProfiles    *daemon.Feed[importProfileUpdate]
	importTaskTx      chan<- dashboardImportUpdate
	importTasks       *daemon.Feed[dashboardImportUpdate]
	pendingImport     *pendingDashboardImport
	importDiscoveryID uint64
	// nativeScanCache is one scan cache for the process, so reopening the
	// resume dialog reparses only the native session files that changed.
	nativeScanCache  *mjimport.NativeScanCache
	nextImportTaskID uint64
	activeImport     *activeDashboardImport
	// clipboardReadInFlight: at most one desktop clipboard IPC request is
	// allowed at a time. The request itself runs on a blocking worker; this
	// flag keeps repeated Ctrl-V key repeats from creating an unbounded queue
	// of reads.
	clipboardReadInFlight bool
	startupPrompts        startupPrompts
	// selection is pane-scoped text selection, driven by the mouse events
	// this loop intercepts before the views see them.
	selection chat.SelectionState
	// selectionText is the text under the selection, read out of the buffer
	// the last draw produced. Copy redraws first, so it never reads a stale
	// frame.
	selectionText *string

	wikiSearchTask *generationTask
	// sessionsTextTask owns the debounce and network reads for the current
	// filter query.
	sessionsTextTask context.CancelFunc
	wikiSyncTask     *generationTask
	sessionsSyncTask *generationTask
	usageReport      usageReportLoader

	dashboardIoTx        *core.Unbounded[dashboardIoUpdate]
	dashboardIo          *daemon.Feed[dashboardIoUpdate]
	webRequestGeneration uint64
	webRequestCancel     context.CancelFunc
	summaryReads         summaryReads
	// materializedProjectionPermits is Rust's Semaphore of two permits for
	// background projections.
	materializedProjectionPermits   chan struct{}
	materializedProjectionsInFlight map[string]struct{}
	pendingMaterializedProjections  map[string]queuedMaterializedProjection
	projectSourcesInFlight          map[string]struct{}
	readReceipts                    readReceipts

	checkpointArchiveTargetsSeen map[string]string
	checkpointArchiveGeneration  uint64
	checkpointArchivePending     map[string]uint64
	checkpointArchiveRecords     core.SnapshotMap[string, string]
}

// materializedProjection is one worker publication, kept together while
// background projections coalesce.
type materializedProjection struct {
	materialized core.MaterializedSession
	assessment   *core.TurnAssessment
}

// materializedProjectionFromSession is Rust's `From<MaterializedSession>`.
func materializedProjectionFromSession(materialized core.MaterializedSession) materializedProjection {
	return materializedProjection{materialized: materialized}
}

// materializedProjectionFromSnapshot is Rust's
// `From<ManagedSessionSnapshot>`.
func materializedProjectionFromSnapshot(snapshot core.ManagedSessionSnapshot) materializedProjection {
	// The assessment is shared (Rust clones the Arc), not copied.
	var assessment *core.TurnAssessment
	if operational := snapshot.Operational.Get(); operational != nil {
		assessment = operational.Assessment
	}
	return materializedProjection{materialized: snapshot.Materialized, assessment: assessment}
}

// queuedMaterializedProjection is a projection waiting behind the one in
// flight for its session, with the read frontier it was published at
// (Rust's `(MaterializedProjection, u64)`).
type queuedMaterializedProjection struct {
	projection                materializedProjection
	viewedThroughEventOrdinal uint64
}

// enqueueMaterializedProjection starts projection when its session has none
// in flight and hands it back; otherwise it replaces the queued one unless
// that one is newer, and answers nil.
func enqueueMaterializedProjection(inFlight map[string]struct{}, pending map[string]queuedMaterializedProjection, projection materializedProjection, viewedThroughEventOrdinal uint64) *queuedMaterializedProjection {
	sessionID := projection.materialized.SessionID
	if _, running := inFlight[sessionID]; running {
		queued, exists := pending[sessionID]
		if !exists || projection.materialized.AppliedEventOrdinal >= queued.projection.materialized.AppliedEventOrdinal {
			pending[sessionID] = queuedMaterializedProjection{projection: projection, viewedThroughEventOrdinal: viewedThroughEventOrdinal}
		}
		return nil
	}
	inFlight[sessionID] = struct{}{}
	return &queuedMaterializedProjection{projection: projection, viewedThroughEventOrdinal: viewedThroughEventOrdinal}
}

// launchRepositoryTopLevel is the top level of the Git worktree `mj` was
// started in, or nil outside one. The new-session wizard offers it as the
// local project. Blocking: run it off the loop.
func launchRepositoryTopLevel() *string {
	placement, err := core.DaemonConfigLoadPlacement(core.ConfigPath())
	if err != nil || placement.Runtime == core.DaemonRuntimeSsh {
		return nil
	}
	directory, err := os.Getwd()
	if err != nil {
		return nil
	}
	// Standard input is empty and standard error is not the terminal's.
	command := exec.Command("git", "rev-parse", "--show-toplevel")
	command.Dir = directory
	output, err := core.RunWithInput(command, nil)
	if err != nil || !output.Status.Success() {
		return nil
	}
	if !utf8.Valid(output.Stdout) {
		return nil
	}
	topLevel := strings.TrimSpace(string(output.Stdout))
	if topLevel == "" {
		return nil
	}
	return &topLevel
}

// dashboardGo is the fast-start mode a dashboard opens in, and whether it
// opens on its setup (Rust's `(GoMode, bool)`).
type dashboardGo struct {
	mode  tui.GoMode
	setup bool
}

// runDashboardForWorkspace runs the dashboard over loaded until the person
// quits, detaches, or an upgraded daemon asks the terminal to restart.
func runDashboardForWorkspace(ctx context.Context, loaded loadedDashboard, screen *dashboardScreen, openWorkspaceManager bool, goStart *dashboardGo, daemonPresence *core.Watch[DaemonPresence], resume *upgradeResume, updateNotice controller.StartupUpdateNotice) (dashboardExit, error) {
	panic("unported: mj-cli/src/dashboard.rs run_dashboard_for_workspace")
}

func (c *dashboardContext) cancelSessionPreflight() {
	if preflight := c.sessionPreflightCancel; preflight != nil {
		c.sessionPreflightCancel = nil
		preflight.cancelled.Store(true)
	}
}

// focusedChat is the conversation the focused pane holds, whether or not it
// is on screen (Rust's focused_chat and focused_chat_mut). Per-pane
// bookkeeping uses this; the keyboard and the drawn conversation use
// visibleChat, which also answers for the standby composers that stand in
// front of a session.
func (c *dashboardContext) focusedChat() *chat.ActiveChat {
	sessionID, ok := c.dashboard.CurrentSessionID()
	if !ok {
		return nil
	}
	return c.chats[sessionID]
}

// focusedPaneIsOpening reports whether the focused pane is still waiting
// for an attach, which is what Escape cancels.
func (c *dashboardContext) focusedPaneIsOpening() bool {
	_, opening := c.openingChatSessions[c.dashboard.FocusedPane()]
	return opening
}

// syncOpeningSession keeps the dashboard's single in-flight-attach report on
// the focused pane, which is the pane whose empty conversation is drawn.
func (c *dashboardContext) syncOpeningSession() {
	var opening *string
	if session, ok := c.openingChatSessions[c.dashboard.FocusedPane()]; ok {
		opening = &session
	}
	c.dashboard.SetOpeningSession(opening)
}

// cancelChatOpenFor stops the session's shared attachment, whichever
// surfaces requested it.
func (c *dashboardContext) cancelChatOpenFor(sessionID string) {
	if attachment := c.attachments[sessionID]; attachment != nil {
		attachment.deferAttach()
	}
	for pane, session := range c.openingChatSessions {
		if session == sessionID {
			delete(c.openingChatSessions, pane)
		}
	}
	c.syncOpeningSession()
}

func (c *dashboardContext) deferAllChatOpens() {
	for _, id := range sortedKeys(c.attachments) {
		c.attachments[id].deferAttach()
	}
	clear(c.openingChatSessions)
	c.dashboard.SetOpeningSession(nil)
}

// readyForAHint reports whether the surface has settled enough to give the
// notice bar to a one-time hint: the startup pick has run, no pane is still
// attaching, and nothing is covering the footer. Until then the bar belongs
// to what the launch itself is doing.
func (c *dashboardContext) readyForAHint() bool {
	return c.splash == nil &&
		c.login == nil &&
		!c.startup.pickPending() &&
		len(c.openingChatSessions) == 0 &&
		!c.dashboard.ModalOpen() &&
		c.shutdownRequestedAt == nil
}

// recordChatDetach persists how far a warm chat has been read and the draft
// it holds.
func (c *dashboardContext) recordChatDetach(sessionID string) {
	active := c.chats[sessionID]
	if active == nil {
		return
	}
	c.transcriptPositions[sessionID] = active.TranscriptPosition()
	c.recordDetach(sessionID, active.LatestEventOrdinal())
}

// parkChatComposer keeps pending input jobs alive when navigation drops a
// worker-facing view.
func (c *dashboardContext) parkChatComposer(sessionID string) {
	if c.dashboard.HasStandbyComposer(sessionID) {
		return
	}
	if active := c.chats[sessionID]; active != nil {
		if composer := active.TakeLiveComposer(); composer != nil {
			c.dashboard.AdoptStandbyComposer(sessionID, composer)
		}
	}
}

// retireChatsOutsideTheLayout saves and retires chats when neither the
// layout nor a form card holds them.
func (c *dashboardContext) retireChatsOutsideTheLayout() {
	shown := c.wantedChatSessions()
	for _, sessionID := range sortedKeys(c.chats) {
		if _, kept := shown[sessionID]; kept {
			continue
		}
		c.parkChatComposer(sessionID)
		c.saveQuestionDraft(sessionID)
		c.recordChatDetach(sessionID)
		delete(c.chats, sessionID)
	}
}

func (c *dashboardContext) openSessionInSplit(sessionID string, direction chat.Direction) {
	if _, pinned := c.dashboard.PinID(sessionID); pinned {
		c.openChatSession(sessionID)
		return
	}
	if !c.controller.State.Sessions.ContainsKey(sessionID) && !c.dashboard.IsNativeAgent(sessionID) {
		return
	}
	browse := c.dashboard.BrowsePane()
	newPane, ok := c.dashboard.SplitConversationPane(browse, direction)
	if !ok {
		return
	}
	c.pinSessionIn(sessionID, browse)
	c.dashboard.FocusPane(newPane)
	c.dashboard.FocusSessions()
	c.syncOpeningSession()
	c.saveActiveWorkspaceLayout()
}

func (c *dashboardContext) splitEmptyPane(direction chat.Direction) {
	c.splitConversationPane(c.dashboard.FocusedPane(), direction)
}

func (c *dashboardContext) splitConversationPane(target tui.PaneId, direction chat.Direction) {
	if _, ok := c.dashboard.SplitConversationPane(target, direction); !ok {
		return
	}
	c.selection.Clear()
	c.syncOpeningSession()
	c.saveActiveWorkspaceLayout()
}

func (c *dashboardContext) pinSessionIn(sessionID string, pane tui.PaneId) {
	if pane == c.dashboard.BrowsePane() || !c.dashboard.HasConversationPane(pane) {
		return
	}
	if !c.controller.State.Sessions.ContainsKey(sessionID) && !c.dashboard.IsNativeAgent(sessionID) {
		return
	}
	if source, ok := c.dashboard.PaneForSession(sessionID); ok {
		if source == pane {
			return
		}
		c.cancelChatOpenIn(source)
	}
	c.openChatSessionInto(pane, sessionID)
	c.syncOpeningSession()
	c.saveActiveWorkspaceLayout()
}

func (c *dashboardContext) unpinSession(sessionID string) {
	pane, ok := c.dashboard.PaneForSession(sessionID)
	if !ok || pane == c.dashboard.BrowsePane() {
		return
	}
	c.captureComposerDraft(sessionID)
	c.saveQuestionDraft(sessionID)
	c.cancelChatOpenIn(pane)
	c.dashboard.SetPaneSession(pane, nil)
	c.retireChatsOutsideTheLayout()
	c.saveActiveWorkspaceLayout()
}

// focusConversationPane moves the keyboard into one conversation pane and
// its composer. The arrangement is saved, because which pane has the focus
// is part of it.
func (c *dashboardContext) focusConversationPane(pane tui.PaneId) {
	if c.dashboard.FocusedPane() != pane {
		c.dashboard.FocusPane(pane)
		c.selection.Clear()
		c.syncOpeningSession()
		c.saveActiveWorkspaceLayout()
	}
	c.dashboard.FocusPrompt()
}

// closePane removes a pinned or empty pane while preserving its
// conversation state.
func (c *dashboardContext) closePane(pane tui.PaneId) {
	if pane == c.dashboard.BrowsePane() {
		c.dashboard.SetNotice("Browse must remain; move it with Swap pane.")
		return
	}
	if sessionID, ok := c.dashboard.PaneSession(pane); ok {
		c.captureComposerDraft(sessionID)
		c.saveQuestionDraft(sessionID)
	}
	delete(c.openingChatSessions, pane)
	c.cancelChatOpenIn(pane)
	if _, closed := c.dashboard.ClosePane(pane); closed {
		c.retireChatsOutsideTheLayout()
		c.selection.Clear()
	}
	c.syncOpeningSession()
	c.saveActiveWorkspaceLayout()
}

// saveActiveWorkspaceLayout queues the active workspace's arrangement for
// saving once this client has changed it.
func (c *dashboardContext) saveActiveWorkspaceLayout() {
	workspaceID, ok := c.dashboard.ActiveWorkspaceID()
	if !ok {
		return
	}
	if _, known := c.knownWorkspaceLayouts[workspaceID]; !known || !c.dashboard.WorkspaceLayoutModified(workspaceID) {
		return
	}
	c.setWorkspaceLayout(workspaceID, c.dashboard.ConversationLayoutFor(workspaceID))
}

// setWorkspaceLayout records a workspace's conversation pane arrangement
// and queues its save.
func (c *dashboardContext) setWorkspaceLayout(workspaceID string, layout core.ConversationLayout) {
	if current, ok := c.workspaceLayouts[workspaceID]; ok && conversationLayoutsEqual(current, layout) {
		return
	}
	c.workspaceLayouts[workspaceID] = cloneConversationLayout(layout)
	c.layoutPersistence.update(workspaceID, layout)
}

func (c *dashboardContext) requestShutdown() { c.beginShutdown(true) }

// finishSessionsStoppedBySuspend lets go of the conversations of
// sub-agents that their parent's suspend stopped (R15-1). Their records are
// gone, so there is no draft or read position to save, and trying would
// only report an unknown session. The dashboard has already put the view
// back on the parent, whose conversation opens in their place.
func (c *dashboardContext) finishSessionsStoppedBySuspend() {
	stopped := c.dashboard.TakeStoppedBySuspend()
	for _, sessionID := range stopped.Sessions {
		c.cancelChatOpenFor(sessionID)
		c.discardComposer(sessionID)
		delete(c.transcriptPositions, sessionID)
		delete(c.questionDrafts, sessionID)
	}
	if stopped.Reopen != nil {
		c.openChatSession(*stopped.Reopen)
	}
}

// discardWorkspaceComposers: a removed workspace's composers must not be
// saved back on tab switch.
func (c *dashboardContext) discardWorkspaceComposers(workspaceID string) {
	var sessions []string
	for id, session := range c.controller.State.Sessions.All() {
		if session.WorkspaceID == workspaceID {
			sessions = append(sessions, id)
		}
	}
	for _, sessionID := range sessions {
		c.cancelChatOpenFor(sessionID)
		c.discardComposer(sessionID)
		delete(c.questionDrafts, sessionID)
	}
}

func (c *dashboardContext) selectWorkspace(workspaceID *string) {
	active, hasActive := c.dashboard.ActiveWorkspaceID()
	if hasActive == (workspaceID != nil) && (!hasActive || active == *workspaceID) {
		return
	}
	if hasActive {
		if _, known := c.knownWorkspaceLayouts[active]; known {
			if c.dashboard.WorkspacePaneSizesModified(active) {
				c.paneSizePersistence.update(active, c.dashboard.PaneSizes())
			}
			if c.dashboard.WorkspaceLayoutModified(active) {
				c.setWorkspaceLayout(active, c.dashboard.ConversationLayoutFor(active))
			}
		}
	}
	c.acknowledgeVisibleChats()
	for _, sessionID := range sortedKeys(c.chats) {
		c.captureComposerDraft(sessionID)
		c.saveQuestionDraft(sessionID)
	}
	c.cancelStartupSession()
	c.deferAllChatOpens()
	c.workspaceID = ""
	if workspaceID != nil {
		c.workspaceID = *workspaceID
	}
	c.selection.Clear()
	c.dashboard.SetActiveWorkspace(workspaceID)
	c.goSelectionRequested = nil
	// The tab switch swapped in the other workspace's arrangement, so the
	// conversations the previous one held are no longer in any pane.
	c.retireChatsOutsideTheLayout()
	for _, entry := range c.dashboard.PaneSessions() {
		c.openChatSessionInto(entry.Pane, entry.SessionID)
	}
	if session, ok := c.dashboard.TakeSessionToOpen(); ok {
		c.openChatSession(session)
		c.dashboard.FocusPrompt()
	}
	c.reconcileConversationAttachments()
}

// chatSessionRecord is the record a chat's bookkeeping reads: the live one,
// or the last one of a session that has just left the feed. The pointer is
// into the context's own state.
func (c *dashboardContext) chatSessionRecord(sessionID string) *core.SessionRecord {
	if session := c.controller.State.Sessions.GetShared(sessionID); session != nil {
		return session
	}
	if departed, ok := c.departedRecords[sessionID]; ok {
		return &departed
	}
	return nil
}

func (c *dashboardContext) sessionInActiveWorkspace(sessionID string) bool {
	session := c.dashboard.SessionRecord(sessionID)
	if session == nil {
		return false
	}
	active, ok := c.dashboard.ActiveWorkspaceID()
	return ok && session.WorkspaceID == active
}

func (c *dashboardContext) beginShutdown(detached bool) {
	if c.shutdownRequestedAt != nil {
		return
	}
	// Closing this disposable stream never waits for the login process.
	if login := c.login; login != nil {
		c.login = nil
		if login.job != nil {
			login.job()
		}
	}
	// Timed from here so saving the drafts below counts toward the quit.
	requestedAt := time.Now()
	c.collectPreparedStartupPrompts()
	c.startupPrompts.cancelUnadmitted(c.dashboard, c.chats)
	c.startupPrompts.retainUnconfirmed(c.dashboard, c.chats)
	for _, sessionID := range c.dashboard.StandbySessionIDs() {
		if _, warm := c.chats[sessionID]; warm {
			continue
		}
		var viewed uint64
		if session, ok := c.controller.State.Sessions.Get(sessionID); ok {
			viewed = session.ViewedThroughEventOrdinal
		}
		c.recordDetach(sessionID, viewed)
	}
	// A warm chat may be hidden while another session opens. Every shutdown
	// path must save every one of them, including global quit and workspace
	// switching, before the process-local composer cache goes away.
	for _, sessionID := range sortedKeys(c.chats) {
		c.recordChatDetach(sessionID)
	}
	for _, sessionID := range c.composerDrafts.sessionIDs() {
		c.flushComposerDraft(sessionID, true)
	}
	c.shutdownRequestedAt = &requestedAt
	// Shutdown progress belongs on screen, not behind the splash.
	c.splash = nil
	for _, retry := range c.readReceipts.retryFailed() {
		c.spawnReadReceipt(retry.sessionID, retry.through)
	}
	if c.webRequestCancel != nil {
		c.webRequestCancel()
		c.webRequestCancel = nil
	}
	c.webRequestGeneration++
	c.quitDetached = detached
	c.cancelBackgroundWork()
	c.refreshShutdownNotice()
}

// refreshShutdownNotice returns true once every user-authored mutation has
// reached a durable boundary. Pure reads and projections are deliberately
// not blockers.
func (c *dashboardContext) refreshShutdownNotice() bool {
	if c.composerDrafts.isSaving() {
		c.dashboard.SetNotice("Saving drafts…")
		return false
	}
	if c.readReceipts.isSaving() {
		c.dashboard.SetNotice("Saving read status…")
		return false
	}
	if notice := shutdownWaitNotice(c.criticalOperations.Blockers()); notice != nil {
		c.dashboard.SetNotice(*notice)
		return false
	}
	return true
}

// acknowledgeVisibleChats advances the read receipt of every conversation
// that was on screen. The frame records which those were; before the first
// frame it is the one the focused pane would draw.
func (c *dashboardContext) acknowledgeVisibleChats() {
	// Freeze the final receipt set so ongoing worker output cannot keep
	// extending shutdown while its existing saves drain.
	if c.shutdownRequestedAt != nil || c.login != nil {
		return
	}
	for _, sessionID := range c.conversationsOnScreen() {
		c.acknowledgeChat(sessionID)
	}
}

// conversationsOnScreen is the conversations the user is reading: those the
// last frame drew plus the one the focused pane would draw. Nothing while a
// modal covers them. Read receipts and the notification cards both follow
// this set.
func (c *dashboardContext) conversationsOnScreen() []string {
	if c.login != nil {
		return []string{}
	}
	sessions := slices.Clone(c.drawnChatSessions)
	if chat := c.visibleChat(); chat != nil && !slices.Contains(sessions, chat.SessionID()) {
		sessions = append(sessions, chat.SessionID())
	}
	return sessions
}

func (c *dashboardContext) acknowledgeChat(sessionID string) {
	active := c.chats[sessionID]
	if active == nil {
		return
	}
	through := active.LatestEventOrdinal()
	session := c.controller.State.Sessions.GetMut(sessionID)
	if session == nil || through <= session.ViewedThroughEventOrdinal {
		return
	}
	session.ViewedThroughEventOrdinal = through
	c.dashboard.SetState(c.controller.State)
	c.reconcileQuestionDrafts()
	if through, ok := c.readReceipts.acknowledge(sessionID, through); ok {
		c.spawnReadReceipt(sessionID, through)
	}
}

func (c *dashboardContext) acknowledgeDashboardSessions(receipts []sessionThrough) {
	for _, receipt := range receipts {
		session := c.controller.State.Sessions.GetMut(receipt.sessionID)
		if session == nil {
			continue
		}
		session.ViewedThroughEventOrdinal = max(session.ViewedThroughEventOrdinal, receipt.through)
		if through, ok := c.readReceipts.acknowledge(receipt.sessionID, receipt.through); ok {
			c.spawnReadReceipt(receipt.sessionID, through)
		}
	}
	c.dashboard.SetState(c.controller.State)
	c.reconcileQuestionDrafts()
}

func (c *dashboardContext) spawnReadReceipt(sessionID string, through uint64) {
	var retryDelay time.Duration
	if _, failed := c.readReceipts.failures[sessionID]; failed {
		retryDelay = 250 * time.Millisecond
	}
	sessionName := c.sessionNoticeName(sessionID)
	workspaceID := c.workspaceID
	if record := c.chatSessionRecord(sessionID); record != nil {
		workspaceID = record.WorkspaceID
	}
	spawnReadReceiptPersist(
		c.clientID,
		workspaceID,
		namedSession{id: sessionID, name: sessionName},
		through,
		retryDelay,
		c.dashboardIoTx,
		c.criticalOperations,
	)
}

// finishReadReceipt records a read receipt's save: through on success, the
// failure otherwise (Rust's Result<u64, String>).
func (c *dashboardContext) finishReadReceipt(sessionID string, through uint64, failure error) {
	next, retry := c.readReceipts.complete(sessionID, through, failure)
	if failed, ok := c.readReceipts.failures[sessionID]; ok {
		c.dashboard.SetNotice(fmt.Sprintf("Could not save read status for %s: %s", c.sessionNoticeName(sessionID), failed))
	}
	if retry {
		c.spawnReadReceipt(sessionID, next)
	}
}

// openDashboardContext takes the terminal and starts every background feed
// over the state loaded before it (DashboardContext::open).
func openDashboardContext(loaded loadedDashboard, terminal *terminalGuard, events terminalEvents, daemonPresence *core.Watch[DaemonPresence]) (*dashboardContext, error) {
	panic("unported: mj-cli/src/dashboard.rs DashboardContext::open")
}

// loadedDashboard is everything the dashboard reads from the store before
// it takes the terminal. Loading touches the database, so it runs off the
// render loop.
type loadedDashboard struct {
	workspaceID         string
	clientID            string
	controller          controller.Controller
	bootstrap           client.RuntimeReplica
	workspaces          []core.WorkspaceRecord
	layouts             map[string]core.PaneSizes
	conversationLayouts map[string]core.ConversationLayout
	queuedPrompts       map[string][]core.QueuedPrompt
	// launchRecency is the project ordering and legacy preselection, before
	// stopped sessions are set aside.
	launchRecency []client.LaunchRecency
}

// loadedDashboardFromDaemon builds the dashboard's starting state from what
// the daemon read from the store and its atomic runtime publication.
func loadedDashboardFromDaemon(workspaceID, clientID string, workspaces []core.WorkspaceRecord, startup client.DashboardStartup) loadedDashboard {
	bootstrap := startup.Runtime.IntoReplica()
	metadata := &bootstrap.Projection.Metadata
	config := metadata.InstalledConfig()
	// Records and the maps beside them are copy-on-write snapshots, so
	// taking them is Rust's clone.
	state := core.NewStateState()
	state.Sessions = bootstrap.Projection.Records
	state.Subagents = bootstrap.Projection.Subagents
	state.EnvironmentOwners = bootstrap.Projection.EnvironmentOwners
	state.OperatorPresence = metadata.OperatorPresence
	state.MountHistory = startup.Metadata.MountHistory
	state.ContainerSizes = startup.Metadata.ContainerSizes
	state.ApplyLaunchPreferences(core.LaunchPreferences{
		LastSubagentPolicies: maps.Clone(metadata.LastSubagentPolicies),
		LastOracleChoices:    maps.Clone(metadata.LastOracleChoices),
	})
	launchRecency := slices.Clone(*metadata.LaunchRecency.Get())
	return loadedDashboard{
		workspaceID:         workspaceID,
		clientID:            clientID,
		controller:          controller.Controller{Config: config, State: state},
		bootstrap:           bootstrap,
		workspaces:          workspaces,
		layouts:             startup.PaneSizes,
		conversationLayouts: startup.ConversationLayouts,
		queuedPrompts:       startup.QueuedPrompts,
		launchRecency:       launchRecency,
	}
}

// background is the color the dashboard's first frame paints behind
// everything.
func (l *loadedDashboard) background() chat.Color {
	theme := chat.EffectiveTheme(l.controller.Config.Theme)
	var background chat.Color
	chat.WithTheme(theme, func() { background = chat.ThemePalette().Background })
	return background
}

// terminalEvent is one terminal input as crossterm's EventStream yields it:
// a Bubble Tea message, or the error that ended reading.
type terminalEvent struct {
	msg tea.Msg
	err error
}

// terminalEvents is the terminal's input. A closed channel means input has
// ended.
type terminalEvents <-chan terminalEvent

// dashboardScreen is the interactive terminal and what reads it: raw mode
// and the alternate screen, its input, and the signals that ask it to
// close.
type dashboardScreen struct {
	terminal *terminalGuard
	events   terminalEvents
	// termination ends at the first termination signal (the termination
	// coordinator's token).
	termination context.Context
	// splash is a startup splash still playing, which the dashboard
	// finishes.
	splash *splashPlayback
}

// enterDashboardScreen takes the terminal (DashboardScreen::enter).
func enterDashboardScreen() (*dashboardScreen, error) {
	terminal, err := terminalGuardEnter()
	if err != nil {
		return nil, err
	}
	// Rust opens crossterm's EventStream here. Its replacement, the Charm
	// input reader, is owned by terminalGuard (main.go) and has no accessor
	// yet. A screen without input would leave the loop waiting on nothing
	// for ever, so refuse it visibly and give the terminal back.
	terminal.close()
	return nil, errTerminalNotPorted
}

// detachReadFrontier: background events in a warm, hidden chat have not
// been read.
func detachReadFrontier(visible bool, latest, acknowledged uint64) uint64 {
	if visible {
		return max(latest, acknowledged)
	}
	return acknowledged
}

func questionDraftProjectionIsCurrent(capturedEventOrdinal, projectionOrdinal uint64) bool {
	return projectionOrdinal >= capturedEventOrdinal
}

// questionClickFocuses reports whether a left press belongs to the visible
// question rather than to a genuine dashboard modal. ElicitationMessage is
// the question's marker; its presence lets the generic ModalBody surface
// cover the answer area without making every dashboard dialog focus the
// composer.
func questionClickFocuses(dashboardModalOpen bool, surfaces *chat.FrameSurfaces, mouse tea.Mouse) bool {
	if dashboardModalOpen || surfaces.Surface(chat.SurfaceIdElicitationMessage{}) == nil {
		return false
	}
	surface := surfaces.SurfaceAt(mouse.X, mouse.Y)
	if surface == nil {
		return false
	}
	switch surface.ID.(type) {
	case chat.SurfaceIdElicitationMessage, chat.SurfaceIdModalBody:
		return true
	}
	return false
}

// pointerPressFocusesPrompt: prompt focus follows the press, while
// selection still owns the gesture.
func pointerPressFocusesPrompt(dashboardModalOpen bool, surfaces *chat.FrameSurfaces, mouse tea.Mouse) bool {
	if questionClickFocuses(dashboardModalOpen, surfaces, mouse) {
		return true
	}
	if dashboardModalOpen {
		return false
	}
	surface := surfaces.SurfaceAt(mouse.X, mouse.Y)
	if surface == nil {
		return false
	}
	_, prompt := surface.ID.(chat.SurfaceIdPromptInput)
	return prompt
}

func routePromptSelection(selection *chat.SelectionState, dashboard *tui.DashboardState, event tea.Msg) selectionRouting {
	if click, ok := event.(tea.MouseClickMsg); ok && click.Button == tea.MouseLeft &&
		pointerPressFocusesPrompt(dashboard.ModalOpen(), dashboard.FrameSurfaces(), click.Mouse()) {
		dashboard.FocusPrompt()
	}
	return routeSelectionEvent(selection, dashboard.FrameSurfaces(), event)
}

// markActiveChatRetiringForRemoteLifecycle: a lifecycle started by another
// attached surface reaches this UI through the daemon feed rather than its
// local action path. Give the open chat the same early retirement signal so
// its closing relay feed is not reported as a lost connection while the
// session row already says Stopping.
func markActiveChatRetiringForRemoteLifecycle(activeChat *chat.ActiveChat, sessionID string, kind tui.SessionOperationKind) {
	switch kind {
	case tui.SessionOperationKindSuspending, tui.SessionOperationKindDestroying,
		tui.SessionOperationKindStopping, tui.SessionOperationKindMoving:
		markActiveChatRetiring(activeChat, sessionID)
	}
}

// nextTerminalEvent is the next terminal event; false once input has ended
// or ctx ended. Cancel-safe, so losing the select race cannot drop one. A
// missing stream is never ready: it is absent only while the setup dialog
// owns the terminal, which is not while this loop is waiting.
func nextTerminalEvent(ctx context.Context, events terminalEvents) (terminalEvent, bool) {
	if events == nil {
		<-ctx.Done()
		return terminalEvent{}, false
	}
	select {
	case event, ok := <-events:
		return event, ok
	case <-ctx.Done():
		return terminalEvent{}, false
	}
}

// discardSessionComposer: lifecycle disposal must drop the editor itself
// before retiring its cached value, or the next capture would adopt the
// abandoned standby text again.
func discardSessionComposer(dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat, drafts *composerDraftCache, sessionID string) {
	delete(chats, sessionID)
	dashboard.TakeStandbyComposer(sessionID)
	drafts.discard(sessionID)
}

// discardComposer discards the session's composer and fails the draft
// recoveries still waiting for its save.
func (c *dashboardContext) discardComposer(sessionID string) {
	discardSessionComposer(c.dashboard, c.chats, &c.composerDrafts, sessionID)
	if recoveries, ok := c.pendingDraftRecoveries[sessionID]; ok {
		delete(c.pendingDraftRecoveries, sessionID)
		for _, recovery := range recoveries {
			recovery.finish(c.dashboard, errors.New("the session was removed"))
		}
	}
}

// openingCancelEvent reports whether event is the Escape that cancels the
// focused pane's attach.
func openingCancelEvent(event tea.Msg, opening, modal, formOwnsKeyboard bool) bool {
	key, pressed := event.(tea.KeyPressMsg)
	return opening && !modal && !formOwnsKeyboard && pressed && key.Code == tea.KeyEscape
}

// pumpChats waits for the next background message of any warm
// conversation.
//
// chat.ActiveChatPump is cancel safe, so the waits that lose this race end
// without losing what they were waiting for. With no warm chat there is
// nothing to wait for, and the arm never fires before ctx ends.
func pumpChats(ctx context.Context, chats map[string]*chat.ActiveChat) {
	if len(chats) == 0 {
		<-ctx.Done()
		return
	}
	// The first pump to finish wins; the others are cancelled and waited
	// for, so no two goroutines touch a chat once this returns.
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan struct{}, len(chats))
	var pumps sync.WaitGroup
	for _, id := range sortedKeys(chats) {
		active := chats[id]
		pumps.Add(1)
		go func() {
			defer pumps.Done()
			chat.ActiveChatPump(raceCtx, active)
			finished <- struct{}{}
		}()
	}
	select {
	case <-finished:
	case <-ctx.Done():
	}
	cancel()
	pumps.Wait()
}

// chatIsVisible reports whether the warm chat belongs on screen, given the
// session an attach is running for.
//
// Only an attach for a different session hides it. An attach for the chat
// already loaded is a reattach of the same conversation, and blanking the
// transcript for that would be a flicker rather than a correction.
func chatIsVisible(opening *string, chatSessionID string) bool {
	return opening == nil || *opening == chatSessionID
}

// dispatchEvent hands one event to the part of the surface it belongs to,
// and reports whether it was consumed and whether the loop may keep
// batching, which it may while the event asked for no work.
//
// A mouse event goes where the pointer is, not where the keyboard is: the
// wheel over a transcript scrolls that transcript, including an unfocused
// pane's, and a click there hands the keyboard back to the composer. Keys go
// to a dashboard modal if one is open, then to the composer if it has
// focus, and otherwise to the panes. A conversation's own dialog never
// gates the host: it lives inside its pane and takes keys only while that
// pane's composer has focus.
func dispatchEvent(context *dashboardContext, event tea.Msg, action *tui.DashboardAction, chatOutcome *chat.ChatEventOutcome) (consumed bool, batch bool) {
	// A handler that produced no action asks the loop for no work.
	chatResult := func(result chat.EventResult[chat.ChatEventOutcome]) (bool, bool) {
		*chatOutcome = result.Action
		if *chatOutcome == nil {
			*chatOutcome = chat.ChatEventOutcomeNone{}
		}
		_, none := (*chatOutcome).(chat.ChatEventOutcomeNone)
		return result.Consumed, none
	}
	dashboardResult := func() (bool, bool) {
		preflightGeneration := context.dashboard.SessionPreflightGeneration()
		result := context.dashboard.HandleEventResult(event)
		*action = result.Action
		if *action == nil {
			*action = tui.DashboardActionNone{}
		}
		if context.dashboard.SessionPreflightGeneration() != preflightGeneration {
			context.cancelSessionPreflight()
		}
		_, none := (*action).(tui.DashboardActionNone)
		context.controllerChanged = context.controllerChanged || !none
		return result.Consumed, none
	}
	context.dashboard.PrepareComponentEvent(event, context.chats)
	mouse, isMouse := event.(tea.MouseMsg)
	if isMouse && !context.dashboard.ModalOpen() && !context.dashboard.ComponentPointerCaptured() {
		if session, ok := context.dashboard.ConversationPointerSession(context.chats); ok {
			if pane, ok := context.dashboard.PaneForSession(session); ok {
				if paneChat := context.paneChatMut(pane); paneChat != nil {
					return chatResult(paneChat.HandleEventResult(event))
				}
			}
		}
	}
	if result, ok := context.dashboard.HandleNotificationFormEvent(context.chats, event); ok {
		return chatResult(result)
	}
	dashboardPointer := isMouse && context.dashboard.ComponentHandlesMouse(mouse)
	// The wheel belongs to the pane under the pointer. Only an unfocused
	// pane needs saying so: over the focused pane the conversation below is
	// the one visibleChat already returns.
	var wheelPane *tui.PaneId
	if wheel, ok := event.(tea.MouseWheelMsg); ok && !dashboardPointer && !context.dashboard.ModalOpen() &&
		(wheel.Button == tea.MouseWheelUp || wheel.Button == tea.MouseWheelDown) {
		if pane, ok := context.dashboard.ChatRegionContains(wheel.X, wheel.Y); ok && pane != context.dashboard.FocusedPane() {
			wheelPane = &pane
		}
	}
	_, isKey := event.(tea.KeyMsg)
	transcriptKey := isKey && !dashboardPointer && !context.dashboard.ModalOpen() && context.dashboard.TranscriptHasFocus()
	toChat := false
	if !dashboardPointer {
		if isMouse && !context.dashboard.ModalOpen() {
			pointer := mouse.Mouse()
			pane, overPane := context.dashboard.ChatRegionContains(pointer.X, pointer.Y)
			if click, ok := event.(tea.MouseClickMsg); ok && overPane && click.Button == tea.MouseLeft {
				// A click in a pane takes the keyboard there before the event
				// reaches a conversation, so it reaches the conversation the
				// user just pointed at.
				context.focusConversationPane(pane)
			}
			visible := context.visibleChat()
			toChat = overPane || (visible != nil && visible.ComponentHandlesMouse(mouse))
			if !toChat && visible != nil && visible.TranscriptScrollbarDragging() {
				switch held := event.(type) {
				case tea.MouseMotionMsg:
					toChat = held.Button == tea.MouseLeft
				case tea.MouseReleaseMsg:
					toChat = held.Button == tea.MouseLeft
				}
			}
		} else if !isMouse {
			toChat = !context.dashboard.ModalOpen() && context.dashboard.PromptHasFocus()
		}
	}
	toChat = toChat || transcriptKey
	var target *chat.ActiveChat
	if toChat {
		if wheelPane != nil {
			target = context.paneChatMut(*wheelPane)
		} else {
			target = context.visibleChat()
		}
	}
	if target == nil {
		return dashboardResult()
	}
	var result chat.EventResult[chat.ChatEventOutcome]
	if transcriptKey {
		result = target.HandleTranscriptEventResult(event)
	} else {
		result = target.HandleEventResult(event)
	}
	if transcriptKey && !result.Consumed {
		// The transcript handles scrolling and focus only. Anything else is
		// still the dashboard's: help, the notice bar, and the pane keys.
		return dashboardResult()
	}
	return chatResult(result)
}

// drawSelection highlights the live selection on the frame the view just
// drew and returns the text it covers.
//
// Both halves read the same frame, so the copied text is exactly what the
// highlight marks. Surfaces that scroll their own content extract from
// their row cache instead: only the visible band of such a selection is on
// this frame, and the highlight is all that band is good for.
func drawSelection(frame *chat.Frame, selection *chat.SelectionState, surfaces *chat.FrameSurfaces) *string {
	selection.ReconcileSurfaces(surfaces)
	id := selection.ActiveSurface()
	if id == nil {
		return nil
	}
	selected, ok := selection.Range()
	if !ok {
		return nil
	}
	surface := surfaces.Surface(id)
	if surface == nil {
		return nil
	}
	frameSurface := *surface
	chat.Highlight(frame.Buffer(), &frameSurface, &selected)
	switch id.(type) {
	case chat.SurfaceIdTranscript, chat.SurfaceIdElicitationMessage, chat.SurfaceIdNotificationText:
		return nil
	}
	text := chat.ExtractRows(frame.Buffer(), &frameSurface, &selected)
	return &text
}

// selectionRouting is what the selection engine decided about one terminal
// event.
type selectionRouting interface{ isSelectionRouting() }

// selectionRoutingConsumed: the engine took the event; the frame only needs
// redrawing.
type selectionRoutingConsumed struct{}

// selectionRoutingForward: the engine wants nothing to do with this event;
// hand it to the view. A release that never dragged arrives here as the
// press the view's click handling expects.
type selectionRoutingForward struct{ event tea.Msg }

// selectionRoutingCopy: a drag finished. The caller extracts the selected
// text and copies it.
type selectionRoutingCopy struct {
	surface        chat.SurfaceId
	selectionRange chat.SelectionRange
}

func (selectionRoutingConsumed) isSelectionRouting() {}
func (selectionRoutingForward) isSelectionRouting()  {}
func (selectionRoutingCopy) isSelectionRouting()     {}

// routeSelectionEvent routes one terminal event between the selection
// engine and the view.
//
// The engine only claims left-button gestures that start on a registered
// surface: a press elsewhere, the wheel, and every other mouse kind stay the
// view's. Esc drops a finished selection instead of reaching the view, so
// the key that clears the highlight cannot also quit or cancel.
func routeSelectionEvent(selection *chat.SelectionState, surfaces *chat.FrameSurfaces, event tea.Msg) selectionRouting {
	selection.ReconcileSurfaces(surfaces)
	switch mouse := event.(type) {
	case tea.MouseClickMsg:
		if mouse.Button != tea.MouseLeft {
			return selectionRoutingForward{event: event}
		}
		selection.OnMouseDown(mouse.X, mouse.Y, surfaces)
		if selection.ActiveSurface() != nil {
			return selectionRoutingConsumed{}
		}
		return selectionRoutingForward{event: event}
	case tea.MouseMotionMsg:
		if mouse.Button == tea.MouseLeft && selection.ActiveSurface() != nil {
			selection.OnMouseDrag(mouse.X, mouse.Y, surfaces)
			return selectionRoutingConsumed{}
		}
		return selectionRoutingForward{event: event}
	case tea.MouseReleaseMsg:
		if mouse.Button != tea.MouseLeft || selection.ActiveSurface() == nil {
			return selectionRoutingForward{event: event}
		}
		switch released := selection.OnMouseUp(mouse.X, mouse.Y, surfaces).(type) {
		case chat.SelectionActionClick:
			// The views key their click and double-click handling on
			// presses, so a click that the engine held back is replayed as
			// one when the button comes up.
			return selectionRoutingForward{event: tea.MouseClickMsg{X: released.Column, Y: released.Row, Button: tea.MouseLeft}}
		case chat.SelectionActionCopyRequested:
			return selectionRoutingCopy{surface: released.Surface, selectionRange: released.Range}
		default:
			return selectionRoutingConsumed{}
		}
	case tea.KeyPressMsg:
		if mouse.Code == tea.KeyEscape && mouse.Mod == 0 {
			if _, ok := selection.Range(); ok {
				selection.Clear()
				return selectionRoutingConsumed{}
			}
		}
	}
	return selectionRoutingForward{event: event}
}

const daemonUnavailableNotice = "Mjolnir daemon is unavailable; waiting to reconnect."
const daemonRunningAgainNotice = "Mjolnir daemon is running again."

// showDaemonReattached reports that the keep-alive reached a daemon again.
//
// The unavailable notice is a failure notice, which a plain notice cannot
// replace until it has been readable for a while. A daemon restart is often
// shorter than that, so a plain SetNotice was dropped and the stale failure
// stayed up while the dashboard was live. The reconnect is exactly the event
// that makes that failure false, so it replaces it directly, also when it is
// shown inside a count of stacked failures.
func showDaemonReattached(dashboard *tui.DashboardState) {
	if !replaceStaleDaemonFailure(dashboard) {
		dashboard.SetNotice(daemonRunningAgainNotice)
	}
}

// replaceStaleDaemonFailure replaces a "daemon unavailable" or "daemon not
// running" failure with the reconnect notice. Answers whether one was
// showing.
func replaceStaleDaemonFailure(dashboard *tui.DashboardState) bool {
	current, ok := dashboard.Notice()
	if !ok {
		return false
	}
	stale := false
	for _, failure := range []string{
		daemonUnavailableNotice,
		// A request that hit the stopped daemon reports this error text.
		client.DaemonNotRunningMessage,
	} {
		if strings.HasSuffix(current, failure) {
			stale = true
			break
		}
	}
	return stale && dashboard.ReplaceNoticeIf(current, daemonRunningAgainNotice)
}

// reconcileDaemonFailure keeps the bar true to the keep-alive's current
// state, not only to its transitions. A restart can leave the keep-alive
// attached with the failure still showing, when the transition was missed
// or the failure was posted after it, so the connection state also clears
// it here on the clock tick. Answers whether the bar changed.
func reconcileDaemonFailure(dashboard *tui.DashboardState, presence DaemonPresence, runningAgainSince **time.Time, now time.Time) bool {
	if _, attached := presence.(DaemonPresenceAttached); attached && replaceStaleDaemonFailure(dashboard) {
		*runningAgainSince = &now
		return true
	}
	return false
}

const daemonRunningAgainDisplay = 8 * time.Second

// expireDaemonRunningAgain takes the reconnect notice down once it has been
// readable for daemonRunningAgainDisplay. Only that notice expires here: if
// something else has taken the bar since, it is left alone. Answers whether
// the bar changed, so the caller can draw the frame that shows the key
// hints.
func expireDaemonRunningAgain(notices chat.Notices, since **time.Time, now time.Time) bool {
	shownAt := *since
	if shownAt == nil {
		return false
	}
	if current, ok := notices.Current(); !ok || current != daemonRunningAgainNotice {
		*since = nil
		return false
	}
	if now.Sub(*shownAt) < daemonRunningAgainDisplay {
		return false
	}
	*since = nil
	return notices.Dismiss(now)
}

func resumeProgressNotice(sessionName, profileID, targetID string) string {
	return fmt.Sprintf("Preparing %s: verifying checkpoint, provisioning %s, and restoring %s…", sessionName, targetID, profileID)
}
