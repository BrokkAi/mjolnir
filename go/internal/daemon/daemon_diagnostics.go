// Port of mj-daemon/src/daemon/diagnostics.rs.

// A stalled runtime cannot report its own stall, so observe it from an OS thread.

package daemon

import (
	"math"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const tick time.Duration = 1 * time.Second

const stallAfter time.Duration = 10 * time.Second

const reportInterval time.Duration = 30 * time.Second

const stopTimeout time.Duration = 100 * time.Millisecond

const notServing uint64 = math.MaxUint64

type progress struct {
	started    time.Time
	runtime    atomic.Uint64
	serving    atomic.Uint64
	phaseField atomic.Uint32
}

type servingPhase int

const (
	servingPhaseStartup servingPhase = iota
	servingPhaseWaiting
	servingPhaseTargets
	servingPhaseIdleCheck
	servingPhaseOwnerCheck
	servingPhaseRecovery
	servingPhaseBackgroundPolicy
	servingPhaseReadiness
	servingPhaseSuspensionRecovery
	servingPhaseClient
	servingPhaseSessionUpdate
	servingPhaseShutdown
)

func (p *progress) phase() string {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs Progress::phase")
}

func (p *progress) now() uint64 {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs Progress::now")
}

func (p *progress) runtimeTick() {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs Progress::runtime_tick")
}

func (p *progress) servingTick() {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs Progress::serving_tick")
}

func (p *progress) stalled(threshold time.Duration) (uint64, *uint64, bool) {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs Progress::stalled")
}

type report interface{ isReport() }

type reportStalled struct {
	runtimeMs    uint64
	servingMs    *uint64
	servingPhase string
}

type reportRecovered struct {
	elapsedMs uint64
}

func (reportStalled) isReport()   {}
func (reportRecovered) isReport() {}

type daemonProgressMonitor struct {
	progress  *progress
	stop      chan<- struct{}
	stopped   <-chan struct{}
	thread    *core.JoinHandle[struct{}]
	heartbeat *core.JoinHandle[struct{}]
}

// Rust: `DaemonProgressMonitor::start`.
func daemonProgressMonitorStart() (daemonProgressMonitor, error) {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs DaemonProgressMonitor::start")
}

// Rust: `DaemonProgressMonitor::start_reporting`.
func daemonProgressMonitorStartReporting(tick time.Duration, stallAfter time.Duration, reportInterval time.Duration, report func(report)) (daemonProgressMonitor, error) {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs DaemonProgressMonitor::start_reporting")
}

func (d *daemonProgressMonitor) servingTick() {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs DaemonProgressMonitor::serving_tick")
}

func (d *daemonProgressMonitor) phase(phase servingPhase) {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs DaemonProgressMonitor::phase")
}

// Rust: `Drop::drop`.
func (d *daemonProgressMonitor) Drop() {
	panic("unported: mj-daemon/src/daemon/diagnostics.rs DaemonProgressMonitor::drop")
}
