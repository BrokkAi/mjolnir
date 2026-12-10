// Port of the tests of mj-cli/src/dashboard/tests.rs for dashboard.rs's
// startup choice, projection queue, shutdown helpers and loaded state.
//
// The fixtures live in dashboard_rest_support_test.go (restLiveSession,
// skipWhileUnported) and dashboard_populated_test.go (populatedDashboard).

package cli

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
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

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

func TestStartupNeverPicksASessionWhoseTargetFailed(t *testing.T) {
	failed := restLiveSession("failed", "2026-08-03T00:00:00Z")
	failed.State = core.SessionStateError
	healthy := restLiveSession("healthy", "2026-08-01T00:00:00Z")
	activity := func(id string) (uint64, bool) {
		switch id {
		case "failed":
			return 300, true
		case "healthy":
			return 100, true
		}
		return 0, false
	}
	// The failed session is newer and busier, and still not the pick.
	got := startupSessionChoice(stringPointer(core.DefaultWorkspaceID), []*core.SessionRecord{&failed, &healthy}, activity)
	if got == nil || *got != "healthy" {
		t.Fatalf("pick = %v, want healthy", got)
	}
	if got := startupSessionChoice(stringPointer(core.DefaultWorkspaceID), []*core.SessionRecord{&failed}, activity); got != nil {
		t.Fatalf("pick = %q, want none", *got)
	}
}

func TestStartupActivityInAnotherWorkspaceCannotReplaceTheOpenedWorkspace(t *testing.T) {
	local := restLiveSession("local", "2026-08-01T00:00:00Z")
	foreign := restLiveSession("foreign", "2026-08-03T00:00:00Z")
	foreign.WorkspaceID = "another-workspace"
	state := core.NewStateState()
	state.Sessions.Insert(local.ID, local)
	state.Sessions.Insert(foreign.ID, foreign)
	dashboard := tui.NewDashboardState(core.DefaultConfig(), state, map[string]wiretypes.ProfileQuota{})
	dashboard.SetActiveWorkspace(stringPointer(local.WorkspaceID))
	var active *string
	if workspaceID, ok := dashboard.ActiveWorkspaceID(); ok {
		active = &workspaceID
	}
	got := startupSessionChoice(active, slices.Collect(dashboard.StartupSessions()), func(id string) (uint64, bool) {
		if id == "foreign" {
			return 10_000, true
		}
		return 1, true
	})
	if got == nil || *got != local.ID {
		t.Fatalf("pick = %v, want %q", got, local.ID)
	}
}

// With no activity recorded — nothing stored yet, or every read failed —
// every session ranks equal on the first key, so the newest one wins.
func TestStartupFallsBackToTheNewestCreationThenTheLargerID(t *testing.T) {
	none := func(string) (uint64, bool) { return 0, false }
	sessions := []core.SessionRecord{
		restLiveSession("session-a", "2026-08-01T00:00:00Z"),
		restLiveSession("session-b", "2026-08-03T00:00:00Z"),
		restLiveSession("session-c", "2026-08-02T00:00:00Z"),
	}
	pointers := func(records []core.SessionRecord) []*core.SessionRecord {
		out := make([]*core.SessionRecord, len(records))
		for index := range records {
			out[index] = &records[index]
		}
		return out
	}
	workspace := stringPointer(core.DefaultWorkspaceID)
	if got := startupSessionChoice(workspace, pointers(sessions), none); got == nil || *got != "session-b" {
		t.Fatalf("pick = %v, want session-b", got)
	}

	// A tie on creation time too still resolves the same way on every
	// run, rather than following the iteration order.
	tied := []core.SessionRecord{
		restLiveSession("session-a", "2026-08-01T00:00:00Z"),
		restLiveSession("session-z", "2026-08-01T00:00:00Z"),
	}
	if got := startupSessionChoice(workspace, pointers(tied), none); got == nil || *got != "session-z" {
		t.Fatalf("pick = %v, want session-z", got)
	}
	reversed := pointers(tied)
	slices.Reverse(reversed)
	if got := startupSessionChoice(workspace, reversed, none); got == nil || *got != "session-z" {
		t.Fatalf("reversed pick = %v, want session-z", got)
	}
}

// The pick waits for the summaries it compares, but not for ever, and it
// only ever fires once.
func TestTheStartupPickWaitsForItsSummariesThenGivesUp(t *testing.T) {
	start := time.Now()
	startup := beginStartupSession([]string{"session-a", "session-b"}, start)

	if startup.ready(start) {
		t.Fatal("both summaries are still pending")
	}
	startup.summaryArrived("session-a")
	if startup.ready(start) {
		t.Fatal("one summary is still pending")
	}
	startup.summaryArrived("session-b")
	if !startup.ready(start) {
		t.Fatal("every summary has arrived")
	}
	if startup.ready(start) {
		t.Fatal("the choice is made only once")
	}

	// A summary that never comes back stops holding the surface up.
	stalled := beginStartupSession([]string{"session-a"}, start)
	if stalled.ready(start) {
		t.Fatal("the summary is still pending")
	}
	if !stalled.ready(start.Add(startupSessionWait)) {
		t.Fatal("the wait has run out")
	}
}

// Automatic attachments wait for startup to restore the saved arrangement
// or choose a fresh conversation. User input cancels that choice and lets
// attachment reconciliation follow the user's assignments immediately.
func TestThePickHoldsTheAutomaticFollowBackUntilItHasRun(t *testing.T) {
	start := time.Now()
	startup := beginStartupSession([]string{"session-a"}, start)

	if !startup.pickPending() {
		t.Fatal("the pick has still to run")
	}
	startup.summaryArrived("session-a")
	if !startup.pickPending() {
		t.Fatal("the pick has still to run")
	}
	if !startup.ready(start) {
		t.Fatal("the pick is ready")
	}
	if startup.pickPending() {
		t.Fatal("the pick has run")
	}

	// A user who acts first takes the choice, and the follow resumes at once.
	acted := beginStartupSession([]string{"session-a"}, start)
	acted.cancel()
	if acted.pickPending() {
		t.Fatal("the user took the choice")
	}

	// An empty workspace has nothing to wait for.
	empty := beginStartupSession(nil, start)
	if empty.pickPending() {
		t.Fatal("an empty workspace has nothing to wait for")
	}
}

// The user acting is the strongest signal there is about which
// conversation they want, so it takes the choice away.
func TestAUserWhoActsFirstKeepsTheChoice(t *testing.T) {
	start := time.Now()
	startup := beginStartupSession([]string{"session-a"}, start)

	startup.cancel()
	startup.summaryArrived("session-a")
	if startup.ready(start) {
		t.Fatal("the user's choice must not be overridden")
	}
	if startup.ready(start.Add(startupSessionWait * 10)) {
		t.Fatal("the user's choice must not be overridden later")
	}
}

func TestMaterializedProjectionsAreSingleFlightAndCoalesceToTheLatestSnapshot(t *testing.T) {
	inFlight := map[string]struct{}{}
	pending := map[string]queuedMaterializedProjection{}
	session := func(ordinal uint64) materializedProjection {
		materialized := core.MaterializedSessionEmpty("session-1")
		materialized.AppliedEventOrdinal = ordinal
		return materializedProjectionFromSession(materialized)
	}

	if enqueueMaterializedProjection(inFlight, pending, session(1), 0) == nil {
		t.Fatal("the first projection starts at once")
	}
	if enqueueMaterializedProjection(inFlight, pending, session(2), 1) != nil {
		t.Fatal("a second projection waits behind the first")
	}
	if enqueueMaterializedProjection(inFlight, pending, session(3), 2) != nil {
		t.Fatal("a third projection waits behind the first")
	}
	if enqueueMaterializedProjection(inFlight, pending, session(2), 1) != nil {
		t.Fatal("a stale projection waits behind the first")
	}

	queued, ok := pending["session-1"]
	if !ok {
		t.Fatal("no projection is waiting")
	}
	delete(pending, "session-1")
	if got := queued.projection.materialized.AppliedEventOrdinal; got != 3 {
		t.Fatalf("queued applied ordinal = %d, want 3", got)
	}
	if queued.viewedThroughEventOrdinal != 2 {
		t.Fatalf("receipt = %d, want 2", queued.viewedThroughEventOrdinal)
	}
	if want := map[string]struct{}{"session-1": {}}; !maps.Equal(inFlight, want) {
		t.Fatalf("in flight = %v, want %v", inFlight, want)
	}
}

// Hard-won: b54b2449a8: Jev detected prose questions but the terminal discarded its assessment.
func TestAProseQuestionSurvivesWorkerPollingAndBackgroundProjection(t *testing.T) {
	materialized := core.MaterializedSessionEmpty("session-1")
	materialized.AppliedEventOrdinal = 4
	acceptedOrdinal, turnStartPosition := uint64(1), uint64(2)
	materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:         "prompt-1",
		AcceptedOrdinal:   &acceptedOrdinal,
		TurnStartPosition: &turnStartPosition,
		CompletedOrdinal:  3,
		CompletedAtMs:     1000,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
	}
	latestContentEventOrdinal := uint64(2)
	materialized.Transcript = append(materialized.Transcript, &core.TranscriptItem{
		StableID:                  "reply-1",
		Position:                  2,
		LatestContentEventOrdinal: &latestContentEventOrdinal,
		CreatedAtMs:               1000,
		LastChangedAtMs:           1000,
		Body: core.TranscriptBodyAgent{
			Chunks:    []json.RawMessage{json.RawMessage(`{"content":{"text":"Waiting on you to choose the deployment target.","type":"text"}}`)},
			Streaming: false,
		},
	})
	// cloneMaterialized is Rust's `materialized.clone()`: the transcript is
	// its own slice, so appending to one copy cannot reach the other.
	cloneMaterialized := func(session core.MaterializedSession) core.MaterializedSession {
		session.Transcript = slices.Clone(session.Transcript)
		return session
	}
	assessment := core.TurnAssessmentPending("prompt-1", 3, 1000, core.CompletionEvidence{StopReason: "EndTurn"})
	assessment.Status = core.StatusAssessed
	awaitInput := core.AssessmentActionAwaitInput
	assessment.Action = &awaitInput

	dashboard := populatedDashboard()
	relay := core.NewRelaySnapshot("session-1")
	shared := assessment
	relay.Assessment = &shared
	snapshot := core.ManagedSessionSnapshot{
		Window:       core.ProjectionWindowOf(&materialized),
		Materialized: cloneMaterialized(materialized),
		Operational:  core.NewSharedSnapshot(relay.OperationalState()),
	}
	projection := applyWorkerPollUpdate(dashboard, sessionruntime.SessionManagerUpdateFromView("session-1", client.ManagedSessionView{
		Snapshot:             &snapshot,
		Connected:            true,
		ConnectionGeneration: 1,
	}))
	if projection == nil {
		t.Fatal("worker projection")
	}
	// Completion reaches the UI before Jev's answer. The later publication
	// can queue behind that first projection without losing its assessment.
	beforeAssessment := cloneMaterialized(materialized)
	beforeAssessment.AppliedEventOrdinal = 3
	dashboard.ApplyMaterializedSession(&beforeAssessment)
	if dashboard.AttentionLevel("session-1") == tui.AttentionLevelWaiting {
		t.Fatal("completion alone must not show a question")
	}
	inFlight := map[string]struct{}{}
	pending := map[string]queuedMaterializedProjection{}
	if enqueueMaterializedProjection(inFlight, pending, materializedProjectionFromSession(beforeAssessment), 0) == nil {
		t.Fatal("the first projection starts at once")
	}
	if enqueueMaterializedProjection(inFlight, pending, *projection, 0) != nil {
		t.Fatal("the assessed projection queues behind it")
	}
	queued, ok := pending["session-1"]
	if !ok {
		t.Fatal("the assessed projection is queued")
	}
	delete(pending, "session-1")
	updates := async.NewUnbounded[dashboardIoUpdate]()
	skipWhileUnported(t, "spawn_materialized_session_projection (cli-io, dashboard/io/spawn.rs)", func() {
		spawnMaterializedSessionProjection(queued.projection, 0, tui.MaterializedProjectionCache{}, updates, make(chan struct{}, 1))
	})
	waitContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	received, ok := updates.Recv(waitContext)
	if !ok {
		t.Fatal("no background projection arrived within 10 seconds")
	}
	update, ok := received.(dashboardIoUpdateMaterializedSessionProjection)
	if !ok {
		t.Fatalf("expected a background projection, got %T", received)
	}
	if update.err != nil {
		t.Fatalf("projection: %v", update.err)
	}
	if !dashboard.ApplyPreparedMaterializedSession(*update.detail) {
		t.Fatal("the prepared projection was not applied")
	}
	dashboard.SetSessionAttentionFor("session-1", core.SessionAttentionNeedsInput)
	if dashboard.AttentionLevel("session-1") != tui.AttentionLevelWaiting {
		t.Fatal("the question must show as waiting")
	}
	buffer := uv.NewBuffer(140, 25)
	tui.RenderCombined(chat.NewFrame(buffer), dashboard, map[string]*chat.ActiveChat{}, map[tui.PaneId]string{}, false)
	marker := false
	for y := range buffer.Height() {
		for x := range buffer.Width() {
			if cell := buffer.CellAt(x, y); cell != nil && cell.Content == "?" {
				marker = true
			}
		}
	}
	if !marker {
		t.Fatal("the rendered dashboard must show the question marker")
	}

	// A verdict for a different completion or one already superseded cannot
	// revive a question, even if its old action was AwaitInput.
	for _, status := range []core.Status{core.StatusConsumed, core.StatusSuperseded} {
		dashboard.SetSessionAttentionFor("session-1", core.SessionAttentionIdle)
		stale := assessment
		stale.Status = status
		prepared := tui.PreparedMaterializedSessionDetailFromAssessedMaterialized(cloneMaterialized(materialized), &stale, 0, tui.MaterializedProjectionCache{})
		dashboard.ApplyPreparedMaterializedSession(prepared)
		if dashboard.AttentionLevel("session-1") == tui.AttentionLevelWaiting {
			t.Fatalf("a %v verdict revived the question", status)
		}
	}
	for _, other := range []struct {
		id      string
		ordinal uint64
	}{{"another-turn", 3}, {"prompt-1", 2}} {
		stale := assessment
		stale.TurnID = other.id
		stale.CompletedOrdinal = other.ordinal
		prepared := tui.PreparedMaterializedSessionDetailFromAssessedMaterialized(cloneMaterialized(materialized), &stale, 0, tui.MaterializedProjectionCache{})
		dashboard.ApplyPreparedMaterializedSession(prepared)
		if dashboard.AttentionLevel("session-1") == tui.AttentionLevelWaiting {
			t.Fatalf("a verdict for %s at %d revived the question", other.id, other.ordinal)
		}
	}
	// Sending a response clears the question before the next turn starts.
	materialized.AppliedEventOrdinal = 5
	materialized.Transcript = append(materialized.Transcript, &core.TranscriptItem{
		StableID:        "answer",
		Position:        5,
		CreatedAtMs:     2000,
		LastChangedAtMs: 2000,
		Body: core.TranscriptBodyUser{
			Content: []json.RawMessage{json.RawMessage(`{"text":"Use staging.","type":"text"}`)},
		},
	})
	prepared := tui.PreparedMaterializedSessionDetailFromAssessedMaterialized(cloneMaterialized(materialized), &assessment, 0, tui.MaterializedProjectionCache{})
	dashboard.ApplyPreparedMaterializedSession(prepared)
	if dashboard.AttentionLevel("session-1") == tui.AttentionLevelWaiting {
		t.Fatal("sending a response must clear the question")
	}
	// An older projection arriving afterwards cannot restore the indicator.
	materialized.AppliedEventOrdinal = 4
	materialized.Transcript = materialized.Transcript[:len(materialized.Transcript)-1]
	delayed := tui.PreparedMaterializedSessionDetailFromAssessedMaterialized(materialized, &assessment, 0, tui.MaterializedProjectionCache{})
	if dashboard.ApplyPreparedMaterializedSession(delayed) {
		t.Fatal("a delayed projection must be refused")
	}
	if dashboard.AttentionLevel("session-1") == tui.AttentionLevelWaiting {
		t.Fatal("a delayed projection restored the indicator")
	}
}

func TestCriticalOperationsHoldShutdownUntilTheirGuardsDrop(t *testing.T) {
	tracker, generation := client.NewCriticalOperationTracker()
	changed := daemonfeed.NewWatchSource(generation)
	first := tracker.Begin("saving draft for 01234567")
	second := tracker.Begin("stopping session 89abcdef")

	if got := len(tracker.Blockers()); got != 2 {
		t.Fatalf("blockers = %d, want 2", got)
	}
	notice := shutdownWaitNotice(tracker.Blockers())
	if notice == nil || *notice != "Waiting for 2 operations to complete before exiting" {
		t.Fatalf("notice = %v", notice)
	}
	if _, ok := changed.PollNow(); !ok {
		t.Fatal("beginning an operation must signal the watch")
	}

	first.Release()
	notice = shutdownWaitNotice(tracker.Blockers())
	if notice == nil || *notice != "Waiting for stopping session 89abcdef to complete before exiting" {
		t.Fatalf("notice = %v", notice)
	}
	second.Release()
	if notice := shutdownWaitNotice(tracker.Blockers()); notice != nil {
		t.Fatalf("notice = %q, want none", *notice)
	}
}

func TestShutdownPersistenceBoundsASilentAcknowledgement(t *testing.T) {
	deadline := time.Now().Add(20 * time.Millisecond)
	var saved, silent error
	var finished sync.WaitGroup
	finished.Add(2)
	go func() {
		defer finished.Done()
		saved = finishShutdownSave("layout", deadline, func(context.Context) error { return nil })
	}()
	go func() {
		defer finished.Done()
		// Rust's std::future::pending(): the save never answers by itself.
		silent = finishShutdownSave("last workspace", deadline, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	finished.Wait()
	if saved != nil {
		t.Fatalf("the acknowledged save failed: %v", saved)
	}
	if silent == nil {
		t.Fatal("a silent save must time out")
	}
	message := silent.Error()
	if !strings.Contains(message, "last workspace") {
		t.Fatalf("message %q does not name the save", message)
	}
	if !strings.Contains(message, "may still complete") {
		t.Fatalf("message %q does not report uncertain durability", message)
	}
}

// The daemon's remembered provider Oracle choice must reach the new-session
// draft from the startup snapshot and from every later runtime update.
func TestRememberedOracleChoiceReachesTheNewSessionDraftFromStartupAndUpdates(t *testing.T) {
	// The wizard draft reads exactly this accessor's data (`State::last_oracle_choices`).
	key, ok := core.QuotaProviderOpenAI{}.LaunchPreferenceKey()
	if !ok {
		t.Fatal("OpenAI has a launch preference key")
	}
	draftOracle := func(state *core.StateState) bool {
		choice, remembered := state.RememberedOracleChoiceFor("codex-2", &key)
		return !remembered || choice
	}
	// Apply takes the maps, as Rust's takes the value; Rust's callers clone.
	cloned := func(preferences core.LaunchPreferences) core.LaunchPreferences {
		return core.LaunchPreferences{
			LastSubagentPolicies: maps.Clone(preferences.LastSubagentPolicies),
			LastOracleChoices:    maps.Clone(preferences.LastOracleChoices),
		}
	}
	daemonState := core.NewStateState()
	daemonState.LastOracleChoices[key] = false
	// The feed's wire shape keeps one key per preference.
	encoded, err := json.Marshal(wiretypes.RuntimeMetadata{LaunchPreferences: daemonState.LaunchPreferences()})
	if err != nil {
		t.Fatalf("encode the runtime metadata: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatalf("decode the wire value: %v", err)
	}
	choices, ok := wire["last_oracle_choices"].(map[string]any)
	if !ok || choices[key] != false {
		t.Fatalf("wire last_oracle_choices = %v, want %q false", wire["last_oracle_choices"], key)
	}
	if _, isObject := wire["last_subagent_policies"].(map[string]any); !isObject {
		t.Fatalf("wire last_subagent_policies = %v, want an object", wire["last_subagent_policies"])
	}
	var metadata wiretypes.RuntimeMetadata
	if err := json.Unmarshal(encoded, &metadata); err != nil {
		t.Fatalf("decode the runtime metadata: %v", err)
	}

	loaded := loadedDashboardFromDaemon("workspace", "client", []core.WorkspaceRecord{}, client.DashboardStartup{
		Runtime: wiretypes.RuntimeBootstrap{
			Cursor: wiretypes.RuntimeCursor{AlertSequence: 0, Incarnation: "test", Sequence: 0},
			Projection: wiretypes.RuntimeProjection{
				Metadata: metadata,
			},
		},
	})
	state := loaded.controller.State
	if draftOracle(&state) {
		t.Fatal("startup keeps the saved choice")
	}

	// An update that changes only another preference leaves the choice alone.
	update := daemonState.LaunchPreferences()
	update.LastSubagentPolicies[key] = core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	if !state.ApplyLaunchPreferences(cloned(update)) {
		t.Fatal("a changed policy was not applied")
	}
	if draftOracle(&state) {
		t.Fatal("the choice was lost by an unrelated update")
	}
	if state.ApplyLaunchPreferences(cloned(update)) {
		t.Fatal("unchanged")
	}

	// A later choice replaces it.
	clear(update.LastOracleChoices)
	if !state.ApplyLaunchPreferences(cloned(update)) {
		t.Fatal("a cleared choice was not applied")
	}
	if !draftOracle(&state) {
		t.Fatal("the cleared choice must default to enabled")
	}
}

func TestHandleInputBatchPureMotionAndNonMotionCoalescing(t *testing.T) {
	dashboard := populatedDashboard()
	dashboard.ShowPriority()
	buffer := uv.NewBuffer(120, 30)
	tui.RenderCombined(chat.NewFrame(buffer), dashboard, map[string]*chat.ActiveChat{}, map[tui.PaneId]string{}, false)

	events := make(chan terminalEvent, 8)
	ctx := &dashboardContext{
		dashboard: dashboard,
		chats:     map[string]*chat.ActiveChat{},
		events:    events,
		selection: chat.NewSelectionState(),
		autoAfk:   &autoAfkReporter{},
	}

	// Unconsumed pure pointer motions coalesce and report needsFrame=false.
	events <- terminalEvent{msg: tea.MouseMotionMsg{X: 10, Y: 10, Button: tea.MouseNone}}
	events <- terminalEvent{msg: tea.MouseMotionMsg{X: 11, Y: 10, Button: tea.MouseNone}}
	var action tui.DashboardAction = tui.DashboardActionNone{}
	var chatOutcome chat.ChatEventOutcome = chat.ChatEventOutcomeNone{}
	needsFrame, err := ctx.handleInputBatch(tea.MouseMotionMsg{X: 9, Y: 10, Button: tea.MouseNone}, &action, &chatOutcome)
	if err != nil {
		t.Fatalf("handleInputBatch(pure motion): %v", err)
	}
	if needsFrame {
		t.Fatal("unconsumed pure pointer motion must not request an urgent frame")
	}

	// A non-motion event queued behind a pure pointer motion must report needsFrame=true.
	events <- terminalEvent{msg: tea.KeyPressMsg{Code: tea.KeyTab}}
	action = tui.DashboardActionNone{}
	chatOutcome = chat.ChatEventOutcomeNone{}
	needsFrame, err = ctx.handleInputBatch(tea.MouseMotionMsg{X: 12, Y: 10, Button: tea.MouseNone}, &action, &chatOutcome)
	if err != nil {
		t.Fatalf("handleInputBatch(motion + key): %v", err)
	}
	if !needsFrame {
		t.Fatal("non-motion event coalesced behind pure motion must request an urgent frame")
	}
}

type stubBatchConsole struct {
	uv.Console
	cols, rows int
}

func (c stubBatchConsole) GetSize() (int, int, error) { return c.cols, c.rows, nil }
func (c stubBatchConsole) Writer() io.Writer          { return io.Discard }

func TestHandleInputBatchPreservesMotionCancellingArmedControl(t *testing.T) {
	dashboard := populatedDashboard()
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(tui.PriorityTabActivity)
	guard := &terminalGuard{console: stubBatchConsole{cols: 120, rows: 30}}
	guard.renderer = uv.NewTerminalRenderer(&guard.pending, nil)
	guard.resize(120, 30)
	if err := guard.draw(func(frame *chat.Frame) {
		tui.RenderCombined(frame, dashboard, map[string]*chat.ActiveChat{}, map[tui.PaneId]string{}, false)
	}); err != nil {
		t.Fatalf("initial draw: %v", err)
	}
	buffer := guard.frame

	// Locate the "Decisions" tab chip cell column on the rendered Priority border.
	var tabX, tabY int
	found := false
	const target = "Decisions"
	for y := range buffer.Height() {
		for x := 0; x+len(target) <= buffer.Width(); x++ {
			match := true
			for offset := range len(target) {
				cell := buffer.CellAt(x+offset, y)
				if cell == nil || cell.Content != string(target[offset]) {
					match = false
					break
				}
			}
			if match {
				tabX, tabY = x+1, y
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		t.Fatal("could not locate Decisions tab chip in rendered buffer")
	}

	events := make(chan terminalEvent, 8)
	ctx := &dashboardContext{
		dashboard: dashboard,
		chats:     map[string]*chat.ActiveChat{},
		events:    events,
		selection: chat.NewSelectionState(),
		autoAfk:   &autoAfkReporter{},
		notices:   chat.NewNotices(),
		terminal:  guard,
	}

	// Press the Decisions tab chip to arm it, then queue off-target MouseNone
	// motion followed by a release back on the chip inside one batch: the
	// off-target motion enters the batching pull loop while the pointer is
	// captured and must NOT be coalesced away.
	var action tui.DashboardAction = tui.DashboardActionNone{}
	var chatOutcome chat.ChatEventOutcome = chat.ChatEventOutcomeNone{}
	if _, err := ctx.handleInputBatch(tea.MouseClickMsg{X: tabX, Y: tabY, Button: tea.MouseLeft}, &action, &chatOutcome); err != nil {
		t.Fatalf("arm click: %v", err)
	}
	if !dashboard.ComponentPointerCaptured() || !ctx.pointerCaptured() {
		t.Fatal("expected press on Decisions chip to capture dashboard pointer")
	}
	events <- terminalEvent{msg: tea.MouseMotionMsg{X: 0, Y: 0, Button: tea.MouseNone}}
	events <- terminalEvent{msg: tea.MouseReleaseMsg{X: tabX, Y: tabY, Button: tea.MouseLeft}}
	action = tui.DashboardActionNone{}
	chatOutcome = chat.ChatEventOutcomeNone{}
	if _, err := ctx.handleInputBatch(tea.MouseMotionMsg{X: tabX, Y: tabY, Button: tea.MouseNone}, &action, &chatOutcome); err != nil {
		t.Fatalf("on-target motion + off-target motion + release: %v", err)
	}
	if dashboard.PriorityTab() != tui.PriorityTabActivity {
		t.Fatalf("Priority tab switched to %v despite off-target MouseNone motion cancelling the press", dashboard.PriorityTab())
	}
}

func TestHandleInputBatchClampsPriorityWheelAcrossDirectionReversal(t *testing.T) {
	dashboard := populatedDashboard()
	// Populate enough multi-line Decision Cards so Priority overflows a 30-row terminal.
	var cards []core.DecisionCard
	for index := range 12 {
		id := "dec_" + string(rune('a'+index))
		cards = append(cards, core.DecisionCard{
			DecisionID:  id,
			SessionID:   "session-1",
			Status:      core.DecisionCardStatusOpen,
			CreatedAtMs: int64(1000 + index),
			Headline:    "Decision headline " + id,
			Summary:     "Line 1\nLine 2\nLine 3\nLine 4",
			Options: []core.DecisionOption{
				{ID: "opt1", Label: "Option 1", Consequence: "First path"},
				{ID: "opt2", Label: "Option 2", Consequence: "Second path"},
			},
		})
	}
	dashboard.SetDecisionCards(cards)
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(tui.PriorityTabDecisions)

	guard := &terminalGuard{console: stubBatchConsole{cols: 120, rows: 30}}
	guard.renderer = uv.NewTerminalRenderer(&guard.pending, nil)
	guard.resize(120, 30)
	events := make(chan terminalEvent, 8)
	ctx := &dashboardContext{
		dashboard: dashboard,
		chats:     map[string]*chat.ActiveChat{},
		events:    events,
		selection: chat.NewSelectionState(),
		autoAfk:   &autoAfkReporter{},
		notices:   chat.NewNotices(),
		terminal:  guard,
	}
	if err := ctx.draw(); err != nil {
		t.Fatalf("initial draw: %v", err)
	}

	// Scroll to the bottom of Priority by issuing a large burst of downward wheel notches.
	wheelX, wheelY := 90, 15
	for range 200 {
		dashboard.HandleMouse(tea.MouseWheelMsg{X: wheelX, Y: wheelY, Button: tea.MouseWheelDown})
	}
	if err := ctx.draw(); err != nil {
		t.Fatalf("bottom draw: %v", err)
	}
	bottomLines := make([]string, guard.frame.Height())
	for y := range guard.frame.Height() {
		var row strings.Builder
		for x := range guard.frame.Width() {
			if cell := guard.frame.CellAt(x, y); cell != nil && cell.Content != "" {
				row.WriteString(cell.Content)
			} else {
				row.WriteByte(' ')
			}
		}
		bottomLines[y] = row.String()
	}

	// At the bottom, queue one downward notch followed by one upward notch in the
	// same batch: the downward notch must settle/clamp at the bottom rather than
	// overshooting and cancelling the upward notch.
	events <- terminalEvent{msg: tea.MouseWheelMsg{X: wheelX, Y: wheelY, Button: tea.MouseWheelUp}}
	var action tui.DashboardAction = tui.DashboardActionNone{}
	var chatOutcome chat.ChatEventOutcome = chat.ChatEventOutcomeNone{}
	if _, err := ctx.handleInputBatch(tea.MouseWheelMsg{X: wheelX, Y: wheelY, Button: tea.MouseWheelDown}, &action, &chatOutcome); err != nil {
		t.Fatalf("handleInputBatch(down + up at bottom): %v", err)
	}
	if err := ctx.draw(); err != nil {
		t.Fatalf("final draw: %v", err)
	}
	afterLines := make([]string, guard.frame.Height())
	for y := range guard.frame.Height() {
		var row strings.Builder
		for x := range guard.frame.Width() {
			if cell := guard.frame.CellAt(x, y); cell != nil && cell.Content != "" {
				row.WriteString(cell.Content)
			} else {
				row.WriteByte(' ')
			}
		}
		afterLines[y] = row.String()
	}
	if slices.Equal(bottomLines, afterLines) {
		t.Fatal("queued MouseWheelDown + MouseWheelUp at bottom left Priority pinned at the bottom instead of moving up")
	}
}
