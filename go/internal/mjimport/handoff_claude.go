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
	parsed, err := scanTranscript(ctx, func(writer io.Writer) error {
		reader, err := checkpoint.CheckpointPayloadReaderOpen(archivePath)
		if err != nil {
			return err
		}
		defer reader.Close() //nolint:errcheck // read-only handle
		return reader.CopyPayload(descriptor, writer)
	})
	if err != nil {
		return nil, err
	}
	return priorCompactionFromTranscript(ctx, parsed, snapshot)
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
	directory.Close() //nolint:errcheck // read-only handle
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
			defer file.Close() //nolint:errcheck // read-only handle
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
	parsed, err := scanTranscript(ctx, func(writer io.Writer) error {
		// The scanner implements only Write, so io.Copy hands it each read
		// as Rust's io::copy does.
		_, err := io.Copy(writer, reader)
		return err
	})
	if err != nil {
		return nil, err
	}
	return priorCompactionFromTranscript(ctx, parsed, snapshot)
}

func scanTranscript(ctx context.Context, feed func(writer io.Writer) error) (*claudeTranscript, error) {
	parsed := &claudeTranscript{}
	scanner := newLineScanner(ctx, func(line []byte, lineNumber int) error {
		if err := parsed.parseRecord(line); err != nil {
			return fmt.Errorf("parse Claude native transcript line %d: %w", lineNumber, err)
		}
		return nil
	})
	if err := feed(scanner); err != nil {
		return nil, err
	}
	if err := scanner.finish(); err != nil {
		return nil, err
	}
	return parsed, nil
}

func priorCompactionFromTranscript(ctx context.Context, parsed *claudeTranscript, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	lineageStart := lineageStart(snapshot)
	var prior *PriorCompaction
	for index := len(parsed.compactions) - 1; index >= 0; index-- {
		if err := checkCancel(ctx); err != nil {
			return nil, err
		}
		native := parsed.compactions[index]
		preceding, following := parsed.events[:native.beforeEvent], parsed.events[native.beforeEvent:]
		prior = mapCompaction(native, preceding, following, snapshot, lineageStart)
		if prior != nil {
			break
		}
	}
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	return prior, nil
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
	retainedPositions := collectRetainedPositions(snapshot, lineageStart, toolPosition, coveredTool)
	return &PriorCompaction{
		ThroughPosition:   cutoff,
		Summary:           native.summary,
		RetainedPositions: retainedPositions,
	}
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
			fields, err := nativeStructFields(element, "TextBlock", "type", "text")
			if err != nil {
				return "", err
			}
			kind, err := nativeOptionalString(fields, "type")
			if err != nil {
				return "", err
			}
			text, err := nativeOptionalString(fields, "text")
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

// claudeTranscript keeps only the tool events and compactions of a Claude
// transcript that the barrier needs.
type claudeTranscript struct {
	pendingBoundary bool
	events          []toolEvent
	compactions     []nativeCompaction
}

func (s *claudeTranscript) parseRecord(data []byte) error {
	line, err := jsonvalue.Parse(data)
	if err != nil {
		return err
	}
	record, err := nativeStructFields(line, "RawRecord",
		"type", "subtype", "isMeta", "isSidechain", "isCompactSummary", "message")
	if err != nil {
		return err
	}
	kind, err := nativeOptionalString(record, "type")
	if err != nil {
		return err
	}
	subtype, err := nativeOptionalString(record, "subtype")
	if err != nil {
		return err
	}
	isMeta, err := nativeOptionalBool(record, "isMeta")
	if err != nil {
		return err
	}
	isSidechain, err := nativeOptionalBool(record, "isSidechain")
	if err != nil {
		return err
	}
	recordSummary, err := nativeOptionalBool(record, "isCompactSummary")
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
	message, err := nativeStructFields(messageValue, "RawMessage", "isCompactSummary", "content")
	if err != nil {
		return err
	}
	messageSummary, err := nativeOptionalBool(message, "isCompactSummary")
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
		block, err := nativeStructFields(element, "RawToolBlock", "type", "id", "tool_use_id")
		if err != nil {
			return err
		}
		blockKind, err := nativeOptionalString(block, "type")
		if err != nil {
			return err
		}
		id, err := nativeOptionalString(block, "id")
		if err != nil {
			return err
		}
		toolUseID, err := nativeOptionalString(block, "tool_use_id")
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
