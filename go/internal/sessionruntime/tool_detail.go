// Port of mj-session-runtime/src/tool_detail.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// LoadToolCallDetailWithCheckpointFallback loads a tool call's detail from the
// store, falling back to the session's checkpoint archive; nil when neither
// has it.
func LoadToolCallDetailWithCheckpointFallback(ctx context.Context, sessionID string, stableID string) (core.ToolCallDetailResult, error) {
	return LoadToolCallDetailWithCheckpointFallbackFrom(
		ctx,
		store.DatabasePath(),
		core.CurrentDataLayout().SessionsDir(),
		sessionID,
		stableID,
	)
}

func LoadToolCallDetailWithCheckpointFallbackFrom(ctx context.Context, dbPath string, sessionsDir string, sessionID string, stableID string) (core.ToolCallDetailResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	local, err := store.LoadToolCallDetailFrom(dbPath, sessionID, stableID)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if _, unavailable := local.(core.ToolCallDetailResultUnavailable); unavailable {
		body, err := checkpointToolDetail(ctx, dbPath, sessionsDir, sessionID, stableID)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			slog.Warn("could not inspect tool detail checkpoints",
				"session_id", sessionID, "stable_id", stableID, "error", err.Error())
		case body != nil:
			return core.ToolCallDetailResultFull{Body: body}, nil
		}
	}
	return local, nil
}

// LoadCheckpointToolDetails reads selected raw items from the newest readable checkpoint.
func LoadCheckpointToolDetails(sessionsDir, sessionID string, stableIDs map[string]struct{}, frontier *core.RelayCursor) (map[string]core.TranscriptItem, error) {
	if len(stableIDs) == 0 {
		return nil, nil
	}
	snapshot, err := loadCheckpointTranscript(context.Background(), sessionsDir, sessionID)
	if err != nil || !core.CheckpointFrontierMatches(snapshot, frontier) {
		return nil, err
	}
	result := make(map[string]core.TranscriptItem)
	for index := range snapshot.Transcript {
		canonical := &snapshot.Transcript[index]
		if _, selected := stableIDs[canonical.StableID]; !selected {
			continue
		}
		item := transcript.MaterializedTranscriptItemFromCanonical(canonical)
		if !core.TranscriptBodyHasTrimmedDetail(item.Body) {
			result[item.StableID] = item
		}
	}
	return result, nil
}

func checkpointToolDetail(ctx context.Context, dbPath, sessionsDir, sessionID, stableID string) (core.TranscriptBody, error) {
	snapshot, err := loadCheckpointTranscript(ctx, sessionsDir, sessionID)
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		return nil, nil
	}
	for index := range snapshot.Transcript {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if snapshot.Transcript[index].StableID == stableID {
			return checkpointTranscriptDetail(ctx, dbPath, sessionID, &snapshot.Transcript[index], snapshot)
		}
	}
	return nil, ctx.Err()
}

// loadCheckpointTranscript selects one authoritative readable transcript.
func loadCheckpointTranscript(ctx context.Context, sessionsDir, sessionID string) (*core.CanonicalSessionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(sessionsDir)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list tool detail checkpoints: %w", err)
	}
	legacyName := sessionID + ".hel.zip"
	type candidate struct {
		frontier uint64
		path     string
	}
	var candidates []candidate
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		var frontier uint64
		if parsed := store.ParseManagedCheckpointArchiveName(name); parsed != nil {
			if parsed.SessionID != sessionID {
				continue
			}
			frontier = parsed.Frontier
		} else if name != legacyName {
			continue
		}
		if entry.Type().IsRegular() {
			candidates = append(candidates, candidate{frontier: frontier, path: filepath.Join(sessionsDir, name)})
		}
	}
	sort.Slice(candidates, func(first, second int) bool {
		if candidates[first].frontier != candidates[second].frontier {
			return candidates[first].frontier > candidates[second].frontier
		}
		return candidates[first].path > candidates[second].path
	})
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		items, err := checkpoint.ReadCheckpointTranscript(candidate.path, sessionID, func() bool { return ctx.Err() != nil })
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			slog.Warn("could not verify tool detail checkpoint", "path", candidate.path, "error", err.Error())
			continue
		}
		return items, nil
	}
	return nil, ctx.Err()
}

// checkpointTranscriptDetail joins only terminal rows belonging to this tool.
func checkpointTranscriptDetail(ctx context.Context, dbPath, sessionID string, item *core.CanonicalTranscriptItem, snapshot *core.CanonicalSessionSnapshot) (core.TranscriptBody, error) {
	selected := transcript.MaterializedTranscriptItemFromCanonical(item)
	if core.TranscriptBodyHasTrimmedDetail(selected.Body) {
		return nil, nil
	}
	tool, isTool := selected.Body.(core.TranscriptBodyTool)
	outputs := core.NewTerminalOutputs[core.TerminalOutputRecord]()
	if isTool {
		outputs.Tool(item.StableID, tool.TerminalOutputs, tool.TerminalRefs)
	}
	ids := []string{item.StableID}
	for _, id := range outputs.ReferencedTerminalIDs() {
		ids = append(ids, "terminal:"+id)
	}
	current, frontier, err := store.LoadMaterializedTranscriptItemsFrom(ctx, dbPath, sessionID, ids)
	if err != nil {
		return nil, err
	}
	if !core.CheckpointFrontierMatches(snapshot, frontier) {
		return nil, nil
	}
	local, ok := current[item.StableID]
	if !ok || !core.SameTranscriptRevision(&local, &selected) {
		return nil, nil
	}
	delete(current, item.StableID)
	if len(ids) > 1 {
		for i := range snapshot.Transcript {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			terminal, ok := snapshot.Transcript[i].Body.(core.CanonicalTranscriptBodyTerminalOutput)
			if !ok || !outputs.ShownUnderTool(terminal.Record.TerminalID) {
				continue
			}
			local, present := current[snapshot.Transcript[i].StableID]
			if !present {
				return nil, nil
			}
			archived := transcript.MaterializedTranscriptItemFromCanonical(&snapshot.Transcript[i])
			if terminal.DetailTrimmed || !core.SameTranscriptRevision(&local, &archived) {
				return nil, nil
			}
			delete(current, snapshot.Transcript[i].StableID)
			outputs.Standalone(core.TerminalOutputRecordFromCanonical(&terminal.Record))
		}
		if len(current) != 0 {
			return nil, nil
		}
		tool.TerminalOutputs = outputs.ForTool(item.StableID)
		selected.Body = tool
	}
	return selected.Body, nil
}
