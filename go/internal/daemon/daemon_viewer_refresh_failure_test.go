package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// A failed viewer projection capture, named by the injected publication error
// (#3333). The text must never reach an API answer.
const viewerRefreshFailureText = "injected-capture-secret-text"

// failViewerCapture makes every viewer capture fail until the returned
// function restores the owner's store state, as a failed store read does. It
// marks only the runtime's own view of the store unavailable: the store's
// writer and the bundle persistence keep working, so a bundle change is still
// saved. The state must not follow the store's committed feed, which would
// overwrite the mark on the next owner read.
func failViewerCapture(t *testing.T, state *RuntimeState) (restore func()) {
	t.Helper()
	if state.committed != nil {
		t.Fatal("failViewerCapture needs a runtime that does not follow the store's feed")
	}
	previous := withOwner(state, func(owner *runtimeStateOwner) storeState {
		before := owner.store
		owner.store = storeStateUnavailable{value: viewerRefreshFailureText}
		return before
	})
	restore = func() {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.store = previous
			return struct{}{}
		})
	}
	t.Cleanup(restore)
	return restore
}

// A bundle the daemon saved is a success even when the viewer projection
// cannot be refreshed afterwards, and GET /api/v1/options never answers from
// a projection that lacks the saved change: it reads fresh state, and reports
// a failed read as a 500 without the raw error.
func TestBundleMutationsSucceedWhenTheViewerRefreshFails(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := testRuntimeStateLoadingTheStore(t)
	// No background follower: only the request itself can refresh the view.
	api := startTestHTTPAPIWithRevisions(t, state, newRuntimeRevisions(0)).HTTP
	ctx := t.Context()
	listed := func(id string) bool {
		t.Helper()
		options, err := client.HttpGetJSON[server.LaunchOptions](ctx, api, "/api/v1/options")
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(options.Bundles, func(b server.LaunchBundle) bool { return b.ID == id })
	}

	create := func(source string) (string, error) {
		created, err := client.HttpPostJSON[server.CreateBundleResponse](ctx, api, "/api/v1/bundles", map[string]any{"source": source})
		return created.BundleID, err
	}

	// A bundle saved while the projection is readable, then deleted while it
	// is not.
	deleted, err := create("https://github.com/example/first")
	if err != nil {
		t.Fatal(err)
	}
	restore := failViewerCapture(t, state)
	if err := api.RemoveProject(ctx, deleted); err != nil {
		t.Errorf("delete of %q after a failed viewer refresh: %v", deleted, err)
	}
	// A bundle saved while the projection is not readable.
	saved, err := create("https://github.com/example/second")
	if err != nil {
		t.Errorf("create with a failing viewer refresh: %v", err)
	} else if saved == "" {
		t.Error("create answered no bundle ID")
	}

	// While the projection cannot be read, options say so.
	_, err = client.HttpGetJSON[server.LaunchOptions](ctx, api, "/api/v1/options")
	var failure *client.HttpApiError
	if !errors.As(err, &failure) || failure.Status != http.StatusInternalServerError {
		t.Errorf("options with a failing projection = %v, want HTTP 500", err)
	} else if strings.Contains(failure.Message, viewerRefreshFailureText) {
		t.Errorf("options answer leaks the raw error: %q", failure.Message)
	}
	restore()

	// With a readable projection and no background follower, options come
	// from the saved bundles.
	if saved != "" && !listed(saved) {
		t.Errorf("options do not list the created bundle %q", saved)
	}
	if listed(deleted) {
		t.Errorf("options still list the deleted bundle %q", deleted)
	}
	if saved != "" {
		restore = failViewerCapture(t, state)
		if err := api.RemoveProject(ctx, saved); err != nil {
			t.Errorf("delete of %q after a failed viewer refresh: %v", saved, err)
		}
		restore()
		if listed(saved) {
			t.Errorf("options still list the deleted bundle %q", saved)
		}
	}
}

// A failed capture in the browser follower is logged with its cause and does
// not end the follower, which would end the API server: the next revision
// refreshes the browser watch. A cancelled context ends it with the context's
// error.
func TestFollowBrowserViewsLogsACaptureFailureAndKeepsFollowing(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	logs := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	state := testRuntimeStateLoadingTheStore(t)
	watch, err := state.subscribeBrowserViews()
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	revisions := state.revisions.subscribe()
	defer revisions.Close()
	done := make(chan error, 1)
	go func() { done <- state.followBrowserViews(ctx, revisions) }()

	restore := failViewerCapture(t, state)
	state.publishRevision()
	var logged string
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(logged, "could not refresh the browser view"); {
		if time.Now().After(deadline) {
			t.Fatalf("no capture failure was logged:\n%s", logged)
		}
		select {
		case err := <-done:
			t.Fatalf("the follower stopped after a failed capture: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		logged += logs.take()
	}
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, viewerRefreshFailureText) {
		t.Errorf("the capture failure was not logged at WARN with its cause:\n%s", logged)
	}

	restore()
	before := watch.BorrowAndUpdate().Revision
	state.publishRevision()
	changed, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	for watch.BorrowAndUpdate().Revision == before {
		if err := watch.Changed(changed); err != nil {
			t.Fatalf("the next revision did not refresh the browser watch: %v", err)
		}
	}
	select {
	case err := <-done:
		t.Fatalf("the follower stopped: %v", err)
	default:
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a cancelled follower returned %v, want the context error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the follower did not return after its context was cancelled")
	}
}
