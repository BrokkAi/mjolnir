// Port of mj-setup/src/doctor/tests.rs: the configuration, host mbx, Settings
// key, harness discovery and setup instruction tests.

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

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// f1Check is the check with id, or a failed test when the run reports none.
func f1Check(t *testing.T, checks []DoctorCheck, id string) DoctorCheck {
	t.Helper()
	for _, check := range checks {
		if check.ID == id {
			return check
		}
	}
	t.Fatalf("%s is reported", id)
	return DoctorCheck{}
}

func f1Remediation(check DoctorCheck) string {
	if check.Remediation == nil {
		return ""
	}
	return *check.Remediation
}

func f1WriteFile(t *testing.T, path string, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o666); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 43be5270: doctor treated a newer config as invalid TOML and advised replacing it.
func TestDoctorTellsTheUserToUpdateRatherThanReplaceANewerBuildsConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	f1WriteFile(t, path, fmt.Sprintf("version = %d\n\n[targets.localhost]\nkind = \"local-bare\"\n", core.ConfigVersion+1))

	config, checks := configurationChecks(path)

	if config.Err != (configGapNewerVersion{value: core.ConfigVersion + 1}) {
		t.Fatalf("config gap = %#v", config.Err)
	}
	check := f1Check(t, checks, "config")
	if check.Status != CheckStatusFixable {
		t.Fatalf("status = %v", check.Status)
	}
	if !strings.Contains(check.Detail, "newer Mjolnir") {
		t.Fatal(check.Detail)
	}
	remediation := f1Remediation(check)
	if !strings.Contains(remediation, "Update Mjolnir") {
		t.Fatal(remediation)
	}
	if strings.Contains(remediation, "mj setup") {
		t.Fatal(remediation)
	}
}

// Sessions start from a plain project directory without any bundle, so a
// configuration with an enabled profile and no bundle is complete.
//
// Hard-won: 9a0c1c2b: doctor incorrectly failed valid project-directory sessions when no saved bundle existed.
func TestAConfigWithoutABundleIsReadyForSessions(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	profile := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(directory, "codex-home"))
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"work": profile}
	if err := config.SaveTo(path); err != nil {
		t.Fatal(err)
	}

	_, checks := configurationChecks(path)

	check := f1Check(t, checks, "config.session-prerequisites")
	if check.Status != CheckStatusReady {
		t.Fatalf("%+v", check)
	}
	if !AllReady(checks) {
		t.Fatalf("%+v", checks)
	}
}

func TestAConfigWithoutAnEnabledProfileCannotStartSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := core.DefaultConfig().SaveTo(path); err != nil {
		t.Fatal(err)
	}

	_, checks := configurationChecks(path)

	check := f1Check(t, checks, "config.session-prerequisites")
	if check.Status != CheckStatusFixable {
		t.Fatalf("status = %v", check.Status)
	}
	if !strings.Contains(check.Detail, "profile") {
		t.Fatal(check.Detail)
	}
	if strings.Contains(check.Detail, "bundle") {
		t.Fatal(check.Detail)
	}
}

// With no config.toml, doctor said "Fix config.toml, then rerun `mj doctor
// --json`" for two checks, although there was no file to fix and a person
// reading the report does not need `--json` (launch finding R14-3,
// reverify-14 cli/020). Those checks now say how to write the first
// configuration, and a broken file's checks point at plain `mj doctor`.
//
// Hard-won: 2eb56a91: missing config was called invalid and remediation pointed to a nonexistent file and --json.
func TestChecksWaitingForAConfigSayHowToGetOneWithoutJSON(t *testing.T) {
	directory := t.TempDir()
	missing := filepath.Join(directory, "config.toml")
	run := func(path string) []DoctorCheck {
		return RunWithConfigPath(path, alwaysFailingExecutor(), targets.ApplePlatform{Kind: targets.ApplePlatformLinux}, DoctorOptions{Smoke: false})
	}

	checks := run(missing)
	for _, check := range checks {
		text := check.Detail + " " + f1Remediation(check)
		if strings.Contains(text, "Fix config.toml") || strings.Contains(text, "config.toml is valid") || strings.Contains(text, "--json") {
			t.Fatalf("%s advises fixing a file that does not exist: %s", check.ID, text)
		}
	}
	for _, id := range []string{"harness.profiles", "worker.containers"} {
		check := f1Check(t, checks, id)
		if check.Status != CheckStatusFixable {
			t.Fatalf("%s: status = %v", id, check.Status)
		}
		remediation := f1Remediation(check)
		if !(strings.Contains(remediation, "Run `mj`") &&
			strings.Contains(remediation, "add an agent profile") &&
			strings.Contains(remediation, "rerun `mj doctor`")) {
			t.Fatalf("%s: %s", id, remediation)
		}
	}

	invalid := filepath.Join(directory, "invalid.toml")
	f1WriteFile(t, invalid, "version = \n")
	checks = run(invalid)
	for _, id := range []string{"harness.profiles", "worker.containers"} {
		remediation := f1Check(t, checks, id).Remediation
		if remediation == nil || *remediation != "Fix config.toml, then rerun `mj doctor`." {
			t.Fatalf("%s: %v", id, remediation)
		}
	}
}

// A newer build's configuration is the one case doctor cannot read and the
// user cannot repair in the file, so no check in the run may send them to fix
// TOML; the checks that depend on a configuration skip and say why.
//
// Hard-won: a8ec1783: a newer config produced contradictory advice to fix the TOML instead of update Mjolnir.
func TestANewerBuildsConfigNeverAsksTheUserToFixConfigToml(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	newer := core.ConfigVersion + 1
	f1WriteFile(t, path, fmt.Sprintf("version = %d\n\n[targets.localhost]\nkind = \"local-bare\"\n", newer))

	checks := RunWithConfigPath(path, alwaysFailingExecutor(), targets.ApplePlatform{Kind: targets.ApplePlatformLinux}, DoctorOptions{Smoke: false})

	for _, check := range checks {
		text := check.Detail + " " + f1Remediation(check)
		if strings.Contains(text, "config.toml is valid") || strings.Contains(text, "Fix config.toml") {
			t.Fatalf("%s advises fixing a config that is not broken: %s", check.ID, text)
		}
	}
	for _, id := range []string{"harness.profiles", "runtime.podman", "runtime.docker", "worker.containers"} {
		check := f1Check(t, checks, id)
		if check.Status != CheckStatusUnsupported {
			t.Fatalf("%s: status = %v", id, check.Status)
		}
		if check.Remediation != nil {
			t.Fatalf("%s: remediation = %q", id, *check.Remediation)
		}
		if !strings.Contains(check.Detail, fmt.Sprintf("newer Mjolnir (config version %d", newer)) {
			t.Fatalf("%s: %s", id, check.Detail)
		}
	}
}

func TestDoctorAcceptsOlderSharedContainerHostMbx(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1293: checks the build cache on this machine as a Linux host, which a Windows controller's own machine is not")
	}
	config := configWith(
		targetEntry{"podman", core.TargetTemplateLocalPodman{ContainerTemplate: container("ubuntu:24.04")}},
		targetEntry{"docker", core.TargetTemplateLocalDocker{ContainerTemplate: container("ubuntu:24.04")}},
	)
	executor := newFakeExecutor(
		respond(output("Linux x86_64")),
		respond(output("/usr/local/bin/mbx\nmbx 1.15.0")),
	)

	checks := buildCacheChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)

	if len(checks) != 1 {
		t.Fatalf("checks = %+v", checks)
	}
	check := checks[0]
	if check.ID != "build-cache.host:local" {
		t.Fatal(check.ID)
	}
	if check.Status != CheckStatusReady {
		t.Fatalf("status = %v", check.Status)
	}
	if !strings.Contains(check.Detail, "1.15.0") {
		t.Fatal(check.Detail)
	}
	if !strings.Contains(check.Detail, "compatible with the shared build cache") {
		t.Fatal(check.Detail)
	}
	if strings.Contains(check.Detail, core.MbxVersion) {
		t.Fatal(check.Detail)
	}
	if !strings.Contains(check.Detail, "docker, podman") {
		t.Fatal(check.Detail)
	}
	if len(executor.seen()) != 2 {
		t.Fatalf("commands = %d", len(executor.seen()))
	}
	if !AllReady(checks) {
		t.Fatal("an optional cache warning preserves doctor's exit status")
	}

	encoded, err := json.Marshal(check)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	if value["status"] != "ready" {
		t.Fatalf("status = %v", value["status"])
	}
	var human bytes.Buffer
	if err := RenderHuman(checks, &human); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "ready Build cache on local") {
		t.Fatal(human.String())
	}
}

func TestDoctorDistinguishesCompatibleAbsentAndUncheckableHostMbx(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1293: checks the build cache on this machine as a Linux host, which a Windows controller's own machine is not")
	}
	config := configWith(targetEntry{"podman", core.TargetTemplateLocalPodman{ContainerTemplate: container("ubuntu:24.04")}})
	for _, expected := range []struct {
		response     fakeResponse
		status       CheckStatus
		expectedText string
	}{
		{respond(output("/usr/local/bin/mbx\nmbx 1.22.0")), CheckStatusReady, "compatible"},
		{respond(failed("")), CheckStatusWarning, "run without the shared build cache"},
		{respondErr(errors.New("probe timed out")), CheckStatusWarning, "probe timed out"},
	} {
		executor := newFakeExecutor(respond(output("Linux x86_64")), expected.response)
		checks := buildCacheChecks(configStatus{Value: &config}, newSSHReachability(executor), executor)
		if len(checks) != 1 {
			t.Fatalf("checks = %+v", checks)
		}
		if checks[0].Status != expected.status {
			t.Fatalf("status = %v, want %v: %+v", checks[0].Status, expected.status, checks[0])
		}
		if !strings.Contains(checks[0].Detail, expected.expectedText) {
			t.Fatalf("%+v", checks[0])
		}
	}
}

// Two targets reach one build cache host through different connections. The
// host is asked through one whose SSH access check passed, and not at all
// when every one failed (#3245).
func TestDoctorAsksABuildCacheHostOnlyThroughAConnectionThatReachesIt(t *testing.T) {
	down, up := sshConnection(), sshConnection()
	up.ExtraArgs = []string{"-p", "2222"}
	config := configWith(
		targetEntry{"a", core.TargetTemplateSshPodman{SSH: down, ContainerTemplate: container("ubuntu:24.04")}},
		targetEntry{"b", core.TargetTemplateSshPodman{SSH: up, ContainerTemplate: container("ubuntu:24.04")}},
	)
	for _, c := range []struct {
		name      string
		reachable string
		status    CheckStatus
	}{
		{"one connection reaches the host", "2222", CheckStatusWarning},
		{"no connection reaches the host", "", CheckStatusUnsupported},
	} {
		t.Run(c.name, func(t *testing.T) {
			access := &executorFunc{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if c.reachable != "" && slices.Contains(command.Args, c.reachable) {
					return output(""), nil
				}
				return core.CommandOutput{Status: 255, Stdout: []byte{}, Stderr: []byte("ssh: connect to host example.test port 22: Connection timed out")}, nil
			}}
			var asked [][]string
			probes := &executorFunc{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
				asked = append(asked, command.Args)
				return failed("no answer"), nil
			}}
			checks := buildCacheChecks(configStatus{Value: &config}, newSSHReachability(access), probes)
			if len(checks) != 1 || checks[0].Status != c.status {
				t.Fatalf("%+v", checks)
			}
			if c.reachable == "" {
				if len(asked) != 0 || checks[0].Detail != "Not checked because the SSH access check failed for every target on this host: `runtime.ssh-podman:a`, `runtime.ssh-podman:b`." {
					t.Fatalf("asked %q: %+v", asked, checks[0])
				}
				return
			}
			if len(asked) == 0 || slices.ContainsFunc(asked, func(args []string) bool { return !slices.Contains(args, c.reachable) }) {
				t.Fatalf("asked %q", asked)
			}
		})
	}
}

// Settings opens with `prefix+s`; F7 is not bound, so no fix may send the
// user there, and every fix names the key the configuration binds.
//
// Hard-won: 0f46ecf5: doctor fixes named F7 even though Settings is opened with the configured prefix and s.
func TestSettingsFixesNameTheBoundSettingsKey(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.toml")
	_, configuration := configurationChecks(missing)
	empty := core.DefaultConfig()
	executor := newFakeExecutor()
	checks := append(configuration, harnessChecks(configStatus{Value: &empty}, &empty, executor)...)
	for _, check := range checks {
		remediation := f1Remediation(check)
		if strings.Contains(remediation, "F7") {
			t.Fatal(remediation)
		}
	}
	for _, check := range checks {
		if check.Remediation == nil {
			continue
		}
		fix := *check.Remediation
		if strings.Contains(fix, "Settings") && !strings.Contains(fix, "ctrl+b s") {
			t.Fatalf("%+v", checks)
		}
	}
}

// The README and the quickstart list five agents. The check that says none
// was found named four and left out Muse Code, which discovery does look
// for (launch finding R13-12).
//
// Hard-won: caf9d80a: setup and doctor omitted Muse from their supported-agent list despite discovering it.
func TestMissingHarnessHomesNameEverySupportedAgent(t *testing.T) {
	check := harnessDiscoveryCheckFrom(nil, false, "ctrl+b s")

	want := "No Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, Antigravity, MiniMax Code, Copilot CLI, or Mistral Vibe home was found in the default or environment-overridden locations."
	if check.Detail != want {
		t.Fatalf("detail = %q", check.Detail)
	}
}

// Hard-won: d7afd671: setup instructions rejected supported Podman 4.0 releases.
func TestLinuxInstructionsEmbedPodmanPostconditionsAndDoctorLoop(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "")
	instructions := SetupInstructions(InstructionsPlatformLinux)
	for _, want := range []string{
		"mj doctor --json",
		"mj doctor --json --smoke",
		"podman info --format json",
		"Podman **4.0.0 or newer**",
		"kind = \"docker\"",
		"--opt type=overlay",
	} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("instructions lack %q", want)
		}
	}
}

// Hard-won: 592318d8: setup instructions used the old product name and misstated local-bare prerequisites.
func TestSetupInstructionsNameMjolnirAndTheLocalBarePrerequisites(t *testing.T) {
	for _, platform := range []InstructionsPlatform{InstructionsPlatformLinux, InstructionsPlatformMacos} {
		instructions := SetupInstructions(platform)
		if strings.Contains(instructions, "Hel") {
			t.Fatal(instructions)
		}
		if !strings.Contains(instructions, "## Local bare runtime") {
			t.Fatal("no local bare runtime section")
		}
		if !strings.Contains(instructions, "installs its own pinned Node.js") {
			t.Fatal("no pinned Node.js sentence")
		}
		if !strings.HasSuffix(instructions, "\n") {
			t.Fatal("no final newline")
		}
		if strings.Contains(instructions, "](#") {
			t.Fatal(instructions)
		}
		if strings.Contains(instructions, "keep-id:uid=,") {
			t.Fatal("keep-id:uid=,")
		}
		if strings.Contains(instructions, "Disposable EC2") {
			t.Fatal("Disposable EC2")
		}
		if !strings.Contains(instructions, "installs its own pinned Node.js") {
			t.Fatal("no pinned Node.js sentence")
		}
	}
	macos := SetupInstructions(InstructionsPlatformMacos)
	if strings.Contains(macos, "podman") {
		t.Fatal(macos)
	}
	if !(strings.Contains(macos, "Docker Desktop") && strings.Contains(macos, "Apple container")) {
		t.Fatal(macos)
	}
}

func TestDoctorAdviceNamesInstance(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "-work")
	if advice := missingImageRemediation("ubuntu:24.04"); !strings.Contains(advice, "`mj --instance=-work doctor --json --smoke`") {
		t.Error(advice)
	}
	if advice := configGapRemediation(configGapMissing{}); !strings.Contains(advice, "`mj --instance=-work`") || !strings.Contains(advice, "`mj --instance=-work doctor`") {
		t.Fatal(advice)
	}
	for _, platform := range []InstructionsPlatform{InstructionsPlatformLinux, InstructionsPlatformMacos} {
		instructions := SetupInstructions(platform)
		if strings.Contains(instructions, "mj doctor") || !strings.Contains(instructions, "mj --instance=-work doctor --json --smoke") {
			t.Errorf("wrong doctor command for platform %v", platform)
		}
		if platform == InstructionsPlatformLinux && (!strings.Contains(instructions, "\nmj --instance=-work upgrade-container") || !strings.Contains(instructions, "`mj --instance=-work recover scan`")) {
			t.Error("embedded Linux guides should use the named instance in shell blocks and inline commands")
		}
	}
}
