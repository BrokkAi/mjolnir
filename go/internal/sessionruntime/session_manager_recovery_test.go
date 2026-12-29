// Tests of mj-session-runtime/src/session_manager/tests.rs that exercise
// recovery.rs: the worker recovery plans, run against real commands.

package sessionruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Rust's `cfg!(test)` in recover_worker_admitted holds for this package's
// tests: they recover workers that have no session.
func init() {
	allowRecoveryWithoutSession = true
}

// recoverWorker is Rust's cfg(test) `recover_worker`.
func recoverWorker(plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool) (WorkerRecoveryOutcome, error) {
	return RecoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, restartUnresponsive, true, nil, nil, nil)
}

// recoveryShell is the POSIX shell the recovery fixtures run their target
// commands with: the commands stand for what runs on a session's POSIX
// target, and a Windows controller has none of these programs itself.
var recoveryShell = sync.OnceValues(core.POSIXShell)

// recoveryPOSIXPath is value spelled with `/` when it is a path on this
// machine, for the POSIX shell; any other value (a script, a format) is left
// as it is, since its backslashes are escapes.
func recoveryPOSIXPath(value string) string {
	if runtime.GOOS == "windows" && filepath.IsAbs(value) {
		return filepath.ToSlash(value)
	}
	return value
}

// recoverySpec is a command with a purpose, as the Rust tests build them. The
// program is a POSIX one (sh, printf, touch, true, false): on Windows it runs
// under recoveryShell, with paths on this machine spelled with `/`.
func recoverySpec(program string, purpose string, args ...string) core.CommandSpec {
	if runtime.GOOS == "windows" {
		shell, err := recoveryShell()
		if err != nil {
			panic(err)
		}
		posix := make([]string, 0, len(args)+4)
		if program != "sh" {
			posix = append(posix, "-c", `exec "$@"`, "recovery", program)
		}
		for _, arg := range args {
			posix = append(posix, recoveryPOSIXPath(arg))
		}
		program, args = shell, posix
	}
	spec := core.NewCommandSpec(program, args)
	if purpose != "" {
		spec = spec.WithPurpose(purpose)
	}
	return spec
}

func withRecoveryEnv(spec core.CommandSpec, pairs ...string) core.CommandSpec {
	env := map[string]string{}
	for key, value := range spec.Env {
		env[key] = value
	}
	for index := 0; index+1 < len(pairs); index += 2 {
		env[pairs[index]] = recoveryPOSIXPath(pairs[index+1])
	}
	spec.Env = env
	return spec
}

func recoveryRestartPlan(description string, commands ...core.CommandSpec) targets.WorkerControlPlan {
	return targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{Description: description, Commands: commands})
}

func touchSpec(path string, purpose string) core.CommandSpec {
	return recoverySpec("touch", purpose, path)
}

func mustExist(t *testing.T, path string, message string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("%s: %v", message, err)
	}
}

func mustNotExist(t *testing.T, path string, message string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		t.Fatal(message)
	}
}

func expectOutcome(t *testing.T, plan sessiontypes.WorkerRecoveryPlan, restartUnresponsive bool, want WorkerRecoveryOutcome) {
	t.Helper()
	got, err := recoverWorker(plan, restartUnresponsive)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("outcome = %+v, want %+v", got, want)
	}
}

type recoveryPreparationExecutor struct {
	core.CancellableProcessExecutor
	started, release, restarted chan struct{}
}

func (e recoveryPreparationExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "probe slowly staged recovery" {
		close(e.started)
		<-e.release
		if e.CancellationRequested() {
			return core.CommandOutput{}, errors.New("preparation deadline expired")
		}
		return core.CommandOutput{Stdout: []byte("dead")}, nil
	}
	close(e.restarted)
	return core.CommandOutput{}, nil
}

// Hard-won: 9317fe87c: recovery exhausted its 30-second deadline during staging.
func TestRecoveryAllowsPreparationLongerThanThePreviousThirtySecondDeadline(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		started, release, restarted := make(chan struct{}), make(chan struct{}), make(chan struct{})
		plan := sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  smRecoverySourceTarget(),
			LivenessProbe: smControlPlan(recoverySpec("probe", "probe slowly staged recovery")),
			Restart:       recoveryRestartPlan("restart after slow preparation", recoverySpec("restart", "")),
		}
		fixture := newOwnedRecoveryFixture(t, plan)
		fixture.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
			return recoveryPreparationExecutor{executor, started, release, restarted}
		}
		type result struct {
			outcome WorkerRecoveryOutcome
			err     error
		}
		done := make(chan result, 1)
		go func() {
			outcome, err := fixture.run(false)
			done <- result{outcome, err}
		}()
		<-started
		time.Sleep(31 * time.Second)
		synctest.Wait()
		select {
		case got := <-done:
			t.Fatalf("recovery ended during preparation: %+v", got)
		default:
		}
		close(release)
		got := <-done
		if got.err != nil || got.outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead {
			t.Fatalf("recovery = %+v, %v", got.outcome, got.err)
		}
		select {
		case <-restarted:
		default:
			t.Fatal("the worker was not restarted")
		}
	})
}

func TestOnlyDeadWorkerConnectionFailuresRequestARestart(t *testing.T) {
	// The wording is deliberately unlike anything a matcher could have
	// been written against: the marker, not the message, decides.
	reworded := fmt.Errorf("connect to the session worker for checkpoint: %w",
		NewRelayTransportDead("the session proxy vanished mid-conversation"))
	if !WorkerConnectNeedsRestart(reworded) {
		t.Fatalf("%v does not request a restart", reworded)
	}
	if WorkerConnectAllowsLiveRestart(reworded) {
		t.Fatal("a transport that never failed its handshake allows a live restart")
	}

	// Text alone proves nothing now, not even the exact text the producing
	// sites still use: an unmarked failure must never restart a worker.
	for _, detail := range []string{
		"relay proxy disconnected during hello",
		"Connection refused (os error 111)",
		"relay negotiated unsupported protocol 9",
		"controller projection is corrupt",
	} {
		if WorkerConnectNeedsRestart(errors.New(detail)) {
			t.Fatalf("%q requests a restart", detail)
		}
	}
}

func TestRecoveryRestartsALiveWorkerOnlyAfterAFailedHandshake(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	directory := t.TempDir()
	restarted := filepath.Join(directory, "restarted")
	recovery := func(liveness string) sessiontypes.WorkerRecoveryPlan {
		return sessiontypes.WorkerRecoveryPlan{
			SourceTarget: smRecoverySourceTarget(),
			Workspace: &sessiontypes.WorkerWorkspace{
				Target:    core.ManagedWorktreeTargetLocal{},
				Directory: directory,
			},
			LivenessProbe: smControlPlan(recoverySpec("printf", "probe test worker liveness", liveness+"\n")),
			Restart:       recoveryRestartPlan("restart test worker", touchSpec(restarted, "restart test worker")),
		}
	}

	fixture := newOwnedRecoveryFixture(t, recovery("alive"))
	fixture.expect(false, WorkerRecoveryOutcomeKindAlive)
	mustNotExist(t, restarted, "a live worker must not be restarted")

	fixture.plan.LivenessProbe = recovery("starting").LivenessProbe
	fixture.expect(true, WorkerRecoveryOutcomeKindStarting)
	mustNotExist(t, restarted, "a worker recovering its journal must not be restarted")

	fixture.plan.LivenessProbe = recovery("alive").LivenessProbe
	fixture.expect(true, WorkerRecoveryOutcomeKindRestartedUnresponsive)
	mustExist(t, restarted, "a worker that cannot serve a fresh handshake is restarted")
	if err := os.Remove(restarted); err != nil {
		t.Fatal(err)
	}

	fixture.plan.LivenessProbe = recovery("dead").LivenessProbe
	fixture.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	mustExist(t, restarted, "a confirmed dead worker is restarted")
}

func TestRecoveryReportsAMissingBareWorkspaceWithoutRestarting(t *testing.T) {
	directory := t.TempDir()
	missing := filepath.Join(directory, "removed-worktree")
	restarted := filepath.Join(directory, "worker-restarted")
	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget: smRecoverySourceTarget(),
		Workspace: &sessiontypes.WorkerWorkspace{
			Target:    core.ManagedWorktreeTargetLocal{},
			Directory: missing,
		},
		LivenessProbe: smControlPlan(recoverySpec("printf", "probe test worker liveness", "dead\n")),
		Restart:       recoveryRestartPlan("must not restart missing workspace worker", touchSpec(restarted, "restart test worker")),
	}

	expectOutcome(t, plan, false, WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindWorkspaceMissing, WorkspaceMissing: missing})
	mustNotExist(t, restarted, "a missing workspace must not be restarted")
}

func TestWindowsRecoveryLeavesWorkspaceCheckToWorker(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows.example", Os: core.SshHostOsWindows}}
	plan := sessiontypes.WorkerRecoveryPlan{
		WindowsProbeLocator: locator,
		Workspace:           &sessiontypes.WorkerWorkspace{Target: core.ManagedWorktreeTargetSsh{Destination: "windows.example"}, Directory: `C:\project`},
	}
	// The executor cannot reach this synthetic host; a command is a failure.
	missing, err := workspaceMissing(core.ProcessExecutor{}, &plan, "")
	if err != nil || missing != nil {
		t.Fatalf("Windows workspace precheck: %v, %v", missing, err)
	}
}

// precision-3260: the worker stopped with "No space left on device", and
// every recovery attempt uploaded a replacement into the same full disk.
// Recovery now reads the dead worker's exit record, tells the storage owner,
// and restarts nothing until a later measurement finds room.
//
// Hard-won: 540c9202: Full-disk recovery must not upload another worker onto the same full filesystem.
// Hard-won: e579584b9: a harness that failed to open on a full disk went to Error once space returned.
// Hard-won: #1620: a room-for-the-worker-root sample restarted a worker whose workspace mount was still full.
func TestRecoveryWaitsOnAFullDiskAndRestartsOnceSpaceIsMeasured(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	// The storage board is per process; this host name is this test's own.
	host := "full-disk-recovery-host"
	directory := t.TempDir()
	restarted := filepath.Join(directory, "worker-restarted")
	stoppedAt := time.Now().UTC().Add(-60 * time.Second)
	// The marker says the harness never opened; the full disk is why, so
	// space returning must restart it rather than end in Error.
	exitRecord := fmt.Sprintf(
		`{"launch_id":"full-disk-launch","reason":"relay coordinator failed: append journal: No space left on device (os error 28)","refusal":null,"at":"%s","version":"test","recent_log":["failed diagnostic\n"],"harness_startup_failure":{"message":"ACP runtime failed: No space left on device (os error 28)"}}    `,
		stoppedAt.Format("2006-01-02T15:04:05Z"))
	source := core.TargetLocatorSshBare{
		Host: host,
		// The workspace is on a mount of its own, apart from the worker
		// root, and the exit record does not say which one was full.
		Workspace: "/home/jonathan/Projects/" + core.LeasedRelaySession,
	}
	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  source,
		Storage:       core.SessionStoragePathsOf(source, core.LeasedRelaySession, "", nil),
		ExitRecord:    &targets.WorkerExitRecordRead{Command: ptrTo(recoverySpec("printf", "read test worker exit record", "%s", exitRecord))},
		LivenessProbe: smControlPlan(recoverySpec("printf", "probe test worker liveness", "dead\n")),
		Restart:       recoveryRestartPlan("restart test worker", touchSpec(restarted, "restart test worker")),
	}

	fixture := newOwnedRecoveryFixture(t, plan)
	fixture.initial = worker.LaunchRecord{Revision: 1, OperationID: "full-disk-launch", State: worker.LaunchAccepted}
	outcome, err := fixture.run(false)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Kind != WorkerRecoveryOutcomeKindStorageFull {
		t.Fatalf("expected a full-disk wait, got %+v", outcome)
	}
	if outcome.Host != host {
		t.Fatalf("host = %q", outcome.Host)
	}
	if outcome.Problem != "disk full: "+host+" ran out of disk space: a write failed for lack of space" {
		t.Fatal(outcome.Problem)
	}
	mustNotExist(t, restarted, "a worker on a full disk was restarted")

	// Still full by measurement: still no restart.
	now := uint64(time.Now().Unix())
	targets.RecordSamples([]core.HostStorageSample{targets.TestStorageSample(host, 0, 40<<30)}, now)
	outcome, err = fixture.run(false)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Kind != WorkerRecoveryOutcomeKindStorageFull {
		t.Fatalf("outcome = %+v", outcome)
	}
	mustNotExist(t, restarted, "a worker on a full disk was restarted")

	// The worker root has room, but the workspace's mount is still full: a
	// restart would fail the same way.
	targets.RecordSamples([]core.HostStorageSample{targets.TestStorageSample(host, 40<<30, 0)}, now)
	outcome, err = fixture.run(false)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Kind != WorkerRecoveryOutcomeKindStorageFull {
		t.Fatalf("expected a wait on the workspace's mount, got %+v", outcome)
	}
	if !strings.Contains(outcome.Problem, "/home/jonathan/Projects") {
		t.Fatal(outcome.Problem)
	}
	mustNotExist(t, restarted, "a worker on a full mount was restarted")

	// Space was freed. The old exit record predates this measurement, so it
	// no longer holds recovery back.
	targets.RecordSamples([]core.HostStorageSample{targets.TestStorageSample(host, 40<<30, 40<<30)}, now+1)
	fixture.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	mustExist(t, restarted, "recovery did not resume once space was free")

}

func ptrTo[T any](value T) *T { return &value }

func TestRecoveryReplacesOnlyAStaleWorkerBinaryBeforeRestart(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	directory := t.TempDir()
	source := filepath.Join(directory, "current-worker")
	refreshed := filepath.Join(directory, "worker-refreshed")
	restarted := filepath.Join(directory, "worker-restarted")
	contents := "current worker binary" + core.WorkerBuildStamp()
	if err := os.WriteFile(source, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(contents))
	currentDigest := core.LowerHex(digest[:])
	recovery := func(installedDigest string, requireRefresh bool) sessiontypes.WorkerRecoveryPlan {
		var restart core.CommandSpec
		if requireRefresh {
			restart = recoverySpec("sh", "restart test worker", "-c", `test -f "$MJ_TEST_REFRESHED" && touch -- "$MJ_TEST_RESTARTED"`)
		} else {
			restart = touchSpec(restarted, "restart test worker")
		}
		restart = withRecoveryEnv(restart, "MJ_TEST_REFRESHED", refreshed, "MJ_TEST_RESTARTED", restarted)
		return sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  smRecoverySourceTarget(),
			LivenessProbe: smControlPlan(recoverySpec("printf", "probe test worker liveness", "dead\n")),
			BinaryRefresh: sessiontypes.WorkerBinaryRefreshPrepared{Plan: sessiontypes.WorkerBinaryRefreshPlan{
				Source:          source,
				InstalledDigest: recoverySpec("printf", "identify test worker binary", installedDigest+"  /worker/hel\n"),
				Replace: core.CommandPlan{
					Description: "refresh test worker",
					Commands:    []core.CommandSpec{touchSpec(refreshed, "refresh test worker")},
				},
			}},
			Restart: recoveryRestartPlan("restart test worker", restart),
		}
	}

	fixture := newOwnedRecoveryFixture(t, recovery(currentDigest, false))
	fixture.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	mustNotExist(t, refreshed, "a current binary must not be copied")
	mustExist(t, restarted, "the worker was not restarted")

	if err := os.Remove(restarted); err != nil {
		t.Fatal(err)
	}
	replacement := recovery(strings.Repeat("0", 64), true)
	fixture.plan.BinaryRefresh = replacement.BinaryRefresh
	fixture.plan.Restart = replacement.Restart
	fixture.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	mustExist(t, refreshed, "a stale binary must be refreshed")
	mustExist(t, restarted, "refresh must finish before restart")
}

func TestRecoveryPublishesExactLaunchSettingsBeforeRestart(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	restarted := filepath.Join(t.TempDir(), "worker-restarted")
	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		LivenessProbe: smControlPlan(recoverySpec("printf", "probe test worker liveness", "dead\n")),
		Restart:       recoveryRestartPlan("restart test worker", touchSpec(restarted, "restart test worker")),
	}
	fixture := newOwnedRecoveryFixture(t, plan)
	fixture.settings = []byte(`{"exact":"new settings"}`)
	fixture.plan.LaunchRefresh.Settings = fixture.settings
	fixture.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	mustExist(t, restarted, "the worker was not started after publication")
}

func recoveryPodmanTarget(t *testing.T, state string) *core.TargetRecoveryPlan {
	t.Helper()
	const session = "session-1"
	name, err := core.ResourceName(session)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := targets.TargetRecoveryPlan(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: name}, session)
	if err != nil {
		t.Fatal(err)
	}
	listing := "[]"
	if state != "" {
		listing = fmt.Sprintf(`[{"ID":"%064x","Names":[%q],"Labels":{"dev.mj.managed":"true","dev.mj.session":%q},"State":%q}]`, 1, name, session, state)
	}
	plan.Exists = recoverySpec("sh", "check test target", "-c", "echo '"+listing+"'")
	return plan
}

type stoppedPodmanExecutor struct {
	core.CancellableProcessExecutor
	target  *core.TargetRecoveryPlan
	started string
}

func (e stoppedPodmanExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	switch cmd.Purpose {
	case "start stopped Mjolnir session container":
		return core.CommandOutput{}, os.WriteFile(e.started, nil, 0600)
	case "inspect Mjolnir session container":
		if _, err := os.Stat(e.started); err != nil {
			return core.CommandOutput{}, err
		}
		return core.CommandOutput{Stdout: fmt.Appendf(nil, `[{"Id":"%064x","Name":%q,"Config":{"Labels":{"dev.mj.managed":"true","dev.mj.session":%q}},"State":{"Status":"running"}}]`, 1, e.target.Endpoint.ContainerID, e.target.SessionID)}, nil
	case "probe running Mjolnir session container":
		return core.CommandOutput{}, nil
	default:
		return e.CancellableProcessExecutor.Execute(cmd)
	}
}

func TestRecoveryStartsAStoppedTargetBeforeProbingItsWorker(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	directory := t.TempDir()
	targetStarted := filepath.Join(directory, "target-started")
	workerRestarted := filepath.Join(directory, "worker-restarted")
	liveness := withRecoveryEnv(
		recoverySpec("sh", "probe test worker after target start", "-c", `test -f "$MJ_TEST_TARGET_STARTED" && printf 'dead\n'`),
		"MJ_TEST_TARGET_STARTED", targetStarted)

	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		Target:        recoveryPodmanTarget(t, "exited"),
		LivenessProbe: smControlPlan(liveness),
		Restart:       recoveryRestartPlan("restart test worker", touchSpec(workerRestarted, "restart test worker")),
	}
	fixture := newOwnedRecoveryFixture(t, plan)
	fixture.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		return stoppedPodmanExecutor{executor, plan.Target, targetStarted}
	}
	fixture.offer = func(context.Context, string, core.TargetLocator, core.CommandExecutor) func(context.Context) bool {
		t.Error("offered to park a worker after starting its container")
		return nil
	}
	fixture.expect(false, WorkerRecoveryOutcomeKindRestartedDead)
	mustExist(t, targetStarted, "the target was not started")
	mustExist(t, workerRestarted, "the worker was not restarted")
}

func TestRecoveryReportsAMissingTargetWithoutRunningWorkerCommands(t *testing.T) {
	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		Target:        recoveryPodmanTarget(t, ""),
		LivenessProbe: smControlPlan(recoverySpec("false", "")),
		Restart:       recoveryRestartPlan("must not restart", recoverySpec("false", "")),
	}
	expectOutcome(t, plan, true, WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindTargetMissing, TargetMissing: "the managed Podman session container no longer exists"})

	// What an interrupted removal left is neither started nor removed.
	plan.Target = recoveryPodmanTarget(t, "removing")
	expectOutcome(t, plan, true, WorkerRecoveryOutcome{Kind: WorkerRecoveryOutcomeKindTargetMissing,
		TargetMissing: targets.ErrContainerRemovalInterrupted.Error()})
}

type blockedWindowsRecoveryUpload struct {
	core.CancellableProcessExecutor
	started, release chan struct{}
}

func (e blockedWindowsRecoveryUpload) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	case "detect target platform":
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case "verify shared Mjolnir worker":
		return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected command %s", command.Purpose)
	}
}

func (e blockedWindowsRecoveryUpload) ExecuteWithStdinWithoutDeadline(_ *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	close(e.started)
	<-e.release
	return core.CommandOutput{}, errors.New("test upload stopped")
}

func TestWindowsRecoveryUploadDoesNotHoldAdmission(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)

	session := core.LeasedRelaySession
	target := core.TargetLocatorSshBare{Host: "windows", Workspace: "D:/work/" + session}
	ssh := &core.SshTarget{Destination: target.Host, Os: core.SshHostOsWindows}
	owned := newOwnedRecoveryFixture(t, sessiontypes.WorkerRecoveryPlan{
		SourceTarget:        target,
		WindowsProbeLocator: &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh, Workspace: target.Workspace},
		WindowsProbeRoot:    core.WindowsWorkerDataRoot(),
	})
	gate := core.NewRecoveryGate()
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	result := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, err := recoverWorkerForSession(ctx, gate, owned.plan, false, &session, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
			return blockedWindowsRecoveryUpload{executor, started, release}
		})
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("preparation stopped before upload: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not start")
	}
	attempt, refusal := gate.TryStart(session, core.BackgroundWorkRelayRecovery)
	if refusal != nil {
		unblock()
		t.Fatalf("upload held recovery admission: %+v", refusal)
	}
	attempt.Release()
	cancel()
	unblock()
	if err := <-result; err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("upload result: %v", err)
	}
}

func TestWindowsRecoveryFullStorageSkipsPublication(t *testing.T) {
	const host = "windows-full-recovery-host"
	target := core.TargetLocatorSshBare{Host: host, Workspace: `workspace\test`}
	paths := core.SessionStoragePathsOf(target, "", "", nil)
	targets.ObserveNoSpaceOn(host, "", paths.All(), "No space left on device", uint64(time.Now().Unix()))
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: host, Os: core.SshHostOsWindows}}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, Storage: paths, WindowsProbeLocator: locator, WindowsProbeRoot: `worker`}
	var probes atomic.Int32
	outcome, err := recoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, false, nil, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		return liveWindowsRecoveryExecutor{executor, "dead", &probes}
	})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindStorageFull || probes.Load() != 2 {
		t.Fatalf("outcome=%+v probes=%d err=%v", outcome, probes.Load(), err)
	}
}

type deadThenAliveFullExecutor struct {
	core.CancellableProcessExecutor
	calls        int
	preparations int
	publications int
}

func (e *deadThenAliveFullExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose != "probe Mjolnir worker daemon liveness" {
		if command.Purpose == "detect target platform" {
			e.preparations++
		} else {
			e.publications++
		}
		return core.CommandOutput{}, fmt.Errorf("unexpected preparation or publication: %s", command.Purpose)
	}
	e.calls++
	if e.calls == 1 {
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	}
	return core.CommandOutput{Stdout: []byte("alive\n")}, nil
}
func TestWindowsRecoveryDeadPreflightAliveOnFullStorage(t *testing.T) {
	const host = "preflight-dead-full-host"
	target := core.TargetLocatorSshBare{Host: host, Workspace: "workspace/test"}
	paths := core.SessionStoragePathsOf(target, "", "", nil)
	targets.ObserveNoSpaceOn(host, "", paths.All(), "No space left on device", uint64(time.Now().Unix()))
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: host, Os: core.SshHostOsWindows}}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: *locator, SessionID: "cold-store"}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, Storage: paths, WindowsProbeLocator: locator, WindowsProbeRoot: "worker", BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}}
	fixture := &deadThenAliveFullExecutor{}
	outcome, err := recoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, false, nil, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindAlive || fixture.calls != 2 || fixture.preparations != 0 || fixture.publications != 0 {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
}

type unknownFullStorageExecutor struct {
	core.CancellableProcessExecutor
	answer string
	probes int
}

func (e *unknownFullStorageExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		e.probes++
		if e.probes == 1 || e.answer == "unknown" {
			return core.CommandOutput{Status: 1}, nil
		}
		return core.CommandOutput{Stdout: []byte(e.answer + "\n")}, nil
	case "detect target platform":
		return core.CommandOutput{}, errors.New("SSH unavailable")
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected publication or command %q", command.Purpose)
	}
}

func TestWindowsRecoveryUnknownLivenessOnFullStorage(t *testing.T) {
	for _, answer := range []string{"alive", "unknown", "dead"} {
		t.Run(answer, func(t *testing.T) {
			host := "unknown-full-" + answer
			target := core.TargetLocatorSshBare{Host: host, Workspace: "workspace/test"}
			paths := core.SessionStoragePathsOf(target, "", "", nil)
			targets.ObserveNoSpaceOn(host, "", paths.All(), "No space left on device", uint64(time.Now().Unix()))
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: host, Os: core.SshHostOsWindows}}
			plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, Storage: paths, WindowsProbeLocator: locator, WindowsProbeRoot: "worker"}
			fixture := &unknownFullStorageExecutor{answer: answer}
			outcome, err := recoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, false, nil, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
				fixture.CancellableProcessExecutor = executor
				return fixture
			})
			wantProbes := 2
			if fixture.probes != wantProbes {
				t.Fatalf("probes=%d err=%v", fixture.probes, err)
			}
			switch answer {
			case "alive":
				if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindAlive {
					t.Fatalf("outcome=%+v err=%v", outcome, err)
				}
			case "unknown":
				if err == nil || outcome.Kind == WorkerRecoveryOutcomeKindStorageFull {
					t.Fatalf("outcome=%+v err=%v", outcome, err)
				}
				checkWindowsRecoveryGuidance(t, err)
			case "dead":
				if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindStorageFull {
					t.Fatalf("outcome=%+v err=%v", outcome, err)
				}
			}
		})
	}
}

type missingWindowsEvidenceExecutor struct {
	core.ProcessExecutor
	restarted bool
}

func (e *missingWindowsEvidenceExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "read worker launch state" {
		return core.CommandOutput{Status: 2, Stderr: []byte("unrecognized subcommand")}, nil
	}
	switch command.Purpose {
	case "inspect worker launch state":
		return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	case "detect target platform":
		return core.CommandOutput{}, errors.New("host store evidence unavailable")
	case "restart test worker":
		e.restarted = true
		return core.CommandOutput{}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected command %q", command.Purpose)
	}
}
func TestWindowsRecoveryReportsUnavailableExitEvidence(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: smRecoverySourceTarget(), WindowsProbeLocator: locator, WindowsProbeRoot: `worker`, Restart: recoveryRestartPlan("restart", core.NewCommandSpec("test", nil).WithPurpose("restart test worker"))}
	executor := &missingWindowsEvidenceExecutor{}
	outcome, err := RecoverWorkerControlled(context.Background(), plan, false, nil, executor)
	if !strings.Contains(err.Error(), "host store evidence unavailable") || executor.restarted {
		t.Fatalf("outcome=%+v restarted=%v err=%v", outcome, executor.restarted, err)
	}
}

type missingWindowsRecoverySource struct {
	core.CancellableProcessExecutor
	probes int
}

func (e *missingWindowsRecoverySource) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		e.probes++
		return core.CommandOutput{Status: 1}, nil
	}
	// The admitted probe needs the binary the preliminary probe failed to stage.
	if e.probes == 2 {
		return core.CommandOutput{}, workerstaging.ErrWindowsWorkerNeedsPreparation
	}
	return core.CommandOutput{}, errors.New("worker source unavailable")
}

func TestWindowsRecoveryMissingSourceReportsActions(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	plan := sessiontypes.WorkerRecoveryPlan{WindowsProbeLocator: locator, WindowsProbeRoot: `worker`}
	var fixture missingWindowsRecoverySource
	_, err := recoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, false, nil, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return &fixture
	})
	if err == nil || !strings.HasPrefix(err.Error(), "prepare Windows recovery worker:") || !strings.Contains(err.Error(), "worker source unavailable") {
		t.Fatalf("guidance: %v", err)
	}
	checkWindowsRecoveryGuidance(t, err)
}

func checkWindowsRecoveryGuidance(t *testing.T, err error) {
	t.Helper()
	var actor sessionActor
	wait := actor.recordRecoveryFailure(fmt.Errorf("private diagnostic: %w", err))
	want := "Windows worker liveness is unknown. If the worker executable is missing, restart the daemon or destroy the session. Mjolnir will try again " + restartWaitText(wait).English() + " after the last attempt."
	if got := actor.recoveryDetail.English(); got != want {
		t.Fatalf("detail %q for %v", got, err)
	}
	if got := actor.recoveryDetail.In(l10n.For("fr")); !strings.Contains(got, "redémarrez le démon") || !strings.Contains(got, "Mjolnir réessaiera") {
		t.Errorf("missing French guidance or retry timing: %q", got)
	}
}

func TestRecoveryFailureKeepsDiagnosticsPrivate(t *testing.T) {
	checkWindowsRecoveryGuidance(t, core.RefusalPrecondition("private config path").Wrap(workerstaging.ErrWindowsWorkerLivenessUnknown))
	var actor sessionActor
	wait := actor.recordRecoveryFailure(core.RefusalPrecondition("Windows worker liveness is unknown. Private details"))
	want := "The relay worker is unreachable (automatic relay worker recovery failed). Mjolnir will try again " + restartWaitText(wait).English() + " after the last attempt."
	if got := actor.recoveryDetail.English(); got != want {
		t.Fatalf("detail %q", got)
	}
}

type liveWindowsRecoveryExecutor struct {
	core.CancellableProcessExecutor
	answer string
	probes *atomic.Int32
}

func (e liveWindowsRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose != "probe Mjolnir worker daemon liveness" {
		return core.CommandOutput{}, fmt.Errorf("unexpected publication or command %q", command.Purpose)
	}
	e.probes.Add(1)
	return core.CommandOutput{Stdout: []byte(e.answer + "\n")}, nil
}
func TestWindowsRecoveryLiveWorkerDoesNotPublish(t *testing.T) {
	for _, answer := range []string{"alive", "starting"} {
		t.Run(answer, func(t *testing.T) {
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
			plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: smRecoverySourceTarget(), WindowsProbeLocator: locator, WindowsProbeRoot: `worker`}
			var probes atomic.Int32
			result, err := recoverWorkerForSession(context.Background(), core.NewRecoveryGate(), plan, false, nil, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
				return liveWindowsRecoveryExecutor{executor, answer, &probes}
			})
			expected := WorkerRecoveryOutcomeKindAlive
			if answer == "starting" {
				expected = WorkerRecoveryOutcomeKindStarting
			}
			if err != nil || result.Kind != expected || probes.Load() != 2 {
				t.Fatalf("result=%+v probes=%d err=%v", result, probes.Load(), err)
			}
		})
	}
}

type missingWindowsControlExecutor struct {
	core.CancellableProcessExecutor
	published, staged, fallback, restarted *bool
}

func (e missingWindowsControlExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		return core.CommandOutput{Status: 1}, nil
	case "detect target platform":
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case "verify shared Mjolnir worker":
		return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
	case "publish and link Mjolnir worker":
		*e.published = true
		return core.CommandOutput{}, nil
	case "remove completed worker upload", "collect unused worker builds":
		return core.CommandOutput{}, nil
	case "test restart":
		*e.restarted = true
		return core.CommandOutput{}, nil
	case "":
		if !*e.published {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
		args := strings.Join(command.Args, " ")
		if strings.Contains(args, "missing-control") {
			*e.fallback = true
			return core.CommandOutput{Stdout: []byte("missing\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		if strings.Contains(args, "exit") {
			return core.CommandOutput{Stdout: []byte("null"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command %q: %v", command.Purpose, command.Args)
}

func (e missingWindowsControlExecutor) ExecuteWithStdinWithoutDeadline(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	_, err := io.Copy(io.Discard, input)
	*e.staged = err == nil
	return core.CommandOutput{}, err
}

func TestWindowsRecoveryPublishesMissingControlFallback(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	source := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	pinTestWindowsRecoverySource(t, source)

	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: smRecoverySourceTarget(), WindowsProbeLocator: locator, WindowsProbeRoot: `worker`, Restart: recoveryRestartPlan("restart", core.NewCommandSpec("test", nil).WithPurpose("test restart"))}
	var published, staged, fallback, restarted bool
	fixture := newOwnedRecoveryFixture(t, plan)
	fixture.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		return missingWindowsControlExecutor{executor, &published, &staged, &fallback, &restarted}
	}
	outcome, err := fixture.run(false)
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead || !published || !staged || !fallback || !restarted {
		t.Fatalf("outcome=%+v published=%v staged=%v fallback=%v restarted=%v err=%v", outcome, published, staged, fallback, restarted, err)
	}
}

type truncatedRecoveryExecutor struct {
	core.CancellableProcessExecutor
	restarted *bool
}

func (e truncatedRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "test liveness":
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	case "test exit record", "read the Mjolnir worker's exit record":
		return core.CommandOutput{Stdout: []byte(`{"reason":"truncated`)}, nil
	case "test restart":
		*e.restarted = true
		return core.CommandOutput{}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected recovery command %q", command.Purpose)
	}
}

func TestRecoveryRestartsDeadWorkerWithTruncatedExit(t *testing.T) {
	if !ownedRecoveryChild(t) {
		return
	}
	exit := recoverySpec("unused", "test exit record")
	plan := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		LivenessProbe: smControlPlan(recoverySpec("unused", "test liveness")),
		ExitRecord:    &targets.WorkerExitRecordRead{Command: &exit},
		Restart:       recoveryRestartPlan("test restart", recoverySpec("unused", "test restart")),
	}
	restarted := false
	fixture := newOwnedRecoveryFixture(t, plan)
	fixture.wrap = func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		return truncatedRecoveryExecutor{executor, &restarted}
	}
	fixture.gate = core.NewRecoveryGate()
	fixture.offer = func(_ context.Context, id string, _ core.TargetLocator, _ core.CommandExecutor) func(context.Context) bool {
		return func(context.Context) bool {
			held, refusal := fixture.gate.TryEnterForeground(id, "park", core.LifecycleOriginPerson)
			if refusal != nil {
				t.Fatalf("recovery still holds admission: %v", refusal)
			}
			held.Release()
			return false
		}
	}
	offered, err := fixture.run(false)
	if err != nil || offered.Kind != WorkerRecoveryOutcomeKindOfferPark || restarted || offered.park(t.Context()) {
		t.Fatalf("handoff before restart: %+v, restarted=%v err=%v", offered, restarted, err)
	}
	fixture.offer = nil
	outcome, err := fixture.run(false)
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead || !restarted {
		t.Fatalf("outcome=%+v restarted=%v err=%v", outcome, restarted, err)
	}
}
