// Port of the tests in mj-cli/src/daemon/container.rs.

package cli

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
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
  'ps --all --no-trunc --filter id=id --format {{.State}}'*) echo running ;;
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
	wasRunning, wasRunningErr := containerPhaseOf(ctx, "podman", id)
	live := probeContainerDaemon(ctx, runtime, id)
	stopped := stopContainer(ctx, runtime, id)
	isRunning, isRunningErr := containerPhaseOf(ctx, "podman", id)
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
	if wasRunning != containerRunning {
		t.Fatal("the placeholder must still be running")
	}
	if live != (containerDaemonStatus{kind: containerDaemonExited, containerRunning: true}) {
		t.Fatalf("live = %+v", live)
	}
	check(t, stopped)
	check(t, isRunningErr)
	if isRunning != containerEnded {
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
	args := spec.runCommand("mj-instance-network")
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

// On a network that other containers share, they can connect to the daemon's
// ports (#2615). Docker's default network is one, and so is every bridge network
// of Podman. A network that something else made under the same name can be one
// too. If Docker creates none, the daemon still starts, and the user hears of the
// shared network only once the container is on it.
func TestANewDaemonContainerJoinsANetworkOfItsOwnOnDocker(t *testing.T) {
	const network = "mj-instance-network"
	const inspect = `network inspect --format={{index .Labels "` + containerInstanceLabel + `"}} ` + network
	const settings = `network inspect --format={{.EnableIPv6}} {{index .Options "com.docker.network.driver.mtu"}} bridge`
	const create = "network create --label=" + containerInstanceLabel + "=instance "
	for name, engine := range map[string]struct {
		runtime       core.DaemonRuntime
		label         string // of the network with that name; "" when there is none
		refuses       string
		settings      string // of Docker's default network; "" when it has none
		calls         []string
		fails, notice bool
	}{
		"Docker, first container": {
			runtime: core.DaemonRuntimeDocker, settings: "false 1500",
			calls: []string{
				inspect, settings, create + "--opt=com.docker.network.driver.mtu=1500 " + network, "run --network=" + network,
			},
		},
		"Docker with its own MTU and IPv6": {
			runtime: core.DaemonRuntimeDocker, settings: "true 1400",
			calls: []string{
				inspect, settings, create + "--ipv6 --opt=com.docker.network.driver.mtu=1400 " + network, "run --network=" + network,
			},
		},
		"Docker without an MTU option": {
			runtime: core.DaemonRuntimeDocker, settings: "false",
			calls: []string{inspect, settings, create + network, "run --network=" + network},
		},
		"Docker with an unset MTU": {
			runtime: core.DaemonRuntimeDocker, settings: "false <no value>",
			calls: []string{inspect, settings, create + network, "run --network=" + network},
		},
		"Docker, later container": {
			runtime: core.DaemonRuntimeDocker, label: "instance", calls: []string{inspect, "run --network=" + network},
		},
		"Docker, address pool in use": {
			runtime: core.DaemonRuntimeDocker, refuses: "network", notice: true,
			calls: []string{inspect, settings, create + network, "run"},
		},
		"Docker, unlabelled network has the name": {
			runtime: core.DaemonRuntimeDocker, label: " ", refuses: "network", notice: true,
			calls: []string{inspect, settings, create + network, "run"},
		},
		"Docker, another owner's network has the name": {
			runtime: core.DaemonRuntimeDocker, label: "other", refuses: "network", notice: true,
			calls: []string{inspect, settings, create + network, "run"},
		},
		"Docker refuses everything": {
			runtime: core.DaemonRuntimeDocker, refuses: "network run", fails: true,
			calls: []string{inspect, settings, create + network, "run"},
		},
		"Podman": {runtime: core.DaemonRuntimePodman, calls: []string{"run"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("MJ_TEST_ENGINE_ROOT", root)
			t.Setenv("MJ_TEST_LABEL", engine.label)
			t.Setenv("MJ_TEST_REFUSES", engine.refuses)
			t.Setenv("MJ_TEST_SETTINGS", engine.settings)
			spec := testContainerSpec(nil)
			spec.engine = engine.runtime
			core.InstallFakeCommand(root, spec.program(), `
cd "$MJ_TEST_ENGINE_ROOT" || exit 64
case "$1 $2" in
  'run '*)
    joins=
    for argument in "$@"; do
      case "$argument" in --network*) joins=" $argument" ;; esac
    done
    echo "run$joins" >> calls
    case "$MJ_TEST_REFUSES" in *run*) echo 'simulated refusal' >&2; exit 125 ;; esac ;;
  'network inspect')
    echo "$*" >> calls
    case "$*" in
      *' bridge') [ -n "$MJ_TEST_SETTINGS" ] && echo "$MJ_TEST_SETTINGS" ;;
      *) [ -n "$MJ_TEST_LABEL" ] && echo "$MJ_TEST_LABEL" ;;
    esac ;;
  'network create')
    echo "$*" >> calls
    case "$MJ_TEST_REFUSES" in
      *network*) echo 'simulated refusal' >&2; exit 1 ;;
    esac ;;
  'ps '*) ;;
  'rm '*) exit 1 ;;
  *) echo "unexpected: $*" >&2; exit 64 ;;
esac
`)
			noticeTestLock.Lock()
			defer noticeTestLock.Unlock()
			captureNoticeStderr()
			err := createContainer(context.Background(), spec.program(), spec)
			notices := strings.Join(takeNoticeStderr(), "\n")
			if (err != nil) != engine.fails {
				t.Fatalf("error = %v, want a failure: %t", err, engine.fails)
			}
			if strings.Contains(notices, "uses Docker's default network") != engine.notice {
				t.Fatalf("notices = %q, want the default network named: %t", notices, engine.notice)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			check(t, err)
			if got, want := strings.TrimSpace(string(calls)), strings.Join(engine.calls, "\n"); got != want {
				t.Fatalf("calls = %q, want %q", got, want)
			}
		})
	}
}

// Podman cannot start a container whose run, start, stop or rm was cut off, and
// a cut-off run can also take the name without listing a container. Each is
// replaced. A container that can hold workers is not, and an ordinary failure
// to create one is reported as it is.
func TestOnlyAContainerThatTheEngineCannotBringUpIsReplaced(t *testing.T) {
	const start, stop, remove, create = "start id", "stop id", "rm --force id", "run --detach"
	const freeName = "rm NAME" // never forced: the name can be another container's by then
	const refusal = "simulated refusal"
	for name, engine := range map[string]struct {
		status string // "" lists no container
		// refuses is "once" when the engine refuses start and run until rm,
		// and "always" when nothing helps.
		refuses string
		stopped string // the status that a refused stop leaves; "" means the stop works
		leaves  string // the status a refused run leaves behind
		calls   []string
		failure string
	}{
		"running":              {status: "running"},
		"running, Podman 4.0":  {status: "Up 2 hours ago"},
		"stopped":              {status: "exited", calls: []string{start}},
		"stopped, Podman 4.0":  {status: "Exited (0) 2 hours ago", calls: []string{start}},
		"created, start works": {status: "created", calls: []string{start}},
		"conmon still runs":    {status: "created", refuses: "once", calls: []string{start, remove, create}},
		"start cut off":        {status: "exited", refuses: "once", calls: []string{start, remove, create}},
		// rm before the stop is finished would lose live processes on Podman 4.0 to 4.3.
		"stop cut off": {status: "stopping", refuses: "once", calls: []string{stop, remove, create}},
		"stop ends by itself": {
			status: "stopping", refuses: "once", stopped: "exited", calls: []string{stop, remove, create},
		},
		"stop cannot be finished": {
			status: "stopping", refuses: "once", stopped: "stopping", calls: []string{stop}, failure: refusal,
		},
		"rm cut off":             {status: "removing", refuses: "once", calls: []string{remove, create}},
		"docker rm failed":       {status: "dead", refuses: "once", calls: []string{remove, create}},
		"absent":                 {calls: []string{create}},
		"absent, but name taken": {refuses: "once", calls: []string{create, freeName, create}},
		"run fails, and there is no name to free": {
			refuses: "always", calls: []string{create, freeName}, failure: refusal,
		},
		"run fails and leaves a container": {
			refuses: "always", leaves: "created", calls: []string{create}, failure: refusal,
		},
		"paused":              {status: "paused", refuses: "once", failure: "run `podman unpause mj-daemon-"},
		"paused, long status": {status: "Up 2 hours ago (Paused)", refuses: "once", failure: "run `podman unpause mj-daemon-"},
		"unknown to this mj":  {status: "frozen", refuses: "once", failure: "frozen"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("MJ_TEST_ENGINE_ROOT", root)
			t.Setenv("MJ_TEST_LEAVES", engine.leaves)
			t.Setenv("MJ_TEST_STOPPED", engine.stopped)
			t.Setenv("MJ_TEST_REFUSAL", refusal)
			spec := testContainerSpec(nil)
			t.Setenv("MJ_TEST_NAME", spec.name)
			for file, content := range map[string]string{"status": engine.status, "refuses": engine.refuses} {
				check(t, os.WriteFile(filepath.Join(root, file), []byte(content), 0o600))
			}
			core.InstallFakeCommand(root, "podman", `
cd "$MJ_TEST_ENGINE_ROOT" || exit 64
status=$(cat status)
case "$1" in
  ps)
    [ -n "$status" ] || exit 0
    case "$*" in
      *'{{.State}}'*) printf '%s\t%s\n' "$status" "$MJ_TEST_NAME" ;;
      *) printf 'id\t%s\n' "$MJ_TEST_NAME" ;;
    esac ;;
  start|run)
    echo "$1 $2" >> calls
    if [ -s refuses ]; then
      [ "$1" = start ] || printf '%s' "$MJ_TEST_LEAVES" > status
      echo "$MJ_TEST_REFUSAL" >&2
      exit 125
    fi ;;
  stop)
    echo "$1 $2" >> calls
    printf '%s' "${MJ_TEST_STOPPED:-exited}" > status
    if [ -n "$MJ_TEST_STOPPED" ]; then echo "$MJ_TEST_REFUSAL" >&2; exit 125; fi ;;
  rm)
    echo "$*" >> calls
    [ "$(cat refuses)" != always ] || exit 1
    : > refuses
    : > status ;;
  *) exit 64 ;;
esac
`)
			err := ensureContainerRunning(context.Background(), "podman", spec)
			if engine.failure == "" {
				check(t, err)
			} else if err == nil || !strings.Contains(err.Error(), engine.failure) {
				t.Fatalf("error = %v, want %q", err, engine.failure)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			want := strings.Join(engine.calls, "\n")
			if got := strings.TrimSpace(strings.ReplaceAll(string(calls), spec.name, "NAME")); got != want {
				t.Fatalf("calls = %q, want %q", got, want)
			}
		})
	}
}

// Two containers must not use one data volume, so an earlier container that
// cannot be removed blocks the launch for as long as it may have processes.
func TestAnEarlierContainerThatCannotBeRemovedBlocksOnlyWhileItMayRun(t *testing.T) {
	for name, engine := range map[string]struct {
		status, stopped, removed string // the status at first, after stop and after the failed rm
		calls                    string
		failure                  string // "" when the launch may go on
	}{
		"its stop cannot be finished": {
			status: "stopping", stopped: "stopping",
			calls: "stop id", failure: "simulated stop failure",
		},
		"its stop ended by itself": {
			status: "stopping", stopped: "exited", removed: "exited", calls: "stop id\nrm --force id",
		},
		"it ended": {status: "exited", removed: "exited", calls: "rm --force id"},
		"rm was cut short in its stop": {
			status: "exited", removed: "stopping", calls: "rm --force id", failure: "simulated rm failure",
		},
		"its status cannot be told": {
			status: "exited", removed: "frozen", calls: "rm --force id", failure: "simulated rm failure",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("MJ_TEST_ENGINE_ROOT", root)
			t.Setenv("MJ_TEST_STOPPED", engine.stopped)
			t.Setenv("MJ_TEST_REMOVED", engine.removed)
			check(t, os.WriteFile(filepath.Join(root, "status"), []byte(engine.status), 0o600))
			// Once a change was asked for, another container has the name: only
			// the ID still leads to the earlier one.
			core.InstallFakeCommand(root, "podman", `
cd "$MJ_TEST_ENGINE_ROOT" || exit 64
case "$*" in
  'ps --all --format={{.Names}} '*) echo earlier ;;
  'ps '*'id=id '*'{{.State}}'*) printf '%s\tearlier\n' "$(cat status)" ;;
  'ps '*'id=id '*) echo id ;;
  'ps '*'name='*) if [ -e calls ]; then printf 'other\tearlier\n'; else printf 'id\tearlier\n'; fi ;;
  'stop id')
    echo "$*" >> calls
    printf '%s' "$MJ_TEST_STOPPED" > status
    echo 'simulated stop failure' >&2
    exit 125 ;;
  'rm --force id')
    echo "$*" >> calls
    printf '%s' "$MJ_TEST_REMOVED" > status
    echo 'simulated rm failure' >&2
    exit 125 ;;
  *) echo "unexpected: $*" >&2; exit 64 ;;
esac
`)
			err := removeIdlePredecessors(context.Background(), "podman", testContainerSpec(nil))
			if engine.failure == "" {
				check(t, err)
			} else if err == nil || !strings.Contains(err.Error(), engine.failure) {
				t.Fatalf("error = %v, want %q", err, engine.failure)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			check(t, err)
			if got := strings.TrimSpace(string(calls)); got != engine.calls {
				t.Fatalf("calls = %q, want %q", got, engine.calls)
			}
		})
	}
}
