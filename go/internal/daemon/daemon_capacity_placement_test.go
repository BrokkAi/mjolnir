package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
)

func TestColdSSHAdmissionCountsActiveContainerAcrossHostAliases(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := launchOnSSHGateway(t, core.SshConnection{Host: "gateway"}, core.SshConnection{Host: "alias"}, true)
	if len(f.readings.Borrow()) != 0 {
		t.Fatal("the first admission published its private sample")
	}
	requireSSHOvercommitRefusal(t, f.state, "alias")
}

func TestRedirectedSSHGatewayLeavesActiveChargeOnOriginalMachine(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := launchOnSSHGateway(t, core.SshConnection{Host: "gateway"}, core.SshConnection{Host: "alias"}, true)
	redirectSSHGateway(t, f)
	requireSSHGatewaySpace(t, f.state)
	requireSSHOvercommitRefusal(t, f.state, "alias")
}

func TestRedirectedSSHGatewayPortsCountLegacyPlacementOnBothMachines(t *testing.T) {
	checkRedirectedSSHGatewayPorts(t, false)
}

func TestRedirectedSSHGatewayPortsCountPinnedPlacementOnlyOnOriginal(t *testing.T) {
	checkRedirectedSSHGatewayPorts(t, true)
}

func checkRedirectedSSHGatewayPorts(t *testing.T, pinned bool) {
	t.Helper()
	if !inIsolatedParkedTest(t) {
		return
	}
	route := func(port string) core.SshConnection {
		return core.SshConnection{Host: "gateway", ExtraArgs: []string{"-p", port}}
	}
	f := launchOnSSHGateway(t, route("2222"), route("2223"), pinned)
	redirectSSHGateway(t, f)
	projection, err := f.state.runtimePublication()
	resumeMust(t, err)
	want := map[string]uint64{"gateway": 24 << 30, "alias": 24 << 30}
	if pinned {
		want["gateway"] = 0
	}
	for _, entry := range *projection.Metadata.ContainerCapacities.Get() {
		if len(entry.TargetIDs) != 1 {
			t.Fatalf("expected separate machine budgets, got targets %v", entry.TargetIDs)
		}
		id := entry.TargetIDs[0]
		committed, ok := want[id]
		c := entry.Capacity
		if !ok || c.Total.MemoryBytes != 40<<30 || c.Committed.MemoryBytes != committed || c.Remaining.MemoryBytes != 40<<30-c.Reserved.MemoryBytes-committed {
			t.Errorf("%s: want %d GiB committed on 40 GiB machine, got %+v", id, committed>>30, c)
		}
		delete(want, id)
	}
	if len(want) != 0 {
		t.Errorf("missing published budgets for %v", want)
	}
	if pinned {
		requireSSHGatewaySpace(t, f.state)
	} else {
		requireSSHOvercommitRefusal(t, f.state, "gateway")
	}
	requireSSHOvercommitRefusal(t, f.state, "alias")
}

func redirectSSHGateway(t *testing.T, f *capacityConfigFixture) {
	t.Helper()
	readings := capacityReadings{}
	for _, id := range []string{"gateway", "alias"} {
		probe, found := capacityHostOf(f.probes.Borrow().targets, id)
		if !found {
			t.Fatalf("missing probe for %s", id)
		}
		usage := sshPlacementUsage()
		if id == "gateway" {
			usage.MachineFingerprint = strings.Repeat("b", 64)
		}
		readings[probe.ID] = capacityReadingWith(probe, usage)
	}
	f.readings.SendReplace(readings)
}

func requireSSHGatewaySpace(t *testing.T, state *RuntimeState) {
	t.Helper()
	admission, err := state.admitContainerLaunch(t.Context(), containerLaunch{targetID: "gateway", allocation: container(2, 24<<30)})
	if err != nil {
		t.Errorf("the new machine behind the gateway should be empty: %v", err)
	} else {
		admission.Drop()
	}
}

func sshPlacementUsage() core.DeploymentCapacityUsage {
	return core.DeploymentCapacityUsage{MachineFingerprint: strings.Repeat("a", 64), CPUPercent: ptrTo(uint8(1)), LogicalCores: 8, MemoryTotalBytes: 40 << 30}
}

func launchOnSSHGateway(t *testing.T, gateway, alias core.SshConnection, pinned bool) *capacityConfigFixture {
	t.Helper()
	return placeOnSSHGateway(t, gateway, alias, pinned, podmanSource("running"))
}

func placeOnSSHGateway(t *testing.T, gateway, alias core.SshConnection, pinned bool, session core.SessionRecord) *capacityConfigFixture {
	t.Helper()
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, core.CurrentDataLayout().Root()+"/unused-capacity-profile")
	for id, connection := range map[string]core.SshConnection{"gateway": gateway, "alias": alias} {
		config.Targets[id] = core.TargetTemplateSshPodman{
			SSH:               connection,
			ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image", MemoryHardLimit: ptrTo(true)},
		}
	}
	resumeMust(t, config.Save())
	state := testRuntimeStateFollowingStore(t)
	state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context()))
	probes, targets := async.NewWatch(capacityProbeSet{})
	readings, states := async.NewWatch(capacityReadings{})
	refresh, requests := async.NewWatch(uint64(0))
	collect := func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
		return sshPlacementUsage(), true, nil
	}
	if !state.capacity.Set(capacityFeed{targets: targets, states: states, refresh: refresh, collect: collect}) {
		t.Fatal("the capacity feed was already set")
	}
	refreshProbeTargets(state, probes, readings, nil)

	session.TargetTemplateID = "gateway"
	admission, err := state.admitContainerLaunch(t.Context(), containerLaunch{targetID: session.TargetTemplateID, allocation: container(2, 24<<30), sessionID: &session.ID})
	resumeMust(t, err)
	defer admission.Drop()
	placement := state.containerCapacityReservations()[session.ID].placement
	if placement.MachineFingerprint != sshPlacementUsage().MachineFingerprint {
		t.Fatalf("reservation has fingerprint %q", placement.MachineFingerprint)
	}

	runtime := core.TargetRuntimeSettingsFromTemplate(admission.target)
	if pinned {
		runtime.MachineFingerprint = admission.machineFingerprint
	}
	session.TargetRuntime = &runtime
	session.Target = core.TargetLocatorSshPodman{Host: "gateway", ContainerID: session.ID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	session.ResourceAllocation = admission.allocation
	resumeSaveSession(t, &session)
	return &capacityConfigFixture{t: t, state: state, probes: probes, readings: readings, refresh: requests}
}

func requireSSHOvercommitRefusal(t *testing.T, state *RuntimeState, id string) {
	t.Helper()
	admission, err := state.admitContainerLaunch(t.Context(), containerLaunch{targetID: id, allocation: container(2, 24<<30)})
	if err == nil {
		admission.Drop()
		t.Fatalf("%s admitted 48 GiB on a 40 GiB machine", id)
	}
	if refusal, ok := core.RefusalOf(err); !ok {
		t.Fatal(err)
	} else if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
		t.Fatalf("unexpected refusal: %v", err)
	}
}
