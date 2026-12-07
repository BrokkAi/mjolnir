// Port of mj-core/src/model_check.rs, with the part of Stateright the
// protocol models use.
//
// Test-only helpers shared by the protocol models that Stateright checks.
// See `.agents/plans/model-checked-relay-and-mailbox.md`.
//
// The models are written against Stateright's Model trait and checked with
// its breadth-first checker. Go has no Stateright, so this file holds the
// small explicit-state checker the models need: breadth-first exploration of
// every state reachable from the initial states, each property evaluated in
// every state, and the shortest path to the first state that discovers a
// property (an `always` property's counterexample, a `sometimes` property's
// example). A state is identified by Model.Key, the Go form of Rust's Hash
// and Eq on the state.

package core

import (
	"fmt"
	"strings"
	"testing"
)

// Model is Stateright's Model trait.
type Model[S, A any] interface {
	InitStates() []S
	// Actions lists the actions enabled in state, in the order Rust pushes
	// them.
	Actions(state S) []A
	// NextState is Rust's next_state: false is None, no transition.
	NextState(state S, action A) (S, bool)
	Properties() []ModelProperty[S]
	// Key identifies a state, as Hash and Eq do in Rust.
	Key(state S) string
}

// modelValueKeyed is implemented by a model whose states are comparable Go
// values (no slice, map or function inside): the checker then identifies a
// state by the value ValueKey returns, usually the state itself, which hashes
// far faster than the text Key renders. Key stays required for the models
// that cannot, and for reports.
type modelValueKeyed[S any] interface {
	ValueKey(state S) any
}

// modelIdentity is what the checker tells states apart by.
func modelIdentity[S, A any](model Model[S, A], state S) any {
	if keyed, ok := model.(modelValueKeyed[S]); ok {
		return keyed.ValueKey(state)
	}
	return model.Key(state)
}

// modelWithinBoundary is Rust's within_boundary, which a model may define; a
// model without it has no boundary.
type modelWithinBoundary[S any] interface {
	WithinBoundary(state S) bool
}

func withinBoundary[S, A any](model Model[S, A], state S) bool {
	if bounded, ok := model.(modelWithinBoundary[S]); ok {
		return bounded.WithinBoundary(state)
	}
	return true
}

// ModelExpectation is Stateright's Expectation.
type ModelExpectation uint8

const (
	// ModelAlways: the condition must hold in every reachable state; a
	// discovery is a state where it does not.
	ModelAlways ModelExpectation = iota
	// ModelSometimes: the condition must hold in some reachable state; a
	// discovery is a state where it does.
	ModelSometimes
)

// ModelProperty is Stateright's Property.
type ModelProperty[S any] struct {
	Expectation ModelExpectation
	Name        string
	Condition   func(state S) bool
}

// ModelAlwaysProperty is Property::always.
func ModelAlwaysProperty[S any](name string, condition func(S) bool) ModelProperty[S] {
	return ModelProperty[S]{Expectation: ModelAlways, Name: name, Condition: condition}
}

// ModelSometimesProperty is Property::sometimes.
func ModelSometimesProperty[S any](name string, condition func(S) bool) ModelProperty[S] {
	return ModelProperty[S]{Expectation: ModelSometimes, Name: name, Condition: condition}
}

// ModelStep is one element of a Path: a state and the action that led to it
// (nil for the initial state).
type ModelStep[S, A any] struct {
	State  S
	Action *A
}

// ModelPath is Stateright's Path.
type ModelPath[S, A any] []ModelStep[S, A]

// IntoActions is Path::into_actions.
func (p ModelPath[S, A]) IntoActions() []A {
	var actions []A
	for _, step := range p {
		if step.Action != nil {
			actions = append(actions, *step.Action)
		}
	}
	return actions
}

type modelNode[S, A any] struct {
	state  S
	parent *modelNode[S, A]
	action *A
	// depth is the number of states on the path from an initial state, which
	// has depth 1, as Stateright counts it.
	depth int
}

// ModelChecker is Stateright's Checker after join: the breadth-first search
// ran to completion.
type ModelChecker[S, A any] struct {
	model       Model[S, A]
	discoveries map[string]*modelNode[S, A]
	// generated counts every state the search produced, duplicates included;
	// unique counts the distinct ones.
	generated, unique int
}

// UniqueStateCount is Checker::unique_state_count.
func (c *ModelChecker[S, A]) UniqueStateCount() int { return c.unique }

// StateCount is Checker::state_count: every state generated, duplicates
// included.
func (c *ModelChecker[S, A]) StateCount() int { return c.generated }

// Discovery is Checker::discovery: the path to a discovery of the named
// property, if the search made one.
func (c *ModelChecker[S, A]) Discovery(name string) (ModelPath[S, A], bool) {
	node, found := c.discoveries[name]
	if !found {
		return nil, false
	}
	return c.path(node), true
}

// ModelCheckBFS is model.checker().spawn_bfs().join().
func ModelCheckBFS[S, A any](model Model[S, A]) *ModelChecker[S, A] {
	return ModelCheckBFSToDepth(model, 0)
}

// ModelCheckBFSToDepth is model.checker().target_max_depth(depth).spawn_bfs()
// .join(): a state at depth targetMaxDepth (initial states have depth 1) is
// checked but not expanded. Zero means no limit.
func ModelCheckBFSToDepth[S, A any](model Model[S, A], targetMaxDepth int) *ModelChecker[S, A] {
	checker := &ModelChecker[S, A]{model: model, discoveries: map[string]*modelNode[S, A]{}}
	properties := model.Properties()
	visited := map[any]bool{}
	var queue []*modelNode[S, A]
	for _, state := range model.InitStates() {
		if !withinBoundary(model, state) {
			continue
		}
		checker.generated++
		key := modelIdentity(model, state)
		if visited[key] {
			continue
		}
		visited[key] = true
		checker.unique++
		queue = append(queue, &modelNode[S, A]{state: state, depth: 1})
	}
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		for _, property := range properties {
			if _, found := checker.discoveries[property.Name]; found {
				continue
			}
			holds := property.Condition(node.state)
			if (property.Expectation == ModelAlways && !holds) || (property.Expectation == ModelSometimes && holds) {
				checker.discoveries[property.Name] = node
			}
		}
		if len(checker.discoveries) == len(properties) {
			break
		}
		if targetMaxDepth != 0 && node.depth >= targetMaxDepth {
			continue
		}
		for _, action := range model.Actions(node.state) {
			next, ok := model.NextState(node.state, action)
			if !ok || !withinBoundary(model, next) {
				continue
			}
			checker.generated++
			key := modelIdentity(model, next)
			if visited[key] {
				continue
			}
			visited[key] = true
			checker.unique++
			action := action
			queue = append(queue, &modelNode[S, A]{state: next, parent: node, action: &action, depth: node.depth + 1})
		}
	}
	return checker
}

func (c *ModelChecker[S, A]) path(node *modelNode[S, A]) ModelPath[S, A] {
	var reversed ModelPath[S, A]
	for ; node != nil; node = node.parent {
		reversed = append(reversed, ModelStep[S, A]{State: node.state, Action: node.action})
	}
	path := make(ModelPath[S, A], len(reversed))
	for i, step := range reversed {
		path[len(reversed)-1-i] = step
	}
	return path
}

// AssertProperties is Checker::assert_properties: no always property has a
// counterexample, and every sometimes property has an example.
func (c *ModelChecker[S, A]) AssertProperties(t *testing.T) {
	t.Helper()
	for _, property := range c.model.Properties() {
		node, found := c.discoveries[property.Name]
		switch {
		case property.Expectation == ModelAlways && found:
			t.Errorf("always property %q has a counterexample: %v", property.Name, c.path(node).IntoActions())
		case property.Expectation == ModelSometimes && !found:
			t.Errorf("sometimes property %q has no example", property.Name)
		}
	}
}

// AssertAnyDiscovery is Checker::assert_any_discovery: the path to a
// discovery of the named property, which must exist.
func (c *ModelChecker[S, A]) AssertAnyDiscovery(t *testing.T, name string) ModelPath[S, A] {
	t.Helper()
	node, found := c.discoveries[name]
	if !found {
		t.Fatalf("no discovery for property %q", name)
	}
	return c.path(node)
}

// AssertNoDiscovery is Checker::assert_no_discovery.
func (c *ModelChecker[S, A]) AssertNoDiscovery(t *testing.T, name string) {
	t.Helper()
	if node, found := c.discoveries[name]; found {
		t.Fatalf("property %q has a discovery: %v", name, c.path(node).IntoActions())
	}
}

// assertAcyclic panics (fails the test) with a report if any state reachable
// from model's initial states can reach itself again.
//
// Stateright's `eventually` treats a revisited state as nonterminal, so a
// retry loop that never settles passes it. The protocol models instead spend
// a budget on every environment action that can recur, and never enable an
// action that leaves the state unchanged. A cycle then means the protocol can
// loop forever without settling, or the model left a recurring action
// without a budget. Once this passes, every execution ends in a terminal
// state (see isTerminal), so `always(!is_terminal || settled)` covers
// every execution. States are identified by Model.Key.
func assertAcyclic[S, A any](t *testing.T, model Model[S, A]) {
	t.Helper()
	if report, found := findCycle(model); found {
		t.Fatal(report)
	}
}

// findCycle is the depth-first search behind assertAcyclic. It returns the
// actions leading into the first cycle found, the cycle's actions, and the
// state where the cycle starts; mutant tests use it to show a livelock is
// caught.
func findCycle[S, A any](model Model[S, A]) (string, bool) {
	type frame struct {
		state      S
		key        any
		via        *A
		unexplored []modelTransition[S, A]
	}
	const (
		onPath = iota + 1
		done
	)
	marks := map[any]int{}
	for _, init := range model.InitStates() {
		if !withinBoundary(model, init) {
			continue
		}
		key := modelIdentity(model, init)
		if _, seen := marks[key]; seen {
			continue
		}
		marks[key] = onPath
		path := []frame{{state: init, key: key, unexplored: modelSuccessors(model, init)}}
		for len(path) > 0 {
			top := &path[len(path)-1]
			if len(top.unexplored) == 0 {
				marks[top.key] = done
				path = path[:len(path)-1]
				continue
			}
			last := len(top.unexplored) - 1
			transition := top.unexplored[last]
			top.unexplored = top.unexplored[:last]
			key := modelIdentity(model, transition.next)
			switch marks[key] {
			case onPath:
				start := -1
				for i := range path {
					if path[i].key == key {
						start = i
						break
					}
				}
				var into, cycle []A
				for _, f := range path[1 : start+1] {
					if f.via != nil {
						into = append(into, *f.via)
					}
				}
				for _, f := range path[start+1:] {
					if f.via != nil {
						cycle = append(cycle, *f.via)
					}
				}
				cycle = append(cycle, transition.action)
				return fmt.Sprintf("the model can loop forever without settling\n"+
					"actions into the cycle: %v\n"+
					"cycle: %v\n"+
					"state where the cycle starts: %s", into, cycle, model.Key(path[start].state)), true
			case 0:
				marks[key] = onPath
				action := transition.action
				path = append(path, frame{
					state:      transition.next,
					key:        key,
					via:        &action,
					unexplored: modelSuccessors(model, transition.next),
				})
			}
		}
	}
	return "", false
}

// isTerminal is true when state has no successor in the graph findCycle
// walks, so the cycle check and the settled properties judge the same graph.
// Use it in a property as `!isTerminal(model, state) || settled(state)`.
func isTerminal[S, A any](model Model[S, A], state S) bool {
	return len(modelSuccessors(model, state)) == 0
}

type modelTransition[S, A any] struct {
	action A
	next   S
}

// modelSuccessors are the transitions the cycle search follows: each enabled
// action whose NextState is some and whose result is within the model's
// boundary, the same filter Stateright's checker applies.
func modelSuccessors[S, A any](model Model[S, A], state S) []modelTransition[S, A] {
	var transitions []modelTransition[S, A]
	for _, action := range model.Actions(state) {
		next, ok := model.NextState(state, action)
		if ok && withinBoundary(model, next) {
			transitions = append(transitions, modelTransition[S, A]{action: action, next: next})
		}
	}
	return transitions
}

// modelKey renders a state as the text two equal states share, as Rust's
// derived Hash and Eq tell equal states apart. Models whose state holds
// nothing a %#v would hide use it.
func modelKey(parts ...any) string {
	var b strings.Builder
	for _, part := range parts {
		fmt.Fprintf(&b, "%#v|", part)
	}
	return b.String()
}

// modelCheck, modelAssertAcyclic and modelIsTerminal are ModelCheckBFSToDepth,
// assertAcyclic and isTerminal with the state and action types inferred from
// the model's methods, so a model's tests need not spell them out.
func modelCheck[M Model[S, A], S, A any](model M, targetMaxDepth int) *ModelChecker[S, A] {
	return ModelCheckBFSToDepth[S, A](model, targetMaxDepth)
}

func modelAssertAcyclic[M Model[S, A], S, A any](t *testing.T, model M) {
	t.Helper()
	assertAcyclic[S, A](t, model)
}

func modelIsTerminal[M Model[S, A], S, A any](model M, state S) bool {
	return isTerminal[S, A](model, state)
}

// modelKeepNamed is the properties whose name is one of wanted (Rust:
// `properties.into_iter().filter(|p| wanted.contains(&p.name))`).
func modelKeepNamed[S any](properties []ModelProperty[S], wanted ...string) []ModelProperty[S] {
	var kept []ModelProperty[S]
	for _, property := range properties {
		for _, name := range wanted {
			if property.Name == name {
				kept = append(kept, property)
				break
			}
		}
	}
	return kept
}
