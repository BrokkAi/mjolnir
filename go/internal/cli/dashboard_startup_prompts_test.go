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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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

func TestDurableRefusalsRestoreImagesOnceWithoutDuplicatingRecalledInput(t *testing.T) {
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
	accepted.resume(namedSession{id: "session", name: "Session name"}, retry.Prompt, retry.InheritedDraft, updates, tracker)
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

	// Reopen the actual backend recovery representation: receipt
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
	pending.applyOutcomes("session", outcomes, dashboard, chats)
	recovered := standbyDraft(t, dashboard, "session")
	pending.applyOutcomes("session", outcomes, dashboard, chats)
	if got := standbyDraft(t, dashboard, "session"); got != recovered {
		t.Fatalf("second refusal changed the draft to %q", got)
	}
	decoded, err := chat.PromptPayloadDecodeDraft(recovered)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Text != "newer text\n\noriginal [image 1]" {
		t.Fatalf("recovered text = %q", decoded.Text)
	}
	if len(decoded.Images) != 1 {
		t.Fatalf("recovered images = %d", len(decoded.Images))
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
	// A quick-reply receipt must settle its own line, never restore into or
	// clear the real conversation's independent composer draft.
	for _, refused := range []bool{false, true} {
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
				var outcome wiretypes.StartupPromptOutcome = wiretypes.StartupPromptOutcomeAccepted{}
				if refused {
					outcome = wiretypes.StartupPromptOutcomeRefused{
						EncodedDraft: prompt.Payload.EncodeDraft(),
						Reason:       "reply rejected",
					}
				}
				if cardGone {
					dashboard.SetSessionAttentionFor(sessionID, core.SessionAttentionWorking)
					dashboard.SetPriority(nil, &core.PriorityActivity{Incarnation: "test", Revision: 2, HighWaterSeq: 1})
				}
				pending.applyOutcomes(sessionID, map[string]wiretypes.StartupPromptOutcome{prompt.CommandID: outcome}, dashboard, map[string]*chat.ActiveChat{})
				if !promptSettled(&pending, sessionID, prompt.CommandID) {
					t.Fatal("the quick reply must settle")
				}
				saved, _ := dashboard.StandbyPromptDraft(sessionID)
				decoded, err := chat.PromptPayloadDecodeDraft(saved)
				if err != nil {
					t.Fatal(err)
				}
				want := ""
				switch {
				case occupied:
					want = "Keep the real composer"
				case refused && cardGone:
					want = "Quick response"
				}
				if decoded.Text != want {
					t.Fatalf("refused=%v cardGone=%v occupied=%v: draft %q, want %q", refused, cardGone, occupied, decoded.Text, want)
				}
				if refused {
					found := false
					for _, notice := range notices.History() {
						if notice.Failure && strings.Contains(notice.Text, "Quick reply to ") &&
							strings.Contains(notice.Text, "reply rejected") && strings.Contains(notice.Text, "Quick response") {
							found = true
						}
					}
					if !found {
						t.Fatalf("refused=%v cardGone=%v occupied=%v: the refusal must be reported with the unsent text: %#v",
							refused, cardGone, occupied, notices.History())
					}
				}
				if cardGone {
					continue
				}
				next := dashboard.HandleKey(pressKey(tea.KeyEnter))
				if refused {
					again, ok := next.(tui.DashboardActionNotificationReply)
					if !ok {
						t.Fatalf("refused reply stays available to retry: got %#v", next)
					}
					if again.Prompt.Payload.Text != "Quick response" {
						t.Fatalf("retried text = %q", again.Prompt.Payload.Text)
					}
				} else if _, ok := next.(tui.DashboardActionOpen); !ok {
					t.Fatalf("success cleared the quick-reply line: got %#v", next)
				}
			}
		}
	}
}

func TestFailedNativeQuickReplyRestoresComposerWhenReplacedByAnotherNotification(t *testing.T) {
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
			outcome := wiretypes.StartupPromptOutcomeRefused{
				EncodedDraft: reply.Prompt.Payload.EncodeDraft(),
				Reason:       "prompt expired",
			}
			pending.applyOutcomes(reply.SessionID, map[string]wiretypes.StartupPromptOutcome{reply.Prompt.CommandID: outcome}, dashboard, map[string]*chat.ActiveChat{})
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
	pending.enqueue(namedSession{id: "session", name: "Session name"}, prompt, nil, updates, tracker)
	completed := true
	pending.observeMove("session", "historical-move", &completed)
	state := core.NewStateState()
	dashboard := tui.NewDashboardState(core.DefaultConfig(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	dashboard.SeedStandbyPrompt("session", "newer draft")
	if pending.flushHeld(&state, updates, tracker, dashboard, nil) || !updates.IsEmpty() {
		t.Fatal("a historical Move must not release the new prompt")
	}
	if blockers := tracker.Blockers(); len(blockers) != 1 {
		t.Fatalf("local admission remains tracked for bounded quit: %v", blockers)
	}
	pending.finishMove("session", nil)
	if !pending.flushHeld(&state, updates, tracker, dashboard, nil) {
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
	pending.enqueue(namedSession{id: "session", name: "Session name"}, prompt, nil, updates, tracker)
	pending.withdraw(namedSession{id: "session", name: "Session name"}, prompt, dashboard, nil, updates, tracker)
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
// check, without end, so each failed check is logged once, by the dashboard
// that keeps the session's previous failure: at WARN when it differs from
// the check before it in that session, and at DEBUG when it repeats it. A
// success makes the next failure warn again. A cancellation, a refusal and a
// daemon handoff are levelled as logJobFailure levels any read: a handoff,
// which is expected, never above DEBUG.
func TestAFailedStartupPromptOutcomeCheckWarnsOnlyWhenItsFailureChanges(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_OUTCOME_CHECK_CHILD") {
		return
	}
	var output bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(original)
	updates := async.NewUnbounded[dashboardIoUpdate]()
	c := dashboardContext{dashboard: actionsPopulatedDashboard(), dashboardIoTx: updates}
	defer c.startupPrompts.release()
	c.startupPrompts.polls = map[string]*outcomePoll{}
	for _, sessionID := range []string{"first", "second"} {
		c.startupPrompts.insertPending(sessionID, "prompt", &trackedPromptWaiting{prompt: chat.StartupPrompt{CommandID: "prompt"}})
		c.startupPrompts.polls[sessionID] = newOutcomePoll()
	}
	// check runs every session's query against the daemon that cannot be
	// reached, as the dashboard's drain does once a query is due, and
	// applies the answers in session order.
	var unreachable error
	check := func() {
		for _, poll := range c.startupPrompts.polls {
			poll.next = time.Time{}
		}
		c.startupPrompts.poll(updates)
		var answers []dashboardIoUpdateStartupPromptOutcomes
		for range 2 {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			update, ok := updates.Recv(ctx)
			cancel()
			if !ok {
				t.Fatalf("an outcome query did not answer: %s", output.String())
			}
			answer := update.(dashboardIoUpdateStartupPromptOutcomes)
			if answer.err == nil || (unreachable != nil && answer.err.Error() != unreachable.Error()) {
				t.Fatalf("an unreachable daemon answered %v, want %v", answer.err, unreachable)
			}
			unreachable = answer.err
			answers = append(answers, answer)
		}
		slices.SortFunc(answers, func(a, b dashboardIoUpdateStartupPromptOutcomes) int {
			return strings.Compare(a.sessionID, b.sessionID)
		})
		for _, answer := range answers {
			c.applyDashboardIoUpdate(answer)
		}
	}
	answer := func(sessionID string, err error) {
		c.applyDashboardIoUpdate(dashboardIoUpdateStartupPromptOutcomes{sessionID: sessionID, err: err})
	}
	handoff := "daemon_handoff"
	restarting := errors.New("daemon restarting")

	check()
	check()
	answer("first", restarting)
	answer("first", unreachable)
	answer("first", unreachable)
	answer("first", nil)
	answer("first", unreachable)
	answer("second", unreachable)
	answer("first", core.OperationCancelled("outcome query cancelled"))
	answer("first", unreachable)
	answer("first", &client.HttpApiError{Status: http.StatusNotFound, Message: "unknown session"})
	answer("first", &client.HttpApiError{Status: http.StatusNotFound, Message: "unknown session"})
	answer("first", &client.HttpApiError{Status: http.StatusServiceUnavailable, Code: &handoff, Message: "the daemon is being replaced"})
	answer("first", &client.HttpApiError{Status: http.StatusServiceUnavailable, Code: &handoff, Message: "the daemon is being replaced"})

	var got []string
	for line := range strings.Lines(output.String()) {
		if !strings.Contains(line, `operation="checking queued prompt outcomes"`) && !strings.Contains(line, "startup prompt outcomes") {
			continue
		}
		_, logged, _ := strings.Cut(line, "level=")
		logged = strings.ReplaceAll(logged, strconv.Quote(unreachable.Error()), "unreachable")
		logged = strings.ReplaceAll(logged, unreachable.Error(), "unreachable")
		got = append(got, strings.TrimSpace(logged))
	}
	const (
		failed = `WARN msg="dashboard background operation failed" session_id=%s operation="checking queued prompt outcomes" error=%s`
		again  = `DEBUG msg="dashboard background operation failed again; retrying" session_id=%s operation="checking queued prompt outcomes" error=%s`
	)
	want := []string{
		fmt.Sprintf(failed, "first", "unreachable"),
		fmt.Sprintf(failed, "second", "unreachable"),
		fmt.Sprintf(again, "first", "unreachable"),
		fmt.Sprintf(again, "second", "unreachable"),
		fmt.Sprintf(failed, "first", `"daemon restarting"`),
		fmt.Sprintf(failed, "first", "unreachable"),
		fmt.Sprintf(again, "first", "unreachable"),
		fmt.Sprintf(failed, "first", "unreachable"),
		fmt.Sprintf(again, "second", "unreachable"),
		`DEBUG msg="dashboard background operation cancelled" session_id=first operation="checking queued prompt outcomes" error="outcome query cancelled"`,
		fmt.Sprintf(failed, "first", "unreachable"),
		fmt.Sprintf(failed, "first", `"HTTP 404 Not Found: unknown session"`),
		fmt.Sprintf(again, "first", `"HTTP 404 Not Found: unknown session"`),
		`DEBUG msg="dashboard operation was refused during a daemon handoff" session_id=first operation="checking queued prompt outcomes" error="HTTP 503 Service Unavailable: the daemon is being replaced"`,
		`DEBUG msg="dashboard operation was refused during a daemon handoff" session_id=first operation="checking queued prompt outcomes" error="HTTP 503 Service Unavailable: the daemon is being replaced"`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("logged\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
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
	named := namedSession{id: "session", name: "Session name"}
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
		pending.applyOutcomes("session", map[string]wiretypes.StartupPromptOutcome{
			"refused": wiretypes.StartupPromptOutcomeRefused{EncodedDraft: payload.EncodeDraft(), Reason: "not taken"},
		}, dashboard, nil)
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
		pending.retainUnconfirmed(dashboard, nil)
		for _, recalled := range []chat.StartupPrompt{prompt("refused", nil), prompt("held", &move)} {
			pending.withdraw(named, recalled, dashboard, nil, updates, tracker)
			if received, sent, _ := updates.TryRecv(); sent || !promptSettled(pending, "session", recalled.CommandID) {
				t.Fatalf("the recalled prompt %q must settle here, got %#v", recalled.CommandID, received)
			}
		}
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
		ids := keptReceipts(standbyDraft(t, dashboard, "session"))
		if !slices.Equal(ids, []string{"refused", "waiting"}) {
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
		pending.insertPending("session", "both", waitingPrompt(chat.StartupPrompt{CommandID: "both", Payload: bothPayload}, nil, false, 2))
		pending.settle("session", "refused")
		pending.applyOutcomes("session", map[string]wiretypes.StartupPromptOutcome{
			"both": wiretypes.StartupPromptOutcomeRefused{EncodedDraft: both, Reason: "not taken"},
		}, dashboard, nil)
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
