package targets

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type listingStep struct {
	command core.CommandSpec
	output  core.CommandOutput
}

func listingExecutor(t *testing.T, steps ...listingStep) *testExecutor {
	t.Helper()
	t.Cleanup(func() {
		if len(steps) > 0 {
			t.Errorf("missing command %s %q", steps[0].command.Program, steps[0].command.Args)
		}
	})
	return &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if len(steps) == 0 {
			t.Fatalf("unexpected command %s %q", cmd.Program, cmd.Args)
		}
		step := steps[0]
		steps = steps[1:]
		if cmd.Program != step.command.Program || !slices.Equal(cmd.Args, step.command.Args) {
			t.Fatalf("got %s %q, want %s %q", cmd.Program, cmd.Args, step.command.Program, step.command.Args)
		}
		return step.output, nil
	}}
}

func parkedForListing(t *testing.T, locator *core.TargetsTargetLocator, session string) *ParkedContainer {
	t.Helper()
	p, err := ParkedContainerOf(locator, session)
	if err != nil || p == nil {
		t.Fatalf("ParkedContainerOf = %v, %v", p, err)
	}
	return p
}

func listingCommand(engine string) core.CommandSpec {
	format := "json"
	if engine == "docker" {
		format = "{{.ID}} {{.Names}}"
	}
	return core.NewCommandSpec(engine, []string{"container", "ls", "--all", "--no-trunc", "--format", format})
}

func TestPodmanListingEvidence(t *testing.T) {
	name := mustResourceName(t, testSession)
	parked := func(id string) *ParkedContainer {
		return parkedForListing(t, localPodmanLocator(id, core.TargetsPodmanWorkspaceLocator{}), testSession)
	}
	p := parked(name)
	list := func(out core.CommandOutput) *testExecutor {
		return listingExecutor(t, listingStep{listingCommand("podman"), out})
	}
	owned := recoveryPodmanList(name, "removing", testSession, "true")
	foreign := recoveryPodmanList(name, "removing", borrowedChild, "true")
	if state, err := p.State(list(owned)); err != nil || state != ContainerStateRemovalInterrupted {
		t.Fatalf("removing state = %v, %v", state, err)
	}
	if _, err := EnsureRecoveryTargetRunning(list(owned), p.plan); !errors.Is(err, ErrContainerRemovalInterrupted) {
		t.Fatalf("removing recovery = %v", err)
	}
	if _, err := EnsureRecoveryTargetRunning(list(foreign), p.plan); !errors.Is(err, ErrContainerOwnerMismatch) {
		t.Fatalf("foreign removal = %v", err)
	}
	for _, check := range []ContainerCheck{CheckRetention, CheckBeforeExec, StartIfStopped} {
		for _, out := range []core.CommandOutput{owned, podmanOutput("[]")} {
			if a, err := p.Availability(list(out), check); err != nil || a != TargetAvailabilityMissing {
				t.Fatalf("check %v for %s = %v, %v", check, out.Stdout, a, err)
			}
		}
	}

	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	row := fmt.Sprintf(`{"ID":%q,"Names":[%q],"Labels":{%q:"true",%q:%q},"State":"exited"}`, id, name, core.ManagedLabel, core.SessionLabel, testSession)
	prefix := parked(id[:12])
	if state, err := prefix.State(list(podmanOutput("[" + row + "]"))); err != nil || state != ContainerStateStopped {
		t.Fatalf("unique prefix = %v, %v", state, err)
	}
	for label, json := range map[string]string{
		"malformed": "[", "null": "null", "object": row, "null row": "[null]",
		"invalid UTF-8":       "[" + strings.Replace(row, name, "\xff", 1) + "]",
		"bad ID":              "[" + strings.NewReplacer(id, "bogus", name, "other").Replace(row) + "]",
		"unreadable names":    "[" + strings.Replace(row, fmt.Sprintf("[%q]", name), "null", 1) + "]",
		"unreadable state":    "[" + strings.Replace(row, "exited", "", 1) + "]",
		"unreadable owner":    "[" + strings.Replace(row, fmt.Sprintf("%q", testSession), "42", 1) + "]",
		"prefix used as name": "[" + strings.NewReplacer(id, strings.Repeat("f", 64), name, id[:12]).Replace(row) + "]",
		"ambiguous prefix":    "[" + row + "," + strings.NewReplacer(id, id[:63]+"0", name, "other").Replace(row) + "]",
	} {
		t.Run(label, func(t *testing.T) {
			target := p
			if label == "ambiguous prefix" || label == "prefix used as name" {
				target = prefix
			}
			if _, err := target.State(listingExecutor(t, listingStep{listingCommand("podman"), podmanOutput(json)})); err == nil {
				t.Errorf("accepted %s", json)
			}
		})
	}
}

func TestFailedContainerListingIsNeverMissing(t *testing.T) {
	ssh := testSSH()
	for _, tc := range []struct {
		name        string
		kind        core.TargetsTargetLocatorKind
		host        *core.SshTarget
		missing     core.CommandOutput
		unreachable []int
	}{
		{"local podman", core.TargetsTargetLocatorLocalPodman, nil, podmanOutput("[]"), []int{1, 125}},
		{"local docker", core.TargetsTargetLocatorLocalDocker, nil, podmanOutput(""), []int{1, 125}},
		{"remote podman", core.TargetsTargetLocatorSshPodman, &ssh, podmanOutput("[]"), []int{1, 125, 255}},
		{"remote docker", core.TargetsTargetLocatorSshDocker, &ssh, podmanOutput(""), []int{1, 125, 255}},
		{"Nitro", core.TargetsTargetLocatorSshNitro, &ssh, core.CommandOutput{Status: 1}, []int{125, 255}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			locator := &core.TargetsTargetLocator{Kind: tc.kind, ContainerID: mustResourceName(t, testSession), SSH: tc.host}
			p := parkedForListing(t, locator, testSession)
			absent := listingExecutor(t, listingStep{p.plan.Exists, tc.missing})
			if a, err := p.Availability(absent, CheckRetention); err != nil || a != TargetAvailabilityMissing {
				t.Fatalf("absent container = %v, %v", a, err)
			}
			for _, status := range []int{1, 2, 3, 4, 125, 126, 127, 255} {
				if status == tc.missing.Status {
					continue // Nitro's native exists command confirmed absence above.
				}
				t.Run(fmt.Sprint(status), func(t *testing.T) {
					const diagnostic = "sudo: command not found"
					failed := func() *testExecutor {
						out := core.CommandOutput{Status: status, Stderr: []byte(diagnostic)}
						return listingExecutor(t, listingStep{p.plan.Exists, out})
					}
					a, err := p.Availability(failed(), CheckRetention)
					if slices.Contains(tc.unreachable, status) {
						if err != nil || a != TargetAvailabilityUnreachable {
							t.Errorf("availability = %v, %v, want unreachable", a, err)
						}
					} else if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("status %d: %s", status, diagnostic)) {
						t.Errorf("availability error = %v, want status and stderr", err)
					}
					if _, err := p.State(failed()); err == nil {
						t.Error("State accepted a failed lookup")
					}
					if _, err := EnsureRecoveryTargetRunning(failed(), p.plan); err == nil {
						t.Error("recovery accepted a failed lookup")
					}
				})
			}
		})
	}
}

func TestBorrowedContainerBeforeExec(t *testing.T) {
	name := mustResourceName(t, testSession)
	owner := testSession
	ssh := testSSH()
	for _, locator := range []*core.TargetsTargetLocator{
		{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: name, BorrowedFrom: &owner},
		{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name, BorrowedFrom: &owner},
		{Kind: core.TargetsTargetLocatorSshNitro, ContainerID: name, BorrowedFrom: &owner, SSH: &ssh},
	} {
		p := parkedForListing(t, locator, borrowedChild)
		engine, _ := locator.ContainerEngine()
		for _, tc := range []struct {
			label, state, session string
			check                 ContainerCheck
			probe                 *core.CommandOutput
			reachable             bool
		}{
			{"stopped", "exited", owner, CheckBeforeExec, nil, false},
			{"paused", "paused", owner, CheckBeforeExec, nil, false},
			{"stopping", "stopping", owner, CheckBeforeExec, nil, false},
			{"retained stopped", "exited", owner, CheckRetention, nil, true},
			{"retained stopping", "stopping", owner, CheckRetention, nil, true},
			{"retained paused", "paused", owner, CheckRetention, nil, true},
			{"stale", "running", owner, CheckBeforeExec, &core.CommandOutput{Status: 1, Stderr: []byte("Error: OCI runtime error: crun: container not running")}, false},
			{"running", "running", owner, CheckBeforeExec, &core.CommandOutput{}, true},
			{"foreign", "running", borrowedChild, CheckBeforeExec, nil, false},
			{"retained", "running", owner, CheckRetention, nil, true},
		} {
			t.Run(engine+"/"+tc.label, func(t *testing.T) {
				var steps []listingStep
				args := []string{"true"}
				if engine == "podman" {
					steps = append(steps, listingStep{listingCommand(engine), recoveryPodmanList(name, tc.state, tc.session, "true")})
					args = []string{"sh", "-c", ":"}
				} else {
					host := func(action, operand string) core.CommandSpec {
						return p.endpoint.HostCommand(core.SshTrafficClassControl, core.EngineCommand(engine, []string{"container", action, operand}))
					}
					operand := name
					if engine == "docker" {
						operand = recoveryListedID
						steps = append(steps, listingStep{listingCommand(engine), podmanOutput(recoveryListedID + " " + name + "\n")})
					} else {
						steps = append(steps, listingStep{host("exists", name), podmanOutput("")})
					}
					steps = append(steps, listingStep{host("inspect", operand), podmanInspection(name, tc.state, tc.session, "true")})
				}
				if tc.probe != nil {
					resolved := *locator
					resolved.ContainerID = recoveryListedID
					steps = append(steps, listingStep{core.LocatorCommand(core.SshTrafficClassControl, &resolved, args), *tc.probe})
				}
				a, err := p.Availability(listingExecutor(t, steps...), tc.check)
				if (err == nil) != tc.reachable || (err == nil && a != TargetAvailabilityReachable) {
					t.Fatalf("availability = %v, %v", a, err)
				}
				if tc.session != owner && (!errors.Is(err, ErrContainerOwnerMismatch) || !strings.Contains(err.Error(), "another session")) {
					t.Fatalf("foreign owner = %v", err)
				}
			})
		}
	}
}

func TestAppleStoppedBeforeExec(t *testing.T) {
	name := mustResourceName(t, testSession)
	p := parkedForListing(t, &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: name}, testSession)
	out := podmanOutput(fmt.Sprintf(`[{"configuration":{"id":%q,"labels":{%q:"true",%q:%q}},"status":"stopped"}]`, name, core.ManagedLabel, core.SessionLabel, testSession))
	exec := listingExecutor(t, listingStep{core.NewCommandSpec("container", []string{"list", "--all", "--format", "json"}), out})
	if _, err := p.Availability(exec, CheckBeforeExec); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("stopped Apple container = %v", err)
	}
}
