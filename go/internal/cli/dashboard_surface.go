// Port of mj-cli/src/dashboard/surface.rs.

package cli

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"unicode/utf16"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// postSystemNotification posts one desktop notification with the
// platform's own helper. Output is piped and discarded so a helper's stderr
// cannot reach the terminal that the dashboard is drawing on. Blocking: run
// it off the loop.
func postSystemNotification(notification tui.Notification) error {
	title := fmt.Sprintf("mj: %s", notification.SessionTitle)
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("osascript", "-e", fmt.Sprintf(
			"display notification %s with title %s",
			applescriptString(notification.Body),
			applescriptString(title),
		))
	case "windows":
		command = windowsToastCommand(title, notification.Body)
	default:
		command = exec.Command("notify-send", "--app-name=mj", title, notification.Body)
	}
	output, err := core.RunWithInput(command, []byte{})
	if err != nil {
		return err
	}
	if !output.Status.Success() {
		// The program as it was named, as Command::get_program reports it.
		return fmt.Errorf("%s exited with %s: %s", command.Args[0], output.Status, strings.TrimSpace(string(output.Stderr))) //l10n:ignore only logged
	}
	return nil
}

// windowsToastScript shows a toast through the WinRT notification API. `mj`
// registers no app ID of its own, so the toast is posted under the one
// Windows registers for PowerShell. The script is passed encoded and the
// text in the environment, so neither the command line nor PowerShell ever
// parses the text.
const windowsToastScript = `
$ErrorActionPreference = 'Stop'
$null = [Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime]
$toast = [Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02)
$lines = $toast.GetElementsByTagName('text')
$null = $lines.Item(0).AppendChild($toast.CreateTextNode($env:MJ_TOAST_TITLE))
$null = $lines.Item(1).AppendChild($toast.CreateTextNode($env:MJ_TOAST_BODY))
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe').Show([Windows.UI.Notifications.ToastNotification]::new($toast))
`

// windowsToastCommand is the PowerShell command that shows the toast.
// `-EncodedCommand` takes base64 of the script's UTF-16LE text. Without a
// console of its own (CREATE_NO_WINDOW on Windows), PowerShell cannot change
// the mode or title of the console the dashboard is drawing on.
func windowsToastCommand(title, body string) *exec.Cmd {
	units := utf16.Encode([]rune(windowsToastScript))
	script := make([]byte, 0, 2*len(units))
	for _, unit := range units {
		script = binary.LittleEndian.AppendUint16(script, unit)
	}
	command := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-EncodedCommand",
		base64.StdEncoding.EncodeToString(script))
	command.Env = append(os.Environ(), "MJ_TOAST_TITLE="+title, "MJ_TOAST_BODY="+body)
	withoutConsoleWindow(command)
	return command
}

// applescriptString is an AppleScript string literal: double quotes and
// backslashes escaped.
func applescriptString(text string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(text, `\`, `\\`), `"`, `\"`) + `"`
}

// runningOverSSH reports whether any of the SSH session variables is set to
// a non-empty value; env is os.LookupEnv or a test's stand-in.
func runningOverSSH(env func(string) (string, bool)) bool {
	for _, name := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
		if value, ok := env(name); ok && value != "" {
			return true
		}
	}
	return false
}

func copySelectedText(text string, overSSH bool, scheduleSystemCopy func(string), terminalCopy func(string) error) error {
	// Over SSH the desktop clipboard belongs to the remote host. Only OSC 52
	// targets the connecting terminal, even when X11 forwarding sets
	// DISPLAY.
	if !overSSH {
		scheduleSystemCopy(text)
	}
	return terminalCopy(text)
}

// copyAndReport copies text and says so on the notice bar with notice, or
// reports why the terminal clipboard refused it. A desktop clipboard
// failure arrives later, as a clipboard-written dashboard I/O update.
func copyAndReport(dashboard *tui.DashboardState, text, notice string, overSSH bool, scheduleSystemCopy func(string), terminalCopy func(string) error) {
	if err := copySelectedText(text, overSSH, scheduleSystemCopy, terminalCopy); err != nil {
		dashboard.SetFailureNotice(l10n.F("Copy to the terminal clipboard failed: %s", err))
		return
	}
	dashboard.SetNotice(notice)
}

// draw rebuilds the view on screen.
//
// The renderer compares this frame with the previous one and writes only
// the cells that differ, so drawing when nothing moved costs CPU time and
// no terminal output. That is why the loop does not track which mutations
// were visible; it only paces how often background changes are drawn.
func (c *dashboardContext) draw() error {
	// The cards follow the conversations a frame draws. When this frame
	// changed that set, draw once more so the screen shows the cards that
	// input already acts on. The second frame draws the same set.
	changed, err := c.drawFrame()
	if err != nil || !changed {
		return err
	}
	_, err = c.drawFrame()
	return err
}

// drawFrame draws one frame; it reports whether it changed the notification
// cards.
func (c *dashboardContext) drawFrame() (bool, error) {
	if splash := c.splash; splash != nil {
		if !splash.finished() {
			// Nothing behind the splash has been seen, so nothing is
			// acknowledged as drawn.
			if err := c.terminal.draw(splash.render); err != nil {
				return false, err
			}
			return false, nil
		}
		c.splash = nil
	}
	c.syncOpeningNotice()
	c.drawnNoticeGeneration = c.notices.Generation()
	_, transcriptSelected := c.selection.ActiveSurface().(chat.SurfaceIdTranscript)
	loginOpen := c.login != nil
	// The renderer decides which pane draws which conversation and reports
	// back what it drew; that list is what the read receipts follow.
	var drawn []string
	// The highlight and the extraction both run inside the draw closure,
	// once the surface has drawn: the hitboxes are registered by that render
	// and the cells the selection covers only exist in this frame.
	paneAccess := map[tui.PaneId]bool{}
	for _, entry := range c.dashboard.PaneSessions() {
		allowed := true
		if attachment := c.attachments[entry.SessionID]; attachment != nil {
			allowed = attachment.paneCanShow(c.dashboard, entry.Pane)
		}
		paneAccess[entry.Pane] = allowed
	}
	err := c.terminal.draw(func(frame *chat.Frame) {
		drawn = tui.RenderCombinedWithChatAccess(
			frame,
			c.dashboard,
			c.chats,
			c.openingChatSessions,
			transcriptSelected,
			func(pane tui.PaneId, _ string) bool {
				if allowed, ok := paneAccess[pane]; ok {
					return allowed
				}
				return true
			},
		)
		if loginOpen {
			c.selectionText = nil
		} else {
			c.selectionText = drawSelection(frame, &c.selection, c.dashboard.FrameSurfaces())
		}
		if c.login != nil {
			c.login.render(frame, frame.Area())
		}
	})
	if err != nil {
		return false, err
	}
	// The modal obscures its center while leaving the dashboard visible
	// around it. Do not advance read receipts for a covered conversation.
	if loginOpen {
		c.drawnChatSessions = []string{}
	} else {
		c.drawnChatSessions = drawn
	}
	through := c.dashboard.TakeDrawnActivity()
	cardsChanged := false
	if !loginOpen && through != 0 && c.shutdownRequestedAt == nil {
		cardsChanged = c.acknowledgeActivity(through)
	}
	c.dashboard.AcknowledgeRender()
	if !loginOpen {
		if c.shutdownRequestedAt == nil && !c.dashboard.OnlyTooSmallShown() {
			for _, report := range c.clearSaveReportsAfterDraw {
				c.clearSaveReport(report)
			}
			c.clearSaveReportsAfterDraw = nil
		}
		for _, action := range c.dashboard.TakeDrawnFailureDismissals() {
			spawnNotificationDismissal(c, action)
		}
	}
	if visible := c.visibleChat(); visible != nil {
		visible.AcknowledgeRender()
	}
	// The transcript reports a row space it can no longer measure the
	// selection in — a width change, a rebuilt cache, a jump across the
	// deep past. Dropping the selection is the honest answer; walking
	// history to rescue it is the full-transcript probe this design exists
	// to avoid.
	visible := c.visibleChat()
	invalidated := visible != nil && visible.TranscriptSelectionInvalidated()
	if _, transcript := c.selection.ActiveSurface().(chat.SurfaceIdTranscript); invalidated && transcript {
		c.selection.Clear()
	}
	return cardsChanged, nil
}

// emitNotifications reports sessions that started needing a person since
// the last frame: the terminal title, the bell, and a desktop notification,
// by the `[notify]` configuration. The dashboard decides what is due; this
// only writes it out. A desktop notification runs its helper off the loop.
func (c *dashboardContext) emitNotifications() error {
	if title, ok := c.dashboard.TerminalTitle(); ok {
		if err := c.terminal.setTitle(title); err != nil {
			return err
		}
	}
	due := c.dashboard.NotificationEvents()
	if len(due) == 0 {
		return nil
	}
	notify := *c.dashboard.NotifyConfig()
	for _, notification := range due {
		if notify.Bell {
			if err := c.terminal.ringBell(); err != nil {
				return err
			}
		}
		if notify.Mode == core.NotifyModeSystem {
			core.SpawnBlocking(func() struct{} {
				if err := postSystemNotification(notification); err != nil {
					slog.Warn("desktop notification failed", "error", err, "session_id", notification.SessionID)
				}
				return struct{}{}
			})
		}
	}
	return nil
}

// frameSurfaces is the hitboxes the surface registered on its last frame.
// The combined renderer merges the conversation's into this one registry,
// so there is only ever one to consult.
func (c *dashboardContext) frameSurfaces() *chat.FrameSurfaces {
	return c.dashboard.FrameSurfaces()
}

// autoscrollRequest is the surface a held drag is asking to scroll, and
// which way; false when none.
func (c *dashboardContext) autoscrollRequest() (chat.SurfaceId, int8, bool) {
	return c.selection.AutoscrollRequest(c.frameSurfaces())
}

// applyAutoscroll scrolls the surface a drag is holding against its edge,
// then re-resolves the still pointer against the frame that scroll
// produced.
//
// The pointer emits no events while it is held still, so the rows that
// moved under it only join the selection once the registry is rebuilt,
// which needs the redraw in between.
func (c *dashboardContext) applyAutoscroll() error {
	surface, direction, ok := c.autoscrollRequest()
	if !ok {
		return nil
	}
	if _, text := surface.(chat.SurfaceIdNotificationText); text {
		// The stream's own text: the form beside it is a surface of its own.
		c.dashboard.AutoscrollNotificationSelection(direction)
	} else if _, form := surface.(chat.SurfaceIdNotificationFormText); form {
		active := c.notificationFormChat()
		if active == nil {
			return nil
		}
		active.AutoscrollElicitationIn(chat.ElicitationSurfaceNotification, int(direction))
	} else if focused := c.focusedChat(); focused != nil {
		focused.AutoscrollSelection(surface, int(direction))
	} else {
		return nil
	}
	if err := c.draw(); err != nil {
		return err
	}
	c.selection.Retrack(c.dashboard.FrameSurfaces())
	return nil
}

// notificationFormChat is the chat that owns the notification form when the
// form's session has a warm chat with an elicitation, and nil otherwise.
func (c *dashboardContext) notificationFormChat() *chat.ActiveChat {
	session, ok := c.dashboard.NotificationFormSession()
	if !ok {
		return nil
	}
	if active := c.chats[session]; active != nil && active.HasElicitation() {
		return active
	}
	return nil
}

// routeSelection routes one terminal event through the selection engine,
// hit-testing against the surfaces the view on screen registered.
func (c *dashboardContext) routeSelection(event tea.Msg) selectionRouting {
	mouse, isMouse := event.(tea.MouseMsg)
	if handled, copied := c.dashboard.RoutePriorityPreviewGesture(event, &c.selection); handled {
		if copied != nil {
			return selectionRoutingCopy{surface: copied.Surface, selectionRange: copied.Range}
		}
		return selectionRoutingConsumed{}
	}
	if isMouse && c.dashboard.AbsorbsLiveFormBurstClick(c.chats, mouse) && !c.selection.OwnsPointer() {
		c.selection.Clear()
		c.dashboard.CancelComponentPointer()
		return selectionRoutingConsumed{}
	}
	chatOwnsPointer := false
	if isMouse && !c.dashboard.ModalOpen() {
		if owns, ok := c.dashboard.NotificationFormMouseOwnership(c.chats, mouse); ok {
			chatOwnsPointer = owns
		} else if visible := c.visibleChat(); visible != nil {
			chatOwnsPointer = visible.ComponentHandlesMouse(mouse)
		}
	}
	if forwarded := c.dashboard.RouteQuestionPress(&c.selection, chatOwnsPointer, event); forwarded != nil {
		return selectionRoutingForward{event: forwarded}
	}
	if isMouse {
		// A held left-button drag or its release stays with the selection
		// that owns the pointer.
		heldDrag := false
		if c.selection.OwnsPointer() {
			switch mouse.(type) {
			case tea.MouseMotionMsg, tea.MouseReleaseMsg:
				heldDrag = mouse.Mouse().Button == tea.MouseLeft
			}
		}
		if !heldDrag && (c.dashboard.ComponentHandlesMouse(mouse) || chatOwnsPointer) {
			c.selection.Clear()
			return selectionRoutingForward{event: event}
		}
	}
	routing := routePromptSelection(&c.selection, c.dashboard, event)
	c.dashboard.SettleQuestionPress(&c.selection, c.chats)
	return routing
}

// copySelection copies the finished selection, using only the terminal
// clipboard over SSH.
//
// The frame on screen predates the release that finished the drag, so this
// redraws before reading. Surfaces that scroll their own rows own the text
// a selection covers, because most of it is not on the frame the stash is
// read from; everything else comes out of that stash.
func (c *dashboardContext) copySelection(surface chat.SurfaceId, selectionRange chat.SelectionRange) error {
	if err := c.draw(); err != nil {
		return err
	}
	var extracted *string
	switch surface := surface.(type) {
	case chat.SurfaceIdNotificationText:
		if text, ok := c.dashboard.NotificationSelectionText(uint64(surface), &selectionRange); ok {
			extracted = &text
		}
		c.dashboard.ClearPriorityTextSelection(uint64(surface))
	case chat.SurfaceIdNotificationFormText:
		if !c.dashboard.NotificationFormSelectionIsCurrent(uint64(surface)) {
			return nil
		}
		if active := c.notificationFormChat(); active != nil {
			if text, ok := active.ElicitationSelectionTextIn(chat.ElicitationSurfaceNotification, &selectionRange); ok {
				extracted = &text
			}
		}
	case chat.SurfaceIdTranscript:
		if focused := c.focusedChat(); focused != nil {
			if text, ok := focused.TranscriptSelectionText(&selectionRange); ok {
				extracted = &text
			}
		}
	case chat.SurfaceIdElicitationMessage:
		if focused := c.focusedChat(); focused != nil {
			if text, ok := focused.ElicitationSelectionText(&selectionRange); ok {
				extracted = &text
			}
		}
	default:
		// Option::take: the stash is read once.
		extracted = c.selectionText
		c.selectionText = nil
	}
	if extracted == nil || strings.TrimSpace(*extracted) == "" {
		slog.Debug("selection covered no text", "surface", fmt.Sprintf("%#v", surface), "range", fmt.Sprintf("%+v", selectionRange))
		return nil
	}
	text := *extracted
	// str::lines: a final newline does not start another line.
	lines := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		lines++
	}
	lines = max(lines, 1)
	return c.copyText(text, l10n.Count(lines, "Copied %d line", "Copied %d lines", lines))
}

func (c *dashboardContext) copyText(text, notice string) error {
	updates := c.dashboardIoTx
	copyAndReport(
		c.dashboard,
		text,
		notice,
		runningOverSSH(os.LookupEnv),
		func(text string) {
			// Opening the desktop clipboard can block, so keep it off the
			// render loop.
			spawnClipboardWrite(text, updates)
		},
		c.terminal.copyToTerminalClipboard,
	)
	return nil
}

// refreshControllerDerivedState recomputes what depends on controller state
// after it may have changed.
func (c *dashboardContext) refreshControllerDerivedState() {
	if !c.controllerChanged {
		return
	}
	c.controllerChanged = false
	changedTargets := map[string]string{}
	removedSizes := map[string]*uint64{}
	// Only the resume dialog shows checkpoint sizes, for its Mjolnir rows.
	archives := c.dashboard.ResumeCheckpointArchives()
	for id, target := range c.checkpointArchiveRecords.Changes(archives, func(a, b *string) bool { return *a == *b }) {
		seen, wasSeen := c.checkpointArchiveTargetsSeen[id]
		if target != nil && wasSeen && seen == *target {
			continue
		}
		if target == nil && !wasSeen {
			continue
		}
		if target != nil {
			changedTargets[id] = *target
		} else {
			delete(c.checkpointArchiveTargetsSeen, id)
			delete(c.checkpointArchivePending, id)
			removedSizes[id] = nil
		}
	}
	c.checkpointArchiveRecords = archives
	c.dashboard.PatchCheckpointArchiveSizes(removedSizes)
	if len(changedTargets) > 0 {
		if c.checkpointArchiveGeneration == math.MaxUint64 {
			panic("archive request sequence exhausted")
		}
		c.checkpointArchiveGeneration++
		for id := range changedTargets {
			c.checkpointArchivePending[id] = c.checkpointArchiveGeneration
		}
		spawnCheckpointArchiveSizeRefresh(c.checkpointArchiveGeneration, changedTargets, c.dashboardIoTx)
	}
}

// manualQuotaRequest is one request to a daemon for the person's refresh. Its
// address identifies it.
type manualQuotaRequest struct {
	// id is what the daemons are asked under. The person's press makes it, and
	// asking again keeps it: a daemon that already took the request in ignores
	// the repeat and says where it stands (receipt), so the dashboard need not
	// guess which daemon has it. "" never occurs for a press; see
	// newQuotaRequestID.
	id string
	// askedUnder is the daemon the feed showed at the latest ask, and
	// askedCycles how many cycles it had finished.
	askedUnder  string
	askedCycles uint64
	// answered is whether the answer to the latest ask, or its deadline, has
	// come. Until then the ask can still reach a daemon that takes over, so
	// none is asked again.
	answered bool
	// receipt is the daemon that took the request in and the cycles it had
	// finished then, from the latest answer that accepted it. The refresh is
	// done when that daemon finishes one more. nil until a daemon accepts:
	// the request can still fail, whatever cycles end meanwhile. An ask no
	// daemon answered leaves it as it was, and stays unaccepted when there was
	// none: only a daemon that takes over can serve it (advanceQuotaRefresh).
	receipt *quotaReceipt
}

// quotaReceipt is a daemon's identity as the feed names it and the cycles it
// had finished when it took a request in.
type quotaReceipt struct {
	incarnation string
	cycles      uint64
}

// newQuotaRequestID is the ID of a request the person makes. Making one
// fails only when the system has no randomness, which no part of the daemon
// works without.
func newQuotaRequestID() string {
	id, err := core.NewCommandID("quota")
	if err != nil {
		panic(fmt.Sprintf("quota request ID: %v", err))
	}
	return id
}

// pressQuotaRefresh asks the daemon to probe quota now, in place of any
// earlier request. The daemon is the only process that asks a provider; the
// reports and the refreshing marks come back through the runtime feed, and a
// refusal or a missing daemon comes back as a notice. Returns nothing to wait
// for: advanceQuotaRefresh completes the notice.
func (c *dashboardContext) pressQuotaRefresh() {
	c.manualQuotaRefresh = &manualQuotaRequest{id: newQuotaRequestID()}
	c.askQuotaRefresh()
}

// askQuotaRefresh sends the current request to whichever daemon answers. It
// shows nothing, so asking again never covers a later notice.
func (c *dashboardContext) askQuotaRefresh() {
	request := c.manualQuotaRefresh
	cycles := c.quota.Latest().Cycles()
	request.askedUnder, request.askedCycles = cycles.Incarnation, cycles.Finished
	request.answered = false
	spawnQuotaRefreshRequest(request, request.id, c.dashboardIoTx)
}

// accept takes in a daemon's acceptance of the latest ask. An
// older daemon sends no receipt and does not ignore repeats, so its
// acceptance counts as a cycle after what the feed showed at the ask.
func (r *manualQuotaRequest) accept(receipt *client.QuotaRefreshReceipt) {
	r.answered = true
	if receipt != nil {
		r.receipt = &quotaReceipt{incarnation: receipt.Incarnation, cycles: receipt.Cycles}
		return
	}
	r.receipt = &quotaReceipt{incarnation: r.askedUnder, cycles: r.askedCycles}
}

// advanceQuotaRefresh moves the person's refresh on after a new quota snapshot
// or after the answer to the request. It is the only place a refresh
// completes.
func (c *dashboardContext) advanceQuotaRefresh() {
	request := c.manualQuotaRefresh
	if request == nil || !request.answered {
		return
	}
	cycles := c.quota.Latest().Cycles()
	switch {
	case cycles.Incarnation != request.askedUnder && (request.receipt == nil || cycles.Incarnation != request.receipt.incarnation):
		// The feed shows a daemon the request has not been asked of. It may be
		// one that took over, or an older one the feed lags with, and the
		// dashboard cannot tell. The daemon can: it ignores an ID it already
		// took in, and answers with the daemon that did. A replacement
		// finishes no cycle of its own while the stored reports are fresh, so
		// the request must reach it for a cycle to end the notice. Capacity
		// needs no such request: every daemon probes all targets when it
		// starts (runCapacityPoller). Each ask follows a change of the feed's
		// daemon to one not yet asked, so they do not repeat.
		c.askQuotaRefresh()
	case request.receipt != nil && cycles.Incarnation == request.receipt.incarnation && cycles.Finished > request.receipt.cycles:
		// The daemon that took the request in has finished a cycle since. One
		// that began before the request can end first and complete the notice
		// early. The report itself is what the row shows, so that is harmless.
		c.manualQuotaRefresh = nil
		c.dashboard.ReplaceNotice(c.quotaRefresh, l10n.T(quotaRefreshedNotice))
	}
}

// quotaProbeRequest is one request to a daemon to probe a single profile's
// quota. Its address identifies it.
type quotaProbeRequest struct {
	// id is what the daemons are asked under, as for manualQuotaRequest.
	id string
	// asked is the daemon incarnation published last before the request.
	asked string
	// unanswered is whether the request failed without a daemon's answer.
	// Only a daemon that takes over can serve it then (advanceQuotaProbes).
	unanswered bool
}

// pressQuotaProbe asks the daemon to probe profileID's quota now, in place of
// any earlier request for that profile. progress is the notice the answer
// takes down.
func (c *dashboardContext) pressQuotaProbe(profileID string, progress progressNotice) {
	c.askQuotaProbe(profileID, newQuotaRequestID(), progress)
}

// askQuotaProbe sends a request for profileID under id, in place of any
// earlier one. progress is none when a daemon that took over is asked again,
// so asking again never covers a later notice.
func (c *dashboardContext) askQuotaProbe(profileID, id string, progress progressNotice) {
	request := &quotaProbeRequest{id: id, asked: c.quota.Latest().Incarnation}
	if c.quotaProbes == nil {
		c.quotaProbes = map[string]*quotaProbeRequest{}
	}
	c.quotaProbes[profileID] = request
	spawnQuotaProbeRequest(progress, profileID, request, c.dashboardIoTx)
}

// advanceQuotaProbes asks a daemon that took over for each probe no daemon
// answered, under the probe's ID. A replacement does not probe a profile whose
// stored report is fresh, and no schedule probes a disabled profile, so the
// person's probe would otherwise be lost. A request still waiting for its
// answer is left alone: its answer decides. A request is asked once under each
// daemon the feed shows, so one that no daemon answers waits for the next
// daemon rather than repeating. A probe only reads, and a daemon that already
// took the ID in ignores the repeat. The person's Refresh of all quota is a
// separate request (advanceQuotaRefresh), which does not cover a disabled
// profile.
func (c *dashboardContext) advanceQuotaProbes() {
	incarnation := c.quota.Latest().Incarnation
	for profileID, request := range c.quotaProbes {
		if request.unanswered && request.asked != incarnation {
			c.askQuotaProbe(profileID, request.id, progressNotice{})
		}
	}
}

// dropWarmChatFor retires the chat and attachments captured when the
// lifecycle began.
//
// Pause and destroy retire that session's actor. Resume starts a new one,
// often on a different profile. Keeping the old view would redraw a
// Closing/Closed snapshot and refuse prompts.
func (c *dashboardContext) dropWarmChatFor(retirement *chatRetirement) {
	if !retirement.isCurrent(c.chats, c.attachments) {
		return
	}
	sessionID := retirement.sessionID()
	retirement.retireAttachments(c.attachments)
	for pane, session := range c.openingChatSessions {
		if session == sessionID {
			delete(c.openingChatSessions, pane)
		}
	}
	c.syncOpeningSession()
	if _, ok := c.chats[sessionID]; ok {
		// A completed lifecycle retires the warm actor without passing
		// through the normal session-switch path. Preserve its latest
		// composer before dropping that actor as well.
		c.recordChatDetach(sessionID)
		c.dropChat(sessionID)
		if current, ok := c.dashboard.CurrentSessionID(); ok && current == sessionID {
			c.selection.Clear()
		}
	}
}
