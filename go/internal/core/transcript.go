// Port of mj-core/src/transcript.rs.
//
// Transcript data shared by the worker, controller state, and the chat UI.
//
// ChatEntry is what a worker snapshot carries in its transcript tail and
// what the chat view renders, and TranscriptItem is the materialized form
// controller state persists, so both live below the modules that use them
// rather than inside any one of them.
//
// The text helpers that read one of those shapes live here for the same
// reason: the database, the projection, controller state, the compactor and
// the review host all need the plain text of a stored message, and none of
// them should have to reach up into the chat view to get it.
//
// serde_json::Value is held as json.RawMessage. serde_json is built with
// preserve_order in the Rust workspace, so an object's members keep their
// wire order; parse with github.com/BrokkAi/acp-go/jsonvalue to inspect one.

package core

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// AdoptionHistoryUnavailableItemID marks that earlier transcript evidence was
// lost when the daemon adopted a live worker. Until the archive carries
// native-use proof, this marker prevents an empty native capture from
// claiming that missing history proves an unused session.
const AdoptionHistoryUnavailableItemID = "system:adoption-history-unavailable"

const SessionRestartText = "[session restarted]"
const SessionRestartItemPrefix = "system:session-restarted:"
const WorkInterruptedItemPrefix = "system:work-interrupted:"

// TurnInterruptedText marks where a turn the user cancelled stopped.
const TurnInterruptedText = "Interrupted"
const TurnInterruptedItemPrefix = "system:turn-interrupted:"

// HarnessTurnText marks the point where the harness resumed work with no
// prompt in flight.
const HarnessTurnText = "Agent continued on its own"
const HarnessTurnItemPrefix = "harness-turn:"

const UserShellItemPrefix = "shell:"
const ClearContextQueuedItemPrefix = "clear-queued:"

// MailboxEventsItemPrefix keys the row listing one mailbox delivery's events
// other than messages, with an event key. Sessions projected before delivery
// rows existed keep one accumulated row under `system:mailbox:external-events`,
// so the two can never share an identity.
const MailboxEventsItemPrefix = "system:mailbox:delivered:"

// ElicitationReplyItemPrefix marks user replies within an existing turn,
// rather than prompts that start one.
const ElicitationReplyItemPrefix = "elicitation-reply:"

// ElicitationReplyAcceptedPrefix marks an accepted elicitation reply under
// ElicitationReplyItemPrefix so live projection and archive restore agree on
// submitted answers vs cancelled or declined receipts without parsing text.
const ElicitationReplyAcceptedPrefix = ElicitationReplyItemPrefix + "accepted:"

// ElicitationReplyItemID returns the stable transcript id of one elicitation
// reply at ordinal. Accepted replies carry ElicitationReplyAcceptedPrefix;
// cancelled, declined, and other receipts keep bare ElicitationReplyItemPrefix.
func ElicitationReplyItemID(ordinal uint64, action string) string {
	if action == string(ElicitationResponseAccept) {
		return fmt.Sprintf("%s%d", ElicitationReplyAcceptedPrefix, ordinal)
	}
	return fmt.Sprintf("%s%d", ElicitationReplyItemPrefix, ordinal)
}

// TerminalOutputs is the shared read-time join of embedded and parked
// terminal output. Standalone close-time records override embedded streaming
// records.
type TerminalOutputs[R TerminalRecord] struct {
	standalone map[string]R
	tools      map[string]terminalOutputsTool[R]
	referenced map[string]struct{}
}

// terminalOutputsTool is one tool item's embedded records and references.
type terminalOutputsTool[R TerminalRecord] struct {
	embedded []R
	refs     []string
}

// TerminalRecord is a record of one terminal's output. The Rust trait method
// terminal_id is GetTerminalID here because the records also have a
// TerminalID field.
type TerminalRecord interface {
	GetTerminalID() string
}

func (r TerminalOutputRecord) GetTerminalID() string    { return r.TerminalID }
func (r CanonicalTerminalOutput) GetTerminalID() string { return r.TerminalID }

// NewTerminalOutputs is an empty join (Rust's TerminalOutputs::default).
func NewTerminalOutputs[R TerminalRecord]() *TerminalOutputs[R] {
	return &TerminalOutputs[R]{
		standalone: map[string]R{},
		tools:      map[string]terminalOutputsTool[R]{},
		referenced: map[string]struct{}{},
	}
}

// Tool records the embedded records and terminal references of the tool
// item id.
func (o *TerminalOutputs[R]) Tool(id string, embedded []R, refs []string) {
	o.tools[id] = terminalOutputsTool[R]{embedded: embedded, refs: refs}
	for _, ref := range refs {
		o.referenced[ref] = struct{}{}
	}
	for _, record := range embedded {
		o.referenced[record.GetTerminalID()] = struct{}{}
	}
}

// Standalone records a close-time record, which overrides the embedded
// streaming record of the same terminal.
func (o *TerminalOutputs[R]) Standalone(record R) {
	o.standalone[record.GetTerminalID()] = record
}

// ForTool is the output shown under the tool item stableID.
func (o *TerminalOutputs[R]) ForTool(stableID string) []R {
	tool, ok := o.tools[stableID]
	if !ok {
		return nil
	}
	seen := map[string]struct{}{}
	borrowed := true
	for _, record := range tool.embedded {
		id := record.GetTerminalID()
		if _, dup := seen[id]; dup {
			borrowed = false
			break
		}
		seen[id] = struct{}{}
		if _, replaced := o.standalone[id]; replaced {
			borrowed = false
			break
		}
	}
	if borrowed {
		for _, id := range tool.refs {
			if _, ok := o.standalone[id]; ok {
				borrowed = false
				break
			}
		}
	}
	if borrowed {
		return tool.embedded
	}
	clear(seen)
	var records []R
	for _, record := range tool.embedded {
		id := record.GetTerminalID()
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if standalone, ok := o.standalone[id]; ok {
			records = append(records, standalone)
		} else {
			records = append(records, record)
		}
	}
	for _, id := range tool.refs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if record, ok := o.standalone[id]; ok {
			records = append(records, record)
		}
	}
	return records
}

func (o *TerminalOutputs[R]) EmbeddedForTool(stableID string) []R {
	return o.tools[stableID].embedded
}

// ReferencedTerminalIDs lists every terminal some tool item refers to.
func (o *TerminalOutputs[R]) ReferencedTerminalIDs() []string {
	ids := make([]string, 0, len(o.referenced))
	for id := range o.referenced {
		ids = append(ids, id)
	}
	return ids
}

func (o *TerminalOutputs[R]) HasStandalone() bool { return len(o.standalone) != 0 }

func (o *TerminalOutputs[R]) ShownUnderTool(terminalID string) bool {
	_, ok := o.referenced[terminalID]
	return ok
}

// TerminalOutputsOf joins the terminal output of materialized items.
func TerminalOutputsOf(items []TranscriptItem) *TerminalOutputs[TerminalOutputRecord] {
	outputs := NewTerminalOutputs[TerminalOutputRecord]()
	for i := range items {
		switch body := items[i].Body.(type) {
		case TranscriptBodyTool:
			outputs.Tool(items[i].StableID, body.TerminalOutputs, body.TerminalRefs)
		case TranscriptBodyTerminalOutput:
			outputs.Standalone(body.Record)
		default:
		}
	}
	return outputs
}

// TerminalOutputsOfCanonical joins the terminal output of archived items.
func TerminalOutputsOfCanonical(items []CanonicalTranscriptItem) *TerminalOutputs[CanonicalTerminalOutput] {
	outputs := NewTerminalOutputs[CanonicalTerminalOutput]()
	for i := range items {
		switch body := items[i].Body.(type) {
		case CanonicalTranscriptBodyTool:
			outputs.Tool(items[i].StableID, body.TerminalOutputs, body.TerminalRefs)
		case CanonicalTranscriptBodyTerminalOutput:
			outputs.Standalone(body.Record)
		default:
		}
	}
	return outputs
}

// ToolSummarySourceKind says where a tool's compact presentation source came from.
type ToolSummarySourceKind string

const (
	ToolSummarySourceKindRawInput  ToolSummarySourceKind = "raw_input"
	ToolSummarySourceKindRawOutput ToolSummarySourceKind = "raw_output"
	ToolSummarySourceKindTitle     ToolSummarySourceKind = "title"
)

// MessageRecipients preserves only the visible recipients of a trimmed send.
type MessageRecipients struct {
	First      [2]MessageRecipient `json:"first"`
	Count      int                 `json:"count"`
	Batch      bool                `json:"batch,omitempty"`
	FromOutput bool                `json:"from_output,omitempty"`
}

type MessageRecipient struct {
	// Refused recipients have only a short ID as their fallback, never a lookup ID.
	ID       string `json:"id,omitempty"`
	Fallback string `json:"fallback,omitempty"`
}

// ToolCallPresentation is bounded presentation metadata derived from an ACP
// tool call.
type ToolCallPresentation struct {
	Summary string `json:"summary"`
	// Source: existing canonical transcript readers require the field even
	// when empty.
	Source     PackedText            `json:"source" serde:"default"`
	SourceKind ToolSummarySourceKind `json:"source_kind"`
	ToolKind   acp.ToolKind          `json:"tool_kind"`
	// SummaryVersion is the version of the parser rules that produced
	// Summary. A missing value identifies presentation metadata written
	// before parser versioning.
	SummaryVersion uint8 `json:"summary_version" serde:"default"`
	// What a trimmed tool row still says about its call.
	MessageRecipients *MessageRecipients `json:"message_recipients,omitempty"`
	OutputLineCount   *uint64            `json:"output_line_count,omitempty"`
	// FirstErrorLine is a failed tool's first output line, trimmed to
	// 256 bytes with whitespace intact. Rows written before
	// ErrorSnippet existed carry it; new rows leave it nil.
	FirstErrorLine *string `json:"first_error_line,omitempty"`
	// ErrorSnippet is a failed tool's error text
	// (transcript.ToolErrorSnippet of the full output: an envelope's
	// unwrapped message or error, whitespace-collapsed and capped).
	// nil when the call did not fail or printed nothing.
	ErrorSnippet   *string           `json:"error_snippet,omitempty"`
	OutputIsError  *bool             `json:"output_is_error,omitempty"`
	EditSnippets   []ToolEditSnippet `json:"edit_snippets,omitempty"`
	DetailTrimmed  bool              `json:"detail_trimmed,omitempty"`
	ExitCode       *int64            `json:"exit_code,omitempty"`
	Signal         *string           `json:"signal,omitempty"`
	DurationMs     *int64            `json:"duration_ms,omitempty"`
	CommandPreview *string           `json:"command_preview,omitempty"`
	RetainedParams json.RawMessage   `json:"retained_params,omitempty"`
	// GithubItemSuffix is the part of a gh summary supplied by its result,
	// including the number if the command did not name one.
	GithubItemSuffix string `json:"github_item_suffix,omitempty"`
}

// DefaultToolCallPresentation is Rust's ToolCallPresentation::default: an
// empty title-sourced presentation of an "other" tool.
func DefaultToolCallPresentation() ToolCallPresentation {
	return ToolCallPresentation{SourceKind: ToolSummarySourceKindTitle, ToolKind: acp.ToolKindOther}
}

// ToolEditKind is which file edit a tool row's snippet shows.
type ToolEditKind string

const (
	ToolEditKindEdit         ToolEditKind = "edit"
	ToolEditKindWrite        ToolEditKind = "write"
	ToolEditKindMultiEdit    ToolEditKind = "multi_edit"
	ToolEditKindNotebookEdit ToolEditKind = "notebook_edit"
)

// ToolEditSnippet is a bounded excerpt of one file edit.
type ToolEditSnippet struct {
	Path    string       `json:"path"`
	Kind    ToolEditKind `json:"kind"`
	Snippet string       `json:"snippet"`
}

func (p *ToolCallPresentation) UnmarshalJSON(data []byte) error {
	type plain ToolCallPresentation
	return transcriptStrictDecode(data, (*plain)(p), false)
}

// OpaqueToolCall is an ACP call retained as JSON text. All cached
// interpretations are built together; replacing the call cannot leave
// metadata from an older update.
type OpaqueToolCall struct {
	json     PackedText
	metadata *toolCallMetadata
}

type toolCallMetadata struct {
	rawStatus   *string
	typedStatus *acp.ToolCallStatus
	id          *string
	terminalIDs []string
	fallback    bool
	rawResult   *toolCallRawResult
	// What TranscriptBodyIsLegacyCompactedTool reads.
	hasRawInput     bool
	hasRawOutput    bool
	hasDroppedPatch bool
}

// toolCallRawResult is the exit code, output length and output digest of a
// completed call's provider-specific raw result.
type toolCallRawResult struct {
	exit   uint32
	len    int
	digest [32]byte
}

// MarshalJSON writes the retained JSON text verbatim.
func (c OpaqueToolCall) MarshalJSON() ([]byte, error) {
	return []byte(c.json.Text()), nil
}

// UnmarshalJSON reads any JSON value, as serde's from = "serde_json::Value".
func (c *OpaqueToolCall) UnmarshalJSON(data []byte) error {
	value, err := transcriptNormalizeValue(data)
	if err != nil {
		return err
	}
	*c = OpaqueToolCallFromValue(value)
	return nil
}

// Equal is the Rust PartialEq: equal text, or equal values.
func (c OpaqueToolCall) Equal(other OpaqueToolCall) bool {
	if c.json.Equal(other.json) {
		return true
	}
	return transcriptValueEqual(transcriptParse([]byte(c.json.Text())), transcriptParse([]byte(other.json.Text())))
}

// OpaqueToolCallFromValue builds the call and its cached metadata from a
// JSON value.
func OpaqueToolCallFromValue(value json.RawMessage) OpaqueToolCall {
	parsed := transcriptParse(value)
	text := string(value)
	if encoded, err := jsonvalue.Marshal(parsed); err == nil {
		text = string(encoded)
	}
	metadata := &toolCallMetadata{terminalIDs: ToolCallTerminalIDs(value)}
	if status, ok := transcriptGetStr(parsed, "status"); ok {
		metadata.rawStatus = &status
	}
	if id, ok := transcriptGetStr(parsed, "toolCallId"); ok {
		metadata.id = &id
	}
	var decoded acp.ToolCall
	if err := json.Unmarshal(value, &decoded); err == nil {
		status := acp.ToolCallStatusPending
		if decoded.Status != nil {
			status = *decoded.Status
		}
		metadata.typedStatus = &status
		// The fallback marker is read through the acp module's owner of
		// the rule, which takes the stable schema's ToolCall.
		var stable schema.ToolCall
		if err := json.Unmarshal(value, &stable); err == nil {
			metadata.fallback = IsFallbackTerminalToolCall(&stable)
			for i := range stable.Content {
				content := &stable.Content[i]
				if content.Kind != schema.ToolCallContentKindDiff || content.Diff == nil {
					continue
				}
				if patch := StoredPatch(content.Diff); patch != nil && patch.Text == "" && patch.Truncated {
					metadata.hasDroppedPatch = true
				}
			}
		}
	}
	_, metadata.hasRawInput = transcriptGet(parsed, "rawInput")
	_, metadata.hasRawOutput = transcriptGet(parsed, "rawOutput")
	metadata.rawResult = toolCallRawResultOf(parsed)
	return OpaqueToolCall{json: NewPackedText(text), metadata: metadata}
}

// toolCallRawResultOf reads the exit code, output length and output digest
// of a completed call's raw result.
func toolCallRawResultOf(value any) *toolCallRawResult {
	status, _ := transcriptGetStr(value, "status")
	if status != "completed" && status != "failed" {
		return nil
	}
	raw, ok := transcriptGet(value, "rawOutput")
	if !ok {
		return nil
	}
	exitValue, ok := transcriptGet(raw, "exit_code")
	if !ok {
		return nil
	}
	exit, ok := transcriptAsU64(exitValue)
	if !ok || exit > math.MaxUint32 {
		return nil
	}
	output, ok := transcriptGet(raw, "output")
	if !ok {
		return nil
	}
	switch output := output.(type) {
	case string:
		return &toolCallRawResult{exit: uint32(exit), len: len(output), digest: sha256.Sum256([]byte(output))}
	case []any:
		hash := sha256.New()
		for _, value := range output {
			b, ok := transcriptAsU64(value)
			if !ok || b > math.MaxUint8 {
				return nil
			}
			hash.Write([]byte{byte(b)})
		}
		result := &toolCallRawResult{exit: uint32(exit), len: len(output)}
		copy(result.digest[:], hash.Sum(nil))
		return result
	}
	return nil
}

// Edit applies edit to the call's value (in jsonvalue form) and rebuilds the
// cached metadata from the result.
func (c *OpaqueToolCall) Edit(edit func(value *any)) {
	value := transcriptParse([]byte(c.json.Text()))
	edit(&value)
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("edited tool call is not JSON: %v", err))
	}
	*c = OpaqueToolCallFromValue(encoded)
}

func (c OpaqueToolCall) Value() json.RawMessage {
	return json.RawMessage(c.json.Text())
}

func (c OpaqueToolCall) Decode() (acp.ToolCall, error) {
	var call acp.ToolCall
	err := json.Unmarshal([]byte(c.json.Text()), &call)
	return call, err
}

func (c OpaqueToolCall) RawStatus() (string, bool) {
	if c.metadata == nil || c.metadata.rawStatus == nil {
		return "", false
	}
	return *c.metadata.rawStatus, true
}

func (c OpaqueToolCall) TypedStatus() acp.ToolCallStatus {
	if c.metadata == nil || c.metadata.typedStatus == nil {
		return acp.ToolCallStatusPending
	}
	return *c.metadata.typedStatus
}

func (c OpaqueToolCall) TypedValid() bool {
	return c.metadata != nil && c.metadata.typedStatus != nil
}

func (c OpaqueToolCall) ID() (string, bool) {
	if c.metadata == nil || c.metadata.id == nil {
		return "", false
	}
	return *c.metadata.id, true
}

func (c OpaqueToolCall) TerminalIDs() []string {
	if c.metadata == nil {
		return nil
	}
	return c.metadata.terminalIDs
}

func (c OpaqueToolCall) IsFallback() bool {
	return c.metadata != nil && c.metadata.fallback
}

func (c OpaqueToolCall) MatchesRawResult(record *TerminalOutputRecord, digest *[32]byte) bool {
	if c.metadata == nil || c.metadata.rawResult == nil {
		return false
	}
	result := c.metadata.rawResult
	return record.ExitCode != nil && *record.ExitCode == result.exit && record.Signal == nil &&
		record.Output.Len() == result.len && result.digest == *digest &&
		// Keep exact ownership even in the event of a digest collision.
		record.MatchesToolRawResult(c.Value())
}

// ToolCallTerminalIDs is the one interpretation of ACP terminal references
// for opaque metadata and transient JSON readers (for example summaries and
// relay update fields).
func ToolCallTerminalIDs(call json.RawMessage) []string {
	content, ok := transcriptGet(transcriptParse(call), "content")
	if !ok {
		return nil
	}
	values, ok := content.([]any)
	if !ok {
		return nil
	}
	var ids []string
	for _, value := range values {
		encoded, err := jsonvalue.Marshal(value)
		if err != nil {
			continue
		}
		var decoded acp.ToolCallContent
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			slog.Warn("ignoring malformed tool-call content while locating terminal output", "error", err)
			continue
		}
		if decoded.Terminal != nil {
			ids = append(ids, string(decoded.Terminal.TerminalID))
		}
	}
	return ids
}

// TranscriptBody is the current value of one logical transcript item. ACP
// structures whose schemas can grow are kept as JSON values, while logical
// item identity and lifecycle remain controller-owned and stable.
//
// Serialized internally tagged by "kind". Decode with DecodeTranscriptBody.
//
//sumtype:decl
type TranscriptBody interface {
	isTranscriptBody()
}

// TranscriptBodyMessage is a complete message at the worker's durable
// delivery boundary.
type TranscriptBodyMessage struct {
	Event *MailboxEvent `json:"event"`
}

type TranscriptBodyUser struct {
	Content []json.RawMessage `json:"content"`
	// Words is Content's text in pieces, for the reply to a question. Only
	// the session's worker writes them, in the event that resolves the
	// question: the worker also packs the session's archive, and one that
	// does not know the field refuses it there. Agents read Content, which
	// is English.
	Words *l10n.Message `json:"words,omitempty"`
}

type TranscriptBodyAgent struct {
	// Chunks are complete ACP ContentChunk values, including message IDs,
	// content metadata, and non-text content blocks.
	Chunks    []json.RawMessage `json:"chunks"`
	Streaming bool              `json:"streaming"`
}

type TranscriptBodyThought struct {
	// Chunks are complete ACP ContentChunk values, including message IDs,
	// content metadata, and non-text content blocks.
	Chunks    []json.RawMessage `json:"chunks"`
	Streaming bool              `json:"streaming"`
}

type TranscriptBodyTool struct {
	// Call is the complete current ACP ToolCall, updated field-for-field as
	// ToolCallUpdate notifications arrive.
	Call OpaqueToolCall `json:"call"`
	// TerminalOutputs is the output of the terminals this call's content
	// refers to. It is a sibling of Call rather than part of it because
	// ToolCall::update replaces content wholesale, which would discard
	// anything injected into the stored ACP value.
	TerminalOutputs []TerminalOutputRecord `json:"terminal_outputs,omitempty"`
	// TerminalRefs is every terminal this call has ever referred to. Agents
	// that replace content wholesale can drop a terminal reference before
	// the terminal is reaped, so the current call is not enough to decide
	// where a terminal's output belongs.
	TerminalRefs []string `json:"terminal_refs,omitempty"`
	// Presentation is cached label data used by Rich and browser
	// projections. Older transcript items omit this and derive it from Call
	// when read.
	Presentation *ToolCallPresentation `json:"presentation,omitempty"`
}

// TranscriptBodyTerminalOutput is terminal output that no tool call refers
// to yet. It becomes a Tool item's TerminalOutputs entry as soon as a call
// naming the terminal arrives, and stays here permanently otherwise so
// output is never dropped.
type TranscriptBodyTerminalOutput struct {
	Record TerminalOutputRecord `json:"record"`
	// What a trimmed row still says about its output.
	OutputLineCount *uint64 `json:"output_line_count,omitempty"`
	FirstErrorLine  *string `json:"first_error_line,omitempty"`
	DetailTrimmed   bool    `json:"detail_trimmed,omitempty"`
}

// TranscriptBodyTerminalOutputOf is Rust's TranscriptBody::terminal_output:
// a standalone record with nothing trimmed.
func TranscriptBodyTerminalOutputOf(record TerminalOutputRecord) TranscriptBodyTerminalOutput {
	return TranscriptBodyTerminalOutput{Record: record}
}

// TranscriptBodyDetailTrimmed is Rust's TranscriptBody::detail_trimmed:
// whether retention recorded that this row's detail was trimmed.
func TranscriptBodyDetailTrimmed(body TranscriptBody) bool {
	switch typed := body.(type) {
	case TranscriptBodyTool:
		return typed.Presentation != nil && typed.Presentation.DetailTrimmed
	case TranscriptBodyTerminalOutput:
		return typed.DetailTrimmed
	default:
		return false
	}
}

// legacyRawOutputSummaryVersion is the last ToolSummaryVersion where
// ToolSummarySourceKindRawOutput strictly required a rawOutput JSON field.
// Version 19+ also derive output summaries from MCP tool content blocks when
// harnesses omit rawOutput.
const legacyRawOutputSummaryVersion uint8 = 18

// TranscriptBodyIsLegacyCompactedTool is Rust's
// TranscriptBody::is_legacy_compacted_tool: it recognizes rows compacted
// before retention recorded an explicit marker.
func TranscriptBodyIsLegacyCompactedTool(body TranscriptBody) bool {
	tool, ok := body.(TranscriptBodyTool)
	if !ok {
		return false
	}
	presentation := tool.Presentation
	if presentation != nil && presentation.DetailTrimmed {
		return false
	}
	metadata := tool.Call.metadata
	if metadata == nil {
		metadata = &toolCallMetadata{}
	}
	if presentation != nil {
		switch presentation.SourceKind {
		case ToolSummarySourceKindRawInput:
			if !metadata.hasRawInput {
				return true
			}
		case ToolSummarySourceKindRawOutput:
			if presentation.SummaryVersion <= legacyRawOutputSummaryVersion && !metadata.hasRawOutput {
				return true
			}
		case ToolSummarySourceKindTitle:
		}
	}
	return metadata.hasDroppedPatch
}

// TranscriptBodyHasTrimmedDetail is Rust's
// TranscriptBody::has_trimmed_detail.
func TranscriptBodyHasTrimmedDetail(body TranscriptBody) bool {
	return TranscriptBodyDetailTrimmed(body) || TranscriptBodyIsLegacyCompactedTool(body)
}

// TranscriptBodyRole is Rust's TranscriptBody::role.
func TranscriptBodyRole(body TranscriptBody) TranscriptRole {
	switch body.(type) {
	case TranscriptBodyUser:
		return TranscriptRoleUser
	case TranscriptBodyAgent:
		return TranscriptRoleAgent
	case TranscriptBodyMessage:
		return TranscriptRoleMessage
	case TranscriptBodyThought:
		return TranscriptRoleThought
	case TranscriptBodyTool:
		return TranscriptRoleTool
	case TranscriptBodyTerminalOutput:
		return TranscriptRoleTerminal
	case TranscriptBodyPlan:
		return TranscriptRolePlan
	case TranscriptBodyPlanProposal:
		return TranscriptRolePlanProposal
	case TranscriptBodySystem:
		return TranscriptRoleSystem
	}
	return ""
}

// ToolCallDetailResult is the full stored detail of one tool row, or why it
// is unavailable. Tagged by "status".
//
//sumtype:decl
type ToolCallDetailResult interface {
	json.Marshaler
	isToolCallDetailResult()
}

// ToolCallDetailResultFull is the row's untrimmed body.
type ToolCallDetailResultFull struct {
	Body TranscriptBody `json:"body"`
}

// ToolCallDetailResultUnavailable says why the full detail cannot be shown.
// Summary, when present, is the body the row still has.
type ToolCallDetailResultUnavailable struct {
	Summary TranscriptBody `json:"summary,omitempty"`
	Reason  string         `json:"reason"`
}

func (ToolCallDetailResultFull) isToolCallDetailResult()        {}
func (ToolCallDetailResultUnavailable) isToolCallDetailResult() {}

func (r ToolCallDetailResultFull) MarshalJSON() ([]byte, error) {
	type plain ToolCallDetailResultFull
	return transcriptMarshalTagged("status", "full", plain(r))
}

func (r ToolCallDetailResultUnavailable) MarshalJSON() ([]byte, error) {
	type plain ToolCallDetailResultUnavailable
	return transcriptMarshalTagged("status", "unavailable", plain(r))
}

// DecodeToolCallDetailResult reads a ToolCallDetailResult, tagged by
// "status".
func DecodeToolCallDetailResult(data []byte) (ToolCallDetailResult, error) {
	tag, err := transcriptTag(data, "status", "ToolCallDetailResult")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "full":
		var v struct {
			Body json.RawMessage `json:"body"`
		}
		if err := transcriptStrictDecode(data, &v, false, "status"); err != nil {
			return nil, err
		}
		body, err := DecodeTranscriptBody(v.Body)
		if err != nil {
			return nil, err
		}
		return ToolCallDetailResultFull{Body: body}, nil
	case "unavailable":
		var v struct {
			Summary json.RawMessage `json:"summary" serde:"default"`
			Reason  string          `json:"reason"`
		}
		if err := transcriptStrictDecode(data, &v, false, "status"); err != nil {
			return nil, err
		}
		result := ToolCallDetailResultUnavailable{Reason: v.Reason}
		if len(v.Summary) > 0 && string(v.Summary) != "null" {
			summary, err := DecodeTranscriptBody(v.Summary)
			if err != nil {
				return nil, err
			}
			result.Summary = summary
		}
		return result, nil
	}
	return nil, transcriptUnknownVariant(tag, "full", "unavailable")
}

type TranscriptBodyPlan struct {
	// Plan is the complete current ACP Plan, including entry priorities and
	// all plan- and entry-level metadata.
	Plan json.RawMessage `json:"plan"`
}

// TranscriptBodyPlanProposal is a plan the harness asked the user to
// approve, captured where the decision happened so it renders inline and
// survives restart and export.
//
// It is a record of the proposal, not conversation input: Hel never replays
// it to a model as a user or agent message.
type TranscriptBodyPlanProposal struct {
	// ProposalID is the identity of the plan review that carried this proposal.
	ProposalID string `json:"proposal_id"`
	// Plan is the exact proposal text the harness sent.
	Plan string `json:"plan"`
}

type TranscriptBodySystem struct {
	Text string `json:"text"`
	// Words is Text in pieces, when the line was recorded with them: each
	// reader words it in its own language, and one that does not know the
	// field shows Text.
	Words *l10n.Message `json:"words,omitempty"`
}

// TranscriptBodyWords is a row's text in pieces, for a person's reader to word
// in its own language: a system line's, or the user's reply to a question. Nil
// for any other row, for one recorded without its words, and for a reply whose
// words do not say in English what the row does. What an agent reads is the
// text, which is English.
func TranscriptBodyWords(body TranscriptBody) *l10n.Message {
	switch body := body.(type) {
	case TranscriptBodySystem:
		if body.Words != nil && !body.Words.IsZero() {
			return body.Words
		}
	case TranscriptBodyUser:
		if body.Words != nil && body.Words.English() == MaterializedContentText(body.Content) {
			return body.Words
		}
	default:
	}
	return nil
}

func (TranscriptBodyMessage) isTranscriptBody()        {}
func (TranscriptBodyUser) isTranscriptBody()           {}
func (TranscriptBodyAgent) isTranscriptBody()          {}
func (TranscriptBodyThought) isTranscriptBody()        {}
func (TranscriptBodyTool) isTranscriptBody()           {}
func (TranscriptBodyTerminalOutput) isTranscriptBody() {}
func (TranscriptBodyPlan) isTranscriptBody()           {}
func (TranscriptBodyPlanProposal) isTranscriptBody()   {}
func (TranscriptBodySystem) isTranscriptBody()         {}

func (b TranscriptBodyMessage) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodyMessage
	return transcriptMarshalTagged("kind", "message", plain(b))
}

func (b TranscriptBodyUser) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodyUser
	return transcriptMarshalTagged("kind", "user", plain(b))
}

func (b TranscriptBodyAgent) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodyAgent
	return transcriptMarshalTagged("kind", "agent", plain(b))
}

func (b TranscriptBodyThought) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodyThought
	return transcriptMarshalTagged("kind", "thought", plain(b))
}

func (b TranscriptBodyTool) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodyTool
	return transcriptMarshalTagged("kind", "tool", plain(b))
}

func (b TranscriptBodyTerminalOutput) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodyTerminalOutput
	return transcriptMarshalTagged("kind", "terminal_output", plain(b))
}

func (b TranscriptBodyPlan) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodyPlan
	return transcriptMarshalTagged("kind", "plan", plain(b))
}

func (b TranscriptBodyPlanProposal) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodyPlanProposal
	return transcriptMarshalTagged("kind", "plan_proposal", plain(b))
}

func (b TranscriptBodySystem) MarshalJSON() ([]byte, error) {
	type plain TranscriptBodySystem
	return transcriptMarshalTagged("kind", "system", plain(b))
}

// DecodeTranscriptBody reads a TranscriptBody, tagged by "kind".
func DecodeTranscriptBody(data []byte) (TranscriptBody, error) {
	tag, err := transcriptTag(data, "kind", "TranscriptBody")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "message":
		type plain TranscriptBodyMessage
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodyMessage(v), err
	case "user":
		type plain TranscriptBodyUser
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodyUser(v), err
	case "agent":
		type plain TranscriptBodyAgent
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodyAgent(v), err
	case "thought":
		type plain TranscriptBodyThought
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodyThought(v), err
	case "tool":
		type plain TranscriptBodyTool
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodyTool(v), err
	case "terminal_output":
		type plain TranscriptBodyTerminalOutput
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodyTerminalOutput(v), err
	case "plan":
		type plain TranscriptBodyPlan
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodyPlan(v), err
	case "plan_proposal":
		type plain TranscriptBodyPlanProposal
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodyPlanProposal(v), err
	case "system":
		type plain TranscriptBodySystem
		var v plain
		err = transcriptStrictDecode(data, &v, false, "kind")
		return TranscriptBodySystem(v), err
	}
	return nil, transcriptUnknownVariant(tag, "message", "user", "agent", "thought", "tool",
		"terminal_output", "plan", "plan_proposal", "system")
}

// PushContentChunk appends one ACP ContentChunk value to a transcript item's
// chunk list, merging it into the previous chunk when the two are the same
// text stream.
//
// Agents stream text one token at a time, so a long turn arrives as
// thousands of chunks that differ only in content.text. Stored separately
// they cost far more memory than the text they carry. Merging them keeps one
// chunk per run of text, which is what every reader of chunks already
// reconstructs.
//
// Two chunks merge only when nothing but the text differs: both are objects
// whose content.type is "text" with a string content.text, their messageId
// values are equal (both absent counts as equal), and every other top-level
// key (such as meta) and every other content key (such as annotations) is
// identical. Anything else is pushed as its own chunk.
func PushContentChunk(chunks *[]json.RawMessage, chunk json.RawMessage) {
	if count := len(*chunks); count > 0 {
		last := transcriptParse((*chunks)[count-1])
		next := transcriptParse(chunk)
		if textChunksMergeable(last, next) {
			content, _ := transcriptGet(next, "content")
			addition, _ := transcriptGetStr(content, "text")
			lastObject := last.(jsonvalue.Object)
			lastMember, _ := lastObject.Get("content")
			lastContent := lastMember.(jsonvalue.Object)
			text, _ := lastContent.Get("text")
			lastContent.Set("text", text.(string)+addition)
			lastObject.Set("content", lastContent)
			if encoded, err := jsonvalue.Marshal(lastObject); err == nil {
				(*chunks)[count-1] = encoded
				return
			}
		}
	}
	*chunks = append(*chunks, chunk)
}

// CoalesceContentChunks collapses runs of per-token text chunks that were
// stored before they were merged on the way in. It applies PushContentChunk's
// merge rule (textChunksMergeable) and gives the same result, leaving chunk
// boundaries that carry real differences (a new message ID, non-text
// content, differing metadata) where they are.
//
// Pushing each chunk in turn would parse and encode the run's growing text
// once per token, which is quadratic in the length of a turn, and every load
// of a stored transcript runs this. The rule never reads the text itself,
// only that there is one, so the run's first chunk is held parsed, its text
// is gathered aside, and the run is encoded once when it ends.
func CoalesceContentChunks(chunks *[]json.RawMessage) {
	if len(*chunks) < 2 {
		return
	}
	merged := make([]json.RawMessage, 0, len(*chunks))
	var (
		run     []json.RawMessage // the open run's chunks as stored
		head    any               // its first chunk, parsed and reshaped as PushContentChunk reshapes it
		content jsonvalue.Object  // head's content member
		text    strings.Builder   // the run's text, once it has merged a chunk
	)
	flush := func() {
		switch len(run) {
		case 0:
		case 1:
			merged = append(merged, run[0])
		default:
			content.Set("text", text.String())
			object := head.(jsonvalue.Object)
			object.Set("content", content)
			if encoded, err := jsonvalue.Marshal(object); err == nil {
				merged = append(merged, encoded)
			} else {
				// PushContentChunk keeps a run it cannot encode apart.
				for _, chunk := range run {
					PushContentChunk(&merged, chunk)
				}
			}
		}
		run, head, content = nil, nil, nil
		text.Reset()
	}
	for _, chunk := range *chunks {
		next := transcriptParse(chunk)
		if len(run) > 0 && textChunksMergeable(head, next) {
			object := head.(jsonvalue.Object)
			if len(run) == 1 {
				member, _ := object.Get("content")
				content = member.(jsonvalue.Object)
				first, _ := content.Get("text")
				text.WriteString(first.(string))
			}
			nextContent, _ := transcriptGet(next, "content")
			addition, _ := transcriptGetStr(nextContent, "text")
			text.WriteString(addition)
			// The same reshaping PushContentChunk applies (Set keeps one of
			// a repeated key), with a stand-in for the text, which the rule
			// only needs to be a string.
			content.Set("text", "")
			object.Set("content", content)
			head = object
			run = append(run, chunk)
			continue
		}
		flush()
		run = append(run, chunk)
		head = next
	}
	flush()
	*chunks = merged
}

// textChunksMergeable reports whether next carries only more text for the
// same stream as last, so the two can share one chunk. The single
// definition of the merge rule used by both PushContentChunk and
// CoalesceContentChunks.
func textChunksMergeable(last, next any) bool {
	lastObject, lastOK := last.(jsonvalue.Object)
	nextObject, nextOK := next.(jsonvalue.Object)
	if !lastOK || !nextOK {
		return false
	}
	lastMember, _ := lastObject.Get("content")
	nextMember, _ := nextObject.Get("content")
	lastContent, lastOK := lastMember.(jsonvalue.Object)
	nextContent, nextOK := nextMember.(jsonvalue.Object)
	if !lastOK || !nextOK {
		return false
	}
	isText := func(content jsonvalue.Object) bool {
		kind, _ := transcriptGetStr(content, "type")
		_, textOK := transcriptGetStr(content, "text")
		return kind == "text" && textOK
	}
	if !isText(lastContent) || !isText(nextContent) {
		return false
	}
	// Every other top-level key, messageId and meta included, must match ...
	sameExcept := func(a, b jsonvalue.Object, except string) bool {
		if len(a) != len(b) {
			return false
		}
		for _, member := range a {
			if member.Key == except {
				continue
			}
			other, ok := b.Get(member.Key)
			if !ok || !transcriptValueEqual(member.Value, other) {
				return false
			}
		}
		return true
	}
	// ... as must every other content key, such as annotations.
	return sameExcept(lastObject, nextObject, "content") && sameExcept(lastContent, nextContent, "text")
}

// TerminalOutputRecord is what one client-run terminal produced, as hel
// recorded it when the child was reaped. ExitCode and Signal mirror ACP
// TerminalExitStatus; both are nil when the terminal was released before a
// status was observed, or when the harness reported an exit code that ACP
// cannot hold.
type TerminalOutputRecord struct {
	TerminalID string     `json:"terminal_id"`
	Output     PackedText `json:"output"`
	Truncated  bool       `json:"truncated,omitempty"`
	ExitCode   *uint32    `json:"exit_code,omitempty"`
	Signal     *string    `json:"signal,omitempty"`
}

func (r *TerminalOutputRecord) UnmarshalJSON(data []byte) error {
	type plain TerminalOutputRecord
	return transcriptStrictDecode(data, (*plain)(r), false)
}

// TerminalOutputRecordFromCanonical is Rust's
// From<&CanonicalTerminalOutput> for TerminalOutputRecord.
func TerminalOutputRecordFromCanonical(record *CanonicalTerminalOutput) TerminalOutputRecord {
	converted := TerminalOutputRecord{
		TerminalID: record.TerminalID,
		Output:     NewPackedText(record.Output),
		Truncated:  record.Truncated,
	}
	if record.ExitCode != nil {
		code := *record.ExitCode
		converted.ExitCode = &code
	}
	if record.Signal != nil {
		signal := *record.Signal
		converted.Signal = &signal
	}
	return converted
}

// RawResultDigest is computed once before comparing one terminal event with
// the tool window.
func (r *TerminalOutputRecord) RawResultDigest() [32]byte {
	return sha256.Sum256([]byte(r.Output.Text()))
}

// ExitedCleanly reports whether the command ended the way a caller asked
// for: exit status zero and no signal. Anything else (a nonzero exit, a
// signal, or no status at all because the terminal was released before one
// was observed) is abnormal, and stays visible in every render mode.
func (r *TerminalOutputRecord) ExitedCleanly() bool {
	return r.ExitCode != nil && *r.ExitCode == 0 && r.Signal == nil
}

// MatchesToolRawResult reports whether a completed ACP tool's
// provider-specific raw result is this child result. Kimi reports shell
// output as a byte array beside its exit status but omits the ACP terminal
// reference, so the exact result is the only ownership information it
// publishes.
func (r *TerminalOutputRecord) MatchesToolRawResult(call json.RawMessage) bool {
	value := transcriptParse(call)
	status, _ := transcriptGetStr(value, "status")
	if status != "completed" && status != "failed" {
		return false
	}
	raw, ok := transcriptGet(value, "rawOutput")
	if !ok {
		return false
	}
	exitValue, _ := transcriptGet(raw, "exit_code")
	exitCode, ok := transcriptAsU64(exitValue)
	if !ok || exitCode > math.MaxUint32 {
		return false
	}
	if r.ExitCode == nil || uint64(*r.ExitCode) != exitCode || r.Signal != nil {
		return false
	}
	output, _ := transcriptGet(raw, "output")
	switch output := output.(type) {
	case []any:
		if len(output) != r.Output.Len() {
			return false
		}
		text := r.Output.Text()
		for i, value := range output {
			b, ok := transcriptAsU64(value)
			if !ok || b != uint64(text[i]) {
				return false
			}
		}
		return true
	case string:
		return output == r.Output.Text()
	}
	return false
}

// TranscriptItem is one materialized logical transcript item.
type TranscriptItem struct {
	StableID string `json:"stable_id"`
	// Position is the ordinal of the relay event that first created this
	// logical item.
	Position uint64 `json:"position"`
	// LatestContentEventOrdinal is the ordinal of the most recent content
	// chunk for an agent message. It is nil for every other logical item.
	LatestContentEventOrdinal *uint64        `json:"latest_content_event_ordinal"`
	CreatedAtMs               int64          `json:"created_at_ms"`
	LastChangedAtMs           int64          `json:"last_changed_at_ms"`
	Body                      TranscriptBody `json:"body"`
}

// UnmarshalJSON applies deny_unknown_fields and decodes the tagged body.
func (t *TranscriptItem) UnmarshalJSON(data []byte) error {
	type plain struct {
		StableID                  string          `json:"stable_id"`
		Position                  uint64          `json:"position"`
		LatestContentEventOrdinal *uint64         `json:"latest_content_event_ordinal"`
		CreatedAtMs               int64           `json:"created_at_ms"`
		LastChangedAtMs           int64           `json:"last_changed_at_ms"`
		Body                      json.RawMessage `json:"body"`
	}
	var v plain
	if err := transcriptStrictDecode(data, &v, true); err != nil {
		return err
	}
	body, err := DecodeTranscriptBody(v.Body)
	if err != nil {
		return err
	}
	*t = TranscriptItem{v.StableID, v.Position, v.LatestContentEventOrdinal, v.CreatedAtMs, v.LastChangedAtMs, body}
	return nil
}

func (t *TranscriptItem) IsWorkInterruption() bool {
	return strings.HasPrefix(t.StableID, WorkInterruptedItemPrefix)
}

func (t *TranscriptItem) IsSessionRestart() bool {
	return strings.HasPrefix(t.StableID, SessionRestartItemPrefix)
}

// Seq is the relay ordinal a reader pages by.
//
// An agent message is rewritten as its content streams in, and its
// LatestContentEventOrdinal is where that stopped, so paging by it hands a
// caller the finished message once instead of the partial one it was
// created with. Every other body is created once, so its position is its
// sequence.
func (t *TranscriptItem) Seq() uint64 {
	if t.LatestContentEventOrdinal != nil {
		return *t.LatestContentEventOrdinal
	}
	return t.Position
}

// IsUserPrompt reports a submitted prompt, excluding replies within an
// existing turn.
func (t *TranscriptItem) IsUserPrompt() bool {
	_, user := t.Body.(TranscriptBodyUser)
	return user && !strings.HasPrefix(t.StableID, ElicitationReplyItemPrefix)
}

// IsTurnStart reports whether this item begins a turn: a user prompt, or the
// marker for a turn the harness started on its own. The recovery boundary
// and the scope of a plan update both key on the newest of these.
func (t *TranscriptItem) IsTurnStart() bool {
	return t.IsUserPrompt() || strings.HasPrefix(t.StableID, HarnessTurnItemPrefix)
}

// IsHarnessTurnMarker is the marker for a turn the harness started on its own.
func (t *TranscriptItem) IsHarnessTurnMarker() bool {
	return strings.HasPrefix(t.StableID, HarnessTurnItemPrefix)
}

// IsMailboxWakeMarker is the marker of a turn that a mailbox wake started.
func (t *TranscriptItem) IsMailboxWakeMarker() bool {
	rest, ok := strings.CutPrefix(t.StableID, HarnessTurnItemPrefix)
	return ok && CarriesMailboxWake(rest)
}

// IsMailboxDelivery is a row showing mail the agent received: a message, or a
// delivery's other events.
func (t *TranscriptItem) IsMailboxDelivery() bool {
	_, message := t.Body.(TranscriptBodyMessage)
	return message || strings.HasPrefix(t.StableID, MailboxEventsItemPrefix)
}

// IsContextCompaction is a tool call that compacted the agent's context.
func (t *TranscriptItem) IsContextCompaction() bool {
	tool, ok := t.Body.(TranscriptBodyTool)
	if !ok {
		return false
	}
	call, err := tool.Call.Decode()
	return err == nil && ToolCallIsContextCompaction(&call)
}

func (t *TranscriptItem) IsNonemptyAgentMessage() bool {
	agent, ok := t.Body.(TranscriptBodyAgent)
	if !ok {
		return false
	}
	for _, chunk := range agent.Chunks {
		content, ok := transcriptGet(transcriptParse(chunk), "content")
		if !ok {
			continue
		}
		kindValue, ok := transcriptGet(content, "type")
		if !ok {
			continue
		}
		kind, ok := kindValue.(string)
		if !ok {
			continue
		}
		if kind != "text" {
			return true
		}
		if text, ok := transcriptGetStr(content, "text"); ok && strings.TrimSpace(text) != "" {
			return true
		}
	}
	return false
}

// HasAgentText reports whether the item contains non-blank agent text.
func (t *TranscriptItem) HasAgentText() bool {
	agent, ok := t.Body.(TranscriptBodyAgent)
	if !ok {
		return false
	}
	for _, chunk := range agent.Chunks {
		content, ok := transcriptGet(transcriptParse(chunk), "content")
		if !ok {
			continue
		}
		kind, _ := transcriptGetStr(content, "type")
		text, _ := transcriptGetStr(content, "text")
		if kind == "text" && strings.TrimSpace(text) != "" {
			return true
		}
	}
	return false
}

// HasUserText reports whether the item is user-authored text: a prompt the
// person wrote with non-blank visible text, a Decision Card answer (option or
// note), or a question on an open card. Generated prompts, image-only prompts,
// hidden context alone, Decision Card dismissals and other mailbox mail
// (sub-agent reports, peer messages) do not count.
func (t *TranscriptItem) HasUserText() bool {
	switch body := t.Body.(type) {
	case TranscriptBodyUser:
		if strings.HasPrefix(t.StableID, ElicitationReplyItemPrefix) {
			if !strings.HasPrefix(t.StableID, ElicitationReplyAcceptedPrefix) {
				return false
			}
		} else if !IsUserAuthoredMessage(&t.StableID, MaterializedContentText(body.Content)) {
			return false
		}
		texts := make([]string, 0, len(body.Content))
		for _, value := range body.Content {
			var block acp.ContentBlock
			if err := json.Unmarshal(value, &block); err == nil && block.Text != nil {
				texts = append(texts, block.Text.Text)
			} else if text, ok := transcriptParse(value).(string); ok {
				texts = append(texts, text)
			}
		}
		return strings.TrimSpace(StripHiddenPromptContext(strings.Join(texts, "\n"))) != ""
	case TranscriptBodyMessage:
		return body.Event.HasUserText()
	default:
		return false
	}
}

// HasUserText reports whether this mailbox event carries a message the person
// submitted (a Decision Card option or note, a question on an open card, or
// other non-blank user-sent mail). Dismissing a card without answering does
// not count.
func (e *MailboxEvent) HasUserText() bool {
	if e == nil {
		return false
	}
	body, ok := e.Body.(MailboxEventBodySessionMessage)
	if !ok || body.From.Type != SenderUser || strings.TrimSpace(body.Text) == "" {
		return false
	}
	if summary, parsed := ParseDecisionResponseMailboxEvent(e); parsed && summary.Kind == DecisionResponseKindDismiss {
		return false
	}
	return true
}

// HasMessageText reports whether the item is a message with text the agent or
// the person wrote.
func (t *TranscriptItem) HasMessageText() bool {
	return t.HasAgentText() || t.HasUserText()
}

func (t *TranscriptItem) Validate(through uint64) error {
	if strings.TrimSpace(t.StableID) == "" {
		return errors.New("materialized transcript item has an empty stable id")
	}
	if t.Position == 0 || t.Position > through {
		return fmt.Errorf("materialized transcript item %s has invalid position %d at frontier %d",
			debugString(t.StableID), t.Position, through)
	}
	_, agent := t.Body.(TranscriptBodyAgent)
	switch ordinal := t.LatestContentEventOrdinal; {
	case agent && ordinal != nil && *ordinal >= t.Position && *ordinal <= through:
	case agent && ordinal != nil:
		return fmt.Errorf("materialized agent message %s has invalid latest content ordinal %d at position %d and frontier %d",
			debugString(t.StableID), *ordinal, t.Position, through)
	case agent:
		return fmt.Errorf("materialized agent message %s has no latest content ordinal", debugString(t.StableID))
	case ordinal != nil:
		return fmt.Errorf("non-agent transcript item %s has latest content ordinal %d", debugString(t.StableID), *ordinal)
	}
	if message, ok := t.Body.(TranscriptBodyMessage); ok {
		valid := message.Event != nil && strings.TrimSpace(message.Event.Key) != ""
		if valid {
			_, hasText := message.Event.MessageText()
			valid = hasText && t.StableID == MessageItemID(message.Event.Key)
		}
		if !valid {
			return fmt.Errorf("invalid message transcript entry %s", debugString(t.StableID))
		}
	}
	if t.LastChangedAtMs < t.CreatedAtMs {
		return fmt.Errorf("materialized transcript item %s changed before it was created", debugString(t.StableID))
	}
	return nil
}

// ChatRole is the chat view's role for an entry. It serializes with the Rust
// variant names.
type ChatRole string

const (
	ChatRoleUser    ChatRole = "User"
	ChatRoleAgent   ChatRole = "Agent"
	ChatRoleMessage ChatRole = "Message"
	// ChatRoleThought is the agent reasoning stream, rendered dimmed.
	ChatRoleThought ChatRole = "Thought"
	// ChatRoleTool is for tool invocation titles.
	ChatRoleTool ChatRole = "Tool"
	// ChatRolePlan is the current agent plan.
	ChatRolePlan ChatRole = "Plan"
	// ChatRolePlanProposal is a plan proposal awaiting, or already given, a decision.
	ChatRolePlanProposal ChatRole = "PlanProposal"
	ChatRoleSystem       ChatRole = "System"
)

// ToolDetail keeps provider text separate from Mjolnir's status line.
type ToolDetail struct {
	Text  string
	Words l10n.Message
}

// Message combines the literal output and optional status for a complete row.
func (d ToolDetail) Message() l10n.Message {
	if d.Words.IsZero() {
		return l10n.Msg("%s", d.Text)
	}
	if d.Text == "" {
		return d.Words
	}
	return l10n.Msg("%s\n%s", d.Text, d.Words)
}

// In renders sanitized output with the status in the requested language.
func (d ToolDetail) In(l l10n.Localizer) string {
	return SanitizeTerminalText(d.Message().In(l))
}

// English renders the detail for storage and agent consumption.
func (d ToolDetail) English() string { return d.In(l10n.For(l10n.English)) }

// MarshalJSON keeps the wire value an English string.
func (d ToolDetail) MarshalJSON() ([]byte, error) { return json.Marshal(d.English()) }

// UnmarshalJSON reads the wire string as literal text.
func (d *ToolDetail) UnmarshalJSON(data []byte) error {
	*d = ToolDetail{}
	return json.Unmarshal(data, &d.Text)
}

type ChatEntry struct {
	StartSeq     uint64   `json:"start_seq" serde:"default"`
	Seq          uint64   `json:"seq"`
	Role         ChatRole `json:"role"`
	Text         string   `json:"text"`
	RecordedAtMs *int64   `json:"recorded_at_ms"`
	// ToolEndedAtMs is when a finished tool call last changed, which is when
	// it ended. Nil for a call still running and for every other role.
	ToolEndedAtMs   *int64        `json:"tool_ended_at_ms,omitempty"`
	Revision        uint64        `json:"revision"`
	MessageID       *string       `json:"message_id"`
	IncomingMessage *MailboxEvent `json:"incoming_message,omitempty"`
	// StableID and ToolDetailTrimmed: the stored item a row shows, and
	// whether its detail was trimmed.
	StableID          *string     `json:"stable_id,omitempty"`
	ToolDetailTrimmed bool        `json:"tool_detail_trimmed,omitempty"`
	ToolCallID        *string     `json:"tool_call_id"`
	ToolStatus        *ToolStatus `json:"tool_status"`
	// ToolSummary is the compact label used by Rich and browser projections.
	// Text remains the original provider title for Raw mode.
	ToolSummary *string `json:"tool_summary,omitempty"`
	// Words holds the row's Rich text in pieces when Mjolnir wrote part of it
	// (ToolSummary when set, otherwise Text). For a failed command it holds
	// only the start the browser's clipped line shows. It is never sent.
	Words *l10n.Message `json:"-"`
	// TerminalOutput holds newline-separated parts of a failed command's
	// output, each either sanitized text or a status to word on draw. For
	// standalone output only the final status in Text needs replacing.
	TerminalOutput []ToolDetail `json:"-"`
	// ToolPresentation is the selected bounded source retained so partial
	// ACP updates can preserve a raw-command-derived summary without
	// retaining arbitrary raw JSON.
	ToolPresentation *ToolCallPresentation `json:"tool_presentation,omitempty"`
	// ToolInput holds the ACP arguments, kept separately so result updates
	// cannot erase them.
	ToolInput       json.RawMessage `json:"tool_input,omitempty"`
	ToolUpdateState ToolUpdateState `json:"-"`
	// ToolError is a diagnostic reported in ACP rawOutput.error, kept
	// separate from textual tool content so partial result updates can
	// replace it.
	ToolError      *string      `json:"tool_error,omitempty"`
	ToolContent    []ToolDetail `json:"tool_content"`
	ToolDiffstats  []string     `json:"tool_diffstats"`
	ToolLocations  []string     `json:"tool_locations"`
	Plan           []PlanLine   `json:"plan"`
	LeadingOmitted bool         `json:"leading_omitted,omitempty"`
	// RawOnly is detail the decluttered feed leaves out: the entry renders
	// only in the raw transcript mode. Set once, when the entry is built,
	// because Alt-T switches render mode without rebuilding entries.
	RawOnly bool `json:"raw_only,omitempty"`
	// EndedAfterInterrupt marks a completed tool call whose turn was
	// interrupted while it ran. The harness kept the command going and it
	// ended later on its own, so its completion is not the agent's finished
	// work.
	EndedAfterInterrupt bool `json:"ended_after_interrupt,omitempty"`
	// AwaitingApproval is whether the session has an open permission request
	// for this row.
	AwaitingApproval bool `json:"awaiting_approval,omitempty"`
	// Source is the materialized transcript item this entry was derived
	// from, when it came from the controller's projection. Provenance only,
	// so it is neither serialized nor part of the entry's value.
	Source TranscriptSource `json:"-"`
}

func (e *ChatEntry) UnmarshalJSON(data []byte) error {
	type plain ChatEntry
	return transcriptStrictDecode(data, (*plain)(e), false)
}

// MarshalJSON writes the entry as serde does: an empty list is [] even when
// the Go slice is nil.
func (e ChatEntry) MarshalJSON() ([]byte, error) {
	type plain ChatEntry
	p := plain(e)
	if p.ToolContent == nil {
		p.ToolContent = []ToolDetail{}
	}
	if p.ToolDiffstats == nil {
		p.ToolDiffstats = []string{}
	}
	if p.ToolLocations == nil {
		p.ToolLocations = []string{}
	}
	if p.Plan == nil {
		p.Plan = []PlanLine{}
	}
	return transcriptMarshal(p)
}

// ToolOutputTargets holds the bounded labels from the two result channels
// for one tool. Either channel can be replaced independently.
type ToolOutputTargets struct {
	RawOutput string
	Content   string
}

// ToolUpdateState keeps the original identity, raw location paths, and parsed
// output command for partial ACP updates. Rendered location details may include
// a line number.
type ToolUpdateState struct {
	Name          *string
	LocationPaths []string
	OutputCommand any
	TrackedOutput bool // Channel labels are retained across partial updates.
	SendMessage   ToolOutputTargets
	GHSubscribe   ToolOutputTargets
}

func (ToolUpdateState) Equal(ToolUpdateState) bool { return true }

// TranscriptSource is a handle on the transcript item an entry was derived
// from. Unchanged items keep the same pointer from one projection to the
// next, so a pointer comparison replaces re-reading the item and re-parsing
// its JSON.
//
// The handle records where an entry came from, not what it says, so two
// entries with equal content are equal whatever they were derived from.
type TranscriptSource struct {
	Item *TranscriptItem
}

func (s TranscriptSource) Is(item *TranscriptItem) bool {
	return s.Item != nil && s.Item == item
}

// Equal is always true: provenance is not part of an entry's value.
func (s TranscriptSource) Equal(TranscriptSource) bool { return true }

func ChatEntryReceivedMessage(seq uint64, event *MailboxEvent) ChatEntry {
	text, ok := event.MessageText()
	if !ok {
		panic("message entry carries a message event")
	}
	entry := ChatEntryPlain(seq, ChatRoleMessage, text)
	id := MessageItemID(event.Key)
	entry.MessageID = &id
	incoming := *event
	entry.IncomingMessage = &incoming
	return entry
}

// ChatEntryDecisionResponse builds the expanded transcript receipt for a
// decision response: a user entry carrying the receipt's words,
// with the message identity and the incoming event preserved, so
// reuse matching and the browser's stable id keep working exactly as they do
// for received messages.
func ChatEntryDecisionResponse(seq uint64, event *MailboxEvent) ChatEntry {
	var entry ChatEntry
	if words := DecisionResponseWords(event); words != nil {
		entry = ChatEntryWorded(seq, ChatRoleUser, *words)
	} else {
		text, _ := event.MessageText()
		entry = ChatEntryPlain(seq, ChatRoleUser, text)
	}
	id := MessageItemID(event.Key)
	entry.MessageID = &id
	incoming := *event
	entry.IncomingMessage = &incoming
	return entry
}

// IsSessionRestart reports whether this entry is the durable marker emitted
// when a session's control plane restarts. The source identity is
// authoritative for materialized entries; the role/text check also covers
// entries built from older worker snapshots that have no materialized
// source handle.
func (e *ChatEntry) IsSessionRestart() bool {
	return (e.Source.Item != nil && e.Source.Item.IsSessionRestart()) ||
		(e.Role == ChatRoleSystem && e.Text == SessionRestartText)
}

// IsUserAuthored reports whether this entry is a message the user wrote,
// including an answer to an agent's question. Prompts that Mjolnir submits
// on the user's behalf are excluded: every continuation GeneratedPrompt and
// text marked as generated. Authorization evidence asks the same two
// predicates, so the two cannot disagree.
func (e *ChatEntry) IsUserAuthored() bool {
	// An entry without a source is a prompt submitted from this client that
	// the controller has not yet projected.
	if e.Role != ChatRoleUser {
		return false
	}
	var stableID *string
	if e.Source.Item != nil {
		stableID = &e.Source.Item.StableID
	}
	return IsUserAuthoredMessage(stableID, e.Text)
}

func ChatEntryPlan(seq uint64, plan []PlanLine) ChatEntry {
	return ChatEntry{
		StartSeq:      seq,
		Seq:           seq,
		Role:          ChatRolePlan,
		ToolContent:   []ToolDetail{},
		ToolDiffstats: []string{},
		ToolLocations: []string{},
		Plan:          plan,
	}
}

func (e *ChatEntry) Touch(seq uint64) {
	e.Seq = seq
	e.Revision++
}

// BoundedForDashboard bounds one entry to the sizes the dashboard's summary
// tolerates.
func (e ChatEntry) BoundedForDashboard() ChatEntry {
	e.boundDashboardContent()
	return e
}

func (e *ChatEntry) boundDashboardContent() {
	const textBytes = 64 * 1024
	const detailBytes = 2 * 1024
	const detailCount = 8

	if TruncateStringStart(&e.Text, textBytes) {
		e.LeadingOmitted = true
	}
	// Dashboard summaries do not expand tool arguments.
	e.ToolInput = nil
	if e.ToolError != nil {
		toolError := *e.ToolError
		TruncateStringStart(&toolError, detailBytes)
		e.ToolError = &toolError
	}
	// The slices are copied before they are cut: a Go entry shares its
	// backing arrays with the value it was copied from.
	bound := func(values []string) []string {
		if values == nil {
			return nil
		}
		values = append([]string{}, values[:min(len(values), detailCount)]...)
		for i := range values {
			TruncateStringStart(&values[i], detailBytes)
		}
		return values
	}
	if e.ToolContent != nil {
		e.ToolContent = append([]ToolDetail{}, e.ToolContent[:min(len(e.ToolContent), detailCount)]...)
		for i := range e.ToolContent {
			TruncateStringStart(&e.ToolContent[i].Text, detailBytes)
		}
	}
	e.ToolDiffstats = bound(e.ToolDiffstats)
	e.ToolLocations = bound(e.ToolLocations)
	if e.ToolSummary != nil {
		summary := *e.ToolSummary
		TruncateStringStart(&summary, detailBytes)
		e.ToolSummary = &summary
	}
	if e.ToolPresentation != nil {
		presentation := *e.ToolPresentation
		TruncateStringStart(&presentation.Summary, detailBytes)
		source := presentation.Source.Text()
		TruncateStringStart(&source, textBytes)
		presentation.Source = NewPackedText(source)
		e.ToolPresentation = &presentation
	}
	if e.Plan != nil {
		plan := append([]PlanLine{}, e.Plan[:min(len(e.Plan), detailCount)]...)
		for i := range plan {
			TruncateStringStart(&plan[i].Text, detailBytes)
		}
		e.Plan = plan
	}
}

func (e ChatEntry) WithRecordedAt(recordedAtMs *int64) ChatEntry {
	e.RecordedAtMs = recordedAtMs
	return e
}

// ChatEntryPlain builds an entry, sanitizing text so terminal escape
// sequences from a harness never reach a transcript entry.
func ChatEntryPlain(seq uint64, role ChatRole, text string) ChatEntry {
	return ChatEntry{
		StartSeq:      seq,
		Seq:           seq,
		Role:          role,
		Text:          SanitizeTerminalText(text),
		ToolContent:   []ToolDetail{},
		ToolDiffstats: []string{},
		ToolLocations: []string{},
		Plan:          []PlanLine{},
	}
}

// ChatEntryWorded keeps Mjolnir's words for the reader alongside the
// English text used for storage and by readers without a localizer.
func ChatEntryWorded(seq uint64, role ChatRole, words l10n.Message) ChatEntry {
	entry := ChatEntryPlain(seq, role, words.English())
	entry.Words = &words
	return entry
}

// ChatEntryTool builds a tool entry, sanitizing its title.
func ChatEntryTool(seq uint64, title string, toolCallID *string, toolStatus ToolStatus) ChatEntry {
	entry := ChatEntryPlain(seq, ChatRoleTool, title)
	entry.ToolCallID = toolCallID
	entry.ToolStatus = &toolStatus
	return entry
}

// PlanStatusOf maps an ACP plan entry status. (Rust plan_status; renamed
// because PlanStatus is the type.)
func PlanStatusOf(status acp.PlanEntryStatus) PlanStatus {
	switch status {
	case acp.PlanEntryStatusInProgress:
		return PlanStatusRunning
	case acp.PlanEntryStatusCompleted:
		return PlanStatusCompleted
	default:
		return PlanStatusPending
	}
}

// SanitizeTerminalText draws prose for a terminal: it removes escape
// sequences and every other draw control (see visible_text.go), turns a lone
// carriage return into a line break, and keeps line feeds, tabs and all other
// text, including the invisible runes emoji and translations need.
//
// It reads text rune by rune as []rune(text) would: an invalid byte is one
// U+FFFD.
func SanitizeTerminalText(text string) string {
	var sanitized strings.Builder
	sanitized.Grow(len(text))
	for i := 0; i < len(text); {
		ch, size := utf8.DecodeRuneInString(text[i:])
		i += size
		switch {
		case ch == '\x1b':
			i, _ = consumeEscape(text, i)
		case ch == '\r':
			if i >= len(text) || text[i] != '\n' {
				sanitized.WriteByte('\n')
			}
		case ch == '\n' || ch == '\t' || !drawControl(ch):
			sanitized.WriteRune(ch)
		}
	}
	return sanitized.String()
}

// trailingOpenEscape is the escape sequence text leaves open at its end, as
// its introducer ("" when none is open). Text that follows reads the same
// after it as after all of text: no sequence depends on the bytes before its
// terminator.
//
// Outside a sequence only an ESC changes what follows means, so it skips
// from one ESC to the next and copies nothing: a long message costs one pass
// and no allocation.
func trailingOpenEscape(text string) string {
	for i := 0; i < len(text); {
		esc := strings.IndexByte(text[i:], '\x1b')
		if esc < 0 {
			return ""
		}
		var open string
		if i, open = consumeEscape(text, i+esc+1); open != "" {
			return open
		}
	}
	return ""
}

// VisibleTextBlank says whether text draws nothing but white space: it is
// empty once SanitizeTerminalText removes escape sequences and controls. It
// decides which agent message or prompt is "the last one with text", so a
// message that only resets a colour never stands in for the one before it.
func VisibleTextBlank(text string) bool {
	return strings.TrimSpace(SanitizeTerminalText(text)) == ""
}

// SanitizeTerminalLine is SanitizeTerminalText for a single line: runs of
// white space, line breaks included, become one space.
func SanitizeTerminalLine(text string) string {
	return strings.Join(strings.Fields(SanitizeTerminalText(text)), " ")
}

// consumeEscape consumes the escape sequences that follow an ESC ending at
// byte i of text. It returns the next index and the introducer of the
// sequence text ends inside ("" when none is open).
//
// One escape can end at the ESC introducing the next one, so it keeps
// consuming rather than recursing: transcript text is untrusted and may nest
// these arbitrarily deep.
func consumeEscape(text string, i int) (int, string) {
	for {
		next, more, open := consumeEscapeBody(text, i)
		if !more {
			return next, open
		}
		i = next
	}
}

// consumeEscapeBody consumes one escape sequence's body, after its
// introducing ESC, from text starting at byte i. It returns the next index,
// whether the body ended at another ESC, which introduces the next sequence,
// and the sequence's introducer when text ends before it does.
//
// Every character that ends or shapes a sequence is ASCII, which never occurs
// inside a multi-byte rune, so the bodies are read byte by byte. The one
// character after ESC, and after a two-byte introducer, is a whole rune.
//
// Dropping the ESC alone is not enough: an OSC payload (a build tool setting
// the window title) or the second byte of a charset selection would
// otherwise reach the transcript as visible text.
func consumeEscapeBody(text string, i int) (int, bool, string) {
	if i >= len(text) {
		// A trailing ESC with nothing after it yet.
		return i, false, "\x1b"
	}
	ch, size := utf8.DecodeRuneInString(text[i:])
	if endsEscape(ch) {
		// An ESC a line ends.
		return i, false, ""
	}
	i += size
	switch ch {
	// CSI: parameter and intermediate bytes up to a final byte.
	case '[':
		for i < len(text) && !endsEscape(rune(text[i])) {
			final := text[i]
			i++
			if final >= '@' && final <= '~' {
				return i, false, ""
			}
		}
		if i >= len(text) {
			return i, false, "\x1b["
		}
		return i, false, ""
	// OSC, DCS, SOS, PM, and APC all carry a string payload.
	case ']', 'P', 'X', '^', '_':
		next, more, ended := consumeStringBody(text, i)
		if !ended {
			return next, more, "\x1b" + string(ch)
		}
		return next, more, ""
	// Two-byte sequences: charset selection (ESC ( B), ESC # 8, ESC SP F.
	case '(', ')', '*', '+', '-', '.', '/', '#', '%', ' ':
		if i >= len(text) {
			return i, false, "\x1b" + string(ch)
		}
		if second, size := utf8.DecodeRuneInString(text[i:]); !endsEscape(second) {
			i += size
		}
		return i, false, ""
	}
	// Everything else is a complete one-byte escape: ESC 7, ESC 8, ESC M,
	// ESC =.
	return i, false, ""
}

// endsEscape is whether ch aborts an escape sequence: a line break or a
// cancel control is never part of one, so a sequence that output leaves
// open cannot swallow the line after it. The main loop then handles ch.
func endsEscape(ch rune) bool {
	return ch == '\n' || ch == '\r' || ch == '\x18' || ch == '\x1a'
}

// consumeStringBody consumes a string payload, which ends at BEL or at ST
// (ESC \). A line break or a cancel control aborts it instead, so one
// malformed OSC cannot swallow the rest of a transcript. It reports whether
// the payload ended before text did.
func consumeStringBody(text string, i int) (int, bool, bool) {
	for i < len(text) {
		switch {
		case endsEscape(rune(text[i])):
			return i, false, true
		case text[i] == '\x07':
			return i + 1, false, true
		case text[i] == '\x1b':
			return i + 1, true, true
		}
		i++
	}
	return i, false, false
}

// MaterializedContentText is the text of stored prompt content blocks exactly
// as the user wrote it, without Mjolnir's hidden context. It is data: agents,
// reviewers, the classifiers and prompt history read it, so it keeps escape
// sequences and controls. Code that draws it, and the history index, apply
// SanitizeTerminalText to the joined text, as for MaterializedChunksText.
func MaterializedContentText(content []json.RawMessage) string {
	texts := make([]string, 0, len(content))
	for _, value := range content {
		if text := materializedValueText(value); text != "" {
			texts = append(texts, text)
		}
	}
	return StripHiddenPromptContext(strings.Join(texts, "\n"))
}

// TranscriptRole is what produced a transcript item, as a stable wire name.
//
// The chat view has its own role enum shaped around how it renders; this is
// the name the HTTP API publishes, so it changes only when the transcript
// model does.
type TranscriptRole string

const (
	TranscriptRoleUser         TranscriptRole = "user"
	TranscriptRoleAgent        TranscriptRole = "agent"
	TranscriptRoleMessage      TranscriptRole = "message"
	TranscriptRoleThought      TranscriptRole = "thought"
	TranscriptRoleTool         TranscriptRole = "tool"
	TranscriptRoleTerminal     TranscriptRole = "terminal"
	TranscriptRolePlan         TranscriptRole = "plan"
	TranscriptRolePlanProposal TranscriptRole = "plan_proposal"
	TranscriptRoleSystem       TranscriptRole = "system"
)

func (r TranscriptRole) AsStr() string { return string(r) }

func (r TranscriptRole) StorageKind() string {
	if r == TranscriptRoleTerminal {
		return "terminal_output"
	}
	return r.AsStr()
}

func TranscriptItemRole(body TranscriptBody) string {
	return TranscriptBodyRole(body).AsStr()
}

func MessageItemID(eventKey string) string { return "message:" + eventKey }

// MaterializedAgentMessageText recovers an assistant message by its stable
// transcript identity.
func MaterializedAgentMessageText(items []TranscriptItem, stableID string) (string, bool) {
	for i := range items {
		if items[i].StableID != stableID {
			continue
		}
		if agent, ok := items[i].Body.(TranscriptBodyAgent); ok {
			return MaterializedChunksText(agent.Chunks), true
		}
		return "", false
	}
	return "", false
}

// MaterializedChunksText is the text of stored content chunks exactly as the
// agent wrote it. It is data: a parent agent, the daemon and the classifiers
// read it, so it keeps escape sequences and controls. Code that draws it, and
// the history index, which is a redacted search copy of what a reader sees,
// apply SanitizeTerminalText to the joined text.
func MaterializedChunksText(chunks []json.RawMessage) string {
	return materializedChunksText(chunks, ContentBlockText)
}

// MaterializedReplyText is the text of the stored text chunks alone, joined
// as the agent wrote them: images, audio and resources add nothing. It is
// what the worker judges when it names a turn's reply (replyChunkDraws) and
// keeps in its assessment history, which see text chunks only and carry an
// open escape sequence from one to the next, so the daemon's rebuilt
// evidence reads it too.
func MaterializedReplyText(chunks []json.RawMessage) string {
	return materializedChunksText(chunks, func(content *acp.ContentBlock) (string, bool) {
		if content.Text == nil {
			return "", false
		}
		return content.Text.Text, true
	})
}

func materializedChunksText(chunks []json.RawMessage, blockText func(*acp.ContentBlock) (string, bool)) string {
	var text strings.Builder
	for _, value := range chunks {
		var chunk acp.ContentChunk
		if err := json.Unmarshal(value, &chunk); err != nil {
			slog.Warn("could not decode a stored content chunk", "error", err)
			continue
		}
		if block, ok := blockText(&chunk.Content); ok {
			text.WriteString(block)
		}
	}
	return text.String()
}

func materializedValueText(value json.RawMessage) string {
	var block acp.ContentBlock
	if err := json.Unmarshal(value, &block); err == nil {
		if text, ok := ContentBlockText(&block); ok {
			return text
		}
	}
	if text, ok := transcriptParse(value).(string); ok {
		return text
	}
	encoded, err := transcriptNormalizeValue(value)
	if err != nil {
		return "[content]"
	}
	return string(encoded)
}

// ToolStatusOf maps an ACP tool call status. (Rust tool_status; renamed
// because ToolStatus is the type.)
func ToolStatusOf(status acp.ToolCallStatus) ToolStatus {
	switch status {
	case acp.ToolCallStatusInProgress:
		return ToolStatusRunning
	case acp.ToolCallStatusCompleted:
		return ToolStatusCompleted
	case acp.ToolCallStatusFailed:
		return ToolStatusFailed
	default:
		return ToolStatusPending
	}
}

func ContentBlockText(content *acp.ContentBlock) (string, bool) {
	switch {
	case content.Text != nil:
		return content.Text.Text, true
	case content.Image != nil:
		return "[image]", true
	case content.Audio != nil:
		return "[audio]", true
	case content.ResourceLink != nil:
		reference, err := FileReference(content.ResourceLink)
		switch {
		case err != nil:
			return "[invalid file attachment]", true
		case reference != nil:
			return fmt.Sprintf("[file: %s]", reference.Filename), true
		}
		return fmt.Sprintf("[%s](%s)", content.ResourceLink.Name, content.ResourceLink.URI), true
	case content.Resource != nil:
		switch resource := content.Resource.Resource; {
		case resource.TextResourceContents != nil:
			return resource.TextResourceContents.Text, true
		case resource.BlobResourceContents != nil:
			return fmt.Sprintf("[embedded resource: %s]", resource.BlobResourceContents.URI), true
		}
		return "[embedded resource]", true
	}
	return "", false
}

// TruncateStringStart keeps the last maximumBytes bytes of value, moving
// the cut forward to a character boundary. It reports whether it cut.
func TruncateStringStart(value *string, maximumBytes int) bool {
	if len(*value) <= maximumBytes {
		return false
	}
	start := len(*value) - maximumBytes
	for start < len(*value) && !transcriptIsCharBoundary(*value, start) {
		start++
	}
	*value = (*value)[start:]
	return true
}

func transcriptIsCharBoundary(s string, i int) bool {
	return i == 0 || i == len(s) || (s[i]&0xC0) != 0x80
}

// ToolStatus is the ACP tool states needed to keep a compact tool block
// visually useful. It serializes with the Rust variant names.
type ToolStatus string

const (
	ToolStatusPending   ToolStatus = "Pending"
	ToolStatusRunning   ToolStatus = "Running"
	ToolStatusCompleted ToolStatus = "Completed"
	ToolStatusFailed    ToolStatus = "Failed"
)

// PlanStatus serializes with the Rust variant names.
type PlanStatus string

const (
	PlanStatusPending   PlanStatus = "Pending"
	PlanStatusRunning   PlanStatus = "Running"
	PlanStatusCompleted PlanStatus = "Completed"
)

type PlanLine struct {
	Text   string     `json:"text"`
	Status PlanStatus `json:"status"`
}

func (l *PlanLine) UnmarshalJSON(data []byte) error {
	type plain PlanLine
	return transcriptStrictDecode(data, (*plain)(l), false)
}

// ---------------------------------------------------------------------------
// serde emulation shared by the session modules (transcript, archive,
// attachment, mailbox, elicitation, history, subagent, usage).
//
// Struct tags drive it: a field is required unless it is a pointer, has
// omitempty, or carries `serde:"default"` (serde's #[serde(default)] without
// skip_serializing_if). Anonymous embedded structs are flattened.

// transcriptMarshal encodes v as serde_json does: compact, without Go's HTML
// escaping of <, > and &.
func transcriptMarshal(v any) ([]byte, error) {
	return SerdeJSON(v)
}

// transcriptMarshalTagged encodes fields as an object that starts with
// tagKey: tag, as serde's internally tagged enums write a variant.
func transcriptMarshalTagged(tagKey, tag string, fields any) ([]byte, error) {
	key, err := transcriptMarshal(tagKey)
	if err != nil {
		return nil, err
	}
	value, err := transcriptMarshal(tag)
	if err != nil {
		return nil, err
	}
	out := append([]byte{'{'}, key...)
	out = append(out, ':')
	out = append(out, value...)
	if fields != nil {
		body, err := transcriptMarshal(fields)
		if err != nil {
			return nil, err
		}
		if len(body) > 2 {
			out = append(out, ',')
			out = append(out, body[1:len(body)-1]...)
		}
	}
	return append(out, '}'), nil
}

// transcriptMarshalAdjacent encodes an adjacently tagged variant
// ({tagKey: tag, contentKey: content}); a nil content is a unit variant,
// which serde writes with the tag alone.
func transcriptMarshalAdjacent(tagKey, tag, contentKey string, content any) ([]byte, error) {
	members := []transcriptMember{{tagKey, tag}}
	if content != nil {
		members = append(members, transcriptMember{contentKey, content})
	}
	return transcriptMarshalMembers(members)
}

type transcriptMember struct {
	key   string
	value any
}

// transcriptMarshalMembers encodes members as one object, in order.
func transcriptMarshalMembers(members []transcriptMember) ([]byte, error) {
	out := []byte{'{'}
	for i, member := range members {
		if i > 0 {
			out = append(out, ',')
		}
		key, err := transcriptMarshal(member.key)
		if err != nil {
			return nil, err
		}
		value, err := transcriptMarshal(member.value)
		if err != nil {
			return nil, err
		}
		out = append(out, key...)
		out = append(out, ':')
		out = append(out, value...)
	}
	return append(out, '}'), nil
}

// transcriptObject splits a JSON object into its members.
func transcriptObject(data []byte) (map[string]json.RawMessage, error) {
	return serdejson.Check(data, nil, serdejson.Options{})
}

// transcriptTag reads the string tag member of an internally or adjacently
// tagged enum. serde refuses a tag given twice. Once it has the tag, a unit
// variant of an internally tagged enum is read through serde's
// InternallyTaggedUnitVisitor, which skips every other member, also under
// deny_unknown_fields: the Rust build takes `{"action":"decline","x":1}`.
// So the decoders here check nothing more for a unit variant.
func transcriptTag(data []byte, tagKey, what string) (string, error) {
	tags := 0
	members, _, err := serdejson.ReadObject(data, func(name string) error {
		if name == tagKey {
			if tags++; tags > 1 {
				return fmt.Errorf("duplicate field `%s`", tagKey)
			}
		}
		return nil
	})
	if err == nil && members == nil {
		// Not an object: the error transcriptObject words for it.
		members, err = transcriptObject(data)
	}
	if err != nil {
		return "", err
	}
	raw, ok := members[tagKey]
	if !ok {
		return "", fmt.Errorf("missing field `%s`", tagKey)
	}
	var tag string
	if err := json.Unmarshal(raw, &tag); err != nil {
		return "", fmt.Errorf("invalid %s tag: %w", what, err)
	}
	return tag, nil
}

func transcriptUnknownVariant(tag string, expected ...string) error {
	return fmt.Errorf("unknown variant `%s`, %s", tag, transcriptExpected(expected))
}

// transcriptExpected words a list of names as serde's error messages do.
func transcriptExpected(names []string) string { return serdejson.Expected(names) }

// transcriptFields lists a struct type's JSON member names and the required
// ones, following the struct-tag rules in package serdejson.
func transcriptFields(t reflect.Type) (known, required []string) {
	s := serdejson.Of(t)
	return s.Known, s.Required
}

// transcriptStrictDecode decodes data into v (a pointer to a struct without
// its own UnmarshalJSON), rejecting a missing required member, and with deny
// any member that is neither a field of v nor one of extraKnown (the tag
// members of an enum).
func transcriptStrictDecode(data []byte, v any, deny bool, extraKnown ...string) error {
	return serdejson.Decode(data, v, serdejson.Options{Deny: deny, Extra: extraKnown})
}

// transcriptNormalizeValue parses any JSON value and writes it back as
// serde_json::Value would (compact, preserve_order).
func transcriptNormalizeValue(data []byte) (json.RawMessage, error) {
	value, err := jsonvalue.Parse(data)
	if err != nil {
		return nil, err
	}
	return jsonvalue.Marshal(value)
}

// transcriptParse reads a stored JSON value in jsonvalue form; nil when it
// is not valid JSON.
func transcriptParse(data []byte) any {
	value, err := jsonvalue.Parse(data)
	if err != nil {
		return nil
	}
	return value
}

// transcriptGet is serde_json::Value::get with a string key: a member of an
// object, absent for anything else.
func transcriptGet(value any, key string) (any, bool) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// transcriptGetStr is value.get(key).and_then(Value::as_str).
func transcriptGetStr(value any, key string) (string, bool) {
	member, ok := transcriptGet(value, key)
	if !ok {
		return "", false
	}
	text, ok := member.(string)
	return text, ok
}

// transcriptValueEqual is serde_json::Value equality on jsonvalue values:
// object members compare by key whatever their order, as Rust's Map does.
func transcriptValueEqual(a, b any) bool {
	switch x := a.(type) {
	case jsonvalue.Object:
		y, ok := b.(jsonvalue.Object)
		if !ok || len(x) != len(y) {
			return false
		}
		for _, member := range x {
			other, ok := y.Get(member.Key)
			if !ok || !transcriptValueEqual(member.Value, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !transcriptValueEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	}
	if _, ok := b.(jsonvalue.Object); ok {
		return false
	}
	if _, ok := b.([]any); ok {
		return false
	}
	return jsonvalue.Equal(a, b)
}

// TranscriptValuesEqual compares two Go values as Rust's derived PartialEq
// compares the types they port: by their serialized JSON values, so stored
// serde_json::Value members compare as Values.
func TranscriptValuesEqual(a, b any) bool {
	left, leftErr := transcriptMarshal(a)
	right, rightErr := transcriptMarshal(b)
	if leftErr != nil || rightErr != nil {
		return false
	}
	return transcriptValueEqual(transcriptParse(left), transcriptParse(right))
}

// transcriptNonNilValues writes a nil list of values as [], as serde writes
// an empty Vec.
func transcriptNonNilValues(values []json.RawMessage) []json.RawMessage {
	if values == nil {
		return []json.RawMessage{}
	}
	return values
}

// transcriptAsU64 is serde_json::Value::as_u64.
func transcriptAsU64(value any) (uint64, bool) {
	switch number := value.(type) {
	case int64:
		if number >= 0 {
			return uint64(number), true
		}
	case uint64:
		return number, true
	}
	return 0, false
}
