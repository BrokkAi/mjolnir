// Port of mj-session-runtime/src/readiness.rs.

// Startup readiness probes for native sessions and starting workers.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The Rust module re-exports `mj_core::relay::NATIVE_SESSION_STARTUP_TIMEOUT`
// (`core.NativeSessionStartupTimeout`) and
// `mj_session_types::HarnessPreparationFailure`
// (`sessiontypes.HarnessPreparationFailure`); Go uses them directly.

// workerStartupConnectTimeout is how long a worker that has said nothing at
// all — no process and no startup record — is waited for. A worker found
// alive is waited for longer; see workerStartupConnectCeiling.
const workerStartupConnectTimeout = 30 * time.Second

// workerStartupConnectCeiling is the longest a worker may take to accept a
// connection, however it is progressing — including sitting alive on one
// startup step. It is core.NativeSessionStartupTimeout, the observed harness
// startup allowance, and the same ceiling the ACP runtime wait uses, so the
// two cannot disagree about when a startup has gone on too long.
const workerStartupConnectCeiling = core.NativeSessionStartupTimeout

// workerStartupConnectInterval is the delay after a failed connection attempt
// before the next one starts.
const workerStartupConnectInterval = 500 * time.Millisecond

// workerStartupProbeInterval is the delay between the end of one worker
// progress probe and the start of the next, independently of the connection
// attempts. An in-flight connection is retained across probes, including slow
// SSH hops. This is also the pace at which an accepting worker is given a new
// attempt beside attempts that stay unanswered: at most one per completed
// probe.
const workerStartupProbeInterval = 3 * time.Second

// CancellationPollInterval is how often a wait loop looks for cancellation
// while it is idle.
const CancellationPollInterval = 25 * time.Millisecond

// NativeSessionReadinessKind says what a native session's readiness is.
type NativeSessionReadinessKind int

const (
	NativeSessionReadinessKindWaiting NativeSessionReadinessKind = iota
	NativeSessionReadinessKindStarted
	NativeSessionReadinessKindPreparing
	NativeSessionReadinessKindPreparationFailed
	NativeSessionReadinessKindReady
	NativeSessionReadinessKindClosed
)

// NativeSessionReadiness is a native session's readiness: a kind with the
// data that kind carries.
type NativeSessionReadiness struct {
	Kind NativeSessionReadinessKind
	// Step is the Preparing and PreparationFailed step.
	Step string
	// SinceMs is the Preparing start time.
	SinceMs int64
	// Error is the PreparationFailed error.
	Error string
	// SessionID is the Ready native session id.
	SessionID string
}

// NativeSessionProbe is what the wait functions read a worker through. Every
// implementor is a concrete type in this module (StandaloneSession and
// RelayClient). Rust's default methods are the helper functions
// DefaultProbeProtocolVersion, DefaultProbeReadinessObservation and
// DefaultProbeWaitReadinessChange.
type NativeSessionProbe interface {
	ProtocolVersion() uint32
	NativeSessionReadiness(ctx context.Context) (NativeSessionReadiness, error)
	// ReadinessObservation is the readiness with the worker position it was
	// read at (nil when unknown).
	ReadinessObservation(ctx context.Context) (NativeSessionReadiness, *ReadinessPosition, error)
	// WaitReadinessChange returns false when a queue-only wake requires
	// polling for this wait. interrupted ends the wait.
	WaitReadinessChange(ctx context.Context, observed ReadinessPosition, interrupted <-chan struct{}) (bool, error)
}

// ReadinessPosition is a worker ordinal and state digest (Rust's `(u64,
// String)`).
type ReadinessPosition struct {
	Ordinal uint64
	Digest  string
}

// DefaultProbeProtocolVersion is the default of NativeSessionProbe's
// protocol_version.
func DefaultProbeProtocolVersion() uint32 {
	return core.RelayProtocolVersion
}

// DefaultProbeReadinessObservation is the default of NativeSessionProbe's
// readiness_observation: the readiness, with no worker position.
func DefaultProbeReadinessObservation(ctx context.Context, probe NativeSessionProbe) (NativeSessionReadiness, *ReadinessPosition, error) {
	readiness, err := probe.NativeSessionReadiness(ctx)
	if err != nil {
		return NativeSessionReadiness{}, nil, err
	}
	return readiness, nil, nil
}

// DefaultProbeWaitReadinessChange is the default of NativeSessionProbe's
// wait_readiness_change.
//
// Returns false when a queue-only wake requires polling for this wait.
func DefaultProbeWaitReadinessChange(ctx context.Context, probe NativeSessionProbe, observed ReadinessPosition, interrupted <-chan struct{}) (bool, error) {
	return false, nil
}

// NativeSessionReadiness is the probe method of StandaloneSession.
func (s *StandaloneSession) NativeSessionReadiness(ctx context.Context) (NativeSessionReadiness, error) {
	snapshot, err := s.Sync(ctx)
	if err != nil {
		return NativeSessionReadiness{}, err
	}
	return nativeSessionReadinessOf(snapshot.Operational.Get()), nil
}

// ReadinessObservation is the probe method of StandaloneSession.
func (s *StandaloneSession) ReadinessObservation(ctx context.Context) (NativeSessionReadiness, *ReadinessPosition, error) {
	snapshot, err := s.Sync(ctx)
	if err != nil {
		return NativeSessionReadiness{}, nil, err
	}
	operational := snapshot.Operational.Get()
	var observed *ReadinessPosition
	if digest := s.Client.KnownStateDigest(); digest != nil && s.ProtocolVersion() >= core.RelayChangeWaitProtocol {
		observed = &ReadinessPosition{Ordinal: operational.LatestOrdinal, Digest: *digest}
	}
	return nativeSessionReadinessOf(operational), observed, nil
}

// WaitReadinessChange is the probe method of StandaloneSession.
func (s *StandaloneSession) WaitReadinessChange(ctx context.Context, observed ReadinessPosition, interrupted <-chan struct{}) (bool, error) {
	return s.Client.WaitReadinessChange(ctx, observed, interrupted)
}

// NativeSessionReadiness is the probe method of RelayClient.
func (c *RelayClient) NativeSessionReadiness(ctx context.Context) (NativeSessionReadiness, error) {
	status, err := c.Status(ctx)
	if err != nil {
		return NativeSessionReadiness{}, err
	}
	return nativeSessionReadinessOf(&status), nil
}

// ReadinessObservation is the probe method of RelayClient.
func (c *RelayClient) ReadinessObservation(ctx context.Context) (NativeSessionReadiness, *ReadinessPosition, error) {
	payload, err := c.Call(ctx, core.RelayRequestStatus{})
	if err != nil {
		return NativeSessionReadiness{}, nil, err
	}
	status, ok := payload.(core.RelayResponsePayloadStatus)
	if !ok {
		return NativeSessionReadiness{}, nil, errors.New("unexpected readiness status response")
	}
	state := status.State
	var observed *ReadinessPosition
	if core.RelayRequestSupportedAt(core.RelayRequestWaitForChange{AfterOrdinal: 0, StateDigest: nil}, c.ProtocolVersion()) {
		digest, err := core.RelayStateDigest(&state)
		if err != nil {
			return NativeSessionReadiness{}, nil, err
		}
		observed = &ReadinessPosition{Ordinal: state.LatestOrdinal, Digest: digest}
	}
	return nativeSessionReadinessOf(&state), observed, nil
}

// WaitReadinessChange is the probe method of RelayClient.
func (c *RelayClient) WaitReadinessChange(ctx context.Context, observed ReadinessPosition, interrupted <-chan struct{}) (bool, error) {
	digest := observed.Digest
	change, completed, err := CallUntil(ctx, c, interrupted, func(ctx context.Context, client *RelayClient) (ObservedChange, error) {
		return client.WaitForChange(ctx, observed.Ordinal, &digest)
	})
	if err != nil {
		return false, err
	}
	// Readiness never drains these queues. A queue-only wake would repeat
	// immediately forever on this connection; fall back to polling once.
	queueOnlyWake := completed &&
		(change.SubagentQueueChanged || change.GuardianQueueChanged) &&
		change.LatestOrdinal == observed.Ordinal &&
		change.StateDigest == observed.Digest
	return !queueOnlyWake, nil
}

func nativeSessionReadinessOf(operational *core.RelayOperationalState) NativeSessionReadiness {
	// A worker failure explains a closed relay more precisely.
	preparation := operational.HarnessPreparation
	if failed, ok := preparation.(core.HarnessPreparationFailed); ok {
		return NativeSessionReadiness{Kind: NativeSessionReadinessKindPreparationFailed, Step: failed.Step, Error: failed.Error}
	}
	if operational.Execution == core.RelayExecutionStateClosed {
		return NativeSessionReadiness{Kind: NativeSessionReadinessKindClosed}
	}
	if preparing, ok := preparation.(core.HarnessPreparationPreparing); ok {
		return NativeSessionReadiness{Kind: NativeSessionReadinessKindPreparing, Step: preparing.Step, SinceMs: preparing.SinceMs}
	}
	if operational.NativeSessionIsReady() {
		if operational.NativeSessionID == nil {
			panic("ready native session")
		}
		return NativeSessionReadiness{Kind: NativeSessionReadinessKindReady, SessionID: *operational.NativeSessionID}
	}
	if _, ok := preparation.(core.HarnessPreparationStarted); ok {
		return NativeSessionReadiness{Kind: NativeSessionReadinessKindStarted}
	}
	return NativeSessionReadiness{Kind: NativeSessionReadinessKindWaiting}
}

func WaitForNativeSession(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, harness core.HarnessKind) (string, error) {
	return waitForNativeSessionWithStage(ctx, relay, executor, harness,
		core.ProvisionStage{Kind: core.ProvisionStageInstalling, Harness: harness})
}

// legacyStartupDeadlineKind is the legacy startup deadline's state.
type legacyStartupDeadlineKind int

const (
	legacyStartupDeadlineUnobserved legacyStartupDeadlineKind = iota
	legacyStartupDeadlineLegacy
	legacyStartupDeadlinePreparing
	legacyStartupDeadlineStarted
)

type legacyStartupDeadline struct {
	kind legacyStartupDeadlineKind
	// at is the deadline of the Legacy and Started kinds.
	at time.Time
}

func (d *legacyStartupDeadline) deadline() (time.Time, bool) {
	switch d.kind {
	case legacyStartupDeadlineLegacy, legacyStartupDeadlineStarted:
		return d.at, true
	case legacyStartupDeadlineUnobserved, legacyStartupDeadlinePreparing:
		return time.Time{}, false
	}
	panic(fmt.Sprintf("unclassified legacy startup deadline %d", d.kind))
}

func (d *legacyStartupDeadline) observe(readiness *NativeSessionReadiness, now time.Time) {
	switch readiness.Kind {
	case NativeSessionReadinessKindPreparing:
		*d = legacyStartupDeadline{kind: legacyStartupDeadlinePreparing}
	case NativeSessionReadinessKindStarted:
		if d.kind != legacyStartupDeadlineStarted {
			*d = legacyStartupDeadline{kind: legacyStartupDeadlineStarted, at: now.Add(core.NativeSessionStartupTimeout)}
		}
	case NativeSessionReadinessKindWaiting:
		if d.kind == legacyStartupDeadlineUnobserved || d.kind == legacyStartupDeadlinePreparing {
			*d = legacyStartupDeadline{kind: legacyStartupDeadlineLegacy, at: now.Add(core.NativeSessionStartupTimeout)}
		}
	case NativeSessionReadinessKindReady, NativeSessionReadinessKindPreparationFailed, NativeSessionReadinessKindClosed:
	}
}

// nativeReadinessStage shows the provisioning stage the readiness wait is in
// and balances its guard on every exit.
type nativeReadinessStage struct {
	executor core.CommandExecutor
	harness  core.HarnessKind
	fallback core.ProvisionStage
	active   *activeProvisionStage
}

type activeProvisionStage struct {
	stage core.ProvisionStage
	guard *core.ProvisionStageGuard
}

func newNativeReadinessStage(executor core.CommandExecutor, harness core.HarnessKind, fallback core.ProvisionStage) *nativeReadinessStage {
	stage := &nativeReadinessStage{executor: executor, harness: harness, fallback: fallback}
	stage.set(stage.fallback)
	return stage
}

// take drops the active stage, which reports it finished.
func (s *nativeReadinessStage) take() {
	if s.active != nil {
		active := s.active
		s.active = nil
		active.guard.End()
	}
}

func (s *nativeReadinessStage) observe(readiness *NativeSessionReadiness) {
	var stage core.ProvisionStage
	switch readiness.Kind {
	case NativeSessionReadinessKindPreparing:
		stage = core.ProvisionStage{
			Kind:    core.ProvisionStagePreparingHarness,
			Harness: s.harness,
			Step:    readiness.Step,
			SinceMs: readiness.SinceMs,
		}
	case NativeSessionReadinessKindWaiting, NativeSessionReadinessKindStarted:
		stage = s.fallback
	default:
		// Ready, PreparationFailed and Closed.
		s.take()
		return
	}
	s.set(stage)
}

func (s *nativeReadinessStage) set(stage core.ProvisionStage) {
	if s.active != nil && s.active.stage == stage {
		return
	}
	s.take()
	s.active = &activeProvisionStage{stage: stage, guard: core.NewProvisionStageGuard(s.executor, stage)}
}

func waitForNativeSessionWithStage(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, harness core.HarnessKind, fallbackStage core.ProvisionStage) (string, error) {
	nativeSessionID, ok, err := waitForStartup(ctx, relay, executor, harness, fallbackStage, false)
	if err != nil {
		return "", err
	}
	if !ok {
		panic("waited for the native session")
	}
	return nativeSessionID, nil
}

// WaitForHarnessPreparedInStage waits until the worker has finished preparing
// its harness, with the same stage display, failure reporting and
// cancellation as the full wait.
//
// Worker services that preparation builds, such as the sub-agent queue, refuse
// requests until then. A caller that must change one of them before the
// harness can start a prompt waits here first, then waits for the native
// session. A worker that predates preparation reporting serves only after
// preparing, so its first answer already counts.
func WaitForHarnessPreparedInStage(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, stage core.ProvisionStage, harness core.HarnessKind) error {
	_, _, err := waitForStartup(ctx, relay, executor, harness, stage, true)
	return err
}

// startupCancelledMessage words a cancelled startup wait. The error carries
// core.ErrOperationCancelled, which is what its readers ask.
const startupCancelledMessage = "operation cancelled while waiting for ACP runtime startup"

// startupDeadlineError is the legacy startup deadline passing.
func startupDeadlineError() error {
	return fmt.Errorf("ACP runtime did not report session startup within %ds", int(core.NativeSessionStartupTimeout/time.Second))
}

// readinessResult is what one readiness observation finished with.
type readinessResult struct {
	readiness NativeSessionReadiness
	observed  *ReadinessPosition
	err       error
}

// observeReadiness runs one readiness observation and keeps looking for
// cancellation and the legacy startup deadline while it is pending. The
// observation is abandoned, and waited for so the probe has no other user,
// when this returns without its result.
func observeReadiness(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, deadline *legacyStartupDeadline) (NativeSessionReadiness, *ReadinessPosition, error) {
	observeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	finished := make(chan readinessResult, 1)
	go func() {
		readiness, observed, err := relay.ReadinessObservation(observeCtx)
		finished <- readinessResult{readiness: readiness, observed: observed, err: err}
	}()
	abandon := func(err error) (NativeSessionReadiness, *ReadinessPosition, error) {
		cancel()
		<-finished
		return NativeSessionReadiness{}, nil, err
	}
	for {
		now := time.Now()
		var end time.Time
		hasEnd := false
		if deadline != nil {
			end, hasEnd = deadline.deadline()
		}
		if hasEnd && !now.Before(end) {
			return abandon(startupDeadlineError())
		}
		cancellationPoll := now.Add(CancellationPollInterval)
		if hasEnd && end.Before(cancellationPoll) {
			cancellationPoll = end
		}
		timer := time.NewTimer(cancellationPoll.Sub(now))
		select {
		case result := <-finished:
			timer.Stop()
			if result.err != nil {
				return NativeSessionReadiness{}, nil, result.err
			}
			return result.readiness, result.observed, nil
		case <-timer.C:
			if executor.CancellationRequested() {
				return abandon(core.OperationCancelled(startupCancelledMessage))
			}
		case <-ctx.Done():
			timer.Stop()
			return abandon(fmt.Errorf("%s: %w", startupCancelledMessage, ctx.Err()))
		}
	}
}

// waitForStartup is the shared startup wait. ok is false when preparation
// finished and the caller asked to stop there (untilPrepared); otherwise the
// native session id.
func waitForStartup(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, harness core.HarnessKind, fallbackStage core.ProvisionStage, untilPrepared bool) (sessionID string, ok bool, err error) {
	// Existing stalled workers cannot pass idle replacement admission. Keep
	// their old clock until upgraded; current workers are the sole decider.
	var deadline *legacyStartupDeadline
	if relay.ProtocolVersion() < core.RelayWorkerStartupDeadlineProtocol {
		deadline = &legacyStartupDeadline{kind: legacyStartupDeadlineUnobserved}
	}
	stage := newNativeReadinessStage(executor, harness, fallbackStage)
	defer stage.take()
	deadlineEnd := func() (time.Time, bool) {
		if deadline == nil {
			return time.Time{}, false
		}
		return deadline.deadline()
	}
	pollDelay := 100 * time.Millisecond
	changeWaitUsable := true
	for {
		if executor.CancellationRequested() {
			return "", false, core.OperationCancelled(startupCancelledMessage)
		}
		readiness, observed, err := observeReadiness(ctx, relay, executor, deadline)
		if err != nil {
			return "", false, err
		}
		if executor.CancellationRequested() {
			return "", false, core.OperationCancelled(startupCancelledMessage)
		}
		if deadline != nil {
			deadline.observe(&readiness, time.Now())
		}
		stage.observe(&readiness)
		switch readiness.Kind {
		case NativeSessionReadinessKindReady:
			return readiness.SessionID, true, nil
		case NativeSessionReadinessKindStarted, NativeSessionReadinessKindWaiting:
			if untilPrepared {
				return "", false, nil
			}
		case NativeSessionReadinessKindPreparationFailed:
			return "", false, sessiontypes.HarnessPreparationFailure{Step: readiness.Step, ErrorText: readiness.Error}
		case NativeSessionReadinessKindClosed:
			return "", false, errors.New("ACP runtime stopped before starting its session")
		case NativeSessionReadinessKindPreparing:
		}
		if executor.CancellationRequested() {
			return "", false, core.OperationCancelled(startupCancelledMessage)
		}
		now := time.Now()
		if end, hasEnd := deadlineEnd(); hasEnd && !now.Before(end) {
			return "", false, startupDeadlineError()
		}
		if changeWaitUsable && observed != nil {
			end, hasEnd := deadlineEnd()
			canKeepChangeWait, err := waitReadinessChange(ctx, relay, executor, *observed, end, hasEnd)
			if err != nil {
				return "", false, err
			}
			if canKeepChangeWait {
				pollDelay = 100 * time.Millisecond
				continue
			}
			changeWaitUsable = false
		}
		now = time.Now()
		nextPoll := now.Add(pollDelay)
		if end, hasEnd := deadlineEnd(); hasEnd && end.Before(nextPoll) {
			nextPoll = end
		}
		pollDelay = min(pollDelay*2, 500*time.Millisecond)
		for {
			now := time.Now()
			if !now.Before(nextPoll) {
				break
			}
			sleepUntil := now.Add(CancellationPollInterval)
			if nextPoll.Before(sleepUntil) {
				sleepUntil = nextPoll
			}
			timer := time.NewTimer(sleepUntil.Sub(now))
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return "", false, fmt.Errorf("%s: %w", startupCancelledMessage, ctx.Err())
			}
			if executor.CancellationRequested() {
				return "", false, core.OperationCancelled(startupCancelledMessage)
			}
		}
	}
}

// waitReadinessChange waits for the worker to change what readiness reads,
// until cancellation is requested or the legacy deadline end passes. It
// reports whether the change wait can be used again.
func waitReadinessChange(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, observed ReadinessPosition, end time.Time, hasEnd bool) (bool, error) {
	interrupted := make(chan struct{})
	stop := make(chan struct{})
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		for {
			if executor.CancellationRequested() || (hasEnd && !time.Now().Before(end)) {
				close(interrupted)
				return
			}
			now := time.Now()
			sleepUntil := now.Add(CancellationPollInterval)
			if hasEnd && end.Before(sleepUntil) {
				sleepUntil = end
			}
			timer := time.NewTimer(sleepUntil.Sub(now))
			select {
			case <-timer.C:
			case <-stop:
				timer.Stop()
				return
			}
		}
	}()
	defer func() {
		close(stop)
		<-watching
	}()
	return relay.WaitReadinessChange(ctx, observed, interrupted)
}

// WaitForNativeSessionInStage waits for the ACP-native session while exposing
// the part of launch that is currently blocking. The guard is balanced on
// success, error, and cancel.
func WaitForNativeSessionInStage(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, stage core.ProvisionStage, harness core.HarnessKind) (string, error) {
	return waitForNativeSessionWithStage(ctx, relay, executor, harness, stage)
}

// startingWorkerProbe is one connection attempt against a worker that was
// started moments ago, plus a look at the worker itself so the retry loop can
// tell a worker that is still starting from one that is never going to
// answer. Relay is the connection type the attempt produces.
type startingWorkerProbe[Relay any] interface {
	// connectAttempt is Rust's `connect`. The attempt ends when ctx does,
	// as dropping Rust's future would end it.
	connectAttempt(ctx context.Context) (Relay, error)
	// inspect is what the worker looks like on the target right now, or why
	// the target could not tell.
	//
	// The wait never blocks on this: it runs the call beside the connection
	// attempts and sets cancelled when it no longer needs the answer, so an
	// implementation that waits on a target must stop once the flag is set.
	inspect(ctx context.Context, cancelled *atomic.Bool) (workerstaging.WorkerProbe, error)
}

// startingWorkerConnection is a startingWorkerProbe made of a connect function
// and the target the worker runs on.
type startingWorkerConnection[Relay any] struct {
	connect    func(ctx context.Context, spec core.CommandSpec, sessionID string) (Relay, error)
	spec       *core.CommandSpec
	sessionID  string
	locator    *core.TargetsTargetLocator
	workerRoot string
}

func (c *startingWorkerConnection[Relay]) connectAttempt(ctx context.Context) (Relay, error) {
	return c.connect(ctx, c.spec.Clone(), c.sessionID)
}

func (c *startingWorkerConnection[Relay]) inspect(ctx context.Context, cancelled *atomic.Bool) (workerstaging.WorkerProbe, error) {
	// The probe owns its executor: the caller's executor cannot move to
	// another goroutine, and the wait must be able to cancel the probe
	// without cancelling the caller's operation. The probe command carries
	// its own node routing and no lifecycle stage, so only the daemon's
	// per-command log line is lost.
	executor := core.NewCancellableProcessExecutor(cancelled)
	_, fenced, err := workerstaging.ReadWorkerRootFence(executor, c.locator, c.workerRoot)
	if err != nil {
		return workerstaging.WorkerProbe{}, err
	}
	layout := workerstaging.WorkerEvidenceLayout(fenced)
	if !layout.RequireLaunchID {
		probe, err := workerstaging.ProbeLegacyWorker(executor, c.locator, c.sessionID, c.workerRoot, layout)
		if err != nil {
			return workerstaging.WorkerProbe{}, err
		}
		return *probe, nil
	}
	probe, err := workerstaging.ProbeWorker(executor, c.locator, c.sessionID, c.workerRoot)
	if err != nil {
		return workerstaging.WorkerProbe{}, err
	}
	if probe.Startup != nil || probe.Exit != nil {
		id, err := workerstaging.ExpectedWorkerLaunchID(executor, c.locator, c.workerRoot, c.sessionID)
		if err != nil {
			return workerstaging.WorkerProbe{}, err
		}
		probe.KeepLaunchEvidence(id)
	}
	return *probe, nil
}

// ConnectStartedWorker connects to a worker daemon that was just started. The
// daemon binds its control socket only after it recovers durable state, so
// the first attempts usually fail; retry until the worker accepts, until the
// worker reports its own death, or until the startup window closes.
func ConnectStartedWorker(ctx context.Context, spec *core.CommandSpec, sessionID string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) (*StandaloneSession, error) {
	return ConnectStartedWorkerWithTimeout(ctx, spec, sessionID, executor, locator, workerRoot, workerStartupConnectTimeout)
}

// ConnectStartedWorkerStatus connects for Create readiness without attaching
// a durable projection.
func ConnectStartedWorkerStatus(ctx context.Context, spec *core.CommandSpec, sessionID string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) (*RelayClient, error) {
	return ConnectStartedWorkerStatusWithTimeout(ctx, spec, sessionID, executor, locator, workerRoot, workerStartupConnectTimeout)
}

// ConnectStartedWorkerStatusWithTimeout waits for a control socket without
// attaching the projection. A restart can need longer than Create to replay
// the worker's journal.
func ConnectStartedWorkerStatusWithTimeout(ctx context.Context, spec *core.CommandSpec, sessionID string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, timeout time.Duration) (*RelayClient, error) {
	connection := &startingWorkerConnection[*RelayClient]{
		connect: func(ctx context.Context, spec core.CommandSpec, sessionID string) (*RelayClient, error) {
			return ConnectRelayClient(ctx, &spec, sessionID)
		},
		spec:       spec,
		sessionID:  sessionID,
		locator:    locator,
		workerRoot: workerRoot,
	}
	return connectToStartingWorker[*RelayClient](ctx, connection, executor, timeout)
}

// ConnectStartedWorkerWithTimeout is ConnectStartedWorker with an explicit
// wait. Restarting a worker over a large durable journal recovers that journal
// before it binds `control.sock`, so a checkpoint bounce has to outlast that
// recovery.
func ConnectStartedWorkerWithTimeout(ctx context.Context, spec *core.CommandSpec, sessionID string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, timeout time.Duration) (*StandaloneSession, error) {
	connection := &startingWorkerConnection[*StandaloneSession]{
		connect: func(ctx context.Context, spec core.CommandSpec, sessionID string) (*StandaloneSession, error) {
			return ConnectCommand(ctx, &spec, sessionID)
		},
		spec:       spec,
		sessionID:  sessionID,
		locator:    locator,
		workerRoot: workerRoot,
	}
	return connectToStartingWorker[*StandaloneSession](ctx, connection, executor, timeout)
}

// WorkerStartupFailure is the marker on a failure from the startup connect
// wait, saying whether the worker had got as far as publishing its control
// socket.
//
// A worker that never did has no relay, no durable journal and no harness, so
// starting a new one over the same root cannot duplicate or corrupt work. A
// caller that wants to retry a failed start needs exactly this fact, and only
// this wait knows it.
type WorkerStartupFailure struct {
	ReachedSocket    bool
	OwnershipUnknown bool
}

func (f WorkerStartupFailure) Error() string {
	if f.OwnershipUnknown && !f.ReachedSocket {
		return "whether the worker published its control socket is unknown"
	}
	if f.ReachedSocket {
		return "the worker had published its control socket"
	}
	return "the worker never published a control socket"
}

// UnsealedSuspendRefusal: the worker refused checkout quiescence after
// opening an unsealed relay.
type UnsealedSuspendRefusal struct{}

func (UnsealedSuspendRefusal) Error() string {
	return "the worker refused to quiesce an unsealed suspend"
}

// startupVerdict is what one look at the worker says the wait should do next:
// Hopeless (the worker will never answer; Reason says why, and Refusal is the
// sentence the worker wrote for whoever asked) or Working (the worker is
// alive; Step is the step it is on).
type startupVerdict struct {
	Hopeless bool
	Reason   string
	Refusal  *string
	Step     *string
}

func verdict(probe *workerstaging.WorkerProbe) startupVerdict {
	// Legacy Windows evidence cannot identify the detached launch before it
	// acquires the root. Retain it for diagnostics, but never end the wait.
	if probe.Holder != "" && !probe.IdentifiesLaunch() {
		return startupVerdict{}
	}
	// A worker that wrote its exit record, or whose process is gone, will never
	// accept a connection, so report what it did instead of waiting it out.
	if probe.Exit != nil && !probe.Alive() {
		return startupVerdict{Hopeless: true, Reason: probe.String(), Refusal: probe.Exit.Refusal}
	}
	// The worker clears the previous startup record after claiming its root;
	// a probe before then can still see the previous launch's records.
	// With no record and no process, the worker may not have started
	// yet: a detached launch returns before its shell reaches the worker's own
	// command line, which a loaded machine can take seconds to do. That is not
	// evidence of death, so only the clock ends this wait.
	if !probe.Alive() && probe.Startup != nil {
		return startupVerdict{Hopeless: true, Reason: probe.String()}
	}
	var step *string
	if reported, ok := probe.Step(); ok {
		step = &reported
	}
	return startupVerdict{Step: step}
}

// taskOutcome is what one goroutine of a taskGroup finished with: its value,
// or the failure of a panic (tokio's JoinError).
type taskOutcome[T any] struct {
	id    uint64
	value T
	err   error
}

// taskGroup is the part of tokio's JoinSet the connect wait uses: goroutines
// that finish into one queue and wake the wait loop, collected without
// blocking by the loop, which owns the group. Closing it aborts what is left
// by cancelling their context, as dropping the set does.
type taskGroup[T any] struct {
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan<- struct{}
	done   *async.Unbounded[taskOutcome[T]]
	// discard disposes of a value that finished after the group was closed,
	// which nobody will ever collect.
	discard func(T)
	nextID  uint64
	// live counts the tasks started and not yet collected.
	live int
}

func newTaskGroup[T any](parent context.Context, wake chan<- struct{}, discard func(T)) *taskGroup[T] {
	ctx, cancel := context.WithCancel(parent)
	return &taskGroup[T]{ctx: ctx, cancel: cancel, wake: wake, done: async.NewUnbounded[taskOutcome[T]](), discard: discard}
}

func (g *taskGroup[T]) spawn(work func(ctx context.Context) T) uint64 {
	id := g.nextID
	g.nextID++
	g.live++
	go func() {
		outcome := taskOutcome[T]{id: id}
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					outcome.err = async.PanicAsError(recovered)
				}
			}()
			outcome.value = work(g.ctx)
		}()
		if err := g.done.Send(outcome); err != nil {
			if outcome.err == nil && g.discard != nil {
				g.discard(outcome.value)
			}
			return
		}
		select {
		case g.wake <- struct{}{}:
		default:
		}
	}()
	return id
}

// tryJoin collects one finished task without waiting.
func (g *taskGroup[T]) tryJoin() (taskOutcome[T], bool) {
	outcome, ok, _ := g.done.TryRecv()
	if ok {
		g.live--
	}
	return outcome, ok
}

func (g *taskGroup[T]) isEmpty() bool { return g.live == 0 }

func (g *taskGroup[T]) close() {
	g.cancel()
	g.done.Close()
	for {
		outcome, ok, _ := g.done.TryRecv()
		if !ok {
			return
		}
		if outcome.err == nil && g.discard != nil {
			g.discard(outcome.value)
		}
	}
}

// discardRelay closes a connection nobody will use: Rust drops it.
func discardRelay(relay any) {
	switch connection := relay.(type) {
	case *RelayClient:
		if connection != nil {
			connection.Close()
		}
	case *StandaloneSession:
		if connection != nil && connection.Client != nil {
			connection.Client.Close()
		}
	}
}

// connectAttemptResult is what one connection attempt finished with.
type connectAttemptResult[R any] struct {
	relay R
	err   error
}

// connectAttempts are the connection attempts in flight, each in its own
// goroutine, with the instant each started. Closing the set aborts whatever is
// left. The wait loop owns it.
type connectAttempts[R any] struct {
	tasks   *taskGroup[connectAttemptResult[R]]
	started map[uint64]time.Time
}

func newConnectAttempts[R any](parent context.Context, wake chan<- struct{}) *connectAttempts[R] {
	discard := func(result connectAttemptResult[R]) {
		if result.err == nil {
			discardRelay(result.relay)
		}
	}
	return &connectAttempts[R]{tasks: newTaskGroup(parent, wake, discard), started: map[uint64]time.Time{}}
}

func (a *connectAttempts[R]) start(attempt func(ctx context.Context) (R, error)) {
	started := time.Now()
	// Spawn only returns the id; the attempt cannot finish before it is
	// recorded because the wait loop, which owns the map, collects results.
	id := a.tasks.spawn(func(ctx context.Context) connectAttemptResult[R] {
		relay, err := attempt(ctx)
		return connectAttemptResult[R]{relay: relay, err: err}
	})
	a.started[id] = started
}

func (a *connectAttempts[R]) isEmpty() bool { return a.tasks.isEmpty() }

// tryJoin collects one finished attempt without waiting.
func (a *connectAttempts[R]) tryJoin() (taskOutcome[connectAttemptResult[R]], bool) {
	return a.tasks.tryJoin()
}

// settle is the outcome of one attempt that finished: the attempt's own result,
// or the error of a task that panicked or was aborted.
func (a *connectAttempts[R]) settle(joined taskOutcome[connectAttemptResult[R]]) (async.Result[R], error) {
	if joined.err != nil {
		return async.Result[R]{}, fmt.Errorf("worker relay connection task failed: %w", joined.err)
	}
	delete(a.started, joined.id)
	return async.Result[R]{Value: joined.value.relay, Err: joined.value.err}, nil
}

// allStartedBefore is whether every attempt still in flight began before
// instant.
func (a *connectAttempts[R]) allStartedBefore(instant time.Time) bool {
	for _, started := range a.started {
		if !started.Before(instant) {
			return false
		}
	}
	return true
}

func (a *connectAttempts[R]) close() { a.tasks.close() }

// probeOutcome is what one progress probe of the starting worker finished with.
type probeOutcome struct {
	found workerstaging.WorkerProbe
	err   error
}

// connectToStartingWorker waits for a worker that was just started to accept
// a relay connection.
//
// The wait watches the worker, not only the clock. A worker that has died, or
// that recorded its own exit, fails immediately with the reason. A worker that
// has not started yet — no process and no startup record — gets the initial
// window. A worker found alive, before serving as much as after it, is waited
// for up to the ceiling: alive on one step is slow, not stuck, and only the
// ceiling ends that wait.
//
// Nothing in the wait blocks. Connection attempts and progress probes each run
// in their own goroutines (at most one probe at a time), and the loop only
// selects over them, its timers and cancellation. A probe still running when
// the wait ends, for any reason, is cancelled, and the failure reports the
// last probe that completed. A probe still running at the deadline is waited
// for, up to the ceiling, because its result can extend the deadline. A
// connection that finishes is used before any decision based on a probe.
//
// A pending connection survives progress probes and is never cancelled for
// being slow. A failed attempt is replaced after the connection interval. An
// attempt can also sit unanswered in a previous worker's socket or backlog, so
// an accepting worker gets a new attempt beside the pending ones whenever
// every one of them began before the latest completed probe: that probe was an
// SSH round trip made after they started, so the transport works and they are
// presumed stuck. That is at most one new attempt per probe; the first attempt
// to connect wins. The first probe follows the first failed attempt or the
// probe interval.
func connectToStartingWorker[Relay any](ctx context.Context, probe startingWorkerProbe[Relay], executor core.CommandExecutor, timeout time.Duration) (Relay, error) {
	var none Relay
	started := time.Now()
	ceiling := started.Add(max(timeout, workerStartupConnectCeiling))
	deadline := started.Add(timeout)
	nextProbe := started.Add(workerStartupProbeInterval)
	var step *string
	var lastError error
	// Why the latest probe of the worker failed, when it did.
	var probeError error
	accepting := false
	// workerAlive is whether the latest successful probe found the
	// worker's process; a later probe that finds none clears it.
	workerAlive := false
	launchUnidentified := false
	reachedSocket := false
	// Both groups wake the loop once a result is queued.
	wake := make(chan struct{}, 1)
	attempts := newConnectAttempts[Relay](ctx, wake)
	defer attempts.close()
	attempts.start(probe.connectAttempt)
	nextAttempt := started
	firstAttempt := true
	// The probe in flight, if any, and when it began. The flag cancels it, and
	// any later one, on every way out of this function.
	probeCancelled := new(atomic.Bool)
	defer probeCancelled.Store(true)
	probes := newTaskGroup[probeOutcome](ctx, wake, nil)
	defer probes.close()
	probeBegan := started
	// When the latest probe that told us about the worker began.
	var lastProbeBegan *time.Time
	// The deadline a final probe was started for, so each deadline gets one.
	var finalProbeFor *time.Time
	startProbe := func() {
		probes.spawn(func(ctx context.Context) probeOutcome {
			found, err := probe.inspect(ctx, probeCancelled)
			return probeOutcome{found: found, err: err}
		})
	}
	for {
		if executor.CancellationRequested() {
			return none, core.OperationCancelled("operation cancelled while connecting to the worker relay")
		}
		// A connection that finished is used before any probe is read.
		for {
			joined, ok := attempts.tryJoin()
			if !ok {
				break
			}
			settled, err := attempts.settle(joined)
			if err != nil {
				return none, err
			}
			if settled.Err == nil {
				return settled.Value, nil
			}
			lastError = settled.Err
			if firstAttempt {
				nextProbe = time.Now()
				firstAttempt = false
			}
			nextAttempt = time.Now().Add(workerStartupConnectInterval)
		}
		if joined, ok := probes.tryJoin(); ok {
			if joined.err != nil {
				return none, fmt.Errorf("worker probe task failed: %w", joined.err)
			}
			inspected := joined.value
			now := time.Now()
			nextProbe = now.Add(workerStartupProbeInterval)
			if inspected.err == nil {
				found := inspected.found
				launchUnidentified = !found.IdentifiesLaunch()
				probeError = nil
				if found.EvidenceError != "" {
					probeError = fmt.Errorf("worker records unavailable: %s", found.EvidenceError)
				}
				began := probeBegan
				lastProbeBegan = &began
				if found.IdentifiesLaunch() {
					accepting = accepting || found.Accepting()
					reachedSocket = reachedSocket || found.ReachedSocket()
				}
				judged := verdict(&found)
				if judged.Hopeless {
					failure := lastError
					if failure == nil {
						failure = fmt.Errorf("the connection attempt was still pending after %ds", int(time.Since(started)/time.Second))
					}
					err := fmt.Errorf("%w: %s: %w", WorkerStartupFailure{ReachedSocket: reachedSocket}, judged.Reason, failure)
					if judged.Refusal != nil {
						err = core.RefusalPrecondition(*judged.Refusal).Wrap(err)
						if foundStep, hasStep := found.Step(); !reachedSocket && hasStep && foundStep == "checkout-quiescence" {
							err = fmt.Errorf("%w: %w", UnsealedSuspendRefusal{}, err)
						}
					}
					return none, err
				}
				reported := judged.Step
				workerAlive = found.Alive()
				if reported != nil {
					step = reported
				}
				// Each successful probe recomputes the deadline. A live
				// worker is slow, not stuck, and a worker that has
				// recorded a step has started: only the ceiling ends
				// those waits, on whatever step they are on. A probe
				// that finds neither process nor record — the worker
				// has not started, or was seen before its first record
				// and is now gone — restores the initial window, so a
				// failed launch is not held to the ceiling on one
				// sighting. A failed probe leaves the deadline
				// unchanged.
				if accepting || found.Alive() || step != nil {
					deadline = ceiling
				} else {
					deadline = started.Add(timeout)
				}
			} else {
				slog.Debug("could not probe a starting worker", "error", inspected.err.Error())
				probeError = inspected.err
			}
		}
		now := time.Now()
		// The decision at the deadline needs a current look at the worker: the
		// last probe may predate a step or the socket. With no probe running,
		// one final probe starts; it, or a probe still running, is waited for
		// up to the ceiling, and progress it reports extends the deadline.
		if !now.Before(deadline) && now.Before(ceiling) && probes.isEmpty() && (finalProbeFor == nil || !finalProbeFor.Equal(deadline)) {
			forDeadline := deadline
			finalProbeFor = &forDeadline
			probeBegan = now
			firstAttempt = false
			startProbe()
		}
		if !now.Before(deadline) && (probes.isEmpty() || !now.Before(ceiling)) {
			if !attempts.isEmpty() {
				lastError = fmt.Errorf("the connection attempt was still pending after %ds", int(time.Since(started)/time.Second))
			} else if lastError != nil {
				lastError = fmt.Errorf("the last connection attempt failed: %w", lastError)
			}
			break
		}
		if probes.isEmpty() && !now.Before(nextProbe) {
			probeBegan = now
			firstAttempt = false
			startProbe()
		}
		// An attempt made before this worker accepted can sit in a previous
		// worker's socket or backlog and never be answered.
		pendingAreStuck := accepting && lastProbeBegan != nil && attempts.allStartedBefore(*lastProbeBegan)
		// Past the deadline the wait is only giving the final probe its
		// chance; a connection started now could still be pending when it
		// answers and would replace the last real failure with a timeout.
		if now.Before(deadline) && !now.Before(nextAttempt) && (attempts.isEmpty() || pendingAreStuck) {
			attempts.start(probe.connectAttempt)
		}
		limit := deadline
		if !now.Before(deadline) {
			limit = ceiling
		}
		wakeAt := now.Add(CancellationPollInterval)
		if limit.Before(wakeAt) {
			wakeAt = limit
		}
		if probes.isEmpty() && nextProbe.Before(wakeAt) {
			wakeAt = nextProbe
		}
		if nextAttempt.After(now) && nextAttempt.Before(wakeAt) {
			wakeAt = nextAttempt
		}
		timer := time.NewTimer(wakeAt.Sub(now))
		select {
		case <-wake:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return none, fmt.Errorf("operation cancelled while connecting to the worker relay: %w", ctx.Err())
		}
	}
	waited := int(time.Since(started) / time.Second)
	var gaveUp string
	switch {
	case accepting:
		last := "serving"
		if step != nil {
			last = *step
		}
		gaveUp = fmt.Sprintf("the worker has been accepting connections since its \"serving\" step (last step %s)", core.RustDebugString(last))
	case step != nil && probeError != nil:
		gaveUp = fmt.Sprintf("worker relay did not accept a connection in %ds; its last startup step was %s and the worker could not be probed: %s",
			waited, core.RustDebugString(*step), probeError.Error())
	case step != nil && workerAlive:
		gaveUp = fmt.Sprintf("worker relay did not accept a connection in %ds; its last startup step was %s and the worker was still alive",
			waited, core.RustDebugString(*step))
	case step != nil:
		gaveUp = fmt.Sprintf("worker relay did not accept a connection in %ds; its last startup step was %s but the worker was not found",
			waited, core.RustDebugString(*step))
	case probeError != nil:
		gaveUp = fmt.Sprintf("worker relay did not accept a connection in %ds; the worker could not be probed: %s",
			waited, probeError.Error())
	case workerAlive:
		gaveUp = fmt.Sprintf("worker relay did not accept a connection in %ds; the worker was still alive but recorded no startup step",
			waited)
	default:
		gaveUp = fmt.Sprintf("worker relay did not accept a connection in %ds; it recorded no startup step", waited)
	}
	if launchUnidentified {
		gaveUp += "; cannot tell this launch's records from a previous launch's"
	}
	marker := WorkerStartupFailure{ReachedSocket: reachedSocket, OwnershipUnknown: probeError != nil || lastProbeBegan == nil || workerAlive || launchUnidentified}
	if lastError != nil {
		return none, fmt.Errorf("%w: %s: %w", marker, gaveUp, lastError)
	}
	return none, fmt.Errorf("%s: %w", gaveUp, marker)
}
