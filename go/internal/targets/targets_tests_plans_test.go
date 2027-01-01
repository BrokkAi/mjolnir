// Port of mj-targets/src/targets/tests.rs: target recovery, provisioning
// plans, image pull policies, attachments, the filesystem probe, cleanup
// confirmation and the SSH boundary.

package targets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// fakeExecutor records every command and fails the one at failAt (-1: none).
type fakeExecutor struct {
	testExecutor
	seen   []core.CommandSpec
	failAt int
}

func newFakeExecutor(failAt int) *fakeExecutor {
	executor := &fakeExecutor{failAt: failAt}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		index := len(executor.seen)
		executor.seen = append(executor.seen, *command)
		status := 0
		if executor.failAt == index {
			status = 1
		}
		return core.CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte("failure")}, nil
	}
	return executor
}

func podmanRecoveryPlan(t *testing.T) *core.TargetRecoveryPlan {
	t.Helper()
	name := mustResourceName(t, testSession)
	plan, err := TargetRecoveryPlan(localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{}), testSession)
	if err != nil || plan == nil {
		t.Fatalf("%v %v", plan, err)
	}
	return plan
}

const recoveryListedID = "84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1"

func recoveryPodmanList(name, status, session, managed string) core.CommandOutput {
	return podmanOutput(fmt.Sprintf(`[{"ID":%q,"Names":[%q],"State":%q,"Labels":{%q:%q,%q:%q}}]`,
		recoveryListedID, name, status, core.SessionLabel, session, core.ManagedLabel, managed))
}

func TestPodmanTargetRecoveryUsesTheExactLocalOrRemoteContainer(t *testing.T) {
	name := mustResourceName(t, testSession)
	for _, locator := range []*core.TargetsTargetLocator{
		localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{}),
		sshPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{}),
	} {
		plan, err := TargetRecoveryPlan(locator, testSession)
		if err != nil || plan == nil || plan.Endpoint.ContainerID != name {
			t.Fatalf("%v %v", plan, err)
		}
		host := func(command core.CommandSpec) core.CommandSpec {
			if locator.SSH != nil {
				return core.CommandOverSSH(core.SshTrafficClassControl, command, locator.SSH)
			}
			return command
		}
		args := []string{"sh", "-c", ":"}
		probe := core.NewCommandSpec("podman", append([]string{"exec", "-i", recoveryListedID}, core.InContainerArgs(args)...))
		if locator.SSH != nil {
			probe = host(core.DrainedContainerExec("podman", recoveryListedID, args))
		}
		stop := host(core.NewCommandSpec("podman", []string{"stop", "--time", "0", recoveryListedID}))
		inspect := host(core.NewCommandSpec("podman", []string{"container", "inspect", recoveryListedID}))
		start := host(core.NewCommandSpec("podman", []string{"start", recoveryListedID}))
		executor := listingExecutor(t,
			listingStep{host(listingCommand("podman")), recoveryPodmanList(name, "running", testSession, "true")},
			listingStep{probe, core.CommandOutput{Status: 255, Stderr: []byte("Error: OCI runtime error: crun: container not running")}},
			listingStep{stop, podmanOutput("")},
			listingStep{inspect, podmanInspection(name, "exited", testSession, "true")},
			listingStep{start, podmanOutput("")},
			listingStep{inspect, podmanInspection(name, "running", testSession, "true")},
			listingStep{probe, podmanOutput("")},
		)
		outcome, err := EnsureRecoveryTargetRunning(executor, plan)
		if err != nil || outcome != core.TargetRecoveryOutcomeStarted {
			t.Fatalf("%v %v", outcome, err)
		}
	}
}

func TestStoppedOwnedPodmanTargetIsStartedAndReinspected(t *testing.T) {
	plan := podmanRecoveryPlan(t)
	executor := newPodmanPreflightExecutor(
		recoveryPodmanList(mustResourceName(t, testSession), "exited", testSession, "true"),
		podmanOutput("container-id\n"),
		podmanInspection(mustResourceName(t, testSession), "running", testSession, "true"),
		podmanOutput(""),
	)

	outcome, err := EnsureRecoveryTargetRunning(executor, plan)
	if err != nil || outcome != core.TargetRecoveryOutcomeStarted {
		t.Fatalf("%v %v", outcome, err)
	}
	if len(executor.seen) != 4 {
		t.Fatalf("%d commands", len(executor.seen))
	}
	for index, purpose := range []string{
		"check for Mjolnir session container",
		"start stopped Mjolnir session container",
		"inspect Mjolnir session container",
		"probe running Mjolnir session container",
	} {
		if executor.seen[index].Purpose != purpose {
			t.Fatalf("%d: %s", index, executor.seen[index].Purpose)
		}
	}
}

func TestWorkerStagingOnlyStartsCleanlyStoppedOwnedContainers(t *testing.T) {
	name := mustResourceName(t, testSession)
	owner := parkedForListing(t, localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{}), testSession)
	child := parkedForListing(t, borrowedChildLocator(t), borrowedChild)
	stopped := recoveryPodmanList(name, "exited", testSession, "true")
	running := recoveryPodmanList(name, "running", testSession, "true")
	check := func(p *ParkedContainer, mayStart bool, want ContainerState, wantErr error, outputs ...core.CommandOutput) {
		t.Helper()
		executor := newPodmanPreflightExecutor(outputs...)
		state, err := p.PrepareForWorkerStaging(executor, mayStart)
		if !errors.Is(err, wantErr) || state != want || len(executor.seen) != len(outputs) {
			t.Fatalf("worker staging with mayStart=%v: state %v, error %v, commands %v", mayStart, state, err, executor.seen)
		}
	}
	check(child, false, ContainerStateStopped, nil, stopped)
	check(child, false, ContainerStateRunning, nil, running, podmanOutput(""))
	check(owner, true, 0, ErrContainerNeedsRecovery, running, core.CommandOutput{Status: 1, Stderr: []byte("Error: OCI runtime error: crun: container not running")})
	check(owner, true, ContainerStateRunning, nil, stopped, podmanOutput("container-id\n"), podmanInspection(name, "running", testSession, "true"), podmanOutput(""))
}

func TestRunningPodmanTargetIsNotStarted(t *testing.T) {
	executor := newPodmanPreflightExecutor(
		recoveryPodmanList(mustResourceName(t, testSession), "running", testSession, "true"),
	)

	parked := parkedForListing(t, localPodmanLocator(mustResourceName(t, testSession), core.TargetsPodmanWorkspaceLocator{}), testSession)
	state, err := parked.StateWithoutExec(executor)
	if err != nil || state != ContainerStateRunning {
		t.Fatalf("%v %v", state, err)
	}
	if len(executor.seen) != 1 {
		t.Fatalf("%d commands", len(executor.seen))
	}
}

func TestMissingPodmanTargetIsReportedWithoutInspectionOrStart(t *testing.T) {
	executor := newPodmanPreflightExecutor(podmanOutput("[]"))

	outcome, err := EnsureRecoveryTargetRunning(executor, podmanRecoveryPlan(t))
	if err != nil || outcome != core.TargetRecoveryOutcomeMissing {
		t.Fatalf("%v %v", outcome, err)
	}
	if len(executor.seen) != 1 {
		t.Fatalf("%d commands", len(executor.seen))
	}
}

func TestUnsafePodmanTargetStatesAndOwnershipNeverStart(t *testing.T) {
	for _, testCase := range []struct{ status, session, managed, expected string }{
		{"paused", testSession, "true", "paused"},
		{"exited", "another-session", "true", "another session"},
		{"exited", testSession, "false", "Mjolnir does not own"},
	} {
		executor := newPodmanPreflightExecutor(
			recoveryPodmanList(mustResourceName(t, testSession), testCase.status, testCase.session, testCase.managed),
		)

		plan := podmanRecoveryPlan(t)
		_, err := EnsureRecoveryTargetRunning(executor, plan)
		if err == nil || !strings.Contains(err.Error(), testCase.expected) {
			t.Fatalf("%v", err)
		}
		if len(executor.seen) != 1 {
			t.Fatalf("%d commands", len(executor.seen))
		}
	}
}

func TestPodmanTargetMustStillBeRunningAfterStart(t *testing.T) {
	executor := newPodmanPreflightExecutor(
		recoveryPodmanList(mustResourceName(t, testSession), "exited", testSession, "true"),
		podmanOutput("container-id\n"),
		podmanInspection(mustResourceName(t, testSession), "exited", testSession, "true"),
	)

	_, err := EnsureRecoveryTargetRunning(executor, podmanRecoveryPlan(t))
	if err == nil || !strings.Contains(err.Error(), "after start") {
		t.Fatalf("%v", err)
	}
}

func TestPodmanInspectOrStartFailuresStopRecovery(t *testing.T) {
	plan := podmanRecoveryPlan(t)
	inspectFailed := newPodmanPreflightExecutor(
		recoveryPodmanList(mustResourceName(t, testSession), "exited", testSession, "true"),
		podmanOutput("container-id\n"),
		core.CommandOutput{Status: 125, Stderr: []byte("storage unavailable")},
	)
	_, err := EnsureRecoveryTargetRunning(inspectFailed, plan)
	if err == nil || !strings.Contains(err.Error(), "inspect container session target") {
		t.Fatalf("%v", err)
	}
	if len(inspectFailed.seen) != 3 {
		t.Fatalf("%d commands", len(inspectFailed.seen))
	}
	startFailed := newPodmanPreflightExecutor(
		recoveryPodmanList(mustResourceName(t, testSession), "exited", testSession, "true"),
		core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte("start refused")},
	)
	_, err = EnsureRecoveryTargetRunning(startFailed, plan)
	if err == nil || !strings.Contains(err.Error(), "start confirmed stopped") {
		t.Fatalf("%v", err)
	}
	if len(startFailed.seen) != 2 {
		t.Fatalf("%d commands", len(startFailed.seen))
	}
}

func TestRunningPodmanTargetIsProbedBeforeReturningAlreadyRunning(t *testing.T) {
	plan := podmanRecoveryPlan(t)
	executor := newPodmanPreflightExecutor(
		recoveryPodmanList(mustResourceName(t, testSession), "running", testSession, "true"),
		podmanOutput(""),
	)

	outcome, err := EnsureRecoveryTargetRunning(executor, plan)
	if err != nil || outcome != core.TargetRecoveryOutcomeAlreadyRunning {
		t.Fatalf("%v %v", outcome, err)
	}
	if len(executor.seen) != 2 {
		t.Fatalf("%d commands", len(executor.seen))
	}
	for index, purpose := range []string{
		"check for Mjolnir session container",
		"probe running Mjolnir session container",
	} {
		if executor.seen[index].Purpose != purpose {
			t.Fatalf("%d: %s", index, executor.seen[index].Purpose)
		}
	}
}

func TestStaleRunningPodmanTargetIsStoppedAndRestarted(t *testing.T) {
	name := mustResourceName(t, testSession)
	locator := localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{})
	plan, err := TargetRecoveryPlan(locator, testSession)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		stderr string
	}{
		{
			name:   "crun dead conmon",
			stderr: "Error: OCI runtime error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is not running",
		},
		{
			name:   "crun remote suffix format",
			stderr: "Error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is not running: OCI runtime error",
		},
		{
			name:   "ssh warning plus crun container not running",
			stderr: "Warning: Permanently added 'builder.test' (ED25519) to the list of known hosts.\nError: OCI runtime error: crun: container not running\n",
		},
		{
			name:   "runc stopped container",
			stderr: "Error: OCI runtime error: runc: exec failed: cannot exec in a stopped container",
		},
		{
			name:   "runc legacy stopped",
			stderr: "Error: OCI runtime error: runc: cannot exec in a container that has stopped",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := newPodmanPreflightExecutor(
				recoveryPodmanList(name, "running", testSession, "true"),
				core.CommandOutput{Status: 255, Stderr: []byte(tc.stderr)},
				core.CommandOutput{Status: 255, Stderr: []byte("Error: container 84f944b6 conmon exited prematurely, exit code could not be retrieved: conmon process killed")},
				podmanInspection(name, "exited", testSession, "true"),
				podmanOutput("container-id\n"),
				podmanInspection(name, "running", testSession, "true"),
				podmanOutput(""),
			)

			outcome, err := EnsureRecoveryTargetRunning(executor, plan)
			if err != nil || outcome != core.TargetRecoveryOutcomeStarted {
				t.Fatalf("%v %v", outcome, err)
			}
			want := []string{
				"check for Mjolnir session container",
				"probe running Mjolnir session container",
				"stop stale Mjolnir session container",
				"inspect Mjolnir session container",
				"start stopped Mjolnir session container",
				"inspect Mjolnir session container",
				"probe running Mjolnir session container",
			}
			if len(executor.seen) != len(want) {
				t.Fatalf("got %d commands, want %d", len(executor.seen), len(want))
			}
			for i, purpose := range want {
				if executor.seen[i].Purpose != purpose {
					t.Fatalf("%d: got %q, want %q", i, executor.seen[i].Purpose, purpose)
				}
			}
		})
	}

	t.Run("parked state reports stopped without mutating and start reconciles", func(t *testing.T) {
		parked, err := ParkedContainerOf(locator, testSession)
		if err != nil || parked == nil {
			t.Fatalf("%v %v", parked, err)
		}
		stateExec := newPodmanPreflightExecutor(
			recoveryPodmanList(name, "running", testSession, "true"),
			core.CommandOutput{Status: 255, Stderr: []byte("Error: OCI runtime error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is not running")},
		)
		state, err := parked.State(stateExec)
		if err != nil || state != ContainerStateStopped {
			t.Fatalf("state=%v err=%v", state, err)
		}
		if len(stateExec.seen) != 2 {
			t.Fatalf("State must be read-only (2 commands), got %d", len(stateExec.seen))
		}

		startExec := newPodmanPreflightExecutor(
			recoveryPodmanList(name, "running", testSession, "true"),
			core.CommandOutput{Status: 255, Stderr: []byte("Error: OCI runtime error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is not running")},
			core.CommandOutput{Status: 255, Stderr: []byte("Error: container 84f944b6 conmon exited prematurely: conmon process killed")},
			podmanInspection(name, "stopped", testSession, "true"),
			podmanOutput("container-id\n"),
			podmanInspection(name, "running", testSession, "true"),
			podmanOutput(""),
		)
		if err := parked.Start(startExec); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if len(startExec.seen) != 7 {
			t.Fatalf("got %d commands, want 7", len(startExec.seen))
		}
	})

	t.Run("post-start probe failure rejects recovery", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			probe   core.CommandOutput
			wantErr string
		}{
			{
				name:    "conmon died again during start",
				probe:   core.CommandOutput{Status: 255, Stderr: []byte("Error: OCI runtime error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is not running")},
				wantErr: "not accepting exec",
			},
			{
				name:    "post-start probe transport error",
				probe:   core.CommandOutput{Status: 255, Stderr: []byte("ssh: connect to host example.test port 22: Connection refused")},
				wantErr: "verify container session target after starting it",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				executor := newPodmanPreflightExecutor(
					recoveryPodmanList(name, "running", testSession, "true"),
					core.CommandOutput{Status: 255, Stderr: []byte("Error: OCI runtime error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is not running")},
					core.CommandOutput{Status: 255, Stderr: []byte("Error: container 84f944b6 conmon exited prematurely: conmon process killed")},
					podmanInspection(name, "exited", testSession, "true"),
					podmanOutput("container-id\n"),
					podmanInspection(name, "running", testSession, "true"),
					tc.probe,
				)
				_, err := EnsureRecoveryTargetRunning(executor, plan)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want substring %q", err, tc.wantErr)
				}
				if len(executor.seen) != 7 {
					t.Fatalf("got %d commands, want 7", len(executor.seen))
				}
			})
		}
	})
}

func TestRunningPodmanProbeUnrelatedFailureNeverStopsContainer(t *testing.T) {
	plan := podmanRecoveryPlan(t)
	for _, stderr := range []string{
		"ssh: connect to host example.test port 22: Connection refused",
		"Warning: Identity file /home/user/container not running/id_ed25519 not accessible: No such file or directory.\nssh: connect to host example.test port 22: Permission denied",
		"no such identity: /tmp/cannot exec in a stopped container/id_ed25519: No such file or directory",
		"Warning: Identity file /tmp/Error: OCI runtime error: crun: container not running/key not accessible: No such file or directory.",
		`Load key "/tmp/crun: container not running: OCI runtime error": Permission denied`,
		"Error: container not running",
		"Error: crun: clone: Resource temporarily unavailable",
		"Error: cannot connect to Podman: podman-machine-default is not running",
		"Error: container daemon is not running",
		"Error: no such container",
		"Error: can only create exec sessions on running containers: container state improper",
		"Error: can only start exec sessions when their container is running: container state improper",
		"Error: OCI runtime error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is paused",
		"Error: OCI runtime error: runc: cannot exec in a paused container (use --ignore-paused to override)",
	} {
		executor := newPodmanPreflightExecutor(
			recoveryPodmanList(mustResourceName(t, testSession), "running", testSession, "true"),
			core.CommandOutput{Status: 255, Stderr: []byte(stderr)},
		)
		_, err := EnsureRecoveryTargetRunning(executor, plan)
		if err == nil || !strings.Contains(err.Error(), "probe running container session target") {
			t.Fatalf("stderr=%q: expected probe error, got %v", stderr, err)
		}
		if len(executor.seen) != 2 {
			t.Fatalf("stderr=%q: must not stop or start after unrelated probe error, ran %d commands", stderr, len(executor.seen))
		}
	}
}

func TestStaleRunningPodmanStopFailureRefusesStart(t *testing.T) {
	plan := podmanRecoveryPlan(t)
	for _, tc := range []struct {
		name      string
		stopOut   core.CommandOutput
		afterStop core.CommandOutput
		wantErr   string
	}{
		{
			name:      "still running with stop error",
			stopOut:   core.CommandOutput{Status: 125, Stderr: []byte("stop failed")},
			afterStop: podmanInspection(mustResourceName(t, testSession), "running", testSession, "true"),
			wantErr:   "stop stale running container session target",
		},
		{
			name:      "still running with zero stop exit",
			stopOut:   podmanOutput(""),
			afterStop: podmanInspection(mustResourceName(t, testSession), "running", testSession, "true"),
			wantErr:   "still reported",
		},
		{
			name:      "transitional stopping state",
			stopOut:   core.CommandOutput{Status: 125, Stderr: []byte("conmon dead")},
			afterStop: podmanInspection(mustResourceName(t, testSession), "stopping", testSession, "true"),
			wantErr:   "stopping",
		},
		{
			name:      "re-inspect fails after stop",
			stopOut:   core.CommandOutput{Status: 125, Stderr: []byte("stop failed")},
			afterStop: core.CommandOutput{Status: 125, Stderr: []byte("inspect failed")},
			wantErr:   "re-inspect",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := newPodmanPreflightExecutor(
				recoveryPodmanList(mustResourceName(t, testSession), "running", testSession, "true"),
				core.CommandOutput{Status: 255, Stderr: []byte("Error: OCI runtime error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is not running")},
				tc.stopOut,
				tc.afterStop,
			)
			_, err := EnsureRecoveryTargetRunning(executor, plan)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want substring %q", err, tc.wantErr)
			}
			if len(executor.seen) != 4 {
				t.Fatalf("must not run Start when reconcile fails, ran %d commands", len(executor.seen))
			}
		})
	}
}

func TestDockerTargetRecoveryHasNoPodmanProbeOrStop(t *testing.T) {
	name := mustResourceName(t, testSession)
	locator := &core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorLocalDocker,
		ContainerID: name,
	}
	plan, err := TargetRecoveryPlan(locator, testSession)
	if err != nil || plan == nil {
		t.Fatalf("%v %v", plan, err)
	}
	if plan.Exists.Program != "docker" || !slices.Equal(plan.Exists.Args, []string{"container", "ls", "--all", "--no-trunc", "--format", "{{.ID}} {{.Names}}"}) {
		t.Fatalf("%s %q", plan.Exists.Program, plan.Exists.Args)
	}
	for _, state := range []string{"running", "stopping"} {
		executor := listingExecutor(t,
			listingStep{listingCommand("docker"), podmanOutput(recoveryListedID + " " + name + "\n")},
			listingStep{core.EngineCommand("docker", []string{"container", "inspect", recoveryListedID}), podmanInspection(name, state, testSession, "true")},
		)
		outcome, err := EnsureRecoveryTargetRunning(executor, plan)
		if state == "running" {
			if err != nil || outcome != core.TargetRecoveryOutcomeAlreadyRunning {
				t.Fatalf("%v %v", outcome, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "stopping") {
			t.Fatalf("expected refusal to start stopping container, got %v", err)
		}
	}
}

type stalePodmanRaceEngine struct {
	mu             sync.Mutex
	containerName  string
	ownerSession   string
	dbStatus       string
	alive          bool
	stops          int
	starts         int
	stoppedLive    bool
	sawStopping    bool
	stopEntered    chan struct{}
	releaseStop    chan struct{}
	stopSignalOnce sync.Once
}

func (e *stalePodmanRaceEngine) newExecutor() *testExecutor {
	exec := &testExecutor{}
	exec.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "check for Mjolnir session container", "inspect Mjolnir session container":
			e.mu.Lock()
			status := e.dbStatus
			if status == "stopping" {
				e.sawStopping = true
			}
			owner := e.ownerSession
			e.mu.Unlock()
			if command.Purpose == "check for Mjolnir session container" {
				return recoveryPodmanList(e.containerName, status, owner, "true"), nil
			}
			return podmanInspection(e.containerName, status, owner, "true"), nil
		case "probe running Mjolnir session container":
			e.mu.Lock()
			alive := e.alive
			e.mu.Unlock()
			if alive {
				return podmanOutput(""), nil
			}
			return core.CommandOutput{
				Status: 255,
				Stderr: []byte("Error: OCI runtime error: crun: the container `84f944b60b4915baffae59f396d346335349024ae71327efa37ab6d395c540b1` is not running"),
			}, nil
		case "stop stale Mjolnir session container":
			e.mu.Lock()
			if e.alive {
				e.stoppedLive = true
			}
			e.stops++
			e.dbStatus = "stopping"
			e.mu.Unlock()
			if e.stopEntered != nil {
				e.stopSignalOnce.Do(func() { close(e.stopEntered) })
			}
			if e.releaseStop != nil {
				<-e.releaseStop
			}
			e.mu.Lock()
			e.dbStatus = "exited"
			e.alive = false
			e.mu.Unlock()
			return core.CommandOutput{
				Status: 255,
				Stderr: []byte("Error: container 84f944b6 conmon exited prematurely, exit code could not be retrieved: conmon process killed"),
			}, nil
		case "start stopped Mjolnir session container":
			e.mu.Lock()
			e.starts++
			e.dbStatus = "running"
			e.alive = true
			e.mu.Unlock()
			return podmanOutput("container-id\n"), nil
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command purpose %q", command.Purpose)
		}
	}
	return exec
}

func TestConcurrentStalePodmanRecoverySerializesAcrossSharedContainer(t *testing.T) {
	ownerSession := "018f9dd2-a3b4-7c8d-9000-123456789aa1"
	childA := "018f9dd2-a3b4-7c8d-9000-123456789aa2"
	childB := "018f9dd2-a3b4-7c8d-9000-123456789aa3"
	name := mustResourceName(t, ownerSession)

	parentLocator := localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{})
	childALocator := localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{})
	childALocator.BorrowedFrom = &ownerSession
	childBLocator := localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{})
	childBLocator.BorrowedFrom = &ownerSession

	parentPlan, err := TargetRecoveryPlan(parentLocator, ownerSession)
	if err != nil || parentPlan == nil {
		t.Fatalf("%v %v", parentPlan, err)
	}
	parkedA, err := ParkedContainerOf(childALocator, childA)
	if err != nil || parkedA == nil {
		t.Fatalf("%v %v", parkedA, err)
	}
	parkedB, err := ParkedContainerOf(childBLocator, childB)
	if err != nil || parkedB == nil {
		t.Fatalf("%v %v", parkedB, err)
	}
	if parentPlan.ContainerKey == "" || parentPlan.ContainerKey != parkedA.plan.ContainerKey || parentPlan.ContainerKey != parkedB.plan.ContainerKey {
		t.Fatalf("shared container must produce identical lock keys: parent=%q a=%q b=%q",
			parentPlan.ContainerKey, parkedA.plan.ContainerKey, parkedB.plan.ContainerKey)
	}

	engine := &stalePodmanRaceEngine{
		containerName: name,
		ownerSession:  ownerSession,
		dbStatus:      "running",
		alive:         false,
		stopEntered:   make(chan struct{}),
		releaseStop:   make(chan struct{}),
	}

	// Start child A's recovery and pause it mid-stop.
	var releaseOnce sync.Once
	releaseStop := func() { releaseOnce.Do(func() { close(engine.releaseStop) }) }
	defer releaseStop()

	errA := make(chan error, 1)
	go func() {
		errA <- parkedA.Start(engine.newExecutor())
	}()
	select {
	case <-engine.stopEntered:
	case err := <-errA:
		t.Fatalf("child A Start finished before reaching stop: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for child A Start to reach stop")
	}

	// Concurrently wake sibling child B and recover the owning parent while A is
	// mid-reconciliation, plus observe parked state.
	errB := make(chan error, 1)
	go func() {
		errB <- parkedB.Start(engine.newExecutor())
	}()
	type parentResult struct {
		outcome core.TargetRecoveryOutcome
		err     error
	}
	resP := make(chan parentResult, 1)
	go func() {
		outcome, err := EnsureRecoveryTargetRunning(engine.newExecutor(), parentPlan)
		resP <- parentResult{outcome: outcome, err: err}
	}()
	type stateResult struct {
		state ContainerState
		err   error
	}
	resState := make(chan stateResult, 1)
	go func() {
		state, err := parkedB.State(engine.newExecutor())
		resState <- stateResult{state: state, err: err}
	}()

	// Wait until all three concurrent contenders have registered as waiters on
	// the same recovery lock entry.
	deadline := time.Now().Add(2 * time.Second)
	for {
		containerRecoveryLockMu.Lock()
		entry := containerRecoveryLockTable[parentPlan.ContainerKey]
		refs := 0
		if entry != nil {
			refs = entry.refs
		}
		containerRecoveryLockMu.Unlock()
		if refs == 4 {
			break
		}
		if time.Now().After(deadline) {
			releaseStop()
			t.Fatalf("expected 4 serialized contenders on %q, got refs=%d", parentPlan.ContainerKey, refs)
		}
		time.Sleep(5 * time.Millisecond)
	}

	releaseStop()

	if err := <-errA; err != nil {
		t.Fatalf("child A Start: %v", err)
	}
	if err := <-errB; err != nil {
		t.Fatalf("child B Start: %v", err)
	}
	if r := <-resP; r.err != nil || r.outcome != core.TargetRecoveryOutcomeAlreadyRunning {
		t.Fatalf("parent EnsureRecoveryTargetRunning = (%v, %v), want AlreadyRunning", r.outcome, r.err)
	}
	if r := <-resState; r.err != nil || r.state != ContainerStateRunning {
		t.Fatalf("concurrent State = (%v, %v), want ContainerStateRunning", r.state, r.err)
	}

	engine.mu.Lock()
	defer engine.mu.Unlock()
	if engine.stoppedLive {
		t.Fatal("a concurrent caller stopped the freshly restarted live container")
	}
	if engine.sawStopping {
		t.Fatal("a concurrent caller observed transient \"stopping\" state during reconciliation")
	}
	if engine.stops != 1 || engine.starts != 1 {
		t.Fatalf("expected exactly 1 stop and 1 start across all callers, got stops=%d starts=%d", engine.stops, engine.starts)
	}

	containerRecoveryLockMu.Lock()
	_, leaked := containerRecoveryLockTable[parentPlan.ContainerKey]
	containerRecoveryLockMu.Unlock()
	if leaked {
		t.Fatal("container recovery lock entry leaked after all callers finished")
	}
}

type cancellingRecoveryExecutor struct {
	testExecutor
	cancelled atomic.Bool
	paused    atomic.Bool
}

func (e *cancellingRecoveryExecutor) CancellationRequested() bool {
	return e.cancelled.Load()
}

func (e *cancellingRecoveryExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.cancelled.Load()
}

func (e *cancellingRecoveryExecutor) PauseDeadline() *core.DeadlinePause {
	e.paused.Store(true)
	return core.DeadlinePauseNone()
}

func TestContainerRecoveryLockHonorsCancellationAndPausesDeadline(t *testing.T) {
	ownerSession := "018f9dd2-a3b4-7c8d-9000-123456789ab1"
	name := mustResourceName(t, ownerSession)
	plan, err := TargetRecoveryPlan(localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{}), ownerSession)
	if err != nil || plan == nil {
		t.Fatalf("%v %v", plan, err)
	}
	engine := &stalePodmanRaceEngine{
		containerName: name,
		ownerSession:  ownerSession,
		dbStatus:      "running",
		alive:         false,
		stopEntered:   make(chan struct{}),
		releaseStop:   make(chan struct{}),
	}

	var releaseOnce sync.Once
	releaseStop := func() { releaseOnce.Do(func() { close(engine.releaseStop) }) }
	defer releaseStop()

	holderDone := make(chan error, 1)
	go func() {
		_, err := EnsureRecoveryTargetRunning(engine.newExecutor(), plan)
		holderDone <- err
	}()
	select {
	case <-engine.stopEntered:
	case err := <-holderDone:
		t.Fatalf("holder recovery finished before reaching stop: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for holder recovery to reach stop")
	}

	waiterExec := &cancellingRecoveryExecutor{}
	waiterExec.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		t.Errorf("cancelled waiter must not execute %q", command.Purpose)
		return core.CommandOutput{}, nil
	}
	waiterDone := make(chan error, 1)
	go func() {
		_, err := EnsureRecoveryTargetRunning(waiterExec, plan)
		waiterDone <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !waiterExec.paused.Load() {
		if time.Now().After(deadline) {
			releaseStop()
			t.Fatal("contended waiter did not pause its deadline")
		}
		time.Sleep(5 * time.Millisecond)
	}
	waiterExec.cancelled.Store(true)

	select {
	case err := <-waiterDone:
		if !errors.Is(err, core.ErrOperationCancelled) {
			releaseStop()
			t.Fatalf("expected ErrOperationCancelled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		releaseStop()
		t.Fatal("cancelled waiter did not abort promptly")
	}

	releaseStop()
	if err := <-holderDone; err != nil {
		t.Fatalf("holder failed: %v", err)
	}

	containerRecoveryLockMu.Lock()
	_, leaked := containerRecoveryLockTable[plan.ContainerKey]
	containerRecoveryLockMu.Unlock()
	if leaked {
		t.Fatal("container recovery lock entry leaked after cancelled waiter")
	}
}

func mustProvisionPlan(t *testing.T, template *core.TargetsTargetTemplate, mounts []core.AdditionalMount, workspace *string) core.CommandPlan {
	t.Helper()
	bundle := testBundle()
	plan, err := ProvisionPlan(template, testSession, "test-instance", &bundle, mounts, workspace)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func findPurpose(t *testing.T, commands []core.CommandSpec, purpose string) *core.CommandSpec {
	t.Helper()
	for index := range commands {
		if commands[index].Purpose == purpose {
			return &commands[index]
		}
	}
	t.Fatalf("no command %q", purpose)
	return nil
}

func TestPodmanPlanUsesOwnedNameLabelAndArgvClones(t *testing.T) {
	plan := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateLocalPodman,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, []string{"--cpus=4"}, core.TargetsPodmanWorkspaceStorage{})), nil, nil)
	name := mustResourceName(t, testSession)
	if plan.Commands[0].Program != "sh" {
		t.Fatal(plan.Commands[0].Program)
	}
	if !containsWindow(plan.Commands[0].Args, "--name", name) {
		t.Fatalf("%q", plan.Commands[0].Args)
	}
	identity := managedResourceIdentityArgs(managedResourceKindContainer, testSession, "test-instance")
	if !containsWindow(plan.Commands[0].Args, identity...) {
		t.Fatalf("%q", plan.Commands[0].Args)
	}
	clone := findPurpose(t, plan.Commands, "clone app")
	prefix := append([]string{"exec", "-i", name}, core.InContainerArgs([]string{"env", "LC_ALL=C", "git"})...)
	if !slices.Equal(clone.Args[:len(prefix)], prefix) {
		t.Fatalf("%q", clone.Args)
	}
	if !slices.Contains(clone.Args, "--") {
		t.Fatalf("%q", clone.Args)
	}
	if !slices.Contains(clone.Args, "/workspace/app") {
		t.Fatalf("%q", clone.Args)
	}
	bootstrap := findPurpose(t, plan.Commands, "install Git")
	for _, expected := range []string{"command -v git", "gh --version", "gh auth git-credential"} {
		if !strings.Contains(lastArg(bootstrap), expected) {
			t.Fatalf("%s lacks %s", lastArg(bootstrap), expected)
		}
	}
}

func TestPodmanVolumeWorkspaceIsPerSessionAndMountedForLocalAndSSHTargets(t *testing.T) {
	container := containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil,
		core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStoragePodmanVolume})
	local := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateLocalPodman, container), nil, nil)
	volume := mustResourceName(t, testSession) + "-workspace"
	create := local.Commands[0]
	if create.Program != "sh" {
		t.Fatal(create.Program)
	}
	if !strings.Contains(create.Args[1], "podman volume create") {
		t.Fatal(create.Args[1])
	}
	if !strings.Contains(create.Args[1], "podman volume rm --force") {
		t.Fatal(create.Args[1])
	}
	if !slices.Contains(create.Args, volume) {
		t.Fatalf("%q", create.Args)
	}
	if !slices.Contains(create.Args, fmt.Sprintf("%s:%s:rw,U", volume, core.ContainerWorkspace)) {
		t.Fatalf("%q", create.Args)
	}

	other, err := core.PodmanWorkspaceLocatorNamed(&container, mustResourceName(t, "118f9dd2-a3b4-7c8d-9000-123456789abc"))
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(other, core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorVolume, Name: volume}) {
		t.Fatalf("%v", other)
	}

	remote := mustProvisionPlan(t, sshContainerTarget(core.TargetsTargetTemplateSshPodman, container), nil, nil)
	remoteLine := lastArg(&remote.Commands[0])
	for _, expected := range []string{"podman volume create", volume, "/workspace:rw,U"} {
		if !strings.Contains(remoteLine, expected) {
			t.Fatalf("%s lacks %s", remoteLine, expected)
		}
	}
}

type enginePlan struct {
	engine string
	plan   core.CommandPlan
}

// containerPlansFor is every container plan for one session, keyed by
// engine, so the workspace a plan clones into and mounts can be checked the
// same way for all of them.
func containerPlansFor(t *testing.T, workspace *string) []enginePlan {
	t.Helper()
	container := func(storage core.TargetsPodmanWorkspaceStorage) core.TargetsContainerTemplate {
		return containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, storage)
	}
	hostHelper := core.TargetsPodmanWorkspaceStorage{
		Kind:   core.TargetsPodmanWorkspaceStorageHostHelper,
		Root:   "/srv/mj-workspaces",
		Helper: []string{"/opt/mj-helper"},
	}
	volume := core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStoragePodmanVolume}
	templates := []struct {
		engine   string
		template *core.TargetsTargetTemplate
	}{
		{"local podman volume", containerTarget(core.TargetsTargetTemplateLocalPodman, container(volume))},
		{"local podman host path", containerTarget(core.TargetsTargetTemplateLocalPodman, container(hostHelper))},
		{"local docker", containerTarget(core.TargetsTargetTemplateLocalDocker, container(core.TargetsPodmanWorkspaceStorage{}))},
		{"apple container", containerTarget(core.TargetsTargetTemplateAppleContainer, container(core.TargetsPodmanWorkspaceStorage{}))},
		{"ssh podman volume", sshContainerTarget(core.TargetsTargetTemplateSshPodman, container(volume))},
		{"ssh docker", sshContainerTarget(core.TargetsTargetTemplateSshDocker, container(core.TargetsPodmanWorkspaceStorage{}))},
	}
	plans := make([]enginePlan, 0, len(templates))
	for _, entry := range templates {
		plans = append(plans, enginePlan{entry.engine, mustProvisionPlan(t, entry.template, nil, workspace)})
	}
	return plans
}

// commandText is both plan shapes in one string: a local plan carries its
// argv, and an SSH plan carries one quoted command line.
func commandText(command *core.CommandSpec) string {
	return command.Program + " " + strings.Join(command.Args, " ")
}

func TestContainerPlansCloneAndMountUnderTheSessionWorkspace(t *testing.T) {
	workspace, err := core.NewContainerWorkspace(testSession)
	if err != nil {
		t.Fatal(err)
	}
	if workspace != core.Join("/workspace", testSession) {
		t.Fatal(workspace)
	}
	for _, entry := range containerPlansFor(t, &workspace) {
		clone := commandText(findPurpose(t, entry.plan.Commands, "clone app"))
		if !strings.Contains(clone, fmt.Sprintf("/workspace/%s/app", testSession)) {
			t.Fatalf("%s: %s", entry.engine, clone)
		}
		if strings.Contains(clone, " /workspace/app") {
			t.Fatalf("%s: %s", entry.engine, clone)
		}
		create := commandText(&entry.plan.Commands[0])
		if strings.Contains(entry.engine, "podman") && !strings.Contains(create, fmt.Sprintf(":/workspace/%s:rw", testSession)) {
			t.Fatalf("%s: %s", entry.engine, create)
		}
	}
}

func TestASessionWithoutARecordedContainerWorkspaceKeepsTheSharedOne(t *testing.T) {
	for _, entry := range containerPlansFor(t, nil) {
		clone := commandText(findPurpose(t, entry.plan.Commands, "clone app"))
		if !strings.Contains(clone, "/workspace/app") {
			t.Fatalf("%s: %s", entry.engine, clone)
		}
		if strings.Contains(clone, "/workspace/"+testSession) {
			t.Fatalf("%s: %s", entry.engine, clone)
		}
		create := commandText(&entry.plan.Commands[0])
		if strings.Contains(entry.engine, "podman") && !strings.Contains(create, ":/workspace:rw") {
			t.Fatalf("%s: %s", entry.engine, create)
		}
	}
}

func TestPodmanHostHelperCreatesTheExactWorkspaceBeforeLaunch(t *testing.T) {
	root := "/srv/mj-workspaces"
	plan := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateLocalPodman,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{
			Kind:   core.TargetsPodmanWorkspaceStorageHostHelper,
			Root:   root,
			Helper: []string{"sudo", "-n", "/opt/mj-helper"},
		})), nil, nil)
	resource := mustResourceName(t, testSession) + "-workspace"
	create := plan.Commands[0]
	if !strings.Contains(create.Args[1], `'/opt/mj-helper' create "$resource"`) {
		t.Fatal(create.Args[1])
	}
	if !strings.Contains(create.Args[1], `'/opt/mj-helper' destroy "$resource"`) {
		t.Fatal(create.Args[1])
	}
	if !slices.Contains(create.Args, fmt.Sprintf("%s/%s:/workspace:rw", root, resource)) {
		t.Fatalf("%q", create.Args)
	}
}

// assertSecretOnlyInSensitiveStdin: the secret never reaches the command's
// arguments, its rendered form or its serialized plan. Rust also checks that
// the Debug form says `<redacted>`; Go's fmt renders the unexported input as
// an address, so the check here is that the secret travels as sensitive
// stdin instead.
func assertSecretOnlyInSensitiveStdin(t *testing.T, command *core.CommandSpec, secret string) {
	t.Helper()
	if slices.ContainsFunc(command.Args, func(argument string) bool { return strings.Contains(argument, secret) }) {
		t.Fatalf("%q", command.Args)
	}
	for _, format := range []string{"%v", "%+v", "%#v"} {
		if strings.Contains(fmt.Sprintf(format, *command), secret) {
			t.Fatalf("%s rendering leaks the secret", format)
		}
	}
	if input, ok := command.SensitiveStdin(); !ok || !strings.Contains(string(input), secret) {
		t.Fatalf("the secret is not carried as sensitive stdin")
	}
	encoded, err := json.Marshal(*command)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), secret) {
		t.Fatal(string(encoded))
	}
}

// Hard-won: 15867df0: GitHub tokens were exposed in container argv.
func TestContainerSecretIsStreamedWithoutEnteringLocalCommandArguments(t *testing.T) {
	secret := "github-token-that-must-not-reach-argv"
	target := containerTarget(core.TargetsTargetTemplateLocalPodman,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, []string{"--env", "GH_TOKEN"}, core.TargetsPodmanWorkspaceStorage{}))
	plan := core.CommandPlan{
		Description: "exercise secret launcher",
		Commands: []core.CommandSpec{
			core.NewCommandSpec("sh", []string{"-c", `printf %s "$GH_TOKEN"`}).
				WithPurpose("read inherited secret").
				WithCreatesTarget(),
		},
	}

	if err := plan.ProvideTargetEnvironmentSecret(target, "GH_TOKEN", secret); err != nil {
		t.Fatal(err)
	}

	command := &plan.Commands[0]
	if command.Program != "sh" {
		t.Fatal(command.Program)
	}
	assertSecretOnlyInSensitiveStdin(t, command, secret)
	output, err := plan.Execute(core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if string(output[0].Stdout) != secret {
		t.Fatalf("%q", output[0].Stdout)
	}
}

// Hard-won: 15867df0: GitHub tokens were exposed in container argv.
func TestContainerSecretIsStreamedWithoutEnteringRemoteSSHArguments(t *testing.T) {
	secret := "remote-github-token-that-must-not-reach-argv"
	target := sshContainerTarget(core.TargetsTargetTemplateSshPodman,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, []string{"--env", "GH_TOKEN"}, core.TargetsPodmanWorkspaceStorage{}))
	plan := mustProvisionPlan(t, target, nil, nil)

	if err := plan.ProvideTargetEnvironmentSecret(target, "GH_TOKEN", secret); err != nil {
		t.Fatal(err)
	}

	index := slices.IndexFunc(plan.Commands, func(command core.CommandSpec) bool { return command.CreatesTarget })
	if index < 0 {
		t.Fatal("no command creates the target")
	}
	command := &plan.Commands[index]
	if command.Program != "ssh" {
		t.Fatal(command.Program)
	}
	if !strings.Contains(lastArg(command), "read -r GH_TOKEN") {
		t.Fatal(lastArg(command))
	}
	if !strings.Contains(lastArg(command), "'--env' 'GH_TOKEN'") {
		t.Fatal(lastArg(command))
	}
	assertSecretOnlyInSensitiveStdin(t, command, secret)
}

func TestPodmanPlanOnlyMarksPerRepositoryCloneCommandsForParallelExecution(t *testing.T) {
	plan := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateLocalPodman,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})), nil, nil)

	if bootstrap := findPurpose(t, plan.Commands, "install Git"); bootstrap.ParallelGroup != nil {
		t.Fatal(*bootstrap.ParallelGroup)
	}
	if mkdir := findPurpose(t, plan.Commands, "create bundle workspace"); mkdir.ParallelGroup != nil {
		t.Fatal(*mkdir.ParallelGroup)
	}
	cloneApp := findPurpose(t, plan.Commands, "clone app")
	cloneLib := findPurpose(t, plan.Commands, "clone libs/lib")
	if cloneApp.ParallelGroup == nil {
		t.Fatal("clone app joins no parallel group")
	}
	if !reflect.DeepEqual(cloneApp.ParallelGroup, cloneLib.ParallelGroup) {
		t.Fatalf("%v %v", cloneApp.ParallelGroup, cloneLib.ParallelGroup)
	}
}

// Hard-won: 9805bf67: Podman workers accumulated zombie children after turns.
func TestPodmanContainersReapZombiesAndAppleContainersKeepTheirDefaults(t *testing.T) {
	podman := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateLocalPodman,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})), nil, nil)
	if !containsWindow(podman.Commands[0].Args, "run", "--init") {
		t.Fatalf("%q", podman.Commands[0].Args)
	}

	remote := mustProvisionPlan(t, sshContainerTarget(core.TargetsTargetTemplateSshPodman,
		containerTemplate("dev:1", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})), nil, nil)
	if !strings.Contains(lastArg(&remote.Commands[0]), "'podman' 'run' '--init'") {
		t.Fatal(lastArg(&remote.Commands[0]))
	}

	apple := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateAppleContainer,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})), nil, nil)
	if apple.Commands[0].Args[0] != "run" {
		t.Fatalf("%q", apple.Commands[0].Args)
	}
	if slices.Contains(apple.Commands[0].Args, "--init") {
		t.Fatalf("%q", apple.Commands[0].Args)
	}
}

// `never` means never, including the daemon's own background download.
func TestANeverPolicyIsNotPrePulled(t *testing.T) {
	if _, ok := core.ImageRefreshFor(core.ImageHost{Kind: core.ImageHostLocalPodman}, "ghcr.io/example/dev:latest", nil, core.ImagePullPolicyNever); ok {
		t.Fatal("a never policy asked for no background download")
	}
}

// Apple's `container` CLI spells both commands differently from Podman and
// Docker: `image pull` rather than `pull`, no `--format` on `image inspect`,
// no `--platform` (it runs native images only), and no `-f` on `image prune`.
// Hard-won: 8c5355ea: Auto images left first Create waiting for a background download.
func TestAnAppleContainerImageRefreshUsesTheContainerCLI(t *testing.T) {
	refresh, ok := core.ImageRefreshFor(core.ImageHost{Kind: core.ImageHostAppleContainer}, "ghcr.io/example/dev:latest", stringPointer("linux/arm64"), core.ImagePullPolicyAuto)
	if !ok {
		t.Fatal("an apple container image is downloaded in the background")
	}

	if refresh.Host.Label() != "apple container" {
		t.Fatal(refresh.Host.Label())
	}
	for _, check := range []struct {
		command core.CommandSpec
		args    []string
	}{
		{refresh.Pull, []string{"image", "pull", "ghcr.io/example/dev:latest"}},
		{refresh.ImageID, []string{"image", "inspect", "ghcr.io/example/dev:latest"}},
		{refresh.Prune, []string{"image", "prune"}},
	} {
		if check.command.Program != "container" {
			t.Fatal(check.command.Program)
		}
		if !slices.Equal(check.command.Args, check.args) {
			t.Fatalf("%q", check.command.Args)
		}
	}
}

func pullArgument(args []string) (string, bool) {
	index := slices.IndexFunc(args, func(argument string) bool { return strings.HasPrefix(argument, "--pull=") })
	if index < 0 {
		return "", false
	}
	return args[index], true
}

func mustContainerRunArgs(t *testing.T, engine string, template core.TargetsContainerTemplate) []string {
	t.Helper()
	args, err := containerRunArgs(engine, &template, "container-name", testSession, "test-instance", nil, nil, "/workspace", true)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

// A launch never waits on a registry under the default policy. The daemon
// refreshes remote `:latest` images in the background instead, so a session
// starts from whatever the host already has.
// Hard-won: 49a5b3e9: default image refreshes delayed session startup by minutes.
func TestAnAutomaticPullPolicyNeverPullsDuringALaunch(t *testing.T) {
	for _, engine := range []string{"podman", "docker"} {
		for _, image := range []string{
			"ghcr.io/example/dev:latest",
			"ghcr.io/example/dev",
			"ghcr.io/example/dev:1.2.3",
			"localhost/example/dev:latest",
			"local/example:latest",
			"ghcr.io/example/dev@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		} {
			args := mustContainerRunArgs(t, engine, containerTemplate(image, core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{}))
			pull, found := pullArgument(args)
			// Podman spells "use the cached image" as no flag at all; Docker
			// needs the flag.
			if engine == "podman" {
				if found {
					t.Fatalf("unexpected %s pull policy for %s: %s", engine, image, pull)
				}
			} else if !found || pull != "--pull=missing" {
				t.Fatalf("unexpected %s pull policy for %s: %s", engine, image, pull)
			}
		}
	}
}

func TestContainerGpuAndShmEngineArguments(t *testing.T) {
	for _, engine := range []string{"podman", "docker"} {
		for _, gpus := range []string{"all", "0,2"} {
			gpusSetting, shmSetting := gpus, "16g"
			template := core.TargetsContainerTemplate{
				Image:            "test:1",
				PullPolicy:       core.ImagePullPolicyMissing,
				ExtraRunArgs:     []string{},
				WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{},
				Gpus:             &gpusSetting,
				ShmSize:          &shmSetting,
			}
			args := mustContainerRunArgs(t, engine, template)
			parsed, err := core.ParseContainerGpus(gpus)
			if err != nil {
				t.Fatal(err)
			}
			expected, err := containerGpuArgs(engine, parsed)
			if err != nil {
				t.Fatal(err)
			}
			if !containsSubsequence(args, expected) {
				t.Fatalf("%s %s: %q lacks %q", engine, gpus, args, expected)
			}
			if !containsSubsequence(args, []string{"--shm-size", "17179869184"}) {
				t.Fatalf("%s %s: %q lacks the shm size", engine, gpus, args)
			}
			if _, err := containerRunArgs("container", &template, "container-name", testSession, "test-instance", nil, nil, "/workspace", true); err == nil {
				t.Fatal("an unsupported engine accepted GPUs")
			}
		}
	}
	all, err := core.ParseContainerGpus("all")
	if err != nil {
		t.Fatal(err)
	}
	selected, err := core.ParseContainerGpus("0,2")
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		engine string
		gpus   core.ContainerGpus
		want   []string
	}{
		{"podman", all, []string{"--device", "nvidia.com/gpu=all", "--label", "dev.mj.container-gpus=all"}},
		{"podman", selected, []string{
			"--device", "nvidia.com/gpu=0", "--device", "nvidia.com/gpu=2", "--label", "dev.mj.container-gpus=0,2",
		}},
		{"docker", selected, []string{"--gpus", "\"device=0,2\"", "--label", "dev.mj.container-gpus=0,2"}},
	} {
		got, err := containerGpuArgs(testCase.engine, testCase.gpus)
		if err != nil || !slices.Equal(got, testCase.want) {
			t.Fatalf("%s %+v: %q, %v", testCase.engine, testCase.gpus, got, err)
		}
	}
	if got, err := containerShmSizeArgs("docker", 1024); err != nil || !slices.Equal(got, []string{"--shm-size", "1024"}) {
		t.Fatalf("shm args %q, %v", got, err)
	}
	if _, err := containerGpuArgs("container", all); err == nil {
		t.Fatal("an unsupported engine accepted GPUs")
	}
	if _, err := containerShmSizeArgs("docker", 0); err == nil {
		t.Fatal("a zero shm size was accepted")
	}
	if !strings.Contains(core.CdiGpuRemediationHint("CDI: nvidia.com/gpu not found"), "nvidia-ctk") {
		t.Fatal("the CDI failure has no hint")
	}
	if got := core.CdiGpuRemediationHint("unrelated"); got != "" {
		t.Fatalf("hint %q", got)
	}
}

// containsSubsequence reports whether window occurs in args as consecutive
// elements (Rust's `args.windows(n).any(|w| w == window)`).
func containsSubsequence(args, window []string) bool {
	for start := 0; start+len(window) <= len(args); start++ {
		if slices.Equal(args[start:start+len(window)], window) {
			return true
		}
	}
	return false
}

// A configured policy is a decision about launches, and it survives.
func TestAnExplicitNewerPullPolicyStillPullsDuringALaunch(t *testing.T) {
	for _, image := range []string{"ghcr.io/example/dev:latest", "ghcr.io/example/dev:1.2.3"} {
		args := mustContainerRunArgs(t, "podman", containerTemplate(image, core.ImagePullPolicyNewer, nil, core.TargetsPodmanWorkspaceStorage{}))
		if !slices.Contains(args, "--pull=newer") {
			t.Fatalf("explicit newer policy lost for %s: %q", image, args)
		}
	}
}

func TestExplicitPodmanPullPolicyOverridesImageTagDefaults(t *testing.T) {
	for _, testCase := range []struct {
		policy   core.ImagePullPolicy
		expected string
	}{
		{core.ImagePullPolicyAlways, "--pull=always"},
		{core.ImagePullPolicyNewer, "--pull=newer"},
		{core.ImagePullPolicyMissing, ""},
		{core.ImagePullPolicyNever, "--pull=never"},
	} {
		args := mustContainerRunArgs(t, "podman", containerTemplate("ghcr.io/example/dev:1.2.3", testCase.policy, nil, core.TargetsPodmanWorkspaceStorage{}))
		if pull, _ := pullArgument(args); pull != testCase.expected {
			t.Fatalf("%s: %q", testCase.policy, pull)
		}
	}
}

func TestDockerPullPolicyUsesSupportedDigestAwareRunModes(t *testing.T) {
	for _, testCase := range []struct {
		policy   core.ImagePullPolicy
		expected string
	}{
		{core.ImagePullPolicyAlways, "--pull=always"},
		{core.ImagePullPolicyNewer, "--pull=always"},
		{core.ImagePullPolicyMissing, "--pull=missing"},
		{core.ImagePullPolicyNever, "--pull=never"},
	} {
		args := mustContainerRunArgs(t, "docker", containerTemplate("ghcr.io/example/dev:1.2.3", testCase.policy, nil, core.TargetsPodmanWorkspaceStorage{}))
		if !slices.Contains(args, testCase.expected) {
			t.Fatalf("%q", args)
		}
		if slices.Contains(args, "--pull=newer") {
			t.Fatalf("%q", args)
		}
	}
}

// New rootless Podman containers store uid 0 as their configured user and
// leave HOME to the image. Podman exec then uses the recorded identity,
// including the original image user in legacy containers.
func TestPodmanContainersUseRootInTheDefaultNamespace(t *testing.T) {
	template := containerTemplate("ghcr.io/example/dev:1.2.3", core.ImagePullPolicyMissing, nil, core.TargetsPodmanWorkspaceStorage{})
	podman := mustContainerRunArgs(t, "podman", template)
	if !containsWindow(podman, "--user", "0:0") {
		t.Fatalf("%q", podman)
	}
	if !slices.Contains(podman, "--cap-add=PERFMON") {
		t.Fatalf("%q", podman)
	}
	if !containsWindow(podman, "--security-opt", "label=disable") {
		t.Fatalf("SELinux would deny the unlabeled host cache and workspace mounts: %q", podman)
	}
	if slices.ContainsFunc(podman, func(argument string) bool { return strings.HasPrefix(argument, "HOME=") }) {
		t.Fatalf("HOME must come from the image: %q", podman)
	}
	if slices.ContainsFunc(podman, func(argument string) bool { return strings.HasPrefix(argument, "--userns") }) {
		t.Fatalf("%q", podman)
	}

	for _, engine := range []string{"docker", "container"} {
		args := mustContainerRunArgs(t, engine, template)
		if slices.ContainsFunc(args, func(argument string) bool { return strings.HasPrefix(argument, "--userns") }) {
			t.Fatalf("%s must keep its own user namespace", engine)
		}
		if slices.Contains(args, "0:0") {
			t.Fatalf("%s: %q", engine, args)
		}
		if slices.Contains(args, "label=disable") {
			t.Fatalf("%s does not need Podman's SELinux adjustment: %q", engine, args)
		}
		if slices.Contains(args, "--cap-add=PERFMON") {
			t.Fatalf("%s: %q", engine, args)
		}
	}
}

func TestPodmanExecUsesTheContainerRecordedUser(t *testing.T) {
	podman := core.ContainerExec("podman", "container-name", []string{"id"})
	if !slices.Equal(podman.Args, []string{"exec", "-i", "container-name", "id"}) {
		t.Fatalf("%q", podman.Args)
	}
	docker := core.ContainerExec("docker", "container-name", []string{"id"})
	if !slices.Equal(docker.Args, []string{"exec", "-i", "container-name", "id"}) {
		t.Fatalf("%q", docker.Args)
	}
}

func threeAttachments() []core.AdditionalMount {
	return []core.AdditionalMount{
		{Source: "/host/cache", Destination: "/mnt/cache", Access: core.MountAccessCow},
		{Source: "/host/models", Destination: "/mnt/models", Access: core.MountAccessRo},
		{Source: "/host/build-cache", Destination: "/mnt/build-cache", Access: core.MountAccessRw},
	}
}

func TestPodmanAdditionalMountsUseCopyOnWriteOverlayVolumes(t *testing.T) {
	plan := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateLocalPodman,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})), threeAttachments(), nil)

	for _, volume := range []string{"/host/cache:/mnt/cache:O", "/host/models:/mnt/models:ro", "/host/build-cache:/mnt/build-cache:rw"} {
		if !containsWindow(plan.Commands[0].Args, "--volume", volume) {
			t.Fatalf("%q lacks %s", plan.Commands[0].Args, volume)
		}
	}
}

func TestAdditionalMountsKeepTheLegacyShapeUnlessReadWrite(t *testing.T) {
	parse := func(text string) core.MountAccess {
		var mount core.AdditionalMount
		if err := json.Unmarshal([]byte(text), &mount); err != nil {
			t.Fatal(err)
		}
		return mount.Access
	}
	if got := parse(`{"source":"/a","destination":"/b","read_only":true}`); got != core.MountAccessRo {
		t.Fatal(got)
	}
	if got := parse(`{"source":"/a","destination":"/b","read_only":false}`); got != core.MountAccessCow {
		t.Fatal(got)
	}
	if got := parse(`{"source":"/a","destination":"/b"}`); got != core.MountAccessCow {
		t.Fatal(got)
	}

	mount := func(access core.MountAccess) core.AdditionalMount {
		return core.AdditionalMount{Source: "/a", Destination: "/b", Access: access}
	}
	asValue := func(value any) any {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var decoded any
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	// Older builds reject unknown fields, so only read-write may add one.
	if got := asValue(mount(core.MountAccessRo)); !reflect.DeepEqual(got, map[string]any{"source": "/a", "destination": "/b", "read_only": true}) {
		t.Fatalf("%v", got)
	}
	if got := asValue(mount(core.MountAccessCow)); !reflect.DeepEqual(got, map[string]any{"source": "/a", "destination": "/b", "read_only": false}) {
		t.Fatalf("%v", got)
	}
	readWrite := mount(core.MountAccessRw)
	encoded, err := json.Marshal(readWrite)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, map[string]any{"source": "/a", "destination": "/b", "read_only": false, "access": "rw"}) {
		t.Fatalf("%v", decoded)
	}
	var roundTrip core.AdditionalMount
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if roundTrip != readWrite {
		t.Fatalf("%v", roundTrip)
	}
}

func TestDockerAdditionalMountsUseManagedOverlayAndReadOnlyBindVolumes(t *testing.T) {
	plan := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateLocalDocker,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})), threeAttachments(), nil)

	create := plan.Commands[0]
	name := mustResourceName(t, testSession)
	volume := name + "-mount-0"
	if create.Program != "sh" {
		t.Fatal(create.Program)
	}
	if !create.CreatesTarget {
		t.Fatal("the overlay launch does not create the target")
	}
	for _, expected := range []string{"docker volume create", "--opt type=overlay", "lowerdir=$source,upperdir=$upper,workdir=$work", "refusing foreign Docker volume"} {
		if !strings.Contains(create.Args[1], expected) {
			t.Fatalf("script lacks %s", expected)
		}
	}
	if !slices.Contains(create.Args, "/host/cache") || !slices.Contains(create.Args, volume) {
		t.Fatalf("%q", create.Args)
	}
	if !containsWindow(create.Args, "--volume", volume+":/mnt/cache") {
		t.Fatalf("%q", create.Args)
	}
	if !containsWindow(create.Args, "--volume", "/host/models:/mnt/models:ro") {
		t.Fatalf("%q", create.Args)
	}
	// A read-write mount is a plain bind: no overlay volume is created for it.
	if !containsWindow(create.Args, "--volume", "/host/build-cache:/mnt/build-cache") {
		t.Fatalf("%q", create.Args)
	}
	// The overlay script reads its own leading arguments and then one
	// `ordinal source volume` triple per copy-on-write attachment, up to the
	// `--` separator. Only the copy-on-write source is handed to it.
	separator := slices.Index(create.Args, "--")
	if separator < 0 {
		t.Fatal("the overlay script separates its arguments from the run command")
	}
	if !slices.Equal(create.Args[2:7], []string{"hel-docker-run", testSession, name, "ubuntu:24.04", "missing"}) {
		t.Fatalf("%q", create.Args[2:7])
	}
	if !slices.Equal(create.Args[8:separator], []string{"0", "/host/cache", volume}) {
		t.Fatalf("%q", create.Args[8:separator])
	}
	if !slices.Contains(create.Args, "--pull=missing") || !slices.Contains(create.Args, "--init") {
		t.Fatalf("%q", create.Args)
	}

	clone := findPurpose(t, plan.Commands, "clone app")
	if clone.Program != "docker" {
		t.Fatal(clone.Program)
	}
	prefix := append([]string{"exec", "-i", name}, core.InContainerArgs([]string{"env", "LC_ALL=C", "git"})...)
	if !slices.Equal(clone.Args[:len(prefix)], prefix) {
		t.Fatalf("%q", clone.Args)
	}
}

func TestFilesystemProbeAnswersPositionallyAndReachesThePodmanHost(t *testing.T) {
	executor := newPodmanPreflightExecutor(podmanOutput("ext4\nnfs\n"))
	paths := []string{"/host/cache", "/host/models"}

	types, err := ProbeFilesystemTypes(nil, paths, executor)
	if err != nil || !slices.Equal(types, []string{"ext4", "nfs"}) {
		t.Fatalf("%q %v", types, err)
	}
	seen := executor.seen
	if seen[0].Program != "sh" || seen[0].Args[0] != "-c" {
		t.Fatalf("%v", seen[0])
	}
	if !slices.Equal(seen[0].Args[3:], []string{"/host/cache", "/host/models"}) {
		t.Fatalf("%q", seen[0].Args)
	}

	remote := newPodmanPreflightExecutor(podmanOutput("ext4\nnfs\n"))
	ssh := testSSH()
	if _, err := ProbeFilesystemTypes(&ssh, paths, remote); err != nil {
		t.Fatal(err)
	}
	if remote.seen[0].Program != "ssh" {
		t.Fatal(remote.seen[0].Program)
	}
	line := lastArg(&remote.seen[0])
	if !strings.HasPrefix(UnwrappedRemoteLine(line), "'sh' '-c' ") ||
		!strings.HasSuffix(line, "'hel-filesystem' '/host/cache' '/host/models'") {
		t.Fatalf("%q", remote.seen[0].Args)
	}
}

// macOS output, recorded from `df -P` and `mount`, where device names and
// mount points carry spaces and `%`, names share prefixes, and one point is
// mounted twice. Every awkward case lands in one run of the real script.
// Hard-won: #1330: a `%` in a macOS mount point cut the mount point short and lost its filesystem.
// Hard-won: #1330: macOS `/bin/sh`, bash 3.2, could not parse the probe's `case` patterns inside `$(...)`.
func TestMacosFilesystemProbeReadsAwkwardMountPointsFromDfAndMount(t *testing.T) {
	// The recorded tools are shell functions, which the shell runs before any
	// program on PATH: on Windows, Git's shell puts its own uname, df and
	// mount ahead of any PATH a test sets.
	recorded := `uname() { echo Darwin; }
mount() {
cat <<'EOF'
/dev/disk3s1s1 on / (apfs, sealed, local, read-only, journaled)
devfs on /dev (devfs, local, nobrowse)
/dev/disk3s5 on /System/Volumes/Data (apfs, local, journaled, nobrowse, protect, root data)
map auto_home on /System/Volumes/Data/home (autofs, automounted, nobrowse)
//builder@nas._smb._tcp.local/My Share on /Volumes/My Share (smbfs, nodev, nosuid, mounted by builder)
/dev/disk5s1 on /Volumes/My Share 2 (exfat, local, nodev, nosuid, noowners)
/dev/disk6s1 on /Volumes/50% done (hfs, local, journaled)
map -fstab on /Volumes/stack (autofs, automounted)
nas:/export on /Volumes/stack (nfs, nodev, nosuid, mounted by builder)
EOF
}
df() {
echo 'Filesystem                              512-blocks      Used Available Capacity  Mounted on'
case $3 in
    /Users/*) echo '/dev/disk3s5                             965595304 773624968 154366136    84%    /System/Volumes/Data' ;;
    '/Volumes/My Share 2'/*) echo '/dev/disk5s1  1000 100 900  10%    /Volumes/My Share 2' ;;
    '/Volumes/My Share'/*) echo '//builder@nas._smb._tcp.local/My Share  1000 100 900  10%    /Volumes/My Share' ;;
    '/Volumes/50% done'/*) echo '/dev/disk6s1  1000 500 500  50%    /Volumes/50% done' ;;
    /Volumes/stack/*) echo 'nas:/export  1000 100 900  10%    /Volumes/stack' ;;
    /nowhere/*) echo 'ghost  1000 100 900  10%    /nowhere' ;;
    *) echo '/dev/disk3s1s1  1000 100 900  10%    /' ;;
esac
}
`
	// The probe is a script for the target's POSIX shell.
	shell, err := core.POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	probe := func(paths ...string) core.CommandOutput {
		args := append([]string{"-c", recorded + filesystemTypesScript, "hel-filesystem"}, paths...)
		command := core.NewCommandSpec(shell, args).WithPurpose("test macOS filesystem probe")
		output, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}

	output := probe(
		"/Users/builder/.cache/mjolnir/build",
		"/Volumes/My Share/models",
		"/Volumes/My Share 2/scratch",
		"/Volumes/50% done/cache",
		"/Volumes/stack/data",
		"/opt/tools",
	)
	if got := preflightLossy(output.Stdout); got != "apfs\nsmbfs\nexfat\nhfs\nnfs\napfs\n" {
		t.Fatalf("%q: %s", got, output.Stderr)
	}

	// A mount point `mount` does not list fails visibly instead of guessing.
	output = probe("/nowhere/cache")
	if output.Status == 0 {
		t.Fatal("the probe guessed a filesystem for an unlisted mount point")
	}
	if !strings.Contains(preflightLossy(output.Stderr), "mount lists no filesystem holding /nowhere/cache") {
		t.Fatal(preflightLossy(output.Stderr))
	}
}

// The probe asks the host's own tools, whose output differs by platform:
// macOS `stat` cannot name a filesystem, so there it reads `df` and `mount`.
// A Windows host's own filesystems are never probed: its container engines
// run in a VM that reaches host directories through a file share (Docker is
// read-only there without a probe, and Podman is a remote engine that
// preflight refuses), and only a bare session or the shared build cache asks
// about the host itself.
func TestFilesystemProbeNamesThisHostsFilesystemsInOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291, #1293: nothing probes a Windows host's own filesystems; it runs no local bare session and no shared build cache, and its container engines run in a VM")
	}
	root := t.TempDir()
	spaced := filepath.Join(root, "a directory with spaces")
	if err := os.Mkdir(spaced, 0o755); err != nil {
		t.Fatal(err)
	}
	paths := []string{root, spaced}

	filesystems, err := ProbeFilesystemTypes(nil, paths, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}

	if len(filesystems) != 2 {
		t.Fatalf("%q", filesystems)
	}
	for _, filesystem := range filesystems {
		if filesystem == "" || strings.ContainsAny(filesystem, " \t\n\r\v\f") {
			t.Fatalf("%q", filesystems)
		}
	}
	if filesystems[0] != filesystems[1] {
		t.Fatalf("%q", filesystems)
	}
}

func TestFilesystemProbeRejectsAPartialOrFailedAnswer(t *testing.T) {
	short := newPodmanPreflightExecutor(podmanOutput("ext4\n"))
	_, err := ProbeFilesystemTypes(nil, []string{"/host/cache", "/host/models"}, short)
	if err == nil || !strings.Contains(err.Error(), "named 1 filesystems for 2 directories") {
		t.Fatalf("%v", err)
	}

	failed := newPodmanPreflightExecutor(core.CommandOutput{
		Status: 1,
		Stdout: []byte{},
		Stderr: []byte("stat: cannot read file system information"),
	})
	_, err = ProbeFilesystemTypes(nil, []string{"/host/cache"}, failed)
	if err == nil || !strings.Contains(err.Error(), "cannot read file system information") {
		t.Fatalf("%v", err)
	}
}

func TestAppleAdditionalMountsUseReadOnlyBindFallback(t *testing.T) {
	mounts := []core.AdditionalMount{{Source: "/Users/me/assets", Destination: "/mnt/assets", Access: core.MountAccessCow}}
	plan := mustProvisionPlan(t, containerTarget(core.TargetsTargetTemplateAppleContainer,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})), mounts, nil)

	index := slices.IndexFunc(plan.Commands, func(command core.CommandSpec) bool { return command.CreatesTarget })
	if index < 0 {
		t.Fatal("no command creates the target")
	}
	run := plan.Commands[index]
	if !containsWindow(run.Args, "--mount", "type=bind,source=/Users/me/assets,target=/mnt/assets,readonly") {
		t.Fatalf("%q", run.Args)
	}
}

func TestApplePullPolicyPreparesMutableAndPinnedImages(t *testing.T) {
	for _, testCase := range []struct {
		policy   core.ImagePullPolicy
		expected []string
	}{
		{core.ImagePullPolicyAlways, []string{"image", "pull", "ghcr.io/example/dev:1"}},
		{core.ImagePullPolicyNewer, []string{"image", "pull", "ghcr.io/example/dev:1"}},
		{core.ImagePullPolicyNever, []string{"image", "inspect", "ghcr.io/example/dev:1"}},
		{core.ImagePullPolicyMissing, nil},
	} {
		template := containerTemplate("ghcr.io/example/dev:1", testCase.policy, nil, core.TargetsPodmanWorkspaceStorage{})
		commands := appleImagePrepareCommands(&template)
		if testCase.expected == nil {
			if len(commands) != 0 {
				t.Fatalf("%s: %v", testCase.policy, commands)
			}
			continue
		}
		if len(commands) == 0 || !slices.Equal(commands[0].Args, testCase.expected) {
			t.Fatalf("%s: %v", testCase.policy, commands)
		}
	}
}

func TestAppleCleanupConfirmsAbsenceByTheExactProvisionedContainerID(t *testing.T) {
	containerID := mustResourceName(t, testSession)
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: containerID}
	const row = `{"configuration":{"id":%q,"labels":{"dev.mj.managed":"true","dev.mj.session":%q}},"status":{"state":"running"}}`
	unrelated := fmt.Sprintf(row, "unrelated-id", testSession)
	owned := fmt.Sprintf(row, containerID, testSession)
	stillLive := newPodmanPreflightExecutor(podmanOutput("[" + unrelated + "," + owned + "]"))

	absent, err := CleanupTargetIsConfirmedAbsent(locator, testSession, stillLive)
	if err != nil || absent {
		t.Fatalf("%v %v", absent, err)
	}
	if !slices.Equal(stillLive.seen[0].Args, []string{"list", "--all", "--format", "json"}) {
		t.Fatalf("%q", stillLive.seen[0].Args)
	}

	gone := newPodmanPreflightExecutor(podmanOutput("[" + unrelated + "]"))
	if absent, err := CleanupTargetIsConfirmedAbsent(locator, testSession, gone); err != nil || !absent {
		t.Fatalf("%v %v", absent, err)
	}

	malformed := newPodmanPreflightExecutor(podmanOutput(fmt.Sprintf(`[{"id":%q}]`, containerID)))
	if absent, err := CleanupTargetIsConfirmedAbsent(locator, testSession, malformed); err == nil || absent {
		t.Fatalf("malformed listing: absent = %v, err = %v", absent, err)
	}

	failed := newPodmanPreflightExecutor(core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte("service unavailable")})
	if _, err := CleanupTargetIsConfirmedAbsent(locator, testSession, failed); err == nil {
		t.Fatal("an unavailable service confirmed absence")
	}
}

func TestDockerCleanupConfirmationDistinguishesLiveAbsentAndUnreachable(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: mustResourceName(t, testSession)}
	live := newPodmanPreflightExecutor(core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte{}})
	if absent, err := CleanupTargetIsConfirmedAbsent(locator, testSession, live); err != nil || absent {
		t.Fatalf("%v %v", absent, err)
	}
	if !strings.Contains(live.seen[0].Args[1], "resource_exists docker container") {
		t.Fatal(live.seen[0].Args[1])
	}

	gone := newPodmanPreflightExecutor(podmanOutput(""))
	if absent, err := CleanupTargetIsConfirmedAbsent(locator, testSession, gone); err != nil || !absent {
		t.Fatalf("%v %v", absent, err)
	}

	unreachable := newPodmanPreflightExecutor(core.CommandOutput{Status: 2, Stdout: []byte{}, Stderr: []byte("daemon unavailable")})
	if _, err := CleanupTargetIsConfirmedAbsent(locator, testSession, unreachable); err == nil {
		t.Fatal("an unreachable daemon confirmed absence")
	}
}

func TestPodmanCleanupConfirmationChecksContainerAndWorkspaceStorage(t *testing.T) {
	name := mustResourceName(t, testSession)
	volume := name + "-workspace"
	locator := localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorVolume, Name: volume})
	live := newPodmanPreflightExecutor(core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte{}})
	if absent, err := CleanupTargetIsConfirmedAbsent(locator, testSession, live); err != nil || absent {
		t.Fatalf("%v %v", absent, err)
	}
	command := live.seen[0]
	if command.Program != "sh" {
		t.Fatal(command.Program)
	}
	if !strings.Contains(command.Args[1], "resource_exists podman container") || !strings.Contains(command.Args[1], "resource_exists podman volume") {
		t.Fatal(command.Args[1])
	}
	if !slices.Contains(command.Args, volume) {
		t.Fatalf("%q", command.Args)
	}

	gone := newPodmanPreflightExecutor(podmanOutput(""))
	if absent, err := CleanupTargetIsConfirmedAbsent(locator, testSession, gone); err != nil || !absent {
		t.Fatalf("%v %v", absent, err)
	}

	unreachable := newPodmanPreflightExecutor(core.CommandOutput{Status: 2, Stdout: []byte{}, Stderr: []byte("daemon unavailable")})
	if _, err := CleanupTargetIsConfirmedAbsent(locator, testSession, unreachable); err == nil {
		t.Fatal("an unreachable daemon confirmed absence")
	}
}

func TestRemotePodmanCleanupConfirmationUsesTheRecordedHelperResource(t *testing.T) {
	name := mustResourceName(t, testSession)
	resource := name + "-workspace"
	locator := sshPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{
		Kind:     core.TargetsPodmanWorkspaceLocatorHostPath,
		Path:     "/srv/mj-workspaces/" + resource,
		Helper:   []string{"sudo", "-n", "/opt/mj-helper"},
		Resource: resource,
	})
	gone := newPodmanPreflightExecutor(podmanOutput(""))

	if absent, err := CleanupTargetIsConfirmedAbsent(locator, testSession, gone); err != nil || !absent {
		t.Fatalf("%v %v", absent, err)
	}
	command := gone.seen[0]
	if command.Program != "ssh" {
		t.Fatal(command.Program)
	}
	remote := lastArg(&command)
	for _, expected := range []string{"'/opt/mj-helper'", "status", resource} {
		if !strings.Contains(remote, expected) {
			t.Fatalf("%s lacks %s", remote, expected)
		}
	}
}

func TestSetupSmokeTestRemovesAContainerAfterAFailedExec(t *testing.T) {
	executor := newFakeExecutor(1)

	_, err := RunSetupSmokeTest(containerTarget(core.TargetsTargetTemplateAppleContainer,
		containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})), "setup-123", executor)
	if err == nil {
		t.Fatal("the smoke test passed after a failed exec")
	}
	if len(executor.seen) != 3 {
		t.Fatalf("%d commands", len(executor.seen))
	}
	if executor.seen[2].Args[0] != "rm" {
		t.Fatalf("%q", executor.seen[2].Args)
	}
}

func TestHostCapacityCountsZfsArcAboveItsMinimumAsAvailableMemory(t *testing.T) {
	skipUnlessLinux(t)
	directory := t.TempDir()
	writeFile(t, filepath.Join(directory, "meminfo"), "MemTotal: 1000 kB\nMemAvailable: 400 kB\nSwapTotal: 10 kB\nSwapFree: 8 kB\n")
	sample := func() core.CommandOutput {
		command := core.NewCommandSpec("sh", []string{"-c", hostResourceUsageScript, "sh", directory}).
			WithPurpose("test host available-memory accounting")
		output, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}

	withoutArc := sample()
	if withoutArc.Status != 0 {
		t.Fatalf("%d: %s", withoutArc.Status, withoutArc.Stderr)
	}
	values := parseKeyValues(withoutArc.Stdout)
	if values["memory.current"] != "614400" || values["memory.max"] != "1024000" {
		t.Fatalf("%v", values)
	}

	arcstats := filepath.Join(directory, "spl/kstat/zfs")
	mkdirAll(t, arcstats)
	writeFile(t, filepath.Join(arcstats, "arcstats"), "c_min 4 102400\nsize 4 409600\n")

	withArc := sample()
	if withArc.Status != 0 {
		t.Fatalf("%d: %s", withArc.Status, withArc.Stderr)
	}
	values = parseKeyValues(withArc.Stdout)
	if values["memory.current"] != "307200" || values["memory.max"] != "1024000" {
		t.Fatalf("%v", values)
	}
}

// Run the remote words locally rather than over SSH.
func runRemoteProbe(t *testing.T, remote core.CommandSpec) []byte {
	t.Helper()
	command := core.NewCommandSpec("sh", []string{"-c", lastArg(&remote)}).WithPurpose("test host probe")
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("%d: %s", output.Status, output.Stderr)
	}
	return output.Stdout
}

// The host probes sample CPU and memory and measure storage, each by its own
// command, so a `df` that hangs on one path cannot cost the host its CPU and
// memory reading, and the storage paths cannot reach the resource script's
// optional /proc override.
// Hard-won: 540c9202: full-disk hosts stopped workers while recovery retried writes endlessly.
func TestHostCapacityProbeMeasuresStorageBesideCPUAndMemory(t *testing.T) {
	skipUnlessLinux(t)
	directory := t.TempDir()
	ssh := core.SshTarget{Destination: "host", SSHArgs: []string{}}
	usage, err := ParseHostCapacity(runRemoteProbe(t, SSHHostCapacityCommand(&ssh)))
	if err != nil {
		t.Fatal(err)
	}
	if usage.MemoryTotalBytes == 0 {
		t.Fatalf("%+v", usage)
	}
	storage := StorageSamples(runRemoteProbe(t, SSHHostStorageCommand(&ssh, []string{filepath.Join(directory, "missing"), ".cache/mjolnir"})), "host")
	if len(storage) == 0 || storage[0].Filesystems[0].TotalBytes == 0 {
		t.Fatalf("%+v", storage)
	}
	if usage.MemoryPool {
		t.Fatal("a host's RAM read as a pool")
	}

	// A Nitro host appends the driver's pool counters, and the pool replaces
	// host RAM as the total. The probe reads them from a stand-in for the
	// driver's sysfs directory; the engine and `sudo` play no part.
	sysfs := filepath.Join(t.TempDir(), "nitro_enclaves")
	nitro := SSHNitroHostCapacityCommand(&ssh)
	runNitro := func() core.CommandOutput {
		t.Helper()
		script := strings.ReplaceAll(lastArg(&nitro), core.NitroEnclavesSysfs, sysfs)
		probe := core.NewCommandSpec("sh", []string{"-c", script}).WithPurpose("test Nitro host probe")
		output, err := core.ProcessExecutor{}.Execute(&probe)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	// No driver, or a driver without the sandbox memory pool: physical
	// memory alone, so the host's other containers keep their budget.
	physicalOnly := func(what string) {
		t.Helper()
		output := runNitro()
		if output.Status != 0 {
			t.Fatalf("%s: %d: %s", what, output.Status, output.Stderr)
		}
		if usage, err := ParseHostCapacity(output.Stdout); err != nil || usage.MemoryPool || usage.PhysicalMemory != nil || usage.MemoryTotalBytes == 0 {
			t.Fatalf("%s: %+v %v", what, usage, err)
		}
	}
	physicalOnly("a host without the driver")
	mkdirAll(t, sysfs)
	physicalOnly("a driver without the memory pool")
	// A memory pool whose counters cannot be read fails the sample.
	mkdirAll(t, filepath.Join(sysfs, "mem_pool"))
	writeFile(t, filepath.Join(sysfs, "mem_pool", "total"), "51539607552\n")
	if output := runNitro(); output.Status == 0 {
		t.Fatalf("an unreadable pool counter passed: %s", output.Stdout)
	}
	for _, test := range []struct{ total, free, wantPool string }{
		{total: "51539607552", free: "47242543104", wantPool: "4297064448/51539607552"},
		// A driver with no pool reserved is a pool of nothing, not
		// physical memory.
		{total: "0", free: "0", wantPool: "0/0"},
	} {
		writeFile(t, filepath.Join(sysfs, "mem_pool", "total"), test.total+"\n")
		writeFile(t, filepath.Join(sysfs, "mem_pool", "free"), test.free+"\n")
		output := runNitro()
		if output.Status != 0 {
			t.Fatalf("%d: %s", output.Status, output.Stderr)
		}
		usage, err := ParseHostCapacity(output.Stdout)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%d/%d", usage.MemoryUsedBytes, usage.MemoryTotalBytes); !usage.MemoryPool || got != test.wantPool {
			t.Errorf("pool %s/%s read as pool=%t %s", test.total, test.free, usage.MemoryPool, got)
		}
		if usage.PhysicalMemory == nil || usage.PhysicalMemory.TotalBytes == 0 {
			t.Errorf("pool %s/%s lost physical memory: %+v", test.total, test.free, usage.PhysicalMemory)
		}
	}
	// A reading with half the pool, or more free than the pool holds, is
	// malformed rather than physical memory.
	physical := "cpu.percent=10\nmemory.current=1000\nmemory.max=4000\nlogical.cores=8\n"
	for _, pool := range []string{
		"memory.pool.total=4096\n",
		"memory.pool.free=1024\n",
		"memory.pool.total=4096\nmemory.pool.free=8192\n",
		"memory.pool.total=lots\nmemory.pool.free=1024\n",
	} {
		if usage, err := ParseHostCapacity([]byte(physical + pool)); err == nil {
			t.Errorf("%q parsed as %+v", pool, usage)
		}
	}
}

func TestSSHDirectoryCheckQuotesTheSourceAndDistinguishesMissing(t *testing.T) {
	ssh := testSSH()
	present := newFakeExecutor(-1)
	if found, err := core.SSHDirectoryExists(&ssh, "/srv/user's data", present); err != nil || !found {
		t.Fatalf("%v %v", found, err)
	}
	command := present.seen[0]
	if command.Program != "ssh" {
		t.Fatal(command.Program)
	}
	remoteCommand := lastArg(&command)
	if !strings.HasPrefix(UnwrappedRemoteLine(remoteCommand), "'test' '-d' ") {
		t.Fatal(remoteCommand)
	}
	if !strings.Contains(remoteCommand, `'/srv/user'\''s data'`) {
		t.Fatal(remoteCommand)
	}

	missing := newFakeExecutor(0)
	if found, err := core.SSHDirectoryExists(&ssh, "/missing", missing); err != nil || found {
		t.Fatalf("%v %v", found, err)
	}
}

// Launch finding R3-6: a host-key refusal during `mj new --target <ssh>`
// reached the CLI as "500 ... the daemon log records the reason under
// reference ...". The caller gets ssh's own words and what to do, as a
// refusal (a 4xx), and the sentence names no host.
// Hard-won: 1afbc63f: SSH host-key refusal surfaced to callers only as an opaque server error.
func TestAHostKeyRefusalAtTheRemoteDirectoryCheckTellsTheCallerWhatToDo(t *testing.T) {
	refused := func(stderr string) error {
		executor := newPodmanPreflightExecutor(core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte(stderr)})
		ssh := testSSH()
		err := core.ValidateBareProjectDirectory(&ssh, "/srv/project", executor)
		if err == nil {
			t.Fatal("a refused host passed the directory check")
		}
		return err
	}
	err := refused("No ED25519 host key is known for 203.0.113.9 and you have requested strict checking.\r\nHost key verification failed.\r\n")
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatal("a host-key refusal is a reason the caller may see, not a log reference")
	}
	if refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatal(refusal.Kind())
	}
	message := refusal.Message()
	for _, expected := range []string{"Host key verification failed", "known_hosts", "-o StrictHostKeyChecking=accept-new"} {
		if !strings.Contains(message, expected) {
			t.Fatalf("%s lacks %s", message, expected)
		}
	}
	if strings.Contains(message, "203.0.113.9") {
		t.Fatal(message)
	}
	// The daemon log keeps ssh's full text.
	if !strings.Contains(alternateErrorText(err), "203.0.113.9") {
		t.Fatal(alternateErrorText(err))
	}

	changed := refused("@@@@@@@@\r\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\r\nHost key verification failed.\r\n")
	refusal, ok = core.RefusalOf(changed)
	if !ok || !strings.Contains(refusal.Message(), "ssh-keygen -R") {
		t.Fatalf("%v", changed)
	}

	// Any other ssh failure stays internal.
	other := refused("ssh: connect to host example.test port 22: Connection refused\r\n")
	if _, ok := core.RefusalOf(other); ok {
		t.Fatal(other)
	}
}

// Launch finding R6-5: the host-key refusal said the key "is not in
// ~/.ssh/known_hosts" when the machine's extra_args pointed ssh at another
// file with `UserKnownHostsFile` (cli/006). It now names the file the
// options name, and says "the known_hosts file ssh uses" when a config file
// of the machine's own may name one.
// Hard-won: 8e3ea78d: host-key refusal advice named the wrong known_hosts file.
func TestAHostKeyRefusalNamesTheKnownHostsFileSSHWasToldToUse(t *testing.T) {
	const unknown = "No ED25519 host key is known for 203.0.113.9 and you have requested strict checking.\r\nHost key verification failed.\r\n"
	const changed = "@@@@@@@@\r\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\r\nHost key verification failed.\r\n"
	refusal := func(extraArgs []string, stderr string) string {
		target := testSSH()
		target.SSHArgs = append(append([]string{}, extraArgs...), target.SSHArgs...)
		executor := newPodmanPreflightExecutor(core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte(stderr)})
		err := core.ValidateBareProjectDirectory(&target, "/srv/project", executor)
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("a host-key refusal reaches the caller: %v", err)
		}
		return refusal.Message()
	}

	// Nothing in the options names a file, so ssh uses its default.
	if message := refusal(nil, unknown); !strings.Contains(message, "not in ~/.ssh/known_hosts") {
		t.Fatal(message)
	}

	for _, args := range [][]string{
		{"-o", "UserKnownHostsFile=/lab/r6-known_hosts", "-o", "StrictHostKeyChecking=yes"},
		{"-oUserKnownHostsFile=/lab/r6-known_hosts"},
		{"-o", "userknownhostsfile /lab/r6-known_hosts"},
	} {
		message := refusal(args, unknown)
		if !strings.Contains(message, "not in /lab/r6-known_hosts") {
			t.Fatalf("%q: %s", args, message)
		}
		if strings.Contains(message, "~/.ssh/known_hosts") {
			t.Fatalf("%q: %s", args, message)
		}
		message = refusal(args, changed)
		if !strings.Contains(message, "saved in /lab/r6-known_hosts") {
			t.Fatalf("%q: %s", args, message)
		}
		if !strings.Contains(message, "`ssh-keygen -f /lab/r6-known_hosts -R`") {
			t.Fatalf("%q: %s", args, message)
		}
	}

	// Several files: ssh reads them all and adds keys to the first.
	several := []string{"-o", "UserKnownHostsFile=/lab/a /lab/b"}
	if message := refusal(several, unknown); !strings.Contains(message, "not in /lab/a or /lab/b") {
		t.Fatal(message)
	}
	if message := refusal(several, changed); !strings.Contains(message, "`ssh-keygen -f /lab/a -R`") {
		t.Fatal(message)
	}

	// A config file of the machine's own may name any file.
	message := refusal([]string{"-F", "/lab/ssh_config"}, unknown)
	if !strings.Contains(message, "not in the known_hosts file ssh uses") {
		t.Fatal(message)
	}
	if strings.Contains(message, "~/.ssh/known_hosts") {
		t.Fatal(message)
	}
}

// Provisioning has to know exactly when its target came into existence,
// because every step after that owes the target's teardown on failure.
func TestEveryProvisioningPlanNamesTheCommandThatCreatesItsTarget(t *testing.T) {
	container := containerTemplate("ubuntu:24.04", core.ImagePullPolicyAuto, nil, core.TargetsPodmanWorkspaceStorage{})
	ssh := testSSH()
	creating := []struct {
		template *core.TargetsTargetTemplate
		purpose  string
	}{
		{containerTarget(core.TargetsTargetTemplateLocalPodman, container), "start session container"},
		{containerTarget(core.TargetsTargetTemplateLocalDocker, container), "start session container"},
		{containerTarget(core.TargetsTargetTemplateAppleContainer, container), "start session container"},
		{sshContainerTarget(core.TargetsTargetTemplateSshPodman, container), "start remote Podman container"},
		{&core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshBare, SSH: &ssh, WorkspacePrefix: "/srv/hel"}, "create SSH session workspace"},
	}
	for _, entry := range creating {
		plan := mustProvisionPlan(t, entry.template, nil, nil)
		if plan.Description != "provision Mjolnir session "+testSession {
			t.Fatal(plan.Description)
		}
		creation, remainder, ok := plan.SplitAtTargetCreation()
		if !ok {
			t.Fatalf("%s: no target creation", entry.purpose)
		}

		if creation.Commands[len(creation.Commands)-1].Purpose != entry.purpose {
			t.Fatal(creation.Commands[len(creation.Commands)-1].Purpose)
		}
		creators := 0
		for _, command := range creation.Commands {
			if command.CreatesTarget {
				creators++
			}
		}
		if creators != 1 {
			t.Fatalf("%d commands create the target", creators)
		}
		if slices.ContainsFunc(remainder.Commands, func(command core.CommandSpec) bool { return command.CreatesTarget }) {
			t.Fatal("a command after the creation creates the target")
		}
		if len(creation.Commands)+len(remainder.Commands) != len(plan.Commands) {
			t.Fatal("the split lost commands")
		}
		// Cloning a bundle happens against a target that already exists.
		if !slices.ContainsFunc(remainder.Commands, func(command core.CommandSpec) bool { return strings.HasPrefix(command.Purpose, "clone ") }) {
			t.Fatal("cloning happens before the target exists")
		}
	}

	// An existing project directory is never created, so nothing about it
	// can leak.
	bare, err := ProvisionBareProjectPlan(&core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalBare}, testSession, core.LocalPathFixture("/srv/project"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := bare.SplitAtTargetCreation(); ok {
		t.Fatal("a bare project plan creates its target")
	}
}

func awsLocator() *core.TargetsTargetLocator {
	ssh := testSSH()
	return &core.TargetsTargetLocator{
		Kind:       core.TargetsTargetLocatorAwsEc2,
		Profile:    "work",
		Region:     "us-east-2",
		InstanceID: "i-0123456789abcdef0",
		SSH:        &ssh,
		Workspace:  ".local/share/hel/workspaces/" + testSession,
	}
}

func TestLegacyEc2CloseUsesRecordedID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		if r.Form.Get("Action") != "TerminateInstances" || r.Form.Get("InstanceId.1") != "i-0123456789abcdef0" {
			t.Errorf("unexpected EC2 request: %v", r.Form)
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprint(w, `<TerminateInstancesResponse/>`)
	}))
	defer server.Close()
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("[profile work]\nregion = us-east-2\naws_access_key_id = test\naws_secret_access_key = test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	close, err := ClosePlan(awsLocator(), testSession)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := close.Execute(newFakeExecutor(-1), nil); err != nil {
		t.Fatal(err)
	}
}

func TestEC2CleanupHonorsExecutorCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		close(started)
		<-release
	}))
	defer server.Close()
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("[profile work]\nregion = us-east-2\naws_access_key_id = test\naws_secret_access_key = test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	plan, err := ClosePlan(awsLocator(), testSession)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executor := core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx)
	result := make(chan error, 1)
	go func() { _, err := plan.Execute(executor, nil); result <- err }()
	<-started
	cancel()
	err = <-result
	close(release)
	if err := err; !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("expected executor cancellation, got %v", err)
	}
}

func TestEC2CleanupHonorsPerOperationDeadline(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		close(started)
		<-release
	}))
	defer server.Close()
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("[profile work]\nregion = us-east-2\naws_access_key_id = test\naws_secret_access_key = test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	plan, err := ClosePlan(awsLocator(), testSession)
	if err != nil {
		t.Fatal(err)
	}
	executor := core.NewCleanupTimeout(core.NewCancellableProcessExecutor(&atomic.Bool{}), 200*time.Millisecond)
	result := make(chan error, 1)
	go func() { _, err := plan.Execute(executor, nil); result <- err }()
	<-started
	err = <-result
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cleanup deadline, got %v", err)
	}
}

func TestAWSCloneReceivesGithubTokenOnStdinOnly(t *testing.T) {
	locator := awsLocator()
	token := "ghs_secret-token"
	repositories := testBundle()
	repositories.Repositories[0].URL = stringPointer("https://github.com/example/app.git")
	plan, err := ProvisionOnLocatorPlan(locator, testSession, &repositories, core.FixedGithubToken(&token))
	if err != nil {
		t.Fatal(err)
	}
	var clones []core.CommandSpec
	for _, command := range plan.Commands {
		if strings.HasPrefix(command.Purpose, "clone ") {
			clones = append(clones, command)
		}
	}
	if len(clones) == 0 {
		t.Fatal("no clone commands")
	}
	for _, command := range clones {
		remote := lastArg(&command)
		if !strings.HasPrefix(UnwrappedRemoteLine(remote), "'env' 'LC_ALL=C' 'sh' '-c' 'IFS= read -r GH_TOKEN") {
			t.Fatal(remote)
		}
		if !strings.Contains(remote, "'credential.https://github.com.helper=' '-c' 'credential.https://github.com.helper=!f()") {
			t.Fatal(remote)
		}
		if !strings.Contains(remote, "'git' '-c'") || !strings.Contains(remote, "'clone'") {
			t.Fatal(remote)
		}
		if strings.Contains(fmt.Sprintf("%+v", command), token) {
			t.Fatal("the rendered command leaks the token")
		}
	}

	bundle := testBundle()
	plan, err = ProvisionOnLocatorPlan(locator, testSession, &bundle, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range plan.Commands {
		if strings.HasPrefix(command.Purpose, "clone ") && !strings.HasPrefix(UnwrappedRemoteLine(lastArg(&command)), "'env' 'LC_ALL=C' 'git' 'clone'") {
			t.Fatal(lastArg(&command))
		}
	}
}

// Hard-won: 6dbb3ac44: withholding worker credentials also removed private-checkout authentication.
func TestCheckoutAuthenticationUsesRealGitWithoutPersistingTheToken(t *testing.T) {
	directory := t.TempDir()
	config := filepath.Join(directory, ".gitconfig")
	original := "[credential \"https://github.com\"]\nhelper = \"!f() { echo username=old; echo password=old; }; f\"\n"
	writeFile(t, config, original)
	token := "checkout-only-secret"
	args, input := cloneWithGithubToken([]string{"git", "credential", "fill"}, token)
	input = append(input, []byte("protocol=https\nhost=github.com\n\n")...)
	command := core.NewCommandSpec(args[0], args[1:]).WithSensitiveStdin(input)
	command.ClearEnv = true
	command.Env["PATH"] = os.Getenv("PATH")
	command.Env["HOME"] = directory
	command.Env["GIT_CONFIG_GLOBAL"] = config
	command.Env["GIT_CONFIG_NOSYSTEM"] = "1"
	command.Env["GIT_TERMINAL_PROMPT"] = "0"
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("%d: %s", output.Status, output.Stderr)
	}
	if !strings.Contains(string(output.Stdout), "password="+token) {
		t.Fatalf("%s", output.Stdout)
	}
	if readFile(t, config) != original {
		t.Fatal("the token was persisted in the Git configuration")
	}
	if strings.Contains(fmt.Sprintf("%+v", command), token) {
		t.Fatal("the rendered command leaks the token")
	}

	bundle := testBundle()
	bundle.Repositories[0].URL = stringPointer("https://github.com/example/app.git")
	bundle.Repositories[1].URL = stringPointer("https://example.invalid/non-github.git")
	commands, err := CloneCommands(&bundle, "/workspace", core.FixedGithubToken(&token), func(args []string) core.CommandSpec {
		return core.NewCommandSpec(args[0], args[1:])
	})
	if err != nil {
		t.Fatal(err)
	}
	if input, ok := findPurpose(t, commands, "clone app").SensitiveStdin(); !ok || string(input) != "checkout-only-secret\n" {
		t.Fatalf("%q %v", input, ok)
	}
	if _, ok := findPurpose(t, commands, "clone libs/lib").SensitiveStdin(); ok {
		t.Fatal("a non-GitHub clone received the token")
	}
}

func cutoffBundle(reference *string) core.ProjectBundleSpec {
	bundle := testBundle()
	bundle.Repositories = bundle.Repositories[:1]
	bundle.Repositories[0].Reference = reference
	base := strings.Repeat("b", 40)
	bundle.Repositories[0].HistoryCutoff = &core.HistoryCutoff{Head: strings.Repeat("a", 40), Base: &base}
	return bundle
}

func TestAHistoryCutoffInitializesAndFetchesByObjectIDInsteadOfCloning(t *testing.T) {
	wrap := func(args []string) core.CommandSpec { return core.NewCommandSpec(args[0], args[1:]) }
	bundle := cutoffBundle(nil)
	commands, err := CloneCommands(&bundle, "/workspace", nil, wrap)
	if err != nil {
		t.Fatal(err)
	}
	argv := make([]string, 0, len(commands))
	for _, command := range commands {
		argv = append(argv, strings.Join(append([]string{command.Program}, command.Args...), " "))
	}
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	want := []string{
		"mkdir -p /workspace",
		"git init --quiet -- /workspace/app",
		fmt.Sprintf("git -C /workspace/app fetch --quiet --no-tags -- git@github.com:example/app.git %s %s:refs/mj/base", head, base),
		fmt.Sprintf("git -C /workspace/app checkout --quiet --detach %s", head),
	}
	if !slices.Equal(argv, want) {
		t.Fatalf("%q", argv)
	}
	// The steps depend on each other, so none of them joins a parallel batch.
	for _, command := range commands {
		if command.ParallelGroup != nil {
			t.Fatalf("%s joins a parallel batch", command.Purpose)
		}
	}
	for _, command := range commands[1:] {
		if !sameStage(command.Stage, stageOf(core.ProvisionStageCloning)) {
			t.Fatalf("%s: %v", command.Purpose, command.Stage)
		}
	}

	bundle = cutoffBundle(stringPointer("/run/hel/git-cache/key.git"))
	commands, err = CloneCommands(&bundle, "/workspace", nil, wrap)
	if err != nil {
		t.Fatal(err)
	}
	argv = make([]string, 0, len(commands))
	for _, command := range commands {
		argv = append(argv, strings.Join(append([]string{command.Program}, command.Args...), " "))
	}
	want = []string{
		"mkdir -p /workspace",
		"git -c safe.directory=/run/hel/git-cache/key.git clone --quiet --no-tags --no-checkout --shared -- /run/hel/git-cache/key.git /workspace/app",
		"git -C /workspace/app remote remove origin",
		fmt.Sprintf("git -C /workspace/app update-ref refs/mj/base %s", base),
		fmt.Sprintf("git -C /workspace/app checkout --quiet --detach %s", head),
	}
	if !slices.Equal(argv, want) {
		t.Fatalf("%q", argv)
	}
}

func TestAWSCutoffFetchReceivesGithubTokenOnStdinOnly(t *testing.T) {
	token := "ghs_secret-token"
	repositories := cutoffBundle(nil)
	repositories.Repositories[0].URL = stringPointer("https://github.com/example/app.git")
	plan, err := ProvisionOnLocatorPlan(awsLocator(), testSession, &repositories, core.FixedGithubToken(&token))
	if err != nil {
		t.Fatal(err)
	}
	var withToken []core.CommandSpec
	for _, command := range plan.Commands {
		if strings.Contains(lastArg(&command), "GH_TOKEN") {
			withToken = append(withToken, command)
		}
	}
	if len(withToken) != 1 {
		t.Fatalf("%+v", plan.Commands)
	}
	if !strings.HasPrefix(withToken[0].Purpose, "fetch app history") {
		t.Fatal(withToken[0].Purpose)
	}
	if strings.Contains(fmt.Sprintf("%+v", plan.Commands), token) {
		t.Fatal("the rendered plan leaks the token")
	}
	repositories.Repositories[0].Reference = stringPointer("/run/hel/git-cache/key.git")
	cached, err := ProvisionOnLocatorPlan(awsLocator(), testSession, &repositories, core.FixedGithubToken(&token))
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range cached.Commands {
		if strings.Contains(lastArg(&command), "GH_TOKEN") {
			t.Fatalf("%+v", cached.Commands)
		}
	}
}

func TestWorkspacePrefixNamesADirectoryBelowHomeOrAnAbsoluteOne(t *testing.T) {
	// Remote commands are single-quoted, so a literal "~" would name a real
	// directory instead of the login home, and what follows "~/" must not
	// become an absolute path.
	for _, test := range []struct {
		os         core.SshHostOs
		workspaces map[string]string
		refused    []string
	}{
		{core.SshHostOsPosix, map[string]string{
			core.DefaultWorkspacePrefix: core.DefaultWorkspacePrefix + "/",
			"~/hel":                     "hel/",
			"./hel/":                    "hel/",
			"~//srv":                    "srv/",
			"~/./srv":                   "srv/",
			`~/C:\data`:                 `C:\data/`,
			`~\data`:                    `./~\data/`,
			"/srv//":                    "/srv/",
			"-w":                        "./-w/",
			"./-w":                      "./-w/",
			"~/-w":                      "./-w/",
			"./~/x":                     "./~/x/",
			"~/~/x":                     "./~/x/",
			"~bob/x":                    "./~bob/x/",
		}, []string{"", "~", "~/", "~//", "~/.", ".", "./", "/", "//", "/.", "~/../srv", "/srv/..", "a\x00b"}},
		{core.SshHostOsWindows, map[string]string{
			core.DefaultWorkspacePrefix: `.local\share\mjolnir\workspaces\`,
			"~//srv":                    `srv\`,
			`~/\data`:                   `data\`,
			`~\data`:                    `data\`,
			`~\.\\data\x`:               `data\x\`,
			`C:\data\`:                  `C:\data\`,
			"C:/data":                   `C:\data\`,
			"C:/data//":                 `C:\data\`,
			`.\-w`:                      `.\-w\`,
			`~\-w`:                      `.\-w\`,
			"-w":                        `.\-w\`,
			`.\~\x`:                     `.\~\x\`,
		}, []string{"~", `~\`, "~//", `~\.`, `~/C:\data`, "~/C:/data", "C:data", "C:", `C:\`, "C:/", `C:\.`, `\srv`, "/srv", `\\host\share\x`, `a\..\b`, `~\..\srv`}},
	} {
		ssh := testSSH()
		ssh.Os = test.os
		workspaceFor := func(prefix string) (string, error) {
			return core.WorkspaceFor(&core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshBare, SSH: &ssh, WorkspacePrefix: prefix}, testSession)
		}
		for prefix, want := range test.workspaces {
			workspace, err := workspaceFor(prefix)
			if err != nil || workspace != want+testSession {
				t.Errorf("%q on %q: %q %v", prefix, test.os, workspace, err)
				continue
			}
			// Cleanup must accept every workspace a prefix can give.
			if err := core.VerifySessionWorkspaceFor(test.os, workspace, testSession); err != nil {
				t.Errorf("%q on %q: %v", workspace, test.os, err)
			}
		}
		for _, prefix := range test.refused {
			if workspace, err := workspaceFor(prefix); err == nil {
				t.Errorf("%q on %q must be refused, not %q", prefix, test.os, workspace)
			}
		}
	}
	// Sessions recorded where an older reading of the prefix put them can
	// still be reached and removed.
	for os, workspace := range map[core.SshHostOs]string{
		core.SshHostOsPosix:   "/srv/" + testSession,
		core.SshHostOsWindows: `C:data\` + testSession,
	} {
		ssh := testSSH()
		ssh.Os = os
		if err := core.VerifyLocator(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: workspace}, testSession); err != nil {
			t.Errorf("%q: %v", workspace, err)
		}
	}
}

// The probe quotes its paths, so a "~" would never be expanded and the wrong
// filesystem could be measured. A prefix no session can use, which an older
// configuration may hold, must not cost the host its probe.
func TestHostCapacityProbeReadsTheWorkspacePrefixBelowHome(t *testing.T) {
	for prefix, want := range map[string]string{"~//srv": "srv", "/srv": "/srv", "~/.": ""} {
		config := core.DefaultConfig()
		config.Targets = map[string]core.TargetTemplate{"box": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "box.test"}, WorkspacePrefix: prefix}}
		var state core.StateState
		hosts := DeploymentCapacityTargets(&config, &state, func() ([]string, error) { return nil, nil })
		if len(hosts) != 1 || len(hosts[0].Probes) != 1 || len(hosts[0].StorageProbes) != 1 {
			t.Fatalf("%q: %+v", prefix, hosts)
		}
		paths := hosts[0].StableIdentity.Connections[0].Paths
		if !slices.Contains(paths, core.RemoteWorkersDirectory) || slices.Contains(paths, prefix) != (prefix == want) || want != "" && !slices.Contains(paths, want) {
			t.Errorf("%q: %q", prefix, paths)
		}
	}
}

func TestShellArgumentsAreSingleQuotedAtSSHBoundary(t *testing.T) {
	hostile := "repo'; touch /tmp/pwned; echo '"
	ssh := testSSH()
	command := core.SSHCommand(core.SshTrafficClassControl, &ssh, []string{"git", "clone", "--", hostile})
	if got := UnwrappedRemoteLine(lastArg(&command)); got != `'git' 'clone' '--' 'repo'\''; touch /tmp/pwned; echo '\'''` {
		t.Fatal(got)
	}
}

func TestBareProjectPlanLeavesProjectValidationToDialogAndLaunch(t *testing.T) {
	local, err := ProvisionBareProjectPlan(&core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalBare}, testSession, core.LocalPathFixture("/home/me/project"))
	if err != nil {
		t.Fatal(err)
	}
	if local.Description != "provision Mjolnir session "+testSession {
		t.Fatal(local.Description)
	}
	if len(local.Commands) != 0 {
		t.Fatalf("%v", local.Commands)
	}

	ssh := testSSH()
	template := &core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshBare, SSH: &ssh, WorkspacePrefix: ".local/share/hel/workspaces"}
	provision, err := ProvisionBareProjectPlan(template, testSession, "/srv/project")
	if err != nil {
		t.Fatal(err)
	}
	if len(provision.Commands) != 0 {
		t.Fatalf("%v", provision.Commands)
	}

	close, err := ClosePlan(sshBareLocator(".local/share/hel/workspaces/"+testSession), testSession)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(lastArg(&close.Scripts()[0]), "/srv/project") {
		t.Fatal(lastArg(&close.Scripts()[0]))
	}
}

func TestAppleParkedContainerRequiresOwnership(t *testing.T) {
	id := mustResourceName(t, testSession)
	owner := testSession
	parked, err := ParkedContainerOf(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: id, BorrowedFrom: &owner}, borrowedChild)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		labels any
		owned  bool
	}{
		{"owned", map[string]string{core.ManagedLabel: "true", core.SessionLabel: testSession}, true},
		{"another session", map[string]string{core.ManagedLabel: "true", core.SessionLabel: borrowedChild}, false},
		{"unmanaged", map[string]string{core.ManagedLabel: "false", core.SessionLabel: testSession}, false},
		{"missing labels", nil, false},
		{"unreadable session", map[string]any{core.ManagedLabel: "true", core.SessionLabel: 42}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]any{"id": id}
			if tc.labels != nil {
				config["labels"] = tc.labels
			}
			started := false
			executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				switch cmd.Args[0] {
				case "start":
					started = true
					return core.CommandOutput{}, nil
				case "list":
					if slices.Contains(cmd.Args, "--quiet") {
						if started || slices.Contains(cmd.Args, "--all") {
							return podmanOutput(id + "\n"), nil
						}
						return podmanOutput(""), nil
					}
					status := "stopped"
					if started {
						status = "running"
					}
					data, err := json.Marshal([]any{map[string]any{"configuration": config, "status": status}})
					return core.CommandOutput{Stdout: data}, err
				default:
					t.Fatalf("unexpected command %v", cmd)
					return core.CommandOutput{}, nil
				}
			}}
			state, err := parked.StateWithoutExec(executor)
			if (err == nil) != tc.owned || (tc.owned && state != ContainerStateStopped) {
				t.Errorf("StateWithoutExec = (%v, %v), owned = %v", state, err, tc.owned)
			}
			if err := parked.Start(executor); (err == nil) != tc.owned || started != tc.owned {
				t.Errorf("Start = %v, issued start = %v, owned = %v", err, started, tc.owned)
			}
		})
	}
}
