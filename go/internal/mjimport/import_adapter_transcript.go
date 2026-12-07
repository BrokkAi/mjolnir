// Port of mj-import/src/import/adapter_transcript.rs.
//
// The Rust module parses native sessions with the SessionWiki adapters of
// the external crate brokk-sessionwiki (`sessionwiki::adapters::{Antigravity,
// ClaudeCode, Codex, Dsh, GrokBuild, KimiCode, Muse}`, its OpenCode adapter,
// and `sessionwiki::model::{Session, Role}`). No Go equivalent of that crate
// exists yet. sessionwikiAdapter, sessionwikiSession and sessionwikiMessage
// declare the part of its API this module uses, so the importer is written
// against it.
//
// Until brokk-sessionwiki has a Go port, importAdapter returns
// sessionwikiPendingAdapter: it reads a session's native id exactly as the
// adapter's `native_id` does, and lists the Antigravity CLI's conversations
// as its `store` does (small, self-contained parts of the adapters, ported
// from brokk-sessionwiki 0.34.28, the version the pinned Rust build locks;
// listing titles use the brokksessionwiki package's Redact and Truncate),
// and
// refuses to parse a conversation with an error that says the adapters are
// missing. Replace it with the ported adapters when they exist.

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
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	case core.HarnessKindClaude, core.HarnessKindCodex, core.HarnessKindKimi,
		core.HarnessKindGrok, core.HarnessKindOpenCode:
		return sessionwikiPendingAdapter{harness: harness}
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		// Both read their sessions with the Muse adapter.
		return sessionwikiPendingAdapter{harness: core.HarnessKindMuse}
	case core.HarnessKindAntigravity, core.HarnessKindDsh:
		// Antigravity::cli / cli_in_home and Dsh::acp_default / in_home.
		return sessionwikiPendingAdapter{harness: harness, home: home}
	case core.HarnessKindMcode:
		return nil
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(harness)))
}

// sessionwikiPendingAdapter stands in for one of brokk-sessionwiki's
// adapters (ClaudeCode, Codex, KimiCode, GrokBuild, Muse, the Antigravity
// CLI, DSH's bridge store, OpenCode) until that crate has a Go port. See the
// file comment.
type sessionwikiPendingAdapter struct {
	harness core.HarnessKind
	// home is the adapter's explicit home (Antigravity and DSH); nil for
	// the default store.
	home *string
}

// NativeID is the adapter's `native_id`.
func (a sessionwikiPendingAdapter) NativeID(key string) (string, bool) {
	switch a.harness {
	case core.HarnessKindClaude:
		// ClaudeCode: `filename_stem`.
		stem, ok := importPathFileStem(key)
		return stem, ok && utf8.ValidString(stem)
	case core.HarnessKindKimi, core.HarnessKindGrok:
		// KimiCode and GrokBuild: `directory_name`.
		name, ok := importPathFileName(key)
		return name, ok && utf8.ValidString(name)
	case core.HarnessKindCodex:
		if id, ok := sessionwikiFindInJSONLHeader(key, func(value any) (string, bool) {
			if recordType, ok := importJSONIndex(value, "type").(string); !ok || recordType != "session_meta" {
				return "", false
			}
			return importNonblank(importJSONIndex(importJSONIndex(value, "payload"), "id"), true)
		}); ok {
			return id, true
		}
		return sessionwikiRolloutSuffix(key)
	case core.HarnessKindMuse:
		parentPath, ok := importPathParent(key)
		if !ok {
			return "", false
		}
		parent, hasParent := importPathFileName(parentPath)
		hasParent = hasParent && utf8.ValidString(parent)
		if metadata, err := os.Lstat(key); err == nil && metadata.Mode().IsRegular() {
			if id, ok, err := sessionwikiMuseFirstStream(key); err == nil && ok {
				return id, true
			}
		}
		return parent, hasParent
	case core.HarnessKindAntigravity:
		// Antigravity: the conversation directory's name, read from a log
		// inside it or from the directory itself.
		directory := key
		parent, hasParent := importPathParent(key)
		if extension, ok := importPathExtension(key); (ok && extension == "jsonl") ||
			(hasParent && importPathEndsWith(parent, ".system_generated/logs")) {
			conversation, ok := sessionwikiAntigravityConversationDir(key)
			if !ok {
				return "", false
			}
			directory = conversation
		}
		name, ok := importPathFileName(directory)
		return name, ok && utf8.ValidString(name)
	case core.HarnessKindDsh:
		// Dsh: a bridge record's own id, or the CLI store's session id.
		nativeLayout := false
		if parent, ok := importPathParent(key); ok {
			if grandparent, ok := importPathParent(parent); ok {
				name, ok := importPathFileName(grandparent)
				nativeLayout = ok && name == "sessions"
			}
		}
		if extension, ok := importPathExtension(key); ok && extension == "json" && !nativeLayout && !importIsDir(key) {
			return sessionwikiJSONFileID(key)
		}
		return sessionwikiDshNativeID(key)
	case core.HarnessKindOpenCode:
		// OpenCode: the ID of a `<database>\x1f<id>` key, or a legacy JSON
		// record's own id.
		if _, id, found := strings.Cut(key, "\x1f"); found {
			return id, id != ""
		}
		return sessionwikiJSONFileID(key)
	}
	return "", false
}

// importPathEndsWith is Rust's `Path::ends_with`: whether suffix is a
// component suffix of path.
func importPathEndsWith(path, suffix string) bool {
	pathComponents, suffixComponents := importPathComponents(path), importPathComponents(suffix)
	if len(suffixComponents) > len(pathComponents) {
		return false
	}
	offset := len(pathComponents) - len(suffixComponents)
	for index, component := range suffixComponents {
		if pathComponents[offset+index] != component {
			return false
		}
	}
	return true
}

// Parse is the adapter's `parse`, which needs the ported adapter.
func (a sessionwikiPendingAdapter) Parse(path string) (sessionwikiSession, error) {
	return sessionwikiSession{}, a.unported()
}

// ParseKey is the adapter's `parse_key`, which needs the ported adapter.
func (a sessionwikiPendingAdapter) ParseKey(key string) (sessionwikiSession, error) {
	return sessionwikiSession{}, a.unported()
}

func (a sessionwikiPendingAdapter) unported() error {
	return fmt.Errorf(
		"the Go build cannot read %s conversations yet: the SessionWiki session adapters (brokk-sessionwiki) are not ported",
		a.harness.DisplayName())
}

// Store is the adapter's `store`. Of the adapters the importer lists
// through a store, only the Antigravity CLI's is read; DSH and OpenCode are
// listed from their files directly.
func (a sessionwikiPendingAdapter) Store() *sessionwikiStore {
	if a.harness != core.HarnessKindAntigravity {
		return nil
	}
	return sessionwikiAntigravityStore(a.home)
}

// sessionwikiHeaderBytes is how much decoded text
// `util::find_in_jsonl_header` reads.
const sessionwikiHeaderBytes = 256 * 1024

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
			file.Close()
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

// sessionwikiFindInJSONLHeader is `util::find_in_jsonl_header`: inspect
// complete JSONL records within a bounded decoded header.
func sessionwikiFindInJSONLHeader(path string, find func(value any) (string, bool)) (string, bool) {
	source, err := sessionwikiLineReader(path)
	if err != nil {
		return "", false
	}
	defer source.Close()
	reader := bufio.NewReader(io.LimitReader(source, sessionwikiHeaderBytes))
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", false
		}
		if len(line) == 0 {
			return "", false
		}
		if value, parseErr := jsonvalue.Parse(line); parseErr == nil {
			if found, ok := find(value); ok {
				return found, true
			}
		}
		if err != nil {
			return "", false
		}
	}
}

// sessionwikiRolloutSuffix is the Codex adapter's `rollout_suffix`: the UUID
// a `rollout-...-<uuid>.jsonl[.zst]` file name ends in.
func sessionwikiRolloutSuffix(path string) (string, bool) {
	name, ok := importPathFileName(path)
	if !ok || !utf8.ValidString(name) {
		return "", false
	}
	stem, ok := strings.CutSuffix(name, ".jsonl.zst")
	if !ok {
		stem, ok = strings.CutSuffix(name, ".jsonl")
	}
	if !ok {
		return "", false
	}
	rollout, ok := strings.CutPrefix(stem, "rollout-")
	if !ok || len(rollout) < 36 || !utf8.RuneStart(rollout[len(rollout)-36]) {
		return "", false
	}
	prefix, id := rollout[:len(rollout)-36], rollout[len(rollout)-36:]
	if !strings.HasSuffix(prefix, "-") {
		return "", false
	}
	for index := 0; index < len(id); index++ {
		b := id[index]
		switch index {
		case 8, 13, 18, 23:
			if b != '-' {
				return "", false
			}
		default:
			if !('0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F') {
				return "", false
			}
		}
	}
	return id, true
}

// sessionwikiMuseFirstStream is the Muse adapter's `first_stream`: the
// stream id of the first supported record.
func sessionwikiMuseFirstStream(path string) (string, bool, error) {
	source, err := sessionwikiLineReader(path)
	if err != nil {
		return "", false, err
	}
	defer source.Close()
	reader := bufio.NewReader(source)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", false, importIOError(err)
		}
		if len(line) == 0 {
			return "", false, nil
		}
		if value, parseErr := jsonvalue.Parse(line); parseErr == nil {
			if id, ok := sessionwikiMuseStreamID(value); ok {
				return id, true, nil
			}
		}
		if err != nil {
			return "", false, nil
		}
	}
}

// sessionwikiMuseStreamID is the Muse adapter's `stream_id`.
func sessionwikiMuseStreamID(value any) (string, bool) {
	if _, retained := importJSONGet(value, "retained_frame"); retained || !sessionwikiMuseSupportedRecord(value) {
		return "", false
	}
	return importNonblank(importJSONPointer(value, "stream", "id"))
}

// sessionwikiMuseSupportedRecord is the Muse adapter's `supported_record`.
func sessionwikiMuseSupportedRecord(value any) bool {
	isOne := func(number any) bool {
		switch number := number.(type) {
		case int64:
			return number == 1
		case uint64:
			return number == 1
		}
		return false
	}
	if !isOne(importJSONIndex(value, "schema_version")) {
		return false
	}
	if kind, ok := importJSONStr(importJSONPointer(value, "stream", "kind")); !ok || kind != "session" {
		return false
	}
	if _, ok := importJSONStr(importJSONPointer(value, "stream", "id")); !ok {
		return false
	}
	if _, ok := importJSONIndex(value, "payload").(jsonvalue.Object); !ok {
		return false
	}
	payloadType, _ := importJSONIndex(value, "payload_type").(string)
	version := importJSONIndex(value, "payload_schema_version")
	switch payloadType {
	case "runtime.session":
		switch version := version.(type) {
		case int64:
			return version == 1 || version == 2
		case uint64:
			return version == 1 || version == 2
		}
		return false
	case "runtime.session.metadata", "runtime.user_intent.accepted",
		"runtime.user_intent.materialized", "session.name.changed":
		return isOne(version)
	}
	return false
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
		dialogue = append(dialogue, dialogueEntry{
			body: core.TranscriptBodySystem{Text: "Earlier turns were compacted by the native harness."},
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

// The parts of brokk-sessionwiki 0.34.28 the importer reads for the
// Antigravity CLI, DSH and OpenCode (see the file comment).

// sessionwikiAntigravityConversationDir is the Antigravity adapter's
// `conversation_dir`: the conversation directory a log file belongs to.
func sessionwikiAntigravityConversationDir(path string) (string, bool) {
	parent, ok := importPathParent(path)
	if !ok {
		return "", false
	}
	if importPathEndsWith(parent, ".system_generated/logs") {
		logs, ok := importPathParent(parent)
		if !ok {
			return "", false
		}
		return importPathParent(logs)
	}
	return parent, true
}

// sessionwikiAntigravityFiles are the Antigravity adapter's `FILES`: the
// logs a conversation directory may hold, best first.
var sessionwikiAntigravityFiles = [4]string{
	".system_generated/logs/transcript_full.jsonl",
	".system_generated/logs/transcript.jsonl",
	"transcript_full.jsonl",
	"transcript.jsonl",
}

// sessionwikiAntigravitySources is the Antigravity adapter's `sources`: the
// logs of one conversation directory, refusing any that escape it.
func sessionwikiAntigravitySources(dir string) ([]string, error) {
	var out []string
	for _, name := range sessionwikiAntigravityFiles {
		path := importJoin(dir, name)
		metadata, err := os.Stat(path)
		switch {
		case err == nil && metadata.Mode().IsRegular():
			canonical, err := importCanonicalize(path)
			if err != nil {
				return nil, err
			}
			canonicalDir, err := importCanonicalize(dir)
			if err != nil {
				return nil, err
			}
			if !importPathStartsWith(canonical, canonicalDir) {
				return nil, errors.New("transcript escapes its conversation directory")
			}
			out = append(out, path)
		case err == nil:
		case importIsNotFound(err):
			// path.ancestors().take_while(|p| *p != dir)
			for node := path; importComparePaths(node, dir) != 0; {
				if info, err := os.Lstat(node); err == nil && info.Mode()&os.ModeSymlink != 0 {
					return nil, fmt.Errorf("unreadable transcript symlink in %s", path)
				}
				parent, ok := importPathParent(node)
				if !ok {
					break
				}
				node = parent
			}
		default:
			return nil, fmt.Errorf("stat %s: %w", path, importIOError(err))
		}
	}
	return out, nil
}

// sessionwikiAntigravityStore is the Antigravity CLI adapter's `store`
// (`Antigravity::cli` without a home, `cli_in_home` with one) as far as
// the importer reads it: the conversation directories that hold a log,
// their logs, and whether anything could not be read. nil when the store's
// root does not exist.
func sessionwikiAntigravityStore(home *string) *sessionwikiStore {
	var base string
	if home != nil {
		base = *home
	} else {
		userHome, ok := core.UserHome()
		if !ok {
			return nil
		}
		base = filepath.Join(userHome, ".gemini")
	}
	root := importCanonicalizeOr(filepath.Join(base, "antigravity-cli", "brain"))
	if !importExists(root) {
		return nil
	}
	store := &sessionwikiStore{}
	parent, ok := importPathParent(root)
	if !ok {
		return nil
	}
	if err := sessionwikiAntigravityReadSummaries(importJoin(parent, "conversation_summaries.db")); err != nil {
		// A transient metadata failure must not replace indexed titles,
		// workspaces or parent relationships with transcript fallbacks.
		store.HadError = true
		return store
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		store.HadError = true
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		paths, err := sessionwikiAntigravitySources(dir)
		if err == nil {
			// change_token reads each log's metadata.
			for _, path := range paths {
				if _, statErr := os.Stat(path); statErr != nil {
					err = statErr
					break
				}
			}
		}
		switch {
		case err != nil:
			store.HadError = true
		case len(paths) > 0:
			store.Keys = append(store.Keys, core.LossyUTF8([]byte(dir)))
			store.Files = append(store.Files, paths...)
		}
	}
	slices.Sort(store.Keys)
	return store
}

// sessionwikiAntigravityReadSummaries reads the conversation summary
// database as the Antigravity adapter's `read_summaries` does, failing
// where it fails. The importer keeps none of the summaries it reads: they
// only decide whether the store could be read.
func sessionwikiAntigravityReadSummaries(db string) error {
	metadata, err := os.Stat(db)
	switch {
	case importIsNotFound(err):
		return nil
	case err != nil:
		return importIOError(err)
	case !metadata.Mode().IsRegular():
		return errors.New("summary database is not a file")
	}
	conn, err := sql.Open("sqlite", importSQLiteReadOnlyURI(db))
	if err != nil {
		return err
	}
	defer conn.Close()
	columns, err := importSQLiteColumns(conn, "conversation_summaries")
	if err != nil {
		return err
	}
	updated := "NULL"
	if slices.Contains(columns, "last_modified_time") {
		updated = "last_modified_time"
	}
	parent := "''"
	if slices.Contains(columns, "parent_conversation_id") {
		parent = "parent_conversation_id"
	}
	rows, err := conn.Query(fmt.Sprintf(
		"SELECT conversation_id,title,workspace_uris,%s,%s FROM conversation_summaries WHERE ?1 IS NULL", parent, updated), nil)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		values := make([]any, 5)
		pointers := make([]any, 5)
		for index := range values {
			pointers[index] = &values[index]
		}
		if err := rows.Scan(pointers...); err != nil {
			return err
		}
		// conversation_id is a String; the next three are Option<String>.
		if _, err := codexColumnText(values[0], 0); err != nil {
			return err
		}
		for index := 1; index <= 3; index++ {
			if _, err := importColumnOptionalText(values[index], index); err != nil {
				return err
			}
		}
	}
	return rows.Err()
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

// sessionwikiMaxSessionFileBytes is `util::MAX_SESSION_FILE_BYTES`.
const sessionwikiMaxSessionFileBytes = 256 * 1024 * 1024

// sessionwikiJSONFileID is `adapters::json_file_id`: a JSON record's
// non-blank `id`, else its file stem.
func sessionwikiJSONFileID(path string) (string, bool) {
	if metadata, err := os.Stat(path); err == nil && metadata.Size() <= sessionwikiMaxSessionFileBytes {
		if text, err := os.ReadFile(path); err == nil && utf8.Valid(text) {
			if value, err := jsonvalue.Parse(text); err == nil {
				if id, ok := importNonblank(importJSONGet(value, "id")); ok {
					return id, true
				}
			}
		}
	}
	stem, ok := importPathFileStem(path)
	return stem, ok && utf8.ValidString(stem)
}

// sessionwikiDshCurrentVersion is the DSH adapter's `CURRENT_VERSION` of
// its CLI store's session generations.
const sessionwikiDshCurrentVersion = 2

// sessionwikiDshNativeID is the DSH adapter's `native::native_id` for a
// session directory of the DSH CLI store: the id its newest generation's
// header records, else the id its directory name encodes.
func sessionwikiDshNativeID(key string) (string, bool) {
	encoded, ok := importPathFileName(key)
	if !ok || !utf8.ValidString(encoded) {
		return "", false
	}
	if id, ok := sessionwikiDshReadNativeID(key); ok {
		return id, true
	}
	return sessionwikiDshDecodeSegment(encoded)
}

func sessionwikiDshReadNativeID(key string) (string, bool) {
	// checked_directory: neither the session nor its project is a link.
	node := key
	for range 3 {
		info, err := os.Lstat(node)
		if err != nil || !info.IsDir() {
			return "", false
		}
		parent, ok := importPathParent(node)
		if !ok {
			break
		}
		node = parent
	}
	path, version, found, err := sessionwikiDshSelectGeneration(key)
	if err != nil || !found || version > sessionwikiDshCurrentVersion {
		return "", false
	}
	source, err := sessionwikiLineReader(path)
	if err != nil {
		return "", false
	}
	defer source.Close()
	reader := bufio.NewReader(io.LimitReader(source, 256*1024))
	for {
		line, err := reader.ReadString('\n')
		if line == "" || !utf8.ValidString(line) {
			return "", false
		}
		if strings.TrimSpace(line) != "" {
			header, parseErr := jsonvalue.Parse([]byte(line))
			if parseErr != nil {
				return "", false
			}
			return sessionwikiDshValidateHeader(header, version, key)
		}
		if err != nil {
			return "", false
		}
	}
}

// sessionwikiDshGenerationVersion is the version a generation file name
// (`session.jsonl` or `session.vN.jsonl`, optionally zstd-compressed)
// records.
func sessionwikiDshGenerationVersion(name string) (uint64, bool) {
	if trimmed, ok := strings.CutSuffix(name, ".zstd"); ok {
		name = trimmed
	} else if trimmed, ok := strings.CutSuffix(name, ".zst"); ok {
		name = trimmed
	}
	if name == "session.jsonl" {
		return 0, true
	}
	digits, ok := strings.CutPrefix(name, "session.v")
	if !ok {
		return 0, false
	}
	if digits, ok = strings.CutSuffix(digits, ".jsonl"); !ok {
		return 0, false
	}
	if strings.HasPrefix(digits, "0") || strings.Trim(digits, "0123456789") != "" {
		return 0, false
	}
	version, err := strconv.ParseUint(digits, 10, 64)
	if err != nil || version == 0 || version > 9_007_199_254_740_991 {
		return 0, false
	}
	return version, true
}

// sessionwikiDshSelectGeneration is the newest generation file of a
// session directory; found is false when it has none.
func sessionwikiDshSelectGeneration(dir string) (path string, version uint64, found bool, err error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return "", 0, false, err
	}
	if !info.IsDir() {
		return "", 0, false, errors.New("native session is not a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", 0, false, err
	}
	ambiguous := false
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) {
			continue
		}
		candidate, ok := sessionwikiDshGenerationVersion(name)
		if !ok {
			continue
		}
		switch {
		case found && version > candidate:
		case found && version == candidate:
			ambiguous = true
		default:
			path, version, found, ambiguous = filepath.Join(dir, name), candidate, true, false
		}
	}
	if ambiguous {
		return "", 0, false, errors.New("native session has multiple encodings of its newest generation")
	}
	if found {
		info, err := os.Lstat(path)
		if err != nil {
			return "", 0, false, err
		}
		if !info.Mode().IsRegular() {
			return "", 0, false, errors.New("native generation is not a regular file")
		}
	}
	return path, version, found, nil
}

// sessionwikiDshValidateHeader is the id a valid generation header records
// for the session directory dir.
func sessionwikiDshValidateHeader(header any, version uint64, dir string) (string, bool) {
	asU64 := func(value any) (uint64, bool) {
		switch number := value.(type) {
		case int64:
			return uint64(number), number >= 0
		case uint64:
			return number, true
		}
		return 0, false
	}
	recordType, _ := importJSONIndex(header, "type").(string)
	recordVersion, versionOK := asU64(importJSONIndex(header, "version"))
	id, _ := importJSONIndex(header, "id").(string)
	_, depthOK := asU64(importJSONIndex(header, "delegationDepth"))
	originOK := true
	if origin, present := importJSONGet(header, "origin"); present {
		text, isText := origin.(string)
		originOK = isText && text == "subagent"
	}
	fieldsOK := true
	for _, field := range []string{"parentSession", "agentPreset"} {
		if value, present := importJSONGet(header, field); present {
			_, isText := value.(string)
			fieldsOK = fieldsOK && isText
		}
	}
	_, seeded := importJSONIndex(header, "isSeeded").(bool)
	if recordType != "session" || !versionOK || recordVersion != version || id == "" ||
		!sessionwikiDshTimestamp(importJSONIndex(header, "createdAt")) || !depthOK || !originOK || !fieldsOK ||
		(version >= 2 && !seeded) {
		return "", false
	}
	name, ok := importPathFileName(dir)
	if !ok || !utf8.ValidString(name) || name != sessionwikiDshEncodeSegment(id) {
		return "", false
	}
	return id, true
}

// sessionwikiDshTimestamp is whether value is a timestamp the DSH adapter
// reads: non-negative milliseconds within chrono's range.
func sessionwikiDshTimestamp(value any) bool {
	var millis int64
	switch number := value.(type) {
	case int64:
		millis = number
	case uint64:
		if number > math.MaxInt64 {
			return false
		}
		millis = int64(number)
	default:
		return false
	}
	// chrono's DateTime::from_timestamp_millis covers years up to 262143.
	const maxMillis = 8_210_266_876_799_999
	return millis >= 0 && millis <= maxMillis
}

// sessionwikiDshDecodeSegment is the session id a CLI store directory name
// encodes, when the name is that id's canonical encoding.
func sessionwikiDshDecodeSegment(encoded string) (string, bool) {
	var units []uint16
	for index := 0; index < len(encoded); index++ {
		b := encoded[index]
		if b != '~' {
			units = append(units, uint16(b))
			continue
		}
		if index+5 > len(encoded) {
			return "", false
		}
		var unit uint16
		for _, digit := range []byte(encoded[index+1 : index+5]) {
			var value byte
			switch {
			case '0' <= digit && digit <= '9':
				value = digit - '0'
			case 'a' <= digit && digit <= 'f':
				value = digit - 'a' + 10
			case 'A' <= digit && digit <= 'F':
				value = digit - 'A' + 10
			default:
				return "", false
			}
			unit = unit*16 + uint16(value)
		}
		units = append(units, unit)
		index += 4
	}
	decoded, ok := sessionwikiFromUTF16(units)
	if !ok || decoded == "" || sessionwikiDshEncodeSegment(decoded) != encoded {
		return "", false
	}
	return decoded, true
}

// sessionwikiFromUTF16 is Rust's `String::from_utf16`: false for an
// unpaired surrogate.
func sessionwikiFromUTF16(units []uint16) (string, bool) {
	var decoded strings.Builder
	for index := 0; index < len(units); index++ {
		unit := rune(units[index])
		switch {
		case utf16.IsSurrogate(unit):
			if unit >= 0xDC00 || index+1 >= len(units) {
				return "", false
			}
			pair := utf16.DecodeRune(unit, rune(units[index+1]))
			if pair == unicode.ReplacementChar {
				return "", false
			}
			decoded.WriteRune(pair)
			index++
		default:
			decoded.WriteRune(unit)
		}
	}
	return decoded.String(), true
}

// sessionwikiDshEncodeSegment is a session id's directory name in the DSH
// CLI store.
func sessionwikiDshEncodeSegment(id string) string {
	switch id {
	case ".":
		return "~002E"
	case "..":
		return "~002E~002E"
	}
	var out strings.Builder
	for _, unit := range utf16.Encode([]rune(id)) {
		if unit <= 127 && (('a' <= unit && unit <= 'z') || ('A' <= unit && unit <= 'Z') ||
			('0' <= unit && unit <= '9') || unit == '.' || unit == '_' || unit == '-') {
			out.WriteByte(byte(unit))
		} else {
			fmt.Fprintf(&out, "~%04X", unit)
		}
	}
	return out.String()
}
