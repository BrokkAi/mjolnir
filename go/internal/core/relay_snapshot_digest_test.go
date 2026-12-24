// Port of the tests in mj-core/src/relay/snapshot/digest.rs.

package core

import (
	"encoding/json"
	"encoding/json/jsontext"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

// oldObservation preserves the exact historical wire names independently of
// RelayObservation: each value is one variant's name and its fields.
type oldObservation struct {
	name   string
	fields any
}

func (o oldObservation) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", o.name, o.fields)
}

// Hard-won: #1450 review: absent settlement metadata must preserve old digests.
func TestPreClassificationJournalsKeepTheirOriginalDigestInBothFormats(t *testing.T) {
	type agentInitialized struct {
		ProtocolVersion acpschema.ProtocolVersion   `json:"protocol_version"`
		Capabilities    acpschema.AgentCapabilities `json:"capabilities"`
		AgentInfo       *acpschema.Implementation   `json:"agent_info"`
	}
	type harnessTurnSettled struct {
		Origin         *string `json:"origin"`
		PromptInFlight bool    `json:"prompt_in_flight"`
	}
	type terminated struct {
		CommandID string           `json:"command_id"`
		Command   RelayCommandKind `json:"command"`
		Message   string           `json:"message"`
	}
	type commandCompleted struct {
		CommandID string              `json:"command_id"`
		Outcome   RelayCommandOutcome `json:"outcome"`
	}
	type elicitationResolved struct {
		ElicitationID string `json:"elicitation_id"`
		Action        string `json:"action"`
	}
	for _, format := range []uint8{RelayEventFormatV1, RelayEventFormatV2} {
		for _, old := range []oldObservation{
			{"agent_initialized", agentInitialized{ProtocolVersion: 1}},
			{"harness_turn_settled", harnessTurnSettled{}},
			{"command_interrupted", terminated{"opaque", RelayCommandKindBeginCheckpoint, "old cleanup"}},
			{"command_rejected", terminated{"opaque", RelayCommandKindPrompt, "old failure"}},
			{"command_completed", commandCompleted{"opaque", RelayCommandOutcomeCancelled{}}},
			{"elicitation_resolved", elicitationResolved{"form-1", "accept"}},
		} {
			raw, err := relayMarshalJSON(old)
			if err != nil {
				t.Fatal(err)
			}
			observation, err := UnmarshalRelayObservationJSON(raw)
			if err != nil {
				t.Fatalf("%s: %v", raw, err)
			}
			commandID := "opaque"
			event := RelayEvent{
				Format:       format,
				Ordinal:      1,
				RecordedAtMs: 123,
				CommandID:    &commandID,
				Observation:  observation,
			}
			if format == RelayEventFormatV1 {
				event.PreviousDigest = RelayEventGenesisDigest
			}
			// Hard-won: ef6c07081: a new ACP capability changed protocol-71 event digests.
			if initialized, ok := event.Observation.(RelayObservationAgentInitialized); ok {
				if initialized.Capabilities.SessionCapabilities == nil {
					initialized.Capabilities.SessionCapabilities = &acpschema.SessionCapabilities{}
				} else {
					session := *initialized.Capabilities.SessionCapabilities
					initialized.Capabilities.SessionCapabilities = &session
				}
				initialized.Capabilities.SessionCapabilities.SystemPrompt = &acpschema.SessionSystemPromptCapabilities{}
				event.Observation = initialized
			}
			if event.Digest, err = relayEventDigestOver(&event, old); err != nil {
				t.Fatal(err)
			}
			if encoded, err := relayMarshalJSON(event.Observation); err != nil || string(encoded) != string(raw) {
				t.Fatalf("observation encoding changed: %s, want %s (%v)", encoded, raw, err)
			}
			if err := ValidateRelayEventSelf(&event); err != nil {
				t.Fatal(err)
			}
			if interrupted, ok := event.Observation.(RelayObservationCommandInterrupted); ok {
				reason := OutcomeReasonControllerDisconnected
				interrupted.Reason = &reason
				event.Observation = interrupted
				if ValidateRelayEventSelf(&event) == nil {
					t.Fatal("classification must be covered by the digest")
				}
				interrupted.Reason = nil
				continuation := RestartContinuationID("opaque")
				interrupted.ContinuationID = &continuation
				event.Observation = interrupted
				if ValidateRelayEventSelf(&event) == nil {
					t.Fatal("the recovery transfer must be covered by the digest")
				}
			}
		}
	}
}

// Hard-won: 4a5cfbd03: a prompt holding U+2028 left the Go worker's session
// unreachable ("relay event 8 digest is invalid"): encoding/json escapes
// U+2028 and U+2029, serde_json writes them raw, and the Rust daemon
// recomputes every event's digest from serde's bytes. The frames were
// recorded from the Rust worker at 3dde0c11b: a submitted prompt holding line
// and paragraph separators, markup, quotes, control characters and non-ASCII
// text, then an attach that returns its events. Go must compute the digest
// the Rust worker wrote for each event.
func TestRelayEventDigestsMatchARecordedRustWorker(t *testing.T) {
	recorded, err := os.ReadFile(filepath.Join("testdata", "relay_snapshot_digest", "rust_worker_unicode_prompt_frames.txt"))
	if err != nil {
		t.Fatal(err)
	}
	frames := strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
	if len(frames) != 4 {
		t.Fatalf("the recording holds %d frames, not a submit and an attach exchange", len(frames))
	}
	var request RelayRequestEnvelope
	if err := json.Unmarshal([]byte(frames[2]), &request); err != nil {
		t.Fatal(err)
	}
	attach, ok := request.Request.(RelayRequestAttach)
	if !ok {
		t.Fatalf("the third frame is %#v, not an attach request", request.Request)
	}
	var response RelayResponseEnvelope
	if err := json.Unmarshal([]byte(frames[3]), &response); err != nil {
		t.Fatal(err)
	}
	body, ok := response.Body.(RelayResponseBodyOk)
	if !ok {
		t.Fatalf("attach answered %#v", response.Body)
	}
	attached, ok := body.Payload.(RelayResponsePayloadAttached)
	if !ok {
		t.Fatalf("attach answered %#v", body.Payload)
	}
	if len(attached.Events) == 0 {
		t.Fatal("the recorded attach returned no events")
	}
	if !strings.Contains(frames[3], "\u2028") || !strings.Contains(frames[3], "\u2029") {
		t.Fatal("the recorded events do not hold the raw separators the recording was made for")
	}
	previousOrdinal, previousDigest := attach.AfterOrdinal, attach.AfterDigest
	for i := range attached.Events {
		event := &attached.Events[i]
		if err := ValidateRelayEvent(previousOrdinal, previousDigest, event); err != nil {
			t.Errorf("event %d: %v", event.Ordinal, err)
		}
		previousOrdinal, previousDigest = event.Ordinal, event.Digest
	}
	if previousOrdinal != attached.ThroughOrdinal || previousDigest != attached.ThroughDigest {
		t.Fatalf("events end at %d %s, the attach at %d %s", previousOrdinal, previousDigest,
			attached.ThroughOrdinal, attached.ThroughDigest)
	}
}

// Hard-won: live session 2026-12-10: a Claude usage_update cost re-read one ULP away, so its journal could no longer attach, suspend or move.
func TestRelayEventsVerifyAndTravelAsWrittenWhenAFloatRereadsDifferently(t *testing.T) {
	var observation RelayObservationSessionUpdate
	if err := json.Unmarshal([]byte(`{"update":{"sessionUpdate":"usage_update","used":816045,"size":1000000,"cost":{"amount":448.78711009999915,"currency":"USD"}}}`), &observation); err != nil {
		t.Fatal(err)
	}
	// The value the worker held; it writes as 448.78711009999915, which
	// acp-go reads back as the float one ULP below.
	observation.Update.UsageUpdate.Cost.Amount = math.Float64frombits(0x407c0c9800c29d90)
	for _, format := range []uint8{RelayEventFormatV1, RelayEventFormatV2} {
		event := RelayEvent{Format: format, Ordinal: 15003, RecordedAtMs: 1796852603135, Observation: observation}
		if format == RelayEventFormatV1 {
			event.PreviousDigest = strings.Repeat("a", 64)
		}
		digest, err := RelayEventDigest(&event)
		if err != nil {
			t.Fatal(err)
		}
		event.Digest = digest
		stored, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(stored), `"amount":448.78711009999915`) {
			t.Fatalf("format %d stored %s", format, stored)
		}
		var read RelayEvent
		if err := json.Unmarshal(stored, &read); err != nil {
			t.Fatal(err)
		}
		if reencoded, _ := RelayEventDigest(&read); reencoded == digest {
			t.Fatalf("format %d: the decoded value re-encodes to the written bytes, so this no longer exercises a lossy read", format)
		}
		if err := ValidateRelayEventSelf(&read); err != nil {
			t.Fatalf("format %d: read event: %v", format, err)
		}
		// The next hop (worker to daemon) must carry the written bytes.
		forwarded, err := json.Marshal(read)
		if err != nil {
			t.Fatal(err)
		}
		if string(forwarded) != string(stored) {
			t.Fatalf("format %d forwarded\n%s\nwant\n%s", format, forwarded, stored)
		}
		var received RelayEvent
		if err := json.Unmarshal(forwarded, &received); err != nil {
			t.Fatal(err)
		}
		if err := ValidateRelayEventSelf(&received); err != nil {
			t.Fatalf("format %d: forwarded event: %v", format, err)
		}
	}
}

// The words of a warning, an interruption and a turn's diagnostic were added
// without a relay protocol gate, which holds only
// while a reader that does not know an observation's field drops it, checks
// the digest over the bytes it read, and passes those bytes on.
func TestAWarningWithAFieldTheReaderDoesNotKnowVerifiesAndTravelsAsWritten(t *testing.T) {
	const later = `"later":{"format":"disk is %s","args":[{"m":{"format":"nearly full"}}]}`
	for _, test := range []struct {
		observation string
		read        func(RelayObservation) bool
	}{
		{`{"type":"warning","data":{"message":"disk is nearly full",` + later + `}}`, func(read RelayObservation) bool {
			warning, ok := read.(RelayObservationWarning)
			return ok && warning.Message == "disk is nearly full"
		}},
		{`{"type":"command_interrupted","data":{"command_id":"prompt-1","command":"prompt","message":"disk is nearly full",` + later + `}}`, func(read RelayObservation) bool {
			interrupted, ok := read.(RelayObservationCommandInterrupted)
			return ok && interrupted.Message == "disk is nearly full"
		}},
		{`{"type":"command_completed","data":{"command_id":"prompt-1","outcome":{"type":"prompt","data":{"stop_reason":"TurnStalled","diagnostic":{"message":"disk is nearly full"},` + later + `}}}}`, func(read RelayObservation) bool {
			completed, _ := read.(RelayObservationCommandCompleted)
			outcome, ok := completed.Outcome.(RelayCommandOutcomePrompt)
			return ok && outcome.Diagnostic.Message == "disk is nearly full"
		}},
		{`{"type":"elicitation_requested","data":{"request":{"id":"form-1","message":"disk is nearly full","fields":[]},` + later + `}}`, func(read RelayObservation) bool {
			asked, ok := read.(RelayObservationElicitationRequested)
			return ok && asked.Request.Message == "disk is nearly full"
		}},
	} {
		observationTravelsAsWritten(t, json.RawMessage(test.observation), test.read)
	}
}

// observationTravelsAsWritten checks that an event holding observation, as a
// newer build wrote it, reads as read expects, verifies, and is passed on in
// the same bytes.
func observationTravelsAsWritten(t *testing.T, observation json.RawMessage, asExpected func(RelayObservation) bool) {
	t.Helper()
	event := RelayEvent{Format: RelayEventFormatV2, Ordinal: 1, RecordedAtMs: 100}
	digest, err := relayEventDigestOver(&event, observation)
	if err != nil {
		t.Fatal(err)
	}
	written := `{"format":2,"ordinal":1,"digest":"` + digest + `","recorded_at_ms":100,"observation":` + string(observation) + `}`
	var read RelayEvent
	if err := json.Unmarshal([]byte(written), &read); err != nil {
		t.Fatal(err)
	}
	if !asExpected(read.Observation) {
		t.Fatalf("the observation read back as %+v", read.Observation)
	}
	if err := ValidateRelayEventSelf(&read); err != nil {
		t.Fatal(err)
	}
	if passed, err := json.Marshal(read); err != nil || string(passed) != written {
		t.Fatalf("the event travels as %s (%v), want %s", passed, err, written)
	}
}
