// Port of the tests in mj-client/src/runtime_feed.rs.

package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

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
	if runtime.GOOS == "windows" {
		t.Skip("unix only, as in Rust")
	}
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

func TestBrowserPromptBodiesCannotExhaustTheControlFrame(t *testing.T) {
	var first RuntimeProjection
	view := feedSession("queued")
	materialized := core.NewSharedSnapshot(RuntimeMaterializedSession{
		QueuedPrompts: []core.QueuedPrompt{{
			ID:          "large",
			Kind:        core.QueuedCommandKindPrompt{},
			Text:        strings.Repeat("x", MaxFrameBytes+1),
			Attachments: []core.Attachment{},
			CreatedAtMs: 8,
		}},
	})
	view.Materialized = &materialized
	first.Sessions.Insert("queued", view)
	second := first
	second.Sessions.GetMut("queued").Connected = true
	replacement := RuntimeDeltaBetween(&first, &second)
	encoded, err := json.Marshal(replacement)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) >= MaxFrameBytes {
		t.Fatalf("delta is %d bytes", len(encoded))
	}
	var delivered RuntimeDelta
	if err := json.Unmarshal(encoded, &delivered); err != nil {
		t.Fatal(err)
	}
	delivery := delivered.Sessions[0].Value
	if delivery == nil {
		t.Fatal("the session change was lost")
	}
	if delivery.Materialized != nil {
		t.Fatal("prompt bodies crossed the control frame")
	}
	if !delivery.Connected {
		t.Fatal("the connection change was lost")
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

// A daemon newer than this client serves configuration keys the client has
// no field for, at any depth. The client still reads the feed. Only the file
// loader refuses an unread key, because a person wrote it.
// Hard-won: #1557: an older TUI stopped refreshing sessions once a profile set a newer field
func TestAClientReadsConfigurationKeysAddedAfterItWasBuilt(t *testing.T) {
	var profile core.HarnessProfile
	if err := json.Unmarshal([]byte(`{"kind": "codex", "home": "/home/agent/codex"}`), &profile); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig().WithLocalTargets()
	config.Profiles["codex"] = profile
	metadata := RuntimeMetadata{Config: core.NewSharedSnapshot(config)}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	settingsSet(&value, settingsJSON(t, `{"setting": 1}`), "config", "a_later_section")
	settingsSet(&value, true, "config", "profiles", "codex", "a_later_profile_field")
	settingsSet(&value, "on", "config", "review", "a_later_review_field")
	settingsSet(&value, uint64(1), "config", "targets", "docker", "a_later_runtime_setting")
	settingsSet(&value, settingsJSON(t, `{"a_later_cache_field": 1}`), "config", "targets", "docker", "build_cache")
	var received RuntimeMetadata
	if err := settingsFromValue(value, &received); err != nil {
		t.Fatal(err)
	}
	if !feedJSONEqual(&received.Config.Get().Profiles, &config.Profiles) {
		t.Fatal("the profiles changed")
	}
	if !feedJSONEqual(&received.Config.Get().Review, &config.Review) {
		t.Fatal("the review settings changed")
	}

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(
		"version = %d\n[profiles.codex]\nkind = \"codex\"\nhome = \"/home/agent/codex\"\na_later_profile_field = true\n",
		core.ConfigVersion)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = core.ConfigLoadFrom(path)
	if err == nil || !strings.Contains(err.Error(), "`profiles.codex.a_later_profile_field`") {
		t.Fatalf("refusal %v", err)
	}
}

func TestDefaultTargetOriginSurvivesTheWireAndAnOlderDaemonSendsNone(t *testing.T) {
	metadata := RuntimeMetadata{Config: core.NewSharedSnapshot(core.DefaultConfig().WithLocalTargets())}
	metadata.FormHolders.Insert("parent", "child")
	metadata.DefaultTargets = sortedStringSet(metadata.Config.Get().DefaultTargets)
	if _, ok := metadata.DefaultTargets["docker"]; !ok {
		t.Fatal("docker is not a default target")
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	var received RuntimeMetadata
	if err := json.Unmarshal(encoded, &received); err != nil {
		t.Fatal(err)
	}
	if holder, _ := received.FormHolders.Get("parent"); holder != "child" {
		t.Fatalf("holder %q", holder)
	}
	// The config alone loses the origin; the field restores it.
	if received.Config.Get().IsDefaultTarget("docker") {
		t.Fatal("the config alone kept the origin")
	}
	installed := received.InstalledConfig()
	if !installed.IsDefaultTarget("docker") {
		t.Fatal("the installed config lost the origin")
	}
	value, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	object := value.(jsonvalue.Object)
	object.SwapDelete("default_targets")
	object.SwapDelete("form_holders")
	var older RuntimeMetadata
	if err := settingsFromValue(object, &older); err != nil {
		t.Fatal(err)
	}
	if !older.FormHolders.IsEmpty() {
		t.Fatal("an older daemon's holders are not empty")
	}
	olderInstalled := older.InstalledConfig()
	if olderInstalled.IsDefaultTarget("docker") {
		t.Fatal("an older daemon's config has a default origin")
	}
	held := metadata
	metadata.Config.Mut().Advanced.AutoAfkMinutes = 3
	if held.Config.Get().Advanced.AutoAfkMinutes != 0 {
		t.Fatal("editing the metadata changed a held copy")
	}
	if metadata.Config.Get().Advanced.AutoAfkMinutes != 3 {
		t.Fatal("the edit was lost")
	}
}

func TestRememberedSubagentPoliciesAcceptOldScalarAndNewProfileMap(t *testing.T) {
	encoded, err := json.Marshal(RuntimeMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	oldValue, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	object := oldValue.(jsonvalue.Object)
	object.SwapDelete("last_subagent_policies")
	object.Set("last_subagent_policy", settingsJSON(t, `{"mode": "mjolnir"}`))
	var old RuntimeMetadata
	if err := settingsFromValue(object, &old); err != nil {
		t.Fatal(err)
	}
	if policy, ok := old.LaunchPreferences.LastSubagentPolicies[""]; !ok || !policy.UsesMjolnir() {
		t.Fatalf("old policies %+v", old.LaunchPreferences.LastSubagentPolicies)
	}

	newValue, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	settingsSet(&newValue, settingsJSON(t, `{"mode": {"mode": "none"}}`), "last_subagent_policies")
	var updated RuntimeMetadata
	if err := settingsFromValue(newValue, &updated); err != nil {
		t.Fatal(err)
	}
	if policy := updated.LaunchPreferences.LastSubagentPolicies["mode"]; policy.Mode != core.SubagentPolicyNone {
		t.Fatalf("new policies %+v", updated.LaunchPreferences.LastSubagentPolicies)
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
	replyValue, err := jsonvalue.Parse(reply)
	if err != nil {
		t.Fatal(err)
	}
	if settingsHas(settingsPath(replyValue, "header", "last_turn_outcome"), "answered_through") {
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
	encodedValue, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if settingsHas(settingsPath(encodedValue, "header", "last_turn_outcome"), "answered_through") {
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
			if before != nil && transcriptItemEqual(*before, *now) && *before != *now {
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
	if !transcriptItemEqual(compacted, feedAgentItem(20, "compacted")) {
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

// Go-only part of mj-cli's remembered_oracle_choice_reaches_the_new_session_draft_from_startup_and_updates
// (990b32bdd), whose dashboard half needs LoadedDashboard::from_daemon, still
// unported: the feed's wire shape keeps one key per preference and the
// flattened preferences round trip through RuntimeMetadata.
func TestLaunchPreferencesStayFlattenedInTheFeedMetadata(t *testing.T) {
	state := core.NewStateState()
	state.LastOracleChoices["codex-1"] = false
	encoded, err := json.Marshal(RuntimeMetadata{LaunchPreferences: state.LaunchPreferences()})
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if string(wire["last_oracle_choices"]) != `{"codex-1":false}` || string(wire["last_subagent_policies"]) != `{}` {
		t.Fatalf("flattened members: %s", encoded)
	}
	if _, nested := wire["launch_preferences"]; nested {
		t.Fatalf("the preferences must not nest under their field name: %s", encoded)
	}
	var metadata RuntimeMetadata
	if err := json.Unmarshal(encoded, &metadata); err != nil {
		t.Fatal(err)
	}
	if choice, ok := metadata.LaunchPreferences.LastOracleChoices["codex-1"]; !ok || choice {
		t.Fatalf("oracle choices %+v", metadata.LaunchPreferences.LastOracleChoices)
	}
}

func TestDecisionRuntimeFeedDeltaRoundTrip(t *testing.T) {
	var before, after RuntimeProjection
	after.DecisionCards.Insert("dec_a", core.DecisionCard{DecisionID: "dec_a", SessionID: "s", Headline: "Choose", Suspended: true, Options: []core.DecisionOption{{ID: "a", Label: "A"}}})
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
	if card := before.DecisionCards.GetShared("dec_a"); card == nil || !card.Suspended {
		t.Fatalf("round trip: %#v", core.SortedDecisionCards(before.DecisionCards))
	}
	after.DecisionCards.Remove("dec_a")
	cleared := RuntimeDeltaBetween(&before, &after)
	if len(cleared.DecisionCards) != 1 || cleared.DecisionCards[0].Value != nil {
		t.Fatalf("card removal omitted from delta: %#v", cleared)
	}
}

// oversizedDecisionCards is more open cards than fit in one frame, each as
// large as a card may be.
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
		if err := core.ValidateDecisionCardSize(card); err != nil {
			t.Fatal(err)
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
