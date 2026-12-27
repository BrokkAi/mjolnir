package daemon

import (
	"context"
	"errors"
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

// The browser follower reports a capture failure by returning it, so the
// daemon's owner of the follower sees it; it does not drop the error and wait
// for the next revision. A cancelled context ends it with the context's error.
func TestFollowBrowserViewsReturnsACaptureFailure(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := testRuntimeStateLoadingTheStore(t)
	follow := func(ctx context.Context) <-chan error {
		done := make(chan error, 1)
		revisions := state.revisions.subscribe()
		go func() {
			defer revisions.Close()
			done <- state.followBrowserViews(ctx, revisions)
		}()
		return done
	}

	cancelled, cancel := context.WithCancel(t.Context())
	done := follow(cancelled)
	state.publishRevision()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a cancelled follower returned %v, want the context error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the follower did not return after its context was cancelled")
	}

	failViewerCapture(t, state)
	done = follow(t.Context())
	state.publishRevision()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), viewerRefreshFailureText) {
			t.Errorf("the follower returned %v, want an error carrying the capture failure", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("follower dropped the capture error: it kept running after a failed capture")
	}
}
