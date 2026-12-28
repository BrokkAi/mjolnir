// Tests of mj-controller/src/controller/resume/tests.rs that call only the
// environment code of this unit (classify_resume_environment,
// resume_checkout_available and target_availability).

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// appleEngine is the test's `AppleEngine`: a retained Apple container that
// Resume must start before it probes the worker inside.
type appleEngine struct {
	ctlTestExecutor
	owner     string
	container string
	remote    bool
	mu        sync.Mutex
	running   bool
	failStart bool
	commands  []string
}

func newAppleEngine(owner, container string, remote bool, running bool, failStart bool) *appleEngine {
	engine := &appleEngine{owner: owner, container: container, remote: remote, running: running, failStart: failStart}
	engine.execute = engine.run
	return engine
}

func (e *appleEngine) run(command *core.CommandSpec) (core.CommandOutput, error) {
	if (command.Program == "ssh") != e.remote {
		panic(fmt.Sprintf("assertion failed: %q ran with remote=%v", command.Program, e.remote))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commands = append(e.commands, command.Purpose)
	var status int
	var stdout string
	switch command.Purpose {
	case "check retained Apple container":
		state := "stopped"
		if e.running {
			state = "running"
		}
		stdout = fmt.Sprintf(`[{"id":%q,"configuration":{"id":%q,"labels":{"dev.mj.managed":"true","dev.mj.session":%q}},"status":{"state":%q}}]`, e.container, e.container, e.owner, state)
	case "start retained Apple container":
		if e.failStart {
			status = 1
		} else {
			e.running = true
		}
	case "probe retained environment directory":
		status, stdout = 0, "present\n"
	case "probe Mjolnir worker root":
		if e.running {
			status, stdout = 0, "recoverable\n"
		} else {
			status = 1
		}
	case "probe Mjolnir worker daemon liveness":
		if !e.running {
			panic("worker probe ran inside a stopped container")
		}
		status, stdout = 0, "dead\n"
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected operation %s", command.Purpose)
	}
	return core.CommandOutput{Status: status, Stdout: []byte(stdout), Stderr: []byte{}}, nil
}

func (e *appleEngine) takeCommands() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	commands := e.commands
	e.commands = nil
	return commands
}

func (e *appleEngine) isRunning() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running
}

func (e *appleEngine) setRunning(running bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.running = running
}

func (e *appleEngine) ran(purposeContains string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.ContainsFunc(e.commands, func(name string) bool { return strings.Contains(name, purposeContains) })
}

// Hard-won: c77d71fc3 review: an intact stopped Apple container was never started by Resume.
func TestResumeStartsRetainedAppleContainersBeforeProbingTheirWorker(t *testing.T) {
	if !isolatedResumeChild(t, "MJ_RESUME_APPLE_START_TEST", "controller::resume::tests") {
		return
	}
	id := "0123456789abcdef0123456789abcdef"
	for _, remote := range []bool{false, true} {
		for _, mode := range []struct{ running, failStart bool }{{false, false}, {true, false}, {false, true}} {
			running, failStart := mode.running, mode.failStart
			config := ResumeCompatibilityConfig()
			config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(os.Getenv("MJ_DATA_DIR"), "codex"))
			container := config.Targets["podman"].(core.TargetTemplateLocalPodman).ContainerTemplate
			if remote {
				config.Targets["apple"] = core.TargetTemplateSshAppleContainer{
					ContainerTemplate: container,
					SSH:               core.SshConnection{Host: "apple.invalid"},
				}
			} else {
				config.Targets["apple"] = core.TargetTemplateAppleContainer{ContainerTemplate: container}
			}
			containerID, err := core.ResourceName(id)
			requireNoError(t, err)
			session := store.CheckpointTestSession(id)
			session.State = core.SessionStateError
			session.TargetTemplateID = "apple"
			if remote {
				session.Target = core.TargetLocatorSshAppleContainer{Host: "apple.invalid", ContainerID: containerID}
			} else {
				session.Target = core.TargetLocatorAppleContainer{ContainerID: containerID}
			}
			controller := &Controller{Config: config}
			controller.State.EnvironmentOwners.Insert(id, id)
			controller.State.Sessions.Insert(id, session)
			engine := newAppleEngine(id, containerID, remote, running, failStart)
			ctx := context.Background()

			if running {
				missing := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
					if cmd.Purpose == "probe retained environment directory" {
						return core.CommandOutput{Stdout: []byte("absent")}, nil
					}
					return engine.Execute(cmd)
				}}
				got := controller.observeResume(ctx, &session, "apple", missing, false)
				if got != observationMissingCheckout {
					t.Fatalf("running container with missing checkout: %v", got)
				}
				if engine.ran("liveness") {
					t.Fatalf("an observation asked the worker's liveness")
				}
			}
			checkout, err := resumeCheckoutAvailable(ctx, controller, id, engine)
			if running {
				requireNoError(t, err)
				if !checkout {
					t.Fatalf("remote=%v running=%v failStart=%v: the checkout was not found", remote, running, failStart)
				}
			} else if err == nil || err.Error() != "cannot inspect pending checkout recovery" {
				t.Fatalf("remote=%v running=%v failStart=%v: %v", remote, running, failStart, err)
			}
			commands := engine.takeCommands()
			if commands[0] != "check retained Apple container" {
				t.Fatalf("%v", commands)
			}
			if slices.Contains(commands, "start retained Apple container") {
				t.Fatalf("a read-only probe started the container: %v", commands)
			}
			if engine.isRunning() != running {
				t.Fatalf("a read-only probe changed the container's state")
			}

			restart, err := TargetAvailability(controller, id, engine)
			if failStart {
				if err == nil {
					t.Fatalf("a failed start was reachable")
				}
			} else {
				requireNoError(t, err)
				if restart != targets.TargetAvailabilityReachable {
					t.Fatalf("%v", restart)
				}
			}
			commands = engine.takeCommands()
			if commands[0] != "check retained Apple container" {
				t.Fatalf("%v", commands)
			}
			if slices.Contains(commands, "start retained Apple container") != !running {
				t.Fatalf("remote=%v running=%v failStart=%v: %v", remote, running, failStart, commands)
			}
			if engine.isRunning() != !failStart {
				t.Fatalf("remote=%v running=%v failStart=%v: the container is running=%v", remote, running, failStart, engine.isRunning())
			}

			// Exercise Resume independently from the Restart probe.
			engine.setRunning(running)
			condition := classifyResumeEnvironment(ctx, controller, id, engine)
			if failStart {
				if _, unknown := condition.(resumeEnvironmentUnknown); !unknown {
					t.Fatalf("%#v", condition)
				}
				if engine.ran("worker daemon liveness") {
					t.Fatal("the worker was probed inside a container that did not start")
				}
			} else if _, missing := condition.(resumeEnvironmentWorkerMissing); !missing {
				t.Fatalf("remote=%v running=%v: %#v", remote, running, condition)
			}
			if engine.ran("start retained Apple container") != !running {
				t.Fatalf("remote=%v running=%v failStart=%v", remote, running, failStart)
			}
		}
	}
}

// isolatedResumeChild runs the calling test alone in a child with its own
// store and reports whether this is that child.
func isolatedResumeChild(t *testing.T, marker string, module string) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(module, t.Name())).
		Env(marker, "1").
		IsolatedStore(t.TempDir()))
	return false
}

// hostShell executes the actual listing and liveness scripts. The SSH host
// shell is run locally so both its quoting and its home-relative root are
// exercised.
type hostShell struct {
	ctlTestExecutor
	home string
}

func newHostShell(home string) *hostShell {
	shell := &hostShell{home: home}
	shell.execute = shell.run
	return shell
}

func (h *hostShell) run(command *core.CommandSpec) (core.CommandOutput, error) {
	switch command.Purpose {
	case "probe retained target before Restart",
		"probe Mjolnir worker root",
		"probe Mjolnir worker daemon liveness",
		"probe retained environment directory":
	default:
		panic(fmt.Sprintf("unexpected operation %q", command.Purpose))
	}
	var local core.CommandSpec
	if command.Program == "ssh" {
		local = core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
	} else {
		local = *command
	}
	home := h.home
	local.Cwd = &home
	return core.ProcessExecutor{}.Execute(&local)
}

func TestResumePendingCheckoutRecoveryPrecedesDirectoryProbe(t *testing.T) {
	if !isolatedResumeChild(t, "MJ_RESUME_PENDING_CHECKOUT_TEST", "controller::resume::tests") {
		return
	}
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.State = core.SessionStateError
	session.TargetTemplateID = "ssh-bare"
	session.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "/workspace/" + session.ID}
	c := preflightController(ResumeCompatibilityConfig(), session)
	for _, tc := range []struct {
		recovery string
		want     resumeObservation
	}{
		{"checkout-partial", observationMissingCheckout},
		{"nothing", observationUnknown},
	} {
		t.Run(tc.recovery, func(t *testing.T) {
			probed := false
			executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				switch cmd.Purpose {
				case "probe Mjolnir worker root":
					return core.CommandOutput{Stdout: []byte(tc.recovery)}, nil
				case "probe retained environment directory":
					probed = true
					return core.CommandOutput{}, os.ErrPermission
				case "probe Mjolnir worker daemon liveness":
					return core.CommandOutput{Stdout: []byte("dead")}, nil
				default:
					t.Fatalf("unexpected probe %q", cmd.Purpose)
					return core.CommandOutput{}, nil
				}
			}}
			got := c.observeResume(t.Context(), &session, session.TargetTemplateID, executor, false)
			if got != tc.want || probed != (tc.recovery == "nothing") {
				t.Fatalf("observation = %v, want %v, directory probed = %v", got, tc.want, probed)
			}
		})
	}
}

// Hard-won: 4c7ea3e31 review: a reachable bare host hid a deleted worker root from archive recovery.
func TestResumeDistinguishesAbsentBareRootsFromEmptyOrUnknownRoots(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedResumeChild(t, "MJ_RESUME_BARE_ROOT_TEST", "controller::resume::tests") {
		return
	}
	id := "0123456789abcdef0123456789abcdef"
	for _, remote := range []bool{false, true} {
		home := t.TempDir()
		var relative string
		if remote {
			relative = filepath.Join(".local/share/hel/workers", id)
		} else {
			relative = filepath.Join("worker's retained roots", id)
		}
		root := filepath.Join(home, relative)
		requireNoError(t, os.MkdirAll(root, 0o777))
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateError
		session.NativeSessionID = nil
		checkout := filepath.Join(home, "current-checkout")
		requireNoError(t, os.MkdirAll(checkout, 0o777))
		session.ProjectDirectory = &checkout
		if remote {
			session.TargetTemplateID = "ssh-bare"
			session.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: filepath.Join(home, "workspace", id)}
		} else {
			session.TargetTemplateID = "local-bare"
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
		}
		config := ResumeCompatibilityConfig()
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(home, "profile-config"))
		controller := &Controller{Config: config}
		controller.State.EnvironmentOwners.Insert(id, id)
		controller.State.Sessions.Insert(id, session)
		executor := newHostShell(home)
		ctx := context.Background()
		classified := func() resumeEnvironment {
			return classifyResumeEnvironment(ctx, controller, id, executor)
		}
		switch condition := classified().(type) {
		case resumeEnvironmentWorkerMissing:
		case resumeEnvironmentUnknown:
			t.Fatalf("remote=%v: %v", remote, condition.value)
		default:
			t.Fatalf("remote=%v: empty root was not classified for repair", remote)
		}
		backend, workerRoot, err := controller.workerPlacement(ctx, id)
		requireNoError(t, err)
		if recovery := workerstaging.WorkerRecoveryOf(executor, &backend, id, workerRoot); recovery != workerstaging.WorkerRecoveryNothingToRecover {
			t.Fatalf("remote=%v: %v", remote, recovery)
		}
		retained := "retained-native"
		controller.State.Sessions.IndexMut(id).NativeSessionID = &retained
		// Hard-won: 98a60381e: an old bootstrap seed cannot establish current relay state.
		staleSeed := filepath.Join(root, core.RestoredRelaySeedFile)
		requireNoError(t, os.WriteFile(staleSeed, []byte("old bootstrap input"), 0o666))
		if recovery := workerstaging.WorkerRecoveryOf(executor, &backend, id, workerRoot); recovery != workerstaging.WorkerRecoveryNothingToRecover {
			t.Fatalf("remote=%v: %v", remote, recovery)
		}
		requireNoError(t, os.Remove(staleSeed))
		requireNoError(t, os.Remove(root))
		if _, ok := classified().(resumeEnvironmentParentDataMissing); !ok {
			t.Fatalf("remote=%v: a removed root with a native session was not parent data missing", remote)
		}
		// Missing ancestors prove runtime absence, never checkout loss.
		requireNoError(t, os.RemoveAll(filepath.Dir(root)))
		if _, ok := classified().(resumeEnvironmentParentDataMissing); !ok {
			t.Fatalf("remote=%v: missing ancestors were not parent data missing", remote)
		}
		requireNoError(t, os.RemoveAll(checkout))
		if _, ok := classified().(resumeEnvironmentAbsent); !ok {
			t.Fatalf("remote=%v: a missing checkout and root were not absent", remote)
		}
		requireNoError(t, os.MkdirAll(filepath.Dir(root), 0o777))
		// The other caller keeps its existing no-relay recovery semantics.
		if recovery := workerstaging.WorkerRecoveryOf(executor, &backend, id, workerRoot); recovery != workerstaging.WorkerRecoveryNothingToRecover {
			t.Fatalf("remote=%v: %v", remote, recovery)
		}
		// A present non-directory is evidence of an unusable lookup, not loss.
		requireNoError(t, os.WriteFile(root, []byte("keep this unexpected file"), 0o666))
		if _, ok := classified().(resumeEnvironmentUnknown); !ok {
			t.Fatalf("remote=%v: a file at the root was not unknown", remote)
		}
		kept, err := os.ReadFile(root)
		requireNoError(t, err)
		if string(kept) != "keep this unexpected file" {
			t.Fatalf("remote=%v: %q", remote, kept)
		}
	}
}

// Hard-won: #2416: an inconclusive checkout probe must never select a history-only Suspend.
func TestSuspendMissingCheckoutProbe(t *testing.T) {
	if !isolatedResumeChild(t, "MJ_SUSPEND_CHECKOUT_PROBE", "controller::resume::tests") {
		return
	}
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.TargetTemplateID = "ssh-bare"
	session.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "/workspace"}
	path := "/work/tree"
	session.ProjectDirectory = &path
	controller := Controller{Config: ResumeCompatibilityConfig()}
	controller.State.Sessions.Insert(session.ID, session)
	controller.State.EnvironmentOwners.Insert(session.ID, session.ID)
	for _, test := range []struct {
		name   string
		output core.CommandOutput
		err    error
	}{
		{"ssh failure", core.CommandOutput{Status: 255, Stdout: []byte("absent")}, nil},
		{"ESTALE", core.CommandOutput{}, fmt.Errorf("stat %s: ESTALE", path)},
		{"malformed", core.CommandOutput{Stdout: []byte("unknown")}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			executed := false
			executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if cmd.Purpose != "probe retained environment directory" {
					t.Fatalf("unexpected command %s", cmd.Purpose)
				}
				executed = true
				return test.output, test.err
			}}
			if policy, err := controller.explicitSuspendExportPolicyWithExecutor(session.ID, executor); err != nil || policy != checkpointExportPolicyOriginDeltaRaw || !executed {
				t.Fatalf("probe %v, policy %d, error %v", executed, policy, err)
			}
		})
	}
	t.Run("Windows", func(t *testing.T) {
		digest := strings.Repeat("a", 64)
		workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: digest}}}})
		backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
		executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Purpose == "detect target platform" {
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			}
			line := strings.Join(cmd.Args, " ")
			if !strings.Contains(line, "windows-probe") || !strings.Contains(line, digest) || !strings.Contains(line, "directory") {
				t.Fatalf("unexpected directory command %s", line)
			}
			return core.CommandOutput{Stdout: []byte("absent\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}}
		present, err := directoryAvailable(backend, `C:\work tree`, executor)
		if err != nil || present {
			t.Fatalf("present=%v, error=%v", present, err)
		}
	})
}

func TestStoppingAppleContainerIsRetainedButCannotBeEntered(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	c := StoppedPodmanCleanupController(id)
	s := c.State.Sessions.IndexMut(id)
	containerID, err := core.ResourceName(id)
	requireNoError(t, err)
	s.TargetTemplateID = "apple"
	s.Target = core.TargetLocatorAppleContainer{ContainerID: containerID}
	c.Config.Targets["apple"] = core.TargetTemplateAppleContainer{ContainerTemplate: c.Config.Targets["podman"].(core.TargetTemplateLocalPodman).ContainerTemplate}
	executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Purpose != "check retained Apple container" {
			t.Fatalf("unexpected command %s", cmd.Purpose)
		}
		return core.CommandOutput{Stdout: fmt.Appendf(nil,
			`[{"id":%q,"configuration":{"id":%q,"labels":{"dev.mj.managed":"true","dev.mj.session":%q}},"status":{"state":"stopping"}}]`,
			containerID, containerID, id)}, nil
	}}
	backend, _, err := c.workerPlacement(t.Context(), id)
	requireNoError(t, err)
	parked, err := targets.ParkedContainerOf(&backend, id)
	requireNoError(t, err)
	if state, err := parked.StateWithoutExec(executor); err != nil || state != targets.ContainerStateStopping {
		t.Fatalf("state = %v, error = %v, want stopping", state, err)
	}
	if err := parked.Start(executor); !errors.Is(err, targets.ErrContainerStopping) {
		t.Errorf("parked start error = %v, want stopping", err)
	}
	got, err := ClassifyTargetLoss(&c, id, executor)
	if _, ok := got.(TargetLossClassificationReachable); !ok || err != nil {
		t.Errorf("stopping container classified as %T, error %v", got, err)
	}
	if _, err := TargetAvailability(&c, id, executor); !errors.Is(err, targets.ErrContainerStopping) {
		t.Errorf("start error = %v, want stopping", err)
	}
	if _, err := resumeCheckoutAvailable(context.Background(), &c, id, executor); !errors.Is(err, targets.ErrContainerStopping) {
		t.Errorf("checkout probe error = %v, want stopping", err)
	}
}
