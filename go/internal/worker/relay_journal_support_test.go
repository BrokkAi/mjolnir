// Port of the #[cfg(test)] items of mj-worker/src/relay/journal.rs.

package worker

import (
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// openOwnerOnly is Rust's owner_only_create_options: journal segments hold
// the full session transcript; create them owner-only the way credentials and
// checkpoint archives are created. The mode applies on Unix; Windows ignores
// it as Rust does.
func openOwnerOnly(path string, flag int) (*os.File, error) {
	return os.OpenFile(path, flag, 0o600)
}

// createOwnerOnlyEmpty creates (or truncates) path owner-only and syncs it,
// as Rust's owner_only_create_options().create(true).truncate(true)
// .write(true) followed by sync_all does.
func createOwnerOnlyEmpty(path string) error {
	file, err := openOwnerOnly(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// persistRelaySnapshot persists the snapshot without ever recreating the
// worker root. Session teardown deletes that directory while this daemon may
// still be alive, and a recreated root holding only a snapshot cannot be
// reopened: its frontier would run ahead of a journal that no longer exists.
func persistRelaySnapshot(root string, snapshot *core.RelaySnapshot) error {
	body, err := workerRuntimeMarshalJSON(snapshot)
	if err != nil {
		return err
	}
	return core.AtomicWriteExisting(filepath.Join(root, core.RelayStateFile), body)
}

func sealActiveRelaySegment(journal string, metadata *RelayJournalSpan) error {
	active := filepath.Join(journal, core.RelayActiveSegment)
	sealedName := fmt.Sprintf("segment-%020d-%020d.jsonl.gz", metadata.fileFirstOrdinal, metadata.fileLastOrdinal)
	temporary := filepath.Join(journal, sealedName+".new")
	destination := filepath.Join(journal, sealedName)
	file, err := openOwnerOnly(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		return err
	}
	encoder := gzip.NewWriter(file)
	_, err = visitRelayJournalFile(active, JournalReadModeStrict, func(event core.RelayEvent, _ int) (bool, error) {
		encoded, err := workerRuntimeMarshalJSON(event)
		if err != nil {
			return false, err
		}
		if _, err := encoder.Write(append(encoded, '\n')); err != nil {
			return false, err
		}
		return false, nil
	})
	if err == nil {
		err = encoder.Close()
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(temporary, destination); err != nil {
		return err
	}
	// The sealed copy must be durable before the active segment is replaced.
	if err := core.SyncDirectory(journal); err != nil {
		return err
	}

	replacement := filepath.Join(journal, "active.jsonl.new")
	if err := createOwnerOnlyEmpty(replacement); err != nil {
		return err
	}
	if err := os.Rename(replacement, active); err != nil {
		return err
	}
	// From this point the live active path is empty. Publish the sealed path
	// in memory before the final directory sync so even a reported sync error
	// cannot make a subsequent retry append against stale file metadata.
	metadata.path = destination
	return core.SyncDirectory(journal)
}

func inspectRelayJournalFile(path string, repairPartialTail bool) (*RelayJournalSpan, error) {
	var first, previous *core.RelayEvent
	mode := JournalReadModeStrict
	if repairPartialTail {
		mode = JournalReadModeRepairTail
	}
	_, err := visitRelayJournalFile(path, mode, func(event core.RelayEvent, encodedLen int) (bool, error) {
		if err := core.EnsureByteBudget(encodedLen, core.RelayEventByteBudget, "relay event"); err != nil {
			return false, err
		}
		if previous != nil {
			if err := core.ValidateRelayEvent(previous.Ordinal, previous.Digest, &event); err != nil {
				return false, fmt.Errorf("validate relay journal %s: %w", path, err)
			}
		} else {
			if err := core.ValidateRelayEventSelf(&event); err != nil {
				return false, fmt.Errorf("validate relay journal %s: %w", path, err)
			}
			firstEvent := event
			first = &firstEvent
		}
		previous = &event
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if first == nil || previous == nil {
		return nil, nil
	}
	return &RelayJournalSpan{
		path:             path,
		fileFirstOrdinal: first.Ordinal,
		fileLastOrdinal:  previous.Ordinal,
	}, nil
}
