// Port of the tests in mj-cli/src/dashboard/startup_prompts.rs.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestARecallCannotOvertakeItsAdmissionAndAnotherSessionRemainsIndependent(t *testing.T) {
	first := newSessionMailbox()
	defer first.stop()
	independent := newSessionMailbox()
	defer independent.stop()
	entered := make(chan struct{})
	release := make(chan struct{})
	recalled := make(chan struct{})
	if err := first.admit(func(context.Context) {
		close(entered)
		<-release
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.admit(func(context.Context) { close(recalled) }); err != nil {
		t.Fatal(err)
	}
	<-entered
	select {
	case <-recalled:
		t.Fatal("the recall overtook its admission")
	default:
	}
	other := make(chan struct{})
	if err := independent.admit(func(context.Context) { close(other) }); err != nil {
		t.Fatal(err)
	}
	<-other
	close(release)
	<-recalled
}

// heldMailbox is a mailbox whose worker never runs. Rust's worker is a task
// spawned on a current-thread Tokio test runtime, and the test never awaits,
// so it is never polled: what is admitted stays queued and reaches no
// daemon. A worker that ran here would connect to (and start) one.
func heldMailbox() *sessionMailbox {
	return &sessionMailbox{sender: make(chan saveJob, sessionMailboxCapacity), stop: func() {}}
}

func standbyComposer(sessionID string, config *core.Config) *chat.ChatState {
	return chat.ChatStateStandby(sessionID, config, chat.SessionHeaderIdentity{}, chat.NewNotices())
}

func pressKey(code rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: code} }

// waitingPrompt is TrackedPrompt::Waiting with no admission error and no
// hold, as the Rust tests build it.
func waitingPrompt(prompt chat.StartupPrompt, inheritedDraft *string, recalled bool, order uint64) *trackedPromptWaiting {
	settlement, settle := newSettlement()
	return &trackedPromptWaiting{
		prompt:         prompt,
		inheritedDraft: inheritedDraft,
		recalled:       recalled,
		order:          order,
		settlement:     settlement,
		settle:         settle,
	}
}

// promptSettled is whether nothing tracks a prompt any more.
func promptSettled(p *startupPrompts, sessionID, commandID string) bool {
	_, settled := p.pending[sessionID][commandID].(trackedPromptSettled)
	return settled
}

// answerAdmission applies the answer to a request to queue a prompt as the
// event loop does.
func answerAdmission(p *startupPrompts, dashboard *tui.DashboardState, sessionID string, prompt chat.StartupPrompt, err error) {
	c := idleDrainContext(dashboard)
	c.startupPrompts = *p
	c.applyDashboardIoUpdate(dashboardIoUpdateStartupPromptQueued{
		sessionID: sessionID, prompt: prompt, err: err, definitelyUnaccepted: admissionFailureIsDefinite(err),
	})
	*p = c.startupPrompts
}

func standbyDraft(t *testing.T, dashboard *tui.DashboardState, sessionID string) string {
	t.Helper()
	draft, ok := dashboard.StandbyPromptDraft(sessionID)
	if !ok {
		t.Fatalf("no standby draft for %s", sessionID)
	}
	return draft
}

func TestStartupReceiptsRestoreOnlyLegacyRefusals(t *testing.T) {
	config := core.DefaultConfig()
	dashboard := tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	reference, err := core.NewAttachmentRef([]byte("\x89PNG\r\n\x1a\ninstalled"), "image/png", 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	image, err := chat.ClipboardImageFromReference(reference)
	if err != nil {
		t.Fatal(err)
	}
	payload := chat.PromptPayloadWithImage("original ", image)
	composer := standbyComposer("session", &config)
	composer.SetDraft(payload.EncodeDraft())
	composer.HandleKey(pressKey(tea.KeyEnter))
	prompt, ok := composer.LatestStartupPrompt()
	if !ok {
		t.Fatal("Enter queued no startup prompt")
	}
	savedOriginalMove := "saved-original-move"
	prompt.MoveOperationID = &savedOriginalMove
	composer.Paste("newer text")
	dashboard.AdoptStandbyComposer("session", composer.TakeLiveComposer())
	var pending startupPrompts
	inheritedBeforeAdmission := "inherited-before-admission"
	pending.insertPending("session", prompt.CommandID, waitingPrompt(prompt, &inheritedBeforeAdmission, false, 0))
	answerAdmission(&pending, dashboard, "session", prompt, errors.New("lost enqueue acknowledgement"))
	if got := standbyDraft(t, dashboard, "session"); got != "newer text" {
		t.Fatalf("uncertain admission must not restore a resendable duplicate: draft %q", got)
	}
	known, ok := pending.knownPrompt("session", prompt.CommandID)
	if !ok || known.CommandID != prompt.CommandID {
		t.Fatalf("known prompt = %#v, %v", known, ok)
	}
	pending.retainUnconfirmed(dashboard, map[string]*chat.ActiveChat{})
	saved := standbyDraft(t, dashboard, "session")
	reopened := standbyComposer("session", &config)
	reopened.SetDraft(saved)
	retries := reopened.StartupRetryPrompts()
	if len(retries) != 1 || !retries[0].Prompt.Equal(&prompt) ||
		retries[0].InheritedDraft == nil || *retries[0].InheritedDraft != inheritedBeforeAdmission {
		t.Fatalf("bounded shutdown must preserve exact ID, payload, images and Move origin: %#v", retries)
	}
	// A lost reply may already have an accepted receipt. Resume the
	// complete original request and settle it without returning a second
	// sendable draft.
	var conflict error = wiretypes.StartupPromptIdentityConflict{}
	if admissionFailureIsDefinite(conflict) {
		t.Fatal("an identity conflict is not a definite refusal")
	}
	if !admissionFailureIsDefinite(client.DaemonRefusal{Message: "not admitted"}) {
		t.Fatal("a daemon refusal is definite")
	}
	answerAdmission(&pending, dashboard, "session", prompt, conflict)
	if got := standbyDraft(t, dashboard, "session"); got != saved {
		t.Fatalf("a conflict must not restore: draft %q", got)
	}
	retries = reopened.StartupRetryPrompts()
	if len(retries) == 0 {
		t.Fatal("the reopened composer has no retry prompt")
	}
	retry := retries[len(retries)-1]
	acceptedDashboard := tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	acceptedDashboard.AdoptStandbyComposer("session", reopened.TakeLiveComposer())
	accepted := startupPrompts{mailboxes: map[string]*sessionMailbox{"session": heldMailbox()}}
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	accepted.resume(namedSession{id: "session", name: chat.SessionName{Title: "Session name"}}, retry.Prompt, retry.InheritedDraft, updates, tracker)
	if waiting, ok := accepted.pending["session"][prompt.CommandID].(*trackedPromptWaiting); !ok ||
		waiting.inheritedDraft == nil || *waiting.inheritedDraft != inheritedBeforeAdmission {
		t.Fatalf("resumed prompt = %#v", accepted.pending["session"][prompt.CommandID])
	}
	accepted.applyOutcomes("session",
		map[string]wiretypes.StartupPromptOutcome{prompt.CommandID: wiretypes.StartupPromptOutcomeAccepted{}},
		acceptedDashboard, map[string]*chat.ActiveChat{})
	if got := standbyDraft(t, acceptedDashboard, "session"); got != "newer text" {
		t.Fatalf("accepted draft = %q", got)
	}
	if previews := acceptedDashboard.StandbyStartupPrompts("session"); len(previews) != 0 {
		t.Fatalf("startup previews = %#v", previews)
	}
	if !promptSettled(&accepted, "session", prompt.CommandID) {
		t.Fatal("the accepted prompt must settle")
	}

	// Reopen the historical merged draft: receipt
	// consumption and payload merge happen atomically, so terminal polling
	// cannot append A twice.
	withoutReceipt, err := core.RemoveStartupReceipt(saved, prompt.CommandID)
	if err != nil {
		t.Fatal(err)
	}
	recoveredSaved, err := core.MergeDrafts(withoutReceipt, payload.EncodeDraft())
	if err != nil {
		t.Fatal(err)
	}
	recoveredOwner := standbyComposer("session", &config)
	recoveredOwner.SetDraft(recoveredSaved)
	if retries := recoveredOwner.StartupRetryPrompts(); len(retries) != 0 {
		t.Fatalf("retry prompts = %#v", retries)
	}
	recoveredPayload, err := chat.PromptPayloadDecodeDraft(recoveredOwner.Draft())
	if err != nil {
		t.Fatal(err)
	}
	if recoveredPayload.Text != "newer text\n\noriginal [image 1]" {
		t.Fatalf("recovered text = %q", recoveredPayload.Text)
	}
	if len(recoveredPayload.Images) != 1 {
		t.Fatalf("recovered images = %d", len(recoveredPayload.Images))
	}
	recoveredDashboard := tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	recoveredDashboard.AdoptStandbyComposer("session", recoveredOwner.TakeLiveComposer())
	recoveredBefore := standbyDraft(t, recoveredDashboard, "session")
	var fresh startupPrompts
	fresh.applyOutcomes("session", map[string]wiretypes.StartupPromptOutcome{
		prompt.CommandID: wiretypes.StartupPromptOutcomeRefused{
			EncodedDraft: payload.EncodeDraft(),
			Reason:       "already recovered atomically",
		},
	}, recoveredDashboard, map[string]*chat.ActiveChat{})
	if got := standbyDraft(t, recoveredDashboard, "session"); got != recoveredBefore {
		t.Fatalf("late terminal receipt cannot append the already recovered payload again: %q", got)
	}

	// The daemon kept this one as a detached draft, so the composer that
	// queued it only drops its preview.
	apartComposer := standbyComposer("apart", &config)
	apartComposer.SetDraft("saved by the daemon")
	apartComposer.HandleKey(pressKey(tea.KeyEnter))
	apartPrompt, ok := apartComposer.LatestStartupPrompt()
	if !ok {
		t.Fatal("Enter queued no startup prompt")
	}
	apartComposer.SetDraft("typed since")
	dashboard.AdoptStandbyComposer("apart", apartComposer.TakeLiveComposer())
	pending.insertPending("apart", apartPrompt.CommandID, waitingPrompt(apartPrompt, nil, false, 1))
	pending.applyOutcomes("apart", map[string]wiretypes.StartupPromptOutcome{
		apartPrompt.CommandID: wiretypes.StartupPromptOutcomeRefused{Reason: "saved as a detached draft"},
	}, dashboard, map[string]*chat.ActiveChat{})
	if got := standbyDraft(t, dashboard, "apart"); got != "typed since" {
		t.Fatalf("a prompt the daemon saved was restored too: %q", got)
	}
	if previews := dashboard.StandbyStartupPrompts("apart"); len(previews) != 0 || !promptSettled(&pending, "apart", apartPrompt.CommandID) {
		t.Fatalf("a prompt the daemon saved is still waiting: %#v", previews)
	}

	outcomes := map[string]wiretypes.StartupPromptOutcome{
		prompt.CommandID: wiretypes.StartupPromptOutcomeRefused{
			EncodedDraft: payload.EncodeDraft(),
			Reason:       "destination move cancelled",
		},
	}
	chats := map[string]*chat.ActiveChat{}
	t.Run("legacy receipt resumed after delayed first save erased shared seed", func(t *testing.T) {
		// A late terminal save cleared the old daemon's session draft.
		// Resume with only the terminal's newer text and retry receipt.
		owner := standbyComposer("session", &config)
		owner.SetDraft(saved)
		retry := owner.StartupRetryPrompts()[0]
		d := tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})
		d.AdoptStandbyComposer("session", owner.TakeLiveComposer())
		resumed := startupPrompts{mailboxes: map[string]*sessionMailbox{"session": heldMailbox()}}
		resumed.resume(namedSession{id: "session"}, retry.Prompt, retry.InheritedDraft, updates, tracker)
		resumed.applyOutcomes("session", outcomes, d, nil)
		if got := standbyDraft(t, d, "session"); got != recoveredBefore {
			t.Fatalf("resumed legacy refusal lost the merged draft: %q", got)
		}
	})

	pending.applyOutcomes("session", outcomes, dashboard, chats)
	recovered := standbyDraft(t, dashboard, "session")
	pending.applyOutcomes("session", outcomes, dashboard, chats)
	if got := standbyDraft(t, dashboard, "session"); got != recovered {
		t.Fatalf("second refusal changed the draft to %q", got)
	}
	if recovered != recoveredBefore {
		t.Fatalf("legacy refusal did not restore the original text and image exactly once: %q", recovered)
	}
	if previews := dashboard.StandbyStartupPrompts("session"); len(previews) != 0 {
		t.Fatalf("startup previews = %#v", previews)
	}
	if !promptSettled(&pending, "session", prompt.CommandID) {
		t.Fatal("the refused prompt must settle")
	}

	recalledComposer := standbyComposer("recalled", &config)
	recalledComposer.SetDraft("edit me")
	recalledComposer.HandleKey(pressKey(tea.KeyEnter))
	recalledPrompt, ok := recalledComposer.LatestStartupPrompt()
	if !ok {
		t.Fatal("Enter queued no startup prompt")
	}
	recalledComposer.HandleKey(pressKey(tea.KeyUp))
	recalledComposer.Paste(" now")
	dashboard.AdoptStandbyComposer("recalled", recalledComposer.TakeLiveComposer())
	pending.insertPending("recalled", recalledPrompt.CommandID, waitingPrompt(recalledPrompt, nil, true, 1))
	answerAdmission(&pending, dashboard, "recalled", recalledPrompt, client.DaemonRefusal{Message: "explicit admission refusal"})
	if !promptSettled(&pending, "recalled", recalledPrompt.CommandID) {
		t.Fatal("a refused prompt that is back in the composer must settle")
	}
	pending.applyOutcomes("recalled", map[string]wiretypes.StartupPromptOutcome{
		recalledPrompt.CommandID: wiretypes.StartupPromptOutcomeRefused{
			EncodedDraft: recalledPrompt.Payload.EncodeDraft(),
			Reason:       "not admitted",
		},
	}, dashboard, chats)
	if got := standbyDraft(t, dashboard, "recalled"); got != "edit me now" {
		t.Fatalf("recalled draft = %q", got)
	}
	if !promptSettled(&pending, "recalled", recalledPrompt.CommandID) {
		t.Fatal("the recalled prompt must settle")
	}
}

func TestQuickReplySettlement(t *testing.T) {
	for _, result := range []string{"accepted", "detached", "merged", "unadmitted"} {
		t.Run(result, func(t *testing.T) {
			for _, cardGone := range []bool{false, true} {
				for _, occupied := range []bool{false, true} {
					dashboard := populatedDashboard()
					dashboard.SetSessionAttentionFor("session-1", core.SessionAttentionImportant)
					dashboard.SetPriority(nil, &core.PriorityActivity{
						Incarnation:  "test",
						Revision:     1,
						HighWaterSeq: 1,
						UnreadCount:  1,
						Items: []core.PriorityItem{{
							ID:        "reply:session-1:m1",
							Seq:       1,
							UnreadSeq: 1,
							SessionID: "session-1",
							Kind:      core.PriorityKindFollowUp,
							Reasons:   []core.PriorityReason{core.PriorityReasonWorkComplete},
							Actions:   core.PriorityActions{QuickReply: true, Suspend: true, OpenSession: true},
						}},
					})
					notices := chat.NewNotices()
					dashboard.ShareNotices(notices)
					if occupied {
						dashboard.SeedStandbyPrompt("session-1", "Keep the real composer")
					}
					dashboard.FocusSessions()
					// Tab visits the deck after Sessions while Priority is shown.
					dashboard.ShowPriority()
					dashboard.HandleKey(pressKey(tea.KeyTab))
					for _, ch := range "Quick response" {
						dashboard.HandleKey(tea.KeyPressMsg{Code: ch, Text: string(ch)})
					}
					reply, ok := dashboard.HandleKey(pressKey(tea.KeyEnter)).(tui.DashboardActionNotificationReply)
					if !ok {
						t.Fatal("quick reply submission")
					}
					sessionID, prompt := reply.SessionID, reply.Prompt
					var pending startupPrompts
					pending.insertPending(sessionID, prompt.CommandID, waitingPrompt(prompt, nil, false, 0))
					if cardGone {
						dashboard.SetSessionAttentionFor(sessionID, core.SessionAttentionWorking)
						dashboard.SetPriority(nil, &core.PriorityActivity{Incarnation: "test", Revision: 2, HighWaterSeq: 1})
					}
					const reason = "reply rejected"
					var wantNotice string
					if result == "unadmitted" {
						answerAdmission(&pending, dashboard, sessionID, prompt, client.DaemonRefusal{Message: reason})
					} else {
						var outcome wiretypes.StartupPromptOutcome = wiretypes.StartupPromptOutcomeAccepted{}
						switch result {
						case "detached":
							outcome = wiretypes.StartupPromptOutcomeRefused{Reason: reason}
							wantNotice = "Queued prompt not sent. To recover it, open Workspaces and choose Drafts: " + reason
						case "merged":
							outcome = wiretypes.StartupPromptOutcomeRefused{Reason: reason, EncodedDraft: prompt.Payload.EncodeDraft()}
						}
						pending.applyOutcomes(sessionID, map[string]wiretypes.StartupPromptOutcome{prompt.CommandID: outcome}, dashboard, nil)
					}
					if !promptSettled(&pending, sessionID, prompt.CommandID) {
						t.Fatal("the quick reply must settle")
					}
					restore := result == "unadmitted" || result == "merged"
					saved, _ := dashboard.StandbyPromptDraft(sessionID)
					decoded, err := chat.PromptPayloadDecodeDraft(saved)
					if err != nil {
						t.Fatal(err)
					}
					want := ""
					switch {
					case occupied:
						want = "Keep the real composer"
					case restore && cardGone:
						want = "Quick response"
					}
					if decoded.Text != want {
						t.Fatalf("cardGone=%v occupied=%v: draft %q, want %q", cardGone, occupied, decoded.Text, want)
					}
					history := notices.History()
					if restore {
						if len(history) == 0 || !history[0].Failure || !strings.Contains(history[0].Text, reason) || !strings.Contains(history[0].Text, "Quick response") {
							t.Errorf("missing unsent reply in failure notice: %#v", history)
						}
					} else if wantNotice != "" {
						if len(history) == 0 || !history[0].Failure || history[0].Text != wantNotice {
							t.Fatalf("want failure %q, got %#v", wantNotice, history)
						}
					}
					if cardGone {
						continue
					}
					next := dashboard.HandleKey(pressKey(tea.KeyEnter))
					if restore {
						again, ok := next.(tui.DashboardActionNotificationReply)
						if !ok || again.Prompt.Payload.Text != "Quick response" {
							t.Fatalf("expected retryable quick reply, got %#v", next)
						}
					} else if _, ok := next.(tui.DashboardActionOpen); !ok {
						t.Fatalf("settled quick reply still available to send: %#v", next)
					}
				}
			}
		})
	}
}

func TestRecalledStartupPromptKeepsEditsAndLegacyInput(t *testing.T) {
	config := core.DefaultConfig()
	for _, encoded := range []string{"", "edit me"} {
		for _, edit := range []string{"", " now"} {
			dashboard := tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})
			composer := standbyComposer("session", &config)
			composer.SetDraft("edit me")
			composer.HandleKey(pressKey(tea.KeyEnter))
			prompt, ok := composer.LatestStartupPrompt()
			if !ok {
				t.Fatal("Enter queued no startup prompt")
			}
			composer.HandleKey(pressKey(tea.KeyUp))
			if edit != "" {
				composer.Paste(edit)
			}
			dashboard.AdoptStandbyComposer("session", composer.TakeLiveComposer())
			var pending startupPrompts
			pending.insertPending("session", prompt.CommandID, waitingPrompt(prompt, nil, true, 1))
			pending.applyOutcomes("session", map[string]wiretypes.StartupPromptOutcome{
				prompt.CommandID: wiretypes.StartupPromptOutcomeRefused{EncodedDraft: encoded, Reason: "not sent"},
			}, dashboard, nil)
			want := ""
			if encoded != "" || edit != "" {
				want = "edit me" + edit
			}
			if got := standbyDraft(t, dashboard, "session"); got != want {
				t.Fatalf("after refusal, recalled draft = %q, want %q", got, want)
			}
		}
	}
}

func TestUnadmittedNativeQuickReplyRestoresComposerWhenReplacedByAnotherNotification(t *testing.T) {
	for _, replacement := range []struct {
		name string
		item core.PriorityItem
	}{
		{
			name: "follow_up",
			item: core.PriorityItem{
				ID:        "reply:session-1:msg-1",
				SessionID: "session-1",
				Kind:      core.PriorityKindFollowUp,
				Actions:   core.PriorityActions{QuickReply: true, OpenSession: true},
			},
		},
		{
			name: "replacement_native",
			item: core.PriorityItem{
				ID:              "native:session-1:req-2",
				SessionID:       "session-1",
				TargetSessionID: "session-1",
				Kind:            core.PriorityKindNative,
				Form:            &core.PriorityFormRef{Holder: "session-1", RequestID: "req-2", Native: true, Message: "Second question"},
				Actions:         core.PriorityActions{QuickReply: true, OpenSession: true},
			},
		},
	} {
		t.Run(replacement.name, func(t *testing.T) {
			dashboard := populatedDashboard()
			dashboard.SetPriority(&core.PriorityNotifications{
				Incarnation:       "test",
				Revision:          1,
				Count:             1,
				WaitingSessionIDs: []string{"session-1"},
				Items: []core.PriorityItem{{
					ID:              "native:session-1:req-1",
					SessionID:       "session-1",
					TargetSessionID: "session-1",
					Kind:            core.PriorityKindNative,
					Form:            &core.PriorityFormRef{Holder: "session-1", RequestID: "req-1", Native: true, Message: "First question"},
					Actions:         core.PriorityActions{QuickReply: true, OpenSession: true},
				}},
			}, nil)
			notices := chat.NewNotices()
			dashboard.ShareNotices(notices)
			dashboard.ShowPriority()
			dashboard.SetPriorityTab(tui.PriorityTabNotifications)
			dashboard.HandleKey(pressKey(tea.KeyTab))
			for _, ch := range "Native answer" {
				dashboard.HandleKey(tea.KeyPressMsg{Code: ch, Text: string(ch)})
			}
			reply, ok := dashboard.HandleKey(pressKey(tea.KeyEnter)).(tui.DashboardActionNotificationReply)
			if !ok {
				t.Fatalf("native quick reply action = %T", reply)
			}
			// Replace the original native prompt with another replyable notification
			// for the same session while the reply is in flight.
			dashboard.SetPriority(&core.PriorityNotifications{
				Incarnation:       "test",
				Revision:          2,
				Count:             1,
				WaitingSessionIDs: []string{"session-1"},
				Items:             []core.PriorityItem{replacement.item},
			}, nil)
			var pending startupPrompts
			pending.insertPending(reply.SessionID, reply.Prompt.CommandID, waitingPrompt(reply.Prompt, nil, false, 0))
			answerAdmission(&pending, dashboard, reply.SessionID, reply.Prompt, client.DaemonRefusal{Message: "prompt expired"})
			saved, ok := dashboard.StandbyPromptDraft("session-1")
			if !ok {
				t.Fatal("failed native reply was not restored to session composer")
			}
			decoded, err := chat.PromptPayloadDecodeDraft(saved)
			if err != nil {
				t.Fatal(err)
			}
			if decoded.Text != "Native answer" {
				t.Fatalf("restored composer draft = %q, want %q", decoded.Text, "Native answer")
			}
			for _, notice := range notices.History() {
				if strings.Contains(notice.Text, "The reply remains in the Notifications pane") {
					t.Fatalf("notice falsely promised Notifications pane recovery: %q", notice.Text)
				}
			}
		})
	}
}

func TestUnadmittedMovePromptsWaitForExactOriginAndReturnToDraftOnCancel(t *testing.T) {
	var pending startupPrompts
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	moveA := "move-a"
	pending.beginMove("session", &moveA)
	prompt := chat.StartupPrompt{
		CommandID:       "held-a",
		Payload:         chat.PromptPayloadText("original queued input"),
		MoveOperationID: &moveA,
	}
	pending.enqueue(namedSession{id: "session", name: chat.SessionName{Title: "Session name"}}, prompt, nil, updates, tracker)
	completed := true
	pending.observeMove("session", "historical-move", &completed)
	var c dashboardContext
	dashboard := tui.NewDashboardState(core.DefaultConfig(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	dashboard.SeedStandbyPrompt("session", "newer draft")
	if pending.flushHeld(c.sessionNoticeLabel, updates, tracker, dashboard, nil) || !updates.IsEmpty() {
		t.Fatal("a historical Move must not release the new prompt")
	}
	if blockers := tracker.Blockers(); len(blockers) != 1 {
		t.Fatalf("local admission remains tracked for bounded quit: %v", blockers)
	}
	pending.finishMove("session", nil)
	if !pending.flushHeld(c.sessionNoticeLabel, updates, tracker, dashboard, nil) {
		t.Fatal("the restored draft asked for no frame")
	}
	if got := standbyDraft(t, dashboard, "session"); got != "newer draft\n\noriginal queued input" {
		t.Fatalf("draft = %q", got)
	}
	if blockers := tracker.Blockers(); len(blockers) != 0 {
		t.Fatalf("blockers = %v", blockers)
	}
	if pending.originAdmission("session", nil) != originAdmissionSend {
		t.Fatal("a prompt without an origin is sent")
	}

	moveB := "move-b"
	pending.beginMove("session", &moveB)
	prompt = chat.StartupPrompt{
		CommandID:       "held-b",
		Payload:         chat.PromptPayloadText("recalled before admission"),
		MoveOperationID: &moveB,
	}
	pending.enqueue(namedSession{id: "session", name: chat.SessionName{Title: "Session name"}}, prompt, nil, updates, tracker)
	pending.withdraw(namedSession{id: "session", name: chat.SessionName{Title: "Session name"}}, prompt, dashboard, nil, updates, tracker)
	if received, ok, _ := updates.TryRecv(); ok || !promptSettled(&pending, "session", "held-b") {
		t.Fatalf("a prompt the daemon never saw must settle here, got %#v", received)
	}
	if blockers := tracker.Blockers(); len(blockers) != 0 {
		t.Fatalf("blockers = %v", blockers)
	}
}

// Rust runs this test with Tokio's clock paused (`start_paused = true`); it
// runs here in a testing/synctest bubble, whose clock is fake and advances
// only while every goroutine of the bubble is blocked.
func TestTransportBeforeAdmissionRetriesTheSamePayloadBeforeRecallCanRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mailbox := newSessionMailbox()
		defer mailbox.stop()
		independent := newSessionMailbox()
		defer independent.stop()
		type attempt struct {
			number int
			prompt chat.StartupPrompt
		}
		attempts := make(chan attempt, 4)
		recovered := make(chan struct{})
		var attemptCount atomic.Int64
		originalMove := "original-move"
		prompt := chat.StartupPrompt{
			CommandID:       "retry-stable",
			Payload:         chat.PromptPayloadText("keep exact payload"),
			MoveOperationID: &originalMove,
		}
		retried := prompt
		tracker, _ := client.NewCriticalOperationTracker()
		guard := tracker.Begin("queued exact-ID retry")
		if err := mailbox.admit(func(context.Context) {
			settlement, settle := newSettlement()
			defer settle()
			retryAdmission(settlement, func(context.Context) bool {
				number := int(attemptCount.Add(1) - 1)
				attempts <- attempt{number: number, prompt: retried}
				if number == 0 {
					return false
				}
				<-recovered
				return true
			})
			guard.Release()
		}); err != nil {
			t.Fatal(err)
		}
		recalled := make(chan struct{})
		if err := mailbox.admit(func(context.Context) { close(recalled) }); err != nil {
			t.Fatal(err)
		}
		first := <-attempts
		if !first.prompt.Equal(&prompt) {
			t.Fatalf("first attempt sent %#v", first.prompt)
		}
		select {
		case <-recalled:
			t.Fatal("recall ran before the admission resolved")
		default:
		}
		if blockers := tracker.Blockers(); len(blockers) != 1 {
			t.Fatalf("blockers = %v", blockers)
		}
		done := make(chan struct{})
		if err := independent.admit(func(context.Context) { close(done) }); err != nil {
			t.Fatal(err)
		}
		<-done
		// tokio::time::advance(1 s)
		time.Sleep(time.Second)
		second := <-attempts
		if second.number != 1 {
			t.Fatalf("second attempt number = %d", second.number)
		}
		if !second.prompt.Equal(&prompt) {
			t.Fatalf("second attempt sent %#v", second.prompt)
		}
		select {
		case <-recalled:
			t.Fatal("recall must remain behind the unresolved exact-ID admission")
		default:
		}
		close(recovered)
		<-recalled
		if blockers := tracker.Blockers(); len(blockers) != 0 {
			t.Fatalf("blockers = %v", blockers)
		}
	})
}

// A startup prompt whose admission keeps failing is tried again without end,
// so a failure is logged at WARN only when it differs from the attempt
// before it; a repeat is logged at DEBUG. Each prompt keeps its own record.
// A daemon handoff, which is expected, is never logged above DEBUG.
func TestARetriedStartupPromptWarnsOnlyWhenItsFailureChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
		defer slog.SetDefault(original)
		updates := async.NewUnbounded[dashboardIoUpdate]()
		refused, restarting := errors.New("connection refused"), errors.New("daemon restarting")
		admit := func(id string, failures ...error) {
			settlement, settle := newSettlement()
			defer settle()
			attempt := 0
			admitStartupPrompt(settlement, id, updates, "session", chat.StartupPrompt{CommandID: id}, func(context.Context) error {
				attempt++
				if attempt <= len(failures) {
					return failures[attempt-1]
				}
				return nil
			})
			if attempt != len(failures)+1 {
				t.Fatalf("%s: %d attempts, want %d", id, attempt, len(failures)+1)
			}
		}
		handoffCode := "daemon_handoff"
		handoff := &client.HttpApiError{Status: http.StatusServiceUnavailable, Code: &handoffCode, Message: "the daemon is being replaced"}
		admit("first", refused, refused, restarting, refused)
		admit("second", refused)
		admit("third", handoff, handoff, refused)
		var got []string
		for line := range strings.Lines(output.String()) {
			_, logged, _ := strings.Cut(line, "level=")
			got = append(got, strings.TrimSpace(logged))
		}
		want := []string{
			`WARN msg="dashboard save was not confirmed; retrying" operation=first error="connection refused"`,
			`DEBUG msg="dashboard save is still not confirmed; retrying" operation=first error="connection refused"`,
			`WARN msg="dashboard save was not confirmed; retrying" operation=first error="daemon restarting"`,
			`WARN msg="dashboard save was not confirmed; retrying" operation=first error="connection refused"`,
			`WARN msg="dashboard save was not confirmed; retrying" operation=second error="connection refused"`,
			`DEBUG msg="dashboard operation was refused during a daemon handoff" operation=third error="HTTP 503 Service Unavailable: the daemon is being replaced"`,
			`DEBUG msg="dashboard operation was refused during a daemon handoff" operation=third error="HTTP 503 Service Unavailable: the daemon is being replaced"`,
			`WARN msg="dashboard save was not confirmed; retrying" operation=third error="connection refused"`,
		}
		if !slices.Equal(got, want) {
			t.Fatalf("logged\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
}

// A session's startup prompt outcomes are checked again after every failed
// check, without end, so each failed check is logged once, with its
// session, by its job, against the session's previous failure, which the
// dashboard keeps: at WARN when it differs from the check before it in that
// session, and at DEBUG when it repeats it. A success makes the next
// failure warn again. A check is logged before the dashboard takes its
// answer, so one whose answer a stopped dashboard never takes is logged
// too.
func TestAFailedStartupPromptOutcomeCheckWarnsOnlyWhenItsFailureChanges(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_OUTCOME_CHECK_CHILD") {
		return
	}
	// Checks log from their own goroutines, so the buffer has a lock.
	var (
		logMu  sync.Mutex
		output bytes.Buffer
	)
	logged := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return output.String()
	}
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return output.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(original)

	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	for _, id := range []string{"first", "second"} {
		session := store.CheckpointTestSession(id)
		check(t, store.SaveSessionTo(store.DatabasePath(), &session))
	}
	// The stand-in answers each check with the answer the step queued for
	// it: a failure by name, an unknown session, or a success.
	var (
		mu      sync.Mutex
		answers = map[string]string{}
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		answer, ok := answers[r.URL.Path]
		delete(answers, r.URL.Path)
		mu.Unlock()
		switch {
		case !ok:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		case answer == "ok":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		case answer == "missing":
			http.Error(w, "unknown session", http.StatusNotFound)
		default:
			http.Error(w, "failure "+answer, http.StatusConflict)
		}
	}))
	t.Cleanup(api.Close)
	serveMetadataControl(t, api.Listener)

	updates := async.NewUnbounded[dashboardIoUpdate]()
	c := dashboardContext{dashboard: actionsPopulatedDashboard(), dashboardIoTx: updates}
	defer c.startupPrompts.release()
	c.startupPrompts.polls = map[string]*outcomePoll{}
	for _, sessionID := range []string{"first", "second"} {
		c.startupPrompts.insertPending(sessionID, "prompt", &trackedPromptWaiting{prompt: chat.StartupPrompt{CommandID: "prompt"}})
		c.startupPrompts.polls[sessionID] = newOutcomePoll()
	}
	// start runs session's check, and only that one, as the dashboard's
	// drain does once it is due, with the daemon giving answer, and returns
	// the check's update.
	start := func(session, answer string) dashboardIoUpdate {
		t.Helper()
		mu.Lock()
		answers["/api/v1/sessions/"+session+"/startup-prompts/outcomes"] = answer
		mu.Unlock()
		for id, poll := range c.startupPrompts.polls {
			poll.next = time.Now().Add(time.Hour)
			if id == session {
				poll.next = time.Time{}
			}
		}
		c.startupPrompts.poll(updates)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		update, ok := updates.Recv(ctx)
		if !ok {
			t.Fatalf("the check of %s did not answer: %s", session, logged())
		}
		return update
	}
	read := func(session, answer string) {
		t.Helper()
		c.applyDashboardIoUpdate(start(session, answer))
	}

	read("first", "a")
	read("second", "a")
	read("first", "a")
	read("second", "a")
	read("first", "b")
	read("first", "a")
	read("first", "a")
	read("first", "ok")
	read("first", "a")
	read("second", "a")
	read("first", "missing")
	read("first", "missing")
	read("first", "a")
	// The dashboard stops before it takes the answer of this check.
	start("second", "b")

	// Each logged line, shortened to its level, message, session and
	// failure.
	var got []string
	log := logged()
	for line := range strings.Lines(log) {
		if !strings.Contains(line, `operation="checking queued prompt outcomes"`) {
			continue
		}
		level, _, _ := strings.Cut(strings.TrimPrefix(line[strings.Index(line, "level="):], "level="), " ")
		_, message, _ := strings.Cut(line, `msg="`)
		message, _, _ = strings.Cut(message, `"`)
		_, session, _ := strings.Cut(line, "session_id=")
		session, _, _ = strings.Cut(session, " ")
		failure := "?"
		for text, name := range map[string]string{"failure a": "a", "failure b": "b", "unknown session": "missing"} {
			if strings.Contains(line, text) {
				failure = name
			}
		}
		got = append(got, fmt.Sprintf("%s %s: %s %s", level, message, session, failure))
	}
	const (
		failed = "WARN dashboard background operation failed: "
		again  = "DEBUG dashboard background operation failed again; retrying: "
	)
	want := []string{
		failed + "first a",
		failed + "second a",
		again + "first a",
		again + "second a",
		failed + "first b",
		failed + "first a",
		again + "first a",
		failed + "first a",
		again + "second a",
		failed + "first missing",
		again + "first missing",
		failed + "first a",
		failed + "second b",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("logged\n%s\nwant\n%s\nlog:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), log)
	}
}

// Hard-won: #2261: a refused prompt that did not fit in the composer was tried, and its notice shown, every second.
func TestARefusedPromptThatDoesNotFitWaitsForTheComposerToChange(t *testing.T) {
	config := core.DefaultConfig()
	reference, err := core.NewAttachmentRef([]byte("\x89PNG\r\n\x1a\ninstalled"), "image/png", 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	image, err := chat.ClipboardImageFromReference(reference)
	if err != nil {
		t.Fatal(err)
	}
	payload := chat.PromptPayloadWithImage("original ", image)
	withImages := func(count int) string {
		draft := payload.EncodeDraft()
		for range count - 1 {
			if draft, err = core.MergeDrafts(draft, payload.EncodeDraft()); err != nil {
				t.Fatal(err)
			}
		}
		return draft
	}
	move := "move"
	prompt := func(id string, origin *string) chat.StartupPrompt {
		return chat.StartupPrompt{CommandID: id, Payload: payload, MoveOperationID: origin}
	}
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	named := namedSession{id: "session", name: chat.SessionName{Title: "Session name"}}
	// newRefused is a session whose full composer could not take back the
	// refused prompt, and the notices shown for it since.
	newRefused := func(t *testing.T) (*startupPrompts, *tui.DashboardState, func() string) {
		t.Helper()
		dashboard := tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})
		dashboard.SeedStandbyPrompt("session", withImages(core.MaxImages))
		notice := func() string {
			text, _ := dashboard.Notice()
			emptyBar(dashboard)
			return text
		}
		pending := &startupPrompts{}
		pending.insertPending("session", "refused", waitingPrompt(prompt("refused", nil), nil, false, 0))
		pending.insertPending("session", "waiting", waitingPrompt(prompt("waiting", nil), nil, false, 1))
		answerAdmission(pending, dashboard, "session", prompt("refused", nil), client.DaemonRefusal{Message: "not taken"})
		if got := notice(); !strings.HasPrefix(got, "Could not restore the queued prompt for session session yet") {
			t.Fatalf("notice = %q", got)
		}
		if ids := pending.awaitingOutcome("session"); !slices.Equal(ids, []string{"waiting"}) {
			t.Fatalf("the daemon is asked about %q, want only the unanswered prompt", ids)
		}
		return pending, dashboard, notice
	}

	// keptReceipts is the prompts a terminal that opens draft follows again.
	keptReceipts := func(draft string) []string {
		reopened := standbyComposer("session", &config)
		reopened.SetDraft(draft)
		ids := []string{}
		for _, retry := range reopened.StartupRetryPrompts() {
			ids = append(ids, retry.Prompt.CommandID)
		}
		return ids
	}

	t.Run("restored once it fits", func(t *testing.T) {
		pending, dashboard, notice := newRefused(t)
		full := standbyDraft(t, dashboard, "session")
		if pending.retryRefused(dashboard, nil) || notice() != "" || promptSettled(pending, "session", "refused") {
			t.Fatal("an unchanged composer was tried again")
		}
		changed, err := core.MergeDrafts(full, "typed since")
		if err != nil {
			t.Fatal(err)
		}
		dashboard.SeedStandbyPrompt("session", changed)
		if pending.retryRefused(dashboard, nil) || notice() != "" || promptSettled(pending, "session", "refused") {
			t.Fatal("the same failure was reported again")
		}
		dashboard.SeedStandbyPrompt("session", withImages(core.MaxImages-1))
		redraw := pending.retryRefused(dashboard, nil)
		if got := notice(); !redraw || got != "Queued prompt for session session returned to the draft: not taken" || !promptSettled(pending, "session", "refused") {
			t.Fatalf("the prompt fits now, but was not settled: %q, redraw %v", got, redraw)
		}
		if pending.retryRefused(dashboard, nil) {
			t.Fatal("a restored prompt asked for another frame")
		}
		if got := standbyDraft(t, dashboard, "session"); got != withImages(core.MaxImages) {
			t.Fatalf("draft = %q, want the prompt restored once", got)
		}
		pending.applyOutcomes("session", map[string]wiretypes.StartupPromptOutcome{"waiting": wiretypes.StartupPromptOutcomeAccepted{}}, dashboard, nil)
		if !promptSettled(pending, "session", "waiting") {
			t.Fatal("the other prompt did not settle")
		}
	})
	t.Run("drawn when a drain restores it", func(t *testing.T) {
		pending, dashboard, _ := newRefused(t)
		// Nothing left to ask a daemon about.
		pending.settle("session", "waiting")
		c := idleDrainContext(dashboard)
		c.startupPrompts = *pending
		if c.drainFeeds() {
			t.Fatal("a drain that changed nothing asked for a frame")
		}
		dashboard.SeedStandbyPrompt("session", withImages(core.MaxImages-1))
		if !c.drainFeeds() {
			t.Fatal("the draft changed on a drain that asked for no frame")
		}
		if got := standbyDraft(t, dashboard, "session"); got != withImages(core.MaxImages) {
			t.Fatalf("draft = %q, want the prompt restored", got)
		}
		if c.drainFeeds() {
			t.Fatal("the next drain asked for another frame")
		}
	})
	t.Run("not reopened by a late answer", func(t *testing.T) {
		pending, dashboard, notice := newRefused(t)
		before := standbyDraft(t, dashboard, "session")
		for _, late := range []wiretypes.StartupPromptOutcome{
			wiretypes.StartupPromptOutcomeRefused{EncodedDraft: payload.EncodeDraft(), Reason: "refused again"},
			wiretypes.StartupPromptOutcomeAccepted{},
		} {
			pending.applyOutcomes("session", map[string]wiretypes.StartupPromptOutcome{"refused": late}, dashboard, nil)
		}
		c := idleDrainContext(dashboard)
		c.startupPrompts = *pending
		c.applyDashboardIoUpdate(dashboardIoUpdateStartupPromptQueued{
			sessionID: "session", prompt: prompt("refused", nil), err: errors.New("lost acknowledgement"),
		})
		if got := notice(); got != "" || standbyDraft(t, dashboard, "session") != before {
			t.Fatalf("a late answer changed the refused prompt: %q", got)
		}
		dashboard.SeedStandbyPrompt("session", withImages(core.MaxImages-1))
		c.startupPrompts.retryRefused(dashboard, nil)
		if got := notice(); got != "Queued prompt for session session returned to the draft: not taken" {
			t.Fatalf("notice = %q, want the first reason", got)
		}
	})
	t.Run("compared without encoding the draft", func(t *testing.T) {
		pending, dashboard, _ := newRefused(t)
		unrestored := testing.AllocsPerRun(100, func() { pending.retryRefused(dashboard, nil) })
		answered := &startupPrompts{}
		for order, id := range []string{"first", "second"} {
			answered.insertPending("session", id, waitingPrompt(prompt(id, nil), nil, false, uint64(order)))
		}
		if waiting := testing.AllocsPerRun(100, func() { answered.retryRefused(dashboard, nil) }); unrestored > waiting {
			t.Fatalf("looking at an unchanged composer made %v allocations, want %v", unrestored, waiting)
		}
	})
	t.Run("recalled", func(t *testing.T) {
		pending, dashboard, _ := newRefused(t)
		pending.beginMove("session", &move)
		pending.enqueue(named, prompt("held", &move), nil, updates, tracker)
		for _, recalled := range []chat.StartupPrompt{prompt("refused", nil), prompt("held", &move)} {
			pending.withdraw(named, recalled, dashboard, nil, updates, tracker)
			if received, sent, _ := updates.TryRecv(); sent || !promptSettled(pending, "session", recalled.CommandID) {
				t.Fatalf("the recalled prompt %q must settle here, got %#v", recalled.CommandID, received)
			}
		}
		pending.retainUnconfirmed(dashboard, nil)
		before := standbyDraft(t, dashboard, "session")
		if ids := keptReceipts(before); !slices.Equal(ids, []string{"waiting"}) {
			t.Fatalf("receipts after the recall = %q, want only the unanswered prompt", ids)
		}
		pending.retryRefused(dashboard, nil)
		if got := standbyDraft(t, dashboard, "session"); got != before {
			t.Fatalf("the recalled prompt was restored too: %q", got)
		}
	})
	t.Run("kept when the terminal closes", func(t *testing.T) {
		pending, dashboard, _ := newRefused(t)
		pending.retainUnconfirmed(dashboard, nil)
		saved := standbyDraft(t, dashboard, "session")
		if !strings.Contains(saved, "Not sent: not taken") {
			t.Fatalf("lost unsent prompt: %q", saved)
		}
		ids := keptReceipts(saved)
		if !slices.Equal(ids, []string{"waiting"}) {
			t.Fatalf("kept receipts = %q", ids)
		}
	})
	t.Run("never sent", func(t *testing.T) {
		pending, dashboard, notice := newRefused(t)
		pending.beginMove("session", &move)
		pending.enqueue(named, prompt("held", &move), nil, updates, tracker)
		// The daemon is being asked about the session's other prompt.
		stopped, next := false, time.Now().Add(time.Minute)
		poll := &outcomePoll{task: func() { stopped = true }, next: next, backoff: 8 * time.Second}
		pending.polls = map[string]*outcomePoll{"session": poll}
		pending.finishMove("session", nil)
		c := idleDrainContext(dashboard)
		c.startupPrompts = *pending
		if !c.drainFeeds() {
			t.Fatal("the refusal asked for no frame")
		}
		if got := notice(); !strings.HasPrefix(got, "Could not restore the queued prompt for session session yet") {
			t.Fatalf("notice = %q", got)
		}
		if stopped || poll.task == nil || !poll.next.Equal(next) || poll.backoff != 8*time.Second {
			t.Fatalf("refusing the held prompt restarted the question about the other: stopped %v, %#v", stopped, poll)
		}
		if c.drainFeeds() || notice() != "" {
			t.Fatal("the held prompt was refused again")
		}
		if blockers := tracker.Blockers(); len(blockers) != 0 {
			t.Fatalf("quitting waits for a prompt that will not be sent: %q", blockers)
		}
		pending.cancelUnadmitted(dashboard, nil)
		if got := notice(); got != "" {
			t.Fatalf("closing the terminal refused the prompt again: %q", got)
		}
	})
	t.Run("each reason said once", func(t *testing.T) {
		filename := "notes.txt"
		file, err := core.NewFileAttachmentRef([]byte("notes"), filename, "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		marker := core.FileMarker(1, filename)
		filePayload := chat.PromptPayload{Text: marker, Files: []chat.PromptFile{{
			Range: chat.ByteRange{Start: 0, End: len(marker)}, Number: 1, File: chat.AttachedFile{Filename: filename, Reference: &file},
		}}}
		withFile := filePayload.EncodeDraft()
		fullOfFiles := withFile
		for range core.MaxFiles - 1 {
			if fullOfFiles, err = core.MergeDrafts(fullOfFiles, withFile); err != nil {
				t.Fatal(err)
			}
		}
		both, err := core.MergeDrafts(payload.EncodeDraft(), withFile)
		if err != nil {
			t.Fatal(err)
		}
		bothPayload, err := chat.PromptPayloadDecodeDraft(both)
		if err != nil {
			t.Fatal(err)
		}
		pending, dashboard, notice := newRefused(t)
		bothPrompt := chat.StartupPrompt{CommandID: "both", Payload: bothPayload}
		pending.insertPending("session", "both", waitingPrompt(bothPrompt, nil, false, 2))
		pending.settle("session", "refused")
		answerAdmission(pending, dashboard, "session", bothPrompt, client.DaemonRefusal{Message: "not taken"})
		said := []string{notice()}
		for _, draft := range []string{fullOfFiles, withImages(core.MaxImages), fullOfFiles} {
			dashboard.SeedStandbyPrompt("session", draft)
			redraw := pending.retryRefused(dashboard, nil)
			got := notice()
			if redraw != (got != "") {
				t.Fatalf("redraw %v with notice %q", redraw, got)
			}
			said = append(said, got)
		}
		if !strings.Contains(said[0], "10 images") || !strings.Contains(said[1], "10 files") || said[2] != "" || said[3] != "" {
			t.Fatalf("notices = %q, want each reason once", said)
		}
	})
	t.Run("not taken by the daemon", func(t *testing.T) {
		for _, closing := range []bool{false, true} {
			// The notice area is shared, so it names the session of a prompt that
			// is refused while another session is on screen.
			dashboard := populatedDashboard()
			sessionID, title := "session-2", "Second"
			if shown, _ := dashboard.CurrentSessionID(); shown == sessionID {
				sessionID, title = "session-1", "First"
			}
			dashboard.SeedStandbyPrompt(sessionID, withImages(core.MaxImages))
			c := idleDrainContext(dashboard)
			c.startupPrompts.insertPending(sessionID, "refused", waitingPrompt(prompt("refused", nil), nil, false, 0))
			if closing {
				c.startupPrompts.retainUnconfirmed(dashboard, nil)
				requested := time.Now()
				c.shutdownRequestedAt = &requested
			}
			c.applyDashboardIoUpdate(dashboardIoUpdateStartupPromptQueued{
				sessionID: sessionID, prompt: prompt("refused", nil), err: errors.New("no room"), definitelyUnaccepted: true,
			})
			if got, _ := dashboard.Notice(); !strings.HasPrefix(got, "Could not restore the queued prompt for session "+title+" yet") {
				t.Fatalf("closing %v: notice = %q, want it to name %q", closing, got, title)
			}
			if !closing {
				c.startupPrompts.retainUnconfirmed(dashboard, nil)
			}
			// The daemon has no record of the prompt, so queueing it again would
			// send it.
			saved := standbyDraft(t, dashboard, sessionID)
			if ids := keptReceipts(saved); len(ids) != 0 || !strings.Contains(saved, "Not sent: no room") {
				t.Fatalf("closing %v: opening the session queues %q; saved draft %q", closing, ids, saved)
			}
			if closing {
				continue
			}

			c.startupPrompts.insertPending(sessionID, "fits", waitingPrompt(prompt("fits", nil), nil, false, 1))
			dashboard.SeedStandbyPrompt(sessionID, withImages(core.MaxImages))
			c.applyDashboardIoUpdate(dashboardIoUpdateStartupPromptQueued{
				sessionID: sessionID, prompt: prompt("fits", nil), err: errors.New("no room"), definitelyUnaccepted: true,
			})
			emptyBar(dashboard)
			dashboard.SeedStandbyPrompt(sessionID, withImages(1))
			if !c.drainFeeds() || standbyDraft(t, dashboard, sessionID) != withImages(2) {
				t.Fatalf("the prompt did not return once it fits: %q", standbyDraft(t, dashboard, sessionID))
			}
			if got, _ := dashboard.Notice(); got != "Queued prompt for session "+title+" returned to the draft: no room" {
				t.Fatalf("notice = %q, want it to name %q", got, title)
			}
		}
	})
	t.Run("held when the terminal closes", func(t *testing.T) {
		tracker, _ := client.NewCriticalOperationTracker()
		// The prompt is queued as a person queues it, so the composer also
		// shows its preview.
		composer := standbyComposer("session", &config)
		composer.SetDraft(payload.EncodeDraft())
		composer.HandleKey(pressKey(tea.KeyEnter))
		held, ok := composer.LatestStartupPrompt()
		if !ok {
			t.Fatal("Enter queued no startup prompt")
		}
		held.MoveOperationID = &move
		composer.SetDraft(withImages(core.MaxImages))
		conversation := actionsOpenChat("session")
		conversation.AdoptLiveComposer(*composer.TakeLiveComposer())
		chats := map[string]*chat.ActiveChat{"session": conversation}
		dashboard := tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})
		pending := &startupPrompts{}
		pending.beginMove("session", &move)
		pending.enqueue(named, held, nil, updates, tracker)
		if blockers := tracker.Blockers(); len(blockers) != 1 {
			t.Fatalf("blockers = %q, want the held prompt", blockers)
		}

		pending.cancelUnadmitted(dashboard, chats)
		pending.retainUnconfirmed(dashboard, chats)
		if blockers := tracker.Blockers(); len(blockers) != 0 {
			t.Errorf("quitting waits for a prompt that will not be sent: %q", blockers)
		}
		// Open chats keep receiving their session while the terminal closes,
		// and the draft is saved again.
		view := core.MaterializedSessionEmpty("session")
		conversation.ApplyMaterialized(&view, nil, nil)
		saved := conversation.Draft()
		if !strings.Contains(saved, held.CommandID) {
			t.Fatalf("the saved draft lost the held prompt: %q", saved)
		}
		if ids := keptReceipts(saved); len(ids) != 0 {
			t.Fatalf("opening the session again queues %q, which was refused", ids)
		}
		// Only the user can send it now.
		reopened := actionsOpenChat("session")
		reopened.SetDraft(saved)
		key := tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl | tea.ModAlt}
		if resend, ok := reopened.HandleKey(key).(chat.ChatActionResendSubmission); !ok || resend.CommandID != held.CommandID {
			t.Fatalf("resend = %#v, want the held prompt", resend)
		}
	})
}

// The daemon sends a stored refusal's words beside its English reason, and the
// terminal words them in its own language inside its own sentence.
func TestARefusedPromptIsReportedInTheTerminalsLanguage(t *testing.T) {
	t.Cleanup(func() { l10n.Configure("") })
	l10n.Configure("fr")
	config := core.DefaultConfig()
	dashboard := tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	composer := standbyComposer("apart", &config)
	composer.SetDraft("queued")
	composer.HandleKey(pressKey(tea.KeyEnter))
	prompt, ok := composer.LatestStartupPrompt()
	if !ok {
		t.Fatal("Enter queued no startup prompt")
	}
	dashboard.AdoptStandbyComposer("apart", composer.TakeLiveComposer())
	var pending startupPrompts
	pending.insertPending("apart", prompt.CommandID, waitingPrompt(prompt, nil, false, 1))
	words, err := json.Marshal(l10n.Msg("Move failed: %s", l10n.Msg("the destination was not ready")))
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := wiretypes.UnmarshalStartupPromptOutcomeJSON([]byte(`{"state":"refused","encoded_draft":"","reason":"Move failed: the destination was not ready","words":` + string(words) + `}`))
	if err != nil {
		t.Fatal(err)
	}
	pending.applyOutcomes("apart", map[string]wiretypes.StartupPromptOutcome{prompt.CommandID: outcome}, dashboard, map[string]*chat.ActiveChat{})
	const want = "Prompt en file d'attente non envoyé. Pour le récupérer, ouvrez Espaces de travail et choisissez Brouillons : Le déplacement a échoué : la destination n'était pas prête"
	if _, shown := dashboard.ShownNotice(); shown != want {
		t.Fatalf("notice = %q, want %q", shown, want)
	}
}
