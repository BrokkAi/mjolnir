// Port of the composer-draft tests of mj-cli/src/dashboard/tests.rs: how a
// draft travels through an attach, a standby composer and a discarded
// session.

package cli

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

func TestSwitchingSessionsPreservesDraftsThroughTheRenderedAttachComposer(t *testing.T) {
	dashboard := populatedDashboard()
	var cache composerDraftCache
	cache.capture("session-1", "first unsent prompt", "")
	cache.capture("session-2", "second unsent prompt", "")
	first := restLiveSession("session-1", "2026-09-19T00:00:00Z")
	second := restLiveSession("session-2", "2026-09-19T00:00:00Z")
	terminal := newDashboardTerminal(140, 40)

	for _, step := range []struct {
		session  *core.SessionRecord
		expected string
	}{
		{&first, "first unsent prompt"},
		{&second, "second unsent prompt"},
		{&first, "first unsent prompt!"},
	} {
		session, expected := step.session, step.expected
		if got := prepareAttachDraft(&cache, dashboard, session); got != expected {
			t.Fatalf("attach draft for %s = %q, want %q", session.ID, got, expected)
		}
		dashboard.SelectActiveSession(session.ID)
		id := session.ID
		dashboard.SetCurrentSession(&id)
		dashboard.SetOpeningSession(&id)
		dashboard.FocusPrompt()
		pane := dashboard.FocusedPane()
		terminal.draw(func(frame *chat.Frame) {
			tui.RenderCombined(frame, dashboard, map[string]*chat.ActiveChat{}, map[tui.PaneId]string{pane: session.ID}, false)
		})
		if !strings.Contains(terminal.content(), expected) {
			t.Fatal("the pending composer must show the saved draft")
		}
		dashboard.HandleKey(plainKey('!'))
	}
	if draft, ok := dashboard.TakeStandbyPromptDraft("session-1"); !ok || draft != "first unsent prompt!!" {
		t.Fatalf("session-1 standby draft = %q (present %v), want Some(%q)", draft, ok, "first unsent prompt!!")
	}
	if draft, ok := dashboard.TakeStandbyPromptDraft("session-2"); !ok || draft != "second unsent prompt!" {
		t.Fatalf("session-2 standby draft = %q (present %v), want Some(%q)", draft, ok, "second unsent prompt!")
	}
}

func TestClearingADraftDuringAttachDoesNotRestoreTheOldCachedText(t *testing.T) {
	dashboard := populatedDashboard()
	var cache composerDraftCache
	session := restLiveSession("session-1", "2026-09-19T00:00:00Z")
	session.DraftInput = "legacy draft"
	prepareAttachDraft(&cache, dashboard, &session)
	dashboard.SelectActiveSession(session.ID)
	dashboard.SetCurrentSession(&session.ID)
	dashboard.SetOpeningSession(&session.ID)
	dashboard.FocusPrompt()
	dashboard.HandleKey(controlKey('a'))
	dashboard.HandleKey(controlKey('k'))
	if got := prepareAttachDraft(&cache, dashboard, &session); got != "" {
		t.Fatalf("attach draft after clearing = %q, want empty", got)
	}
	if got := cache.open(session.ID, "stale daemon draft").Text; got != "" {
		t.Fatalf("reopened cache text = %q, want empty", got)
	}
}

func TestStandbyPasteAndClearSupersedeWarmTextWhileASaveIsPending(t *testing.T) {
	dashboard := populatedDashboard()
	var cache composerDraftCache
	session := restLiveSession("session-1", "2026-09-19T00:00:00Z")
	warm := actionsOpenChat("session-1")
	warm.SetDraft("older warm text")
	chats := map[string]*chat.ActiveChat{"session-1": warm}
	cache.capture("session-1", "standby", "")
	first, _, ok := cache.start("session-1", false)
	if !ok {
		t.Fatal("the standby draft did not start a save")
	}
	prepareAttachDraft(&cache, dashboard, &session)
	dashboard.SelectActiveSession(session.ID)
	dashboard.SetCurrentSession(&session.ID)
	dashboard.SetOpeningSession(&session.ID)
	dashboard.FocusPrompt()
	// Paste results arrive through event dispatch rather than a key edit.
	dashboard.HandleEventResult(tea.PasteMsg{Content: " pasted after capture"})
	captureEditorDraft(&cache, dashboard, chats, session.ID, "")
	captured, present := cache.get(session.ID)
	if !present {
		t.Fatal("no cached draft after the paste")
	}
	if !strings.Contains(captured.Text, "pasted after capture") {
		t.Fatalf("cached text = %q, want it to contain the paste", captured.Text)
	}
	if _, _, started := cache.start(session.ID, false); started {
		t.Fatal("a save started while the first one was in flight")
	}
	dashboard.HandleKey(controlKey('a'))
	dashboard.HandleKey(controlKey('k'))
	captureEditorDraft(&cache, dashboard, chats, session.ID, "")
	cache.complete(session.ID, first, true)
	cleared, draft, ok := cache.start(session.ID, false)
	if !ok {
		t.Fatal("the cleared draft did not start a save")
	}
	if draft.Text != "" {
		t.Fatalf("empty standby must beat warm text, got %q", draft.Text)
	}
	cache.complete(session.ID, cleared, true)
	// Navigation/re-attach and final flush without edits issue no request.
	prepareAttachDraft(&cache, dashboard, &session)
	captureEditorDraft(&cache, dashboard, chats, session.ID, "")
	if _, _, started := cache.start(session.ID, true); started {
		t.Fatal("a re-attach without edits issued a save request")
	}
}

// Hard-won: #1486: lifecycle disposal left standby text for autosave to revive.
func TestDiscardedParkedComposerCannotBeCapturedOrSavedAgain(t *testing.T) {
	dashboard := populatedDashboard()
	var cache composerDraftCache
	warm := actionsOpenChat("session-1")
	warm.SetDraft("parked unsent prompt")
	composer := warm.TakeLiveComposer()
	if composer == nil {
		t.Fatal("the warm chat had no live composer to park")
	}
	dashboard.AdoptStandbyComposer("session-1", composer)
	chats := map[string]*chat.ActiveChat{"session-1": warm}
	captureEditorDraft(&cache, dashboard, chats, "session-1", "")
	pending, _, ok := cache.start("session-1", false)
	if !ok {
		t.Fatal("the parked draft did not start a save")
	}
	cache.capture("session-1", "newer abandoned prompt", "")

	// Both stopped-child and workspace-removal owners use this disposal path.
	discardSessionComposer(dashboard, chats, &cache, "session-1")
	if slices.Contains(dashboard.StandbySessionIDs(), "session-1") {
		t.Fatal("the discarded session still has a standby composer")
	}
	if _, kept := chats["session-1"]; kept {
		t.Fatal("the discarded session still has a warm chat")
	}
	// Even a capture already holding the ID cannot resurrect the removed editor.
	captureEditorDraft(&cache, dashboard, chats, "session-1", "stale seed")
	draft, present := cache.get("session-1")
	if !present {
		t.Fatal("the discarded session lost its empty cached draft")
	}
	if draft.Text != "" {
		t.Fatalf("cached text after discard = %q, want empty", draft.Text)
	}
	cache.complete("session-1", pending, false)
	if cache.isSaving() {
		t.Fatal("the cache is still saving after the pending request completed")
	}
	if _, _, started := cache.start("session-1", false); started {
		t.Fatal("a save started for a discarded session")
	}
	if _, _, started := cache.start("session-1", true); started {
		t.Fatal("no request can reach an unknown/deleted session")
	}
}

func TestParkedTopLevelTakesLiveDraftIntoStandby(t *testing.T) {
	var state core.StateState
	dashboard := populatedDashboardWith(func(s *core.StateState) { state = *s })
	id := "session-1"
	dashboard.SetCurrentSession(&id)
	warm := actionsOpenChat("session-1")
	warm.SetDraft("unsent before parking")
	state.Sessions.GetMut(id).State = core.SessionStateParked
	dashboard.SetState(state)
	if held, ok := dashboard.PaneSession(dashboard.FocusedPane()); !ok || held != id {
		t.Fatal("parking released the pane")
	}
	c := dashboardContext{dashboard: dashboard, chats: map[string]*chat.ActiveChat{"session-1": warm}}
	c.reconcileComposerOwnership()
	if warm.HasLiveComposer() {
		t.Fatal("parked chat retained the composer")
	}
	if draft, ok := dashboard.TakeStandbyPromptDraft("session-1"); !ok || draft != "unsent before parking" {
		t.Fatalf("standby draft = %q, present = %t", draft, ok)
	}
}

func TestParkedPaneReconcileNeverAttachesAndRearmsOnWake(t *testing.T) {
	var state core.StateState
	dashboard := populatedDashboardWith(func(s *core.StateState) {
		s.Sessions.GetMut("session-1").State = core.SessionStateParked
		state = *s
	})
	id := "session-1"
	dashboard.SetCurrentSession(&id)
	dashboard.BeginStoppedSubagent(id)
	c := dashboardContext{dashboard: dashboard, chats: map[string]*chat.ActiveChat{}, openingChatSessions: map[tui.PaneId]string{}}
	for range 3 {
		c.reconcileConversationAttachments()
	}
	if got, ok := dashboard.PaneSession(dashboard.FocusedPane()); !ok || got != id {
		t.Fatalf("pane = %q, present %v", got, ok)
	}
	if a := c.attachments[id]; a != nil && (a.pending() || a.selection != nil) {
		t.Fatal("browsing parked session selected or started an attachment")
	}
	if len(c.openingChatSessions) != 0 {
		t.Fatal("parked session opened an attachment")
	}
	state.Sessions.GetMut(id).State = core.SessionStateRunning
	dashboard.SetState(state)
	a := c.sessionAttachmentFor(id)
	pane := dashboard.FocusedPane()
	a.observePane(dashboard, pane, id)
	if !dashboard.PaneSessionCanAttach(id) || !a.selectForPane(pane, id) {
		t.Fatal("wake must rearm the existing pane for attachment")
	}
}
