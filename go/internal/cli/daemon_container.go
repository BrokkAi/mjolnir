// Port of mj-cli/src/daemon/container.rs.
//
// Launching `mj daemon-run` in a durable, container-native container.
//
// The container is the daemon's machine. It has its own filesystem, its own
// network namespace, and one named volume mounted at containerVolumeMount.
// The host supplies the engine command, published loopback ports, and
// credentials. No host directory, network namespace, PID namespace or uid is
// shared with the container. A host directory the user
// explicitly wants inside a session belongs in `[daemon] mounts`.
//
// The container holds a `sleep infinity` placeholder under the engine's init,
// so it can be reused across daemon processes. A daemon replacement starts a
// new daemon inside the same container; workers started by the daemon are
// processes in that container, and the data volume outlives both. The host
// client publishes `daemon.json` itself, because the container cannot write
// the host data directory.
//
// The module's generic names carry a `container` prefix in this flat
// package (containerEngine, engineExit, stopContainer, ...).

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// containerInstanceLabel is the label carrying the instance identity,
// shared by every container this instance's daemons ever ran in.
const containerInstanceLabel = "ai.brokk.mjolnir.daemon-instance"

const containerOutputLimit = 1024 * 1024

// containerImageExecutable is the `mj` the image's builder stage installs.
const containerImageExecutable = "/opt/mjolnir/mj"

// containerRevisionLabel is the label naming the Git revision the image's
// `mj` was built from.
const containerRevisionLabel = "org.brokk.mjolnir.revision"

// containerVolumeMount is the one volume every daemon process of this
// instance uses.
const containerVolumeMount = "/var/lib/mjolnir"

// dockerMTUOption is the MTU of a Docker network.
const dockerMTUOption = "com.docker.network.driver.mtu"

// containerPort is the port the daemon listens on inside its own network
// namespace. The host publishes it on a random loopback port, so containers
// never collide.
const containerPort uint16 = 8787
const containerAPIPort uint16 = 8788

// containerLaunch is a daemon started in its container.
type containerLaunch struct {
	runtime       core.DaemonRuntime
	containerID   string
	containerName string
	metadata      client.DaemonMetadata
	apiAddress    *netip.AddrPort
	apiToken      *string
}

// containerPlacement is where the configuration puts the daemon on this
// computer, decided once for both the launch and the check that keeps or
// replaces a running daemon: containerPlacementContainer or
// containerPlacementHost (no image carries this build; the daemon runs on
// the host).
//
//sumtype:decl
type containerPlacement interface{ isContainerPlacement() }

type containerPlacementContainer struct{ spec *containerSpec }

type containerPlacementHost struct{ reason string }

func (containerPlacementContainer) isContainerPlacement() {}
func (containerPlacementHost) isContainerPlacement()      {}

// resolveContainerPlacement resolves config (a container runtime) to the
// container the daemon runs in, pulling the image when it is not here yet
// (Rust `container::placement`).
func resolveContainerPlacement(ctx context.Context, config *core.DaemonConfig) (containerPlacement, error) {
	program, ok := config.Runtime.Engine()
	if !ok {
		return nil, errors.New("the daemon container launch needs a container runtime") //l10n:ignore invariant: callers pass a container runtime
	}
	path, pathOK := os.LookupEnv("PATH")
	if _, found := harnessinstall.FindProgramOnPath(program, path, pathOK); !found {
		return containerPlacementHost{reason: l10n.F("%s is not installed on this computer", program)}, nil
	}
	image, unavailable, err := resolveImage(ctx, program, config)
	if err != nil {
		return nil, err
	}
	if unavailable != "" {
		return containerPlacementHost{reason: unavailable}, nil
	}
	spec, err := containerSpecForThisHost(config.Runtime, config, image)
	if err != nil {
		return nil, err
	}
	return containerPlacementContainer{spec: spec}, nil
}

// launchContainerDaemon starts a daemon in the container spec describes,
// creating the container and its volume when they do not exist yet (Rust
// `container::launch`).
func launchContainerDaemon(ctx context.Context, spec *containerSpec, priorUnpublished *client.ContainerDaemonRecord) (*containerLaunch, error) {
	program := spec.program()
	if err := removeIdlePredecessors(ctx, program, spec); err != nil {
		return nil, err
	}
	containerID, apiPort, err := ensureCurrentContainer(ctx, spec, priorUnpublished)
	if err != nil {
		return nil, err
	}
	port, err := publishedPort(ctx, program, spec.name, containerPort)
	if err != nil {
		return nil, err
	}
	address := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), port)
	var apiAddress *netip.AddrPort
	if apiPort != nil {
		published := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), *apiPort)
		apiAddress = &published
	}
	var prior *client.ContainerDaemonRecord
	if candidate := priorUnpublished; candidate != nil && candidate.Runtime == spec.runtime() &&
		candidate.ContainerID == containerID && candidate.Address == address {
		prior = candidate
	}
	var token string
	if prior != nil {
		// A delayed exec and its retry need the same credentials.
		token = prior.Token
	} else {
		if priorUnpublished != nil {
			if err := clearContainerOwner(priorUnpublished); err != nil {
				return nil, err
			}
		}
		if token, err = randomToken(); err != nil {
			return nil, err
		}
	}
	var priorAPIToken *string
	if prior != nil && sameOptionalAddress(prior.APIAddress, apiAddress) && prior.APIToken != nil &&
		*prior.APIToken != "" {
		priorAPIToken = prior.APIToken
	}
	if prior != nil && (apiAddress == nil || priorAPIToken == nil) {
		if err := removeContainerAPIEndpoint(prior); err != nil {
			return nil, err
		}
	}
	var apiToken *string
	if apiAddress != nil {
		if priorAPIToken != nil {
			reused := *priorAPIToken
			apiToken = &reused
		} else {
			fresh, err := randomToken()
			if err != nil {
				return nil, err
			}
			apiToken = &fresh
		}
	}
	metadata := containerDaemonMetadata(spec, address, token)
	protocol := metadata.ProtocolVersion
	if err := client.WriteContainerOwner(&client.ContainerDaemonRecord{
		Schema:          client.ContainerOwnerSchema,
		ProtocolVersion: &protocol,
		Runtime:         spec.runtime(),
		ContainerID:     containerID,
		ContainerName:   spec.name,
		Address:         metadata.Address,
		Token:           metadata.Token,
		StartedAt:       metadata.StartedAt,
		APIAddress:      apiAddress,
		APIToken:        apiToken,
	}); err != nil {
		return nil, err
	}
	if err := execContainerDaemon(ctx, program, spec, containerID, metadata.Token, apiToken); err != nil {
		return nil, err
	}
	return &containerLaunch{
		runtime:       spec.runtime(),
		containerID:   containerID,
		containerName: spec.name,
		metadata:      metadata,
		apiAddress:    apiAddress,
		apiToken:      apiToken,
	}, nil
}

// ensureCurrentContainer is the running container a daemon launch uses, and
// its published API port. An idle container made in an earlier way is replaced:
// one without the API port, or one on Docker's default network, where other
// containers can connect to it (#2615). Its data is in the volume. A container
// that holds workers or a pending daemon launch stays as it is: moving a running
// container to another network changed its published port on Docker 29 and cut
// its open connections. Such a container then has no API port, or says again
// that it is on the default network (#2716).
func ensureCurrentContainer(ctx context.Context, spec *containerSpec, priorUnpublished *client.ContainerDaemonRecord) (string, *uint16, error) {
	program := spec.program()
	created, err := ensureContainerRunning(ctx, program, spec)
	if err != nil {
		return "", nil, err
	}
	containerID, err := launchContainerID(ctx, spec)
	if err != nil {
		return "", nil, err
	}
	apiPort, err := publishedPortOptional(ctx, program, spec.name, containerAPIPort)
	if err != nil {
		return "", nil, err
	}
	// A container made just now already asked for its network, and said so
	// when Docker could not create it.
	shared := false
	if !created && spec.engine == core.DaemonRuntimeDocker {
		joined, err := inspectContainer(ctx, program, containerID, "{{.HostConfig.NetworkMode}}")
		if err != nil {
			return "", nil, err
		}
		shared = joined != spec.network()
	}
	if apiPort != nil && !shared {
		return containerID, apiPort, nil
	}
	pendingPrior := priorUnpublished != nil && priorUnpublished.Runtime == spec.runtime() &&
		priorUnpublished.ContainerID == containerID
	keep := pendingPrior
	if !keep {
		if keep, err = containerHoldsWork(ctx, program, containerID); err != nil {
			return "", nil, err
		}
	}
	var notice string
	switch {
	case keep:
		slog.Info("kept an existing daemon container to preserve active workers or a pending daemon launch",
			"container", spec.name, "pending_prior", pendingPrior, "api_port", apiPort != nil, "default_network", shared)
		if shared {
			notice = l10n.T("The daemon container uses Docker's default network, where other containers can connect to it. " +
				"Mjolnir moves it to a network of its own when the daemon starts while nothing runs in the container.")
		}
	case apiPort != nil:
		// Only for a network of its own: a full address pool would otherwise
		// replace the container at every start.
		var network string
		if network, notice, err = ensureContainerNetwork(ctx, program, spec); err != nil {
			return "", nil, err
		}
		keep = network == ""
	}
	if notice != "" {
		startupNotice(notice)
	}
	if keep {
		return containerID, apiPort, nil
	}
	slog.Info("replacing an idle daemon container made in an earlier way",
		"container", spec.name, "api_port", apiPort != nil, "default_network", shared)
	if err := removeContainer(ctx, program, containerID); err != nil {
		return "", nil, err
	}
	if _, err := ensureContainerRunning(ctx, program, spec); err != nil {
		return "", nil, err
	}
	if containerID, err = launchContainerID(ctx, spec); err != nil {
		return "", nil, err
	}
	published, err := publishedPort(ctx, program, spec.name, containerAPIPort)
	if err != nil {
		return "", nil, err
	}
	return containerID, &published, nil
}

// sameOptionalAddress is Rust's Option<SocketAddr> equality.
func sameOptionalAddress(left, right *netip.AddrPort) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func launchContainerID(ctx context.Context, spec *containerSpec) (string, error) {
	id, found, err := resolveContainerIDByName(ctx, spec.program(), spec.name)
	if err != nil {
		return "", err
	}
	if !found {
		return "", l10n.Errorf("daemon container %s disappeared before launch", spec.name)
	}
	return id, nil
}

func containerDaemonMetadata(spec *containerSpec, address netip.AddrPort, token string) client.DaemonMetadata {
	runtime := spec.engine
	return client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		// The daemon's PID is a container PID. Clients ask `Identity`; this
		// field is the frozen status shape and is never a host PID here.
		Pid:          0,
		Address:      address,
		Token:        token,
		StartedAt:    time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		BuildVersion: client.ThisBuild().Published(),
		InstanceID:   "",
		Placement: client.DaemonPlacement{
			Kind:    client.DaemonPlacementKindContainer,
			Name:    spec.name,
			Runtime: &runtime,
		},
	}
}

type containerDaemonStatusKind int

const (
	containerDaemonRunning containerDaemonStatusKind = iota
	containerDaemonExited
	containerDaemonUnknown
)

// containerDaemonStatus is Rust's `ContainerDaemonStatus`:
// containerRunning describes a containerDaemonExited, reason a
// containerDaemonUnknown. Values compare with ==.
type containerDaemonStatus struct {
	kind             containerDaemonStatusKind
	containerRunning bool
	reason           string
}

// resolveContainerID is the id of the container named name, or false when
// the engine lists none.
func resolveContainerID(ctx context.Context, runtime core.DaemonRuntime, name string) (string, bool, error) {
	program, ok := runtime.Engine()
	if !ok {
		return "", false, errors.New("the daemon container has no engine") //l10n:ignore invariant: a container runtime always has an engine
	}
	return resolveContainerIDByName(ctx, program, name)
}

// resolveContainerIDByName is Rust's `resolve_id_by_name`. Container names
// may contain literal dots in addition to letters, digits, hyphens, and
// underscores. Docker matches names with a leading slash while Podman omits
// it, so it accepts an optional leading slash and verifies the exact name
// from the formatted output.
func resolveContainerIDByName(ctx context.Context, program, name string) (string, bool, error) {
	valid := name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return !(r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '.' || r == '-' || r == '_'))
	})
	if !valid {
		return "", false, l10n.Errorf("invalid daemon container name: %s", core.RustDebugString(name))
	}
	pattern := strings.ReplaceAll(name, ".", "[.]")
	listed, err := listContainers(ctx, program, "name=^/?"+pattern+"$", "{{.ID}}\t{{.Names}}")
	if err != nil {
		return "", false, err
	}
	return parseContainerIDForName(program, listed, name)
}

func parseContainerIDForName(program, stdout, name string) (string, bool, error) {
	var ids []string
	for _, line := range rustLines(stdout) {
		id, names, found := strings.Cut(line, "\t")
		if !found {
			continue
		}
		id = strings.TrimSpace(id)
		matched := false
		for _, candidate := range strings.Split(names, ",") {
			if strings.TrimLeft(strings.TrimSpace(candidate), "/") == name {
				matched = true
				break
			}
		}
		if id != "" && matched {
			ids = append(ids, id)
		}
	}
	if len(ids) > 1 {
		return "", false, l10n.Errorf("%s listed multiple containers named %s", program, name)
	}
	if len(ids) == 0 {
		return "", false, nil
	}
	return ids[0], true, nil
}

// rustLines is Rust's str::lines: split at `\n`, drop one `\r` before it,
// and yield no empty line after a final newline.
func rustLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for index, line := range lines {
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

func listContainers(ctx context.Context, program, filter, format string) (string, error) {
	output, err := containerEngine(ctx, program,
		[]string{"ps", "--all", "--no-trunc", "--filter", filter, "--format", format})
	if err != nil {
		return "", l10n.Errorf("list containers matching %s: %w", filter, err)
	}
	if !output.Status.Success() {
		exit, stderr := engineExit(&output)
		return "", l10n.Errorf("%s could not list containers matching %s (%s): %s", program, filter, exit, stderr)
	}
	if _, err := cliFromUTF8(output.Stdout); err != nil {
		return "", l10n.Errorf("container listing was not valid UTF-8: %w", err)
	}
	return string(output.Stdout), nil
}

// inspectContainer is one field of the engine's record of a container.
func inspectContainer(ctx context.Context, program, id, field string) (string, error) {
	output, err := containerEngine(ctx, program, []string{"inspect", "--format=" + field, id})
	if err != nil {
		return "", l10n.Errorf("inspect container %s: %w", id, err)
	}
	if !output.Status.Success() {
		exit, stderr := engineExit(&output)
		return "", l10n.Errorf("%s could not inspect container %s (%s): %s", program, id, exit, stderr)
	}
	return strings.TrimSpace(core.LossyUTF8(output.Stdout)), nil
}

// containerPhase is what a container's status means for the workers and the
// daemon that may run in it.
type containerPhase int

const (
	// containerEnded has no worker: the container was never started, or it
	// ended. The engine can usually start it.
	containerEnded containerPhase = iota
	// containerGone has no worker either: the container is absent or marked
	// for removal, so the engine does not start it.
	containerGone
	containerRunning
	// containerStopping is a Podman container whose stop goes on or was cut
	// off. Its processes may still run, but Podman never takes it back to
	// running, and lists or starts no process in it, so no new daemon can
	// reach its workers. Finishing the stop is the only way on. Docker's
	// daemon finishes a stop itself and has no such status.
	containerStopping
)

// containerPhaseOf refuses every other status, such as paused: workers can
// live in such a container, so nothing may replace it. It reads the listing,
// because Podman cannot inspect a container whose removal was cut off after
// its files were gone.
func containerPhaseOf(ctx context.Context, program, id string) (containerPhase, error) {
	listed, err := listContainers(ctx, program, "id="+id, "{{.State}}\t{{.Names}}")
	if err != nil {
		return 0, err
	}
	state, name, _ := strings.Cut(strings.TrimSpace(listed), "\t")
	state = strings.ToLower(state)
	// First, because a status can read "Up 2 hours ago (Paused)".
	if strings.Contains(state, "paused") {
		return 0, l10n.Errorf("daemon container %s is paused; run `%s unpause %s` to resume it", name, program, name)
	}
	// Early Podman 4 releases print "Up 2 hours ago" and "Exited (0) ...".
	status, _, _ := strings.Cut(state, " ")
	switch status {
	case "running", "up":
		return containerRunning, nil
	case "stopping":
		return containerStopping, nil
	case "created", "initialized", "exited", "stopped":
		return containerEnded, nil
	case "", "removing", "dead":
		return containerGone, nil
	default:
		return 0, l10n.Errorf("%s reported an unexpected running state for container %s: %s",
			program, id, core.RustDebugString(status))
	}
}

// containerCommands is the command line of every process in the container.
// A process that has ended is listed too, but a command line the daemon
// matcher reads is never left on it: the engines list it by its name alone.
func containerCommands(ctx context.Context, program, id string) ([]string, error) {
	// Podman takes field names. Docker hands its arguments to ps(1), and
	// refuses a listing without the PID column.
	args := []string{"top", id, "pid", "args"}
	if program == "docker" {
		args = []string{"top", id, "-o", "pid,args"}
	}
	output, err := containerEngine(ctx, program, args)
	if err != nil {
		return nil, l10n.Errorf("list processes in container %s: %w", id, err)
	}
	if !output.Status.Success() {
		exit, stderr := engineExit(&output)
		return nil, l10n.Errorf("%s could not list processes in container %s (%s): %s", program, id, exit, stderr)
	}
	return listedCommands(core.LossyUTF8(output.Stdout)), nil
}

// listedCommands reads a listing of PID and command line.
func listedCommands(listing string) []string {
	lines := rustLines(listing)
	if len(lines) > 0 {
		lines = lines[1:]
	}
	var commands []string
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		commands = append(commands, strings.Join(fields[1:], " "))
	}
	return commands
}

// liveProcessesScript prints its own PID, then `PID STATE THREADS` for
// every process in the container, from /proc/<pid>/status. Not from
// /proc/<pid>/stat: its command name may hold a newline, which status
// escapes. It uses shell builtins only, so it adds no process but itself.
// A process that leaves between the listing and the read is skipped; one
// whose fields cannot be read prints as `PID ?`.
const liveProcessesScript = `printf '%s\n' "$$"
for f in /proc/[0-9]*/status; do
	p=${f#/proc/}
	p=${p%/status}
	s=
	t=
	while read -r k v r; do
		case $k in
		State:) s=$v ;;
		Threads:) t=$v; break ;;
		esac
	done <"$f"
	if [ -n "$s" ] && [ -n "$t" ]; then printf '%s %s %s\n' "$p" "$s" "$t"
	elif [ -e "$f" ]; then printf '%s ?\n' "$p"
	fi
done 2>/dev/null`

// containerLiveProcesses is how many processes run in the container, the
// listing shell excluded. The engines' process listings show the state of
// a process's leader thread only, without the thread count, so the
// container's /proc is read instead, and core.ProcStat.Zombie decides.
func containerLiveProcesses(ctx context.Context, program, id string) (int, error) {
	output, err := containerEngine(ctx, program, []string{"exec", id, "sh", "-c", liveProcessesScript})
	if err != nil {
		return 0, l10n.Errorf("list processes in container %s: %w", id, err)
	}
	if !output.Status.Success() {
		exit, stderr := engineExit(&output)
		return 0, l10n.Errorf("%s could not list processes in container %s (%s): %s", program, id, exit, stderr)
	}
	live, err := liveProcesses(core.LossyUTF8(output.Stdout))
	if err != nil {
		return 0, l10n.Errorf("list processes in container %s: %w", id, err)
	}
	return live, nil
}

// liveProcesses counts the live processes in the output of
// liveProcessesScript. A process that has ended but was never reaped is not
// live, nor is one whose state is X (dead); one whose fields cannot be read
// is. A listing without the shell's own process or the container's first
// process is incomplete, and an incomplete listing is no answer.
func liveProcesses(listing string) (int, error) {
	lines := rustLines(listing)
	own := ""
	if len(lines) > 0 {
		own, lines = strings.TrimSpace(lines[0]), lines[1:]
	}
	live, sawOwn, sawFirst := 0, false, false
	// parse reads `PID STATE THREADS`.
	parse := func(fields []string) (core.ProcStat, bool) {
		if len(fields) != 3 || len(fields[1]) != 1 {
			return core.ProcStat{}, false
		}
		if _, err := strconv.ParseUint(fields[0], 10, 32); err != nil {
			return core.ProcStat{}, false
		}
		threads, err := strconv.ParseUint(fields[2], 10, 32)
		return core.ProcStat{State: fields[1][0], Threads: uint32(threads)}, err == nil
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			switch fields[0] {
			case own:
				sawOwn = true
				continue
			case "1":
				sawFirst = true
			}
		}
		if stat, ok := parse(fields); !ok || stat.State != 'X' && !stat.Zombie() {
			live++
		}
	}
	if !sawOwn || !sawFirst {
		return 0, l10n.Errorf("the process listing lacks the listing shell or PID 1")
	}
	return live, nil
}

func probeContainerDaemon(ctx context.Context, runtime core.DaemonRuntime, containerID string) containerDaemonStatus {
	probe := func() (containerDaemonStatus, error) {
		program, ok := runtime.Engine()
		if !ok {
			return containerDaemonStatus{}, errors.New("the daemon container has no engine") //l10n:ignore invariant: a container runtime always has an engine
		}
		phase, err := containerPhaseOf(ctx, program, containerID)
		if err != nil {
			return containerDaemonStatus{}, err
		}
		if phase != containerRunning {
			return containerDaemonStatus{kind: containerDaemonExited, containerRunning: phase == containerStopping}, nil
		}
		commands, err := containerCommands(ctx, program, containerID)
		if err != nil {
			return containerDaemonStatus{}, err
		}
		if commandsHaveDaemonRun(commands) {
			return containerDaemonStatus{kind: containerDaemonRunning}, nil
		}
		return containerDaemonStatus{kind: containerDaemonExited, containerRunning: true}, nil
	}
	status, err := probe()
	if err != nil {
		return containerDaemonStatus{kind: containerDaemonUnknown, reason: err.Error()}
	}
	return status
}

// commandsHaveDaemonRun is whether one of commands is `mj daemon-run` or its
// waiter, including through the transient launch shell that execs the image
// binary in place.
func commandsHaveDaemonRun(commands []string) bool {
	for _, command := range commands {
		argv := strings.Fields(command)
		if len(argv) == 0 {
			continue
		}
		program, ok := pathFileName(argv[0])
		if !ok {
			continue
		}
		next := func(index int) (string, bool) {
			if index < len(argv) {
				return argv[index], true
			}
			return "", false
		}
		second, _ := next(1)
		switch {
		case second == "daemon-run" || second == "daemon-wait-exit":
			if program == "mj" {
				return true
			}
		case second == "-c" && program == "sh":
			// The transient launch shell execs the image binary in place.
			index := 2
			command, present := next(index)
			if present && command == "exec" {
				index++
				command, present = next(index)
			}
			subcommand, _ := next(index + 1)
			if present && command == containerImageExecutable &&
				(subcommand == "daemon-run" || subcommand == "daemon-wait-exit") {
				return true
			}
		}
	}
	return false
}

// pathFileName is Rust's `Path::new(path).file_name()` for a Unix path: the
// last component, or false when the path ends in `..`, `.` or the root.
func pathFileName(path string) (string, bool) {
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		return "", false
	}
	name := trimmed[strings.LastIndexByte(trimmed, '/')+1:]
	if name == "." || name == ".." {
		return "", false
	}
	return name, true
}

// stopContainer stops the daemon's container when it does not answer the
// protocol stop (Rust `container::stop`). This is the forced path; it stops
// the workers in the container too.
func stopContainer(ctx context.Context, runtime core.DaemonRuntime, name string) error {
	program, ok := runtime.Engine()
	if !ok {
		return errors.New("the daemon container has no engine") //l10n:ignore invariant: a container runtime always has an engine
	}
	output, err := changeContainer(ctx, program, []string{"stop", name}, nil)
	if err != nil {
		return err
	}
	if !output.Status.Success() {
		exit, stderr := engineExit(&output)
		return l10n.Errorf("%s could not stop %s (%s): %s", program, name, exit, stderr)
	}
	return nil
}

// containerLogTail is the last part of the daemon log inside the container,
// for a launch failure (Rust `container::log_tail`).
func containerLogTail(ctx context.Context, program, name string) (string, error) {
	output, err := containerEngine(ctx, program,
		[]string{"exec", name, "tail", "-c", "65536", containerVolumeMount + "/daemon.log"})
	if err == nil && output.Status.Success() {
		return core.LossyUTF8(output.Stdout), nil
	}
	logs, err := containerEngine(ctx, program, []string{"logs", "--tail", "60", name})
	if err != nil {
		return "", err
	}
	return core.LossyUTF8(logs.Stdout), nil
}

// execInContainer runs `mj <args>` inside the configured daemon container,
// with the same roots the daemon uses. It returns false when this is a host
// placement, so the caller runs the command locally. The nested command
// carries the container's name in core.DaemonContainerEnv, like the daemon:
// it runs in the daemon container, so it uses the daemon's managed harness
// installations and cannot try to launch another container.
func execInContainer(ctx context.Context, args []string, interactive bool) (bool, error) {
	if _, inContainer := core.DaemonContainer(); inContainer {
		return false, nil
	}
	config, err := loadDaemonConfig(ctx)
	if err != nil {
		config = core.DefaultDaemonConfig()
	}
	if _, ok := config.Runtime.Engine(); !ok {
		return false, nil
	}
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return false, err
	}
	identity, err := daemon.Identity(ctx)
	daemon.Close()
	if err != nil {
		return false, err
	}
	name, inContainer := identity.Placement.Container()
	if !inContainer || identity.Placement.Runtime == nil {
		return false, nil
	}
	program, ok := identity.Placement.Runtime.Engine()
	if !ok {
		return false, errors.New("the daemon container has no engine") //l10n:ignore invariant: a container runtime always has an engine
	}
	engineArgs := []string{"exec"}
	if interactive && term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd()) {
		engineArgs = append(engineArgs, "--interactive", "--tty")
	} else {
		engineArgs = append(engineArgs, "--interactive")
	}
	engineArgs = append(engineArgs, name, containerImageExecutable)
	engineArgs = append(engineArgs, args...)
	command := exec.Command(program, engineArgs...)
	command.Env = append(os.Environ(),
		"HOME="+containerVolumeMount+"/home",
		"MJ_DATA_DIR="+containerVolumeMount+"/data",
		"MJ_CONFIG_DIR="+containerVolumeMount+"/config",
		core.DaemonContainerEnv+"="+name,
	)
	status, err := core.RunInherited(command)
	if err != nil {
		return false, err
	}
	if !status.Success() {
		code := status.ExitCode()
		if code < 0 {
			code = 1
		}
		return false, &exitStatus{code: code}
	}
	return true, nil
}

// thisRevision is this client's Git revision, which the daemon image's label
// must carry.
func thisRevision() (string, bool) {
	buildID := core.BuildID()
	index := strings.LastIndex(buildID, "+")
	if index < 0 {
		return "", false
	}
	return buildID[index+1:], true
}

// inspectImage is an image present here: its id and the revision its `mj`
// was built from (nil when unlabelled), or found false.
func inspectImage(ctx context.Context, program, image string) (id string, revision *string, found bool, err error) {
	format := "--format={{.Id}}|{{index .Config.Labels \"" + containerRevisionLabel + "\"}}"
	output, err := containerEngine(ctx, program, []string{"image", "inspect", format, image})
	if err != nil {
		return "", nil, false, err
	}
	if !output.Status.Success() {
		return "", nil, false, nil
	}
	text := core.LossyUTF8(output.Stdout)
	rawID, rawRevision, ok := strings.Cut(strings.TrimSpace(text), "|")
	if !ok {
		return "", nil, false, l10n.Errorf("%s reported %s for image %s", program, core.RustDebugString(text), image)
	}
	// Docker prints a missing label as `<no value>`, Podman as nothing.
	if value := strings.TrimSpace(rawRevision); value != "" && value != "<no value>" {
		revision = &value
	}
	return strings.TrimSpace(rawID), revision, true, nil
}

// resolveImage is the id of an image whose `mj` is this build: the
// configured image, or this build's default image, or, with no image
// configured, any image here labelled with this revision. A non-empty
// unavailable explains why there is none.
func resolveImage(ctx context.Context, program string, config *core.DaemonConfig) (id string, unavailable string, err error) {
	wanted, ok := thisRevision()
	if !ok {
		return "", l10n.T("this mj build does not know its Git revision, so no image can be matched to it"), nil
	}
	candidate := core.ReleaseContainerImage
	if config.Image != nil {
		candidate = *config.Image
	}
	foundID, revision, found, err := inspectImage(ctx, program, candidate)
	if err != nil {
		return "", "", err
	}
	if found && revision != nil && *revision == wanted {
		return foundID, "", nil
	}
	if config.Image == nil {
		listed, err := containerEngine(ctx, program, []string{
			"images",
			"--no-trunc",
			"--format={{.ID}}",
			"--filter=label=" + containerRevisionLabel + "=" + wanted,
		})
		if err != nil {
			return "", "", err
		}
		if listed.Status.Success() {
			for _, line := range rustLines(core.LossyUTF8(listed.Stdout)) {
				if id := strings.TrimSpace(line); id != "" {
					return id, "", nil
				}
			}
		}
	}
	var pullError error
	if !found {
		startupNotice(l10n.F("Pulling the daemon container image %s; the first start waits for it.", candidate))
		pulled, err := containerEngine(ctx, program, []string{"pull", candidate})
		if err != nil {
			return "", "", err
		}
		if pulled.Status.Success() {
			foundID, revision, found, err = inspectImage(ctx, program, candidate)
			if err != nil {
				return "", "", err
			}
		} else {
			exit, stderr := engineExit(&pulled)
			pullError = l10n.Errorf("%s could not pull %s (%s): %s", program, candidate, exit, stderr)
		}
	}
	switch {
	case found && revision != nil && *revision == wanted:
		return foundID, "", nil
	case found:
		carried := l10n.T("(none)")
		if revision != nil {
			carried = *revision
		}
		return "", l10n.F("image %s carries Mjolnir revision %s, not this build's %s; "+
			"`scripts/build-daemon-image.sh %s` builds one for this build from its checkout",
			candidate, carried, wanted, program), nil
	}
	if pullError == nil {
		pullError = l10n.Errorf("image %s is not available", candidate)
	}
	return "", pullError.Error(), nil
}

// containerSpec is everything that decides what the daemon container looks
// like. Its digest names the container, so a changed spec gets a new
// container instead of altering one that may still hold workers.
type containerSpec struct {
	instance string
	name     string
	// image is the image's id, so a retagged image gets a container of its
	// own.
	image  string
	engine core.DaemonRuntime
	volume string
	// mounts are explicit host directories the user asked to expose inside
	// the container, at the same absolute path. Nothing is mounted by
	// default.
	mounts []string
}

func (s *containerSpec) program() string {
	program, ok := s.engine.Engine()
	if !ok {
		panic("a container spec has an engine")
	}
	return program
}

func (s *containerSpec) runtime() core.DaemonRuntime {
	return s.engine
}

// containerSpecForThisHost is Rust's `ContainerSpec::for_this_host`.
func containerSpecForThisHost(engine core.DaemonRuntime, config *core.DaemonConfig, image string) (*containerSpec, error) {
	data := core.CurrentDataLayout().Root()
	instance := shortDigest([]byte(data))
	volume := "mj-" + instance + "-data"
	var mounts []string
	for _, mount := range config.Mounts {
		if !filepath.IsAbs(mount) {
			return nil, l10n.Errorf("`[daemon] mounts` entry %s must be an absolute path", mount)
		}
		if _, err := os.Stat(mount); err != nil {
			return nil, l10n.Errorf("`[daemon] mounts` entry %s does not exist on this computer", mount)
		}
		mounts = append(mounts, mount)
	}
	spec := &containerSpec{instance: instance, image: image, engine: engine, volume: volume, mounts: mounts}
	spec.name = spec.containerName()
	return spec, nil
}

func (s *containerSpec) containerName() string {
	digest := sha256.New()
	program, ok := s.engine.Engine()
	if !ok {
		program = "host"
	}
	digest.Write([]byte(program))
	digest.Write([]byte{0})
	digest.Write([]byte(s.image))
	digest.Write([]byte{0})
	digest.Write([]byte(s.volume))
	for _, mount := range s.mounts {
		digest.Write([]byte{1})
		digest.Write([]byte(mount))
	}
	hex := core.LowerHex(digest.Sum(nil))
	return "mj-daemon-" + s.instance + "-" + hex[:12]
}

// network is the engine network that only this instance's containers join.
func (s *containerSpec) network() string {
	return "mj-" + s.instance + "-network"
}

// runCommand creates the container on network, or on the engine's default
// network when it is empty.
func (s *containerSpec) runCommand(network string) []string {
	args := []string{
		"run",
		"--detach",
		"--name=" + s.name,
		"--label=" + containerInstanceLabel + "=" + s.instance,
		// The host picks a free loopback port; the container always listens
		// on its own fixed port.
		"--publish=127.0.0.1::" + strconv.Itoa(int(containerPort)),
		"--publish=127.0.0.1::" + strconv.Itoa(int(containerAPIPort)),
		// The engine creates the volume when it does not exist, and otherwise
		// uses it as it is.
		"--volume=" + s.volume + ":" + containerVolumeMount,
		"--workdir=" + containerVolumeMount,
		// The engine's init reaps the processes whose parents end first. The
		// placeholder ignores the signals that init passes on to it, so a stop
		// uses KILL. None of this is part of the container's name: a container
		// made without it stays in use until something else replaces it.
		"--init",
		"--stop-signal=KILL",
		"--entrypoint=sh",
	}
	if network != "" {
		args = append(args, "--network="+network)
	}
	for _, mount := range s.mounts {
		args = append(args, "--volume="+mount+":"+mount)
	}
	return append(args, s.image, "-c", targets.KeepaliveScript)
}

// publishedPort is the container engine's published loopback port for the
// daemon's fixed inside port.
func publishedPort(ctx context.Context, program, name string, insidePort uint16) (uint16, error) {
	port, err := publishedPortOptional(ctx, program, name, insidePort)
	if err != nil {
		return 0, err
	}
	if port == nil {
		return 0, l10n.Errorf("%s reported no mapping for %s port %d/tcp", program, name, insidePort)
	}
	return *port, nil
}

// publishedPortOptional is the published loopback port for insidePort, nil
// when the container publishes none.
func publishedPortOptional(ctx context.Context, program, name string, insidePort uint16) (*uint16, error) {
	// Listing all mappings distinguishes an absent mapping from engine errors.
	output, err := containerEngine(ctx, program, []string{"port", name})
	if err != nil {
		return nil, err
	}
	if !output.Status.Success() {
		exit, stderr := engineExit(&output)
		return nil, l10n.Errorf("%s could not read the published ports of %s (%s): %s", program, name, exit, stderr)
	}
	text := core.LossyUTF8(output.Stdout)
	mapping := strconv.Itoa(int(insidePort)) + "/tcp -> "
	for _, line := range rustLines(text) {
		destination, found := strings.CutPrefix(strings.TrimSpace(line), mapping)
		if !found {
			continue
		}
		address, err := netip.ParseAddrPort(strings.TrimSpace(destination))
		if err == nil && address.Addr().Zone() != "" {
			// Rust's SocketAddr has no zone syntax.
			err = errors.New("invalid socket address syntax") //l10n:ignore wrapped cause: stands in for the parser's own error text
		}
		if err != nil {
			return nil, l10n.Errorf("%s reported an invalid published address for %s: %s: %w",
				program, name, core.RustDebugString(destination), err)
		}
		port := address.Port()
		return &port, nil
	}
	return nil, nil
}

func shortDigest(bytes []byte) string {
	digest := sha256.Sum256(bytes)
	return core.LowerHex(digest[:])[:12]
}

// containerEngine runs an engine command that changes no container: one that
// reads, or a pull. It ends with this process, however this process ends:
// nobody would use its result, and a pull can go on for minutes.
func containerEngine(ctx context.Context, program string, args []string) (core.ProcessOutput, error) {
	return captureContainerEngine(program, args, nil, func(command *exec.Cmd) (core.ProcessOutput, error) {
		return core.CaptureUntilOwnerExits(ctx, command, containerOutputLimit)
	})
}

// changeContainer runs an engine command that creates, starts, stops or
// removes something, with environment added. It goes on when this process is
// killed: Podman does this work in the command itself, and a container left
// half started or half stopped can no longer be started.
func changeContainer(ctx context.Context, program string, args []string, environment [][2]string) (core.ProcessOutput, error) {
	return captureContainerEngine(program, args, environment, func(command *exec.Cmd) (core.ProcessOutput, error) {
		return core.RunBounded(ctx, command, containerOutputLimit, time.Duration(math.MaxInt64))
	})
}

// captureContainerEngine runs an engine command through capture. It has no
// deadline of its own, because how long an engine takes depends on the machine
// and the network: cancelling the caller's context stops the command, and a
// slow one is announced.
func captureContainerEngine(program string, args []string, environment [][2]string, capture func(*exec.Cmd) (core.ProcessOutput, error)) (core.ProcessOutput, error) {
	command := exec.Command(program, args...)
	if len(environment) > 0 {
		command.Env = os.Environ()
		for _, variable := range environment {
			command.Env = append(command.Env, variable[0]+"="+variable[1])
		}
	}
	slow := time.AfterFunc(startNoticeDelay, func() {
		startupNotice(l10n.F("Mjolnir is still waiting for `%s`.", program+" "+args[0]))
	})
	defer slow.Stop()
	output, err := capture(command)
	if err != nil {
		return core.ProcessOutput{}, l10n.Errorf("run %s: %w", program, err)
	}
	return output, nil
}

// engineExit is what every failure of an engine command shows of it: its
// exit status, and what it wrote to standard error.
func engineExit(output *core.ProcessOutput) (exit, stderr string) {
	return client.ExitStatusDisplay(output.Status), strings.TrimSpace(core.LossyUTF8(output.Stderr))
}

// removeIdlePredecessors removes this instance's containers from earlier
// specifications once nothing but their placeholder runs in them. A
// container that still holds workers is left alone and blocks a second
// container from opening the same volume.
func removeIdlePredecessors(ctx context.Context, program string, spec *containerSpec) error {
	listed, err := containerEngine(ctx, program, []string{
		"ps",
		"--all",
		"--format={{.Names}}",
		"--filter=label=" + containerInstanceLabel + "=" + spec.instance,
	})
	if err != nil {
		return err
	}
	if !listed.Status.Success() {
		exit, stderr := engineExit(&listed)
		return l10n.Errorf("%s could not list daemon containers (%s): %s", program, exit, stderr)
	}
	for _, name := range rustLines(core.LossyUTF8(listed.Stdout)) {
		name = strings.TrimSpace(name)
		if name == "" || name == spec.name {
			continue
		}
		id, found, err := resolveContainerIDByName(ctx, program, name)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		busy, err := containerHoldsWork(ctx, program, id)
		if err != nil {
			return err
		}
		if busy {
			return l10n.Errorf("an earlier daemon container %s still runs workers; finish or destroy those sessions before changing the daemon container", name)
		}
		if err := removeContainer(ctx, program, id); err != nil {
			// Its processes may still use the volume, so only a container
			// that has none may stay beside the new one.
			phase, phaseErr := containerPhaseOf(ctx, program, id)
			if phaseErr != nil || phase == containerRunning || phase == containerStopping {
				return err
			}
			slog.Warn("could not remove an idle earlier daemon container", "container", name, "error", err)
			continue
		}
		slog.Info("removed an idle earlier daemon container", "container", name)
	}
	return nil
}

// containerHoldsWork is whether a container runs more than its placeholder.
// The processes are counted, because a session can run a command that looks
// like the placeholder. A container whose stop was cut off holds none: its
// workers were already told to end.
func containerHoldsWork(ctx context.Context, program, id string) (bool, error) {
	phase, err := containerPhaseOf(ctx, program, id)
	if err != nil || phase != containerRunning {
		return false, err
	}
	// Podman prints false for a container without an init, Docker `<nil>`.
	init, err := inspectContainer(ctx, program, id, "{{.HostConfig.Init}}")
	if err != nil {
		return false, err
	}
	live, err := containerLiveProcesses(ctx, program, id)
	if err != nil {
		return false, err
	}
	placeholder := 1
	if init == "true" {
		// The init and its one child. The container stops when that child ends.
		placeholder = 2
	}
	return live > placeholder, nil
}

// ensureContainerRunning is Rust's `ensure_running`. The caller holds the
// startup lock.
//
// A cut-off run, start, stop or rm can leave a container that Podman never
// starts again. If the container ended, its status does not tell whether that
// is so, and the engine's answer to start decides. Such a container is
// replaced: no daemon could have used it again, and its data is in the volume.
//
// created is whether it made the container now, on the network that
// ensureContainerNetwork chose.
func ensureContainerRunning(ctx context.Context, program string, spec *containerSpec) (created bool, err error) {
	id, found, err := resolveContainerIDByName(ctx, program, spec.name)
	if err != nil {
		return false, err
	}
	if !found {
		return true, createContainer(ctx, program, spec)
	}
	phase, err := containerPhaseOf(ctx, program, id)
	if err != nil || phase == containerRunning {
		return false, err
	}
	reason := "it was being stopped or removed"
	if phase == containerEnded {
		started, err := changeContainer(ctx, program, []string{"start", id}, nil)
		if err != nil {
			return false, err
		}
		if started.Status.Success() {
			slog.Info("restarted the daemon container", "container", spec.name)
			return false, nil
		}
		_, reason = engineExit(&started)
	}
	slog.Warn("replacing a daemon container that cannot start again", "container", spec.name, "reason", reason)
	if err := removeContainer(ctx, program, id); err != nil {
		return false, err
	}
	return true, createContainer(ctx, program, spec)
}

// createContainer creates and starts the container spec describes. No
// container of that name is listed.
func createContainer(ctx context.Context, program string, spec *containerSpec) error {
	network, notice, err := ensureContainerNetwork(ctx, program, spec)
	if err != nil {
		return err
	}
	err = runContainer(ctx, program, spec, network)
	if err != nil && freeUnlistedName(ctx, program, spec.name) {
		err = runContainer(ctx, program, spec, network)
	}
	if err != nil {
		return err
	}
	if notice != "" {
		startupNotice(notice)
	}
	slog.Info("created the daemon container", "container", spec.name, "image", spec.image)
	return nil
}

// ensureContainerNetwork is the network a new container joins, created when it
// does not exist. On a network that other containers share, such as Docker's
// default bridge, they can connect to the daemon's ports and may read its
// traffic (#2615). The network stays, like the volume, for the next container.
// The caller holds the startup lock.
//
// Podman routes between the bridge networks that it creates, so a network of
// its own keeps others out only where netavark isolates it strictly, as rootful
// Podman's netavark 2.1 and newer do (#2715). Rootless Podman needs none: it
// connects a container in a namespace of its own, "private", to the host alone.
// That is its default, but containers.conf can put containers on a bridge.
//
// Without a network of its own the container uses the engine's default network:
// Docker's address pool has room for about 30 networks, something else can have
// the name, and older netavark cannot isolate one. A daemon that others can
// reach is better than none. The notice then says so, for the caller to show
// once the container runs.
func ensureContainerNetwork(ctx context.Context, program string, spec *containerSpec) (network, notice string, err error) {
	podman := spec.engine == core.DaemonRuntimePodman
	// defaultNetwork joins the engine's default network. Podman's "private"
	// also overrides containers.conf, which can make that the host's.
	defaultNetwork := ""
	format := `{{index .Labels "` + containerInstanceLabel + `"}}`
	owner := spec.instance
	if podman {
		defaultNetwork = "private"
		strict, notice, err := podmanIsolatesStrictly(ctx, program)
		if err != nil || !strict {
			return defaultNetwork, notice, err
		}
		format += ` {{index .Options "isolate"}}`
		owner += " strict"
	}
	network = spec.network()
	existing, err := containerEngine(ctx, program, []string{"network", "inspect", "--format=" + format, network})
	if err != nil {
		return "", "", err
	}
	// The engine refuses below to create a network whose name something else
	// has, or this instance had made without strict isolation.
	if existing.Status.Success() && strings.TrimSpace(core.LossyUTF8(existing.Stdout)) == owner {
		return network, "", nil
	}
	create := []string{"network", "create", "--label=" + containerInstanceLabel + "=" + spec.instance}
	if podman {
		create = append(create, "--opt=isolate=strict")
	} else {
		// Docker applies its configured MTU and IPv6 to its default network
		// only. Without them, connections that worked there can fail on a new
		// network.
		settings, err := containerEngine(ctx, program, []string{"network", "inspect",
			`--format={{.EnableIPv6}} {{index .Options "` + dockerMTUOption + `"}}`, "bridge"})
		if err != nil {
			return "", "", err
		}
		if settings.Status.Success() {
			ipv6, mtu, _ := strings.Cut(strings.TrimSpace(core.LossyUTF8(settings.Stdout)), " ")
			if ipv6 == "true" {
				create = append(create, "--ipv6")
			}
			// Some templates print a missing option as "<no value>".
			if mtu != "" && mtu != "<no value>" {
				create = append(create, "--opt="+dockerMTUOption+"="+mtu)
			}
		}
	}
	created, err := changeContainer(ctx, program, append(create, network), nil)
	if err != nil {
		return "", "", err
	}
	if !created.Status.Success() {
		_, stderr := engineExit(&created)
		if podman {
			return defaultNetwork, l10n.F("The daemon container uses Podman's default network, where other containers can connect to it, "+
				"because Podman could not create a network for it: %s", stderr), nil
		}
		return defaultNetwork, l10n.F("The daemon container uses Docker's default network, where other containers can connect to it, "+
			"because Docker could not create a network for it: %s", stderr), nil
	}
	slog.Info("created the daemon container's network", "network", network)
	return network, "", nil
}

// podmanIsolatesStrictly is whether Podman gives the daemon container a network
// that it keeps apart from all others: rootful Podman with netavark 2.1 or
// newer. netavark 1.7 added isolate=strict, but until 2.1 it also blocked the
// container from the ports that containers on other networks publish on the
// host (netavark #709), which sessions use to reach their services. Podman
// accepts the option at `network create` whatever its netavark, and netavark
// before 1.7 fails every container that joins the network. From Podman 4.6,
// `podman info` names the version as `netavark --version` prints it.
// When it is false, notice says why a rootful Podman puts the container where
// others can connect to it.
func podmanIsolatesStrictly(ctx context.Context, program string) (strict bool, notice string, err error) {
	output, err := containerEngine(ctx, program, []string{"info", "--format={{json .Host}}"})
	if err != nil {
		return false, "", err
	}
	var host struct {
		Security struct {
			Rootless *bool `json:"rootless"`
		} `json:"security"`
		NetworkBackend     string `json:"networkBackend"`
		NetworkBackendInfo struct {
			Version string `json:"version"`
		} `json:"networkBackendInfo"`
	}
	reason := ""
	if !output.Status.Success() {
		exit, stderr := engineExit(&output)
		reason = stderr
		if reason == "" {
			reason = exit
		}
	} else if err := json.Unmarshal(output.Stdout, &host); err != nil {
		reason = err.Error()
	} else if host.Security.Rootless == nil {
		reason = "missing security.rootless"
	} else if !*host.Security.Rootless && host.NetworkBackendInfo.Version == "" && host.NetworkBackend == "" {
		reason = "missing networkBackend"
	}
	if reason != "" {
		return false, l10n.F("Other containers may be able to connect to the daemon container, "+
			"because Mjolnir could not tell from `podman info` whether Podman runs rootless: %s", reason), nil
	}
	if *host.Security.Rootless {
		return false, "", nil
	}
	backend := host.NetworkBackendInfo.Version
	var major, minor int
	if _, err := fmt.Sscanf(backend, "netavark %d.%d", &major, &minor); err == nil && (major > 2 || major == 2 && minor >= 1) {
		return true, "", nil
	}
	if backend == "" {
		backend = host.NetworkBackend
	}
	return false, l10n.F("The daemon container uses Podman's default network, where other containers can connect to it, "+
		"because rootful Podman keeps networks apart only with netavark 2.1 or newer, and this one uses %s. "+
		"Use rootless Podman, or upgrade netavark.", backend), nil
}

func runContainer(ctx context.Context, program string, spec *containerSpec, network string) error {
	created, err := changeContainer(ctx, program, spec.runCommand(network), nil)
	if err != nil {
		return err
	}
	if !created.Status.Success() {
		exit, stderr := engineExit(&created)
		return l10n.Errorf("%s could not create %s (%s): %s", program, spec.name, exit, stderr)
	}
	return nil
}

// freeUnlistedName is whether it freed a name that Podman keeps for a
// container it does not list: a run that was cut off early leaves one. Without
// a listed ID, the name is all there is to remove it by, and another client may
// have given it to a new container by now. So this does not force the removal:
// the engine then refuses to remove a container that runs, and fails if there
// is nothing to remove.
func freeUnlistedName(ctx context.Context, program, name string) bool {
	_, listed, err := resolveContainerIDByName(ctx, program, name)
	if err != nil || listed {
		return false
	}
	removed, err := changeContainer(ctx, program, []string{"rm", name}, nil)
	if err != nil || !removed.Status.Success() {
		return false
	}
	slog.Warn("freed a container name that a cut-off run had left", "container", name)
	return true
}

// removeContainer removes a listed container whose work is not worth keeping.
// It takes the ID that the caller checked, because a name can move to another
// container. It passes no time limit, because Docker's rm has no such option:
// it kills at once. Podman first waits for its stop grace, up to 10 seconds, if
// the container was made without --stop-signal=KILL and still has processes.
func removeContainer(ctx context.Context, program, id string) error {
	phase, err := containerPhaseOf(ctx, program, id)
	if err != nil {
		return err
	}
	if phase == containerStopping {
		if err := finishStop(ctx, program, id); err != nil {
			return err
		}
	}
	removed, err := changeContainer(ctx, program, []string{"rm", "--force", id}, nil)
	if err != nil || removed.Status.Success() {
		return err
	}
	// Podman can report the end of an exec session as a failure although it
	// removed the container. The listing decides.
	left, err := listContainers(ctx, program, "id="+id, "{{.ID}}")
	if err != nil {
		return err
	}
	exit, stderr := engineExit(&removed)
	if strings.TrimSpace(left) != "" {
		return l10n.Errorf("%s could not remove idle daemon container (%s): %s", program, exit, stderr)
	}
	slog.Warn("removed a container although the engine reported a failure", "container", id, "status", exit, "error", stderr)
	return nil
}

// finishStop finishes a stop that was cut off. Before version 4.4, Podman's
// `rm --force` does not do that: it forgets the container while its processes
// run on. The container can also end by itself while the stop is asked for, so
// its state decides and not the answer to the stop.
func finishStop(ctx context.Context, program, id string) error {
	stopped, err := changeContainer(ctx, program, []string{"stop", id}, nil)
	if err != nil {
		return err
	}
	phase, err := containerPhaseOf(ctx, program, id)
	if err != nil {
		return err
	}
	if phase == containerRunning || phase == containerStopping {
		exit, stderr := engineExit(&stopped)
		return l10n.Errorf("%s could not stop %s (%s): %s", program, id, exit, stderr)
	}
	return nil
}

// execContainerDaemon starts a daemon process in the container's own
// filesystem (Rust `exec_daemon`). The token and the data roots are
// environment, never arguments, and the daemon's output goes to the volume's
// log.
func execContainerDaemon(ctx context.Context, program string, spec *containerSpec, id, token string, apiToken *string) error {
	script := "exec " + containerImageExecutable + " daemon-wait-exit --exit-dir " + containerVolumeMount +
		"/data/daemon-exits -- " + containerImageExecutable + " daemon-run >>\"$MJ_DAEMON_LOG\" 2>&1"
	args := []string{
		"exec",
		"--detach",
		"--workdir=" + containerVolumeMount,
		"--env=HOME=/var/lib/mjolnir/home",
		"--env=MJ_DATA_DIR=/var/lib/mjolnir/data",
		"--env=MJ_CONFIG_DIR=/var/lib/mjolnir/config",
		"--env=MJ_DAEMON_LISTEN=0.0.0.0:" + strconv.Itoa(int(containerPort)),
		// The token is copied from this process's environment;
		// `--env=NAME` keeps its value out of the engine's argument list.
		"--env=MJ_DAEMON_TOKEN",
	}
	environment := [][2]string{{"MJ_DAEMON_TOKEN", token}}
	if instance, ok := core.InstanceName(); ok {
		args = append(args, "--env=MJ_INSTANCE")
		environment = append(environment, [2]string{"MJ_INSTANCE", instance})
	}
	for _, name := range daemonTelemetryEnvironment {
		if value, ok := os.LookupEnv(name); ok {
			args = append(args, "--env="+name)
			environment = append(environment, [2]string{name, value})
		}
	}

	if apiToken != nil {
		args = append(args,
			"--env=MJ_DAEMON_API_LISTEN=0.0.0.0:"+strconv.Itoa(int(containerAPIPort)),
			"--env=MJ_DAEMON_API_TOKEN")
		environment = append(environment, [2]string{"MJ_DAEMON_API_TOKEN", *apiToken})
	}
	args = append(args,
		"--env=MJ_DAEMON_CONTAINER="+spec.name,
		"--env=MJ_DAEMON_CONTAINER_RUNTIME="+program,
		"--env=MJ_DAEMON_LOG=/var/lib/mjolnir/daemon.log",
		id,
		"sh",
		"-c",
		script,
	)
	output, err := changeContainer(ctx, program, args, environment)
	if err != nil {
		return err
	}
	if !output.Status.Success() {
		exit, stderr := engineExit(&output)
		return l10n.Errorf("%s could not start mj daemon-run in %s (%s): %s", program, spec.name, exit, stderr)
	}
	return nil
}
