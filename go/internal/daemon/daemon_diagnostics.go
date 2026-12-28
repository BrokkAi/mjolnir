// Port of mj-daemon/src/daemon/diagnostics.rs.

// A stalled runtime cannot report its own stall, so observe it from an OS thread.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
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
	servingPhaseSessionUpdate
	servingPhaseShutdown
)

func (p *progress) phase() string {
	switch servingPhase(p.phaseField.Load()) {
	case servingPhaseStartup:
		return "startup"
	case servingPhaseWaiting:
		return "waiting for events"
	case servingPhaseTargets:
		return "publish worker targets"
	case servingPhaseIdleCheck:
		return "check idle exit"
	case servingPhaseOwnerCheck:
		return "check daemon owner"
	case servingPhaseRecovery:
		return "publish recovery and upgrade results"
	case servingPhaseBackgroundPolicy:
		return "refresh background policies"
	case servingPhaseReadiness:
		return "check harness readiness"
	case servingPhaseSuspensionRecovery:
		return "publish suspension recovery"
	case servingPhaseSessionUpdate:
		return "publish session update"
	default:
		return "shutdown"
	}
}

func (p *progress) now() uint64 {
	return uint64(time.Since(p.started).Milliseconds())
}

func (p *progress) runtimeTick() {
	p.runtime.Store(p.now())
}

func (p *progress) servingTick() {
	p.serving.Store(p.now())
}

// saturatingSub is u64::saturating_sub.
func saturatingSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

func (p *progress) stalled(threshold time.Duration) (uint64, *uint64, bool) {
	now := p.now()
	runtimeMs := saturatingSub(now, p.runtime.Load())
	serving := p.serving.Load()
	var servingMs *uint64
	if serving != notServing {
		elapsed := saturatingSub(now, serving)
		servingMs = &elapsed
	}
	limit := uint64(threshold.Milliseconds())
	if runtimeMs >= limit || (servingMs != nil && *servingMs >= limit) {
		return runtimeMs, servingMs, true
	}
	return 0, nil, false
}

//sumtype:decl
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
	progress *progress
	// stop is closed to stop both tasks (Rust: a message to the reporter and
	// an abort of the heartbeat).
	stop      chan<- struct{}
	stopped   <-chan struct{}
	thread    *core.JoinHandle[struct{}]
	heartbeat *core.JoinHandle[struct{}]
}

// Rust: `DaemonProgressMonitor::start`.
func daemonProgressMonitorStart() (daemonProgressMonitor, error) {
	return daemonProgressMonitorStartReporting(
		tick,
		stallAfter,
		reportInterval,
		func(arg report) {
			switch arg := arg.(type) {
			case reportStalled:
				servingLast := "None"
				if arg.servingMs != nil {
					servingLast = fmt.Sprintf("Some(%d)", *arg.servingMs)
				}
				operations := "None"
				if snapshots, ok := core.ActiveBlockingOperations(); ok {
					operations = fmt.Sprintf("Some(%+v)", snapshots)
				}
				// Go has no global scheduler queue depth to report.
				slog.Warn("daemon progress stalled; reported from outside the async runtime",
					"runtime_last_progress_ms", arg.runtimeMs,
					"serving_last_progress_ms", servingLast,
					"serving_phase", arg.servingPhase,
					"runtime_workers", runtime.GOMAXPROCS(0),
					"runtime_alive_tasks", runtime.NumGoroutine(),
					"blocking_operations", operations,
				)
			case reportRecovered:
				slog.Info("daemon progress recovered after a stall", "elapsed_ms", arg.elapsedMs)
			}
		},
	)
}

// progressObserve is the reporter thread's loop: every tick it samples the
// progress clocks, reports a stall (again after reportInterval) and the
// recovery that ends it, until stopping closes.
func progressObserve(observed *progress, stopping <-chan struct{}, tick time.Duration, stallAfter time.Duration, reportInterval time.Duration, report func(report)) {
	var stalledSince *time.Time
	var lastReport *time.Time
	for {
		timer := time.NewTimer(tick)
		select {
		case <-stopping:
			timer.Stop()
			return
		case <-timer.C:
		}
		if runtimeMs, servingMs, stalled := observed.stalled(stallAfter); stalled {
			now := time.Now()
			if stalledSince == nil {
				stalledSince = &now
			}
			if lastReport == nil || time.Since(*lastReport) >= reportInterval {
				report(reportStalled{runtimeMs: runtimeMs, servingMs: servingMs, servingPhase: observed.phase()})
				lastReport = &now
			}
		} else if stalledSince != nil {
			elapsed := time.Since(*stalledSince)
			stalledSince = nil
			report(reportRecovered{elapsedMs: uint64(elapsed.Milliseconds())})
			lastReport = nil
		}
	}
}

// Rust: `DaemonProgressMonitor::start_reporting`.
func daemonProgressMonitorStartReporting(tick time.Duration, stallAfter time.Duration, reportInterval time.Duration, report func(report)) (daemonProgressMonitor, error) {
	observed := &progress{started: time.Now()}
	observed.serving.Store(notServing)
	observed.phaseField.Store(uint32(servingPhaseStartup))
	stopping := make(chan struct{})
	finished := make(chan struct{})
	thread := core.Spawn(func() struct{} {
		// The receiver belongs to the scoped monitor and can be gone if its
		// bounded shutdown already returned.
		defer close(finished)
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("daemon progress reporter panicked", "panic", p.Error(), "stack", p.Stack)
			}
		}()
		progressObserve(observed, stopping, tick, stallAfter, reportInterval, report)
		return struct{}{}
	})
	heartbeat := core.Spawn(func() struct{} {
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("daemon progress heartbeat panicked", "panic", p.Error(), "stack", p.Stack)
			}
		}()
		for {
			observed.runtimeTick()
			timer := time.NewTimer(tick)
			select {
			case <-stopping:
				timer.Stop()
				return struct{}{}
			case <-timer.C:
			}
		}
	})
	return daemonProgressMonitor{
		progress:  observed,
		stop:      stopping,
		stopped:   finished,
		thread:    thread,
		heartbeat: heartbeat,
	}, nil
}

func (d *daemonProgressMonitor) servingTick() {
	d.progress.servingTick()
	d.phase(servingPhaseWaiting)
}

func (d *daemonProgressMonitor) phase(phase servingPhase) {
	d.progress.phaseField.Store(uint32(phase))
	if phase == servingPhaseShutdown {
		// Shutdown can legitimately drain accepted work after the
		// serving loop ends. Keep observing the runtime alone.
		d.progress.serving.Store(notServing)
	}
}

// Rust: `Drop::drop`.
func (d *daemonProgressMonitor) Drop() {
	// Closing stop aborts the heartbeat and tells the reporter to finish.
	close(d.stop)
	timer := time.NewTimer(stopTimeout)
	defer timer.Stop()
	select {
	case <-d.stopped:
		if _, err := d.thread.Join(context.Background()); err != nil {
			slog.Error("daemon progress reporter failed during shutdown", "error", err)
		}
	case <-timer.C:
		slog.Warn("daemon progress reporter did not stop within its cleanup budget")
	}
}
