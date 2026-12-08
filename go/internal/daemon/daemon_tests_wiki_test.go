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
	"runtime"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// wikiTestBound bounds every wait of the wiki test, so a pass that never
// finishes fails the test instead of hanging it.
const wikiTestBound = 60 * time.Second

// Hard-won: 48811463b: a completed sync flag could label pre-sync rows as final.
func TestWikiSearchGenerationsCoverCommitsAndRunningRequestsCoalesce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
	// This test pauses synchronization before migration; start with the runtime tokenizer.
	index, err := brokksessionwiki.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brokksessionwiki.SetTokenizerSpec(index, "porter unicode61"); err != nil {
		t.Fatal(err)
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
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
	pending, err := state.WikiSearch(ctx, "swsyncquokka", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending.Rows) != 0 {
		t.Fatalf("a search during the first pass found rows %+v", pending.Rows)
	}
	livePending, err := state.SessionTextSearch(ctx, "swsyncquokka")
	if err != nil {
		t.Fatal(err)
	}
	if len(livePending.Matches) != 0 {
		t.Fatalf("a live search during the first pass found matches %+v", livePending.Matches)
	}
	next := state.Wiki().RequestSync(false)
	if next != first+1 {
		t.Fatalf("a request during a pass is covered by generation %d, want %d", next, first+1)
	}
	for _, full := range []bool{false, true, false, true} {
		if got := state.Wiki().RequestSync(full); got != next {
			t.Fatalf("a burst request (full %v) is covered by generation %d, want %d", full, got, next)
		}
	}
	changes := state.Wiki().Watch()
	if err := os.WriteFile(filepath.Join(hooks, "sessionwiki_sync_pass.continue"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	finishing := time.After(wikiTestBound)
	for {
		changed, stop := changes.Subscribe()
		finished := changes.Borrow().Finished >= next
		if finished {
			stop()
			break
		}
		select {
		case <-changed:
			stop()
		case <-finishing:
			stop()
			t.Fatal("both passes finish")
		}
	}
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
	page, err := state.WikiSearch(ctx, "swsyncquokka", 10)
	if err != nil {
		t.Fatal(err)
	}
	var rowIDs []string
	for _, row := range page.Rows {
		rowIDs = append(rowIDs, row.ID)
	}
	if want := []string{id}; !reflect.DeepEqual(rowIDs, want) {
		t.Fatalf("search rows = %v, want %v", rowIDs, want)
	}
	live, err := state.SessionTextSearch(ctx, "swsyncquokka")
	if err != nil {
		t.Fatal(err)
	}
	var hitIDs []string
	for _, hit := range live.Matches {
		hitIDs = append(hitIDs, hit.SessionID)
	}
	if want := []string{id}; !reflect.DeepEqual(hitIDs, want) {
		t.Fatalf("live matches = %v, want %v", hitIDs, want)
	}
}
