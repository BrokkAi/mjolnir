// Port of mj-controller/src/controller/backend/tests.rs.

package controller

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// backendBundle is `backend_bundle`, which Rust compiles for tests only.
func backendBundle(bundle *core.ProjectBundle, executor core.CommandExecutor) (core.ProjectBundleSpec, error) {
	return backendBundleWithSources(bundle, nil, executor)
}

func backendStr(value string) *string { return &value }

func TestProvisioningUsesAcceptedFetchAndPushSettingsAfterTheCatalogChanges(t *testing.T) {
	noProbe := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		panic("accepted source must not be recomputed: " + command.Purpose)
	}}
	session := store.TestSession("accepted-project", "saved")
	session.Project = &core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{
			PrimaryRepo: "original-repository-id",
			Repositories: []core.ProjectRepository{{
				ID:          "original-repository-id",
				Github:      nil,
				Local:       backendStr("/removed/checkout"),
				Destination: "original-layout",
				GitRef:      nil,
			}},
		},
		Identities: map[string]core.RepositoryIdentity{
			"original-repository-id": core.RepositoryIdentityGithub{Owner: "acme", Repository: "app"},
		},
		NetworkSources: map[string]core.NetworkGitSource{
			"original-repository-id": {
				FetchURL: "https://github.com/acme/app.git",
				PushURLs: []string{
					"git@github.com:developer/app.git",
					"ssh://mirror.example/app.git",
				},
			},
		},
		PlainDirectories: nil,
	}
	defaultConfig := core.DefaultConfig()
	spec, err := backendSessionBundle(&session, &defaultConfig, noProbe)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Primary != "original-layout" {
		t.Fatalf("primary = %q", spec.Primary)
	}
	if spec.Repositories[0].URL == nil || *spec.Repositories[0].URL != "https://github.com/acme/app.git" {
		t.Fatalf("url = %v", spec.Repositories[0].URL)
	}
	want := []string{"git@github.com:developer/app.git", "ssh://mirror.example/app.git"}
	if !slices.Equal(spec.Repositories[0].PushURLs, want) {
		t.Fatalf("push urls = %v", spec.Repositories[0].PushURLs)
	}
}

// sshProbeExecutor is a fake executor that fails the SSH probe a fixed number
// of times.
type sshProbeExecutor struct {
	ctlTestExecutor
	failuresRemaining uint32
	attempts          uint32
	cancelAfter       *uint32
}

func newSSHProbeExecutor(failures uint32) *sshProbeExecutor {
	executor := &sshProbeExecutor{failuresRemaining: failures}
	executor.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
		executor.attempts++
		if executor.failuresRemaining == 0 {
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}
		executor.failuresRemaining--
		return core.CommandOutput{
			Status: 255,
			Stdout: []byte{},
			Stderr: []byte("ssh: connect to host 10.0.0.1 port 22: Connection refused\n"),
		}, nil
	}
	executor.cancelled = func() bool {
		return executor.cancelAfter != nil && executor.attempts >= *executor.cancelAfter
	}
	return executor
}

func sshProbeSpec() core.CommandSpec {
	return core.NewCommandSpec("ssh", []string{"host", "true"}).WithPurpose("wait for EC2 SSH availability")
}

// virtualClock is a clock advanced only by the injected sleep hook.
type virtualClock struct{ current time.Time }

func newVirtualClock() *virtualClock { return &virtualClock{current: time.Now()} }

func (c *virtualClock) now() time.Time { return c.current }

func (c *virtualClock) sleep(delay time.Duration) { c.current = c.current.Add(delay) }

func TestSSHReadinessWaitSucceedsAfterFailedProbes(t *testing.T) {
	executor := newSSHProbeExecutor(3)
	clock := newVirtualClock()
	probe := sshProbeSpec()
	if err := waitForSSHReady(executor, &probe, 300*time.Second, clock.now, clock.sleep); err != nil {
		t.Fatalf("the wait succeeds once SSH answers: %v", err)
	}
	if executor.attempts != 4 {
		t.Fatalf("attempts = %d", executor.attempts)
	}
}

func TestSSHReadinessWaitGivesUpAtTheDeadlineAndReportsTheLastError(t *testing.T) {
	executor := newSSHProbeExecutor(math.MaxUint32)
	clock := newVirtualClock()
	probe := sshProbeSpec()
	err := waitForSSHReady(executor, &probe, 30*time.Second, clock.now, clock.sleep)
	if err == nil {
		t.Fatal("the wait stops at the deadline")
	}
	message := err.Error()
	if !strings.Contains(message, "timed out after 30s") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "Connection refused") {
		t.Fatal(message)
	}
}

func TestSSHReadinessWaitStopsWhenCancellationIsRequested(t *testing.T) {
	executor := newSSHProbeExecutor(math.MaxUint32)
	limit := uint32(2)
	executor.cancelAfter = &limit
	clock := newVirtualClock()
	probe := sshProbeSpec()
	err := waitForSSHReady(executor, &probe, 300*time.Second, clock.now, clock.sleep)
	if err == nil {
		t.Fatal("the wait stops when cancelled")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Fatal(err)
	}
	if executor.attempts != 2 {
		t.Fatalf("attempts = %d", executor.attempts)
	}
}

func TestGithubTokenIsInheritedOnlyByManagedContainers(t *testing.T) {
	podman := core.TargetsTargetTemplate{
		Kind: core.TargetsTargetTemplateLocalPodman,
		Container: &core.TargetsContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			BuildCache:       nil,
			Image:            "dev:1",
			PullPolicy:       core.ImagePullPolicyAuto,
			ExtraRunArgs:     []string{},
			WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{},
		},
	}
	source := core.FixedGithubToken(ctlStr("token"))
	if token, err := configureGithubTokenEnvironment(&podman, source); err != nil || token == nil {
		t.Fatal("a managed container inherits the token")
	}
	container := podman.Container
	inherits := false
	for index := 0; index+1 < len(container.ExtraRunArgs); index++ {
		if container.ExtraRunArgs[index] == "--env" && container.ExtraRunArgs[index+1] == "GH_TOKEN" {
			inherits = true
		}
	}
	if !inherits {
		t.Fatalf("run args = %v", container.ExtraRunArgs)
	}
	for _, argument := range container.ExtraRunArgs {
		if strings.Contains(argument, "github-token") {
			t.Fatalf("run args = %v", container.ExtraRunArgs)
		}
	}

	bare := core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalBare}
	if token, err := configureGithubTokenEnvironment(&bare, source); err != nil || token != nil {
		t.Fatal("a bare target does not inherit the token")
	}
	if !reflect.DeepEqual(bare, core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalBare}) {
		t.Fatalf("bare = %+v", bare)
	}
	if token, ok := sessionruntime.UsableGithubToken("  token-value\n"); !ok || token != "token-value" {
		t.Fatalf("token = %q, %v", token, ok)
	}
	if token, ok := sessionruntime.UsableGithubToken("not a token"); ok {
		t.Fatalf("token = %q", token)
	}

	url := "git@github.com:example/app.git"
	bundle := core.ProjectBundleSpec{
		Primary: "app",
		Repositories: []core.RepositorySpec{{
			URL: &url,
			PushURLs: []string{
				"git@github.com:fork/app.git",
				"git://github.com/legacy/app.git",
				"ssh://git@example.test/app.git",
			},
			Destination:   "app",
			GitRef:        nil,
			Reference:     nil,
			HistoryCutoff: nil,
		}},
	}
	useGithubHTTPSURLs(&bundle)
	if got := bundle.Repositories[0].URL; got == nil || *got != "https://github.com/example/app.git" {
		t.Fatalf("url = %v", got)
	}
	wantPush := []string{
		"https://github.com/fork/app.git",
		"https://github.com/legacy/app.git",
		"ssh://git@example.test/app.git",
	}
	if !slices.Equal(bundle.Repositories[0].PushURLs, wantPush) {
		t.Fatalf("push urls = %v", bundle.Repositories[0].PushURLs)
	}
}

// A value that came from a reference must not reach the engine at all: the
// engine records `--env` in the container's configuration, and `sudo` (a
// sandbox's engine runs under it) logs every command line. Referenced values
// reach the worker through `launch.json` instead.
func TestAContainerLaunchGivesTheEngineOnlyLiteralEnvironmentEntries(t *testing.T) {
	resolver := core.SecretResolverFixed(map[string]string{}, map[string]string{"stored": "sk-secret-value"})
	container := containerTarget("dev:1", core.ImagePullPolicyAuto)
	container.BuildCache = &core.TargetBuildCache{
		Remote:       backendStr("s3://test-build-cache/mbx"),
		RemoteRegion: backendStr("us-east-1"),
		MaxTotalSize: backendStr("20GiB"),
	}
	container.Environment = core.WithSecretResolver(resolver, func() core.Environment {
		return core.EnvironmentFromSources(map[string]core.EnvironmentValue{
			"API_KEY": core.EnvironmentValueFromSecret{Value: "stored"},
			"MODE":    core.EnvironmentValueLiteral{Value: "fast"},
		})
	})
	template := core.TargetTemplateSshNitro{
		SSH:               core.SshConnection{Host: "ec2.example.test", User: nil, IdentityFile: nil, ExtraArgs: []string{}},
		ContainerTemplate: container,
	}
	target, err := backendTarget(template, nil, containerOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	sessionID := "0123456789abcdef"
	url := "https://example.test/app.git"
	bundle := core.ProjectBundleSpec{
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
	var accepted core.ProjectBundle
	if err := json.Unmarshal([]byte(`{
        "primary_repo": "app",
        "repositories": [
            {"id":"tools", "github":"acme/tools", "destination":"tools", "mbx_namespace":"-Cache/tools"},
            {"id":"app", "github":"https://github.com/Acme/App.git", "destination":"app"},
            {"id":"alias", "github":"Acme/App", "destination":"alias"},
            {"id":"local", "local":"/repo", "destination":"local"}
        ]
    }`), &accepted); err != nil {
		t.Fatal(err)
	}
	cache, err := provisioningNitroBuildCache(template, &accepted)
	if err != nil {
		t.Fatal(err)
	}
	remote, ok := cache.(nitroBuildCacheRemote)
	if !ok {
		t.Fatal("the Nitro target and accepted bundle should enable the remote")
	}
	name, err := core.ResourceName(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := targets.ProvisionPlanNamed(&target, sessionID, "test-instance", &bundle, nil, nil, name,
		targets.ProvisionOptions{NitroMbxRemote: &remote.value})
	if err != nil {
		t.Fatal(err)
	}
	if got := containerEnvironment(&container, containerOverrides{}); !slices.Equal(got, []string{"--env", "MODE=fast"}) {
		t.Fatalf("environment = %v", got)
	}
	var run *core.CommandSpec
	for index := range plan.Commands {
		if plan.Commands[index].CreatesTarget {
			run = &plan.Commands[index]
			break
		}
	}
	if run == nil {
		t.Fatal("no command creates the target")
	}
	line := run.Args[len(run.Args)-1]
	for _, absent := range []string{"sk-secret-value", "API_KEY", "MBX_REMOTE_"} {
		if strings.Contains(line, absent) {
			t.Fatalf("%s in %s", absent, line)
		}
	}
	for _, present := range []string{
		"'--env' 'MODE=fast'",
		"'--mbx-remote' 's3://test-build-cache/mbx'",
		"'--mbx-remote-region=us-east-1'",
		"'--mbx-cache-budget=20GiB'",
		"'--mbx-namespace=Acme/App' '--mbx-namespace=-Cache/tools'",
	} {
		if !strings.Contains(line, present) {
			t.Fatalf("%s missing from %s", present, line)
		}
	}
	if got := strings.Count(line, "'--mbx-namespace="); got != 2 {
		t.Fatalf("namespaces = %d in %s", got, line)
	}
	for name := range run.Env {
		if strings.HasPrefix(name, "MBX_REMOTE_") {
			t.Fatalf("environment variable %s", name)
		}
	}
	if _, ok := run.SensitiveStdin(); ok {
		t.Fatal("the run command carries sensitive stdin")
	}
}

func containerTarget(image string, pullPolicy core.ImagePullPolicy) core.ContainerTemplate {
	return core.ContainerTemplate{
		Gpus:             nil,
		ShmSize:          nil,
		MemoryHardLimit:  nil,
		BuildCache:       nil,
		Image:            image,
		PullPolicy:       pullPolicy,
		Platform:         nil,
		CPUs:             nil,
		Memory:           nil,
		Environment:      core.NewEnvironment(),
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}
}

// Hard-won: 8c5355ea19ec: auto-policy images were skipped, leaving first Create to download them
func TestTheImageRefreshPlanCoversEveryConfiguredContainerImageExceptNever(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto),
	}
	// The same image on the same host, named by a second target.
	config.Targets["podman-again"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto),
	}
	sshContainer := containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto)
	sshContainer.Platform = backendStr("linux/amd64")
	config.Targets["ssh"] = core.TargetTemplateSshPodman{
		SSH: core.SshConnection{
			Host:         "builder.example.test",
			User:         backendStr("dev"),
			IdentityFile: backendStr("/home/dev/.ssh/builder"),
			ExtraArgs:    []string{},
		},
		ContainerTemplate: sshContainer,
	}
	config.Targets["docker"] = core.TargetTemplateLocalDocker{
		ContainerTemplate: containerTarget("ghcr.io/example/dev:1.2.3", core.ImagePullPolicyNewer),
	}
	config.Targets["pinned"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: containerTarget(
			"ghcr.io/example/dev@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			core.ImagePullPolicyAuto,
		),
	}
	// Apple's engine joins the startup download like every other engine.
	config.Targets["apple"] = core.TargetTemplateAppleContainer{
		ContainerTemplate: containerTarget("ghcr.io/example/dev:1.2.3", core.ImagePullPolicyAuto),
	}
	config.Targets["ssh-apple"] = core.TargetTemplateSshAppleContainer{
		SSH: core.SshConnection{
			Host:         "mac.example.test",
			User:         backendStr("dev"),
			IdentityFile: nil,
			ExtraArgs:    []string{},
		},
		ContainerTemplate: containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto),
	}
	// An explicit `never` is the one way to keep an image out of the plan.
	config.Targets["never"] = core.TargetTemplateLocalDocker{
		ContainerTemplate: containerTarget("ghcr.io/example/offline:latest", core.ImagePullPolicyNever),
	}
	// Two targets sharing one image on one host, wanting it at different
	// freshness: one download, on the more eager schedule.
	config.Targets["merge-missing"] = core.TargetTemplateLocalDocker{
		ContainerTemplate: containerTarget("ghcr.io/example/shared:2", core.ImagePullPolicyMissing),
	}
	config.Targets["merge-newer"] = core.TargetTemplateLocalDocker{
		ContainerTemplate: containerTarget("ghcr.io/example/shared:2", core.ImagePullPolicyNewer),
	}

	plan := targets.ImageRefreshPlanFor(&config, sortedKeys(config.Targets), nil).Pulls
	if len(plan) != 7 {
		t.Fatalf("expected one refresh per host, image and platform: %d %+v", len(plan), plan)
	}

	entry := func(host core.ImageHost, image string) core.ImageRefresh {
		for _, refresh := range plan {
			if reflect.DeepEqual(refresh.Host, host) && refresh.Image == image {
				return refresh
			}
		}
		t.Fatalf("no refresh for %s on %+v: %+v", image, host, plan)
		return core.ImageRefresh{}
	}

	local := entry(core.ImageHost{Kind: core.ImageHostLocalPodman}, "ghcr.io/example/dev:latest")
	if local.When != core.RefreshWhenAlways {
		t.Fatalf("when = %v", local.When)
	}
	if local.Pull.Program != "podman" {
		t.Fatalf("program = %q", local.Pull.Program)
	}
	assertArgs(t, local.Pull.Args, []string{"pull", "ghcr.io/example/dev:latest"})
	assertArgs(t, local.Prune.Args, []string{"image", "prune", "-f"})
	assertArgs(t, local.ImageID.Args, []string{"image", "inspect", "--format", "{{.Id}}", "ghcr.io/example/dev:latest"})

	docker := entry(core.ImageHost{Kind: core.ImageHostLocalDocker}, "ghcr.io/example/dev:1.2.3")
	if docker.When != core.RefreshWhenAlways {
		t.Fatalf("when = %v", docker.When)
	}
	if docker.Pull.Program != "docker" {
		t.Fatalf("program = %q", docker.Pull.Program)
	}
	assertArgs(t, docker.Pull.Args, []string{"pull", "ghcr.io/example/dev:1.2.3"})
	assertArgs(t, docker.Prune.Args, []string{"image", "prune", "-f"})

	// A versioned tag and a digest pin only need the host to have a copy.
	apple := entry(core.ImageHost{Kind: core.ImageHostAppleContainer}, "ghcr.io/example/dev:1.2.3")
	if apple.When != core.RefreshWhenWhenAbsent {
		t.Fatalf("when = %v", apple.When)
	}
	if apple.Pull.Program != "container" {
		t.Fatalf("program = %q", apple.Pull.Program)
	}
	assertArgs(t, apple.Pull.Args, []string{"image", "pull", "ghcr.io/example/dev:1.2.3"})
	if apple.Prune.Program != "container" {
		t.Fatalf("program = %q", apple.Prune.Program)
	}
	assertArgs(t, apple.Prune.Args, []string{"image", "prune"})
	var remoteApple *core.ImageRefresh
	for index := range plan {
		if plan[index].Host.Kind == core.ImageHostSshAppleContainer {
			remoteApple = &plan[index]
			break
		}
	}
	if remoteApple == nil {
		t.Fatal("the remote Apple host is refreshed over SSH")
	}
	if remoteApple.Prune.Program != "ssh" {
		t.Fatalf("program = %q", remoteApple.Prune.Program)
	}
	if !slices.Contains(remoteApple.Prune.Args, "dev@mac.example.test") {
		t.Fatalf("args = %v", remoteApple.Prune.Args)
	}
	if got := targets.UnwrappedRemoteLine(remoteApple.Prune.Args[len(remoteApple.Prune.Args)-1]); got != "'container' 'image' 'prune'" {
		t.Fatalf("remote line = %q", got)
	}
	var pinned *core.ImageRefresh
	for index := range plan {
		if strings.Contains(plan[index].Image, "sha256:") {
			pinned = &plan[index]
			break
		}
	}
	if pinned == nil {
		t.Fatal("a digest pin is still downloaded once when absent")
	}
	if pinned.When != core.RefreshWhenWhenAbsent {
		t.Fatalf("when = %v", pinned.When)
	}

	for _, refresh := range plan {
		if strings.Contains(refresh.Image, "offline") {
			t.Fatalf("a never policy was downloaded in the background: %+v", plan)
		}
	}

	shared := entry(core.ImageHost{Kind: core.ImageHostLocalDocker}, "ghcr.io/example/shared:2")
	if shared.When != core.RefreshWhenAlways {
		t.Fatal("the more eager of two targets sharing an image wins")
	}

	var ssh *core.ImageRefresh
	for index := range plan {
		if plan[index].Host.Kind == core.ImageHostSshPodman {
			ssh = &plan[index]
			break
		}
	}
	if ssh == nil {
		t.Fatal("the SSH host is refreshed over its own connection")
	}
	if ssh.When != core.RefreshWhenAlways {
		t.Fatalf("when = %v", ssh.When)
	}
	if ssh.Pull.Program != "ssh" {
		t.Fatalf("program = %q", ssh.Pull.Program)
	}
	// The identity file and destination come from the same builder
	// provisioning uses.
	if !slices.Contains(ssh.Pull.Args, "/home/dev/.ssh/builder") {
		t.Fatalf("args = %v", ssh.Pull.Args)
	}
	if !slices.Contains(ssh.Pull.Args, "dev@builder.example.test") {
		t.Fatalf("args = %v", ssh.Pull.Args)
	}
	if got := targets.UnwrappedRemoteLine(ssh.Pull.Args[len(ssh.Pull.Args)-1]); got != "'podman' 'pull' '--platform=linux/amd64' 'ghcr.io/example/dev:latest'" {
		t.Fatalf("remote line = %q", got)
	}
	if got := targets.UnwrappedRemoteLine(ssh.Prune.Args[len(ssh.Prune.Args)-1]); got != "'podman' 'image' 'prune' '-f'" {
		t.Fatalf("remote line = %q", got)
	}
}

func assertArgs(t *testing.T, got []string, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

func TestSSHDockerImageRefreshRunsDockerOnTheConfiguredHost(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{}
	connection := core.SshConnection{
		Host:         "builder.example.test",
		User:         backendStr("dev"),
		IdentityFile: nil,
		ExtraArgs:    []string{},
	}
	container := core.ContainerTemplate{
		Gpus:             nil,
		ShmSize:          nil,
		MemoryHardLimit:  nil,
		BuildCache:       nil,
		Image:            "ghcr.io/example/dev:latest",
		PullPolicy:       core.ImagePullPolicyAuto,
		Platform:         backendStr("linux/amd64"),
		CPUs:             nil,
		Memory:           nil,
		Environment:      core.NewEnvironment(),
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}
	config.Targets["docker"] = core.TargetTemplateSshDocker{SSH: connection, ContainerTemplate: container}

	pulls := targets.ImageRefreshPlanFor(&config, sortedKeys(config.Targets), nil).Pulls
	if len(pulls) == 0 {
		t.Fatal("refresh plan")
	}
	refresh := pulls[len(pulls)-1]
	ssh := core.SshTargetFromSshConnection(&connection)
	want := core.ImageHost{Kind: core.ImageHostSshDocker, SSH: &ssh}
	if !reflect.DeepEqual(refresh.Host, want) {
		t.Fatalf("host = %+v, want %+v", refresh.Host, want)
	}
	if refresh.Pull.Program != "ssh" {
		t.Fatalf("program = %q", refresh.Pull.Program)
	}
	if got := targets.UnwrappedRemoteLine(refresh.Pull.Args[len(refresh.Pull.Args)-1]); got != "'docker' 'pull' '--platform=linux/amd64' 'ghcr.io/example/dev:latest'" {
		t.Fatalf("remote line = %q", got)
	}
	if got := targets.UnwrappedRemoteLine(refresh.Prune.Args[len(refresh.Prune.Args)-1]); got != "'docker' 'image' 'prune' '-f'" {
		t.Fatalf("remote line = %q", got)
	}
	if refresh.When != core.RefreshWhenAlways {
		t.Fatalf("when = %v", refresh.When)
	}
}

func TestDeploymentCapacityGroupsLocalAndSameHostTargets(t *testing.T) {
	container := func() core.ContainerTemplate { return containerTarget("dev:1", core.ImagePullPolicyAuto) }
	ssh := func(host string) core.SshConnection {
		return core.SshConnection{Host: host, User: backendStr("builder"), IdentityFile: nil, ExtraArgs: []string{}}
	}
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{}
	config.Bundles = map[string]core.ProjectBundle{}
	config.Targets = map[string]core.TargetTemplate{
		"apple": core.TargetTemplateAppleContainer{ContainerTemplate: container()},
		"local": core.TargetTemplateLocalPodman{ContainerTemplate: container()},
		"bare": core.TargetTemplateSshBare{
			SSH:             ssh("builder"),
			Permissions:     core.PermissionModeYolo,
			WorkspacePrefix: ".local/share/hel/workspaces",
		},
		"remote-container": core.TargetTemplateSshPodman{SSH: ssh("builder"), ContainerTemplate: container()},
		"alias": core.TargetTemplateSshBare{
			SSH:             ssh("builder-alias"),
			Permissions:     core.PermissionModeYolo,
			WorkspacePrefix: ".local/share/hel/workspaces",
		},
	}
	controller := Controller{Config: config, State: core.NewStateState()}

	capacityTargets := controller.DeploymentCapacityTargets()

	if len(capacityTargets) != 3 {
		t.Fatalf("targets = %d", len(capacityTargets))
	}
	find := func(id string) *core.DeploymentCapacityTarget {
		for index := range capacityTargets {
			if capacityTargets[index].ID == id {
				return &capacityTargets[index]
			}
		}
		return nil
	}
	local := find("local")
	if local == nil {
		t.Fatal("no local target")
	}
	if !slices.Equal(local.TargetIDs, []string{"apple", "local"}) {
		t.Fatalf("target ids = %v", local.TargetIDs)
	}
	builder := find("ssh:builder")
	if builder == nil {
		t.Fatal("no ssh:builder target")
	}
	if !slices.Equal(builder.TargetIDs, []string{"bare", "remote-container"}) {
		t.Fatalf("target ids = %v", builder.TargetIDs)
	}
	if len(builder.Probes) != 1 {
		t.Fatalf("probes = %d", len(builder.Probes))
	}
	if find("ssh:builder-alias") == nil {
		t.Fatal("no ssh:builder-alias target")
	}
}

// Hard-won: #1494: the disabled bare sibling `mj ec2 create` registers made a Nitro host admit against physical RAM less the reserve.
func TestNitroHostWithOnlyADisabledSiblingSamplesItsSandboxPool(t *testing.T) {
	ssh := core.SshConnection{
		Host:         "nitro",
		User:         backendStr("ec2-user"),
		IdentityFile: nil,
		ExtraArgs:    []string{},
	}
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{
		"nitro": core.TargetTemplateSshNitro{
			SSH:               ssh,
			ContainerTemplate: containerTarget("dev:1", core.ImagePullPolicyAuto),
		},
		"nitro-raw": core.TargetTemplateSshBare{
			SSH:             ssh,
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: ".local/share/mjolnir/workspaces",
		},
	}
	config.DisabledTargets = map[string]struct{}{"nitro-raw": {}}
	// poolAlone is whether the pool is the host's only memory budget. It
	// also reports whether the probe measures the bare sibling's own
	// directories (#2949). The probe reads the pool either way, because the
	// host's sandboxes are admitted against it.
	poolAlone := func(config core.Config) (pool bool, siblingPaths bool) {
		controller := Controller{Config: config, State: core.NewStateState()}
		capacityTargets := controller.DeploymentCapacityTargets()
		if len(capacityTargets) != 1 {
			t.Fatalf("one host expected: %+v", capacityTargets)
		}
		host := capacityTargets[0]
		if !slices.Equal(host.TargetIDs, []string{"nitro", "nitro-raw"}) {
			t.Fatalf("target ids = %v", host.TargetIDs)
		}
		if len(host.Probes) != 1 {
			t.Fatalf("one probe expected: %+v", host.Probes)
		}
		if probe := host.Probes[0]; !strings.Contains(probe.Args[len(probe.Args)-1], "memory.pool.total=") {
			t.Fatalf("the probe of a Nitro host does not read its pool: %v", probe.Args)
		}
		paths := host.StableIdentity.Connections[0].Paths
		return host.StableIdentity.NitroPool,
			slices.Contains(paths, core.RemoteWorkersDirectory) || slices.Contains(paths, ".local/share/mjolnir/workspaces")
	}
	if pool, siblingPaths := poolAlone(config); !pool || siblingPaths {
		t.Fatalf("a Nitro host with only a disabled sibling has the pool as its only budget (%v) and does not measure the sibling's directories (%v)", pool, siblingPaths)
	}
	// An enabled bare sibling runs sessions on the host's own memory.
	config.DisabledTargets = map[string]struct{}{}
	if pool, siblingPaths := poolAlone(config); pool || !siblingPaths {
		t.Fatalf("an enabled bare sibling keeps the host's own memory as a budget (%v) and measures its directories (%v)", !pool, siblingPaths)
	}
}

func TestSSHAppleContainerLaunchPreflightStartsTheServiceAfterConnectivity(t *testing.T) {
	template := core.TargetTemplateSshAppleContainer{
		SSH:               core.SshConnection{Host: "mac.example.test", User: nil, IdentityFile: nil, ExtraArgs: []string{}},
		ContainerTemplate: containerTarget("ubuntu:24.04", core.ImagePullPolicyAuto),
	}
	response := func(status int, stdout string) core.CommandOutput {
		return core.CommandOutput{Status: status, Stdout: []byte(stdout), Stderr: []byte{}}
	}
	outputs := []core.CommandOutput{
		response(0, ""),
		response(1, `{"status":"unregistered"}`),
		response(0, ""),
		response(0, `{"status":"running"}`),
	}
	executor := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		output := outputs[0]
		outputs = outputs[1:]
		return output, nil
	}}
	if _, _, err := preflightTarget(template, executor, targetCheckLaunch); err != nil {
		t.Fatal(err)
	}
	if len(outputs) != 0 {
		t.Fatalf("%d scripted outputs unused", len(outputs))
	}
}

// Hard-won: d7afd671: the old preflight rejected Podman 4.0 despite root-default sessions no longer needing keep-id.
func TestLocalPodmanPreflightFailuresExplainTheProblemAndOfferRetry(t *testing.T) {
	template := core.TargetTemplateLocalPodman{ContainerTemplate: containerTarget("ubuntu:24.04", core.ImagePullPolicyAuto)}
	outputs := []core.CommandOutput{{
		Status: 0,
		Stdout: []byte("podman version 3.4.7\n"),
		Stderr: []byte{},
	}}
	executor := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		output := outputs[0]
		outputs = outputs[1:]
		return output, nil
	}}

	_, _, err := preflightTarget(template, executor, targetCheckLaunch)
	if err == nil {
		t.Fatal("the preflight refuses Podman 3.4.7")
	}
	message := err.Error()
	if !strings.Contains(message, "Retry launch") {
		t.Fatal(message)
	}
	if runtime.GOOS == "darwin" {
		if !strings.Contains(message, targets.PodmanUnsupportedOnMacosMessage) {
			t.Fatal(message)
		}
	} else if !strings.Contains(message, "Podman 4.0.0") {
		t.Fatal(message)
	}
}

// Hard-won: d7afd671: the old preflight rejected Podman 4.0 despite root-default sessions no longer needing keep-id.
func TestSSHPodmanPreflightFailuresNameTheDestinationAndOfferRetry(t *testing.T) {
	template := core.TargetTemplateSshPodman{
		SSH:               core.SshConnection{Host: "example.test", User: backendStr("dev"), IdentityFile: nil, ExtraArgs: []string{}},
		ContainerTemplate: containerTarget("ubuntu:24.04", core.ImagePullPolicyAuto),
	}
	outputs := []core.CommandOutput{{
		Status: 0,
		Stdout: targets.SSHPodmanProbeFixture([]targets.ProbeFixture{{
			Name:   "version",
			Status: 0,
			Stdout: "podman version 3.4.7\n",
			Stderr: "",
		}}),
		Stderr: []byte{},
	}}
	executor := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		output := outputs[0]
		outputs = outputs[1:]
		return output, nil
	}}

	_, _, err := verifyTarget(template, executor, targetCheckLaunch)
	if err == nil {
		t.Fatal("the preflight refuses Podman 3.4.7")
	}
	message := err.Error()
	if !strings.Contains(message, "Retry launch") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "dev@example.test") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "Podman 4.0.0") {
		t.Fatal(message)
	}
}

// Hard-won: 69e2f7a632ab: launch and move repeated slow remote container checks on multiple wizard pages
func TestLaunchPreflightChecksOnlyReachabilityForSSHContainerTargets(t *testing.T) {
	ssh := core.SshConnection{Host: "example.test", User: backendStr("dev"), IdentityFile: nil, ExtraArgs: []string{}}
	container := containerTarget("ubuntu:24.04", core.ImagePullPolicyAuto)
	for _, template := range []core.TargetTemplate{
		core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: container},
		core.TargetTemplateSshDocker{SSH: ssh, ContainerTemplate: container},
	} {
		var commands []core.CommandSpec
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			commands = append(commands, *command)
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}}

		if _, _, err := preflightTarget(template, executor, targetCheckLaunch); err != nil {
			t.Fatal(err)
		}

		if len(commands) != 1 {
			t.Fatalf("%#v: %d commands", template, len(commands))
		}
		if commands[0].Purpose != "verify SSH connectivity" {
			t.Fatalf("purpose = %q", commands[0].Purpose)
		}
		for _, argument := range commands[0].Args {
			if strings.Contains(argument, "podman") || strings.Contains(argument, "docker") {
				t.Fatalf("%v", commands[0].Args)
			}
		}
	}
}

// noDockerExecutor is F-7: an executor that behaves like a host without
// Docker. Running the program fails the way an exec does when it is not on
// PATH.
func noDockerExecutor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "docker" {
			return core.CommandOutput{}, fmt.Errorf("run docker for check Docker daemon: %w", core.ProgramNotFoundError{Err: fs.ErrNotExist})
		}
		return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte("engine stopped")}, nil
	}}
}

// Launch finding R5-3: the session wizard said "local Docker is not ready.
// Start Docker or fix the proble…" for an engine that is not installed. Its
// check now leads with the words the launch options use.
//
// Launch finding R6-3: the wizard's row then ended "…then Retry launch."
// before anything was launched. The wizard's check now says what to do
// without it; a launch that fails the same check still says it, next to the
// failure dialog's Retry launch button.
// Hard-won: 028b83276375: missing Docker errors disagreed across launch surfaces and buried the cause
func TestTheWizardSaysDockerIsNotInstalledInTheLaunchOptionsWords(t *testing.T) {
	template := core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{
		Gpus:             nil,
		ShmSize:          nil,
		MemoryHardLimit:  nil,
		BuildCache:       nil,
		Image:            "example.invalid/dev:latest",
		PullPolicy:       core.ImagePullPolicyAuto,
		Platform:         nil,
		CPUs:             nil,
		Memory:           nil,
		Environment:      core.NewEnvironment(),
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}}
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{"docker": template}
	config.DisabledTargets["docker"] = struct{}{} // Testing a disabled runtime still checks the host.
	controller := Controller{Config: config, State: core.NewStateState()}
	_, err := controller.TestTarget("docker", noDockerExecutor())
	if err == nil {
		t.Fatal("the wizard refuses a host without Docker")
	}
	if got := err.Error(); got != "Docker is not installed on this host. Install Docker or choose another target." {
		t.Fatalf("before launch: %q", got)
	}
	_, _, err = preflightTarget(template, noDockerExecutor(), targetCheckLaunch)
	if err == nil {
		t.Fatal("a launch refuses a host without Docker")
	}
	if got := err.Error(); got != "Docker is not installed on this host. Install Docker or choose another target, then Retry launch." {
		t.Fatalf("launch: %q", got)
	}
}

// cloneCapacityTarget is `DeploymentCapacityTarget::clone`.
func cloneCapacityTarget(target core.DeploymentCapacityTarget) core.DeploymentCapacityTarget {
	clone := target
	if target.StableIdentity != nil {
		identity := *target.StableIdentity
		identity.Connections = slices.Clone(identity.Connections)
		for index := range identity.Connections {
			identity.Connections[index].SSH = identity.Connections[index].SSH.Clone()
			identity.Connections[index].Paths = slices.Clone(identity.Connections[index].Paths)
		}
		identity.LocalTemplatePaths = slices.Clone(identity.LocalTemplatePaths)
		clone.StableIdentity = &identity
	}
	clone.TargetIDs = slices.Clone(target.TargetIDs)
	clone.Probes = slices.Clone(target.Probes)
	clone.LocalStoragePaths = slices.Clone(target.LocalStoragePaths)
	return clone
}

func TestDeploymentCapacityTargetsIgnoreBareSessionChurn(t *testing.T) {
	for _, local := range []bool{false, true} {
		for _, prefix := range []string{".local/share/hel/workspaces", "/"} {
			var template core.TargetTemplate
			if local {
				template = core.TargetTemplateLocalBare{}
			} else {
				template = core.TargetTemplateSshBare{
					SSH:             core.SshConnection{Host: "builder", User: nil, IdentityFile: nil, ExtraArgs: []string{}},
					Permissions:     core.PermissionModeYolo,
					WorkspacePrefix: prefix,
				}
			}
			config := core.DefaultConfig()
			config.Targets = map[string]core.TargetTemplate{"bare": template}
			controller := Controller{Config: config, State: core.NewStateState()}
			session := func(id string, workspace string) core.SessionRecord {
				record := store.TestSession(id, "raw")
				record.TargetTemplateID = "bare"
				record.State = core.SessionStateRunning
				record.ProjectDirectory = &workspace
				if local {
					record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.CurrentDataLayout().WorkerRoot(id)}
				} else {
					worker := id
					record.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: workspace, WorkerID: &worker}
				}
				return record
			}
			for _, id := range []string{"s1", "s2", "external"} {
				controller.State.EnvironmentOwners.Insert(id, id)
			}
			baseline := controller.DeploymentCapacityTargets()
			paths := []string{
				prefix + "/nested/mount",
				"/mnt/data/repo/.mj/clones/s1/",
				"/mnt/data/repo/.mj/worktrees/s2",
				" /mnt/other/project with whitespace ",
			}
			for index, path := range paths {
				id := "session-" + string(rune('0'+index))
				controller.State.EnvironmentOwners.Insert(id, id)
				controller.State.Sessions.Insert(id, session(id, path))
			}
			active := controller.DeploymentCapacityTargets()
			if reflect.DeepEqual(baseline, active) {
				t.Fatal("the sessions changed nothing")
			}
			if !baseline[0].SameScheduleIdentity(&active[0]) {
				t.Fatal("session churn changed the schedule identity")
			}
			for _, record := range controller.State.Sessions.All() {
				var projectDirectory *string
				if record.ProjectDirectory != nil {
					directory := *record.ProjectDirectory
					projectDirectory = &directory
				}
				storage := core.SessionStoragePathsOf(record.Target, record.ID, record.HarnessKind, projectDirectory)
				for _, path := range storage.All() {
					if local {
						if !slices.Contains(active[0].LocalStoragePaths, path) {
							t.Fatalf("%q", path)
						}
					} else {
						found := false
						for _, argument := range active[0].StorageProbes[0].Args {
							if strings.Contains(argument, path) {
								found = true
							}
						}
						if !found {
							t.Fatalf("%q", path)
						}
					}
				}
			}
			records := []core.SessionRecord{}
			for _, record := range controller.State.Sessions.All() {
				records = append(records, *record)
			}
			controller.State.Sessions.Clear()
			for index := len(records) - 1; index >= 0; index-- {
				controller.State.Sessions.Insert(records[index].ID, records[index])
			}
			if !reflect.DeepEqual(active, controller.DeploymentCapacityTargets()) {
				t.Fatal("the insertion order changed the targets")
			}
			for _, id := range slices.Collect(controller.State.Sessions.Keys()) {
				controller.State.Sessions.GetMut(id).State = core.SessionStateStopped
			}
			if !reflect.DeepEqual(baseline, controller.DeploymentCapacityTargets()) {
				t.Fatal("stopped sessions changed the targets")
			}
			changed := cloneCapacityTarget(active[0])
			if local {
				changed.StableIdentity.LocalTemplatePaths = append(changed.StableIdentity.LocalTemplatePaths, "/new/template")
			} else {
				changed.StableIdentity.Connections[0].Paths = append(changed.StableIdentity.Connections[0].Paths, "/new/template")
			}
			if active[0].SameScheduleIdentity(&changed) {
				t.Fatal("a new template path kept the schedule identity")
			}
			if !local {
				changed := cloneCapacityTarget(active[0])
				changed.StableIdentity.NitroPool = !changed.StableIdentity.NitroPool
				if active[0].SameScheduleIdentity(&changed) {
					t.Fatal("a Nitro flip kept the schedule identity")
				}
				changed = cloneCapacityTarget(active[0])
				changed.StableIdentity.Connections[0].SSH.Destination = "other"
				if active[0].SameScheduleIdentity(&changed) {
					t.Fatal("a new destination kept the schedule identity")
				}
			}
			fleet := cloneCapacityTarget(active[0])
			fleet.StableIdentity = nil
			fleet.Kind = core.DeploymentCapacityKindAwsFleet
			changed = cloneCapacityTarget(fleet)
			changed.Probes = append(changed.Probes, core.NewCommandSpec("new-instance", []string{}))
			if fleet.SameScheduleIdentity(&changed) {
				t.Fatal("a new probe kept a fleet's schedule identity")
			}
		}
	}
}

func TestBackendTargetForwardsGPUAndShmSettings(t *testing.T) {
	container := containerTarget("dev:1", core.ImagePullPolicyAuto)
	container.Gpus = backendStr("0,2")
	container.ShmSize = backendStr("16g")
	target, err := backendTarget(core.TargetTemplateLocalPodman{ContainerTemplate: container}, nil, containerOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if target.Kind != core.TargetsTargetTemplateLocalPodman {
		t.Fatal("expected Podman target")
	}
	runtime := target.Container
	if runtime.Gpus == nil || *runtime.Gpus != "0,2" {
		t.Fatalf("gpus = %v", runtime.Gpus)
	}
	if runtime.ShmSize == nil || *runtime.ShmSize != "16g" {
		t.Fatalf("shm size = %v", runtime.ShmSize)
	}
}

func TestTargetReturnsDockerPreflightWarning(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{"docker": core.TargetTemplateLocalDocker{}}
	controller := ConfigOnlyController(config)
	executor := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Stdout: []byte(`{"ServerVersion":"28","OSType":"linux","CgroupDriver":"none","MemoryLimit":false}`)}, nil
	}}
	warnings, err := controller.TestTarget("docker", executor)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0].Detail.English(), "Rootless Docker cannot enforce session memory limits") || warnings[0].Remediation.IsZero() {
		t.Fatalf("missing Docker memory warning in successful test result: %v", warnings)
	}
}

// A session that left its target can keep the locator: a stopped one while
// cleanup is deferred, a lost one naming a removed host whose name may now
// belong to another machine, and a failed one with a recovery copy whose
// target was confirmed missing. Git status, the working
// context and the export layout ask core.SessionRecord.HasLiveCheckout like
// every other checkout reader, so none of them runs a command on that target
// (#3120, #3152).
func TestASessionWithoutALiveCheckoutReadsNothingFromItsTarget(t *testing.T) {
	type left struct {
		state core.SessionState
		kind  core.SessionFailureKind
	}
	for _, left := range []left{
		{core.SessionStateStopped, ""}, {core.SessionStateLost, ""}, {core.SessionStateDestroyedWithDataLoss, ""},
		{core.SessionStateError, core.SessionFailureTargetMissing},
	} {
		state := left.state
		session := RawSessionOn("localhost", "/home/dev/project")
		session.State = state
		session.PlacementLoss = left.kind
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: "/home/dev/.local/share/hel/workers/" + session.ID}
		config := worktreeTestsLocalBareConfig()
		config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, "/profile")
		controller := worktreeTestsController(config, session)
		commands := 0
		executor := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			commands++
			return core.CommandOutput{}, nil
		}}
		_, _, statusErr := controller.SessionGitStatus(session.ID, executor)
		_, _, workingErr := controller.SessionWorkingContext(session.ID, executor)
		_, layoutErr := controller.SessionExportLayout(session.ID, executor)
		for name, err := range map[string]error{"git status": statusErr, "working context": workingErr, "export layout": layoutErr} {
			if err == nil || !strings.Contains(err.Error(), "has no live target") {
				t.Errorf("%s of a %s %s session that keeps its locator: got %v, want the no-live-target refusal", name, state, left.kind, err)
			}
		}
		if commands != 0 {
			t.Errorf("%d commands reached the %s %s session's target", commands, state, left.kind)
		}
	}
}

func TestRuntimeRefusals(t *testing.T) {
	c := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	c.Config.Targets["retired"] = core.TargetTemplateAwsEc2{}
	recorded := core.TargetRuntimeSettingsFromTemplate(lifecycleDPodmanTemplate())
	session := core.SessionRecord{
		ID: "running", State: core.SessionStateRunning, Target: core.TargetLocatorLocalPodman{},
		TargetTemplateID: "removed", TargetRuntime: &recorded,
	}
	c.State.Sessions.Insert(session.ID, session)

	check := func(name string, err, expected error) {
		t.Run(name, func(t *testing.T) {
			want, ok := core.RefusalOf(expected)
			if !ok {
				t.Fatalf("expected a refusal, got %v", expected)
			}
			if got, ok := core.RefusalOf(err); !ok || !got.Equal(want) || got.Words().IsZero() {
				t.Fatalf("got %T %v, want translated refusal %v", err, err, want)
			}
		})
	}
	executor := noDockerExecutor()
	_, missing := c.Config.EnsureTargetEnabled("removed")
	_, legacy := c.Config.EnsureTargetEnabled("retired")
	_, err := c.TestTarget("retired", executor)
	check("legacy", err, legacy)
	t.Run("malformed", func(t *testing.T) {
		const path = "/private/host/path"
		_, err := c.TestTarget(path, executor)
		if got, ok := core.RefusalOf(err); !ok || strings.Contains(got.Message(), path) {
			t.Fatalf("expected a refusal without the host path, got %T %v", err, err)
		}
	})
	_, unknown := c.TestTarget("removed", executor)
	_, preflight := c.PreflightNewSession("project", "removed", nil, executor)
	_, resolve := c.ResolveInputPath("removed", ".", executor)
	_, worktree := c.ManagedWorktreeOptions("removed", ".", executor)
	_, complete := c.CompletePath(core.CompletionHostTarget{ID: "removed"}, ".", core.CompletionKindDirectories, executor)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unknown", unknown}, {"preflight", preflight}, {"resolve", resolve},
		{"directory", c.ValidateProjectDirectory("removed", ".", executor)},
		{"worktree", worktree}, {"complete", complete},
	} {
		check(tc.name, tc.err, missing)
	}
	for _, id := range []string{session.ID, "missing"} {
		_, upgrade := c.PlanContainerUpgrade(id, "op", executor, nil)
		_, resize := c.PlanContainerResize(id, &core.ContainerSettingsChange{})
		_, _, settings := c.PlanContainerSettingsReplacement(id, "op", &core.ContainerSettingsChange{}, executor, nil)
		_, validate := c.ValidateSessionContainerSettings(id, nil, nil, executor)
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"upgrade", upgrade}, {"resize", resize}, {"settings", settings}, {"validate", validate},
		} {
			name := tc.name + "/" + id
			if id == session.ID {
				check(name, tc.err, missing)
				continue
			}
			t.Run(name, func(t *testing.T) {
				if got, ok := core.RefusalOf(tc.err); !ok || got.Kind() != core.RefusalKindPrecondition {
					t.Fatalf("expected a precondition, got %T %v", tc.err, tc.err)
				}
			})
		}
	}
	session.TargetRuntime = nil
	_, err = c.prepareProvisioningPlan(session.ID, &session, executor, core.FixedGithubToken(nil))
	check("provision", err, missing)
}

func TestSessionGitStatusOmitsHostPath(t *testing.T) {
	project := core.LocalPathFixture("/home/dev/project")
	session := RawSessionOn("localhost", project)
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/home/dev/workers/" + session.ID)}
	config := worktreeTestsLocalBareConfig()
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, "/profile")
	controller := worktreeTestsController(config, session)
	const path = "/private/host/config"
	const ownership = "fatal: detected dubious ownership in repository at '" + path + "'"
	for _, tc := range []struct {
		name     string
		code     int
		stderr   string
		want     core.GitStatusProblem
		guidance string
	}{
		{"ownership", 128, ownership, core.GitStatusDubiousOwnership, "safe.directory"},
		{"git directory", 128, "fatal: this operation must be run in a work tree", core.GitStatusBareRepository, "choisissez le répertoire"},
		{"bare", 128, "fatal: cannot use bare repository '" + path + "'", core.GitStatusBareRepository, "choisissez le répertoire"},
		{"config", 128, "fatal: bad config line 1 in file " + path, core.GitStatusUnreadable, ""},
		{"other exit", 2, ownership, core.GitStatusUnreadable, ""},
		{"plain", 128, "fatal: not a git repository (or any of the parent directories): .git", core.GitStatusPlainFolder, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
				return core.CommandOutput{Status: tc.code, Stderr: []byte("Welcome to " + path + "\n" + tc.stderr + "\n")}, nil
			}}
			check := func(result any, cwd string, problem core.GitStatusProblem, unread bool) {
				t.Helper()
				data, err := json.Marshal(result)
				requireNoError(t, err)
				message := problem.MessageIn(l10n.For("fr"))
				if cwd != project || unread != (tc.want != core.GitStatusPlainFolder) || problem != tc.want {
					t.Errorf("cwd = %q, unread = %t, problem = %q, want %q", cwd, unread, problem, tc.want)
				}
				if strings.Contains(string(data), path) || strings.Contains(message, path) {
					t.Errorf("private diagnostic in %s or %q", data, message)
				}
				if !strings.Contains(message, tc.guidance) || message == problem.MessageIn(l10n.For("en")) {
					t.Errorf("missing French guidance in %q", message)
				}
			}
			status, unread, err := controller.SessionGitStatus(session.ID, executor)
			requireNoError(t, err)
			check(status, status.Checkout, status.Problem, unread)
			context, unread, err := controller.SessionWorkingContext(session.ID, executor)
			requireNoError(t, err)
			check(context, context.Cwd, context.Problem, unread)
		})
	}
}

func TestPlanContainerResize(t *testing.T) {
	unlimited := lifecycleDPodmanTemplate()
	sized := unlimited
	cpus, memory := "6", "12g"
	sized.ContainerTemplate.CPUs, sized.ContainerTemplate.Memory = &cpus, &memory
	defaultSize := core.SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 12 << 30}
	small := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	applied := &core.ContainerSettings{ResourceAllocation: small}
	cow := []core.AdditionalMount{{Source: "/src", Destination: "/src", Access: core.MountAccessCow}}
	parent := "owner"
	for _, tc := range []struct {
		name     string
		template core.TargetTemplateLocalPodman
		applied  *core.ContainerSettings
		owner    *string
		change   core.ContainerSettingsChange
		want     core.SessionResourceAllocation
	}{
		{name: "clear to target default", template: sized, applied: applied, want: defaultSize},
		{name: "retry conservative charge", template: unlimited, applied: applied, change: core.ContainerSettingsChange{ResourceAllocation: small}, want: small},
		{name: "restore after interrupted shrink requires replacement", template: sized, applied: &core.ContainerSettings{ResourceAllocation: defaultSize, UnconfirmedResize: &small}},
		{name: "default already applied", template: sized, applied: &core.ContainerSettings{ResourceAllocation: defaultSize}},
		{name: "clear to unlimited requires replacement", template: unlimited, applied: applied},
		{name: "mount edit", template: sized, applied: applied, change: core.ContainerSettingsChange{Mounts: cow}},
		{name: "borrowed container", template: sized, applied: applied, owner: &parent},
		{name: "unknown applied settings", template: sized},
		{name: "unchanged COW mount", template: unlimited, applied: &core.ContainerSettings{AdditionalMounts: cow}, change: core.ContainerSettingsChange{Mounts: cow, ResourceAllocation: small}, want: small},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
			c.Config.Targets["podman"] = tc.template
			recorded := core.TargetRuntimeSettingsFromTemplate(unlimited)
			recorded.ContainerSettings = tc.applied
			session := core.SessionRecord{ID: "session", State: core.SessionStateRunning, TargetTemplateID: "podman", TargetRuntime: &recorded,
				Target: core.TargetLocatorLocalPodman{ContainerID: "live", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}, BorrowedFrom: tc.owner}}
			c.State.Sessions.Insert(session.ID, session)
			plan, err := c.PlanContainerResize(session.ID, &tc.change)
			requireNoError(t, err)
			if tc.want == nil {
				if plan != nil {
					t.Fatalf("unexpected resize %+v", plan)
				}
				return
			}
			if plan == nil || plan.Backend.ContainerID != "live" || plan.Size != tc.want {
				t.Fatalf("resize %+v, want live container at %+v", plan, tc.want)
			}
			if tc.change.ResourceAllocation == nil {
				recorded.ContainerSettings = &core.ContainerSettings{ResourceAllocation: plan.Size}
				c.State.Sessions.Insert(session.ID, session)
				_, replace, err := c.PlanContainerSettingsReplacement(session.ID, "op", &tc.change, noDockerExecutor(), nil)
				requireNoError(t, err)
				if replace {
					t.Fatal("clearing an applied default should not replace the container")
				}
			}
		})
	}
}

func TestSettingsReplacementChargesTheTargetDefault(t *testing.T) {
	if !taInChild(t, "MJ_REPLACEMENT_DEFAULT_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	template := lifecycleDPodmanTemplate()
	template.ContainerTemplate.CPUs = backendStr("6")
	template.ContainerTemplate.Memory = backendStr("12g")
	want := core.SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 12 << 30}
	session := store.CheckpointTestSession("replace-default")
	session.Target = core.TargetLocatorLocalPodman{ContainerID: "live", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	recorded := core.TargetRuntimeSettingsFromTemplate(template)
	recorded.ContainerSettings = &core.ContainerSettings{ResourceAllocation: core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}}
	session.TargetRuntime = &recorded
	session.AdditionalMounts = []core.AdditionalMount{{Source: "/src", Destination: "/src", Access: core.MountAccessRw}}
	change := core.ContainerSettingsChange{Mounts: session.AdditionalMounts}
	var plan targets.RetainedContainer
	requireNoError(t, plan.ApplySettings(nil, &change, "/workspace", &template.ContainerTemplate))
	if !plan.ReplacesSettings() || plan.ReplacementSize() != want {
		t.Fatalf("replacement did not select target defaults: %v", plan.ReplacementSize())
	}
	requireNoError(t, store.SaveSession(&session))
	c := Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	c.Config.Targets[session.TargetTemplateID] = template
	c.State.Sessions.Insert(session.ID, session)
	requireNoError(t, c.RecordContainerUpgrade(session.ID, &plan))
	saved, err := store.LoadSessionRecord(session.ID)
	requireNoError(t, err)
	if saved.ResourceAllocation != nil || saved.TargetRuntime.ContainerSettings.ResourceAllocation != want {
		t.Errorf("override = %v, applied = %v, want nil and %v", saved.ResourceAllocation, saved.TargetRuntime.ContainerSettings.ResourceAllocation, want)
	}
	charges := core.HostContainerCharges(func(p core.ContainerPlacement) bool {
		return p.HostID == core.LocalCapacityHostID
	}, nil, nil, []*core.SessionRecord{saved}, nil)
	capacity := core.ComputeHostContainerCapacity(core.HostContainerSize{Cpus: 16, MemoryBytes: 32 << 30}, false, charges)
	if !capacity.Complete || capacity.Committed != core.HostContainerSize(want) {
		t.Errorf("capacity after replacement = %+v", capacity)
	}
	resize, err := c.PlanContainerResize(session.ID, &change)
	requireNoError(t, err)
	if resize != nil {
		t.Fatal("saving the same settings would resize the replacement again")
	}
}
