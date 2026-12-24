// Port of the notice tests of mj-cli/src/dashboard/tests.rs: the daemon's
// missing-target notice, and how a reconnect replaces, clears and expires the
// daemon failure notices.
//
// The dictation chord's notice test of the same module is
// TestTheDictationChordReportsWhyItCannotRunInTheSharedNotices in
// dashboard_actions_test.go.

package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// emptyDashboard is `DashboardState::new(Default::default(),
// State::default(), Default::default())`.
func emptyDashboard() *tui.DashboardState {
	return tui.NewDashboardState(core.DefaultConfig(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
}

// Hard-won: #1444: the terminal overwrote the daemon's missing-target notice while duplicating its persistence write.
func TestMissingTargetPollPreservesTheDaemonNotice(t *testing.T) {
	dashboard := populatedDashboard()
	dashboard.SetNotice("The daemon found the target missing.")
	update := sessionruntime.SessionManagerUpdateFromView("missing-target", client.ManagedSessionView{
		Attention:            core.SessionAttentionUnknown,
		Snapshot:             nil,
		Connected:            false,
		ConnectionGeneration: 0,
		Error: &wiretypes.ViewError{
			Kind:    wiretypes.ViewErrorKindTargetMissing,
			Message: "working directory is missing",
		},
	})
	if projection := applyWorkerPollUpdate(dashboard, update); projection != nil {
		t.Fatalf("a missing-target poll produced a projection: %#v", projection)
	}
	requireNotice(t, dashboard, "The daemon found the target missing.")
}

// The feed of this dashboard and the daemon's own store fail and recover
// independently, and share one place in the notices. The store's failure is one
// notice for all sessions, which goes when the last one recovers or ends.
func TestAStoreFailureIsShownUntilEverySessionRecovers(t *testing.T) {
	const (
		storeNotice = "Mjolnir cannot use its database: disk I/O error"
		feedNotice  = "Could not refresh sessions: connection refused"
	)
	var state core.StateState
	dashboard := populatedDashboardWith(func(populated *core.StateState) {
		for _, id := range []string{"session-1", "session-2"} {
			record := *populated.Sessions.GetShared(id)
			record.Target = core.TargetLocatorLocalBare{WorkerRoot: "/workers/" + id}
			populated.Sessions.Insert(id, record)
		}
		state = core.DeepClone(*populated)
	})
	c := idleDrainContext(dashboard)
	c.controller.State = state
	views := async.NewUnbounded[sessionruntime.SessionManagerUpdate]()
	health := async.NewUnbounded[daemonfeed.RuntimeFeedHealth]()
	c.worker = daemonfeed.NewFeed(daemonfeed.NewUnboundedSource(views))
	c.runtimeHealth = daemonfeed.NewFeed(daemonfeed.NewUnboundedSource(health))
	view := func(sessionID string, connected bool, failure *wiretypes.ViewError) {
		t.Helper()
		if err := views.Send(sessionruntime.SessionManagerUpdateFromView(sessionID, client.ManagedSessionView{Connected: connected, Error: failure})); err != nil {
			t.Fatal(err)
		}
		c.drainFeeds()
	}
	feed := func(failure *string) {
		t.Helper()
		if err := health.Send(daemonfeed.RuntimeFeedHealth{RefreshError: failure}); err != nil {
			t.Fatal(err)
		}
		c.drainFeeds()
	}
	requireNone := func(when string) {
		t.Helper()
		if shown, ok := dashboard.Notice(); ok {
			t.Fatalf("%s: notice = %q, want none", when, shown)
		}
	}
	failed := &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: "disk I/O error"}
	refused := feedNotice

	view("session-1", false, failed)
	view("session-2", false, failed)
	requireNotice(t, dashboard, storeNotice)
	view("session-1", true, nil)
	requireNotice(t, dashboard, storeNotice)
	view("session-2", true, nil)
	requireNone("every session recovered")

	// Another failure's protected notice does not hide the outage, and is
	// still there after it.
	dashboard.SetFailureNotice("Could not save the layout.")
	view("session-1", false, failed)
	requireNotice(t, dashboard, storeNotice)
	view("session-1", true, nil)
	requireNotice(t, dashboard, "Could not save the layout.")
	dashboard.ClearNotice()

	// The feed recovers first.
	view("session-1", false, failed)
	feed(&refused)
	requireNotice(t, dashboard, feedNotice)
	feed(nil)
	requireNotice(t, dashboard, storeNotice)
	// The store recovers first.
	feed(&refused)
	view("session-1", true, nil)
	requireNotice(t, dashboard, feedNotice)
	feed(nil)
	requireNone("the feed and the store recovered")

	// SQLite and the operating system word the detail.
	view("session-1", false, &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: "disk I/O error\n\x1b[31mat page 7\r"})
	if shown, ok := dashboard.Notice(); !ok || !strings.HasPrefix(shown, storeNotice) || strings.ContainsAny(shown, "\n\r\x1b") {
		t.Fatalf("notice = %q (present %v), want one clean line", shown, ok)
	}
	view("session-1", true, nil)
	requireNone("a failure with control characters ended")

	// A session that ends cannot recover, so it must not hold the notice.
	view("session-1", false, failed)
	view("session-2", false, failed)
	view("session-2", false, &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindTargetMissing, Message: "container gone"})
	requireNotice(t, dashboard, storeNotice)
	record := *state.Sessions.GetShared("session-1")
	record.State = core.SessionStateStopped
	state.Sessions.Insert("session-1", record)
	dashboard.SetState(state)
	requireNone("the last affected session ended")
}

// Hard-won: f17e582733: A reconnect could leave the unavailable notice in place; the test checks the notice is replaced when the daemon returns.
func TestAQuickReconnectReplacesTheDaemonUnavailableNotice(t *testing.T) {
	dashboard := emptyDashboard()
	now := time.Now()
	dashboard.ShareNotices(chat.NewNoticesWithClock(func() time.Time { return now }))
	dashboard.SetFailureNotice(daemonUnavailableNotice)
	showDaemonReattached(dashboard)
	requireNotice(t, dashboard, daemonRunningAgainNotice)

	dashboard.SetFailureNotice("Could not save the layout.")
	dashboard.SetFailureNotice(daemonUnavailableNotice)
	showDaemonReattached(dashboard)
	requireNotice(t, dashboard, daemonRunningAgainNotice)

	// Another fresh failure is not the reconnect's to clear.
	dashboard.SetFailureNotice("Could not save the layout.")
	showDaemonReattached(dashboard)
	requireNotice(t, dashboard, "Could not save the layout.")
}

// Hard-won: ad49507a60: A reconnect previously replaced only the unavailable notice, leaving the stopped-daemon error; the test checks that error is cleared.
func TestAReconnectReplacesTheDaemonNotRunningErrorNotice(t *testing.T) {
	// A failed request against a stopped daemon reports the client's own
	// "not running" error as a failure notice. Nothing but the reconnect
	// clears it while the dashboard idles, so the reconnect must.
	dashboard := emptyDashboard()
	stopped := client.DaemonNotRunning{MetadataPath: "daemon.json"}.Error()
	dashboard.SetFailureNotice(stopped)
	showDaemonReattached(dashboard)
	requireNotice(t, dashboard, daemonRunningAgainNotice)
}

// Hard-won: ad49507a60: A missed Missing-to-Attached event left a daemon failure until keypress; an attached keep-alive now clears it on a tick.
func TestAnAttachedKeepAliveClearsADaemonFailureWithoutATransition(t *testing.T) {
	// The keep-alive recovered without the dashboard handling the
	// Missing-to-Attached change (or the failure landed after it). The
	// connection state alone must still take the failure down, and arm the
	// reconnect notice's expiry.
	dashboard := emptyDashboard()
	now := time.Now()
	var since *time.Time

	dashboard.SetFailureNotice(daemonUnavailableNotice)
	var missing DaemonPresence = DaemonPresenceMissing{Reason: "gone"}
	if reconcileDaemonFailure(dashboard, missing, &since, now) {
		t.Fatal("a missing daemon must not change the bar")
	}
	requireNotice(t, dashboard, daemonUnavailableNotice)

	if !reconcileDaemonFailure(dashboard, DaemonPresenceAttached{}, &since, now) {
		t.Fatal("an attached keep-alive must replace the daemon failure")
	}
	requireNotice(t, dashboard, daemonRunningAgainNotice)
	if since == nil || !since.Equal(now) {
		t.Fatalf("running-again since = %v, want Some(%v)", since, now)
	}

	// An unrelated failure is not the connection state's to clear.
	dashboard.SetFailureNotice("Could not save the layout.")
	since = nil
	if reconcileDaemonFailure(dashboard, DaemonPresenceAttached{}, &since, now) {
		t.Fatal("an unrelated failure was cleared by the connection state")
	}
	requireNotice(t, dashboard, "Could not save the layout.")
}

// Hard-won: 98c04fa29d: The reconnect notice had remained for over 16 minutes on an idle dashboard; the clock tick now expires it and preserves replacement notices.
func TestTheDaemonRunningAgainNoticeExpiresByItself(t *testing.T) {
	shownAt := time.Now()
	clock := shownAt
	notices := chat.NewNoticesWithClock(func() time.Time { return clock })
	notices.Set(daemonRunningAgainNotice)
	since := &shownAt

	// Still readable: it stays.
	clock = shownAt.Add(daemonRunningAgainDisplay / 2)
	if expireDaemonRunningAgain(notices, &since) {
		t.Fatal("the notice expired while still readable")
	}
	if current, ok := notices.Current(); !ok || current != daemonRunningAgainNotice {
		t.Fatalf("notice = %q (present %v), want Some(%q)", current, ok, daemonRunningAgainNotice)
	}

	// Past its display time with no key press: the bar clears.
	clock = shownAt.Add(daemonRunningAgainDisplay)
	if !expireDaemonRunningAgain(notices, &since) {
		t.Fatal("the notice did not expire after its display time")
	}
	if current, ok := notices.Current(); ok {
		t.Fatalf("notice = %q, want None", current)
	}
	if since != nil {
		t.Fatalf("running-again since = %v, want None", since)
	}

	// A different notice that has replaced it is not this expiry's to clear.
	notices.Set(daemonRunningAgainNotice)
	since = &shownAt
	notices.Set("Could not save the layout.")
	clock = shownAt.Add(daemonRunningAgainDisplay * 2)
	if expireDaemonRunningAgain(notices, &since) {
		t.Fatal("a replacement notice was cleared by the expiry")
	}
	if current, ok := notices.Current(); !ok || current != "Could not save the layout." {
		t.Fatalf("notice = %q (present %v), want Some(%q)", current, ok, "Could not save the layout.")
	}
}
