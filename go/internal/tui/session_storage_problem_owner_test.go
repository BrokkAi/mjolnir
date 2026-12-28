package tui

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A sub-agent works in its owner's checkout, so the dashboard (which asks
// StateState.Checkout) and the daemon's published session problem
// (targets.SessionProblemIn) must give the same answer for it when the
// project's filesystem is full.
func TestASubagentsDiskProblemIsTheSameOnTheDashboardAndInThePublishedSession(t *testing.T) {
	locator := core.TargetLocatorSshHostBare{Host: "precision-3260", DataRoot: "/home/jonathan/.local/share/hel"}
	project := "/home/jonathan/Projects/app"
	owner := runningSession()
	owner.ID, owner.Target, owner.ProjectDirectory = "owner", locator, &project
	child := runningSession()
	child.ID, child.Target = "child", locator

	state := core.StateState{Version: core.StateVersion}
	state.Sessions.Insert(owner.ID, owner)
	state.Sessions.Insert(child.ID, child)
	state.EnvironmentOwners.Insert(owner.ID, owner.ID)
	state.EnvironmentOwners.Insert(child.ID, owner.ID)
	configured := config()
	dashboard := NewDashboardState(configured, state, map[string]wiretypes.ProfileQuota{})
	// The project filesystem is full; the worker filesystem is not.
	views := []core.TargetStorageView{precisionStorage(40<<30, 0)}
	dashboard.SetTargetStorage(views)

	for _, session := range []*core.SessionRecord{&owner, &child} {
		shown, shownFull := dashboard.sessionStorageProblem(session.ID)
		published, publishedFull := "", false
		if paths, err := state.SessionStorage(session, &configured); err == nil {
			published, publishedFull = paths.ProblemIn(views)
		}
		if shownFull != publishedFull || shown != published {
			t.Errorf("%s: dashboard says (%q, %v), published session says (%q, %v)",
				session.ID, shown, shownFull, published, publishedFull)
		}
	}
}
