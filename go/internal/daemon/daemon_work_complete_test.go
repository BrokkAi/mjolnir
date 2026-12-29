package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestWorkCompleteStampEligibility(t *testing.T) {
	var projection wiretypes.RuntimeProjection
	verdInsertRunningSession(&projection, "s")
	projection.Verdicts.Insert("s", wiretypes.SessionVerdict{SubtreeIdle: true})
	notices := map[string]core.WorkCompleteNotice{"s": {EpisodeID: "episode"}}
	stampWorkComplete(&projection, notices)
	if got := verdictOf(t, &projection, "s").WorkComplete; got == nil || !got.CanIgnore || got.EpisodeID != "episode" {
		t.Fatalf("notice = %+v", got)
	}
	projection.Records.GetMut("s").State = core.SessionStateParked
	projection.Sessions.Remove("s")
	stampWorkComplete(&projection, notices)
	var history runtimeHistory
	history.projectPriority(&projection, &core.ActivityFeed{Entries: liveActivity(&projection)}, nil)
	if len(projection.PriorityNotifications.Items) != 1 || len(projection.PriorityActivity.Items) != 1 || projection.PriorityActivity.Items[0].Historical || !projection.PriorityNotifications.Items[0].Actions.AckWorkOnOpen {
		t.Fatalf("parked Work Complete: %+v %+v", projection.PriorityNotifications, projection.PriorityActivity)
	}
	projection.Metadata.SessionAttention.Insert("s", core.SessionAttentionNeedsInput)
	stampWorkComplete(&projection, notices)
	if got := verdictOf(t, &projection, "s").WorkComplete; got != nil {
		t.Fatalf("question must hide notice: %+v", got)
	}
	projection.Metadata.SessionAttention.Insert("s", core.SessionAttentionIdle)
	v := verdictOf(t, &projection, "s")
	v.SubtreeIdle = false
	projection.Verdicts.Insert("s", v)
	stampWorkComplete(&projection, notices)
	if got := verdictOf(t, &projection, "s").WorkComplete; got != nil {
		t.Fatalf("busy must hide notice: %+v", got)
	}
}

func TestWorkCompleteMovePreservesOnlyOpenEpisode(t *testing.T) {
	var p wiretypes.RuntimeProjection
	p.Records.Insert("s", core.SessionRecord{ID: "s", State: core.SessionStateStopped})
	p.Moves.Insert("s", core.MoveOperation{})
	rows := map[string]store.WorkCompleteRow{"s": {SessionID: "s", State: store.WorkCompleteStateOpen, EpisodeID: "episode"}}
	if mutations, _ := workCompleteTransitions(&p, rows, 1, nil, nil); len(mutations) != 0 {
		t.Fatalf("open episode changed during move: %+v", mutations)
	}
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateArmed}
	if mutations, _ := workCompleteTransitions(&p, rows, 2, nil, nil); len(mutations) != 1 || mutations[0].Row.State != store.WorkCompleteStateDismissed {
		t.Fatalf("armed episode was not reset: %+v", mutations)
	}
	var stopped wiretypes.RuntimeProjection
	stopped.Records.Insert("s", core.SessionRecord{ID: "s", State: core.SessionStateStopped})
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateOpen, EpisodeID: "episode"}
	if mutations, _ := workCompleteTransitions(&stopped, rows, 3, nil, nil); len(mutations) != 0 {
		t.Fatalf("stopped open episode was not preserved: %+v", mutations)
	}
}

func TestWorkCompleteCommittedArchiveDeletesRowAbsentFromProjection(t *testing.T) {
	var p wiretypes.RuntimeProjection
	rows := map[string]store.WorkCompleteRow{"s": {SessionID: "s", State: store.WorkCompleteStateOpen, EpisodeID: "episode"}}
	facts := map[string]store.WorkCompleteSessionFact{"s": {State: core.SessionStateStopped, Archived: true}}
	mutations, _ := workCompleteTransitions(&p, rows, 1, facts, nil)
	if len(mutations) != 1 || !mutations[0].Delete || mutations[0].SessionID != "s" {
		t.Fatalf("archived row was not deleted: %+v", mutations)
	}
}

func TestWorkCompletePostMoveIdleDoesNotReopenBaseline(t *testing.T) {
	var p wiretypes.RuntimeProjection
	verdInsertRunningSession(&p, "s")
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	var tail wiretypes.SessionTail
	tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: 10, CompletedAtMs: 10, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
	p.Transcripts.Insert("s", tail)
	rows := map[string]store.WorkCompleteRow{"s": {SessionID: "s", State: store.WorkCompleteStateDismissed, CompletedOrdinal: 10}}
	if mutations, _ := workCompleteTransitions(&p, rows, 11, nil, nil); len(mutations) != 0 {
		t.Fatalf("post-Move idle reopened baseline: %+v", mutations)
	}
}

func TestWorkCompleteTransitions(t *testing.T) {
	var p wiretypes.RuntimeProjection
	verdInsertRunningSession(&p, "s")
	p.Verdicts.Insert("s", wiretypes.SessionVerdict{})
	rows := map[string]store.WorkCompleteRow{}
	setIdle := func(state core.DashboardIdleState, agent bool) {
		p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: state, SubtreeAgentBusy: agent})
	}
	apply := func(now int64) []falseIdleDiagnostic {
		mutations, diag := workCompleteTransitions(&p, rows, now, nil, nil)
		for _, m := range mutations {
			if m.Delete {
				delete(rows, m.SessionID)
			} else {
				rows[m.Row.SessionID] = m.Row
			}
		}
		return diag
	}
	setIdle(core.DashboardIdleIdle, false)
	apply(1)
	if rows["s"].State != store.WorkCompleteStateDismissed || rows["s"].EpisodeID != "" {
		t.Fatalf("idle baseline did not record dismissed baseline: %+v", rows["s"])
	}
	setIdle(core.DashboardIdleBusy, false)
	apply(2)
	if rows["s"].State != store.WorkCompleteStateDismissed || rows["s"].EpisodeID != "" {
		t.Fatalf("shell armed: %+v", rows["s"])
	}
	setIdle(core.DashboardIdleBusy, true)
	apply(3)
	if rows["s"].State != store.WorkCompleteStateArmed {
		t.Fatal("busy did not arm")
	}
	setIdle(core.DashboardIdleIdle, false)
	apply(4)
	first := rows["s"]
	if first.State != store.WorkCompleteStateOpen || first.EpisodeID == "" {
		t.Fatalf("open: %+v", first)
	}
	setIdle(core.DashboardIdleBusy, false)
	if got := apply(5); len(got) != 0 || rows["s"] != first {
		t.Fatal("shell changed notice")
	}
	setIdle(core.DashboardIdleBusy, true)
	if got := apply(6); len(got) != 1 {
		t.Fatalf("false idle: %+v", got)
	}
	setIdle(core.DashboardIdleIdle, false)
	apply(7)
	if next := rows["s"]; next.State != store.WorkCompleteStateOpen || next.EpisodeID == first.EpisodeID {
		t.Fatalf("same ordinal episode: %+v", next)
	}
	p.Metadata.SessionAttention.Insert("s", core.SessionAttentionNeedsInput)
	apply(8)
	baseline := rows["s"]
	if baseline.State != store.WorkCompleteStateDismissed || baseline.EpisodeID != "" {
		t.Fatalf("question baseline: %+v", baseline)
	}
	p.Metadata.SessionAttention.Insert("s", core.SessionAttentionIdle)
	apply(9)
	if rows["s"] != baseline {
		t.Fatal("clearing question fabricated notice")
	}
}

// Muting a finished session, or finding a question in its answer, must not
// restart the time it has been idle. A turn that began or ended since does, even
// when no pass saw the session busy.
func TestWorkCompleteKeepsTheEndOfWorkUntilANewTurn(t *testing.T) {
	const ended, now = int64(100), int64(900)
	turn := func(ordinal uint64, outcome core.TurnOutcomeKind) *core.MaterializedTurnOutcome {
		return &core.MaterializedTurnOutcome{CompletedOrdinal: ordinal, CompletedAtMs: 1, Outcome: outcome}
	}
	started := uint64(12)
	finished := core.TurnOutcomeKindCompleted{StopReason: "end_turn"}
	for _, test := range []struct {
		name  string
		state store.WorkCompleteState
		last  *core.MaterializedTurnOutcome
		live  func(*core.RelayOperationalState)
		want  int64
	}{
		{"no new turn", store.WorkCompleteStateOpen, turn(10, finished), nil, ended},
		{"notice dismissed, no new turn", store.WorkCompleteStateDismissed, turn(10, finished), nil, ended},
		{"work resumed", store.WorkCompleteStateArmed, turn(10, finished), nil, now},
		{"new turn completed", store.WorkCompleteStateOpen, turn(14, finished), nil, now},
		{"new turn interrupted", store.WorkCompleteStateOpen, turn(14, core.TurnOutcomeKindInterrupted{}), nil, now},
		{"new turn waits for an answer", store.WorkCompleteStateOpen, turn(10, finished), func(live *core.RelayOperationalState) {
			live.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "next"}
		}, now},
		{"new turn's end is not stored yet", store.WorkCompleteStateOpen, turn(10, finished), func(live *core.RelayOperationalState) {
			live.TurnCompletion = &core.TurnCompletion{CompletedOrdinal: 14}
		}, now},
		{"harness took a turn of its own", store.WorkCompleteStateOpen, turn(10, finished), func(live *core.RelayOperationalState) {
			live.LastHarnessTurnStartedOrdinal = &started
		}, now},
	} {
		for cause, apply := range map[string]func(p *wiretypes.RuntimeProjection){
			"muted": func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").NotificationsIgnored = true },
			"needs input": func(p *wiretypes.RuntimeProjection) {
				p.Metadata.SessionAttention.Insert("s", core.SessionAttentionNeedsInput)
			},
			"failed": func(p *wiretypes.RuntimeProjection) {
				p.Metadata.SessionAttention.Insert("s", core.SessionAttentionFailed)
			},
		} {
			var p wiretypes.RuntimeProjection
			p.Records.Insert("s", runtimeTestSession("s", "default", core.SessionStateRunning))
			live := runtimeTestOperational("s")
			if test.live != nil {
				test.live(&live)
			}
			p.Sessions.Insert("s", operationalView("s", live))
			p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			tail := wiretypes.SessionTail{}
			tail.Header.LastTurnOutcome = test.last
			p.Transcripts.Insert("s", tail)
			apply(&p)
			rows := map[string]store.WorkCompleteRow{"s": {SessionID: "s", State: test.state, EpisodeID: "episode", CompletedOrdinal: 10, IdleSinceMs: ended, UpdatedAtMs: ended + 1}}
			mutations, _ := workCompleteTransitions(&p, rows, now, nil, nil)
			if len(mutations) != 1 || mutations[0].Row.State != store.WorkCompleteStateDismissed || mutations[0].Row.EpisodeID != "" {
				t.Fatalf("%s, %s: %+v", test.name, cause, mutations)
			}
			row := mutations[0].Row
			if got := row.WorkEndedAtMs(); got != test.want {
				t.Errorf("%s, %s: work ended at %d, want %d", test.name, cause, got, test.want)
			}
			// The next pass finds nothing to change.
			rows["s"] = row
			if again, _ := workCompleteTransitions(&p, rows, now+1, nil, nil); len(again) != 0 {
				t.Errorf("%s, %s: a second pass changed %+v", test.name, cause, again)
			}
		}
	}
}

func TestWorkCompleteInterruptedAndCoalesced(t *testing.T) {
	var p wiretypes.RuntimeProjection
	verdInsertRunningSession(&p, "s")
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	tail := wiretypes.SessionTail{}
	tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: 9, CompletedAtMs: 10, Outcome: core.TurnOutcomeKindInterrupted{}}
	p.Transcripts.Insert("s", tail)
	rows := map[string]store.WorkCompleteRow{"s": {SessionID: "s", State: store.WorkCompleteStateArmed, CompletedOrdinal: 8}}
	mutations, _ := workCompleteTransitions(&p, rows, 20, nil, nil)
	if len(mutations) != 1 || mutations[0].Row.State != store.WorkCompleteStateDismissed || mutations[0].Row.EpisodeID != "" || mutations[0].Row.CompletedOrdinal != 9 {
		t.Fatalf("interrupted: %+v", mutations)
	}
	tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: 9, CompletedAtMs: 10, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
	p.Transcripts.Insert("s", tail)
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateDismissed, EpisodeID: "old", CompletedOrdinal: 8}
	mutations, _ = workCompleteTransitions(&p, rows, 21, nil, nil)
	if len(mutations) != 1 || mutations[0].Row.State != store.WorkCompleteStateOpen || mutations[0].Row.EpisodeID == "old" {
		t.Fatalf("coalesced: %+v", mutations)
	}
}

func TestWorkCompleteRestartAndFalseIdleDiagnostics(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("s", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	var p wiretypes.RuntimeProjection
	p.Records.Insert("s", record)
	p.Verdicts.Insert("s", wiretypes.SessionVerdict{SubtreeIdle: true})
	live := runtimeTestOperational("s")
	p.Sessions.Insert("s", operationalView("s", live))
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	reconcile := func(now int64) []falseIdleDiagnostic {
		t.Helper()
		var diagnostics []falseIdleDiagnostic
		_, err := store.ReconcileWorkComplete(func(rows map[string]store.WorkCompleteRow, facts map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
			m, d := workCompleteTransitions(&p, rows, now, facts, nil)
			diagnostics = d
			return m, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return diagnostics
	}
	reconcile(10)
	rows, err := store.LoadWorkCompleteStates()
	if err != nil || rows["s"].State != store.WorkCompleteStateArmed {
		t.Fatalf("armed survives restart: %+v %v", rows, err)
	}
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	reconcile(11)
	notices, err := store.LoadOpenWorkCompleteNotices()
	if err != nil || notices["s"].EpisodeID == "" {
		t.Fatalf("open survives restart: %+v %v", notices, err)
	}
	stampWorkComplete(&p, notices)
	if verdictOf(t, &p, "s").WorkComplete == nil {
		t.Fatal("restarted projection lost notice")
	}
	state := &RuntimeState{}
	defer state.closeDecisionLog()
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	for _, d := range reconcile(12) {
		state.recordWorkCompleteDiagnostic("", d.sessionID, "false-idle", "observed", "resumed", d.fields)
	}
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	reconcile(13)
	notices, err = store.LoadOpenWorkCompleteNotices()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.DismissWorkComplete("s", notices["s"].EpisodeID, 14); err != nil || !ok {
		t.Fatalf("dismiss %v %v", ok, err)
	}
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	for _, d := range reconcile(15) {
		state.recordWorkCompleteDiagnostic("", d.sessionID, "false-idle", "observed", "resumed", d.fields)
	}
	page, err := core.JevRead(core.ControllerLogDir(), "s", nil)
	if err != nil || len(page.Decisions) != 2 {
		t.Fatalf("false idle records: %+v %v", page, err)
	}
	for _, d := range page.Decisions {
		if d.Kind != "false-idle" {
			t.Fatalf("unexpected record: %+v", d)
		}
	}
	raw, err := os.ReadFile(filepath.Join(core.ControllerLogDir(), "decisions.0.jsonl"))
	if err != nil || bytes.Count(raw, []byte("\n")) != 2 {
		t.Fatalf("expected one line per false-idle: %q %v", raw, err)
	}

	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	reconcile(16)
	live.PersonInputThrough = 1
	p.Sessions.Insert("s", operationalView("s", live))
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	if d := reconcile(17); len(d) != 0 {
		t.Fatalf("person input logged false idle: %+v", d)
	}
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	reconcile(18)
	live.PersonInputThrough = 0
	live.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "person-command"}
	p.Sessions.Insert("s", operationalView("s", live))
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	if d := reconcile(19); len(d) != 0 {
		t.Fatalf("user prompt logged false idle: %+v", d)
	}
}

func TestWorkCompleteCoalescedBaselineAndResume(t *testing.T) {
	var p wiretypes.RuntimeProjection
	verdInsertRunningSession(&p, "s")
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	tail := wiretypes.SessionTail{}
	setOrdinal := func(n uint64) {
		tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: n, CompletedAtMs: 100, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
		p.Transcripts.Insert("s", tail)
	}
	rows := map[string]store.WorkCompleteRow{}
	// A stale projection lacking a newly registered session must NOT delete
	// its seeded baseline row.
	stale := wiretypes.RuntimeProjection{}
	seededRows := map[string]store.WorkCompleteRow{
		"s": {SessionID: "s", State: store.WorkCompleteStateDismissed, CompletedOrdinal: 0},
	}
	if staleMut, _ := workCompleteTransitions(&stale, seededRows, 99, nil, nil); len(staleMut) != 0 {
		t.Fatalf("stale projection deleted seeded baseline: %+v", staleMut)
	}
	setOrdinal(10)
	// First idle observation of an untracked historical session (e.g. upgrade
	// or import) always baselines at its current ordinal instead of opening.
	m, _ := workCompleteTransitions(&p, rows, 100, nil, nil)
	if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateDismissed || m[0].Row.EpisodeID != "" || m[0].Row.CompletedOrdinal != 10 {
		t.Fatalf("untracked historical session should baseline: %+v", m)
	}
	// A newly created session starts with a dismissed ordinal-0 baseline row
	// (seeded at creation), so a coalesced first turn advances past 0 and opens.
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateDismissed, CompletedOrdinal: 0}
	m, _ = workCompleteTransitions(&p, rows, 101, nil, nil)
	if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateOpen {
		t.Fatalf("coalesced first turn: %+v", m)
	}
	// Completed outcome with cancelled/refusal stop reason must still disqualify.
	cancelledTail := wiretypes.SessionTail{}
	cancelledTail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: 11, CompletedAtMs: 101, Outcome: core.TurnOutcomeKindCompleted{StopReason: "cancelled"}}
	p.Transcripts.Insert("s", cancelledTail)
	rows["s"] = m[0].Row
	m, _ = workCompleteTransitions(&p, rows, 101, nil, nil)
	if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateDismissed || m[0].Row.EpisodeID != "" || m[0].Row.CompletedOrdinal != 11 {
		t.Fatalf("cancelled stop reason opened work complete: %+v", m)
	}
	setOrdinal(10)
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateDismissed, CompletedOrdinal: 10}
	m, _ = workCompleteTransitions(&p, rows, 102, nil, nil)
	if len(m) != 0 {
		t.Fatalf("baseline reopened: %+v", m)
	}
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	m, d := workCompleteTransitions(&p, rows, 103, nil, nil)
	if len(d) != 0 || len(m) != 1 || m[0].Row.State != store.WorkCompleteStateArmed {
		t.Fatalf("baseline activity: %+v %+v", m, d)
	}
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	setOrdinal(15)
	m, _ = workCompleteTransitions(&p, rows, 104, nil, nil)
	if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateOpen {
		t.Fatalf("downtime completion: %+v", m)
	}
	rows["s"] = m[0].Row
	record := *p.Records.GetShared("s")
	record.State = core.SessionStateStopped
	p.Records.Insert("s", record)
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateDismissed, CompletedOrdinal: 15}
	m, _ = workCompleteTransitions(&p, rows, 105, nil, nil)
	if len(m) != 0 {
		t.Fatalf("suspend baseline changed: %+v", m)
	}
	record.State = core.SessionStateRunning
	p.Records.Insert("s", record)
	m, _ = workCompleteTransitions(&p, rows, 106, nil, nil)
	if len(m) != 0 {
		t.Fatalf("bare resume reopened: %+v", m)
	}
	setOrdinal(16)
	m, _ = workCompleteTransitions(&p, rows, 107, nil, nil)
	if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateOpen {
		t.Fatalf("after resume completion: %+v", m)
	}
}

func TestWorkCompleteOlderParentCancellationDoesNotSuppressChildCompletion(t *testing.T) {
	cases := []struct {
		name  string
		setup func(p *wiretypes.RuntimeProjection)
	}{
		{
			name: "interrupted_turn_outcome",
			setup: func(p *wiretypes.RuntimeProjection) {
				var tail wiretypes.SessionTail
				tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{
					CompletedOrdinal: 10,
					CompletedAtMs:    100,
					Outcome:          core.TurnOutcomeKindInterrupted{},
				}
				p.Transcripts.Insert("s", tail)
			},
		},
		{
			name: "explicit_handoff_or_cancellation",
			setup: func(p *wiretypes.RuntimeProjection) {
				live := core.RelayOperationalState{
					Assessment: &core.TurnAssessment{
						CompletedOrdinal: 10,
						CompletedAtMs:    100,
						Status:           core.StatusSuperseded,
						Reason:           "explicit_handoff_or_cancellation",
					},
				}
				p.Sessions.Insert("s", operationalView("s", live))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var p wiretypes.RuntimeProjection
			verdInsertRunningSession(&p, "s")
			tc.setup(&p)
			rows := map[string]store.WorkCompleteRow{}

			// Parent's initial cancelled turn baselines at ordinal 10 without opening.
			p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			m, _ := workCompleteTransitions(&p, rows, 200, nil, nil)
			if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateDismissed || m[0].Row.CompletedOrdinal != 10 {
				t.Fatalf("initial cancellation baseline: %+v", m)
			}
			rows["s"] = m[0].Row

			// A child becomes busy without changing the parent's completed ordinal.
			p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
			m, _ = workCompleteTransitions(&p, rows, 201, nil, nil)
			if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateArmed || m[0].Row.CompletedOrdinal != 10 {
				t.Fatalf("child busy arm: %+v", m)
			}
			rows["s"] = m[0].Row

			// When the child finishes, the older parent cancellation at ordinal 10 must not suppress the card.
			p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			m, _ = workCompleteTransitions(&p, rows, 202, nil, nil)
			if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateOpen || m[0].Row.EpisodeID == "" {
				t.Fatalf("child completion after older cancellation: %+v", m)
			}
			rows["s"] = m[0].Row

			// A follow-up idle tick keeps the open episode intact.
			m, _ = workCompleteTransitions(&p, rows, 203, nil, nil)
			if len(m) != 0 {
				t.Fatalf("open episode mutated on steady idle: %+v", m)
			}

			// A brand-new parent interruption at ordinal 11 still disqualifies and clears it.
			var interruptedTail wiretypes.SessionTail
			interruptedTail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{
				CompletedOrdinal: 11,
				CompletedAtMs:    204,
				Outcome:          core.TurnOutcomeKindInterrupted{},
			}
			p.Transcripts.Insert("s", interruptedTail)
			m, _ = workCompleteTransitions(&p, rows, 205, nil, nil)
			if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateDismissed || m[0].Row.EpisodeID != "" || m[0].Row.CompletedOrdinal != 11 {
				t.Fatalf("new interruption did not disqualify: %+v", m)
			}
			rows["s"] = m[0].Row

			// A new interrupted parent turn at ordinal 12 first observed while a
			// descendant is still busy must arm at the pre-episode baseline (11),
			// so settling at ordinal 12 still disqualifies the interrupted turn.
			var busyInterruptedTail wiretypes.SessionTail
			busyInterruptedTail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{
				CompletedOrdinal: 12,
				CompletedAtMs:    206,
				Outcome:          core.TurnOutcomeKindInterrupted{},
			}
			p.Transcripts.Insert("s", busyInterruptedTail)
			p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
			m, _ = workCompleteTransitions(&p, rows, 207, nil, nil)
			if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateArmed || m[0].Row.CompletedOrdinal != 11 {
				t.Fatalf("arm while interrupted should keep pre-episode baseline 11: %+v", m)
			}
			rows["s"] = m[0].Row
			p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			m, _ = workCompleteTransitions(&p, rows, 208, nil, nil)
			if len(m) != 1 || m[0].Row.State != store.WorkCompleteStateDismissed || m[0].Row.EpisodeID != "" || m[0].Row.CompletedOrdinal != 12 {
				t.Fatalf("interrupted turn observed while busy opened work complete: %+v", m)
			}
		})
	}
}

func TestWorkCompleteSubtreeFalseIdleAttribution(t *testing.T) {
	setup := func() (wiretypes.RuntimeProjection, map[string]store.WorkCompleteRow) {
		var p wiretypes.RuntimeProjection
		verdInsertRunningSession(&p, "parent")
		verdInsertRunningSession(&p, "child")
		p.Subagents.Insert("child", core.SubagentMetadata{
			ParentSessionID: "parent",
			ChildSessionID:  "child",
			Kind:            core.SubagentKindWorker,
		})
		p.DashboardIdle.Insert("parent", wiretypes.DashboardIdleSnapshot{
			OwnState:         core.DashboardIdleIdle,
			SubtreeState:     core.DashboardIdleBusy,
			OwnAgentBusy:     false,
			SubtreeAgentBusy: true,
		})
		p.DashboardIdle.Insert("child", wiretypes.DashboardIdleSnapshot{
			OwnState:         core.DashboardIdleBusy,
			SubtreeState:     core.DashboardIdleBusy,
			OwnAgentBusy:     true,
			SubtreeAgentBusy: true,
		})
		var childTail wiretypes.SessionTail
		childTail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: 5, CompletedAtMs: 50, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
		p.Transcripts.Insert("child", childTail)
		rows := map[string]store.WorkCompleteRow{
			"parent": {SessionID: "parent", State: store.WorkCompleteStateOpen, EpisodeID: "ep-1", CompletedOrdinal: 10, IdleSinceMs: 100},
		}
		return p, rows
	}

	// Directly prompting an idle child explains the parent subtree resumption.
	p, rows := setup()
	p.Sessions.Insert("child", operationalView("child", core.RelayOperationalState{
		PersonInputThrough: 6,
		ActivePrompt:       &core.ActiveRelayPrompt{CommandID: "user-prompt-1"},
	}))
	if _, diag := workCompleteTransitions(&p, rows, 200, nil, nil); len(diag) != 0 {
		t.Fatalf("direct user prompt on child logged false idle: %+v", diag)
	}

	// Waking mail on an idle child also explains the subtree resumption.
	p, rows = setup()
	p.Sessions.Insert("child", operationalView("child", core.RelayOperationalState{
		PersonInputThrough: 5,
		ActivePrompt:       &core.ActiveRelayPrompt{CommandID: "mailbox-wake-42"},
	}))
	if _, diag := workCompleteTransitions(&p, rows, 201, nil, nil); len(diag) != 0 {
		t.Fatalf("waking mail on child logged false idle: %+v", diag)
	}

	// Automatic continuation or unnoticed background work on the child logs false idle naming the child.
	p, rows = setup()
	p.Sessions.Insert("child", operationalView("child", core.RelayOperationalState{
		PersonInputThrough: 5,
		ActivePrompt:       &core.ActiveRelayPrompt{CommandID: core.GeneratedPromptAutoContinue.CommandID("1")},
	}))
	_, diag := workCompleteTransitions(&p, rows, 202, nil, nil)
	if len(diag) != 1 {
		t.Fatalf("unexplained child resumption diagnostics = %+v, want 1", diag)
	}
	resumed, _ := diag[0].fields["resumed_session_ids"].([]string)
	if len(resumed) != 1 || resumed[0] != "child" {
		t.Fatalf("resumed_session_ids = %v, want [child]", diag[0].fields["resumed_session_ids"])
	}

	// A user prompt on the parent must NOT mask an independent unexplained child resumption.
	p, rows = setup()
	p.DashboardIdle.Insert("parent", wiretypes.DashboardIdleSnapshot{
		OwnState:         core.DashboardIdleBusy,
		SubtreeState:     core.DashboardIdleBusy,
		OwnAgentBusy:     true,
		SubtreeAgentBusy: true,
	})
	p.Sessions.Insert("parent", operationalView("parent", core.RelayOperationalState{
		PersonInputThrough: 11,
		ActivePrompt:       &core.ActiveRelayPrompt{CommandID: "user-prompt-parent"},
	}))
	p.Sessions.Insert("child", operationalView("child", core.RelayOperationalState{
		PersonInputThrough: 5,
		ActivePrompt:       &core.ActiveRelayPrompt{CommandID: core.GeneratedPromptAutoContinue.CommandID("2")},
	}))
	_, diag = workCompleteTransitions(&p, rows, 203, nil, nil)
	if len(diag) != 1 {
		t.Fatalf("parent prompt masked unexplained child resumption: %+v", diag)
	}
	resumed, _ = diag[0].fields["resumed_session_ids"].([]string)
	if len(resumed) != 1 || resumed[0] != "child" {
		t.Fatalf("mixed resumption resumed_session_ids = %v, want [child]", diag[0].fields["resumed_session_ids"])
	}

	// A held descendant whose own worker reports idle is attributed directly
	// to the child (not hidden behind parent provenance).
	p, rows = setup()
	p.Sessions.Insert("parent", operationalView("parent", core.RelayOperationalState{
		PersonInputThrough: 11,
		ActivePrompt:       &core.ActiveRelayPrompt{CommandID: "user-prompt-parent"},
	}))
	p.DashboardIdle.Insert("child", wiretypes.DashboardIdleSnapshot{
		OwnState:         core.DashboardIdleIdle,
		SubtreeState:     core.DashboardIdleBusy,
		OwnAgentBusy:     false,
		SubtreeAgentBusy: true,
		Held:             true,
	})
	p.Sessions.Insert("child", operationalView("child", core.RelayOperationalState{PersonInputThrough: 5}))
	_, diag = workCompleteTransitions(&p, rows, 204, nil, nil)
	if len(diag) != 1 {
		t.Fatalf("held descendant did not log false idle: %+v", diag)
	}
	resumed, _ = diag[0].fields["resumed_session_ids"].([]string)
	if len(resumed) != 1 || resumed[0] != "child" {
		t.Fatalf("held descendant resumed_session_ids = %v, want [child]", diag[0].fields["resumed_session_ids"])
	}
}

func TestWorkCompleteSuspendFencesStaleProjections(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	for _, tc := range []struct {
		name string
		idle core.DashboardIdleState
	}{{"busy", core.DashboardIdleBusy}, {"idle", core.DashboardIdleIdle}} {
		t.Run(tc.name, func(t *testing.T) {
			id := "fence-" + tc.name
			record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
			if err := store.SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			_, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{SessionID: id, State: store.WorkCompleteStateArmed, CompletedOrdinal: 5, CompletedAtMs: 5, ArmedAtMs: 5, UpdatedAtMs: 5}}})
			if err != nil {
				t.Fatal(err)
			}
			movesRawExec(t, "UPDATE materialized_sessions SET applied_event_ordinal=10 WHERE session_id=?", id)
			var p wiretypes.RuntimeProjection
			p.Records.Insert(id, record)
			p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: tc.idle, SubtreeAgentBusy: true})
			setOrdinal := func(n uint64) {
				var tail wiretypes.SessionTail
				tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: n, CompletedAtMs: int64(n), Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
				p.Transcripts.Insert(id, tail)
			}
			setOrdinal(10)
			record.State = core.SessionStateStopped
			if err = store.SaveSuspendedSession(&record); err != nil {
				t.Fatal(err)
			}
			reconcile := func() {
				t.Helper()
				_, err = store.ReconcileWorkComplete(func(rows map[string]store.WorkCompleteRow, facts map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
					m, _ := workCompleteTransitions(&p, rows, 20, facts, nil)
					return m, nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			reconcile()
			rows, err := store.LoadWorkCompleteStates()
			if err != nil || rows[id].State != store.WorkCompleteStateDismissed || rows[id].CompletedOrdinal != 10 {
				t.Fatalf("stale %s projection: %+v %v", tc.name, rows[id], err)
			}
			record.State = core.SessionStateRunning
			if err = store.SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			fresh, err := store.LoadSessionRecord(id)
			if err != nil || fresh == nil {
				t.Fatalf("load resumed session: %v", err)
			}
			p.Records.Insert(id, *fresh)
			p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			reconcile()
			rows, err = store.LoadWorkCompleteStates()
			if err != nil || rows[id].State != store.WorkCompleteStateDismissed || rows[id].CompletedOrdinal != 10 {
				t.Fatalf("quick resume: %+v %v", rows[id], err)
			}
			p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
			reconcile()
			setOrdinal(15)
			p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			reconcile()
			rows, err = store.LoadWorkCompleteStates()
			if err != nil || rows[id].State != store.WorkCompleteStateOpen || rows[id].CompletedOrdinal != 15 {
				t.Fatalf("new turn: %+v %v", rows[id], err)
			}
		})
	}
}

func TestWorkCompleteSuspendResumeFencesABASnapshots(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	for _, tc := range []struct {
		name string
		next uint64
	}{{"child-only", 0}, {"new-turn", 15}} {
		t.Run(tc.name, func(t *testing.T) {
			id := "aba-" + tc.name
			record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
			if err := store.SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			initial, err := store.LoadSessionRecord(id)
			if err != nil || initial == nil {
				t.Fatalf("load initial: %v", err)
			}
			var frozen wiretypes.RuntimeProjection
			frozen.Records.Insert(id, *initial)
			frozen.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
			record = *initial
			record.State = core.SessionStateStopped
			if err = store.SaveSuspendedSession(&record); err != nil {
				t.Fatal(err)
			}
			record.State = core.SessionStateRunning
			if err = store.SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			fresh, err := store.LoadSessionRecord(id)
			if err != nil || fresh == nil {
				t.Fatalf("load resumed: %v", err)
			}
			if fresh.FailureGeneration == initial.FailureGeneration || fresh.DecisionsEpoch == initial.DecisionsEpoch || fresh.DecisionsDiscardedThroughOrdinal != 0 {
				t.Fatalf("lifecycle identity: before %+v after %+v", initial, fresh)
			}
			reconcile := func(p *wiretypes.RuntimeProjection) (bool, int) {
				t.Helper()
				n := 0
				changed, err := store.ReconcileWorkComplete(func(rows map[string]store.WorkCompleteRow, facts map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
					m, d := workCompleteTransitions(p, rows, 20, facts, nil)
					if len(d) > 0 {
						t.Fatalf("unexpected diagnostics: %+v", d)
					}
					n = len(m)
					return m, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return changed, n
			}
			if changed, n := reconcile(&frozen); changed || n != 0 {
				t.Fatalf("stale busy changed=%v mutations=%d", changed, n)
			}
			var current wiretypes.RuntimeProjection
			current.Records.Insert(id, *fresh)
			current.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			reconcile(&current)
			rows, err := store.LoadWorkCompleteStates()
			if err != nil || rows[id].State == store.WorkCompleteStateOpen || rows[id].State == store.WorkCompleteStateArmed {
				t.Fatalf("fresh idle: %+v %v", rows[id], err)
			}
			current.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
			reconcile(&current)
			rows, err = store.LoadWorkCompleteStates()
			if err != nil || rows[id].State != store.WorkCompleteStateArmed {
				t.Fatalf("fresh busy: %+v %v", rows[id], err)
			}
			frozen.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			if changed, n := reconcile(&frozen); changed || n != 0 {
				t.Fatalf("stale idle changed=%v mutations=%d", changed, n)
			}
			rows, err = store.LoadWorkCompleteStates()
			if err != nil || rows[id].State != store.WorkCompleteStateArmed {
				t.Fatalf("stale idle consumed arm: %+v %v", rows[id], err)
			}
			if tc.next > 0 {
				var tail wiretypes.SessionTail
				tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: tc.next, CompletedAtMs: 15, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
				current.Transcripts.Insert(id, tail)
			}
			current.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
			reconcile(&current)
			rows, err = store.LoadWorkCompleteStates()
			if err != nil || rows[id].State != store.WorkCompleteStateOpen || rows[id].CompletedOrdinal != tc.next {
				t.Fatalf("fresh idle did not open: %+v %v", rows[id], err)
			}
		})
	}
}

func TestWorkCompleteArchiveUnarchiveFencesSnapshot(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("archive-aba", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	original, err := store.LoadSessionRecord(record.ID)
	if err != nil || original == nil {
		t.Fatalf("load before: %v", err)
	}
	var p wiretypes.RuntimeProjection
	p.Records.Insert(record.ID, *original)
	p.DashboardIdle.Insert(record.ID, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	if err = store.SetSessionArchived(record.ID, true); err != nil {
		t.Fatal(err)
	}
	if err = store.SetSessionArchived(record.ID, false); err != nil {
		t.Fatal(err)
	}
	fresh, err := store.LoadSessionRecord(record.ID)
	if err != nil || fresh == nil {
		t.Fatalf("load after: %v", err)
	}
	if fresh.State != original.State || fresh.FailureGeneration != original.FailureGeneration || fresh.DecisionsEpoch == original.DecisionsEpoch {
		t.Fatalf("identity before=%+v after=%+v", original, fresh)
	}
	changed, err := store.ReconcileWorkComplete(func(rows map[string]store.WorkCompleteRow, facts map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
		m, d := workCompleteTransitions(&p, rows, 1, facts, nil)
		if len(m) != 0 || len(d) != 0 {
			t.Fatalf("stale archive capture: %+v %+v", m, d)
		}
		return m, nil
	})
	if err != nil || changed {
		t.Fatalf("stale archive changed=%v err=%v", changed, err)
	}
}

func TestWorkCompleteReplyPinning(t *testing.T) {
	var p wiretypes.RuntimeProjection
	verdInsertRunningSession(&p, "s")
	live := runtimeTestOperational("s")
	live.LastReplyItemKnown, live.LastReplyItemID, live.LastReplyItemOrdinal = true, "agent:one", 1
	p.Sessions.Insert("s", operationalView("s", live))
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	setOrdinal := func(n uint64) {
		tail := wiretypes.SessionTail{}
		tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: n, CompletedAtMs: 100, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
		p.Transcripts.Insert("s", tail)
	}
	rows := map[string]store.WorkCompleteRow{"s": {SessionID: "s", State: store.WorkCompleteStateArmed}}
	apply := func() {
		mutations, _ := workCompleteTransitions(&p, rows, 200, nil, map[string]string{"s": "agent:fallback"})
		for _, m := range mutations {
			rows[m.Row.SessionID] = m.Row
		}
	}
	setOrdinal(1)
	apply()
	if rows["s"].ReplyID != "agent:one" {
		t.Fatalf("first: %+v", rows["s"])
	}
	live.LastReplyItemID, live.LastReplyItemOrdinal = "agent:other", 1
	p.Sessions.Insert("s", operationalView("s", live))
	apply()
	if rows["s"].ReplyID != "agent:one" {
		t.Fatal("open episode changed")
	}
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	apply()
	p.DashboardIdle.Insert("s", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	apply()
	if rows["s"].ReplyID != "" {
		t.Fatal("child-only episode reused reply")
	}
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateArmed, ReplyID: "agent:one", CompletedOrdinal: 1}
	live.LastReplyItemID, live.LastReplyItemOrdinal = "agent:one", 2
	p.Sessions.Insert("s", operationalView("s", live))
	setOrdinal(2)
	apply()
	if rows["s"].ReplyID != "" {
		t.Fatal("same reply reused")
	}
	// A trailing/newer reply beyond the transcript's completion ordinal must fall back
	// rather than pinning a newer item onto the older completion.
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateArmed, CompletedOrdinal: 2}
	live.LastReplyItemKnown, live.LastReplyItemID, live.LastReplyItemOrdinal = true, "agent:trailing", 5
	p.Sessions.Insert("s", operationalView("s", live))
	setOrdinal(3)
	apply()
	if rows["s"].ReplyID != "agent:fallback" {
		t.Fatalf("trailing reply pinned instead of fallback: %+v", rows["s"])
	}
	// A post-completion /clear or newer TurnCompletion beyond ordinal also falls back.
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateArmed, CompletedOrdinal: 3}
	live.LastReplyItemKnown, live.LastReplyItemID, live.LastReplyItemOrdinal = true, "", 6
	p.Sessions.Insert("s", operationalView("s", live))
	setOrdinal(4)
	apply()
	if rows["s"].ReplyID != "agent:fallback" {
		t.Fatalf("post-completion clear skipped fallback: %+v", rows["s"])
	}
	// A stale live reply at or before the prior baseline also falls back.
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateArmed, CompletedOrdinal: 4}
	live.LastReplyItemKnown, live.LastReplyItemID, live.LastReplyItemOrdinal = true, "agent:stale", 4
	p.Sessions.Insert("s", operationalView("s", live))
	setOrdinal(5)
	apply()
	if rows["s"].ReplyID != "agent:fallback" {
		t.Fatalf("stale reply skipped fallback: %+v", rows["s"])
	}
	// Unknown live reply falls back cleanly.
	rows["s"] = store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateArmed, CompletedOrdinal: 5}
	live.LastReplyItemKnown = false
	p.Sessions.Insert("s", operationalView("s", live))
	setOrdinal(6)
	apply()
	if rows["s"].ReplyID != "agent:fallback" {
		t.Fatalf("fallback: %+v", rows["s"])
	}
}

func TestActivityWorkCompleteReplyID(t *testing.T) {
	for _, muted := range []bool{false, true} {
		t.Run(fmt.Sprint(muted), func(t *testing.T) {
			var p wiretypes.RuntimeProjection
			verdInsertRunningSession(&p, "s")
			record := *p.Records.GetShared("s")
			record.NotificationsIgnored = muted
			p.Records.Insert("s", record)
			notice := core.WorkCompleteNotice{EpisodeID: "episode", ReplyID: "agent:reply"}
			p.ActivityWork = map[string]core.WorkCompleteNotice{"s": notice}
			p.Verdicts.Insert("s", wiretypes.SessionVerdict{WorkComplete: &notice})
			events := liveActivity(&p)
			for _, e := range events {
				if e.Kind == core.ActivityWorkComplete {
					if e.ReplyID != notice.ReplyID {
						t.Fatalf("event: %+v", e)
					}
					return
				}
			}
			t.Fatal("no work complete event")
		})
	}
}

// An incremental pass must leave the store as a full scan would: after each
// step, a full scan over the same projection has nothing left to change. The
// steps that move nothing a transition reads must not query the store at all.
func TestIncrementalWorkCompleteMatchesFullScan(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = "incremental-root"
	record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	var cache workCompleteReconcile
	var p wiretypes.RuntimeProjection
	var committedSessions core.SnapshotMap[string, core.SessionRecord]
	syncRecord := func() {
		t.Helper()
		fresh, err := store.LoadSessionRecord(id)
		if err != nil || fresh == nil {
			t.Fatalf("load the session: %v", err)
		}
		p.Records.Insert(id, *fresh)
		committedSessions.Insert(id, *fresh)
	}
	syncRecord()
	now := int64(100)
	step := func(name string, wantStoreRead bool) workCompleteOutcome {
		t.Helper()
		now++
		out, transient, err := cache.run(&p, &store.CommittedState{Generation: 1, State: core.StateState{Sessions: committedSessions}}, now)
		if err != nil || transient != nil {
			t.Fatalf("%s: %v %v", name, transient, err)
		}
		if out.readStore != wantStoreRead {
			t.Fatalf("%s: read the store = %v, want %v", name, out.readStore, wantStoreRead)
		}
		_, err = store.ReconcileWorkComplete(func(rows map[string]store.WorkCompleteRow, facts map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
			m, d := workCompleteTransitions(&p, rows, now, facts, nil)
			if len(m) != 0 || len(d) != 0 {
				return nil, fmt.Errorf("%s: a full scan still changes %+v %+v", name, m, d)
			}
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	state := func() store.WorkCompleteRow {
		t.Helper()
		rows, err := store.LoadWorkCompleteStates()
		if err != nil {
			t.Fatal(err)
		}
		return rows[id]
	}
	setIdle := func(s core.DashboardIdleState) {
		p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: s, SubtreeAgentBusy: s == core.DashboardIdleBusy})
	}

	setIdle(core.DashboardIdleIdle)
	step("first pass baselines the idle session", true)
	if got := state(); got.State != store.WorkCompleteStateDismissed {
		t.Fatalf("baseline: %+v", got)
	}
	setIdle(core.DashboardIdleBusy)
	step("busy arms", true)
	if got := state(); got.State != store.WorkCompleteStateArmed {
		t.Fatalf("arm: %+v", got)
	}

	// Views stream while the session stays armed and busy, and a subagent
	// with no row comes and changes: none of it reaches the store.
	for n := uint64(1); n <= 3; n++ {
		live := runtimeTestOperational(id)
		live.LatestOrdinal = n
		p.Sessions.Insert(id, operationalView(id, live))
		step("streaming views", false)
	}
	p.Records.Insert("incremental-child", runtimeTestSession("incremental-child", core.DefaultWorkspaceID, core.SessionStateRunning))
	p.Subagents.Insert("incremental-child", verdSubagentLink(id, "incremental-child"))
	step("a subagent appears", false)
	childLive := runtimeTestOperational("incremental-child")
	childLive.LatestOrdinal = 7
	p.Sessions.Insert("incremental-child", operationalView("incremental-child", childLive))
	p.DashboardIdle.Insert("incremental-child", wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	step("a subagent changes", false)

	var tail wiretypes.SessionTail
	tail.Header.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: 5, CompletedAtMs: 5, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
	p.Transcripts.Insert(id, tail)
	setIdle(core.DashboardIdleIdle)
	out := step("a new turn completes", true)
	opened := state()
	if !out.changed || opened.State != store.WorkCompleteStateOpen || opened.CompletedOrdinal != 5 {
		t.Fatalf("open: %+v %+v", out, opened)
	}
	// The daemon's own write is not news to it.
	step("right after its own write", false)

	// A tail that only grows moves nothing a transition reads.
	tail.LatestUserPosition = ptrTo(uint64(7))
	p.Transcripts.Insert(id, tail)
	step("a streamed tail", false)

	// A dismissal is a store write the projection does not show.
	if ok, err := store.DismissWorkComplete(id, opened.EpisodeID, 200); err != nil || !ok {
		t.Fatalf("dismiss: %v %v", ok, err)
	}
	step("a dismissal is read back", true)
	if got := state(); got.State != store.WorkCompleteStateDismissed || got.CompletedOrdinal != 5 {
		t.Fatalf("dismissed: %+v", got)
	}
	step("nothing moved", false)

	// An archive moves the committed facts while the projection is still stale.
	if err := store.SetSessionArchived(id, true); err != nil {
		t.Fatal(err)
	}
	fresh, err := store.LoadSessionRecord(id)
	if err != nil || fresh == nil {
		t.Fatalf("load the archived session: %v", err)
	}
	committedSessions.Insert(id, *fresh)
	step("an archive deletes the row", true)
	if rows, err := store.LoadWorkCompleteStates(); err != nil || len(rows) != 0 {
		t.Fatalf("archived row survived: %+v %v", rows, err)
	}
}

// A suspend commits while the projection still shows the session busy: the
// incremental pass reads the committed facts, so the stale projection cannot
// arm the row, and the projection catching up is noticed.
func TestIncrementalWorkCompleteFencesStaleProjection(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = "incremental-fence"
	record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{SessionID: id, State: store.WorkCompleteStateArmed, CompletedOrdinal: 5, CompletedAtMs: 5, ArmedAtMs: 5, UpdatedAtMs: 5}}}); err != nil {
		t.Fatal(err)
	}
	var cache workCompleteReconcile
	defer cache.close()
	var p wiretypes.RuntimeProjection
	var committedSessions core.SnapshotMap[string, core.SessionRecord]
	now := int64(100)
	step := func(name string, wantStoreRead bool) {
		t.Helper()
		now++
		out, transient, err := cache.run(&p, &store.CommittedState{Generation: 1, State: core.StateState{Sessions: committedSessions}}, now)
		if err != nil || transient != nil || out.readStore != wantStoreRead {
			t.Fatalf("%s: %+v %v %v, want read the store = %v", name, out, transient, err, wantStoreRead)
		}
		_, err = store.ReconcileWorkComplete(func(rows map[string]store.WorkCompleteRow, facts map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
			if m, d := workCompleteTransitions(&p, rows, now, facts, nil); len(m) != 0 || len(d) != 0 {
				return nil, fmt.Errorf("%s: a full scan still changes %+v %+v", name, m, d)
			}
			return nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	state := func() store.WorkCompleteState {
		t.Helper()
		rows, err := store.LoadWorkCompleteStates()
		if err != nil {
			t.Fatal(err)
		}
		return rows[id].State
	}
	load := func(stale bool) {
		t.Helper()
		fresh, err := store.LoadSessionRecord(id)
		if err != nil || fresh == nil {
			t.Fatalf("load the session: %v", err)
		}
		committedSessions.Insert(id, *fresh)
		if !stale {
			p.Records.Insert(id, *fresh)
		}
	}
	load(false)
	p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	step("first pass", true)
	if got := state(); got != store.WorkCompleteStateArmed {
		t.Fatalf("armed row: %v", got)
	}

	record.State = core.SessionStateStopped
	if err := store.SaveSuspendedSession(&record); err != nil {
		t.Fatal(err)
	}
	load(true)
	step("suspend with a stale projection", true)
	if got := state(); got != store.WorkCompleteStateDismissed {
		t.Fatalf("the stale busy projection re-armed a suspended session: %v", got)
	}

	record.State = core.SessionStateRunning
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	load(false)
	p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleIdle})
	step("resume, idle", true)
	if got := state(); got != store.WorkCompleteStateDismissed {
		t.Fatalf("quick resume: %v", got)
	}
	p.DashboardIdle.Insert(id, wiretypes.DashboardIdleSnapshot{SubtreeState: core.DashboardIdleBusy, SubtreeAgentBusy: true})
	step("busy arms again", true)
	if got := state(); got != store.WorkCompleteStateArmed {
		t.Fatalf("re-arm: %v", got)
	}
}
