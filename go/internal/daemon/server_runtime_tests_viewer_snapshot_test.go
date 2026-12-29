// Tests of mj-daemon/src/server_runtime/tests.rs, lines 646-1168: what the
// viewer snapshot reports for a session whose worker the daemon cannot see,
// for a stopped sub-agent, and for the commands and capabilities a live
// worker advertises.

package daemon

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// firstViewerRow is `snapshot.sessions[0]`.
func firstViewerRow(t *testing.T, snapshot server.ViewerSnapshot) *server.ViewerSession {
	t.Helper()
	for row := range snapshot.Sessions.Iter() {
		return row
	}
	t.Fatal("the snapshot has no session rows")
	return nil
}

// Issue #1025: while the daemon has no live view of a worker, every session
// reported `chat_phase: idle` — not a stale value, but the default value of
// an enum — even when its own durable record said a turn was running. An
// evaluation driver reading `chat_phase == idle` treated those turns as
// finished.
// Hard-won: #1025: A restarted daemon must not turn a still-running worker turn into reported idle.
func TestASessionWhoseTurnOutlivesTheDaemonIsNotReportedIdle(t *testing.T) {
	controllerArg := controllerWithProfiles("claude")
	record := phoneSessionS1("session-1", 0)
	record.HarnessKind = core.HarnessKindClaude
	record.LastProfile = "claude"
	record.State = core.SessionStateRunning
	insertSessionFixtureS1(&controllerArg, record, nil)

	project := func(execution core.MaterializedExecutionState) server.ViewerSnapshot {
		lastActivity := int64(7_777)
		materializedActivity := map[string]wiretypes.RuntimeMaterializedSession{
			"session-1": {LastActivityAtMs: &lastActivity, Execution: execution},
		}
		views := viewerTestViews()
		// No live operational state: this is exactly the window after a
		// daemon restart, before it has reattached to the worker.
		views.sessions = fixtureRuntimeSessionsS1(map[string]core.SharedSnapshot[core.RelayOperationalState]{}, materializedActivity)
		return viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1)
	}

	running := project(core.MaterializedExecutionStateRunning{StartedAtMs: 1_000})
	session := firstViewerRow(t, running)
	if session.ChatPhase != server.ViewerChatPhaseRunning {
		t.Fatalf("chat phase = %q, want running: a turn the durable record knows about is still running", session.ChatPhase)
	}
	if session.IsIdle {
		t.Fatal("a turn the durable record knows about is reported idle")
	}
	startedAtMs := int64(1_000)
	want := core.ActivityState{Kind: core.ActivityStateTurn, StartedAtMs: &startedAtMs}
	if session.ActivityState == nil || !reflect.DeepEqual(session.ActivityState.LastKnownState(), &want) {
		t.Fatalf("last known activity = %+v, want %+v: the summary says what was last known, and that it is no longer live", session.ActivityState, want)
	}

	// A session the daemon cannot see and whose record shows no turn is still
	// not *confirmed* idle, so automation cannot read completion into it.
	quiet := project(core.MaterializedExecutionStateIdle{})
	session = firstViewerRow(t, quiet)
	if session.ChatPhase != server.ViewerChatPhaseIdle {
		t.Fatalf("chat phase = %q, want idle", session.ChatPhase)
	}
	if session.IsIdle {
		t.Fatal("missing operational state is confirmed idle")
	}
}

func TestOnlyAStoppedSubAgentCanReadItsHistory(t *testing.T) {
	controllerArg := controllerWithProfiles("codex")
	parent := "parent"
	for _, entry := range []struct {
		id    string
		state core.SessionState
	}{
		{"parent", core.SessionStateStopped},
		{"live-child", core.SessionStateRunning},
		{"stopped-child", core.SessionStateStopped},
		{"stopped-other", core.SessionStateStopped},
	} {
		record := phoneSessionS1(entry.id, 0)
		record.State = entry.state
		insertSessionFixtureS1(&controllerArg, record, &parent)
	}
	for _, id := range []string{"live-child", "stopped-child"} {
		controllerArg.State.Subagents.Insert(id, core.SubagentMetadata{
			Kind:             core.SubagentKindReviewer,
			ChildSessionID:   id,
			ParentSessionID:  "parent",
			TaskName:         id,
			ProfileID:        "codex",
			WorkingDirectory: "",
			RequestKey:       id,
			CreatedAt:        "now",
		})
	}
	views := viewerTestViews()
	snapshot := viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1)
	readHistory := func(id string) bool {
		for session := range snapshot.Sessions.Iter() {
			if session.ID == id {
				return session.Capabilities.ReadHistory
			}
		}
		t.Fatalf("the snapshot has no row for %q", id)
		return false
	}
	if !readHistory("stopped-child") {
		t.Fatal("a stopped sub-agent cannot read its history")
	}
	if readHistory("live-child") {
		t.Fatal("a sub-agent with a worker can read its history")
	}
	if readHistory("stopped-other") {
		t.Fatal("a stopped top-level session can read its history")
	}
	if readHistory("parent") {
		t.Fatal("a stopped parent can read its history")
	}
}

func TestPhoneSnapshotProjectsActivityAndCapabilityGatedCommandsWithProvenance(t *testing.T) {
	controllerArg := controllerWithProfiles("claude")
	record := phoneSessionS1("session-1", 0)
	record.HarnessKind = core.HarnessKindClaude
	record.LastProfile = "claude"
	record.State = core.SessionStateRunning
	insertSessionFixtureS1(&controllerArg, record, nil)
	protocol := core.RelayProtocolVersion
	state := core.RelayOperationalState{
		RecordedHandbacks:       []core.SubagentHandback{},
		LocallyReportedFinishes: []core.LocalFinishReceipt{},
		RelayProtocolVersion:    &protocol,
		SessionID:               "session-1",
		Execution:               core.RelayExecutionStateIdle,
		ConfigOptions:           []acpschema.SessionConfigOption{},
		Modes: &acpschema.SessionModeState{
			CurrentModeID: "default",
			AvailableModes: []acpschema.SessionMode{
				{ID: "default", Name: "Default"},
				{ID: "plan", Name: "Plan"},
			},
		},
		AvailableCommands: []acpschema.AvailableCommand{
			{
				Name:        "inspect",
				Description: " Inspect the workspace ",
				Input:       &acpschema.AvailableCommandInput{Hint: " query "},
			},
			{Name: "Review", Description: "agent collision"},
			{Name: "INSPECT", Description: "duplicate agent command"},
		},
		Config: map[string]string{},
	}
	operational := map[string]core.SharedSnapshot[core.RelayOperationalState]{
		"session-1": core.NewSharedSnapshot(state),
	}
	// edit is Rust's `operational.get_mut("session-1").unwrap()`: the snapshot
	// the earlier projections hold is not changed.
	edit := func(change func(*core.RelayOperationalState)) {
		current := operational["session-1"]
		change(current.Mut())
		operational["session-1"] = current
	}
	lastActivity := int64(7_777)
	lastText := int64(6_000)
	materializedActivity := map[string]wiretypes.RuntimeMaterializedSession{
		"session-1": {LastActivityAtMs: &lastActivity, LastMessageAtMs: &lastText, Execution: core.MaterializedExecutionStateIdle{}},
	}
	project := func(operational map[string]core.SharedSnapshot[core.RelayOperationalState]) server.ViewerSnapshot {
		views := viewerTestViews()
		views.sessions = fixtureRuntimeSessionsS1(operational, materializedActivity)
		return viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1)
	}
	// Status remains discoverable even when a new review cannot start.
	controllerArg.Config.Review.Reviewers = nil
	withoutReviewers := firstViewerRow(t, project(operational))
	if !withoutReviewers.Capabilities.Prompt || withoutReviewers.Capabilities.StartReview || withoutReviewers.TurnReview != nil {
		t.Fatal("expected a promptable session without a review or reviewers")
	}
	if !slices.ContainsFunc(withoutReviewers.AvailableCommands, func(command server.ViewerMjCommand) bool {
		return command.Name == "review" && command.Source == server.ViewerCommandSourceMj &&
			command.Argument != nil && *command.Argument == "status"
	}) {
		t.Fatal("/review status is missing for a promptable session without reviewers")
	}

	controllerArg.Config.Review.Reviewers = []core.SubagentChoice{{Model: "reviewer"}}
	snapshot := project(operational)
	session := firstViewerRow(t, snapshot)

	if session.DisplayLocation != "podman" {
		t.Fatalf("display location = %q, want podman", session.DisplayLocation)
	}
	if session.LastActivityAtMs == nil || *session.LastActivityAtMs != 7_777 {
		t.Fatalf("last activity = %v, want 7777", session.LastActivityAtMs)
	}
	if session.LastMessageAtMs == nil || *session.LastMessageAtMs != 6_000 {
		t.Fatalf("last agent text = %v, want 6000", session.LastMessageAtMs)
	}
	wantDetails := &server.ViewerActivityDetails{Kind: core.ApiActivityKindIdle}
	if !reflect.DeepEqual(session.ActivityDetails, wantDetails) {
		t.Fatalf("activity details = %+v, want %+v", session.ActivityDetails, wantDetails)
	}

	if !session.Capabilities.Prompt {
		t.Fatal("an idle session cannot be prompted")
	}
	if !session.Capabilities.SetPlanMode {
		t.Fatal("a session advertising modes cannot set plan mode")
	}
	if session.Capabilities.InterruptTurn {
		t.Fatal("nothing is running to interrupt")
	}
	// A turn Claude Code started on its own after a background task can be
	// stopped from the phone as well.
	edit(func(live *core.RelayOperationalState) {
		live.HarnessTurn = &core.HarnessTurn{StartedAtMs: 1_000}
		live.TurnControls = &core.TurnControls{
			Status:    core.TurnControlStatusReady,
			Primary:   nil,
			Interrupt: core.RelayCommandCancelTurn{},
			Message:   nil,
		}
	})
	if !firstViewerRow(t, project(operational)).Capabilities.InterruptTurn {
		t.Fatal("a turn the harness started on its own cannot be interrupted")
	}
	edit(func(live *core.RelayOperationalState) {
		live.HarnessTurn = nil
		live.TurnControls = nil
	})
	type command struct {
		name   string
		source server.ViewerCommandSource
	}
	var commands []command
	for _, available := range session.AvailableCommands {
		commands = append(commands, command{available.Name, available.Source})
	}
	wantCommands := []command{
		{"help", server.ViewerCommandSourceMj},
		{"detach", server.ViewerCommandSourceMj},
		{"plan", server.ViewerCommandSourceMj},
		{"implement", server.ViewerCommandSourceMj},
		{"review", server.ViewerCommandSourceMj},
		{"inspect", server.ViewerCommandSourceAgent},
	}
	if !reflect.DeepEqual(commands, wantCommands) {
		t.Fatalf("commands = %v, want %v", commands, wantCommands)
	}
	inspect := session.AvailableCommands[len(session.AvailableCommands)-1]
	if inspect.Description != "Inspect the workspace" {
		t.Fatalf("description = %q, want Inspect the workspace", inspect.Description)
	}
	if inspect.Argument == nil || *inspect.Argument != "query" {
		t.Fatalf("argument = %v, want query", inspect.Argument)
	}

	// `/fast` follows the dashboard's rule: the harness must advertise
	// `fast-mode` with both on and off. A model selector alone (DSH, Claude,
	// Kimi) does not earn it; Codex's fast-mode option does.
	selectOption := func(id, name, current string, category *acpschema.SessionConfigOptionCategory, values ...string) acpschema.SessionConfigOption {
		options := make([]acpschema.SessionConfigSelectOption, 0, len(values))
		for _, value := range values {
			options = append(options, acpschema.SessionConfigSelectOption{Value: acpschema.SessionConfigValueId(value), Name: value})
		}
		return acpschema.SessionConfigOption{
			Kind:     acpschema.SessionConfigOptionKindSelect,
			ID:       acpschema.SessionConfigId(id),
			Name:     name,
			Category: category,
			Select: &acpschema.SessionConfigSelect{
				CurrentValue: acpschema.SessionConfigValueId(current),
				Options:      options,
			},
		}
	}
	modelOption := func() acpschema.SessionConfigOption {
		category := acpschema.SessionConfigOptionCategoryModel
		return selectOption("model", "Model", "a", &category, "a")
	}
	fastOption := func(values ...string) acpschema.SessionConfigOption {
		return selectOption("fast-mode", "Fast mode", "off", nil, values...)
	}
	for _, step := range []struct {
		options    []acpschema.SessionConfigOption
		offersFast bool
	}{
		{[]acpschema.SessionConfigOption{modelOption()}, false},
		{[]acpschema.SessionConfigOption{modelOption(), fastOption("on")}, false},
		{[]acpschema.SessionConfigOption{modelOption(), fastOption("on", "off")}, true},
		{[]acpschema.SessionConfigOption{}, false},
	} {
		offersConfig := len(step.options) != 0
		edit(func(live *core.RelayOperationalState) { live.ConfigOptions = step.options })
		var names []string
		for _, available := range firstViewerRow(t, project(operational)).AvailableCommands {
			names = append(names, available.Name)
		}
		if got := slices.Contains(names, "fast"); got != step.offersFast {
			t.Fatalf("fast offered = %v, want %v: %v", got, step.offersFast, names)
		}
		if got := slices.Contains(names, "config"); got != offersConfig {
			t.Fatalf("config offered = %v, want %v: %v", got, offersConfig, names)
		}
	}

	if !session.IsIdle {
		t.Fatal("an idle session is not reported idle")
	}
	if session.Activity != "[idle]" {
		t.Fatalf("activity = %q, want [idle]", session.Activity)
	}
	// A scheduled wake is a future event: the viewer lists it, and the
	// session stays idle with no background task.
	edit(func(live *core.RelayOperationalState) {
		live.ScheduledWakes = []core.ScheduledWakeSummary{{ID: "wake-1", Description: "check the \x1b[31mdeploy\x1b[0m", NextFireAtMs: 9_000}}
	})
	scheduled := firstViewerRow(t, project(operational))
	wantWakes := []server.ViewerScheduledWake{{ID: "wake-1", Description: "check the deploy", NextFireAtMs: 9_000}}
	if !reflect.DeepEqual(scheduled.ScheduledWakes, wantWakes) {
		t.Fatalf("scheduled wakes = %+v, want %+v", scheduled.ScheduledWakes, wantWakes)
	}
	if len(scheduled.BackgroundTasks) != 0 || !scheduled.IsIdle || scheduled.Activity != "[idle]" {
		t.Fatalf("a scheduled wake changed the running state: tasks=%+v idle=%v activity=%q", scheduled.BackgroundTasks, scheduled.IsIdle, scheduled.Activity)
	}
	edit(func(live *core.RelayOperationalState) { live.ScheduledWakes = nil })
	if cleared := firstViewerRow(t, project(operational)); len(cleared.ScheduledWakes) != 0 {
		t.Fatalf("scheduled wakes after the worker cleared them = %+v", cleared.ScheduledWakes)
	}
	edit(func(live *core.RelayOperationalState) {
		live.BackgroundCommands = append(slices.Clone(live.BackgroundCommands), core.BackgroundCommand{
			ID:          "background-1",
			StartedAtMs: 1_000,
			Command:     "background check",
			CanStop:     true,
		})
	})
	background := project(operational)
	backgroundRow := firstViewerRow(t, background)
	wantTasks := []server.ViewerBackgroundTask{{
		ID:          "background-1",
		Command:     "background check",
		StartedAtMs: 1_000,
		CanStop:     true,
	}}
	if !reflect.DeepEqual(backgroundRow.BackgroundTasks, wantTasks) {
		t.Fatalf("background tasks = %+v, want %+v", backgroundRow.BackgroundTasks, wantTasks)
	}
	if backgroundRow.IsIdle {
		t.Fatal("a session with a background task is reported idle")
	}
	if !strings.HasPrefix(backgroundRow.Activity, "BG ") {
		t.Fatalf("activity = %q, want one starting with \"BG \"", backgroundRow.Activity)
	}
	edit(func(live *core.RelayOperationalState) {
		idle := int64(5_000)
		live.InferredIdleSinceMs = &idle
		live.BackgroundCommands = []core.BackgroundCommand{{ID: "monitor:1", StartedAtMs: 1_000}}
	})
	monitor := firstViewerRow(t, project(operational))
	if monitor.Verdict.OwnIdle || monitor.Activity == "[idle]" || monitor.ActivityDetails == nil || monitor.ActivityDetails.Kind == core.ApiActivityKindIdle {
		t.Fatalf("monitor reported idle: %+v", monitor)
	}
	edit(func(live *core.RelayOperationalState) {
		live.BackgroundCommands = nil
		live.ActiveAgentTerminals = []core.ActiveAgentTerminal{{TerminalID: "terminal", StartedAtMs: 900}}
	})
	terminal := firstViewerRow(t, project(operational))
	if terminal.Verdict.OwnIdle || terminal.Activity == "[idle]" || terminal.ActivityDetails == nil || terminal.ActivityDetails.Kind == core.ApiActivityKindIdle {
		t.Fatalf("terminal reported idle: %+v", terminal)
	}
	edit(func(live *core.RelayOperationalState) {
		live.ActiveAgentTerminals = nil
		live.Assessment = &core.TurnAssessment{Status: core.StatusPending}
	})
	pending := firstViewerRow(t, project(operational))
	if pending.Verdict.OwnIdle || pending.Activity != "" || pending.ActivityDetails != nil {
		t.Fatalf("pending reported idle: %+v", pending)
	}
	edit(func(live *core.RelayOperationalState) { live.InferredIdleSinceMs = nil; live.Assessment = nil })
	edit(func(live *core.RelayOperationalState) {
		live.BackgroundCommands = nil
		// IdleFor retains a running execution until the worker reports it idle.
		live.Execution = core.RelayExecutionStateRunning
	})
	if runningPhase := project(operational); firstViewerRow(t, runningPhase).IsIdle {
		t.Fatal("running execution reported idle")
	}
	edit(func(live *core.RelayOperationalState) {
		stepStartedAtMs := int64(1_000)
		live.CurrentStepStartedAtMs = &stepStartedAtMs
	})
	running := firstViewerRow(t, project(operational))
	if running.IsIdle {
		t.Fatal("a current SDK step did not prove work")
	}
	if running.Activity == "[idle]" {
		t.Fatalf("activity = %q, want a running one", running.Activity)
	}
	edit(func(live *core.RelayOperationalState) { live.Execution = core.RelayExecutionStateIdle })
	idleAgain := firstViewerRow(t, project(operational))
	if !idleAgain.IsIdle {
		t.Fatal("the session is not idle again")
	}
	if idleAgain.Activity != "[idle]" {
		t.Fatalf("activity = %q, want [idle]", idleAgain.Activity)
	}
	unknown := firstViewerRow(t, project(map[string]core.SharedSnapshot[core.RelayOperationalState]{}))
	if unknown.IsIdle {
		t.Fatal("a session with no operational state is reported idle")
	}
	if unknown.Activity != "" {
		t.Fatalf("activity = %q, want none", unknown.Activity)
	}
	if unknown.ActivityDetails != nil {
		t.Fatalf("activity details = %+v, want none", unknown.ActivityDetails)
	}
}

// The label measures a worker's times from when its state arrived, whatever the
// worker's clock says and whatever was stored. A worker too old to send its time
// has every time on its own clock, and the label measures from the newest.
func TestTheWebActivityLabelIgnoresTheWorkersClock(t *testing.T) {
	const arrived, day = int64(1_700_000_000_000), int64(86_400_000)
	for _, skew := range []int64{0, 3_600_000, -3_600_000} {
		for _, older := range []bool{false, true} {
			// at is a live time some seconds before the state arrived.
			at := func(ago int64) *int64 {
				ms := arrived - ago*1_000
				if older {
					ms += skew
				}
				return &ms
			}
			idle, running := core.RelayExecutionStateIdle, core.RelayExecutionStateRunning
			for _, c := range []struct {
				want string
				live core.RelayOperationalState
				// storedAhead is how far the stored last activity is ahead of
				// the worker's clock.
				storedAhead int64
			}{
				{"Turn 10m00s  Step 5m00s", core.RelayOperationalState{Execution: running, LastACPActivityAtMs: at(0),
					ActivePrompt: &core.ActiveRelayPrompt{CommandID: "prompt", StartedAtMs: *at(600)}, CurrentStepStartedAtMs: at(300)}, 0},
				// The shell began after the harness was last heard from.
				{"BG 2m00s", core.RelayOperationalState{Execution: idle, LastACPActivityAtMs: at(180),
					ActiveUserShells: []core.ActiveUserShell{{CommandID: "shell", StartedAtMs: at(120)}}}, 0},
				{"BG 2m00s", core.RelayOperationalState{Execution: idle, LastACPActivityAtMs: at(180),
					ActiveUserShells: []core.ActiveUserShell{{CommandID: "shell", StartedAtMs: at(120)}}}, day},
				{"Provider unavailable · retrying in 1m00s", core.RelayOperationalState{Execution: idle,
					CapacityRetry: &core.CapacityRetry{Attempt: 1, RetryAtMs: *at(-60)}}, 0},
				// The background work began after the last stored event.
				{"Provider unavailable · retrying in 0m30s", core.RelayOperationalState{Execution: idle,
					BackgroundCommands: []core.BackgroundCommand{{ID: "task", StartedAtMs: *at(0)}},
					CapacityRetry:      &core.CapacityRetry{Attempt: 1, RetryAtMs: *at(-30)}}, -30_000},
			} {
				if older && c.storedAhead > 0 {
					continue
				}
				c.live.SessionID = "session-1"
				controllerArg := controllerWithProfiles("codex")
				record := phoneSessionS1("session-1", 0)
				record.State = core.SessionStateRunning
				insertSessionFixtureS1(&controllerArg, record, nil)
				stored := arrived + skew + c.storedAhead
				views := viewerTestViews()
				views.sessions = fixtureRuntimeSessionsS1(
					map[string]core.SharedSnapshot[core.RelayOperationalState]{"session-1": core.NewSharedSnapshot(c.live)},
					map[string]wiretypes.RuntimeMaterializedSession{"session-1": {LastActivityAtMs: &stored, Execution: core.MaterializedExecutionStateIdle{}}})
				if !older {
					views.sessions.GetMut("session-1").OperationalArrivedAtMs = at(0)
				}
				row := firstViewerRow(t, viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1))
				if row.Activity != c.want {
					t.Errorf("skew %d ms, older worker %v, stored %d ms ahead: activity = %q, want %q", skew, older, c.storedAhead, row.Activity, c.want)
				}
			}
		}
	}
}

// Hard-won: #1209: losing contact with an idle worker left the cached session looking ready.
func TestDisconnectedWorkerNeverProjectsCachedIdleAsReady(t *testing.T) {
	const id = "session-1"
	controllerArg := controllerWithProfiles("codex")
	record := phoneSessionS1(id, 0)
	record.State = core.SessionStateRunning
	insertSessionFixtureS1(&controllerArg, record, nil)
	snapshot := core.NewRelaySnapshot(id)
	operational := snapshot.OperationalState()
	operational.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
	category := acpschema.SessionConfigOptionCategoryModel
	operational.ConfigOptions = []acpschema.SessionConfigOption{{
		Kind:     acpschema.SessionConfigOptionKindSelect,
		ID:       "model",
		Name:     "Model",
		Category: &category,
		Select: &acpschema.SessionConfigSelect{
			CurrentValue: "sol",
			Options:      []acpschema.SessionConfigSelectOption{{Value: "sol", Name: "Sol"}},
		},
	}}
	lastActivity := int64(7_777)
	sessions := fixtureRuntimeSessionsS1(
		map[string]core.SharedSnapshot[core.RelayOperationalState]{id: core.NewSharedSnapshot(operational)},
		map[string]wiretypes.RuntimeMaterializedSession{
			id: {Execution: core.MaterializedExecutionStateIdle{}, LastActivityAtMs: &lastActivity},
		},
	)
	project := func() server.ViewerSnapshot {
		views := viewerTestViews()
		views.sessions = sessions
		return viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1)
	}
	if !firstViewerRow(t, project()).IsIdle {
		t.Fatal("a connected idle worker is not reported idle")
	}

	view := sessions.GetMut(id)
	view.Connected = false
	view.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "offline"}
	session := firstViewerRow(t, project())
	if session.Verdict.OwnIdle {
		t.Fatal("the verdict of a disconnected worker is idle")
	}
	if session.IsIdle {
		t.Fatal("a disconnected worker is reported idle")
	}
	if session.ChatPhase != server.ViewerChatPhaseIdle {
		t.Fatalf("chat phase = %q, want idle", session.ChatPhase)
	}
	wantState := core.WhileDisconnected(core.MaterializedExecutionStateIdle{}, &lastActivity)
	if session.ActivityState == nil || !reflect.DeepEqual(*session.ActivityState, wantState) {
		t.Fatalf("activity state = %+v, want %+v", session.ActivityState, wantState)
	}
	if session.ActivityDetails != nil {
		t.Fatalf("activity details = %+v, want none", session.ActivityDetails)
	}
	if len(session.ConfigOptions) == 0 || session.ConfigOptions[0].Current == nil || *session.ConfigOptions[0].Current != "sol" {
		t.Fatalf("config options = %+v, want the cached model sol", session.ConfigOptions)
	}
	if session.RelayState == nil || *session.RelayState != server.RelayStateUnreachable {
		t.Fatalf("relay state = %v, want unreachable", session.RelayState)
	}
}

// The relay state the API publishes for a session is the client's reading of
// the same view: a worker the daemon has not attached to yet is connecting,
// and only a recorded failure, or a connection lost after a relay snapshot,
// is unreachable.
func TestViewerRelayStateTellsConnectingFromUnreachable(t *testing.T) {
	const id = "session-1"
	controllerArg := controllerWithProfiles("codex")
	record := phoneSessionS1(id, 0)
	record.State = core.SessionStateRunning
	insertSessionFixtureS1(&controllerArg, record, nil)
	sessions := fixtureRuntimeSessionsS1(nil, map[string]wiretypes.RuntimeMaterializedSession{
		id: {Execution: core.MaterializedExecutionStateIdle{}},
	})
	relayState := func() server.RelayState {
		t.Helper()
		views := viewerTestViews()
		views.sessions = sessions
		session := firstViewerRow(t, viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1))
		if session.RelayState == nil {
			t.Fatal("no relay state for a session with a live view")
		}
		return *session.RelayState
	}
	view := sessions.GetMut(id)
	for _, c := range []struct {
		name        string
		operational bool
		connected   bool
		err         *wiretypes.ViewError
		want        server.RelayState
	}{
		{"before the first attach", false, false, nil, server.RelayStateConnecting},
		{"the daemon's store failed", false, false, &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: "disk I/O error"}, server.RelayStateConnecting},
		{"attached", true, true, nil, server.RelayStateConnected},
		{"lost after attaching", true, false, nil, server.RelayStateUnreachable},
		{"worker refused", false, false, &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "connection refused"}, server.RelayStateUnreachable},
		{"target gone", true, false, &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindTargetMissing, Message: "container gone"}, server.RelayStateTargetMissing},
	} {
		view.Operational = nil
		if c.operational {
			snapshot := core.NewRelaySnapshot(id)
			operational := core.NewSharedSnapshot(snapshot.OperationalState())
			view.Operational = &operational
		}
		view.Connected = c.connected
		view.Error = c.err
		if got := relayState(); got != c.want {
			t.Errorf("%s: relay state = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestReadableSuspendedSessionOffersNeitherReviewNorPush(t *testing.T) {
	ctrl := controllerWithProfiles("codex")
	record := phoneSessionS1("suspended", 0)
	record.State = core.SessionStateStopped
	insertSessionFixtureS1(&ctrl, record, nil)
	views := viewerTestViews()
	views.conversations.Insert(record.ID, conversationPreview{lines: []string{"last reply"}})
	row := firstViewerRow(t, viewerSnapshot(&ctrl, nil, nil, &views, 1))
	if !row.Capabilities.Open || row.Capabilities.StartReview || row.Capabilities.PushBranch {
		t.Fatalf("suspended session with history: %+v", row.Capabilities)
	}
}
