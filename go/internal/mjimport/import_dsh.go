// Port of mj-import/src/import/dsh.rs.

package mjimport

import (
	"encoding/json"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
	"os"
)

// dshIsACPRecord is whether path is a flat dsh-acp session record,
// `sessions/<id>.json`.
func dshIsACPRecord(path string) bool {
	extension, ok := importPathExtension(path)
	if !ok || extension != "json" {
		return false
	}
	parent, ok := importPathParent(path)
	if !ok {
		return false
	}
	name, ok := importPathFileName(parent)
	return ok && name == "sessions"
}

// dshCandidates lists the dsh-acp session records in home.
func dshCandidates(home string, adapter nativeparser.Adapter, cache *NativeScanCache) ([]nativeCandidate, error) {
	sessions := importJoin(home, "sessions")
	entries, err := optionalEntries(sessions)
	if err != nil {
		return nil, err
	}
	var candidates []nativeCandidate
	for _, entry := range entries {
		path := importJoin(sessions, entry.Name())
		if !entry.Type().IsRegular() || !dshIsACPRecord(path) {
			continue
		}
		// parent_session_id is serialized after messages. Decode only
		// metadata; the transcript values are only checked.
		metadata, err := cache.nativeMetadata(path, func() (*NativeMetadata, error) {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read DSH metadata from %s: %w", path, importIOError(err))
			}
			var metadata NativeMetadata
			if err := json.Unmarshal(data, &metadata); err != nil {
				return nil, fmt.Errorf("read DSH metadata from %s: %w", path, err)
			}
			return &metadata, nil
		})
		if err != nil {
			return nil, err
		}
		if metadata == nil {
			continue
		}
		candidate, err := nativeCandidateFromMetadata(adapter, path, path, *metadata, nil)
		if err != nil {
			return nil, err
		}
		if candidate != nil {
			candidates = append(candidates, *candidate)
		}
	}
	return candidates, nil
}
