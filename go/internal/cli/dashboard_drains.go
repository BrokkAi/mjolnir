// Port of mj-cli/src/dashboard/drains.rs.
//
// The dashboard loop's drains: each applies what one background feed has
// queued since the last pass.

package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// remoteLifecycleObservation: operation identity and the notice already
// reported belong to one observation.
type remoteLifecycleObservation struct {
	operationID string
	// notice is nil when the daemon reported none.
	notice *string
}

// observeRemoteLifecycle records lifecycle as the observed operation for
// its session and reports whether it supersedes an observed one.
func observeRemoteLifecycle(
	operations map[string]remoteLifecycleObservation,
	dashboard *tui.DashboardState,
	lifecycle *wiretypes.RuntimeLifecycleView,
) bool {
	previous, hadPrevious := operations[lifecycle.SessionID]
	var notice *string
	if lifecycle.Notice != nil {
		text := *lifecycle.Notice
		notice = &text
	}
	operations[lifecycle.SessionID] = remoteLifecycleObservation{
		operationID: lifecycle.OperationID,
		notice:      notice,
	}
	supersedes := hadPrevious && previous.operationID != lifecycle.OperationID
	if notice != nil && (supersedes || !hadPrevious || previous.notice == nil || *previous.notice != *notice) {
		dashboard.SetNotice(*notice)
	}
	return supersedes
}

// lifecycleCompletion is Rust's LifecycleCompletion: Current, carrying the
// local operation the completion belongs to (nil when none was waiting), or
// Superseded.
type lifecycleCompletion struct {
	operation  *activeLifecycleOperation
	superseded bool
}

// takeLifecycleCompletion removes and returns the local operation update
// completes, unless a newer local operation for the session has replaced it.
func takeLifecycleCompletion(
	operations map[string]*activeLifecycleOperation,
	update *dashboardLifecycleUpdate,
) lifecycleCompletion {
	current, ok := operations[update.sessionID]
	if !ok {
		return lifecycleCompletion{}
	}
	if current.cancelled != update.operation {
		return lifecycleCompletion{superseded: true}
	}
	delete(operations, update.sessionID)
	return lifecycleCompletion{operation: current}
}

func (c *dashboardContext) cancelBackgroundWork() {
	if task := c.wikiSearchTask; task != nil {
		task.cancel()
		c.wikiSearchTask = nil
	}
	if task := c.wikiSyncTask; task != nil {
		task.cancel()
		c.wikiSyncTask = nil
	}
	if task := c.sessionsSyncTask; task != nil {
		task.cancel()
		c.sessionsSyncTask = nil
	}
	if cancel := c.sessionsTextTask; cancel != nil {
		cancel()
		c.sessionsTextTask = nil
	}
	c.usageReport.cancel()
	c.cancelChatOpen()
	c.criticalOperations.CancelAll()
	// CancelAll stopped any path completion in flight; without its handle, its
	// cancelled answer is dropped.
	c.completions = nil
	// The discovery's handle cancels it whether or not its request has ended,
	// as a newer discovery and closing the picker do.
	c.trackDiscovery(nil)
	c.cancelSessionPreflight()
	if active := c.activeImport; active != nil {
		active.cancelled.Store(true)
	}
}

// drainFeeds takes every message queued behind the one that woke the loop,
// feed by feed, in the order the UI depends on. It applies whatever the
// background feeds have queued, and reports whether any message arrived.
// The report is what lets a timer wakeup that had nothing of its own to show
// still draw the message that rode with it.
func (c *dashboardContext) drainFeeds() bool {
	c.cancelStalePathInput()
	c.drainQuotaUpdates()
	c.drainRuntimeState()
	for {
		batch, ok := c.runtimeAlerts.NextReady()
		if !ok {
			break
		}
		c.dashboard.SetAlertEvents(batch.Sequence, batch.Events)
	}
	for {
		health, ok := c.runtimeHealth.NextReady()
		if !ok {
			break
		}
		c.dashboard.SetFeedFailure(health.Error())
	}
	c.drainWorkerUpdates()
	c.drainRuntimeReviews()
	c.drainRuntimeNotices()
	c.drainRuntimeDecisionCards()
	c.drainUIRequests()
	c.drainRuntimeConfig()
	for {
		capabilities, ok := c.profileCapabilities.NextReady()
		if !ok {
			break
		}
		c.dashboard.SetProfileCapabilities(capabilities)
	}
	c.drainImportProfiles()
	c.drainImportTasks()
	c.drainLifecycleUpdates()
	for _, origin := range c.dashboard.MovePromptOrigins() {
		c.startupPrompts.observeMove(origin.SessionID, origin.OperationID, origin.Terminal)
	}
	c.reconcileComposerOwnership()
	heldRefused := c.startupPrompts.flushHeld(&c.controller.State, c.dashboardIoTx, c.criticalOperations, c.dashboard, c.chats)
	composerCompleted := c.collectPreparedStartupPrompts()
	refusedRestored := c.startupPrompts.retryRefused(c.dashboard, c.chats)
	c.startupPrompts.poll(c.dashboardIoTx)
	pendingCompleted := c.drainDashboardIo()
	c.loadResumePreview()
	// Collected rather than short-circuited: every feed's flag has to be
	// cleared for the next drain.
	delivered := []bool{
		pendingCompleted,
		composerCompleted,
		heldRefused,
		refusedRestored,
		c.quota.TakeDelivered(),
		c.profileCapabilities.TakeDelivered(),
		c.worker.TakeDelivered(),
		c.runtimeState.TakeDelivered(),
		c.runtimeAlerts.TakeDelivered(),
		c.runtimeHealth.TakeDelivered(),
		c.runtimeReviews.TakeDelivered(),
		c.runtimeNotices.TakeDelivered(),
		c.runtimeDecisionCards.TakeDelivered(),
		c.runtimeUIRequests.TakeDelivered(),
		c.runtimeConfig.TakeDelivered(),
		c.lifecycle.TakeDelivered(),
		c.importProfiles.TakeDelivered(),
		c.importTasks.TakeDelivered(),
		c.dashboardIo.TakeDelivered(),
	}
	return slices.Contains(delivered, true)
}

// reconcileComposerOwnership: worker feeds may remain warm while one live
// composer belongs to standby.
func (c *dashboardContext) reconcileComposerOwnership() {
	for _, sessionID := range slices.Sorted(maps.Keys(c.chats)) {
		conversation := c.chats[sessionID]
		kind := c.dashboard.TransitionKind(sessionID)
		parked := kind != nil && tui.DashboardStateTransitionAcceptsPrompts(*kind)
		hasStandby := c.dashboard.HasStandbyComposer(sessionID)
		if parked && !hasStandby {
			if composer := conversation.TakeLiveComposer(); composer != nil {
				c.dashboard.AdoptStandbyComposer(sessionID, composer)
			}
		} else if !parked && hasStandby && conversation.SessionFeedOpen() && !c.sessionIsOpening(sessionID) {
			if composer := c.dashboard.TakeStandbyComposer(sessionID); composer != nil {
				conversation.AdoptLiveComposer(*composer)
				conversation.KeepDeferredSubmissionAsDraft()
			}
		}
	}
	for _, sessionID := range slices.Sorted(maps.Keys(c.chats)) {
		conversation := c.chats[sessionID]
		if !conversation.HasLiveComposer() {
			continue
		}
		if generation, id, succeeded, ok := c.startupPrompts.terminalMove(sessionID); ok {
			conversation.SettleDeferredMoveOrigin(generation, id, succeeded)
		}
	}
	// Rust extends the pane sessions' BTreeSet, so each session is visited
	// once, in order.
	sessions := c.dashboard.PaneSessionIDs()
	for _, sessionID := range c.dashboard.StandbySessionIDs() {
		sessions[sessionID] = struct{}{}
	}
	for _, sessionID := range slices.Sorted(maps.Keys(sessions)) {
		kind := c.dashboard.TransitionKind(sessionID)
		if c.dashboard.HasStandbyComposer(sessionID) || (kind != nil && *kind == core.SessionTransitionKindMoving) {
			c.dashboard.SetStandbyMoveOrigin(sessionID, c.standbyMoveOrigin(sessionID))
			if generation, id, succeeded, ok := c.startupPrompts.terminalMove(sessionID); ok {
				c.dashboard.SettleStandbyMoveOrigin(sessionID, generation, id, succeeded)
			}
		}
	}
}

// sessionIsOpening reports whether any pane is attaching to sessionID.
func (c *dashboardContext) sessionIsOpening(sessionID string) bool {
	for _, opening := range c.openingChatSessions {
		if opening == sessionID {
			return true
		}
	}
	return false
}

// standbyMoveOrigin is the startup prompts' move origin for a session as
// the standby composer takes it; nil when none is known.
func (c *dashboardContext) standbyMoveOrigin(sessionID string) *chat.ComposerMoveOrigin {
	generation, id, ok := c.startupPrompts.moveOrigin(sessionID)
	if !ok {
		return nil
	}
	return &chat.ComposerMoveOrigin{Generation: generation, ID: id}
}

func (c *dashboardContext) collectPreparedStartupPrompts() bool {
	changed, actions := c.dashboard.DrainStandbyComposers()
	bridges := c.composerDaemonRequests
	updates := c.dashboardIoTx
	notices := c.notices
	if c.dashboard.ServiceNotificationComposers(c.workerCommandsTx.Client(), func(sessionID string) chat.ChatDaemonSender {
		return chatDaemonRequests(bridges, sessionID, updates, notices)
	}) {
		changed = true
	}
	for _, action := range actions {
		if queue, ok := action.(tui.DashboardActionQueueStartupPrompt); ok {
			c.startupPrompts.enqueue(
				namedSession{name: sessionNoticeName(&c.controller.State, queue.SessionID), id: queue.SessionID},
				queue.Prompt,
				nil,
				c.dashboardIoTx,
				c.criticalOperations,
			)
		}
	}
	for _, sessionID := range slices.Sorted(maps.Keys(c.chats)) {
		conversation := c.chats[sessionID]
		prepared := conversation.TakePreparedStartupPrompts()
		if prompt, ok := conversation.DrainComposer(); ok {
			prepared = append(prepared, prompt)
		}
		if len(prepared) != 0 {
			changed = true
		}
		for _, prompt := range prepared {
			c.startupPrompts.enqueue(
				namedSession{name: sessionNoticeName(&c.controller.State, sessionID), id: sessionID},
				prompt,
				nil,
				c.dashboardIoTx,
				c.criticalOperations,
			)
		}
	}
	return changed
}

// clockTickRedraws is whether the once-a-second clock has anything new to
// put on screen.
//
// A notice is the only report several background failures get, and any task
// can write it through the shared slot without waking this loop, so the slot
// is compared with what the frame on screen was drawn from.
func (c *dashboardContext) clockTickRedraws() bool {
	if c.dashboard.TickReviewAutoconfigure() || c.dashboard.ClockChanged() {
		return true
	}
	if c.notices.Generation() != c.drawnNoticeGeneration {
		return true
	}
	visible := c.visibleChat()
	return visible != nil && visible.ClockChanged()
}

// drainRuntimeReviews hands the open chat whatever turn review the daemon
// is running for it.
//
// The chat draws the pane and sends the resolutions; it hosts nothing. A
// session with no review gets none, which closes the pane.
func (c *dashboardContext) drainRuntimeReviews() {
	var latest []wiretypes.RuntimeReviewView
	arrived := false
	for {
		reviews, ok := c.runtimeReviews.NextReady()
		if !ok {
			break
		}
		latest, arrived = reviews, true
	}
	if !arrived {
		return
	}
	c.runtimeReviewViews = map[string][]wiretypes.RuntimeReviewView{}
	for _, review := range latest {
		c.runtimeReviewViews[review.SessionID] = append(c.runtimeReviewViews[review.SessionID], review)
	}
	var all []wiretypes.RuntimeReviewView
	for _, sessionID := range slices.Sorted(maps.Keys(c.runtimeReviewViews)) {
		all = append(all, c.runtimeReviewViews[sessionID]...)
	}
	c.dashboard.SetSessionReviews(all)
	c.applyRuntimeReviewsToChats()
}

// drainRuntimeNotices reports each background notice the daemon published
// since the last one this surface showed.
func (c *dashboardContext) drainRuntimeNotices() {
	var latest daemonfeed.NoticePublication
	arrived := false
	for {
		notices, ok := c.runtimeNotices.NextReady()
		if !ok {
			break
		}
		latest, arrived = notices, true
	}
	if !arrived {
		return
	}
	c.dashboard.SetStagingWarning(latest.StagingWarning)
	showStartupDiagnostics(c.dashboard, &c.reportedNotices, latest)
	for _, notice := range c.reportedNotices.TakeNew(latest.Incarnation, latest.Notices) {
		c.showRuntimeNotice(latest.Incarnation, notice)
	}
}

// showStartupDiagnostics reports what the daemon found wrong while it
// started, once per daemon, however the surface reached it: attaching after
// startup, polling, or following a daemon replacement.
func showStartupDiagnostics(dashboard *tui.DashboardState, cursor *wiretypes.RuntimeNoticeCursor, publication daemonfeed.NoticePublication) {
	for _, diagnostic := range cursor.TakeStartupDiagnostics(publication.Incarnation, publication.StartupDiagnostics) {
		dashboard.SetSessionNotice("", diagnostic.Text, chat.NoticeKey{})
	}
}

// drainRuntimeDecisionCards gives the dashboard the daemon's latest open
// Decision Cards. The dashboard alerts once per newly seen decision id.
func (c *dashboardContext) drainRuntimeDecisionCards() {
	drainDecisionCards(c.runtimeDecisionCards, c.dashboard)
}

// readyPublications collects the accepted wakeup and any later watch value
// before applying either, so a hot producer cannot prolong expensive work.
func readyPublications[T any](feed *daemonfeed.Feed[T]) []T {
	var publications []T
	for {
		value, ok := feed.NextReady()
		if !ok {
			return publications
		}
		publications = append(publications, value)
	}
}

func drainDecisionCards(feed *daemonfeed.Feed[[]core.DecisionCard], dashboard *tui.DashboardState) {
	for _, cards := range readyPublications(feed) {
		dashboard.SetDecisionCards(cards)
	}
}

// drainUIRequests applies each dashboard request published since the last
// one applied.
func (c *dashboardContext) drainUIRequests() {
	var latest []wiretypes.UiRequest
	arrived := false
	for {
		requests, ok := c.runtimeUIRequests.NextReady()
		if !ok {
			break
		}
		latest, arrived = requests, true
	}
	if !arrived {
		return
	}
	for _, request := range c.uiRequestCursor.TakeNew(latest) {
		action := c.dashboard.ApplyUIRequest(*request)
		if _, none := action.(tui.DashboardActionNone); !none {
			c.uiRequestActions = append(c.uiRequestActions, action)
		}
	}
}

// applyRuntimeReviewsToChats applies the retained daemon projection to
// every warm chat. Absence is meaningful: it closes a review the previous
// projection held.
func (c *dashboardContext) applyRuntimeReviewsToChats() {
	for _, sessionID := range slices.Sorted(maps.Keys(c.chats)) {
		conversation := c.chats[sessionID]
		reviews := slices.Clone(c.runtimeReviewViews[conversation.SessionID()])
		conversation.ApplyReviewViews(reviews)
	}
}

// applyRuntimeReviewToChat is the same for one conversation, for a chat
// that has just opened.
func (c *dashboardContext) applyRuntimeReviewToChat(sessionID string) {
	conversation, ok := c.chats[sessionID]
	if !ok {
		return
	}
	conversation.ApplyReviewViews(slices.Clone(c.runtimeReviewViews[sessionID]))
}

func (c *dashboardContext) drainQuotaUpdates() {
	var latest daemonfeed.QuotaPublication
	arrived := false
	for {
		snapshot, ok := c.quota.NextReady()
		if !ok {
			break
		}
		latest, arrived = snapshot, true
	}
	if !arrived {
		return
	}
	c.dashboard.SetQuotaSnapshot(latest.Snapshot)
	c.advanceQuotaRefresh()
	c.advanceQuotaProbes()
}

func (c *dashboardContext) drainWorkerUpdates() {
	for {
		update, ok := c.worker.NextReady()
		if !ok {
			break
		}
		sessionID := update.SessionID
		record := c.controller.State.Sessions.GetShared(sessionID)
		if record == nil || !sessionruntime.SessionTargetIsPollable(record) {
			continue
		}
		connected := update.View.Connected
		applyWorkerActivity(c.dashboard, c.chats, sessionID, &update.View)
		// Only unreachable relays drive the worker diagnostics flow.
		var connectionError *string
		if failure := update.View.Error; failure != nil && failure.Kind == wiretypes.ViewErrorKindUnreachable {
			detail := failure.Message
			connectionError = &detail
		}
		if materialized := applyWorkerPollUpdate(c.dashboard, update); materialized != nil {
			var viewedThroughEventOrdinal uint64
			if session := c.controller.State.Sessions.GetShared(sessionID); session != nil {
				viewedThroughEventOrdinal = session.ViewedThroughEventOrdinal
			}
			c.requestMaterializedProjection(*materialized, viewedThroughEventOrdinal)
		}
		if episodeID, ok := c.workerDiagnoses.Observe(sessionID, connected, connectionError); ok {
			spawnWorkerDiagnosis(&c.controller, sessionID, episodeID, c.dashboardIoTx, c.criticalOperations)
		}
	}
}

// workspaceExistence is the workspace IDs that currently exist in the
// daemon snapshot. The raw default row is an existing workspace even while
// the listed names hide it.
func workspaceExistence(names map[string]string, defaultExists bool) map[string]struct{} {
	exists := make(map[string]struct{}, len(names)+1)
	for id := range names {
		exists[id] = struct{}{}
	}
	if defaultExists {
		exists[core.DefaultWorkspaceID] = struct{}{}
	}
	return exists
}

func (c *dashboardContext) drainRuntimeState() {
	for _, update := range readyPublications(c.runtimeState) {
		c.applyRuntimeState(update)
	}
}

func (c *dashboardContext) applyRuntimeState(update daemonfeed.RuntimeStateUpdate) {
	if c.runtimeSubagentParents != nil && !maps.Equal(update.SubagentParents, c.runtimeSubagentParents.Borrow()) {
		return
	}
	c.dashboard.ClearNotice(c.childWorkspaceLoading)
	if c.autoAfk != nil {
		c.autoAfk.configure(c.controller.Config.Advanced.AutoAfkMinutes > 0, update.OperatorPresence.Away)
	}
	// The serialized runtime feed owns ordering through incarnation-scoped
	// cursors. A replacement daemon's revision can start below the old one.
	currentWorkspaces := workspaceExistence(update.WorkspaceNames, update.DefaultWorkspaceExists)
	if c.knownWorkspaces == nil {
		c.knownWorkspaces = make(map[string]struct{}, len(c.knownWorkspaceLayouts))
		for id := range c.knownWorkspaceLayouts {
			c.knownWorkspaces[id] = struct{}{}
		}
	}
	var removedWorkspaces []string
	for id := range c.knownWorkspaces {
		if _, ok := currentWorkspaces[id]; !ok {
			removedWorkspaces = append(removedWorkspaces, id)
		}
	}
	slices.Sort(removedWorkspaces)
	for _, id := range removedWorkspaces {
		c.discardWorkspaceComposers(id)
		if c.paneSizePersistence != nil {
			c.paneSizePersistence.forget(id)
		}
		if c.layoutPersistence != nil {
			c.layoutPersistence.forget(id)
		}
		delete(c.workspaceLayouts, id)
		delete(c.knownWorkspaceLayouts, id)
	}
	c.knownWorkspaces = currentWorkspaces
	var newLayouts []string
	for _, id := range slices.Sorted(maps.Keys(update.WorkspaceNames)) {
		if _, known := c.knownWorkspaceLayouts[id]; !known {
			newLayouts = append(newLayouts, id)
		}
	}
	if len(newLayouts) != 0 {
		for _, id := range newLayouts {
			c.knownWorkspaceLayouts[id] = struct{}{}
		}
		spawnWorkspacePaneSizesLoad(slices.Clone(newLayouts), c.dashboardIoTx)
		spawnWorkspaceLayoutsLoad(newLayouts, c.dashboardIoTx)
	}
	var active *string
	if id, ok := c.dashboard.ActiveWorkspaceID(); ok {
		active = &id
	}
	next := nextWorkspace(active, &c.pendingWorkspaceSelection, update.WorkspaceNames)
	c.dashboard.SetWorkspaceNames(update.WorkspaceNames)
	c.dashboard.SetOperatorPresence(update.OperatorPresence)
	c.dashboard.SetLaunchRecency(update.LaunchRecency)
	c.dashboard.SetSessionAttention(update.SessionAttention)
	c.dashboard.SetFormHolders(update.FormHolders)
	c.setPriority(update.PriorityNotifications, update.PriorityActivity)
	c.dashboard.SetNotificationCards(update.NotificationCards)
	c.dashboard.SetUnreadFrontiers(update.UnreadFrontiers)
	c.dashboard.SetNotificationDismissals(update.NotificationDismissals)
	c.dashboard.SetRecentLaunch(update.RecentLaunch)
	c.dashboard.SetContainerUpgradeSessions(update.ContainerUpgradeSessions)
	c.dashboard.SetFailedLaunchRetries(update.FailedLaunchRetries)
	c.dashboard.SetHostCapacities(update.HostCapacities)
	c.dashboard.SetTargetStorage(update.Storage)
	c.dashboard.SetContainerCapacities(update.ContainerCapacities)
	c.selectWorkspace(next)
	c.dashboard.SetSessionVerdicts(update.Verdicts)
	c.dashboard.SetWakingSessions(update.WakingSessions)
	c.applyRuntimeRecords(
		update.Records,
		update.Sessions,
		update.Subagents,
		update.EnvironmentOwners,
		update.LaunchPreferences,
		update.ContainerSizes,
	)
	c.dashboard.SetNativeAgentSnapshot(update.NativeAgents)
	c.dashboard.SetSessionCPU(update.SessionCPU)
	c.dashboard.SetMoveSnapshot(update.Moves)
	c.applyRuntimeLifecycles(update.Lifecycles)
	c.syncChatRetirement()
	refreshSubagentCounts(c.chats, c.dashboard)
}

// syncChatRetirement tells every open chat whether its session is being retired
// on purpose. It reads the records and the session's transition, so it runs
// after a change to either is complete, and when a chat is added.
func (c *dashboardContext) syncChatRetirement() {
	for sessionID, conversation := range c.chats {
		record := c.controller.State.Sessions.GetShared(sessionID)
		hasActor := record != nil && (sessionruntime.SessionTargetIsPollable(record) ||
			(record.State == core.SessionStateParked && !c.controller.State.Subagents.ContainsKey(sessionID)))
		conversation.SetSessionRetiring(!hasActor ||
			c.dashboard.TransitionFailureKind(sessionID) != nil ||
			transitionRetiresActor(c.dashboard.TransitionKind(sessionID)))
	}
}

// transitionRetiresActor is whether a transition, nil for none, ends the
// session's actor on purpose.
func transitionRetiresActor(kind *core.SessionTransitionKind) bool {
	if kind == nil {
		return false
	}
	switch *kind {
	case core.SessionTransitionKindSuspending, core.SessionTransitionKindDestroying,
		core.SessionTransitionKindStopping, core.SessionTransitionKindMoving:
		return true
	default:
		return false
	}
}

func (c *dashboardContext) applyRuntimeLifecycles(lifecycles []wiretypes.RuntimeLifecycleView) {
	active := map[string]struct{}{}
	for _, lifecycle := range lifecycles {
		active[lifecycle.SessionID] = struct{}{}
	}
	for _, sessionID := range slices.Sorted(maps.Keys(c.remoteLifecycleOperations)) {
		if _, stillActive := active[sessionID]; stillActive {
			continue
		}
		moveActive := c.dashboard.MoveOperationActive(sessionID)
		if _, local := c.lifecycleOperations[sessionID]; !local && !moveActive {
			c.dashboard.FinishSessionOperation(sessionID)
		}
		delete(c.remoteLifecycleOperations, sessionID)
	}
	for index := range lifecycles {
		lifecycle := &lifecycles[index]
		if id := lifecycle.MoveOperationID; id != nil {
			c.startupPrompts.observeMove(lifecycle.SessionID, *id, nil)
		}
		// Keep the daemon identity even while a local action is waiting for
		// its callback. The callback is keyed only by session id, so this
		// lets it distinguish an authoritative newer operation.
		supersedes := observeRemoteLifecycle(c.remoteLifecycleOperations, c.dashboard, lifecycle)
		if _, local := c.lifecycleOperations[lifecycle.SessionID]; !local {
			if supersedes {
				// A new daemon operation for the same session supersedes the
				// old overlay even when both snapshots use the same lifecycle
				// kind.
				c.dashboard.FinishSessionOperation(lifecycle.SessionID)
			}
			applyLifecycleDisplay(c.dashboard, lifecycle)
		} else {
			operationID := lifecycle.OperationID
			c.dashboard.SetSessionOperationIdentity(lifecycle.SessionID, &operationID, lifecycle.Cancellable)
			stages := make([]tui.ProvisionStageStart, 0, len(lifecycle.ActiveStages))
			for _, stage := range lifecycle.ActiveStages {
				stages = append(stages, tui.ProvisionStageStart{Stage: stage.First, StartedAt: stage.Second})
			}
			c.dashboard.ReplaceSessionOperationStages(lifecycle.SessionID, stages)
			if destination := lifecycle.ResumeDestination; destination != nil {
				c.dashboard.SetResumeDestination(lifecycle.SessionID, destination[0], destination[1])
			}
		}
	}
}

// refreshChatContext hands the open conversation the surface's current
// view of the config and its own session record. The chat snapshots both
// when it opens, so without this a long-lived chat would keep offering
// reviewer profiles that a config reload has since renamed or removed.
func (c *dashboardContext) refreshChatContext() {
	refreshOpenChats(c.chats, &c.controller, c.dashboard, c.runtimeSessions)
}

func (c *dashboardContext) drainRuntimeConfig() {
	var latest daemonfeed.RuntimeLaunchConfig
	arrived := false
	for {
		config, ok := c.runtimeConfig.NextReady()
		if !ok {
			break
		}
		latest, arrived = config, true
	}
	if !arrived {
		return
	}
	c.installRuntimeConfig(latest)
}

func (c *dashboardContext) installRuntimeConfig(latest daemonfeed.RuntimeLaunchConfig) {
	config := latest.Config
	c.dashboard.SetRuntimeConfigWithKeys(config, latest.Availability, latest.ProfileCapabilityKeys)
	c.autoAfk.setEnabled(config.Advanced.AutoAfkMinutes > 0)
	// The chat's copy of `[review]` follows the daemon's, so `/review
	// status` and the composer's armed indicator report what is actually
	// running rather than what this process last read from disk.
	for _, sessionID := range slices.Sorted(maps.Keys(c.chats)) {
		c.chats[sessionID].SetReviewConfig(config.Review)
	}
	if reflect.DeepEqual(config, c.controller.Config) {
		return
	}
	// A save from any surface reaches every terminal here, so this is where
	// a changed `[daemon]` setting is carried out.
	daemonChanged := !reflect.DeepEqual(config.Daemon, c.controller.Config.Daemon)
	previous := c.controller.Config
	c.controller.Config = config
	if c.dashboard.RefreshResumeProfiles(c.importDiscoveryID+1, previous) {
		c.importDiscoveryID++
		c.scanResumeProfiles()
	}
	c.refreshChatContext()
	if daemonChanged {
		spawnDaemonPlacement(c)
	}
	// A profile added or changed here is probed once by the daemon, which
	// reloads the same configuration; this process asks no provider. Config
	// and session records have one owner: the runtime feed. Reloading a
	// Controller from disk here could roll back a newer feed.
}

func (c *dashboardContext) applyRuntimeRecords(
	records core.SnapshotMap[string, core.SessionRecord],
	runtimeSessions core.SnapshotMap[string, wiretypes.RuntimeSessionView],
	subagents core.SnapshotMap[string, core.SubagentMetadata],
	environmentOwners core.SnapshotMap[string, string],
	launchPreferences core.LaunchPreferences,
	containerSizes core.SnapshotMap[string, core.HostContainerSize],
) {
	sessions := records
	preserveReadPositions(&sessions, c.controller.State.Sessions)
	// Live views change on nearly every feed update; chats read only their
	// own session's policy keys, and ignore an unchanged list.
	c.runtimeSessions = runtimeSessions
	for _, sessionID := range slices.Sorted(maps.Keys(c.chats)) {
		applyPolicyConfigKey(c.chats[sessionID], c.runtimeSessions)
		c.chats[sessionID].SetWaking(c.dashboard.SessionWaking(sessionID))
	}
	preferencesChanged := c.controller.State.ApplyLaunchPreferences(launchPreferences)
	if !preferencesChanged &&
		c.controller.State.ContainerSizes.Equal(containerSizes, derivedEqual[core.HostContainerSize]) &&
		c.controller.State.Sessions.Equal(sessions, derivedEqual[core.SessionRecord]) &&
		c.controller.State.Subagents.Equal(subagents, derivedEqual[core.SubagentMetadata]) &&
		c.controller.State.EnvironmentOwners.Equal(environmentOwners, derivedEqual[string]) {
		return
	}
	var retiredIDs []string
	for id, record := range c.controller.State.Sessions.Changes(sessions, derivedEqual[core.SessionRecord]) {
		if record == nil || !sessionruntime.SessionTargetIsPollable(record) {
			retiredIDs = append(retiredIDs, id)
		}
		if record == nil {
			c.clearSessionReadFailures(id)
		}
		last := c.controller.State.Sessions.GetShared(id)
		if _, chatOpen := c.chats[id]; record == nil && last != nil && chatOpen {
			c.departedRecords[id] = *last
		} else {
			delete(c.departedRecords, id)
		}
	}
	for id := range c.departedRecords {
		if _, chatOpen := c.chats[id]; !chatOpen {
			delete(c.departedRecords, id)
		}
	}
	c.controller.State.Sessions = sessions
	c.controller.State.Subagents = subagents
	c.controller.State.EnvironmentOwners = environmentOwners
	c.controller.State.ContainerSizes = containerSizes
	c.dashboard.SetState(c.controller.State)
	for _, id := range retiredIDs {
		c.workerDiagnoses.Observe(id, true, nil)
	}
	c.finishSessionsStoppedBySuspend()
	c.reconcileQuestionDrafts()
	c.refreshChatContext()
	c.controllerChanged = true
}

// derivedEqual is a plain-data value's derived PartialEq, compared by the
// serialized form as the dashboard state compares records: nil and empty
// collections, which Rust does not tell apart, serialize alike.
func derivedEqual[V any](a, b *V) bool {
	if a == b {
		return true
	}
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

// importProfileKey orders the updates drainImportProfiles collects: Rust's
// BTreeMap key `(discovery_id, profile_id)`.
type importProfileKey struct {
	discoveryID uint64
	profileID   string
}

func (c *dashboardContext) drainImportProfiles() {
	// A profile reported twice keeps its last report.
	updates := map[importProfileKey]tui.ImportProfileOption{}
	for {
		update, ok := c.importProfiles.NextReady()
		if !ok {
			break
		}
		updates[importProfileKey{discoveryID: update.discoveryID, profileID: update.option.ProfileID}] = update.option
	}
	keys := slices.SortedFunc(maps.Keys(updates), func(a, b importProfileKey) int {
		if a.discoveryID != b.discoveryID {
			return cmp.Compare(a.discoveryID, b.discoveryID)
		}
		return cmp.Compare(a.profileID, b.profileID)
	})
	var discoveryIDs []uint64
	grouped := map[uint64][]tui.ImportProfileOption{}
	for _, key := range keys {
		if _, seen := grouped[key.discoveryID]; !seen {
			discoveryIDs = append(discoveryIDs, key.discoveryID)
		}
		grouped[key.discoveryID] = append(grouped[key.discoveryID], updates[key])
	}
	for _, discoveryID := range discoveryIDs {
		c.dashboard.ApplyResumeProfiles(discoveryID, grouped[discoveryID])
	}
}

func (c *dashboardContext) drainImportTasks() {
	for {
		update, ok := c.importTasks.NextReady()
		if !ok {
			break
		}
		switch update := update.(type) {
		case dashboardImportUpdateUploading:
			if c.activeImport != nil && c.activeImport.taskID == update.taskID {
				c.dashboard.ShowImportUpload()
			}
		case dashboardImportUpdateRegistering:
			if c.activeImport != nil && c.activeImport.taskID == update.taskID {
				c.dashboard.ShowImportRegistration()
			}
		case dashboardImportUpdateProgress:
			if c.activeImport != nil && c.activeImport.taskID == update.taskID {
				c.dashboard.UpdateImportProgress(update.step, update.total, update.message)
			}
		case dashboardImportUpdateFinished:
			if c.activeImport == nil || c.activeImport.taskID != update.taskID {
				continue
			}
			c.activeImport = nil
			if update.err != nil {
				c.dashboard.FinishImport()
				slog.Info("Session import failed", "error", update.err.Error())
				c.dashboard.ShowImportFailure(client.FailureText(update.err))
				continue
			}
			switch result := update.result.(type) {
			case dashboardImportTaskResultNeedsBundle:
				if !c.dashboard.ShowImportBundleConfirmation(
					result.prompt.dirtyGitRoots,
					result.prompt.omittedNonGitDirs,
					result.prompt.scratchGitRoots,
					result.prompt.leftOutCheckouts,
					result.prompt.managedWorktree,
					result.prompt.recordedRoot,
				) {
					c.dashboard.SetNotice(l10n.T("Import cancelled; no Mjolnir files were changed."))
					continue
				}
				pending := update.pending
				c.pendingImport = &pending
			case dashboardImportTaskResultImported:
				c.dashboard.FinishImport()
				c.dashboard.SetNotice(l10n.T("Opening imported session…"))
				spawnImportedSessionApply(*result.success, update.pending, c.dashboardIoTx)
			case dashboardImportTaskResultCancelled:
				c.dashboard.FinishImport()
				c.dashboard.SetNotice(l10n.T("Import cancelled; no Mjolnir files were changed."))
			}
		}
	}
}

func (c *dashboardContext) drainLifecycleUpdates() {
	for {
		update, ok := c.lifecycle.NextReady()
		if !ok {
			break
		}
		c.controllerChanged = true
		if reload, current := c.takeLifecycleUpdate(update); current {
			c.spawnLifecycleReload(reload)
		}
	}
}

// takeLifecycleUpdate settles the local side of a finished lifecycle
// operation and returns the reload that reports it, or false when a newer
// local operation for the session replaced it.
func (c *dashboardContext) takeLifecycleUpdate(update dashboardLifecycleUpdate) (lifecycleReload, bool) {
	sessionID := update.sessionID
	// Ended before the superseded check: a registration applied later must
	// not show a launch that has finished either way. The archive claim
	// goes here too, so the archive can be restored again once the launch
	// has ended, even while the registration still waits for the feed or
	// has expired.
	if launch := update.launch; launch != nil {
		launch.ended = true
		c.releaseLaunchArchiveRestore(launch)
	}
	completion := takeLifecycleCompletion(c.lifecycleOperations, &update)
	if completion.superseded {
		if update.failure != nil {
			slog.Warn("superseded lifecycle operation failed", "session_id", sessionID, "error", update.failure.Error())
		}
		return lifecycleReload{}, false
	}
	// Local operation identity cannot retire a different daemon
	// operation. If a newer daemon operation is already present in the
	// coherent runtime snapshot, retain its overlay; the next snapshot
	// that removes that operation will settle it. This prevents an old
	// local callback from hiding an authoritative newer operation. A
	// launch has no local operation: the feed's create lifecycle owns its
	// overlay.
	if _, remote := c.remoteLifecycleOperations[sessionID]; update.launch == nil && !remote && !c.dashboard.MoveOperationActive(sessionID) {
		c.dashboard.FinishSessionOperation(sessionID)
	}
	return lifecycleReload{update: update, operation: completion.operation}, true
}

func (c *dashboardContext) drainDashboardIo() bool {
	if generation, ok := c.dashboard.TakeGuardianStatsRequest(); ok {
		spawnGuardianStats(generation, c.dashboardIoTx)
	}
	completed := false
	pending := c.pendingRuntimeUpdates
	c.pendingRuntimeUpdates = nil
	for _, waiting := range pending {
		if !c.awaitingRuntime(waiting.update) {
			completed = true
			c.dashboard.ClearNotice(waiting.notice)
			c.applyDashboardIoUpdate(waiting.update)
		} else if !time.Now().Before(waiting.deadline) {
			completed = true
			c.dashboard.ClearNotice(waiting.notice)
			c.applyDashboardIoUpdate(runtimeWaitExpired(waiting.update))
		} else {
			c.pendingRuntimeUpdates = append(c.pendingRuntimeUpdates, waiting)
		}
	}
	for {
		update, ok := c.dashboardIo.NextReady()
		if !ok {
			break
		}
		c.controllerChanged = true
		c.applyDashboardIoUpdate(update)
	}
	return completed
}

// refreshOpenChats hands every open conversation the controller's current
// config and its own session record, so its header names the session the
// way the Sessions row does (`listed_title`) and its other context matches
// the dashboard's.
func refreshOpenChats(
	chats map[string]*chat.ActiveChat,
	ctrl *controller.Controller,
	dashboard *tui.DashboardState,
	runtimeSessions core.SnapshotMap[string, wiretypes.RuntimeSessionView],
) {
	for _, sessionID := range slices.Sorted(maps.Keys(chats)) {
		conversation := chats[sessionID]
		applyPolicyConfigKey(conversation, runtimeSessions)
		record := ctrl.State.Sessions.GetShared(conversation.SessionID())
		var project *core.SessionRecord
		if record != nil {
			project = ctrl.State.ProjectIdentitySession(record)
		}
		conversation.RefreshContext(&ctrl.Config, record, project)
		conversation.SetWaking(dashboard.SessionWaking(sessionID))
		if dashboard.GoMode() != nil {
			conversation.SetDisplayTitle(dashboard.GoConversationTitle(conversation.SessionID()))
		}
	}
	refreshSubagentCounts(chats, dashboard)
}

func applyPolicyConfigKey(
	conversation *chat.ActiveChat,
	sessions core.SnapshotMap[string, wiretypes.RuntimeSessionView],
) {
	var keys []string
	if view := sessions.GetShared(conversation.SessionID()); view != nil {
		keys = view.PolicyConfigKeys
	}
	conversation.SetPolicyConfigKeys(keys)
}

// refreshSubagentCounts hands every open conversation the dashboard's count
// of its sub-agents and of how many are working, which the composer footer
// displays.
//
// The working count changes whenever a child's worker reports different
// activity, which is not a change to any record, so it is refreshed from the
// worker updates as well as with the records (I2-7).
func refreshSubagentCounts(chats map[string]*chat.ActiveChat, dashboard *tui.DashboardState) {
	for _, sessionID := range slices.Sorted(maps.Keys(chats)) {
		conversation := chats[sessionID]
		session := conversation.SessionID()
		conversation.SetSubagentCount(dashboard.SubagentCountFor(session))
		conversation.SetReviewerCounts(dashboard.ReviewerCountsFor(session))
		conversation.SetStartReviewOffer(dashboard.StartReviewOffer(session))
		conversation.SetSubagentWorkingCount(dashboard.WorkingSubagentCountFor(session))
	}
}

// nextWorkspace is the tab to show after a feed frame: a workspace the user
// just created once the frame carries it, else the active tab while it
// exists, else the first. pending is the dashboard's pending selection,
// cleared once the frame carries it (Rust: `&mut Option<String>`).
func nextWorkspace(active *string, pending **string, names map[string]string) *string {
	if created := *pending; created != nil {
		if _, ok := names[*created]; ok {
			*pending = nil
			return created
		}
	}
	if active != nil {
		if _, ok := names[*active]; ok {
			id := *active
			return &id
		}
	}
	if len(names) == 0 {
		return nil
	}
	first := slices.Min(slices.Collect(maps.Keys(names)))
	return &first
}

func (c *dashboardContext) setPriority(decisions *core.PriorityNotifications, activity *core.PriorityActivity) {
	if c.dashboard.SetPriority(decisions, activity) {
		if c.activityReadTask != nil {
			c.activityReadTask.abort()
			c.activityReadTask = nil
		}
		c.activityRead = receipt{}
	}
}
