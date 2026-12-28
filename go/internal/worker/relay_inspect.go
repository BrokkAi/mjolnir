// Port of mj-worker/src/relay/inspect.rs.
//
// Read stopped worker roots without upgrading or repairing their contents.

package worker

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// InspectRootInUseExitCode is the exit status of `worker inspect-root` for a
// root a live worker holds.
const InspectRootInUseExitCode = 42

// ErrInspectRootInUse: a live worker holds the root's lock.
var ErrInspectRootInUse = errors.New("root in use by a live worker")

// InspectUnsupportedError: the snapshot's schema is newer than this worker
// reads.
type InspectUnsupportedError struct {
	// Version is the snapshot's format_version, clamped to a u32.
	Version uint32
}

func (e InspectUnsupportedError) Error() string {
	return fmt.Sprintf("unsupported relay schema version %d", e.Version)
}

// inspectReceiptCheck is the answer to the "receipt-check" mode. Its fields
// are written in this order, as the Rust json! object keeps them.
type inspectReceiptCheck struct {
	Present         bool            `json:"present"`
	HandledCommands map[string]bool `json:"handled_commands"`
}

// inspectReceipt is one command receipt of the "summary" and "export-events"
// modes.
type inspectReceipt struct {
	AcceptedOrdinal uint64                   `json:"accepted_ordinal"`
	Outcome         core.RelayCommandOutcome `json:"outcome"`
}

type inspectSummary struct {
	NativeUseEvidence       *core.NativeSessionUseEvidence `json:"native_use_evidence"`
	Present                 bool                           `json:"present"`
	Execution               *core.RelayExecutionState      `json:"execution"`
	LatestOrdinal           uint64                         `json:"latest_ordinal"`
	NativeSessionID         *string                        `json:"native_session_id"`
	LocallyReportedFinishes []core.LocalFinishReceipt      `json:"locally_reported_finishes"`
	HandledCommands         map[string]inspectReceipt      `json:"handled_commands"`
	// Operational is what the worker would report of this state. What lived
	// only in its process, such as whether its harness was ready, is unset.
	Operational *core.RelayOperationalState `json:"operational"`
	// WorkerTimeMs is this host's clock at the answer. The times in the state
	// were recorded on it, and the controller's clock may differ.
	WorkerTimeMs int64 `json:"worker_time_ms"`
	// UnfinishedToolRequests counts the session's tool requests with an effect
	// that the daemon has not finished.
	UnfinishedToolRequests int `json:"unfinished_tool_requests"`
}

type inspectEvents struct {
	Present         bool                      `json:"present"`
	Events          []core.RelayEvent         `json:"events"`
	HandledCommands map[string]inspectReceipt `json:"handled_commands"`
}

// HasSavedClaudeJobs is whether Claude Code saved scheduled jobs in its launch
// directory. Only a confirmed absence is "no"; the schedule itself is not read.
func HasSavedClaudeJobs(directory string) (bool, error) {
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		return false, fmt.Errorf("cannot access Claude launch directory %q", directory)
	}
	_, err := os.Lstat(filepath.Join(directory, ".claude", "scheduled_tasks.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// InspectRoot reads the worker root and answers the mode as compact JSON: the
// "receipt-check" mode names which of ids the root has receipts for, "summary"
// the relay's state, and "export-events" its journal. A root with no durable
// relay artifact answers that nothing is present. It takes a shared lock on
// the root's worker.lock and writes nothing: a live worker holding the lock
// is ErrInspectRootInUse, and a snapshot newer than this worker reads is an
// InspectUnsupportedError.
func InspectRoot(root, mode string, ids []string) ([]byte, error) {
	// Controller callers hold WorkerPermit, excluding starts for the whole
	// read. A live-host script colliding with a worker holding this lock
	// fails.
	lock, err := os.Open(filepath.Join(root, "worker.lock"))
	switch {
	case err == nil:
		defer lock.Close() //nolint:errcheck // lock file opened read-only; nothing is written
		locked, err := rootOwnerTryLock(lock, true)
		if err != nil {
			return nil, err
		}
		if !locked {
			return nil, ErrInspectRootInUse
		}
	case errors.Is(err, fs.ErrNotExist):
		lock = nil
	default:
		return nil, err
	}
	image, err := inspectRelayLocked(root, mode, lock != nil)
	if err != nil {
		return nil, err
	}
	if image == nil {
		switch mode {
		case "receipt-check":
			handled := make(map[string]bool, len(ids))
			for _, id := range ids {
				handled[id] = false
			}
			return core.SerdeJSON(inspectReceiptCheck{Present: false, HandledCommands: handled})
		case "summary":
			return core.SerdeJSON(inspectSummary{HandledCommands: map[string]inspectReceipt{}, WorkerTimeMs: core.EpochMillis()})
		case "export-events":
			return core.SerdeJSON(inspectEvents{Events: []core.RelayEvent{}, HandledCommands: map[string]inspectReceipt{}})
		}
		return nil, fmt.Errorf("unknown inspect mode %s", mode)
	}
	snapshot, events := image.snapshot, image.events
	receipts := make(map[string]inspectReceipt, len(snapshot.HandledCommands))
	for id, receipt := range snapshot.HandledCommands {
		receipts[id] = inspectReceipt{AcceptedOrdinal: receipt.AcceptedOrdinal, Outcome: receipt.Outcome}
	}
	switch mode {
	case "receipt-check":
		handled := make(map[string]bool, len(ids))
		for _, id := range ids {
			_, ok := snapshot.HandledCommands[id]
			handled[id] = ok
		}
		return core.SerdeJSON(inspectReceiptCheck{Present: true, HandledCommands: handled})
	case "summary":
		execution, operational := snapshot.Execution, snapshot.OperationalState()
		queue, err := readQueueState(root)
		if err != nil {
			return nil, err
		}
		// A prompt dispatch can advance without a journal event or a
		// corresponding update to the native-use evidence.
		evidence := snapshot.NativeUseEvidence
		if evidence != nil && evidence.Usage == core.NativeSessionUseUnused {
			for _, dispatch := range snapshot.Dispatches {
				if dispatch.PromptMayHaveReachedAgent() {
					evidence.Usage = core.NativeSessionUseUnknown
					break
				}
			}
		}
		return core.SerdeJSON(inspectSummary{
			NativeUseEvidence:       evidence,
			Present:                 true,
			Execution:               &execution,
			LatestOrdinal:           snapshot.LatestOrdinal,
			NativeSessionID:         snapshot.NativeSessionID,
			LocallyReportedFinishes: snapshot.LocallyReportedFinishes,
			HandledCommands:         receipts,
			Operational:             &operational,
			UnfinishedToolRequests:  queue.unfinishedEffects(),
			WorkerTimeMs:            core.EpochMillis(),
		})
	case "export-events":
		return core.SerdeJSON(inspectEvents{Present: true, Events: events, HandledCommands: receipts})
	}
	return nil, fmt.Errorf("unknown inspect mode %s", mode)
}

func inspectRelayLocked(root, mode string, locked bool) (*relayInspectImage, error) {
	present := false
	for _, name := range core.RelayRootDurableArtifacts {
		_, err := os.Stat(filepath.Join(root, name))
		switch {
		case err == nil:
			present = true
		case errors.Is(err, fs.ErrNotExist):
		default:
			return nil, fmt.Errorf("inspect relay artifacts: %w", err)
		}
	}
	if !present {
		return nil, nil
	}
	// Without an existing lock file a concurrent uncoordinated worker could
	// create one while we read. Do not create files in an inspected root.
	if !locked {
		return nil, errors.New("worker lock missing for existing relay")
	}
	image, err := relayDBInspectReadOnly(root, mode == "export-events")
	if err != nil || image != nil {
		return image, err
	}
	snapshot, events, err := inspectLegacyRoot(root, mode)
	if err != nil {
		return nil, err
	}
	return &relayInspectImage{snapshot: snapshot, events: events}, nil
}

// inspectLegacyRoot reads the snapshot and the journal a root holds when it
// has no relay database that stands for its state: the snapshot as the last
// worker saved it, with the journal events newer than it applied.
func inspectLegacyRoot(root, mode string) (core.RelaySnapshot, []core.RelayEvent, error) {
	state, err := os.ReadFile(filepath.Join(root, core.RelayStateFile))
	if err != nil {
		return core.RelaySnapshot{}, nil, fmt.Errorf("read relay snapshot: %w", err)
	}
	header, err := jsonvalue.Parse(state)
	if err != nil {
		return core.RelaySnapshot{}, nil, fmt.Errorf("parse relay snapshot header: %w", err)
	}
	var version uint64
	if object, ok := header.(jsonvalue.Object); ok {
		if value, found := object.Get("format_version"); found {
			switch number := value.(type) {
			case int64:
				if number >= 0 {
					version = uint64(number)
				}
			case uint64:
				version = number
			}
		}
	}
	if version > uint64(core.RelayStateVersion) {
		return core.RelaySnapshot{}, nil, InspectUnsupportedError{Version: uint32(min(version, uint64(^uint32(0))))}
	}
	var snapshot core.RelaySnapshot
	if err := json.Unmarshal(state, &snapshot); err != nil {
		return core.RelaySnapshot{}, nil, fmt.Errorf("parse relay snapshot: %w", err)
	}
	// The receipt and summary modes need only what the snapshot has not
	// absorbed, so they read no sealed segment that ends before it and keep
	// no event before its frontier. Exporting the events needs them all.
	var tailOnly bool
	switch mode {
	case "receipt-check", "summary":
		tailOnly = true
	case "export-events":
	default:
		return core.RelaySnapshot{}, nil, fmt.Errorf("unknown inspect mode %s", mode)
	}
	var events []core.RelayEvent
	journal := filepath.Join(root, core.RelayJournalDir)
	entries, err := os.ReadDir(journal)
	switch {
	case err == nil:
		for _, entry := range entries {
			path := filepath.Join(journal, entry.Name())
			isActive := entry.Name() == core.RelayActiveSegment
			isSealed := filepath.Ext(path) == ".gz"
			if isSealed && tailOnly {
				span, err := sealedRelayJournalMetadata(path)
				if err != nil {
					return core.RelaySnapshot{}, nil, err
				}
				if span.fileLastOrdinal < snapshot.LatestOrdinal {
					continue
				}
			}
			if !isActive && !isSealed {
				continue
			}
			if err := visitRelayJournalFile(path, func(event core.RelayEvent, _ int) (bool, error) {
				if !tailOnly || event.Ordinal >= snapshot.LatestOrdinal {
					events = append(events, event)
				}
				return false, nil
			}); err != nil {
				return core.RelaySnapshot{}, nil, err
			}
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return core.RelaySnapshot{}, nil, err
	}
	slices.SortStableFunc(events, func(a, b core.RelayEvent) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	deduped := make([]core.RelayEvent, 0, len(events))
	for _, event := range events {
		if count := len(deduped); count > 0 && deduped[count-1].Ordinal == event.Ordinal {
			if deduped[count-1].Digest != event.Digest {
				return core.RelaySnapshot{}, nil, fmt.Errorf("conflicting relay journal records at ordinal %d", event.Ordinal)
			}
			continue
		}
		deduped = append(deduped, event)
	}
	events = deduped
	for index := range events {
		event := &events[index]
		if err := core.ValidateRelayEventSelf(event); err != nil {
			return core.RelaySnapshot{}, nil, err
		}
		if event.Ordinal == snapshot.LatestOrdinal && event.Digest != snapshot.LatestDigest {
			return core.RelaySnapshot{}, nil, fmt.Errorf("relay journal conflicts with snapshot at ordinal %d", event.Ordinal)
		}
		if event.Ordinal > snapshot.LatestOrdinal {
			if err := core.ValidateRelayEvent(snapshot.LatestOrdinal, snapshot.LatestDigest, event); err != nil {
				return core.RelaySnapshot{}, nil, err
			}
			if err := core.ApplyFileJournalEvent(&snapshot, event); err != nil {
				return core.RelaySnapshot{}, nil, err
			}
			snapshot.LatestOrdinal = event.Ordinal
			snapshot.LatestDigest = event.Digest
		}
	}
	return snapshot, events, nil
}
