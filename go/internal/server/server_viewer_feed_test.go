// Port of the tests of mj-server/src/server/viewer_feed.rs.

package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type testFeed struct {
	feed viewerFeed
}

func (f *testFeed) start(snapshot ViewerSnapshot, _ *wiretypes.RuntimeCursor) ([]encodedFrame, error) {
	return f.update(snapshot)
}

func (f *testFeed) update(snapshot ViewerSnapshot) ([]encodedFrame, error) {
	return f.updateWithSeqs(snapshot, nil)
}

func (f *testFeed) updateWithSeqs(snapshot ViewerSnapshot, seqs map[string]conversationVersion) ([]encodedFrame, error) {
	current := &snapshot
	return f.feed.encode(
		BrowserViews{
			Cursor:  wiretypes.RuntimeCursor{Incarnation: "test", Sequence: current.Revision},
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
	from := wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 7}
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

// The preview a row carries is English, and English clips a long line
// before Spanish does, so a change Spanish shows and English clips away
// still changes the row, and a Spanish feed sends it.
func TestAPreviewChangePastWhereEnglishClipsReachesASpanishFeed(t *testing.T) {
	spanish := l10n.For("es")
	shown := client.BrowserLineBytes - len(spanish.T("… [truncated]"))
	if shown <= client.BrowserLineBytes-len(l10n.T("… [truncated]")) {
		t.Fatal("Spanish clips a long line no later than English")
	}
	rowWith := func(last byte) ViewerSession {
		line := []byte(strings.Repeat("x", client.BrowserLineBytes+10))
		line[shown-1] = last
		entry := &client.BrowserTranscriptEntry{Role: "agent", Label: "Agent", LabelWords: l10n.MsgC("transcript role", "Agent"), Lines: []string{string(line)}}
		row := feedRow(t, "a", "live")
		row.Capabilities.Open = true
		row.PreviewEntries = client.PreviewEntries([]*client.BrowserTranscriptEntry{entry})
		row.Preview = client.PreviewLines(row.PreviewEntries, l10n.For(l10n.English))
		return row
	}
	before, after := rowWith('x'), rowWith('y')
	if !reflect.DeepEqual(before.Preview, after.Preview) {
		t.Fatal("the change shows in the English preview")
	}
	if before.Equal(&after) {
		t.Fatal("the rows are equal although a Spanish reader sees them differ")
	}
	feed := testFeed{feed: viewerFeed{language: spanish}}
	initial, err := feed.start(feedSnapshot(50, before), nil)
	mustEncode(t, initial, err)
	frames, err := feed.update(feedSnapshot(51, after))
	frames = mustEncode(t, frames, err)
	sessions := decodeFrame(t, frames[0])["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("sessions = %v, want the changed row", sessions)
	}
	preview := sessions[0].([]any)[1].(map[string]any)["preview"].([]any)
	if got := preview[0].(string); !strings.HasSuffix(got, "y"+spanish.T("… [truncated]")) {
		t.Errorf("Spanish preview ends %q", got[max(0, len(got)-30):])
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
	metadataChange.Notices = append(metadataChange.Notices, wiretypes.RuntimeNotice{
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
	firstFrames, err := feed.updateWithSeqs(feedSnapshot(50, feedRow(t, "a", "running"), feedRow(t, "b", "running"), feedRow(t, "c", "running")), feedSeqs(map[string]uint64{"a": 3, "b": 7}))
	firstFrames = mustEncode(t, firstFrames, err)
	first := decodeFrame(t, firstFrames[0])
	if first["kind"] != "snapshot" {
		t.Fatalf("kind = %v, want snapshot", first["kind"])
	}
	if want := map[string]any{"a": feedWire(3), "b": feedWire(7)}; !reflect.DeepEqual(first["conversation_versions"], want) {
		t.Fatalf("conversation_versions = %v, want %v", first["conversation_versions"], want)
	}

	// "a" advances, "b" is unchanged, "c" is new.
	deltaFrames, err := feed.updateWithSeqs(feedSnapshot(51, feedRow(t, "a", "running"), feedRow(t, "b", "running"), feedRow(t, "c", "running")), feedSeqs(map[string]uint64{"a": 4, "b": 7, "c": 1}))
	deltaFrames = mustEncode(t, deltaFrames, err)
	delta := decodeFrame(t, deltaFrames[0])
	if delta["kind"] != "delta" {
		t.Fatalf("kind = %v, want delta", delta["kind"])
	}
	if want := map[string]any{"a": feedWire(4), "c": feedWire(1)}; !reflect.DeepEqual(delta["conversation_versions"], want) {
		t.Fatalf("conversation_versions = %v, want %v", delta["conversation_versions"], want)
	}

	// No transcript moved: the field is omitted, not sent empty.
	quietFrames, err := feed.updateWithSeqs(feedSnapshot(52, feedRow(t, "a", "running"), feedRow(t, "b", "running"), feedRow(t, "c", "running")), feedSeqs(map[string]uint64{"a": 4, "b": 7, "c": 1}))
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
	if _, err := feed.updateWithSeqs(feedSnapshot(70, feedRow(t, "a", "running")), feedSeqs(map[string]uint64{"a": 1})); err != nil {
		t.Fatal(err)
	}
	unchanged, err := feed.updateWithSeqs(feedSnapshot(70, feedRow(t, "a", "running")), feedSeqs(map[string]uint64{"a": 1}))
	if err != nil {
		t.Fatal(err)
	}
	if len(unchanged) != 0 {
		t.Fatalf("an unchanged publication emitted %d frames", len(unchanged))
	}

	advanced, err := feed.updateWithSeqs(feedSnapshot(70, feedRow(t, "a", "running")), feedSeqs(map[string]uint64{"a": 2}))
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
	if _, err := feed.updateWithSeqs(feedSnapshot(80, feedRow(t, "a", "running")), withKey("grouped")); err != nil {
		t.Fatal(err)
	}
	unchanged, err := feed.updateWithSeqs(feedSnapshot(80, feedRow(t, "a", "running")), withKey("grouped"))
	if err != nil {
		t.Fatal(err)
	}
	if len(unchanged) != 0 {
		t.Fatalf("an unchanged publication emitted %d frames", len(unchanged))
	}

	regrouped, err := feed.updateWithSeqs(feedSnapshot(80, feedRow(t, "a", "running")), withKey("regrouped"))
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

func frameKinds(t *testing.T, frames []encodedFrame) []string {
	t.Helper()
	kinds := make([]string, len(frames))
	for i, frame := range frames {
		kinds[i] = decodeFrame(t, frame)["kind"].(string)
	}
	return kinds
}

func decisionCard(id string, createdAtMs int64, headline string) core.DecisionCard {
	return core.DecisionCard{DecisionID: id, SessionID: "a", CreatedAtMs: createdAtMs, Headline: headline}
}

// The open cards ride one frame each, never inside the snapshot or a delta:
// a catch-up on connect, then only what changed, newest first, and the closed
// ones by ID.
func TestDecisionViewerFeedSendsOneFramePerCard(t *testing.T) {
	var feed testFeed
	snapshot := feedSnapshot(1, feedRow(t, "a", "live"))
	snapshot.DecisionCards = decisionSnapshotMap(decisionCard("dec_a", 1, "old"), decisionCard("dec_b", 2, "newer"), decisionCard("dec_gone", 3, "gone"))
	frames, err := feed.start(snapshot, nil)
	frames = mustEncode(t, frames, err)
	want := []string{"snapshot", "decision_cards_reset", "decision_card", "decision_card", "decision_card", "decision_cards_synced"}
	if got := frameKinds(t, frames); !reflect.DeepEqual(got, want) {
		t.Fatalf("connect frames = %v, want %v", got, want)
	}
	if strings.Contains(frames[0].data, `"decision_cards":`) {
		t.Fatalf("the snapshot carries cards: %s", frames[0].data)
	}
	for i, id := range []string{"dec_gone", "dec_b", "dec_a"} {
		if got := decodeFrame(t, frames[2+i])["card"].(map[string]any)["decision_id"]; got != id {
			t.Fatalf("catch-up card %d = %v, want %s", i, got, id)
		}
	}

	snapshot.Revision++
	snapshot.DecisionCards = decisionSnapshotMap(decisionCard("dec_a", 1, "old"), decisionCard("dec_b", 2, "edited"), decisionCard("dec_new", 4, "new"))
	frames, err = feed.update(snapshot)
	frames = mustEncode(t, frames, err)
	want = []string{"delta", "decision_cards_batch", "decision_card", "decision_card", "decision_card_removed", "decision_cards_synced"}
	if got := frameKinds(t, frames); !reflect.DeepEqual(got, want) {
		t.Fatalf("change frames = %v, want %v", got, want)
	}
	if strings.Contains(frames[0].data, `"decision_cards":`) {
		t.Fatalf("the delta carries cards: %s", frames[0].data)
	}
	if first := decodeFrame(t, frames[2])["card"].(map[string]any); first["decision_id"] != "dec_new" {
		t.Fatalf("changed cards are not newest first: %v", first)
	}
	if removed := decodeFrame(t, frames[4]); removed["decision_id"] != "dec_gone" {
		t.Fatalf("removed card = %v", removed)
	}

	// Nothing about the cards changed: the next publication sends none.
	snapshot.Revision++
	frames, err = feed.update(snapshot)
	if got := frameKinds(t, mustEncode(t, frames, err)); !reflect.DeepEqual(got, []string{"delta"}) {
		t.Fatalf("unchanged cards sent %v", got)
	}
}

// A browser that took its snapshot from the snapshot endpoint resumes at that
// very cursor and still gets the cards, once, and a changed set of cards
// without any other change is a delta of its own.
func TestDecisionViewerFeedCatchesUpAResumedClientAtItsOwnCursor(t *testing.T) {
	cursor := wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 5}
	current := feedSnapshot(5, feedRow(t, "a", "live"))
	current.DecisionCards = decisionSnapshotMap(decisionCard("dec_a", 1, "Choose"))
	var feed viewerFeed
	frames, err := feed.encode(BrowserViews{Cursor: cursor, Current: &current, Base: &current}, &cursor, nil)
	want := []string{"decision_cards_reset", "decision_card", "decision_cards_synced"}
	if got := frameKinds(t, mustEncode(t, frames, err)); !reflect.DeepEqual(got, want) {
		t.Fatalf("resume frames = %v, want %v", got, want)
	}
	frames, err = feed.encode(BrowserViews{Cursor: cursor, Current: &current}, nil, nil)
	if frames = mustEncode(t, frames, err); len(frames) != 0 {
		t.Fatalf("the cards were sent twice: %v", frameKinds(t, frames))
	}

	// An earlier base: the cards come after the delta, as a catch-up.
	earlier := feedSnapshot(4, feedRow(t, "a", "live"))
	from := cursor
	from.Sequence = 4
	feed = viewerFeed{}
	frames, err = feed.encode(BrowserViews{Cursor: cursor, Current: &current, Base: &earlier}, &from, nil)
	want = []string{"delta", "decision_cards_reset", "decision_card", "decision_cards_synced"}
	if got := frameKinds(t, mustEncode(t, frames, err)); !reflect.DeepEqual(got, want) {
		t.Fatalf("resume from an earlier base = %v, want %v", got, want)
	}
}

// Hundreds of megabytes of cards cost the snapshot and each frame nothing:
// the snapshot stays small and every frame holds one card.
func TestDecisionViewerFeedKeepsMoreCardsThanOneFrameOutOfEveryFrame(t *testing.T) {
	var feed testFeed
	snapshot := feedSnapshot(1, feedRow(t, "a", "live"))
	cards := decisionCardsOf(150, 60*1024)
	snapshot.DecisionCards = decisionSnapshotMap(cards...)
	frames, err := feed.start(snapshot, nil)
	frames = mustEncode(t, frames, err)
	total := 0
	for _, frame := range frames {
		total += len(frame.data)
		if len(frame.data) > core.MaxFrameBytes {
			t.Fatalf("a frame is %d bytes", len(frame.data))
		}
	}
	if len(frames) != len(cards)+3 || len(frames[0].data) > 64*1024 || total <= core.MaxFrameBytes {
		t.Fatalf("%d frames, snapshot %d bytes, %d bytes in all", len(frames), len(frames[0].data), total)
	}
}

// The open cards go out as they are encoded: a connection that closes after
// the first card is never sent, or made to encode, the rest, and is not
// counted as caught up.
func TestDecisionViewerFeedStopsEncodingCardsWhenTheConnectionIsGone(t *testing.T) {
	snapshot := feedSnapshot(1, feedRow(t, "a", "live"))
	snapshot.DecisionCards = decisionSnapshotMap(decisionCardsOf(5, 16)...)
	views := BrowserViews{Cursor: wiretypes.RuntimeCursor{Incarnation: "test", Sequence: 1}, Current: &snapshot}

	var interrupted viewerFeed
	var kinds []string
	err := interrupted.write(views, nil, false, nil, func(frame encodedFrame) bool {
		kinds = append(kinds, decodeFrame(t, frame)["kind"].(string))
		return len(kinds) < 3
	})
	if err != nil || !reflect.DeepEqual(kinds, []string{"snapshot", "decision_cards_reset", "decision_card"}) {
		t.Fatalf("frames after the connection closed on the first card: %v, %v", kinds, err)
	}
	if interrupted.decisionCardsSent {
		t.Fatal("a catch-up that stopped early counts as sent")
	}

	var whole viewerFeed
	kinds = nil
	if err := whole.write(views, nil, false, nil, func(frame encodedFrame) bool {
		kinds = append(kinds, decodeFrame(t, frame)["kind"].(string))
		return true
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"snapshot", "decision_cards_reset", "decision_card", "decision_card", "decision_card", "decision_card", "decision_card", "decision_cards_synced"}
	if !reflect.DeepEqual(kinds, want) || !whole.decisionCardsSent {
		t.Fatalf("frames %v (sent %v), want %v", kinds, whole.decisionCardsSent, want)
	}
}

// A batch of card changes ends at its synced marker only when the client took
// every frame: one that is gone after the first card is sent no more and no
// more is encoded for it.
func TestDecisionViewerFeedStopsAChangeBatchWhenTheConnectionIsGone(t *testing.T) {
	cursor := wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 5}
	previous := feedSnapshot(4, feedRow(t, "a", "live"))
	current := feedSnapshot(5, feedRow(t, "a", "live"))
	current.DecisionCards = decisionSnapshotMap(decisionCardsOf(5, 16)...)
	var feed viewerFeed
	var kinds []string
	err := feed.write(BrowserViews{Cursor: cursor, Current: &current, Base: &previous}, &wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 4}, true, nil, func(frame encodedFrame) bool {
		kinds = append(kinds, decodeFrame(t, frame)["kind"].(string))
		return len(kinds) < 3
	})
	if err != nil || !reflect.DeepEqual(kinds, []string{"delta", "decision_cards_batch", "decision_card"}) {
		t.Fatalf("frames after the connection closed on the first card: %v, %v", kinds, err)
	}
}

// A client that has taken every open card through the cursor it resumes at is
// sent only what changed since: nothing at the same cursor, and from an older
// one a delta that says whether a card batch follows. Any other client is
// caught up on the whole deck.
func TestDecisionViewerFeedResumesFromTheClientsLastCompleteCardBatch(t *testing.T) {
	from := wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 4}
	cursor := wiretypes.RuntimeCursor{Incarnation: "runtime", Sequence: 5}
	deck := decisionSnapshotMap(decisionCard("dec_a", 1, "a"), decisionCard("dec_b", 2, "b"))
	older := feedSnapshot(4, feedRow(t, "a", "live"))
	older.DecisionCards = deck
	same := feedSnapshot(5, feedRow(t, "a", "live"), feedRow(t, "b", "live"))
	same.DecisionCards = deck
	changed := feedSnapshot(5, feedRow(t, "a", "live"))
	changed.DecisionCards = decisionSnapshotMap(decisionCard("dec_a", 1, "a"), decisionCard("dec_b", 2, "edited"))

	write := func(views BrowserViews, reconnect *wiretypes.RuntimeCursor, cardsSynced bool) []encodedFrame {
		t.Helper()
		var feed viewerFeed
		var frames []encodedFrame
		err := feed.write(views, reconnect, cardsSynced, nil, func(frame encodedFrame) bool {
			frames = append(frames, frame)
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		return frames
	}
	kinds := func(frames []encodedFrame) []string { return frameKinds(t, frames) }

	// At the same cursor there is nothing to send.
	if frames := write(BrowserViews{Cursor: from, Current: &older, Base: &older}, &from, true); len(frames) != 0 {
		t.Fatalf("a client with every card at its cursor was sent %v", kinds(frames))
	}
	// From an older cursor, with no card changed, the delta says so.
	frames := write(BrowserViews{Cursor: cursor, Current: &same, Base: &older}, &from, true)
	if !reflect.DeepEqual(kinds(frames), []string{"delta"}) || strings.Contains(frames[0].data, "decision_cards_changed") {
		t.Fatalf("no card changed: %v %s", kinds(frames), frames[0].data)
	}
	// With one card changed, the delta says a batch follows, and the batch is
	// that card alone.
	frames = write(BrowserViews{Cursor: cursor, Current: &changed, Base: &older}, &from, true)
	want := []string{"delta", "decision_cards_batch", "decision_card", "decision_cards_synced"}
	if !reflect.DeepEqual(kinds(frames), want) || !strings.Contains(frames[0].data, `"decision_cards_changed":true`) {
		t.Fatalf("one card changed: %v %s", kinds(frames), frames[0].data)
	}
	if card := decodeFrame(t, frames[2])["card"].(map[string]any); card["decision_id"] != "dec_b" {
		t.Fatalf("the batch carried %v", card)
	}
	// A client that is not caught up, at either cursor, is sent every card.
	for _, test := range []struct {
		views BrowserViews
		want  []string
	}{
		{BrowserViews{Cursor: from, Current: &older, Base: &older}, []string{"decision_cards_reset", "decision_card", "decision_card", "decision_cards_synced"}},
		{BrowserViews{Cursor: cursor, Current: &changed, Base: &older}, []string{"delta", "decision_cards_reset", "decision_card", "decision_card", "decision_cards_synced"}},
	} {
		frames := write(test.views, &from, false)
		if !reflect.DeepEqual(kinds(frames), test.want) || strings.Contains(frames[0].data, "decision_cards_changed") {
			t.Fatalf("a client without its cards was sent %v, want %v", kinds(frames), test.want)
		}
	}
	// A base the daemon no longer retains is a new snapshot and every card,
	// whatever the client held.
	frames = write(BrowserViews{Cursor: cursor, Current: &changed}, &from, true)
	want = []string{"snapshot", "decision_cards_reset", "decision_card", "decision_card", "decision_cards_synced"}
	if !reflect.DeepEqual(kinds(frames), want) {
		t.Fatalf("an evicted base: %v, want %v", kinds(frames), want)
	}
}

func TestPriorityMetadataDelta(t *testing.T) {
	before, err := serdeObject(snapshotMetadata{}, "metadata")
	if err != nil {
		t.Fatal(err)
	}
	after, err := serdeObject(snapshotMetadata{PriorityNotifications: &core.PriorityNotifications{Items: []core.PriorityItem{}, WaitingSessionIDs: []string{}}, PriorityActivity: &core.PriorityActivity{Items: []core.PriorityItem{}}}, "metadata")
	if err != nil {
		t.Fatal(err)
	}
	delta := compareMetadata(before, after)
	if _, ok := delta.Get("priority_notifications"); !ok {
		t.Fatal("missing decisions")
	}
	if _, ok := delta.Get("priority_activity"); !ok {
		t.Fatal("missing activity")
	}
	removed := compareMetadata(after, before)
	if value, ok := removed.Get("priority_notifications"); !ok || value != nil {
		t.Fatalf("removed decisions: %v %v", value, ok)
	}
	if value, ok := removed.Get("priority_activity"); !ok || value != nil {
		t.Fatalf("removed activity: %v %v", value, ok)
	}
}

func TestReviewReasonSurvivesSummaryAndDetail(t *testing.T) {
	row := feedRow(t, "session", "suspended")
	reason := core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository)
	english := reason.English()
	row.ReviewUnavailable, row.ReviewUnavailableWords = &english, &reason
	l := l10n.For("fr")
	for _, summary := range []bool{true, false} {
		wire, err := projectRow(&row, summary, l)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := wire.Row.Get("review_unavailable"); got != reason.In(l) {
			t.Errorf("summary=%t review_unavailable = %v, want %q", summary, got, reason.In(l))
		}
	}
}

func TestViewerStorageDetailPerReader(t *testing.T) {
	french := l10n.For("fr")
	fr := testFeed{feed: viewerFeed{language: french}}
	var en testFeed
	for i, key := range []string{"snapshot", "metadata"} {
		view := &core.TargetStorageView{Host: "local", Filesystems: []core.FilesystemView{{
			FilesystemSpace: core.FilesystemSpace{Mount: "/", AvailableBytes: uint64(i)},
			Condition:       core.StorageConditionFull,
		}}}
		words := view.ExplanationWords(&view.Filesystems[0])
		if words.In(french) == words.English() {
			t.Fatal("fixture needs a translated storage detail")
		}
		snapshot := feedSnapshot(uint64(i + 1))
		snapshot.Capacity = []ViewerTargetCapacity{{ID: "local", Storage: ViewerTargetStorageList([]*core.TargetStorageView{view}, false)}}
		check := func(feed *testFeed, want string) {
			t.Helper()
			frames, err := feed.update(snapshot)
			frame := decodeFrame(t, mustEncode(t, frames, err)[0])
			rows := frame[key].(map[string]any)["capacity"].([]any)
			storage := rows[0].(map[string]any)["storage"].([]any)
			if got := storage[0].(map[string]any)["detail"]; got != want {
				t.Errorf("%s detail = %v, want %q", key, got, want)
			}
		}
		check(&fr, words.In(french))
		if got := *snapshot.Capacity[0].Storage[0].Detail; got != words.English() {
			t.Fatalf("%s changed source detail to %q", key, got)
		}
		check(&en, words.English())
	}
}

func TestViewerStagingWarningLocalizedAndCleared(t *testing.T) {
	snapshot := feedSnapshot(1)
	french := l10n.For("fr")
	clear, err := wireMetadata(&snapshot, 0, french)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.HasStagingWarning = true
	warned, err := wireSnapshot(&snapshot, nil, 0, french)
	if err != nil {
		t.Fatal(err)
	}
	const key = "staging_warning"
	want := french.F("Run `%s` on the daemon host to check temporary private data.", core.MjCommand("doctor"))
	if got, _ := warned.Get(key); got != want {
		t.Fatalf("snapshot warning = %v, want %q", got, want)
	}
	if got, _ := compareMetadata(clear, warned).Get(key); got != want {
		t.Fatalf("delta warning = %v, want %q", got, want)
	}
	if got, _ := compareMetadata(warned, clear).Get(key); got != "" {
		t.Fatalf("clear delta warning = %v, want explicit empty string", got)
	}
}

func TestWireMetadataDeltaMatchesFullProjection(t *testing.T) {
	empty := feedSnapshot(1)
	full := feedSnapshot(2, feedRow(t, "a", "live"))
	full.PriorityNotifications = &core.PriorityNotifications{}
	full.PriorityActivity = &core.PriorityActivity{}
	full.OperatorAway, full.OperatorAwayRevision, full.AutoAfkMinutes = true, 4, 5
	full.ToolOutput, full.ToolOutputLines, full.Language = core.ToolOutputInline, 9, "es"
	full.OracleConfigured, full.OrchestratorsConfigured, full.SubagentsConfigured = true, true, true
	full.ServerVersion, full.NoContainerEngine = "3", true
	full.Workspaces = []ViewerWorkspace{{}}
	full.Capacity = []ViewerTargetCapacity{{ID: "local"}}
	full.TargetAvailabilityNotes = []wiretypes.AvailabilityNote{{}}
	full.LaunchFailures = []ViewerLaunchFailure{{ID: "failed"}}
	full.HasStagingWarning = true
	words := l10n.MsgC("transcript role", "Agent")
	full.Notices = []wiretypes.RuntimeNotice{{ID: 1, Words: &words}}
	full.Profiles = []ViewerProfile{{}}
	full.Targets = []ViewerTarget{{}}
	full.Bundles = []ViewerBundle{{}}
	full.ReviewConfig.Trigger = core.ReviewTriggerPush
	full.LastSubagentPolicies = map[string]core.SubagentPolicy{"test": {Mode: core.SubagentPolicyNative}}
	full.ProfileCapabilities = core.NewSharedSnapshot(core.ProfileCapabilitiesSnapshot{Profiles: map[string]core.ProfileCapabilities{"test": {}}})
	changed := full
	changed.HasStagingWarning = false
	changed.PriorityActivity = &core.PriorityActivity{Items: []core.PriorityItem{{Headline: "updated"}}}
	changed.PriorityNotifications = &core.PriorityNotifications{Items: []core.PriorityItem{{Headline: "updated"}}}
	for _, lang := range []l10n.Language{"en", "es"} {
		language := l10n.For(lang)
		prev := &empty
		before, err := wireMetadata(prev, 10, language)
		if err != nil {
			t.Fatal(err)
		}
		for i, current := range []*ViewerSnapshot{&full, &full, &changed, &empty, &empty} {
			now := int64(11 + i)
			after, err := wireMetadata(current, now, language)
			if err != nil {
				t.Fatal(err)
			}
			delta, next, err := wireMetadataDelta(prev, before, current, now, language)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(next, after) || !reflect.DeepEqual(delta, compareMetadata(before, after)) {
				t.Fatalf("%s step %d: metadata mismatch\nnext %#v\nwant %#v\ndelta %#v", lang, i, next, after, delta)
			}
			prev, before = current, next
		}
	}
}
