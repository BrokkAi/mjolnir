//go:build unix

// Port of mj-worker-staging/src/worker_binary/tests.rs, part 2: the
// `#[cfg(unix)]` tests of upgrade staging, harness preflight and the default
// bridge scripts.

package workerstaging

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestUpgradePreparationLeavesTheInstalledWorkerUnchangedUntilPromotion(t *testing.T) {
	directory := t.TempDir()
	const sessionID = "12121212121212121212121212121212"
	workerRoot := filepath.Join(directory, sessionID)
	makeFixtureDir(t, workerRoot)
	installed := filepath.Join(workerRoot, "hel")
	source := filepath.Join(directory, "new-worker")
	writeFixture(t, installed, []byte("running-worker"))
	writeFixture(t, source, StampedWorker([]byte("replacement-worker")))
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	executor := core.ProcessExecutor{}
	if _, err := StageWorkerBinaryForUpgrade(executor, &locator, sessionID, WorkerInstallHost{Path: filepath.Join(directory, "missing")}); err == nil {
		t.Fatal("a missing source was staged")
	}
	if readFixture(t, installed) != "running-worker" {
		t.Fatal("a failed stage changed the installed worker")
	}
	staging, err := StageWorkerBinaryForUpgrade(executor, &locator, sessionID, WorkerInstallHost{Path: source})
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Close()
	if readFixture(t, installed) != "running-worker" {
		t.Fatal("staging changed the installed worker")
	}
	abandoned, err := StageWorkerBinaryForUpgrade(executor, &locator, sessionID, WorkerInstallHost{Path: source})
	if err != nil {
		t.Fatal(err)
	}
	if staging.Name() == abandoned.Name() {
		t.Fatal("two stagings share a name")
	}
	abandonedPath := filepath.Join(workerRoot, abandoned.Name())
	if !fixtureExists(abandonedPath) {
		t.Fatal("the second staging is missing")
	}
	abandoned.Close()
	if fixtureExists(abandonedPath) {
		t.Fatal("a dropped staging survived")
	}
	if !fixtureExists(filepath.Join(workerRoot, staging.Name())) {
		t.Fatal("the held staging was removed")
	}
	if readFixture(t, installed) != "running-worker" {
		t.Fatal("staging changed the installed worker")
	}
	owner := workerPermitFor(t, sessionID, "test upgrade")
	if err := InstallStagedWorkerBinary(owner, staging.Name(), executor, &locator, sessionID); err != nil {
		t.Fatal(err)
	}
	if readFixture(t, installed) != string(StampedWorker([]byte("replacement-worker"))) {
		t.Fatal("promotion did not install the staged worker")
	}
}

// The incident on precision-3260: every failed upload left a truncated
// `hel.prepared-*.next` behind, 39 of them in one worker root. A failed
// upload now removes its own partial file, and the next staging removes any
// left by an earlier daemon, while a staging still in use is kept.
// Hard-won: f54a670: a full disk left partial worker uploads and truncated files
func TestFailedWorkerStagingLeavesNoPartialUploadAndSweepsStaleOnes(t *testing.T) {
	// Runs commands for real, except that the upload writes 32 KiB of its
	// file and then fails the way scp does on a full disk.
	fail := false
	process := core.ProcessExecutor{}
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if fail && command.Purpose == "stage replacement Mjolnir worker" {
			if err := os.WriteFile(command.Args[1], make([]byte, 32*1024), 0o666); err != nil {
				panic(err)
			}
			return commandOutputOf(1, "", "cp: error writing: No space left on device"), nil
		}
		return process.Execute(command)
	}}

	directory := t.TempDir()
	const sessionID = "34343434343434343434343434343434"
	workerRoot := filepath.Join(directory, sessionID)
	makeFixtureDir(t, workerRoot)
	source := filepath.Join(directory, "new-worker")
	writeFixture(t, source, StampedWorker([]byte("replacement-worker")))
	stale := filepath.Join(workerRoot, "hel.prepared-upgrade-stage-0123.next")
	writeFixture(t, stale, make([]byte, 32*1024))
	writeFixture(t, filepath.Join(workerRoot, "hel"), []byte("running-worker"))
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	held, err := StageWorkerBinaryForUpgrade(executor, &locator, sessionID, WorkerInstallHost{Path: source})
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if fixtureExists(stale) {
		t.Fatal("a stale partial upload survived staging")
	}
	fail = true
	writeFixture(t, source, StampedWorker([]byte("different-replacement-worker")))
	_, err = StageWorkerBinaryForUpgrade(executor, &locator, sessionID, WorkerInstallHost{Path: source})
	requireErrorContains(t, err, "No space left on device")
	entries, err := os.ReadDir(workerRoot)
	if err != nil {
		t.Fatal(err)
	}
	var remaining []string
	for _, entry := range entries {
		remaining = append(remaining, entry.Name())
	}
	slices.Sort(remaining)
	if !reflect.DeepEqual(remaining, []string{"hel", held.Name()}) {
		t.Fatalf("%q", remaining)
	}
}

func profileWithPath(kind core.HarnessKind, home, path string) core.HarnessProfile {
	profile := core.NewHarnessProfile(kind, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"PATH": path})
	return profile
}

func TestNodePreflightAcceptsAManagedRuntimeWhenNodeIsMissing(t *testing.T) {
	directory := t.TempDir()
	system := "Linux"
	if runtime.GOOS == "darwin" {
		system = "Darwin"
	}
	var machine string
	switch rustArch() {
	case "x86_64":
		machine = "x86_64"
	case "aarch64":
		machine = "aarch64"
		if runtime.GOOS == "darwin" {
			machine = "arm64"
		}
	default:
		t.Fatalf("test has no uname mapping for %s", rustArch())
	}
	core.InstallFakeCommand(directory, "uname",
		fmt.Sprintf("#!/bin/sh\ncase \"$1\" in -s) echo %s ;; -m) echo %s ;; esac\n", system, machine))
	profile := profileWithPath(core.HarnessKindCodex, directory, directory)
	if err := PreflightHarness(core.TargetTemplateLocalBare{}, &profile, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
}

func TestNodePreflightExplainsWhenTheTargetHasNoManagedRuntime(t *testing.T) {
	directory := t.TempDir()
	profile := profileWithPath(core.HarnessKindCodex, directory, directory)
	err := PreflightHarness(core.TargetTemplateLocalBare{}, &profile, core.ProcessExecutor{})
	if err == nil || !strings.HasPrefix(err.Error(),
		"Codex launch preflight failed on local host; provide Node.js 22.0.0+ with npm and npx on the target PATH") {
		t.Fatalf("%v", err)
	}
	requireErrorContains(t, err, "managed Node.js has no artifact")
}

func TestDshPreflightRequiresCompatibleNodeEvenWithACurrentBinary(t *testing.T) {
	directory := t.TempDir()
	current := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'dsh-acp %s'; fi\n", core.DshACPVersion)
	core.InstallFakeCommand(directory, "dsh-acp", current)
	profile := profileWithPath(core.HarnessKindDsh, directory, directory)

	err := PreflightHarness(core.TargetTemplateLocalBare{}, &profile, core.ProcessExecutor{})
	requireErrorContains(t, err, "provide Node.js 24.9.0+ with npm and npx", "managed Node.js has no artifact")

	core.InstallFakeCommand(directory, "node", "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v24.21.0; fi\nexit 0\n")
	for _, command := range []string{"npm", "npx"} {
		core.InstallFakeCommand(directory, command, "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.19.0; fi\nexit 0\n")
	}
	if err := PreflightHarness(core.TargetTemplateLocalBare{}, &profile, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
}

// runBridge runs a bridge launch with a clean environment of environment.
func runBridge(t *testing.T, program string, arguments []string, environment ...string) core.ProcessOutput {
	t.Helper()
	process := exec.Command(program, arguments...)
	process.Env = environment
	output, err := core.RunWithInput(process, nil)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// runDefaultBridge runs a default bridge script with launcher in the
// target's home and no harness on PATH. Returns the script's stdout and
// stderr.
func runDefaultBridge(t *testing.T, harness core.HarnessKind, launcher, script string) (string, string) {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, "fake-bin")
	makeFixtureDir(t, bin)
	executable := filepath.Join(home, launcher)
	writeFixture(t, executable, []byte(script))
	if err := os.Chmod(executable, 0o755); err != nil {
		t.Fatal(err)
	}
	command, arguments := BridgeLaunch(harness, core.ExecutionPolicyConfiguredApprovals)
	output := runBridge(t, command, arguments, "HOME="+home, "PATH="+bin+":/usr/bin:/bin")
	if !output.Status.Success() {
		t.Fatalf("bridge script failed: %s %s", output.Stdout, output.Stderr)
	}
	return string(output.Stdout), string(output.Stderr)
}

// DSH reads the staged AGENTS.md from its home inside DSH_ACP_DATA_DIR. The
// launch clears DSH_ACP_SYSTEM_PROMPT so a value from the target's login
// shell cannot deliver the same instructions a second time, and a launch
// without a staged home refuses rather than let dsh-acp keep its sessions in
// the repository it runs in.
func TestDshLaunchUsesNativeAgentsMdWithoutDuplicateSystemPrompt(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "fake-bin")
	makeFixtureDir(t, bin)
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then printf 'dsh-acp %s\\n'; exit 0; fi\nprintf '%%s|%%s|%%s|%%s' \"$*\" \"$DSH_ACP_SYSTEM_PROMPT\" \"$DSH_ACP_DATA_DIR\" \"$DSH_ACP_DSH_HOME\"\n", core.DshACPVersion)
	core.InstallFakeCommand(bin, "dsh-acp", script)
	core.InstallFakeCommand(bin, "node", "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v24.21.0; fi\nexit 0\n")
	staged := filepath.Join(root, "staged")
	makeFixtureDir(t, staged)
	instructions := "Keep durable results in the repository.\n\nQuote \"this\", `not this`, $HOME and 'that'."
	writeFixture(t, filepath.Join(staged, "dsh-home/AGENTS.md"), []byte(instructions+"\n"))
	launch := func(dataDir *string) (core.ProcessOutput, error) {
		environment := map[string]string{}
		if dataDir != nil {
			environment["DSH_ACP_DATA_DIR"] = *dataDir
		}
		launchEnvironment, err := core.DshLaunchEnvironment(environment)
		if err != nil {
			return core.ProcessOutput{}, err
		}
		processEnvironment := []string{
			"HOME=" + root,
			"PATH=" + bin + ":/usr/bin:/bin",
			"DSH_ACP_SYSTEM_PROMPT=from the login shell",
		}
		// Rust's BTreeMap envs, in key order; a later value replaces an
		// earlier one.
		for _, values := range []map[string]string{environment, launchEnvironment} {
			for _, key := range slices.Sorted(maps.Keys(values)) {
				processEnvironment = append(processEnvironment, key+"="+values[key])
			}
		}
		return runBridge(t, filepath.Join(bin, "dsh-acp"), nil, processEnvironment...), nil
	}
	mustLaunch := func(dataDir *string) core.ProcessOutput {
		t.Helper()
		output, err := launch(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}

	output := mustLaunch(&staged)
	if !output.Status.Success() || string(output.Stdout) != "||"+staged+"|"+staged+"/dsh-home" {
		t.Fatalf("%v %q %q", output.Status, output.Stdout, output.Stderr)
	}

	// The native loader accepts instruction files up to 1 MiB. Mjolnir
	// checks the staged file first so an oversized file names the profile's
	// own file before a session launches rather than failing later in
	// dsh-acp.
	home := filepath.Join(root, "profile")
	makeFixtureDir(t, home)
	own := filepath.Join(home, "AGENTS.md")
	profile := core.NewHarnessProfile(core.HarnessKindDsh, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "sk-dummy"})
	refusal := func(err error) string {
		t.Helper()
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("a refusal for the client, not %v", err)
		}
		if refusal.Kind() != core.RefusalKindPrecondition {
			t.Fatalf("refusal kind %v", refusal.Kind())
		}
		message := refusal.Message()
		// The words name the file as the harness does; where it is stays in the
		// cause, for the log.
		if !strings.HasPrefix(message, "profile \"dsh\": ") || !strings.Contains(message, "AGENTS.md") || strings.Contains(message, home) {
			t.Fatal(message)
		}
		if cause := strings.Join(core.ErrorChain(err), ": "); !strings.Contains(cause, own) {
			t.Fatalf("the cause lost %s: %s", own, cause)
		}
		return message
	}

	// The largest native instruction file starts, and one byte more is
	// refused before the launch.
	limit := core.DshACPInstructionsLimit
	largest := strings.Repeat("é", limit/2)
	if len(largest) != limit {
		t.Fatal("the largest file is not at the limit")
	}
	writeFixture(t, own, []byte(largest))
	if err := profile.EnsureReadyAt("dsh", core.ProfileOnlySite(core.ThisMachineOS())); err != nil {
		t.Fatal(err)
	}
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	if err := profile.EnsureStagedInstructionsDeliverable("dsh", staged); err != nil {
		t.Fatal(err)
	}
	output = mustLaunch(&staged)
	if !output.Status.Success() || string(output.Stdout) != "||"+staged+"|"+staged+"/dsh-home" {
		t.Fatalf("%v %q", output.Status, output.Stdout)
	}
	writeFixture(t, own, []byte(largest+"x"))
	// Hard-won: DSH campaign 2026-10-23: one byte too many reached the user only as relay noise naming the staged copy
	message := refusal(profile.EnsureReadyAt("dsh", core.ProfileOnlySite(core.ThisMachineOS())))
	if !strings.Contains(message, fmt.Sprintf("is %d bytes", limit+1)) ||
		!strings.Contains(message, fmt.Sprintf("at most %d bytes", limit)) ||
		!strings.HasSuffix(message, "Shorten the file by at least 1 byte.") {
		t.Fatal(message)
	}
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	message = refusal(profile.EnsureStagedInstructionsDeliverable("dsh", staged))
	if !strings.Contains(message, fmt.Sprintf("is %d bytes", limit+1)) || !strings.Contains(message, fmt.Sprintf("at most %d bytes", limit)) {
		t.Fatal(message)
	}

	// Mjolnir's note about a container can take a file the profile alone
	// could load over the limit; the staged file is refused before it
	// travels.
	within := limit - 10
	writeFixture(t, own, []byte(strings.Repeat("x", within)))
	if err := profile.EnsureReadyAt("dsh", core.ProfileOnlySite(core.ThisMachineOS())); err != nil {
		t.Fatal(err)
	}
	if err := StageProfile(&profile, core.ProfileOnlySite(core.ThisMachineOS()), core.SkillSourcesForHome(profile.Home), staged); err != nil {
		t.Fatal(err)
	}
	if err := AppendHelTargetEnvironment(core.HarnessKindDsh, staged, &core.TargetsTargetLocator{
		Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: "container",
	}); err != nil {
		t.Fatal(err)
	}
	total := within + len("\n\n") + len(MJContainerEnvironment)
	message = refusal(profile.EnsureStagedInstructionsDeliverable("dsh", staged))
	if !strings.Contains(message, fmt.Sprintf("is %d bytes", within)) ||
		!strings.Contains(message, fmt.Sprintf("with the %d bytes Mjolnir adds to describe", total-within)) ||
		!strings.Contains(message, fmt.Sprintf("would be %d bytes", total)) ||
		!strings.Contains(message, fmt.Sprintf("at least %d bytes", total-limit)) {
		t.Fatal(message)
	}

	// Hard-won: DSH campaign 2026-10-23: invalid instructions reached the user
	// as relay noise instead of a refusal naming the profile's file.
	writeFixture(t, own, []byte("\xff\xfeK\x00e\x00e\x00p\x00\n\x00"))
	message = refusal(profile.EnsureReadyAt("dsh", core.ProfileOnlySite(core.ThisMachineOS())))
	if !strings.Contains(message, "is not UTF-8 text (line 1 has") {
		t.Fatal(message)
	}

	// Hard-won: c330ea5f2: a directory AGENTS.md passed readiness but failed
	// when dsh-acp opened the session.
	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	makeFixtureDir(t, own)
	message = refusal(profile.EnsureReadyAt("dsh", core.ProfileOnlySite(core.ThisMachineOS())))
	if !strings.Contains(message, "is not a regular file") || !strings.Contains(message, "Replace it with a regular file.") {
		t.Fatal(message)
	}

	if err := os.Remove(filepath.Join(staged, "dsh-home/AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	output = mustLaunch(&staged)
	if !output.Status.Success() || string(output.Stdout) != "||"+staged+"|"+staged+"/dsh-home" {
		t.Fatalf("%v %q", output.Status, output.Stdout)
	}

	if _, err := launch(nil); err == nil || !strings.Contains(err.Error(), "DSH_ACP_DATA_DIR") {
		t.Fatal(err)
	}
}

// A Kimi launcher's installer lines on stdout reached the ACP transport and
// broke initialize (#1136). The managed path installs the pinned artifact
// before launch, so the default bridge starts the ACP server directly.
// Hard-won: 2fe3b29: Kimi installer output contaminated ACP stdout
func TestKimiDefaultBridgeStartsInstalledAcpWithCleanStdout(t *testing.T) {
	stdout, stderr := runDefaultBridge(t, core.HarnessKindKimi, ".kimi-code/bin/kimi",
		"#!/bin/sh\nprintf '{\"jsonrpc\":\"2.0\",\"args\":\"%s\"}\\n' \"$*\"\n")
	if stdout != "{\"jsonrpc\":\"2.0\",\"args\":\"acp\"}\n" || stderr != "" {
		t.Fatalf("%q %q", stdout, stderr)
	}
}

func TestGrokDefaultBridgeStartsInstalledAcpWithCleanStdout(t *testing.T) {
	stdout, stderr := runDefaultBridge(t, core.HarnessKindGrok, ".grok/bin/grok",
		"#!/bin/sh\nprintf '{\"jsonrpc\":\"2.0\",\"args\":\"%s\"}\\n' \"$*\"\n")
	if stdout != "{\"jsonrpc\":\"2.0\",\"args\":\"agent stdio\"}\n" || stderr != "" {
		t.Fatalf("%q %q", stdout, stderr)
	}
}

// The launch and ownership files reach an SSH container host on the install
// script's stdin, not in commands of their own or in argv, and the script's
// first step unpacks them where the later steps copy from.
func TestSSHContainerInstallCarriesWorkerFilesOnTheInstallScriptStdin(t *testing.T) {
	fixture := NewPodmanInstallFixture()
	defer fixture.Close()
	writeFixture(t, fixture.LaunchConfig, []byte(`{"launch":"launch-marker-5d1"}`))
	writeFixture(t, fixture.Ownership, []byte(`{"owner":"ownership-marker-9c2"}`))
	executor := newSSHHostExecutor()
	const session = "fedcba9876543210fedcba9876543210"
	root, err := core.WorkerRoot(&fixture.Locator, session)
	if err != nil {
		t.Fatal(err)
	}
	if err := installWorkerFiles(executor, &fixture.Locator, session, root, root+"/profile",
		WorkerInstallHost{Path: fixture.WorkerBinary}, fixture.LaunchConfig, fixture.Ownership,
		fixture.ProfileStage, core.WorkerRootLayouts(false)); err != nil {
		t.Fatal(err)
	}
	commands := executor.recorder.take()
	var purposes []string
	for _, command := range commands {
		purposes = append(purposes, command.Purpose)
	}
	for _, removed := range []string{"create remote upload staging", "upload remote container worker file"} {
		if slices.Contains(purposes, removed) {
			t.Fatalf("%q", purposes)
		}
	}
	var installs []core.CommandSpec
	for _, command := range commands {
		if command.Purpose == "install remote container worker" {
			installs = append(installs, command)
		}
	}
	if len(installs) != 1 {
		t.Fatalf("%q", purposes)
	}
	install := installs[0]
	for _, command := range commands {
		argv := command.Program + " " + strings.Join(command.Args, " ")
		if strings.Contains(argv, "marker-") {
			t.Fatalf("worker file bytes in argv: %s", argv)
		}
	}
	archive, ok := install.SensitiveStdin()
	if !ok {
		t.Fatal("worker files on stdin")
	}
	type archived struct {
		name  string
		mode  int64
		bytes string
	}
	var files []archived
	reader := tar.NewReader(bytes.NewReader(archive))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, archived{header.Name, header.Mode, string(body)})
	}
	want := []archived{
		{"settings.json", 0o600, readFixture(t, fixture.LaunchConfig)},
		{"ownership.json", 0o600, readFixture(t, fixture.Ownership)},
		{"peer.json", 0o600, readFixture(t, filepath.Join(filepath.Dir(fixture.Ownership), "peer.json"))},
	}
	if !slices.Equal(files, want) {
		t.Fatalf("%+v", files)
	}

	// Run the script as the host's login shell would, against an engine that
	// records the files it is asked to copy into the container.
	home := t.TempDir()
	shim := filepath.Join(home, "shim")
	if err := os.Mkdir(shim, 0o777); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(shim, "podman"), []byte("#!/bin/sh\nif [ \"$1\" = cp ]; then case \"$2\" in */settings.json|*/ownership.json|*/peer.json)\n"+
		"cp -- \"$2\" \"$HOME/seen-${2##*/}\"; ls -l \"$2\" | cut -c1-10 > \"$HOME/mode-${2##*/}\";; esac; fi\n"))
	if err := os.Chmod(filepath.Join(shim, "podman"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := core.NewCommandSpec("sh", []string{"-c", install.Args[len(install.Args)-1]})
	run.Cwd = &home
	run.Env["HOME"] = home
	run.Env["PATH"] = shim + ":" + os.Getenv("PATH")
	run = run.WithSensitiveStdin(archive)
	output, err := core.ProcessExecutor{}.Execute(&run)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d: %s", output.Status, output.Stderr)
	}
	for _, file := range []struct{ name, original string }{
		{"settings.json", fixture.LaunchConfig},
		{"ownership.json", fixture.Ownership},
		{"peer.json", filepath.Join(filepath.Dir(fixture.Ownership), "peer.json")},
	} {
		if got := readFixture(t, filepath.Join(home, "seen-"+file.name)); got != readFixture(t, file.original) {
			t.Fatalf("%s = %q", file.name, got)
		}
		if got := strings.TrimSpace(readFixture(t, filepath.Join(home, "mode-"+file.name))); got != "-rw-------" {
			t.Fatalf("%s mode %q", file.name, got)
		}
	}
	// The staging is gone once the install succeeded.
	if _, err := os.Stat(filepath.Join(home, core.RemoteUploadStaging, session)); err == nil {
		t.Fatal("the upload staging survived the install")
	}
}

func TestHostBareRestageUnlinksPersonalHomeBeforeInstall(t *testing.T) {
	localSSH := &workerTestExecutor{}
	localSSH.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "ssh" {
			t.Fatalf("program %q", command.Program)
		}
		local := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
		return core.ProcessExecutor{}.Execute(&local)
	}
	temp := t.TempDir()
	personal := filepath.Join(temp, "personal")
	if err := os.Mkdir(personal, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(personal, "auth.json"), []byte("personal"), 0o666); err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	root := filepath.Join(temp, "data")
	home := filepath.Join(root, "workers", id, "profile")
	if err := os.MkdirAll(filepath.Dir(home), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(personal, home); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{
		Kind:     core.TargetsTargetLocatorSshHostBare,
		SSH:      &core.SshTarget{Destination: "test", SSHArgs: []string{}},
		DataRoot: root,
	}
	if err := ClearProfileConfiguration(localSSH, &locator, id, home, core.HarnessKindCodex); err == nil {
		t.Fatal("a profile home that is a link was cleared")
	}
	expectPersonal := func() {
		t.Helper()
		contents, err := os.ReadFile(filepath.Join(personal, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
		if string(contents) != "personal" {
			t.Fatalf("personal login %q", contents)
		}
	}
	expectPersonal()
	if err := UnlinkHostBareProfileHome(localSSH, &locator, id, home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the link remains: %v", err)
	}
	expectPersonal()
}

// Hard-won: #2235: DSH instructions and skills were staged beside dsh-home,
// where DSH never reads them. A refresh of such a home removes them and keeps
// the conversation.
func TestRefreshingADshHomeRemovesTheUnreadInstructionsAndSkills(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	root := filepath.Join(t.TempDir(), "data")
	home := filepath.Join(root, "workers", id, "profile")
	kept := []string{"dsh-home/sessions/project/native/session.v4.jsonl.zstd", "sessions/dsh-0123.json"}
	for _, path := range append([]string{
		"AGENTS.md", "skills/review/SKILL.md", "dsh-home/AGENTS.md", "dsh-home/skills/review/SKILL.md",
		"node_modules/old/package.json", "dsh-home/node_modules/old/package.json", "dsh-home/profiles/node_modules/old/package.json",
		"dsh-home/profiles/sdk/compatibility.json",
		"dsh-home/profiles/sdk/mj-plugins/old.mjs", "dsh-home/profiles/sdk/node_modules/old/package.json",
	}, kept...) {
		writeFixture(t, filepath.Join(home, path), []byte("earlier launch"))
	}
	runsHere := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		local := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
		return core.ProcessExecutor{}.Execute(&local)
	}}
	if err := ClearProfileConfiguration(runsHere, &core.TargetsTargetLocator{
		Kind:     core.TargetsTargetLocatorSshHostBare,
		SSH:      &core.SshTarget{Destination: "test", SSHArgs: []string{}},
		DataRoot: root,
	}, id, home, core.HarnessKindDsh); err != nil {
		t.Fatal(err)
	}
	if got := filesUnder(t, home); !slices.Equal(got, kept) {
		t.Fatalf("the refreshed home holds %q", got)
	}
}

// Collection must not run while another process is choosing or publishing a
// pin, and must not remove a pin that is linked elsewhere (link counts are
// read only on Unix).
func TestPinnedWorkerCollectionWaitsForUsersAndKeepsSharedPins(t *testing.T) {
	directory := t.TempDir()
	cacheRoot := filepath.Join(directory, "pinned")
	pin := func(name string) string {
		pinDirectory := filepath.Join(cacheRoot, name)
		makeFixtureDir(t, pinDirectory)
		writeFixture(t, filepath.Join(pinDirectory, "hel"), []byte(name))
		return filepath.Join(pinDirectory, "hel")
	}
	kept := strings.Repeat("a", 64)
	unused := strings.Repeat("b", 64)
	linked := strings.Repeat("c", 64)
	pin(kept)
	pin(unused)
	if err := os.Link(pin(linked), filepath.Join(directory, "session-hel")); err != nil {
		t.Fatal(err)
	}
	keep := map[string]struct{}{kept: {}}

	user, err := pinnedCacheUseShared(context.Background(), cacheRoot)
	if err != nil {
		t.Fatal(err)
	}
	if collected, err := collectPinnedWorkers(cacheRoot, keep); err != nil || collected != nil {
		t.Fatalf("%+v %v", collected, err)
	}
	if _, err := os.Stat(filepath.Join(cacheRoot, unused)); err != nil {
		t.Fatal(err)
	}
	user.drop()

	collected, err := collectPinnedWorkers(cacheRoot, keep)
	if err != nil || collected == nil {
		t.Fatalf("%+v %v", collected, err)
	}
	if collected.removed != 1 || collected.freedBytes != 64 {
		t.Fatalf("%+v", collected)
	}
	if !isFile(filepath.Join(cacheRoot, kept, "hel")) {
		t.Fatal("the kept pin was removed")
	}
	if _, err := os.Stat(filepath.Join(cacheRoot, unused)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%v", err)
	}
	if !isFile(filepath.Join(cacheRoot, linked, "hel")) {
		t.Fatal("the pin linked elsewhere was removed")
	}
}
