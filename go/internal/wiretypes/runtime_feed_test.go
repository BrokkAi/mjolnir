// Port of the tests in mj-client/src/runtime_feed.rs.

package wiretypes

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestShownQuestionSurvivesALiveFormOnTheSameCard(t *testing.T) {
	question := core.NotificationStackEntry{
		CompletedAtMs:    1,
		CompletedOrdinal: 7,
		Kind:             core.NotificationKindNeedsInput,
		Message:          core.EntryMessageNone{},
	}
	holder := "child"
	card := NotificationCard{
		SinceMs:   1,
		Badge:     core.NotificationKindNeedsInput,
		Entries:   []core.NotificationStackEntry{question},
		Dismissal: core.NotificationDismissalStack{Revision: 1},
		Holder:    &holder,
		Form: &CardForm{
			Source:     CardFormSourceElicitation,
			RaisedAtMs: 2,
			RequestID:  "request",
			Message:    "child form",
		},
	}
	shown := card.ShownQuestion()
	if shown == nil || !feedJSONEqual(shown, &question) {
		t.Fatalf("shown question %+v", shown)
	}
	var wire NotificationCard
	encoded, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"has_decision_form":true`) {
		t.Fatalf("the web viewer received no Decisions membership: %s", encoded)
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if got := wire.ItemDestination("parent", 0); got != "parent" {
		t.Errorf("entry destination %q", got)
	}
	if got := wire.ItemDestination("parent", 1); got != "child" {
		t.Errorf("form destination %q", got)
	}
	if _, ok := wire.ItemIdentity("parent", 1); !ok {
		t.Error("the form has no identity")
	}
	unknown := wire
	form := *wire.Form
	form.RaisedAtMs = 0
	unknown.Form = &form
	if identity, ok := unknown.ItemIdentity("parent", 1); ok {
		t.Errorf("a form with an unknown raise time has no notify identity: %s", identity)
	}
	if _, ok := unknown.ItemIdentity("parent", 0); !ok {
		t.Error("the entry lost its identity")
	}
}

func feedCursor(incarnation string, sequence uint64) RuntimeCursor {
	return RuntimeCursor{Incarnation: incarnation, Sequence: sequence}
}

func feedSession(id string) RuntimeSessionView {
	return RuntimeSessionView{SessionID: id, PolicyConfigKeys: []string{}}
}

// feedWire sends a value through the wire encoding, as the daemon
// connection does.
func feedWire[T any](t *testing.T, value T) T {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded T
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode %s: %v", encoded, err)
	}
	return decoded
}

func TestOwnershipOnlyDeltaReachesScopedReplicaAndIgnoresHiddenRows(t *testing.T) {
	var before RuntimeProjection
	record := func(id, state string) core.SessionRecord {
		var record core.SessionRecord
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{
			"id": %q, "title": %q, "state": %q, "harness_kind": "codex",
			"last_profile": "profile", "bundle_id": "project", "target_template_id": "local",
			"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"
		}`, id, id, state)), &record); err != nil {
			t.Fatal(err)
		}
		return record
	}
	before.Records.Insert("running", record("running", "running"))
	before.Records.Insert("stopped", record("stopped", "stopped"))
	legacySnapshot := feedWire(t, before)
	if !legacySnapshot.EnvironmentOwners.IsEmpty() {
		t.Fatal("a snapshot without owners decodes with some")
	}

	after := before
	after.EnvironmentOwners.Insert("running", "owner")
	after.EnvironmentOwners.Insert("stopped", "stopped")
	initial := NewScopedProjection(&before, map[string]struct{}{})
	next := initial.Advance(&before, &after)
	delta := RuntimeDeltaBetween(&initial.Projection, &next.Projection)
	if len(delta.Records) != 0 {
		t.Fatalf("records %v", delta.Records)
	}
	if len(delta.EnvironmentOwners) != 1 || delta.EnvironmentOwners[0].ID != "running" ||
		delta.EnvironmentOwners[0].Value == nil || *delta.EnvironmentOwners[0].Value != "owner" {
		t.Fatalf("owners %+v", delta.EnvironmentOwners)
	}
	if delta.IsEmpty() {
		t.Fatal("an ownership change is empty")
	}
	delta = feedWire(t, delta)
	replica := initial.Projection
	delta.apply(&replica)
	if !replica.EnvironmentOwners.Equal(next.Projection.EnvironmentOwners, feedComparableEqual[string]) {
		t.Fatal("the replica's owners differ")
	}

	deleted := after
	deleted.EnvironmentOwners.Remove("running")
	next = next.Advance(&after, &deleted)
	change := RuntimeDeltaBetween(&replica, &next.Projection)
	change.apply(&replica)
	if !replica.EnvironmentOwners.IsEmpty() {
		t.Fatal("the removed owner survived")
	}
}

func TestNativeBrowserProjectPathsDoNotBreakControlFrames(t *testing.T) {
	var before RuntimeProjection
	after := before
	directory := "/project-\xff"
	after.Metadata.MountHistory.Insert("local", []string{directory})
	delta := RuntimeDeltaBetween(&before, &after)
	held, _ := delta.Metadata.MountHistory.Get("local")
	if !slices.Equal(held, []string{directory}) {
		t.Fatalf("mount history %q", held)
	}
	encoded, err := json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	var decoded RuntimeDelta
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.Metadata.MountHistory.IsEmpty() {
		t.Fatal("mount history crossed the wire")
	}
}

// Hard-won: AFK review #3: a coalesced feed hid transitions with equal availability.
func TestReplicaAppliesAddUpdateDeleteAtomicallyAndIgnoresDuplicates(t *testing.T) {
	var first RuntimeProjection
	first.Metadata.OperatorPresence = core.OperatorPresence{Away: true, Revision: 1}
	first.Sessions.Insert("old", feedSession("old"))
	next := first
	// The intermediate here revision2 was coalesced away by the watch feed.
	next.Metadata.OperatorPresence.Revision = 3
	next.Sessions.Remove("old")
	next.Sessions.Insert("new", feedSession("new"))
	firstCopy := first
	initial := RuntimeFrame{Kind: RuntimeFrameSnapshot, Cursor: feedCursor("a", 1), Projection: &firstCopy}
	changes := RuntimeDeltaBetween(&first, &next)
	delta := feedWire(t, RuntimeFrame{Kind: RuntimeFrameDelta, From: feedCursor("a", 1), Cursor: feedCursor("a", 2), Changes: &changes})
	var replica RuntimeReplica
	if _, err := replica.Apply(initial); err != nil {
		t.Fatal(err)
	}
	retained := replica.Projection
	applied, err := replica.Apply(delta)
	if err != nil || !applied {
		t.Fatalf("applied %v, %v", applied, err)
	}
	if !replica.Projection.Equal(&next) {
		t.Fatal("the replica differs from the publication")
	}
	if applied, _ := replica.Apply(delta); applied {
		t.Fatal("a duplicate delta applied")
	}
	if !retained.Sessions.ContainsKey("old") || retained.Sessions.ContainsKey("new") {
		t.Fatal("applying changed a retained projection")
	}
	next.Sessions.GetMut("new").Connected = true
	update := RuntimeDeltaBetween(&replica.Projection, &next)
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameDelta, From: feedCursor("a", 2), Cursor: feedCursor("a", 3), Changes: &update}); err != nil {
		t.Fatal(err)
	}
	if !replica.Projection.Sessions.GetShared("new").Connected {
		t.Fatal("the update was not applied")
	}
}

func TestAGapOrWrongIncarnationNeverPartiallyAppliesABatch(t *testing.T) {
	cursor := feedCursor("a", 4)
	replica := RuntimeReplica{Cursor: &cursor}
	before := replica.Projection
	for _, from := range []RuntimeCursor{feedCursor("a", 3), feedCursor("b", 4)} {
		unexpected := feedSession("unexpected")
		changes := RuntimeDelta{Sessions: KeyChanges[RuntimeSessionView]{{ID: "unexpected", Value: &unexpected}}}
		if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameDelta, From: from, Cursor: feedCursor("a", 5), Changes: &changes}); err == nil {
			t.Fatalf("a delta from %+v applied", from)
		}
		if !replica.Projection.Equal(&before) {
			t.Fatal("a refused delta changed the projection")
		}
	}
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameResetRequired}); err != nil {
		t.Fatal(err)
	}
	if replica.Cursor != nil {
		t.Fatal("a reset kept the cursor")
	}
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameSnapshot, Cursor: feedCursor("b", 1), Projection: &RuntimeProjection{}}); err != nil {
		t.Fatal(err)
	}
	if replica.Cursor == nil || !replica.Cursor.Equal(feedCursor("b", 1)) {
		t.Fatalf("cursor %+v", replica.Cursor)
	}
}

func feedAgentItem(position uint64, text string) *core.TranscriptItem {
	chunk, _ := json.Marshal(map[string]any{"content": map[string]string{"type": "text", "text": text}})
	ordinal := position
	return &core.TranscriptItem{
		StableID:                  fmt.Sprintf("agent:%d", position),
		Position:                  position,
		LatestContentEventOrdinal: &ordinal,
		CreatedAtMs:               int64(position),
		LastChangedAtMs:           int64(position),
		Body:                      core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}},
	}
}

func feedMaterialized(items []*core.TranscriptItem) core.MaterializedSession {
	session := core.MaterializedSessionEmpty("s")
	if len(items) > 0 {
		session.AppliedEventOrdinal = items[len(items)-1].Position
	}
	session.Transcript = items
	return session
}

func feedProjectionWith(tail *SessionTail) RuntimeProjection {
	var projection RuntimeProjection
	projection.Transcripts.Insert("s", *tail)
	return projection
}

func feedReplyJSON(t *testing.T, tail *SessionTail) string {
	t.Helper()
	encoded, err := json.Marshal(feedWire(t, SessionTailReplyOf(tail)))
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// A client that fetched a tail at one cursor and then applies the deltas
// after it holds exactly the daemon's tail, through appends, in-place edits,
// removals, the tail bound, and a projection reloaded with new pointers.
// Unchanged items keep their pointers on the client.
func TestAFetchedTailFollowsItsDeltasToTheDaemonsTail(t *testing.T) {
	const limit = 40
	// 4 KiB per item: well past 64 KiB in the tail and in each step.
	text := func(n uint64) string { return fmt.Sprintf("%04d %s", n, strings.Repeat("lorem ipsum ", 340)) }
	var items []*core.TranscriptItem
	for position := uint64(1); position <= 48; position++ {
		items = append(items, feedAgentItem(position, text(position)))
	}
	window := core.ProjectionWindow{}
	session := feedMaterialized(items)
	daemon := SessionTailOf(&session, &window, limit)
	if daemon.Items.Len() != limit || daemon.Window.OmittedItems != 8 {
		t.Fatalf("items %d, omitted %d", daemon.Items.Len(), daemon.Window.OmittedItems)
	}
	cursor := feedCursor("a", 1)
	replica := RuntimeReplica{Cursor: &cursor}
	fetched := feedWire(t, SessionTailReplyOf(&daemon))
	if fetched.Kind != SessionTailReplyTail {
		t.Fatal("a tail was published")
	}
	replica.Projection.Transcripts.Insert("s", SessionTailFromParts(*fetched.Header, fetched.Window, fetched.Items))
	// Daemon-local watermarks are deliberately absent from the transport.
	held := replica.Projection.Transcripts.GetShared("s")
	if feedReplyJSON(t, held) != feedReplyJSON(t, &daemon) {
		t.Fatal("the fetched tail differs from the daemon's")
	}
	withAnswer := daemon
	answered, accepted, turnStart := uint64(50), uint64(1), uint64(2)
	withAnswer.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{
		AnsweredThrough:   &answered,
		CommandID:         "task",
		AcceptedOrdinal:   &accepted,
		TurnStartPosition: &turnStart,
		CompletedOrdinal:  50,
		CompletedAtMs:     100,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	reply, err := json.Marshal(SessionTailReplyOf(&withAnswer))
	if err != nil {
		t.Fatal(err)
	}
	if outcomeCarriesAnsweredThrough(t, reply) {
		t.Fatal("a reply carried answered_through")
	}
	if *withAnswer.Header.LastTurnOutcome.AnsweredThrough != 50 {
		t.Fatal("serializing changed the held outcome")
	}
	header := withAnswer.Header
	encoded, err := json.Marshal(TranscriptItems{Header: &header})
	if err != nil {
		t.Fatal(err)
	}
	if outcomeCarriesAnsweredThrough(t, encoded) {
		t.Fatal("a delta header carried answered_through")
	}

	steps := []func(items *[]*core.TranscriptItem){
		// A streamed message gains text: a new pointer for one item.
		func(items *[]*core.TranscriptItem) {
			(*items)[len(*items)-1] = feedAgentItem(48, "grown")
		},
		// New messages arrive and push the oldest out of the bound.
		func(items *[]*core.TranscriptItem) {
			for n := uint64(49); n <= 55; n++ {
				*items = append(*items, feedAgentItem(n, "new"))
			}
		},
		// A message inside the tail is removed.
		func(items *[]*core.TranscriptItem) {
			*items = slices.DeleteFunc(*items, func(item *core.TranscriptItem) bool { return item.Position == 30 })
		},
		// The projection is reloaded from the store: every pointer is new,
		// and one item's content changed (retention compaction).
		func(items *[]*core.TranscriptItem) {
			for i, item := range *items {
				if item.Position == 20 {
					(*items)[i] = feedAgentItem(20, "compacted")
				} else {
					copied := *item
					(*items)[i] = &copied
				}
			}
		},
	}
	sequence := uint64(1)
	for _, step := range steps {
		beforeDaemon := daemon
		heldBefore := *replica.Projection.Transcripts.GetShared("s")
		step(&items)
		published := feedMaterialized(slices.Clone(items))
		daemon.Publish(&published, &window, limit)
		beforeProjection, afterProjection := feedProjectionWith(&beforeDaemon), feedProjectionWith(&daemon)
		delta := feedWire(t, RuntimeDeltaBetween(&beforeProjection, &afterProjection))
		sequence++
		if _, err := replica.Apply(RuntimeFrame{
			Kind: RuntimeFrameDelta, From: feedCursor("a", sequence-1), Cursor: feedCursor("a", sequence), Changes: &delta,
		}); err != nil {
			t.Fatal(err)
		}
		held := replica.Projection.Transcripts.GetShared("s")
		if feedReplyJSON(t, held) != feedReplyJSON(t, &daemon) {
			t.Fatalf("after step %d the replica differs", sequence-1)
		}
		heldMaterialized, daemonMaterialized := held.Materialized(), daemon.Materialized()
		if !feedJSONEqual(&heldMaterialized, &daemonMaterialized) {
			t.Fatalf("after step %d the materialized projections differ", sequence-1)
		}
		for key, now := range held.Items.All() {
			before := heldBefore.Items.GetShared(key)
			if before != nil && TranscriptItemEqual(*before, *now) && *before != *now {
				t.Fatalf("unchanged item %v kept its pointer", key.TailKey())
			}
		}
	}
	reloaded := replica.Projection.Transcripts.GetShared("s")
	var compacted *core.TranscriptItem
	for item := range reloaded.itemValues() {
		if item.Position == 20 {
			compacted = item
		}
		if item.Position == 30 {
			t.Fatal("the removed item came back")
		}
	}
	if compacted == nil {
		t.Fatal("position 20 is inside the bound")
	}
	if !TranscriptItemEqual(compacted, feedAgentItem(20, "compacted")) {
		t.Fatal("the compacted content was not applied")
	}
	if reloaded.Items.Len() != limit {
		t.Fatalf("items %d", reloaded.Items.Len())
	}
}

// A client follows only the tails it holds. A tail it does not hold is
// fetched at a cursor of its own, a refetch marker drops the held one, and a
// new snapshot drops them all.
func TestOnlyHeldTailsAreFollowedAndASnapshotDropsThem(t *testing.T) {
	one := feedMaterialized([]*core.TranscriptItem{feedAgentItem(1, "one")})
	tail := SessionTailOf(&one, &core.ProjectionWindow{}, 8)
	grown := tail
	two := feedMaterialized([]*core.TranscriptItem{feedAgentItem(1, "one"), feedAgentItem(2, "two")})
	grown.Publish(&two, &core.ProjectionWindow{}, 8)
	cursor := feedCursor("a", 1)
	replica := RuntimeReplica{Cursor: &cursor}
	tailProjection, grownProjection := feedProjectionWith(&tail), feedProjectionWith(&grown)
	changes := RuntimeDeltaBetween(&tailProjection, &grownProjection)
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameDelta, From: feedCursor("a", 1), Cursor: feedCursor("a", 2), Changes: &changes}); err != nil {
		t.Fatal(err)
	}
	if !replica.Projection.Transcripts.IsEmpty() {
		t.Fatal("a change to a tail the client never fetched is not applied")
	}
	replica.Projection.Transcripts.Insert("s", grown)
	refetch := RuntimeDelta{Transcripts: []KeyedTranscriptChange{{ID: "s", Change: TranscriptChange{Kind: TranscriptChangeRefetch}}}}
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameDelta, From: feedCursor("a", 2), Cursor: feedCursor("a", 3), Changes: &refetch}); err != nil {
		t.Fatal(err)
	}
	if !replica.Projection.Transcripts.IsEmpty() {
		t.Fatal("a refetch kept the tail")
	}
	replica.Projection.Transcripts.Insert("s", grown)
	snapshotProjection := feedProjectionWith(&tail)
	snapshot := feedWire(t, RuntimeFrame{Kind: RuntimeFrameSnapshot, Cursor: feedCursor("b", 1), Projection: &snapshotProjection})
	if _, err := replica.Apply(snapshot); err != nil {
		t.Fatal(err)
	}
	if !replica.Projection.Transcripts.IsEmpty() {
		t.Fatal("a snapshot carries no tails, so a new daemon's are fetched again")
	}
}

// The feed keeps launch preferences flattened in RuntimeMetadata.
func TestLaunchPreferencesStayFlattenedInTheFeedMetadata(t *testing.T) {
	state := core.NewStateState()
	encoded, err := json.Marshal(RuntimeMetadata{LaunchPreferences: state.LaunchPreferences()})
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire["last_subagent_policies"]) != `{}` {
		t.Fatalf("flattened members: %s", encoded)
	}
	if _, nested := wire["launch_preferences"]; nested {
		t.Fatalf("the preferences must not nest under their field name: %s", encoded)
	}
	var metadata RuntimeMetadata
	if err := json.Unmarshal(encoded, &metadata); err != nil {
		t.Fatal(err)
	}
}

// outcomeCarriesAnsweredThrough reports whether the JSON's header carries a
// last_turn_outcome with an answered_through member.
func outcomeCarriesAnsweredThrough(t *testing.T, data []byte) bool {
	t.Helper()
	var decoded struct {
		Header struct {
			LastTurnOutcome map[string]json.RawMessage `json:"last_turn_outcome"`
		} `json:"header"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	_, found := decoded.Header.LastTurnOutcome["answered_through"]
	return found
}

func TestDecisionRuntimeFeedDeltaRoundTrip(t *testing.T) {
	var before, after RuntimeProjection
	after.DecisionCards.Insert("dec_a", core.DecisionCard{DecisionID: "dec_a", SessionID: "s", Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}})
	delta := RuntimeDeltaBetween(&before, &after)
	if delta.IsEmpty() || delta.Metadata != nil {
		t.Fatalf("card change must be its own delta member: %#v", delta)
	}
	data, err := json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	var decoded RuntimeDelta
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	decoded.apply(&before)
	if card := before.DecisionCards.GetShared("dec_a"); card == nil || card.Headline != "Choose" {
		t.Fatalf("round trip: %#v", core.SortedDecisionCards(before.DecisionCards))
	}
	after.DecisionCards.Remove("dec_a")
	cleared := RuntimeDeltaBetween(&before, &after)
	if len(cleared.DecisionCards) != 1 || cleared.DecisionCards[0].Value != nil {
		t.Fatalf("card removal omitted from delta: %#v", cleared)
	}
}

// oversizedDecisionCards builds a deck larger than one runtime frame.
func oversizedDecisionCards(t *testing.T) RuntimeProjection {
	t.Helper()
	var projection RuntimeProjection
	total := 0
	for i := range 160 {
		card := core.DecisionCard{
			DecisionID:  fmt.Sprintf("dec_%03d", i),
			SessionID:   "lead",
			Status:      core.DecisionCardStatusOpen,
			CreatedAtMs: int64(i),
			Headline:    "Choose",
			Options:     []core.DecisionOption{{ID: "a", Label: "A"}},
			Evidence:    []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: strings.Repeat("x", 60*1024)}},
		}
		encoded, err := core.SerdeJSON(card)
		if err != nil {
			t.Fatal(err)
		}
		total += len(encoded)
		projection.DecisionCards.Insert(card.DecisionID, card)
	}
	if total <= core.MaxFrameBytes {
		t.Fatalf("the cards are %d bytes, which fit in one frame", total)
	}
	return projection
}

// The open cards have no size bound, so they never travel inside a snapshot
// frame or a bootstrap, and a replica that took either has to stream them.
func TestOpenDecisionCardsNeverRideInASnapshotAndLeaveTheReplicaUnsynced(t *testing.T) {
	projection := oversizedDecisionCards(t)
	cursor := RuntimeCursor{Incarnation: "runtime", Sequence: 4}
	frame := RuntimeFrame{Kind: RuntimeFrameSnapshot, Cursor: cursor, Projection: &projection}
	encoded, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := json.Marshal(RuntimeBootstrap{Cursor: cursor, Projection: projection})
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > core.MaxFrameBytes/100 || len(bootstrap) > core.MaxFrameBytes/100 || strings.Contains(string(encoded)+string(bootstrap), "decision_cards") {
		t.Fatalf("snapshot %d bytes, bootstrap %d bytes", len(encoded), len(bootstrap))
	}

	replica := RuntimeBootstrap{Cursor: cursor, Projection: projection}.IntoReplica()
	if replica.DecisionCardsSynced {
		t.Fatal("a bootstrap carries no cards, so the replica is not synced")
	}
	replica.DecisionCardsSynced = true
	next := cursor
	next.Sequence++
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameDelta, From: cursor, Cursor: next, Changes: &RuntimeDelta{}}); err != nil || !replica.DecisionCardsSynced {
		t.Fatalf("a delta keeps the cards held: synced %v, %v", replica.DecisionCardsSynced, err)
	}
	held := replica.Projection.DecisionCards.Len()
	if held == 0 {
		t.Fatal("the replica holds no cards to keep")
	}
	snapshot := func(cursor RuntimeCursor) {
		t.Helper()
		if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameSnapshot, Cursor: cursor, Projection: &RuntimeProjection{}}); err != nil {
			t.Fatal(err)
		}
	}
	// The cards are the same in every scope: a snapshot that only changes the
	// scope, at the cursor the cards are held at, keeps them synced.
	snapshot(next)
	if !replica.DecisionCardsSynced || replica.DecisionCardsDeltaFrom != nil || replica.Projection.DecisionCards.Len() != held {
		t.Fatalf("a scope change at the same cursor: synced %v, from %v, %d cards", replica.DecisionCardsSynced, replica.DecisionCardsDeltaFrom, replica.Projection.DecisionCards.Len())
	}
	// At a later cursor of the same daemon they are held at the earlier one,
	// and only what changed since is read.
	later := next
	later.Sequence += 3
	snapshot(later)
	if replica.DecisionCardsSynced || replica.DecisionCardsDeltaFrom == nil || !replica.DecisionCardsDeltaFrom.Equal(next) || replica.Projection.DecisionCards.Len() != held {
		t.Fatalf("a scope change at a later cursor: synced %v, from %v, %d cards", replica.DecisionCardsSynced, replica.DecisionCardsDeltaFrom, replica.Projection.DecisionCards.Len())
	}
	// Still waiting for them: the earlier base is kept.
	latest := later
	latest.Sequence += 2
	snapshot(latest)
	if replica.DecisionCardsSynced || replica.DecisionCardsDeltaFrom == nil || !replica.DecisionCardsDeltaFrom.Equal(next) {
		t.Fatalf("a scope change while waiting: synced %v, from %v", replica.DecisionCardsSynced, replica.DecisionCardsDeltaFrom)
	}
	// Another daemon, or a reset, starts the cards again.
	otherDaemon := latest
	otherDaemon.Incarnation = "another-daemon"
	snapshot(otherDaemon)
	if replica.DecisionCardsSynced || replica.DecisionCardsDeltaFrom != nil || replica.Projection.DecisionCards.Len() != 0 {
		t.Fatalf("a snapshot of another daemon: synced %v, from %v, %d cards", replica.DecisionCardsSynced, replica.DecisionCardsDeltaFrom, replica.Projection.DecisionCards.Len())
	}
	replica.DecisionCardsSynced = true
	replica.Projection.DecisionCards.Insert("dec_held", core.DecisionCard{DecisionID: "dec_held"})
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameResetRequired}); err != nil || replica.DecisionCardsSynced || replica.DecisionCardsDeltaFrom != nil {
		t.Fatalf("a reset leaves the cards behind: synced %v, %v", replica.DecisionCardsSynced, err)
	}
	snapshot(latest)
	if replica.DecisionCardsSynced || replica.DecisionCardsDeltaFrom != nil || replica.Projection.DecisionCards.Len() != 0 {
		t.Fatalf("a snapshot after a reset kept cards: synced %v, from %v", replica.DecisionCardsSynced, replica.DecisionCardsDeltaFrom)
	}
}

// One card among many, and a card in a stopped session, ride the delta and
// keep their session in scope.
func TestDecisionCardDeltaAppliesOneCardAndScopeKeepsItsSession(t *testing.T) {
	before := oversizedDecisionCards(t)
	after := before
	after.DecisionCards.Insert("dec_new", core.DecisionCard{DecisionID: "dec_new", SessionID: "stopped", Headline: "Choose"})
	after.Records.Insert("stopped", core.SessionRecord{ID: "stopped", State: core.SessionStateStopped})
	delta := RuntimeDeltaBetween(&before, &after)
	encoded, err := json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.DecisionCards) != 1 || len(encoded) > 4096 {
		t.Fatalf("one new card among 160 sent %d changes in %d bytes", len(delta.DecisionCards), len(encoded))
	}
	scoped := NewScopedProjection(&after, nil)
	if !scoped.Projection.Records.ContainsKey("stopped") || scoped.Projection.DecisionCards.Len() != 161 {
		t.Fatal("a stopped session with an open card left the scope")
	}
	base := NewScopedProjection(&before, nil)
	advanced := base.Advance(&before, &after)
	if !advanced.Projection.Records.ContainsKey("stopped") || advanced.Projection.DecisionCards.Len() != 161 {
		t.Fatal("advancing did not follow the card")
	}
}

// A delta that defers its cards is still a delta: its other changes apply,
// and the replica reads the cards between the two cursors, keeping the ones it
// holds. A replica already waiting for cards keeps the earlier base.
func TestDeferredDecisionCardsKeepTheReplicaOnItsDeltaAndNameTheBase(t *testing.T) {
	deferred := &RuntimeDelta{DecisionCardsDeferred: true}
	if deferred.IsEmpty() {
		t.Fatal("a delta that defers its cards is empty")
	}
	var revision uint64 = 7
	deferred.Revision = &revision
	base := RuntimeCursor{Incarnation: "runtime", Sequence: 1}
	next := RuntimeCursor{Incarnation: "runtime", Sequence: 2}
	last := RuntimeCursor{Incarnation: "runtime", Sequence: 3}

	replica := RuntimeBootstrap{Cursor: base}.IntoReplica()
	replica.DecisionCardsSynced = true
	replica.Projection.DecisionCards.Insert("dec_held", core.DecisionCard{DecisionID: "dec_held"})
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameDelta, From: base, Cursor: next, Changes: deferred}); err != nil {
		t.Fatal(err)
	}
	if replica.Projection.Revision != 7 || replica.DecisionCardsSynced || replica.DecisionCardsDeltaFrom == nil || !replica.DecisionCardsDeltaFrom.Equal(base) {
		t.Fatalf("revision %d, synced %v, from %v", replica.Projection.Revision, replica.DecisionCardsSynced, replica.DecisionCardsDeltaFrom)
	}
	if !replica.Projection.DecisionCards.ContainsKey("dec_held") {
		t.Fatal("the cards held were dropped before the stream read")
	}
	// Still waiting: a later deferral keeps the earlier base.
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameDelta, From: next, Cursor: last, Changes: deferred}); err != nil {
		t.Fatal(err)
	}
	if replica.DecisionCardsDeltaFrom == nil || !replica.DecisionCardsDeltaFrom.Equal(base) {
		t.Fatalf("the base moved to %v", replica.DecisionCardsDeltaFrom)
	}
	// A reset starts from nothing, and so does a snapshot after it.
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameResetRequired}); err != nil || replica.DecisionCardsDeltaFrom != nil {
		t.Fatalf("a reset kept the base %v: %v", replica.DecisionCardsDeltaFrom, err)
	}
	if _, err := replica.Apply(RuntimeFrame{Kind: RuntimeFrameSnapshot, Cursor: last, Projection: &RuntimeProjection{}}); err != nil || replica.DecisionCardsDeltaFrom != nil || replica.DecisionCardsSynced {
		t.Fatalf("a snapshot after a reset kept the base %v: %v", replica.DecisionCardsDeltaFrom, err)
	}
}

// A session with open cards stays in the scope while it has any, and leaves
// with the last one; the cards are followed by what changed, so a deck that
// did not change is not looked at again.
func TestScopedProjectionFollowsSessionsWithOpenCardsByTheCardsThatChange(t *testing.T) {
	record := func(id string, state core.SessionState) core.SessionRecord {
		return core.SessionRecord{ID: id, State: state}
	}
	card := func(id, session string) core.DecisionCard {
		return core.DecisionCard{DecisionID: id, SessionID: session, Headline: "Choose"}
	}
	var full RuntimeProjection
	for _, id := range []string{"stopped", "other"} {
		full.Records.Insert(id, record(id, core.SessionStateStopped))
	}
	full.Records.Insert("live", record("live", core.SessionStateRunning))
	full.DecisionCards.Insert("c1", card("c1", "stopped"))
	full.DecisionCards.Insert("c2", card("c2", "stopped"))
	full.DecisionCards.Insert("c3", card("c3", "other"))

	scoped := NewScopedProjection(&full, nil)
	if !scoped.Projection.Records.ContainsKey("stopped") || !scoped.Projection.Records.ContainsKey("other") {
		t.Fatal("sessions with open cards are not in the scope")
	}
	advance := func(before, after *RuntimeProjection) {
		t.Helper()
		scoped = scoped.Advance(before, after)
	}
	step := func(edit func(*RuntimeProjection)) *RuntimeProjection {
		after := full
		edit(&after)
		advance(&full, &after)
		full = after
		return &full
	}
	step(func(p *RuntimeProjection) { p.DecisionCards.Remove("c2") })
	if !scoped.Projection.Records.ContainsKey("stopped") {
		t.Fatal("a session left the scope with a card still open")
	}
	step(func(p *RuntimeProjection) { p.DecisionCards.Remove("c1") })
	if scoped.Projection.Records.ContainsKey("stopped") || !scoped.Projection.Records.ContainsKey("other") {
		t.Fatalf("closing the last card did not drop exactly its session: %v", scoped.Projection.Records.Keys())
	}
	step(func(p *RuntimeProjection) { p.DecisionCards.Insert("c4", card("c4", "stopped")) })
	if !scoped.Projection.Records.ContainsKey("stopped") {
		t.Fatal("a new card did not bring its session into the scope")
	}
	// A card that moves between sessions moves the session with it.
	step(func(p *RuntimeProjection) { p.DecisionCards.Insert("c3", card("c3", "stopped")) })
	if scoped.Projection.Records.ContainsKey("other") || !scoped.Projection.Records.ContainsKey("stopped") {
		t.Fatal("a card that changed session left its old session in scope")
	}

	// An unrelated change with the deck untouched leaves the counts as they
	// are: a card the selection never counted does not count after it.
	ghost := full
	ghost.Records.Insert("ghost", record("ghost", core.SessionStateStopped))
	ghost.DecisionCards.Insert("ghost-card", card("ghost-card", "ghost"))
	scoped = NewScopedProjection(&full, nil)
	after := ghost
	after.Records.Insert("live", core.SessionRecord{ID: "live", State: core.SessionStateRunning, LastError: new(string)})
	before := ghost
	scoped = scoped.Advance(&before, &after)
	if scoped.Projection.Records.ContainsKey("ghost") {
		t.Fatal("an unchanged deck was walked again")
	}
}

func TestRuntimeMetadataContainerSizesOmittedWhenEmpty(t *testing.T) {
	var metadata RuntimeMetadata
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["container_sizes"]; ok {
		t.Fatal("empty container_sizes present")
	}
	metadata.ContainerSizes.Insert("host", core.HostContainerSize{})
	encoded, err = json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["container_sizes"]; !ok {
		t.Fatal("nonempty container_sizes missing")
	}
}

func TestTranscriptItemEqualRawJSON(t *testing.T) {
	a := &core.TranscriptItem{Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"text":"hello"}`)}}}
	b := &core.TranscriptItem{Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"text":"hello"}`)}}}
	if !TranscriptItemEqual(a, b) {
		t.Fatal("equal bodies")
	}
	b.Body = core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"text":"different"}`)}}
	if TranscriptItemEqual(a, b) {
		t.Fatal("different bodies")
	}
	a.Body = core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{`)}}
	b.Body = a.Body
	if TranscriptItemEqual(a, b) {
		t.Fatal("invalid JSON must not compare equal")
	}
	a.Body = core.TranscriptBodyAgent{}
	b.Body = core.TranscriptBodyAgent{Chunks: []json.RawMessage{}}
	left, err := json.Marshal(a.Body)
	if err != nil {
		t.Fatal(err)
	}
	right, err := json.Marshal(b.Body)
	if err != nil {
		t.Fatal(err)
	}
	if TranscriptItemEqual(a, b) != slices.Equal(left, right) {
		t.Fatalf("nil vs empty slice parity mismatch: got %v want %v", TranscriptItemEqual(a, b), slices.Equal(left, right))
	}
}

func TestSessionVerdictIdleAndWorkCompleteEquality(t *testing.T) {
	left := SessionVerdict{SubtreeIdle: true, WorkComplete: &core.WorkCompleteNotice{EpisodeID: "one", CompletedOrdinal: 3}}
	right := left
	value := *left.WorkComplete
	right.WorkComplete = &value
	if !left.Equal(right) {
		t.Fatal("equal notices compared by pointer")
	}
	right.WorkComplete.EpisodeID = "two"
	if left.Equal(right) {
		t.Fatal("different notices compare equal")
	}
	right = left
	right.SubtreeIdle = false
	if left.Equal(right) {
		t.Fatal("different subtree idle values compare equal")
	}
}

func TestDashboardIdleSnapshotStaysInternal(t *testing.T) {
	var projection RuntimeProjection
	projection.DashboardIdle.Insert("secret-id", DashboardIdleSnapshot{OwnState: core.DashboardIdleIdle})
	encoded, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "secret-id") || strings.Contains(string(encoded), "DashboardIdle") {
		t.Fatalf("internal dashboard state leaked: %s", encoded)
	}
}

func TestPriorityDeltaRoundTripAndTerminalScope(t *testing.T) {
	before := RuntimeProjection{}
	after := before
	after.PriorityNotifications = &core.PriorityNotifications{Incarnation: "i", Revision: 1, Items: []core.PriorityItem{{ID: "reply:s:r", SessionID: "s"}}, WaitingSessionIDs: []string{"s"}, Count: 1}
	after.PriorityActivity = &core.PriorityActivity{Incarnation: "i", Revision: 1, Items: []core.PriorityItem{{ID: "launch:l", Kind: core.PriorityKindLaunch}, {ID: "reply:s:r", SessionID: "s", Kind: core.PriorityKindFollowUp}}, HighWaterSeq: 4}
	delta := RuntimeDeltaBetween(&before, &after)
	if delta.IsEmpty() || delta.PriorityNotifications == nil || delta.PriorityActivity == nil {
		t.Fatalf("delta: %+v", delta)
	}
	encoded, err := json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	var decoded RuntimeDelta
	if err = json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	decoded.apply(&before)
	if !before.Equal(&after) {
		t.Fatal("round trip differs")
	}
	scoped := NewScopedProjection(&after, nil)
	if len(scoped.Projection.PriorityActivity.Items) != 1 || scoped.Projection.PriorityActivity.Items[0].Kind == core.PriorityKindLaunch || scoped.Projection.PriorityActivity.HighWaterSeq != 4 {
		t.Fatalf("terminal scope: %+v", scoped.Projection.PriorityActivity)
	}
}

func TestStreamingRuntimeFrameWire(t *testing.T) {
	const cursor = `{"alert_sequence":0,"incarnation":"","sequence":0}`
	const delta = `{"revision":null,"records":[],"subagents":[],"sessions":[],"verdicts":[],"moves":[],"native_agents":[],"session_cpu":[],"metadata":null}`
	metadata := RuntimeMetadata{}
	metadata.UnreadFrontiers.Insert("session", 42)
	raw, err := metadata.MarshalJSON()
	if err != nil || strings.Contains(string(raw), `"container_sizes":`) || !strings.Contains(string(raw), `"unread_frontiers":{"session":42}`) {
		t.Fatalf("metadata %s, %v", raw, err)
	}
	projection := RuntimeProjection{Metadata: metadata}
	snapshot, err := core.SerdeJSON(projection)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		frame RuntimeFrame
		want  string
	}{
		{RuntimeFrame{Kind: RuntimeFrameResetRequired}, `"ResetRequired"`},
		{RuntimeFrame{Kind: RuntimeFrameSnapshot, Projection: &projection}, `{"Snapshot":{"cursor":` + cursor + `,"projection":` + string(snapshot) + `}}`},
		{RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{}}, `{"Delta":{"from":` + cursor + `,"cursor":` + cursor + `,"changes":` + delta + `}}`},
		{RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{Metadata: &metadata}}, `{"Delta":{"from":` + cursor + `,"cursor":` + cursor + `,"changes":` + strings.TrimSuffix(delta, "null}") + string(raw) + `}}}`},
	} {
		data, err := core.SerdeJSON(tc.frame)
		if err != nil || string(data) != tc.want {
			t.Fatalf("frame %s, %v, want %s", data, err, tc.want)
		}
		decoded := feedWire(t, tc.frame)
		if decoded.Kind != tc.frame.Kind {
			t.Fatalf("kind %v", decoded.Kind)
		}
		if decoded.Projection != nil && !decoded.Projection.Metadata.UnreadFrontiers.ContainsKey("session") {
			t.Fatal("snapshot lost metadata")
		}
		if tc.frame.Changes != nil && tc.frame.Changes.Metadata != nil && (decoded.Changes.Metadata == nil || !decoded.Changes.Metadata.UnreadFrontiers.ContainsKey("session")) {
			t.Fatal("delta lost metadata")
		}
	}
}

func TestScopedMetadataFollowsRecordsAndAgents(t *testing.T) {
	var full RuntimeProjection
	full.Records.Insert("owner", core.SessionRecord{ID: "owner", State: core.SessionStateStopped})
	agent := core.NativeAgent{OwnerSessionID: "owner", SessionID: "agent"}
	id := agent.ViewID()
	full.NativeAgents.Insert(id, core.NativeAgentSummary{Agent: agent})
	for _, key := range []string{"owner", id} {
		full.Metadata.SessionAttention.Insert(key, core.SessionAttentionIdle)
		full.Metadata.UnreadFrontiers.Insert(key, 1)
		full.Metadata.NotificationDismissals.Insert(key, core.NotificationDismissalReadThrough{Value: 1})
	}
	scoped := NewScopedProjection(&full, nil)
	for i, state := range []core.SessionAttention{core.SessionAttentionUnread, core.SessionAttentionFailed, core.SessionAttentionFailed, core.SessionAttentionIdle} {
		after := full
		after.Metadata.SessionAttention.Insert("owner", state)
		if i == 0 || i == 2 {
			after.Metadata.UnreadFrontiers.Insert("owner", uint64(i+2))
			after.Metadata.NotificationDismissals.Insert("owner", core.NotificationDismissalReadThrough{Value: uint64(i + 2)})
			after.Metadata.SessionAttention.Insert(id, state)
		}
		next := scoped.Advance(&full, &after)
		fresh := NewScopedProjection(&after, nil)
		m := &next.Projection.Metadata
		if !m.Equal(&fresh.Projection.Metadata) {
			t.Fatalf("step %d differs from fresh scope", i)
		}
		visible := state == core.SessionAttentionFailed
		if m.SessionAttention.ContainsKey(id) != visible || m.SessionAttention.ContainsKey("owner") != visible ||
			m.UnreadFrontiers.ContainsKey("owner") != visible || m.NotificationDismissals.ContainsKey("owner") != visible ||
			m.UnreadFrontiers.ContainsKey(id) || m.NotificationDismissals.ContainsKey(id) {
			t.Fatalf("step %d wrong metadata scope", i)
		}
		delta := RuntimeDeltaBetween(&scoped.Projection, &next.Projection)
		if (delta.Metadata == nil) != (i == 0) {
			t.Fatalf("step %d unexpected metadata delta", i)
		}
		full, scoped = after, next
	}
}

func BenchmarkRuntimeFrameMarshalJSON(b *testing.B) {
	var m RuntimeMetadata
	for i := range 11238 {
		id := fmt.Sprintf("%032x", i)
		m.UnreadFrontiers.Insert(id, uint64(i))
		m.SessionAttention.Insert(id, core.SessionAttentionInactive)
	}
	frame := RuntimeFrame{Kind: RuntimeFrameDelta, From: feedCursor("daemon", 1), Cursor: feedCursor("daemon", 2), Changes: &RuntimeDelta{Metadata: &m}}
	b.ReportAllocs()
	for b.Loop() {
		data, err := core.SerdeJSON(frame)
		if err != nil {
			b.Fatal(err)
		}
		b.SetBytes(int64(len(data)))
	}
}

func TestFeedStandardJSONEncoders(t *testing.T) {
	for _, value := range []json.Marshaler{
		SessionListing{}, QuotaSnapshot{}, ProfileQuota{}, SortedStringSet(nil),
		RuntimeCursor{}, SessionVerdict{}, RuntimeProjection{}, RuntimeContainerCapacity{},
		NotificationCard{}, RuntimeMetadata{}, TailKey{}, SessionTailReply{Kind: SessionTailReplyNoTail},
		TranscriptItems{}, TranscriptChange{Kind: TranscriptChangeRemoved},
		SessionCpuView{State: SessionCpuViewUnavailable}, KeyChange[string]{ID: "session"},
		KeyedTranscriptChange{ID: "session", Change: TranscriptChange{Kind: TranscriptChangeRefetch}},
		RuntimeDelta{}, RuntimeFrame{Kind: RuntimeFrameDelta, Changes: &RuntimeDelta{}},
	} {
		t.Run(fmt.Sprintf("%T", value), func(t *testing.T) {
			expected, err := core.SerdeJSON(value)
			if err != nil {
				t.Fatal(err)
			}
			want := string(expected)
			if _, listing := value.(SessionListing); listing && want != `{"path":"","entries":[]}` {
				t.Fatalf("empty listing: %s", want)
			}
			got, err := json.Marshal(value)
			if err != nil || string(got) != want {
				t.Fatalf("Marshal got %s, %v, want %s", got, err, want)
			}
			var out strings.Builder
			if err := json.NewEncoder(&out).Encode(value); err != nil || out.String() != want+"\n" {
				t.Fatalf("Encode got %q, %v, want %s followed by newline", out.String(), err, want)
			}
		})
	}
}
