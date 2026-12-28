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
	fetch := func(cursor *wiretypes.RuntimeCursor) wiretypes.SessionTailReply {
		reply, err := state.SessionTail(t.Context(), "session-1", *cursor)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	reply := fetch(cursor)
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
	if got, want := wiretypes.SessionTailReplyOf(replica.Projection.Transcripts.Index("session-1")), fetch(newest); !reflect.DeepEqual(got, want) {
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

func TestParkedRootViews(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = "session-1"
	record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateParked)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	view := readyStartupView()
	m := &view.Snapshot.Materialized
	m.AppliedEventOrdinal = 1
	m.AppliedEventDigest = strings.Repeat("1", 64)
	m.Transcript = []*core.TranscriptItem{{StableID: "prompt", Position: 1, Body: core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"first message"}`)}}}}
	view.Snapshot.Window = core.ProjectionWindowOf(m)
	if err := store.SaveMaterializedSession(m); err != nil {
		t.Fatal(err)
	}
	restart := func() *RuntimeState {
		state := testRuntimeStateLoadingTheStore(t)
		seed, err := loadMaterializedSeed()
		if err != nil {
			t.Fatal(err)
		}
		feedWithOwner(state, func(owner *runtimeStateOwner) { owner.seedMaterialized(seed) })
		return state
	}
	state := restart()
	setState := func(next core.SessionState) {
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) { sessions.GetMut(id).State = next })
	}
	setState(core.SessionStateRunning)
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.installRelaySessions(attnIDs(id))
		owner.publishView(id, view)
	})
	setState(core.SessionStateParked)
	// An actor can send one more view before the refresher removes it.
	if err := state.publishSession(t.Context(), id, readyStartupView()); err != nil {
		t.Fatal(err)
	}
	checkParked := func(owner *runtimeStateOwner) {
		if tail := owner.transcripts.GetShared(id); tail == nil || tail.Header.AppliedEventOrdinal != 1 {
			t.Error("parking lost or replaced the last tail")
		}
		if v := owner.sessions.GetShared(id); v == nil || !v.MaterializedOnly || v.Operational != nil || v.Connected {
			t.Errorf("parked worker view: %+v", v)
		}
	}
	feedWithOwner(state, checkParked)
	// A wake doesn't take ownership of the conversation like Resume does.
	// The worker can still be absent after the record becomes Running.
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.lifecycle[id] = &activeLifecycle{kind: lifecycleKindUnpark, operationID: "wake", phase: lifecyclePhaseExecuting{}, control: NewLifecycleControl()}
	})
	state.publishRevision()
	checkWake := func(want bool) {
		t.Helper()
		browser, err := state.browserViews(nil)
		if err != nil {
			t.Fatal(err)
		}
		row, ok := browser.Current.Sessions.Get(id)
		if !ok || row.Waking != want || row.Transitioning || row.Operation != nil || (want && !row.Capabilities.Open) || !row.Capabilities.Prompt || !row.Capabilities.RunShell || row.Capabilities.Resume {
			t.Fatalf("wake=%v: %+v", want, row)
		}
	}
	checkWake(true)
	// A fast wake may leave the refresher's membership unchanged.
	setState(core.SessionStateRunning)
	checkWake(true)
	if err := state.publishSession(t.Context(), id, view); err != nil {
		t.Fatal(err)
	}
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		if v := owner.sessions.GetShared(id); v == nil || !v.Connected || v.Operational == nil {
			t.Errorf("fast wake lost its actor: %+v", v)
		}
		delete(owner.lifecycle, id)
	})
	state.publishRevision()
	checkWake(false)
	setState(core.SessionStateParked)
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.installRelaySessions(nil)
		checkParked(owner)
	})
	for _, surface := range []string{"dashboard", "browser"} {
		state = restart()
		browser, err := state.browserViews(nil)
		if err != nil {
			t.Fatal(err)
		}
		row, ok := browser.Current.Sessions.Get(id)
		if !ok || row.RelayState != nil || !row.Capabilities.Open || !row.Capabilities.Prompt || !row.Capabilities.RunShell || row.Capabilities.Resume || row.Capabilities.SetConfig {
			t.Fatalf("parked viewer row: %+v", row)
		}
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			if owner.transcripts.ContainsKey(id) {
				t.Error("tail was loaded eagerly")
			}
		})
		if surface == "dashboard" {
			reply, err := state.SessionTail(t.Context(), id, browser.Cursor)
			if err != nil || reply.Kind != wiretypes.SessionTailReplyTail || len(reply.Items) != 1 || reply.Items[0].StableID != "prompt" {
				t.Fatalf("dashboard tail: %+v %v", reply, err)
			}
		} else {
			result, err := state.projectBrowserConversation(t.Context(), t.Context(), id)
			if err != nil || result == nil || len(result.Entries) != 1 || !strings.Contains(strings.Join(result.Entries[0].Lines, " "), "first message") {
				t.Fatalf("web conversation: %+v %v", result, err)
			}
		}
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			if len(owner.relaySessions) > 0 || !owner.transcripts.ContainsKey(id) || !owner.sessions.GetShared(id).MaterializedOnly {
				t.Error("reading a parked conversation must only load its tail")
			}
		})
	}
}

// Historical and colocated sends displayed IDs or the original task name.
func TestPublishedSendMessageUsesCurrentRecipientNames(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	const parentID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const childID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	parent := runtimeTestSession(parentID, "workspace", core.SessionStateRunning)
	parent.Title = "Main session"
	child := runtimeTestSession(childID, "workspace", core.SessionStateRunning)
	child.ACPSessionTitle = new("Investigate CI")
	created, ok := core.ParseChronoRFC3339(child.CreatedAt)
	if !ok {
		t.Fatal(child.CreatedAt)
	}
	state := testRuntimeState(t)
	insertTestSession(state, parent)
	insertTestSession(state, child)
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.installRelaySessions(map[string]struct{}{parentID: {}, childID: {}})
	})
	for _, tc := range []struct {
		name, sender, input, output, recorded, want string
	}{
		{"pre-upgrade", parentID, `{"session_id":"BBBBBBBB","message":"private"}`, `{"status":"accepted","via":"mailbox"}`, "BBBBBBBB", "Investigate CI"},
		{"colocated child to parent", childID, `{"session_id":"` + parentID + `"}`, `{"session_id":"` + parentID + `","status":"accepted","via":"mailbox","turn_id":null}`, "aaaaaaaa", "Main session"},
		{"colocated child with ACP title", parentID, `{"session_id":"` + childID + `"}`, `{"child_session_id":"` + childID + `","session_title":"Initial task","status":"accepted","via":"mailbox"}`, "Initial task", "Investigate CI"},
		{"refused prefix", parentID, `{"session_ids":["bbbbbbbb","cccccccc"]}`, `{"results":[{"recipient":"bbbbbbbb","accepted":false},{"recipient":"cccccccc","session_title":"Archived"}]}`, "bbbbbbbb, Archived", "bbbbbbbb, Archived"},
		{"mixed batch", parentID, `{"session_ids":["bbbbbbbb","cccccccc","dddddddd"]}`, `{"results":[{"recipient":"bbbbbbbb","child_session_id":"` + childID + `","session_title":"Initial task"},{"recipient":"cccccccc","session_title":"Archived"},{"recipient":"dddddddd","accepted":false}]}`, "Initial task, Archived +1", "Investigate CI, Archived +1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"send","title":"mj-agents.send_message","status":"completed","rawInput":` + tc.input + `,"rawOutput":` + tc.output + `}`))
			p := &core.ToolCallPresentation{Summary: "mj_send_message " + tc.recorded, SummaryVersion: 18, SourceKind: core.ToolSummarySourceKindRawInput}
			item := &core.TranscriptItem{StableID: "tool:send", Position: 1, CreatedAtMs: created.UnixMilli(), Body: core.TranscriptBodyTool{Call: call, Presentation: p}}
			view := readyStartupView()
			view.Snapshot.Materialized = core.MaterializedSessionEmpty(tc.sender)
			view.Snapshot.Materialized.AppliedEventOrdinal = 1
			view.Snapshot.Materialized.Transcript = []*core.TranscriptItem{item}
			if err := state.publishSession(t.Context(), tc.sender, view); err != nil {
				t.Fatal(err)
			}
			check := func(want string) {
				t.Helper()
				publication, err := state.runtimePublication()
				if err != nil {
					t.Fatal(err)
				}
				tail := publication.Transcripts.Index(tc.sender).Materialized()
				entry := client.MaterializedChatEntries(&tail)[0]
				if entry.ToolSummary == nil || *entry.ToolSummary != "mj_send_message "+want {
					t.Errorf("terminal got %q, want %q", entry.ToolPresentation.Summary, "mj_send_message "+want)
				}
				browser, err := state.projectBrowserConversation(t.Context(), t.Context(), tc.sender)
				if err != nil {
					t.Fatal(err)
				}
				if got := browser.Entries[0].Lines[0]; got != "mj_send_message "+want {
					t.Errorf("browser got %q, want %q", got, "mj_send_message "+want)
				}
			}
			check(tc.want)
			if tc.name == "pre-upgrade" {
				// Destroy the original recipient and reuse only its prefix.
				replacement := child
				replacement.ID = "bbbbbbbbcccccccccccccccccccccccc"
				replacement.CreatedAt = "2026-09-04T00:00:00Z"
				replacement.ACPSessionTitle = new("Unrelated session")
				swap := func(old string, next core.SessionRecord) {
					feedWithOwner(state, func(owner *runtimeStateOwner) {
						owner.editSessions(func(records *core.SnapshotMap[string, core.SessionRecord]) any {
							records.Remove(old)
							records.Insert(next.ID, next)
							return nil
						})
					})
					state.publishRevision()
				}
				swap(child.ID, replacement)
				check("BBBBBBBB")
				swap(replacement.ID, child)
			}
			if tc.name == "colocated child with ACP title" {
				renamed := child
				renamed.SessionTitleOverride = new("Fix CI")
				insertTestSession(state, renamed)
				state.publishRevision()
				check("Fix CI")
				// A title equal to the recipient ID is still the current name;
				// summaries display its short ID instead of the full value.
				renamed.SessionTitleOverride = new(childID)
				insertTestSession(state, renamed)
				state.publishRevision()
				check("bbbbbbbb")
				feedWithOwner(state, func(owner *runtimeStateOwner) {
					owner.editSessions(func(records *core.SnapshotMap[string, core.SessionRecord]) any {
						records.Remove(childID)
						return nil
					})
				})
				state.publishRevision()
				check(tc.recorded)
				insertTestSession(state, child)
			}
			if p.Summary != "mj_send_message "+tc.recorded {
				t.Fatal("rewrote recorded presentation")
			}
		})
	}
}
