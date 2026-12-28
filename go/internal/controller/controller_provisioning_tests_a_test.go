// Port of the tests of mj-controller/src/controller/provisioning/tests.rs, lines 168-1116.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type launchFixtureExecutor struct {
	*ctlTestExecutor
	record worker.LaunchRecord
	steps  []string
}

func (e *launchFixtureExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	args := command.Args
	if slices.Contains(args, "finish-cutover") {
		e.steps = append(e.steps, "settle")
		return core.CommandOutput{Stdout: []byte(worker.LaunchPublished)}, nil
	}
	if slices.Contains(args, "build-id") {
		e.steps = append(e.steps, "build")
		return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
	}
	if slices.Contains(args, "read-launch") {
		e.steps = append(e.steps, "read")
		body, _ := json.Marshal(e.record)
		return core.CommandOutput{Stdout: body}, nil
	}
	if command.Purpose == "start detached Mjolnir worker" {
		e.steps = append(e.steps, "start")
	}
	return e.ctlTestExecutor.Execute(command)
}
func (e *launchFixtureExecutor) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	args := command.Args
	if !slices.Contains(args, "publish-launch") {
		return e.ctlTestExecutor.Execute(command)
	}
	e.steps = append(e.steps, "publish")
	for i, arg := range args {
		if arg == "--operation-id" && i+1 < len(args) {
			e.record = worker.LaunchRecord{Revision: 1, OperationID: args[i+1], State: worker.LaunchPending, BuildID: core.WorkerBuildID(), BootInputs: "/boot"}
		}
	}
	return core.CommandOutput{Stdout: []byte("published")}, nil
}

func (e *launchFixtureExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

// provAArgsContainPair is `args.windows(2).any(|pair| pair == [first, second])`.
func provAArgsContainPair(args []string, first string, second string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == first && args[index+1] == second {
			return true
		}
	}
	return false
}

// Hard-won: d64ca35d9: cross-target Move provisioned from the session's old checkpoint after capturing a new snapshot.
func TestMoveProvisioningUsesTheCapturedManifestWithoutASessionCheckpoint(t *testing.T) {
	const marker = "MJ_TEST_MOVE_PROVISION_MANIFEST"
	if !checkpointTestsInChild(t, marker, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_INSTANCE", "move-provision-manifest").
			Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).
			IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	checkpointMetadata := WriteNetworkCheckpointArchive(t.TempDir(), provisionedSession, 0)
	verified, err := checkpoint.VerifyArchiveStreaming(checkpointMetadata.ArchivePath)
	requireNoError(t, err)
	manifest := verified.Manifest
	session := store.CheckpointTestSession(provisionedSession)
	session.State = core.SessionStateProvisioning
	session.TargetTemplateID = "docker"
	session.LastProfile = "codex"
	session.Target = nil
	session.Checkpoint = nil
	config := sshDockerRegistrationConfig(t)
	requireNoError(t, config.Save())
	requireNoError(t, store.SaveSession(&session))
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	state.Sessions.Insert(session.ID, session)
	controller := &Controller{Config: config, State: state}

	executor := provRecordingExecutorFailing("verify SSH connectivity")
	err = store.WorkerTestScopeAsync(context.Background(), provisionedSession, func(ctx context.Context) error {
		return controller.provisionSessionWithFailureDisposition(
			ctx,
			provisionedSession,
			executor,
			nil,
			provisioningFailureDispositionPreserve,
			repositorySeedRestore{value: &manifest},
		)
	})
	if err == nil {
		t.Fatal("provisioning against an unreachable SSH host succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "SSH connectivity test failed") {
		t.Fatalf("%s", alternateErrorText(err))
	}
}

// dockerDesktopExecutor answers the Docker platform query as Docker Desktop
// and the host filesystem probe as ext4, which alone would keep the overlay.
func dockerDesktopExecutor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		var stdout string
		switch {
		case command.Program == "docker":
			stdout = "Docker Desktop 4.40.0 (187762)\n"
		case command.Program == "ssh" && command.Purpose == "identify the SSH Docker host and daemon platform":
			if !strings.Contains(command.Args[len(command.Args)-1], "uname -s") {
				panic(fmt.Sprintf("assertion failed: %q does not contain \"uname -s\"", command.Args[len(command.Args)-1]))
			}
			stdout = "Darwin\n"
		case command.Program == "ssh" && command.Purpose == "validate remote directory":
			stdout = ""
		default:
			panic(fmt.Sprintf("unexpected command %s", command.Program))
		}
		return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}, nil
	}}
}

// Hard-won: 3921dfb5: Docker Desktop did not preserve attachment access modes or report the read-only mount
func TestDockerDesktopAttachmentsAreMountedReadOnlyAndReported(t *testing.T) {
	docker := &core.TargetsTargetTemplate{
		Kind: core.TargetsTargetTemplateLocalDocker,
		Container: &core.TargetsContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			BuildCache:       nil,
			Image:            "ubuntu:24.04",
			PullPolicy:       core.ImagePullPolicyAuto,
			ExtraRunArgs:     []string{},
			WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{},
		},
	}
	mounts := []core.AdditionalMount{
		{Source: "/Users/dev/project", Destination: "/mnt/project", Access: core.MountAccessCow},
		{Source: "/Users/dev/scratch", Destination: "/mnt/scratch", Access: core.MountAccessRw},
	}

	notices := enforceOverlayCapableMounts(docker, mounts, dockerDesktopExecutor())

	if mounts[0].Access != core.MountAccessRo {
		t.Fatalf("mounts[0].Access = %q", mounts[0].Access)
	}
	if mounts[1].Access != core.MountAccessRw {
		t.Fatalf("mounts[1].Access = %q", mounts[1].Access)
	}
	if len(notices) != 1 {
		t.Fatalf("%q", notices)
	}
	if !strings.HasPrefix(notices[0].English(), "Mounted /Users/dev/project read-only: Docker runs in a VM") {
		t.Fatalf("%q", notices)
	}
}

func TestMacContainerAttachmentsAgreeInMountEditorAndLaunchPlan(t *testing.T) {
	source := t.TempDir()
	config := sshDockerRegistrationConfig(t)
	docker, ok := config.Targets["docker"].(core.TargetTemplateSshDocker)
	if !ok {
		t.Fatalf("the docker target is %T", config.Targets["docker"])
	}
	config.Targets["local-apple"] = core.TargetTemplateAppleContainer{ContainerTemplate: docker.ContainerTemplate}
	config.Targets["remote-apple"] = core.TargetTemplateSshAppleContainer{SSH: docker.SSH, ContainerTemplate: docker.ContainerTemplate}
	controller := &Controller{Config: config, State: core.NewStateState()}
	executor := dockerDesktopExecutor()
	for _, entry := range []struct{ id, expected string }{
		{"docker", "Docker runs in a VM"},
		{"local-apple", "Apple container does not support copy-on-write directory overlays"},
		{"remote-apple", "Apple container does not support copy-on-write directory overlays"},
	} {
		id, expected := entry.id, entry.expected
		reason, found, err := controller.ValidateMountSource(id, source, executor)
		requireNoError(t, err)
		if !found {
			t.Fatalf("%s: the editor should explain why it disables copy-on-write", id)
		}
		if !strings.HasPrefix(reason, expected) {
			t.Fatalf("%s: %s", id, reason)
		}

		mounts := []core.AdditionalMount{
			{Source: source, Destination: "/mnt/project", Access: core.MountAccessCow},
			{Source: source, Destination: "/mnt/scratch", Access: core.MountAccessRw},
		}
		target, err := backendTarget(controller.Config.Targets[id], nil, containerOverrides{})
		requireNoError(t, err)
		notices := enforceOverlayCapableMounts(&target, mounts, executor)
		if len(notices) != 1 {
			t.Fatalf("%s: %q", id, notices)
		}
		if !strings.Contains(notices[0].English(), reason) {
			t.Fatalf("%s: %q", id, notices)
		}
		if mounts[0].Access != core.MountAccessRo {
			t.Fatalf("%s: mounts[0].Access = %q", id, mounts[0].Access)
		}
		if mounts[1].Access != core.MountAccessRw {
			t.Fatalf("%s: mounts[1].Access = %q", id, mounts[1].Access)
		}
	}
}

// A directory attached for a container target does not hold up a launch on a
// Nitro target, whose host may not have it: nothing there reads it, and the
// launch reports leaving it out.
func TestNitroAcceptsAttachedDirectoriesItLeavesOut(t *testing.T) {
	config := sshDockerRegistrationConfig(t)
	docker, ok := config.Targets["docker"].(core.TargetTemplateSshDocker)
	if !ok {
		t.Fatalf("the docker target is %T", config.Targets["docker"])
	}
	config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: docker.SSH, ContainerTemplate: docker.ContainerTemplate}
	controller := &Controller{Config: config, State: core.NewStateState()}
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, fmt.Errorf("unexpected command %s", command.Program)
	}}
	reason, found, err := controller.ValidateMountSource("nitro", "/opt/cache", executor)
	if err != nil || found {
		t.Fatalf("reason %q (%t), error %v", reason, found, err)
	}

	target, err := backendTarget(config.Targets["nitro"], nil, containerOverrides{})
	requireNoError(t, err)
	mounts := []core.AdditionalMount{{Source: "/opt/cache", Destination: "/mnt/cache", Access: core.MountAccessRo}}
	notices := dropNitroHostDirectories(&target, &mounts)
	if len(mounts) != 0 || len(notices) != 1 || !strings.Contains(notices[0].English(), "/opt/cache") {
		t.Fatalf("mounts %v, notices %q", mounts, notices)
	}
}

func TestASourceThatCannotOverlayIsMountedReadOnlyAndReported(t *testing.T) {
	skipWhereLocalPodmanSourcesAreNotProbed(t)
	executor := probeExecutorAnswering("nfs")
	mounts := []core.AdditionalMount{{Source: "/nfs/share", Destination: "/mnt/share", Access: core.MountAccessCow}}

	notices := enforceOverlayCapableMounts(podmanTarget(), mounts, executor)

	if mounts[0].Access != core.MountAccessRo {
		t.Fatalf("mounts[0].Access = %q", mounts[0].Access)
	}
	if len(notices) != 1 {
		t.Fatalf("%q", notices)
	}
	if !strings.Contains(notices[0].English(), "Mounted /nfs/share read-only: the overlay is unreliable on nfs (network filesystem)") {
		t.Fatalf("%q", notices)
	}
	bundle := probeBundle()
	plan, err := targets.ProvisionPlan(podmanTarget(), "0123456789abcdef0123456789abcdef", "test-instance", &bundle, mounts, nil)
	requireNoError(t, err)
	if !provAArgsContainPair(plan.Commands[0].Args, "--volume", "/nfs/share:/mnt/share:ro") {
		t.Fatalf("%v", plan.Commands[0].Args)
	}
}

// skipWhereLocalPodmanSourcesAreNotProbed skips a test of the filesystem probe
// for this computer's own Podman, which a Windows computer does not run.
func skipWhereLocalPodmanSourcesAreNotProbed(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("this computer's Podman sources are Windows folders, which are not probed")
	}
}

func TestAProbeThatCannotAnswerKeepsTheOverlayAndSaysSo(t *testing.T) {
	skipWhereLocalPodmanSourcesAreNotProbed(t)
	executor := probeExecutorFailing("stat: cannot read file system information")
	mounts := []core.AdditionalMount{{Source: "/host/cache", Destination: "/mnt/cache", Access: core.MountAccessCow}}

	notices := enforceOverlayCapableMounts(podmanTarget(), mounts, executor)

	if mounts[0].Access != core.MountAccessCow {
		t.Fatalf("mounts[0].Access = %q", mounts[0].Access)
	}
	if len(notices) != 1 {
		t.Fatalf("%q", notices)
	}
	if !strings.Contains(notices[0].English(), "keep the copy-on-write overlay") || !strings.Contains(notices[0].English(), "cannot read file system information") {
		t.Fatalf("%q", notices)
	}
	bundle := probeBundle()
	plan, err := targets.ProvisionPlan(podmanTarget(), "0123456789abcdef0123456789abcdef", "test-instance", &bundle, mounts, nil)
	requireNoError(t, err)
	if !provAArgsContainPair(plan.Commands[0].Args, "--volume", "/host/cache:/mnt/cache:O") {
		t.Fatalf("%v", plan.Commands[0].Args)
	}
}

func TestPodmanSessionRunsAsRootWithoutImageUserProbingOrKeepId(t *testing.T) {
	target := podmanTargetWithImage("ghcr.io/example/root-session:1")
	bundle := probeBundle()
	plan, err := targets.ProvisionPlan(target, "0123456789abcdef0123456789abcdef", "test-instance", &bundle, nil, nil)
	requireNoError(t, err)
	runArgs := plan.Commands[0].Args
	if !provAArgsContainPair(runArgs, "--user", "0:0") {
		t.Fatalf("%v", runArgs)
	}
	if !provAArgsContainPair(runArgs, "--env", "HOME=/home/hel") {
		t.Fatalf("%v", runArgs)
	}
	for _, argument := range runArgs {
		if strings.HasPrefix(argument, "--userns") {
			t.Fatalf("%v", runArgs)
		}
	}
}

func TestCredentialFreeContainerCreationOmitsRuntimeTokenEnvironment(t *testing.T) {
	environment := map[string]string{
		"GH_TOKEN":            "runtime-secret",
		"GITHUB_TOKEN":        "runtime-secret",
		"GH_ENTERPRISE_TOKEN": "runtime-secret",
		"NON_SECRET_SETTING":  "keep",
	}
	encoded, err := json.Marshal(map[string]any{
		"kind":        "local-podman",
		"image":       "test-image",
		"environment": environment,
	})
	requireNoError(t, err)
	template, err := core.UnmarshalTargetTemplateJSON(encoded)
	requireNoError(t, err)
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.NoGithubCredentials = true
	target, err := backendTarget(template, nil, containerOverridesForSession(&session))
	requireNoError(t, err)
	name, err := core.ResourceName(session.ID)
	requireNoError(t, err)
	bundle := probeBundle()
	plan, err := targets.ProvisionPlanNamed(
		&target,
		session.ID,
		"test-instance",
		&bundle,
		nil,
		nil,
		name,
		targets.ProvisionOptions{GithubToken: core.FixedGithubToken(ctlStr("checkout-secret"))},
	)
	requireNoError(t, err)
	runArgs := plan.Commands[0].Args
	for _, argument := range runArgs {
		if strings.Contains(argument, "runtime-secret") {
			t.Fatalf("%v", runArgs)
		}
	}
	kept := false
	for _, argument := range runArgs {
		kept = kept || argument == "NON_SECRET_SETTING=keep"
	}
	if !kept {
		t.Fatalf("%v", runArgs)
	}
	for index := range plan.Commands {
		command := &plan.Commands[index]
		input, present := command.SensitiveStdin()
		if strings.HasPrefix(command.Purpose, "clone ") {
			if !present || string(input) != "checkout-secret\n" {
				t.Fatalf("%s: input = %q (present %v)", command.Purpose, input, present)
			}
		} else if present {
			t.Fatalf("%s: input = %q", command.Purpose, input)
		}
	}
	if strings.Contains(fmt.Sprintf("%+v", plan), "checkout-secret") || strings.Contains(fmt.Sprintf("%#v", plan), "checkout-secret") {
		t.Fatalf("%+v", plan)
	}
}

// tokenPlacementExecutor models a Linux SSH host and records where each
// command's sensitive standard input went.
type tokenPlacementExecutor struct {
	core.CommandExecutorDefaults
	mu       sync.Mutex
	commands []recordedCommand
}

type recordedCommand struct {
	purpose string
	args    string
	stdin   string
	hasIn   bool
	creates bool
}

func (e *tokenPlacementExecutor) record(command *core.CommandSpec) {
	input, present := command.SensitiveStdin()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commands = append(e.commands, recordedCommand{command.Purpose, strings.Join(command.Args, " "), string(input), present, command.CreatesTarget})
}

func (e *tokenPlacementExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e *tokenPlacementExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *tokenPlacementExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *tokenPlacementExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *tokenPlacementExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *tokenPlacementExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *tokenPlacementExecutor) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e *tokenPlacementExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.record(command)
	stdout := []byte{}
	switch command.Purpose {
	case "check negotiated profile receiver support":
		return core.CommandOutput{Status: 127}, nil // Host without Perl uses tar.
	case "probe mount source filesystem":
		stdout = []byte("ext4\next4\n")
	case "inspect worker launch state":
		return core.CommandOutput{Status: 1, Stdout: []byte("absent\n")}, nil
	case "detect build cache host platform and home":
		stdout = targets.SSHPodmanProbeFixture([]targets.ProbeFixture{{Name: "platform", Stdout: "Linux x86_64"}, {Name: "home", Stdout: "/home/agent"}})
	case "detect target platform":
		stdout = []byte("Linux x86_64\n")
	}
	return core.CommandOutput{Stdout: stdout, Stderr: []byte{}}, nil
}

func provisionBundleForTokenTest(t *testing.T, target, url string, noGithubCredentials bool, source core.GithubTokenSource) (*tokenPlacementExecutor, repositorySetup, error) {
	t.Helper()
	config := sshDockerRegistrationConfig(t)
	docker := config.Targets["docker"].(core.TargetTemplateSshDocker)
	docker.ContainerTemplate.BuildCache = &core.TargetBuildCache{Enabled: new(false)}
	config.Targets["docker"] = docker
	config.Targets["bare"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "builder"}, Permissions: core.PermissionModeYolo, WorkspacePrefix: "/srv"}
	bundle := config.Bundles["project"]
	bundle.Repositories[0].Github = &url
	config.Bundles["project"] = bundle
	requireNoError(t, config.Save())
	controller := &Controller{Config: config, State: core.NewStateState()}
	options := launchOptions([]core.AdditionalMount{})
	options.NoGithubCredentials = noGithubCredentials
	sessionID, err := controller.RegisterSessionWithResources("codex", "project", "docker", "token placement", options)
	requireNoError(t, err)
	// New bare sessions require a directory at registration. Exercise the
	// provisioner with an existing bundle placed on a bare destination.
	if target == "bare" {
		record := controller.State.Sessions.GetMut(sessionID)
		record.TargetTemplateID = target
		record.TargetRuntime = nil
		requireNoError(t, store.SaveSession(record))
	}
	executor := &tokenPlacementExecutor{}
	var setup repositorySetup
	err = store.WorkerTestScopeAsync(t.Context(), sessionID, func(ctx context.Context) error {
		var err error
		setup, err = controller.provisionSessionTargetWithFailureDisposition(
			ctx, sessionID, executor, source, provisioningFailureDispositionDiscard,
			repositorySeedConfiguredBundle{}, false, func() bool { return false })
		return err
	})
	if err != nil {
		record, loadErr := store.LoadSessionRecord(sessionID)
		requireNoError(t, loadErr)
		if record == nil || record.State != core.SessionStateError || record.Target != nil {
			t.Fatalf("failed create did not roll back: %v, record=%+v", err, record)
		}
	}
	return executor, setup, err
}

// The daemon looks the token up once for a create that clones from GitHub.
// A credential-free session gets it only as the clone's standard input
// (over HTTPS, whatever the origin's spelling) and its container gets no
// GH_TOKEN; a credentialed session's container gets GH_TOKEN as an
// environment secret and its clones carry no token.
func TestAGithubBundleCreateLooksTheTokenUpOnceAndPlacesItByCredentialPolicy(t *testing.T) {
	const marker = "MJ_TEST_GITHUB_BUNDLE_TOKEN_PLACEMENT"
	if !checkpointTestsInChild(t, marker, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).
			Env("MJ_INSTANCE", "github-token-placement").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher())
	}) {
		return
	}
	installIsolatedWriter(t)
	const token = "checkout-secret"
	for _, noGithubCredentials := range []bool{true, false} {
		lookups := 0
		executor, setup, err := provisionBundleForTokenTest(t, "docker", "git@github.com:owner/project.git", noGithubCredentials, core.GithubTokenSource(func() (*string, error) {
			lookups++
			return ctlStr(token), nil
		}).Once())
		requireNoError(t, err)
		if lookups != 1 {
			t.Fatalf("no_github_credentials=%v: %d token lookups, want 1", noGithubCredentials, lookups)
		}
		executed := append([]recordedCommand(nil), executor.commands...)
		var all []recordedCommand
		all = append(all, executed...)
		for index := range setup.plan.Commands {
			command := &setup.plan.Commands[index]
			input, present := command.SensitiveStdin()
			all = append(all, recordedCommand{command.Purpose, strings.Join(command.Args, " "), string(input), present, command.CreatesTarget})
		}
		clones, creates := 0, 0
		for _, command := range all {
			if strings.Contains(command.args, token) {
				t.Fatalf("no_github_credentials=%v: the token is on the command line of %q", noGithubCredentials, command.purpose)
			}
			if strings.HasPrefix(command.purpose, "clone ") {
				clones++
				if !strings.Contains(command.args, "https://github.com/owner/project.git") {
					t.Fatalf("no_github_credentials=%v: %q does not clone over HTTPS: %s", noGithubCredentials, command.purpose, command.args)
				}
				if got, want := command.hasIn && command.stdin == token+"\n", noGithubCredentials; got != want {
					t.Fatalf("no_github_credentials=%v: %q stdin = %q (present %v)", noGithubCredentials, command.purpose, command.stdin, command.hasIn)
				}
				continue
			}
			if strings.Contains(command.args, "'--env' 'GH_TOKEN'") {
				if noGithubCredentials || !command.creates {
					t.Fatalf("unexpected GH_TOKEN on %q", command.purpose)
				}
				creates++
				if got, want := command.hasIn && command.stdin == token+"\n", !noGithubCredentials; got != want {
					t.Fatalf("no_github_credentials=%v: container GH_TOKEN secret = %q (present %v)", noGithubCredentials, command.stdin, command.hasIn)
				}
			} else if command.hasIn {
				t.Fatalf("no_github_credentials=%v: %q has unexpected sensitive input", noGithubCredentials, command.purpose)
			}
		}
		if clones == 0 {
			t.Fatalf("no_github_credentials=%v: no clone ran or was planned: %+v", noGithubCredentials, all)
		}
		if want := !noGithubCredentials; (creates == 1) != want {
			t.Fatalf("no_github_credentials=%v: %d container commands inherit GH_TOKEN", noGithubCredentials, creates)
		}
	}
}

// A failed lookup must roll back the reservation without an anonymous clone.
// Host Git and non-GitHub clones need no token unless the container inherits it.
func TestAGithubBundleCreateLooksUpCredentialsOnlyWhenNeeded(t *testing.T) {
	const marker = "MJ_TEST_GITHUB_BUNDLE_TOKEN_LOOKUP_FAILURE"
	if !checkpointTestsInChild(t, marker, func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).
			Env("MJ_INSTANCE", "github-token-failure").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher())
	}) {
		return
	}
	installIsolatedWriter(t)
	const github = "https://github.com/owner/project.git"
	const other = "https://example.org/owner/project.git"
	for _, tc := range []struct {
		name, target, url         string
		noCredentials, needsToken bool
	}{
		{"bare outside GitHub", "bare", other, false, false},
		{"bare clone outside GitHub", "bare", other, true, false},
		{"container clone outside GitHub", "docker", other, true, false},
		{"bare host Git", "bare", github, false, false},
		{"bare GitHub clone", "bare", github, true, true},
		{"container GitHub clone", "docker", github, true, true},
		{"container environment", "docker", other, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups := 0
			executor, _, err := provisionBundleForTokenTest(t, tc.target, tc.url, tc.noCredentials, func() (*string, error) {
				lookups++
				return nil, errors.New("credential provider unavailable")
			})
			if !tc.needsToken {
				if err != nil || lookups != 0 {
					t.Fatalf("create returned %v after %d lookups", err, lookups)
				}
				return
			}
			if err == nil || !strings.Contains(alternateErrorText(err), "resolve GitHub credentials for session: credential provider unavailable") || lookups != 1 {
				t.Fatalf("create returned %v after %d lookups", err, lookups)
			}
			for _, command := range executor.commands {
				if command.creates || strings.HasPrefix(command.purpose, "clone ") {
					t.Fatalf("created target after failed lookup: %q", command.purpose)
				}
			}
		})
	}
}

func TestResumeGithubTokenFailure(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_RESUME_TOKEN_FAILURE", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root).Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher())
	}) {
		return
	}
	installIsolatedWriter(t)
	config := sshDockerRegistrationConfig(t)
	config.Github.SessionTokenPath = ctlStr(t.TempDir())
	session := store.CheckpointTestSession(failedSessionID)
	session.State = core.SessionStateStopped
	session.Target = nil
	session.TargetTemplateID = "docker"
	archive := WriteNetworkCheckpointArchive(t.TempDir(), session.ID, 0)
	session.Checkpoint = &archive
	c := preflightController(config, session)
	requireNoError(t, store.SaveState(&c.State))
	accepted := false
	err := store.WorkerTestScopeAsync(t.Context(), session.ID, func(ctx context.Context) error {
		options := store.SessionResumeOptions{MachineFingerprint: strings.Repeat("a", 64)}
		_, err := c.ResumeSessionControlledWithRepositoryPreflightAndAdmission(ctx, session.ID, "codex", "docker", options, nil, &tokenPlacementExecutor{}, func() {
			accepted = true
			record, err := store.LoadSessionRecord(session.ID)
			if err != nil {
				t.Errorf("load accepted session: %v", err)
			} else if record == nil || record.TargetRuntime == nil || record.TargetRuntime.MachineFingerprint != options.MachineFingerprint {
				t.Error("accepted SSH placement lost its admitted machine fingerprint")
			}
		})
		return err
	})
	if !accepted {
		t.Fatalf("resume failed before acceptance: %v", err)
	}
	if err == nil || !strings.Contains(alternateErrorText(err), "resolve GitHub credentials for session: read [github] session_token_path") {
		t.Fatalf("resume error = %v", err)
	}
}

const sshDockerFailureChild = "MJ_TEST_SSH_DOCKER_FAILURE_CHILD"

func TestStaleWorkerFailsBeforeAnyContainerIsCreated(t *testing.T) {
	const marker = "MJ_STALE_WORKER_PROVISION_CHILD"
	if !checkpointTestsInChild(t, marker, func(test *targets.IsolatedTest, root string) {
		worker := filepath.Join(root, "stale-worker")
		requireNoError(t, os.WriteFile(worker, []byte("legacy worker without a build stamp"), 0o666))
		test.IsolatedStore(root).
			Env("MJ_INSTANCE", "issue-1138-provision").
			Env("MJ_WORKER_BINARY", worker)
	}) {
		return
	}
	installIsolatedWriter(t)
	config := sshDockerRegistrationConfig(t)
	requireNoError(t, config.Save())
	controller := &Controller{Config: config, State: core.NewStateState()}
	options := launchOptions([]core.AdditionalMount{})
	options.NotificationsIgnored = true
	session, err := controller.RegisterSessionWithResources("codex", "project", "docker", "stale worker", options)
	requireNoError(t, err)
	if !controller.State.Sessions.Index(session).NotificationsIgnored {
		t.Fatal("the registered session does not ignore notifications")
	}
	executor := provRecordingExecutorFailing("no target command should run")
	err = store.WorkerTestScopeAsync(context.Background(), session, func(ctx context.Context) error {
		return controller.provisionSessionWithFailureDisposition(
			ctx,
			session,
			executor,
			nil,
			provisioningFailureDispositionDiscard,
			repositorySeedConfiguredBundle{},
		)
	})
	if err == nil {
		t.Fatal("provisioning with a stale worker succeeded")
	}
	detail := alternateErrorText(err)
	if !strings.Contains(detail, "stale-worker") || !strings.Contains(detail, "missing worker build stamp") {
		t.Fatalf("%s", detail)
	}
	if !strings.Contains(detail, core.WorkerBuildID()) {
		t.Fatalf("%s", detail)
	}
	if recorded := executor.recorded(); len(recorded) != 0 {
		t.Fatalf("%v", recorded)
	}
	if controller.State.Sessions.Index(session).Target != nil {
		t.Fatal("the session has a target")
	}
}

func TestFailedSshDockerPreflightRetainsDurableErrorRecord(t *testing.T) {
	if !checkpointTestsInChild(t, sshDockerFailureChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).
			Env("MJ_DATA_DIR", root).
			Env("MJ_CONFIG_DIR", root)
	}) {
		return
	}
	installIsolatedWriter(t)
	config := sshDockerRegistrationConfig(t)
	requireNoError(t, config.Save())
	controller := &Controller{Config: config, State: core.NewStateState()}
	sessionID, err := controller.RegisterSessionWithResources("codex", "project", "docker", "failed image", launchOptions([]core.AdditionalMount{}))
	requireNoError(t, err)
	loaded, err := store.LoadState()
	requireNoError(t, err)
	if !loaded.Sessions.ContainsKey(sessionID) {
		t.Fatal("the registered session is not stored")
	}

	executor := provRecordingExecutorFailing("verify SSH connectivity")
	err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.provisionSessionWithFailureDisposition(
			ctx,
			sessionID,
			executor,
			nil,
			provisioningFailureDispositionDiscard,
			repositorySeedConfiguredBundle{},
		)
	})
	if err == nil {
		t.Fatal("provisioning against an unreachable SSH host succeeded")
	}
	reported := alternateErrorText(err)
	if !strings.Contains(reported, "SSH connectivity test failed") {
		t.Fatalf("%s", reported)
	}
	preflightRan := false
	for _, argv := range executor.recorded() {
		if len(argv) > 0 && argv[0] == "ssh" && argv[len(argv)-1] == "'true'" {
			preflightRan = true
		}
	}
	if !preflightRan {
		t.Fatalf("the fake preflight did not run: %v", executor.recorded())
	}
	retained := controller.State.Sessions.Index(sessionID)
	if retained.State != core.SessionStateError {
		t.Fatalf("state = %q", retained.State)
	}
	if retained.Target != nil {
		t.Fatalf("target = %v", retained.Target)
	}

	reloaded, err := ControllerLoad()
	requireNoError(t, err)
	retained = reloaded.State.Sessions.Index(sessionID)
	if retained.State != core.SessionStateError {
		t.Fatalf("reloaded state = %q", retained.State)
	}
	if retained.Target != nil {
		t.Fatalf("reloaded target = %v", retained.Target)
	}
	if retained.LastError == nil {
		t.Fatal("the reloaded record has no last error")
	}
}

// A sub-agent create has no waiter, so a failure that happens before the
// first command has to land in the child's own record.
func TestSubagentPlacementFailureKeepsUnverifiableCleanupPending(t *testing.T) {
	if !checkpointTestsInChild(t, sshDockerFailureChild, func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_DATA_DIR", root).Env("MJ_CONFIG_DIR", root)
	}) {
		return
	}
	installIsolatedWriter(t)
	// The shape `register_subagent` produced before borrowing was
	// recorded: the parent's container with no owner, which no child can
	// verify.
	containerID, err := core.ResourceName(provisionedSession)
	requireNoError(t, err)
	controller, childID := startupCleanupFixtureOn(t, false, func(string) core.TargetLocator {
		return core.TargetLocatorSshDocker{Host: "builder", ContainerID: containerID, BorrowedFrom: nil}
	})
	record := controller.State.Sessions.GetMut(childID)
	record.State = core.SessionStateProvisioning
	record.TargetTemplateID = "docker"
	requireNoError(t, store.SaveLifecycleSession(record))

	executor := provRecordingExecutorSucceeding()
	err = store.WorkerTestScopeAsync(context.Background(), childID, func(ctx context.Context) error {
		return controller.RunCreate(ctx, childID, executor, false, false, func() error { return nil }, func() bool { return false })
	})
	if err == nil {
		t.Fatal("the create succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "refusing cleanup: container locator") {
		t.Fatalf("unexpected error: %s", alternateErrorText(err))
	}
	if recorded := executor.recorded(); len(recorded) != 0 {
		t.Fatalf("placement failed, so nothing should have run: %v", recorded)
	}

	reloaded, err := ControllerLoad()
	requireNoError(t, err)
	for _, record := range []core.SessionRecord{
		*controller.State.Sessions.Index(childID),
		*reloaded.State.Sessions.Index(childID),
	} {
		if record.State != core.SessionStateStartupCleanup {
			t.Fatalf("state = %q", record.State)
		}
		if record.LastError == nil || !strings.HasPrefix(*record.LastError, "sub-agent startup failed:") {
			t.Fatalf("unexpected durable error: %v", record.LastError)
		}
	}
}

func TestStartupCleanupNotifiesOnceAcrossRetries(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_STARTUP_CLEANUP_NOTICE", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	containerID, err := core.ResourceName(provisionedSession)
	requireNoError(t, err)
	controller, childID := startupCleanupFixtureOn(t, false, func(id string) core.TargetLocator {
		var owner *string
		if id != provisionedSession {
			owner = ctlStr(provisionedSession)
		}
		return core.TargetLocatorSshDocker{Host: "builder", ContainerID: containerID, BorrowedFrom: owner}
	})
	controller.Config.Targets["podman"] = controller.Config.Targets["docker"]
	requireNoError(t, controller.Config.Save())
	cleanup := func(executor core.CommandExecutor) error {
		return store.WorkerTestScope(t.Context(), childID, func(ctx context.Context) error {
			return controller.CleanupFailedStartupControlled(ctx, childID, executor, nil)
		})
	}
	checkNotice := func() {
		t.Helper()
		notices, err := store.LoadSessionNotices(childID)
		requireNoError(t, err)
		if len(notices) != 1 || notices[0].Text != "Cleanup after the failed launch did not finish. Mjolnir will retry it automatically." {
			t.Fatalf("expected one automatic cleanup notice, got %+v", notices)
		}
	}
	for range 2 {
		if err := cleanup(provRecordingExecutorFailing("stop Mjolnir worker daemon")); err == nil {
			t.Fatal("a failed stop finished the startup")
		}
		checkNotice()
		reloaded, err := ControllerLoad()
		requireNoError(t, err)
		controller = &reloaded
	}
	requireNoError(t, cleanup(provRecordingExecutorSucceeding()))
	checkNotice()
}

// A child that fails to stop owns its live slot across reopening the store.
func TestFailedStartupCleanupRetainsCapacityAndResumesWithoutRelaunching(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_TEST_PENDING_STARTUP_CLEANUP", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	controller, childID := startupCleanupFixture(t, false)
	stop := provRecordingExecutorFailing("stop Mjolnir worker daemon")
	err := store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
		return controller.CleanupFailedStartupControlled(ctx, childID, stop, nil)
	})
	if err == nil {
		t.Fatal("a failed stop finished the startup")
	}
	if commands := stop.recorded(); len(commands) != 1 {
		t.Fatalf("a failed stop must not reinstall or relaunch anything: %v", commands)
	}
	recovered, err := ControllerLoad()
	requireNoError(t, err)
	child := recovered.State.Sessions.Index(childID)
	if child.State != core.SessionStateStartupCleanup {
		t.Fatalf("state = %q", child.State)
	}
	if child.Archived {
		t.Fatal("the child is archived")
	}
	if child.LastError == nil || !strings.Contains(*child.LastError, "fixture launch failed") {
		t.Fatalf("last error = %v", child.LastError)
	}
	if sessionruntime.SessionTargetIsPollable(child) {
		t.Fatal("a child awaiting startup cleanup is pollable")
	}
	if err := recovered.ensureSubagentSlotAvailable(provisionedSession, core.SubagentKindWorker, nil); err == nil {
		t.Fatal("the failed child does not hold its slot")
	}
	cleanup := &durableStateAtCleanup{sessionID: childID}
	requireNoError(t, store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
		return recovered.CleanupFailedStartupControlled(ctx, childID, cleanup, nil)
	}))
	for _, seen := range cleanup.observed() {
		if seen.state != core.SessionStateStartupCleanup {
			t.Fatalf("the store said %q during cleanup", seen.state)
		}
	}
	reloaded, err := ControllerLoad()
	requireNoError(t, err)
	child = reloaded.State.Sessions.Index(childID)
	if child.State != core.SessionStateError {
		t.Fatalf("state = %q", child.State)
	}
	if !child.Archived {
		t.Fatal("the child is not archived")
	}
	requireNoError(t, reloaded.ensureSubagentSlotAvailable(provisionedSession, core.SubagentKindWorker, nil))
	usage, err := store.LoadUsageTree(provisionedSession)
	requireNoError(t, err)
	if usage == nil {
		t.Fatal("the parent has no usage tree")
	}
	if len(usage.Sessions) != 2 {
		t.Fatalf("usage tree sessions = %d", len(usage.Sessions))
	}
}

// Hard-won: #1876: a borrowed child's retry was refused because attempt 1's restart intent outlived the worker the retry cleanup stopped
func TestBorrowedRetryCleanupRetiresAttemptOneRestartIntent(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_TEST_BORROWED_RETRY_INTENT", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	controller, childID := subagentStartupFixture(t, core.SessionStateProvisioning, false, localBareFixtureTarget, core.LatchRelaySession)
	target := controller.State.Sessions.Index(childID).Target
	var mu sync.Mutex
	var purposes []string
	executor := &launchFixtureExecutor{ctlTestExecutor: &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		mu.Lock()
		purposes = append(purposes, command.Purpose)
		mu.Unlock()
		return core.CommandOutput{Status: 0}, nil
	}}}
	recorded := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(purposes)
	}
	resetRecorded := func() {
		mu.Lock()
		purposes = nil
		mu.Unlock()
	}
	err := store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
		owner, err := store.Require(ctx, childID)
		if err != nil {
			return err
		}
		backend, workerRoot, err := controller.workerPlacement(ctx, childID)
		if err != nil {
			return err
		}
		// Attempt 1's durable sequence, under the create's one permit:
		// the intent reaches AwaitingReadiness before the worker launches.
		if err := owner.BeginRestart(ctx, target, ""); err != nil {
			return err
		}
		if err := owner.MarkBootPublished(owner.BootID()); err != nil {
			return err
		}
		if err := store.AdvanceWorkerRestart(ctx, childID, owner.OperationID(), store.WorkerRestartPhaseSwapping); err != nil {
			return err
		}
		if err := store.AdvanceWorkerRestart(ctx, childID, owner.OperationID(), store.WorkerRestartPhaseAwaitingReadiness); err != nil {
			return err
		}
		if intent, err := store.LoadWorkerRestart(childID); err != nil || intent == nil {
			t.Fatalf("attempt 1 left no restart intent: intent=%v err=%v", intent, err)
		}
		// Control: with attempt 1's intent left in place, a same-permit
		// launch on the child's real placement is refused before any
		// command runs.
		resetRecorded()
		err = workerstaging.StartWorkerDurablyWithAwsProfile(ctx, owner, target, executor, &backend, workerRoot, &core.GithubConfig{}, nil, []byte(`{}`))
		if err == nil || !strings.Contains(err.Error(), "worker replacement has already launched") {
			t.Fatalf("launch with attempt 1's intent left = %v, want the duplicate-launch refusal", err)
		}
		if len(recorded()) != 0 {
			t.Fatalf("the refused launch ran commands first: %q", recorded())
		}
		if err := controller.resetInterruptedCreate(ctx, childID, false, executor); err != nil {
			return err
		}
		intent, err := store.LoadWorkerRestart(childID)
		if err != nil {
			return err
		}
		if intent != nil {
			t.Fatal("retry cleanup left attempt 1's restart intent behind")
		}
		resetRecorded()
		if err := os.MkdirAll(workerRoot, 0700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(workerRoot, "hel"), nil, 0700); err != nil {
			return err
		}
		stagedInstallLatchRelayProxy(t, workerRoot, t.TempDir())
		err = controller.RunCreate(ctx, childID, executor, false, false, func() error { return nil }, func() bool { return false })
		if err != nil {
			t.Fatalf("retry create: %v (purposes=%q)", err, recorded())
		}
		if !slices.Contains(recorded(), "start detached Mjolnir worker") {
			t.Fatalf("attempt 2 never issued the launch command: %q", recorded())
		}
		wantSteps := []string{"build", "read", "publish", "read", "settle", "read", "start"}
		matched := 0
		for _, step := range executor.steps {
			if matched < len(wantSteps) && step == wantSteps[matched] {
				matched++
			}
		}
		if matched != len(wantSteps) {
			t.Fatalf("launch ordering = %q, want subsequence %q", executor.steps, wantSteps)
		}
		if want := owner.OperationID() + ".2"; owner.BootID() != want || executor.record.OperationID != want {
			t.Fatalf("retry boot=%q published=%q, want %q", owner.BootID(), executor.record.OperationID, want)
		}
		intent, err = store.LoadWorkerRestart(childID)
		if err != nil || intent != nil {
			t.Fatalf("retry left restart intent: %+v %v", intent, err)
		}
		if err := owner.FinishRestart(ctx); err != nil {
			t.Fatalf("finish absent intent: %v", err)
		}
		if err := store.BeginWorkerRestart(ctx, childID, &store.WorkerRestartIntent{OperationID: "other-boot", Target: target}); err != nil {
			return err
		}
		if err := owner.FinishRestart(ctx); err != nil {
			return err
		}
		intent, err = store.LoadWorkerRestart(childID)
		if err != nil || intent == nil || intent.OperationID != "other-boot" {
			t.Fatalf("different boot was retired: %+v %v", intent, err)
		}
		if err := store.FinishWorkerRestart(ctx, childID, "other-boot"); err != nil {
			return err
		}
		return nil
	})
	requireNoError(t, err)
}

// The cleanup between a child's two start attempts can fail or be stopped by
// daemon shutdown. The create must stay unfinished then, or the next daemon
// archives a child whose second attempt never ran.
func TestAStoppedCleanupBetweenStartAttemptsLeavesTheCreateUnfinished(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_TEST_STOPPED_RETRY_CLEANUP", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	controller, childID := subagentStartupFixture(t, core.SessionStateProvisioning, false, localBareFixtureTarget)
	intents, err := store.LoadSessionCreateIntents()
	requireNoError(t, err)
	if len(intents) != 1 || intents[0].SessionID != childID {
		t.Fatalf("intents = %+v, want the child's", intents)
	}
	unfinished := func(when string) {
		t.Helper()
		record, err := store.LoadSessionRecord(childID)
		requireNoError(t, err)
		if record.State != core.SessionStateProvisioning || record.Archived {
			t.Fatalf("%s: state = %q, archived = %v", when, record.State, record.Archived)
		}
		after, err := store.LoadSessionCreateIntents()
		requireNoError(t, err)
		if !slices.Equal(after, intents) {
			t.Fatalf("%s: intents = %+v, want %+v", when, after, intents)
		}
	}
	reset := func(executor core.CommandExecutor) error {
		return store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
			return controller.resetInterruptedCreate(ctx, childID, false, executor)
		})
	}
	observed := 0
	stopped := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		observed++
		unfinished("during the cleanup")
		return core.CommandOutput{}, core.OperationCancelled("operation cancelled")
	}}
	if err := reset(stopped); err == nil {
		t.Fatal("a stopped cleanup reset the create")
	}
	if observed == 0 {
		t.Fatal("the cleanup ran no command")
	}
	unfinished("after the stopped cleanup")
	requireNoError(t, reset(provRecordingExecutorSucceeding()))
	unfinished("after the finished cleanup")
}

func TestBorrowedRetryCleanupStopsAndRemovesRoots(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_TEST_BORROWED_RETRY_ROOTS_REMOVAL", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	controller, childID := subagentStartupFixture(t, core.SessionStateProvisioning, false, localBareFixtureTarget)
	var mu sync.Mutex
	var purposes []string
	var commands []string
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		mu.Lock()
		purposes = append(purposes, command.Purpose)
		commands = append(commands, strings.Join(append([]string{command.Program}, command.Args...), " "))
		mu.Unlock()
		return core.CommandOutput{Status: 0}, nil
	}}
	recorded := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(purposes)
	}
	recordedCommands := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(commands, "\n")
	}
	// Between attempts the cleanup stops the worker and removes its
	// private roots outright, so nothing of the stopped attempt (its
	// profile home included) overlays the retry's staging.
	assertStopThenRemove := func(what string) {
		recordedPurposes := recorded()
		stop := slices.Index(recordedPurposes, "stop Mjolnir worker daemon")
		remove := slices.Index(recordedPurposes, "remove a stopped borrowed-target sub-agent's private worker state")
		if stop < 0 || remove < 0 || stop > remove {
			t.Fatalf("%s did not stop then remove the private roots: %q", what, recordedPurposes)
		}
		if !strings.Contains(recordedCommands(), "rm -rf --") {
			t.Fatalf("%s did not rm -rf the roots:\n%s", what, recordedCommands())
		}
	}
	requireNoError(t, store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
		return controller.resetInterruptedCreate(ctx, childID, false, executor)
	}))
	assertStopThenRemove("retry cleanup")
	// Terminal cleanup still reclaims the roots (#1602).
	record := controller.State.Sessions.GetMut(childID)
	record.State = core.SessionStateStartupCleanup
	requireNoError(t, store.SaveLifecycleSession(record))
	mu.Lock()
	purposes = nil
	commands = nil
	mu.Unlock()
	requireNoError(t, store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
		return controller.CleanupFailedStartupControlled(ctx, childID, executor, nil)
	}))
	assertStopThenRemove("terminal cleanup")
}

// cancelledLaunch is an executor whose launch a person cancelled: only
// commands that stop for daemon shutdown alone still run.
func cancelledLaunch() *ctlTestExecutor {
	return &ctlTestExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.IsShutdownOnly() {
				return core.CommandOutput{}, nil
			}
			return core.CommandOutput{}, errors.New("operation cancelled")
		},
		cancelled: func() bool { return true },
	}
}

func TestACancelledChildLaunchStillStopsItsWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_TEST_CANCELLED_CHILD_CLEANUP", func(test *targets.IsolatedTest, root string) {
		test.Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	controller, childID := startupCleanupFixture(t, false)
	record := controller.State.Sessions.GetMut(childID)
	record.State = core.SessionStateProvisioning
	requireNoError(t, store.SaveLifecycleSession(record))
	// A launch the daemon's shutdown stopped is not a failure: the record and
	// the worker stay as they are for the next daemon (create intent).
	err := store.WorkerTestScopeAsync(context.Background(), childID, func(ctx context.Context) error {
		return controller.RunCreate(ctx, childID, cancelledLaunch(), false, false, func() error { return nil }, func() bool { return true })
	})
	if err == nil {
		t.Fatal("a launch the daemon's shutdown stopped succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "the Mjolnir daemon stopped during this launch") {
		t.Fatalf("%s", alternateErrorText(err))
	}
	loaded, err := ControllerLoad()
	requireNoError(t, err)
	if state := loaded.State.Sessions.Index(childID).State; state != core.SessionStateProvisioning {
		t.Fatalf("state = %q", state)
	}
	// A launch cancelled by anything else fails, and its cleanup still runs.
	err = store.WorkerTestScopeAsync(context.Background(), childID, func(ctx context.Context) error {
		return controller.RunCreate(ctx, childID, cancelledLaunch(), false, false, func() error { return nil }, func() bool { return false })
	})
	if err == nil {
		t.Fatal("a cancelled launch succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "operation cancelled") {
		t.Fatalf("%s", alternateErrorText(err))
	}
	reloaded, err := ControllerLoad()
	requireNoError(t, err)
	failed := reloaded.State.Sessions.Index(childID)
	if failed.State != core.SessionStateError {
		t.Fatalf("the launch cancellation stopped the cleanup: %+v", *failed)
	}
	if !failed.Archived {
		t.Fatalf("the child is not archived: %+v", *failed)
	}
	if failed.LastError == nil {
		t.Fatal("the child has no last error")
	}
	if !strings.HasPrefix(*failed.LastError, "sub-agent startup failed: operation cancelled") {
		t.Fatalf("%s", *failed.LastError)
	}
	requireNoError(t, reloaded.ensureSubagentSlotAvailable(provisionedSession, core.SubagentKindWorker, nil))
}

func TestFailedOwnedChildStartupRetiresItsEnvironmentAndKeepsTheRelation(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_TEST_OWNED_CHILD_CLEANUP", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	controller, childID := startupCleanupFixture(t, true)
	stop := provRecordingExecutorSucceeding()
	requireNoError(t, store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
		return controller.CleanupFailedStartupControlled(ctx, childID, stop, nil)
	}))
	durable, err := ControllerLoad()
	requireNoError(t, err)
	child := durable.State.Sessions.Index(childID)
	if child.State != core.SessionStateError {
		t.Fatalf("state = %q", child.State)
	}
	if !child.Archived || child.Target != nil {
		t.Fatalf("archived = %v, target = %v", child.Archived, child.Target)
	}
	if child.LastError == nil || !strings.Contains(*child.LastError, "fixture launch failed") {
		t.Fatalf("last error = %v", child.LastError)
	}
	if parent := durable.State.Subagents.Index(childID).ParentSessionID; parent != provisionedSession {
		t.Fatalf("parent = %q", parent)
	}
	environment, err := store.SessionEnvironment(childID)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("the child has no environment")
	}
	if environment.Phase != store.EnvironmentPhaseReclaimed {
		t.Fatalf("phase = %q", environment.Phase)
	}
	if durable.State.Sessions.Index(provisionedSession).Target == nil {
		t.Fatal("the parent lost its target")
	}
}

func startupCleanupFixture(t *testing.T, ownsEnvironment bool) (*Controller, string) {
	t.Helper()
	return startupCleanupFixtureOn(t, ownsEnvironment, localBareFixtureTarget)
}

func localBareFixtureTarget(id string) core.TargetLocator {
	return core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(core.CurrentDataLayout().Root(), id)}
}

// A parent and its failed child, each placed by `target`. A local bare
// worker root is a POSIX path a Windows controller cannot record, so a test
// that must run there places the sessions in a container.
func startupCleanupFixtureOn(t *testing.T, ownsEnvironment bool, target func(id string) core.TargetLocator, childIDs ...string) (*Controller, string) {
	t.Helper()
	return subagentStartupFixture(t, core.SessionStateStartupCleanup, ownsEnvironment, target, childIDs...)
}

// A parent and its child, registered in `childState`: `Provisioning` gives the
// child the create intent of an unfinished start.
func subagentStartupFixture(t *testing.T, childState core.SessionState, ownsEnvironment bool, target func(id string) core.TargetLocator, childIDs ...string) (*Controller, string) {
	t.Helper()
	config := sshDockerRegistrationConfig(t)
	config.Targets["podman"] = core.TargetTemplateLocalBare{}
	config.Subagents.MaxConcurrent = 1
	requireNoError(t, config.Save())
	root := core.CurrentDataLayout().Root()
	parent := store.CheckpointTestSession(provisionedSession)
	parent.ProjectDirectory = &root
	parent.Target = target(provisionedSession)
	requireNoError(t, store.SaveSession(&parent))
	childID := "fedcba9876543210fedcba9876543210"
	if len(childIDs) > 0 {
		childID = childIDs[0]
	}
	child := store.CheckpointTestSession(childID)
	child.State = childState
	if childState == core.SessionStateStartupCleanup {
		child.LastError = ctlStr("fixture launch failed")
	}
	child.ProjectDirectory = &root
	child.Target = target(childID)
	requireNoError(t, store.RegisterSubagentWithStartup(
		&child,
		&core.SubagentRecord{
			TaskType:         nil,
			SpawnWorktree:    nil,
			ResumeWithParent: false,
			Kind:             core.SubagentKindWorker,
			ReviewerLaunch:   nil,
			ChildSessionID:   childID,
			ParentSessionID:  provisionedSession,
			TaskName:         "failed child",
			ProfileID:        "codex",
			Model:            nil,
			Effort:           nil,
			WorkingDirectory: "",
			InitialPrompt:    "inspect",
			RequestKey:       "cleanup-test",
			CreatedAt:        now(),
			NoticedTurn:      nil,
			ReportedFinish:   nil,
			HandbackTool:     true,
			Orchestrator:     false,
		},
		[]store.StartupDelivery{},
		nil,
		nil,
		ownsEnvironment,
	))
	state, err := store.LoadState()
	requireNoError(t, err)
	return &Controller{Config: config, State: state}, childID
}

// The advice for a rejected key points at the layer that supplies it: the
// profile's own entry wins over the target's, as in a launch (#2649).
func TestALaunchFailureNamesTheLayerThatSuppliesTheRejectedKey(t *testing.T) {
	t.Setenv("MINIMAX_API_KEY", "")
	bedrock, vertex := map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}, map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"}
	// A target entry under this name is a reference to a variable nobody sets.
	const unresolved = "MJ_TEST_UNSET_REFERENCE"
	t.Setenv(unresolved, "")
	if err := os.Unsetenv(unresolved); err != nil {
		t.Fatal(err)
	}
	targetEnvironment := func(values map[string]string) core.Environment {
		sources := map[string]core.EnvironmentValue{}
		for name, value := range values {
			sources[name] = core.EnvironmentValueLiteral{Value: value}
		}
		if _, ok := values[unresolved]; ok {
			sources[unresolved] = core.EnvironmentValueFromEnv{Value: unresolved}
		}
		return core.EnvironmentFromSources(sources)
	}
	for _, tc := range []struct {
		name            string
		kind            core.HarnessKind
		profile, target map[string]string
		want            string
	}{
		{"the target", core.HarnessKindMcode, nil, map[string]string{"MINIMAX_API_KEY": "s3cret-target"}, "Update MINIMAX_API_KEY in the target's environment in Settings > Runtimes"},
		{"the profile", core.HarnessKindMcode, map[string]string{"MINIMAX_API_KEY": "s3cret-profile"}, map[string]string{"MINIMAX_API_KEY": "s3cret-target"}, "Update MINIMAX_API_KEY in Settings > Agent Profiles > mcode"},
		{"a provider the target selects", core.HarnessKindClaude, nil, vertex, "The target's environment selects Google Vertex AI. Refresh the Google Vertex AI credentials where the session runs"},
		{"a provider the target selects over the profile's", core.HarnessKindClaude, vertex, map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"}, "The target's environment selects Microsoft Foundry. Refresh the Microsoft Foundry credentials where the session runs"},
		{"a provider the profile selects over the target's", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"}, vertex, "Refresh the Microsoft Foundry credentials used by the profile"},
		{"the provider both select", core.HarnessKindClaude, vertex, vertex, "Refresh the Google Vertex AI credentials used by the profile"},
		{"a provider the profile selects", core.HarnessKindClaude, vertex, nil, "Refresh the Google Vertex AI credentials used by the profile"},
		{"Mantle the target selects", core.HarnessKindClaude, nil, map[string]string{"CLAUDE_CODE_USE_MANTLE": "1"}, "The target's environment selects Amazon Bedrock (Mantle)"},
		{"Claude Platform key in the target", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", "ANTHROPIC_AWS_WORKSPACE_ID": "workspace"}, map[string]string{"ANTHROPIC_AWS_API_KEY": "s3cret-target"}, "Update ANTHROPIC_AWS_API_KEY in the target's environment"},
		{"Mantle auth skipped despite key", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_MANTLE": "1", "AWS_BEARER_TOKEN_BEDROCK": "s3cret-profile"}, map[string]string{"CLAUDE_CODE_SKIP_MANTLE_AUTH": "1"}, "Check CLAUDE_CODE_SKIP_MANTLE_AUTH in the target's environment"},
		{"Bedrock the target selects", core.HarnessKindClaude, nil, bedrock, "The target's environment selects Amazon Bedrock. Refresh the AWS credentials where the session runs"},
		{"a Bedrock key in the target", core.HarnessKindClaude, nil, map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_BEARER_TOKEN_BEDROCK": "s3cret-target"}, "Update AWS_BEARER_TOKEN_BEDROCK in the target's environment in Settings > Runtimes"},
		{"AWS variables in the target", core.HarnessKindClaude, bedrock, map[string]string{"AWS_PROFILE": "box"}, "Mjolnir forwards no AWS credentials to it. Refresh the AWS credentials that the profile's or the target's environment gives the session"},
		{"an AWS profile in both", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_PROFILE": "work"}, map[string]string{"AWS_PROFILE": "box"}, "Mjolnir forwards no AWS credentials to it. Refresh the AWS credentials that the profile's or the target's environment gives the session"},
		{"a target whose environment cannot be read", core.HarnessKindMcode, nil, map[string]string{"MINIMAX_API_KEY": "s3cret-target", unresolved: ""}, "Update MINIMAX_API_KEY in Settings > Agent Profiles > mcode > Environment variables, or in the target's environment in Settings > Runtimes"},
		{"Bedrock the profile selects", core.HarnessKindClaude, bedrock, nil, "Refresh the AWS credentials used by the profile"},
		// Claude Code 2.1.354 sends ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN,
		// both when both are set, and CLAUDE_CODE_OAUTH_TOKEN only when neither
		// is (#2864).
		{"a Claude key beside an OAuth token", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "s3cret-profile"}, map[string]string{"ANTHROPIC_API_KEY": "s3cret-target"}, "starting profile mcode. If the launch uses ANTHROPIC_API_KEY, refresh it in the target's environment in Settings > Runtimes. For a stored login"},
		{"a Claude key and auth token", core.HarnessKindClaude, map[string]string{"ANTHROPIC_API_KEY": "s3cret-profile", "CLAUDE_CODE_OAUTH_TOKEN": "s3cret-profile"}, map[string]string{"ANTHROPIC_AUTH_TOKEN": "s3cret-target"}, "starting profile mcode. If the launch uses ANTHROPIC_API_KEY, refresh it in Settings > Agent Profiles > mcode > Environment variables. If the launch uses ANTHROPIC_AUTH_TOKEN, refresh it in the target's environment in Settings > Runtimes. For a stored login"},
		{"a Claude gateway beside a key", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_GATEWAY": "1", "ANTHROPIC_BASE_URL": "https://gateway.example", "ANTHROPIC_API_KEY": "s3cret-profile"}, map[string]string{"ANTHROPIC_AUTH_TOKEN": "s3cret-target"}, "starting profile mcode. If the launch uses ANTHROPIC_AUTH_TOKEN, refresh it in the target's environment in Settings > Runtimes. For a stored login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := core.NewHarnessProfile(tc.kind, t.TempDir())
			profile.Environment = core.EnvironmentFromMap(tc.profile)
			config := core.DefaultConfig()
			config.Profiles = map[string]core.HarnessProfile{"mcode": profile}
			config.Targets = map[string]core.TargetTemplate{"box": core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{
				Image: "example.test/dev:1", Environment: targetEnvironment(tc.target)}}}
			session := &core.SessionRecord{LastProfile: "mcode", HarnessKind: profile.Kind, TargetTemplateID: "box"}
			got := launchFailureText(&config, session, "create ACP session: 401 authentication_error", "retry the launch")
			if !strings.Contains(got, tc.want) || strings.Contains(got, "s3cret") {
				t.Fatalf("%s", got)
			}
		})
	}
}

// A key that Mjolnir found for the profile, rather than one an entry of its
// `environment` spells, is changed where Mjolnir found it: the environment
// Mjolnir started with, DSH's own credentials, or Vibe's sign-in. DSH's and
// Vibe's keys outrank the profile's entry and Mjolnir's environment outranks
// the target's, as in a launch. An entry of the profile's or the target's
// environment that refers to a variable or a secret is changed there.
// Values written `env:NAME` and `secret:NAME` stand for such references.
func TestALaunchFailureNamesWhereMjolnirFoundTheRejectedKey(t *testing.T) {
	secrets := map[string]string{"PROXY_SECRET": "s3cret-secret", "TARGET_SECRET": "s3cret-secret"}
	environment := func(values map[string]string) core.Environment {
		sources := map[string]core.EnvironmentValue{}
		for name, value := range values {
			if variable, ok := strings.CutPrefix(value, "env:"); ok {
				sources[name] = core.EnvironmentValueFromEnv{Value: variable}
			} else if secret, ok := strings.CutPrefix(value, "secret:"); ok {
				sources[name] = core.EnvironmentValueFromSecret{Value: secret}
			} else {
				sources[name] = core.EnvironmentValueLiteral{Value: value}
			}
		}
		return core.EnvironmentFromSources(sources)
	}
	const codexConfig = "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'MY_KEY'\n"
	const dshStore = "version: 1\nrefs:\n  DEEPSEEK_API_KEY: s3cret-dsh\n"
	for _, tc := range []struct {
		name             string
		kind             core.HarnessKind
		files            map[string]string
		process, profile map[string]string
		target           map[string]string
		want             string
	}{
		{"an inherited key", core.HarnessKindMcode, nil, map[string]string{"MINIMAX_API_KEY": "s3cret-process"}, nil, map[string]string{"MINIMAX_API_KEY": "s3cret-target"},
			"Update MINIMAX_API_KEY in the environment Mjolnir started with and run `mj daemon restart`. Then retry the launch."},
		{"a Codex env_key", core.HarnessKindCodex, map[string]string{"config.toml": codexConfig}, map[string]string{"MY_KEY": "s3cret-process"}, nil, nil,
			"Update MY_KEY in the environment Mjolnir started with and run `mj daemon restart`. Then retry the launch."},
		{"a key saved in DSH", core.HarnessKindDsh, map[string]string{".credentials.yaml": dshStore}, map[string]string{"DEEPSEEK_API_KEY": "s3cret-process"}, map[string]string{"DEEPSEEK_API_KEY": "s3cret-profile"}, nil,
			"Update DEEPSEEK_API_KEY in DSH's Models settings for its home, HOME. Then retry the launch."},
		{"DSH's exported key", core.HarnessKindDsh, map[string]string{".env": "DEEPSEEK_API_KEY=s3cret-dotenv\n"}, map[string]string{"DEEPSEEK_API_KEY": "s3cret-process"}, map[string]string{"DEEPSEEK_API_KEY": "s3cret-profile"}, nil,
			"Update DEEPSEEK_API_KEY in the environment Mjolnir started with and run `mj daemon restart`. Then retry the launch."},
		{"DSH's .env", core.HarnessKindDsh, map[string]string{".env": "DEEPSEEK_API_KEY=s3cret-dotenv\n"}, nil, map[string]string{"DEEPSEEK_API_KEY": "s3cret-profile"}, nil,
			"Update DEEPSEEK_API_KEY in the .env file in DSH's home, HOME. Then retry the launch."},
		{"a Vibe sign-in", core.HarnessKindVibe, map[string]string{"mjolnir-api-key": "s3cret-sign-in"}, nil, map[string]string{"MISTRAL_API_KEY": "s3cret-profile"}, nil,
			"Update MISTRAL_API_KEY by running `mj login --profile p`. Then retry the launch."},
		{"a Vibe profile's entry", core.HarnessKindVibe, nil, map[string]string{"MISTRAL_API_KEY": "s3cret-process"}, map[string]string{"MISTRAL_API_KEY": "s3cret-profile"}, nil,
			"Update MISTRAL_API_KEY in Settings > Agent Profiles > p > Environment variables. Then retry the launch."},
		{"a profile entry read from Mjolnir's environment", core.HarnessKindMcode, nil, map[string]string{"PROXY_KEY": "s3cret-process"}, map[string]string{"MINIMAX_API_KEY": "env:PROXY_KEY"}, nil,
			"Update PROXY_KEY in the environment Mjolnir started with and run `mj daemon restart`. Then retry the launch."},
		{"a profile entry naming a secret", core.HarnessKindMcode, nil, nil, map[string]string{"MINIMAX_API_KEY": "secret:PROXY_SECRET"}, nil,
			"Update secret PROXY_SECRET in Mjolnir's secrets file, SECRETS. Then retry the launch."},
		{"a target entry read from Mjolnir's environment", core.HarnessKindMcode, nil, map[string]string{"TARGET_KEY": "s3cret-process"}, nil, map[string]string{"MINIMAX_API_KEY": "env:TARGET_KEY"},
			"Update TARGET_KEY in the environment Mjolnir started with and run `mj daemon restart`. Then retry the launch."},
		{"a target entry naming a secret", core.HarnessKindMcode, nil, nil, nil, map[string]string{"MINIMAX_API_KEY": "secret:TARGET_SECRET", "OTHER": "literal"},
			"Update secret TARGET_SECRET in Mjolnir's secrets file, SECRETS. Then retry the launch."},
		{"a Claude token read from Mjolnir's environment", core.HarnessKindClaude, nil, map[string]string{"PROXY_KEY": "s3cret-process"}, map[string]string{"ANTHROPIC_API_KEY": "env:PROXY_KEY"}, nil,
			"If the launch uses ANTHROPIC_API_KEY, refresh PROXY_KEY in the environment Mjolnir started with and run `mj daemon restart`. For a stored login, run `mj login --profile p`. For a stored setup token, run `mj login --profile p --setup-token`"},
		{"a Grok login", core.HarnessKindGrok, nil, nil, nil, nil, "Run `mj login --profile p`"},
	} {
		for _, instance := range []string{"", "work"} {
			t.Run(tc.name+"/"+instance, func(t *testing.T) {
				t.Setenv("MJ_INSTANCE", instance)
				home := t.TempDir()
				for name, text := range tc.files {
					if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				resolver := core.SecretResolverFixed(tc.process, secrets)
				got := core.WithSecretResolver(resolver, func() string {
					profile := core.NewHarnessProfile(tc.kind, home)
					profile.Environment = environment(tc.profile)
					profile.InheritProviderKey()
					config := core.DefaultConfig()
					config.Profiles = map[string]core.HarnessProfile{"p": profile}
					config.Targets = map[string]core.TargetTemplate{"box": core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{
						Image: "example.test/dev:1", Environment: environment(tc.target)}}}
					session := &core.SessionRecord{LastProfile: "p", HarnessKind: profile.Kind, TargetTemplateID: "box"}
					return launchFailureText(&config, session, "create ACP session: 401 authentication_error", "retry the launch")
				})
				want := strings.NewReplacer("HOME", home, "SECRETS", core.SecretsPath()).Replace(tc.want)
				if instance != "" {
					want = strings.ReplaceAll(want, "`mj ", "`mj --instance=work ")
				}
				if !strings.Contains(got, want) || strings.Contains(got, "s3cret") {
					t.Fatalf("got %s\nwant %s", got, want)
				}
			})
		}
	}
}

// A launch gives the harness the target's environment with the profile's over
// it, so a key the target supplies is a key the profile has: provisioning is
// refused only when neither names it (#2649).
func TestProvisioningTakesAProfilesKeyFromTheTargetEnvironment(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("MINIMAX_API_KEY", "")
	profile := core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir())
	for _, tc := range []struct {
		name        string
		environment map[string]string
		refused     bool
	}{
		{"the target supplies the key", map[string]string{"MINIMAX_API_KEY": "fixture"}, false},
		{"nothing supplies it", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{
				Image: "example.test/dev:1", Environment: core.EnvironmentFromMap(tc.environment)}}
			if err := box.EnsureReady("box"); err != nil {
				t.Fatal(err)
			}
			c := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
			c.Config.Targets = map[string]core.TargetTemplate{"box": box}
			c.Config.Profiles = map[string]core.HarnessProfile{"mcode": profile}
			session := &core.SessionRecord{ID: "test", TargetTemplateID: "box", LastProfile: "mcode"}
			c.State.Sessions.Insert(session.ID, *session)
			_, err := c.prepareProvisioningPlan(session.ID, session, nil, core.FixedGithubToken(nil))
			// Later steps need an engine this test does not have; only the
			// profile's readiness is in question.
			refusedForKey := err != nil && strings.Contains(strings.Join(core.ErrorChain(err), " "), "MINIMAX_API_KEY")
			if refusedForKey != tc.refused {
				t.Fatalf("refused for the key = %v, want %v: %v", refusedForKey, tc.refused, err)
			}
		})
	}
}

// Provisioning and a reviewer's launch ask RefusalAt, as candidate selection
// and Move preparation do: a Codex profile that signs in with its own login,
// has no auth.json and no key standing in for it, is refused before anything
// starts, with the same translated reason.
func TestALaunchRefusesACodexProfileWithoutItsLogin(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	for _, name := range core.CodexCredentialEnvironment {
		t.Setenv(name, "")
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"gpt-5\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	for _, tc := range []struct {
		name        string
		environment map[string]string
		refused     bool
	}{
		{"nothing stands in for the login", nil, true},
		{"the target supplies a key", map[string]string{"OPENAI_API_KEY": "fixture"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{
				Image: "example.test/dev:1", Environment: core.EnvironmentFromMap(tc.environment)}}
			c := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
			c.Config.Targets = map[string]core.TargetTemplate{"box": box}
			c.Config.Profiles = map[string]core.HarnessProfile{"codex": profile}
			session := &core.SessionRecord{ID: "test", TargetTemplateID: "box", LastProfile: "codex", HarnessKind: core.HarnessKindCodex}
			c.State.Sessions.Insert(session.ID, *session)
			check := func(launch string, err error) {
				t.Helper()
				refusal, ok := core.RefusalOf(err)
				refused := ok && refusal.Kind() == core.RefusalKindPrecondition && strings.Contains(err.Error(), "auth.json")
				if refused != tc.refused {
					t.Fatalf("%s refused for the login = %v, want %v: %v", launch, refused, tc.refused, err)
				}
				if !refused {
					return
				}
				if got, want := refusal.Words().In(l10n.For("fr")), "profil \"codex\" : Le fichier de connexion Codex auth.json est absent"; !strings.HasPrefix(got, want) {
					t.Fatalf("%s refusal = %q, want it to start with %q", launch, got, want)
				}
			}
			// Later steps need an engine this test does not have; only the
			// profile's login is in question.
			_, err := c.prepareProvisioningPlan(session.ID, session, nil, core.FixedGithubToken(nil))
			check("provisioning", err)
			runtime := core.TargetRuntimeSettingsFromTemplate(box)
			c.State.Sessions.GetMut(session.ID).TargetRuntime = &runtime
			_, err = c.ReviewerLaunchConfig(session.ID, "codex", 1, nil)
			check("reviewer launch", err)
		})
	}
}

// The worker removes the GitHub Enterprise token variables only from a session
// that withholds GitHub credentials, so a custom provider whose env_key is one
// of them, supplied by the target, is refused for that session's provisioning
// and for a reviewer launched from it, and accepted for any other (#3378).
func TestProvisioningAndReviewerLaunchApplyTheSessionsGithubCredentialPolicyToTheProfilesKey(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	for _, name := range core.GithubAuthenticationEnvironment {
		t.Setenv(name, "")
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'GH_ENTERPRISE_TOKEN'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	box := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{
		Image: "example.test/dev:1", Environment: core.EnvironmentFromMap(map[string]string{"GH_ENTERPRISE_TOKEN": "ghes_secret"})}}
	// A reviewer registers as a child, which also withholds credentials when
	// the configuration does; provisioning reads the session's own record.
	for _, tc := range []struct {
		name                                       string
		noGithubCredentials, configWithholds       bool
		provisioningRefused, reviewerLaunchRefused bool
	}{
		{"session with credentials", false, false, false, false},
		{"session without credentials", true, false, true, true},
		{"configuration withholds", false, true, false, true},
	} {
		c := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
		c.Config.Github.SessionCredentials = !tc.configWithholds
		c.Config.Targets = map[string]core.TargetTemplate{"box": box}
		c.Config.Profiles = map[string]core.HarnessProfile{"codex": profile}
		session := &core.SessionRecord{ID: "test", TargetTemplateID: "box", LastProfile: "codex", HarnessKind: core.HarnessKindCodex, NoGithubCredentials: tc.noGithubCredentials}
		c.State.Sessions.Insert(session.ID, *session)
		refusedForKey := func(err error) bool {
			return err != nil && strings.Contains(strings.Join(core.ErrorChain(err), " "), "withholds GitHub credentials")
		}
		// Later steps need an engine this test does not have; only the
		// profile's key is in question.
		_, err := c.prepareProvisioningPlan(session.ID, session, nil, core.FixedGithubToken(nil))
		if got := refusedForKey(err); got != tc.provisioningRefused {
			t.Errorf("%s: provisioning refused for the key = %v: %v", tc.name, got, err)
		}
		runtime := core.TargetRuntimeSettingsFromTemplate(box)
		c.State.Sessions.GetMut(session.ID).TargetRuntime = &runtime
		_, err = c.ReviewerLaunchConfig(session.ID, "codex", 1, nil)
		if got := refusedForKey(err); got != tc.reviewerLaunchRefused {
			t.Errorf("%s: reviewer launch refused for the key = %v: %v", tc.name, got, err)
		}
	}
}

// Claude Code uses a cloud provider the environment selects ahead of any
// login, and the session's host decides which spelling of the switch counts.
func TestACloudClaudeLaunchFailureNamesTheProvidersCredentials(t *testing.T) {
	const signIn = "mj login"
	for _, tc := range []struct {
		environment map[string]string
		os          core.SshHostOs
		want        string
	}{
		{map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_API_KEY": "key"}, core.SshHostOsPosix, "Refresh the Google Vertex AI credentials used by the profile"},
		{map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"}, core.SshHostOsPosix, "Refresh the Microsoft Foundry credentials used by the profile"},
		{map[string]string{"CLAUDE_CODE_USE_MANTLE": "1", "CLAUDE_CODE_USE_VERTEX": "1"}, core.SshHostOsPosix, "Refresh the AWS credentials used by the profile for Amazon Bedrock (Mantle)"},
		{map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD": "1"}, core.SshHostOsPosix, "Set ANTHROPIC_AWS_WORKSPACE_ID for Claude Platform on AWS"},
		{map[string]string{"claude_code_use_vertex": "1"}, core.SshHostOsWindows, "Refresh the Google Vertex AI credentials used by the profile"},
		{map[string]string{"claude_code_use_vertex": "1"}, core.SshHostOsPosix, signIn},
	} {
		profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		profile.Environment = core.EnvironmentFromMap(tc.environment)
		config := core.DefaultConfig()
		config.Profiles = map[string]core.HarnessProfile{"cloud": profile}
		config.Targets = map[string]core.TargetTemplate{
			"host": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "host.test", Os: tc.os}},
		}
		session := &core.SessionRecord{LastProfile: "cloud", HarnessKind: profile.Kind, TargetTemplateID: "host"}
		got := launchFailureText(&config, session, "create ACP session: 401 authentication_error", "retry the launch")
		if !strings.Contains(got, tc.want) || strings.Contains(got, signIn) != (tc.want == signIn) {
			t.Fatalf("%v on %v: %s", tc.environment, tc.os, got)
		}
	}
}

func TestStartupCleanupAWSRetries(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_TEST_STARTUP_AWS", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if action := r.FormValue("Action"); action != "TerminateInstances" {
			t.Errorf("unexpected action %s", action)
		}
		n := requests.Add(1)
		code := "UnauthorizedOperation"
		if n == 3 {
			code = "AuthFailure"
		}
		id := fmt.Sprintf("req-%d", n)
		w.Header().Set("x-amzn-RequestId", id)
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, `<Response><Errors><Error><Code>%s</Code><Message>denied</Message></Error></Errors><RequestID>%s</RequestID></Response>`, code, id)
	}))
	defer server.Close()
	configureCleanupEC2(t, server)
	controller, childID := startupCleanupFixtureOn(t, true, func(id string) core.TargetLocator {
		return core.TargetLocatorAwsEc2{InstanceID: "i-" + id[:17], Address: ctlStr("fixture")}
	})
	controller.Config.Targets["podman"] = core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS}
	requireNoError(t, controller.Config.Save())
	var failures core.FailureLog
	var logs cleanupLogBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	for i, want := range []string{"WARN", "DEBUG", "WARN"} {
		err := store.WorkerTestScope(t.Context(), childID, func(ctx context.Context) error {
			return controller.CleanupFailedStartupControlled(ctx, childID, provRecordingExecutorSucceeding(), &failures)
		})
		if !errors.Is(err, core.ErrRetryScheduled) {
			t.Fatalf("expected retry, got %v", err)
		}
		const message = "failed startup cleanup remains pending; retry in 30s"
		if logs.count(message) != i+1 || logs.count(message, "level="+want, fmt.Sprintf("req-%d", i+1)) != 1 {
			t.Errorf("want %s on attempt %d, got %d warnings and %d debug lines: %v", want, i+1, logs.count(message, "level=WARN"), logs.count(message, "level=DEBUG"), err)
		}
		notices, err := store.LoadSessionNotices(childID)
		requireNoError(t, err)
		if len(notices) != 1 {
			t.Errorf("notices: %+v", notices)
		}
	}
}
