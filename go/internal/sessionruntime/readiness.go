// Port of mj-session-runtime/src/readiness.rs.

// Startup readiness probes for native sessions and starting workers.

package sessionruntime

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The Rust module re-exports `mj_core::relay::NATIVE_SESSION_STARTUP_TIMEOUT`
// (`core.NativeSessionStartupTimeout`) and
// `mj_session_types::HarnessPreparationFailure`
// (`sessiontypes.HarnessPreparationFailure`); Go uses them directly.

// workerStartupConnectTimeout is how long a worker that has said nothing at
// all is waited for. A worker that is recording startup progress is waited
// for longer; see workerStartupProgressGrace.
const workerStartupConnectTimeout = 30 * time.Second

// workerStartupProgressGrace is how long a worker may stay on one startup
// step before serving begins. Recovering a large durable journal is one
// legitimately slow step.
const workerStartupProgressGrace = 60 * time.Second

// workerStartupConnectCeiling is the longest a worker may take to accept a
// connection however much progress it reports. This is the same ceiling the
// ACP runtime wait uses, so the two cannot disagree about when a startup has
// gone on too long.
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

func DefaultProbeReadinessObservation(ctx context.Context, probe NativeSessionProbe) (NativeSessionReadiness, *ReadinessPosition, error) {
	panic("unported: mj-session-runtime/src/readiness.rs NativeSessionProbe::readiness_observation")
}

// Returns false when a queue-only wake requires polling for this wait.
func DefaultProbeWaitReadinessChange(ctx context.Context, probe NativeSessionProbe, observed ReadinessPosition, interrupted <-chan struct{}) (bool, error) {
	panic("unported: mj-session-runtime/src/readiness.rs NativeSessionProbe::wait_readiness_change")
}

// NativeSessionReadiness is the probe method of StandaloneSession.
func (s *StandaloneSession) NativeSessionReadiness(ctx context.Context) (NativeSessionReadiness, error) {
	panic("unported: mj-session-runtime/src/readiness.rs StandaloneSession::native_session_readiness")
}

// ReadinessObservation is the probe method of StandaloneSession.
func (s *StandaloneSession) ReadinessObservation(ctx context.Context) (NativeSessionReadiness, *ReadinessPosition, error) {
	panic("unported: mj-session-runtime/src/readiness.rs StandaloneSession::readiness_observation")
}

// WaitReadinessChange is the probe method of StandaloneSession.
func (s *StandaloneSession) WaitReadinessChange(ctx context.Context, observed ReadinessPosition, interrupted <-chan struct{}) (bool, error) {
	panic("unported: mj-session-runtime/src/readiness.rs StandaloneSession::wait_readiness_change")
}

// NativeSessionReadiness is the probe method of RelayClient.
func (c *RelayClient) NativeSessionReadiness(ctx context.Context) (NativeSessionReadiness, error) {
	panic("unported: mj-session-runtime/src/readiness.rs RelayClient::native_session_readiness")
}

// ReadinessObservation is the probe method of RelayClient.
func (c *RelayClient) ReadinessObservation(ctx context.Context) (NativeSessionReadiness, *ReadinessPosition, error) {
	panic("unported: mj-session-runtime/src/readiness.rs RelayClient::readiness_observation")
}

// WaitReadinessChange is the probe method of RelayClient.
func (c *RelayClient) WaitReadinessChange(ctx context.Context, observed ReadinessPosition, interrupted <-chan struct{}) (bool, error) {
	panic("unported: mj-session-runtime/src/readiness.rs RelayClient::wait_readiness_change")
}

func nativeSessionReadinessOf(operational *core.RelayOperationalState) NativeSessionReadiness {
	panic("unported: mj-session-runtime/src/readiness.rs native_session_readiness")
}

func WaitForNativeSession(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, harness core.HarnessKind) (string, error) {
	panic("unported: mj-session-runtime/src/readiness.rs wait_for_native_session")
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
	panic("unported: mj-session-runtime/src/readiness.rs LegacyStartupDeadline::deadline")
}

func (d *legacyStartupDeadline) observe(readiness *NativeSessionReadiness, now time.Time) {
	panic("unported: mj-session-runtime/src/readiness.rs LegacyStartupDeadline::observe")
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
	panic("unported: mj-session-runtime/src/readiness.rs NativeReadinessStage::new")
}

func (s *nativeReadinessStage) observe(readiness *NativeSessionReadiness) {
	panic("unported: mj-session-runtime/src/readiness.rs NativeReadinessStage::observe")
}

func (s *nativeReadinessStage) set(stage core.ProvisionStage) {
	panic("unported: mj-session-runtime/src/readiness.rs NativeReadinessStage::set")
}

func waitForNativeSessionWithStage(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, harness core.HarnessKind, fallbackStage core.ProvisionStage) (string, error) {
	panic("unported: mj-session-runtime/src/readiness.rs wait_for_native_session_with_stage")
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
	panic("unported: mj-session-runtime/src/readiness.rs wait_for_harness_prepared_in_stage")
}

// waitForStartup is the shared startup wait. ok is false when preparation
// finished and the caller asked to stop there (untilPrepared); otherwise the
// native session id.
func waitForStartup(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, harness core.HarnessKind, fallbackStage core.ProvisionStage, untilPrepared bool) (sessionID string, ok bool, err error) {
	panic("unported: mj-session-runtime/src/readiness.rs wait_for_startup")
}

// WaitForNativeSessionInStage waits for the ACP-native session while exposing
// the part of launch that is currently blocking. The guard is balanced on
// success, error, and cancel.
func WaitForNativeSessionInStage(ctx context.Context, relay NativeSessionProbe, executor core.CommandExecutor, stage core.ProvisionStage, harness core.HarnessKind) (string, error) {
	panic("unported: mj-session-runtime/src/readiness.rs wait_for_native_session_in_stage")
}

// startingWorkerProbe is one connection attempt against a worker that was
// started moments ago, plus a look at the worker itself so the retry loop can
// tell a worker that is still starting from one that is never going to
// answer. Relay is the connection type the attempt produces.
type startingWorkerProbe[Relay any] interface {
	connect(ctx context.Context) (Relay, error)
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
	panic("unported: mj-session-runtime/src/readiness.rs StartingWorkerConnection::connect")
}

func (c *startingWorkerConnection[Relay]) inspect(ctx context.Context, cancelled *atomic.Bool) (workerstaging.WorkerProbe, error) {
	panic("unported: mj-session-runtime/src/readiness.rs StartingWorkerConnection::inspect")
}

// ConnectStartedWorker connects to a worker daemon that was just started. The
// daemon binds its control socket only after it recovers durable state, so
// the first attempts usually fail; retry until the worker accepts, until the
// worker reports its own death, or until the startup window closes.
func ConnectStartedWorker(ctx context.Context, spec *core.CommandSpec, sessionID string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) (*StandaloneSession, error) {
	panic("unported: mj-session-runtime/src/readiness.rs connect_started_worker")
}

// ConnectStartedWorkerStatus connects for Create readiness without attaching
// a durable projection.
func ConnectStartedWorkerStatus(ctx context.Context, spec *core.CommandSpec, sessionID string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) (*RelayClient, error) {
	panic("unported: mj-session-runtime/src/readiness.rs connect_started_worker_status")
}

// ConnectStartedWorkerWithTimeout is ConnectStartedWorker with an explicit
// wait. Restarting a worker over a large durable journal recovers that journal
// before it binds `control.sock`, so a checkpoint bounce has to outlast that
// recovery.
func ConnectStartedWorkerWithTimeout(ctx context.Context, spec *core.CommandSpec, sessionID string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, timeout time.Duration) (*StandaloneSession, error) {
	panic("unported: mj-session-runtime/src/readiness.rs connect_started_worker_with_timeout")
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
	ReachedSocket bool
}

func (f WorkerStartupFailure) Error() string {
	panic("unported: mj-session-runtime/src/readiness.rs WorkerStartupFailure::fmt")
}

// UnsealedSuspendRefusal: the worker refused checkout quiescence after
// opening an unsealed relay.
type UnsealedSuspendRefusal struct{}

func (UnsealedSuspendRefusal) Error() string {
	panic("unported: mj-session-runtime/src/readiness.rs UnsealedSuspendRefusal::fmt")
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
	panic("unported: mj-session-runtime/src/readiness.rs verdict")
}

// connectAttemptResult is what one connection attempt finished with.
type connectAttemptResult[R any] struct {
	id    uint64
	relay Result[R]
}

// connectAttempts are the connection attempts in flight, each in its own
// goroutine, with the instant each started. Closing the set aborts whatever is
// left. The wait loop owns it.
type connectAttempts[R any] struct {
	tasks   *JoinSet[connectAttemptResult[R]]
	started map[uint64]time.Time
	nextID  uint64
}

func newConnectAttempts[R any]() *connectAttempts[R] {
	return &connectAttempts[R]{tasks: NewJoinSet[connectAttemptResult[R]](), started: map[uint64]time.Time{}}
}

func (a *connectAttempts[R]) start(ctx context.Context, attempt func(ctx context.Context) (R, error)) {
	panic("unported: mj-session-runtime/src/readiness.rs ConnectAttempts::start")
}

func (a *connectAttempts[R]) isEmpty() bool {
	panic("unported: mj-session-runtime/src/readiness.rs ConnectAttempts::is_empty")
}

// settle is the outcome of one attempt that finished: the attempt's own result,
// or the error of a task that panicked or was aborted.
func (a *connectAttempts[R]) settle(joined JoinResult[connectAttemptResult[R]]) (Result[R], error) {
	panic("unported: mj-session-runtime/src/readiness.rs ConnectAttempts::settle")
}

// allStartedBefore is whether every attempt still in flight began before
// instant.
func (a *connectAttempts[R]) allStartedBefore(instant time.Time) bool {
	panic("unported: mj-session-runtime/src/readiness.rs ConnectAttempts::all_started_before")
}

// connectToStartingWorker waits for a worker that was just started to accept
// a relay connection.
//
// The wait watches the worker, not only the clock. A worker that has died, or
// that recorded its own exit, fails immediately with the reason. A worker that
// keeps reaching new startup steps extends the initial window up to a
// ceiling. Before serving, a stalled step fails after the progress grace. Once
// serving is observed, only the ceiling ends the wait.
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
	panic("unported: mj-session-runtime/src/readiness.rs connect_to_starting_worker")
}
