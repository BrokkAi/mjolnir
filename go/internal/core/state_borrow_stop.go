package core

import (
	"cmp"
	"slices"
)

// BoundSubagent is a durable relation in the closing session's environment.
// A typed relation requires both endpoints to have supported harnesses.
type BoundSubagent struct {
	ID, ParentID, OwnerID  string
	State                  SessionState
	Retired, ParentRetired bool
	Kind                   SubagentKind
	Title                  string
}

// BorrowerStops selects the roots of recursive StopSubagent operations and
// the workers to name on the closing session. A borrower can itself be a
// parent, so sharing its environment alone does not make a worker its child.
func BorrowerStops(root string, bound []BoundSubagent) (roots []string, notices []BoundSubagent) {
	children := make(map[string][]int)
	members := map[string]bool{root: true}
	for i, child := range bound {
		children[child.ParentID] = append(children[child.ParentID], i)
		members[child.ID] = true
	}
	visited := map[string]bool{root: true}
	var visit func(string, bool)
	visit = func(parent string, covered bool) {
		for _, index := range children[parent] {
			child := bound[index]
			if visited[child.ID] {
				continue
			}
			visited[child.ID] = true
			// A retired parent can move away while its child still
			// needs a stop. Only a typed relation gets a notice.
			notify := !child.Retired && !child.ParentRetired && child.State.IsActive()
			stop := child.State.IsActive() || child.Retired
			if stop && !covered {
				roots = append(roots, child.ID)
			}
			if notify {
				notices = append(notices, child)
			}
			// An inactive child can still have a live descendant.
			visit(child.ID, covered || stop)
		}
	}
	visit(root, false)
	// Bindings move individually. The environment owner must also stop
	// borrowers whose parent now has a different binding.
	if len(bound) > 0 && bound[0].OwnerID == root {
		for parent := range children {
			if !members[parent] {
				visit(parent, false)
			}
		}
	}
	slices.Sort(roots)
	slices.SortFunc(notices, func(a, b BoundSubagent) int { return cmp.Compare(a.ID, b.ID) })
	return roots, notices
}
