// Port of mj-chat/src/chat.rs.

// Minimal full-screen chat for one persistent Hel worker.
//
// The view state lives here; the concerns around it are split into the
// other chat_*.go files: input edits the composer, history recalls earlier
// prompts, autocomplete parses and completes slash commands, transcript
// projects and draws the conversation, remote runs the relay operations a key
// press asks for, and active wires a live session to all of them.

package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// PlanControl is mj_core::acp::PlanControl, re-exported by the chat module.
type PlanControl = core.PlanControl

// TurnReviewRequest is turn_review::TurnReviewIntent, re-exported under the
// name hosts use.
type TurnReviewRequest = TurnReviewIntent

const mouseScrollRows = 3

// VoiceControl is the one control of the microphone button's form.
type VoiceControl int

const (
	VoiceControlMicrophone VoiceControl = iota
)

// BackgroundTaskControl is a control owned by the background-task dialog.
// The index is only a frame-local form identity; the task's opaque id is
// what crosses the remote boundary and is retained in pending state.
//
//sumtype:decl
type BackgroundTaskControl interface {
	isBackgroundTaskControl()
}

// BackgroundTaskControlStop is the Stop button on the row at this index.
type BackgroundTaskControlStop int

func (BackgroundTaskControlStop) isBackgroundTaskControl() {}

func voiceForm() Form[VoiceControl] {
	form := NewForm[VoiceControl]()
	form.Declare(VoiceControlMicrophone, ControlKindButton{})
	form.EndFrame(VoiceControlMicrophone)
	return form
}

// ChatDaemonSender is the nonblocking host bridge shared by all Prompt editor
// requests (an unbounded sender).
type ChatDaemonSender = *async.Unbounded[ChatDaemonRequest]

// ReviewStatusLine is what `/review status` reports, on every surface.
//
// It answers the two questions a person actually has: does review run before
// push, and is one being reviewed right now.
func ReviewStatusLine(review *core.ReviewConfig, open bool) string {
	var armed string
	switch review.Trigger() {
	case core.ReviewTriggerPush:
		armed = l10n.T("Review trigger is before push")
	case core.ReviewTriggerOff:
		armed = l10n.T("Automatic review is off; /review reviews commits")
	}
	// The clauses are a list the language joins with its own semicolon.
	if count := len(review.Reviewers); count == 0 {
		armed = l10n.F("%s; no reviewers", armed)
	} else {
		armed = l10n.Count(count, "%s; %d reviewer", "%s; %d reviewers", armed, count)
	}
	if open {
		return l10n.F("%s. A review is open now.", armed)
	}
	return armed
}

// ChatRegions is where a host surface has told the chat to draw itself.
//
// Transcript and Prompt are the *outer* rectangles including each block's
// border. While busy, the transcript's last row holds activity above the
// prompt. Footer is non-nil only when the host wants the chat to own the
// footer row, which it does while the composer has focus. Overlay is the
// rectangle this conversation owns: dialogs and the autocomplete popup are
// centred and clamped inside it rather than inside the bands above.
// TitleControls is how many columns the host draws its own chips into at the
// right of the transcript's title row, which the title must stop short of.
// PaneFocused says the host has given this pane the keyboard and wants the
// transcript's border drawn in the focused style; a host with a single pane
// leaves it clear.
type ChatRegions struct {
	// DrawDecisions reserves a pane above the current input and returns
	// the remaining transcript rectangle.
	DrawDecisions func(*Frame, uv.Rectangle) uv.Rectangle
	Transcript    uv.Rectangle
	Prompt        uv.Rectangle
	Footer        *ChatFooter
	Overlay       uv.Rectangle
	TitleControls int
	// TitleLead is how many columns the host draws its own label into at the
	// left of the transcript's title row. The title starts after them, so the
	// label does not cover the title's first words.
	TitleLead   int
	PaneFocused bool
}

// ChatFooter is the footer area and global hints supplied by the host's
// command registry.
//
// Banner replaces the groups entirely while the host is in the middle of
// something the row has to report instead, such as a pending prefix chord.
type ChatFooter struct {
	NoticeHint string
	Area       uv.Rectangle
	Chords     []string
	// ChordPrefix is the words that lead the chord group — `ctrl+b then `.
	// The renderer puts them on the first chord that fits, so a narrow row
	// never shows chord keys as if they were plain keys.
	ChordPrefix string
	Functions   []string
	Banner      *Line
}

// FooterCommandArea is one visible host footer command: its index through
// the supplied chords then functions, where it was drawn, and the text drawn
// there.
type FooterCommandArea struct {
	Command int
	Area    uv.Rectangle
	Text    string
}

// ChatElicitationDraft is the local form state saved while the dashboard
// attaches another session. The reviewer metadata is part of the identity
// because reviewer answers are delivered to a different harness than
// primary-agent answers.
type ChatElicitationDraft struct {
	form         ElicitationDraft
	reviewer     bool
	reviewerRole *string
}

// MarshalJSON writes the draft as serde writes the Rust struct: form,
// reviewer, reviewer_role (null when absent).
func (d ChatElicitationDraft) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Form         ElicitationDraft `json:"form"`
		Reviewer     bool             `json:"reviewer"`
		ReviewerRole *string          `json:"reviewer_role"`
	}{Form: d.form, Reviewer: d.reviewer, ReviewerRole: d.reviewerRole})
}

// UnmarshalJSON requires form and reviewer, as serde does; a missing
// reviewer_role is None.
func (d *ChatElicitationDraft) UnmarshalJSON(data []byte) error {
	var wire struct {
		Form         json.RawMessage `json:"form"`
		Reviewer     *bool           `json:"reviewer"`
		ReviewerRole *string         `json:"reviewer_role"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Form == nil {
		return errors.New("missing field `form`")
	}
	if wire.Reviewer == nil {
		return errors.New("missing field `reviewer`")
	}
	var form ElicitationDraft
	if err := json.Unmarshal(wire.Form, &form); err != nil {
		return err
	}
	*d = ChatElicitationDraft{form: form, reviewer: *wire.Reviewer, reviewerRole: wire.ReviewerRole}
	return nil
}

// ElicitationIdentity is a logical form target, independent of presentation
// and editable values.
type ElicitationIdentity struct {
	request      core.ElicitationRequest
	reviewer     bool
	reviewerRole *string
}

// equal is Rust's derived PartialEq.
func (i ElicitationIdentity) equal(other ElicitationIdentity) bool {
	return i.reviewer == other.reviewer && optionalStringEqual(i.reviewerRole, other.reviewerRole) &&
		i.request.Equal(&other.request)
}

func (d *ChatElicitationDraft) identity() ElicitationIdentity {
	return ElicitationIdentity{
		request:      *d.request(),
		reviewer:     d.reviewer,
		reviewerRole: d.reviewerRole,
	}
}

// Matches reports whether the draft belongs to request.
func (d *ChatElicitationDraft) Matches(request *core.ElicitationRequest) bool {
	return d.form.Matches(request)
}

// request stays crate-private; hosts only need Matches while ChatState uses
// it to reconcile delayed reviewer streams.
func (d *ChatElicitationDraft) request() *core.ElicitationRequest {
	return d.form.request()
}

func (d *ChatElicitationDraft) Reviewer() bool {
	return d.reviewer
}

func (d *ChatElicitationDraft) ReviewerRole() (string, bool) {
	if d.reviewerRole == nil {
		return "", false
	}
	return *d.reviewerRole, true
}

// ChatEventOutcome is what one terminal event asked the chat to do.
//
// ChatEventOutcomeNone means the event only changed local state, which lets
// the caller keep draining a paste burst before it redraws. Every exit
// reports the ordinal the user has now seen, which becomes the session's read
// receipt.
//
//sumtype:decl
type ChatEventOutcome interface {
	isChatEventOutcome()
}

type ChatEventOutcomeNone struct{}

type ChatEventOutcomeHandled struct{}

// ChatEventOutcomeCycleFocus is Tab or Shift-Tab from the composer. The host
// surface owns focus, so the chat only reports which way to walk.
type ChatEventOutcomeCycleFocus struct {
	Reverse bool
}

type ChatEventOutcomeOpenSubagents struct{}

type ChatEventOutcomeOpenReviewers struct{}

// ChatEventOutcomeRecallQueuedPrompt: the host decides whether the durable
// startup queue or the worker owns this ID.
type ChatEventOutcomeRecallQueuedPrompt struct {
	SessionID string
	ID        string
	Text      string
	Kind      core.QueuedCommandKind
}

// ChatEventOutcomeCopyText puts Text on the clipboard and then shows Notice.
// The host owns the clipboard, including the terminal clipboard used over
// SSH.
type ChatEventOutcomeCopyText struct {
	Text   string
	Notice string
}

type ChatEventOutcomeQuitDetach struct {
	LastSeenEventOrdinal uint64
}

func (ChatEventOutcomeNone) isChatEventOutcome()               {}
func (ChatEventOutcomeHandled) isChatEventOutcome()            {}
func (ChatEventOutcomeCycleFocus) isChatEventOutcome()         {}
func (ChatEventOutcomeOpenSubagents) isChatEventOutcome()      {}
func (ChatEventOutcomeOpenReviewers) isChatEventOutcome()      {}
func (ChatEventOutcomeRecallQueuedPrompt) isChatEventOutcome() {}
func (ChatEventOutcomeCopyText) isChatEventOutcome()           {}
func (ChatEventOutcomeQuitDetach) isChatEventOutcome()         {}

// ChatAction is the work one key or pointer event asks the active chat to
// dispatch.
//
//sumtype:decl
type ChatAction interface {
	isChatAction()
}

type ChatActionTurnControl struct {
	Command core.RelayCommand
}

type ChatActionNone struct{}

type ChatActionOpenSubagents struct{}

type ChatActionOpenReviewers struct{}

type ChatActionPrompt struct {
	Text string
}

type ChatActionResendSubmission struct {
	CommandID string
}

type ChatActionDismissSubmission struct {
	CommandID string
}

type ChatActionRunShell struct {
	Command string
}

type ChatActionRemoveQueuedPrompt struct {
	ID   string
	Text string
	Kind core.QueuedCommandKind
}

// ChatActionStopBackgroundTask stops one provider-owned background task
// without ending the session or cancelling its foreground turn.
type ChatActionStopBackgroundTask struct {
	ID string
}

type ChatActionGoalControl struct {
	Action core.GoalControlAction
}

type ChatActionSetConfig struct {
	Key   string
	Value string
}

type ChatActionPlanCommand struct {
	Original        string
	Control         PlanControl
	RequestedActive bool
	Prompt          *string
}

type ChatActionCancel struct{}

type ChatActionRespondElicitation struct {
	Request  core.ElicitationRequest
	Response core.ElicitationResponse
}

// ChatActionStartTurnReview reviews the turn that just finished, on the
// user's explicit request. Auto-review starts the same path without a key
// press.
type ChatActionStartTurnReview struct{}

// ChatActionTurnReview is work the turn-review view asked the session to
// perform.
type ChatActionTurnReview struct {
	Intent TurnReviewIntent
}

// ChatActionRespondReviewerElicitation is an answer to a form a reviewing
// harness is waiting on. It is routed to the role that asked, never to the
// primary: a turn review can have several harnesses waiting at once.
type ChatActionRespondReviewerElicitation struct {
	Draft    ChatElicitationDraft
	Response core.ElicitationResponse
}

type ChatActionPasteFromClipboard struct{}

// ChatActionOpenLink opens an http(s) link the user clicked in the
// transcript in the system's default browser.
type ChatActionOpenLink struct {
	URL string
}

// ChatActionCopyLink copies a clicked transcript link that does not open in
// a browser.
type ChatActionCopyLink struct {
	URL string
}

type ChatActionAttach struct {
	Path    PastedPath
	Command string
}

// ChatActionAttachPaste is a paste made only of file paths: attach each
// path in Paths and keep the rest of Text, the whitespace between them, as
// typed.
type ChatActionAttachPaste struct {
	Text  string
	Paths []PastedFilePath
}

type ChatActionToggleVoice struct{}

// ChatActionCycleFocus is Tab or Shift-Tab with no completion popup open.
type ChatActionCycleFocus struct {
	Reverse bool
}

type ChatActionQuitDetach struct{}

func (ChatActionTurnControl) isChatAction()                {}
func (ChatActionNone) isChatAction()                       {}
func (ChatActionOpenSubagents) isChatAction()              {}
func (ChatActionOpenReviewers) isChatAction()              {}
func (ChatActionPrompt) isChatAction()                     {}
func (ChatActionResendSubmission) isChatAction()           {}
func (ChatActionDismissSubmission) isChatAction()          {}
func (ChatActionRunShell) isChatAction()                   {}
func (ChatActionRemoveQueuedPrompt) isChatAction()         {}
func (ChatActionStopBackgroundTask) isChatAction()         {}
func (ChatActionGoalControl) isChatAction()                {}
func (ChatActionSetConfig) isChatAction()                  {}
func (ChatActionPlanCommand) isChatAction()                {}
func (ChatActionCancel) isChatAction()                     {}
func (ChatActionRespondElicitation) isChatAction()         {}
func (ChatActionStartTurnReview) isChatAction()            {}
func (ChatActionTurnReview) isChatAction()                 {}
func (ChatActionRespondReviewerElicitation) isChatAction() {}
func (ChatActionPasteFromClipboard) isChatAction()         {}
func (ChatActionOpenLink) isChatAction()                   {}
func (ChatActionCopyLink) isChatAction()                   {}
func (ChatActionAttach) isChatAction()                     {}
func (ChatActionAttachPaste) isChatAction()                {}
func (ChatActionToggleVoice) isChatAction()                {}
func (ChatActionCycleFocus) isChatAction()                 {}
func (ChatActionQuitDetach) isChatAction()                 {}

// QueuedPrompt is one durable queue entry shown above the composer.
type QueuedPrompt struct {
	id     string
	text   string
	kind   core.QueuedCommandKind
	images []PromptImage
	files  []PromptFile
	// attachmentsUnsupported: the durable queue contained an image we cannot
	// safely materialize for terminal editing. Keep the entry visible and
	// refuse an edit instead of silently dropping that content.
	attachmentsUnsupported bool
}

// TurnControlIntent is what Esc does to the running turn.
type TurnControlIntent int

const (
	TurnControlIntentCancel TurnControlIntent = iota
	TurnControlIntentSteer
	TurnControlIntentApplyQueued
)

func (i TurnControlIntent) escapeHint() string {
	// Each hint starts with its key, which Hints styles apart from the words.
	switch i {
	case TurnControlIntentCancel:
		return "Esc " + l10n.T("interrupts")
	case TurnControlIntentSteer:
		return "Esc " + l10n.T("steers next")
	case TurnControlIntentApplyQueued:
		return "Esc " + l10n.T("applies queued") + " · Ctrl-Esc " + l10n.T("interrupts")
	}
	panic(fmt.Sprintf("unclassified TurnControlIntent %d", i))
}

// failureMessage says the turn control failed: the steering dialog words it
// for this reader, and the conversation notice stores it for every reader.
func (i TurnControlIntent) failureMessage(err string) l10n.Message {
	switch i {
	case TurnControlIntentCancel:
		return noticeMessage("Cancellation failed: %s", err)
	case TurnControlIntentSteer:
		return noticeMessage("Steering request failed: %s", err)
	case TurnControlIntentApplyQueued:
		return noticeMessage("Applying queued input failed: %s", err)
	}
	panic(fmt.Sprintf("unclassified TurnControlIntent %d", i))
}

// SavedChatDraft is the stored composer draft. Drafts saved by older builds
// may also carry `unsent` and `unanswered` fields. They are ignored, so those
// drafts still restore the composer and pending rows.
type SavedChatDraft struct {
	// composer is flattened into the draft object.
	composer PromptPayload
	// pending defaults to empty when absent.
	pending []PendingSubmission
}

// MarshalJSON writes the composer's fields followed by "pending", as serde's
// flatten does.
func (d SavedChatDraft) MarshalJSON() ([]byte, error) {
	composer, err := json.Marshal(d.composer)
	if err != nil {
		return nil, err
	}
	if len(composer) < 2 || composer[0] != '{' || composer[len(composer)-1] != '}' {
		return nil, errors.New("flattened composer did not serialize as a JSON object")
	}
	pending := d.pending
	if pending == nil {
		pending = []PendingSubmission{}
	}
	tail, err := json.Marshal(pending)
	if err != nil {
		return nil, err
	}
	out := append([]byte{}, composer[:len(composer)-1]...)
	if len(composer) > 2 {
		out = append(out, ',')
	}
	out = append(out, `"pending":`...)
	out = append(out, tail...)
	return append(out, '}'), nil
}

// UnmarshalJSON reads the flattened composer from the whole object and
// "pending" when present.
func (d *SavedChatDraft) UnmarshalJSON(data []byte) error {
	var composer PromptPayload
	if err := json.Unmarshal(data, &composer); err != nil {
		return err
	}
	var wire struct {
		Pending []PendingSubmission `json:"pending"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*d = SavedChatDraft{composer: composer, pending: wire.Pending}
	return nil
}

// SubmissionKind says whether a submit is a prompt or a shell command. Both
// can carry the same text, and a shell command is shown and restored with
// its `!` prefix.
type SubmissionKind string

const (
	SubmissionKindPrompt SubmissionKind = "Prompt"
	SubmissionKindShell  SubmissionKind = "Shell"
)

// UnmarshalJSON accepts only the two variant names serde writes.
func (k *SubmissionKind) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err != nil {
		return err
	}
	switch kind := SubmissionKind(name); kind {
	case SubmissionKindPrompt, SubmissionKindShell:
		*k = kind
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected `Prompt` or `Shell`", name)
}

// PlanReviewFollowup is what a plan-review answer still has to do once the
// answer is delivered.
type PlanReviewFollowup struct {
	desiredActive bool
	// control is nil when no plan control follows.
	control PlanControl
	prompt  *string
}

// queueLine is the row shown above the composer for the queue's number-th
// entry. A queued configuration change is marked so it is never mistaken for
// a prompt waiting to be sent.
func (p *QueuedPrompt) queueLine(number int, preview string) string {
	isPrompt := p.kind == nil || p.kind.IsPrompt()
	switch {
	case isPrompt && p.attachmentsUnsupported:
		return l10n.F("queued attachments %d: %s", number, preview)
	case isPrompt && len(p.files) > 0:
		return l10n.F("queued file %d: %s", number, preview)
	case isPrompt && len(p.images) > 0:
		return l10n.F("queued image %d: %s", number, preview)
	case isPrompt:
		return l10n.F("queued %d: %s", number, preview)
	}
	return l10n.F("queued config %d: %s", number, preview)
}

// ReviewerCounts is reviewer history membership and the open sessions
// displayed on its control.
type ReviewerCounts struct {
	// Total is all reviewer children, including retained history, for
	// navigation.
	Total int
	// Open is reviewer sessions still open, displayed on the navigation
	// control.
	Open int
}

// SessionHeaderIdentity is the stable columns the conversation's title
// shows, snapshotted when the chat opens.
type SessionHeaderIdentity struct {
	// Target is the session-list target label, including the project suffix
	// for bare targets.
	Target string
	// Profile is the profile column from the session list's live-session
	// summary.
	Profile string
	// Title is the display title from the session list, including any user
	// override, with its disambiguating short ID kept apart so the header can
	// fit the title around the ID.
	Title SessionName
	// HarnessKind is the harness the session runs, so the chat can answer
	// harness-specific questions (like whether Codex exposes plan mode)
	// without a recovery context, which the daemon now owns.
	HarnessKind *core.HarnessKind
	// SubagentCount is the direct children owned by this parent session.
	SubagentCount int
	// Reviewers is reviewer children, kept separate from ordinary subagents.
	Reviewers ReviewerCounts
}

// PromptControl is a navigation control on the prompt's bottom border.
type PromptControl int

const (
	PromptControlTasks PromptControl = iota
	PromptControlSubagents
	PromptControlReviewers
)

// ChatSessionContext is the session facts the chat needs to run reviewers
// and keep per-workspace review settings: the config's harness profiles and
// targets, and this session's record (workspace, target, identity).
// Snapshotted when the chat opens and refreshed by the surface when the
// daemon publishes newer state; the recovery observer that used to travel
// with these stayed in the daemon.
type ChatSessionContext struct {
	Config  core.Config
	Session core.SessionRecord
}

// submissionRender is a submission row's command id and when it was first
// rendered.
type submissionRender struct {
	commandID string
	at        time.Time
}

// revealedAnchor is the revealed reply's start_seq and the newest entry's
// start_seq when the reveal happened.
type revealedAnchor struct {
	replyStartSeq  uint64
	newestStartSeq uint64
}

// configChipArea pairs the config key a chip's click opens with its hitbox.
type configChipArea struct {
	key  string
	area uv.Rectangle
}

// taskDialogControlID is the opaque task id a visible Stop control stands
// for.
type taskDialogControlID struct {
	control BackgroundTaskControl
	id      string
}

// ReviewerPendingElicitation is a reviewer form still waiting: the role that
// asked (nil for the plan reviewer) and its request.
type ReviewerPendingElicitation struct {
	Role    *string
	Request core.ElicitationRequest
}

// ChatState is the conversation view state.
//
// Field note: Rust also has same-named private getters for inputGeneration,
// promptInFlight, reviewConfig, sessionActivity, subagentCount,
// taskDialogOpen and turnReviews. Go forbids a field and a method of the same
// name, so the plain getters read the field directly here.
type ChatState struct {
	clearContextSupported bool
	promptImagesSupported bool
	sessionID             string
	bundleID              *string
	phase                 core.WorkerPhase
	latestSeq             uint64
	appliedTailRevision   uint64
	lastCompactionSeq     uint64
	entries               *client.EntryList
	earlier               *EarlierMessages
	earlierGeneration     uint64
	// pendingDiffstats is the finished tool calls whose diff summary is still
	// to be computed. scheduledDiffstats is those asked for so far among
	// entries. A tool call that changes is a new item, so it is asked for
	// again and the summary of its old version finds no entry.
	pendingDiffstats   []*core.TranscriptItem
	scheduledDiffstats map[*core.TranscriptItem]struct{}
	// Only the first session snapshot can establish that a transcript is empty.
	transcriptLoading bool
	// standby is a composer parked in front of a session that is not attached
	// yet: a Starting/Resuming transition or an in-flight attach. It is the
	// real composer — same key handling, same rendering — but nothing can be
	// sent while no session is live, and no command completion is offered
	// because no session can answer commands.
	standby         bool
	composerForward *async.Unbounded[composerIoUpdate]
	composerRuntime composerRuntime
	input           string
	inputCursor     int
	// inputImages: image bytes belong to tracked marker ranges in the
	// composer text.
	inputImages     []PromptImage
	inputFiles      []PromptFile
	nextImageNumber uint64
	nextFileNumber  uint64
	// submittingImages is moved out of inputImages while the remote submit is
	// in flight, so a failed submission can restore the images alongside
	// their text.
	submittingImages []PromptImage
	submittingFiles  []PromptFile
	// pendingAttachmentMarkers maps background job sequence numbers to their
	// tracked marker. If the user removes a pending marker, the late result
	// has nowhere to land.
	pendingAttachmentMarkers map[uint64]pendingMarker
	// inputGeneration changes whenever the composer text or tracked images
	// change. Clipboard reads capture this value so a slow native read cannot
	// paste into a new draft after the user has continued editing.
	inputGeneration uint64
	// sessionHistory is the stored prompts from this session, oldest-first.
	sessionHistory      []string
	sessionHistoryError *string
	// sessionHistoryGeneration is the latest session-history listing
	// requested; an older answer that arrives after a newer request is
	// dropped.
	sessionHistoryGeneration uint64
	promptHistory            []string
	historyIndex             *int
	historyDraft             string
	historyDraftImages       []PromptImage
	historyDraftFiles        []PromptFile
	killBuffer               string
	killImages               []PromptImage
	killFiles                []PromptFile
	// chainKill is set by Ctrl-K so the next Ctrl-K appends instead of
	// replacing.
	chainKill                   bool
	preferredColumn             *int
	historySearch               *historySearch
	nextHistorySearchGeneration uint64
	composerRequests            []composerRequest
	queuedPrompts               []QueuedPrompt
	pendingSubmissions          []PendingSubmission
	submissionRenders           []submissionRender
	// pendingQueueRemovals: queue entries optimistically moved back into the
	// composer. A relay snapshot can still contain one until its removal
	// command is projected, so keep its identity hidden across those stale
	// snapshots.
	pendingQueueRemovals map[string]struct{}
	// pendingQueueImages: images peeled back from queued prompts while their
	// removal command is still in flight. Keeping them by queue id makes a
	// failed removal exact.
	pendingQueueImages    map[string][]PromptImage
	pendingQueueFiles     map[string][]PromptFile
	activeUserShells      []string
	activeAgentTerminals  []core.ActiveAgentTerminal
	claimedAgentTerminals map[string]struct{}
	elicitation           *elicitationDialog
	// pendingElicitations is the latest primary pending forms, retained while
	// a reviewer form owns the display so the primary can surface immediately
	// when that review request is answered or withdrawn.
	pendingElicitations []core.ElicitationRequest
	// elicitationSubmissions retains canonical `<holder>:<inner>` keys of in-flight
	// and acknowledged elicitation/permission answers. Standalone chats own a
	// local store; dashboard chats share one store so reviewer permissions
	// stay closed across both the reviewed parent and reviewer child.
	elicitationSubmissions *ElicitationSubmissions
	// turnReviews is the daemon-owned review projected into prompt status and
	// actions.
	turnReviews []TurnReview
	// reviewProjectionKnown: None becomes authoritative only after the host
	// supplies its first projection.
	reviewProjectionKnown bool
	// reviewConfig is what `[review]` says, mirrored from the config the TUI
	// already drains, so `/review status` and the composer title can report
	// it.
	reviewConfig core.ReviewConfig
	// sessionReview is this session's own review choice, applied over
	// reviewConfig; nil when the session has none.
	sessionReview core.SessionReview
	startReview   wiretypes.SessionOffer
	// The record supplies wording only for the daemon's plain-directory refusal.
	plainReviewReason *l10n.Message
	// elicitationIsReviewers is whether the dialog on screen belongs to the
	// reviewer rather than the primary, so its answer is routed to the
	// harness that asked.
	elicitationIsReviewers bool
	// elicitationRole is which reviewing role asked the form on screen, when
	// one did.
	elicitationRole    *string
	goalState          core.GoalState
	goalPromptActive   bool
	acpSurface         core.AcpSessionSurface
	planCommandPending bool
	commandChoices     []commandChoice
	modelValues        []core.SessionConfigChoice
	effortValues       []core.SessionConfigChoice
	// policyConfigKeys is the config keys owned by this session's execution
	// policy.
	policyConfigKeys []string
	autocomplete     *autocomplete
	// configPicker is the `/model` / `/effort` value selector, when one is
	// open. It owns the keyboard while it is up, though an arriving
	// elicitation still wins.
	configPicker *configPicker
	anchor       TranscriptAnchor
	// revealLatestAgentOnDraw: on entry, reveal the response advertised by
	// the session list when later tool activity would otherwise push it above
	// the first viewport.
	revealLatestAgentOnDraw bool
	// revealedAnchor is set while the view still rests on the revealed reply.
	// Newer content then returns the view to the tail.
	revealedAnchor      *revealedAnchor
	lastViewportHeight  int
	renderMode          client.TranscriptRenderMode
	toolDisplay         ToolDisplay
	renderCache         TranscriptRenderCache
	transcriptScrollbar TranscriptScrollbarState
	// expandedToolCalls records the calls the user has opened in the
	// Rich transcript. Presentation state is local to this chat and keyed by
	// durable entry.
	expandedToolCalls         map[uint64]struct{}
	expandedToolGroups        map[uint64]struct{}
	toolDetailGeneration      uint64
	pendingToolDetailRequests []core.ChatEntry
	// expandedDisclosures is open transcript disclosures, keyed by durable
	// identity.
	expandedDisclosures map[TranscriptDisclosureId]struct{}
	// transcriptClickTargets is screen-coordinate targets rebuilt with every
	// transcript frame.
	transcriptClickTargets []TranscriptClickTarget
	// transcriptLinkFrame is where the last transcript frame drew its rows,
	// for resolving a click on a link against the rows that frame painted.
	transcriptLinkFrame *TranscriptLinkFrame
	notices             Notices
	feedback            Notices
	connectionFeedback  *string
	operationFeedback   map[string]string
	deferredFormResults []chatRemoteResult
	conversationNotices []conversationNotice
	// voiceAvailable is whether Codex OAuth credentials and the voice helper
	// are available. The runtime owns discovering this asynchronously; the
	// chat starts disabled until the host reports a successful probe.
	voiceAvailable bool
	voiceActive    bool
	// voiceButtonArea is the last frame's microphone button, which sits on
	// the prompt's upper-left border rather than inside its selectable text
	// surface.
	voiceButtonArea *uv.Rectangle
	voiceForm       Form[VoiceControl]
	// configChipAreas is the last frame's model and effort chips on the
	// prompt's top border.
	configChipAreas []configChipArea
	// promptControlFocus is the embedded background-task control and its
	// dialog.
	promptControlFocus   *PromptControl
	taskDialogOpen       bool
	taskDialogScroll     int
	taskDialogMaxScroll  int
	taskDialogForm       Form[BackgroundTaskControl]
	taskControlArea      *uv.Rectangle
	subagentCount        int
	subagentWorkingCount int
	reviewers            ReviewerCounts
	reviewerControlArea  *uv.Rectangle
	subagentControlArea  *uv.Rectangle
	taskDialogArea       *uv.Rectangle
	// taskDialogControlIDs is the opaque ids represented by the last frame's
	// visible Stop controls. Keeping this separate from row indices prevents
	// a snapshot reorder between mouse-down and mouse-up from stopping a
	// different task.
	taskDialogControlIDs []taskDialogControlID
	// pendingBackgroundStops is task ids for which a stop request has been
	// submitted. A successful provider acknowledgement deliberately leaves
	// the id here until the next operational snapshot removes the task.
	pendingBackgroundStops map[string]struct{}
	promptContentWidth     int
	// headerTarget, headerProfile and headerTitle are the session-list
	// identity snapshotted when the chat opened.
	headerTarget              string
	headerProfile             string
	headerTitle               SessionName
	spinnerStyle              core.SpinnerStyle
	turnStartedAtEpochSeconds *uint64
	detailedActivityClocks    bool
	parked, waking            bool
	activityConnection        client.RelayConnectivity
	// promptInFlight is whether a prompt of ours is in flight. phase also
	// goes Running for a turn the harness started on its own, so cancellation
	// and the composer's cancel hint key on this and on
	// harnessTurnStoppable.
	promptInFlight               bool
	steeringSupported            *bool
	targetedTurnControlSupported bool
	publishesInterruptTargets    bool
	turnControls                 *core.TurnControls
	activePromptID               *string
	steering                     *core.SteeringOperation
	cancellingPromptID           *string
	turnControlSubmitting        bool
	turnControlError             *string
	turnControlTarget            *string
	turnControlAwaitingState     *turnControlAwaiting
	turnControlDialogOpen        bool
	turnControlDialog            Dialog[Control]
	// sessionActivity is what the session is doing beyond phase: the turn the
	// harness started on its own, and the commands the agent left running.
	sessionActivity client.SessionActivity
	// currentStepStartedAtMs is when the step the agent is on began, so the
	// pane title can age it.
	currentStepStartedAtMs *uint64
	// frameSurfaces is the selectable surfaces, rebuilt by every frame in
	// render order so the selection engine can hit-test the screen the user
	// is looking at.
	frameSurfaces FrameSurfaces
	// footerCommandAreas is the visible host shortcuts, indexed through
	// chords followed by function keys.
	footerCommandAreas []FooterCommandArea
	// transcriptSelection is the row space transcript selections are
	// measured in, re-pinned by every frame the engine is not holding a
	// transcript selection through.
	transcriptSelection *TranscriptSelectionSpace
	// transcriptSelectionInvalid: the frozen row space stopped describing the
	// rows on screen. Read and cleared after each draw; the caller drops the
	// selection.
	transcriptSelectionInvalid bool
	// renderCacheGeneration is bumped whenever rows may have moved for a
	// reason transcriptRowInputs does not hold, so a frozen row space can tell
	// that the rows it was pinned against are gone.
	renderCacheGeneration uint64
	lastClockText         *string
	lastAnimationFrame    *Line
}

// NewChatState is ChatState::new: the view of snapshot after replaying
// events.
func NewChatState(snapshot *core.WorkerSnapshot, events []core.SequencedEvent) *ChatState {
	configuration := decodedConfiguration(snapshot.Config)
	goalState, err := core.GoalStateFromConfiguration(configuration)
	if err != nil {
		slog.Warn("invalid projected goal state", "error", err)
		goalState = core.GoalState{}
	}
	promptInFlight := snapshot.ActivePrompt != nil
	state := &ChatState{
		sessionID:                snapshot.SessionID,
		phase:                    snapshot.Phase,
		scheduledDiffstats:       map[*core.TranscriptItem]struct{}{},
		composerRuntime:          defaultComposerRuntime(),
		nextImageNumber:          1,
		nextFileNumber:           1,
		pendingAttachmentMarkers: map[uint64]pendingMarker{},
		pendingQueueRemovals:     map[string]struct{}{},
		pendingQueueImages:       map[string][]PromptImage{},
		pendingQueueFiles:        map[string][]PromptFile{},
		claimedAgentTerminals:    map[string]struct{}{},
		reviewConfig:             core.ReviewConfig{},
		goalState:                goalState,
		goalPromptActive:         snapshot.ActivePrompt != nil && promptInvokesCommand(snapshot.ActivePrompt.Text, "goal"),
		acpSurface:               core.AcpSessionSurfaceFromConfiguration(configuration),
		commandChoices:           builtinCommandChoices(false),
		anchor:                   TranscriptAnchorBottom{},
		revealLatestAgentOnDraw:  true,
		renderMode:               client.TranscriptRenderModeRich,
		toolDisplay:              DefaultToolDisplay(),
		entries:                  client.NewEntryList(nil),
		renderCache:              defaultTranscriptRenderCache(),
		transcriptScrollbar:      defaultTranscriptScrollbarState(),
		expandedToolCalls:        map[uint64]struct{}{},
		expandedDisclosures:      map[TranscriptDisclosureId]struct{}{},
		notices:                  NewNotices(),
		feedback:                 NewNotices(),
		operationFeedback:        map[string]string{},
		voiceForm:                voiceForm(),
		taskDialogForm:           NewForm[BackgroundTaskControl](),
		pendingBackgroundStops:   map[string]struct{}{},
		promptContentWidth:       1,
		spinnerStyle:             core.DefaultSpinnerStyle(),
		activityConnection:       client.RelayConnected,
		promptInFlight:           promptInFlight,
		sessionActivity:          client.SessionActivity{PromptInFlight: promptInFlight},
		turnControlDialog:        turnControlDialog(),
		frameSurfaces:            NewFrameSurfaces(),
	}
	state.ApplyEvents(events)
	// Bootstrap replays the full canonical log for transcript projection,
	// while the snapshot is authoritative for the queue at that frontier.
	state.queuedPrompts = make([]QueuedPrompt, 0, len(snapshot.QueuedPrompts))
	for _, prompt := range snapshot.QueuedPrompts {
		if !core.IsUserVisibleQueuedPrompt(prompt.ID) {
			continue
		}
		state.queuedPrompts = append(state.queuedPrompts, QueuedPrompt{
			id:     prompt.ID,
			text:   prompt.Text,
			kind:   core.QueuedCommandKindPrompt{},
			images: []PromptImage{},
		})
	}
	state.latestSeq = max(state.latestSeq, snapshot.LatestSeq)
	return state
}

// decodedConfiguration is a worker snapshot's configuration as the decoded
// JSON values the projected-configuration readers take. A value that does
// not decode is dropped, as it could not have come from serde.
func decodedConfiguration(config map[string]json.RawMessage) map[string]any {
	configuration := make(map[string]any, len(config))
	for key, raw := range config {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			continue
		}
		configuration[key] = value
	}
	return configuration
}

// ChatStateStandby is the real composer for a session that is not attached
// yet: parked behind a Starting/Resuming transition or an in-flight attach.
// It edits exactly like the attached composer — the whole readline chord set
// — and Enter on a plain prompt clears the input, shows the text as a queued
// preview, and returns ChatActionPrompt so the host can have the daemon
// deliver it once the session is live. A command keeps the draft and
// explains, because no session can answer it yet, and command completion
// stays off for the same reason. The draft survives until the host carries it
// into the attached chat.
func ChatStateStandby(sessionID string, config *core.Config, header SessionHeaderIdentity, notices Notices) *ChatState {
	snapshot := core.WorkerSnapshotSummary(sessionID, core.WorkerPhaseIdle, 0)
	state := NewChatState(&snapshot, nil)
	state.notices = notices
	state.standby = true
	state.BindComposerSession(&sessionID)
	state.SetSubagentCount(header.SubagentCount)
	state.SetReviewerCounts(header.Reviewers)
	state.SetHeaderSummary(header.Target, header.Profile, header.Title)
	if header.HarnessKind != nil {
		state.SetHarnessKind(*header.HarnessKind)
	}
	state.SetReviewConfig(config.Review)
	state.SetSpinnerStyle(config.Spinner)
	state.SetDetailedActivityClocks(config.Advanced.DetailedActivityClocks)
	state.SetToolDisplay(ToolDisplayFromConfig(&config.Advanced))
	return state
}

// SetDraft replaces the draft with draft, cursor at the end. An empty draft
// leaves the composer alone.
func (s *ChatState) SetDraft(draft string) {
	s.restoreDraft(draft)
}

// Draft is the composer's current draft, including any embedded image
// markers.
func (s *ChatState) Draft() string {
	return s.encodedDraft()
}

// DesiredPromptHeight is the rows the composer wants at width: the wrapped
// input, up to three queued-prompt previews with a separating row, and the
// block's borders. It never asks for fewer than three text rows, so a short
// draft still leaves an easy mouse target.
func (s *ChatState) DesiredPromptHeight(width int) int {
	contentWidth := promptContentWidth(width)
	input, _ := s.displayedPrompt()
	inputRows := InputVisualRows(input, contentWidth)
	queued := min(len(s.queuedPrompts), 3)
	rows := inputRows + queued + 2
	if queued > 0 {
		rows++
	}
	return max(rows, 5)
}

// DrawPromptBand draws only the composer band into area, for hosts that show
// the real prompt while the session is not attached. Clears and re-registers
// this band's chat surfaces; the host merges them into its own frame
// surfaces. note adds a left-aligned line to the bottom border.
func (s *ChatState) DrawPromptBand(frame *Frame, area uv.Rectangle, promptFocused bool, note *Line) {
	s.frameSurfaces.Clear()
	s.footerCommandAreas = s.footerCommandAreas[:0]
	s.configChipAreas = s.configChipAreas[:0]
	renderComposerBand(frame, area, s, promptFocused, note)
}

func ChatStateFromTail(sessionID string, phase core.WorkerPhase, latestSeq uint64, entries []core.ChatEntry) *ChatState {
	snapshot := core.WorkerSnapshotSummary(sessionID, phase, latestSeq)
	state := NewChatState(&snapshot, nil)
	state.entries = client.NewEntryList(entries)
	return state
}

func ChatStateFromMaterialized(session *core.MaterializedSession, configOptions []schema.SessionConfigOption, availableCommands []schema.AvailableCommand) *ChatState {
	return chatStateFromPrepared(session, 0, nil, configOptions, availableCommands)
}

// chatStateFromPrepared is ChatStateFromMaterialized with the entries that
// were already converted from the session's transcript.
func chatStateFromPrepared(session *core.MaterializedSession, tailRevision uint64, entries []core.ChatEntry, configOptions []schema.SessionConfigOption, availableCommands []schema.AvailableCommand) *ChatState {
	snapshot := core.WorkerSnapshotSummary(session.SessionID, materializedPhase(session.Execution), session.AppliedEventOrdinal)
	state := NewChatState(&snapshot, nil)
	state.latestSeq = math.MaxUint64
	goal := core.GoalState{}
	if session.Configuration.Goal != nil {
		goal = *session.Configuration.Goal
	}
	state.applyPrepared(session, tailRevision, entries, configOptions, availableCommands, &goal)
	return state
}

// keepFinishedDiffstats keeps the diff summaries that finished on screen while
// entries were converted. Both lists hold copies of one conversion for a tool
// call that did not change, so they share its presentation.
func keepFinishedDiffstats(entries, shown []core.ChatEntry) {
	finished := make(map[*core.ToolCallPresentation][]string)
	for index := range shown {
		if entry := &shown[index]; entry.ToolPresentation != nil && len(entry.ToolDiffstats) > 0 {
			finished[entry.ToolPresentation] = entry.ToolDiffstats
		}
	}
	for index := range entries {
		if diffstats, ok := finished[entries[index].ToolPresentation]; ok {
			entries[index].ToolDiffstats = diffstats
		}
	}
}

// replacesEveryItem is whether an updated transcript has only items newer than
// the view's: it was rewritten, or it moved past them all. Nothing near the
// reader's place remains, so the view starts again on the tail.
func replacesEveryItem(transcript []*core.TranscriptItem, entries *client.EntryList) bool {
	for index := entries.Len() - 1; index >= 0; index-- {
		if item := entries.At(index).Source.Item; item != nil {
			return len(transcript) > 0 && transcript[0].Position > item.Position
		}
	}
	return false
}

// materializedPhase is the worker phase a materialized execution state shows.
func materializedPhase(execution core.MaterializedExecutionState) core.WorkerPhase {
	switch execution.(type) {
	case nil, core.MaterializedExecutionStateIdle:
		return core.WorkerPhaseIdle
	case core.MaterializedExecutionStateRunning:
		return core.WorkerPhaseRunning
	case core.MaterializedExecutionStateClosing:
		return core.WorkerPhaseClosing
	case core.MaterializedExecutionStateClosed:
		return core.WorkerPhaseClosed
	}
	panic(fmt.Sprintf("unclassified MaterializedExecutionState %T", execution))
}

func (s *ChatState) ApplyMaterialized(session *core.MaterializedSession, configOptions []schema.SessionConfigOption, availableCommands []schema.AvailableCommand) {
	goal := core.GoalState{}
	if session.Configuration.Goal != nil {
		goal = *session.Configuration.Goal
	}
	s.applyPrepared(session, 0, nil, configOptions, availableCommands, &goal)
}

// applyPrepared applies one projection of the session: its transcript, its
// read position (latestSeq) and its queue together. entries are the
// transcript already converted, which this takes over; nil converts it here.
func (s *ChatState) applyPrepared(session *core.MaterializedSession, tailRevision uint64, entries []core.ChatEntry, configOptions []schema.SessionConfigOption, availableCommands []schema.AvailableCommand, goal *core.GoalState) {
	switchedSession := s.sessionID != session.SessionID
	if switchedSession {
		s.AdoptSessionID(session.SessionID)
	}
	s.goalState = *goal
	started := time.Now()
	s.reconcileSubmissions(session)
	s.reconcileNotices(session)
	rebuildProjection := switchedSession ||
		session.AppliedEventOrdinal != s.latestSeq ||
		tailRevision != s.appliedTailRevision ||
		!elicitationRequestsEqual(session.PendingElicitations, s.pendingElicitations)
	if phase := materializedPhase(session.Execution); s.phase != phase {
		s.phase = phase
	}
	turnStartedAt := turnStartedAtEpochSeconds(session.Execution)
	if !optionalUint64Equal(s.turnStartedAtEpochSeconds, turnStartedAt) {
		s.turnStartedAtEpochSeconds = turnStartedAt
	}
	s.latestSeq = session.AppliedEventOrdinal
	s.appliedTailRevision = tailRevision
	s.syncElicitation(session.PendingElicitations)
	if rebuildProjection {
		// Entries can move when the canonical window slides or history is
		// rewritten. Preserve identity, including a deferred restoration.
		// Bottom needs no remapping and keeps its pending opening reveal.
		var position *TranscriptPosition
		if switchedSession || replacesEveryItem(session.Transcript, s.entries) {
			s.anchor = TranscriptAnchorBottom{}
		}
		if _, bottom := s.anchor.(TranscriptAnchorBottom); !bottom {
			saved := s.TranscriptPosition()
			position = &saved
		}
		s.entries.Update(func(previous []core.ChatEntry) []core.ChatEntry {
			if entries == nil {
				return client.MaterializedChatEntriesReusing(session, previous)
			}
			keepFinishedDiffstats(entries, previous)
			return entries
		})
		if s.hasInlineSubmissions() {
			s.syncInlineSubmissions()
		}
		s.refreshExpandedToolDetails()
		if position != nil {
			s.RestoreTranscriptPosition(*position)
		}
		s.queueToolDiffstats()
	}
	// Queue persistence can reach the materialized view independently of
	// transcript projection. Keep the small queue authoritative even when
	// the transcript frontier has not moved and its expensive rebuild is
	// correctly skipped.
	projectedQueueIDs := make(map[string]struct{}, len(session.QueuedPrompts))
	for _, prompt := range session.QueuedPrompts {
		projectedQueueIDs[prompt.CommandID] = struct{}{}
	}
	for id := range s.pendingQueueRemovals {
		if _, projected := projectedQueueIDs[id]; !projected {
			delete(s.pendingQueueRemovals, id)
		}
	}
	for id := range s.pendingQueueImages {
		if _, projected := projectedQueueIDs[id]; !projected {
			delete(s.pendingQueueImages, id)
		}
	}
	for id := range s.pendingQueueFiles {
		if _, projected := projectedQueueIDs[id]; !projected {
			delete(s.pendingQueueFiles, id)
		}
	}
	queuedPrompts := make([]QueuedPrompt, 0, len(session.QueuedPrompts))
	for _, prompt := range session.QueuedPrompts {
		if !core.IsUserVisibleQueuedPrompt(prompt.CommandID) {
			continue
		}
		if _, removing := s.pendingQueueRemovals[prompt.CommandID]; removing {
			continue
		}
		payload, attachmentsUnsupported := materializedContentPrompt(prompt.Content)
		kind := prompt.Kind
		if kind == nil {
			kind = core.QueuedCommandKindPrompt{}
		}
		queuedPrompts = append(queuedPrompts, QueuedPrompt{
			id:                     prompt.CommandID,
			text:                   payload.Text,
			kind:                   kind,
			images:                 payload.Images,
			files:                  payload.Files,
			attachmentsUnsupported: attachmentsUnsupported,
		})
	}
	if !queuedPromptsEqual(s.queuedPrompts, queuedPrompts) {
		s.queuedPrompts = queuedPrompts
	}
	slog.Debug("terminal projection applied",
		"target", "mj_chat::latency",
		"ordinal", session.AppliedEventOrdinal,
		"elapsed_ms", float64(time.Since(started).Microseconds())/1000)
	s.setConfigOptions(configOptions)
	s.acpSurface.ApplyProjectedConfiguration(session.Configuration.Values)
	s.acpSurface.SetAgentCommands(slices.Clone(availableCommands))
	s.rebuildCommandChoices()
}

// elicitationRequestsEqual compares two lists of requests as Rust's derived
// PartialEq does.
func elicitationRequestsEqual(left, right []core.ElicitationRequest) bool {
	return slices.EqualFunc(left, right, func(a, b core.ElicitationRequest) bool { return a.Equal(&b) })
}

// containsElicitationRequest is Vec::contains for requests.
func containsElicitationRequest(requests []core.ElicitationRequest, request *core.ElicitationRequest) bool {
	return slices.ContainsFunc(requests, func(candidate core.ElicitationRequest) bool { return candidate.Equal(request) })
}

func optionalUint64Equal(left, right *uint64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func optionalStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// queuedPromptsEqual is Rust's derived PartialEq over the queue.
func queuedPromptsEqual(left, right []QueuedPrompt) bool {
	return slices.EqualFunc(left, right, func(a, b QueuedPrompt) bool {
		return a.id == b.id && a.text == b.text && a.kind == b.kind &&
			a.attachmentsUnsupported == b.attachmentsUnsupported &&
			slices.EqualFunc(a.images, b.images, func(x, y PromptImage) bool { return x.Equal(&y) }) &&
			slices.EqualFunc(a.files, b.files, func(x, y PromptFile) bool { return x.Equal(&y) })
	})
}

func (s *ChatState) takeDiffstatRequests(maximum int) []*core.TranscriptItem {
	count := min(maximum, len(s.pendingDiffstats))
	taken := slices.Clone(s.pendingDiffstats[:count])
	s.pendingDiffstats = s.pendingDiffstats[count:]
	return taken
}

// applyDiffstats records the diff summary computed for one tool call, or
// reports why it could not be computed (err non-nil). The summary of a call
// that changed or went meanwhile is dropped.
func (s *ChatState) applyDiffstats(item *core.TranscriptItem, diffstats []string, err error) {
	index := s.entryIndex(func(entry *core.ChatEntry) bool { return entry.Source.Is(item) })
	if index < 0 {
		return
	}
	if err == nil {
		s.entries.Update(func(entries []core.ChatEntry) []core.ChatEntry {
			entries[index].ToolDiffstats = diffstats
			return entries
		})
		return
	}
	delete(s.scheduledDiffstats, item)
	slog.Warn("could not calculate a tool diff summary", "tool_call_id", item.StableID, "error", err)
	s.SetNotice(l10n.F("Could not calculate diff summary: %v", err))
}

func (s *ChatState) reconcileSubmittedElicitation() {
	if s.elicitation == nil {
		return
	}
	if !s.elicitationIsReviewers {
		if !s.elicitationAnswerSubmitted(s.elicitation.request().ID) {
			return
		}
		s.elicitation = nil
	} else {
		if !s.reviewerAnswerSubmitted(s.elicitationRole, s.elicitation.request()) {
			return
		}
		s.elicitation = nil
		s.elicitationIsReviewers = false
		s.elicitationRole = nil
	}
	for index := range s.pendingElicitations {
		if !s.elicitationAnswerSubmitted(s.pendingElicitations[index].ID) {
			s.elicitation = newElicitationDialog(s.pendingElicitations[index])
			break
		}
	}
}

func (s *ChatState) syncElicitation(pending []core.ElicitationRequest) {
	if !elicitationRequestsEqual(s.pendingElicitations, pending) {
		s.pendingElicitations = slices.Clone(pending)
	}
	s.pruneAnsweredPrimaryElicitations(pending)
	s.reconcileSubmittedElicitation()
	// A reviewer's form is not in the primary's pending list, so the
	// primary's projection must not take it down.
	if s.elicitationIsReviewers {
		return
	}
	if s.elicitation != nil {
		if containsElicitationRequest(pending, s.elicitation.request()) &&
			!s.elicitationAnswerSubmitted(s.elicitation.request().ID) {
			return
		}
		// An answer or cancellation removed the request. Drop the local
		// form immediately so no later relay snapshot can resurrect it.
		s.elicitation = nil
	}
	var next *elicitationDialog
	for index := range pending {
		if !s.elicitationAnswerSubmitted(pending[index].ID) {
			next = newElicitationDialog(pending[index])
			break
		}
	}
	if (next != nil) != (s.elicitation != nil) {
		s.elicitation = next
	}
}

// reconcileReviewerElicitation reconciles the reviewer form against the
// sidecar's latest pending requests. The primary projection intentionally
// cannot do this because reviewer requests are kept in a different stream.
func (s *ChatState) reconcileReviewerElicitation(pending []ReviewerPendingElicitation) {
	s.pruneAnsweredReviewerElicitations(pending)
	if !s.reviewerElicitationOpen() {
		return
	}
	matches := false
	if s.elicitation != nil && !s.reviewerAnswerSubmitted(s.elicitationRole, s.elicitation.request()) {
		for _, candidate := range pending {
			if optionalStringEqual(candidate.Role, s.elicitationRole) && candidate.Request.Equal(s.elicitation.request()) {
				matches = true
				break
			}
		}
	}
	if !matches {
		s.elicitation = nil
		s.elicitationIsReviewers = false
		s.elicitationRole = nil
		for index := range s.pendingElicitations {
			if !s.elicitationAnswerSubmitted(s.pendingElicitations[index].ID) {
				s.elicitation = newElicitationDialog(s.pendingElicitations[index])
				break
			}
		}
	}
}

// showReviewRoleElicitation puts the reviewer's form on screen, remembering
// its role when present. Turn review has one reviewer role; nil identifies
// the plan reviewer.
//
// The primary's own dialog wins the screen: an answer the planning harness is
// blocked on matters more than one its reviewer is.
func (s *ChatState) showReviewRoleElicitation(role *string, request core.ElicitationRequest) bool {
	if s.elicitation != nil {
		return false
	}
	s.elicitationIsReviewers = true
	s.elicitationRole = role
	s.elicitation = newElicitationDialog(request)
	return true
}

// reviewerElicitationOpen is whether a reviewer's form is currently on
// screen.
func (s *ChatState) reviewerElicitationOpen() bool {
	return s.elicitationIsReviewers && s.elicitation != nil
}

func (s *ChatState) elicitationIdentity() *ElicitationIdentity {
	if s.elicitation == nil {
		return nil
	}
	return &ElicitationIdentity{
		request:      *s.elicitation.request(),
		reviewer:     s.elicitationIsReviewers,
		reviewerRole: s.elicitationRole,
	}
}

func (s *ChatState) elicitationSource() (bool, *string) {
	return s.elicitationIsReviewers, s.elicitationRole
}

func (s *ChatState) pendingReviewerMatches(draft *ChatElicitationDraft) bool {
	if !draft.reviewer {
		return false
	}
	role, hasRole := draft.ReviewerRole()
	for index := range s.turnReviews {
		for _, pending := range s.turnReviews[index].pendingElicitations() {
			if hasRole && role == pending.Role && pending.Request.Equal(draft.request()) {
				return true
			}
		}
	}
	return false
}

// ElicitationDrafts is the form recovery snapshots owned by this composer,
// including parked results. Take one before this chat is replaced by another
// session; the snapshot carries reviewer routing metadata as well as the form
// values, because those answers do not all go to the primary agent.
func (s *ChatState) ElicitationDrafts() []ChatElicitationDraft {
	var drafts []ChatElicitationDraft
	if draft := s.elicitationDraft(); draft != nil {
		drafts = append(drafts, *draft)
	}
	return append(drafts, s.deferredFormResultDrafts()...)
}

func (s *ChatState) elicitationDraft() *ChatElicitationDraft {
	if s.elicitation == nil {
		return nil
	}
	return &ChatElicitationDraft{
		form:         s.elicitation.draft(),
		reviewer:     s.elicitationIsReviewers,
		reviewerRole: s.elicitationRole,
	}
}

// restoreElicitationDraft restores a matching snapshot onto the currently
// pending request. A request must already be present in the newly attached
// projection; this prevents a late attach or an externally answered form from
// reviving a stale draft.
func (s *ChatState) restoreElicitationDraft(draft ChatElicitationDraft) bool {
	if s.elicitation == nil {
		return false
	}
	request := *s.elicitation.request()
	reviewer, role := s.elicitationSource()
	if reviewer != draft.reviewer || !optionalStringEqual(role, draft.reviewerRole) {
		return false
	}
	dialog := elicitationDialogFromDraft(request, draft.form)
	if dialog == nil {
		return false
	}
	s.elicitation = dialog
	s.elicitationIsReviewers = draft.reviewer
	s.elicitationRole = draft.reviewerRole
	return true
}

func (s *ChatState) restoreFailedReviewerElicitation(draft ChatElicitationDraft, err string) bool {
	if !s.pendingReviewerMatches(&draft) {
		return true
	}
	current := s.elicitationIdentity()
	matches := current != nil && current.equal(draft.identity())
	if s.elicitation != nil && !matches {
		// Another form owns focus. Keep the whole result with its draft,
		// rather than losing it or replacing the visible question.
		parked := draft
		s.deferredFormResults = append(s.deferredFormResults, chatRemoteResultReviewerAnswer{
			Draft: &parked,
			Err:   errors.New(err),
		})
		return false
	}
	if s.elicitation == nil {
		s.showReviewRoleElicitation(draft.reviewerRole, *draft.request())
	}
	s.restoreElicitationDraft(draft)
	if s.elicitation != nil {
		s.elicitation.setResponseError(l10n.F("Answer was not sent: %s", err))
	}
	return true
}

func (s *ChatState) restoreFailedElicitation(request core.ElicitationRequest, err string) {
	if !containsElicitationRequest(s.pendingElicitations, &request) {
		return
	}
	s.restoreElicitation(request)
	if reviewer, role := s.elicitationSource(); !reviewer && role == nil &&
		s.elicitation != nil && s.elicitation.request().Equal(&request) {
		s.elicitation.setResponseError(err)
	}
}

func (s *ChatState) restoreElicitation(request core.ElicitationRequest) {
	if s.elicitation == nil {
		s.elicitation = newElicitationDialog(request)
	}
}

// boundedEntries is the tail of the entries bounded for the dashboard. Only
// tests use this.
func (s *ChatState) boundedEntries(maximumEntries, maximumBytes int) []core.ChatEntry {
	start := max(s.entries.Len()-maximumEntries, 0)
	entries := make([]core.ChatEntry, 0, s.entries.Len()-start)
	for _, entry := range s.entries.Range(start, s.entries.Len()) {
		entries = append(entries, entry.BoundedForDashboard())
	}
	for len(entries) > 1 {
		body, err := json.Marshal(entries)
		if err != nil || len(body) <= maximumBytes {
			break
		}
		entries = entries[1:]
	}
	return entries
}

func planControlErrorMessage(err core.PlanControlError) string {
	switch err {
	case core.PlanControlErrorCodexIncompatible:
		return l10n.T("This Codex ACP version does not expose collaboration_mode with plan/default values.")
	case core.PlanControlErrorGrokIncompatible:
		return l10n.T("This Grok Build version does not expose compatible plan/default modes.")
	case core.PlanControlErrorIncompatible:
		return l10n.T("This ACP harness does not expose compatible plan/default modes.")
	}
	panic(fmt.Sprintf("unclassified PlanControlError %d", err))
}

func isCompactionArtifact(payload json.RawMessage) bool {
	var object map[string]json.RawMessage
	_ = json.Unmarshal(payload, &object)
	update := object
	if inner, ok := object["update"]; ok {
		update = nil
		_ = json.Unmarshal(inner, &update)
	}
	var kind string
	if raw, ok := update["sessionUpdate"]; ok && json.Unmarshal(raw, &kind) == nil {
		switch kind {
		case "compaction", "context_compaction", "compaction_summary":
			return true
		}
	}
	_, encrypted := update["encrypted_content"]
	_, encryptedCamel := update["encryptedContent"]
	return encrypted || encryptedCamel
}

// normalizeKey folds raw control characters and uppercase letters into the
// key and modifiers the bindings match on.
//
// Only character keys are folded. Bubble Tea gives Tab, Enter, Escape and
// Backspace the control codes crossterm reports as their own KeyCodes, so
// those are not characters here.
func normalizeKey(code rune, modifiers tea.KeyMod) (rune, tea.KeyMod) {
	if !keyCodeIsCharacter(code) {
		return code, modifiers
	}
	if modifiers == 0 && code >= 1 && code <= 26 {
		return code - 1 + 'a', modifiers | tea.ModCtrl
	}
	if code >= 'A' && code <= 'Z' {
		modifiers |= tea.ModShift
		if modifiers&(tea.ModCtrl|tea.ModAlt|tea.ModSuper) != 0 {
			return code - 'A' + 'a', modifiers
		}
	}
	return code, modifiers
}

// keyCodeIsCharacter is whether a Bubble Tea key code is crossterm's
// KeyCode::Char rather than a named key.
func keyCodeIsCharacter(code rune) bool {
	switch code {
	case tea.KeyTab, tea.KeyEnter, tea.KeyEscape, tea.KeyBackspace:
		return false
	}
	return code >= 0 && code < tea.KeyExtended
}

func queuedPromptPreview(prompt string) string {
	const width = 72
	collapsed := strings.Join(strings.Fields(prompt), " ")
	if utf8.RuneCountInString(collapsed) <= width {
		return collapsed
	}
	return string([]rune(collapsed)[:width-1]) + "…"
}

func materializedContentPrompt(content []any) (PromptPayload, bool) {
	payload := PromptPayloadText("")
	unsupported := false
	for _, value := range content {
		var block unstable.ContentBlock
		encoded, err := json.Marshal(value)
		if err == nil {
			err = json.Unmarshal(encoded, &block)
		}
		switch {
		case err == nil && block.Image != nil:
			var image ClipboardImage
			reference, referenceErr := core.ImageReference(block.Image)
			switch {
			case referenceErr != nil:
				err = referenceErr
			case reference != nil:
				image, err = ClipboardImageFromReference(*reference)
			default:
				image, err = ClipboardImageFromBase64(block.Image.Data, block.Image.MimeType)
			}
			if err != nil {
				unsupported = true
				continue
			}
			number := uint64(len(payload.Images)) + 1
			insertImage(&payload.Text, &payload.Images, &payload.Files, len(payload.Text), number, image)
		case err == nil && block.ResourceLink != nil:
			reference, referenceErr := core.FileReference(block.ResourceLink)
			if referenceErr != nil || reference == nil {
				unsupported = true
				continue
			}
			file, fileErr := AttachedFileFromReference(*reference)
			if fileErr != nil {
				unsupported = true
				continue
			}
			number := uint64(len(payload.Files)) + 1
			insertFile(&payload.Text, &payload.Images, &payload.Files, len(payload.Text), number, file)
		case err == nil && block.Text != nil:
			payload.Text += block.Text.Text
		default:
			if text, ok := value.(string); ok {
				payload.Text += text
			} else {
				unsupported = true
			}
		}
	}
	return payload, unsupported
}

func promptContentBlocks(text string, images []PromptImage, files []PromptFile) []any {
	payload := PromptPayload{Text: text, Images: slices.Clone(images), Files: slices.Clone(files)}
	blocks := payload.ContentBlocks()
	values := make([]any, 0, len(blocks))
	for _, block := range blocks {
		encoded, err := json.Marshal(block)
		if err != nil {
			panic(fmt.Sprintf("ACP content serializes: %v", err))
		}
		var value any
		if err := json.Unmarshal(encoded, &value); err != nil {
			panic(fmt.Sprintf("ACP content serializes: %v", err))
		}
		values = append(values, value)
	}
	return values
}

// NoticeMinimumDisplay is how long a notice is guaranteed on screen before an
// unrelated key press may dismiss it. Background failures report through
// this bar and nowhere else, so a keystroke that races one must not wipe it
// unread.
const NoticeMinimumDisplay = 4 * time.Second

// NoticeID names one report on a notifications bar. The operation that set the
// notice holds it, and only it can clear or replace that notice; text cannot
// name a notice, because two operations of one kind write the same text. Zero
// names none.
type NoticeID uint64

// Notice is the notice on the bar.
type Notice struct {
	names     []noticeNameSpan
	id        NoticeID
	text      string
	setAt     time.Time
	protected bool
}

// NoticeHistory is how many past notices the log keeps.
const NoticeHistory = 30

// NoticeRecord is one notice as the log remembers it.
type NoticeRecord struct {
	Text string
	At   time.Time
	// Failure is whether it was a failure, which the log draws in the warning
	// color.
	Failure bool
	// key is the daemon event the notice reports, zero for none.
	key NoticeKey
}

// NoticeKey names the daemon event a notice reports: the daemon incarnation
// that published it and the id it has there. The log keeps one entry per
// event, however the notice is worded each time it is shown, and one per
// event though two have the same text. The zero key names none.
type NoticeKey struct {
	Incarnation string
	ID          uint64
}

// Valid reports whether k names an event. Daemons number their notices from
// one.
func (k NoticeKey) Valid() bool {
	return k.ID != 0
}

// NoticeSlot is the shared state behind Notices.
type NoticeSlot struct {
	notice *Notice
	// lastID is the newest id given out; ids are never used again.
	lastID            NoticeID
	persistentFailure *string
	standingWarning   *string
	// generation is bumped when the displayed text or the log changes, so a
	// dirty-gated renderer can tell without keeping a copy of either.
	generation uint64
	// history is the last NoticeHistory notices, oldest first, so a burst of
	// background failures that overwrote each other can still be read.
	history []NoticeRecord
	// stackedFailures is failures that arrived while an earlier failure was
	// still protected on the bar; the bar names their count until it is
	// cleared or dismissed.
	stackedFailures int
}

// holds reports whether the notice id names is still the one on the bar.
func (s *NoticeSlot) holds(id NoticeID) bool {
	return id != 0 && s.notice != nil && s.notice.id == id
}

func (s *NoticeSlot) nextID() NoticeID {
	s.lastID++
	return s.lastID
}

// record adds text reporting the event key names to the log, unless the log
// still holds that event. Text that reports no event is added unless it
// repeats the newest entry, which reports none either. An open log shows it.
func (s *NoticeSlot) record(text string, key NoticeKey, at time.Time, failure bool) {
	if key.Valid() {
		if slices.ContainsFunc(s.history, func(entry NoticeRecord) bool { return entry.key == key }) {
			return
		}
	} else if len(s.history) > 0 {
		if newest := s.history[len(s.history)-1]; !newest.key.Valid() && newest.Text == text {
			return
		}
	}
	s.history = append(s.history, NoticeRecord{Text: text, At: at, Failure: failure, key: key})
	if excess := len(s.history) - NoticeHistory; excess > 0 {
		s.history = slices.Delete(s.history, 0, excess)
	}
	s.generation++
}

// write puts notice on the bar, or empties it for nil. The caller logs it.
func (s *NoticeSlot) write(notice *Notice) {
	if notice == nil {
		s.stackedFailures = 0
	}
	var currentText, nextText *string
	if s.notice != nil {
		currentText = &s.notice.text
	}
	if notice != nil {
		nextText = &notice.text
	}
	displayedTextChanged := !optionalStringEqual(currentText, nextText)
	if !displayedTextChanged && notice != nil && s.notice != nil {
		displayedTextChanged = !slices.Equal(s.notice.names, notice.names)
	}
	s.notice = notice
	if displayedTextChanged {
		s.generation++
	}
}

// Notices is the one-line notifications bar shared by every view. Copies
// share the same underlying slot; the latest notice wins and a clear in one
// view clears it for all. An operation that later withdraws or updates its
// notice names it by the NoticeID that Set returned. Make one with NewNotices
// (Rust's Default).
//
// Each notice carries the time it was set. That is what lets an incidental
// key press dismiss a notice the user has had a chance to read while leaving
// a fresh one standing. The bar reads that time and every later one from its
// own clock, so callers never supply a time to compare with it.
type Notices struct {
	shared *noticesShared
}

type noticesShared struct {
	now  func() time.Time
	mu   sync.Mutex
	slot NoticeSlot
}

// NewNotices is a fresh, empty notifications bar on the real clock.
func NewNotices() Notices {
	return NewNoticesWithClock(time.Now)
}

// NewNoticesWithClock is a fresh, empty notifications bar that reads the time
// from now, or from the real clock when now is nil. Background work reports
// here too, so now must be safe to call from any goroutine.
func NewNoticesWithClock(now func() time.Time) Notices {
	if now == nil {
		now = time.Now
	}
	return Notices{shared: &noticesShared{now: now}}
}

// Now reads the clock that stamps this bar's notices, for showing how old a
// NoticeRecord is. A zero Notices has no bar and reads the real clock.
func (n Notices) Now() time.Time {
	if n.shared == nil || n.shared.now == nil {
		return time.Now()
	}
	return n.shared.now()
}

// Set sets the notice, replacing whatever is showing. Sanitizes the text so
// escape sequences or stray carriage returns from background work cannot
// corrupt the footer row.
//
// It returns the new notice's id, or zero when a fresh failure keeps the bar.
// The notice then goes to the log only.
func (n Notices) Set(notice string, names ...SessionName) NoticeID {
	return n.setWithLog(notice, notice, NoticeKey{}, names)
}

// SetWithLog is Set for a notice reporting the daemon event key names (zero
// for none) that the log words in full as logged, while the one-row bar shows
// notice: what the bar leaves out so its message fits, such as the session a
// daemon notice is about, Recent messages still says. Showing an event again
// puts it on the bar; the log gets it only when it no longer holds it.
func (n Notices) SetWithLog(notice, logged string, key NoticeKey) NoticeID {
	return n.setWithLog(notice, logged, key, nil)
}

func (n Notices) setWithLog(notice, logged string, key NoticeKey, names []SessionName) NoticeID {
	text, loggedText := core.SanitizeTerminalLine(notice), core.SanitizeTerminalLine(logged)
	slot, unlock := n.lock()
	defer unlock()
	now := n.Now()
	slot.record(loggedText, key, now, false)
	if slot.notice != nil && slot.notice.protected && now.Sub(slot.notice.setAt) < NoticeMinimumDisplay {
		return 0
	}
	id := slot.nextID()
	slot.write(&Notice{id: id, text: text, names: noticeNameSpans(text, names), setAt: now})
	return id
}

// SetFailure sets a failure notice that routine background updates cannot
// replace before it has been readable for NoticeMinimumDisplay. A newer
// failure still replaces it immediately.
func (n Notices) SetFailure(notice string, names ...SessionName) {
	text := core.SanitizeTerminalLine(notice)
	slot, unlock := n.lock()
	defer unlock()
	// A failure landing on a failure the person has not had time to read:
	// keep the newest visible and say how many there were.
	stacking := slot.notice != nil && slot.notice.protected &&
		n.Now().Sub(slot.notice.setAt) < NoticeMinimumDisplay && slot.notice.text != text
	if stacking {
		slot.stackedFailures = max(slot.stackedFailures, 1) + 1
	} else {
		slot.stackedFailures = 1
	}
	now := n.Now()
	// The log keeps the plain text; only the bar carries the count.
	slot.record(text, NoticeKey{}, now, true)
	shown := text
	if stacked := slot.stackedFailures; stacked > 1 {
		shown = l10n.F("%d failures · latest: %s", stacked, text)
	}
	slot.write(&Notice{id: slot.nextID(), text: shown, names: noticeNameSpans(shown, names), setAt: now, protected: true})
}

// History is the notices seen so far, newest first, for the log overlay.
func (n Notices) History() []NoticeRecord {
	slot, unlock := n.lock()
	defer unlock()
	history := make([]NoticeRecord, 0, len(slot.history))
	for index := len(slot.history) - 1; index >= 0; index-- {
		history = append(history, slot.history[index])
	}
	return history
}

// Replace changes the text of the notice id names, so an operation can turn its
// own "in progress" notice into a result. It does nothing and returns false
// once anything else has taken or cleared the bar. The notice keeps its id. New
// text is a new report, so it starts its own display period; the text already
// shown does not.
func (n Notices) Replace(id NoticeID, replacement string, names ...SessionName) bool {
	slot, unlock := n.lock()
	defer unlock()
	if !slot.holds(id) {
		return false
	}
	text := core.SanitizeTerminalLine(replacement)
	spans := noticeNameSpans(text, names)
	if text != slot.notice.text {
		now := n.Now()
		slot.record(text, NoticeKey{}, now, false)
		slot.write(&Notice{id: id, text: text, names: spans, setAt: now})
	} else if !slices.Equal(slot.notice.names, spans) {
		slot.notice.names = spans
		slot.generation++
	}
	return true
}

// Clear withdraws the notice id names, however recent it is. It returns false
// and leaves the bar alone once anything else has taken or cleared it.
func (n Notices) Clear(id NoticeID) bool {
	slot, unlock := n.lock()
	defer unlock()
	if !slot.holds(id) {
		return false
	}
	slot.write(nil)
	return true
}

// Expire withdraws the notice id names once it has been showing for display.
// Returns whether it did. A notice that a persistent failure covers is not
// showing.
func (n Notices) Expire(id NoticeID, display time.Duration) bool {
	slot, unlock := n.lock()
	defer unlock()
	if !slot.holds(id) || slot.persistentFailure != nil || n.Now().Sub(slot.notice.setAt) < display {
		return false
	}
	slot.write(nil)
	return true
}

// ClearAny clears the transient notice whoever set it. It is for a person who asks
// for that, and for a bar with a single owner, such as a chat's own feedback
// row. An operation that ends uses Clear with its own notice; a key press that
// merely happened to arrive uses Dismiss.
func (n Notices) ClearAny() {
	slot, unlock := n.lock()
	defer unlock()
	if slot.notice != nil {
		slot.write(nil)
	}
}

// Dismiss clears the notice if it has been showing for at least
// NoticeMinimumDisplay. Returns whether the bar is clear afterwards, so a
// caller can tell a survivor from a dismissal.
func (n Notices) Dismiss() bool {
	slot, unlock := n.lock()
	defer unlock()
	if slot.persistentFailure != nil {
		return false
	}
	if slot.notice != nil {
		if n.Now().Sub(slot.notice.setAt) < NoticeMinimumDisplay {
			return false
		}
		slot.write(nil)
	}
	return slot.standingWarning == nil
}

// Current is the current notice, if any.
func (n Notices) Current() (string, bool) {
	text, _, ok := n.current()
	return text, ok
}

// Fitted measures the same notice as Current for a one-line footer.
// The log retains the original wording across resizes.
func (n Notices) Fitted(width int, hint string) (string, bool) {
	text, spans, ok := n.current()
	if !ok {
		return "", false
	}
	return fitNoticeNames(text, spans, width, hint), true
}

func (n Notices) current() (string, []noticeNameSpan, bool) {
	slot, unlock := n.lock()
	defer unlock()
	if slot.persistentFailure != nil {
		return *slot.persistentFailure, nil, true
	}
	if slot.notice != nil {
		return slot.notice.text, slot.notice.names, true
	}
	if slot.standingWarning != nil {
		return *slot.standingWarning, nil, true
	}
	return "", nil, false
}

// Shown returns the visible transient notice with its id, or zero if none.
func (n Notices) Shown() (NoticeID, string) {
	slot, unlock := n.lock()
	defer unlock()
	if slot.persistentFailure != nil || slot.notice == nil {
		return 0, ""
	}
	return slot.notice.id, slot.notice.text
}

// SetPersistentFailure keeps a continuing feed failure visible until its
// owner reports recovery (nil). Transient notices remain available after
// recovery and in the notice log.
func (n Notices) SetPersistentFailure(err *string) {
	slot, unlock := n.lock()
	defer unlock()
	if slot.persistentFailure != nil && err == nil && slot.notice != nil {
		// The covered notice is readable from now on.
		slot.notice.setAt = n.Now()
	}
	slot.setContinuing(&slot.persistentFailure, err, n.Now)
}

// SetStandingWarning shows a warning whenever the bar has no other notice.
// Only its owner clears it, by reporting recovery (nil).
func (n Notices) SetStandingWarning(warning *string) {
	slot, unlock := n.lock()
	defer unlock()
	slot.setContinuing(&slot.standingWarning, warning, n.Now)
}

func (s *NoticeSlot) setContinuing(current **string, message *string, now func() time.Time) {
	if message != nil {
		text := core.SanitizeTerminalLine(*message)
		message = &text
	}
	if optionalStringEqual(*current, message) {
		return
	}
	if message != nil {
		s.history = append(s.history, NoticeRecord{Text: *message, At: now(), Failure: true})
		if excess := len(s.history) - NoticeHistory; excess > 0 {
			s.history = slices.Delete(s.history, 0, excess)
		}
	}
	*current = message
	s.generation++
}

// Generation counts changes to the shared slot's text and log. A renderer
// that records this with each frame can tell that either changed since it
// last drew, which is what keeps a notice set by background work from being
// missed by a dirty-gated draw.
func (n Notices) Generation() uint64 {
	slot, unlock := n.lock()
	defer unlock()
	return slot.generation
}

func (n Notices) lock() (*NoticeSlot, func()) {
	n.shared.mu.Lock()
	return &n.shared.slot, n.shared.mu.Unlock
}

// TurnBandColor: active work and ready sessions share the terminal's
// semantic palette.
func TurnBandColor(turnInFlight bool) Color {
	if turnInFlight {
		return ThemePalette().Accent
	}
	return ThemePalette().Success
}

// turnStartedAtEpochSeconds is when the session's current turn started, in
// epoch seconds. Nil means no turn is in flight.
func turnStartedAtEpochSeconds(execution core.MaterializedExecutionState) *uint64 {
	running, ok := execution.(core.MaterializedExecutionStateRunning)
	if !ok || running.StartedAtMs < 0 {
		return nil
	}
	seconds := uint64(running.StartedAtMs) / 1_000
	return &seconds
}
