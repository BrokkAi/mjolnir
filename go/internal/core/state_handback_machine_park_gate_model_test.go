// Port of mj-core/src/state/handback_machine/park_gate_model.rs.
//
// Parent mailbox and turn facts evolve independently of the park decision.

package core

import (
	"encoding/json"
	"slices"
	"sync"
	"testing"
)

// pgViews are the 32 parent views, built once (Rust's OnceLock).
var pgViews = sync.OnceValue(func() []ManagedSessionSnapshot {
	views := make([]ManagedSessionSnapshot, 32)
	for bits := range views {
		materialized := MaterializedSessionEmpty("parent")
		if bits&4 == 0 {
			materialized.Execution = MaterializedExecutionStateRunning{StartedAtMs: 0}
		}
		if bits&8 != 0 {
			materialized.ActiveTurn = &MaterializedTurn{
				CommandID:         "turn",
				AcceptedOrdinal:   hbU64(1),
				TurnStartPosition: 1,
			}
		}
		if bits&16 != 0 {
			materialized.QueuedPrompts = append(materialized.QueuedPrompts, MaterializedQueuedPrompt{
				CommandID:       "queued",
				Content:         []any{},
				AcceptedOrdinal: hbU64(1),
			})
		}
		latest := 0
		if bits&1 != 0 {
			latest = 1
		}
		undelivered := []string{}
		if bits&2 != 0 {
			undelivered = []string{"report"}
		}
		text, err := json.Marshal(map[string]any{
			"session_id":                     "parent",
			"execution":                      "idle",
			"latest_ordinal":                 latest,
			"latest_digest":                  RelayEventGenesisDigest,
			"acknowledged_through":           0,
			"acknowledged_digest":            RelayEventGenesisDigest,
			"recovery_floor_ordinal":         0,
			"recovery_floor_digest":          RelayEventGenesisDigest,
			"native_session_id":              nil,
			"agent_capabilities":             nil,
			"agent_info":                     nil,
			"config_options":                 []any{},
			"available_commands":             []any{},
			"config":                         map[string]any{},
			"active_prompt":                  nil,
			"queued_prompts":                 []any{},
			"checkpoint_barrier":             nil,
			"checkpoint_ready":               nil,
			"undelivered_mailbox_event_keys": undelivered,
		})
		if err != nil {
			panic(err)
		}
		var operational RelayOperationalState
		if err := json.Unmarshal(text, &operational); err != nil {
			panic(err)
		}
		views[bits] = ManagedSessionSnapshot{
			Materialized: materialized,
			Operational:  NewSharedSnapshot(operational),
		}
	}
	return views
})

// pgParentEnded is `parent_ended`, shared with the other handback models.
func pgParentEnded(accepted, latest, undelivered, idle, active, queued bool) bool {
	bits := 0
	for shift, flag := range []bool{latest, undelivered, idle, active, queued} {
		if flag {
			bits |= 1 << shift
		}
	}
	var acceptedOrdinal *uint64
	if accepted {
		acceptedOrdinal = hbU64(1)
	}
	views := pgViews()
	return ReportTurnEnded("report", acceptedOrdinal, &views[bits])
}

type pgFacts struct {
	accepted, latest, undelivered, idle, active, queued, live bool
}

type pgState struct {
	faults          hbFaultBudget
	daemon          bool
	worker          bool
	accepted        bool
	delivered       bool
	latest          bool
	idle            bool
	active          bool
	queued          bool
	live            bool
	reply           hbOption[pgFacts]
	observed        hbOption[pgFacts]
	parked          bool
	unsafePark      bool
	heldUndelivered bool
	refreshed       bool
}

type pgAction int

const (
	pgActionCrashDaemon pgAction = iota
	pgActionRestartDaemon
	pgActionCrashWorker
	pgActionRestartWorker
	pgActionAccept
	pgActionDeliver
	pgActionAdvance
	pgActionIdle
	pgActionEndActive
	pgActionDrainQueue
	pgActionProcessesExit
	pgActionQuery
	pgActionReply
	pgActionLoseReply
	pgActionRefresh
	pgActionPark
)

var pgAllActions = []pgAction{
	pgActionCrashDaemon, pgActionRestartDaemon, pgActionCrashWorker, pgActionRestartWorker,
	pgActionAccept, pgActionDeliver, pgActionAdvance, pgActionIdle, pgActionEndActive,
	pgActionDrainQueue, pgActionProcessesExit, pgActionQuery, pgActionReply, pgActionLoseReply,
	pgActionRefresh, pgActionPark,
}

func (a pgAction) faults() []hbFault {
	switch a {
	case pgActionCrashDaemon:
		return []hbFault{hbFaultDaemonCrash}
	case pgActionCrashWorker:
		return []hbFault{hbFaultWorkerCrash}
	case pgActionQuery:
		return []hbFault{hbFaultQuery}
	default:
		return nil
	}
}

type parkGateModel struct {
	mutant bool
}

func (m parkGateModel) InitStates() []pgState {
	var required uint64
	for _, action := range pgAllActions {
		for _, fault := range action.faults() {
			required |= fault.bit()
		}
	}
	var states []pgState
	for _, idle := range []bool{false, true} {
		states = append(states, pgState{
			faults: newHBFaultBudget(required, required),
			daemon: true,
			worker: true,
			idle:   idle,
			active: !idle,
			queued: !idle,
			live:   true,
		})
	}
	return states
}

func (m parkGateModel) Actions(s pgState) []pgAction {
	var out []pgAction
	if s.daemon && s.faults.available(hbFaultDaemonCrash) {
		out = append(out, pgActionCrashDaemon)
	}
	if !s.daemon {
		out = append(out, pgActionRestartDaemon)
	}
	if s.worker && s.faults.available(hbFaultWorkerCrash) {
		out = append(out, pgActionCrashWorker)
	}
	if !s.worker {
		out = append(out, pgActionRestartWorker)
	}
	if !s.accepted {
		out = append(out, pgActionAccept)
	}
	if !s.delivered {
		out = append(out, pgActionDeliver)
	}
	if !s.latest {
		out = append(out, pgActionAdvance)
	}
	if !s.idle {
		out = append(out, pgActionIdle)
	}
	if s.active {
		out = append(out, pgActionEndActive)
	}
	if s.queued {
		out = append(out, pgActionDrainQueue)
	}
	if s.live {
		out = append(out, pgActionProcessesExit)
	}
	if s.daemon && s.worker && s.reply.isNone() && s.observed.isNone() {
		out = append(out, pgActionQuery)
	}
	if s.daemon && s.reply.some {
		out = append(out, pgActionReply)
		if s.faults.available(hbFaultQuery) {
			out = append(out, pgActionLoseReply)
		}
	}
	if s.daemon && s.observed.some && !s.refreshed && !s.parked {
		out = append(out, pgActionRefresh)
	}
	if s.daemon && s.observed.some && !s.parked {
		out = append(out, pgActionPark)
	}
	return out
}

func (m parkGateModel) NextState(s pgState, a pgAction) (pgState, bool) {
	n := s
	switch a {
	case pgActionCrashDaemon:
		n.daemon = false
		n.reply = hbOption[pgFacts]{}
		n.observed = hbOption[pgFacts]{}
		n.faults.fire(hbFaultDaemonCrash)
	case pgActionRestartDaemon:
		n.daemon = true
	case pgActionCrashWorker:
		n.worker = false
		n.faults.fire(hbFaultWorkerCrash)
	case pgActionRestartWorker:
		n.worker = true
	case pgActionAccept:
		n.accepted = true
	case pgActionDeliver:
		n.delivered = true
	case pgActionAdvance:
		n.latest = true
	case pgActionIdle:
		n.idle = true
	case pgActionEndActive:
		n.active = false
	case pgActionDrainQueue:
		n.queued = false
	case pgActionProcessesExit:
		n.live = false
	case pgActionQuery:
		n.reply = hbSomeOf(pgFacts{s.accepted, s.latest, !s.delivered, s.idle, s.active, s.queued, s.live})
	case pgActionReply:
		if !s.reply.some {
			return pgState{}, false
		}
		f := s.reply.value
		n.heldUndelivered = n.heldUndelivered || (f.accepted && f.latest && f.undelivered && f.idle &&
			!f.active && !f.queued && f.live &&
			!pgParentEnded(f.accepted, f.latest, f.undelivered, f.idle, f.active, f.queued))
		n.observed = s.reply
		n.reply = hbOption[pgFacts]{}
	case pgActionLoseReply:
		n.reply = hbOption[pgFacts]{}
		n.faults.fire(hbFaultQuery)
	case pgActionRefresh:
		n.observed = hbOption[pgFacts]{}
		n.refreshed = true
	case pgActionPark:
		if !s.observed.some {
			return pgState{}, false
		}
		f := s.observed.value
		wait := f.live && !pgParentEnded(f.accepted, f.latest, f.undelivered && !m.mutant, f.idle, f.active, f.queued)
		image := ChildFinishImage{ReportFact: ReportFactTold{}, ParentWait: &wait}
		if !slices.Contains(SettleChildStep(&image), ChildEffectOf(ChildEffectKindPark)) {
			return pgState{}, false
		}
		n.parked = true
		n.unsafePark = s.live && (!s.accepted || !s.delivered || !s.latest || !s.idle || s.active || s.queued)
	}
	return n, true
}

func (m parkGateModel) Properties() []ModelProperty[pgState] {
	properties := []ModelProperty[pgState]{
		ModelAlwaysProperty("safe_park", func(s pgState) bool { return !s.unsafePark }),
	}
	for _, action := range pgAllActions {
		for _, fault := range action.faults() {
			switch fault {
			case hbFaultDaemonCrash:
				properties = append(properties, ModelSometimesProperty("daemon_crash", func(s pgState) bool {
					return s.faults.hasFired(hbFaultDaemonCrash)
				}))
			case hbFaultWorkerCrash:
				properties = append(properties, ModelSometimesProperty("worker_crash", func(s pgState) bool {
					return s.faults.hasFired(hbFaultWorkerCrash)
				}))
			case hbFaultQuery:
				properties = append(properties, ModelSometimesProperty("query_reply_loss", func(s pgState) bool {
					return s.faults.hasFired(hbFaultQuery)
				}))
			default:
				panic("add a witness for each action fault")
			}
		}
	}
	return properties
}

func (m parkGateModel) Key(s pgState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m parkGateModel) ValueKey(s pgState) any { return s }

func TestParentFactsGateParking(t *testing.T) {
	t.Parallel()
	m := parkGateModel{mutant: false}
	modelAssertAcyclic(t, m)
	c := modelCheck(m, 0)
	t.Logf("model_metrics states=%d unique=%d", c.StateCount(), c.UniqueStateCount())
	c.AssertProperties(t)
}

func TestUndeliveredReportIsIgnoredMutant(t *testing.T) {
	t.Parallel()
	m := parkGateModel{mutant: true}
	c := modelCheck(m, 0)
	for _, p := range c.model.Properties() {
		if p.Expectation == ModelSometimes {
			c.AssertAnyDiscovery(t, p.Name)
		}
	}
	c.AssertAnyDiscovery(t, "safe_park")
}
