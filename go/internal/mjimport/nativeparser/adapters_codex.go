// Port of brokk-sessionwiki 0.34.30 src/adapters/codex.rs.

package nativeparser

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Codex reads Codex rollouts, live or archived.
//
// Codex CLI stores one JSONL rollout per session under
// `~/.codex/sessions/YYYY/MM/DD/rollout-<ts>-<uuid>.jsonl`, and compresses
// older ones in place to `.jsonl.zst`. Lines carry a `type` plus a `payload`;
// the schema has shifted across versions, so both `response_item` and
// `event_msg` shapes are handled.
//
// Archiving a thread moves its rollout to `~/.codex/archived_sessions/`, laid
// out the same way; CodexArchivedIn reads that directory.
//
// CodexDefault reads the stock `~/.codex` install. An embedder that runs
// several Codex installs in different homes builds one adapter per install
// with CodexInHome.
type Codex struct {
	AdapterDefaults
	// root is the explicit rollout directory, or nil for dir under the stock
	// home.
	root *string
	dir  string
}

// CodexDefault is `Codex::default()`: the live rollouts at their stock
// location.
func CodexDefault() *Codex {
	return &Codex{dir: "sessions"}
}

// CodexInHome is an adapter for the Codex install rooted at home (e.g.
// `~/.codex2`). The sessions sub-directory layout is the adapter's business,
// not the caller's.
func CodexInHome(home string) *Codex {
	root := codexJoin(home, "sessions")
	return &Codex{root: &root, dir: "sessions"}
}

// CodexArchived is `Codex::archived()`: the archived rollouts of the stock
// install.
func CodexArchived() *Codex {
	return &Codex{dir: "archived_sessions"}
}

// CodexArchivedIn is the archived rollouts of the Codex install rooted at
// home.
func CodexArchivedIn(home string) *Codex {
	root := codexJoin(home, "archived_sessions")
	return &Codex{root: &root, dir: "archived_sessions"}
}

// codexJoin is PathBuf::join: an absolute name replaces the base, and no
// separator is added to a base that is empty or already ends with one. The
// result is not cleaned, so a key built from it keeps the spelling it was
// given.
func codexJoin(base, name string) string {
	if filepath.IsAbs(name) || base == "" {
		return name
	}
	if strings.HasSuffix(base, string(filepath.Separator)) {
		return base + name
	}
	return base + string(filepath.Separator) + name
}

// codexTags is Routing::tags: the record's type, its payload's type and its
// payload item's type.
type codexTags struct {
	kind    string
	payload *string
	item    *string
}

func (t codexTags) payloadIs(names ...string) bool {
	return t.payload != nil && slices.Contains(names, *t.payload)
}

func (t codexTags) itemIs(names ...string) bool {
	return t.item != nil && slices.Contains(names, *t.item)
}

// codexStruct is the member values serde's derived Deserialize reads for a
// struct from a JSON value: an object by member name (members the struct does
// not declare are skipped), or an array by position. present[i] is false for a
// field the value does not give.
func codexStruct(value any, names ...string) (values []any, present []bool, ok bool) {
	values = make([]any, len(names))
	present = make([]bool, len(names))
	switch v := value.(type) {
	case jsonvalue.Object:
		for i, name := range names {
			values[i], present[i] = v.Get(name)
		}
		return values, present, true
	case []any:
		// visit_seq reads one element per field, and serde_json refuses a
		// sequence with elements left over.
		if len(v) != len(names) {
			return nil, nil, false
		}
		for i := range names {
			values[i], present[i] = v[i], true
		}
		return values, present, true
	}
	return nil, nil, false
}

// codexOptString is an `Option<String>` field: absent and null are None, a
// string is Some, anything else is a decode error.
func codexOptString(value any, present bool) (*string, bool) {
	if !present || value == nil {
		return nil, true
	}
	text, ok := value.(string)
	if !ok {
		return nil, false
	}
	return &text, true
}

// codexReqString is a `String` field: it must be given, as a string.
func codexReqString(value any, present bool) (string, bool) {
	if !present {
		return "", false
	}
	text, ok := value.(string)
	return text, ok
}

// codexRouting is the `Routing` struct: just the routing tags of a record.
// Unknown fields (including tool payloads and compaction history) are
// skipped.
type codexRouting struct {
	kind    string
	payload *codexPayloadRouting
}

type codexPayloadRouting struct {
	kind   *string
	item   *codexItemRouting
	callID *string
	turnID *string
}

type codexItemRouting struct {
	id     *string
	kind   *string
	status *string
}

func decodeCodexRouting(value any) (*codexRouting, bool) {
	fields, present, ok := codexStruct(value, "type", "payload")
	if !ok {
		return nil, false
	}
	route := &codexRouting{}
	if route.kind, ok = codexReqString(fields[0], present[0]); !ok {
		return nil, false
	}
	if present[1] && fields[1] != nil {
		payload, ok := decodeCodexPayloadRouting(fields[1])
		if !ok {
			return nil, false
		}
		route.payload = payload
	}
	return route, true
}

func decodeCodexPayloadRouting(value any) (*codexPayloadRouting, bool) {
	fields, present, ok := codexStruct(value, "type", "item", "call_id", "turn_id")
	if !ok {
		return nil, false
	}
	payload := &codexPayloadRouting{}
	if payload.kind, ok = codexOptString(fields[0], present[0]); !ok {
		return nil, false
	}
	if present[1] && fields[1] != nil {
		itemFields, itemPresent, ok := codexStruct(fields[1], "id", "type", "status")
		if !ok {
			return nil, false
		}
		item := &codexItemRouting{}
		if item.id, ok = codexOptString(itemFields[0], itemPresent[0]); !ok {
			return nil, false
		}
		if item.kind, ok = codexOptString(itemFields[1], itemPresent[1]); !ok {
			return nil, false
		}
		if item.status, ok = codexOptString(itemFields[2], itemPresent[2]); !ok {
			return nil, false
		}
		payload.item = item
	}
	if payload.callID, ok = codexOptString(fields[2], present[2]); !ok {
		return nil, false
	}
	if payload.turnID, ok = codexOptString(fields[3], present[3]); !ok {
		return nil, false
	}
	return payload, true
}

func (r *codexRouting) tags() codexTags {
	tags := codexTags{kind: r.kind}
	if r.payload != nil {
		tags.payload = r.payload.kind
		if r.payload.item != nil {
			tags.item = r.payload.item.kind
		}
	}
	return tags
}

func codexDialogueRoute(tags codexTags) bool {
	switch tags.kind {
	case "message":
		return true
	case "response_item":
		return tags.payloadIs("message")
	case "event_msg":
		return tags.payloadIs("user_message", "agent_message") ||
			(tags.payloadIs("item_completed") && tags.itemIs("UserMessage", "AgentMessage"))
	}
	return false
}

// codexTurnBoundary is turn_boundary: the turn a record starts (the empty
// string for the end of one), or false for a record that is no boundary.
func codexTurnBoundary(kind string, payloadKind *string, turnID *string) (string, bool) {
	if kind != "event_msg" || payloadKind == nil {
		return "", false
	}
	switch *payloadKind {
	case "task_started", "turn_started":
		if turnID == nil {
			return "", true
		}
		return *turnID, true
	case "task_complete", "turn_complete", "turn_aborted":
		return "", true
	}
	return "", false
}

func codexRolloutSuffix(path string) (string, bool) {
	name, ok := fileNameOf(path)
	if !ok || !utf8.ValidString(name) {
		return "", false
	}
	stem, ok := strings.CutSuffix(name, ".jsonl.zst")
	if !ok {
		if stem, ok = strings.CutSuffix(name, ".jsonl"); !ok {
			return "", false
		}
	}
	rollout, ok := strings.CutPrefix(stem, "rollout-")
	if !ok {
		return "", false
	}
	split := len(rollout) - 36
	if split < 0 || (split < len(rollout) && !utf8.RuneStart(rollout[split])) {
		return "", false
	}
	prefix, id := rollout[:split], rollout[split:]
	if !strings.HasSuffix(prefix, "-") {
		return "", false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		switch i {
		case 8, 13, 18, 23:
			if b != '-' {
				return "", false
			}
		default:
			if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
				return "", false
			}
		}
	}
	return id, true
}

// codexEqStr is `value == "text"`.
func codexEqStr(value any, text string) bool {
	s, ok := value.(string)
	return ok && s == text
}

// NativeID is the id in the rollout's `session_meta` header record, else the
// UUID in its file name.
func (a *Codex) NativeID(key string) (string, bool) {
	id, ok, _ := a.NativeIDDefinitive(key)
	return id, ok
}

func codexHeaderID(v any) (string, bool) {
	if !codexEqStr(jsIndex(v, "type"), "session_meta") {
		return "", false
	}
	return jsNonblank(jsPath(v, "payload", "id"))
}
func (a *Codex) NativeIDDefinitive(key string) (string, bool, bool) {
	id, _, definitive := codexRolloutIdentity(key)
	return id, id != "", definitive
}

func codexRolloutIdentity(key string) (id string, subagent, definitive bool) {
	// A filename is a usable fallback only after reading valid records.
	// The metadata record itself may include a large prompt.
	var scan recordScan
	seen := false
	for line, err := range sessionRecords(key) {
		if err != nil {
			scan.incomplete = true
			break
		}
		record, ok := scan.readRecord(line)
		if !ok {
			continue
		}
		seen = true
		if id, ok := codexHeaderID(record); ok {
			return id, codexIsSubagentMeta(record), !scan.incomplete
		}
	}
	id, _ = codexRolloutSuffix(key)
	return id, false, seen && !scan.incomplete
}

func (a *Codex) Name() string { return "codex" }

func (a *Codex) Root() (string, bool) {
	if a.root != nil {
		return *a.root, true
	}
	home, ok := core.UserHome()
	if !ok {
		return "", false
	}
	return codexJoin(codexJoin(home, ".codex"), a.dir), true
}

// ReconcileScope: every install speaks only for the rows under the root it
// scans.
func (a *Codex) ReconcileScope() (string, bool) {
	root, ok := a.Root()
	if !ok {
		return "", false
	}
	return rootScope(&root)
}

// codexWalk is walkdir's default walk of root: the root first, then its
// entries without following symlinks (a symlinked root is followed). visit
// gets each entry, and errors go to onError.
func codexWalk(ctx context.Context, root string, visit func(path string, entry fs.DirEntry), onError func()) {
	walkRoot := root
	if info, err := os.Lstat(root); err == nil && core.ModeIsLink(info.Mode()) {
		if target, err := os.Stat(root); err == nil && target.IsDir() {
			walkRoot = root + string(filepath.Separator)
		}
	}
	// The error is reported through onError and the walk goes on, as
	// walkdir's `filter_map(ok_or_flag)` does.
	_ = filepath.WalkDir(walkRoot, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return fs.SkipAll
		}
		if err != nil {
			onError()
			return nil
		}
		visit(path, entry)
		return nil
	})
}

func (a *Codex) Discover() Discovered { return a.discover(context.Background()) }

func (a *Codex) discover(ctx context.Context) Discovered {
	root, ok := a.Root()
	if !ok {
		return Discovered{}
	}
	if _, err := os.Stat(root); err != nil {
		return Discovered{} // no store on this machine - normal
	}
	var files []string
	hadError := false
	codexWalk(ctx, root, func(path string, entry fs.DirEntry) {
		if !entry.Type().IsRegular() {
			return
		}
		name := entry.Name()
		if strings.HasPrefix(name, "rollout-") && (strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst")) {
			files = append(files, path)
		}
	}, func() { hadError = true })
	return Discovered{Files: files, HadError: hadError}
}

func (a *Codex) Parse(path string) (*Session, error) {
	return parseFile(context.Background(), a, path)
}

// CodexRollout tracks one worker's prompt at a time. Results consumes Begin.
type CodexRollout struct {
	home, thread, path string
	before             fs.FileInfo
	active             bool
}

func (r *CodexRollout) discover(ctx context.Context) error {
	found := CodexInHome(r.home).discover(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if found.HadError {
		return errors.New("incomplete Codex rollout discovery")
	}
	for _, path := range found.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		stem, ok := strings.CutSuffix(filepath.Base(path), ".jsonl")
		if !ok {
			continue
		}
		base, _, _ := strings.Cut(stem, "_")
		if !strings.HasSuffix(base, "-"+r.thread) {
			continue
		}
		if r.path != "" {
			return errors.New("ambiguous Codex rollout")
		}
		r.path = path
	}
	return nil
}

func (r *CodexRollout) validate(f *os.File) error {
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && err != io.EOF {
		return err
	}
	v, _ := jsParse(line)
	if id, ok := codexHeaderID(v); !ok || id != r.thread {
		return errors.New("Codex rollout session_meta mismatch")
	}
	return nil
}

// Begin snapshots EOF. Codex may create the file during the first prompt.
func (r *CodexRollout) Begin(ctx context.Context, home, threadID string) error {
	path, previous := r.path, r.before
	if home != r.home || threadID != r.thread {
		path, previous = "", nil
	}
	*r = CodexRollout{home: home, thread: threadID, path: path}
	if err := ctx.Err(); err != nil {
		return err
	}
	if home == "" || threadID == "" {
		return errors.New("missing Codex home or thread ID")
	}
	if path == "" {
		if err := r.discover(ctx); err != nil {
			r.path = ""
			return err
		}
	}
	if r.path != "" {
		f, err := os.Open(r.path)
		if err != nil {
			r.path = ""
			return err
		}
		defer f.Close() //nolint:errcheck // read-only
		if r.before, err = f.Stat(); err != nil {
			return err
		}
		if r.before.Size() > 0 && (previous == nil || previous.Size() == 0 || !os.SameFile(previous, r.before)) {
			if err := r.validate(f); err != nil {
				r.before = nil
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.active = true
	return nil
}

// Results reads only the prompt's byte range through the importer's decoder.
// Ephemeral threads may never create a rollout. Once discovered, a missing
// file is a read error.
func (r *CodexRollout) Results(ctx context.Context) ([]schema.ToolCall, error) {
	if !r.active {
		return nil, nil
	}
	r.active = false
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.path == "" {
		if err := r.discover(ctx); err != nil {
			r.path = ""
			return nil, err
		}
		if r.path == "" {
			return nil, nil
		}
	}
	f, err := os.Open(r.path)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only
	now, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var start int64
	if r.before != nil {
		start = r.before.Size()
		if !os.SameFile(r.before, now) || now.Size() < start {
			r.before = nil
			return nil, errors.New("Codex rollout replaced or truncated")
		}
	}
	if start == 0 {
		if err := r.validate(f); err != nil {
			return nil, err
		}
	}
	lines := func(yield func(string) bool) {
		reader := bufio.NewReader(io.NewSectionReader(f, start, now.Size()-start))
		for err == nil {
			if err = ctx.Err(); err != nil {
				return
			}
			line, readErr := reader.ReadString('\n')
			if readErr != nil && readErr != io.EOF {
				err = readErr
				return
			}
			if len(line) > 0 && !yield(line) {
				return
			}
			if readErr == io.EOF {
				return
			}
		}
	}
	session := CodexInHome(r.home).readLines(r.path, lines, true)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.before = now
	FoldToolParts(session)
	var calls []schema.ToolCall
	for i, m := range session.Messages {
		event, ok := m.Tool.(*ToolEventSummary)
		if !ok {
			continue
		}
		s := &event.Summary
		if !s.retainOutput {
			continue
		}
		id := codexDeref(s.resultID)
		if id == "" {
			id = fmt.Sprintf("codex-result-%d-%d", start, i)
		}
		call, _, err := s.compactCall(schema.ToolCallId(id))
		if err != nil {
			return nil, err
		}
		if call.RawOutput != nil {
			calls = append(calls, call)
		}
	}
	if session.Incomplete {
		return calls, errors.New("unreadable record in Codex rollout")
	}
	return calls, nil
}

func (a *Codex) readTranscript(path string, input *transcriptInput) (*Session, error) {
	return a.readLines(path, input.stream(path), false), nil
}

func (a *Codex) readLines(path string, lines iter.Seq[string], customOnly bool) *Session {
	var messages []Message
	evidence := &codexEvidence{patches: newCodexPatches()}

	mirrors := newCodexMirrors()
	// An MCP call's failure is stated only in its `mcp_tool_call_end` event;
	// the `function_call_output` carries the text alone.
	failedMCPCalls := map[string]bool{}
	var started, ended *time.Time
	observeTimestamp := func(ts *time.Time) {
		if ts != nil {
			if started == nil {
				started = ts
			}
			ended = ts
		}
	}
	// Some rollouts record an MCP call only as its end event. Those are
	// indexed from the event, unless a `function_call` already stands for
	// the same call - by id, or by identical arguments under another id.
	var functionCallIDs map[string]bool
	var functionCallArgs map[[32]byte]bool
	var mcpServerByCallID map[string]string
	if !customOnly {
		functionCallIDs, functionCallArgs, mcpServerByCallID = codexFunctionCalls(lines)
	}

	for line := range lines {
		v, ok := evidence.readRecord(line)
		if !ok {
			continue
		}

		route, valid := decodeCodexRouting(v)
		var tags codexTags
		if valid {
			tags = route.tags()
			// The result text alone may not say the edit was declined.
			if tags.kind == "event_msg" && tags.payloadIs("item_completed") && tags.itemIs("FileChange") {
				item := route.payload.item
				evidence.fileChange(v, item.id, item.status)
			}
		}
		if customOnly {
			// ACP already owns dialogue and ordinary tools. Keep only the
			// enclosing script result, distinct from any nested commands.
			kind := jsStrOr(jsPath(v, "payload", "type"))
			if kind != "custom_tool_call" && kind != "custom_tool_call_output" {
				continue
			}
		}
		var ts *time.Time
		if text, ok := jsStr(jsIndex(v, "timestamp")); ok {
			if parsed, ok := parseTS(text); ok {
				ts = &parsed
			}
		}
		observeTimestamp(ts)

		evidence.observe(v)
		if valid {
			if codexDialogueRoute(tags) {
				if row, ok := decodeCodexStreamedDialogue(v); ok {
					if dialogue, turn, ok := row.project(tags); ok {
						evidence.sawPrompt = evidence.sawPrompt || dialogue.role == RoleUser
						if mirrors.firstOccurrence(turn, dialogue) {
							messages = append(messages, dialogue.intoMessage(ts))
						}
					}
				}
				continue
			}
			if route.payload != nil {
				if turn, ok := codexTurnBoundary(tags.kind, tags.payload, route.payload.turnID); ok {
					mirrors.begin(turn)
				}
			}
		}
		switch jsStrOr(jsIndex(v, "type")) {
		case "response_item":
			payload := jsIndex(v, "payload")
			switch kind := jsStrOr(jsIndex(payload, "type")); kind {
			case "function_call":
				var args any
				if rawArgs, ok := jsStr(jsIndex(payload, "arguments")); ok {
					parsed, ok := jsParse(rawArgs)
					if !ok {
						parsed = jsonvalue.Object{{Key: "arguments", Value: rawArgs}}
					}
					args = parsed
				} else {
					args = jsonvalue.Object{}
				}
				args = codexRedactJSONStrings(args)
				name, ok := jsStr(jsIndex(payload, "name"))
				if !ok {
					name = "?"
				}
				callID := codexCallID(payload)
				// Qualify once, here: from the call's own namespace, else
				// from its duplicate end event's server by call id. A
				// namespace-less call whose duplicate event carries a
				// different call id keeps its bare name.
				if namespace, ok := jsStr(jsIndex(payload, "namespace")); ok {
					name = mjolnirQualifiedToolName(namespace, name)
				} else if callID != nil {
					if server, ok := mcpServerByCallID[*callID]; ok {
						name = mjolnirQualifiedToolName(server, name)
					}
				}
				messages = append(messages, NewToolCallMessage(ts, ToolCall{ID: callID, Name: name, Args: args}))
			case "custom_tool_call":
				input := jsStrOr(jsIndex(payload, "input"))
				var name string
				var args any
				if customOnly {
					name = jsStrOr(jsIndex(payload, "name"))
				} else if strings.Contains(input, "*** Begin Patch") {
					_, after, _ := strings.Cut(input, "*** Begin Patch")
					patch := strings.ReplaceAll("*** Begin Patch"+after, "\\n", "\n")
					name, args = "apply_patch", jsonvalue.Object{{Key: "patch", Value: patch}}
				} else if cmd, ok := codexExecCommandCmd(input); ok {
					// The `exec` tool runs a JS snippet; the common shape is
					// `await tools.exec_command({cmd:"..."})`. Surface the
					// command itself, not the wrapper around it.
					name, args = "exec_command", jsonvalue.Object{{Key: "cmd", Value: cmd}}
				} else {
					name, args = "exec", jsonvalue.Object{{Key: "input", Value: input}}
				}
				args = codexRedactJSONStrings(args)
				toolName := name
				if name == "exec" {
					if text, ok := jsStr(jsIndex(payload, "name")); ok {
						toolName = text
					}
				}
				messages = append(messages, NewToolCallMessage(ts, ToolCall{ID: codexCallID(payload), Name: toolName, Args: args}))
			case "function_call_output", "custom_tool_call_output":
				var output string
				var isError bool
				if value, ok := jsGet(payload, "output"); ok {
					output, isError = codexUnwrapOutputValue(value)
				}
				custom := kind == "custom_tool_call_output"
				if custom {
					// Live and adopted transcripts show this text directly.
					output = capBytes(Redact(output), maxToolOutputBytes)
					if output == "" {
						output = "[no text in Codex tool result]"
					}
				} else {
					output = boundedRedactedOutput(output)
				}
				messages = append(messages, NewToolResultMessage(ts, ToolResult{
					retainOutput: custom,
					CallID:       codexCallID(payload),
					Text:         output,
					IsError:      isError,
				}))
			default:
				// Reasoning and other rollout bookkeeping are not user
				// or tool content and remain excluded from the index.
			}
		case "event_msg":
			if !codexEqStr(jsPath(v, "payload", "type"), "mcp_tool_call_end") {
				break
			}
			result, hasResult := jsGet(jsIndex(v, "payload"), "result")
			failed := false
			if hasResult {
				_, hasErr := jsGet(result, "Err")
				isError, _ := jsBool(jsPath(result, "Ok", "isError"))
				failed = hasErr || isError
			}
			var id *string
			if text, ok := jsStr(jsPath(v, "payload", "call_id")); ok {
				id = &text
			}
			if failed && id != nil {
				failedMCPCalls[*id] = true
			}
			var args any = jsonvalue.Object{}
			if value, ok := jsGet(jsPath(v, "payload", "invocation"), "arguments"); ok {
				args = value
			}
			paired := id != nil && functionCallIDs[*id]
			if !paired {
				if digest, ok := codexArgsDigest(args); ok {
					paired = functionCallArgs[digest]
				}
			}
			if !paired {
				args = codexRedactJSONStrings(args)
				name, ok := jsStr(jsPath(v, "payload", "invocation", "tool"))
				if !ok {
					name = "?"
				}
				if server, ok := jsStr(jsPath(v, "payload", "invocation", "server")); ok {
					name = mjolnirQualifiedToolName(server, name)
				}
				messages = append(messages, NewToolCallMessage(ts, ToolCall{ID: id, Name: name, Args: args}))
				var resultValue any
				if hasResult {
					resultValue = result
				}
				messages = append(messages, NewToolResultMessage(ts, ToolResult{
					CallID:  id,
					Text:    boundedRedactedOutput(codexMCPResultText(resultValue, hasResult)),
					IsError: failed,
				}))
			}
		}
	}

	for i := range messages {
		result, ok := toolPartResult(&messages[i])
		if !ok || result.CallID == nil {
			continue
		}
		if failedMCPCalls[*result.CallID] || evidence.patches.failed[*result.CallID] {
			result.IsError = true
			messages[i].Tool = &ToolEventPart{Part: ToolPartResult{Result: result}}
		}
	}
	title := titleFromMessages(messages)
	operationalEditedPaths := evidence.operationalPaths()
	if evidence.nativeID == "" {
		evidence.nativeID, _ = codexRolloutSuffix(path)
	}
	nativeID := evidence.nativeID

	return &Session{
		ObservedID:             &nativeID,
		Incomplete:             evidence.incomplete,
		ID:                     ShortID(path),
		Tool:                   a.Name(),
		Path:                   path,
		Project:                codexDeref(evidence.cwd),
		Started:                started,
		Ended:                  ended,
		Title:                  title,
		Subagent:               evidence.subagent,
		Messages:               messages,
		RawCwd:                 evidence.cwd,
		OperationalEditedPaths: operationalEditedPaths,
		CompactedPrefix:        evidence.compactedPrefix,
	}
}

func codexDeref(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// codexStrPtr is `value.as_str()` as an optional string.
func codexStrPtr(value any) *string {
	if text, ok := value.(string); ok {
		return &text
	}
	return nil
}

// codexDialogueSource is where a dialogue record came from. Its value indexes
// the per-source counts.
type codexDialogueSource int

const (
	codexSourceNone codexDialogueSource = iota - 1
	codexSourceResponse
	codexSourceLegacyEvent
	codexSourceCompleted
)

type codexDialogue struct {
	role   Role
	source codexDialogueSource
	text   string
	key    [32]byte
}

// newCodexDialogue is Dialogue::from_parts: nil when nothing is left of the
// parts.
func newCodexDialogue(role Role, source codexDialogueSource, parts []string) *codexDialogue {
	var lines []string
	for _, text := range parts {
		if strings.TrimSpace(text) == "" || (role == RoleUser && codexIsBoilerplate(text)) {
			continue
		}
		// Model-input attachments carry separate XML-like label blocks.
		// Skip those labels while keeping the user's adjacent text.
		for _, line := range strings.Split(text, "\n") {
			if role != RoleUser || source != codexSourceResponse || !codexAttachmentLabel(strings.TrimSpace(line)) {
				lines = append(lines, line)
			}
		}
	}
	text := strings.TrimSpace(strings.Join(lines, "\n"))
	normalized := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
	if text == "" {
		return nil
	}
	return &codexDialogue{role: role, source: source, text: text, key: sha256.Sum256([]byte(normalized))}
}

func (d *codexDialogue) intoMessage(ts *time.Time) Message {
	return Message{Role: d.role, Text: d.text, Ts: ts}
}

func codexAttachmentLabel(text string) bool {
	return text == "<audio>" || text == "</audio>" || text == "<image>" || text == "</image>" ||
		(strings.HasSuffix(text, ">") &&
			(strings.HasPrefix(text, "<audio name=") || strings.HasPrefix(text, "<image name=")))
}

func codexRoleName(name string) (Role, bool) {
	switch name {
	case "user":
		return RoleUser, true
	case "assistant":
		return RoleAssistant, true
	}
	return "", false
}

type codexMirrors struct {
	currentID *string
	boundary  bool
	current   *codexTurnDialogue
	turns     map[string]*codexTurnDialogue
}

func newCodexMirrors() *codexMirrors {
	return &codexMirrors{current: newCodexTurnDialogue(), turns: map[string]*codexTurnDialogue{}}
}

func (m *codexMirrors) turn(id string) *codexTurnDialogue {
	turn, ok := m.turns[id]
	if !ok {
		turn = newCodexTurnDialogue()
		m.turns[id] = turn
	}
	return turn
}

func (m *codexMirrors) begin(turn string) {
	m.currentID = nil
	if turn != "" {
		m.currentID = &turn
	}
	m.boundary = m.currentID != nil
	m.current = newCodexTurnDialogue()
	if m.currentID != nil {
		m.turn(*m.currentID)
	}
}

func (m *codexMirrors) firstOccurrence(turn *string, message *codexDialogue) bool {
	if message.source == codexSourceNone {
		return true
	}
	source := message.source
	var explicit *string
	if turn != nil && *turn != "" {
		explicit = turn
	}
	// A newly seen explicit ID can arrive after its untagged mirrors.
	// Once known, it also lets late records resolve to their own turn.
	if explicit != nil {
		id := *explicit
		if _, known := m.turns[id]; !known {
			var adopted *codexTurnDialogue
			if m.currentID == nil {
				adopted = m.current
				m.current = newCodexTurnDialogue()
			} else {
				adopted = newCodexTurnDialogue()
			}
			m.turns[id] = adopted
			if m.currentID == nil || *m.currentID != id {
				m.boundary = false
			}
			m.currentID = &id
		}
		return m.turn(id).observe(message, source, false)
	}
	if m.currentID != nil {
		turn := m.turn(*m.currentID)
		freshPrompt := message.role == RoleUser && len(turn.assistant) != 0 && turn.wouldEmit(message, source)
		if m.boundary || !freshPrompt {
			return turn.observe(message, source, false)
		}
		m.currentID = nil
	}
	return m.current.observe(message, source, true)
}

type codexTurnDialogue struct {
	user      map[[32]byte]*[3]int
	assistant map[[32]byte]*[3]int
}

func newCodexTurnDialogue() *codexTurnDialogue {
	return &codexTurnDialogue{user: map[[32]byte]*[3]int{}, assistant: map[[32]byte]*[3]int{}}
}

func (t *codexTurnDialogue) byText(role Role) map[[32]byte]*[3]int {
	if role == RoleUser {
		return t.user
	}
	return t.assistant
}

func codexMaxCount(counts *[3]int) int {
	return max(counts[0], counts[1], counts[2])
}

func (t *codexTurnDialogue) wouldEmit(dialogue *codexDialogue, source codexDialogueSource) bool {
	counts, ok := t.byText(dialogue.role)[dialogue.key]
	return !ok || counts[source] == codexMaxCount(counts)
}

func (t *codexTurnDialogue) observe(dialogue *codexDialogue, source codexDialogueSource, implicit bool) bool {
	byText := t.byText(dialogue.role)
	counts, ok := byText[dialogue.key]
	if !ok {
		counts = &[3]int{}
		byText[dialogue.key] = counts
	}
	// The nth occurrence from a source matches the nth occurrence of
	// this text in any other source. Emit at the first record's position.
	first := counts[source] == codexMaxCount(counts)
	counts[source]++
	// Without explicit turn markers, a new prompt after an assistant
	// response starts a new turn. Late mirrors of that prompt still match
	// the original occurrence before we move the boundary.
	if implicit && dialogue.role == RoleUser && first && len(t.assistant) != 0 {
		clear(t.assistant)
		clear(t.user)
		restarted := &[3]int{}
		restarted[source] = 1
		t.user[dialogue.key] = restarted
	}
	return first
}

// codexTextBlock is `TextBlock`: its `text` member, null when absent.
type codexTextBlock struct{ text any }

func decodeCodexTextBlocks(value any, present bool) ([]codexTextBlock, bool, bool) {
	if !present || value == nil {
		return nil, false, true
	}
	array, ok := value.([]any)
	if !ok {
		return nil, false, false
	}
	blocks := make([]codexTextBlock, 0, len(array))
	for _, element := range array {
		switch v := element.(type) {
		case jsonvalue.Object:
			text, _ := v.Get("text")
			blocks = append(blocks, codexTextBlock{text: text})
		case []any:
			// A one-field struct with a default reads a sequence of at most
			// one element.
			if len(v) > 1 {
				return nil, false, false
			}
			block := codexTextBlock{}
			if len(v) == 1 {
				block.text = v[0]
			}
			blocks = append(blocks, block)
		default:
			return nil, false, false
		}
	}
	return blocks, true, true
}

// codexStreamedDialogue is `StreamedDialogue`: what one dialogue record
// carries.
type codexStreamedDialogue struct {
	timestamp      *string
	role           *string
	turnID         *string
	content        []codexTextBlock
	contentPresent bool
	payload        *codexStreamedPayload
}

type codexStreamedPayload struct {
	turnID         *string
	role           *string
	content        []codexTextBlock
	contentPresent bool
	message        *string
	item           *codexStreamedItem
}

type codexStreamedItem struct {
	turnID         *string
	content        []codexTextBlock
	contentPresent bool
}

func decodeCodexStreamedDialogue(value any) (*codexStreamedDialogue, bool) {
	fields, present, ok := codexStruct(value, "timestamp", "role", "turn_id", "content", "payload")
	if !ok {
		return nil, false
	}
	row := &codexStreamedDialogue{}
	if row.timestamp, ok = codexOptString(fields[0], present[0]); !ok {
		return nil, false
	}
	if row.role, ok = codexOptString(fields[1], present[1]); !ok {
		return nil, false
	}
	if row.turnID, ok = codexOptString(fields[2], present[2]); !ok {
		return nil, false
	}
	if row.content, row.contentPresent, ok = decodeCodexTextBlocks(fields[3], present[3]); !ok {
		return nil, false
	}
	if present[4] && fields[4] != nil {
		payloadFields, payloadPresent, ok := codexStruct(fields[4], "turn_id", "role", "content", "message", "item")
		if !ok {
			return nil, false
		}
		payload := &codexStreamedPayload{}
		if payload.turnID, ok = codexOptString(payloadFields[0], payloadPresent[0]); !ok {
			return nil, false
		}
		if payload.role, ok = codexOptString(payloadFields[1], payloadPresent[1]); !ok {
			return nil, false
		}
		if payload.content, payload.contentPresent, ok = decodeCodexTextBlocks(payloadFields[2], payloadPresent[2]); !ok {
			return nil, false
		}
		if payload.message, ok = codexOptString(payloadFields[3], payloadPresent[3]); !ok {
			return nil, false
		}
		if payloadPresent[4] && payloadFields[4] != nil {
			itemFields, itemPresent, ok := codexStruct(payloadFields[4], "turn_id", "content")
			if !ok {
				return nil, false
			}
			item := &codexStreamedItem{}
			if item.turnID, ok = codexOptString(itemFields[0], itemPresent[0]); !ok {
				return nil, false
			}
			if item.content, item.contentPresent, ok = decodeCodexTextBlocks(itemFields[1], itemPresent[1]); !ok {
				return nil, false
			}
			payload.item = item
		}
		row.payload = payload
	}
	return row, true
}

// project is StreamedDialogue::project: the dialogue the record carries and
// the turn it names.
func (row *codexStreamedDialogue) project(tags codexTags) (*codexDialogue, *string, bool) {
	blocks := func(role Role, source codexDialogueSource, content []codexTextBlock) *codexDialogue {
		var parts []string
		for _, block := range content {
			if text, ok := jsStr(block.text); ok {
				parts = append(parts, text)
			}
		}
		return newCodexDialogue(role, source, parts)
	}
	var turn *string
	switch {
	case row.payload != nil && row.payload.turnID != nil:
		turn = row.payload.turnID
	case row.payload != nil && row.payload.item != nil && row.payload.item.turnID != nil:
		turn = row.payload.item.turnID
	default:
		turn = row.turnID
	}
	var dialogue *codexDialogue
	switch {
	case tags.kind == "message":
		if row.role == nil || !row.contentPresent {
			return nil, nil, false
		}
		role, ok := codexRoleName(*row.role)
		if !ok {
			return nil, nil, false
		}
		dialogue = blocks(role, codexSourceNone, row.content)
	case tags.kind == "response_item" && tags.payloadIs("message"):
		payload := row.payload
		if payload == nil || payload.role == nil || !payload.contentPresent {
			return nil, nil, false
		}
		role, ok := codexRoleName(*payload.role)
		if !ok {
			return nil, nil, false
		}
		dialogue = blocks(role, codexSourceResponse, payload.content)
	case tags.kind == "event_msg" && tags.payloadIs("user_message", "agent_message"):
		role := RoleAssistant
		if *tags.payload == "user_message" {
			role = RoleUser
		}
		if row.payload == nil || row.payload.message == nil {
			return nil, nil, false
		}
		dialogue = newCodexDialogue(role, codexSourceLegacyEvent, []string{*row.payload.message})
	case tags.kind == "event_msg" && tags.payloadIs("item_completed") && tags.itemIs("UserMessage", "AgentMessage"):
		role := RoleAssistant
		if *tags.item == "UserMessage" {
			role = RoleUser
		}
		if row.payload == nil || row.payload.item == nil || !row.payload.item.contentPresent {
			return nil, nil, false
		}
		dialogue = blocks(role, codexSourceCompleted, row.payload.item.content)
	default:
		return nil, nil, false
	}
	if dialogue == nil {
		return nil, nil, false
	}
	return dialogue, turn, true
}

// codexEvidence is what the rollout says about its session: the working
// directory, sub-agent and paginated flags, compaction, and the files edited.
type codexEvidence struct {
	nativeID string
	recordScan
	cwd             *string
	subagent        bool
	paginated       bool
	compactedPrefix bool
	sawPrompt       bool
	patches         *codexPatches
	completedPaths  []string
	hasFileChange   bool
}

func (e *codexEvidence) observe(record any) {
	payload := jsIndex(record, "payload")
	recordType, hasRecordType := jsStr(jsIndex(record, "type"))
	payloadType, hasPayloadType := jsStr(jsIndex(payload, "type"))
	switch {
	case hasRecordType && recordType == "session_meta":
		if e.nativeID == "" {
			e.nativeID, _ = codexHeaderID(record)
		}
		e.subagent = e.subagent || codexIsSubagentMeta(record)
		e.paginated = e.paginated || codexEqStr(jsIndex(payload, "history_mode"), "paginated")
		if e.cwd == nil {
			if cwd, ok := jsNonblank(jsIndex(payload, "cwd")); ok {
				e.cwd = &cwd
			}
		}
	case hasRecordType && recordType == "compacted",
		hasRecordType && recordType == "response_item" && hasPayloadType && payloadType == "compaction":
		e.compactedPrefix = e.compactedPrefix || !e.sawPrompt
	case hasRecordType && recordType == "event_msg" && hasPayloadType && payloadType == "item_completed" &&
		codexEqStr(jsPath(payload, "item", "type"), "ContextCompaction"):
		e.compactedPrefix = e.compactedPrefix || !e.sawPrompt
	case hasRecordType && recordType == "response_item" && hasPayloadType &&
		(payloadType == "function_call" || payloadType == "custom_tool_call"):
		e.patches.call(payload)
	case hasRecordType && recordType == "response_item" && hasPayloadType &&
		(payloadType == "function_call_output" || payloadType == "custom_tool_call_output"):
		id, ok := jsStr(jsIndex(payload, "call_id"))
		if !ok {
			return
		}
		if _, single := e.patches.single[id]; !single {
			return
		}
		var output string
		var isError bool
		if value, ok := jsGet(payload, "output"); ok {
			output, isError = codexUnwrapOutputValue(value)
		}
		e.patches.result(payload, output, isError)
	}
}

// fileChange records one FileChange item: its failure, and for a completed
// one the paths it changed, read from the whole record.
func (e *codexEvidence) fileChange(record any, id, status *string) {
	e.hasFileChange = true
	if id != nil && status != nil && (*status == "failed" || *status == "declined") {
		e.patches.failed[*id] = true
	}
	if status == nil || *status != "completed" {
		return
	}
	// CompletedChange { payload: { item: { changes: <map> } } }
	for _, key := range []string{"payload", "item", "changes"} {
		fields, present, ok := codexStruct(record, key)
		if !ok || !present[0] {
			return
		}
		record = fields[0]
	}
	changes, ok := record.(jsonvalue.Object)
	if !ok {
		return
	}
	for _, change := range changes {
		e.completedPaths = append(e.completedPaths, change.Key)
	}
}

func (e *codexEvidence) operationalPaths() []string {
	var paths []string
	if e.paginated || e.hasFileChange {
		paths = slices.Clone(e.completedPaths)
	} else {
		paths = e.patches.confirmedPaths()
	}
	return dedupRawPaths(paths)
}

// codexCollectPatchedPaths extracts the files an apply_patch touched from the
// raw call arguments. The patch format names each file on a header line -
// `*** Add File: path`, `*** Update File: path`, `*** Delete File: path`,
// `*** Move to: path` - regardless of whether the call arrives as a
// dedicated apply_patch function or a shell command wrapping a heredoc.
// Newlines may be JSON-escaped (\\n) when the patch is embedded in an
// arguments string, so handle both.
func codexCollectPatchedPaths(args string, out *[]string) {
	markers := [...]string{
		"*** Add File: ",
		"*** Update File: ",
		"*** Delete File: ",
		"*** Move to: ",
	}
	for _, line := range strLines(args) {
		line = strings.TrimLeftFunc(line, unicode.IsSpace)
		for _, marker := range markers {
			if rest, ok := strings.CutPrefix(line, marker); ok && rest != "" {
				*out = append(*out, rest)
			}
		}
	}
}

// codexTouchedBy is the files one `response_item` payload patched: an
// apply_patch carried by a function call's arguments or by a custom tool
// call's input.
func codexTouchedBy(payload any, out *[]string) {
	kind, _ := jsStr(jsIndex(payload, "type"))
	var args string
	var ok bool
	switch kind {
	case "function_call":
		args, ok = jsStr(jsIndex(payload, "arguments"))
	case "custom_tool_call":
		args, ok = jsStr(jsIndex(payload, "input"))
	}
	if !ok || !strings.Contains(args, "*** ") {
		return
	}
	if kind == "function_call" {
		if parsed, ok := jsParse(args); ok {
			for _, field := range []string{"patch", "input", "cmd", "command"} {
				if native, ok := jsStr(jsIndex(parsed, field)); ok {
					if strings.Contains(native, "\n") {
						codexCollectPatchedPaths(native, out)
						return
					}
					break
				}
			}
		}
	}
	if _, patch, ok := strings.Cut(args, "*** Begin Patch"); ok {
		if codexEqStr(jsIndex(payload, "name"), "apply_patch") && strings.Contains(patch, "\n") {
			codexCollectPatchedPaths(patch, out)
		} else {
			codexCollectPatchedPaths(strings.ReplaceAll(patch, "\\n", "\n"), out)
		}
	} else if kind == "function_call" {
		codexCollectPatchedPaths(strings.ReplaceAll(args, "\\n", "\n"), out)
	}
}

type codexPatchCall struct {
	id    *string
	paths []string
}

// codexPatches are the files a rollout's patches name, by call, less those
// of the calls that did not apply. apply_patch checks every hunk before it
// writes, so a patch that failed wrote none of its files.
type codexPatches struct {
	calls []codexPatchCall
	// single holds the calls that carry one patch, so their result is that
	// patch's; true for apply_patch itself, whose error flag is the patch's
	// error.
	single    map[string]bool
	failed    map[string]bool
	confirmed map[string]bool
}

const codexVerifyFailed = "apply_patch verification failed"

func newCodexPatches() *codexPatches {
	return &codexPatches{single: map[string]bool{}, failed: map[string]bool{}, confirmed: map[string]bool{}}
}

func (p *codexPatches) call(payload any) {
	var paths []string
	codexTouchedBy(payload, &paths)
	id := codexCallID(payload)
	// A malformed direct patch can fail before it names any files.
	direct := codexEqStr(jsIndex(payload, "name"), "apply_patch")
	if id != nil && direct {
		p.single[*id] = true
	}
	if len(paths) == 0 {
		return
	}
	p.calls = append(p.calls, codexPatchCall{id: id, paths: paths})
	if id == nil || direct {
		return
	}
	text := ""
	if value, ok := jsGet(payload, "input"); ok {
		text, _ = jsStr(value)
	} else if value, ok := jsGet(payload, "arguments"); ok {
		text, _ = jsStr(value)
	}
	if strings.Count(text, "*** Begin Patch") == 1 {
		p.single[*id] = false
	}
}

// result: a script or shell command can fail after its patch applied, or
// print apply_patch's error text from a log, so it failed only if it failed
// with that error.
func (p *codexPatches) result(payload any, output string, isError bool) {
	id := codexCallID(payload)
	if id == nil {
		return
	}
	direct, ok := p.single[*id]
	if !ok {
		return
	}
	verifyFailed := strings.Contains(output, codexVerifyFailed)
	var failed bool
	if direct {
		trimmed := strings.TrimLeftFunc(output, unicode.IsSpace)
		failed = isError || verifyFailed ||
			strings.HasPrefix(trimmed, "aborted by user") ||
			strings.HasPrefix(trimmed, "patch rejected by user")
	} else {
		failed = isError && verifyFailed
	}
	if failed {
		p.failed[*id] = true
	} else if !isError && strings.TrimSpace(output) != "" {
		p.confirmed[*id] = true
	}
}

func (p *codexPatches) confirmedPaths() []string {
	var paths []string
	for _, call := range p.calls {
		if call.id != nil && p.confirmed[*call.id] && !p.failed[*call.id] {
			paths = append(paths, call.paths...)
		}
	}
	return paths
}

func codexCallID(payload any) *string {
	if id, ok := jsStr(jsIndex(payload, "call_id")); ok && id != "" {
		return &id
	}
	return nil
}

// Matching mirrored MCP events only needs equality, not another copy
// of every file edit in the rollout. Hash the parsed JSON representation.
func codexArgsDigest(args any) ([32]byte, bool) {
	raw, err := jsonvalue.Marshal(args)
	return sha256.Sum256(raw), err == nil
}

// codexFunctionCalls is the IDs and argument hashes of every `function_call`
// in a rollout, and the invocation server of every `mcp_tool_call_end`
// event by call id. The server map lets a namespace-less `function_call`
// qualify its name from its duplicate end event wherever that event
// falls in the rollout.
func codexFunctionCalls(lines iter.Seq[string]) (map[string]bool, map[[32]byte]bool, map[string]string) {
	ids := map[string]bool{}
	args := map[[32]byte]bool{}
	servers := map[string]string{}
	for line := range lines {
		v, ok := jsParse(line)
		if !ok {
			continue
		}
		if codexEqStr(jsIndex(v, "type"), "event_msg") &&
			codexEqStr(jsPath(v, "payload", "type"), "mcp_tool_call_end") {
			if id, ok := jsStr(jsPath(v, "payload", "call_id")); ok {
				if server, ok := jsStr(jsPath(v, "payload", "invocation", "server")); ok {
					servers[id] = server
				}
			}
			continue
		}
		if !codexEqStr(jsIndex(v, "type"), "response_item") {
			continue
		}
		payload := jsIndex(v, "payload")
		kind, _ := jsStr(jsIndex(payload, "type"))
		if kind != "function_call" && kind != "custom_tool_call" {
			continue
		}
		if id, ok := jsStr(jsIndex(payload, "call_id")); ok {
			ids[id] = true
		}
		if raw, ok := jsStr(jsIndex(payload, "arguments")); ok {
			if parsed, ok := jsParse(raw); ok {
				if digest, ok := codexArgsDigest(parsed); ok {
					args[digest] = true
				}
			}
		}
	}
	return ids, args, servers
}

// codexMCPResultText is the text an MCP end event's result carries: its text
// blocks, or the error.
func codexMCPResultText(result any, present bool) string {
	if !present {
		return ""
	}
	if err, ok := jsGet(result, "Err"); ok {
		if text, ok := err.(string); ok {
			return text
		}
		encoded, marshalErr := jsonvalue.Marshal(err)
		if marshalErr != nil {
			return ""
		}
		return string(encoded)
	}
	blocks, ok := jsArray(jsPath(result, "Ok", "content"))
	if !ok {
		return ""
	}
	var texts []string
	for _, block := range blocks {
		if text, ok := jsStr(jsIndex(block, "text")); ok {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

// codexUnwrapOutputValue flattens a result payload's `output` to text and an
// error flag. A string is unwrapped as one chunk. The `exec` tool returns an
// array: a preamble block (`Script completed\nWall time ...\nOutput:`), then
// one JSON chunk per `exec_command` the script ran, each with its own
// `exit_code`, sometimes with other text blocks between. The preamble is
// dropped, every chunk is unwrapped, and any nonzero exit code or a failed
// script marks the result.
func codexUnwrapOutputValue(output any) (string, bool) {
	switch value := output.(type) {
	case string:
		return codexUnwrapOutput(value)
	case []any:
		var parts []string
		isError := false
		for _, block := range value {
			text, ok := jsStr(jsIndex(block, "text"))
			if !ok {
				continue
			}
			if strings.HasPrefix(text, "Script completed\n") || strings.HasPrefix(text, "Script failed") {
				isError = isError || strings.HasPrefix(text, "Script failed")
				if _, rest, found := strings.Cut(text, "\nOutput:\n"); found {
					text = rest
				}
			}
			chunk, chunkError := codexUnwrapOutput(text)
			isError = isError || chunkError
			if chunk != "" {
				parts = append(parts, chunk)
			}
		}
		return strings.Join(parts, "\n"), isError
	}
	return "", false
}

// codexUnwrapOutput unwraps Codex's JSON-encoded command result while
// preserving ordinary text. Both current top-level exit_code and the older
// metadata.exit_code shape are used to mark failed calls.
func codexUnwrapOutput(text string) (string, bool) {
	parsed, ok := jsParse(text)
	object, isObject := parsed.(jsonvalue.Object)
	if !ok || !isObject {
		if output, isError, ok := codexUnwrapTextOutput(text); ok {
			return output, isError
		}
		return text, false
	}
	output, ok := jsStr(jsIndex(object, "output"))
	if !ok {
		return text, false
	}
	exitCode, hasCode := jsI64(jsIndex(object, "exit_code"))
	if !hasCode {
		exitCode, hasCode = jsI64(jsPath(object, "metadata", "exit_code"))
	}
	return output, hasCode && exitCode != 0
}

// codexUnwrapTextOutput reads the plain-text command result: a header with
// `Exit code: N` or `Process exited with code N`, then `Output:` and the
// output itself.
func codexUnwrapTextOutput(text string) (output string, isError bool, ok bool) {
	header, output, found := strings.Cut(text, "\nOutput:\n")
	if !found {
		header, found = strings.CutSuffix(text, "\nOutput:")
		if !found {
			return "", false, false
		}
		output = ""
	}
	for _, line := range strLines(header) {
		rest, ok := strings.CutPrefix(line, "Exit code: ")
		if !ok {
			rest, ok = strings.CutPrefix(line, "Process exited with code ")
		}
		if !ok {
			continue
		}
		if code, ok := codexParseI64(strings.TrimSpace(rest)); ok {
			return output, code != 0, true
		}
	}
	return "", false, false
}

// codexParseI64 is `str::parse::<i64>`: an optional sign and decimal digits
// only.
func codexParseI64(text string) (int64, bool) {
	value, err := strconv.ParseInt(text, 10, 64)
	return value, err == nil
}

func codexRedactJSONStrings(value any) any {
	switch v := value.(type) {
	case string:
		return Redact(v)
	case []any:
		out := make([]any, len(v))
		for i, element := range v {
			out[i] = codexRedactJSONStrings(element)
		}
		return out
	case jsonvalue.Object:
		out := make(jsonvalue.Object, len(v))
		for i, member := range v {
			out[i] = jsonvalue.Member{Key: member.Key, Value: codexRedactJSONStrings(member.Value)}
		}
		return out
	}
	return value
}

// codexIsBoilerplate: Codex wraps instructions and environment dumps in
// pseudo-XML tags and repeats them in every session. Indexing them buries
// real matches.
func codexIsBoilerplate(text string) bool {
	t := strings.TrimLeftFunc(text, unicode.IsSpace)
	for _, prefix := range []string{
		"<user_instructions>",
		"<environment_context>",
		"<ENVIRONMENT_CONTEXT>",
		"<turn_context>",
		"# AGENTS.md instructions",
		"<INSTRUCTIONS>",
	} {
		if strings.HasPrefix(t, prefix) {
			return true
		}
	}
	return false
}

// codexPush appends a trimmed, non-empty text message.
func codexPush(messages []Message, role Role, text string, ts *time.Time) []Message {
	text = strings.TrimSpace(text)
	if text != "" {
		messages = append(messages, Message{Role: role, Text: text, Ts: ts})
	}
	return messages
}

// codexIsSubagentMeta is whether a rollout's `session_meta` line marks a
// sub-agent thread. Shared with the index, which reclassifies rows parsed
// before this was read.
func codexIsSubagentMeta(v any) bool {
	if codexEqStr(jsPath(v, "payload", "thread_source"), "subagent") {
		return true
	}
	_, ok := jsGet(jsPath(v, "payload", "source"), "subagent")
	return ok
}

// codexExecCommandCmd pulls the command strings out of an `exec` tool
// snippet of the form `tools.exec_command({cmd:"..."})`, decoding JS string
// escapes. A script that runs several commands yields them joined with `; `.
// It returns false for any other snippet so the caller keeps the raw input.
func codexExecCommandCmd(input string) (string, bool) {
	var cmds []string
	for _, call := range strings.Split(input, "tools.exec_command(")[1:] {
		if cmd, ok := codexJSCmdLiteral(call); ok {
			cmds = append(cmds, cmd)
		}
	}
	if len(cmds) == 0 {
		return "", false
	}
	return strings.Join(cmds, "; "), true
}

// codexJSCmdLiteral decodes the `cmd` string literal from one `exec_command`
// argument object.
func codexJSCmdLiteral(call string) (string, bool) {
	_, afterKey, ok := strings.Cut(call, "cmd")
	if !ok {
		return "", false
	}
	rest, ok := strings.CutPrefix(strings.TrimLeftFunc(afterKey, unicode.IsSpace), ":")
	if !ok {
		return "", false
	}
	runes := []rune(strings.TrimLeftFunc(rest, unicode.IsSpace))
	if len(runes) == 0 {
		return "", false
	}
	quote := runes[0]
	if quote != '"' && quote != '\'' && quote != '`' {
		return "", false
	}
	var cmd strings.Builder
	for i := 1; i < len(runes); i++ {
		c := runes[i]
		switch {
		case c == quote:
			if strings.TrimSpace(cmd.String()) == "" {
				return "", false
			}
			return cmd.String(), true
		case c == '\\':
			i++
			if i >= len(runes) {
				return "", false
			}
			switch runes[i] {
			case 'n':
				cmd.WriteByte('\n')
			case 't':
				cmd.WriteByte('\t')
			case 'r':
				cmd.WriteByte('\r')
			default:
				cmd.WriteRune(runes[i])
			}
		default:
			cmd.WriteRune(c)
		}
	}
	return "", false
}
