// Port of brokk-sessionwiki 0.34.30 src/adapters/dsh.rs.
//
// DeepSeek Harness native logs and dsh-acp bridge session records.
//
// The CLI stores generation logs beneath `$DSH_HOME/sessions`; dsh-acp stores
// a flat `sessions/<id>.json` beneath `$DSH_ACP_DATA_DIR`. A private profile
// can hold either format, so an explicit home reads both.

package nativeparser

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Dsh reads DSH histories.
type Dsh struct {
	AdapterDefaults
	home *string
	acp  bool
}

// DshDefault is `Dsh::default()`: the native CLI home.
func DshDefault() *Dsh { return &Dsh{} }

// DshInHome reads either native or bridge sessions beneath one profile home.
func DshInHome(home string) *Dsh {
	return &Dsh{home: &home}
}

// DshACPDefault is `Dsh::acp_default()`: the bridge's standalone store,
// separate from the native CLI home.
func DshACPDefault() *Dsh {
	return &Dsh{acp: true}
}

func (a *Dsh) homeDir() (string, bool) {
	if a.home != nil {
		return *a.home, true
	}
	variable := "DSH_HOME"
	if a.acp {
		variable = "DSH_ACP_DATA_DIR"
	}
	if value := os.Getenv(variable); value != "" {
		return value, true
	}
	if a.acp {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false
		}
		return cdaJoin(cwd, ".dsh-acp"), true
	}
	home, ok := homeDir()
	if !ok {
		return "", false
	}
	return cdaJoin(home, ".dsh"), true
}

// NativeID is the literal session id: a bridge file's own `id`, or a native
// session's header id.
func (a *Dsh) NativeID(key string) (string, bool) {
	id, ok, _ := a.NativeIDDefinitive(key)
	return id, ok
}
func (a *Dsh) NativeIDDefinitive(key string) (string, bool, bool) {
	nativeLayout := false
	if parent, ok := cdaParent(key); ok {
		if grandparent, ok := cdaParent(parent); ok {
			if name, ok := cdaFileName(grandparent); ok && name == "sessions" {
				nativeLayout = true
			}
		}
	}
	if extension, ok := cdaExtension(key); ok && extension == "json" && !nativeLayout && !cdaIsDir(key) {
		return jsonFileIDDefinitive(key)
	}
	return dshNativeIDDefinitive(key)
}

// Name is the tool name of the sessions this adapter reads.
func (a *Dsh) Name() string { return "dsh" }

// Root is the sessions directory, spelled as tools record it.
func (a *Dsh) Root() (string, bool) {
	home, ok := a.homeDir()
	if !ok {
		return "", false
	}
	root := cdaJoin(home, "sessions")
	if canonical, err := CanonicalizeAsRecorded(root); err == nil {
		return canonical, true
	}
	return root, true
}

// Discover lists nothing: DSH is a shared store.
func (a *Dsh) Discover() Discovered { return Discovered{} }

// Store lists the native session directories and the bridge's session
// records.
func (a *Dsh) Store() *Store {
	root, ok := a.Root()
	if !ok {
		return &Store{}
	}
	store := dshSources(root)
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			store.HadError = true
		}
		return store
	}
	for _, entry := range entries {
		path := cdaJoin(root, entry.Name())
		if extension, ok := cdaExtension(path); !ok || extension != "json" {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil {
			store.HadError = true
			continue
		}
		if !info.Mode().IsRegular() || core.ModeIsLink(info.Mode()) {
			continue
		}
		token := info.ModTime().UnixMilli()
		if token < 0 {
			token = 0
		}
		store.Keys = append(store.Keys, StoreKey{Key: path, Token: token})
		store.Files = append(store.Files, path)
	}
	return store
}

// Parse reads a native session directory or a bridge record.
func (a *Dsh) Parse(path string) (*Session, error) {
	return parseFile(context.Background(), a, path)
}

func (a *Dsh) readTranscript(path string, input *transcriptInput) (*Session, error) {
	if cdaIsDir(path) {
		return input.dshParseNative(path)
	}
	return dshParseACP(path)
}

// ParseKey parses one session of the store by its key.
func (a *Dsh) ParseKey(key string) (*Session, error) { return a.Parse(key) }

// ModifiedAt is the actual backing-file activity time of a key.
func (a *Dsh) ModifiedAt(key string) (time.Time, bool) {
	if cdaIsDir(key) {
		return dshModifiedAt(key)
	}
	info, err := os.Stat(key)
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime().UTC(), true
}

// ReconcileScope: every root speaks only for the rows under it.
func (a *Dsh) ReconcileScope() (string, bool) {
	root, ok := a.Root()
	if !ok {
		return rootScope(nil)
	}
	return rootScope(&root)
}

func dshContentText(content any) string {
	if text, ok := jsStr(content); ok {
		return text
	}
	array, _ := jsArray(content)
	var texts []string
	for _, part := range array {
		if kind, _ := jsStr(jsIndex(part, "type")); kind != "text" {
			continue
		}
		if text, ok := jsStr(jsIndex(part, "text")); ok {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, "\n")
}

func dshParseACP(path string) (*Session, error) {
	body, err := ReadToStringCapped(path)
	if err != nil {
		return nil, err
	}
	record, err := jsonvalue.Parse([]byte(body))
	if err != nil {
		return nil, fmt.Errorf("parse DSH session %s: %w", path, err)
	}
	messagesValue, hasMessages := jsGet(record, "messages")
	_, isArray := jsArray(messagesValue)
	if _, isObject := jsObject(record); !isObject || !hasMessages || !isArray {
		return nil, errors.New("DSH session has no messages array")
	}
	started := dshStamp(jsIndex(record, "created_at"))
	ended := dshStamp(jsIndex(record, "updated_at"))
	var messages []Message
	var rawPaths []string
	items, _ := jsArray(messagesValue)
	for _, message := range items {
		var role Role
		switch name, _ := jsStr(jsIndex(message, "role")); name {
		case "user":
			role = RoleUser
		case "assistant":
			role = RoleAssistant
		case "tool":
			role = RoleTool
		default:
			continue
		}
		text := dshContentText(jsIndex(message, "content"))
		if role == RoleTool {
			var callID *string
			if id, ok := jsStr(jsIndex(message, "tool_call_id")); ok {
				callID = &id
			}
			isError := false
			if callID != nil {
				if outcomes, ok := jsGet(record, "tool_outcomes"); ok {
					if outcome, ok := jsGet(outcomes, *callID); ok {
						status, _ := jsStr(jsIndex(outcome, "status"))
						isError = status == "failed"
					}
				}
			}
			messages = append(messages, NewToolResultMessage(nil, ToolResult{
				CallID:  callID,
				Text:    boundedRedactedOutput(text),
				IsError: isError,
			}))
			continue
		}
		if strings.TrimSpace(text) != "" {
			messages = append(messages, Message{Role: role, Text: Redact(text)})
		}
		if role != RoleAssistant {
			continue
		}
		calls, _ := jsArray(jsIndex(message, "tool_calls"))
		for _, call := range calls {
			name, ok := jsStr(jsPath(call, "function", "name"))
			if !ok {
				continue
			}
			raw, _ := jsStr(jsPath(call, "function", "arguments"))
			redacted := Redact(raw)
			args, ok := jsParse(redacted)
			if !ok {
				args = redacted
			}
			if name == "write_file" || name == "edit_file" {
				if value, ok := jsParse(raw); ok {
					if edited, ok := jsStr(jsIndex(value, "path")); ok {
						rawPaths = append(rawPaths, edited)
					}
				}
			}
			var id *string
			if text, ok := jsStr(jsIndex(call, "id")); ok {
				id = &text
			}
			messages = append(messages, NewToolCallMessage(nil, ToolCall{ID: id, Name: name, Args: args}))
		}
	}
	var title string
	if text, ok := jsStr(jsIndex(record, "title")); ok && strings.TrimSpace(text) != "" {
		title = redactedTruncate(text, 80)
	} else {
		title = titleFromMessages(messages)
	}
	cwd, hasCwd := jsStr(jsIndex(record, "cwd"))
	var rawCwd *string
	if hasCwd {
		rawCwd = &cwd
	}
	parent, _ := jsStr(jsIndex(record, "parent_session_id"))
	return &Session{
		ID:                     ShortID(path),
		Tool:                   "dsh",
		Path:                   path,
		Project:                cwd,
		Started:                started,
		Ended:                  ended,
		Title:                  title,
		Subagent:               parent != "",
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(rawPaths),
	}, nil
}

// dshStamp is an RFC 3339 string value as a time.
func dshStamp(v any) *time.Time {
	text, ok := jsStr(v)
	if !ok {
		return nil
	}
	ts, ok := parseTS(text)
	if !ok {
		return nil
	}
	return &ts
}
