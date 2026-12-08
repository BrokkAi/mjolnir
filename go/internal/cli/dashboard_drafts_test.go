// Port of the tests of mj-cli/src/dashboard/tests.rs that exercise
// drafts.rs: the composer draft cache across attach, capture and recovery.

package cli

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// draftsScreenText is the dashboard drawn into a buffer of the given size,
// as one string of cell symbols; openingPane names the pane an attach is
// opening and the session it opens.
func draftsScreenText(dashboard *tui.DashboardState, width, height int, openingPane map[tui.PaneId]string) string {
	buffer := uv.NewBuffer(width, height)
	tui.RenderCombined(chat.NewFrame(buffer), dashboard, map[string]*chat.ActiveChat{}, openingPane, false)
	return strings.Join(chat.BufferLines(buffer), "")
}

func draftsRequireText(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s %q, want %q", what, got, want)
	}
}

// draftsOpening makes sessionID the session the dashboard is opening, with
// its prompt focused.
func draftsOpening(dashboard *tui.DashboardState, sessionID string) {
	dashboard.SelectActiveSession(sessionID)
	dashboard.SetCurrentSession(&sessionID)
	dashboard.SetOpeningSession(&sessionID)
	dashboard.FocusPrompt()
}

func TestSwitchingSessionsPreservesDraftsThroughTheRenderedAttachComposer(t *testing.T) {
	dashboard := populatedDashboard()
	var cache composerDraftCache
	cache.capture("session-1", "first unsent prompt", "")
	cache.capture("session-2", "second unsent prompt", "")
	first := restLiveSession("session-1", "2026-09-19T00:00:00Z")
	second := restLiveSession("session-2", "2026-09-19T00:00:00Z")

	for _, step := range []struct {
		session  *core.SessionRecord
		expected string
	}{
		{&first, "first unsent prompt"},
		{&second, "second unsent prompt"},
		{&first, "first unsent prompt!"},
	} {
		draftsRequireText(t, "attach draft", prepareAttachDraft(&cache, dashboard, step.session), step.expected)
		draftsOpening(dashboard, step.session.ID)
		pane := dashboard.FocusedPane()
		screen := draftsScreenText(dashboard, 140, 40, map[tui.PaneId]string{pane: step.session.ID})
		if !strings.Contains(screen, step.expected) {
			t.Fatalf("the pending composer must show the saved draft %q:\n%s", step.expected, screen)
		}
		dashboard.HandleKey(plainKey('!'))
	}
	if text, ok := dashboard.TakeStandbyPromptDraft("session-1"); !ok || text != "first unsent prompt!!" {
		t.Fatalf("session-1 standby draft %q, %v; want first unsent prompt!!", text, ok)
	}
	if text, ok := dashboard.TakeStandbyPromptDraft("session-2"); !ok || text != "second unsent prompt!" {
		t.Fatalf("session-2 standby draft %q, %v; want second unsent prompt!", text, ok)
	}
}

func TestClearingADraftDuringAttachDoesNotRestoreTheOldCachedText(t *testing.T) {
	dashboard := populatedDashboard()
	var cache composerDraftCache
	session := restLiveSession("session-1", "2026-09-19T00:00:00Z")
	session.DraftInput = "legacy draft"
	prepareAttachDraft(&cache, dashboard, &session)
	draftsOpening(dashboard, session.ID)
	dashboard.HandleKey(controlKey('a'))
	dashboard.HandleKey(controlKey('k'))
	draftsRequireText(t, "attach draft", prepareAttachDraft(&cache, dashboard, &session), "")
	draftsRequireText(t, "reopened draft", cache.open(session.ID, "stale daemon draft").Text, "")
}

func TestStandbyPasteAndClearSupersedeWarmTextWhileASavePending(t *testing.T) {
	dashboard := populatedDashboard()
	var cache composerDraftCache
	session := restLiveSession("session-1", "2026-09-19T00:00:00Z")
	warm := actionsOpenChat("session-1")
	warm.SetDraft("older warm text")
	chats := map[string]*chat.ActiveChat{"session-1": warm}
	cache.capture("session-1", "standby", "")
	first, _, ok := cache.start("session-1", false)
	if !ok {
		t.Fatal("start the first save")
	}
	prepareAttachDraft(&cache, dashboard, &session)
	draftsOpening(dashboard, session.ID)
	// Paste results arrive through event dispatch rather than a key edit.
	dashboard.HandleEventResult(tea.PasteMsg{Content: " pasted after capture"})
	captureEditorDraft(&cache, dashboard, chats, session.ID, "")
	if cached, _ := cache.get(session.ID); !strings.Contains(cached.Text, "pasted after capture") {
		t.Fatalf("cached draft %q lost the paste", cached.Text)
	}
	if _, _, ok := cache.start(session.ID, false); ok {
		t.Fatal("a save started while one is in flight")
	}
	dashboard.HandleKey(controlKey('a'))
	dashboard.HandleKey(controlKey('k'))
	captureEditorDraft(&cache, dashboard, chats, session.ID, "")
	cache.complete(session.ID, first, true)
	cleared, draft, ok := cache.start(session.ID, false)
	if !ok {
		t.Fatal("start the save of the cleared draft")
	}
	if draft.Text != "" {
		t.Fatalf("empty standby must beat warm text: %q", draft.Text)
	}
	cache.complete(session.ID, cleared, true)
	// Navigation/re-attach and final flush without edits issue no request.
	prepareAttachDraft(&cache, dashboard, &session)
	captureEditorDraft(&cache, dashboard, chats, session.ID, "")
	if _, _, ok := cache.start(session.ID, true); ok {
		t.Fatal("a final flush without edits issued a request")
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
		t.Fatal("the warm chat has no live composer to park")
	}
	dashboard.AdoptStandbyComposer("session-1", composer)
	chats := map[string]*chat.ActiveChat{"session-1": warm}
	captureEditorDraft(&cache, dashboard, chats, "session-1", "")
	pending, _, ok := cache.start("session-1", false)
	if !ok {
		t.Fatal("start the pending save")
	}
	cache.capture("session-1", "newer abandoned prompt", "")

	// Both stopped-child and workspace-removal owners use this disposal path.
	discardSessionComposer(dashboard, chats, &cache, "session-1")
	for _, id := range dashboard.StandbySessionIDs() {
		if id == "session-1" {
			t.Fatal("the discarded composer is still on standby")
		}
	}
	if _, kept := chats["session-1"]; kept {
		t.Fatal("the discarded chat is still warm")
	}
	// Even a capture already holding the ID cannot resurrect the removed
	// editor.
	captureEditorDraft(&cache, dashboard, chats, "session-1", "stale seed")
	if cached, _ := cache.get("session-1"); cached.Text != "" {
		t.Fatalf("cached draft %q after discard", cached.Text)
	}
	cache.complete("session-1", pending, false)
	if cache.isSaving() {
		t.Fatal("the cache is still saving")
	}
	if _, _, ok := cache.start("session-1", false); ok {
		t.Fatal("a discarded draft started a save")
	}
	if _, _, ok := cache.start("session-1", true); ok {
		t.Fatal("no request can reach an unknown/deleted session")
	}
}

func TestWorkspaceDraftRecoveryUpdatesWarmStandbyAndCachedComposersAfterDismissal(t *testing.T) {
	dashboard := populatedDashboard()
	load, ok := dashboard.BeginWorkspaceManager().(tui.DashboardActionLoadWorkspaceManagement)
	if !ok {
		t.Fatal("expected workspace manager load")
	}
	generation := load.Generation
	if !dashboard.WorkspaceManagementIsCurrent(generation) {
		t.Fatal("the manager is not current")
	}
	dashboard.CancelModal()
	if dashboard.WorkspaceManagementIsCurrent(generation) {
		t.Fatal("the dismissed manager is still current")
	}
	chats := map[string]*chat.ActiveChat{
		"warm":    actionsOpenChat("warm"),
		"standby": actionsOpenChat("standby"),
	}
	chats["standby"].SetDraft("stale warm copy")
	dashboard.SetStandbyMoveOrigin("standby", nil)
	var cache composerDraftCache
	cache.capture("cached", "", "stale legacy seed")

	for _, id := range []string{"warm", "standby", "cached"} {
		if current := localComposerDraft(&cache, dashboard, chats, id, "stale legacy seed"); current != "" {
			t.Fatalf("%s composer %q, want empty", id, current)
		}
		recovered := "recovered for " + id
		if err := installWorkspaceDraft(&cache, dashboard, chats, id, "stale legacy seed", recovered); err != nil {
			t.Fatal(err)
		}
		_, started, ok := cache.start(id, true)
		if !ok {
			t.Fatalf("%s: no save started", id)
		}
		draftsRequireText(t, id+" saved draft", started.Text, recovered)
		if active, ok := chats[id]; ok {
			draftsRequireText(t, id+" chat draft", active.Draft(), recovered)
		}
		if standby, ok := dashboard.StandbyPromptDraft(id); ok {
			draftsRequireText(t, id+" standby draft", standby, recovered)
		}
	}
}

func TestWorkspaceDraftRecoveryMergesTypingThatArrivedInFlight(t *testing.T) {
	dashboard := populatedDashboard()
	chats := map[string]*chat.ActiveChat{"session": actionsOpenChat("session")}
	var cache composerDraftCache
	inherited := "old inherited text"
	dashboard.SetStandbyMoveOrigin("session", nil)
	if current := localComposerDraft(&cache, dashboard, chats, "session", inherited); current != "" {
		t.Fatalf("composer %q, want empty", current)
	}

	dashboard.SeedStandbyPrompt("session", "typed during recovery")
	payload := chat.PromptPayloadText("recovered prompt")
	recovered := payload.EncodeDraft()
	if err := installWorkspaceDraft(&cache, dashboard, chats, "session", inherited, recovered); err != nil {
		t.Fatal(err)
	}
	expected := "typed during recovery\n\nrecovered prompt"
	// This is the authoritative nonempty value the action checks before
	// dispatching another recovery request.
	draftsRequireText(t, "local draft", localComposerDraft(&cache, dashboard, chats, "session", inherited), expected)
	draftsRequireText(t, "chat draft", chats["session"].Draft(), expected)
	_, started, ok := cache.start("session", true)
	if !ok {
		t.Fatal("no save started")
	}
	draftsRequireText(t, "saved draft", started.Text, expected)
}

func TestWorkspaceDraftRecoveryRefreshesOnlyAfterSaveAcknowledgement(t *testing.T) {
	dashboard := populatedDashboard()
	load, ok := dashboard.BeginWorkspaceManager().(tui.DashboardActionLoadWorkspaceManagement)
	if !ok {
		t.Fatal("expected workspace manager load")
	}
	generation := load.Generation
	var cache composerDraftCache
	cache.capture("session", "recovered", "")
	two := int64(2)
	source := core.RetiredDetachedDraft{DraftID: "source", Revision: &two}
	revision := cache.retireDraft("session", source)
	recovery := func() pendingDraftRecovery {
		return pendingDraftRecovery{generation: generation, revision: revision, name: "Example"}
	}
	saving, draft, ok := cache.start("session", false)
	if !ok {
		t.Fatal("start the save")
	}
	if saving != revision {
		t.Fatalf("saving %d, want %d", saving, revision)
	}
	if !reflect.DeepEqual(draft.RetiredDrafts, []core.RetiredDetachedDraft{source}) {
		t.Fatalf("retired drafts %+v, want %+v", draft.RetiredDrafts, source)
	}
	if notice, ok := dashboard.Notice(); ok {
		t.Fatalf("notice %q before any save finished", notice)
	}

	diskFull := errors.New("disk full")
	cache.complete("session", revision, false)
	if reload := recovery().finish(dashboard, diskFull); reload != nil {
		t.Fatalf("a failed save asked to reload generation %d", *reload)
	}
	retry, draft, ok := cache.start("session", true)
	if !ok {
		t.Fatal("start the retry")
	}
	if retry != revision {
		t.Fatalf("retry %d, want %d", retry, revision)
	}
	if !reflect.DeepEqual(draft.RetiredDrafts, []core.RetiredDetachedDraft{source}) {
		t.Fatalf("retired drafts %+v, want %+v", draft.RetiredDrafts, source)
	}
	cache.complete("session", revision, true)
	if reload := recovery().finish(dashboard, nil); reload == nil || *reload != generation {
		t.Fatalf("reload %v, want generation %d", reload, generation)
	}

	dashboard.CancelModal()
	if reload := recovery().finish(dashboard, nil); reload != nil {
		t.Fatalf("a dismissed manager asked to reload generation %d", *reload)
	}
	if notice, ok := dashboard.Notice(); !ok || notice != "Recovered draft into Example." {
		t.Fatalf("notice %q, %v", notice, ok)
	}
	if reload := recovery().finish(dashboard, diskFull); reload != nil {
		t.Fatalf("a failed save asked to reload generation %d", *reload)
	}
	if notice, ok := dashboard.Notice(); !ok || notice != "Could not save recovered draft for Example: disk full" {
		t.Fatalf("notice %q, %v", notice, ok)
	}
}

func TestWorkspaceDraftRecoveryRejectsUnmergeableInputBeforeStagingRetirement(t *testing.T) {
	dashboard := populatedDashboard()
	chats := map[string]*chat.ActiveChat{}
	var cache composerDraftCache
	dashboard.SeedStandbyPrompt("session", "typing during recovery")
	source := "mjolnir-chat-draft-v1:malformed"
	if err := installWorkspaceDraft(&cache, dashboard, chats, "session", "", source); err == nil {
		t.Fatal("an unmergeable draft was installed")
	}
	if standby, ok := dashboard.StandbyPromptDraft("session"); !ok || standby != "typing during recovery" {
		t.Fatalf("standby draft %q, %v; want the typed text kept", standby, ok)
	}
	if _, _, ok := cache.start("session", true); ok {
		t.Fatal("a rejected recovery staged a save")
	}
}
