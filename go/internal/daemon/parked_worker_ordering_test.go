//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Hard-won: #1991: uploading a parked worker held foreground admission.
func TestParkedWorkerUpload(t *testing.T) {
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
	for _, mode := range []string{"wake", "preempt", "move", "drain"} {
		t.Run(mode, func(t *testing.T) { checkParkedUpload(t, mode, data) })
	}
}

func checkParkedUpload(t *testing.T, mode string, data []byte) {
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
	fencedMustNoError(t, "remote platform", os.WriteFile(path("uname"), []byte("#!/bin/sh\necho Linux x86_64\n"), 0700))
	installWindowsOrderingSSH(t, dir, `#!/bin/sh
export HOME="$MJ_TEST_REMOTE"
cd "$HOME" || exit 1
for command do :; done
echo "$command" >> log
case "$command" in
 *mj-upload*) step=upload;;
 *mj-worker-promote*) step=promote;;
 *) exec sh -c "$command";;
esac
echo x >> "$step"
while [ ! -f "$step.release" ]; do sleep .02; done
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
	for _, key := range []string{controller.InPlaceSourceProfile, controller.InPlaceDestinationProfile} {
		home := path(key)
		fencedMustNoError(t, "profile", os.MkdirAll(home, 0700))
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
	s.State = core.SessionStateParked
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
	if mode == "move" || mode == "drain" {
		op := controller.InPlaceOperation(&ctl, controller.InPlaceDestinationProfile)
		fencedSaveMove(t, &op)
		_, err := state.recoverMoves(t.Context(), []core.MoveOperation{op}, nil, nil)
		fencedMustNoError(t, "recover", err)
	} else {
		go func() { done <- state.UnparkSession(t.Context(), id) }()
	}
	read := func(name string) []byte { b, _ := os.ReadFile(path(name)); return b }
	defer func() {
		write("upload.release", nil)
		write("promote.release", nil)
		pollDaemonTest(t, daemonTestWait, "lifecycle finish", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool { _, ok := owner.lifecycle[id]; return !ok })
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
	if mode == "drain" {
		// An abandoned handoff must not leave the accepted Move without an owner.
		wait("upload")
		core.UpgradeGate().BeginDraining()
		defer core.UpgradeGate().ExpireDrainForTest()
		pollDaemonTest(t, daemonTestWait, "drained upload stops", func() bool { return !gate.IsBusy(id) })
		fencedMustNoError(t, "clear drained upload", os.Remove(path("upload")))
		core.UpgradeGate().ExpireDrainForTest()
	}
	wait("upload")
	if labels, active := gate.ForegroundReservationLabels(id), core.UpgradeGate().ActiveLabels(); len(labels) != 0 || len(active) != 0 {
		t.Fatalf("upload held foreground %v, upgrade %v", labels, active)
	}
	write("upload.release", nil)
	wait("promote")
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
