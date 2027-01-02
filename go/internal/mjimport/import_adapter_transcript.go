package mjimport

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
)

// importAdapter is the shared parser that reads a harness's native
// sessions. home, when given, is the profile home the Antigravity CLI and
// DSH adapters read; without it they read their default stores. nil for a
// harness whose native sessions are not imported (MiniMax Code, Copilot CLI).
func importAdapter(harness core.HarnessKind, home *string) nativeparser.Adapter {
	switch harness {
	case core.HarnessKindClaude:
		return nativeparser.ClaudeCodeDefault()
	case core.HarnessKindCodex:
		return nativeparser.CodexDefault()
	case core.HarnessKindKimi:
		return nativeparser.KimiCodeDefault()
	case core.HarnessKindGrok:
		return nativeparser.GrokBuildDefault()
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		return nativeparser.MuseDefault()
	case core.HarnessKindAntigravity:
		if home == nil {
			return nativeparser.AntigravityCLI()
		}
		return nativeparser.AntigravityCLIInHome(*home)
	case core.HarnessKindDsh:
		if home == nil {
			return nativeparser.DshACPDefault()
		}
		return nativeparser.DshInHome(*home)
	case core.HarnessKindOpenCode:
		adapter := nativeparser.ByName("opencode")
		if adapter == nil {
			panic("OpenCode parser missing")
		}
		return adapter
	case core.HarnessKindMcode, core.HarnessKindCopilot, core.HarnessKindVibe:
		return nil
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(harness)))
}

func ReadClaudeTranscript(path string) (ClaudeTranscript, error) {
	return readProjection(core.HarnessKindClaude, path, path)
}

func ReadCodexTranscript(path string) (CodexTranscript, error) {
	summary, err := codexSessionSummaryFor(path)
	if err != nil {
		return ClaudeTranscript{}, err
	}
	if issue, ok := summary.HistoryMode.ImportIssue(); ok {
		return ClaudeTranscript{}, errors.New(issue)
	}
	return readProjection(core.HarnessKindCodex, path, path)
}

func ReadKimiTranscript(path string) (KimiTranscript, error) {
	source := filepath.Join(path, "agents", "main", "wire.jsonl")
	if !importIsFile(source) {
		source = filepath.Join(path, "wire.jsonl")
	}
	return readProjection(core.HarnessKindKimi, path, source)
}

// ReadGrokTranscript projects a Grok Build session directory: a 2.0
// `agent-host/sessions/<uuid>` (`meta.json` and `session.sqlite`) or a 1.0
// `sessions/<encoded-cwd>/<uuid>`.
func ReadGrokTranscript(path string) (GrokTranscript, error) {
	if isGrokAgentHostSessionPath(path) {
		session, err := nativeparser.GrokBuildAgentHostDefault().ParseRecorded(path)
		if err != nil {
			return ClaudeTranscript{}, fmt.Errorf("read %s session %s: %w", core.HarnessKindGrok.DisplayName(), path, err)
		}
		// Grok 2.0 message blobs carry no per-message timestamps. Date untimed
		// items from the session's own recorded timestamps (falling back to
		// meta.json only when neither is recorded) so SQLite WAL creation or
		// checkpoints cannot cause false drift between preview and capture.
		var recordedClock *int64
		switch {
		case session.Started != nil:
			ms := session.Started.UnixMilli()
			recordedClock = &ms
		case session.Ended != nil:
			ms := session.Ended.UnixMilli()
			recordedClock = &ms
		}
		return projectSession(session, filepath.Join(path, grokAgentHostMeta), recordedClock)
	}
	source := filepath.Join(path, chatHistory)
	if !importIsFile(source) {
		source = filepath.Join(path, "history.jsonl")
	}
	return readProjection(core.HarnessKindGrok, path, source)
}

// isGrokAgentHostSessionPath is whether a Grok Build session directory is a
// 2.0 one: it holds a 2.0 file, or it sits at `agent-host/sessions/<uuid>`,
// so an incomplete 2.0 directory fails as one instead of reading as 1.0.
func isGrokAgentHostSessionPath(path string) bool {
	if importIsFile(filepath.Join(path, "session.sqlite")) || importIsFile(filepath.Join(path, "meta.json")) {
		return true
	}
	sessions := filepath.Dir(path)
	return filepath.Base(sessions) == "sessions" && filepath.Base(filepath.Dir(sessions)) == "agent-host"
}

func readMuseTranscript(path string, originalKey string) (ClaudeTranscript, error) {
	cwd, err := museValidateTranscript(path, originalKey)
	if err != nil {
		return ClaudeTranscript{}, err
	}
	transcript, err := readProjection(core.HarnessKindMuse, path, path)
	if err != nil {
		return ClaudeTranscript{}, err
	}
	if transcript.Cwd != cwd {
		return ClaudeTranscript{}, errors.New("Muse session workspace changed while it was being read")
	}
	return transcript, nil
}

func readProjection(harness core.HarnessKind, key string, source string) (ClaudeTranscript, error) {
	adapter := importAdapter(harness, nil)
	if adapter == nil {
		return ClaudeTranscript{}, errors.New("native import unsupported")
	}
	var session *nativeparser.Session
	var err error
	if _, _, isKey := checkpoint.OpencodeDatabaseKey(key); harness == core.HarnessKindOpenCode && isKey {
		session, err = opencodeParseDatabase(adapter, key)
	} else {
		session, err = adapter.Parse(key)
	}
	if err != nil {
		return ClaudeTranscript{}, fmt.Errorf("read %s session %s: %w", harness.DisplayName(), key, err)
	}
	if (harness == core.HarnessKindAntigravity || harness == core.HarnessKindDsh || harness == core.HarnessKindOpenCode) && session.Subagent {
		return ClaudeTranscript{}, errors.New("native session belongs to a sub-agent")
	}
	return projectSession(session, source, nil)
}

// projectSession projects a parsed native session into the canonical
// transcript. When no visible message carries a timestamp, untimedClock is
// used if non-nil; otherwise source supplies a filesystem fallback clock for
// older streams with no timed dialogue.
func projectSession(session *nativeparser.Session, source string, untimedClock *int64) (ClaudeTranscript, error) {
	var cwd string
	if session.RawCwd != nil {
		cwd, _ = absoluteNativeCwd(*session.RawCwd)
	}
	if cwd == "" {
		return ClaudeTranscript{}, errors.New("native session has no absolute recorded working directory")
	}

	type dialogueEntry struct {
		body core.TranscriptBody
		// time is nil when the native record had no timestamp.
		time *int64
	}
	dialogue := []dialogueEntry{}
	if session.CompactedPrefix {
		compacted := l10n.Msg("Earlier turns were compacted by the native harness.")
		dialogue = append(dialogue, dialogueEntry{
			body: core.TranscriptBodySystem{Text: compacted.English(), Words: &compacted},
		})
	}
	sawPrompt := false
	nativeparser.FoldToolParts(session)
	for i, message := range session.Messages {
		var body core.TranscriptBody
		switch message.Role {
		case nativeparser.RoleTool:
			ev, ok := message.Tool.(*nativeparser.ToolEventSummary)
			if !ok || ev.Summary.Name == "tool" {
				continue
			}
			tool, err := ev.Summary.CompactNativeTool(i)
			if err != nil {
				return ClaudeTranscript{}, err
			}
			body = tool
		case nativeparser.RoleUser:
			text := core.StripHiddenPromptContext(message.Text)
			if strings.TrimSpace(text) == "" {
				continue
			}
			sawPrompt = true
			content, err := jsonvalue.Marshal(jsonvalue.Object{
				{Key: "type", Value: "text"},
				{Key: "text", Value: text},
			})
			if err != nil {
				return ClaudeTranscript{}, err
			}
			body = core.TranscriptBodyUser{Content: []json.RawMessage{content}}
		case nativeparser.RoleAssistant:
			if strings.TrimSpace(message.Text) == "" {
				continue
			}
			chunk, err := jsonvalue.Marshal(jsonvalue.Object{
				{Key: "content", Value: jsonvalue.Object{
					{Key: "type", Value: "text"},
					{Key: "text", Value: message.Text},
				}},
			})
			if err != nil {
				return ClaudeTranscript{}, err
			}
			chunks := []json.RawMessage{chunk}
			if message.IsThought {
				body = core.TranscriptBodyThought{Chunks: chunks, Streaming: false}
			} else {
				body = core.TranscriptBodyAgent{Chunks: chunks, Streaming: false}
			}
		default:
			panic(fmt.Sprintf("unknown native role %q", message.Role))
		}
		var at *int64
		if message.Ts != nil {
			millis := message.Ts.UnixMilli()
			at = &millis
		}
		dialogue = append(dialogue, dialogueEntry{body: body, time: at})
	}
	if !sawPrompt && !session.CompactedPrefix {
		return ClaudeTranscript{}, errors.New("native session contains no importable user prompt")
	}

	// Untimed leading items inherit the first visible native timestamp. The
	// source artifact supplies a clock for older streams with no timed
	// dialogue.
	var clock int64
	timed := false
	for _, entry := range dialogue {
		if entry.time != nil {
			clock, timed = *entry.time, true
			break
		}
	}
	if !timed {
		if untimedClock != nil {
			clock = *untimedClock
		} else {
			metadata, err := os.Stat(source)
			if err != nil {
				return ClaudeTranscript{}, importIOError(err)
			}
			clock = metadata.ModTime().UnixMilli()
		}
	}
	items := make([]*core.TranscriptItem, 0, len(dialogue))
	for index, entry := range dialogue {
		if entry.time != nil {
			clock = max(clock, *entry.time)
		}
		position := uint64(index) + 1
		stableID := fmt.Sprintf("import-%d", position)
		if _, user := entry.body.(core.TranscriptBodyUser); user {
			stableID = fmt.Sprintf("user-import-%d", position)
		}
		var latest *uint64
		if _, agent := entry.body.(core.TranscriptBodyAgent); agent {
			ordinal := position
			latest = &ordinal
		}
		items = append(items, &core.TranscriptItem{
			StableID:                  stableID,
			Position:                  position,
			LatestContentEventOrdinal: latest,
			CreatedAtMs:               clock,
			LastChangedAtMs:           clock,
			Body:                      entry.body,
		})
	}
	editedPaths := make([]string, len(session.OperationalEditedPaths))
	copy(editedPaths, session.OperationalEditedPaths)
	lastActivity := clock
	if session.Ended != nil {
		lastActivity = max(clock, session.Ended.UnixMilli())
	}
	return ClaudeTranscript{
		Cwd:              cwd,
		EditedPaths:      editedPaths,
		items:            items,
		lastActivityAtMs: &lastActivity,
	}, nil
}

// importedTranscriptFrontierDomain separates the digest of an imported
// transcript's frontier from every other digest.
const importedTranscriptFrontierDomain = "hel-imported-transcript-frontier-v1\x00"

// materialize is the imported transcript as a materialized session with id
// sessionID.
func (t *ClaudeTranscript) materialize(sessionID string) core.MaterializedSession {
	appliedEventOrdinal := uint64(len(t.items))
	appliedEventDigest := core.RelayEventGenesisDigest
	if appliedEventOrdinal != 0 {
		digest := sha256.New()
		digest.Write([]byte(importedTranscriptFrontierDomain))
		digest.Write([]byte(sessionID))
		digest.Write(binary.LittleEndian.AppendUint64(nil, appliedEventOrdinal))
		appliedEventDigest = core.LowerHex(digest.Sum(nil))
	}
	var lastActivity *int64
	if t.lastActivityAtMs != nil {
		value := *t.lastActivityAtMs
		lastActivity = &value
	}
	return core.MaterializedSession{
		SessionID:           sessionID,
		AppliedEventOrdinal: appliedEventOrdinal,
		AppliedEventDigest:  appliedEventDigest,
		LastActivityAtMs:    lastActivity,
		Execution:           core.MaterializedExecutionStateIdle{},
		SessionTitle:        nil,
		Configuration:       core.SessionConfiguration{},
		Transcript:          append([]*core.TranscriptItem(nil), t.items...),
		QueuedPrompts:       []core.MaterializedQueuedPrompt{},
		PendingElicitations: []core.ElicitationRequest{},
		ActiveTurn:          nil,
		LastTurnOutcome:     nil,
	}
}

// transcriptItemsEqual is Rust's `Vec<Arc<TranscriptItem>> == ...`: equal
// items in the same order. Items are compared by their serialized form;
// both sides come from the same projection, so their JSON members are in
// the same order.
func transcriptItemsEqual(left, right []*core.TranscriptItem) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		leftJSON, leftErr := json.Marshal(left[index])
		rightJSON, rightErr := json.Marshal(right[index])
		if leftErr != nil || rightErr != nil || string(leftJSON) != string(rightJSON) {
			return false
		}
	}
	return true
}

// importSQLiteColumns is the column names `PRAGMA table_info(table)` lists,
// each a TEXT value.
func importSQLiteColumns(conn *sql.DB, table string) ([]string, error) {
	rows, err := conn.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var cid, notNull, primaryKey any
		var name, kind, defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return nil, err
		}
		text, err := codexColumnText(name, 1)
		if err != nil {
			return nil, err
		}
		columns = append(columns, text)
	}
	return columns, rows.Err()
}
