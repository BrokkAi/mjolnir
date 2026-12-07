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
		body, err := checkpointToolDetail(sessionsDir, sessionID, stableID)
		switch {
		case err != nil:
			slog.Warn("could not inspect tool detail checkpoints",
				"session_id", sessionID, "stable_id", stableID, "error", err.Error())
		case body != nil:
			return core.ToolCallDetailResultFull{Body: body}, nil
		}
	}
	return local, nil
}

func checkpointToolDetail(sessionsDir string, sessionID string, stableID string) (core.TranscriptBody, error) {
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
		for index := range archive.CanonicalSession.Transcript {
			item := &archive.CanonicalSession.Transcript[index]
			if item.StableID != stableID {
				continue
			}
			body := transcript.MaterializedTranscriptItemFromCanonical(item).Body
			if core.TranscriptBodyHasTrimmedDetail(body) {
				return nil, nil
			}
			return body, nil
		}
		return nil, nil
	}
	return nil, nil
}
