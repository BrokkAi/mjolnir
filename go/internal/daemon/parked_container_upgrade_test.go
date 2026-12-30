//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// An upgrade wakes a parked session before it records anything, so a wake that
// fails leaves no upgrade that would withdraw Restart and a second upgrade. A
// confirmation that no longer matches the container wakes nothing. Until the
// upgrade is accepted, a daemon handoff ends the request whatever it waits for:
// a stalled engine, a fence of the host, or the wake's launch. The
// parked-settings modes confirm new container settings instead of a new image.
// A preview the person has to act on (an image that pull_policy "never" keeps
// out, a container that is gone, or one borrowed from another session) is a
// refusal their language words. A settings save that lands while the upgrade
// plans after the wake makes the upgrade's validated settings stale, so the
// upgrade is refused and leaves that save's settings and suggestions (#3097).
// An account hold blocks both preview and confirmation before the wake. A
// hold that appears once the upgrade is recorded does not stop it. A Resume
// or Restart of a parked session whose account is held is refused before the
// container starts.
func TestParkedContainerUpgrade(t *testing.T) {
	for _, mode := range []string{"parked-running", "parked-stopped", "parked-broken", "parked-stale", "parked-stalled", "parked-fenced", "parked-launching", "parked-moving", "parked-uncached", "parked-borrowed",
		"parked-resize-move-running", "parked-resize-move-parked", "parked-resize-move-stopped", "parked-resize-move-http",
		"parked-resize-move-config-explicit", "parked-resize-move-config-auto",
		"parked-resize-move-config-explicit-missing", "parked-resize-move-config-auto-missing",
		"parked-resize-move-config-disabled", "parked-resize-move-config-auto-disabled-missing",
		"parked-resize-move-web-cancel-foreground", "parked-resize-move-web-cancel-inspect", "parked-resize-move-web-cancel-missing",
		"parked-resize-move-web-committed", "parked-resize-move-web-missing", "parked-resize-move-web-removed-on-update", "parked-resize-move-web-drain",
		"parked-resize-move-direct-drain", "parked-resize-move-http-drain",
		"parked-resize-move-direct-missing", "parked-resize-move-http-missing",
		"parked-resize-move-direct-removed-on-update", "parked-resize-move-http-removed-on-update",
		"parked-resize-sample-gone", "parked-resize-sample-late-gone", "parked-resize-recover-sample-gone",
		"parked-resize-removed-on-update", "parked-resize-capacity", "parked-resize-sample-late", "parked-resize-recover-usage", "parked-resize-recover-ineligible",
		"parked-resize-recover-missing", "parked-resize-recover-error", "parked-resize-sample", "parked-resize-sample-drain", "parked-resize-sample-disconnect", "parked-resize-running", "parked-resize-parked", "parked-resize-overlap", "parked-resize-unsaved", "parked-resize-stopped", "parked-resize-error", "parked-resize-lost", "parked-resize-stalled", "parked-resize-missing", "parked-resize-drain", "parked-resize-disconnect", "parked-resize-shutdown", "parked-resize-unknown", "parked-resize-grow", "parked-resize-shrink", "parked-resize-absent", "parked-resize-overcommitted", "parked-resize-cpu", "parked-resize-disconnect-error", "parked-resize-disconnect-unsaved",
		"parked-settings", "parked-settings-late", "parked-settings-replaced", "parked-settings-gone", "parked-settings-oversized", "parked-settings-moving",
		"parked-settings-missing", "parked-settings-removed", "parked-settings-overlapped",
		"parked-resume-held", "parked-restart-held", "parked-held", "parked-settings-held", "parked-confirm-held", "parked-settings-confirm-held", "parked-held-after-recording"} {
		t.Run(mode, func(t *testing.T) { checkParkedContainerUpgrade(t, mode) })
	}
}

func checkParkedContainerUpgrade(t *testing.T, mode string) {
	// A closed process gate stays closed. Start the replacement with the
	// same database only after the draining daemon releases its writer.
	if mode == "parked-resize-drain" && os.Getenv("MJ_TEST_DURABLE_STARTUP") == "" {
		root := t.TempDir()
		for _, phase := range []string{"dispatch", "recover"} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).Env("MJ_TEST_DURABLE_STARTUP", "1").Env("MJ_TEST_RESIZE_PHASE", phase).IsolatedStore(root))
		}
		return
	}
	if !startupPromptTestStore(t) {
		return
	}
	const id = core.LatchRelaySession
	changesSettings, moving := strings.HasPrefix(mode, "parked-settings"), strings.HasSuffix(mode, "-moving")
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	dir := fakeUpgradeEngine(t, id, mode)
	path := func(name string) string { return filepath.Join(dir, name) }
	exists := func(name string) bool { _, err := os.Stat(path(name)); return err == nil }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, value string) { t.Helper(); must(os.WriteFile(path(name), []byte(value), 0700)) }
	if mode == "parked-resize-drain" && os.Getenv("MJ_TEST_RESIZE_PHASE") == "recover" {
		replacement := testRuntimeStateLoadingTheStore(t)
		write("unstall", "")
		must(replacement.recoverContainerResize(ctx, id))
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		snapshot := record.TargetRuntime.ContainerSettings
		want := core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 8 << 30}
		if snapshot.PendingResize != nil || !reflect.DeepEqual(snapshot.UnconfirmedResize, &want) || snapshot.ResourceAllocation != want || record.ResourceAllocation != want {
			t.Errorf("recovered desired %+v, snapshot %+v", record.ResourceAllocation, snapshot)
		}
		loaded, err := controller.ControllerLoad()
		must(err)
		next, err := loaded.PlanContainerResize(id, &core.ContainerSettingsChange{ResourceAllocation: container(4, 4<<30)})
		must(err)
		if next != nil {
			t.Error("a second live resize can race a late update after recovery")
		}
		log, err := os.ReadFile(path("log"))
		must(err)
		updates, err := os.ReadFile(path("updated"))
		must(err)
		if !strings.Contains(string(log), "container inspect source-container") || string(updates) != "x\n" {
			t.Errorf("expected inspection by immutable ID and one retry, got %s", log)
		}
		return
	}
	write("source", "worker"+string(core.WorkerBuildStamp()))
	must(os.Symlink(path("source"), path("hel")))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementPortableLinux}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: path("source")}},
	}})
	t.Setenv("MJ_TEST_RELAY", fmt.Sprintf(`%s | {
	IFS= read -r hello
	printf '%%s\n' "$hello" | sed 's/"relay_version":/"worker_build":"%s","relay_version":/'
	cat
}`, controller.LatchRelayProxyCommand(filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")), core.WorkerBuildID()))
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	write("release", "") // Uploads are not what this test orders.
	old := container(4, 4<<30)
	if mode == "parked-resize-grow" || mode == "parked-resize-capacity" {
		old = container(3, 8<<30)
	}
	sample := strings.HasPrefix(mode, "parked-resize-sample")
	configEdit := strings.HasPrefix(mode, "parked-resize-move-config-")
	if configEdit || mode == "parked-resize-cpu" || mode == "parked-resize-disconnect-error" {
		old = container(4, 8<<30)
	}
	lateSample := strings.HasPrefix(mode, "parked-resize-sample-late")
	if sample || mode == "parked-resize-recover-sample-gone" || mode == "parked-resize-recover-usage" || mode == "parked-resize-overcommitted" || mode == "parked-resize-shrink" {
		old = container(3, 16<<30)
	}
	strict := strings.HasPrefix(mode, "parked-resize-move-") || mode == "parked-resize-removed-on-update" || mode == "parked-resize-capacity" || sample || strings.HasPrefix(mode, "parked-resize-recover-") || slices.Contains([]string{"parked-resize-drain", "parked-resize-disconnect", "parked-resize-shutdown", "parked-resize-error", "parked-resize-lost", "parked-resize-grow", "parked-resize-shrink", "parked-resize-absent", "parked-resize-overcommitted", "parked-resize-cpu", "parked-resize-disconnect-error"}, mode)
	ctl, channels, handle := controller.CloseCutControllerPlaced(t, ctx, core.SessionStateParked, false, func(session *core.SessionRecord, config *core.Config) {
		seedCodexLogin(t, config.Profiles["codex"].Home)
		locator, template := upgradeTestTarget(t, id)
		if mode == "parked-uncached" {
			podman := template.(core.TargetTemplateLocalPodman)
			podman.ContainerTemplate.PullPolicy = core.ImagePullPolicyNever
			template = podman
		}
		if mode == "parked-borrowed" {
			owner := "owner-session"
			podman := locator.(core.TargetLocatorLocalPodman)
			podman.BorrowedFrom = &owner
			podman.ContainerID = targets.ContainerUpgradeTestPlan(owner).Name
			locator = podman
		}
		session.Target = locator
		session.NoProjectMemory = true
		config.Targets["podman"] = template
		session.TargetTemplateID = "podman"
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		runtime.ContainerSettings = &core.ContainerSettings{AdditionalMounts: []core.AdditionalMount{}}
		if mode == "parked-settings" || mode == "parked-running" {
			runtime.ContainerSettings.UnconfirmedResize = &core.SessionResourceAllocationContainer{Cpus: 5, MemoryBytes: 10 << 30}
		}
		if strict {
			podman := template.(core.TargetTemplateLocalPodman)
			podman.ContainerTemplate.MemoryHardLimit = ptrTo(true)
			config.Targets["podman"] = podman
			session.ResourceAllocation = old
			runtime.ContainerSettings.ResourceAllocation = old
		}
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
	if mode == "parked-resume-held" || mode == "parked-restart-held" {
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		holdForVerification(state, record.LastProfile)
		write("continue", "")
		if mode == "parked-restart-held" {
			err = state.RestartSession(ctx, id, false)
		} else {
			err = state.ResumeSession(ctx, resumeRequest(id, record.WorkspaceID, record.LastProfile, record.TargetTemplateID))
		}
		if err == nil || !strings.Contains(err.Error(), "mj quota --profile codex") {
			t.Errorf("parked request: %v, want mj quota --profile codex", err)
		}
		record, err = store.ReadDurableSessionRecord(id)
		must(err)
		if record.State != core.SessionStateParked || exists("started") || exists("start") {
			t.Errorf("session %s, container started %v, worker launched %v", record.State, exists("started"), exists("start"))
		}
		return
	}
	noUpgrade := func() {
		t.Helper()
		saved, err := store.LoadSessionRestart(id)
		must(err)
		if saved != nil {
			t.Fatalf("an upgrade is recorded: %+v", saved)
		}
	}

	attached := t.TempDir()
	settings := core.ContainerSettingsChange{
		ResourceAllocation: core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 8 << 30},
		Mounts:             []core.AdditionalMount{{Source: attached, Destination: "/mnt/attached", Access: core.MountAccessRo}},
	}
	saveState := func(value core.SessionState) {
		t.Helper()
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		record.State = value
		must(store.SaveSession(record))
	}
	// Nothing can run in a stopped container, so its preview cannot check tar.
	preview := func() (core.ContainerUpgradePreview, error) { return state.PreviewContainerUpgrade(ctx, id) }
	if changesSettings {
		preview = func() (core.ContainerUpgradePreview, error) {
			selection, replaces, err := state.SetContainerSettings(ctx, id, settings)
			if err == nil && !replaces {
				err = errors.New("the settings were saved for the next container")
			}
			return selection, err
		}
	}
	host := core.DeploymentCapacityTarget{ID: "local", Host: "local", TargetIDs: []string{"podman"}, Kind: core.DeploymentCapacityKindHost, Local: true}
	probes, _ := async.NewWatch(capacityProbeSet{targets: []core.DeploymentCapacityTarget{host}})
	readings, states := async.NewWatch(capacityReadings{"local": capacityReadingOf(host, 64)})
	refresh, _ := async.NewWatch(uint64(0))
	if !state.capacity.Set(capacityFeed{targets: probes.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("the capacity feed was already set")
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
	cancelInspection := func(probe func(context.Context) error) {
		t.Helper()
		write("stall", "")
		reading, leave := context.WithCancel(ctx)
		defer leave()
		left := make(chan error, 1)
		go func() { left <- probe(reading) }()
		engineStalls()
		if held := core.UpgradeActiveLabels(); len(held) != 0 {
			t.Errorf("a stalled inspection holds a handoff: %v", held)
		}
		leave()
		select {
		case err := <-left:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the abandoned inspection answered %v", err)
			}
		case <-ctx.Done():
			t.Fatal("inspection did not stop on request cancellation")
		}
		engineStopped()
	}
	if strings.HasPrefix(mode, "parked-resize-") {
		settings.Mounts = nil
		if mode == "parked-resize-grow" || mode == "parked-resize-capacity" {
			settings.ResourceAllocation = container(3, 16<<30)
		}
		if (sample && !lateSample) || mode == "parked-resize-running" || mode == "parked-resize-move-running" {
			saveState(core.SessionStateRunning)
		}
		// Exercise explicit controller reloads without a committed-state feed
		// that would also update the lifecycle owner's view on every read.
		if mode != "parked-resize-disconnect-error" && !strings.HasPrefix(mode, "parked-resize-recover-") {
			committed, err := store.SubscribeCommittedState()
			must(err)
			state.committed = committed
		}
		checkRestartAdmission := func() {
			t.Helper()
			restart, err := state.admitPreparedLifecycle(ctx, id, lifecycleKindRestart,
				lifecycleStartRequest("after-resize", nil, nil), nil,
				func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
					return daemonLifecycleResultDone{}, nil
				})
			must(err)
			_, err = restart.wait(ctx)
			must(err)
		}
		before, err := store.ReadDurableSessionRecord(id)
		must(err)
		resize := func(ctx context.Context) error {
			_, replaces, err := state.SetContainerSettings(ctx, id, settings)
			if replaces {
				return fmt.Errorf("resource-only resize requested container replacement: %v", err)
			}
			return err
		}
		checkRefusal := func(err error, text string) {
			t.Helper()
			if refusal, ok := core.RefusalOf(err); !ok || refusal.Message() != text {
				t.Errorf("got %v, want refusal %q", err, text)
			}
		}
		const failed = "The container size change could not be confirmed. Save the settings again."
		const unsaved = "The container limits changed, but the new size could not be saved. Save the settings again."
		checkNotice := func(text string) {
			t.Helper()
			notices, err := store.LoadSessionNotices(id)
			must(err)
			if len(notices) != 1 || notices[0].Text != text || notices[0].Words == nil || notices[0].Words.English() != text {
				t.Errorf("notices %+v, want localized %q", notices, text)
			}
		}
		checkPending := func(snapshot *core.ContainerSettings) {
			t.Helper()
			pending := snapshot.PendingResize
			if pending == nil || pending.ContainerID != "source-container" || pending.Change.ResourceAllocation != settings.ResourceAllocation || len(pending.Change.Mounts) != 0 || len(pending.Change.ForgottenMountSources) != 0 {
				t.Errorf("pending resize %+v, want source-container with %+v", pending, settings)
			}
		}
		desired, applied := settings.ResourceAllocation, settings.ResourceAllocation
		const usage = "The container is using 9663676416 bytes. Free memory or choose a higher limit."
		size := settings.ResourceAllocation.(core.SessionResourceAllocationContainer)
		begin := func() {
			t.Helper()
			pending := core.PendingContainerResize{ContainerID: "source-container", Change: settings}
			must(store.BeginContainerResize(id, store.ContainerSettingsBaselineOf(before), size, pending))
		}
		scenario := mode
		moveResize := strings.HasPrefix(mode, "parked-resize-move-")
		drain := moveResize && strings.HasSuffix(mode, "-drain")
		missing := moveResize && strings.HasSuffix(mode, "-missing")
		if moveResize {
			scenario = "move"
		}
		switch scenario {
		case "move":
			const childID = "22222222222222222222222222222222"
			child := runtimeTestSession(childID, before.WorkspaceID, core.SessionStateParked)
			resumeRegisterSubagent(t, &child, runtimeTestSubagent(childID, id), false)
			prepared, err := state.PrepareMoveSession(ctx, core.MoveSelection{SessionID: id, ResourceAllocation: size})
			must(err)
			if !prepared.ContainerResize || prepared.ContainerUpgrade != nil || prepared.Active || prepared.StopsSubagents {
				t.Fatalf("not a live resize: %+v", prepared)
			}
			encoded, err := json.Marshal(core.MoveSessionRequest{Preparation: prepared})
			must(err)
			var request core.MoveSessionRequest
			must(json.Unmarshal(encoded, &request))
			if configEdit {
				// CPU-only edits do not need a growth reservation. The Move
				// confirmation itself must still cover the reviewed target.
				if strings.Contains(mode, "-auto") {
					request.ExpectedProvider = ctl.Config.Profiles[before.LastProfile].QuotaProvider()
				}
				write("stall", "")
				control := NewLifecycleControl()
				done := make(chan error, 1)
				go func() {
					_, err := state.startMoveSession(ctx, request, control)
					done <- err
				}()
				engineStalls()
				disable := strings.Contains(mode, "-disabled")
				_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
					if disable {
						config.DisabledTargets = map[string]struct{}{"podman": {}}
						return struct{}{}, nil
					}
					target := config.Targets["podman"].(core.TargetTemplateLocalPodman)
					target.ContainerTemplate.MemoryHardLimit = ptrTo(false)
					config.Targets["podman"] = target
					return struct{}{}, nil
				})
				must(err)
				if missing {
					write("removed", "")
				}
				write("unstall", "")
				want := controller.MoveConfirmationExpired().Message()
				if disable {
					want = `runtime "podman" is turned off; turn it on in Settings › Runtimes or choose another`
				}
				checkRefusal(<-done, want)
				saved := resumeDurableRecord(t, id)
				if !control.isCancellable() || exists("updated") || !reflect.DeepEqual(before.TargetRuntime, saved.TargetRuntime) ||
					!reflect.DeepEqual(store.ContainerSettingsBaselineOf(before), store.ContainerSettingsBaselineOf(saved)) {
					t.Errorf("stale Move committed: updated %t, desired %+v, applied %+v", exists("updated"), saved.ResourceAllocation, saved.TargetRuntime.ContainerSettings)
				}
				return
			}
			changed := request
			changed.Preparation.Selection.ResourceAllocation = container(2, 6<<30)
			if _, err := state.TerminalMoveSession(ctx, changed); err == nil || exists("updated") {
				t.Fatal("accepted a different size without confirmation")
			}
			readings.SendReplace(capacityReadings{"local": capacityReadingOf(host, 9)})
			_, err = state.TerminalMoveSession(ctx, request)
			if refusal, ok := core.RefusalOf(err); !ok || exists("updated") {
				t.Fatalf("growth bypassed RAM admission: %v", err)
			} else if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
				t.Fatalf("wrong refusal: %v", err)
			}
			var result core.MoveOutcome
			startResize := func(start func()) {
				t.Helper()
				readings.SendReplace(capacityReadings{"local": capacityReadingOf(host, 64)})
				if missing {
					write("removed", "")
				}
				if !drain {
					start()
					return
				}
				done := make(chan struct{})
				go func() { defer close(done); start() }()
				startupTestWaitUntil(t, daemonTestWait, "stalled Move resize", func() bool { return exists("entered") })
				core.UpgradeGate().BeginDraining()
				<-done
			}
			web := strings.HasPrefix(mode, "parked-resize-move-web-")
			var accepted server.ActionOutcomeAccepted
			if web {
				action := server.ControllerActionMove{Request: &request}
				spawn := phoneActionSpawn{action: action, control: phoneActionControlForAction(action), daemonRuntime: state, sessions: state.sessionManager}
				reply, answer := async.NewOneshot[server.ActionOutcome]()
				defer answer.Drop()
				run := func() { err = runPhoneAction(ctx, &spawn, &reply) }
				cancelling := strings.Contains(mode, "-cancel-")
				if cancelling || mode == "parked-resize-move-web-committed" {
					ready := func() bool { return exists("entered") }
					release := func() { write("unstall", "") }
					if mode == "parked-resize-move-web-cancel-foreground" {
						holder, refusal := state.sessionGate().TryStart(id, core.BackgroundWorkWorkerPreparation)
						if refusal != nil {
							t.Fatal(refusal)
						}
						defer holder.Release()
						ready, release = holder.Cancelled, holder.Release
					} else if cancelling {
						write("stall", "")
						ready = func() bool { return exists("stalled") }
					}
					done := make(chan struct{})
					startResize(func() { go func() { defer close(done); run() }() })
					startupTestWaitUntil(t, daemonTestWait, "web Move to block", ready)
					if !cancelling {
						checkPending(resumeDurableRecord(t, id).TargetRuntime.ContainerSettings)
					}
					if got := spawn.control.requestCancel("phone cancellation"); got != cancelling {
						t.Errorf("cancel accepted = %t, want %t", got, cancelling)
					}
					if cancelling {
						select {
						case <-done:
						case <-time.After(2 * time.Second):
							t.Error("cancelled web Move still blocked")
						}
					}
					release()
					<-done
					if cancelling {
						if _, ok := core.RefusalOf(err); !ok || reply == nil {
							t.Errorf("expected refused Move before acknowledgement, got %v", err)
						}
						// The blocking probe may finish after the phone waiter.
						startupTestWaitUntil(t, daemonTestWait, "resize to release foreground", func() bool {
							return len(state.sessionGate().ForegroundReservationLabels(id)) == 0
						})
						saved := resumeDurableRecord(t, id)
						move, readErr := store.LoadMoveOperation(id)
						must(readErr)
						if exists("updated") || move != nil || !reflect.DeepEqual(before.TargetRuntime, saved.TargetRuntime) ||
							!reflect.DeepEqual(store.ContainerSettingsBaselineOf(before), store.ContainerSettingsBaselineOf(saved)) {
							t.Errorf("cancelled Move changed settings or issued update: desired %+v, applied %+v, move %+v", saved.ResourceAllocation, saved.TargetRuntime.ContainerSettings, move)
						}
						return
					}
				} else {
					startResize(run)
				}
				must(err)
				if reply != nil {
					t.Fatal("Move did not acknowledge admission")
				}
				outcome, readErr := answer.Recv(ctx)
				must(readErr)
				var ok bool
				accepted, ok = outcome.(server.ActionOutcomeAccepted)
				if !ok {
					t.Fatalf("web Move: %+v", outcome)
				}
			} else if strings.HasPrefix(mode, "parked-resize-move-http") {
				api := startTestDashboardHTTPAPI(t, state)
				defer api.Stop(t)
				_, err = api.HTTP.StartSessionLifecycle(ctx, client.SessionLifecycleRequestMove{Request: changed})
				var apiErr *client.HttpApiError
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || !strings.Contains(apiErr.Message, "Move confirmation expired") {
					t.Errorf("HTTP start with a stale preparation: %v", err)
				}
				start := client.SessionLifecycleRequestMove{Request: request}
				_, err = api.HTTP.StartSessionLifecycle(ctx, start)
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || apiErr.Code == nil ||
					*apiErr.Code != "container-capacity-exceeded" || exists("updated") {
					t.Errorf("HTTP start under low capacity: %v", err)
				}
				var receipt client.LifecycleReceipt
				startResize(func() { receipt, err = api.HTTP.StartSessionLifecycle(ctx, start) })
				must(err)
				completion, err := api.HTTP.WaitSessionLifecycle(ctx, receipt)
				must(err)
				finished, ok := completion.(client.LifecycleCompletionMoveOutcome)
				if !ok || receipt.SessionID != id || receipt.OperationID == "" || receipt.OperationID == prepared.OperationID {
					t.Fatalf("receipt %+v, completion %#v", receipt, completion)
				}
				must(finishPhoneLifecycleMove(finished.Outcome, "", nil))
				result = finished.Outcome
				if !drain && !missing && !exists("retired") {
					checkRestartAdmission()
				}
			} else {
				startResize(func() { result, err = state.TerminalMoveSession(ctx, request) })
				must(err)
			}
			move, err := store.LoadMoveOperation(id)
			must(err)
			want := "completed"
			var recovery *string
			switch {
			case drain:
				desired, applied = old, old
				want, recovery = "interrupted", ptrTo("The resize was accepted and will continue when the daemon resumes.")
			case missing || strings.HasSuffix(mode, "-removed-on-update"):
				applied = old
				want, recovery = "container-resize-deferred", ptrTo("Size saved for the next container.")
			}
			if saved := resumeDurableRecord(t, childID); saved == nil || saved.State != child.State {
				t.Errorf("child changed: %+v", saved)
			}
			if web {
				var french *string
				if drain {
					french = ptrTo("Le redimensionnement a été accepté et se poursuivra au redémarrage du démon.")
				} else if recovery != nil {
					french = ptrTo("Taille enregistrée pour le prochain conteneur.")
				}
				if move != nil || !reflect.DeepEqual(accepted.NoticeIn(l10n.For("fr")), french) || !reflect.DeepEqual(accepted.NoticeIn(l10n.For("en")), recovery) {
					t.Errorf("web notices %+v, Move operation %+v, want %s", accepted.Notices, move, want)
				}
			} else if result.OperationID != prepared.OperationID || result.Outcome != want || result.Error != nil || !reflect.DeepEqual(result.Recovery, recovery) || move != nil {
				t.Errorf("outcome %+v, Move operation %+v, want %s", result, move, want)
			}
		case "parked-resize-capacity":
			readings.SendReplace(capacityReadings{"local": capacityReadingOf(host, 20)})
			other := containerLaunch{targetID: "podman", allocation: container(1, 4<<30)}
			initial, err := state.admitContainerLaunch(ctx, other)
			must(err)
			initial.Drop()
			sessionID := id
			capacity, err := state.admitContainerLaunch(ctx, containerLaunch{
				targetID: "podman", allocation: size, sessionID: &sessionID, replaced: map[string]struct{}{id: {}},
			})
			must(err)
			begin()
			capacity.Drop()
			competing, err := state.admitContainerLaunch(ctx, other)
			if err == nil {
				competing.Drop()
				t.Fatal("competing launch spent memory committed to pending growth")
			}
			refusal, ok := core.RefusalOf(err)
			if !ok {
				t.Fatal(err)
			}
			if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
				t.Errorf("unexpected refusal %q: %v", code, err)
			}
			return
		case "parked-resize-recover-sample-gone", "parked-resize-recover-missing", "parked-resize-recover-error", "parked-resize-recover-usage", "parked-resize-recover-ineligible":
			begin()
			if mode == "parked-resize-recover-ineligible" {
				record, err := store.ReadDurableSessionRecord(id)
				must(err)
				locator := record.Target.(core.TargetLocatorLocalPodman)
				owner := "owner-session"
				locator.BorrowedFrom = &owner
				record.Target = locator
				must(store.SaveSession(record))
			}
			must(state.ReloadController(ctx))
			var unconfirmed *core.SessionResourceAllocationContainer
			switch mode {
			case "parked-resize-recover-missing", "parked-resize-recover-sample-gone":
				if mode == "parked-resize-recover-missing" {
					write("retired", "")
				}
				must(state.recoverContainerResize(ctx, id))
				if !exists("retired") {
					t.Error("replay skipped memory sample")
				}
			case "parked-resize-recover-ineligible":
				desired = old
				const discarded = "The session no longer owns a supported container. The pending size change was discarded."
				if err := state.recoverContainerResize(ctx, id); err != nil {
					checkRefusal(err, discarded)
				}
				checkNotice(discarded)
			default:
				desired, unconfirmed = old, &size
				message := failed
				if mode == "parked-resize-recover-usage" {
					message = usage
				}
				checkRefusal(state.recoverContainerResize(ctx, id), message)
				checkNotice(message)
			}
			if mode != "parked-resize-recover-ineligible" {
				checkRestartAdmission()
			}
			must(state.recoverContainerResize(ctx, id)) // Terminal outcomes never redispatch.
			saved, err := store.ReadDurableSessionRecord(id)
			must(err)
			snapshot := saved.TargetRuntime.ContainerSettings
			if saved.ResourceAllocation != desired || snapshot.ResourceAllocation != old || snapshot.PendingResize != nil || !reflect.DeepEqual(snapshot.UnconfirmedResize, unconfirmed) {
				t.Errorf("recovered desired %+v, snapshot %+v", saved.ResourceAllocation, snapshot)
			}
			if saved.State != before.State || exists("started") || exists("start") || exists("replaced") {
				t.Error("recovery woke or replaced the container")
			}
			if mode == "parked-resize-recover-error" {
				updates, err := os.ReadFile(path("updated"))
				must(err)
				if string(updates) != "x\n" {
					t.Error("expected exactly one update")
				}
			} else if exists("updated") {
				t.Error("unexpected recovery update")
			}
			return
		case "parked-resize-sample-gone", "parked-resize-sample-late-gone", "parked-resize-sample", "parked-resize-sample-drain", "parked-resize-sample-disconnect", "parked-resize-sample-late":
			client, disconnect := context.WithCancel(ctx)
			defer disconnect()
			done := make(chan error, 1)
			go func() { done <- resize(client) }()
			startupTestWaitUntil(t, daemonTestWait, "memory sample", func() bool { return exists("sampling") || len(done) > 0 })
			if !exists("sampling") {
				t.Fatalf("resize ended before memory sample: %v", <-done)
			}
			checkSnapshot := func() {
				t.Helper()
				record, err := store.ReadDurableSessionRecord(id)
				must(err)
				snapshot := record.TargetRuntime.ContainerSettings
				if record.ResourceAllocation != old || snapshot.ResourceAllocation != old || snapshot.PendingResize != nil || snapshot.UnconfirmedResize != nil {
					t.Errorf("sample changed desired %+v or snapshot %+v", record.ResourceAllocation, snapshot)
				}
			}
			if lateSample {
				record, err := store.ReadDurableSessionRecord(id)
				must(err)
				snapshot := record.TargetRuntime.ContainerSettings
				checkPending(snapshot)
				if record.ResourceAllocation != old || snapshot.ResourceAllocation != old || !reflect.DeepEqual(snapshot.UnconfirmedResize, &size) {
					t.Errorf("second sample desired %+v, snapshot %+v", record.ResourceAllocation, snapshot)
				}
			} else {
				checkSnapshot()
			}
			if strings.HasSuffix(mode, "-gone") {
				write("unstall", "")
				must(<-done)
				if !exists("retired") {
					t.Error("sample did not retire the container")
				}
				applied = old
				break
			}
			if lateSample {
				write("unstall", "")
				checkRefusal(<-done, usage)
				checkNotice(usage)
				checkSnapshot()
				if exists("updated") {
					t.Error("updated after usage crossed limit")
				}
				return
			}
			if held := core.UpgradeActiveLabels(); len(held) != 0 {
				t.Errorf("memory sample holds %v", held)
			}
			if withOwner(state, func(owner *runtimeStateOwner) bool { _, reserved := owner.containerReservations[id]; return reserved }) {
				t.Error("memory sample retained a transient reservation")
			}
			switch mode {
			case "parked-resize-sample":
				write("unstall", "")
				checkRefusal(<-done, usage)
			case "parked-resize-sample-drain":
				if !core.UpgradeGate().TryClose() {
					t.Error("memory sample blocked handoff")
				}
			case "parked-resize-sample-disconnect":
				disconnect()
			}
			if mode != "parked-resize-sample" {
				startupTestWaitUntil(t, daemonTestWait, "cancelled sample", func() bool {
					_, busy := state.containerSettingsSaves.Load(id)
					return !busy && len(done) != 0
				})
				if err := <-done; err == nil {
					t.Error("cancelled sample succeeded")
				}
			}
			if exists("updated") {
				t.Error("engine updated after failed sample")
			}
			checkSnapshot()
			return
		case "parked-resize-overcommitted", "parked-resize-cpu":
			// Only 5 GiB usable, but neither change needs more RAM.
			readings.SendReplace(capacityReadings{"local": capacityReadingOf(host, 9)})
			must(resize(ctx))
		case "parked-resize-absent":
			readings.SendReplace(capacityReadings{"local": capacityReadingOf(host, 9)})
			write("removed", "")
			must(resize(ctx))
			applied = old
		case "parked-resize-drain", "parked-resize-disconnect", "parked-resize-disconnect-error", "parked-resize-disconnect-unsaved", "parked-resize-shutdown", "parked-resize-unknown", "parked-resize-grow", "parked-resize-shrink":
			readings.SendReplace(capacityReadings{"local": capacityReadingOf(host, 20)})
			var stop context.CancelFunc
			state.shutdown, stop = context.WithCancel(ctx)
			defer stop()
			request, disconnect := context.WithCancel(ctx)
			defer disconnect()
			done := make(chan error, 1)
			go func() { done <- resize(request) }()
			startupTestWaitUntil(t, daemonTestWait, "stalled update", func() bool { return exists("entered") || len(done) > 0 })
			if !exists("entered") {
				t.Fatalf("update failed early: %v", <-done)
			}
			desired, applied = old, container(4, 8<<30)
			switch mode {
			case "parked-resize-unknown", "parked-resize-disconnect-unsaved":
				desired, applied = nil, nil
			case "parked-resize-grow", "parked-resize-shrink":
				applied = container(3, 16<<30)
			}
			confirmed := desired
			unconfirmed := settings.ResourceAllocation.(core.SessionResourceAllocationContainer)
			checkCharge := func() {
				t.Helper()
				loaded, err := controller.ControllerLoad()
				must(err)
				record, ok := loaded.State.Sessions.Get(id)
				if !ok {
					t.Fatal("missing session after reload")
				}
				snapshot := record.TargetRuntime.ContainerSettings
				checkPending(snapshot)
				if !reflect.DeepEqual(snapshot.UnconfirmedResize, &unconfirmed) || !reflect.DeepEqual(snapshot.ResourceAllocation, confirmed) {
					t.Errorf("confirmed %+v, unconfirmed %+v, want %+v and %+v", snapshot.ResourceAllocation, snapshot.UnconfirmedResize, confirmed, unconfirmed)
				}
				if !reflect.DeepEqual(record.ResourceAllocation, desired) || !reflect.DeepEqual(core.CountedContainerAllocation(&record), applied) {
					t.Errorf("desired %+v, counted %+v, want %+v and %+v", record.ResourceAllocation, core.CountedContainerAllocation(&record), desired, applied)
				}
			}
			checkCharge()
			if cached, ok := state.SessionRecord(id); !ok || cached.RequireNoPendingResize() == nil {
				t.Error("lifecycle owner does not see pending resize during update")
			}
			if applied != nil && withOwner(state, func(owner *runtimeStateOwner) bool {
				_, reserved := owner.containerReservations[id]
				return reserved
			}) {
				t.Error("stalled update retained a reservation after durable precharge")
			}
			if held := core.UpgradeActiveLabels(); len(held) != 0 {
				t.Errorf("stalled update holds %v", held)
			}
			waitSave := func() {
				t.Helper()
				startupTestWaitUntil(t, daemonTestWait, "end of resize", func() bool { _, busy := state.containerSettingsSaves.Load(id); return !busy })
			}
			if strings.HasPrefix(mode, "parked-resize-disconnect") {
				disconnect()
				if err := <-done; err == nil {
					t.Error("disconnected caller reported success")
				}
				// Keep the engine blocked across several subprocess cancellation polls.
				time.Sleep(200 * time.Millisecond)
				if _, busy := state.containerSettingsSaves.Load(id); !busy {
					t.Fatal("save ended before engine release")
				}
				checkCharge()
				if mode == "parked-resize-disconnect-unsaved" {
					changed, err := store.ReadDurableSessionRecord(id)
					must(err)
					changed.ResourceAllocation = old
					must(store.SaveSession(changed))
				}
				write("unstall", "")
				waitSave()
				switch mode {
				case "parked-resize-disconnect-unsaved":
					checkNotice(unsaved)
					return
				case "parked-resize-disconnect-error":
					checkNotice(failed)
					checkRestartAdmission()
					desired, applied = old, old
				default:
					desired, applied = settings.ResourceAllocation, settings.ResourceAllocation
				}
				break
			}
			if mode == "parked-resize-drain" {
				if !core.UpgradeGate().TryClose() {
					t.Fatal("stalled update blocked handoff")
				}
			} else {
				stop()
			}
			select {
			case err := <-done:
				must(err)
			case <-time.After(2 * time.Second):
				t.Fatal("stalled update required manual release")
			}
			waitSave()
			checkCharge()
			if exists("readback") {
				t.Error("inspected after cancellation")
			}
			if mode != "parked-resize-grow" && mode != "parked-resize-shrink" {
				return
			}
			admission, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "podman", allocation: container(1, 12<<30)})
			if err == nil {
				admission.Drop()
				t.Error("allowed 12 GiB launch alongside an interrupted resize on 16 GiB usable host")
			} else if !strings.Contains(err.Error(), "enforce RAM limits") {
				t.Error(err)
			}
			return
		case "parked-resize-stalled":
			cancelInspection(resize)
			desired, applied = nil, nil
		case "parked-resize-missing":
			write("removed", "")
			must(resize(ctx))
			applied = nil
		case "parked-resize-removed-on-update":
			must(resize(ctx))
			applied = old // The accepted edit is deferred until the next creation.
		case "parked-resize-error", "parked-resize-lost":
			err := resize(ctx)
			if !exists("readback") {
				t.Error("did not check whether the original container still exists")
			}
			if err == nil || !strings.Contains(errorChainText(err), "lost update reply") {
				t.Errorf("engine failure missing from chain: %v", err)
			}
			checkRefusal(err, failed)
			checkNotice(failed)
			desired, applied = old, old
			for _, allocation := range []core.SessionResourceAllocation{settings.ResourceAllocation, old} {
				next := settings
				next.ResourceAllocation = allocation
				if _, replaces, err := state.SetContainerSettings(ctx, id, next); err != nil || !replaces {
					t.Errorf("save %+v after failed update: replaces %v, %v", allocation, replaces, err)
				}
			}
		case "parked-resize-overlap", "parked-resize-unsaved":
			done := make(chan error, 1)
			go func() { done <- resize(ctx) }()
			startupTestWaitUntil(t, daemonTestWait, "resize entering the engine", func() bool { return exists("entered") || len(done) != 0 })
			if len(done) != 0 {
				t.Fatalf("resize ended before update: %v", <-done)
			}
			if mode == "parked-resize-unsaved" {
				changed, err := store.ReadDurableSessionRecord(id)
				must(err)
				changed.ResourceAllocation = old
				must(store.SaveSession(changed))
				write("unstall", "")
				checkRefusal(<-done, unsaved)
				checkNotice(unsaved)
				if !exists("updated") {
					t.Error("engine did not update")
				}
				return
			}
			other := core.ContainerSettingsChange{Mounts: []core.AdditionalMount{{Source: attached, Destination: "/mnt/attached", Access: core.MountAccessCow}}}
			if _, replaces, err := state.SetContainerSettings(ctx, id, other); replaces {
				t.Error("overlapping save offered replacement")
			} else {
				checkRefusal(err, "A container resize is in progress. Wait for it to finish before changing the container.")
			}
			pending, readErr := store.ReadDurableSessionRecord(id)
			write("unstall", "")
			must(<-done)
			must(readErr)
			wantPending := *before.TargetRuntime.ContainerSettings
			request := settings.ResourceAllocation.(core.SessionResourceAllocationContainer)
			checkPending(pending.TargetRuntime.ContainerSettings)
			wantPending.PendingResize = pending.TargetRuntime.ContainerSettings.PendingResize
			wantPending.UnconfirmedResize = &request
			if pending.ResourceAllocation != nil || len(pending.AdditionalMounts) != 0 || !reflect.DeepEqual(*pending.TargetRuntime.ContainerSettings, wantPending) {
				t.Errorf("settings changed before resize succeeded: desired %+v, mounts %+v, applied %+v", pending.ResourceAllocation, pending.AdditionalMounts, core.AppliedContainerSettingsOf(pending))
			}
		default:
			must(resize(ctx))
		}
		if applied != nil && !strict {
			must(resize(ctx)) // Repeating the save must not issue another update.
		}
		noUpgrade()
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		if record.State != before.State || exists("started") || exists("start") || exists("replaced") {
			t.Errorf("resize left session %s, container started %v, worker launched %v, replaced %v", record.State, exists("started"), exists("start"), exists("replaced"))
		}
		if record.TargetRuntime == nil || record.TargetRuntime.ContainerSettings == nil {
			t.Fatal("resize lost applied runtime settings")
		}
		runtime := record.TargetRuntime.ContainerSettings
		if len(record.AdditionalMounts) != 0 || len(runtime.AdditionalMounts) != 0 {
			t.Error("resize left unexpected mounts")
		}
		if missing || sample || mode == "parked-resize-stalled" || mode == "parked-resize-missing" || mode == "parked-resize-absent" {
			if exists("updated") {
				t.Error("unexpected engine update")
			}
		} else {
			updates, err := os.ReadFile(path("updated"))
			must(err)
			if string(updates) != "x\n" {
				t.Errorf("engine updates %q, want one", updates)
			}
		}
		countedWant := applied
		var pendingWant *core.SessionResourceAllocationContainer
		if drain {
			checkPending(runtime)
			countedWant = container(4, 8<<30)
			pendingWant = &size
		} else if runtime.PendingResize != nil {
			t.Errorf("resize still pending: %+v", runtime.PendingResize)
		}
		if mode == "parked-resize-error" || mode == "parked-resize-lost" || mode == "parked-resize-disconnect-error" {
			countedWant = container(4, 8<<30)
			request := settings.ResourceAllocation.(core.SessionResourceAllocationContainer)
			pendingWant = &request
		}
		if !reflect.DeepEqual(runtime.UnconfirmedResize, pendingWant) {
			t.Errorf("unconfirmed %+v, want %+v", runtime.UnconfirmedResize, pendingWant)
		}
		if counted := core.CountedContainerAllocation(record); !reflect.DeepEqual(counted, countedWant) {
			t.Errorf("counted %+v, want %+v", counted, countedWant)
		}
		if !reflect.DeepEqual(record.ResourceAllocation, desired) || !reflect.DeepEqual(runtime.ResourceAllocation, applied) {
			t.Errorf("desired %+v, applied %+v, want %+v and %+v", record.ResourceAllocation, runtime.ResourceAllocation, desired, applied)
		}
		return
	}
	if mode == "parked-settings-late" {
		saveState(core.SessionStateRunning) // The session parks while the person decides.
	}
	if mode == "parked-settings-missing" {
		// There is no container to replace, so the settings wait for the next one.
		write("removed", "")
		if _, replaces, err := state.SetContainerSettings(ctx, id, settings); err != nil || replaces {
			t.Fatalf("settings without a container: replaces %v, %v", replaces, err)
		}
		_, err := state.PreviewContainerUpgrade(ctx, id)
		if !errors.Is(err, targets.ErrRetainedContainerMissing) {
			t.Errorf("an image upgrade without a container: %v", err)
		}
		requireFrenchRefusal(t, err, "le conteneur existant est introuvable ; Redémarrer et la mise à niveau ne peuvent pas reconstruire son système de fichiers")
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		if !reflect.DeepEqual(record.ResourceAllocation, settings.ResourceAllocation) || !slices.Equal(record.AdditionalMounts, settings.Mounts) {
			t.Errorf("saved %+v, %+v, want %+v", record.ResourceAllocation, record.AdditionalMounts, settings)
		}
		if applied := core.AppliedContainerSettingsOf(record); record.State != core.SessionStateParked || applied.ResourceAllocation != nil || exists("started") {
			t.Errorf("saving left the session %s with %+v applied, container started %v", record.State, applied, exists("started"))
		}
		noUpgrade()
		return
	}
	if mode == "parked-uncached" {
		_, err := preview()
		requireFrenchRefusal(t, err, "l'image cible n'est pas en cache et pull_policy vaut never ; récupérez l'image avant de demander une mise à niveau")
		noUpgrade()
		return
	}
	if mode == "parked-borrowed" {
		_, err := preview()
		requireFrenchRefusal(t, err, "un conteneur emprunté doit être mis à niveau depuis la session qui le possède")
		noUpgrade()
		return
	}
	if strings.HasSuffix(mode, "-held") {
		confirm := strings.HasSuffix(mode, "-confirm-held")
		var selection core.ContainerUpgradePreview
		var err error
		if confirm {
			selection, err = preview()
			must(err)
		}
		holdForVerification(state, "codex")
		if confirm {
			write("continue", "") // Let an unexpected wake finish.
			err = state.UpgradeContainer(ctx, core.ContainerUpgradeRequest{Selection: selection, AcknowledgeWritableLayerLoss: true})
		} else {
			_, err = preview()
		}
		if err == nil || !strings.Contains(err.Error(), "mj quota --profile codex") {
			t.Errorf("replacement with held account: %v, want mj quota --profile codex", err)
		}
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		if record.State != core.SessionStateParked || exists("started") || exists("replaced") {
			t.Errorf("held account left session %s, container started %v", record.State, exists("started"))
		}
		noUpgrade()
		return
	}
	selection, err := preview()
	must(err)
	switch mode {
	case "parked-settings-removed":
		write("removed", "")
	case "parked-settings-late":
		saveState(core.SessionStateParked)
	case "parked-settings-replaced":
		write("other", "")
	case "parked-settings-gone":
		must(os.Remove(attached))
	case "parked-settings-oversized":
		readings.SendReplace(capacityReadings{"local": capacityReadingOf(host, 2)})
	case "parked-settings-overlapped":
		write("stall-plan", "")
	}
	if mode == "parked-stale" {
		template := ctl.Config.Targets["podman"].(core.TargetTemplateLocalPodman)
		template.ContainerTemplate.Image = "newer"
		ctl.Config.Targets["podman"] = template
		must(ctl.Config.Save())
	}
	if mode == "parked-stalled" {
		cancelInspection(func(ctx context.Context) error {
			_, err := state.PreviewContainerUpgrade(ctx, id)
			return err
		})
	}
	// The wake queues behind this request, so that a Move can fail while the
	// upgrade is already on its way to the wake's admission.
	ahead := &lifecycleIntent{state: state, sessionID: id, ticket: &lifecycleTicket{origin: core.LifecycleOriginAutomatic}}
	queued := func() int {
		return withOwner(state, func(owner *runtimeStateOwner) int { return len(owner.lifecycleIntents[id]) })
	}
	if moving {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.lifecycleIntents[id] = append(owner.lifecycleIntents[id], ahead.ticket)
			return struct{}{}
		})
	}
	if mode == "parked-fenced" {
		_, release, ok := state.reserveFenceGroup([]string{id})
		if !ok {
			t.Fatal("the session could not be fenced")
		}
		defer release()
	}
	if mode == "parked-held-after-recording" {
		containerUpgradeBeforeAcceptance = func(string, *async.WatchSender[*async.Result[struct{}]]) { holdForVerification(state, "codex") }
		defer func() { containerUpgradeBeforeAcceptance = nil }()
	}
	commands, err := os.ReadFile(path("log"))
	must(err)
	done := make(chan error, 1)
	go func() {
		done <- state.UpgradeContainer(ctx, core.ContainerUpgradeRequest{Selection: selection, AcknowledgeWritableLayerLoss: true})
	}()
	if mode == "parked-settings-overlapped" {
		startupTestWaitUntil(t, daemonTestWait, "the wake's launch", func() bool { return exists("start") || len(done) != 0 })
		write("continue", "")
		engineStalls()
		// Another client saves while the upgrade plans. A copy-on-write
		// directory waits for the next container, so this save is written at
		// once, with the dialog's suggestions.
		other := t.TempDir()
		must(store.RememberMountSources("local", []core.AdditionalMount{{Source: "/srv/old"}, {Source: "/srv/newer"}}))
		newer := core.ContainerSettingsChange{
			Mounts:                []core.AdditionalMount{{Source: other, Destination: "/mnt/other", Access: core.MountAccessCow}},
			ForgottenMountSources: []string{"/srv/old"},
		}
		if _, replaces, err := state.SetContainerSettings(ctx, id, newer); err != nil || replaces {
			t.Fatalf("the overlapping save: replaces %v, %v", replaces, err)
		}
		write("unstall", "")
		if err := <-done; err == nil || !strings.Contains(err.Error(), "container settings changed while saving") {
			t.Fatalf("the upgrade answered %v, want a refusal of its stale settings", err)
		}
		noUpgrade()
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		if record.ResourceAllocation != nil || !slices.Equal(record.AdditionalMounts, newer.Mounts) {
			t.Errorf("the refused upgrade left %+v, %+v, want the overlapping save's %+v", record.ResourceAllocation, record.AdditionalMounts, newer.Mounts)
		}
		loaded, err := store.LoadState()
		must(err)
		if history, _ := loaded.MountHistory.Get("local"); !slices.Equal(history, []string{other, "/srv/newer"}) {
			t.Errorf("the refused upgrade left the suggestions %v, want the overlapping save's", history)
		}
		return
	}
	if moving {
		startupTestWaitUntil(t, daemonTestWait, "the queued wake", func() bool { return queued() == 2 })
		record, err := store.ReadDurableSessionRecord(id)
		must(err)
		saveHeldMove(t, record)
		ahead.Drop()
	}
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
		"parked-stale":     "Refresh the upgrade preview",
		"parked-stalled":   handoff,
		"parked-fenced":    handoff,
		"parked-launching": handoff,

		"parked-settings-replaced":  "The container or its settings changed since you confirmed them",
		"parked-settings-removed":   "Review the settings again",
		"parked-settings-gone":      "does not exist or is not a directory",
		"parked-settings-oversized": "exceeds this host's reported CPU or memory limit",
	}[mode]; moving || refusal != "" {
		if err := <-done; moving {
			requireMoveRefusal(t, err, core.MoveEnvironmentHeldRefusal())
		} else if err == nil || !strings.Contains(err.Error(), refusal) {
			t.Fatalf("the upgrade answered %v, want %q", err, refusal)
		} else if isUpgradeHandoffRefusal(err) != (refusal == handoff) {
			t.Fatalf("the upgrade answered %v, a handoff refusal: %v", err, refusal != handoff)
		} else if slices.Contains([]string{"parked-stale", "parked-settings-replaced", "parked-settings-removed"}, mode) {
			// A confirmation that no longer matches is a refusal the person can
			// act on: refresh the preview or review the settings again.
			if refusal, refused := core.RefusalOf(err); !refused || !refusal.IsFinal() || refusal.Kind() != core.RefusalKindPrecondition {
				t.Fatalf("the upgrade answered %v, want a final precondition refusal", err)
			}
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
		if record.ResourceAllocation != nil || len(record.AdditionalMounts) != 0 {
			t.Errorf("the refused upgrade saved its settings: %+v, %+v", record.ResourceAllocation, record.AdditionalMounts)
		}
		if after, _ := os.ReadFile(path("log")); mode == "parked-fenced" && string(after) != string(commands) {
			t.Errorf("the fenced upgrade went on after the handoff: %s", after[len(commands):])
		}
		if moving {
			checkMoveHeld(t, id)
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
	if (mode == "parked-stopped" || mode == "parked-settings" || mode == "parked-held-after-recording") != exists("started") {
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
	if runtime := record.TargetRuntime.ContainerSettings; runtime.UnconfirmedResize != nil {
		t.Errorf("replacement inherited an unconfirmed resize: %+v", runtime.UnconfirmedResize)
	}
	if mode == "parked-running" && core.CountedContainerAllocation(record) != container(3, 6<<30) {
		t.Errorf("image upgrade lost the copied limits: %+v", record.TargetRuntime.ContainerSettings)
	}
	if changesSettings {
		applied := core.AppliedContainerSettingsOf(record)
		if !reflect.DeepEqual(applied.ResourceAllocation, settings.ResourceAllocation) || !slices.Equal(applied.AdditionalMounts, settings.Mounts) {
			t.Errorf("the new container is recorded with %+v, want %+v", applied, settings)
		}
	}
}

// saveHeldMove records a failed Move across targets that still needs the
// session's container for a retry.
func saveHeldMove(t *testing.T, record *core.SessionRecord) {
	t.Helper()
	operation := retainedStartupTestMove(record)
	operation.SourceTarget = record.Target
	operation.Phase, operation.QueueAdmissionStarted = core.MovePhaseFailed, false
	resumeMust(t, store.SaveMoveOperation(&operation))
	checkMoveHeld(t, record.ID)
}

func checkMoveHeld(t *testing.T, sessionID string) {
	t.Helper()
	operation, err := store.LoadMoveOperation(sessionID)
	resumeMust(t, err)
	if operation == nil || !operation.HoldsSourceEnvironment() {
		t.Fatalf("the Move does not hold its source: %+v", operation)
	}
}

// A running session needs no wake, so only the admitted upgrade can find the
// Move that holds its container.
func TestContainerUpgradeLeavesTheRunningSourceOfAFailedMove(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	record := saveTopLevel(t, "upgrade-move-source", core.SessionStateRunning)
	saveHeldMove(t, &record)
	state := testRuntimeStateLoadingTheStore(t)
	err := state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{Selection: core.ContainerUpgradePreview{SessionID: record.ID, Available: true}, AcknowledgeWritableLayerLoss: true})
	requireMoveRefusal(t, err, core.MoveEnvironmentHeldRefusal())
	saved, err := store.LoadSessionRestart(record.ID)
	resumeMust(t, err)
	if saved != nil {
		t.Fatalf("an upgrade is recorded: %+v", saved)
	}
	checkMoveHeld(t, record.ID)
}

// An automatic suspension that is past its commit still shows the sub-agent as
// parked. An upgrade that meets it waits, and is then refused as for any
// suspended session. It never resumes the sub-agent.
func TestContainerUpgradeNeverResumesASubagentBeingSuspended(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const parentID, childID = "11111111111111111111111111111111", "22222222222222222222222222222222"
	configureTopLevel(t, core.HarnessKindCodex)
	engine := fakeUpgradeEngine(t, childID, "parked-stopped")
	locator, template := upgradeTestTarget(t, childID)
	config, err := core.ConfigLoad()
	resumeMust(t, err)
	config.Targets["podman"] = template
	resumeMust(t, config.Save())
	workspace, err := store.CreateWorkspace("suspension")
	resumeMust(t, err)
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	child.Target, child.TargetTemplateID, child.TargetRuntime = locator, "podman", &runtime
	child.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-25 * time.Hour))
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(childID, parentID), true)
	resumeMust(t, store.SaveParkedSubagentSession(&child, child.UpdatedAt))
	state := testRuntimeStateLoadingTheStore(t)
	selection, err := state.PreviewContainerUpgrade(t.Context(), childID)
	resumeMust(t, err)

	finish, suspension := async.NewWatch[*lifecycleResult](nil)
	defer finish.Close()
	control := NewLifecycleControl()
	control.GrantCommit()
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle[childID] = &activeLifecycle{kind: lifecycleKindSuspend, origin: core.LifecycleOriginAutomatic, idleAutoSuspend: true,
			phase: lifecyclePhaseExecuting{}, control: control, result: suspension, upgradeWork: async.NewMutex[*core.UpgradeWork](nil), progress: newLifecycleProgress()}
		return struct{}{}
	})
	var resumed atomic.Bool
	hook := func(context.Context) { resumed.Store(true) }
	resumeProvisioningTestHook.Store(&hook)
	defer resumeProvisioningTestHook.Store(nil)
	waiters := finish.ReceiverCount()
	done := make(chan error, 1)
	go func() {
		done <- state.UpgradeContainer(t.Context(), core.ContainerUpgradeRequest{Selection: selection, AcknowledgeWritableLayerLoss: true})
	}()
	startupTestWaitUntil(t, daemonTestWait, "the wait for the suspension", func() bool { return finish.ReceiverCount() > waiters || len(done) != 0 })
	if len(done) != 0 {
		t.Fatalf("the upgrade did not wait for the suspension: %v", <-done)
	}

	_, err = store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, child.UpdatedAt, func() error { return nil })
	resumeMust(t, err)
	stopped := child
	stopped.State, stopped.Target = core.SessionStateStopped, nil
	resumeMust(t, store.SaveSuspendedSessionWithCloseKind(&stopped, core.CloseKindSuspend))
	resumeMust(t, state.ReloadController(t.Context()))
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle[childID].phase = lifecyclePhaseCompleted{value: lifecycleResult{Value: daemonLifecycleResultDone{}}}
		return struct{}{}
	})
	finish.SendReplace(&lifecycleResult{Value: daemonLifecycleResultDone{}})
	if err := <-done; err == nil || !strings.Contains(err.Error(), controller.RefuseRestartOfState(&stopped).Error()) {
		t.Errorf("container upgrade of a suspended sub-agent: %v", err)
	}
	saved, err := store.LoadSessionRestart(childID)
	resumeMust(t, err)
	_, started := os.Stat(filepath.Join(engine, "started"))
	if _, life, _, _ := state.ChildParkSnapshot(childID); life != core.ChildLifeAutoSuspended || resumed.Load() || saved != nil || started == nil {
		t.Fatalf("the refused upgrade left life=%v resumed=%v upgrade=%+v, container started %v", life, resumed.Load(), saved, started == nil)
	}
}

// requireFrenchRefusal: err is a refusal a browser reads as a 409 in its own
// language, not a failure the controller hides.
func requireFrenchRefusal(t *testing.T, err error, french string) {
	t.Helper()
	words, ok := server.CallerFailureWords(err)
	if !ok {
		t.Fatalf("%v is not a refusal the person can act on", err)
	}
	if status := server.ApiFailureFromError(t.Context(), err).Status; status != http.StatusConflict {
		t.Errorf("the refusal answers %d, want 409", status)
	}
	if got := words.In(l10n.For("fr")); got != french {
		t.Errorf("a French reader reads %q, want %q", got, french)
	}
}

// fakeUpgradeEngine puts testdata/container-upgrade.sh on the PATH as podman,
// with the session's container in it, and returns the directory it works in.
func fakeUpgradeEngine(t *testing.T, sessionID, mode string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MJ_TEST_REMOTE", dir)
	t.Setenv("MJ_TEST_ID", sessionID)
	t.Setenv("MJ_TEST_NAME", targets.ContainerUpgradeTestPlan(sessionID).Name)
	t.Setenv("MJ_TEST_MODE", mode)
	t.Setenv("MJ_TEST_BUILD", core.WorkerBuildID())
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	podman, err := os.ReadFile("testdata/container-upgrade.sh")
	resumeMust(t, err)
	core.InstallScriptOnlyFake(dir, "podman", string(podman))
	if mode == "parked-resize-stopped" || mode == "parked-resize-move-stopped" || !strings.HasPrefix(mode, "parked-resize-") && !slices.Contains([]string{"parked-running", "parked-broken", "parked-fenced", "parked-launching", "parked-settings-late"}, mode) {
		resumeMust(t, os.WriteFile(filepath.Join(dir, "killed"), nil, 0600))
	}
	return dir
}

func upgradeTestTarget(t *testing.T, sessionID string) (core.TargetLocator, core.TargetTemplate) {
	t.Helper()
	var container core.ContainerTemplate
	resumeMust(t, json.Unmarshal([]byte("{}"), &container)) // Its defaults come from decoding.
	container.Image = "target"
	return core.TargetLocatorLocalPodman{ContainerID: targets.ContainerUpgradeTestPlan(sessionID).Name, WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "workspace"}},
		core.TargetTemplateLocalPodman{ContainerTemplate: container}
}
