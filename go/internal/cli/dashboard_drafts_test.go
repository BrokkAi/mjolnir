// Port of the tests of mj-cli/src/dashboard/tests.rs that exercise
// drafts.rs: the composer draft cache across attach, capture and recovery.

package cli

import (
	"errors"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

func draftsRequireText(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s %q, want %q", what, got, want)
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
		return pendingDraftRecovery{generation: generation, revision: revision, name: chat.SessionName{Title: "Example"}}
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
