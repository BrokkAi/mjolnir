// Port of the notice tests of mj-cli/src/dashboard/tests.rs: the daemon's
// missing-target notice, and how a reconnect replaces, clears and expires the
// daemon failure notices.
//
// The dictation chord's notice test of the same module is
// TestTheDictationChordReportsWhyItCannotRunInTheSharedNotices in
// dashboard_actions_test.go.

package cli

import (
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// emptyDashboard is `DashboardState::new(Default::default(),
// State::default(), Default::default())`.
func emptyDashboard() *tui.DashboardState {
	return tui.NewDashboardState(core.DefaultConfig(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
}

// emptyBar removes whatever notice shows, so a test starts from an empty bar.
func emptyBar(dashboard *tui.DashboardState) {
	shown, _ := dashboard.ShownNotice()
	dashboard.ClearNotice(shown)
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

	dashboard.SetFailureNotice(daemonUnavailableNotice)
	var missing DaemonPresence = DaemonPresenceMissing{Reason: "gone"}
	if reconcileDaemonFailure(dashboard, missing) != 0 {
		t.Fatal("a missing daemon must not change the bar")
	}
	requireNotice(t, dashboard, daemonUnavailableNotice)

	notice := reconcileDaemonFailure(dashboard, DaemonPresenceAttached{})
	requireNotice(t, dashboard, daemonRunningAgainNotice)
	if shown, _ := dashboard.ShownNotice(); notice == 0 || notice != shown {
		t.Fatalf("the expiry got notice %d, want %d", notice, shown)
	}

	// An unrelated failure is not the connection state's to clear.
	dashboard.SetFailureNotice("Could not save the layout.")
	if reconcileDaemonFailure(dashboard, DaemonPresenceAttached{}) != 0 {
		t.Fatal("an unrelated failure was cleared by the connection state")
	}
	requireNotice(t, dashboard, "Could not save the layout.")
}

// Hard-won: 98c04fa29d: The reconnect notice had remained for over 16 minutes on an idle dashboard; the clock tick now expires it and preserves replacement notices.
func TestTheDaemonRunningAgainNoticeExpiresByItself(t *testing.T) {
	clock := time.Now()
	notices := chat.NewNoticesWithClock(func() time.Time { return clock })
	dashboard := emptyDashboard()
	dashboard.ShareNotices(notices)
	notice := showDaemonReattached(dashboard)

	// Still readable: it stays.
	clock = clock.Add(daemonRunningAgainDisplay / 2)
	if notices.Expire(notice, daemonRunningAgainDisplay) {
		t.Fatal("the notice expired while still readable")
	}
	requireNotice(t, dashboard, daemonRunningAgainNotice)

	// Past its display time with no key press: the bar clears.
	clock = clock.Add(daemonRunningAgainDisplay / 2)
	if !notices.Expire(notice, daemonRunningAgainDisplay) {
		t.Fatal("the notice did not expire after its display time")
	}
	if current, ok := notices.Current(); ok {
		t.Fatalf("notice = %q, want None", current)
	}

	// A different notice that has replaced it is not this expiry's to clear.
	notice = showDaemonReattached(dashboard)
	notices.Set("Could not save the layout.")
	clock = clock.Add(daemonRunningAgainDisplay * 2)
	if notices.Expire(notice, daemonRunningAgainDisplay) {
		t.Fatal("a replacement notice was cleared by the expiry")
	}
	requireNotice(t, dashboard, "Could not save the layout.")
}
