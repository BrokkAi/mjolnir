package targets

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRecoveryIdentity(t *testing.T) {
	name := mustResourceName(t, testSession)
	id, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	ssh := testSSH()
	local := localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{})
	list := func(id, state string) listingStep {
		return listingStep{listingCommand("podman"), podmanOutput(fmt.Sprintf(`[{"ID":%q,"Names":[%q],"State":%q,"Labels":{%q:"true",%q:%q}}]`, id, name, state, core.ManagedLabel, core.SessionLabel, testSession))}
	}
	inspection := func(key, id, name, state string) core.CommandOutput {
		return podmanOutput(fmt.Sprintf(`[{%q:%q,"Name":%q,"State":{"Status":%q},"Config":{"Labels":{%q:"true",%q:%q}}}]`, key, id, "/"+name, state, core.ManagedLabel, core.SessionLabel, testSession))
	}
	probe := func(l core.TargetsTargetLocator, id string) listingStep {
		l.ContainerID = id
		args := []string{"sh", "-c", ":"}
		if engine, _ := l.ContainerEngine(); engine != "podman" {
			args = []string{"true"}
		}
		return listingStep{core.LocatorCommand(core.SshTrafficClassControl, &l, args), core.CommandOutput{}}
	}
	// After listing, the original name or prefix can refer to a replacement.
	// Only commands addressed to the listed ID may reach the old container.
	stop := listingStep{core.EngineCommand("podman", []string{"stop", "--time", "0", id}), core.CommandOutput{}}
	start := listingStep{core.EngineCommand("podman", []string{"start", id}), core.CommandOutput{}}
	inspect := core.EngineCommand("podman", []string{"container", "inspect", id})
	for _, state := range []string{"stopping", "exited"} {
		t.Run(state, func(t *testing.T) {
			steps := []listingStep{list(id, state)}
			if state == "stopping" {
				steps = append(steps, stop, listingStep{inspect, inspection("Id", id, name, "exited")})
			}
			steps = append(steps, start, listingStep{inspect, inspection("Id", id, name, "running")}, probe(*local, id))
			if err := parkedForListing(t, local, testSession).Start(listingExecutor(t, steps...)); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("reuse", func(t *testing.T) {
		plan, err := TargetRecoveryPlan(local, testSession)
		if err != nil {
			t.Fatal(err)
		}
		original, err := TargetRecoveryPlan(local, testSession)
		if err != nil {
			t.Fatal(err)
		}
		for _, current := range []string{id, other} {
			exec := listingExecutor(t, list(current, "running"), probe(*local, current))
			if got, err := EnsureRecoveryTargetRunning(exec, plan); err != nil || got != core.TargetRecoveryOutcomeAlreadyRunning {
				t.Fatalf("recovery = %v, %v", got, err)
			}
			if !reflect.DeepEqual(plan, original) || local.ContainerID != name {
				t.Fatal("recovery changed plan or locator")
			}
		}
	})
	t.Run("truncated Podman ID", func(t *testing.T) {
		if _, err := parkedForListing(t, local, testSession).State(listingExecutor(t, list(id[:12], "exited"))); err == nil {
			t.Fatal("accepted truncated listed ID")
		}
	})
	t.Run("SSH prefix", func(t *testing.T) {
		l := sshPodmanLocator(id[:12], core.TargetsPodmanWorkspaceLocator{})
		p := parkedForListing(t, l, testSession)
		first := list(id, "running")
		first.command = p.plan.Exists
		if state, err := p.State(listingExecutor(t, first, probe(*l, id))); err != nil || state != ContainerStateRunning {
			t.Fatalf("state = %v, %v", state, err)
		}
	})
	for _, bad := range []core.CommandOutput{inspection("Id", other, name, "exited"), inspection("Id", id, "renamed", "exited")} {
		t.Run("reject post-stop", func(t *testing.T) {
			exec := listingExecutor(t, list(id, "stopping"), stop, listingStep{inspect, bad})
			if err := parkedForListing(t, local, testSession).Start(exec); err == nil {
				t.Fatal("started after identity changed")
			}
		})
	}
	for _, bad := range []core.CommandOutput{inspection("Id", other, name, "running"), inspection("Id", id, "renamed", "running")} {
		t.Run("reject post-start", func(t *testing.T) {
			exec := listingExecutor(t, list(id, "exited"), start, listingStep{inspect, bad})
			if err := parkedForListing(t, local, testSession).Start(exec); err == nil {
				t.Fatal("accepted changed identity after start")
			}
		})
	}
	for state, step := range map[string]listingStep{"running": probe(*local, id), "exited": start} {
		t.Run("failed "+state, func(t *testing.T) {
			step.output = core.CommandOutput{Status: 125, Stderr: []byte("no such container")}
			if err := parkedForListing(t, local, testSession).Start(listingExecutor(t, list(id, state), step)); err == nil {
				t.Fatal("ignored failed ID command")
			}
		})
	}
	for _, l := range []*core.TargetsTargetLocator{
		{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name},
		{Kind: core.TargetsTargetLocatorSshNitro, ContainerID: name, SSH: &ssh},
	} {
		engine, _ := l.ContainerEngine()
		t.Run(engine, func(t *testing.T) {
			p := parkedForListing(t, l, testSession)
			host := func(args ...string) core.CommandSpec {
				return p.endpoint.HostCommand(core.SshTrafficClassControl, core.EngineCommand(engine, args))
			}
			first := listingStep{host("container", "exists", name), core.CommandOutput{}}
			operand, key := name, "ID"
			badID := id[:12]
			if engine == "docker" {
				first = listingStep{listingCommand(engine), podmanOutput(id + " " + name + "\n")}
				operand, key = id, "Id"
				badID = other
			}
			initial := listingStep{host("container", "inspect", operand), inspection(key, id, name, "exited")}
			bad := listingStep{initial.command, inspection(key, badID, name, "exited")}
			if _, err := p.State(listingExecutor(t, first, bad)); err == nil {
				t.Fatalf("accepted invalid inspection ID %q", badID)
			}
			running := inspection(key, id, name, "running")
			if err := p.Start(listingExecutor(t, first, initial, listingStep{host("start", id), core.CommandOutput{}}, listingStep{host("container", "inspect", id), running})); err != nil {
				t.Fatal(err)
			}
			initial.output = running
			if a, err := p.Availability(listingExecutor(t, first, initial, probe(*l, id)), CheckBeforeExec); err != nil || a != TargetAvailabilityReachable {
				t.Fatalf("availability = %v, %v", a, err)
			}
		})
	}
}
