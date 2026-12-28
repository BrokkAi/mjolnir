// Port of brokk-sessionwiki 0.34.30 src/model.rs.
//
// Mjolnir never serializes Message or Session itself (it builds
// its own JSON from their fields), so they carry no JSON encoding yet; the
// crate's Serialize forms are only used by the standalone command.

package nativeparser

import (
	"errors"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// Role is who wrote a message. Serialized in lowercase.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Label is the role's lowercase name.
func (r Role) Label() string { return string(r) }

// ParseRole is Role's FromStr.
func ParseRole(value string) (Role, error) {
	switch role := Role(value); role {
	case RoleUser, RoleAssistant, RoleTool:
		return role, nil
	}
	return "", errors.New("role must be user, assistant, or tool")
}

// Message is one message of a session.
type Message struct {
	Role Role
	Text string
	// Ts is nil when the message has no timestamp.
	Ts *time.Time
	// Tool is the structured tool data, or nil.
	Tool ToolEvent
	// IsThought is true for assistant reasoning summaries.
	IsThought bool
}

// ToolEvent is structured tool data before or after the shared summary pass
// (serde: tag "kind", content "value", snake_case). The variants have pointer
// receivers so a summary can be changed in place through the interface.
//
//sumtype:decl
type ToolEvent interface {
	isToolEvent()
}

// ToolEventPart is a tool call or result before pairing.
type ToolEventPart struct {
	Part ToolPart
}

// ToolEventSummary is paired tool data after its compact line is rendered.
type ToolEventSummary struct {
	Summary ToolSummary
}

func (*ToolEventPart) isToolEvent()    {}
func (*ToolEventSummary) isToolEvent() {}

// ToolPart is a tool call or result emitted by an adapter before pairing.
//
//sumtype:decl
type ToolPart interface {
	isToolPart()
}

type ToolPartCall struct {
	Call ToolCall
}

type ToolPartResult struct {
	Result ToolResult
}

func (ToolPartCall) isToolPart()   {}
func (ToolPartResult) isToolPart() {}

// ToolCall is SessionWiki's model of a tool call (not ACP's).
type ToolCall struct {
	input *historyInput
	ID    *string
	Name  string
	// Args is a JSON value in acp-go's jsonvalue representation.
	Args any
}

type ToolResult struct {
	retainOutput bool // Keep bounded, redacted Codex custom output in compact history.
	CallID       *string
	Text         string
	IsError      bool
}

// ToolSummary is paired tool data retained in memory after its compact line
// is rendered.
type ToolSummary struct {
	resultID     *string
	retainOutput bool
	input        *historyInput
	Name         string
	// Args is a JSON value in acp-go's jsonvalue representation.
	Args   any
	Output *string
	// Outcome is a send_message's extracted outcome text (e.g.
	// "accepted via mailbox"), read only to render the summary line.
	// It is never stored as output: full-output storage and
	// RenderOutput read Output only.
	Outcome string
	IsError *bool
	Lines   *int
	// ErrorSnippet, when set, is rendered as-is after
	// "⇒ error · N lines — ". It carries an already-unwrapped snippet
	// (transcript.ToolErrorSnippet) that Output itself holds, which
	// RenderSummary would otherwise recut. In-memory only; the compact
	// line is what persists.
	ErrorSnippet *string
}

// Session is one parsed session.
type Session struct {
	// ObservedID binds readers with an embedded session identifier to
	// the transcript they actually read. Path and database keys are fixed.
	ObservedID *string
	// Incomplete means the reader omitted records due to size or damage. The
	// recovered messages can be inspected but cannot replace durable history.
	Incomplete bool
	// ID is a short stable id derived from the file path (FNV-1a hash, hex).
	ID      string
	Tool    string
	Path    string
	Project string
	// RawCwd is the literal native working directory, when parsing the
	// source provides it.
	RawCwd *string
	// OperationalEditedPaths are literal paths backed by the adapter's
	// native write evidence.
	OperationalEditedPaths []string
	// CompactedPrefix: the source begins with compacted history before its
	// first real prompt.
	CompactedPrefix bool
	Started         *time.Time
	Ended           *time.Time
	Title           string
	// Subagent is true for subagent transcripts spawned inside a parent
	// session.
	Subagent bool
	Messages []Message
}

// NewToolCallMessage is Message::tool_call: a tool message carrying a call
// before pairing.
func NewToolCallMessage(ts *time.Time, call ToolCall) Message {
	// Keep at most one preview-sized value per ordinary input until pairing.
	// Reduce large patches immediately, before reading the next record.
	if args, err := jsonvalue.Marshal(call.Args); err == nil && len(args) > maxToolOutputBytes {
		call.input = prepareInput(call.Name, args)
		call.Args = nil
	}
	return Message{Role: RoleTool, Ts: ts, Tool: &ToolEventPart{Part: ToolPartCall{Call: call}}}
}

// NewToolResultMessage is Message::tool_result: a tool message carrying a
// result before pairing.
func NewToolResultMessage(ts *time.Time, result ToolResult) Message {
	return Message{Role: RoleTool, Ts: ts, Tool: &ToolEventPart{Part: ToolPartResult{Result: result}}}
}

// StoreReport is one discovered session store on disk (for `scan`).
type StoreReport struct {
	Tool   string
	Root   string
	Files  int
	Bytes  uint64
	Oldest *time.Time
	Newest *time.Time
}
