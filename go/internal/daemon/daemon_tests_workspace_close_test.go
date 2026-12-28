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
	"github.com/BrokkAi/mjolnir/go/internal/server"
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
	state := testRuntimeStateFollowingStore(t)
	initial, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if initial.Metadata.WorkspaceNames[workspace.ID] != workspace.Name {
		t.Fatal("missing workspace before close")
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
	publication, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if _, named := publication.Metadata.WorkspaceNames[workspace.ID]; named {
		t.Fatal("the closed workspace is still named in the runtime publication")
	}
}

func TestWorkspaceMutationsWakeSubscribedBrowserAndUpdateRuntime(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := testRuntimeStateFollowingStore(t)
	api := startTestHTTPAPI(t, state)
	defer api.Stop(t)
	watch, err := state.subscribeBrowserViews()
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()

	workspace, err := api.HTTP.CreateWorkspace(ctx, "Before")
	if err != nil {
		t.Fatal(err)
	}
	check := func(present bool) {
		t.Helper()
		var rows []core.WorkspaceRecord
		var tabs []server.ViewerWorkspace
		var name string
		if present {
			rows = append(rows, workspace)
			name = workspace.Name
			tabs = append(tabs, server.ViewerWorkspace{ID: workspace.ID, Name: name, LastOpenedAt: workspace.LastOpenedAt})
		}
		// Only the API's revision follower may capture before the viewer wakes.
		for {
			if err := watch.Changed(ctx); err != nil {
				t.Fatalf("waiting for browser tabs %+v: %v", tabs, err)
			}
			if slices.Equal(watch.BorrowAndUpdate().Workspaces, tabs) {
				break
			}
		}
		view, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		got, named := view.Metadata.WorkspaceNames[workspace.ID]
		if named != present || got != name || !slices.Equal(view.Metadata.Workspaces, rows) {
			t.Fatalf("runtime workspaces %+v, names %v, want %+v", view.Metadata.Workspaces, view.Metadata.WorkspaceNames, rows)
		}
	}
	check(true)
	if err := api.HTTP.RenameWorkspace(ctx, workspace.ID, "After"); err != nil {
		t.Fatal(err)
	}
	workspace.Name = "After"
	check(true)

	// The store records last_opened_at with millisecond precision.
	opened, err := time.Parse(time.RFC3339Nano, workspace.LastOpenedAt)
	if err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, daemonTestWait, "a distinct workspace timestamp", func() bool {
		return time.Now().UnixMilli() > opened.UnixMilli()
	})
	if err := api.HTTP.TouchWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	touched, err := store.WorkspaceRecord(workspace.ID)
	if err != nil || touched == nil || touched.LastOpenedAt == workspace.LastOpenedAt {
		t.Fatalf("touch returned %+v, %v", touched, err)
	}
	workspace.LastOpenedAt = touched.LastOpenedAt
	check(true)
	if err := api.HTTP.CloseWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestWorkspaceFeedPublishesDefaultRowExistence(t *testing.T) {
	if !workspaceCloseChild(t, "MJ_TEST_WORKSPACE_DEFAULT_FACT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := testRuntimeStateFollowingStore(t)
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
	state := testRuntimeStateFollowingStore(t)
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

func TestWorkspaceMutationsRollBackWhenListingFails(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	before, err := store.CreateWorkspace("First")
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateFollowingStore(t)
	server := startTestHTTPAPI(t, state)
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
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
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
	_, err = api.CreateWorkspace(ctx, "New")
	if err == nil {
		t.Fatal("create succeeded despite broken listing")
	}
	if err := api.RenameWorkspace(ctx, before.ID, "Second"); err == nil {
		t.Fatal("rename succeeded despite broken listing")
	}
	if err := api.TouchWorkspace(ctx, before.ID); err == nil {
		t.Fatal("touch succeeded despite broken listing")
	}
	exec("ALTER TABLE sessions RENAME COLUMN hidden_harness_kind TO harness_kind")

	// Close checks session harnesses, but does not need the creation date.
	exec("ALTER TABLE workspaces RENAME COLUMN created_at TO hidden_created_at")
	requireBrokenListing()
	if err := api.CloseWorkspace(ctx, before.ID); err == nil {
		t.Fatal("close succeeded despite broken listing")
	}
	exec("ALTER TABLE workspaces RENAME COLUMN hidden_created_at TO created_at")
	rows, err := store.ListWorkspaces()
	if err != nil || !slices.Equal(rows, []core.WorkspaceRecord{before}) {
		t.Fatalf("stored workspaces after failed mutations = %+v, %v, want only %+v", rows, err, before)
	}
	view, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(view.Metadata.Workspaces, rows) || !view.Metadata.DefaultWorkspaceExists {
		t.Fatalf("failed mutations changed published listing: %+v", view.Metadata.Workspaces)
	}
}
