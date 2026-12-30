// Port of the tests in mj-cli/src/daemon/container.rs.

package cli

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestDockerAndPodmanTopDistinguishDaemonsFromWorkers(t *testing.T) {
	docker := "PID COMMAND\n1 sleep infinity\n9 /opt/mjolnir/mj daemon-run\n"
	podman := "PID COMMAND\n1 sleep infinity\n9 mj daemon-run\n"
	for _, output := range []string{
		docker,
		podman,
		"PID COMMAND\n9 /usr/local/bin/mj daemon-run\n",
		"PID COMMAND\n9 mj daemon-wait-exit -- /opt/mjolnir/mj daemon-run\n",
		"PID COMMAND\n9 sh -c exec /opt/mjolnir/mj daemon-run >>\"$MJ_DAEMON_LOG\" 2>&1\n",
		"PID COMMAND\n9 /bin/sh -c exec /opt/mjolnir/mj daemon-wait-exit -- mj daemon-run\n",
	} {
		if !commandsHaveDaemonRun(listedCommands(output)) {
			t.Errorf("%s", output)
		}
	}
	workers := "PID COMMAND\n1 sleep infinity\n9 /usr/local/bin/hel worker\n9 /usr/bin/codex app-server\n9 /bin/sh -c echo daemon-run\n9 grep daemon-run\n9 [mj] <defunct>\n"
	if commandsHaveDaemonRun(listedCommands(workers)) {
		t.Fatalf("workers read as a daemon: %s", workers)
	}
}

// fakeProcRow is a shell function for fake engines: `proc_row PID NAME STATE
// [THREADS]` prints a process's row as liveProcessesScript does. The name
// only labels the row.
const fakeProcRow = `proc_row() { printf '%s %s %s\n' "$1" "$3" "${4:-1}"; }
`

// A container is idle when only its placeholder and processes that have
// ended are left. A process whose leader thread exited while its other
// threads run has not ended. What a session runs counts as work even when it
// looks like the placeholder, and a listing that lacks the listing shell or
// PID 1 is no answer.
func TestOnlyThePlaceholderAndEndedProcessesLeaveAContainerIdle(t *testing.T) {
	ctx := context.Background()
	for program, withoutInit := range map[string]string{"podman": "false", "docker": "<nil>"} {
		tools := t.TempDir()
		t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
		core.InstallFakeCommand(tools, program, fakeProcRow+`
case "$*" in
  'ps --all --no-trunc --filter id=id --format {{.State}}'*) echo running ;;
  'inspect --format={{.HostConfig.Init}} id') printf '%s\n' "$MJ_TEST_INIT" ;;
  'exec id sh -c '*) eval "$MJ_TEST_PROCESSES" ;;
  *) echo "unexpected arguments: $*" >&2; exit 64 ;;
esac
`)
		const listing = "echo 99; proc_row 99 sh R; "
		for init, idle := range map[string]string{
			withoutInit: listing + "proc_row 1 sleep S",
			"true":      listing + "proc_row 1 init S; proc_row 7 sleep S",
		} {
			t.Setenv("MJ_TEST_INIT", init)
			for added, busy := range map[string]bool{
				"":                                     false,
				"; proc_row 9 git Z; proc_row 12 sh Z": false,
				"; proc_row 9 node Z 3":                true,
				"; proc_row 9 mj-worker S 12":          true,
				"; proc_row 9 sleep S":                 true,
				"; echo '?'":                           true,
				"; echo '9 ?'":                         true,
				"; echo '9 S'":                         true,
				"; proc_row 9 git X":                   false,
			} {
				t.Setenv("MJ_TEST_PROCESSES", idle+added)
				got, err := containerHoldsWork(ctx, program, "id")
				check(t, err)
				if got != busy {
					t.Errorf("%s, init %s: busy = %t, want %t with\n%s", program, init, got, busy, idle+added)
				}
			}
		}
		for _, incomplete := range []string{"", "echo 99; proc_row 1 sleep S", "echo 99; proc_row 99 sh R"} {
			t.Setenv("MJ_TEST_INIT", withoutInit)
			t.Setenv("MJ_TEST_PROCESSES", incomplete)
			if _, err := containerHoldsWork(ctx, program, "id"); err == nil {
				t.Errorf("%s: an incomplete listing read as an answer:\n%s", program, incomplete)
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
// ports (#2615, #2715). Docker's default network is one, and so is every bridge
// network of rootful Podman unless netavark isolates it strictly. A network that
// something else made under the same name can be one too. Rootless Podman keeps
// a container in a namespace of its own only if the run asks for one, because
// containers.conf can put it on a bridge. If no network of its own can be had,
// the daemon still starts, and the user hears of the shared network only once
// the container is on it.
func TestANewDaemonContainerJoinsANetworkOfItsOwn(t *testing.T) {
	const network = "mj-instance-network"
	const inspect = `network inspect --format={{index .Labels "` + containerInstanceLabel + `"}} ` + network
	const settings = `network inspect --format={{.EnableIPv6}} {{index .Options "com.docker.network.driver.mtu"}} bridge`
	const create = "network create --label=" + containerInstanceLabel + "=instance "
	const podmanInfo = "info --format={{json .Host}}"
	const podmanInspect = `network inspect --format={{index .Labels "` + containerInstanceLabel + `"}} {{index .Options "isolate"}} ` + network
	const podmanCreate = create + "--opt=isolate=strict " + network
	const dockerShared, podmanShared = "uses Docker's default network", "uses Podman's default network"
	// What `podman info` reports of the host: Podman 4.9.3 on Ubuntu 24.04
	// comes with netavark 1.4.0, and Podman before 4.6 reports no backend
	// version.
	podmanHost := func(rootless bool, backend, version string) string {
		info := `"networkBackend":"` + backend + `"`
		if version != "" {
			info += `,"networkBackendInfo":{"backend":"` + backend + `","version":"` + version + `"}`
		}
		return `{"security":{"rootless":` + strconv.FormatBool(rootless) + `},` + info + `}`
	}
	for name, engine := range map[string]struct {
		runtime  core.DaemonRuntime
		info     string // what `podman info` reports of the host
		label    string // of the network with that name; "" when there is none
		refuses  string
		settings string // of Docker's default network; "" when it has none
		calls    []string
		fails    bool
		notice   string // of the notices; "" when there are none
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
			runtime: core.DaemonRuntimeDocker, refuses: "network", notice: dockerShared,
			calls: []string{inspect, settings, create + network, "run"},
		},
		"Docker, unlabelled network has the name": {
			runtime: core.DaemonRuntimeDocker, label: " ", refuses: "network", notice: dockerShared,
			calls: []string{inspect, settings, create + network, "run"},
		},
		"Docker, another owner's network has the name": {
			runtime: core.DaemonRuntimeDocker, label: "other", refuses: "network", notice: dockerShared,
			calls: []string{inspect, settings, create + network, "run"},
		},
		"Docker refuses everything": {
			runtime: core.DaemonRuntimeDocker, refuses: "network run", fails: true,
			calls: []string{inspect, settings, create + network, "run"},
		},
		"rootless Podman": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(true, "netavark", "netavark 1.4.0"),
			calls: []string{podmanInfo, "run --network=private"},
		},
		"rootful Podman, first container": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "netavark", "netavark 2.1.0"),
			calls: []string{podmanInfo, podmanInspect, podmanCreate, "run --network=" + network},
		},
		"rootful Podman, later container": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "netavark", "netavark 3.0.0"), label: "instance strict",
			calls: []string{podmanInfo, podmanInspect, "run --network=" + network},
		},
		"rootful Podman, its network has another isolation": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "netavark", "netavark 2.10.1"), label: "instance true",
			refuses: "network", notice: podmanShared + ", where other containers can connect to it, because Podman could not create",
			calls: []string{podmanInfo, podmanInspect, podmanCreate, "run --network=private"},
		},
		"rootful Podman, another owner's network has the name": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "netavark", "netavark 2.1.0"), label: "other strict",
			refuses: "network", notice: podmanShared + ", where other containers can connect to it, because Podman could not create",
			calls: []string{podmanInfo, podmanInspect, podmanCreate, "run --network=private"},
		},
		"rootful Podman, netavark without strict isolation": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "netavark", "netavark 1.4.0"),
			notice: podmanShared + ", where other containers can connect to it, because rootful Podman keeps networks apart only with netavark 2.1 or newer, and this one uses netavark 1.4.0.",
			calls:  []string{podmanInfo, "run --network=private"},
		},
		// Strict isolation there also blocks the host ports that other
		// containers publish (netavark #709).
		"rootful Podman, netavark 1.7": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "netavark", "netavark 1.7.0"),
			notice: "netavark 2.1 or newer, and this one uses netavark 1.7.0.",
			calls:  []string{podmanInfo, "run --network=private"},
		},
		"rootful Podman, netavark 2.0": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "netavark", "netavark 2.0.3"),
			notice: "netavark 2.1 or newer, and this one uses netavark 2.0.3.",
			calls:  []string{podmanInfo, "run --network=private"},
		},
		"rootful Podman, netavark of unknown version": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "netavark", ""),
			notice: "netavark 2.1 or newer, and this one uses netavark.",
			calls:  []string{podmanInfo, "run --network=private"},
		},
		"rootful Podman, CNI": {
			runtime: core.DaemonRuntimePodman, info: podmanHost(false, "cni", "CNI 1.1.2"),
			notice: "netavark 2.1 or newer, and this one uses CNI 1.1.2.",
			calls:  []string{podmanInfo, "run --network=private"},
		},
		"Podman reports nothing of its host": {
			runtime: core.DaemonRuntimePodman, info: "{}",
			notice: "could not tell from `podman info` whether Podman runs rootless: missing security.rootless",
			calls:  []string{podmanInfo, "run --network=private"},
		},
		"Podman info fails silently": {
			runtime: core.DaemonRuntimePodman, refuses: "silent",
			notice: "whether Podman runs rootless: exit status: 125",
			calls:  []string{podmanInfo, "run --network=private"},
		},
		"Podman cannot report its host": {
			runtime: core.DaemonRuntimePodman, refuses: "info",
			notice: "could not tell from `podman info` whether Podman runs rootless: simulated refusal",
			calls:  []string{podmanInfo, "run --network=private"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("MJ_TEST_ENGINE_ROOT", root)
			t.Setenv("MJ_TEST_INFO", engine.info)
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
  'info '*)
    echo "$*" >> calls
    case "$MJ_TEST_REFUSES" in *silent*) exit 125 ;; *info*) echo 'simulated refusal' >&2; exit 125 ;; esac
    echo "$MJ_TEST_INFO" ;;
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
			if (notices != "") != (engine.notice != "") || !strings.Contains(notices, engine.notice) {
				t.Fatalf("notices = %q, want %q", notices, engine.notice)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			check(t, err)
			if got, want := strings.TrimSpace(string(calls)), strings.Join(engine.calls, "\n"); got != want {
				t.Fatalf("calls = %q, want %q", got, want)
			}
		})
	}
}

// A Docker container that had to start on the default network leaves it at the
// first launch that finds it idle and Docker able to give it a network of its
// own. Until then it stays, and every launch says so again (#2716).
func TestAnIdleDockerContainerLeavesTheDefaultNetworkOnceItCan(t *testing.T) {
	const network = "mj-instance-network"
	const create, remove, start, recreate = "network create", "rm --force id", "start id", "run --network=" + network
	for name, engine := range map[string]struct {
		runtime core.DaemonRuntime
		status  string // "running" or "exited"; "" when there is no container
		joined  string // the container's HostConfig.NetworkMode
		work    bool   // a worker runs beside the placeholder
		pending bool   // an earlier launch's daemon may still start in it
		refuses bool   // Docker cannot create the network
		calls   []string
		notice  bool
	}{
		// The new container already asked for the network and said why it did not join one.
		"absent, the address pool is in use": {refuses: true, calls: []string{create, "run"}, notice: true},
		"stopped, Docker has room again":     {status: "exited", joined: "bridge", calls: []string{start, create, remove, recreate}},
		"stopped, the address pool is still in use": {
			status: "exited", joined: "bridge", refuses: true, calls: []string{start, create}, notice: true,
		},
		"idle, Docker has room again": {status: "running", joined: "bridge", calls: []string{create, remove, recreate}},
		"idle, the address pool is still in use": {
			status: "running", joined: "bridge", refuses: true, calls: []string{create}, notice: true,
		},
		"running workers":            {status: "running", joined: "bridge", work: true, notice: true},
		"a pending launch":           {status: "running", joined: "bridge", pending: true, notice: true},
		"stopped on its own network": {status: "exited", joined: network, calls: []string{start}},
		"running on its own network": {status: "running", joined: network},
		"Podman":                     {runtime: core.DaemonRuntimePodman, status: "exited", calls: []string{start}},
		// Podman cut open connections when a running container moved (#2715).
		"Podman, running": {runtime: core.DaemonRuntimePodman, status: "running"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("MJ_TEST_ENGINE_ROOT", root)
			spec := testContainerSpec(nil)
			if engine.runtime != "" {
				spec.engine = engine.runtime
			}
			t.Setenv("MJ_TEST_NAME", spec.name)
			t.Setenv("MJ_TEST_PROGRAM", spec.program())
			for variable, on := range map[string]bool{"MJ_TEST_WORK": engine.work, "MJ_TEST_REFUSES": engine.refuses} {
				value := ""
				if on {
					value = "yes"
				}
				t.Setenv(variable, value)
			}
			for file, content := range map[string]string{"status": engine.status, "joined": engine.joined} {
				check(t, os.WriteFile(filepath.Join(root, file), []byte(content), 0o600))
			}
			core.InstallFakeCommand(root, spec.program(), fakeProcRow+`
cd "$MJ_TEST_ENGINE_ROOT" || exit 64
case "$1 $2" in
  'ps '*)
    [ -s status ] || exit 0
    case "$*" in
      *'{{.State}}'*) printf '%s\t%s\n' "$(cat status)" "$MJ_TEST_NAME" ;;
      *) printf 'id\t%s\n' "$MJ_TEST_NAME" ;;
    esac ;;
  'port '*) printf '8787/tcp -> 127.0.0.1:41000\n8788/tcp -> 127.0.0.1:41001\n' ;;
  'inspect --format={{.HostConfig.NetworkMode}}') [ "$MJ_TEST_PROGRAM" = docker ] || exit 64; cat joined ;;
  'inspect --format={{.HostConfig.Init}}') echo true ;;
  'exec id')
    echo 99; proc_row 99 sh R; proc_row 1 docker-init S; proc_row 2 sleep S
    [ -z "$MJ_TEST_WORK" ] || proc_row 3 hel S ;;
  'network inspect') [ -s network ] && cat network ;;
  'network create')
    echo "$1 $2" >> calls
    [ -z "$MJ_TEST_REFUSES" ] || { echo 'simulated refusal' >&2; exit 1; }
    echo instance > network ;;
  'start '*) echo "$1 $2" >> calls; echo running > status ;;
  'rm '*) echo "$*" >> calls; : > status ;;
  'run '*)
    joins=
    echo bridge > joined
    for argument in "$@"; do
      case "$argument" in --network=*) joins=" $argument"; echo "${argument#--network=}" > joined ;; esac
    done
    echo "run$joins" >> calls
    echo running > status ;;
  *) echo "unexpected: $*" >&2; exit 64 ;;
esac
`)
			var prior *client.ContainerDaemonRecord
			if engine.pending {
				prior = &client.ContainerDaemonRecord{Runtime: spec.runtime(), ContainerID: "id"}
			}
			noticeTestLock.Lock()
			defer noticeTestLock.Unlock()
			captureNoticeStderr()
			_, apiPort, err := ensureCurrentContainer(context.Background(), spec, prior)
			notices := strings.Join(takeNoticeStderr(), "\n")
			check(t, err)
			if apiPort == nil {
				t.Fatal("the container has no API port")
			}
			want := 0
			if engine.notice {
				want = 1
			}
			if got := strings.Count(notices, "uses Docker's default network"); got != want {
				t.Fatalf("notices = %q, want the default network named %d times", notices, want)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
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
			_, err := ensureContainerRunning(context.Background(), "podman", spec)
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
