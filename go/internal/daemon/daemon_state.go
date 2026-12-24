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
	"runtime/debug"
	"slices"
	"strings"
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
func newRuntimeState(sessionManager sessionruntime.SessionManagerControl, controllerArg controller.Controller, sessionGate *core.RecoveryGate, workerUpgradeObserver *WorkerUpgradeObserver, workspaces []core.WorkspaceRecord) (*RuntimeState, iter.Seq[*core.SessionRecord]) {
	return newRuntimeStateWithWorkspaceListing(sessionManager, controllerArg, sessionGate, workerUpgradeObserver, store.WorkspaceListing{Workspaces: workspaces})
}

func newRuntimeStateWithWorkspaceListing(sessionManager sessionruntime.SessionManagerControl, controllerArg controller.Controller, sessionGate *core.RecoveryGate, workerUpgradeObserver *WorkerUpgradeObserver, workspaces store.WorkspaceListing) (*RuntimeState, iter.Seq[*core.SessionRecord]) {
	state := runtimeStateNewWithWorkspaceListingAndControllerLoader(sessionManager, controllerArg, sessionGate, workerUpgradeObserver, workspaces, controller.ControllerLoad)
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
func runtimeStateNewWithControllerLoader(sessionManager sessionruntime.SessionManagerControl, controllerArg controller.Controller, sessionGate *core.RecoveryGate, workerUpgradeObserver *WorkerUpgradeObserver, workspaces []core.WorkspaceRecord, controllerLoader func() (controller.Controller, error)) *RuntimeState {
	return runtimeStateNewWithWorkspaceListingAndControllerLoader(sessionManager, controllerArg, sessionGate, workerUpgradeObserver, store.WorkspaceListing{Workspaces: workspaces}, controllerLoader)
}

func runtimeStateNewWithWorkspaceListingAndControllerLoader(sessionManager sessionruntime.SessionManagerControl, controllerArg controller.Controller, sessionGate *core.RecoveryGate, workerUpgradeObserver *WorkerUpgradeObserver, workspaces store.WorkspaceListing, controllerLoader func() (controller.Controller, error)) *RuntimeState {
	// Revisions are opaque cursors, so give every daemon incarnation a
	// fresh high-water mark. Clients that survive a daemon restart must
	// never wait on, or render, a cursor from the previous process as if
	// it belonged to the new feed.
	initialRevision := uint64(1)
	if micros := time.Now().UnixMicro(); micros >= 0 {
		initialRevision = uint64(micros)
	}
	revisions := newRuntimeRevisions(initialRevision)
	workspacesTx, workspacesReceiver := async.NewWatch(workspaces)
	workspacesReceiver.Close()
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
	runtimeOwner := newRuntimeStateOwner(controllerArg, func(child string, reason string) {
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
		launchID:              nil,
		WebViewer:             NewViewerControl(),
		revisions:             revisions,
		workspacesTx:          workspacesTx,
		sessionManager:        sessionManager,
		ownerField:            owner,
		rejectedLogins:        &sessionruntime.DeliveryRegistry{},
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
	state.rejectedLogins.Logins.OnChange = state.mailboxWake.wakeUnchecked
	state.nextNoticeID.Store(1)
	*state.configMutation.Lock() = clock
	state.configMutation.Unlock()
	// Every map the daemon keys by session starts empty, so a writer never
	// meets a nil map.
	initLocked(&state.attachmentsField, map[string]attachment{})
	initLocked(&state.phoneStatusField, client.WebViewerStatus(client.WebViewerStatusStarting{}))
	initLocked(&state.fencedMoveRecovery, map[string]fencedMoveRecoveryState{})
	initLocked(&state.sourceStopRecovery, map[string]sourceStopRecoveryState{})
	initLocked(&state.loginTerminals, map[string]loginInput{})
	initLocked(&state.sessionTerminals, map[string]*sessionTerminalLink{})
	initLocked(&state.workspaceResumeAdmission, map[string]*async.RwLock[struct{}]{})
	initLocked(&state.startupPrompts, map[string]startupQueue{})
	initLocked(&state.startupDeliveryGates, map[string]weak.Pointer[async.Mutex[struct{}]]{})
	initLocked(&state.interruptAdmissions, map[string][]interruptAdmissionEntry{})
	initLocked(&state.borrowerRegistrationGates, map[string]weak.Pointer[async.RwLock[struct{}]]{})
	initLocked(&state.containerReservations, map[string]containerCapacityReservation{})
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
	if err == nil {
		if open {
			return childReviewOpen
		}
		return childReviewClosed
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

// Start a new session carrying a hand-off compacted from an archived one.
//
// The session starts like any other; the hand-off is installed in the
// background once the harness is ready, because building it can take
// several summarizer requests and the caller should not hold a socket
// open for them.
// `None` means the index holds no session with that id.
func (r *RuntimeState) RestoreWikiSession(ctx context.Context, request client.WikiRestoreRequest, cancellation context.Context) (client.RegisteredSession, bool, error) {
	archived, err := blocking(ctx, func() (*history.ArchivedSession, error) {
		return history.LoadArchivedSession(request.WikiID)
	})
	if err != nil {
		return client.RegisteredSession{}, false, err
	}
	if archived == nil {
		return client.RegisteredSession{}, false, nil
	}
	var projectDirectory string
	switch {
	case request.ProjectDirectory != nil:
		projectDirectory = *request.ProjectDirectory
	case archived.ProjectDirectory != nil:
		projectDirectory = *archived.ProjectDirectory
	default:
		return client.RegisteredSession{}, false, errors.New("name a project directory: the archived session's own project is no longer on this machine")
	}
	bundleID, err := blocking(ctx, func() (string, error) {
		created, err := controller.CreateBundleFromSources([]string{projectDirectory})
		if err != nil {
			return "", err
		}
		return created.BundleID, nil
	})
	if err != nil {
		return client.RegisteredSession{}, false, fmt.Errorf("find or create a bundle for the restored session's project: %w", err)
	}
	// Resolve the size default only now that the bundle is identified, so
	// a configured bundle's own default governs ahead of the target's.
	// An explicit allocation in the request still wins.
	allocation, err := r.wikiRestoreAllocation(ctx, request, bundleID)
	if err != nil {
		return client.RegisteredSession{}, false, err
	}
	// Keep queued user prompts behind the archive context even if another
	// client observes the newly registered session before this call returns.
	r.startupEnqueue.Lock()
	defer r.startupEnqueue.Unlock()
	title := archived.Title
	create := client.CreateSessionRequest{
		WorkspaceID:        request.WorkspaceID,
		ProfileID:          request.ProfileID,
		BundleID:           bundleID,
		ProjectDirectory:   &projectDirectory,
		TargetTemplateID:   request.TargetTemplateID,
		AdditionalMounts:   request.AdditionalMounts,
		ResourceAllocation: allocation,
		Title:              title,
		// The harness names a session after its first message, and the
		// first message here carries the hidden hand-off. Pinning the
		// archived session's own title keeps that text out of every
		// list the session appears in.
		SessionTitleOverride: &title,
	}
	registered, err := r.startCreateSessionWithDefaults(ctx, create, createDefaultsHarness)
	if err != nil {
		return client.RegisteredSession{}, false, err
	}
	sessionID := registered.Session.ID
	// The hand-off rides the session's startup queue so that a prompt
	// typed while the session starts is submitted after the hand-off it
	// is supposed to read, not before it.
	commandID, err := core.NewCommandID("startup")
	if err != nil {
		return client.RegisteredSession{}, false, err
	}
	snapshot := archived.Snapshot
	if err := r.queueStartupStepsAdmitted(ctx, sessionID, []struct {
		V0 string
		V1 store.StartupStep
	}{{commandID, store.StartupStepInstallHandoff{Value: &snapshot}}}, nil, cancellation); err != nil {
		return client.RegisteredSession{}, false, err
	}
	return registered, true, nil
}

// wikiRestoreAllocation is the size a restored session starts with: the
// request's explicit allocation when it gives one, otherwise the default
// resolved through the one resolver from the identified bundle's
// configured size, the target's configured size, the host's remembered
// size and the host's latest totals. Nil for a target with no container
// default (bare), as before.
func (r *RuntimeState) wikiRestoreAllocation(ctx context.Context, request client.WikiRestoreRequest, bundleID string) (core.SessionResourceAllocation, error) {
	if request.ResourceAllocation != nil {
		return request.ResourceAllocation, nil
	}
	limits := r.containerHostLimits(request.TargetTemplateID)
	return blocking(ctx, func() (core.SessionResourceAllocation, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		target, found := loaded.Config.Targets[request.TargetTemplateID]
		if !found {
			return nil, nil
		}
		return controller.DefaultContainerAllocation(&loaded.State, target, loaded.Config.BundleContainerSize(bundleID), limits), nil
	})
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
		return &errorContext{message: fmt.Sprintf("the prompt's Move %s; input returned to your draft", reason), cause: client.Refused{}}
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

// Hold the delivery reservation until worker acceptance, never across the
// wait for a destination to appear. Each attempt uses the current actor.
func (r *RuntimeState) waitForReadySession(ctx context.Context, sessionID string, commandID string, moveOrigin *string) (sessionruntime.ManagedSessionHandle, *async.Mutex[struct{}], error) {
	deadline := time.Now().Add(30 * time.Minute)
	// One attempt: the delivery gate is held for it, and handed to the caller
	// only with a ready session.
	type attempt struct {
		handle sessionruntime.ManagedSessionHandle
		gate   *async.Mutex[struct{}]
		ready  bool
		// checkDeadline: the attempt found the session not ready yet, so the
		// wait is bounded; a Move still owning the source only waits.
		checkDeadline bool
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
			state, known := r.SessionState(sessionID)
			switch {
			case !known:
				return attempt{}, fmt.Errorf("session %s disappeared before its hand-off", sessionID)
			case r.parkedTopLevel(sessionID):
				return attempt{parked: true}, nil
			case state != core.SessionStateProvisioning && state != core.SessionStateRunning &&
				state != core.SessionStateDisconnected && state != core.SessionStateCheckpointing:
				return attempt{}, fmt.Errorf("session %s is %s before its hand-off", sessionID, sessionStateVariantName(state))
			}
			if handle, err := r.sessionManager.Session(ctx, sessionID); err == nil {
				view := handle.View.Borrow()
				if view.Error != nil && view.Error.Kind == wiretypes.ViewErrorKindTargetMissing {
					return attempt{}, fmt.Errorf("session %s lost its target: %s", sessionID, view.Error.Detail())
				}
				if view.Connected && view.Snapshot != nil && view.Snapshot.Operational.Get().NativeSessionIsReady() {
					operational := view.Snapshot.Operational.Get()
					submit, err := r.startupCanSubmit(sessionID, moveOrigin, operational)
					if err != nil {
						return attempt{}, err
					}
					if submit {
						held = false
						return attempt{handle: *handle, gate: gate, ready: true}, nil
					}
				}
			}
			return attempt{checkDeadline: true}, nil
		}()
		if err != nil {
			return sessionruntime.ManagedSessionHandle{}, nil, err
		}
		if tried.ready {
			return tried.handle, tried.gate, nil
		}
		if tried.parked {
			// The queued step itself keeps the session from being parked again.
			started, err := r.unparkSession(ctx, sessionID)
			if err != nil {
				return sessionruntime.ManagedSessionHandle{}, nil, &startupWakeFailure{cause: err}
			}
			if started {
				continue
			}
			// An operation such as a close owns the session. Its end is waited
			// for like that of any other.
			tried.checkDeadline = true
		}
		if tried.checkDeadline && !time.Now().Before(deadline) {
			return sessionruntime.ManagedSessionHandle{}, nil, fmt.Errorf("session %s was not ready for its hand-off within 30 minutes", sessionID)
		}
		if !sleepUnlessDone(ctx, waitForReadySessionPoll) {
			return sessionruntime.ManagedSessionHandle{}, nil, ctx.Err()
		}
	}
}

// parkedTopLevel is whether the session is parked and a person's input may start
// it. A parked sub-agent is started only by a message from an agent.
func (r *RuntimeState) parkedTopLevel(sessionID string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		record := owner.controller().State.Sessions.GetShared(sessionID)
		return record != nil && record.State == core.SessionStateParked && !owner.controller().State.Subagents.ContainsKey(sessionID)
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

func (r *RuntimeState) recordLifecycleFailure(ctx context.Context, sessionID string, reference string, failure *lifecycleFailure, kind core.SessionFailureKind) {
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

func (r *RuntimeState) workspaces() *async.WatchReceiver[store.WorkspaceListing] {
	return r.workspacesTx.Subscribe()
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

// Create a bundle under the daemon's config-mutation coordinator. The
// controller helper also takes the cross-process config lock, so a TUI
// transaction cannot race this one while the daemon's other config
// writers are excluded by this mutex.
func (r *RuntimeState) CreateQuickBundle(ctx context.Context, source string) (controller.QuickBundleCreation, error) {
	mutation := r.configMutation.Lock()
	defer r.configMutation.Unlock()
	created, err := controller.CreateQuickBundle(source)
	if err != nil {
		return controller.QuickBundleCreation{}, err
	}
	r.configureInactivity(mutation, created.Config.Advanced.AutoAfkMinutes)
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(created.Config)
		return struct{}{}
	})
	r.publishRevision()
	return created, nil
}

// Persist exactly the picker-selected repository set under the same
// config-mutation coordinator as legacy quick-bundle creation.
func (r *RuntimeState) CreateBundleFromSources(ctx context.Context, sources []string, discovered bool) (controller.QuickBundleCreation, error) {
	mutation := r.configMutation.Lock()
	defer r.configMutation.Unlock()
	created, err := controller.PersistProjectSources(sources, discovered)
	if err != nil {
		return controller.QuickBundleCreation{}, err
	}
	r.configureInactivity(mutation, created.Config.Advanced.AutoAfkMinutes)
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(created.Config)
		return struct{}{}
	})
	r.publishRevision()
	return created, nil
}

// Remove a saved project under the daemon's config-mutation coordinator,
// then publish the exact config returned by the persisted mutation.
func (r *RuntimeState) RemoveProject(ctx context.Context, bundleID string) error {
	inactivity := r.configMutation.Lock()
	defer r.configMutation.Unlock()
	config, err := controller.RemoveBundle(bundleID)
	if err != nil {
		return err
	}
	r.configureInactivity(inactivity, config.Advanced.AutoAfkMinutes)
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

// Hand a changed workspace list to the terminal clients and the web viewer.
func (r *RuntimeState) publishWorkspaces(workspaces store.WorkspaceListing) {
	r.workspacesTx.SendReplace(workspaces)
	r.publishRevision()
}

func (r *RuntimeState) refreshWorkspaces(ctx context.Context) error {
	// Keep the read and publication together: a delayed read must not
	// publish an older list after a newer removal has been published.
	r.workspaceRefresh.Lock()
	defer r.workspaceRefresh.Unlock()
	workspaces, err := store.ListWorkspacesListing()
	if err != nil {
		return err
	}
	r.publishWorkspaces(workspaces)
	return nil
}

func (r *RuntimeState) queueStartupStepsWithIDs(ctx context.Context, sessionID string, steps []struct {
	V0 string
	V1 store.StartupStep
}, groupID *string, cancellation context.Context) error {
	r.startupEnqueue.Lock()
	defer r.startupEnqueue.Unlock()
	return r.queueStartupStepsAdmitted(ctx, sessionID, steps, groupID, cancellation)
}

// Caller holds startup_enqueue across durable insertion and drain registration.
func (r *RuntimeState) queueStartupStepsAdmitted(ctx context.Context, sessionID string, steps []struct {
	V0 string
	V1 store.StartupStep
}, groupID *string, cancellation context.Context) error {
	// The same set `wait_for_ready_session` accepts: anything else will
	// never become ready, so queueing would only lose the text later.
	state, known := r.SessionState(sessionID)
	movePrompt := false
	for _, step := range steps {
		if prompt, ok := step.V1.(store.StartupStepPrompt); ok && prompt.MoveOperationID != nil {
			movePrompt = true
		}
	}
	if !(known && movePrompt) {
		submit, err := r.startupCanSubmit(sessionID, nil, nil)
		if err != nil {
			return err
		}
		if submit {
			switch {
			case r.parkedTopLevel(sessionID):
			case known && (state == core.SessionStateProvisioning || state == core.SessionStateRunning ||
				state == core.SessionStateDisconnected || state == core.SessionStateCheckpointing):
			case known:
				return fmt.Errorf("session %s is %s; it cannot take a queued prompt", sessionID, sessionStateVariantName(state))
			default:
				return fmt.Errorf("unknown session %s", sessionID)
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
		r.startPersistedStartupDelivery(delivery, cancellation)
	}
	return nil
}

// Take a queued prompt back before delivery starts. The caller becomes
// its only owner. Once the drain has claimed the step, the prompt is on
// its way to the session and this returns false.
func (r *RuntimeState) withdrawStartupPrompt(ctx context.Context, sessionID string, commandID string) (bool, error) {
	return blocking(ctx, func() (bool, error) { return store.WithdrawStartupPrompt(sessionID, commandID) })
}

func (r *RuntimeState) restoreStartupDeliveries(ctx context.Context, cancellation context.Context) error {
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
		r.startPersistedStartupDelivery(delivery, cancellation)
	}
	return nil
}

func (r *RuntimeState) startPersistedStartupDelivery(delivery store.StartupDelivery, cancellation context.Context) {
	sessionID := delivery.SessionID
	queues := r.startupPrompts.Lock()
	defer r.startupPrompts.Unlock()
	if _, running := (*queues)[sessionID]; running {
		return
	}
	cancelCtx, cancel := context.WithCancel(cancellation)
	identity := &arcIdentity{}
	// The drain's own database work is never cancelled with the queue: only the
	// waits are, as in Rust, so a settled step reaches the store.
	work := context.WithoutCancel(cancellation)
	// One owned task: cancelling and joining it also settles the producer
	// before a cancellation releases its durable command receipts.
	task := core.Spawn(func() struct{} {
		initialBackoff := r.startupRetryBackoff
		if initialBackoff == 0 {
			initialBackoff = time.Second
		}
		backoff := initialBackoff
		failedRounds := uint32(0)
		for {
			r.drainStartupQueueRecovering(work, sessionID, cancelCtx)
			if cancelCtx.Err() != nil {
				r.retireStartupDrain(sessionID, identity)
				return struct{}{}
			}
			if !r.startupDrainRegistered(sessionID, identity) {
				return struct{}{}
			}
			// The queue is still registered because this round failed.
			failedRounds++
			if failedRounds >= startupStepAttempts {
				r.abandonStartupStep(work, sessionID)
				failedRounds = 0
				backoff = initialBackoff
			}
			select {
			case <-cancelCtx.Done():
				r.retireStartupDrain(sessionID, identity)
				return struct{}{}
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
		}
	})
	(*queues)[sessionID] = startupQueue{identity: identity, cancelCtx: cancelCtx, cancel: cancel, task: task}
}

func (r *RuntimeState) retireStartupDrain(sessionID string, identity *arcIdentity) {
	queues := r.startupPrompts.Lock()
	defer r.startupPrompts.Unlock()
	if queue, ok := (*queues)[sessionID]; ok && queue.identity == identity {
		queue.cancel()
		delete(*queues, sessionID)
	}
}

// Wait for the session's harness, then carry out its queued steps in
// order. Failure leaves the durable queue intact; accepted commands use
// retained worker receipts so restart can safely reconcile lost replies.
func (r *RuntimeState) drainStartupQueue(ctx context.Context, sessionID string, cancel context.Context) {
	for r.drainStartupStep(ctx, sessionID, cancel) {
	}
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
	failure := func(reason string) error {
		return &startupRejected{Value: fmt.Sprintf("%s: %s", r.startupConfigurationContext(sessionID, key, value), reason)}
	}
	backoff := 100 * time.Millisecond
	for {
		switch step.(type) {
		case store.StartupStepConfigure:
			type configResult struct {
				rejection *string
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
				if reason, rejected := settleConfigurationResult(sessionID, result.rejection, optional, key, value); rejected {
					return 0, false, failure(reason)
				}
				return 0, false, nil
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
			if result.accepted {
				if _, err := blocking(ctx, func() (struct{}, error) {
					return struct{}{}, store.RecordSubagentPrompt(sessionID, result.ordinal)
				}); err != nil {
					return 0, false, err
				}
				return result.ordinal, true, nil
			}
		case store.StartupStepInstallHandoff, store.StartupStepPreparedHandoff, store.StartupStepPrompt, store.StartupStepSessionMessage:
			panic("validated worker input")
		}
		state, known := r.SessionState(sessionID)
		var statePtr *core.SessionState
		if known {
			statePtr = &state
		}
		if core.StartupWorkerIsTerminal(statePtr) {
			var reason string
			if record, ok := r.SessionRecord(sessionID); ok && record.LastError != nil {
				reason = *record.LastError
			} else if known {
				reason = fmt.Sprintf("session is Some(%s) before its worker receipt", sessionStateVariantName(state))
			} else {
				reason = "session is None before its worker receipt"
			}
			return 0, false, failure(reason)
		}
		if !sleepUnlessDone(ctx, backoff) {
			return 0, false, ctx.Err()
		}
		backoff = min(backoff*2, time.Second)
	}
}

func (r *RuntimeState) startupConfigurationContext(sessionID string, key string, value string) string {
	location := withOwner(r, func(owner *runtimeStateOwner) *string {
		ctrl := owner.controller()
		record := ctrl.State.Sessions.GetShared(sessionID)
		if record == nil {
			return nil
		}
		var host *string
		if record.Target != nil {
			var projectDirectory *string
			if checkout, err := ctrl.State.Checkout(sessionID); err == nil {
				if directory, ok := checkout.ProjectDirectory(); ok {
					projectDirectory = &directory
				}
			}
			storage := core.SessionStoragePathsOf(record.Target, sessionID, projectDirectory)
			host = &storage.Host
		}
		var text string
		if host != nil {
			text = fmt.Sprintf("target %s on %s", record.TargetTemplateID, *host)
		} else {
			text = fmt.Sprintf("target %s", record.TargetTemplateID)
		}
		return &text
	})
	described := "target no longer registered"
	if location != nil {
		described = *location
	}
	return fmt.Sprintf("startup configuration %s=%s for session %s (%s) failed", key, value, sessionID, described)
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
		r.clearStartupPromptDraft(ctx, sessionID, typed.InheritedDraft)
		return ordinal, true, nil
	case store.StartupStepConfigure:
		sessionClient := handle.Client()
		ordinal, accepted, err := configureStartup(ctx, &sessionClient, commandID, typed.Key, typed.Value, typed.Optional, delivering)
		if err != nil {
			return 0, false, fmt.Errorf("%s: %w", r.startupConfigurationContext(sessionID, typed.Key, typed.Value), err)
		}
		return ordinal, accepted, nil
	case store.StartupStepApiPrompt:
		ordinal, err := r.submitStartupPrompt(ctx, sessionID, handle, typed.Text, nil, nil, commandID)
		if err != nil {
			return 0, false, err
		}
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.RecordSubagentPrompt(sessionID, ordinal)
		}); err != nil {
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
	if _, isMessage := decoded.(store.StartupStepSessionMessage); !isMessage ||
		step.Phase == "cancelling" || step.Phase == "rejecting" || step.Phase == "accepted" {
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
			if held.Phase == "failed" || held.Phase == "rejecting" {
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
	enqueued, err := blocking(ctx, func() (store.Enqueued, error) {
		return store.EnqueueTurnMailboxEvent(eventKey, message.SenderID, string(eventJSON), true)
	})
	if err != nil {
		return err
	}
	if _, gone := enqueued.(store.EnqueuedTargetGone); gone {
		slog.Warn("could not tell the sender its message was not delivered", "sender", message.SenderID, "target_id", targetID)
	}
	stored := fmt.Sprintf("the message was not delivered: %s", reason)
	_, err = blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.FailRetainedStartupStep(commandID, stored)
	})
	return err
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
	ordinal, err := r.submitStartupPrompt(ctx, sessionID, handle, rendered, nil, nil, commandID)
	if err != nil {
		return 0, false, err
	}
	return ordinal, true, nil
}

func (r *RuntimeState) submitHumanPrompt(ctx context.Context, sessionID string, handle *client.SessionHandle, commandID string, prompt []schema.ContentBlock, historyText *string, dismissPriorityItem *string) (uint64, error) {
	if slices.ContainsFunc(prompt, func(block schema.ContentBlock) bool { return block.Image != nil }) {
		// Only a running agent says whether it takes images, and the prompt may
		// have been written while the session was parked.
		operational, err := waitForReadyWorker(ctx, handle, time.Now().Add(unparkAttachTimeout))
		if err != nil {
			return 0, err
		}
		if !operational.AcceptsPromptImages() {
			return 0, core.RefusalPreconditionf("this session does not support image prompts")
		}
	}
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

// Submit one queued prompt and give it the history and draft handling a
// prompt submitted from a live composer gets.
func (r *RuntimeState) submitStartupPrompt(ctx context.Context, sessionID string, handle *sessionruntime.ManagedSessionHandle, text string, prompt *[]schema.ContentBlock, inheritedDraft *string, commandID string) (uint64, error) {
	store.EnqueueUserPrompt(sessionID, commandID, text)
	blocks := []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}}
	if prompt != nil {
		blocks = slices.Clone(*prompt)
	}
	ordinal, err := handle.Submit(ctx, commandID, core.RelayCommandPrompt{Prompt: blocks})
	if err != nil {
		return 0, err
	}
	r.clearStartupPromptDraft(ctx, sessionID, inheritedDraft)
	return ordinal, nil
}

func (r *RuntimeState) clearStartupPromptDraft(ctx context.Context, sessionID string, inheritedDraft *string) {
	if inheritedDraft == nil {
		return
	}
	expected := *inheritedDraft
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.ClearSessionDraftInputIfMatches(sessionID, expected)
	}); err != nil {
		slog.Warn("the delivered prompt's draft could not be cleared", "session_id", sessionID, "error", errorChainText(err))
	}
	r.publishRevision()
}

func (r *RuntimeState) isSeededChildStartup(sessionID string, step *store.StartupDelivery) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		child := owner.controller().State.Subagents.GetShared(sessionID)
		if child == nil {
			return false
		}
		group := core.GeneratedPromptSubagentSpawnID(child.Kind.StartupRequestKey(child.RequestKey))
		return step.GroupID != nil && *step.GroupID == group
	})
}

// A step that failed `STARTUP_STEP_ATTEMPTS` rounds in a row is given
// up: an API group fails so its client's wait answers, a user's prompt
// goes back to the draft, and anything else is marked failed. The drain
// then continues with the next step.
func (r *RuntimeState) abandonStartupStep(ctx context.Context, sessionID string) {
	step, err := blocking(ctx, func() (*store.StartupDelivery, error) { return store.NextStartupDelivery(sessionID) })
	if err != nil {
		slog.Error("could not read the startup step to abandon", "session_id", sessionID, "error", err)
		return
	}
	if step == nil {
		return
	}
	// A retry budget cannot establish the outcome of worker-owned input.
	if r.isSeededChildStartup(sessionID, step) {
		return
	}
	lastError := "delivery kept failing"
	queues := r.startupPrompts.Lock()
	if queue, ok := (*queues)[sessionID]; ok && queue.lastError != nil {
		lastError = *queue.lastError
	}
	r.startupPrompts.Unlock()
	// reason is the English the store and the worker keep; the notice at the
	// end is the same sentence for each client to word.
	reasonWords := l10n.Msg("startup delivery gave up after %d attempts: %s", startupStepAttempts, lastError)
	reason := reasonWords.English()
	decoded, decodeErr := store.UnmarshalStartupStep([]byte(step.StepJSON))
	if decodeErr != nil {
		decoded = nil
	}
	if step.Phase == "delivering" {
		// A lost acknowledgement may hide an accepted prompt or an applied
		// required setting. Keep its identity and reconcile until the
		// worker's receipt decides; a retry budget proves no refusal.
		// An optional setting never waits on that: a lost acknowledgement
		// settles it at once.
		unsettled := ""
		switch typed := decoded.(type) {
		case store.StartupStepPrompt:
			if step.GroupID == nil {
				unsettled = "saved prompt"
			}
		case store.StartupStepConfigure:
			if !typed.Optional {
				unsettled = "startup configuration"
			}
		default:
			// Rust's `_ => None`: no other step waits on a lost acknowledgement.
		}
		if unsettled != "" {
			r.failStartupQueue(ctx, sessionID, fmt.Sprintf("worker acceptance is still unknown; %s will keep reconciling with its original command ID", unsettled))
			return
		}
	}
	if step.GroupID != nil {
		if _, err := r.rejectStartup(ctx, sessionID, *step.GroupID, reason); err != nil {
			slog.Error("could not fail an abandoned startup group", "session_id", sessionID, "error", err)
		}
		return
	}
	if prompt, isPrompt := decoded.(store.StartupStepPrompt); isPrompt {
		if err := r.returnStartupPromptToDraft(ctx, sessionID, step.CommandID, promptDraftText(prompt), reason); err != nil {
			slog.Error("startup draft recovery remains saved", "session_id", sessionID, "error", err)
		}
		return
	}
	if message, isMessage := decoded.(store.StartupStepSessionMessage); isMessage {
		if exists, err := r.sessionMessageReceiptExists(ctx, sessionID, step.CommandID); err == nil && exists {
			if err := r.finishSessionMessageStep(ctx, step.CommandID); err != nil {
				slog.Error("could not settle a delivered session message", "session_id", sessionID, "error", err)
			}
		} else if err := r.reportUndeliveredSessionMessage(ctx, sessionID, message, step.CommandID, reason); err != nil {
			slog.Error("could not report an abandoned session message", "session_id", sessionID, "error", err)
		}
		return
	}
	commandID := step.CommandID
	persisted := reason
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.SetStartupDeliveryPhase(commandID, "failed", &persisted)
	}); err != nil {
		slog.Error("could not mark an abandoned startup step failed", "session_id", sessionID, "error", err)
	}
	r.pushNoticeMsg(sessionID, reasonWords)
}

func (r *RuntimeState) isReviewerChild(sessionID string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		child := owner.controller().State.Subagents.GetShared(sessionID)
		return child != nil && child.Kind == core.SubagentKindReviewer
	})
}

func (r *RuntimeState) rejectStartup(ctx context.Context, sessionID string, groupID string, reason string) (bool, error) {
	isInitialChildStartup := withOwner(r, func(owner *runtimeStateOwner) bool {
		child := owner.controller().State.Subagents.GetShared(sessionID)
		return child != nil && (child.Kind == core.SubagentKindReviewer ||
			groupID == core.GeneratedPromptSubagentSpawnID(child.Kind.StartupRequestKey(child.RequestKey)))
	})
	if isInitialChildStartup {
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
		failed, err := r.failSubagentStart(ctx, sessionID, groupID, reason)
		if err != nil {
			return false, err
		}
		if !failed {
			return false, nil
		}
	} else {
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.FailStartupGroup(sessionID, groupID, reason)
		}); err != nil {
			return false, err
		}
	}
	slog.Warn("session startup failed", "session_id", sessionID, "reason", reason)
	r.pushNoticef(sessionID, "Session startup failed: %s", reason)
	return true, nil
}

func (r *RuntimeState) reportReviewerStartupRejection(sessionID string, reason string) {
	if r.isReviewerChild(sessionID) {
		r.ReviewHost().ChildEnded(sessionID, fmt.Sprintf("the reviewer's startup failed: %s", reason))
	}
}

// A prompt the worker will not take is the user's text again, not a
// row that retries forever.
func (r *RuntimeState) returnStartupPromptToDraft(ctx context.Context, sessionID string, commandID string, text string, reason string) error {
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.RejectStartupPrompt(commandID, reason)
	}); err != nil {
		return err
	}
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.RecoverStartupPrompt(commandID, text)
	}); err != nil {
		return err
	}
	r.publishRevision()
	r.pushNoticef(sessionID, "A queued prompt was refused and returned to your draft: %s", reason)
	return nil
}

// Stop this drain without turning uncertain accepted input into a new draft.
func (r *RuntimeState) failStartupQueue(ctx context.Context, sessionID string, reason string) {
	changed := func() bool {
		queues := r.startupPrompts.Lock()
		defer r.startupPrompts.Unlock()
		queue, ok := (*queues)[sessionID]
		if !ok {
			return false
		}
		if queue.lastError != nil && *queue.lastError == reason {
			return false
		}
		recorded := reason
		queue.lastError = &recorded
		(*queues)[sessionID] = queue
		return true
	}()
	if !changed {
		return
	}
	r.pushNoticef(sessionID, "Startup work remains saved for this session: %s. It has not been restored as an unsent draft because delivery may have been accepted.", reason)
	slog.Warn("durable startup delivery paused", "session_id", sessionID, "reason", reason)
}

// Stop every startup queue and wait for its drain to report, so the text
// it holds reaches the database while the writer is still running.
func (r *RuntimeState) cancelAndJoinStartupPrompts(ctx context.Context) error {
	queues := r.startupPrompts.Lock()
	var tasks []*core.JoinHandle[struct{}]
	for sessionID, queue := range *queues {
		queue.cancel()
		if queue.task != nil {
			tasks = append(tasks, queue.task)
			queue.task = nil
			(*queues)[sessionID] = queue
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
			joined = errors.New("a startup prompt delivery task did not stop within 1s; durable work retained")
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

// drainStartupStep carries out the session's next queued step, and reports
// whether the drain goes on to the next one. One call is one iteration of the
// drain loop: the delivery gate it takes is released when the call returns,
// whichever way the iteration ends.
func (r *RuntimeState) drainStartupStep(ctx context.Context, sessionID string, cancel context.Context) bool {
	// Admission orders durable insertion and the empty-queue decision.
	// No pending payload list or notification can lose an earlier row.
	if _, locked := lockUnlessDone(cancel, &r.startupEnqueue); !locked {
		return false
	}
	step, err := blocking(ctx, func() (*store.StartupDelivery, error) { return store.NextStartupDelivery(sessionID) })
	if err != nil {
		r.startupEnqueue.Unlock()
		r.failStartupQueue(ctx, sessionID, errorChainText(err))
		return false
	}
	if step == nil {
		queues := r.startupPrompts.Lock()
		if queue, ok := (*queues)[sessionID]; ok {
			queue.cancel()
			delete(*queues, sessionID)
		}
		r.startupPrompts.Unlock()
		r.startupEnqueue.Unlock()
		return false
	}
	r.startupEnqueue.Unlock()
	decoded, err := store.UnmarshalStartupStep([]byte(step.StepJSON))
	if err != nil {
		r.failStartupQueue(ctx, sessionID, fmt.Sprintf("invalid durable startup step: %s", err))
		return false
	}
	var moveOrigin *string
	if prompt, ok := decoded.(store.StartupStepPrompt); ok {
		moveOrigin = prompt.MoveOperationID
	}
	hold, err := r.settleIfSessionMessageCannotDeliver(ctx, sessionID, step, decoded)
	if err != nil {
		r.failStartupQueue(ctx, sessionID, errorChainText(err))
		return false
	}
	if hold == sessionMessageHoldSettled {
		return true
	}
	// A step that is accepted, cancelling or rejecting only needs its
	// final phase written, so it settles even after its session is gone.
	delivers := step.Phase != "accepted" && step.Phase != "cancelling" && step.Phase != "rejecting"
	// Initial worker input is already in the worker's FIFO. This
	// daemon owns only its durable receipt monitoring, including after
	// a fast first turn has finished and the child has parked.
	workerInitial := delivers && r.isSeededChildStartup(sessionID, step)
	var handle *sessionruntime.ManagedSessionHandle
	if delivers && !workerInitial {
		ready, gate, err := r.waitForReadySession(cancel, sessionID, step.CommandID, moveOrigin)
		if err != nil {
			var changed *startupQueueChanged
			var wake *startupWakeFailure
			var refused client.Refused
			// A handoff or a cancelled wake is tried again; any other failure
			// to start the session gives the prompt back to the person.
			wakeFailed := errors.As(err, &wake) && !isUpgradeHandoffRefusal(err) && !errors.Is(err, core.ErrOperationCancelled)
			switch {
			case cancel.Err() != nil:
				r.failStartupQueue(ctx, sessionID, "the daemon stopped before the session was ready")
				return false
			case errors.As(err, &changed):
				return true
			case (wakeFailed || errors.As(err, &refused)) && step.Phase == "pending" && step.GroupID == nil:
				if prompt, ok := decoded.(store.StartupStepPrompt); ok {
					if recovery := r.returnStartupPromptToDraft(ctx, sessionID, step.CommandID, promptDraftText(prompt), errorChainText(err)); recovery != nil {
						r.failStartupQueue(ctx, sessionID, fmt.Sprintf("draft recovery remains saved: %s", errorChainText(recovery)))
						return false
					}
					return true
				}
				r.failStartupQueue(ctx, sessionID, errorChainText(err))
				return false
			default:
				if _, isMessage := decoded.(store.StartupStepSessionMessage); isMessage {
					hold, persistence := r.settleIfSessionMessageCannotDeliver(ctx, sessionID, step, decoded)
					if persistence != nil {
						r.failStartupQueue(ctx, sessionID, errorChainText(persistence))
						return false
					}
					if hold == sessionMessageHoldSettled {
						return true
					}
				}
				reason := errorChainText(err)
				if _, persistence := blocking(ctx, func() (struct{}, error) {
					return struct{}{}, store.FailUnavailableStartupGroups(sessionID, reason)
				}); persistence != nil {
					slog.Error("could not record unavailable startup session", "session_id", sessionID, "error", persistence)
				}
				r.failStartupQueue(ctx, sessionID, errorChainText(err))
				return false
			}
		}
		handle = &ready
		defer gate.Unlock()
	}
	commandID := step.CommandID
	if step.Phase == "rejecting" {
		if prompt, ok := decoded.(store.StartupStepPrompt); ok {
			reason := "prompt refused"
			if step.Error != nil {
				reason = *step.Error
			}
			if err := r.returnStartupPromptToDraft(ctx, sessionID, commandID, promptDraftText(prompt), reason); err != nil {
				r.failStartupQueue(ctx, sessionID, fmt.Sprintf("draft recovery remains saved: %s", errorChainText(err)))
				return false
			}
			return true
		}
	}
	if step.Phase != "cancelling" && step.Phase != "rejecting" {
		if handoff, ok := decoded.(store.StartupStepInstallHandoff); ok {
			text, err := r.prepareArchiveHandoff(cancel, sessionID, handoff.Value)
			if err != nil {
				if cancel.Err() != nil {
					return false
				}
				r.failStartupQueue(ctx, sessionID, errorChainText(err))
				return false
			}
			decoded = store.StartupStepPreparedHandoff{Text: text}
			preparedJSON, err := core.SerdeJSON(decoded)
			if err != nil {
				r.failStartupQueue(ctx, sessionID, errorChainText(err))
				return false
			}
			if _, err := blocking(ctx, func() (struct{}, error) {
				return struct{}{}, store.PrepareStartupDelivery(commandID, string(preparedJSON))
			}); err != nil {
				r.failStartupQueue(ctx, sessionID, errorChainText(err))
				return false
			}
		}
	}
	if handle != nil || workerInitial {
		claimed, err := blocking(ctx, func() (bool, error) { return store.ClaimStartupDelivery(commandID) })
		if err != nil {
			r.failStartupQueue(ctx, sessionID, errorChainText(err))
			return false
		}
		// Withdrawn while this drain waited for the harness: the
		// next read sees the step cancelling and settles it.
		if !claimed {
			return true
		}
		// A delivering retry may already have been accepted. Only the
		// worker's receipt can decide that case, even if destination
		// capabilities changed in the meantime.
		unsupportedImage := false
		if prompt, ok := decoded.(store.StartupStepPrompt); ok && step.Phase == "pending" && prompt.Prompt != nil && handle != nil {
			hasImage := slices.ContainsFunc(prompt.Prompt, func(block schema.ContentBlock) bool { return block.Image != nil })
			view := handle.View.Borrow()
			unsupportedImage = hasImage && (view.Snapshot == nil || !view.Snapshot.Operational.Get().AcceptsPromptImages())
		}
		var ordinal uint64
		var accepted bool
		var outcomeErr error
		switch {
		case workerInitial:
			ordinal, accepted, outcomeErr = r.observeWorkerStartupStep(cancel, sessionID, decoded, commandID)
			if outcomeErr != nil && cancel.Err() != nil {
				return false
			}
		case unsupportedImage:
			outcomeErr = &errorContext{message: "the destination harness does not support image prompts", cause: client.Refused{}}
		default:
			ordinal, accepted, outcomeErr = r.runStartupStep(cancel, sessionID, handle, decoded, commandID, step.Phase == "delivering")
			if outcomeErr != nil && cancel.Err() != nil {
				outcomeErr = errors.New("the daemon stopped before startup delivery settled")
			}
		}
		if outcomeErr != nil {
			var rejected *startupRejected
			if errors.As(outcomeErr, &rejected) && step.GroupID != nil {
				settled, err := r.rejectStartup(ctx, sessionID, *step.GroupID, errorChainText(outcomeErr))
				switch {
				case err != nil:
					r.failStartupQueue(ctx, sessionID, errorChainText(err))
					return false
				case settled:
					return true
				case workerInitial:
					// Proceed to observing the seeded brief without resubmitting it.
					ordinal, accepted = 0, false
				default:
					return false
				}
			} else {
				var refused client.Refused
				if prompt, ok := decoded.(store.StartupStepPrompt); ok && errors.As(outcomeErr, &refused) && step.GroupID == nil {
					// The worker refused this prompt outright, so it was
					// never accepted: give the text back rather than
					// retrying something that will be refused again.
					if err := r.returnStartupPromptToDraft(ctx, sessionID, commandID, promptDraftText(prompt), errorChainText(outcomeErr)); err != nil {
						r.failStartupQueue(ctx, sessionID, fmt.Sprintf("draft recovery remains saved: %s", errorChainText(err)))
						return false
					}
					return true
				}
				r.failStartupQueue(ctx, sessionID, errorChainText(outcomeErr))
				return false
			}
		}
		var acceptedOrdinal *uint64
		if accepted {
			acceptedOrdinal = &ordinal
		}
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.SetStartupDeliveryAccepted(commandID, acceptedOrdinal)
		}); err != nil {
			r.failStartupQueue(ctx, sessionID, fmt.Sprintf("delivery accepted but settlement failed: %s", errorChainText(err)))
			return false
		}
	}
	if step.Phase == "rejecting" && step.GroupID != nil {
		reason := "session startup failed"
		if step.Error != nil {
			reason = *step.Error
		}
		settled, err := r.rejectStartup(ctx, sessionID, *step.GroupID, reason)
		if err != nil {
			r.failStartupQueue(ctx, sessionID, errorChainText(err))
			return false
		}
		if settled {
			return true
		}
		r.failStartupQueue(ctx, sessionID, "child worker already accepted work; persisted startup rejection held")
		return false
	}
	finalPhase := "done"
	switch step.Phase {
	case "cancelling":
		finalPhase = "dismissed"
	case "rejecting":
		finalPhase = "failed"
	}
	finalError := step.Error
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.SetStartupDeliveryPhase(commandID, finalPhase, finalError)
	}); err != nil {
		r.failStartupQueue(ctx, sessionID, fmt.Sprintf("startup settlement failed: %s", errorChainText(err)))
		return false
	}
	return true
}

// drainStartupQueueRecovering runs one round of the drain and turns a panic
// into the paused-queue notice Rust's `catch_unwind` gives, with the panic
// itself logged so it is not lost.
func (r *RuntimeState) drainStartupQueueRecovering(ctx context.Context, sessionID string, cancel context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("the startup delivery task panicked", "session_id", sessionID, "panic", recovered, "stack", string(debug.Stack()))
			r.failStartupQueue(ctx, sessionID, "the startup delivery task panicked")
		}
	}()
	r.drainStartupQueue(ctx, sessionID, cancel)
}

// startupDrainRegistered reports whether `identity` is still the drain
// registered for the session.
func (r *RuntimeState) startupDrainRegistered(sessionID string, identity *arcIdentity) bool {
	queues := r.startupPrompts.Lock()
	defer r.startupPrompts.Unlock()
	queue, ok := (*queues)[sessionID]
	return ok && queue.identity == identity
}

// promptDraftText is the text a refused prompt goes back to the draft as.
func promptDraftText(prompt store.StartupStepPrompt) string {
	if prompt.EncodedDraft != nil {
		return *prompt.EncodedDraft
	}
	return prompt.Text
}

// errorChainText is anyhow's `{:#}`: the error and its causes.
func errorChainText(err error) string {
	return strings.Join(core.ErrorChain(err), ": ")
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
		if recovered := recover(); recovered != nil {
			slog.Warn("role assignment sync task failed", "panic", recovered, "stack", string(debug.Stack()))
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
			if recovered := recover(); recovered != nil {
				slog.Error("a background task panicked", "task", what, "panic", recovered, "stack", string(debug.Stack()))
			}
		}()
		work()
	}()
}
