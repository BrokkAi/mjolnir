// Port of the tests of mj-worker/src/relay/db/legacy_journal.rs.

package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: 97bd9199: a torn writer append previously aborted read-only attach replay.
func TestAReadOnlyReplayToleratesATornActiveTailAndServesTheNewestRecord(t *testing.T) {
	// An attach serving the hot segment can read it while the worker is
	// mid-append, catching a final record with no trailing newline. That
	// partial write must not fail the replay: every complete record —
	// including the most recent — has to be delivered, and the live file must
	// be left untouched for the writer to finish.
	temp := t.TempDir()
	path := filepath.Join(temp, core.RelayActiveSegment)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	previousDigest := core.RelayEventGenesisDigest
	for ordinal := uint64(1); ordinal <= 3; ordinal++ {
		event := journalTestSignedEvent(t, core.RelayEvent{
			Format:         core.RelayEventFormatV1,
			Ordinal:        ordinal,
			PreviousDigest: previousDigest,
			RecordedAtMs:   core.EpochMillis(),
			Observation:    core.RelayObservationWarning{Message: fmt.Sprintf("event %d", ordinal)},
		})
		previousDigest = event.Digest
		journalTestWriteEvent(t, file, event)
	}
	// A torn, in-flight fourth record: content began but the closing bytes
	// and newline are not on disk yet.
	if _, err := file.WriteString(`{"ordinal":4,"previous_digest":`); err != nil {
		t.Fatal(err)
	}
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
	file.Close()
	lenBefore := journalTestFileSize(t, path)

	var seen []uint64
	if err := journalTestVisitLegacy(path, &seen); err != nil {
		t.Fatalf("a read-only replay must tolerate a torn tail: %v", err)
	}
	if !slices.Equal(seen, []uint64{1, 2, 3}) {
		t.Fatalf("every complete record, including the most recent, must be served: %v", seen)
	}
	if size := journalTestFileSize(t, path); size != lenBefore {
		t.Fatalf("a read-only replay must not truncate the live segment: %d != %d", size, lenBefore)
	}
}

func journalTestVisitLegacy(path string, seen *[]uint64) error {
	return visitRelayJournalFile(path, func(event core.RelayEvent, _ int) (bool, error) {
		*seen = append(*seen, event.Ordinal)
		return false, nil
	})
}
