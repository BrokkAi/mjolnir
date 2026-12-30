// Port of mj-chat/src/chat/input_state.rs.

package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// slashCommandName is the command name when text is shaped like a slash
// command: a slash followed by a word of letters, digits, `-`, `_`, `:` or
// `.`. A path such as `/tmp/log is empty` is not a command.
func slashCommandName(text string) (string, bool) {
	rest, ok := strings.CutPrefix(text, "/")
	if !ok {
		return "", false
	}
	name := rest
	if index := strings.IndexFunc(rest, unicode.IsSpace); index >= 0 {
		name = rest[:index]
	}
	if name == "" {
		return "", false
	}
	for _, character := range name {
		// Rust's char::is_alphanumeric: Alphabetic or Numeric.
		alphanumeric := unicode.IsLetter(character) || unicode.IsNumber(character) ||
			unicode.Is(unicode.Other_Alphabetic, character)
		if !alphanumeric && !strings.ContainsRune("-_:.", character) {
			return "", false
		}
	}
	return name, true
}

// attachmentFallback is what replaces an attachment's marker when its file
// cannot be read.
//
//sumtype:decl
type attachmentFallback interface {
	isAttachmentFallback()
}

// attachmentFallbackFailedMarker keeps the marker, shown as failed: a
// clipboard image has no text.
type attachmentFallbackFailedMarker struct{}

// attachmentFallbackCommand restores the `/attach` command where its marker
// was.
type attachmentFallbackCommand string

// attachmentFallbackText puts back the text that was pasted in its place.
type attachmentFallbackText string

func (attachmentFallbackFailedMarker) isAttachmentFallback() {}
func (attachmentFallbackCommand) isAttachmentFallback()      {}
func (attachmentFallbackText) isAttachmentFallback()         {}

const imagePasteUnsupportedNotice l10n.Text = "This agent does not accept images; only text can be pasted"
const imageCapabilityNotice l10n.Text = "This agent has not advertised image support; paste text or remove image markers before sending"

// clipboardTarget is where a clipboard read lands. Compare two targets with
// clipboardTargetsEqual: == compares an Answer's identity by pointer.
//
//sumtype:decl
type clipboardTarget interface {
	isClipboardTarget()
}

type clipboardTargetComposer struct{}
type clipboardTargetSearch struct{}
type clipboardTargetAnswer struct {
	identity *ElicitationIdentity
}
type clipboardTargetUnavailable struct{}

func (clipboardTargetComposer) isClipboardTarget()    {}
func (clipboardTargetSearch) isClipboardTarget()      {}
func (clipboardTargetAnswer) isClipboardTarget()      {}
func (clipboardTargetUnavailable) isClipboardTarget() {}

// clipboardTargetsEqual is Rust's derived PartialEq: Answer targets compare
// their form identities by value.
func clipboardTargetsEqual(a, b clipboardTarget) bool {
	answerA, aIsAnswer := a.(clipboardTargetAnswer)
	answerB, bIsAnswer := b.(clipboardTargetAnswer)
	if aIsAnswer || bIsAnswer {
		if !aIsAnswer || !bIsAnswer {
			return false
		}
		if answerA.identity == nil || answerB.identity == nil {
			return answerA.identity == nil && answerB.identity == nil
		}
		return reflect.DeepEqual(*answerA.identity, *answerB.identity)
	}
	return a == b
}

// queuedKindIsPrompt is QueuedCommandKind::is_prompt; a queue entry without a
// kind is a prompt.
func queuedKindIsPrompt(kind core.QueuedCommandKind) bool {
	return kind == nil || kind.IsPrompt()
}

func (c *ChatState) ApplyEvents(events []core.SequencedEvent) {
	for index := range events {
		event := &events[index]
		if event.Seq <= c.latestSeq {
			continue
		}
		c.applyEvent(event)
		c.latestSeq = event.Seq
	}
}

func (c *ChatState) resetInteraction() {
	c.promptHistory = nil
	c.historyIndex = nil
	c.historyDraft = ""
	c.historyDraftImages = nil
	c.historyDraftFiles = nil
	c.preferredColumn = nil
	c.historySearch = nil
	c.queuedPrompts = nil
	c.autocomplete = nil
	c.anchor = TranscriptAnchorBottom{}
	c.revealLatestAgentOnDraw = true
	c.revealedAnchor = nil
	c.lastViewportHeight = 0
	c.renderMode = client.TranscriptRenderModeRich
	c.transcriptScrollbar.clear()
	if _, ok := c.feedback.Current(); ok {
		c.feedback.ClearAny()
	}
	c.voiceActive = false
	c.submittingImages = nil
	c.submittingFiles = nil
	c.inputGeneration++
	c.feedback.ClearAny()
}

func (c *ChatState) setInput(input string) {
	c.setInputPayload(PromptPayloadText(input))
}

func (c *ChatState) setInputPayload(payload PromptPayload) {
	c.composerRuntime.submitWhenReady = nil
	clear(c.pendingAttachmentMarkers)
	clear(c.composerRuntime.legacyDraftImages)
	images := append([]PromptImage(nil), payload.Images...)
	nextNumber := uint64(1)
	for index := range images {
		if images[index].Image.isPending() {
			images[index].Image = clipboardImageFailed()
		}
		nextNumber = max(nextNumber, saturatingAddOne(images[index].Number))
	}
	c.nextImageNumber = max(c.nextImageNumber, nextNumber)
	c.input = payload.Text
	c.inputImages = images
	c.inputFiles = append([]PromptFile(nil), payload.Files...)
	for index := range c.inputFiles {
		if c.inputFiles[index].File.IsPending() {
			c.inputFiles[index].File = AttachedFileFailed(c.inputFiles[index].File.Filename)
		}
	}
	c.advanceFileNumber()
	c.inputCursor = len(payload.Text)
	c.inputGeneration++
	c.feedback.ClearAny()
	c.historyIndex = nil
	c.preferredColumn = nil
	c.updateAutocomplete()
}

// splitOnceWhitespace is Rust's `str::split_once(char::is_whitespace)`: the
// text before the first whitespace character and the text after it.
func splitOnceWhitespace(text string) (string, string, bool) {
	index := strings.IndexFunc(text, unicode.IsSpace)
	if index < 0 {
		return text, "", false
	}
	_, size := utf8.DecodeRuneInString(text[index:])
	return text[:index], text[index+size:], true
}

// saturatingAddOne is Rust's `u64::saturating_add(1)`.
func saturatingAddOne(value uint64) uint64 {
	if value == ^uint64(0) {
		return value
	}
	return value + 1
}

func (c *ChatState) clearInput() {
	c.setInput("")
}

// ClearDraft empties the composer's input.
func (c *ChatState) ClearDraft() {
	c.clearInput()
}

// restoreDraft reinstates the input saved when the user last detached,
// leaving the cursor at the end. An empty draft leaves the composer alone.
func (c *ChatState) restoreDraft(draft string) {
	if draft == "" {
		return
	}
	payload, err := PromptPayloadDecodeDraft(draft)
	if err != nil {
		slog.Warn("saved chat draft could not be decoded", "error", err)
		fallback := ""
		if body, ok := strings.CutPrefix(draft, ChatDraftPrefix); ok {
			var value map[string]any
			if json.Unmarshal([]byte(body), &value) == nil {
				if text, ok := value["text"].(string); ok {
					fallback = text
				}
			}
		}
		c.setInput(fallback)
		c.SetNotice(l10n.F("Saved attachment draft was discarded: %v", err))
		return
	}
	interruptedImage := false
	interruptedFile := false
	for _, file := range payload.Files {
		interruptedFile = interruptedFile || file.File.IsPending()
	}
	legacy := map[uint64]ClipboardImage{}
	for _, image := range payload.Images {
		interruptedImage = interruptedImage || image.Image.isPending()
		if image.Image.Reference == nil && !image.Image.isPlaceholder() {
			legacy[image.Number] = image.Image
		}
	}
	c.setInputPayload(payload)
	c.composerRuntime.legacyDraftImages = legacy
	if body, ok := strings.CutPrefix(draft, ChatDraftPrefix); ok {
		var saved SavedChatDraft
		if err := json.Unmarshal([]byte(body), &saved); err != nil {
			c.SetNotice(l10n.F("Could not restore pending prompts: %v", err))
		} else {
			c.restoreSubmissions(saved.pending)
		}
	}
	if interruptedFile {
		c.SetNotice(l10n.T("A file upload was interrupted. Re-attach the file to retry."))
	} else if interruptedImage {
		c.SetNotice(l10n.T("An image upload was interrupted. Re-paste the failed attachment to retry."))
	}
}

func (c *ChatState) handleClipboardContent(content ClipboardContent) {
	if clipboardTargetsEqual(c.clipboardTarget(), clipboardTargetUnavailable{}) && c.elicitation == nil {
		return
	}
	if c.elicitation != nil {
		switch content := content.(type) {
		case ClipboardContentText:
			c.handlePaste(content.Text)
		case ClipboardContentImage:
			c.SetNotice(l10n.T("Image paste is unavailable in a text answer field"))
		}
		return
	}
	if c.historySearch != nil {
		switch content := content.(type) {
		case ClipboardContentText:
			c.handlePaste(content.Text)
		case ClipboardContentImage:
			c.SetNotice(l10n.T("Image paste is unavailable while searching history"))
		}
		return
	}
	switch content := content.(type) {
	case ClipboardContentText:
		c.handlePaste(content.Text)
	case ClipboardContentImage:
		if !c.allowImageAttachment() {
			return
		}
		if len(c.inputImages) >= core.MaxImages {
			c.SetNotice(l10n.F("A prompt can contain at most %d images", core.MaxImages))
			return
		}
		c.inputCursor = insertImage(&c.input, &c.inputImages, &c.inputFiles, c.inputCursor, c.nextImageNumber, content.Image)
		c.nextImageNumber++
		c.inputGeneration++
		c.feedback.ClearAny()
		c.historyIndex = nil
		c.preferredColumn = nil
		c.updateAutocomplete()
	}
}

func (c *ChatState) reserveAttachment(sequence uint64) bool {
	if !c.allowImageAttachment() {
		return false
	}
	if len(c.inputImages) >= core.MaxImages {
		c.SetNotice(l10n.F("A prompt can contain at most %d images", core.MaxImages))
		return false
	}
	number := c.nextImageNumber
	c.inputCursor = insertImage(&c.input, &c.inputImages, &c.inputFiles, c.inputCursor, number, clipboardImagePending())
	c.nextImageNumber = saturatingAddOne(c.nextImageNumber)
	if c.pendingAttachmentMarkers == nil {
		c.pendingAttachmentMarkers = map[uint64]pendingMarker{}
	}
	c.pendingAttachmentMarkers[sequence] = pendingMarker{number: number}
	c.inputGeneration++
	c.feedback.ClearAny()
	return true
}

func (c *ChatState) advanceFileNumber() {
	next := uint64(1)
	for _, file := range c.inputFiles {
		next = max(next, saturatingAddOne(file.Number))
	}
	c.nextFileNumber = max(c.nextFileNumber, next)
}

func (c *ChatState) hasInputAttachments() bool {
	return len(c.inputImages) > 0 || len(c.inputFiles) > 0
}

func (c *ChatState) hasPendingAttachments() bool {
	return slices.ContainsFunc(c.inputImages, func(image PromptImage) bool { return image.Image.isPending() }) ||
		slices.ContainsFunc(c.inputFiles, func(file PromptFile) bool { return file.File.IsPending() })
}

func (c *ChatState) reserveFileAttachment(sequence uint64, path PastedPath) bool {
	if !clipboardTargetsEqual(c.clipboardTarget(), clipboardTargetComposer{}) {
		c.SetNotice(l10n.T("File attachments are unavailable in this input field"))
		return false
	}
	if len(c.inputFiles) >= core.MaxFiles {
		c.SetNotice(l10n.F("A prompt can contain at most %d files", core.MaxFiles))
		return false
	}
	number := c.nextFileNumber
	for slices.ContainsFunc(c.inputFiles, func(file PromptFile) bool { return file.Number == number }) {
		number = max(number+1, 1)
	}
	c.inputCursor = insertFile(&c.input, &c.inputImages, &c.inputFiles, c.inputCursor, number,
		AttachedFilePending(pastedPathDisplayFilename(path)))
	c.nextFileNumber = max(number+1, 1)
	if c.pendingAttachmentMarkers == nil {
		c.pendingAttachmentMarkers = map[uint64]pendingMarker{}
	}
	c.pendingAttachmentMarkers[sequence] = pendingMarker{file: true, number: number}
	c.inputGeneration++
	c.feedback.ClearAny()
	return true
}

// finishAttachment lands an attachment job's result: ready when failure is
// nil.
func (c *ChatState) finishAttachment(sequence uint64, ready readyAttachment, failure *AttachmentFailure, fallback attachmentFallback) {
	marker, ok := c.pendingAttachmentMarkers[sequence]
	if !ok {
		return
	}
	delete(c.pendingAttachmentMarkers, sequence)
	var r ByteRange
	if !marker.file {
		index := slices.IndexFunc(c.inputImages, func(image PromptImage) bool {
			return image.Number == marker.number && image.Image.isPending()
		})
		if index < 0 {
			return
		}
		image := &c.inputImages[index]
		delete(c.composerRuntime.legacyDraftImages, marker.number)
		if failure == nil {
			if readyImage, isImage := ready.(readyAttachmentImage); isImage {
				image.Image = readyImage.image
				c.inputGeneration++
				return
			}
		}
		if _, failed := fallback.(attachmentFallbackFailedMarker); failed {
			image.Image = clipboardImageFailed()
			c.inputGeneration++
			c.feedback.ClearAny()
		}
		r = image.Range
	} else {
		index := slices.IndexFunc(c.inputFiles, func(file PromptFile) bool {
			return file.Number == marker.number && file.File.IsPending()
		})
		if index < 0 {
			return
		}
		file := &c.inputFiles[index]
		r = file.Range
		if failure == nil {
			if readyFile, isFile := ready.(readyAttachmentFile); isFile {
				if file.File.Filename == readyFile.file.Filename {
					file.File = readyFile.file
					c.inputGeneration++
				} else {
					payload := filePayload(marker.number, readyFile.file)
					c.replaceAttachmentMarker(r, &payload, true)
				}
				return
			}
		}
		if _, failed := fallback.(attachmentFallbackFailedMarker); failed {
			file.File = AttachedFileFailed(file.File.Filename)
			c.inputGeneration++
			c.feedback.ClearAny()
		}
	}
	if failure == nil {
		slog.Error("attachment result did not match its marker kind", "marker", marker)
		return
	}
	silent := false
	if _, pasted := fallback.(attachmentFallbackText); pasted && failure.notARegularFile {
		silent = true
	}
	switch fallback := fallback.(type) {
	case attachmentFallbackText:
		payload := PromptPayloadText(string(fallback))
		c.replaceAttachmentMarker(r, &payload, silent)
	case attachmentFallbackCommand:
		payload := PromptPayloadText(string(fallback))
		c.replaceAttachmentMarker(r, &payload, silent)
	case attachmentFallbackFailedMarker:
	}
	if !silent {
		c.SetNotice(l10n.F("Attachment failed: %s", failure.Message()))
	}
}

func (c *ChatState) replaceAttachmentMarker(r ByteRange, payload *PromptPayload, preserveDeferred bool) {
	cursor := c.inputCursor
	deferred := c.composerRuntime.submitWhenReady
	c.composerRuntime.submitWhenReady = nil
	var feedback *Notices
	if preserveDeferred {
		taken := c.feedback
		c.feedback = NewNotices()
		feedback = &taken
	}
	newEnd := r.Start + len(payload.Text)
	c.replaceInputRange(r, payload)
	if feedback != nil {
		c.composerRuntime.submitWhenReady = deferred
		c.feedback = *feedback
	}
	if cursor >= r.End {
		c.inputCursor = newEnd + (cursor - r.End)
	} else {
		c.inputCursor = min(cursor, r.Start)
	}
	c.updateAutocomplete()
}

func (c *ChatState) setPromptImagesSupported(supported bool) {
	if c.promptImagesSupported != supported {
		c.promptImagesSupported = supported
		// Invalidate reads made under the previous capability policy.
		c.inputGeneration++
	}
}

func (c *ChatState) elicitationClipboardTarget() clipboardTarget {
	identity := c.elicitationIdentity()
	if identity == nil {
		return clipboardTargetUnavailable{}
	}
	return clipboardTargetAnswer{identity: identity}
}

func (c *ChatState) clipboardTarget() clipboardTarget {
	switch {
	case c.earlierReaderHasFocus():
		return clipboardTargetUnavailable{}
	case c.elicitation != nil:
		return c.elicitationClipboardTarget()
	case c.turnControlDialogOpen || c.taskDialogOpen || c.configPickerActive():
		return clipboardTargetUnavailable{}
	case c.historySearch != nil:
		return clipboardTargetSearch{}
	}
	return clipboardTargetComposer{}
}

func (c *ChatState) clipboardIsTextOnly() bool {
	return !(c.standby || c.promptImagesSupported) ||
		!clipboardTargetsEqual(c.clipboardTarget(), clipboardTargetComposer{})
}

func (c *ChatState) allowImageAttachment() bool {
	if !(c.standby || c.composerRuntime.acceptingStaged || c.promptImagesSupported) {
		c.SetNotice(imageCapabilityNotice.T())
		return false
	}
	if !clipboardTargetsEqual(c.clipboardTarget(), clipboardTargetComposer{}) {
		c.SetNotice(l10n.T("Image paste is unavailable in this input field"))
		return false
	}
	return true
}

func (c *ChatState) draftPayload() PromptPayload {
	return PromptPayload{
		Text:   c.input,
		Images: append([]PromptImage(nil), c.inputImages...),
		Files:  append([]PromptFile(nil), c.inputFiles...),
	}
}

// InputGeneration is Rust's crate-private `input_generation()`, exported
// because Go cannot give a method the name of the inputGeneration field.
func (c *ChatState) InputGeneration() uint64 {
	return c.inputGeneration
}

// ComposerVersion stands for what one composer holds. It differs once the
// text or attachments may have changed, or another composer has taken over.
type ComposerVersion struct {
	composer   *ChatState
	generation uint64
}

// ComposerVersion is the composer's present version.
func (c *ChatState) ComposerVersion() ComposerVersion {
	return ComposerVersion{composer: c, generation: c.inputGeneration}
}

func (c *ChatState) encodedDraft() string {
	composer := c.draftPayload()
	// Already-durable legacy bytes stay durable until installation succeeds.
	for index := range composer.Images {
		image := &composer.Images[index]
		if !image.Image.isPlaceholder() {
			continue
		}
		if legacy, ok := c.composerRuntime.legacyDraftImages[image.Number]; ok {
			image.Image = legacy
		}
	}
	if len(c.pendingSubmissions) == 0 {
		return composer.EncodeDraft()
	}
	saved := SavedChatDraft{
		composer: composer,
		pending:  append([]PendingSubmission(nil), c.pendingSubmissions...),
	}
	encoded, err := core.SerdeJSON(saved)
	if err != nil {
		panic(fmt.Sprintf("chat draft serialization cannot fail: %v", err))
	}
	return ChatDraftPrefix + string(encoded)
}

func (c *ChatState) editLatestQueuedPrompt() ChatAction {
	if n := len(c.queuedPrompts); n > 0 && c.queuedPrompts[n-1].attachmentsUnsupported {
		c.SetNotice(l10n.T("Queued prompt has unsupported attachments and cannot be edited"))
		return ChatActionNone{}
	}
	n := len(c.queuedPrompts)
	if n == 0 {
		return ChatActionNone{}
	}
	queued := c.queuedPrompts[n-1]
	c.queuedPrompts = c.queuedPrompts[:n-1]
	if c.pendingQueueRemovals == nil {
		c.pendingQueueRemovals = map[string]struct{}{}
	}
	c.pendingQueueRemovals[queued.id] = struct{}{}
	if c.pendingQueueImages == nil {
		c.pendingQueueImages = map[string][]PromptImage{}
	}
	c.pendingQueueImages[queued.id] = append([]PromptImage(nil), queued.images...)
	if c.pendingQueueFiles == nil {
		c.pendingQueueFiles = map[string][]PromptFile{}
	}
	c.pendingQueueFiles[queued.id] = append([]PromptFile(nil), queued.files...)
	c.setInputPayload(PromptPayload{Text: queued.text, Images: queued.images, Files: queued.files})
	if queuedKindIsPrompt(queued.kind) {
		c.SetNotice(l10n.T("Editing the most recently queued prompt"))
	} else {
		c.SetNotice(l10n.T("Editing the most recently queued configuration change"))
	}
	return ChatActionRemoveQueuedPrompt{ID: queued.id, Text: queued.text, Kind: queued.kind}
}

func (c *ChatState) failQueuedPromptRemoval(id string, text string, kind core.QueuedCommandKind) {
	delete(c.pendingQueueRemovals, id)
	images := c.pendingQueueImages[id]
	delete(c.pendingQueueImages, id)
	if images == nil {
		images = []PromptImage{}
	}
	files := c.pendingQueueFiles[id]
	delete(c.pendingQueueFiles, id)
	for _, prompt := range c.queuedPrompts {
		if prompt.id == id {
			return
		}
	}
	c.queuedPrompts = append(c.queuedPrompts, QueuedPrompt{
		id:                     id,
		text:                   text,
		kind:                   kind,
		images:                 images,
		files:                  files,
		attachmentsUnsupported: false,
	})
}

// QueuedPromptTexts is the texts of the queued-prompt previews, oldest
// first.
func (c *ChatState) QueuedPromptTexts() []string {
	texts := make([]string, 0, len(c.queuedPrompts))
	for _, queued := range c.queuedPrompts {
		texts = append(texts, queued.text)
	}
	return texts
}

// RemoveQueuedPromptText removes the oldest queued-prompt preview with this
// text and says whether one was there. Used when a queued prompt could not
// be handed to the daemon and its text goes back into the draft.
func (c *ChatState) RemoveQueuedPromptText(text string) bool {
	for index, queued := range c.queuedPrompts {
		if queued.text == text {
			c.queuedPrompts = append(c.queuedPrompts[:index:index], c.queuedPrompts[index+1:]...)
			return true
		}
	}
	return false
}

func (c *ChatState) submitInput() ChatAction {
	draft := c.input
	command, isCommand := slashCommandName(strings.TrimSpace(draft))
	action := c.submitDraft()
	// A slash command the chat refused leaves nothing for the user to edit:
	// keeping it in the draft only makes the next command append to it
	// ("/model/effort high"). Clear it, keep it in history, and name the
	// command in the notice. /clear keeps its own handling, and a draft
	// holding images or waiting for a session is kept.
	if !isCommand {
		return action
	}
	if _, none := action.(ChatActionNone); !none || command == "clear" || c.standby ||
		c.hasInputAttachments() || c.input != draft {
		return action
	}
	notice, ok := c.Notice()
	if !ok {
		return action
	}
	c.RecordPromptHistory(strings.TrimSpace(draft))
	c.clearInput()
	named := "/" + command
	if strings.Contains(notice, named) {
		c.SetNotice(notice)
	} else {
		c.SetNotice(l10n.F("%s: %s", named, notice))
	}
	return action
}

// workerClosing reports the phases in which the worker accepts no new work.
func (c *ChatState) workerClosing() bool {
	return c.phase == core.WorkerPhaseClosing || c.phase == core.WorkerPhaseClosed
}

func (c *ChatState) submitDraft() ChatAction {
	prompt := strings.TrimSpace(c.input)
	commandInput := prompt
	if c.hasInputAttachments() {
		commandInput = strings.TrimSpace(textWithoutAttachments(c.input, c.inputImages, c.inputFiles))
	}
	parsedCommand, args, parsed := parseLocalCommand(commandInput)
	_, attaching := parsedCommand.(localCommandAttach)
	attaching = parsed && attaching
	stagePrompt := c.standby && !attaching
	if _, preparing := c.composerRuntime.origin.(promptOriginPreparingMove); stagePrompt && preparing {
		c.deferStartupSubmission()
		c.SetNotice(l10n.T("Preparing the move before queueing the prompt…"))
		return ChatActionNone{}
	}
	if stagePrompt && c.composerRuntime.pasteInFlight {
		c.deferStartupSubmission()
		c.SetNotice(l10n.T("Reading clipboard before queueing the prompt…"))
		return ChatActionNone{}
	}
	if stagePrompt && c.hasPendingAttachments() {
		c.deferStartupSubmission()
		if slices.ContainsFunc(c.inputFiles, func(file PromptFile) bool { return file.File.IsPending() }) {
			c.SetNotice(l10n.T("Preparing files before queueing the prompt…"))
		} else {
			c.SetNotice(l10n.T("Preparing images before queueing the prompt…"))
		}
		return ChatActionNone{}
	}
	if !c.standby && !attaching && len(c.inputImages) > 0 && !c.promptImagesSupported {
		c.SetNotice(imageCapabilityNotice.T())
		return ChatActionNone{}
	}
	if prompt == "" && !c.hasInputAttachments() {
		return ChatActionNone{}
	}
	// No session is attached yet. A plain prompt is handed to the host,
	// which asks the daemon to deliver it once the session is live, and stays
	// visible here as a queued preview. Commands need a live session to
	// answer them, so they keep the draft and say so.
	if stagePrompt {
		if slices.ContainsFunc(c.inputFiles, func(file PromptFile) bool { return file.File.IsPlaceholder() }) {
			c.SetNotice(l10n.T("A file attachment failed; remove its marker or attach it again"))
			return ChatActionNone{}
		}
		if prompt == "" || parsed || strings.HasPrefix(commandInput, "!") {
			c.SetNotice(l10n.T("Commands open when the session is live; the draft is kept."))
			return ChatActionNone{}
		}
		for _, image := range c.inputImages {
			if image.Image.isPlaceholder() {
				c.SetNotice(l10n.T("An image attachment failed; remove its marker or attach it again"))
				return ChatActionNone{}
			}
		}
		id, err := client.NewCommandID("standby")
		if err != nil {
			c.SetNotice(l10n.F("Could not identify the prompt: %v", err))
			return ChatActionNone{}
		}
		var origin *string
		if move, ok := c.composerRuntime.origin.(promptOriginMove); ok {
			moveID := string(move)
			origin = &moveID
		}
		if c.composerRuntime.previewOrigins == nil {
			c.composerRuntime.previewOrigins = map[string]*string{}
		}
		c.composerRuntime.previewOrigins[id] = origin
		payload := c.draftPayload().Trimmed()
		c.clearInput()
		images := payload.Images
		if images == nil {
			images = []PromptImage{}
		}
		c.queuedPrompts = append(c.queuedPrompts, QueuedPrompt{
			id:                     id,
			text:                   payload.Text,
			kind:                   core.QueuedCommandKindPrompt{},
			images:                 images,
			files:                  payload.Files,
			attachmentsUnsupported: false,
		})
		return ChatActionPrompt{Text: prompt}
	}
	if _, goal := parsedCommand.(localCommandGoalControl); c.planCommandPending && !(parsed && goal) {
		c.SetNotice(l10n.T("A plan-mode transition is still in progress"))
		return ChatActionNone{}
	}
	if c.hasInputAttachments() &&
		(strings.HasPrefix(commandInput, "!") || (parsed && parsedCommand != localCommand(localCommandAttach{}))) {
		if len(c.inputFiles) == 0 {
			c.SetNotice(l10n.T("Send the image with a message, or delete its marker before using a command"))
		} else {
			c.SetNotice(l10n.T("Send the attachment with a message, or delete its marker before using a command"))
		}
		return ChatActionNone{}
	}
	if command, ok := strings.CutPrefix(prompt, "!"); ok {
		if strings.TrimSpace(command) == "" {
			c.SetNotice(l10n.T("usage: !<bash command>"))
			return ChatActionNone{}
		}
		if c.workerClosing() {
			c.SetNotice(l10n.T("The worker is closing; this shell command was not sent"))
			return ChatActionNone{}
		}
		c.RecordPromptHistory(prompt)
		c.clearInput()
		return ChatActionRunShell{Command: command}
	}
	if parsed {
		return c.submitLocalCommand(parsedCommand, args, prompt, commandInput)
	}
	if name, ok := slashCommandName(commandInput); ok {
		known := false
		for _, choice := range c.commandChoices {
			fields := strings.Fields(choice.name)
			if textASCIIEqualFold(choice.name, name) || (len(fields) > 0 && textASCIIEqualFold(fields[0], name)) {
				known = true
				break
			}
		}
		if !known {
			c.SetNotice(l10n.F("/%s is not a Mjolnir or agent command; it was not sent", name))
			return ChatActionNone{}
		}
	}
	return c.submitPrompt(prompt)
}

// submitLocalCommand runs a slash command the chat handles itself (the
// `match command` arm of Rust's submit_draft).
func (c *ChatState) submitLocalCommand(command localCommand, args string, prompt string, commandInput string) ChatAction {
	switch command := command.(type) {
	case localCommandGoalControl:
		action := core.GoalControlAction(command)
		if !c.goalState.Supports(action) {
			message := l10n.F("/goal %s is not supported by this adapter.", action.AsStr())
			if c.goalState.Supports(core.GoalControlActionClear) {
				message += " " + l10n.T("Use /goal clear to remove the goal.")
			}
			c.SetNotice(message)
			return ChatActionNone{}
		}
		if c.workerClosing() {
			c.SetNotice(l10n.T("The worker is closing; the goal command was not sent"))
			return ChatActionNone{}
		}
		c.RecordPromptHistory(prompt)
		c.clearInput()
		return ChatActionGoalControl{Action: action}
	case localCommandClear:
		if !c.clearContextSupported {
			c.SetNotice(l10n.T("This worker does not support /clear; update the worker or start a new session"))
			return ChatActionNone{}
		}
		if args != "" {
			c.SetNotice(l10n.T("usage: /clear"))
			return ChatActionNone{}
		}
		if c.phase != core.WorkerPhaseIdle || len(c.queuedPrompts) > 0 {
			c.SetNotice(l10n.T("/clear requires an idle session with no queued work"))
			return ChatActionNone{}
		}
		return c.submitPrompt(prompt)
	case localCommandHelp:
		c.clearInput()
		c.showHelp()
		return ChatActionNone{}
	case localCommandDetach:
		// There is no second screen to return to any more, so /detach now
		// means what the word says: leave Hel with the session still running
		// on its target.
		c.clearInput()
		return ChatActionQuitDetach{}
	case localCommandModel, localCommandEffort:
		key := "effort"
		if _, model := command.(localCommandModel); model {
			key = "model"
		}
		if args == "" {
			if c.workerClosing() {
				c.SetNotice(l10n.T("The worker is closing; this configuration change was not sent"))
				return ChatActionNone{}
			}
			if c.openConfigPicker(key) {
				c.clearInput()
			} else {
				c.SetNotice(l10n.F("The agent does not advertise %s values; usage: /%s <value>", key, key))
			}
			return ChatActionNone{}
		}
		if c.workerClosing() {
			c.SetNotice(l10n.T("The worker is closing; this configuration change was not sent"))
			return ChatActionNone{}
		}
		// A harness with no selector for this key cannot apply the change at
		// all. Say so now: sending it would report the relay's acceptance in
		// the footer and leave the harness's refusal to arrive in the
		// transcript seconds later.
		if len(c.advertisedConfigValues(key)) == 0 {
			c.clearInput()
			c.SetNotice(l10n.Current().Reason(core.MissingConfigSelectorRefusal(c.acpSurface.HarnessKind(), key)))
			return ChatActionNone{}
		}
		// A busy agent does not refuse the change: it waits in the command
		// queue and applies when its turn comes.
		c.clearInput()
		return ChatActionSetConfig{Key: key, Value: args}
	case localCommandConfig:
		if c.workerClosing() {
			c.SetNotice(l10n.T("The worker is closing; this configuration change was not sent"))
			return ChatActionNone{}
		}
		args = strings.TrimSpace(args)
		if args == "" {
			if c.openConfigMenu() {
				c.clearInput()
			} else {
				c.SetNotice(l10n.T("The agent offers no configurable session settings"))
			}
			return ChatActionNone{}
		}
		key, value, hasValue := splitOnceWhitespace(args)
		value = strings.TrimSpace(value)
		if !c.configKeyUserSettable(key) {
			c.clearInput()
			c.SetNotice(c.policyConfigNotice())
			return ChatActionNone{}
		}
		values := c.configValues(key)
		if len(values) == 0 {
			c.clearInput()
			c.SetNotice(l10n.F("This agent does not advertise %s; run /config to list its settings", key))
			return ChatActionNone{}
		}
		if !hasValue || value == "" {
			if c.openConfigValueDialog(key) {
				c.clearInput()
			} else {
				c.SetNotice(l10n.F("The agent no longer advertises values for %s", key))
			}
			return ChatActionNone{}
		}
		offered := false
		names := make([]string, 0, len(values))
		for _, choice := range values {
			offered = offered || choice.Value == value
			names = append(names, choice.Value)
		}
		if !offered {
			c.clearInput()
			c.SetNotice(l10n.F("The agent does not offer %s for %s; choices: %s",
				core.RustDebugString(value), key, strings.Join(names, ", ")))
			return ChatActionNone{}
		}
		c.clearInput()
		return ChatActionSetConfig{Key: key, Value: value}
	case localCommandFast:
		if args != "" {
			c.SetNotice(l10n.T("usage: /fast"))
			return ChatActionNone{}
		}
		if !c.supportsFastMode() {
			c.SetNotice(l10n.T("Fast mode is unavailable for the active Codex model"))
			return ChatActionNone{}
		}
		if c.workerClosing() {
			c.SetNotice(l10n.T("The worker is closing; this configuration change was not sent"))
			return ChatActionNone{}
		}
		value := "on"
		if c.fastModeActive() {
			value = "off"
		}
		c.clearInput()
		return ChatActionSetConfig{Key: "fast-mode", Value: value}
	case localCommandPlan:
		if c.acpSurface.ForwardsPlanCommand() {
			return c.submitPromptWithHistory(prompt, prompt)
		}
		var requested bool
		var followup *string
		switch textASCIILower(args) {
		case "":
			requested = !c.planModeActive()
		case "on":
			requested = true
		case "off":
			requested = false
		default:
			requested = true
			owned := args
			followup = &owned
		}
		if c.phase != core.WorkerPhaseIdle {
			c.SetNotice(l10n.T("/plan is only available while the agent is idle"))
			return ChatActionNone{}
		}
		if requested && c.planModeActive() {
			if followup != nil {
				return c.submitPromptWithHistory(*followup, prompt)
			}
			c.RecordPromptHistory(prompt)
			c.clearInput()
			c.SetNotice(l10n.T("Plan mode is already on"))
			return ChatActionNone{}
		}
		if !requested && !c.planModeActive() && textASCIIEqualFold(args, "off") {
			c.RecordPromptHistory(prompt)
			c.clearInput()
			c.SetNotice(l10n.T("Plan mode is already off"))
			return ChatActionNone{}
		}
		control, err := c.planControl(requested)
		if err != nil {
			c.SetNotice(err.Error())
			return ChatActionNone{}
		}
		c.RecordPromptHistory(prompt)
		c.clearInput()
		c.beginPlanModeChange(requested)
		c.planCommandPending = true
		return ChatActionPlanCommand{Original: prompt, Control: control, RequestedActive: requested, Prompt: followup}
	case localCommandReview:
		c.RecordPromptHistory(prompt)
		c.clearInput()
		switch textASCIILower(strings.TrimSpace(args)) {
		case "":
			// Bare `/review` reviews committed work, whether or not
			// automatic review is armed.
			return ChatActionStartTurnReview{}
		case "on", "off":
			// Arming is configuration, not a session gesture: a slash command
			// that edited config.toml would change a machine-wide setting
			// from inside one conversation.
			c.SetNotice(l10n.T("review runs before push when reviewers are set in Settings › Code Review"))
			return ChatActionNone{}
		case "status":
			reason := c.startReviewReason()
			if c.startReview == wiretypes.SessionOfferPlainDirectory && reason != nil {
				c.SetNotice(reason.In(l10n.Current()))
				return ChatActionNone{}
			}
			review := c.ReviewConfig()
			status := ReviewStatusLine(&review, c.hasTurnReview())
			if reason != nil {
				status += FooterSeparator() + reason.In(l10n.Current())
			}
			c.SetNotice(status)
			return ChatActionNone{}
		}
		c.SetNotice(l10n.T("usage: /review [status]"))
		return ChatActionNone{}
	case localCommandAttach:
		if args == "" {
			c.SetNotice(l10n.T("usage: /attach <path>"))
			return ChatActionNone{}
		}
		if c.workerClosing() {
			c.SetNotice(l10n.T("The worker is closing; this attachment was not processed"))
			return ChatActionNone{}
		}
		path := pathArgument(args)
		if c.pathUsesImageMode(path) {
			if len(c.inputImages) >= core.MaxImages {
				c.SetNotice(l10n.F("A prompt can contain at most %d images", core.MaxImages))
				return ChatActionNone{}
			}
		} else if len(c.inputFiles) >= core.MaxFiles {
			c.SetNotice(l10n.F("A prompt can contain at most %d files", core.MaxFiles))
			return ChatActionNone{}
		}
		attachCommand := commandInput
		c.RecordPromptHistory(attachCommand)
		if !c.hasInputAttachments() {
			c.clearInput()
		} else {
			slashStart := -1
			for _, r := range untrackedRanges(c.input, c.inputImages, c.inputFiles) {
				if offset := strings.IndexFunc(c.input[r.Start:r.End], func(character rune) bool {
					return !unicode.IsSpace(character)
				}); offset >= 0 {
					slashStart = r.Start + offset
					break
				}
			}
			if slashStart >= 0 {
				ranges := untrackedRanges(c.input, c.inputImages, c.inputFiles)
				for index := len(ranges) - 1; index >= 0; index-- {
					r := ranges[index]
					start := max(r.Start, slashStart)
					if start < r.End {
						empty := PromptPayloadText("")
						c.replaceInputRange(ByteRange{Start: start, End: r.End}, &empty)
					}
				}
			}
		}
		return ChatActionAttach{Path: path, Command: attachCommand}
	case localCommandImplement:
		if _, err := c.planControl(false); err != nil {
			c.SetNotice(err.Error())
			return ChatActionNone{}
		}
		instruction := args
		if args == "" {
			instruction = "Implement the approved plan."
		}
		if !c.planModeActive() {
			return c.submitPromptWithHistory(instruction, prompt)
		}
		if c.phase != core.WorkerPhaseIdle {
			c.SetNotice(l10n.T("/implement is only available while the agent is idle"))
			return ChatActionNone{}
		}
		control, err := c.planControl(false)
		if err != nil {
			c.SetNotice(err.Error())
			return ChatActionNone{}
		}
		c.RecordPromptHistory(prompt)
		c.clearInput()
		c.beginPlanModeChange(false)
		c.planCommandPending = true
		return ChatActionPlanCommand{Original: prompt, Control: control, RequestedActive: false, Prompt: &instruction}
	}
	panic(errors.New("unhandled local command"))
}

func (c *ChatState) submitPrompt(prompt string) ChatAction {
	return c.submitPromptWithHistory(prompt, prompt)
}

func (c *ChatState) submitPromptWithHistory(prompt string, history string) ChatAction {
	if c.workerClosing() {
		c.SetNotice(l10n.T("The worker is closing; this prompt was not sent"))
		return ChatActionNone{}
	}
	if history != "" {
		c.RecordPromptHistory(history)
	}
	payload := PromptPayloadText(prompt)
	if c.hasInputAttachments() {
		payload = c.draftPayload().Trimmed()
	}
	for _, image := range payload.Images {
		if image.Image.isPlaceholder() {
			c.SetNotice(l10n.T("Remove failed images or wait for attachments to finish"))
			return ChatActionNone{}
		}
	}
	for _, file := range payload.Files {
		if file.File.IsPlaceholder() {
			c.SetNotice(l10n.T("Remove failed files or wait for attachments to finish"))
			return ChatActionNone{}
		}
	}
	c.submittingImages = payload.Images
	c.submittingFiles = payload.Files
	c.clearInput()
	return ChatActionPrompt{Text: payload.Text}
}
