// Port of the tests of mj-controller/src/controller/provisioning/tests.rs, lines 1823-2549.

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The plan that provisions target for the provisioning tests: the plan
// `targets::provision_plan(target, PROVISIONED_SESSION, "test-instance",
// &probe_bundle(), &[], None).unwrap()` of the Rust tests.
func provisioningTestPlan(t *testing.T, target *core.TargetsTargetTemplate) core.CommandPlan {
	t.Helper()
	bundle := probeBundle()
	plan, err := targets.ProvisionPlan(target, provisionedSession, "test-instance", &bundle, nil, nil)
	requireNoError(t, err)
	return plan
}

// The tests' locator discovery for a plan that must not reach it.
func locatorDiscoveryMustNotRun([]core.CommandOutput) (core.TargetLocator, error) {
	panic("locator discovery must not run after a failed plan")
}

// Hard-won: cf8163f1: failed post-create provisioning leaked its container and masked the original error
func TestAFailureAfterTheContainerExistsRemovesItAndKeepsTheOriginalError(t *testing.T) {
	name, err := core.ResourceName(provisionedSession)
	requireNoError(t, err)
	for _, target := range containerTargets() {
		plan := provisioningTestPlan(t, target)
		executor := provRecordingExecutorFailing("clone app")

		_, err := provisionTarget(&plan, target, provisionedSession, executor, locatorDiscoveryMustNotRun)
		if err == nil {
			t.Fatalf("provisioning succeeded for %v although %q failed", target.Kind, "clone app")
		}

		reported := alternateErrorText(err)
		if !strings.Contains(reported, "clone app failed") {
			t.Fatal(reported)
		}
		if !strings.Contains(reported, "cleanup succeeded") {
			t.Fatal(reported)
		}
		// Remote commands reach the target posix-quoted.
		var removal string
		found := false
		for _, arguments := range executor.recorded() {
			command := strings.ReplaceAll(strings.Join(arguments, " "), "'", "")
			if strings.Contains(command, "rm --force") && strings.Contains(command, name) {
				removal = command
				found = true
				break
			}
		}
		if !found {
			t.Fatal("cleanup removes the exact provisioned container")
		}
		if !strings.Contains(removal, "rm --force") {
			t.Fatal(removal)
		}
		if !strings.Contains(removal, name) {
			t.Fatal(removal)
		}
	}
}

func TestTargetCreationReturnsRepositorySetupWithoutRunningIt(t *testing.T) {
	target := podmanTarget()
	plan := provisioningTestPlan(t, target)
	executor := provRecordingExecutorSucceeding()

	_, repositories, err := provisionTargetCreation(&plan, target, provisionedSession, executor,
		func([]core.CommandOutput) (core.TargetLocator, error) {
			name, err := core.ResourceName(provisionedSession)
			if err != nil {
				return nil, err
			}
			return core.TargetLocatorLocalPodman{
				BorrowedFrom:     nil,
				ContainerID:      name,
				WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
			}, nil
		})
	requireNoError(t, err)

	if commands := executor.recorded(); len(commands) != 1 {
		t.Fatalf("only podman run may execute: %v", commands)
	}
	if !slices.ContainsFunc(repositories.Commands, func(command core.CommandSpec) bool {
		return command.Purpose == "clone app"
	}) {
		t.Fatalf("the repository setup has no clone app command: %v", repositories.Commands)
	}
}

func TestATargetWhoseCreationFailedIsNeverTornDown(t *testing.T) {
	for _, target := range containerTargets() {
		plan := provisioningTestPlan(t, target)
		creation, _, ok := plan.SplitAtTargetCreation()
		if !ok {
			t.Fatalf("the plan of %v creates no target", target.Kind)
		}
		executor := provRecordingExecutorFailing(creation.Commands[len(creation.Commands)-1].Purpose)

		_, err := provisionTarget(&plan, target, provisionedSession, executor, locatorDiscoveryMustNotRun)
		if err == nil {
			t.Fatalf("provisioning succeeded for %v although its creation failed", target.Kind)
		}

		reported := alternateErrorText(err)
		if strings.Contains(reported, "cleanup") {
			t.Fatal(reported)
		}
		if got := len(executor.recorded()); got != len(creation.Commands) {
			t.Fatalf("a failed creation must not run a separate controller cleanup command: ran %d commands, creation has %d", got, len(creation.Commands))
		}
	}
}

// Hard-won: cf8163f1: undiscoverable created target was left orphaned after provisioning failure
func TestATargetWhoseLocatorCannotBeDiscoveredIsRemovedAgain(t *testing.T) {
	target := podmanTarget()
	plan := provisioningTestPlan(t, target)
	executor := provRecordingExecutorSucceeding()

	_, err := provisionTarget(&plan, target, provisionedSession, executor,
		func([]core.CommandOutput) (core.TargetLocator, error) {
			return nil, errors.New("the container never reported an address")
		})
	if err == nil {
		t.Fatal("provisioning succeeded although the locator could not be discovered")
	}

	reported := alternateErrorText(err)
	if !strings.Contains(reported, "never reported an address") {
		t.Fatal(reported)
	}
	if !strings.Contains(reported, "cleanup succeeded") {
		t.Fatal(reported)
	}
	var removal string
	found := false
	for _, arguments := range executor.recorded() {
		command := strings.Join(arguments, " ")
		if strings.Contains(command, "podman rm --force --ignore") {
			removal = command
			found = true
			break
		}
	}
	if !found {
		t.Fatal("cleanup removes the provisioned Podman container")
	}
	if !strings.Contains(removal, "podman rm --force --ignore") {
		t.Fatal(removal)
	}
}

// A raw project directory is the user's own: provisioning it creates
// nothing that a failure could leak.
func TestABareProjectFailureRemovesNothing(t *testing.T) {
	target := &core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalBare}
	plan, err := targets.ProvisionBareProjectPlan(target, provisionedSession, core.LocalPathFixture("/srv/project"))
	requireNoError(t, err)
	executor := provRecordingExecutorSucceeding()

	_, err = provisionTarget(&plan, target, provisionedSession, executor,
		func([]core.CommandOutput) (core.TargetLocator, error) {
			return nil, errors.New("the worker root was unreadable")
		})
	if err == nil {
		t.Fatal("provisioning succeeded although the worker root was unreadable")
	}

	if strings.Contains(alternateErrorText(err), "cleanup") {
		t.Fatal(alternateErrorText(err))
	}
	if commands := executor.recorded(); len(commands) != 0 {
		t.Fatalf("a bare project runs no command: %v", commands)
	}
}

// Which sub-agent start failures may be tried again. A second start is safe
// only when the first worker never published a control socket: it then owns
// no relay, no journal and no harness, so nothing can be duplicated.
func TestOnlyAWorkerThatNeverStartedIsRetried(t *testing.T) {
	// anyhow's `error.context(WorkerStartupFailure { .. })`: the marker over
	// the failure it describes, as the startup wait builds it.
	marked := func(reachedSocket bool, message string) error {
		return fmt.Errorf("%w: %w", sessionruntime.WorkerStartupFailure{ReachedSocket: reachedSocket}, errors.New(message))
	}

	preSocket := marked(false, "connect refused")
	if !subagentStartIsRetryable(preSocket) {
		t.Fatal("a worker that never published its socket is retried")
	}

	afterSocket := marked(true, "connect refused")
	if subagentStartIsRetryable(afterSocket) {
		t.Fatal("a worker that published its socket may own durable state")
	}

	unmarked := errors.New("installing the worker binary failed")
	if subagentStartIsRetryable(unmarked) {
		t.Fatal("a failure that is not a startup wait says nothing about what it left behind")
	}

	refused := core.RefusalPrecondition("turn review cannot cover /work").Wrap(marked(false, "connect refused"))
	if subagentStartIsRetryable(refused) {
		t.Fatal("a refusal names a precondition a second attempt would meet the same way")
	}

	cancelled := marked(false, "operation cancelled while connecting to the worker relay")
	if subagentStartIsRetryable(cancelled) {
		t.Fatal("a cancelled operation was not asked to keep going")
	}
}

// One provisioning stage event: whether the stage started (true) or
// finished (false), and which stage.
type stageEvent struct {
	started bool
	stage   core.ProvisionStage
}

// Records the stages a start-slot wait opens and closes, and runs no
// command.
type startSlotRecorder struct {
	ctlTestExecutor
	mu     sync.Mutex
	events []stageEvent
	// opened is closed by the first event, the signal Rust polls for with
	// `yield_now`.
	opened     chan struct{}
	openedOnce sync.Once
}

func newStartSlotRecorder() *startSlotRecorder {
	recorder := &startSlotRecorder{opened: make(chan struct{})}
	recorder.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		panic(fmt.Sprintf("waiting for a start slot runs no commands: %+v", command))
	}
	return recorder
}

func (r *startSlotRecorder) record(started bool, stage core.ProvisionStage) {
	r.mu.Lock()
	r.events = append(r.events, stageEvent{started: started, stage: stage})
	r.mu.Unlock()
	r.openedOnce.Do(func() { close(r.opened) })
}

func (r *startSlotRecorder) StageStarted(stage core.ProvisionStage)  { r.record(true, stage) }
func (r *startSlotRecorder) StageFinished(stage core.ProvisionStage) { r.record(false, stage) }

func (r *startSlotRecorder) recorded() []stageEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// A child that has to queue for a container start slot shows the wait as its
// own stage, from the first moment it waits until it is admitted; a child
// that finds a free slot reports nothing.
func TestWaitingForAContainerStartSlotIsItsOwnStageUntilAdmission(t *testing.T) {
	ctx := t.Context()
	gate := async.NewSemaphore(1)
	free := newStartSlotRecorder()
	permit, err := admitContainerStart(ctx, gate, free)
	if err != nil {
		t.Fatalf("a free slot: %v", err)
	}
	if events := free.recorded(); len(events) != 0 {
		t.Fatalf("a free slot reported %v", events)
	}

	queued := newStartSlotRecorder()
	waiter := make(chan error, 1)
	go func() {
		admitted, err := admitContainerStart(ctx, gate, queued)
		if admitted != nil {
			admitted.Release()
		}
		waiter <- err
	}()
	<-queued.opened
	waiting := core.ProvisionStage{Kind: core.ProvisionStageWaitingForStartSlot}
	if events := queued.recorded(); !slices.Equal(events, []stageEvent{{started: true, stage: waiting}}) {
		t.Fatalf("the stage is open while the child waits: %v", events)
	}
	permit.Release()
	if err := <-waiter; err != nil {
		t.Fatalf("admitted once the slot is free: %v", err)
	}
	want := []stageEvent{{started: true, stage: waiting}, {started: false, stage: waiting}}
	if events := queued.recorded(); !slices.Equal(events, want) {
		t.Fatalf("the stage closes on admission: %v", events)
	}
}

// Records the stages and notices of a launch that waits for an image, and
// runs no command. onStart, when set, sees every started stage.
type pullStageRecorder struct {
	ctlTestExecutor
	mu       sync.Mutex
	stages   []core.ProvisionStage
	finished []core.ProvisionStage
	notices  []string
	onStart  func(stage core.ProvisionStage)
}

func newPullStageRecorder() *pullStageRecorder {
	recorder := &pullStageRecorder{}
	recorder.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		panic(fmt.Sprintf("waiting for an image runs no commands: %+v", command))
	}
	return recorder
}

func (r *pullStageRecorder) StageStarted(stage core.ProvisionStage) {
	r.mu.Lock()
	r.stages = append(r.stages, stage)
	r.mu.Unlock()
	if r.onStart != nil {
		r.onStart(stage)
	}
}

func (r *pullStageRecorder) StageFinished(stage core.ProvisionStage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished = append(r.finished, stage)
}

func (r *pullStageRecorder) NotifyNotice(notice l10n.Message) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notices = append(r.notices, notice.English())
}

func (r *pullStageRecorder) startedStages() []core.ProvisionStage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.stages)
}

func (r *pullStageRecorder) finishedStages() []core.ProvisionStage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.finished)
}

func (r *pullStageRecorder) reportedNotices() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.notices)
}

// Hard-won: 9c928ddc2: the pull stage closed before the work that pulls the image ran, so a long first pull counted as a stalled Create.
func TestProvisioningReportsThePullStageFromTheWaitUntilThePullWorkReturns(t *testing.T) {
	// Its own image, so a concurrent test cannot hold this lock.
	const image = "ghcr.io/example/pull-stage:latest"
	target := podmanTargetWithImage(image)
	pulling := []core.ProvisionStage{{Kind: core.ProvisionStagePullingImage}}
	waitingForPull := core.ProvisionStage{Kind: core.ProvisionStageWaitingForImagePull}

	quiet := newPullStageRecorder()
	_, err := targets.WithImageReady(target, quiet, func() (struct{}, error) {
		if stages := quiet.startedStages(); !slices.Equal(stages, pulling) {
			t.Fatalf("the stage is open while the work that pulls runs: %v", stages)
		}
		if finished := quiet.finishedStages(); len(finished) != 0 {
			t.Fatalf("a stage finished before the work returned: %v", finished)
		}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatalf("nothing is downloading, so the work runs straight away: %v", err)
	}
	if finished := quiet.finishedStages(); !slices.Equal(finished, pulling) {
		t.Fatalf("finished stages = %v", finished)
	}
	if notices := quiet.reportedNotices(); len(notices) != 0 {
		t.Fatalf("a launch with nothing to wait for said %q", notices)
	}

	lock := targets.ImagePullMutex(&core.ImageHost{Kind: core.ImageHostLocalPodman}, image)
	// Rust's `Barrier::new(2)`: the downloader and the test meet once the
	// download holds the lock.
	started := make(chan struct{})
	downloaded := make(chan error, 1)
	// The waiting launch reports its queue stage before the download ends.
	// Rust holds the download for 300 ms, which a slow machine can lose;
	// here the download ends when the waiter has queued. The time bound only
	// turns a launch that never queues into a failed assertion below.
	queuedBehindDownload := make(chan struct{})
	var queuedOnce sync.Once
	go func() {
		guard, err := targets.HoldImagePull(lock, func() bool { return false }, func() {})
		if err != nil {
			downloaded <- fmt.Errorf("the download could not take the lock: %w", err)
			return
		}
		started <- struct{}{}
		select {
		case <-queuedBehindDownload:
		case <-time.After(30 * time.Second):
		}
		guard.Release()
		downloaded <- nil
	}()
	select {
	case <-started:
	case err := <-downloaded:
		t.Fatal(err)
	}

	waiting := newPullStageRecorder()
	waiting.onStart = func(stage core.ProvisionStage) {
		if stage == waitingForPull {
			queuedOnce.Do(func() { close(queuedBehindDownload) })
		}
	}
	_, err = targets.WithImageReady(target, waiting, func() (struct{}, error) {
		if finished := waiting.finishedStages(); !slices.Equal(finished, []core.ProvisionStage{waitingForPull}) {
			t.Fatalf("the queue stage closes before pull work starts: %v", finished)
		}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatalf("the launch proceeds once the download finishes: %v", err)
	}
	if stages := waiting.startedStages(); !slices.Equal(stages, []core.ProvisionStage{waitingForPull, {Kind: core.ProvisionStagePullingImage}}) {
		t.Fatalf("started stages = %v", stages)
	}
	notices := waiting.reportedNotices()
	if !slices.ContainsFunc(notices, func(notice string) bool {
		return strings.Contains(notice, "Waiting for image") && strings.Contains(notice, image)
	}) {
		t.Fatalf("%q", notices)
	}
	if err := <-downloaded; err != nil {
		t.Fatalf("the download thread finishes: %v", err)
	}
	// The registry holds locks weakly; this one stays live until here.
	runtime.KeepAlive(lock)
}

// Answers every probe from a queue of canned outputs and records the probes
// and the notices of a launch's limit check.
type cgroupExecutor struct {
	ctlTestExecutor
	responses []core.CommandOutput
	probes    []core.CommandSpec
	notices   []string
}

func cgroupExecutorAnswering(t *testing.T, stdout map[string]any) *cgroupExecutor {
	t.Helper()
	encoded, err := json.Marshal(stdout)
	requireNoError(t, err)
	executor := &cgroupExecutor{
		responses: []core.CommandOutput{{Status: 0, Stdout: encoded, Stderr: []byte{}}},
	}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.probes = append(executor.probes, *command)
		if len(executor.responses) == 0 {
			panic(fmt.Sprintf("the probe of %q has no answer left: %+v", command.Purpose, command))
		}
		response := executor.responses[0]
		executor.responses = executor.responses[1:]
		return response, nil
	}
	executor.notice = func(notice string) { executor.notices = append(executor.notices, notice) }
	return executor
}

func limitedPodmanTarget() *core.TargetsTargetTemplate {
	return &core.TargetsTargetTemplate{
		Kind: core.TargetsTargetTemplateLocalPodman,
		Container: &core.TargetsContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			BuildCache:       nil,
			Image:            "ubuntu:24.04",
			PullPolicy:       core.ImagePullPolicyAuto,
			ExtraRunArgs:     []string{"--cpus=4", "--memory=8589934592"},
			WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{},
		},
	}
}

func containerRunArgs(t *testing.T, target *core.TargetsTargetTemplate) []string {
	t.Helper()
	bundle := probeBundle()
	plan, err := targets.ProvisionPlan(target, "0123456789abcdef0123456789abcdef", "test-instance", &bundle, nil, nil)
	requireNoError(t, err)
	return slices.Clone(plan.Commands[0].Args)
}

// The `host` object of `podman info` on a default openSUSE Tumbleweed, whose
// `user@.service` drop-in sets `Delegate=`: runc failed every session
// container with `openat2 .../memory.swap.max: no such file or directory`.
func TestLimitsARootlessPodmanHostCannotEnforceAreDroppedAndReported(t *testing.T) {
	target := limitedPodmanTarget()
	executor := cgroupExecutorAnswering(t, map[string]any{
		"cgroupManager":     "systemd",
		"cgroupVersion":     "v2",
		"cgroupControllers": []string{"pids"},
	})

	enforceCgroupCapableLimits(target, nil, executor)
	notices := executor.notices

	args := containerRunArgs(t, target)
	if slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "--cpus") || strings.HasPrefix(arg, "--memory")
	}) {
		t.Fatalf("%q", args)
	}
	if !slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "--pids-limit=") }) {
		t.Fatalf("no --pids-limit in %q", args)
	}
	if len(notices) != 1 {
		t.Fatalf("notices = %q", notices)
	}
	if !(strings.Contains(notices[0], "cannot enforce session cpu and memory limits") &&
		strings.Contains(notices[0], "Delegate=pids memory cpu")) {
		t.Fatalf("%q", notices)
	}

	// A host that does not report its controllers is unknown, not empty.
	target = limitedPodmanTarget()
	executor = cgroupExecutorAnswering(t, map[string]any{"cgroupVersion": "v2"})
	enforceCgroupCapableLimits(target, nil, executor)
	if len(executor.notices) != 0 {
		t.Fatalf("notices = %q", executor.notices)
	}
	args = containerRunArgs(t, target)
	if !slices.Contains(args, "--cpus=4") {
		t.Fatalf("%q", args)
	}
	if !slices.Contains(args, "--memory=8589934592") {
		t.Fatalf("%q", args)
	}
}

func TestDockerCgroupLimitsReuseLocalPreflightAndProbeSSHOnce(t *testing.T) {
	info := map[string]any{
		"ServerVersion":   "27.5.1",
		"OSType":          "linux",
		"SecurityOptions": []string{"name=rootless"},
		"CgroupDriver":    "systemd",
		"CgroupVersion":   "2",
		"CpuCfsPeriod":    false,
		"MemoryLimit":     true,
	}
	container := *limitedPodmanTarget().Container
	ssh := &core.SshTarget{
		Destination: "dev@docker.example.test",
		SSHArgs:     []string{},
	}
	config := core.TargetTemplateLocalDocker{
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			Image:            container.Image,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}

	localContainer := container
	localContainer.ExtraRunArgs = slices.Clone(container.ExtraRunArgs)
	local := &core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalDocker, Container: &localContainer}
	localExecutor := cgroupExecutorAnswering(t, info)
	capabilities, ok, err := preflightTarget(config, localExecutor, targetCheckLaunch)
	requireNoError(t, err)
	var preflight *targets.CgroupCapabilities
	if ok {
		preflight = &capabilities
	}
	enforceCgroupCapableLimits(local, preflight, localExecutor)
	remoteContainer := container
	remoteContainer.ExtraRunArgs = slices.Clone(container.ExtraRunArgs)
	remote := &core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshDocker, SSH: ssh, Container: &remoteContainer}
	remoteExecutor := cgroupExecutorAnswering(t, info)
	enforceCgroupCapableLimits(remote, nil, remoteExecutor)
	localProbes := localExecutor.probes
	if len(localProbes) != 1 {
		t.Fatalf("local probes = %+v", localProbes)
	}
	if !slices.Equal(localProbes[0].Args, []string{"info", "--format", "{{json .}}"}) {
		t.Fatalf("local probe args = %q", localProbes[0].Args)
	}
	remoteProbes := remoteExecutor.probes
	if len(remoteProbes) != 1 {
		t.Fatalf("remote probes = %+v", remoteProbes)
	}
	if remoteProbes[0].Program != "ssh" {
		t.Fatalf("remote probe program = %q", remoteProbes[0].Program)
	}
	if args := remoteProbes[0].Args; len(args) == 0 || !strings.Contains(args[len(args)-1], "'docker' 'info' '--format' '{{json .}}'") {
		t.Fatalf("remote probe args = %q", args)
	}
	for _, check := range []struct {
		target   *core.TargetsTargetTemplate
		executor *cgroupExecutor
	}{{local, localExecutor}, {remote, remoteExecutor}} {
		_, imageContainer, ok := check.target.ImageHost()
		if !ok {
			t.Fatalf("%v has no image host", check.target.Kind)
		}
		if args := imageContainer.ExtraRunArgs; !slices.Equal(args, []string{"--memory=8589934592"}) {
			t.Fatalf("extra run args = %q", args)
		}
		notices := check.executor.notices
		if len(notices) != 1 {
			t.Fatalf("notices = %q", notices)
		}
		if !strings.Contains(notices[0], "Rootless Docker cannot enforce session cpu limits") {
			t.Fatalf("%q", notices)
		}
	}
	if notices := remoteExecutor.notices; len(notices) == 0 || !strings.Contains(notices[0], "On dev@docker.example.test") {
		t.Fatalf("%q", notices)
	}
}

func TestSubagentRetryRefusesUnknownWorkerOwnership(t *testing.T) {
	err := sessionruntime.WorkerStartupFailure{OwnershipUnknown: true}
	if subagentStartIsRetryable(err) {
		t.Fatal("unknown ownership allowed retry")
	}
}
