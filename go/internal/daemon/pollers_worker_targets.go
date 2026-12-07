// Port of mj-daemon/src/pollers/worker_targets.rs.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func DashboardWorkerTargets(controllerArg *controller.Controller) []WorkerPollTarget {
	panic("unported: mj-daemon/src/pollers/worker_targets.rs dashboard_worker_targets")
}

func workerPollTarget(controllerArg *controller.Controller, session *core.SessionRecord, operation sessionruntime.Result[*core.MoveOperation]) (WorkerPollTarget, bool) {
	panic("unported: mj-daemon/src/pollers/worker_targets.rs worker_poll_target")
}

func DashboardWorkerTargetsExcluding(controllerArg *controller.Controller, excludedSessions map[string]struct{}) []WorkerPollTarget {
	panic("unported: mj-daemon/src/pollers/worker_targets.rs dashboard_worker_targets_excluding")
}
