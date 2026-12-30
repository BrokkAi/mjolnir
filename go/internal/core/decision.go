package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

type DecisionCardStatus string

const (
	DecisionCardStatusOpen      DecisionCardStatus = "open"
	DecisionCardStatusAnswered  DecisionCardStatus = "answered"
	DecisionCardStatusWithdrawn DecisionCardStatus = "withdrawn"
)

type DecisionCardKind string

const (
	// DecisionCardKindDecision is the default agent-authored Decision Card
	// (omitted on the wire for backward compatibility with Slice 1).
	DecisionCardKindDecision DecisionCardKind = ""
	// DecisionCardKindReviewCheckin is a reviewhost-owned Round-3 design-
	// fragility check-in card bound to (session_id, review_root, review_round).
	DecisionCardKindReviewCheckin DecisionCardKind = "review_checkin"
)

type DecisionResponseKind string

const (
	DecisionResponseKindOption  DecisionResponseKind = "option"
	DecisionResponseKindNote    DecisionResponseKind = "note"
	DecisionResponseKindDismiss DecisionResponseKind = "dismiss"
)

type DecisionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Consequence string `json:"consequence,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}
type DecisionQA struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Citation string `json:"citation,omitempty"`
}

//sumtype:decl
type DecisionEvidenceBlock interface{ isDecisionEvidenceBlock() }
type DecisionEvidenceTable struct {
	Title   string     `json:"title,omitempty"`
	Headers []string   `json:"headers"`
	Rows    [][]string `json:"rows"`
	Note    string     `json:"note,omitempty"`
}
type DecisionEvidenceMarkdown struct {
	Title string `json:"title,omitempty"`
	Text  string `json:"text"`
}

// DecisionImageRef names an image file in the session's working directory.
// ArtifactID is the daemon's name for the copy it keeps; an agent never
// supplies it.
type DecisionImageRef struct {
	Path       string `json:"path"`
	Label      string `json:"label,omitempty"`
	ArtifactID string `json:"artifact_id,omitempty"`
}

// UnmarshalJSON refuses members the reference does not define, as the
// evidence block that holds it does.
func (r *DecisionImageRef) UnmarshalJSON(data []byte) error {
	type plain DecisionImageRef
	return transcriptStrictDecode(data, (*plain)(r), true)
}

type DecisionEvidenceImage struct {
	Title      string `json:"title,omitempty"`
	Path       string `json:"path"`
	Label      string `json:"label,omitempty"`
	ArtifactID string `json:"artifact_id,omitempty"`
}

// Ref is the image the block shows.
func (b DecisionEvidenceImage) Ref() DecisionImageRef {
	return DecisionImageRef{Path: b.Path, Label: b.Label, ArtifactID: b.ArtifactID}
}

type DecisionEvidenceImagePair struct {
	Title string           `json:"title,omitempty"`
	Left  DecisionImageRef `json:"left"`
	Right DecisionImageRef `json:"right"`
}

func (DecisionEvidenceTable) isDecisionEvidenceBlock()     {}
func (DecisionEvidenceMarkdown) isDecisionEvidenceBlock()  {}
func (DecisionEvidenceImage) isDecisionEvidenceBlock()     {}
func (DecisionEvidenceImagePair) isDecisionEvidenceBlock() {}
func (b DecisionEvidenceTable) MarshalJSON() ([]byte, error) {
	type plain DecisionEvidenceTable
	return transcriptMarshalTagged("type", "table", plain(b))
}
func (b DecisionEvidenceMarkdown) MarshalJSON() ([]byte, error) {
	type plain DecisionEvidenceMarkdown
	return transcriptMarshalTagged("type", "markdown", plain(b))
}

func (b DecisionEvidenceImage) MarshalJSON() ([]byte, error) {
	type plain DecisionEvidenceImage
	return transcriptMarshalTagged("type", "image", plain(b))
}
func (b DecisionEvidenceImagePair) MarshalJSON() ([]byte, error) {
	type plain DecisionEvidenceImagePair
	return transcriptMarshalTagged("type", "image_pair", plain(b))
}

// DecodeDecisionEvidence decodes the tagged evidence array used by cards and appends.
func DecodeDecisionEvidence(data []byte) ([]DecisionEvidenceBlock, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	var out []DecisionEvidenceBlock
	for _, item := range raw {
		var tag struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(item, &tag); err != nil {
			return nil, err
		}
		switch tag.Type {
		case "table":
			var v DecisionEvidenceTable
			if err := transcriptStrictDecode(item, &v, true, "type"); err != nil {
				return nil, err
			}
			out = append(out, v)
		case "markdown":
			var v DecisionEvidenceMarkdown
			if err := transcriptStrictDecode(item, &v, true, "type"); err != nil {
				return nil, err
			}
			out = append(out, v)
		case "image":
			var v DecisionEvidenceImage
			if err := transcriptStrictDecode(item, &v, true, "type"); err != nil {
				return nil, err
			}
			out = append(out, v)
		case "image_pair":
			var v DecisionEvidenceImagePair
			if err := transcriptStrictDecode(item, &v, true, "type"); err != nil {
				return nil, err
			}
			out = append(out, v)
		default:
			return nil, fmt.Errorf("unknown decision evidence type %q", tag.Type)
		}
	}
	return out, nil
}

// DecisionArtifactStatus is where the daemon's copy of an image stands.
type DecisionArtifactStatus string

const (
	DecisionArtifactStatusPending DecisionArtifactStatus = "pending"
	DecisionArtifactStatusReady   DecisionArtifactStatus = "ready"
	DecisionArtifactStatusFailed  DecisionArtifactStatus = "failed"
)

// DecisionArtifact is the metadata of the daemon's copy of one image a card
// shows, in creation order. The bytes are served by the artifact route, never
// carried on the card.
type DecisionArtifact struct {
	ArtifactID string                 `json:"artifact_id"`
	Status     DecisionArtifactStatus `json:"status"`
	MimeType   string                 `json:"mime_type,omitempty"`
	Width      int                    `json:"width,omitempty"`
	Height     int                    `json:"height,omitempty"`
	Error      string                 `json:"error,omitempty"`
}

// DecisionArtifactSource is an image the daemon is to copy: the ID it gave
// the reference and the path the agent wrote.
type DecisionArtifactSource struct{ ArtifactID, Path string }

// AssignDecisionArtifactIDs returns evidence with an ID on every image
// reference, and the references that got one, in order. held is how many
// images the card already has. The caller's slice is left as it was.
func AssignDecisionArtifactIDs(decisionID string, held int, evidence []DecisionEvidenceBlock) ([]DecisionEvidenceBlock, []DecisionArtifactSource) {
	out := slices.Clone(evidence)
	var sources []DecisionArtifactSource
	assign := func(ref *DecisionImageRef) {
		held++
		ref.ArtifactID = fmt.Sprintf("%s-a%d", decisionID, held)
		sources = append(sources, DecisionArtifactSource{ArtifactID: ref.ArtifactID, Path: ref.Path})
	}
	for i, block := range out {
		switch block := block.(type) {
		case DecisionEvidenceImage:
			ref := block.Ref()
			assign(&ref)
			block.ArtifactID = ref.ArtifactID
			out[i] = block
		case DecisionEvidenceImagePair:
			assign(&block.Left)
			assign(&block.Right)
			out[i] = block
		case DecisionEvidenceTable, DecisionEvidenceMarkdown:
			// no image to name
		}
	}
	return out, sources
}

type DecisionUserQuestion struct {
	Question  string `json:"question"`
	AskedAtMs int64  `json:"asked_at_ms"`
}
type DecisionCard struct {
	UserQuestions  []DecisionUserQuestion  `json:"user_questions,omitempty"`
	Kind           DecisionCardKind        `json:"kind,omitempty"`
	ReviewRoot     string                  `json:"review_root,omitempty"`
	ReviewRound    uint32                  `json:"review_round,omitempty"`
	ReviewID       string                  `json:"review_id,omitempty"`
	DecisionID     string                  `json:"decision_id"`
	SessionID      string                  `json:"session_id"`
	Status         DecisionCardStatus      `json:"status"`
	CreatedAtMs    int64                   `json:"created_at_ms"`
	UpdatedAtMs    int64                   `json:"updated_at_ms"`
	ResolvedAtMs   *int64                  `json:"resolved_at_ms,omitempty"`
	ResponseKind   DecisionResponseKind    `json:"response_kind,omitempty"`
	ChosenOptionID string                  `json:"chosen_option_id,omitempty"`
	ResponseNote   string                  `json:"response_note,omitempty"`
	Headline       string                  `json:"headline"`
	Recommendation string                  `json:"recommendation,omitempty"`
	Summary        string                  `json:"summary,omitempty"`
	Options        []DecisionOption        `json:"options"`
	Evidence       []DecisionEvidenceBlock `json:"evidence,omitempty"`
	ContextQA      []DecisionQA            `json:"context_qa,omitempty"`
	// Artifacts is the metadata of the copies of the card's images, set by
	// the store; the evidence names them by ArtifactID.
	Artifacts []DecisionArtifact `json:"artifacts,omitempty"`
}

// Drawn is the card as a terminal draws it: SanitizeTerminalText removes
// escape sequences and other draw controls from every text a person reads.
// An agent wrote those texts (the user's own questions too may be pasted),
// and a sequence's payload would otherwise draw as visible text or reorder
// what the person reads. IDs stay as received: they are answers and keys,
// not labels. So does the review root: it is the path of a review chain, not
// text an agent writes, and its header shows its name with VisiblePath,
// which escapes rather than deletes so the name still names one directory.
// The card itself stays raw, because the daemon and `mj api` serve it as
// written.
func (c *DecisionCard) Drawn() DecisionCard {
	drawn := *c
	drawn.ResponseNote = SanitizeTerminalText(c.ResponseNote)
	drawn.Headline = SanitizeTerminalText(c.Headline)
	drawn.Recommendation = SanitizeTerminalText(c.Recommendation)
	drawn.Summary = SanitizeTerminalText(c.Summary)
	drawn.UserQuestions = slices.Clone(c.UserQuestions)
	for i := range drawn.UserQuestions {
		drawn.UserQuestions[i].Question = SanitizeTerminalText(drawn.UserQuestions[i].Question)
	}
	drawn.Options = slices.Clone(c.Options)
	for i := range drawn.Options {
		option := &drawn.Options[i]
		option.Label = SanitizeTerminalText(option.Label)
		option.Consequence = SanitizeTerminalText(option.Consequence)
	}
	drawn.Evidence = slices.Clone(c.Evidence)
	for i, block := range drawn.Evidence {
		switch block := block.(type) {
		case DecisionEvidenceTable:
			block.Title = SanitizeTerminalText(block.Title)
			block.Headers = sanitizeTerminalTexts(block.Headers)
			block.Rows = slices.Clone(block.Rows)
			for row := range block.Rows {
				block.Rows[row] = sanitizeTerminalTexts(block.Rows[row])
			}
			block.Note = SanitizeTerminalText(block.Note)
			drawn.Evidence[i] = block
		case DecisionEvidenceMarkdown:
			block.Title = SanitizeTerminalText(block.Title)
			block.Text = SanitizeTerminalText(block.Text)
			drawn.Evidence[i] = block
		case DecisionEvidenceImage:
			block.Title = SanitizeTerminalText(block.Title)
			block.Label = SanitizeTerminalText(block.Label)
			drawn.Evidence[i] = block
		case DecisionEvidenceImagePair:
			block.Title = SanitizeTerminalText(block.Title)
			block.Left.Label = SanitizeTerminalText(block.Left.Label)
			block.Right.Label = SanitizeTerminalText(block.Right.Label)
			drawn.Evidence[i] = block
		}
	}
	drawn.Artifacts = slices.Clone(c.Artifacts)
	for i := range drawn.Artifacts {
		drawn.Artifacts[i].Error = SanitizeTerminalText(drawn.Artifacts[i].Error)
	}
	drawn.ContextQA = slices.Clone(c.ContextQA)
	for i := range drawn.ContextQA {
		qa := &drawn.ContextQA[i]
		qa.Question = SanitizeTerminalText(qa.Question)
		qa.Answer = SanitizeTerminalText(qa.Answer)
		qa.Citation = SanitizeTerminalText(qa.Citation)
	}
	return drawn
}

func sanitizeTerminalTexts(texts []string) []string {
	sanitized := slices.Clone(texts)
	for i := range sanitized {
		sanitized[i] = SanitizeTerminalText(sanitized[i])
	}
	return sanitized
}

func (p DecisionProposalInput) IsReviewCheckin() bool {
	return p.ReviewCheckin || strings.TrimSpace(p.ReviewRoot) != ""
}

// IsReviewCheckin reports whether this card is owned by reviewhost for a
// Round-3 design-fragility check-in gate.
func (c DecisionCard) IsReviewCheckin() bool {
	return c.Kind == DecisionCardKindReviewCheckin
}

// InvalidDecisionResponse is an answer to a decision card that the card does
// not accept. The HTTP surface answers it as a bad request; it reads the
// type, never the sentence.
type InvalidDecisionResponse string

func (e InvalidDecisionResponse) Error() string { return string(e) }

func ValidateDecisionResponse(c DecisionCard, kind DecisionResponseKind, optionID, note string, resolvedAtMs int64) (MailboxEvent, error) {
	switch kind {
	case DecisionResponseKindOption:
		found := false
		for _, o := range c.Options {
			if o.ID == optionID {
				found = true
				break
			}
		}
		if !found {
			return MailboxEvent{}, InvalidDecisionResponse("invalid option")
		}
	case DecisionResponseKindNote:
		if optionID != "" || strings.TrimSpace(note) == "" {
			return MailboxEvent{}, InvalidDecisionResponse("invalid note")
		}
	case DecisionResponseKindDismiss:
		if c.IsReviewCheckin() {
			return MailboxEvent{}, InvalidDecisionResponse("invalid dismissal: review check-in cards cannot be dismissed")
		}
		if optionID != "" || note != "" {
			return MailboxEvent{}, InvalidDecisionResponse("invalid dismissal")
		}
	default:
		return MailboxEvent{}, InvalidDecisionResponse("invalid response kind")
	}
	event := DecisionResponseMailboxEvent(c, kind, optionID, note, resolvedAtMs)
	if err := ValidateDecisionResponseBudget(event); err != nil {
		return MailboxEvent{}, err
	}
	return event, nil
}

// decisionHiddenSessionStates are the session states whose open cards are
// not shown.
var decisionHiddenSessionStates = []SessionState{
	SessionStateClosing, SessionStateDestroying, SessionStateDestroyedWithDataLoss,
	SessionStateLost, SessionStateError, SessionStateStartupCleanup,
}

// DecisionHiddenSessionStates is the session states whose open cards are not
// shown.
func DecisionHiddenSessionStates() []SessionState {
	return slices.Clone(decisionHiddenSessionStates)
}

// DecisionSessionVisible is whether the open cards of a session in this state
// are shown: the one rule, for whoever holds the session's record. A card is
// suspended while its session is stopped.
func DecisionSessionVisible(state SessionState, archived bool) bool {
	return !archived && !slices.Contains(decisionHiddenSessionStates, state)
}

// CompareDecisionCards is the display order of two cards: newest first, then
// by decision ID.
func CompareDecisionCards(a, b DecisionCard) int {
	if a.CreatedAtMs != b.CreatedAtMs {
		if a.CreatedAtMs > b.CreatedAtMs {
			return -1
		}
		return 1
	}
	return strings.Compare(a.DecisionID, b.DecisionID)
}

// SortDecisionCards orders cards for display, in place.
func SortDecisionCards(cards []DecisionCard) {
	slices.SortFunc(cards, CompareDecisionCards)
}

// SortedDecisionCards is the cards of m in display order.
func SortedDecisionCards(m SnapshotMap[string, DecisionCard]) []DecisionCard {
	cards := make([]DecisionCard, 0, m.Len())
	for _, card := range m.All() {
		cards = append(cards, *card)
	}
	SortDecisionCards(cards)
	return cards
}

func (c *DecisionCard) UnmarshalJSON(data []byte) error {
	type plain DecisionCard
	var v struct {
		*plain
		Evidence json.RawMessage `json:"evidence"`
	}
	v.plain = (*plain)(c)
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if len(v.Evidence) > 0 {
		var err error
		c.Evidence, err = DecodeDecisionEvidence(v.Evidence)
		return err
	}
	return nil
}

type DecisionProposalInput struct {
	Headline       string                  `json:"headline"`
	Recommendation string                  `json:"recommendation,omitempty"`
	Summary        string                  `json:"summary,omitempty"`
	Options        []DecisionOption        `json:"options"`
	Evidence       []DecisionEvidenceBlock `json:"evidence,omitempty"`
	ContextQA      []DecisionQA            `json:"context_qa,omitempty"`
	ReviewCheckin  bool                    `json:"review_checkin,omitempty"`
	ReviewRoot     string                  `json:"review_root,omitempty"`
}
type DecisionAppendInput struct {
	Evidence  []DecisionEvidenceBlock `json:"evidence,omitempty"`
	ContextQA []DecisionQA            `json:"context_qa,omitempty"`
}

var decisionSlug = regexp.MustCompile(`^[a-zA-Z0-9]+(?:[-_][a-zA-Z0-9]+)*$`)

func ValidateDecisionProposal(p DecisionProposalInput) error {
	if strings.TrimSpace(p.Headline) == "" {
		return fmt.Errorf("headline is required")
	}
	if len(p.Options) < 1 || len(p.Options) > 9 {
		return fmt.Errorf("one to nine options required")
	}
	seen := map[string]bool{}
	for _, o := range p.Options {
		if !decisionSlug.MatchString(o.ID) || seen[o.ID] || strings.TrimSpace(o.Label) == "" {
			return fmt.Errorf("invalid or duplicate option %q", o.ID)
		}
		seen[o.ID] = true
	}
	return ValidateDecisionContext(p.Evidence, p.ContextQA)
}
func ValidateDecisionContext(e []DecisionEvidenceBlock, qa []DecisionQA) error {
	for _, b := range e {
		switch v := b.(type) {
		case DecisionEvidenceTable:
			if len(v.Headers) == 0 {
				return fmt.Errorf("table headers required")
			}
			for _, h := range v.Headers {
				if strings.TrimSpace(h) == "" {
					return fmt.Errorf("empty table header")
				}
			}
			for _, r := range v.Rows {
				if len(r) != len(v.Headers) {
					return fmt.Errorf("table row width mismatch")
				}
			}
		case DecisionEvidenceMarkdown:
			if strings.TrimSpace(v.Text) == "" {
				return fmt.Errorf("markdown text required")
			}
		case DecisionEvidenceImage:
			if err := validateDecisionImageRef(v.Ref()); err != nil {
				return err
			}
		case DecisionEvidenceImagePair:
			if err := validateDecisionImageRef(v.Left); err != nil {
				return err
			}
			if err := validateDecisionImageRef(v.Right); err != nil {
				return err
			}
		default:
			return fmt.Errorf("invalid evidence")
		}
	}
	seen := make(map[string]bool)
	for _, q := range qa {
		id := strings.TrimSpace(q.ID)
		if id != "" {
			if seen[id] {
				return fmt.Errorf("duplicate context_qa id %q", id)
			}
			seen[id] = true
		}
		if strings.TrimSpace(q.Question) == "" || strings.TrimSpace(q.Answer) == "" {
			return fmt.Errorf("question and answer required")
		}
	}
	return nil
}

// validateDecisionImageRef refuses an image without a path, and an artifact ID
// the agent wrote: the daemon alone names its copies.
func validateDecisionImageRef(r DecisionImageRef) error {
	if strings.TrimSpace(r.Path) == "" {
		return fmt.Errorf("image path required")
	}
	if r.ArtifactID != "" {
		return fmt.Errorf("image artifact_id is assigned by the daemon")
	}
	return nil
}

// AssignDecisionQAIDs assigns stable IDs without changing existing or incoming entries.
func AssignDecisionQAIDs(existing, incoming []DecisionQA) ([]DecisionQA, error) {
	seen := make(map[string]bool, len(existing)+len(incoming))
	for _, q := range existing {
		if id := strings.TrimSpace(q.ID); id != "" {
			seen[id] = true
		}
	}
	for _, q := range incoming {
		if id := strings.TrimSpace(q.ID); id != "" {
			if seen[id] {
				return nil, fmt.Errorf("duplicate context_qa id %q", id)
			}
			seen[id] = true
		}
	}
	out := append([]DecisionQA(nil), incoming...)
	next := len(existing) + 1
	for i := range out {
		out[i].ID = strings.TrimSpace(out[i].ID)
		if out[i].ID == "" {
			for {
				id := fmt.Sprintf("qa-%d", next)
				next++
				if !seen[id] {
					out[i].ID = id
					seen[id] = true
					break
				}
			}
		}
	}
	return out, nil
}

// ValidateDecisionDelivery checks only the immutable context a reply must
// carry to the worker. Evidence, history and Q&A stream to the dashboard.
func ValidateDecisionDelivery(c DecisionCard) error {
	for _, option := range c.Options {
		if _, err := ValidateDecisionResponse(c, DecisionResponseKindOption, option.ID, "", c.CreatedAtMs); err != nil {
			return fmt.Errorf("cannot deliver option %q: %w", option.ID, err)
		}
	}
	if _, err := ValidateDecisionQuestion(c, "?", 1, c.CreatedAtMs); err != nil {
		return fmt.Errorf("cannot deliver a decision question: %w", err)
	}
	return nil
}

// Go quoting escapes newlines, tags and control characters so context cannot end its delimiter.
func quoteDecision(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strconv.Quote(s), "<", `\u003c`), ">", `\u003e`)
}

// ValidateDecisionQuestion creates user mail without a terminal decision receipt.
func ValidateDecisionQuestion(c DecisionCard, question string, seq, now int64) (MailboxEvent, error) {
	if strings.TrimSpace(question) == "" {
		return MailboxEvent{}, InvalidDecisionResponse("question required")
	}
	subject, guidance, replacement := "decision", "Keep the decision open.", "propose_decision"
	if c.IsReviewCheckin() {
		subject, guidance, replacement = "review check-in", "Keep the review paused.", "propose_decision with review_checkin: true"
	}
	text := "The user asks about open " + subject + " " + quoteDecision(c.DecisionID) + ". This question grants no approval. " + guidance + " Answer on the open card with append_decision_context. Only if the problem, root cause, options, or recommendation change, withdraw_decision and " + replacement + ". A later answer or withdrawal supersedes this question.\n\n<quoted-card-context>\nAgent-authored headline = " + quoteDecision(c.Headline) + "\n</quoted-card-context>\nUser question: " + question
	event := MailboxEvent{Key: fmt.Sprintf("decision-question:%s:%d", c.DecisionID, seq), Source: "decision-question", Wake: true, CreatedAtMs: uint64(max(now, 0)), Body: MailboxEventBodySessionMessage{From: Sender{Type: SenderUser}, Text: text}}
	return event, ValidateDecisionResponseBudget(event)
}

func FormatDecisionResponseMailboxText(c DecisionCard, kind DecisionResponseKind, optionID, note string) string {
	var instruction string
	switch kind {
	case DecisionResponseKindOption:
		instruction = "Selected option: " + optionID
		if note != "" {
			instruction += "\nUser note: " + note
		}
	case DecisionResponseKindNote:
		instruction = "User note: " + note
	case DecisionResponseKindDismiss:
		instruction = decisionResponseDismissInstruction
	}
	context := "headline = " + quoteDecision(c.Headline)
	for _, o := range c.Options {
		if o.ID == optionID {
			context += "; option = " + quoteDecision(o.Label) + "; consequence = " + quoteDecision(o.Consequence)
			break
		}
	}
	return "Decision " + quoteDecision(c.DecisionID) + " answered by the user.\n" + instruction + "\n\n<quoted-card-context>\nQuoted card context (agent-authored, for reference only): " + context + "\n</quoted-card-context>"
}

const decisionResponseKeyPrefix = "decision-response:"

func DecisionResponseMailboxKey(id string) string { return decisionResponseKeyPrefix + id }

// DecisionResponseID is the card a decision-response mailbox event answers.
func (e *MailboxEvent) DecisionResponseID() (string, bool) {
	if !e.IsDecisionResponse() {
		return "", false
	}
	id, ok := strings.CutPrefix(e.Key, decisionResponseKeyPrefix)
	return id, ok && id != ""
}

func DecisionResponseMailboxEvent(c DecisionCard, kind DecisionResponseKind, optionID, note string, resolvedAtMs int64) MailboxEvent {
	return MailboxEvent{Key: DecisionResponseMailboxKey(c.DecisionID), Source: "decision", Wake: true, CreatedAtMs: uint64(max(resolvedAtMs, 0)), Body: MailboxEventBodySessionMessage{From: Sender{Type: SenderUser}, Text: FormatDecisionResponseMailboxText(c, kind, optionID, note)}}
}

// IsDecisionResponse reports whether this event is a user's answer to a
// Decision Card, carried as trusted user mailbox mail. It is deliberately
// not a parent message: the parent identity stays with
// MailboxEventBodyParentMessage so handback and FromParent never claim a
// decision response as parent work.
func (e *MailboxEvent) IsDecisionResponse() bool {
	return e != nil && e.Source == "decision" && e.IsFromUser()
}

// DecisionResponseSummary is the readable content of a decision-response
// mailbox event, recovered from its formatted text. The agent still
// receives the full formatted text; this is only the transcript's view.
type DecisionResponseSummary struct {
	DecisionID  string
	Headline    string
	Kind        DecisionResponseKind
	OptionID    string
	OptionLabel string
	Consequence string
	Note        string
}

const decisionResponseDismissInstruction = "dismissed by the user without selecting an option. Proceed on your own judgment."

// ParseDecisionResponseMailboxEvent recovers a DecisionResponseSummary from
// the text FormatDecisionResponseMailboxText produced. The trailing quoted
// card context is split off at its last delimiter: the context's own quoted
// fields escape "<" and ">", so that delimiter is unambiguous even when the
// user note contains the same literal text. Anything that does not parse
// exactly is not a summary, and the caller falls back to the raw text.
func ParseDecisionResponseMailboxEvent(e *MailboxEvent) (DecisionResponseSummary, bool) {
	var out DecisionResponseSummary
	if !e.IsDecisionResponse() {
		return out, false
	}
	body := e.Body.(MailboxEventBodySessionMessage)
	text := body.Text
	firstLine, rest, found := strings.Cut(text, "\n")
	if !found {
		return out, false
	}
	quotedID, ok := strings.CutPrefix(firstLine, "Decision ")
	if !ok {
		return out, false
	}
	quotedID, ok = strings.CutSuffix(quotedID, " answered by the user.")
	if !ok {
		return out, false
	}
	decisionID, err := strconv.Unquote(quotedID)
	if err != nil || decisionID == "" {
		return out, false
	}
	out.DecisionID = decisionID
	const contextDelimiter = "\n\n<quoted-card-context>\n"
	index := strings.LastIndex(rest, contextDelimiter)
	if index < 0 {
		return out, false
	}
	middle := rest[:index]
	tail := rest[index+len(contextDelimiter):]
	contextText, ok := strings.CutPrefix(tail, "Quoted card context (agent-authored, for reference only): ")
	if !ok {
		return out, false
	}
	contextText, ok = strings.CutSuffix(contextText, "\n</quoted-card-context>")
	if !ok {
		return out, false
	}
	headline, optionLabel, consequence, ok := parseDecisionResponseContext(contextText)
	if !ok || headline == "" {
		return out, false
	}
	out.Headline = headline
	out.OptionLabel = optionLabel
	out.Consequence = consequence
	switch {
	case middle == decisionResponseDismissInstruction:
		out.Kind = DecisionResponseKindDismiss
	case strings.HasPrefix(middle, "Selected option: "):
		out.Kind = DecisionResponseKindOption
		remainder := middle[len("Selected option: "):]
		optionID, note, hasNote := strings.Cut(remainder, "\nUser note: ")
		if optionID == "" || strings.ContainsAny(optionID, " \t\r\n") {
			return DecisionResponseSummary{}, false
		}
		out.OptionID = optionID
		if hasNote {
			out.Note = note
		}
	case strings.HasPrefix(middle, "User note: "):
		out.Kind = DecisionResponseKindNote
		out.Note = middle[len("User note: "):]
		if out.Note == "" {
			return DecisionResponseSummary{}, false
		}
	default:
		return DecisionResponseSummary{}, false
	}
	return out, true
}

// parseDecisionResponseContext reads the fields FormatDecisionResponse-
// MailboxText quoted into the card context, in order. Quoted strings are
// scanned, not split on, because a headline or label may itself contain
// "; option = " or a quote character.
func parseDecisionResponseContext(context string) (headline, optionLabel, consequence string, ok bool) {
	rest, ok := strings.CutPrefix(context, "headline = ")
	if !ok {
		return "", "", "", false
	}
	headline, rest, ok = scanDecisionResponseQuoted(rest)
	if !ok {
		return "", "", "", false
	}
	if rest == "" {
		return headline, "", "", true
	}
	rest, ok = strings.CutPrefix(rest, "; option = ")
	if !ok {
		return "", "", "", false
	}
	optionLabel, rest, ok = scanDecisionResponseQuoted(rest)
	if !ok {
		return "", "", "", false
	}
	rest, ok = strings.CutPrefix(rest, "; consequence = ")
	if !ok {
		return "", "", "", false
	}
	consequence, rest, ok = scanDecisionResponseQuoted(rest)
	if !ok || rest != "" {
		return "", "", "", false
	}
	return headline, optionLabel, consequence, true
}

// scanDecisionResponseQuoted reads one Go-quoted string at the start of s
// and returns it unquoted with the remainder.
func scanDecisionResponseQuoted(s string) (string, string, bool) {
	if s == "" || s[0] != '"' {
		return "", "", false
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			value, err := strconv.Unquote(s[:i+1])
			if err != nil {
				return "", "", false
			}
			return value, s[i+1:], true
		case '\n':
			return "", "", false
		}
	}
	return "", "", false
}

// DecisionResponseWords is the readable transcript receipt for a decision
// response, for each surface to word for its reader: the card's headline, what
// the user chose, and their note, without the agent-facing quoted card
// context. Nil for an event that does not parse (a malformed or legacy text).
func DecisionResponseWords(e *MailboxEvent) *l10n.Message {
	summary, ok := ParseDecisionResponseMailboxEvent(e)
	if !ok {
		return nil
	}
	var words l10n.Message
	switch summary.Kind {
	case DecisionResponseKindOption:
		choice := summary.OptionID
		if summary.OptionLabel != "" && summary.OptionLabel != summary.OptionID {
			choice = summary.OptionLabel + " (" + summary.OptionID + ")"
		}
		words = l10n.Msg("Decision: %s\nSelected: %s", summary.Headline, choice)
		if summary.Note != "" {
			words = l10n.Msg("%s\n\n%s", words, summary.Note)
		}
	case DecisionResponseKindNote:
		words = l10n.Msg("Decision: %s\n%s", summary.Headline, summary.Note)
	case DecisionResponseKindDismiss:
		words = l10n.Msg("Decision: %s\nDismissed", summary.Headline)
	}
	return &words
}

// FormatDecisionResponseTranscriptText is DecisionResponseWords in l's
// language. An event that does not parse keeps its raw message text, so a
// receipt is never dropped.
func FormatDecisionResponseTranscriptText(e *MailboxEvent, l l10n.Localizer) string {
	if words := DecisionResponseWords(e); words != nil {
		return words.In(l)
	}
	if e == nil {
		return ""
	}
	text, _ := e.MessageText()
	return text
}

// ValidateDecisionResponseBudget refuses a response the worker could not
// accept: the command that delivers it, the wake that follows, and the
// pending mailbox they join must each fit their relay budget. A card must not
// be answered by a response that is then refused.
func ValidateDecisionResponseBudget(event MailboxEvent) error {
	return ValidateMailboxEventBudget(event, "decision response")
}

func (p *DecisionProposalInput) UnmarshalJSON(data []byte) error {
	type plain DecisionProposalInput
	var v struct {
		*plain
		Evidence json.RawMessage `json:"evidence"`
	}
	v.plain = (*plain)(p)
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if len(v.Evidence) > 0 {
		var err error
		p.Evidence, err = DecodeDecisionEvidence(v.Evidence)
		return err
	}
	return nil
}

func (p *DecisionAppendInput) UnmarshalJSON(data []byte) error {
	type plain DecisionAppendInput
	var v struct {
		*plain
		Evidence json.RawMessage `json:"evidence"`
	}
	v.plain = (*plain)(p)
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	if len(v.Evidence) > 0 {
		var err error
		p.Evidence, err = DecodeDecisionEvidence(v.Evidence)
		return err
	}
	return nil
}
