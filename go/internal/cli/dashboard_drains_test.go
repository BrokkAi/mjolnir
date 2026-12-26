// Port of the tests in mj-cli/src/dashboard/drains.rs.

package cli

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
	emptyBar(dashboard)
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
	emptyBar(dashboard)
	lifecycle.OperationID = "second"
	if !observeRemoteLifecycle(operations, dashboard, &lifecycle) {
		t.Fatal("a new operation must supersede the observed one")
	}
	drainsTestEqualNotice(t, drainsTestNotice(dashboard), lifecycle.Notice)
	emptyBar(dashboard)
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
			watch := async.NewWatchCell(daemonfeed.NoticePublication{})
			feed := daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch))
			c := dashboardContext{
				dashboard:      dashboard,
				controller:     controller.Controller{Config: config, State: state},
				runtimeNotices: feed,
			}
			explanation := "Profile unavailable; selected another profile"
			watch.SendReplace(daemonfeed.NoticePublication{Notices: []wiretypes.RuntimeNotice{{ID: 1, SessionID: tc.noticeSession, Text: explanation}}})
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
			// What creation changed stands alone: joined with the status, it
			// overflows an 80-column footer and is cut for the history hint.
			got := drainsTestNotice(dashboard)
			if tc.wantExplanation {
				if got == nil || *got != explanation {
					t.Fatalf("registered notice %v, want the explanation alone", drainsTestDescribe(got))
				}
			} else if got == nil || !strings.Contains(*got, "Launching") || strings.Contains(*got, "Choosing a profile from") || strings.Contains(*got, explanation) {
				t.Fatalf("registered notice %v, want Launching without pre-registration copy suffix or explanation", drainsTestDescribe(got))
			}
			c.applyLifecycleReloaded(&lifecycleReloaded{reload: lifecycleReload{update: dashboardLifecycleUpdate{
				sessionID: "created", success: daemonfeed.LifecycleSuccessCreated{},
			}}})
			got = drainsTestNotice(dashboard)
			if tc.wantExplanation {
				if got == nil || *got != explanation {
					t.Fatalf("ready notice %v, want the explanation alone", drainsTestDescribe(got))
				}
			} else if got == nil || !strings.Contains(*got, "is ready") || strings.Contains(*got, explanation) {
				t.Fatalf("ready notice %v, want is ready without explanation", drainsTestDescribe(got))
			}
		})
	}
}

// Every daemon numbers its notices from one. A dashboard that outlives a
// daemon replacement reports the replacement's notices whatever their ids,
// and takes none of them for a notice it already showed.
func TestDashboardReportsNoticesFromAReplacementDaemon(t *testing.T) {
	old := []wiretypes.RuntimeNotice{
		{ID: 1, SessionID: "created", Text: "first daemon notice 1"},
		{ID: 2, SessionID: "created", Text: "first daemon notice 2"},
		{ID: 3, SessionID: "created", Text: "first daemon notice 3"},
	}
	worker := idleRemoteDashboardWorker()
	notices := async.NewWatchCell(daemonfeed.NoticePublication{Incarnation: "first", Notices: old})
	worker.Notices = notices
	c := openDashboardOver(t, worker, async.NewWatchCell[DaemonPresence](nil))
	if _, shown := c.reportedSessionNotice("created"); !shown {
		t.Fatal("the notices present at attach do not count as reported")
	}

	replacement := []wiretypes.RuntimeNotice{{ID: 1, SessionID: "created", Text: "second daemon notice 1"}}
	notices.SendReplace(daemonfeed.NoticePublication{Incarnation: "second", Notices: replacement})
	if text, shown := c.reportedSessionNotice("created"); shown {
		t.Fatalf("the replacement's undrained notice counts as reported: %q", text)
	}
	c.drainRuntimeNotices()
	if got := drainsTestNotice(c.dashboard); got == nil || !strings.Contains(*got, "second daemon notice 1") {
		t.Fatalf("notice %v, want the replacement daemon's first notice", drainsTestDescribe(got))
	}
	if text, shown := c.reportedSessionNotice("created"); !shown || !strings.Contains(text, "second daemon notice 1") {
		t.Fatalf("reported session notice %q (%t), want the replacement daemon's", text, shown)
	}

	c.dashboard.SetNotice("unrelated")
	notices.SendReplace(daemonfeed.NoticePublication{Incarnation: "second", Notices: replacement})
	c.drainRuntimeNotices()
	drainsTestEqualNotice(t, drainsTestNotice(c.dashboard), new("unrelated"))
	notices.SendReplace(daemonfeed.NoticePublication{Incarnation: "second", Notices: append(replacement,
		wiretypes.RuntimeNotice{ID: 2, SessionID: "created", Text: "second daemon notice 2"})})
	c.drainRuntimeNotices()
	if got := drainsTestNotice(c.dashboard); got == nil || !strings.Contains(*got, "second daemon notice 2") {
		t.Fatalf("notice %v, want the replacement daemon's second notice", drainsTestDescribe(got))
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
			watch := async.NewWatchCell(daemonfeed.RuntimeStateUpdate{
				WorkspaceNames: map[string]string{"deleted": "ZDeleteSentinel", "kept": "Kept"},
			})
			c := dashboardContext{
				dashboard:                 dashboard,
				controller:                controller.Controller{State: state},
				chats:                     map[string]*chat.ActiveChat{"session": actionsOpenChat("session")},
				pendingWorkspaceSelection: &pending,
				knownWorkspaces:           map[string]struct{}{"deleted": {}, "kept": {}},
				knownWorkspaceLayouts:     map[string]struct{}{"deleted": {}, "kept": {}},
				workspaceLayouts:          map[string]core.ConversationLayout{},
				runtimeState:              daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch)),
				runtimeSubagentParents:    async.NewWatchCell(map[string]struct{}{}),
			}
			c.chats["session"].SetDraft("unsent text")
			c.composerDrafts.capture("session", "unsent text", "")
			c.applyDashboardIoUpdate(dashboardIoUpdateWorkspaceMutation{
				generation: load.Generation,
				result: workspaceMutationResult{mutation: tui.WorkspaceMutationResult{
					Kind:        tui.WorkspaceMutationClose,
					WorkspaceID: "deleted",
				}},
			})
			if notice := drainsTestNotice(dashboard); notice == nil || *notice != "Workspace deleted." {
				t.Fatalf("delete notice = %v", drainsTestDescribe(notice))
			}
			if c.pendingWorkspaceSelection != nil {
				t.Fatal("deleted workspace selection remains pending")
			}
			if draft := c.composerDrafts.open("session", ""); draft.Text != "unsent text" {
				t.Fatalf("the delete result itself discarded the draft: %q", draft.Text)
			}
			watch.SendReplace(daemonfeed.RuntimeStateUpdate{WorkspaceNames: map[string]string{"kept": "Kept"}})
			c.drainRuntimeState()
			if _, ok := c.chats["session"]; ok {
				t.Fatal("composer remained open")
			}
			if draft := c.composerDrafts.open("session", ""); draft.Text != "" {
				t.Fatalf("reopened draft = %q", draft.Text)
			}
			if _, _, ok := c.composerDrafts.start("session", true); ok {
				t.Fatal("discarded text would be saved on a later switch")
			}
			if strings.Contains(render(), "ZDeleteSentinel") {
				t.Fatal("deleted workspace remained in the manager")
			}
			c.applyDashboardIoUpdate(dashboardIoUpdateWorkspaceRefresh{
				generation: load.Generation,
				revision:   dashboard.WorkspaceManagementRevision(),
				after:      tui.WorkspaceMutationClose,
				err:        refreshErr,
			})
			if strings.Contains(render(), "ZDeleteSentinel") {
				t.Fatal("deleted workspace returned after a failed refresh")
			}
			if notice := drainsTestNotice(dashboard); notice == nil || *notice != "The workspace was deleted, but the list could not be refreshed." {
				t.Fatalf("notice = %v", drainsTestDescribe(notice))
			}
		})
	}
}

func TestDefaultWorkspaceDeletionFromFeedDiscardsComposers(t *testing.T) {
	state := core.NewStateState()
	state.Sessions.Insert("session", core.SessionRecord{ID: "session", WorkspaceID: core.DefaultWorkspaceID})
	dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
	keep := "keep"
	dashboard.SetActiveWorkspace(&keep)
	watch := async.NewWatchCell(daemonfeed.RuntimeStateUpdate{
		WorkspaceNames:         map[string]string{"keep": "Keep", core.DefaultWorkspaceID: "default"},
		DefaultWorkspaceExists: true,
	})
	c := dashboardContext{
		dashboard:              dashboard,
		controller:             controller.Controller{State: state},
		chats:                  map[string]*chat.ActiveChat{"session": actionsOpenChat("session")},
		departedRecords:        map[string]core.SessionRecord{},
		questionDrafts:         map[string][]cachedQuestionDraft{},
		transcriptPositions:    map[string]chat.TranscriptPosition{},
		attachments:            map[string]*sessionAttachment{},
		openingChatSessions:    map[tui.PaneId]string{},
		startup:                idleStartupSession(),
		readReceipts:           readReceipts{sessions: map[string]*receipt{}, failures: map[string]string{}},
		knownWorkspaces:        workspaceExistence(watch.Borrow().WorkspaceNames, watch.Borrow().DefaultWorkspaceExists),
		knownWorkspaceLayouts:  map[string]struct{}{"keep": {}, core.DefaultWorkspaceID: {}},
		workspaceLayouts:       map[string]core.ConversationLayout{},
		runtimeState:           daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch)),
		runtimeSubagentParents: async.NewWatchCell(map[string]struct{}{}),
	}
	c.chats["session"].SetDraft("unsent text")
	c.composerDrafts.capture("session", "unsent text", "")

	// An empty default workspace is hidden from the list but still exists;
	// its unsent composer must survive.
	watch.SendReplace(daemonfeed.RuntimeStateUpdate{
		WorkspaceNames:         map[string]string{"keep": "Keep"},
		DefaultWorkspaceExists: true,
		Records:                state.Sessions,
	})
	c.drainRuntimeState()
	if _, ok := c.chats["session"]; !ok {
		t.Fatal("an existing hidden default workspace discarded its composer")
	}
	if draft := c.composerDrafts.open("session", ""); draft.Text != "unsent text" {
		t.Fatalf("draft after hidden existing default = %q", draft.Text)
	}

	// Deleting the raw default row is the existence transition that owns
	// disposal, even without the delete response.
	watch.SendReplace(daemonfeed.RuntimeStateUpdate{
		WorkspaceNames:         map[string]string{"keep": "Keep"},
		DefaultWorkspaceExists: false,
		Records:                state.Sessions,
	})
	c.drainRuntimeState()
	if _, ok := c.chats["session"]; ok {
		t.Fatal("deleted default workspace left its composer open")
	}
	if draft := c.composerDrafts.open("session", ""); draft.Text != "" {
		t.Fatalf("draft after default workspace deletion = %q", draft.Text)
	}
	if _, _, ok := c.composerDrafts.start("session", true); ok {
		t.Fatal("discarded default workspace text would be saved later")
	}
	if _, known := c.knownWorkspaces[core.DefaultWorkspaceID]; known {
		t.Fatal("deleted default workspace remained in the existence set")
	}
}

func TestWorkspaceRenameConfirmedThenRefreshFails(t *testing.T) {
	state := core.NewStateState()
	dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
	load := dashboard.BeginWorkspaceManager().(tui.DashboardActionLoadWorkspaceManagement)
	dashboard.FinishWorkspaceManagement(load.Generation, []tui.WorkspaceManagementEntry{{Workspace: core.WorkspaceRecord{ID: "a", Name: "Before"}}, {Workspace: core.WorkspaceRecord{ID: "b", Name: "Other"}}}, nil, false)
	terminal := newDashboardTerminal(140, 40)
	render := func() string {
		terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, dashboard, nil, nil, false) })
		return terminal.content()
	}
	c := dashboardContext{dashboard: dashboard, controller: controller.Controller{State: state}}
	c.applyDashboardIoUpdate(dashboardIoUpdateWorkspaceMutation{
		generation: load.Generation,
		result: workspaceMutationResult{mutation: tui.WorkspaceMutationResult{
			Kind:        tui.WorkspaceMutationRename,
			WorkspaceID: "a",
			Name:        "After",
		}},
	})
	if strings.Contains(render(), "Before") || !strings.Contains(render(), "After") {
		t.Fatalf("confirmed rename not applied:\n%s", render())
	}
	c.applyDashboardIoUpdate(dashboardIoUpdateWorkspaceRefresh{
		generation: load.Generation,
		revision:   dashboard.WorkspaceManagementRevision(),
		after:      tui.WorkspaceMutationRename,
		err:        errors.New("offline"),
	})
	if strings.Contains(render(), "Before") || !strings.Contains(render(), "After") {
		t.Fatalf("confirmed rename lost after failed refresh:\n%s", render())
	}
	if notice := drainsTestNotice(dashboard); notice == nil || *notice != "The workspace was renamed, but the list could not be refreshed." {
		t.Fatalf("notice = %v", drainsTestDescribe(notice))
	}
}

// Distinct feed publications must reach Activity in arrival order, even when
// the second publication's completion has an earlier source timestamp.
func TestRuntimeDrainPreservesActivityPublicationOrder(t *testing.T) {
	state := core.NewStateState()
	failure := core.SessionRecord{ID: "failed", Title: "Failure session", WorkspaceID: core.DefaultWorkspaceID, State: core.SessionStateRunning, UpdatedAt: "2026-12-01T00:00:00Z"}
	completion := core.SessionRecord{ID: "complete", Title: "Completion session", WorkspaceID: core.DefaultWorkspaceID, State: core.SessionStateRunning, UpdatedAt: "2026-12-01T00:00:00Z"}
	state.Sessions.Insert(failure.ID, failure)
	state.Sessions.Insert(completion.ID, completion)
	dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
	workspace := core.DefaultWorkspaceID
	dashboard.SetActiveWorkspace(&workspace)
	idle := core.NewSnapshotMap[string, core.SessionAttention]()
	idle.Insert(failure.ID, core.SessionAttentionIdle)
	idle.Insert(completion.ID, core.SessionAttentionIdle)
	emptyCards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	dashboard.SetSessionAttention(idle)
	dashboard.SetNotificationCards(&emptyCards)

	failedRecords := state.Sessions
	failure.State = core.SessionStateError
	failure.LastError = pointer("worker failed")
	failedRecords.Insert(failure.ID, failure)
	failedAttention := idle
	failedAttention.Insert(failure.ID, core.SessionAttentionFailed)
	failureTarget := core.NewSnapshotMap[string, core.NotificationDismissal]()
	failureTarget.Insert(failure.ID, core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: 1, State: core.SessionStateError, LastError: failure.LastError}})
	base := daemonfeed.RuntimeStateUpdate{Records: failedRecords, SessionAttention: failedAttention,
		NotificationDismissals: failureTarget, NotificationCards: &emptyCards,
		PriorityActivity: &core.PriorityActivity{Incarnation: "test", Revision: 1, HighWaterSeq: 1, Items: []core.PriorityItem{{ID: "failure:failed:1", Seq: 1, UnreadSeq: 1, SessionID: failure.ID, Kind: core.PriorityKindFailure, FailureAttention: core.SessionAttentionFailed}}},
		WorkspaceNames:   map[string]string{workspace: workspace}, DefaultWorkspaceExists: true}
	withCompletion := base
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert(completion.ID, wiretypes.NotificationCard{Badge: core.NotificationKindImportant, SinceMs: 1,
		Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, CompletedAtMs: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}})
	withCompletion.NotificationCards = &cards
	withCompletion.PriorityActivity = &core.PriorityActivity{Incarnation: "test", Revision: 2, HighWaterSeq: 2, Items: []core.PriorityItem{
		base.PriorityActivity.Items[0],
		{ID: "update:complete:2", Seq: 2, UnreadSeq: 2, SessionID: completion.ID, Kind: core.PriorityKindUpdate, Message: &core.PriorityMessageRef{ThroughOrdinal: 1}},
	}}
	watch := async.NewWatchCell(daemonfeed.RuntimeStateUpdate{})
	feed := daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch))
	watch.SendReplace(base)
	first, ok := feed.Wait(context.Background())
	if !feed.Accept(first, ok) {
		t.Fatal("failure publication not accepted")
	}
	watch.SendReplace(withCompletion)
	c := dashboardContext{dashboard: dashboard, controller: controller.Controller{State: state},
		runtimeState:    feed,
		knownWorkspaces: map[string]struct{}{workspace: {}}, knownWorkspaceLayouts: map[string]struct{}{workspace: {}},
		workspaceLayouts: map[string]core.ConversationLayout{}, chats: map[string]*chat.ActiveChat{},
		departedRecords: map[string]core.SessionRecord{}, questionDrafts: map[string][]cachedQuestionDraft{},
		transcriptPositions: map[string]chat.TranscriptPosition{}, attachments: map[string]*sessionAttachment{},
		openingChatSessions: map[tui.PaneId]string{}, startup: idleStartupSession(),
		readReceipts: readReceipts{sessions: map[string]*receipt{}, failures: map[string]string{}}}
	c.drainRuntimeState()
	dashboard.ShowPriority()
	terminal := newDashboardTerminal(140, 40)
	terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, dashboard, nil, nil, false) })
	failureRow, completionRow := -1, -1
	for index, line := range terminal.rows() {
		// The Activity viewport is to the right of the Sessions pane.
		runes := []rune(line)
		if len(runes) <= 50 {
			continue
		}
		viewport := string(runes[50:])
		if strings.Contains(viewport, "Failure session") {
			failureRow = index
		}
		if strings.Contains(viewport, "Completion session") {
			completionRow = index
		}
	}
	if failureRow < 0 || completionRow < 0 || failureRow >= completionRow {
		t.Fatalf("Activity must show failure before later completion, got rows %d and %d:\n%s", failureRow, completionRow, strings.Join(terminal.rows(), "\n"))
	}
}

// idleDrainContext is a dashboard whose feeds have nothing queued, so a drain
// reports only what it changed by itself.
func idleDrainContext(dashboard *tui.DashboardState) *dashboardContext {
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	return &dashboardContext{
		dashboard:            dashboard,
		controller:           controller.Controller{State: core.NewStateState()},
		criticalOperations:   tracker,
		dashboardIoTx:        updates,
		quota:                idleFeed[daemonfeed.QuotaPublication](),
		profileCapabilities:  idleFeed[core.ProfileCapabilitiesSnapshot](),
		worker:               idleFeed[sessionruntime.SessionManagerUpdate](),
		runtimeState:         idleFeed[daemonfeed.RuntimeStateUpdate](),
		runtimeAlerts:        idleFeed[daemonfeed.AlertBatch](),
		runtimeHealth:        idleFeed[daemonfeed.RuntimeFeedHealth](),
		runtimeReviews:       idleFeed[[]wiretypes.RuntimeReviewView](),
		runtimeNotices:       idleFeed[daemonfeed.NoticePublication](),
		runtimeDecisionCards: idleFeed[[]core.DecisionCard](),
		runtimeUIRequests:    idleFeed[[]wiretypes.UiRequest](),
		runtimeConfig:        idleFeed[daemonfeed.RuntimeLaunchConfig](),
		lifecycle:            idleFeed[dashboardLifecycleUpdate](),
		importProfiles:       idleFeed[importProfileUpdate](),
		importTasks:          idleFeed[dashboardImportUpdate](),
		dashboardIo:          daemonfeed.NewFeed(daemonfeed.NewUnboundedSource(updates)),
	}
}

func idleFeed[T any]() *daemonfeed.Feed[T] {
	return daemonfeed.NewFeed(daemonfeed.NewUnboundedSource(async.NewUnbounded[T]()))
}

// The notice bar is one line (#2819), so a multi-repository import's caveat
// must lead its one notice and the session and repositories must follow.
func TestDashboardImportedSessionNotice(t *testing.T) {
	config, state := core.DefaultConfig(), core.NewStateState()
	config.Bundles = map[string]core.ProjectBundle{"project": {}}
	dashboard := tui.NewDashboardState(config, state, map[string]wiretypes.ProfileQuota{})
	c := dashboardContext{dashboard: dashboard, controller: controller.Controller{Config: config, State: state}}
	c.applyDashboardIoUpdate(dashboardIoUpdateImportedSessionApplied{applied: importedDashboardSessionApply{
		harness: "Claude", nativeSessionID: "abc",
		session: core.SessionRecord{ID: "imported", BundleID: "project", WorkspaceID: "elsewhere"},
		unverifiedSources: []mjimport.UnverifiedImportSource{
			{RepositoryID: "app", Source: "https://example.com/app"},
			{RepositoryID: "lib", Source: "https://example.com/lib"},
		},
	}})
	got, _ := dashboard.Notice()
	caveat := strings.Index(got, "Resuming in a workspace may fail")
	session := strings.Index(got, "Claude session abc")
	repositories := strings.Index(got, "app, lib")
	if caveat != 0 || session <= caveat || repositories <= session {
		t.Fatalf("notice %q must lead with the caveat, then the session, then the repositories", got)
	}
}
