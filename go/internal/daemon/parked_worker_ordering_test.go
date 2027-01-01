//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Hard-won: #1991: uploading a parked worker held foreground admission.
// Hard-won: #2340: Restart of a parked session waited for a worker it does not have.
func TestParkedWorkerUpload(t *testing.T) {
	checkWorkerUploads(t, []string{"wake", "wake-held", "preempt", "drain", "restart", "restart-drain"})
}

// Hard-won: #1991: Restart held foreground admission and the worker permit during upload.
// A Restart recovered over a failed session is refused before it prepares (#2378).
// A Restart of a held account is refused before it stops the worker, also when
// the hold is published while it waits, but the recovery of a recorded Restart
// still finishes.
func TestRestartWorkerUpload(t *testing.T) {
	checkWorkerUploads(t, []string{"restart-held", "restart-held-late", "restart-live", "restart-settings", "restart-corrected", "restart-ssh", "restart-failed", "restart-unbuildable", "restart-broken", "restart-cancel", "restart-handoff", "restart-owned", "restart-lost", "restart-taken", "restart-recovered", "restart-recovered-lost", "restart-recovered-error"})
}

// Hard-won: #1991: Resume uploaded a retained worker under foreground admission.
func TestResumeRepairWorkerUpload(t *testing.T) {
	checkWorkerUploads(t, []string{"resume", "resume-cancel", "resume-drain", "resume-refused", "resume-live", "resume-missing", "resume-published", "resume-reconnect"})
}

// Hard-won: #1991: a parked Move held the session while uploading its worker.
// Hard-won: #2371: the runtime of a finished case held the upgrade gate and retried the Move of a later case.
func TestParkedMoveWorkerUpload(t *testing.T) {
	checkWorkerUploads(t, []string{"move", "move-recovered", "move-drain", "move-recovered-drain", "move-cancel", "move-cancel-bad-config", "move-failed", "move-unchanged", "move-stale", "move-retried", "move-closed"})
}

// Each case runs in a process and store of its own. The background work of a
// finished case outlives its runtime: in a shared process it held the upgrade
// gate during a later case's upload and ran that case's Move itself.
func checkWorkerUploads(t *testing.T, modes []string) {
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			if isolatedTestStore(t, daemonTestsModule) {
				checkWorkerUpload(t, mode, pinUploadedWorker(t))
			}
		})
	}
}

func pinUploadedWorker(t *testing.T) []byte {
	return pinWorkerWithPrefix(t, nil)
}

func pinWorkerWithPrefix(t *testing.T, prefix []byte) []byte {
	t.Helper()
	// The SSH transport compresses stdin. Keep the upload larger than a pipe.
	data := make([]byte, 128<<10)
	_, err := rand.Read(data)
	fencedMustNoError(t, "worker fixture", err)
	data = append(prefix, data...)
	data = append(data, core.WorkerBuildStamp()...)
	source := filepath.Join(t.TempDir(), "source")
	fencedMustNoError(t, "write worker", os.WriteFile(source, data, 0600))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementPortableLinux}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	return data
}

// installWorkerOrderingRemote makes dir the home of a fake SSH host whose worker
// root holds a stale hel. The fake blocks the upload and promotion steps until
// <step>.release exists and records each step in a file of its name.
func installWorkerOrderingRemote(t *testing.T, dir, root string) {
	t.Helper()
	const id = core.LatchRelaySession
	fencedMustNoError(t, "create worker root", os.MkdirAll(filepath.Join(dir, root), 0700))
	fencedMustNoError(t, "install stale worker", os.WriteFile(filepath.Join(dir, root, "hel"), []byte("stale"), 0600))
	t.Setenv("MJ_TEST_REMOTE", dir)
	t.Setenv("MJ_TEST_ID", id)
	core.InstallScriptOnlyFake(dir, "uname", "#!/bin/sh\necho Linux x86_64\n")
	installWindowsOrderingSSH(t, dir, `#!/bin/sh
export HOME="$MJ_TEST_REMOTE"
cd "$HOME" || exit 1
for command do :; done
echo "$command" >> log
case "$command" in
 *checkout-partial*) if [ -d ".local/share/hel/workers/$MJ_TEST_ID" ]; then echo present >> probes; else echo absent >> probes; fi; exec sh -c "$command";;
 *proxy*--root*) echo x >> reconnect; if [ -f restart ]; then exec sh -c "$command"; fi; exit 1;;
 # Platform resolution runs once per preparation, before the first upload.
 *uname*-sm*) if [ -f restart ]; then echo x >> prepare; fi; exec sh -c "$command";;
 *prepare-harness*)
   if [ -f old-worker ]; then
     if [ -f harness ]; then step=retry; else step=harness; fi
   elif [ -f restart ]; then echo MJOLNIR-SSH-SESSION-STARTED; exit 0
   else exec sh -c "$command"; fi;;
 *hel_launch_log*)
   if [ -f in-place ]; then echo MJOLNIR-SSH-SESSION-STARTED; exit 1; fi
   # The fake worker just records its start. Let it finish before SSH exits.
   if [ -f restart ]; then command=$(printf '%s' "$command" | sed "s/ &'$/'/"); fi
   exec sh -c "$command";;
 *"chmod -- 700"*mj-upload*)
   # Count only the worker pin in the old-worker case.
   if [ -f old-worker ]; then
     case "$command" in *harness-prepare-*) exec sh -c "$command";; esac
   fi
   step=upload;;
 *mj-worker-store*hel.prepared-upgrade-stage*)
   # The replacement can reuse the initial upload from the binary store.
   if [ -f retry ] || [ -f published ]; then step=stage; else exec sh -c "$command"; fi;;
 *mj-worker-promote*) step=promote;;
 *) exec sh -c "$command";;
esac
echo x >> "$step"
`+core.TestShellGate(t, `"$HOME/$step.release"`)+`
if [ -f teardown ]; then echo MJOLNIR-SSH-SESSION-STARTED; exit 1; fi
if [ "$step" = harness ] || [ "$step" = retry ]; then
 echo MJOLNIR-SSH-SESSION-STARTED
 if [ -f break ]; then echo "harness broke" >&2; exit 1; fi
 exit 0
fi
if [ "$step" = stage ]; then exec sh -c "$command"; fi
if [ "$step" = upload ]; then
 # The first upload of a failing preparation breaks on the target.
 if [ -f break ]; then rm break; echo MJOLNIR-SSH-SESSION-STARTED; echo "upload broke" >&2; exit 1; fi
 exec sh -c "$command"
elif [ -f stand-in ]; then
 sh -c "$command" || exit 1
 installed=".local/share/hel/workers/$MJ_TEST_ID/hel"
 if [ -f restart ]; then
   cp "$installed" installed
   rm -- "$installed"
 fi
 cp stand-in "$installed"
else
 # End the lifecycle here, before it attempts to boot the fixture.
 echo MJOLNIR-SSH-SESSION-STARTED
 exit 1
fi
`)
}

// sshRecordedSource is the recorded source session on the fake SSH host, with
// the profiles and bundle that a Move or a checkpoint worker needs.
func sshRecordedSource(t *testing.T, dir string) (controller.Controller, *core.SessionRecord) {
	t.Helper()
	const id = core.LatchRelaySession
	path := func(name string) string { return filepath.Join(dir, name) }
	ctl := fencedRecordedSource(t)
	ctl.Config.Bundles["project"] = store.LocalBundle(dir)
	for _, key := range []string{controller.InPlaceSourceProfile, controller.InPlaceDestinationProfile} {
		home := path(key)
		fencedMustNoError(t, "profile", os.MkdirAll(home, 0700))
		fencedMustNoError(t, "profile login", os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0600))
		ctl.Config.Profiles[key] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	}
	remote := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix.test"}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	ctl.Config.Targets["remote"] = remote
	fencedMustNoError(t, "config", ctl.Config.Save())
	s := ctl.State.Sessions.GetMut(id)
	s.TargetTemplateID = "remote"
	s.HarnessKind = core.HarnessKindCodex
	s.ProjectDirectory = &dir
	s.Target = core.TargetLocatorSshBare{Host: "posix.test", Workspace: ".local/share/hel/workspaces/" + id}
	runtime := core.TargetRuntimeSettingsFromTemplate(remote)
	s.TargetRuntime = &runtime
	return ctl, s
}

func checkWorkerUpload(t *testing.T, mode string, data []byte) {
	move := strings.HasPrefix(mode, "move")
	resume := strings.HasPrefix(mode, "resume")
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path(name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const id = core.LatchRelaySession
	root := ".local/share/hel/workers/" + id
	installWorkerOrderingRemote(t, dir, root)
	if strings.HasPrefix(mode, "restart-") && mode != "restart-drain" {
		checkLiveWorkerUpload(t, mode, data, dir, root)
		return
	}
	if move {
		fencedMustNoError(t, "reset Move fixture", store.DeleteMoveOperation(id))
	}
	ctl, s := sshRecordedSource(t, dir)
	s.State = core.SessionStateParked
	published := mode == "resume-published"
	reconnect := mode == "resume-reconnect"
	var liveWorker []byte
	settings := root + "/" + core.CurrentWorkerSettingsName(false)
	if resume {
		s.State = core.SessionStateError
		s.NativeSessionID = nil
		if reconnect {
			// The managed workspace lost its checkout, and a recovery copy holds it.
			source := controller.CommittedRepository(t)
			ctl.Config.Bundles["project"] = store.LocalBundle(source)
			fencedMustNoError(t, "save config", ctl.Config.Save())
			repository := controller.NetworkCheckpointRepository(id)
			repository.Metadata.RemoteWorkspace = false
			repository.Metadata.BaseCommit = store.TestGit(source, []string{"rev-parse", "HEAD"})
			repository.Metadata.HeadCommit = repository.Metadata.BaseCommit
			input := controller.CheckpointArchiveInput(id, 1, []checkpoint.RepositorySnapshot{repository}, nil)
			archive := controller.WriteCheckpointArchiveInput(t.TempDir(), id, input)
			s.ProjectDirectory, s.Checkpoint = nil, &archive
		} else {
			fencedMustNoError(t, "workspace", os.MkdirAll(path(".local/share/hel/workspaces/"+id+"/project"), 0700))
		}
		// The retained worker runs through the checked-in dispatcher: a test
		// never runs a file it has just written (core.InstallFakeCommand). The
		// upload replaces the link with mv and never writes through it.
		if mode == "resume-missing" {
			fencedMustNoError(t, "remove root", os.RemoveAll(path(root)))
		} else if mode == "resume-live" {
			core.InstallScriptOnlyFake(path(root), "hel", "#!/bin/sh\necho alive\n")
		} else if published || reconnect {
			core.InstallScriptOnlyFake(path(root), "hel", `#!/bin/sh
case "$2" in
 liveness) echo alive ;;
 probe) echo '{"startup":null,"exit":null,"pids":[]}' ;;
 *) exit 1 ;;
esac
`)
			if published {
				write("old-worker", nil)
				write("published", nil)
				write("upload.release", nil)
				write("harness.release", nil)
				write(settings, []byte(`{"live":true}`))
				var err error
				liveWorker, err = os.ReadFile(path(root + "/hel"))
				fencedMustNoError(t, "read live worker", err)
			}
		} else {
			core.InstallScriptOnlyFake(path(root), "hel", "#!/bin/sh\necho dead\n")
		}
	}
	s.NoProjectMemory = true
	fencedSaveSession(t, s)
	var state *RuntimeState
	var manager *testRemoteManager
	if reconnect {
		state, manager = resumeStoreRuntimeWithManager(t, id)
		t.Cleanup(state.stopStartupQueues)
	} else {
		state = testRuntimeStateLoadingTheStore(t)
	}
	gate := state.sessionGate()
	hold := func() *core.ForegroundAdmission {
		ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
		defer cancel()
		admission, err := gate.EnterForeground(ctx, id, "test", core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
		fencedMustNoError(t, "hold foreground", err)
		return admission
	}
	if mode == "wake" {
		// A review shares the session with a wake, so it must not delay one.
		review, err := gate.ReserveWhenIdle(t.Context(), id, nil)
		fencedMustNoError(t, "hold review", err)
		defer review.Release()
	}
	var held *core.ForegroundAdmission
	if mode == "preempt" {
		held = hold()
		defer held.Release()
	}
	done := make(chan error, 1)
	var acceptance lifecycleAcceptance
	var result lifecycleWatch
	startMove := func() startedLifecycle {
		t.Helper()
		dest := controller.InPlaceDestinationProfile
		if mode == "move-unchanged" {
			dest = s.LastProfile
		}
		prep, err := state.PrepareMoveSession(t.Context(), core.MoveSelection{SessionID: id, ProfileID: &dest})
		fencedMustNoError(t, "prepare Move", err)
		if mode == "move-stale" {
			prep.Fingerprint = "stale"
		}
		started, err := state.startMoveSession(t.Context(), core.MoveSessionRequest{Preparation: prep, AcknowledgeInterruption: true}, NewLifecycleControl())
		fencedMustNoError(t, "start Move", err)
		return started
	}
	if strings.HasPrefix(mode, "move-recovered") {
		op := controller.InPlaceOperation(&ctl, controller.InPlaceDestinationProfile)
		fencedSaveMove(t, &op)
		_, err := state.recoverMoves(t.Context(), []core.MoveOperation{op}, nil, nil)
		fencedMustNoError(t, "recover Move", err)
	} else if move || resume {
		var started startedLifecycle
		if move {
			state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
			started = startMove()
		} else {
			request := client.ResumeSessionRequest{SessionID: id, WorkspaceID: s.WorkspaceID, ProfileID: s.LastProfile, TargetTemplateID: s.TargetTemplateID}
			if mode == "resume-refused" {
				request.ProfileID = "changed"
			}
			var err error
			if published {
				env, loadErr := store.SessionEnvironment(id)
				fencedMustNoError(t, "session environment", loadErr)
				encoded, encodeErr := json.Marshal(request)
				fencedMustNoError(t, "encode resume", encodeErr)
				boot := "legacy-without-startup"
				intent := store.SessionResumeIntent{SessionID: id, OperationID: "published", Origin: store.SessionResumeOriginOrdinary,
					BindingEnvironmentID: env.ID, RequestJSON: encoded, Phase: store.SessionResumePhaseCheckoutPublished, CheckoutSwapBootID: &boot}
				fencedMustNoError(t, "record published checkout", store.AcceptSessionResumeIntent(intent, nil))
				started, err = state.startResumeSessionInner(t.Context(), request, NewLifecycleControl(), false, false, nil, nil, &intent)
			} else {
				started, err = state.startResumeSession(t.Context(), request, NewLifecycleControl())
			}
			fencedMustNoError(t, "start resume", err)
		}
		acceptance = started.acceptance.Clone()
		result = started.result.Clone()
		defer result.Close()
		defer acceptance.Close()
		go func() { _, err := waitStartedLifecycle(t.Context(), started); done <- err }()
	} else if strings.HasPrefix(mode, "restart") {
		started, err := state.startRestartSession(t.Context(), id, false, nil)
		fencedMustNoError(t, "start restart", err)
		acceptance = started.acceptance.Clone()
		defer acceptance.Close()
		go func() { _, err := started.accepted(t.Context()); done <- err }()
	} else {
		go func() { done <- state.UnparkSession(t.Context(), id) }()
	}
	read := func(name string) []byte { b, _ := os.ReadFile(path(name)); return b }
	defer func() {
		write("teardown", nil)
		write("stage.release", nil)
		write("upload.release", nil)
		write("promote.release", nil)
		pollDaemonTest(t, daemonTestWait, "lifecycle finish", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool {
				active, ok := owner.lifecycle[id]
				return !ok || !active.isVisible()
			})
		})
	}()
	wait := func(step string) {
		t.Helper()
		deadline := time.After(8 * time.Second)
		for len(read(step)) == 0 {
			select {
			case err := <-done:
				t.Fatalf("ended before %s: %v, %s", step, err, read("log"))
			case <-deadline:
				t.Fatalf("waiting for %s: %s", step, read("log"))
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	moveResult := func(want string) {
		t.Helper()
		select {
		case err := <-done:
			if mode == "move-stale" {
				if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "prepare and confirm Move again") {
					t.Fatalf("stale Move: %v", err)
				}
				return
			}
			fencedMustNoError(t, "Move result", err)
			outcome, ok := result.Borrow().Value.(daemonLifecycleResultMove)
			if !ok || outcome.value.Outcome != want {
				t.Fatalf("Move result = %+v, want %s", result.Borrow(), want)
			}
		case <-time.After(daemonTestWait):
			t.Fatal("Move did not finish")
		}
	}
	noRetry := func() {
		t.Helper()
		pollDaemonTest(t, daemonTestWait, "end of the Move's retries", func() bool {
			entries := state.moveRetries.Lock()
			defer state.moveRetries.Unlock()
			_, found := (*entries)[id]
			return !found
		})
	}
	if mode == "move-stale" || mode == "move-unchanged" {
		moveResult("unchanged")
		if len(read("upload")) != 0 || len(read("promote")) != 0 || strings.Contains(string(read("log")), "start") {
			t.Fatalf("unexpected target work: %s", read("log"))
		}
		return
	}
	if mode == "resume-live" || mode == "resume-refused" {
		if mode == "resume-live" {
			wait("reconnect")
			fencedMustNoError(t, "cancel live observation", state.CancelLifecycleWithIntent(t.Context(), id))
		}
		select {
		case err := <-done:
			if mode == "resume-refused" {
				if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || !strings.Contains(refusal.Message(), "profile claude-source on target remote") {
					t.Fatalf("expected final repair refusal, got %v", err)
				}
			}
			if err == nil || len(read("upload")) != 0 {
				t.Fatalf("unexpected repair result %v, uploads %q", err, read("upload"))
			}
		case <-time.After(daemonTestWait):
			t.Fatal("Resume did not finish")
		}
		return
	}
	if held != nil {
		pollDaemonTest(t, daemonTestWait, "wake registered", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool { _, ok := owner.lifecycle[id]; return ok })
		})
		if len(read("upload")) != 0 {
			t.Fatal("uploaded while foreground held")
		}
		held.Release()
		wait("upload")
		next := hold()
		defer next.Release()
		if string(read("upload")) != "x\n" {
			t.Fatal("retried while foreground held")
		}
		fencedMustNoError(t, "clear interrupted upload", os.Remove(path("upload")))
		next.Release()
	}
	if mode == "drain" || mode == "restart-drain" {
		// A handoff stops the upload, and the wake says that is why it ended.
		wait("upload")
		if acceptance != nil && acceptance.Borrow() != nil {
			t.Fatal("a restart was accepted before its start was durable")
		}
		core.UpgradeGate().BeginDraining()
		defer core.UpgradeGate().ExpireDrainForTest()
		select {
		case err := <-done:
			if !isUpgradeHandoffRefusal(err) {
				t.Fatalf("the drained wake ended with %v", err)
			}
		case <-time.After(daemonTestWait):
			t.Fatal("the drained wake did not end")
		}
		return
	}
	if published {
		// The private harness populated the binary store. The replacement
		// now pins that binary without a second upload.
		wait("stage")
		if len(read("harness")) == 0 || !strings.Contains(string(read("log")), "harness-prepare-") {
			t.Fatal("replacement skipped private harness preparation")
		}
		ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
		defer cancel()
		attempt, refusal := gate.TryStart(id, core.BackgroundWorkWorkerObservation)
		if refusal != nil {
			t.Fatalf("worker observation refused: %+v", refusal)
		}
		permit, err := store.WorkerPermitAcquire(ctx, id, attempt)
		attempt.Release()
		fencedMustNoError(t, "worker permit during staging", err)
		permit.Release()
	} else {
		wait("upload")
	}
	if labels := gate.ForegroundReservationLabels(id); len(labels) != 0 {
		t.Fatalf("upload held foreground %v", labels)
	}
	waitForCommandWithoutHandoffAdmission(t)
	if mode == "wake-held" {
		holdForVerification(state, s.LastProfile)
		write("upload.release", nil)
		err := waitForResult(t, done, "wake after a hold")
		if err == nil || !strings.Contains(err.Error(), "mj quota --profile "+s.LastProfile) {
			t.Fatalf("wake after private upload returned %v", err)
		}
		if len(read("promote")) != 0 || len(resumePublicNotices(state)) != 0 {
			t.Fatal("a refused wake installed the candidate or reported an accepted failure")
		}
		return
	}
	if reconnect {
		// Reconnect while the upload is blocked. The next pass must still
		// check the hold instead of reporting the worker as already running.
		if intent, err := store.LoadSessionResumeIntent(id); err != nil || intent == nil {
			t.Fatalf("the repair was not accepted before its preparation: %v", err)
		}
		s.State = core.SessionStateRunning
		fencedSaveSession(t, s)
		fencedMustNoError(t, "publish connection", manager.publisher.Publish(t.Context(), id, client.ManagedSessionView{Connected: true}))
		resumeWaitConnected(t, manager, id)
		holdForVerification(state, s.LastProfile)
		write("upload.release", nil)
		err := waitForResult(t, done, "repair after reconnect")
		if err == nil || !strings.Contains(err.Error(), "mj quota --profile "+s.LastProfile) {
			t.Fatalf("repair after reconnect returned %v", err)
		}
		return
	}
	if move {
		op := fencedMustLoadMove(t)
		if acceptance != nil {
			defer func() {
				if changed, _ := acceptance.HasChanged(); changed {
					t.Error("Move accepted twice")
				}
			}()
		}
		if (acceptance != nil && acceptance.BorrowAndUpdate() == nil) || op.Phase != core.MovePhaseCapturing || !op.IsActive() {
			t.Fatalf("Move not accepted in Capturing: %s", op.Phase)
		}
		switch mode {
		case "move-recovered":
			// The Move goes on without reading the settings again.
			fencedMustNoError(t, "break config", os.WriteFile(core.ConfigPath(), []byte("not = [toml"), 0600))
		case "move":
			// The Move keeps the settings it was accepted with.
			edited, err := core.ConfigLoad()
			fencedMustNoError(t, "load config", err)
			delete(edited.Profiles, controller.InPlaceDestinationProfile)
			fencedMustNoError(t, "edit config", edited.Save())
		case "move-drain", "move-recovered-drain":
			upgrade := core.UpgradeGate()
			upgrade.BeginDraining()
			defer upgrade.ExpireDrainForTest()
			ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
			defer cancel()
			fencedMustNoError(t, "interrupted preparation", upgrade.WaitForResumableWaiterForTest(ctx))
			fencedMustNoError(t, "clear interrupted upload", os.Remove(path("upload")))
			upgrade.ExpireDrainForTest()
			wait("upload")
			if fencedMustLoadMove(t).OperationID != op.OperationID {
				t.Fatal("Move replaced during drain")
			}
		case "move-retried":
			// The installed binary can inspect the empty parked root. Its
			// failed launch stays ambiguous until the test allows a probe.
			receipts, err := json.Marshal(map[string]any{"handled_commands": map[string]bool{
				"parked-move:" + op.OperationID: false, "parked-move-started:" + op.OperationID: false,
			}})
			fencedMustNoError(t, "encode the receipts", err)
			fencedMustNoError(t, "write the stand-in", os.WriteFile(path("stand-in"), fmt.Appendf(nil, `#!/bin/sh
case " $* " in
*" build-id "*) echo '%s' ;;
*" --mode summary "*) echo '{"operational":null,"worker_time_ms":0,"unfinished_tool_requests":0}' ;;
*" liveness "*) [ -f "$MJ_TEST_REMOTE/answer" ] || exit 1; echo dead ;;
*" inspect-root "*) echo '%s' ;;
*) exit 1 ;;
esac
`, core.WorkerBuildID(), receipts), 0700))
			write("upload.release", nil)
			write("promote.release", nil)
			moveResult("interrupted")
			record, err := store.ReadDurableSessionRecord(id)
			fencedMustNoError(t, "started session", err)
			if _, found, err := unsettledMove(id, op.OperationID); err != nil || !found || record.State != core.SessionStateRunning {
				t.Fatalf("the Move does not own a pending start: %v, session %s", err, record.State)
			}
			fencedMustNoError(t, "hold the next upload", os.Remove(path("upload.release")))
			fencedMustNoError(t, "clear the first upload", os.Remove(path("upload")))
			// Without the target's shared copy, the next attempt uploads again.
			fencedMustNoError(t, "remove the shared worker", os.RemoveAll(path(".local/share/hel/workers/worker-binaries")))
			write("answer", nil)
			// The retry returns the session to its source, then asks for a
			// worker like the first attempt.
			done = make(chan error)
			wait("upload")
			waitForCommandWithoutHandoffAdmission(t)
			if labels := gate.ForegroundReservationLabels(id); len(labels) != 0 {
				t.Fatalf("the retry's upload held foreground %v", labels)
			}
			fencedMustNoError(t, "cancel the retry", state.TerminalCancelMove(t.Context(), id, &op.OperationID))
			pollDaemonTest(t, daemonTestWait, "the cancelled retry", func() bool { return !fencedMustLoadMove(t).IsActive() })
			noRetry()
			record, err = store.ReadDurableSessionRecord(id)
			fencedMustNoError(t, "source", err)
			saved := fencedMustLoadMove(t)
			if saved.Phase != core.MovePhaseCancelled || saved.OperationID != op.OperationID || record.State != core.SessionStateParked || record.LastProfile != s.LastProfile || string(read("promote")) != "x\n" {
				t.Fatalf("Move phase %s, session %s profile %s, promotions %q", saved.Phase, record.State, record.LastProfile, read("promote"))
			}
			return
		case "move-cancel", "move-cancel-bad-config", "move-closed", "move-failed":
			switch mode {
			case "move-cancel-bad-config":
				// Cancel over the daemon's HTTP API, which resolves the session id
				// before the cancel: that must not parse config.toml either.
				api := startTestDashboardHTTPAPI(t, state)
				defer api.Stop(t)
				fencedMustNoError(t, "break config", os.WriteFile(core.ConfigPath(), []byte("not = [toml"), 0600))
				fencedMustNoError(t, "cancel Move", api.HTTP.CancelMove(t.Context(), id, &op.OperationID))
				select {
				case err := <-done:
					// The daemon's own reload may still report the bad file.
					t.Logf("Move result: %v", err)
				case <-time.After(daemonTestWait):
					t.Fatal("Move did not finish")
				}
			case "move-cancel":
				fencedMustNoError(t, "cancel Move", state.TerminalCancelMove(t.Context(), id, &op.OperationID))
				moveResult("cancelled")
			case "move-closed":
				if !core.UpgradeGate().TryClose() {
					t.Fatal("could not close handoff gate")
				}
				moveResult("interrupted")
			case "move-failed":
				write("teardown", nil)
				write("upload.release", nil)
				moveResult("failed")
			}
			record, err := store.ReadDurableSessionRecord(id)
			fencedMustNoError(t, "source", err)
			saved := fencedMustLoadMove(t)
			if len(read("promote")) != 0 || record.State != core.SessionStateParked || record.LastProfile != s.LastProfile || saved.OperationID != op.OperationID || saved.IsActive() != (mode == "move-closed") {
				t.Fatalf("Move phase %s, session %s profile %s", saved.Phase, record.State, record.LastProfile)
			}
			if mode != "move-closed" {
				noRetry()
			}
			if strings.HasPrefix(mode, "move-cancel") && saved.Phase != core.MovePhaseCancelled {
				t.Fatalf("phase = %s", saved.Phase)
			}
			if mode == "move-cancel" {
				retry := startMove()
				accepted := retry.acceptance.Clone()
				defer accepted.Close()
				write("teardown", nil)
				write("upload.release", nil)
				if _, err := waitStartedLifecycle(t.Context(), retry); err != nil || accepted.Borrow() == nil || fencedMustLoadMove(t).OperationID == saved.OperationID {
					t.Fatalf("new Move not accepted: %v", err)
				}
			}
			return
		}
	}
	if resume {
		workspace := state.workspaceResumeGate(s.WorkspaceID)
		held := func() bool {
			if _, ok := workspace.TryLock(); ok {
				workspace.Unlock()
				return false
			}
			return true
		}
		if !held() || acceptance.BorrowAndUpdate() == nil {
			t.Fatal("missing workspace hold or acceptance")
		}
		defer func() {
			write("promote.release", nil)
			write("upload.release", nil)
			pollDaemonTest(t, daemonTestWait, "workspace release", func() bool { return !held() })
			if changed, _ := acceptance.HasChanged(); changed {
				t.Error("Resume accepted twice")
			}
		}()
		switch mode {
		case "resume-cancel", "resume-published":
			fencedMustNoError(t, "cancel resume", state.CancelLifecycleWithIntent(t.Context(), id))
			select {
			case err := <-done:
				if failure, ok := lifecycleFailureOfResult(*result.Borrow()); err == nil || !ok || !failure.cancellationOnly {
					t.Errorf("cancel returned %v", err)
				}
			case <-time.After(daemonTestWait):
				t.Fatal("cancel timed out")
			}
			record, err := store.ReadDurableSessionRecord(id)
			fencedMustNoError(t, "read cancelled session", err)
			if published && (!bytes.Equal(read(root+"/hel"), liveWorker) || string(read(settings)) != `{"live":true}`) {
				t.Fatal("cancelled replacement changed live worker or settings")
			}
			if record.State != core.SessionStateError || record.Target == nil || len(read("promote")) != 0 {
				t.Fatal("cancel changed session or promoted worker")
			}
			return
		case "resume-drain":
			upgrade := core.UpgradeGate()
			upgrade.BeginDraining()
			defer upgrade.ExpireDrainForTest()
			ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
			defer cancel()
			fencedMustNoError(t, "wait for interrupted preparation", upgrade.WaitForResumableWaiterForTest(ctx))
			if !held() {
				t.Fatal("lost workspace during drain")
			}
			fencedMustNoError(t, "clear interrupted upload", os.Remove(path("upload")))
			upgrade.ExpireDrainForTest()
			wait("upload")
		}
	}
	write("upload.release", nil)
	wait("promote")
	if mode == "resume-missing" && string(read("probes")) != "absent\npresent\n" {
		t.Fatalf("worker root at the two classification probes: %q", read("probes"))
	}
	if len(gate.ForegroundReservationLabels(id)) == 0 {
		t.Fatal("promotion outside foreground")
	}
	pins, err := filepath.Glob(path(root + "/hel.prepared-*"))
	fencedMustNoError(t, "list prepared workers", err)
	if len(pins) != 1 {
		t.Fatalf("worker pins: %v", pins)
	}
	uploaded, err := os.ReadFile(pins[0])
	fencedMustNoError(t, "read prepared worker", err)
	if !bytes.Equal(uploaded, data) || string(read("upload")) != "x\n" || string(read("promote")) != "x\n" {
		t.Fatal("expected one intact upload and one promotion")
	}
}

// The fixture blocks the command so any admission it holds cannot end.
// Allow short database reads by other tasks to finish.
func waitForCommandWithoutHandoffAdmission(t *testing.T) {
	t.Helper()
	startupTestWaitUntil(t, daemonTestWait, "the blocked command to hold no handoff admission", func() bool {
		return len(core.UpgradeGate().ActiveLabels()) == 0
	})
}

// A cancelled Move must still report what blocks settlement.
func TestCancelledMoveReportsSettlementWait(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
	defer cancel()
	const id = "move-settlement"
	blocker := make(chan *core.RecoveryAttempt, 1)
	var settled atomic.Bool
	watch, err := state.startOrJoinLifecycle(ctx, id, lifecycleKindMove,
		func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			return nil, &lifecyclePreparation{
				prepare: func(context.Context, *atomic.Bool) (*controller.PreparedWorker, error) {
					// Relay recovery may overlap preparation but must yield to settlement.
					attempt, refusal := state.sessionGate().TryStart(id, core.BackgroundWorkRelayRecovery)
					if refusal != nil {
						return nil, fmt.Errorf("relay recovery refused: %v", refusal)
					}
					control.RequestCancel("cancel during preparation")
					blocker <- attempt
					return nil, nil
				},
				settle: func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission, _ *controller.PreparedWorker) (daemonLifecycleResult, error) {
					settled.Store(control.cancelAccepted())
					return daemonLifecycleResultDone{}, nil
				},
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case attempt := <-blocker:
		defer attempt.Release()
		awaitCondition(t, "Move settlement waiting for relay recovery", func() bool {
			active := state.ActiveLifecycles()
			return len(active) == 1 && active[0].SessionID == id &&
				active[0].Notice != nil && *active[0].Notice == "Waiting for relay recovery to stop"
		})
		attempt.Release()
	case <-ctx.Done():
		t.Fatal("Move never entered preparation")
	}
	waitLifecycleDone(t, ctx, watch)
	if !settled.Load() {
		t.Fatal("settlement did not run with the cancelled control")
	}
}

// On a preparation hit only promotion may hold the session. A miss uses the
// ordinary in-place installer when the restart needs the binary.
func TestCheckpointWorkerUpload(t *testing.T) {
	for _, mode := range []string{"move", "suspend", "old-worker", "old-worker-failure", "old-worker-child", "old-worker-child-failure", "old-worker-move", "upload-failure", "placement-changed", "fenced-cancel"} {
		t.Run(mode, func(t *testing.T) {
			if isolatedTestStore(t, daemonTestsModule) {
				checkCheckpointWorkerUpload(t, mode, pinUploadedWorker(t))
			}
		})
	}
}

func checkCheckpointWorkerUpload(t *testing.T, mode string, data []byte) {
	const id = core.LatchRelaySession
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	read := func(name string) []byte { b, _ := os.ReadFile(path(name)); return b }
	write := func(name string) { fencedMustNoError(t, "write "+name, os.WriteFile(path(name), nil, 0600)) }
	root := ".local/share/hel/workers/" + id
	installWorkerOrderingRemote(t, dir, root)
	if strings.HasPrefix(mode, "old-worker") {
		checkLiveWorkerUpload(t, mode, data, dir, root)
		return
	}
	// The root holds relay state, so a checkpoint can be recovered from it.
	fencedMustNoError(t, "relay state", os.WriteFile(path(root+"/"+core.RelayStateFile), []byte("{}"), 0600))

	core.InstallScriptOnlyFake(path(root), "hel", `#!/bin/sh
case "$2" in stop) echo x >> "$MJ_TEST_REMOTE/stopped"; exit 0;; esac
echo dead
`)
	ctl, s := sshRecordedSource(t, dir)
	ctl.State.EnvironmentOwners.Insert(id, id)
	s.NoProjectMemory = true
	operation := controller.InPlaceOperation(&ctl, controller.InPlaceDestinationProfile)
	if mode == "move" {
		operation.InPlace = false
	}
	if mode == "fenced-cancel" {
		s.State = core.SessionStateError
		operation.InPlaceState.FenceDispatch("store-1")
		operation.Phase = core.MovePhaseCancelled
		operation.CancellationRequested = true
		fencedSaveMove(t, &operation)
	}
	fencedSaveSession(t, s)
	state := testRuntimeStateLoadingTheStore(t)
	gate := state.sessionGate()
	var watch lifecycleWatch
	if mode == "fenced-cancel" {
		// With no archive requested, only the fenced Move requires a
		// checkpoint worker. Exercise Suspend's real selection and preflight.
		started, err := state.startSuspendSession(t.Context(), id, core.SuspendConsent{WithoutCheckpoint: true, ConfirmNoCheckpoint: true})
		fencedMustNoError(t, "start Suspend", err)
		defer started.acceptance.Close()
		watch = started.result
	} else {
		start := lifecycleStartRequest("", nil, nil)
		start.checkpointWorker = true
		kind := lifecycleKindSuspend
		if mode == "move" {
			kind = lifecycleKindMove
			start.moveOperationID = &operation.OperationID
		}
		started, err := state.admitPreparedLifecycle(t.Context(), id, kind, start, nil,
			func(ctx context.Context, state *RuntimeState, _ string, control LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
				executor := newDaemonStageReportingExecutor(control.executor(), state, id)
				current, err := controller.ControllerLoad()
				if err != nil {
					return nil, err
				}
				return nil, controller.SeedDeadWorkerMoveHold(ctx, &current, &admission, &operation, &executor)
			})
		fencedMustNoError(t, "start lifecycle", err)
		defer started.acceptance.Close()
		watch = started.result
	}
	defer func() {
		write("teardown")
		write("harness.release")
		write("upload.release")
		write("promote.release")
		pollDaemonTest(t, daemonTestWait, "lifecycle finish", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool {
				active, ok := owner.lifecycle[id]
				return !ok || !active.isVisible()
			})
		})
	}()
	wait := func(step string) {
		t.Helper()
		deadline := time.After(daemonTestWait)
		for len(read(step)) == 0 {
			if result := watch.Borrow(); result != nil {
				t.Fatalf("ended before %s: %v", step, result.Err)
			}
			select {
			case <-deadline:
				t.Fatalf("waiting for %s", step)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	wait("upload")
	if labels := gate.ForegroundReservationLabels(id); len(labels) != 0 {
		t.Errorf("preparation held foreground %v", labels)
	}
	if !t.Failed() {
		waitForCommandWithoutHandoffAdmission(t)
	} else if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Errorf("preparation held handoff admission %v", labels)
	}
	if stopped := read("stopped"); len(stopped) != 0 {
		t.Errorf("the worker was stopped before its replacement was uploaded: %q", stopped)
	}
	if t.Failed() {
		t.FailNow()
	}
	inPlace := mode == "upload-failure" || mode == "placement-changed"
	if inPlace {
		write("in-place")
		write("promote.release")
		if mode == "upload-failure" {
			write("break")
		} else {
			// Change the durable workspace while preparation holds a pin
			// for the previous placement on the same host.
			changed := *s
			target := changed.Target.(core.TargetLocatorSshBare)
			target.Workspace = ".local/share/hel/moved/" + id
			changed.Target = target
			fencedSaveSession(t, &changed)
		}
	}
	write("upload.release")
	write("harness.release")
	if !inPlace {
		wait("promote")
		if len(gate.ForegroundReservationLabels(id)) == 0 || len(read("stopped")) == 0 {
			t.Fatal("promotion must follow stop under foreground admission")
		}
		pins, err := filepath.Glob(path(root + "/hel.prepared-*"))
		fencedMustNoError(t, "list prepared workers", err)
		if len(pins) != 1 {
			t.Fatalf("worker pins at promotion: %v", pins)
		}
		if uploaded, err := os.ReadFile(pins[0]); err != nil || !bytes.Equal(uploaded, data) {
			t.Errorf("the uploaded worker differs from the source: %v", err)
		}
		write("promote.release")
	}
	// The lifecycle closes the prepared worker when it ends.
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	if _, err := waitLifecycleOutcome(ctx, watch); err == nil {
		t.Error("the interrupted restart's lifecycle succeeded")
	}
	if inPlace {
		if !bytes.Equal(read(root+"/hel"), data) || len(read("promote")) != 0 {
			t.Fatalf("expected in-place installation without promotion: %s", read("log"))
		}
	} else if string(read("upload")) != "x\n" {
		t.Fatal("checkpoint worker uploaded again under admission")
	}
	pins, err := filepath.Glob(path(root + "/hel.prepared-*"))
	fencedMustNoError(t, "list prepared workers", err)
	if len(pins) != 0 {
		t.Errorf("an interrupted restart left prepared workers %v", pins)
	}
}

func stalePodmanSource(t *testing.T, mode string) (*controller.Controller, string) {
	t.Helper()
	const id = core.LatchRelaySession
	dir := fakeUpgradeEngine(t, id, "checkpoint-"+mode)
	// Podman lists the container as running, but exec reports it dead.
	parkedMust(t, os.Remove(filepath.Join(dir, "killed")))
	ctl := fencedRecordedSource(t)
	ctl.State.EnvironmentOwners.Insert(id, id)
	ctl.Config.Bundles["project"] = store.LocalBundle(dir)
	target, template := upgradeTestTarget(t, id)
	ctl.Config.Targets["podman"] = template
	parkedMust(t, ctl.Config.Save())
	s := ctl.State.Sessions.GetMut(id)
	s.TargetTemplateID = "podman"
	s.Target = target
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	s.TargetRuntime = &runtime
	s.NoProjectMemory = true
	fencedSaveSession(t, s)
	return &ctl, dir
}

func TestStalePodmanCheckpointPreparation(t *testing.T) {
	for _, mode := range []string{"stale", "transient"} {
		t.Run(mode, func(t *testing.T) {
			if isolatedTestStore(t, daemonTestsModule) {
				checkStalePodmanCheckpoint(t, mode)
			}
		})
	}
}

func checkStalePodmanCheckpoint(t *testing.T, mode string) {
	const id = core.LatchRelaySession
	data := pinUploadedWorker(t)
	ctl, dir := stalePodmanSource(t, mode)
	path := func(name string) string { return filepath.Join(dir, name) }
	read := func(name string) []byte { b, _ := os.ReadFile(path(name)); return b }
	state := testRuntimeStateLoadingTheStore(t)
	logs := captureLifecycleLogs(t)
	var calls atomic.Int32
	start := lifecycleStartRequest("", nil, nil)
	start.checkpointWorker = true
	started, err := state.admitPreparedLifecycle(t.Context(), id, lifecycleKindSuspend, start, nil,
		func(ctx context.Context, state *RuntimeState, _ string, control LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
			calls.Add(1)
			if len(state.sessionGate().ForegroundReservationLabels(id)) == 0 {
				return nil, fmt.Errorf("checkpoint work needs foreground admission")
			}
			if string(read("probes")) != "x\n" || len(read("changes")) != 0 {
				return nil, fmt.Errorf("expected only a probe before checkpoint work: %s", read("log"))
			}
			if mode == "transient" {
				executor := newDaemonStageReportingExecutor(control.executor(), state, id)
				if _, err := ctl.PreflightOriginDeltaSuspension(ctx, &admission, id, &core.SuspendConsent{WithoutCheckpoint: true}, controller.CheckpointRetryWithoutCheckpoint, &executor); err != nil {
					return nil, err
				}
				if string(read("changes")) != "stop\nstart\n" {
					return nil, fmt.Errorf("Suspend preflight did not recover the stale target: %s", read("log"))
				}
				// Exercise the checkpoint-only restart up to the fake engine's
				// detached launch boundary. The fixture bytes are not executable.
				operation := controller.InPlaceOperation(ctl, controller.InPlaceDestinationProfile)
				err := controller.SeedDeadWorkerMoveHold(ctx, ctl, &admission, &operation, &executor)
				if err == nil || string(read("start")) != "x\n" {
					return nil, fmt.Errorf("expected launch failure after installation, got %v", err)
				}
			}
			return daemonLifecycleResultDone{}, nil
		})
	parkedMust(t, err)
	defer started.acceptance.Close()
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	if _, err := waitLifecycleOutcome(ctx, started.result); err != nil {
		t.Fatalf("checkpoint work failed: %v; commands: %s", err, read("log"))
	}
	if calls.Load() != 1 {
		t.Errorf("checkpoint work ran %d times, want once", calls.Load())
	}
	reason := targets.ErrContainerNeedsRecovery.Error()
	if mode == "transient" {
		reason = "temporary probe failure"
		if string(read("changes")) != "stop\nstart\nupload\ninstall\n" || !bytes.Equal(read("hel"), data) {
			t.Errorf("expected Suspend recovery, one in-place install and launch: %s", read("log"))
		}
	}
	if log := logs.String(); !strings.Contains(log, `level=WARN msg="checkpoint worker preparation did not stage a binary; installing under worker permit if needed"`) || !strings.Contains(log, reason) {
		t.Errorf("missing preparation warning for %s: %s", reason, log)
	}
}

// An uncertain source stop keeps the Move active. The next attempt needs
// the first failure and any pending cancellation to decide how to settle it.
func TestFailedSourceStopRecoverySettlesMoveAndKeepsCancellation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	pinUploadedWorker(t)
	const id = core.LatchRelaySession
	ctl, dir := stalePodmanSource(t, "move-failed")
	session := ctl.State.Sessions.GetMut(id)
	session.State = core.SessionStateClosing
	fencedSaveSession(t, session)
	operation := controller.SourceRecoveryOperation(session)
	operation.CancellationRequested = true
	fencedSaveMove(t, &operation)
	state := testRuntimeStateLoadingTheStore(t)
	// The daemon's own recovery lifecycle for an unfinished cross-target Move
	// (recoverMoves), without the automatic retry that follows it.
	start := lifecycleStartRequest("", nil, nil)
	start.origin = core.LifecycleOriginAutomatic
	start.phase = lifecyclePhaseExecuting{}
	start.moveOperationID = &operation.OperationID
	start.checkpointWorker = true
	var recovered atomic.Int32
	started, err := state.admitPreparedLifecycle(t.Context(), id, lifecycleKindMove, start, nil,
		func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, admission core.SessionAdmission) (daemonLifecycleResult, error) {
			outcome, err := state.runMoveControllerWork(ctx, sessionID, control,
				func(ctx context.Context, loaded controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
					recovered.Add(1)
					return loaded.RecoverMoveManagedControlled(ctx, &admission, operation, executor, manager, state.moveWorker(&loaded, sessionID, operation.OperationID, control, nil))
				})
			if err != nil {
				return nil, err
			}
			return daemonLifecycleResultMove{value: outcome}, nil
		})
	fencedMustNoError(t, "admit the Move recovery", err)
	defer started.acceptance.Close()
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	result, err := waitLifecycleOutcome(ctx, started.result)
	if recovered.Load() != 1 {
		t.Fatalf("the Move recovery ran %d times (result %#v, error %v), want once", recovered.Load(), result, err)
	}
	moved, isMove := result.(daemonLifecycleResultMove)
	if err != nil || !isMove || moved.value.Outcome != "interrupted" || moved.value.Error == nil {
		t.Fatalf("the recovery ended with %#v, error %v, want an interrupted Move with a recovery error", result, err)
	}

	saved := fencedMustLoadMove(t)
	if saved.OperationID != operation.OperationID {
		t.Fatalf("the saved Move is %q, want %q", saved.OperationID, operation.OperationID)
	}
	if saved.Error == nil || *saved.Error == "" || *saved.Error != *moved.value.Error {
		t.Errorf("the Move did not persist the reported recovery error %q", *moved.value.Error)
	}
	if !saved.CancellationRequested {
		t.Error("the requested cancellation was dropped while the stop is uncertain")
	}
	if !saved.IsActive() {
		t.Errorf("the Move was settled as %v although the source stop is uncertain", saved.Phase)
	}
	durable, err := store.ReadDurableSessionRecord(id)
	fencedMustNoError(t, "read the durable session", err)
	if durable == nil || durable.State != core.SessionStateClosing {
		t.Errorf("the session left Closing although the stop is uncertain: %+v", durable)
	}
	if parkedFileExists(filepath.Join(dir, "changes")) {
		t.Error("failed Move recovery changed the stale container")
	}
}
