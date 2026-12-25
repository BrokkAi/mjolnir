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
	"net/http"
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
		dashboard:           actionsPopulatedDashboard(),
		dashboardIoTx:       updates,
		dashboardIo:         daemonfeed.NewFeed(daemonfeed.NewUnboundedSource(updates)),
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
		d.DispatchCommand(tui.CommandIdContainerSettings)
		action := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if save, ok := action.(tui.DashboardActionSaveContainerSettings); !ok || save.SaveID != 1 {
			t.Fatalf("the editor saved %#v", action)
		}
	}
	originDialog := func(d *tui.DashboardState) {
		d.ShowRepositoryOriginDialog("session-1", "project", "abc", "old", "new", launch)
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
			want: "Container settings saved for session-; applies when it is next recreated.", closes: true,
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
			name: "clipboard, pasted", action: tui.DashboardActionPasteFromClipboard{},
			answer: func(update dashboardIoUpdate) dashboardIoUpdate {
				answer := update.(dashboardIoUpdateClipboardText)
				answer.text, answer.err = "text", nil
				return answer
			},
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

// accepted is answer as the daemon gives it when it accepts both requests.
func (answer dashboardIoUpdateRefreshRequested) accepted() dashboardIoUpdateRefreshRequested {
	answer.quota, answer.capacity, answer.answered = nil, nil, true
	return answer
}

// refused is answer as a daemon gives it when it refuses the quota request.
func (answer dashboardIoUpdateRefreshRequested) refused() dashboardIoUpdateRefreshRequested {
	answer.quota = &client.HttpApiError{Status: http.StatusInternalServerError, Message: "quota service is not running"}
	answer.capacity, answer.answered = nil, true
	return answer
}

// requireQuotaRequest waits for the answer to a refresh request, which shows
// that it was made. No daemon runs under rerunWithoutDaemon, so both requests
// fail at once, unanswered: capacity is asked though quota went unanswered.
// The failure is returned and not applied.
func requireQuotaRequest(t *testing.T, c *dashboardContext) dashboardIoUpdateRefreshRequested {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		update, ok := c.dashboardIo.Wait(ctx)
		if !ok {
			t.Fatal("the daemon was not asked for quota")
		}
		if answer, refresh := update.(dashboardIoUpdateRefreshRequested); refresh {
			if answer.answered || answer.quota == nil || answer.capacity == nil {
				t.Fatalf("a refresh request was answered without a daemon: %+v", answer)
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
		c.applyDashboardIoUpdate(requireQuotaRequest(t, c).accepted())
		publish("first", asked)
		requireNotice(t, c.dashboard, quotaRefreshNotice)

		publish("second", replacementCount)
		c.applyDashboardIoUpdate(requireQuotaRequest(t, c).accepted())
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("second", replacementCount)
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("second", replacementCount+1)
		requireNotice(t, c.dashboard, quotaRefreshedNotice)
		if c.refresh != nil {
			t.Fatalf("the refresh still waits for %+v", *c.refresh)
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
	press := func() dashboardIoUpdateRefreshRequested {
		t.Helper()
		check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
		return requireQuotaRequest(t, c)
	}

	// The daemon is replaced before it answers, and its answer comes late.
	publish("first", 1)
	replaced := press()
	publish("second", 1)
	current := requireQuotaRequest(t, c)
	c.applyDashboardIoUpdate(replaced.accepted())
	publish("second", 2)
	requireNotice(t, c.dashboard, quotaRefreshNotice)
	c.applyDashboardIoUpdate(replaced)
	requireNotice(t, c.dashboard, quotaRefreshNotice)
	// The later cycle has ended already, so the answer completes the refresh.
	c.applyDashboardIoUpdate(current.accepted())
	requireNotice(t, c.dashboard, quotaRefreshedNotice)
	c.applyDashboardIoUpdate(replaced)
	requireNotice(t, c.dashboard, quotaRefreshedNotice)

	// A second press replaces the first, also at the same count. A cycle that
	// ends before the answer does not hide the refusal.
	replaced, current = press(), press()
	c.applyDashboardIoUpdate(replaced)
	publish("second", 3)
	requireNotice(t, c.dashboard, quotaRefreshNotice)
	refusal := current.refused()
	c.applyDashboardIoUpdate(refusal)
	failure := "Could not refresh quota: " + refusal.quota.Error()
	requireNotice(t, c.dashboard, failure)
	publish("second", 4)
	requireNotice(t, c.dashboard, failure)
}

// A refresh request no daemon answered was sent while the daemon was going
// away. Its failure shows, but the refresh is not over: the daemon that takes
// over is asked again, and the refresh completes with its cycle. That holds
// whichever request went unanswered, and though the asked daemon publishes a
// later cycle after the failure.
func TestARefreshNoDaemonAnsweredIsSentToTheReplacement(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_REFRESH_UNANSWERED_REPLACEMENT_CHILD") {
		return
	}
	lostCapacity := func(answer dashboardIoUpdateRefreshRequested) dashboardIoUpdateRefreshRequested {
		answer.capacity, answer.quota, answer.answered = answer.quota, nil, false
		return answer
	}
	for _, test := range []struct {
		name    string
		answer  func(dashboardIoUpdateRefreshRequested) dashboardIoUpdateRefreshRequested
		failure func(dashboardIoUpdateRefreshRequested) string
	}{
		{"both", func(a dashboardIoUpdateRefreshRequested) dashboardIoUpdateRefreshRequested { return a },
			func(a dashboardIoUpdateRefreshRequested) string { return "Could not refresh quota: " + a.quota.Error() }},
		{"quota, capacity accepted", func(a dashboardIoUpdateRefreshRequested) dashboardIoUpdateRefreshRequested {
			a.capacity = nil
			return a
		},
			func(a dashboardIoUpdateRefreshRequested) string { return "Could not refresh quota: " + a.quota.Error() }},
		{"capacity", lostCapacity,
			func(a dashboardIoUpdateRefreshRequested) string {
				return "Could not refresh target capacity: " + a.capacity.Error()
			}},
		{"capacity after a quota refusal", func(a dashboardIoUpdateRefreshRequested) dashboardIoUpdateRefreshRequested {
			a = lostCapacity(a)
			a.quota = a.refused().quota
			return a
		},
			func(a dashboardIoUpdateRefreshRequested) string {
				return "Could not refresh target capacity: " + a.capacity.Error()
			}},
	} {
		t.Logf("unanswered: %s", test.name)
		c := noticeOperations()
		publish := quotaRefreshFeed(c)

		publish("first", 1)
		check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
		lost := test.answer(requireQuotaRequest(t, c))
		c.applyDashboardIoUpdate(lost)
		failure := test.failure(lost)
		requireNotice(t, c.dashboard, failure)
		publish("first", 2)
		requireNotice(t, c.dashboard, failure)

		publish("second", 0)
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		c.applyDashboardIoUpdate(requireQuotaRequest(t, c).accepted())
		requireNotice(t, c.dashboard, quotaRefreshNotice)
		publish("second", 1)
		requireNotice(t, c.dashboard, quotaRefreshedNotice)
		if c.refresh != nil {
			t.Fatalf("the refresh still waits for %+v", *c.refresh)
		}
	}
}

// The replacement can publish before the failure is taken: the failure then
// asks it at once, rather than waiting for a later publication that may never
// come.
func TestARefreshNoDaemonAnsweredAsksAReplacementAlreadyPublished(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_REFRESH_UNANSWERED_PUBLISHED_CHILD") {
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
	requireNotice(t, c.dashboard, quotaRefreshNotice)
	c.applyDashboardIoUpdate(requireQuotaRequest(t, c).accepted())
	c.drainQuotaUpdates()
	requireNotice(t, c.dashboard, quotaRefreshNotice)
	quotas.SendReplace(quotaPublication("second", 1))
	c.drainQuotaUpdates()
	requireNotice(t, c.dashboard, quotaRefreshedNotice)
}

// A daemon that answered with a refusal has decided. A quota refusal ends the
// refresh, and no later daemon is asked. A capacity refusal is reported and
// the quota refresh goes on, but its completion does not cover the refusal.
func TestARefusedRefreshIsNotSentAgain(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_REFRESH_REFUSED_CHILD") {
		return
	}
	c := noticeOperations()
	publish := quotaRefreshFeed(c)

	publish("first", 1)
	check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
	refusal := requireQuotaRequest(t, c).refused()
	c.applyDashboardIoUpdate(refusal)
	failure := "Could not refresh quota: " + refusal.quota.Error()
	requireNotice(t, c.dashboard, failure)
	publish("second", 0)
	if c.refresh != nil {
		t.Fatalf("a refused refresh waits for %+v", *c.refresh)
	}
	requireNotice(t, c.dashboard, failure)

	check(t, applyDashboardAction(t.Context(), c, tui.DashboardActionRefreshAll{}))
	capacityRefused := requireQuotaRequest(t, c).accepted()
	capacityRefused.capacity = &client.HttpApiError{Status: http.StatusConflict, Message: "no targets"}
	c.applyDashboardIoUpdate(capacityRefused)
	failure = "Could not refresh target capacity: " + capacityRefused.capacity.Error()
	requireNotice(t, c.dashboard, failure)
	publish("second", 1)
	if c.refresh != nil {
		t.Fatalf("the refresh still waits for %+v", *c.refresh)
	}
	requireNotice(t, c.dashboard, failure)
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
