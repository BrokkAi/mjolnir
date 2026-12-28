// Port of the tests in mj-store/src/database/retired_harnesses.rs.

package store

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRetiredHarnessDeletionRespectsChildrenAndOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	parent, child := subagentPair(t, path)
	connection := dtMust(open(path))
	defer connection.Close()

	if dtMust(retiredRemoveSessionWith(connection, path, child.ID)) {
		t.Fatal("a supported-harness child was removed")
	}
	if retired := dtMust(retiredReadSessions(connection, nil)); len(retired) != 0 {
		t.Fatalf("retired sessions = %+v", retired)
	}
	dtExec(t, connection, "UPDATE sessions SET harness_kind='retired-harness' WHERE session_id=?1", parent.ID)
	_, err := retiredDestroyOrderWith(connection, parent.ID)
	if err == nil || !strings.Contains(err.Error(), child.ID) {
		t.Fatalf("destroy order error = %v", err)
	}
	dtExec(t, connection, "UPDATE sessions SET harness_kind='retired-harness' WHERE session_id=?1", child.ID)
	if order := dtMust(retiredDestroyOrderWith(connection, parent.ID)); !reflect.DeepEqual(order, []string{child.ID, parent.ID}) {
		t.Fatalf("destroy order = %v", order)
	}
	capacities := dtMust(loadRetiredContainerAllocationsWith(connection))
	childCapacity, ok := capacities.Get(child.ID)
	if !ok {
		t.Fatal("the retired child has no capacity entry")
	}
	if len(childCapacity) != 0 {
		t.Fatalf("child capacity = %+v", childCapacity)
	}
	retired := dtMust(retiredReadSessions(connection, nil))
	if len(retired) != 2 {
		t.Fatalf("retired sessions = %+v", retired)
	}
	if retired[0].SessionID != parent.ID {
		t.Fatalf("first retired session = %s", retired[0].SessionID)
	}
	environment := retired[0].OwnedEnvironment
	if environment == nil {
		t.Fatal("the retired parent owns no environment")
	}
	if environment.OwnerSessionID != parent.ID {
		t.Fatalf("environment owner = %s", environment.OwnerSessionID)
	}
	if retired[1].SessionID != child.ID {
		t.Fatalf("second retired session = %s", retired[1].SessionID)
	}
	if retired[1].OwnedEnvironment != nil {
		t.Fatalf("child environment = %+v", retired[1].OwnedEnvironment)
	}

	_, err = retiredRemoveSessionWith(connection, path, parent.ID)
	if err == nil || !strings.Contains(err.Error(), child.ID) {
		t.Fatalf("parent removal error = %v", err)
	}
	if !dtMust(retiredRemoveSessionWith(connection, path, child.ID)) {
		t.Fatal("the retired child was not removed")
	}
	_, err = retiredRemoveSessionWith(connection, path, parent.ID)
	if err == nil || !strings.Contains(err.Error(), "unreclaimed environment") {
		t.Fatalf("unreclaimed removal error = %v", err)
	}
	dtExec(t, connection, "UPDATE environments SET phase='reclaimed' WHERE environment_id=?1", environment.ID)
	if !dtMust(retiredRemoveSessionWith(connection, path, parent.ID)) {
		t.Fatal("the retired parent was not removed")
	}
	if retired := dtMust(retiredReadSessions(connection, nil)); len(retired) != 0 {
		t.Fatalf("retired sessions after removal = %+v", retired)
	}
}

// Hard-won: #2388: a retired container was charged by target ID, so it moved
// between hosts when that target was configured on another one.
func TestRetiredContainersAreChargedToTheHostTheyWereCreatedOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	size := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	storage := core.PodmanWorkspaceLocatorContainerLayer{}
	// One target ID, whose host changed from a to b to this machine.
	want := map[string][]core.ContainerCharge{}
	state := core.NewStateState()
	for id, created := range map[string]struct {
		target    core.TargetLocator
		placement core.ContainerPlacement
	}{
		"11111111111111111111111111111111": {core.TargetLocatorSshPodman{Host: "a", ContainerID: "one", WorkspaceStorage: storage}, core.ContainerPlacement{HostID: "ssh:a"}},
		"22222222222222222222222222222222": {core.TargetLocatorSshNitro{Host: "b", ContainerID: "two"}, core.ContainerPlacement{HostID: "ssh:b", Nitro: true}},
		"33333333333333333333333333333333": {core.TargetLocatorLocalPodman{ContainerID: "three", WorkspaceStorage: storage}, core.ContainerPlacement{HostID: "local"}},
	} {
		record := CheckpointTestSession(id)
		record.Target, record.ResourceAllocation = created.target, size
		// Only a has recorded access. The older environment on b must
		// still be charged by host alone.
		if created.placement.HostID == "ssh:a" {
			ssh := core.SshConnection{Host: "a"}
			settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshPodman{SSH: ssh})
			settings.MachineFingerprint = strings.Repeat("a", 64)
			record.TargetRuntime = &settings
			target := core.SshTargetFromSshConnection(&ssh)
			created.placement.Connection = core.StorageConnectionOf(&target)
			created.placement.MachineFingerprint = settings.MachineFingerprint
		}
		state.Sessions.Insert(id, record)
		want[id] = []core.ContainerCharge{{ContainerPlacement: created.placement, Allocation: size}}
	}
	dtOK(t, SaveStateTo(path, &state))
	connection := dtMust(open(path))
	defer connection.Close()
	dtExec(t, connection, "UPDATE sessions SET harness_kind='retired-harness'")

	got := map[string][]core.ContainerCharge{}
	allocations := dtMust(loadRetiredContainerAllocationsWith(connection))
	for id := range want {
		charges, _ := allocations.Get(id)
		got[id] = charges
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("charges = %+v, want %+v", got, want)
	}
}

func TestRetiredContainerKeepsPendingResizeUntilReclaimed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied core.SessionResourceAllocation
	}{
		{"known", dtContainerAllocation(6, 4<<30)},
		{"unknown", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "controller.sqlite")
			record := CheckpointTestSession("11111111111111111111111111111111")
			ssh := core.SshConnection{Host: "gateway"}
			record.Target = core.TargetLocatorSshPodman{Host: ssh.Host, ContainerID: "one", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
			record.ResourceAllocation = dtContainerAllocation(2, 4<<30)
			runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshPodman{SSH: ssh})
			runtime.MachineFingerprint = strings.Repeat("b", 64)
			runtime.ContainerSettings = &core.ContainerSettings{ResourceAllocation: tc.applied}
			record.TargetRuntime = &runtime
			dtOK(t, SaveSessionTo(path, &record))
			pending := core.PendingContainerResize{ContainerID: "one", Change: core.ContainerSettingsChange{ResourceAllocation: record.ResourceAllocation}}
			dtOK(t, beginContainerResizeTo(path, record.ID, ContainerSettingsBaselineOf(&record), core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 12 << 30}, pending))
			failure := core.RefusalPreconditionf("resize failed")
			dtOK(t, endContainerResizeTo(path, record.ID, pending, ContainerResizeFailure{Notice: failure, Unconfirmed: true}))
			loaded := dtSessionOf(dtMust(LoadStateFrom(path)), record.ID)
			if loaded.TargetRuntime.ContainerSettings.PendingResize != nil {
				t.Fatal("ambiguous resize left retry enabled")
			}

			connection := dtMust(open(path))
			defer connection.Close()
			dtExec(t, connection, "UPDATE sessions SET harness_kind='retired-harness'")
			charges := *dtMust(retiredContainerAllocationsWith(connection, record.ID))
			if len(charges) != 1 {
				t.Fatalf("retired charges = %+v", charges)
			}
			if loaded.TargetRuntime.MachineFingerprint != runtime.MachineFingerprint || charges[0].MachineFingerprint != runtime.MachineFingerprint {
				t.Fatalf("resize lost the machine identity in the session or retired environment")
			}
			if tc.applied != nil {
				dtEqual(t, charges[0].Allocation, dtContainerAllocation(6, 12<<30))
			} else {
				total := core.HostContainerSize{Cpus: 32, MemoryBytes: 64 << 30}
				pool := core.ComputeHostContainerCapacity(total, true, charges)
				if !pool.Complete || pool.Committed != (core.HostContainerSize{Cpus: 4}) {
					t.Errorf("pool capacity = %+v, want only 4 pending CPUs charged", pool)
				}
				if core.ComputeHostContainerCapacity(total, false, charges).Complete {
					t.Error("unknown applied RAM was counted as known")
				}
			}
			dtExec(t, connection, "UPDATE environments SET phase='reclaimed'")
			if remaining := *dtMust(retiredContainerAllocationsWith(connection, record.ID)); len(remaining) != 0 {
				t.Fatalf("charges after reclaim = %+v", remaining)
			}
		})
	}
}

// An interrupted move can leave two containers owned by one retired session.
func TestRetiredContainersUseTheirOwnEnvironmentSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := CheckpointTestSession("11111111111111111111111111111111")
	storage := core.PodmanWorkspaceLocatorContainerLayer{}
	record.Target = core.TargetLocatorLocalPodman{ContainerID: "one", WorkspaceStorage: storage}
	record.ResourceAllocation = dtContainerAllocation(2, 4<<30)
	dtOK(t, SaveSessionTo(path, &record))

	connection := dtMust(open(path))
	defer connection.Close()
	tx := dtMust(connection.BeginWith(TransactionImmediate))
	defer tx.Rollback()
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{})
	runtime.ContainerSettings = &core.ContainerSettings{
		ResourceAllocation: dtContainerAllocation(3, 6<<30),
		UnconfirmedResize:  &core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 10 << 30},
	}
	record.TargetRuntime = &runtime
	record.Target = core.TargetLocatorLocalPodman{ContainerID: "two", WorkspaceStorage: storage}
	placement := EnvironmentPlacementFromSession(&record)
	dtOK(t, insertEnvironment(tx, "second", record.ID, &placement))
	dtMust(storeWorker(tx, "second", record.ID, record.TargetTemplateID, &runtime, record.Target, nil))
	dtOK(t, tx.Commit())
	dtExec(t, connection, "UPDATE sessions SET harness_kind='retired-harness'")
	capacity := func() core.HostContainerCapacity {
		charges := *dtMust(retiredContainerAllocationsWith(connection, record.ID))
		total := core.HostContainerSize{Cpus: 32, MemoryBytes: 64 << 30}
		return core.ComputeHostContainerCapacity(total, false, charges)
	}
	if got := capacity(); !got.Complete || got.Committed != (core.HostContainerSize{Cpus: 5, MemoryBytes: 14 << 30}) {
		t.Fatalf("capacity across environments = %+v", got)
	}
	dtExec(t, connection, "UPDATE environments SET placement_json=json_set(placement_json, '$.runtime', 42) WHERE environment_id='second'")
	if capacity().Complete {
		t.Fatal("unreadable environment runtime was counted as a known size")
	}
}
