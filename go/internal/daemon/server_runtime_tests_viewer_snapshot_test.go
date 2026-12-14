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
	"github.com/BrokkAi/mjolnir/go/internal/store"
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

func TestPhoneSnapshotProjectsCapabilityGatedAndAgentCommandsWithProvenance(t *testing.T) {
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
		"session-1": {LastActivityAtMs: &lastActivity, LastAgentTextAtMs: &lastText, Execution: core.MaterializedExecutionStateIdle{}},
	}
	project := func(operational map[string]core.SharedSnapshot[core.RelayOperationalState]) server.ViewerSnapshot {
		views := viewerTestViews()
		views.sessions = fixtureRuntimeSessionsS1(operational, materializedActivity)
		return viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1)
	}
	snapshot := project(operational)
	session := firstViewerRow(t, snapshot)

	if session.DisplayLocation != "podman" {
		t.Fatalf("display location = %q, want podman", session.DisplayLocation)
	}
	if session.LastActivityAtMs == nil || *session.LastActivityAtMs != 7_777 {
		t.Fatalf("last activity = %v, want 7777", session.LastActivityAtMs)
	}
	if session.LastAgentTextAtMs == nil || *session.LastAgentTextAtMs != 6_000 {
		t.Fatalf("last agent text = %v, want 6000", session.LastAgentTextAtMs)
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
		live.BackgroundCommands = nil
		// A phase flag alone can be stale; a current SDK step proves work.
		live.Execution = core.RelayExecutionStateRunning
	})
	if staleRunning := project(operational); !firstViewerRow(t, staleRunning).IsIdle {
		t.Fatal("a stale running phase flag alone made the session busy")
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

// Hard-won: #1209: losing contact with an idle worker left the cached session looking ready.
func TestDisconnectedWorkerNeverProjectsCachedIdleAsReady(t *testing.T) {
	const id = "session-1"
	controllerArg := controllerWithProfiles("codex")
	record := phoneSessionS1(id, 0)
	record.State = core.SessionStateRunning
	insertSessionFixtureS1(&controllerArg, record, nil)
	snapshot := core.NewRelaySnapshot(id)
	operational := snapshot.OperationalState()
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
	if session.Verdict.Idle {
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

func TestPhoneSnapshotParkedTopLevelCapabilities(t *testing.T) {
	controllerArg := controllerWithProfiles("codex")
	parent := phoneSessionS1("parent", 0)
	parent.State = core.SessionStateParked
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: "/worker/parent"}
	insertSessionFixtureS1(&controllerArg, parent, nil)
	child := phoneSessionS1("child", 0)
	child.State = core.SessionStateParked
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: "/worker/child"}
	insertSessionFixtureS1(&controllerArg, child, &parent.ID)
	controllerArg.State.Subagents.Insert(child.ID, core.SubagentMetadata{Kind: core.SubagentKindWorker, ChildSessionID: child.ID, ParentSessionID: parent.ID})
	views := viewerTestViews()
	snapshot := viewerSnapshot(&controllerArg, nil, map[string]wiretypes.ProfileQuota{}, &views, 1)
	for session := range snapshot.Sessions.Iter() {
		switch session.ID {
		case parent.ID:
			if !session.Capabilities.Prompt || !session.Capabilities.RunShell || !session.Capabilities.Open || session.Capabilities.Resume {
				t.Fatalf("top-level capabilities = %+v", session.Capabilities)
			}
		case child.ID:
			if session.Capabilities.Prompt || session.Capabilities.RunShell {
				t.Fatalf("child capabilities = %+v", session.Capabilities)
			}
		}
	}
}

func TestParkedTopLevelViewerRetainsImageCapability(t *testing.T) {
	controllerArg := controllerWithProfiles("codex")
	record := phoneSessionS1("session-1", 0)
	record.State = core.SessionStateParked
	insertSessionFixtureS1(&controllerArg, record, nil)
	for _, supported := range []bool{true, false} {
		runtime := attnRuntime()
		runtime.Metadata.Config = core.NewSharedSnapshot(controllerArg.Config)
		runtime.Records = controllerArg.State.Sessions
		session := core.MaterializedSessionEmpty(record.ID)
		session.Configuration.PromptImagesSupported = &supported
		runtime.Transcripts.Insert(record.ID, attnTail(&session, 0))
		snapshot := turnStatusCorpusViewer(&runtime, &store.CommittedState{State: controllerArg.State})
		if got := firstViewerRow(t, snapshot).PromptImagesSupported; got != supported {
			t.Fatalf("supported=%v, got %v", supported, got)
		}
	}
}
