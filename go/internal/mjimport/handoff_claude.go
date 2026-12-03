// Port of mj-import/src/handoff/claude.rs.

// Claude native compaction aligned to canonical history by tool identity.

package mjimport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// nativeCompaction is one compact-boundary/summary pair of a Claude
// transcript; beforeEvent is how many tool events precede it.
type nativeCompaction struct {
	summary     string
	beforeEvent int
}

// toolEvent is a native tool use (isResult false) or tool result (true).
type toolEvent struct {
	id       string
	isResult bool
}

func priorCompactionFromArchive(ctx context.Context, archivePath string, manifest *core.ArchiveManifest, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	name := manifest.Session.NativeSessionID + ".jsonl"
	var descriptor *core.PayloadDescriptor
	for index := range manifest.Payloads {
		role := &manifest.Payloads[index].Role
		if role.Kind != core.PayloadRoleNativeArtifact {
			continue
		}
		components := nativePathComponents(role.RelativePath)
		fileName, ok := nativePathFileName(components)
		if ok && fileName == name && !slices.Contains(components, "subagents") {
			descriptor = &manifest.Payloads[index]
			break
		}
	}
	if descriptor == nil {
		return nil, nil
	}
	scanner := newClaudeCompactionScanner(ctx)
	reader, err := checkpoint.CheckpointPayloadReaderOpen(archivePath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	if err := reader.CopyPayload(descriptor, scanner); err != nil {
		return nil, err
	}
	if err := scanner.finish(); err != nil {
		return nil, err
	}
	return priorCompactionFromTranscript(scanner, snapshot)
}

// nativePathComponents is a relative path's normal components as Rust's
// Path::components yields them: separators collapse and `.` disappears.
func nativePathComponents(path string) []string {
	parts := strings.FieldsFunc(path, func(character rune) bool {
		return character == '/' || character == filepath.Separator
	})
	components := parts[:0]
	for _, part := range parts {
		if part != "." {
			components = append(components, part)
		}
	}
	return components
}

// nativePathFileName is Rust's Path::file_name: the last component, unless
// it is `..`.
func nativePathFileName(components []string) (string, bool) {
	if len(components) == 0 || components[len(components)-1] == ".." {
		return "", false
	}
	return components[len(components)-1], true
}

func priorCompactionFromHome(ctx context.Context, harnessHome string, nativeSessionID string, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	name := nativeSessionID + ".jsonl"
	if filepath.Base(name) != name {
		return nil, nil
	}
	projects := filepath.Join(harnessHome, "projects")
	switch metadata, err := os.Lstat(projects); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case !metadata.IsDir():
		return nil, nil
	}
	directory, err := os.Open(projects)
	if err != nil {
		return nil, err
	}
	// Directory order, as Rust's read_dir yields it.
	entries, err := directory.ReadDir(-1)
	directory.Close()
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err := checkCancel(ctx); err != nil {
			return nil, err
		}
		if entry.Name() == "subagents" || !entry.IsDir() {
			continue
		}
		path := filepath.Join(projects, entry.Name(), name)
		metadata, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		case metadata.Mode().IsRegular():
			file, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			defer file.Close()
			return priorCompactionFromReader(ctx, file, snapshot)
		}
	}
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	return nil, nil
}

func priorCompactionFromReader(ctx context.Context, reader io.Reader, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	scanner := newClaudeCompactionScanner(ctx)
	// The scanner implements only Write, so io.Copy hands it each read as
	// Rust's io::copy does.
	if _, err := io.Copy(scanner, reader); err != nil {
		return nil, err
	}
	if err := scanner.finish(); err != nil {
		return nil, err
	}
	return priorCompactionFromTranscript(scanner, snapshot)
}

func priorCompactionFromTranscript(scanner *claudeCompactionScanner, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	contextStart := snapshot.CurrentContextStart()
	lineageStart := contextStart
	if state, ok := transcript.ReusableHandoff(snapshot); ok {
		lineageStart = max(contextStart, state.ThroughPosition)
	}
	var prior *PriorCompaction
	for index := len(scanner.compactions) - 1; index >= 0; index-- {
		if err := checkCancel(scanner.ctx); err != nil {
			return nil, err
		}
		native := scanner.compactions[index]
		preceding, following := scanner.events[:native.beforeEvent], scanner.events[native.beforeEvent:]
		prior = mapCompaction(native, preceding, following, snapshot, lineageStart)
		if prior != nil {
			break
		}
	}
	if err := checkCancel(scanner.ctx); err != nil {
		return nil, err
	}
	return prior, nil
}

func checkCancel(ctx context.Context) error {
	if ctx.Err() != nil {
		return errors.New("Claude native compaction preparation cancelled")
	}
	return nil
}

// toolCallID is a canonical tool call's `toolCallId`, when it is a string.
func toolCallID(call []byte) (string, bool) {
	value, err := jsonvalue.Parse(call)
	if err != nil {
		return "", false
	}
	id, ok := utilityJSONField(value, "toolCallId").(string)
	return id, ok
}

func mapCompaction(native nativeCompaction, preceding, following []toolEvent, snapshot *core.CanonicalSessionSnapshot, lineageStart uint64) *PriorCompaction {
	type occurrences struct{ count, index int }
	uses := map[string]occurrences{}
	results := map[string]occurrences{}
	for index, event := range preceding {
		counts := uses
		if event.isResult {
			counts = results
		}
		entry := counts[event.id]
		counts[event.id] = occurrences{entry.count + 1, index}
	}
	completed := map[string]bool{}
	for id, use := range uses {
		result, ok := results[id]
		if ok && use.count == 1 && result.count == 1 && use.index < result.index {
			completed[id] = true
		}
	}
	postIDs := map[string]bool{}
	for _, event := range following {
		postIDs[event.id] = true
	}
	coveredTool := func(call []byte) bool {
		id, ok := toolCallID(call)
		return ok && completed[id] && !postIDs[id]
	}
	var toolPosition uint64
	found := false
	for index := range snapshot.Transcript {
		item := &snapshot.Transcript[index]
		body, ok := item.Body.(core.CanonicalTranscriptBodyTool)
		if !ok || item.Position <= lineageStart || !coveredTool(body.Call) {
			continue
		}
		if !found || item.Position > toolPosition {
			toolPosition = item.Position
			found = true
		}
	}
	if !found || toolPosition == 0 {
		return nil
	}

	cutoff := toolPosition - 1
	if cutoff <= lineageStart {
		return nil
	}
	retainedPositions := []uint64{}
	var latestPlan *uint64
	for index := range snapshot.Transcript {
		item := &snapshot.Transcript[index]
		if !(lineageStart < item.Position && item.Position < toolPosition) {
			continue
		}
		switch body := item.Body.(type) {
		case core.CanonicalTranscriptBodyTool:
			if !coveredTool(body.Call) {
				retainedPositions = append(retainedPositions, item.Position)
			}
		case core.CanonicalTranscriptBodyAgent:
			if item.LatestContentEventOrdinal == nil || *item.LatestContentEventOrdinal >= toolPosition {
				retainedPositions = append(retainedPositions, item.Position)
			}
		case core.CanonicalTranscriptBodyPlan:
			if latestPlan == nil || item.Position > *latestPlan {
				position := item.Position
				latestPlan = &position
			}
		}
	}
	if latestPlan != nil {
		retainedPositions = append(retainedPositions, *latestPlan)
	}
	slices.Sort(retainedPositions)
	return &PriorCompaction{
		ThroughPosition:   cutoff,
		Summary:           native.summary,
		RetainedPositions: retainedPositions,
	}
}

// claudeStructFields reads a value as serde reads a derived struct: an
// object, whose members are taken by name (unknown members ignored), or an
// array holding exactly one element per field in declaration order. A
// missing member reads as nil.
func claudeStructFields(value any, what string, names ...string) (map[string]any, error) {
	fields := make(map[string]any, len(names))
	switch value := value.(type) {
	case jsonvalue.Object:
		for _, name := range names {
			if member, ok := value.Get(name); ok {
				fields[name] = member
			}
		}
		return fields, nil
	case []any:
		if len(value) != len(names) {
			return nil, fmt.Errorf("invalid length %d, expected struct %s with %d elements", len(value), what, len(names))
		}
		for index, name := range names {
			fields[name] = value[index]
		}
		return fields, nil
	}
	return nil, fmt.Errorf("invalid type: %s, expected struct %s", claudeJSONKind(value), what)
}

// claudeOptionalString reads an `Option<String>` field: absent or null is
// nil, a string is itself, anything else fails as serde does.
func claudeOptionalString(fields map[string]any, name string) (*string, error) {
	switch value := fields[name].(type) {
	case nil:
		return nil, nil
	case string:
		return &value, nil
	default:
		return nil, fmt.Errorf("field `%s`: invalid type: %s, expected a string", name, claudeJSONKind(value))
	}
}

// claudeOptionalBool reads an `Option<bool>` field as serde does.
func claudeOptionalBool(fields map[string]any, name string) (*bool, error) {
	switch value := fields[name].(type) {
	case nil:
		return nil, nil
	case bool:
		return &value, nil
	default:
		return nil, fmt.Errorf("field `%s`: invalid type: %s, expected a boolean", name, claudeJSONKind(value))
	}
}

func claudeJSONKind(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "sequence"
	case jsonvalue.Object:
		return "map"
	}
	return "number"
}

func claudeIsTrue(flag *bool) bool { return flag != nil && *flag }

// summaryText is a compact summary's text: the string content itself, its
// text blocks joined by newlines, or nothing for any other content.
func summaryText(content any) (string, error) {
	switch content := content.(type) {
	case string:
		return content, nil
	case []any:
		var texts []string
		for _, element := range content {
			fields, err := claudeStructFields(element, "TextBlock", "type", "text")
			if err != nil {
				return "", err
			}
			kind, err := claudeOptionalString(fields, "type")
			if err != nil {
				return "", err
			}
			text, err := claudeOptionalString(fields, "text")
			if err != nil {
				return "", err
			}
			if kind != nil && *kind == "text" && text != nil {
				texts = append(texts, *text)
			}
		}
		return strings.Join(texts, "\n"), nil
	}
	return "", nil
}

// claudeCompactionScanner reads a Claude transcript written to it line by
// line, keeping only the tool events and compactions the barrier needs.
type claudeCompactionScanner struct {
	ctx             context.Context
	lineBuf         []byte
	lineNumber      int
	pendingBoundary bool
	events          []toolEvent
	compactions     []nativeCompaction
}

func newClaudeCompactionScanner(ctx context.Context) *claudeCompactionScanner {
	return &claudeCompactionScanner{ctx: ctx}
}

func (s *claudeCompactionScanner) finish() error {
	if err := checkCancel(s.ctx); err != nil {
		return err
	}
	if len(s.lineBuf) != 0 {
		return s.parseLine()
	}
	return nil
}

// isASCIIWhitespace is Rust's u8::is_ascii_whitespace.
func isASCIIWhitespace(character byte) bool {
	switch character {
	case ' ', '\t', '\n', '\x0C', '\r':
		return true
	}
	return false
}

func (s *claudeCompactionScanner) parseLine() error {
	if err := checkCancel(s.ctx); err != nil {
		return err
	}
	s.lineNumber++
	blank := true
	for _, character := range s.lineBuf {
		if !isASCIIWhitespace(character) {
			blank = false
			break
		}
	}
	if !blank {
		if err := s.parseRecord(); err != nil {
			return fmt.Errorf("parse Claude native transcript line %d: %w", s.lineNumber, err)
		}
	}
	s.lineBuf = s.lineBuf[:0]
	return nil
}

func (s *claudeCompactionScanner) parseRecord() error {
	line, err := jsonvalue.Parse(s.lineBuf)
	if err != nil {
		return err
	}
	record, err := claudeStructFields(line, "RawRecord",
		"type", "subtype", "isMeta", "isSidechain", "isCompactSummary", "message")
	if err != nil {
		return err
	}
	kind, err := claudeOptionalString(record, "type")
	if err != nil {
		return err
	}
	subtype, err := claudeOptionalString(record, "subtype")
	if err != nil {
		return err
	}
	isMeta, err := claudeOptionalBool(record, "isMeta")
	if err != nil {
		return err
	}
	isSidechain, err := claudeOptionalBool(record, "isSidechain")
	if err != nil {
		return err
	}
	recordSummary, err := claudeOptionalBool(record, "isCompactSummary")
	if err != nil {
		return err
	}
	if claudeIsTrue(isMeta) || claudeIsTrue(isSidechain) {
		return nil
	}
	var isResult bool
	switch {
	case kind != nil && *kind == "system" && subtype != nil &&
		(*subtype == "compact_boundary" || *subtype == "compaction"):
		s.pendingBoundary = true
		return nil
	case kind != nil && *kind == "user":
		isResult = true
	case kind != nil && *kind == "assistant":
		isResult = false
	default:
		return nil
	}
	pendingBoundary := s.pendingBoundary
	s.pendingBoundary = false
	// Unrelated record types may use a different message shape; only an
	// object is read further.
	messageValue, ok := record["message"].(jsonvalue.Object)
	if !ok {
		return nil
	}
	message, err := claudeStructFields(messageValue, "RawMessage", "isCompactSummary", "content")
	if err != nil {
		return err
	}
	messageSummary, err := claudeOptionalBool(message, "isCompactSummary")
	if err != nil {
		return err
	}
	content := message["content"]
	if content == nil {
		return nil
	}
	if isResult && (claudeIsTrue(recordSummary) || claudeIsTrue(messageSummary)) {
		if pendingBoundary {
			summary, err := summaryText(content)
			if err != nil {
				return err
			}
			if strings.TrimSpace(summary) != "" {
				s.compactions = append(s.compactions, nativeCompaction{
					summary:     summary,
					beforeEvent: len(s.events),
				})
			}
		}
		return nil
	}
	blocks, ok := content.([]any)
	if !ok {
		return nil
	}
	for _, element := range blocks {
		block, err := claudeStructFields(element, "RawToolBlock", "type", "id", "tool_use_id")
		if err != nil {
			return err
		}
		blockKind, err := claudeOptionalString(block, "type")
		if err != nil {
			return err
		}
		id, err := claudeOptionalString(block, "id")
		if err != nil {
			return err
		}
		toolUseID, err := claudeOptionalString(block, "tool_use_id")
		if err != nil {
			return err
		}
		var eventID *string
		switch {
		case isResult && blockKind != nil && *blockKind == "tool_result":
			eventID = toolUseID
		case !isResult && blockKind != nil && *blockKind == "tool_use":
			eventID = id
		}
		if eventID != nil {
			s.events = append(s.events, toolEvent{id: *eventID, isResult: isResult})
		}
	}
	return nil
}

// Write takes the next bytes of the transcript, parsing every line they
// complete. It checks for cancellation before each write and each line.
func (s *claudeCompactionScanner) Write(data []byte) (int, error) {
	if err := checkCancel(s.ctx); err != nil {
		return 0, err
	}
	rest := data
	for len(rest) > 0 {
		end := slices.Index(rest, '\n')
		if end < 0 {
			s.lineBuf = append(s.lineBuf, rest...)
			break
		}
		s.lineBuf = append(s.lineBuf, rest[:end]...)
		rest = rest[end+1:]
		if err := s.parseLine(); err != nil {
			return 0, err
		}
	}
	return len(data), nil
}
