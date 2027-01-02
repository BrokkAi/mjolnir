//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func checkLiveWorkerUpload(t *testing.T, mode string, data []byte, dir, root string) {
	const id = core.LatchRelaySession
	recovered := strings.HasPrefix(mode, "restart-recovered")
	lost := strings.HasSuffix(mode, "-lost")
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	path := func(name string) string { return filepath.Join(dir, name) }
	read := func(name string) []byte { b, _ := os.ReadFile(path(name)); return b }
	write := func(name, value string) { t.Helper(); must(os.WriteFile(path(name), []byte(value), 0700)) }
	count := func(name string, want int) {
		t.Helper()
		if got := bytes.Count(read(name), []byte("x\n")); got != want {
			t.Errorf("%s count %d want %d", name, got, want)
		}
	}
	write("restart", "")
	write("stand-in", fmt.Sprintf(`#!/bin/sh
set -eu
cd "$MJ_TEST_REMOTE"
[ "${3-}" != --help ] || exit 0
case "$2" in
 stop) echo x >>stopped ;;
 liveness) echo alive ;;
 suspend-preflight) cat >/dev/null; echo '{"accepted_origins":{"project":null},"raw":true}' ;;
 build-id) echo '%s' ;;
 read-launch) if [ -f launch ]; then cat launch;else echo '{}'; fi ;;
 publish-launch)
   cat >settings
   while [ "$1" != --operation-id ]; do shift; done
   echo '{"operation_id":"'"$2"'","state":"pending","build_id":"%s","revision":1,"boot_inputs":"settings"}' >launch
   echo published ;;
 finish-cutover) echo published ;;
 run) echo x >>started ;;
 proxy)
   # The latch relay omits the worker build. The replacement reports the staged build.
   %s | {
     IFS= read -r hello
     printf '%%s\n' "$hello" | sed 's/"relay_version":/"worker_build":"%s","relay_version":/'
     cat
   } ;;
 *) exit 1 ;;
esac
`, core.WorkerBuildID(), core.WorkerBuildID(), controller.LatchRelayProxyCommand(filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")), core.WorkerBuildID()))
	must(os.Remove(path(root + "/hel")))
	must(copyExecutable(path("stand-in"), path(root+"/hel")))
	const parentID = "0123456789abcdef0123456789abcdef"
	child := strings.HasPrefix(mode, "old-worker-child")
	moving := mode == "old-worker-move"
	protocol := core.RelayProtocolVersion
	if strings.HasPrefix(mode, "old-worker") {
		protocol = core.RelaySkipCheckoutHoldersProtocol - 1
	}
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(protocol))
	ctl, channels, handle := controller.CloseCutControllerPlaced(t, ctx, core.SessionStateRunning, false, func(s *core.SessionRecord, config *core.Config) {
		remote := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix.test"}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
		config.Targets["remote"] = remote
		s.TargetTemplateID = "remote"
		s.ProjectDirectory = &dir
		s.NoProjectMemory = true
		s.Target = core.TargetLocatorSshBare{Host: "posix.test", Workspace: ".local/share/hel/workspaces/" + id}
		runtime := core.TargetRuntimeSettingsFromTemplate(remote)
		s.TargetRuntime = &runtime
		if child {
			parent := runtimeTestSession(parentID, s.WorkspaceID, core.SessionStateRunning)
			must(store.SaveSession(&parent))
			relation := runtimeTestSubagent(id, parentID)
			must(store.RegisterSubagentWithStartup(s, &relation, nil, nil, nil, true))
		}
		if moving {
			must(os.WriteFile(filepath.Join(os.Getenv("MJ_DATA_DIR"), "profile", "auth.json"), []byte("{}"), 0600))
			// A managed workspace on the fake host, not a raw checkout, can move to a container.
			s.ProjectDirectory = nil
			must(os.MkdirAll(path(".local/share/hel/workspaces/"+id+"/project"), 0700))
			// The destination's runtime answers the worker's architecture probe.
			core.InstallScriptOnlyFake(dir, "podman", "#!/bin/sh\necho amd64\n")
			// A container destination whose RAM limit is hard, so a reservation
			// charges the host and a competing launch can be refused.
			config.Targets["destination"] = core.TargetTemplateSshPodman{
				SSH:               core.SshConnection{Host: "destination.test"},
				ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: ptrTo(true)},
			}
		}
	})
	controller.WaitUntilTheActorServesAgain(ctx, handle)
	must(ctl.Config.Save())
	channels.Updates.Wake.Close()
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	var state *RuntimeState
	var api testHTTPAPI
	if mode == "restart-web-cancel" {
		other, _ := ctl.State.Sessions.Get(id)
		other.ID = "other"
		ctl.State.Sessions.Insert(other.ID, other)
		ctl.State.EnvironmentOwners.Insert(other.ID, other.ID)
		manager := channels.Control
		upgrades := WorkerUpgradeCoordinatorSpawn(manager, manager.SessionGate)
		state = runtimeStateNewWithControllerLoader(manager, ctl, manager.SessionGate, upgrades.Observer(), controller.ControllerLoad)
		api = startTestHTTPAPI(t, state)
		defer api.Stop(t)
	} else {
		state = moveTestRuntime(t, ctl, channels.Control)
	}
	if strings.HasPrefix(mode, "old-worker") {
		t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
		// The connected worker has settings but no suspend capability file.
		write("old-worker", "")
		write(root+"/launch.json", `{"session_id":"`+id+`","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
		original := read(root + "/hel")
		var capacity *moveCapacityWatch
		if moving {
			capacity = newMoveCapacityWatch(t, ctx, state, id, "destination", "destination.test", read)
		}
		var commits atomic.Int32
		if child {
			if owner, ok := ctl.State.EnvironmentOwners.Get(id); !ok || owner != id {
				t.Fatalf("child environment owned by %q", owner)
			}
			hook := func(context.Context) { commits.Add(1) }
			defer childCloseAfterCommitTestHook.Store(childCloseAfterCommitTestHook.Swap(&hook))
			defer func() {
				if kind, held := state.sessionGate().CloseKind(id); held {
					t.Errorf("child close left %v registered", kind)
				}
				if n := commits.Load(); n != 1 {
					t.Errorf("child intent committed %d times", n)
				}
			}()
		}
		run := func() error {
			if child {
				return state.CloseSubagentRequest(ctx, id, parentID, "close")
			}
			if moving {
				dest := "destination"
				prep, err := state.PrepareMoveSession(ctx, core.MoveSelection{SessionID: id, TargetTemplateID: &dest, ResourceAllocation: moveCapacitySize})
				if err != nil {
					return err
				}
				outcome, err := state.MoveSession(ctx, core.MoveSessionRequest{Preparation: prep, AcknowledgeInterruption: true})
				if err == nil && outcome.Error != nil {
					return fmt.Errorf("Move %s: %s", outcome.Outcome, *outcome.Error)
				}
				return err
			}
			return state.SuspendSession(ctx, id)
		}
		done := make(chan struct{})
		var outcomeErr error
		go func() { outcomeErr = run(); close(done) }()
		finish := func() error {
			select {
			case <-done:
				return outcomeErr
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		defer func() {
			write("teardown", "")
			for _, step := range []string{"upload", "harness", "retry", "stage", "promote"} {
				write(step+".release", "")
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Error(ctx.Err())
			}
		}()
		wait := func(step string) {
			t.Helper()
			pollDaemonTest(t, daemonTestWait, step, func() bool {
				select {
				case <-done:
					t.Fatalf("ended before %s: %v, %s", step, outcomeErr, read("log"))
				default:
				}
				return len(read(step)) != 0
			})
		}
		gate := state.sessionGate()
		checkReleased := func() {
			t.Helper()
			if labels := gate.ForegroundReservationLabels(id); len(labels) != 0 {
				t.Fatalf("preparation held foreground %v", labels)
			}
			waitForCommandWithoutHandoffAdmission(t)
			attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerObservation)
			if refusal != nil {
				t.Fatalf("worker observation refused: %+v", refusal)
			}
			permit, err := store.WorkerPermitAcquire(ctx, id, attempt)
			attempt.Release()
			must(err)
			permit.Release()
			if !bytes.Equal(read(root+"/hel"), original) || len(read("stopped")) != 0 {
				t.Fatal("changed live worker during preparation")
			}
		}
		wait("upload")
		checkReleased()
		write("upload.release", "")
		wait("harness")
		if child {
			if kind, held := gate.CloseKind(id); !held || kind != core.CloseKindClose {
				t.Fatalf("child close during preparation = %v, held %t", kind, held)
			}
		}
		checkReleased()
		capacity.holds()
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		if record.State != core.SessionStateClosing {
			t.Fatalf("state during harness preparation: %v", record.State)
		}
		if strings.HasSuffix(mode, "-failure") {
			write("break", "")
			write("harness.release", "")
			err = finish()
			if err == nil || !strings.Contains(err.Error(), "harness broke") {
				t.Fatalf("%s: %v", mode, err)
			}
			snapshot, err := store.ActorSubmissionCheck(id, nil)
			must(err)
			if snapshot.State == nil || *snapshot.State != core.SessionStateRunning || snapshot.CloseKind != nil {
				t.Fatalf("failed preparation left %+v", snapshot)
			}
			checkReleased()
			count("retry", 0)
			count("promote", 0)
			return
		}
		record.NoGithubCredentials = true
		must(store.SaveSession(record))
		write("harness.release", "")
		wait("retry")
		checkReleased()
		capacity.holds()
		write("retry.release", "")
		wait("stage")
		checkReleased()
		capacity.holds()
		write("stage.release", "")
		wait("promote")
		phase, err := store.WorkerRestartPhaseOf(id)
		must(err)
		if len(gate.ForegroundReservationLabels(id)) == 0 || len(core.UpgradeGate().ActiveLabels()) == 0 || phase == nil || *phase != store.WorkerRestartPhasePrepared {
			t.Fatalf("unexpected promotion after harness %q", read("harness"))
		}
		capacity.holds()
		write("promote.release", "")
		err = finish()
		for _, step := range []string{"harness", "retry", "stage", "promote", "stopped", "started"} {
			count(step, 1)
		}
		pending, pErr := store.LoadWorkerRestart(id)
		must(pErr)
		// The stand-in reconnects but never writes the checkpoint capability file.
		if err == nil || !strings.Contains(err.Error(), "upgraded worker did not advertise origin-delta checkpoint capability") || pending != nil || len(read("reconnect")) == 0 {
			t.Fatalf("%s: %v, restart %+v, starts %q, reconnects %q", mode, err, pending, read("started"), read("reconnect"))
		}
		capacity.released()
		launch, readErr := core.WorkerLaunchConfigRead(path("settings"))
		if readErr != nil || !launch.NoGithubCredentials {
			t.Fatalf("swap failed: %v, settings: %v, %s", err, readErr, read("log"))
		}
		return
	}
	if mode == "restart-held" || mode == "restart-recovered" {
		holdForVerification(state, "codex")
	}
	if mode == "restart-held" {
		write("upload.release", "")
		write("promote.release", "")
		err := state.RestartSession(ctx, id, false)
		if err == nil || !strings.Contains(err.Error(), "mj quota --profile codex") {
			t.Errorf("Restart: %v, want mj quota --profile codex", err)
		}
		intent, err := store.LoadSessionRestart(id)
		must(err)
		worker, err := store.LoadWorkerRestart(id)
		must(err)
		if intent != nil || worker != nil || len(read("stopped")) != 0 || len(read("started")) != 0 {
			t.Errorf("restart intent %+v, worker intent %+v, stopped %q, started %q", intent, worker, read("stopped"), read("started"))
		}
		return
	}
	claim := func() {
		t.Helper()
		plan := targets.ContainerUpgradeTestPlan(id)
		_, err := store.BeginContainerUpgrade(id, plan.OperationID, new(atomic.Bool), plan, nil)
		must(err)
	}
	// A preparation that fails is repeated only if the settings changed meanwhile.
	ssh, failed := mode == "restart-ssh", mode == "restart-failed"
	corrected := ssh || mode == "restart-corrected"
	if corrected || failed {
		write("break", "")
	}
	// Without the session's profile its launch settings cannot be built.
	unbuildable, broken := mode == "restart-unbuildable", mode == "restart-broken"
	dropProfile := func() {
		t.Helper()
		edited, err := core.ConfigLoad()
		must(err)
		delete(edited.Profiles, "codex")
		must(edited.Save())
	}
	if unbuildable {
		dropProfile()
	}
	errored := mode == "restart-recovered-error"
	unprepared := unbuildable || errored || mode == "restart-owned"
	if mode == "restart-owned" {
		claim()
	}
	var lostMessage string
	var result lifecycleWatch
	var acceptance lifecycleAcceptance
	if recovered {
		intent, err := store.BeginSessionRestart(id, "recovered", new(atomic.Bool), false)
		must(err)
		if errored {
			// The kept target is all Resume has: there is no recovery copy.
			record, err := store.ReadDurableSessionRecord(id)
			must(err)
			record.State, record.Checkpoint, record.PublishedMirrorAtMs = core.SessionStateError, nil, nil
			must(store.SaveSession(record))
		}
		_, err = state.recoverRestarts(ctx, []store.SessionRestartIntent{intent})
		must(err)
		result = withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch { return owner.lifecycle[id].result.Clone() })
	} else {
		started, err := state.startRestartSession(ctx, id, false, nil)
		must(err)
		result, acceptance = started.result, started.acceptance
		defer acceptance.Close()
	}
	defer result.Close()
	defer func() {
		write("teardown", "")
		write("upload.release", "")
		write("promote.release", "")
		pollDaemonTest(t, daemonTestWait, "Restart finish", func() bool { return !fencedLifecycleRunning(state, id) })
		if t.Failed() {
			t.Logf("outcome %+v", result.Borrow())
		}
	}()
	wait := func(step string) {
		t.Helper()
		pollDaemonTest(t, daemonTestWait, step, func() bool { return len(read(step)) != 0 || result.Borrow() != nil })
		if len(read(step)) == 0 {
			t.Fatalf("ended before %s: %+v", step, result.Borrow())
		}
	}
	if !unprepared {
		wait("upload")
		gate := state.sessionGate()
		if labels := gate.ForegroundReservationLabels(id); len(labels) != 0 {
			t.Fatalf("Restart upload held foreground %v", labels)
		}
		waitForCommandWithoutHandoffAdmission(t)
		// A worker permit retains its admission until its last clone is released.
		attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerObservation)
		if refusal != nil {
			t.Fatalf("worker observation refused during upload: %+v", refusal)
		}
		permit, err := store.WorkerPermitAcquire(ctx, id, attempt)
		attempt.Release()
		must(err)
		permit.Release()
		if acceptance != nil && acceptance.Borrow() != nil {
			t.Fatal("accepted during upload")
		}
		if pending, err := store.LoadWorkerRestart(id); err != nil || pending != nil {
			t.Fatalf("worker start during upload: %+v %v", pending, err)
		}
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		switch mode {
		case "restart-live":
			refused, err := state.ParkIdleSession(ctx, id, core.IdleParkTerms{})
			must(err)
			current, err := store.ReadDurableSessionRecord(id)
			must(err)
			if refused != idleParkOtherOperation || current.State != core.SessionStateRunning {
				t.Fatalf("park = %q state %s", refused, current.State)
			}
		case "restart-settings", "restart-corrected":
			record.NoGithubCredentials = true
			must(store.SaveSession(record))
		case "restart-ssh":
			edited, err := core.ConfigLoad()
			must(err)
			remote := edited.Targets["remote"].(core.TargetTemplateSshBare)
			remote.SSH.ExtraArgs = []string{"-oBatchMode=yes"}
			edited.Targets["remote"] = remote
			must(edited.Save())
		case "restart-broken":
			dropProfile()
		case "restart-lost", "restart-recovered-lost":
			record.State = core.SessionStateLost
			lostMessage = core.RestartRefusal(id, record.State, false, record.HasResumeSource(ctl.State.EnvironmentOwners.GetShared(id))).Message()
			must(store.SaveSession(record))
		case "restart-taken":
			claim()
		case "restart-held-late":
			// The request was not held; its admission must ask again.
			holdForVerification(state, "codex")
		case "restart-cancel":
			must(state.CancelLifecycleWithIntent(ctx, id))
		case "restart-web-cancel":
			checkWebRestartCancel(t, ctx, state, api)
		case "restart-handoff":
			core.UpgradeGate().BeginDraining()
			must(core.UpgradeGate().WaitForResumableWaiterForTest(ctx))
			if !core.UpgradeGate().TryClose() {
				t.Fatal("Restart blocked handoff")
			}
		}
		write("upload.release", "")
	}
	success := corrected || mode == "restart-live" || mode == "restart-settings" || mode == "restart-recovered"
	if success {
		wait("promote")
		if acceptance != nil && acceptance.BorrowAndUpdate() == nil {
			t.Fatal("not accepted before promotion")
		}
		if mode == "restart-live" || mode == "restart-recovered" {
			if views := state.ActiveLifecycles(); len(views) != 1 || views[0].Cancellable {
				t.Errorf("accepted Restart should no longer offer cancellation: %+v", views)
			}
			if err := state.CancelLifecycleWithIntent(ctx, id); err == nil || !strings.Contains(err.Error(), "cannot be cancelled") {
				t.Errorf("cancel during worker promotion = %v, want committed refusal", err)
			}
		}
		write("promote.release", "")
	}
	_, err := runtimeStateWaitLifecycleResult(ctx, result)
	if mode == "restart-live" || mode == "restart-recovered" {
		record, readErr := store.ReadDurableSessionRecord(id)
		must(readErr)
		if message, ok := record.PublicError(); ok {
			t.Errorf("late cancellation left a public error: %s", message)
		}
	}
	switch {
	case success:
		must(err)
	case lost:
		if err == nil || !strings.Contains(err.Error(), lostMessage) {
			t.Fatalf("Lost refusal: %v", err)
		}
	case errored:
		refusal, refused := core.RefusalOf(err)
		if !refused || !strings.Contains(refusal.Message(), "mj resume --session "+id) {
			t.Fatalf("error refusal: %v", err)
		}
	case mode == "restart-owned" || mode == "restart-taken":
		if err == nil || !strings.Contains(err.Error(), "container upgrade") {
			t.Fatalf("upgrade refusal: %v", err)
		}
	case unbuildable || broken:
		if err == nil || !strings.Contains(err.Error(), "session profile is missing") {
			t.Fatalf("broken settings: %v", err)
		}
	case failed:
		if err == nil || !strings.Contains(err.Error(), "upload broke") {
			t.Fatalf("failed preparation: %v", err)
		}
	case mode == "restart-web-cancel" || mode == "restart-handoff":
		if !isUpgradeHandoffRefusal(err) {
			t.Fatalf("handoff: %v", err)
		}
	case mode == "restart-cancel":
		if err == nil {
			t.Fatal("cancelled Restart succeeded")
		}
	case mode == "restart-held-late":
		if err == nil || !strings.Contains(err.Error(), "mj quota --profile codex") {
			t.Fatalf("late hold: %v, want mj quota --profile codex", err)
		}
		if intent, err := store.LoadSessionRestart(id); err != nil || intent != nil {
			t.Fatalf("restart intent after late hold: %+v %v", intent, err)
		}
	}
	if acceptance != nil {
		pollDaemonTest(t, daemonTestWait, "Restart acceptance closed", func() bool { _, err := acceptance.HasChanged(); return err != nil })
		if (acceptance.Borrow() != nil) != success {
			t.Fatal("incorrect acceptance")
		}
		gate := state.workspaceResumeGate(core.DefaultWorkspaceID)
		if _, ok := gate.TryLock(); !ok {
			t.Fatal("workspace hold retained")
		}
		gate.Unlock()
	}
	if unprepared {
		count("upload", 0)
		count("prepare", 0)
	} else if corrected {
		count("upload", 2)
	} else {
		count("upload", 1)
	}
	if success {
		count("promote", 1)
		count("stopped", 1)
		count("started", 1)
		if !bytes.Equal(read("installed"), data) {
			t.Fatal("wrong candidate")
		}
		launch, err := core.WorkerLaunchConfigRead(path("settings"))
		must(err)
		if launch.NoGithubCredentials != (corrected && !ssh || mode == "restart-settings") {
			t.Fatal("wrong launch settings")
		}
	} else {
		count("promote", 0)
		count("stopped", 0)
		count("started", 0)
	}
	if corrected || mode == "restart-settings" {
		count("prepare", 2)
	} else if !unprepared {
		count("prepare", 1)
	}
	staged, err := filepath.Glob(path(root + "/hel.prepared-*"))
	must(err)
	if len(staged) != 0 {
		t.Fatalf("left staged %v", staged)
	}
	if pending, err := store.LoadWorkerRestart(id); err != nil || pending != nil {
		t.Fatalf("worker intent left: %+v %v", pending, err)
	}
	if mode != "restart-owned" && mode != "restart-taken" && !(recovered && !success) {
		if pending, err := store.LoadSessionRestart(id); err != nil || pending != nil {
			t.Fatalf("Restart intent left: %+v %v", pending, err)
		}
	}
}

func TestWebCancelDuringRestartLetsHandoffClose(t *testing.T) {
	checkWorkerUploads(t, []string{"restart-web-cancel"})
}

func checkWebRestartCancel(t *testing.T, ctx context.Context, state *RuntimeState, api testHTTPAPI) {
	const id = core.LatchRelaySession
	post := func(action server.ControllerAction) <-chan forwarded[error] {
		return forward(func() error { return api.HTTP.PostJSONNoContent(ctx, "/api/v1/actions", action) })
	}
	// The second session has no actor. Its prompt waits up to five seconds for one.
	prompt := post(server.ControllerActionPrompt{SessionID: "other", Text: "hi"})
	pollDaemonTest(t, daemonTestWait, "pending prompt", func() bool {
		select {
		case reply := <-prompt:
			t.Fatalf("early prompt response: %v", reply.unwrap())
		default:
		}
		return state.sessionInputRouting("other")
	})
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	g.BeginDraining()
	waiter := forward(func() error { return g.WaitForResumableWaiterForTest(ctx) })
	cancel := post(server.ControllerActionCancel{SessionID: id})
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(15 * time.Second)
	// Keep draining until Restart is waiting to reenter and has accepted
	// cancellation. Only closing the gate should let it settle and answer.
	for {
		select {
		case reply := <-cancel:
			t.Fatalf("cancel answered before Restart settled: %v", reply.unwrap())
		case ready := <-waiter:
			if err := ready.unwrap(); err != nil {
				t.Fatal(err)
			}
			waiter = nil
		case <-tick.C:
			_, accepted := fencedActiveState(t, state, id, "Restart remains registered")
			if waiter != nil || !accepted {
				g.BeginDraining()
				continue
			}
			if g.TryClose() {
				if err := (<-cancel).unwrap(); err != nil {
					t.Fatal(err)
				}
				failure := httpDrainAsAPIError(t, (<-prompt).unwrap())
				if failure.Status != http.StatusInternalServerError || !strings.Contains(failure.Message, "the controller could not start this action") {
					t.Fatalf("unexpected prompt response: %v", failure)
				}
				return
			}
		case <-timeout:
			t.Fatalf("handoff blocked past the prompt actor wait (input routing %v), blockers %+v", state.sessionInputRouting("other"), g.Blockers())
		}
	}
}
