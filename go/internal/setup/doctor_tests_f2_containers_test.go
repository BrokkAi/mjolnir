// Port of mj-setup/src/doctor/tests.rs: the Docker and Podman check tests.

package setup

import (
	"errors"
	"fmt"
	"io/fs"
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
		{"runtime.docker.image.docker", CheckStatusReady},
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
		"runtime.docker.image.docker",
		"Docker image for target docker",
		"Disposable run/exec/remove smoke test failed",
		"Fix the configured image or Docker runtime",
	)
	config := core.DefaultConfig().WithLocalTargets()

	smoke := builtinImageCheck(f2StatusOf(config), "docker", failedCheck, true)
	presence := builtinImageCheck(f2StatusOf(config), "docker", failedCheck, false)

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
		"runtime.podman.image.alpha",
		"runtime.podman.image.beta",
		"runtime.podman.image.podman",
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
