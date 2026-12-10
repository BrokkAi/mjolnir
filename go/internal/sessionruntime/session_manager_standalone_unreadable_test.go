//go:build unix

// Milestone 1 of .agents/plans/replace-unverifiable-workers.md (part C):
// a daemon attached to a Go worker whose newest journal event fails the
// worker's own digest check (the synthetic Rust-float fixture below stands
// in for the owner's event 5236) steps past the damage from a live
// baseline cut instead of repairing from below it forever.

package sessionruntime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// unreadableHistoryPeer serves a real DurableRelay over a duplex client,
// answering live-baseline downloads itself: the in-process Handle path
// refuses those ("requires its owning connection"), while the real worker
// runtime holds BeginLiveBaseline until the worker is quiescent, streaming
// Waiting payloads naming its blockers. The peer mirrors that runtime:
// when LiveSessionBaseline refuses, it answers Begin with one Waiting
// payload naming a blocker and then serves the client's next request —
// the cut cancels its attempt on that first Waiting, exactly as it
// abandons a real worker's held wait.
func unreadableHistoryPeer(t *testing.T, relay *lockedRelay) (*RelayClient, <-chan struct{}) {
	t.Helper()
	controller, peerConn := bufferedDuplex(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reader := bufio.NewReader(peerConn)
		var download *core.FrozenSnapshotDownload
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var request core.RelayRequestEnvelope
			if err := json.Unmarshal(line, &request); err != nil {
				t.Errorf("decode relay request: %v", err)
				return
			}
			relay.mu.Lock()
			var response core.RelayResponseEnvelope
			ok := func(payload core.RelayResponsePayload) {
				response = core.RelayResponseEnvelope{
					RequestID:       request.RequestID,
					ProtocolVersion: request.ProtocolVersion,
					Body:            core.RelayResponseBodyOk{Payload: payload},
				}
			}
			switch req := request.Request.(type) {
			case core.RelayRequestBeginLiveBaseline:
				_ = req
				cut, err := relay.relay.LiveSessionBaseline()
				if err != nil {
					// Busy, as a real worker's held wait reports it: one
					// Waiting payload naming a blocker, then this peer
					// serves whatever request comes next on the wire.
					ok(core.RelayResponsePayloadLiveBaselineWaiting{Blockers: []string{"the worker's current turn to finish"}})
					break
				}
				payload, err := core.LiveBaselineReply(request.Request, &cut, &download, request.RequestID, request.ProtocolVersion)
				if err != nil {
					response = core.RelayResponseEnvelope{
						RequestID:       request.RequestID,
						ProtocolVersion: request.ProtocolVersion,
						Body:            core.RelayResponseBodyError{Error: core.NewRelayProtocolError(core.RelayErrorCodeInvalidRequest, err.Error(), false, nil)},
					}
					break
				}
				ok(payload)
			case core.RelayRequestReadLiveBaselinePage, core.RelayRequestAbortLiveBaseline:
				payload, err := core.LiveBaselineReply(request.Request, nil, &download, request.RequestID, request.ProtocolVersion)
				if err != nil {
					response = core.RelayResponseEnvelope{
						RequestID:       request.RequestID,
						ProtocolVersion: request.ProtocolVersion,
						Body:            core.RelayResponseBodyError{Error: core.NewRelayProtocolError(core.RelayErrorCodeInvalidRequest, err.Error(), false, nil)},
					}
					break
				}
				ok(payload)
			case core.RelayRequestSetOperatorAway:
				ok(core.RelayResponsePayloadStatus{State: relay.relay.OperationalState()})
			default:
				response = relay.relay.Handle(request)
			}
			relay.mu.Unlock()
			if err := core.WriteRelayFrame(peerConn, response); err != nil {
				return
			}
		}
	}()
	return duplexRelayClient(controller, core.LeasedRelaySession), done
}

func recordRelayObservation(t *testing.T, relay *lockedRelay, observation core.RelayObservation) uint64 {
	t.Helper()
	relay.mu.Lock()
	defer relay.mu.Unlock()
	ordinal, err := relay.relay.RecordObservation(observation)
	if err != nil {
		t.Fatal(err)
	}
	return ordinal
}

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
// cursor now refuses with the unreadable_history flag.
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
	if !isDetail || !detail.UnreadableHistory || detail.EarliestAvailable != ordinal {
		t.Fatalf("fixture refusal detail = %#v", failure.Error.Detail)
	}
	return digest
}

func openUnreadableHistoryConnection(t *testing.T, locked *lockedRelay, root string) *StandaloneSession {
	t.Helper()
	client, _ := unreadableHistoryPeer(t, locked)
	target := LeasedRelayTarget(root)
	connection, err := connectStandaloneInner(context.Background(), &target, client, nil)
	if err != nil {
		t.Fatalf("connect to the unreadable-history relay: %v", err)
	}
	t.Cleanup(connection.Close)
	return connection
}

func skippedNotice(t *testing.T, items []*core.TranscriptItem) *core.TranscriptItem {
	t.Helper()
	for _, item := range items {
		if len(item.StableID) >= len("system:unreadable-history-skipped:") &&
			item.StableID[:len("system:unreadable-history-skipped:")] == "system:unreadable-history-skipped:" {
			return item
		}
	}
	t.Fatalf("no skipped-events notice in %d items", len(items))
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

// A daemon synced to the event before the damage cuts past the unreadable
// event from the worker's live baseline: the cursor lands on the worker
// frontier, the earlier transcript survives, the notice names the skipped
// ordinal, and a second sync is a no-op.
func TestSyncCutsPastUnreadableHistory(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_UNREADABLE_HISTORY_CUT_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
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
	if _, err := opened.RecordObservation(core.RelayObservationWarning{Message: "before damage"}); err != nil {
		t.Fatal(err)
	}
	recordRelayObservation(t, locked, core.RelayObservationWarning{Message: "second event"})
	connection := openUnreadableHistoryConnection(t, locked, root)
	if connection.Materialized.AppliedEventOrdinal != 2 {
		t.Fatalf("connected at ordinal %d, want 2", connection.Materialized.AppliedEventOrdinal)
	}
	previousDigest := connection.Materialized.AppliedEventDigest
	recordRelayObservation(t, locked, core.RelayObservationWarning{Message: "placeholder"})
	digest := rewriteLockedRelayEvent(t, locked, root, 3, previousDigest)

	changed, err := connection.SyncInPlace(ctx)
	if err != nil {
		t.Fatalf("sync past unreadable history: %v", err)
	}
	if !changed {
		t.Fatal("the cut sync must report a change")
	}
	if connection.Materialized.AppliedEventOrdinal != 3 || connection.Materialized.AppliedEventDigest != digest {
		t.Fatalf("projection cursor = %d/%s, want 3/%s", connection.Materialized.AppliedEventOrdinal, connection.Materialized.AppliedEventDigest, digest)
	}
	stored, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || stored == nil {
		t.Fatalf("load stored projection: %v, %v", stored, err)
	}
	notice := skippedNotice(t, stored.Transcript)
	if notice.StableID != "system:unreadable-history-skipped:3-3" || notice.Position != 3 {
		t.Fatalf("notice = %+v", notice)
	}
	if text := systemItemText(t, notice); text != "1 event (3) could not be verified and was skipped" {
		t.Fatalf("notice text = %q", text)
	}
	kept := false
	for _, item := range stored.Transcript {
		if text, ok := item.Body.(core.TranscriptBodySystem); ok && text.Text == "warning: before damage" {
			kept = true
		}
	}
	if !kept {
		t.Fatal("the pre-damage transcript item was not kept")
	}
	changed, err = connection.SyncInPlace(ctx)
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if changed {
		t.Fatal("a second sync after the cut must be a no-op")
	}
}

// While the worker still owns a running turn the cut waits: sync returns
// UnreadableHistoryAwaitingIdle and the stored projection is untouched.
// Once the turn completes, the same sync lands the cut, closes the turn
// the projection still showed active, and names the whole skipped range.
func TestUnreadableHistoryCutWaitsForIdleAndClosesActiveTurn(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_UNREADABLE_HISTORY_BUSY_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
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
	recordRelayObservation(t, locked, core.RelayObservationWarning{Message: "before damage"})
	recordRelayObservation(t, locked, core.RelayObservationWarning{Message: "second event"})
	prompt := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{
		Kind: acpschema.ContentBlockKindText,
		Text: &acpschema.TextContent{Text: "work"},
	}}}
	recordRelayObservation(t, locked, core.RelayObservationCommandQueued{CommandID: "busy-prompt", Command: prompt, CreatedAtMs: 10})
	recordRelayObservation(t, locked, core.RelayObservationCommandStarted{CommandID: "busy-prompt", StartedAtMs: 11})
	connection := openUnreadableHistoryConnection(t, locked, root)
	if connection.Materialized.AppliedEventOrdinal != 4 {
		t.Fatalf("connected at ordinal %d, want 4", connection.Materialized.AppliedEventOrdinal)
	}
	if connection.Materialized.ActiveTurn == nil || connection.Materialized.ActiveTurn.CommandID != "busy-prompt" {
		t.Fatalf("active turn = %+v, want busy-prompt", connection.Materialized.ActiveTurn)
	}
	previousDigest := connection.Materialized.AppliedEventDigest
	recordRelayObservation(t, locked, core.RelayObservationWarning{Message: "placeholder"})
	rewriteLockedRelayEvent(t, locked, root, 5, previousDigest)

	_, err = connection.SyncInPlace(ctx)
	var awaiting UnreadableHistoryAwaitingIdle
	if !errors.As(err, &awaiting) {
		t.Fatalf("busy sync error = %v, want UnreadableHistoryAwaitingIdle", err)
	}
	if !strings.Contains(awaiting.Error(), "the worker's current turn to finish") {
		t.Fatalf("awaiting-idle error = %q, want the worker's named blocker", awaiting.Error())
	}
	stored, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || stored == nil || stored.AppliedEventOrdinal != 4 {
		t.Fatalf("busy sync rewrote the projection: %+v, %v", stored, err)
	}

	kind := core.RelayCommandKindPrompt
	recordRelayObservation(t, locked, core.RelayObservationCommandCompleted{
		CommandID: "busy-prompt",
		Command:   &kind,
		Outcome:   core.RelayCommandOutcomePrompt{StopReason: "end_turn"},
	})
	locked.mu.Lock()
	frontierDigest := locked.relay.LatestDigest()
	locked.mu.Unlock()

	// The cancelled baseline attempt abandons the client that carried it
	// (in production that is the disposable bulk client; this duplex
	// client has no separate bulk connection, so it shares the fate).
	// The actor drops such a connection and reconnects, so the idle retry
	// arrives on a fresh connection here.
	reconnected := openUnreadableHistoryConnection(t, locked, root)
	connection = reconnected
	if connection.Materialized.AppliedEventOrdinal != 6 || connection.Materialized.AppliedEventDigest != frontierDigest {
		t.Fatalf("projection cursor = %d/%s, want 6/%s", connection.Materialized.AppliedEventOrdinal, connection.Materialized.AppliedEventDigest, frontierDigest)
	}
	if connection.Materialized.ActiveTurn != nil {
		t.Fatalf("active turn = %+v, want closed", connection.Materialized.ActiveTurn)
	}
	outcome := connection.Materialized.LastTurnOutcome
	if outcome == nil || outcome.CommandID != "busy-prompt" || outcome.CompletedOrdinal != 6 {
		t.Fatalf("turn outcome = %+v, want busy-prompt interrupted at 6", outcome)
	}
	if interrupted, ok := outcome.Outcome.(core.TurnOutcomeKindInterrupted); !ok {
		t.Fatalf("turn outcome kind = %#v, want interrupted", outcome.Outcome)
	} else if interrupted.Message != "outcome unknown: the turn's completion was among the skipped events" {
		t.Fatalf("turn outcome message = %q, want the unknown-outcome wording", interrupted.Message)
	}
	stored, err = store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil || stored == nil {
		t.Fatalf("load stored projection: %v, %v", stored, err)
	}
	notice := skippedNotice(t, stored.Transcript)
	if notice.StableID != "system:unreadable-history-skipped:5-6" || notice.Position != 6 {
		t.Fatalf("notice = %+v", notice)
	}
	if text := systemItemText(t, notice); text != "2 events (5\u20136) could not be verified and were skipped" {
		t.Fatalf("notice text = %q", text)
	}
}
