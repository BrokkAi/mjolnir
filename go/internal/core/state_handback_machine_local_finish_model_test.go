// Port of mj-core/src/state/handback_machine/local_finish_model.rs.
//
// All combinations of facts at the worker's local-finish boundary.

package core

import "testing"

type lfState struct {
	mask uint8
}

// lfAction is the Rust empty enum: the model has no actions.
type lfAction struct{}

type lfMutant int

const (
	lfMutantNone lfMutant = iota
	lfMutantBusy
	lfMutantReview
	lfMutantUnfinished
	lfMutantMissingHandback
	lfMutantResumed
	lfMutantEmptyWake
	lfMutantWrongSource
)

type localModel struct {
	mutant lfMutant
}

func (m localModel) facts(s lfState, mutate bool) LocalTurnFacts {
	bit := func(n uint) bool { return s.mask&(1<<n) != 0 }
	return LocalTurnFacts{
		Busy:             bit(0) && (!mutate || m.mutant != lfMutantBusy),
		ReviewOpen:       bit(1) && (!mutate || m.mutant != lfMutantReview),
		Unfinished:       bit(2) && (!mutate || m.mutant != lfMutantUnfinished),
		HandbackRequired: bit(3) && (!mutate || m.mutant != lfMutantMissingHandback),
		HasHandback:      bit(4),
		ResumedMessage:   bit(5) && (!mutate || m.mutant != lfMutantResumed),
		EmptyMailboxWake: bit(6) && (!mutate || m.mutant != lfMutantEmptyWake),
	}
}

func (m localModel) decision(s lfState) LocalFinish {
	facts := m.facts(s, true)
	result := LocalFinishDecision(&facts)
	if report, ok := result.(LocalFinishReport); ok && m.mutant == lfMutantWrongSource {
		if report.Source == FinishSourceHandback {
			return LocalFinishReport{Source: FinishSourceLastMessage}
		}
		return LocalFinishReport{Source: FinishSourceHandback}
	}
	return result
}

func (m localModel) InitStates() []lfState {
	states := make([]lfState, 128)
	for mask := range states {
		states[mask] = lfState{mask: uint8(mask)}
	}
	return states
}

func (m localModel) Actions(lfState) []lfAction { return nil }

func (m localModel) NextState(lfState, lfAction) (lfState, bool) {
	panic("the model has no actions")
}

func (m localModel) Properties() []ModelProperty[lfState] {
	return []ModelProperty[lfState]{
		ModelAlwaysProperty("daemon_owned_turn_is_not_reported_locally", func(s lfState) bool {
			facts := m.facts(s, false)
			blocked := facts.Busy ||
				facts.ReviewOpen ||
				facts.Unfinished ||
				(facts.HandbackRequired && !facts.HasHandback) ||
				(!facts.HasHandback && (facts.ResumedMessage || facts.EmptyMailboxWake))
			_, deferred := m.decision(s).(LocalFinishDeferToDaemon)
			return !blocked || deferred
		}),
		ModelAlwaysProperty("source_matches_handback", func(s lfState) bool {
			switch decision := m.decision(s).(type) {
			case LocalFinishReport:
				return (decision.Source == FinishSourceHandback) == m.facts(s, false).HasHandback
			case LocalFinishDeferToDaemon:
				return true
			}
			panic("unclassified local finish")
		}),
		ModelSometimesProperty("clean_turn_is_reportable", func(s lfState) bool {
			_, reported := m.decision(s).(LocalFinishReport)
			return reported
		}),
	}
}

func (m localModel) Key(s lfState) string { return modelKey(s) }

// ValueKey identifies a state by its value: no field is a slice, map or
// function.
func (m localModel) ValueKey(s lfState) any { return s }

func TestLocalFinishUsesOnlyWorkerOwnedCompletedTurns(t *testing.T) {
	t.Parallel()
	model := localModel{mutant: lfMutantNone}
	modelAssertAcyclic(t, model)
	checker := modelCheck(model, 0)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	checker.AssertProperties(t)
}

func lfMutantCaught(t *testing.T, mutant lfMutant) {
	t.Helper()
	checker := modelCheck(localModel{mutant: mutant}, 0)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	t.Logf("%v", checker.AssertAnyDiscovery(t, "daemon_owned_turn_is_not_reported_locally").IntoActions())
}

func TestBusyTurnReportsLocallyMutant(t *testing.T) {
	t.Parallel()
	lfMutantCaught(t, lfMutantBusy)
}

func TestReviewTurnReportsLocallyMutant(t *testing.T) {
	t.Parallel()
	lfMutantCaught(t, lfMutantReview)
}

func TestUnfinishedTurnReportsLocallyMutant(t *testing.T) {
	t.Parallel()
	lfMutantCaught(t, lfMutantUnfinished)
}

func TestMissingHandbackReportsLocallyMutant(t *testing.T) {
	t.Parallel()
	lfMutantCaught(t, lfMutantMissingHandback)
}

func TestResumedSuffixReportsLocallyMutant(t *testing.T) {
	t.Parallel()
	lfMutantCaught(t, lfMutantResumed)
}

func TestEmptyWakeReportsLocallyMutant(t *testing.T) {
	t.Parallel()
	lfMutantCaught(t, lfMutantEmptyWake)
}

func TestWrongFinishSourceMutant(t *testing.T) {
	t.Parallel()
	checker := modelCheck(localModel{mutant: lfMutantWrongSource}, 0)
	t.Logf("model_metrics states=%d unique=%d", checker.StateCount(), checker.UniqueStateCount())
	t.Logf("%v", checker.AssertAnyDiscovery(t, "source_matches_handback").IntoActions())
}
