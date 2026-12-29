//go:build unix

package sessionruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

const smReconnectProxyLockEnv = "MJ_TEST_PROXY_LOCK"

func smFlockRetry(fd int, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// smHoldReconnectProxyLock acquires a shared flock on the test's lock file so
// the parent test can wait until every stand-in relay subprocess has exited.
// The kernel releases the lock as soon as the process terminates, even after
// SIGKILL or when a container PID 1 leaves the child as an unreaped zombie.
func smHoldReconnectProxyLock(t *testing.T) func() {
	t.Helper()
	lockPath := os.Getenv(smReconnectProxyLockEnv)
	if lockPath == "" {
		return func() {}
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := smFlockRetry(int(file.Fd()), syscall.LOCK_SH); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	return func() {
		_ = file.Close()
	}
}

func smTrackReconnectProxies(t *testing.T, target *sessiontypes.RelaySessionTarget) func() {
	t.Helper()
	lockPath := filepath.Join(t.TempDir(), "proxies.lock")
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	target.Spec.Env[smReconnectProxyLockEnv] = lockPath
	return func() {
		waitFile, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
		if err != nil {
			t.Errorf("open reconnect proxy lock: %v", err)
			return
		}
		defer waitFile.Close()
		smEventually(t, 30*time.Second, "relay proxies exited", func() bool {
			err := smFlockRetry(int(waitFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				return true
			}
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				return false
			}
			t.Fatalf("acquire reconnect proxy lock: %v", err)
			return false
		})
	}
}

// Exercise the real status-78 fallback against an isolated worker root.
type controlStagingFixture struct {
	*ownedRecoveryFixture
	root, source, restarted         string
	transfers, publications, probes int
	afterCold                       func() error
}

const controlStagingStale = "#!/bin/sh\nexit 2\n"

func controlStagingWorker(answer string) []byte {
	return []byte(`#!/bin/sh
answer=` + core.PosixQuote(answer) + `
[ "$answer" != unserved ] && [ "$1 $2" = "worker liveness" ] || exit 2
echo "$answer"
exit 0
`)
}

func newControlStagingFixture(t *testing.T, answer string) *controlStagingFixture {
	t.Helper()
	dir := t.TempDir()
	f := &controlStagingFixture{
		root:      filepath.Join(dir, core.LeasedRelaySession),
		source:    filepath.Join(dir, "build", "mj-worker"),
		restarted: filepath.Join(dir, "restarted"),
	}
	for path, content := range map[string][]byte{
		f.source:                     workerstaging.StampedWorker(controlStagingWorker(answer)),
		filepath.Join(f.root, "hel"): []byte(controlStagingStale),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MJ_WORKER_BINARY", f.source)
	f.ownedRecoveryFixture = newOwnedRecoveryFixture(t, sessiontypes.WorkerRecoveryPlan{
		SourceTarget: core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(f.root)},
		Restart:      recoveryRestartPlan("restart test worker", touchSpec(f.restarted, "restart test worker")),
	})
	plan := &f.plan
	locator := plan.LaunchLocator
	var err error
	probe := workerstaging.WorkerLivenessCommand(&locator, plan.LaunchRoot)
	plan.LivenessProbe, err = targets.NewWorkerControlPlan("probe the worker", []targets.ControlCommand{probe}, &locator, core.LeasedRelaySession)
	if err != nil {
		t.Fatal(err)
	}
	if plan.BinaryRefresh, err = workerstaging.WorkerBinaryRefreshPlan(&locator, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	f.gate = store.WorkerTestGate()
	f.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		return &controlStagingExecutor{CommandExecutor: executor, f: f}
	}
	return f
}

func (f *controlStagingFixture) hasControl() bool {
	_, err := os.Lstat(filepath.Join(f.root, "hel-control"))
	return err == nil
}

// sessionFree is whether a concurrent observer could take the session's
// admission and a real worker permit now.
func (f *controlStagingFixture) sessionFree() bool {
	permit, err := store.WorkerTestObservation(context.Background(), core.LeasedRelaySession)
	if err != nil {
		f.t.Errorf("worker observation: %v", err)
	}
	if permit == nil {
		return false
	}
	permit.Release()
	return true
}

type controlStagingExecutor struct {
	core.CommandExecutor
	f *controlStagingFixture
}

func (e *controlStagingExecutor) Execute(c *core.CommandSpec) (core.CommandOutput, error) {
	return e.observe(c, e.CommandExecutor.Execute)
}

// ExecuteWithoutDeadline is how staging runs its steps.
func (e *controlStagingExecutor) ExecuteWithoutDeadline(c *core.CommandSpec) (core.CommandOutput, error) {
	return e.observe(c, e.CommandExecutor.ExecuteWithoutDeadline)
}

func (e *controlStagingExecutor) observe(c *core.CommandSpec, run func(*core.CommandSpec) (core.CommandOutput, error)) (core.CommandOutput, error) {
	f := e.f
	args := strings.Join(c.Args, " ")
	if strings.Contains(args, "worker liveness") {
		f.probes++
	}
	free, had := f.sessionFree(), f.hasControl()
	output, err := run(c)
	if !had && f.hasControl() {
		f.publications++
		if free {
			f.t.Errorf("%s published hel-control without owning the session", c.Purpose)
		}
	}
	if strings.Contains(args, f.source) {
		f.transfers++
		if !free {
			f.t.Errorf("%s transferred the cold build while recovery held the session", c.Purpose)
		}
		if f.transfers == 1 && f.afterCold != nil {
			if hookErr := f.afterCold(); hookErr != nil {
				return output, hookErr
			}
		}
	}
	return output, err
}

func (f *controlStagingFixture) check(published int, allowed ...string) {
	f.t.Helper()
	if f.transfers == 0 || f.publications != published {
		f.t.Errorf("transfers = %d, hel-control publications = %d, want %d", f.transfers, f.publications, published)
	}
	entries, err := os.ReadDir(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, entry := range entries {
		if !slices.Contains(allowed, entry.Name()) {
			f.t.Errorf("worker root keeps %q", entry.Name())
		}
	}
}

func (f *controlStagingFixture) reserveReview() *core.RecoveryReservation {
	f.t.Helper()
	review, err := f.gate.ReserveWhenIdle(f.t.Context(), core.LeasedRelaySession, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(review.Release)
	return review
}

func (f *controlStagingFixture) checkControlOnly() {
	f.t.Helper()
	f.check(1, "hel", "hel-control")
	if stale, err := os.ReadFile(filepath.Join(f.root, "hel")); err != nil || string(stale) != controlStagingStale {
		f.t.Fatalf("liveness replaced the running worker: %q, %v", stale, err)
	}
	if !f.hasControl() {
		f.t.Fatal("the control worker that answered is not staged")
	}
	mustNotExist(f.t, f.restarted, "liveness restarted the worker")
}

func TestRelayRecoveryStagesTheControlWorkerOutsideTheSessionPermit(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	f := newControlStagingFixture(t, "alive")
	f.reserveReview()
	f.expect(false, WorkerRecoveryOutcomeKindAlive)
	f.checkControlOnly()
}

func TestRelayRecoveryRestartsADeadWorkerAfterTheControlWorkerAnswersDead(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	f := newControlStagingFixture(t, "dead")
	review := f.reserveReview()
	outcome, err := f.run(false)
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindAdmissionRefused || outcome.AdmissionRefused == nil ||
		outcome.AdmissionRefused.kind != core.BackgroundWorkWorkerPreparation {
		t.Fatalf("expected review to defer restart preparation, got %+v, %v", outcome, err)
	}
	f.checkControlOnly()
	review.Release()

	f.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	f.check(1, "hel")
	mustExist(t, f.restarted, "a dead worker is restarted")
	want, err := os.ReadFile(f.source)
	if got, readErr := os.ReadFile(filepath.Join(f.root, "hel")); err != nil || readErr != nil || !bytes.Equal(got, want) {
		t.Fatalf("hel is not the current build: %v, %v", err, readErr)
	}
	if f.hasControl() {
		t.Fatal("the promoted worker left its control helper")
	}
}

func TestRelayRecoveryFailsOnceWhenTheStagedControlWorkerServesNothing(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	f := newControlStagingFixture(t, "unserved")
	if outcome, err := f.run(false); err == nil || !strings.Contains(err.Error(), "does not serve") {
		t.Fatalf("expected the staged control failure, got %+v, %v", outcome, err)
	}
	f.check(1, "hel", "hel-control")
	if f.probes != 3 {
		t.Fatalf("got %d probes, want initial, recheck and final attempt", f.probes)
	}
	mustNotExist(t, f.restarted, "recovery restarted a worker it could not probe")
}

func TestRelayRecoveryPublishesNothingWhenTheRootCanServeAfterPreparation(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	f := newControlStagingFixture(t, "alive")
	f.afterCold = func() error {
		// Another operation installs a current worker while recovery is not
		// holding the session.
		next := filepath.Join(f.root, "hel.next")
		if err := os.WriteFile(next, controlStagingWorker("alive"), 0o755); err != nil {
			return err
		}
		return os.Rename(next, filepath.Join(f.root, "hel"))
	}
	f.expect(false, WorkerRecoveryOutcomeKindAlive)
	f.check(0, "hel")
}

func (f *controlStagingFixture) moveTarget() error {
	session, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
	if err != nil || session == nil {
		return fmt.Errorf("session: %v", err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join(filepath.Dir(f.root), "moved", core.LeasedRelaySession))}
	return store.SaveSession(session)
}

func TestRelayRecoveryDoesNotRecreateAMovedRootBeforePreparation(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	f := newControlStagingFixture(t, "alive")
	wrap := f.wrap
	moved := false
	f.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		// The outer preparation executor is created after the first probe
		// releases admission and before the preparation attempt starts.
		if f.probes == 1 && !moved {
			held, refusal := f.gate.TryEnterForeground(core.LeasedRelaySession, "move", core.LifecycleOriginPerson)
			if refusal != nil {
				t.Errorf("Move refused between recovery passes: %v", refusal)
				return wrap(executor)
			}
			defer held.Release()
			if err := f.moveTarget(); err != nil {
				t.Error(err)
			} else if err := os.RemoveAll(f.root); err != nil {
				t.Error(err)
			}
			moved = true
		}
		return wrap(executor)
	}
	f.expect(false, WorkerRecoveryOutcomeKindSuppressed)
	if !moved || f.transfers != 0 || f.publications != 0 {
		t.Errorf("moved = %v, transfers = %d, publications = %d", moved, f.transfers, f.publications)
	}
	mustNotExist(t, f.root, "staging recreated the old worker root")
}

func TestRelayRecoveryPublishesNothingWhenTheTargetChangedAfterPreparation(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	f := newControlStagingFixture(t, "alive")
	f.afterCold = f.moveTarget
	f.expect(false, WorkerRecoveryOutcomeKindSuppressed)
	f.check(0, "hel")
}

func TestRelayRecoveryStandaloneControlFallback(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	f := newControlStagingFixture(t, "alive")
	id := core.LeasedRelaySession
	outcome, err := RecoverWorkerControlled(t.Context(), f.plan, false, &id, core.ProcessExecutor{})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindAlive || !f.hasControl() {
		t.Fatalf("standalone probe = %+v, control installed = %v, err = %v", outcome, f.hasControl(), err)
	}
}

func TestRelayRecoveryUnknownLivenessOnFullStorage(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	f := newControlStagingFixture(t, "alive")
	paths := core.SessionStoragePathsOf(f.plan.SourceTarget, core.LeasedRelaySession, "", nil)
	f.plan.Storage = paths
	targets.ObserveNoSpaceOn(paths.Host, paths.Connection, paths.All(), "No space left on device", uint64(time.Now().Unix()))
	outcome, err := f.run(false)
	if err == nil || !strings.Contains(err.Error(), "liveness is unknown while storage is full") || outcome.Kind == WorkerRecoveryOutcomeKindStorageFull {
		t.Fatalf("probe on full storage = %+v, err = %v", outcome, err)
	}
	if f.transfers != 0 || f.hasControl() {
		t.Fatalf("transfers = %d, control installed = %v", f.transfers, f.hasControl())
	}
}
