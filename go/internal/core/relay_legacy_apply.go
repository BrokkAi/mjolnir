// Port of mj-core/src/relay/legacy_apply.rs.
//
// Legacy event-sourced replay fold for migration, inspection, and parity
// tests.

package core

// ApplyRelayEvent folds one verified event into the snapshot: the stateful
// transition when the observation has one, then the frontier.
func ApplyRelayEvent(snapshot *RelaySnapshot, event *RelayEvent) error {
	return applyRelayEvent(snapshot, event, currentQueueRules)
}

// ApplyFileJournalEvent folds one verified event from a file journal, the
// format before the SQLite relay store. Every such journal was written by a
// worker that kept session mode changes outside the durable queue, so the
// fold keeps them there too; otherwise a queue clear or steer it recorded
// would not match the queue. Opening the relay afterwards adopts any that
// still wait.
func ApplyFileJournalEvent(snapshot *RelaySnapshot, event *RelayEvent) error {
	return applyRelayEvent(snapshot, event, fileJournalQueueRules)
}

func applyRelayEvent(snapshot *RelaySnapshot, event *RelayEvent, rules relayQueueRules) error {
	if err := ValidateRelayEvent(snapshot.LatestOrdinal, snapshot.LatestDigest, event); err != nil {
		return err
	}
	if stateful, ok := RelayObservationStateful(event.Observation); ok {
		if err := snapshot.applyStatefulObservation(stateful, event.Ordinal, event.RecordedAtMs, event.Digest, rules); err != nil {
			return err
		}
	}
	snapshot.AdvanceFrontier(event.Ordinal, event.Digest)
	return nil
}

// relayQueueRules is which commands a fold puts in the durable queue.
type relayQueueRules bool

const (
	currentQueueRules relayQueueRules = false
	// fileJournalQueueRules are the rules before #2935, when
	// SetSessionMode and RestoreExecutionMode were controls.
	fileJournalQueueRules relayQueueRules = true
)

func (rules relayQueueRules) isQueueEntry(command RelayCommand) bool {
	if rules == fileJournalQueueRules {
		switch command.(type) {
		case RelayCommandSetSessionMode, RelayCommandRestoreExecutionMode:
			return false
		default:
		}
	}
	return RelayCommandIsQueueEntry(command)
}
