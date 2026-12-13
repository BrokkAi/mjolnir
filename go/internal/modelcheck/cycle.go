// SPDX-License-Identifier: Apache-2.0

package modelcheck

import "fmt"

// findCycle walks the explored edges in discovery order. Each stack entry
// records the next edge to visit and the edge used to enter that node.
func findCycle[S State[S]](g *stateGraph, names []string, rp *replayer[S], name string, allowed map[string]bool) *Violation[S] {
	type frame struct {
		node          int32
		next, entered uint32
	}
	colors := make([]uint8, len(g.parent))
	positions := make([]int, len(g.parent))
	for root := range g.parent {
		if colors[root] != 0 {
			continue
		}
		colors[root] = 1
		positions[root] = 0
		stack := []frame{{node: int32(root), next: g.edgeStart[root]}}
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.next == g.edgeStart[top.node+1] {
				colors[top.node] = 2
				stack = stack[:len(stack)-1]
				continue
			}
			edge := top.next
			top.next++
			l := g.labels[g.edgeLabel[edge]]
			if !allowed[names[l.actor]] {
				continue
			}
			to := g.edgeTo[edge]
			switch colors[to] {
			case 0:
				colors[to] = 1
				positions[to] = len(stack)
				stack = append(stack, frame{node: to, next: g.edgeStart[to], entered: edge})
			case 1:
				start := positions[to]
				trace := rp.trace(to)
				cycleStart := len(trace) - 1
				state := trace[cycleStart].State
				for i := start + 1; i <= len(stack); i++ {
					k := edge
					if i < len(stack) {
						k = stack[i].entered
					}
					lbl := g.labels[g.edgeLabel[k]]
					var found S
					ok := false
					ordinal := uint16(0)
					for move, next := range rp.sys.actors[lbl.actor].Moves(state.Clone()) {
						if move != lbl.move {
							continue
						}
						if ordinal == g.edgeOrdinal[k] {
							found, ok = next, true
						}
						ordinal++
					}
					if !ok || hashKey(found.Key(), new([]byte)) != g.hash[g.edgeTo[k]] {
						panic(fmt.Sprintf("modelcheck: replaying cycle for %q did not reproduce edge %q", name, lbl.move))
					}
					state = found
					trace = append(trace, Step[S]{Actor: names[lbl.actor], Move: lbl.move, State: state})
				}
				return &Violation[S]{Property: name, Kind: "acyclic", Trace: trace, CycleStart: cycleStart}
			}
		}
	}
	return nil
}
