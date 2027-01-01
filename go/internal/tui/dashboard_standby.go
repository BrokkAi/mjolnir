// Port of mj-tui/src/dashboard_standby.rs.

package tui

import (
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// SetCurrentSession records the conversation the focused pane shows, which
// decides which project the compact Sessions list belongs to. Nil empties the
// pane.
func (d *DashboardState) SetCurrentSession(sessionID *string) {
	d.SetPaneSession(d.navigation.layout().Focused(), sessionID)
}

// SetPaneSession assigns the conversation a pane should show before
// background loading. Background completion never changes this assignment.
func (d *DashboardState) SetPaneSession(pane PaneId, sessionID *string) {
	if !d.navigation.assign(pane, sessionID) {
		return
	}
	d.markLayoutModified()
	d.clampSelections()
}

// SessionActivityAtMs is when this session's materialized projection last
// changed, in milliseconds since the epoch. ok is false while nothing has
// been projected for it yet.
func (d *DashboardState) SessionActivityAtMs(sessionID string) (at uint64, ok bool) {
	detail, found := (*d.sessionDetails.Get())[sessionID]
	if !found || detail == nil || detail.lastActivityAtMs == nil {
		return 0, false
	}
	return *detail.lastActivityAtMs, true
}

// CurrentSessionID is the session the focused pane shows, if it is not
// empty. While Priority fills the viewport the pane shows nothing, so this is
// empty whatever the pane still holds: a key, an alert, a receipt or a menu
// that asks "what is on screen" gets no session to act on.
func (d *DashboardState) CurrentSessionID() (string, bool) {
	if d.ViewingPriority() {
		return "", false
	}
	return d.navigation.selected()
}

// AttachedSessionID is the session the focused pane holds, shown or not: the
// conversation that stays attached behind Priority and returns with it. Only
// bookkeeping that follows the attachment, not the screen, asks here.
func (d *DashboardState) AttachedSessionID() (string, bool) {
	return d.navigation.selected()
}

// SetOpeningSession records the session an attach is running for, or clears
// it (nil) when the attach settles.
func (d *DashboardState) SetOpeningSession(sessionID *string) {
	if sessionID == nil {
		d.openingSession = nil
		return
	}
	if d.openingSession != nil && *d.openingSession == *sessionID {
		return
	}
	session := *sessionID
	d.openingSession = &session
}

// OpeningSession is the session an attach is still running for, if any.
func (d *DashboardState) OpeningSession() (string, bool) {
	if d.openingSession == nil {
		return "", false
	}
	return *d.openingSession, true
}

// SelectedSessionID is the session the Sessions pane has selected. The
// conversation on screen follows this, so moving the selection moves the
// transcript.
func (d *DashboardState) SelectedSessionID() (string, bool) {
	return d.CurrentSessionID()
}

// ChatInputAvailable reports that no lifecycle transition owns the session:
// lifecycle ownership excludes input on every live chat presentation.
func (d *DashboardState) ChatInputAvailable(sessionID string) bool {
	return d.TransitionKind(sessionID) == nil && d.TransitionFailureKind(sessionID) == nil
}

// dashboardVerdictEqual is SessionVerdict's PartialEq for snapshot maps.
func dashboardVerdictEqual(a, b *wiretypes.SessionVerdict) bool { return a.Equal(*b) }

func (d *DashboardState) SetSessionVerdicts(verdicts core.SnapshotMap[string, wiretypes.SessionVerdict]) {
	changed := false
	for id, verdict := range d.sessionVerdicts.Get().Changes(verdicts, dashboardVerdictEqual) {
		changed = true
		var mirror *int64
		if verdict != nil {
			mirror = verdict.PublishedMirrorAtMs
		}
		row := d.state.Get().Sessions.GetShared(id)
		if row == nil || core.ValueEqual(row.PublishedMirrorAtMs, mirror) {
			continue
		}
		patched := *row
		patched.PublishedMirrorAtMs = mirror
		rows := &d.state.Mut().Sessions
		rows.Insert(id, patched)
		// Preserve any outstanding local edit for the next reconciliation.
		if baseline := d.presentedRecords.GetShared(id); baseline == row {
			d.presentedRecords.CopyEntry(*rows, id, true)
		} else if baseline != nil {
			original := *baseline
			original.PublishedMirrorAtMs = mirror
			d.presentedRecords.Insert(id, original)
		}
	}
	if changed {
		d.sessionVerdicts.Set(verdicts)
		d.RebuildResumeRows()
	}
}

// setSessionVerdict is a test helper.
func (d *DashboardState) setSessionVerdict(sessionID string, verdict wiretypes.SessionVerdict) {
	verdicts := *d.sessionVerdicts.Get()
	verdicts.Insert(sessionID, verdict)
	d.SetSessionVerdicts(verdicts)
}

// sessionVerdictOK is the verdict the live feed holds for a session, else the
// one its loaded stopped record carries, and whether either was present.
func sessionVerdictOK(
	id string,
	verdicts core.SnapshotMap[string, wiretypes.SessionVerdict],
	stopped core.SnapshotMap[string, client.SessionRecordWithVerdict],
) (wiretypes.SessionVerdict, bool) {
	if verdict, ok := verdicts.Get(id); ok {
		return verdict, true
	}
	if cached := stopped.GetShared(id); cached != nil {
		return cached.Verdict, true
	}
	return wiretypes.SessionVerdict{}, false
}

// sessionVerdict is the verdict the live feed holds for a session, else the
// one its loaded stopped record carries.
func sessionVerdict(
	id string,
	verdicts core.SnapshotMap[string, wiretypes.SessionVerdict],
	stopped core.SnapshotMap[string, client.SessionRecordWithVerdict],
) wiretypes.SessionVerdict {
	verdict, _ := sessionVerdictOK(id, verdicts, stopped)
	return verdict
}

// sessionTransition is the session's lifecycle transition: the daemon's, or
// the local operation still waiting for the daemon to own it.
func sessionTransition(verdict wiretypes.SessionVerdict, operation *SessionOperationDisplay) *core.SessionTransitionKind {
	if verdict.Transition != nil {
		return verdict.Transition
	}
	if operation != nil && operation.operationID == nil {
		return operation.kind.TransitionKind()
	}
	return nil
}

func (d *DashboardState) verdict(sessionID string) wiretypes.SessionVerdict {
	return sessionVerdict(sessionID, *d.sessionVerdicts.Get(), d.stoppedRecords)
}

func (d *DashboardState) StartReviewOffer(id string) wiretypes.SessionOffer {
	return d.verdict(id).StartReview
}

func (d *DashboardState) verdictOK(sessionID string) (wiretypes.SessionVerdict, bool) {
	return sessionVerdictOK(sessionID, *d.sessionVerdicts.Get(), d.stoppedRecords)
}

func (d *DashboardState) pendingLocalSessionOperation(sessionID string) (SessionOperationKind, bool) {
	operation := d.sessionOperations.Get().GetShared(sessionID)
	if operation == nil || operation.operationID != nil {
		return 0, false
	}
	return operation.kind, true
}

// TransitionKind is the session's lifecycle transition, nil when none. A
// terminal request may be awaiting acknowledgement; its local progress
// presentation fills the gap until the daemon publishes operation ownership.
func (d *DashboardState) TransitionKind(sessionID string) *core.SessionTransitionKind {
	return sessionTransition(d.verdict(sessionID), d.sessionOperations.Get().GetShared(sessionID))
}

// SessionFailed reports whether the session's target failed, so there is no
// worker to attach to. Opening one is a decision (read the transcript, or
// recover it), which is why the automatic startup pick and the selection
// follow leave it alone and the band explains instead.
func (d *DashboardState) SessionFailed(sessionID string) bool {
	session := d.state.Get().Sessions.GetShared(sessionID)
	return session != nil && session.State == core.SessionStateError
}

// sessionFailureText is what to show for a failed session: its recorded
// error, or a plain sentence when the daemon recorded none.
func (d *DashboardState) sessionFailureText(sessionID string) string {
	if session := d.state.Get().Sessions.GetShared(sessionID); session != nil && session.LastError != nil {
		return *session.LastError
	}
	return l10n.T("The session's worker is no longer running.")
}

func (d *DashboardState) stoppedNotificationRow(sessionID string) bool {
	session := d.state.Get().Sessions.GetShared(sessionID)
	return session != nil && !session.State.IsActive() &&
		d.isListedTopLevelSession(session, session.WorkspaceID)
}

func recoveryRefusal(id string, verdict wiretypes.SessionVerdict) string {
	if refusal, ok := verdict.RecoveryHold().Refusal(id, verdict.Transition); ok {
		return refusal.MessageIn(l10n.Current())
	}
	return ""
}

// The actions menu can be available even when a configuration failure
// has no recorded failure to dismiss.
func (d *DashboardState) stoppedFailureGuidance(sessionID string) string {
	if refusal := recoveryRefusal(sessionID, d.verdict(sessionID)); refusal != "" {
		return refusal
	}
	hints := []string{l10n.T("Sessions")}
	enter := d.keyLabels(CommandIdOpenSession)
	if session := d.state.Get().Sessions.GetShared(sessionID); session != nil && len(enter) > 0 {
		if _, blocked := unresumableReason(session.State); !blocked {
			hints = append(hints, enter[0]+" "+l10n.T("Resume"))
		}
	}
	actions := spec(CommandIdSessionActions).label.T()
	if keys := d.keyLabels(CommandIdSessionActions); len(keys) > 0 {
		actions = keys[0] + " " + actions
	}
	if _, ready := dismissNotificationAvailableFor(d, sessionID).(AvailabilityReady); ready {
		actions += " " + chat.ThemeGlyphs().Navigate + " " + spec(CommandIdDismissNotification).label.T()
	}
	return strings.Join(append(hints, actions), chat.FooterSeparator())
}

// NoticeNamingWorkspace makes a daemon notice about a session in another
// workspace name that workspace first, so a footer that cuts the tail still
// says where to look.
func (d *DashboardState) NoticeNamingWorkspace(sessionID string, text string) string {
	session := d.state.Get().Sessions.GetShared(sessionID)
	if session == nil {
		return text
	}
	if active := *d.activeWorkspaceID.Get(); active != nil && *active == session.WorkspaceID {
		return text
	}
	name := d.workspaceDisplayName(session.WorkspaceID)
	return l10n.F("In workspace %s: %s", name, text)
}

// SetSessionNotice shows a daemon notice about sessionID, or about no
// session when it is empty, that reports the daemon event key names. The bar
// names only another workspace (NoticeNamingWorkspace), so the notice itself
// fits one row (#3083); Recent messages also names the session, which several
// launching at once need. The log keeps one entry per event, so a launch
// showing the change it reported again adds none.
func (d *DashboardState) SetSessionNotice(sessionID string, text string, key chat.NoticeKey) chat.NoticeID {
	logged := text
	if sessionID != "" {
		logged = l10n.F("Session %s: %s", d.SessionNoticeTitle(sessionID), text)
	}
	return d.notices.SetWithLog(d.NoticeNamingWorkspace(sessionID, text), d.NoticeNamingWorkspace(sessionID, logged), key)
}

// TransitionFailureKind is the durable transition that failed before it
// could return to an ordinary state, nil when none.
func (d *DashboardState) TransitionFailureKind(sessionID string) *core.SessionTransitionKind {
	return d.verdict(sessionID).TransitionFailure
}

// DashboardStateTransitionAcceptsPrompts is Rust's
// DashboardState::transition_accepts_prompts: the lifecycle transitions which
// retain an editable prompt.
func DashboardStateTransitionAcceptsPrompts(kind core.SessionTransitionKind) bool {
	return kind == core.SessionTransitionKindStarting ||
		kind == core.SessionTransitionKindResuming ||
		kind == core.SessionTransitionKindMoving
}

// standbyPromptSession is the selected session whose prompt band shows the
// standby composer: a Starting, Resuming, or Moving transition parks the
// conversation behind it, or an attach for the session is in flight.
// Stopping, Destroying, and failed transitions keep the status panel
// instead: there is no conversation to type toward.
func (d *DashboardState) standbyPromptSession() (string, bool) {
	sessionID, ok := d.CurrentSessionID()
	if !ok || d.SessionFailed(sessionID) || d.TransitionFailureKind(sessionID) != nil {
		return "", false
	}
	transition := d.TransitionKind(sessionID)
	parked := (transition != nil && DashboardStateTransitionAcceptsPrompts(*transition)) ||
		(d.openingSession != nil && *d.openingSession == sessionID)
	if !parked {
		return "", false
	}
	return sessionID, true
}

// standbyPromptMut is the standby composer a session's prompt band is
// editing, creating it on first use so every host path (seeding, keys,
// paste, render) shares one instance.
func (d *DashboardState) standbyPromptMut(sessionID string) *chat.ChatState {
	reviewers := d.ReviewerCountsFor(sessionID)
	prompt, ok := d.standbyPrompts[sessionID]
	if !ok {
		prompt = d.buildStandbyPrompt(sessionID)
		d.standbyPrompts[sessionID] = prompt
	}
	prompt.SetReviewerCounts(reviewers)
	return prompt
}

func (d *DashboardState) buildStandbyPrompt(sessionID string) *chat.ChatState {
	header := d.standbyPromptHeader(sessionID)
	return chat.ChatStateStandby(sessionID, d.config.Get(), header, d.notices)
}

// standbyPromptHeader is the session-list columns a standby composer shows
// in its header.
func (d *DashboardState) standbyPromptHeader(sessionID string) chat.SessionHeaderIdentity {
	header := chat.SessionHeaderIdentity{
		SubagentCount: d.SubagentCountFor(sessionID),
		Reviewers:     d.ReviewerCountsFor(sessionID),
	}
	session := d.state.Get().Sessions.GetShared(sessionID)
	if session == nil {
		return header
	}
	header.Target = d.state.Get().ProjectIdentitySession(session).
		ProjectTarget(d.config.Get(), session.TargetTemplateID)
	header.Profile = session.LastProfile
	if d.goMode != nil {
		header.Title = d.GoConversationTitle(session.ID)
	} else {
		header.Title = d.sessionName(session).String()
	}
	harness := session.HarnessKind
	header.HarnessKind = &harness
	return header
}

// SeedStandbyPrompt seeds the standby composer from a warm chat's input, so a
// restart carries the text on screen through the transition instead of
// blanking it.
func (d *DashboardState) SeedStandbyPrompt(sessionID string, text string) {
	if text == "" {
		return
	}
	d.standbyPromptMut(sessionID).SetDraft(text)
}

// StandbyQuestionDrafts drains a session's standby composer and returns its
// question drafts, for the chat open that adopts them.
func (d *DashboardState) StandbyQuestionDrafts(sessionID string) []chat.ChatElicitationDraft {
	composer, ok := d.standbyPrompts[sessionID]
	if !ok {
		return nil
	}
	composer.DrainComposer()
	return composer.ElicitationDrafts()
}

// TakeStandbyPromptDraft removes a session's standby composer and returns its
// draft.
func (d *DashboardState) TakeStandbyPromptDraft(sessionID string) (string, bool) {
	standby, ok := d.standbyPrompts[sessionID]
	if !ok {
		return "", false
	}
	delete(d.standbyPrompts, sessionID)
	return standby.Draft(), true
}

func (d *DashboardState) RetainStartupReceipt(sessionID string, prompt chat.StartupPrompt, inheritedDraft *string) {
	d.standbyPromptMut(sessionID).RetainStartupReceipt(prompt, inheritedDraft)
}

func (d *DashboardState) RetainUnsentPrompt(sessionID string, prompt chat.StartupPrompt, reason string) {
	d.standbyPromptMut(sessionID).RetainUnsentPrompt(prompt, reason)
}

func (d *DashboardState) SettleStartupPreview(sessionID string, commandID string) {
	if standby, ok := d.standbyPrompts[sessionID]; ok {
		standby.SettleStartupPreview(commandID)
	}
}

func (d *DashboardState) RestoreStartupPrompt(sessionID string, prompt chat.StartupPrompt) error {
	return d.standbyPromptMut(sessionID).RestoreStartupPrompt(prompt)
}

// StartupPromptWithdrawn applies the daemon's answer to a withdrawal: Rust's
// Result<bool, String> is (withdrawn, err).
func (d *DashboardState) StartupPromptWithdrawn(sessionID string, prompt chat.StartupPrompt, withdrawn bool, err error) (bool, error) {
	return d.standbyPromptMut(sessionID).StartupPromptWithdrawn(prompt, withdrawn, err)
}

// SetStandbyMoveOrigin is Rust's set_standby_move_origin with its
// Option<(u64, Option<String>)> as a *chat.ComposerMoveOrigin.
func (d *DashboardState) SetStandbyMoveOrigin(sessionID string, origin *chat.ComposerMoveOrigin) {
	d.standbyPromptMut(sessionID).SetComposerMoveOrigin(origin)
}

func (d *DashboardState) SettleStandbyMoveOrigin(sessionID string, generation uint64, id *string, succeeded bool) {
	if standby, ok := d.standbyPrompts[sessionID]; ok {
		standby.SettleDeferredMoveOrigin(generation, id, succeeded)
	}
}

func (d *DashboardState) KeepStandbySubmissionAsDraft(sessionID string) {
	if standby, ok := d.standbyPrompts[sessionID]; ok {
		standby.KeepDeferredSubmissionAsDraft()
	}
}

// StandbySessionIDs lists the sessions with a standby composer, sorted.
func (d *DashboardState) StandbySessionIDs() []string {
	return slices.Sorted(maps.Keys(d.standbyPrompts))
}

func (d *DashboardState) HasStandbyComposer(sessionID string) bool {
	_, ok := d.standbyPrompts[sessionID]
	return ok
}

// StandbyPromptDraft is a snapshot of the standby composer's draft, without
// disturbing pending reads or image processing.
func (d *DashboardState) StandbyPromptDraft(sessionID string) (string, bool) {
	standby, ok := d.standbyPrompts[sessionID]
	if !ok {
		return "", false
	}
	return standby.Draft(), true
}

// StandbyComposerVersion is the version of the session's standby composer.
func (d *DashboardState) StandbyComposerVersion(sessionID string) (chat.ComposerVersion, bool) {
	standby, ok := d.standbyPrompts[sessionID]
	if !ok {
		return chat.ComposerVersion{}, false
	}
	return standby.ComposerVersion(), true
}

// TakeStandbyComposer removes a session's standby composer and hands over its
// live composer; nil when there is none.
func (d *DashboardState) TakeStandbyComposer(sessionID string) *chat.LiveComposer {
	standby, ok := d.standbyPrompts[sessionID]
	if !ok {
		return nil
	}
	delete(d.standbyPrompts, sessionID)
	return standby.TakeLiveComposer()
}

func (d *DashboardState) AdoptStandbyComposer(sessionID string, composer *chat.LiveComposer) {
	d.standbyPromptMut(sessionID).AdoptLiveComposer(composer)
}

func (d *DashboardState) StandbyStartupPrompts(sessionID string) []chat.StartupPrompt {
	standby, ok := d.standbyPrompts[sessionID]
	if !ok {
		return nil
	}
	return standby.StartupPrompts()
}

// DrainStandbyComposers drains every composer, including those hidden by
// navigation. A result belongs to its original owner.
func (d *DashboardState) DrainStandbyComposers() (changed bool, actions []DashboardAction) {
	for _, sessionID := range slices.Sorted(maps.Keys(d.standbyPrompts)) {
		standby := d.standbyPrompts[sessionID]
		changed = standby.HasComposerUpdates() || changed
		for _, prompt := range standby.TakePreparedStartupPrompts() {
			actions = append(actions, DashboardActionQueueStartupPrompt{SessionID: sessionID, Prompt: prompt})
			changed = true
		}
		if prompt, ok := standby.DrainComposer(); ok {
			actions = append(actions, DashboardActionQueueStartupPrompt{SessionID: sessionID, Prompt: prompt})
		}
	}
	return changed, actions
}

// handleStandbyPromptKey handles keys for the standby composer shown while a
// Starting/Resuming/Moving transition or an in-flight attach owns the
// selected session. It is the real composer, so the whole readline chord set
// edits the draft; only the dashboard's own pane keys are reserved.
// Everything configurable is matched by the prefix router before the key
// reaches here. Enter on a plain prompt returns QueueStartupPrompt so the
// host can have the daemon deliver it when the session is live; a command
// keeps the draft and explains. A non-nil result means the key was consumed,
// including as a no-op.
func (d *DashboardState) handleStandbyPromptKey(key tea.KeyMsg) DashboardAction {
	if d.focus != FocusPrompt {
		return nil
	}
	sessionID, ok := d.standbyPromptSession()
	if !ok {
		return nil
	}
	// Pane keys still belong to the dashboard; the prefix router has
	// already taken everything a user can rebind.
	if _, pane := paneCommandForKey(tea.KeyPressMsg(key.Key()), d.focus); pane {
		return nil
	}
	// On macOS the dashboard's primary accelerator is represented by
	// SUPER, while the chat composer implements readline controls as
	// CONTROL. Once the dashboard has declined the chord, keep that
	// platform convention from turning Ctrl-A/K/Y into inserted text.
	key = standbyPromptKey(key)
	switch action := d.standbyPromptMut(sessionID).HandleKey(key).(type) {
	case chat.ChatActionCycleFocus:
		d.CycleFocus(action.Reverse)
	case chat.ChatActionPrompt:
		d.recordEventHandled()
		prompt, ok := d.standbyPromptMut(sessionID).LatestStartupPrompt()
		if !ok {
			panic("submitted standby prompt has a preview")
		}
		return DashboardActionQueueStartupPrompt{SessionID: sessionID, Prompt: prompt}
	case chat.ChatActionRemoveQueuedPrompt:
		// Up recalled the newest queued prompt into the composer. The
		// preview is gone here already; the daemon must drop its copy
		// too, or it would send the original when the session is ready.
		d.recordEventHandled()
		prompt := d.standbyPromptMut(sessionID).RecalledStartupPrompt(action.ID, action.Text)
		return DashboardActionWithdrawStartupPrompt{SessionID: sessionID, Prompt: prompt}
	case chat.ChatActionPasteFromClipboard, chat.ChatActionAttachPaste, chat.ChatActionAttach:
		d.standbyPromptMut(sessionID).DispatchComposerAction(action)
	default:
	}
	d.recordEventHandled()
	return DashboardActionNone{}
}
