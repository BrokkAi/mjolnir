// Port of the tests in mj-cli/src/dashboard/drains.rs.

package cli

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// drainsTestNotice is the dashboard's notice, nil when none (Rust's
// `Option<String>`).
func drainsTestNotice(dashboard *tui.DashboardState) *string {
	notice, ok := dashboard.Notice()
	if !ok {
		return nil
	}
	return &notice
}

func drainsTestEqualNotice(t *testing.T, got, want *string) {
	t.Helper()
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Fatalf("notice %v, want %v", drainsTestDescribe(got), drainsTestDescribe(want))
	}
}

func drainsTestDescribe(value *string) string {
	if value == nil {
		return "None"
	}
	return "Some(" + *value + ")"
}

// Hard-won: #1388: unrelated runtime updates repeatedly restored retained lifecycle warnings.
func TestLifecycleNoticesAreReportedOncePerObservedTransition(t *testing.T) {
	dashboard := tui.NewDashboardState(core.DefaultConfig(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	notices := chat.NewNotices()
	dashboard.ShareNotices(notices)
	operations := map[string]remoteLifecycleObservation{}
	lifecycle := wiretypes.RuntimeLifecycleView{
		OperationID:           "first",
		MoveOperationID:       nil,
		Cancellable:           true,
		SessionID:             "session",
		Kind:                  wiretypes.RuntimeLifecycleKindCreate,
		StartedAtEpochSeconds: 1,
		ActiveStages:          nil,
		ResumeDestination:     nil,
		Notice:                pointer("Clone cache preparation failed"),
	}
	observeRemoteLifecycle(operations, dashboard, &lifecycle)
	drainsTestEqualNotice(t, drainsTestNotice(dashboard), lifecycle.Notice)
	dashboard.SetNotice("A later background notice")
	for range 20 {
		observeRemoteLifecycle(operations, dashboard, &lifecycle)
	}
	drainsTestEqualNotice(t, drainsTestNotice(dashboard), pointer("A later background notice"))
	dashboard.ClearNotice()
	observeRemoteLifecycle(operations, dashboard, &lifecycle)
	if drainsTestNotice(dashboard) != nil {
		t.Fatal("dismissed warnings must stay dismissed")
	}
	if history := notices.History(); len(history) != 2 {
		t.Fatalf("notice history %v, want 2 entries", history)
	}

	lifecycle.Notice = pointer("Clone-cache cleanup was skipped")
	observeRemoteLifecycle(operations, dashboard, &lifecycle)
	drainsTestEqualNotice(t, drainsTestNotice(dashboard), lifecycle.Notice)
	dashboard.ClearNotice()
	lifecycle.OperationID = "second"
	if !observeRemoteLifecycle(operations, dashboard, &lifecycle) {
		t.Fatal("a new operation must supersede the observed one")
	}
	drainsTestEqualNotice(t, drainsTestNotice(dashboard), lifecycle.Notice)
	dashboard.ClearNotice()
	lifecycle.Notice = nil
	observeRemoteLifecycle(operations, dashboard, &lifecycle)
	lifecycle.Notice = pointer("Clone cache preparation failed")
	observeRemoteLifecycle(operations, dashboard, &lifecycle)
	drainsTestEqualNotice(t, drainsTestNotice(dashboard), lifecycle.Notice)
}

func TestACreatedWorkspaceOpensWithTheFeedFrameThatAddsIt(t *testing.T) {
	names := func(ids ...string) map[string]string {
		result := map[string]string{}
		for _, id := range ids {
			result[id] = id
		}
		return result
	}
	pending := pointer("created")
	if got := nextWorkspace(pointer("work"), &pending, names("home", "work")); got == nil || *got != "work" {
		t.Fatalf("a frame from before the create keeps the current tab: %v", drainsTestDescribe(got))
	}
	if pending == nil || *pending != "created" {
		t.Fatalf("pending %v, want Some(created)", drainsTestDescribe(pending))
	}
	if got := nextWorkspace(pointer("work"), &pending, names("created", "work")); got == nil || *got != "created" {
		t.Fatalf("next %v, want Some(created)", drainsTestDescribe(got))
	}
	if pending != nil {
		t.Fatalf("pending %v, want None", drainsTestDescribe(pending))
	}
	if got := nextWorkspace(pointer("gone"), &pending, names("home", "work")); got == nil || *got != "home" {
		t.Fatalf("a deleted active tab falls back to the first workspace: %v", drainsTestDescribe(got))
	}
}

func TestDelayedLifecycleCallbackCannotRemoveANewerOperation(t *testing.T) {
	old := new(atomic.Bool)
	current := new(atomic.Bool)
	operations := map[string]*activeLifecycleOperation{
		"session": {
			retirement:  nil,
			cancelled:   current,
			kind:        tui.SessionOperationKindResuming,
			retryLaunch: nil,
			noticeName:  "session",
		},
	}
	update := dashboardLifecycleUpdate{
		sessionID: "session",
		operation: old,
		success:   daemonfeed.LifecycleSuccessClosed{},
	}
	if completion := takeLifecycleCompletion(operations, &update); !completion.superseded {
		t.Fatal("an old callback must be superseded")
	}
	if operations["session"].cancelled != current {
		t.Fatal("the newer operation must be kept")
	}
	update.operation = current
	if completion := takeLifecycleCompletion(operations, &update); completion.superseded || completion.operation == nil {
		t.Fatal("the current callback must take its operation")
	}
	if len(operations) != 0 {
		t.Fatalf("operations %v, want none", operations)
	}
}

func TestRegisteredCreatePreservesDrainedRuntimeNoticeForItsSession(t *testing.T) {
	for _, tc := range []struct {
		name, noticeSession string
		wantExplanation     bool
	}{
		{"same session", "created", true},
		{"different session", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := core.NewStateState()
			config := core.DefaultConfig()
			dashboard := tui.NewDashboardState(config, state, map[string]wiretypes.ProfileQuota{})
			watch := async.NewWatchCell([]wiretypes.RuntimeNotice{})
			feed := daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch))
			c := dashboardContext{
				dashboard:      dashboard,
				controller:     controller.Controller{Config: config, State: state},
				runtimeNotices: feed,
			}
			explanation := "Profile unavailable; selected another profile"
			watch.SendReplace([]wiretypes.RuntimeNotice{{ID: 1, SessionID: tc.noticeSession, Text: explanation}})
			c.drainRuntimeNotices()
			if got := drainsTestNotice(dashboard); got == nil || !strings.Contains(*got, explanation) {
				t.Fatalf("drained notice %v does not contain explanation", drainsTestDescribe(got))
			}
			retry := tui.DashboardActionCreateSession{ProviderOfProfile: "source-profile"}
			c.applyCreateSessionUpdate(dashboardCreateSessionUpdateRegistered{registered: &registeredDashboardSession{
				retryLaunch: retry,
				session:     lifecycleSession("created", "workspace", core.SessionStateProvisioning),
				cancelled:   new(atomic.Bool),
			}})
			got := drainsTestNotice(dashboard)
			if got == nil || !strings.Contains(*got, "Launching") || strings.Contains(*got, "Choosing a profile from") || strings.Contains(*got, explanation) != tc.wantExplanation {
				t.Fatalf("registered notice %v, want Launching without pre-registration copy suffix and explanation=%t", drainsTestDescribe(got), tc.wantExplanation)
			}
			if tc.wantExplanation && !strings.HasPrefix(*got, explanation) {
				t.Fatalf("registered notice %q should lead with explanation", *got)
			}
			c.applyLifecycleReloaded(&lifecycleReloaded{reload: lifecycleReload{update: dashboardLifecycleUpdate{
				sessionID: "created", success: daemonfeed.LifecycleSuccessCreated{},
			}}})
			got = drainsTestNotice(dashboard)
			if got == nil || !strings.Contains(*got, "is ready") || strings.Contains(*got, explanation) != tc.wantExplanation {
				t.Fatalf("ready notice %v, want explanation=%t", drainsTestDescribe(got), tc.wantExplanation)
			}
			if tc.wantExplanation && !strings.HasPrefix(*got, explanation) {
				t.Fatalf("ready notice %q should lead with explanation", *got)
			}
		})
	}
}

func TestDashboardCreateRequestRemembersOnlyOrdinaryLaunches(t *testing.T) {
	for _, source := range []string{"", "source"} {
		action := tui.DashboardActionCreateSession{ProviderOfProfile: source, OracleChoice: &core.SubagentChoice{Model: "oracle-model"}}
		req := dashboardCreateRequest(action)
		if req.RememberLaunchChoices != (source == "") {
			t.Fatalf("source %q: remember=%t", source, req.RememberLaunchChoices)
		}
		if source != "" && (req.ProviderOfProfile == nil || *req.ProviderOfProfile != source) {
			t.Fatalf("source: %+v", req.ProviderOfProfile)
		}
		if req.OracleChoice == nil || req.OracleChoice.Model != "oracle-model" {
			t.Fatalf("oracle choice: %+v", req.OracleChoice)
		}
	}
}

func TestWorkspaceDeleteConfirmedThenRefreshFails(t *testing.T) {
	for _, refreshErr := range []error{errors.New("offline"), context.DeadlineExceeded} {
		t.Run(refreshErr.Error(), func(t *testing.T) {
			state := core.NewStateState()
			state.Sessions.Insert("session", core.SessionRecord{ID: "session", WorkspaceID: "deleted"})
			dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
			load := dashboard.BeginWorkspaceManager().(tui.DashboardActionLoadWorkspaceManagement)
			entries := []tui.WorkspaceManagementEntry{{Workspace: core.WorkspaceRecord{ID: "deleted", Name: "ZDeleteSentinel"}}, {Workspace: core.WorkspaceRecord{ID: "kept", Name: "Kept"}}}
			dashboard.FinishWorkspaceManagement(load.Generation, entries, nil, false)
			terminal := newDashboardTerminal(140, 40)
			render := func() string {
				terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, dashboard, nil, nil, false) })
				return terminal.content()
			}
			if !strings.Contains(render(), "ZDeleteSentinel") {
				t.Fatal("workspace missing before deletion")
			}
			pending := "deleted"
			c := dashboardContext{dashboard: dashboard, controller: controller.Controller{State: state}, chats: map[string]*chat.ActiveChat{"session": actionsOpenChat("session")}, pendingWorkspaceSelection: &pending}
			c.chats["session"].SetDraft("unsent text")
			c.composerDrafts.capture("session", "unsent text", "")
			c.workspaceDeleteConfirmed(load.Generation, "deleted", false)
			if notice := drainsTestNotice(dashboard); notice == nil || *notice != "Workspace deleted." {
				t.Fatalf("delete notice = %v", drainsTestDescribe(notice))
			}
			if _, ok := c.chats["session"]; ok {
				t.Fatal("composer remained open")
			}
			if draft := c.composerDrafts.open("session", ""); draft.Text != "" {
				t.Fatalf("reopened draft = %q", draft.Text)
			}
			if _, _, ok := c.composerDrafts.start("session", true); ok {
				t.Fatal("discarded text would be saved on a later switch")
			}
			if c.pendingWorkspaceSelection != nil {
				t.Fatal("deleted workspace selection remains pending")
			}
			c.applyDashboardIoUpdate(dashboardIoUpdateWorkspaceRefreshAfterDelete{generation: load.Generation, revision: dashboard.WorkspaceManagementRevision(), err: refreshErr})
			if strings.Contains(render(), "ZDeleteSentinel") {
				t.Fatal("deleted workspace remained in the manager")
			}
			if notice := drainsTestNotice(dashboard); notice == nil || *notice != "The workspace was deleted, but the list could not be refreshed." {
				t.Fatalf("notice = %v", drainsTestDescribe(notice))
			}
		})
	}
}

func TestWorkspaceDeleteTimeoutIsUnconfirmed(t *testing.T) {
	dashboard := populatedDashboard()
	c := dashboardContext{dashboard: dashboard}
	c.applyDashboardIoUpdate(dashboardIoUpdateWorkspaceManagement{err: errors.New("the daemon did not acknowledge the save within 30 seconds; it may still complete")})
	if notice := drainsTestNotice(dashboard); notice == nil || !strings.Contains(*notice, "did not acknowledge") || strings.Contains(*notice, "Workspace deleted") {
		t.Fatalf("notice = %v", drainsTestDescribe(notice))
	}
}

func TestWorkspaceDeleteLateAcknowledgementDiscardsComposers(t *testing.T) {
	for _, workspaceID := range []string{core.DefaultWorkspaceID, "ordinary"} {
		t.Run(workspaceID, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state := core.NewStateState()
				state.Sessions.Insert("session", core.SessionRecord{ID: "session", WorkspaceID: workspaceID})
				dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
				load := dashboard.BeginWorkspaceManager().(tui.DashboardActionLoadWorkspaceManagement)
				entries := []tui.WorkspaceManagementEntry{{Workspace: core.WorkspaceRecord{ID: workspaceID, Name: "ZDeleteSentinel"}}, {Workspace: core.WorkspaceRecord{ID: "kept", Name: "Kept"}}}
				dashboard.FinishWorkspaceManagement(load.Generation, entries, nil, false)
				terminal := newDashboardTerminal(140, 40)
				render := func() string {
					terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, dashboard, nil, nil, false) })
					return terminal.content()
				}
				pending := workspaceID
				c := dashboardContext{dashboard: dashboard, controller: controller.Controller{State: state}, chats: map[string]*chat.ActiveChat{}, pendingWorkspaceSelection: &pending}
				dashboard.SetStandbyMoveOrigin("session", nil)
				dashboard.SeedStandbyPrompt("session", "unsent")
				c.composerDrafts.capture("session", "unsent", "")
				tracker, _ := client.NewCriticalOperationTracker()
				updates := async.NewUnbounded[dashboardIoUpdate]()
				release := make(chan struct{})
				task := spawnWorkspaceDelete(load.Generation, workspaceID, updates, tracker, time.Second, func(ctx context.Context) error {
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				first, ok, _ := updates.TryRecv()
				timeout, correct := first.(dashboardIoUpdateWorkspaceManagement)
				if !ok || !correct || timeout.err == nil || !strings.Contains(timeout.err.Error(), "did not acknowledge") {
					t.Fatalf("timeout = %#v", first)
				}
				c.applyDashboardIoUpdate(timeout)
				if blockers := tracker.Blockers(); len(blockers) != 0 {
					t.Fatalf("quit still blocked: %v", blockers)
				}
				if !strings.Contains(render(), "ZDeleteSentinel") {
					t.Fatal("unconfirmed delete removed workspace")
				}
				close(release)
				synctest.Wait()
				second, ok, _ := updates.TryRecv()
				confirmed, correct := second.(dashboardIoUpdateWorkspaceManagement)
				if !ok || !correct || !confirmed.late || confirmed.err != nil || confirmed.result.deletedWorkspaceID == nil {
					t.Fatalf("late result = %#v", second)
				}
				c.workspaceDeleteConfirmed(confirmed.generation, *confirmed.result.deletedWorkspaceID, confirmed.late)
				if strings.Contains(render(), "ZDeleteSentinel") {
					t.Fatal("workspace remains after confirmed deletion")
				}
				if _, ok := dashboard.StandbyPromptDraft("session"); ok {
					t.Fatal("standby composer remained open")
				}
				if draft := c.composerDrafts.open("session", "old inherited text"); draft.Text != "" {
					t.Fatalf("discarded draft reopened: %q", draft.Text)
				}
				if _, _, ok := c.composerDrafts.start("session", true); ok {
					t.Fatal("discarded draft would save on a later switch")
				}
				if c.pendingWorkspaceSelection != nil {
					t.Fatal("pending selection remains")
				}
				if notice := drainsTestNotice(dashboard); notice == nil || *notice != "Workspace deleted." {
					t.Fatalf("notice = %v", drainsTestDescribe(notice))
				}
				if err := task.join(context.Background()); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestWorkspaceDeleteLateRefusalPostsNotice(t *testing.T) {
	dashboard := populatedDashboard()
	load := dashboard.BeginWorkspaceManager().(tui.DashboardActionLoadWorkspaceManagement)
	dashboard.FinishWorkspaceManagement(load.Generation, []tui.WorkspaceManagementEntry{}, nil, false)
	c := dashboardContext{dashboard: dashboard}
	c.applyDashboardIoUpdate(dashboardIoUpdateWorkspaceManagement{generation: load.Generation, err: core.RefusalPrecondition("open session Example"), late: true})
	if notice := drainsTestNotice(dashboard); notice == nil || !strings.Contains(*notice, "open session Example") {
		t.Fatalf("late refusal notice = %v", drainsTestDescribe(notice))
	}
}
