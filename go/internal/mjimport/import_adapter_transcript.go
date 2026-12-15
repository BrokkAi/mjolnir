// Port of mj-import/src/import/adapter_transcript.rs.
//
// The Rust module parses native sessions with the SessionWiki adapters of
// the external crate brokk-sessionwiki (`sessionwiki::adapters::{Antigravity,
// ClaudeCode, Codex, Dsh, GrokBuild, KimiCode, Muse}`, its OpenCode adapter,
// and `sessionwiki::model::{Session, Role}`), which the Go build has as the
// package brokksessionwiki. sessionwikiAdapter, sessionwikiSession and
// sessionwikiMessage declare the part of its API this module uses, and
// importAdapter returns brokksessionwiki's adapters through them.

package mjimport

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// sessionwikiAdapter is the part of `sessionwiki::adapters::Adapter` the
// importer uses.
type sessionwikiAdapter interface {
	// NativeID is the literal harness identity, when it can be resolved from
	// the key or source.
	NativeID(key string) (string, bool)
	// Parse parses one session file.
	Parse(path string) (sessionwikiSession, error)
	// ParseKey parses one session out of a shared store by its key.
	ParseKey(key string) (sessionwikiSession, error)
	// Store is the shared store of an adapter that keeps many sessions in
	// one place; nil for an ordinary file-per-session adapter.
	Store() *sessionwikiStore
}

// sessionwikiStore is the part of `sessionwiki::adapters::Store` the
// importer reads: every session's key (its change token is not read), the
// backing files, and whether a backing store could not be read.
type sessionwikiStore struct {
	Keys     []string
	Files    []string
	HadError bool
}

// sessionwikiRole is `sessionwiki::model::Role`.
type sessionwikiRole int

const (
	sessionwikiRoleUser sessionwikiRole = iota
	sessionwikiRoleAssistant
	sessionwikiRoleTool
)

// sessionwikiMessage is the part of `sessionwiki::model::Message` the
// projection reads.
type sessionwikiMessage struct {
	Role sessionwikiRole
	Text string
	// Ts is nil when the message has no timestamp.
	Ts *time.Time
	// IsThought is true for assistant reasoning summaries.
	IsThought bool
}

// sessionwikiSession is the part of `sessionwiki::model::Session` the
// projection reads.
type sessionwikiSession struct {
	// RawCwd is the literal native working directory; nil when absent.
	RawCwd *string
	// OperationalEditedPaths are literal paths backed by the adapter's native
	// write evidence.
	OperationalEditedPaths []string
	// CompactedPrefix: the source begins with compacted history before its
	// first real prompt.
	CompactedPrefix bool
	// Ended is nil when unknown.
	Ended    *time.Time
	Messages []sessionwikiMessage
	// Subagent: the session belongs to a sub-agent.
	Subagent bool
}

// importAdapter is the SessionWiki adapter that reads a harness's native
// sessions. home, when given, is the profile home the Antigravity CLI and
// DSH adapters read; without it they read their default stores. nil for a
// harness whose native sessions are not imported (MiniMax Code).
func importAdapter(harness core.HarnessKind, home *string) sessionwikiAdapter {
	switch harness {
	case core.HarnessKindClaude:
		return sessionwikiBrokk{inner: brokksessionwiki.ClaudeCodeDefault()}
	case core.HarnessKindCodex:
		return sessionwikiBrokk{inner: brokksessionwiki.CodexDefault()}
	case core.HarnessKindKimi:
		return sessionwikiBrokk{inner: brokksessionwiki.KimiCodeDefault()}
	case core.HarnessKindGrok:
		return sessionwikiBrokk{inner: brokksessionwiki.GrokBuildDefault()}
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		return sessionwikiBrokk{inner: brokksessionwiki.MuseDefault()}
	case core.HarnessKindAntigravity:
		if home == nil {
			return sessionwikiBrokk{inner: brokksessionwiki.AntigravityCLI()}
		}
		return sessionwikiBrokk{inner: brokksessionwiki.AntigravityCLIInHome(*home)}
	case core.HarnessKindDsh:
		if home == nil {
			return sessionwikiBrokk{inner: brokksessionwiki.DshACPDefault()}
		}
		return sessionwikiBrokk{inner: brokksessionwiki.DshInHome(*home)}
	case core.HarnessKindOpenCode:
		adapter := brokksessionwiki.ByName("opencode")
		if adapter == nil {
			panic("SessionWiki includes OpenCode")
		}
		return sessionwikiBrokk{inner: adapter}
	case core.HarnessKindMcode:
		return nil
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(harness)))
}

// sessionwikiBrokk is one of brokk-sessionwiki's adapters, seen through the
// part of its API the importer uses.
type sessionwikiBrokk struct {
	inner brokksessionwiki.Adapter
}

// NativeID is the adapter's `native_id`.
func (a sessionwikiBrokk) NativeID(key string) (string, bool) {
	return a.inner.NativeID(key)
}

func (a sessionwikiBrokk) NativeIDDefinitive(key string) (string, bool, bool) {
	return brokksessionwiki.NativeIDDefinitive(a.inner, key)
}

// Parse is the adapter's `parse`.
func (a sessionwikiBrokk) Parse(path string) (sessionwikiSession, error) {
	return sessionwikiSessionOf(a.inner.Parse(path))
}

// ParseKey is the adapter's `parse_key`.
func (a sessionwikiBrokk) ParseKey(key string) (sessionwikiSession, error) {
	return sessionwikiSessionOf(a.inner.ParseKey(key))
}

// Store is the adapter's `store`.
func (a sessionwikiBrokk) Store() *sessionwikiStore {
	store := a.inner.Store()
	if store == nil {
		return nil
	}
	keys := make([]string, len(store.Keys))
	for index, key := range store.Keys {
		keys[index] = key.Key
	}
	return &sessionwikiStore{Keys: keys, Files: store.Files, HadError: store.HadError}
}

// sessionwikiSessionOf is the part of a parsed `sessionwiki::model::Session`
// the importer reads.
func sessionwikiSessionOf(session *brokksessionwiki.Session, err error) (sessionwikiSession, error) {
	if err != nil {
		return sessionwikiSession{}, err
	}
	messages := make([]sessionwikiMessage, len(session.Messages))
	for index, message := range session.Messages {
		var role sessionwikiRole
		switch message.Role {
		case brokksessionwiki.RoleUser:
			role = sessionwikiRoleUser
		case brokksessionwiki.RoleAssistant:
			role = sessionwikiRoleAssistant
		case brokksessionwiki.RoleTool:
			role = sessionwikiRoleTool
		default:
			panic(fmt.Sprintf("unknown message role %q", string(message.Role)))
		}
		messages[index] = sessionwikiMessage{Role: role, Text: message.Text, Ts: message.Ts, IsThought: message.IsThought}
	}
	return sessionwikiSession{
		RawCwd:                 session.RawCwd,
		OperationalEditedPaths: session.OperationalEditedPaths,
		CompactedPrefix:        session.CompactedPrefix,
		Ended:                  session.Ended,
		Messages:               messages,
		Subagent:               session.Subagent,
	}, nil
}

// sessionwikiLineReader is `util::line_reader`: the file, decompressed when
// its extension is `zst` or `zstd`, every concatenated frame in turn.
func sessionwikiLineReader(path string) (io.ReadCloser, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, importIOError(err))
	}
	if extension, ok := importPathExtension(path); ok && (extension == "zst" || extension == "zstd") {
		decoder, err := zstd.NewReader(bufio.NewReader(file))
		if err != nil {
			file.Close() //nolint:errcheck // read-only handle
			return nil, err
		}
		return sessionwikiDecoder{decoder: decoder, file: file}, nil
	}
	return file, nil
}

type sessionwikiDecoder struct {
	decoder *zstd.Decoder
	file    *os.File
}

func (d sessionwikiDecoder) Read(buffer []byte) (int, error) { return d.decoder.Read(buffer) }

func (d sessionwikiDecoder) Close() error {
	d.decoder.Close()
	return d.file.Close()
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

func ReadGrokTranscript(path string) (GrokTranscript, error) {
	source := filepath.Join(path, chatHistory)
	if !importIsFile(source) {
		source = filepath.Join(path, "history.jsonl")
	}
	return readProjection(core.HarnessKindGrok, path, source)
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
	var session sessionwikiSession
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
	return projectSession(session, source)
}

// projectSession projects a parsed native session into the canonical
// transcript. source supplies a clock for older streams with no timed
// dialogue.
func projectSession(session sessionwikiSession, source string) (ClaudeTranscript, error) {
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
	for _, message := range session.Messages {
		var body core.TranscriptBody
		switch message.Role {
		case sessionwikiRoleTool:
			continue
		case sessionwikiRoleUser:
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
		case sessionwikiRoleAssistant:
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
			panic(fmt.Sprintf("unknown SessionWiki role %d", message.Role))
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
		metadata, err := os.Stat(source)
		if err != nil {
			return ClaudeTranscript{}, importIOError(err)
		}
		clock = metadata.ModTime().UnixMilli()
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
