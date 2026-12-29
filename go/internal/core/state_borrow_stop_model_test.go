package core

import (
	"fmt"
	"iter"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
)

// The closing orchestrator and its peer both borrow from owner. A second,
// retired child of closing always needs cleanup. The variable branch is
// closing -> worker -> reviewer, with IDs ordered leaf first.
type borrowerStopState struct {
	registered, retired, stopped, rebound bool
	root                                  string
	roots, notices                        []string
}

func (s borrowerStopState) Clone() borrowerStopState {
	s.roots, s.notices = slices.Clone(s.roots), slices.Clone(s.notices)
	return s
}
func (s borrowerStopState) Key() string { return fmt.Sprintf("%+v", s) }

type borrowerStopModel struct{ mutant string }

func (borrowerStopModel) Name() string { return "borrowerStopModel" }

func (m borrowerStopModel) Moves(s borrowerStopState) iter.Seq2[string, borrowerStopState] {
	return func(yield func(string, borrowerStopState) bool) {
		if s.root != "" {
			return
		}
		if !s.registered && !s.stopped && !s.rebound {
			next := s
			next.registered = true
			if !yield("RegisterReviewer", next) {
				return
			}
		}
		if !s.stopped && !s.rebound {
			next := s
			next.stopped = true
			if !yield("StopWorker", next) {
				return
			}
		}
		if !s.rebound {
			next := s
			next.rebound = true
			if !yield("RebindWorkerElsewhere", next) {
				return
			}
		}

		active := func(id, parent string) BoundSubagent {
			return BoundSubagent{OwnerID: "owner", ID: id, ParentID: parent, State: SessionStateRunning, Kind: SubagentKindWorker}
		}
		bound := []BoundSubagent{active("closing", "owner"), active("peer", "owner")}
		if s.registered && m.mutant != "directOnly" {
			reviewer := active("reviewer", "worker")
			reviewer.Kind, reviewer.ParentRetired = SubagentKindReviewer, s.retired
			bound = append(bound, reviewer)
		}
		bound = append(bound, BoundSubagent{OwnerID: "owner", ID: "stale", ParentID: "closing", Retired: true})
		if !s.rebound {
			w := active("worker", "closing")
			w.Retired = s.retired
			if s.stopped && m.mutant != "includeStopped" {
				w.State = SessionStateStopped
			}
			bound = append(bound, w)
		}
		for _, root := range []string{"closing", "owner"} {
			next := s
			next.root = root
			if m.mutant == "scanPeers" {
				root = "owner"
			}
			roots, notices := BorrowerStops(root, bound)
			next.roots = roots
			for _, notice := range notices {
				next.notices = append(next.notices, notice.ID)
			}
			if !yield("Close "+next.root, next) {
				return
			}
		}
	}
}

func (m borrowerStopModel) system() *modelcheck.System[borrowerStopState] {
	sys := modelcheck.New(borrowerStopState{}, borrowerStopState{retired: true}).Actor(m)
	sys.Invariant("skip_stopped", func(s borrowerStopState) error {
		if s.stopped && !s.retired && slices.Contains(s.roots, "worker") {
			return fmt.Errorf("stopped worker in %v", s.roots)
		}
		return nil
	})
	sys.Invariant("descendants_only", func(s borrowerStopState) error {
		if s.root != "closing" {
			return nil
		}
		for _, ids := range [][]string{s.roots, s.notices} {
			for _, id := range ids {
				if id == "peer" || id == "closing" || (s.rebound && (id == "worker" || id == "reviewer")) {
					return fmt.Errorf("unrelated %s in %v", id, ids)
				}
			}
		}
		return nil
	})
	sys.Invariant("recursive_coverage", func(s borrowerStopState) error {
		if s.root == "" {
			return nil
		}
		var roots, notices []string
		if s.root == "owner" {
			roots = []string{"closing", "peer"}
			notices = []string{"closing", "peer"}
			// Even a retired parent can leave a live reviewer behind.
			if s.rebound && s.registered {
				roots = append(roots, "reviewer")
			}
		} else {
			roots = []string{"stale"}
			if !s.rebound {
				if s.retired || !s.stopped {
					roots = append(roots, "worker")
				} else if s.registered {
					roots = []string{"reviewer", "stale"}
				}
			}
		}
		if s.registered && !s.retired && (!s.rebound || s.root == "owner") {
			notices = append(notices, "reviewer")
		}
		if !s.rebound && !s.stopped && !s.retired {
			notices = append(notices, "worker")
		}
		if !slices.Equal(s.roots, roots) || !slices.Equal(s.notices, notices) {
			return fmt.Errorf("roots %v notices %v, want %v and %v", s.roots, s.notices, roots, notices)
		}
		return nil
	})
	return sys
}

func TestBorrowerStops(t *testing.T) {
	if res := (borrowerStopModel{}).system().Check(t, modelcheck.Options{}); res.Truncated {
		t.Fatal("exploration truncated")
	}
}

func TestBorrowerStopsMutants(t *testing.T) {
	for _, tc := range []struct{ mutant, property string }{
		{"includeStopped", "skip_stopped"},
		{"scanPeers", "descendants_only"},
		{"directOnly", "recursive_coverage"},
	} {
		res := (borrowerStopModel{tc.mutant}).system().Explore(modelcheck.Options{})
		if v, ok := res.Violation(tc.property); ok {
			t.Log(modelcheck.FormatViolation(v))
		} else {
			t.Errorf("%s missing violation %s (truncated=%v)", tc.mutant, tc.property, res.Truncated)
		}
	}
}
