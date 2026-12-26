// Port of mj-core/src/state/handback_machine/local_finish_model.rs.
//
// All combinations of facts at the worker's local-finish boundary.

package core

import (
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
)

type lfState struct {
	mask uint8
}

type lfMutant int

const (
	lfMutantNone lfMutant = iota
	lfMutantBusy
	lfMutantReview
	lfMutantUnfinished
	lfMutantMissingHandback
	lfMutantIncomplete
	lfMutantEmptyWake
	lfMutantWrongSource
)

type localModel struct {
	mutant lfMutant
}

func (m localModel) facts(s lfState, mutate bool) LocalTurnFacts {
	bit := func(n uint) bool { return s.mask&(1<<n) != 0 }
	return LocalTurnFacts{
		Busy:              bit(0) && (!mutate || m.mutant != lfMutantBusy),
		ReviewOpen:        bit(1) && (!mutate || m.mutant != lfMutantReview),
		Unfinished:        bit(2) && (!mutate || m.mutant != lfMutantUnfinished),
		HandbackRequired:  bit(3) && (!mutate || m.mutant != lfMutantMissingHandback),
		HasHandback:       bit(4),
		IncompleteMessage: bit(5) && (!mutate || m.mutant != lfMutantIncomplete),
		EmptyMailboxWake:  bit(6) && (!mutate || m.mutant != lfMutantEmptyWake),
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

func (s lfState) Clone() lfState { return s }

func (s lfState) Key() string { return fmt.Sprintf("mask=%d\n", s.mask) }

func (m localModel) system() *modelcheck.System[lfState] {
	sys := modelcheck.New(m.InitStates()...)
	sys.Invariant("daemon_owned_turn_is_not_reported_locally", func(s lfState) error {
		facts := m.facts(s, false)
		blocked := facts.Busy ||
			facts.ReviewOpen ||
			facts.Unfinished ||
			(facts.HandbackRequired && !facts.HasHandback) ||
			(!facts.HasHandback && (facts.IncompleteMessage || facts.EmptyMailboxWake))
		_, deferred := m.decision(s).(LocalFinishDeferToDaemon)
		if blocked && !deferred {
			return fmt.Errorf("blocked turn reported locally")
		}
		return nil
	})
	sys.Invariant("source_matches_handback", func(s lfState) error {
		switch decision := m.decision(s).(type) {
		case LocalFinishReport:
			if (decision.Source == FinishSourceHandback) != m.facts(s, false).HasHandback {
				return fmt.Errorf("incorrect finish source")
			}
			return nil
		case LocalFinishDeferToDaemon:
			return nil
		}
		panic("unclassified local finish")
	})
	sys.Reachable("clean_turn_is_reportable", func(s lfState) bool {
		_, reported := m.decision(s).(LocalFinishReport)
		return reported
	})
	return sys.Acyclic("acyclic")
}

func TestLocalFinishUsesOnlyWorkerOwnedCompletedTurns(t *testing.T) {
	t.Parallel()
	model := localModel{mutant: lfMutantNone}
	res := model.system().Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
}

func lfMutantCaught(t *testing.T, mutant lfMutant) {
	t.Helper()
	res := (localModel{mutant: mutant}).system().Explore(modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	if v, ok := res.Violation("daemon_owned_turn_is_not_reported_locally"); !ok {
		t.Fatal("mutant survived")
	} else {
		t.Log(modelcheck.FormatViolation(v))
	}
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

func TestIncompleteMessageReportsLocallyMutant(t *testing.T) {
	t.Parallel()
	lfMutantCaught(t, lfMutantIncomplete)
}

func TestEmptyWakeReportsLocallyMutant(t *testing.T) {
	t.Parallel()
	lfMutantCaught(t, lfMutantEmptyWake)
}

func TestWrongFinishSourceMutant(t *testing.T) {
	t.Parallel()
	res := (localModel{mutant: lfMutantWrongSource}).system().Explore(modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	if v, ok := res.Violation("source_matches_handback"); !ok {
		t.Fatal("mutant survived")
	} else {
		t.Log(modelcheck.FormatViolation(v))
	}
}
