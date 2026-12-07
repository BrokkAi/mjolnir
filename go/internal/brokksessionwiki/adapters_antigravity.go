// Port of brokk-sessionwiki 0.34.30 src/adapters/antigravity.rs.
//
// Antigravity IDE and agy CLI native JSONL histories.

package brokksessionwiki

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Antigravity reads Antigravity IDE or CLI conversations.
type Antigravity struct {
	AdapterDefaults
	home    *string
	variant string
	// summaries is shared by every copy of the adapter, as the Rust adapter
	// shares it through an Arc.
	summaries *antigravitySummaries
}

// antigravitySummaries is the native summaries the last Store call read, by
// conversation key. A key with no summary row maps to nil.
type antigravitySummaries struct {
	mu      sync.Mutex
	entries map[string]*antigravitySummary
}

// antigravitySummary is a conversation's row of conversation_summaries.db.
type antigravitySummary struct {
	title   string
	project string
	parent  string
	updated *time.Time
}

// AntigravityIDE is `Antigravity::ide()`: the IDE conversations at their
// stock location.
func AntigravityIDE() *Antigravity {
	return &Antigravity{variant: "antigravity", summaries: &antigravitySummaries{}}
}

// AntigravityCLI is `Antigravity::cli()`: the CLI conversations at their
// stock location.
func AntigravityCLI() *Antigravity {
	return &Antigravity{variant: "antigravity-cli", summaries: &antigravitySummaries{}}
}

// AntigravityInHome is `Antigravity::in_home`: the IDE conversations under the
// Gemini configuration directory (normally ~/.gemini), as passed to agy's
// --gemini-dir. This is not the OS user's home directory.
func AntigravityInHome(home string) *Antigravity {
	adapter := AntigravityIDE()
	adapter.home = &home
	return adapter
}

// AntigravityCLIInHome is the Antigravity CLI conversations under one home.
func AntigravityCLIInHome(home string) *Antigravity {
	adapter := AntigravityCLI()
	adapter.home = &home
	return adapter
}

var antigravityFiles = [...]string{
	".system_generated/logs/transcript_full.jsonl",
	".system_generated/logs/transcript.jsonl",
	"transcript_full.jsonl",
	"transcript.jsonl",
}

// antigravitySources is the transcript files of one conversation directory,
// full log first.
func antigravitySources(dir string) ([]string, error) {
	var out []string
	for _, name := range antigravityFiles {
		path := cdaJoin(dir, name)
		info, err := os.Stat(path)
		switch {
		case err == nil && info.Mode().IsRegular():
			canonicalPath, err := CanonicalizeAsRecorded(path)
			if err != nil {
				return nil, err
			}
			canonicalDir, err := CanonicalizeAsRecorded(dir)
			if err != nil {
				return nil, err
			}
			if !cdaStartsWith(canonicalPath, canonicalDir) {
				return nil, errors.New("transcript escapes its conversation directory")
			}
			out = append(out, path)
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			for node := path; !cdaSamePath(node, dir); {
				if linkInfo, err := os.Lstat(node); err == nil && linkInfo.Mode()&fs.ModeSymlink != 0 {
					return nil, fmt.Errorf("unreadable transcript symlink in %s", path)
				}
				parent, ok := cdaParent(node)
				if !ok {
					break
				}
				node = parent
			}
		default:
			return nil, fmt.Errorf("stat %s: %w", path, err)
		}
	}
	return out, nil
}

// antigravityPreferred is the transcript to read: full logs retain richer
// output, but can lag behind the compact log during a live conversation, so
// coverage comes before format, keeping the FILES order (full first) when both
// reach the same native step.
func antigravityPreferred(dir string) (string, error) {
	sources, err := antigravitySources(dir)
	if err != nil {
		return "", err
	}
	var best string
	var bestStep *uint64
	var bestModified time.Time
	found := false
	for _, path := range sources {
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		if info.Size() == 0 {
			continue
		}
		var lastStep *uint64
		err = ForEachLine(path, func(line string) {
			if v, ok := jsParse(line); ok {
				if step, ok := antigravityRecordID(v); ok {
					if lastStep == nil || step > *lastStep {
						lastStep = &step
					}
				}
			}
		})
		if err != nil {
			return "", err
		}
		modified := info.ModTime()
		newer := !found
		if found {
			if bestStep != nil && lastStep != nil {
				newer = *lastStep > *bestStep
			} else {
				newer = modified.After(bestModified)
			}
		}
		if newer {
			best, bestStep, bestModified, found = path, lastStep, modified, true
		}
	}
	if !found {
		return "", fmt.Errorf("no readable transcript in %s", dir)
	}
	return best, nil
}

// antigravityFingerprint is an FNV-1a hash that keeps the high bit of the
// positive range, as the Rust adapter's opaque change tokens do.
//
// The Rust adapter hashes with std's DefaultHasher (SipHash 1-3, over chrono's
// internal date layout for the summary row). Its tokens are only ever compared
// for equality with the value stored by the previous sync, so the Go build
// computes its own: an index last written by the Rust build re-parses each
// Antigravity conversation once, then both agree on what changed.
type antigravityFingerprint struct{ hash uint64 }

func newAntigravityFingerprint() *antigravityFingerprint {
	return &antigravityFingerprint{hash: 0xcbf29ce484222325}
}

func (f *antigravityFingerprint) bytes(data []byte) {
	for _, b := range data {
		f.hash = (f.hash ^ uint64(b)) * 0x100000001b3
	}
}

func (f *antigravityFingerprint) text(s string) {
	f.bytes([]byte(s))
	f.bytes([]byte{0xff})
}

func (f *antigravityFingerprint) number(n uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], n)
	f.bytes(buf[:])
}

func (f *antigravityFingerprint) token() int64 {
	return int64((f.hash & (1<<62 - 1)) | 1<<62)
}

func antigravityChangeToken(files []string) (int64, error) {
	fingerprint := newAntigravityFingerprint()
	for _, path := range files {
		if name, ok := fileNameOf(path); ok {
			fingerprint.text(name)
		} else {
			fingerprint.text("")
		}
		info, err := os.Stat(path)
		if err != nil {
			return 0, err
		}
		fingerprint.number(uint64(info.Size()))
		var nanos uint64
		if modified := info.ModTime(); !modified.Before(time.Unix(0, 0)) {
			nanos = uint64(modified.UnixNano())
		}
		fingerprint.number(nanos)
	}
	return fingerprint.token(), nil
}

// NativeID is the conversation directory's name, whether the key is the
// directory or one of its log files.
func (a *Antigravity) NativeID(key string) (string, bool) {
	dir := key
	extension, hasExtension := cdaExtension(key)
	parent, hasParent := cdaParent(key)
	if (hasExtension && extension == "jsonl") || (hasParent && cdaEndsWith(parent, ".system_generated/logs")) {
		var ok bool
		dir, ok = antigravityConversationDir(key)
		if !ok {
			return "", false
		}
	}
	return directoryName(dir)
}

// Name is the tool name of the sessions this adapter reads, for both the IDE
// and the CLI.
func (a *Antigravity) Name() string { return "antigravity" }

// Root is the `brain` directory of this variant.
func (a *Antigravity) Root() (string, bool) {
	var home string
	if a.home != nil {
		home = *a.home
	} else {
		user, ok := homeDir()
		if !ok {
			return "", false
		}
		home = cdaJoin(user, ".gemini")
	}
	root := cdaJoin(cdaJoin(home, a.variant), "brain")
	if canonical, err := CanonicalizeAsRecorded(root); err == nil {
		return canonical, true
	}
	return root, true
}

// ReconcileScope: each variant speaks only for the rows under its own root.
func (a *Antigravity) ReconcileScope() (string, bool) {
	root, ok := a.Root()
	if !ok {
		return rootScope(nil)
	}
	return rootScope(&root)
}

// Discover lists nothing: Antigravity is a shared store.
func (a *Antigravity) Discover() Discovered { return Discovered{} }

// Store lists the conversation directories that hold a transcript.
func (a *Antigravity) Store() *Store {
	root, ok := a.Root()
	if !ok {
		return nil
	}
	if _, err := os.Stat(root); err != nil {
		return nil
	}
	parent, ok := cdaParent(root)
	if !ok {
		return nil
	}
	var keys []StoreKey
	var files []string
	hadError := false
	summaries, err := antigravityReadSummaries(cdaJoin(parent, "conversation_summaries.db"), nil)
	if err != nil {
		// A transient metadata failure must not replace indexed titles,
		// workspaces or parent relationships with transcript fallbacks.
		return &Store{HadError: true}
	}
	cache := map[string]*antigravitySummary{}
	entries, err := os.ReadDir(root)
	if err != nil {
		hadError = true
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := cdaJoin(root, entry.Name())
		paths, err := antigravitySources(dir)
		var token int64
		if err == nil {
			token, err = antigravityChangeToken(paths)
		}
		switch {
		case err != nil:
			hadError = true
		case len(paths) > 0:
			var summary *antigravitySummary
			if name, ok := directoryName(dir); ok {
				summary = summaries[name]
			}
			fingerprint := newAntigravityFingerprint()
			fingerprint.number(uint64(token))
			if summary == nil {
				fingerprint.bytes([]byte{0})
			} else {
				fingerprint.bytes([]byte{1})
				fingerprint.text(summary.title)
				fingerprint.text(summary.project)
				fingerprint.text(summary.parent)
				if summary.updated == nil {
					fingerprint.bytes([]byte{0})
				} else {
					fingerprint.bytes([]byte{1})
					fingerprint.number(uint64(summary.updated.UnixNano()))
				}
			}
			cache[dir] = summary
			keys = append(keys, StoreKey{Key: dir, Token: fingerprint.token()})
			files = append(files, paths...)
		}
	}
	slices.SortFunc(keys, func(x, y StoreKey) int {
		if c := strings.Compare(x.Key, y.Key); c != 0 {
			return c
		}
		switch {
		case x.Token < y.Token:
			return -1
		case x.Token > y.Token:
			return 1
		}
		return 0
	})
	a.summaries.mu.Lock()
	a.summaries.entries = cache
	a.summaries.mu.Unlock()
	return &Store{Keys: keys, Files: files, HadError: hadError}
}

// ModifiedAt is the latest of the transcript, summary row and summary
// database modification times.
func (a *Antigravity) ModifiedAt(key string) (time.Time, bool) {
	sources, err := antigravitySources(key)
	if err != nil {
		return time.Time{}, false
	}
	var latest time.Time
	found := false
	consider := func(t time.Time) {
		if !found || t.After(latest) {
			latest, found = t, true
		}
	}
	for _, path := range sources {
		if info, err := os.Stat(path); err == nil {
			consider(info.ModTime().UTC())
		}
	}
	parent, ok := cdaParent(key)
	if !ok {
		return time.Time{}, false
	}
	grandparent, ok := cdaParent(parent)
	if !ok {
		return time.Time{}, false
	}
	if summary := a.summary(key); summary != nil && summary.updated != nil {
		consider(*summary.updated)
	}
	// Row timestamps need not advance on metadata edits or deletion. Database
	// freshness affects eligibility, never the per-row token.
	database := cdaJoin(grandparent, "conversation_summaries.db")
	var metadataTime time.Time
	metadataFound := false
	for _, path := range []string{database, database + "-wal"} {
		if info, err := os.Stat(path); err == nil && (!metadataFound || info.ModTime().After(metadataTime)) {
			metadataTime, metadataFound = info.ModTime().UTC(), true
		}
	}
	if metadataFound {
		consider(metadataTime)
	}
	return latest, found
}

// ParseKey reads the preferred transcript of one conversation directory.
func (a *Antigravity) ParseKey(key string) (*Session, error) {
	path, err := antigravityPreferred(key)
	if err != nil {
		return nil, err
	}
	session, err := antigravityParseTranscript(path, key)
	if err != nil {
		return nil, err
	}
	return a.withSummary(session, key), nil
}

// Parse reads a conversation directory or one of its log files.
func (a *Antigravity) Parse(path string) (*Session, error) {
	if cdaIsDir(path) {
		return a.ParseKey(path)
	}
	dir, ok := antigravityConversationDir(path)
	if !ok {
		return nil, errors.New("invalid Antigravity log path")
	}
	session, err := antigravityParseTranscript(path, dir)
	if err != nil {
		return nil, err
	}
	return a.withSummary(session, dir), nil
}

// antigravityConversationDir is the conversation directory of a log file.
func antigravityConversationDir(path string) (string, bool) {
	parent, ok := cdaParent(path)
	if !ok {
		return "", false
	}
	if cdaEndsWith(parent, ".system_generated/logs") {
		hidden, ok := cdaParent(parent)
		if !ok {
			return "", false
		}
		return cdaParent(hidden)
	}
	return parent, true
}

func (a *Antigravity) withSummary(session *Session, key string) *Session {
	summary := a.summary(key)
	if summary == nil {
		return session
	}
	if summary.project != "" {
		project := summary.project
		session.RawCwd = &project
		session.Project = project
	}
	if strings.TrimSpace(summary.title) != "" {
		session.Title = redactedTruncate(summary.title, 80)
	}
	session.Subagent = summary.parent != ""
	return session
}

func (a *Antigravity) summary(key string) *antigravitySummary {
	a.summaries.mu.Lock()
	cached, ok := a.summaries.entries[key]
	a.summaries.mu.Unlock()
	if ok {
		return cached
	}
	id, ok := directoryName(key)
	if !ok {
		return nil
	}
	parent, ok := cdaParent(key)
	if !ok {
		return nil
	}
	grandparent, ok := cdaParent(parent)
	if !ok {
		return nil
	}
	read, err := antigravityReadSummaries(cdaJoin(grandparent, "conversation_summaries.db"), &id)
	if err != nil {
		return nil
	}
	return read[id]
}

// antigravityColumnText is a text column of a summary row: NULL reads as the
// empty string and any other type is an error.
func antigravityColumnText(value any, required bool) (string, error) {
	switch value := value.(type) {
	case string:
		return value, nil
	case nil:
		if !required {
			return "", nil
		}
	}
	return "", errors.New("invalid column type in conversation_summaries")
}

// antigravityReadSummaries reads the summary database: every row, or the one
// conversation id. A missing database is no summaries.
func antigravityReadSummaries(db string, id *string) (map[string]*antigravitySummary, error) {
	info, err := os.Stat(db)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return nil, errors.New("summary database is not a file")
		}
	case errors.Is(err, fs.ErrNotExist):
		return map[string]*antigravitySummary{}, nil
	default:
		return nil, err
	}
	conn, err := store.OpenConnectionReadOnly(db)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	columns, err := conn.Query("PRAGMA table_info(conversation_summaries)")
	if err != nil {
		return nil, err
	}
	hasParent, hasUpdated := false, false
	for columns.Next() {
		var cid, name, kind, notNull, defaultValue, primaryKey any
		if err := columns.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			columns.Close()
			return nil, err
		}
		text, ok := name.(string)
		if !ok {
			columns.Close()
			return nil, errors.New("invalid column type in table_info")
		}
		hasParent = hasParent || text == "parent_conversation_id"
		hasUpdated = hasUpdated || text == "last_modified_time"
	}
	if err := errors.Join(columns.Err(), columns.Close()); err != nil {
		return nil, err
	}
	// The unary plus keeps SQLite from reporting the column's declared type,
	// so the driver hands back the stored text or integer instead of a
	// time.Time for a column declared DATETIME.
	updated := "NULL"
	if hasUpdated {
		updated = "+last_modified_time"
	}
	parent := "''"
	if hasParent {
		parent = "parent_conversation_id"
	}
	filter := "WHERE ?1 IS NULL"
	if id != nil {
		filter = "WHERE conversation_id=?1"
	}
	var argument any
	if id != nil {
		argument = *id
	}
	rows, err := conn.Query(fmt.Sprintf(
		"SELECT conversation_id,title,workspace_uris,%s,%s FROM conversation_summaries %s",
		parent, updated, filter), argument)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*antigravitySummary{}
	for rows.Next() {
		var idValue, titleValue, urisValue, parentValue, updatedValue any
		if err := rows.Scan(&idValue, &titleValue, &urisValue, &parentValue, &updatedValue); err != nil {
			return nil, err
		}
		rowID, err := antigravityColumnText(idValue, true)
		if err != nil {
			return nil, err
		}
		title, err := antigravityColumnText(titleValue, false)
		if err != nil {
			return nil, err
		}
		uris, err := antigravityColumnText(urisValue, false)
		if err != nil {
			return nil, err
		}
		parentID, err := antigravityColumnText(parentValue, false)
		if err != nil {
			return nil, err
		}
		var updatedTime *time.Time
		switch value := updatedValue.(type) {
		case string:
			updatedTime = antigravityParseUpdated(value)
		case int64:
			updatedTime = antigravityEpochTime(value)
		}
		var project string
		if array, ok := jsParseStrings(uris); ok {
			for _, uri := range array {
				if path, ok := antigravityFileURI(uri); ok {
					project = path
					break
				}
			}
		}
		out[rowID] = &antigravitySummary{title: title, project: project, parent: parentID, updated: updatedTime}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// jsParseStrings is `serde_json::from_str::<Vec<String>>(text).ok()`.
func jsParseStrings(text string) ([]string, bool) {
	value, ok := jsParse(text)
	if !ok {
		return nil, false
	}
	array, ok := jsArray(value)
	if !ok {
		return nil, false
	}
	out := make([]string, len(array))
	for i, element := range array {
		text, ok := jsStr(element)
		if !ok {
			return nil, false
		}
		out[i] = text
	}
	return out, true
}

// antigravityEpochTime is an integer timestamp in seconds, or milliseconds
// when it is too large to be seconds.
func antigravityEpochTime(n int64) *time.Time {
	abs := uint64(n)
	if n < 0 {
		abs = -uint64(n)
	}
	if abs > 100_000_000_000 {
		// chrono's representable range, in milliseconds.
		if n < -8_334_569_779_200_000 || n > 8_210_266_876_799_999 {
			return nil
		}
		t := time.UnixMilli(n).UTC()
		return &t
	}
	t := time.Unix(n, 0).UTC()
	return &t
}

// antigravityParseUpdated is a text timestamp as RFC 3339 with the first space
// read as the `T`, or as `%Y-%m-%d %H:%M:%S%.f %:z`.
func antigravityParseUpdated(text string) *time.Time {
	if ts, ok := parseTS(strings.Replace(text, " ", "T", 1)); ok {
		return &ts
	}
	if ts, ok := antigravityParseSpaced(text); ok {
		return &ts
	}
	return nil
}

// antigravityParseSpaced is chrono's `DateTime::parse_from_str(s,
// "%Y-%m-%d %H:%M:%S%.f %:z")`.
func antigravityParseSpaced(s string) (time.Time, bool) {
	pos := 0
	number := func(minDigits, maxDigits int) (int, bool) {
		start := pos
		value := 0
		for pos < len(s) && pos-start < maxDigits && s[pos] >= '0' && s[pos] <= '9' {
			value = value*10 + int(s[pos]-'0')
			pos++
		}
		return value, pos-start >= minDigits
	}
	literal := func(c byte) bool {
		if pos < len(s) && s[pos] == c {
			pos++
			return true
		}
		return false
	}
	skipSpace := func() {
		for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\n' || s[pos] == '\r') {
			pos++
		}
	}
	year, ok := number(4, 4)
	if !ok || !literal('-') {
		return time.Time{}, false
	}
	month, ok := number(1, 2)
	if !ok || !literal('-') {
		return time.Time{}, false
	}
	day, ok := number(1, 2)
	if !ok {
		return time.Time{}, false
	}
	skipSpace()
	hour, ok := number(1, 2)
	if !ok || !literal(':') {
		return time.Time{}, false
	}
	minute, ok := number(1, 2)
	if !ok || !literal(':') {
		return time.Time{}, false
	}
	second, ok := number(1, 2)
	if !ok {
		return time.Time{}, false
	}
	nanosecond := 0
	if literal('.') {
		start := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		fraction := s[start:min(pos, start+9)]
		for i := 0; i < 9; i++ {
			nanosecond *= 10
			if i < len(fraction) {
				nanosecond += int(fraction[i] - '0')
			}
		}
	}
	skipSpace()
	if pos >= len(s) || (s[pos] != '+' && s[pos] != '-') {
		return time.Time{}, false
	}
	negative := s[pos] == '-'
	pos++
	hours, ok := number(2, 2)
	if !ok {
		return time.Time{}, false
	}
	for pos < len(s) && (s[pos] == ':' || s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	minutes, ok := number(2, 2)
	if !ok || minutes >= 60 || pos != len(s) {
		return time.Time{}, false
	}
	offset := hours*3600 + minutes*60
	if offset >= 86400 {
		return time.Time{}, false
	}
	if negative {
		offset = -offset
	}
	if month < 1 || month > 12 || day < 1 || hour > 23 || minute > 59 || second > 60 {
		return time.Time{}, false
	}
	if time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC).Day() != day {
		return time.Time{}, false
	}
	moment := time.Date(year, time.Month(month), day, hour, minute, second, nanosecond, time.UTC)
	return moment.Add(-time.Duration(offset) * time.Second).UTC(), true
}

// antigravityFileURI is the local path a `file://` URI names, percent-decoded; a Windows
// drive path loses its leading slash.
func antigravityFileURI(uri string) (string, bool) {
	path, ok := strings.CutPrefix(uri, "file://")
	if !ok {
		return "", false
	}
	path = strings.TrimPrefix(path, "localhost")
	if !strings.HasPrefix(path, "/") {
		return "", false
	}
	var decoded []byte
	for i := 0; i < len(path); {
		if path[i] == '%' && i+2 < len(path) {
			high, highOK := antigravityHexDigit(path[i+1])
			low, lowOK := antigravityHexDigit(path[i+2])
			if highOK && lowOK {
				decoded = append(decoded, high*16+low)
				i += 3
				continue
			}
		}
		decoded = append(decoded, path[i])
		i++
	}
	if !utf8.Valid(decoded) {
		return "", false
	}
	if len(decoded) > 2 && decoded[2] == ':' {
		return string(decoded[1:]), true
	}
	return string(decoded), true
}

func antigravityHexDigit(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	}
	return 0, false
}

func antigravityWorkspaceCwd(v any) (string, bool) {
	var candidates []string
	for _, field := range []string{"workspaceUri", "workspace_uri", "cwd", "workspace"} {
		if text, ok := jsNonblank(jsIndex(v, field)); ok {
			candidates = append(candidates, text)
		}
	}
	for _, path := range [][]string{
		{"workspace", "uri"},
		{"workspace", "cwd"},
		{"metadata", "cwd"},
		{"metadata", "workspaceUri"},
	} {
		if text, ok := jsNonblank(jsPath(v, path...)); ok {
			candidates = append(candidates, text)
		}
	}
	for _, candidate := range candidates {
		if strings.HasPrefix(candidate, "file://") {
			if path, ok := antigravityFileURI(candidate); ok {
				return path, true
			}
		} else {
			return candidate, true
		}
	}
	return "", false
}

func antigravityStamp(v any) *time.Time {
	text, ok := jsStr(jsIndex(v, "created_at"))
	if !ok {
		return nil
	}
	ts, ok := parseTS(text)
	if !ok {
		return nil
	}
	return &ts
}

func antigravityKind(v any) string {
	kind, _ := jsStr(jsIndex(v, "type"))
	return kind
}

func antigravityRecordID(v any) (uint64, bool) {
	return jsU64(jsIndex(v, "step_index"))
}

func antigravityArgs(tc any) any {
	value, ok := jsGet(tc, "args")
	if !ok {
		value, ok = jsGet(tc, "arguments")
	}
	if !ok {
		return jsonvalue.Object{}
	}
	if text, isString := value.(string); isString {
		if parsed, ok := jsParse(text); ok {
			return parsed
		}
	}
	return value
}

// antigravityUserText is the request inside `<USER_REQUEST>` tags, or the
// whole text, trimmed.
func antigravityUserText(s string) string {
	if _, rest, ok := strings.Cut(s, "<USER_REQUEST>"); ok {
		if before, _, ok := strings.Cut(rest, "</USER_REQUEST>"); ok {
			return strings.TrimSpace(before)
		}
	}
	return strings.TrimSpace(s)
}

type antigravityPending struct {
	id   string
	edit *string
}

func antigravityParseTranscript(path, key string) (*Session, error) {
	lines, windowed, err := SessionLinesKeeping(path, func(line string) bool {
		v, ok := jsParse(line)
		if !ok {
			return false
		}
		kind := antigravityKind(v)
		return kind == "USER_INPUT" || kind == "PLANNER_RESPONSE"
	})
	if err != nil {
		return nil, err
	}
	var retained []any
	for _, line := range lines {
		if v, ok := jsParse(line); ok {
			retained = append(retained, v)
		}
	}
	wanted := map[uint64]bool{}
	for _, v := range retained {
		if antigravityKind(v) == "GENERIC" {
			if step, ok := antigravityRecordID(v); ok {
				wanted[step] = true
			}
		}
	}
	links := map[uint64]string{}
	var pending []antigravityPending
	var started, ended *time.Time
	var rawCwd, toolCwd *string
	var rawPaths []string
	// Stream the complete source for provenance, including middle tool steps
	// outside a conversation window. Pending input is reduced to bounded
	// edits.
	err = ForEachLine(path, func(line string) {
		v, ok := jsParse(line)
		if !ok {
			return
		}
		ts := antigravityStamp(v)
		if ts != nil {
			if started == nil || ts.Before(*started) {
				started = ts
			}
			if ended == nil || ts.After(*ended) {
				ended = ts
			}
		}
		if cwd, ok := antigravityWorkspaceCwd(v); ok {
			rawCwd = &cwd
		}
		switch antigravityKind(v) {
		case "USER_INPUT":
			pending = pending[:0]
		case "PLANNER_RESPONSE":
			calls, _ := jsArray(jsIndex(v, "tool_calls"))
			for i, tc := range calls {
				input := antigravityArgs(tc)
				if toolCwd == nil {
					member, ok := jsGet(input, "Cwd")
					if !ok {
						member, _ = jsGet(input, "cwd")
					}
					if text, ok := jsStr(member); ok {
						toolCwd = &text
					}
				}
				if len(pending) == 4096 {
					pending = pending[1:]
				}
				step, _ := antigravityRecordID(v)
				name, ok := jsStr(jsIndex(tc, "name"))
				if !ok {
					name = "?"
				}
				entry := antigravityPending{id: fmt.Sprintf("%d:%d", step, i)}
				if edited, ok := antigravityEdit(name, input); ok {
					entry.edit = &edited
				}
				pending = append(pending, entry)
			}
		case "GENERIC":
			if len(pending) > 0 {
				call := pending[0]
				pending = pending[1:]
				status, _ := jsStr(jsIndex(v, "status"))
				isError, _ := jsBool(jsIndex(v, "is_error"))
				if status == "DONE" && !isError && call.edit != nil {
					rawPaths = append(rawPaths, *call.edit)
				}
				if step, ok := antigravityRecordID(v); ok && wanted[step] {
					links[step] = call.id
				}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	var messages []Message
	for _, v := range retained {
		ts := antigravityStamp(v)
		content, _ := jsStr(jsIndex(v, "content"))
		switch kind := antigravityKind(v); kind {
		case "USER_INPUT", "PLANNER_RESPONSE":
			var text string
			role := RoleAssistant
			if kind == "USER_INPUT" {
				text = antigravityUserText(content)
				role = RoleUser
			} else {
				text = strings.TrimSpace(content)
			}
			if text != "" {
				messages = append(messages, Message{Role: role, Text: Redact(text), Ts: ts})
			}
			step, _ := antigravityRecordID(v)
			calls, _ := jsArray(jsIndex(v, "tool_calls"))
			for i, tc := range calls {
				name, ok := jsStr(jsIndex(tc, "name"))
				if !ok {
					name = "?"
				}
				id := fmt.Sprintf("%d:%d", step, i)
				messages = append(messages, NewToolCallMessage(ts, ToolCall{
					ID:   &id,
					Name: name,
					Args: claudeRedactStrings(antigravityArgs(tc)),
				}))
			}
		case "GENERIC":
			var callID *string
			if step, ok := antigravityRecordID(v); ok {
				if id, ok := links[step]; ok {
					callID = &id
				}
			}
			// A window may have dropped the corresponding call. Do not pair
			// its output with an unrelated retained tool invocation.
			if windowed && callID == nil {
				continue
			}
			status, _ := jsStr(jsIndex(v, "status"))
			flagged, _ := jsBool(jsIndex(v, "is_error"))
			messages = append(messages, NewToolResultMessage(ts, ToolResult{
				CallID:  callID,
				Text:    boundedRedactedOutput(content),
				IsError: status == "ERROR" || status == "FAILED" || flagged,
			}))
		}
	}
	project := "antigravity"
	switch {
	case rawCwd != nil:
		project = *rawCwd
	case toolCwd != nil:
		project = *toolCwd
	}
	return &Session{
		ID:                     ShortID(key),
		Tool:                   "antigravity",
		Path:                   key,
		Project:                project,
		Started:                started,
		Ended:                  ended,
		Title:                  titleFromMessages(messages),
		Messages:               messages,
		RawCwd:                 rawCwd,
		OperationalEditedPaths: dedupRawPaths(rawPaths),
	}, nil
}

func antigravityEdit(name string, input any) (string, bool) {
	switch name {
	case "write_file", "write_to_file", "edit_file", "replace_file_content", "multi_replace_file_content":
	default:
		return "", false
	}
	for _, key := range []string{"Path", "path", "file_path", "TargetFile"} {
		if path, ok := jsStr(jsIndex(input, key)); ok {
			return path, true
		}
	}
	return "", false
}
