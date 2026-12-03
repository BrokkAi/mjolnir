// Port of mj-targets/src/targets/tests.rs: the SSH Podman creation script
// and launch preflight, run against a stand-in engine (Unix only, as in
// Rust).

//go:build unix

package targets

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// fakeSSHPodmanEnvironment is a `podman` that records what it is asked and
// answers the way the creation script needs: volumes it created, the
// image's presence, and the mounts of the container.
func fakeSSHPodmanEnvironment(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	mkdirAll(t, bin)
	mkdirAll(t, filepath.Join(root, "home/fake-podman"))
	core.InstallFakeCommand(bin, "podman", `#!/bin/sh
set -eu
state="$HOME/fake-podman"
printf '%s\n' "$*" >>"$state/invocations"
last=
for argument do last=$argument; done
case "${1-}" in
image)
    case "${FAKE_IMAGE:-present}" in
    present) exit 0 ;;
    absent) exit 1 ;;
    *) echo "engine unavailable" >&2; exit 125 ;;
    esac
    ;;
info)
    exit 0
    ;;
volume)
    case "${2-}" in
    inspect)
        grep -Fx "$last" "$state/volumes" >/dev/null 2>&1 || exit 1
        if [ "$last" = "${FAKE_FOREIGN_VOLUME:-}" ]; then
            echo 'true|someone-else'
        else
            printf 'true|%s\n' "$FAKE_SESSION"
        fi
        ;;
    create)
        printf '%s\n' "$last" >>"$state/volumes"
        echo "$last"
        ;;
    rm)
        { grep -Fxv "$last" "$state/volumes" || true; } >"$state/remaining"
        mv "$state/remaining" "$state/volumes"
        ;;
    esac
    ;;
container)
    case "$*" in
    *Mounts*)
        printf '[{"Type":"volume","Name":"%s","Destination":"/tmp","RW":true}]\n' "$FAKE_TMP_VOLUME"
        ;;
    *)
        [ -f "$state/container" ] || exit 1
        printf 'true|%s\n' "$FAKE_SESSION"
        ;;
    esac
    ;;
run)
    : >"$state/container"
    echo fake-container-id
    ;;
rm)
    rm -f "$state/container"
    ;;
exec)
    case "$*" in
    *'id -u'*) printf '1000:1000' ;;
    *mkdir*) if [ "${FAKE_FAIL_HOME:-0}" = 1 ]; then exit 46; fi ;;
    *HOME*) printf '/home/dev/' ;;
    esac
    ;;
esac
`)
	return root
}

// runSSHPodmanCreation runs the creation command of an SSH Podman session
// as the host's shell runs it, without the SSH hop.
func runSSHPodmanCreation(t *testing.T, environment, name string, gate LaunchImageGate, extraEnv ...environmentVariable) core.CommandOutput {
	t.Helper()
	template := containerTemplate("fake:image", core.ImagePullPolicyMissing, nil,
		core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStoragePodmanVolume})
	ssh := testSSH()
	command, err := podmanContainerRunGated(&template, name, testSession, "test-instance", nil, &ssh, "/workspace", gate)
	if err != nil {
		t.Fatal(err)
	}
	if command.Program != "ssh" {
		t.Fatalf("program %q", command.Program)
	}
	remote := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
	env := append([]environmentVariable{{"FAKE_SESSION", testSession}, {"FAKE_TMP_VOLUME", name + "-tmp"}}, extraEnv...)
	return executeWithFakeDocker(t, environment, &remote, env...)
}

func fakePodmanInvocations(environment string) []string {
	data, _ := os.ReadFile(filepath.Join(environment, "home/fake-podman/invocations"))
	return libLines(string(data))
}

// One SSH command creates the container, makes its HOME exist, and reports
// its mounts, without the engine round trips that only re-check what the
// script just did (`podman info`, and `volume inspect` after `volume
// create`).
func TestAnSshPodmanCreationInitializesHomeAndReportsMountsInOneCommand(t *testing.T) {
	environment := fakeSSHPodmanEnvironment(t)
	name := mustResourceName(t, testSession)
	output := runSSHPodmanCreation(t, environment, name, LaunchImageGateExclusive)
	if output.Status != 0 {
		t.Fatalf("%s %q", lossyText(output.Stderr), fakePodmanInvocations(environment))
	}
	invocations := fakePodmanInvocations(environment)
	position := func(prefix string) int {
		index := slices.IndexFunc(invocations, func(line string) bool { return strings.HasPrefix(line, prefix) })
		if index < 0 {
			t.Fatalf("no `%s` in %q", prefix, invocations)
		}
		return index
	}
	if slices.Contains(invocations, "info") {
		t.Fatalf("%q", invocations)
	}
	counted := func(prefix string) int {
		count := 0
		for _, line := range invocations {
			if strings.HasPrefix(line, prefix) {
				count++
			}
		}
		return count
	}
	if got := counted("volume inspect"); got != 4 {
		t.Fatalf("an identity check before and after each volume is created: %d", got)
	}
	if got := counted("volume create"); got != 2 {
		t.Fatalf("volume create %d", got)
	}
	if position("run ") >= position("exec --user 0") {
		t.Fatalf("%q", invocations)
	}
	if position("exec --user 0") >= position("container inspect --format {{json .Mounts}}") {
		t.Fatalf("%q", invocations)
	}
	if last := invocations[len(invocations)-1]; last != "container inspect --format {{json .Mounts}} "+name {
		t.Fatalf("last %q", last)
	}

	// The first line is still the container id, and the mounts answer the
	// storage questions a launch asks later without another engine call.
	if lines := libLines(lossyText(output.Stdout)); len(lines) == 0 || lines[0] != "fake-container-id" {
		t.Fatalf("%q", lines)
	}
	observed := CreationObservationOf(&output)
	if observed == nil {
		t.Fatal("the script reports the mounts")
	}
	ssh := testSSH()
	locator := &core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshPodman,
		SSH:         &ssh,
		ContainerID: name,
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{
			Kind: core.TargetsPodmanWorkspaceLocatorVolume,
			Name: name + "-workspace",
		},
	}
	executor := newPodmanPreflightExecutor()
	storage, err := InspectContainerStorageObserved(locator, nil, observed, executor)
	if err != nil {
		t.Fatal(err)
	}
	if !storage.ManagedTemporaryVolume {
		t.Fatal("the managed temporary volume is not reported")
	}
	if len(executor.seen) != 0 {
		t.Fatalf("%v", executor.seen)
	}
}

// A volume that already exists but is not this session's is never adopted,
// even though the script no longer re-reads the identity of volumes it just
// created.
func TestAnSshPodmanCreationRefusesAForeignWorkspaceVolume(t *testing.T) {
	environment := fakeSSHPodmanEnvironment(t)
	name := mustResourceName(t, testSession)
	foreign := name + "-workspace"
	state := filepath.Join(environment, "home/fake-podman")
	if err := os.WriteFile(filepath.Join(state, "volumes"), []byte(foreign+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output := runSSHPodmanCreation(t, environment, name, LaunchImageGateExclusive,
		environmentVariable{"FAKE_FOREIGN_VOLUME", foreign})
	if output.Status == 0 {
		t.Fatal("a foreign volume was adopted")
	}
	if !strings.Contains(lossyText(output.Stderr), "refusing foreign Podman volume") {
		t.Fatal(lossyText(output.Stderr))
	}
	if slices.ContainsFunc(fakePodmanInvocations(environment), func(line string) bool { return strings.HasPrefix(line, "run ") }) {
		t.Fatal("no container may start on a foreign volume")
	}
	volumes, err := os.ReadFile(filepath.Join(state, "volumes"))
	if err != nil {
		t.Fatal(err)
	}
	if string(volumes) != foreign+"\n" {
		t.Fatalf("the foreign volume survives; only the volume this script made is removed: %q", volumes)
	}
}

// Another process can create a volume of the same name between the
// script's failed `volume inspect` and its `volume create`; the engine then
// succeeds without applying the labels. The script must read the identity
// back, for the workspace volume and the temporary volume alike.
func TestAnSshPodmanCreationRefusesAVolumeCreatedBySomeoneElseDuringTheRace(t *testing.T) {
	name := mustResourceName(t, testSession)
	for _, race := range []struct{ volume, message string }{
		{name + "-workspace", "Podman volume {volume} does not carry the expected Mjolnir identity"},
		{name + "-tmp", "refusing foreign podman temporary volume {volume}"},
	} {
		environment := fakeSSHPodmanEnvironment(t)
		// The volume is absent when the script first looks, and carries
		// someone else's labels once the script's `volume create` returns.
		output := runSSHPodmanCreation(t, environment, name, LaunchImageGateExclusive,
			environmentVariable{"FAKE_FOREIGN_VOLUME", race.volume})
		if output.Status == 0 {
			t.Fatalf("%s was adopted", race.volume)
		}
		stderr := lossyText(output.Stderr)
		if !strings.Contains(stderr, strings.ReplaceAll(race.message, "{volume}", race.volume)) {
			t.Fatal(stderr)
		}
		if slices.ContainsFunc(fakePodmanInvocations(environment), func(line string) bool { return strings.HasPrefix(line, "run ") }) {
			t.Fatalf("no container may start on %s", race.volume)
		}
	}
}

// HOME initialization is part of creation: when it fails, the container and
// the volumes the script made are removed, as for a failed start.
func TestAFailedHomeInitializationRollsBackTheSshPodmanCreation(t *testing.T) {
	environment := fakeSSHPodmanEnvironment(t)
	name := mustResourceName(t, testSession)
	output := runSSHPodmanCreation(t, environment, name, LaunchImageGateExclusive,
		environmentVariable{"FAKE_FAIL_HOME", "1"})
	if output.Status != 46 {
		t.Fatalf("status %d: %s", output.Status, lossyText(output.Stderr))
	}
	if CreationObservationOf(&output) != nil {
		t.Fatal("a failed creation reported its mounts")
	}
	state := filepath.Join(environment, "home/fake-podman")
	if _, err := os.Stat(filepath.Join(state, "container")); !os.IsNotExist(err) {
		t.Fatalf("the container is removed: %v", err)
	}
	volumes, err := os.ReadFile(filepath.Join(state, "volumes"))
	if err != nil {
		t.Fatal(err)
	}
	if string(volumes) != "" {
		t.Fatalf("%q", volumes)
	}
}

// A creation that may not download its image reports an absent image
// before it creates anything, and tells that apart from the engine failing.
func TestACreationThatMayNotPullReportsAnAbsentImageBeforeCreatingAnything(t *testing.T) {
	name := mustResourceName(t, testSession)

	environment := fakeSSHPodmanEnvironment(t)
	absent := runSSHPodmanCreation(t, environment, name, LaunchImageGateSharedPullOnMiss,
		environmentVariable{"FAKE_IMAGE", "absent"})
	if !ImageIsMissing(&absent) {
		t.Fatalf("%+v", absent)
	}
	if got := fakePodmanInvocations(environment); !slices.Equal(got, []string{"image exists fake:image"}) {
		t.Fatalf("nothing may be created for an absent image: %q", got)
	}

	environment = fakeSSHPodmanEnvironment(t)
	broken := runSSHPodmanCreation(t, environment, name, LaunchImageGateSharedPullOnMiss,
		environmentVariable{"FAKE_IMAGE", "broken"})
	if broken.Status != 125 {
		t.Fatalf("status %d", broken.Status)
	}
	if ImageIsMissing(&broken) {
		t.Fatal("an engine failure reads as a missing image")
	}
	if !strings.Contains(lossyText(broken.Stderr), "engine unavailable") {
		t.Fatal(lossyText(broken.Stderr))
	}

	environment = fakeSSHPodmanEnvironment(t)
	present := runSSHPodmanCreation(t, environment, name, LaunchImageGateSharedPullOnMiss)
	if present.Status != 0 {
		t.Fatalf("status %d: %s", present.Status, lossyText(present.Stderr))
	}
	invocations := fakePodmanInvocations(environment)
	index := slices.IndexFunc(invocations, func(line string) bool { return strings.HasPrefix(line, "run ") })
	if index < 0 {
		t.Fatalf("%q", invocations)
	}
	if run := invocations[index]; !strings.Contains(run, "--pull=never") {
		t.Fatal(run)
	}
}

// localShellExecutor runs an SSH command's remote line in a local shell
// whose PATH holds the test's fake `podman`, and records the commands and
// notices.
type localShellExecutor struct {
	testExecutor
	mu      sync.Mutex
	seen    []core.CommandSpec
	notices []string
}

func newLocalShellExecutor(t *testing.T, environment string, env ...environmentVariable) *localShellExecutor {
	executor := &localShellExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		executor.seen = append(executor.seen, *command)
		executor.mu.Unlock()
		remote := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
		return executeWithFakeDocker(t, environment, &remote, env...), nil
	}
	executor.notice = func(notice string) {
		executor.mu.Lock()
		defer executor.mu.Unlock()
		executor.notices = append(executor.notices, notice)
	}
	return executor
}

// A launch on an SSH Podman host asks one SSH command whether the host is
// reachable and which cgroup limits its engine can enforce. The answers
// come through the real probe script, so a failing `podman info` stays
// distinct from a failing connection, and the engine is asked on every
// launch.
func TestTheSshPodmanLaunchPreflightAsksOneCommandAndKeepsTheEnginesFailuresApart(t *testing.T) {
	environment := t.TempDir()
	bin := filepath.Join(environment, "bin")
	mkdirAll(t, bin)
	mkdirAll(t, filepath.Join(environment, "home"))
	core.InstallFakeCommand(bin, "podman", `#!/bin/sh
[ "$*" = "info --format json" ] || exit 2
if [ -n "${FAKE_INFO_FAILS:-}" ]; then
    echo "$FAKE_INFO_FAILS" >&2
    exit 125
fi
printf '%s\n' "$FAKE_INFO"
`)
	ssh := testSSH()
	host := core.ImageHost{Kind: core.ImageHostSshPodman, SSH: &ssh}
	requested := func(CgroupLimit) bool { return true }

	// Delegation without cpu and memory: the limits are dropped and
	// reported.
	delegated := newLocalShellExecutor(t, environment,
		environmentVariable{"FAKE_INFO", `{"host":{"cgroupVersion":"v2","cgroupControllers":["pids"]}}`})
	cgroups, err := VerifySSHPodmanLaunch(&ssh, delegated)
	if err != nil {
		t.Fatal(err)
	}
	if len(delegated.seen) != 1 {
		t.Fatalf("%d commands", len(delegated.seen))
	}
	if got := delegated.seen[0].Args[:4]; !slices.Equal(got, []string{"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes"}) {
		t.Fatalf("%q", got)
	}
	dropped := UnenforceableContainerLimits(&host, &cgroups, requested, delegated)
	if !slices.Equal(dropped, []CgroupLimit{CgroupLimitCPU, CgroupLimitMemory}) {
		t.Fatalf("%v", dropped)
	}
	if len(delegated.seen) != 1 {
		t.Fatal("the report is reused")
	}
	if !strings.Contains(delegated.notices[0], "cannot enforce session cpu and memory") {
		t.Fatal(delegated.notices[0])
	}

	// The engine fails: the launch keeps its limits and says why, after one
	// command, not two.
	failing := newLocalShellExecutor(t, environment, environmentVariable{"FAKE_INFO_FAILS", "cannot connect to podman"})
	cgroups, err = VerifySSHPodmanLaunch(&ssh, failing)
	if err != nil {
		t.Fatal(err)
	}
	dropped = UnenforceableContainerLimits(&host, &cgroups, requested, failing)
	if len(dropped) != 0 {
		t.Fatalf("%v", dropped)
	}
	if len(failing.seen) != 1 {
		t.Fatalf("%d commands", len(failing.seen))
	}
	if len(failing.notices) == 0 || !strings.Contains(failing.notices[0], "Could not read cgroup capabilities") ||
		!strings.Contains(failing.notices[0], "`podman info` failed with status 125: cannot connect to podman") {
		t.Fatalf("%q", failing.notices)
	}

	// ssh itself fails: the reachability message, not an engine one.
	unreachable := newPodmanPreflightExecutor(core.CommandOutput{
		Status: 255,
		Stdout: []byte{},
		Stderr: []byte("Host key verification failed."),
	})
	_, err = VerifySSHPodmanLaunch(&ssh, unreachable)
	if err == nil || err.Error() != "SSH connectivity test failed for dev@example.test with status 255: Host key verification failed." {
		t.Fatalf("%v", err)
	}
}

// The SSH removal is one command, and each step still runs only if the one
// before it succeeded: a container that is not this session's is refused
// before any volume or cache is touched, and the failure names the step.
func TestAnSshPodmanCleanupRunsInOneCommandAndStopsAtARefusedContainer(t *testing.T) {
	name := mustResourceName(t, testSession)
	workspace := name + "-workspace"
	temporary := name + "-tmp"
	ssh := testSSH()
	locator := &core.TargetsTargetLocator{
		Kind:             core.TargetsTargetLocatorSshPodman,
		SSH:              &ssh,
		ContainerID:      name,
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{Kind: core.TargetsPodmanWorkspaceLocatorVolume, Name: workspace},
	}
	plan, err := podmanCleanupPlan(locator, testSession, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Commands) != 1 || plan.Commands[0].Program != "ssh" {
		t.Fatalf("%+v", plan.Commands)
	}
	// The remote command line, run from the host's home as SSH runs it.
	line := `cd "$HOME" && ` + plan.Commands[0].Args[len(plan.Commands[0].Args)-1]
	remote := core.NewCommandSpec("sh", []string{"-c", line})

	for _, c := range []struct {
		owner   string
		refused bool
	}{{testSession, false}, {"someone-else", true}} {
		environment := fakeSSHPodmanEnvironment(t)
		home := filepath.Join(environment, "home")
		state := filepath.Join(home, "fake-podman")
		if err := os.WriteFile(filepath.Join(state, "container"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "volumes"), []byte(workspace+"\n"+temporary+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(home, ".cache/mjolnir/git/sessions/"+testSession)
		mkdirAll(t, cache)

		output := executeWithFakeDocker(t, environment, &remote,
			environmentVariable{"FAKE_SESSION", c.owner}, environmentVariable{"FAKE_TMP_VOLUME", temporary})
		invocations := fakePodmanInvocations(environment)
		removed := func(prefix string) int {
			return slices.IndexFunc(invocations, func(line string) bool { return strings.HasPrefix(line, prefix) })
		}
		if c.refused {
			_, err := core.CheckedCommandOutput(&plan.Commands[0], output)
			if err == nil || !strings.Contains(err.Error(), "remove exact stopped Podman session container failed with status 2") ||
				!strings.Contains(err.Error(), "refusing to operate on a Podman container") {
				t.Fatalf("%v", err)
			}
			if removed("volume rm") >= 0 {
				t.Fatalf("%q", invocations)
			}
			if _, err := os.Stat(filepath.Join(state, "container")); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(cache); err != nil {
				t.Fatalf("the Git cache survives a refused removal: %v", err)
			}
			volumes, err := os.ReadFile(filepath.Join(state, "volumes"))
			if err != nil {
				t.Fatal(err)
			}
			if string(volumes) != workspace+"\n"+temporary+"\n" {
				t.Fatalf("%q", volumes)
			}
		} else {
			if _, err := core.CheckedCommandOutput(&plan.Commands[0], output); err != nil {
				t.Fatal(err)
			}
			container := removed("rm --force --ignore")
			if container < 0 {
				t.Fatalf("container not removed: %q", invocations)
			}
			var volumeRemovals []int
			for index, line := range invocations {
				if strings.HasPrefix(line, "volume rm") {
					volumeRemovals = append(volumeRemovals, index)
				}
			}
			if len(volumeRemovals) != 2 {
				t.Fatalf("%q", invocations)
			}
			for _, index := range volumeRemovals {
				if index <= container {
					t.Fatalf("a volume went before the container: %q", invocations)
				}
			}
			if !strings.HasSuffix(invocations[volumeRemovals[0]], workspace) || !strings.HasSuffix(invocations[volumeRemovals[1]], temporary) {
				t.Fatalf("%q", invocations)
			}
			if _, err := os.Stat(filepath.Join(state, "container")); !os.IsNotExist(err) {
				t.Fatalf("the container remains: %v", err)
			}
			if _, err := os.Stat(cache); !os.IsNotExist(err) {
				t.Fatalf("the cache remains: %v", err)
			}
		}
	}
}

// Hard-won: #1708: Podman returned exit 1 for a broken rootless namespace and live sessions were discarded.
func TestPodmanRuntimeFailureIsNotResourceAbsence(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(bin, "podman", `#!/bin/sh
printf '%s\n' "$*" >>"$MJ_PODMAN_TEST_LOG"
case "$1 $2" in
    'container exists'|'volume exists') exit 1 ;;
    'container inspect') printf 'true|%s\n' "$MJ_PODMAN_TEST_SESSION"; exit 0 ;;
    'info ')
        if [ "$MJ_PODMAN_TEST_HEALTH" = broken ]; then
            echo 'invalid internal status: could not find any running process' >&2
            exit 1
        fi
        exit 0 ;;
    'stop '*|'rm '*) exit 0 ;;
    *) echo 'unexpected Podman test invocation' >&2; exit 90 ;;
esac
`)
	name := mustResourceName(t, testSession)
	locator := localPodmanLocator(name, core.TargetsPodmanWorkspaceLocator{
		Kind: core.TargetsPodmanWorkspaceLocatorVolume,
		Name: name + "-workspace",
	})
	recovery, err := TargetRecoveryPlan(locator, testSession)
	if err != nil || recovery == nil {
		t.Fatalf("%v %v", recovery, err)
	}
	absence := podmanAbsenceCommand(nil, name, &locator.WorkspaceStorage, testSession)
	quiesce, err := QuiescePlan(locator, testSession)
	if err != nil || quiesce == nil {
		t.Fatalf("%v %v", quiesce, err)
	}
	cleanup, err := podmanCleanupPlan(locator, testSession, false)
	if err != nil {
		t.Fatal(err)
	}
	run := func(command *core.CommandSpec, health string) core.CommandOutput {
		t.Helper()
		cloned := command.Clone()
		if cloned.Env == nil {
			cloned.Env = map[string]string{}
		}
		cloned.Env["PATH"] = bin + ":/usr/bin:/bin"
		cloned.Env["MJ_PODMAN_TEST_LOG"] = filepath.Join(root, "calls")
		cloned.Env["MJ_PODMAN_TEST_SESSION"] = testSession
		cloned.Env["MJ_PODMAN_TEST_HEALTH"] = health
		output, err := core.ProcessExecutor{}.Execute(&cloned)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	// Every negative observation, including post-stop/remove verification,
	// must remain unknown when the independent engine read also fails.
	for _, command := range []*core.CommandSpec{
		&recovery.Exists,
		&absence,
		&quiesce.Commands[0],
		&cleanup.Commands[0],
	} {
		if status := run(command, "broken").Status; status == 0 {
			t.Fatalf("%s: status 0", command.Purpose)
		}
	}
	if status := run(&recovery.Exists, "broken").Status; status != 125 {
		t.Fatal(status)
	}
	if status := run(&absence, "broken").Status; status != 2 {
		t.Fatal(status)
	}
	if status := run(&recovery.Exists, "healthy").Status; status != 1 {
		t.Fatal(status)
	}
	if status := run(&absence, "healthy").Status; status != 0 {
		t.Fatal(status)
	}
	if status := run(&quiesce.Commands[0], "healthy").Status; status != 0 {
		t.Fatal(status)
	}
	if status := run(&cleanup.Commands[0], "healthy").Status; status != 0 {
		t.Fatal(status)
	}
	calls, err := os.ReadFile(filepath.Join(root, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "volume rm") {
			t.Fatalf("a volume was removed: %q", calls)
		}
	}
}
