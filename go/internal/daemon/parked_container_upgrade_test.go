//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// An upgrade wakes a parked session before it records anything, so a wake that
// fails leaves no upgrade that would withdraw Restart and a second upgrade. A
// confirmation that no longer matches the container wakes nothing. Until the
// upgrade is accepted, a daemon handoff ends the request whatever it waits for:
// a stalled engine, a fence of the host, or the wake's launch.
func TestParkedContainerUpgrade(t *testing.T) {
	for _, mode := range []string{"parked-running", "parked-stopped", "parked-broken", "parked-stale", "parked-stalled", "parked-fenced", "parked-launching", "parked-settings"} {
		t.Run(mode, func(t *testing.T) { checkParkedContainerUpgrade(t, mode) })
	}
}

func checkParkedContainerUpgrade(t *testing.T, mode string) {
	if !startupPromptTestStore(t) {
		return
	}
	const id = core.LatchRelaySession
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	exists := func(name string) bool { _, err := os.Stat(path(name)); return err == nil }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, value string) { t.Helper(); must(os.WriteFile(path(name), []byte(value), 0700)) }
	write("source", "worker"+string(core.WorkerBuildStamp()))
	must(os.Symlink(path("source"), path("hel")))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementPortableLinux}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: path("source")}},
	}})
	name := targets.ContainerUpgradeTestPlan(id).Name
	t.Setenv("MJ_TEST_REMOTE", dir)
	t.Setenv("MJ_TEST_ID", id)
	t.Setenv("MJ_TEST_NAME", name)
	t.Setenv("MJ_TEST_MODE", mode)
	t.Setenv("MJ_TEST_BUILD", core.WorkerBuildID())
	t.Setenv("MJ_TEST_RELAY", fmt.Sprintf(`%s | {
	IFS= read -r hello
	printf '%%s\n' "$hello" | sed 's/"relay_version":/"worker_build":"%s","relay_version":/'
	cat
}`, controller.LatchRelayProxyCommand(filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")), core.WorkerBuildID()))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	podman, err := os.ReadFile("testdata/container-upgrade.sh")
	must(err)
	write("podman", string(podman))
	write("release", "") // Uploads are not what this test orders.
	if slices.Contains([]string{"parked-stopped", "parked-stale", "parked-stalled", "parked-settings"}, mode) {
		write("killed", "")
	}
	ctl, channels, handle := controller.CloseCutControllerPlaced(t, ctx, core.SessionStateParked, false, func(session *core.SessionRecord, config *core.Config) {
		session.Target = core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "workspace"}}
		session.NoProjectMemory = true
		var container core.ContainerTemplate
		must(json.Unmarshal([]byte("{}"), &container))
		container.Image = "target"
		template := core.TargetTemplateLocalPodman{ContainerTemplate: container}
		config.Targets["podman"] = template
		session.TargetTemplateID = "podman"
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &runtime
	})
	controller.WaitUntilTheActorServesAgain(ctx, handle)
	must(ctl.Config.Save())
	channels.Updates.Wake.Close()
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	state := moveTestRuntime(t, ctl, channels.Control)
	defer func() {
		// Nothing the fake engine holds may outlive the test.
		for _, latch := range []string{"unstall", "resume", "continue"} {
			write(latch, "")
		}
		startupTestWaitUntil(t, daemonTestWait, "end", func() bool { return !fencedLifecycleRunning(state, id) })
		if t.Failed() {
			log, _ := os.ReadFile(path("log"))
			t.Logf("%s", log)
		}
	}()
	noUpgrade := func() {
		t.Helper()
		saved, err := store.LoadSessionRestart(id)
		must(err)
		if saved != nil {
			t.Fatalf("an upgrade is recorded: %+v", saved)
		}
	}

	// Nothing can run in a stopped container, so its preview cannot check tar.
	selection, err := state.PreviewContainerUpgrade(ctx, id)
	must(err)
	if mode == "parked-stale" {
		template := ctl.Config.Targets["podman"].(core.TargetTemplateLocalPodman)
		template.ContainerTemplate.Image = "newer"
		ctl.Config.Targets["podman"] = template
		must(ctl.Config.Save())
	}
	// engineStalls returns once an inspection hangs, and engineStopped once that
	// command is gone.
	var engine int
	engineStalls := func() {
		t.Helper()
		startupTestWaitUntil(t, daemonTestWait, "the stalled inspection", func() bool { return exists("stalled") })
		pid, err := os.ReadFile(path("stalled"))
		must(err)
		engine, err = strconv.Atoi(strings.TrimSpace(string(pid)))
		must(err)
		must(os.Remove(path("stalled")))
	}
	engineStopped := func() {
		t.Helper()
		startupTestWaitUntil(t, daemonTestWait, "the end of the stalled inspection", func() bool {
			return errors.Is(syscall.Kill(engine, 0), syscall.ESRCH)
		})
	}
	if mode == "parked-stalled" {
		write("stall", "")
		reading, leave := context.WithCancel(ctx)
		defer leave()
		left := make(chan error, 1)
		go func() {
			_, err := state.PreviewContainerUpgrade(reading, id)
			left <- err
		}()
		engineStalls()
		if held := core.UpgradeActiveLabels(); len(held) != 0 {
			t.Errorf("a stalled preview holds a handoff: %v", held)
		}
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Fatalf("the abandoned preview answered %v", err)
		}
		engineStopped()
	}
	if mode == "parked-settings" {
		selection.Settings = &core.ContainerSettingsChange{}
	}
	if mode == "parked-fenced" {
		_, release, ok := state.reserveFenceGroup([]string{id})
		if !ok {
			t.Fatal("the session could not be fenced")
		}
		defer release()
	}
	commands, err := os.ReadFile(path("log"))
	must(err)
	done := make(chan error, 1)
	go func() {
		done <- state.UpgradeContainer(ctx, core.ContainerUpgradeRequest{Selection: selection, AcknowledgeWritableLayerLoss: true})
	}()
	const handoff = "a daemon upgrade handoff is waiting"
	upgrade := core.UpgradeGate()
	reached := map[string]func(){
		"parked-stalled": engineStalls,
		"parked-fenced": func() {
			startupTestWaitUntil(t, daemonTestWait, "the wait for the fence", func() bool { return state.sessionInputRouting(id) })
		},
		"parked-launching": func() {
			startupTestWaitUntil(t, daemonTestWait, "the wake", func() bool { return exists("waking") })
		},
	}[mode]
	if reached != nil {
		reached()
		upgrade.BeginDraining()
		defer upgrade.ExpireDrainForTest()
	}
	if refusal := map[string]string{
		"parked-broken":    "no space left on device",
		"parked-stale":     "refresh the upgrade preview",
		"parked-stalled":   handoff,
		"parked-fenced":    handoff,
		"parked-launching": handoff,
		"parked-settings":  "review settings again",
	}[mode]; refusal != "" {
		if err := <-done; err == nil || !strings.Contains(err.Error(), refusal) {
			t.Fatalf("the upgrade answered %v, want %q", err, refusal)
		} else if isUpgradeHandoffRefusal(err) != (refusal == handoff) {
			t.Fatalf("the upgrade answered %v, a handoff refusal: %v", err, refusal != handoff)
		}
		if mode == "parked-stalled" {
			engineStopped()
			if held := core.UpgradeActiveLabels(); len(held) != 0 {
				t.Errorf("the refused upgrade holds a handoff: %v", held)
			}
		}
		noUpgrade()
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		if record.State != core.SessionStateParked || exists("started") || exists("replaced") {
			t.Fatalf("the refused upgrade left the session %s, container started %v", record.State, exists("started"))
		}
		if after, _ := os.ReadFile(path("log")); mode == "parked-fenced" && string(after) != string(commands) {
			t.Errorf("the fenced upgrade went on after the handoff: %s", after[len(commands):])
		}
		if mode == "parked-launching" {
			// The wake outlives the request. It waits for the handoff to give up.
			write("resume", "")
			must(upgrade.WaitForResumableWaiterForTest(ctx))
			if exists("start") {
				t.Fatal("the wake launched during the handoff")
			}
			upgrade.ExpireDrainForTest()
			write("continue", "")
			startupTestWaitUntil(t, daemonTestWait, "the wake's end", func() bool { return !fencedLifecycleRunning(state, id) })
			noUpgrade()
			record, err := store.ReadDurableSessionRecord(id)
			must(err)
			if record.State != core.SessionStateRunning || exists("replaced") {
				t.Fatalf("the wake left the session %s, container replaced %v", record.State, exists("replaced"))
			}
		}
		return
	}
	startupTestWaitUntil(t, daemonTestWait, "the wake's launch", func() bool { return exists("start") || len(done) != 0 })
	if len(done) != 0 {
		t.Fatalf("the upgrade answered before the wake: %v", <-done)
	}
	noUpgrade()
	if !state.sessionInputRouting(id) {
		t.Error("the woken session may park before its upgrade is accepted")
	}
	if (mode == "parked-stopped") != exists("started") {
		t.Errorf("container started: %v", exists("started"))
	}
	write("continue", "")
	must(<-done)
	if state.sessionInputRouting(id) {
		t.Error("the accepted upgrade still forbids parking")
	}
	startupTestWaitUntil(t, daemonTestWait, "the upgrade", func() bool { return !fencedLifecycleRunning(state, id) })
	noUpgrade()
	record, err := store.ReadDurableSessionRecord(id)
	must(err)
	if starts, _ := os.ReadFile(path("start")); record.State != core.SessionStateRunning || !exists("replaced") || string(starts) != "x\nx\n" {
		t.Fatalf("session %s, replaced %v, worker starts %q", record.State, exists("replaced"), starts)
	}
}
