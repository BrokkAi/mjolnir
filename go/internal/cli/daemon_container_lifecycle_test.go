// Port of the container_tests module of the tests in mj-cli/src/daemon.rs.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

const (
	testContainerID      = "test-container-id"
	testContainerRuntime = core.DaemonRuntimePodman
)

// fakePodmanScript is the engine stand-in: it records every call, answers
// from the state file the test writes, and refuses anything it does not
// know.
const fakePodmanScript = `
printf '%s\n' "$*" >> "$MJ_DATA_DIR/engine.calls"
state=$(cat "$MJ_DATA_DIR/engine.state")
id=test-container-id
[ ! -e "$MJ_DATA_DIR/engine.recreated" ] || id=recreated-container-id
case "$1" in
  image)
    if [ "$state" = image-hang ]; then
      echo hanging > "$MJ_DATA_DIR/engine.hanging"
      exec sleep 300
    fi
    printf 'test-image|%s\n' "$MJ_TEST_IMAGE_REVISION" ;;
  ps)
    if [ "$state" = "ps-error" ]; then
      echo 'simulated engine ps failure' >&2
      exit 125
    fi
    case "$*" in
      *--format={{.Names}}*) if [ "$state" = "inspect-error" ]; then echo predecessor; fi ;;
      *id=old-container-id*) ;;
      *id="$id"*'--format {{.State}}'*)
        case "$state" in
          inspect-error) echo 'simulated engine failure' >&2; exit 125 ;;
          stopped) echo exited ;;
          *) echo running ;;
        esac ;;
      *'name=^/?'*)
        # Podman matches names without a leading slash; require ` + "`^/?`" + ` so a
        # Docker-only ` + "`^/`" + ` filter fails the suite.
        filter=$(printf '%s\n' "$*" | sed -n 's/.*name=\^\/?\([^$]*\)\$.*/\1/p' | sed 's/\[\.\]/./g')
        [ -n "$filter" ] || exit 64
        if [ "$state" != removed ]; then printf '%s\t%s\n' "$id" "$filter"; fi ;;
      *) exit 64 ;;
    esac ;;
  inspect)
    [ "$3" = "$id" ] || exit 64
    case "$2 $state" in
      *' inspect-error') echo 'No such container (simulated engine failure)' >&2; exit 125 ;;
      '--format={{.HostConfig.Init}} legacy-'*) echo false ;;
      '--format={{.HostConfig.Init}} '*) echo true ;;
      *) exit 64 ;;
    esac ;;
  top)
    [ "$2" = "$id" ] || exit 64
    [ "$3 $4" = 'pid args' ] || exit 64
    echo 'PID COMMAND'
    case "$state" in
      legacy-*) printf '1 sleep infinity\n3 [git]\n' ;;
      *)
        echo "1 /run/podman-init -- sh -c ` + targets.KeepaliveScript + `"
        echo '2 sleep infinity' ;;
    esac
    case "$state" in
      daemon) echo '4 /opt/mjolnir/mj daemon-run' ;;
      legacy-idle) ;;
      *) printf '4 hel worker\n5 codex app-server\n' ;;
    esac ;;
  start)
    [ "$2" = 'test-container-id' ] || exit 64
    echo worker > "$MJ_DATA_DIR/engine.state" ;;
  port)
    [ -z "$3" ] || exit 64
    printf '8787/tcp -> %s\n' "$(cat "$MJ_DATA_DIR/engine.endpoint")"
    case "$state" in
      legacy-idle|legacy-workers) ;;
      *)
        api=127.0.0.1:8788
        if [ -e "$MJ_DATA_DIR/engine.api-endpoint" ]; then
          api=$(cat "$MJ_DATA_DIR/engine.api-endpoint")
        fi
        printf '8788/tcp -> %s\n' "$api" ;;
    esac ;;
  rm)
    [ "$2 $3 $state" = '--force test-container-id legacy-idle' ] || exit 64
    echo removed > "$MJ_DATA_DIR/engine.state" ;;
  run)
    [ "$state" = removed ] || exit 64
    case "$*" in
      *--publish=127.0.0.1::8787*--publish=127.0.0.1::8788*--init*--stop-signal=KILL*) ;;
      *) exit 64 ;;
    esac
    touch "$MJ_DATA_DIR/engine.recreated"
    echo idle > "$MJ_DATA_DIR/engine.state" ;;
  exec)
    if [ "$2 $3 $4" = "$id sh -c" ]; then
      proc_row() { printf '%s %s 1\n' "$1" "$3"; }
      echo 99; proc_row 99 sh R
      case "$state" in
        legacy-*) proc_row 1 sleep S; proc_row 3 git Z ;;
        *) proc_row 1 podman-init S; proc_row 2 sleep S ;;
      esac
      case "$state" in
        daemon) proc_row 4 mj S ;;
        legacy-idle) ;;
        *) proc_row 4 hel S; proc_row 5 codex S ;;
      esac
      exit
    fi
    [ "$state" != exec-hang ] || exec sleep 300
    [ "$2" = '--detach' ] || exit 64
    [ -s "$MJ_DATA_DIR/daemon-container.json" ] || exit 65
    [ ! -e "$MJ_DATA_DIR/daemon.json" ] || exit 66
    printf '%s' "$MJ_DAEMON_TOKEN" > "$MJ_DATA_DIR/exec.token"
    printf '%s' "$MJ_DAEMON_API_TOKEN" > "$MJ_DATA_DIR/exec.api-token"
    echo daemon > "$MJ_DATA_DIR/engine.state" ;;
  stop)
    [ "$2" = 'test-container-id' ] || exit 64
    echo stopped > "$MJ_DATA_DIR/engine.state" ;;
  *) exit 64 ;;
esac
`

// fakePodman reruns the test in an isolated child whose PATH finds the
// engine stand-in first. True in the parent.
func fakePodman(t *testing.T, child string) bool {
	t.Helper()
	return rerunInIsolatedChildWith(t, child, func(command *exec.Cmd, directory string) {
		tools := filepath.Join(directory, "bin")
		if err := os.Mkdir(tools, 0o755); err != nil {
			t.Fatalf("create the fake engine directory: %v", err)
		}
		core.InstallFakeCommand(tools, "podman", fakePodmanScript)
		buildID := core.BuildID()
		index := strings.LastIndex(buildID, "+")
		if index < 0 {
			t.Fatalf("test build %q has no revision", buildID)
		}
		command.Env = append(command.Env,
			"PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
			"MJ_TEST_IMAGE_REVISION="+buildID[index+1:])
	})
}

func engineState(t *testing.T, state string) {
	t.Helper()
	check(t, os.WriteFile(filepath.Join(core.CurrentDataLayout().Root(), "engine.state"), []byte(state), 0o644))
}

func engineCalls() string {
	calls, err := os.ReadFile(filepath.Join(core.CurrentDataLayout().Root(), "engine.calls"))
	if err != nil {
		return ""
	}
	return string(calls)
}

func configureContainer(t *testing.T) *containerSpec {
	t.Helper()
	check(t, os.WriteFile(core.ConfigPath(), []byte("version = 1\n[daemon]\nruntime = \"podman\"\n"), 0o644))
	config, err := loadDaemonConfig(context.Background())
	check(t, err)
	placement, err := resolvePlacement(context.Background(), &config)
	check(t, err)
	container, ok := placement.(configuredPlacementContainer)
	if !ok {
		t.Fatalf("expected fake engine placement, got %#v", placement)
	}
	return container.spec
}

func testOwner(metadata *client.DaemonMetadata, containerID, name string) client.ContainerDaemonRecord {
	protocol := metadata.ProtocolVersion
	return client.ContainerDaemonRecord{
		Schema:          client.ContainerOwnerSchema,
		ProtocolVersion: &protocol,
		Runtime:         testContainerRuntime,
		ContainerID:     containerID,
		ContainerName:   name,
		Address:         metadata.Address,
		Token:           metadata.Token,
		StartedAt:       metadata.StartedAt,
	}
}

func setEndpoint(t *testing.T, listener net.Listener) {
	t.Helper()
	check(t, os.WriteFile(filepath.Join(core.CurrentDataLayout().Root(), "engine.endpoint"), []byte(listener.Addr().String()), 0o644))
}

// serveContainerReadiness answers one readiness probe: a Ping carrying the
// owner record's token and the Identity request after it. It returns the
// connection, still open, or nil after a failure reported with t.Errorf.
func serveContainerReadiness(t *testing.T, listener net.Listener, identity client.DaemonIdentity, progress ...func(string)) net.Conn {
	stage := func(name string) {
		if len(progress) > 0 {
			progress[0](name)
		}
	}
	read := func(stream net.Conn) (client.RequestEnvelope, bool) {
		request, err := client.ReadFrame[client.RequestEnvelope](stream)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				t.Errorf("read the request: %v", err)
			}
			return client.RequestEnvelope{}, false
		}
		return request, true
	}
	respond := func(stream net.Conn, request client.RequestEnvelope, result client.DaemonResult[client.DaemonReply]) {
		err := client.WriteFrame(stream, client.ResponseEnvelope{ProtocolVersion: request.ProtocolVersion, RequestID: request.RequestID, Result: result})
		if err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("write the answer: %v", err)
		}
	}
	stage("accepting connection")
	stream, err := listener.Accept()
	if err != nil {
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("accept the readiness probe: %v", err)
		}
		return nil
	}
	stage("reading ping")
	ping, ok := read(stream)
	if !ok {
		stream.Close()
		return nil
	}
	if _, isPing := ping.Action.(client.DaemonActionPing); !isPing {
		t.Errorf("expected Ping, got %#v", ping.Action)
		stream.Close()
		return nil
	}
	stage("reading owner record")
	record, err := client.ReadContainerOwner()
	if err != nil || record == nil {
		t.Errorf("read the owner record: %v, %v", record, err)
		stream.Close()
		return nil
	}
	if ping.Token != record.Token {
		t.Errorf("ping token %q is not the owner's %q", ping.Token, record.Token)
	}
	stage("answering ping")
	respond(stream, ping, client.DaemonOk[client.DaemonReply](client.DaemonReplyPong{}))
	stage("reading identity request")
	request, ok := read(stream)
	if !ok {
		stream.Close()
		return nil
	}
	if _, isIdentity := request.Action.(client.DaemonActionIdentity); !isIdentity {
		t.Errorf("expected Identity, got %#v", request.Action)
		stream.Close()
		return nil
	}
	stage("answering identity request")
	respond(stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentity{Identity: identity}))
	return stream
}

// readinessListener owns both the listener and any accepted connection so
// cleanup can unblock the peer at any point in the exchange.
type readinessListener struct {
	net.Listener
	mu     sync.Mutex
	conn   net.Conn
	closed bool
}

func (l *readinessListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		conn.Close()
		return nil, net.ErrClosed
	}
	l.conn = conn
	return conn, nil
}

func (l *readinessListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	err := l.Listener.Close()
	if l.conn != nil {
		l.conn.Close()
	}
	return err
}

func readinessPeer(t *testing.T, listener net.Listener, identity client.DaemonIdentity) func(time.Duration) {
	t.Helper()
	tracked := &readinessListener{Listener: listener}
	var stage atomic.Value
	stage.Store("starting")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if stream := serveContainerReadiness(t, tracked, identity, func(s string) { stage.Store(s) }); stream != nil {
			stream.Close()
		}
	}()
	t.Cleanup(func() { tracked.Close(); <-done })
	return func(limit time.Duration) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(limit):
			t.Fatalf("the fake daemon did not finish within %s: stage: %s; engine calls:\n%s", limit, stage.Load(), engineCalls())
		}
	}
}

func TestReadinessPeerCleansUpAfterConnectFailure(t *testing.T) {
	var address string
	t.Run("failed connect", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		address = listener.Addr().String()
		readinessPeer(t, listener, client.DaemonIdentity{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancelled connection, got %v", err)
		}
	})
	conn, err := net.Dial("tcp", address)
	if err == nil {
		conn.Close()
		t.Fatal("readiness listener survived cleanup")
	}
}

// runBeside runs peer in a goroutine and returns a wait for it, bounded by
// limit as Rust's tokio::time::timeout around join! is.
func runBeside(t *testing.T, peer func(), diagnostics ...func() string) func(limit time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		peer()
	}()
	return func(limit time.Duration) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(limit):
			if len(diagnostics) > 0 {
				t.Fatalf("the fake daemon did not finish within %s: %s", limit, diagnostics[0]())
			}
			t.Fatalf("the fake daemon did not finish within %s", limit)
		}
	}
}

func countLines(calls, prefix string) int {
	count := 0
	for _, call := range strings.Split(calls, "\n") {
		if strings.HasPrefix(call, prefix) {
			count++
		}
	}
	return count
}

// Hard-won: #1310: waited on the fake daemon before checking the connect error, which hid the real failure
func TestSinglePortContainerIsRecreatedOnlyWhenIdle(t *testing.T) {
	if fakePodman(t, "MJ_TEST_SINGLE_PORT_CONTAINER") {
		return
	}
	ctx := context.Background()
	for _, step := range []struct {
		state    string
		pending  bool
		recreate bool
	}{
		{"legacy-workers", false, false},
		{"legacy-idle", true, false},
		{"legacy-idle", false, true},
	} {
		engineState(t, step.state)
		check(t, os.WriteFile(filepath.Join(core.CurrentDataLayout().Root(), "engine.calls"), nil, 0o644))
		spec := configureContainer(t)
		listener, pendingMetadata := fakeDaemon(t, 0)
		t.Cleanup(func() { listener.Close() })
		setEndpoint(t, listener)
		if step.pending {
			record := testOwner(&pendingMetadata, testContainerID, spec.name)
			check(t, client.WriteContainerOwner(&record))
		}
		runtime := testContainerRuntime
		identity := client.DaemonIdentity{
			InstanceID:   step.state,
			BuildVersion: client.ThisBuild().Published(),
			Placement: client.DaemonPlacement{
				Kind:    client.DaemonPlacementKindContainer,
				Name:    spec.name,
				Runtime: &runtime,
			},
		}
		startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
		check(t, err)
		releaseGuard := sync.OnceFunc(startup.release)
		t.Cleanup(releaseGuard)
		wait := readinessPeer(t, listener, identity)
		// Startup invokes the engine repeatedly; bound the test with go test's
		// deadline, not a wall-clock budget shared by all those processes.
		opened, err := connectOrStartHolding(ctx, startup)
		check(t, err)
		t.Cleanup(func() { opened.Close() })
		wait(10 * time.Second)
		opened.Close()
		metadata, err := client.ReadMetadataAny()
		check(t, err)
		owner, err := client.ReadContainerOwner()
		check(t, err)
		if owner == nil || !owner.Matches(&metadata) {
			t.Fatalf("%s: owner = %+v", step.state, owner)
		}
		if step.pending && owner.Token != "lifecycle-test" {
			t.Fatalf("%s: the pending launch's token was replaced by %q", step.state, owner.Token)
		}
		calls := engineCalls()
		// The launch reads the ports, and then asks what runs in the container
		// unless a pending launch settles that it stays.
		_, launch, _ := strings.Cut(calls, "\nport ")
		launch, _, _ = strings.Cut(launch, "\nexec --detach ")
		if strings.Contains(launch, "exec test-container-id sh -c ") == step.pending {
			t.Fatalf("%s: %s", step.state, calls)
		}
		if strings.Contains(calls, "rm --force test-container-id") != step.recreate {
			t.Fatalf("%s: %s", step.state, calls)
		}
		if strings.Contains(calls, "stop test-container-id") {
			t.Fatalf("%s: %s", step.state, calls)
		}
		wantID := testContainerID
		if step.recreate {
			wantID = "recreated-container-id"
		}
		if owner.ContainerID != wantID {
			t.Fatalf("%s: container id %q, want %q", step.state, owner.ContainerID, wantID)
		}
		if strings.Contains(calls, "--env=MJ_DAEMON_API_LISTEN=0.0.0.0:8788") != step.recreate {
			t.Fatalf("%s: %s", step.state, calls)
		}
		if strings.Contains(calls, "--env=MJ_DAEMON_API_TOKEN") != step.recreate {
			t.Fatalf("%s: %s", step.state, calls)
		}
		endpoint, err := client.ReadAPIEndpoint()
		check(t, err)
		if step.recreate {
			if endpoint == nil || endpoint.InstanceID != step.state {
				t.Fatalf("%s: api endpoint = %+v", step.state, endpoint)
			}
			if owner.APIAddress == nil || *owner.APIAddress != endpoint.Address {
				t.Fatalf("%s: owner api address %v, endpoint %s", step.state, owner.APIAddress, endpoint.Address)
			}
			if owner.APIToken == nil || *owner.APIToken != endpoint.Token {
				t.Fatalf("%s: owner api token %v, endpoint %q", step.state, owner.APIToken, endpoint.Token)
			}
			if !strings.Contains(calls, "recreated-container-id sh -c") {
				t.Fatalf("%s: %s", step.state, calls)
			}
		} else {
			if owner.APIAddress != nil || owner.APIToken != nil {
				t.Fatalf("%s: owner = %+v", step.state, owner)
			}
			if endpoint != nil {
				t.Fatalf("%s: api endpoint = %+v", step.state, endpoint)
			}
			if !strings.Contains(calls, "test-container-id sh -c") {
				t.Fatalf("%s: %s", step.state, calls)
			}
		}
		check(t, clearExitedDaemon(&metadata))
		releaseGuard()
		listener.Close()
	}
}

// Hard-won: #1458: stale container metadata prevented relaunch after the daemon exited.
// Hard-won: #1310: waited on the fake daemon before checking the connect error, which hid the real failure
func TestExitedContainerDaemonsRelaunchWithoutDisruptingWorkers(t *testing.T) {
	if fakePodman(t, "MJ_TEST_RELAUNCH_CONTAINER") {
		return
	}
	ctx := context.Background()
	engineState(t, "worker")
	spec := configureContainer(t)
	for _, step := range []struct{ state, oldID string }{
		{"absent", "old-container-id"},
		{"stopped", testContainerID},
		{"worker", testContainerID},
	} {
		engineState(t, step.state)
		check(t, os.WriteFile(filepath.Join(core.CurrentDataLayout().Root(), "engine.calls"), nil, 0o644))
		old, metadata := fakeDaemon(t, 0)
		t.Cleanup(func() { old.Close() })
		ready, _ := fakeDaemon(t, 0)
		t.Cleanup(func() { ready.Close() })
		api, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		t.Cleanup(func() { api.Close() })
		apiAddress := listenerAddress(api)
		check(t, os.WriteFile(filepath.Join(core.CurrentDataLayout().Root(), "engine.api-endpoint"), []byte(apiAddress.String()), 0o644))
		apiServer := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/api/v1/sessions" || request.Method != http.MethodGet {
				http.NotFound(writer, request)
				return
			}
			writer.Header().Set(server.APIVersionHeader, server.APIVersion)
			writer.WriteHeader(http.StatusUnauthorized)
		})}
		t.Cleanup(func() { _ = apiServer.Close() })
		go func() { _ = apiServer.Serve(api) }()
		old.Close()
		setEndpoint(t, ready)
		check(t, writeLauncherMetadata(&metadata))
		record := testOwner(&metadata, step.oldID, spec.name)
		check(t, client.WriteContainerOwner(&record))
		release, err := probeDaemonRelease(ctx, &metadata)
		check(t, err)
		if release.kind != daemonReleaseExited {
			t.Fatalf("%s: release = %+v", step.state, release)
		}

		startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
		check(t, err)
		releaseGuard := sync.OnceFunc(startup.release)
		t.Cleanup(releaseGuard)
		runtime := testContainerRuntime
		identity := client.DaemonIdentity{
			InstanceID:   "replacement",
			BuildVersion: client.ThisBuild().Published(),
			Placement: client.DaemonPlacement{
				Kind:    client.DaemonPlacementKindContainer,
				Name:    spec.name,
				Runtime: &runtime,
			},
		}
		wait := readinessPeer(t, ready, identity)
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		t.Cleanup(cancel)
		opened, err := connectOrStartHolding(bounded, startup)
		check(t, err)
		t.Cleanup(func() { opened.Close() })
		_, err = apiClientConnectTo(bounded, opened, &identity)
		if err == nil {
			stale := identity
			stale.InstanceID = "old"
			_, staleErr := apiClientConnectTo(bounded, opened, &stale)
			if staleErr == nil || !strings.Contains(staleErr.Error(), "restart the daemon") {
				err = fmt.Errorf("a stale identity connected directly: %v", staleErr)
			}
		}
		cancel()
		wait(10 * time.Second)
		check(t, err)
		opened.Close()
		published, err := client.ReadMetadataAny()
		check(t, err)
		owner, err := client.ReadContainerOwner()
		check(t, err)
		if published.Address != listenerAddress(ready) {
			t.Fatalf("published address = %s", published.Address)
		}
		if metadata.Token == published.Token {
			t.Fatal("the relaunch reused the exited daemon's token")
		}
		if owner == nil || !owner.Matches(&published) {
			t.Fatalf("owner = %+v", owner)
		}
		calls := engineCalls()
		if count := countLines(calls, "exec --detach"); count != 1 {
			t.Fatalf("%s", calls)
		}
		if countLines(calls, "stop ") > 0 || countLines(calls, "rm ") > 0 {
			t.Fatalf("%s", calls)
		}
		if strings.Contains(calls, "start test-container-id") != (step.state == "stopped") {
			t.Fatalf("%s", calls)
		}
		endpoint, err := client.ReadAPIEndpoint()
		check(t, err)
		if endpoint == nil || endpoint.Address != apiAddress || endpoint.InstanceID != identity.InstanceID ||
			endpoint.Pid != 0 {
			t.Fatalf("api endpoint = %+v", endpoint)
		}
		if owner.APIToken == nil || *owner.APIToken != endpoint.Token {
			t.Fatalf("owner api token = %v, endpoint token %q", owner.APIToken, endpoint.Token)
		}
		execAPIToken, err := os.ReadFile(filepath.Join(core.CurrentDataLayout().Root(), "exec.api-token"))
		check(t, err)
		if string(execAPIToken) != endpoint.Token {
			t.Fatalf("exec api token = %q", execAPIToken)
		}
		preserve := step.state == "worker"
		if preserve {
			endpoint.Token = "another-owner"
			check(t, client.WriteAPIEndpoint(endpoint))
		}
		check(t, clearExitedDaemon(&published))
		remaining, err := client.ReadAPIEndpoint()
		check(t, err)
		if (remaining != nil) != preserve {
			t.Fatalf("%s: api endpoint after clearing = %+v", step.state, remaining)
		}
		_ = apiServer.Close()
		releaseGuard()
		ready.Close()
	}
}

// Hard-won: #1568: a container's hung RPC was treated as released ownership.
func TestSilentContainerEndpointRetainsOwnershipAndBlocksRelaunch(t *testing.T) {
	if fakePodman(t, "MJ_TEST_SILENT_CONTAINER") {
		return
	}
	ctx := context.Background()
	engineState(t, "daemon")
	spec := configureContainer(t)
	listener, metadata := fakeDaemon(t, 0)
	defer listener.Close()
	check(t, writeLauncherMetadata(&metadata))
	record := testOwner(&metadata, testContainerID, spec.name)
	check(t, client.WriteContainerOwner(&record))
	release, err := probeDaemonRelease(ctx, &metadata)
	check(t, err)
	if release.kind != daemonReleaseStillOwned {
		t.Fatalf("release = %+v", release)
	}
	existing, err := decideExistingDaemon(ctx)
	check(t, err)
	if _, unanswered := existing.(existingDaemonUnanswered); !unanswered {
		t.Fatalf("existing = %#v", existing)
	}
	startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	check(t, err)
	defer startup.release()
	// The clock is read before the deadline is set, so a wait that lasts
	// until the deadline always measures at least three seconds. Read after
	// it, the measurement came out a millisecond short on a loaded runner.
	started := time.Now()
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	opened, err := connectOrStartHolding(bounded, startup)
	if err == nil {
		opened.Close()
		t.Fatal("startup used or launched a daemon beside a silent owner")
	}
	if elapsed := time.Since(started); elapsed < 3*time.Second {
		t.Fatalf("startup gave up after %s instead of waiting: %v", elapsed, err)
	}
	if strings.Contains(engineCalls(), "exec --detach") {
		t.Fatalf("%s", engineCalls())
	}
	owner, err := client.ReadContainerOwner()
	check(t, err)
	if owner == nil || !owner.Matches(&metadata) {
		t.Fatalf("owner = %+v", owner)
	}
}

// Hard-won: #1458: a failed container inspect was treated as an idle predecessor.
func TestEngineAndOwnerRecordErrorsFailClosed(t *testing.T) {
	if fakePodman(t, "MJ_TEST_CONTAINER_PROBE_FAILURE") {
		return
	}
	ctx := context.Background()
	engineState(t, "inspect-error")
	spec := configureContainer(t)
	listener, metadata := fakeDaemon(t, 0)
	listener.Close()
	check(t, writeLauncherMetadata(&metadata))
	record := testOwner(&metadata, testContainerID, spec.name)
	check(t, client.WriteContainerOwner(&record))
	release, err := probeDaemonRelease(ctx, &metadata)
	check(t, err)
	if release.kind != daemonReleaseUnknown {
		t.Fatalf("inspect error must leave ownership unknown: %+v", release)
	}
	if !strings.Contains(release.reason, "simulated engine failure") {
		t.Fatalf("%s", release.reason)
	}

	unbound := record
	unbound.Token = "unbound"
	check(t, client.WriteContainerOwner(&unbound))
	release, err = probeDaemonRelease(ctx, &metadata)
	check(t, err)
	if release.kind != daemonReleaseUnknown {
		t.Fatalf("record for another token must leave ownership unknown: %+v", release)
	}
	if !strings.Contains(release.reason, "without a matching daemon-container.json") {
		t.Fatalf("%s", release.reason)
	}

	check(t, os.WriteFile(client.ContainerOwnerPath(), []byte("{"), 0o644))
	release, err = probeDaemonRelease(ctx, &metadata)
	check(t, err)
	if release.kind != daemonReleaseUnknown {
		t.Fatalf("corrupt record must leave ownership unknown: %+v", release)
	}
	if !strings.Contains(release.reason, "parse ") {
		t.Fatalf("%s", release.reason)
	}
	check(t, os.Remove(client.MetadataPath()))
	if _, err := decideExistingDaemon(ctx); err == nil || !strings.Contains(err.Error(), "daemon-container.json") {
		t.Fatalf("startup ignored an unreadable unpublished owner: %v", err)
	}

	check(t, os.Remove(client.ContainerOwnerPath()))
	startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	check(t, err)
	defer startup.release()
	opened, err := connectOrStartHolding(ctx, startup)
	if err == nil {
		opened.Close()
		t.Fatal("startup ignored the predecessor's inspect error")
	}
	if !strings.Contains(err.Error(), "simulated engine failure") {
		t.Fatalf("unexpected error: %v", err)
	}
	calls := engineCalls()
	if countLines(calls, "rm ") > 0 || countLines(calls, "exec ") > 0 {
		t.Fatalf("%s", calls)
	}
}

// Hard-won: #1458: a launcher crash stranded an unpublished running daemon.
func TestSuccessorAdoptsAContainerAfterTheLauncherLosesItsLock(t *testing.T) {
	if fakePodman(t, "MJ_TEST_ADOPT_CONTAINER") {
		return
	}
	ctx := context.Background()
	engineState(t, "worker")
	spec := configureContainer(t)
	listener, _ := fakeDaemon(t, 0)
	defer listener.Close()
	setEndpoint(t, listener)
	lock := core.CurrentDataLayout().DaemonStartLock()
	launcher, err := acquireStartGuard(ctx, lock)
	check(t, err)
	launch, err := launchContainerDaemon(ctx, spec, nil)
	check(t, err)
	if pathExists(client.MetadataPath()) {
		t.Fatal("the launcher published before its daemon answered")
	}
	launcher.release()
	expectPending := func() {
		t.Helper()
		existing, err := decideExistingDaemon(ctx)
		check(t, err)
		pending, ok := existing.(existingDaemonPendingContainer)
		if !ok || !pending.record.Matches(&launch.metadata) {
			t.Fatalf("existing = %#v", existing)
		}
	}
	expectPending()
	if pathExists(client.MetadataPath()) {
		t.Fatal("deciding published daemon.json")
	}
	check(t, os.WriteFile(client.MetadataPath(), []byte("{"), 0o644))
	expectPending()
	contents, err := os.ReadFile(client.MetadataPath())
	check(t, err)
	if string(contents) != "{" {
		t.Fatalf("daemon.json = %q", contents)
	}
	check(t, os.Remove(client.MetadataPath()))

	identity := client.DaemonIdentity{
		InstanceID:   "adopted",
		BuildVersion: "999.0.0",
		Placement:    launch.metadata.Placement,
	}
	wait := runBeside(t, func() {
		if pathExists(client.MetadataPath()) {
			t.Errorf("daemon.json was published before the adoption answered")
		}
		if stream := serveContainerReadiness(t, listener, identity); stream != nil {
			stream.Close()
		}
		// The published record now goes back through build/placement
		// discovery.
		if stream := serveContainerReadiness(t, listener, identity); stream != nil {
			stream.Close()
		}
	})
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	opened, err := connectOrStartLocal(bounded)
	cancel()
	wait(10 * time.Second)
	check(t, err)
	opened.Close()
	published, err := client.ReadMetadataAny()
	check(t, err)
	if !sameDaemonEndpoint(&published, &launch.metadata) {
		t.Fatalf("published = %+v", published)
	}
	if published.BuildVersion != "999.0.0" {
		t.Fatalf("build = %q", published.BuildVersion)
	}
	endpoint, err := client.ReadAPIEndpoint()
	check(t, err)
	if endpoint == nil || endpoint.InstanceID != "adopted" || launch.apiAddress == nil ||
		endpoint.Address != *launch.apiAddress || launch.apiToken == nil || endpoint.Token != *launch.apiToken {
		t.Fatalf("api endpoint = %+v", endpoint)
	}
	if count := countLines(engineCalls(), "exec --detach"); count != 1 {
		t.Fatalf("%s", engineCalls())
	}
}

func TestRetryReusesCredentialsOfAnInterruptedContainerExec(t *testing.T) {
	if fakePodman(t, "MJ_TEST_RETRY_CONTAINER_EXEC") {
		return
	}
	ctx := context.Background()
	engineState(t, "worker")
	spec := configureContainer(t)
	listener, metadata := fakeDaemon(t, 0)
	defer listener.Close()
	prior := testOwner(&metadata, testContainerID, spec.name)
	priorAPIAddress := netip.MustParseAddrPort("127.0.0.1:8788")
	priorAPIToken := "prior-http-token"
	prior.APIAddress, prior.APIToken = &priorAPIAddress, &priorAPIToken
	setEndpoint(t, listener)
	check(t, client.WriteContainerOwner(&prior))
	if pathExists(client.MetadataPath()) {
		t.Fatal("daemon.json exists before any launch")
	}
	if status := probeContainerDaemon(ctx, testContainerRuntime, testContainerID); status != (containerDaemonStatus{kind: containerDaemonExited, containerRunning: true}) {
		t.Fatalf("status = %+v", status)
	}
	// Stopping an apparently exited pending launch while the container
	// still runs must keep its credentials so a delayed exec cannot become
	// orphaned or split from a retry.
	stopped, err := stopInstance(ctx, false)
	check(t, err)
	if stopped {
		t.Fatal("stopping a pending launch reported a stopped daemon")
	}
	owner, err := client.ReadContainerOwner()
	check(t, err)
	if !reflect.DeepEqual(owner, &prior) {
		t.Fatalf("owner = %+v", owner)
	}

	// Explicit --force must stop the running container to prevent a delayed
	// exec from starting after stop reports success.
	stopped, err = stopInstance(ctx, true)
	check(t, err)
	if !stopped {
		t.Fatal("a forced stop reported nothing stopped")
	}
	if !strings.Contains(engineCalls(), "stop test-container-id") {
		t.Fatalf("%s", engineCalls())
	}
	if pathExists(client.ContainerOwnerPath()) {
		t.Fatal("the owner record survived a forced stop")
	}

	// Restore the running container + pending owner for the retry check.
	engineState(t, "worker")
	check(t, client.WriteContainerOwner(&prior))

	wait := runBeside(t, func() {
		stream, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer stream.Close()
		ping, ok := readRequest(t, stream)
		if !ok {
			return
		}
		if _, isPing := ping.Action.(client.DaemonActionPing); !isPing {
			t.Errorf("expected Ping, got %#v", ping.Action)
			return
		}
		// The delayed first exec wins the store lock. Only its original
		// token authenticates, regardless of what the retry wrote.
		if ping.Token != prior.Token {
			t.Errorf("ping token = %q", ping.Token)
		}
		execToken, err := os.ReadFile(filepath.Join(core.CurrentDataLayout().Root(), "exec.token"))
		if err != nil || string(execToken) != prior.Token {
			t.Errorf("exec token = %q, %v", execToken, err)
		}
		record, err := client.ReadContainerOwner()
		if err != nil || record == nil || record.Token != prior.Token {
			t.Errorf("owner = %+v, %v", record, err)
			return
		}
		if record.APIToken == nil || *record.APIToken != *prior.APIToken {
			t.Errorf("owner api token = %v", record.APIToken)
		}
		apiToken, err := os.ReadFile(filepath.Join(core.CurrentDataLayout().Root(), "exec.api-token"))
		if err != nil || string(apiToken) != *prior.APIToken {
			t.Errorf("exec api token = %q, %v", apiToken, err)
		}
		if strings.Contains(engineCalls(), string(apiToken)) {
			t.Errorf("the api token reached the engine's arguments: %s", engineCalls())
		}
		answer(t, stream, ping, client.DaemonOk[client.DaemonReply](client.DaemonReplyPong{}))
		request, ok := readRequest(t, stream)
		if !ok {
			return
		}
		if _, isIdentity := request.Action.(client.DaemonActionIdentity); !isIdentity {
			t.Errorf("expected Identity, got %#v", request.Action)
			return
		}
		answer(t, stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentity{Identity: client.DaemonIdentity{
			InstanceID:   "retried",
			BuildVersion: client.ThisBuild().Published(),
			Placement:    metadata.Placement,
		}}))
	})
	startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	check(t, err)
	defer startup.release()
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	connected, err := connectOrStartHolding(bounded, startup)
	cancel()
	wait(10 * time.Second)
	check(t, err)
	connected.Close()
	published, err := client.ReadMetadataAny()
	check(t, err)
	if !prior.Matches(&published) {
		t.Fatalf("published = %+v", published)
	}
}

func TestFailingToRecordLegacyContainerOwnerLeavesDaemonRunning(t *testing.T) {
	if fakePodman(t, "MJ_TEST_LEGACY_OWNER_REQUIRED") {
		return
	}
	ctx := context.Background()
	engineState(t, "worker")
	spec := configureContainer(t)
	listener, metadata := fakeDaemon(t, 0)
	defer listener.Close()
	runtime := testContainerRuntime
	identity := client.DaemonIdentity{
		InstanceID:   "legacy-container",
		BuildVersion: metadata.BuildVersion,
		Placement:    client.DaemonPlacement{Kind: client.DaemonPlacementKindContainer, Name: spec.name, Runtime: &runtime},
	}
	check(t, writeLauncherMetadata(&metadata))
	engineState(t, "ps-error")
	startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	check(t, err)
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = replaceDaemon(bounded, heldStartLock(startup), &metadata, &identity.Placement, &preparedDaemonLaunch{})
	cancel()
	if err == nil || !strings.Contains(err.Error(), "simulated engine ps failure") {
		t.Fatalf("unexpected error: %v", err)
	}
	expectNoConnection(t, listener, 100*time.Millisecond)
	startup.release()

	for _, force := range []bool{false, true} {
		wait := runBeside(t, func() {
			stream, err := listener.Accept()
			if err != nil {
				t.Errorf("accept: %v", err)
				return
			}
			defer stream.Close()
			request, ok := readRequest(t, stream)
			if !ok {
				return
			}
			if _, isIdentity := request.Action.(client.DaemonActionIdentity); !isIdentity {
				t.Errorf("expected Identity, got %#v", request.Action)
				return
			}
			answer(t, stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentity{Identity: identity}))
			if read, err := stream.Read(make([]byte, 1)); read != 0 || !errors.Is(err, io.EOF) {
				t.Errorf("client sent Stop after seeding failed: %d, %v", read, err)
			}
		})
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := stopInstance(bounded, force)
		cancel()
		wait(5 * time.Second)
		if err == nil {
			t.Fatal("stop reported success without an owner record")
		}
		if !strings.Contains(err.Error(), "left running") || !strings.Contains(err.Error(), "simulated engine ps failure") {
			t.Fatalf("%v", err)
		}
	}
	current, err := client.ReadMetadataAny()
	check(t, err)
	if !sameDaemonEndpoint(&current, &metadata) {
		t.Fatalf("daemon.json = %+v", current)
	}
	if pathExists(client.ContainerOwnerPath()) {
		t.Fatal("an owner record was written")
	}
	if countLines(engineCalls(), "stop ") > 0 {
		t.Fatalf("%s", engineCalls())
	}
}

func TestForceStopRemovesUnreadableOwnerButPreservesValidOwnerOnEngineFailure(t *testing.T) {
	if fakePodman(t, "MJ_TEST_CLEAR_UNREADABLE_CONTAINER_OWNER") {
		return
	}
	t.Setenv("MJ_INSTANCE", "")
	ctx := context.Background()
	listener, metadata := fakeDaemon(t, 0)
	listener.Close()
	for _, published := range []bool{false, true} {
		check(t, os.WriteFile(client.ContainerOwnerPath(), []byte("{"), 0o644))
		if published {
			check(t, writeLauncherMetadata(&metadata))
		}
		_, discovery := decideExistingDaemon(ctx)
		if discovery == nil {
			t.Fatal("discovery accepted an unreadable owner")
		}
		_, stopped := stopInstance(ctx, false)
		for _, err := range []error{discovery, stopped} {
			if err == nil || !strings.Contains(err.Error(), "daemon-container.json") || !strings.Contains(err.Error(), "mj daemon stop --force") {
				t.Fatalf("%v", err)
			}
		}
		if pathExists(client.MetadataPath()) != published {
			t.Fatalf("daemon.json exists: %t", pathExists(client.MetadataPath()))
		}
		if !pathExists(client.ContainerOwnerPath()) {
			t.Fatal("the unreadable owner was removed without --force")
		}
		forced, err := stopInstance(ctx, true)
		check(t, err)
		if !forced {
			t.Fatal("a forced stop reported nothing stopped")
		}
		if pathExists(client.MetadataPath()) || pathExists(client.ContainerOwnerPath()) {
			t.Fatal("a forced stop left a record")
		}
		existing, err := decideExistingDaemon(ctx)
		check(t, err)
		if _, absent := existing.(existingDaemonAbsent); !absent {
			t.Fatalf("existing = %#v", existing)
		}
	}

	engineState(t, "ps-error")
	check(t, writeLauncherMetadata(&metadata))
	record := testOwner(&metadata, testContainerID, "daemon")
	check(t, client.WriteContainerOwner(&record))
	_, err := stopInstance(ctx, true)
	if err == nil || !strings.Contains(err.Error(), "simulated engine ps failure") {
		t.Fatalf("unexpected error: %v", err)
	}
	current, err := client.ReadMetadataAny()
	check(t, err)
	if !record.Matches(&current) {
		t.Fatalf("daemon.json = %+v", current)
	}
	owner, err := client.ReadContainerOwner()
	check(t, err)
	if !reflect.DeepEqual(owner, &record) {
		t.Fatalf("owner = %+v", owner)
	}
	if countLines(engineCalls(), "stop ") > 0 {
		t.Fatalf("%s", engineCalls())
	}
}

// Hard-won: #1568: stop treated a container's closed socket as released ownership.
func TestLegacyContainerStopRefusesSilenceAndSeedsAnAnsweringOwner(t *testing.T) {
	if fakePodman(t, "MJ_TEST_LEGACY_CONTAINER_STOP") {
		return
	}
	t.Setenv("MJ_INSTANCE", "")
	ctx := context.Background()
	listener, metadata := fakeDaemon(t, 0)
	listener.Close()
	check(t, writeLauncherMetadata(&metadata))
	_, discovery := decideExistingDaemon(ctx)
	if discovery == nil {
		t.Fatal("discovery allowed an untracked container")
	}
	_, handoff := askForHandoff(ctx, &metadata)
	_, stopped := stopInstance(ctx, false)
	for _, err := range []error{discovery, handoff, stopped} {
		if err == nil || !strings.Contains(err.Error(), "mj daemon stop --force") {
			t.Fatalf("%v", err)
		}
	}
	if !pathExists(client.MetadataPath()) {
		t.Fatal("daemon.json was removed without --force")
	}
	forced, err := stopInstance(ctx, true)
	check(t, err)
	if !forced {
		t.Fatal("a forced stop reported nothing stopped")
	}
	if pathExists(client.MetadataPath()) {
		t.Fatal("a forced stop left daemon.json")
	}

	engineState(t, "daemon")
	spec := configureContainer(t)
	listener, metadata = fakeDaemon(t, 0)
	check(t, writeLauncherMetadata(&metadata))
	runtime := testContainerRuntime
	wait := runBeside(t, func() {
		stream, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		request, ok := readRequest(t, stream)
		if !ok {
			stream.Close()
			return
		}
		if _, isIdentity := request.Action.(client.DaemonActionIdentity); !isIdentity {
			t.Errorf("expected Identity, got %#v", request.Action)
		}
		identity := client.DaemonIdentity{
			InstanceID:   "legacy-container",
			BuildVersion: metadata.BuildVersion,
			Placement:    client.DaemonPlacement{Kind: client.DaemonPlacementKindContainer, Name: spec.name, Runtime: &runtime},
		}
		answer(t, stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyIdentity{Identity: identity}))
		request, ok = readRequest(t, stream)
		if !ok {
			stream.Close()
			return
		}
		if _, isStop := request.Action.(client.DaemonActionStop); !isStop {
			t.Errorf("expected Stop, got %#v", request.Action)
		}
		record, err := client.ReadContainerOwner()
		if err != nil || record == nil || !record.Matches(&metadata) || record.ContainerID != testContainerID {
			t.Errorf("owner = %+v, %v", record, err)
		}
		answer(t, stream, request, client.DaemonOk[client.DaemonReply](client.DaemonReplyDone{}))
		stream.Close()
		listener.Close()
		// The endpoint goes away before the daemon process, as in real
		// teardown. Wait until the client observes that process.
		for !strings.Contains(engineCalls(), "top test-container-id pid args") {
			time.Sleep(10 * time.Millisecond)
		}
		if !pathExists(client.MetadataPath()) || !pathExists(client.ContainerOwnerPath()) {
			t.Errorf("the records went before the daemon process did")
		}
		engineState(t, "worker")
	})
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	forced, err = stopInstance(bounded, true)
	cancel()
	wait(10 * time.Second)
	check(t, err)
	if !forced {
		t.Fatal("the stop reported nothing stopped")
	}
	if strings.Contains(engineCalls(), "stop test-container-id") {
		t.Fatalf("%s", engineCalls())
	}
	if pathExists(client.MetadataPath()) || pathExists(client.ContainerOwnerPath()) {
		t.Fatal("the stop left a record")
	}
}

// awaitHangingEngine waits until the engine stand-in is in a call that does not
// return.
func awaitHangingEngine(t *testing.T) {
	t.Helper()
	path := filepath.Join(core.CurrentDataLayout().Root(), "engine.hanging")
	for deadline := time.Now().Add(10 * time.Second); !pathExists(path); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the engine was not asked for the image: %s", engineCalls())
		}
	}
}

// Quitting the dashboard waits for critical operations, and engine calls have
// no deadline, so only cancellation ends a move whose engine hangs.
func TestQuittingCancelsADaemonMoveWhoseEngineHangs(t *testing.T) {
	if fakePodman(t, "MJ_TEST_CANCEL_DAEMON_MOVE") {
		return
	}
	engineState(t, "worker")
	configureContainer(t)
	engineState(t, "image-hang")
	tracker, _ := client.NewCriticalOperationTracker()
	updates := async.NewUnbounded[dashboardIoUpdate]()
	spawnDaemonPlacement(&dashboardContext{
		dashboard:          tui.NewDashboardState(core.Config{}, core.NewStateState(), nil),
		dashboardIoTx:      updates,
		criticalOperations: tracker,
	})
	awaitHangingEngine(t)
	if blockers := tracker.Blockers(); len(blockers) != 1 {
		t.Fatalf("blockers = %q", blockers)
	}
	tracker.CancelAll()
	bounded, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	update, ok := updates.Recv(bounded)
	if moved, isMove := update.(dashboardIoUpdateDaemonRestarted); !ok || !isMove || !errors.Is(moved.err, errDaemonRestartCancelled) {
		t.Fatalf("update = %#v, %t", update, ok)
	}
	for len(tracker.Blockers()) > 0 {
		if bounded.Err() != nil {
			t.Fatalf("quit still waits for %q", tracker.Blockers())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A cancelled placement check must not pass for "the running daemon is where
// Settings say".
func TestCancellingThePlacementCheckOfARunningDaemonIsNotAnAnswer(t *testing.T) {
	if fakePodman(t, "MJ_TEST_CANCEL_PLACEMENT_CHECK") {
		return
	}
	engineState(t, "worker")
	spec := configureContainer(t)
	engineState(t, "image-hang")
	listener, metadata := fakeDaemon(t, 0)
	defer listener.Close()
	owner := testOwner(&metadata, testContainerID, spec.name)
	check(t, client.WriteContainerOwner(&owner))
	writeMetadata(t, &metadata)
	runtime := testContainerRuntime
	wait := runBeside(t, func() {
		stream := serveContainerReadiness(t, listener, client.DaemonIdentity{
			InstanceID:   "running",
			BuildVersion: metadata.BuildVersion,
			Placement:    client.DaemonPlacement{Kind: client.DaemonPlacementKindContainer, Name: spec.name, Runtime: &runtime},
		})
		if stream != nil {
			stream.Close()
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type decision struct {
		existing existingDaemon
		err      error
	}
	decided := make(chan decision, 1)
	go func() {
		existing, err := decideExistingDaemon(ctx)
		decided <- decision{existing, err}
	}()
	awaitHangingEngine(t)
	wait(10 * time.Second)
	cancel()
	select {
	case got := <-decided:
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("decision = %#v, %v", got.existing, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelling did not end the placement check")
	}
}

// The client holds the startup lock while it reads the log of a failed launch,
// so an engine that hangs then must not keep the failure from being reported.
func TestAFailedLaunchIsReportedWhenTheEngineHangsOnItsLog(t *testing.T) {
	if fakePodman(t, "MJ_TEST_HUNG_LAUNCH_LOG") {
		return
	}
	engineState(t, "exec-hang")
	launched := &launchedDaemon{container: &containerLaunch{
		runtime: testContainerRuntime, containerID: testContainerID, containerName: "daemon",
	}}
	reported := make(chan error, 1)
	go func() {
		path, output := launched.outputSinceLaunch(context.Background(), "")
		reported <- launched.failure("the launch failed", output, path)
	}()
	select {
	case err := <-reported:
		if !strings.Contains(err.Error(), "the launch failed; it reported:\ncould not read daemon logs: ") {
			t.Fatalf("failure = %v", err)
		}
	case <-time.After(startNoticeDelay + 20*time.Second):
		t.Fatal("the launch failure was never reported")
	}
}

// listenerAddress is the address a test listener serves.
func listenerAddress(listener net.Listener) netip.AddrPort {
	return netip.MustParseAddrPort(listener.Addr().String())
}

// expectNoConnection is Rust's `timeout(limit, listener.accept()).is_err()`:
// nothing connects within limit.
func expectNoConnection(t *testing.T, listener net.Listener, limit time.Duration) {
	t.Helper()
	tcp, ok := listener.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener %T has no deadline", listener)
	}
	check(t, tcp.SetDeadline(time.Now().Add(limit)))
	defer func() { check(t, tcp.SetDeadline(time.Time{})) }()
	connection, err := tcp.Accept()
	if err == nil {
		connection.Close()
		t.Fatal("a connection arrived")
	}
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("accept failed: %v", err)
	}
}

func TestContainerDaemonForwardsTelemetryEnvironment(t *testing.T) {
	directory := t.TempDir()
	capture := filepath.Join(directory, "capture")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" \"$DO_NOT_TRACK\" \"$CI\" \"$MJ_INSTANCE\" \"$MJ_TELEMETRY_DSN\" > \"$MJ_TEST_CAPTURE\"\n"
	core.InstallFakeCommand(directory, "engine", script)
	engine := filepath.Join(directory, "engine")
	if runtime.GOOS == "windows" {
		engine += ".exe"
	}
	shellCapture, err := core.POSIXShellPath(capture)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_TEST_CAPTURE", shellCapture)
	t.Setenv("DO_NOT_TRACK", "1")
	t.Setenv("CI", "true")
	t.Setenv("MJ_TELEMETRY_DSN", "https://example.invalid/1")
	t.Setenv("MJ_INSTANCE", "example")
	if err := execContainerDaemon(context.Background(), engine, &containerSpec{name: "test"}, "id", "token", nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"--env=DO_NOT_TRACK", "--env=CI", "--env=MJ_INSTANCE", "--env=MJ_TELEMETRY_DSN", "\n1\ntrue\nexample\nhttps://example.invalid/1\n"} {
		if !strings.Contains(string(body), value) {
			t.Fatalf("missing %q: %s", value, body)
		}
	}
	t.Setenv("MJ_INSTANCE", "")
	if err := execContainerDaemon(context.Background(), engine, &containerSpec{name: "test"}, "id", "token", nil); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "--env=MJ_INSTANCE") {
		t.Fatalf("unnamed instance forwarded: %s", body)
	}
}
