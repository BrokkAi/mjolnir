// Port of brokk-sessionwiki 0.34.30 src/adapters/claude_code.rs.

package brokksessionwiki

import (
	"errors"
	"os"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// ClaudeCode reads Claude Code transcripts: one JSONL file per session under
// `~/.claude/projects/<sanitized-cwd>/<session-uuid>.jsonl`. Each line is an
// event: user/assistant messages, tool results, summaries, and harness
// bookkeeping.
//
// ClaudeCodeDefault reads the stock `~/.claude` install. An embedder that runs
// several installs in different homes builds one adapter per install with
// ClaudeCodeInHome.
type ClaudeCode struct {
	AdapterDefaults
	// root is the explicit projects directory, or nil for the stock location.
	root *string
}

// ClaudeCodeDefault is `ClaudeCode::default()`: the stock `~/.claude` install.
func ClaudeCodeDefault() *ClaudeCode { return &ClaudeCode{} }

// ClaudeCodeInHome is the transcripts under one Claude Code home: an adapter
// for the install rooted at `home` (e.g. `~/.claude4`). The projects
// sub-directory layout is the adapter's business, not the caller's.
func ClaudeCodeInHome(home string) *ClaudeCode {
	root := cdaJoin(home, "projects")
	return &ClaudeCode{root: &root}
}

// isClaudeTranscript: under `subagents/` only `agent-*.jsonl` is a
// transcript. A workflow keeps its bookkeeping there too
// (`workflows/wf_*/journal.jsonl`: which agent started and what it returned),
// which is not a conversation.
func isClaudeTranscript(path string) bool {
	if !cdaHasComponent(path, "subagents") {
		return true
	}
	name, ok := fileNameOf(path)
	return ok && strings.HasPrefix(name, "agent-")
}

// NativeID is the file name without its extension.
func (a *ClaudeCode) NativeID(key string) (string, bool) {
	return filenameStem(key)
}

// Name is the tool name of the sessions this adapter reads.
func (a *ClaudeCode) Name() string { return "claude-code" }

// Root is the projects directory.
func (a *ClaudeCode) Root() (string, bool) {
	if a.root != nil {
		return *a.root, true
	}
	home, ok := homeDir()
	if !ok {
		return "", false
	}
	return cdaJoin(cdaJoin(home, ".claude"), "projects"), true
}

// ReconcileScope: every install speaks only for the rows under the root it
// scans.
func (a *ClaudeCode) ReconcileScope() (string, bool) {
	root, ok := a.Root()
	if !ok {
		return rootScope(nil)
	}
	return rootScope(&root)
}

// Discover lists the transcripts. Main sessions live at
// <project>/<uuid>.jsonl; subagent transcripts at
// <project>/<uuid>/subagents/agent-*.jsonl and nest further when subagents
// spawn subagents, so there is no depth limit here.
func (a *ClaudeCode) Discover() Discovered {
	root, ok := a.Root()
	if !ok {
		return Discovered{}
	}
	if _, err := os.Stat(root); err != nil {
		return Discovered{} // no store on this machine - normal
	}
	hadError := false
	var files []string
	for _, path := range cdaWalkFiles(root, &hadError) {
		if extension, ok := fileExtensionOf(path); ok && extension == "jsonl" && isClaudeTranscript(path) {
			files = append(files, path)
		}
	}
	return Discovered{Files: files, HadError: hadError}
}

// Parse reads one transcript, with the subagent transcripts beside it
// contributing edit evidence.
func (a *ClaudeCode) Parse(path string) (*Session, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Claude transcript is not a regular file")
	}
	// A session over the byte cap is WINDOWED (head+tail) rather than
	// dropped, so the biggest sessions - the ones most worth referencing -
	// stay searchable and partially readable. Past the cap, the conversation
	// is still read from the middle; only its tool output is windowed.
	lines, windowed, err := SessionLinesKeeping(path, func(line string) bool {
		return (strings.Contains(line, `"type":"user"`) && !strings.Contains(line, `"tool_result"`)) ||
			(strings.Contains(line, `"type":"assistant"`) && strings.Contains(line, `"type":"text"`))
	})
	if err != nil {
		return nil, err
	}

	native := &claudeEvidence{}
	var validity jsonlValidity
	var messages []Message
	var summary, aiTitle *string
	var started, ended *time.Time

	for _, line := range lines {
		v, ok := validity.parse(line)
		if !ok {
			continue
		}
		if !windowed {
			native.observe(v)
		}
		if claudeCompactMarker(v) {
			continue
		}
		if ts := claudeStamp(v); ts != nil {
			if started == nil {
				started = ts
			}
			ended = ts
		}

		kind, _ := jsStr(jsIndex(v, "type"))
		switch kind {
		case "summary":
			if summary == nil {
				if text, ok := jsStr(jsIndex(v, "summary")); ok {
					summary = &text
				}
			}
		case "ai-title":
			if aiTitle == nil {
				if text, ok := jsStr(jsIndex(v, "aiTitle")); ok {
					aiTitle = &text
				}
			}
		case "user":
			// Skip harness meta lines; keep real prompts and tool results.
			if meta, ok := jsBool(jsIndex(v, "isMeta")); ok && meta {
				continue
			}
			ts := claudeStamp(v)
			content, ok := jsGet(jsIndex(v, "message"), "content")
			if !ok {
				continue
			}
			switch content := content.(type) {
			case string:
				messages = claudePush(messages, RoleUser, content, ts)
			case []any:
				for _, block := range content {
					switch blockType, _ := jsStr(jsIndex(block, "type")); blockType {
					case "text":
						if text, ok := jsStr(jsIndex(block, "text")); ok {
							messages = claudePush(messages, RoleUser, text, ts)
						}
					case "tool_result":
						output := boundedRedactedOutput(claudeBlockText(jsGetOpt(block, "content")))
						isError, _ := jsBool(jsIndex(block, "is_error"))
						messages = append(messages, NewToolResultMessage(ts, ToolResult{
							CallID:  claudeNonEmptyString(jsIndex(block, "tool_use_id")),
							Text:    output,
							IsError: isError,
						}))
					}
				}
			}
		case "assistant":
			ts := claudeStamp(v)
			content, _ := jsGet(jsIndex(v, "message"), "content")
			blocks, ok := content.([]any)
			if !ok {
				continue
			}
			for _, block := range blocks {
				switch blockType, _ := jsStr(jsIndex(block, "type")); blockType {
				case "text":
					if text, ok := jsStr(jsIndex(block, "text")); ok {
						messages = claudePush(messages, RoleAssistant, text, ts)
					}
				case "tool_use":
					name, ok := jsStr(jsIndex(block, "name"))
					if !ok {
						name = "?"
					}
					var args any = jsonvalue.Object{}
					if input, ok := jsGet(block, "input"); ok {
						args = input
					}
					messages = append(messages, NewToolCallMessage(ts, ToolCall{
						ID:   claudeNonEmptyString(jsIndex(block, "id")),
						Name: name,
						Args: claudeRedactStrings(args),
					}))
				}
			}
		}
	}

	if windowed {
		native, err = claudeScanNative(path, &validity)
		if err != nil {
			return nil, err
		}
	}
	if err := validity.err(); err != nil {
		return nil, err
	}
	rawPaths := native.takePaths()
	if name, ok := fileNameOf(path); ok {
		stem, _, _ := splitFileName(name)
		sessionDir := cdaWithFileName(path, stem)
		// WalkDir checks the root and its entries. Check the intermediate
		// session directory as well so a symlink there cannot escape.
		if cdaLstatIsDir(sessionDir) {
			files, err := nestedJSONL(cdaJoin(sessionDir, "subagents"))
			if err != nil {
				return nil, err
			}
			for _, file := range files {
				evidence, err := claudeScanNative(file, nil)
				if err != nil {
					return nil, err
				}
				rawPaths = append(rawPaths, evidence.takePaths()...)
			}
		}
	}
	rawCwd := native.cwd
	var project string
	if rawCwd != nil {
		project = *rawCwd
	} else if parent, ok := cdaParent(path); ok {
		// Fall back to the sanitized directory name.
		if name, ok := fileNameOf(parent); ok {
			project = lossyString([]byte(name))
		}
	}
	var baseTitle string
	switch {
	case summary != nil:
		baseTitle = redactedTruncate(*summary, 80)
	case aiTitle != nil:
		baseTitle = redactedTruncate(*aiTitle, 80)
	default:
		baseTitle = titleFromMessages(messages)
	}
	// Flag a windowed session so search/list/window make the partial read
	// obvious.
	title := baseTitle
	if windowed {
		title = "[large] " + baseTitle
	}
	return &Session{
		ID:                     ShortID(path),
		Tool:                   a.Name(),
		Path:                   path,
		Project:                project,
		Started:                started,
		Ended:                  ended,
		Title:                  title,
		Subagent:               cdaHasComponent(path, "subagents"),
		Messages:               messages,
		RawCwd:                 rawCwd,
		ActionsPartial:         windowed,
		MalformedRecords:       validity.malformed,
		OperationalEditedPaths: dedupRawPaths(rawPaths),
		CompactedPrefix:        native.compactedPrefix,
	}, nil
}

// claudeStamp is the `timestamp` field as a time, when it parses.
func claudeStamp(v any) *time.Time {
	text, ok := jsStr(jsIndex(v, "timestamp"))
	if !ok {
		return nil
	}
	ts, ok := parseTS(text)
	if !ok {
		return nil
	}
	return &ts
}

// jsGetOpt is `v.get(key)` as an option, for the helpers that take
// `Option<&Value>`: absent for a missing member or a non-object.
func jsGetOpt(v any, key string) *any {
	member, ok := jsGet(v, key)
	if !ok {
		return nil
	}
	return &member
}

// claudeNonEmptyString is `.and_then(Value::as_str).filter(|id| !id.is_empty())
// .map(str::to_owned)`.
func claudeNonEmptyString(v any) *string {
	text, ok := jsStr(v)
	if !ok || text == "" {
		return nil
	}
	return &text
}

// claudeEditedPath is the file a Claude Code edit tool acted on, from its
// `input`. Only the tools that write to disk count; reads, searches and shell
// commands do not establish authorship. The field name varies by tool
// (`file_path`, `notebook_path`, or the generic `path`).
func claudeEditedPath(name string, input *any) (string, bool) {
	switch name {
	case "Edit", "Write", "MultiEdit", "NotebookEdit", "str_replace_based_edit_tool":
	default:
		return "", false
	}
	if input == nil {
		return "", false
	}
	if name == "str_replace_based_edit_tool" && jsIndex(*input, "command") == "view" {
		return "", false
	}
	for _, key := range []string{"file_path", "notebook_path", "path"} {
		if path, ok := jsStr(jsIndex(*input, key)); ok && path != "" {
			return path, true
		}
	}
	return "", false
}

func claudeCompactMarker(record any) bool {
	if jsIndex(record, "type") == "system" {
		if subtype, ok := jsStr(jsIndex(record, "subtype")); ok && (subtype == "compact_boundary" || subtype == "compaction") {
			return true
		}
	}
	return jsIndex(record, "isCompactSummary") == true || jsPath(record, "message", "isCompactSummary") == true
}

type claudeCandidate struct {
	id  *string
	raw string
}

// claudeEvidence is the native evidence one transcript carries: its working
// directory, whether it starts from compacted history, and the edits it
// completed.
type claudeEvidence struct {
	cwd             *string
	compactedPrefix bool
	sawPrompt       bool
	candidates      []claudeCandidate
	completed       map[string]bool
}

func (e *claudeEvidence) observe(record any) {
	if e.cwd == nil {
		if cwd, ok := jsNonblank(jsIndex(record, "cwd")); ok {
			e.cwd = &cwd
		}
	}
	if claudeCompactMarker(record) {
		e.compactedPrefix = e.compactedPrefix || !e.sawPrompt
		return
	}
	if jsIndex(record, "type") == "file-history-delta" {
		if tracking, ok := jsStr(jsIndex(record, "trackingPath")); ok && tracking != "" {
			raw := tracking
			backup, hasBackup := jsStr(jsPath(record, "backup", "realParentDir"))
			if name, hasName := fileNameOf(tracking); !recordedAbsolute(tracking) && hasBackup && hasName {
				raw = recordedJoin(backup, name)
			}
			e.candidates = append(e.candidates, claudeCandidate{raw: raw})
		}
	}
	content := jsPath(record, "message", "content")
	blocks, _ := content.([]any)
	switch kind, _ := jsStr(jsIndex(record, "type")); kind {
	case "user":
		if jsIndex(record, "isMeta") != true && jsIndex(record, "isSidechain") != true {
			if _, ok := jsNonblank(content); ok {
				e.sawPrompt = true
			}
			for _, block := range blocks {
				if jsIndex(block, "type") == "text" {
					if _, ok := jsNonblank(jsIndex(block, "text")); ok {
						e.sawPrompt = true
					}
				}
			}
		}
		for _, block := range blocks {
			if jsIndex(block, "type") != "tool_result" || jsIndex(block, "is_error") == true {
				continue
			}
			if id, ok := jsNonblank(jsIndex(block, "tool_use_id")); ok {
				if e.completed == nil {
					e.completed = map[string]bool{}
				}
				e.completed[id] = true
			}
		}
	case "assistant":
		for _, block := range blocks {
			if jsIndex(block, "type") != "tool_use" {
				continue
			}
			name, _ := jsStr(jsIndex(block, "name"))
			var input *any
			if member, ok := jsGet(block, "input"); ok {
				input = &member
			}
			id := claudeNonEmptyString(jsIndex(block, "id"))
			if raw, ok := claudeEditedPath(name, input); id != nil && ok {
				e.candidates = append(e.candidates, claudeCandidate{id: id, raw: raw})
			}
		}
	}
}

// takePaths is the edits whose call has a successful result in this
// transcript, in order; an edit with no call id counts as it stands.
func (e *claudeEvidence) takePaths() []string {
	candidates := e.candidates
	e.candidates = nil
	var paths []string
	for _, candidate := range candidates {
		if candidate.id == nil || e.completed[*candidate.id] {
			paths = append(paths, candidate.raw)
		}
	}
	return paths
}

func claudeScanNative(path string, validity *jsonlValidity) (*claudeEvidence, error) {
	evidence := &claudeEvidence{}
	err := ForEachLine(path, func(line string) {
		record, ok := validity.parse(line)
		if ok {
			evidence.observe(record)
		}
	})
	if err != nil {
		return nil, err
	}
	return evidence, nil
}

func claudePush(messages []Message, role Role, text string, ts *time.Time) []Message {
	text = strings.TrimSpace(text)
	if text == "" {
		return messages
	}
	return append(messages, Message{Role: role, Text: text, Ts: ts})
}

// claudeBlockText: tool_result content is either a string or an array of text
// blocks.
func claudeBlockText(content *any) string {
	if content == nil {
		return ""
	}
	switch content := (*content).(type) {
	case string:
		return content
	case []any:
		var texts []string
		for _, block := range content {
			if text, ok := jsStr(jsIndex(block, "text")); ok {
				texts = append(texts, text)
			}
		}
		return strings.Join(texts, "\n")
	}
	return ""
}

// claudeRedactStrings is the value with every string in it redacted.
func claudeRedactStrings(value any) any {
	switch value := value.(type) {
	case string:
		return Redact(value)
	case []any:
		out := make([]any, len(value))
		for i, element := range value {
			out[i] = claudeRedactStrings(element)
		}
		return out
	case jsonvalue.Object:
		out := make(jsonvalue.Object, len(value))
		for i, member := range value {
			out[i] = jsonvalue.Member{Key: member.Key, Value: claudeRedactStrings(member.Value)}
		}
		return out
	}
	return value
}
