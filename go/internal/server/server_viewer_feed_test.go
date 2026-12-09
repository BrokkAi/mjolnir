// Port of the tests of mj-server/src/server/viewer_feed.rs.

package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type testFeed struct {
	feed viewerFeed
}

func (f *testFeed) start(snapshot ViewerSnapshot, _ *client.RuntimeCursor) ([]encodedFrame, error) {
	return f.update(snapshot)
}

func (f *testFeed) update(snapshot ViewerSnapshot) ([]encodedFrame, error) {
	return f.updateWithSeqs(snapshot, nil)
}

func (f *testFeed) updateWithSeqs(snapshot ViewerSnapshot, seqs map[string]conversationVersion) ([]encodedFrame, error) {
	current := &snapshot
	return f.feed.encode(
		BrowserViews{
			Cursor:  client.RuntimeCursor{Incarnation: "test", Sequence: current.Revision},
			Current: current,
		},
		nil,
		seqs,
	)
}

func feedSeqs(entries map[string]uint64) map[string]conversationVersion {
	versions := map[string]conversationVersion{}
	for id, seq := range entries {
		versions[id] = feedVersion(seq, "key")
	}
	return versions
}

func feedVersion(latestSeq uint64, presentationKey string) conversationVersion {
	return conversationVersion{LatestSeq: latestSeq, PresentationKey: presentationKey}
}

// feedWire is `wire`: a version as it appears in a frame.
func feedWire(seq uint64) map[string]any {
	return map[string]any{"latest_seq": float64(seq), "presentation_key": "key"}
}

func feedRow(t *testing.T, id, lifecycle string) ViewerSession {
	t.Helper()
	capabilities, err := json.Marshal(ViewerSessionCapabilities{})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(map[string]any{
		"id":                     id,
		"title":                  id,
		"harness_kind":           "codex",
		"profile_id":             "p",
		"bundle_id":              "b",
		"target_id":              "t",
		"state":                  "running",
		"created_at":             "",
		"updated_at":             "",
		"has_error":              false,
		"conversation_available": false,
		"lifecycle":              lifecycle,
		"capabilities":           json.RawMessage(capabilities),
	})
	if err != nil {
		t.Fatal(err)
	}
	var session ViewerSession
	if err := json.Unmarshal(encoded, &session); err != nil {
		t.Fatal(err)
	}
	return session
}

func feedSnapshot(revision uint64, sessions ...ViewerSession) ViewerSnapshot {
	return ViewerSnapshot{
		Revision:    revision,
		GeneratedAt: fmt.Sprintf("generated-%d", revision),
		Sessions:    ViewerSessionsFromRows(sessions),
	}
}

func decodeFrame(t *testing.T, frame encodedFrame) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(frame.data), &value); err != nil {
		t.Fatalf("frame %q is not a JSON object: %v", frame.data, err)
	}
	return value
}

func mustEncode(t *testing.T, frames []encodedFrame, err error) []encodedFrame {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return frames
}

func TestReconnectEncodesADeltaOnlyWithARetainedBase(t *testing.T) {
	from := client.RuntimeCursor{Incarnation: "runtime", Sequence: 7}
	cursor := from
	cursor.Sequence = 8
	previous := feedSnapshot(7, feedRow(t, "a", "live"))
	current := feedSnapshot(8, feedRow(t, "a", "live"), feedRow(t, "b", "live"))
	for _, test := range []struct {
		base *ViewerSnapshot
		kind string
	}{{&previous, "delta"}, {nil, "snapshot"}} {
		var feed viewerFeed
		encoded, err := feed.encode(BrowserViews{Cursor: cursor, Current: &current, Base: test.base}, &from, nil)
		encoded = mustEncode(t, encoded, err)
		if encoded[0].id != "runtime:8" {
			t.Fatalf("frame id = %q, want runtime:8", encoded[0].id)
		}
		frame := decodeFrame(t, encoded[0])
		if frame["kind"] != test.kind {
			t.Fatalf("kind = %v, want %s", frame["kind"], test.kind)
		}
		if test.kind == "delta" {
			if got := frame["from"].(map[string]any)["sequence"]; got != float64(7) {
				t.Fatalf("from sequence = %v, want 7", got)
			}
			if got := frame["sessions"].([]any)[0].([]any)[0]; got != "b" {
				t.Fatalf("first changed session = %v, want b", got)
			}
		}
	}
}

func TestSummaryToDetailTransitionSendsTheCompleteDetailRow(t *testing.T) {
	var feed testFeed
	stopped := feedRow(t, "a", "suspended")
	stopped.Preview = []string{"conversation preview"}
	initial, err := feed.start(feedSnapshot(10, stopped), nil)
	initial = mustEncode(t, initial, err)
	first := decodeFrame(t, initial[0])["snapshot"].(map[string]any)["sessions"].([]any)[0].(map[string]any)
	if first["detail"] != false {
		t.Fatalf("detail = %v, want false", first["detail"])
	}

	stopped.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
	stopped.Verdict.LiveDashboard = true
	delta, err := feed.update(feedSnapshot(11, stopped))
	delta = mustEncode(t, delta, err)
	frame := decodeFrame(t, delta[0])
	if frame["kind"] != "delta" {
		t.Fatalf("kind = %v, want delta", frame["kind"])
	}
	row := frame["sessions"].([]any)[0].([]any)[1].(map[string]any)
	if _, present := row["detail"]; present {
		t.Fatalf("a detail row carries detail: %v", row["detail"])
	}
	if got := row["preview"].([]any)[0]; got != "conversation preview" {
		t.Fatalf("preview = %v, want the conversation preview", got)
	}
}

func TestDeltasOmitUnchangedMetadataAndPublishOnlyNewInternedKeys(t *testing.T) {
	var feed testFeed
	first, err := feed.start(feedSnapshot(30, feedRow(t, "a", "live")), nil)
	first = mustEncode(t, first, err)
	base := decodeFrame(t, first[0])
	baseKeys := base["snapshot"].(map[string]any)["interned"].(map[string]any)

	next, err := feed.update(feedSnapshot(31, feedRow(t, "a", "live")))
	next = mustEncode(t, next, err)
	delta := decodeFrame(t, next[0])
	if _, present := delta["metadata"].(map[string]any)["profiles"]; present {
		t.Fatal("an unchanged profiles member was sent")
	}
	if sessions := delta["sessions"].([]any); len(sessions) != 0 {
		t.Fatalf("sessions = %v, want none", sessions)
	}
	if interned := delta["interned"].(map[string]any); len(interned) != 0 {
		t.Fatalf("interned = %v, want none", interned)
	}
	changed := feedRow(t, "a", "live")
	changed.Capabilities.Open = true
	deltaFrames, err := feed.update(feedSnapshot(32, changed))
	deltaFrames = mustEncode(t, deltaFrames, err)
	frame := decodeFrame(t, deltaFrames[0])
	row := frame["sessions"].([]any)[0].([]any)[1].(map[string]any)
	key, ok := row["capabilities_ref"].(string)
	if !ok {
		t.Fatalf("capabilities_ref = %v, want a string", row["capabilities_ref"])
	}
	_, inBase := baseKeys[key]
	_, inFrame := frame["interned"].(map[string]any)[key]
	if !inBase && !inFrame {
		t.Fatalf("interned key %s is neither known nor sent", key)
	}
	if _, present := frame["metadata"].(map[string]any)["profiles"]; present {
		t.Fatal("an unchanged profiles member was sent")
	}

	metadataChange := feedSnapshot(33)
	metadataChange.OperatorAway = true
	metadataChange.ReviewConfig.Trigger = "push"
	metadataChange.Notices = append(metadataChange.Notices, client.RuntimeNotice{
		ID:        1,
		SessionID: "a",
		Text:      "Cleanup failed; resources may remain.",
	})
	pushed, err := feed.update(metadataChange)
	pushed = mustEncode(t, pushed, err)
	frame = decodeFrame(t, pushed[0])
	metadata := frame["metadata"].(map[string]any)
	if metadata["operator_away"] != true {
		t.Fatalf("operator_away = %v, want true", metadata["operator_away"])
	}
	if metadata["review_config"].(map[string]any)["trigger"] != "push" {
		t.Fatalf("review_config = %v, want trigger push", metadata["review_config"])
	}
	if _, present := metadata["profiles"]; present {
		t.Fatal("an unchanged profiles member was sent")
	}
	if !reflect.DeepEqual(frame["sessions"], []any{[]any{"a", nil}}) {
		t.Fatalf("sessions = %v, want [[a null]]", frame["sessions"])
	}
	if metadata["notices"].([]any)[0].(map[string]any)["session_id"] != "a" {
		t.Fatalf("notices = %v, want the notice of session a", metadata["notices"])
	}
	cleared, err := feed.update(feedSnapshot(34))
	cleared = mustEncode(t, cleared, err)
	if got := decodeFrame(t, cleared[0])["metadata"].(map[string]any)["notices"]; !reflect.DeepEqual(got, []any{}) {
		t.Fatalf("cleared notices = %v, want []", got)
	}
}

func TestSummaryEqualInternalChangeMarksDetailAsChanged(t *testing.T) {
	var feed testFeed
	initial, err := feed.start(feedSnapshot(40, feedRow(t, "a", "suspended")), nil)
	initial = mustEncode(t, initial, err)
	first := decodeFrame(t, initial[0])["snapshot"].(map[string]any)["sessions"].([]any)[0].(map[string]any)
	if first["detail"] != false {
		t.Fatalf("detail = %v, want false", first["detail"])
	}

	changed := feedRow(t, "a", "suspended")
	changed.Preview = []string{"new private detail"}
	frames, err := feed.update(feedSnapshot(41, changed))
	frames = mustEncode(t, frames, err)
	frame := decodeFrame(t, frames[0])
	if sessions := frame["sessions"].([]any); len(sessions) != 0 {
		t.Fatalf("sessions = %v, want none", sessions)
	}
	if !reflect.DeepEqual(frame["detail_changed"], []any{"a"}) {
		t.Fatalf("detail_changed = %v, want [a]", frame["detail_changed"])
	}
}

func TestConversationVersionsRideSnapshotsAndListOnlyAdvancedSessionsInDeltas(t *testing.T) {
	var feed testFeed
	firstFrames, err := feed.updateWithSeqs(feedSnapshot(50), feedSeqs(map[string]uint64{"a": 3, "b": 7}))
	firstFrames = mustEncode(t, firstFrames, err)
	first := decodeFrame(t, firstFrames[0])
	if first["kind"] != "snapshot" {
		t.Fatalf("kind = %v, want snapshot", first["kind"])
	}
	if want := map[string]any{"a": feedWire(3), "b": feedWire(7)}; !reflect.DeepEqual(first["conversation_versions"], want) {
		t.Fatalf("conversation_versions = %v, want %v", first["conversation_versions"], want)
	}

	// "a" advances, "b" is unchanged, "c" is new.
	deltaFrames, err := feed.updateWithSeqs(feedSnapshot(51), feedSeqs(map[string]uint64{"a": 4, "b": 7, "c": 1}))
	deltaFrames = mustEncode(t, deltaFrames, err)
	delta := decodeFrame(t, deltaFrames[0])
	if delta["kind"] != "delta" {
		t.Fatalf("kind = %v, want delta", delta["kind"])
	}
	if want := map[string]any{"a": feedWire(4), "c": feedWire(1)}; !reflect.DeepEqual(delta["conversation_versions"], want) {
		t.Fatalf("conversation_versions = %v, want %v", delta["conversation_versions"], want)
	}

	// No transcript moved: the field is omitted, not sent empty.
	quietFrames, err := feed.updateWithSeqs(feedSnapshot(52), feedSeqs(map[string]uint64{"a": 4, "b": 7, "c": 1}))
	quietFrames = mustEncode(t, quietFrames, err)
	if _, present := decodeFrame(t, quietFrames[0])["conversation_versions"]; present {
		t.Fatal("an empty conversation_versions was sent")
	}

	var other testFeed
	emptyFrames, err := other.update(feedSnapshot(60))
	emptyFrames = mustEncode(t, emptyFrames, err)
	if _, present := decodeFrame(t, emptyFrames[0])["conversation_versions"]; present {
		t.Fatal("an empty conversation_versions was sent")
	}
}

func TestSameCursorPublicationEmitsOnlyWhenATranscriptAdvanced(t *testing.T) {
	var feed testFeed
	if _, err := feed.updateWithSeqs(feedSnapshot(70), feedSeqs(map[string]uint64{"a": 1})); err != nil {
		t.Fatal(err)
	}
	unchanged, err := feed.updateWithSeqs(feedSnapshot(70), feedSeqs(map[string]uint64{"a": 1}))
	if err != nil {
		t.Fatal(err)
	}
	if len(unchanged) != 0 {
		t.Fatalf("an unchanged publication emitted %d frames", len(unchanged))
	}

	advanced, err := feed.updateWithSeqs(feedSnapshot(70), feedSeqs(map[string]uint64{"a": 2}))
	advanced = mustEncode(t, advanced, err)
	if len(advanced) != 1 {
		t.Fatalf("frames = %d, want 1", len(advanced))
	}
	if advanced[0].id != "test:70" {
		t.Fatalf("frame id = %q, want test:70", advanced[0].id)
	}
	frame := decodeFrame(t, advanced[0])
	if frame["kind"] != "delta" {
		t.Fatalf("kind = %v, want delta", frame["kind"])
	}
	if frame["from"].(map[string]any)["sequence"] != float64(70) || frame["cursor"].(map[string]any)["sequence"] != float64(70) {
		t.Fatalf("cursors = %v, %v, want sequence 70", frame["from"], frame["cursor"])
	}
	if want := map[string]any{"a": feedWire(2)}; !reflect.DeepEqual(frame["conversation_versions"], want) {
		t.Fatalf("conversation_versions = %v, want %v", frame["conversation_versions"], want)
	}
	if sessions := frame["sessions"].([]any); len(sessions) != 0 {
		t.Fatalf("sessions = %v, want none", sessions)
	}
}

func TestPresentationKeyChangeAtTheSameSequenceEmitsADelta(t *testing.T) {
	var feed testFeed
	withKey := func(key string) map[string]conversationVersion {
		return map[string]conversationVersion{"a": feedVersion(5, key)}
	}
	if _, err := feed.updateWithSeqs(feedSnapshot(80), withKey("grouped")); err != nil {
		t.Fatal(err)
	}
	unchanged, err := feed.updateWithSeqs(feedSnapshot(80), withKey("grouped"))
	if err != nil {
		t.Fatal(err)
	}
	if len(unchanged) != 0 {
		t.Fatalf("an unchanged publication emitted %d frames", len(unchanged))
	}

	regrouped, err := feed.updateWithSeqs(feedSnapshot(80), withKey("regrouped"))
	regrouped = mustEncode(t, regrouped, err)
	if len(regrouped) != 1 {
		t.Fatalf("frames = %d, want 1", len(regrouped))
	}
	frame := decodeFrame(t, regrouped[0])
	if frame["kind"] != "delta" {
		t.Fatalf("kind = %v, want delta", frame["kind"])
	}
	if frame["from"].(map[string]any)["sequence"] != float64(80) || frame["cursor"].(map[string]any)["sequence"] != float64(80) {
		t.Fatalf("cursors = %v, %v, want sequence 80", frame["from"], frame["cursor"])
	}
	want := map[string]any{"a": map[string]any{"latest_seq": float64(5), "presentation_key": "regrouped"}}
	if !reflect.DeepEqual(frame["conversation_versions"], want) {
		t.Fatalf("conversation_versions = %v, want %v", frame["conversation_versions"], want)
	}
}

func TestDecisionViewerFeedSnapshotAndDelta(t *testing.T) {
	var feed testFeed
	snapshot := feedSnapshot(1, feedRow(t, "a", "live"))
	snapshot.DecisionCards = []core.DecisionCard{{DecisionID: "dec_a", SessionID: "a", Headline: "Choose"}}
	frames, err := feed.start(snapshot, nil)
	frame := decodeFrame(t, mustEncode(t, frames, err)[0])
	if len(frame["snapshot"].(map[string]any)["decision_cards"].([]any)) != 1 {
		t.Fatal("snapshot missing card")
	}
	snapshot.Revision++
	snapshot.DecisionCards = nil
	frames, err = feed.update(snapshot)
	frame = decodeFrame(t, mustEncode(t, frames, err)[0])
	if _, ok := frame["metadata"].(map[string]any)["decision_cards"]; !ok {
		t.Fatal("delta missing card removal")
	}
}
