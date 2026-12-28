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
	f := launchOnSSHGateway(t)
	if len(f.readings.Borrow()) != 0 {
		t.Fatal("the first admission published its private sample")
	}
	requireSSHOvercommitRefusal(t, f.state)
}

func TestRedirectedSSHGatewayLeavesActiveChargeOnOriginalMachine(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	f := launchOnSSHGateway(t)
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
	admission, err := f.state.admitContainerLaunch(t.Context(), containerLaunch{targetID: "gateway", allocation: container(2, 24<<30)})
	if err != nil {
		t.Errorf("the new machine behind the gateway should be empty: %v", err)
	} else {
		admission.Drop()
	}
	requireSSHOvercommitRefusal(t, f.state)
}

func sshPlacementUsage() core.DeploymentCapacityUsage {
	return core.DeploymentCapacityUsage{MachineFingerprint: strings.Repeat("a", 64), CPUPercent: ptrTo(uint8(1)), LogicalCores: 8, MemoryTotalBytes: 40 << 30}
}

func launchOnSSHGateway(t *testing.T) *capacityConfigFixture {
	t.Helper()
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, core.CurrentDataLayout().Root()+"/unused-capacity-profile")
	for _, host := range []string{"gateway", "alias"} {
		config.Targets[host] = core.TargetTemplateSshPodman{
			SSH:               core.SshConnection{Host: host},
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

	session := podmanSource("running")
	session.TargetTemplateID = "gateway"
	admission, err := state.admitContainerLaunch(t.Context(), containerLaunch{targetID: session.TargetTemplateID, allocation: container(2, 24<<30), sessionID: &session.ID})
	resumeMust(t, err)
	defer admission.Drop()
	placement := state.containerCapacityReservations()[session.ID].placement
	if placement.MachineFingerprint != sshPlacementUsage().MachineFingerprint {
		t.Fatalf("reservation has fingerprint %q", placement.MachineFingerprint)
	}

	runtime := core.TargetRuntimeSettingsFromTemplate(admission.target)
	runtime.MachineFingerprint = admission.machineFingerprint
	session.TargetRuntime = &runtime
	session.Target = core.TargetLocatorSshPodman{Host: "gateway", ContainerID: session.ID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	session.ResourceAllocation = admission.allocation
	resumeSaveSession(t, &session)
	return &capacityConfigFixture{t: t, state: state, probes: probes, readings: readings, refresh: requests}
}

func requireSSHOvercommitRefusal(t *testing.T, state *RuntimeState) {
	t.Helper()
	admission, err := state.admitContainerLaunch(t.Context(), containerLaunch{targetID: "alias", allocation: container(2, 24<<30)})
	if err == nil {
		admission.Drop()
		t.Fatal("admitted 48 GiB on the original 40 GiB machine")
	}
	if refusal, ok := core.RefusalOf(err); !ok {
		t.Fatal(err)
	} else if code, _ := refusal.Code(); code != "container-capacity-exceeded" {
		t.Fatalf("unexpected refusal: %v", err)
	}
}
