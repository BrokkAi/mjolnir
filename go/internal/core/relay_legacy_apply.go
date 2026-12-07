// Port of mj-core/src/relay/legacy_apply.rs.
//
// Legacy event-sourced replay fold for migration, inspection, and parity
// tests.

package core

// ApplyRelayEvent folds one verified event into the snapshot: the stateful
// transition when the observation has one, then the frontier.
func ApplyRelayEvent(snapshot *RelaySnapshot, event *RelayEvent) error {
	if err := ValidateRelayEvent(snapshot.LatestOrdinal, snapshot.LatestDigest, event); err != nil {
		return err
	}
	if stateful, ok := RelayObservationStateful(event.Observation); ok {
		if err := snapshot.ApplyStatefulObservation(stateful, event.Ordinal, event.RecordedAtMs, event.Digest); err != nil {
			return err
		}
	}
	snapshot.AdvanceFrontier(event.Ordinal, event.Digest)
	return nil
}
