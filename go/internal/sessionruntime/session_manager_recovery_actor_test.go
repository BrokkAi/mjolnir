// Port of mj-session-runtime/src/session_manager/tests.rs: the tests of an
// actor that recovers its worker (see session_manager_relay_test.go for the
// helpers).

package sessionruntime

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// smRestartableRelaySpec is a relay worker that exists once the restart
// command touched restarted, and otherwise reads one line and exits without
// serving the handshake.
func smRestartableRelaySpec(t *testing.T, relayRoot, restarted string) core.CommandSpec {
	t.Helper()
	spec := worker.StandInRelayCommand(LeasedRelayChildTest).WithPurpose("test restartable relay")
	spec.Env[core.LeasedRelayRoot] = relayRoot
	spec.Env[core.StandInRelayServesWhile] = restarted
	return spec
}

func smRestartPlanCommand(restarted string) core.CommandSpec {
	return core.NewCommandSpec("touch", []string{restarted}).WithPurpose("restart test relay worker")
}

func TestUnresponsiveLiveRelayWorkerIsRestartedAndReconnected(t *testing.T) {
	const child = "MJ_TEST_AUTO_RESTART_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestUnresponsiveLiveRelayWorkerIsRestartedAndReconnected")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "unresponsive live relay worker was never restarted")
	smRegisterWithRecoveryTarget(t)
	relayRoot := smRelayRoot(t)
	restarted := filepath.Join(relayRoot, "worker-restarted")
	target := smMissingWorkspaceTarget(t, "", restarted)
	target.Spec = smRestartableRelaySpec(t, relayRoot, restarted)
	target.WorkerRecovery.Workspace = nil
	target.WorkerRecovery.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{"alive\n"}).WithPurpose("probe test relay worker"))

	commandsTx, commandsRx := async.NewMpsc[ActorCommand](4)
	_ = commandsTx
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	var cancelled atomic.Bool
	foreground, err := updates.SessionGate.EnterForeground(context.Background(), core.LeasedRelaySession, "move",
		core.LifecycleOriginPerson, &cancelled, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	ctx, stop := context.WithCancel(context.Background())
	// The actor drops its connection on the way out, so the wait for the relay
	// proxy starts only once no new one can.
	defer func() { stop(); <-done }()
	go func() {
		defer close(done)
		RunSessionActor(ctx, target, commandsRx, releases, retirementRx, viewTx, updates, recoveryRx)
	}()

	waiting, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		if err := viewRx.Changed(waiting); err != nil {
			t.Fatalf("actor recovery defers to its lifecycle owner without blocking the mailbox: %v", err)
		}
		view := viewRx.BorrowAndUpdate()
		if view.Error != nil && view.Error.Kind == wiretypes.ViewErrorKindUnreachable &&
			strings.Contains(view.Error.Detail(), "before recovery") {
			if got := view.Error.Detail(); got != "The relay worker is unreachable. Waiting for move to finish before recovery." {
				t.Errorf("recovery wait should name only the blocker: %q", got)
			}
			if got := view.Error.In(l10n.For("fr")).Detail(); !strings.Contains(got, "déplacement") || strings.Contains(got, "move") {
				t.Errorf("recovery wait should translate the blocker: %q", got)
			}
			break
		}
	}
	if _, err := os.Stat(restarted); err == nil {
		t.Fatal("no worker restart while foreground owns the session")
	}
	foreground.Release()
	for {
		if err := viewRx.Changed(waiting); err != nil {
			t.Fatalf("relay stayed disconnected: %+v: %v", viewRx.Borrow().Error, err)
		}
		view := viewRx.BorrowAndUpdate()
		if view.Connected {
			if _, err := os.Stat(restarted); err != nil {
				t.Fatal("the restart plan did not run")
			}
			if view.Error != nil {
				t.Fatalf("a connected view carries an error: %+v", view.Error)
			}
			return
		}
	}
}

// The relay actor on a full disk: it shows "disk full" instead of a bare
// "unreachable", does not restart (or upload into) the target while the
// storage owner says full, and resumes as soon as a measurement finds room,
// without waiting out a backoff.
//
// Hard-won: 540c9202: The actor must wait for measured space before resuming worker recovery.
// Hard-won: #2118: The fake SSH must answer shared-connection checks, not execute the hostname.
// Hard-won: #2121: Fake SSH cleanup killed its locally detached worker before it touched the restart marker.
func TestRelayActorWaitsForDiskSpaceThenRecoversItsWorker(t *testing.T) {
	const child = "MJ_TEST_FULL_DISK_RECOVERY_CHILD"
	if !smIsChild(child) {
		t.Parallel()
		smRunInIsolatedChild(t, child, "TestRelayActorWaitsForDiskSpaceThenRecoversItsWorker")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDirectory, Directory: core.ShortTempDir(t)})
	defer core.SetSSHConnectionSharingForTest(nil)
	// The stall watchdog outlasts the sum of this test's budgets (the full-disk
	// view, two reconnects and the recovery), so a missed deadline reports its
	// own diagnostics instead of ending the process without them.
	smFailIfTheActorStallsAfter(t, 2*time.Minute, "full-disk relay actor never recovered")
	const host = "precision-3260"
	sourceTarget := core.TargetLocatorSshBare{Host: host, Workspace: "work/" + core.LeasedRelaySession}
	RegisterLeasedRelaySession()
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("record: %v %v", record, err)
	}
	record.Target = sourceTarget
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	settings.Kind = "ssh-bare"
	settings.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{Host: host}}
	record.TargetRuntime = &settings
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	relayRoot := t.TempDir()
	restarted := filepath.Join(relayRoot, "worker-restarted")
	workerRoot := filepath.Join(relayRoot, "worker")
	smWriteFenceWorker(t, workerRoot, restarted)
	if err := os.WriteFile(filepath.Join(workerRoot, core.WorkerLaunchStateFile), []byte(`{"revision":1,"operation_id":"full-disk-launch","state":"accepted"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Run this synthetic SSH target locally, mapping its worker root into the fixture.
	// A real SSH command leaves the remote worker outside the local process group.
	// The stand-in worker is short-lived, so wait for it before fake SSH exits.
	sshDir := t.TempDir()
	sshTrace := filepath.Join(sshDir, "trace")
	remoteRoot := ".local/share/hel/workers/" + core.LeasedRelaySession
	shellRoot, err := core.POSIXShellPath(workerRoot)
	if err != nil {
		t.Fatal(err)
	}
	shellTrace := core.PosixQuote(filepath.ToSlash(sshTrace))
	sshScript := fmt.Sprintf(`#!/bin/sh
 case " $* " in *" -O check "*) printf 'master check\n' >> %s; exit 0 ;; esac
 for arg do command="$arg"; done
 command=$(printf '%%s' "$command" | sed 's|%s|%s|g; s|</dev/null &|</dev/null|')
 printf 'command: %%s\n' "$command" >> %s
 sh -c "$command"
 status=$?
 printf 'status: %%s\n' "$status" >> %s
 exit "$status"
`, shellTrace, remoteRoot, shellRoot, shellTrace, shellTrace)
	core.InstallFakeCommand(sshDir, "ssh", sshScript)
	t.Setenv("PATH", sshDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	locator, err := targets.BackendLocator(sourceTarget, record, &config)
	if err != nil {
		t.Fatal(err)
	}
	launchRoot, err := core.WorkerRoot(&locator, core.LeasedRelaySession)
	if err != nil {
		t.Fatal(err)
	}
	stoppedAt := time.Now().UTC().Add(-60 * time.Second)
	exitRecord := fmt.Sprintf(`{"launch_id":"full-disk-launch","reason":"relay coordinator failed: No space left on device (os error 28)","at":"%s"}`,
		stoppedAt.Format("2006-01-02T15:04:05Z"))
	target := sessiontypes.RelaySessionTarget{
		SessionID: core.LeasedRelaySession,
		Spec:      smRestartableRelaySpec(t, relayRoot, restarted),
		WorkerRecovery: &sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  sourceTarget,
			Storage:       core.SessionStoragePathsOf(sourceTarget, core.LeasedRelaySession, "", nil),
			LaunchLocator: locator, LaunchRoot: launchRoot,
			LaunchRefresh: &sessiontypes.WorkerLaunchRefreshPlan{Settings: []byte(`{}`)},
			ExitRecord:    &targets.WorkerExitRecordRead{Command: ptrSpec(core.NewCommandSpec("printf", []string{"%s", exitRecord}).WithPurpose("read test worker exit record"))},
			LivenessProbe: smControlPlan(core.NewCommandSpec("printf", []string{"dead\n"}).WithPurpose("probe test relay worker")),
			Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
				Description: "restart test relay worker",
				Commands:    []core.CommandSpec{smRestartPlanCommand(restarted)},
			}),
		},
	}
	attempts := filepath.Join(relayRoot, "connection-attempts")
	target.Spec.Env[core.StandInRelayStarts] = attempts
	actor := smStartActorWithReconnect(t, target, 100*time.Millisecond)
	waiting, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var detail string
	started := time.Now()
	var transitions []string
	for detail == "" {
		if err := actor.view.Changed(waiting); err != nil {
			launch, launchErr := os.ReadFile(filepath.Join(workerRoot, core.WorkerLaunchStateFile))
			trace, traceErr := os.ReadFile(sshTrace)
			attemptLog, attemptErr := os.ReadFile(attempts)
			_, restartErr := os.Stat(restarted)
			var stacks bytes.Buffer
			stackErr := pprof.Lookup("goroutine").WriteTo(&stacks, 2)
			final := actor.view.Borrow()
			t.Fatalf("the session never said its disk was full: %v\nviews: %s\nfinal view: %+v error=%+v\nlaunch: %s (%v)\nexit record: %s\nrestart marker: %v\nattempts: %s (%v)\nSSH trace: %s (%v)\ngoroutines (%v):\n%s", err, strings.Join(transitions, "\n"), final, final.Error, launch, launchErr, exitRecord, restartErr, attemptLog, attemptErr, trace, traceErr, stackErr, stacks.String())
		}
		view := actor.view.BorrowAndUpdate()
		transitions = append(transitions, fmt.Sprintf("%s connected=%t error=%+v", time.Since(started), view.Connected, view.Error))
		if view.Error != nil && view.Error.Kind == wiretypes.ViewErrorKindUnreachable && strings.HasPrefix(view.Error.Detail(), "disk full: ") {
			detail = view.Error.Detail()
		}
	}
	if strings.Contains(detail, "No space left on device") {
		t.Fatalf("raw write error in %q", detail)
	}
	for _, want := range []string{host, "ran out of disk space: a write failed for lack of space"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("detail %q does not mention %q", detail, want)
		}
	}
	// The transport failure behind the wait stays in the daemon log.
	if !strings.HasSuffix(detail, "; the relay worker will not be restarted until space is freed") {
		t.Fatalf("detail %q says more than why recovery waits", detail)
	}
	if runtime.GOOS == "linux" {
		trace, err := os.ReadFile(sshTrace)
		if err != nil || !strings.Contains(string(trace), "master check\n") {
			t.Fatalf("shared SSH was not checked: %s (%v)", trace, err)
		}
	}

	// Reconnects go on, but nothing is restarted on the full disk. The actor
	// evaluates each failed connection synchronously before starting the next,
	// so the third subsequent dial proves two retries have finished.
	beforeRetries := smFileLines(t, attempts)
	smEventually(t, 10*time.Second, "the full disk was observed across two reconnects", func() bool {
		return smFileLines(t, attempts) >= beforeRetries+3
	})
	if _, err := os.Stat(restarted); err == nil {
		t.Fatal("the worker was restarted on a full disk")
	}
	if actor.view.Borrow().Connected {
		t.Fatal("the actor connected to a worker that was not restarted")
	}

	// Space is freed: the storage owner's next measurement wakes the actor.
	targets.RecordSamples([]core.HostStorageSample{targets.TestStorageSample(host, 40<<30, 40<<30)}, uint64(time.Now().Unix()))
	// The recovery has its own budget, which starts now: it is not the time
	// left over from the wait for the full-disk view. It runs the restart plan
	// through the fake SSH, about fifteen commands that each start a shell, and
	// took 16 s on the Windows runner of the 3.5.0 release, where the 20 s that
	// began before the full-disk view ran out a moment before the actor
	// reconnected. The budget is that measurement with room for a slower
	// runner; a recovery that never finishes still fails here.
	recovering, stopRecovering := context.WithTimeout(context.Background(), time.Minute)
	defer stopRecovering()
	for {
		if err := actor.view.Changed(recovering); err != nil {
			trace, _ := os.ReadFile(sshTrace)
			files, _ := os.ReadDir(workerRoot)
			for _, file := range files {
				if strings.HasSuffix(file.Name(), ".log") {
					data, _ := os.ReadFile(filepath.Join(workerRoot, file.Name()))
					t.Logf("%s: %s", file.Name(), data)
				}
			}
			t.Fatalf("relay stayed disconnected: %+v: %v\nSSH trace: %s", actor.view.Borrow().Error, err, trace)
		}
		if view := actor.view.BorrowAndUpdate(); view.Connected {
			if _, err := os.Stat(restarted); err != nil {
				t.Fatal("the restart plan did not run")
			}
			return
		}
	}
}

func ptrSpec(spec core.CommandSpec) *core.CommandSpec { return &spec }

// Hard-won: #1767: reconnect rejected the journal's newer conversation after a context clear.
func TestReconnectFinishesRestartWithJournalIdentityAfterContextChange(t *testing.T) {
	const child = "MJ_RESTART_IDENTITY_RECONNECT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestReconnectFinishesRestartWithJournalIdentityAfterContextChange")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("record: %v %v", record, err)
	}
	record.Target = smRecoverySourceTarget()
	oldNative := "old-native"
	record.NativeSessionID = &oldNative
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "report-acp-ready"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	worker.SeedContextClear(directory, "old-native", "new-native")
	intent := store.WorkerRestartIntent{OperationID: "replacement", Target: smRecoverySourceTarget()}
	if _, err := store.WorkerTestRunBlocking(context.Background(), record.ID, "test intent", core.ProcessExecutor{},
		func(ctx context.Context) (struct{}, error) {
			if err := store.BeginWorkerRestart(ctx, record.ID, &intent); err != nil {
				return struct{}{}, err
			}
			if err := store.AdvanceWorkerRestart(ctx, record.ID, intent.OperationID, store.WorkerRestartPhaseSwapping); err != nil {
				return struct{}{}, err
			}
			return struct{}{}, store.AdvanceWorkerRestart(ctx, record.ID, intent.OperationID, store.WorkerRestartPhaseAwaitingReadiness)
		}); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(directory)
	target.WorkerRecovery = &sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		LivenessProbe: smControlPlan(core.NewCommandSpec("printf", []string{"alive\n"})),
		Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
			Description: "unexpected restart",
			Commands:    []core.CommandSpec{core.NewCommandSpec("false", nil)},
		}),
	}
	channels := SpawnSessionManagerForTest(t, context.Background(), nil, nil)
	channels.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
	session, err := channels.Control.WaitForSession(context.Background(), core.LeasedRelaySession, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		intent, err := store.LoadWorkerRestart(record.ID)
		if err != nil {
			t.Fatal(err)
		}
		if session.CurrentView().Connected && intent == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("view=%+v; intent=%+v", session.CurrentView(), intent)
		}
		time.Sleep(10 * time.Millisecond)
	}
	stored, err := store.LoadSessionRecord(record.ID)
	if err != nil || stored == nil {
		t.Fatalf("record: %v %v", stored, err)
	}
	if stored.NativeSessionID == nil || *stored.NativeSessionID != "new-native" {
		t.Fatalf("native session id = %v, want new-native", stored.NativeSessionID)
	}
	if err := channels.Shutdown.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: post-create credential sync: a refreshed launch plan retired the relay actor.
func TestManagerUpdatesRecoveryPlanWithoutReplacingConnectedActor(t *testing.T) {
	const child = "MJ_TEST_REFRESH_RECOVERY_ACTOR"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestManagerUpdatesRecoveryPlanWithoutReplacingConnectedActor")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "updated recovery plan was not used")
	smRegisterWithRecoveryTarget(t)
	root := t.TempDir()
	// The worker is there until the test removes enabled.
	enabled := filepath.Join(root, "enabled")
	if err := os.WriteFile(enabled, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	probed := filepath.Join(root, "updated-plan-probed")
	target := LeasedRelayTarget(root)
	target.Spec.Env[core.StandInRelayServesWhile] = enabled
	target.WorkerRecovery = smRecoveryPlan()
	manager := SpawnSessionManagerForTest(t, context.Background(), nil, nil)
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
	ctx := context.Background()
	handle, err := manager.Control.WaitForSession(ctx, core.LeasedRelaySession, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	view := handle.View.Clone()
	waiting, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := view.WaitFor(waiting, func(current client.ManagedSessionView) bool { return current.Connected }); err != nil {
		t.Fatal(err)
	}
	plan := *target.WorkerRecovery
	probe := core.NewCommandSpec("sh", []string{"-c", `touch "$PROBED"; printf starting`})
	probe.Env["PROBED"] = probed
	plan.LivenessProbe = smControlPlan(probe)
	plan.LaunchRefresh = &sessiontypes.WorkerLaunchRefreshPlan{Settings: []byte(`{}`)}
	target.WorkerRecovery = &plan
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
	same, err := manager.Control.WaitForSession(ctx, core.LeasedRelaySession, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if handle.Commands != same.Commands {
		t.Fatal("a plan update replaced the actor")
	}
	job, result := smRelayJobPair(false)
	handle.RunOnConnection(ctx, job)
	if err := smMustRecv(t, result, 30*time.Second, "the job was answered"); err != nil {
		t.Fatalf("the actor retained its connection: %v", err)
	}
	if err := os.Remove(enabled); err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	admission, refusal := gate.TryStart(core.LeasedRelaySession, core.BackgroundWorkDelegationDelivery)
	if refusal != nil {
		t.Fatalf("delivery was refused: %v", refusal.Holders)
	}
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	admission.Release()
	smEventually(t, 20*time.Second, "the updated recovery probe did not run", func() bool {
		_, err := os.Stat(probed)
		return err == nil
	})
	if handle.Commands != same.Commands {
		t.Fatal("the actor was replaced")
	}
	if err := manager.Shutdown.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// A fresh actor whose first exchange is still in flight across a handoff must
// not fail the worker: the readiness clock starts only after a successful
// sync.
//
// Rust advances a paused clock by twice the harness startup allowance
// (NATIVE_SESSION_STARTUP_TIMEOUT, 300 s). The worker here is a live process
// the actor is blocked on, which a virtual clock cannot move past, so this
// runs on the real clock for a few seconds: it proves the actor holds the
// session across the connect and its retries, not that it holds it for twice
// the allowance.
//
// Hard-won: 07d2 handoff: a recent unrelated record write armed the readiness timer and a fresh daemon failed a live session
func TestAFreshActorCannotFailAWorkerBeforeItsFirstSync(t *testing.T) {
	const child = "MJ_TEST_UNSYNCED_READINESS_CHILD"
	if !smIsChild(child) {
		t.Parallel()
		smRunInIsolatedChild(t, child, "TestAFreshActorCannotFailAWorkerBeforeItsFirstSync")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("record: %v %v", record, err)
	}
	record.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	// A live worker whose first exchange is still in flight across handoff.
	// No protocol bytes arrive until the actor is retired.
	started := filepath.Join(root, "started")
	target := smTarget("sh")
	target.SessionID = core.LeasedRelaySession
	target.Spec = core.NewCommandSpec("sh", []string{"-c", `touch "$STARTED"; cat >/dev/null`})
	target.Spec.Env["STARTED"] = started
	actor := smStartActor(t, target)
	smEventually(t, 10*time.Second, "the live worker must be waiting on its first sync", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	time.Sleep(3 * time.Second)
	after, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || after == nil {
		t.Fatalf("record: %v %v", after, err)
	}
	if after.State != core.SessionStateRunning {
		t.Fatalf("state = %v, want Running", after.State)
	}
	actor.retirement.SendReplace(true)
	<-actor.done
}
