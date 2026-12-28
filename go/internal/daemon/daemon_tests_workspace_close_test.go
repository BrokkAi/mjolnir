// Port of mj-daemon/src/daemon/tests.rs, lines 9113-9539 (dmn-t): closing a
// workspace (history, drafts and resume races), the workspace feed, the
// cancellation marks, concurrent member stops and a cancelled close.

package daemon

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// workspaceCloseChild runs the calling test alone in a child with its own
// store, which `child` marks, and reports whether the caller is that child
// (the parent returns). It is `IsolatedTest::new(test_name(..)).env(CHILD,
// "1").isolated_store(dir).run()`.
func workspaceCloseChild(t *testing.T, child string) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(child); isChild {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
		Env(child, "1").
		IsolatedStore(t.TempDir()))
	return false
}

// publishedWorkspaceIDs is the ids of the workspace list the daemon publishes.
func publishedWorkspaceIDs(state *RuntimeState) []string {
	var ids []string
	for _, workspace := range state.workspaces().Borrow().Workspaces {
		ids = append(ids, workspace.ID)
	}
	return ids
}

func TestWorkspaceCloseRetainsHistoryDiscardsDraftsAndRefusesResumeRaces(t *testing.T) {
	if !workspaceCloseChild(t, "MJ_TEST_WORKSPACE_CLOSE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	workspace, err := store.CreateWorkspace("Close me")
	if err != nil {
		t.Fatal(err)
	}
	history := runtimeTestSession("history-close", workspace.ID, core.SessionStateStopped)
	history.DraftInput = "unsent"
	if err := store.SaveSession(&history); err != nil {
		t.Fatal(err)
	}
	owner := uint32(42)
	seedLegacyDetachedDraft(t, workspace.ID, &history.ID, "terminal", &owner, "saved draft")
	state := testRuntimeStateLoadingTheStore(t)
	state.RefreshWorkspaces()
	if !slices.Contains(publishedWorkspaceIDs(state), workspace.ID) {
		t.Fatalf("the refreshed workspaces %q lack %s", publishedWorkspaceIDs(state), workspace.ID)
	}
	resume := state.workspaceResumeGate(workspace.ID)
	resume.RLock()
	err = state.CloseWorkspace(ctx, workspace.ID)
	if err == nil || !strings.Contains(errorChainText(err), "Another operation on this workspace is in progress") {
		t.Fatalf("closing while a resume is in progress = %v", err)
	}
	drafts, err := store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1", len(drafts))
	}
	resume.RUnlock()
	// An unrelated workspace's resume must not prevent this close.
	other := state.workspaceResumeGate("other")
	other.RLock()
	defer other.RUnlock()
	if err := state.CloseWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	retained := stored.Sessions.GetShared(history.ID)
	if retained == nil {
		t.Fatal("the history session was dropped")
	}
	if retained.State != core.SessionStateStopped {
		t.Fatalf("history state = %v, want stopped", retained.State)
	}
	if retained.DraftInput != "" {
		t.Fatalf("history draft = %q, want it discarded", retained.DraftInput)
	}
	drafts, err = store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 0 {
		t.Fatalf("drafts = %d, want none", len(drafts))
	}
	stored2, err := store.ListWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, listed := range stored2 {
		if listed.ID == workspace.ID {
			t.Fatal("the closed workspace is still stored")
		}
	}
	if slices.Contains(publishedWorkspaceIDs(state), workspace.ID) {
		t.Fatal("the closed workspace is still published")
	}
	publication, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if _, named := publication.Metadata.WorkspaceNames[workspace.ID]; named {
		t.Fatal("the closed workspace is still named in the runtime publication")
	}
}

// waitForGoroutineBlockedOnMutex waits until a goroutine of this process is
// blocked on a mutex inside the function named function. Rust's
// `yield_now` lets a spawned task run until it waits on a lock; Go has no
// such point, and this is the observable the test needs: the task is queued
// behind the lock.
func waitForGoroutineBlockedOnMutex(t *testing.T, function string) {
	t.Helper()
	pollDaemonTest(t, 10*time.Second, "a goroutine blocked on a mutex in "+function, func() bool {
		return goroutineBlockedOnMutex(function)
	})
}

func TestWorkspaceFeedTracksNamesAndADelayedRefreshCannotRestoreADeletedTab(t *testing.T) {
	if !workspaceCloseChild(t, "MJ_TEST_WORKSPACE_FEED_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestHTTPAPI(t, state)
	workspace, err := api.HTTP.CreateWorkspace(ctx, "Before")
	if err != nil {
		t.Fatal(err)
	}
	if published := state.workspaces().Borrow().Workspaces; len(published) == 0 || published[0].ID != workspace.ID {
		t.Fatalf("the created workspace is not the first published: %+v", published)
	}

	if err := api.HTTP.RenameWorkspace(ctx, workspace.ID, "After"); err != nil {
		t.Fatal(err)
	}
	api.Stop(t)
	if published := state.workspaces().Borrow().Workspaces; len(published) == 0 || published[0].Name != "After" {
		t.Fatalf("the renamed workspace is not published: %+v", published)
	}
	publication, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if name := publication.Metadata.WorkspaceNames[workspace.ID]; name != "After" {
		t.Fatalf("the runtime publication names the workspace %q, want After", name)
	}

	// A refresh queued before deletion must read after the writer commits,
	// rather than publish a workspace list captured before deletion.
	state.workspaceRefresh.Lock()
	delayed := core.Spawn(func() struct{} {
		state.RefreshWorkspaces()
		return struct{}{}
	})
	waitForGoroutineBlockedOnMutex(t, "RefreshWorkspaces")
	if err := store.CloseWorkspace(workspace.ID); err != nil {
		t.Fatal(err)
	}
	state.workspaceRefresh.Unlock()
	if _, err := delayed.Join(ctx); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(publishedWorkspaceIDs(state), workspace.ID) {
		t.Fatal("a delayed refresh restored a deleted workspace")
	}
}

func TestWorkspaceFeedPublishesDefaultRowExistence(t *testing.T) {
	if !workspaceCloseChild(t, "MJ_TEST_WORKSPACE_DEFAULT_FACT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := testRuntimeStateLoadingTheStore(t)
	state.RefreshWorkspaces()
	if listing := state.workspaces().Borrow(); !listing.DefaultWorkspaceExists {
		t.Fatalf("initial workspace listing lacks the default row: %+v", listing)
	}
	publication, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if !publication.Metadata.DefaultWorkspaceExists {
		t.Fatal("runtime metadata does not publish the existing default row")
	}
	if err := state.CloseWorkspace(ctx, core.DefaultWorkspaceID); err != nil {
		t.Fatal(err)
	}
	if listing := state.workspaces().Borrow(); listing.DefaultWorkspaceExists {
		t.Fatalf("deleted default row remained in the listing: %+v", listing)
	}
	publication, err = state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if publication.Metadata.DefaultWorkspaceExists {
		t.Fatal("runtime metadata still publishes the deleted default row")
	}
}

func TestWorkspaceDeleteAPIRefusesOpenSession(t *testing.T) {
	if !workspaceCloseChild(t, "MJ_TEST_WORKSPACE_REFUSAL_CHILD") {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Keep me")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("open-session", workspace.ID, core.SessionStateRunning)
	session.Title = "Important work"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestHTTPAPI(t, state)
	defer api.Stop(t)
	err = api.HTTP.CloseWorkspace(t.Context(), workspace.ID)
	requireHTTPStatus(t, err, 409)
	if !strings.Contains(err.Error(), "Important work") || !strings.Contains(err.Error(), "Suspend or close") {
		t.Fatalf("refusal = %v", err)
	}
	current, err := store.LoadSessionRecord(session.ID)
	if err != nil || current == nil || current.State != core.SessionStateRunning {
		t.Fatalf("session = %+v, %v", current, err)
	}
	stale, err := store.CreateWorkspace("Already deleted")
	if err != nil {
		t.Fatal(err)
	}
	if err := api.HTTP.CloseWorkspace(t.Context(), stale.ID); err != nil {
		t.Fatal(err)
	}
	err = api.HTTP.CloseWorkspace(t.Context(), stale.ID)
	requireHTTPStatus(t, err, 409)
	if !strings.Contains(err.Error(), "This workspace no longer exists.") {
		t.Fatalf("missing workspace refusal = %v", err)
	}
}

// Hard-won: #3380: failed listing reads turned committed workspace changes into HTTP errors.
func TestWorkspaceMutationsSucceedWhenTheListingRefreshFails(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := testRuntimeStateLoadingTheStore(t)
	state.RefreshWorkspaces()
	server := startTestHTTPAPIWithRevisions(t, state, newRuntimeRevisions(0))
	defer server.Stop(t)
	api := server.HTTP
	ctx := t.Context()
	db, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	}()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	requireBrokenListing := func() {
		t.Helper()
		if _, err := store.ListWorkspacesListing(); err == nil {
			t.Fatal("workspace listing unexpectedly succeeded")
		}
	}

	exec("ALTER TABLE sessions RENAME COLUMN harness_kind TO hidden_harness_kind")
	requireBrokenListing()
	created, err := api.CreateWorkspace(ctx, "First")
	if err != nil {
		t.Errorf("create: %v", err)
	}
	var id string
	if err := db.QueryRow("SELECT workspace_id FROM workspaces WHERE name = 'First'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if created.ID != id || created.Name != "First" {
		t.Errorf("create returned %+v, want First with ID %s", created, id)
	}
	if err := api.RenameWorkspace(ctx, id, "Second"); err != nil {
		t.Errorf("rename: %v", err)
	}
	exec("UPDATE workspaces SET last_opened_at = '2000-01-01T00:00:00Z' WHERE workspace_id = ?", id)
	if err := api.TouchWorkspace(ctx, id); err != nil {
		t.Errorf("touch: %v", err)
	}

	// Close checks session harnesses, but does not need the creation date.
	exec("ALTER TABLE sessions RENAME COLUMN hidden_harness_kind TO harness_kind")
	saved, err := store.WorkspaceRecord(id)
	if err != nil || saved == nil || saved.Name != "Second" || saved.LastOpenedAt == "2000-01-01T00:00:00Z" {
		t.Fatalf("after rename and touch: %+v, %v", saved, err)
	}
	// The next capture should recover the listing without another write.
	checkPublished := func(want string) {
		t.Helper()
		view, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		if name := view.Metadata.WorkspaceNames[id]; name != want {
			t.Errorf("published workspace name = %q, want %q", name, want)
		}
	}
	checkPublished("Second")
	exec("ALTER TABLE workspaces RENAME COLUMN created_at TO hidden_created_at")
	requireBrokenListing()
	if err := api.CloseWorkspace(ctx, id); err != nil {
		t.Errorf("close: %v", err)
	}
	if !state.workspaces().Borrow().DefaultWorkspaceExists {
		t.Error("a failed refresh dropped the previous listing")
	}
	checkPublished("Second")
	exec("ALTER TABLE workspaces RENAME COLUMN hidden_created_at TO created_at")
	checkPublished("")
	if saved, err := store.WorkspaceRecord(id); err != nil || saved != nil {
		t.Errorf("after close: %+v, %v", saved, err)
	}
}
