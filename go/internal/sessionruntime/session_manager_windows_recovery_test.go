package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type unresponsiveRecoveryExecutor struct {
	core.CancellableProcessExecutor
	gate                                           *core.RecoveryGate
	id                                             string
	installedDigest                                string
	digestCalls                                    int
	missingAfterPublish, checkPermit               bool
	published, staged, linked, promoted, restarted bool
}

type observedRecoveryExecutor struct {
	unresponsiveRecoveryExecutor
	wantDigest                  string
	answers                     []string
	probes, reads, publications int
	denied                      bool
	exit                        string
	directoryStatus             string
	directoryChecks             []string
}

func (e *observedRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "read worker launch state" {
		return core.CommandOutput{Status: 2, Stderr: []byte("unrecognized subcommand")}, nil
	}
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		if e.probes >= len(e.answers) {
			return core.CommandOutput{}, errors.New("too many liveness probes")
		}
		answer := e.answers[e.probes]
		e.probes++
		if answer == "control-failed" {
			return core.CommandOutput{Status: 1}, nil
		}
		return core.CommandOutput{Stdout: []byte(answer + "\n")}, nil
	}
	if command.Purpose == "publish and link Mjolnir worker" {
		e.publications++
	}
	if command.Purpose == "" {
		args := strings.Join(command.Args, " ")
		if strings.Contains(args, "windows-probe") {
			if e.wantDigest != "" && !strings.Contains(args, e.wantDigest) {
				return core.CommandOutput{}, errors.New("wrong recovery digest")
			}
			if strings.Contains(args, `"--mode" "directory"`) {
				e.directoryChecks = append(e.directoryChecks, args)
				if e.directoryStatus == "denied" {
					return core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\naccess denied\n\nhel-run-exit: 1\n")}, nil
				}
				return core.CommandOutput{Stdout: []byte(e.directoryStatus + "\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
			}
			e.reads++
			if !e.published {
				return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
			}
			if e.denied {
				return core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\naccess denied\n\nhel-run-exit: 1\n")}, nil
			}
			if strings.Contains(args, "missing-control") {
				return core.CommandOutput{Stdout: []byte("missing\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
			}
			exit := "null"
			if e.exit != "" {
				exit = e.exit
			}
			return core.CommandOutput{Stdout: []byte(exit), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
	}
	return e.unresponsiveRecoveryExecutor.Execute(command)
}

func runWindowsObservationRecovery(t *testing.T, answers []string, denied, late bool, expected WorkerRecoveryOutcomeKind, wantRestart bool) {
	t.Helper()
	const marker = "MJ_TEST_WINDOWS_OBSERVATION_RETRY"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("session: %v", err)
	}
	target := core.TargetLocatorSshBare{Host: "windows-observation-test", Workspace: "workspace/" + id}
	record.Target = target
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	if late {
		key := workerstaging.WorkerBinarySourceKey{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}
		workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{key: {Error: "missing at startup"}}})
	} else {
		pinTestWindowsRecoverySource(t, source)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + id, SSH: &core.SshTarget{Destination: "windows-observation-test", Os: core.SshHostOsWindows}}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, WindowsProbeLocator: locator, WindowsProbeRoot: "worker", Restart: recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test restart"))}
	gate := core.NewRecoveryGate()
	fixture := &observedRecoveryExecutor{unresponsiveRecoveryExecutor: unresponsiveRecoveryExecutor{gate: gate, id: id, checkPermit: true}, answers: answers, denied: denied}
	if late {
		fixture.wantDigest, err = core.WorkerExecutableDigest(source)
		if err != nil {
			t.Fatal(err)
		}
	}
	owned := configureOwnedRecoveryFixture(t, plan)
	owned.gate = gate
	owned.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	}
	outcome, err := owned.run(false)
	if denied {
		if err == nil || !strings.Contains(err.Error(), "access denied") || fixture.restarted {
			t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
		}
	} else if err != nil || outcome.Kind != expected || fixture.restarted != wantRestart {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
	if fixture.publications != 1 || !fixture.staged || fixture.probes != len(answers) {
		t.Fatalf("preparation/probes: %+v", fixture)
	}
	if wantRestart && fixture.reads != 2 {
		t.Fatalf("exit was not read exactly once: %+v", fixture)
	}
}

func TestWindowsRecoveryLateBuild(t *testing.T) {
	runWindowsObservationRecovery(t, []string{"alive", "control-failed", "control-failed"}, false, true, WorkerRecoveryOutcomeKindRestartedDead, true)
}
func TestWindowsRecoveryPreparesExitAfterLivenessChanges(t *testing.T) {
	runWindowsObservationRecovery(t, []string{"alive", "dead", "dead"}, false, false, WorkerRecoveryOutcomeKindRestartedDead, true)
}
func TestWindowsRecoveryRechecksAliveAfterPreparation(t *testing.T) {
	runWindowsObservationRecovery(t, []string{"alive", "dead", "alive"}, false, false, WorkerRecoveryOutcomeKindAlive, false)
}
func TestWindowsRecoveryExitAccessDeniedStaysPending(t *testing.T) {
	runWindowsObservationRecovery(t, []string{"alive", "dead", "dead"}, true, false, 0, false)
}
func TestWindowsRecoveryPreparesMissingLivenessFallback(t *testing.T) {
	runWindowsObservationRecovery(t, []string{"alive", "control-failed", "dead"}, false, false, WorkerRecoveryOutcomeKindRestartedDead, true)
}
func TestWindowsRecoveryLivenessAccessDeniedStaysPending(t *testing.T) {
	runWindowsObservationRecovery(t, []string{"alive", "control-failed", "control-failed"}, true, false, 0, false)
}

type blockedCleanupRecoveryExecutor struct {
	observedRecoveryExecutor
	cleanupStarted chan struct{}
	releaseCleanup chan struct{}
	pinPath        string
}

func (e *blockedCleanupRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "inspect worker launch state":
		return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
	case "link shared Mjolnir worker":
		if err := os.WriteFile(e.pinPath, []byte("linked"), 0600); err != nil {
			return core.CommandOutput{}, err
		}
		return core.CommandOutput{}, errors.New("sweep failed after linking")
	case "discard private worker staging":
		close(e.cleanupStarted)
		<-e.releaseCleanup
		return core.CommandOutput{}, os.Remove(e.pinPath)
	}
	return e.observedRecoveryExecutor.Execute(command)
}

func TestWindowsRecoveryBlockedCleanupReleasesSession(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_BLOCKED_RECOVERY_CLEANUP"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("session: %v", err)
	}
	target := core.TargetLocatorSshBare{Host: "blocked-cleanup-test", Workspace: "workspace/" + id}
	record.Target = target
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + id, SSH: &core.SshTarget{Destination: "blocked-cleanup-test", Os: core.SshHostOsWindows}}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: locator, SessionID: id, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test installed digest")}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, WindowsProbeLocator: &locator, WindowsProbeRoot: "worker", BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}}
	gate := core.NewRecoveryGate()
	fixture := &blockedCleanupRecoveryExecutor{observedRecoveryExecutor: observedRecoveryExecutor{unresponsiveRecoveryExecutor: unresponsiveRecoveryExecutor{gate: gate, id: id, published: true}, answers: []string{"dead", "dead"}}, cleanupStarted: make(chan struct{}), releaseCleanup: make(chan struct{}), pinPath: filepath.Join(t.TempDir(), "prepared")}
	done := make(chan error, 1)
	go func() {
		_, err := recoverWorkerForSession(context.Background(), gate, plan, false, &id, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
			fixture.CancellableProcessExecutor = executor
			return fixture
		})
		done <- err
	}()
	select {
	case <-fixture.cleanupStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not start")
	}
	if _, err := os.Stat(fixture.pinPath); err != nil {
		close(fixture.releaseCleanup)
		t.Fatalf("link not present before cleanup: %v", err)
	}
	attempt, refusal := gate.TryStart(id, core.BackgroundWorkRelayRecovery)
	if refusal != nil {
		close(fixture.releaseCleanup)
		t.Fatalf("cleanup held session admission: %+v", refusal)
	}
	admission := attempt.Admission()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	permit, err := store.WorkerPermitAcquire(ctx, id, admission)
	cancel()
	if err != nil {
		admission.Release()
		attempt.Release()
		close(fixture.releaseCleanup)
		t.Fatalf("cleanup held worker permit: %v", err)
	}
	permit.Release()
	admission.Release()
	attempt.Release()
	close(fixture.releaseCleanup)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "sweep failed after linking") {
		t.Fatalf("error=%v", err)
	}
	if _, err := os.Stat(fixture.pinPath); !os.IsNotExist(err) {
		t.Fatalf("cleanup left pin: %v", err)
	}
}

func (e *unresponsiveRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte("alive\n")}, nil
	case "detect target platform":
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case "test installed digest":
		e.digestCalls++
		if e.installedDigest != "" && e.digestCalls > 1 {
			return core.CommandOutput{}, errors.New("digest read under admission")
		}
		if e.installedDigest != "" {
			return core.CommandOutput{Stdout: []byte(e.installedDigest)}, nil
		}
		return core.CommandOutput{Stdout: []byte("old")}, nil
	case "verify shared Mjolnir worker":
		if !e.published || e.missingAfterPublish {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	case "publish and link Mjolnir worker":
		e.published = true
		return core.CommandOutput{}, nil
	case "link shared Mjolnir worker":
		if !strings.Contains(strings.Join(command.Args, " "), "--require-root") {
			return core.CommandOutput{}, errors.New("recovery link may create its root")
		}
		e.linked = true
		return core.CommandOutput{}, nil
	case "remove completed worker upload", "collect unused worker builds", "discard private worker staging":
		return core.CommandOutput{}, nil
	case "install the prepared Mjolnir worker":
		e.promoted = true
		return core.CommandOutput{}, nil
	case "test restart":
		e.restarted = true
		return core.CommandOutput{}, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
}

func TestWindowsRecoveryCurrentBinaryUsesPreparedDecision(t *testing.T) {
	const marker = "MJ_TEST_CURRENT_BUILD_PIN"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + id, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: locator, SessionID: id, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test installed digest")}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: smRecoverySourceTarget(), WindowsProbeLocator: &locator, WindowsProbeRoot: "worker", BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}, Restart: recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test restart"))}
	fixture := &observedRecoveryExecutor{unresponsiveRecoveryExecutor: unresponsiveRecoveryExecutor{installedDigest: digest, published: true}, answers: []string{"dead", "dead"}}
	owned := newOwnedRecoveryFixture(t, plan)
	owned.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	}
	outcome, err := owned.run(false)
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead || !fixture.restarted || fixture.digestCalls != 1 || fixture.staged {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
}

// A restart that waits for its backoff stages no replacement binary. Reading
// the dead worker's exit still works when the host helper is missing: the
// read asks for preparation, recovery prepares once and reads again.
func TestWindowsDeferredRecoveryReadsExitWithoutStaging(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_DEFERRED_RECOVERY"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)
	const id = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + id, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: locator, SessionID: id, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test installed digest")}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: smRecoverySourceTarget(), WindowsProbeLocator: &locator, WindowsProbeRoot: "worker", BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}, Restart: recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test restart"))}
	fixture := &observedRecoveryExecutor{answers: []string{"dead", "dead", "dead"}, exit: `{"reason":"worker exited: out of memory\nACP bridge stderr: tail"}`}
	owned := newOwnedRecoveryFixture(t, plan)
	owned.deferRestart = true
	owned.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	}
	deferred := func(what string) {
		t.Helper()
		outcome, err := owned.run(false)
		if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartDeferred || outcome.ExitCause.English() != "worker exited: out of memory" || fixture.restarted || fixture.promoted {
			t.Fatalf("%s: outcome=%+v fixture=%+v err=%v", what, outcome, fixture, err)
		}
	}
	// The helper is missing: the first read fails, preparation runs once,
	// and the second read finds the exit.
	deferred("missing helper")
	if fixture.publications != 1 || fixture.reads != 2 || fixture.probes != 3 {
		t.Fatalf("missing helper: %+v", fixture)
	}
	// With the helper in place, a later probe in the same wait reads the
	// exit and prepares nothing.
	fixture.answers = append(fixture.answers, "dead", "dead")
	digests, staged := fixture.digestCalls, fixture.staged
	fixture.staged = false
	deferred("helper present")
	if fixture.publications != 1 || fixture.reads != 3 || fixture.digestCalls != digests || fixture.staged {
		t.Fatalf("helper present: staged before %v, fixture %+v", staged, fixture)
	}
}

func (e *unresponsiveRecoveryExecutor) ExecuteWithStdinWithoutDeadline(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !e.checkPermit {
		_, err := io.Copy(io.Discard, input)
		e.staged = err == nil
		return core.CommandOutput{}, err
	}
	attempt, refusal := e.gate.TryStart(e.id, core.BackgroundWorkRelayRecovery)
	if refusal != nil {
		return core.CommandOutput{}, errors.New("publication held recovery admission")
	}
	defer attempt.Release()
	admission := attempt.Admission()
	defer admission.Release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	permit, err := store.WorkerPermitAcquire(ctx, e.id, admission)
	if err != nil {
		return core.CommandOutput{}, fmt.Errorf("publication held worker permit: %w", err)
	}
	permit.Release()
	_, err = io.Copy(io.Discard, input)
	e.staged = err == nil
	return core.CommandOutput{}, err
}

func TestWindowsUnresponsiveRecoveryPreparesOutsidePermit(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_RECOVERY_PERMIT_CHILD"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("session: %v", err)
	}
	target := core.TargetLocatorSshBare{Host: "windows-recovery-test", Workspace: "workspace/" + id}
	record.Target = target
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, Workspace: "workspace/" + id, SSH: &core.SshTarget{Destination: "windows-recovery-test", Os: core.SshHostOsWindows}}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: locator, SessionID: id, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test installed digest")}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, WindowsProbeLocator: &locator, WindowsProbeRoot: "worker", BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}, Restart: recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test restart"))}
	gate := core.NewRecoveryGate()
	var fixture *unresponsiveRecoveryExecutor
	owned := configureOwnedRecoveryFixture(t, plan)
	owned.gate = gate
	owned.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		if fixture == nil {
			fixture = &unresponsiveRecoveryExecutor{gate: gate, id: id, checkPermit: true}
		}
		fixture.CancellableProcessExecutor = executor
		return fixture
	}
	outcome, err := owned.run(true)
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedUnresponsive || !fixture.staged || !fixture.published || !fixture.linked || !fixture.promoted || !fixture.restarted {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
}

type fullMissingControlExecutor struct {
	core.CancellableProcessExecutor
	available bool
	reads     int
}

func (e *fullMissingControlExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Status: 1}, nil
	case "detect target platform":
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case "":
		if !strings.Contains(strings.Join(command.Args, " "), "windows-probe") {
			return core.CommandOutput{}, fmt.Errorf("unexpected command: %v", command.Args)
		}
		e.reads++
		if !e.available {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
		return core.CommandOutput{Stdout: []byte("missing\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected publication or command: %s", command.Purpose)
	}
}
func TestWindowsRecoveryFullDiskMissingControl(t *testing.T) {
	const marker = "MJ_TEST_FULL_MISSING_CONTROL_PIN"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: strings.Repeat("a", 64)}}}})

	for _, available := range []bool{true, false} {
		t.Run(fmt.Sprint(available), func(t *testing.T) {
			source := filepath.Join(t.TempDir(), "worker")
			if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("MJ_WORKER_BINARY", source)
			host := fmt.Sprintf("full-missing-%t", available)
			target := core.TargetLocatorSshBare{Host: host, Workspace: "workspace/test"}
			paths := core.SessionStoragePathsOf(target, "", "", nil)
			targets.ObserveNoSpaceOn(host, "", paths.All(), "No space left on device", uint64(time.Now().Unix()))
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: host, Os: core.SshHostOsWindows}}
			plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, Storage: paths, WindowsProbeLocator: locator, WindowsProbeRoot: "worker"}
			fixture := &fullMissingControlExecutor{available: available}
			outcome, err := recoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, false, nil, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
				fixture.CancellableProcessExecutor = executor
				return fixture
			})
			if available {
				if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindStorageFull {
					t.Fatalf("outcome=%+v err=%v", outcome, err)
				}
			} else if err == nil || outcome.Kind == WorkerRecoveryOutcomeKindStorageFull {
				t.Fatalf("outcome=%+v err=%v", outcome, err)
			}
			if fixture.reads < 1 {
				t.Fatalf("no helper probe: %+v", fixture)
			}
		})
	}
}

func windowsExitFixture(t *testing.T, host string) (*ownedRecoveryFixture, *observedRecoveryExecutor) {
	t.Helper()
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)

	target := core.TargetLocatorSshBare{Host: host, Workspace: "D:/work/" + core.LeasedRelaySession}
	ssh := &core.SshTarget{Destination: host, Os: core.SshHostOsWindows}
	paths := core.SessionStoragePaths{
		Host: host, Connection: core.StorageConnectionOf(ssh),
		WorkerRoot: core.WindowsWorkerDataRoot(), Others: []string{target.Workspace},
	}
	owned := newOwnedRecoveryFixture(t, sessiontypes.WorkerRecoveryPlan{
		SourceTarget: target, Storage: paths,
		WindowsProbeLocator: &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh, Workspace: target.Workspace},
		WindowsProbeRoot:    paths.WorkerRoot,
		Restart:             recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test restart")),
	})
	owned.initial = worker.LaunchRecord{Revision: 1, OperationID: "current-launch", State: worker.LaunchAccepted}
	probe := &observedRecoveryExecutor{
		unresponsiveRecoveryExecutor: unresponsiveRecoveryExecutor{published: true},
		answers:                      []string{"dead", "dead", "dead", "dead", "dead", "dead"},
	}
	owned.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		probe.CancellableProcessExecutor = executor
		return probe
	}
	return owned, probe
}

func TestWindowsRecoveryTypedMissingWorkingDirectoryIsWorkspaceMissing(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	t.Setenv("MJ_INSTANCE", "directory-obstruction")
	const directory = `D:\work\private-checkout`
	const diagnostic = "worker working directory " + directory + " is unavailable: path is not a directory"
	owned, probe := windowsExitFixture(t, "windows-missing-directory")
	owned.plan.Workspace = &sessiontypes.WorkerWorkspace{Directory: directory}
	var observed MissingTargetObservation
	owned.missingTarget = func(_ context.Context, _ string, obs MissingTargetObservation) (bool, func(), error) {
		observed = obs
		return true, nil, nil
	}
	exit := func(launch string) string {
		return fmt.Sprintf(`{"launch_id":%q,"reason":%q,"harness_startup_failure":{"message":%q,"kind":"working_directory_unavailable","no_space":false}}`, launch, diagnostic, diagnostic)
	}

	// Stale evidence must not prevent a new launch.
	probe.exit = exit("earlier-launch")
	owned.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	owned.initial = owned.record
	owned.initial.State = worker.LaunchAccepted
	probe.restarted = false
	probe.exit = exit(owned.initial.OperationID)

	if len(probe.directoryChecks) != 0 || observed != (MissingTargetObservation{}) {
		t.Fatalf("stale launch triggered checks %v or observation %+v", probe.directoryChecks, observed)
	}
	record, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("session: %v", err)
	}
	revision := record.UpdatedAt
	// Replay the same accepted launch and exit while only the directory changes.
	owned.deferRestart = true
	check := func(status string) (WorkerRecoveryOutcome, error) {
		t.Helper()
		probe.directoryStatus = status
		probe.directoryChecks = nil
		probe.answers = []string{"dead", "dead"}
		probe.probes = 0
		outcome, err := owned.run(false)
		if len(probe.directoryChecks) != 1 || !strings.Contains(probe.directoryChecks[0], `"--root" "`+directory+`"`) {
			t.Fatalf("%s: directory checks = %q, err = %v", status, probe.directoryChecks, err)
		}
		if status != "absent" && (observed != (MissingTargetObservation{}) || probe.restarted || outcome.WorkspaceMissing != "" || outcome.workspaceFailure != "") {
			t.Fatalf("%s: observation %+v, restarted %v, outcome %+v", status, observed, probe.restarted, outcome)
		}
		return outcome, err
	}
	if outcome, err := check("present"); err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartDeferred || outcome.ExitCause.English() != "" {
		t.Fatalf("present: outcome %+v, error %v", outcome, err)
	}
	if _, err := check("denied"); err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("denied: error %v", err)
	}
	outcome, err := check("absent")
	if err != nil {
		t.Fatal(err)
	}
	record, err = store.ReadDurableSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil || record.UpdatedAt != revision {
		t.Fatalf("session changed from revision %q: %+v, %v", revision, record, err)
	}
	if observed != (MissingTargetObservation{WorkspaceMissing: true, ObservedRevision: revision}) {
		t.Errorf("missing workspace observation = %+v, want only the marker and revision %q", observed, revision)
	}
	if record.LastError != nil {
		t.Errorf("worker diagnosis saved as LastError instead of awaiting the recovery-copy decision: %q", *record.LastError)
	}
	if outcome.Kind != WorkerRecoveryOutcomeKindWorkspaceMissing || outcome.WorkspaceMissing != directory || outcome.workspaceFailure != diagnostic || probe.restarted {
		t.Fatalf("outcome = %+v, restarted = %v; want WorkspaceMissing", outcome, probe.restarted)
	}
	if intent, err := store.LoadWorkerRestart(core.LeasedRelaySession); err != nil || intent != nil {
		t.Fatalf("restart left pending: %+v, %v", intent, err)
	}

	// The missing-target callback above left this revision untouched. A file
	// in the same place must now settle the failure without losing placement.
	observed = MissingTargetObservation{}
	logs := &smLockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(previous)
	outcome, err = check("not-directory")
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindHarnessStartupFailed {
		t.Fatalf("obstructed directory: %+v, %v", outcome, err)
	}
	id := core.LeasedRelaySession
	failed, err := store.ReadDurableSessionRecord(id)
	if err != nil || failed == nil || failed.State != core.SessionStateError || failed.LastError == nil || !record.Target.SameResource(failed.Target) {
		t.Fatalf("want Error at original placement: %+v, %v", failed, err)
	}
	trace := "mj --instance=directory-obstruction trace --session " + id
	if !strings.Contains(*failed.LastError, trace) || strings.Contains(*failed.LastError, "private-checkout") || *failed.LastError != workerstaging.WorkspaceMissingDetail(id) {
		t.Fatalf("want safe trace guidance: %q", *failed.LastError)
	}
	// The text handler quotes the diagnostic and escapes Windows backslashes.
	detail := strings.ReplaceAll(diagnostic, `\`, `\\`)
	if logs.count("WARN", "") != 1 || logs.count("WARN", "session_id="+id+" ") != 1 || logs.count("WARN", detail) != 1 {
		logs.mu.Lock()
		defer logs.mu.Unlock()
		t.Fatalf("want one session warning with the obstruction diagnostic: %s", logs.text.String())
	}
}

func TestWindowsRecoveryLocalizedStartupDiskFull(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	const host = "windows-localized-full"
	owned, probe := windowsExitFixture(t, host)
	paths := owned.plan.Storage
	stopped := time.Now().UTC().Add(-time.Minute)
	probe.exit = fmt.Sprintf(`{"launch_id":"current-launch","at":"%s","reason":"Espace disque insuffisant","harness_startup_failure":{"message":"Espace disque insuffisant","no_space":true}}`, stopped.Format(time.RFC3339))
	owned.expect(false, WorkerRecoveryOutcomeKindStorageFull)

	home := `C:\Users\test`
	sample := core.HostStorageSample{Host: host, Connection: paths.Connection, Home: &home, Filesystems: []core.FilesystemSpace{
		{Mount: `C:\`, Paths: []string{home, paths.WorkerRoot}, AvailableBytes: 40 << 30, TotalBytes: 100 << 30},
		{Mount: `D:\`, Paths: []string{`D:\work`}, TotalBytes: 100 << 30},
	}}
	now := uint64(time.Now().Unix())
	targets.RecordSamples([]core.HostStorageSample{sample}, now)
	owned.expect(false, WorkerRecoveryOutcomeKindStorageFull)
	if probe.restarted {
		t.Fatal("restarted while the workspace drive was full")
	}

	// Reading the same exit again must respect the newer measurement.
	reads := probe.reads
	sample.Filesystems = append([]core.FilesystemSpace(nil), sample.Filesystems...)
	sample.Filesystems[1].AvailableBytes = 40 << 30
	targets.RecordSamples([]core.HostStorageSample{sample}, now+1)
	owned.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	if probe.reads <= reads || !probe.restarted {
		t.Fatalf("expected exit reread and restart: %+v", probe)
	}
}

type storageFlapRecoveryExecutor struct {
	observedRecoveryExecutor
	host    string
	paths   []string
	marked  bool
	clearAt int
}

func (e *storageFlapRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "inspect worker launch state" {
		return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
	}
	if command.Purpose == "probe Mjolnir worker daemon liveness" && e.probes == e.clearAt {
		targets.RecordSamples([]core.HostStorageSample{{Host: e.host}}, uint64(time.Now().Unix())+86400)
	}
	output, err := e.observedRecoveryExecutor.Execute(command)
	if command.Purpose == "" && strings.Contains(strings.Join(command.Args, " "), "windows-probe") && !e.marked {
		e.marked = true
		targets.ObserveNoSpaceOn(e.host, "", e.paths, "No space left on device", uint64(time.Now().Unix()))
	}
	return output, err
}
func TestWindowsRecoveryExitEvidenceMarksFull(t *testing.T) {
	const marker = "MJ_TEST_STORAGE_SKIP_RETRY"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("session: %v", err)
	}
	host := "windows-storage-flap"
	target := core.TargetLocatorSshBare{Host: host, Workspace: "workspace/" + id}
	record.Target = target
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: host, Os: core.SshHostOsWindows}}
	paths := core.SessionStoragePathsOf(target, id, "", nil)
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, Storage: paths, WindowsProbeLocator: locator, WindowsProbeRoot: "worker", Restart: recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test restart"))}
	gate := core.NewRecoveryGate()
	fixture := &storageFlapRecoveryExecutor{observedRecoveryExecutor: observedRecoveryExecutor{unresponsiveRecoveryExecutor: unresponsiveRecoveryExecutor{gate: gate, id: id, checkPermit: true}, answers: []string{"alive", "dead", "dead", "dead"}}, host: host, paths: paths.All(), clearAt: 2}
	outcome, err := recoverWorkerForSession(context.Background(), gate, plan, false, &id, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindStorageFull || fixture.probes != 2 || fixture.publications != 0 || fixture.staged || fixture.restarted {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
}

// The preflight hint may clear before admission; only the admitted decision
// may authorize the one preparation outside the permit.
func TestWindowsRecoveryFullHintClearsBeforeAdmittedDecision(t *testing.T) {
	const marker = "MJ_TEST_STORAGE_HINT_CLEARS"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("session: %v", err)
	}
	host := "windows-hint-clears"
	target := core.TargetLocatorSshBare{Host: host, Workspace: "workspace/" + id}
	record.Target = target
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: host, Os: core.SshHostOsWindows}}
	paths := core.SessionStoragePathsOf(target, id, "", nil)
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, Storage: paths, WindowsProbeLocator: locator, WindowsProbeRoot: "worker", Restart: recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test restart"))}
	targets.ObserveNoSpaceOn(host, "", paths.All(), "No space left on device", uint64(time.Now().Unix()))
	gate := core.NewRecoveryGate()
	fixture := &storageFlapRecoveryExecutor{observedRecoveryExecutor: observedRecoveryExecutor{unresponsiveRecoveryExecutor: unresponsiveRecoveryExecutor{gate: gate, id: id, checkPermit: true}, answers: []string{"dead", "dead", "dead"}}, host: host, paths: paths.All(), marked: true, clearAt: 1}
	owned := configureOwnedRecoveryFixture(t, plan)
	owned.gate = gate
	owned.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	}
	outcome, err := owned.run(false)
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead || fixture.publications != 1 || !fixture.restarted {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
}

func pinTestWindowsRecoverySource(t *testing.T, source string) {
	t.Helper()
	snapshot := workerstaging.WorkerBinarySourceSnapshotCapture(t.TempDir(), func(arch string, requirement workerstaging.WorkerBinaryRequirement) (workerstaging.WorkerBinaryAvailability, error) {
		if arch == "x86_64" && requirement == workerstaging.WorkerBinaryRequirementWindows {
			return workerstaging.WorkerBinaryAvailabilityLocal{Path: source}, nil
		}
		return nil, errors.New("not used")
	})
	if !workerstaging.PinnedWorkerBinarySources.Set(snapshot) {
		t.Fatal("worker source already pinned")
	}
}

func TestWindowsRecoveryUnavailablePinGuidance(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_RECOVERY_UNAVAILABLE_PIN"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	// Override the isolated test's fake worker so preparation still has no build.
	t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing.exe"))
	const diagnostic = "private worker source diagnostic"
	key := workerstaging.WorkerBinarySourceKey{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}
	if !workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{
		Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{key: {Error: diagnostic}},
	}) {
		t.Fatal("worker source already pinned")
	}

	for _, test := range []struct {
		name, first, second string
		allowRestart, full  bool
	}{
		{"unknown", "control-failed", "control-failed", true, false},
		{"restart-due", "dead", "dead", true, false},
		{"restart-deferred", "dead", "dead", false, false},
		{"alive-then-dead", "alive", "dead", true, false},
		{"full-due", "dead", "dead", true, true},
		{"full-deferred", "dead", "dead", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := "windows-" + test.name
			target := core.TargetLocatorSshBare{Host: host, Workspace: "workspace/test"}
			paths := core.SessionStoragePathsOf(target, "", "", nil)
			if test.full {
				targets.ObserveNoSpaceOn(host, "", paths.All(), "No space left on device", uint64(time.Now().Unix()))
			}
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: host, Os: core.SshHostOsWindows}}
			plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, Storage: paths, WindowsProbeLocator: locator, WindowsProbeRoot: "worker"}
			fixture := &storageFlapRecoveryExecutor{observedRecoveryExecutor: observedRecoveryExecutor{answers: []string{test.first, test.second}}, marked: true, clearAt: -1}
			outcome, err := recoverWithPark(context.Background(), core.NewRecoveryGate(), plan, false, test.allowRestart, nil, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
				fixture.CancellableProcessExecutor = executor
				return fixture
			}, nil, nil)
			if fixture.probes != 2 || fixture.staged || fixture.restarted {
				t.Errorf("unexpected recovery: %+v", fixture)
			}
			if test.full {
				if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindStorageFull {
					t.Errorf("outcome=%+v err=%v", outcome, err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected recovery failure")
			}
			if _, ok := core.RefusalOf(err); !ok {
				t.Errorf("missing refusal: %v", err)
			}
			unknown := test.second == "control-failed"
			if errors.Is(err, workerstaging.ErrWindowsWorkerLivenessUnknown) != unknown ||
				!errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) || !strings.Contains(err.Error(), diagnostic) {
				t.Errorf("expected unknown=%t, preparation signal and private cause: %v", unknown, err)
			}

			var actor sessionActor
			wait := restartWaitText(actor.recordRecoveryFailure(err))
			for _, tc := range []struct{ lang, install, restart, retry string }{
				{"en", "Install the matching worker", "restart the Mjolnir daemon", "Mjolnir will try again "},
				{"fr", "Installez le worker correspondant", "redémarrez le démon Mjolnir", "Mjolnir réessaiera "},
			} {
				locale := l10n.For(l10n.Language(tc.lang))
				got := actor.recoveryDetail.In(locale)
				if !unknown && (strings.Contains(got, "liveness is unknown") || strings.Contains(got, "Impossible de savoir")) {
					t.Errorf("known dead worker: %q", got)
				}
				for _, want := range []string{tc.install, tc.restart, tc.retry + wait.In(locale)} {
					if !strings.Contains(got, want) {
						t.Errorf("missing %q in %q", want, got)
					}
				}
				for _, bad := range []string{diagnostic, "missing helper", "control error", "destroy", "détrui", ".."} {
					if strings.Contains(strings.ToLower(got), bad) {
						t.Errorf("unexpected %q in %q", bad, got)
					}
				}
			}
		})
	}
}
