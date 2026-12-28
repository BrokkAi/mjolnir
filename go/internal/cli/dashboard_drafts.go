// Port of mj-cli/src/dashboard/drafts.rs.

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// prepareAttachDraft transfers the latest local draft into both sides of an
// asynchronous attach: the chat being prepared and the composer the person
// can edit meanwhile.
func prepareAttachDraft(cache *composerDraftCache, dashboard *tui.DashboardState, session *core.SessionRecord) string {
	if text, ok := dashboard.StandbyPromptDraft(session.ID); ok {
		cache.capture(session.ID, text, session.DraftInput)
	}
	draft := cache.open(session.ID, session.DraftInput).Text
	if !dashboard.HasStandbyComposer(session.ID) {
		dashboard.SeedStandbyPrompt(session.ID, draft)
	}
	return draft
}

// captureEditorDraft: standby owns the composer while attaching; otherwise
// the warm chat owns it. In particular an empty standby must win over an
// older warm draft.
func captureEditorDraft(cache *composerDraftCache, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat, sessionID string, inherited string) {
	text, ok := dashboard.StandbyPromptDraft(sessionID)
	if !ok {
		active, found := chats[sessionID]
		if !found {
			return
		}
		text = active.Draft()
	}
	cache.capture(sessionID, text, inherited)
}

// localComposerDraft is the session's unsent composer text as this
// terminal holds it: the standby composer, the warm chat, or the cache.
func localComposerDraft(cache *composerDraftCache, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat, sessionID string, inherited string) string {
	if text, ok := dashboard.StandbyPromptDraft(sessionID); ok {
		return text
	}
	if active, ok := chats[sessionID]; ok {
		return active.Draft()
	}
	if draft, ok := cache.get(sessionID); ok {
		return draft.Text
	}
	return inherited
}

// installWorkspaceDraft puts a recovered draft into every composer of the
// session, merged with text typed while the recovery ran.
func installWorkspaceDraft(cache *composerDraftCache, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat, sessionID string, inherited string, text string) error {
	current := localComposerDraft(cache, dashboard, chats, sessionID, inherited)
	finalText := text
	if current != "" && current != text {
		merged, err := core.MergeDrafts(current, text)
		if err != nil {
			return err
		}
		finalText = merged
	}
	if active, ok := chats[sessionID]; ok {
		active.SetDraft(finalText)
	}
	if dashboard.HasStandbyComposer(sessionID) {
		dashboard.SeedStandbyPrompt(sessionID, finalText)
	}
	cache.capture(sessionID, finalText, inherited)
	return nil
}

// chatDaemonRequests keeps ordering within a session while independent
// sessions dispatch concurrently. Attached and detached producers use this
// same bridge owner.
func chatDaemonRequests(bridges map[string]chat.ChatDaemonSender, sessionID string, updates *async.Unbounded[dashboardIoUpdate], notices chat.Notices) chat.ChatDaemonSender {
	if sender, ok := bridges[sessionID]; ok {
		return sender
	}
	persistence := async.NewUnbounded[chat.ChatDaemonRequest]()
	refusals := updates
	core.Spawn(func() struct{} {
		for {
			request, ok := persistence.Recv(context.Background())
			if !ok {
				return struct{}{}
			}
			// A review action's refusal is a sentence for the person who
			// pressed the key, so it comes back to the chat rather than
			// only into the log.
			var refusalSession *string
			if review, ok := request.(chat.ChatDaemonRequestStartTurnReview); ok {
				refusalSession = &review.SessionID
			}
			err := sendChatDaemonRequest(context.Background(), request)
			if err != nil && refusalSession != nil {
				report(refusals, dashboardIoUpdate(dashboardIoUpdateReviewRefused{
					sessionID: *refusalSession,
					message:   client.FailureText(err),
				}))
			}
			if err != nil {
				slog.Warn("could not persist chat state through the daemon", "error", err.Error())
				notices.SetFailure(l10n.F("Could not persist Prompt state: %v", client.FailureText(err)))
			}
		}
	})
	bridges[sessionID] = persistence
	return persistence
}

// sendChatDaemonRequest delivers one chat request over its own daemon
// connection.
func sendChatDaemonRequest(ctx context.Context, request chat.ChatDaemonRequest) error {
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return err
	}
	defer daemon.Close()
	switch request := request.(type) {
	case chat.ChatDaemonRequestRecordAbandonedPrompt:
		return daemon.RecordAbandonedPrompt(ctx, request.SessionID, request.BundleID, request.Text)
	case chat.ChatDaemonRequestStartTurnReview:
		api, err := daemon.HTTP(ctx)
		if err != nil {
			return err
		}
		return api.StartTurnReview(ctx, request.SessionID)
	}
	return fmt.Errorf("unknown chat daemon request %T", request) //l10n:ignore internal invariant that never reaches a person
}

// pendingDraftRecovery is a recovered draft waiting for the composer save
// that retires its source.
type pendingDraftRecovery struct {
	revision   uint64
	generation uint64
	name       string
}

// finish reports the recovery's end. A refresh keeps the current manager
// busy until its final snapshot arrives: the answer is the generation to
// reload, if any.
func (r pendingDraftRecovery) finish(dashboard *tui.DashboardState, err error) *uint64 {
	if err != nil {
		reportRecoveryError(dashboard, r.generation, l10n.F("Could not save recovered draft for %s: %s", r.name, client.FailureText(err)))
		return nil
	}
	dashboard.WorkspaceDraftNotice(r.generation, l10n.F("Recovered draft into %s.", r.name))
	if dashboard.WorkspaceManagementIsCurrent(r.generation) {
		generation := r.generation
		return &generation
	}
	return nil
}

func reportRecoveryError(dashboard *tui.DashboardState, generation uint64, message string) {
	if !dashboard.FinishWorkspaceManagement(generation, nil, errors.New(message), false).Foreground {
		dashboard.SetNotice(message)
	}
}

// workspaceDraftRecoveryError refuses a recovery into a session whose
// composer already holds unsent text, before the draft is consumed.
func (c *dashboardContext) workspaceDraftRecoveryError(sessionID string) *string {
	var inherited string
	if record := c.chatSessionRecord(sessionID); record != nil {
		inherited = record.DraftInput
	}
	current := localComposerDraft(&c.composerDrafts, c.dashboard, c.chats, sessionID, inherited)
	if current == "" {
		return nil
	}
	message := l10n.F(
		"Session %s already has unsent text in its composer. Send or clear it first.",
		c.sessionNoticeName(sessionID),
	)
	return &message
}

// applyWorkspaceDraftRecovery installs a recovered draft into the session's
// composers and schedules the save that retires its source; a draft that
// cannot merge leaves both the composer and the source as they are.
func (c *dashboardContext) applyWorkspaceDraftRecovery(generation uint64, source core.RetiredDetachedDraft, sessionID string, text string) {
	var inherited string
	if record := c.chatSessionRecord(sessionID); record != nil {
		inherited = record.DraftInput
	}
	name := c.sessionNoticeName(sessionID)
	if err := installWorkspaceDraft(&c.composerDrafts, c.dashboard, c.chats, sessionID, inherited, text); err != nil {
		reportRecoveryError(c.dashboard, generation, l10n.F(
			"Could not merge recovered draft into %s: %v. Your composer and the detached draft were both kept.",
			name, err))
		return
	}
	revision := c.composerDrafts.retireDraft(sessionID, source)
	if c.pendingDraftRecoveries == nil {
		c.pendingDraftRecoveries = map[string][]pendingDraftRecovery{}
	}
	c.pendingDraftRecoveries[sessionID] = append(c.pendingDraftRecoveries[sessionID], pendingDraftRecovery{
		revision:   revision,
		generation: generation,
		name:       name,
	})
	c.flushComposerDraft(sessionID, true)
}

// finishWorkspaceDraftSaves ends the recoveries the save of revision
// covered, and refreshes the manager that asked for them.
func (c *dashboardContext) finishWorkspaceDraftSaves(sessionID string, revision uint64, err error) {
	recoveries, ok := c.pendingDraftRecoveries[sessionID]
	if !ok {
		return
	}
	var reloadGeneration *uint64
	remaining := recoveries[:0:0]
	for _, recovery := range recoveries {
		if recovery.revision > revision {
			remaining = append(remaining, recovery)
			continue
		}
		if generation := recovery.finish(c.dashboard, err); generation != nil {
			reloadGeneration = generation
		}
	}
	if len(remaining) == 0 {
		delete(c.pendingDraftRecoveries, sessionID)
	} else {
		c.pendingDraftRecoveries[sessionID] = remaining
	}
	if reloadGeneration != nil {
		spawnWorkspaceDraftsReload(*reloadGeneration, c.dashboardIoTx)
	}
}

func (c *dashboardContext) chatDaemonRequests(sessionID string) chat.ChatDaemonSender {
	if c.composerDaemonRequests == nil {
		c.composerDaemonRequests = map[string]chat.ChatDaemonSender{}
	}
	return chatDaemonRequests(c.composerDaemonRequests, sessionID, c.dashboardIoTx, c.notices)
}

// sessionAttachmentFor is the session's attachment, made when it has none
// (Rust's `attachments.entry(id).or_default()`).
func (c *dashboardContext) sessionAttachmentFor(sessionID string) *sessionAttachment {
	if c.attachments == nil {
		c.attachments = map[string]*sessionAttachment{}
	}
	attachment, ok := c.attachments[sessionID]
	if !ok {
		attachment = newSessionAttachment()
		c.attachments[sessionID] = attachment
	}
	return attachment
}

// saveQuestionDraft caches pending question forms from the warm chat before
// it is replaced. The composer itself is tracked by composerDraftCache.
func (c *dashboardContext) saveQuestionDraft(sessionID string) {
	active, ok := c.chats[sessionID]
	if !ok {
		return
	}
	drafts := active.ElicitationDrafts()
	if len(drafts) == 0 {
		// A request was answered or removed while this session was away;
		// retaining its old entry would make a later attach look like a
		// new pending request.
		delete(c.questionDrafts, sessionID)
		return
	}
	capturedEventOrdinal := active.LatestEventOrdinal()
	cached := make([]cachedQuestionDraft, 0, len(drafts))
	for _, draft := range drafts {
		cached = append(cached, cachedQuestionDraft{Draft: draft, CapturedEventOrdinal: capturedEventOrdinal})
	}
	if c.questionDrafts == nil {
		c.questionDrafts = map[string][]cachedQuestionDraft{}
	}
	c.questionDrafts[sessionID] = cached
}

func (c *dashboardContext) reconcileQuestionDrafts() {
	for sessionID, drafts := range c.questionDrafts {
		if !c.controller.State.Sessions.ContainsKey(sessionID) {
			delete(c.questionDrafts, sessionID)
			continue
		}
		projectionOrdinal, pending, ok := c.dashboard.PendingElicitations(sessionID)
		if !ok {
			// A startup summary has no complete pending-request list yet;
			// keep the cache until its accepted full projection arrives.
			continue
		}
		kept := make([]cachedQuestionDraft, 0, len(drafts))
		for _, draft := range drafts {
			if !questionDraftProjectionIsCurrent(draft.CapturedEventOrdinal, projectionOrdinal) {
				// The active feed may have captured a newer local form than
				// the dashboard's last accepted full projection.
				kept = append(kept, draft)
				continue
			}
			// Reviewer requests live in the sidecar review projection, not
			// in the primary materialized session. The attached chat
			// validates those by source/role when it is restored.
			if draft.Draft.Reviewer() || questionDraftMatchesAny(&draft.Draft, pending) {
				kept = append(kept, draft)
			}
		}
		if len(kept) == 0 {
			delete(c.questionDrafts, sessionID)
		} else {
			c.questionDrafts[sessionID] = kept
		}
	}
}

func questionDraftMatchesAny(draft *chat.ChatElicitationDraft, pending []core.ElicitationRequest) bool {
	for index := range pending {
		if draft.Matches(&pending[index]) {
			return true
		}
	}
	return false
}

func (c *dashboardContext) restoreQuestionDraft(sessionID string, active *chat.ActiveChat) {
	drafts, ok := c.questionDrafts[sessionID]
	if !ok {
		return
	}
	delete(c.questionDrafts, sessionID)
	// ActiveChat defers reviewer restoration when the reviewer stream has
	// not surfaced its form yet. A false result here means the projection
	// has no matching pending request, so retaining the entry would allow a
	// stale answer to return on a later attach.
	restored := make([]chat.ChatElicitationDraft, 0, len(drafts))
	for _, cached := range drafts {
		restored = append(restored, cached.Draft)
	}
	active.RestoreElicitationDrafts(restored)
}

// openChatSession opens the session in the conversation. The replaced view
// is saved and the new chat attaches in the background.
func (c *dashboardContext) openChatSession(sessionID string) {
	pane := c.dashboard.ConversationPane()
	c.dashboard.FocusPane(pane)
	// Opening a session shows it, even over Priority.
	c.dashboard.ShowSession()
	c.openChatSessionInto(pane, sessionID)
}

func (c *dashboardContext) openChatSessionInto(pane tui.PaneId, sessionID string) {
	if !c.dashboard.HasConversationPane(pane) {
		return
	}
	native := c.dashboard.IsNativeAgent(sessionID)
	if !native && !c.sessionInActiveWorkspace(sessionID) {
		return
	}
	if outgoing, ok := c.dashboard.PaneSession(pane); ok && outgoing != sessionID {
		c.selection.Clear()
		// A visible form keeps its chat and clipboard result channel.
		// Parking and immediately re-adopting would replace the channel
		// underneath a read accepted by the retained form.
		formRetained := chatRetainedWithoutConversation(c.dashboard, c.chats, outgoing)
		if !formRetained {
			c.parkChatComposer(outgoing)
		}
		// Save the outgoing conversation, then drop it unless the
		// notification form still owns its live chat.
		c.captureComposerDraft(outgoing)
		c.saveQuestionDraft(outgoing)
		c.recordChatDetach(outgoing)
		if outgoingPane, ok := c.dashboard.PaneForSession(outgoing); ok && outgoingPane == pane && !formRetained {
			c.dropChat(outgoing)
		}
	}
	c.dashboard.SetPaneSession(pane, &sessionID)
	if native {
		c.cancelChatOpenIn(pane)
		return
	}
	// A stopped sub-agent has no worker to attach to, and an attach would
	// wait out its timeout and leave the pane empty. Its conversation is
	// stored, so read that instead.
	if c.dashboard.IsStoppedSubagent(sessionID) {
		c.cancelChatOpenIn(pane)
		if c.dashboard.BeginStoppedSubagent(sessionID) {
			spawnStoppedSubagentTranscript(sessionID, c.dashboardIoTx)
		}
		return
	}
	c.captureComposerDraft(sessionID)
	attachment := c.sessionAttachmentFor(sessionID)
	attachment.observePane(c.dashboard, pane, sessionID)
	if assignment, ok := c.dashboard.PaneAssignment(pane); ok {
		attachment.requestPane(pane, assignment)
	}
	attachment.selectSession(sessionID)
	c.saveQuestionDraft(sessionID)
	// A lifecycle owns the row's conversation until its authoritative
	// completion. Do not start an attach that can arrive after Stop/Move and
	// put a retiring chat back on screen.
	if c.dashboard.TransitionKind(sessionID) != nil ||
		c.dashboard.TransitionFailureKind(sessionID) != nil ||
		c.dashboard.SessionFailed(sessionID) {
		c.deferChatOpenIn(pane)
		return
	}
	// A suspended session has no worker to attach to; an attach would wait
	// out its timeout and report that opening did not respond (R4-11),
	// whichever pane asked.
	if c.dashboard.PaneSessionIsSuspended(sessionID) {
		c.releaseSuspendedPane(pane, sessionID)
		return
	}
	c.startChatAttach(sessionID)
	if attachment, ok := c.attachments[sessionID]; ok && attachment.pending() {
		c.dashboard.ReportOpening(sessionID, c.openingNotice(!c.dashboard.ViewingPriority()))
	}
}

// openingNotice is the notice for a pending attach. It offers Escape only
// when Escape cancels it (focusedPaneIsOpening): behind Priority it does not.
func (c *dashboardContext) openingNotice(cancellable bool) string {
	ellipsis := chat.ThemeGlyphs().Ellipsis
	key, quits := c.dashboard.FirstKeyLabel(tui.CommandIdQuitDetach)
	switch {
	case cancellable && quits:
		return l10n.F("Opening session%s Esc cancels; select another session to switch; %s quits.", ellipsis, key)
	case cancellable:
		return l10n.F("Opening session%s Esc cancels; select another session to switch.", ellipsis)
	case quits:
		return l10n.F("Opening session%s select another session to switch; %s quits.", ellipsis, key)
	default:
		return l10n.F("Opening session%s select another session to switch.", ellipsis)
	}
}

// syncOpeningNotice keeps a shown opening notice in step with the attach it
// reports and with the main view, which Priority can take over while the
// attach waits.
func (c *dashboardContext) syncOpeningNotice() {
	c.dashboard.SyncOpening(func(sessionID string) bool {
		attachment, ok := c.attachments[sessionID]
		return ok && attachment.pending()
	}, c.openingNotice(!c.dashboard.ViewingPriority()))
}

// startChatAttach is one session-keyed background preparation, shared by
// all display surfaces.
func (c *dashboardContext) startChatAttach(sessionID string) {
	if active, ok := c.chats[sessionID]; ok && active.SessionFeedOpen() {
		if composer := c.dashboard.TakeStandbyComposer(sessionID); composer != nil {
			active.AdoptLiveComposer(*composer)
			active.KeepDeferredSubmissionAsDraft()
		}
		c.acknowledgeVisibleChats()
		return
	}
	for _, entry := range c.dashboard.PaneSessions() {
		if entry.SessionID == sessionID {
			c.sessionAttachmentFor(entry.SessionID).observePane(c.dashboard, entry.Pane, sessionID)
		}
	}
	if attachment, ok := c.attachments[sessionID]; ok && attachment.pending() {
		return
	}
	sessionRecord, ok := c.controller.State.Sessions.Get(sessionID)
	if !ok {
		message := l10n.F("Unknown session %s", sessionID)
		c.dashboard.SetNotificationFormError(sessionID, &message)
		c.dashboard.ReportOpenFailure(sessionID, message)
		return
	}
	title := sessionRecord.ListedTitle()
	if c.dashboard.GoMode() != nil {
		title = c.dashboard.GoConversationTitle(sessionID)
	}
	harnessKind := sessionRecord.HarnessKind
	header := chat.SessionHeaderIdentity{
		Target: c.controller.State.ProjectIdentitySession(&sessionRecord).
			ProjectTarget(&c.controller.Config, sessionRecord.TargetTemplateID),
		Profile:       sessionRecord.LastProfile,
		Title:         title,
		HarnessKind:   &harnessKind,
		SubagentCount: c.dashboard.SubagentCountFor(sessionRecord.ID),
		Reviewers:     c.dashboard.ReviewerCountsFor(sessionRecord.ID),
	}
	sessions := c.workerCommandsTx
	notices := c.notices
	updates := c.dashboardIoTx
	bundleID := sessionRecord.BundleID
	if !c.dashboard.HasStandbyComposer(sessionID) {
		if active, ok := c.chats[sessionID]; ok {
			if composer := active.TakeLiveComposer(); composer != nil {
				c.dashboard.AdoptStandbyComposer(sessionID, composer)
			}
		}
	}
	// A draft typed while the session's transition ran belongs to this
	// composer now; it wins over the warm chat's older captured text.
	draft := prepareAttachDraft(&c.composerDrafts, c.dashboard, &sessionRecord)
	sessionContext := &chat.ChatSessionContext{
		Config:  c.controller.Config,
		Session: sessionRecord,
	}
	stored := sessionRecord.State == core.SessionStateParked || c.dashboard.SessionWaking(sessionID)
	persistence := c.chatDaemonRequests(sessionID)
	if c.openingChatSessions == nil {
		c.openingChatSessions = map[tui.PaneId]string{}
	}
	for _, entry := range c.dashboard.PaneSessions() {
		if entry.SessionID == sessionID {
			c.openingChatSessions[entry.Pane] = entry.SessionID
		}
	}
	c.dashboard.SetNotificationFormError(sessionID, nil)
	c.syncOpeningSession()
	sessionAttachmentSpawn(
		c.sessionAttachmentFor(sessionID),
		sessionID,
		attachTimeout,
		func(ctx context.Context) (*chat.PreparedChat, error) {
			var tail *core.MaterializedSession
			if stored {
				// No view follows to complete a shorter seed, so this reads as
				// much as a live view carries.
				var err error
				tail, err = storedTranscriptTail(ctx, sessionID, store.ProjectionTailItems)
				if err != nil {
					return nil, err
				}
			}
			managed, err := sessions.WaitForSession(ctx, sessionID, attachTimeout)
			if err != nil {
				return nil, err
			}
			// Only the blocking preparation needs a thread of its own.
			preparation := core.SpawnBlocking(func() chat.PreparedChat {
				// Converting the transcript belongs here too, not on the event loop.
				return chat.ActiveChatPrepareWithPersistence(
					managed.Client(),
					bundleID,
					sessionContext,
					sessions.Client(),
					header,
					draft,
					notices,
					persistence,
				).WithStoredTail(tail)
			})
			prepared, err := preparation.Join(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				return nil, l10n.Errorf("chat preparation task failed: %w", err)
			}
			return &prepared, nil
		},
		func(generation uint64, prepared *chat.PreparedChat, err error) {
			report(updates, dashboardIoUpdate(dashboardIoUpdateChatOpened{
				generation: generation,
				sessionID:  sessionID,
				prepared:   prepared,
				err:        err,
			}))
		},
	)
}

// Settings and the screen beneath it can each have a request in flight.
// Only a newer request for the same draft supersedes an existing job.
type pathJobs map[string]*pathInputJob

func (jobs *pathJobs) track(job *pathInputJob) {
	if *jobs == nil {
		*jobs = make(pathJobs)
	}
	if previous := (*jobs)[job.draft]; previous != nil {
		previous.cancelled.Store(true)
	}
	(*jobs)[job.draft] = job
}

// finish rejects late replies, including those already queued at cancellation.
func (jobs pathJobs) finish(job *pathInputJob) bool {
	if job == nil || jobs[job.draft] != job {
		return false
	}
	delete(jobs, job.draft)
	return true
}

func (jobs pathJobs) cancelStale(dashboard *tui.DashboardState) {
	for draft, job := range jobs {
		if !dashboard.HasPathDraft(draft) {
			delete(jobs, draft)
			job.cancelled.Store(true)
		}
	}
}

// The dialog handles even a cancelled validation reply so it can end its wait.
func (c *dashboardContext) trackPathInput(cancelled *atomic.Bool) {
	c.pathChecks.track(&pathInputJob{draft: c.dashboard.PathInputContext(), cancelled: cancelled})
}

// trackDiscovery remembers the project discovery in flight. The picker waits
// for one answer at a time, so a new discovery cancels the last.
func (c *dashboardContext) trackDiscovery(job *pathInputJob) {
	if previous := c.discoveryJob; previous != nil {
		previous.cancelled.Store(true)
	}
	c.discoveryJob = job
}

func (c *dashboardContext) cancelStalePathInput() {
	c.pathChecks.cancelStale(c.dashboard)
	c.completions.cancelStale(c.dashboard)
	// A discovery belongs to the picker that asked, not to the path draft.
	if job := c.discoveryJob; job != nil {
		if current, ok := c.dashboard.ProjectDiscoveryContext(); !ok || current != job.draft {
			c.discoveryJob = nil
			job.cancelled.Store(true)
		}
	}
}
