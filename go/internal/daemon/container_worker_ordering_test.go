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

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Hard-won: #1991: the replacement uploaded a worker after stopping the source.
func TestContainerWorkerUpload(t *testing.T) {
	for _, mode := range []string{"custom", "release-image", "development-image", "no-host-worker", "architecture", "missing-worker", "committed", "committed-stopped", "committed-upload-error", "recovered", "recover-cold", "cancel", "fail", "drain", "config", "restored-link", "no-tools", "no-sh", "no-uname", "old-path", "empty-path", "committed-image-without-uname", "committed-image-without-tar", "committed-missing-bind", "source-replaced", "cold-source-probe", "cold-source-stop"} {
		// The isolated child's filter matches suffixes, so no mode may end with another.
		t.Run(mode, func(t *testing.T) { checkContainerWorkerUpload(t, mode) })
	}
}

func checkContainerWorkerUpload(t *testing.T, mode string) {
	if !startupPromptTestStore(t) {
		return
	}
	// The source's own worker lacks one control command, and the host store has
	// no copy of this build, so serving that command takes a transfer. The
	// replacement's image carries the worker and needs none.
	coldSource := strings.HasPrefix(mode, "cold-source-")
	if mode == "release-image" || mode == "missing-worker" || coldSource {
		build := fmt.Sprintf("%s+%040x", core.PackageVersion, 0)
		core.Install(core.BuildIdentity{BuildID: build, WorkerBuildID: build, ReleaseImageCarriesWorker: true})
	}
	const id = core.LatchRelaySession
	// A retained root with an unusable worker needs a liveness probe before
	// restore. Recovery starts without the previous daemon's private pin.
	cold := mode == "recover-cold"
	recovered := mode == "recovered" || mode == "restored-link" || cold
	wantProbes := map[string]string{
		"architecture":  "pin 78 direct",
		"release-image": "78 pin direct",
		"recover-cold":  "78 pin 78 direct",
		// The source's control, which a replacement with an image worker does not repeat.
		"cold-source-probe": "78 pin 78 direct",
		"cold-source-stop":  "78 pin 78 direct",
	}[mode]
	if wantProbes != "" && !coldSource {
		t.Setenv("MJ_TEST_RETAINED_ROOT", "1")
	}
	// The previous daemon stopped after the commit. The source still exists.
	committed := strings.HasPrefix(mode, "committed")
	// The replacement lacks the worker that its image reported.
	late := mode == "missing-worker"
	uploads := mode != "release-image" && mode != "no-host-worker" && mode != "restored-link"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	data := make([]byte, 128<<10)
	_, err := rand.Read(data)
	must(err)
	data = append(data, core.WorkerBuildStamp()...)
	must(os.WriteFile(path("source"), data, 0600))
	must(os.Symlink(path("source"), path("hel")))
	must(os.Mkdir(path("image"), 0700)) // The new image's own PATH.
	if mode == "old-path" {             // The replacement does not search that PATH.
		for _, name := range []string{"tar", "flock", "mkdir"} {
			must(os.WriteFile(filepath.Join(path("image"), name), []byte("#!/bin/sh\n"), 0700))
		}
	}
	var source workerstaging.WorkerBinaryAvailability = workerstaging.WorkerBinaryAvailabilityLocal{Path: path("source")}
	if mode == "no-host-worker" { // A download that cannot succeed.
		source = workerstaging.WorkerBinaryAvailabilityRemote{URL: "http://127.0.0.1:1/worker", SHA256: strings.Repeat("a", 64), Triple: "x86_64-unknown-linux-musl"}
	}
	arch := "x86_64"
	if mode == "architecture" { // The source still runs x86_64.
		arch = "aarch64"
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: arch, Requirement: workerstaging.WorkerBinaryRequirementPortableLinux}: {Availability: source},
	}})
	plan := targets.ContainerUpgradeTestPlan(id)
	oldPath := map[string]string{"old-path": "PATH=/old/bin:/old/sbin", "empty-path": "PATH="}[mode]
	if oldPath != "" || mode == "committed-missing-bind" {
		saved, err := json.Marshal(plan)
		must(err)
		var fields map[string]any
		must(json.Unmarshal(saved, &fields))
		if oldPath != "" { // The replacement takes over the old container's environment.
			fields["environment"] = []string{oldPath}
		} else { // The engine finds this bind's source gone when it starts the replacement.
			fields["mounts"] = append(fields["mounts"].([]any), map[string]any{"kind": "bind", "source": "/missing/bind", "destination": "/data", "writable": true})
		}
		saved, err = json.Marshal(fields)
		must(err)
		must(json.Unmarshal(saved, &plan))
	}
	t.Setenv("MJ_TEST_REMOTE", dir)
	t.Setenv("MJ_TEST_ID", id)
	t.Setenv("MJ_TEST_NAME", plan.Name)
	t.Setenv("MJ_TEST_MODE", mode)
	t.Setenv("MJ_TEST_BUILD", core.WorkerBuildID())
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	engine, err := os.ReadFile("testdata/container-upgrade.sh")
	must(err)
	core.InstallScriptOnlyFake(dir, "podman", string(engine))
	ctl, channels, handle := controller.CloseCutControllerPlaced(t, ctx, core.SessionStateRunning, false, func(session *core.SessionRecord, config *core.Config) {
		session.Target = core.TargetLocatorLocalPodman{ContainerID: plan.Name, WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: plan.Name + "-workspace"}}
		var container core.ContainerTemplate
		must(json.Unmarshal([]byte("{}"), &container))
		container.Image = plan.TargetImage
		template := core.TargetTemplateLocalPodman{ContainerTemplate: container}
		config.Targets["podman"] = template
		session.TargetTemplateID = "podman"
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &runtime
	})
	controller.WaitUntilTheActorServesAgain(ctx, handle)
	must(ctl.Config.Save())
	gate := channels.Control.SessionGate
	// No daemon update reader runs in this fixture.
	channels.Updates.Wake.Close()
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	state := moveTestRuntime(t, ctl, channels.Control)
	write := func(name string, value string) { t.Helper(); must(os.WriteFile(path(name), []byte(value), 0600)) }
	if recovered {
		write("replaced", plan.OperationID)
		if mode == "recovered" || cold {
			must(os.Remove(path("hel")))
		}
		if cold {
			// The digest matches, but the installed worker cannot execute.
			must(os.WriteFile(path("hel"), data, 0600))
		}
	}
	if mode == "committed-stopped" {
		write("killed", "")
	}
	_, err = store.BeginContainerUpgrade(id, plan.OperationID, new(atomic.Bool), plan, nil)
	must(err)
	if recovered || committed {
		commit, err := store.TryCommitContainerUpgrade(id, plan.OperationID, nil)
		must(err)
		if !commit.IsCommitted() {
			t.Fatal("commit refused")
		}
		intents, err := store.LoadSessionRestarts()
		must(err)
		_, err = state.recoverRestarts(ctx, intents)
		must(err)
	} else {
		must(state.UpgradeContainer(ctx, core.ContainerUpgradeRequest{Selection: plan.Preview(id), AcknowledgeWritableLayerLoss: true}))
	}
	exists := func(name string) bool { _, err := os.Stat(path(name)); return err == nil }
	defer func() {
		if attempted, err := os.ReadFile(path("forbidden")); err == nil {
			t.Errorf("forbidden post-stop worker staging: %s", attempted)
		}
		if t.Failed() {
			log, _ := os.ReadFile(path("log"))
			t.Logf("%s %v", log, resumeNoticeTexts(state))
		}
	}()
	defer func() { _ = os.WriteFile(path("release"), nil, 0600); _ = os.WriteFile(path("continue"), nil, 0600) }()
	wait := func(name string) {
		t.Helper()
		startupTestWaitUntil(t, daemonTestWait, name, func() bool { return exists(name) || !fencedLifecycleRunning(state, id) })
		if !exists(name) {
			t.Fatalf("missing %s", name)
		}
	}
	checkUpload := func() {
		t.Helper()
		wait("upload")
		if labels := gate.ForegroundReservationLabels(id); len(labels) != 0 || (exists("killed") || exists("stopped")) != late {
			t.Fatalf("upload under foreground %v source killed %v", labels, exists("killed"))
		}
		waitForCommandWithoutHandoffAdmission(t)
		saved, err := store.LoadSessionRestart(id)
		must(err)
		if saved == nil || saved.OperationID != plan.OperationID || (saved.Phase == store.SessionRestartPhaseRecreatingContainer) != (recovered || late || committed || mode == "cold-source-stop") || saved.ContainerUpgrade.ControlStateRestored != (recovered && !cold || late) {
			t.Fatalf("wrong intent during upload: %+v", saved)
		}
	}
	missing := map[string]string{"no-tools": "tar, flock, mkdir", "no-sh": "sh", "no-uname": "uname", "old-path": "tar, flock, mkdir", "empty-path": "tar, flock, mkdir", "committed-image-without-uname": "uname"}[mode]
	if missing != "" || mode == "source-replaced" {
		startupTestWaitUntil(t, daemonTestWait, "refusal", func() bool { return !fencedLifecycleRunning(state, id) })
		guidance := "The new image " + plan.TargetImage + " must have a working copy of each of these commands on its PATH: " + missing + ". A command that exists only on one of the session's mounts is not enough. Cancel this upgrade, add the commands to the image, then upgrade again"
		switch {
		case mode == "source-replaced":
			guidance = "The original container or its workspace is unavailable, so Mjolnir could not upgrade it. Cancel this upgrade"
			// Preparation found the replacement under the source's name, and
			// must not stage a worker into it before the upgrade commits.
			log, err := os.ReadFile(path("log"))
			must(err)
			inspections := 0
			for _, line := range strings.Split(string(log), "\n") {
				if strings.HasPrefix(line, "container inspect ") {
					inspections++
				} else if inspections > 1 && strings.HasPrefix(line, "exec ") {
					t.Errorf("ran in the container that replaced the source: %s", line)
				}
			}
		case committed:
			guidance = "In the new image " + plan.TargetImage + ", Mjolnir found no working copy of these commands: " + missing + ". This upgrade is already committed, so it cannot be cancelled, and a retry uses the same image. The session's storage was kept. To end the upgrade, copy the files you need and destroy the session"
		case mode == "old-path":
			guidance = "The new image " + plan.TargetImage + " must have a working copy of each of these commands: " + missing + ". The replacement keeps the PATH of the session's current container, so Mjolnir looks for them only in these directories of the image: /old/bin:/old/sbin. A command that exists only on one of the session's mounts is not enough. Cancel this upgrade, add the commands to the image in one of those directories, then upgrade again"
		case mode == "empty-path":
			guidance = "The replacement keeps the PATH of the session's current container, which is empty, so it cannot find these commands in the new image " + plan.TargetImage + ": " + missing + ". Cancel this upgrade to keep the current container, or create a new session to use the image"
		}
		reference := withOwner(state, func(owner *runtimeStateOwner) string { return owner.lifecycle[id].operationID })
		completion, err := state.waitSessionLifecycle(ctx, client.LifecycleReceipt{SessionID: id, OperationID: reference})
		must(err)
		// Each refusal names its own next step, so no retry advice follows it.
		guidance += "."
		want := client.LifecycleCompletionLifecycleFailed{Detail: core.ContainerUpgradeFailurePrefix + ": " + guidance + " Reference " + reference + "."}
		if completion != want {
			t.Errorf("got %+v, want %+v", completion, want)
		}
		if exists("upload") || exists("stopped") || exists("killed") || exists("replaced") {
			t.Error("source disturbed")
		}
		// The guidance to cancel must be possible exactly when it is given.
		cancelled := state.CancelContainerUpgrade(ctx, id)
		saved, err := store.LoadSessionRestart(id)
		must(err)
		if (cancelled == nil) == committed || (saved != nil) != committed {
			t.Errorf("cancel: %v, intent %+v", cancelled, saved)
		}
		return
	}
	if uploads {
		checkUpload()
		switch mode {
		case "config":
			must(os.WriteFile(core.ConfigPath(), []byte("not = [toml"), 0600))
		case "cancel":
			must(state.CancelContainerUpgrade(ctx, id))
		case "drain":
			upgrade := core.UpgradeGate()
			upgrade.BeginDraining()
			defer upgrade.ExpireDrainForTest()
			timeout, stop := context.WithTimeout(ctx, daemonTestWait)
			defer stop()
			must(upgrade.WaitForResumableWaiterForTest(timeout))
			must(os.Remove(path("upload")))
			upgrade.ExpireDrainForTest()
			checkUpload()
		}
	}
	write("release", "")
	if mode == "committed-missing-bind" {
		write("continue", "")
		startupTestWaitUntil(t, daemonTestWait, "refusal", func() bool { return !fencedLifecycleRunning(state, id) })
		reference := withOwner(state, func(owner *runtimeStateOwner) string { return owner.lifecycle[id].operationID })
		completion, err := state.waitSessionLifecycle(ctx, client.LifecycleReceipt{SessionID: id, OperationID: reference})
		must(err)
		// The refusal names its own retry, so the published text does not repeat it.
		want := client.LifecycleCompletionLifecycleFailed{Detail: core.ContainerUpgradeFailurePrefix + ": The bind source for /data is missing. Recreate the source to retry this replacement, or remove the mount before the next container creation. Reference " + reference + "."}
		if completion != want {
			t.Errorf("got %+v, want %+v", completion, want)
		}
		saved, err := store.LoadSessionRestart(id)
		must(err)
		if saved == nil || saved.Phase != store.SessionRestartPhaseRecreatingContainer {
			t.Errorf("the committed upgrade must stay to be retried: %+v", saved)
		}
		return
	}
	aborted := mode == "cancel" || mode == "fail" || mode == "committed-upload-error"
	if !aborted && mode != "restored-link" {
		wait("promote")
		if wantProbes != "" {
			events, err := os.ReadFile(path("probes"))
			must(err)
			if strings.TrimSpace(string(events)) != wantProbes {
				t.Fatalf("replacement liveness before promotion = %q, want %q", events, wantProbes)
			}
		}
		if len(gate.ForegroundReservationLabels(id)) == 0 {
			t.Fatal("promotion without foreground admission")
		}
		if mode == "config" {
			// The shared launch checks still read the current config after promotion.
			must(ctl.Config.Save())
		}
		write("continue", "")
	}
	startupTestWaitUntil(t, daemonTestWait, "end", func() bool { return !fencedLifecycleRunning(state, id) })
	saved, err := store.LoadSessionRestart(id)
	must(err)
	if aborted {
		if exists("stopped") || exists("killed") || exists("promote") || exists("replaced") || exists("start") {
			t.Fatal("source disturbed")
		}
		phase := store.SessionRestartPhaseStopping
		if committed {
			phase = store.SessionRestartPhaseRecreatingContainer
		}
		if mode == "cancel" && saved != nil || mode != "cancel" && (saved == nil || saved.Phase != phase) {
			t.Fatalf("unexpected intent %+v", saved)
		}
		return
	}
	count := func(name string, want int) {
		t.Helper()
		data, err := os.ReadFile(path(name))
		if !os.IsNotExist(err) {
			must(err)
		}
		if bytes.Count(data, []byte("x")) != want {
			t.Errorf("%s: %q, want %d", name, data, want)
		}
	}
	if coldSource {
		count("stops", 1) // The status 78 stop ran nothing, and the effectful one is not replayed.
		if link, err := os.Readlink(path("hel")); err != nil || link != "source" {
			t.Errorf("the replacement's worker is %q (%v), not its image's", link, err)
		}
	}
	if uploads {
		count("upload", 1)
	} else {
		count("upload", 0)
	}
	if mode == "restored-link" {
		count("promote", 0)
	} else {
		count("promote", 1)
	}
	if recovered {
		count("replace", 0)
	} else {
		count("replace", 1)
	}
	if mode == "committed-stopped" && !exists("started") {
		t.Error("the stopped source was not started for preparation")
	}
	count("restore", 1)
	count("start", 1)
	if uploads && !coldSource {
		info, err := os.Lstat(path("hel"))
		must(err)
		installed, err := os.ReadFile(path("hel"))
		must(err)
		if !info.Mode().IsRegular() || !bytes.Equal(installed, data) {
			t.Fatal("replacement did not start from the host file")
		}
	}
}
