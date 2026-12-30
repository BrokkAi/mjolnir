// Port of golden_doctor_reports_external_aws_ssh_docker_and_podman_observations
// of mj-setup/src/doctor/tests.rs: the one whole-run report that exercises the
// SSH, Docker, Nitro, Git, Bedrock, machine, sshd and worker checks together.

package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func nitroReport(pool uint64, firecracker string) string {
	free := uint64(0)
	if pool > 4098 {
		free = pool - 4098
	}
	return fmt.Sprintf(`{"engine_version":"2.70.0","state_format":1,"firecracker_version":%q,"crane_path":"/usr/local/bin/crane","crane_version":"v0.20.3","architecture":"x86_64","kernel_version":"6.18.56-126.188.amzn2023","memory_pool_total_mib":%d,"memory_pool_free_mib":%d,"slots_in_use":1,"slots_total":80,"cpus":16}`, firecracker, pool, free)
}

func TestGoldenDoctorReportsExternalAWSSSHDockerAndPodmanObservations(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "")
	ssh := core.SshTarget{Destination: "dev@docker.example.test", SSHArgs: []string{}}
	docker := newFakeExecutor(
		respond(output("")),
		respond(output(rootlessDockerInfo)),
		respond(output(`[{"Id":"sha256:0123456789abcdef","RepoTags":["ghcr.io/example/dev:1.2.3"],"Config":{"Labels":{"org.brokk.mjolnir.worker-build":"2.0.0+aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}]`)),
	)
	dockerCheck := sshDockerCheck("remote-docker", &ssh, "ghcr.io/example/dev:1.2.3", newSSHReachability(docker), docker, false)
	localDocker := LocalDockerRuntimeCheck(newFakeExecutor(respond(output(rootlessDockerInfo))))
	dockerCommands := docker.seen()
	if len(dockerCommands) != 3 {
		t.Fatalf("%d", len(dockerCommands))
	}
	for _, command := range dockerCommands {
		if command.Program != "ssh" {
			t.Fatalf("%q", command.Program)
		}
	}
	lastArg := func(command core.CommandSpec) string { return command.Args[len(command.Args)-1] }
	if got := lastArg(dockerCommands[0]); got != "'true'" {
		t.Fatalf("%q", got)
	}
	if !strings.Contains(lastArg(dockerCommands[1]), "'docker' 'info' '--format'") {
		t.Fatalf("%q", lastArg(dockerCommands[1]))
	}
	if !strings.Contains(lastArg(dockerCommands[2]), "'docker' 'image' 'inspect'") {
		t.Fatalf("%q", lastArg(dockerCommands[2]))
	}

	// A Nitro host reports the memory pool reserved for sandboxes; a host with
	// no pool is told how to get one.
	nitroSSH := core.SshTarget{Destination: "ec2-user@nitro.example.test", SSHArgs: []string{}}
	nitroConfig := core.DefaultConfig()
	base := "ghcr.io/example/dev:1.2.3"
	present := "ghcr.io/example/present:1"
	missing := "ghcr.io/example/missing:1"
	nitroConfig.Images.Bundles = map[string]map[string]string{}
	for _, entry := range [][2]string{{"available", present}, {"unavailable", missing}} {
		id, image := entry[0], entry[1]
		nitroConfig.Bundles[id] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{}}
		nitroConfig.Images.Bundles[id] = map[string]string{"linux/amd64": image}
	}
	nitroUser := "ec2-user"
	for _, id := range []string{"nitro-ready", "nitro-fresh", "nitro-no-pool"} {
		nitroConfig.Targets[id] = core.TargetTemplateSshNitro{
			SSH:               core.SshConnection{Host: "nitro.example.test", User: &nitroUser, ExtraArgs: []string{}},
			ContainerTemplate: container(base),
		}
	}
	nitro := newFakeExecutor(
		respond(output("")),
		respond(output(nitroReport(49152, "1.18.0"))),
		respond(output("sha256:0123456789abcdef\n")),
		respond(output("sha256:9876543210fedcba\n")),
		respond(failed("ghcr.io/example/missing:1: image not known")),
	)
	nitroCheck := sshNitroCheck(&nitroConfig, "nitro-ready", &nitroSSH, newSSHReachability(nitro), nitro, false)
	nitroCommands := nitro.seen()
	if len(nitroCommands) != 5 {
		t.Fatalf("%d", len(nitroCommands))
	}
	for _, command := range nitroCommands {
		if command.Program != "ssh" {
			t.Fatalf("%q", command.Program)
		}
	}
	// The engine runs as root from the installed worker, whose path comes
	// from one constant, and the verbs reach it unchanged.
	for _, entry := range []struct {
		command core.CommandSpec
		verbs   string
	}{
		{nitroCommands[1], "'info' '--format' 'json'"},
		{nitroCommands[2], "'ghcr.io/example/dev:1.2.3'"},
		{nitroCommands[3], "'ghcr.io/example/present:1'"},
		{nitroCommands[4], "'ghcr.io/example/missing:1'"},
	} {
		remote := lastArg(entry.command)
		if !strings.Contains(remote, "exec sudo -n \"$HOME/.local/share/hel/microvm/hel\" microvm") {
			t.Fatal(remote)
		}
		if !strings.HasSuffix(remote, entry.verbs) && !strings.Contains(remote, entry.verbs) {
			t.Fatal(remote)
		}
	}
	noPool := newFakeExecutor(respond(output("")), respond(output(nitroReport(0, "1.18.0"))))
	nitroMissingEngine := newFakeExecutor(
		respond(output("")),
		respond(failed("sh: 1: exec: /home/ec2-user/.local/share/hel/microvm/hel: not found")),
	)
	nitroMissingEngineCheck := sshNitroCheck(&nitroConfig, "nitro-fresh", &nitroSSH, newSSHReachability(nitroMissingEngine), nitroMissingEngine, false)
	nitroNoPoolCheck := sshNitroCheck(&nitroConfig, "nitro-no-pool", &nitroSSH, newSSHReachability(noPool), noPool, false)

	podman := newFakeExecutor(respond(output(
		"keys.used=174\nkeys.quota=200\nkeys.max=1000\ninotify.max_user_instances=8192\nmaxstartups=10:30:100\n",
	)))
	podmanCheck := sshPodmanLimitsCheck("remote-podman", &ssh, podman)
	podmanCommands := podman.seen()
	if podmanCommands[0].Purpose != "read ssh-podman host limits" {
		t.Fatalf("%q", podmanCommands[0].Purpose)
	}
	if podmanCommands[0].Program != "ssh" {
		t.Fatalf("%q", podmanCommands[0].Program)
	}
	if script := lastArg(podmanCommands[0]); !strings.Contains(script, "/proc/key-users") || !strings.Contains(script, "maxstartups") {
		t.Fatal(script)
	}

	missingSSH := newFakeExecutor(respondErr(ioNotFoundWith("ssh executable is unavailable")))
	missingSSHCheck := sshPodmanLimitsCheck("missing-ssh", &ssh, missingSSH)
	config := core.DefaultConfig()
	config.Subagents.MaxConcurrent = 3
	disabledReviewer := core.NewHarnessProfile(core.HarnessKindCodex, "/home/example/.codex")
	disabledReviewer.Enabled = false
	config.Profiles["disabled-reviewer"] = disabledReviewer
	subagentChecks := subagentPolicyChecks(configStatus{Value: &config})
	checks := []DoctorCheck{
		dockerCheck,
		localDocker,
		nitroCheck,
		nitroMissingEngineCheck,
		nitroNoPoolCheck,
		podmanCheck,
		missingSSHCheck,
	}
	checks = append(checks, subagentChecks...)

	// External Git distributions vary their version suffixes. Exercise the
	// complete report, including failures, rather than just the parser.
	for _, response := range []fakeResponse{
		respond(output("git version 2.25.1\n")),
		respond(output("git version 2.39.4\n")),
		respond(output("git version 2.39.5\n")),
		respond(output("git version 2.39.5 (Apple Git-154)\n")),
		respond(output("git version 2.47.1.windows.1\n")),
		respond(output("unexpected version output\n")),
		respond(failed("Git installation is broken")),
		respondErr(errors.New("git executable is unavailable")),
	} {
		executor := newFakeExecutor(response)
		checks = append(checks, gitChecks(configStatus{Err: configGapMissing{}}, newSSHReachability(executor), executor)...)
		commands := executor.seen()
		if commands[0].Program != "git" {
			t.Fatalf("%q", commands[0].Program)
		}
		if !slices.Equal(commands[0].Args, []string{"--version"}) {
			t.Fatalf("%q", commands[0].Args)
		}
	}
	gitSSH := sshConnection()
	gitSSH.ExtraArgs = []string{"-o", "StrictHostKeyChecking=accept-new"}
	remoteGit := configWith(targetEntry{"builder", core.TargetTemplateSshBare{
		SSH:             gitSSH,
		Permissions:     core.PermissionModeYolo,
		WorkspacePrefix: core.DefaultWorkspacePrefix,
	}})
	executor := newFakeExecutor(
		respond(output("git version 2.43.0\n")),
		respond(output("git version 2.25.1\n")),
	)
	// The host answers its access check, which has an executor of its own.
	gitChecksResult := gitChecks(configStatus{Value: &remoteGit}, newSSHReachability(newFakeExecutor(respond(output("")))), executor)
	if AllReady(gitChecksResult) {
		t.Fatal("an old remote Git is not ready")
	}
	if gitChecksResult[1].ID != "git.ssh-bare:builder" {
		t.Fatalf("%q", gitChecksResult[1].ID)
	}
	encoded, err := json.Marshal(gitChecksResult)
	if err != nil {
		t.Fatal(err)
	}
	var asJSON []map[string]any
	if err := json.Unmarshal(encoded, &asJSON); err != nil {
		t.Fatal(err)
	}
	if asJSON[1]["status"] != "fixable" {
		t.Fatalf("%v", asJSON[1]["status"])
	}
	if remediation, ok := asJSON[1]["remediation"].(string); !ok || !strings.Contains(remediation, "2.39.5") {
		t.Fatalf("%v", asJSON[1]["remediation"])
	}
	commands := executor.seen()
	if commands[1].Program != "ssh" {
		t.Fatalf("%q", commands[1].Program)
	}
	if !slices.Equal(commands[1].Args[:2], []string{"-o", "StrictHostKeyChecking=yes"}) {
		t.Fatalf("%q", commands[1].Args)
	}
	if !strings.HasSuffix(lastArg(commands[1]), "'git' '--version'") {
		t.Fatalf("%q", lastArg(commands[1]))
	}
	checks = append(checks, gitChecksResult...)

	home := t.TempDir()
	claude := core.NewHarnessProfile(core.HarnessKindClaude, home)
	claude.Environment = core.EnvironmentFromMap(map[string]string{
		"CLAUDE_CODE_USE_BEDROCK": "1",
		"AWS_PROFILE":             "example-bedrock",
		"AWS_REGION":              "us-east-1",
	})
	if !accounts.HarnessIsAuthenticatedWithExecutor(&claude, core.ProfileOnlySite(core.ThisMachineOS()), newFakeExecutor()) {
		t.Fatal("a Bedrock profile is authenticated by its AWS credential chain")
	}
	if _, _, err := core.LoginCommand(&claude, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}); err == nil || !strings.Contains(err.Error(), "Amazon Bedrock") {
		t.Fatalf("%v", err)
	}
	if claude.AuthScheme().UsesNativeLoginFile() {
		t.Fatal("a Bedrock profile has no native login file")
	}
	if _, ok := claude.CredentialExpiry([]byte("{}")); ok {
		t.Fatal("no expiry")
	}
	if _, ok := claude.CredentialFreshness([]byte("{}")); ok {
		t.Fatal("no freshness")
	}
	aws := newFakeExecutor(
		respond(output(`{"Account":"123456789012"}`)),
		respond(failed("Unable to locate credentials")),
		respondErr(errors.New("helper unavailable")),
	)
	config.Profiles["bedrock"] = claude
	// One probe a round: doctor asks once for each system sessions can run on,
	// and only localhost is offered. An empty offer would include every
	// configured runtime, including Linux containers on Windows.
	oneHost := offeredTargets(&config, nil)
	for range 3 {
		for _, check := range harnessChecks(configStatus{Value: &config}, &oneHost, aws) {
			if check.ID == "harness.profile:bedrock" {
				checks = append(checks, check)
			}
		}
	}
	for i, command := range aws.seen() {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		if command.Program != executable || !slices.Equal(command.Args, []string{targets.AWSHelperArg}) || !command.SensitiveOutput {
			t.Fatalf("unexpected helper command: %+v", command)
		}
		if !mapsEqual(command.Env, claude.Environment.Resolved(core.ThisMachineOS())) {
			t.Fatalf("%v != %v", command.Env, claude.Environment.Resolved(core.ThisMachineOS()))
		}
		if string(aws.inputs[i]) != `{"identity":true}` {
			t.Fatalf("request: %s", aws.inputs[i])
		}
	}
	// A disabled Bedrock switch still uses Claude's native login.
	native := claude
	native.Environment.Insert("CLAUDE_CODE_USE_BEDROCK", "0")
	if !native.AuthScheme().UsesNativeLoginFile() {
		t.Fatal("a disabled Bedrock switch still uses Claude's native login")
	}
	program, arguments, err := core.LoginCommand(&native, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}})
	if err != nil {
		t.Fatal(err)
	}
	if program != "claude" {
		t.Fatalf("%q", program)
	}
	if !slices.Equal(arguments, []string{"auth", "login"}) {
		t.Fatalf("%q", arguments)
	}
	if got := profileQuotaSource(&native); got != "Claude subscription quota" {
		t.Fatalf("%q", got)
	}

	// A machine no runtime runs on is asked what it could run, each SSH
	// host in one call: one runs a worker and Docker, one does not answer,
	// one can run nothing Mjolnir supports, and an EC2 template is checked
	// against AWS as a launch checks it.
	machines := core.DefaultConfig()
	dev := "dev"
	for _, entry := range [][2]string{
		{"builder", "builder.example.test"},
		{"laptop", "laptop.example.test"},
		{"pi", "pi.example.test"},
	} {
		machines.Machines[mustMachineID(t, entry[0])] = core.MachineSsh{
			SSH:             core.SshConnection{Host: entry[1], User: &dev, ExtraArgs: []string{}},
			WorkspacePrefix: core.DefaultWorkspacePrefix,
		}
	}
	machines.Machines[mustMachineID(t, "spot")] = core.MachineAwsEc2{
		Region:         "us-east-2",
		LaunchTemplate: "lt-0123456789abcdef0",
		SSHUser:        "ubuntu",
		AddressSource:  core.AwsAddressSourcePublicDNS,
		SSHArgs:        []string{},
	}
	podmanMissing := targets.SSHPodmanProbeFixture([]targets.ProbeFixture{
		{Name: "version", Status: 127, Stdout: "", Stderr: "sh: 1: podman: not found"},
	})
	probes := newFakeExecutor(
		// builder
		respond(output(string(machineProbeFixture(
			machineProbeResult{"platform", 0, []byte("Linux x86_64\n"), ""},
			machineProbeResult{"podman", 0, podmanMissing, ""},
			machineProbeResult{"docker", 0, []byte(`{"ServerVersion":"27.5.1","OSType":"linux"}`), ""},
		)))),
		// laptop
		respond(core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte("Host key verification failed.")}),
		// pi
		respond(output(string(machineProbeFixture(
			machineProbeResult{"platform", 0, []byte("Linux riscv64\n"), ""},
			machineProbeResult{"podman", 0, podmanMissing, ""},
			machineProbeResult{"docker", 127, []byte(""), "bash: line 1: docker: command not found"},
		)))),
		respond(output("%PROCESSOR_ARCHITECTURE%\n")),
	)
	checks = append(checks, machineRuntimeChecks(configStatus{Value: &machines}, probes)...)
	if len(probes.responses) != 0 {
		t.Fatalf("%d responses left", len(probes.responses))
	}
	programs := []string{}
	for _, command := range probes.seen() {
		programs = append(programs, command.Program)
	}
	if !slices.Equal(programs, []string{"ssh", "ssh", "ssh", "ssh"}) {
		t.Fatalf("one SSH call per host plus cmd confirmation for pi: %q", programs)
	}

	for _, response := range []fakeResponse{
		respond(failed("sudo: a password is required")),
		respond(output("maxsessions 10\nmaxstartups 10:30:100\n")),
		respond(output("maxsessions 200\nmaxstartups 100:30:300\n")),
		respond(output("maxsessions 1000\nmaxstartups 10:30:100\n")),
		respond(output("maxsessions 10\nmaxstartups 500:10:1000\n")),
		respond(output("maxsessions 200\nmaxstartups 100:30:300\nusedns yes\n")),
	} {
		checks = append(checks, sshdCheck("remote", &ssh, newFakeExecutor(response)))
	}

	// Go's cache on the home volume while mbx keeps its own on a larger one.
	checks = append(checks, toolCacheVolumeCheck(buildcache.ToolCacheVolumes{
		ToolsDirectory: "/home/dev/.cache/mjolnir/build",
		ToolsFree:      3 << 30,
		MbxDirectory:   "/mnt/fast/mbx-cache",
		MbxFree:        900 << 30,
	}))

	foreign := "linux/arm64"
	if runtime.GOARCH == "arm64" {
		foreign = "linux/amd64"
	}
	configPath := filepath.Join(home, "project-images.toml")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf(`version = %d
[bundles.assigned]
primary_repo = "app"
[[bundles.assigned.repositories]]
id = "app"
github = "BrokkAi/mjolnir"
destination = "app"
[images.bundles.assigned]
"%s" = "registry.example.test/project:foreign"
[targets.native]
kind = "podman"
`, core.ConfigVersion, foreign)), 0o666); err != nil {
		t.Fatal(err)
	}
	assigned := mustLoadConfig(t, configPath)
	// Hard-won: 536fd7df7: doctor warned about foreign-platform images on a native target with no platform key.
	for _, check := range workerBinaryChecks(configStatus{Value: &assigned}) {
		if strings.HasPrefix(check.ID, "worker.bundle:native:assigned:") {
			checks = append(checks, check)
		}
	}

	for index := range checks {
		checks[index].Detail = strings.ReplaceAll(checks[index].Detail, home, "/profiles/claude-bedrock")
		// The running build's worker identity changes with every commit.
		checks[index].Detail = strings.ReplaceAll(checks[index].Detail, core.WorkerBuildID(), "<this build>")
	}

	var rendered bytes.Buffer
	if err := RenderHuman(checks, &rendered); err != nil {
		t.Fatalf("render doctor checks: %v", err)
	}
	core.AssertGolden(t, "testdata", "doctor-external-runtime-checks", rendered.String())
}

func mapsEqual(left map[string]string, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if other, ok := right[key]; !ok || other != value {
			return false
		}
	}
	return true
}
