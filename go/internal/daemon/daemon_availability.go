// Port of mj-daemon/src/daemon/availability.rs.

// Demand-driven launch availability, shared by all surfaces.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
)

// Rust derives: Default
type availability struct {
	run     checkRun
	report  *setup.AvailabilityReport
	failure *string
}

type checkRun interface{ isCheckRun() }

type checkRunIdle struct{}

type checkRunQueued struct{}

type checkRunChecking struct {
	rerun bool
}

func (checkRunIdle) isCheckRun()     {}
func (checkRunQueued) isCheckRun()   {}
func (checkRunChecking) isCheckRun() {}

func (a *availability) request() bool {
	panic("unported: mj-daemon/src/daemon/availability.rs Availability::request")
}

func (a *availability) start() bool {
	panic("unported: mj-daemon/src/daemon/availability.rs Availability::start")
}

func (a *availability) complete() {
	panic("unported: mj-daemon/src/daemon/availability.rs Availability::complete")
}

func (r *RuntimeState) requestAvailabilityCheck() error {
	panic("unported: mj-daemon/src/daemon/availability.rs RuntimeState::request_availability_check")
}

func (r *RuntimeState) availability() *availability {
	panic("unported: mj-daemon/src/daemon/availability.rs RuntimeState::availability")
}

func run(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/availability.rs run")
}

func discoveries(report *setup.AvailabilityReport) (string, bool) {
	panic("unported: mj-daemon/src/daemon/availability.rs discoveries")
}

// Whether a local engine command is on PATH. Keep the existing PATH cache
// cadence, independent of client-triggered launch probes.
//
// Rust derives: Default
type installedEngines struct {
	checkedAt     *time.Time
	path          *string
	missing       map[string]bool
	checkedReport *setup.AvailabilityReport
}

func (i *installedEngines) observeCheck(report *setup.AvailabilityReport) {
	panic("unported: mj-daemon/src/daemon/availability.rs InstalledEngines::observe_check")
}

func (i *installedEngines) runtimeMissing(template core.TargetTemplate, path *string) bool {
	panic("unported: mj-daemon/src/daemon/availability.rs InstalledEngines::runtime_missing")
}

type targetFinding interface{ isTargetFinding() }

type targetFindingVerdict struct {
	value client.AvailabilityVerdict
}

type targetFindingUnreachable struct {
	machine         string
	detail          string
	remediation     string
	answeredNothing bool
}

func (targetFindingVerdict) isTargetFinding()     {}
func (targetFindingUnreachable) isTargetFinding() {}

// Rust: `TargetFinding::reason`.
func targetFindingReason(reason string) targetFinding {
	panic("unported: mj-daemon/src/daemon/availability.rs TargetFinding::reason")
}

// Rust: `TargetFinding::verdict`.
func availabilityTargetFindingVerdict(self targetFinding) client.AvailabilityVerdict {
	panic("unported: mj-daemon/src/daemon/availability.rs TargetFinding::verdict")
}

func project(report *setup.AvailabilityReport, config *core.Config, engines *installedEngines) client.RuntimeAvailability {
	panic("unported: mj-daemon/src/daemon/availability.rs project")
}

func availabilityTargetFinding(config *core.Config, id string, target core.TargetTemplate, report *setup.AvailabilityReport, machines map[string]*setup.MachineProbe) targetFinding {
	panic("unported: mj-daemon/src/daemon/availability.rs target_finding")
}

func sshFailure(machine *string, answeredNothing bool) string {
	panic("unported: mj-daemon/src/daemon/availability.rs ssh_failure")
}

// Why a machine has no runtime, from what probing it found: the reason it
// did not answer, or each runtime it cannot run. A finding with usable
// runtimes only arises when they could not be added.
func findingReason(probe *setup.MachineProbe) string {
	panic("unported: mj-daemon/src/daemon/availability.rs finding_reason")
}

// `text` as a sentence, followed by `then` as another.
func sentence(text string, then string) string {
	panic("unported: mj-daemon/src/daemon/availability.rs sentence")
}
