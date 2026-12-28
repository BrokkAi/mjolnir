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
		state.Sessions.Insert(id, record)
		want[id] = []core.ContainerCharge{{ContainerPlacement: created.placement, Allocation: size}}
	}
	dtOK(t, SaveStateTo(path, &state))
	connection := dtMust(open(path))
	defer connection.Close()
	dtExec(t, connection, "UPDATE sessions SET harness_kind='retired-harness'")

	// #2366: only the lease for a records SSH access. The older lease
	// for b must still be charged by host alone.
	ssh := core.SshConnection{Host: "a"}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshPodman{SSH: ssh})
	settings.MachineFingerprint = strings.Repeat("a", 64)
	runtime := dtMust(workerRuntimeJSON(&settings))
	dtExec(t, connection, "UPDATE environment_workers SET runtime_json=? WHERE host='a'", *runtime)
	target := core.SshTargetFromSshConnection(&ssh)
	want["11111111111111111111111111111111"][0].Connection = core.StorageConnectionOf(&target)
	want["11111111111111111111111111111111"][0].MachineFingerprint = settings.MachineFingerprint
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
