// Port of the notice tests of mj-cli/src/dashboard/tests.rs: the daemon's
// missing-target notice, and how a reconnect replaces, clears and expires the
// daemon failure notices.
//
// The dictation chord's notice test of the same module is
// TestTheDictationChordReportsWhyItCannotRunInTheSharedNotices in
// dashboard_actions_test.go.

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
	saved, _ := dashboard.ShownNotice()
	dashboard.ClearNotice(saved)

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

// noticeOperations is a dashboard that can start operations. In a test under
// rerunWithoutDaemon each one reports back at once, and the test puts the
// daemon's answer in its place.
func noticeOperations() *dashboardContext {
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	c := &dashboardContext{
		readClipboard:       func() (string, error) { return "text", nil },
		dashboard:           actionsPopulatedDashboard(),
		dashboardIoTx:       updates,
		dashboardIo:         daemonfeed.NewFeed(daemonfeed.NewUnboundedSource(updates)),
		quota:               daemonfeed.NewFeed(daemonfeed.NewWatchSource(async.NewWatchCell(daemonfeed.QuotaPublication{}))),
		lifecycleUpdatesTx:  async.NewUnbounded[dashboardLifecycleUpdate](),
		lifecycleOperations: map[string]*activeLifecycleOperation{},
		criticalOperations:  tracker,
	}
	c.controller.Config = core.DefaultConfig()
	c.controller.Config.Targets["podman"] = core.TargetTemplateLocalPodman{}
	c.controller.Config.Bundles["hel"] = core.ProjectBundle{PrimaryRepo: "project"}
	c.controller.State = core.NewStateState()
	return c
}

// An operation's progress goes when its answer arrives, whether the answer
// opens a dialog, is reported in a wizard, needs no report, or comes too late
// for the wizard that asked. A newer notice stays, also when it reads the same
// because a second operation of the kind set it.
func TestAnEndedOperationTakesDownOnlyItsOwnProgress(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_ENDED_OPERATION_CHILD") {
		return
	}
	launch := tui.DashboardActionCreateSession{WorkspaceID: core.DefaultWorkspaceID, TargetTemplateID: "podman", BundleID: "hel"}
	refused := errors.New("refused")
	wizard := func(d *tui.DashboardState) { d.BeginGo(tui.GoMode{}, true, nil) }
	containerEditor := func(d *tui.DashboardState) {
		verdicts := core.NewSnapshotMap[string, wiretypes.SessionVerdict]()
		verdicts.Insert("session-1", wiretypes.SessionVerdict{ContainerSettings: wiretypes.SessionOfferReady})
		d.SetSessionVerdicts(verdicts)
		d.FocusSessions()
		d.SelectActiveSession("session-1")
		load := d.DispatchCommand(tui.CommandIdContainerSettings).(tui.DashboardActionLoadContainerHistory)
		d.ContainerHistoryLoaded(load.LoadID, core.NewSnapshotMap[string, []string](), nil)
		action := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if save, ok := action.(tui.DashboardActionSaveContainerSettings); !ok || save.SaveID != 1 {
			t.Fatalf("the editor saved %#v", action)
		}
	}
	originDialog := func(d *tui.DashboardState) {
		pre := startResumeCheck(t, d)
		d.ShowRepositoryOriginDialog("session-1", "project", "abc", "old", "new", pre.Launch)
	}
	missingDirectoryDialog := func(d *tui.DashboardState) {
		pre := startResumeCheck(t, d)
		d.ShowMissingDirectoryDialog(pre.Launch.(tui.DashboardActionResumeSession), core.ResumeRepositorySourcePreflightMissingDirectory{TargetID: "podman"})
	}
	closed := (*tui.DashboardState).CancelModal
	mounts := tui.DashboardActionValidateSessionMounts{TargetTemplateID: "podman", Launch: launch}
	origin := tui.DashboardActionReplaceResumeRepositoryOrigin{SessionID: "session-1", RepositoryID: "project", Launch: launch}
	history := tui.DashboardActionPreflightResumeRepositories{Launch: tui.DashboardActionResumeSession{SessionID: "session-1", TargetTemplateID: "podman"}}
	moved := core.ResumeRepositorySourcePreflightRepositoryMoved{Value: core.ResumeRepositorySourceMismatch{SessionID: "session-1", RepositoryID: "project"}}
	upgrade := core.ContainerUpgradePreview{SessionID: "session-1", Available: true}
	repositories := func(preflight core.ResumeRepositorySourcePreflight, err error) func(dashboardIoUpdate) dashboardIoUpdate {
		return func(update dashboardIoUpdate) dashboardIoUpdate {
			answer := update.(dashboardIoUpdateResumeRepositoryPreflight)
			answer.apply.preflight, answer.err = preflight, err
			return answer
		}
	}
	mountsAnswer := func(failure client.SessionMountValidation) func(dashboardIoUpdate) dashboardIoUpdate {
		return func(update dashboardIoUpdate) dashboardIoUpdate {
			answer := update.(dashboardIoUpdateSessionMountValidation)
			answer.failure, answer.err = failure, nil
			return answer
		}
	}
	upgradeAnswer := func(update dashboardIoUpdate) dashboardIoUpdate {
		answer := update.(dashboardIoUpdateContainerUpgradePreview)
		answer.preview, answer.err = upgrade, nil
		return answer
	}
	projectAnswer := func(update dashboardIoUpdate) dashboardIoUpdate {
		answer := update.(dashboardIoUpdateProjectValidation)
		answer.resolved, answer.err = "/work", nil
		return answer
	}
	replacementAnswer := func(update dashboardIoUpdate) dashboardIoUpdate {
		answer := update.(dashboardIoUpdateReplacementDirectoryValidation)
		answer.resolved, answer.err = "/work", nil
		return answer
	}
	mountAnswer := func(update dashboardIoUpdate) dashboardIoUpdate {
		answer := update.(dashboardIoUpdateMountValidation)
		answer.resolved, answer.err = "/opt", nil
		return answer
	}
	asReported := func(update dashboardIoUpdate) dashboardIoUpdate { return update }
	for _, test := range []struct {
		name string
		// open is what is on screen when the operation starts, and leave what
		// the person does before it ends; nil for nothing.
		open   func(*tui.DashboardState)
		action tui.DashboardAction
		leave  func(*tui.DashboardState)
		// answer makes the daemon's answer from what the operation reported.
		answer func(dashboardIoUpdate) dashboardIoUpdate
		// want is the notice the answer itself sets, if any.
		want string
		// closes is whether the answer closes what is open.
		closes bool
		// reread is whether the answer starts a read of the stored metadata
		// that reports the change when it ends.
		reread bool
	}{
		{name: "container upgrade, confirmation", action: tui.DashboardActionPreviewContainerUpgrade{SessionID: "session-1"}, answer: upgradeAnswer},
		{name: "container upgrade, normal restart", action: tui.DashboardActionPreviewContainerUpgrade{SessionID: "session-1"}, answer: asReported},
		{
			name: "container settings, upgrade needed", action: tui.DashboardActionSaveContainerSettings{SessionID: "session-1"},
			answer: func(update dashboardIoUpdate) dashboardIoUpdate {
				answer := update.(dashboardIoUpdateContainerSettings)
				answer.upgradePreview, answer.err = &upgrade, nil
				return answer
			},
		},
		{
			name: "container settings, saved", open: containerEditor,
			action: tui.DashboardActionSaveContainerSettings{SaveID: 1, SessionID: "session-1"},
			answer: func(update dashboardIoUpdate) dashboardIoUpdate {
				answer := update.(dashboardIoUpdateContainerSettings)
				answer.err = nil
				return answer
			},
			want: "Container settings saved for session-.", closes: true, reread: true,
		},
		{
			// The editor reports the failure itself.
			name: "container settings, failed in the editor", open: containerEditor,
			action: tui.DashboardActionSaveContainerSettings{SaveID: 1, SessionID: "session-1"}, answer: asReported,
		},
		{
			name: "container settings, failed after the editor closed", open: containerEditor, leave: closed,
			action: tui.DashboardActionSaveContainerSettings{SaveID: 1, SessionID: "session-1"},
			answer: func(update dashboardIoUpdate) dashboardIoUpdate {
				answer := update.(dashboardIoUpdateContainerSettings)
				answer.err = refused
				return answer
			},
			want: "Container settings failed for session-: refused",
		},
		{name: "attached directories, refused", open: wizard, action: mounts, answer: mountsAnswer(&wiretypes.DaemonPair[string, string]{First: "/opt", Second: "missing"})},
		{name: "attached directories, passed", open: wizard, action: mounts, answer: mountsAnswer(nil)},
		{name: "attached directories, wizard closed", open: wizard, action: mounts, leave: closed, answer: mountsAnswer(nil)},
		{name: "replacement origin, refused", open: originDialog, action: origin, answer: repositories(nil, refused)},
		{name: "replacement origin, wrong history", open: originDialog, action: origin, answer: repositories(moved, nil)},
		{name: "replacement origin, dialog closed", open: originDialog, action: origin, leave: closed, answer: repositories(nil, refused)},
		{name: "checkpoint history, raw checkout", open: wizard, action: history, answer: repositories(core.ResumeRepositorySourcePreflightConvertingRawCheckout{Preview: &core.RawConversionPreview{}}, nil)},
		{name: "checkpoint history, origin moved", open: wizard, action: history, answer: repositories(moved, nil)},
		{name: "checkpoint history, wizard closed", open: wizard, action: history, leave: closed, answer: repositories(moved, nil)},
		{name: "checkpoint history, failed", open: wizard, action: history, answer: repositories(nil, refused), want: "Could not check checkpoint repositories: refused"},
		{name: "attached directory, passed", open: wizard, action: tui.DashboardActionValidateMountSource{TargetTemplateID: "podman", Source: "/opt"}, answer: mountAnswer},
		{name: "attached directory, wizard closed", open: wizard, action: tui.DashboardActionValidateMountSource{TargetTemplateID: "podman", Source: "/opt"}, leave: closed, answer: asReported},
		{name: "project directory, passed", open: wizard, action: tui.DashboardActionValidateProjectDirectory{TargetTemplateID: "podman", Directory: "/work"}, answer: projectAnswer},
		{name: "replacement directory, passed", open: missingDirectoryDialog, action: tui.DashboardActionValidateReplacementDirectory{TargetTemplateID: "podman", Directory: "/work"}, answer: replacementAnswer},
		{name: "replacement directory, dialog closed", open: missingDirectoryDialog, action: tui.DashboardActionValidateReplacementDirectory{TargetTemplateID: "podman", Directory: "/work"}, leave: closed, answer: asReported},
		{name: "project directory, wizard closed", open: wizard, action: tui.DashboardActionValidateProjectDirectory{TargetTemplateID: "podman", Directory: "/work"}, leave: closed, answer: asReported},
		{
			name: "recent projects, wizard closed", open: wizard, action: tui.DashboardActionLoadMountHistory{}, leave: closed,
			answer: func(update dashboardIoUpdate) dashboardIoUpdate {
				answer := update.(dashboardIoUpdateProjectCatalog)
				answer.err = nil
				return answer
			},
		},
		{
			name: "clipboard, pasted", action: tui.DashboardActionPasteFromClipboard{}, answer: asReported,
		},
		{
			name: "one profile's quota, accepted", action: tui.DashboardActionProbeQuotaProfile{ProfileID: "codex-1"},
			answer: func(update dashboardIoUpdate) dashboardIoUpdate {
				answer := update.(dashboardIoUpdateQuotaProbeRequested)
				answer.err = nil
				return answer
			},
		},
		{
			name: "project created, wizard closed", open: wizard, action: tui.DashboardActionCreateBundle{RequestID: 7}, leave: closed,
			answer: func(update dashboardIoUpdate) dashboardIoUpdate {
				answer := update.(dashboardIoUpdateCreatedBundle)
				answer.created, answer.err = createdBundleUpdate{bundleID: "hel", bundle: core.ProjectBundle{PrimaryRepo: "project"}}, nil
				return answer
			},
		},
		{
			name: "another client's operation, cancelled", action: tui.DashboardActionCancelOperation{SessionID: "session-1", Kind: tui.SessionOperationKindMoving},
			answer: func(update dashboardIoUpdate) dashboardIoUpdate {
				answer := update.(dashboardIoUpdateLifecycleCancellation)
				answer.err = nil
				return answer
			},
		},
	} {
		for _, newer := range []string{"nothing newer", "another report", "the same operation again"} {
			t.Run(test.name+"/"+newer, func(t *testing.T) {
				c := noticeOperations()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				if test.open != nil {
					test.open(c.dashboard)
				}
				emptyBar(c.dashboard)
				if err := applyDashboardAction(ctx, c, test.action); err != nil {
					t.Fatal(err)
				}
				progress, _ := c.dashboard.Notice()
				if !strings.HasSuffix(progress, "…") {
					t.Fatalf("the operation started with notice %q", progress)
				}
				update, ok := c.dashboardIoTx.Recv(ctx)
				if _, first := update.(dashboardIoUpdateMountHistory); first {
					update, ok = c.dashboardIoTx.Recv(ctx)
				}
				if !ok {
					t.Fatal("the operation reported nothing")
				}
				if test.leave != nil {
					test.leave(c.dashboard)
				}
				want := test.want
				if newer != "nothing newer" {
					other := "Copied."
					if newer == "the same operation again" {
						other = progress
					}
					c.dashboard.SetNotice(other)
					if want == "" {
						want = other
					}
				}
				c.applyDashboardIoUpdate(test.answer(update))
				if test.reread {
					read, ok := c.dashboardIoTx.Recv(ctx)
					if _, isRead := read.(dashboardIoUpdateContainerSettingsReloaded); !ok || !isRead {
						t.Fatalf("the answer started no metadata read: %#v", read)
					}
					c.applyDashboardIoUpdate(read)
				}
				if notice, _ := c.dashboard.Notice(); notice != want {
					t.Errorf("after the answer: notice %q, want %q", notice, want)
				}
				if test.closes && c.dashboard.ModalOpen() {
					t.Error("the answer left its dialog open")
				}
			})
		}
	}
}

// A refused suspension is reported in a dialog. Its progress goes then, and so
// does that of its cancellation, which lasts until the suspension ends. The
// daemon's answer to the cancellation only says that it was asked.
func TestARefusedSuspensionTakesItsProgressDown(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_REFUSED_SUSPENSION_CHILD") {
		return
	}
	for _, test := range []struct {
		name            string
		cancel          bool
		progress, other string
	}{
		{name: "refused", progress: "Suspending First…"},
		{name: "refused, other notice", progress: "Suspending First…", other: "Copied."},
		{name: "cancelled", cancel: true, progress: "Cancelling suspending for First…"},
		{name: "cancelled, other notice", cancel: true, progress: "Cancelling suspending for First…", other: "Copied."},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := noticeOperations()
			c.controller.State.Sessions.Insert("session-1", core.SessionRecord{ID: "session-1", Title: "First"})
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			if err := applyDashboardAction(ctx, c, tui.DashboardActionSuspend{SessionID: "session-1"}); err != nil {
				t.Fatal(err)
			}
			if test.cancel {
				if err := applyDashboardAction(ctx, c, tui.DashboardActionCancelOperation{SessionID: "session-1", Kind: tui.SessionOperationKindSuspending}); err != nil {
					t.Fatal(err)
				}
				update, _ := c.dashboardIoTx.Recv(ctx)
				answer, ok := update.(dashboardIoUpdateLifecycleCancellation)
				if !ok {
					t.Fatalf("update %#v, want the cancellation's answer", update)
				}
				answer.err = nil
				c.applyDashboardIoUpdate(answer)
			}
			requireNotice(t, c.dashboard, test.progress)
			if test.other != "" {
				c.dashboard.SetNotice(test.other)
			}
			ended, ok := c.lifecycleUpdatesTx.Recv(ctx)
			if !ok {
				t.Fatal("the suspension did not end")
			}
			ended.failure = &dashboardLifecycleFailure{kind: dashboardLifecycleFailed, message: "refused"}
			completion := takeLifecycleCompletion(c.lifecycleOperations, &ended)
			c.applyLifecycleReloaded(&lifecycleReloaded{reload: lifecycleReload{update: ended, operation: completion.operation}})
			if !c.dashboard.ModalOpen() {
				t.Fatal("the refusal opened no dialog")
			}
			if notice, _ := c.dashboard.Notice(); notice != test.other {
				t.Errorf("after the refusal: notice %q, want %q", notice, test.other)
			}
		})
	}
}

// A saved project waits for the runtime feed to show it. The notice of that
// wait goes when the feed does, though the wizard that asked has closed.
func TestTheWaitForTheRuntimeViewTakesItsNoticeDown(t *testing.T) {
	for _, other := range []string{"", "Copied."} {
		c := noticeOperations()
		bundle := core.ProjectBundle{PrimaryRepo: "fresh"}
		c.applyDashboardIoUpdate(dashboardIoUpdateCreatedBundle{requestID: 7, created: createdBundleUpdate{bundleID: "fresh", bundle: bundle}})
		requireNotice(t, c.dashboard, "Saved; waiting for the runtime view…")
		if other != "" {
			c.dashboard.SetNotice(other)
		}
		c.controller.Config.Bundles["fresh"] = bundle
		if !c.drainDashboardIo() {
			t.Fatal("the project is still waited for")
		}
		if notice, _ := c.dashboard.Notice(); notice != other {
			t.Errorf("after the wait: notice %q, want %q", notice, other)
		}
	}
}

// quotaRefreshFeed gives c a quota feed and returns a function that publishes
// one daemon's finished-cycle count on it and takes it in.
func quotaRefreshFeed(c *dashboardContext) func(daemon string, cycles uint64) {
	quotas := async.NewWatchCell(daemonfeed.QuotaPublication{})
	c.quota = daemonfeed.NewFeed(daemonfeed.NewWatchSource(quotas))
	return func(daemon string, cycles uint64) {
		quotas.SendReplace(quotaPublication(daemon, cycles))
		c.drainQuotaUpdates()
	}
}

func quotaPublication(daemon string, cycles uint64) daemonfeed.QuotaPublication {
	return daemonfeed.QuotaPublication{Incarnation: daemon, Snapshot: wiretypes.QuotaSnapshot{Cycles: cycles}}
}

// accepted is answer as the daemon gives it when it accepts the request.
func (answer dashboardIoUpdateQuotaRefreshRequested) accepted() dashboardIoUpdateQuotaRefreshRequested {
	answer.err = nil
	return answer
}

// acceptedBy is answer as the daemon publishing as daemon gives it when it
// takes the request in, with the cycles it had finished then. accepted is the
// answer of an older daemon, which sends no receipt.
func (answer dashboardIoUpdateQuotaRefreshRequested) acceptedBy(daemon string, cycles uint64) dashboardIoUpdateQuotaRefreshRequested {
	answer.err = nil
	answer.receipt = &client.QuotaRefreshReceipt{Incarnation: daemon, Cycles: cycles}
	return answer
}

// refused is answer as a daemon gives it when it refuses the request.
func (answer dashboardIoUpdateQuotaRefreshRequested) refused() dashboardIoUpdateQuotaRefreshRequested {
	answer.err = &client.HttpApiError{Status: http.StatusInternalServerError, Message: "quota service is not running"}
	return answer
}

// requireQuotaRequest waits for the answer to a quota refresh request, which
// shows that it was made. No daemon runs under rerunWithoutDaemon, so each
// request fails at once. The failure is returned and not applied.
func requireQuotaRequest(t *testing.T, c *dashboardContext) dashboardIoUpdateQuotaRefreshRequested {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		update, ok := c.dashboardIo.Wait(ctx)
		if !ok {
			t.Fatal("the daemon was not asked for quota")
		}
		if answer, quota := update.(dashboardIoUpdateQuotaRefreshRequested); quota {
			if answer.err == nil {
				t.Fatal("a quota refresh request succeeded without a daemon")
			}
			return answer
		}
	}
}

// A quota refresh the person asked for ends when the daemon that was asked
// finishes a later cycle. A daemon that takes over first counts from zero and
// may have nothing due, so it is asked again, whatever its count.
//
// Hard-won: #2593: the refresh notice stayed in the footer after the daemon was replaced during the refresh
func TestAQuotaRefreshNoticeEndsAcrossADaemonReplacement(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_REFRESH_REPLACEMENT_CHILD") {
		return
	}
	const asked = 1
	for _, replacementCount := range []uint64{0, asked, asked + 3} {
		t.Logf("replacement starts at %d", replacementCount)
		c := noticeOperations()
		publish := quotaRefreshFeed(c)

		publish("first", asked)
		check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
		c.applyDashboardIoUpdate(requireQuotaRequest(t, c).acceptedBy("first", asked))
		publish("first", asked)
		requireNotice(t, c.dashboard, quotaRefreshNotice)

		publish("second", replacementCount)
		c.applyDashboardIoUpdate(requireQuotaRequest(t, c).acceptedBy("second", replacementCount))
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("second", replacementCount)
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("second", replacementCount+1)
		requireNotice(t, c.dashboard, quotaRefreshedNotice)
		if c.manualQuotaRefresh != nil {
			t.Fatalf("the refresh still waits for %+v", *c.manualQuotaRefresh)
		}
	}
}

// Quota cycles end and daemons are replaced while a request is unanswered.
// Only the answer to the latest request says whether the refresh goes on: its
// failure is always reported, and answers to replaced requests change nothing.
func TestAQuotaRefreshFollowsTheAnswerToItsLatestRequest(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_REFRESH_ANSWER_CHILD") {
		return
	}
	c := noticeOperations()
	publish := quotaRefreshFeed(c)
	press := func() dashboardIoUpdateQuotaRefreshRequested {
		t.Helper()
		check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
		return requireQuotaRequest(t, c)
	}

	// The daemon is replaced before it answers. The request may still reach
	// the replacement, so the replacement is asked only after the answer. The
	// replacement took it in, so it is not asked again, and its next cycle
	// ends the refresh.
	publish("first", 1)
	first := press()
	publish("second", 1)
	if c.manualQuotaRefresh.askedUnder != "first" {
		t.Fatal("the replacement was asked before the answer to the ask that may reach it")
	}
	c.applyDashboardIoUpdate(first.acceptedBy("second", 1))
	if !c.manualQuotaRefresh.answered {
		t.Fatal("the daemon that took the request in was asked again")
	}
	requireNotice(t, c.dashboard, quotaRefreshNotice)
	publish("second", 2)
	requireNotice(t, c.dashboard, quotaRefreshedNotice)
	requireNoQuotaRefreshWaiting(t, c)

	// A second press replaces the first, also at the same count. A cycle that
	// ends before the answer does not hide the refusal.
	replaced, current := press(), press()
	c.applyDashboardIoUpdate(replaced)
	publish("second", 3)
	requireNotice(t, c.dashboard, quotaRefreshNotice)
	current = current.refused()
	c.applyDashboardIoUpdate(current)
	failure := "Could not refresh quota: " + current.err.Error()
	requireNotice(t, c.dashboard, failure)
	publish("second", 4)
	requireNotice(t, c.dashboard, failure)
}

// A quota refresh request no daemon answered was sent while the daemon was
// going away. Its failure shows, but the request stays: the daemon that takes
// over is asked again, though the asked daemon publishes a later cycle after
// the failure. Asking again shows nothing, so it never covers a later notice.
func TestAQuotaRefreshNoDaemonAnsweredIsSentToTheReplacement(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_REFRESH_UNANSWERED_CHILD") {
		return
	}
	c := noticeOperations()
	publish := quotaRefreshFeed(c)

	publish("first", 1)
	check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
	lost := requireQuotaRequest(t, c)
	c.applyDashboardIoUpdate(lost)
	requireNotice(t, c.dashboard, "Could not refresh quota: "+lost.err.Error())
	publish("first", 2)
	if c.manualQuotaRefresh != lost.request || !c.manualQuotaRefresh.answered {
		t.Fatal("the request no daemon answered was dropped or asked again of the same daemon")
	}

	c.dashboard.SetNotice("Copied.")
	publish("second", 0)
	c.applyDashboardIoUpdate(requireQuotaRequest(t, c).accepted())
	publish("second", 1)
	if c.manualQuotaRefresh != nil {
		t.Fatalf("the refresh still waits for %+v", *c.manualQuotaRefresh)
	}
	requireNotice(t, c.dashboard, "Copied.")
}

// The replacement can publish before the failure is taken: the failure then
// asks it at once, rather than waiting for a later publication that may never
// come.
func TestAQuotaRefreshNoDaemonAnsweredAsksAReplacementAlreadyPublished(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_REFRESH_UNANSWERED_PUBLISHED_CHILD") {
		return
	}
	c := noticeOperations()
	quotas := async.NewWatchCell(quotaPublication("first", 1))
	c.quota = daemonfeed.NewFeed(daemonfeed.NewWatchSource(quotas))
	c.drainQuotaUpdates()

	check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
	lost := requireQuotaRequest(t, c)
	quotas.SendReplace(quotaPublication("second", 0))
	c.applyDashboardIoUpdate(lost)
	c.applyDashboardIoUpdate(requireQuotaRequest(t, c).accepted())
	c.drainQuotaUpdates()
	quotas.SendReplace(quotaPublication("second", 1))
	c.drainQuotaUpdates()
	if c.manualQuotaRefresh != nil {
		t.Fatalf("the refresh still waits for %+v", *c.manualQuotaRefresh)
	}
}

// The dashboard asks again when the feed shows a daemon it has not asked and
// that did not take the request in, and cannot tell which that is: the feed
// can be empty, lag behind the daemon the request reached, or show a
// replacement that never saw it. The ask carries the request's ID, which a
// daemon that took the request in ignores while it answers with the daemon
// that did and the cycles it had finished then (#2823). A press makes a new
// ID.
func TestAQuotaRefreshAskedAgainCarriesItsID(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_REFRESH_SAME_ID_CHILD") {
		return
	}
	press := func(t *testing.T, c *dashboardContext) dashboardIoUpdateQuotaRefreshRequested {
		t.Helper()
		check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
		answer := requireQuotaRequest(t, c)
		if answer.requestID == "" {
			t.Fatal("the request has no ID")
		}
		return answer
	}
	t.Run("the feed was empty and lags behind the daemon that took it in", func(t *testing.T) {
		c := noticeOperations()
		publish := quotaRefreshFeed(c)
		first := press(t, c)
		c.applyDashboardIoUpdate(first.acceptedBy("B", 0))
		publish("A", 5)
		again := requireQuotaRequest(t, c)
		if again.requestID != first.requestID {
			t.Fatalf("asked again under %q, want %q", again.requestID, first.requestID)
		}
		// B ignores the repeat and says again where the request stands. The
		// older daemon the feed shows is not asked twice, and does not end
		// the refresh: only B's next cycle does.
		c.applyDashboardIoUpdate(again.acceptedBy("B", 0))
		publish("A", 6)
		if !c.manualQuotaRefresh.answered {
			t.Fatal("a daemon was asked again while the feed still shows the same one")
		}
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("B", 1)
		requireNotice(t, c.dashboard, quotaRefreshedNotice)
		requireNoQuotaRefreshWaiting(t, c)
	})
	t.Run("a replacement takes over from the daemon that accepted it", func(t *testing.T) {
		c := noticeOperations()
		publish := quotaRefreshFeed(c)
		publish("A", 3)
		first := press(t, c)
		c.applyDashboardIoUpdate(first.acceptedBy("A", 3))
		publish("A", 3)
		if !c.manualQuotaRefresh.answered {
			t.Fatal("the daemon that accepted the request was asked again")
		}
		publish("C", 2)
		again := requireQuotaRequest(t, c)
		if again.requestID != first.requestID {
			t.Fatalf("asked again under %q, want %q", again.requestID, first.requestID)
		}
		c.applyDashboardIoUpdate(again.acceptedBy("C", 2))
		publish("C", 2)
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("C", 3)
		requireNotice(t, c.dashboard, quotaRefreshedNotice)
		requireNoQuotaRefreshWaiting(t, c)
	})
	t.Run("no daemon answered", func(t *testing.T) {
		c := noticeOperations()
		publish := quotaRefreshFeed(c)
		publish("first", 3)
		lost := press(t, c)
		c.applyDashboardIoUpdate(lost)
		publish("second", 0)
		again := requireQuotaRequest(t, c)
		if again.requestID != lost.requestID {
			t.Fatalf("asked again under %q, want %q", again.requestID, lost.requestID)
		}
	})
	t.Run("an older daemon sends no receipt", func(t *testing.T) {
		// It does not ignore repeats, so the cycle that follows the ask ends the
		// refresh, as before the receipt. With an empty feed at the ask that
		// is the next daemon the feed shows, which is asked.
		c := noticeOperations()
		publish := quotaRefreshFeed(c)
		publish("first", 3)
		c.applyDashboardIoUpdate(press(t, c).accepted())
		publish("first", 3)
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("first", 4)
		requireNotice(t, c.dashboard, quotaRefreshedNotice)

		c = noticeOperations()
		publish = quotaRefreshFeed(c)
		c.applyDashboardIoUpdate(press(t, c).accepted())
		publish("A", 5)
		c.applyDashboardIoUpdate(requireQuotaRequest(t, c).accepted())
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("A", 6)
		requireNotice(t, c.dashboard, quotaRefreshedNotice)
	})
	t.Run("a second press makes a new ID", func(t *testing.T) {
		c := noticeOperations()
		publish := quotaRefreshFeed(c)
		publish("first", 3)
		first := press(t, c)
		c.applyDashboardIoUpdate(first.acceptedBy("first", 3))
		second := press(t, c)
		if second.requestID == first.requestID {
			t.Fatalf("two presses ask under %q", first.requestID)
		}
		c.applyDashboardIoUpdate(second.acceptedBy("first", 3))
		publish("older", 0)
		if again := requireQuotaRequest(t, c); again.requestID != second.requestID {
			t.Fatalf("asked again under %q, want the latest press's %q", again.requestID, second.requestID)
		}
	})
}

// The daemon that took the request in can finish a cycle before the feed shows
// it. The refresh then ends on the first cycle the feed shows of that daemon:
// the request is not asked again, and no later cycle is awaited. The answer
// to the ask can come before or after the feed shows the daemon.
func TestAQuotaRefreshEndsOnTheFirstCycleSeenOfADaemonThatRanIt(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_REFRESH_FIRST_CYCLE_CHILD") {
		return
	}
	for _, answerFirst := range []bool{false, true} {
		t.Logf("the answer comes first: %v", answerFirst)
		c := noticeOperations()
		publish := quotaRefreshFeed(c)
		publish("A", 3)
		check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
		asked := requireQuotaRequest(t, c).acceptedBy("B", 0)
		if answerFirst {
			c.applyDashboardIoUpdate(asked)
			requireNotice(t, c.dashboard, quotaRefreshNotice)
			publish("B", 1)
		} else {
			publish("B", 1)
			requireNotice(t, c.dashboard, quotaRefreshNotice)
			c.applyDashboardIoUpdate(asked)
		}
		requireNotice(t, c.dashboard, quotaRefreshedNotice)
		requireNoQuotaRefreshWaiting(t, c)
	}
}

func requireNoQuotaRefreshWaiting(t *testing.T, c *dashboardContext) {
	t.Helper()
	if c.manualQuotaRefresh != nil {
		t.Fatalf("the refresh still waits for %+v", *c.manualQuotaRefresh)
	}
}

// A daemon that refused the quota request has decided: no later daemon is
// asked.
func TestARefusedQuotaRefreshIsNotSentAgain(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_REFRESH_REFUSED_CHILD") {
		return
	}
	c := noticeOperations()
	publish := quotaRefreshFeed(c)

	publish("first", 1)
	check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
	refusal := requireQuotaRequest(t, c).refused()
	c.applyDashboardIoUpdate(refusal)
	failure := "Could not refresh quota: " + refusal.err.Error()
	requireNotice(t, c.dashboard, failure)
	publish("second", 0)
	if c.manualQuotaRefresh != nil {
		t.Fatalf("a refused refresh waits for %+v", *c.manualQuotaRefresh)
	}
	requireNotice(t, c.dashboard, failure)
}

// accepted is answer as the daemon gives it when it accepts the probe.
func (answer dashboardIoUpdateQuotaProbeRequested) accepted() dashboardIoUpdateQuotaProbeRequested {
	answer.err = nil
	return answer
}

// refused is answer as a daemon gives it when it refuses the probe.
func (answer dashboardIoUpdateQuotaProbeRequested) refused() dashboardIoUpdateQuotaProbeRequested {
	answer.err = &client.HttpApiError{Status: http.StatusInternalServerError, Message: "quota service is not running"}
	return answer
}

// requireQuotaProbes waits for the answers to one probe request for each of
// profiles, in whichever order they come, and fails on a request for another
// profile or a second one for the same profile. No daemon runs under
// rerunWithoutDaemon, so each fails at once. None is applied.
func requireQuotaProbes(t *testing.T, c *dashboardContext, profiles ...string) map[string]dashboardIoUpdateQuotaProbeRequested {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	answers := map[string]dashboardIoUpdateQuotaProbeRequested{}
	for len(answers) < len(profiles) {
		update, ok := c.dashboardIo.Wait(ctx)
		if !ok {
			t.Fatalf("the daemon was not asked to probe each of %v; asked for %d", profiles, len(answers))
		}
		answer, probe := update.(dashboardIoUpdateQuotaProbeRequested)
		if !probe {
			continue
		}
		if _, twice := answers[answer.profileID]; twice || !slices.Contains(profiles, answer.profileID) {
			t.Fatalf("the daemon was asked to probe %s again or unexpectedly; want one request each for %v", answer.profileID, profiles)
		}
		if answer.err == nil {
			t.Fatal("a quota probe request succeeded without a daemon")
		}
		answers[answer.profileID] = answer
	}
	return answers
}

// pressQuotaProbe presses Refresh on profileID's quota row and returns the
// answer to the request, not applied.
func pressQuotaProbe(t *testing.T, c *dashboardContext, profileID string) dashboardIoUpdateQuotaProbeRequested {
	t.Helper()
	check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionProbeQuotaProfile{ProfileID: profileID}))
	return requireQuotaProbes(t, c, profileID)[profileID]
}

// A probe of one profile that no daemon answered was asked while the daemon
// was going away. A replacement would not probe the profile by itself: not
// while its stored report is fresh, and never when the profile is disabled.
// So the failure shows, the request stays, and each daemon that takes over is
// asked once, without a notice, until one answers. The daemon that was asked
// is not asked again, however many cycles it publishes.
func TestAQuotaProbeNoDaemonAnsweredIsSentToEachReplacementOnce(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_PROBE_UNANSWERED_CHILD") {
		return
	}
	c := noticeOperations()
	disabled := core.NewHarnessProfile(core.HarnessKindCodex, "/profiles/codex-1")
	disabled.Enabled = false
	c.controller.Config.Profiles = map[string]core.HarnessProfile{"codex-1": disabled}
	publish := quotaRefreshFeed(c)

	publish("first", 1)
	lost := pressQuotaProbe(t, c, "codex-1")
	c.applyDashboardIoUpdate(lost)
	requireNotice(t, c.dashboard, "Could not refresh codex-1's quota: "+lost.err.Error())
	waiting := waitingQuotaProbe(t, c, "codex-1")
	publish("first", 2)
	if waitingQuotaProbe(t, c, "codex-1") != waiting {
		t.Fatal("the daemon that did not answer was asked again")
	}

	c.dashboard.SetNotice("Copied.")
	publish("second", 0)
	lostAgain := requireQuotaProbes(t, c, "codex-1")["codex-1"]
	requireNotice(t, c.dashboard, "Copied.")
	c.applyDashboardIoUpdate(lostAgain)
	waiting = waitingQuotaProbe(t, c, "codex-1")
	publish("second", 1)
	if waitingQuotaProbe(t, c, "codex-1") != waiting {
		t.Fatal("the replacement that did not answer was asked again")
	}

	publish("third", 0)
	c.applyDashboardIoUpdate(requireQuotaProbes(t, c, "codex-1")["codex-1"].accepted())
	requireNoQuotaProbeWaiting(t, c, "codex-1")
}

// Probes of two profiles go unanswered while the daemon is replaced. Each is
// asked of the replacement once. One answer comes only after the replacement
// has published: that request is asked of it then, not when it published,
// so a probe never has two requests in flight.
func TestQuotaProbesOfTwoProfilesNoDaemonAnsweredAreBothSentToTheReplacement(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_PROBE_TWO_PROFILES_CHILD") {
		return
	}
	c := noticeOperations()
	publish := quotaRefreshFeed(c)

	publish("first", 1)
	lostA := pressQuotaProbe(t, c, "claude-1")
	lostB := pressQuotaProbe(t, c, "codex-1")
	c.applyDashboardIoUpdate(lostA)
	inFlight := waitingQuotaProbe(t, c, "codex-1")
	publish("second", 0)
	if waitingQuotaProbe(t, c, "codex-1") != inFlight {
		t.Fatal("a probe was asked again before its answer")
	}
	c.applyDashboardIoUpdate(lostB)
	resent := requireQuotaProbes(t, c, "claude-1", "codex-1")
	c.applyDashboardIoUpdate(resent["claude-1"].accepted())
	c.applyDashboardIoUpdate(resent["codex-1"].accepted())
	requireNoQuotaProbeWaiting(t, c, "claude-1")
	requireNoQuotaProbeWaiting(t, c, "codex-1")
}

// A daemon that accepted or refused a probe has decided: no later daemon is
// asked. A probe no daemon answered, asked at the same time, is.
func TestOnlyAQuotaProbeNoDaemonAnsweredIsSentAgain(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_PROBE_ANSWERED_CHILD") {
		return
	}
	c := noticeOperations()
	publish := quotaRefreshFeed(c)

	publish("first", 1)
	refused := pressQuotaProbe(t, c, "claude-1").refused()
	accepted := pressQuotaProbe(t, c, "codex-1").accepted()
	lost := pressQuotaProbe(t, c, "codex-2")
	c.applyDashboardIoUpdate(lost)
	c.applyDashboardIoUpdate(accepted)
	c.applyDashboardIoUpdate(refused)
	failure := "Could not refresh claude-1's quota: " + refused.err.Error()
	requireNotice(t, c.dashboard, failure)
	requireNoQuotaProbeWaiting(t, c, "claude-1")
	requireNoQuotaProbeWaiting(t, c, "codex-1")

	publish("second", 0)
	c.applyDashboardIoUpdate(requireQuotaProbes(t, c, "codex-2")["codex-2"].accepted())
	requireNoQuotaProbeWaiting(t, c, "claude-1")
	requireNoQuotaProbeWaiting(t, c, "codex-1")
	requireNoQuotaProbeWaiting(t, c, "codex-2")
	requireNotice(t, c.dashboard, failure)
}

// Pressing Refresh again on a profile replaces its earlier request. Only the
// answer to the latest request decides; an earlier one changes nothing, even
// when it comes last. So the replacement is asked once.
func TestAQuotaProbeFollowsTheAnswerToItsLatestRequest(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_PROBE_LATEST_CHILD") {
		return
	}
	c := noticeOperations()
	publish := quotaRefreshFeed(c)

	publish("first", 1)
	replaced := pressQuotaProbe(t, c, "codex-1")
	current := pressQuotaProbe(t, c, "codex-1")
	c.applyDashboardIoUpdate(current)
	c.dashboard.SetNotice("Copied.")
	c.applyDashboardIoUpdate(replaced)
	requireNotice(t, c.dashboard, "Copied.")

	publish("second", 0)
	resent := requireQuotaProbes(t, c, "codex-1")["codex-1"]
	c.applyDashboardIoUpdate(replaced.accepted())
	waitingQuotaProbe(t, c, "codex-1")
	c.applyDashboardIoUpdate(resent.accepted())
	requireNoQuotaProbeWaiting(t, c, "codex-1")
}

// A probe asked again, for a feed that shows another daemon, keeps its ID so
// a daemon that took it in ignores the repeat; a press makes a new one
// (#2823).
func TestAQuotaProbeAskedAgainCarriesItsID(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_PROBE_SAME_ID_CHILD") {
		return
	}
	c := noticeOperations()
	publish := quotaRefreshFeed(c)

	lost := pressQuotaProbe(t, c, "codex-1")
	other := pressQuotaProbe(t, c, "claude-1")
	if lost.request.id == "" || lost.request.id == other.request.id {
		t.Fatalf("the probes ask under %q and %q, want two IDs", lost.request.id, other.request.id)
	}
	c.applyDashboardIoUpdate(lost)
	publish("older", 5)
	again := requireQuotaProbes(t, c, "codex-1")["codex-1"]
	if again.request.id != lost.request.id {
		t.Fatalf("asked again under %q, want %q", again.request.id, lost.request.id)
	}
	c.applyDashboardIoUpdate(again)
	pressed := pressQuotaProbe(t, c, "codex-1")
	if pressed.request.id == lost.request.id {
		t.Fatalf("a press asks under the earlier %q", pressed.request.id)
	}
}

// waitingQuotaProbe is profileID's probe request that no daemon has accepted
// or refused yet. Asking again replaces it, so its address shows whether a
// daemon was asked again.
func waitingQuotaProbe(t *testing.T, c *dashboardContext, profileID string) *quotaProbeRequest {
	t.Helper()
	request := c.quotaProbes[profileID]
	if request == nil {
		t.Fatalf("the probe of %s no longer waits for a daemon", profileID)
	}
	return request
}

func requireNoQuotaProbeWaiting(t *testing.T, c *dashboardContext, profileID string) {
	t.Helper()
	if request, waiting := c.quotaProbes[profileID]; waiting {
		t.Fatalf("the probe of %s still waits: %+v", profileID, *request)
	}
}

// requireRefreshAnswers waits for the answers to both requests of a Refresh,
// in whichever order they come. No daemon runs under rerunWithoutDaemon, so
// each fails at once. Neither is applied.
func requireRefreshAnswers(t *testing.T, c *dashboardContext) (dashboardIoUpdateQuotaRefreshRequested, dashboardIoUpdateCapacityRefreshRequested) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var quota *dashboardIoUpdateQuotaRefreshRequested
	var capacity *dashboardIoUpdateCapacityRefreshRequested
	for quota == nil || capacity == nil {
		update, ok := c.dashboardIo.Wait(ctx)
		if !ok {
			t.Fatalf("a refresh request was not made: quota %v, capacity %v", quota != nil, capacity != nil)
		}
		if answer, ok := update.(dashboardIoUpdateQuotaRefreshRequested); ok {
			quota = &answer
		}
		if answer, ok := update.(dashboardIoUpdateCapacityRefreshRequested); ok {
			capacity = &answer
		}
	}
	return *quota, *capacity
}

// Quota and capacity are independent requests. A capacity failure, refused
// or unanswered, is reported when it arrives, before the quota answer, and
// the quota refresh still completes with its own cycle.
func TestACapacityRefreshFailureIsReportedApartFromQuota(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_CAPACITY_REFRESH_FAILURE_CHILD") {
		return
	}
	for _, refused := range []bool{false, true} {
		t.Logf("capacity refused: %v", refused)
		c := noticeOperations()
		publish := quotaRefreshFeed(c)

		publish("daemon", 1)
		check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
		quota, capacity := requireRefreshAnswers(t, c)
		reason := capacity.err.Error()
		if refused {
			capacity.err = &client.HttpApiError{Status: http.StatusConflict, Message: "no targets"}
			reason = "no targets"
		}
		c.applyDashboardIoUpdate(capacity)
		failure := "Could not refresh target capacity: " + reason
		requireNotice(t, c.dashboard, failure)
		c.applyDashboardIoUpdate(quota.accepted())
		publish("daemon", 2)
		if c.manualQuotaRefresh != nil {
			t.Fatalf("the quota refresh still waits for %+v", *c.manualQuotaRefresh)
		}
		requireNotice(t, c.dashboard, failure)
	}
}

// The dashboard opens over a daemon that has already finished quota cycles.
// Only a cycle published after a request completes it, not one that was
// published before and not yet drawn.
func TestAQuotaRefreshWaitsForACycleLaterThanThoseAlreadyPublished(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_QUOTA_REFRESH_PUBLISHED_CYCLES_CHILD") {
		return
	}
	const opening = 4
	quotas := async.NewWatchCell(quotaPublication("daemon", opening))
	worker := idleRemoteDashboardWorker()
	worker.Quotas = quotas
	c := openDashboardOver(t, worker, async.NewWatchCell[DaemonPresence](nil))

	for _, published := range []uint64{opening, opening + 2} {
		quotas.SendReplace(quotaPublication("daemon", published))
		check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
		c.applyDashboardIoUpdate(requireQuotaRequest(t, c).accepted())
		c.drainQuotaUpdates()
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		quotas.SendReplace(quotaPublication("daemon", published+1))
		c.drainQuotaUpdates()
		requireNotice(t, c.dashboard, quotaRefreshedNotice)
	}
}

// The runtime feed can fail before the dashboard opens on it. The failure is
// on screen from the first frame rather than once the feed's health changes.
func TestAFeedFailurePublishedBeforeTheDashboardOpensIsShown(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_OPENING_FEED_FAILURE_CHILD") {
		return
	}
	failure := "Could not follow the daemon: connection refused"
	worker := idleRemoteDashboardWorker()
	worker.Health = async.NewWatchCell(daemonfeed.RuntimeFeedHealth{RefreshError: &failure})
	c := openDashboardOver(t, worker, async.NewWatchCell[DaemonPresence](nil))
	requireNotice(t, c.dashboard, failure)
}

func TestStagingWarningSurvivesNoticeRolloverAndFeedRecovery(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_STAGING_WARNING_CHILD") {
		return
	}
	const warning = "Check temporary private data with mj doctor."
	worker := idleRemoteDashboardWorker()
	publication := daemonfeed.NoticePublication{Incarnation: "first", StagingWarning: warning}
	worker.Notices.SendReplace(publication)
	c := openDashboardOver(t, worker, async.NewWatchCell[DaemonPresence](nil))
	requireNotice(t, c.dashboard, warning)
	if c.notices.Dismiss() {
		t.Fatal("dismissed the staging warning")
	}
	progress := c.dashboard.SetNotice("Launching")
	requireNotice(t, c.dashboard, "Launching")
	c.dashboard.ClearNotice(progress)
	requireNotice(t, c.dashboard, warning)
	c.dashboard.SetFailureNotice("Launch failed")
	requireNotice(t, c.dashboard, "Launch failed")
	c.notices.ClearAny()
	requireNotice(t, c.dashboard, warning)

	for id := uint64(1); id <= 32; id++ {
		publication.Notices = append(publication.Notices, wiretypes.RuntimeNotice{ID: id, Text: fmt.Sprintf("Update %d", id)})
	}
	worker.Notices.SendReplace(publication)
	c.drainRuntimeNotices()
	requireNotice(t, c.dashboard, "Update 32")
	c.notices.ClearAny()
	requireNotice(t, c.dashboard, warning)

	failure := "Feed unavailable"
	c.dashboard.SetFeedFailure(&failure)
	requireNotice(t, c.dashboard, failure)
	publication.Incarnation = "second"
	worker.Notices.SendReplace(publication)
	c.drainRuntimeNotices()
	requireNotice(t, c.dashboard, failure)
	c.notices.ClearAny()
	c.dashboard.SetFeedFailure(nil)
	requireNotice(t, c.dashboard, warning)

	publication.StagingWarning = ""
	worker.Notices.SendReplace(publication)
	c.drainRuntimeNotices()
	if got, ok := c.dashboard.Notice(); ok {
		t.Fatalf("notice after staging recovered = %q", got)
	}
}

// A daemon's startup diagnostics were published before any dashboard could
// attach (#2870). A dashboard that attaches later reports them once, and
// again only for a daemon that replaces it, never for a later publication of
// the same daemon.
func TestStartupDiagnosticsReachAColdStartedDashboardOncePerDaemon(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_STARTUP_DIAGNOSTICS_CHILD") {
		return
	}
	const diagnostic = "EC2 host spot record 0123 could not be read: permission denied"
	const earlier = "Published before the dashboard attached"
	worker := idleRemoteDashboardWorker()
	publication := daemonfeed.NoticePublication{
		Incarnation:        "first",
		Notices:            []wiretypes.RuntimeNotice{{ID: 1, Text: earlier}},
		StartupDiagnostics: []wiretypes.StartupDiagnostic{{Text: diagnostic}},
	}
	worker.Notices.SendReplace(publication)
	c := openDashboardOver(t, worker, async.NewWatchCell[DaemonPresence](nil))
	requireNotice(t, c.dashboard, diagnostic)
	logged := func(text string) int {
		count := 0
		for _, record := range c.notices.History() {
			if record.Text == text {
				count++
			}
		}
		return count
	}

	for id := uint64(2); id <= 3; id++ {
		publication.Notices = append(publication.Notices, wiretypes.RuntimeNotice{ID: id, Text: fmt.Sprintf("Update %d", id)})
		worker.Notices.SendReplace(publication)
		c.drainRuntimeNotices()
		requireNotice(t, c.dashboard, fmt.Sprintf("Update %d", id))
	}
	failure := "Feed unavailable"
	c.dashboard.SetFeedFailure(&failure)
	worker.Notices.SendReplace(publication)
	c.drainRuntimeNotices()
	c.dashboard.SetFeedFailure(nil)
	requireNotice(t, c.dashboard, "Update 3")
	if got := logged(diagnostic); got != 1 {
		t.Fatalf("one daemon's startup diagnostic was logged %d times, want 1", got)
	}

	publication = daemonfeed.NoticePublication{Incarnation: "second", StartupDiagnostics: publication.StartupDiagnostics}
	worker.Notices.SendReplace(publication)
	c.drainRuntimeNotices()
	requireNotice(t, c.dashboard, diagnostic)
	if got := logged(diagnostic); got != 2 {
		t.Fatalf("startup diagnostic logged %d times after a replacement daemon, want 2", got)
	}
	if got := logged(earlier); got != 0 {
		t.Fatalf("replayed a notice published before the dashboard attached %d times", got)
	}
}

// idleRemoteDashboardWorker is a remote worker poller whose feeds hold
// nothing and never change unless a test sends to them.
func idleRemoteDashboardWorker() daemonfeed.RemoteDashboardWorkerPoller {
	return daemonfeed.RemoteDashboardWorkerPoller{
		Alerts:              async.NewUnbounded[daemonfeed.AlertBatch](),
		State:               async.NewWatchCell(daemonfeed.RuntimeStateUpdate{}),
		Reviews:             async.NewWatchCell[[]wiretypes.RuntimeReviewView](nil),
		Notices:             async.NewWatchCell(daemonfeed.NoticePublication{}),
		DecisionCards:       async.NewWatchCell[[]core.DecisionCard](nil),
		UIRequests:          async.NewWatchCell[[]wiretypes.UiRequest](nil),
		Quotas:              async.NewWatchCell(daemonfeed.QuotaPublication{}),
		ProfileCapabilities: async.NewWatchCell(core.ProfileCapabilitiesSnapshot{}),
		Config:              async.NewWatchCell(daemonfeed.RuntimeLaunchConfig{Config: core.DefaultConfig()}),
		Health:              async.NewWatchCell(daemonfeed.RuntimeFeedHealth{}),
	}
}

// openDashboardOver opens the default workspace's dashboard on worker, with
// presence as the keep-alive's report.
func openDashboardOver(t *testing.T, worker daemonfeed.RemoteDashboardWorkerPoller, presence *async.WatchCell[DaemonPresence]) *dashboardContext {
	t.Helper()
	loaded := loadedDashboard{
		workspaceID: core.DefaultWorkspaceID,
		controller:  controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()},
	}
	loaded.bootstrap.Projection.Metadata.DefaultWorkspaceExists = true
	c, err := openDashboardContext(loaded, nil, nil, presence, async.NewWatchCell(""), DaemonHooks{
		SpawnRemoteDashboardWorkerPoller: func(string, wiretypes.RuntimeReplica) (daemonfeed.RemoteDashboardWorkerPoller, error) {
			return worker, nil
		},
	})
	check(t, err)
	return c
}

// The keep-alive starts before the dashboard loop and its first refresh
// usually lands first. What that refresh reported wakes the loop's first
// pass: a newer daemon restarts the dashboard into it and a missing one is on
// the bar, while the Attached the keep-alive starts with says nothing. A
// value already acted on is not acted on again by a wake its send may still
// cause, and a later change still wakes the loop.
func TestADaemonPresenceReportedBeforeTheDashboardLoopWakesItOnce(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_OPENING_DAEMON_PRESENCE_CHILD") {
		return
	}
	isClosed := func(changed <-chan struct{}) bool {
		select {
		case <-changed:
			return true
		default:
			return false
		}
	}

	t.Run("upgraded", func(t *testing.T) {
		target := UpgradeTarget{Executable: "/opt/mj/new/mj", Generation: "7"}
		presence := async.NewWatchCell[DaemonPresence](DaemonPresenceAttached{})
		presence.SendReplace(DaemonPresenceUpgraded{Target: target})
		c := openDashboardOver(t, idleRemoteDashboardWorker(), presence)
		reader, changed := c.openDaemonPresence()
		if !isClosed(changed) {
			t.Fatal("an upgraded daemon reported before the loop does not wake it")
		}
		_, restart := c.followDaemonPresence(reader)
		if restart == nil || *restart != target {
			t.Fatalf("restart = %v, want %v", restart, target)
		}
		if c.shutdownRequestedAt == nil {
			t.Fatal("an upgraded daemon reported before the loop did not end the dashboard")
		}
	})

	t.Run("missing then attached", func(t *testing.T) {
		presence := async.NewWatchCell[DaemonPresence](DaemonPresenceAttached{})
		presence.SendReplace(DaemonPresenceMissing{Reason: "connection refused"})
		c := openDashboardOver(t, idleRemoteDashboardWorker(), presence)
		reader, changed := c.openDaemonPresence()
		if !isClosed(changed) {
			t.Fatal("a missing daemon reported before the loop does not wake it")
		}
		_, restart := c.followDaemonPresence(reader)
		if restart != nil {
			t.Fatalf("a missing daemon restarted into %v", *restart)
		}
		requireNotice(t, c.dashboard, daemonUnavailableNotice)
		shown, _ := c.dashboard.ShownNotice()
		// A send between taking the channel and the read that saw it wakes
		// the loop for a value that read already acted on.
		changed, _ = c.followDaemonPresence(reader)
		if again, _ := c.dashboard.ShownNotice(); again != shown {
			t.Fatalf("the missing daemon was reported again (notice %d, was %d)", again, shown)
		}
		presence.SendReplace(DaemonPresenceAttached{})
		if !isClosed(changed) {
			t.Fatal("the daemon coming back did not wake the loop")
		}
		c.followDaemonPresence(reader)
		requireNotice(t, c.dashboard, daemonRunningAgainNotice)
	})

	t.Run("attached", func(t *testing.T) {
		presence := async.NewWatchCell[DaemonPresence](DaemonPresenceAttached{})
		c := openDashboardOver(t, idleRemoteDashboardWorker(), presence)
		reader, changed := c.openDaemonPresence()
		if isClosed(changed) {
			t.Fatal("the Attached the keep-alive starts with woke the loop")
		}
		presence.SendReplace(DaemonPresenceMissing{Reason: "connection refused"})
		if !isClosed(changed) {
			t.Fatal("the daemon going away did not wake the loop")
		}
		c.followDaemonPresence(reader)
		requireNotice(t, c.dashboard, daemonUnavailableNotice)
	})
}

// daemonAnswer is the error ask gets from a daemon that answers every request
// with answer: the daemon's own failure encoding read by the HTTP client, as
// the dashboard receives it.
func daemonAnswer(t *testing.T, answer *server.Response, ask func(api *client.HttpDaemonClient) error) error {
	t.Helper()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answer.Send(w)
	}))
	defer daemon.Close()
	api, err := client.NewHttpDaemonClient(daemon.URL, "refusal-test")
	check(t, err)
	answered := ask(api)
	if answered == nil {
		t.Fatal("the daemon's failure reached the client as a success")
	}
	return answered
}

// The dashboard shows a daemon's refusal of a check as the daemon wrote it,
// without its HTTP status, and puts its "Could not check …" text only in
// front of a check that failed or was not answered.
func TestACheckTheDaemonRefusedIsShownAsTheDaemonWroteIt(t *testing.T) {
	refusal := core.RefusalPreconditionf(
		"Resume repairs the existing environment. Resume with profile %s on target %s, then use Move to change them.",
		"claude", "podman",
	).Final()
	unconfirmed := client.DeliveryUnconfirmedCode
	encoded := func(err error) *server.Response { return server.ErrorResponse(t.Context(), err) }
	launch := tui.DashboardActionResumeSession{SessionID: "session-1", ProfileID: "codex", TargetTemplateID: "ssh"}
	resume := func(api *client.HttpDaemonClient) error {
		_, err := api.ResumeRepositoryPreflight(t.Context(), client.ResumeRepositoryPreflightRequest{SessionID: launch.SessionID, ProfileID: &launch.ProfileID, TargetID: launch.TargetTemplateID})
		return err
	}
	for _, test := range []struct {
		name    string
		answer  *server.Response
		refused string
	}{
		{name: "refused", answer: encoded(refusal), refused: refusal.Error()},
		{name: "refused, with context", answer: encoded(fmt.Errorf("resume preflight: %w", refusal)), refused: refusal.Error()},
		{name: "unusable request", answer: encoded(core.RefusalUnusable("unknown target `ssh`")), refused: "unknown target `ssh`"},
		{name: "refused without words", answer: server.NewApiFailure(http.StatusConflict, "").IntoResponse(), refused: "HTTP 409 Conflict:"},
		{name: "check failed", answer: encoded(errors.New("git ls-remote exited with status 128"))},
		{name: "delivery unconfirmed", answer: server.NewApiFailure(http.StatusConflict, "the daemon could not confirm delivery").WithCode(&unconfirmed).IntoResponse()},
		{name: "daemon handoff", answer: server.ApiFailureHandoff().IntoResponse()},
	} {
		t.Run("resume/"+test.name, func(t *testing.T) {
			answered := daemonAnswer(t, test.answer, resume)
			c := noticeOperations()
			c.dashboard.BeginGo(tui.GoMode{}, true, nil)
			c.applyDashboardIoUpdate(dashboardIoUpdateResumeRepositoryPreflight{
				generation: c.dashboard.SessionPreflightGeneration(), launch: launch, err: answered,
			})
			want := test.refused
			if want == "" {
				want = "Could not check checkpoint repositories: " + answered.Error()
			}
			if notice, _ := c.dashboard.Notice(); notice != want {
				t.Errorf("daemon answer %q: notice %q, want %q", answered.Error(), notice, want)
			}
		})
	}

	suspend := func(api *client.HttpDaemonClient) error {
		_, err := api.SuspendPreflight(t.Context(), "session-1", client.SuspendPreflightRequest{})
		return err
	}
	windows := core.RefusalPreconditionf("Orchestrators with their own placement are not yet supported on Windows targets (#1791)")
	for _, test := range []struct {
		name    string
		answer  *server.Response
		refused string
	}{
		{name: "refused", answer: encoded(windows), refused: windows.Error()},
		{name: "check failed", answer: encoded(errors.New("worker did not answer"))},
	} {
		t.Run("suspend/"+test.name, func(t *testing.T) {
			answered := daemonAnswer(t, test.answer, suspend)
			c := noticeOperations()
			verdicts := core.NewSnapshotMap[string, wiretypes.SessionVerdict]()
			verdicts.Insert("session-1", wiretypes.SessionVerdict{Stop: wiretypes.SessionOfferReady})
			c.dashboard.SetSessionVerdicts(verdicts)
			c.dashboard.FocusSessions()
			c.dashboard.SelectActiveSession("session-1")
			asked, ok := c.dashboard.DispatchCommand(tui.CommandIdSuspendSession).(tui.DashboardActionSuspendPreflight)
			if !ok {
				t.Fatal("Suspend did not ask for its preflight")
			}
			c.applyDashboardIoUpdate(dashboardIoUpdateSuspendPreflight{sessionID: asked.SessionID, requestID: asked.RequestID, err: answered})
			want := test.refused
			if want == "" {
				want = "Could not check workspace for " + c.sessionNoticeName("session-1") + ": " + answered.Error()
			}
			if notice, _ := c.dashboard.Notice(); notice != want {
				t.Errorf("daemon answer %q: notice %q, want %q", answered.Error(), notice, want)
			}
		})
	}

	mounts := func(api *client.HttpDaemonClient) error {
		_, err := api.ValidateSessionMounts(t.Context(), "podman", []core.AdditionalMount{{Source: "/opt/cache"}})
		return err
	}
	for _, test := range []struct {
		name    string
		answer  *server.Response
		refused string
	}{
		{name: "refused", answer: encoded(core.RefusalUnusable("unknown target `podman`")), refused: "unknown target `podman`"},
		{name: "check failed", answer: encoded(errors.New("lost"))},
	} {
		t.Run("attached directories/"+test.name, func(t *testing.T) {
			answered := daemonAnswer(t, test.answer, mounts)
			c := noticeOperations()
			c.dashboard.DispatchCommand(tui.CommandIdNewSessionWizard)
			// The review starts the check; its answer is drawn there.
			for range 8 {
				if _, asked := c.dashboard.TakePrerequisiteCheck(); asked {
					break
				}
				c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
			}
			c.applyDashboardIoUpdate(dashboardIoUpdateSessionMountValidation{
				generation: c.dashboard.SessionPreflightGeneration(), launch: tui.DashboardActionPreflightCreateSession{}, err: answered,
			})
			want := test.refused
			if want == "" {
				want = "Could not check attached directories: " + answered.Error()
			}
			if notice, _ := c.dashboard.Notice(); notice != want {
				t.Errorf("daemon answer %q: notice %q, want %q", answered.Error(), notice, want)
			}
			// Once the notice is gone, the review still names the check.
			shown, _ := c.dashboard.ShownNotice()
			c.dashboard.ClearNotice(shown)
			terminal := newDashboardTerminal(200, 50)
			terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, c.dashboard, nil, nil, false) })
			drawn := strings.Join(terminal.rows(), "\n")
			if !strings.Contains(drawn, want) || strings.Contains(drawn, "Prerequisite check failed") {
				t.Errorf("daemon answer %q: the review does not say only %q:\n%s", answered.Error(), want, drawn)
			}
		})
	}

	origin := func(api *client.HttpDaemonClient) error {
		_, err := api.ReplaceResumeRepositoryOrigin(t.Context(), "session-1", "project", "/work/project")
		return err
	}
	remotes := core.RefusalPreconditionf("Add a network remote first.")
	for _, test := range []struct {
		name   string
		answer *server.Response
		want   string
	}{
		{name: "refused", answer: encoded(remotes), want: remotes.Error()},
		{name: "check failed", answer: encoded(errors.New("git fetch failed")), want: "HTTP 500 Internal Server Error: git fetch failed"},
	} {
		t.Run("replace origin/"+test.name, func(t *testing.T) {
			answered := daemonAnswer(t, test.answer, origin)
			c := noticeOperations()
			pre := startResumeCheck(t, c.dashboard)
			c.dashboard.ShowRepositoryOriginDialog("session-1", "project", "abc", "old", "new", pre.Launch)
			repository := "project"
			c.applyDashboardIoUpdate(dashboardIoUpdateResumeRepositoryPreflight{
				generation: c.dashboard.SessionPreflightGeneration(), launch: launch, submittedRepositoryID: &repository, err: answered,
			})
			terminal := newDashboardTerminal(200, 50)
			terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, c.dashboard, nil, nil, false) })
			drawn := strings.Join(terminal.rows(), "\n")
			if !strings.Contains(drawn, test.want) {
				t.Errorf("daemon answer %q: the dialog does not show %q:\n%s", answered.Error(), test.want, drawn)
			}
			if test.want == remotes.Error() && strings.Contains(drawn, "HTTP 409") {
				t.Errorf("the dialog shows the refusal's HTTP status:\n%s", drawn)
			}
		})
	}
}

func TestDashboardDaemonFailureText(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&client.HttpApiError{Status: 409, Message: "Choose another."}, "Choose another."},
		{&client.HttpApiError{Status: 500, Message: "Offline."}, "HTTP 500 Internal Server Error: Offline."},
	} {
		workspace, _ := actionsPopulatedDashboard().ActiveWorkspaceID()
		for _, test := range []struct {
			update dashboardIoUpdate
			prefix string
		}{
			{dashboardIoUpdateDecisionResponse{err: tc.err}, "Could not answer a decision card: "},
			{dashboardIoUpdateContainerUpgradeQueued{err: tc.err}, "Container upgrade was not accepted: "},
			{dashboardIoUpdateBlockerPromptSent{err: tc.err}, "Could not send cleanup request: "},
			{dashboardIoUpdateActivityRead{err: tc.err}, "Could not save read status for Activity: "},
			{dashboardIoUpdateGoPrepared{launch: tui.DashboardActionGoLaunch{WorkspaceID: workspace}, err: tc.err}, ""},
			{dashboardIoUpdateRepositoryRemotesRepaired{err: tc.err, retry: tui.DashboardActionPreflightCreateSession{}}, ""},
		} {
			c := noticeOperations()
			c.applyDashboardIoUpdate(test.update)
			if test.prefix != "" {
				if got, _ := c.dashboard.Notice(); got != test.prefix+tc.want {
					t.Errorf("%T: %q, want %q", test.update, got, test.prefix+tc.want)
				}
				continue
			}
			terminal := newDashboardTerminal(200, 50)
			terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, c.dashboard, nil, nil, false) })
			drawn := strings.Join(terminal.rows(), "\n")
			if !strings.Contains(drawn, tc.want) || strings.Contains(drawn, "HTTP 409") {
				t.Errorf("%T want %q:\n%s", test.update, tc.want, drawn)
			}
		}
	}
}

// A create, an archive restore, a checkpoint archive size read and the
// prerequisite check after first-run setup that the daemon refuses show the
// refusal as the daemon wrote it, without the HTTP status.
func TestARefusedBackgroundRequestShowsTheRefusalAsWritten(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_REFUSED_BACKGROUND_TEXT") {
		return
	}
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	// ConnectOrStart checks the recorded daemon against a current store.
	existing := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &existing))
	const refusal = "Choose another target."
	requests := make(chan string, 16)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		// First-run setup is due and succeeds, so its prerequisite check runs.
		body := `{"error":"` + refusal + `"}`
		switch r.URL.Path {
		case "/api/v1/setup/first-run/due":
			body = `true`
		case "/api/v1/setup/first-run":
			body = `{"agents":[],"repository":null}`
		default:
			w.WriteHeader(http.StatusConflict)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(api.Close)
	serveMetadataControl(t, api.Listener)

	launchFailed := func(update dashboardIoUpdate) bool {
		created, _ := update.(dashboardIoUpdateCreateSession)
		failed, ok := created.update.(dashboardCreateSessionUpdateFailed)
		return ok && failed.message == refusal
	}
	for _, test := range []struct {
		name     string
		spawn    func(c *dashboardContext)
		requests []string
		// final says whether update is the last one the case waits for;
		// shown whether that update shows the refusal as written.
		final func(update dashboardIoUpdate) bool
		shown func(update dashboardIoUpdate) bool
	}{
		{"create", func(c *dashboardContext) {
			// A project directory skips the remote preflight, so the
			// refusal is the create's own.
			directory := "/work/project"
			create := tui.DashboardActionCreateSession{WorkspaceID: "w", ProfileID: "codex", BundleID: "hel", TargetTemplateID: "podman", ProjectDirectory: &directory}
			spawnDashboardCreateSession(create, nil, 0, c.dashboardIoTx, c.lifecycleUpdatesTx, c.criticalOperations)
		}, []string{"POST /api/v1/sessions/create"}, nil, launchFailed},
		{"restore", func(c *dashboardContext) {
			restore := tui.DashboardActionRestoreArchivedSession{WikiID: "wiki-1", ProfileID: "codex", TargetTemplateID: "podman"}
			spawnDashboardRestoreSession(archiveRestoreRequest(restore), restore, c.dashboardIoTx, c.lifecycleUpdatesTx, c.criticalOperations)
		}, []string{"POST /api/v1/wiki/sessions/wiki-1/restore"}, nil, launchFailed},
		{"archive sizes", func(c *dashboardContext) {
			spawnCheckpointArchiveSizeRefresh(1, map[string]string{"session-1": "/archives/session-1"}, c.dashboardIoTx)
		}, []string{"POST /api/v1/archives/sizes"}, nil, func(update dashboardIoUpdate) bool {
			read, _ := update.(dashboardIoUpdateCheckpointArchiveSizes)
			failure := read.sizes["session-1"].Err
			return failure != nil && *failure == refusal
		}},
		{"first-run check", func(c *dashboardContext) { spawnFirstRunSetup(c.dashboardIoTx, c.criticalOperations) },
			[]string{"GET /api/v1/setup/first-run/due", "POST /api/v1/setup/first-run", "POST /api/v1/setup/doctor"},
			// Setup reports its start and its saved configuration first.
			func(update dashboardIoUpdate) bool {
				_, checked := update.(dashboardIoUpdateFirstRunChecked)
				return checked
			},
			func(update dashboardIoUpdate) bool {
				checked, _ := update.(dashboardIoUpdateFirstRunChecked)
				return checked.err == nil && slices.Equal(checked.problems, []string{"Could not check prerequisites: " + refusal + ". Run `mj doctor` to check them."})
			}},
	} {
		c := noticeOperations()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		test.spawn(c)
		update := nextUpdate(ctx, t, c)
		for test.final != nil && !test.final(update) {
			update = nextUpdate(ctx, t, c)
		}
		cancel()
		var received []string
		for drained := false; !drained; {
			select {
			case request := <-requests:
				received = append(received, request)
			default:
				drained = true
			}
		}
		if !slices.Equal(received, test.requests) {
			t.Errorf("%s: the daemon received %q, want %q", test.name, received, test.requests)
		}
		if !test.shown(update) {
			t.Errorf("%s: update %#v, want the refusal as written", test.name, update)
		}
	}
}
