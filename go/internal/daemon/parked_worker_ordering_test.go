//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Hard-won: #1991: uploading a parked worker held foreground admission.
// Hard-won: #2340: Restart of a parked session waited for a worker it does not have.
func TestParkedWorkerUpload(t *testing.T) {
	checkWorkerUploads(t, []string{"wake", "preempt", "drain", "restart", "restart-drain"})
}

// Hard-won: #1991: Resume uploaded a retained worker under foreground admission.
func TestResumeRepairWorkerUpload(t *testing.T) {
	checkWorkerUploads(t, []string{"resume", "resume-cancel", "resume-drain", "resume-refused", "resume-live", "resume-missing"})
}

func checkWorkerUploads(t *testing.T, modes []string) {
	t.Helper()
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	// The SSH transport compresses stdin. Keep the upload larger than a pipe.
	data := make([]byte, 128<<10)
	_, err := rand.Read(data)
	fencedMustNoError(t, "worker fixture", err)
	data = append(data, core.WorkerBuildStamp()...)
	source := filepath.Join(t.TempDir(), "source")
	fencedMustNoError(t, "write worker", os.WriteFile(source, data, 0600))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementPortableLinux}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) { checkWorkerUpload(t, mode, data) })
	}
}

func checkWorkerUpload(t *testing.T, mode string, data []byte) {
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
	if err := os.MkdirAll(path(root), 0700); err != nil {
		t.Fatal(err)
	}
	write(root+"/hel", []byte("stale"))
	t.Setenv("MJ_TEST_REMOTE", dir)
	t.Setenv("MJ_TEST_ID", id)
	fencedMustNoError(t, "remote platform", os.WriteFile(path("uname"), []byte("#!/bin/sh\necho Linux x86_64\n"), 0700))
	installWindowsOrderingSSH(t, dir, `#!/bin/sh
export HOME="$MJ_TEST_REMOTE"
cd "$HOME" || exit 1
for command do :; done
echo "$command" >> log
case "$command" in
 *checkout-partial*) if [ -d ".local/share/hel/workers/$MJ_TEST_ID" ]; then echo present >> probes; else echo absent >> probes; fi; exec sh -c "$command";;
 *proxy*--root*) echo x >> reconnect; exit 1;;
 *mj-upload*) step=upload;;
 *mj-worker-promote*) step=promote;;
 *) exec sh -c "$command";;
esac
echo x >> "$step"
while [ ! -f "$step.release" ]; do sleep .02; done
if [ -f teardown ]; then echo MJOLNIR-SSH-SESSION-STARTED; exit 1; fi
if [ "$step" = upload ]; then
 exec sh -c "$command"
else
 # End the lifecycle here, before it attempts to boot the fixture.
 echo MJOLNIR-SSH-SESSION-STARTED
 exit 1
fi
`)
	ctl := fencedRecordedSource(t)
	ctl.Config.Bundles["project"] = store.LocalBundle(dir)
	home := path(controller.InPlaceSourceProfile)
	fencedMustNoError(t, "profile", os.MkdirAll(home, 0700))
	ctl.Config.Profiles[controller.InPlaceSourceProfile] = core.NewHarnessProfile(core.HarnessKindCodex, home)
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
	s.State = core.SessionStateParked
	if resume {
		s.State = core.SessionStateError
		s.NativeSessionID = nil
		fencedMustNoError(t, "workspace", os.MkdirAll(path(".local/share/hel/workspaces/"+id+"/project"), 0700))
		fencedMustNoError(t, "stale executable", os.Chmod(path(root+"/hel"), 0700))
		if mode == "resume-missing" {
			fencedMustNoError(t, "remove root", os.RemoveAll(path(root)))
		} else if mode == "resume-live" {
			write(root+"/hel", []byte("#!/bin/sh\necho alive\n"))
		} else {
			write(root+"/hel", []byte("#!/bin/sh\necho dead\n"))
		}
	}
	s.NoProjectMemory = true
	fencedSaveSession(t, s)
	state := testRuntimeStateLoadingTheStore(t)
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
		review, err := gate.ReserveWhenIdle(t.Context(), id)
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
	if resume {
		request := client.ResumeSessionRequest{SessionID: id, WorkspaceID: s.WorkspaceID, ProfileID: s.LastProfile, TargetTemplateID: s.TargetTemplateID}
		if mode == "resume-refused" {
			request.ProfileID = "changed"
		}
		started, err := state.startResumeSession(t.Context(), request, NewLifecycleControl())
		fencedMustNoError(t, "start resume", err)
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
	if mode == "resume-live" || mode == "resume-refused" {
		if mode == "resume-live" {
			wait("reconnect")
			fencedMustNoError(t, "cancel live observation", state.CancelLifecycleWithIntent(t.Context(), id))
		}
		select {
		case err := <-done:
			if err == nil || (mode == "resume-refused" && !strings.Contains(err.Error(), "current profile")) || len(read("upload")) != 0 {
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
	wait("upload")
	if labels, active := gate.ForegroundReservationLabels(id), core.UpgradeGate().ActiveLabels(); len(labels) != 0 || len(active) != 0 {
		t.Fatalf("upload held foreground %v, upgrade %v", labels, active)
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
		case "resume-cancel":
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
