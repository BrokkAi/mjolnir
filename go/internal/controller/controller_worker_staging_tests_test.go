// Port of mj-controller/src/controller/worker_staging_tests.rs: tests of
// worker staging together with the session runtime and the controller above
// it: recovery through a real plan, and credential pushes into a staged home.

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// skipUnlessIgnoredRun is the condition of a Rust `#[ignore = reason]` test:
// Go has no ignored tests, so it runs when the child is started with the
// ignored tests included, and skips otherwise.
func skipUnlessIgnoredRun(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip(reason)
	}
}

// dockerExecute is `execute_checked(&ProcessExecutor, CommandSpec::new("docker", args))`.
func dockerExecute(args ...string) (core.CommandOutput, error) {
	return targets.ExecuteChecked(core.ProcessExecutor{}, core.NewCommandSpec("docker", args))
}

func TestStoppedDockerSessionRecoversWithTheCurrentWorkerBuild(t *testing.T) {
	skipUnlessIgnoredRun(t, "requires Docker, the daemon image, MJ_WORKER_BINARY and MJ_INSTANCE=issue-1138-docker")
	if name, _ := core.InstanceName(); name != "issue-1138-docker" {
		t.Fatalf("instance = %q", name)
	}
	source := os.Getenv("MJ_WORKER_BINARY")
	if source == "" {
		t.Fatal("portable Linux worker")
	}
	requireNoError(t, core.VerifyWorkerBuild(source))
	session, err := core.NewSessionID()
	requireNoError(t, err)
	containerID, err := core.ResourceName(session)
	requireNoError(t, err)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: containerID}
	_, err = dockerExecute("run", "--pull=never", "-d", "--name", containerID,
		"--label", "dev.mj.managed=true",
		"--label", "dev.mj.session="+session,
		"--label", "dev.mj.instance=issue-1138-docker",
		"ghcr.io/brokkai/mjolnir/daemon:latest", "sleep", "infinity")
	requireNoError(t, err)
	result := func() error {
		root, err := core.WorkerRoot(&locator, session)
		if err != nil {
			return err
		}
		if _, err := targets.ExecuteChecked(core.ProcessExecutor{}, core.LocatorCommand(core.SshTrafficClassControl, &locator, []string{
			"sh", "-c",
			fmt.Sprintf("mkdir -p %s && printf legacy > %s/hel && printf old-config > %s/launch.json", root, root, root),
		})); err != nil {
			return err
		}
		relay := t.TempDir()
		opened, err := worker.DurableRelayOpen(relay, session, "2.0.0")
		if err != nil {
			return err
		}
		opened.Shutdown()
		if _, err := dockerExecute("cp", filepath.Join(relay, "."), containerID+":"+root); err != nil {
			return err
		}
		if _, err := dockerExecute(workerstaging.ContainerUploadOwnershipArgs("docker", containerID, root, []string{root})...); err != nil {
			return err
		}
		if _, err := dockerExecute("stop", containerID); err != nil {
			return err
		}
		var launch core.WorkerLaunchConfig
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"session_id": %q, "harness": "codex", "bridge_command": "/not-used",
			"bridge_args": [], "environment": {}, "target_environment": {},
			"cwd": "/tmp", "execution_policy": "configured_approvals", "run_mode": "checkpoint_only"}`, session)), &launch); err != nil {
			return err
		}
		recovery, err := targets.TargetRecoveryPlan(&locator, session)
		if err != nil {
			return err
		}
		liveness, err := targets.NewWorkerControlPlan("probe liveness", []targets.ControlCommand{workerstaging.WorkerLivenessCommand(&locator, root)}, &locator, session)
		if err != nil {
			return err
		}
		binaryRefresh, err := workerstaging.WorkerBinaryRefreshPlan(&locator, session)
		if err != nil {
			return err
		}
		launchRefresh, err := workerstaging.WorkerLaunchRefreshPlan(&locator, session, &launch)
		if err != nil {
			return err
		}
		plan := sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  core.TargetLocatorLocalDocker{ContainerID: containerID},
			Target:        recovery,
			LivenessProbe: liveness,
			BinaryRefresh: binaryRefresh,
			LaunchRefresh: &launchRefresh,
		}
		if _, err := sessionruntime.RecoverWorkerControlled(context.Background(), plan, false, nil, core.ProcessExecutor{}); err != nil {
			return err
		}
		installed, err := targets.ExecuteChecked(core.ProcessExecutor{},
			workerstaging.InstalledFileDigestCommand(&locator, root+"/hel", "check recovered worker"))
		if err != nil {
			return err
		}
		digest, err := core.WorkerExecutableDigest(source)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(string(installed.Stdout), digest) {
			return fmt.Errorf("recovery did not install the current worker")
		}
		reconnectPlan, err := targets.ReconnectPlan(&locator, session)
		if err != nil {
			return err
		}
		reconnect := reconnectPlan.Commands[0]
		deadline := time.Now().Add(30 * time.Second)
		var connection *sessionruntime.RelayClient
		for {
			connection, err = sessionruntime.ConnectRelayClient(context.Background(), &reconnect, session)
			if err == nil {
				break
			}
			if !time.Now().Before(deadline) {
				return err
			}
			time.Sleep(100 * time.Millisecond)
		}
		defer connection.Close()
		status, err := connection.Status(context.Background())
		if err != nil {
			return err
		}
		if !status.CheckpointOnly {
			return fmt.Errorf("recovered worker must read the new launch configuration")
		}
		if build := connection.WorkerBuild(); build == nil || *build != core.WorkerBuildID() {
			return fmt.Errorf("the recovered process must report the installed worker inputs")
		}
		return nil
	}()
	// Stop the owning container before removing its files, even on failure.
	_, cleanup := dockerExecute("rm", "-f", containerID)
	requireNoError(t, result)
	requireNoError(t, cleanup)
}

func TestAContainerRunsItsImagesWorkerThroughTheHelLink(t *testing.T) {
	skipUnlessIgnoredRun(t, "requires Docker, the daemon image and a portable MJ_WORKER_BINARY of this build")
	source := os.Getenv("MJ_WORKER_BINARY")
	if source == "" {
		t.Fatal("portable Linux worker")
	}
	requireNoError(t, core.VerifyWorkerBuild(source))
	fixture := workerstaging.NewPodmanInstallFixture()
	defer fixture.Close()
	session, err := core.NewSessionID()
	requireNoError(t, err)
	containerID, err := core.ResourceName(session)
	requireNoError(t, err)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: containerID}
	_, err = dockerExecute("run", "--pull=never", "-d", "--name", containerID,
		"ghcr.io/brokkai/mjolnir/daemon:latest", "sleep", "infinity")
	requireNoError(t, err)
	asRoot := func(script string) error {
		_, err := dockerExecute("exec", "--user", "0", containerID, "sh", "-c", script)
		return err
	}
	result := func() error {
		// `:latest` carries a worker once master publishes one; start from an
		// image without it.
		if err := asRoot("rm -f /opt/mjolnir/mj-worker"); err != nil {
			return err
		}
		if _, present, err := workerstaging.ImageWorkerBuild(&locator, core.ProcessExecutor{}); err != nil || present {
			return fmt.Errorf("an image without a worker must say so: %v", err)
		}
		install, err := workerstaging.WorkerInstallForTarget(&locator, core.ProcessExecutor{})
		if err != nil {
			return err
		}
		if _, ok := install.HostBinary(); !ok {
			return fmt.Errorf("an image without a worker gets the host worker")
		}
		// A worker that is present but cannot run is a failure, never "absent".
		if err := asRoot("mkdir -p /opt/mjolnir && printf 'not a worker' > /opt/mjolnir/mj-worker && chmod 644 /opt/mjolnir/mj-worker"); err != nil {
			return err
		}
		if _, err := workerstaging.WorkerInstallForTarget(&locator, core.ProcessExecutor{}); err == nil {
			return fmt.Errorf("an unusable image worker must not be mistaken for a missing one")
		}
		if _, err := dockerExecute("cp", source, containerID+":"+workerstaging.ImageWorker); err != nil {
			return err
		}
		if err := asRoot("chown 0:0 /opt/mjolnir/mj-worker && chmod 755 /opt/mjolnir/mj-worker"); err != nil {
			return err
		}
		if build, present, err := workerstaging.ImageWorkerBuild(&locator, core.ProcessExecutor{}); err != nil || !present || build != core.WorkerBuildID() {
			return fmt.Errorf("the image's worker reports this build: %q %v %v", build, present, err)
		}

		// Checkpoint-only mode starts the worker without a harness.
		root, err := core.WorkerRoot(&locator, session)
		if err != nil {
			return err
		}
		relay := t.TempDir()
		opened, err := worker.DurableRelayOpen(relay, session, "2.0.0")
		if err != nil {
			return err
		}
		opened.Shutdown()
		if err := asRoot("mkdir -p " + root); err != nil {
			return err
		}
		if _, err := dockerExecute("cp", filepath.Join(relay, "."), containerID+":"+root); err != nil {
			return err
		}
		if err := asRoot("chown -R hel:hel " + root); err != nil {
			return err
		}
		var launch core.WorkerLaunchConfig
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"session_id": %q, "harness": "codex", "bridge_command": "/not-used",
			"bridge_args": [], "environment": {}, "target_environment": {},
			"cwd": "/tmp", "execution_policy": "configured_approvals", "run_mode": "checkpoint_only"}`, session)), &launch); err != nil {
			return err
		}
		if err := launch.Write(fixture.LaunchConfig); err != nil {
			return err
		}
		cache, err := workerstaging.StoreRoot(&locator, session)
		if err != nil {
			return err
		}
		unusedDirectory := cache + "/" + strings.Repeat("c", 64)
		unused := unusedDirectory + "/hel"
		if err := asRoot(fmt.Sprintf("mkdir -p %s && cp /opt/mjolnir/mj-worker %s && chown -R hel:hel %s && touch -t 200001010000 %s",
			unusedDirectory, unused, cache, unused)); err != nil {
			return err
		}
		if err := workerstaging.InstallWorkerBinary(core.ProcessExecutor{}, &locator, session, workerstaging.WorkerInstallImage{}, "hel"); err != nil {
			return err
		}
		if err := workerstaging.InstallWorkerProfileFiles(core.ProcessExecutor{}, &locator, session, root, root+"/profile",
			workerstaging.StagedWorkerProfile{Launch: fixture.LaunchConfig, Ownership: fixture.Ownership, Profile: fixture.ProfileStage}, core.WorkerRootLayouts(false)); err != nil {
			return err
		}
		if err := asRoot("test ! -e " + unused); err != nil {
			return err
		}
		if _, err := dockerExecute("exec", containerID, "sh", "-c",
			`test "$(id -u)" != 0 && test "$(readlink "$1/hel")" = /opt/mjolnir/mj-worker && test -x "$1/hel"`, "sh", root); err != nil {
			return fmt.Errorf("the session's hel must be a link to the image's worker: %w", err)
		}
		settings, err := os.ReadFile(fixture.LaunchConfig)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(settings)
		const operationID = "image-worker-test"
		publish := core.LocatorCommand(core.SshTrafficClassControl, &locator, []string{root + "/hel", "worker", "publish-launch", "--root", root, "--expected-revision", "0", "--expected-state", "", "--operation-id", operationID, "--build-id", core.WorkerBuildID(), "--settings-digest", fmt.Sprintf("%x", digest)})
		output, err := (core.ProcessExecutor{}).ExecuteWithStdin(&publish, bytes.NewReader(settings))
		if err != nil {
			return err
		}
		if _, err := targets.CheckOutput(&publish, output); err != nil {
			return err
		}
		record, err := workerstaging.ReadLaunchFence(core.ProcessExecutor{}, &locator, root, root+"/hel")
		if err != nil {
			return err
		}
		if _, err := targets.ExecuteChecked(core.ProcessExecutor{}, workerstaging.StartFencedWorkerCommand(&locator, root, record.BootInputs, record.OperationID, record.Revision)); err != nil {
			return err
		}
		reconnectPlan, err := targets.ReconnectPlan(&locator, session)
		if err != nil {
			return err
		}
		reconnect := reconnectPlan.Commands[0]
		deadline := time.Now().Add(30 * time.Second)
		var connection *sessionruntime.RelayClient
		for {
			connection, err = sessionruntime.ConnectRelayClient(context.Background(), &reconnect, session)
			if err == nil {
				break
			}
			if !time.Now().Before(deadline) {
				return err
			}
			time.Sleep(100 * time.Millisecond)
		}
		defer connection.Close()
		if build := connection.WorkerBuild(); build == nil || *build != core.WorkerBuildID() {
			return fmt.Errorf("the image's worker must report this controller's build")
		}
		// The daemon identifies its worker by `hel worker run --root`; the
		// link keeps that name on the process started through it.
		liveness, err := targets.ExecuteChecked(core.ProcessExecutor{}, workerstaging.WorkerLivenessCommand(&locator, root).UnstagedCommand())
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(liveness.Stdout)) != "alive" {
			return fmt.Errorf("the worker started through the link must be recognized as alive, got %q", string(liveness.Stdout))
		}
		return nil
	}()
	_, cleanup := dockerExecute("rm", "-f", containerID)
	requireNoError(t, result)
	requireNoError(t, cleanup)
}

// localContainerExecutor runs a podman container's commands in a local
// directory standing for its `/var/lib/hel` control root, and answers the
// container host's mbx probe and configuration read with fixed values.
type localContainerExecutor struct {
	ctlTestExecutor
	mutex    sync.Mutex
	commands []core.CommandSpec
	// containerRoot is the control root as the container names it, and
	// localRoot the directory standing for it.
	containerRoot string
	localRoot     string
	home          string
	hostMbx       string
	// hostMbxPresent is whether the container host has an mbx at all.
	hostMbxPresent bool
	hostConfig     string
	notices        []string
}

func newLocalContainerExecutor(containerRoot, localRoot, home, hostMbx, hostConfig string) *localContainerExecutor {
	executor := &localContainerExecutor{
		containerRoot:  containerRoot,
		localRoot:      localRoot,
		home:           home,
		hostMbx:        hostMbx,
		hostMbxPresent: true,
		hostConfig:     hostConfig,
	}
	executor.execute = executor.run
	executor.notice = func(notice string) {
		executor.mutex.Lock()
		defer executor.mutex.Unlock()
		executor.notices = append(executor.notices, notice)
	}
	return executor
}

func (e *localContainerExecutor) translate(argument string) string {
	return strings.ReplaceAll(argument, e.containerRoot, e.localRoot)
}

func (e *localContainerExecutor) lines() []string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	var lines []string
	for _, command := range e.commands {
		lines = append(lines, command.Program+" "+strings.Join(command.Args, " "))
	}
	return lines
}

func (e *localContainerExecutor) lastCommand() core.CommandSpec {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return e.commands[len(e.commands)-1]
}

func (e *localContainerExecutor) noticeText() string {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return strings.Join(e.notices, "\n")
}

func (e *localContainerExecutor) run(command *core.CommandSpec) (core.CommandOutput, error) {
	e.mutex.Lock()
	e.commands = append(e.commands, *command)
	e.mutex.Unlock()
	if command.Program != "podman" {
		// The container host's own commands: the mbx probe and the read of
		// its configuration file.
		script := ""
		if len(command.Args) > 1 {
			script = command.Args[1]
		}
		if strings.Contains(script, "command -v mbx") && !e.hostMbxPresent {
			return core.CommandOutput{Status: 1}, nil
		}
		var stdout string
		switch {
		case strings.Contains(script, "command -v mbx"):
			stdout = fmt.Sprintf("%s\nmbx %s", e.hostMbx, core.MbxVersion)
		case strings.Contains(script, `cat -- "$1"`):
			stdout = e.hostConfig
		default:
			panic(fmt.Sprintf("unexpected host command: %+v", command))
		}
		return core.CommandOutput{Status: 0, Stdout: []byte(stdout)}, nil
	}
	args := make([]string, len(command.Args))
	for index, argument := range command.Args {
		args[index] = e.translate(argument)
	}
	var local core.CommandSpec
	switch args[0] {
	case "cp":
		_, destination, found := strings.Cut(args[2], ":")
		if !found {
			panic("container:path")
		}
		local = core.NewCommandSpec("cp", []string{args[1], destination})
	case "exec":
		index := 1
		for strings.HasPrefix(args[index], "--") || args[index] == "-i" {
			if args[index] == "--user" {
				index += 2
			} else {
				index++
			}
		}
		// args[index] is the container.
		local = core.NewCommandSpec(args[index+1], args[index+2:])
	default:
		panic(fmt.Sprintf("unexpected podman verb %s", args[0]))
	}
	if local.Env == nil {
		local.Env = map[string]string{}
	}
	local.Env["HOME"] = e.home
	if input, ok := command.SensitiveStdin(); ok {
		local = local.WithSensitiveStdin(slices.Clone(input))
	}
	return core.ProcessExecutor{}.Execute(&local)
}

func cacheTestLaunch(directory string, sessionID string, targetEnvironment map[string]string) core.WorkerLaunchConfig {
	return core.WorkerLaunchConfig{
		SessionID:             sessionID,
		Subagents:             core.SubagentPolicy{Mode: core.SubagentPolicyNative},
		AgentMailboxesEnabled: true,
		SubtleSubagents:       true,
		TargetEnvironment:     targetEnvironment,
		SeedImageEnvironment:  true,
		Harness:               core.HarnessKindCodex,
		HarnessHome:           filepath.Join(directory, "profile"),
		BridgeCommand:         "codex",
		HarnessRuntime:        core.HarnessRuntimePolicyAmbient,
		Cwd:                   directory,
		ExecutionPolicy:       core.ExecutionPolicyConfiguredApprovals,
		MjolnirGuardian:       true,
	}
}

// cachedSessionFixture is a retained cached session and the container-side
// layout the executor stands in for. The shared cache directory deliberately
// does not exist.
type cachedSessionFixture struct {
	directory    string
	sharedCache  string
	helRoot      string
	localRoot    string
	home         string
	reviewerRoot string
	session      core.SessionRecord
	backend      core.TargetsTargetLocator
	launch       core.WorkerLaunchConfig
	executor     *localContainerExecutor
}

const hostMbxConfig = "[gc]\nmax_total_size = '50GB'\n"

func newCachedSessionFixture(t *testing.T, id string) *cachedSessionFixture {
	t.Helper()
	directory := t.TempDir()
	sharedCache := filepath.Join(directory, "shared cache")
	helRoot := filepath.Join(directory, "hel")
	localRoot := filepath.Join(helRoot, "workers", id)
	requireNoError(t, os.MkdirAll(filepath.Join(localRoot, "bin"), 0o777))
	home := filepath.Join(directory, "home")
	requireNoError(t, os.MkdirAll(home, 0o777))
	reviewerRoot := filepath.Join(directory, "reviewer-xdg")
	hostMbx := filepath.Join(directory, "host-bin/mbx")
	requireNoError(t, os.MkdirAll(filepath.Dir(hostMbx), 0o777))
	requireNoError(t, os.WriteFile(hostMbx, []byte(fmt.Sprintf("#!/bin/sh\necho 'mbx %s'\n", core.MbxVersion)), 0o777))
	requireNoError(t, os.Chmod(hostMbx, 0o755))
	session := store.CheckpointTestSession(id)
	session.BuildCache = &core.SessionBuildCache{Host: "local", Directory: sharedCache}
	container, err := core.ResourceName(session.ID)
	requireNoError(t, err)
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: container}
	launch := cacheTestLaunch(directory, session.ID, map[string]string{"XDG_CONFIG_HOME": reviewerRoot})
	return &cachedSessionFixture{
		directory:    directory,
		sharedCache:  sharedCache,
		helRoot:      helRoot,
		localRoot:    localRoot,
		home:         home,
		reviewerRoot: reviewerRoot,
		session:      session,
		backend:      backend,
		launch:       launch,
		executor:     newLocalContainerExecutor("/var/lib/hel", helRoot, home, hostMbx, hostMbxConfig),
	}
}

func (f *cachedSessionFixture) controller() Controller {
	return Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
}

func requireLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
}

func readLink(t *testing.T, path string) string {
	t.Helper()
	target, err := os.Readlink(path)
	requireNoError(t, err)
	return target
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Hard-won: 6fb245e38: legacy mbx relinking appended config.toml to a configuration filename.
func TestLegacyWorkerUpgradeLinksThePrivatePolicySnapshotAndKeepsItsOwnMbx(t *testing.T) {
	requireLinux(t)
	fixture := newCachedSessionFixture(t, "legacy-cache")
	legacyBinary := filepath.Join(fixture.localRoot, "bin/mbx")
	requireNoError(t, os.WriteFile(legacyBinary, []byte("legacy copied mbx executable"), 0o666))

	// Immediate installation also preserves a legacy executable.
	controller := fixture.controller()
	requireNoError(t, controller.prepareBuildCacheLinks(&fixture.session, &fixture.backend, &fixture.launch, fixture.executor))

	lines := fixture.executor.lines()
	if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "mj-mbx-config") }) {
		t.Fatalf("the snapshot is staged first: %#v", lines)
	}
	if !strings.Contains(fixture.executor.lastCommand().Purpose, "inspect legacy mbx") {
		t.Fatalf("a legacy private mbx ends the preparation after its link: %#v", lines)
	}
	contents, err := os.ReadFile(legacyBinary)
	requireNoError(t, err)
	if string(contents) != "legacy copied mbx executable" {
		t.Fatalf("legacy mbx = %q", contents)
	}
	snapshot := filepath.Join(fixture.helRoot, "mbx-config/config.toml")
	snapshotText, err := os.ReadFile(snapshot)
	requireNoError(t, err)
	if string(snapshotText) != hostMbxConfig {
		t.Fatalf("snapshot = %q", snapshotText)
	}
	if got := readLink(t, filepath.Join(fixture.home, ".config/mbx/config.toml")); got != snapshot {
		t.Fatalf("link = %q, want %q", got, snapshot)
	}
	if pathExists(filepath.Join(fixture.localRoot, "mbx")) {
		t.Fatal("the worker root holds a private mbx")
	}
	if pathExists(fixture.sharedCache) {
		t.Fatal("the shared cache was written")
	}
}

func TestARetainedSessionMovesOffItsInCacheLauncherWithNoSharedCacheFiles(t *testing.T) {
	requireLinux(t)
	fixture := newCachedSessionFixture(t, "retained-cache")
	// What an earlier release installed: marked launchers that run the copy in
	// the shared cache, and a policy file there.
	for _, name := range []string{"cargo", "mbx"} {
		launcher := filepath.Join(fixture.localRoot, "bin", name)
		requireNoError(t, os.WriteFile(launcher, []byte("#!/bin/sh\n# mjolnir-mbx-shim\nexec /cache/.mjolnir/bin/mbx \"$@\"\n"), 0o666))
		requireNoError(t, os.Chmod(launcher, 0o755))
	}

	controller := fixture.controller()
	requireNoError(t, controller.prepareBuildCacheLinks(&fixture.session, &fixture.backend, &fixture.launch, fixture.executor))

	requirePublishedMbx(t, fixture, hostMbxConfig)
}

func requirePublishedMbx(t *testing.T, fixture *cachedSessionFixture, want string) {
	t.Helper()
	privateMbx := filepath.Join(fixture.localRoot, "mbx")
	hostBinary, err := os.ReadFile(fixture.executor.hostMbx)
	requireNoError(t, err)
	requireFileText(t, privateMbx, string(hostBinary))
	info, err := os.Stat(privateMbx)
	requireNoError(t, err)
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("private mbx mode = %o", info.Mode().Perm())
	}
	for _, name := range []string{"cargo", "mbx"} {
		contents, err := os.ReadFile(filepath.Join(fixture.localRoot, "bin", name))
		requireNoError(t, err)
		launcher := string(contents)
		if !strings.Contains(launcher, "# mjolnir-mbx-shim") {
			t.Fatalf("%s", launcher)
		}
		if !strings.Contains(launcher, fmt.Sprintf("exec '%s' \"$@\"", privateMbx)) {
			t.Fatalf("%s", launcher)
		}
		if strings.Contains(launcher, ".mjolnir") {
			t.Fatalf("%s", launcher)
		}
	}
	snapshot := filepath.Join(fixture.helRoot, "mbx-config/config.toml")
	requireFileText(t, snapshot, want)
	// The container's own lookup and a late reviewer home both follow it.
	for _, link := range []string{
		filepath.Join(fixture.home, ".config/mbx/config.toml"),
		filepath.Join(fixture.reviewerRoot, "mbx/config.toml"),
	} {
		if got := readLink(t, link); got != snapshot {
			t.Fatalf("%s = %q, want %q", link, got, snapshot)
		}
		requireFileText(t, link, want)
	}
	if pathExists(fixture.sharedCache) {
		t.Fatal("nothing was written under the shared cache directory")
	}
	for _, dir := range []string{fixture.localRoot, filepath.Dir(snapshot)} {
		entries, err := os.ReadDir(dir)
		requireNoError(t, err)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".mbx.mj-") {
				t.Fatalf("private staging remains: %s", filepath.Join(dir, entry.Name()))
			}
		}
	}
}

func TestABorrowedChildAndItsParentShareOneContainerPolicySnapshot(t *testing.T) {
	requireLinux(t)
	const parentID = "0123456789abcdef0123456789abcdef"
	const childID = "fedcba9876543210fedcba9876543210"
	const newerConfig = "[gc]\nmax_total_size = '75GB'\n"
	for _, tc := range []struct {
		name           string
		live, borrower bool
	}{
		{"live_then_borrower", true, true},
		{"absent_then_borrower", false, true},
		{"absent_without_borrower", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := newCachedSessionFixture(t, parentID)
			controller := parent.controller()
			snapshot := filepath.Join(parent.helRoot, "mbx-config/config.toml")
			if tc.live {
				requireNoError(t, os.MkdirAll(filepath.Dir(snapshot), 0o700))
				requireNoError(t, os.WriteFile(snapshot, []byte(hostMbxConfig), 0o600))
			}
			prepared, err := workerlaunch.PrepareBuildCacheShim(&parent.session, &parent.backend, &parent.launch, parent.executor)
			requireNoError(t, err)
			if tc.live {
				requireFileText(t, snapshot, hostMbxConfig)
			} else if pathExists(snapshot) {
				t.Fatal("private preparation published the policy")
			}

			parent.executor.hostConfig = newerConfig
			want := hostMbxConfig
			childRoot := filepath.Join(parent.helRoot, "workers", childID)
			if tc.borrower {
				// The child runs in its parent's container and has its own worker root.
				child := parent.session
				child.ID = childID
				borrowed := parentID
				backend := parent.backend
				backend.BorrowedFrom = &borrowed

				requireNoError(t, os.MkdirAll(filepath.Join(childRoot, "bin"), 0o777))
				requireNoError(t, controller.prepareBuildCacheLinks(&child, &backend, &parent.launch, parent.executor))

				want = newerConfig
				requireFileText(t, snapshot, want)
			}

			prepared.Publish(parent.executor)
			prepared.Close()
			if notices := parent.executor.noticeText(); notices != "" {
				t.Fatalf("unexpected cache notice: %s", notices)
			}
			if tc.borrower {
				if pathExists(filepath.Join(childRoot, "mbx-config")) || pathExists(filepath.Join(parent.localRoot, "mbx-config")) {
					t.Fatal("no worker directory holds the snapshot")
				}
				if !pathExists(filepath.Join(childRoot, "mbx")) || !pathExists(filepath.Join(parent.localRoot, "mbx")) {
					t.Fatal("each worker root keeps its own mbx")
				}

				requireNoError(t, os.RemoveAll(childRoot))
			}
			requirePublishedMbx(t, parent, want)
		})
	}
}

func TestAnUnreadableHostPolicyTurnsTheCacheOffInsteadOfBlockingTheWorker(t *testing.T) {
	requireLinux(t)
	for _, scenario := range []struct {
		hostMbxPresent bool
		hostConfig     string
	}{
		{true, "token = \"hunter2\"\n["},
		{false, "["},
	} {
		fixture := newCachedSessionFixture(t, "unreadable-policy")
		fixture.executor.hostMbxPresent = scenario.hostMbxPresent
		fixture.executor.hostConfig = scenario.hostConfig
		// Launchers an earlier release left are removed, not kept.
		launcher := filepath.Join(fixture.localRoot, "bin/mbx")
		requireNoError(t, os.WriteFile(launcher, []byte("#!/bin/sh\n# mjolnir-mbx-shim\nexec /cache/mbx\n"), 0o666))
		requireNoError(t, os.Chmod(launcher, 0o755))

		controller := fixture.controller()
		if err := controller.prepareBuildCacheLinks(&fixture.session, &fixture.backend, &fixture.launch, fixture.executor); err != nil {
			t.Fatalf("the worker still starts: %v", err)
		}

		if pathExists(launcher) {
			t.Fatal("the marked launcher was removed")
		}
		if pathExists(filepath.Join(fixture.localRoot, "mbx")) {
			t.Fatal("a private mbx was installed")
		}
		notices := fixture.executor.noticeText()
		if !strings.Contains(notices, "build cache is unavailable") {
			t.Fatalf("%s", notices)
		}
		if strings.Contains(notices, "hunter2") {
			t.Fatalf("the notice quotes the config: %s", notices)
		}
	}
}

// Hard-won: #2177: the test checked for the restart before the detached stand-in worker had run.
func TestRecoveryPreservesLaunchConfigUntilAMatchingWorkerSourceIsAvailable(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_RECOVERY_BINARY_PAIR_TEST_CHILD"
	if !checkpointTestsInChild(t, child, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).
			Env("MJ_INSTANCE", "issue-1138-recovery").
			Env("MJ_WORKER_BINARY", filepath.Join(root, "not-built-yet"))
	}) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		directory := t.TempDir()
		sessionID := "0123456789abcdef0123456789abcdef"
		root := filepath.Join(directory, sessionID)
		requireNoError(t, os.Mkdir(root, 0o777))
		binary := filepath.Join(root, "hel")
		launch := filepath.Join(root, "launch.json")
		restarted := filepath.Join(root, "restarted")
		requireNoError(t, os.WriteFile(binary, []byte("old worker"), 0o666))
		requireNoError(t, os.WriteFile(launch, []byte("old launch schema"), 0o666))
		settings := []byte(`{"session_id":"fixture","harness":"claude","bridge_command":"/usr/bin/false","bridge_args":[],"environment":{},"cwd":"workspace","execution_policy":true}`)
		locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
		binaryRefresh, err := workerstaging.WorkerBinaryRefreshPlan(&locator, sessionID)
		requireNoError(t, err)
		plan := sessiontypes.WorkerRecoveryPlan{
			SourceTarget:  core.TargetLocatorLocalBare{WorkerRoot: root},
			LaunchLocator: locator,
			LaunchRoot:    root,
			LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("printf", []string{"dead\n"})),
			BinaryRefresh: binaryRefresh,
			LaunchRefresh: &sessiontypes.WorkerLaunchRefreshPlan{Settings: settings},
			Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
				Description: "restart test worker",
				Commands:    []core.CommandSpec{core.NewCommandSpec("touch", []string{restarted})},
			}),
		}
		record := store.CheckpointTestSession(sessionID)
		record.Target = plan.SourceTarget
		requireNoError(t, store.SaveSession(&record))
		_, err = sessionruntime.RecoverWorkerControlledPrepared(ctx, plan, false, &sessionID, core.ProcessExecutor{})
		if err == nil || !strings.Contains(err.Error(), "MJ_WORKER_BINARY is not a file") {
			t.Fatalf("%v", err)
		}
		requireFileText(t, binary, "old worker")
		requireFileText(t, launch, "old launch schema")
		if pathExists(restarted) {
			t.Fatal("the worker was restarted")
		}

		requireNoError(t, os.WriteFile(os.Getenv("MJ_WORKER_BINARY"), []byte("legacy worker"), 0o666))
		_, err = sessionruntime.RecoverWorkerControlledPrepared(ctx, plan, false, &sessionID, core.ProcessExecutor{})
		if err == nil || !strings.Contains(err.Error(), "missing worker build stamp") {
			t.Fatalf("%v", err)
		}
		requireFileText(t, binary, "old worker")
		requireFileText(t, launch, "old launch schema")
		if pathExists(restarted) {
			t.Fatal("the worker was restarted")
		}

		// The same recovery plan retries after the matching worker is installed;
		// no controller restart or replanning is needed.
		fake, err := os.ReadFile(core.FakeWorkerDispatcher())
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(os.Getenv("MJ_WORKER_BINARY"), fake, 0o755))
		requireNoError(t, os.WriteFile(filepath.Join(root, "hel.script"), []byte("[ \"$1 $2\" = \"worker run\" ] && touch "+core.PosixQuote(restarted)+"\n"), 0o755))
		executor := newFenceFixtureExecutor(t, core.ProcessExecutor{})
		_, err = sessionruntime.RecoverWorkerControlledPrepared(ctx, plan, false, &sessionID, executor)
		requireNoError(t, err)
		requireFileText(t, binary, string(fake))
		if !bytes.Equal(executor.settings, settings) {
			t.Fatal("published settings differ")
		}
		requireFileText(t, launch, "old launch schema")
		// Recovery starts the worker detached (`nohup ... &`) and does not
		// wait for it, so the stand-in may not have run yet.
		requireDetachedWorkerStarted(t, restarted)
	})
}

func requireFileText(t *testing.T, path string, want string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	requireNoError(t, err)
	if string(contents) != want {
		t.Fatalf("%s = %q, want %q", path, contents, want)
	}
}

// The credential sync pushes a rotated login into a local session's staged
// home as it does into a container session's. The launch configuration tells
// the worker which file of its staged home holds the login. The sync compares
// that file with the profile's, finds the profile's fresher, and the worker's
// install writes it into the file the harness reads.
//
// Hard-won: 7b4cb35: Kimi login sync wrote credentials at home root instead of credentials/kimi-code.json
func TestARotatedLoginReachesTheStagedHomeOfASessionOnThisMachine(t *testing.T) {
	skipLocalBareOnWindows(t)
	directory := t.TempDir()
	project := filepath.Join(directory, "project")
	requireNoError(t, os.MkdirAll(project, 0o777))
	for index, kind := range core.HarnessKindAll {
		// No grant ever reaches a staged home.
		if kind == core.HarnessKindRiver {
			continue
		}
		sessionID := fmt.Sprintf("%032x", index+1)
		base := filepath.Join(directory, kind.ID()+"-home")
		home := base
		if kind.NestedHome() {
			home = filepath.Join(base, kind.ProductLeaf())
		}
		profile := core.NewHarnessProfile(kind, home)
		canonical := profile.AuthenticationMarker()
		database := filepath.Join(home, ".data/opencode/opencode.db")
		if kind.KeepsLoginsInDatabase() {
			workerstaging.WriteOpencodeDatabase(database, "sk-generation-1")
		} else if _, hasKey := kind.APIKeyVariable(); !hasKey {
			requireNoError(t, os.MkdirAll(filepath.Dir(canonical), 0o777))
			requireNoError(t, os.WriteFile(canonical, workerstaging.LoginBytes(kind, 1), 0o666))
		}
		workerRoot := filepath.Join(directory, "workers", sessionID)
		locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
		session := store.CheckpointTestSession(sessionID)
		session.HarnessKind = kind
		session.LastProfile = kind.ID()
		session.TargetTemplateID = "localhost"
		session.ProjectDirectory = &project
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}

		runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		config := core.DefaultConfig()
		launch, _, targetHome, err := workerstaging.WorkerLaunchConfig(&session, &profile, nil, &locator, workerstaging.LaunchWorkspace{
			SessionID: sessionID,
		}, &runtimeSettings, &config)
		requireNoError(t, err)

		// The session runs from its own staged home, never the profile home,
		// and its harness is pointed there on every operating system.
		if launch.HarnessHome != targetHome {
			t.Fatalf("%v: harness home = %q, want %q", kind, launch.HarnessHome, targetHome)
		}
		if launch.HarnessHome == home {
			t.Fatalf("%v: the session runs from the profile home", kind)
		}
		if got := kind.HomeFromEnvironment(launch.Environment[kind.HomeEnv()]); got != launch.HarnessHome {
			t.Fatalf("%v: home from environment = %q, want %q", kind, got, launch.HarnessHome)
		}
		// Where the worker's credential endpoint reads and installs, which
		// must be the file the harness reads its login from.
		if launch.AuthenticationMarker == nil {
			t.Fatalf("%v: no authentication marker", kind)
		}
		endpoint := filepath.Join(launch.HarnessHome, *launch.AuthenticationMarker)
		if want := core.HarnessAuthenticationMarker(kind, launch.HarnessHome); endpoint != want {
			t.Fatalf("%v: endpoint = %q, want %q", kind, endpoint, want)
		}
		// Muse's staged root lies under the data directory; the rest of the
		// exchange is the same for it. DSH has no login to rotate: its key
		// comes from its environment.
		if _, hasKey := kind.APIKeyVariable(); hasKey {
			continue
		}
		// OpenCode's logins live in its database: the sync pushes its export
		// into the staged home, and never copies a session's back.
		if kind.KeepsLoginsInDatabase() {
			requireNoError(t, workerstaging.StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), launch.HarnessHome))
			workerstaging.WriteOpencodeDatabase(database, "sk-generation-2")
			export, err := accounts.ProfileLogins(&profile)
			requireNoError(t, err)
			profileCopy := core.CredentialSnapshotOf(kind, export)
			sessionCopy, _, err := core.ReadCredentialFile(kind, endpoint)
			requireNoError(t, err)
			push, pushed := sessionruntime.StoredLoginsPush(&profileCopy, export, &sessionCopy)
			if !pushed {
				t.Fatalf("%v: the rotated login is not pushed", kind)
			}
			requireNoError(t, core.WriteCredentialFile(kind, endpoint, push))
			written, err := os.ReadFile(endpoint)
			requireNoError(t, err)
			if string(written) != string(export) {
				t.Fatalf("%v: staged logins = %q, want %q", kind, written, export)
			}
			sessionCopy, _, err = core.ReadCredentialFile(kind, endpoint)
			requireNoError(t, err)
			if _, again := sessionruntime.StoredLoginsPush(&profileCopy, export, &sessionCopy); again {
				t.Fatalf("%v: a login already staged is pushed again", kind)
			}
			if pathExists(canonical) {
				t.Fatalf("%v: the profile home holds no copy", kind)
			}
			continue
		}
		requireNoError(t, workerstaging.StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), launch.HarnessHome))
		// #1490, #1874: a staged login never carries the refresh token the
		// daemon alone may spend; the profile's own file keeps it.
		if kind.CopiesOmitRefreshToken() {
			contents, err := os.ReadFile(endpoint)
			requireNoError(t, err)
			if core.CredentialHoldsRefreshToken(kind, contents) {
				t.Fatalf("%v: the staged login carries a refresh token: %s", kind, contents)
			}
			requireFileText(t, endpoint, string(core.CredentialCopyForHarness(kind, workerstaging.LoginBytes(kind, 1))))
			requireFileText(t, canonical, string(workerstaging.LoginBytes(kind, 1)))
		}

		// The profile's login rotates while the session runs.
		requireNoError(t, os.WriteFile(canonical, workerstaging.LoginBytes(kind, 2), 0o666))
		profileCopy, profileBytes, err := core.ReadCredentialFile(kind, canonical)
		requireNoError(t, err)
		sessionCopy, _, err := core.ReadCredentialFile(kind, endpoint)
		requireNoError(t, err)
		if kind == core.HarnessKindCopilot {
			// Copilot's token carries no expiry or refresh to order two copies
			// by, so neither overwrites the other: a running session keeps the
			// login it started with, and a new login reaches new sessions only.
			if action := core.Reconcile(&profileCopy, &sessionCopy); action != core.SyncActionNone {
				t.Fatalf("%v: action = %v", kind, action)
			}
			continue
		}
		if action := core.Reconcile(&profileCopy, &sessionCopy); action != core.SyncActionPush {
			t.Fatalf("%v: action = %v", kind, action)
		}
		requireNoError(t, core.WriteCredentialFile(kind, endpoint, profileBytes))

		requireFileText(t, core.HarnessAuthenticationMarker(kind, launch.HarnessHome), string(workerstaging.LoginBytes(kind, 2)))
		requireFileText(t, canonical, string(workerstaging.LoginBytes(kind, 2)))
	}
}

func TestLaunchingWhereTheRoleCannotApplyAnnouncesWhy(t *testing.T) {
	home := t.TempDir()
	const id = "0123456789abcdef0123456789abcdef"
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
	profile.Environment.Insert("CLAUDE_CODE_USE_BEDROCK", "1")
	profile.AWS = &core.AwsRoleConfig{RoleARN: "arn:aws:iam::123456789012:role/mj-bedrock"}
	config := core.DefaultConfig()
	config.Profiles["bedrock"] = profile
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	session := store.CheckpointTestSession(id)
	session.LastProfile = "bedrock"
	session.TargetTemplateID = "localhost"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(fmt.Sprintf("/home/me/.local/share/hel/workers/%s", id))}
	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	controller := Controller{Config: config, State: state}

	notice, present, err := controller.awsRoleNotice(id)
	requireNoError(t, err)
	if !present {
		t.Fatal("the role cannot apply to this session and the person is not told")
	}

	if !strings.Contains(notice, "[profiles.bedrock.aws] has no effect on this session") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "raw local sessions read the host's own AWS files") {
		t.Fatalf("%s", notice)
	}
	// Nothing is minted or synced for a session the role cannot apply to.
	source, err := controller.awsCredentialSource(id)
	requireNoError(t, err)
	if source != nil {
		t.Fatalf("a credential source = %+v", source)
	}
}

func TestWorkerStagingAwsProfileIsPublishedOnlyOnActivation(t *testing.T) {
	const marker = "MJ_TEST_AWS_ACTIVATION"
	if !checkpointTestsInChild(t, marker, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	const bedrock, mantle = "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_MANTLE"
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	// The config has changed to Mantle, but the running worker still uses Bedrock.
	profile.Environment.Insert(mantle, "1")
	profile.Environment.Insert("AWS_PROFILE", "source")
	profile.AWS = &core.AwsRoleConfig{RoleARN: "arn:aws:iam::123456789012:role/mj-bedrock"}
	config := core.DefaultConfig()
	config.Profiles["claude"] = profile
	config.Targets["docker"] = core.TargetTemplateLocalDocker{}

	for i, tc := range []struct {
		outcome                   string
		restage                   bool
		wantProfile, wantProvider string
	}{
		{"abort", false, "source", bedrock},
		{"abort", true, "source", bedrock},
		{"restart", false, "source", mantle},
		{"connect", false, "source", mantle},
		{"connect", true, "destination", mantle},
	} {
		id := fmt.Sprintf("%032x", i+1)
		record := store.CheckpointTestSession(id)
		target := core.TargetLocatorLocalDocker{ContainerID: id}
		record.Target = target
		record.TargetTemplateID = "docker"
		record.HarnessKind = core.HarnessKindClaude
		record.LastProfile = "claude"
		record.StagedAwsProfile = new("source")
		record.LaunchedAwsProvider = new(bedrock)
		requireNoError(t, store.SaveSession(&record))
		state, err := store.LoadState()
		requireNoError(t, err)
		controller := Controller{Config: config, State: state}
		check := func(stage, wantProfile, wantProvider string) {
			t.Helper()
			reloaded, err := store.LoadState()
			requireNoError(t, err)
			scheme, _ := core.ClaudeAWSProvider(wantProvider)
			for view, sessions := range map[string]*core.StateState{"live": &controller.State, "reloaded": &reloaded} {
				session := sessions.Sessions.GetShared(id)
				if session == nil || session.StagedAwsProfile == nil || *session.StagedAwsProfile != wantProfile || session.LaunchedAwsProvider == nil || *session.LaunchedAwsProvider != wantProvider {
					t.Fatalf("%s %s %s: expected staged profile %q and launched provider %q", tc.outcome, stage, view, wantProfile, wantProvider)
				}
				source, _, err := workerlaunch.AwsCredentialSyncSource(&config, sessions, id)
				requireNoError(t, err)
				if source == nil || !source.Mints || source.Role == nil || source.Role.SessionPolicy == nil {
					t.Fatalf("%s %s %s: missing AWS role policy in %+v", tc.outcome, stage, view, source)
				}
				if got := source.Environment["AWS_PROFILE"]; got != wantProfile || *source.Role.SessionPolicy != scheme.DefaultPolicy {
					t.Fatalf("%s %s %s: AWS_PROFILE=%q policy=%s, want %q and %s default", tc.outcome, stage, view, got, *source.Role.SessionPolicy, wantProfile, wantProvider)
				}
			}
		}
		var staged **string
		if tc.restage {
			staged = new(new("destination"))
		}
		err = store.WorkerTestScope(ctx, id, func(ctx context.Context) error {
			owner, err := store.Require(ctx, id)
			if err != nil {
				return err
			}
			if err := owner.BeginRestart(ctx, target, ""); err != nil {
				return err
			}
			if err := store.AdvanceWorkerRestart(ctx, id, owner.OperationID(), store.WorkerRestartPhaseSwapping); err != nil {
				return err
			}
			if err := store.RecordWorkerRestartAWS(ctx, id, owner.OperationID(), staged, mantle); err != nil {
				return err
			}
			check("before activation", "source", bedrock)
			switch tc.outcome {
			case "connect":
				if err := controller.MarkWorkerConnected(ctx, id, new("new-native")); err != nil {
					return err
				}
				check("connected", tc.wantProfile, tc.wantProvider)
			case "restart":
				return controller.activateWorkerRestart(ctx, id, owner.OperationID(), &core.RelayOperationalState{NativeSessionID: new("destination-thread")}, nil)
			}
			return store.FinishWorkerRestart(ctx, id, owner.OperationID())
		})
		requireNoError(t, err)
		check("finished", tc.wantProfile, tc.wantProvider)
	}
}
