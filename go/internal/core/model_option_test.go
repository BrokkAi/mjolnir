// Go-only helper for the ported protocol models (no Rust counterpart).

package core

// modelOpt is Rust's Option<T> for a comparable T: a state that holds one is
// still a comparable value, so the checker can identify it by value.
type modelOpt[T comparable] struct {
	v  T
	ok bool
}

func modelSome[T comparable](v T) modelOpt[T] { return modelOpt[T]{v: v, ok: true} }

// modelCheckStopping is the breadth-first search with Stateright's
// `finish_when(HasDiscoveries::AnyOf([property]))` (stopProperty non-empty)
// and `target_state_count(maxStates)` (maxStates non-zero): it stops as soon
// as the named property has a discovery, or once it has generated that many
// states. Its discoveries are those of ModelCheckBFSToDepth up to then.
func modelCheckStopping[S, A any](model Model[S, A], stopProperty string, maxStates int) *ModelChecker[S, A] {
	checker := &ModelChecker[S, A]{model: model, discoveries: map[string]*modelNode[S, A]{}}
	properties := model.Properties()
	visited := map[any]bool{}
	var queue []*modelNode[S, A]
	enqueue := func(state S, parent *modelNode[S, A], action *A, depth int) {
		checker.generated++
		key := modelIdentity(model, state)
		if visited[key] {
			return
		}
		visited[key] = true
		checker.unique++
		queue = append(queue, &modelNode[S, A]{state: state, parent: parent, action: action, depth: depth})
	}
	for _, state := range model.InitStates() {
		if withinBoundary(model, state) {
			enqueue(state, nil, nil, 1)
		}
	}
	for head := 0; head < len(queue); head++ {
		node := queue[head]
		queue[head] = nil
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
		if _, found := checker.discoveries[stopProperty]; stopProperty != "" && found {
			break
		}
		if maxStates != 0 && checker.generated >= maxStates {
			break
		}
		for _, action := range model.Actions(node.state) {
			next, ok := model.NextState(node.state, action)
			if !ok || !withinBoundary(model, next) {
				continue
			}
			action := action
			enqueue(next, node, &action, node.depth+1)
		}
	}
	return checker
}
