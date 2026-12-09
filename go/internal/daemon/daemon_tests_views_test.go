// Port of the tests of mj-daemon/src/daemon/tests.rs at 15764-15962 and
// 15964-16062 (dmn-t): the resume dialog's candidates, the session the
// dashboard starts in, and the transcripts a published session reaches a
// client as.

package daemon

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestResumeCandidatesAreInactiveTopLevelSessionsWithEveryAdoptedNativeSession(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const workspace = core.DefaultWorkspaceID
	live := runtimeTestSession("live", workspace, core.SessionStateRunning)
	nativeLive := "native-live"
	live.NativeSessionID = &nativeLive
	stopped := runtimeTestSession("stopped", workspace, core.SessionStateStopped)
	nativeStopped := "native-stopped"
	stopped.NativeSessionID = &nativeStopped
	title := strings.Repeat("long title ", 10_000)
	stopped.ACPSessionTitle = &title
	lost := runtimeTestSession("lost", workspace, core.SessionStateLost)
	child := runtimeTestSession("child", workspace, core.SessionStateStopped)
	// A record can name an identity its row does not carry: a resume or a
	// parent recovery sets it in memory, and the lifecycle save that follows
	// deliberately does not own the column.
	ahead := runtimeTestSession("ahead", workspace, core.SessionStateStopped)
	state := core.NewStateState()
	for _, record := range []core.SessionRecord{live, stopped, lost, child, ahead} {
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
		state.Sessions.Insert(record.ID, record)
	}
	nativeAhead := "native-ahead-of-row"
	ahead.NativeSessionID = &nativeAhead
	state.Sessions.Insert(ahead.ID, ahead)
	childRecord := runtimeTestSubagent("child", "live")
	state.Subagents.Insert("child", core.SubagentMetadataFrom(&childRecord))
	// The live session ran `/clear` and its next lifecycle handoff wrote the
	// new identity to the row. Overwriting the row is what logs the
	// conversation it replaced.
	nativeAfterClear := "native-live-after-clear"
	live.NativeSessionID = &nativeAfterClear
	if err := store.SaveSession(&live); err != nil {
		t.Fatal(err)
	}
	state.Sessions.Insert(live.ID, live)
	runtime := testRuntimeStateHolding(t, state)
	candidates, err := runtime.resumeCandidates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(candidates.Candidates))
	for _, candidate := range candidates.Candidates {
		ids = append(ids, candidate.SessionID)
	}
	slices.Sort(ids)
	if want := []string{"ahead", "lost", "stopped"}; !slices.Equal(ids, want) {
		t.Fatalf("resume candidates = %v, want %v", ids, want)
	}
	// A row carries what it shows, not the whole record.
	var stoppedRow *client.ResumeCandidate
	for index := range candidates.Candidates {
		if candidates.Candidates[index].SessionID == "stopped" {
			stoppedRow = &candidates.Candidates[index]
		}
	}
	if stoppedRow == nil {
		t.Fatal("the stopped session has no resume row")
	}
	if got := utf8.RuneCountInString(stoppedRow.Title); got != client.ResumeCandidateTitleChars {
		t.Fatalf("the row's title has %d characters, want %d", got, client.ResumeCandidateTitleChars)
	}
	want := []wiretypes.DaemonPair[core.HarnessKind, string]{
		{First: core.HarnessKindCodex, Second: "native-ahead-of-row"},
		{First: core.HarnessKindCodex, Second: "native-live"},
		{First: core.HarnessKindCodex, Second: "native-live-after-clear"},
		{First: core.HarnessKindCodex, Second: "native-stopped"},
	}
	if !reflect.DeepEqual(candidates.AdoptedNativeSessions, want) {
		t.Fatalf("the identity a row overwrite logged is adopted as well as the record's, and each once: got %v, want %v",
			candidates.AdoptedNativeSessions, want)
	}
}

func TestGoStartupSessionFallsBackWhenTheRememberedSessionIsArchived(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	archived := runtimeTestSession("remembered", "workspace", core.SessionStateStopped)
	archived.Archived = true
	older := runtimeTestSession("older", "workspace", core.SessionStateStopped)
	older.UpdatedAt = "2026-09-04T00:00:00Z"
	newest := runtimeTestSession("newest", "workspace", core.SessionStateStopped)
	newest.UpdatedAt = "2026-09-05T00:00:00Z"
	child := runtimeTestSession("child", "workspace", core.SessionStateStopped)
	child.UpdatedAt = "2026-10-01T00:00:00Z"
	elsewhere := runtimeTestSession("elsewhere", "other-workspace", core.SessionStateStopped)
	elsewhere.UpdatedAt = "2026-10-02T00:00:00Z"
	state := core.NewStateState()
	for _, record := range []core.SessionRecord{archived, older, newest, child, elsewhere} {
		state.Sessions.Insert(record.ID, record)
	}
	childRecord := runtimeTestSubagent(child.ID, "parent")
	state.Subagents.Insert(child.ID, core.SubagentMetadataFrom(&childRecord))
	for id := range state.Sessions.Keys() {
		state.EnvironmentOwners.Insert(id, id)
	}
	runtime := testRuntimeStateHolding(t, state)

	api := startTestDashboardHTTPAPI(t, runtime)
	remembered := "remembered"
	selected, err := api.HTTP.GoStartupSession(t.Context(), "workspace", &remembered)
	if err != nil {
		t.Fatalf("query startup session: %v", err)
	}
	if selected == nil {
		t.Fatal("no eligible fallback session")
	}
	if selected.ID != "newest" {
		t.Fatalf("the startup session is %q, want %q", selected.ID, "newest")
	}
	api.Stop(t)
}

// What a relay actor publishes reaches a terminal client as item changes: a
// client that fetched the tail at its cursor and applies the frames after it
// holds the tail the daemon serves at the newest cursor, and a session whose
// actor retires takes its tail out of the feed.
func TestPublishedTranscriptsReachAClientAsItemChanges(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}

	state := testRuntimeState(t)
	insertTestSession(state, runtimeTestSession("session-1", "workspace", core.SessionStateRunning))
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.installRelaySessions(map[string]struct{}{"session-1": {}})
	})
	item := func(position uint64, text string) *core.TranscriptItem {
		chunk, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": text}})
		if err != nil {
			t.Fatal(err)
		}
		return &core.TranscriptItem{
			StableID:                  "agent:" + strconv.FormatUint(position, 10),
			Position:                  position,
			LatestContentEventOrdinal: &position,
			CreatedAtMs:               0,
			LastChangedAtMs:           0,
			Body:                      core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}, Streaming: true},
		}
	}
	view := func(items []*core.TranscriptItem) client.ManagedSessionView {
		view := readyStartupView()
		snapshot := view.Snapshot
		snapshot.Materialized.AppliedEventOrdinal = uint64(len(items))
		snapshot.Materialized.Transcript = items
		snapshot.Window = core.ProjectionWindowOf(&snapshot.Materialized)
		return view
	}
	first := item(1, "first")
	if err := state.publishSession(t.Context(), "session-1", view([]*core.TranscriptItem{first})); err != nil {
		t.Fatal(err)
	}
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	cursor := feedCursor(&replica)
	if cursor == nil {
		t.Fatal("the replica holds no cursor")
	}
	reply := state.sessionTail("session-1", cursor)
	if reply.Kind != wiretypes.SessionTailReplyTail || reply.Header == nil {
		t.Fatalf("a published projection has a tail, got %+v", reply)
	}
	replica.Projection.Transcripts.Insert("session-1", wiretypes.SessionTailFromParts(*reply.Header, reply.Window, reply.Items))

	if err := state.publishSession(t.Context(), "session-1", view([]*core.TranscriptItem{first, item(2, "second, streaming")})); err != nil {
		t.Fatal(err)
	}
	frame := feedMustChanges(t, state, cursor, false)
	if frame.Kind != wiretypes.RuntimeFrameDelta || frame.Changes == nil {
		t.Fatalf("a held cursor gets a delta, not %+v", frame)
	}
	transcripts := frame.Changes.Transcripts
	if len(transcripts) != 1 || transcripts[0].ID != "session-1" ||
		transcripts[0].Change.Kind != wiretypes.TranscriptChangeItems ||
		len(transcripts[0].Change.Items.Upserts) != 1 || len(transcripts[0].Change.Items.Removes) != 0 {
		t.Fatalf("only the new item travels: %+v", transcripts)
	}
	feedApply(t, &replica, frame)
	newest := feedCursor(&replica)
	if newest == nil {
		t.Fatal("the replica holds no cursor after the delta")
	}
	if got, want := wiretypes.SessionTailReplyOf(replica.Projection.Transcripts.Index("session-1")), state.sessionTail("session-1", newest); !reflect.DeepEqual(got, want) {
		t.Fatalf("the replica's tail differs from the one the daemon serves: got %+v, want %+v", got, want)
	}

	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.installRelaySessions(map[string]struct{}{})
	})
	state.publishRevision()
	feedApply(t, &replica, feedMustChanges(t, state, newest, false))
	if !replica.Projection.Transcripts.IsEmpty() {
		t.Fatal("a retired session's tail is still in the replica")
	}
}
