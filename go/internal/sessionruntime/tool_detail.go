// Port of mj-session-runtime/src/tool_detail.rs.

package sessionruntime

import (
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
func LoadToolCallDetailWithCheckpointFallback(sessionID string, stableID string) (core.ToolCallDetailResult, error) {
	return LoadToolCallDetailWithCheckpointFallbackFrom(
		store.DatabasePath(),
		core.CurrentDataLayout().SessionsDir(),
		sessionID,
		stableID,
	)
}

func LoadToolCallDetailWithCheckpointFallbackFrom(dbPath string, sessionsDir string, sessionID string, stableID string) (core.ToolCallDetailResult, error) {
	local, err := store.LoadToolCallDetailFrom(dbPath, sessionID, stableID)
	if err != nil {
		return nil, err
	}
	if _, unavailable := local.(core.ToolCallDetailResultUnavailable); unavailable {
		items, err := LoadCheckpointToolDetails(sessionsDir, sessionID, map[string]struct{}{stableID: {}})
		switch {
		case err != nil:
			slog.Warn("could not inspect tool detail checkpoints",
				"session_id", sessionID, "stable_id", stableID, "error", err.Error())
		case items[stableID].Body != nil:
			return core.ToolCallDetailResultFull{Body: items[stableID].Body}, nil
		}
	}
	return local, nil
}

// LoadCheckpointToolDetails reads selected full items from the newest verified
// local checkpoint. The first verified checkpoint is authoritative.
func LoadCheckpointToolDetails(sessionsDir, sessionID string, stableIDs map[string]struct{}) (map[string]core.TranscriptItem, error) {
	if len(stableIDs) == 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(sessionsDir)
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
		archive, err := checkpoint.VerifyArchiveStreaming(candidate.path)
		if err != nil {
			slog.Warn("could not verify tool detail checkpoint", "path", candidate.path, "error", err.Error())
			continue
		}
		if archive.Manifest.Session.ID != sessionID {
			slog.Warn("checkpoint belongs to a different session", "session_id", sessionID, "path", candidate.path)
			continue
		}
		items := make(map[string]core.TranscriptItem)
		for index := range archive.CanonicalSession.Transcript {
			canonical := &archive.CanonicalSession.Transcript[index]
			if _, selected := stableIDs[canonical.StableID]; !selected {
				continue
			}
			item := transcript.MaterializedTranscriptItemFromCanonical(canonical)
			if !core.TranscriptBodyHasTrimmedDetail(item.Body) {
				items[item.StableID] = item
			}
		}
		return items, nil
	}
	return nil, nil
}
