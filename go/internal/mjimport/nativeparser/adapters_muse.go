// Port of brokk-sessionwiki 0.34.30 src/adapters/muse.rs.
//
// Muse's native event log, including conversation held in retained frames.
// Active logs are useful to search: malformed records and unfinished tails
// are skipped without requiring an importable, completed turn.
// Format: Muse v1 session envelopes and retained frames; runtime.session
// payloads v1/v2, user-intent/metadata/name payloads v1.
//
// serde_json::Value objects keep their wire order here (jsonvalue.Object), as
// they do in Mjolnir's build, where another dependency turns on serde_json's
// preserve_order; the standalone crate sorts keys.

package nativeparser

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// Muse is an adapter for native Muse data or one isolated Muse configuration
// home.
type Muse struct {
	sessionsRoot    *string
	configuredPaths bool
}

// MuseDefault is `Muse::default()`: the native sessions directory.
func MuseDefault() *Muse {
	_, data := nativeDirectories()
	var root *string
	if data != nil {
		joined := rustJoinPath(*data, "muse/sessions")
		root = &joined
	}
	return &Muse{sessionsRoot: root}
}

// keyRoot is the sessions root as keys spell it: absolute, and canonical
// unless the adapter keeps configured paths.
func (a *Muse) keyRoot() (string, bool) {
	if a.sessionsRoot == nil {
		return "", false
	}
	root := *a.sessionsRoot
	if !filepath.IsAbs(root) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false
		}
		root = rustJoinPath(cwd, root)
	}
	if a.configuredPaths {
		return root, true
	}
	if canonical, err := CanonicalizeAsRecorded(root); err == nil {
		return canonical, true
	}
	return root, true
}

// MuseInHome is `Muse::in_home`. `home` is Muse's configuration directory,
// not its data directory. The native configuration uses XDG data storage;
// private profiles keep their data under `<home>/.data/muse/sessions`.
func MuseInHome(home string) *Muse {
	config, data := nativeDirectories()
	return &Muse{sessionsRoot: sessionsRootAt(home, config, data)}
}

// MuseInSessionsRoot is `Muse::in_sessions_root`: an explicit native sessions
// directory.
func MuseInSessionsRoot(root string) *Muse {
	return &Muse{sessionsRoot: &root}
}

// KeepConfiguredPaths retains configured path spelling in persistent keys and
// scopes when replacing a reader that kept symlinked profile paths. The
// default preserves canonical keys already written by SessionWiki. Scanning
// uses a real root with either policy; parsing preserves existing keys.
func (a *Muse) KeepConfiguredPaths() *Muse {
	kept := *a
	kept.configuredPaths = true
	return &kept
}

func nativeDirectories() (config, data *string) {
	var home *string
	if dir, ok := homeDir(); ok {
		home = &dir
	}
	if value, ok := os.LookupEnv("XDG_CONFIG_HOME"); ok {
		config = &value
	}
	if value, ok := os.LookupEnv("XDG_DATA_HOME"); ok {
		data = &value
	}
	return nativeDirectoriesAt(home, config, data)
}

// nativeDirectoriesAt: Muse uses XDG directories on every platform, including
// macOS and Windows. Relative/empty XDG values are invalid and use the
// home-relative defaults.
func nativeDirectoriesAt(home, config, data *string) (*string, *string) {
	resolve := func(override *string, fallback string) *string {
		if override != nil && filepath.IsAbs(*override) {
			resolved := *override
			return &resolved
		}
		if home != nil {
			joined := rustJoinPath(*home, fallback)
			return &joined
		}
		return nil
	}
	return resolve(config, ".config"), resolve(data, ".local/share")
}

func sessionsRootAt(home string, config, data *string) *string {
	if config != nil && rustPathsEqual(home, rustJoinPath(*config, "muse")) {
		if data == nil {
			return nil
		}
		joined := rustJoinPath(*data, "muse/sessions")
		return &joined
	}
	joined := rustJoinPath(home, ".data/muse/sessions")
	return &joined
}

func (a *Muse) NativeID(key string) (string, bool) {
	id, ok, _ := a.NativeIDDefinitive(key)
	return id, ok
}
func (a *Muse) NativeIDDefinitive(key string) (string, bool, bool) {
	parentPath, ok := rustParentPath(key)
	if !ok {
		return "", false, true
	}
	parent, parentOK := directoryName(parentPath)
	info, err := os.Lstat(key)
	if err != nil || !info.Mode().IsRegular() {
		return parent, parentOK, false
	}
	id, found, err := firstStream(key)
	if found {
		return id, true, true
	}
	return parent, parentOK, err == nil
}

func (a *Muse) Name() string { return "muse" }

func (a *Muse) Root() (string, bool) {
	root, ok := a.keyRoot()
	if !ok {
		return "", false
	}
	if canonical, err := CanonicalizeAsRecorded(root); err == nil {
		return canonical, true
	}
	return root, true
}

func (a *Muse) ReconcileScope() (string, bool) {
	// Keys retain the configured profile's spelling, including aliases.
	// Scanning uses a canonical root, but reconciliation must match keys.
	root, ok := a.keyRoot()
	if !ok {
		return "", false
	}
	return rootScope(&root)
}

func (a *Muse) PathKeyDepth() (int, bool) { return 5, true }

func (a *Muse) Discover() Discovered {
	root, ok := a.Root()
	if !ok {
		return Discovered{}
	}
	keyRoot, ok := a.keyRoot()
	if !ok {
		return Discovered{}
	}
	info, err := os.Lstat(root)
	switch {
	case err != nil && errors.Is(err, fs.ErrNotExist):
		return Discovered{}
	case err == nil && !info.IsDir():
		return Discovered{HadError: true}
	}
	hadError := false
	var files []string
	if err != nil {
		// walkdir reports the root it cannot stat as an error item.
		return Discovered{HadError: true}
	}
	// Exactly YYYY/MM/DD/<id>/session.jsonl. Never descend into subagent
	// directories, or follow a symlink out of this home's canonical root.
	var walk func(directory string, relative []string)
	walk = func(directory string, relative []string) {
		depth := len(relative) + 1
		entries, err := os.ReadDir(directory)
		if err != nil {
			hadError = true
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			if depth == 5 {
				if entry.Type().IsRegular() && name == "session.jsonl" {
					files = append(files, rustJoinPath(keyRoot, strings.Join(append(slices.Clone(relative), name), string(os.PathSeparator))))
				}
				continue
			}
			if !entry.IsDir() || !validMuseDirectory(name, depth, relative) {
				continue
			}
			walk(filepath.Join(directory, name), append(slices.Clone(relative), name))
		}
	}
	walk(root, nil)
	slices.SortFunc(files, rustComparePaths)
	return Discovered{Files: files, HadError: hadError}
}

func (a *Muse) Store() *Store {
	discovered := a.Discover()
	hadError := discovered.HadError
	keys := make([]StoreKey, 0, len(discovered.Files))
	for _, file := range discovered.Files {
		info, err := os.Stat(file)
		if err != nil {
			hadError = true
			continue
		}
		// Keys match Mj's former adapter; tokens use milliseconds as required
		// by Store's scan reporting, catching subsecond updates.
		token := info.ModTime().UnixMilli()
		if token < 0 {
			// `duration_since(UNIX_EPOCH)` fails before the epoch.
			token = 0
		}
		keys = append(keys, StoreKey{Key: file, Token: token})
	}
	return &Store{Keys: keys, Files: discovered.Files, HadError: hadError}
}

func (a *Muse) ParseKey(key string) (*Session, error) {
	if key == "" {
		return nil, errors.New("no Muse session path in key")
	}
	return a.Parse(key)
}

func (a *Muse) ModifiedAt(key string) (time.Time, bool) {
	info, err := os.Stat(key)
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime().UTC(), true
}

func (a *Muse) Parse(path string) (*Session, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Muse session is not a regular file")
	}
	lines, windowed, err := SessionLines(path)
	if err != nil {
		return nil, err
	}
	// A retained permission frame may precede the first ordinary record.
	// Determine the outer stream first to exclude unrelated child streams.
	var stream *string
	if windowed {
		id, ok, err := firstStream(path)
		if err != nil {
			return nil, err
		}
		if ok {
			stream = &id
		}
	} else {
		for _, line := range lines {
			if value, ok := jsParse(line); ok {
				if id, ok := museStreamID(value); ok {
					stream = &id
					break
				}
			}
		}
	}
	projection := newMuseProjection(false)
	for _, line := range lines {
		projection.line(line, stream)
	}
	if windowed {
		// Read the whole log one line at a time for provenance. This pass
		// keeps only edited paths and tool deduplication ids: conversation
		// and structured tool messages remain confined to the window.
		provenance := newMuseProjection(true)
		if err := ForEachLine(path, func(line string) { provenance.line(line, stream) }); err != nil {
			return nil, err
		}
		projection.incomplete = projection.incomplete || provenance.incomplete
		projection.cwd = provenance.cwd
		projection.rawPaths = provenance.rawPaths
	}
	title := ""
	if projection.title != nil {
		title = *projection.title
	} else {
		title = titleFromMessages(projection.messages)
	}
	project := ""
	if projection.cwd != nil {
		project = *projection.cwd
	}
	return &Session{
		Incomplete:             projection.incomplete,
		ID:                     ShortID(path),
		Tool:                   "muse",
		Path:                   path,
		Project:                project,
		Started:                projection.started,
		Ended:                  projection.ended,
		Title:                  title,
		Subagent:               false,
		Messages:               projection.messages,
		RawCwd:                 projection.cwd,
		OperationalEditedPaths: dedupRawPaths(projection.rawPaths),
		CompactedPrefix:        false,
	}, nil
}

// validMuseDirectory is the shape of the directory at depth below the root:
// year, month, day, then a session id.
func validMuseDirectory(name string, depth int, relative []string) bool {
	if depth == 4 {
		if name == "" || len(name) > 64 || name == "." || name == ".." {
			return false
		}
		for i := 0; i < len(name); i++ {
			c := name[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
		return true
	}
	width := 2
	if depth == 1 {
		width = 4
	}
	if len(name) != width {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	switch depth {
	case 2:
		month := int(name[0]-'0')*10 + int(name[1]-'0')
		return month >= 1 && month <= 12
	case 3:
		// NaiveDate::parse_from_str(year-month-day, "%Y-%m-%d").
		parsed, err := time.Parse("2006-01-02", relative[0]+"-"+relative[1]+"-"+name)
		return err == nil && parsed.Format("2006-01-02") == relative[0]+"-"+relative[1]+"-"+name
	}
	return true
}

func museStreamID(value any) (string, bool) {
	if _, retained := jsGet(value, "retained_frame"); retained || !museSupportedRecord(value) {
		return "", false
	}
	return jsNonblank(jsPath(value, "stream", "id"))
}

func firstStream(path string) (string, bool, error) {
	reader, err := LineReader(path)
	if err != nil {
		return "", false, err
	}
	defer reader.Close() //nolint:errcheck // read-only handle
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if value, ok := jsParseBytes(line); ok {
				if id, ok := museStreamID(value); ok {
					return id, true, nil
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return "", false, nil
			}
			return "", false, err
		}
	}
}

func museSupportedRecord(value any) bool {
	if version, ok := jsI64(jsIndex(value, "schema_version")); !ok || version != 1 {
		return false
	}
	if kind, ok := jsStr(jsPath(value, "stream", "kind")); !ok || kind != "session" {
		return false
	}
	if _, ok := jsStr(jsPath(value, "stream", "id")); !ok {
		return false
	}
	if _, ok := jsObject(jsIndex(value, "payload")); !ok {
		return false
	}
	payloadType, _ := jsStr(jsIndex(value, "payload_type"))
	schema := jsIndex(value, "payload_schema_version")
	switch payloadType {
	case "runtime.session":
		version, ok := jsU64(schema)
		return ok && (version == 1 || version == 2)
	case "runtime.session.metadata", "runtime.user_intent.accepted",
		"runtime.user_intent.materialized", "session.name.changed":
		version, ok := jsI64(schema)
		return ok && version == 1
	}
	return false
}

type museFrameBudget struct {
	bytes   int
	records int
}

// museFlatten only decodes the designated frame child fields, never JSON
// inside prompts or tool output. Depth and aggregate decoded bytes bound
// nested encodings.
func museFlatten(value any, retained bool, depth int, budget *museFrameBudget, emit func(record any, retained bool)) {
	if depth > 8 || budget.records == 0 {
		return
	}
	budget.records--
	if _, frame := jsGet(value, "retained_frame"); !frame {
		emit(value, retained)
		return
	}
	if version, ok := jsI64(jsIndex(value, "frame_schema_version")); !ok || version != 1 {
		return
	}
	children, ok := jsGet(value, "children")
	if !ok {
		children, ok = jsGet(value, "children_json")
	}
	if ok {
		museFrameChildren(children, depth+1, budget, emit)
	}
}

func museDecodeFrameJSON(text string, budget *museFrameBudget) (any, bool) {
	if len(text) > budget.bytes {
		return nil, false
	}
	budget.bytes -= len(text)
	return jsParse(text)
}

func museFrameChildren(children any, depth int, budget *museFrameBudget, emit func(record any, retained bool)) {
	if depth > 8 || budget.records == 0 {
		return
	}
	if text, ok := jsStr(children); ok {
		if decoded, ok := museDecodeFrameJSON(text, budget); ok {
			museFrameChildren(decoded, depth+1, budget, emit)
		}
		return
	}
	array, ok := jsArray(children)
	if !ok {
		return
	}
	for _, child := range array {
		if budget.records == 0 {
			break
		}
		text, ok := jsStr(jsIndex(child, "record_json"))
		if !ok {
			text, ok = jsStr(child)
		}
		if ok {
			if record, ok := museDecodeFrameJSON(text, budget); ok {
				museFlatten(record, true, depth+1, budget, emit)
			}
		} else {
			museFlatten(child, true, depth+1, budget, emit)
		}
	}
}

type museProjection struct {
	recordScan
	provenanceOnly bool
	cwd            *string
	title          *string
	started        *time.Time
	ended          *time.Time
	messages       []Message
	rawPaths       []string
	records        map[string]bool
	intents        map[string]bool
	assistants     map[string]bool
	calls          map[string]bool
	results        map[string]bool
}

func newMuseProjection(provenanceOnly bool) *museProjection {
	return &museProjection{
		provenanceOnly: provenanceOnly,
		records:        map[string]bool{},
		intents:        map[string]bool{},
		assistants:     map[string]bool{},
		calls:          map[string]bool{},
		results:        map[string]bool{},
	}
}

func (p *museProjection) line(line string, stream *string) {
	value, ok := p.readRecord(line)
	if !ok {
		return
	}
	budget := &museFrameBudget{bytes: 16 * 1024 * 1024, records: 10_000}
	museFlatten(value, false, 0, budget, func(record any, retained bool) {
		if !museSupportedRecord(record) {
			return
		}
		if stream != nil {
			if id, ok := jsStr(jsPath(record, "stream", "id")); !ok || id != *stream {
				return
			}
		}
		p.record(record, retained)
	})
}

// museFromMicros is DateTime::from_timestamp_micros: absent outside chrono's
// range of years -262143 to 262142.
func museFromMicros(micros int64) (time.Time, bool) {
	const minMicros, maxMicros = -8334601315200000000, 8210266876799999999
	if micros < minMicros || micros > maxMicros {
		return time.Time{}, false
	}
	return time.UnixMicro(micros).UTC(), true
}

func (p *museProjection) record(value any, retained bool) {
	payload := jsIndex(value, "payload")
	event := jsIndex(payload, "event")
	kind := jsStrOr(jsIndex(event, "kind"))
	payloadType := jsStrOr(jsIndex(value, "payload_type"))
	runtime := payloadType == "runtime.session"
	metadata := payloadType == "runtime.session.metadata" && !retained
	committed := runtime && jsStrOr(jsIndex(payload, "kind")) == "run" && kind == "assistant_tool_calls_committed"
	alternate := kind != "assistant_tool_calls_committed" && strings.Contains(kind, "tool_call")
	if p.provenanceOnly && !(metadata || committed || alternate) {
		return
	}
	if !museFirstID(p.records, museGetOpt(value, "id")) {
		return
	}
	var ts *time.Time
	if micros, ok := jsI64(jsIndex(value, "recorded_at")); ok {
		if parsed, ok := museFromMicros(micros); ok {
			ts = &parsed
		}
	}
	if ts != nil {
		if p.started == nil || ts.Before(*p.started) {
			started := *ts
			p.started = &started
		}
		if p.ended == nil || ts.After(*p.ended) {
			ended := *ts
			p.ended = &ended
		}
	}
	if metadata {
		if cwd, ok := jsNonblank(jsPath(payload, "record", "workspace_root")); ok {
			p.cwd = &cwd
		}
	}
	if committed {
		calls, _ := jsArray(jsIndex(event, "tool_calls"))
		for _, call := range calls {
			museCollectCallPaths(call, &p.rawPaths)
		}
	} else if alternate {
		museCollectCallPaths(event, &p.rawPaths)
	}
	switch payloadType {
	case "session.name.changed":
		if !retained {
			if title, ok := jsStr(jsIndex(payload, "new_name")); ok && strings.TrimSpace(title) != "" {
				truncated := redactedTruncate(title, 80)
				p.title = &truncated
			}
		}
	case "runtime.user_intent.accepted":
		if text, ok := museIntentText(payload); ok {
			key := ""
			if id, ok := jsStr(jsIndex(payload, "intent_id")); ok && id != "" {
				key = id
			} else {
				sequence, err := jsonvalue.Marshal(jsIndex(value, "sequence"))
				if err != nil {
					sequence = []byte("null")
				}
				key = fmt.Sprintf("%s:%s", sequence, text)
			}
			if !p.intents[key] {
				p.intents[key] = true
				p.message(RoleUser, text, ts)
			}
		}
	case "runtime.session":
		if jsStrOr(jsIndex(payload, "kind")) != "run" {
			return
		}
		event := jsIndex(payload, "event")
		switch jsStrOr(jsIndex(event, "kind")) {
		case "assistant_message_committed":
			if text, ok := jsStr(jsIndex(event, "text")); ok && strings.TrimSpace(text) != "" {
				if museFirstID(p.assistants, museGetOpt(event, "message_id")) {
					p.message(RoleAssistant, text, ts)
				}
			}
		case "assistant_tool_calls_committed":
			calls, _ := jsArray(jsIndex(event, "tool_calls"))
			for _, call := range calls {
				p.call(call, ts)
			}
		case "tool_result_batch_committed":
			results, _ := jsArray(jsIndex(event, "results"))
			for _, result := range results {
				p.result(result, ts)
			}
		}
	}
}

// museGetOpt is Value::get as an optional value: absent members are nil,
// present ones (even null) are boxed.
func museGetOpt(v any, key string) *any {
	member, ok := jsGet(v, key)
	if !ok {
		return nil
	}
	return &member
}

func (p *museProjection) message(role Role, text string, ts *time.Time) {
	p.messages = append(p.messages, Message{Role: role, Text: Redact(text), Ts: ts})
}

func (p *museProjection) call(call any, ts *time.Time) {
	name, ok := jsStr(jsIndex(call, "name"))
	if !ok || name == "" {
		return
	}
	id := museGetOpt(call, "call_id")
	if id == nil {
		id = museGetOpt(call, "id")
	}
	if !museFirstID(p.calls, id) {
		return
	}
	args := jsIndex(call, "args")
	if text, ok := jsStr(args); ok {
		if decoded, ok := jsParse(text); ok {
			args = decoded
		} else {
			args = text
		}
	}
	args = museRedactJSONStrings(args)
	if p.provenanceOnly {
		return
	}
	var callID *string
	if id != nil {
		if text, ok := jsStr(*id); ok {
			redacted := Redact(text)
			callID = &redacted
		}
	}
	p.messages = append(p.messages, NewToolCallMessage(ts, ToolCall{ID: callID, Name: Redact(name), Args: args}))
}

func (p *museProjection) result(result any, ts *time.Time) {
	text, ok := jsStr(jsIndex(result, "text"))
	if !ok {
		return
	}
	id := museGetOpt(result, "tool_call_id")
	if id == nil {
		id = museGetOpt(result, "call_id")
	}
	if !museFirstID(p.results, id) {
		return
	}
	var callID *string
	if id != nil {
		if idText, ok := jsStr(*id); ok {
			redacted := Redact(idText)
			callID = &redacted
		}
	}
	isError, _ := jsBool(jsIndex(result, "is_error"))
	p.messages = append(p.messages, NewToolResultMessage(ts, ToolResult{
		CallID:  callID,
		Text:    boundedRedactedOutput(text),
		IsError: isError,
	}))
}

// museFirstID is true unless value is a non-empty string already seen; it
// records the string it sees.
func museFirstID(seen map[string]bool, value *any) bool {
	if value == nil {
		return true
	}
	id, ok := jsStr(*value)
	if !ok || id == "" {
		return true
	}
	if seen[id] {
		return false
	}
	seen[id] = true
	return true
}

func museIntentText(payload any) (string, bool) {
	textParts := func(parts []any) string {
		var texts []string
		for _, part := range parts {
			kind, ok := jsGet(part, "kind")
			if !ok {
				kind, _ = jsGet(part, "type")
			}
			if name, ok := jsStr(kind); !ok || name != "text" {
				continue
			}
			text, ok := jsStr(jsIndex(part, "text"))
			if !ok || strings.TrimSpace(text) == "" {
				continue
			}
			texts = append(texts, text)
		}
		return strings.Join(texts, "\n")
	}
	var messageContent []any
	messages, _ := jsArray(jsIndex(payload, "model_messages"))
	for _, message := range messages {
		content, _ := jsArray(jsIndex(message, "content"))
		messageContent = append(messageContent, content...)
	}
	if text := textParts(messageContent); text != "" {
		return text, true
	}
	refill, _ := jsArray(jsIndex(payload, "refill_blocks"))
	if text := textParts(refill); text != "" {
		return text, true
	}
	value, ok := jsGet(payload, "prompt")
	if !ok {
		value, _ = jsGet(payload, "text")
	}
	if text, ok := jsStr(value); ok && strings.TrimSpace(text) != "" {
		return text, true
	}
	return "", false
}

// museRedactJSONStrings is the value with every string redacted; it never
// writes into its argument.
func museRedactJSONStrings(value any) any {
	switch v := value.(type) {
	case string:
		return Redact(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = museRedactJSONStrings(item)
		}
		return out
	case jsonvalue.Object:
		if v == nil {
			return v
		}
		out := make(jsonvalue.Object, len(v))
		for i, member := range v {
			out[i] = jsonvalue.Member{Key: member.Key, Value: museRedactJSONStrings(member.Value)}
		}
		return out
	}
	return value
}

func museIsWriteOperation(name string) bool {
	lower := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, name)
	if strings.Contains(lower, "read") {
		return false
	}
	for _, verb := range []string{"write", "edit", "patch", "replace", "rename", "delete", "move"} {
		if strings.Contains(lower, verb) {
			return true
		}
	}
	return false
}

func museCollectCallPaths(call any, paths *[]string) {
	name, ok := jsNonblank(jsIndex(call, "name"))
	if !ok {
		name, ok = jsNonblank(jsIndex(call, "tool_name"))
	}
	if !ok || !museIsWriteOperation(name) {
		return
	}
	for _, key := range []string{"arguments", "args", "input"} {
		args := jsIndex(call, key)
		if text, ok := jsStr(args); ok {
			if decoded, ok := jsParse(text); ok {
				museCollectPaths(decoded, paths)
			}
		} else {
			museCollectPaths(args, paths)
		}
	}
}

func museCollectPaths(value any, paths *[]string) {
	switch v := value.(type) {
	case jsonvalue.Object:
		for _, member := range v {
			switch member.Key {
			case "path", "file_path", "filePath", "target_path", "targetPath", "filename":
				if path, ok := jsNonblank(member.Value); ok {
					*paths = append(*paths, path)
				}
			}
			museCollectPaths(member.Value, paths)
		}
	case []any:
		for _, item := range v {
			museCollectPaths(item, paths)
		}
	}
}
