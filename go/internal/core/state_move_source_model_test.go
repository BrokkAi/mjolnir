package core

import (
	"errors"
	"fmt"
	"iter"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
)

// heldSourceState is a finished cross-target Move beside the source it may
// still hold. A run is one stretch of the source's own work, numbered from 0,
// so a capture is current only while it carries the number of the last run.
type heldSourceState struct {
	operation int
	phase     MovePhase
	resolved  bool
	held      bool
	snapshot  bool
	pinned    bool
	cleanup   bool

	source   SessionState
	run      int
	captured int

	restored int
	reused   bool
	wokeHeld bool
}

func (s heldSourceState) Clone() heldSourceState { return s }
func (s heldSourceState) Key() string            { return fmt.Sprintf("%+v", s) }

const heldSourceBound = 2

type heldSourceModel struct{ omitRelease bool }

func (heldSourceModel) Name() string { return "heldSourceModel" }

// parts builds the records production decides from.
func (s heldSourceState) parts() (MoveOperation, SessionRecord) {
	operation := mmOperation(fmt.Sprintf("move-%d", s.operation))
	operation.InPlace, operation.QueueAdmissionStarted = false, false
	operation.Phase, operation.QueueAdmissionFinished = s.phase, s.resolved
	source := retainedSource()
	source.State, source.LifecycleGenerationPinned = s.source, s.pinned
	if s.held {
		held := source
		operation.RecoverySession = &held
	}
	if s.snapshot {
		operation.SourceSnapshot = &MoveSourceSnapshot{}
	}
	if s.cleanup {
		operation.PreparedDestination = &PreparedMoveDestination{State: PreparedDestinationStateCleanupPending{}}
	}
	return operation, source
}

func (s *heldSourceState) record(operation *MoveOperation) {
	s.phase, s.resolved = operation.Phase, operation.QueueAdmissionFinished
	s.held, s.snapshot = operation.RecoverySession != nil, operation.SourceSnapshot != nil
	s.cleanup = operation.PreparedDestination != nil && operation.PreparedDestination.OwnsResource()
}

// release is the store's: the event and the generation in one transaction.
func (s heldSourceState) release() heldSourceState {
	operation, _ := s.parts()
	MoveMachineStep(&operation, MoveMachineEvent{Kind: MoveMachineEventKindSourceReleased})
	s.record(&operation)
	s.pinned = false
	return s
}

func (m heldSourceModel) Moves(s heldSourceState) iter.Seq2[string, heldSourceState] {
	return func(yield func(string, heldSourceState) bool) {
		if s.phase == MovePhaseCompleted {
			return
		}
		operation, source := s.parts()
		if s.source == SessionStateParked && s.run < heldSourceBound {
			next := s
			next.source, next.run = SessionStateRunning, s.run+1
			if operation.HoldsSourceEnvironment() {
				next.wokeHeld = true
				if !m.omitRelease {
					next = next.release()
				}
			}
			if !yield("Wake", next) {
				return
			}
		}
		if s.source == SessionStateRunning {
			next := s
			next.source = SessionStateParked
			// A failed wake and an idle park both end here.
			if !yield("Park", next) {
				return
			}
		}
		if s.cleanup {
			next := s
			next.cleanup = false
			operation, _ := next.parts()
			next.resolved = next.resolved || CancelledMoveLeftSourceIntact(&operation, next.source, next.pinned)
			if !yield("CleanUpDestination", next) {
				return
			}
			return
		}
		if s.operation >= heldSourceBound {
			return
		}
		// Confirming a Move: the same one again, or a new one.
		next := s
		selection := operation.Selection
		if !RetryMoveOperation(&operation, &source, &selection) {
			next.operation++
			next.held, next.snapshot, next.resolved = false, false, false
		}
		// The controller captures unless the held Parked source is retained.
		next.reused = s.source == SessionStateParked && next.held && (next.snapshot || next.pinned)
		if !next.reused {
			next.captured = s.run
			next.held, next.pinned, next.snapshot = true, true, false
		}
		next.restored, next.source = next.captured, SessionStateParked
		for _, end := range []struct {
			name     string
			phase    MovePhase
			released bool
			cleanup  bool
		}{
			{name: "MoveCompletes", phase: MovePhaseCompleted},
			{name: "MoveFailsHoldingSource", phase: MovePhaseFailed, cleanup: true},
			{name: "MoveCancelledHoldingSource", phase: MovePhaseCancelled, cleanup: true},
			{name: "MoveFailsAndReturnsSource", phase: MovePhaseFailed, released: true},
			{name: "MoveCancelledAndReturnsSource", phase: MovePhaseCancelled, released: true},
		} {
			ended := next
			if end.released {
				ended.phase = MovePhaseTransferring
				ended = ended.release()
			}
			ended.phase, ended.cleanup = end.phase, end.cleanup
			operation, _ := ended.parts()
			ended.resolved = CancelledMoveLeftSourceIntact(&operation, ended.source, ended.pinned)
			if !yield(end.name, ended) {
				return
			}
		}
	}
}

func (m heldSourceModel) system() *modelcheck.System[heldSourceState] {
	var initial []heldSourceState
	for _, phase := range []MovePhase{MovePhaseFailed, MovePhaseCancelled} {
		for _, snapshot := range []bool{false, true} {
			for _, cleanup := range []bool{false, true} {
				initial = append(initial, heldSourceState{
					phase: phase, held: true, snapshot: snapshot, pinned: !snapshot, cleanup: cleanup,
					source: SessionStateParked,
				})
			}
		}
	}
	sys := modelcheck.New(initial...).Actor(m)
	sys.Invariant("restored_capture_has_the_last_run", func(s heldSourceState) error {
		if s.phase == MovePhaseCompleted && s.restored != s.run {
			return fmt.Errorf("restored run %d of %d", s.restored, s.run)
		}
		return nil
	})
	sys.Invariant("held_capture_has_the_last_run", func(s heldSourceState) error {
		if s.held && s.captured != s.run {
			return fmt.Errorf("holds run %d of %d", s.captured, s.run)
		}
		return nil
	})
	// Suspend refuses a cancelled Move that neither holds nor settled its source.
	sys.Invariant("released_cancelled_move_settles", func(s heldSourceState) error {
		if s.phase == MovePhaseCancelled && !s.held && !s.cleanup && !s.resolved {
			return errors.New("cancelled Move is neither held nor settled")
		}
		return nil
	})
	sys.Reachable("retry_reuses_a_current_capture", func(s heldSourceState) bool {
		return s.reused && s.phase == MovePhaseCompleted
	})
	sys.Reachable("move_after_a_wake_captures_again", func(s heldSourceState) bool {
		return s.wokeHeld && !s.reused && s.phase == MovePhaseCompleted
	})
	return sys
}

// Hard-won: #2353: a retried Move restored a capture taken before its parked source was woken
func TestRetriedMoveNeverRestoresACaptureOlderThanItsSource(t *testing.T) {
	if res := (heldSourceModel{}).system().Check(t, modelcheck.Options{}); res.Truncated {
		t.Fatal("exploration truncated")
	}
}

func TestWakeThatKeepsTheHeldCaptureMutant(t *testing.T) {
	const property = "restored_capture_has_the_last_run"
	res := (heldSourceModel{omitRelease: true}).system().Explore(modelcheck.Options{})
	if v, ok := res.Violation(property); ok {
		t.Log(modelcheck.FormatViolation(v))
	} else {
		t.Errorf("missing violation %s (truncated=%v)", property, res.Truncated)
	}
}
