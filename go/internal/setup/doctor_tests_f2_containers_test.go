// Port of mj-setup/src/doctor/tests.rs: the Docker and Podman check tests.

package setup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// f2StatusOf is Rust's `Ok(&config)`.
func f2StatusOf(config core.Config) configStatus {
	return harnessStatusOf(&config, nil)
}

type f2CheckStatus struct {
	id     string
	status CheckStatus
}

func f2CheckStatuses(checks []DoctorCheck) []f2CheckStatus {
	statuses := make([]f2CheckStatus, 0, len(checks))
	for _, check := range checks {
		statuses = append(statuses, f2CheckStatus{check.ID, check.Status})
	}
	return statuses
}

func f2CheckIDs(checks []DoctorCheck) []string {
	ids := make([]string, 0, len(checks))
	for _, check := range checks {
		ids = append(ids, check.ID)
	}
	return ids
}

// f2LoadConfig loads a config.toml holding targetBlocks, as the daemon reads
// one, so `enabled = false` arrives the way a user writes it.
func f2LoadConfig(t *testing.T, targetBlocks string) core.Config {
	return f2ConfigAt(t, targetBlocks, filepath.Join(t.TempDir(), "config.toml"))
}

func f2ConfigAt(t *testing.T, targetBlocks, path string) core.Config {
	t.Helper()
	body := fmt.Sprintf("version = %d\n\n%s", core.ConfigVersion, targetBlocks)
	if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
		t.Fatal(err)
	}
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func f2Remediation(check DoctorCheck) (string, bool) {
	if check.Remediation == nil {
		return "", false
	}
	return *check.Remediation, true
}

func TestAMissingDockerIsReportedAsNotInstalled(t *testing.T) {
	executor := newFakeExecutor(respondErr(fmt.Errorf("run docker for check Docker daemon: %w", fs.ErrNotExist)))

	check := LocalDockerRuntimeCheck(executor)

	if check.Status != CheckStatusFixable {
		t.Fatalf("status %v", check.Status)
	}
	if check.Detail != "Docker is not installed on this host." {
		t.Fatalf("detail %q", check.Detail)
	}
	if remediation, ok := f2Remediation(check); !ok || !strings.HasPrefix(remediation, "Install Docker") {
		t.Fatalf("%v", check.Remediation)
	}
}

// The dashboard lists the built-in `docker` target (and downloads its image)
// without any configured Docker target. Doctor checks the same target set:
// it probes Docker and the image for the built-in target, and when Docker
// is missing it reports the built-in target as unavailable, not as a fault.
// Hard-won: ecc10219: doctor omitted the built-in Docker target that the dashboard already listed and checked.
func TestDockerChecksCoverTheBuiltInDockerTargetTheDashboardLists(t *testing.T) {
	executor := newFakeExecutor(
		respond(output(rootlessDockerInfo)),
		respond(output("image metadata\n")),
	)
	checks := dockerChecks(f2StatusOf(core.DefaultConfig()), executor, false)
	want := []f2CheckStatus{
		{"runtime.docker", CheckStatusWarning},
		{"runtime.docker.image:docker", CheckStatusReady},
	}
	if got := f2CheckStatuses(checks); !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}

	missingImage := newFakeExecutor(
		respond(output(`{"ServerVersion":"29.0.1","OSType":"linux"}`)),
		respond(failed("")),
	)
	checks = dockerChecks(f2StatusOf(core.DefaultConfig()), missingImage, false)
	if checks[1].Status != CheckStatusWarning {
		t.Fatalf("the dashboard downloads a built-in target's image itself: %s", checks[1].Detail)
	}

	checks = dockerChecks(f2StatusOf(core.DefaultConfig()), alwaysFailingExecutor(), false)
	if len(checks) != 1 {
		t.Fatalf("%d checks", len(checks))
	}
	if checks[0].Status != CheckStatusUnsupported {
		t.Fatalf("status %v", checks[0].Status)
	}
	if !strings.Contains(checks[0].Detail, "built-in `docker` target") {
		t.Fatal(checks[0].Detail)
	}
	if !AllReady(checks) {
		t.Fatal("not all ready")
	}

	configured := configWith(targetEntry{"docker", core.TargetTemplateLocalDocker{
		ContainerTemplate: container("ghcr.io/example/dev:1"),
	}})
	checks = dockerChecks(f2StatusOf(configured), alwaysFailingExecutor(), false)
	if checks[0].Status != CheckStatusFixable {
		t.Fatal("a target the user configured is still a fault to fix")
	}
	if checks[0].Remediation == nil {
		t.Fatal("no remediation")
	}
	if AllReady(checks) {
		t.Fatal("all ready")
	}

	available := newFakeExecutor(
		respond(output(`{"ServerVersion":"29.0.1","OSType":"linux"}`)),
		respond(output("image metadata\n")),
		respond(output("image metadata\n")),
	)
	checks = dockerChecks(f2StatusOf(configured), available, false)
	for _, check := range checks {
		if check.Status != CheckStatusReady {
			t.Fatalf("%+v", checks)
		}
	}
	if !AllReady(checks) {
		t.Fatal("not all ready")
	}
}

// Launch finding R3-3: a Setup save once wrote the built-in `[targets.docker]`
// and `[targets.podman]` blocks into config.toml, and doctor then reported a
// missing engine as a fault to fix. A block identical to the built-in target
// is still the built-in target.
// Hard-won: f15ebc51: Setup saved an unchanged built-in target and doctor wrongly treated it as user configured.
func TestATargetBlockIdenticalToABuiltInIsStillTreatedAsBuiltIn(t *testing.T) {
	written := configWith(
		targetEntry{"docker", core.TargetTemplateLocalDocker{
			ContainerTemplate: container(core.DefaultSessionImage),
		}},
		targetEntry{"podman", core.TargetTemplateLocalPodman{
			ContainerTemplate: container(core.DefaultSessionImage),
		}},
	)
	docker := dockerChecks(f2StatusOf(written), alwaysFailingExecutor(), false)
	if len(docker) != 1 {
		t.Fatalf("%d checks", len(docker))
	}
	if docker[0].Status != CheckStatusUnsupported {
		t.Fatalf("%v: %s", docker[0].Status, docker[0].Detail)
	}
	if !strings.Contains(docker[0].Detail, "built-in `docker` target") {
		t.Fatal(docker[0].Detail)
	}
	platform := targets.ApplePlatform{Kind: targets.ApplePlatformLinux}
	if runtime.GOOS == "darwin" {
		platform = targets.ApplePlatform{Kind: targets.ApplePlatformMacos, Architecture: "aarch64", MajorVersion: 26}
	}
	podman := podmanChecks(f2StatusOf(written), alwaysFailingExecutor(), false, &platform)
	if len(podman) != 1 {
		t.Fatalf("%d checks", len(podman))
	}
	if podman[0].Status != CheckStatusUnsupported {
		t.Fatalf("%v: %s", podman[0].Status, podman[0].Detail)
	}

	missingImage := newFakeExecutor(
		respond(output(`{"ServerVersion":"29.0.1","OSType":"linux"}`)),
		respond(failed("")),
	)
	checks := dockerChecks(f2StatusOf(written), missingImage, false)
	if checks[1].Status != CheckStatusWarning {
		t.Fatalf("%v: %s", checks[1].Status, checks[1].Detail)
	}
}

// A runtime the user switched off with `enabled = false` is not one a
// session can use, so doctor neither counts it as configured nor checks its
// image: a missing engine stays the built-in target's unavailability, as the
// dashboard shows it, and does not fail doctor (#2901). A runtime of the same
// engine that is still on keeps the engine a fault to fix.
func TestASwitchedOffRuntimeDoesNotMakeItsEngineAFaultToFix(t *testing.T) {
	// One switched-off runtime takes the standard name and replaces the
	// built-in target; the other has a name of its own beside it.
	switchedOff := f2LoadConfig(t,
		"[targets.podman]\nkind = \"podman\"\nimage = \"ghcr.io/example/off:1\"\nenabled = false\n\n"+
			"[targets.docker-off]\nkind = \"docker\"\nimage = \"ghcr.io/example/off:1\"\nenabled = false\n",
	)
	platform := targets.ApplePlatform{Kind: targets.ApplePlatformLinux}
	if runtime.GOOS == "darwin" {
		platform = targets.ApplePlatform{Kind: targets.ApplePlatformMacos, Architecture: "aarch64", MajorVersion: 26}
	}
	for _, checks := range [][]DoctorCheck{
		dockerChecks(f2StatusOf(switchedOff), alwaysFailingExecutor(), false),
		podmanChecks(f2StatusOf(switchedOff), alwaysFailingExecutor(), false, &platform),
	} {
		if len(checks) != 1 || checks[0].Status != CheckStatusUnsupported || !AllReady(checks) {
			t.Fatalf("a switched-off runtime is not a fault to fix: %+v", checks)
		}
	}

	// With Docker running, only the built-in target's image is checked.
	running := newFakeExecutor(
		respond(output(`{"ServerVersion":"29.0.1","OSType":"linux"}`)),
		respond(failed("")),
		respond(output("image metadata\n")),
	)
	checks := dockerChecks(f2StatusOf(switchedOff), running, false)
	if got, want := f2CheckIDs(checks), []string{"runtime.docker", "runtime.docker.image:docker"}; !slices.Equal(got, want) || !AllReady(checks) {
		t.Fatalf("%q, want %q: %+v", got, want, checks)
	}

	stillOn := f2LoadConfig(t,
		"[targets.docker-off]\nkind = \"docker\"\nimage = \"ghcr.io/example/off:1\"\nenabled = false\n\n"+
			"[targets.docker-on]\nkind = \"docker\"\nimage = \"ghcr.io/example/on:1\"\n",
	)
	checks = dockerChecks(f2StatusOf(stillOn), alwaysFailingExecutor(), false)
	if len(checks) != 1 || checks[0].Status != CheckStatusFixable {
		t.Fatalf("a runtime that is still on keeps a missing engine a fault to fix: %+v", checks)
	}
}

// Hard-won: ecc10219: doctor omitted the built-in Podman target that the dashboard already listed and checked.
func TestPodmanChecksCoverTheBuiltInPodmanTarget(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("Rust: #[cfg(not(target_os = \"macos\"))]")
	}
	linux := targets.ApplePlatform{Kind: targets.ApplePlatformLinux}
	checks := podmanChecks(f2StatusOf(core.DefaultConfig()), alwaysFailingExecutor(), false, &linux)
	if len(checks) != 1 {
		t.Fatalf("%d checks", len(checks))
	}
	if checks[0].Status != CheckStatusUnsupported {
		t.Fatalf("status %v", checks[0].Status)
	}
	if !strings.Contains(checks[0].Detail, "built-in `podman` target") {
		t.Fatal(checks[0].Detail)
	}
}

// Docker Desktop's daemon runs in a VM that cannot overlay host
// directories, so the smoke test checks the read-only attachment sessions
// get there instead of failing on the overlay mount (#1152).
// Hard-won: 3921dfb5: Docker Desktop smoke failed OverlayFS on a VM share and the smoke path lacked read-only attachment support.
func TestDockerDesktopSmokeVerifiesTheReadOnlyAttachment(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Rust: #[cfg(target_os = \"linux\")]")
	}
	executor := newFakeExecutor(
		respond(output("Docker Desktop 4.40.0 (187762)\n")),
		respond(output("created\n")),
		respond(output("ok\n")),
		respond(output("removed\n")),
	)

	check := dockerImageCheck("docker", "ubuntu:24.04", executor, true)

	if check.Status != CheckStatusReady {
		t.Fatalf("%v: %s", check.Status, check.Detail)
	}
	if !strings.Contains(check.Detail, "read-only attachment smoke test passed") {
		t.Fatal(check.Detail)
	}
	commands := executor.seen()
	versions := 0
	for _, command := range commands {
		if len(command.Args) > 0 && command.Args[0] == "version" {
			versions++
		}
	}
	if versions != 1 {
		t.Fatalf("%d version commands", versions)
	}
	for _, command := range commands {
		for _, arg := range command.Args {
			if strings.HasPrefix(arg, "type=overlay") {
				t.Fatalf("overlay mount in %q", command.Args)
			}
		}
	}
	probeIndex := slices.IndexFunc(commands, func(command core.CommandSpec) bool {
		return len(command.Args) > 0 && command.Args[0] == "exec"
	})
	if probeIndex < 0 {
		t.Fatal("smoke probe")
	}
	probe := commands[probeIndex]
	if !strings.Contains(probe.Args[len(probe.Args)-1], "! printf") {
		t.Fatalf("%q", probe.Args)
	}
}

// A requested smoke test that fails is a fault even for the built-in
// `docker` target, so `mj doctor --smoke` exits non-zero (#1152).
// Hard-won: 3921dfb5: a failed requested Docker smoke test on the built-in target incorrectly left doctor exit status successful.
func TestFailedSmokeTestOfABuiltinTargetStaysFixable(t *testing.T) {
	failedCheck := DoctorCheckFixable(
		"runtime.docker.image:docker",
		"Docker image for target docker",
		"Disposable run/exec/remove smoke test failed",
		"Fix the configured image or Docker runtime",
	)
	builtin := core.DefaultConfig().WithLocalTargets().IsDefaultTarget("docker")

	smoke := builtinImageCheck(builtin, "docker", failedCheck, true)
	presence := builtinImageCheck(builtin, "docker", failedCheck, false)

	if smoke.Status != CheckStatusFixable {
		t.Fatalf("smoke %v", smoke.Status)
	}
	if presence.Status != CheckStatusWarning {
		t.Fatalf("presence %v", presence.Status)
	}
}

func TestImageChecksAreSkippedWhenTheHostPodmanPreflightFails(t *testing.T) {
	executor := newFakeExecutor(respond(output("")), respond(output("podman version 3.4.7\n")))
	config := configWith(targetEntry{"podman", core.TargetTemplateLocalPodman{
		ContainerTemplate: container("ubuntu:24.04"),
	}})
	linux := targets.ApplePlatform{Kind: targets.ApplePlatformLinux}

	checks := podmanChecks(f2StatusOf(config), executor, false, &linux)

	if len(checks) != 1 {
		t.Fatalf("%d checks", len(checks))
	}
	if checks[0].ID != "runtime.podman" {
		t.Fatal(checks[0].ID)
	}

	// The rest needs a local Podman preflight that passes, which a Mac never
	// has: targets.VerifyLocalPodman refuses there before it runs a command
	// (PodmanUnsupportedOnMacos), and macOS has no built-in `podman` target.
	// So the image checks that follow a passing preflight do not exist on
	// macOS; the refusal above is what a Mac runs.
	if runtime.GOOS == "darwin" {
		return
	}
	info := rootlessPodmanInfo(t)
	executor = newFakeExecutor(
		respond(output("podman version 5.4.2\n")),
		respond(output(info)),
		respond(output("")),
		respond(failed("")),
		respond(output("")),
	)
	config = configWith(
		targetEntry{"alpha", core.TargetTemplateLocalPodman{ContainerTemplate: container("ubuntu:24.04")}},
		targetEntry{"beta", core.TargetTemplateLocalPodman{ContainerTemplate: container("ghcr.io/example/dev:1")}},
	)
	checks = podmanChecks(f2StatusOf(config), executor, false, &linux)
	ids := make([]string, 0, len(checks))
	for _, check := range checks {
		ids = append(ids, check.ID)
	}
	want := []string{
		"runtime.podman",
		"runtime.podman.image:alpha",
		"runtime.podman.image:beta",
		"runtime.podman.image:podman",
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("%q, want %q", ids, want)
	}
	if checks[1].Status != CheckStatusReady {
		t.Fatalf("alpha %v", checks[1].Status)
	}
	if checks[2].Status != CheckStatusFixable {
		t.Fatalf("beta %v", checks[2].Status)
	}
	if checks[3].Status != CheckStatusReady {
		t.Fatalf("podman %v", checks[3].Status)
	}
}

func TestMacosDoctorReportsPodmanUnsupportedWithoutRunningIt(t *testing.T) {
	executor := newFakeExecutor()
	platform := targets.ApplePlatform{Kind: targets.ApplePlatformMacos, Architecture: "aarch64", MajorVersion: 26}
	check := LocalPodmanRuntimeCheck(executor, &platform)
	if check.Status != CheckStatusUnsupported {
		t.Fatalf("status %v", check.Status)
	}
	if !strings.Contains(check.Detail, "use Apple container or Docker") {
		t.Fatal(check.Detail)
	}
	if commands := executor.seen(); len(commands) != 0 {
		t.Fatalf("%v", commands)
	}
}

func TestMissingPodmanNamesItsFixOnceAndLinksThePublishedGuide(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("Rust: #[cfg(not(target_os = \"macos\"))]")
	}
	linux := targets.ApplePlatform{Kind: targets.ApplePlatformLinux}
	// The probes describe this computer, and a Windows computer is fixed with
	// Podman Desktop rather than Linux packages.
	fix := "sudo apt install"
	if runtime.GOOS == "windows" {
		fix = "winget install"
	}
	for _, response := range []fakeResponse{
		respondErr(errors.New("No such file or directory (os error 2)")),
		respond(failed("podman: command not found")),
	} {
		check := LocalPodmanRuntimeCheck(newFakeExecutor(response), &linux)
		if check.Status != CheckStatusFixable {
			t.Fatalf("status %v", check.Status)
		}
		if check.Remediation == nil {
			t.Fatal("no remediation")
		}
		remediation := *check.Remediation
		var human strings.Builder
		if err := RenderHuman([]DoctorCheck{check}, &human); err != nil {
			t.Fatal(err)
		}
		rendered := human.String()
		if strings.Contains(rendered, "docs/PODMAN.md") {
			t.Fatal(rendered)
		}
		if !strings.Contains(remediation, "https://mjolnir.brokk.ai/podman/") {
			t.Fatal(remediation)
		}
		if got := strings.Count(rendered, fix); got != 1 {
			t.Fatalf("%d: %s", got, rendered)
		}
	}
}

// Doctor judges a profile by the runtimes the daemon does
// (core.Config.OfferedTargets): a standard Docker runtime whose engine is
// installed but stopped, or not installed, does not count, and neither does a
// block that repeats it word for word, as Settings' runtime detection builds
// it; one the user changed counts while its engine is down (#2837). When
// no runtime can take a session, the profile is judged where sessions start
// once one can, Docker among them (#2796). The daemon's side is TestAvailabilityJudgesAProfileByTheRuntimesDoctorDoes in
// internal/daemon.
func TestDoctorJudgesAProfileByTheRuntimesTheDaemonDoes(t *testing.T) {
	_, detected := LocalRuntimeTarget(RuntimeKindDocker, core.DefaultSessionImage)
	changed := core.TargetTemplateLocalDocker{ContainerTemplate: container("example.test/own:1")}
	ready := func() core.CommandExecutor {
		return &executorFunc{run: func(*core.CommandSpec) (core.CommandOutput, error) {
			return output(`{"ServerVersion":"29.0.1","OSType":"linux"}`), nil
		}}
	}
	notInstalled := func() core.CommandExecutor {
		return &executorFunc{run: func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{}, fmt.Errorf("run docker for check Docker daemon: %w", fs.ErrNotExist)
		}}
	}
	for _, tc := range []struct {
		name     string
		entry    core.TargetTemplate
		executor func() core.CommandExecutor
		// alone leaves Docker the only runtime, with no other to judge by.
		alone   bool
		counted bool
	}{
		{name: "standard, engine ready", executor: ready, counted: true},
		{name: "standard, engine stopped", executor: alwaysFailingExecutor},
		{name: "standard, engine not installed", executor: notInstalled},
		{name: "detected by Settings, engine ready", entry: detected, executor: ready, counted: true},
		{name: "detected by Settings, engine stopped", entry: detected, executor: alwaysFailingExecutor},
		{name: "detected by Settings, engine not installed", entry: detected, executor: notInstalled},
		{name: "changed by the user, engine ready", entry: changed, executor: ready, counted: true},
		{name: "changed by the user, engine stopped", entry: changed, executor: alwaysFailingExecutor, counted: true},
		{name: "changed by the user, engine not installed", entry: changed, executor: notInstalled, counted: true},
		{name: "standard, engine stopped, no other runtime", executor: alwaysFailingExecutor, alone: true, counted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			if tc.entry != nil {
				config.Targets["docker"] = tc.entry
			}
			if tc.alone {
				config.DisabledTargets = map[string]struct{}{"localhost": {}, "podman": {}, "apple-container": {}}
			}
			checks := dockerChecks(f2StatusOf(config), tc.executor(), false)
			engines := make([]*DoctorCheck, len(checks))
			for index := range checks {
				engines[index] = &checks[index]
			}
			// What harnessChecks judges a profile by.
			offered := offeredTargets(&config, engines)
			sites := config.ProfileSites(core.HarnessKindMcode, offered)
			counted := slices.ContainsFunc(sites, func(site core.SessionSite) bool { return slices.Contains(site.TargetIDs, "docker") })
			if counted != tc.counted {
				t.Fatalf("docker counted %v, want %v; sites %+v; engine checks %v", counted, tc.counted, sites, f2CheckStatuses(checks))
			}
		})
	}
}

func TestDoctorSkipsSwitchedOffRuntimes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	cfg := f2ConfigAt(t, fmt.Sprintf(`
[profiles.bedrock]
kind = "claude"
home = %q
environment.CLAUDE_CODE_USE_BEDROCK = "1"
aws.role_arn = "arn:aws:iam::123456789012:role/mj-bedrock"

[machines.idle]
kind = "ssh"
host = "idle.invalid"
build_cache.remote = "s3://example"
[machines.shared]
kind = "ssh"
host = "shared.invalid"
[targets.active]
machine = "shared"
kind = "docker"
image = "example.invalid/active"
environment.AWS_PROFILE = "own"
[targets.offshared]
machine = "shared"
kind = "bare"
enabled = false
[targets.offbare]
machine = "idle"
kind = "bare"
enabled = false
[targets.offdocker]
machine = "idle"
kind = "docker"
image = "example.invalid/docker"
enabled = false
environment.TEST_TOKEN = "literal"
environment.TEST_VALUE = { from_env = "MJ_DOCTOR_TEST_MISSING_2907" }
[targets.offpodman]
machine = "idle"
kind = "podman"
image = "example.invalid/podman"
enabled = false
[targets.offapple]
machine = "idle"
kind = "apple-container"
image = "example.invalid/apple"
enabled = false
[targets.offnitro]
machine = "idle"
kind = "nitro"
enabled = false
[targets.localhost]
kind = "bare"
enabled = false
[targets.apple-container]
kind = "apple-container"
image = "example.invalid/local"
enabled = false
[machines.fleet]
kind = "aws-ec2"
region = "us-east-1"
launch_template = "lt-0123"
ssh_user = "ubuntu"
[targets.docker]
machine = "fleet"
kind = "bare"
`, dir), path)
	executor := &executorFunc{run: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if strings.Contains(strings.Join(cmd.Args, " "), "idle.invalid") || slices.Contains(cmd.Args, targets.AWSHelperArg) || cmd.Program == "container" || cmd.Program == "docker" {
			t.Errorf("unexpected probe %s %s", cmd.Program, cmd.Purpose)
		}
		return core.CommandOutput{}, errors.New("offline")
	}}
	checks := RunWithConfigPath(path, executor, targets.ApplePlatform{Kind: targets.ApplePlatformMacos, Architecture: "aarch64", MajorVersion: 26}, DoctorOptions{})
	ids := f2CheckIDs(checks)
	for _, check := range checks {
		if check.ID == "targets.secrets:offdocker" {
			continue
		}
		if strings.Contains(check.ID, ":off") || check.ID == "github.local-bare:localhost" || check.ID == "machine:idle" || (check.ID == "runtime.apple-container" || check.ID == "runtime.docker") && check.Status != CheckStatusUnsupported {
			t.Errorf("unexpected %s: %s", check.ID, check.Detail)
		}
	}
	if !slices.Contains(ids, "targets.secrets:offdocker") || !slices.ContainsFunc(ids, func(id string) bool { return strings.HasPrefix(id, "storage:") && strings.Contains(id, "shared") }) {
		t.Errorf("missing warning or shared host measurement: %v", ids)
	}
	// A legacy EC2 target named `docker` keeps its name from the built-in
	// Docker runtime, even with a working engine.
	offered := cfg.OfferedTargets(func(string) bool { return false })
	doctorOffered := offeredTargets(enabledRuntimes(f2StatusOf(cfg)).Value, []*DoctorCheck{{ID: "runtime.docker", Status: CheckStatusReady}})
	for _, set := range []core.Config{offered, doctorOffered} {
		for id := range set.Targets {
			if _, off := cfg.DisabledTargets[id]; off || id == "docker" {
				t.Errorf("offered %s", id)
			}
		}
	}
}

// The local Apple container smoke test runs a switched-on local runtime's
// image, never one only a remote host has.
func TestTheLocalAppleSmokeTestRunsALocalRuntimesImage(t *testing.T) {
	blocks := "[targets.a-local]\nkind = \"apple-container\"\nimage = \"example.invalid/off\"\nenabled = false\n\n" +
		"[machines.mac]\nkind = \"ssh\"\nhost = \"mac.invalid\"\n\n[targets.b-ssh]\nmachine = \"mac\"\nkind = \"apple-container\"\nimage = \"example.invalid/remote\"\n\n"
	local := "[targets.z-local]\nkind = \"apple-container\"\nimage = \"example.invalid/local\"\n"
	if got := appleContainerImage(enabledRuntimes(f2StatusOf(f2LoadConfig(t, blocks+local)))); got != "example.invalid/local" {
		t.Fatalf("with a local runtime on: %s", got)
	}
	if got := appleContainerImage(enabledRuntimes(f2StatusOf(f2LoadConfig(t, blocks)))); got != smokeTestImage {
		t.Fatalf("with no local runtime on: %s", got)
	}
}

// This machine's free space is checked while a runtime on it can take a new
// session: the built-in `localhost` keeps the check when the only saved
// local runtime is switched off, and it stops once every local runtime is
// off.
func TestThisMachinesFreeSpaceIsCheckedWhileALocalRuntimeIsOn(t *testing.T) {
	off := "[targets.docker]\nkind = \"docker\"\nimage = \"example.invalid/off\"\nenabled = false\n"
	for _, c := range []struct {
		blocks string
		want   bool
	}{
		{off, true},
		{off + "[targets.localhost]\nkind = \"bare\"\nenabled = false\n" +
			"[targets.podman]\nkind = \"podman\"\nimage = \"example.invalid/off\"\nenabled = false\n" +
			"[targets.apple-container]\nkind = \"apple-container\"\nimage = \"example.invalid/off\"\nenabled = false\n", false},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		f2ConfigAt(t, c.blocks, path)
		checks := RunWithConfigPath(path, alwaysFailingExecutor(), targets.ApplePlatform{Kind: targets.ApplePlatformLinux}, DoctorOptions{})
		if got := slices.Contains(f2CheckIDs(checks), "storage:"+core.LocalCapacityHostID); got != c.want {
			t.Errorf("storage:local checked = %v, want %v: %v", got, c.want, f2CheckIDs(checks))
		}
	}
}

// Doctor and the daemon's capacity poller measure where an installed
// standard engine keeps its data without asking whether the engine works,
// since a full disk can be why it does not start (#2934). They skip the
// engine's storage when the engine is not installed, where the probe would
// measure the nearest existing ancestor instead, and when the runtime is
// switched off (#2907, #2949), unless a session still runs there. A live
// session's build cache is measured where its record says it was mounted,
// not where the configuration now puts it, and measuring a live session's
// directories does not change the schedule identity.
func TestDoctorMeasuresTheStorageOfAnInstalledEngineWhateverItsState(t *testing.T) {
	type engine struct {
		id, program, storage string
		locator              core.TargetLocator
	}
	engines := []engine{{"docker", "docker", core.ContainerStorageDocker.Path(), core.TargetLocatorLocalDocker{ContainerID: "live"}}}
	if runtime.GOOS != "darwin" {
		engines = append(engines, engine{"podman", "podman", core.LocalHomePath(core.ContainerStoragePodman.Path()), core.TargetLocatorLocalPodman{ContainerID: "live"}})
	}
	// localHost is the local host's probe inputs.
	localHost := func(config *core.Config, state *core.StateState) core.DeploymentCapacityTarget {
		for _, host := range targets.DeploymentCapacityTargets(config, state, func() ([]string, error) { return nil, nil }) {
			if host.Local {
				return host
			}
		}
		t.Fatal("no local host")
		return core.DeploymentCapacityTarget{}
	}
	localPaths := func(config *core.Config, state *core.StateState) []string {
		return localHost(config, state).LocalStoragePaths
	}
	for _, e := range engines {
		for _, c := range []struct {
			name      string
			installed bool
			blocks    string
			want      bool
		}{
			{"installed", true, "", true},
			{"not installed", false, "", false},
			{"installed, switched off", true, fmt.Sprintf("[targets.%s]\nkind = %q\nimage = \"example.invalid/off\"\nenabled = false\n[machines.local]\nkind = \"local\"\n[machines.local.build_cache]\ndirectory = '%%s'\n", e.id, e.id), false},
		} {
			t.Run(e.id+", "+c.name, func(t *testing.T) {
				cache := filepath.Join(t.TempDir(), "mbx")
				configured := strings.Contains(c.blocks, "build_cache")
				if configured {
					c.blocks = fmt.Sprintf(c.blocks, cache)
				}
				bin := t.TempDir()
				if c.installed {
					name := e.program
					if runtime.GOOS == "windows" {
						name += ".exe"
					}
					if err := os.WriteFile(filepath.Join(bin, name), nil, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv("PATH", bin)
				config := f2LoadConfig(t, c.blocks)
				stored := targets.StoredTargets(&config)
				measured := localPaths(&stored, &core.StateState{})
				if got := slices.Contains(measured, e.storage); got != c.want {
					t.Errorf("doctor: %s measured = %v, want %v: %v", e.storage, got, c.want, measured)
				}
				if configured && slices.Contains(measured, cache) != c.want {
					t.Errorf("doctor: build cache measured = %v, want %v: %v", !c.want, c.want, measured)
				}
				// The daemon groups every configured runtime, switched off or
				// not, because a live session on one still draws on its host.
				daemon := config.WithLocalTargets()
				state := core.NewStateState()
				idle := localHost(&daemon, &state)
				measured = idle.LocalStoragePaths
				if got := slices.Contains(measured, e.storage); got != c.want {
					t.Errorf("daemon: %s measured = %v, want %v: %v", e.storage, got, c.want, measured)
				}
				if configured && slices.Contains(measured, cache) != c.want {
					t.Errorf("daemon: build cache measured = %v, want %v: %v", !c.want, c.want, measured)
				}
				if !c.installed {
					return
				}
				live := core.SessionRecord{ID: "live", TargetTemplateID: e.id, State: core.SessionStateRunning, Target: e.locator}
				state.EnvironmentOwners.Insert(live.ID, live.ID)
				state.Sessions.Insert(live.ID, live)
				busy := localHost(&daemon, &state)
				if !slices.Contains(busy.LocalStoragePaths, e.storage) {
					t.Errorf("daemon: %s is not measured under a live session: %v", e.storage, busy.LocalStoragePaths)
				}
				if !idle.SameScheduleIdentity(&busy) {
					t.Errorf("daemon: a live session changed the schedule identity: %v, then %v", idle.StableIdentity, busy.StableIdentity)
				}
				if !configured {
					return
				}
				// A session that runs without a cache mounts none.
				if slices.Contains(busy.LocalStoragePaths, cache) {
					t.Errorf("daemon: a session without a build cache measures the configured one: %v", busy.LocalStoragePaths)
				}
				// A session provisioned before the cache moved keeps the
				// directory and the outside target root it mounted.
				recorded, root := filepath.Join(t.TempDir(), "mbx"), filepath.Join(t.TempDir(), "targets")
				live.BuildCache = &core.SessionBuildCache{Host: "local", Directory: recorded, TargetRoot: &root}
				state.Sessions.Insert(live.ID, live)
				busy = localHost(&daemon, &state)
				for _, path := range []string{recorded, root} {
					if !slices.Contains(busy.LocalStoragePaths, path) {
						t.Errorf("daemon: the recorded build cache path %s is not measured: %v", path, busy.LocalStoragePaths)
					}
				}
				if slices.Contains(busy.LocalStoragePaths, cache) {
					t.Errorf("daemon: the configured build cache is measured instead of the recorded one: %v", busy.LocalStoragePaths)
				}
				if !idle.SameScheduleIdentity(&busy) {
					t.Errorf("daemon: a live session's build cache changed the schedule identity: %v, then %v", idle.StableIdentity, busy.StableIdentity)
				}
			})
		}
	}
}
