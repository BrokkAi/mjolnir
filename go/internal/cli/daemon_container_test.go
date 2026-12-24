// Port of the tests in mj-cli/src/daemon/container.rs.

package cli

import (
	"context"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestDockerAndPodmanTopDistinguishDaemonsFromWorkers(t *testing.T) {
	docker := "PID STAT COMMAND\n1 S sleep infinity\n9 S /opt/mjolnir/mj daemon-run\n"
	podman := "PID STAT COMMAND\n1 S sleep infinity\n9 S mj daemon-run\n"
	for _, output := range []string{
		docker,
		podman,
		"PID STAT COMMAND\n9 S /usr/local/bin/mj daemon-run\n",
		"PID STAT COMMAND\n9 S mj daemon-wait-exit -- /opt/mjolnir/mj daemon-run\n",
		"PID STAT COMMAND\n9 S sh -c exec /opt/mjolnir/mj daemon-run >>\"$MJ_DAEMON_LOG\" 2>&1\n",
		"PID STAT COMMAND\n9 S /bin/sh -c exec /opt/mjolnir/mj daemon-wait-exit -- mj daemon-run\n",
	} {
		if !commandsHaveDaemonRun(liveCommands(output)) {
			t.Errorf("%s", output)
		}
	}
	workers := "PID STAT COMMAND\n1 S sleep infinity\n9 S /usr/local/bin/hel worker\n9 S /usr/bin/codex app-server\n9 S /bin/sh -c echo daemon-run\n9 S grep daemon-run\n"
	if commandsHaveDaemonRun(liveCommands(workers)) {
		t.Fatalf("workers read as a daemon: %s", workers)
	}
}

// Each engine has its own arguments for a process listing, and Docker refuses
// one without the PID column. A container is idle when only its placeholder and
// processes that have ended are left. What a session runs counts as work even
// when it looks like the placeholder.
func TestOnlyThePlaceholderAndEndedProcessesLeaveAContainerIdle(t *testing.T) {
	ctx := context.Background()
	const shell = "sh -c " + targets.KeepaliveScript
	for program, engine := range map[string]struct{ arguments, init, withoutInit string }{
		"podman": {"top id pid state args", "/run/podman-init -- ", "false"},
		"docker": {"top id -o pid,stat,args", "/sbin/docker-init -- ", "<nil>"},
	} {
		tools := t.TempDir()
		t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
		core.InstallFakeCommand(tools, program, `
case "$*" in
  'inspect --format={{.State.Running}} id') echo true ;;
  'inspect --format={{.HostConfig.Init}} id') printf '%s\n' "$MJ_TEST_INIT" ;;
  '`+engine.arguments+`') echo 'PID STAT COMMAND'; printf '%s\n' "$MJ_TEST_PROCESSES" ;;
  *) echo "unexpected arguments: $*" >&2; exit 64 ;;
esac
`)
		for init, idle := range map[string]string{
			engine.withoutInit: "1 Ss sleep infinity",
			"true":             "1 Ss " + engine.init + shell + "\n7 S sleep infinity",
		} {
			t.Setenv("MJ_TEST_INIT", init)
			for added, busy := range map[string]bool{
				"":                             false,
				"\n9 Z [git]\n12 Z+ [sh]":      false,
				"\n9 S mj-worker":              true,
				"\n9 S sleep infinity":         true,
				"\n9 S " + shell:               true,
				"\n9 S " + engine.init + shell: true,
				"\n?":                          true,
			} {
				t.Setenv("MJ_TEST_PROCESSES", idle+added)
				got, err := containerHoldsWork(ctx, program, "id")
				check(t, err)
				if got != busy {
					t.Errorf("%s, init %s: busy = %t, want %t with\n%s", program, init, got, busy, idle+added)
				}
			}
		}
	}
}

func TestContainerNameListingMatchesBothDockerAndPodmanFormats(t *testing.T) {
	type parsed struct {
		id    string
		found bool
	}
	parse := func(program, stdout, name string) parsed {
		t.Helper()
		id, found, err := parseContainerIDForName(program, stdout, name)
		check(t, err)
		return parsed{id: id, found: found}
	}
	podman := "id-other\tmj-daemon-2\nid-match\tmj-daemon\n"
	if got := parse("podman", podman, "mj-daemon"); got != (parsed{id: "id-match", found: true}) {
		t.Fatalf("podman = %+v", got)
	}
	docker := "id-match\t/mj-daemon\n"
	if got := parse("docker", docker, "mj-daemon"); got != (parsed{id: "id-match", found: true}) {
		t.Fatalf("docker = %+v", got)
	}
	absent := "id-other\tmj-daemon-2\n"
	if got := parse("podman", absent, "mj-daemon"); got != (parsed{}) {
		t.Fatalf("absent = %+v", got)
	}
}

// Rust: #[ignore = "requires live podman socket"].
func TestPodmanProbeDistinguishesStoppedContainerAndLivePlaceholder(t *testing.T) {
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip("requires live podman socket (Rust: #[ignore])")
	}
	ctx := context.Background()
	token, err := randomToken()
	check(t, err)
	name := "mj-test-daemon-probe-" + token
	runtime := core.DaemonRuntimePodman
	image := "docker.io/library/alpine:3"
	run, err := containerEngine(ctx, "podman",
		[]string{"run", "--detach", "--name", name, image, "sleep", "3600"})
	check(t, err)
	if !run.Status.Success() {
		exit, stderr := engineExit(&run)
		t.Fatalf("podman could not run test container (%s): %s", exit, stderr)
	}
	id := strings.TrimSpace(string(run.Stdout))

	resolvedID, resolvedFound, resolveErr := resolveContainerID(ctx, runtime, name)
	wasRunning, wasRunningErr := containerIsRunning(ctx, "podman", id)
	live := probeContainerDaemon(ctx, runtime, id)
	stopped := stopContainer(ctx, runtime, id)
	isRunning, isRunningErr := containerIsRunning(ctx, "podman", id)
	afterStop := probeContainerDaemon(ctx, runtime, id)
	cleanup, err := containerEngine(ctx, "podman", []string{"rm", "--force", id})
	check(t, err)
	if !cleanup.Status.Success() {
		exit, stderr := engineExit(&cleanup)
		t.Fatalf("podman could not remove test container (%s): %s", exit, stderr)
	}

	check(t, resolveErr)
	if !resolvedFound || resolvedID != id {
		t.Fatalf("resolved = %q, %t", resolvedID, resolvedFound)
	}
	check(t, wasRunningErr)
	if !wasRunning {
		t.Fatal("the placeholder must still be running")
	}
	if live != (containerDaemonStatus{kind: containerDaemonExited, containerRunning: true}) {
		t.Fatalf("live = %+v", live)
	}
	check(t, stopped)
	check(t, isRunningErr)
	if isRunning {
		t.Fatal("the stopped container still runs")
	}
	if afterStop != (containerDaemonStatus{kind: containerDaemonExited, containerRunning: false}) {
		t.Fatalf("after stop = %+v", afterStop)
	}
}

func testContainerSpec(mounts []string) *containerSpec {
	return &containerSpec{
		instance: "instance",
		name:     "mj-daemon-instance-abc",
		image:    "image-id",
		engine:   core.DaemonRuntimeDocker,
		volume:   "mj-instance-data",
		mounts:   mounts,
	}
}

// The container is its own machine: a private network and PID namespace,
// one data volume, and no implicit host home or path.
func TestADaemonContainerSharesNothingButItsVolume(t *testing.T) {
	spec := testContainerSpec([]string{"/srv/project"})
	// This name must also identify a container created before HTTP
	// publication.
	if name := spec.containerName(); name != "mj-daemon-instance-961f67edb6f6" {
		t.Fatalf("container name %q", name)
	}
	args := spec.runCommand()
	has := func(wanted string) bool {
		for _, arg := range args {
			if arg == wanted {
				return true
			}
		}
		return false
	}
	if !has("--publish=127.0.0.1::8787") {
		t.Fatalf("args = %q", args)
	}
	if !has("--publish=127.0.0.1::8788") {
		t.Fatalf("args = %q", args)
	}
	if !has("--volume=mj-instance-data:/var/lib/mjolnir") {
		t.Fatalf("args = %q", args)
	}
	if !has("--volume=/srv/project:/srv/project") {
		t.Fatalf("args = %q", args)
	}
	volumes := 0
	for _, arg := range args {
		if strings.Contains(arg, "--network=host") || strings.Contains(arg, "--pid=host") || strings.Contains(arg, "--userns") {
			t.Fatalf("the container shares a host namespace: %q", args)
		}
		if strings.HasPrefix(arg, "--volume=") {
			volumes++
		}
	}
	if volumes != 2 {
		t.Fatalf("only the data volume and an explicit mount may be present: %q", args)
	}
}

func TestAContainerDaemonPublishesNoHostPid(t *testing.T) {
	metadata := containerDaemonMetadata(testContainerSpec(nil),
		netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 43123), "token")
	if metadata.Pid != 0 {
		t.Fatalf("pid = %d", metadata.Pid)
	}
	if metadata.Address.Port() != 43123 {
		t.Fatalf("port = %d", metadata.Address.Port())
	}
	if _, inContainer := metadata.Placement.Container(); !inContainer {
		t.Fatalf("placement = %+v", metadata.Placement)
	}
}
