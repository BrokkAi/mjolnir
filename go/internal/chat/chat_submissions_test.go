// Tests of mj-chat/src/chat/submissions.rs.

package chat

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func submit(chat *ChatState, id string, text string) {
	sender, _ := newChatRemoteOperationQueue(4)
	queueChatRemoteOperation(
		sender,
		chatRemoteOperationPrompt{
			CommandID: id,
			Text:      text,
			Images:    []PromptImage{},
		},
		chat,
	)
}

// submissionResult is Rust's result(chat, id, Result<u64, String>): err nil
// for Ok(ordinal).
func submissionResult(chat *ChatState, id string, ordinal uint64, err error) {
	applyChatRemoteResult(
		chat,
		chatRemoteResultPrompt{
			CommandID: id,
			Text:      "hello",
			Images:    []PromptImage{},
			Ordinal:   ordinal,
			Err:       err,
		},
	)
}

// submissionQueued is a session whose queue holds command id.
func submissionQueued(id string) *core.MaterializedSession {
	session := core.MaterializedSessionEmpty("test")
	acceptedOrdinal := uint64(1)
	session.QueuedPrompts = append(session.QueuedPrompts, core.MaterializedQueuedPrompt{
		CommandID:       id,
		Kind:            core.QueuedCommandKindPrompt{},
		Content:         []any{map[string]any{"type": "text", "text": "hello"}},
		QueuedAtMs:      1,
		AcceptedOrdinal: &acceptedOrdinal,
	})
	return &session
}

// submissionsTestImage is the 2x2 PNG of chat/tests.rs's test_image.
func submissionsTestImage(t *testing.T) ClipboardImage {
	t.Helper()
	picture := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	picture.Set(0, 0, color.NRGBA{R: 255, A: 255})
	picture.Set(1, 0, color.NRGBA{G: 255, A: 255})
	picture.Set(0, 1, color.NRGBA{B: 255, A: 255})
	picture.Set(1, 1, color.NRGBA{R: 255, G: 255, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, picture); err != nil {
		t.Fatal(err)
	}
	result, err := ClipboardImageFromPNGBase64(base64.StdEncoding.EncodeToString(encoded.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func newSubmissionChat() *ChatState {
	worker := snapshot()
	return NewChatState(&worker, nil)
}

func submissionScreen(chat *ChatState) string {
	return strings.Join(transcriptText(chat, 100), "\n")
}

func TestARefusedLocalResendPreservesTheUnconfirmedReceipt(t *testing.T) {
	chat := newSubmissionChat()
	sender, _ := newChatRemoteOperationQueue(1)
	queueChatRemoteOperation(
		sender,
		chatRemoteOperationPrompt{
			CommandID: "original",
			Text:      "hello",
			Images:    []PromptImage{},
		},
		chat,
	)
	chat.unconfirmSubmission("original", "connection reset")
	chat.setInput("next draft")
	retry := chat.resendSubmission("original")
	if retry == nil {
		t.Fatal("the unconfirmed receipt is resendable")
	}
	queueChatRemoteOperation(sender, retry, chat)
	if id, ok := chat.recoverableSubmissionID(); !ok || id != "original" {
		t.Fatalf("recoverable submission = %q, %v", id, ok)
	}
	if len(chat.pendingSubmissions) != 1 {
		t.Fatalf("pending submissions = %d", len(chat.pendingSubmissions))
	}
	if chat.input != "next draft" {
		t.Fatalf("input = %q", chat.input)
	}
}

// Hard-won: #1514: failed legacy receipt installation must remain retryable.
func TestFailedReceiptPreparationPreservesBytesIdentityAndVisibleDraft(t *testing.T) {
	chat := newSubmissionChat()
	payload := PromptPayloadWithImage("old receipt", submissionsTestImage(t))
	chat.beginSubmission(
		"original",
		SubmissionKindPrompt,
		payload,
		pendingSending,
	)
	chat.unconfirmSubmission("original", "connection reset")
	chat.setInput("new draft")
	if !chat.prepareReceiptRetry("original", "receipt-failure") {
		t.Fatal("the receipt retry is prepared")
	}
	if !strings.Contains(submissionScreen(chat), "preparing images") {
		t.Fatal("the receipt says its images are being prepared")
	}
	if strings.Contains(chat.encodedDraft(), "preparing images") {
		t.Fatal("the saved draft does not carry the preparing status")
	}
	chat.applyComposerUpdate(composerIoUpdateReceiptPrepared{
		commandID: "original",
		err:       errors.New("install refused"),
	})
	if chat.input != "new draft" {
		t.Fatalf("input = %q", chat.input)
	}
	if !reflect.DeepEqual(chat.pendingSubmissions[0].payload, payload) {
		t.Fatalf("payload = %#v", chat.pendingSubmissions[0].payload)
	}
	if status := chat.pendingSubmissions[0].status.text(); !strings.Contains(status, "install refused") {
		t.Fatalf("status = %q", status)
	}
	if len(chat.composerRuntime.preparedReceiptRetries) != 0 {
		t.Fatalf("prepared retries = %v", chat.composerRuntime.preparedReceiptRetries)
	}
	saved := chat.encodedDraft()
	reopened := newSubmissionChat()
	reopened.restoreDraft(saved)
	if id, ok := reopened.recoverableSubmissionID(); !ok || id != "original" {
		t.Fatalf("recoverable submission = %q, %v", id, ok)
	}
	if !reflect.DeepEqual(reopened.pendingSubmissions[0].payload, payload) {
		t.Fatalf("payload = %#v", reopened.pendingSubmissions[0].payload)
	}
	if !reopened.prepareReceiptRetry("original", "receipt-failure") {
		t.Fatal("the reopened receipt retry is prepared")
	}
}

func TestSubmissionIsVisibleBeforeAnyRemoteReplyAndKeepsTheNewDraft(t *testing.T) {
	chat := newSubmissionChat()
	submit(chat, "one", "hello")
	chat.setInput("next draft")
	screen := submissionScreen(chat)
	if !strings.Contains(screen, "hello") {
		t.Fatal(screen)
	}
	if !strings.Contains(screen, "Sending") {
		t.Fatal(screen)
	}
	submissionResult(chat, "one", 42, nil)
	screen = submissionScreen(chat)
	if !strings.Contains(screen, "hello") || !strings.Contains(screen, "Queued") {
		t.Fatal(screen)
	}
	if chat.input != "next draft" {
		t.Fatalf("input = %q", chat.input)
	}
	if notice, ok := chat.Notice(); ok {
		t.Fatalf("notice = %q", notice)
	}
	chat.ApplyMaterialized(submissionQueued("one"), nil, nil)
	if count := len(chat.submissionEntries()); count != 0 {
		t.Fatalf("submission entries = %d", count)
	}
	if len(chat.queuedPrompts) != 1 {
		t.Fatalf("queued prompts = %d", len(chat.queuedPrompts))
	}
}

func TestProjectionBeforeReplyPreventsALateErrorRestoringASentPrompt(t *testing.T) {
	chat := newSubmissionChat()
	submit(chat, "one", "hello")
	chat.ApplyMaterialized(submissionQueued("one"), nil, nil)
	chat.setInput("new draft")
	submissionResult(chat, "one", 0, errors.New("lost reply"))
	if chat.input != "new draft" {
		t.Fatalf("input = %q", chat.input)
	}
	if len(chat.conversationNotices) != 0 {
		t.Fatalf("notices = %#v", chat.conversationNotices)
	}
	if len(chat.pendingSubmissions) != 0 {
		t.Fatalf("pending = %d", len(chat.pendingSubmissions))
	}
}

func TestIdenticalPromptsReconcileByCommandIdentity(t *testing.T) {
	chat := newSubmissionChat()
	submit(chat, "one", "hello")
	submit(chat, "two", "hello")
	submissionResult(chat, "one", 1, nil)
	chat.ApplyMaterialized(submissionQueued("one"), nil, nil)
	if count := len(chat.submissionEntries()); count != 1 {
		t.Fatalf("submission entries = %d", count)
	}
	if chat.pendingSubmissions[0].id != "two" {
		t.Fatalf("pending = %q", chat.pendingSubmissions[0].id)
	}
}

func TestAnUnconfirmedSubmissionSurvivesRebuildAndSavedDraftRestore(t *testing.T) {
	chat := newSubmissionChat()
	submit(chat, "one", "hello")
	chat.unconfirmSubmission("one", "connection lost")
	chat.setInput("new draft")
	empty := core.MaterializedSessionEmpty("test")
	chat.ApplyMaterialized(&empty, nil, nil)
	saved := chat.encodedDraft()
	reopened := newSubmissionChat()
	reopened.restoreDraft(saved)
	if reopened.input != "new draft" {
		t.Fatalf("input = %q", reopened.input)
	}
	screen := submissionScreen(reopened)
	if !strings.Contains(screen, "hello") || !strings.Contains(screen, "Delivery unconfirmed") {
		t.Fatal(screen)
	}
	reopened.ApplyMaterialized(submissionQueued("one"), nil, nil)
	if count := len(reopened.submissionEntries()); count != 0 {
		t.Fatalf("submission entries = %d", count)
	}
}

// I1-12: the words "Delivery unconfirmed" appear once.
// Hard-won: 8bf21ad0: The shipped refusal path repeated the Delivery unconfirmed prefix.
func TestAnUnconfirmedStatusDoesNotRepeatItsPrefix(t *testing.T) {
	chat := newSubmissionChat()
	submit(chat, "one", "hello")
	chat.unconfirmSubmission("one", "delivery unconfirmed: channel closed")
	if status := chat.pendingSubmissions[0].status.text(); status != "Delivery unconfirmed: channel closed" {
		t.Fatalf("status = %q", status)
	}
}

// A saved draft records a pending row's status in English, the words older
// builds wrote and read, whatever language the row was shown in; a draft an
// older build saved restores each unconfirmed reason it recorded.
func TestSavedDraftsRecordPendingStatusesInEnglish(t *testing.T) {
	t.Cleanup(func() { l10n.Configure("") })
	l10n.Configure("fr")
	older := ChatDraftPrefix + `{"text":"","images":[],"pending":[` +
		`{"id":"startup","kind":"Prompt","payload":{"text":"first","images":[]},"status":"Delivery unconfirmed: checking queued prompt",` +
		`"startup_origin":{"inherited_draft":null,"move_operation_id":null},"represented":false,"finished":true,"recorded_at_ms":1,"submitted_after":0},` +
		`{"id":"images","kind":"Prompt","payload":{"text":"second","images":[]},"status":"Delivery unconfirmed: image preparation failed: install refused",` +
		`"represented":false,"finished":true,"recorded_at_ms":2,"submitted_after":0},` +
		`{"id":"lost","kind":"Prompt","payload":{"text":"third","images":[]},"status":"Delivery unconfirmed: channel closed",` +
		`"represented":false,"finished":true,"recorded_at_ms":3},` +
		`{"id":"unsent","kind":"Prompt","payload":{"text":"fourth","images":[]},"status":"Not sent: the move ended",` +
		`"represented":false,"finished":true,"recorded_at_ms":3,"submitted_after":0},` +
		`{"id":"sending","kind":"Shell","payload":{"text":"pwd","images":[]},"status":"Sending…",` +
		`"represented":false,"finished":false,"recorded_at_ms":4,"submitted_after":0}]}`
	chat := newSubmissionChat()
	chat.restoreDraft(older)
	screen := submissionScreen(chat)
	for _, shown := range []string{
		"Envoi non confirmé : vérification du prompt en file d'attente",
		"Envoi non confirmé : échec de la préparation des images : install refused",
		"Envoi non confirmé : channel closed",
		"Le prompt n'a pas été envoyé : the move ended",
	} {
		if !strings.Contains(screen, shown) {
			t.Fatalf("the restored rows lack %q:\n%s", shown, screen)
		}
	}
	saved := chat.encodedDraft()
	for _, stored := range []string{
		`"status":"Delivery unconfirmed: checking queued prompt"`,
		`"status":"Delivery unconfirmed: image preparation failed: install refused"`,
		`"status":"Delivery unconfirmed: channel closed"`,
		`"status":"Not sent: the move ended"`,
		`"status":"Delivery unconfirmed"`,
	} {
		if !strings.Contains(saved, stored) {
			t.Fatalf("the saved draft lacks %s:\n%s", stored, saved)
		}
	}
	if strings.Contains(saved, "Envoi") || strings.Contains(saved, "envoyé") {
		t.Fatalf("the saved draft holds shown text:\n%s", saved)
	}
}

// clearedThenAnswered is the divider the projection draws when the relay
// clears the context for command id, followed by one later turn.
func clearedThenAnswered(id string) *core.MaterializedSession {
	session := core.MaterializedSessionEmpty("test")
	session.Transcript = append(session.Transcript, &core.TranscriptItem{
		StableID:        core.ContextBoundaryPrefix + id,
		Position:        2,
		CreatedAtMs:     2,
		LastChangedAtMs: 2,
		Body: core.TranscriptBodySystem{
			Text: "Context cleared — a new conversation starts here.",
		},
	})
	session.Transcript = append(session.Transcript, agentMessageItem("agent:3", 3, "NONE"))
	return &session
}

// R4-4: an accepted `/clear` left "You · /clear · Queued" pinned below every
// later turn, and after resume the saved row read "Delivery unconfirmed". A
// clear has no user message to reconcile with; the relay's own "Clearing
// context…" line and divider are its record.
// Hard-won: 1c0dc652: Accepted /clear rows stayed pinned and returned as unconfirmed after resume.
func TestAnAcceptedClearLeavesNoPendingRowOrSavedSubmission(t *testing.T) {
	// The relay's acceptance arrives before the divider.
	chat := newSubmissionChat()
	submit(chat, "clear", "/clear")
	submissionResult(chat, "clear", 7, nil)
	chat.ApplyMaterialized(clearedThenAnswered("clear"), nil, nil)
	if screen := submissionScreen(chat); strings.Contains(screen, "Queued") {
		t.Fatal(screen)
	}
	if len(chat.pendingSubmissions) != 0 {
		t.Fatalf("pending = %d", len(chat.pendingSubmissions))
	}
	if draft := chat.encodedDraft(); strings.Contains(draft, "/clear") {
		t.Fatal(draft)
	}

	// The divider arrives before the acceptance.
	chat = newSubmissionChat()
	submit(chat, "clear", "/clear")
	chat.ApplyMaterialized(clearedThenAnswered("clear"), nil, nil)
	submissionResult(chat, "clear", 7, nil)
	if len(chat.pendingSubmissions) != 0 {
		t.Fatalf("pending = %d", len(chat.pendingSubmissions))
	}

	// A draft an older build saved with the row still pending is not
	// replayed once the divider shows the clear ran.
	chat = newSubmissionChat()
	submit(chat, "clear", "/clear")
	chat.unconfirmSubmission("clear", "connection lost")
	saved := chat.encodedDraft()
	reopened := newSubmissionChat()
	reopened.restoreDraft(saved)
	reopened.ApplyMaterialized(clearedThenAnswered("clear"), nil, nil)
	if screen := submissionScreen(reopened); strings.Contains(screen, "Delivery unconfirmed") {
		t.Fatal(screen)
	}
	if len(reopened.pendingSubmissions) != 0 {
		t.Fatalf("pending = %d", len(reopened.pendingSubmissions))
	}
}

// I1-12: a refused `/clear` becomes a dated notice, leaves nothing pinned
// below later turns or saved with the draft, and keeps the command in the
// composer for a retry.
// Hard-won: 8bf21ad0: A refused /clear was mislabeled unconfirmed and persisted as a pending row.
func TestARefusedSlashCommandIsANoticeNotAPinnedRow(t *testing.T) {
	chat := newSubmissionChat()
	submit(chat, "clear", "/clear")
	applyChatRemoteResult(
		chat,
		chatRemoteResultPrompt{
			CommandID: "clear",
			Text:      "/clear",
			Images:    []PromptImage{},
			Err:       errors.New("/clear requires an idle session"),
		},
	)
	if len(chat.pendingSubmissions) != 0 {
		t.Fatalf("pending = %d", len(chat.pendingSubmissions))
	}
	if chat.input != "/clear" {
		t.Fatalf("input = %q", chat.input)
	}
	if count := len(chat.conversationNotices); count == 0 ||
		chat.conversationNotices[count-1].Text != "/clear was not run: /clear requires an idle session" {
		t.Fatalf("notices = %#v", chat.conversationNotices)
	}
	if strings.Contains(chat.encodedDraft(), "requires an idle session") {
		t.Fatal(chat.encodedDraft())
	}
}

func TestRefusedShellKeepsContentInTheConversationAndRestoresThePrefix(t *testing.T) {
	chat := newSubmissionChat()
	chat.beginSubmission(
		"shell",
		SubmissionKindShell,
		PromptPayloadText("pwd"),
		pendingSending,
	)
	applyChatRemoteResult(
		chat,
		chatRemoteResultRunShell{
			CommandID: "shell",
			Command:   "pwd",
			Err:       errors.New("refused"),
		},
	)
	if chat.input != "!pwd" {
		t.Fatalf("input = %q", chat.input)
	}
	screen := submissionScreen(chat)
	if !strings.Contains(screen, "Shell command was not sent") || !strings.Contains(screen, "pwd") {
		t.Fatal(screen)
	}
	if len(chat.submissionEntries()) != 0 {
		t.Fatalf("submission entries = %d", len(chat.submissionEntries()))
	}
}

func TestWorkerFailureRetiresSendingWithoutLosingThePayload(t *testing.T) {
	chat := newSubmissionChat()
	submit(chat, "one", "hello")
	applyChatRemoteResult(
		chat,
		chatRemoteResultWorkerFailed{Error: "worker stopped"},
	)
	screen := submissionScreen(chat)
	if !strings.Contains(screen, "hello") || !strings.Contains(screen, "Delivery unconfirmed") {
		t.Fatal(screen)
	}
	if strings.Contains(screen, "Sending") {
		t.Fatal(screen)
	}
	if strings.Contains(screen, "was not sent") {
		t.Fatal(screen)
	}
}

func TestAnImageOnlyPendingSubmissionKeepsItsMarkerAndImageOnRefusal(t *testing.T) {
	chat := newSubmissionChat()
	image := ClipboardImage{
		DataBase64: "image-data",
		MimeType:   "image/png",
	}
	payload := PromptPayloadWithImage("", image)
	chat.beginSubmission(
		"image",
		SubmissionKindPrompt,
		payload,
		pendingSending,
	)
	if screen := submissionScreen(chat); !strings.Contains(screen, "[image 1]") {
		t.Fatal(screen)
	}
	applyChatRemoteResult(
		chat,
		chatRemoteResultPrompt{
			CommandID: "image",
			Text:      payload.Text,
			Images:    payload.Images,
			Err:       errors.New("refused"),
		},
	)
	if draft := chat.draftPayload(); !reflect.DeepEqual(draft, payload) {
		t.Fatalf("draft = %#v, want %#v", draft, payload)
	}
}

func TestStartupRetryReceiptPreservesDismissPriorityItem(t *testing.T) {
	chat := newSubmissionChat()
	item := "reply:test:message:with:colons"
	chat.RetainStartupReceipt(StartupPrompt{
		CommandID:           "quick-reply",
		Payload:             PromptPayloadText("follow up"),
		DismissPriorityItem: &item,
	}, nil)
	retries := chat.StartupRetryPrompts()
	if len(retries) != 1 || retries[0].Prompt.DismissPriorityItem == nil || *retries[0].Prompt.DismissPriorityItem != item {
		t.Fatalf("retained retry = %#v", retries)
	}
	encoded, err := json.Marshal(chat.pendingSubmissions[0].startupOrigin)
	if err != nil {
		t.Fatal(err)
	}
	var restored StartupRetryOrigin
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.dismissPriorityItem == nil || *restored.dismissPriorityItem != item {
		t.Fatalf("restored dismissal subject = %#v", restored.dismissPriorityItem)
	}
	ordinary, err := json.Marshal(StartupRetryOrigin{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ordinary), `"dismiss_priority_item"`) {
		t.Fatalf("ordinary retry gained a dismissal field: %s", ordinary)
	}
}

// promptWithImages is a prompt whose text holds count images.
func promptWithImages(t *testing.T, text string, count int) PromptPayload {
	t.Helper()
	composer := newSubmissionChat()
	composer.setInput(text)
	picture := PromptPayloadWithImage("", submissionsTestImage(t))
	for range count {
		composer.replaceInputRange(ByteRange{Start: len(composer.input), End: len(composer.input)}, &picture)
	}
	return composer.draftPayload()
}

// A refused prompt used to join the draft whatever it held. A draft over the
// limit cannot be read again, so reopening the session lost every attachment.
func TestARefusedPromptThatDoesNotFitTheDraftStaysAsAReceipt(t *testing.T) {
	refused := promptWithImages(t, "refused ", 6)
	operation := chatRemoteOperationPrompt{CommandID: "original", Text: refused.Text, Images: refused.Images}
	result := chatRemoteResultPrompt{CommandID: "original", Text: refused.Text, Images: refused.Images, Err: errors.New("not now")}
	for name, refuse := range map[string]func(chat *ChatState, draft PromptPayload){
		"first send": func(chat *ChatState, draft PromptPayload) {
			sender, _ := newChatRemoteOperationQueue(4)
			queueChatRemoteOperation(sender, operation, chat)
			chat.setInputPayload(draft)
			applyChatRemoteResult(chat, result)
		},
		"resend": func(chat *ChatState, draft PromptPayload) {
			sender, _ := newChatRemoteOperationQueue(4)
			queueChatRemoteOperation(sender, operation, chat)
			chat.unconfirmSubmission("original", "connection reset")
			chat.setInputPayload(draft)
			queueChatRemoteOperation(sender, chat.resendSubmission("original"), chat)
			applyChatRemoteResult(chat, result)
		},
		"full command queue": func(chat *ChatState, draft PromptPayload) {
			sender, _ := newChatRemoteOperationQueue(1)
			queueChatRemoteOperation(sender, chatRemoteOperationSync{}, chat)
			chat.setInputPayload(draft)
			queueChatRemoteOperation(sender, operation, chat)
		},
	} {
		t.Run(name, func(t *testing.T) {
			draft := promptWithImages(t, "typed since ", 6)
			chat := newSubmissionChat()
			refuse(chat, draft)
			reopened := newSubmissionChat()
			reopened.restoreDraft(chat.encodedDraft())
			for when, view := range map[string]*ChatState{"refused": chat, "reopened": reopened} {
				if kept := view.draftPayload(); !reflect.DeepEqual(kept, draft) {
					t.Fatalf("%s: the draft holds %d images and reads %q", when, len(kept.Images), kept.Text)
				}
				if screen := submissionScreen(view); !strings.Contains(screen, "Prompt was not sent: ") {
					t.Fatalf("%s: no receipt:\n%s", when, screen)
				}
				again, ok := view.resendSubmission("original").(chatRemoteOperationPrompt)
				if !ok || again.Text != refused.Text || len(again.Images) != len(refused.Images) {
					t.Fatalf("%s: resend = %#v", when, again)
				}
			}

			fits := newSubmissionChat()
			refuse(fits, promptWithImages(t, "typed since ", core.MaxImages-6))
			if len(fits.inputImages) != core.MaxImages || len(fits.pendingSubmissions) != 0 {
				t.Fatalf("a prompt that fits left %d images and %d receipts", len(fits.inputImages), len(fits.pendingSubmissions))
			}
		})
	}
}

// Resending a refused prompt to recover it for editing could send it.
func TestEditRefusedPromptAfterMakingRoom(t *testing.T) {
	refused := promptWithImages(t, "refused ", 6)
	chat := newSubmissionChat()
	chat.setInputPayload(promptWithImages(t, "newer ", 6))
	chat.refusePrompt("original", refused, "not now")
	reopened := newSubmissionChat()
	reopened.restoreDraft(chat.encodedDraft())
	edit := tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl | tea.ModAlt}
	if screen := submissionScreen(reopened); !strings.Contains(screen, "Ctrl-Alt-E edit") {
		t.Fatal(screen)
	}
	before := reopened.encodedDraft()
	reopened.HandleKey(edit)
	if reopened.encodedDraft() != before {
		t.Fatal("editing without room changed the draft or receipt")
	}
	requireNotice(t, reopened, "A prompt can contain at most 10 images")

	reopened.HandleKey(ctrl('u'))
	if action := reopened.HandleKey(edit); action != (ChatActionNone{}) {
		t.Fatalf("editing requested %T", action)
	}
	if got := reopened.draftPayload(); !got.Equal(&refused) || len(reopened.pendingSubmissions) != 0 {
		t.Fatalf("after making room and pressing Ctrl-Alt-E, draft = %q with %d images, %d receipts remain:\n%s", got.Text, len(got.Images), len(reopened.pendingSubmissions), submissionScreen(reopened))
	}
}

// Editing a receipt creates a new command on the next submit. A lost reply
// must never make that possible, even with a refusal just behind it.
func TestEditOnlyTargetsTheDisplayedRefusal(t *testing.T) {
	chat := newSubmissionChat()
	chat.RetainUnsentPrompt(StartupPrompt{CommandID: "first", Payload: PromptPayloadText("first")}, "not now")
	submit(chat, "uncertain", "maybe sent")
	chat.unconfirmSubmission("uncertain", "connection lost")
	chat.setInput("newer")
	edit := tea.KeyPressMsg{Code: 'e', Mod: tea.ModCtrl | tea.ModAlt}
	before := chat.encodedDraft()
	chat.HandleKey(edit)
	if chat.encodedDraft() != before || strings.Contains(submissionScreen(chat), "Ctrl-Alt-E") {
		t.Fatal(submissionScreen(chat))
	}
	chat.dismissSubmission("uncertain")
	chat.HandleKey(edit)
	if chat.input != "first\n\nnewer" || len(chat.pendingSubmissions) != 0 {
		t.Fatalf("draft = %q, receipts = %d", chat.input, len(chat.pendingSubmissions))
	}
}

// A queued preview is this composer's own row. It used to mark the receipt as
// shown by the session, and the next pass over the receipts dropped it.
func TestAStartupReceiptIsDroppedOnlyWhenTheSessionShowsItsPrompt(t *testing.T) {
	waiting := StartupPrompt{CommandID: "waiting", Payload: PromptPayloadText("hello")}
	kept := func(t *testing.T, chat *ChatState) {
		t.Helper()
		if retries := chat.StartupRetryPrompts(); len(retries) != 1 || retries[0].Prompt.CommandID != "waiting" {
			t.Fatalf("receipts = %#v", retries)
		}
	}
	chat := newSubmissionChat()
	chat.queuedPrompts = []QueuedPrompt{{id: "waiting", text: "hello", kind: core.QueuedCommandKindPrompt{}}}
	chat.RetainStartupReceipt(waiting, nil)
	if queued := chat.QueuedPromptTexts(); len(queued) != 0 {
		t.Fatalf("the prompt is listed twice: %q", queued)
	}
	chat.RetainUnsentPrompt(StartupPrompt{CommandID: "held", Payload: PromptPayloadText("held")}, "the move ended")
	kept(t, chat)
	empty := core.MaterializedSessionEmpty("test")
	chat.ApplyMaterialized(&empty, nil, nil)
	kept(t, chat)
	chat.ApplyMaterialized(submissionQueued("waiting"), nil, nil)
	if retries := chat.StartupRetryPrompts(); len(retries) != 0 {
		t.Fatalf("the session shows the prompt, but its receipt stayed: %#v", retries)
	}
}

// A startup receipt queues its prompt again when the session is next opened,
// so one for a prompt known not to be sent must not outlive that decision.
func TestAnUnsentReceiptReplacesTheStartupReceipt(t *testing.T) {
	chat := newSubmissionChat()
	prompt := StartupPrompt{CommandID: "refused", Payload: PromptPayloadText("hello")}
	chat.RetainStartupReceipt(prompt, nil)
	chat.RetainUnsentPrompt(prompt, "the move ended")
	reopened := newSubmissionChat()
	reopened.restoreDraft(chat.encodedDraft())
	if retries := reopened.StartupRetryPrompts(); len(retries) != 0 {
		t.Fatalf("opening the session queues the prompt again: %#v", retries)
	}
	if id, ok := reopened.recoverableSubmissionID(); !ok || id != "refused" || len(reopened.pendingSubmissions) != 1 {
		t.Fatalf("recoverable = %q, %v of %d", id, ok, len(reopened.pendingSubmissions))
	}
}

// Killed text can be yanked more than once, which put more images in the
// draft than a saved draft may hold.
func TestYankKeepsTheDraftWithinTheImageLimit(t *testing.T) {
	chat := newSubmissionChat()
	chat.setInputPayload(promptWithImages(t, "", 6))
	chat.killRange(ByteRange{Start: 0, End: len(chat.input)})
	chat.yank()
	once := chat.draftPayload()
	chat.yank()
	if twice := chat.draftPayload(); len(once.Images) != 6 || !reflect.DeepEqual(twice, once) {
		t.Fatalf("yanked %d images, then the draft held %d", len(once.Images), len(twice.Images))
	}
	if notice, ok := chat.Notice(); !ok || !strings.Contains(notice, "at most 10 images") {
		t.Fatalf("notice = %q", notice)
	}
}

func TestChatHidesMailboxWakesFromVisibleQueue(t *testing.T) {
	wakeID := "mailbox-wake-12345678"
	restartWakeID := core.RestartContinuationID(wakeID)
	materialized := core.MaterializedSessionEmpty("test")
	materialized.QueuedPrompts = []core.MaterializedQueuedPrompt{
		{CommandID: wakeID, Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 1},
		{CommandID: "user-prompt-1", Kind: core.QueuedCommandKindPrompt{}, Content: []any{map[string]any{"type": "text", "text": "hello"}}, QueuedAtMs: 2},
		{CommandID: restartWakeID, Kind: core.QueuedCommandKindPrompt{}, Content: []any{}, QueuedAtMs: 3},
	}
	chat := newSubmissionChat()
	chat.ApplyMaterialized(&materialized, nil, nil)
	if len(chat.queuedPrompts) != 1 || chat.queuedPrompts[0].id != "user-prompt-1" || chat.queuedPrompts[0].text != "hello" {
		t.Fatalf("materialized visible queue = %#v", chat.queuedPrompts)
	}

	snapshot := core.WorkerSnapshotSummary("test", core.WorkerPhaseRunning, 1)
	snapshot.QueuedPrompts = []core.QueuedPrompt{
		{ID: wakeID, Kind: core.QueuedCommandKindPrompt{}, Text: ""},
		{ID: "user-prompt-2", Kind: core.QueuedCommandKindPrompt{}, Text: "follow up"},
	}
	fromSnap := NewChatState(&snapshot, nil)
	if len(fromSnap.queuedPrompts) != 1 || fromSnap.queuedPrompts[0].id != "user-prompt-2" {
		t.Fatalf("snapshot visible queue = %#v", fromSnap.queuedPrompts)
	}
	fromSnap.ApplyEvents([]core.SequencedEvent{
		{Seq: 2, Event: core.WorkerEventQueuedPromptAdded{Prompt: core.QueuedPrompt{ID: restartWakeID, Kind: core.QueuedCommandKindPrompt{}}}},
		{Seq: 3, Event: core.WorkerEventQueuedPromptPromoted{Prompt: core.QueuedPrompt{ID: restartWakeID, Kind: core.QueuedCommandKindPrompt{}}}},
	})
	if len(fromSnap.queuedPrompts) != 1 || fromSnap.queuedPrompts[0].id != "user-prompt-2" {
		t.Fatalf("post-event visible queue = %#v", fromSnap.queuedPrompts)
	}
	for _, entry := range fromSnap.entries.All() {
		if entry.Role == core.ChatRoleUser {
			t.Fatalf("wake promotion emitted user entry: %#v", entry)
		}
	}
}
