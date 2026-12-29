package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// capacityTestModule is `module_path!()` of the Rust test module.
const capacityTestModule = "mj_daemon::daemon::capacity::tests"

// capacityWithReservations is the Rust test helper `capacity_with_reservations`.
func capacityWithReservations(input *containerCapacityInput, sessions []*core.SessionRecord, reservations map[string]containerCapacityReservation) core.HostContainerCapacity {
	return capacityWithReservationsAfter(input, false, sessions, reservations, map[string]struct{}{}, store.RetiredContainerAllocations{})
}

// containerCapacityReservations is a copy of the reservations held now.
func (r *RuntimeState) containerCapacityReservations() map[string]containerCapacityReservation {
	return withOwner(r, func(owner *runtimeStateOwner) map[string]containerCapacityReservation {
		return maps.Clone(owner.containerReservations)
	})
}

// reserveContainerCapacity joins or installs a session's reservation.
func (r *RuntimeState) reserveContainerCapacity(t *testing.T, sessionID string, input *containerCapacityInput, allocation core.SessionResourceAllocation) containerCapacityLease {
	t.Helper()
	wanted := containerCapacityReservation{placement: core.ContainerPlacement{HostID: input.hostID}, allocation: allocation}
	lease, joined, err := r.joinedContainerCapacityLease(sessionID, wanted)
	if err != nil {
		t.Fatal(err)
	}
	if joined {
		return lease
	}
	return r.installContainerCapacityReservation(sessionID, wanted)
}

func container(cpus uint64, memoryBytes uint64) core.SessionResourceAllocation {
	return core.SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memoryBytes}
}

// podmanSource is the running Podman session the Move tests start from.
func podmanSource(id string) core.SessionRecord {
	source := store.CheckpointTestSession(id)
	source.State = core.SessionStateRunning
	source.TargetTemplateID = "podman"
	source.Target = core.TargetLocatorLocalPodman{
		ContainerID:      "container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	source.ResourceAllocation = container(8, 16<<30)
	return source
}

func TestCapacityHistoryAggregatesSamplesAndExpiresWholeMinuteBuckets(t *testing.T) {
	state := defaultCapacityReading()
	record := func(at uint64, cpuPercent *uint8, memoryUsedBytes uint64) {
		state.apply(core.DeploymentCapacityKindHost, async.Result[*core.DeploymentCapacityUsage]{Value: &core.DeploymentCapacityUsage{
			MemoryUsedBytes:  memoryUsedBytes,
			CPUPercent:       cpuPercent,
			MemoryTotalBytes: 100,
			LogicalCores:     4,
			Storage:          []core.HostStorageSample{},
		}}, at, 0)
	}
	cpu := func(percent uint8) *uint8 { return &percent }
	record(15, cpu(20), 10)
	if summary, found := state.summary(); !found || summary.WindowSeconds != 1 {
		t.Fatalf("one sample is a one second window: %+v", summary)
	}
	record(45, nil, 20)
	record(315, cpu(50), 30)
	average := 35.0
	want := core.CapacityWindowSummary{
		WindowSeconds:      301,
		SampleCount:        3,
		CPUPercentAvg:      &average,
		CPUPercentMax:      cpu(50),
		MemoryUsedBytesAvg: 20,
		MemoryUsedBytesMax: 30,
	}
	if got, found := state.summary(); !found || !reflect.DeepEqual(got, want) {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
	for minute := uint64(6); minute <= 65; minute++ {
		record(minute*60, cpu(10), 9)
	}
	retained := 0
	for _, bucket := range state.minutes {
		if bucket != nil {
			retained++
		}
	}
	if retained != 60 {
		t.Fatalf("retained %d minute buckets, want 60", retained)
	}
	average = 10.0
	want = core.CapacityWindowSummary{
		WindowSeconds:      3541,
		SampleCount:        60,
		CPUPercentAvg:      &average,
		CPUPercentMax:      cpu(10),
		MemoryUsedBytesAvg: 9,
		MemoryUsedBytesMax: 9,
	}
	if got, found := state.summary(); !found || !reflect.DeepEqual(got, want) {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
	state.apply(core.DeploymentCapacityKindHost, async.Result[*core.DeploymentCapacityUsage]{Err: errors.New("probe failed")}, 125*60, 0)
	if summary, found := state.summary(); found {
		t.Fatalf("a failed probe two hours later left a summary: %+v", summary)
	}
	if usage := state.latest.Usage; usage == nil || usage.CPUPercent == nil || *usage.CPUPercent != 10 {
		t.Fatalf("the failed probe lost the last good reading: %+v", usage)
	}
}

func TestCapacityRefusalNamesRemainingRamAndNeverPromisesAutomaticStop(t *testing.T) {
	capacity := core.HostContainerCapacity{
		Total:     core.HostContainerSize{Cpus: 24, MemoryBytes: 64 << 30},
		Reserved:  core.HostContainerSize{Cpus: 0, MemoryBytes: 12 << 30},
		Committed: core.HostContainerSize{Cpus: 20, MemoryBytes: 44 << 30},
		Remaining: core.HostContainerSize{Cpus: 4, MemoryBytes: (8 << 30) - 1},
		Complete:  true,
	}
	allocation := container(4, 16<<30)

	err := capacityRefusal(capacity, allocation, core.MemoryHardLimitReasonTargetSetting)
	refusal, found := core.RefusalOf(err)
	if !found {
		t.Fatalf("not a user-facing refusal: %v", err)
	}

	if code, ok := refusal.Code(); !ok || code != "container-capacity-exceeded" {
		t.Fatalf("code = %q", code)
	}
	if !strings.Contains(refusal.Message(), "7.9 GiB left") {
		t.Fatalf("message %q does not name the RAM left", refusal.Message())
	}
	if !strings.Contains(refusal.Message(), "does not stop sessions automatically") {
		t.Fatalf("message %q promises an automatic stop", refusal.Message())
	}
}

// Hard-won: #1375: summed cgroup ceilings refused idle Podman hosts.
// Hard-won: ea55df324: a queued Move reserved a conflicting launch before the owning Resume.
func TestSharedAdmissionPreservesAppleRamAndWarnsForCgroupOvercommit(t *testing.T) {
	const child = "MJ_TEST_SHARED_CONTAINER_ADMISSION"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(capacityTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "shared-container-admission").
			IsolatedStore(t.TempDir()))
		return
	}
	skipWhenUnported(t, func() {
		ctx := t.Context()
		installIsolatedWriter(t)
		config := core.DefaultConfig()
		template := core.ContainerTemplate{Image: "unused-test-image"}
		config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: template}
		config.Targets["apple"] = core.TargetTemplateAppleContainer{ContainerTemplate: template}
		hardLimit := template
		enforced := true
		hardLimit.MemoryHardLimit = &enforced
		config.Targets["strict-podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: hardLimit}
		config.Targets["strict-docker"] = core.TargetTemplateLocalDocker{ContainerTemplate: hardLimit}
		config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
		checkout, _, _ := controller.CheckoutWithNetworkRemote(t)
		config.Bundles["project"] = store.LocalBundle(checkout)
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}
		state := testRuntimeStateFollowingStore(t)
		// Hard-won: 5e70f76a1: admission fixtures omitted the serving profile catalog.
		state.profileCatalog.Set(profilecatalog.NewProfileCatalog(ctx))
		targetIDs := []string{"podman", "apple", "strict-podman", "strict-docker"}
		target := core.DeploymentCapacityTarget{
			ID:        "local",
			Host:      "local",
			TargetIDs: targetIDs,
			Kind:      core.DeploymentCapacityKindHost,
			Local:     true,
		}
		usage := core.DeploymentCapacityUsage{
			CPUPercent:       ptrTo(uint8(0)),
			MemoryTotalBytes: 40 << 30,
			LogicalCores:     4,
			Storage:          []core.HostStorageSample{},
		}
		targetsTx, _ := async.NewWatch(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}})
		reading := defaultCapacityReading()
		reading.latest.Usage = &usage
		_, states := async.NewWatch(capacityReadings{"local": reading})
		refresh, _ := async.NewWatch(uint64(0))
		if !state.capacity.Set(capacityFeed{targets: targetsTx.Subscribe(), states: states, refresh: refresh}) {
			t.Fatal("the capacity feed was already set")
		}
		allocation := func(memoryGiB uint64) core.SessionResourceAllocation {
			return container(4, memoryGiB<<30)
		}
		initial, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "apple", allocation: allocation(24)})
		if err != nil {
			t.Fatal(err)
		}
		if _, free := state.containerAdmission.TryLock(); free {
			t.Fatal("create holds admission until registration")
		}
		workspace, err := store.CreateWorkspace("capacity")
		if err != nil {
			t.Fatal(err)
		}
		busy := runtimeTestSession("busy", workspace.ID, core.SessionStateProvisioning)
		busy.TargetTemplateID = "apple"
		busy.Target = nil
		busy.ResourceAllocation = allocation(24)
		if err := store.SaveSession(&busy); err != nil {
			t.Fatal(err)
		}
		initial.Drop()

		for _, entry := range []struct {
			target string
			reason string
		}{
			{"apple", "Apple containers do not give freed memory back to macOS"},
			{"strict-podman", "this target is configured to enforce RAM limits"},
			{"strict-docker", "this target is configured to enforce RAM limits"},
		} {
			for _, sessionID := range []*string{nil, ptrTo("resume"), ptrTo("move")} {
				replaced := map[string]struct{}{}
				if sessionID != nil && *sessionID == "move" {
					replaced["move"] = struct{}{}
				}
				admission, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: entry.target, allocation: allocation(16), sessionID: sessionID, replaced: replaced})
				if err == nil {
					admission.Drop()
					t.Fatalf("RAM overcommit must refuse create, resume and move on %s", entry.target)
				}
				refusal, found := core.RefusalOf(err)
				if !found {
					t.Fatalf("not a user-facing refusal: %v", err)
				}
				if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
					t.Fatalf("code = %q", code)
				}
				if !strings.Contains(refusal.Message(), entry.reason) {
					t.Fatalf("message %q does not say %q", refusal.Message(), entry.reason)
				}
				if strings.Contains(refusal.Message(), "macOS") != (entry.target == "apple") {
					t.Fatalf("message %q names macOS wrongly for %s", refusal.Message(), entry.target)
				}
				if strings.Contains(refusal.Message(), "Nitro") {
					t.Fatalf("message %q names Nitro", refusal.Message())
				}
			}
		}
		// Drive the actual daemon entry points too, so a caller cannot silently
		// bypass the common admission function in a later refactor.
		allocationJSON, err := json.Marshal(allocation(16))
		if err != nil {
			t.Fatal(err)
		}
		var create client.CreateSessionRequest
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{
			"remember_launch_choices": false, "remember_container_size": false,
			"create_managed_worktree": false, "subagents": {"mode": "none"},
			"no_project_memory": false, "no_github_events": false,
			"workspace_id": %q, "profile_id": "codex", "bundle_id": "project",
			"target_template_id": "apple", "title": "capacity refusal",
			"additional_mounts": [], "resource_allocation": %s
		}`, workspace.ID, allocationJSON)), &create); err != nil {
			t.Fatal(err)
		}
		_, err = state.startCreateSession(ctx, create)
		if err == nil {
			t.Fatal("create must refuse Apple RAM overcommit")
		}
		if refusal, found := core.RefusalOf(err); !found {
			t.Fatalf("create: not a refusal: %v", err)
		} else if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
			t.Fatalf("create code = %q, err = %v", code, err)
		}
		stopped := busy
		stopped.ID = "resumable"
		stopped.State = core.SessionStateStopped
		stopped.TargetTemplateID = "podman"
		stopped.LastProfile = "codex"
		stopped.ResourceAllocation = allocation(16)
		if err := store.SaveSession(&stopped); err != nil {
			t.Fatal(err)
		}
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
				sessions.Insert(stopped.ID, stopped)
				return nil
			})
			return struct{}{}
		})
		err = state.ResumeSession(ctx, client.ResumeSessionRequest{
			SessionID:        stopped.ID,
			WorkspaceID:      workspace.ID,
			ProfileID:        "codex",
			TargetTemplateID: "apple",
		})
		if err == nil {
			t.Fatal("resume must refuse Apple RAM overcommit")
		}
		if refusal, found := core.RefusalOf(err); !found {
			t.Fatalf("resume: not a refusal: %v", err)
		} else if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
			t.Fatalf("resume code = %q", code)
		}
		moveRequest := func(operationID string, selectionAllocation string) core.MoveSessionRequest {
			var request core.MoveSessionRequest
			if err := json.Unmarshal([]byte(fmt.Sprintf(`{
				"preparation": {
					"selection": {"session_id": %q, "target_template_id": "apple"%s},
					"source_profile_id": "codex", "source_target_template_id": "podman",
					"cross_harness": false, "active": false, "queued_commands": [],
					"fingerprint": "prepared", "operation_id": %q
				},
				"queue": null, "acknowledge_interruption": true
			}`, stopped.ID, selectionAllocation, operationID)), &request); err != nil {
				t.Fatal(err)
			}
			return request
		}
		if _, err = state.MoveSession(ctx, moveRequest("capacity-move", "")); err == nil {
			t.Fatal("move must refuse Apple RAM overcommit")
		}
		if refusal, found := core.RefusalOf(err); !found {
			t.Fatalf("move: not a refusal: %v", err)
		} else if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
			t.Fatalf("move code = %q", code)
		}

		// A later queued Move must not reserve capacity before the owning Resume.
		reserveNow := make(chan struct{})
		finish := make(chan struct{})
		admitted := make(chan error, 1)
		first, err := state.startOrJoinLifecycle(ctx, stopped.ID, lifecycleKindResume,
			func(ctx context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				select {
				case <-reserveNow:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				admission, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "podman", allocation: allocation(16), sessionID: &id})
				if err != nil {
					admitted <- fmt.Errorf("%s", errorChainText(err))
					return nil, err
				}
				admitted <- nil
				defer admission.Drop()
				select {
				case <-finish:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return daemonLifecycleResultDone{}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		control := NewLifecycleControl()
		type moveStarted struct{ err error }
		pending := make(chan moveStarted, 1)
		goLogged("the queued capacity Move", func() {
			_, err := state.startMoveSession(ctx, moveRequest("queued-capacity-move", `, "resource_allocation": `+string(mustJSON(t, allocation(4)))), control)
			pending <- moveStarted{err: err}
		})
		queuedBy := time.Now().Add(5 * time.Second)
		for {
			queued := withOwner(state, func(owner *runtimeStateOwner) bool {
				_, queued := owner.lifecycleIntents[stopped.ID]
				return queued
			})
			if queued {
				break
			}
			if time.Now().After(queuedBy) {
				t.Fatal("Move queues before the owning Resume reserves capacity")
			}
			time.Sleep(time.Millisecond)
		}
		close(reserveNow)
		capacityResult := <-admitted
		// Always release the earlier lifecycle before asserting, so a failed
		// regression cannot leave its executor waiting during test teardown.
		control.RequestCancel("cancel queued Move after the owning capacity decision")
		close(finish)
		queuedResult := <-pending
		_, firstErr := runtimeStateWaitLifecycleResult(ctx, first)
		if capacityResult != nil {
			t.Fatalf("the later Move must not preempt the owner's capacity reservation: %v", capacityResult)
		}
		if firstErr != nil {
			t.Fatal(firstErr)
		}
		if queuedResult.err == nil {
			t.Fatal("the cancelled queued Move does not run")
		}
		if len(state.containerCapacityReservations()) != 0 {
			t.Fatal("a reservation outlived its lifecycle")
		}

		launch := "podman-launch"
		held, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "podman", allocation: allocation(16), sessionID: &launch})
		if err != nil {
			t.Fatal(err)
		}
		if held.warning == nil || strings.Contains(held.warning.English(), "CPU") || !strings.Contains(held.warning.English(), "more RAM") {
			t.Fatalf("warning = %v", held.warning)
		}
		lastNotice := func() (string, int) {
			notices := state.notices.Lock()
			defer state.notices.Unlock()
			return (*notices)[len(*notices)-1].notice.Text, len(*notices)
		}
		if text, _ := lastNotice(); text != held.warning.English() {
			t.Fatalf("the launch warning was not noticed: %q", text)
		}
		_, noticeCount := lastNotice()
		joined, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "podman", allocation: allocation(16), sessionID: &launch})
		if err != nil {
			t.Fatal(err)
		}
		if _, count := lastNotice(); count != noticeCount {
			t.Fatal("joining must not duplicate launch warnings")
		}
		// A soft-budget launch must never lend its admission to an Apple
		// request, even if both templates share the physical host.
		if lent, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "apple", allocation: allocation(16), sessionID: &launch}); err == nil {
			lent.Drop()
			t.Fatal("a Podman launch lent its admission to an Apple request")
		}
		if resized, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "podman", allocation: allocation(4), sessionID: &launch}); err == nil {
			resized.Drop()
			t.Fatal("a launch with another size joined the reservation")
		}
		held.Drop()
		if _, kept := state.containerCapacityReservations()["podman-launch"]; !kept {
			t.Fatal("the joined holder lost the reservation when the first holder finished")
		}
		joined.Drop()
		appleCPU := "apple-cpu"
		admission, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "apple", allocation: allocation(4), sessionID: &appleCPU})
		if err != nil {
			t.Fatal(err)
		}
		if admission.warning != nil {
			t.Fatalf("CPU overcommit does not warn: %q", *admission.warning)
		}
		admission.Drop()

		// Missing owner sizing refuses strict targets and warns on the rest.
		busy.ResourceAllocation = nil
		if err := store.SaveSession(&busy); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{"apple", "strict-podman", "strict-docker"} {
			refused, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: target, allocation: allocation(4)})
			if err == nil {
				refused.Drop()
				t.Fatalf("an incomplete budget must refuse %s", target)
			}
			refusal, found := core.RefusalOf(err)
			if !found {
				t.Fatalf("not a user-facing refusal: %v", err)
			}
			if code, _ := refusal.Code(); code != "container-capacity-unknown" {
				t.Fatalf("code = %q", code)
			}
			if !strings.Contains(refusal.Message(), "no recorded RAM size") {
				t.Fatalf("message %q", refusal.Message())
			}
		}
		warned, err := state.admitContainerLaunch(ctx, containerLaunch{targetID: "podman", allocation: allocation(4)})
		if err != nil {
			t.Fatal(err)
		}
		if warned.warning == nil || !strings.Contains(warned.warning.English(), "no recorded size") {
			t.Fatalf("warning = %v", warned.warning)
		}
		warned.Drop()
		// No successful reading exists on this separate runtime.
		unavailable := testRuntimeState(t)
		if refused, err := unavailable.admitContainerLaunch(ctx, containerLaunch{targetID: "apple", allocation: allocation(4)}); err == nil {
			refused.Drop()
			t.Fatal("a hard-limit target without a reading must refuse")
		}
		allowed, err := unavailable.admitContainerLaunch(ctx, containerLaunch{targetID: "podman", allocation: allocation(4)})
		if err != nil {
			t.Fatal(err)
		}
		allowed.Drop()
	})
}

// installIsolatedWriter is `install_isolated_test_writer`: the child's database
// writer, which goes when the test ends.
func installIsolatedWriter(t *testing.T) {
	t.Helper()
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shut the isolated writer down: %v", err)
		}
	})
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func ptrTo[T any](value T) *T { return &value }

func TestReservationReplacesTheSameSessionsActiveCommitment(t *testing.T) {
	active := podmanSource("reserved-session")
	active.ResourceAllocation = container(2, 4<<30)
	reservations := map[string]containerCapacityReservation{
		active.ID: {
			leases:     1,
			hardMemory: false,
			placement:  core.ContainerPlacement{HostID: "local"},
			allocation: container(4, 8<<30),
		},
	}
	input := containerCapacityInput{
		memoryIsPool: false,
		hostID:       "local",
		targetIDs:    []string{"podman"},
		total:        core.HostContainerSize{Cpus: 4, MemoryBytes: 8 << 30},
	}

	capacity := capacityWithReservations(&input, []*core.SessionRecord{&active}, reservations)

	if want := (core.HostContainerSize{Cpus: 4, MemoryBytes: 8 << 30}); capacity.Committed != want {
		t.Fatalf("committed = %+v, want %+v", capacity.Committed, want)
	}
	if !capacity.Refuses(reservations[active.ID].allocation, true) {
		t.Fatal("the full reservation should refuse a second launch of its size")
	}
}

// Hard-won: d27eb9f56: a same-host Move released its running source too early.
// Hard-won: 03034132f: the reservation then kept charging it after it stopped.
func TestSameHostMoveTracksTheSourceUntilItsDurableStop(t *testing.T) {
	source := podmanSource("moving-session")
	input := containerCapacityInput{
		memoryIsPool: false,
		hostID:       "local",
		targetIDs:    []string{"podman"},
		total:        core.HostContainerSize{Cpus: 10, MemoryBytes: 40 << 30},
	}
	reservations := map[string]containerCapacityReservation{
		source.ID: {
			leases:     1,
			hardMemory: false,
			placement:  core.ContainerPlacement{HostID: "local"},
			allocation: container(2, 4<<30),
		},
	}

	capacity := capacityWithReservations(&input, []*core.SessionRecord{&source}, reservations)

	if capacity.Committed.Cpus != 8 {
		t.Fatalf("committed cpus = %d, want 8", capacity.Committed.Cpus)
	}
	if capacity.Remaining.Cpus != 2 {
		t.Fatalf("remaining cpus = %d, want 2", capacity.Remaining.Cpus)
	}

	stopped := source
	stopped.State = core.SessionStateStopped
	capacity = capacityWithReservations(&input, []*core.SessionRecord{&stopped}, reservations)
	if capacity.Committed.Cpus != 2 {
		t.Fatalf("committed cpus after the stop = %d, want 2", capacity.Committed.Cpus)
	}
	if capacity.Remaining.Cpus != 8 {
		t.Fatalf("remaining cpus after the stop = %d, want 8", capacity.Remaining.Cpus)
	}

	destination := source
	destination.State = core.SessionStateProvisioning
	destination.Target = nil
	destination.ResourceAllocation = container(2, 4<<30)
	capacity = capacityWithReservations(&input, []*core.SessionRecord{&destination}, reservations)
	if capacity.Committed.Cpus != 2 {
		t.Fatalf("committed cpus at the destination = %d, want 2", capacity.Committed.Cpus)
	}
	if capacity.Remaining.Cpus != 8 {
		t.Fatalf("remaining cpus at the destination = %d, want 8", capacity.Remaining.Cpus)
	}
}

// Hard-won: d27eb9f56: a cross-host Move could release its source host early.
func TestCrossHostMoveChargesEachDeploymentHostOnce(t *testing.T) {
	source := podmanSource("moving-session")
	source.Target = core.TargetLocatorSshPodman{Host: "podman", ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	reservations := map[string]containerCapacityReservation{
		source.ID: {
			leases:     1,
			hardMemory: false,
			placement:  core.ContainerPlacement{HostID: "ssh:docker"},
			allocation: container(4, 8<<30),
		},
	}
	input := func(targetID string) *containerCapacityInput {
		return &containerCapacityInput{
			memoryIsPool: false,
			hostID:       "ssh:" + targetID,
			targetIDs:    []string{targetID},
			total:        core.HostContainerSize{Cpus: 10, MemoryBytes: 40 << 30},
		}
	}

	sourceCapacity := capacityWithReservations(input("podman"), []*core.SessionRecord{&source}, reservations)
	destinationCapacity := capacityWithReservations(input("docker"), []*core.SessionRecord{&source}, reservations)

	if sourceCapacity.Committed.Cpus != 8 {
		t.Fatalf("source host committed %d cpus, want 8", sourceCapacity.Committed.Cpus)
	}
	if destinationCapacity.Committed.Cpus != 4 {
		t.Fatalf("destination host committed %d cpus, want 4", destinationCapacity.Committed.Cpus)
	}

	stopped := source
	stopped.State = core.SessionStateStopped
	retiredSource := capacityWithReservations(input("podman"), []*core.SessionRecord{&stopped}, reservations)
	if retiredSource.Committed.Cpus != 0 {
		t.Fatalf("a stopped source still commits %d cpus", retiredSource.Committed.Cpus)
	}
}

// Hard-won: d27eb9f56: destination admission counted a same-host source twice.
func TestSameHostMoveAdmissionDoesNotDoubleCountTheSource(t *testing.T) {
	source := podmanSource("moving-session")
	input := containerCapacityInput{
		memoryIsPool: false,
		hostID:       "local",
		targetIDs:    []string{"podman"},
		total:        core.HostContainerSize{Cpus: 10, MemoryBytes: 40 << 30},
	}
	replaced := map[string]struct{}{source.ID: {}}

	capacity := capacityWithReservationsAfter(&input, false, []*core.SessionRecord{&source}, map[string]containerCapacityReservation{}, replaced, store.RetiredContainerAllocations{})

	if capacity.Refuses(container(9, 18<<30), true) {
		t.Fatalf("the replaced source still counts: %+v", capacity)
	}
}

// Hard-won: d27eb9f56: a joined web Move lease deleted the owner's reservation.
// Hard-won: #1375: the first holder could finish while a join still needed its reservation.
func TestJoinedLeaseCannotRemoveTheOwningReservation(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	input := containerCapacityInput{
		memoryIsPool: false,
		hostID:       "local",
		targetIDs:    []string{"podman"},
		total:        core.HostContainerSize{Cpus: 8, MemoryBytes: 16 << 30},
	}
	allocation := container(2, 4<<30)

	for _, ownerFinishesFirst := range []bool{false, true} {
		owner := state.reserveContainerCapacity(t, "session", &input, allocation)
		joined := state.reserveContainerCapacity(t, "session", &input, allocation)
		first, last := joined, owner
		if ownerFinishesFirst {
			first, last = owner, joined
		}
		first.Drop()
		if _, kept := state.containerCapacityReservations()["session"]; !kept {
			t.Fatalf("the reservation went with the first holder (owner first: %v)", ownerFinishesFirst)
		}
		last.Drop()
		if _, kept := state.containerCapacityReservations()["session"]; kept {
			t.Fatalf("the reservation outlived its last holder (owner first: %v)", ownerFinishesFirst)
		}
	}
}

// Hard-won: d27eb9f56: the terminal feed omitted daemon-only reservations.
// Hard-won: 8c88175f7: every update scanned historical sessions for each host.
// Hard-won: 2d2476348: retained revisions duplicated unchanged host rows.
func TestRuntimeCapacityProjectionIncludesTheMoveReservation(t *testing.T) {
	const host = "runtime-capacity-sharing"
	isolateTestStore(t)
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{
		"podman": core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}},
	}
	hosts := targets.CapacityHosts(&config, core.NewStateState().Sessions.Values())
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: core.NewStateState()})
	skipWhenUnported(t, func() {
		target := core.DeploymentCapacityTarget{
			ID:        "local",
			Host:      host,
			TargetIDs: []string{"podman"},
			Kind:      core.DeploymentCapacityKindHost,
			Local:     true,
		}
		usage := core.DeploymentCapacityUsage{
			CPUPercent:       ptrTo(uint8(20)),
			MemoryUsedBytes:  8 << 30,
			MemoryTotalBytes: 40 << 30,
			LogicalCores:     10,
			Storage:          []core.HostStorageSample{},
		}
		probes, probesRx := async.NewWatch(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}})
		defer probesRx.Close()
		reading := defaultCapacityReading()
		reading.latest.Usage = &usage
		latest, latestRx := async.NewWatch(capacityReadings{"local": reading})
		refresh, refreshRx := async.NewWatch(uint64(0))
		defer refreshRx.Close()
		if !state.capacity.Set(capacityFeed{targets: probes.Subscribe(), states: latestRx, refresh: refresh}) {
			t.Fatal("the capacity feed was already set")
		}
		// Readers hold the published map, so an edit publishes a copy.
		editReading := func(edit func(reading *capacityReading)) {
			latest.SendModify(func(states *capacityReadings) {
				next := make(capacityReadings, len(*states))
				for id, held := range *states {
					next[id] = held.clone()
				}
				held := next["local"]
				edit(&held)
				next["local"] = held
				*states = next
			})
		}
		// The same storage publication supplies the session warnings and the
		// host rows. Retained revisions should share unchanged host rows.
		storageSample := func(free uint64) core.HostStorageSample {
			return targets.TestStorageSample(host, free, 30<<30)
		}
		targets.RecordSamples([]core.HostStorageSample{storageSample(20 << 30)}, 100)
		publication := func() wiretypes.RuntimeMetadata {
			projection, err := state.runtimePublication()
			if err != nil {
				t.Fatal(err)
			}
			return projection.Metadata
		}
		before := publication()
		state.publishRevision()
		unchanged := publication()
		if !before.HostCapacities.PtrEq(unchanged.HostCapacities) {
			t.Fatal("an unrelated revision republished the host rows")
		}
		if got := (*before.HostCapacities.Get())[0].Reading.Filesystems[0].AvailableBytes; got != 20<<30 {
			t.Fatalf("available = %d, want %d", got, uint64(20<<30))
		}
		targets.RecordSamples([]core.HostStorageSample{storageSample(0)}, 101)
		changed := publication()
		if before.HostCapacities.PtrEq(changed.HostCapacities) {
			t.Fatal("a new storage sample kept the old host rows")
		}
		var storage *core.TargetStorageView
		for index := range *changed.Storage.Get() {
			if view := &(*changed.Storage.Get())[index]; view.Host == host {
				storage = view
			}
		}
		if storage == nil {
			t.Fatal("the storage views omit the host")
		}
		row := (*changed.HostCapacities.Get())[0].Reading.Filesystems[0]
		if row.AvailableBytes != 0 {
			t.Fatalf("available = %d, want 0", row.AvailableBytes)
		}
		if row.Condition != storage.Filesystems[0].Condition {
			t.Fatalf("row condition %v, storage condition %v", row.Condition, storage.Filesystems[0].Condition)
		}
		if got := (*before.HostCapacities.Get())[0].Reading.Filesystems[0].AvailableBytes; got != 20<<30 {
			t.Fatalf("a held publication changed: available = %d", got)
		}

		probes.SendModify(func(inputs *capacityProbeSet) { inputs.refreshGeneration = 1 })
		if pending := publication(); !(*pending.HostCapacities.Get())[0].Refreshing {
			t.Fatal("a requested refresh is not pending")
		}
		editReading(func(reading *capacityReading) { reading.latest.AnsweredRefresh = 1 })
		if finished := publication(); (*finished.HostCapacities.Get())[0].Refreshing {
			t.Fatal("an answered refresh is still pending")
		}

		input := containerCapacityInput{
			memoryIsPool: false,
			hostID:       "local",
			targetIDs:    []string{"podman"},
			total:        core.HostContainerSize{Cpus: 10, MemoryBytes: 40 << 30},
		}
		source := podmanSource("moving-session")
		sessions := core.NewStateState()
		sessions.Sessions.Insert(source.ID, source)
		lease := state.reserveContainerCapacity(t, source.ID, &input, container(9, 18<<30))

		for index := 0; index < 6_000; index++ {
			stopped := source
			stopped.ID = fmt.Sprintf("history-%06d", index)
			stopped.State = core.SessionStateStopped
			sessions.Sessions.Insert(stopped.ID, stopped)
		}
		var publisher containerCapacityProjection
		retired := store.RetiredContainerAllocations{}
		hostProjection := newHostCapacityProjection(state.capacityFeed())
		publish := func() core.SharedSnapshot[map[string]wiretypes.RuntimeContainerCapacity] {
			hostProjection.project(hosts)
			return publisher.project(hostProjection.inputs, &sessions.Sessions, state.containerCapacityReservations(), retired)
		}
		projection := publish()

		if got, want := (*projection.Get())["local"].Capacity.Committed, (core.HostContainerSize{Cpus: 9, MemoryBytes: 18 << 30}); got != want {
			t.Fatalf("committed = %+v, want %+v", got, want)
		}
		if got := (*projection.Get())["local"].Capacity.Remaining.Cpus; got != 1 {
			t.Fatalf("remaining cpus = %d, want 1", got)
		}
		if got := publisher.owners.Len(); got != 1 {
			t.Fatalf("the publisher tracks %d owners, want 1", got)
		}
		for index := 0; index < 20; index++ {
			sessions.Sessions.GetMut("history-000001").Title = fmt.Sprintf("history %d", index)
			sessions.Sessions.GetMut(source.ID).Title = fmt.Sprintf("live %d", index)
			if !projection.PtrEq(publish()) {
				t.Fatalf("title edit %d republished the capacity", index)
			}
		}
		lease.Drop()
		released := publish()
		if got := (*released.Get())["local"].Capacity.Committed.Cpus; got != 8 {
			t.Fatalf("committed cpus after the release = %d, want 8", got)
		}
		if got := (*projection.Get())["local"].Capacity.Committed.Cpus; got != 9 {
			t.Fatalf("held publication stays immutable: committed cpus = %d, want 9", got)
		}
		sessions.Sessions.GetMut(source.ID).State = core.SessionStateStopped
		stopped := publish()
		if got := (*stopped.Get())["local"].Capacity.Committed.Cpus; got != 0 {
			t.Fatalf("committed cpus after the stop = %d, want 0", got)
		}
		editReading(func(reading *capacityReading) {
			resized := *reading.latest.Usage
			resized.LogicalCores = 12
			reading.latest.Usage = &resized
		})
		resized := publish()
		if got := (*resized.Get())["local"].Capacity.Remaining.Cpus; got != 12 {
			t.Fatalf("remaining cpus after the resize = %d, want 12", got)
		}
		editReading(func(reading *capacityReading) {
			pool := *reading.latest.Usage
			pool.MemoryPool = true
			reading.latest.Usage = &pool
		})
		for _, cpus := range []uint64{4, 6} {
			source.TargetRuntime = &core.TargetRuntimeSettings{ContainerSettings: &core.ContainerSettings{
				UnconfirmedResize: &core.SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: 12 << 30},
			}}
			sessions.Sessions.Insert(source.ID, source)
			pending := publish()
			if got := (*pending.Get())["local"].Capacity.Committed.Cpus; got != cpus {
				t.Errorf("projected CPUs = %d, want pending %d", got, cpus)
			}
		}
		if got := *publisher.project(nil, &sessions.Sessions, state.containerCapacityReservations(), retired).Get(); len(got) != 0 {
			t.Fatalf("a configuration with no targets published %d hosts", len(got))
		}
	})
}

func TestRetiredHarnessCapacityTracksOwnedContainersThroughReclamation(t *testing.T) {
	const child = "MJ_TEST_RETIRED_HARNESS_CAPACITY"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(capacityTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "retired-harness-capacity").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "nitro"}, ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	runtime := testRuntimeStateFollowingStore(t)
	hosts := targets.CapacityHosts(&config, core.NewStateState().Sessions.Values())
	targetsTx, _ := async.NewWatch(capacityProbeSet{targets: hosts})
	reading := defaultCapacityReading()
	nitro, _ := capacityHostOf(hosts, "nitro")
	reading.source = nitro.StableIdentity
	reading.latest.Usage = &core.DeploymentCapacityUsage{LogicalCores: 8, MemoryTotalBytes: 16 << 30, MemoryPool: true}
	_, states := async.NewWatch(capacityReadings{"ssh:nitro": reading})
	refresh, _ := async.NewWatch(uint64(0))
	if !runtime.capacity.Set(capacityFeed{targets: targetsTx.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("the capacity feed was already set")
	}
	input := containerCapacityInput{
		hostID:       "ssh:nitro",
		targetIDs:    []string{"nitro"},
		total:        core.HostContainerSize{Cpus: 8, MemoryBytes: 16 << 30},
		memoryIsPool: true,
	}
	capacity := func() core.HostContainerCapacity {
		committed, err := store.WriterCommittedState()
		if err != nil || committed == nil {
			t.Fatalf("committed state: %v, %v", committed, err)
		}
		return capacityWithReservationsAfter(
			&input, false,
			slices.Collect(committed.State.Sessions.Values()),
			map[string]containerCapacityReservation{},
			map[string]struct{}{},
			committed.RetiredContainerAllocations,
		)
	}

	for _, entry := range []struct {
		id         string
		allocation core.SessionResourceAllocation
	}{
		{"retired-sized", container(2, 4<<30)},
		{"retired-unknown", nil},
	} {
		session := store.CheckpointTestSession(entry.id)
		session.State = core.SessionStateStopped
		session.TargetTemplateID = "nitro"
		session.ResourceAllocation = entry.allocation
		session.Target = core.TargetLocatorSshNitro{Host: "nitro", ContainerID: "mj-" + entry.id}
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		if err := store.RetireTestHarness(entry.id); err != nil {
			t.Fatal(err)
		}

		active := capacity()
		if admission, err := runtime.admitContainerLaunch(t.Context(), containerLaunch{targetID: "nitro", allocation: container(2, 14<<30)}); err == nil {
			admission.Drop()
			t.Fatalf("%s: admission ignored the retired container", entry.id)
		}
		if active.Complete != (session.ResourceAllocation != nil) {
			t.Fatalf("%s: complete = %v", entry.id, active.Complete)
		}
		if active.Complete {
			if want := (core.HostContainerSize{Cpus: 2, MemoryBytes: 4 << 30}); active.Committed != want {
				t.Fatalf("%s: committed = %+v, want %+v", entry.id, active.Committed, want)
			}
		} else if active.Remaining.MemoryBytes != 0 {
			t.Fatalf("%s: an unknown size leaves %d bytes", entry.id, active.Remaining.MemoryBytes)
		}
		environment, err := store.SessionEnvironment(entry.id)
		if err != nil || environment == nil {
			t.Fatalf("%s: environment: %v, %v", entry.id, environment, err)
		}
		if _, _, err := store.BeginEnvironmentRetirement(environment.ID); err != nil {
			t.Fatal(err)
		}
		if got := capacity(); got != active {
			t.Fatalf("%s: a retirement in progress changed the capacity: %+v, want %+v", entry.id, got, active)
		}
		if err := store.FinishEnvironmentRetirement(environment.ID); err != nil {
			t.Fatal(err)
		}
		reclaimed := capacity()
		if !reclaimed.Complete {
			t.Fatalf("%s: a reclaimed container leaves the budget incomplete", entry.id)
		}
		if reclaimed.Remaining != input.total {
			t.Fatalf("%s: remaining = %+v, want %+v", entry.id, reclaimed.Remaining, input.total)
		}
		admission, err := runtime.admitContainerLaunch(t.Context(), containerLaunch{targetID: "nitro", allocation: container(2, 14<<30)})
		if err != nil {
			t.Fatalf("%s: admission after reclamation: %v", entry.id, err)
		}
		admission.Drop()
	}
	publication := runtime.committed.Borrow()
	runtime.committed.SendReplace(store.CommittedPublication{Err: "test publication failure"})
	defer runtime.committed.SendReplace(publication)
	if admission, err := runtime.admitContainerLaunch(t.Context(), containerLaunch{targetID: "nitro", allocation: container(2, 4<<30)}); err == nil {
		admission.Drop()
		t.Fatal("admission ignored the publication failure")
	} else if !strings.Contains(err.Error(), "test publication failure") {
		t.Fatalf("admission publication error = %v", err)
	}
}

// A create that names no size, or only part of one, is sized inside admission
// from admission's own capacity sample, and the session records that size.
func TestCreateWithoutAFullSizeRecordsTheDefaultAdmissionResolved(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, core.CurrentDataLayout().Root()+"/unused-size-profile")
	enforced := true
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}}
	config.Targets["strict"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: &enforced}}
	config.Targets["bare"] = core.TargetTemplateLocalBare{}
	bundleCPUs, bundleMemory, github := "20", "64g", "https://github.com/example/p1.git"
	config.Bundles["sized"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		CPUs:         &bundleCPUs,
		Memory:       &bundleMemory,
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("default sizes")
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateFollowingStore(t)
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))

	create := func(target string, override core.ContainerSizeOverride) (core.SessionResourceAllocation, error) {
		t.Helper()
		// The held publication keeps the launch from provisioning.
		publisher, publication := async.NewOneshot[async.Result[struct{}]]()
		defer publisher.Drop()
		control := NewLifecycleControl()
		registered, _, _, err := state.StartCreateSessionControlled(t.Context(), client.CreateSessionRequest{
			RememberContainerSize: true,
			Subagents:             &core.SubagentPolicy{Mode: core.SubagentPolicyNone},
			WorkspaceID:           workspace.ID,
			ProfileID:             "codex",
			BundleID:              "sized",
			TargetTemplateID:      target,
			AdditionalMounts:      []core.AdditionalMount{},
			Title:                 "default size",
		}, control, publication, nil, false, override, false)
		if err != nil {
			return nil, err
		}
		control.RequestCancel("the size is recorded")
		publisher.Drop()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		state.waitCreateOutcome(ctx, registered.Session.ID)
		return registered.Session.ResourceAllocation, nil
	}
	expect := func(target string, override core.ContainerSizeOverride, want core.SessionResourceAllocation) {
		t.Helper()
		got, err := create(target, override)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s: recorded size = %#v, want %#v", target, got, want)
		}
	}

	// No reading and no hard limit: the default is recorded unclamped, never
	// left out for the engine to take from the target's own settings.
	expect("podman", core.ContainerSizeOverride{}, container(20, 64<<30))

	target := core.DeploymentCapacityTarget{
		ID: "local", Host: "local", TargetIDs: []string{"podman", "strict"}, Kind: core.DeploymentCapacityKindHost, Local: true,
	}
	reading := defaultCapacityReading()
	reading.latest.Usage = &core.DeploymentCapacityUsage{
		CPUPercent: ptrTo(uint8(0)), MemoryTotalBytes: 40 << 30, MemoryPool: true, LogicalCores: 4, Storage: []core.HostStorageSample{},
	}
	targetsTx, _ := async.NewWatch(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target}})
	statesTx, states := async.NewWatch(capacityReadings{"local": reading})
	refresh, _ := async.NewWatch(uint64(0))
	unsampled := func(_ context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		t.Errorf("sampled %s, which has a reading", target.ID)
		return core.DeploymentCapacityUsage{}, false, errors.New("unexpected sample")
	}
	collect := unsampled
	probes := newCapacityProbeState()
	if !state.capacity.Set(capacityFeed{targets: targetsTx.Subscribe(), states: states, refresh: refresh, probes: probes,
		collect: func(ctx context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
			return collect(ctx, target)
		},
	}) {
		t.Fatal("the capacity feed was already set")
	}
	// An enforced limit gets the default clamped to the host.
	expect("strict", core.ContainerSizeOverride{}, container(4, 40<<30))
	// The request names no size and asks to save it: the resolved one is saved.
	remembered, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if size, _ := remembered.ContainerSizes.Get("local"); size != (core.HostContainerSize{Cpus: 4, MemoryBytes: 40 << 30}) {
		t.Fatalf("remembered size = %+v, want the resolved size", size)
	}
	expect("podman", core.ContainerSizeOverride{Cpus: ptrTo(uint64(2))}, container(2, 40<<30))
	_, err = create("podman", core.ContainerSizeOverride{Cpus: ptrTo(uint64(5))})
	if _, refused := core.RefusalOf(err); !refused {
		t.Fatalf("a named size over the host's total: %v, want a refusal", err)
	}
	// The target moves to another host while the feed still lists it under the
	// old one: the launch is sized from a sample of the new host.
	config.Targets["strict"] = core.TargetTemplateSshPodman{
		SSH:               core.SshConnection{Host: "elsewhere"},
		ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: &enforced},
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	moved := containerLaunch{targetID: "strict", defaultForBundle: ptrTo("sized")}
	probed := func(target core.DeploymentCapacityTarget) string {
		return target.ID + " " + strings.Join(target.TargetIDs, ",") + " " + target.StableIdentity.Connections[0].SSH.Destination
	}
	collect = func(_ context.Context, target core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		if got := probed(target); got != "ssh:elsewhere strict elsewhere" || len(target.Probes) != 1 {
			t.Errorf("sampled %q with %d probes, want the new host", got, len(target.Probes))
		}
		return core.DeploymentCapacityUsage{MemoryTotalBytes: 24 << 30, MemoryPool: true, LogicalCores: 3}, true, nil
	}
	sampled, err := state.admitContainerLaunch(t.Context(), moved)
	if err != nil {
		t.Fatal(err)
	}
	sampled.Drop()
	if want := container(3, 24<<30); sampled.allocation != want {
		t.Fatalf("size on the new host = %#v, want %#v", sampled.allocation, want)
	}
	// A failed sample still refuses an enforced limit, and a cancelled launch
	// does not wait for the sample.
	collect = func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		return core.DeploymentCapacityUsage{}, false, errors.New("unreachable")
	}
	if admission, err := state.admitContainerLaunch(t.Context(), moved); err == nil {
		admission.Drop()
		t.Fatalf("admitted %#v without a reading of the new host", admission.allocation)
	} else if _, refused := core.RefusalOf(err); !refused {
		t.Fatalf("a new host that cannot be read: %v, want a refusal", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	collect = func(ctx context.Context, _ core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		cancel()
		<-ctx.Done()
		return core.DeploymentCapacityUsage{}, false, ctx.Err()
	}
	if admission, err := state.admitContainerLaunch(cancelled, moved); !errors.Is(err, context.Canceled) {
		admission.Drop()
		t.Fatalf("a cancelled launch: %v, want its cancellation", err)
	}
	collect = unsampled
	elsewhere := defaultCapacityReading()
	elsewhere.latest.Usage = &core.DeploymentCapacityUsage{
		CPUPercent: ptrTo(uint8(0)), MemoryTotalBytes: 16 << 30, MemoryPool: true, LogicalCores: 2, Storage: []core.HostStorageSample{},
	}
	newHost, _ := capacityHostOf(targets.CapacityHosts(&config, core.NewStateState().Sessions.Values()), "strict")
	elsewhere.source = newHost.StableIdentity
	statesTx.SendReplace(capacityReadings{"local": reading, "ssh:elsewhere": elsewhere})
	target.TargetIDs = []string{"podman"}
	targetsTx.SendReplace(capacityProbeSet{targets: []core.DeploymentCapacityTarget{target, newHost}})
	// The poller is waiting before it tries this host again. A launch that uses
	// the older reading still ends the wait.
	for range 2 {
		probes.settle(newHost, 0, errors.New("unreachable"))
	}
	admission, err := state.admitContainerLaunch(t.Context(), moved)
	if err != nil {
		t.Fatal(err)
	}
	admission.Drop()
	if want := container(2, 16<<30); admission.allocation != want {
		t.Fatalf("size on the new host = %#v, want %#v", admission.allocation, want)
	}
	if admitted, _, _ := probes.admitRound(&newHost); !admitted {
		t.Fatal("a launch on a failing host left its wait in place")
	}
	// The host keeps its name but is reached another way, or runs another
	// runtime. The feed still holds the reading from before, which describes
	// another machine or another kind of memory, so the launch is sampled.
	strict := core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: &enforced}
	for _, change := range []struct {
		name     string
		template core.TargetTemplate
	}{
		{"port", core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "elsewhere", ExtraArgs: []string{"-p", "2222"}}, ContainerTemplate: strict}},
		{"user", core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "elsewhere", User: ptrTo("other")}, ContainerTemplate: strict}},
		{"runtime", core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "elsewhere"}, ContainerTemplate: strict}},
	} {
		config.Targets["strict"] = change.template
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}
		samples := 0
		collect = func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
			samples++
			return core.DeploymentCapacityUsage{MemoryTotalBytes: 12 << 30, MemoryPool: true, LogicalCores: 3}, true, nil
		}
		admission, err := state.admitContainerLaunch(t.Context(), moved)
		if err != nil {
			t.Fatalf("%s change: %v", change.name, err)
		}
		admission.Drop()
		if want := container(3, 12<<30); admission.allocation != want || samples != 1 {
			t.Fatalf("size after a %s change = %#v with %d samples, want %#v with 1", change.name, admission.allocation, samples, want)
		}
	}
	collect = unsampled

	_, err = create("bare", core.ContainerSizeOverride{Cpus: ptrTo(uint64(2))})
	if refusal, refused := core.RefusalOf(err); !refused || !strings.Contains(refusal.Message(), "not a container target") {
		t.Fatalf("a named size on a target that takes none: %v, want a refusal", err)
	}

	// The RAM limit becomes enforced between admission and registration: the
	// launch is admitted again under the new rule and refused. The local
	// host's RAM is its own now, which the Podman target's session draws on
	// (a Nitro pool is charged to sandboxes only).
	statesTx.SendReplace(capacityReadings{"local": func() capacityReading {
		reading := defaultCapacityReading()
		reading.latest.Usage = &core.DeploymentCapacityUsage{
			CPUPercent: ptrTo(uint8(0)), MemoryTotalBytes: 40 << 30, LogicalCores: 4, Storage: []core.HostStorageSample{},
		}
		return reading
	}()})
	busy := runtimeTestSession("busy", workspace.ID, core.SessionStateProvisioning)
	busy.TargetTemplateID = "podman"
	busy.Target = nil
	busy.ResourceAllocation = container(2, 24<<30)
	if err := store.SaveSession(&busy); err != nil {
		t.Fatal(err)
	}
	const hook = "fresh_create_after_capacity"
	hooks := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_TEST_HOOK_DIR", hooks)
	before, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	refused := make(chan error, 1)
	go func() {
		_, err := create("podman", core.ContainerSizeOverride{})
		refused <- err
	}()
	pollDaemonTest(t, daemonTestWait, "capacity admission", func() bool {
		_, err := os.Stat(filepath.Join(hooks, hook+".reached"))
		return err == nil
	})
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: &enforced}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, hook+".continue"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err = <-refused
	if refusal, ok := core.RefusalOf(err); !ok {
		t.Fatalf("the reconfigured target: %v, want a refusal", err)
	} else if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
		t.Fatalf("code = %q", code)
	}
	after, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if after.Sessions.Len() != before.Sessions.Len() {
		t.Fatal("a refused launch registered a session")
	}
}

// Hard-won: #2388: a target that moved to another host took the containers
// created on the old host with it, so the new host was charged for them and the
// old one was not.
func TestContainersStayChargedToTheHostTheyWereCreatedOn(t *testing.T) {
	on := func(host string) core.TargetLocator {
		return core.TargetLocatorSshPodman{Host: host, ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	}
	access := func(host string) *core.TargetRuntimeSettings {
		runtime := core.TargetRuntimeSettingsFromTemplate(sshPodman(core.SshConnection{Host: host}))
		return &runtime
	}
	// The one target, "podman", is configured on host b now. Each record names it.
	record := func(edit func(*core.SessionRecord)) []*core.SessionRecord {
		session := podmanSource("session")
		session.Target, session.TargetRuntime = on("a"), access("a")
		edit(&session)
		return []*core.SessionRecord{&session}
	}
	provisioning := func(runtime *core.TargetRuntimeSettings) []*core.SessionRecord {
		return record(func(session *core.SessionRecord) {
			session.State, session.Target, session.TargetRuntime = core.SessionStateProvisioning, nil, runtime
		})
	}
	reservedOn := func(host string, size core.SessionResourceAllocation) map[string]containerCapacityReservation {
		return map[string]containerCapacityReservation{"session": {leases: 1, placement: core.ContainerPlacement{HostID: "ssh:" + host}, allocation: size}}
	}
	retired := func(charges ...core.ContainerCharge) store.RetiredContainerAllocations {
		allocations := core.NewSnapshotMap[string, []core.ContainerCharge]()
		allocations.Insert("retired", charges)
		return allocations
	}
	unchanged := func(*core.SessionRecord) {}
	for _, entry := range []struct {
		name         string
		sessions     []*core.SessionRecord
		reservations map[string]containerCapacityReservation
		retired      store.RetiredContainerAllocations
		want         string
	}{
		{name: "running, created on a", sessions: record(unchanged), want: "a=8 b=0"},
		{name: "running, created on b", sessions: record(func(s *core.SessionRecord) { s.Target = on("b") }), want: "a=0 b=8"},
		{name: "running on this machine before the target moved", sessions: record(func(s *core.SessionRecord) {
			s.Target = core.TargetLocatorLocalDocker{ContainerID: "container"}
		}), want: "a=0 b=0"},
		{name: "provisioning on a", sessions: provisioning(access("a")), want: "a=8 b=0"},
		{name: "provisioning with no access recorded yet", sessions: provisioning(nil), want: "a=0 b=8"},
		{name: "resume provisioning where it was admitted", sessions: provisioning(access("a")), reservations: reservedOn("a", container(8, 16<<30)), want: "a=8 b=0"},
		{name: "resume finished where it was admitted", sessions: record(unchanged), reservations: reservedOn("a", container(8, 16<<30)), want: "a=8 b=0"},
		// #2249: a launch admitted for a can create its container on b.
		{name: "resume landed on another host", sessions: provisioning(access("b")), reservations: reservedOn("a", container(8, 16<<30)), want: "a=8 b=8"},
		{name: "Move from b admitted for a landed back on b", sessions: record(func(s *core.SessionRecord) {
			s.Target, s.ResourceAllocation = on("b"), container(5, 5<<30)
		}), reservations: reservedOn("a", container(5, 5<<30)), want: "a=5 b=5"},
		{name: "Move with its source still on a", sessions: record(unchanged), reservations: reservedOn("b", container(3, 6<<30)), want: "a=8 b=3"},
		{name: "retired on a", retired: retired(core.ContainerCharge{ContainerPlacement: core.ContainerPlacement{HostID: "ssh:a"}, Allocation: container(2, 4<<30)}), want: "a=2 b=0"},
	} {
		if entry.retired.Len() == 0 {
			entry.retired = retired()
		}
		cpus := func(host string, targetIDs ...string) uint64 {
			return capacityWithReservationsAfter(&containerCapacityInput{
				hostID: "ssh:" + host, targetIDs: targetIDs, total: core.HostContainerSize{Cpus: 64, MemoryBytes: 256 << 30},
			}, false, entry.sessions, entry.reservations, nil, entry.retired).Committed.Cpus
		}
		if got := fmt.Sprintf("a=%d b=%d", cpus("a"), cpus("b", "podman")); got != entry.want {
			t.Errorf("%s: %s, want %s", entry.name, got, entry.want)
		}
	}
}

// A lifecycle saves its last record and then releases its reservation. An owner
// view taken before that record must keep the reservation until the view ends,
// or it has neither and the container is not counted (#2388).
func TestAnOwnerViewKeepsAReservationWhoseRecordItHasNotSeen(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeStateFollowingStore(t)
	input := containerCapacityInput{
		hostID: "local", targetIDs: []string{"podman"}, total: core.HostContainerSize{Cpus: 8, MemoryBytes: 16 << 30},
	}
	record := podmanSource("resuming")
	lease := state.reserveContainerCapacity(t, record.ID, &input, record.ResourceAllocation)
	released := make(chan struct{})
	committed := func(owner *runtimeStateOwner) uint64 {
		return capacityWithReservationsAfter(&input, false, slices.Collect(owner.activeRecords()), owner.containerReservations, nil, store.RetiredContainerAllocations{}).Committed.Cpus
	}
	during := withOwner(state, func(owner *runtimeStateOwner) uint64 {
		if err := store.SaveSession(&record); err != nil {
			t.Error(err)
		}
		go func() {
			defer close(released)
			lease.Drop()
		}()
		select {
		case <-released:
			t.Error("the reservation ended inside an owner view that lacks its record")
		case <-time.After(50 * time.Millisecond):
		}
		return committed(owner)
	})
	<-released
	if after := withOwner(state, committed); during != 8 || after != 8 {
		t.Fatalf("committed cpus = %d during the release and %d after it, want 8", during, after)
	}
}

func TestNitroBudgetsFollowChargesWithoutAnotherProbe(t *testing.T) {
	const gib = 1 << 30
	var hosts []containerCapacityInput
	for _, id := range []string{"a", "b"} {
		target := core.DeploymentCapacityTarget{
			ID: "ssh:" + id, TargetIDs: []string{id},
			StableIdentity: &core.HostCapacityIdentity{NitroPool: true, NitroTargetIDs: []string{id}},
		}
		hosts = append(hosts, newContainerCapacityInput(&capacityMachine{
			DeploymentCapacityTarget: target,
			machineMembership:        machineMembership{fingerprint: id, byConnection: map[string]string{"old": "b"}},
			reading: capacityReadingWith(target, core.DeploymentCapacityUsage{
				LogicalCores: 16, MemoryPool: true, MemoryTotalBytes: 8 * gib,
				PhysicalMemory: &core.HostMemoryUsage{TotalBytes: 9 * gib},
			}),
		}))
	}

	var publisher containerCapacityProjection
	records := core.NewSnapshotMap[string, core.SessionRecord]()
	reservations := map[string]containerCapacityReservation{}
	retired := core.NewSnapshotMap[string, []core.ContainerCharge]()
	check := func(mixed, complete bool) {
		t.Helper()
		published := *publisher.project(hosts, &records, reservations, retired).Get()
		key := "ssh:a"
		want := len(hosts)
		if mixed {
			want++
			if published[key].Capacity.Total.MemoryBytes != 9*gib {
				t.Fatalf("missing physical budget on A: %+v", published)
			}
			key = nitroCapacityKey(key)
		}
		if len(published) != want {
			t.Fatalf("unexpected budgets: %+v", published)
		}
		if b := published["ssh:b"].Capacity; b.Total.MemoryBytes != 8*gib || b.Remaining.MemoryBytes != 8*gib {
			t.Fatalf("old login now points to B but its container belongs to A: %+v", b)
		}
		pool := published[key].Capacity
		admitted := capacityWithReservationsAfter(&hosts[0], true, nil, reservations, nil, retired)
		if pool != admitted || pool.Total.MemoryBytes != 8*gib || pool.Complete != complete || pool.Refuses(container(2, 8*gib), true) != mixed {
			t.Fatalf("mixed=%t complete=%t: published %+v, admission %+v", mixed, complete, published, admitted)
		}
	}

	placement := core.ContainerPlacement{HostID: "ssh:b", Connection: "old", MachineFingerprint: "a"}
	check(false, true)
	reservations["moving"] = containerCapacityReservation{placement: placement, allocation: container(2, 4*gib)}
	check(true, true)
	delete(reservations, "moving")
	check(false, true)
	retired.Insert("old", []core.ContainerCharge{{ContainerPlacement: placement}})
	check(true, false)
	retired.Remove("old")
	check(false, true)
}
