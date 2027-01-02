// Port of mj-daemon/src/daemon/state.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"weak"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Consecutive failed delivery rounds before a startup step is given up.
const startupStepAttempts uint32 = 5

// startupWakeFailure is why a parked session that a queued step needs could not
// be started.
type startupWakeFailure struct{ cause error }

func (e *startupWakeFailure) Error() string { return e.cause.Error() }
func (e *startupWakeFailure) Unwrap() error { return e.cause }

type startupQueueChanged struct{}

// Rust: `Display::fmt`.
func (s *startupQueueChanged) Error() string {
	return "startup queue changed while waiting for Move"
}

type sessionMessageHold int

const (
	// The harness should deliver the message.
	sessionMessageHoldProceed sessionMessageHold = iota
	// The step is finished: delivered, or the sender was told it was not.
	sessionMessageHoldSettled
)

// A session in one of these states can still take a queued message. Anything
// else will not start, so a held peer message has to be returned.
func sessionMessageTerminalReason(state *core.SessionState) (string, bool) {
	if state == nil {
		return "the session disappeared", true
	}
	switch *state {
	case core.SessionStateProvisioning, core.SessionStateRunning, core.SessionStateDisconnected,
		core.SessionStateCheckpointing, core.SessionStateParked:
		return "", false
	default:
		return fmt.Sprintf("the session is %s", sessionStateVariantName(*state)), true
	}
}

// Rust: `RuntimeState::new`.
func newRuntimeState(sessionManager sessionruntime.SessionManagerControl, controllerArg controller.Controller, sessionGate *core.RecoveryGate, workerUpgradeObserver *WorkerUpgradeObserver) (*RuntimeState, iter.Seq[*core.SessionRecord]) {
	state := runtimeStateNewWithControllerLoader(sessionManager, controllerArg, sessionGate, workerUpgradeObserver, controller.ControllerLoad)
	requests, task := spawnRoleSync(state.ownerField)
	startupActive := withOwner(state, func(owner *runtimeStateOwner) iter.Seq[*core.SessionRecord] {
		owner.setRoleSync(requests)
		return owner.activeRecords()
	})
	*state.roleSyncTask.Lock() = task
	state.roleSyncTask.Unlock()
	state.reloadPreferredProfilesFromStore()
	if store.DatabaseWriterInstalled() {
		committed, err := store.SubscribeCommittedState()
		if err != nil {
			panic(fmt.Sprintf("installed database writer: %v", err))
		}
		state.committed = committed
	}
	return state, startupActive
}

func (r *RuntimeState) shutdownRoleSync(ctx context.Context) error {
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		owner.closeRoleSync()
		return struct{}{}
	})
	slot := r.roleSyncTask.Lock()
	task := *slot
	*slot = nil
	r.roleSyncTask.Unlock()
	if task != nil {
		if _, err := task.Join(ctx); err != nil {
			return fmt.Errorf("role assignment sync task panicked: %w", err)
		}
	}
	return nil
}

// spawnWikiIndexer starts the SessionWiki indexer of a runtime state. Its
// sync loop has no stop, as Rust's task ends with the process, so a test that
// runs a runtime state in a `testing/synctest` bubble, which waits for every
// goroutine in it, replaces this with `history.InertWikiIndexer`.
var spawnWikiIndexer = history.SpawnWikiIndexer

// Rust: `RuntimeState::new_with_controller_loader`.
func runtimeStateNewWithControllerLoader(sessionManager sessionruntime.SessionManagerControl, controllerArg controller.Controller, sessionGate *core.RecoveryGate, workerUpgradeObserver *WorkerUpgradeObserver, controllerLoader func() (controller.Controller, error)) *RuntimeState {
	// Revisions are opaque cursors, so give every daemon incarnation a
	// fresh high-water mark. Clients that survive a daemon restart must
	// never wait on, or render, a cursor from the previous process as if
	// it belonged to the new feed.
	initialRevision := uint64(1)
	if micros := time.Now().UnixMicro(); micros >= 0 {
		initialRevision = uint64(micros)
	}
	revisions := newRuntimeRevisions(initialRevision)
	// The host reads `[review]` at each trigger decision. The target
	// refresher already reloads config.toml every 500 ms and installs the
	// result here, so arming needs no reload machinery of its own.
	reviewConfig := async.NewMutex(controllerArg.Config.Review)
	// A session's own review choice is read from the latest committed
	// records, which the writer publishes without the owner's lock.
	var committedSessions *async.WatchCell[store.CommittedPublication]
	if store.DatabaseWriterInstalled() {
		if subscribed, err := store.SubscribeCommittedState(); err == nil {
			committedSessions = subscribed
		}
	}
	profileCatalog := new(async.OnceLock[*profilecatalog.ProfileCatalog])
	reviewerRuntime := new(async.OnceLock[*RuntimeState])
	wakeMailbox := func() {
		if runtime, ok := reviewerRuntime.Get(); ok && runtime != nil {
			runtime.mailboxWake.wakeUnchecked()
		}
	}
	reviewHost := spawnNotifying(
		sessionManager,
		func(sessionID string) core.ReviewConfig {
			// An ordinary sub-agent reviews under its parent's choice; a
			// parent chain that cannot be followed reviews as Off, the
			// same as its launch, which offered no review tools.
			held := reviewConfig.Lock()
			review := *held
			reviewConfig.Unlock()
			if committedSessions != nil {
				if published := committedSessions.Borrow(); published.Err == "" && published.State != nil {
					return published.State.State.EffectiveReviewConfig(&review, sessionID)
				}
			}
			return review
		},
		func() {
			revisions.publish()
			wakeMailbox()
		},
		// Startup recovery ending and the host stopping change what the host
		// admits, which report reconciliation reads, and no projected state:
		// they must not move the runtime feed's cursor.
		wakeMailbox,
		sessionGate,
		reviewerRuntime,
	)
	clock := newInactivity(controllerArg.Config.Advanced.AutoAfkMinutes)
	runtimeOwner := newRuntimeStateOwner(controllerArg, func(child string, reason l10n.Message) {
		reviewHost.ChildEnded(child, reason)
	})
	runtimeOwner.sessionGate = sessionGate
	owner := async.NewMutex(runtimeOwner)
	var quotaReserveRefresh, machineGained, ec2ImdsReconcile, keepS3CleanupWake *async.Notify
	owner.With(func(held *runtimeStateOwner) {
		quotaReserveRefresh, machineGained, ec2ImdsReconcile, keepS3CleanupWake = held.quotaReserveRefresh, held.machineGained, held.ec2ImdsReconcile, held.keepS3CleanupWake
	})
	recentLaunch, recentLaunchReceiver := async.NewWatch[*core.RecentLaunch](nil)
	recentLaunchReceiver.Close()
	state := &RuntimeState{
		decisionArtifactsWake: make(chan struct{}, 1),
		launchID:              nil,
		WebViewer:             NewViewerControl(),
		revisions:             revisions,
		sessionManager:        sessionManager,
		ownerField:            owner,
		rejectedLogins:        &sessionruntime.DeliveryRegistry{},
		loginBlockedFeed:      async.NewUnbounded[loginBlockedUpdate](),
		credentialTargets:     async.NewWatchCell([]core.CredentialSyncTarget{}),
		availabilityRequested: async.NewNotify(),
		recentLaunch:          recentLaunch,
		controllerLoader:      controllerLoader,
		inactivityChanged:     async.NewNotify(),
		projectsField:         new(mjimport.Catalog),
		profileCatalog:        profileCatalog,
		sessionGateField:      sessionGate,
		workerUpgradeObserver: workerUpgradeObserver,
		reviewConfig:          reviewConfig,
		reviewHost:            reviewHost,
		reviewerRuntime:       reviewerRuntime,
		wiki:                  spawnWikiIndexer(),
		powerRanking:          accounts.PowerRankingStoreOpen(core.CurrentDataLayout().Root(), core.EpochSeconds()),
		quotaTelemetry:        accounts.NewQuotaTelemetryStore(),
		quotaReserveRefresh:   quotaReserveRefresh,
		machineGained:         machineGained,
		ec2ImdsReconcile:      ec2ImdsReconcile,
		keepS3CleanupWake:     keepS3CleanupWake,
	}
	state.rejectedLogins.Logins.OnChange = func() {
		state.noteLoginEvidence()
		state.mailboxWake.wakeUnchecked()
	}
	state.nextNoticeID.Store(1)
	*state.configMutation.Lock() = clock
	state.configMutation.Unlock()
	// Every map the daemon keys by session starts empty, so a writer never
	// meets a nil map.
	initLocked(&state.attachmentsField, map[string]attachment{})
	initLocked(&state.phoneStatusField, client.WebViewerStatus(client.WebViewerStatusStarting{}))
	initLocked(&state.fencedMoveRecovery, map[string]fencedMoveRecoveryState{})
	initLocked(&state.moveRetries, map[string]moveRetryState{})
	initLocked(&state.loginTerminals, map[string]loginInput{})
	initLocked(&state.sessionTerminals, map[string]*sessionTerminalLink{})
	initLocked(&state.workspaceResumeAdmission, map[string]*async.RwLock[struct{}]{})
	startupStop, stopStartup := context.WithCancel(context.Background())
	initLocked(&state.startupPrompts, startupQueues{running: map[string]startupQueue{}, stop: startupStop, stopAll: stopStartup})
	initLocked(&state.startupDeliveryGates, map[string]weak.Pointer[async.Mutex[struct{}]]{})
	initLocked(&state.interruptAdmissions, map[string][]interruptAdmissionEntry{})
	initLocked(&state.borrowerRegistrationGates, map[string]weak.Pointer[async.RwLock[struct{}]]{})
	initLocked(&state.browser, defaultBrowserState())
	return state
}

func (r *RuntimeState) setPreferredProfileSync(profileID string, preferred bool) error {
	err := func() error {
		r.preferredProfileLock.Lock()
		defer r.preferredProfileLock.Unlock()
		if store.DatabaseWriterInstalled() {
			if err := store.SetPreferredProfile(profileID, preferred); err != nil {
				return err
			}
		}
		r.quotaTelemetry.SetPreferredProfile(profileID, preferred)
		return nil
	}()
	if err != nil {
		return err
	}
	r.publishQuotaProjections()
	return nil
}

func (r *RuntimeState) setPreferredProfile(ctx context.Context, profileID string, preferred bool) error {
	_, err := terminalBlocking(ctx, func() (struct{}, error) {
		return struct{}{}, r.setPreferredProfileSync(profileID, preferred)
	})
	return err
}

func (r *RuntimeState) surfacedWeeklyAtFloor(profileID string) bool {
	nowSeconds := int64(core.EpochSeconds())
	board := r.quota.Lock()
	defer r.quota.Unlock()
	report, ok := board.snapshot.Get().Reports[profileID]
	return ok && report.Error == nil && accounts.PrimaryWeeklyAtFloor(&report, nowSeconds)
}

// Expire `profile_id`'s preference only if it is still preferred and its
// currently published surfaced report is still clean and at or below the
// weekly reserve floor. Serialized with manual toggles under
// `preferred_profile_lock` so a delayed expiry never clears a pin restored
// after a weekly reset.
func (r *RuntimeState) expirePreferredProfileSync(profileID string) (bool, error) {
	changed, expired, err := func() (bool, bool, error) {
		r.preferredProfileLock.Lock()
		defer r.preferredProfileLock.Unlock()
		if !r.quotaTelemetry.IsPreferred(profileID) || !r.surfacedWeeklyAtFloor(profileID) {
			return false, false, nil
		}
		if store.DatabaseWriterInstalled() {
			if err := store.SetPreferredProfile(profileID, false); err != nil {
				return false, true, err
			}
		}
		return r.quotaTelemetry.SetPreferredProfile(profileID, false), true, nil
	}()
	if err != nil || !expired {
		return false, err
	}
	if changed {
		r.publishQuotaProjections()
	}
	return changed, nil
}

func (r *RuntimeState) reloadPreferredProfilesFromStore() {
	func() {
		r.preferredProfileLock.Lock()
		defer r.preferredProfileLock.Unlock()
		if store.DatabaseWriterInstalled() {
			profiles, err := store.LoadPreferredProfiles()
			if err != nil {
				slog.Warn("could not load preferred quota profiles", "error", err)
			} else {
				r.quotaTelemetry.ReplacePreferredProfiles(profiles)
			}
		}
	}()
	r.publishQuotaProjections()
}

func (r *RuntimeState) projects() *mjimport.Catalog {
	return r.projectsField
}

func (r *RuntimeState) borrowerRegistrationGate(sessionID string) *async.RwLock[struct{}] {
	type workspaceOwnerID struct {
		id string
		ok bool
	}
	owned := withOwner(r, func(owner *runtimeStateOwner) workspaceOwnerID {
		workspaceOwner, err := owner.controller().State.WorkspaceOwner(sessionID)
		if err != nil {
			return workspaceOwnerID{}
		}
		return workspaceOwnerID{id: workspaceOwner.ID, ok: true}
	})
	if !owned.ok {
		return nil
	}
	gates := r.borrowerRegistrationGates.Lock()
	defer r.borrowerRegistrationGates.Unlock()
	maps.DeleteFunc(*gates, func(_ string, gate weak.Pointer[async.RwLock[struct{}]]) bool { return gate.Value() == nil })
	if existing := (*gates)[owned.id].Value(); existing != nil {
		return existing
	}
	gate := async.NewRwLock(struct{}{})
	(*gates)[owned.id] = weak.Make(gate)
	return gate
}

func (r *RuntimeState) stopViewerBackgroundTask(ctx context.Context, sessionID string, backgroundTaskID string) error {
	handle, err := r.sessionManager.Session(ctx, sessionID)
	if err != nil {
		slog.Warn("could not resolve live session for background-task stop", "session_id", sessionID, "error", err)
		return &BackgroundTaskStopError{Failure: server.BackgroundTaskStopFailureSessionUnavailable}
	}
	if err := handle.Client().StopBackgroundTask(ctx, backgroundTaskID); err != nil {
		slog.Warn("provider rejected background-task stop", "session_id", sessionID, "background_task_id", backgroundTaskID, "error", err)
		return &BackgroundTaskStopError{Failure: server.BackgroundTaskStopFailureProvider}
	}
	return nil
}

func (r *RuntimeState) ProjectCatalog(ctx context.Context, refresh bool, retry bool) (core.ProjectCatalogView, error) {
	if refresh {
		r.projectsField.Request(retry)
	}
	catalog := r.projectsField
	return blocking(ctx, catalog.View)
}

// The review host, for the surfaces that project and resolve reviews.
func (r *RuntimeState) ReviewHost() *reviewhost.TurnReviewHost {
	return &r.reviewHost
}

// Whether `child_id` is still waiting for its review's verdict, so its
// ended turn or recorded handback is not final. Delegation completion,
// parent report reconciliation and the handback tool all ask here. The
// review host owns the answer. A sub-agent no longer requests review, but
// a child launched before that change can still have one open, and it
// must survive a daemon handoff.
//
// While the host is still restoring reviews, or the daemon is stopping,
// a later answer will exist, so the answer is `Unknown` and each caller
// decides how to wait. When the host's startup recovery failed, or its
// task ended while the daemon keeps running, no verdict can arrive in
// this daemon run, and waiting would block the child forever, so the
// review counts as closed.
func (r *RuntimeState) childReview(ctx context.Context, childID string) childReview {
	open, err := r.ReviewHost().HasOpenReview(ctx, childID)
	return childReviewResult(childID, open, err)
}

func (r *RuntimeState) HoldChildSettlement(ctx context.Context, childID string) (childReview, func()) {
	open, release, err := r.ReviewHost().HoldSettlement(ctx, childID)
	return childReviewResult(childID, open, err), release
}

func childReviewResult(childID string, open bool, err error) childReview {
	if err == nil {
		if open {
			return childReviewOpen
		}
		return childReviewClosed
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		slog.Debug("child review query interrupted", "child_session_id", childID, "error", err)
		return childReviewUnknown
	}
	var unknown reviewhost.OpenReviewUnknown
	if !errors.As(err, &unknown) {
		// Not an answer the host can give: treat the review as undecided.
		slog.Warn("could not ask the review host whether the child's review is open", "child_session_id", childID, "error", err)
		return childReviewUnknown
	}
	switch unknown.Kind {
	case reviewhost.OpenReviewUnknownKindNotReady, reviewhost.OpenReviewUnknownKindShuttingDown:
		return childReviewUnknown
	case reviewhost.OpenReviewUnknownKindRecoveryFailed:
		slog.Debug("cannot tell whether the child's review is open; settling it as having none", "child_session_id", childID, "error", unknown.Reason)
		return childReviewClosed
	default:
		slog.Warn("the review host stopped while the daemon runs; settling the child as having no open review", "child_session_id", childID)
		return childReviewClosed
	}
}

// The SessionWiki indexer, for the surfaces and jobs that trigger a sync.
func (r *RuntimeState) Wiki() *history.WikiIndexer {
	return &r.wiki
}

// Search the user's SessionWiki index, with this daemon's own live
// sessions marked so a surface can resume them instead of restoring them.
func (r *RuntimeState) WikiSearch(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error) {
	records := r.sessionRecords()
	var live, active map[string]struct{}
	var scope history.NativeScope
	if len(importable) > 0 && importable[0] != nil {
		scope.Importable = make(map[core.NativeIdentity]bool, len(importable[0]))
		for _, key := range importable[0] {
			scope.Importable[core.NativeIdentityKey(key.Harness, key.NativeID)] = true
		}
	}
	if tab != "" {
		live, active = wikiSessionIDs(records)
		if tab == client.WikiSearchTabImport || tab == client.WikiSearchTabArchived {
			projected := withOwner(r, func(owner *runtimeStateOwner) core.SnapshotMap[string, core.SessionRecord] {
				records := owner.projectedRecords()
				if tab == client.WikiSearchTabImport && scope.Importable == nil {
					scope.LocalCheckoutRoots = core.LocalCheckoutRoots(&owner.controller().State, records)
				}
				return records
			})
			var err error
			scope.Adopted, err = adoptedNativeSessions(ctx, projected)
			if err != nil {
				return client.WikiSearchPage{}, err
			}
		}
	}
	status := r.wiki.Status()
	rows, err := blocking(ctx, func() ([]client.WikiRow, error) {
		return history.QueryRows(ctx, query, limit, records.ContainsKey, live, active, false, userOnly, recent, tab, scope)
	})
	if err != nil {
		return client.WikiSearchPage{}, err
	}
	return client.WikiSearchPage{Rows: rows, Status: status}, nil
}

func wikiSessionIDs(records core.SnapshotMap[string, core.SessionRecord]) (map[string]struct{}, map[string]struct{}) {
	live, active := map[string]struct{}{}, map[string]struct{}{}
	for id, record := range records.All() {
		live[id] = struct{}{}
		if record.State.IsActive() {
			active[id] = struct{}{}
		}
	}
	return live, active
}

// Search the live sessions from the index as it stands.
func (r *RuntimeState) SessionTextSearch(ctx context.Context, query string, userOnly bool) (client.SessionTextSearchPage, error) {
	live := map[string]struct{}{}
	for id := range r.sessionRecords().Keys() {
		live[id] = struct{}{}
	}
	matches, err := blocking(ctx, func() ([]client.SessionTextMatch, error) {
		return history.SessionTextMatches(query, live, userOnly)
	})
	if err != nil {
		return client.SessionTextSearchPage{}, err
	}
	return client.SessionTextSearchPage{Matches: matches}, nil
}

// The markdown briefing for one indexed session, or `None` when the index
// holds no session with that id.
func (r *RuntimeState) WikiBrief(ctx context.Context, wikiID string, maxChars int) (string, bool, error) {
	type brief struct {
		text  string
		found bool
	}
	result, err := blocking(ctx, func() (brief, error) {
		text, found, err := history.Brief(wikiID, maxChars)
		return brief{text: text, found: found}, err
	})
	if err != nil {
		return "", false, err
	}
	return result.text, result.found, nil
}

// The passages of one indexed session that match a query, or `None` when
// the index holds no session with that id.
func (r *RuntimeState) WikiHits(ctx context.Context, wikiID string, query string, contextMessages int, perMessageChars int, userOnly bool) (client.WikiHitTranscript, bool, error) {
	hits, err := blocking(ctx, func() (*client.WikiHitTranscript, error) {
		return history.TranscriptHits(wikiID, query, contextMessages, perMessageChars, userOnly)
	})
	if err != nil || hits == nil {
		return client.WikiHitTranscript{}, false, err
	}
	return *hits, true, nil
}

// What one indexed session is, and what continuing it would mean, or
// `None` when the index holds no session with that id.
func (r *RuntimeState) WikiSession(ctx context.Context, wikiID string) (client.WikiSessionInfo, bool, error) {
	// A session with a record here is one `mj resume` can take; anything
	// else has to be restored or imported first.
	known := r.sessionRecords().ContainsKey
	info, err := blocking(ctx, func() (*client.WikiSessionInfo, error) {
		return history.WikiSession(wikiID, known)
	})
	if err != nil || info == nil {
		return client.WikiSessionInfo{}, false, err
	}
	return *info, true, nil
}

// Admission resolves the directory for the chosen target and owns registration.
func wikiRestoreCreateRequest(request client.WikiRestoreRequest, archived *history.ArchivedSession) (client.CreateSessionRequest, error) {
	project := request.ProjectDirectory
	if project == nil {
		project = archived.ProjectDirectory
	}
	if project == nil {
		return client.CreateSessionRequest{}, core.RefusalUnusablef("name a project directory: the archived session's own project is no longer on this machine")
	}
	title := archived.Title
	return client.CreateSessionRequest{
		WorkspaceID:        request.WorkspaceID,
		ProfileID:          request.ProfileID,
		ProjectDirectory:   project,
		TargetTemplateID:   request.TargetTemplateID,
		AdditionalMounts:   request.AdditionalMounts,
		ResourceAllocation: request.ResourceAllocation,
		Title:              title,
		// The harness names a session after its first message, and the
		// first message here carries the hidden hand-off. Pinning the
		// archived session's own title keeps that text out of every
		// list the session appears in.
		SessionTitleOverride: &title,
	}, nil
}

// Start a new session carrying a hand-off compacted from an archived one.
//
// The session starts like any other; the hand-off is installed in the
// background once the harness is ready, because building it can take
// several summarizer requests and the caller should not hold a socket
// open for them.
// `None` means the index holds no session with that id.
func (r *RuntimeState) RestoreWikiSession(ctx context.Context, request client.WikiRestoreRequest) (client.RegisteredSession, bool, error) {
	archived, err := blocking(ctx, func() (*history.ArchivedSession, error) {
		return history.LoadArchivedSession(request.WikiID)
	})
	if err != nil {
		return client.RegisteredSession{}, false, err
	}
	if archived == nil {
		return client.RegisteredSession{}, false, nil
	}
	create, err := wikiRestoreCreateRequest(request, archived)
	if err != nil {
		return client.RegisteredSession{}, false, err
	}
	commandID, err := core.NewCommandID("startup")
	if err != nil {
		return client.RegisteredSession{}, false, err
	}
	handoff := store.StartupStepEntry{CommandID: commandID, Step: store.StartupStepInstallHandoff{Value: &archived.Snapshot}}
	registered, err := r.startCreateSessionWithDefaults(ctx, create, createDefaultsHarness, handoff)
	if err != nil {
		return client.RegisteredSession{}, false, err
	}
	return registered, true, nil
}

// Every session record, shared with the owner rather than copied.
func (r *RuntimeState) sessionRecords() core.SnapshotMap[string, core.SessionRecord] {
	return withOwner(r, func(owner *runtimeStateOwner) core.SnapshotMap[string, core.SessionRecord] {
		return owner.controller().State.Sessions
	})
}

// Compact an archived transcript and hand it to the new session's harness
// as hidden context for its first prompt, which is what the cross-harness
// resume does with a checkpoint.
func (r *RuntimeState) prepareArchiveHandoff(ctx context.Context, sessionID string, snapshot *core.CanonicalSessionSnapshot) (string, error) {
	type inputs struct {
		config    core.Config
		profileID *string
	}
	held := withOwner(r, func(owner *runtimeStateOwner) inputs {
		ctrl := owner.controller()
		var profileID *string
		if record := ctrl.State.Sessions.GetShared(sessionID); record != nil {
			id := record.LastProfile
			profileID = &id
		}
		return inputs{config: ctrl.Config, profileID: profileID}
	})
	var profile *core.HarnessProfile
	if held.profileID != nil {
		if found, ok := held.config.Profiles[*held.profileID]; ok {
			profile = &found
		}
	}
	contextBytes := mjimport.ProfileHandoffBytes(profile)
	handoff, err := mjimport.BuildHandoffContext(ctx, sessionID, &held.config, snapshot, contextBytes)
	if err != nil {
		return "", fmt.Errorf("compact the archived transcript: %w", err)
	}
	return fmt.Sprintf("%s %s", mjimport.ArchiveHandoffPreamble, handoff), nil
}

func (r *RuntimeState) startupDeliveryGate(sessionID string) *async.Mutex[struct{}] {
	gates := r.startupDeliveryGates.Lock()
	defer r.startupDeliveryGates.Unlock()
	maps.DeleteFunc(*gates, func(_ string, gate weak.Pointer[async.Mutex[struct{}]]) bool { return gate.Value() == nil })
	if existing := (*gates)[sessionID].Value(); existing != nil {
		return existing
	}
	gate := async.NewMutex(struct{}{})
	(*gates)[sessionID] = weak.Make(gate)
	return gate
}

// The lifecycle owner decides admission. The gate orders an admitted submit
// against Move execution, including a Move admitted immediately afterward.
func (r *RuntimeState) startupCanSubmit(sessionID string, moveOrigin *string, operational *core.RelayOperationalState) (bool, error) {
	type verdict struct {
		submit bool
		err    error
	}
	refuse := func(reason string) error {
		return &errorContext{message: fmt.Sprintf("the prompt's Move %s", reason), cause: client.Refused{}}
	}
	answer := withOwner(r, func(owner *runtimeStateOwner) verdict {
		active := owner.lifecycle[sessionID]
		var operation *core.MoveOperation
		if committed := owner.committed(); committed != nil {
			operation = committed.Moves.GetShared(sessionID)
		}
		var currentDestination *core.MoveOperation
		if operation != nil && operation.Phase == core.MovePhaseCompleted {
			if record := owner.controller().State.Sessions.GetShared(sessionID); record != nil &&
				reflect.DeepEqual(record.Target, operation.DestinationTarget) &&
				(record.NativeSessionID == nil) == (operation.DestinationNativeSessionID == nil) &&
				(record.NativeSessionID == nil || *record.NativeSessionID == *operation.DestinationNativeSessionID) {
				currentDestination = operation
			}
		}
		if moveOrigin != nil {
			origin := *moveOrigin
			ownsOrigin := active != nil && active.kind == lifecycleKindMove && active.moveOperationID != nil && *active.moveOperationID == origin
			if active != nil && active.isRunning() {
				if !ownsOrigin {
					return verdict{err: refuse("was superseded")}
				}
				return verdict{}
			}
			if ownsOrigin && !active.control.StoppedForShutdown() {
				failed := false
				if completed, ok := active.phase.(lifecyclePhaseCompleted); ok && completed.value.Err != nil {
					failed = true
				}
				if active.control.cancelAccepted() || failed {
					return verdict{err: refuse("failed or was cancelled")}
				}
			}
			if operation == nil || operation.OperationID != origin {
				return verdict{err: refuse("is missing or was superseded")}
			}
			if operation.Phase.IsActive() {
				return verdict{}
			}
			if operation.Phase != core.MovePhaseCompleted {
				return verdict{err: refuse("failed or was cancelled")}
			}
			if currentDestination == nil {
				return verdict{err: refuse("destination was superseded")}
			}
		} else if (active != nil && active.kind == lifecycleKindMove && active.isRunning()) ||
			(operation != nil && (operation.Phase.IsActive() || operation.QueueAdmissionIncomplete())) {
			return verdict{}
		}
		// Even input queued before Move must wait for its destination actor.
		// Historical failures do not bind ordinary later startup/resume work.
		var expected *string
		if currentDestination != nil {
			expected = currentDestination.DestinationStoreID
		}
		switch {
		case expected != nil && operational != nil:
			return verdict{submit: operational.StoreID != nil && *operational.StoreID == *expected}
		case expected == nil && operational != nil && moveOrigin != nil:
			return verdict{err: refuse("has no verified destination identity")}
		default:
			return verdict{submit: true}
		}
	})
	return answer.submit, answer.err
}

// readySession is a session that can take a startup step, and what its worker
// said when that was decided. The view can stop being current at any time, so
// nothing else about the step may be decided on a later one.
type readySession struct {
	handle      sessionruntime.ManagedSessionHandle
	operational *core.RelayOperationalState
}

// Hold the delivery reservation until worker acceptance, never across the
// wait for a destination to appear. Each attempt uses the current actor.
func (r *RuntimeState) waitForReadySession(ctx context.Context, sessionID string, commandID string, moveOrigin *string) (readySession, *async.Mutex[struct{}], error) {
	const readyWithin = 30 * time.Minute
	deadline := time.Now().Add(readyWithin)
	// One attempt: the delivery gate is held for it, and handed to the caller
	// only with a ready session.
	type attempt struct {
		session readySession
		gate    *async.Mutex[struct{}]
		ready   bool
		// checkDeadline: the attempt found the session not ready yet, so the
		// wait is bounded; a Move still owning the source only waits.
		checkDeadline bool
		// storeOutage: the daemon cannot read its own store, so the session
		// cannot become ready. The session's actor reports that; the wait
		// goes on, and its time starts again when the outage ends.
		storeOutage bool
		// parked: the session has to be started first, without the gate, which
		// a Move that waits for the session's lifecycle may hold.
		parked bool
	}
	for {
		tried, err := func() (attempt, error) {
			gate := r.startupDeliveryGate(sessionID)
			gate.Lock()
			held := true
			defer func() {
				if held {
					gate.Unlock()
				}
			}()
			submit, err := r.startupCanSubmit(sessionID, moveOrigin, nil)
			if err != nil {
				return attempt{}, err
			}
			if !submit {
				// Durable Move ownership also protects the source after restart.
				// Failed Move disposition retires pending work; uncertain
				// delivery retains its identity for explicit recovery.
				gate.Unlock()
				held = false
				current, err := blocking(ctx, func() (*store.StartupDelivery, error) { return store.NextStartupDelivery(sessionID) })
				if err != nil {
					return attempt{}, err
				}
				if current == nil || current.CommandID != commandID || current.Phase == "rejecting" || current.Phase == "cancelling" {
					return attempt{}, &startupQueueChanged{}
				}
				return attempt{}, nil
			}
			destination := r.startupDestination(sessionID)
			switch {
			case !destination.known:
				return attempt{}, fmt.Errorf("session %s disappeared before its hand-off", sessionID)
			case !destination.takesSteps:
				return attempt{}, fmt.Errorf("session %s is %s before its hand-off", sessionID, sessionStateVariantName(destination.state))
			case destination.state == core.SessionStateParked:
				return attempt{parked: true}, nil
			}
			if handle, err := r.sessionManager.Session(ctx, sessionID); err == nil {
				view := handle.View.Borrow()
				if view.Error != nil && view.Error.Kind == wiretypes.ViewErrorKindTargetMissing {
					return attempt{}, fmt.Errorf("session %s lost its target: %s", sessionID, view.Error.Detail())
				}
				if sessionruntime.StoreOutage(view.Error) != nil {
					return attempt{storeOutage: true}, nil
				}
				if view.Connected && view.Snapshot != nil && view.Snapshot.Operational.Get().NativeSessionIsReady() {
					operational := view.Snapshot.Operational.Get()
					submit, err := r.startupCanSubmit(sessionID, moveOrigin, operational)
					if err != nil {
						return attempt{}, err
					}
					if submit {
						held = false
						return attempt{session: readySession{handle: *handle, operational: operational}, gate: gate, ready: true}, nil
					}
				}
			}
			return attempt{checkDeadline: true}, nil
		}()
		if err != nil {
			return readySession{}, nil, err
		}
		if tried.ready {
			return tried.session, tried.gate, nil
		}
		if tried.parked {
			// The queued step itself keeps the session from being parked again.
			started, err := r.unparkSession(ctx, sessionID)
			if err != nil {
				return readySession{}, nil, &startupWakeFailure{cause: err}
			}
			if started {
				continue
			}
			// Another request started it, or an operation such as a close took
			// it, since it was read: the next attempt sees which.
			tried.checkDeadline = true
		}
		if tried.storeOutage {
			deadline = time.Now().Add(readyWithin)
		}
		if tried.checkDeadline && !time.Now().Before(deadline) {
			return readySession{}, nil, fmt.Errorf("session %s was not ready for its hand-off within 30 minutes", sessionID)
		}
		if !sleepUnlessDone(ctx, waitForReadySessionPoll) {
			return readySession{}, nil, ctx.Err()
		}
	}
}

// startupDestination is the session that a queued step is for. takesSteps is
// whether the step can be handed to it now or later; a parked session has to be
// started for that. All of it is read at once, because a session can start
// between two reads.
type startupDestination struct {
	state      core.SessionState
	known      bool
	takesSteps bool
}

func (r *RuntimeState) startupDestination(sessionID string) startupDestination {
	return withOwner(r, func(owner *runtimeStateOwner) startupDestination {
		state, known := owner.sessionState(sessionID)
		takes := false
		switch state {
		case core.SessionStateProvisioning, core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateCheckpointing:
			takes = true
		case core.SessionStateParked:
			// A parked sub-agent is started only by a message from an agent.
			takes = !owner.controller().State.Subagents.ContainsKey(sessionID)
		case core.SessionStateStartupCleanup, core.SessionStateStopped, core.SessionStateClosing, core.SessionStateDestroying,
			core.SessionStateDestroyedWithDataLoss, core.SessionStateLost, core.SessionStateError:
		}
		return startupDestination{state: state, known: known, takesSteps: takes}
	})
}

// Nested in `wait_for_ready_session` in Rust.
const waitForReadySessionPoll time.Duration = 250 * time.Millisecond

// React to the durable outcome of one lifecycle operation.
//
// A session that has just reached `Stopped` is checkpointed and torn
// down, so its transcript is complete and ready to index. This is the one
// place the daemon sees every operation's reloaded durable state.
// Apply a failed create or resume to an unfinished provisioning record.
//
// Both of those operations roll their own record back when they return an
// error, but a task that panics, or one dropped with its runtime, never
// reaches that rollback. The stored result is then the only evidence the
// operation ended, and nothing else owns a `Provisioning` record, so the
// session waits for a provision that will never resume. The operation's
// owner applies the failure here instead. A Disconnected record is failed
// only while its durable create intent still exists.
func (r *RuntimeState) failUnfinishedProvisioning(ctx context.Context, sessionID string, errorArg string) {
	cause := fmt.Sprintf("session provisioning ended without finishing: %s", errorArg)
	applied, err := blocking(ctx, func() (bool, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return false, err
		}
		// The store owns whether provisioning is unfinished. A stale
		// publication must not skip settlement before the operation ran.
		state, ok := durableSessionState(&loaded, sessionID)
		if !ok {
			return false, nil
		}
		if state != core.SessionStateProvisioning && state != core.SessionStateDisconnected {
			return false, nil
		}
		return loaded.FailInterruptedLifecycle(sessionID, cause)
	})
	switch {
	case err != nil:
		slog.Warn("could not record that provisioning ended without finishing", "session_id", sessionID, "error", strings.Join(core.ErrorChain(err), ": "))
	case applied:
		if err := r.ReloadController(ctx); err != nil {
			slog.Warn("could not reload state after recording a failed provision", "session_id", sessionID, "error", strings.Join(core.ErrorChain(err), ": "))
		}
	}
}

// recordLifecycleFailure saves a lifecycle failure on the session and reports
// whether it was saved.
func (r *RuntimeState) recordLifecycleFailure(ctx context.Context, sessionID string, reference string, failure *lifecycleFailure, kind core.SessionFailureKind) bool {
	cause := failure.publicWords(kind.PrefixWords(), reference)
	reason := failure.reason
	applied, err := blocking(ctx, func() (bool, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return false, err
		}
		return loaded.RecordFailedClose(sessionID, kind, cause, reason)
	})
	switch {
	case err != nil:
		slog.Warn("could not record why a close failed", "session_id", sessionID, "error", strings.Join(core.ErrorChain(err), ": "))
	case applied:
		if err := r.ReloadController(ctx); err != nil {
			slog.Warn("could not reload state after recording a failed close", "session_id", sessionID, "error", strings.Join(core.ErrorChain(err), ": "))
		}
		r.publishRevision()
	}
	return err == nil && applied
}

// Retire the public lifecycle failure observed when a new turn started.
// A later failure must survive a delayed background clear.
func (r *RuntimeState) ClearRecordedLifecycleFailure(ctx context.Context, sessionID string, recordedError string) {
	recorded := withOwner(r, func(owner *runtimeStateOwner) bool {
		record := owner.controller().State.Sessions.GetShared(sessionID)
		if record == nil {
			return false
		}
		current, ok := record.PublicError()
		return ok && current == recordedError
	})
	if !recorded {
		return
	}
	cleared, err := blocking(ctx, func() (bool, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return false, err
		}
		return loaded.ClearRecordedLifecycleFailure(sessionID, recordedError)
	})
	switch {
	case err != nil:
		slog.Warn("could not clear a recorded lifecycle failure", "session_id", sessionID, "error", strings.Join(core.ErrorChain(err), ": "))
	case cleared:
		if err := r.ReloadController(ctx); err != nil {
			slog.Warn("could not reload state after clearing a recorded lifecycle failure", "session_id", sessionID, "error", strings.Join(core.ErrorChain(err), ": "))
		}
		r.publishRevision()
	}
}

func (r *RuntimeState) publishRevision() uint64 {
	return r.revisions.publish()
}

func (r *RuntimeState) attachments() *map[string]attachment {
	return r.attachmentsField.Lock()
}

func (r *RuntimeState) pruneDeadClients() {
	attachments := r.attachmentsField.Lock()
	defer r.attachmentsField.Unlock()
	maps.DeleteFunc(*attachments, func(_ string, held attachment) bool { return time.Since(held.renewed) >= attachmentLease })
}

func (r *RuntimeState) workspaceHasActiveResume(workspaceID string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		for _, active := range owner.lifecycle {
			if active.isRunning() && active.resumeWorkspaceID != nil && *active.resumeWorkspaceID == workspaceID {
				return true
			}
		}
		return false
	})
}

func (r *RuntimeState) PublishWebAccess(access client.WebViewerAccess) {
	var status client.WebViewerStatus
	switch access := access.(type) {
	case client.WebViewerAccessStarting:
		status = client.WebViewerStatusStarting{}
	case client.WebViewerAccessReady:
		// API clients wait for this after the daemon answers, so its
		// time after startup is part of every command's.
		slog.Info("the web viewer and API are ready")
		status = client.WebViewerStatusReady{
			ViewerURL:      access.ViewerURL,
			ViewerCode:     access.ViewerCode,
			QrLoginURL:     access.QrLoginURL,
			FallbackReason: access.FallbackReason,
		}
	case client.WebViewerAccessFailed:
		status = client.WebViewerStatusError{Message: fmt.Sprintf("%s Address: %s", access.Message, access.Address)}
	case client.WebViewerAccessUnavailable:
		status = client.WebViewerStatusError{Message: access.Message}
	}
	r.WebViewer.Publish(access)
	r.setPhoneStatus(status)
}

func (r *RuntimeState) setPhoneStatus(status client.WebViewerStatus) {
	*r.phoneStatusField.Lock() = status
	r.phoneStatusField.Unlock()
}

func (r *RuntimeState) phoneStatus() client.WebViewerStatus {
	status := r.phoneStatusField.Lock()
	defer r.phoneStatusField.Unlock()
	return *status
}

func (r *RuntimeState) Revisions() *async.WatchReceiver[uint64] {
	return r.revisions.subscribe()
}

// Read the config the daemon serves right now. A task on a schedule reads
// it again on every tick, so a reload reaches it without a restart.
func (r *RuntimeState) WithConfig(read func(*core.Config) any) any {
	return withOwner(r, func(owner *runtimeStateOwner) any { return read(&owner.controller().Config) })
}

func (r *RuntimeState) WithController(read func(*controller.Controller) any) any {
	return withOwner(r, func(owner *runtimeStateOwner) any { return read(owner.controller()) })
}

func (r *RuntimeState) CreateBundleFromSources(ctx context.Context, sources []string, discovered bool, creation *core.UpgradeWork) (controller.QuickBundleCreation, error) {
	inspect := func(_ context.Context, executor core.CancellableProcessExecutor) (*controller.LaunchProject, error) {
		return controller.PrepareProjectSources(sources, discovered, executor.WithIdentityProbeTimeout(controller.ProjectCatalogNetworkTimeout))
	}
	prepare := func() (*controller.LaunchProject, error) {
		if creation == nil {
			return prepareBeforeAdmission(ctx, r.shutdown, nil, 0, inspect)
		}
		// GitHub already created the repository. The project creation
		// admission owns the rest of the save through handoff.
		executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx).WithShutdownCancellation(r.shutdown)
		project, err := inspect(ctx, executor)
		if err == nil && executor.IsCancelled() {
			return nil, core.ErrOperationCancelled
		}
		return project, err
	}
	for {
		project, err := prepare()
		if err != nil {
			return controller.QuickBundleCreation{}, err
		}
		var created controller.QuickBundleCreation
		err = r.updateBundles(func() (core.Config, error) {
			if creation == nil && ctx.Err() != nil {
				return core.Config{}, ctx.Err()
			}
			var err error
			created, err = project.Persist(creation)
			return created.Config, err
		})
		if !errors.Is(err, controller.ErrProjectNameTaken) {
			return created, err
		}
	}
}

func (r *RuntimeState) RemoveProject(ctx context.Context, bundleID string) error {
	return r.updateBundles(func() (core.Config, error) {
		return controller.RemoveBundle(bundleID)
	})
}

// Change the saved bundles under the daemon's config-mutation coordinator
// and install the exact config the persisted mutation returned. The
// controller helpers also take the cross-process config lock, so a TUI
// transaction cannot race this one while the daemon's other config writers
// are excluded by this mutex. The requests that decide from the saved
// bundles (GET /api/v1/options, preflight, a launch that checks the bundle
// ID) read the daemon's newest view, so the answer here is the save's alone.
func (r *RuntimeState) updateBundles(persist func() (core.Config, error)) error {
	mutation := r.configMutation.Lock()
	defer r.configMutation.Unlock()
	config, err := persist()
	if err != nil {
		return err
	}
	r.configureInactivity(mutation, config.Advanced.AutoAfkMinutes)
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(config)
		return struct{}{}
	})
	held := r.reviewConfig.Lock()
	*held = config.Review
	r.reviewConfig.Unlock()
	r.publishRevision()
	return nil
}

// RefreshWorkspaces wakes subscribers even before the daemon starts
// following the writer. The committed snapshot already holds the listing.
func (r *RuntimeState) RefreshWorkspaces() {
	r.publishRevision()
}

type startupStepWithID = struct {
	V0 string
	V1 store.StartupStep
}

func (r *RuntimeState) queueStartupStepsWithIDs(ctx context.Context, sessionID string, steps []startupStepWithID, groupID *string) error {
	r.startupEnqueue.Lock()
	defer r.startupEnqueue.Unlock()
	return r.queueStartupStepsAdmitted(ctx, sessionID, steps, groupID)
}

// Caller holds startup_enqueue across durable insertion and drain registration.
func (r *RuntimeState) queueStartupStepsAdmitted(ctx context.Context, sessionID string, steps []startupStepWithID, groupID *string) error {
	// A session that takes no steps will never become ready, so queueing
	// would only lose the text later.
	destination := r.startupDestination(sessionID)
	movePrompt := false
	for _, step := range steps {
		if prompt, ok := step.V1.(store.StartupStepPrompt); ok && prompt.MoveOperationID != nil {
			movePrompt = true
		}
	}
	if !(destination.known && movePrompt) {
		submit, err := r.startupCanSubmit(sessionID, nil, nil)
		if err != nil {
			return err
		}
		if submit {
			switch {
			case !destination.known:
				return fmt.Errorf("unknown session %s", sessionID)
			case !destination.takesSteps:
				return fmt.Errorf("session %s is %s; it cannot take a queued prompt", sessionID, sessionStateVariantName(destination.state))
			}
		}
	}
	deliveries := make([]store.StartupDelivery, 0, len(steps))
	for _, step := range steps {
		stepJSON, err := core.SerdeJSON(step.V1)
		if err != nil {
			return err
		}
		deliveries = append(deliveries, store.StartupDelivery{
			SessionID: sessionID,
			CommandID: step.V0,
			StepJSON:  string(stepJSON),
			Phase:     "pending",
			GroupID:   groupID,
		})
	}
	inserted, err := blocking(ctx, func() ([]store.StartupDelivery, error) { return store.EnqueueStartupDeliveries(deliveries) })
	if err != nil {
		return err
	}
	for _, delivery := range inserted {
		r.startPersistedStartupDelivery(delivery.SessionID)
	}
	return nil
}

// Take a queued prompt back before delivery starts. The caller becomes
// its only owner. Once the drain has claimed the step, the prompt is on
// its way to the session and this returns false.
func (r *RuntimeState) withdrawStartupPrompt(ctx context.Context, sessionID string, commandID string) (bool, error) {
	return blocking(ctx, func() (bool, error) { return store.WithdrawStartupPrompt(sessionID, commandID) })
}

func (r *RuntimeState) restoreStartupDeliveries(ctx context.Context) error {
	pruned, err := blocking(ctx, store.PruneSettledStartupDeliveries)
	if err != nil {
		return err
	}
	if pruned > 0 {
		slog.Info("pruned settled startup steps", "rows", pruned)
	}
	deliveries, err := blocking(ctx, store.LoadStartupDeliveries)
	if err != nil {
		return err
	}
	for _, delivery := range deliveries {
		r.startPersistedStartupDelivery(delivery.SessionID)
	}
	return nil
}

// startPersistedStartupDelivery starts the session's queue unless it is
// running or the queues are stopped. A queue only ever runs under the queues'
// stop: the check and the registration share the lock that stopStartupQueues
// fires under, so no queue starts after it.
func (r *RuntimeState) startPersistedStartupDelivery(sessionID string) {
	// Read before the queues' lock, which is never held while taking the
	// owner's: the queue keeps the profile for a record that is gone by the
	// time a refusal settles.
	profile := r.startupProfile(sessionID, "")
	queues := r.startupPrompts.Lock()
	defer r.startupPrompts.Unlock()
	if _, running := queues.running[sessionID]; running || queues.stop.Err() != nil {
		return
	}
	cancelCtx, cancel := context.WithCancel(queues.stop)
	identity := &arcIdentity{}
	// The drain's own database work is never cancelled with the queue: only the
	// waits are, as in Rust, so a settled step reaches the store.
	work := context.WithoutCancel(cancelCtx)
	// One owned task: cancelling and joining it also settles the producer
	// before a cancellation releases its durable command receipts.
	task := core.Spawn(func() *store.StartupAnswer {
		return r.runStartupQueue(work, sessionID, profile, cancelCtx, identity)
	})
	queues.running[sessionID] = startupQueue{identity: identity, cancelCtx: cancelCtx, cancel: cancel, task: task}
}

// stopStartupQueues ends every startup queue and keeps new ones from
// starting; their rows stay for the next daemon. Daemon exit calls it before
// it interrupts the lifecycles, because a queue waits on a session's wake: a
// queue that is stopped first sees its own cancellation before the wake's
// failure, and never takes the interruption for a refusal (#3069).
func (r *RuntimeState) stopStartupQueues() {
	queues := r.startupPrompts.Lock()
	defer r.startupPrompts.Unlock()
	queues.stopAll()
}

// startupRetry counts consecutive failures at one thing: using this daemon's
// own store, or one step of a session's queue.
type startupRetry struct {
	// commandID is empty while the queue itself cannot be read.
	commandID string
	failures  uint32
	lastError string
	lastWords l10n.Message
	// attempts counts the failures to reach the session or its worker, and
	// attemptError is the last of them. Only these use up a step: a store that
	// cannot be read or written proves nothing about the delivery, and could not
	// record that the step was given up either.
	attempts     uint32
	attemptError string
	// sent is whether the worker may have the step: it was claimed for
	// delivery, in this round or by an earlier round or daemon, or it is a
	// child's seeded input. A step still pending has never been sent.
	sent bool
	// uncertain is whether the last failure leaves open that the worker
	// accepted the step. It implies sent.
	uncertain bool
	panicked  bool
	// refusal is why the step will not be delivered, once that is decided.
	// Until its settlement is saved, only the settlement is tried again. A
	// daemon that restarts before then finds the step as unconfirmed as any
	// interrupted delivery, and offers it again under its command ID.
	refusal *startupRefusal
	// accepted is the worker's answer, once it has the step. From then on only
	// saving that answer is tried again.
	accepted *startupAcceptance
}

// heldAnswer is the worker's answer for the step, when it names a turn.
func (r *startupRetry) heldAnswer() *store.StartupAnswer {
	if r.accepted == nil || r.accepted.ordinal == nil {
		return nil
	}
	return &store.StartupAnswer{CommandID: r.commandID, Ordinal: *r.accepted.ordinal}
}

// startupAcceptance is a worker's answer that it has a step; ordinal is nil
// when the step has none.
type startupAcceptance struct{ ordinal *uint64 }

// attempted counts err when it is a failure to reach the session or its
// worker. A waiting handoff is not one: runStartupQueue waits for it to end.
func (r *startupRetry) attempted(err error) {
	if store.IsLocalFailure(err) || isUpgradeHandoffRefusal(err) {
		return
	}
	r.attempts++
	r.attemptError = errorChainText(err)
}

// runStartupQueue is the only owner of retries for a session's durable
// startup steps. It ends when the queue is empty or cancelled. profile is the
// session's profile when the queue started; each round takes the record's
// current one while the record exists. It returns the worker's answer for the
// last step it tried, which a cancellation saves when the queue could not
// (cancelAPIFollowup).
func (r *RuntimeState) runStartupQueue(ctx context.Context, sessionID string, profile string, cancel context.Context, identity *arcIdentity) *store.StartupAnswer {
	backoff := r.startupRetryBackoff
	if backoff == 0 {
		backoff = time.Second
	}
	// A store that fails says nothing about the step, so an outage neither uses
	// up the step's attempts nor forgets what was decided. It lasts until a
	// round ends without a failure of the store.
	var outage, delivery startupRetry
	for {
		failing, report, exhausted := &outage, r.reportStartupOutage, false
		step, err := r.nextStartupStep(ctx, sessionID, cancel)
		if err == nil && step == nil {
			return nil
		}
		// A queue that cannot be read is an outage whatever the error is: a row
		// or a schema that this daemon cannot decode is no local failure.
		outage.commandID = ""
		if err == nil {
			if delivery.commandID != step.CommandID {
				delivery = startupRetry{commandID: step.CommandID}
			}
			delivery.uncertain = false
			attempts := delivery.attempts
			profile = r.startupProfile(sessionID, profile)
			err = r.drainStartupStepRecovering(ctx, sessionID, profile, cancel, step, &delivery)
			outage.commandID = step.CommandID
			if !store.IsLocalFailure(err) {
				failing, report, outage = &delivery, r.reportStartupFailure, startupRetry{}
				exhausted = attempts < startupStepAttempts && delivery.attempts >= startupStepAttempts
			}
		}
		if cancel.Err() != nil {
			r.retireStartupDrain(sessionID, identity)
			return delivery.heldAnswer()
		}
		if err == nil {
			continue
		}
		// A waiting handoff refused the step's session, while this daemon
		// still serves: nothing failed. The step is tried again when the drain
		// lapses because the handoff gave up. A handoff that closes the gate
		// stops this daemon, and the next one delivers the step.
		if isUpgradeHandoffRefusal(err) {
			slog.Debug("startup delivery waits for a daemon upgrade handoff", "session_id", sessionID, "command_id", delivery.commandID)
			if core.UpgradeGate().WaitAfterDraining(cancel) {
				continue
			}
			r.retireStartupDrain(sessionID, identity)
			return delivery.heldAnswer()
		}
		failing.failures++
		failing.lastError = errorChainText(err)
		failing.lastWords = errorChainWords(err)
		report(sessionID, failing)
		// The round after the last attempt settles the step, so it does not wait.
		if exhausted {
			continue
		}
		select {
		case <-cancel.Done():
		case <-time.After(min(backoff<<min(failing.failures-1, 5), 30*time.Second)):
		}
	}
}

// reportStartupOutage reports once that the queue cannot use this daemon's own
// store. Whether the worker has the step is unknown or already decided, so the
// report says nothing about it.
func (r *RuntimeState) reportStartupOutage(sessionID string, outage *startupRetry) {
	if outage.failures > 1 {
		slog.Debug("startup delivery still cannot use the store", "session_id", sessionID, "command_id", outage.commandID, "attempt", outage.failures, "error", outage.lastError)
		return
	}
	r.pushNoticef(sessionID, "Mjolnir cannot use its database: %s. Startup work remains saved for this session and continues when the database works again.", outage.lastError)
	slog.Warn("startup delivery cannot use the store; retrying", "session_id", sessionID, "command_id", outage.commandID, "error", outage.lastError)
}

// reportStartupFailure reports a failing step twice at most: when it first
// fails, and when it is still unfinished after its attempts ran out.
func (r *RuntimeState) reportStartupFailure(sessionID string, retry *startupRetry) {
	reason, words := retry.lastError, retry.lastWords
	switch {
	case retry.failures == 1:
	case retry.failures == startupStepAttempts+1 && retry.uncertain:
		reason = "worker acceptance is still unknown; it will keep reconciling with its original command ID: " + reason
		words = l10n.Msg("worker acceptance is still unknown; it will keep reconciling with its original command ID: %s", words)
	case retry.failures == startupStepAttempts+1:
		slog.Error("startup delivery is blocked; still retrying", "session_id", sessionID, "command_id", retry.commandID, "error", reason)
		return
	default:
		slog.Debug("startup delivery is still paused", "session_id", sessionID, "command_id", retry.commandID, "attempt", retry.failures, "error", reason)
		return
	}
	if retry.sent {
		r.pushNoticef(sessionID, "Startup work remains saved for this session: %s. It has not been restored as an unsent draft because delivery may have been accepted.", words)
	} else {
		r.pushNoticef(sessionID, "Startup work remains saved for this session: %s. It has not been sent yet and will be tried again.", words)
	}
	slog.Warn("durable startup delivery paused; retrying", "session_id", sessionID, "command_id", retry.commandID, "error", reason)
}

func (r *RuntimeState) retireStartupDrain(sessionID string, identity *arcIdentity) {
	queues := r.startupPrompts.Lock()
	defer r.startupPrompts.Unlock()
	if queue, ok := queues.running[sessionID]; ok && queue.identity == identity {
		queue.cancel()
		delete(queues.running, sessionID)
	}
}

type startupEnded struct{ state string }

func (e *startupEnded) Error() string {
	return "the session ended before it took its startup work (" + e.state + ")"
}

// Observe the worker-owned initial queue without resubmitting its input.
// Receipts remain available after a completed child parks or a daemon
// restarts, so bookkeeping never requires restarting that child.
func (r *RuntimeState) observeWorkerStartupStep(ctx context.Context, sessionID string, step store.StartupStep, commandID string) (uint64, bool, error) {
	var key, value string
	var optional bool
	switch typed := step.(type) {
	case store.StartupStepConfigure:
		key, value, optional = typed.Key, typed.Value, typed.Optional
	case store.StartupStepApiPrompt:
		key, value = "prompt", "original brief"
	default:
		return 0, false, errors.New("worker initial input contains a non-input step")
	}
	var rejection l10n.Message
	var confirmed *core.SessionRecord
	backoff := 100 * time.Millisecond
	for {
		// Read the record first so a receipt committed before exit wins.
		snapshot := WithControllerOf(r, func(ctrl *controller.Controller) controller.Controller { return *ctrl })
		record := snapshot.State.Sessions.GetShared(sessionID)
		var state *core.SessionState
		if record != nil {
			state = &record.State
		}
		var ordinal uint64
		var receipt, accepted bool
		switch step.(type) {
		case store.StartupStepConfigure:
			type configResult struct {
				rejection *l10n.Message
				done      bool
			}
			result, err := blocking(ctx, func() (configResult, error) {
				rejection, done, err := store.LoadConfigResult(sessionID, commandID)
				return configResult{rejection: rejection, done: done}, err
			})
			if err != nil {
				return 0, false, err
			}
			if result.done {
				var rejected bool
				rejection, rejected = settleConfigurationResult(sessionID, result.rejection, optional, key, value)
				receipt = !rejected
			}
		case store.StartupStepApiPrompt:
			type acceptance struct {
				ordinal  uint64
				accepted bool
			}
			result, err := blocking(ctx, func() (acceptance, error) {
				ordinal, accepted, err := store.LoadPromptAcceptance(sessionID, commandID)
				return acceptance{ordinal: ordinal, accepted: accepted}, err
			})
			if err != nil {
				return 0, false, err
			}
			ordinal, accepted = result.ordinal, result.accepted
			receipt = accepted
		case store.StartupStepInstallHandoff, store.StartupStepPreparedHandoff, store.StartupStepPrompt, store.StartupStepSessionMessage:
			panic("validated worker input")
		}
		switch core.SeededStartupOf(receipt, state) {
		case core.SeededStartupTaken:
			return ordinal, accepted, nil
		case core.SeededStartupFailed:
			if record.Target != nil && confirmed == nil {
				dead, err := processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (bool, error) {
					if terminated, err := controller.SessionConfirmedTerminatedEc2(record); err != nil || terminated {
						return terminated, err
					}
					return snapshot.WorkerConfirmedDead(sessionID, executor)
				})
				if err != nil {
					return 0, false, err
				}
				if dead {
					// A remote probe can outlast a receipt or a close. Read both
					// again before publishing, using this proof only for this record.
					confirmed = record
					continue
				}
			}
			if record.Target != nil && record != confirmed {
				return 0, false, l10n.NewError("the sub-agent’s worker has not been confirmed dead")
			}

			reason := rejection
			if last := record.LastError; last != nil && *last != "" && *last != reason.English() {
				reason = l10n.Msg("%s", *last)
			}
			if reason.English() == "" {
				reason = l10n.Msg("the worker failed before taking its startup work")
			}
			return 0, false, startupRejection(reason).within(r.startupConfigurationContext(sessionID, key, value))
		case core.SeededStartupEnded:
			name := "gone"
			if record != nil {
				name = sessionStateVariantName(record.State)
			}
			return 0, false, &startupEnded{state: name}
		case core.SeededStartupPending:
			confirmed = nil
		}
		if !sleepUnlessDone(ctx, backoff) {
			return 0, false, ctx.Err()
		}
		backoff = min(backoff*2, time.Second)
	}
}

func (r *RuntimeState) startupConfigurationContext(sessionID string, key string, value string) l10n.Message {
	location := withOwner(r, func(owner *runtimeStateOwner) *l10n.Message {
		ctrl := owner.controller()
		record := ctrl.State.Sessions.GetShared(sessionID)
		if record == nil {
			return nil
		}
		var host *string
		if record.Target != nil {
			storageHost := core.SessionStorageHost(record.Target, sessionID)
			host = &storageHost
		}
		text := l10n.Msg("target %s", record.TargetTemplateID)
		if host != nil {
			text = l10n.Msg("target %s on %s", record.TargetTemplateID, *host)
		}
		return &text
	})
	described := l10n.Msg("target no longer registered")
	if location != nil {
		described = *location
	}
	return l10n.Msg("startup configuration %s=%s for session %s (%s) failed", key, value, sessionID, described)
}

func (r *RuntimeState) runStartupStep(ctx context.Context, sessionID string, handle *sessionruntime.ManagedSessionHandle, step store.StartupStep, commandID string, delivering bool) (uint64, bool, error) {
	switch typed := step.(type) {
	case store.StartupStepInstallHandoff:
		return 0, false, errors.New("archive startup step was not prepared")
	case store.StartupStepPreparedHandoff:
		ordinal, err := handle.Submit(ctx, commandID, core.RelayCommandInstallPromptContext{Text: typed.Text})
		return ordinal, err == nil, err
	case store.StartupStepPrompt:
		prompt := typed.Prompt
		if prompt == nil {
			prompt = []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: typed.Text}}}
		}
		text := typed.Text
		sessionClient := handle.Client()
		ordinal, err := r.submitHumanPrompt(ctx, sessionID, &sessionClient, commandID, prompt, &text, typed.DismissPriorityItem)
		if err != nil {
			return 0, false, err
		}
		return ordinal, true, nil
	case store.StartupStepConfigure:
		sessionClient := handle.Client()
		ordinal, accepted, err := configureStartup(ctx, &sessionClient, commandID, typed.Key, typed.Value, typed.Optional, delivering)
		if err != nil {
			context := r.startupConfigurationContext(sessionID, typed.Key, typed.Value)
			if rejected, ok := errors.AsType[*startupRejected](err); ok {
				return 0, false, rejected.within(context)
			}
			return 0, false, fmt.Errorf("%s: %w", context.English(), err)
		}
		return ordinal, accepted, nil
	case store.StartupStepApiPrompt:
		ordinal, err := r.submitStartupPrompt(ctx, sessionID, handle, typed.Text, nil, commandID)
		if err != nil {
			return 0, false, err
		}
		return ordinal, true, nil
	case store.StartupStepSessionMessage:
		return r.deliverQueuedSessionMessage(ctx, sessionID, handle, step, commandID)
	}
	return 0, false, fmt.Errorf("unknown startup step %T", step)
}

// A peer message held for startup. `Settled` means the row is no longer
// unfinished: it was delivered already, or the sender was told it will
// not be. `Proceed` means the drain should deliver it once the harness
// is ready.
func (r *RuntimeState) settleIfSessionMessageCannotDeliver(ctx context.Context, sessionID string, step *store.StartupDelivery, decoded store.StartupStep) (sessionMessageHold, error) {
	if _, isMessage := decoded.(store.StartupStepSessionMessage); !isMessage {
		return sessionMessageHoldProceed, nil
	}
	exists, err := r.sessionMessageReceiptExists(ctx, sessionID, step.CommandID)
	if err != nil {
		return sessionMessageHoldProceed, err
	}
	if exists {
		if err := r.finishSessionMessageStep(ctx, step.CommandID); err != nil {
			return sessionMessageHoldProceed, err
		}
		return sessionMessageHoldSettled, nil
	}
	reason, blocked, err := r.sessionMessageBlockReason(ctx, sessionID, decoded)
	if err != nil {
		return sessionMessageHoldProceed, err
	}
	if blocked {
		if err := r.reportUndeliveredSessionMessage(ctx, sessionID, decoded, step.CommandID, reason); err != nil {
			return sessionMessageHoldProceed, err
		}
		return sessionMessageHoldSettled, nil
	}
	return sessionMessageHoldProceed, nil
}

func (r *RuntimeState) sessionMessageReceiptExists(ctx context.Context, sessionID string, commandID string) (bool, error) {
	requestID, ok := core.GeneratedPromptSessionMessageTurn.Suffix(commandID)
	if !ok {
		return false, nil
	}
	eventKey := fmt.Sprintf("session-message-%s", requestID)
	return blocking(ctx, func() (bool, error) {
		exists, err := store.MailboxEventExists(eventKey)
		if err != nil || exists {
			return exists, err
		}
		_, accepted, err := store.LoadPromptAcceptance(sessionID, commandID)
		return accepted, err
	})
}

// Why this held message must not be delivered. A session that can still
// start returns `None`. A startup group fails the message only when this
// message queued behind that group.
func (r *RuntimeState) sessionMessageBlockReason(ctx context.Context, sessionID string, step store.StartupStep) (string, bool, error) {
	var statePtr *core.SessionState
	if state, ok := r.SessionState(sessionID); ok {
		statePtr = &state
	}
	if reason, blocked := sessionMessageTerminalReason(statePtr); blocked {
		if record, ok := r.SessionRecord(sessionID); ok && record.LastError != nil {
			return fmt.Sprintf("%s: %s", reason, *record.LastError), true, nil
		}
		return reason, true, nil
	}
	message, isMessage := step.(store.StartupStepSessionMessage)
	if !isMessage || message.WaitedOnGroup == nil {
		return "", false, nil
	}
	groupID := *message.WaitedOnGroup
	type blockReason struct {
		reason  string
		blocked bool
	}
	result, err := blocking(ctx, func() (blockReason, error) {
		steps, err := store.LoadStartupGroup(sessionID, groupID)
		if err != nil {
			return blockReason{}, err
		}
		for _, held := range steps {
			if held.Phase == "failed" {
				if held.Error != nil {
					return blockReason{reason: *held.Error, blocked: true}, nil
				}
				return blockReason{reason: "session startup was rejected", blocked: true}, nil
			}
		}
		return blockReason{}, nil
	})
	if err != nil {
		return "", false, err
	}
	return result.reason, result.blocked, nil
}

func (r *RuntimeState) finishSessionMessageStep(ctx context.Context, commandID string) error {
	_, err := blocking(ctx, func() (struct{}, error) {
		delivery, err := store.LoadStartupDelivery(commandID)
		if err != nil {
			return struct{}{}, err
		}
		switch {
		case delivery != nil && (delivery.Phase == "pending" || delivery.Phase == "delivering"):
			claimed, err := store.ClaimStartupDelivery(commandID)
			if err != nil {
				return struct{}{}, err
			}
			if !claimed {
				return struct{}{}, errors.New("session message delivery was withdrawn")
			}
			if err := store.SetStartupDeliveryAccepted(commandID, nil); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, store.SetStartupDeliveryPhase(commandID, "done", nil)
		case delivery != nil && delivery.Phase == "accepted":
			return struct{}{}, store.SetStartupDeliveryPhase(commandID, "done", nil)
		case delivery != nil && (delivery.Phase == "done" || delivery.Phase == "dismissed"):
			return struct{}{}, nil
		case delivery != nil:
			return struct{}{}, fmt.Errorf("session message step is Some(%q)", delivery.Phase)
		default:
			return struct{}{}, errors.New("session message step is None")
		}
	})
	return err
}

func (r *RuntimeState) reportUndeliveredSessionMessage(ctx context.Context, targetID string, step store.StartupStep, commandID string, reason string) error {
	message, isMessage := step.(store.StartupStepSessionMessage)
	if !isMessage {
		return errors.New("startup step is not a session message")
	}
	targetTitle := targetID
	if record, ok := r.SessionRecord(targetID); ok {
		targetTitle = record.MessageName()
	}
	notice := fmt.Sprintf("Your message to session \"%s\" (%s) was not delivered: %s\n\n%s", targetTitle, targetID, reason, message.Text)
	eventKey := fmt.Sprintf("undelivered-%s", commandID)
	createdAt := core.EpochMillis()
	if createdAt < 0 {
		createdAt = 0
	}
	event := core.MailboxEvent{
		Key:         eventKey,
		Source:      "startup",
		Wake:        true,
		CreatedAtMs: uint64(createdAt),
		Body:        core.MailboxEventBodyPlainText{Text: notice},
	}
	eventJSON, err := core.SerdeJSON(event)
	if err != nil {
		return err
	}
	stored := fmt.Sprintf("the message was not delivered: %s", reason)
	enqueued, err := blocking(ctx, func() (store.Enqueued, error) {
		return store.FailSessionMessageStep(commandID, stored, eventKey, message.SenderID, string(eventJSON))
	})
	if err != nil {
		return err
	}
	if _, gone := enqueued.(store.EnqueuedTargetGone); gone {
		slog.Warn("could not tell the sender its message was not delivered", "sender", message.SenderID, "target_id", targetID)
	}
	return nil
}

// Deliver one held peer message. A protocol-36 worker takes the same
// mailbox event a live session would; an older or unpublished worker
// takes the rendered text as the next turn.
func (r *RuntimeState) deliverQueuedSessionMessage(ctx context.Context, sessionID string, handle *sessionruntime.ManagedSessionHandle, step store.StartupStep, commandID string) (uint64, bool, error) {
	message, isMessage := step.(store.StartupStepSessionMessage)
	if !isMessage {
		return 0, false, errors.New("startup step is not a session message")
	}
	requestID, ok := core.GeneratedPromptSessionMessageTurn.Suffix(commandID)
	if !ok {
		return 0, false, errors.New("session message command id has no request id")
	}
	eventKey := fmt.Sprintf("session-message-%s", requestID)
	event := core.MailboxEvent{
		Key:         eventKey,
		Source:      "session_message",
		Wake:        true,
		CreatedAtMs: message.CreatedAtMs,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: message.SenderID, Title: message.SenderTitle},
			Text: message.Text,
		},
	}
	view := handle.View.Borrow()
	if protocol := store.PublishedWorkerRelayProtocol(view.Snapshot); protocol != nil && *protocol >= core.RelaySessionMessageProtocol {
		eventJSON, err := core.SerdeJSON(event)
		if err != nil {
			return 0, false, err
		}
		enqueued, err := blocking(ctx, func() (store.Enqueued, error) {
			return store.EnqueueTurnMailboxEvent(eventKey, sessionID, string(eventJSON), true)
		})
		if err != nil {
			return 0, false, err
		}
		if _, gone := enqueued.(store.EnqueuedTargetGone); gone {
			return 0, false, fmt.Errorf("session %s no longer exists, so the message was not delivered", sessionID)
		}
		return 0, false, nil
	}
	rendered := core.RenderMailboxEvent(&event)
	ordinal, err := r.submitStartupPrompt(ctx, sessionID, handle, rendered, nil, commandID)
	if err != nil {
		return 0, false, err
	}
	return ordinal, true, nil
}

func (r *RuntimeState) submitHumanPrompt(ctx context.Context, sessionID string, handle *client.SessionHandle, commandID string, prompt []schema.ContentBlock, historyText *string, dismissPriorityItem *string) (uint64, error) {
	if historyText != nil {
		store.EnqueueUserPrompt(sessionID, commandID, *historyText)
	}
	var priorOrdinal uint64
	if view := handle.View(); view.Snapshot != nil {
		priorOrdinal = view.Snapshot.Materialized.AppliedEventOrdinal
	}
	ordinal, err := handle.Submit(ctx, commandID, core.RelayCommandPrompt{Prompt: prompt})
	if err != nil {
		return 0, err
	}
	if dismissPriorityItem != nil && *dismissPriorityItem != "" {
		if err := r.dismissPriorityFollowUp(context.WithoutCancel(ctx), sessionID, *dismissPriorityItem); err != nil {
			slog.Error("the delivered prompt's priority card could not be dismissed", "session_id", sessionID, "item_id", *dismissPriorityItem, "error", errorChainText(err))
			r.pushPublicNoticef(sessionID, "Your quick reply was sent, but the card could not be dismissed. If it is still in Notifications, use Dismiss.")
		}
	}
	if ordinal > priorOrdinal {
		r.ReviewHost().RecordSupervisorCheckin(sessionID)
	}
	return ordinal, nil
}

// Submit one queued prompt and give it the history handling a prompt
// submitted from a live composer gets.
func (r *RuntimeState) submitStartupPrompt(ctx context.Context, sessionID string, handle *sessionruntime.ManagedSessionHandle, text string, prompt *[]schema.ContentBlock, commandID string) (uint64, error) {
	store.EnqueueUserPrompt(sessionID, commandID, text)
	blocks := []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}}
	if prompt != nil {
		blocks = slices.Clone(*prompt)
	}
	ordinal, err := handle.Submit(ctx, commandID, core.RelayCommandPrompt{Prompt: blocks})
	if err != nil {
		return 0, err
	}
	return ordinal, nil
}

func seededStartupGroup(child *core.SubagentMetadata, groupID string) bool {
	return child != nil && groupID == core.GeneratedPromptSubagentSpawnID(child.Kind.StartupRequestKey(child.RequestKey))
}

func (r *RuntimeState) isSeededChildStartup(sessionID string, step *store.StartupDelivery) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		child := owner.controller().State.Subagents.GetShared(sessionID)
		return step.GroupID != nil && seededStartupGroup(child, *step.GroupID)
	})
}

// startupOutcomeUncertain is whether the worker may already have accepted a
// step whose delivery keeps failing. Such a step keeps its identity and
// reconciles until the worker's receipt decides; running out of attempts
// proves no refusal. An optional setting never waits on that: a lost
// acknowledgement settles it at once.
func startupOutcomeUncertain(step *store.StartupDelivery, decoded store.StartupStep) bool {
	if step.Phase != "delivering" {
		return false
	}
	switch typed := decoded.(type) {
	case store.StartupStepPrompt:
		return step.GroupID == nil
	case store.StartupStepConfigure:
		return !typed.Optional
	default:
		return false
	}
}

// startupRefused is whether err is a definite answer that this step will not
// be taken, as opposed to a delivery that failed or was not decided because
// this daemon could not use its own store.
func startupRefused(step *store.StartupDelivery, decoded store.StartupStep, err error) bool {
	if store.IsLocalFailure(err) {
		return false
	}
	if step.GroupID != nil {
		var rejected *startupRejected
		if errors.As(err, &rejected) {
			return true
		}
		_, apiPrompt := decoded.(store.StartupStepApiPrompt)
		if apiPrompt && step.Phase == "delivering" && errors.Is(err, client.Refused{}) {
			// A worker clearing its context can refuse a valid prompt until it is ready.
			var refusalCode sessionruntime.SubmitRefusalCode
			return !errors.As(err, &refusalCode) || refusalCode.Code == core.RelayErrorCodeInvalidRequest
		}
		return false
	}
	if _, isPrompt := decoded.(store.StartupStepPrompt); !isPrompt {
		return false
	}
	var refused client.Refused
	var wake *startupWakeFailure
	// A handoff or a cancelled wake is tried again; any other failure to start
	// the session gives the prompt back to the person.
	wakeFailed := errors.As(err, &wake) && !isUpgradeHandoffRefusal(err) && !errors.Is(err, core.ErrOperationCancelled)
	return wakeFailed || errors.As(err, &refused)
}

// Keep the full diagnostic for the store and the refusal for each reader.
// Both can hold a raw diagnostic: they reach startup_steps.error and
// error_words, which only the terminal that queued a prompt reads, through the
// terminal-operations API, and terminal-only notices. They never reach
// session_notices or a browser.
type startupRefusal struct {
	reason string
	words  l10n.Message
}

func startupRefusalWords(words l10n.Message) startupRefusal {
	return startupRefusal{words.English(), words}
}

func startupRefusalFrom(err error) startupRefusal {
	if rejected, ok := errors.AsType[*startupRejected](err); ok {
		return startupRefusal{errorChainText(err), rejected.words}
	}
	return startupRefusal{errorChainText(err), errorChainWords(err)}
}

// settleRefusedStartupStep ends a step that will not be delivered: an API
// group fails so its client's wait answers, a user's prompt goes back to
// them, a peer message is reported to its sender, and anything else is marked
// failed. decoded is nil when the payload cannot be read.
func (r *RuntimeState) settleRefusedStartupStep(ctx context.Context, sessionID string, step *store.StartupDelivery, decoded store.StartupStep, refusal startupRefusal) error {
	reason, words := refusal.reason, refusal.words
	if step.GroupID != nil {
		return r.rejectStartup(ctx, sessionID, *step.GroupID, refusal)
	}
	switch decoded.(type) {
	case nil, store.StartupStepPrompt:
		refusal, err := blocking(ctx, func() (*store.StartupRefusal, error) {
			return store.RefuseStartupPrompt(step.CommandID, reason, words)
		})
		if err != nil || refusal == nil {
			return err
		}
		r.publishRevision()
		if refusal.Notice == nil {
			break
		}
		// The stored notice is a fixed sentence that the conversation records
		// once a worker can. Attached terminals are told now; a terminal may
		// be told why, so the prompt's return names the refusal.
		if !words.IsZero() {
			r.pushNoticef(sessionID, "Queued prompt not sent. To recover it, open Workspaces and choose Drafts: %s", words)
		} else {
			r.pushNoticeMsg(sessionID, *refusal.Notice.Words)
		}
		spawnPendingNoticeDelivery(r, sessionID)
	case store.StartupStepSessionMessage:
		if err := r.reportUndeliveredSessionMessage(ctx, sessionID, decoded, step.CommandID, reason); err != nil {
			return err
		}
	default:
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.SetStartupDeliveryPhase(step.CommandID, "failed", &reason)
		}); err != nil {
			return err
		}
		r.pushNoticeMsg(sessionID, words)
	}
	return nil
}

// recheckRefusedProfile asks the catalog to discover the session's profile
// again once a required startup setting was refused, or its session ended
// before taking it: a failed child's cleanup can delete its record before the
// worker's refusal is read. The model and effort
// were chosen from the catalog's answer for that profile, so the refusal is
// evidence the answer is out of date. The catalog stays the only owner of
// what a profile offers: it re-probes, and the next placement reads the
// result. Called once per settled step, so a held rejection that retries
// does not probe again.
func (r *RuntimeState) recheckRefusedProfile(sessionID string, profile string, decoded store.StartupStep) {
	if configure, ok := decoded.(store.StartupStepConfigure); !ok || configure.Optional {
		return
	}
	catalog, installed := r.profileCatalog.Get()
	if profile = r.startupProfile(sessionID, profile); installed && profile != "" {
		catalog.Recheck(profile)
	}
}

// startupProfile is the profile the session's record names, or known once
// the record is gone or names none: a failed child's cleanup can delete its
// record before its startup queue settles the refusal that failed it.
func (r *RuntimeState) startupProfile(sessionID string, known string) string {
	if record, found := r.SessionRecord(sessionID); found && record.LastProfile != "" {
		return record.LastProfile
	}
	return known
}

func (r *RuntimeState) isReviewerChild(sessionID string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		child := owner.controller().State.Subagents.GetShared(sessionID)
		return child != nil && child.Kind == core.SubagentKindReviewer
	})
}

func (r *RuntimeState) rejectStartup(ctx context.Context, sessionID string, groupID string, refusal startupRefusal) error {
	if err := r.failStartupGroup(ctx, sessionID, groupID, refusal.reason, &refusal.words); err != nil {
		return err
	}
	slog.Warn("session startup failed", "session_id", sessionID, "reason", refusal.reason)
	r.pushNoticef(sessionID, "Session startup failed: %s", refusal.words)
	return nil
}

// A closed reviewer is reported by ChildEnded, without a refusal.
func (r *RuntimeState) failStartupGroup(ctx context.Context, sessionID, groupID, reason string, refusal *l10n.Message) error {
	child := withOwner(r, func(owner *runtimeStateOwner) *core.SubagentMetadata {
		return owner.controller().State.Subagents.GetShared(sessionID)
	})
	initial := child != nil && (child.Kind == core.SubagentKindReviewer || seededStartupGroup(child, groupID))
	if initial && refusal != nil {
		// Create owns its teardown and can report a reviewer failure itself.
		create := withOwner(r, func(owner *runtimeStateOwner) lifecycleWatch {
			if active, ok := owner.lifecycle[sessionID]; ok && active.kind == lifecycleKindCreate && active.isRunning() {
				return active.result.Clone()
			}
			return nil
		})
		if create != nil {
			if _, err := runtimeStateWaitLifecycleResult(ctx, create); err != nil {
				slog.Debug("the create of the rejected child ended with an error", "session_id", sessionID, "error", err)
			}
		}
	}
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.FailStartupGroup(sessionID, groupID, reason)
	}); err != nil {
		return err
	}
	if initial {
		if child.Kind == core.SubagentKindReviewer {
			if refusal != nil {
				r.reportReviewerStartupRejection(sessionID, *refusal)
			}
		} else if err := r.reconcileParentReports(ctx, child.ParentSessionID); err != nil {
			slog.Warn("could not enqueue the parent's finished child reports after startup failure", "child_session_id", sessionID, "parent_session_id", child.ParentSessionID, "error", errorChainText(err))
		}
	}
	return nil
}

func (r *RuntimeState) reportReviewerStartupRejection(sessionID string, reason l10n.Message) {
	if r.isReviewerChild(sessionID) {
		r.ReviewHost().ChildEnded(sessionID, l10n.Msg("the reviewer's startup failed: %s", reason))
	}
}

// errStartupDrainSlow reports a drain that ended, but only after the bound.
var errStartupDrainSlow = errors.New("a startup prompt delivery task did not stop within 1s; durable work retained")

// Stop every startup queue and wait for its drain to report, so the text
// it holds reaches the database while the writer is still running.
func (r *RuntimeState) cancelAndJoinStartupPrompts(ctx context.Context) error {
	queues := r.startupPrompts.Lock()
	var tasks []*core.JoinHandle[*store.StartupAnswer]
	for sessionID, queue := range queues.running {
		queue.cancel()
		if queue.task != nil {
			tasks = append(tasks, queue.task)
			queue.task = nil
			queues.running[sessionID] = queue
		}
	}
	r.startupPrompts.Unlock()
	deadline := time.Now().Add(time.Second)
	var outcome error
	for _, task := range tasks {
		joinCtx, cancelJoin := context.WithDeadline(ctx, deadline)
		_, err := task.Join(joinCtx)
		cancelJoin()
		var joined error
		switch {
		case err == nil:
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			// The queue's context is already cancelled, so the drain ends at
			// its next wait; wait for it, so the text it holds reaches the
			// database while the writer is still running.
			if _, abortedErr := task.Join(ctx); abortedErr != nil {
				slog.Warn("a startup prompt delivery task ended with an error after it was told to stop", "error", abortedErr)
			}
			joined = errStartupDrainSlow
		default:
			joined = fmt.Errorf("startup prompt delivery task failed: %w", err)
		}
		if outcome == nil {
			outcome = joined
		} else if joined != nil {
			slog.Warn("another startup prompt drain did not stop cleanly", "error", joined)
		}
	}
	return outcome
}

// Whether a child's review is open, as the review host answers it.
type childReview int

const (
	childReviewOpen childReview = iota
	childReviewClosed
	// The host is restoring reviews or the daemon is stopping; ask again.
	childReviewUnknown
)

// Whether the child's finish must wait: an open review, or one the host
// cannot rule out yet.
func (c childReview) holds() bool {
	return c != childReviewClosed
}

func spawnRoleSync(owner *async.Mutex[runtimeStateOwner]) (*async.Unbounded[roleSyncRequest], *core.JoinHandle[struct{}]) {
	requests := async.NewUnbounded[roleSyncRequest]()
	task := core.Spawn(func() struct{} {
		for {
			request, ok := requests.Recv(context.Background())
			if !ok {
				return struct{}{}
			}
			runRoleSyncRequest(owner, request)
		}
	})
	return requests, task
}

// nextStartupStep reads the head of the session's queue. An empty queue ends
// its registration in the same decision and returns nil.
func (r *RuntimeState) nextStartupStep(ctx context.Context, sessionID string, cancel context.Context) (*store.StartupDelivery, error) {
	// Admission orders durable insertion and the empty-queue decision.
	// No pending payload list or notification can lose an earlier row.
	if _, locked := lockUnlessDone(cancel, &r.startupEnqueue); !locked {
		return nil, cancel.Err()
	}
	defer r.startupEnqueue.Unlock()
	step, err := blocking(ctx, func() (*store.StartupDelivery, error) { return store.NextStartupDelivery(sessionID) })
	if err != nil {
		return nil, fmt.Errorf("read the startup queue: %w", err)
	}
	if step == nil {
		queues := r.startupPrompts.Lock()
		if queue, ok := queues.running[sessionID]; ok {
			queue.cancel()
			delete(queues.running, sessionID)
		}
		r.startupPrompts.Unlock()
	}
	return step, nil
}

// drainStartupStep makes one attempt at a step. An error leaves the step in
// the queue, and runStartupQueue decides when to try again. The delivery gate
// it takes is released when the call returns. profile is the session's last
// known profile (startupProfile).
func (r *RuntimeState) drainStartupStep(ctx context.Context, sessionID string, profile string, cancel context.Context, step *store.StartupDelivery, retry *startupRetry) error {
	// Initial worker input is already in the worker's FIFO. This
	// daemon owns only its durable receipt monitoring, including after
	// a fast first turn has finished and the child has parked.
	workerInitial := r.isSeededChildStartup(sessionID, step)
	retry.sent = workerInitial || step.Phase != "pending"
	// These steps are decided. Only their final phase is missing, so they need
	// neither their session nor a readable payload, and are never given up.
	switch step.Phase {
	case "accepted":
		return r.finishStartupStep(ctx, step, "done")
	case "cancelling":
		return r.finishStartupStep(ctx, step, "dismissed")
	}
	refuse := func(decoded store.StartupStep, refusal startupRefusal) error {
		retry.refusal = &refusal
		if err := r.settleRefusedStartupStep(ctx, sessionID, step, decoded, refusal); err != nil {
			return err
		}
		r.recheckRefusedProfile(sessionID, profile, decoded)
		return nil
	}
	decoded, err := store.UnmarshalStartupStep([]byte(step.StepJSON))
	if err != nil {
		// The payload never changes, so no later attempt can read it.
		settleErr := refuse(nil, startupRefusalWords(l10n.Msg("%s", "invalid durable startup step: "+err.Error())))
		if settleErr == nil {
			slog.Error("a saved startup step could not be read; it was given up", "session_id", sessionID, "command_id", step.CommandID, "error", err)
		}
		return settleErr
	}
	if retry.accepted != nil {
		return r.acceptStartupStep(ctx, step, retry)
	}
	if !workerInitial && step.Phase == "rejecting" {
		// Written by builds that refused a step and settled it separately.
		reason := "startup work was refused"
		if step.Error != nil {
			reason = *step.Error
		}
		return refuse(decoded, startupRefusalWords(l10n.Msg("%s", reason)))
	}
	var moveOrigin *string
	if prompt, ok := decoded.(store.StartupStepPrompt); ok {
		moveOrigin = prompt.MoveOperationID
	}
	hold, err := r.settleIfSessionMessageCannotDeliver(ctx, sessionID, step, decoded)
	if err != nil || hold == sessionMessageHoldSettled {
		return err
	}
	if retry.refusal != nil {
		return refuse(decoded, *retry.refusal)
	}
	uncertain := workerInitial || startupOutcomeUncertain(step, decoded)
	if retry.attempts >= startupStepAttempts && !uncertain {
		return refuse(decoded, startupRefusalWords(l10n.Msg("startup delivery gave up after %d attempts: %s", startupStepAttempts, retry.attemptError)))
	}
	var ready *readySession
	if !workerInitial {
		session, gate, err := r.waitForReadySession(cancel, sessionID, step.CommandID, moveOrigin)
		if err != nil {
			var changed *startupQueueChanged
			switch {
			case cancel.Err() != nil:
				return cancel.Err()
			case errors.As(err, &changed):
				return nil
			case step.Phase == "pending" && startupRefused(step, decoded, err):
				return refuse(decoded, startupRefusalFrom(err))
			}
			// The wait may have outlasted a message's session or group.
			if hold, holdErr := r.settleIfSessionMessageCannotDeliver(ctx, sessionID, step, decoded); holdErr != nil || hold == sessionMessageHoldSettled {
				return holdErr
			}
			reason := errorChainText(err)
			if _, failure := blocking(ctx, func() (struct{}, error) {
				return struct{}{}, store.FailUnavailableStartupGroups(sessionID, reason)
			}); failure != nil {
				return fmt.Errorf("record the unavailable startup session: %w", failure)
			}
			retry.attempted(err)
			retry.uncertain = uncertain
			return err
		}
		ready = &session
		defer gate.Unlock()
	}
	commandID := step.CommandID
	if handoff, ok := decoded.(store.StartupStepInstallHandoff); ok {
		text, err := r.prepareArchiveHandoff(cancel, sessionID, handoff.Value)
		if err != nil {
			retry.attempted(err)
			return err
		}
		decoded = store.StartupStepPreparedHandoff{Text: text}
		preparedJSON, err := core.SerdeJSON(decoded)
		if err != nil {
			return err
		}
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.PrepareStartupDelivery(commandID, string(preparedJSON))
		}); err != nil {
			return err
		}
	}
	// A delivering retry may already have been accepted. Only the
	// worker's receipt can decide that case, even if destination
	// capabilities changed in the meantime.
	if prompt, ok := decoded.(store.StartupStepPrompt); ok && step.Phase == "pending" && ready != nil {
		hasImage := slices.ContainsFunc(prompt.Prompt, func(block schema.ContentBlock) bool { return block.Image != nil })
		if hasImage && !ready.operational.AcceptsPromptImages() {
			return refuse(decoded, startupRefusalWords(l10n.Msg("%s", "the destination harness does not support image prompts")))
		}
	}
	claimed, err := blocking(ctx, func() (bool, error) { return store.ClaimStartupDelivery(commandID) })
	if err != nil {
		return err
	}
	// Withdrawn while this drain waited for the harness: the
	// next read sees the step cancelling and settles it.
	if !claimed {
		return nil
	}
	redelivery := step.Phase == "delivering"
	step.Phase = "delivering"
	retry.sent = true
	var ordinal uint64
	var accepted bool
	if workerInitial {
		ordinal, accepted, err = r.observeWorkerStartupStep(cancel, sessionID, decoded, commandID)
	} else {
		ordinal, accepted, err = r.runStartupStep(cancel, sessionID, &ready.handle, decoded, commandID, redelivery)
	}
	var ended *startupEnded
	switch {
	case err == nil:
	case cancel.Err() != nil:
		return cancel.Err()
	case errors.As(err, &ended):
		if err := r.failStartupGroup(ctx, sessionID, *step.GroupID, ended.Error(), nil); err != nil {
			return err
		}
		r.recheckRefusedProfile(sessionID, profile, decoded)
		slog.Info("session ended before startup delivery", "session_id", sessionID, "state", ended.state)
		return nil
	case startupRefused(step, decoded, err):
		return refuse(decoded, startupRefusalFrom(err))
	default:
		retry.uncertain = uncertain
		retry.attempted(err)
		return err
	}
	retry.accepted = &startupAcceptance{}
	if accepted {
		retry.accepted.ordinal = &ordinal
	}
	return r.acceptStartupStep(ctx, step, retry)
}

// acceptStartupStep records that the worker has the step, and finishes it.
// The answer is in retry.accepted until the step's phase holds it.
func (r *RuntimeState) acceptStartupStep(ctx context.Context, step *store.StartupDelivery, retry *startupRetry) error {
	if retry.accepted == nil {
		retry.accepted = &startupAcceptance{}
	}
	ordinal := retry.accepted.ordinal
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.SetStartupDeliveryAccepted(step.CommandID, ordinal)
	}); err != nil {
		return fmt.Errorf("delivery accepted but settlement failed: %w", err)
	}
	// The session's draft may have been cleared.
	r.publishRevision()
	return r.finishStartupStep(ctx, step, "done")
}

// finishStartupStep writes the final phase of a step whose outcome is known.
func (r *RuntimeState) finishStartupStep(ctx context.Context, step *store.StartupDelivery, phase string) error {
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.SetStartupDeliveryPhase(step.CommandID, phase, nil)
	}); err != nil {
		return fmt.Errorf("startup settlement failed: %w", err)
	}
	return nil
}

// drainStartupStepRecovering turns a panic into a failed attempt, as Rust's
// `catch_unwind` does. The step's first panic is logged with its stack.
func (r *RuntimeState) drainStartupStepRecovering(ctx context.Context, sessionID string, profile string, cancel context.Context, step *store.StartupDelivery, retry *startupRetry) (err error) {
	defer func() {
		if panicked := async.CapturePanic(recover()); panicked != nil {
			if !retry.panicked {
				retry.panicked = true
				slog.Error("the startup delivery task panicked", "session_id", sessionID, "command_id", retry.commandID, "panic", panicked.Error(), "stack", panicked.Stack)
			}
			err = errors.New("the startup delivery task panicked")
			retry.attempted(err)
		}
	}()
	return r.drainStartupStep(ctx, sessionID, profile, cancel, step, retry)
}

// errorChainText is anyhow's `{:#}`: the error and its causes.
func errorChainText(err error) string {
	return strings.Join(core.ErrorChain(err), ": ")
}

// errorChainWords is errorChainText for a notice each reader's language words:
// the words of the refusal err carries, which say what the person can do, and
// otherwise the English chain. Log errorChainText beside it, which keeps every
// cause.
func errorChainWords(err error) l10n.Message {
	refusal, _ := core.RefusalOf(err)
	return refusalOrDetail(&refusal, errorChainText(err))
}

func refusalOrDetail(refusal *core.Refusal, detail string) l10n.Message {
	if refusal != nil && !refusal.Words().IsZero() {
		return refusal.Words()
	}
	return l10n.Msg("%s", detail)
}

// initLocked sets what a lock guards before the lock is shared.
func initLocked[T any](m *async.Mutex[T], value T) {
	slot := m.Lock()
	*slot = value
	m.Unlock()
}

// lockUnlessDone takes the lock and returns the value it guards, or gives up
// as soon as ctx ends (tokio's biased `select!` between `cancelled()` and
// `lock()`). A lock acquired after the caller gave up is released at once.
func lockUnlessDone[T any](ctx context.Context, m *async.Mutex[T]) (*T, bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	var held *T
	acquired := make(chan struct{})
	go func() {
		held = m.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
		if ctx.Err() != nil {
			m.Unlock()
			return nil, false
		}
		return held, true
	case <-ctx.Done():
		go func() {
			<-acquired
			m.Unlock()
		}()
		return nil, false
	}
}

// sessionStateVariantName is Rust's `{:?}` of a SessionState: the variant name.
func sessionStateVariantName(state core.SessionState) string {
	var name strings.Builder
	for _, part := range strings.Split(string(state), "-") {
		if part != "" {
			name.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return name.String()
}

// BackgroundTaskStopError is the error of a refused background-task stop; the
// surface answers by its Failure.
type BackgroundTaskStopError struct {
	Failure server.BackgroundTaskStopFailure
}

func (e *BackgroundTaskStopError) Error() string {
	switch e.Failure {
	case server.BackgroundTaskStopFailureSessionUnavailable:
		return "the session is unavailable"
	case server.BackgroundTaskStopFailureProvider:
		return "the provider rejected the stop"
	default:
		return "the stop task failed"
	}
}

// WithConfigOf is [`RuntimeState.WithConfig`] with a typed result.
func WithConfigOf[T any](r *RuntimeState, read func(*core.Config) T) T {
	return withOwner(r, func(owner *runtimeStateOwner) T { return read(&owner.controller().Config) })
}

// WithControllerOf is [`RuntimeState.WithController`] with a typed result.
func WithControllerOf[T any](r *RuntimeState, read func(*controller.Controller) T) T {
	return withOwner(r, func(owner *runtimeStateOwner) T { return read(owner.controller()) })
}

// runRoleSyncRequest persists one accepted role-assignment snapshot and
// answers its acknowledgement; the admission it holds ends after SQLite
// answered. A panic ends the request like a dropped one: no acknowledgement,
// no admission held.
func runRoleSyncRequest(owner *async.Mutex[runtimeStateOwner], request roleSyncRequest) {
	defer func() {
		if panicked := async.CapturePanic(recover()); panicked != nil {
			slog.Warn("role assignment sync task failed", "panic", panicked.Error(), "stack", panicked.Stack)
			if request.ack != nil {
				request.ack.Drop()
			}
			request.admission.Release()
		}
	}()
	// Held until SQLite answers: released at the end of this function, after
	// the write below has finished.
	defer request.admission.Release()
	_, writeErr := store.SyncRoleAssignmentSnapshot(&request.snapshot, request.observedAtMs)
	if writeErr != nil {
		slog.Warn("could not persist role assignments", "error", writeErr)
		// A failed write must not swallow the transition: forget the snapshot
		// unless a newer one already replaced it, so the next install retries
		// persistence.
		held := owner.Lock()
		held.invalidateRoleSnapshot(&request.snapshot)
		owner.Unlock()
	}
	if request.ack != nil {
		var outcome async.Result[struct{}]
		if writeErr != nil {
			outcome.Err = errors.New(writeErr.Error())
		}
		request.ack.Send(outcome)
	}
}

// goLogged runs work on its own goroutine, as Rust's `spawn` does, and logs a
// panic instead of losing it: nothing joins these tasks, so a failure that
// is not reported here is not reported at all.
func goLogged(what string, work func()) {
	go func() {
		defer func() {
			if panicked := async.CapturePanic(recover()); panicked != nil {
				slog.Error("a background task panicked", "task", what, "panic", panicked.Error(), "stack", panicked.Stack)
			}
		}()
		work()
	}()
}
