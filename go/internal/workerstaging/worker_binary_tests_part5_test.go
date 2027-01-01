// Port of mj-worker-staging/src/worker_binary/tests.rs, part 5: Muse and
// Kimi staging, container guidance, upgrades and recovery, the staged home's
// contents, and staged instructions.

package workerstaging

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func readJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal([]byte(readFixture(t, path)), &document); err != nil {
		t.Fatal(err)
	}
	return document
}

func jsonAt(value any, keys ...string) any {
	for _, key := range keys {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

// Hard-won: a24070f: Muse launches failed when staged settings retained the shipped :auto-review profile.
// Both policies stage `:ask-me`. Unconstrained Muse additionally runs
// `allowAll` approvals with auto-review off (plus `--disable-sandbox`), so
// no permission requests are emitted and the staged profile never matters.
func TestMuseStagedSettingsReplaceTheAutoReviewProfileUnderEveryPolicy(t *testing.T) {
	for _, entry := range []struct {
		policy  core.ExecutionPolicy
		profile string
	}{
		{core.ExecutionPolicyUnconstrained, ":ask-me"},
		{core.ExecutionPolicyConfiguredApprovals, ":ask-me"},
	} {
		staged := t.TempDir()
		path := filepath.Join(staged, "settings.json")
		writeFixture(t, path, []byte(`{
                "schema_version": 1,
                "provider": "anthropic",
                "model": "muse-1",
                "tui": {"theme": "dark"},
                "permissions": {"schema_version": 1, "default_profile": ":auto-review"}
            }`))

		if err := ApplyStagedExecutionSetting(core.HarnessKindMuse, entry.policy, staged); err != nil {
			t.Fatal(err)
		}

		document := readJSONFile(t, path)
		if document["provider"] != "anthropic" || document["model"] != "muse-1" ||
			jsonAt(document, "tui", "theme") != "dark" || document["schema_version"] != float64(1) ||
			jsonAt(document, "permissions", "schema_version") != float64(1) {
			t.Fatalf("%v", document)
		}
		if jsonAt(document, "permissions", "default_profile") != entry.profile {
			t.Fatalf("%v: %v", entry.policy, document)
		}
	}
}

// A raw local target keeps configured approvals for Muse: muse-acp's
// auto-review is its guardian, and Muse keeps its sandbox.
// Hard-won: 4a9dcb5: raw local Muse sessions used a permission profile Muse serve refused
func TestRawLocalMuseLaunchesWithGuardianApprovals(t *testing.T) {
	project := t.TempDir()
	session := store.CheckpointTestSession("session-muse")
	session.HarnessKind = core.HarnessKindMuse
	session.LastProfile = "muse"
	session.TargetTemplateID = "localhost"
	session.ProjectDirectory = &project
	root := core.LocalPathFixture("/home/me/.local/share/hel/workers/session-muse")
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	profile := core.NewHarnessProfile(core.HarnessKindMuse, "/profiles/muse")
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	config := core.DefaultConfig()

	launch, _, _, err := WorkerLaunchConfig(&session, &profile, nil,
		&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root},
		LaunchWorkspace{SessionID: session.ID, WorkingDirectories: []string{}}, &settings, &config)
	if err != nil {
		t.Fatal(err)
	}

	if launch.ExecutionPolicy != core.ExecutionPolicyConfiguredApprovals {
		t.Fatalf("%v", launch.ExecutionPolicy)
	}
	if launch.Environment["MUSE_APPROVAL_MODE"] != "promptUnmatched" {
		t.Fatal(launch.Environment["MUSE_APPROVAL_MODE"])
	}
	if _, ok := launch.Environment["MUSE_SERVE_ARGS"]; ok {
		t.Fatal("a raw local Muse session got serve arguments")
	}
}

func TestStageKimiProfilePreservesDeviceIdentity(t *testing.T) {
	home := t.TempDir()
	writeFixture(t, filepath.Join(home, "config.toml"), []byte("default_model = \"k3\"\n"))
	writeFixture(t, filepath.Join(home, "device_id"), []byte("stable-device-id"))
	writeFixture(t, filepath.Join(home, "credentials/kimi-code.json"), []byte("{\"access_token\":\"secret\"}"))
	staged := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindKimi, home)

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}

	if readFixture(t, filepath.Join(staged, "device_id")) != "stable-device-id" {
		t.Fatal("the device identity changed")
	}
	if !isFile(filepath.Join(staged, "credentials/kimi-code.json")) {
		t.Fatal("the login was not staged")
	}
}

func TestKimiGuidanceUsesAgentsMdWithoutMutatingTheSystemOverride(t *testing.T) {
	home := t.TempDir()
	const systemOverride = "# Custom Kimi system prompt\n"
	writeFixture(t, filepath.Join(home, "SYSTEM.md"), []byte(systemOverride))
	staged := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindKimi, home)

	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	if err := AppendHelTargetEnvironment(profile.Kind, staged, &core.TargetsTargetLocator{
		Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: "container",
	}); err != nil {
		t.Fatal(err)
	}

	if readFixture(t, filepath.Join(staged, "AGENTS.md")) != MJContainerEnvironment {
		t.Fatal(readFixture(t, filepath.Join(staged, "AGENTS.md")))
	}
	if readFixture(t, filepath.Join(staged, "SYSTEM.md")) != systemOverride {
		t.Fatal("the staged system override changed")
	}
	if fixtureExists(filepath.Join(home, "AGENTS.md")) {
		t.Fatal("the profile home gained AGENTS.md")
	}
	if readFixture(t, filepath.Join(home, "SYSTEM.md")) != systemOverride {
		t.Fatal("the profile's system override changed")
	}
}

func TestContainerAttachmentGuidanceMatchesEnginePermissionsAndHarnessInstructionFiles(t *testing.T) {
	// Recorded from a disposable Podman container with ro/O/rw mounts; only
	// host paths have been normalized.
	mounts, err := os.ReadFile("testdata/tests/fixtures/container-attachment-mounts.json")
	if err != nil {
		t.Fatal(err)
	}
	mountExecutor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose != "inspect session container storage" {
			panic(command.Purpose)
		}
		if !slices.Contains(command.Args, "{{json .Mounts}}") {
			panic(fmt.Sprintf("%q", command.Args))
		}
		return core.CommandOutput{Stdout: mounts}, nil
	}}
	var attachments []core.AdditionalMount
	for _, entry := range []struct {
		destination string
		access      core.MountAccess
	}{{"/reference", core.MountAccessRo}, {"/scratch", core.MountAccessCow}, {"/shared", core.MountAccessRw}} {
		attachments = append(attachments, core.AdditionalMount{Source: "/host/external", Destination: entry.destination, Access: entry.access})
	}
	downgraded := attachments[0]
	downgraded.Access = core.MountAccessCow
	var output strings.Builder
	for _, entry := range []struct {
		name        string
		target      core.TargetsTargetLocator
		attachments []core.AdditionalMount
	}{
		{"Podman", core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: "container"}, slices.Clone(attachments)},
		{"Docker with a downgraded overlay", core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container"}, []core.AdditionalMount{downgraded}},
		{"Apple container", core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: "container"}, slices.Clone(attachments)},
		{"Container without external attachments", core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container"}, []core.AdditionalMount{}},
	} {
		storage, err := targets.InspectContainerStorage(&entry.target, entry.attachments, mountExecutor)
		if err != nil {
			t.Fatal(err)
		}
		var expected *string
		for _, harness := range core.HarnessKindAll {
			staged := t.TempDir()
			if err := AppendHelTargetEnvironment(harness, staged, &entry.target); err != nil {
				t.Fatal(err)
			}
			if err := AppendContainerStorageGuidance(harness, staged, &entry.target, nil, storage.ManagedTemporaryVolume, storage.Attachments); err != nil {
				t.Fatal(err)
			}
			text := readFixture(t, filepath.Join(staged, harness.StagedUserPath(harness.AgentInstructionsFile())))
			if expected != nil {
				if text != *expected {
					t.Fatalf("%v: %s", harness, text)
				}
			} else {
				fmt.Fprintf(&output, "=== %s ===\n%s\n", entry.name, text)
				expected = &text
			}
		}
	}
	core.AssertGolden(t, "testdata", "container-attachment-instructions", output.String())
}

func TestProjectMemoryLaunchUsesTargetPathSyntax(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	session := &core.SessionRecord{ID: "session-a"}
	for _, check := range []struct {
		os                   core.SshHostOs
		home, root, baseline string
	}{
		{core.SshHostOsWindows, `C:\Users\test\profile`, `C:\Users\test\profile\projects\hel-0123456789abcdef-session-a\memory`, `C:\Users\test\profile\projects\hel-0123456789abcdef-session-a\.hel-memory-baseline`},
		{core.SshHostOsPosix, `/home/test/profile`, `/home/test/profile/projects/hel-0123456789abcdef-session-a/memory`, `/home/test/profile/projects/hel-0123456789abcdef-session-a/.hel-memory-baseline`},
	} {
		backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Os: check.os}}
		launch, err := ProjectMemoryLaunch(session, nil, nil, "", nil, check.home, backend, nil, &key)
		if err != nil {
			t.Fatal(err)
		}
		if launch.Root != check.root || launch.BaselineRoot != check.baseline {
			t.Errorf("%s: root=%q baseline=%q", check.os, launch.Root, launch.BaselineRoot)
		}
	}
}

func TestProjectMemoryReplicasAreSessionPrivate(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if got := ProjectMemoryReplicaSlug(key, "session-a"); got != "hel-0123456789abcdef-session-a" {
		t.Fatal(got)
	}
	if ProjectMemoryReplicaSlug(key, "session-a") == ProjectMemoryReplicaSlug(key, "session-b") {
		t.Fatal("two sessions share a replica")
	}
}

// managedCodexLaunch is the launch config the upgrade tests prepare.
func managedCodexLaunch(sessionID, cwd string, environment map[string]string) core.WorkerLaunchConfig {
	if environment == nil {
		environment = map[string]string{}
	}
	return core.WorkerLaunchConfig{
		InitialCommands:       []core.InitialWorkerCommand{},
		Subagents:             core.SubagentPolicy{Mode: core.SubagentPolicyNative},
		AgentMailboxesEnabled: true,
		SubtleSubagents:       true,
		ReviewTrigger:         core.ReviewTriggerOff,
		TargetEnvironment:     map[string]string{},
		SessionID:             sessionID,
		Harness:               core.HarnessKindCodex,
		BridgeCommand:         "ignored",
		BridgeArgs:            []string{},
		HarnessRuntime:        core.HarnessRuntimePolicyManaged,
		Environment:           environment,
		ExcludedEnvironment:   []string{},
		Cwd:                   cwd,
		AdditionalDirectories: []string{},
		ExecutionPolicy:       core.ExecutionPolicyConfiguredApprovals,
		ClaudePermissionMode:  core.ClaudePermissionModeAuto,
		MjolnirGuardian:       true,
	}
}

func TestRemoteUpgradePreparesManagedHarnessWithoutTouchingRunningWorker(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "hel")
	writeFixture(t, source, StampedWorker([]byte("managed harness worker")))
	const session = "session-remote"
	var recorder commandRecorder
	executor := digestExecutor("", &recorder)
	executor.executeWithStdin = func(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
		return executor.execute(command)
	}
	launch := managedCodexLaunch(session, "/srv/mj/session-remote/project", nil)

	// A host of its own, so no other test has claimed this store's
	// collection.
	locator := core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &core.SshTarget{Destination: "managed-harness-upgrade@host.test", SSHArgs: []string{}},
		Workspace: "/srv/mj/" + session,
	}
	if err := PrepareManagedHarnessForUpgrade(executor, &locator, session, WorkerInstallHost{Path: source}, &launch); err != nil {
		t.Fatal(err)
	}

	commands := recorder.all()
	var purposes []string
	for _, command := range commands {
		purposes = append(purposes, command.Purpose)
	}
	want := []string{
		"clear managed harness preparation staging",
		"create managed harness preparation staging",
		"remove stale private worker staging",
		"link shared Mjolnir worker into session",
		"stage managed harness launch configuration",
		"prepare exact managed harness",
		"remove managed harness preparation staging",
	}
	if !reflect.DeepEqual(purposes, want) {
		t.Fatalf("%q", purposes)
	}
	for _, purpose := range purposes {
		if strings.Contains(purpose, "stop Mjolnir worker") || strings.Contains(purpose, "start Mjolnir worker") ||
			strings.Contains(purpose, "install the current Mjolnir worker binary") {
			t.Fatalf("the upgrade touched the running worker: %s", purpose)
		}
	}
	prepare := commands[slices.IndexFunc(commands, func(command core.CommandSpec) bool { return command.Purpose == "prepare exact managed harness" })]
	if rendered := prepare.Program + " " + strings.Join(prepare.Args, " "); !strings.Contains(rendered, "worker' 'prepare-harness' '--config'") {
		t.Fatal(rendered)
	}
	// The worker stops preparing at once when nobody holds its input.
	if !prepare.KeepStdinOpen {
		t.Fatal("the preparation's input is not kept open")
	}
}

func TestLocalUpgradePreflightUsesCurrentBinaryAndPreservesLaunchPolicy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291: prepares a local bare worker's managed harness; a Windows host runs the harness it provides")
	}
	var recorded *core.CommandSpec
	var prepared *core.WorkerLaunchConfig
	configRecording := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if len(command.Args) < 4 {
			return core.CommandOutput{}, errors.New("local prepare command did not include its config path")
		}
		copied := *command
		recorded = &copied
		launch, err := core.WorkerLaunchConfigRead(command.Args[3])
		if err != nil {
			return core.CommandOutput{}, err
		}
		prepared = &launch
		return core.CommandOutput{}, nil
	}}
	launch := managedCodexLaunch("session-local", "/workspace/project", map[string]string{"CODEX_HOME": "/configured/profile/home"})
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: core.LocalPathFixture("/worker/session-local")}

	if err := PrepareManagedHarnessForUpgrade(configRecording, &locator, "session-local", WorkerInstallHost{Path: "/controller/hel"}, &launch); err != nil {
		t.Fatal(err)
	}

	if recorded == nil || recorded.Purpose != "prepare exact managed harness" || recorded.Program != "/controller/hel" ||
		!reflect.DeepEqual(recorded.Args[:3], []string{"worker", "prepare-harness", "--config"}) {
		t.Fatalf("%#v", recorded)
	}
	if strings.Contains(recorded.Args[3], "/worker/session-local") {
		t.Fatal(recorded.Args[3])
	}
	if prepared.Environment["CODEX_HOME"] != "/configured/profile/home" || prepared.ExecutionPolicy != core.ExecutionPolicyConfiguredApprovals {
		t.Fatalf("%v", prepared)
	}

	var purposes []string
	failing := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		purposes = append(purposes, command.Purpose)
		return core.CommandOutput{}, errors.New("managed harness installation failed")
	}}
	err := PrepareManagedHarnessForUpgrade(failing, &locator, "session-local", WorkerInstallHost{Path: "/controller/hel"}, &launch)
	requireErrorContains(t, err, "managed harness installation failed")
	if !reflect.DeepEqual(purposes, []string{"prepare exact managed harness"}) {
		t.Fatalf("%q", purposes)
	}
}

// Hard-won: 5461a2c: recovery kept relaunching an incompatible remote worker that could not start
func TestARemoteWorkerWithAMismatchedBinaryIsReplacedBeforeRestart(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	writeFixture(t, source, StampedWorker([]byte("fresh musl worker")))
	var recorder commandRecorder
	executor := digestExecutor(strings.Repeat("0", 64)+"  /root/hel\n", &recorder)
	locator := sshBareLocator("session-remote")
	probe := core.NewCommandSpec("true", nil)
	replaced, err := ReplaceTargetWorkerBinaryIfStale(executor, &locator, "session-remote", &probe, source)
	if err != nil {
		t.Fatal(err)
	}
	if !replaced {
		t.Fatal("a stale remote binary must be replaced")
	}
	if len(recorder.all()) <= 1 {
		t.Fatal("the digest probe must be followed by replacement commands")
	}
}

func TestARemoteRecoveryPlanDefersBinaryRefreshToTheRecoveryTask(t *testing.T) {
	locator := sshBareLocator("session-remote")
	refresh, err := WorkerBinaryRefreshPlan(&locator, "session-remote")
	if err != nil {
		t.Fatal(err)
	}
	switch refresh := refresh.(type) {
	case sessiontypes.WorkerBinaryRefreshDeferred:
		if refresh.Refresh.SessionID != "session-remote" || !reflect.DeepEqual(refresh.Refresh.Locator, locator) {
			t.Fatalf("%#v", refresh)
		}
	case sessiontypes.WorkerBinaryRefreshPrepared:
		t.Fatal("a remote target must defer, not prepare, its binary refresh")
	default:
		t.Fatal("a remote target now gets a binary refresh")
	}
}

func TestSSHPreflightWorkerSourceError(t *testing.T) {
	t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing"))
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "builder", Os: core.SshHostOsPosix}}
	if err := CheckWorkerSourceReadOnly(template); err == nil {
		t.Fatal("an invalid override cannot serve any SSH platform")
	}
	probes := 0
	executor := &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		probes++
		return core.CommandOutput{Stdout: []byte("Linux x86_64\n")}, nil
	}}
	var missing *WorkerSourceError
	target := WorkerTarget{Template: template}
	err := target.Preflight(executor)
	if probes != 1 || !errors.As(err, &missing) || missing.Reason != WorkerSourceInvalidOverride || !strings.Contains(missing.Error(), "MJ_WORKER_BINARY") {
		t.Fatalf("expected missing worker after one SSH probe, got %d probes and %v", probes, err)
	}
	executor.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, errors.New("SSH unavailable")
	}
	if err := target.Preflight(executor); err == nil || errors.As(err, &missing) {
		t.Fatalf("expected SSH probe failure, got %v", err)
	}
}

func TestMixedWorkerSourceFailures(t *testing.T) {
	const child = "MJ_TEST_MIXED_WORKER_FAILURES"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName(testsModule, t.Name())).
			Env(child, "1").IsolatedStore(t.TempDir()).
			EnvRemove("MJ_WORKER_BINARY").EnvRemove("MJ_WORKER_URL").EnvRemove("MJ_WORKER_DIR").Run(t)
		return
	}
	template := core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder", Os: core.SshHostOsPosix}}
	target := WorkerTarget{Template: template}
	arch := "x86_64"
	executor := &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Stdout: []byte(arch + "\n")}, nil
	}}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{})
	checks := []func() error{
		func() error { return CheckWorkerSourceReadOnly(template) },
		func() error { return target.Preflight(executor) },
		func() error { return target.CheckSource(executor) },
	}
	var missing *WorkerSourceError
	for _, check := range checks {
		if err := check(); !errors.As(err, &missing) || missing.Reason != WorkerSourceMissing {
			t.Fatalf("expected absent sources, got %v", err)
		}
	}
	// A directory in place of the first platform's pin makes ReadFile fail even as root.
	cache := core.CurrentDataLayout().PinnedWorkersDir()
	req := WorkerBinaryRequirementPortableLinux
	entry := buildPinEntry(cache, core.WorkerBuildID(), "x86_64", req)
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, check := range checks {
		var pathErr *os.PathError
		if err := check(); errors.As(err, &missing) || !errors.As(err, &pathErr) || pathErr.Path != entry {
			t.Fatalf("expected pin read failure, got %v", err)
		}
	}
	dir := t.TempDir()
	t.Setenv("MJ_WORKER_DIR", dir)
	writeFixture(t, PackagedWorkerBinaryPath(dir, req.Triple("aarch64")), StampedWorker([]byte("worker")))
	// A usable arm worker cannot mask the x86 engine's pin error.
	for _, check := range checks[1:] {
		var pathErr *os.PathError
		if err := check(); !errors.As(err, &pathErr) || pathErr.Path != entry {
			t.Fatalf("expected x86 pin read failure, got %v", err)
		}
	}
	arch = "aarch64"
	for _, check := range checks {
		if err := check(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadOnlyWorkerSourceProblem(t *testing.T) {
	const isolated = "MJ_TEST_READ_ONLY_WORKER_SOURCE"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName(testsModule, t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	source := filepath.Join(t.TempDir(), "worker")
	t.Setenv("MJ_WORKER_BINARY", source)
	key := WorkerBinarySourceKey{Arch: rustArch(), Requirement: WorkerBinaryRequirementLocalHost}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{
		key: {Error: "missing at startup"},
	}})
	if err := CheckWorkerSourceReadOnly(core.TargetTemplateLocalBare{}); err == nil || !strings.Contains(err.Error(), "missing at startup") || !strings.Contains(err.Error(), "MJ_WORKER_BINARY") {
		t.Fatalf("expected startup and current lookup failures, got %v", err)
	}
	writeFixture(t, source, []byte("unstamped"))
	var missing *WorkerSourceError
	if err := CheckWorkerSourceReadOnly(core.TargetTemplateLocalBare{}); !errors.As(err, &missing) || missing.Reason != WorkerSourceInvalidOverride || !strings.Contains(err.Error(), "missing worker build stamp") {
		t.Fatalf("expected incompatible override, got %v", err)
	}
	writeFixture(t, source, StampedWorker([]byte("replacement")))
	if err := CheckWorkerSourceReadOnly(core.TargetTemplateLocalBare{}); err != nil {
		t.Fatalf("replacement unavailable: %v", err)
	}
	if _, err := os.Stat(core.CurrentDataLayout().PinnedWorkersDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no worker cache after preview, stat returned %v", err)
	}

	// A file blocking the digest directory prevents publishing the verified
	// replacement even when the test runs as root.
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(core.CurrentDataLayout().PinnedWorkersDir(), digest), []byte("blocked"))
	err = WorkerTarget{Template: core.TargetTemplateLocalBare{}}.Preflight(&workerTestExecutor{})
	if err == nil || errors.As(err, &missing) || !strings.Contains(err.Error(), "pin the re-resolved worker source") {
		t.Fatalf("expected an operational error pinning the replacement, got %v", err)
	}
}

// A daemon pins its worker sources once, at startup. A pin that no longer
// names a file must send the lookup back to resolution rather than failing
// every session until someone restarts the daemon (#1068).
// Hard-won: 924190f: a cache reaper removed a pinned worker source and sessions failed until restart
func TestAPinnedWorkerSourceWhoseFileIsGoneIsResolvedAgain(t *testing.T) {
	const present = "/pinned/hel"
	exists := func(path string) bool { return path == present }

	if !PinnedSourceIsUsable(WorkerBinaryAvailabilityLocal{Path: present, Source: "pinned"}, nil, exists) {
		t.Fatal("a pin that still names a file is used as it stands")
	}
	if PinnedSourceIsUsable(WorkerBinaryAvailabilityLocal{Path: "/reaped/build/hel", Source: "pinned"}, nil, exists) {
		t.Fatal("a pin whose build directory was removed must be resolved again")
	}
	remote := WorkerBinaryAvailabilityRemote{
		URL:    "https://example.invalid/hel",
		SHA256: strings.Repeat("a", 64),
		Triple: "x86_64-unknown-linux-musl",
	}
	if !PinnedSourceIsUsable(remote, nil, exists) {
		t.Fatal("a remote source is a URL and does not stop existing")
	}
	if PinnedSourceIsUsable(nil, errors.New("no Linux worker for x86_64-unknown-linux-musl"), exists) {
		t.Fatal("a source that never resolved must be tried again, not repeated back")
	}
}

type fixtureEntry struct {
	path   string
	staged bool
}

// fixtureHomeEntries is a fixture harness home shaped like a real one: the
// login and settings a session needs, next to native history, logs, caches
// and the skills the harness maintains itself. Each entry is a
// home-relative path and whether a staged home gets it.
func fixtureHomeEntries(kind core.HarnessKind) []fixtureEntry {
	switch kind {
	case core.HarnessKindCodex:
		return []fixtureEntry{
			{"auth.json", true},
			{"config.toml", true},
			{"AGENTS.md", true},
			{"skills/review/SKILL.md", true},
			{"sessions/2026/09/25/rollout-2026-09-25T09-00-00-native.jsonl", false},
			{"history.jsonl", false},
			{"session_index.jsonl", false},
			{"state_5.sqlite", false},
			{"logs_2.sqlite", false},
			{"thread_history_1.sqlite", false},
			{"models_cache.json", false},
			{"shell_snapshots/snapshot.sh", false},
			{"projects/hel-0123456789abcdef-0123456789abcdef0123456789abcdef/memory/MEMORY.md", false},
			{"skills/.system/imagegen/SKILL.md", false},
		}
	case core.HarnessKindClaude:
		return []fixtureEntry{
			{".credentials.json", true},
			{".claude.json", true},
			{"settings.json", true},
			{"CLAUDE.md", true},
			{"skills/review/SKILL.md", true},
			{"projects/-home-me-app/native.jsonl", false},
			{"history.jsonl", false},
			{"todos/native.json", false},
			{"shell-snapshots/snapshot.sh", false},
			{"statsig/cache", false},
			{"skills/synced/account/SKILL.md", false},
		}
	case core.HarnessKindKimi:
		return []fixtureEntry{
			{"credentials/kimi-code.json", true},
			{"config.toml", true},
			{"device_id", true},
			{"skills/review/SKILL.md", true},
			{"sessions/native/context.jsonl", false},
			{"session_index.jsonl", false},
			{"user-history/history.jsonl", false},
			{"logs/kimi.log", false},
			{"workspaces.json", false},
			{"telemetry/events.json", false},
		}
	case core.HarnessKindGrok:
		return []fixtureEntry{
			{"auth.json", true},
			{"config.toml", true},
			{"agent_id", true},
			{"skills/review/SKILL.md", true},
			{"sessions/native/session_search.sqlite", false},
			{"active_sessions.json", false},
			{"logs/grok.log", false},
			{"models_cache.json", false},
			{"memory-v2/store.json", false},
		}
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		return []fixtureEntry{
			{"auth.json", true},
			{"settings.json", true},
			{"trust.json", true},
			{"skills/review/SKILL.md", true},
			{"cache/models.json", false},
			{"logs/muse.log", false},
		}
	case core.HarnessKindOpenCode:
		// OpenCode 2's login is a row of its database, which also holds
		// every session; staging exports the row and leaves the database
		// behind.
		return []fixtureEntry{
			{"opencode.json", true},
			{"AGENTS.md", true},
			{"skills/review/SKILL.md", true},
			{".data/opencode/auth.json", false},
			{".data/opencode/opencode.db", false},
			{".data/opencode/opencode.db-wal", false},
			{".data/opencode/log/opencode.log", false},
			{".data/opencode/repos/native", false},
		}
	case core.HarnessKindAntigravity:
		return []fixtureEntry{
			{"antigravity-cli/antigravity-oauth-token", true},
			{"antigravity-cli/settings.json", true},
			{"config/projects/default-cli-project.json", true},
			{"AGENTS.md", true},
			{"skills/review/SKILL.md", true},
			{"antigravity-cli/conversations/old.db", false},
			{"settings.json", false},
		}
	case core.HarnessKindMcode:
		return []fixtureEntry{
			{"config.yaml", true},
			{"preferences/mcode-region.json", true},
			{"AGENTS.md", true},
			{"skills/review/SKILL.md", true},
			{"sessions/native/session.json", false},
			{"auth/prod/en/mcode-public/auth.json", false},
		}
	case core.HarnessKindDsh:
		// dsh-acp keeps only its sessions, written atomically through a
		// temporary file beside each record.
		return []fixtureEntry{
			{"profiles/sdk/cordis.patch.yml", true},
			{"profiles/sdk/package.json", true},
			{"cordis.patch.yml", false}, // composed into the SDK patch
			{"dsh-home/cordis.patch.yml", false},
			{"AGENTS.md", true},
			{"skills/review/SKILL.md", true},
			{"sessions/dsh-0123.json", false},
			{"sessions/.dsh-0123.4567.tmp", false},
		}
	case core.HarnessKindRiver:
		return []fixtureEntry{{"AGENTS.md", true}, {"skills/review/SKILL.md", true}, {"config/config.toml", false}, {"data/sign-ins/river.json", false}, {"data/river.db", false}, {"acp/thread/binding.json", false}}
	case core.HarnessKindVibe:
		return []fixtureEntry{
			{"config.toml", true},
			{"AGENTS.md", true},
			{"skills/review/SKILL.md", true},
			{".env", false},
			{"auth_mechanism.json", false},
			{"oidc_tokens.json", false},
			{"trusted_folders.toml", false},
			{"logs/session/unified/0123/meta.json", false},
		}
	case core.HarnessKindCopilot:
		// Copilot keeps its sessions, logs, its session index and its
		// downloaded plugins beside its configuration.
		return []fixtureEntry{
			{"config.json", true},
			{"settings.json", true},
			{"mcp-config.json", true},
			{"copilot-instructions.md", true},
			{"agents/reviewer.agent.md", true},
			{"skills/review/SKILL.md", true},
			{"session-state/0123/events.jsonl", false},
			{"session-store.db", false},
			{"logs/process-1.log", false},
			{"installed-plugins/marketplace.json", false},
		}
	}
	panic(fmt.Sprintf("no fixture home for %v", kind))
}

// filesUnder is every regular file under root, as `/`-separated relative
// paths, sorted.
func filesUnder(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	pending := []string{root}
	for len(pending) > 0 {
		directory := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entries, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			path := filepath.Join(directory, entry.Name())
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				pending = append(pending, path)
				continue
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, filepath.ToSlash(relative))
		}
	}
	sort.Strings(files)
	return files
}

// A staged home is what a session runs from on every target, this machine
// included. It gets exactly the login and settings the session needs, so
// the harness is signed in, and none of the profile home's native history,
// logs or caches.
func TestAStagedHomeGetsTheLoginAndSettingsAndNoNativeHistory(t *testing.T) {
	for _, kind := range core.HarnessKindAll {
		home := t.TempDir()
		staged := t.TempDir()
		for _, entry := range fixtureHomeEntries(kind) {
			body := `{"fixture":true}`
			if kind == core.HarnessKindDsh && strings.HasSuffix(entry.path, core.DshHomePatchFile) {
				body = "[]"
			}
			writeFixture(t, filepath.Join(home, entry.path), []byte(body))
		}
		if kind == core.HarnessKindOpenCode {
			WriteOpencodeDatabase(filepath.Join(home, ".data/opencode/opencode.db"), "sk-fixture")
		}
		profile := core.NewHarnessProfile(kind, home)

		if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
			t.Fatal(err)
		}

		var expected []string
		for _, entry := range fixtureHomeEntries(kind) {
			if entry.staged {
				path := entry.path
				if kind == core.HarnessKindDsh {
					path = "dsh-home/" + path
				}
				expected = append(expected, path)
			}
		}
		if kind == core.HarnessKindMcode {
			config := readFixture(t, filepath.Join(staged, "config.yaml"))
			if !strings.Contains(config, "minimaxModelSource: minimax_api_key") {
				t.Fatalf("config.yaml %q", config)
			}
			if !strings.Contains(config, "${MINIMAX_API_KEY}") {
				t.Fatalf("config.yaml %q", config)
			}
			if !strings.Contains(config, "defaultModel: minimax_api/MiniMax-M4") {
				t.Fatalf("config.yaml %q", config)
			}
		}
		if kind == core.HarnessKindOpenCode {
			expected = append(expected, kind.CredentialFileName())
			var logins any
			if err := json.Unmarshal([]byte(readFixture(t, filepath.Join(staged, kind.CredentialFileName()))), &logins); err != nil {
				t.Fatal(err)
			}
			if !jsonEquals(t, logins, `[{
                    "id": "cred_fixture",
                    "integrationID": "deepseek",
                    "label": "DeepSeek",
                    "active": true,
                    "value": {"type": "key", "key": "sk-fixture"}
                }]`) {
				t.Fatalf("%v", logins)
			}
		}
		sort.Strings(expected)
		if got := filesUnder(t, staged); !reflect.DeepEqual(got, expected) {
			t.Fatalf("%v: %q", kind, got)
		}
		// A harness that reads an API key from its environment has no login.
		_, usesKey := kind.APIKeyVariable()
		if isFile(core.HarnessAuthenticationMarker(kind, staged)) == (usesKey || kind == core.HarnessKindRiver) {
			t.Fatalf("%v is signed in from its staged home", kind)
		}
	}
}

func TestStagedClaudeMailboxHookMergesAndRestagesWithoutDuplicates(t *testing.T) {
	stage := t.TempDir()
	path := filepath.Join(stage, "settings.json")
	userHook := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "user-hook"}}}
	settings, err := json.Marshal(map[string]any{
		"model":       "opus",
		"permissions": map[string]any{"deny": []any{"WebFetch"}},
		"hooks": map[string]any{
			"PostToolBatch": []any{userHook},
			"PreToolUse":    []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "before-tool"}}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, settings)

	const remoteRoot = ".local/share/hel/workers/session"
	if err := ConfigureClaudeMailboxHook(stage, remoteRoot, core.SshHostOsPosix); err != nil {
		t.Fatal(err)
	}
	first := readFixture(t, path)
	if err := ConfigureClaudeMailboxHook(stage, remoteRoot, core.SshHostOsPosix); err != nil {
		t.Fatal(err)
	}
	if readFixture(t, path) != first {
		t.Fatal("restaging changed the settings")
	}

	var document map[string]any
	if err := json.Unmarshal([]byte(first), &document); err != nil {
		t.Fatal(err)
	}
	if document["model"] != "opus" || !jsonEquals(t, jsonAt(document, "permissions", "deny"), `["WebFetch"]`) {
		t.Fatalf("%v", document)
	}
	mailboxHooks := func(document map[string]any) []map[string]any {
		groups, _ := jsonAt(document, "hooks", "PostToolBatch").([]any)
		var hooks []map[string]any
		for _, group := range groups {
			entries, _ := jsonAt(group, "hooks").([]any)
			for _, entry := range entries {
				hook, _ := entry.(map[string]any)
				if command, ok := hook["command"].(string); ok && strings.HasPrefix(command, "MJOLNIR_MAILBOX_HOOK=1 ") {
					hooks = append(hooks, hook)
				}
			}
		}
		return hooks
	}
	groups, _ := jsonAt(document, "hooks", "PostToolBatch").([]any)
	if len(groups) == 0 || !reflect.DeepEqual(jsonRoundTrip(t, groups[0]), jsonRoundTrip(t, userHook)) {
		t.Fatalf("%v", groups)
	}
	hooks := mailboxHooks(document)
	if len(hooks) != 1 {
		t.Fatalf("%v", hooks)
	}
	want := fmt.Sprintf("MJOLNIR_MAILBOX_HOOK=1 %s worker mailbox-hook --socket %s --event PostToolBatch",
		core.PosixQuote(remoteRoot+"/hel"), core.PosixQuote(remoteRoot+"/control.sock"))
	if hooks[0]["command"] != want {
		t.Fatalf("%v", hooks[0]["command"])
	}
	if hooks[0]["timeout"] != float64(core.MailboxHookTimeoutSecs) {
		t.Fatalf("%v", hooks[0]["timeout"])
	}

	if err := ConfigureClaudeMailboxHook(stage, "/worker path/session", core.SshHostOsPosix); err != nil {
		t.Fatal(err)
	}
	updated := mailboxHooks(readJSONFile(t, path))
	if len(updated) != 1 || !strings.Contains(updated[0]["command"].(string), "'/worker path/session/control.sock'") {
		t.Fatalf("%v", updated)
	}
}

func TestWindowsStagedClaudeMailboxKeepsUserHelHook(t *testing.T) {
	stage := t.TempDir()
	path := filepath.Join(stage, "settings.json")
	settings := `{"hooks":{"PostToolBatch":[{"hooks":[{"type":"command","command":"C:\\Users\\person\\hel.exe","args":["worker","mailbox-hook"]}]}]}}`
	if err := os.WriteFile(path, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	root := `.local\share\hel\workers\session`
	for range 2 {
		if err := ConfigureClaudeMailboxHook(stage, root, core.SshHostOsWindows); err != nil {
			t.Fatal(err)
		}
	}
	groups := jsonAt(readJSONFile(t, path), "hooks", "PostToolBatch").([]any)
	if len(groups) != 2 {
		t.Fatalf("groups = %v", groups)
	}
	userHook := jsonAt(groups[0], "hooks").([]any)[0].(map[string]any)
	if userHook["command"] != `C:\Users\person\hel.exe` {
		t.Fatalf("user hook changed: %v", userHook)
	}
	hook := jsonAt(groups[1], "hooks").([]any)[0].(map[string]any)
	if hook["command"] != root+`\hel.exe` || !jsonEquals(t, hook["args"], `["worker","mailbox-hook","--socket",".local\\share\\hel\\workers\\session\\control.sock","--event","PostToolBatch"]`) {
		t.Fatalf("Mjolnir hook = %v", hook)
	}
}

func jsonRoundTrip(t *testing.T, value any) any {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestFixedDelegationGuidanceIsPrivateExactAndIdempotent(t *testing.T) {
	mjolnir := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	for _, harness := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindCodex, core.HarnessKindDsh, core.HarnessKindOpenCode} {
		home := t.TempDir()
		source := filepath.Join(home, harness.AgentInstructionsFile())
		writeFixture(t, source, []byte("User instructions without final newline"))
		for _, policy := range []core.SubagentPolicy{
			{Mode: core.SubagentPolicyNative},
			mjolnir,
			{Mode: core.SubagentPolicyNone},
			mjolnir,
		} {
			for _, offersSubtle := range []bool{true, false} {
				stage := t.TempDir()
				destination := filepath.Join(stage, harness.StagedUserPath(harness.AgentInstructionsFile()))
				if err := CopyProfileEntry(source, destination); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := AppendSubagentPolicy(harness, stage, &policy, 9, offersSubtle); err != nil {
						t.Fatal(err)
					}
				}
				actual := readFixture(t, destination)
				isMjolnir := policy.Mode == core.SubagentPolicyMjolnir
				expected := "User instructions without final newline"
				if isMjolnir {
					expected += "\n\n" + core.DelegationPolicy(9, offersSubtle)
				}
				if actual != expected {
					t.Fatalf("%v %v: %q", harness, policy.Mode, actual)
				}
				if strings.Contains(actual, "$N") || strings.Contains(actual, "$TASK_TYPES") {
					t.Fatal(actual)
				}
				if strings.Contains(actual, "task_type") != (offersSubtle && isMjolnir) {
					t.Fatal(actual)
				}
			}
			if readFixture(t, source) != "User instructions without final newline" {
				t.Fatal("the source instructions changed")
			}
		}
	}
}

// RCL-3: a restart re-hashed and re-copied every unchanged worker, which
// took 30 s for one debug build on a busy disk. An unchanged source is now
// recognised from its path, size, mtime, inode and ctime.
// Hard-won: 8b62e1b: rehashing unchanged worker sources delayed daemon startup by tens of seconds
// Hard-won: daemon heap profile: resolving an unchanged pinned copy still rescanned the executable.
func TestAnUnchangedWorkerSourceIsNotReadAgainWhenPinning(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "worker")
	writeFixture(t, source, StampedWorker([]byte(strings.Repeat("\x07", 4<<20))))
	cache := filepath.Join(directory, "cache")

	first, err := CopyWorkerSourceToCache(source, cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyWorkerBuildIndexed(cache, source); err != nil {
		t.Fatal(err)
	}
	if indexed, ok := IndexedPinnedWorker(cache, first); !ok || indexed != first {
		t.Fatalf("%s %v", indexed, ok)
	}
	if err := VerifyWorkerBuildIndexed(cache, first); err != nil {
		t.Fatal(err)
	}

	// Damage the pinned copy without changing its length. A pin that read
	// the source or re-hashed the copy would notice; the indexed one does
	// not. Move mtime explicitly past the coarse filesystem clock tick so the
	// overwrite cannot share the pin's identity by landing in the same tick.
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	pinnedInfo, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, first, make([]byte, info.Size()))
	damagedTime := pinnedInfo.ModTime().Add(time.Hour)
	if err := os.Chtimes(first, damagedTime, damagedTime); err != nil {
		t.Fatal(err)
	}
	if _, ok := IndexedPinnedWorker(cache, first); ok {
		t.Fatal("a damaged copy is still indexed")
	}
	if err := VerifyWorkerBuildIndexed(cache, first); err == nil {
		t.Fatal("a damaged copy verified")
	}
	if again, err := CopyWorkerSourceToCache(source, cache); err != nil || again != first {
		t.Fatalf("%s %v", again, err)
	}
	if err := VerifyWorkerBuildIndexed(cache, source); err != nil {
		t.Fatal(err)
	}

	// A rewritten source (new size or mtime) is read and checked in full.
	writeFixture(t, source, []byte("legacy worker"))
	if err := VerifyWorkerBuildIndexed(cache, source); err == nil {
		t.Fatal("a rewritten stale source verified")
	}
	if _, err := CopyWorkerSourceToCache(source, cache); err == nil {
		t.Fatal("a rewritten stale source was pinned")
	}
}

func TestAMissingPinnedCopyOrIndexFallsBackToAFullPin(t *testing.T) {
	directory := t.TempDir()
	source := filepath.Join(directory, "worker")
	writeFixture(t, source, StampedWorker([]byte("bytes")))
	cache := filepath.Join(directory, "cache")
	first, err := CopyWorkerSourceToCache(source, cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if again, err := CopyWorkerSourceToCache(source, cache); err != nil || again != first {
		t.Fatalf("%s %v", again, err)
	}
	if err := core.VerifyWorkerBuild(first); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(cache, "index")); err != nil {
		t.Fatal(err)
	}
	if again, err := CopyWorkerSourceToCache(source, cache); err != nil || again != first {
		t.Fatalf("%s %v", again, err)
	}
}

func TestRefreshingProfileConfigurationClearsEveryAWSFileIncludingTheScopeRecord(t *testing.T) {
	executor := newSSHHostExecutor()
	if err := ClearProfileConfiguration(executor, &core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorLocalPodman,
		ContainerID: strings.Repeat("c", 64),
	}, "0123456789abcdef0123456789abcdef", "/home/agent/.codex", core.HarnessKindCodex); err != nil {
		t.Fatal(err)
	}
	commands := executor.recorder.all()
	last := commands[len(commands)-1]
	index := slices.IndexFunc(last.Args, func(argument string) bool { return strings.Contains(argument, "rm -rf") })
	if index < 0 {
		t.Fatal("the removal script runs")
	}
	script := last.Args[index]
	for _, name := range core.AwsCredentialsFiles {
		if !strings.Contains(script, name) {
			t.Fatalf("%s is not cleared: %s", name, script)
		}
	}
}

// Hard-won: 50785454b: read-only source instructions aborted staging; an index read before copying could differ from the replica.
func TestGoldenSessionInstructionsAreAppendedOnceToEachFreshNativeStage(t *testing.T) {
	legacyLaunch, err := os.ReadFile("../worker/testdata/acp/project-memory/legacy-reviewer-launch.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, harness := range []core.HarnessKind{core.HarnessKindKimi, core.HarnessKindOpenCode, core.HarnessKindGrok, core.HarnessKindMuseNative, core.HarnessKindDsh} {
		source := t.TempDir()
		const own = "User's own instructions without a final newline"
		instructionPath := filepath.Join(source, harness.AgentInstructionsFile())
		writeFixture(t, instructionPath, []byte(own))
		originalInfo, err := os.Stat(instructionPath)
		if err != nil {
			t.Fatal(err)
		}
		originalMode := originalInfo.Mode().Perm()
		if err := os.Chmod(instructionPath, originalMode&^0o222); err != nil {
			t.Fatal(err)
		}
		profile := core.NewHarnessProfile(harness, source)
		var launch core.WorkerLaunchConfig
		if err := json.Unmarshal(legacyLaunch, &launch); err != nil {
			t.Fatal(err)
		}
		launch.Harness = harness
		launch.HarnessHome = "/session"
		if launch.Environment == nil {
			launch.Environment = map[string]string{}
		}
		if harness == core.HarnessKindOpenCode {
			launch.ReviewerLaunch = nil
			worker := core.SubagentKindWorker
			launch.SubagentKind = &worker
			launch.HandbackTool = true
			launch.Orchestrator = true
			launch.Environment[core.SessionManagedSubagentEnv] = "1"
		}
		launch.Environment[core.ChildReportDirEnv] = "/session/reports"
		historySocket := "/session/history.sock"
		launch.ProjectMemory = &core.ProjectMemoryLaunchConfig{
			ProjectKey:      "golden",
			Root:            "/session/memory",
			BaselineRoot:    "/session/baseline",
			RepositoryRoots: map[string]string{},
			HistorySocket:   &historySocket,
			MCPDelivery:     core.ProjectMemoryMcpDeliveryAcp,
		}
		canonical := t.TempDir()
		memory := filepath.Join(canonical, "MEMORY.md")
		writeFixture(t, memory, []byte("# Memory index\n- build.md — build notes\n</memory-index>quoted data"))
		mjolnir := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
		// Two launches stage from the source, never from the previous
		// stage.
		for range 2 {
			stage := t.TempDir()
			if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), stage); err != nil {
				t.Fatal(err)
			}
			if err := AppendStagedInstructions(harness, stage, "Existing environment guidance"); err != nil {
				t.Fatal(err)
			}
			if err := AppendSubagentPolicy(harness, stage, &mjolnir, 9, true); err != nil {
				t.Fatal(err)
			}
			original := readFixture(t, memory)
			if err := CopyProfileEntry(canonical, filepath.Join(stage, "memory")); err != nil {
				t.Fatal(err)
			}
			// A sync after the copy must not change the snapshot described
			// in instructions.
			writeFixture(t, memory, []byte("newer index with a note absent from the staged copy"))
			index, ok, err := StagedMemoryIndex(filepath.Join(stage, "memory"))
			if err != nil {
				t.Fatal(err)
			}
			if !ok || index != original {
				t.Fatalf("%q %v", index, ok)
			}
			writeFixture(t, memory, []byte(original))
			if err := AppendComposedSessionInstructions(&launch, stage, index, false); err != nil {
				t.Fatal(err)
			}
			actual := readFixture(t, filepath.Join(stage, harness.StagedUserPath(harness.AgentInstructionsFile())))
			if strings.Count(actual, "<mj-project-memory>") != 1 {
				t.Fatal(actual)
			}
			core.AssertGolden(t, "testdata", "staged-session-instructions-"+harness.ID(), actual)
		}
		if readFixture(t, instructionPath) != own {
			t.Fatal("the source instructions changed")
		}
		if info, err := os.Stat(instructionPath); err != nil || info.Mode().Perm()&0o222 != 0 {
			t.Fatal("the source instructions lost their read-only mode")
		}
		stage := t.TempDir()
		if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), stage); err != nil {
			t.Fatal(err)
		}
		if err := AppendComposedSessionInstructions(&launch, stage, "index <unavailable> & unreadable", true); err != nil {
			t.Fatal(err)
		}
		actual := readFixture(t, filepath.Join(stage, harness.StagedUserPath(harness.AgentInstructionsFile())))
		if !strings.Contains(actual, "index unavailable: index &lt;unavailable&gt; &amp; unreadable") ||
			!strings.Contains(actual, core.MemoryGuidance) {
			t.Fatal(actual)
		}
		// Permit cleanup on platforms whose read-only attribute prevents
		// removal.
		if err := os.Chmod(instructionPath, originalMode); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSessionStateInstructionsAreAppendedOnceForEveryHarness(t *testing.T) {
	text := core.SessionStateInstructions
	for _, expected := range []string{"## Keeping your work across suspend and move", "$MJ_KEEP_DIR", "Git-ignored files are never kept."} {
		if !strings.Contains(text, expected) {
			t.Fatalf("the instructions lack %q", expected)
		}
	}
	for _, harness := range core.HarnessKindAll {
		stage := t.TempDir()
		path := filepath.Join(stage, harness.StagedUserPath(harness.AgentInstructionsFile()))
		writeFixture(t, path, []byte("existing\n"))
		for range 2 {
			if err := AppendSessionStateInstructions(harness, stage); err != nil {
				t.Fatal(err)
			}
		}
		actual := readFixture(t, path)
		if !strings.HasPrefix(actual, "existing\n") || strings.Count(actual, "## Keeping your work across suspend and move") != 1 || !strings.Contains(actual, text) {
			t.Fatalf("%v\n%s", harness, actual)
		}
	}
}

// mbxStagingRecorder records every command with its input, and answers
// `--version` as the container would.
type mbxStagingRecorder struct {
	mu               sync.Mutex
	commands         []core.CommandSpec
	containerVersion string
}

func newMbxStagingRecorder(containerVersion string) *mbxStagingRecorder {
	return &mbxStagingRecorder{containerVersion: containerVersion}
}

func (r *mbxStagingRecorder) executor() *workerTestExecutor {
	return &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.commands = append(r.commands, *command)
		line := command.Program + " " + strings.Join(command.Args, " ")
		stdout := ""
		if strings.Contains(line, "--version") {
			stdout = "mbx " + r.containerVersion
		}
		return commandOutputOf(0, stdout, ""), nil
	}}
}

func (r *mbxStagingRecorder) recorded() []core.CommandSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.commands)
}

func (r *mbxStagingRecorder) lines() []string {
	var lines []string
	for _, command := range r.recorded() {
		lines = append(lines, command.Program+" "+strings.Join(command.Args, " "))
	}
	return lines
}

const mbxSessionWorkerRoot = "/var/lib/hel/workers/0123456789abcdef0123456789abcdef"

func sshPodmanLocator() core.TargetsTargetLocator {
	return core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshPodman,
		SSH:         &core.SshTarget{Destination: "builder@container-host.test", SSHArgs: []string{}},
		ContainerID: "hel-session",
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{
			Kind: core.TargetsPodmanWorkspaceLocatorContainerLayer,
		},
	}
}

func TestALocalContainerMbxIsCopiedCheckedAndOnlyThenPublished(t *testing.T) {
	recorder := newMbxStagingRecorder("1.30.0")
	locator := core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorLocalPodman,
		ContainerID: "hel-session",
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{
			Kind: core.TargetsPodmanWorkspaceLocatorContainerLayer,
		},
	}

	installed, err := StageContainerMbx(recorder.executor(), &locator, mbxSessionWorkerRoot, "/home/dev/.local/bin/mbx", "1.30.0")
	if err != nil {
		t.Fatal(err)
	}

	// Rust compares the two as paths, component by component: the target's
	// path keeps its `/` on a Windows controller, where Join writes `\`.
	if want := filepath.Join(mbxSessionWorkerRoot, "mbx"); core.ComparePaths(installed, want) != 0 {
		t.Fatalf("installed %s, want %s", installed, want)
	}
	lines := recorder.lines()
	if len(lines) == 0 {
		t.Fatal("nothing ran")
	}
	words := strings.Fields(lines[0])
	staged, ok := strings.CutPrefix(words[len(words)-1], "hel-session:")
	if !ok {
		t.Fatalf("%q", lines)
	}
	if !strings.HasPrefix(staged, mbxSessionWorkerRoot+"/.mbx.mj-mbx-") {
		t.Fatal(staged)
	}
	if !strings.HasPrefix(lines[0], "podman cp /home/dev/.local/bin/mbx ") {
		t.Fatalf("%q", lines)
	}
	if len(lines) < 5 {
		t.Fatalf("%q", lines)
	}
	if !strings.Contains(lines[1], "chown") {
		t.Fatalf("%q", lines)
	}
	if !strings.HasSuffix(lines[2], "chmod 755 "+staged) {
		t.Fatalf("%q", lines)
	}
	if !strings.HasSuffix(lines[3], "hel-session "+staged+" --version") {
		t.Fatalf("%q", lines)
	}
	if !strings.HasSuffix(lines[4], "mv -f -- "+staged+" "+installed) {
		t.Fatalf("the executable is verified before it takes the stable path: %q", lines)
	}
	if len(lines) != 5 {
		t.Fatalf("%q", lines)
	}
}

func TestAContainerMbxThatReportsAnotherVersionNeverReplacesTheStablePath(t *testing.T) {
	recorder := newMbxStagingRecorder("1.29.0")
	locator := core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorLocalPodman,
		ContainerID: "hel-session",
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{
			Kind: core.TargetsPodmanWorkspaceLocatorContainerLayer,
		},
	}

	_, err := StageContainerMbx(recorder.executor(), &locator, mbxSessionWorkerRoot, "/home/dev/.local/bin/mbx", "1.30.0")
	if err == nil {
		t.Fatal("a mismatched mbx was published")
	}

	if !strings.Contains(err.Error(), "container reports mbx 1.29.0") {
		t.Fatal(err)
	}
	lines := recorder.lines()
	for _, line := range lines {
		if strings.Contains(line, "'mv'") || strings.Contains(line, " mv ") {
			t.Fatalf("%q", lines)
		}
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "rm") || !strings.Contains(last, ".mbx.mj-mbx-") {
		t.Fatalf("the failed staging file is removed: %q", lines)
	}
	if strings.Contains(last, "/home/dev/.local/bin/mbx") {
		t.Fatal(last)
	}
}

func TestWorkerURLOverridePrecedesBuildPinAndValidatesChecksum(t *testing.T) {
	const caseVariable = "MJ_TEST_WORKER_URL_BUILD_PIN"
	testCase, ok := os.LookupEnv(caseVariable)
	if !ok {
		for _, testCase := range []string{"valid", "missing", "malformed"} {
			directory := t.TempDir()
			test := targets.NewIsolatedTest(targets.TestName(testsModule, "TestWorkerURLOverridePrecedesBuildPinAndValidatesChecksum")).
				IsolatedStore(directory).
				Env(caseVariable, testCase).
				EnvRemove("MJ_WORKER_BINARY").
				EnvRemove("MJ_WORKER_DIR").
				Env("MJ_WORKER_URL", "https://example.invalid/{target}").
				EnvRemove("MJ_WORKER_SHA256")
			if testCase != "missing" {
				checksum := "invalid"
				if testCase == "valid" {
					checksum = strings.Repeat("a", 64)
				}
				test = test.Env("MJ_WORKER_SHA256", checksum)
			}
			test.Run(t)
		}
		return
	}
	directory := t.TempDir()
	cache := filepath.Join(directory, "cache")
	source := filepath.Join(directory, "source")
	writeFixture(t, source, StampedWorker([]byte("cached worker")))
	WorkerBinarySourceSnapshotCapture(cache, func(string, WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
		return WorkerBinaryAvailabilityLocal{Path: source, Source: "installed"}, nil
	})
	result, err := workerBinaryPrerequisiteWithCache("x86_64", WorkerBinaryRequirementPortableLinux,
		filepath.Join(directory, "missing-controller"), isFile, core.VerifyWorkerBuild, &cache)
	if testCase != "valid" {
		if source, ok := errors.AsType[*WorkerSourceError](err); !ok || source.Reason != WorkerSourceInvalidDownload {
			t.Fatalf("expected invalid download for %s checksum, got %v", testCase, err)
		}
	}
	switch testCase {
	case "valid":
		if err != nil {
			t.Fatal(err)
		}
		if remote, ok := result.(WorkerBinaryAvailabilityRemote); !ok || remote.SHA256 != strings.Repeat("a", 64) {
			t.Fatalf("result %#v", result)
		}
	case "missing":
		requireErrorContains(t, err, "MJ_WORKER_URL requires MJ_WORKER_SHA256")
	case "malformed":
		requireErrorContains(t, err, "MJ_WORKER_SHA256 must be")
	default:
		t.Fatal("unknown test case")
	}
}

func TestReloadCandidateInstallAndCleanupLeaveLiveFilesIntact(t *testing.T) {
	// The target is a container, so POSIX even when the controller runs on
	// Windows. Verify its cleanup boundary without using the controller's
	// host filesystem.
	targetRoot := "/var/lib/hel/workers/test-session"
	target := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "container", WorkerRoot: targetRoot}
	var commands []core.CommandSpec
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "inspect worker launch state" {
			return commandOutputOf(1, "absent\n", ""), nil
		}
		commands = append(commands, *command)
		return commandOutputOf(0, "", ""), nil
	}}
	for _, unsafeID := range []string{"..", "/", "", "../worker", "a/b", "a\\b"} {
		if err := RemoveReloadCandidate(executor, &target, targetRoot, unsafeID); err == nil {
			t.Fatalf("removed %q", unsafeID)
		}
	}
	if len(commands) != 0 {
		t.Fatalf("an unsafe candidate ran %v", commands)
	}
	if err := RemoveReloadCandidate(executor, &target, targetRoot, "candidate"); err != nil {
		t.Fatal(err)
	}
	remove := []string{"rm", "-rf", "--", "/var/lib/hel/workers/test-session/reload-candidates/candidate"}
	if len(commands) != 1 || commands[0].Program != "docker" ||
		!slices.Equal(commands[0].Args[max(0, len(commands[0].Args)-len(remove)):], remove) {
		t.Fatalf("commands %v", commands)
	}

	// A real LocalBare worker runs POSIX commands and is not a Windows target.
	if runtime.GOOS != "windows" {
		checkLocalReloadCandidateFiles(t)
	}
}

func checkLocalReloadCandidateFiles(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "test-session")
	home := filepath.Join(dir, "home")
	stage := filepath.Join(dir, "stage")
	for _, path := range []string{root, home, stage} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"launch.json", "ownership.json"} {
		writeFixture(t, filepath.Join(root, name), []byte("live"))
	}
	writeFixture(t, filepath.Join(home, "config.toml"), []byte("live profile"))
	writeFixture(t, filepath.Join(stage, "config.toml"), []byte("candidate profile"))
	launch := filepath.Join(dir, "launch.json")
	manifest := filepath.Join(dir, "manifest.json")
	writeFixture(t, launch, []byte("candidate"))
	writeFixture(t, filepath.Join(dir, "peer.json"), []byte("peer"))
	writeFixture(t, manifest, []byte("manifest"))
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	if err := InstallReloadCandidate(core.ProcessExecutor{}, &locator, "test-session", root, "candidate", manifest, StagedWorkerProfile{
		Launch:      launch,
		Ownership:   launch,
		Profile:     stage,
		SharedPaths: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(root, "reload-candidates/candidate")
	for _, name := range []string{"launch.json", "ownership.json", "peer.json", "manifest.json", "profile/config.toml"} {
		info, err := os.Stat(filepath.Join(candidate, name))
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"launch.json", "ownership.json"} {
		if got := readFixture(t, filepath.Join(root, name)); got != "live" {
			t.Fatalf("%s: %q", name, got)
		}
	}
	if got := readFixture(t, filepath.Join(home, "config.toml")); got != "live profile" {
		t.Fatal(got)
	}
	if err := RemoveReloadCandidate(core.ProcessExecutor{}, &locator, root, "candidate"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(candidate); !os.IsNotExist(err) {
		t.Fatalf("the candidate is still there: %v", err)
	}
	if got := readFixture(t, filepath.Join(root, "launch.json")); got != "live" {
		t.Fatal(got)
	}
	writeFixture(t, filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1}`))
	if err := InstallReloadCandidate(core.ProcessExecutor{}, &locator, "test-session", root, "fenced", manifest, StagedWorkerProfile{
		Launch: launch, Ownership: launch, Profile: stage,
	}); err != nil {
		t.Fatal(err)
	}
	if got := readFixture(t, filepath.Join(root, core.FencedReloadCandidatesDir, "fenced", core.FencedWorkerSettingsFile)); got != "candidate" {
		t.Fatalf("fenced settings: %q", got)
	}
}

func TestStageSecondaryProfileUsesLayeredCanonicalSkills(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, ".agents/skills")
	canonical := filepath.Join(root, ".claude")
	secondary := filepath.Join(root, ".claude2")
	staged := filepath.Join(root, "staged")
	for _, file := range []struct{ path, content string }{
		{filepath.Join(shared, "same/old"), "old"},
		{filepath.Join(shared, "shared/file"), "shared"},
		{filepath.Join(canonical, "skills/same/new"), "canonical"},
		{filepath.Join(canonical, "skills/default/file"), "default"},
		{filepath.Join(secondary, "skills/Same/selected"), "selected"},
		{filepath.Join(secondary, "skills/unique/file"), "unique"},
	} {
		if err := os.MkdirAll(filepath.Dir(file.path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file.path, []byte(file.content), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	profile := core.NewHarnessProfile(core.HarnessKindClaude, secondary)
	sources := core.SkillSourcesLayered(shared, canonical)
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), sources, staged); err != nil {
		t.Fatal(err)
	}
	expected, err := core.SessionSkillsFromSources(profile.Kind, sources.ForProfile(secondary), core.SkillsArchiveFormatGzip, core.SkillsScopeIsolated)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := core.SessionSkills(profile.Kind, staged, core.SkillsArchiveFormatGzip, core.SkillsScopeIsolated)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(expected.Entries(), actual.Entries()) {
		t.Fatalf("staged %v, collected %v", actual.Entries(), expected.Entries())
	}
	for _, name := range []string{"shared/file", "default/file", "Same/selected", "unique/file"} {
		if !isFile(filepath.Join(staged, "skills", name)) {
			t.Fatalf("missing skill file %s", name)
		}
	}
	for _, absent := range []string{"skills/same/new", "skills/same/old"} {
		if _, err := os.Stat(filepath.Join(staged, absent)); !os.IsNotExist(err) {
			t.Fatalf("%s was staged: %v", absent, err)
		}
	}
}

func TestLayeredStagingPreservesExecutableScriptsAndLargeOverride(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bits need Unix")
	}
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	home := filepath.Join(root, "canonical")
	secondary := filepath.Join(root, "claude2")
	staged := filepath.Join(root, "staged")
	for _, path := range []string{
		filepath.Join(shared, "common/run"),
		filepath.Join(home, "skills/private/run"),
		filepath.Join(shared, "viz/shared"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("script"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	asset := filepath.Join(home, "skills/viz/demos/large.bin")
	if err := os.MkdirAll(filepath.Dir(asset), 0o777); err != nil {
		t.Fatal(err)
	}
	bytes := make([]byte, core.MaxSkillsFileBytes+200_000)
	if _, err := rand.Read(bytes); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(asset, bytes, 0o666); err != nil {
		t.Fatal(err)
	}
	profile := core.NewHarnessProfile(core.HarnessKindClaude, secondary)
	sources := core.SkillSourcesLayered(shared, home)
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), sources, staged); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"skills/common/run", "skills/private/run"} {
		info, err := os.Stat(filepath.Join(staged, path))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("%s lost its executable bits: %v", path, info.Mode())
		}
	}
	if info, err := os.Stat(filepath.Join(staged, "skills/viz/demos/large.bin")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the large override was not staged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(staged, "skills/viz/shared")); !os.IsNotExist(err) {
		t.Fatalf("the overridden shared entry was staged: %v", err)
	}
	expected, err := core.SessionSkillsFromSources(profile.Kind, sources, core.SkillsArchiveFormatGzip, core.SkillsScopeIsolated)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := core.CollectSkills(profile.Kind, staged)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(installed.Entries(), expected.Entries()) {
		t.Fatalf("staged %v, collected %v", installed.Entries(), expected.Entries())
	}
}

func TestLayeredSkillsCycleStopsAtSourceRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need Unix")
	}
	for _, sharedLayer := range []bool{true, false} {
		root := t.TempDir()
		shared := filepath.Join(root, "shared")
		home := filepath.Join(root, "home")
		staged := filepath.Join(root, "staged")
		layer := filepath.Join(home, "skills")
		if sharedLayer {
			layer = shared
		}
		for _, directory := range []string{"first", "sibling"} {
			if err := os.MkdirAll(filepath.Join(layer, directory), 0o777); err != nil {
				t.Fatal(err)
			}
		}
		for path, content := range map[string]string{"first/file": "first", "sibling/file": "sibling"} {
			if err := os.WriteFile(filepath.Join(layer, path), []byte(content), 0o666); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(layer, filepath.Join(layer, "first/back")); err != nil {
			t.Fatal(err)
		}
		profile := core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(root, "secondary"))
		sources := core.SkillSourcesLayered(shared, home)
		if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), sources, staged); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(staged, "skills/first/back/sibling")); !os.IsNotExist(err) {
			t.Fatalf("the cycle was followed past its root (shared layer %t): %v", sharedLayer, err)
		}
		expected, err := core.SessionSkillsFromSources(profile.Kind, sources, core.SkillsArchiveFormatGzip, core.SkillsScopeIsolated)
		if err != nil {
			t.Fatal(err)
		}
		installed, err := core.CollectSkills(profile.Kind, staged)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(installed.Entries(), expected.Entries()) {
			t.Fatalf("shared layer %t: staged %v, collected %v", sharedLayer, installed.Entries(), expected.Entries())
		}
	}
}

func TestStagingAndSyncSkipNonDirectorySkillRoots(t *testing.T) {
	for _, sharedIsFile := range []bool{true, false} {
		for _, symlink := range []bool{false, true} {
			if symlink && runtime.GOOS == "windows" {
				continue
			}
			root := t.TempDir()
			shared := filepath.Join(root, "shared")
			home := filepath.Join(root, "home")
			staged := filepath.Join(root, "staged")
			if err := os.MkdirAll(home, 0o777); err != nil {
				t.Fatal(err)
			}
			fileRoot, validRoot := filepath.Join(home, "skills"), shared
			if sharedIsFile {
				fileRoot, validRoot = shared, filepath.Join(home, "skills")
			}
			if err := os.MkdirAll(filepath.Join(validRoot, "skill"), 0o777); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(validRoot, "skill/file"), []byte("valid"), 0o666); err != nil {
				t.Fatal(err)
			}
			if symlink {
				target := filepath.Join(root, "file-target")
				if err := os.WriteFile(target, []byte("not a directory"), 0o666); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, fileRoot); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(fileRoot, []byte("not a directory"), 0o666); err != nil {
				t.Fatal(err)
			}
			profile := core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(root, "secondary"))
			sources := core.SkillSourcesLayered(shared, home)
			if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), sources, staged); err != nil {
				t.Fatal(err)
			}
			expected, err := core.SessionSkillsFromSources(profile.Kind, sources, core.SkillsArchiveFormatGzip, core.SkillsScopeIsolated)
			if err != nil {
				t.Fatal(err)
			}
			if len(expected.Entries()) != 1 {
				t.Fatalf("sharedIsFile=%t symlink=%t: %v", sharedIsFile, symlink, expected.Entries())
			}
			installed, err := core.CollectSkills(profile.Kind, staged)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(installed.Entries(), expected.Entries()) {
				t.Fatalf("sharedIsFile=%t symlink=%t: staged %v, collected %v", sharedIsFile, symlink, installed.Entries(), expected.Entries())
			}
		}
	}
}

func TestNonUtf8SkillNamesStageAndSyncWithoutBlockingValidSkills(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file name that is not UTF-8 needs Unix")
	}
	// macOS filesystems reject non-UTF-8 names with EILSEQ, so the names this
	// test needs can only exist where the platform allows arbitrary bytes.
	if runtime.GOOS == "darwin" {
		t.Skip("macOS rejects a file name that is not UTF-8")
	}
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	home := filepath.Join(root, "home")
	staged := filepath.Join(root, "staged")
	bad := "bad-\xff"
	for _, directory := range []string{filepath.Join(shared, "valid"), filepath.Join(home, "skills")} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(shared, "valid/file"): "valid",
		filepath.Join(shared, "valid", bad): "nested",
		filepath.Join(shared, bad):          "shared",
		filepath.Join(home, "skills", bad):  "harness",
	} {
		if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	profile := core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(root, "secondary"))
	sources := core.SkillSourcesLayered(shared, home)
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), sources, staged); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(staged, "skills", bad)); err != nil || string(got) != "harness" {
		t.Fatalf("the harness entry with a non-UTF-8 name was staged as %q: %v", got, err)
	}
	if info, err := os.Stat(filepath.Join(staged, "skills/valid", bad)); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the nested non-UTF-8 name was not staged: %v", err)
	}
	expected, err := core.SessionSkillsFromSources(profile.Kind, sources, core.SkillsArchiveFormatGzip, core.SkillsScopeIsolated)
	if err != nil {
		t.Fatal(err)
	}
	if len(expected.Entries()) != 1 {
		t.Fatalf("%v", expected.Entries())
	}
	installed, err := core.CollectSkills(profile.Kind, staged)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(installed.Entries(), expected.Entries()) {
		t.Fatalf("staged %v, collected %v", installed.Entries(), expected.Entries())
	}
}

func TestProjectMemorySeedRootUsesTargetPathSyntax(t *testing.T) {
	for _, test := range []struct {
		name           string
		os             core.SshHostOs
		baseline, seed string
	}{
		{"windows-drive", core.SshHostOsWindows, `C:\Users\test\profile\projects\one\.hel-memory-baseline`, `C:\Users\test\profile\projects\one\.hel-memory-seed`},
		{"windows-unc", core.SshHostOsWindows, `\\server\share\profile\projects\two\.hel-memory-baseline`, `\\server\share\profile\projects\two\.hel-memory-seed`},
		{"windows-relative", core.SshHostOsWindows, `.local\share\hel\profile\projects\three\.hel-memory-baseline`, `.local\share\hel\profile\projects\three\.hel-memory-seed`},
		{"posix-backslash", core.SshHostOsPosix, `/home/test/a\b/.hel-memory-baseline`, `/home/test/a\b/.hel-memory-seed`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := core.ProjectMemorySeedRootForTarget(test.baseline, test.os); got != test.seed {
				t.Fatalf("seed = %q, want %q", got, test.seed)
			}
		})
	}
}

func TestWorkerOverrideStatFailure(t *testing.T) {
	const isolated = "MJ_TEST_WORKER_OVERRIDE_STAT"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName(testsModule, t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	path := filepath.Join(t.TempDir(), strings.Repeat("w", 300))
	t.Setenv("MJ_WORKER_BINARY", path)
	_, statErr := os.Stat(path)
	if statErr == nil || errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected a stat failure for an oversized filename, got %v", statErr)
	}
	if err := PinWorkerBinarySources(); err != nil {
		t.Fatal(err)
	}
	_, err := PinnedWorkerBinarySources.Get().Resolve(rustArch(), WorkerBinaryRequirementLocalHost)
	if err == nil || !strings.Contains(err.Error(), statErr.Error()) {
		t.Errorf("startup lost the override stat failure: %v", err)
	}
	for _, pin := range []bool{false, true} {
		_, err := resolveWorkerSource(t.Context(), rustArch(), WorkerBinaryRequirementLocalHost, pin)
		var missing *WorkerSourceError
		var pathErr *os.PathError
		if errors.As(err, &missing) || !errors.As(err, &pathErr) || pathErr.Path != path {
			t.Errorf("pin=%v: expected override stat failure, got %v", pin, err)
		}
	}
}
