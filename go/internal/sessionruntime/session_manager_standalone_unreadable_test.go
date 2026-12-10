//go:build unix

// Part C of .agents/plans/replace-unverifiable-workers.md (narrow skip):
// a daemon synced to the event before the damage, attached to a real Go
// DurableRelay whose next event fails the worker's own digest check (the
// synthetic Rust-float fixture below stands in for the owner's event
// 5236), tombstones exactly that event through the normal projection
// path and then applies the following events normally.

package sessionruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// rustFloatDecimal is how Go encodes the fixture's quota probability;
// rustFloatExponent is how Rust encoded it in the incident journal. The
// two texts decode to the same float, so only a digest computed over the
// exponent text (as Rust computed it) fails Go's self-check.
const (
	rustFloatDecimal  = "0.000006640116052643908"
	rustFloatExponent = "6.640116052643908e-6"
)

func rustFloatAssessmentObservation() core.RelayObservationTurnAssessmentUpdated {
	assessment := core.TurnAssessmentPending("turn-1", 2, 1000, core.CompletionEvidenceBounded("end_turn", nil))
	quota := 6.640116052643908e-06
	assessment.Glide = &core.Probabilities{
		Input:          core.Distribution[core.Input]{Probabilities: core.Input{None: 1}},
		Failure:        core.Distribution[core.Failure]{Probabilities: core.Failure{None: 1 - quota, Quota: quota}},
		Work:           core.Distribution[core.Work]{Probabilities: core.Work{Finished: 1}},
		Background:     core.Distribution[core.Background]{Probabilities: core.Background{Unneeded: 1}},
		TurnState:      core.Distribution[core.TurnState]{Probabilities: core.TurnState{Finished: 1}},
		PermissionVeto: core.Distribution[core.PermissionVeto]{Probabilities: core.PermissionVeto{NoRequest: 1}},
	}
	return core.RelayObservationTurnAssessmentUpdated{Assessment: assessment}
}

// rewriteRelayEventAsRustFloat rewrites one outbox row (the relay must be
// shut down) as a Rust-written event: the assessment observation with the
// quota probability in exponent text, and the digest recomputed over the
// rewritten digest-payload bytes in the same domain and layout as
// core.RelayEventDigest. The snapshot frontier digest moves with it, as a
// Rust-written journal's snapshot would record it. Returns the rewritten
// digest.
func rewriteRelayEventAsRustFloat(t *testing.T, root string, ordinal uint64) string {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(root, core.RelayDBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var payload []byte
	if err := db.QueryRow("SELECT payload FROM outbox_events WHERE ordinal=?1", ordinal).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var event core.RelayEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		t.Fatal(err)
	}
	event.Observation = rustFloatAssessmentObservation()
	event.Digest = ""
	decimal, err := core.SerdeJSON(&event)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(decimal, []byte(rustFloatDecimal)) {
		t.Fatalf("fixture float is not in Go decimal form: %s", decimal)
	}
	var digestPayload []byte
	var domain []byte
	switch event.Format {
	case core.RelayEventFormatV2:
		mirror := struct {
			Ordinal      uint64  `json:"ordinal"`
			RecordedAtMs int64   `json:"recorded_at_ms"`
			CommandID    *string `json:"command_id,omitempty"`
			Observation  any     `json:"observation"`
		}{Ordinal: event.Ordinal, RecordedAtMs: event.RecordedAtMs, CommandID: event.CommandID, Observation: event.Observation}
		digestPayload, err = core.SerdeJSON(mirror)
		domain = core.RelayEventDigestDomainV2
	case core.RelayEventFormatV1:
		mirror := struct {
			Ordinal        uint64  `json:"ordinal"`
			PreviousDigest string  `json:"previous_digest"`
			RecordedAtMs   int64   `json:"recorded_at_ms"`
			CommandID      *string `json:"command_id,omitempty"`
			Observation    any     `json:"observation"`
		}{Ordinal: event.Ordinal, PreviousDigest: event.PreviousDigest, RecordedAtMs: event.RecordedAtMs, CommandID: event.CommandID, Observation: event.Observation}
		digestPayload, err = core.SerdeJSON(mirror)
		domain = core.RelayEventDigestDomain
	default:
		t.Fatalf("unexpected fixture format %d", event.Format)
	}
	if err != nil {
		t.Fatal(err)
	}
	rewritten := bytes.Replace(digestPayload, []byte(rustFloatDecimal), []byte(rustFloatExponent), 1)
	if bytes.Equal(rewritten, digestPayload) {
		t.Fatalf("digest payload carries no decimal float to rewrite: %s", digestPayload)
	}
	h := sha256.New()
	h.Write(domain)
	h.Write(rewritten)
	digest := core.LowerHex(h.Sum(nil))
	// The fixture fails Go's self-check exactly as the incident event did.
	event.Digest = digest
	if err := core.ValidateRelayEventSelf(&event); err == nil {
		t.Fatal("rewritten fixture passes Go self-validation")
	}
	final, err := core.SerdeJSON(&event)
	if err != nil {
		t.Fatal(err)
	}
	final = bytes.Replace(final, []byte(rustFloatDecimal), []byte(rustFloatExponent), 1)
	if _, err := db.Exec("UPDATE outbox_events SET payload=?1, digest=?2 WHERE ordinal=?3", final, digest, ordinal); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE meta SET latest_digest=?1 WHERE id=1", digest); err != nil {
		t.Fatal(err)
	}
	return digest
}

// rewriteLockedRelayEvent shuts the shared relay down, rewrites the event
// as the Rust-float fixture, reopens the same root, swaps it into the
// locked relay the peer serves, and proves an attach from the previous
// cursor now refuses with the unreadable_history flag naming the damaged
// event itself. Returns the damaged event's stored digest.
func rewriteLockedRelayEvent(t *testing.T, relay *lockedRelay, root string, ordinal uint64, previousDigest string) string {
	t.Helper()
	relay.mu.Lock()
	relay.relay.Shutdown()
	relay.mu.Unlock()
	digest := rewriteRelayEventAsRustFloat(t, root, ordinal)
	reopened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	relay.mu.Lock()
	relay.relay = reopened
	relay.mu.Unlock()
	if reopened.LatestOrdinal() != ordinal || reopened.LatestDigest() != digest {
		t.Fatalf("reopened frontier = %d/%s, want %d/%s", reopened.LatestOrdinal(), reopened.LatestDigest(), ordinal, digest)
	}
	response := reopened.Handle(core.RelayRequestEnvelope{
		RequestID:       "fixture-check",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestAttach{AfterOrdinal: ordinal - 1, AfterDigest: previousDigest},
	})
	failure, isError := response.Body.(core.RelayResponseBodyError)
	if !isError || failure.Error.Code != core.RelayErrorCodeDesynchronized {
		t.Fatalf("fixture attach = %#v, want a Desynchronized refusal", response.Body)
	}
	detail, isDetail := failure.Error.Detail.(core.RelayErrorDetailDesynchronized)
	if !isDetail || !detail.UnreadableHistory || detail.EarliestAvailable != ordinal || detail.EarliestDigest != digest {
		t.Fatalf("fixture refusal detail = %#v, want unreadable event %d at its stored digest", failure.Error.Detail, ordinal)
	}
	return digest
}

func openSkippedHistoryConnection(t *testing.T, locked *lockedRelay, root string) *StandaloneSession {
	t.Helper()
	client, _ := relayRecordingPeer(t, locked, nil, nil)
	target := LeasedRelayTarget(root)
	connection, err := connectStandaloneInner(context.Background(), &target, client, nil)
	if err != nil {
		t.Fatalf("connect to the unreadable-history relay: %v", err)
	}
	t.Cleanup(connection.Close)
	return connection
}

// setupSkippedHistorySession installs an isolated store and a real relay
// with two readable warning events, and connects a daemon session synced
// to ordinal 2.
func setupSkippedHistorySession(t *testing.T) (context.Context, *lockedRelay, string, *StandaloneSession) {
	t.Helper()
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() { _ = writer.Shutdown() })
	RegisterLeasedRelaySession()
	empty := core.MaterializedSessionEmpty(core.LeasedRelaySession)
	if err := store.SaveMaterializedSession(&empty); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	locked := &lockedRelay{relay: opened}
	locked.record(t, "before damage")
	locked.record(t, "second event")
	connection := openSkippedHistoryConnection(t, locked, root)
	if connection.Materialized.AppliedEventOrdinal != 2 {
		t.Fatalf("connected at ordinal %d, want 2", connection.Materialized.AppliedEventOrdinal)
	}
	return context.Background(), locked, root, connection
}

func skippedNotice(t *testing.T, items []*core.TranscriptItem, ordinal uint64) *core.TranscriptItem {
	t.Helper()
	wantID := fmt.Sprintf("system:unreadable-history-skipped:%d", ordinal)
	for _, item := range items {
		if item.StableID == wantID {
			return item
		}
	}
	t.Fatalf("no skipped-events notice for event %d in %d items", ordinal, len(items))
	return nil
}

func systemItemText(t *testing.T, item *core.TranscriptItem) string {
	t.Helper()
	body, ok := item.Body.(core.TranscriptBodySystem)
	if !ok {
		t.Fatalf("item %s body = %#v, want system", item.StableID, item.Body)
	}
	return body.Text
}

func hasSystemText(items []*core.TranscriptItem, text string) bool {
	for _, item := range items {
		if body, ok := item.Body.(core.TranscriptBodySystem); ok && body.Text == text {
			return true
		}
	}
	return false
}

func relayFrontierLocked(t *testing.T, locked *lockedRelay) (uint64, string, uint64) {
	t.Helper()
	locked.mu.Lock()
	defer locked.mu.Unlock()
	return locked.relay.LatestOrdinal(), locked.relay.LatestDigest(), locked.relay.AcknowledgedThrough()
}

// A daemon synced to event 2 steps over unreadable event 3 with a visible
// notice, applies the normal event 4 after it in the same sync, and acks
// the frontier; a second sync is a no-op.
func TestSyncSkipsUnreadableHistoryEvent(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_UNREADABLE_HISTORY_SKIP_CHILD") {
		return
	}
	ctx, locked, root, connection := setupSkippedHistorySession(t)
	previousDigest := connection.Materialized.AppliedEventDigest
	locked.record(t, "placeholder")
	digest := rewriteLockedRelayEvent(t, locked, root, 3, previousDigest)
	locked.record(t, "after damage")
	frontierOrdinal, frontierDigest, _ := relayFrontierLocked(t, locked)
	if frontierOrdinal != 4 || frontierDigest == digest {
		t.Fatalf("frontier = %d/%s, want the normal event 4 past damaged digest %s", frontierOrdinal, frontierDigest, digest)
	}

	changed, err := connection.SyncInPlace(ctx)
	if err != nil {
		t.Fatalf("sync past unreadable history: %v", err)
	}
	if !changed {
		t.Fatal("the skip sync must report a change")
	}
	if connection.Materialized.AppliedEventOrdinal != 4 || connection.Materialized.AppliedEventDigest != frontierDigest {
		t.Fatalf("projection cursor = %d/%s, want 4/%s", connection.Materialized.AppliedEventOrdinal, connection.Materialized.AppliedEventDigest, frontierDigest)
	}
	stored, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || stored == nil {
		t.Fatalf("load stored projection: %v, %v", stored, err)
	}
	notice := skippedNotice(t, stored.Transcript, 3)
	if notice.Position != 3 {
		t.Fatalf("notice = %+v, want position 3", notice)
	}
	if text := systemItemText(t, notice); text != "1 event (3) could not be verified and was skipped" {
		t.Fatalf("notice text = %q", text)
	}
	if !hasSystemText(stored.Transcript, "warning: before damage") {
		t.Fatal("the pre-damage transcript item was not kept")
	}
	if !hasSystemText(stored.Transcript, "warning: after damage") {
		t.Fatal("the post-damage event was not applied")
	}
	if _, _, acknowledged := relayFrontierLocked(t, locked); acknowledged != 4 {
		t.Fatalf("worker acknowledged through %d, want 4 (normal ack path)", acknowledged)
	}

	changed, err = connection.SyncInPlace(ctx)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if changed {
		t.Fatal("a second sync after the skip must be a no-op")
	}
}

// Several damaged events in a row are skipped one per sync-loop iteration,
// each with its own notice, and the readable event after them applies.
func TestSyncSkipsConsecutiveUnreadableHistoryEvents(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_UNREADABLE_HISTORY_SKIP_CONSECUTIVE_CHILD") {
		return
	}
	ctx, locked, root, connection := setupSkippedHistorySession(t)
	previousDigest := connection.Materialized.AppliedEventDigest
	locked.record(t, "placeholder")
	digest3 := rewriteLockedRelayEvent(t, locked, root, 3, previousDigest)
	locked.record(t, "placeholder")
	rewriteLockedRelayEvent(t, locked, root, 4, digest3)
	locked.record(t, "after damage")
	frontierOrdinal, frontierDigest, _ := relayFrontierLocked(t, locked)
	if frontierOrdinal != 5 {
		t.Fatalf("frontier = %d, want 5", frontierOrdinal)
	}

	changed, err := connection.SyncInPlace(ctx)
	if err != nil {
		t.Fatalf("sync past consecutive unreadable history: %v", err)
	}
	if !changed {
		t.Fatal("the skip sync must report a change")
	}
	if connection.Materialized.AppliedEventOrdinal != 5 || connection.Materialized.AppliedEventDigest != frontierDigest {
		t.Fatalf("projection cursor = %d/%s, want 5/%s", connection.Materialized.AppliedEventOrdinal, connection.Materialized.AppliedEventDigest, frontierDigest)
	}
	stored, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || stored == nil {
		t.Fatalf("load stored projection: %v, %v", stored, err)
	}
	for _, ordinal := range []uint64{3, 4} {
		notice := skippedNotice(t, stored.Transcript, ordinal)
		want := fmt.Sprintf("1 event (%d) could not be verified and was skipped", ordinal)
		if notice.Position != ordinal || systemItemText(t, notice) != want {
			t.Fatalf("notice %d = %+v %q, want position %d text %q", ordinal, notice, systemItemText(t, notice), ordinal, want)
		}
	}
	if !hasSystemText(stored.Transcript, "warning: after damage") {
		t.Fatal("the post-damage event was not applied")
	}
	if _, _, acknowledged := relayFrontierLocked(t, locked); acknowledged != 5 {
		t.Fatalf("worker acknowledged through %d, want 5", acknowledged)
	}

	changed, err = connection.SyncInPlace(ctx)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if changed {
		t.Fatal("a second sync after the skips must be a no-op")
	}
}
