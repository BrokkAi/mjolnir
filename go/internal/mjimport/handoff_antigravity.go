// Port of mj-import/src/handoff/antigravity.rs.

// Antigravity native compaction aligned to canonical history by agent replies.
//
// Antigravity writes a `CHECKPOINT` step when it compacts its context. The
// checkpoint has no tool identity to align on, so it is anchored to the latest
// agent reply before it whose text identifies exactly one canonical agent item.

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

const antigravityTranscriptFile = "transcript_full.jsonl"

type antigravityNativeCheckpoint struct {
	summary     string
	beforeReply int
}

// antigravityTranscriptDirectories is the directories, below the harness
// home, that hold a session's transcripts.
func antigravityTranscriptDirectories(nativeSessionID string) [5]string {
	return [5]string{
		"antigravity-cli",
		"brain",
		nativeSessionID,
		".system_generated",
		"logs",
	}
}

// antigravityTranscriptPath is the full transcript's path below the harness
// home. `transcript.jsonl` truncates checkpoint content, so only the full
// transcript is read.
func antigravityTranscriptPath(nativeSessionID string) string {
	directories := antigravityTranscriptDirectories(nativeSessionID)
	return filepath.Join(append(directories[:], antigravityTranscriptFile)...)
}

func antigravityPriorCompactionFromArchive(ctx context.Context, archivePath string, manifest *core.ArchiveManifest, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	if !isSinglePathComponent(manifest.Session.NativeSessionID) {
		return nil, nil
	}
	expected := nativePathComponents(antigravityTranscriptPath(manifest.Session.NativeSessionID))
	var descriptor *core.PayloadDescriptor
	for index := range manifest.Payloads {
		role := &manifest.Payloads[index].Role
		// Rust compares the paths as PathBufs, component by component.
		if role.Kind == core.PayloadRoleNativeArtifact && slices.Equal(nativePathComponents(role.RelativePath), expected) {
			descriptor = &manifest.Payloads[index]
			break
		}
	}
	if descriptor == nil {
		return nil, nil
	}
	parsed, err := antigravityScanTranscript(ctx, func(writer io.Writer) error {
		reader, err := checkpoint.CheckpointPayloadReaderOpen(archivePath)
		if err != nil {
			return err
		}
		defer reader.Close()
		return reader.CopyPayload(descriptor, writer)
	})
	if err != nil {
		return nil, err
	}
	return antigravityPriorCompactionFromTranscript(ctx, parsed, snapshot)
}

func antigravityPriorCompactionFromHome(ctx context.Context, harnessHome string, nativeSessionID string, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	if !isSinglePathComponent(nativeSessionID) {
		return nil, nil
	}
	// The home is the session's own tree; refuse any link that could point
	// out of it.
	path := harnessHome
	for _, directory := range antigravityTranscriptDirectories(nativeSessionID) {
		path = filepath.Join(path, directory)
		metadata, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, nil
		case err != nil:
			return nil, err
		case !metadata.IsDir():
			return nil, nil
		}
	}
	path = filepath.Join(path, antigravityTranscriptFile)
	metadata, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case !metadata.Mode().IsRegular():
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return antigravityPriorCompactionFromReader(ctx, file, snapshot)
}

func antigravityPriorCompactionFromReader(ctx context.Context, reader io.Reader, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	parsed, err := antigravityScanTranscript(ctx, func(writer io.Writer) error {
		// The scanner implements only Write, so io.Copy hands it each read
		// as Rust's io::copy does.
		_, err := io.Copy(writer, reader)
		return err
	})
	if err != nil {
		return nil, err
	}
	return antigravityPriorCompactionFromTranscript(ctx, parsed, snapshot)
}

type antigravityTranscript struct {
	replies     []string
	checkpoints []antigravityNativeCheckpoint
}

func (t *antigravityTranscript) parseRecord(data []byte) error {
	line, err := jsonvalue.Parse(data)
	if err != nil {
		return err
	}
	step, err := nativeStructFields(line, "RawStep", "type", "status", "content", "truncated_fields")
	if err != nil {
		return err
	}
	kind, err := nativeOptionalString(step, "type")
	if err != nil {
		return err
	}
	status, err := nativeOptionalString(step, "status")
	if err != nil {
		return err
	}
	contentField, err := nativeOptionalString(step, "content")
	if err != nil {
		return err
	}
	truncatedFields, err := nativeOptionalStrings(step, "truncated_fields")
	if err != nil {
		return err
	}
	if contentField == nil {
		return nil
	}
	content := strings.TrimSpace(*contentField)
	if content == "" {
		return nil
	}
	switch {
	case kind != nil && *kind == "PLANNER_RESPONSE":
		t.replies = append(t.replies, content)
	case kind != nil && *kind == "CHECKPOINT" &&
		status != nil && *status == "DONE" &&
		!(truncatedFields != nil && slices.Contains(*truncatedFields, "content")):
		t.checkpoints = append(t.checkpoints, antigravityNativeCheckpoint{
			summary:     content,
			beforeReply: len(t.replies),
		})
	}
	return nil
}

// nativeOptionalStrings reads an `Option<Vec<String>>` field: absent or null
// is nil, an array of strings is itself, anything else fails as serde does.
func nativeOptionalStrings(fields map[string]any, name string) (*[]string, error) {
	switch value := fields[name].(type) {
	case nil:
		return nil, nil
	case []any:
		values := make([]string, 0, len(value))
		for _, element := range value {
			text, ok := element.(string)
			if !ok {
				return nil, fmt.Errorf("field `%s`: invalid type: %s, expected a string", name, nativeJSONKind(element))
			}
			values = append(values, text)
		}
		return &values, nil
	default:
		return nil, fmt.Errorf("field `%s`: invalid type: %s, expected a sequence", name, nativeJSONKind(value))
	}
}

func antigravityScanTranscript(ctx context.Context, feed func(writer io.Writer) error) (*antigravityTranscript, error) {
	parsed := &antigravityTranscript{}
	scanner := newLineScanner(ctx, func(line []byte, lineNumber int) error {
		if err := parsed.parseRecord(line); err != nil {
			return fmt.Errorf("parse Antigravity native transcript line %d: %w", lineNumber, err)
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

func antigravityPriorCompactionFromTranscript(ctx context.Context, parsed *antigravityTranscript, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	lineageStart := lineageStart(snapshot)
	// Reply text identifies a canonical item only when it occurs once. A nil
	// position marks text that occurs more than once.
	canonicalAgents := map[string]*uint64{}
	for index := range snapshot.Transcript {
		item := &snapshot.Transcript[index]
		body, ok := item.Body.(core.CanonicalTranscriptBodyAgent)
		if !ok || item.Position <= lineageStart {
			continue
		}
		text := strings.TrimSpace(core.MaterializedChunksText(body.Chunks))
		if text == "" {
			continue
		}
		if _, seen := canonicalAgents[text]; seen {
			canonicalAgents[text] = nil
		} else {
			position := item.Position
			canonicalAgents[text] = &position
		}
	}
	var prior *PriorCompaction
	for index := len(parsed.checkpoints) - 1; index >= 0; index-- {
		if err := checkCancel(ctx); err != nil {
			return nil, err
		}
		checkpoint := parsed.checkpoints[index]
		preceding, following := parsed.replies[:checkpoint.beforeReply], parsed.replies[checkpoint.beforeReply:]
		prior = antigravityMapCheckpoint(checkpoint.summary, preceding, following, canonicalAgents, snapshot, lineageStart)
		if prior != nil {
			break
		}
	}
	if err := checkCancel(ctx); err != nil {
		return nil, err
	}
	return prior, nil
}

func antigravityMapCheckpoint(summary string, preceding, following []string, canonicalAgents map[string]*uint64, snapshot *core.CanonicalSessionSnapshot, lineageStart uint64) *PriorCompaction {
	followingSet := make(map[string]struct{}, len(following))
	for _, reply := range following {
		followingSet[reply] = struct{}{}
	}
	precedingCounts := map[string]int{}
	for _, reply := range preceding {
		precedingCounts[reply]++
	}
	var anchorPosition uint64
	found := false
	for index := len(preceding) - 1; index >= 0; index-- {
		reply := preceding[index]
		if _, recurs := followingSet[reply]; precedingCounts[reply] != 1 || recurs {
			continue
		}
		if position := canonicalAgents[reply]; position != nil {
			anchorPosition = *position
			found = true
			break
		}
	}
	if !found || anchorPosition == 0 {
		return nil
	}
	cutoff := anchorPosition - 1
	if cutoff <= lineageStart {
		return nil
	}
	retainedPositions := collectRetainedPositions(snapshot, lineageStart, anchorPosition, antigravityCoveredTool)
	return &PriorCompaction{
		ThroughPosition:   cutoff,
		Summary:           summary,
		RetainedPositions: retainedPositions,
	}
}

// antigravityCoveredTool is whether a native summary covers a canonical tool
// call: one that finished, as completed or failed.
func antigravityCoveredTool(call []byte) bool {
	value, err := jsonvalue.Parse(call)
	if err != nil {
		return false
	}
	status, ok := utilityJSONField(value, "status").(string)
	return ok && (status == "completed" || status == "failed")
}
