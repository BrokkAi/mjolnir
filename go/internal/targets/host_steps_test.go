package targets

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// fakeHostPodman answers like Podman from files in $FAKE_STATE, one per
// container and volume holding "managed|session", and writes each call to
// $FAKE_LOG, one argument per bracket. $FAKE_FAIL names a verb that fails.
// $FAKE_TRACE records what each container listing matched: once on Windows CI
// a listing answered nothing, and this tells a missed match from lost output.
const fakeHostPodman = `#!/bin/sh
set -eu
state=$FAKE_STATE
{ printf 'podman'; for argument in "$@"; do printf ' [%s]' "$argument"; done; printf '\n'; } >>"$FAKE_LOG"
verb=$1
case $1 in
    container | volume | image | system) verb="$1 $2"; shift ;;
esac
shift
[ "${FAKE_FAIL:-}" != "$verb" ] || { echo "fake $verb failure" >&2; exit 125; }
last=
for argument in "$@"; do last=$argument; done
labels() {
    managed= session= name=
    for argument in "$@"; do
        case $argument in
            dev.mj.managed=*) managed=${argument#dev.mj.managed=} ;;
            dev.mj.session=*) session=${argument#dev.mj.session=} ;;
        esac
    done
}
case $verb in
    'image exists') [ -z "${FAKE_NO_IMAGE:-}" ] ;;
    'volume create') labels "$@"; printf '%s' "$managed|$session" >"$state/volume-$last" ;;
    'volume inspect') [ -f "$state/volume-$last" ] && cat "$state/volume-$last" || { echo "no such volume $last" >&2; exit 125; } ;;
    'volume rm') rm -f "$state/volume-$last" ;;
    'volume ls') for file in "$state"/volume-*; do [ ! -f "$file" ] || echo "${file#"$state/volume-"}"; done ;;
    'container ls')
        for file in "$state"/container-*; do [ ! -f "$file" ] || echo "0123456789abcdef ${file#"$state/container-"}"; done
        echo "$state matched $(echo "$state"/container-*)" >>"$FAKE_TRACE" ;;
    'container inspect')
        [ -f "$state/container-$last" ] || { echo "no such container $last" >&2; exit 125; }
        case "$*" in
            *State.Running*) if [ -f "$state/stopped" ]; then echo false; else echo true; fi ;;
            *) cat "$state/container-$last" ;;
        esac ;;
    run)
        labels "$@"
        previous=
        for argument in "$@"; do
            [ "$previous" != --name ] || name=$argument
            # A name alone is passed on from the environment.
            case "$previous $argument" in
                '--env '*=*) ;;
                '--env '*) eval "printf 'env %s=%s\n' \"$argument\" \"\${$argument-unset}\" >>\"\$FAKE_LOG\"" ;;
            esac
            previous=$argument
        done
        printf '%s' "$managed|$session" >"$state/container-$name"
        echo 0123456789abcdef ;;
    stop) : >"$state/stopped" ;;
    rm) rm -f "$state/container-$last" ;;
    exec)
        case "$*" in
            *'id -u'*) printf '1000:1000' ;;
            *'container HOME'*) printf '/home/agent/' ;;
        esac ;;
    info) echo 'host: fake' ;;
    'system connection') echo '[]' ;;
    *) echo "fake podman: unknown $verb" >&2; exit 2 ;;
esac
`

// fakeWorkspaceHelper is a host workspace helper whose first argument is its
// own setting.
const fakeWorkspaceHelper = `#!/bin/sh
set -eu
{ printf 'helper'; for argument in "$@"; do printf ' [%s]' "$argument"; done; printf '\n'; } >>"$FAKE_LOG"
shift
case $1 in
    status) if [ -f "$FAKE_STATE/workspace-$2" ]; then echo present; else echo absent; fi ;;
    create) : >"$FAKE_STATE/workspace-$2" ;;
    destroy) rm -f "$FAKE_STATE/workspace-$2" ;;
esac
`

// hostStepsScenario is one host operation and the fake engine it meets.
type hostStepsScenario struct {
	name string
	// seed is the fake's state before: file name to content.
	seed map[string]string
	// environment is the fake's FAKE_* settings.
	environment map[string]string
	commands    func(t *testing.T) []core.CommandSpec
}

// The host steps a Windows controller runs must do what the sh scripts do: the
// same engine calls, output, status and refusals. Both forms are compared with
// one transcript.
func TestPodmanHostStepsDoWhatTheHostScriptsDoGolden(t *testing.T) {
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	name := mustResourceName(t, session)
	temporary := ContainerTemporaryVolumeName(name)
	// Quotes and backslashes must reach the engine as written.
	runArgs := []string{`--annotation=note=a "quoted" \value\`, "--annotation=empty="}
	template := containerTemplate("example.test/session:1", core.ImagePullPolicyMissing, runArgs,
		core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStoragePodmanVolume})
	helped := containerTemplate("example.test/session:1", core.ImagePullPolicyMissing, runArgs,
		core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStorageHostHelper, Root: "/srv/workspaces", Helper: []string{"mj-test-helper", "--pool=a b"}})
	workspace, err := core.PodmanWorkspaceLocatorNamed(&template, name)
	if err != nil {
		t.Fatal(err)
	}
	managed, err := core.PodmanWorkspaceLocatorNamed(&helped, name)
	if err != nil {
		t.Fatal(err)
	}
	locator := localPodmanLocator(name, workspace)
	helpedLocator := localPodmanLocator(name, managed)
	ours, foreign := "true|"+session, "true|someone-else"
	full := map[string]string{"container-" + name: ours, "volume-" + temporary: ours, "volume-" + workspace.Name: ours}

	launch := func(template *core.TargetsContainerTemplate, gate LaunchImageGate) func(*testing.T) []core.CommandSpec {
		return func(t *testing.T) []core.CommandSpec {
			command, err := podmanContainerRunGated(template, name, session, "test-instance", nil, nil, "/workspace", gate)
			if err != nil {
				t.Fatal(err)
			}
			return []core.CommandSpec{command}
		}
	}
	cleanup := func(locator *core.TargetsTargetLocator) func(*testing.T) []core.CommandSpec {
		return func(t *testing.T) []core.CommandSpec {
			plan, err := podmanCleanupPlan(locator, session, false)
			if err != nil {
				t.Fatal(err)
			}
			return plan.Commands
		}
	}
	absence := func(workspace core.TargetsPodmanWorkspaceLocator) func(*testing.T) []core.CommandSpec {
		return func(*testing.T) []core.CommandSpec {
			return []core.CommandSpec{podmanAbsenceCommand(nil, name, &workspace, session)}
		}
	}
	quiesce := func(t *testing.T) []core.CommandSpec {
		plan, err := QuiescePlan(locator, session)
		if err != nil {
			t.Fatal(err)
		}
		return plan.Commands
	}
	exists := func(t *testing.T) []core.CommandSpec {
		plan, err := TargetRecoveryPlan(locator, session)
		if err != nil {
			t.Fatal(err)
		}
		return []core.CommandSpec{plan.Exists}
	}

	scenarios := []hostStepsScenario{
		{name: "launch", commands: launch(&template, LaunchImageGateExclusive)},
		{name: "launch without the image", environment: map[string]string{"FAKE_NO_IMAGE": "1"}, commands: launch(&template, LaunchImageGateSharedPullOnMiss)},
		{name: "launch whose run fails", environment: map[string]string{"FAKE_FAIL": "run"}, commands: launch(&template, LaunchImageGateExclusive)},
		{name: "launch over a foreign volume", seed: map[string]string{"volume-" + workspace.Name: foreign}, commands: launch(&template, LaunchImageGateExclusive)},
		{name: "launch with a secret", commands: func(t *testing.T) []core.CommandSpec {
			secretTemplate := template
			secretTemplate.ExtraRunArgs = append(slices.Clone(runArgs), "--env", "MJ_TEST_SECRET")
			plan := core.CommandPlan{Commands: launch(&secretTemplate, LaunchImageGateExclusive)(t)}
			target := containerTarget(core.TargetsTargetTemplateLocalPodman, secretTemplate)
			if err := plan.ProvideTargetEnvironmentSecret(target, "MJ_TEST_SECRET", `s3cret "é" $x`); err != nil {
				t.Fatal(err)
			}
			return plan.Commands
		}},
		{name: "launch with a helper workspace", commands: launch(&helped, LaunchImageGateExclusive)},
		{name: "helper launch whose run fails", environment: map[string]string{"FAKE_FAIL": "run"}, commands: launch(&helped, LaunchImageGateExclusive)},
		{name: "home directory", commands: func(t *testing.T) []core.CommandSpec {
			var captured core.CommandSpec
			executor := &testExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				captured = command.Clone()
				return core.CommandOutput{}, nil
			}}
			if err := InitializeContainerHome(locator, executor); err != nil {
				t.Fatal(err)
			}
			return []core.CommandSpec{captured}
		}},
		{name: "quiesce", seed: full, commands: quiesce},
		{name: "quiesce a foreign container", seed: map[string]string{"container-" + name: foreign}, commands: quiesce},
		{name: "cleanup", seed: full, commands: cleanup(locator)},
		{name: "cleanup with a foreign volume", seed: map[string]string{"volume-" + workspace.Name: foreign}, commands: cleanup(locator)},
		{name: "cleanup of a helper workspace", seed: map[string]string{"workspace-" + managed.Resource: ""}, commands: cleanup(helpedLocator)},
		{name: "absent", commands: absence(workspace)},
		{name: "absent with a volume left", seed: map[string]string{"volume-" + workspace.Name: ours}, commands: absence(workspace)},
		{name: "absence unknown", environment: map[string]string{"FAKE_FAIL": "container ls"}, commands: absence(workspace)},
		{name: "helper workspace left", seed: map[string]string{"workspace-" + managed.Resource: ""}, commands: absence(managed)},
		{name: "exists", seed: full, commands: exists},
		{name: "does not exist", commands: exists},
		{name: "existence unknown", environment: map[string]string{"FAKE_FAIL": "container ls"}, commands: exists},
		{name: "setup smoke test", commands: func(t *testing.T) []core.CommandSpec {
			plan, err := SetupSmokePlan(containerTarget(core.TargetsTargetTemplateLocalPodman, template), session)
			if err != nil {
				t.Fatal(err)
			}
			return plan.Commands
		}},
		{name: "retained workspace", commands: func(t *testing.T) []core.CommandSpec {
			host := core.ImageHost{Kind: core.ImageHostLocalPodman}
			var commands []core.CommandSpec
			for _, path := range []string{filepath.ToSlash(t.TempDir()), filepath.ToSlash(filepath.Join(t.TempDir(), "gone"))} {
				commands = append(commands, requireDirectory(&host, []string{"sh", "-c", `test -d "$1"`, "mj-check", path}, path, "check a directory"))
			}
			return commands
		}},
	}

	checkHostStepsTranscript(t, scenarios, hostStepsTranscript{
		golden: "podman-host-steps",
		tools:  map[string]string{"podman": fakeHostPodman, "mj-test-helper": fakeWorkspaceHelper},
	})
}

// fakeHostDocker is fakeHostPodman as `docker`: Docker has no `image exists`,
// and its `stop` and `rm` have no `--ignore`.
var fakeHostDocker = strings.NewReplacer(
	"printf 'podman'", "printf 'docker'",
	"fake podman: unknown", "fake docker: unknown",
).Replace(fakeHostPodman)

// A Windows controller's own Docker must do what the host scripts do: the same
// changes to the engine, the same status and the same state left. This is the
// launch that failed with `sh: command not found` when it had no Windows form.
func TestDockerHostStepsDoWhatTheHostScriptsDoGolden(t *testing.T) {
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	name := mustResourceName(t, session)
	temporary := ContainerTemporaryVolumeName(name)
	// The cleanup of a session also removes its Git cache snapshot, from the
	// home directory both forms find.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	runArgs := []string{`--annotation=note=a "quoted" \value\`, "--annotation=empty="}
	template := containerTemplate("example.test/session:1", core.ImagePullPolicyMissing, runArgs,
		core.TargetsPodmanWorkspaceStorage{})
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name}
	ours, foreign := "true|"+session, "true|someone-else"
	full := map[string]string{"container-" + name: ours, "volume-" + temporary: ours}

	launch := func(template *core.TargetsContainerTemplate) func(*testing.T) []core.CommandSpec {
		return func(t *testing.T) []core.CommandSpec {
			command, err := dockerContainerRun(template, name, session, "test-instance", nil, "/workspace")
			if err != nil {
				t.Fatal(err)
			}
			return []core.CommandSpec{command}
		}
	}
	stop := func(t *testing.T) []core.CommandSpec {
		plan, err := StopContainerPlan(locator, session)
		if err != nil {
			t.Fatal(err)
		}
		return plan.Commands
	}
	closing := func(t *testing.T) []core.CommandSpec {
		plan, err := ClosePlan(locator, session)
		if err != nil {
			t.Fatal(err)
		}
		commands, err := plan.CommandsWithoutStaging()
		if err != nil {
			t.Fatal(err)
		}
		return commands
	}
	// The absence check and the home directory are run through the code that
	// builds them, which returns a verdict and not the command.
	captured := func(run func(core.CommandExecutor) error) func(*testing.T) []core.CommandSpec {
		return func(t *testing.T) []core.CommandSpec {
			var command core.CommandSpec
			executor := &testExecutor{execute: func(spec *core.CommandSpec) (core.CommandOutput, error) {
				command = spec.Clone()
				return core.CommandOutput{}, nil
			}}
			if err := run(executor); err != nil {
				t.Fatal(err)
			}
			return []core.CommandSpec{command}
		}
	}
	absence := captured(func(executor core.CommandExecutor) error {
		_, err := CleanupTargetIsConfirmedAbsent(locator, session, executor)
		return err
	})
	homeDirectory := captured(func(executor core.CommandExecutor) error {
		return InitializeContainerHome(locator, executor)
	})
	exists := func(t *testing.T) []core.CommandSpec {
		plan, err := TargetRecoveryPlan(locator, session)
		if err != nil {
			t.Fatal(err)
		}
		return []core.CommandSpec{plan.Exists}
	}

	scenarios := []hostStepsScenario{
		{name: "launch", commands: launch(&template)},
		{name: "launch whose run fails", environment: map[string]string{"FAKE_FAIL": "run"}, commands: launch(&template)},
		{name: "launch over a foreign volume", seed: map[string]string{"volume-" + temporary: foreign}, commands: launch(&template)},
		{name: "launch with a secret", commands: func(t *testing.T) []core.CommandSpec {
			secretTemplate := template
			secretTemplate.ExtraRunArgs = append(slices.Clone(runArgs), "--env", "MJ_TEST_SECRET")
			plan := core.CommandPlan{Commands: launch(&secretTemplate)(t)}
			target := containerTarget(core.TargetsTargetTemplateLocalDocker, secretTemplate)
			if err := plan.ProvideTargetEnvironmentSecret(target, "MJ_TEST_SECRET", `s3cret "é" $x`); err != nil {
				t.Fatal(err)
			}
			return plan.Commands
		}},
		{name: "home directory", commands: homeDirectory},
		{name: "stop", seed: full, commands: stop},
		{name: "stop a foreign container", seed: map[string]string{"container-" + name: foreign}, commands: stop},
		{name: "stop what is not there", commands: stop},
		{name: "close", seed: full, commands: closing},
		{name: "close a foreign container", seed: map[string]string{"container-" + name: foreign, "volume-" + temporary: ours}, commands: closing},
		// Not here: a foreign temporary volume, which both forms refuse and leave,
		// but with status 1 from the sh script and 2 from the shared PowerShell
		// step. The Podman transcript covers the step.
		{name: "close what is not there", commands: closing},
		{name: "absent", commands: absence},
		{name: "absent with a container left", seed: map[string]string{"container-" + name: ours}, commands: absence},
		{name: "absent with a volume left", seed: map[string]string{"volume-" + temporary: ours}, commands: absence},
		{name: "exists", seed: full, commands: exists},
		{name: "does not exist", commands: exists},
	}
	checkHostStepsTranscript(t, scenarios, hostStepsTranscript{
		golden:               "docker-host-steps",
		tools:                map[string]string{"docker": fakeHostDocker},
		compareEngineChanges: true,
	})
}

// hostStepsTranscript says how checkHostStepsTranscript compares the two forms
// of a host operation.
type hostStepsTranscript struct {
	golden string
	// tools are the fake programs the operations meet, by name.
	tools map[string]string
	// compareEngineChanges leaves out what a command printed and the engine
	// calls that only read, so that two forms that word their refusals and look
	// before they act differently are compared on what they did: their status,
	// every call that changes the engine, and what is left.
	compareEngineChanges bool
}

// checkHostStepsTranscript runs each scenario's commands in their sh form, and
// on Windows in their PowerShell form too, and compares both with one golden
// transcript.
func checkHostStepsTranscript(t *testing.T, scenarios []hostStepsScenario, transcriptOptions hostStepsTranscript) {
	// The sh form runs on every platform. A Windows controller runs the
	// PowerShell form, which must produce the same transcript.
	forms := []string{"sh"}
	if runtime.GOOS == "windows" {
		forms = append(forms, "powershell")
	}
	tools := t.TempDir()
	for name, script := range transcriptOptions.tools {
		core.InstallFakeCommand(tools, name, script)
	}
	path := tools + string(os.PathListSeparator) + os.Getenv("PATH")
	if runtime.GOOS == "windows" {
		shell, err := core.POSIXShell()
		if err != nil {
			t.Fatal(err)
		}
		path += string(os.PathListSeparator) + filepath.Dir(shell)
	}
	t.Setenv("PATH", path)
	// Keep Mjolnir from choosing a Podman connection through the fake.
	t.Setenv("CONTAINER_CONNECTION", "fake")

	for _, form := range forms {
		t.Run(form, func(t *testing.T) {
			trace := filepath.Join(tools, form+"-listings")
			// A form that never lists containers leaves nothing to read.
			writeFile(t, trace, "")
			t.Setenv("FAKE_TRACE", filepath.ToSlash(trace))
			var transcript strings.Builder
			for _, scenario := range scenarios {
				state := t.TempDir()
				log := filepath.Join(state, "log")
				for file, content := range scenario.seed {
					writeFile(t, filepath.Join(state, file), content)
				}
				writeFile(t, log, "")
				environment := map[string]string{"FAKE_STATE": filepath.ToSlash(state), "FAKE_LOG": filepath.ToSlash(log), "FAKE_FAIL": "", "FAKE_NO_IMAGE": ""}
				for key, value := range scenario.environment {
					environment[key] = value
				}
				for key, value := range environment {
					t.Setenv(key, value)
				}
				transcript.WriteString("== " + scenario.name + " ==\n")
				for _, command := range scenario.commands(t) {
					if form == "sh" {
						command = command.WithWindowsHostSteps()
					}
					output, err := core.ProcessExecutor{}.Execute(&command)
					if err != nil {
						t.Fatalf("%s: %v", scenario.name, err)
					}
					transcript.WriteString("-- " + command.Purpose + ": status " + strconv.Itoa(output.Status) + "\n")
					if !transcriptOptions.compareEngineChanges {
						transcript.WriteString(labelledLines("out", string(output.Stdout)))
						transcript.WriteString(labelledLines("err", string(output.Stderr)))
					}
				}
				calls := readFile(t, log)
				if transcriptOptions.compareEngineChanges {
					calls = engineChanges(calls)
				}
				transcript.WriteString(calls)
				entries, err := os.ReadDir(state)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if entry.Name() != "log" {
						transcript.WriteString("left " + entry.Name() + "\n")
					}
				}
			}
			t.Log("what the container listings matched:\n" + readFile(t, trace))
			core.AssertGolden(t, "testdata", transcriptOptions.golden, transcript.String())
		})
	}
}

// engineChanges is the calls in a fake engine's log that can change something:
// every call but an inspection, a listing and a health check.
func engineChanges(log string) string {
	var changes strings.Builder
	for line := range strings.Lines(log) {
		if strings.Contains(line, " [inspect]") || strings.Contains(line, " [ls]") || strings.Contains(line, " [info]") {
			continue
		}
		changes.WriteString(line)
	}
	return changes.String()
}

// labelledLines puts label before each line of text.
func labelledLines(label, text string) string {
	var labelled strings.Builder
	for line := range strings.Lines(text) {
		labelled.WriteString(label + ": " + strings.TrimRight(line, "\r\n") + "\n")
	}
	return labelled.String()
}

// A session's Git cache snapshot holds read-only objects and long paths, and
// may link outside itself. Cleanup must remove all of it and nothing else.
func TestPodmanCleanupRemovesTheWholeCacheSnapshotAndOnlyThat(t *testing.T) {
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	snapshot := filepath.Join(home, ".cache", "mjolnir", "git", "sessions", session)
	deep := filepath.Join(snapshot, strings.Repeat("a", 90), strings.Repeat("b", 90), strings.Repeat("c", 90))
	if err := os.MkdirAll(deep, 0o777); err != nil {
		t.Fatal(err)
	}
	object := filepath.Join(deep, "object")
	writeFile(t, object, "content")
	if err := os.Chmod(object, 0o444); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(home, "outside")
	if err := os.Mkdir(outside, 0o777); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(outside, "kept"), "content")
	link := filepath.Join(snapshot, "link")
	if runtime.GOOS == "windows" {
		// A junction needs no privilege, unlike a symbolic link.
		if output, err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	} else if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	template := sessionTestTemplate(core.TargetsPodmanWorkspaceStorage{})
	name := mustResourceName(t, session)
	workspace, err := core.PodmanWorkspaceLocatorNamed(&template, name)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := podmanCleanupPlan(localPodmanLocator(name, workspace), session, true)
	if err != nil {
		t.Fatal(err)
	}
	command := plan.Commands[len(plan.Commands)-1]
	command.Cwd = &home
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil || output.Status != 0 {
		t.Fatalf("%v: status %d: %s", err, output.Status, output.Stderr)
	}
	if _, err := os.Lstat(snapshot); !os.IsNotExist(err) {
		t.Fatalf("the snapshot is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "kept")); err != nil {
		t.Fatalf("cleanup removed a file outside the snapshot: %v", err)
	}
}
