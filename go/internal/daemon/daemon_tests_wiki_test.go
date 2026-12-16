// Port of the SessionWiki generation test of mj-daemon/src/daemon/tests.rs
// (`wiki_search_generations_cover_commits_and_running_requests_coalesce`,
// Rust lines 19346-19471; dmn-t).

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// wikiTestBound bounds every wait of the wiki test, so a pass that never
// finishes fails the test instead of hanging it.
const wikiTestBound = 60 * time.Second

// Hard-won: 48811463b: a completed sync flag could label pre-sync rows as final.
func TestWikiSearchGenerationsCoverCommitsAndRunningRequestsCoalesce(t *testing.T) {
	core.EnableTestHooks()
	const child = "MJ_TEST_WIKI_GENERATIONS"
	if os.Getenv(child) == "" {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		hooks := filepath.Join(root, "hooks")
		if err := os.MkdirAll(home, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(hooks, 0o777); err != nil {
			t.Fatal(err)
		}
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			IsolatedStore(root).
			Env(child, "1").
			Env(core.SessionIndexEnv, filepath.Join(root, "sessionwiki")).
			Env("HOME", home).
			Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
			Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")).
			Env("MJ_CHAOS_ISOLATED", "1").
			Env("MJ_TEST_HOOK", "sessionwiki_sync_pass").
			Env("MJ_TEST_HOOK_DIR", hooks))
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*wikiTestBound)
	defer cancel()
	const id = "0123456789abcdef0123456789abcdef"
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	conversation := core.MaterializedSessionEmpty(id)
	conversation.AppliedEventOrdinal = 1
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 1)
	activity := int64(1_700_000_000_001)
	conversation.LastActivityAtMs = &activity
	conversation.Transcript = append(conversation.Transcript, &core.TranscriptItem{
		StableID:        "prompt",
		Position:        1,
		CreatedAtMs:     1_700_000_000_001,
		LastChangedAtMs: 1_700_000_000_001,
		Body: core.TranscriptBodyUser{Content: []json.RawMessage{
			json.RawMessage(`{"type":"text","text":"swsyncquokka fresh conversation"}`),
		}},
	})
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	const stoppedID = "1123456789abcdef0123456789abcdef"
	stopped := runtimeTestSession(stoppedID, core.DefaultWorkspaceID, core.SessionStateStopped)
	if err := store.SaveSession(&stopped); err != nil {
		t.Fatal(err)
	}
	older := core.MaterializedSessionEmpty(stoppedID)
	older.AppliedEventOrdinal = 1
	older.AppliedEventDigest = fmt.Sprintf("%064x", 1)
	olderActivity := activity - 1000
	older.LastActivityAtMs = &olderActivity
	older.Transcript = append(older.Transcript, &core.TranscriptItem{StableID: "prompt", Position: 1, CreatedAtMs: olderActivity, LastChangedAtMs: olderActivity, Body: core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"swsyncquokka older conversation"}`)}}})
	if err := store.SaveMaterializedSession(&older); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	go state.Wiki().RunWarm(ctx)
	waiting := make(chan error, 1)
	go func() { waiting <- state.Wiki().SyncNow(ctx, false) }()
	hooks := os.Getenv("MJ_TEST_HOOK_DIR")
	reached := filepath.Join(hooks, "sessionwiki_sync_pass.reached")
	for deadline := time.Now().Add(wikiTestBound); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(reached); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sync reaches barrier")
		}
	}
	first := state.Wiki().State().Started
	pending, err := state.WikiSearch(ctx, "swsyncquokka", 10, false, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending.Rows) != 2 {
		t.Fatalf("expected managed sessions during native sync, got rows %+v", pending.Rows)
	}
	livePending, err := state.SessionTextSearch(ctx, "swsyncquokka", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(livePending.Matches) != 2 {
		t.Fatalf("expected managed matches during native sync, got matches %+v", livePending.Matches)
	}
	search, err := state.WikiSyncRequest(false)
	if err != nil || search.Target == nil || *search.Target != first || search.Requested != first {
		t.Fatalf("search queued a second sync during startup: %+v, %v", search, err)
	}
	next := state.Wiki().RequestSync(true)
	if next != first+1 {
		t.Fatalf("a request during a pass is covered by generation %d, want %d", next, first+1)
	}
	for _, native := range []bool{false, true, false, true} {
		want := first
		if native {
			want = next
		}
		if got := state.Wiki().RequestSync(native); got != want {
			t.Fatalf("request (native %v) is covered by generation %d, want %d", native, got, want)
		}
	}
	resume := filepath.Join(hooks, "sessionwiki_sync_pass.continue")
	release := func(generation uint64) {
		t.Helper()
		if err := os.WriteFile(resume, nil, 0o666); err != nil {
			t.Fatal(err)
		}
		for s := state.Wiki().State(); s.Finished < generation; {
			s, err = state.WikiSyncWatch(ctx, s.Epoch, s.Version)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	release(next)
	select {
	case err := <-waiting:
		if err != nil {
			t.Fatalf("the sync request failed: %v", err)
		}
	case <-time.After(wikiTestBound):
		t.Fatal("the first sync request never returned")
	}
	synced := state.Wiki().State()
	if synced.Started != next {
		t.Fatalf("bursts coalesce into exactly one successor: started = %d, want %d", synced.Started, next)
	}
	if synced.Successful != next {
		t.Fatalf("successful = %d, want %d: %+v", synced.Successful, next, synced.Outcome)
	}
	// After completion a request starts a fresh scan. During the scan
	// a second client joins it without scheduling more work.
	if err := os.Remove(resume); err != nil {
		t.Fatal(err)
	}
	scan, err := state.WikiSyncRequest(true)
	if err != nil || scan.Target == nil || *scan.Target != next+1 {
		t.Fatalf("new scan: %+v, %v", scan, err)
	}
	for scan.Started < next+1 {
		scan, err = state.WikiSyncWatch(ctx, scan.Epoch, scan.Version)
		if err != nil {
			t.Fatal(err)
		}
	}
	joined, joinErr := state.WikiSyncRequest(true)
	release(next + 1)
	if joinErr != nil || joined.Target == nil || *joined.Target != next+1 || joined.Requested != next+1 {
		t.Fatalf("request during native scan: %+v, %v", joined, joinErr)
	}
	page, err := state.WikiSearch(ctx, "swsyncquokka", 10, false, false, "")
	if err != nil {
		t.Fatal(err)
	}
	var rowIDs []string
	for _, row := range page.Rows {
		rowIDs = append(rowIDs, row.ID)
	}
	if len(rowIDs) != 2 || !reflect.DeepEqual(map[string]bool{rowIDs[0]: true, rowIDs[1]: true}, map[string]bool{id: true, stoppedID: true}) {
		t.Fatalf("search rows = %v, want both sessions", rowIDs)
	}
	recentPage, err := state.WikiSearch(ctx, "swsyncquokka", 1, false, true, client.WikiSearchTabSuspended)
	if err != nil {
		t.Fatal(err)
	}
	if len(recentPage.Rows) != 1 || recentPage.Rows[0].ID != stoppedID || recentPage.Rows[0].HelSessionID == nil || *recentPage.Rows[0].HelSessionID != stoppedID {
		t.Fatalf("recent page = %+v, want held stopped session", recentPage.Rows)
	}
	live, err := state.SessionTextSearch(ctx, "swsyncquokka", false)
	if err != nil {
		t.Fatal(err)
	}
	var hitIDs []string
	for _, hit := range live.Matches {
		hitIDs = append(hitIDs, hit.SessionID)
	}
	if len(hitIDs) != 2 || !reflect.DeepEqual(map[string]bool{hitIDs[0]: true, hitIDs[1]: true}, map[string]bool{id: true, stoppedID: true}) {
		t.Fatalf("held matches = %v, want both sessions", hitIDs)
	}
	projectedNative := "0a000000-0000-4000-8000-000000000010"
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		record := owner.controllerField.State.Sessions.GetMut(id)
		record.HarnessKind = core.HarnessKindCodex
		record.NativeSessionID = &projectedNative
		return struct{}{}
	})
	persisted, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if record := persisted.Sessions.GetShared(id); record == nil || record.NativeSessionID != nil {
		t.Fatalf("native identity should exist only in the projection: %+v", record)
	}
	index, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, native, ended string }{
		{"projected-adopted", projectedNative, "2028-01-01"},
		{"still-importable", "0a000000-0000-4000-8000-000000000011", "2027-01-01"},
	} {
		if _, err := index.Exec(`INSERT INTO history_sessions(native_id, source, harness,tool,session_id, project,title, ended_at_ms)
 VALUES (?, 'native','codex','codex', ?, '/native','projectionunique',unixepoch(?)*1000)`, row.native, row.id, row.ended); err != nil {
			t.Fatal(err)
		}
		if _, err := index.Exec("INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) VALUES(?,'1',1,'user','hello')", row.id); err != nil {
			t.Fatal(err)
		}
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	for _, recent := range []bool{false, true} {
		result, err := state.WikiSearch(ctx, "projectionunique", 1, false, recent, client.WikiSearchTabImport, []client.WikiNativeKey{{Harness: core.HarnessKindCodex, NativeID: projectedNative}, {Harness: core.HarnessKindCodex, NativeID: "0a000000-0000-4000-8000-000000000011"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Rows) != 1 || result.Rows[0].ID != "still-importable" {
			t.Fatalf("recent=%v projected adopted search = %+v", recent, result.Rows)
		}
	}
	legacy, err := state.WikiSearch(ctx, "projectionunique", 1, false, false, client.WikiSearchTabImport, nil)
	if err != nil || len(legacy.Rows) != 1 || legacy.Rows[0].ID != "still-importable" {
		t.Fatalf("GET import search = %+v, %v", legacy.Rows, err)
	}
	empty, err := state.WikiSearch(ctx, "projectionunique", 1, false, false, client.WikiSearchTabImport, []client.WikiNativeKey{})
	if err != nil || len(empty.Rows) != 0 {
		t.Fatalf("POST import search without candidates = %+v, %v", empty.Rows, err)
	}
	// The Import list was captured before this projected Muse Native adoption.
	museID := "Muse:Projected"
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		record := owner.controllerField.State.Sessions.GetMut(id)
		record.HarnessKind = core.HarnessKindMuseNative
		record.NativeSessionID = &museID
		return struct{}{}
	})
	index, err = store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id       string
		archived any
	}{{"muse-projected", nil}, {"muse-retained", "2026-01-01"}} {
		if _, err := index.Exec(`INSERT INTO history_sessions(source, harness,tool,session_id,project,title,native_id,archived_at_ms) VALUES ('native','muse','muse', ?, '/native', 'museprojectionunique', ?, unixepoch(?)*1000)`, row.id, museID, row.archived); err != nil {
			t.Fatal(err)
		}
		if _, err := index.Exec("INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) VALUES(?,'1',1,'user','hello')", row.id); err != nil {
			t.Fatal(err)
		}
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	for tab, want := range map[client.WikiSearchTab]string{client.WikiSearchTabImport: "", client.WikiSearchTabArchived: "muse-retained"} {
		page, err := state.WikiSearch(ctx, "museprojectionunique", 1, false, false, tab, []client.WikiNativeKey{{Harness: core.HarnessKindMuse, NativeID: museID}})
		if err != nil || want == "" && len(page.Rows) != 0 || want != "" && (len(page.Rows) != 1 || page.Rows[0].ID != want) {
			t.Fatalf("Muse projected adoption %s: %+v %v", tab, page.Rows, err)
		}
	}

}

// A wiki restore with no explicit allocation resolves its size in the
// daemon, after the bundle is identified: a configured bundle's default
// governs ahead of the target's configured size. An explicit allocation
// in the request still wins unchanged.
func TestWikiRestoreAllocationResolvesTheIdentifiedBundleDefault(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), wikiTestBound)
	defer cancel()

	config := core.DefaultConfig()
	podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","cpus":"16","memory":"32g"}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets["podman"] = podman
	config.Targets["bare"] = core.TargetTemplateLocalBare{}
	bundleCPUs, bundleMemory := "20", "40g"
	github := "https://github.com/example/p1.git"
	config.Bundles["sized"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		CPUs:         &bundleCPUs,
		Memory:       &bundleMemory,
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	runtime := testRuntimeStateLoadingTheStore(t)

	container := func(cpus, memoryGiB uint64) core.SessionResourceAllocation {
		return core.SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memoryGiB << 30}
	}
	cases := []struct {
		name      string
		request   client.WikiRestoreRequest
		bundleID  string
		want      core.SessionResourceAllocation
		wantError bool
	}{
		{"bundle default over target", client.WikiRestoreRequest{TargetTemplateID: "podman"}, "sized", container(20, 40), false},
		{"target default for an ad-hoc bundle", client.WikiRestoreRequest{TargetTemplateID: "podman"}, "ad-hoc", container(16, 32), false},
		{"bare target has no default", client.WikiRestoreRequest{TargetTemplateID: "bare"}, "sized", nil, false},
		{"explicit allocation wins", client.WikiRestoreRequest{TargetTemplateID: "podman", ResourceAllocation: container(3, 9)}, "sized", container(3, 9), false},
	}
	for _, tc := range cases {
		got, err := runtime.wikiRestoreAllocation(ctx, tc.request, tc.bundleID)
		if tc.wantError {
			if err == nil {
				t.Fatalf("%s: succeeded, want an error", tc.name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: allocation = %#v, want %#v", tc.name, got, tc.want)
		}
	}
}
