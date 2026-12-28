// Port of mj-session-runtime/src/session_manager/tests.rs: the tests of the
// actor's backoff, lease and loss reporting (see session_manager_relay_test.go
// for the helpers).

package sessionruntime

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func smFileLines(t *testing.T, path string) int {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimSuffix(string(text), "\n"), "\n"))
}

// Hard-won: 94d7 container removal: relay hello retried ~10/s with no backoff after its container vanished
func TestSuppressedRecoveryPreservesHelloBackoff(t *testing.T) {
	const child = "MJ_TEST_SUPPRESSED_HELLO_CHILD"
	if !smIsChild(child) {
		t.Parallel()
		smRunInIsolatedChild(t, child, "TestSuppressedRecoveryPreservesHelloBackoff")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	// The durable target differs from this actor's stale recovery plan.
	root := t.TempDir()
	attempts := filepath.Join(root, "attempts")
	probed := filepath.Join(root, "probed")
	probe := core.NewCommandSpec("sh", []string{"-c", `touch "$PROBED"; printf starting`}).WithPurpose("record recovery probe")
	probe.Env["PROBED"] = probed
	spec := core.NewCommandSpec("sh", []string{"-c", `echo attempt >> "$ATTEMPTS"; exit 1`}).WithPurpose("failed relay hello")
	spec.Env["ATTEMPTS"] = attempts
	target := sessiontypes.RelaySessionTarget{
		SessionID: core.LeasedRelaySession,
		Spec:      spec,
		WorkerRecovery: &sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  smRecoverySourceTarget(),
			LivenessProbe: smControlPlan(probe),
			Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
				Description: "unused restart",
				Commands:    []core.CommandSpec{},
			}),
		},
	}
	actor := smStartActor(t, target)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		if err := actor.view.Changed(ctx); err != nil {
			t.Fatal(err)
		}
		if actor.view.BorrowAndUpdate().Error != nil {
			break
		}
	}
	// Recovery suppression must retain the actor and its two-second delay.
	time.Sleep(500 * time.Millisecond)
	select {
	case <-actor.done:
		t.Fatal("suppression must not respawn a fresh reconnect owner")
	default:
	}
	if got := smFileLines(t, attempts); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	// Once eligible, recovery must not wait out a cooldown for a probe that
	// suppression never performed.
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("record: %v %v", record, err)
	}
	record.Target = smRecoverySourceTarget()
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	smEventually(t, 10*time.Second, "suppression must not consume the recovery cooldown", func() bool {
		_, err := os.Stat(probed)
		return err == nil
	})
	if got := smFileLines(t, attempts); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	actor.retirement.SendReplace(true)
	<-actor.done
}

// The owner must drain delivery before giving a person's Move the relay.
func TestForegroundMovePreemptsDelegationDeliveryAndObtainsItsRelayLease(t *testing.T) {
	const child = "MJ_TEST_DEFERRED_SUBMIT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestForegroundMovePreemptsDelegationDeliveryAndObtainsItsRelayLease")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	ctx := context.Background()
	channels := SpawnSessionManagerForTest(t, ctx, nil, nil)
	channels.Targets.SendReplace([]sessiontypes.RelaySessionTarget{LeasedRelayTarget(root)})
	handle, err := channels.Control.WaitForSession(ctx, core.LeasedRelaySession, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	delivery, refusal := gate.TryStart(core.LeasedRelaySession, core.BackgroundWorkDelegationDelivery)
	if refusal != nil {
		t.Fatalf("delivery was refused: %v", refusal.Holders)
	}
	lease, err := handle.LeaseConnection(ctx, delivery)
	if err != nil {
		t.Fatal(err)
	}
	var cancelled atomic.Bool
	type entered struct {
		admission *core.ForegroundAdmission
		err       error
	}
	moving := make(chan entered, 1)
	go func() {
		admission, err := gate.EnterForeground(ctx, core.LeasedRelaySession, "Move", core.LifecycleOriginPerson, &cancelled, core.ProcessExecutor{})
		moving <- entered{admission: admission, err: err}
	}()
	smEventually(t, 5*time.Second, "the Move did not preempt the delivery", delivery.Cancelled)
	delivery.Release()
	select {
	case result := <-moving:
		t.Fatalf("admission must survive until the actor applies the return: %v", result.err)
	case <-time.After(100 * time.Millisecond):
	}
	lease.Release()
	var admission *core.ForegroundAdmission
	select {
	case result := <-moving:
		if result.err != nil {
			t.Fatal(result.err)
		}
		admission = result.admission
	case <-time.After(5 * time.Second):
		t.Fatal("the Move was never admitted")
	}
	moved, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		t.Fatalf("Move must never meet a duplicate actor lease: %v", err)
	}
	moved.Release()
	admission.Release()
	if err := channels.Shutdown.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 583e6ea48: delegation replication redialed workers deliberately stopped under a lifecycle lease.
func TestLifecycleLeaseStopsDelegationDialsUntilControlReturns(t *testing.T) {
	const child = "MJ_TEST_LEASE_STOPS_DELEGATION"
	if !smIsChild(child) {
		t.Parallel()
		smRunInIsolatedChild(t, child, "TestLifecycleLeaseStopsDelegationDialsUntilControlReturns")
		return
	}
	synctest.Test(t, checkLifecycleLeaseDials)
}

func checkLifecycleLeaseDials(t *testing.T) {
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shut down isolated writer: %v", err)
		}
	})
	// The isolated child uses its own executable only for the leased relay.
	// Each proxy launch schedules one callback. Drain those callbacks before
	// sampling so a pre-lease launch cannot count against the lease.
	var starts atomic.Int64
	proxies := targets.RegisterInProcessProxy(LeasedRelayTarget("").Spec.Program, func(lookup func(string) (string, bool), stdin io.Reader, stdout, _ io.Writer, killed <-chan struct{}) {
		starts.Add(1)
		worker.ServeLeasedRelayOn(lookup, stdin, stdout, killed)
	})
	t.Cleanup(proxies.Unregister)
	dials := func() int64 {
		synctest.Wait()
		return starts.Load()
	}
	actor, leaseID, owned := smLeaseALiveActor(t)
	defer func() { closeStandalone(owned) }()
	root := actor.relayRoot
	before := dials()
	if owned.subagentQueue != nil {
		t.Fatal("the lease retained a delegation observer")
	}
	requests := func() string {
		data, err := os.ReadFile(filepath.Join(root, core.RelayRequestLog))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	beforeSync := len(requests())
	// Model the stopped worker while its lifecycle owner still holds control.
	if err := os.WriteFile(filepath.Join(root, "worker-unreachable"), []byte("stopped for park or swap"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := owned.Sync(context.Background()); err == nil {
		t.Fatal("a stopped worker answered a sync")
	}
	if len(requests()) <= beforeSync {
		t.Fatal("the stopped worker received no request from Sync")
	}
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("record: %v %v", record, err)
	}
	record.State = core.SessionStateParked
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	// Advance virtual time through the reconnect window.
	time.Sleep(reconnectInterval * 3)
	if got := dials(); got != before {
		t.Fatalf("started %d proxies while leased", got-before)
	}

	owned.Close()
	owned = nil

	// The same lease can replace a worker. Returning it resumes replication,
	// whereas a park retires the actor while still holding its lease.
	if err := os.Remove(filepath.Join(root, "worker-unreachable")); err != nil {
		t.Fatal(err)
	}
	record.State = core.SessionStateRunning
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(root)
	owned, err = ConnectStandaloneSession(context.Background(), &target)
	if err != nil {
		t.Fatal(err)
	}
	if owned.WaitsForChanges() {
		t.Fatal("lifecycle connections do not start observers")
	}
	if got := dials(); got != before+1 {
		t.Fatalf("replacement started %d proxies, want only the control connection", got-before)
	}
	prior := len(requests())
	smReturn(t, actor, leaseID, owned)
	owned = nil
	smEventually(t, 10*time.Second, "returning control must resume queue observation", func() bool {
		return strings.Contains(requests()[prior:], "poll_subagent_queue")
	})
	if got := dials(); got <= before+1 {
		t.Fatal("returning control did not start a delegation proxy")
	}

	response := smLease(t, actor)
	granted := smMustRecv(t, response, 30*time.Second, "the lease was answered")
	if granted.Err != nil {
		t.Fatal(granted.Err)
	}
	lease := granted.Value
	defer lease.Close()
	// Hard-won: 583e6ea48: close returned its sealed connection before target teardown, restarting background polls.
	closed := *lease.ConnectionMut().Operational.Get()
	closed.Execution = core.RelayExecutionStateClosed
	lease.ConnectionMut().Operational = core.NewSharedSnapshot(closed)
	beforeClose := dials()
	lease.Release()
	smEventually(t, 5*time.Second, "the closed relay was published", func() bool {
		snapshot := actor.view.Borrow().Snapshot
		return snapshot != nil && snapshot.Operational.Get().Execution == core.RelayExecutionStateClosed
	})
	time.Sleep(reconnectInterval * 3)
	if got := dials(); got != beforeClose {
		t.Fatalf("started %d proxies after sealed return", got-beforeClose)
	}
	actor.retirement.SendReplace(true)
}

// smLogCapture records the log lines the process writes, so a test can read
// what the actor reported (Rust's CapturedLog).
type smLogCapture struct {
	mu     sync.Mutex
	events []smLogEvent
}

type smLogEvent struct {
	level   slog.Level
	message string
}

func (c *smLogCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *smLogCapture) Handle(_ context.Context, record slog.Record) error {
	var line strings.Builder
	line.WriteString(record.Message)
	record.Attrs(func(attr slog.Attr) bool {
		fmt.Fprintf(&line, " %s=%v", attr.Key, attr.Value)
		return true
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, smLogEvent{level: record.Level, message: line.String()})
	return nil
}

func (c *smLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *smLogCapture) WithGroup(string) slog.Handler      { return c }

// atOrAbove are the messages of at least level.
func (c *smLogCapture) atOrAbove(level slog.Level) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var messages []string
	for _, event := range c.events {
		if event.level >= level {
			messages = append(messages, event.message)
		}
	}
	return messages
}

func (c *smLogCapture) at(level slog.Level) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var messages []string
	for _, event := range c.events {
		if event.level == level {
			messages = append(messages, event.message)
		}
	}
	return messages
}

// Hard-won: 583e6ea48: every transport retry and proxy exit repeated the same worker-loss warning.
func TestWorkerLossWarnsOnceUntilReachableAndWarnsOnTheNextLoss(t *testing.T) {
	const child = "MJ_TEST_WORKER_LOSS_TRANSITIONS"
	if !smIsChild(child) {
		t.Parallel()
		smRunInIsolatedChild(t, child, "TestWorkerLossWarnsOnceUntilReachableAndWarnsOnTheNextLoss")
		return
	}
	log := &smLogCapture{}
	previous := slog.Default()
	slog.SetDefault(slog.New(log))
	defer slog.SetDefault(previous)
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	actor, leaseID, connection := smLeaseALiveActorWithReconnect(t, 100*time.Millisecond)
	root := actor.relayRoot
	marker := filepath.Join(root, "worker-unreachable")
	if err := os.WriteFile(marker, []byte("unexpected worker loss"), 0o644); err != nil {
		t.Fatal(err)
	}
	connection.Close()
	smReturn(t, actor, leaseID, nil)
	warnings := func() []string {
		var matched []string
		for _, message := range log.atOrAbove(slog.LevelInfo) {
			if strings.Contains(message, "session worker is ") {
				matched = append(matched, message)
			}
		}
		return matched
	}
	smEventually(t, 10*time.Second, "the worker loss was reported", func() bool { return len(warnings()) > 0 })
	// The stand-in logs the first request and exits on an unreachable worker,
	// so each reconnect contributes exactly one line. The third new request
	// starts only after the actor has handled the preceding two failures.
	beforeRetries := smRelayRequestsLogged(root)
	smEventually(t, 10*time.Second, "two reconnect failures were handled", func() bool {
		return smRelayRequestsLogged(root) >= beforeRetries+3
	})
	if got := warnings(); len(got) != 1 {
		t.Fatalf("warnings = %v, want one", got)
	}
	if !strings.Contains(warnings()[0], "unreachable") {
		t.Fatalf("first warning = %q", warnings()[0])
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	smEventually(t, 15*time.Second, "the worker's return was reported", func() bool { return len(warnings()) >= 2 })
	if !strings.Contains(warnings()[1], "reachable again") {
		t.Fatalf("second warning = %q", warnings()[1])
	}
	if err := os.WriteFile(marker, []byte("second worker loss"), 0o644); err != nil {
		t.Fatal(err)
	}
	smEventually(t, 10*time.Second, "the second loss was reported", func() bool { return len(warnings()) >= 3 })
	if got := warnings(); len(got) != 3 {
		t.Fatalf("warnings = %v, want three", got)
	}
	if !strings.Contains(warnings()[2], "unreachable") {
		t.Fatalf("third warning = %q", warnings()[2])
	}
	for _, message := range log.at(slog.LevelWarn) {
		if strings.Contains(message, "relay request failed") || strings.Contains(message, "dropped relay proxy") ||
			strings.Contains(message, "delegation is unavailable") {
			t.Fatalf("a retry repeated the loss warning: %s", message)
		}
	}
	actor.retirement.SendReplace(true)
}
