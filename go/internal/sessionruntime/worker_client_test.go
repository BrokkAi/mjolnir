// Port of mj-session-runtime/src/worker_client/tests.rs.

package sessionruntime

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// awsPushed is whether the result installed AWS credentials on the session.
func awsPushed(result *core.CredentialSyncResult, sessionID string) bool {
	for _, outcome := range result.Outcomes {
		if outcome.SessionID == sessionID && outcome.Failure == nil &&
			slices.Contains(outcome.Actions, core.CredentialSyncActionAwsCredentialsPushed) {
			return true
		}
	}
	return false
}

// directAccess is what a direct (no actor) reconciliation of one session
// borrows (Rust's `access!` macro).
func directAccess() *SessionAccess {
	return &SessionAccess{Relays: SessionRelaysDirect{}}
}

// reconcileProfileGuarded is the profile's pass without a coordinator
// (Rust's `reconcile_profile_guarded`).
func reconcileProfileGuarded(ctx context.Context, access *SessionAccess, targets []core.CredentialSyncTarget, triggeredBy *string, slopcopLogin SlopcopLoginSource) []core.CredentialSyncOutcome {
	return reconcileProfileObserved(ctx, access, passTargets{targets: targets, publication: newSyncPublication(core.TargetPublicationUnpublished(slices.Clone(targets)), nil)}, triggeredBy, slopcopLogin, syncLog{},
		NewProfileLogin(nil, &DeliveryRegistry{}), nil)
}

// reconcileProfile is what the coordinator does over time, once: the
// profile's pass, and one AWS cycle for each session with managed AWS
// credentials (Rust's `reconcile_profile`). A panic of either half is raised
// again on the caller's goroutine, where the test can see it.
func reconcileProfile(ctx context.Context, syncTargets []core.CredentialSyncTarget, triggeredBy *string) []core.CredentialSyncOutcome {
	access := directAccess()
	var login []core.CredentialSyncOutcome
	type cycle struct {
		sessionID string
		result    async.Result[*SessionSync]
	}
	var cycles []cycle
	var panicked any
	var mu sync.Mutex
	var running sync.WaitGroup
	guard := func() {
		if recovered := recover(); recovered != nil {
			mu.Lock()
			panicked = recovered
			mu.Unlock()
		}
		running.Done()
	}
	running.Add(1)
	go func() {
		defer guard()
		login = reconcileProfileGuarded(ctx, access, syncTargets, triggeredBy, unknownSlopcopLogin)
	}()
	for index := range syncTargets {
		if syncTargets[index].AwsCredentials == nil {
			continue
		}
		target := &syncTargets[index]
		running.Add(1)
		go func() {
			defer guard()
			sessionID, result := AwsCycle(ctx, access, target, DefaultAwsCycleOptions())
			mu.Lock()
			cycles = append(cycles, cycle{sessionID: sessionID, result: result})
			mu.Unlock()
		}()
	}
	running.Wait()
	if panicked != nil {
		panic(panicked)
	}
	outcomes := map[string]*core.CredentialSyncOutcome{}
	for index := range login {
		outcomes[login[index].SessionID] = &login[index]
	}
	slices.SortFunc(cycles, func(a, b cycle) int { return strings.Compare(a.sessionID, b.sessionID) })
	for _, cycle := range cycles {
		mergeAwsCycle(outcomes, cycle.sessionID, cycle.result)
	}
	return outcomesInOrder(outcomes)
}

func TestRelayDecoderPreservesExplicitDesynchronization(t *testing.T) {
	response := core.RelayResponseEnvelope{
		RequestID:       "relay-1",
		ProtocolVersion: core.RelayProtocolVersion,
		Body: core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:      core.RelayErrorCodeDesynchronized,
			Message:   "journal gap",
			Retryable: false,
			Detail:    nil,
		}},
	}
	encoded, err := core.SerdeJSON(response)
	if err != nil {
		t.Fatal(err)
	}
	_, err = DecodeRelayResponse(string(encoded), "relay-1", core.RelayProtocolVersion)
	var rejected *RelayRejected
	if !errors.As(err, &rejected) || !rejected.IsDesynchronized() {
		t.Fatalf("not a desynchronization: %v", err)
	}
}

func TestRelayDecoderRejectsCrossedRequestIds(t *testing.T) {
	response := core.RelayResponseEnvelope{
		RequestID:       "other",
		ProtocolVersion: core.RelayProtocolVersion,
		Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAcknowledged{
			ThroughOrdinal: 4,
			ThroughDigest:  strings.Repeat("a", 64),
		}},
	}
	encoded, err := core.SerdeJSON(response)
	if err != nil {
		t.Fatal(err)
	}
	_, err = DecodeRelayResponse(string(encoded), "wanted", core.RelayProtocolVersion)
	if err == nil || !strings.Contains(err.Error(), "ID mismatch") {
		t.Fatalf("crossed request ids: %v", err)
	}
}

func TestCommandSpecPreservesArgvBoundaries(t *testing.T) {
	spec := core.NewCommandSpec("ssh", []string{"host", "hel worker proxy --root '/odd path'"})
	if spec.Program != "ssh" {
		t.Fatalf("program: %q", spec.Program)
	}
	if len(spec.Args) != 2 {
		t.Fatalf("args: %v", spec.Args)
	}
	if spec.Args[1] != "hel worker proxy --root '/odd path'" {
		t.Fatalf("args[1]: %q", spec.Args[1])
	}
}

// A host at its `MaxStartups` ceiling drops the surplus connection before
// authentication. That says nothing about the worker, so connect retries
// instead of reporting a dead relay and triggering worker recovery.
//
// Hard-won: e6ed54ed: sshd refusals during startup were reported as dead workers.
func TestARelayProxyRefusedBySshdIsRetriedRatherThanReportedDead(t *testing.T) {
	backoff := 5 * time.Millisecond
	core.SetSSHRetryBackoffForTest(&backoff)
	defer core.SetSSHRetryBackoffForTest(nil)
	directory := t.TempDir()
	counter := filepath.Join(directory, "attempts")
	script := fmt.Sprintf(`
count=$(cat %[1]s 2>/dev/null || echo 0)
echo $((count + 1)) > %[1]s
if [ "$count" -eq 0 ]; then
  echo 'kex_exchange_identification: read: Connection reset by peer' >&2
  exit 255
fi
IFS= read -r hello
id=$(printf '%%s' "$hello" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"request_id":"%%s","protocol_version":1,"result":"ok","payload":{"type":"hello","data":{"negotiated":1,"relay_version":"retry-fixture","session_id":"%[2]s"}}}\n' "$id"
while IFS= read -r request; do :; done
`, core.PosixQuote(counter), SessionID)
	spec := core.NewCommandSpec("sh", []string{"-c", script}).
		WithSSHDestination("build@10.0.0.1").
		WithPurpose("refused relay fixture")

	client, err := connectWithTimeout(context.Background(), &spec, SessionID, 10*time.Second)
	if err != nil {
		t.Fatalf("a refused connection must be retried, not reported as a dead relay: %v", err)
	}
	defer client.Close()

	if client.RelayVersion() != "retry-fixture" {
		t.Fatalf("relay version: %q", client.RelayVersion())
	}
	attempts, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("the fixture records its attempts: %v", err)
	}
	if strings.TrimSpace(string(attempts)) != "2" {
		t.Fatalf("attempts: %q", attempts)
	}
}

// relayProxyRefusedOnce is a relay proxy that the SSH server turns away once,
// in the way `ssh` reports it, and then answers hello.
func relayProxyRefusedOnce(directory string, refusal string) core.CommandSpec {
	counter := filepath.Join(directory, "attempts")
	script := fmt.Sprintf(`
count=$(cat %[1]s 2>/dev/null || echo 0)
echo $((count + 1)) > %[1]s
if [ "$count" -eq 0 ]; then
  printf '%[3]s' >&2
  exit 255
fi
IFS= read -r hello
id=$(printf '%%s' "$hello" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"request_id":"%%s","protocol_version":1,"result":"ok","payload":{"type":"hello","data":{"negotiated":1,"relay_version":"retry-fixture","session_id":"%[2]s"}}}\n' "$id"
while IFS= read -r request; do :; done
`, core.PosixQuote(counter), SessionID, refusal)
	return core.NewCommandSpec("sh", []string{"-c", script}).
		WithSSHDestination("build@10.0.0.1").
		WithPurpose("refused relay fixture")
}

// globalLogInIsolatedChild runs the named test alone in a child process with
// a global log handler, so the log also has what other goroutines say, such as
// the one that reaps a dropped relay proxy. Returns the log in the child, and
// nil in the parent once the child has passed.
func globalLogInIsolatedChild(t *testing.T, test string) *core.CapturedLog {
	t.Helper()
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild(t, "worker_client::tests", test, t.TempDir(), log) {
		return nil
	}
	return log
}

// connectAndLetReapersReport connects, then gives the goroutines that reap
// dropped proxies time to report.
func connectAndLetReapersReport(spec *core.CommandSpec) (*RelayClient, error) {
	connected, err := connectWithTimeout(context.Background(), spec, SessionID, 10*time.Second)
	time.Sleep(300 * time.Millisecond)
	return connected, err
}

// R7-1: a shared SSH connection at `MaxSessions` refuses one more session
// many times while sessions start, and the retry gets in. Neither the retry,
// the proxy's own stderr, nor the reaping of the refused proxy is a warning
// then; the refusal is logged once, at debug level, by the shared refusal
// routine.
//
// Hard-won: 5c9afffd: successful MaxSessions retries produced four warning logs per session.
func TestARelayProxyRefusedByMaxSessionsRetriesWithoutAWarning(t *testing.T) {
	log := globalLogInIsolatedChild(t, "TestARelayProxyRefusedByMaxSessionsRetriesWithoutAWarning")
	if log == nil {
		return
	}
	backoff := 5 * time.Millisecond
	core.SetSSHRetryBackoffForTest(&backoff)
	spec := relayProxyRefusedOnce(t.TempDir(),
		`mux_client_request_session: session request failed: Session open refused by peer\nConnection closed by UNKNOWN port 65535\n`)
	client, err := connectAndLetReapersReport(&spec)
	if err != nil {
		t.Fatalf("the refused session is retried: %v", err)
	}
	defer client.Close()

	warnings := log.AtOrAbove(slog.LevelWarn)
	if len(warnings) != 0 {
		t.Fatalf("no warning expected: %#v", warnings)
	}
	var retries []string
	for _, text := range log.At(slog.LevelDebug) {
		if strings.Contains(text, "(MaxSessions); retrying") {
			retries = append(retries, text)
		}
	}
	if len(retries) != 1 {
		t.Fatalf("%#v", log.Events())
	}
	if !strings.Contains(retries[0], "Session open refused by peer") {
		t.Fatalf("the retry keeps what ssh said: %s", retries[0])
	}
}

// A connection dropped before authentication is answered by a later attempt,
// so its retry is debug-level like a MaxSessions refusal. A drop that lasts
// is reported once, as a warning, when the retries give up.
func TestARelayProxyDroppedBeforeAuthenticationRetriesWithoutAWarning(t *testing.T) {
	log := globalLogInIsolatedChild(t, "TestARelayProxyDroppedBeforeAuthenticationRetriesWithoutAWarning")
	if log == nil {
		return
	}
	backoff := 5 * time.Millisecond
	core.SetSSHRetryBackoffForTest(&backoff)
	spec := relayProxyRefusedOnce(t.TempDir(),
		`kex_exchange_identification: read: Connection reset by peer\n`)
	client, err := connectAndLetReapersReport(&spec)
	if err != nil {
		t.Fatalf("the dropped connection is retried: %v", err)
	}
	defer client.Close()

	warnings := log.AtOrAbove(slog.LevelWarn)
	if len(warnings) != 0 {
		t.Fatalf("no warning expected: %#v", warnings)
	}
	var retries []string
	for _, text := range log.At(slog.LevelDebug) {
		if strings.Contains(text, "before authentication; retrying") {
			retries = append(retries, text)
		}
	}
	if len(retries) != 1 {
		t.Fatalf("%#v", log.Events())
	}
	if !strings.Contains(retries[0], "kex_exchange_identification") {
		t.Fatalf("the retry keeps what ssh said: %s", retries[0])
	}
}

// A proxy that fails for its own reasons is reported on the first attempt,
// keeping the existing hello error and its stderr tail.
func TestARelayProxyThatFailsForAnotherReasonIsNotRetried(t *testing.T) {
	log := globalLogInIsolatedChild(t, "TestARelayProxyThatFailsForAnotherReasonIsNotRetried")
	if log == nil {
		return
	}
	backoff := 5 * time.Millisecond
	core.SetSSHRetryBackoffForTest(&backoff)
	directory := t.TempDir()
	counter := filepath.Join(directory, "attempts")
	script := fmt.Sprintf(`
count=$(cat %[1]s 2>/dev/null || echo 0)
echo $((count + 1)) > %[1]s
# Read the hello before exiting so the fixture tests a lost response,
# rather than racing the client's write and sometimes causing a broken pipe.
IFS= read -r hello
echo 'worker socket path is too long' >&2
exit 1
`, core.PosixQuote(counter))
	spec := core.NewCommandSpec("sh", []string{"-c", script}).
		WithSSHDestination("build@10.0.0.1").
		WithPurpose("broken relay fixture")

	client, err := connectAndLetReapersReport(&spec)
	if err == nil {
		client.Close()
		t.Fatal("a proxy that exits 1 is a real failure")
	}
	// The lifecycle/actor caller reports the failure, without a duplicate here.
	if warnings := log.AtOrAbove(slog.LevelWarn); len(warnings) != 0 {
		t.Fatalf("%#v", warnings)
	}
	var failed []string
	for _, event := range log.At(slog.LevelDebug) {
		if strings.Contains(event, "relay request failed") {
			failed = append(failed, event)
		}
	}
	if len(failed) != 1 {
		t.Fatalf("%#v", failed)
	}
	if !strings.Contains(failed[0], "worker socket path is too long") || !strings.Contains(failed[0], "relay proxy disconnected during hello") {
		t.Fatalf("%s", failed[0])
	}

	reported := err.Error()
	if !strings.Contains(reported, "relay proxy disconnected during hello") {
		t.Fatalf("unexpected error: %s", reported)
	}
	if !strings.Contains(reported, "worker socket path is too long") {
		t.Fatalf("the stderr tail must survive: %s", reported)
	}
	attempts, readErr := os.ReadFile(counter)
	if readErr != nil {
		t.Fatalf("the fixture records its attempts: %v", readErr)
	}
	if strings.TrimSpace(string(attempts)) != "1" {
		t.Fatalf("attempts: %q", attempts)
	}
}

// workerSocketMissingText is what the worker's relay proxy prints, after its own
// log line, when the worker has not bound its control socket yet.
const workerSocketMissingText = `Error: connect worker socket /w/control.sock\n\nCaused by:\n    0: connect unix socket /w/control.sock\n    1: No such file or directory (os error 2)\n`

// workerBindsAfterScript is the shell script of a relay proxy for a worker
// that binds its control socket only after `misses` connection attempts, or
// never when misses is nil.
func workerBindsAfterScript(directory string, misses *uint32) string {
	counter := filepath.Join(directory, "attempts")
	limit := uint64(^uint32(0))
	if misses != nil {
		limit = uint64(*misses)
	}
	return fmt.Sprintf(`
count=$(cat %[1]s 2>/dev/null || echo 0)
echo $((count + 1)) > %[1]s
if [ "$count" -lt %[2]d ]; then
  printf '%[3]s' >&2
  exit 1
fi
IFS= read -r hello
id=$(printf '%%s' "$hello" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"request_id":"%%s","protocol_version":1,"result":"ok","payload":{"type":"hello","data":{"negotiated":1,"relay_version":"retry-fixture","session_id":"%[4]s"}}}\n' "$id"
while IFS= read -r request; do :; done
`, core.PosixQuote(counter), limit, workerSocketMissingText, SessionID)
}

// relayProxyBeforeTheWorkerBinds is a local relay proxy for a worker that
// binds its control socket only after `misses` connection attempts, or never
// when misses is nil.
func relayProxyBeforeTheWorkerBinds(directory string, misses *uint32) core.CommandSpec {
	return core.NewCommandSpec("sh", []string{"-c", workerBindsAfterScript(directory, misses)}).
		WithPurpose("starting worker relay fixture")
}

func relayProxyAttempts(t *testing.T, directory string) uint32 {
	t.Helper()
	attempts, err := os.ReadFile(filepath.Join(directory, "attempts"))
	if err != nil {
		t.Fatalf("the fixture records its attempts: %v", err)
	}
	count, err := strconv.ParseUint(strings.TrimSpace(string(attempts)), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	return uint32(count)
}

func misses(count uint32) *uint32 { return &count }

// R9-2: the daemon connects to a local worker about 34 ms after starting it,
// before the worker has bound its control socket. Every start logged two
// warnings for that ("relay request failed ... No such file or directory" and
// "dropped relay proxy exited unsuccessfully") though every session started
// normally. A socket that appears within the retry budget is a routine retry,
// logged at debug level, and the exit of each proxy that found no socket is
// not reported again when that proxy is reaped.
//
// Hard-won: b52a038c: normal worker starts logged two warnings before the socket appeared.
func TestAWorkerSocketThatAppearsWithinTheRetryBudgetIsNotAWarning(t *testing.T) {
	log := globalLogInIsolatedChild(t, "TestAWorkerSocketThatAppearsWithinTheRetryBudgetIsNotAWarning")
	if log == nil {
		return
	}
	directory := t.TempDir()
	spec := relayProxyBeforeTheWorkerBinds(directory, misses(2))
	// Hard-won: 583e6ea48: a stale socket after park returns ECONNREFUSED until the new worker binds.
	for index, argument := range spec.Args {
		spec.Args[index] = strings.ReplaceAll(argument, "No such file or directory", "Connection refused")
	}

	client, err := connectAndLetReapersReport(&spec)
	if err != nil {
		t.Fatalf("the connection is retried until the worker binds its socket: %v", err)
	}
	defer client.Close()
	if client.RelayVersion() != "retry-fixture" {
		t.Fatalf("relay version: %q", client.RelayVersion())
	}
	if attempts := relayProxyAttempts(t, directory); attempts != 3 {
		t.Fatalf("attempts: %d", attempts)
	}

	if warnings := log.AtOrAbove(slog.LevelWarn); len(warnings) != 0 {
		t.Fatalf("no warning expected: %#v", warnings)
	}
	retries := 0
	for _, text := range log.At(slog.LevelDebug) {
		if strings.Contains(text, "has not bound its control socket yet") {
			retries++
		}
	}
	if retries != 2 {
		t.Fatalf("%#v", log.Events())
	}
}

// A socket still missing after the retry budget returns the dead-transport
// error to the caller that owns recovery and reachability warnings.
func TestAWorkerSocketStillMissingReturnsTheFailureToItsOwner(t *testing.T) {
	log := globalLogInIsolatedChild(t, "TestAWorkerSocketStillMissingReturnsTheFailureToItsOwner")
	if log == nil {
		return
	}
	directory := t.TempDir()
	spec := relayProxyBeforeTheWorkerBinds(directory, nil)
	client, err := connectAndLetReapersReport(&spec)
	if err == nil {
		client.Close()
		t.Fatal("a worker that never binds its socket cannot be reached")
	}
	if !RelayTransportDeadMarksFailedHandshake(err) {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), "No such file or directory") {
		t.Fatalf("%v", err)
	}
	if relayProxyAttempts(t, directory) <= 1 {
		t.Fatal("a missing socket is retried before it is reported")
	}

	if warnings := log.AtOrAbove(slog.LevelWarn); len(warnings) != 0 {
		t.Fatalf("%#v", warnings)
	}
	var still []string
	for _, event := range log.At(slog.LevelDebug) {
		if strings.Contains(event, "control socket is still missing") {
			still = append(still, event)
		}
	}
	if len(still) != 1 {
		t.Fatalf("%#v", still)
	}
	if !strings.Contains(still[0], "control socket is still missing") || !strings.Contains(still[0], "No such file or directory") {
		t.Fatalf("%s", still[0])
	}
}

// The worker has not bound its socket yet: the SSH session ran, so its shard
// accepted it, and only a refusal advances the walk. Each retry runs on the
// same shard (the same control socket) instead of visiting, and maybe opening,
// another master. The fixture is a fake `ssh` on the proxy's own `PATH`, and a
// probe lease so no master is checked or opened.
//
// Hard-won: ca6580092: a retry after a missing worker socket reused a walk that had marked its shard visited, so each retry moved to another shard.
func TestAMissingWorkerSocketRetriesOnTheSameShard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows controller shares no SSH connections (core.SshSessionsLeaseProbe), so a retry has no shard to stay on")
	}
	const child = "MJ_WORKER_SOCKET_SHARD_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("worker_client::tests", "TestAMissingWorkerSocketRetriesOnTheSameShard")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	sockets, err := os.MkdirTemp("/tmp", "mj-sockets-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockets)
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDirectory, Directory: sockets})
	defer core.SetSSHConnectionSharingForTest(nil)
	directory := t.TempDir()
	bin := filepath.Join(directory, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	used := filepath.Join(directory, "control-paths")
	fakeSSH := filepath.Join(bin, "ssh")
	body := fmt.Sprintf("#!/bin/sh\nfor arg in \"$@\"; do case \"$arg\" in ControlPath=*) echo \"$arg\" >> %s;; esac; done\n%s",
		used, workerBindsAfterScript(directory, misses(4)))
	if err := os.WriteFile(fakeSSH, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fakeSSH, 0o755); err != nil {
		t.Fatal(err)
	}
	path := bin + ":" + os.Getenv("PATH")
	target := core.SshTarget{Destination: "socket-shard-host", SSHArgs: []string{}}
	spec := core.NewCommandSpec("ssh", []string{target.Destination, "worker-proxy"}).
		SSHProbeSession(&target).
		WithPurpose("starting worker relay fixture")
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	spec.Env["PATH"] = path

	client, err := connectWithTimeout(context.Background(), &spec, SessionID, 10*time.Second)
	if err != nil {
		t.Fatalf("the connection is retried until the worker binds its socket: %v", err)
	}
	defer client.Close()

	if client.RelayVersion() != "retry-fixture" {
		t.Fatalf("relay version: %q", client.RelayVersion())
	}
	if attempts := relayProxyAttempts(t, directory); attempts != 5 {
		t.Fatalf("attempts: %d", attempts)
	}
	usedText, err := os.ReadFile(used)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(usedText), "\n"), "\n")
	distinct := map[string]struct{}{}
	for _, line := range lines {
		distinct[line] = struct{}{}
	}
	if len(lines) != 5 || len(distinct) != 1 {
		t.Fatalf("every attempt used one control socket: %s", usedText)
	}
}

// Hard-won: 0a278358: a new controller could not handshake with v1 workers after protocol 2 pinned the range.
func TestControllerAcceptsNegotiatedProtocolV1(t *testing.T) {
	script := core.PosixQuote(core.TestPython()) + fmt.Sprintf(` -c '
import json, sys
session = %q
req = json.loads(sys.stdin.readline())
assert req["request"]["method"] == "hello"
supported = req["request"]["params"]["supported"]
assert supported["min"] <= 1 <= supported["max"]
print(json.dumps({
"request_id": req["request_id"],
"protocol_version": 1,
"result": "ok",
"payload": {
    "type": "hello",
    "data": {
        "negotiated": 1,
        "relay_version": "v1-fixture",
        "session_id": session,
    },
},
}), flush=True)
sys.stdin.read()
'`, SessionID)
	spec := core.NewCommandSpec("sh", []string{"-c", script}).WithPurpose("v1 relay fixture")
	client, err := connectWithTimeout(context.Background(), &spec, SessionID, 5*time.Second)
	if err != nil {
		t.Fatalf("protocol v1 hello must be accepted: %v", err)
	}
	defer client.Close()
	if client.ProtocolVersion() != 1 {
		t.Fatalf("protocol: %d", client.ProtocolVersion())
	}
	if client.RelayVersion() != "v1-fixture" {
		t.Fatalf("relay version: %q", client.RelayVersion())
	}
}

// The build a worker reports is what decides whether it is replaced, so a
// controller has to read it from hello - and read a worker that reports none
// as exactly that, rather than failing the handshake.
func TestAHelloReportsTheWorkerBuildOrNoneFromAnOlderWorker(t *testing.T) {
	hello := func(build *string) string {
		data := `{"negotiated":1,"relay_version":"build-fixture","session_id":"%s"}`
		if build != nil {
			data = fmt.Sprintf(`{"negotiated":1,"relay_version":"build-fixture","session_id":"%%s","worker_build":"%s"}`, *build)
		}
		return fmt.Sprintf(`
IFS= read -r hello
id=$(printf '%%s' "$hello" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"request_id":"%%s","protocol_version":1,"result":"ok","payload":{"type":"hello","data":%s}}
' "$id" "$1"
while IFS= read -r request; do :; done
`, data)
	}
	long := strings.Repeat("a", 64)
	for _, reported := range []*string{nil, &long} {
		spec := core.NewCommandSpec("sh", []string{"-c", hello(reported), "hel-relay-build-fixture", SessionID}).
			WithPurpose("relay worker build fixture")
		client, err := connectWithTimeout(context.Background(), &spec, SessionID, 5*time.Second)
		if err != nil {
			t.Fatalf("hello must be accepted with and without a worker build: %v", err)
		}
		requireEqual(t, reported, client.WorkerBuild(), "worker build")
		client.Close()
	}
}

func TestDroppingAClientDeliversEofBeforeStoppingItsProxyLauncher(t *testing.T) {
	directory := t.TempDir()
	eof := filepath.Join(directory, "proxy-saw-eof")
	script := `
IFS= read -r hello
id=$(printf '%s' "$hello" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"request_id":"%s","protocol_version":1,"result":"ok","payload":{"type":"hello","data":{"negotiated":1,"relay_version":"eof-fixture","session_id":"%s"}}}\n' "$id" "$1"
if IFS= read -r _; then exit 9; fi
: > "$2"
`
	spec := core.NewCommandSpec("sh", []string{"-c", script, "hel-relay-eof-fixture", SessionID, eof}).
		WithPurpose("relay proxy EOF fixture")
	client, err := connectWithTimeout(context.Background(), &spec, SessionID, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	// Rust drops the client; Go's Close is the shutdown-safe drop, which still
	// gives the proxy a bounded chance to see stdin close.
	client.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(eof); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("proxy launcher was killed before it observed stdin EOF")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestControllerRejectsNegotiatedProtocolOutsideSupportedRange(t *testing.T) {
	futureProtocol := core.RelayProtocolVersion + 1
	script := core.PosixQuote(core.TestPython()) + fmt.Sprintf(` -c '
import json, sys
session = %[1]q
req = json.loads(sys.stdin.readline())
print(json.dumps({
"request_id": req["request_id"],
"protocol_version": %[2]d,
"result": "ok",
"payload": {
    "type": "hello",
    "data": {
        "negotiated": %[2]d,
        "relay_version": "future",
        "session_id": session,
    },
},
}), flush=True)
sys.stdin.read()
'`, SessionID, futureProtocol)
	spec := core.NewCommandSpec("sh", []string{"-c", script}).WithPurpose("future relay fixture")
	client, err := connectWithTimeout(context.Background(), &spec, SessionID, 5*time.Second)
	if err == nil {
		client.Close()
		t.Fatal("a future protocol hello must be rejected")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("negotiated unsupported protocol %d", futureProtocol)) {
		t.Fatalf("%v", err)
	}
	// The transport carried the answer perfectly well; restarting the worker
	// cannot make it speak a protocol it does not implement.
	if RelayTransportDeadMarks(err) {
		t.Fatalf("%v", err)
	}
}

// A proxy that exits without answering is the ordinary shape of a dead
// worker. Recovery hangs on this being typed rather than read.
func TestAProxyThatExitsBeforeHelloReportsADeadTransport(t *testing.T) {
	spec := core.NewCommandSpec("sh", []string{"-c", "exit 1"}).WithPurpose("exiting relay proxy")

	client, err := connectWithTimeout(context.Background(), &spec, SessionID, 5*time.Second)
	if err == nil {
		client.Close()
		t.Fatal("a proxy that exits cannot complete hello")
	}

	if !RelayTransportDeadMarks(err) {
		t.Fatalf("%v", err)
	}
	if !RelayTransportDeadMarksFailedHandshake(err) {
		t.Fatalf("%v", err)
	}
}

// The proxy explains failures the controller cannot observe itself, such as a
// worker socket path longer than `sun_path`. Logging that line is not
// enough: the error the caller reports must carry it too.
//
// Hard-won: d1744be0: long worker socket paths failed, but their stderr was missing from the launch error.
func TestAHelloFailureCarriesTheProxyStderrTail(t *testing.T) {
	const complaint = "connect worker socket /x/control.sock: path must be shorter than SUN_LEN"
	// Hard-won: 583e6ea48: embedded worker ERROR lines and backtraces were pasted into daemon warnings.
	stderr := fmt.Sprintf("2026-11-17T13:45:12Z ERROR mj_worker: worker failed\nError: %s\n\nCaused by:\n    0: connect unix socket /x/control.sock\n    1: path must be shorter than SUN_LEN", complaint)
	spec := core.NewCommandSpec("sh", []string{"-c", fmt.Sprintf("printf '%%s\\n' '%s' >&2; exit 1", stderr)}).
		WithPurpose("complaining relay proxy")

	client, err := connectWithTimeout(context.Background(), &spec, SessionID, 5*time.Second)
	if err == nil {
		client.Close()
		t.Fatal("a proxy that exits cannot complete hello")
	}

	if !strings.Contains(err.Error(), complaint) {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "ERROR mj_worker") {
		t.Fatalf("%v", err)
	}
	// Added context must not hide the classification recovery reads.
	if !RelayTransportDeadMarks(err) {
		t.Fatalf("%v", err)
	}
	if !RelayTransportDeadMarksFailedHandshake(err) {
		t.Fatalf("%v", err)
	}
}

func TestSilentProxyHandshakeHasABoundedDeadline(t *testing.T) {
	spec := core.NewCommandSpec("sh", []string{"-c", "sleep 30"}).WithPurpose("test silent relay proxy")
	started := time.Now()

	client, err := connectWithTimeout(context.Background(), &spec, SessionID, 50*time.Millisecond)
	if err == nil {
		client.Close()
		t.Fatal("silent relay must time out")
	}

	if !strings.Contains(err.Error(), "relay hello timed out") {
		t.Fatalf("%v", err)
	}
	// The launcher is still alive. A loaded target can look exactly like this
	// while starting its proxy, so worker recovery must not restart the native
	// session merely because the deadline elapsed.
	if RelayTransportDeadMarks(err) {
		t.Fatalf("%v", err)
	}
	if RelayTransportDeadMarksFailedHandshake(err) {
		t.Fatalf("%v", err)
	}
	if time.Since(started) >= 2*time.Second {
		t.Fatalf("took %v", time.Since(started))
	}
}

// stallingRelay is a relay that answers `hello` at once and then stalls,
// replying to the next request long after any controller deadline. `$1` is
// the session id.
const stallingRelay = `
IFS= read -r hello
id=$(printf '%s' "$hello" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
printf '{"request_id":"%s","protocol_version":1,"result":"ok","payload":{"type":"hello","data":{"negotiated":1,"relay_version":"stalling-fixture","session_id":"%s"}}}\n' "$id" "$1"
IFS= read -r stalled
id=$(printf '%s' "$stalled" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
sleep 5
printf '{"request_id":"%s","protocol_version":1,"result":"error","error":{"code":"internal","message":"late reply","retryable":false}}\n' "$id"
cat > /dev/null
`

func TestATimedOutCallAbandonsTheConnectionInsteadOfDesynchronizingIt(t *testing.T) {
	ctx := context.Background()
	spec := core.NewCommandSpec("sh", []string{"-c", stallingRelay, "hel-relay-fixture", SessionID}).
		WithPurpose("stalling relay fixture")
	client, err := connectWithTimeout(ctx, &spec, SessionID, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("the fixture answers hello immediately: %v", err)
	}
	defer client.Close()

	_, timedOut := client.CallWithTimeout(ctx, core.RelayRequestStatus{}, 500*time.Millisecond)
	if timedOut == nil {
		t.Fatal("the stalled status call must time out")
	}
	if !strings.Contains(timedOut.Error(), "relay status timed out") {
		t.Fatalf("%v", timedOut)
	}
	// A busy worker that misses one deadline is not a dead transport: it
	// answered the handshake, and killing it would be worse than waiting.
	if RelayTransportDeadMarks(timedOut) {
		t.Fatalf("%v", timedOut)
	}

	// The abandoned reply is still in flight. A later call must not read it as
	// its own response, so it fails at once with the real cause. The normal
	// request deadline is long enough that without this the controller would
	// block on someone else's reply.
	started := time.Now()
	_, subsequent := client.Status(ctx)
	elapsed := time.Since(started)
	if subsequent == nil || !strings.Contains(subsequent.Error(), "relay connection abandoned after status timed out") {
		t.Fatalf("%v", subsequent)
	}
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("an abandoned connection must fail fast, took %v", elapsed)
	}

	_, repeated := client.Status(ctx)
	if repeated == nil || !strings.Contains(repeated.Error(), "relay connection abandoned after status timed out") {
		t.Fatalf("the connection stays abandoned: %v", repeated)
	}
}

func TestObservationDeadlineToleratesLoadAndDistinguishesEof(t *testing.T) {
	slowReply := 25 * time.Second
	for _, test := range []struct {
		status bool
		delay  time.Duration
		reply  bool
	}{
		{true, slowReply, true},
		{false, slowReply, true},
		{false, slowReply, false},
		{false, relayObservationTimeout + time.Second, false},
	} {
		status, delay, reply := test.status, test.delay, test.reply
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			controller, workerEnd := net.Pipe()
			client := duplexRelayClient(controller, SessionID)
			peer := make(chan error, 1)
			go func() {
				defer workerEnd.Close()
				peer <- func() error {
					request, err := readRequestFrame(bufio.NewReader(workerEnd))
					if err != nil {
						return err
					}
					var payload core.RelayResponsePayload
					switch request.Request.(type) {
					case core.RelayRequestStatus:
						if !status {
							return errors.New("unexpected request: status")
						}
						snapshot := core.NewRelaySnapshot(SessionID)
						payload = core.RelayResponsePayloadStatus{State: snapshot.OperationalState()}
					case core.RelayRequestPollSubagentQueue:
						if status {
							return errors.New("unexpected request: poll_subagent_queue")
						}
						payload = core.RelayResponsePayloadSubagentQueue{Page: core.SubagentQueuePage{
							Sequence: 1, Changes: []core.SubagentQueueChange{}, HasMore: false, PeerAcceptedRequestIDs: []string{},
						}}
					default:
						return fmt.Errorf("unexpected request: %s", core.RelayRequestMethodName(request.Request))
					}
					time.Sleep(delay)
					if reply {
						return writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
							RequestID:       request.RequestID,
							ProtocolVersion: request.ProtocolVersion,
							Body:            core.RelayResponseBodyOk{Payload: payload},
						})
					}
					return nil
				}()
			}()
			start := time.Now()
			var result error
			if status {
				state, err := client.Status(ctx)
				if err == nil && state.SessionID != SessionID {
					t.Fatalf("session: %q", state.SessionID)
				}
				result = err
			} else {
				snapshot, err := client.SubagentRequests(ctx)
				if err == nil && len(*snapshot.Requests.Get()) != 0 {
					t.Fatalf("requests: %v", *snapshot.Requests.Get())
				}
				result = err
			}
			elapsed := time.Since(start)
			expected := min(delay, relayObservationTimeout)
			if elapsed < expected || elapsed >= expected+10*time.Millisecond {
				t.Fatalf("%v", elapsed)
			}
			switch {
			case reply:
				if result != nil {
					t.Fatal(result)
				}
			case delay < relayObservationTimeout:
				if result == nil || !RelayTransportDeadMarks(result) {
					t.Fatalf("%v", result)
				}
			default:
				if result == nil || RelayTransportDeadMarks(result) {
					t.Fatalf("%v", result)
				}
				_, err := client.SubagentRequests(ctx)
				if err == nil || !strings.Contains(err.Error(), "connection abandoned") {
					t.Fatalf("%v", err)
				}
				if time.Since(start) != elapsed {
					t.Fatalf("the abandoned connection waited")
				}
			}
			if err := <-peer; err != nil {
				t.Fatal(err)
			}
			client.Close()
		})
	}
}

func TestCredentialSyncPushesARefreshedGithubTokenToARunningWorker(t *testing.T) {
	ctx := context.Background()
	script := `
import base64, hashlib, json, sys
session = sys.argv[1]
for line in sys.stdin:
    request = json.loads(line)
    method = request["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {
            "negotiated": 1, "relay_version": "github-token-test", "session_id": session
        }}
    elif method == "github_token_state":
        payload = {"type": "github_token_state", "data": {"present": False, "fingerprint": ""}}
    elif method == "install_github_token":
        token = base64.b64decode(request["request"]["params"]["data"])
        payload = {"type": "github_token_state", "data": {
            "present": True, "fingerprint": hashlib.sha256(token).hexdigest()
        }}
    else:
        raise AssertionError(method)
    print(json.dumps({
        "request_id": request["request_id"], "protocol_version": 1,
        "result": "ok", "payload": payload
    }), flush=True)
`
	spec := core.NewCommandSpec(core.TestPython(), []string{"-u", "-c", script, SessionID}).
		WithPurpose("GitHub token sync test relay")
	relay, err := connectWithTimeout(ctx, &spec, SessionID, 10*time.Second)
	if err != nil {
		t.Fatalf("test worker relay connects: %v", err)
	}
	defer relay.Close()
	source := t.TempDir()
	tokenPath := filepath.Join(source, "agent-pat")
	github := core.DefaultGithubConfig()
	github.SessionTokenPath = &tokenPath
	target := core.CredentialSyncTarget{
		SessionID:          SessionID,
		ProfileID:          "codex",
		Harness:            core.HarnessKindCodex,
		ProfileHome:        "",
		SkillSources:       core.SkillSourcesForHome(""),
		AwsCredentials:     nil,
		SkipsLoginFileSync: true,
		SyncGithubToken:    true,
		Github:             github,
		SkillsScope:        core.SkillsScopeIsolated,
		Spec:               spec,
	}

	for _, token := range []string{"initial-session-pat", "rotated-session-pat"} {
		if err := os.WriteFile(tokenPath, []byte(token), 0o644); err != nil {
			t.Fatal(err)
		}
		selected, err := githubTokenOrSkip(t, ctx, target.SessionID, target.Github)
		if err != nil {
			t.Fatal(err)
		}
		if selected == nil || *selected != token {
			t.Fatalf("selected: %v", selected)
		}
		action, err := ReconcileGithubToken(ctx, relay, &target, selected)
		if err != nil {
			t.Fatal(err)
		}
		if action == nil || *action != core.CredentialSyncActionGithubTokenPushed {
			t.Fatalf("action: %v", action)
		}
	}
}

// slopcopLoginRelay plays a worker that speaks the protocol in its first
// argument and keeps the slopcop login it is sent at the path in its third.
// Any request it does not expect fails the exchange.
const slopcopLoginRelay = `
import base64, hashlib, json, os, sys
protocol, session, stored = int(sys.argv[1]), sys.argv[2], sys.argv[3]
def state():
    if not os.path.exists(stored):
        return {"present": False, "fingerprint": "", "freshness_epoch_ms": None}
    with open(stored, "rb") as copy:
        return {"present": True, "fingerprint": hashlib.sha256(copy.read()).hexdigest(), "freshness_epoch_ms": None}
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": protocol, "relay_version": "slopcop-login-fixture", "session_id": session}}
    elif method == "slopcop_login_state":
        payload = {"type": "credential_state", "data": state()}
    elif method == "install_slopcop_login":
        with open(stored, "wb") as copy:
            copy.write(base64.b64decode(req["request"]["params"]["data"]))
        payload = {"type": "credential_state", "data": state()}
    elif method == "remove_slopcop_login":
        os.remove(stored)
        payload = {"type": "credential_state", "data": state()}
    else:
        raise AssertionError(method)
    print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "ok", "payload": payload}), flush=True)
`

func TestSlopcopLoginSyncConvergesCurrentWorkersAndNeverAsksOlderOnes(t *testing.T) {
	ctx := context.Background()
	scratch := t.TempDir()
	stored := filepath.Join(scratch, "slopcop-login")
	connect := func(protocol uint32) (*RelayClient, core.CredentialSyncTarget) {
		spec := core.NewCommandSpec(core.TestPython(), []string{"-c", slopcopLoginRelay,
			strconv.FormatUint(uint64(protocol), 10), SessionID, stored}).
			WithPurpose("slopcop login sync test relay")
		target := SkillsSyncTarget(scratch)
		target.SkillsScope = core.SkillsScopeIsolated
		target.Spec = spec.Clone()
		client, err := connectWithTimeout(ctx, &spec, SessionID, 10*time.Second)
		if err != nil {
			t.Fatalf("test worker relay connects: %v", err)
		}
		t.Cleanup(client.Close)
		return client, target
	}
	slopcopURL := "https://slopcop.example"
	login, err := core.NewSlopcopLogin("first-token", &slopcopURL)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := core.NewSlopcopLogin("rotated-token", nil)
	if err != nil {
		t.Fatal(err)
	}

	// A worker from before the login requests cannot decode them, so it is
	// never sent one; it gets the login once the current worker replaces it.
	client, target := connect(core.RelaySlopcopLoginProtocol - 1)
	before := client.nextRequest
	action, err := ReconcileSlopcopLogin(ctx, client, &target, HostSlopcopLoginSignedIn{Login: login})
	if err != nil {
		t.Fatal(err)
	}
	if action != nil {
		t.Fatalf("action: %v", *action)
	}
	if client.nextRequest != before {
		t.Fatal("a request was written to a worker that predates slopcop login sync")
	}

	client, target = connect(core.RelayProtocolVersion)
	pushed := core.CredentialSyncActionSlopcopLoginPushed
	removed := core.CredentialSyncActionSlopcopLoginRemoved
	for _, test := range []struct {
		host     HostSlopcopLogin
		expected *core.CredentialSyncAction
		copy     *core.SlopcopLogin
	}{
		{HostSlopcopLoginSignedIn{Login: login}, &pushed, &login},
		{HostSlopcopLoginSignedIn{Login: login}, nil, &login},
		{HostSlopcopLoginSignedIn{Login: rotated}, &pushed, &rotated},
		// An unreadable host login is not a signed-out one.
		{HostSlopcopLoginUnknown{}, nil, &rotated},
		{HostSlopcopLoginSignedOut{}, &removed, nil},
		{HostSlopcopLoginSignedOut{}, nil, nil},
	} {
		action, err := ReconcileSlopcopLogin(ctx, client, &target, test.host)
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, test.expected, action, fmt.Sprintf("%v", test.host))
		var want []byte
		if test.copy != nil {
			want = test.copy.Encode()
		}
		got, readErr := os.ReadFile(stored)
		if readErr != nil {
			got = nil
		}
		if !slices.Equal(want, got) || (want == nil) != (got == nil) {
			t.Fatalf("%v: stored %q, want %q", test.host, got, want)
		}
	}
}

func TestAnUnsupportedMethodAnswerReadsAsMissingSyncOnlyOnOlderWorkers(t *testing.T) {
	// Workers that predate a sync method answer it with an `InvalidRequest`
	// rejection, and so does a worker's failed read. Only the protocol version
	// tells them apart (#3217).
	for _, test := range []struct {
		method    string
		knownFrom uint32
	}{
		{"skills_state", skillsSyncKnownProtocol},
		{"github_token_state", githubTokenSyncKnownProtocol},
	} {
		for _, version := range []uint32{test.knownFrom - 1, test.knownFrom, core.RelayProtocolVersion} {
			response := core.UnsupportedRelayMethodResponse("relay-1", version, test.method)
			encoded, err := core.SerdeJSON(response)
			if err != nil {
				t.Fatal(err)
			}
			_, err = DecodeRelayResponse(string(encoded), "relay-1", version)
			if err == nil {
				t.Fatalf("%s at protocol %d: no rejection", test.method, version)
			}
			relay := &RelayClient{protocolVersion: version}
			if got, want := syncMethodUnsupported(relay, test.knownFrom, err), version < test.knownFrom; got != want {
				t.Errorf("%s at protocol %d: unsupported = %v, want %v (%v)", test.method, version, got, want, err)
			}
		}
	}
}

func TestPublishingNewTargetsStartsReconciliationWithoutWaitingForTheTick(t *testing.T) {
	profile := t.TempDir()
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	coordinator.Handle.SetTargets([]core.CredentialSyncTarget{{
		SessionID:          SessionID,
		ProfileID:          "work",
		Harness:            core.HarnessKindCodex,
		ProfileHome:        profile,
		SkillSources:       core.SkillSourcesForHome(profile),
		SkipsLoginFileSync: false,
		SyncGithubToken:    false,
		Github:             core.DefaultGithubConfig(),
		SkillsScope:        core.SkillsScopeLocalhost,
		Spec:               core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
	}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, ok := coordinator.Result(ctx)
	if !ok {
		t.Fatal("target publication must not wait for the 60-second periodic tick")
	}
	if result.ProfileID != "work" {
		t.Fatalf("profile: %q", result.ProfileID)
	}
	if len(result.Outcomes) != 1 {
		t.Fatalf("outcomes: %d", len(result.Outcomes))
	}
	if result.Outcomes[0].Failure == nil {
		t.Fatal("the session's worker cannot be reached")
	}
}

func TestPublishingChangedTargetsReconcilesOnlyTheAffectedProfile(t *testing.T) {
	profile := t.TempDir()
	target := func(session string, profileID string) core.CredentialSyncTarget {
		return core.CredentialSyncTarget{
			SessionID:    session,
			ProfileID:    profileID,
			Harness:      core.HarnessKindCodex,
			ProfileHome:  profile,
			SkillSources: core.SkillSourcesForHome(profile),
			Github:       core.DefaultGithubConfig(),
			SkillsScope:  core.SkillsScopeLocalhost,
			Spec:         core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
		}
	}
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	handle := coordinator.Handle
	work := target("work-session", "work")
	other := target("other-session", "other")
	handle.SetTargets([]core.CredentialSyncTarget{work, other})
	next := func() core.CredentialSyncResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result, ok := coordinator.Result(ctx)
		if !ok {
			t.Fatal("no result within the deadline")
		}
		return result
	}
	initial := map[string]struct{}{}
	for range 2 {
		initial[next().ProfileID] = struct{}{}
	}
	requireEqual(t, map[string]struct{}{"other": {}, "work": {}}, initial, "initial profiles")

	child := target("child-session", "work")
	for _, changedSpec := range []bool{false, true} {
		if changedSpec {
			child.Spec = core.NewCommandSpec("sh", []string{"-c", "exit 2"})
		}
		// Reverse the existing targets as well: ordering isn't a change.
		handle.SetTargets([]core.CredentialSyncTarget{other, child, work})
		changed := next()
		if changed.ProfileID != "work" {
			t.Fatalf("profile: %q", changed.ProfileID)
		}
		if changed.Trigger != nil {
			t.Fatalf("trigger: %v", changed.Trigger)
		}
		if len(changed.Outcomes) != 1 {
			t.Fatalf("outcomes: %v", changed.Outcomes)
		}
		if changed.Outcomes[0].SessionID != child.SessionID {
			t.Fatalf("session: %q", changed.Outcomes[0].SessionID)
		}

		// Verify that the explicit authentication trigger still reaches the
		// untouched profile.
		handle.SyncProfileNow("other", &core.CredentialSyncCause{
			SessionID:        other.SessionID,
			Ordinal:          1,
			Reason:           core.CredentialSyncReasonAuthenticationFailure,
			LoginFingerprint: nil,
		})
		explicit := next()
		if explicit.ProfileID != "other" {
			t.Fatalf("profile: %q", explicit.ProfileID)
		}
		if explicit.Trigger == nil {
			t.Fatal("unrelated profile was reconciled")
		}
	}
}

func TestResponseFrameLimitIsEnforcedBeforeNewline(t *testing.T) {
	writer, readerEnd := net.Pipe()
	written := make(chan error, 1)
	go func() {
		_, err := writer.Write([]byte("123456789\n"))
		writer.Close()
		written <- err
	}()
	reader := bufio.NewReader(readerEnd)

	_, _, err := ReadBoundedFrameWithLimit(context.Background(), reader, 8, ExchangeKindCall)

	if writeErr := <-written; writeErr != nil {
		t.Fatal(writeErr)
	}
	if err == nil || !strings.Contains(err.Error(), "frame is too large") {
		t.Fatalf("%v", err)
	}
	// An oversized frame is a protocol violation, not a dead transport: the
	// same worker would send the same frame after a restart.
	if RelayTransportDeadMarks(err) {
		t.Fatalf("%v", err)
	}
}

func TestAHalfWrittenResponseFrameReportsADeadTransport(t *testing.T) {
	writer, readerEnd := net.Pipe()
	go func() {
		_, _ = writer.Write([]byte(`{"partial":`))
		writer.Close()
	}()
	reader := bufio.NewReader(readerEnd)

	_, _, err := ReadBoundedFrame(context.Background(), reader, ExchangeKindCall)

	if err == nil || !RelayTransportDeadMarks(err) {
		t.Fatalf("%v", err)
	}
	if RelayTransportDeadMarksFailedHandshake(err) {
		t.Fatalf("%v", err)
	}
}

func TestCatchUpPageStopsAtTheFrontierCapturedBeforeStreamGrowth(t *testing.T) {
	relay, err := worker.DurableRelayOpen(t.TempDir(), SessionID, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	for _, message := range []string{"one", "two", "arrived concurrently"} {
		if _, err := relay.RecordObservation(core.RelayObservationWarning{Message: message}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := relay.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatal(err)
	}
	previous := core.RelayCursor{Ordinal: all[0].Ordinal, Digest: all[0].Digest}
	frontier := core.RelayCursor{Ordinal: all[1].Ordinal, Digest: all[1].Digest}
	page := RelayEventPage{
		Events:         slices.Clone(all[1:]),
		ThroughOrdinal: all[2].Ordinal,
		ThroughDigest:  all[2].Digest,
	}
	clipped, err := ClipCatchUpPage(page, &previous, &frontier)
	if err != nil {
		t.Fatal(err)
	}
	if clipped.ThroughOrdinal != frontier.Ordinal {
		t.Fatalf("through ordinal: %d", clipped.ThroughOrdinal)
	}
	if clipped.ThroughDigest != frontier.Digest {
		t.Fatalf("through digest: %q", clipped.ThroughDigest)
	}
	if len(clipped.Events) != 1 {
		t.Fatalf("events: %d", len(clipped.Events))
	}
	if clipped.Events[len(clipped.Events)-1].Ordinal != 2 {
		t.Fatalf("last ordinal: %d", clipped.Events[len(clipped.Events)-1].Ordinal)
	}
}

// Every journal of up to eight events a worker can write: events with up to
// len(core.SessionModeKeys) mode restatements, and mode values stated on
// their own. Neither daemon cut may separate an event from its restatements
// (#3195), each moves at most len(core.SessionModeKeys) events, and a short
// page still advances. This includes pages ending [event, restatement,
// stated, stated] and [event, restatement, restatement, stated], which a scan
// back bounded by the number of mode keys once cut right after the event.
func TestDaemonCutsKeepEveryRestatementWithItsEvent(t *testing.T) {
	keys := len(core.SessionModeKeys)
	mode := core.RelayObservationConfigurationUpdated{Key: "mode", Value: "plan"}
	// A unit is an event with 0..keys restatements, or a stated value (-1).
	var journals func(prefix []int, length int) [][]int
	journals = func(prefix []int, length int) [][]int {
		all := [][]int{slices.Clone(prefix)}
		for unit := -1; unit <= keys; unit++ {
			size := max(unit+1, 1)
			if length+size <= 8 {
				all = append(all, journals(append(prefix, unit), length+size)...)
			}
		}
		return all
	}
	for _, units := range journals(nil, 0) {
		var events []core.RelayEvent
		// restatement[i]: events[i] belongs to the event before it.
		// open: the journal may still continue the last group.
		var restatement []bool
		open := false
		for _, unit := range units {
			add := func(observation core.RelayObservation, restates bool) {
				ordinal := uint64(len(events) + 1)
				events = append(events, core.RelayEvent{Format: core.RelayEventFormatV2, Ordinal: ordinal,
					Digest: fmt.Sprintf("%064x", ordinal), Observation: observation})
				restatement = append(restatement, restates)
			}
			if unit < 0 {
				add(mode, false)
				open = false
				continue
			}
			add(core.RelayObservationWarning{Message: "event"}, false)
			for range unit {
				add(mode, true)
			}
			open = unit < keys
		}
		name := fmt.Sprint(units)
		safe := func(cut int) bool {
			if cut == len(events) {
				return !open
			}
			return !restatement[cut]
		}
		for index := 0; index <= len(events); index++ {
			if core.RelayRestatementBoundary(events, index) && !safe(index) {
				t.Errorf("%s: a cut before %d separates an event from its restatement", name, index)
			}
		}
		// ApplyEventPage moves a transaction's end forward to the nearest
		// safe cut.
		for start := 0; start < len(events); start++ {
			end := start
			for end < len(events) && !core.RelayRestatementBoundary(events, end) {
				end++
			}
			if end-start > keys {
				t.Errorf("%s: a transaction ending at %d grew by %d events", name, start, end-start)
			}
		}
		if len(events) == 0 {
			continue
		}
		previous := core.RelayCursor{Ordinal: 0, Digest: core.RelayEventGenesisDigest}
		frontier := core.RelayCursor{Ordinal: uint64(len(events) + 1), Digest: fmt.Sprintf("%064x", len(events)+1)}
		last := events[len(events)-1]
		page, err := ClipCatchUpPage(RelayEventPage{Events: events, ThroughOrdinal: last.Ordinal, ThroughDigest: last.Digest}, &previous, &frontier)
		if err != nil {
			t.Fatal(err)
		}
		kept := len(page.Events)
		switch {
		case kept == 0 || page.ThroughOrdinal != page.Events[kept-1].Ordinal:
			t.Errorf("%s: a short page applies %d events through %d", name, kept, page.ThroughOrdinal)
		case !safe(kept) && len(units) > 1:
			// Only a page that is one group may keep a cut that is not
			// safe, so that catch-up advances.
			t.Errorf("%s: a short page cut after %d separates an event from its restatement", name, kept)
		case len(events)-kept > keys:
			t.Errorf("%s: a short page held back %d events", name, len(events)-kept)
		}
	}
}

// skipWhenUnported skips the test when the code it reaches is still a stub of
// a unit that has not landed yet (its panic starts with "unported:"). The
// skip ends by itself once that unit fills the body in.
func skipWhenUnported(t *testing.T) {
	t.Helper()
	if recovered := recover(); recovered != nil {
		if text, ok := recovered.(string); ok && strings.HasPrefix(text, "unported:") {
			t.Skipf("needs a module not yet ported: %s", text)
		}
		panic(recovered)
	}
}

// githubTokenOrSkip is GithubTokenForSession, or a skip while github_app.rs
// is not ported.
func githubTokenOrSkip(t *testing.T, ctx context.Context, sessionID string, github core.GithubConfig) (*string, error) {
	t.Helper()
	defer skipWhenUnported(t)
	return GithubTokenForSession(ctx, sessionID, github)
}

func TestMixedLocalhostAndIsolatedSessionsSyncDifferentSkillsFromOneProfile(t *testing.T) {
	home := t.TempDir()
	mustWrite(t, filepath.Join(home, "skills/review/SKILL.md"), "review")
	mustWrite(t, filepath.Join(home, "skills/mj/SKILL.md"), "old mj")

	for _, protocol := range []uint32{22, core.RelayProtocolVersion} {
		scratch := t.TempDir()
		var syncTargets []core.CredentialSyncTarget
		// Put isolated first: cache construction must not decide scope for the
		// other sessions sharing this profile.
		for index, scope := range []core.SkillsScope{core.SkillsScopeIsolated, core.SkillsScopeLocalhost} {
			target := SkillsSyncTarget(home)
			target.SessionID = fmt.Sprintf("%032x", index)
			target.SkillsScope = scope
			target.SkipsLoginFileSync = true
			target.Spec = core.NewCommandSpec(core.TestPython(), []string{
				"-c", skillsFormatRelay,
				strconv.FormatUint(uint64(protocol), 10),
				target.SessionID,
				filepath.Join(scratch, target.SessionID),
			})
			syncTargets = append(syncTargets, target)
		}
		outcomes := reconcileProfile(context.Background(), syncTargets, nil)
		if len(outcomes) != len(syncTargets) {
			t.Fatalf("outcomes: %v", outcomes)
		}
		for _, outcome := range outcomes {
			if outcome.Failure != nil {
				t.Fatalf("outcome failed: %s", *outcome.Failure)
			}
			requireEqual(t, []core.CredentialSyncAction{core.CredentialSyncActionSkillsPushed}, outcome.Actions, "actions")
		}
		for index := range syncTargets {
			target := &syncTargets[index]
			encoded, err := os.ReadFile(filepath.Join(scratch, target.SessionID))
			if err != nil {
				t.Fatal(err)
			}
			archive, err := core.DecodeSkillsArchive(encoded)
			if err != nil {
				t.Fatal(err)
			}
			format := core.SkillsArchiveFormatGzip
			if protocol == 22 {
				format = core.SkillsArchiveFormatPlain
			}
			expected, err := CanonicalSessionSkills(target, format)
			if err != nil {
				t.Fatal(err)
			}
			requireEqual(t, expected, archive, "the archive sent")
			stage := t.TempDir()
			// Sync removes an mj copy left behind by an earlier build.
			mustWrite(t, filepath.Join(stage, "skills/mj/SKILL.md"), "old mj")
			if err := core.InstallSkills(target.Harness, stage, &archive); err != nil {
				t.Fatal(err)
			}
			localhost := target.SkillsScope == core.SkillsScopeLocalhost
			if exists(filepath.Join(stage, "skills/mj/SKILL.md")) != localhost {
				t.Fatalf("protocol %d scope %v: mj skill present: %v", protocol, target.SkillsScope, !localhost)
			}
			if exists(filepath.Join(stage, "skills/mj/references/configuration.md")) != localhost {
				t.Fatalf("protocol %d scope %v: mj reference present: %v", protocol, target.SkillsScope, !localhost)
			}
			review, err := os.ReadFile(filepath.Join(stage, "skills/review/SKILL.md"))
			if err != nil {
				t.Fatal(err)
			}
			if string(review) != "review" {
				t.Fatalf("review skill: %q", review)
			}
		}
	}
}

func mustWrite(t *testing.T, path string, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A worker from before relay protocol 23 reads only the uncompressed
// `HELSKIL1` archive, whose limits count raw bytes. The controller sends it
// that format and leaves out the 2.3 MB page it could not take; a current
// worker gets a compressed archive with the page. Either way the push
// succeeds only if the worker's fingerprint of what it received matches the
// controller's.
//
// Hard-won: 29894ad9: protocol-22 workers rejected the compressed skills archive sent by newer controllers.
func TestSkillsArePushedInTheArchiveFormatTheWorkerReads(t *testing.T) {
	home := t.TempDir()
	mustWrite(t, filepath.Join(home, "skills/viz/SKILL.md"), "viz")
	mustWrite(t, filepath.Join(home, "skills/viz/demos/sunspot-pretty.html"),
		strings.Repeat("<tr><td>1749-01</td><td>96.7</td></tr>\n", 60_000))

	for _, test := range []struct {
		protocol     uint32
		magic        string
		carriesPage  bool
		protocolText string
	}{
		{22, "HELSKIL1", false, "22"},
		{core.RelayProtocolVersion, "HELSKIL2", true, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)},
	} {
		scratch := t.TempDir()
		received := filepath.Join(scratch, "received")
		target := SkillsSyncTarget(home)
		target.SkipsLoginFileSync = true
		target.Spec = core.NewCommandSpec(core.TestPython(), []string{
			"-c", skillsFormatRelay, test.protocolText, SessionID, received,
		}).WithPurpose("skills archive format fixture")

		skills := CollectCanonicalSkills(&target)
		sync, err := ReconcileSession(context.Background(), SessionRelaysDirect{}, &target, skills, GithubSyncKnown{},
			HostLogins{Slopcop: HostSlopcopLoginUnknown{}, Harness: PassLoginPerSession{}}, NewJobHold(nil, nil))
		if err != nil {
			t.Fatal(err)
		}
		if sync == nil {
			t.Fatalf("protocol %d: the session was not reached", test.protocol)
		}
		requireEqual(t, []core.CredentialSyncAction{core.CredentialSyncActionSkillsPushed}, sync.Actions,
			fmt.Sprintf("protocol %d", test.protocol))
		archive, err := os.ReadFile(received)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(archive), test.magic) {
			t.Fatalf("protocol %d: archive starts %q", test.protocol, archive[:8])
		}
		sent, err := core.DecodeSkillsArchive(archive)
		if err != nil {
			t.Fatal(err)
		}
		hasEntry := func(path string) bool {
			return slices.ContainsFunc(sent.Entries(), func(entry core.SkillsEntry) bool { return entry.Path == path })
		}
		if !hasEntry("skills/viz/SKILL.md") {
			t.Fatalf("protocol %d: no SKILL.md", test.protocol)
		}
		if hasEntry("skills/viz/demos/sunspot-pretty.html") != test.carriesPage {
			t.Fatalf("protocol %d: page carried: %v", test.protocol, !test.carriesPage)
		}
	}
}

func TestNegotiatedProtocolControlsInterruptSupportOnStatusAndAttach(t *testing.T) {
	ctx := context.Background()
	for _, protocol := range []uint32{16, 17} {
		// Existing workers omit the new controller-supplied protocol field.
		snapshot := core.NewRelaySnapshot(SessionID)
		state := snapshot.OperationalState()
		encodedState, err := core.SerdeJSON(state)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encodedState), "relay_protocol_version") {
			t.Fatalf("the state carries the protocol: %s", encodedState)
		}
		script := strings.NewReplacer("@@STATE@@", strconv.Quote(string(encodedState)), "@@PROTOCOL@@", strconv.FormatUint(uint64(protocol), 10)).Replace(`
import json, sys
state = json.loads(@@STATE@@)
protocol = @@PROTOCOL@@
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": protocol, "relay_version": "interrupt-fixture", "session_id": state["session_id"]}}
    elif method == "status":
        payload = {"type": "status", "data": state}
    elif method == "attach":
        payload = {"type": "attached", "data": {"state": state, "events": [], "through_ordinal": 0, "through_digest": state["latest_digest"]}}
    elif method == "submit":
        params = req["request"]["params"]
        assert params["command"]["type"] == "cancel_turn"
        payload = {"type": "accepted", "data": {"command_id": params["command_id"], "ordinal": 1}}
    else:
        raise AssertionError(method)
    print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "ok", "payload": payload}), flush=True)
`)
		spec := core.NewCommandSpec(core.TestPython(), []string{"-c", script}).WithPurpose("interrupt compatibility fixture")
		client, err := connectWithTimeout(ctx, &spec, SessionID, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		reported, err := client.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, &protocol, reported.RelayProtocolVersion, "status protocol")
		if reported.SupportsTargetedTurnControl() != (protocol >= 17) {
			t.Fatalf("protocol %d: targeted turn control %v", protocol, reported.SupportsTargetedTurnControl())
		}
		attachment, err := client.Attach(ctx, 0, core.RelayEventGenesisDigest)
		if err != nil {
			t.Fatal(err)
		}
		attached := attachment.State.Get()
		requireEqual(t, &protocol, attached.RelayProtocolVersion, "attach protocol")
		if attached.SupportsTargetedTurnControl() != (protocol >= 17) {
			t.Fatalf("protocol %d: attached targeted turn control %v", protocol, attached.SupportsTargetedTurnControl())
		}
		if protocol == 16 {
			// A targeted command must still be rejected rather than silently
			// losing its protection against cancelling a subsequent turn.
			_, err := client.Submit(ctx, "targeted", core.RelayCommandCancelTurnFor{ActivePromptID: "active"})
			if err == nil || !strings.Contains(err.Error(), "IncompatibleProtocol") {
				t.Fatalf("a targeted cancel on protocol 16: %v", err)
			}
		}
		ordinal, err := client.Submit(ctx, "interrupt", core.RelayCommandCancelTurn{})
		if err != nil {
			t.Fatal(err)
		}
		if ordinal != 1 {
			t.Fatalf("ordinal: %d", ordinal)
		}
		client.Close()
	}
}

// codexLogin is a ChatGPT login as Codex writes it, refreshed at refreshed.
func codexLogin(t *testing.T, refreshed string) []byte {
	t.Helper()
	encoded, err := core.SerdeJSON(map[string]any{
		"auth_mode":    "chatgpt",
		"tokens":       map[string]any{"access_token": "access-" + refreshed},
		"last_refresh": refreshed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// codexGrantLogin is codexLogin as a profile holds it, with the refresh token
// a stripped copy omits. A session that still holds one is a copy staged
// before the daemon was the only refresher.
func codexGrantLogin(t *testing.T, refreshed string) []byte {
	t.Helper()
	encoded, err := core.SerdeJSON(map[string]any{
		"auth_mode":    "chatgpt",
		"tokens":       map[string]any{"access_token": "access-" + refreshed, "refresh_token": "refresh-" + refreshed},
		"last_refresh": refreshed,
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// codexSyncTarget is a sync target for one session of the Codex profile in
// home, whose worker is credentialRelay holding a login refreshed at
// sessionRefreshed. A file the sync pushes lands at received.
func codexSyncTarget(t *testing.T, home string, sessionID string, sessionRefreshed string, received string) core.CredentialSyncTarget {
	t.Helper()
	target := core.CredentialSyncTarget{
		SessionID:    sessionID,
		ProfileID:    "codex4",
		Harness:      core.HarnessKindCodex,
		ProfileHome:  home,
		SkillSources: core.SkillSourcesForHome(home),
		Github:       core.DefaultGithubConfig(),
		SkillsScope:  core.SkillsScopeLocalhost,
		Spec:         core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
	}
	archive, err := CanonicalSessionSkills(&target, core.SkillsArchiveFormatGzip)
	if err != nil {
		t.Fatal(err)
	}
	skills := archive.State().Fingerprint
	session := core.CredentialSnapshotOf(core.HarnessKindCodex, codexLogin(t, sessionRefreshed))
	var freshness int64
	if session.FreshnessEpochMs != nil {
		freshness = *session.FreshnessEpochMs
	}
	target.Spec = core.NewCommandSpec(core.TestPython(), []string{
		"-c", credentialRelay,
		strconv.FormatUint(uint64(core.RelayProtocolVersion), 10),
		sessionID,
		session.Fingerprint,
		strconv.FormatInt(freshness, 10),
		skills,
		received,
	}).WithPurpose("credential sync fixture")
	// Staged, as launch does, under the profile the host environment names in
	// these tests.
	mustWrite(t, received+".profile", "bedrock")
	return target
}

func awsBedrockSource(bin string, extra map[string]string, role *core.AwsRoleConfig) *core.AwsCredentialSource {
	environment := map[string]string{"PATH": bin, "AWS_PROFILE": "bedrock", "MJ_TEST_AWS_HELPER": "1", "MJ_TEST_PYTHON": core.TestPython()}
	for name, value := range extra {
		environment[name] = value
	}
	return &core.AwsCredentialSource{Environment: environment, Role: role, Mints: true}
}

// waitForResult takes results until accept approves one, within the deadline.
func waitForResult(t *testing.T, coordinator *CredentialSyncCoordinator, within time.Duration, description string, accept func(core.CredentialSyncResult) bool) core.CredentialSyncResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	for {
		result, ok := coordinator.Result(ctx)
		if !ok {
			t.Fatal(description)
		}
		if accept(result) {
			return result
		}
	}
}

// Hard-won: #1385: AWS reconciliation skipped credentials, and local sessions can share the same profile.
func TestUnscopedAwsAuthWakeReexportsOnlyForTheIsolatedSession(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	bin := filepath.Join(scratch, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Recorded AWS process-format exports; the normal executor drains this
	// helper's output while the coordinator and relay run as in production.
	StandInProgram(bin, "aws", "emit(os.environ[\"MJ_AWS_EXPORT_FIXTURE\"])\n")
	sourceFile := filepath.Join(scratch, "export.json")
	localReceived := filepath.Join(scratch, "local")
	remoteReceived := filepath.Join(scratch, "remote")
	local := codexSyncTarget(t, home, "local", "2026-09-25T20:00:00Z", localReceived)
	local.SkipsLoginFileSync = true
	remote := codexSyncTarget(t, home, "remote", "2026-09-25T20:00:00Z", remoteReceived)
	remote.SkipsLoginFileSync = true
	remote.AwsCredentials = awsBedrockSource(bin, map[string]string{"MJ_AWS_EXPORT_FIXTURE": sourceFile}, nil)
	syncTargets := []core.CredentialSyncTarget{local, remote}
	writeExport := func(generation string) {
		encoded, err := core.SerdeJSON(map[string]any{
			"Version": 1, "AccessKeyId": "key-" + generation,
			"SecretAccessKey": "secret-" + generation,
			"SessionToken":    strings.Repeat("s", 70_000), "Expiration": "2099-01-01T00:00:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sourceFile, encoded, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	receivedKey := func() string {
		encoded, err := os.ReadFile(remoteReceived)
		if err != nil {
			t.Fatal(err)
		}
		var received map[string]any
		if err := json.Unmarshal(encoded, &received); err != nil {
			t.Fatal(err)
		}
		return received["AccessKeyId"].(string)
	}
	writeExport("initial")
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	handle := coordinator.Handle
	profileID := syncTargets[1].ProfileID
	handle.SetTargets(slices.Clone(syncTargets))
	waitForResult(t, coordinator, 20*time.Second, "initial export was installed", func(result core.CredentialSyncResult) bool {
		return result.Partial && awsPushed(&result, "remote")
	})
	if key := receivedKey(); key != "key-initial" {
		t.Fatalf("received key: %q", key)
	}

	writeExport("renewed")
	cause := core.CredentialSyncCause{
		SessionID:        "remote",
		Ordinal:          1,
		Reason:           core.CredentialSyncReasonAuthenticationFailure,
		LoginFingerprint: nil,
	}
	causeCopy := cause
	handle.SyncProfileNow(profileID, &causeCopy)
	triggered := waitForResult(t, coordinator, 20*time.Second, "the authentication wake reported its new export", func(result core.CredentialSyncResult) bool {
		return result.Trigger != nil
	})
	requireEqual(t, &cause, triggered.Trigger, "trigger")
	if !awsPushed(&triggered, "remote") {
		t.Fatalf("%#v", triggered)
	}
	if key := receivedKey(); key != "key-renewed" {
		t.Fatalf("received key: %q", key)
	}
	if exists(localReceived) {
		t.Fatal("the local session received credentials")
	}
}

// accessDeniedReply provides the sanitized helper refusal for the fixture to print.
func accessDeniedReply(t *testing.T, directory string) string {
	t.Helper()
	path := filepath.Join(directory, "access-denied.txt")
	if err := os.WriteFile(path, []byte("AWS refused request: AccessDenied"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// recordedAssumeRole is the recorded `sts assume-role` output, expiring far in
// the future.
func recordedAssumeRole(t *testing.T) []byte {
	t.Helper()
	var recorded map[string]any
	if err := json.Unmarshal([]byte(targets.TestFixturesAssumeRole), &recorded); err != nil {
		t.Fatal(err)
	}
	recorded["Credentials"].(map[string]any)["Expiration"] = "2099-01-01T00:00:00+00:00"
	encoded, err := core.SerdeJSON(recorded)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// A profile with a role gives each session credentials assumed for it alone;
// the host's unscoped export never reaches the session, not even when the
// role cannot be assumed.
func TestRoleScopedSessionsReceiveAssumedCredentialsAndNeverTheUnscopedExport(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	bin := filepath.Join(scratch, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(scratch, "calls")
	// The helper fixture rejects an unscoped export and returns the recorded
	// role credentials or the sanitized AccessDenied response.
	StandInProgram(bin, "aws", fmt.Sprintf("if sys.argv[1:2] == [\"configure\"]:\n"+
		"    sys.stderr.write(\"unscoped export ran\\n\")\n"+
		"    sys.exit(99)\n"+
		"note(%+q, \"x\")\n"+
		"fixture = os.environ.get(\"MJ_AWS_ASSUME_FIXTURE\", \"\")\n"+
		"if os.path.isfile(fixture):\n"+
		"    emit(fixture)\n"+
		"else:\n"+
		"    emit(%+q, sys.stderr)\n"+
		"    sys.exit(254)\n", calls, accessDeniedReply(t, bin)))
	// The recorded output, expiring far in the future so only the cache's
	// half-lifetime rule could ask for another call (it does not here).
	fixture := filepath.Join(scratch, "assumed.json")
	if err := os.WriteFile(fixture, recordedAssumeRole(t), 0o644); err != nil {
		t.Fatal(err)
	}

	source := func(fixture string) *core.AwsCredentialSource {
		role := RoleConfig()
		return awsBedrockSource(bin, map[string]string{"MJ_AWS_ASSUME_FIXTURE": fixture}, &role)
	}
	grantedReceived := filepath.Join(scratch, "granted")
	deniedReceived := filepath.Join(scratch, "denied")
	granted := codexSyncTarget(t, home, "role-granted", "2026-09-25T20:00:00Z", grantedReceived)
	granted.SkipsLoginFileSync = true
	granted.AwsCredentials = source(fixture)
	denied := codexSyncTarget(t, home, "role-denied", "2026-09-25T20:00:00Z", deniedReceived)
	denied.SkipsLoginFileSync = true
	denied.AwsCredentials = source(filepath.Join(scratch, "absent.json"))
	syncTargets := []core.CredentialSyncTarget{granted, denied}

	outcomes := reconcileProfile(context.Background(), syncTargets, nil)
	find := func(outcomes []core.CredentialSyncOutcome, sessionID string) core.CredentialSyncOutcome {
		t.Helper()
		for _, outcome := range outcomes {
			if outcome.SessionID == sessionID {
				return outcome
			}
		}
		t.Fatalf("no outcome for %s", sessionID)
		return core.CredentialSyncOutcome{}
	}
	grantedOutcome := find(outcomes, "role-granted")
	if grantedOutcome.Failure != nil {
		t.Fatalf("granted outcome failed: %s", *grantedOutcome.Failure)
	}
	requireEqual(t, []core.CredentialSyncAction{core.CredentialSyncActionAwsCredentialsPushed}, grantedOutcome.Actions, "granted actions")
	encoded, err := os.ReadFile(grantedReceived)
	if err != nil {
		t.Fatal(err)
	}
	var received map[string]any
	if err := json.Unmarshal(encoded, &received); err != nil {
		t.Fatal(err)
	}
	if received["AccessKeyId"] != "ASIAEXAMPLEEXAMPLE00" {
		t.Fatalf("access key: %v", received["AccessKeyId"])
	}
	if received["SessionToken"] != "example-session-token" {
		t.Fatalf("session token: %v", received["SessionToken"])
	}
	// The refused session reports AWS's error and receives nothing.
	deniedOutcome := find(outcomes, "role-denied")
	failure, ok := deniedOutcome.FailureText()
	if !ok {
		t.Fatal("the refused session reports no failure")
	}
	if !strings.Contains(failure, "AccessDenied") || !strings.Contains(failure, "trust policy") {
		t.Fatalf("%s", failure)
	}
	if strings.Contains(failure, "unscoped export ran") {
		t.Fatalf("%s", failure)
	}
	if exists(deniedReceived) {
		t.Fatal("the refused session received credentials")
	}

	// The next pass finds the cached credentials still fresh and installed: no
	// new assume-role call and no push. The refused session retries.
	callsBefore := countLines(t, calls)
	again := reconcileProfile(context.Background(), syncTargets, nil)
	for _, outcome := range again {
		if outcome.SessionID != "role-denied" {
			t.Fatalf("a pass without changes reported %s", outcome.SessionID)
		}
	}
	if callsAfter := countLines(t, calls); callsAfter != callsBefore+1 {
		t.Fatalf("assume-role calls: %d then %d", callsBefore, callsAfter)
	}
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimSuffix(string(contents), "\n"), "\n"))
}

func TestRoleScopedMintsForOneProfileRunTogether(t *testing.T) {
	const sessions = 4
	home := t.TempDir()
	scratch := t.TempDir()
	bin := filepath.Join(scratch, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(scratch, "started")
	// Each stand-in call announces itself and answers only once every
	// session's call has started. Run one after another, the first call waits
	// out its own bound and fails; run together, all four succeed. A call
	// announces itself by creating a file of its own: processes that append to
	// one file at the same moment overwrite each other's line on Windows, and
	// the count then never reaches four.
	StandInProgram(bin, "aws", fmt.Sprintf("directory, prefix = os.path.split(%+[1]q)\n"+
		"open(%+[1]q + \".\" + str(os.getpid()), \"w\").close()\n"+
		"tries = 0\n"+
		"while len([name for name in os.listdir(directory) if name.startswith(prefix + \".\")]) < %[2]d:\n"+
		"    tries += 1\n"+
		"    if tries > 200:\n"+
		"        sys.exit(3)\n"+
		"    time.sleep(0.05)\n"+
		"emit(os.environ[\"MJ_AWS_ASSUME_FIXTURE\"])\n", started, sessions))
	fixture := filepath.Join(scratch, "assumed.json")
	if err := os.WriteFile(fixture, recordedAssumeRole(t), 0o644); err != nil {
		t.Fatal(err)
	}
	var syncTargets []core.CredentialSyncTarget
	for index := range sessions {
		target := codexSyncTarget(t, home, fmt.Sprintf("concurrent-%d", index), "2026-09-25T20:00:00Z",
			filepath.Join(scratch, fmt.Sprintf("received-%d", index)))
		target.SkipsLoginFileSync = true
		role := RoleConfig()
		target.AwsCredentials = awsBedrockSource(bin, map[string]string{"MJ_AWS_ASSUME_FIXTURE": fixture}, &role)
		syncTargets = append(syncTargets, target)
	}

	outcomes := reconcileProfile(context.Background(), syncTargets, nil)

	if len(outcomes) != sessions {
		t.Fatalf("%#v", outcomes)
	}
	for _, outcome := range outcomes {
		if outcome.Failure != nil || !core.ValueEqual(outcome.Actions, []core.CredentialSyncAction{core.CredentialSyncActionAwsCredentialsPushed}) {
			t.Fatalf("%#v", outcomes)
		}
	}
}

func TestAFastSessionIsInstalledWhileASlowOneIsStillMinting(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	bin := filepath.Join(scratch, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// The helper fixture answers at once, except for a session that names a
	// file to wait for: its call finishes only after that file exists. The
	// test's own deadline bounds a regression that runs sessions serially.
	StandInProgram(bin, "aws", core.TestPythonGate(t)+"wait_for = os.environ.get(\"MJ_AWS_WAIT_FOR\", \"\")\n"+
		"if wait_for:\n"+
		"    wait_for_file(wait_for)\n"+
		"emit(os.environ[\"MJ_AWS_ASSUME_FIXTURE\"])\n")
	fixture := filepath.Join(scratch, "assumed.json")
	if err := os.WriteFile(fixture, recordedAssumeRole(t), 0o644); err != nil {
		t.Fatal(err)
	}
	fastReceived := filepath.Join(scratch, "fast-received")
	target := func(session string, received string, waitFor *string) core.CredentialSyncTarget {
		target := codexSyncTarget(t, home, session, "2026-09-25T20:00:00Z", received)
		target.SkipsLoginFileSync = true
		extra := map[string]string{"MJ_AWS_ASSUME_FIXTURE": fixture}
		if waitFor != nil {
			extra["MJ_AWS_WAIT_FOR"] = *waitFor
		}
		role := RoleConfig()
		target.AwsCredentials = awsBedrockSource(bin, extra, &role)
		return target
	}
	// The slow session is first in the list: a pass that waited for it, or took
	// sessions in list order, would never install the fast one first.
	syncTargets := []core.CredentialSyncTarget{
		target("slow-session", filepath.Join(scratch, "slow-received"), &fastReceived),
		target("fast-session", fastReceived, nil),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	outcomes := reconcileProfile(ctx, syncTargets, nil)
	if ctx.Err() != nil {
		t.Fatal("the fast session completed while the slow one was still minting")
	}

	if len(outcomes) != 2 {
		t.Fatalf("%#v", outcomes)
	}
	for _, outcome := range outcomes {
		if outcome.Failure != nil || !core.ValueEqual(outcome.Actions, []core.CredentialSyncAction{core.CredentialSyncActionAwsCredentialsPushed}) {
			t.Fatalf("%#v", outcomes)
		}
	}
}

// refusingAwsCli supplies a helper fixture that refuses role assumption.
func refusingAwsCli(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	StandInProgram(bin, "aws", fmt.Sprintf("emit(%+q, sys.stderr)\nsys.exit(254)\n", accessDeniedReply(t, bin)))
	return bin
}

func TestASessionHoldingTheHostsCredentialsLosesThemWhenItsNewRoleFails(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	root := t.TempDir()
	token := filepath.Join(root, "token-source")
	mustWrite(t, token, "session-pat")
	// Installed while the profile had no role: static host keys, no expiry.
	hostKeys, err := core.SerdeJSON(map[string]any{"Version": 1, "AccessKeyId": "AKIAHOSTKEY", "SecretAccessKey": "host-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "aws"), hostKeys, 0o644); err != nil {
		t.Fatal(err)
	}
	cli := refusingAwsCli(t, root)
	target := AwsSyncSession(home, root, token, cli)

	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)

	if len(outcomes) != 1 {
		t.Fatalf("%#v", outcomes)
	}
	failure, ok := outcomes[0].FailureText()
	if !ok || !strings.Contains(failure, "AccessDenied") {
		t.Fatalf("%q", failure)
	}
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("the host's credentials were left installed")
	}
}

func TestAFailingMintDoesNotStopTheSessionsOtherSyncSteps(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	root := t.TempDir()
	token := filepath.Join(root, "token-source")
	mustWrite(t, token, "rotated-session-pat")
	cli := refusingAwsCli(t, root)
	target := AwsSyncSession(home, root, token, cli)

	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)

	// The AWS failure is reported next to what the session's other steps did,
	// not instead of it...
	if len(outcomes) != 1 {
		t.Fatalf("%#v", outcomes)
	}
	if failure, _ := outcomes[0].FailureText(); !strings.Contains(failure, "AccessDenied") {
		t.Fatalf("%#v", outcomes)
	}
	if outcomes[0].Failure != nil {
		t.Fatalf("the whole sync failed: %s", *outcomes[0].Failure)
	}
	requireEqual(t, []core.CredentialSyncAction{core.CredentialSyncActionSkillsPushed, core.CredentialSyncActionGithubTokenPushed},
		outcomes[0].Actions, "actions")
	// ...so the counters and the failure list both see the session.
	result := core.CredentialSyncResult{ProfileID: "work", Outcomes: slices.Clone(outcomes)}
	if result.SkillsSessions() != 1 {
		t.Fatalf("skills sessions: %d", result.SkillsSessions())
	}
	if result.GithubTokenPushedSessions() != 1 {
		t.Fatalf("GitHub token sessions: %d", result.GithubTokenPushedSessions())
	}
	if len(result.Failures()) != 1 {
		t.Fatalf("failures: %v", result.Failures())
	}
	// ...and the GitHub token and skills still converged.
	github, err := os.ReadFile(filepath.Join(root, "github"))
	if err != nil {
		t.Fatal(err)
	}
	if string(github) != "rotated-session-pat" {
		t.Fatalf("GitHub token: %q", github)
	}
	if !exists(filepath.Join(root, "skills")) {
		t.Fatal("skills were not pushed")
	}
}

func TestAFailedGithubLookupDoesNotStopTheAwsStep(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	invalidToken := t.TempDir() // A directory is unreadable as a token. A missing file withdraws it.

	// Scoped credentials are installed although the token cannot be read...
	grantedRoot := t.TempDir()
	cli := GrantingAwsCli(grantedRoot)
	target := AwsSyncSession(home, grantedRoot, invalidToken, cli)
	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)
	if !exists(filepath.Join(grantedRoot, "aws")) {
		t.Fatalf("%#v", outcomes)
	}
	if failure, _ := outcomes[0].FailureText(); !strings.Contains(failure, "GitHub token") {
		t.Fatalf("%#v", outcomes)
	}

	// ...and the host's credentials are withdrawn although it cannot.
	refusedRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(refusedRoot, "aws"), []byte(`{"Version":1,"AccessKeyId":"AKIA"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cli = refusingAwsCli(t, refusedRoot)
	target = AwsSyncSession(home, refusedRoot, invalidToken, cli)
	outcomes = reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)
	if exists(filepath.Join(refusedRoot, "aws")) {
		t.Fatalf("%#v", outcomes)
	}
	failure, _ := outcomes[0].FailureText()
	if !strings.Contains(failure, "GitHub token") || !strings.Contains(failure, "AccessDenied") {
		t.Fatalf("%s", failure)
	}
}

func TestTheSecretIsWithdrawnEvenWhenTheWorkerReportsTheCredentialsAbsent(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	root := t.TempDir()
	token := filepath.Join(root, "token-source")
	mustWrite(t, token, "pat")
	if err := os.WriteFile(filepath.Join(root, "aws"), []byte(`{"Version":1,"AccessKeyId":"AKIA"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// aws-config is gone: the worker says "absent" about a secret it still has.
	mustWrite(t, filepath.Join(root, "provider-files-broken"), "")
	cli := refusingAwsCli(t, root)
	target := AwsSyncSession(home, root, token, cli)

	reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)

	if exists(filepath.Join(root, "aws")) {
		t.Fatal("the secret file survived")
	}
}

func TestASlowSessionDoesNotHoldUpAnotherSessionsInstall(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	fastRoot := filepath.Join(scratch, "fast")
	slowRoot := filepath.Join(scratch, "slow")
	for _, directory := range []string{fastRoot, slowRoot} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The slow session's worker answers only once the fast session holds its
	// credentials, and fails the exchange if that never happens. It is first.
	fastAws := filepath.Join(fastRoot, "aws")
	syncTargets := []core.CredentialSyncTarget{
		AwsSyncSessionNamed(home, slowRoot, token, cli, "slow-session", &fastAws),
		AwsSyncSessionNamed(home, fastRoot, token, cli, "fast-session", nil),
	}

	outcomes := reconcileProfile(context.Background(), syncTargets, nil)

	if len(outcomes) != 2 {
		t.Fatalf("%#v", outcomes)
	}
	for _, outcome := range outcomes {
		if len(outcome.StepFailures) != 0 || outcome.Failure != nil {
			t.Fatalf("%#v", outcomes)
		}
	}
	if !exists(filepath.Join(slowRoot, "aws")) {
		t.Fatal("the slow session was not given credentials")
	}
}

func TestTheWorkersRecordedScopeDecidesWhatAFailedRenewalKeeps(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	root := t.TempDir()
	token := filepath.Join(root, "token-source")
	mustWrite(t, token, "pat")
	cli := refusingAwsCli(t, root)
	target := AwsSyncSession(home, root, token, cli)
	roleArn := "arn:aws:iam::123456789012:role/mj-bedrock"
	sessionName := "mj-" + SessionID
	role := RoleConfig()
	policyFingerprint := role.SessionPolicyFingerprint()
	// sign: made by the controller; unsigned is what a session could write.
	issued := func(expiration string, name string, fingerprint string, sourceIdentity *string, sign bool) core.AwsCredentials {
		var recorded map[string]any
		if err := json.Unmarshal([]byte(targets.TestFixturesAssumeRole), &recorded); err != nil {
			t.Fatal(err)
		}
		recorded["Credentials"].(map[string]any)["Expiration"] = expiration
		encoded, err := core.SerdeJSON(recorded)
		if err != nil {
			t.Fatal(err)
		}
		credentials, err := core.AwsCredentialsFromAssumeRole("bedrock", encoded)
		if err != nil {
			t.Fatal(err)
		}
		credentials, err = credentials.IssuedFor(roleArn, name, fingerprint, sourceIdentity)
		if err != nil {
			t.Fatal(err)
		}
		if sign {
			credentials, err = credentials.SignScope(targets.SignScope)
			if err != nil {
				t.Fatal(err)
			}
		}
		return credentials
	}
	// What a restarted daemon has: no cache, only the configured scope.
	unavailable := AwsSyncUnavailable{
		Error:          "AWS refused AssumeRole",
		ScopedRequired: true,
		ExpectedScope: &ScopeExpectation{
			RoleArn:                  roleArn,
			RoleSessionName:          sessionName,
			SessionPolicyFingerprint: policyFingerprint,
		},
	}
	reconcileFor := func(aws AwsSync) *SessionSync {
		t.Helper()
		sync, err := RunOnSession(context.Background(), SessionRelaysDirect{}, &target, SyncWorkAws{Aws: aws}, NewJobHold(nil, nil))
		if err != nil {
			t.Fatal(err)
		}
		if sync == nil {
			t.Fatal("the session was not reached")
		}
		return sync
	}
	reconcile := func() *SessionSync { return reconcileFor(unavailable) }
	// Install as a worker does, then move the files to where the relay fixture
	// keeps them.
	install := func(credentials core.AwsCredentials) {
		t.Helper()
		if _, err := credentials.Install(root, root); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(root, core.AwsCredentialsSharedCredentialsFile), filepath.Join(root, "aws")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(root, core.AwsCredentialsScopeFile), filepath.Join(root, "aws-scope.json")); err != nil {
			t.Fatal(err)
		}
	}
	removedAction := func(sync *SessionSync) bool {
		return slices.Contains(sync.Actions, core.CredentialSyncActionAwsCredentialsRemoved)
	}
	far := "2099-01-01T00:00:00+00:00"

	// Issued for this session's role and unexpired: kept, failure reported.
	install(issued(far, sessionName, policyFingerprint, nil, true))
	sync := reconcile()
	if !exists(filepath.Join(root, "aws")) {
		t.Fatal("matching credentials were withdrawn")
	}
	requireEqual(t, []core.StepFailure{{Step: core.SyncStepAws, Detail: "AWS credentials: AWS refused AssumeRole"}}, sync.Failures, "failures")
	if removedAction(sync) {
		t.Fatal("matching credentials were removed")
	}

	// Issued for another session's name: withdrawn.
	install(issued(far, "mj-someone-else", policyFingerprint, nil, true))
	sync = reconcile()
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("credentials issued for another session were kept")
	}
	if !removedAction(sync) {
		t.Fatalf("no removal: %v", sync.Actions)
	}

	// Issued under a broader policy than the one configured now: withdrawn.
	install(issued(far, sessionName, "fingerprint-of-the-policy-before-it-was-narrowed", nil, true))
	sync = reconcile()
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("broader credentials kept")
	}
	if !removedAction(sync) {
		t.Fatalf("no removal: %v", sync.Actions)
	}

	// `source_identity` has been enabled since: credentials issued without it
	// are withdrawn, and ones issued with it are kept.
	wantsSourceIdentity := AwsSyncUnavailable{
		Error:          "AWS refused AssumeRole",
		ScopedRequired: true,
		ExpectedScope: &ScopeExpectation{
			RoleArn:                  roleArn,
			RoleSessionName:          sessionName,
			SessionPolicyFingerprint: policyFingerprint,
			SourceIdentity:           &sessionName,
		},
	}
	install(issued(far, sessionName, policyFingerprint, nil, true))
	sync = reconcileFor(wantsSourceIdentity)
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("credentials without the attribution now configured were kept")
	}
	if !removedAction(sync) {
		t.Fatalf("no removal: %v", sync.Actions)
	}
	install(issued(far, sessionName, policyFingerprint, &sessionName, true))
	reconcileFor(wantsSourceIdentity)
	if !exists(filepath.Join(root, "aws")) {
		t.Fatal("credentials with the attribution now configured were withdrawn")
	}
	// A record the session could have written itself, matching in every field
	// but not made by the controller: withdrawn.
	install(issued(far, sessionName, policyFingerprint, nil, false))
	sync = reconcile()
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("a forged record vouched")
	}
	if !removedAction(sync) {
		t.Fatalf("no removal: %v", sync.Actions)
	}
	// The same record with the controller's tag, then tampered with after
	// signing, no longer verifies either.
	install(issued(far, sessionName, policyFingerprint, nil, true))
	stored := filepath.Join(root, "aws-scope.json")
	storedBytes, err := os.ReadFile(stored)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(storedBytes, &record); err != nil {
		t.Fatal(err)
	}
	// A later expiry: every other field still matches, the tag no longer does.
	scope := record["scope"].(map[string]any)
	scope["expires_at_epoch_millis"] = int64(scope["expires_at_epoch_millis"].(float64)) + 1000
	tampered, err := core.SerdeJSON(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	sync = reconcile()
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("a tampered record vouched")
	}
	if !removedAction(sync) {
		t.Fatalf("no removal: %v", sync.Actions)
	}

	// No scope record at all (the host's own, installed before the role):
	// withdrawn.
	install(issued(far, sessionName, policyFingerprint, nil, true))
	if err := os.WriteFile(filepath.Join(root, "aws"), []byte(`{"Version":1,"AccessKeyId":"AKIA"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	sync = reconcile()
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("credentials without a scope record were kept")
	}
	if !removedAction(sync) {
		t.Fatalf("no removal: %v", sync.Actions)
	}

	// The controller cannot read its signing key, so it cannot tell whether the
	// record is its own: that is no evidence of a forgery. The session keeps
	// what it has, and the step says why it could not check.
	install(issued(far, sessionName, policyFingerprint, nil, true))
	targets.SigningKeyUnavailable.Store(true)
	sync = reconcile()
	targets.SigningKeyUnavailable.Store(false)
	if !exists(filepath.Join(root, "aws")) {
		t.Fatal("valid credentials were withdrawn on a key error")
	}
	if removedAction(sync) {
		t.Fatal("valid credentials were removed on a key error")
	}
	if len(sync.Failures) != 1 {
		t.Fatalf("%v", sync.Failures)
	}
	failure := sync.Failures[0].Detail
	if !strings.Contains(failure, "could not verify the session's AWS scope record") || !strings.Contains(failure, "the signing key is unreadable") {
		t.Fatalf("%s", failure)
	}
}

func TestAStuckSessionDelaysOnlyItsOwnAwsInstall(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	stuckRoot, fastRoot := filepath.Join(scratch, "stuck"), filepath.Join(scratch, "fast")
	for _, directory := range []string{stuckRoot, fastRoot} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The stuck session's worker answers about its AWS credentials only once
	// this file exists, or fails the exchange after ten seconds.
	release := filepath.Join(scratch, "release-the-stuck-session")
	syncTargets := []core.CredentialSyncTarget{
		AwsSyncSessionNamed(home, stuckRoot, token, cli, "stuck-session", &release),
		AwsSyncSessionNamed(home, fastRoot, token, cli, "fast-session", nil),
	}
	type passResult struct {
		outcomes []core.CredentialSyncOutcome
		panicked any
	}
	pass := make(chan passResult, 1)
	go func() {
		var result passResult
		defer func() {
			result.panicked = recover()
			pass <- result
		}()
		result.outcomes = reconcileProfile(context.Background(), slices.Clone(syncTargets), nil)
	}()
	// The fast session's credentials arrive while the pass is still waiting on
	// the stuck session.
	deadline := time.Now().Add(5 * time.Second)
	for !exists(filepath.Join(fastRoot, "aws")) {
		if time.Now().After(deadline) {
			t.Fatal("the fast session waited for the stuck one")
		}
		select {
		case result := <-pass:
			if result.panicked != nil {
				panic(result.panicked)
			}
			t.Fatal("the fast session waited for the stuck one")
		case <-time.After(20 * time.Millisecond):
		}
	}
	select {
	case <-pass:
		t.Fatal("the pass finished while the stuck session was still held")
	default:
	}

	mustWrite(t, release, "")
	result := <-pass
	if result.panicked != nil {
		panic(result.panicked)
	}
	if len(result.outcomes) != 2 {
		t.Fatalf("%#v", result.outcomes)
	}
	if !exists(filepath.Join(stuckRoot, "aws")) {
		t.Fatal("the stuck session was not given credentials")
	}
}

func TestAPullAndAPushInOnePassLeaveEverySessionOnTheNewestLogin(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	oldest, middle, newest := "2026-09-25T20:00:00.000Z", "2026-09-25T21:00:00.000Z", "2026-09-25T22:00:00.000Z"
	// Canonical holds the middle login. One session is behind it and one is
	// ahead of it, the one that is behind listed first.
	mustWrite(t, filepath.Join(home, "auth.json"), string(codexGrantLogin(t, middle)))
	behindFile, aheadFile := filepath.Join(scratch, "behind"), filepath.Join(scratch, "ahead")
	// The session that is behind holds a stripped copy; the one that is ahead
	// still holds a full copy from before the daemon was the only refresher,
	// the only kind a pull adopts.
	mustWrite(t, behindFile, string(core.CredentialCopyForHarness(core.HarnessKindCodex, codexGrantLogin(t, oldest))))
	mustWrite(t, aheadFile, string(codexGrantLogin(t, newest)))
	syncTargets := []core.CredentialSyncTarget{
		codexSyncTarget(t, home, "behind", oldest, behindFile),
		codexSyncTarget(t, home, "ahead", newest, aheadFile),
	}

	outcomes := reconcileProfile(context.Background(), syncTargets, nil)

	for _, outcome := range outcomes {
		if len(outcome.StepFailures) != 0 {
			t.Fatalf("%#v", outcomes)
		}
	}
	canonical, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, codexGrantLogin(t, newest), canonical, "the ahead session's login became canonical")
	for _, file := range []string{behindFile, aheadFile} {
		held, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, core.CredentialCopyForHarness(core.HarnessKindCodex, codexGrantLogin(t, newest)), held, file)
	}
}

func TestAMatchingSecretWithoutAScopeRecordIsInstalledAgain(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	root := t.TempDir()
	token := filepath.Join(root, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(root)
	// What the mint will return, already on the worker: installed before the
	// worker could record a scope.
	minted, err := core.AwsCredentialsFromAssumeRole("bedrock", recordedAssumeRole(t))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := minted.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "aws"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "upgraded", nil)

	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)

	storedBytes, err := os.ReadFile(filepath.Join(root, "aws-scope.json"))
	if err != nil {
		t.Fatalf("the scope was recorded on the replacement worker: %v", err)
	}
	var stored map[string]any
	if err := json.Unmarshal(storedBytes, &stored); err != nil {
		t.Fatal(err)
	}
	scope := stored["scope"].(map[string]any)
	if scope["role_session_name"] != "mj-upgraded" {
		t.Fatalf("role session name: %v", scope["role_session_name"])
	}
	role := RoleConfig()
	if scope["session_policy_fingerprint"] != role.SessionPolicyFingerprint() {
		t.Fatalf("policy fingerprint: %v", scope["session_policy_fingerprint"])
	}
	pushed := false
	for _, outcome := range outcomes {
		if outcome.Failure == nil && slices.Contains(outcome.Actions, core.CredentialSyncActionAwsCredentialsPushed) {
			pushed = true
		}
	}
	if !pushed {
		t.Fatalf("%#v", outcomes)
	}
}

func TestACleanLaterPassReplacesTheFailureAnEarlierOneReported(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	newest := "2026-09-25T22:00:00.000Z"
	old := "2026-09-25T20:00:00.000Z"
	mustWrite(t, filepath.Join(home, "auth.json"), string(codexGrantLogin(t, old)))
	flakyFile, pullerFile := filepath.Join(scratch, "flaky"), filepath.Join(scratch, "puller")
	mustWrite(t, flakyFile, string(core.CredentialCopyForHarness(core.HarnessKindCodex, codexGrantLogin(t, newest))))
	mustWrite(t, pullerFile, string(codexGrantLogin(t, newest)))
	// The first session's worker refuses its first connection, so the first
	// pass fails it; the second session pulls, which runs a second pass, and
	// that pass finds the first session fine and in agreement.
	flaky := codexSyncTarget(t, home, "flaky", newest, flakyFile)
	flaky.Spec.Args = append(flaky.Spec.Args, filepath.Join(scratch, "failed-once"))
	puller := codexSyncTarget(t, home, "puller", newest, pullerFile)

	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{flaky, puller}, nil)

	find := func(sessionID string) core.CredentialSyncOutcome {
		for _, outcome := range outcomes {
			if outcome.SessionID == sessionID {
				return outcome
			}
		}
		t.Fatalf("no outcome for %s: %#v", sessionID, outcomes)
		return core.CredentialSyncOutcome{}
	}
	flakyOutcome := find("flaky")
	if flakyOutcome.Failure != nil || len(flakyOutcome.Actions) != 0 {
		t.Fatalf("%#v", outcomes)
	}
	if len(flakyOutcome.StepFailures) != 0 {
		t.Fatalf("%#v", flakyOutcome.StepFailures)
	}
	pullerOutcome := find("puller")
	if pullerOutcome.Failure != nil {
		t.Fatalf("%s", *pullerOutcome.Failure)
	}
	// The puller's full copy is adopted, then replaced by a stripped one.
	requireEqual(t, []core.CredentialSyncAction{core.CredentialSyncActionPulled, core.CredentialSyncActionPushed}, pullerOutcome.Actions, "puller actions")
}

// claudeLogin is a Claude login as the sync sees it. A copy without refresh is
// what a harness holds since #1490.
func claudeLogin(t *testing.T, expiresAt int64, access string, refresh *string) []byte {
	t.Helper()
	oauth := map[string]any{
		"accessToken": access,
		"expiresAt":   expiresAt,
		"scopes":      []any{"user:inference"},
	}
	if refresh != nil {
		oauth["refreshToken"] = *refresh
	}
	encoded, err := core.SerdeJSON(map[string]any{"claudeAiOauth": oauth})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func str(value string) *string { return &value }

// claudeSyncTarget is codexSyncTarget for a Claude profile whose session holds
// login, which the fixture serves back and records pushes over at received.
func claudeSyncTarget(t *testing.T, home string, sessionID string, login []byte, received string) core.CredentialSyncTarget {
	t.Helper()
	target := codexSyncTarget(t, home, sessionID, "2026-09-25T20:00:00.000Z", received)
	target.ProfileID = "claude1"
	target.Harness = core.HarnessKindClaude
	if err := os.WriteFile(received, login, 0o644); err != nil {
		t.Fatal(err)
	}
	session := core.CredentialSnapshotOf(core.HarnessKindClaude, login)
	target.Spec.Args[4] = session.Fingerprint
	target.Spec.Args[5] = strconv.FormatInt(*session.FreshnessEpochMs, 10)
	return target
}

// #1490: a session copy holds no refresh token, so the sync must converge a
// copy that still holds the host's, never let a copy without one replace the
// host, and adopt a copy that carries a newer login of its own, then hand it
// back without the token.
func TestClaudeSyncConvergesCopiesToTheHostsLoginWithoutItsRefreshToken(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("Rust: #[cfg(all(unix, not(target_os = \"macos\")))]")
	}
	kind := core.HarnessKindClaude
	hostLogin := claudeLogin(t, 2_000, "access-host", str("refresh-host"))
	strippedHost := core.CredentialCopyForHarness(kind, hostLogin)
	// (session copy, expected pushes, expected pulls, host after)
	ownLogin := claudeLogin(t, 3_000, "access-own", str("refresh-own"))
	strippedOwn := core.CredentialCopyForHarness(kind, ownLogin)
	type scenario struct {
		name         string
		sessionLogin []byte
		actions      []core.CredentialSyncAction
		hostAfter    []byte
		sessionAfter []byte
	}
	pushed := []core.CredentialSyncAction{core.CredentialSyncActionPushed}
	cases := []scenario{
		// (a) staged before the rule: the host's own bytes, token included.
		{"pre-upgrade copy", hostLogin, pushed, hostLogin, strippedHost},
		// Already converged.
		{"converged copy", strippedHost, []core.CredentialSyncAction{}, hostLogin, strippedHost},
		// An older copy catches up.
		{"older copy", claudeLogin(t, 1_000, "access-old", nil), pushed, hostLogin, strippedHost},
		// (b) later expiry but no refresh token: neither side changes.
		{"later copy without a refresh token", claudeLogin(t, 9_000, "access-later", nil), []core.CredentialSyncAction{}, hostLogin, claudeLogin(t, 9_000, "access-later", nil)},
		// (c) an in-session login: adopted, then returned without the token.
		// The pull makes a second pass; the fixture's worker keeps reporting
		// its first state, so that pass pushes again. The host holding the
		// session's login proves the pull.
		{"copy with its own newer login", ownLogin, pushed, ownLogin, strippedOwn},
	}
	for _, test := range cases {
		home := t.TempDir()
		scratch := t.TempDir()
		received := filepath.Join(scratch, "session-login")
		canonical := filepath.Join(home, ".credentials.json")
		if err := os.WriteFile(canonical, hostLogin, 0o644); err != nil {
			t.Fatal(err)
		}
		target := claudeSyncTarget(t, home, "claude-session", test.sessionLogin, received)

		session := "claude-session"
		outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, &session)

		var outcome *core.CredentialSyncOutcome
		for index := range outcomes {
			if outcomes[index].SessionID == "claude-session" {
				outcome = &outcomes[index]
			}
		}
		if outcome == nil || outcome.Failure != nil {
			t.Fatalf("%s: %#v", test.name, outcomes)
		}
		requireEqual(t, test.actions, outcome.Actions, test.name+": actions")
		host, err := os.ReadFile(canonical)
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, test.hostAfter, host, test.name+": host")
		held, err := os.ReadFile(received)
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, test.sessionAfter, held, test.name+": session")
	}
}

// passLoginKeychain is the macOS Keychain, read once for the whole pass: every
// session of the profile reconciles against the same item, and each read
// spawns `security`. A read that is slightly stale by the time a late session
// is reached is harmless: a pull rereads under the locks and installs only a
// strictly newer login, and a push of an older login is refused by the
// session for being older. (Rust's test-only `PassLogin::Keychain`.)
type passLoginKeychain struct {
	snapshot core.CredentialSnapshot
	bytes    []byte
	access   *LoginAccess
}

func (passLoginKeychain) isPassLogin() {}

func (p passLoginKeychain) readLogin(target *core.CredentialSyncTarget) (*CanonicalLogin, error) {
	return &CanonicalLogin{
		Access:      p.access,
		Credential:  p.snapshot,
		Bytes:       slices.Clone(p.bytes),
		profileHome: target.ProfileHome,
		harness:     target.Harness,
	}, nil
}

// macSyncPass is one macOS sync pass for one session whose copy is
// sessionLogin, against a host whose login keychain holds, with claudeDir
// standing for `~/.claude`. Returns the session's copy afterwards and what the
// pass did.
func macSyncPass(t *testing.T, keychain *accounts.FakeKeychain, claudeDir string, sessionLogin []byte) ([]byte, *SessionSync) {
	t.Helper()
	kind := core.HarnessKindClaude
	home := t.TempDir()
	scratch := t.TempDir()
	received := filepath.Join(scratch, "session-login")
	target := claudeSyncTarget(t, home, "claude-session", sessionLogin, received)
	skills := CollectCanonicalSkills(&target)
	snapshot, bytes := core.CredentialSnapshotAbsent(), []byte{}
	login, err := accounts.ReadClaudeKeychainLogin(keychain)
	if err != nil {
		t.Fatal(err)
	}
	if present, ok := login.(accounts.KeychainLoginPresent); ok {
		snapshot, bytes = core.CredentialSnapshotOf(kind, present.Login), present.Login
	}
	access := NewLoginAccess(core.HarnessLoginStoreMacKeychain{}, keychain)
	marker := filepath.Join(claudeDir, ".credentials.json")
	access.lockMarker = &marker
	pass := passLoginKeychain{snapshot: snapshot, bytes: bytes, access: access}
	sync, err := ReconcileSession(context.Background(), SessionRelaysDirect{}, &target, skills, GithubSyncKnown{},
		HostLogins{Slopcop: HostSlopcopLoginUnknown{}, Harness: pass}, NewJobHold(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if sync == nil {
		t.Fatal("the session was not reached")
	}
	if exists(filepath.Join(home, ".credentials.json")) {
		t.Fatal("the profile home gains no login file")
	}
	held, err := os.ReadFile(received)
	if err != nil {
		t.Fatal(err)
	}
	return held, sync
}

// #1491: a login the macOS Keychain holds reaches sessions as the stripped
// copy. A session copy that is strictly newer and holds its own refresh token
// (a pre-upgrade container or remote session that refreshed the shared grant,
// so the spent token is the only one the host has left) is pulled into the
// Keychain, with the secret on `security`'s stdin and never in its arguments,
// and the session is handed the stripped copy back.
//
// Hard-won: #1491 review: a macOS session's refreshed login stayed in the session while the Keychain kept the spent token
func TestKeychainLoginSyncPullsANewerSessionLoginIntoTheKeychainAndPushesItBackStripped(t *testing.T) {
	kind := core.HarnessKindClaude
	hostLogin := claudeLogin(t, 2_000, "access-host", str("refresh-host"))
	strippedHost := core.CredentialCopyForHarness(kind, hostLogin)
	ownLogin := claudeLogin(t, 3_000, "access-own", str("refresh-own"))
	strippedOwn := core.CredentialCopyForHarness(kind, ownLogin)
	strippedNewer := claudeLogin(t, 3_000, "access-stripped", nil)
	claudeDir := t.TempDir()
	// (name, session copy, expected actions, session after, Keychain after)
	pushed := []core.CredentialSyncAction{core.CredentialSyncActionPushed}
	for _, test := range []struct {
		name          string
		sessionLogin  []byte
		actions       []core.CredentialSyncAction
		sessionAfter  []byte
		keychainAfter []byte
	}{
		{"pre-upgrade copy that still holds the host's refresh token", hostLogin, pushed, strippedHost, hostLogin},
		{"converged copy", strippedHost, []core.CredentialSyncAction{}, strippedHost, hostLogin},
		{"older copy", claudeLogin(t, 1_000, "access-old", nil), pushed, strippedHost, hostLogin},
		{"newer copy that holds its own refresh token", ownLogin,
			[]core.CredentialSyncAction{core.CredentialSyncActionPulled, core.CredentialSyncActionPushed}, strippedOwn, ownLogin},
		{"newer copy without a refresh token cannot become the host's login", strippedNewer, []core.CredentialSyncAction{}, strippedNewer, hostLogin},
	} {
		keychain := accounts.FakeKeychainHolding(hostLogin).RequiringLockIn(claudeDir)

		session, sync := macSyncPass(t, keychain, claudeDir, test.sessionLogin)

		if len(sync.Failures) != 0 {
			t.Fatalf("%s: %v", test.name, sync.Failures)
		}
		requireEqual(t, test.actions, sync.Actions, test.name)
		requireEqual(t, test.sessionAfter, session, test.name+": session")
		requireEqual(t, test.keychainAfter, keychain.Login(), test.name+": Keychain")
		for _, call := range keychain.Calls() {
			for _, argument := range call.Args {
				if strings.Contains(argument, "refresh-own") || strings.Contains(argument, "refresh-host") {
					t.Fatalf("%s: %v", test.name, call.Args)
				}
			}
			if slices.Equal(call.Args, []string{"-i"}) && call.Stdin == nil {
				t.Fatalf("%s: the write comes on stdin", test.name)
			}
		}
	}

	// A Keychain that refuses the write fails the pull as a login step. The
	// session keeps its login, and nothing is written to a file instead.
	keychain := accounts.FakeKeychainHolding(hostLogin)
	keychain.RefuseWrites()
	session, sync := macSyncPass(t, keychain, claudeDir, ownLogin)
	if len(sync.Failures) != 1 {
		t.Fatalf("%v", sync.Failures)
	}
	if sync.Failures[0].Step != core.SyncStepHarnessLogin {
		t.Fatalf("step: %v", sync.Failures[0].Step)
	}
	requireEqual(t, ownLogin, session, "the session keeps its login")
	requireEqual(t, hostLogin, keychain.Login(), "the Keychain keeps its login")
	if exists(filepath.Join(claudeDir, ".oauth_refresh.lock")) {
		t.Fatal("the refresh lock was left behind")
	}
}

// Hard-won: #1485: a credential read could overwrite a host login refreshed while the relay request was in flight.
func TestCredentialSyncReconcilesNewerDestinationsBeforeReportingAuthRecovery(t *testing.T) {
	for _, pushRace := range []bool{false, true} {
		home := t.TempDir()
		scratch := t.TempDir()
		old := "2026-09-25T20:00:00.000Z"
		worker := "2026-09-25T21:00:00.000Z"
		latest := "2026-09-25T22:00:00.000Z"
		canonical := filepath.Join(home, "auth.json")
		readFrom := filepath.Join(scratch, "worker")
		latestFile := filepath.Join(scratch, "latest")
		pick := func(raceValue string, otherValue string) string {
			if pushRace {
				return raceValue
			}
			return otherValue
		}
		mustWrite(t, canonical, string(codexGrantLogin(t, pick(worker, old))))
		mustWrite(t, readFrom, string(codexGrantLogin(t, pick(old, worker))))
		mustWrite(t, latestFile, string(codexGrantLogin(t, latest)))
		target := codexSyncTarget(t, home, "login-race", pick(old, worker), readFrom)
		target.Spec.Args = append(target.Spec.Args,
			"",
			pick("", canonical),
			pick("", latestFile),
			pick(latestFile, ""))

		session := "login-race"
		outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, &session)

		for _, file := range []string{canonical, readFrom} {
			held, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			want := codexGrantLogin(t, latest)
			if file == readFrom {
				want = core.CredentialCopyForHarness(core.HarnessKindCodex, want)
			}
			requireEqual(t, want, held, file)
		}
		var outcome *core.CredentialSyncOutcome
		for index := range outcomes {
			if outcomes[index].SessionID == "login-race" {
				outcome = &outcomes[index]
			}
		}
		if outcome == nil || outcome.Failure != nil {
			t.Fatalf("%#v", outcomes)
		}
		expected := []core.CredentialSyncAction{core.CredentialSyncActionPushed}
		if pushRace {
			// The worker's full copy is adopted, then replaced by a stripped one.
			expected = []core.CredentialSyncAction{core.CredentialSyncActionPulled, core.CredentialSyncActionPushed}
		}
		requireEqual(t, expected, outcome.Actions, fmt.Sprintf("%#v", outcomes))
		result := core.CredentialSyncResult{
			ProfileID: "codex",
			Trigger: &core.CredentialSyncCause{
				SessionID:        "login-race",
				Ordinal:          1,
				Reason:           core.CredentialSyncReasonAuthenticationFailure,
				LoginFingerprint: nil,
			},
			Outcomes: outcomes,
		}
		profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
		var rejected core.RejectedLogins
		rejected.Observe(&result, &profile)
		if refusal, refused := rejected.Refusal("codex"); refused {
			t.Fatalf("the login was refused: %s", refusal)
		}
	}
}

// shortLivedExecutor answers every command with assumed-role credentials that
// expire in three seconds.
type shortLivedExecutor struct {
	core.CommandExecutorDefaults
}

func (shortLivedExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e shortLivedExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e shortLivedExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e shortLivedExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e shortLivedExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e shortLivedExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e shortLivedExecutor) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (shortLivedExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	var recorded map[string]any
	if err := json.Unmarshal([]byte(targets.TestFixturesAssumeRole), &recorded); err != nil {
		return core.CommandOutput{}, err
	}
	recorded["Credentials"].(map[string]any)["Expiration"] = time.Now().Add(3 * time.Second).UTC().Format("2006-01-02T15:04:05+00:00")
	stdout, err := core.SerdeJSON(recorded)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}, nil
}

func TestTheCredentialCacheIsSweptOnTheScheduleEvenWithNoSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		role := RoleConfig()
		source := core.AwsCredentialSource{
			Environment: map[string]string{"AWS_PROFILE": "bedrock"},
			Role:        &role,
			Mints:       true,
		}
		cache := targets.AwsCredentialCacheShared()
		if _, err := cache.CredentialsFor("swept-last-session", &source, shortLivedExecutor{}, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		if !cache.Holds("swept-last-session") {
			t.Fatal("the cache does not hold the credentials")
		}
		// Its credentials expire; no session is left to sync.
		time.Sleep(3300 * time.Millisecond)
		coordinator := SpawnCredentialSyncCoordinator(context.Background())
		// Let the coordinator start its schedule before the clock moves.
		time.Sleep(time.Millisecond)
		time.Sleep(core.SyncInterval + time.Second)
		time.Sleep(50 * time.Millisecond)
		coordinator.Close()
		synctest.Wait()
		if cache.Holds("swept-last-session") {
			t.Fatal("the expired credentials were not swept")
		}
	})
}

func TestAwsErrorsAreLabelledByTheBranchThatFailed(t *testing.T) {
	defer skipWhenUnported(t)
	home := t.TempDir()
	root := t.TempDir()
	token := filepath.Join(root, "token-source")
	mustWrite(t, token, "pat")
	// The worker drops the connection when asked to install.
	mustWrite(t, filepath.Join(root, "install-fails"), "")
	granting := GrantingAwsCli(root)
	installing := AwsSyncSession(home, root, token, granting)
	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{installing}, nil)
	failure, _ := outcomes[0].FailureText()
	if !strings.Contains(failure, "AWS credentials install") {
		t.Fatalf("%s", failure)
	}
	if strings.Contains(failure, "withdrawal") {
		t.Fatalf("%s", failure)
	}

	// A refused role with a worker that cannot withdraw is the other label.
	refusing := refusingAwsCli(t, root)
	mustWrite(t, filepath.Join(root, "remove-fails"), "")
	if err := os.WriteFile(filepath.Join(root, "aws"), []byte(`{"Version":1,"AccessKeyId":"AKIA"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	withdrawing := AwsSyncSession(home, root, token, refusing)
	outcomes = reconcileProfile(context.Background(), []core.CredentialSyncTarget{withdrawing}, nil)
	// The refused mint and the withdrawal that failed are both said, in one
	// failure for the step, the withdrawal first.
	failure, _ = outcomes[0].FailureText()
	if len(outcomes[0].StepFailures) != 1 {
		t.Fatalf("%s", failure)
	}
	withdrawal := strings.Index(failure, "AWS credentials withdrawal")
	mint := strings.Index(failure, "AccessDenied")
	if withdrawal < 0 || mint < 0 {
		t.Fatalf("%s", failure)
	}
	if withdrawal >= mint {
		t.Fatalf("%s", failure)
	}
}

// slowCountingAwsCli is GrantingAwsCli that takes millis to answer and counts
// its calls in `mints`, next to the stub.
func slowCountingAwsCli(t *testing.T, dir string, millis uint32) string {
	t.Helper()
	bin := GrantingAwsCli(dir)
	StandInProgram(bin, "aws", fmt.Sprintf("note(%+q, \"x\")\ntime.sleep(%v)\nemit(%+q)\n",
		filepath.Join(dir, "mints"), float64(millis)/1000.0, filepath.Join(dir, "granted.json")))
	return bin
}

func TestASessionThatIsNoLongerCurrentIsNotMintedFor(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := slowCountingAwsCli(t, scratch, 0)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "gone-session", nil)
	// No daemon says it is current, and nothing on disk lists it.
	sessionsAreCurrent.Store(sessionsAreCurrentNo)
	defer sessionsAreCurrent.Store(sessionsAreCurrentDefault)

	_, result := AwsCycle(context.Background(), directAccess(), &target, DefaultAwsCycleOptions())

	if exists(filepath.Join(scratch, "mints")) {
		t.Fatalf("AssumeRole was called: %v, %v", result.Value != nil, result.Err)
	}
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("credentials were installed")
	}
}

func TestASyncWithNoOwnerAndNoFixtureAdmitsNothing(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := slowCountingAwsCli(t, scratch, 0)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "ownerless-session", nil)
	// The production shape: no daemon owner, and no fixture says the session
	// is current. Nothing is minted or reconciled for a target nothing can
	// vouch for.
	sessionsAreCurrent.Store(sessionsAreCurrentNone)
	defer sessionsAreCurrent.Store(sessionsAreCurrentDefault)

	_, result := AwsCycle(context.Background(), directAccess(), &target, DefaultAwsCycleOptions())

	if exists(filepath.Join(scratch, "mints")) {
		t.Fatalf("AssumeRole was called: %v, %v", result.Value != nil, result.Err)
	}
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("credentials were installed")
	}
}

// requireGithubApp skips the test while github_app.rs is not ported: the tests
// that run a whole profile pass fetch each session's GitHub token through it
// on tasks of their own, where a panic could not be seen as one.
func requireGithubApp(t *testing.T) {
	t.Helper()
	defer skipWhenUnported(t)
	_, _ = GithubTokenForSession(context.Background(), SessionID, core.DefaultGithubConfig())
}

// spawnCredentialSyncCoordinatorWithRenewalRetry is a coordinator that retries
// a session's AWS renewal after retry instead of after the sync interval
// (Rust's `spawn_with_renewal_retry`).
func spawnCredentialSyncCoordinatorWithRenewalRetry(ctx context.Context, retry time.Duration) *CredentialSyncCoordinator {
	return SpawnOwnerlessCredentialSyncCoordinatorWithRegistry(ctx, SessionRelaysDirect{}, unknownSlopcopLogin, retry, &DeliveryRegistry{})
}

// tracked is how many sessions the lock map has an entry for.
func (s *SessionSteps) tracked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.locks)
}

// renewalTasksWithTask is a RenewalTasks holding a task standing in for the
// session's renewal, as one that had been started for target.
func renewalTasksWithTask(target *core.CredentialSyncTarget, handle *core.JoinHandle[struct{}], cancel context.CancelFunc, wakes *async.Unbounded[RenewalWake]) *RenewalTasks {
	return &RenewalTasks{tasks: map[string]*renewalTask{
		target.SessionID: {target: *target, handle: handle, cancel: cancel, wakes: wakes},
	}}
}

// isRunning is whether the session has a renewal task that has not ended.
func (t *RenewalTasks) isRunning(sessionID string) bool {
	task, ok := t.tasks[sessionID]
	if !ok {
		return false
	}
	select {
	case <-task.handle.Done():
		return false
	default:
		return true
	}
}

// waitFor polls condition until it holds, within 20 seconds.
func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// releaseOnCleanup ends a stalled `aws` stub when the test ends, even if it
// failed first: the mint has no deadline of its own, and a stub still waiting
// would keep the test from shutting down. (The stub also ends when its
// directory is removed, in case it polls only after that.)
func releaseOnCleanup(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() { _ = os.WriteFile(path, nil, 0o644) })
}

// stallingAwsCli makes the granting `aws` of cli wait for release to exist,
// after touching started.
func stallingAwsCli(t *testing.T, cli string, scratch string, started string, release string) {
	t.Helper()
	StandInProgram(cli, "aws", core.TestPythonGate(t)+fmt.Sprintf(
		"open(%+q, \"a\").close()\nwait_for_file(%+q)\nemit(%+q)\n",
		started, release, filepath.Join(scratch, "granted.json")))
}

func authFailureCause(sessionID string) *core.CredentialSyncCause {
	return &core.CredentialSyncCause{
		SessionID:        sessionID,
		Ordinal:          1,
		Reason:           core.CredentialSyncReasonAuthenticationFailure,
		LoginFingerprint: nil,
	}
}

func TestAStalledSessionDoesNotKeepAnotherSessionFromBeingRenewedOnALaterCycle(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	stuckRoot, okRoot := filepath.Join(scratch, "stuck"), filepath.Join(scratch, "ok")
	for _, directory := range []string{stuckRoot, okRoot} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The stuck session never answers about its AWS credentials (until the end
	// of the test). The other one's worker refuses its first install, so its
	// first renewal cycle fails and a second is needed.
	release := filepath.Join(scratch, "release-the-stuck-session")
	releaseOnCleanup(t, release)
	mustWrite(t, filepath.Join(okRoot, "install-fails"), "")
	coordinator := spawnCredentialSyncCoordinatorWithRenewalRetry(context.Background(), 200*time.Millisecond)
	defer coordinator.Close()
	coordinator.Handle.SetTargets([]core.CredentialSyncTarget{
		AwsSyncSessionNamed(home, stuckRoot, token, cli, "stuck-session", &release),
		AwsSyncSessionNamed(home, okRoot, token, cli, "ok-session", nil),
	})

	// First cycle: the other session's install fails and says so.
	waitForResult(t, coordinator, 20*time.Second, "the first renewal cycle reported its failure", func(result core.CredentialSyncResult) bool {
		return result.Partial && slices.ContainsFunc(result.Failures(), func(failure core.CredentialSyncFailure) bool {
			return failure.SessionID == "ok-session"
		})
	})
	waitFor(t, "the stuck session's cycle reached its worker", func() bool { return exists(filepath.Join(stuckRoot, "waiting")) })

	// Second cycle, with the stuck session still stuck: renewed.
	if err := os.Remove(filepath.Join(okRoot, "install-fails")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the stalled session kept the other one from being renewed", func() bool { return exists(filepath.Join(okRoot, "aws")) })
	if exists(filepath.Join(stuckRoot, "aws")) {
		t.Fatal("the stuck session was given credentials")
	}
	// Its cycle ends once it has written to its folder, which the test removes.
	mustWrite(t, release, "")
	waitForResult(t, coordinator, 20*time.Second, "the released session's renewal ended", func(result core.CredentialSyncResult) bool {
		return result.Partial && slices.ContainsFunc(result.Outcomes, func(outcome core.CredentialSyncOutcome) bool {
			return outcome.SessionID == "stuck-session"
		})
	})
}

// A triggered session's renewal can stall in STS or behind its actor. The
// trigger's answer waits for it, but the profile's slot does not: the profile's
// other syncs (login, GitHub token, skills) run meanwhile.
func TestAStalledTriggeredRenewalDoesNotHoldTheProfilesOtherSyncs(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat-1")
	// An `aws` that does not answer until `release` exists.
	cli := GrantingAwsCli(scratch)
	started, release := filepath.Join(scratch, "sts-started"), filepath.Join(scratch, "sts-release")
	stallingAwsCli(t, cli, scratch, started, release)
	releaseOnCleanup(t, release)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "stalled", nil)
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	handle := coordinator.Handle
	handle.SetTargets([]core.CredentialSyncTarget{target})
	github := filepath.Join(root, "github")
	githubIs := func(text string) func() bool {
		return func() bool {
			held, err := os.ReadFile(github)
			return err == nil && string(held) == text
		}
	}
	// The profile's first pass ran, and the renewal is stuck in STS.
	waitFor(t, "the first pass", func() bool { return exists(github) })
	waitFor(t, "the STS call", func() bool { return exists(started) })

	// An authentication failure in the session wakes its renewal. The pass for
	// the trigger pushes the new token and ends; the renewal has not.
	mustWrite(t, token, "pat-2")
	handle.SyncProfileNow(target.ProfileID, authFailureCause("stalled"))
	waitFor(t, "the trigger's pass", githubIs("pat-2"))

	// A second sync of the same profile runs while the renewal still waits.
	mustWrite(t, token, "pat-3")
	handle.SyncProfileNow(target.ProfileID, nil)
	waitFor(t, "the second sync", githubIs("pat-3"))
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("the stalled renewal finished")
	}
	for {
		result, ok := coordinator.TryResult()
		if !ok {
			break
		}
		if result.Trigger != nil {
			t.Fatalf("the trigger was answered before its renewal ended: %#v", result)
		}
	}

	// The renewal ends; the trigger's answer arrives, with the renewal in it.
	mustWrite(t, release, "")
	answered := waitForResult(t, coordinator, 20*time.Second, "the trigger's answer arrived once the renewal ended", func(result core.CredentialSyncResult) bool {
		return result.Trigger != nil
	})
	// The stalled cycle installed the credentials and reported that itself;
	// the woken cycle after it found them current. Both ended without failure.
	if !exists(filepath.Join(root, "aws")) {
		t.Fatal("the credentials were not installed")
	}
	if failures := answered.Failures(); len(failures) != 0 {
		t.Fatalf("%#v", answered)
	}
	if !slices.ContainsFunc(answered.Outcomes, func(outcome core.CredentialSyncOutcome) bool { return outcome.SessionID == "stalled" }) {
		t.Fatalf("%#v", answered)
	}
}

// A renewal task stopped while its job waits on the session's actor takes the
// job's hold with it (the actor drops the job unrun); stopped while the actor
// is already running the job, the hold stays with the job until it ends, so a
// replacement task's job never overlaps it.
func TestAStoppedRenewalsJobIsDroppedIfQueuedAndFinishesIfRunning(t *testing.T) {
	requireGithubApp(t)
	ctx := context.Background()
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(scratch, "release-the-worker")
	// The worker holds its first AWS answer until `release` exists.
	target := AwsSyncSessionNamed(home, root, token, cli, SessionID, &release)
	session := target.SessionID
	// The job, if it ran, would withdraw these.
	mustWrite(t, filepath.Join(root, "aws"), "host credentials")
	var steps SessionSteps
	queue := func() (*CredentialSyncJob, *async.OneshotReceiver[async.Result[SessionSync]], *QueuedJob) {
		t.Helper()
		work := SyncWorkAws{Aws: AwsSyncUnavailable{Error: "no credentials", ScopedRequired: true}}
		turn, err := steps.Enter(ctx, session)
		if err != nil {
			t.Fatal(err)
		}
		return QueueCredentialSyncJob(target, work, NewJobHold(turn, nil))
	}

	// Queued: the awaiting task stops, the hold is released at once, and the
	// actor, when it gets to the job, drops it.
	job, response, queued := queue()
	response.Drop()
	queued.Close()
	within, cancel := context.WithTimeout(ctx, 5*time.Second)
	turn, err := steps.Enter(within, session)
	cancel()
	if err != nil {
		t.Fatalf("the install lock was not released with the abandoned job: %v", err)
	}
	turn.Release()
	client, err := ConnectRelayClient(ctx, &target.Spec, session)
	if err != nil {
		t.Fatal(err)
	}
	job.Run(ctx, client)
	if !exists(filepath.Join(root, "aws")) {
		t.Fatal("an abandoned job ran")
	}
	client.Close()

	// Running: the awaiting task stops while the actor talks to the worker. The
	// job keeps the session until it ends.
	job, response, queued = queue()
	client, err = ConnectRelayClient(ctx, &target.Spec, session)
	if err != nil {
		t.Fatal(err)
	}
	running := make(chan struct{})
	go func() {
		defer close(running)
		job.Run(ctx, client)
	}()
	waitFor(t, "the job reached the worker", func() bool { return exists(filepath.Join(root, "waiting")) })
	response.Drop()
	queued.Close()
	within, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
	turn, err = steps.Enter(within, session)
	cancel()
	if err == nil {
		turn.Release()
		t.Fatal("a running job lost its install lock")
	}
	mustWrite(t, release, "")
	<-running
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("the running job did not finish its work")
	}
	client.Close()
}

// A renewal stopped (its target changed) before it answered a trigger leaves
// the renewal's outcome unknown, and the trigger's answer says so.
func TestATriggerWhoseRenewalIsStoppedReportsTheOutcomeAsUnknown(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	started, release := filepath.Join(scratch, "sts-started"), filepath.Join(scratch, "sts-release")
	stallingAwsCli(t, cli, scratch, started, release)
	releaseOnCleanup(t, release)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "replaced", nil)
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	handle := coordinator.Handle
	handle.SetTargets([]core.CredentialSyncTarget{target})
	github := filepath.Join(root, "github")
	waitFor(t, "the first pass", func() bool { return exists(github) })
	waitFor(t, "the STS call", func() bool { return exists(started) })
	// The trigger's pass runs (so its wake has been sent to the renewal, which
	// is stuck in STS).
	mustWrite(t, token, "pat-2")
	handle.SyncProfileNow(target.ProfileID, authFailureCause("replaced"))
	waitFor(t, "the trigger's pass", func() bool {
		held, err := os.ReadFile(github)
		return err == nil && string(held) == "pat-2"
	})

	// The role is edited: the stalled renewal's task is replaced, and the wake
	// it never answered is dropped with it.
	changed := target
	source := *target.AwsCredentials
	source.Environment = maps.Clone(source.Environment)
	source.Environment["AWS_REGION"] = "us-east-2"
	changed.AwsCredentials = &source
	handle.SetTargets([]core.CredentialSyncTarget{changed})
	answered := waitForResult(t, coordinator, 20*time.Second, "the trigger was answered", func(result core.CredentialSyncResult) bool {
		return result.Trigger != nil
	})
	var details []string
	for _, failure := range answered.Failures() {
		details = append(details, failure.Detail)
	}
	if failure := strings.Join(details, "; "); !strings.Contains(failure, "is unknown") {
		t.Fatalf("%#v", answered)
	}
}

// A mint that has to call AWS can take as long as it takes, so credentials that
// do not match a newly configured role are withdrawn before it starts, not
// after it returns, and the step says the replacement is pending.
func TestObsoleteCredentialsAreWithdrawnBeforeAStuckMintAndTheStepSaysSo(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	started, release := filepath.Join(scratch, "sts-started"), filepath.Join(scratch, "sts-release")
	stallingAwsCli(t, cli, scratch, started, release)
	releaseOnCleanup(t, release)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// A running session holding the host's own credentials, from before the
	// role was configured.
	mustWrite(t, filepath.Join(root, "aws"), `{"Version":1,"AccessKeyId":"AKIA"}`)
	target := AwsSyncSessionNamed(home, root, token, cli, "obsolete", nil)
	results := async.NewUnbounded[core.CredentialSyncResult]()
	env := RenewalEnv{
		Relays:   SessionRelaysDirect{},
		Installs: &SessionSteps{},
		Results:  results,
		Retry:    100 * time.Millisecond,
	}
	wakes := async.NewUnbounded[RenewalWake]()
	renewalCtx, stopRenewal := context.WithCancel(context.Background())
	renewalDone := make(chan struct{})
	go func() {
		defer close(renewalDone)
		RenewSessionAws(renewalCtx, env, target, wakes)
	}()
	defer func() {
		stopRenewal()
		<-renewalDone
	}()
	next := func(description string) core.CredentialSyncResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		result, ok := results.Recv(ctx)
		if !ok {
			t.Fatal(description)
		}
		return result
	}

	// The credentials are withdrawn and the step says why, while STS has not
	// answered (the mint is still waiting on it).
	interim := next("the withdrawal was reported before the mint returned")
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("obsolete credentials were kept")
	}
	if exists(release) {
		t.Fatal("the mint had been released")
	}
	if !interim.Partial {
		t.Fatalf("%#v", interim)
	}
	outcome := interim.Outcomes[0]
	requireEqual(t, []core.CredentialSyncAction{core.CredentialSyncActionAwsCredentialsRemoved}, outcome.Actions, "actions")
	if outcome.Failure != nil {
		t.Fatalf("%s", *outcome.Failure)
	}
	failure, _ := outcome.FailureText()
	if !strings.Contains(failure, "withdrawn") || !strings.Contains(failure, "until new role-scoped") {
		t.Fatalf("%s", failure)
	}

	// The mint returns: the new credentials are installed and the failure ends.
	mustWrite(t, release, "")
	seen := []core.CredentialSyncResult{interim}
	var done core.CredentialSyncResult
	for {
		result := next("the cycle ended")
		seen = append(seen, result)
		if len(result.Failures()) == 0 {
			done = result
			break
		}
	}
	if !awsPushed(&done, "obsolete") {
		t.Fatalf("%#v", done)
	}
	// The withdrawal is reported once, by the interim result, not again in the
	// cycle's own.
	removals := 0
	for _, result := range seen {
		for _, outcome := range result.Outcomes {
			if outcome.Failure == nil && slices.Contains(outcome.Actions, core.CredentialSyncActionAwsCredentialsRemoved) {
				removals++
			}
		}
	}
	if removals != 1 {
		t.Fatalf("%#v", seen)
	}
	if !exists(filepath.Join(root, "aws")) {
		t.Fatal("the new credentials were not installed")
	}
}

// A mint belongs to the renewal task that awaits it. When the task is
// superseded (its target changed, though not the role or the environment the
// cache is keyed by), the helper it started is terminated, so the cache
// entry's lock is released and the replacement is not left waiting on a helper
// nobody wants.
//
// Hard-won: 42c9f2103: the renewal teardown test assumed /proc on macOS.
func TestUnscopedAwsHelperCancelsWithoutHoldingUpProfileSync(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	exported := filepath.Join(scratch, "exported.json")
	mustWrite(t, exported, `{"Version":1,"AccessKeyId":"key","SecretAccessKey":"secret"}`)
	pids, release := filepath.Join(scratch, "helper-pids"), filepath.Join(scratch, "helper-release")
	StandInProgram(cli, "aws", core.TestPythonGate(t)+fmt.Sprintf(
		"note(%+q, str(os.getpid()))\nwait_for_file(%+q)\nemit(%+q)\n",
		pids, release, exported))
	releaseOnCleanup(t, release)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "superseded", nil)
	source := *target.AwsCredentials
	source.Role = nil
	target.AwsCredentials = &source
	target.Harness = core.HarnessKindCodex
	target.SkipsLoginFileSync = false
	login := codexLogin(t, "2026-09-25T20:00:00Z")
	if err := os.WriteFile(filepath.Join(home, "auth.json"), login, 0o644); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "slopcop"), "old login")
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	handle := coordinator.Handle
	handle.SetTargets([]core.CredentialSyncTarget{target})
	helperPids := func() []uint32 {
		text, _ := os.ReadFile(pids)
		var found []uint32
		for _, line := range strings.Split(string(text), "\n") {
			if pid, err := strconv.ParseUint(strings.TrimSpace(line), 10, 32); err == nil {
				found = append(found, uint32(pid))
			}
		}
		return found
	}
	waitFor(t, "the first helper", func() bool { return len(helperPids()) == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pass := reconcileProfileGuarded(ctx, directAccess(), []core.CredentialSyncTarget{target}, nil,
		func() (*core.SlopcopLogin, error) { return nil, nil })
	if ctx.Err() != nil {
		t.Fatal("profile pass completed while AWS was blocked")
	}
	for _, outcome := range pass {
		if len(outcome.StepFailures) != 0 {
			t.Fatalf("%#v", pass)
		}
	}
	received, err := os.ReadFile(filepath.Join(root, "login"))
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, login, received, "the login")
	if !exists(filepath.Join(root, "skills")) {
		t.Fatal("skills were not pushed")
	}
	github, err := os.ReadFile(filepath.Join(root, "github"))
	if err != nil || string(github) != "pat" {
		t.Fatalf("GitHub token: %q, %v", github, err)
	}
	if exists(filepath.Join(root, "slopcop")) {
		t.Fatal("the slopcop login was kept")
	}
	stuck := helperPids()[0]
	birth, err := core.ProcessBirthIdentity(stuck)
	if err != nil {
		t.Fatalf("the first helper is still running: %v", err)
	}

	// The target changes without changing what the cache is keyed by: the task
	// is replaced, and its helper is terminated with it.
	changed := target
	changed.SkipsLoginFileSync = !changed.SkipsLoginFileSync
	handle.SetTargets([]core.CredentialSyncTarget{changed})
	waitFor(t, "the replacement's helper", func() bool { return len(helperPids()) == 2 })
	waitFor(t, "the superseded helper to end", func() bool {
		current, err := core.ProcessBirthIdentity(stuck)
		return err != nil || current != birth
	})
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("credentials were installed")
	}

	// The replacement mints once the helper answers.
	mustWrite(t, release, "")
	waitFor(t, "the replacement's credentials", func() bool { return exists(filepath.Join(root, "aws")) })
}

// A worker-side edit cannot change the installed profile or the mint identity.
func TestASessionThatEditsItsAwsConfigurationStillGetsOnlyRoleScopedCredentials(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	args := filepath.Join(scratch, "assume-role-args")
	StandInProgram(cli, "aws", fmt.Sprintf("note(%+q, \" \".join(sys.argv[1:]))\nemit(%+q)\n",
		args, filepath.Join(scratch, "granted.json")))
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "edited", nil)
	source := *target.AwsCredentials
	source.Environment = maps.Clone(source.Environment)
	source.Environment["AWS_PROFILE"] = "team"
	target.AwsCredentials = &source
	// The session renamed the profile section in its own AWS configuration,
	// hoping the sync would act for a host profile it picked.
	mustWrite(t, filepath.Join(root, "aws-config"), "[profile victim]\ncredential_process = cat /nonexistent\n")

	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)

	for _, outcome := range outcomes {
		if len(outcome.StepFailures) != 0 {
			t.Fatalf("%#v", outcomes)
		}
	}
	// The mint ran as the host's selection, never as a name from the session.
	mintedAs, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mintedAs), "--profile team") {
		t.Fatalf("%s", mintedAs)
	}
	if strings.Contains(string(mintedAs), "victim") {
		t.Fatalf("%s", mintedAs)
	}
	// Renewal installs under the originally staged name.
	installedBytes, err := os.ReadFile(filepath.Join(root, "aws"))
	if err != nil {
		t.Fatal(err)
	}
	var installed map[string]any
	if err := json.Unmarshal(installedBytes, &installed); err != nil {
		t.Fatal(err)
	}
	if installed["Profile"] != "team" {
		t.Fatalf("profile: %v", installed["Profile"])
	}
	scope, err := os.ReadFile(filepath.Join(root, "aws-scope.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(scope), "arn:aws:iam::123456789012:role/mj-bedrock") {
		t.Fatalf("%s", scope)
	}
}

// A session can delete or damage its own AWS configuration, so withdrawing the
// credentials that do not match the role must not wait on reading the profile
// name from it. The withdrawal comes first and a mint failure is reported.
func TestASessionThatBreaksItsAwsConfigurationStillHasHostCredentialsWithdrawn(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	started := filepath.Join(scratch, "sts-started")
	StandInProgram(cli, "aws", fmt.Sprintf("open(%+q, \"a\").close()\nsys.exit(1)\n", started))
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "broken", nil)
	hostCredentials := `{"Version":1,"AccessKeyId":"AKIA"}`

	invalidHeader := "[profile ]\n"
	for _, test := range []struct {
		name   string
		config *string
	}{{"deleted", nil}, {"invalid header", &invalidHeader}} {
		mustWrite(t, filepath.Join(root, "aws"), hostCredentials)
		if test.config != nil {
			mustWrite(t, filepath.Join(root, "aws-config"), *test.config)
		} else if err := os.Remove(filepath.Join(root, "aws-config")); err != nil {
			t.Fatal(err)
		}

		outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)

		if exists(filepath.Join(root, "aws")) {
			t.Fatalf("%s: host credentials stayed", test.name)
		}
		failure, _ := outcomes[0].FailureText()
		if !strings.Contains(failure, "AWS credentials") {
			t.Fatalf("%s: %s", test.name, failure)
		}
		if outcomes[0].Failure != nil || !slices.Contains(outcomes[0].Actions, core.CredentialSyncActionAwsCredentialsRemoved) {
			t.Fatalf("%s: %#v", test.name, outcomes)
		}
		if !exists(started) {
			t.Fatalf("%s: AWS helper was not invoked", test.name)
		}
	}
}

// A role configured for a profile means no session of that profile keeps
// credentials that do not match the role, whether or not the profile still
// authenticates with the AWS credential chain: that decides only whether
// anything is minted.
func TestARoleOnAProfileThatIsNotBedrockStillWithdrawsHostCredentials(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	root := t.TempDir()
	token := filepath.Join(root, "token-source")
	mustWrite(t, token, "pat")
	// Minting would be refused with AccessDenied; it must not be tried.
	cli := refusingAwsCli(t, root)
	if err := os.WriteFile(filepath.Join(root, "aws"), []byte(`{"Version":1,"AccessKeyId":"AKIA"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSession(home, root, token, cli)
	source := *target.AwsCredentials
	source.Mints = false
	target.AwsCredentials = &source

	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)

	if exists(filepath.Join(root, "aws")) {
		t.Fatalf("%#v", outcomes)
	}
	if outcomes[0].Failure != nil || !slices.Contains(outcomes[0].Actions, core.CredentialSyncActionAwsCredentialsRemoved) {
		t.Fatalf("%#v", outcomes)
	}
	if len(outcomes[0].StepFailures) != 0 {
		t.Fatalf("%#v", outcomes)
	}
}

// A renewal task that ends on its own (it panics) is noticed at the next sync,
// reported as the session's failure, and replaced; a trigger that wakes it
// meanwhile is told the renewal's outcome is unknown, not left without an
// answer.
func TestARenewalTaskThatPanicsIsReportedAndReplacedAtTheNextSync(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "panicking", nil)
	results := async.NewUnbounded[core.CredentialSyncResult]()
	env := RenewalEnv{
		Relays:   SessionRelaysDirect{},
		Installs: &SessionSteps{},
		Results:  results,
		Retry:    100 * time.Millisecond,
	}
	// The session's task, which dies as soon as it runs and drops what it
	// listened on.
	wakes := async.NewUnbounded[RenewalWake]()
	dying := core.Spawn(func() struct{} {
		defer wakes.Close()
		panic("renewal task panicked on purpose")
	})
	tasks := renewalTasksWithTask(&target, dying, func() {}, wakes)
	defer tasks.Close()
	for tasks.isRunning("panicking") {
		time.Sleep(10 * time.Millisecond)
	}

	// A trigger arrives before the next sync: it has no live task to answer it.
	answer := tasks.Wake("panicking")
	if answer == nil {
		t.Fatal("the session has a task")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := answer.Recv(ctx); err == nil {
		t.Fatal("a dead task answered")
	}

	tasks.Sync(context.Background(), []core.CredentialSyncTarget{target}, &env)

	reported, ok := results.Recv(ctx)
	if !ok {
		t.Fatal("the stopped task was reported")
	}
	if !reported.Partial {
		t.Fatalf("%#v", reported)
	}
	failure, _ := reported.Outcomes[0].FailureText()
	if !strings.Contains(failure, "renewal task stopped") || !strings.Contains(failure, "panicked") {
		t.Fatalf("%s", failure)
	}
	if reported.Outcomes[0].StepFailures[0].Step != core.SyncStepAws {
		t.Fatalf("step: %v", reported.Outcomes[0].StepFailures[0].Step)
	}
	// Replaced: the new task runs its cycle and installs the credentials.
	if !tasks.isRunning("panicking") {
		t.Fatal("the task was not replaced")
	}
	waitFor(t, "the replacement task renewed the credentials", func() bool { return exists(filepath.Join(root, "aws")) })
}

// Failed renewals back off, doubling from the retry interval up to the
// credentials' half-life, so a permanent failure does not call STS and the
// worker once a minute for the life of the session.
func TestRenewalRetriesDoubleUpToTheCredentialHalfLife(t *testing.T) {
	minute := time.Minute
	role := RoleConfig()
	limit := targets.CredentialHalfLife(&role)
	if limit != 1800*time.Second {
		t.Fatalf("AWS's one-hour default: %v", limit)
	}
	var delays []int
	for failures := range uint32(8) {
		delays = append(delays, int(RetryDelay(minute, failures, limit, nil)/time.Second))
	}
	requireEqual(t, []int{60, 120, 240, 480, 960, 1800, 1800, 1800}, delays, "delays")
	// A configured lifetime sets the limit; a limit under the base is the base.
	short := role
	seconds := uint32(900)
	short.DurationSeconds = &seconds
	if got := targets.CredentialHalfLife(&short); got != 450*time.Second {
		t.Fatalf("half-life: %v", got)
	}
	if got := RetryDelay(minute, 5, 0, nil); got != minute {
		t.Fatalf("delay: %v", got)
	}
	// While the credentials are valid, the delay never reaches past half of
	// what they have left. One-hour credentials whose renewals fail from the
	// half-life on (minutes 30, 31, 33, 37 and 45) would otherwise next be
	// tried at minute 61, after they expired at 60.
	expiry := 3600 * time.Second
	attempts := []time.Duration{30 * 60 * time.Second}
	for failures := uint32(0); ; failures++ {
		now := attempts[len(attempts)-1]
		var remaining *time.Duration
		if left := expiry - now; left > 0 {
			remaining = &left
		}
		next := now + RetryDelay(minute, failures, limit, remaining)
		if next >= expiry {
			break
		}
		attempts = append(attempts, next)
	}
	var minutes []float64
	for _, attempt := range attempts[:min(6, len(attempts))] {
		minutes = append(minutes, attempt.Seconds()/60.0)
	}
	if len(minutes) < 5 || !slices.Equal(minutes[:5], []float64{30.0, 31.0, 33.0, 37.0, 45.0}) {
		t.Fatalf("%v", minutes)
	}
	// The attempt after minute 45 lands before the credentials expire, and the
	// attempts keep closing in, a minute apart at the end, until they do.
	if len(attempts) < 6 || !(attempts[5] > attempts[4] && attempts[5] < expiry) {
		t.Fatalf("%v", attempts)
	}
	if attempts[len(attempts)-1]+minute < expiry {
		t.Fatalf("attempts stopped well before the expiry: %v", attempts)
	}
	// Once they have expired, the backoff stands.
	if got := RetryDelay(minute, 5, limit, nil); got != 1800*time.Second {
		t.Fatalf("delay: %v", got)
	}

	// Any number of failures stays within the limit.
	if got := RetryDelay(minute, ^uint32(0), limit, nil); got != limit {
		t.Fatalf("delay: %v", got)
	}
}

// An authentication failure may mean the session's credentials are no longer
// good: the session's renewal task renews at once instead of at half the
// credentials' lifetime, and the trigger's result says what it did.
func TestAnAuthTriggerReinstallsDeletedScopedCredentialsAtOnce(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	// Granted for decades: only the trigger can make the renewal early.
	cli := GrantingAwsCli(scratch)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := AwsSyncSessionNamed(home, root, token, cli, "auth-session", nil)
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	handle := coordinator.Handle
	handle.SetTargets([]core.CredentialSyncTarget{target})
	waitForResult(t, coordinator, 20*time.Second, "the first install was reported", func(result core.CredentialSyncResult) bool {
		return result.Partial && awsPushed(&result, "auth-session")
	})

	// The worker lost them (a replaced worker, a cleared home).
	for _, name := range []string{"aws", "aws-scope.json"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	handle.SyncProfileNow(target.ProfileID, authFailureCause("auth-session"))
	triggered := waitForResult(t, coordinator, 20*time.Second, "the trigger's result arrived", func(result core.CredentialSyncResult) bool {
		return result.Trigger != nil
	})
	if !exists(filepath.Join(root, "aws")) {
		t.Fatal("the credentials were not reinstalled")
	}
	if !exists(filepath.Join(root, "aws-scope.json")) {
		t.Fatal("the scope record was not rewritten")
	}
	if !awsPushed(&triggered, "auth-session") {
		t.Fatalf("%#v", triggered)
	}
	if triggered.Partial {
		t.Fatalf("%#v", triggered)
	}
}

// The lock map has an entry per session only while the session's lock is held
// or awaited, and removing a finished entry never lets a waiter and a newcomer
// hold the session at once.
func TestSessionTurnsAreExclusiveAndLeaveNoEntryBehind(t *testing.T) {
	ctx := context.Background()
	var steps SessionSteps
	var turns []*SessionTurn
	for session := range 2000 {
		turn, err := steps.Enter(ctx, fmt.Sprintf("session-%d", session))
		if err != nil {
			t.Fatal(err)
		}
		turns = append(turns, turn)
	}
	if steps.tracked() != 2000 {
		t.Fatalf("tracked: %d", steps.tracked())
	}
	for _, turn := range turns {
		turn.Release()
	}
	if steps.tracked() != 0 {
		t.Fatalf("tracked: %d", steps.tracked())
	}

	// A holds; B waits; A releases. The entry must survive for B, so that C
	// still finds the lock B holds.
	first, err := steps.Enter(ctx, "shared")
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan *SessionTurn, 1)
	go func() {
		turn, err := steps.Enter(ctx, "shared")
		if err != nil {
			t.Error(err)
		}
		waiting <- turn
	}()
	// B has taken its place in the line once the lock counts two.
	waitFor(t, "the waiter to queue", func() bool {
		steps.mu.Lock()
		defer steps.mu.Unlock()
		lock, ok := steps.locks["shared"]
		return ok && lock.refs == 2
	})
	first.Release()
	second := <-waiting
	within, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	newcomer, err := steps.Enter(within, "shared")
	cancel()
	if err == nil {
		newcomer.Release()
		t.Fatal("a newcomer entered while the waiter held the session")
	}
	second.Release()
	if steps.tracked() != 0 {
		t.Fatalf("tracked: %d", steps.tracked())
	}

	// A waiter that gives up leaves nothing behind either.
	held, err := steps.Enter(ctx, "abandoned")
	if err != nil {
		t.Fatal(err)
	}
	within, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
	if turn, err := steps.Enter(within, "abandoned"); err == nil {
		turn.Release()
		t.Fatal("a second holder entered")
	}
	cancel()
	held.Release()
	if steps.tracked() != 0 {
		t.Fatalf("tracked: %d", steps.tracked())
	}
}

func TestAFailedLoginStepKeepsTheAwsStepsActionsInTheOutcome(t *testing.T) {
	disconnected := "worker proxy disconnected"
	outcomes := map[string]*core.CredentialSyncOutcome{
		"session": {SessionID: "session", Failure: &disconnected, StepFailures: []core.StepFailure{}},
	}

	MergeStepOutcome(outcomes, "session", []core.CredentialSyncAction{core.CredentialSyncActionPushed}, nil)

	merged := outcomes["session"]
	if merged.Failure != nil {
		t.Fatalf("the failure stayed whole: %s", *merged.Failure)
	}
	requireEqual(t, []core.CredentialSyncAction{core.CredentialSyncActionPushed}, merged.Actions, "actions")
	if text, ok := merged.FailureText(); !ok || text != "worker proxy disconnected" {
		t.Fatalf("%q", text)
	}
	// A connection error is the session's, not the harness login's: it is
	// reported without a step.
	result := core.CredentialSyncResult{ProfileID: "work", Outcomes: []core.CredentialSyncOutcome{*merged}}
	requireEqual(t, []core.CredentialSyncFailure{{SessionID: "session", Step: nil, Detail: "worker proxy disconnected"}}, result.Failures(), "failures")
}

func TestAWorkerBeforeProtocol55IsLeftToTheAutomaticUpgradeAndThenWithdrawn(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	root := t.TempDir()
	token := filepath.Join(root, "token-source")
	mustWrite(t, token, "pat")
	if err := os.WriteFile(filepath.Join(root, "aws"), []byte(`{"Version":1,"AccessKeyId":"AKIA"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cli := refusingAwsCli(t, root)
	old := AwsSyncSession(home, root, token, cli)
	// The relay fixture's protocol is its fourth argument.
	old.Spec.Args[3] = "54"

	outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{old}, nil)

	// Nothing is asked of the person. The worker upgrade coordinator replaces a
	// worker whose build differs from the controller's when its session is
	// idle (`worker_upgrade::tests`: a quiet session with an old build is due,
	// a busy one waits), keeping the home.
	failure, _ := outcomes[0].FailureText()
	if !strings.Contains(failure, "replacing that worker automatically") {
		t.Fatalf("%s", failure)
	}
	if strings.Contains(failure, "restart") {
		t.Fatalf("no manual step: %s", failure)
	}
	// A role-scoped renewal needs the worker's staged profile, which a worker
	// before protocol 55 cannot report, so nothing is minted and the one
	// failure says so; the old worker cannot withdraw either.
	if len(outcomes[0].StepFailures) != 1 {
		t.Fatalf("%s", failure)
	}
	if !strings.Contains(failure, "predates withdrawing AWS credentials") {
		t.Fatalf("%s", failure)
	}
	if !exists(filepath.Join(root, "aws")) {
		t.Fatal("an old worker cannot withdraw")
	}

	// On the replacement, the same session's next pass withdraws.
	current := AwsSyncSession(home, root, token, cli)
	reconcileProfile(context.Background(), []core.CredentialSyncTarget{current}, nil)
	if exists(filepath.Join(root, "aws")) {
		t.Fatal("the replacement kept the credentials")
	}
}

func TestTheCoordinatorRunsATriggerForAHeldSessionOnceItIsFree(t *testing.T) {
	requireGithubApp(t)
	home := t.TempDir()
	scratch := t.TempDir()
	token := filepath.Join(scratch, "token-source")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	root := filepath.Join(scratch, "session")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// The first pass holds the session until this file exists.
	release := filepath.Join(scratch, "release")
	releaseOnCleanup(t, release)
	target := AwsSyncSessionNamed(home, root, token, cli, "held-session", &release)
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	handle := coordinator.Handle
	handle.SetTargets([]core.CredentialSyncTarget{target})
	// The worker announces that it is handling the first pass's request.
	deadline := time.Now().Add(10 * time.Second)
	for !exists(filepath.Join(root, "waiting")) {
		if time.Now().After(deadline) {
			t.Fatal("the first pass reached the session")
		}
		time.Sleep(20 * time.Millisecond)
	}
	handle.SyncProfileNow("work", authFailureCause("held-session"))
	mustWrite(t, release, "")

	result := waitForResult(t, coordinator, 30*time.Second, "the trigger was dropped", func(result core.CredentialSyncResult) bool {
		return result.Trigger != nil
	})
	if !slices.ContainsFunc(result.Outcomes, func(outcome core.CredentialSyncOutcome) bool { return outcome.SessionID == "held-session" }) {
		t.Fatalf("%#v", result)
	}
}

// #1160: a sync that a session's auth failure asked for says whether it
// reached that session, even when the session's login already matched the
// profile's. That match is what shows the profile's own login is the one the
// provider refused, so a spawn on the profile can be refused at once. A
// periodic sync still leaves sessions that agreed out of its outcomes.
//
// Hard-won: 1b077959: refused profile logins left sub-agent failures unrecognized and retriggered.
func TestATriggeredSyncReportsTheSessionItReachedWithNothingToChange(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	received := filepath.Join(scratch, "received")
	mustWrite(t, filepath.Join(home, "auth.json"), string(codexLogin(t, "2026-09-25T20:00:00.000Z")))
	target := codexSyncTarget(t, home, SessionID, "2026-09-25T20:00:00.000Z", received)

	session := SessionID
	triggered := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, &session)
	unchanged := core.LoginIdentity(core.HarnessKindCodex, codexLogin(t, "2026-09-25T20:00:00.000Z"))
	requireEqual(t, []core.CredentialSyncOutcome{{
		UnchangedLogin:     unchanged,
		CurrentAccessToken: nil,
		SessionID:          SessionID,
		Actions:            []core.CredentialSyncAction{},
		StepFailures:       []core.StepFailure{},
	}}, triggered, "the triggered sync's outcomes")
	if exists(received) {
		t.Fatal("nothing was pushed")
	}

	periodic := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)
	if len(periodic) != 0 {
		t.Fatalf("%#v", periodic)
	}
}

// #1160: after `mj login` rewrote codex4's login, it was not clear that live
// sessions got it. The next periodic sync pushes the new file to every live
// session of the profile that still holds the old one, a sub-agent child as
// much as any other, without waiting for another failure.
func TestANewLoginIsPushedToEveryLiveSessionOfItsProfile(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	before := "2026-09-25T20:00:00.000Z"
	sessions := []string{"child-in-parent-container", "sibling"}
	var syncTargets []core.CredentialSyncTarget
	for _, session := range sessions {
		syncTargets = append(syncTargets, codexSyncTarget(t, home, session, before, filepath.Join(scratch, session)))
	}
	// `mj login` at 22:49:05Z.
	login := codexLogin(t, "2026-09-25T22:49:05.000Z")
	if err := os.WriteFile(filepath.Join(home, "auth.json"), login, 0o644); err != nil {
		t.Fatal(err)
	}

	outcomes := reconcileProfile(context.Background(), syncTargets, nil)

	var expected []core.CredentialSyncOutcome
	for _, session := range sessions {
		expected = append(expected, core.CredentialSyncOutcome{
			SessionID:    session,
			Actions:      []core.CredentialSyncAction{core.CredentialSyncActionPushed},
			StepFailures: []core.StepFailure{},
		})
	}
	requireEqual(t, expected, outcomes, "outcomes")
	for _, session := range sessions {
		held, err := os.ReadFile(filepath.Join(scratch, session))
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, login, held, session)
	}
}

// oldProtocolFixture is a relay that answers `hello` at the given protocol and
// then reads whatever the controller sends (a request written to it would be a
// defect).
func oldProtocolFixture(protocol uint32, relayVersion string) string {
	return core.PosixQuote(core.TestPython()) + fmt.Sprintf(` -c '
import json, sys
req = json.loads(sys.stdin.readline())
print(json.dumps({"request_id":req["request_id"], "protocol_version":%[1]d, "result":"ok", "payload":{"type":"hello", "data":{"negotiated":%[1]d, "relay_version":"%[2]s", "session_id":%[3]q}}}), flush=True)
sys.stdin.read()
'`, protocol, relayVersion, SessionID)
}

func TestCpuUsageSkipsProtocol28WithoutWritingARequest(t *testing.T) {
	ctx := context.Background()
	spec := core.NewCommandSpec("sh", []string{"-c", oldProtocolFixture(28, "cpu-old")}).WithPurpose("old CPU relay fixture")
	client, err := connectWithTimeout(ctx, &spec, SessionID, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	before := client.nextRequest
	usage, err := client.CPUUsage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if usage != nil {
		t.Fatalf("usage: %v", usage)
	}
	if client.nextRequest != before {
		t.Fatal("a request was written")
	}
}

func TestCommandRetentionSkipsProtocol72WithoutWritingARequest(t *testing.T) {
	ctx := context.Background()
	spec := core.NewCommandSpec("sh", []string{"-c", oldProtocolFixture(72, "retention-old")}).WithPurpose("old retention relay fixture")
	client, err := connectWithTimeout(ctx, &spec, SessionID, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	before := client.nextRequest
	status, err := client.CommandRetentionStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status != nil {
		t.Fatalf("status: %v", status)
	}
	operation := "move-operation"
	if err := client.UpdateCommandRetention(ctx, &operation, map[string]struct{}{"queued-config": {}}, false); err != nil {
		t.Fatal(err)
	}
	if err := client.UpdateCommandRetention(ctx, nil, map[string]struct{}{}, true); err != nil {
		t.Fatal(err)
	}
	_, err = client.LiveSessionBaseline(ctx)
	var unsupported LiveBaselineUnsupported
	if !errors.As(err, &unsupported) {
		t.Fatalf("%v", err)
	}
	if client.nextRequest != before {
		t.Fatal("a request was written")
	}
}

// Hard-won: adc0d368: a worker whose harness preparation failed rejected
// sub-agent polling, so its session could not sync, suspend or close.
func TestSubAgentPollingPreservesLegacyPreparationHandlingAndReportsFeedErrors(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		protocol uint32
		code     core.RelayErrorCode
		accepted bool
	}{
		{37, core.RelayErrorCodeInvalidState, true},
		{37, core.RelayErrorCodeInternal, false},
		{core.RelayProtocolVersion, core.RelayErrorCodeInvalidState, false},
		{core.RelayProtocolVersion, core.RelayErrorCodeInternal, false},
	} {
		rejection, err := core.SerdeJSON(core.RelayResponseEnvelope{
			RequestID:       "REQUEST_ID",
			ProtocolVersion: test.protocol,
			Body: core.RelayResponseBodyError{Error: core.RelayProtocolError{
				Code:      test.code,
				Message:   "harness preparation failed at harness-profile: missing staged Claude delegation server",
				Retryable: false,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		script := strings.NewReplacer(
			"@@REJECTION@@", strconv.Quote(string(rejection)),
			"@@PROTOCOL@@", strconv.FormatUint(uint64(test.protocol), 10),
			"@@SESSION@@", SessionID,
		).Replace(`
import json, sys
rejection = @@REJECTION@@
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": @@PROTOCOL@@, "relay_version": "preparation-fixture", "session_id": "@@SESSION@@"}}
        print(json.dumps({"request_id": req["request_id"], "protocol_version": @@PROTOCOL@@, "result": "ok", "payload": payload}), flush=True)
    elif method in ("subagent_requests", "poll_subagent_queue"):
        print(rejection.replace("REQUEST_ID", req["request_id"]), flush=True)
    else:
        raise AssertionError(method)
`)
		spec := core.NewCommandSpec(core.TestPython(), []string{"-c", script}).WithPurpose("failed preparation fixture")
		client, err := connectWithTimeout(ctx, &spec, SessionID, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := client.SubagentRequests(ctx)
		if test.accepted {
			if err != nil {
				t.Fatalf("protocol %d %s: %v", test.protocol, test.code, err)
			}
			if len(*snapshot.Requests.Get()) != 0 || len(*snapshot.Completions.Get()) != 0 {
				t.Fatalf("protocol %d %s: %#v", test.protocol, test.code, snapshot)
			}
		} else if err == nil {
			t.Fatalf("%s must still fail the sync", test.code)
		}
		client.Close()
	}
}

// Claims travel as one request and report exactly the IDs the worker still
// holds. A request withdrawn between the queue page and the claim is absent,
// which tells the dispatcher to retire it without executing anything.
func TestClaimSubagentRequestsReportsTheWorkersDurableClaim(t *testing.T) {
	ctx := context.Background()
	script := `
import json, sys
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": 101, "relay_version": "claim-fixture", "session_id": "claim-session"}}
    elif method == "claim_subagent_requests":
        ids = req["request"]["params"]["request_ids"]
        assert ids == ["claimed", "withdrawn"], ids
        payload = {"type": "subagent_requests_claimed", "data": {"claimed": ["claimed"], "peer_accepted_request_ids": ["claimed"]}}
    else:
        raise AssertionError(method)
    print(json.dumps({"request_id": req["request_id"], "protocol_version": 101, "result": "ok", "payload": payload}), flush=True)
`
	spec := core.NewCommandSpec(core.TestPython(), []string{"-c", script}).WithPurpose("claim fixture")
	client, err := connectWithTimeout(ctx, &spec, "claim-session", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	claim, err := client.ClaimSubagentRequests(ctx, []string{"claimed", "withdrawn"})
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, []string{"claimed"}, claim.Claimed, "claimed")
	requireEqual(t, []string{"claimed"}, claim.PeerAcceptedRequestIDs, "peer accepted")
	if claim.PeerMayHaveDeliveredRequestIDs != nil || len(claim.PeerEventKeys) != 0 {
		t.Fatalf("unexpected peer delivery detail: %v, %v", claim.PeerMayHaveDeliveredRequestIDs, claim.PeerEventKeys)
	}
}

// Hard-won: 549a6571e4: oversized list answers could never leave the retry queue.
// The Rust original drives this through the daemon's delivery path in
// controller_tests/session_manager.rs, which is not ported; here the peer
// checks the rewritten completion on the wire, which is what the guard
// changes. Quotes also exercise the additional JSON escaping in the frame.
func TestOversizedSubagentCompletionIsRewrittenToAFrameLimitError(t *testing.T) {
	ctx := context.Background()
	script := `
import json, sys
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": 101, "relay_version": "oversized-fixture", "session_id": "oversized-session"}}
    elif method == "complete_subagent_request":
        result = req["request"]["params"]["result"]
        assert result["request_id"] == "oversized-answer", result["request_id"]
        assert result["is_error"] is True, result
        assert "frame limit" in result["message"], result["message"][:200]
        assert len(result["message"]) < 1000, len(result["message"])
        payload = {"type": "subagent_request_completed_with_delivery", "data": {"delivered_to_waiter": True}}
    else:
        raise AssertionError(method)
    print(json.dumps({"request_id": req["request_id"], "protocol_version": 101, "result": "ok", "payload": payload}), flush=True)
`
	spec := core.NewCommandSpec(core.TestPython(), []string{"-c", script}).WithPurpose("oversized completion fixture")
	client, err := connectWithTimeout(ctx, &spec, "oversized-session", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	delivered, err := client.CompleteSubagentRequest(ctx, core.SubagentToolResult{
		RequestID:     "oversized-answer",
		CompletedAtMs: 0,
		IsError:       false,
		Message:       strings.Repeat("\"", core.MaxFrameBytes),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !delivered {
		t.Fatal("the rewritten completion was not delivered")
	}
}

func TestProjectMemoryWireFormatTracksWorkerProtocolAndDecodesBothForms(t *testing.T) {
	ctx := context.Background()
	tree := core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": strings.Repeat("memory notes\n", 250_000)}}
	// An independent Python peer checks both request variants and supplies each
	// response encoding, even when it differs from the negotiated one.
	script := `
import base64, gzip, json, sys
protocol, session, response_compressed = int(sys.argv[1]), sys.argv[2], int(sys.argv[3])
tree = {"files": {"/MEMORY.md": "memory notes\n" * 250000}}
def decode(wire):
    if protocol < 44:
        assert wire == tree
        assert list(wire) == ["files"]
        return wire
    assert list(wire) == ["gzip"]
    return {"files": json.loads(gzip.decompress(base64.b64decode(wire["gzip"])))}
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    if method == "hello":
        payload = {"type": "hello", "data": {"negotiated": protocol, "relay_version": "memory-fixture", "session_id": session}}
    elif method == "install_project_memory_snapshot":
        assert decode(req["request"]["params"]["snapshot"]) == tree
        payload = {"type": "project_memory_snapshot_installed"}
    elif method == "replace_project_memory_tree":
        assert decode(req["request"]["params"]["tree"]) == tree
        payload = {"type": "project_memory_tree_replaced", "data": {"outcome": "replaced"}}
    elif method == "project_memory_snapshot":
        wire = {"gzip": base64.b64encode(gzip.compress(json.dumps(tree["files"]).encode())).decode()} if response_compressed else tree
        payload = {"type": "project_memory_snapshot", "data": {"baseline": wire, "replica": wire}}
    else:
        raise AssertionError(method)
    print(json.dumps({"request_id": req["request_id"], "protocol_version": protocol, "result": "ok", "payload": payload}), flush=True)
`
	for _, protocol := range []int{43, 44, 58} {
		for _, responseCompressed := range []int{0, 1} {
			spec := core.NewCommandSpec(core.TestPython(), []string{"-c", script, strconv.Itoa(protocol), SessionID, strconv.Itoa(responseCompressed)}).
				WithPurpose("project memory protocol compatibility fixture")
			client, err := connectWithTimeout(ctx, &spec, SessionID, 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if err := client.InstallProjectMemorySnapshot(ctx, tree); err != nil {
				t.Fatalf("protocol %d: %v", protocol, err)
			}
			outcome, err := client.ReplaceProjectMemoryTree(ctx, core.TreeVersion("expected"), tree)
			if err != nil {
				t.Fatalf("protocol %d: %v", protocol, err)
			}
			if outcome != core.ReplicaReplaceOutcomeReplaced {
				t.Fatalf("protocol %d: %v", protocol, outcome)
			}
			baseline, replica, err := client.ProjectMemorySnapshot(ctx)
			if err != nil {
				t.Fatalf("protocol %d: %v", protocol, err)
			}
			requireEqual(t, tree, baseline, "baseline")
			requireEqual(t, tree, replica, "replica")
			client.Close()
		}
	}
}

// Hard-won: ac9d7ce9f: empty delegation deltas rebuilt and copied full queue payloads.
func TestDelegationPublicationsShareEmptyPollsAndRecoverPartialPages(t *testing.T) {
	ctx := context.Background()
	completion := func(id string) core.SubagentCompletion {
		input, err := core.SerdeJSON(map[string]any{"error": strings.Repeat("failure detail\n", 10_000)})
		if err != nil {
			t.Fatal(err)
		}
		return core.SubagentCompletion{RequestID: id, CompletedAtMs: 100, IsError: true, InputDelivery: input}
	}
	first := completion("first")
	second := completion("second")
	request := core.SubagentToolRequest{
		RequestID:   "second",
		CreatedAtMs: 100,
		Action: core.SubagentToolActionSendMessage{
			ChildSessionID: "child",
			Message:        strings.Repeat("message detail\n", 10_000),
		},
	}
	page := func(sequence uint64, changes []core.SubagentQueueChange, hasMore bool) core.RelayResponseBody {
		return core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSubagentQueue{Page: core.SubagentQueuePage{
			Sequence: sequence, Changes: changes, HasMore: hasMore, PeerAcceptedRequestIDs: []string{},
		}}}
	}
	replies := []core.RelayResponseBody{
		page(1, []core.SubagentQueueChange{core.SubagentQueueChangeCompleted{Completion: first}}, false),
		page(2, []core.SubagentQueueChange{}, false),
		page(3, []core.SubagentQueueChange{
			core.SubagentQueueChangeRetired{RequestIDValue: "first"},
			core.SubagentQueueChangeRequest{Request: request},
		}, true),
		core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code: core.RelayErrorCodeInternal, Message: "failure between queue pages", Retryable: true,
		}},
		page(4, []core.SubagentQueueChange{}, false),
		page(5, []core.SubagentQueueChange{}, false),
		page(6, []core.SubagentQueueChange{core.SubagentQueueChangeCompleted{Completion: second}}, false),
		page(7, []core.SubagentQueueChange{core.SubagentQueueChangeRetired{RequestIDValue: "second"}}, false),
		page(8, []core.SubagentQueueChange{}, false),
	}
	// Each reply is a response body; the peer gives it the request's id.
	var bodies []json.RawMessage
	for _, reply := range replies {
		encoded, err := core.SerdeJSON(core.RelayResponseEnvelope{RequestID: "-", ProtocolVersion: core.RelayProtocolVersion, Body: reply})
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, encoded)
	}
	encoded, err := core.SerdeJSON(bodies)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= 64*1024 {
		t.Fatalf("the fixture is only %d bytes", len(encoded))
	}
	fixture := filepath.Join(t.TempDir(), "queue-pages.json")
	if err := os.WriteFile(fixture, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer(
		"@@PROTOCOL@@", strconv.FormatUint(uint64(core.RelayProtocolVersion), 10),
		"@@SESSION@@", SessionID,
	).Replace(`
import json, sys
pages = iter(json.load(open(sys.argv[1])))
for line in sys.stdin:
    request = json.loads(line)
    method = request["request"]["method"]
    if method == "hello":
        body = {"result": "ok", "payload": {"type": "hello", "data": {"negotiated": @@PROTOCOL@@, "relay_version": "queue-publication-fixture", "session_id": "@@SESSION@@"}}}
    else:
        assert method == "poll_subagent_queue", method
        body = next(pages)
    body.update(request_id=request["request_id"], protocol_version=@@PROTOCOL@@)
    print(json.dumps(body), flush=True)
`)
	spec := core.NewCommandSpec(core.TestPython(), []string{"-c", script, fixture}).WithPurpose("delegation queue publication fixture")
	client, err := connectWithTimeout(ctx, &spec, SessionID, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	held, err := client.SubagentRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	requireCompletions(t, []core.SubagentCompletion{first}, *held.Completions.Get(), "held completions")
	unchanged, err := client.SubagentRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !held.Requests.PtrEq(unchanged.Requests) || !held.Completions.PtrEq(unchanged.Completions) {
		t.Fatal("an empty poll copied the queue")
	}
	_, err = client.SubagentRequests(ctx)
	if err == nil || !strings.Contains(err.Error(), "failure between queue pages") {
		t.Fatalf("%v", err)
	}
	if client.subagentPublication != nil {
		t.Fatal("a failed page left a valid publication")
	}
	recovered, err := client.SubagentRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	requireRequests(t, []core.SubagentToolRequest{request}, *recovered.Requests.Get(), "recovered requests")
	if len(*recovered.Completions.Get()) != 0 {
		t.Fatalf("%v", *recovered.Completions.Get())
	}
	requireCompletions(t, []core.SubagentCompletion{first}, *held.Completions.Get(), "held completion stays immutable after retirement")
	unchanged, err = client.SubagentRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !recovered.Requests.PtrEq(unchanged.Requests) || !recovered.Completions.PtrEq(unchanged.Completions) {
		t.Fatal("an empty poll copied the queue")
	}
	completed, err := client.SubagentRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(*completed.Requests.Get()) != 0 {
		t.Fatalf("%v", *completed.Requests.Get())
	}
	requireCompletions(t, []core.SubagentCompletion{second}, *completed.Completions.Get(), "completed")
	retired, err := client.SubagentRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(*retired.Requests.Get()) != 0 || len(*retired.Completions.Get()) != 0 {
		t.Fatalf("%#v", retired)
	}
	unchanged, err = client.SubagentRequests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !retired.Requests.PtrEq(unchanged.Requests) || !retired.Completions.PtrEq(unchanged.Completions) {
		t.Fatal("an empty poll copied the queue")
	}
}

// Hard-won: #1500: a single project-memory file could exceed the relay frame on download or upload.
func TestProjectMemoryTransferPagesLargeFilesAndPreservesCasAndCleanup(t *testing.T) {
	ctx := context.Background()
	script := `
import base64, gzip, json, pathlib, sys, time
mode, content, marker = sys.argv[1], pathlib.Path(sys.argv[2]), pathlib.Path(sys.argv[3])
tree = {'files': {'/one-huge.md': content.read_bytes().decode()}}
current = {'files': dict(tree['files'], **{'/delete.md': 'remove this'})}
active, ident, injected = None, 0, False
limit = 8 * 1024 * 1024
for line in sys.stdin:
    assert len(line.encode()) <= limit
    req = json.loads(line)
    method = req['request']['method']
    if method == 'hello':
        payload = {'type':'hello','data':{'negotiated':59,'relay_version':'memory-pages-peer','session_id':sys.argv[4]}}
    else:
        assert method == 'project_memory_transfer', 'new protocol must never use legacy requests'
        action = req['request']['params']['action']
        name, params = action['action'], action.get('params', {})
        error = None
        if name == 'begin_snapshot':
            assert active is None
            ident += 1
            wire = {'gzip': base64.b64encode(gzip.compress(json.dumps(current['files']).encode())).decode()}
            data = json.dumps({'baseline':wire,'replica':wire}).encode()
            if mode == 'healthy': assert len(data) > limit
            active = ('download', data)
            result = {'action':'snapshot_started','data':{'transfer_id':ident,'total_bytes':len(data)}}
        elif name == 'read_snapshot_page':
            assert params['transfer_id'] == ident and active[0] == 'download'
            offset = params['offset']
            # Exact serialized response overhead plus newline determines the base64 capacity.
            template = {'request_id':req['request_id'],'protocol_version':59,'result':'ok','payload':{'type':'project_memory_transfer','data':{'result':{'action':'snapshot_page','data':{'transfer_id':ident,'offset':offset,'next_offset':len(active[1]),'complete':False,'chunk':''}}}}}
            capacity = 3 * ((limit - len(json.dumps(template).encode()) - 1) // 4)
            chunk = active[1][offset:offset+capacity]
            end = offset + len(chunk)
            complete = end == len(active[1])
            result = {'action':'snapshot_page','data':{'transfer_id':ident,'offset':offset,'next_offset':end,'complete':complete,'chunk':base64.b64encode(chunk).decode()}}
            if complete: active = None
        elif name == 'begin_upload':
            assert active is None
            ident += 1
            if mode == 'healthy': assert params['total_bytes'] > limit
            active = ('upload', bytearray(), params)
            result = {'action':'upload_started','data':{'transfer_id':ident}}
        elif name == 'append_upload':
            assert params['transfer_id'] == ident and active[0] == 'upload'
            assert params['offset'] == len(active[1])
            if mode == 'cancel':
                marker.write_text('append accepted')
                sys.stdin.read()
                sys.exit(0)
            if mode in ('append_error', 'abort_error') and not injected:
                injected = True
                error = 'injected append refusal'
            else:
                active[1].extend(base64.b64decode(params['chunk']))
                result = {'action':'upload_progress','data':{'transfer_id':ident,'next_offset':len(active[1])}}
        elif name == 'commit_upload':
            assert params['transfer_id'] == ident and active[0] == 'upload'
            assert len(active[1]) == active[2]['total_bytes']
            wire = json.loads(active[1])
            incoming = {'files':json.loads(gzip.decompress(base64.b64decode(wire['gzip'])))}
            assert incoming == tree
            kind = active[2]['kind']
            if kind['kind'] == 'install_snapshot':
                current['files'].update(incoming['files'])
                result = {'action':'installed'}
            else:
                assert kind['kind'] == 'replace_tree'
                replaced = kind['params']['expected_replica'] == 'current'
                if replaced: current = incoming
                result = {'action':'replaced','data':{'outcome':'replaced' if replaced else 'replica_changed'}}
            active = None
        elif name == 'abort':
            assert active is not None and params['transfer_id'] == ident
            if mode == 'abort_error': error = 'injected abort refusal'
            else:
                active = None
                result = {'action':'aborted','data':{'transfer_id':ident}}
        else: raise AssertionError(name)
        if error:
            response = {'request_id':req['request_id'],'protocol_version':59,'result':'error','error':{'code':'invalid_state','message':error,'retryable':False}}
            print(json.dumps(response), flush=True)
            continue
        payload = {'type':'project_memory_transfer','data':{'result':result}}
    response = json.dumps({'request_id':req['request_id'],'protocol_version':59,'result':'ok','payload':payload})
    assert len(response.encode()) + 1 <= limit
    print(response, flush=True)
`
	for _, mode := range []string{"healthy", "append_error", "abort_error", "cancel"} {
		directory := t.TempDir()
		marker := filepath.Join(directory, "append")
		size := 128 * 1024
		if mode == "healthy" {
			size = 12 * 1024 * 1024
		}
		alphabet := []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/")
		var state uint32 = 7
		content := make([]byte, size)
		for index := range content {
			state = state*1664525 + 1013904223
			content[index] = alphabet[state>>26]
		}
		// The peer reads these bytes rather than generating them: a 12 MiB loop in
		// Python kept a busy host from answering hello in time (#2538).
		contentFile := filepath.Join(directory, "content")
		if err := os.WriteFile(contentFile, content, 0o600); err != nil {
			t.Fatal(err)
		}
		tree := core.ProjectMemorySnapshot{Files: map[string]string{"/one-huge.md": string(content)}}
		spec := core.NewCommandSpec(core.TestPython(), []string{"-c", script, mode, contentFile, marker, SessionID}).
			WithPurpose("paged project-memory protocol peer")
		client, err := connectWithTimeout(ctx, &spec, SessionID, 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		switch mode {
		case "healthy":
			before := core.ProjectMemorySnapshot{Files: map[string]string{"/one-huge.md": string(content), "/delete.md": "remove this"}}
			expectSnapshots := func(want core.ProjectMemorySnapshot) {
				t.Helper()
				baseline, replica, err := client.ProjectMemorySnapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				requireEqual(t, want, baseline, "baseline")
				requireEqual(t, want, replica, "replica")
			}
			expectSnapshots(before)
			if err := client.InstallProjectMemorySnapshot(ctx, tree); err != nil {
				t.Fatal(err)
			}
			expectSnapshots(before)
			outcome, err := client.ReplaceProjectMemoryTree(ctx, core.TreeVersion("stale"), tree)
			if err != nil {
				t.Fatal(err)
			}
			if outcome != core.ReplicaReplaceOutcomeReplicaChanged {
				t.Fatalf("outcome: %v", outcome)
			}
			outcome, err = client.ReplaceProjectMemoryTree(ctx, core.TreeVersion("current"), tree)
			if err != nil {
				t.Fatal(err)
			}
			if outcome != core.ReplicaReplaceOutcomeReplaced {
				t.Fatalf("outcome: %v", outcome)
			}
			expectSnapshots(tree)
		case "cancel":
			uploading, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				_, err := client.ReplaceProjectMemoryTree(uploading, core.TreeVersion("current"), tree)
				done <- err
			}()
			deadline := time.Now().Add(30 * time.Second)
			for !exists(marker) {
				select {
				case err := <-done:
					t.Fatalf("upload completed before cancellation: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the peer never accepted an append")
				}
				time.Sleep(10 * time.Millisecond)
			}
			cancel()
			if err := <-done; err == nil {
				t.Fatal("a cancelled upload succeeded")
			}
			if client.abandoned == nil {
				t.Fatal("the cancelled upload left the connection usable")
			}
			if client.input != nil {
				t.Fatal("the cancelled upload left the connection open")
			}
		default:
			_, err := client.ReplaceProjectMemoryTree(ctx, core.TreeVersion("current"), tree)
			if err == nil || !strings.Contains(err.Error(), "injected append refusal") {
				t.Fatalf("%s: %v", mode, err)
			}
			if mode == "abort_error" {
				if !strings.Contains(err.Error(), "injected abort refusal") {
					t.Fatalf("%v", err)
				}
				if client.abandoned == nil {
					t.Fatal("a failed abort left the connection usable")
				}
				if client.input != nil {
					t.Fatal("a failed abort left the connection open")
				}
			} else {
				if client.abandoned != nil {
					t.Fatalf("the connection was abandoned: %s", *client.abandoned)
				}
				outcome, err := client.ReplaceProjectMemoryTree(ctx, core.TreeVersion("current"), tree)
				if err != nil {
					t.Fatal(err)
				}
				if outcome != core.ReplicaReplaceOutcomeReplaced {
					t.Fatalf("outcome: %v", outcome)
				}
			}
		}
		client.Close()
	}
}

// requireCompletions compares completions as Rust does: the delivered input is
// a JSON value, equal whatever its spelling.
func requireCompletions(t *testing.T, want []core.SubagentCompletion, got []core.SubagentCompletion, description string) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: %d completions, want %d", description, len(got), len(want))
	}
	for index := range want {
		var wantInput, gotInput any
		if len(want[index].InputDelivery) > 0 {
			if err := json.Unmarshal(want[index].InputDelivery, &wantInput); err != nil {
				t.Fatal(err)
			}
		}
		if len(got[index].InputDelivery) > 0 {
			if err := json.Unmarshal(got[index].InputDelivery, &gotInput); err != nil {
				t.Fatal(err)
			}
		}
		wantRest, gotRest := want[index], got[index]
		wantRest.InputDelivery, gotRest.InputDelivery = nil, nil
		if !core.ValueEqual(wantRest, gotRest) || !core.ValueEqual(wantInput, gotInput) {
			t.Fatalf("%s: completion %d is %q (error %v), want %q (error %v)", description, index,
				gotRest.RequestID, gotRest.IsError, wantRest.RequestID, wantRest.IsError)
		}
	}
}

func requireRequests(t *testing.T, want []core.SubagentToolRequest, got []core.SubagentToolRequest, description string) {
	t.Helper()
	if !core.ValueEqual(want, got) {
		t.Fatalf("%s: %d requests, want %d, or their contents differ", description, len(got), len(want))
	}
}

// memoryTransferResponse is a worker's answer to a project-memory transfer
// action.
func memoryTransferResponse(request core.RelayRequestEnvelope, result core.ProjectMemoryTransferResult) core.RelayResponseEnvelope {
	return core.RelayResponseEnvelope{
		RequestID:       request.RequestID,
		ProtocolVersion: request.ProtocolVersion,
		Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadProjectMemoryTransfer{Result: result}},
	}
}

// Hard-won: 0d930fcd3: a pull-only delivery had no canonical handout acknowledgment for fencing.
func TestPullOnlyTurnSyncAbsorbsHandoutBeforeDelivery(t *testing.T) {
	temp := writableTempDir(t)
	root := filepath.Join(temp, "canonical/memory")
	base := core.ProjectMemorySnapshot{Files: map[string]string{"/note.md": "old"}}
	canonical := core.ProjectMemorySnapshot{Files: map[string]string{"/note.md": "foreign"}}
	state, err := core.ReadCanonicalState(root)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := core.CommitCanonical(root, &state, "other", &canonical, nil)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != core.SwapOutcomeSwapped {
		t.Fatalf("outcome: %v", outcome)
	}
	baseWire, err := core.ProjectMemoryWireTreeEncode(base, core.RelayProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	treeWire, err := core.ProjectMemoryWireTreeEncode(base, core.RelayProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	wire := core.ProjectMemoryTurnSnapshot{Base: baseWire, ID: "pull-handout", Tree: treeWire}
	encoded, err := core.SerdeJSON(wire)
	if err != nil {
		t.Fatal(err)
	}
	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	// A worker older than the delta protocol still takes the whole-tree path.
	client.protocolVersion = core.RelayProjectMemoryDeltaProtocol - 1
	peer := make(chan error, 1)
	go func() {
		defer workerEnd.Close()
		peer <- func() error {
			reader := bufio.NewReader(workerEnd)
			for expected := range 5 {
				request, err := readRequestFrame(reader)
				if err != nil {
					return err
				}
				transfer, ok := request.Request.(core.RelayRequestProjectMemoryTransfer)
				if !ok {
					return errors.New("unexpected request")
				}
				var reply core.ProjectMemoryTransferResult
				switch action := transfer.Action.(type) {
				case core.ProjectMemoryTransferActionBeginTurnSnapshot:
					if expected != 0 {
						return fmt.Errorf("unexpected action %d: %#v", expected, action)
					}
					reply = core.ProjectMemoryTransferResultSnapshotStarted{TransferID: 1, TotalBytes: uint64(len(encoded))}
				case core.ProjectMemoryTransferActionReadSnapshotPage:
					if expected != 1 || action.TransferID != 1 || action.Offset != 0 {
						return fmt.Errorf("unexpected action %d: %#v", expected, action)
					}
					reply = core.ProjectMemoryTransferResultSnapshotPage{
						TransferID: 1, Offset: 0, NextOffset: uint64(len(encoded)), Complete: true,
						Chunk: base64.StdEncoding.EncodeToString(encoded),
					}
				case core.ProjectMemoryTransferActionBeginUpload:
					if expected != 2 {
						return fmt.Errorf("unexpected action %d: %#v", expected, action)
					}
					state, err := core.ReadCanonicalState(root)
					if err != nil {
						return err
					}
					if absorbed, ok := state.Absorbed[SessionID]; !ok || absorbed != "pull-handout" {
						return fmt.Errorf("the handout was not absorbed before the delivery: %v", state.Absorbed)
					}
					reply = core.ProjectMemoryTransferResultUploadStarted{TransferID: 2}
				case core.ProjectMemoryTransferActionAppendUpload:
					if expected != 3 || action.TransferID != 2 {
						return fmt.Errorf("unexpected action %d: %#v", expected, action)
					}
					chunk, err := base64.StdEncoding.DecodeString(action.Chunk)
					if err != nil {
						return err
					}
					reply = core.ProjectMemoryTransferResultUploadProgress{TransferID: 2, NextOffset: action.Offset + uint64(len(chunk))}
				case core.ProjectMemoryTransferActionCommitUpload:
					if expected != 4 || action.TransferID != 2 {
						return fmt.Errorf("unexpected action %d: %#v", expected, action)
					}
					reply = core.ProjectMemoryTransferResultDelivered{Outcome: core.ProjectMemoryDeliveryOutcomeDelivered}
				default:
					return fmt.Errorf("unexpected action: %#v", action)
				}
				if err := writeResponseFrame(workerEnd, memoryTransferResponse(request, reply)); err != nil {
					return err
				}
			}
			return nil
		}()
	}()
	config := core.DefaultConfig()
	target := sessiontypes.ProjectMemorySyncTarget{CanonicalRoot: root, Relay: core.NewCommandSpec("unused", []string{"unused"})}
	if _, err := SyncTurnProjectMemory(context.Background(), client, &target, SessionID, &config); err != nil {
		t.Fatal(err)
	}
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	client.Close()
}

// Hard-won: 0d930fcd3: a Busy reply does not retire the handout and cannot fence a delivery.
func TestProjectMemoryFenceRefusesBusySnapshot(t *testing.T) {
	for _, delta := range []bool{false, true} {
		controller, workerEnd := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		if !delta {
			client.protocolVersion = core.RelayProjectMemoryDeltaProtocol - 1
		}
		peer := make(chan error, 1)
		go func() {
			defer workerEnd.Close()
			peer <- func() error {
				request, err := readRequestFrame(bufio.NewReader(workerEnd))
				if err != nil {
					return err
				}
				transfer, ok := request.Request.(core.RelayRequestProjectMemoryTransfer)
				if !ok {
					return errors.New("unexpected request")
				}
				// A delta worker fences with a manifest, which skips serializing
				// both whole trees only to discard them.
				switch action := transfer.Action.(type) {
				case core.ProjectMemoryTransferActionBeginTurnManifest:
					if !delta {
						return fmt.Errorf("unexpected action: %#v", action)
					}
				case core.ProjectMemoryTransferActionBeginTurnSnapshot:
					if delta {
						return fmt.Errorf("unexpected action: %#v", action)
					}
				default:
					return fmt.Errorf("unexpected action: %#v", action)
				}
				return writeResponseFrame(workerEnd, memoryTransferResponse(request, core.ProjectMemoryTransferResultBusy{}))
			}()
		}()
		absorbed := "absorbed"
		empty := core.ProjectMemorySnapshot{}
		err := client.FenceProjectMemorySnapshot(context.Background(), &absorbed, empty.Version())
		if err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("%v", err)
		}
		if err := <-peer; err != nil {
			t.Fatal(err)
		}
		client.Close()
	}
}

// Hard-won: 0d930fcd3: a Busy Snapshot did not retire an earlier turn's handout.
func TestBusyTurnSnapshotIsNotACompletedSync(t *testing.T) {
	temp := t.TempDir()
	target := sessiontypes.ProjectMemorySyncTarget{
		CanonicalRoot: filepath.Join(temp, "canonical/memory"),
		Relay:         core.NewCommandSpec("unused", []string{"unused"}),
	}
	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	peer := make(chan error, 1)
	go func() {
		defer workerEnd.Close()
		peer <- func() error {
			request, err := readRequestFrame(bufio.NewReader(workerEnd))
			if err != nil {
				return err
			}
			return writeResponseFrame(workerEnd, memoryTransferResponse(request, core.ProjectMemoryTransferResultBusy{}))
		}()
	}()
	config := core.DefaultConfig()
	completed, err := SyncTurnProjectMemory(context.Background(), client, &target, SessionID, &config)
	if err != nil {
		t.Fatal(err)
	}
	if completed {
		t.Fatal("a busy snapshot completed the sync")
	}
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	client.Close()
}

// Hard-won: #1542: a 15 s per-RPC deadline that counted worker queueing failed Suspend on a loaded host
func TestProjectMemoryQueueingHasNoDeadlineAndRemainsCancellable(t *testing.T) {
	for _, outcome := range []string{"complete", "drop", "disconnect", "legacy_drop"} {
		synctest.Test(t, func(t *testing.T) {
			legacy := outcome == "legacy_drop"
			controller, workerEnd := net.Pipe()
			client := duplexRelayClient(controller, SessionID)
			if legacy {
				client.protocolVersion = core.RelayProjectMemoryTransferProtocol - 1
			}
			// The worker's I/O semaphore: a reply waits for a permit.
			queue := make(chan struct{}, 4)
			queued := make(chan struct{}, 1)
			aborted := make(chan struct{})
			peer := make(chan error, 1)
			go func() {
				defer workerEnd.Close()
				peer <- func() error {
					empty := core.ProjectMemorySnapshot{}
					encoded, err := core.ProjectMemoryWireSnapshotEncode(empty, empty, core.RelayProtocolVersion)
					if err != nil {
						return err
					}
					reader := bufio.NewReader(workerEnd)
					for _, page := range []bool{false, true} {
						request, err := readRequestFrame(reader)
						if err != nil {
							return err
						}
						var expected core.RelayRequest
						if page {
							expected = core.RelayRequestProjectMemoryTransfer{Action: core.ProjectMemoryTransferActionReadSnapshotPage{TransferID: 1, Offset: 0}}
						} else {
							expected = core.RelayRequestProjectMemoryTransfer{Action: core.ProjectMemoryTransferActionBeginSnapshot{}}
						}
						if legacy {
							expected = core.RelayRequestProjectMemorySnapshot{}
						}
						if !core.ValueEqual(request.Request, expected) {
							return fmt.Errorf("unexpected request: %#v", request.Request)
						}
						// Model the worker's I/O semaphore queue before it can reply.
						queued <- struct{}{}
						select {
						case <-queue:
						case <-aborted:
							return nil
						}
						var result core.ProjectMemoryTransferResult
						if page {
							result = core.ProjectMemoryTransferResultSnapshotPage{
								TransferID: 1, Offset: 0, NextOffset: uint64(len(encoded)), Complete: true,
								Chunk: base64.StdEncoding.EncodeToString(encoded),
							}
						} else {
							result = core.ProjectMemoryTransferResultSnapshotStarted{TransferID: 1, TotalBytes: uint64(len(encoded))}
						}
						if err := writeResponseFrame(workerEnd, memoryTransferResponse(request, result)); err != nil {
							return err
						}
					}
					extra, _ := reader.ReadString('\n')
					if extra != "" {
						return fmt.Errorf("unexpected abort after transfer: %s", extra)
					}
					return nil
				}()
			}()
			dropped, drop := context.WithCancel(context.Background())
			type transferResult struct {
				baseline core.ProjectMemorySnapshot
				replica  core.ProjectMemorySnapshot
				err      error
			}
			transfer := make(chan transferResult, 1)
			go func() {
				baseline, replica, err := client.ProjectMemorySnapshot(dropped)
				transfer <- transferResult{baseline, replica, err}
			}()
			finished := func() bool {
				select {
				case result := <-transfer:
					transfer <- result
					return true
				default:
					return false
				}
			}
			<-queued
			time.Sleep(16 * time.Second)
			synctest.Wait()
			if finished() {
				t.Fatalf("%s: snapshot start expired in the worker queue", outcome)
			}
			if !legacy {
				queue <- struct{}{}
				<-queued
				time.Sleep(16 * time.Second)
				synctest.Wait()
				if finished() {
					t.Fatalf("%s: snapshot page expired in the worker queue", outcome)
				}
			}
			switch outcome {
			case "complete":
				queue <- struct{}{}
			case "drop", "legacy_drop":
				drop()
			case "disconnect":
				close(aborted)
				workerEnd.Close()
			}
			result := <-transfer
			drop()
			if outcome == "complete" {
				if result.err != nil {
					t.Fatal(result.err)
				}
				requireEqual(t, core.ProjectMemorySnapshot{}, result.baseline, "baseline")
				requireEqual(t, core.ProjectMemorySnapshot{}, result.replica, "replica")
				if client.abandoned != nil {
					t.Fatalf("%s: abandoned: %s", outcome, *client.abandoned)
				}
			} else {
				if result.err == nil {
					t.Fatalf("%s: the transfer succeeded", outcome)
				}
				if outcome == "disconnect" {
					if !RelayTransportDeadMarks(result.err) {
						t.Fatalf("%s: %v", outcome, result.err)
					}
				} else if !errors.Is(result.err, context.Canceled) && !errors.Is(result.err, errMemoryCancelled) {
					t.Fatalf("%s: %v", outcome, result.err)
				}
				if strings.Contains(result.err.Error(), "abort project-memory transfer failed") {
					t.Fatalf("%s: %v", outcome, result.err)
				}
				if client.abandoned == nil {
					t.Fatalf("%s: the connection was left usable", outcome)
				}
				if client.input != nil {
					t.Fatalf("%s: the connection was left open", outcome)
				}
			}
			client.Close()
			if outcome != "complete" {
				close(queue)
			}
			if outcome == "disconnect" {
				if err := <-peer; err != nil {
					t.Fatalf("%s: %v", outcome, err)
				}
				return
			}
			if outcome == "complete" {
				if err := <-peer; err != nil {
					t.Fatal(err)
				}
				return
			}
			// The peer is still waiting on its queue: let it go.
			select {
			case <-aborted:
			default:
				close(aborted)
			}
			// The closed queue let the peer reply on the dropped connection.
			if err := <-peer; !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("%s: the peer's reply: %v", outcome, err)
			}
		})
	}
}

// Hard-won: 0187f165f: a stalled initial snapshot prevented checkpoint preemption.
func TestCheckpointPreemptsTurnSnapshotStartAndClosesTransfer(t *testing.T) {
	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	var slot core.ProjectMemorySyncSlot
	guard, cancel, ok := slot.StartTurn()
	if !ok {
		t.Fatal("the slot was not free")
	}
	queued := make(chan struct{})
	peer := make(chan error, 1)
	go func() {
		defer workerEnd.Close()
		peer <- func() error {
			reader := bufio.NewReader(workerEnd)
			request, err := readRequestFrame(reader)
			if err != nil {
				return err
			}
			transfer, ok := request.Request.(core.RelayRequestProjectMemoryTransfer)
			if !ok {
				return errors.New("unexpected request")
			}
			if _, ok := transfer.Action.(core.ProjectMemoryTransferActionBeginTurnSnapshot); !ok {
				return fmt.Errorf("unexpected action: %#v", transfer.Action)
			}
			close(queued)
			line, _ := reader.ReadString('\n')
			if line != "" {
				return errors.New("cancelled transfer must close its connection")
			}
			return nil
		}()
	}()
	type turnResult struct {
		result ProjectMemoryTurnSnapshotResult
		err    error
	}
	turn := make(chan turnResult, 1)
	go func() {
		defer guard.Release()
		empty := core.ProjectMemorySnapshot{}
		result, err := client.ProjectMemoryTurnSnapshot(cancel, nil, empty.Version())
		turn <- turnResult{result, err}
	}()
	<-queued
	checkpointCtx, stop := context.WithTimeout(context.Background(), time.Second)
	checkpoint, err := slot.Checkpoint(checkpointCtx)
	stop()
	if err != nil {
		t.Fatalf("checkpoint must preempt the stalled snapshot: %v", err)
	}
	result := <-turn
	if result.err == nil || !strings.Contains(result.err.Error(), "cancelled") {
		t.Fatalf("%v", result.err)
	}
	if client.abandoned == nil {
		t.Fatal("the connection was left usable")
	}
	if client.input != nil {
		t.Fatal("the connection was left open")
	}
	client.Close()
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	checkpoint.Release()
}

// runIsolatedChild runs a test alone in a child process.
func runIsolatedChild(t *testing.T, test string, environment map[string]string) {
	t.Helper()
	isolated := targets.NewIsolatedTest(targets.TestName("worker_client::tests", test)).IsolatedStore(t.TempDir())
	for name, value := range environment {
		isolated.Env(name, value)
	}
	output := isolated.Run(t)
	if strings.Contains(string(output.Stdout), "--- SKIP") {
		t.Skipf("the child skipped: %s", output.Stdout)
	}
}

// A job the actor refuses while its connection is leased makes the actor wake
// the coordinator when the lease returns, without retaining the job.
func TestALoginDeferredByAnActorLeaseIsPushedWhenTheLeaseReturns(t *testing.T) {
	const child = "MJ_TEST_CREDENTIAL_ACTOR_CHILD"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, "TestALoginDeferredByAnActorLeaseIsPushedWhenTheLeaseReturns", map[string]string{
			child:         "1",
			"MJ_INSTANCE": "credential-lease-wake",
		})
		return
	}
	defer skipWhenUnported(t)
	ctx := context.Background()
	// The coordinator's own disposition line is how this test sees its job
	// refused, so the log is captured for every goroutine.
	log := core.NewCapturedLog()
	slog.SetDefault(slog.New(log))
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	session := store.CheckpointTestSession(SessionID)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	scratch := t.TempDir()
	received := filepath.Join(scratch, "received")
	target := codexSyncTarget(t, home, SessionID, "2026-09-25T20:00:00.000Z", received)
	// This fixture needs no newer feeds; its actor still owns the real relay connection.
	target.Spec.Args[2] = "16"
	snapshot := core.NewRelaySnapshot(SessionID)
	state, err := core.SerdeJSON(snapshot.OperationalState())
	if err != nil {
		t.Fatal(err)
	}
	if target.Spec.Env == nil {
		target.Spec.Env = map[string]string{}
	}
	target.Spec.Env["MJ_TEST_CREDENTIAL_ACTOR_STATE"] = string(state)
	login := codexLogin(t, "2026-09-25T22:49:05.000Z")
	if err := os.WriteFile(filepath.Join(home, "auth.json"), login, 0o644); err != nil {
		t.Fatal(err)
	}
	channels, err := SpawnSessionManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	channels.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{
		SessionID:      SessionID,
		Spec:           target.Spec,
		WorkerRecovery: nil,
		ProjectMemory:  nil,
	}})
	handle, err := channels.Control.WaitForSession(ctx, SessionID, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	copyAttempt, refusal := gate.TryStart(SessionID, core.BackgroundWorkDelegationDelivery)
	if refusal != nil {
		t.Fatalf("%v", refusal)
	}
	lease, err := handle.LeaseConnection(ctx, copyAttempt.Admission())
	if err != nil {
		t.Fatal(err)
	}
	registry := &DeliveryRegistry{}
	sync := SpawnOwnerlessCredentialSyncCoordinatorWithRegistry(ctx, SessionRelaysActors{Control: channels.Control},
		unknownSlopcopLogin, core.SyncInterval, registry)
	syncHandle := sync.Handle
	syncHandle.SetTargets([]core.CredentialSyncTarget{target})
	// The coordinator's own job is refused while capture holds the actor's
	// connection; the actor then owes the session a sync.
	deadline := time.Now().Add(5 * time.Second)
	for {
		refused := slices.ContainsFunc(log.AtOrAbove(slog.LevelDebug), func(line string) bool {
			return strings.Contains(line, "credential sync job refused by the session actor") &&
				strings.Contains(line, "holds the relay connection")
		})
		if refused {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the credential sync job must be refused while capture holds the connection")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if exists(received) {
		t.Fatal("the session was pushed to while capture held its connection")
	}
	if copyAttempt.Cancelled() {
		t.Fatal("the copy was preempted")
	}
	released := time.Now()
	lease.Release()
	waitFor(t, "lease return must wake the profile pass immediately", func() bool { return exists(received) })
	if time.Since(released) >= core.SyncInterval {
		t.Fatal("the pass waited for the periodic tick")
	}
	held, err := os.ReadFile(received)
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, login, held, "the session's login")
	within, cancel := context.WithTimeout(ctx, 5*time.Second)
	result, ok := sync.Result(within)
	cancel()
	if !ok {
		t.Fatal("no result")
	}
	if !result.PushedTo(SessionID) {
		t.Fatalf("%#v", result)
	}
	registry.Mu.Lock()
	delivery := registry.Logins.DeliveryState("codex4", SessionID)
	registry.Mu.Unlock()
	if _, concluded := delivery.(core.LoginDeliveryStateConcluded); !concluded {
		t.Fatalf("delivery state: %#v", delivery)
	}
	if copyAttempt.Cancelled() {
		t.Fatal("credential wake must not preempt the copy")
	}
	syncHandle.SetTargets([]core.CredentialSyncTarget{})
	sync.Close()
	copyAttempt.Release()
	if err := channels.Shutdown.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// A renewal revokes the old token within seconds, so the new login must reach
// a session whatever other background work holds it: a review of its work, a
// worker upgrade, or a recovery copy that can run for minutes.
//
// Hard-won: #1600: a review or worker-upgrade hold kept a renewed login from reaching the session
func TestARenewedLoginReachesASessionWhateverBackgroundWorkHoldsIt(t *testing.T) {
	const child = "MJ_TEST_RENEWED_LOGIN_CHILD"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, "TestARenewedLoginReachesASessionWhateverBackgroundWorkHoldsIt", map[string]string{
			child:         "1",
			"MJ_INSTANCE": "renewed-login-holders",
		})
		return
	}
	defer skipWhenUnported(t)
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	session := store.CheckpointTestSession(SessionID)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	scratch := t.TempDir()
	received := filepath.Join(scratch, "received")
	target := codexSyncTarget(t, home, SessionID, "2026-09-25T20:00:00.000Z", received)
	// This fixture needs no newer feeds; its actor still owns the real relay connection.
	target.Spec.Args[2] = "16"
	snapshot := core.NewRelaySnapshot(SessionID)
	state, err := core.SerdeJSON(snapshot.OperationalState())
	if err != nil {
		t.Fatal(err)
	}
	if target.Spec.Env == nil {
		target.Spec.Env = map[string]string{}
	}
	target.Spec.Env["MJ_TEST_CREDENTIAL_ACTOR_STATE"] = string(state)
	auth := filepath.Join(home, "auth.json")
	if err := os.WriteFile(auth, codexLogin(t, "2026-09-25T21:00:00.000Z"), 0o644); err != nil {
		t.Fatal(err)
	}
	channels, err := SpawnSessionManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	channels.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{
		SessionID: SessionID,
		Spec:      target.Spec,
	}})
	if _, err := channels.Control.WaitForSession(ctx, SessionID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	// The gate the session's own actor uses, so a holder is a real one.
	gate := channels.Control.SessionGate
	sync := SpawnOwnerlessCredentialSyncCoordinatorWithRegistry(ctx, SessionRelaysActors{Control: channels.Control},
		unknownSlopcopLogin, core.SyncInterval, &DeliveryRegistry{})
	syncHandle := sync.Handle
	syncHandle.SetTargets([]core.CredentialSyncTarget{target})
	delivered := func(login []byte) bool {
		deadline := time.Now().Add(5 * time.Second)
		for {
			held, err := os.ReadFile(received)
			if err == nil && slices.Equal(held, login) {
				return true
			}
			if time.Now().After(deadline) {
				return false
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !delivered(codexLogin(t, "2026-09-25T21:00:00.000Z")) {
		t.Fatal("the first login was not delivered")
	}

	// A review and a worker upgrade refuse each other, so they are separate
	// cases.
	for minute, holderCase := range []string{"review", "worker upgrade", "delegation delivery"} {
		minute += 10
		// The hold, kept until the end of the case, and the flag a lifecycle
		// operation would set to preempt it.
		var release func()
		var preempted func() bool
		switch holderCase {
		case "review":
			reservation, err := gate.ReserveWhenIdle(ctx, SessionID, nil)
			if err != nil {
				t.Fatal(err)
			}
			release, preempted = reservation.Release, func() bool { return false }
		case "worker upgrade":
			attempt, refusal := gate.TryStart(SessionID, core.BackgroundWorkWorkerReplacement)
			if refusal != nil {
				t.Fatalf("%v", refusal)
			}
			release, preempted = attempt.Release, attempt.Cancelled
		default:
			// Hard-won: #1564: back-to-back recovery copies held the session's only background slot, so a renewed login never reached it.
			attempt, refusal := gate.TryStart(SessionID, core.BackgroundWorkDelegationDelivery)
			if refusal != nil {
				t.Fatalf("%v", refusal)
			}
			release, preempted = attempt.Release, attempt.Cancelled
		}
		// Another daemon renews: it writes the new login under the native lock,
		// and this daemon is told.
		renewed := codexLogin(t, fmt.Sprintf("2026-09-25T22:%d:00.000Z", minute))
		renewer, err := core.CredentialWriteGuardAcquire(ctx, core.HarnessKindCodex, auth)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(auth, renewed, 0o644); err != nil {
			t.Fatal(err)
		}
		renewer.Release()
		syncHandle.SyncProfileNow("codex4", nil)
		if !delivered(renewed) {
			t.Fatalf("the renewed login did not reach the session while a %s held it", holderCase)
		}
		if preempted() {
			t.Fatalf("the sync cancelled the %s", holderCase)
		}
		release()
	}
	syncHandle.SetTargets([]core.CredentialSyncTarget{})
	sync.Close()
	if err := channels.Shutdown.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// judgedToken reconciles one Claude session against the profile's shared
// login, the way the triggering session of an authentication-failure pass is:
// pinned is the reading that pass took.
func judgedToken(t *testing.T, profile *ProfileLogin, target *core.CredentialSyncTarget, pinned *CanonicalLogin) *string {
	t.Helper()
	skills := CollectCanonicalSkills(target)
	sync, err := ReconcileSession(context.Background(), SessionRelaysDirect{}, target, skills, GithubSyncKnown{},
		HostLogins{Slopcop: HostSlopcopLoginUnknown{}, Harness: PassLoginShared{Profile: profile}, Pinned: pinned},
		NewJobHold(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if sync == nil {
		t.Fatal("the session was not reached")
	}
	return sync.CurrentAccessToken
}

// claudeProfileAndTarget is a Claude profile whose host login is on disk and
// whose session holds an older copy.
func claudeProfileAndTarget(t *testing.T, scratch string) (*ProfileLogin, core.CredentialSyncTarget, string) {
	t.Helper()
	host := claudeLogin(t, 5_000_000_000_000, "access-host", str("refresh-host"))
	if err := os.WriteFile(filepath.Join(scratch, ".credentials.json"), host, 0o644); err != nil {
		t.Fatal(err)
	}
	session := claudeLogin(t, 1_000, "access-old", nil)
	target := claudeSyncTarget(t, scratch, SessionID, session, filepath.Join(scratch, "received"))
	fingerprint, ok := core.ClaudeAccessTokenFingerprint(host)
	if !ok {
		t.Fatal("the host login has no access token")
	}
	return NewProfileLogin(nil, &DeliveryRegistry{}), target, fingerprint
}

func requireToken(t *testing.T, want *string, got *string, description string) {
	t.Helper()
	if (want == nil) != (got == nil) || (want != nil && *want != *got) {
		t.Fatalf("%s: want %v, got %v", description, want, got)
	}
}

// Hard-won: #1600: lock evidence from an earlier failure was reused for a later one
func TestAnEarlierFailuresLockEvidenceNeverJudgesALaterFailure(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("Rust: #[cfg(all(unix, not(target_os = \"macos\")))]")
	}
	ctx := context.Background()
	profile, target, _ := claudeProfileAndTarget(t, t.TempDir())
	// An earlier failure's pass read the login under the lock.
	_, earlier := profile.Refresh(ctx, nil, &target, true)
	if earlier == nil {
		t.Fatal("the locked reading was not published")
	}
	// A later failure's locked read timed out, so its pass fell back to a plain
	// reading of the same login: it is unknown, whatever the earlier pass
	// found.
	_, later := profile.Refresh(ctx, nil, &target, false)
	requireToken(t, nil, judgedToken(t, profile, &target, later), "verdict")
}

func TestAFailuresVerdictUsesItsOwnLockedReadingNotALaterUnlockedOne(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("Rust: #[cfg(all(unix, not(target_os = \"macos\")))]")
	}
	ctx := context.Background()
	profile, target, fingerprint := claudeProfileAndTarget(t, t.TempDir())
	_, own := profile.Refresh(ctx, nil, &target, true)
	// Another pass publishes an unlocked reading of the same login first.
	profile.Refresh(ctx, nil, &target, false)
	requireToken(t, &fingerprint, judgedToken(t, profile, &target, own), "another pass's reading erased the pass's own lock evidence")
}

func TestTheNewestLoginIsDeliveredAndJudgedWhenAnotherPassReplacedThePinnedOne(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("Rust: #[cfg(all(unix, not(target_os = \"macos\")))]")
	}
	ctx := context.Background()
	scratch := t.TempDir()
	profile, target, fingerprintA := claudeProfileAndTarget(t, scratch)
	_, own := profile.Refresh(ctx, nil, &target, true)
	// The login is replaced (B) and another pass publishes it. Delivery is the
	// newest login, so the verdict compares the rejected A with B.
	loginB := claudeLogin(t, 6_000_000_000_000, "access-b", str("refresh-b"))
	if err := os.WriteFile(filepath.Join(scratch, ".credentials.json"), loginB, 0o644); err != nil {
		t.Fatal(err)
	}
	fingerprintB, ok := core.ClaudeAccessTokenFingerprint(loginB)
	if !ok {
		t.Fatal("login B has no access token")
	}
	if fingerprintA == fingerprintB {
		t.Fatal("the logins have one fingerprint")
	}
	// B read without the lock is not evidence, and the pinned A does not
	// describe it: unknown.
	profile.Refresh(ctx, nil, &target, false)
	requireToken(t, nil, judgedToken(t, profile, &target, own), "unlocked B")
	// B read under the lock is: the verdict sees B, not the rejected A.
	profile.Refresh(ctx, nil, &target, true)
	requireToken(t, &fingerprintB, judgedToken(t, profile, &target, own), "locked B")
}

// Hard-won: #1581: a slow credential RPC delayed delivery to all later sessions.
func TestCredentialFanoutPushesToAPeerBeforeTheBlockedWorkerReplies(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	waiting := filepath.Join(scratch, "waiting")
	release := filepath.Join(scratch, "release")
	slowCopy := filepath.Join(scratch, "slow-copy")
	fastCopy := filepath.Join(scratch, "fast-copy")
	old := "2026-09-25T20:00:00Z"
	login := codexLogin(t, "2026-09-25T21:00:00Z")
	if err := os.WriteFile(filepath.Join(home, "auth.json"), login, 0o644); err != nil {
		t.Fatal(err)
	}
	slow := codexSyncTarget(t, home, "a-slow", old, slowCopy)
	slow.Spec.Args[1] = core.TestPythonGate(t) + credentialRelay
	slow.Spec.Env = map[string]string{
		"MJ_TEST_CREDENTIAL_WAITING": waiting,
		"MJ_TEST_CREDENTIAL_RELEASE": release,
	}
	fast := codexSyncTarget(t, home, "b-fast", old, fastCopy)
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	coordinator.Handle.SetTargets([]core.CredentialSyncTarget{slow, fast})

	deadline := time.Now().Add(5 * time.Second)
	for !exists(waiting) || !exists(fastCopy) {
		if time.Now().After(deadline) {
			t.Fatal("the peer received the current login while the first relay was blocked")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if exists(slowCopy) {
		t.Fatal("the blocked worker's copy was written")
	}
	mustWrite(t, release, "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, ok := coordinator.Result(ctx)
	if !ok {
		t.Fatal("no result")
	}
	if !result.PushedTo("a-slow") || !result.PushedTo("b-fast") {
		t.Fatalf("%#v", result)
	}
	for _, copy := range []string{fastCopy, slowCopy} {
		held, err := os.ReadFile(copy)
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, login, held, copy)
	}
}

// Hard-won: #1581: a credential read-back mismatch could cause repeated installs.
func TestCredentialInstallReadbackMismatchConcludesTheDelivery(t *testing.T) {
	home := t.TempDir()
	scratch := t.TempDir()
	received := filepath.Join(scratch, "held")
	attempts := filepath.Join(scratch, "attempts")
	mismatch := filepath.Join(scratch, "mismatch")
	old := "2026-09-25T20:00:00Z"
	unexpected := codexLogin(t, "2026-09-25T20:30:00Z")
	if err := os.WriteFile(mismatch, unexpected, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), codexLogin(t, "2026-09-25T21:00:00Z"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := codexSyncTarget(t, home, "readback", old, received)
	target.Spec.Args = append(target.Spec.Args, "", "", "", mismatch)
	target.Spec.Env = map[string]string{"MJ_TEST_CREDENTIAL_INSTALLS": attempts}
	registry := &DeliveryRegistry{}
	coordinator := SpawnOwnerlessCredentialSyncCoordinatorWithRegistry(context.Background(), SessionRelaysDirect{},
		unknownSlopcopLogin, core.SyncInterval, registry)
	defer coordinator.Close()
	handle := coordinator.Handle
	handle.SetTargets([]core.CredentialSyncTarget{target})
	next := func() core.CredentialSyncResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		result, ok := coordinator.Result(ctx)
		if !ok {
			t.Fatal("no result within the deadline")
		}
		return result
	}
	failed := next()
	if !slices.ContainsFunc(failed.Failures(), func(failure core.CredentialSyncFailure) bool {
		return strings.Contains(failure.Detail, "did not retain")
	}) {
		t.Fatalf("%#v", failed)
	}
	registry.Mu.Lock()
	delivery := registry.Logins.DeliveryState(target.ProfileID, target.SessionID)
	registry.Mu.Unlock()
	if _, concluded := delivery.(core.LoginDeliveryStateConcluded); !concluded {
		t.Fatalf("delivery state: %#v", delivery)
	}
	handle.SyncProfileNow(target.ProfileID, nil)
	next()
	held, err := os.ReadFile(received)
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, unexpected, held, "the worker's login")
	installs, err := os.ReadFile(attempts)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(installs), "\n"); lines != 1 {
		t.Fatalf("install attempts: %d", lines)
	}
	edited := strings.Replace(string(codexLogin(t, "2026-09-25T22:00:00Z")), "access-2026-09-25T22", "access-2026-09-25T21", 1)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(edited), 0644); err != nil {
		t.Fatal(err)
	}
	handle.SyncProfileNow(target.ProfileID, nil)
	next()
	installs, err = os.ReadFile(attempts)
	if err != nil || strings.Count(string(installs), "\n") != 2 {
		t.Fatalf("expected retry after metadata edit: %q %v", installs, err)
	}
}

// nextCredentialResult is the coordinator's next result, within five seconds.
func nextCredentialResult(t *testing.T, coordinator *CredentialSyncCoordinator) core.CredentialSyncResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, ok := coordinator.Result(ctx)
	if !ok {
		t.Fatal("no result within the deadline")
	}
	return result
}

// rejectingWorker is a worker whose install of the profile's login reads back
// as another login, and the file that counts the installs it was sent.
type rejectingWorker struct {
	home     string
	attempts string
	login    []byte
	target   core.CredentialSyncTarget
}

func newRejectingWorker(t *testing.T) *rejectingWorker {
	t.Helper()
	home := t.TempDir()
	scratch := t.TempDir()
	received := filepath.Join(scratch, "held")
	attempts := filepath.Join(scratch, "attempts")
	mismatch := filepath.Join(scratch, "mismatch")
	login := codexLogin(t, "2026-09-25T21:00:00Z")
	if err := os.WriteFile(mismatch, codexLogin(t, "2026-09-25T20:30:00Z"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), login, 0o644); err != nil {
		t.Fatal(err)
	}
	target := codexSyncTarget(t, home, "unreadable", "2026-09-25T20:00:00Z", received)
	target.Spec.Args = append(target.Spec.Args, "", "", "", mismatch)
	if target.Spec.Env == nil {
		target.Spec.Env = map[string]string{}
	}
	target.Spec.Env["MJ_TEST_CREDENTIAL_INSTALLS"] = attempts
	return &rejectingWorker{home: home, attempts: attempts, login: login, target: target}
}

func (w *rejectingWorker) installs(t *testing.T) int {
	t.Helper()
	installs, err := os.ReadFile(w.attempts)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(installs), "\n")
}

func assertRejected(t *testing.T, result core.CredentialSyncResult) {
	t.Helper()
	if !slices.ContainsFunc(result.Failures(), func(failure core.CredentialSyncFailure) bool {
		return strings.Contains(failure.Detail, "did not retain")
	}) {
		t.Fatalf("%#v", result)
	}
}

// A rejected install is not sent again while the profile login and the
// worker's copy are the same, and a pass that cannot read the login in between
// does not make it forget.
func TestAnUnreadableProfileLoginKeepsTheRejectedInstall(t *testing.T) {
	worker := newRejectingWorker(t)
	target := worker.target
	coordinator := SpawnCredentialSyncCoordinator(context.Background())
	defer coordinator.Close()
	handle := coordinator.Handle
	handle.SetTargets([]core.CredentialSyncTarget{target})
	assertRejected(t, nextCredentialResult(t, coordinator))
	requireEqual(t, 1, worker.installs(t), "installs")
	// The profile login cannot be read for one pass: its path is a directory.
	auth := filepath.Join(worker.home, "auth.json")
	if err := os.Remove(auth); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(auth, 0o755); err != nil {
		t.Fatal(err)
	}
	handle.SyncProfileNow(target.ProfileID, nil)
	unreadable := nextCredentialResult(t, coordinator)
	if len(unreadable.Failures()) == 0 {
		t.Fatalf("%#v", unreadable)
	}
	// The same login is back and the worker's copy is the one the install
	// produced: nothing changed on either side, so nothing is sent.
	if err := os.Remove(auth); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(auth, worker.login, 0o644); err != nil {
		t.Fatal(err)
	}
	handle.SyncProfileNow(target.ProfileID, nil)
	assertRejected(t, nextCredentialResult(t, coordinator))
	requireEqual(t, 1, worker.installs(t), "installs")
}

func TestAdoptionWaitReportsBlockersWithoutADeadlineAndIsCancellable(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			controller, workerEnd := net.Pipe()
			client := duplexRelayClient(controller, SessionID)
			cancelled, cancelWork := context.WithCancel(context.Background())
			defer cancelWork()
			progress, messages := async.NewWatch(AdoptionWait{})
			client.SetAdoptionWaitProgress(progress)
			release := make(chan struct{})
			peer := make(chan error, 1)
			go func() {
				defer workerEnd.Close()
				peer <- func() error {
					envelope, err := readRequestFrame(bufio.NewReader(workerEnd))
					if err != nil {
						return err
					}
					for _, payload := range []core.RelayResponsePayload{
						core.RelayResponsePayloadLiveBaselineWaiting{Blockers: []string{"foreground tool test to finish"}, Words: []l10n.Message{l10n.Msg("foreground tool %s to finish", "test")}},
						core.RelayResponsePayloadLiveBaselineStarted{TotalBytes: 0},
					} {
						if _, started := payload.(core.RelayResponsePayloadLiveBaselineStarted); started {
							select {
							case <-release:
							case <-cancelled.Done():
								return nil
							}
						}
						if err := writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
							RequestID:       envelope.RequestID,
							ProtocolVersion: envelope.ProtocolVersion,
							Body:            core.RelayResponseBodyOk{Payload: payload},
						}); err != nil {
							return nil
						}
					}
					return nil
				}()
			}()
			type callResult struct {
				payload core.RelayResponsePayload
				err     error
			}
			work := make(chan callResult, 1)
			go func() {
				payload, err := client.Call(cancelled, core.RelayRequestBeginLiveBaseline{})
				work <- callResult{payload, err}
			}()
			if err := messages.Changed(context.Background()); err != nil {
				t.Fatal(err)
			}
			blockers := messages.BorrowAndUpdate()
			if !blockers.WorkerIdle || len(blockers.Blockers) != 1 || blockers.Blockers[0].In(l10n.For("fr")) != "la fin de l'outil de premier plan test" {
				t.Fatalf("blockers: %v", blockers)
			}
			time.Sleep(relayRPCTimeout * 4)
			synctest.Wait()
			select {
			case result := <-work:
				t.Fatalf("the wait ended: %v", result.err)
			default:
			}
			if cancel {
				cancelWork()
				if result := <-work; result.err == nil {
					t.Fatal("a cancelled adoption wait succeeded")
				}
			} else {
				close(release)
				result := <-work
				if result.err != nil {
					t.Fatal(result.err)
				}
				if _, started := result.payload.(core.RelayResponsePayloadLiveBaselineStarted); !started {
					t.Fatalf("%#v", result.payload)
				}
			}
			client.Close()
			if err := <-peer; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Hard-won: #1673: a remote harness reload answered after the 15 s relay deadline was abandoned although the worker went on to commit it.
func TestInPlaceReloadWaitsForTheWorkerPastTheControlDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, workerEnd := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		release := make(chan struct{})
		requested := make(chan struct{})
		peer := make(chan error, 1)
		go func() {
			defer workerEnd.Close()
			peer <- func() error {
				envelope, err := readRequestFrame(bufio.NewReader(workerEnd))
				if err != nil {
					return err
				}
				if reload, ok := envelope.Request.(core.RelayRequestRestartHarnessInPlace); !ok || reload.IdleFor != core.MovePurposeQuotaRetry {
					return fmt.Errorf("unexpected request: %s", core.RelayRequestMethodName(envelope.Request))
				}
				close(requested)
				<-release
				return writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
					RequestID:       envelope.RequestID,
					ProtocolVersion: envelope.ProtocolVersion,
					Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHarnessRestartedInPlace{}},
				})
			}()
		}()
		var launch core.WorkerLaunchConfig
		launchJSON := fmt.Sprintf(`{"session_id":%q,"harness":"claude","bridge_command":"/usr/bin/false","bridge_args":[],"environment":{},"cwd":"workspace","execution_policy":true}`, SessionID)
		if err := json.Unmarshal([]byte(launchJSON), &launch); err != nil {
			t.Fatal(err)
		}
		work := make(chan error, 1)
		go func() {
			candidate := "candidate-1"
			work <- client.RestartHarnessInPlace(context.Background(), core.RelayRequestRestartHarnessInPlace{
				OperationID: "move-1", ExpectedStoreID: "store-1", LaunchConfig: launch, CandidateID: &candidate, IdleFor: core.MovePurposeQuotaRetry,
			})
		}()
		<-requested
		time.Sleep(relayRPCTimeout * 4)
		synctest.Wait()
		select {
		case err := <-work:
			t.Fatalf("the control deadline must not cover the reload: %v", err)
		default:
		}
		close(release)
		if err := <-work; err != nil {
			t.Fatal(err)
		}
		if client.abandoned != nil {
			t.Fatalf("abandoned: %s", *client.abandoned)
		}
		if err := <-peer; err != nil {
			t.Fatal(err)
		}
		client.Close()
	})
}

func TestAwsRenewalUsesThePinnedProfileForScopedAndUnscopedSessions(t *testing.T) {
	defer skipWhenUnported(t)
	scratch := t.TempDir()
	home := filepath.Join(scratch, "codex")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(scratch, "token")
	mustWrite(t, token, "pat")
	cli := GrantingAwsCli(scratch)
	export := filepath.Join(scratch, "export.json")
	mustWrite(t, export, `{"Version":1,"AccessKeyId":"exported","SecretAccessKey":"secret"}`)
	calls := filepath.Join(scratch, "calls")
	StandInProgram(cli, "aws", fmt.Sprintf(
		"note(%+q, sys.argv[1] + \" \" + os.environ.get(\"AWS_PROFILE\", \"\"))\nif sys.argv[1] == \"configure\":\n    emit(%+q)\nelif sys.argv[1] == \"sts\":\n    emit(%+q)\n",
		calls, export, filepath.Join(scratch, "granted.json")))

	config := core.DefaultConfig().WithLocalTargets()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.Environment.Insert("PATH", cli)
	profile.Environment.Insert("MJ_TEST_AWS_HELPER", "1")
	profile.Environment.Insert("MJ_TEST_PYTHON", core.TestPython())
	var state core.StateState
	sourceConfig := filepath.Join(home, "config.toml")
	bedrock := "model_provider = \"amazon-bedrock-runtime\"\n[model_providers.amazon-bedrock-runtime.aws]\n"
	for _, test := range []struct {
		scoped  bool
		changed string
	}{{false, "from-file"}, {true, "from-environment"}} {
		profile.AWS = nil
		if test.scoped {
			role := RoleConfig()
			profile.AWS = &role
		}
		profile.Environment.Insert("AWS_PROFILE", "from-environment")
		contents := bedrock + "profile = \"from-file\"\n"
		if test.scoped {
			contents = bedrock
		}
		mustWrite(t, sourceConfig, contents)
		config.Profiles["codex"] = profile

		for _, generation := range []struct{ name, expected string }{{"existing", "original"}, {"fresh", test.changed}} {
			id := generation.name + "-" + test.changed
			session := store.CheckpointTestSession(id)
			session.TargetTemplateID = "docker"
			session.Target = core.TargetLocatorLocalDocker{ContainerID: strings.Repeat("c", 64)}
			root := filepath.Join(scratch, id)
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			state.Sessions.Insert(id, session)
			staged := "original"
			if generation.name != "existing" {
				source, err := workerlaunch.AwsCredentialSource(&config, &state, id)
				if err != nil || source == nil {
					t.Fatalf("%v, %v", source, err)
				}
				staged = source.Environment["AWS_PROFILE"]
			}
			state.Sessions.GetMut(id).StagedAwsProfile = &staged
			target := AwsSyncSessionNamed(home, root, token, cli, id, nil)
			syncSource, _, err := workerlaunch.AwsCredentialSyncSource(&config, &state, id)
			if err != nil {
				t.Fatal(err)
			}
			target.AwsCredentials = syncSource
			outcomes := reconcileProfile(context.Background(), []core.CredentialSyncTarget{target}, nil)
			for _, outcome := range outcomes {
				if len(outcome.StepFailures) != 0 {
					t.Fatalf("%#v", outcomes)
				}
			}
			encoded, err := os.ReadFile(filepath.Join(root, "aws"))
			if err != nil {
				t.Fatal(err)
			}
			var installed map[string]any
			if err := json.Unmarshal(encoded, &installed); err != nil {
				t.Fatal(err)
			}
			if installed["Profile"] != generation.expected {
				t.Fatalf("%s: profile %v, want %s", id, installed["Profile"], generation.expected)
			}
			if exists(filepath.Join(root, "aws-scope.json")) != test.scoped {
				t.Fatalf("%s: scope record present: %v", id, !test.scoped)
			}
		}
	}

	recorded, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if string(recorded) != "configure original\nconfigure from-file\nsts original\nsts from-environment\n" {
		t.Fatalf("%q", recorded)
	}
}

func TestFileAttachmentSubmissionRefusesProtocol89BeforeWritingARequest(t *testing.T) {
	ctx := context.Background()
	spec := core.NewCommandSpec("sh", []string{"-c", oldProtocolFixture(89, "old")}).WithPurpose("protocol 89 attachment test")
	client, err := connectWithTimeout(ctx, &spec, SessionID, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	reference, err := core.NewFileAttachmentRef([]byte("abc"), "input.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	before := client.nextRequest
	mimeType, size := reference.MimeType, int64(reference.Size)
	_, err = client.Submit(ctx, "file-prompt", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{
		Kind: acpschema.ContentBlockKindResourceLink,
		ResourceLink: &acpschema.ResourceLink{
			Name: reference.Filename, URI: reference.URI(), MimeType: &mimeType, Size: &size,
		},
	}}})
	if err == nil {
		t.Fatal("the submission was accepted")
	}
	var refusal core.Refusal
	if !errors.As(err, &refusal) || !refusal.Equal(core.RefusalPrecondition(
		"this session's worker predates file attachments; restart the session to attach files")) {
		t.Fatalf("%v", err)
	}
	if client.nextRequest != before {
		t.Fatal("a request was written")
	}
}

// Hard-won: #1675: Create readiness persisted relay events before Create committed
func TestCreateReadinessUsesOneStatusOnlyRelayAtTheNegotiatedProtocol(t *testing.T) {
	directory := t.TempDir()
	relay, err := worker.DurableRelayOpen(directory, SessionID, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	ready := relay.OperationalState()
	native := "native"
	acpReady := true
	ready.NativeSessionID = &native
	ready.ACPReady = &acpReady
	preparing := ready
	preparing.HarnessPreparation = core.HarnessPreparationPreparing{Step: "install", SinceMs: 3}
	closed := preparing
	closed.Execution = core.RelayExecutionStateClosed
	failed := closed
	failed.HarnessPreparation = core.HarnessPreparationFailed{Step: "install", Error: "unavailable", AtMs: 3}
	statuses := filepath.Join(directory, "statuses.json")
	encoded, err := core.SerdeJSON([]core.RelayOperationalState{preparing, ready, closed, failed})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statuses, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	protocol := core.RelayWorkerStartupDeadlineProtocol - 1
	fixture := `
import json, sys
protocol = int(sys.argv[1])

def respond(method, payload):
    request = json.loads(sys.stdin.readline())
    assert request["request"]["method"] == method, request
    print(json.dumps(dict(request_id=request["request_id"], protocol_version=protocol,
                          result="ok", payload=dict(type=method, data=payload))), flush=True)

respond("hello", dict(negotiated=protocol, relay_version="old", session_id=sys.argv[2]))
with open(sys.argv[3]) as statuses:
    for status in json.load(statuses):
        respond("status", status)
assert not sys.stdin.readline()
`
	ctx := context.Background()
	spec := core.NewCommandSpec(core.TestPython(), []string{"-c", fixture, strconv.FormatUint(uint64(protocol), 10), SessionID, statuses})
	client, err := connectWithTimeout(ctx, &spec, SessionID, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.ProtocolVersion() != protocol {
		t.Fatalf("protocol: %d", client.ProtocolVersion())
	}
	nextRequest := client.nextRequest
	readiness := func() NativeSessionReadiness {
		t.Helper()
		result, err := client.NativeSessionReadiness(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := readiness(); got.Kind != NativeSessionReadinessKindPreparing || got.Step != "install" || got.SinceMs != 3 {
		t.Fatalf("%#v", got)
	}
	if got := readiness(); got.Kind != NativeSessionReadinessKindReady || got.SessionID != "native" {
		t.Fatalf("%#v", got)
	}
	if got := readiness(); got.Kind != NativeSessionReadinessKindClosed {
		t.Fatalf("%#v", got)
	}
	if got := readiness(); got.Kind != NativeSessionReadinessKindPreparationFailed || got.Step != "install" || got.Error != "unavailable" {
		t.Fatalf("%#v", got)
	}
	if client.nextRequest != nextRequest+4 {
		t.Fatalf("next request %d, want %d", client.nextRequest, nextRequest+4)
	}
}

func TestPipelineReadsPreserveRejectionsAndReuseSequentialLegacyStream(t *testing.T) {
	ctx := context.Background()
	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	client.protocolVersion = 1
	peer := make(chan error, 1)
	go func() {
		defer workerEnd.Close()
		peer <- func() error {
			reader := bufio.NewReader(workerEnd)
			// Do not answer until both requests arrive: stop-and-wait deadlocks.
			var requests []core.RelayRequestEnvelope
			for range 2 {
				request, err := readRequestFrame(reader)
				if err != nil {
					return err
				}
				requests = append(requests, request)
			}
			for index, request := range requests {
				var body core.RelayResponseBody = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAttachmentPresent{Present: true}}
				if index == 0 {
					body = core.RelayError(core.RelayErrorCodeInternal, "one read failed", false, nil)
				}
				if err := writeResponseFrame(workerEnd, core.RelayResponseEnvelope{RequestID: request.RequestID, ProtocolVersion: 1, Body: body}); err != nil {
					return err
				}
			}
			request, err := readRequestFrame(reader)
			if err != nil {
				return err
			}
			return writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
				RequestID: request.RequestID, ProtocolVersion: 1,
				Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAttachmentPresent{Present: false}},
			})
		}()
	}()
	replies, err := client.CallMany(ctx, []core.RelayRequest{core.RelayRequestStatus{}, core.RelayRequestStatus{}})
	if err != nil {
		t.Fatal(err)
	}
	var rejected *RelayRejected
	if len(replies) != 2 || !errors.As(replies[0].Err, &rejected) {
		t.Fatalf("%#v", replies)
	}
	if replies[1].Err != nil {
		t.Fatal(replies[1].Err)
	}
	if present, ok := replies[1].Value.(core.RelayResponsePayloadAttachmentPresent); !ok || !present.Present {
		t.Fatalf("%#v", replies[1].Value)
	}
	if client.abandoned != nil {
		t.Fatalf("abandoned: %s", *client.abandoned)
	}
	if _, err := client.Call(ctx, core.RelayRequestStatus{}); err != nil {
		t.Fatal(err)
	}
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	client.Close()
}

func TestPipelineRefusesWritesBeforeWireAndAbandonsOnEof(t *testing.T) {
	ctx := context.Background()
	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	nextRequest := client.nextRequest
	if _, err := client.CallMany(ctx, []core.RelayRequest{
		core.RelayRequestStatus{},
		core.RelayRequestAcknowledge{ThroughOrdinal: 1, ThroughDigest: strings.Repeat("a", 64)},
	}); err == nil {
		t.Fatal("a write was pipelined")
	}
	if client.nextRequest != nextRequest {
		t.Fatal("a request was numbered")
	}
	if client.abandoned != nil {
		t.Fatal("a refused pipeline abandoned the connection")
	}
	client.protocolVersion = 1
	if _, err := client.CallMany(ctx, []core.RelayRequest{core.RelayRequestCpuUsage{}}); err == nil {
		t.Fatal("a request the protocol lacks was pipelined")
	}
	if client.nextRequest != nextRequest {
		t.Fatal("a request was numbered")
	}
	if client.abandoned != nil {
		t.Fatal("a refused pipeline abandoned the connection")
	}
	workerEnd.Close()
	if _, err := client.CallMany(ctx, []core.RelayRequest{core.RelayRequestStatus{}}); err == nil {
		t.Fatal("a pipeline on a closed connection succeeded")
	}
	if client.abandoned == nil {
		t.Fatal("the closed connection was not abandoned")
	}
	if _, err := client.CallMany(ctx, []core.RelayRequest{core.RelayRequestStatus{}}); err == nil {
		t.Fatal("an abandoned connection was used")
	}
	client.Close()
}

func TestPipelineAbandonsOnSharedDeadlineOrCrossedResponse(t *testing.T) {
	for _, crossed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			controller, workerEnd := net.Pipe()
			client := duplexRelayClient(controller, SessionID)
			client.requestTimeout = time.Second
			stop := make(chan struct{})
			peer := make(chan error, 1)
			go func() {
				defer workerEnd.Close()
				peer <- func() error {
					request, err := readRequestFrame(bufio.NewReader(workerEnd))
					if err != nil {
						return err
					}
					if crossed {
						if err := writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
							RequestID: "wrong", ProtocolVersion: request.ProtocolVersion,
							Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAttachmentPresent{Present: true}},
						}); err != nil {
							return err
						}
					}
					<-stop
					return nil
				}()
			}()
			_, err := client.CallMany(ctx, []core.RelayRequest{core.RelayRequestStatus{}, core.RelayRequestStatus{}})
			want := "timed out"
			if crossed {
				want = "mismatch"
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("crossed %v: %v", crossed, err)
			}
			if client.abandoned == nil {
				t.Fatal("the connection was not abandoned")
			}
			if _, err := client.Call(ctx, core.RelayRequestStatus{}); err == nil {
				t.Fatal("an abandoned connection was used")
			}
			close(stop)
			client.Close()
			if err := <-peer; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSubmitPipelinesDeduplicatedImageAndFilePresenceBeforeSubmit(t *testing.T) {
	ctx := context.Background()
	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	image, err := core.NewAttachmentRef([]byte("\x89PNG\r\n\x1a\nimage"), "image/png", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	file, err := core.NewFileAttachmentRef([]byte("file"), "a.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	peer := make(chan error, 1)
	go func() {
		defer workerEnd.Close()
		peer <- func() error {
			reader := bufio.NewReader(workerEnd)
			var requests []core.RelayRequestEnvelope
			for range 2 {
				request, err := readRequestFrame(reader)
				if err != nil {
					return err
				}
				requests = append(requests, request)
			}
			if _, ok := requests[0].Request.(core.RelayRequestAttachmentPresent); !ok {
				return fmt.Errorf("first request: %s", core.RelayRequestMethodName(requests[0].Request))
			}
			if _, ok := requests[1].Request.(core.RelayRequestFileAttachmentPresent); !ok {
				return fmt.Errorf("second request: %s", core.RelayRequestMethodName(requests[1].Request))
			}
			for _, request := range requests {
				if err := writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
					RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion,
					Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAttachmentPresent{Present: true}},
				}); err != nil {
					return err
				}
			}
			request, err := readRequestFrame(reader)
			if err != nil {
				return err
			}
			if _, ok := request.Request.(core.RelayRequestSubmit); !ok {
				return fmt.Errorf("third request: %s", core.RelayRequestMethodName(request.Request))
			}
			// The submission's application reply is irrelevant to presence ordering.
			return nil
		}()
	}()
	imageBlock, fileBlock := promptBlocksOf(&image, &file)
	if _, err := client.Submit(ctx, "images", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{imageBlock, fileBlock, imageBlock, fileBlock}}); err == nil {
		t.Fatal("the submission was accepted")
	}
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	client.Close()
}

// promptBlocksOf is the image and file reference blocks as the relay's prompt
// command carries them: the stable ACP schema.
func promptBlocksOf(image *core.AttachmentRef, file *core.FileAttachmentRef) (acpschema.ContentBlock, acpschema.ContentBlock) {
	reference := image.ContentBlock()
	imageBlock := acpschema.ContentBlock{
		Kind:  acpschema.ContentBlockKindImage,
		Image: &acpschema.ImageContent{Data: reference.Image.Data, MimeType: reference.Image.MimeType, URI: reference.Image.URI},
	}
	mimeType, size := file.MimeType, int64(file.Size)
	fileBlock := acpschema.ContentBlock{
		Kind:         acpschema.ContentBlockKindResourceLink,
		ResourceLink: &acpschema.ResourceLink{Name: file.Filename, URI: file.URI(), MimeType: &mimeType, Size: &size},
	}
	return imageBlock, fileBlock
}

// realWorkerClient starts a real worker over root and returns a relay client
// connected to its control socket. The worker stops when the test ends.
func realWorkerClient(t *testing.T, root string) *RelayClient {
	t.Helper()
	durable, err := worker.DurableRelayOpen(root, SessionID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := durable.RecordObservation(core.RelayObservationClosed{}); err != nil {
		t.Fatal(err)
	}
	// Dropped, so the real worker can open the journal.
	durable.Shutdown()
	var config core.WorkerLaunchConfig
	launchJSON, err := core.SerdeJSON(map[string]any{
		"session_id": SessionID, "harness": "codex", "harness_home": root,
		"bridge_command": "/usr/bin/false", "bridge_args": []any{}, "environment": map[string]any{},
		"cwd": root, "execution_policy": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(launchJSON, &config); err != nil {
		t.Fatal(err)
	}
	daemonCtx, stopDaemon := context.WithCancel(context.Background())
	daemon := make(chan error, 1)
	go func() { daemon <- worker.RunDaemon(daemonCtx, root, config) }()
	exited := false
	t.Cleanup(func() {
		stopDaemon()
		if !exited {
			if err := <-daemon; err != nil {
				t.Errorf("real worker: %v", err)
			}
		}
	})
	var stream net.Conn
	deadline := time.Now().Add(10 * time.Second)
	for {
		// A Windows worker serves a loopback port named by a descriptor at the
		// socket's path, which only this dials.
		connection, err := core.ConnectLocalStream(filepath.Join(root, "control.sock"))
		if err == nil {
			stream = connection
			break
		}
		select {
		case result := <-daemon:
			exited = true
			t.Fatalf("real worker exited before accepting: %v", result)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the real worker never accepted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	unused, _ := net.Pipe()
	client := duplexRelayClient(unused, SessionID)
	client.input = stream
	client.output = bufio.NewReader(stream)
	client.outputCloser = stream
	t.Cleanup(client.Close)
	return client
}

func TestCallManyReadsRealWorkerUnixServerInOrder(t *testing.T) {
	// Short: the test dials the worker's control socket here by its full path.
	client := realWorkerClient(t, core.ShortTempDir(t))
	ctx := context.Background()
	replies, err := client.CallMany(ctx, []core.RelayRequest{core.RelayRequestStatus{}, core.RelayRequestHistoryRequests{}})
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 2 || replies[0].Err != nil || replies[1].Err != nil {
		t.Fatalf("%#v", replies)
	}
	status, ok := replies[0].Value.(core.RelayResponsePayloadStatus)
	if !ok || status.State.Execution != core.RelayExecutionStateClosed {
		t.Fatalf("%#v", replies[0].Value)
	}
	history, ok := replies[1].Value.(core.RelayResponsePayloadHistoryRequests)
	if !ok || len(history.Requests) != 0 {
		t.Fatalf("%#v", replies[1].Value)
	}
	if _, err := client.Status(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPipelineDrainsRepliesWhileFeedingMoreThanPipeCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	reference, err := core.NewAttachmentRef([]byte("\x89PNG\r\n\x1a\nimage"), "image/png", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	const count = 1500
	requests := make([]core.RelayRequest, count)
	for index := range requests {
		requests[index] = core.RelayRequestAttachmentPresent{Reference: reference}
	}
	peer := make(chan error, 1)
	go func() {
		defer workerEnd.Close()
		peer <- func() error {
			reader := bufio.NewReader(workerEnd)
			requestBytes, responseBytes := 0, 0
			for range count {
				line, err := reader.ReadBytes('\n')
				if err != nil {
					return err
				}
				requestBytes += len(line)
				var request core.RelayRequestEnvelope
				if err := request.UnmarshalJSON(line); err != nil {
					return err
				}
				response, err := core.SerdeJSON(core.RelayResponseEnvelope{
					RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion,
					Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAttachmentPresent{Present: true}},
				})
				if err != nil {
					return err
				}
				response = append(response, '\n')
				responseBytes += len(response)
				// Match the worker: reply fully before reading its next request.
				if _, err := workerEnd.Write(response); err != nil {
					return err
				}
			}
			if requestBytes <= 64*1024 || responseBytes <= 64*1024 {
				return fmt.Errorf("the traffic was %d and %d bytes", requestBytes, responseBytes)
			}
			return nil
		}()
	}()
	replies, err := client.CallMany(ctx, requests)
	if err != nil {
		t.Fatalf("pipelined traffic must not deadlock bounded pipes: %v", err)
	}
	if len(replies) != count {
		t.Fatalf("replies: %d", len(replies))
	}
	for _, reply := range replies {
		if present, ok := reply.Value.(core.RelayResponsePayloadAttachmentPresent); reply.Err != nil || !ok || !present.Present {
			t.Fatalf("%#v", reply)
		}
	}
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	client.Close()
}

func TestPipelineObservationKeepsItsDeadlineBeforeALongAttachSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, workerEnd := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		client.requestTimeout = time.Second
		seen := make(chan struct{})
		stop := make(chan struct{})
		peer := make(chan error, 1)
		go func() {
			defer workerEnd.Close()
			peer <- func() error {
				request, err := readRequestFrame(bufio.NewReader(workerEnd))
				if err != nil {
					return err
				}
				if _, ok := request.Request.(core.RelayRequestCpuUsage); !ok {
					return fmt.Errorf("unexpected request: %s", core.RelayRequestMethodName(request.Request))
				}
				close(seen)
				<-stop
				return nil
			}()
		}()
		started := time.Now()
		result := make(chan error, 1)
		go func() {
			_, err := client.CallMany(context.Background(), []core.RelayRequest{
				core.RelayRequestCpuUsage{},
				core.RelayRequestAttach{AfterOrdinal: 0, AfterDigest: core.RelayEventGenesisDigest},
			})
			result <- err
		}()
		<-seen
		err := <-result
		if err == nil || !strings.Contains(err.Error(), "cpu_usage timed out after 1 seconds") {
			t.Fatalf("%v", err)
		}
		if elapsed := time.Since(started); elapsed != time.Second {
			t.Fatalf("elapsed %v", elapsed)
		}
		if client.abandoned == nil {
			t.Fatal("the connection was not abandoned")
		}
		close(stop)
		client.Close()
		if err := <-peer; err != nil {
			t.Fatal(err)
		}
	})
}

// The worker's times are placed between the write of the pipeline and the
// arrival of the attach reply itself. A slow reply after it must not make a
// failure or the harness's last activity look more recent.
func TestALaterReplyDoesNotDelayAnAttachsArrival(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const before, after = 3 * time.Second, 10 * time.Second
		controller, workerEnd := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		client.requestTimeout = time.Minute
		peer := make(chan error, 1)
		go func() {
			defer workerEnd.Close()
			peer <- func() error {
				input := bufio.NewReader(workerEnd)
				for range 4 {
					request, err := readRequestFrame(input)
					if err != nil {
						return err
					}
					var payload core.RelayResponsePayload
					switch request.Request.(type) {
					case core.RelayRequestHistoryRequests:
						time.Sleep(before)
						payload = core.RelayResponsePayloadHistoryRequests{Requests: []core.HistoryRequest{}}
					case core.RelayRequestAttach:
						workerMs := core.EpochMillis()
						snapshot := core.NewRelaySnapshot(SessionID)
						state := snapshot.OperationalState()
						state.LastACPActivityAtMs = &workerMs
						payload = core.RelayResponsePayloadAttached{State: state, ThroughDigest: state.LatestDigest, WorkerTimeMs: &workerMs}
					case core.RelayRequestCpuUsage:
						time.Sleep(after)
						payload = core.RelayResponsePayloadCpuUsage{}
					default:
						return fmt.Errorf("unexpected request: %s", core.RelayRequestMethodName(request.Request))
					}
					if err := writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
						RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion,
						Body: core.RelayResponseBodyOk{Payload: payload},
					}); err != nil {
						return err
					}
				}
				return nil
			}()
		}()
		sent := core.EpochMillis()
		attach := client.attachRequest(0, core.RelayEventGenesisDigest)
		replies, err := client.CallMany(t.Context(), []core.RelayRequest{core.RelayRequestHistoryRequests{}, attach, core.RelayRequestCpuUsage{}})
		if err != nil {
			t.Fatal(err)
		}
		if waited := core.EpochMillis() - sent; waited != (before + after).Milliseconds() {
			t.Fatalf("the pipeline took %d ms", waited)
		}
		attachment, err := client.decodeAttachment(attach, replies[1])
		if err != nil {
			t.Fatal(err)
		}
		answered := sent + before.Milliseconds()
		if at := *attachment.State.Get().LastACPActivityAtMs; at != answered {
			t.Fatalf("the last activity moved by %d ms", at-answered)
		}
		if earliest, latest := attachment.Clock.Earliest(answered), attachment.Clock.Latest(answered); earliest != sent || latest != answered {
			t.Fatalf("the attach was placed between %d and %d ms after the write, want 0 and %d", earliest-sent, latest-sent, before.Milliseconds())
		}

		// An attach on its own is measured the same way.
		sent = core.EpochMillis()
		attachment, err = client.Attach(t.Context(), 0, core.RelayEventGenesisDigest)
		if err != nil {
			t.Fatal(err)
		}
		if earliest, latest := attachment.Clock.Earliest(sent), attachment.Clock.Latest(sent); earliest != sent || latest != sent {
			t.Fatalf("a lone attach was placed between %d and %d ms after the write", earliest-sent, latest-sent)
		}
		client.Close()
		if err := <-peer; err != nil {
			t.Fatal(err)
		}
	})
}

func TestReadinessLongPollKeepsTheWorkerHoldInItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, workerEnd := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		client.requestTimeout = time.Second
		peer := make(chan error, 1)
		go func() {
			defer workerEnd.Close()
			peer <- func() error {
				request, err := readRequestFrame(bufio.NewReader(workerEnd))
				if err != nil {
					return err
				}
				if _, ok := request.Request.(core.RelayRequestWaitForChange); !ok {
					return fmt.Errorf("unexpected request: %s", core.RelayRequestMethodName(request.Request))
				}
				time.Sleep(core.RelayChangeWaitBound)
				return writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
					RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion,
					Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadChangeObserved{
						LatestOrdinal: 0, StateDigest: "same",
					}},
				})
			}()
		}()
		never := make(chan struct{})
		changed, err := client.WaitReadinessChange(context.Background(), ReadinessPosition{Ordinal: 0, Digest: "same"}, never)
		if err != nil {
			t.Fatal(err)
		}
		if !changed {
			t.Fatal("the wait reported no change")
		}
		if client.abandoned != nil {
			t.Fatalf("abandoned: %s", *client.abandoned)
		}
		if err := <-peer; err != nil {
			t.Fatal(err)
		}
		client.Close()
	})
}

func TestCanonicalSkillsForSecondaryProfileUsesLayeredSources(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	canonical := filepath.Join(root, "claude")
	secondary := filepath.Join(root, "claude2")
	for _, path := range []string{
		filepath.Join(shared, "one/file"),
		filepath.Join(canonical, "skills/two/file"),
		filepath.Join(secondary, "skills/two/override"),
		filepath.Join(secondary, "skills/unique/file"),
	} {
		mustWrite(t, path, "content")
	}
	target := SkillsSyncTarget(secondary)
	target.SkillsScope = core.SkillsScopeIsolated
	target.Harness = core.HarnessKindClaude
	target.SkillSources = core.SkillSourcesLayered(shared, canonical)
	collected := CollectCanonicalSkills(&target)
	archive, err := collected.forFormat(core.SkillsArchiveFormatGzip, core.SkillsScopeIsolated)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, entry := range archive.Entries() {
		paths = append(paths, entry.Path)
	}
	requireEqual(t, []string{"skills/one/file", "skills/two/override", "skills/unique/file"}, paths, "paths")
	if err := os.RemoveAll(filepath.Join(secondary, "skills/two")); err != nil {
		t.Fatal(err)
	}
	updated, err := CanonicalSessionSkills(&target, core.SkillsArchiveFormatGzip)
	if err != nil {
		t.Fatal(err)
	}
	paths = nil
	for _, entry := range updated.Entries() {
		paths = append(paths, entry.Path)
	}
	requireEqual(t, []string{"skills/one/file", "skills/two/file", "skills/unique/file"}, paths, "after removing override")

}

// Exercises connection ownership at the relay protocol boundary: a snapshot
// exists only in the proxy that began it, and failed bulk work must not poison
// the control stream.
func TestBulkTransfersPreserveControlConnectionOwnership(t *testing.T) {
	const child = "MJ_BULK_LANE_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("worker_client::tests", "TestBulkTransfersPreserveControlConnectionOwnership")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	ctx := context.Background()
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	captured := core.NewCapturedLog()
	slog.SetDefault(slog.New(captured))
	root := t.TempDir()
	log := filepath.Join(root, "requests")
	script := `
import sys, json, os, base64
session, log, protocol = sys.argv[1], sys.argv[2], int(sys.argv[3])
snapshot = None
for line in sys.stdin:
    req = json.loads(line)
    method = req["request"]["method"]
    params = req["request"].get("params", {})
    with open(log, "a", newline="\n") as f: f.write(str(os.getpid()) + " " + method + "\n")
    if method == "hello":
        payload = {"type":"hello", "data":{"negotiated":protocol,"relay_version":"bulk-test","session_id":session}}
    elif method in ("skills_state", "install_skills"):
        if method == "install_skills" and base64.b64decode(params["data"]) == b"fail":
            sys.exit(1)
        payload = {"type":"skills_state","data":{"present":True,"fingerprint":"test"}}
    elif method in ("attachment_present", "file_attachment_present"):
        payload = {"type":"attachment_present","data":{"present":False}}
    elif method in ("install_attachment", "install_file_attachment"):
        payload = {"type":"attachment_installed"}
    elif method == "submit":
        payload = {"type":"accepted","data":{"command_id":params["command_id"],"ordinal":1}}
    elif method in ("read_attachment", "read_file_attachment"):
        filename = params["reference"].get("filename", "")
        if filename == "disconnect":
            sys.exit(1)
        if filename == "reject":
            print(json.dumps({"request_id":req["request_id"],"protocol_version":protocol,"result":"error","error":{"code":"internal","message":"blob rejected permanently","retryable":False}}), flush=True)
            continue
        data = b"\x89PNG\r\n\x1a\nrecovered" if method == "read_attachment" else b"recovered-file"
        if filename == "continued": data = b"continued"
        payload = {"type":"attachment_data","data":{"data":base64.b64encode(data).decode()}}
    elif method == "begin_live_baseline":
        print(json.dumps({"request_id":req["request_id"],"protocol_version":protocol,"result":"ok","payload":{"type":"live_baseline_waiting","data":{"blockers":["held-turn"]}}}), flush=True)
        snapshot = b" " * 70000 + b"invalid-json"
        payload = {"type":"live_baseline_started","data":{"total_bytes":len(snapshot)}}
    elif method == "read_live_baseline_page":
        assert snapshot is not None
        offset = params["offset"]
        end = min(offset + 35000, len(snapshot))
        payload = {"type":"live_baseline_page","data":{"page":{"offset":offset,"next_offset":end,"complete":end==len(snapshot),"chunk":base64.b64encode(snapshot[offset:end]).decode()}}}
    else: raise AssertionError(method)
    print(json.dumps({"request_id":req["request_id"],"protocol_version":protocol,"result":"ok","payload":payload}), flush=True)
`
	local := core.NewCommandSpec(core.TestPython(), []string{
		"-c", script, SessionID, log, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10),
	})
	target := core.SshTarget{Destination: "bulk-fixture", SSHArgs: []string{}}
	control := local.WithSSHSession(&target, core.SshTrafficClassControl)

	client, err := ConnectRelayClient(ctx, &control, SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if client.bulkSpec == nil {
		t.Fatal("no bulk spec")
	}
	requireEqual(t, control.Args, client.bulkSpec.Args, "bulk arguments")
	if client.bulkSpec.SSHSession == nil || client.bulkSpec.SSHSession.Class != core.SshTrafficClassBulk {
		t.Fatalf("bulk session: %#v", client.bulkSpec.SSHSession)
	}
	if _, err := client.InstallSkills(ctx, slices.Repeat([]byte("x"), 70000)); err != nil {
		t.Fatal(err)
	}
	bytes := []byte("\x89PNG\r\n\x1a\nimage")
	reference, err := core.NewAttachmentRef(bytes, "image/png", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	store, err := core.AttachmentStoreController(SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Install(&reference, bytes); err != nil {
		t.Fatal(err)
	}
	if err := client.EnsureAttachment(ctx, &reference); err != nil {
		t.Fatal(err)
	}
	file, err := core.NewFileAttachmentRef([]byte("file"), "test.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InstallFile(&file, []byte("file")); err != nil {
		t.Fatal(err)
	}
	imageBlock, fileBlock := promptBlocksOf(&reference, &file)
	if _, err := client.Submit(ctx, "batch", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{imageBlock, fileBlock, imageBlock, fileBlock}}); err != nil {
		t.Fatal(err)
	}

	recoveredImage, err := core.NewAttachmentRef([]byte("\x89PNG\r\n\x1a\nrecovered"), "image/png", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	recoveredFile, err := core.NewFileAttachmentRef([]byte("recovered-file"), "recovered.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CacheAttachments(ctx,
		[]core.AttachmentRef{recoveredImage, reference, recoveredImage},
		[]core.FileAttachmentRef{recoveredFile, file, recoveredFile}); err != nil {
		t.Fatal(err)
	}
	if held, err := store.Contains(&recoveredImage); err != nil || !held {
		t.Fatalf("recovered image cached: %v, %v", held, err)
	}
	if held, err := store.ContainsFile(&recoveredFile); err != nil || !held {
		t.Fatalf("recovered file cached: %v, %v", held, err)
	}
	// A second pass with everything cached must not open another proxy.
	if err := client.CacheAttachments(ctx, []core.AttachmentRef{recoveredImage}, []core.FileAttachmentRef{recoveredFile}); err != nil {
		t.Fatal(err)
	}
	progress, observed := async.NewWatch(AdoptionWait{})
	client.SetAdoptionWaitProgress(progress)
	_, err = client.LiveSessionBaseline(ctx)
	if err == nil {
		t.Fatal("an undecodable baseline was accepted")
	}
	if blockers := observed.Borrow(); !blockers.WorkerIdle || len(blockers.Blockers) != 1 || blockers.Blockers[0].In(l10n.For("fr")) != "held-turn" {
		t.Fatalf("blockers: %v", blockers)
	}
	if !strings.Contains(err.Error(), "decode live recovery baseline") {
		t.Fatalf("%v", err)
	}
	_, err = client.InstallSkills(ctx, []byte("fail"))
	if err == nil || RelayTransportDeadMarks(err) || RelayTransportDeadMarksFailedHandshake(err) {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), "bulk relay connection failed") {
		t.Fatalf("%v", err)
	}
	rejected, err := core.NewFileAttachmentRef([]byte("reject"), "reject", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	continued, err := core.NewFileAttachmentRef([]byte("continued"), "continued", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CacheAttachments(ctx, nil, []core.FileAttachmentRef{rejected, continued}); err != nil {
		t.Fatal(err)
	}
	if held, err := store.ContainsFile(&rejected); err != nil || held {
		t.Fatalf("rejected file cached: %v, %v", held, err)
	}
	if held, err := store.ContainsFile(&continued); err != nil || !held {
		t.Fatalf("continued file cached: %v, %v", held, err)
	}
	if !slices.ContainsFunc(captured.At(slog.LevelWarn), func(line string) bool {
		return strings.Contains(line, "could not cache file attachment during recovery")
	}) {
		t.Fatalf("%#v", captured.At(slog.LevelWarn))
	}
	disconnected, err := core.NewFileAttachmentRef([]byte("disconnect"), "disconnect", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	warningsBefore := len(captured.At(slog.LevelWarn))
	skipped, err := core.NewFileAttachmentRef([]byte("skip-after-disconnect"), "skip-after-disconnect", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CacheAttachments(ctx, nil, []core.FileAttachmentRef{disconnected, skipped}); err != nil {
		t.Fatal(err)
	}
	warnings := captured.At(slog.LevelWarn)
	if len(warnings) != warningsBefore+1 {
		t.Fatalf("%#v", warnings)
	}
	last := warnings[len(warnings)-1]
	if !strings.Contains(last, "could not cache attachments during recovery") || !strings.Contains(last, "bulk relay connection failed") {
		t.Fatalf("%s", last)
	}
	if client.abandoned != nil {
		t.Fatalf("abandoned: %s", *client.abandoned)
	}
	if _, err := client.SkillsState(ctx); err != nil {
		t.Fatal(err)
	}
	broken := core.NewCommandSpec("sh", []string{"-c", "echo bulk-handshake-diagnostic >&2; exit 1"})
	client.bulkSpec = &broken
	_, err = client.InstallSkills(ctx, []byte("connect failure"))
	if err == nil || RelayTransportDeadMarks(err) || RelayTransportDeadMarksFailedHandshake(err) {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), "bulk-handshake-diagnostic") {
		t.Fatalf("%v", err)
	}
	warningsBefore = len(captured.At(slog.LevelWarn))
	if err := client.CacheAttachments(ctx, nil, []core.FileAttachmentRef{disconnected}); err != nil {
		t.Fatal(err)
	}
	warnings = captured.At(slog.LevelWarn)
	if len(warnings) != warningsBefore+1 {
		t.Fatalf("%#v", warnings)
	}
	last = warnings[len(warnings)-1]
	if !strings.Contains(last, "could not cache attachments during recovery") || !strings.Contains(last, "bulk-handshake-diagnostic") {
		t.Fatalf("%s", last)
	}
	if client.abandoned != nil {
		t.Fatalf("abandoned: %s", *client.abandoned)
	}
	if _, err := client.SkillsState(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Detach(ctx); err != nil {
		t.Fatal(err)
	}
	client, err = ConnectRelayClient(ctx, &local, SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if client.bulkSpec != nil {
		t.Fatal("a local relay has a bulk spec")
	}
	if _, err := client.InstallSkills(ctx, []byte("local")); err != nil {
		t.Fatal(err)
	}
	if _, err := client.SkillsState(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.Detach(ctx); err != nil {
		t.Fatal(err)
	}

	text, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	type entry struct{ pid, method string }
	var entries []entry
	for _, line := range strings.Split(strings.TrimSuffix(string(text), "\n"), "\n") {
		pid, method, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("log line %q", line)
		}
		entries = append(entries, entry{pid, method})
	}
	controlPid := entries[0].pid
	filter := func(methods ...string) []entry {
		var found []entry
		for _, candidate := range entries {
			if slices.Contains(methods, candidate.method) {
				found = append(found, candidate)
			}
		}
		return found
	}
	for _, candidate := range filter("attachment_present", "skills_state")[:3] {
		if candidate.pid != controlPid {
			t.Fatalf("%v ran off the control connection", candidate)
		}
	}
	for _, candidate := range filter("install_attachment", "begin_live_baseline", "read_live_baseline_page") {
		if candidate.pid == controlPid {
			t.Fatalf("%v ran on the control connection", candidate)
		}
	}
	uploads := filter("install_attachment", "install_file_attachment")
	if len(uploads) != 3 {
		t.Fatalf("uploads: %v", uploads)
	}
	if uploads[1].pid != uploads[2].pid {
		t.Fatal("one Bulk connection for the prompt")
	}
	if got := len(filter("attachment_present")); got != 2 {
		t.Fatalf("attachment_present: %d", got)
	}
	if got := len(filter("file_attachment_present")); got != 1 {
		t.Fatalf("file_attachment_present: %d", got)
	}
	downloads := filter("read_attachment", "read_file_attachment")
	if len(downloads) != 5 {
		t.Fatalf("downloads: %v", downloads)
	}
	if downloads[0].pid != downloads[1].pid {
		t.Fatal("one Bulk connection for recovery")
	}
	if downloads[0].pid == controlPid {
		t.Fatal("recovery ran on the control connection")
	}
	snapshotPids := map[string]struct{}{}
	for _, candidate := range filter("begin_live_baseline", "read_live_baseline_page") {
		snapshotPids[candidate.pid] = struct{}{}
	}
	if len(snapshotPids) != 1 {
		t.Fatalf("snapshot connections: %v", snapshotPids)
	}
	localEntries := entries[len(entries)-3:]
	for _, candidate := range localEntries {
		if candidate.pid != localEntries[0].pid {
			t.Fatalf("local entries: %v", localEntries)
		}
	}
}

func TestRequestQuiescenceWaitsPastTheOrdinaryRpcTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller, workerEnd := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		client.requestTimeout = 100 * time.Millisecond
		peer := make(chan error, 1)
		go func() {
			defer workerEnd.Close()
			peer <- func() error {
				request, err := readRequestFrame(bufio.NewReader(workerEnd))
				if err != nil {
					return err
				}
				if _, ok := request.Request.(core.RelayRequestRequestQuiesce); !ok {
					return fmt.Errorf("unexpected request: %s", core.RelayRequestMethodName(request.Request))
				}
				time.Sleep(300 * time.Millisecond)
				return writeResponseFrame(workerEnd, core.RelayResponseEnvelope{
					RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion,
					Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadQuiesceAccepted{}},
				})
			}()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		reply, err := client.Call(ctx, core.RelayRequestRequestQuiesce{
			Operation:        "operation",
			Checkout:         "/checkout",
			ChildSessions:    []string{},
			BarrierCommandID: "barrier",
			Expected:         core.RelayCursor{Ordinal: 0, Digest: core.RelayEventGenesisDigest},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := reply.(core.RelayResponsePayloadQuiesceAccepted); !ok {
			t.Fatalf("%#v", reply)
		}
		if client.abandoned != nil {
			t.Fatalf("abandoned: %s", *client.abandoned)
		}
		if err := <-peer; err != nil {
			t.Fatal(err)
		}
		client.Close()
	})
}

func TestLiveSyncCaptureWaitsPastRPCDeadline(t *testing.T) {
	for _, exchange := range []struct {
		request core.RelayRequest
		payload core.RelayResponsePayload
	}{
		{core.RelayRequestPrepareSync{}, core.RelayResponsePayloadSyncPrepared{PrepareID: "prepared", Files: []core.SyncFile{}, Git: []core.RepositoryGitCapture{}}},
		{core.RelayRequestReadSyncRange{}, core.RelayResponsePayloadSyncRange{}},
		{core.RelayRequestReleaseSync{}, core.RelayResponsePayloadSyncReleased{}},
	} {
		request, payload := exchange.request, exchange.payload
		t.Run(core.RelayRequestMethodName(request), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				controller, peer := net.Pipe()
				client := duplexRelayClient(controller, SessionID)
				defer client.Close()
				done := make(chan error, 1)
				go func() {
					defer peer.Close()
					frame, err := readRequestFrame(bufio.NewReader(peer))
					if err == nil {
						time.Sleep(16 * time.Second)
						err = writeResponseFrame(peer, core.RelayResponseEnvelope{
							RequestID: frame.RequestID, ProtocolVersion: frame.ProtocolVersion,
							Body: core.RelayResponseBodyOk{Payload: payload},
						})
					}
					done <- err
				}()
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				_, err := client.Call(ctx, request)
				if err != nil || client.abandoned != nil {
					t.Fatalf("slow response was abandoned: %v", err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// liveSyncProtocol104Peer is a worker from before protocol 105's report
// directories (an old worker at protocol 104), failing the capture of its
// "broken" repository when failed.
func liveSyncProtocol104Peer(failed bool) sessiontypes.RelaySessionTarget {
	script := `import json,sys
failed = sys.argv[1] == 'failed'
for line in sys.stdin:
    req = json.loads(line)
    method = req['request']['method']
    if method == 'hello':
        payload = {'type':'hello','data':{'negotiated':104,'relay_version':'old-worker','session_id':sys.argv[2]}}
    elif method == 'prepare_sync':
        assert 'report_directories' not in req['request']['params']
        repos = req['request']['params']['repositories']
        if failed:
            assert [r['id'] for r in repos] == ['primary', 'broken']
            git = [{'id':'primary','capture':{'type':'borrowed'}},{'id':'broken','capture':{'type':'failed','error':'capture exploded'}}]
        else:
            assert repos == []
            git = [{'id':'','capture':{'type':'borrowed'}}]
        files = [] if failed else [{'path':'git/metadata.json','sync_type':'whole_file','inode':None,'delta':{'type':'unchanged'}}]
        payload = {'type':'sync_prepared','data':{'prepare_id':'fixture','files':files,'worker_fields_ordinal':1,'git':git}}
    elif method == 'release_sync':
        payload = {'type':'sync_released'}
    else:
        raise RuntimeError(method)
    print(json.dumps({'request_id':req['request_id'],'protocol_version':104,'result':'ok','payload':payload}),flush=True)
`
	mode := "legacy"
	if failed {
		mode = "failed"
	}
	return sessiontypes.RelaySessionTarget{
		SessionID: SessionID,
		Spec:      core.NewCommandSpec(core.TestPython(), []string{"-u", "-c", script, mode, SessionID}),
	}
}

func TestLiveSyncProtocol104LegacyEmptyRepositoryCapture(t *testing.T) {
	const child = "MJ_TEST_LIVE_SYNC_LEGACY_104"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, "TestLiveSyncProtocol104LegacyEmptyRepositoryCapture", map[string]string{
			child:         "1",
			"MJ_INSTANCE": "live-sync-legacy-104",
		})
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	session := store.CheckpointTestSession(SessionID)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	var slot core.ProjectMemorySyncSlot
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()
	peer := liveSyncProtocol104Peer(false)
	if _, err := RunLiveSync(ctx, &peer, guard, "legacy", SyncInputs{
		Repositories:      []core.SyncRepository{},
		ReportDirectories: []string{"/reports/child"},
	}); err != nil {
		t.Fatal(err)
	}
	record, err := store.LoadPublishedGeneration(SessionID)
	if err != nil || record == nil {
		t.Fatalf("published generation: %v, %v", record, err)
	}
	var manifest checkpoint.Manifest
	manifestBytes, _, err := record.ReadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.RepositoriesCovered) != 0 {
		t.Fatalf("repositories covered: %v", manifest.RepositoriesCovered)
	}
	if len(manifest.GitOrdinals) != 0 {
		t.Fatalf("git ordinals: %v", manifest.GitOrdinals)
	}
	for _, file := range manifest.Files {
		if strings.HasPrefix(file.Path, "git/") {
			t.Fatalf("a legacy capture published %s", file.Path)
		}
	}
}

func TestFinalLiveSyncPublishValidation(t *testing.T) {
	const child = "MJ_TEST_FINAL_SYNC_VALIDATION"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, "TestFinalLiveSyncPublishValidation", map[string]string{
			child:         "1",
			"MJ_INSTANCE": "final-sync-validation",
		})
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	session := store.CheckpointTestSession(SessionID)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	var slot core.ProjectMemorySyncSlot
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()
	initial := liveSyncProtocol104Peer(false)
	if _, err := RunLiveSync(ctx, &initial, guard, "initial", SyncInputs{Repositories: []core.SyncRepository{}}); err != nil {
		t.Fatal(err)
	}
	published, err := store.LoadPublishedGeneration(SessionID)
	if err != nil || published == nil {
		t.Fatalf("published generation: %v, %v", published, err)
	}
	before := published.Generation
	refused := errors.New("publication refused")
	for _, tc := range []struct {
		name    string
		verdict error
	}{
		{"refused", refused}, {"approved", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			validation := &publishValidation{caller: ctx, request: make(chan *async.OneshotSender[error])}
			peer := liveSyncProtocol104Peer(false)
			reply, response := async.NewOneshot[error]()
			go func() {
				_, err := runFinalLiveSync(ctx, &peer, guard, "final", SyncInputs{Repositories: []core.SyncRepository{}, validation: validation}, false, nil)
				reply.Send(err)
			}()
			checked := false
			validation.serve(response.Ready(), func() error {
				checked = true
				return tc.verdict
			})
			result, err := response.Recv(ctx)
			if !checked || err != nil || !errors.Is(result, tc.verdict) {
				t.Fatalf("checked=%v result=%v wait=%v", checked, result, err)
			}
			after, err := store.LoadPublishedGeneration(SessionID)
			if err != nil || after == nil {
				t.Fatalf("published generation: %v, %v", after, err)
			}
			if (after.Generation > before) != (tc.verdict == nil) {
				t.Fatalf("generation %d -> %d after verdict %v", before, after.Generation, tc.verdict)
			}
		})
	}
}

func TestFinalLiveSyncPublishValidationCancellation(t *testing.T) {
	for _, stage := range []string{"before request", "during check", "job interrupted"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			caller, stopCaller := context.WithCancel(ctx)
			defer stopCaller()
			job, stopJob := context.WithCancel(ctx)
			defer stopJob()
			v := &publishValidation{caller: caller, request: make(chan *async.OneshotSender[error])}
			if stage == "before request" {
				stopCaller()
			}
			result := make(chan error, 1)
			go func() { result <- v.await(job) }()
			checked := false
			v.serve(ctx.Done(), func() error {
				checked = true
				if stage == "job interrupted" {
					stopJob()
				} else {
					stopCaller()
				}
				return nil
			})
			select {
			case err := <-result:
				if !isSyncCancelled(err) || checked != (stage != "before request") || ctx.Err() != nil {
					t.Fatalf("checked=%v err=%v timeout=%v", checked, err, ctx.Err())
				}
			case <-ctx.Done():
				t.Fatal("validation blocked")
			}
		})
	}
}

func TestFinalLiveSyncFailedRepositoryDoesNotPublish(t *testing.T) {
	const child = "MJ_TEST_FINAL_SYNC_FAILED_CAPTURE"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, "TestFinalLiveSyncFailedRepositoryDoesNotPublish", map[string]string{
			child:         "1",
			"MJ_INSTANCE": "final-sync-failed-capture",
		})
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	session := store.CheckpointTestSession(SessionID)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	var slot core.ProjectMemorySyncSlot
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()
	initial := liveSyncProtocol104Peer(false)
	if _, err := RunLiveSync(ctx, &initial, guard, "initial", SyncInputs{Repositories: []core.SyncRepository{}}); err != nil {
		t.Fatal(err)
	}
	published, err := store.LoadPublishedGeneration(SessionID)
	if err != nil || published == nil {
		t.Fatalf("published generation: %v, %v", published, err)
	}
	before := published.Generation
	var repositories []core.SyncRepository
	for _, id := range []string{"primary", "broken"} {
		repositories = append(repositories, core.SyncRepository{ID: id, Checkout: id, Primary: id == "primary"})
	}
	projection := async.NewUnbounded[ProjectionRequest]()
	responder := make(chan struct{})
	go func() {
		defer close(responder)
		if request, ok := projection.Recv(ctx); ok {
			request.Reply.Send(nil)
		}
	}()
	failing := liveSyncProtocol104Peer(true)
	_, err = runFinalLiveSync(ctx, &failing, guard, "final", SyncInputs{Repositories: repositories}, false, projection)
	if err == nil {
		t.Fatal("a failed repository capture published")
	}
	if !strings.Contains(err.Error(), "broken") || !strings.Contains(err.Error(), "capture exploded") {
		t.Fatalf("%v", err)
	}
	after, err := store.LoadPublishedGeneration(SessionID)
	if err != nil || after == nil {
		t.Fatalf("published generation: %v, %v", after, err)
	}
	if after.Generation != before {
		t.Fatalf("generation %d, want %d", after.Generation, before)
	}
	projection.Close()
	<-responder
}

// liveSyncBorrowedPeer is a worker from before protocol 114: it answers
// every repository borrowed, as a managed-subagent worker did when the
// launch marker alone decided (#1873).
func liveSyncBorrowedPeer() sessiontypes.RelaySessionTarget {
	script := `import json,sys
for line in sys.stdin:
    req = json.loads(line)
    method = req['request']['method']
    if method == 'hello':
        payload = {'type':'hello','data':{'negotiated':104,'relay_version':'old-worker','session_id':sys.argv[1]}}
    elif method == 'prepare_sync':
        repos = req['request']['params']['repositories']
        assert [r['id'] for r in repos] == ['primary', 'secondary']
        assert all('borrowed' not in r for r in repos)
        git = [{'id':r['id'],'capture':{'type':'borrowed'}} for r in repos]
        payload = {'type':'sync_prepared','data':{'prepare_id':'fixture','files':[],'worker_fields_ordinal':1,'git':git}}
    elif method == 'release_sync':
        payload = {'type':'sync_released'}
    else:
        raise RuntimeError(method)
    print(json.dumps({'request_id':req['request_id'],'protocol_version':104,'result':'ok','payload':payload}),flush=True)
`
	return sessiontypes.RelaySessionTarget{
		SessionID: SessionID,
		Spec:      core.NewCommandSpec(core.TestPython(), []string{"-u", "-c", script, SessionID}),
	}
}

// Hard-won: #1873: an environment-owning sub-agent's final sync captured no repositories
func TestFinalLiveSyncBorrowedRepositoryDoesNotPublish(t *testing.T) {
	const child = "MJ_TEST_FINAL_SYNC_BORROWED_CAPTURE"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, "TestFinalLiveSyncBorrowedRepositoryDoesNotPublish", map[string]string{
			child:         "1",
			"MJ_INSTANCE": "final-sync-borrowed-capture",
		})
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shutdown test writer: %v", err)
		}
	}()
	session := store.CheckpointTestSession(SessionID)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	var slot core.ProjectMemorySyncSlot
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()
	var repositories []core.SyncRepository
	for _, id := range []string{"primary", "secondary"} {
		repositories = append(repositories, core.SyncRepository{ID: id, Checkout: id, Primary: id == "primary"})
	}
	projection := async.NewUnbounded[ProjectionRequest]()
	responder := make(chan struct{})
	go func() {
		defer close(responder)
		if request, ok := projection.Recv(ctx); ok {
			request.Reply.Send(nil)
		}
	}()
	peer := liveSyncBorrowedPeer()
	_, err = runFinalLiveSync(ctx, &peer, guard, "final", SyncInputs{Repositories: repositories}, false, projection)
	if err == nil {
		t.Fatal("a borrowed repository capture published")
	}
	if !strings.Contains(err.Error(), "primary") || !strings.Contains(err.Error(), "borrowed") {
		t.Fatalf("%v", err)
	}
	record, err := store.LoadPublishedGeneration(SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if record != nil {
		t.Fatalf("generation %d published", record.Generation)
	}
	projection.Close()
	<-responder
}

// blobPeer is how a worker serving ReadTurnBlobs behaves: honestly, or lying.
type blobPeer int

const (
	blobPeerHonest blobPeer = iota
	blobPeerTampers
	blobPeerOmits
)

// servedBlobRequest is the number of digests and the frame size of one
// ReadTurnBlobs request a peer saw.
type servedBlobRequest struct{ digests, frame int }

// serveTurnBlobs serves every ReadTurnBlobs request until the client hangs up
// and returns what it saw.
func serveTurnBlobs(t *testing.T, worker net.Conn, contents map[string]string, behaviour blobPeer) <-chan []servedBlobRequest {
	served := make(chan []servedBlobRequest, 1)
	go func() {
		defer worker.Close()
		var seen []servedBlobRequest
		defer func() { served <- seen }()
		reader := bufio.NewReader(worker)
		var active []byte
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var request core.RelayRequestEnvelope
			if err := request.UnmarshalJSON(line); err != nil {
				t.Errorf("request: %v", err)
				return
			}
			transfer, ok := request.Request.(core.RelayRequestProjectMemoryTransfer)
			if !ok {
				t.Error("unexpected request")
				return
			}
			var result core.ProjectMemoryTransferResult
			switch action := transfer.Action.(type) {
			case core.ProjectMemoryTransferActionReadTurnBlobs:
				seen = append(seen, servedBlobRequest{digests: len(action.Digests), frame: len(line)})
				blobs := map[string]string{}
				for _, digest := range action.Digests {
					blobs[digest] = contents[digest]
				}
				ordered := slices.Sorted(maps.Keys(blobs))
				switch behaviour {
				case blobPeerHonest:
				case blobPeerTampers:
					blobs[ordered[0]] += " tampered"
				case blobPeerOmits:
					delete(blobs, ordered[0])
				}
				encoded, err := core.EncodeGzipJSON(core.ProjectMemoryBlobBatch{Blobs: blobs})
				if err != nil {
					t.Errorf("encode: %v", err)
					return
				}
				active = encoded
				result = core.ProjectMemoryTransferResultSnapshotStarted{TransferID: 1, TotalBytes: uint64(len(encoded))}
			case core.ProjectMemoryTransferActionReadSnapshotPage:
				capacity, err := core.ProjectMemoryTransferResponseChunkBytes(request.ProtocolVersion, request.RequestID)
				if err != nil {
					t.Errorf("capacity: %v", err)
					return
				}
				start := int(action.Offset)
				end := min(start+capacity, len(active))
				result = core.ProjectMemoryTransferResultSnapshotPage{
					TransferID: 1,
					Offset:     action.Offset,
					NextOffset: uint64(end),
					Complete:   end == len(active),
					Chunk:      base64.StdEncoding.EncodeToString(active[start:end]),
				}
			default:
				t.Errorf("unexpected action %#v", action)
				return
			}
			if err := writeResponseFrame(worker, memoryTransferResponse(request, result)); err != nil {
				return
			}
		}
	}()
	return served
}

func TestTurnBlobRequestsSplitAtTheRelayFrameBudgetAndVerifyEveryReply(t *testing.T) {
	ctx := context.Background()

	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	perFrame, err := core.ProjectMemoryReadBlobsMaxDigests(client.protocolVersion, client.requestIDFor(math.MaxUint64), "handout")
	if err != nil {
		t.Fatal(err)
	}
	// One more request than fits a frame, so the digest list must split.
	wanted := perFrame + 3
	contents := map[string]string{}
	for index := range wanted {
		text := fmt.Sprintf("memory note %d", index)
		contents[core.FileContentDigest(text)] = text
	}
	digests := slices.Collect(maps.Keys(contents))
	served := serveTurnBlobs(t, workerEnd, contents, blobPeerHonest)
	blobs, err := client.ReadProjectMemoryTurnBlobs(ctx, "handout", digests)
	if err != nil {
		t.Fatal(err)
	}
	requireEqual(t, wanted, len(blobs), "blobs")
	for digest, text := range blobs {
		if contents[digest] != text {
			t.Fatalf("blob %s: %q", digest, text)
		}
	}
	client.Close()
	seen := <-served
	var counts []int
	for _, request := range seen {
		counts = append(counts, request.digests)
		if request.frame > core.MaxFrameBytes {
			t.Fatalf("a request frame of %d bytes exceeds the relay's %d", request.frame, core.MaxFrameBytes)
		}
	}
	requireEqual(t, []int{perFrame, 3}, counts, "digests per request")
	if seen[0].frame <= core.MaxFrameBytes-100 {
		t.Fatalf("the first request did not fill the frame: %d", seen[0].frame)
	}

	// Asking for nothing asks the worker nothing.
	controller, workerEnd = net.Pipe()
	client = duplexRelayClient(controller, SessionID)
	served = serveTurnBlobs(t, workerEnd, map[string]string{}, blobPeerHonest)
	empty, err := client.ReadProjectMemoryTurnBlobs(ctx, "handout", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Fatalf("blobs: %v", empty)
	}
	client.Close()
	if seen := <-served; len(seen) != 0 {
		t.Fatalf("requests: %v", seen)
	}

	// A worker that alters or drops a requested content is not believed.
	for _, tc := range []struct {
		behaviour blobPeer
		message   string
	}{
		{blobPeerTampers, "does not match its digest"},
		{blobPeerOmits, "omitted requested project-memory content"},
	} {
		controller, workerEnd := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		text := "memory note"
		digests := []string{core.FileContentDigest(text), core.FileContentDigest("second")}
		contents := map[string]string{digests[0]: text, digests[1]: "second"}
		served := serveTurnBlobs(t, workerEnd, contents, tc.behaviour)
		_, err := client.ReadProjectMemoryTurnBlobs(ctx, "handout", digests)
		if err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Fatalf("%v", err)
		}
		client.Close()
		<-served
	}
}

func TestAPreDeltaWorkerIsNeverSentADeltaRequest(t *testing.T) {
	controller, workerEnd := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	client.protocolVersion = core.RelayProjectMemoryDeltaProtocol - 1
	if client.SupportsProjectMemoryDelta() {
		t.Fatal("a pre-delta worker supports the delta protocol")
	}
	ctx := context.Background()
	empty := core.ProjectMemorySnapshot{}
	version := empty.Version()
	_, err := client.ProjectMemoryTurnManifest(ctx, nil, version)
	if err == nil || !strings.Contains(err.Error(), "protocol") {
		t.Fatalf("%v", err)
	}
	if _, err := client.ReadProjectMemoryTurnBlobs(ctx, "handout", []string{core.FileContentDigest("x")}); err == nil {
		t.Fatal("a delta read was sent to a pre-delta worker")
	}
	if _, err := client.DeliverProjectMemoryDelta(ctx, "handout", core.ProjectMemoryDeliverDelta{}, version); err == nil {
		t.Fatal("a delta delivery was sent to a pre-delta worker")
	}
	client.Close()
	line, err := bufio.NewReader(workerEnd).ReadBytes('\n')
	if !errors.Is(err, io.EOF) || len(line) != 0 {
		t.Fatalf("a request a worker cannot parse was written to it: %q, %v", line, err)
	}
}

func TestOrdinaryLiveSyncRendezvousBeforePublish(t *testing.T) {
	const child = "MJ_TEST_ORDINARY_SYNC_RENDEZVOUS"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, "TestOrdinaryLiveSyncRendezvousBeforePublish", map[string]string{
			child:         "1",
			"MJ_INSTANCE": "ordinary-sync-rendezvous",
		})
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	session := store.CheckpointTestSession(SessionID)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	var slot core.ProjectMemorySyncSlot
	guard, err := slot.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Release()

	// 1. When projection rendezvous fails, ordinary live sync refuses to publish
	// a generation whose capture ordinal exceeds the applied projection.
	projection := async.NewUnbounded[ProjectionRequest]()
	seenOrdinal := make(chan uint64, 2)
	responder := make(chan struct{})
	go func() {
		defer close(responder)
		if request, ok := projection.Recv(ctx); ok {
			seenOrdinal <- request.Ordinal
			request.Reply.Send(errors.New("projection lags worker fields"))
		}
		if request, ok := projection.Recv(ctx); ok {
			seenOrdinal <- request.Ordinal
			request.Reply.Send(nil)
		}
	}()
	peer := liveSyncProtocol104Peer(false)
	if _, err := runOrdinaryLiveSync(ctx, &peer, guard, "turn_settled", SyncInputs{Repositories: []core.SyncRepository{}}, projection, nil); err == nil || !strings.Contains(err.Error(), "projection lags worker fields") {
		t.Fatalf("expected rendezvous error, got %v", err)
	}
	if got := <-seenOrdinal; got != 1 {
		t.Fatalf("first rendezvous ordinal = %d, want 1", got)
	}
	if published, err := store.LoadPublishedGeneration(SessionID); err != nil || published != nil {
		t.Fatalf("expected no published generation after failed rendezvous, got %+v, %v", published, err)
	}

	// 2. Once projection rendezvous confirms catch-up, ordinary live sync publishes.
	publication, err := runOrdinaryLiveSync(ctx, &peer, guard, "turn_settled", SyncInputs{Repositories: []core.SyncRepository{}}, projection, nil)
	if err != nil {
		t.Fatalf("ordinary live sync failed after catch-up: %v", err)
	}
	if publication == nil || publication.Generation != 1 || publication.WorkerFieldsOrdinal != 1 {
		t.Fatalf("publication = %+v, want generation 1 at ordinal 1", publication)
	}
	if got := <-seenOrdinal; got != 1 {
		t.Fatalf("second rendezvous ordinal = %d, want 1", got)
	}
	projection.Close()
	<-responder
}

// A sync pass that resolved the previous GitHub token must not deliver it
// after a branch push resolved and delivered the new one (#2783): both take
// the session's delivery turn, so the push resolves after the pass delivers.
func TestCredentialSyncCannotOverwriteAPushWithAnOlderGithubToken(t *testing.T) {
	script := core.TestPythonGate(t) + `
import base64, hashlib, json, pathlib, sys
session, directory, skills = sys.argv[1:]
root = pathlib.Path(directory)
copy = root / "github-token"
for line in sys.stdin:
    request = json.loads(line)
    method = request["request"]["method"]
    (root / "ready").touch()
    wait_for_file(root / "release")
    if method == "hello":
        payload = {"type":"hello", "data":{"negotiated":1,"relay_version":"github-test","session_id":session}}
    elif method == "skills_state":
        payload = {"type":"skills_state","data":{"present":False,"fingerprint":skills}}
    elif method in ("github_token_state", "install_github_token"):
        if method == "install_github_token":
            copy.write_bytes(base64.b64decode(request["request"]["params"]["data"]))
        payload = {"type":"github_token_state","data":{"present":copy.exists(),
            "fingerprint":hashlib.sha256(copy.read_bytes()).hexdigest() if copy.exists() else ""}}
    else:
        raise AssertionError(method)
    print(json.dumps({"request_id":request["request_id"], "protocol_version":1,
                      "result":"ok","payload":payload}), flush=True)
`
	ctx := t.Context()
	dir := t.TempDir()
	var skills core.SkillsArchive
	source := filepath.Join(dir, "source")
	installed := filepath.Join(dir, "github-token")
	mustWrite(t, source, "old")
	github := core.DefaultGithubConfig()
	github.SessionTokenPath = &source
	targets := []core.CredentialSyncTarget{{
		SessionID: SessionID, ProfileID: "codex", Harness: core.HarnessKindCodex,
		ProfileHome: dir, SkillSources: core.SkillSourcesForHome(dir), SkillsScope: core.SkillsScopeIsolated,
		SkipsLoginFileSync: true, SyncGithubToken: true, Github: github,
		Spec: core.NewCommandSpec(core.TestPython(), []string{"-u", "-c", script, SessionID, dir, skills.Fingerprint()}).WithPurpose("GitHub delivery order test"),
	}}
	registry := &DeliveryRegistry{}
	profile := NewProfileLogin(nil, registry)
	pass := make(chan []core.CredentialSyncOutcome, 1)
	go func() {
		pass <- reconcileProfileObserved(ctx, directAccess(), passTargets{targets: targets, publication: newSyncPublication(core.TargetPublicationUnpublished(slices.Clone(targets)), nil)}, nil, unknownSlopcopLogin, syncLog{}, profile, nil)
	}()
	// The pass has resolved old by the time it contacts the worker.
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		select {
		case result := <-pass:
			t.Fatalf("pass ended before reaching relay: %+v", result)
		case <-poll.C:
		}
	}
	replacement := filepath.Join(dir, "replacement")
	mustWrite(t, replacement, "new")
	var mu sync.Mutex
	var sourceRead bool
	readSource := func() (core.GithubConfig, error) {
		mu.Lock()
		defer mu.Unlock()
		sourceRead = true
		return github, nil
	}
	var previous string
	deliver := func(_ context.Context, token *string) error {
		data, err := os.ReadFile(installed)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		previous = string(data)
		return os.WriteFile(installed, []byte(*token), 0600)
	}
	pushed := make(chan struct{})
	var pushErr error
	go func() {
		defer close(pushed)
		pushErr = registry.DeliverGithubToken(ctx, SessionID, readSource, deliver)
	}()
	// Release the pass only once the push has queued or bypassed its turn.
waiting:
	for {
		registry.deliveries.mu.Lock()
		lock := registry.deliveries.locks[SessionID]
		queued := lock != nil && lock.refs == 2
		registry.deliveries.mu.Unlock()
		if queued {
			break
		}
		select {
		case <-pushed:
			break waiting
		case <-poll.C:
		}
	}
	// Change only the settings while the push waits. The original file still contains old.
	mu.Lock()
	if sourceRead {
		t.Error("push read the settings before the sync pass released its turn")
	}
	github.SessionTokenPath = &replacement
	mu.Unlock()
	mustWrite(t, filepath.Join(dir, "release"), "")
	outcomes := <-pass
	<-pushed
	if pushErr != nil {
		t.Error(pushErr)
	}
	if len(outcomes) != 1 {
		t.Fatalf("pass outcomes: %+v", outcomes)
	}
	if outcomes[0].Failure != nil {
		t.Error(*outcomes[0].Failure)
	}
	if failure, ok := outcomes[0].FailureText(); ok {
		t.Error(failure)
	}
	if previous != "old" {
		t.Errorf("push found %q, want sync to have delivered old", previous)
	}
	if got, err := os.ReadFile(installed); err != nil || string(got) != "new" {
		t.Errorf("final session token = %q (%v), want new", got, err)
	}
}

func TestPeriodicGithubLookupWarnsOncePerHostFailure(t *testing.T) {
	log := globalLogInIsolatedChild(t, t.Name())
	if log == nil {
		return
	}
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	dir := t.TempDir()
	core.InstallFakeCommand(dir, "gh", `
case "$MJ_TEST_GH" in
	fail) exit 1 ;;
	invalid) echo "two words" ;;
	ok) echo refreshed ;;
esac`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	home := t.TempDir()
	files := map[string]string{}
	var targets []core.CredentialSyncTarget
	for _, id := range []string{"first", "second"} {
		root := t.TempDir()
		target := AwsSyncSessionNamed(home, root, "", "", id, nil)
		target.AwsCredentials = nil
		target.Github.SessionTokenPath = nil
		targets = append(targets, target)
		files[id] = filepath.Join(root, "github")
		if err := os.WriteFile(files[id], []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	checkWarnings := func(state string, wantWarnings int) {
		t.Helper()
		warnings := slices.DeleteFunc(slices.Clone(log.At(slog.LevelWarn)), func(line string) bool {
			return strings.Contains(line, "slopcop login")
		})
		if len(warnings) != wantWarnings {
			t.Errorf("%s: want %d cumulative warnings, got %q", state, wantWarnings, warnings)
		}
	}
	optional := func(state string, wantWarnings int) {
		t.Helper()
		t.Setenv("MJ_TEST_GH", state)
		credential, ok := ControllerGithubCredential(t.Context())
		if ok != (state == "ok") || (ok && credential.Token != "refreshed") {
			t.Fatalf("%s: optional lookup = %v, %t", state, credential, ok)
		}
		checkWarnings(state, wantWarnings)
	}

	registry := &DeliveryRegistry{}
	pass := func(state, wantToken string, wantWarnings int) {
		t.Helper()
		t.Setenv("MJ_TEST_GH", state)
		batch := passTargets{targets: targets, publication: newSyncPublication(core.TargetPublicationUnpublished(slices.Clone(targets)), nil)}
		outcomes := reconcileProfileObserved(t.Context(), directAccess(), batch, nil, unknownSlopcopLogin, syncLog{}, NewProfileLogin(nil, registry), nil)
		if len(outcomes) != len(targets) {
			t.Fatalf("%s outcomes = %#v", state, outcomes)
		}
		for _, outcome := range outcomes {
			failures := outcome.StepFailures
			if state == "ok" {
				if len(failures) != 0 || outcome.Failure != nil {
					t.Fatalf("recovery failed: %#v", outcome)
				}
			} else if len(failures) != 1 || failures[0].Step != core.SyncStepGithubToken {
				t.Fatalf("want GitHub step failure: %#v", outcome)
			}
			if token, err := os.ReadFile(files[outcome.SessionID]); err != nil || string(token) != wantToken {
				t.Fatalf("%s token = %q, %v", outcome.SessionID, token, err)
			}
		}
		checkWarnings(state, wantWarnings)
	}
	optional("fail", 1)
	optional("fail", 1)
	pass("fail", "original", 1)
	optional("ok", 1)
	pass("fail", "original", 2)
	optional("fail", 2)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := lookupGithubCredential(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled lookup: %v", err)
	}
	checkWarnings("cancelled", 2)
	pass("fail", "original", 2)

	pass("invalid", "original", 3)
	pass("fail", "original", 3)
	pass("ok", "refreshed", 3)
	optional("invalid", 4)
	pass("invalid", "refreshed", 4)
}

func TestGithubFailurePublication(t *testing.T) {
	log := globalLogInIsolatedChild(t, t.Name())
	if log == nil {
		return
	}
	c := coordinatorLoop{rejected: &DeliveryRegistry{}, renewals: &RenewalTasks{}, scoped: map[string]map[string]struct{}{}}
	publish := func(targets ...core.CredentialSyncTarget) syncPublication {
		c.seenTargets = targets
		c.onTargetsChanged(t.Context())
		return c.publication
	}
	path := "shared"
	pat := core.CredentialSyncTarget{SessionID: "first", SyncGithubToken: true, Github: core.GithubConfig{SessionTokenPath: &path}}
	other := pat
	other.SessionID = "second"
	appTarget := func(id, installation uint64) core.CredentialSyncTarget {
		config := &core.GithubAppConfig{AppID: id, PrivateKeyPath: "app.pem", Installations: map[string]uint64{"owner": installation}}
		return core.CredentialSyncTarget{SessionID: "install", SyncGithubToken: true, Github: core.GithubConfig{App: config}}
	}
	app := appTarget(1, 10)
	err := errors.New("unavailable")
	old := publish(pat, app)
	old.logGithubLookup(t.Context(), &pat, err)
	disabled := app
	disabled.SyncGithubToken = false
	host := core.CredentialSyncTarget{SessionID: "host", SyncGithubToken: true}
	current := publish(other, disabled, host)
	if current.githubFailures["file:shared"] != old.githubFailures["file:shared"] {
		t.Fatal("changing sessions reset the shared PAT warning")
	}
	current.logGithubLookup(t.Context(), &other, err)
	old.logGithubLookup(t.Context(), &app, err)
	if len(current.githubFailures) != 1 {
		t.Errorf("late App lookup left %d sources, want only shared PAT", len(current.githubFailures))
	}
	current = publish(other, app)
	current.logGithubLookup(t.Context(), &app, err)
	if warnings := log.At(slog.LevelWarn); len(warnings) != 3 {
		t.Errorf("want one shared PAT warning and two App warnings across removal, got %q", warnings)
	}

	checkLookup := func(reason string, p syncPublication, target core.CredentialSyncTarget, failure error, want int) {
		t.Helper()
		before := len(log.At(slog.LevelWarn))
		p.logGithubLookup(t.Context(), &target, failure)
		if got := len(log.At(slog.LevelWarn)) - before; got != want {
			t.Errorf("%s emitted %d warnings, want %d", reason, got, want)
		}
	}
	next := appTarget(2, 10)
	replacement := publish(next)
	checkLookup("replacement App", replacement, next, err, 1)
	denied := errors.New("permission denied")
	checkLookup("late original App", current, app, denied, 1)
	checkLookup("replacement after late failure", replacement, next, denied, 1)
	equivalent := appTarget(2, 10)
	checkLookup("equivalent App", publish(equivalent), equivalent, denied, 0)
	changed := appTarget(2, 11)
	checkLookup("changed installation", publish(changed), changed, denied, 1)
	if n := len(publish().githubFailures); n != 0 {
		t.Errorf("empty publication retained %d sources", n)
	}
}

func TestPeriodicGithubLegacyLogout(t *testing.T) {
	log := globalLogInIsolatedChild(t, t.Name())
	if log == nil {
		return
	}
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	dir := t.TempDir()
	core.InstallFakeCommand(dir, "gh", `
if [ "$*" = "auth token --hostname github.com" ]; then
    echo 'no oauth token' >&2
    exit 1
fi
[ "$*" = "config get user --host github.com" ] || exit 2
if [ "$MJ_TEST_USER" = yes ]; then echo account; exit 0; fi
echo 'could not find key "user"' >&2
exit 1`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_USER", "yes")
	checkGithubWithdrawal(t, log, nil, func() { t.Setenv("MJ_TEST_USER", "no") })
}

func checkGithubWithdrawal(t *testing.T, log *core.CapturedLog, path *string, logout func()) {
	t.Helper()
	root := t.TempDir()
	target := AwsSyncSessionNamed(t.TempDir(), root, "", "", SessionID, nil)
	target.AwsCredentials = nil
	target.Github.SessionTokenPath = path
	file := filepath.Join(root, "github")
	if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	targets := []core.CredentialSyncTarget{target}
	batch := passTargets{targets: targets, publication: newSyncPublication(core.TargetPublicationUnpublished(targets), nil)}
	for _, absent := range []bool{false, true} {
		if absent {
			logout()
		}
		before := len(log.At(slog.LevelWarn))
		outcomes := reconcileProfileObserved(t.Context(), directAccess(), batch, nil, unknownSlopcopLogin, syncLog{}, NewProfileLogin(nil, &DeliveryRegistry{}), nil)
		warnings := slices.DeleteFunc(slices.Clone(log.At(slog.LevelWarn)[before:]), func(line string) bool { return strings.Contains(line, "slopcop login") })
		data, err := os.ReadFile(file)
		if absent {
			if !os.IsNotExist(err) || len(warnings) != 0 {
				t.Errorf("logout should withdraw silently: read=%v warnings=%q outcomes=%#v", err, warnings, outcomes)
			}
		} else if err != nil || string(data) != "original" || len(warnings) != 1 {
			t.Errorf("lookup failure should retain and warn: token=%q read=%v warnings=%q outcomes=%#v", data, err, warnings, outcomes)
		}
	}
}
