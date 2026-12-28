package targets

import (
	"errors"
	"maps"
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

const fakeContainerID = "abababababababababababababababababababababababababababababababab"
const fakeBackupID = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"

// fakeHostPodman answers like Podman from files in $FAKE_STATE, one per
// container and volume holding "managed|session", and writes each call to
// $FAKE_LOG, one argument per bracket. $FAKE_FAIL names a verb that fails.
// state-<container> holds a state that an interrupted command left, and
// process-<container> stands for a process that still runs. How Podman treats
// those states, as version $FAKE_PODMAN does, was recorded from real 4.3.1,
// 4.9.3 and 5.7.0 engines; for a paused container it was read in their source.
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
container_id() {
    case $1 in
        *-upgrade-*) echo '` + fakeBackupID + `' ;;
        *) echo '` + fakeContainerID + `' ;;
    esac
}
case $last in
    '` + fakeContainerID + `'|'` + fakeBackupID + `')
        for file in "$state"/container-*; do
            name=${file#"$state/container-"}
            if [ "$(container_id "$name")" = "$last" ]; then last=$name; break; fi
        done ;;
esac
labels() {
    managed= session= name=
    for argument in "$@"; do
        case $argument in
            dev.mj.managed=*) managed=${argument#dev.mj.managed=} ;;
            dev.mj.session=*) session=${argument#dev.mj.session=} ;;
        esac
    done
}
# state_of is the state of the container that a state file holds, or else what
# this fake did to it.
state_of() {
    if [ -f "$state/state-$1" ]; then cat "$state/state-$1"
    elif [ -f "$state/stopped" ]; then echo exited
    else echo running; fi
}
# listed is a state as the engine's listing words it.
listed() {
    case "${FAKE_PODMAN:-5.7.0} $1" in
        '4.3.1 exited') echo 'Exited (137) 1 second ago' ;;
        '4.3.1 running') echo 'Up 2 seconds' ;;
        '4.3.1 stopping') echo Stopping ;;
        '4.3.1 removing') echo Removing ;;
        '4.3.1 paused') echo Paused ;;
        *) echo "$1" ;;
    esac
}
refuse() { echo "Error: $1" >&2; exit "${2:-125}"; }
case $verb in
    'image exists') [ -z "${FAKE_NO_IMAGE:-}" ] ;;
    'image inspect') echo 'image not known' >&2; exit 125 ;;
    'volume create') labels "$@"; printf '%s' "$managed|$session" >"$state/volume-$last" ;;
    'volume inspect')
        [ -f "$state/volume-$last" ] || { echo "no such volume $last" >&2; exit 125; }
        owner=$(cat "$state/volume-$last")
        case "$*" in
            *--format*) printf '%s' "$owner" ;;
            *) printf '[{"Name":"%s","Labels":{"dev.mj.managed":"%s","dev.mj.session":"%s"}}]\n' "$last" "${owner%%|*}" "${owner#*|}" ;;
        esac ;;
    'volume rm') rm -f "$state/volume-$last" ;;
    'volume ls') for file in "$state"/volume-*; do [ ! -f "$file" ] || echo "${file#"$state/volume-"}"; done ;;
    'container ls')
        separator=
        if [ "$*" = "--all --no-trunc --format json" ]; then printf '['; fi
        only=
        for argument in "$@"; do
            case $argument in
                label=dev.mj.managed=*) only="${argument##*=}|" ;;
                label=dev.mj.session=*) only="$only${argument##*=}" ;;
            esac
        done
        for file in "$state"/container-*; do
            [ -f "$file" ] || continue
            [ -z "$only" ] || [ "$(cat "$file")" = "$only" ] || continue
            name=${file#"$state/container-"}
            now=$(state_of "$name")
            case "$*" in
                '--all --no-trunc --format json')
                    owner=$(cat "$file")
                    printf '%s{"ID":"%s","Names":["%s"],"Labels":{"dev.mj.managed":"%s","dev.mj.session":"%s"},"State":"%s"}' \
                        "$separator" "$(container_id "$name")" "$name" "${owner%%|*}" "${owner#*|}" "$now"
                    separator=, ;;
                *'|{{.State}}'*) echo "$(container_id "$name") $name|$(listed "$now")" ;;
                '--all --no-trunc --format {{.ID}} {{.Names}}') echo "$(container_id "$name") $name" ;;
                *) refuse "unexpected listing $*" ;;
            esac
        done
        if [ "$*" = "--all --no-trunc --format json" ]; then echo ']'; fi
        echo "$state matched $(echo "$state"/container-*)" >>"$FAKE_TRACE" ;;
    'container inspect')
        [ -f "$state/container-$last" ] || { echo "no such container $last" >&2; exit 125; }
        now=$(state_of "$last")
        [ "$now" != removing ] || refuse 'layer not known'
        running=false
        case $now in running | restarting) running=true ;; esac
        case "$*" in
            *State.Running*) echo "$running" ;;
            *--format*) cat "$state/container-$last" ;;
            *)
                owner=$(cat "$state/container-$last")
                printf '[{"Id":"%s","Name":"%s","Image":"sha256:image","HostConfig":{},"Mounts":[],"Config":{"Image":"image","Labels":{"dev.mj.managed":"%s","dev.mj.session":"%s","dev.mj.container-upgrade":"upgrade-test"}},"State":{"Running":%s,"Status":"%s"}}]\n' \
                    "$(container_id "$last")" "$last" "${owner%%|*}" "${owner#*|}" "$running" "$now" ;;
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
        container_id "$name" ;;
    stop)
        case $(state_of "$last") in
            removing | paused) refuse "container $last is running or paused, refusing to clean up" ;;
            restarting) exit 0 ;; # started again by its restart policy
        esac
        rm -f "$state/state-$last" "$state/process-$last"
        : >"$state/stopped" ;;
    unpause) rm -f "$state/state-$last" ;;
    start)
        case $(state_of "$last") in
            stopping | removing) refuse "container $last must be in Created or Stopped state to be started" ;;
        esac
        rm -f "$state/stopped" ;;
    rm)
        case "${FAKE_PODMAN:-5.7.0} $(state_of "$last") $*" in
            '4.3.1 stopping '*) ;; # forgets the container, not its process
            *' stopping '*--force* | *' exited '* | *' removing '*--force* | *' running '*--force*) rm -f "$state/process-$last" ;;
            *) refuse "cannot remove container $last as it is $(state_of "$last")" 2 ;;
        esac
        rm -f "$state/container-$last" "$state/state-$last" ;;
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
	podman43 := map[string]string{"FAKE_PODMAN": "4.3.1"}
	// left is the container as an interrupted command left it. Its process
	// is still there while it is stopping or paused.
	left := func(state string) map[string]string {
		seed := maps.Clone(full)
		seed["state-"+name] = state
		if state != "removing" {
			seed["process-"+name] = ""
		}
		return seed
	}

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
	finish := func(t *testing.T) []core.CommandSpec {
		var captured core.CommandSpec
		executor := &testExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			captured = command.Clone()
			return core.CommandOutput{}, nil
		}}
		if err := finishContainerRemoval(&core.ImageHost{Kind: core.ImageHostLocalPodman}, name, session, executor); err != nil {
			t.Fatal(err)
		}
		return []core.CommandSpec{captured}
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
		{name: "quiesce after an interrupted stop", seed: left("stopping"), environment: podman43, commands: quiesce},
		{name: "quiesce when an interrupted stop cannot finish", seed: left("stopping"), environment: map[string]string{"FAKE_FAIL": "stop"}, commands: quiesce},
		{name: "quiesce a paused container", seed: left("paused"), environment: podman43, commands: quiesce},
		{name: "quiesce when a paused container stays paused", seed: left("paused"), environment: map[string]string{"FAKE_FAIL": "unpause"}, commands: quiesce},
		{name: "quiesce after an interrupted removal", seed: left("removing"), environment: podman43, commands: quiesce},
		{name: "cleanup", seed: full, commands: cleanup(locator)},
		{name: "cleanup after an interrupted stop", seed: left("stopping"), environment: podman43, commands: cleanup(locator)},
		{name: "cleanup when an interrupted stop cannot finish", seed: left("stopping"), environment: map[string]string{"FAKE_PODMAN": "4.3.1", "FAKE_FAIL": "stop"}, commands: func(t *testing.T) []core.CommandSpec {
			// A refused container ends the cleanup.
			return cleanup(locator)(t)[:1]
		}},
		{name: "cleanup after an interrupted removal", seed: left("removing"), commands: cleanup(locator)},
		{name: "finish an interrupted removal", seed: left("removing"), environment: podman43, commands: finish},
		{name: "finish no removal of a stopping container", seed: left("stopping"), commands: finish},
		{name: "cleanup with a foreign volume", seed: map[string]string{"volume-" + workspace.Name: foreign}, commands: cleanup(locator)},
		{name: "cleanup of a helper workspace", seed: map[string]string{"workspace-" + managed.Resource: ""}, commands: cleanup(helpedLocator)},
		{name: "absent", commands: absence(workspace)},
		{name: "absent with a volume left", seed: map[string]string{"volume-" + workspace.Name: ours}, commands: absence(workspace)},
		{name: "absence unknown", environment: map[string]string{"FAKE_FAIL": "container ls"}, commands: absence(workspace)},
		{name: "helper workspace left", seed: map[string]string{"workspace-" + managed.Resource: ""}, commands: absence(managed)},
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

// An interrupted `podman stop` or `podman rm` leaves a state Podman never
// leaves by itself. Recovery finishes the stop, which keeps the container's
// files, and leaves a removal for the user to decide.
func TestRecoveryAfterAnInterruptedPodmanStopOrRemoval(t *testing.T) {
	name := mustResourceName(t, testSession)
	locator := localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{})
	plan, err := TargetRecoveryPlan(locator, testSession)
	if err != nil {
		t.Fatal(err)
	}
	parked, err := ParkedContainerOf(locator, testSession)
	if err != nil {
		t.Fatal(err)
	}
	installHostTools(t, map[string]string{"podman": fakeHostPodman})
	for _, version := range []string{"4.3.1", "4.9.3", "5.7.0"} {
		// engine is the container of session as a command that failed left it.
		engine := func(t *testing.T, state, session, fail string) (root string, changes func() string) {
			root = t.TempDir()
			writeFile(t, filepath.Join(root, "container-"+name), "true|"+session)
			writeFile(t, filepath.Join(root, "state-"+name), state)
			writeFile(t, filepath.Join(root, "log"), "")
			for key, value := range map[string]string{
				"FAKE_STATE": filepath.ToSlash(root), "FAKE_LOG": filepath.ToSlash(filepath.Join(root, "log")),
				"FAKE_TRACE": filepath.ToSlash(filepath.Join(root, "trace")), "FAKE_FAIL": fail, "FAKE_PODMAN": version,
			} {
				t.Setenv(key, value)
			}
			return root, func() string {
				if _, err := os.Stat(filepath.Join(root, "container-"+name)); err != nil {
					t.Errorf("the container is gone: %v", err)
				}
				var verbs []string
				for line := range strings.Lines(engineChanges(readFile(t, filepath.Join(root, "log")))) {
					if !strings.Contains(line, "[exec]") {
						verbs = append(verbs, strings.TrimSpace(line))
					}
				}
				return strings.Join(verbs, "; ")
			}
		}
		t.Run(version+" stopping", func(t *testing.T) {
			root, changes := engine(t, "stopping", testSession, "")
			state, err := parked.State(core.ProcessExecutor{})
			if err != nil || state != ContainerStateStopped || changes() != "" {
				t.Fatalf("state = %v, %v after %q", state, err, changes())
			}
			if log := readFile(t, filepath.Join(root, "log")); strings.Contains(log, "[container] [inspect]") {
				t.Fatalf("initial state inspected the container: %s", log)
			}
			if err := parked.Start(core.ProcessExecutor{}); err != nil {
				t.Fatal(err)
			}
			if want := "podman [stop] [--time] [0] [" + fakeContainerID + "]; podman [start] [" + fakeContainerID + "]"; changes() != want {
				t.Fatalf("recovery ran %q, want %q", changes(), want)
			}
		})
		t.Run(version+" stop that cannot finish", func(t *testing.T) {
			_, changes := engine(t, "stopping", testSession, "stop")
			if _, err := EnsureRecoveryTargetRunning(core.ProcessExecutor{}, plan); err == nil || !strings.Contains(err.Error(), "stopping") {
				t.Fatalf("recovery: %v", err)
			}
			if strings.Contains(changes(), "[start]") {
				t.Fatalf("recovery started a container that is stopping: %q", changes())
			}
		})
		t.Run(version+" stopping container of another session", func(t *testing.T) {
			_, changes := engine(t, "stopping", "another-session", "")
			if _, err := EnsureRecoveryTargetRunning(core.ProcessExecutor{}, plan); err == nil || changes() != "" {
				t.Fatalf("recovery: %v after %q", err, changes())
			}
		})
		t.Run(version+" removing container of another session", func(t *testing.T) {
			_, changes := engine(t, "removing", "another-session", "")
			if state, err := parked.State(core.ProcessExecutor{}); !errors.Is(err, ErrContainerOwnerMismatch) || changes() != "" {
				t.Fatalf("state = %v, %v after %q", state, err, changes())
			}
		})
		t.Run(version+" removing", func(t *testing.T) {
			_, changes := engine(t, "removing", testSession, "")
			if state, err := parked.State(core.ProcessExecutor{}); err != nil || state != ContainerStateRemovalInterrupted {
				t.Fatalf("state = %v, %v", state, err)
			}
			if _, err := EnsureRecoveryTargetRunning(core.ProcessExecutor{}, plan); !errors.Is(err, ErrContainerRemovalInterrupted) || changes() != "" {
				t.Fatalf("recovery: %v after %q", err, changes())
			}
		})
	}
}

// A container upgrade must go on after the removal of its retired source was
// interrupted, and a Resume must free the name of a container whose removal
// was. Neither may remove a container whose stop is unfinished as if nothing
// ran in it.
func TestUpgradeAndResumeFinishAnInterruptedPodmanRemoval(t *testing.T) {
	installHostTools(t, map[string]string{"podman": fakeHostPodman})
	upgrade := ContainerUpgradeTestPlan(testSession)
	upgrade.ImagePinReserved = true
	upgrade.SourceID = fakeBackupID
	// replaced is an upgrade whose backup name another container took.
	replaced := upgrade
	replaced.SourceID = fakeContainerID
	workspace := upgrade.Locator.WorkspaceStorage.Name
	template := containerTemplate("example.test/session:1", core.ImagePullPolicyMissing, nil,
		core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStoragePodmanVolume})
	resume := func(requireExistingWorkspace bool) error {
		_, err := RecoverRemovedContainer(&upgrade.Locator, &template, testSession, "test-instance", nil, "/workspace", requireExistingWorkspace, core.ProcessExecutor{})
		return err
	}
	for _, test := range []struct {
		name, container, state string
		run                    func() error
		refused                string
	}{
		{"finish the upgrade", upgrade.BackupName, "removing", func() error { return upgrade.Finish(testSession, core.ProcessExecutor{}) }, ""},
		{"destroy after the upgrade", upgrade.BackupName, "removing", func() error { return upgrade.RetireForDestroy(testSession, core.ProcessExecutor{}) }, ""},
		{"resume", upgrade.Name, "removing", func() error { return resume(true) }, ""},
		{"finish beside a source that is stopping", upgrade.BackupName, "stopping", func() error { return upgrade.Finish(testSession, core.ProcessExecutor{}) }, "running source"},
		{"destroy beside a source that is stopping", upgrade.BackupName, "stopping", func() error { return upgrade.RetireForDestroy(testSession, core.ProcessExecutor{}) }, "running backup"},
		{"finish beside another container with the backup name", upgrade.BackupName, "removing", func() error { return replaced.Finish(testSession, core.ProcessExecutor{}) }, "layer not known"},
		{"destroy beside another container with the backup name", upgrade.BackupName, "removing", func() error { return replaced.RetireForDestroy(testSession, core.ProcessExecutor{}) }, "layer not known"},
		{"resume over a container that is stopping", upgrade.Name, "stopping", func() error { return resume(true) }, "already exists"},
		// The startup repair of a shipped recreation has no request by the user.
		{"repair without the user", upgrade.Name, "removing", func() error { return resume(false) }, "layer not known"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			ours := "true|" + testSession
			for file, content := range map[string]string{
				"container-" + upgrade.Name: ours, "container-" + test.container: ours, "state-" + test.container: test.state,
				"process-" + test.container: "", "volume-" + workspace: ours, "volume-" + upgrade.Name + "-tmp": ours, "log": "",
			} {
				writeFile(t, filepath.Join(root, file), content)
			}
			for key, value := range map[string]string{
				"FAKE_STATE": filepath.ToSlash(root), "FAKE_LOG": filepath.ToSlash(filepath.Join(root, "log")),
				"FAKE_TRACE": filepath.ToSlash(filepath.Join(root, "trace")), "FAKE_FAIL": "", "FAKE_NO_IMAGE": "", "FAKE_PODMAN": "4.3.1",
			} {
				t.Setenv(key, value)
			}
			err := test.run()
			_, left := os.Stat(filepath.Join(root, "state-"+test.container))
			if test.refused != "" {
				if err == nil || !strings.Contains(err.Error(), test.refused) || left != nil || strings.Contains(readFile(t, filepath.Join(root, "log")), "podman [rm]") {
					t.Fatalf("error = %v, container left: %v\n%s", err, left, readFile(t, filepath.Join(root, "log")))
				}
				return
			}
			if err != nil || !os.IsNotExist(left) {
				t.Fatalf("error = %v, container left: %v\n%s", err, left, readFile(t, filepath.Join(root, "log")))
			}
			if _, err := os.Stat(filepath.Join(root, "volume-"+workspace)); err != nil {
				t.Fatalf("the workspace volume: %v", err)
			}
		})
	}
}

// fakeHostDocker is fakeHostPodman as `docker`: Docker has no `image exists`,
// and its `stop` and `rm` have no `--ignore`.
var fakeHostDocker = strings.NewReplacer(
	"printf 'podman'", "printf 'docker'",
	"fake podman: unknown", "fake docker: unknown",
).Replace(fakeHostPodman)

func TestDockerRecoveryState(t *testing.T) {
	installHostTools(t, map[string]string{"docker": fakeHostDocker})
	name := mustResourceName(t, testSession)
	parked, err := ParkedContainerOf(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name}, testSession)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Setenv("FAKE_STATE", filepath.ToSlash(root))
	t.Setenv("FAKE_LOG", filepath.ToSlash(filepath.Join(root, "log")))
	t.Setenv("FAKE_TRACE", filepath.ToSlash(filepath.Join(root, "trace")))
	if state, err := parked.State(core.ProcessExecutor{}); err != nil || state != ContainerStateMissing {
		t.Fatalf("absent: %v, %v", state, err)
	}
	writeFile(t, filepath.Join(root, "container-"+name), "true|"+testSession)
	if state, err := parked.State(core.ProcessExecutor{}); err != nil || state != ContainerStateRunning {
		t.Fatalf("present: %v, %v", state, err)
	}
	for _, verb := range []string{"container ls", "container inspect"} {
		t.Setenv("FAKE_FAIL", verb)
		if state, err := parked.State(core.ProcessExecutor{}); err == nil {
			t.Fatalf("refused %s reported state %v", verb, state)
		}
	}
}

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
	refusedInspection := map[string]string{"FAKE_FAIL": "container inspect"}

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
		{name: "stop a container that keeps restarting", seed: map[string]string{"container-" + name: ours, "state-" + name: "restarting"}, commands: stop},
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
		// A refused inspection does not prove absence: an authorization plugin
		// can refuse it while it allows a listing (#3312).
		{name: "absent with a container left when inspection is refused", seed: map[string]string{"container-" + name: ours}, environment: refusedInspection, commands: absence},
		{name: "absence unknown", environment: map[string]string{"FAKE_FAIL": "container ls"}, commands: absence},
		{name: "absence unknown when volumes cannot be listed", environment: map[string]string{"FAKE_FAIL": "volume ls"}, commands: absence},
	}
	checkHostStepsTranscript(t, scenarios, hostStepsTranscript{
		golden:               "docker-host-steps",
		tools:                map[string]string{"docker": fakeHostDocker},
		compareEngineChanges: true,
	})
}

// The Docker stop and close scripts inspect the container to read its owner.
// When the engine refuses that inspection but answers a listing, the
// container is still there and nothing may be reported stopped or removed
// (#3312). The Windows forms never inspect, so only the scripts run here.
func TestDockerScriptsDoNotReadARefusedInspectionAsAbsence(t *testing.T) {
	const session = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	name := mustResourceName(t, session)
	t.Setenv("HOME", t.TempDir())
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: name}
	full := map[string]string{"container-" + name: "true|" + session, "volume-" + ContainerTemporaryVolumeName(name): "true|" + session}
	refused := map[string]string{"FAKE_FAIL": "container inspect"}
	scripts := func(plan func() ([]core.CommandSpec, error)) func(*testing.T) []core.CommandSpec {
		return func(t *testing.T) []core.CommandSpec {
			commands, err := plan()
			if err != nil {
				t.Fatal(err)
			}
			for index := range commands {
				commands[index] = commands[index].WithWindowsHostSteps()
			}
			return commands
		}
	}
	stop := scripts(func() ([]core.CommandSpec, error) {
		plan, err := StopContainerPlan(locator, session)
		if err != nil {
			return nil, err
		}
		return plan.Commands, nil
	})
	closing := scripts(func() ([]core.CommandSpec, error) {
		plan, err := ClosePlan(locator, session)
		if err != nil {
			return nil, err
		}
		return plan.CommandsWithoutStaging()
	})
	checkHostStepsTranscript(t, []hostStepsScenario{
		{name: "stop", seed: full, environment: refused, commands: stop},
		{name: "close", seed: full, environment: refused, commands: closing},
	}, hostStepsTranscript{
		golden: "docker-refused-inspection",
		tools:  map[string]string{"docker": fakeHostDocker},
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

// installHostTools puts fake host programs, by name, first in PATH and returns
// their directory.
func installHostTools(t *testing.T, programs map[string]string) string {
	t.Helper()
	tools := t.TempDir()
	for name, script := range programs {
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
	return tools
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
	tools := installHostTools(t, transcriptOptions.tools)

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
				environment := map[string]string{"FAKE_STATE": filepath.ToSlash(state), "FAKE_LOG": filepath.ToSlash(log), "FAKE_FAIL": "", "FAKE_NO_IMAGE": "", "FAKE_PODMAN": ""}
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

func TestDestroyLeavesNitroUpgradeToVMDeletion(t *testing.T) {
	plan := ContainerUpgradeTestPlan(testSession)
	plan.ImagePinReserved = true
	plan.Locator.Kind = core.TargetsTargetLocatorSshNitro
	plan.Locator.SSH = &core.SshTarget{Destination: "nitro.example.test"}
	executor := &testExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		t.Fatalf("unexpected Nitro command: %s", cmd.Program)
		return core.CommandOutput{}, nil
	}}
	if err := plan.RetireForDestroy(testSession, executor); err != nil {
		t.Fatal(err)
	}
}
