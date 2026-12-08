// The `#[cfg(test)]` items of mj-controller/src/controller/provisioning.rs
// (provision_target, provision_target_creation, cleanup_failed_provision,
// cleanup_failed_provision_named, provisioned_locator_named) and the helpers
// of provisioning/tests.rs that more than one group of its tests uses.

package controller

import (
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Run a provisioning plan and discover the locator it produced, tearing the
// target down again if anything after its creation fails.
//
// Creation is the boundary that matters. A step that fails before the target
// exists has left nothing behind; every failure after it, a later plan step
// or locator discovery, owns a target no session record will point at.
func provisionTarget(plan *core.CommandPlan, target *core.TargetsTargetTemplate, sessionID string, executor core.CommandExecutor, discover func([]core.CommandOutput) (core.TargetLocator, error)) (core.TargetLocator, error) {
	creation, remainder, ok := plan.SplitAtTargetCreation()
	if !ok {
		// Nothing this plan runs can leave a target behind.
		outputs, err := plan.ExecuteConcurrent(executor)
		if err != nil {
			return nil, err
		}
		return discover(outputs)
	}
	outputs, err := creation.ExecuteConcurrent(executor)
	if err != nil {
		return nil, err
	}
	var locator core.TargetLocator
	rest, err := remainder.ExecuteConcurrent(executor)
	if err == nil {
		outputs = append(outputs, rest...)
		locator, err = discover(outputs)
	}
	if err != nil {
		var first *core.CommandOutput
		if len(outputs) != 0 {
			first = &outputs[0]
		}
		if note, ok := cleanupFailedProvision(target, sessionID, first, executor); ok {
			err = fmt.Errorf("%s: %w", note, err)
		}
		return nil, err
	}
	return locator, nil
}

// Bring the target into existence and return the commands that populate its
// repositories. The caller may overlap that remainder with worker/profile
// installation once it has persisted the discovered locator.
func provisionTargetCreation(plan *core.CommandPlan, target *core.TargetsTargetTemplate, sessionID string, executor core.CommandExecutor, discover func([]core.CommandOutput) (core.TargetLocator, error)) (core.TargetLocator, core.CommandPlan, error) {
	return provisionTargetCreationPlan(
		plan,
		target,
		executor,
		func(outputs []core.CommandOutput) (string, bool) {
			var first *core.CommandOutput
			if len(outputs) != 0 {
				first = &outputs[0]
			}
			return cleanupFailedProvision(target, sessionID, first, executor)
		},
		discover,
	)
}

// Best-effort teardown of a target whose creation succeeded but whose
// provisioning failed before a locator was recorded. Returns a note
// describing what happened for inclusion in the session error.
//
// The teardown is the session's own close plan, so a failed launch and an
// ordinary close can never disagree about what removing a target means.
func cleanupFailedProvision(target *core.TargetsTargetTemplate, sessionID string, createOutput *core.CommandOutput, executor core.CommandExecutor) (string, bool) {
	name, err := core.ResourceName(sessionID)
	if err != nil {
		return "", false
	}
	return cleanupFailedProvisionNamed(target, sessionID, createOutput, executor, name)
}

func cleanupFailedProvisionNamed(target *core.TargetsTargetTemplate, sessionID string, createOutput *core.CommandOutput, executor core.CommandExecutor, name string) (string, bool) {
	locator := provisionedLocatorNamed(target, sessionID, createOutput, name)
	if locator == nil {
		return "", false
	}
	leak := fmt.Sprintf("the resource may still exist; find it via its dev.mj.session=%s label/tag", sessionID)
	resource, err := core.ResourceName(sessionID)
	if err != nil {
		return "", false
	}
	var plan targets.WorkerControlPlan
	if name == resource {
		plan, err = targets.ClosePlan(locator, sessionID)
	} else {
		plan, err = targets.RetireMoveTargetPlan(locator, sessionID)
	}
	if err != nil {
		slog.Warn("could not build provisioning cleanup plan", "session_id", sessionID, "error", alternateErrorText(err))
		return fmt.Sprintf("cleanup FAILED: %s; %s", alternateErrorText(err), leak), true
	}
	scripts := plan.Scripts()
	purposes := make([]string, len(scripts))
	for index := range scripts {
		purposes[index] = scripts[index].Purpose
	}
	purpose := strings.Join(purposes, "; ")
	if _, err := plan.Execute(executor, workerstaging.ControlWorker{}); err == nil {
		return "cleanup succeeded: " + purpose, true
	} else {
		absent, confirmErr := targets.CleanupTargetIsConfirmedAbsent(locator, sessionID, executor)
		switch {
		case confirmErr == nil && absent:
			return "cleanup succeeded: " + purpose, true
		case confirmErr == nil:
			slog.Warn("provisioning cleanup failed and the target may still exist", "session_id", sessionID, "error", alternateErrorText(err))
			return fmt.Sprintf("cleanup FAILED (%s): %s; %s", purpose, alternateErrorText(err), leak), true
		default:
			slog.Warn("could not confirm whether the failed provisioning target was removed", "session_id", sessionID, "error", alternateErrorText(confirmErr))
			return fmt.Sprintf("cleanup FAILED (%s): %s; checking whether it was removed also failed: %s; %s",
				purpose, alternateErrorText(err), alternateErrorText(confirmErr), leak), true
		}
	}
}

// The locator a provisioning plan's creating command brought into existence.
//
// Every target but AWS is named before its plan runs; an EC2 instance
// reports its own ID in the launch response.
func provisionedLocatorNamed(target *core.TargetsTargetTemplate, sessionID string, _ *core.CommandOutput, name string) *core.TargetsTargetLocator {
	switch target.Kind {
	case core.TargetsTargetTemplateLocalBare:
		// A bare project directory belongs to the user: provisioning creates
		// nothing that a failure could leak.
		return nil
	case core.TargetsTargetTemplateLocalPodman:
		storage, err := core.PodmanWorkspaceLocatorNamed(target.Container, name)
		if err != nil {
			return nil
		}
		return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: name, WorkspaceStorage: storage}
	case core.TargetsTargetTemplateLocalDocker:
		return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name}
	case core.TargetsTargetTemplateAppleContainer:
		return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: name}
	case core.TargetsTargetTemplateSshPodman:
		storage, err := core.PodmanWorkspaceLocatorNamed(target.Container, name)
		if err != nil {
			return nil
		}
		return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshPodman, SSH: target.SSH, ContainerID: name, WorkspaceStorage: storage}
	case core.TargetsTargetTemplateSshDocker:
		return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshDocker, SSH: target.SSH, ContainerID: name}
	case core.TargetsTargetTemplateSshAppleContainer:
		return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshAppleContainer, SSH: target.SSH, ContainerID: name}
	case core.TargetsTargetTemplateSshNitro:
		return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshNitro, SSH: target.SSH, ContainerID: name}
	case core.TargetsTargetTemplateSshBare:
		workspace, err := core.WorkspaceFor(target, sessionID)
		if err != nil {
			return nil
		}
		return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: target.SSH, Workspace: workspace}
	}
	return nil
}

// The session the provisioning tests create.
const provisionedSession = "0123456789abcdef0123456789abcdef"

// Records every command a plan runs, and fails the one whose purpose it
// was told to fail.
type provRecordingExecutor struct {
	core.CommandExecutorDefaults
	failingPurpose string
	mu             sync.Mutex
	commands       [][]string
	createdTarget  atomic.Bool
}

func provRecordingExecutorFailing(purpose string) *provRecordingExecutor {
	return &provRecordingExecutor{failingPurpose: purpose}
}

func provRecordingExecutorSucceeding() *provRecordingExecutor {
	return provRecordingExecutorFailing("")
}

// The commands run so far, each as program and arguments.
func (e *provRecordingExecutor) recorded() [][]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.commands)
}

func (e *provRecordingExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *provRecordingExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *provRecordingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *provRecordingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *provRecordingExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *provRecordingExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *provRecordingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	argv := append([]string{command.Program}, command.Args...)
	e.mu.Lock()
	e.commands = append(e.commands, argv)
	e.mu.Unlock()
	if command.CreatesTarget {
		e.createdTarget.Store(true)
	}
	status := 0
	if command.Purpose == e.failingPurpose {
		status = 1
	}
	stdout := []byte{}
	if command.Purpose == "detect target platform" {
		stdout = []byte("Linux x86_64\n")
	}
	return core.CommandOutput{Status: status, Stdout: stdout, Stderr: []byte("the step failed")}, nil
}

// Answers the filesystem probe, and records every notice provisioning
// reported while it ran.
type probeExecutor struct {
	core.CommandExecutorDefaults
	// answer is the filesystem the probe reports; failure, when set, is its
	// stderr and the probe fails.
	answer  string
	failure *string
	mu      sync.Mutex
	notices []string
}

func probeExecutorAnswering(answer string) *probeExecutor {
	return &probeExecutor{answer: answer}
}

func probeExecutorFailing(stderr string) *probeExecutor {
	return &probeExecutor{failure: &stderr}
}

// The notices reported so far.
func (e *probeExecutor) reported() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.notices)
}

func (e *probeExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *probeExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *probeExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *probeExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *probeExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *probeExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *probeExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose != "probe mount source filesystem" {
		panic(fmt.Sprintf("only the probe may run here, got %q", command.Purpose))
	}
	if e.failure != nil {
		return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte(*e.failure)}, nil
	}
	return core.CommandOutput{Status: 0, Stdout: []byte(e.answer + "\n"), Stderr: []byte{}}, nil
}

func (e *probeExecutor) NotifyNotice(notice string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notices = append(e.notices, notice)
}

func podmanTarget() *core.TargetsTargetTemplate {
	return podmanTargetWithImage("ubuntu:24.04")
}

func podmanTargetWithImage(image string) *core.TargetsTargetTemplate {
	return &core.TargetsTargetTemplate{
		Kind: core.TargetsTargetTemplateLocalPodman,
		Container: &core.TargetsContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			BuildCache:       nil,
			Image:            image,
			PullPolicy:       core.ImagePullPolicyAuto,
			ExtraRunArgs:     []string{},
			WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{},
		},
	}
}

func probeBundle() core.ProjectBundleSpec {
	url := "https://github.com/example/app.git"
	return core.ProjectBundleSpec{
		Primary: "app",
		Repositories: []core.RepositorySpec{{
			URL:           &url,
			PushURLs:      []string{},
			Destination:   "app",
			GitRef:        nil,
			Reference:     nil,
			HistoryCutoff: nil,
		}},
	}
}

// The configuration of a session whose SSH Docker target cannot start.
func sshDockerRegistrationConfig() core.Config {
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/home/dev/.codex")
	config.Bundles["project"] = core.ProjectBundle{
		PrimaryRepo: "project",
		Repositories: []core.ProjectRepository{{
			ID:           "project",
			Github:       ctlStr("owner/project"),
			Local:        nil,
			Destination:  "project",
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	}
	config.Targets["docker"] = core.TargetTemplateSshDocker{
		SSH: core.SshConnection{
			Host:         "builder",
			User:         ctlStr("agent"),
			IdentityFile: nil,
			ExtraArgs:    []string{},
		},
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "failimage:never",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
	return config
}

func containerTargets() []*core.TargetsTargetTemplate {
	container := func() *core.TargetsContainerTemplate {
		return &core.TargetsContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			BuildCache:       nil,
			Image:            "ubuntu:24.04",
			PullPolicy:       core.ImagePullPolicyAuto,
			ExtraRunArgs:     []string{},
			WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{},
		}
	}
	return []*core.TargetsTargetTemplate{
		{Kind: core.TargetsTargetTemplateLocalPodman, Container: container()},
		{Kind: core.TargetsTargetTemplateAppleContainer, Container: container()},
		{
			Kind: core.TargetsTargetTemplateSshPodman,
			SSH: &core.SshTarget{
				Destination: "dev@example.test",
				SSHArgs:     []string{"-o", "BatchMode=yes"},
			},
			Container: container(),
		},
	}
}

// Answers the registration probes of a raw project directory.
type rawRegistrationExecutor struct {
	core.CommandExecutorDefaults
}

func (rawRegistrationExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e rawRegistrationExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e rawRegistrationExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e rawRegistrationExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e rawRegistrationExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e rawRegistrationExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (rawRegistrationExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	var stdout string
	switch command.Purpose {
	case "resolve project repository and checkout":
		stdout = "/srv/project\n/srv/project/.git\n"
	case "list project remotes":
		stdout = ""
	default:
		panic(fmt.Sprintf("unexpected registration probe: %s", command.Purpose))
	}
	return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}, nil
}

// What the store said about the session each time a cleanup command ran.
type durableStateSeen struct {
	state     core.SessionState
	lastError *string
}

// Stands in for the target cleanup, and records what the store said about
// the session each time a cleanup command ran.
type durableStateAtCleanup struct {
	core.CommandExecutorDefaults
	sessionID string
	mu        sync.Mutex
	seen      []durableStateSeen
}

// The durable states seen so far.
func (e *durableStateAtCleanup) observed() []durableStateSeen {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.seen)
}

func (e *durableStateAtCleanup) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *durableStateAtCleanup) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *durableStateAtCleanup) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *durableStateAtCleanup) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *durableStateAtCleanup) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *durableStateAtCleanup) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *durableStateAtCleanup) Execute(_ *core.CommandSpec) (core.CommandOutput, error) {
	loaded, err := store.LoadState()
	if err != nil {
		return core.CommandOutput{}, err
	}
	stored := loaded.Sessions.GetShared(e.sessionID)
	if stored == nil {
		return core.CommandOutput{}, fmt.Errorf("the session record is gone")
	}
	e.mu.Lock()
	e.seen = append(e.seen, durableStateSeen{state: stored.State, lastError: stored.LastError})
	e.mu.Unlock()
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
}
