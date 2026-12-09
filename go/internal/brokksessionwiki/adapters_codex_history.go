// Port of brokk-sessionwiki 0.34.30 src/adapters/codex/history.rs.

package brokksessionwiki

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// CodexHistory reads threads Codex keeps only in its history database.
//
// Codex keeps paginated thread history in `thread_history_<n>.sqlite`
// (`thread_items`, one JSON item per row) and the thread registry - cwd and
// source - in `state_<n>.sqlite`. After migrating a thread it may drop the
// rollout, leaving the database as the only copy. This store lists the
// threads that have no rollout in `sessions/` or `archived_sessions/`;
// threads that still have one are read from the rollout by Codex.
type CodexHistory struct {
	AdapterDefaults
	// home is the explicit Codex home, or nil for `~/.codex`.
	home *string
}

// CodexHistoryDefault is `CodexHistory::default()`: the history database at
// its stock location.
func CodexHistoryDefault() *CodexHistory {
	return &CodexHistory{}
}

// CodexHistoryInHome is the history of the Codex install rooted at home.
func CodexHistoryInHome(home string) *CodexHistory {
	return &CodexHistory{home: &home}
}

func (a *CodexHistory) codexHome() (string, bool) {
	if a.home != nil {
		return *a.home, true
	}
	home, ok := homeDir()
	if !ok {
		return "", false
	}
	return codexJoin(home, ".codex"), true
}

func (a *CodexHistory) db() (string, bool) {
	home, ok := a.codexHome()
	if !ok {
		return "", false
	}
	if newest, ok := codexNewest(home, "thread_history_"); ok {
		return newest, true
	}
	return codexJoin(home, "thread_history_1.sqlite"), true
}

// rolloutIDs are the native ids of every rollout on disk, from the file names
// alone.
func (a *CodexHistory) rolloutIDs(home string, hadError *bool) map[string]bool {
	ids := map[string]bool{}
	for _, name := range []string{"sessions", "archived_sessions"} {
		dir := codexJoin(home, name)
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		codexWalk(dir, func(_ string, entry fs.DirEntry) {
			name := entry.Name()
			if entry.Type().IsRegular() && strings.HasPrefix(name, "rollout-") {
				if id, ok := NativeIDOf(name); ok {
					ids[id] = true
				}
			}
		}, func() { *hadError = true })
	}
	return ids
}

// codexNewest is the highest-numbered `<prefix><n>.sqlite` in home.
func codexNewest(home, prefix string) (string, bool) {
	entries, err := os.ReadDir(home)
	if err != nil {
		return "", false
	}
	var best string
	var bestNumber uint32
	found := false
	for _, entry := range entries {
		digits, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		digits, ok = strings.CutSuffix(digits, ".sqlite")
		if !ok {
			continue
		}
		number, ok := codexParseU32(digits)
		if !ok {
			continue
		}
		// max_by_key keeps the last of equal maxima.
		if !found || number >= bestNumber {
			best, bestNumber, found = codexJoin(home, entry.Name()), number, true
		}
	}
	return best, found
}

// codexParseU32 is `str::parse::<u32>`: an optional `+` and decimal digits.
func codexParseU32(text string) (uint32, bool) {
	if strings.HasPrefix(text, "+") {
		text = text[1:]
	}
	if text == "" || strings.HasPrefix(text, "+") || strings.HasPrefix(text, "-") {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 32)
	return uint32(value), err == nil
}

const codexKeySep = "\u001f"

func codexOpenRO(db string) (*store.Connection, error) {
	return store.OpenConnectionReadOnly(db)
}

// codexStamp is the size and modification time of one history file.
type codexStamp struct {
	size     uint64
	modified time.Time
}

// codexFingerprint is the size and modification time of the history db and of
// its `-wal` file, or nil for a file that does not exist. Codex writes
// through the WAL, so the main file can stay unchanged while threads change.
type codexFingerprint [2]*codexStamp

func (f codexFingerprint) equal(other codexFingerprint) bool {
	for i := range f {
		switch {
		case f[i] == nil && other[i] == nil:
		case f[i] == nil || other[i] == nil:
			return false
		case f[i].size != other[i].size || !f[i].modified.Equal(other[i].modified):
			return false
		}
	}
	return true
}

func codexStampOf(path string) (*codexStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &codexStamp{size: uint64(info.Size()), modified: info.ModTime()}, nil
}

func codexFingerprintOf(db string) (codexFingerprint, error) {
	var fingerprint codexFingerprint
	var err error
	if fingerprint[0], err = codexStampOf(db); err != nil {
		return fingerprint, err
	}
	fingerprint[1], err = codexStampOf(db + "-wal")
	return fingerprint, err
}

// codexSettled is how long the history files must be unchanged before a scan
// of them is kept. SQLite writes a commit's WAL frames before it publishes
// the commit in shared memory, which changes no file, so a scan right after a
// write can miss that commit while the fingerprint already shows it. Waiting
// also covers file systems that store modification times in whole seconds.
const codexSettled = 10 * time.Second

// codexThreadScans counts how many times a scan read `thread_items` to list
// threads. Rust keeps it in a `#[cfg(test)]` thread-local (`THREAD_SCANS`);
// Go has no per-test thread, so it is one counter for the process, and a test
// compares the count before and after.
var codexThreadScans atomic.Int64

type codexThread struct {
	id    string
	token int64
}

type codexScan struct {
	fingerprint codexFingerprint
	threads     []codexThread
}

var (
	codexScansMu sync.Mutex
	codexScans   = map[string]codexScan{}
)

// codexThreadTokens is every thread in the history db with its change-token
// (its newest item time). Finding the newest item reads every row of
// `thread_items`, and the db can hold gigabytes, so the result is kept for
// the life of the process and read again only when the db or its WAL file
// changed.
func codexThreadTokens(db string) ([]codexThread, error) {
	fingerprint, fingerprintErr := codexFingerprintOf(db)
	if fingerprintErr == nil {
		codexScansMu.Lock()
		seen, ok := codexScans[db]
		codexScansMu.Unlock()
		if ok && seen.fingerprint.equal(fingerprint) {
			return seen.threads, nil
		}
	}
	// Judged before the scan: a long scan must not make a write that landed
	// just before it look settled.
	settled := fingerprintErr == nil
	if settled {
		now := time.Now()
		for _, stamp := range fingerprint {
			// A modification time in the future has no elapsed time at all.
			if stamp != nil && (stamp.modified.After(now) || now.Sub(stamp.modified) < codexSettled) {
				settled = false
			}
		}
	}
	codexThreadScans.Add(1)
	conn, err := codexOpenRO(db)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.Query(`SELECT thread_id, MAX(MAX(created_at_ms, COALESCE(completed_at_ms, 0)))
         FROM thread_items GROUP BY thread_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	complete := true
	var threads []codexThread
	for rows.Next() {
		var id, token any
		if err := rows.Scan(&id, &token); err != nil {
			complete = false
			continue
		}
		// rusqlite reads a String and an i64 strictly: another storage class
		// is a conversion error for that row.
		text, textOK := id.(string)
		number, numberOK := token.(int64)
		if !textOK || !numberOK {
			complete = false
			continue
		}
		threads = append(threads, codexThread{id: text, token: number})
	}
	if err := rows.Err(); err != nil {
		complete = false
	}
	if settled && complete {
		codexScansMu.Lock()
		codexScans[db] = codexScan{fingerprint: fingerprint, threads: threads}
		codexScansMu.Unlock()
	}
	return threads, nil
}

// NativeID is the thread id after the key separator.
func (a *CodexHistory) NativeID(key string) (string, bool) {
	_, id, ok := strings.Cut(key, codexKeySep)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

func (a *CodexHistory) Name() string { return "codex" }

func (a *CodexHistory) Root() (string, bool) { return a.db() }

// ReconcileScope is only the keys of this database; the rollout adapters own
// the rest.
func (a *CodexHistory) ReconcileScope() (string, bool) {
	db, ok := a.db()
	if !ok {
		return "", false
	}
	return db + codexKeySep, true
}

func (a *CodexHistory) Discover() Discovered { return Discovered{} }

func (a *CodexHistory) Parse(path string) (*Session, error) {
	return nil, fmt.Errorf("%s is not a Codex rollout", path)
}

func (a *CodexHistory) Store() *Store {
	home, ok := a.codexHome()
	if !ok {
		return nil
	}
	db, ok := a.db()
	if !ok {
		return nil
	}
	if info, err := os.Stat(db); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	hadError := false
	onDisk := a.rolloutIDs(home, &hadError)
	threads, err := codexThreadTokens(db)
	if err != nil {
		hadError = true
	}
	var keys []StoreKey
	for _, thread := range threads {
		if !onDisk[codexASCIILower(thread.id)] {
			keys = append(keys, StoreKey{Key: db + codexKeySep + thread.id, Token: thread.token})
		}
	}
	return &Store{Keys: keys, Files: []string{db}, HadError: hadError}
}

// codexASCIILower is str::to_ascii_lowercase.
func codexASCIILower(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}

func (a *CodexHistory) ParseKey(key string) (*Session, error) {
	db, thread, ok := strings.Cut(key, codexKeySep)
	if !ok {
		return nil, errors.New("malformed Codex history key")
	}
	conn, err := codexOpenRO(db)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", db, err)
	}
	defer conn.Close()
	// LIMIT caps memory on a hostile db; a real thread is far below it.
	rows, err := conn.Query(`SELECT created_at_ms, item_json FROM thread_items
         WHERE thread_id = ?1 ORDER BY rollout_ordinal LIMIT 200000`, thread)
	if err != nil {
		return nil, err
	}
	type threadItem struct {
		ms  int64
		raw string
	}
	var items []threadItem
	for rows.Next() {
		var ms, raw any
		if err := rows.Scan(&ms, &raw); err != nil {
			continue
		}
		number, numberOK := ms.(int64)
		text, textOK := raw.(string)
		if numberOK && textOK {
			items = append(items, threadItem{ms: number, raw: text})
		}
	}
	// A row that fails to convert, or the end of a failed read, only drops
	// what follows, as Rust's `filter_map(Result::ok)` does.
	_ = rows.Close()

	var messages []Message
	var touched []string
	var firstCwd *string
	var started, ended *time.Time
	for _, item := range items {
		value, ok := jsParse(item.raw)
		if !ok {
			continue
		}
		ts, hasTS := codexTimestampMillis(item.ms)
		var tsPtr *time.Time
		if hasTS {
			tsPtr = &ts
			if started == nil {
				started = tsPtr
			}
			ended = tsPtr
		}
		if firstCwd == nil {
			if cwd, ok := jsNonblank(jsIndex(value, "cwd")); ok {
				firstCwd = &cwd
			}
		}
		messages = codexReadItem(value, tsPtr, messages, &touched)
	}

	var cwd *string
	subagent := false
	if home, ok := codexParent(db); ok {
		if state, ok := codexNewest(home, "state_"); ok {
			if registryCwd, registrySubagent, ok := codexThreadRegistry(state, thread); ok {
				cwd, subagent = registryCwd, registrySubagent
			}
		}
	}
	rawCwd := cwd
	if rawCwd == nil {
		rawCwd = firstCwd
	}
	return &Session{
		ID:                     ShortID(key),
		Tool:                   a.Name(),
		Path:                   key,
		Project:                codexDeref(rawCwd),
		Started:                started,
		Ended:                  ended,
		Title:                  titleFromMessages(messages),
		Subagent:               subagent,
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(append([]string(nil), touched...)),
	}, nil
}

// codexParent is Path::parent: the path without its last component, absent
// for a root.
func codexParent(path string) (string, bool) {
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		return "", false
	}
	i := strings.LastIndexByte(trimmed, '/')
	switch {
	case i < 0:
		return "", true
	case i == 0:
		return "/", true
	}
	return trimmed[:i], true
}

// codexTimestampMillis is `DateTime::from_timestamp_millis`: none for a time chrono
// cannot represent.
func codexTimestampMillis(ms int64) (time.Time, bool) {
	// chrono's NaiveDate spans the years -262143 to 262142.
	const limit = int64(8_210_298_412_800_000)
	if ms < -limit || ms >= limit {
		return time.Time{}, false
	}
	return time.UnixMilli(ms).UTC(), true
}

// codexThreadRegistry is a thread's cwd and whether it is a sub-agent's, from
// the registry. Read tolerantly: a missing or older registry only loses these
// two fields.
func codexThreadRegistry(state, thread string) (*string, bool, bool) {
	conn, err := codexOpenRO(state)
	if err != nil {
		return nil, false, false
	}
	defer conn.Close()
	var cwdValue, sourceValue any
	if err := conn.QueryRow("SELECT cwd, source FROM threads WHERE id = ?1", thread).Scan(&cwdValue, &sourceValue); err != nil {
		return nil, false, false
	}
	cwd, ok := codexNullableText(cwdValue)
	if !ok {
		return nil, false, false
	}
	source, ok := codexNullableText(sourceValue)
	if !ok {
		return nil, false, false
	}
	var bySource bool
	if source != nil {
		if parsed, ok := jsParse(*source); ok {
			_, bySource = jsGet(parsed, "subagent")
		}
	}
	var byThread *string
	var threadSource any
	if err := conn.QueryRow("SELECT thread_source FROM threads WHERE id = ?1", thread).Scan(&threadSource); err == nil {
		if text, ok := codexNullableText(threadSource); ok {
			byThread = text
		}
	}
	if cwd != nil && strings.TrimSpace(*cwd) == "" {
		cwd = nil
	}
	return cwd, bySource || (byThread != nil && *byThread == "subagent"), true
}

// codexNullableText is an `Option<String>` column: NULL or TEXT.
func codexNullableText(value any) (*string, bool) {
	switch v := value.(type) {
	case nil:
		return nil, true
	case string:
		return &v, true
	}
	return nil, false
}

func codexReadItem(item any, ts *time.Time, messages []Message, touched *[]string) []Message {
	id := codexStrPtr(jsIndex(item, "id"))
	// `declined` is a call refused at approval: it never ran.
	status, _ := jsStr(jsIndex(item, "status"))
	failed := status == "failed" || status == "declined"
	call := func(name string, args any, output *string, isError bool) {
		args = codexRedactJSONStrings(args)
		messages = append(messages, NewToolCallMessage(ts, ToolCall{ID: id, Name: name, Args: args}))
		if output != nil {
			messages = append(messages, NewToolResultMessage(ts, ToolResult{
				CallID:  id,
				Text:    boundedRedactedOutput(*output),
				IsError: isError,
			}))
		}
	}
	orNull := func(value any, present bool) any {
		if !present {
			return nil
		}
		return value
	}
	switch kind, _ := jsStr(jsIndex(item, "type")); kind {
	case "userMessage":
		content, _ := jsArray(jsIndex(item, "content"))
		for _, block := range content {
			if text, ok := jsStr(jsIndex(block, "text")); ok && !codexIsBoilerplate(text) {
				messages = codexPush(messages, RoleUser, text, ts)
			}
		}
	case "agentMessage":
		if text, ok := jsStr(jsIndex(item, "text")); ok {
			messages = codexPush(messages, RoleAssistant, text, ts)
		}
	case "commandExecution":
		output := jsStrOr(jsIndex(item, "aggregatedOutput"))
		command, present := jsGet(item, "command")
		call("exec_command", jsonvalue.Object{{Key: "cmd", Value: orNull(command, present)}}, &output, failed)
	case "fileChange":
		var patch strings.Builder
		patch.WriteString("*** Begin Patch\n")
		changes, _ := jsArray(jsIndex(item, "changes"))
		for _, change := range changes {
			path, ok := jsStr(jsIndex(change, "path"))
			if !ok {
				continue
			}
			if !failed {
				*touched = append(*touched, path)
			}
			header := "Update File"
			switch jsStrOr(jsPath(change, "kind", "type")) {
			case "add":
				header = "Add File"
			case "delete":
				header = "Delete File"
			}
			fmt.Fprintf(&patch, "*** %s: %s\n", header, path)
			if to, ok := jsStr(jsPath(change, "kind", "move_path")); ok {
				if !failed {
					*touched = append(*touched, to)
				}
				fmt.Fprintf(&patch, "*** Move to: %s\n", to)
			}
			if diff, ok := jsStr(jsIndex(change, "diff")); ok {
				patch.WriteString(diff)
				if !strings.HasSuffix(diff, "\n") {
					patch.WriteByte('\n')
				}
			}
		}
		patch.WriteString("*** End Patch")
		empty := ""
		call("apply_patch", jsonvalue.Object{{Key: "patch", Value: patch.String()}}, &empty, failed)
	case "mcpToolCall":
		message, hasError := jsStr(jsPath(item, "error", "message"))
		var text string
		if hasError {
			text = message
		} else if blocks, ok := jsArray(jsPath(item, "result", "content")); ok {
			var texts []string
			for _, block := range blocks {
				if blockText, ok := jsStr(jsIndex(block, "text")); ok {
					texts = append(texts, blockText)
				}
			}
			text = strings.Join(texts, "\n")
		}
		name, ok := jsStr(jsIndex(item, "tool"))
		if !ok {
			name = "?"
		}
		if server, ok := jsStr(jsIndex(item, "server")); ok {
			name = mjolnirQualifiedToolName(server, name)
		}
		var args any = jsonvalue.Object{}
		if value, ok := jsGet(item, "arguments"); ok {
			args = value
		}
		call(name, args, &text, failed || hasError)
	case "webSearch":
		query, present := jsGet(item, "query")
		call("web_search", jsonvalue.Object{{Key: "query", Value: orNull(query, present)}}, nil, false)
	default:
		// Reasoning, compaction, sub-agent bookkeeping and media views carry no
		// conversation text.
	}
	return messages
}
