// Port of the tests in mj-cli/src/dashboard/drains.rs.

package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
			retirement: nil,
			cancelled:  current,
			kind:       tui.SessionOperationKindResuming,
			noticeName: chat.SessionName{Title: "session"},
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
			// A title as long as the footer: in front of the explanation, it
			// would push the explanation past 80 columns.
			title := "Fix the parser so nested generics in trait bounds stop crashing"
			listed := lifecycleSession("created", "workspace", core.SessionStateRunning)
			listed.SessionTitleOverride = &title
			state.Sessions.Insert("created", listed)
			dashboard := tui.NewDashboardState(config, state, map[string]wiretypes.ProfileQuota{})
			dashboard.SetActiveWorkspace(pointer("workspace"))
			notices := chat.NewNotices()
			dashboard.ShareNotices(notices)
			watch := async.NewWatchCell(daemonfeed.NoticePublication{})
			feed := daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch))
			c := dashboardContext{
				dashboard:           dashboard,
				controller:          controller.Controller{Config: config, State: state},
				runtimeNotices:      feed,
				lifecycleOperations: map[string]*activeLifecycleOperation{},
			}
			explanation := "No Git commit yet: this conversation edits the folder directly."
			named := "Session " + tui.FitSessionName(title, chat.NoticeNameCells) + ": " + explanation
			// Recent messages names the session the explanation is about.
			wantLogged := func(stage string) {
				t.Helper()
				history := notices.History()
				if tc.wantExplanation && (len(history) == 0 || history[0].Text != named) {
					t.Fatalf("%s: Recent messages %+v, want %q newest", stage, history, named)
				}
			}
			watch.SendReplace(daemonfeed.NoticePublication{CreationNoticeIDs: []uint64{1}, Notices: []wiretypes.RuntimeNotice{{ID: 1, SessionID: tc.noticeSession, Text: explanation}}})
			c.drainRuntimeNotices()
			if got := drainsTestNotice(dashboard); got == nil || !strings.Contains(*got, explanation) {
				t.Fatalf("drained notice %v does not contain explanation", drainsTestDescribe(got))
			}
			retry := tui.DashboardActionCreateSession{ProviderOfProfile: "source-profile"}
			registered := &registeredDashboardSession{
				retryLaunch: retry,
				session:     lifecycleSession("created", "workspace", core.SessionStateProvisioning),
				cancelled:   new(atomic.Bool),
			}
			c.applyCreateSessionUpdate(dashboardCreateSessionUpdateRegistered{registered: registered})
			// What creation changed stands alone: joined with the status or
			// the session's name, it overflows an 80-column footer and is cut
			// for the history hint.
			got := drainsTestNotice(dashboard)
			if tc.wantExplanation {
				if got == nil || *got != explanation || chat.FitNotice(*got, 80, "? Recent messages") != explanation {
					t.Fatalf("registered notice %v, want the explanation alone", drainsTestDescribe(got))
				}
				wantLogged("registered")
			} else if got == nil || !strings.Contains(*got, "Launching") || strings.Contains(*got, "Choosing a profile from") || strings.Contains(*got, explanation) {
				t.Fatalf("registered notice %v, want Launching without pre-registration copy suffix or explanation", drainsTestDescribe(got))
			}
			reload, _ := c.takeLifecycleUpdate(launchEnded(registered, daemonfeed.LifecycleSuccessCreated{}, nil))
			c.applyLifecycleReloaded(&lifecycleReloaded{reload: reload})
			got = drainsTestNotice(dashboard)
			if tc.wantExplanation {
				if got == nil || *got != explanation {
					t.Fatalf("ready notice %v, want the explanation alone", drainsTestDescribe(got))
				}
				wantLogged("ready")
			} else if got == nil || !strings.Contains(*got, "is ready") || strings.Contains(*got, explanation) {
				t.Fatalf("ready notice %v, want is ready without explanation", drainsTestDescribe(got))
			}
		})
	}
}

// A daemon notice about a session names that session in Recent messages, so
// sessions launching together in the active workspace can be told apart,
// while the bar shows the notice as the daemon worded it and fits 80 columns.
// Another workspace is named on both; a notice about no session names none.
func TestRuntimeNoticeNamesItsSessionInRecentMessages(t *testing.T) {
	const direct = "No Git commit yet: this conversation edits the folder directly."
	state := core.NewStateState()
	for _, session := range []struct{ id, workspace, title string }{
		{"focused-session", "main", "Fix the parser"},
		{"background-session", "main", "Port the \x1b[31mlexer\x1b[0m\nto Go"},
		{"elsewhere-session", "other", "Write the docs"},
	} {
		record := lifecycleSession(session.id, session.workspace, core.SessionStateRunning)
		record.SessionTitleOverride = pointer(session.title)
		state.Sessions.Insert(session.id, record)
	}
	for _, tc := range []struct {
		name, sessionID, bar, logged string
	}{
		{"the session on screen", "focused-session", direct, "Session Fix the parser: " + direct},
		{"another session in the active workspace", "background-session", direct, "Session Port the lexer to Go: " + direct},
		{"a session in another workspace", "elsewhere-session", "In workspace Other: " + direct, "In workspace Other: Session Write the docs: " + direct},
		{"a session not listed yet", "0123456789abcdef", direct, "Session " + core.ShortID("0123456789abcdef") + ": " + direct},
		{"no session", "", direct, direct},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
			dashboard.SetWorkspaceNames(map[string]string{"main": "Main", "other": "Other"})
			dashboard.SetActiveWorkspace(pointer("main"))
			dashboard.SetCurrentSession(pointer("focused-session"))
			notices := chat.NewNotices()
			dashboard.ShareNotices(notices)
			watch := async.NewWatchCell(daemonfeed.NoticePublication{})
			c := dashboardContext{dashboard: dashboard, runtimeNotices: daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch))}
			watch.SendReplace(daemonfeed.NoticePublication{Notices: []wiretypes.RuntimeNotice{{ID: 1, SessionID: tc.sessionID, Text: direct}}})
			c.drainRuntimeNotices()
			got := drainsTestNotice(dashboard)
			drainsTestEqualNotice(t, got, &tc.bar)
			if tc.bar == direct && chat.FitNotice(*got, 80, "? Recent messages") != direct {
				t.Fatalf("bar %q does not fit 80 columns", *got)
			}
			if history := notices.History(); len(history) != 1 || history[0].Text != tc.logged {
				t.Fatalf("Recent messages %+v, want only %q", history, tc.logged)
			}
		})
	}
}

// Recent messages identifies both sessions even when their titles look
// identical. Showing the second notice again adds no third entry.
func TestRuntimeNoticesAboutSameNamedSessionsStaySeparateInRecentMessages(t *testing.T) {
	const direct = "No Git commit yet: this conversation edits the folder directly."
	long := "Fix the parser so nested generics in trait bounds stop crashing"
	for _, titles := range [][2]string{
		{"Fix the parser", "Fix the parser"},
		{long, long + " again"},
	} {
		state := core.NewStateState()
		for index, id := range []string{"first-session", "second-session"} {
			record := lifecycleSession(id, "main", core.SessionStateRunning)
			record.SessionTitleOverride = pointer(titles[index])
			state.Sessions.Insert(id, record)
		}
		dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
		dashboard.SetActiveWorkspace(pointer("main"))
		notices := chat.NewNotices()
		dashboard.ShareNotices(notices)
		watch := async.NewWatchCell(daemonfeed.NoticePublication{})
		c := dashboardContext{dashboard: dashboard, runtimeNotices: daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch))}
		watch.SendReplace(daemonfeed.NoticePublication{CreationNoticeIDs: []uint64{1, 2}, Notices: []wiretypes.RuntimeNotice{
			{ID: 1, SessionID: "first-session", Text: direct},
			{ID: 2, SessionID: "second-session", Text: direct},
		}})
		c.drainRuntimeNotices()
		c.showLaunchStatus("second-session", "Session second-session is ready")
		history := notices.History()
		if len(history) != 2 {
			t.Fatalf("titles %q: Recent messages %+v, want one entry per session", titles, history)
		}
		for index, id := range []string{"second-session", "first-session"} {
			want := "Session " + dashboard.SessionNoticeTitle(id) + ": " + direct
			if history[index].Text != want || !strings.Contains(want, core.ShortID(id)) {
				t.Fatalf("titles %q: Recent messages %+v, want entry %d to identify %s", titles, history, index, id)
			}
		}
	}
}

// A launch shows the change the daemon reported for its session again when
// it registers and when it is ready. Recent messages keeps one entry per
// daemon notice: showing it again adds none, even when another notice came
// between or the notice's wording changed since (the session got its title,
// or another workspace is active), and puts it back once after it left the
// log. Every other daemon notice is an entry of its own, whatever its text.
func TestLaunchShowingItsChangeAgainAddsNoEntryAfterAnotherNotice(t *testing.T) {
	const direct = "No Git commit yet: this conversation edits the folder directly."
	state := core.NewStateState()
	launching := lifecycleSession("first-session", "main", core.SessionStateRunning)
	state.Sessions.Insert("first-session", launching)
	other := lifecycleSession("second-session", "main", core.SessionStateRunning)
	other.SessionTitleOverride = pointer("Write the docs")
	state.Sessions.Insert("second-session", other)
	config := core.DefaultConfig()
	dashboard := tui.NewDashboardState(config, state, map[string]wiretypes.ProfileQuota{})
	dashboard.SetWorkspaceNames(map[string]string{"main": "Main", "other": "Other"})
	dashboard.SetActiveWorkspace(pointer("main"))
	notices := chat.NewNotices()
	dashboard.ShareNotices(notices)
	watch := async.NewWatchCell(daemonfeed.NoticePublication{})
	c := dashboardContext{
		dashboard:           dashboard,
		controller:          controller.Controller{Config: config, State: state},
		runtimeNotices:      daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch)),
		lifecycleOperations: map[string]*activeLifecycleOperation{},
	}
	untitled := "Session " + core.ShortID("first-session") + ": " + direct
	first, second := "Session Fix the parser: "+direct, "Session Write the docs: "+direct
	wantRecent := func(stage string, want ...string) {
		t.Helper()
		var got []string
		for _, record := range notices.History() {
			got = append(got, record.Text)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: Recent messages %q, want %q", stage, got, want)
		}
	}
	published := []wiretypes.RuntimeNotice{
		{ID: 1, SessionID: "first-session", Text: direct},
		{ID: 2, SessionID: "second-session", Text: direct},
	}
	watch.SendReplace(daemonfeed.NoticePublication{Incarnation: "daemon", CreationNoticeIDs: []uint64{1, 2}, Notices: published})
	c.drainRuntimeNotices()
	wantRecent("drained", second, untitled)

	// The session gets its title and the person turns to another workspace:
	// the bar words the notice anew, the log keeps the entry it has.
	launching.SessionTitleOverride = pointer("Fix the parser")
	state.Sessions.Insert("first-session", launching)
	dashboard.SetState(state)
	c.controller.State = state
	dashboard.SetActiveWorkspace(pointer("other"))
	registered := &registeredDashboardSession{
		retryLaunch: tui.DashboardActionCreateSession{},
		session:     launching,
		cancelled:   new(atomic.Bool),
	}
	c.applyCreateSessionUpdate(dashboardCreateSessionUpdateRegistered{registered: registered})
	drainsTestEqualNotice(t, drainsTestNotice(dashboard), new("In workspace Main: "+direct))
	wantRecent("registered", second, untitled)

	dashboard.SetActiveWorkspace(pointer("main"))
	reload, _ := c.takeLifecycleUpdate(launchEnded(registered, daemonfeed.LifecycleSuccessCreated{}, nil))
	c.applyLifecycleReloaded(&lifecycleReloaded{reload: reload})
	drainsTestEqualNotice(t, drainsTestNotice(dashboard), new(direct))
	wantRecent("ready", second, untitled)

	// Two later notices with the same text are two events.
	published = append(published,
		wiretypes.RuntimeNotice{ID: 3, SessionID: "first-session", Text: direct},
		wiretypes.RuntimeNotice{ID: 4, SessionID: "first-session", Text: direct})
	watch.SendReplace(daemonfeed.NoticePublication{Incarnation: "daemon", CreationNoticeIDs: []uint64{1, 2}, Notices: published})
	c.drainRuntimeNotices()
	wantRecent("later notices", first, first, second, untitled)

	// A replacement daemon numbers its notices from one again; its first is
	// not the one the log holds as 1.
	watch.SendReplace(daemonfeed.NoticePublication{Incarnation: "replacement", CreationNoticeIDs: []uint64{1}, Notices: []wiretypes.RuntimeNotice{
		{ID: 1, SessionID: "first-session", Text: direct},
	}})
	c.drainRuntimeNotices()
	c.showLaunchStatus("first-session", "Session first-session is ready")
	wantRecent("a replacement daemon's notice", first, first, first, second, untitled)

	// Recent messages keeps the newest chat.NoticeHistory entries. A launch
	// slow enough for that many to come after its notice shows the notice
	// again while the daemon still holds it, and the footer, which may cut it
	// short, points to Recent messages: the log gets it back, once.
	var fillers []string
	for index := range chat.NoticeHistory {
		filler := fmt.Sprintf("Unrelated notice %d", index)
		c.dashboard.SetNotice(filler)
		fillers = append([]string{filler}, fillers...)
	}
	c.showLaunchStatus("first-session", "Session first-session is ready")
	c.showLaunchStatus("first-session", "Session first-session is ready")
	wantRecent("shown again after it left the log", append([]string{first}, fillers[:chat.NoticeHistory-1]...)...)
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
	notices := async.NewWatchCell(daemonfeed.NoticePublication{Incarnation: "first", CreationNoticeIDs: []uint64{1}, Notices: old})
	worker.Notices = notices
	c := openDashboardOver(t, worker, async.NewWatchCell[DaemonPresence](nil))
	if _, _, shown := c.reportedCreationNotice("created"); !shown {
		t.Fatal("the notices present at attach do not count as reported")
	}

	replacement := []wiretypes.RuntimeNotice{{ID: 1, SessionID: "created", Text: "second daemon notice 1"}}
	notices.SendReplace(daemonfeed.NoticePublication{Incarnation: "second", CreationNoticeIDs: []uint64{1}, Notices: replacement})
	if _, notice, shown := c.reportedCreationNotice("created"); shown {
		t.Fatalf("the replacement's undrained notice counts as reported: %q", notice.Text)
	}
	c.drainRuntimeNotices()
	if got := drainsTestNotice(c.dashboard); got == nil || !strings.Contains(*got, "second daemon notice 1") {
		t.Fatalf("notice %v, want the replacement daemon's first notice", drainsTestDescribe(got))
	}
	if incarnation, notice, shown := c.reportedCreationNotice("created"); !shown || incarnation != "second" || !strings.Contains(notice.Text, "second daemon notice 1") {
		t.Fatalf("reported session notice %q from %q (%t), want the replacement daemon's", notice.Text, incarnation, shown)
	}

	c.dashboard.SetNotice("unrelated")
	notices.SendReplace(daemonfeed.NoticePublication{Incarnation: "second", CreationNoticeIDs: []uint64{1}, Notices: replacement})
	c.drainRuntimeNotices()
	drainsTestEqualNotice(t, drainsTestNotice(c.dashboard), new("unrelated"))
	notices.SendReplace(daemonfeed.NoticePublication{Incarnation: "second", CreationNoticeIDs: []uint64{1}, Notices: append(replacement,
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

func TestLaunchReadyAfterWaitingNotice(t *testing.T) {
	const direct = "No Git commit yet: this conversation edits the folder directly."
	for _, tc := range []struct {
		name string
		want string
	}{
		{"creation change", direct},
		{"status alone", "Session Parser is ready"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := core.NewStateState()
			session := lifecycleSession("created", "main", core.SessionStateRunning)
			session.SessionTitleOverride = pointer("Parser")
			state.Sessions.Insert("created", session)
			config := core.DefaultConfig()
			dashboard := tui.NewDashboardState(config, state, map[string]wiretypes.ProfileQuota{})
			dashboard.SetActiveWorkspace(pointer("main"))
			watch := async.NewWatchCell(daemonfeed.NoticePublication{})
			c := dashboardContext{dashboard: dashboard, controller: controller.Controller{Config: config, State: state},
				runtimeNotices: daemonfeed.NewFeed(daemonfeed.NewWatchSource(watch))}
			published := daemonfeed.NoticePublication{Incarnation: "daemon"}
			if tc.want == direct {
				published.CreationNoticeIDs = []uint64{1}
				published.Notices = []wiretypes.RuntimeNotice{{ID: 1, SessionID: "created", Text: direct}}
			}
			published.Notices = append(published.Notices, wiretypes.RuntimeNotice{ID: 2, SessionID: "created", Text: "Waiting for a worker"})
			watch.SendReplace(published)
			c.drainRuntimeNotices()
			c.applyLifecycleReloaded(&lifecycleReloaded{reload: lifecycleReload{update: dashboardLifecycleUpdate{
				sessionID: "created", success: daemonfeed.LifecycleSuccessCreated{},
			}}})
			drainsTestEqualNotice(t, drainsTestNotice(dashboard), &tc.want)
		})
	}
}
