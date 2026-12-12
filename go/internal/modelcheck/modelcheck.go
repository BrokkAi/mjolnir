// SPDX-License-Identifier: Apache-2.0

package modelcheck

import (
	"fmt"
	"iter"
	"testing"
)

// State is a model state. A state is an ordinary Go value that may hold
// protos or other mutable data; the engine never mutates one it has stored.
//
// Clone and Key (like Actor.Moves and the properties) are called from several
// goroutines at once unless Options.Workers is 1. Different states may share
// data copy-on-write, so any memoization, on a state or on data shared between
// states, must be filled in eagerly or synchronized (sync.Once, atomics).
// None of them may end the goroutine they run on (t.FailNow, t.Fatal,
// require.*): that is detected and reported as a panic, but cannot be resumed.
type State[S any] interface {
	// Clone returns a deep copy that shares no mutable data with the receiver.
	Clone() S

	// Key identifies the state: two states with the same Key are the same
	// state. It must be deterministic (sort map keys, never range over a map
	// into the output). Make it multi-line, one fact per line, with the same
	// facts on the same line numbers in every state: violation traces show
	// only the lines that changed between steps, so a readable Key is what
	// makes a trace readable.
	Key() string
}

// Actor is one participant in the model. Moves yields the states reachable
// from s by a single step of this actor, each under a name of the form
// "<verb> <target>", for example "failover p1". Coverage groups by verb.
//
// The engine passes Moves a state it may mutate, but an actor that yields
// several successors from one call must still build each from its own copy.
// Moves must be deterministic: states are not kept, they are rebuilt by
// running Moves again, so the engine panics if a replay does not reproduce
// what was explored. Move names should be unique per actor per state so that a
// trace is readable; if two moves share a name they are told apart by the order
// they are yielded in.
type Actor[S any] interface {
	Name() string
	Moves(s S) iter.Seq2[string, S]
}

type invariant[S any] struct {
	name string
	ok   func(S) error
}

type reachable[S any] struct {
	name string
	goal func(S) bool
}

type acyclic struct {
	name   string
	actors []string
}

type recoverable[S any] struct {
	name   string
	goal   func(S) bool
	actors []string
}

// System is a model under construction: initial states, actors and
// properties. Build one with New and the chained methods, then Explore it.
type System[S State[S]] struct {
	initial      []S
	actors       []Actor[S]
	names        map[string]bool
	invariants   []invariant[S]
	recoverables []recoverable[S]
	reachables   []reachable[S]
	acyclics     []acyclic
}

// New starts a system from one or more initial states.
func New[S State[S]](initial ...S) *System[S] {
	return &System[S]{initial: initial, names: map[string]bool{}}
}

// Actor registers a. Registering two actors with the same name panics.
func (sys *System[S]) Actor(a Actor[S]) *System[S] {
	if sys.names[a.Name()] {
		panic(fmt.Sprintf("modelcheck: duplicate actor %q", a.Name()))
	}
	sys.names[a.Name()] = true
	sys.actors = append(sys.actors, a)
	return sys
}

// Attach registers an actor over a component C of the system state, so a
// component model can be written once against its own state type. get
// projects the component out of a system state. set receives a fresh clone of
// the system state and the component the actor produced, and returns the
// system state with the component replaced; it may mutate and return that
// clone. The attached actor keeps a's name.
func (sys *System[S]) Attach[C State[C]](get func(S) C, set func(S, C) S, a Actor[C]) *System[S] {
	return sys.Actor(attached[S, C]{get: get, set: set, inner: a})
}

type attached[S State[S], C State[C]] struct {
	get   func(S) C
	set   func(S, C) S
	inner Actor[C]
}

func (at attached[S, C]) Name() string { return at.inner.Name() }

func (at attached[S, C]) Moves(s S) iter.Seq2[string, S] {
	return func(yield func(string, S) bool) {
		for name, c := range at.inner.Moves(at.get(s)) {
			if !yield(name, at.set(s.Clone(), c)) {
				return
			}
		}
	}
}

// Invariant requires ok to return nil in every reachable state. Only the
// shallowest violating state is reported. ok is pure and may run on several
// goroutines at once (see State); return an error rather than calling
// t.FailNow, which would end an exploration worker.
func (sys *System[S]) Invariant(name string, ok func(S) error) *System[S] {
	sys.invariants = append(sys.invariants, invariant[S]{name: name, ok: ok})
	return sys
}

// Recoverable requires that from every reachable state some path made only of
// moves by the named actors reaches a state where goal holds. With no actors
// named, all registered actors count. A state with no such path is a trap, so
// naming only the actors that are expected to do the recovering checks that the
// system does not depend on anything else going right. Explore panics if a
// named actor is not registered. goal is pure and may run on several
// goroutines at once (see State); it must not call t.FailNow.
func (sys *System[S]) Recoverable(name string, goal func(S) bool, actors ...string) *System[S] {
	sys.recoverables = append(
		sys.recoverables,
		recoverable[S]{name: name, goal: goal, actors: actors},
	)
	return sys
}

// Reachable requires at least one reachable state to satisfy goal. Like
// invariants, goal must be pure and safe for concurrent calls.
func (sys *System[S]) Reachable(name string, goal func(S) bool) *System[S] {
	sys.reachables = append(sys.reachables, reachable[S]{name, goal})
	return sys
}

// Acyclic requires the graph of moves by the named actors to contain no cycle.
// With no actors named all actors count. Explore panics for unknown actors.
func (sys *System[S]) Acyclic(name string, actors ...string) *System[S] {
	sys.acyclics = append(sys.acyclics, acyclic{name, actors})
	return sys
}

// Options bounds an exploration.
type Options struct {
	MaxStates int // 0 means 1_000_000
	MaxDepth  int // 0 means unbounded

	// StopOnViolation stops after an invariant violation is discovered.
	StopOnViolation bool
	// StopOnProperty stops after the named invariant fails or reachable goal holds.
	StopOnProperty string

	// Workers is how many goroutines expand states concurrently. 0 means
	// runtime.GOMAXPROCS(0). Results are identical for every value; 1 runs
	// everything on the calling goroutine. With more than one, Moves, Clone,
	// Key and the properties run on several goroutines at once, so existing
	// models become concurrent by default: memoization on states, including
	// data shared copy-on-write between them, must be eager or synchronized,
	// and none of them may call t.FailNow (see State). Use 1 to debug.
	Workers int

	// ExactKeys deduplicates on the full Key string. By default states are
	// deduplicated on a 128-bit hash of their Key, which uses far less memory
	// but would silently merge two different states whose hashes collide (a
	// chance of about 2^-69 per billion states). Set this to rule that out when
	// debugging; counts must be the same either way.
	ExactKeys bool
}

// Step is one position in a trace: the move that produced State.
type Step[S any] struct {
	Actor, Move string
	State       S
}

// Violation is a failed property with the evidence for it.
type Violation[S any] struct {
	Property   string
	Kind       string    // "invariant", "recoverable", "reachable", or "acyclic"
	Err        error     // invariant or reachable failure
	Trace      []Step[S] // path from an initial state; Trace[0] has empty Actor and Move
	CycleStart int       // acyclic only: index of the first step in the cycle
	Exits      []Step[S] // recoverable only: every move available in the trap state
}

// Result summarises an exploration.
type Result[S any] struct {
	States, Edges int
	Truncated     bool                 // exploration stopped with an unknown frontier
	Violations    []Violation[S]       // invariants, recoverables, reachables, then acyclic properties
	Witnesses     map[string][]Step[S] // shortest trace to each reachable goal that was found
	Coverage      map[string]int       // "actor/verb" -> times the move was taken; verb is the move name up to its first space
}

// Violation returns the first violation of the named property, if any.
func (res Result[S]) Violation(property string) (Violation[S], bool) {
	for _, v := range res.Violations {
		if v.Property == property {
			return v, true
		}
	}
	return Violation[S]{}, false
}

// Witness returns a shortest trace to the named reachable goal, if found.
func (res Result[S]) Witness(property string) ([]Step[S], bool) {
	trace, ok := res.Witnesses[property]
	return trace, ok
}

// Check explores the system and reports every violation through t.Errorf as a
// formatted trace.
func (sys *System[S]) Check(t testing.TB, opts Options) Result[S] {
	t.Helper()
	res := sys.Explore(opts)
	for _, v := range res.Violations {
		t.Errorf("%s", FormatViolation(v))
	}
	t.Logf("modelcheck: %d states, %d edges, truncated=%v", res.States, res.Edges, res.Truncated)
	return res
}
