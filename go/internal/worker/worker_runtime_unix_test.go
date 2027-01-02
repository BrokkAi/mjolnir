// Port of the tests of mj-worker/src/worker_runtime/unix.rs: its
// history_tests and preparation_tests modules.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"
	"go.yaml.in/yaml/v4"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runtimeUnixStreamPair is tokio's UnixStream::pair.
func runtimeUnixStreamPair(t *testing.T) (*testStreamConn, *testStreamConn) {
	t.Helper()
	return testUnixStreamPair(t)
}

// runtimeUnixSend writes one request frame.
func runtimeUnixSend(t *testing.T, conn net.Conn, requestID string, request core.RelayRequest) {
	t.Helper()
	encoded, err := json.Marshal(core.RelayRequestEnvelope{
		RequestID:       requestID,
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         request,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(append(encoded, '\n')); err != nil {
		t.Fatal(err)
	}
}

// runtimeUnixReceive reads one response frame.
func runtimeUnixReceive(t *testing.T, reader *bufio.Reader, conn net.Conn) core.RelayResponseEnvelope {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(ioTimeout)); err != nil {
		t.Fatal(err)
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read a response: %v", err)
	}
	var response core.RelayResponseEnvelope
	if err := json.Unmarshal([]byte(line), &response); err != nil {
		t.Fatalf("decode %s: %v", line, err)
	}
	return response
}

// runtimeUnixPayload is the payload of an Ok response.
func runtimeUnixPayload(t *testing.T, response core.RelayResponseEnvelope) core.RelayResponsePayload {
	t.Helper()
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("%#v", response.Body)
	}
	return ok.Payload
}

func TestHistoryRoundTripsLargeRepliesWithoutDelegationOrDurableEvents(t *testing.T) {
	temp := t.TempDir()
	durable, err := openRelay(t, temp, "history-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	historySocket := filepath.Join(temp, "control.sock")
	memory := newProjectMemoryEndpoint(&core.ProjectMemoryLaunchConfig{
		ProjectKey:    "key",
		Root:          filepath.Join(temp, "memory"),
		BaselineRoot:  filepath.Join(temp, "baseline"),
		MCPDelivery:   core.ProjectMemoryMcpDeliveryAcp,
		HistorySocket: &historySocket,
	})
	wake := newDispatchWakeChannel()
	fatal := make(chan error, 1)
	var tasks []*core.JoinHandle[error]
	var clients []*testStreamConn
	var readers []*bufio.Reader
	for range 2 {
		server, client := runtimeUnixStreamPair(t)
		runtime := defaultConnectionRuntime()
		runtime.projectMemory = memory
		tasks = append(tasks, core.Spawn(func() error {
			return serveClientWithMemory(context.Background(), server, relay, wake,
				credentialEndpointResult{err: errors.New("no credentials")}, runtime, fatal)
		}))
		clients = append(clients, client)
		readers = append(readers, bufio.NewReader(client))
	}
	runtimeUnixSend(t, clients[0], "request", core.RelayRequestHistoryQuery{
		Query: core.HistoryQuerySearchSessions{Query: "needle", Limit: 20},
	})
	var requests []core.HistoryRequest
	for {
		runtimeUnixSend(t, clients[1], "request", core.RelayRequestHistoryRequests{})
		payload, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, readers[1], clients[1])).(core.RelayResponsePayloadHistoryRequests)
		if !ok {
			t.Fatal("history requests")
		}
		if len(payload.Requests) > 0 {
			requests = payload.Requests
			break
		}
		time.Sleep(time.Millisecond)
	}
	value, err := json.Marshal(map[string]string{"text": strings.Repeat("é🙂", 30_000)})
	if err != nil {
		t.Fatal(err)
	}
	runtimeUnixSend(t, clients[1], "request", core.RelayRequestCompleteHistoryRequest{
		Result: core.HistoryResult{RequestID: requests[0].RequestID, Value: value},
	})
	if _, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, readers[1], clients[1])).(core.RelayResponsePayloadHistoryRequestCompleted); !ok {
		t.Fatal("the completion was not acknowledged")
	}
	result, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, readers[0], clients[0])).(core.RelayResponsePayloadHistoryResult)
	if !ok {
		t.Fatal("history result")
	}
	var got, want any
	if err := json.Unmarshal(result.Result.Value, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(value, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("the history reply changed on its way back")
	}
	// Disconnect while another request is waiting for the controller.
	runtimeUnixSend(t, clients[0], "request", core.RelayRequestHistoryQuery{
		Query: core.HistoryQuerySearchSessions{Query: "a", Limit: 20},
	})
	for len(memory.history.Requests()) == 0 {
		time.Sleep(time.Millisecond)
	}
	for _, client := range clients {
		_ = client.Close()
	}
	for _, task := range tasks {
		err := testSupportWaitFor("a closed history connection", func() error {
			result, joinErr := task.Join(context.Background())
			return errors.Join(result, joinErr)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if pending := memory.history.Requests(); len(pending) != 0 {
		t.Fatalf("abandoned history requests remain: %#v", pending)
	}
	var sessionID string
	relay.Write(func(guard *DurableRelay) {
		sessionID = guard.OperationalState().SessionID
	})
	if sessionID != "history-test" {
		t.Fatal(sessionID)
	}
}

func TestWorkingDirectoryExitDistinguishesMissingFromUnreadable(t *testing.T) {
	const cwd = "private-checkout"
	notDirectory := syscall.ENOTDIR
	if runtime.GOOS == "windows" {
		notDirectory = syscall.Errno(267) // ERROR_DIRECTORY
	}
	for _, cause := range []error{os.ErrNotExist, notDirectory, os.ErrPermission, syscall.ENOSPC} {
		root := t.TempDir()
		err := checkWorkingDirectory(t.Context(), root, cwd, time.Minute, func(string) (os.FileInfo, error) {
			return nil, &os.PathError{Op: "stat", Path: cwd, Err: cause}
		})
		if cause == os.ErrNotExist || cause == notDirectory {
			exit := checkExitRecordNoSpace(t, root, err, true, new(false))
			if !exit.Failure.WorkingDirectoryUnavailable() || !strings.Contains(exit.Failure.Message, cwd) {
				t.Fatalf("missing directory diagnostic = %+v", exit.Failure)
			}
		} else {
			exit := checkExitRecordNoSpace(t, root, err, false, core.NativeNoSpace(cause))
			if strings.Contains(exit.Reason, cwd) || !strings.Contains(exit.Reason, cause.Error()) {
				t.Fatalf("retry reason = %q, want the OS cause %q without the working directory %q", exit.Reason, cause.Error(), cwd)
			}
		}
	}
}

// A worker start whose working directory does not answer ends with an error
// that says so and leaves the stuck read behind. It is not the permanent
// failure of a directory that is gone, which would stop later starts (#2314).
func TestAStalledWorkingDirectoryEndsTheWorkerStart(t *testing.T) {
	for _, ends := range []string{"timeout", "cancellation"} {
		t.Run(ends, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			timeout := 50 * time.Millisecond
			if ends == "cancellation" {
				timeout = localPreparationStepTimeout
			}
			entered, unstall := make(chan struct{}), make(chan struct{})
			defer close(unstall)
			ended := make(chan error, 1)
			go func() {
				ended <- checkWorkingDirectory(ctx, root, "/stalled", timeout, func(string) (os.FileInfo, error) {
					close(entered)
					<-unstall
					return nil, os.ErrNotExist
				})
			}()
			<-entered
			if ends == "cancellation" {
				cancel()
			}
			var err error
			select {
			case err = <-ended:
			case <-time.After(ioTimeout):
				t.Fatal("the worker start waits for the stalled directory")
			}
			var permanent core.WorkerHarnessStartupFailure
			if err == nil || errors.As(err, &permanent) || strings.Contains(err.Error(), "/stalled") {
				t.Fatalf("error = %#v, want an ordinary error without the directory", err)
			}
			record, readErr := os.ReadFile(filepath.Join(root, startupEvidenceFile()))
			if readErr != nil {
				t.Fatal(readErr)
			}
			// A worker that was told to stop did not fail to start.
			if recorded := strings.Contains(string(record), "did not respond within"); recorded != (ends == "timeout") {
				t.Fatalf("startup record = %s", record)
			}
			logs := newRuntimeRelayCapturedLog()
			t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
			RecordWorkerError(root, err)
			want := slog.LevelError
			if ends == "cancellation" {
				want = slog.LevelDebug
			}
			output, _ := logs.current()
			if !strings.Contains(output, "level="+want.String()+` msg="Mjolnir worker exited with an error"`) {
				t.Errorf("want worker exit at %s, got %s", want, output)
			}
			exit, readErr := os.ReadFile(filepath.Join(root, exitEvidenceFile()))
			if readErr != nil || !strings.Contains(string(exit), WorkerExitReason(err)) {
				t.Fatalf("exit record = %s, read error = %v", exit, readErr)
			}
		})
	}
}

// The exit record is written for every cause, and the log level follows what a
// person has to do: nothing for a cancellation or a refusal, something for a
// real error even when a cancellation is joined to it.
func TestWorkerExitLogLevelFollowsTheCause(t *testing.T) {
	const refusalText = "cannot prove these processes belong to this session; stop them, then retry"
	diskError := errors.New("write the journal: disk quota exceeded")
	for _, tc := range []struct {
		name    string
		err     error
		level   slog.Level
		refusal string
	}{
		{"an error", diskError, slog.LevelError, ""},
		{"a cancelled operation", fmt.Errorf("close the session: %w", core.OperationCancelled("the close was cancelled")), slog.LevelDebug, ""},
		{"a cancellation joined to an error", errors.Join(context.Canceled, diskError), slog.LevelError, ""},
		{"a refusal", fmt.Errorf("stop the worker: %w", core.RefusalPrecondition(refusalText)), slog.LevelInfo, refusalText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			logs := newRuntimeRelayCapturedLog()
			t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
			record := checkExitRecordNoSpace(t, root, tc.err, false, nil)
			output, _ := logs.current()
			if !strings.Contains(output, "level="+tc.level.String()+` msg="Mjolnir worker exited with an error"`) {
				t.Errorf("want worker exit at %s, got %s", tc.level, output)
			}
			if record.Reason != WorkerExitReason(tc.err) {
				t.Errorf("exit record reason = %q, want %q", record.Reason, WorkerExitReason(tc.err))
			}
			if tc.refusal == "" && record.Refusal != nil || tc.refusal != "" && (record.Refusal == nil || *record.Refusal != tc.refusal) {
				t.Errorf("exit record refusal = %v, want %q", record.Refusal, tc.refusal)
			}
		})
	}
}

func preparationTestRelay(t *testing.T, root string) *RelayCell {
	t.Helper()
	durable, err := openRelay(t, root, "preparation-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	return NewRelayCell(durable)
}

// preparationControlServer is a published control socket and one client
// connection to it.
type preparationControlServer struct {
	accept *core.JoinHandle[error]
	abort  context.CancelFunc
	reader *bufio.Reader
	conn   net.Conn
}

func preparationStartControlServer(t *testing.T, root string, relay *RelayCell, dispatchWake *dispatchWakeChannel, preparation *async.WatchCell[preparationSnapshot], preparationCancel context.CancelFunc) preparationControlServer {
	t.Helper()
	runtime := defaultConnectionRuntime()
	runtime.preparation = preparation
	runtime.preparationCancel = preparationCancel
	return startControlServer(t, root, relay, dispatchWake, runtime,
		newSharedCredentials(credentialEndpointResult{err: errors.New("fixture has no credentials")}))
}

// startControlServer publishes root's control socket, serves it with runtime
// and credentials, and connects one client.
func startControlServer(t *testing.T, root string, relay *RelayCell, dispatchWake *dispatchWakeChannel, runtime connectionRuntime, credentials *sharedCredentials) preparationControlServer {
	t.Helper()
	socket := filepath.Join(root, "control.sock")
	listener, guard, err := publishControlSocket(root, socket)
	if err != nil {
		t.Fatal(err)
	}
	fatal := make(chan error, 1)
	ctx, abort := context.WithCancel(context.Background())
	accept := core.Spawn(func() error {
		return acceptWorkerClients(ctx, listener, guard, relay, dispatchWake, credentials, runtime, fatal)
	})
	conn, err := core.ConnectLocalStream(socket)
	if err != nil {
		t.Fatal(err)
	}
	// Rust's accept.abort() means the server is never polled again; here that
	// is the abort and its join, which returns once every served connection
	// has stopped writing the relay. Cleanups run last first, so the root's
	// TempDir is removed after this.
	t.Cleanup(func() {
		abort()
		_ = conn.Close()
		if _, err := accept.Join(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return preparationControlServer{accept: accept, abort: abort, reader: bufio.NewReader(conn), conn: conn}
}

func (s preparationControlServer) request(t *testing.T, requestID string, request core.RelayRequest) core.RelayResponseEnvelope {
	t.Helper()
	runtimeUnixSend(t, s.conn, requestID, request)
	return runtimeUnixReceive(t, s.reader, s.conn)
}

func preparationHello() core.RelayRequest {
	return core.RelayRequestHello{ControllerVersion: "test", Supported: core.RelayVersionRangeCurrent}
}

func preparationPrompt(text string) []acpschema.ContentBlock {
	return []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}}
}

// An upgrade or recovery replaces the launch configuration without
// restaging the profile, so the worker's own harness start must write the DSH
// home patch for a session that has none, and must rewrite it when the
// effective policy changes. DSH replaces a plugin's whole config with that of
// the home patch, so the patch also carries the settings of the person's own.
func TestDshStartWritesTheHomePatchForAnUnstagedSessionAndFollowsThePolicy(t *testing.T) {
	skipOnWindows(t, windowsLacksNativeDsh)
	root := t.TempDir()
	home := filepath.Join(root, "profile")
	if err := os.Mkdir(home, 0o777); err != nil {
		t.Fatal(err)
	}
	patch := filepath.Join(home, "dsh-home", "cordis.patch.yml")
	personal := []byte("- id: agent-instructions\n  config: {maxBytes: 1, projectRootMarkers: [.hg]}\n")
	if err := core.AtomicWrite(filepath.Join(home, "dsh-home/profiles/sdk/cordis.patch.yml"), personal); err != nil {
		t.Fatal(err)
	}
	config := launchConfig(home)
	config.Harness = core.HarnessKindDsh
	config.Environment = map[string]string{core.HarnessKindDsh.HomeEnv(): home}
	apply := func(role *core.SubagentMcpRole) {
		t.Helper()
		if _, _, _, err := applyProfileConfiguration(context.Background(), root, &config,
			profileCapabilities{subagentRole: role},
			map[string]string{}, gitHarnessSandbox{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(patch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the patch exists before the first start: %v", err)
	}
	for _, policy := range []core.SubagentPolicy{
		{Mode: core.SubagentPolicyNone},
		{Mode: core.SubagentPolicyNative},
		{Mode: core.SubagentPolicyMjolnir, Orchestrators: false, Straightforward: nil, Subtle: nil},
	} {
		config.Subagents = policy
		base, err := core.DshSessionHomePatch(personal, policy.SuppressesNative())
		if err != nil {
			t.Fatal(err)
		}
		disabled := base + "- id: tool-ask-user\n  disabled: true\n"
		message, parent, child := core.SubagentMcpRoleMessageOnly, core.SubagentMcpRoleParent, core.SubagentMcpRoleChild
		for _, tc := range []struct {
			role *core.SubagentMcpRole
			want string
		}{
			{nil, base},
			{&message, disabled},
			{&parent, disabled},
			{&child, base},
		} {
			apply(tc.role)
			written, err := os.ReadFile(patch)
			if err != nil {
				t.Fatal(err)
			}
			if string(written) != tc.want || !strings.Contains(base, "    projectRootMarkers: [\".hg\"]\n") {
				t.Fatalf("%+v: patch %q, want %q", policy, written, tc.want)
			}
		}
	}
	config.Harness = core.HarnessKindMcode
	config.Environment = map[string]string{core.HarnessKindMcode.HomeEnv(): home}
	mcodeConfig := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(mcodeConfig, []byte("defaultModel: minimax_api/MiniMax-M4\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if got := core.SubagentPolicyDefaultFor(core.HarnessKindMcode); got.Mode != core.SubagentPolicyNative {
		t.Fatalf("mcode's default policy is %+v", got)
	}
	for _, policy := range []core.SubagentPolicy{
		{Mode: core.SubagentPolicyNone},
		{Mode: core.SubagentPolicyNative},
		{Mode: core.SubagentPolicyMjolnir, Orchestrators: false, Straightforward: nil, Subtle: nil},
	} {
		config.Subagents = policy
		apply(nil)
		written, err := os.ReadFile(mcodeConfig)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]any
		if err := yaml.Unmarshal(written, &document); err != nil {
			t.Fatal(err)
		}
		if document["defaultModel"] != "minimax_api/MiniMax-M4" {
			t.Fatalf("%+v: defaultModel %v", policy, document["defaultModel"])
		}
		features := document["agents"].(map[string]any)["default"].(map[string]any)["features"].(map[string]any)
		for _, feature := range []string{"delegation", "mavis"} {
			if features[feature] != !policy.SuppressesNative() {
				t.Fatalf("%s under %+v: %v", feature, policy, features[feature])
			}
		}
	}
}

func TestAdoptionWaitCapturesBetweenTurnsAndDisconnectReleasesQueuedWork(t *testing.T) {
	for _, mode := range []string{"served", "disconnect", "another-waiter"} {
		t.Run(mode, func(t *testing.T) {
			temp := t.TempDir()
			relay := preparationTestRelay(t, temp)
			wake := newDispatchWakeChannel()
			preparation := async.NewWatchCell(preparationSnapshot{})
			server := preparationStartControlServer(t, temp, relay, wake, preparation, func() {})
			server.request(t, "hello", preparationHello())
			for _, submitted := range []struct {
				id      string
				command core.RelayCommand
			}{
				{"running-prompt", core.RelayCommandPrompt{Prompt: preparationPrompt("first")}},
				{"next-prompt", core.RelayCommandPrompt{Prompt: preparationPrompt("second")}},
				{"queued-shell", core.RelayCommandRunUserShell{Command: "printf next"}},
			} {
				response := server.request(t, submitted.id, core.RelayRequestSubmit{CommandID: submitted.id, Command: submitted.command})
				if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("%#v", response)
				}
			}
			relay.Write(func(guard *DurableRelay) {
				if _, err := guard.ClaimPendingCommands(true); err != nil {
					t.Fatal(err)
				}
			})
			response := server.request(t, "cut", core.RelayRequestBeginLiveBaseline{})
			if _, ok := runtimeUnixPayload(t, response).(core.RelayResponsePayloadLiveBaselineWaiting); !ok {
				t.Fatalf("%#v", response)
			}
			claimShells := func() []core.ClaimedRelayCommand {
				return RelayWriteValue(relay, func(guard *DurableRelay) []core.ClaimedRelayCommand {

					claimed, err := guard.ClaimPendingUserShellCommandsUpTo(1)
					if err != nil {
						t.Fatal(err)
					}
					return claimed
				})
			}
			if claimed := claimShells(); len(claimed) != 0 {
				t.Fatalf("queued work ran during the adoption wait: %#v", claimed)
			}
			reader, conn := server.reader, server.conn
			if mode == "another-waiter" {
				peer, err := core.ConnectLocalStream(filepath.Join(temp, "control.sock"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = peer.Close() })
				other := preparationControlServer{reader: bufio.NewReader(peer), conn: peer}
				other.request(t, "hello-other", core.RelayRequestHello{ControllerVersion: "other", Supported: core.RelayVersionRangeCurrent})
				waiting := other.request(t, "cut-other", core.RelayRequestBeginLiveBaseline{})
				if _, ok := runtimeUnixPayload(t, waiting).(core.RelayResponsePayloadLiveBaselineWaiting); !ok {
					t.Fatalf("%#v", waiting)
				}
				_ = conn.Close()
				reader, conn = other.reader, other.conn
				if claimed := claimShells(); len(claimed) != 0 {
					t.Fatalf("queued work ran while another waiter held the queue: %#v", claimed)
				}
			}
			if mode == "disconnect" {
				_ = conn.Close()
				// The current turn still runs: EOF alone must remove the hold.
				testSupportWaitFor("the released adoption hold", func() struct{} {
					for len(claimShells()) == 0 {
						time.Sleep(time.Millisecond)
					}
					return struct{}{}
				})
			} else {
				relay.Write(func(guard *DurableRelay) {
					if _, err := guard.RecordCommandCompleted("running-prompt", core.RelayCommandOutcomePrompt{StopReason: "end_turn"}); err != nil {
						t.Fatal(err)
					}
				})
				started := runtimeUnixReceive(t, reader, conn)
				if _, ok := runtimeUnixPayload(t, started).(core.RelayResponsePayloadLiveBaselineStarted); !ok {
					t.Fatalf("%#v", started)
				}
				var bytes []byte
				offset := uint64(0)
				for {
					runtimeUnixSend(t, conn, "page", core.RelayRequestReadLiveBaselinePage{Offset: offset})
					response := runtimeUnixReceive(t, reader, conn)
					page, ok := runtimeUnixPayload(t, response).(core.RelayResponsePayloadLiveBaselinePage)
					if !ok {
						t.Fatalf("%#v", response)
					}
					chunk, err := base64.StdEncoding.DecodeString(page.Page.Chunk)
					if err != nil {
						t.Fatal(err)
					}
					bytes = append(bytes, chunk...)
					offset = page.Page.NextOffset
					if page.Page.Complete {
						break
					}
				}
				var cut core.LiveSessionBaseline
				if err := json.Unmarshal(bytes, &cut); err != nil {
					t.Fatal(err)
				}
				if cut.State.ActivePrompt != nil {
					t.Error("the cut was taken inside a turn")
				}
				if len(cut.Queue) == 0 || cut.Queue[0].CommandID != "next-prompt" {
					t.Errorf("queue %#v", cut.Queue)
				}
				if len(cut.State.ActiveUserShells) == 0 || cut.State.ActiveUserShells[0].CommandID != "queued-shell" ||
					cut.State.ActiveUserShells[0].StartedAtMs != nil {
					t.Errorf("shells %#v", cut.State.ActiveUserShells)
				}
				var state core.RelayOperationalState
				var latest uint64
				relay.Write(func(guard *DurableRelay) {
					if _, err := guard.ClaimPendingCommands(true); err != nil {
						t.Fatal(err)
					}
					state = guard.OperationalState()
					latest = guard.LatestOrdinal()
				})
				if state.ActivePrompt == nil || state.ActivePrompt.CommandID != "next-prompt" {
					t.Errorf("active prompt %#v", state.ActivePrompt)
				}
				if latest <= cut.State.LatestOrdinal {
					t.Error("work did not resume after the cut")
				}
				_ = conn.Close()
			}
			server.abort()
			_, _ = server.accept.Join(context.Background())
		})
	}
}

// An aborted accept loop returns once its connections have stopped, and an
// aborted connection touches no relay state afterwards, as Rust's aborted
// JoinSet task, dropped at its await, does not: a checkpoint barrier the
// connection holds stays held (only a disconnect releases it), and a live
// baseline wait does not promote the queue it was holding.
func TestAnAbortedAcceptLoopLeavesItsConnectionsRelayStateAlone(t *testing.T) {
	for _, mode := range []string{"barrier", "live-baseline"} {
		t.Run(mode, func(t *testing.T) {
			temp := t.TempDir()
			relay := preparationTestRelay(t, temp)
			wake := newDispatchWakeChannel()
			preparation := async.NewWatchCell(preparationSnapshot{})
			server := preparationStartControlServer(t, temp, relay, wake, preparation, func() {})
			server.request(t, "hello", preparationHello())
			if mode == "barrier" {
				checkpoint := server.request(t, "barrier", core.RelayRequestSubmit{
					CommandID: "checkpoint-barrier",
					Command:   core.RelayCommandBeginCheckpoint{},
				})
				if _, ok := checkpoint.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("%#v", checkpoint)
				}
				observed, ok := runtimeUnixPayload(t, server.request(t, "look", core.RelayRequestWaitForChange{})).(core.RelayResponsePayloadChangeObserved)
				if !ok {
					t.Fatal("no change observed")
				}
				digest := observed.StateDigest
				runtimeUnixSend(t, server.conn, "wait", core.RelayRequestWaitForChange{
					AfterOrdinal: observed.LatestOrdinal,
					StateDigest:  &digest,
				})
			} else {
				for _, submitted := range []struct {
					id      string
					command core.RelayCommand
				}{
					{"running-prompt", core.RelayCommandPrompt{Prompt: preparationPrompt("first")}},
					{"next-prompt", core.RelayCommandPrompt{Prompt: preparationPrompt("second")}},
				} {
					response := server.request(t, submitted.id, core.RelayRequestSubmit{CommandID: submitted.id, Command: submitted.command})
					if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
						t.Fatalf("%#v", response)
					}
				}
				relay.Write(func(guard *DurableRelay) {
					if _, err := guard.ClaimPendingCommands(true); err != nil {

						t.Fatal(err)
					}
					// A live harness terminal keeps the wait going once the turn
					// ends, without holding the queue itself.
					if err := guard.AgentTerminalStarted(core.ActiveAgentTerminal{TerminalID: "terminal", Command: "sleep 600", StartedAtMs: 1}); err != nil {

						t.Fatal(err)
					}
				})
				response := server.request(t, "cut", core.RelayRequestBeginLiveBaseline{})
				if _, ok := runtimeUnixPayload(t, response).(core.RelayResponsePayloadLiveBaselineWaiting); !ok {
					t.Fatalf("%#v", response)
				}
				var err error
				var queued int
				relay.Write(func(guard *DurableRelay) {
					_, err = guard.RecordCommandCompleted("running-prompt", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
					queued = len(guard.snapshot.QueuedPrompts)
				})
				if err != nil {
					t.Fatal(err)
				}
				if queued != 1 {
					t.Fatalf("the wait did not hold the next prompt: %d queued", queued)
				}
				// The wait reports the terminal it still waits for.
				if _, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, server.reader, server.conn)).(core.RelayResponsePayloadLiveBaselineWaiting); !ok {
					t.Fatal("the wait ended while the terminal ran")
				}
			}
			// The connection has reached its wait once it is parked there.
			if mode == "barrier" {
				awaitGoroutineParkedIn(t, "the change wait", "worker.waitForChange(")
			} else {
				awaitGoroutineParkedIn(t, "the live baseline wait", "worker.awaitLiveBaseline(")
			}
			// Observe, unlike Lock, is not a release that would wake the wait.
			var before uint64
			relay.Read(func(observer *DurableRelay) {
				before = observer.LatestOrdinal()
			})

			server.abort()
			joinAbortedAcceptLoop(t, server)

			var after uint64
			var barrier *string
			var queued int
			relay.Write(func(guard *DurableRelay) {
				after = guard.LatestOrdinal()
				barrier = guard.snapshot.CheckpointBarrier
				queued = len(guard.snapshot.QueuedPrompts)
			})
			if after != before {
				t.Fatalf("the aborted connection wrote to the relay: ordinal %d became %d", before, after)
			}
			if mode == "barrier" && (barrier == nil || *barrier != "checkpoint-barrier") {
				t.Fatalf("the aborted connection released its barrier: %v", barrier)
			}
			if mode == "live-baseline" && queued != 1 {
				t.Fatalf("the aborted wait promoted the queue: %d queued", queued)
			}
		})
	}
}

func preparationStartedServices(t *testing.T, root string, relay *RelayCell, commands *commandChannel) preparedConnectionServices {
	return preparedConnectionServices{
		commands: commands,
		quiesce:  newQuiesceQueue(),
		reviewer: &reviewCapture{
			SessionID:             "preparation-test",
			Cwd:                   root,
			AdditionalDirectories: []string{},
			PrimaryRelay:          relay,
		},
	}
}

const codexF = `{"auth_mode":"chatgpt","tokens":{"access_token":"token-F","refresh_token":""}}`
const codexG = `{"auth_mode":"chatgpt","tokens":{"access_token":"token-G","refresh_token":""}}`

func TestLoginObservationDuringPreparation(t *testing.T) {
	for _, mode := range []string{"startup", "CredentialState", "Close"} {
		t.Run(mode, func(t *testing.T) { testLoginObservationDuringPreparation(t, mode) })
	}
}

// Only a harness that owes authentication retries (Codex) observes the staged
// login before serving, so a stalled read cannot fail startup for the others.
func TestLoginObservationInPreparationIsForCodexOnly(t *testing.T) {
	ok := credentialEndpointResult{}
	for _, harness := range []core.HarnessKind{core.HarnessKindKimi, core.HarnessKindOpenCode, core.HarnessKindClaude} {
		if observesLoginInPreparation(ok, harness) {
			t.Errorf("%s runs login-observe in preparation", harness)
		}
	}
	if !observesLoginInPreparation(ok, core.HarnessKindCodex) {
		t.Error("codex skips login-observe")
	}
	if observesLoginInPreparation(credentialEndpointResult{err: errors.New("no endpoint")}, core.HarnessKindCodex) {
		t.Error("codex without a credential endpoint runs login-observe")
	}
}

func testLoginObservationDuringPreparation(t *testing.T, mode string) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	status := async.NewWatchCell(preparationSnapshot{})
	cancellation, cancel := context.WithCancel(context.Background())
	defer cancel()
	dispatchWake := newDispatchWakeChannel()
	commands := newCommandChannel(8)
	services := preparationStartedServices(t, root, relay, commands)
	home := t.TempDir()
	endpoint := CredentialEndpoint{Harness: core.HarnessKindCodex, Home: home, Marker: core.HarnessAuthenticationMarker(core.HarnessKindCodex, home)}
	login := codexF
	if err := os.WriteFile(endpoint.Marker, []byte(login), 0600); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{}, 1)
	defer close(release)
	read := func(kind core.HarnessKind, path string) (core.CredentialSnapshot, []byte, error) {
		snapshot, data, err := core.ReadCredentialFile(kind, path)
		close(started)
		<-release
		return snapshot, data, err
	}
	runtime := defaultConnectionRuntime()
	runtime.preparation = status
	runtime.preparationCancel = cancel
	server := startControlServer(t, root, relay, dispatchWake, runtime, newSharedCredentials(credentialEndpointResult{endpoint: endpoint}))
	prep := core.Spawn(func() preparationStop {
		_, stop := supervisePreparation(cancellation, root, relay.preparationWriter, status, func(ctx context.Context) (struct{}, error) {
			if err := prepareLogin(ctx, root, status, relay, endpoint, read); err != nil {
				return struct{}{}, err
			}
			wakes := dispatchWake
			_, err := publishStarted(ctx, cancel, relay, status, &wakes, services)
			return struct{}{}, err
		})
		return stop
	})
	select {
	case <-started:
	case <-prep.Done():
		t.Fatal("login read never started")
	case <-time.After(ioTimeout):
		t.Fatal("login read stalled before sampling")
	}
	hello := server.request(t, "hello", preparationHello())
	if _, ok := runtimeUnixPayload(t, hello).(core.RelayResponsePayloadHello); !ok {
		t.Fatalf("%#v", hello)
	}
	attached := server.request(t, "attach", core.RelayRequestAttach{AfterDigest: core.RelayEventGenesisDigest})
	attach, ok := attached.Body.(core.RelayResponseBodyOk)
	if !ok {
		t.Fatalf("attach failed before preparation completed: %#v", attached.Body)
	}
	attachedState, ok := attach.Payload.(core.RelayResponsePayloadAttached)
	if !ok {
		t.Fatalf("attach failed before preparation completed: %#v", attach.Payload)
	}
	if preparing, ok := attachedState.State.HarnessPreparation.(core.HarnessPreparationPreparing); !ok || preparing.Step != "login-observe" {
		t.Fatalf("preparation %#v", attachedState.State.HarnessPreparation)
	}

	if mode == "CredentialState" {
		login = codexG
		if err := os.WriteFile(endpoint.Marker, []byte(login), 0600); err != nil {
			t.Fatal(err)
		}
		resp := server.request(t, "state", core.RelayRequestCredentialState{})
		if state, ok := runtimeUnixPayload(t, resp).(core.RelayResponsePayloadCredentialState); !ok || !state.Present {
			t.Fatalf("credential state %#v", resp.Body)
		}
	}
	if mode == "Close" {
		server.request(t, "checkpoint", core.RelayRequestSubmit{CommandID: "close-barrier", Command: core.RelayCommandBeginCheckpoint{}})
		cursor, ok := runtimeUnixPayload(t, server.request(t, "cursor", core.RelayRequestStatus{})).(core.RelayResponsePayloadStatus)
		if !ok || cursor.State.CheckpointReady == nil {
			t.Fatal("checkpoint unavailable")
		}
		closed := server.request(t, "close", core.RelayRequestSubmit{CommandID: "close-during-preparation", Command: core.RelayCommandClose{BarrierCommandID: "close-barrier", Expected: *cursor.State.CheckpointReady}})
		if _, ok := closed.Body.(core.RelayResponseBodyOk); !ok {
			t.Fatalf("%#v", closed)
		}
		select {
		case <-prep.Done():
		case <-time.After(ioTimeout):
			t.Fatal("Close waited on login read")
		}
		stop, err := prep.Join(t.Context())
		if _, ok := stop.(preparationStopCancelled); !ok || err != nil {
			t.Fatalf("Close: %#v %v", stop, err)
		}
		return
	}
	submitted := server.request(t, "prompt-submit", core.RelayRequestSubmit{
		CommandID: "prompt-during-preparation",
		Command:   core.RelayCommandPrompt{Prompt: preparationPrompt("queued prompt")},
	})
	if _, ok := submitted.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%#v", submitted)
	}
	statusResponse := server.request(t, "status-queued", core.RelayRequestStatus{})
	state, ok := runtimeUnixPayload(t, statusResponse).(core.RelayResponsePayloadStatus)
	if !ok {
		t.Fatal("status failed while preparation was blocked")
	}
	represented := state.State.ActivePrompt != nil && state.State.ActivePrompt.CommandID == "prompt-during-preparation"
	for _, prompt := range state.State.QueuedPrompts {
		represented = represented || prompt.CommandID == "prompt-during-preparation"
	}
	if !represented {
		t.Fatalf("accepted prompt was not represented in relay state: %#v", state.State)
	}
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		t.Fatalf("a command was dispatched before preparation completed: %#v", command)
	default:
	}

	release <- struct{}{}
	if stop, err := prep.Join(context.Background()); err != nil || stop != nil {
		t.Fatalf("preparation stopped with %#v, %v", stop, err)
	}
	want := core.LoginIdentity(endpoint.Harness, []byte(login)).Hash()
	after, ok := runtimeUnixPayload(t, server.request(t, "after", core.RelayRequestStatus{})).(core.RelayResponsePayloadStatus)
	if !ok || after.State.HeldLoginFingerprint == nil || *after.State.HeldLoginFingerprint != want {
		t.Fatal("attached client did not see latest staged login")
	}
	eventsQueue := newRuntimeEventQueue(16)
	events := eventsQueue
	shellEventsQueue := newRuntimeEventQueue(1)
	shells := NewUserShellRegistry(root, map[string]string{}, RuntimeEventSenderFrom(shellEventsQueue))
	coordinatorCtx, abort := context.WithCancel(context.Background())
	coordinator := core.Spawn(func() error {
		return runRelayCoordinatorWithVerdict(coordinatorCtx, relay, runtimeEventReceiverFrom(eventsQueue), dispatchWake, commands, shells, nil, nil, nil)
	})
	sendTestEvent(events, core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		prompt, ok := command.(CommandRequestPrompt)
		if !ok || prompt.RequestID != "prompt-during-preparation" {
			t.Fatalf("dispatched %#v", command)
		}
		identity := RelayReadValue(relay, func(r *DurableRelay) *ClaudeLoginIdentity { return r.loginIdentity })
		if _, token := identity.snapshot(); token == nil || *token != want {
			t.Fatal("first prompt missing staged token")
		}
	case <-time.After(ioTimeout):
		t.Fatal("the queued prompt was not dispatched")
	}

	abort()
	_, _ = coordinator.Join(context.Background())
	_ = closeLocalStreamWrite(server.conn)
	server.abort()
}

// preparationStartupFailure is the typed failure a stopped preparation ends with, which
// becomes the worker's exit record.
func preparationStartupFailure(t *testing.T, stop preparationStop) core.WorkerHarnessStartupFailure {
	t.Helper()
	failed, ok := stop.(preparationStopFailed)
	if !ok {
		t.Fatalf("preparation was cancelled instead of failing: %#v", stop)
	}
	var failure core.WorkerHarnessStartupFailure
	if !errors.As(failed.Value, &failure) {
		t.Fatalf("untyped preparation failure: %v", failed.Value)
	}
	return failure
}

type preparationWriteError struct{ cause error }

func (e preparationWriteError) Error() string { return "write failed" }
func (e preparationWriteError) Unwrap() error { return e.cause }

type recordedWorkerExit struct {
	Reason  string                            `json:"reason"`
	Refusal *string                           `json:"refusal"`
	NoSpace *bool                             `json:"no_space"`
	Failure *core.WorkerHarnessStartupFailure `json:"harness_startup_failure"`
}

func checkExitRecordNoSpace(t *testing.T, root string, err error, startup bool, want *bool) recordedWorkerExit {
	t.Helper()
	if err := Reserve(root); err != nil {
		t.Fatal(err)
	}
	RecordWorkerError(root, err)
	data, err := os.ReadFile(filepath.Join(root, exitEvidenceFile()))
	if err != nil {
		t.Fatal(err)
	}
	var record recordedWorkerExit
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	got := record.NoSpace
	if record.Failure != nil {
		if got != nil {
			t.Fatal("duplicate no_space verdict")
		}
		got = record.Failure.NoSpace
	}
	if (record.Failure != nil) != startup || !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected exit record: %s", strings.TrimSpace(string(data)))
	}
	return record
}

func openingExit(t *testing.T, configuration sessionConfiguration, event core.RuntimeEvent, want *bool) recordedWorkerExit {
	t.Helper()
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	startup := newHarnessStartup()
	_, failure := recordRuntimeEventWithStartup(relay, map[string]core.RelayCommand{}, event, &configuration, nil, &startup)
	if failure == nil {
		t.Fatal("opening failure did not stop the worker")
	}
	return checkExitRecordNoSpace(t, root, failure, true, want)
}

func TestOpeningFaultExitRecord(t *testing.T) {
	const stderr = bridgeStderrContext + "\nwrite: no space left on device"
	withStderr := func(cause string) error {
		return fmt.Errorf("%s: %w", stderr, errors.New(cause))
	}
	for name, configuration := range map[string]sessionConfiguration{
		"opening": sessionConfigurationOpening,
		"reload":  sessionConfigurationOpeningReload,
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				err     error
				native  *bool
				noSpace bool
			}{
				{"ENOSPC", preparationWriteError{syscall.ENOSPC}, new(true), true},
				{"EDQUOT", preparationWriteError{syscall.EDQUOT}, new(true), true},
				{"ERROR_DISK_FULL", preparationWriteError{syscall.Errno(112)}, new(runtime.GOOS == "windows"), runtime.GOOS == "windows"},
				{"ERROR_HANDLE_DISK_FULL", preparationWriteError{syscall.Errno(39)}, new(runtime.GOOS == "windows"), runtime.GOOS == "windows"},
				{"misleading_path", &os.PathError{Op: "open", Path: "no space left on device", Err: syscall.EACCES}, new(false), false},
				{"missing_history", withStderr("no rollout found for thread id missing-thread"), nil, false},
				{"bridge_crash", withStderr("ACP bridge exited with status 1"), nil, false},
				{"disk_full", withStderr("write: no space left on device"), nil, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					record := openingExit(t, configuration, sessionFault(tc.err), tc.native)
					want := "ACP runtime failed: " + WorkerExitCause(tc.err)
					if record.Failure.Message != want || record.Failure.IsNoSpace() != tc.noSpace {
						t.Fatalf("startup failure = %+v, want %q with IsNoSpace=%t", record.Failure, want, tc.noSpace)
					}
					if tc.native == nil && !strings.Contains(record.Reason, stderr) {
						t.Fatalf("missing bridge stderr in reason %q", record.Reason)
					}
				})
			}
		})
	}
}

func TestOpeningReloadStoppedExitRecord(t *testing.T) {
	openingExit(t, sessionConfigurationOpeningReload, core.RuntimeEventStopped{}, new(false))
}

func TestPreparationExitRecordPreservesNoSpace(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"ENOSPC", preparationWriteError{syscall.ENOSPC}, true},
		{"ERROR_DISK_FULL", preparationWriteError{syscall.Errno(112)}, runtime.GOOS == "windows"},
		{"ERROR_HANDLE_DISK_FULL", preparationWriteError{syscall.Errno(39)}, runtime.GOOS == "windows"},
		{"misleading_path", &os.PathError{Op: "open", Path: "no space left on device", Err: syscall.EACCES}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			checkExitRecordNoSpace(t, root, tc.err, false, &tc.want)
			status := async.NewWatchCell(preparationSnapshot{
				state: core.HarnessPreparationPreparing{Step: "subagent-profile", SinceMs: time.Now().UnixMilli()},
			})
			_, stop := supervisePreparation(t.Context(), root, &preparationGate{}, status, func(context.Context) (struct{}, error) {
				return struct{}{}, tc.err
			})
			checkExitRecordNoSpace(t, root, preparationStartupFailure(t, stop), true, &tc.want)
		})
	}
}

func TestPanickingPreparationEndsWithATypedStartupFailure(t *testing.T) {
	panicFakePreparation := func() error {
		panic("fake profile step panicked")
	}
	temp := t.TempDir()
	status := async.NewWatchCell(preparationSnapshot{
		state: core.HarnessPreparationPreparing{Step: "subagent-profile", SinceMs: time.Now().UnixMilli()},
	})
	cancellation, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, stop := supervisePreparation(cancellation, temp, &preparationGate{}, status, func(context.Context) (struct{}, error) {
		return struct{}{}, panicFakePreparation()
	})
	failure := preparationStartupFailure(t, stop)
	if !strings.HasPrefix(failure.Message, "harness preparation failed at subagent-profile: ") ||
		!strings.Contains(failure.Message, "fake profile step panicked") {
		t.Fatalf("%#v", failure)
	}
	if _, preparing := status.Borrow().state.(core.HarnessPreparationPreparing); !preparing {
		t.Fatalf("%#v", status.Borrow().state)
	}
}

// A step whose budget is spent before its work starts still runs the operation,
// which may own something to clean up, but with a context that has already
// ended. The work therefore cannot begin late and hold the preparation gate
// after the step was reported as timed out (#2314).
func TestABlockingPreparationStepStartsNoWorkAfterItsDeadline(t *testing.T) {
	budget := preparationStepBudget{step: "session-keep", timeout: time.Second, deadline: time.Now().Add(-time.Second)}
	type seen struct {
		deadline time.Time
		err      error
	}
	ran := make(chan seen, 1)
	_, err := boundedBlockingPreparationStep(context.Background(), &budget, func(stepCtx context.Context) (struct{}, error) {
		deadline, _ := stepCtx.Deadline()
		ran <- seen{deadline: deadline, err: stepCtx.Err()}
		return struct{}{}, errors.New("cancelled before the work")
	})
	if err == nil || err.Error() != budget.deadlineError().Error() {
		t.Errorf("error = %v, want %v", err, budget.deadlineError())
	}
	got := <-ran
	if !got.deadline.Equal(budget.deadline) || !errors.Is(got.err, context.DeadlineExceeded) {
		t.Errorf("the operation saw deadline %v and %v, want %v and an ended context", got.deadline, got.err, budget.deadline)
	}
}

// A step whose thread blocks past its deadline fails the preparation at
// once: the worker exits, which is the only way to end that thread.
func TestBlockingPreparationDeadlineFailsWithoutWaitingForItsThread(t *testing.T) {
	root := t.TempDir()
	status := async.NewWatchCell(preparationSnapshot{})
	cancellation, cancel := context.WithCancel(context.Background())
	defer cancel()
	releaseBlocking := make(chan struct{})
	blockingFinished := make(chan struct{}, 1)
	type supervised struct{ stop preparationStop }
	result := core.Spawn(func() supervised {
		_, stop := supervisePreparation(cancellation, root, &preparationGate{}, status, func(ctx context.Context) (struct{}, error) {
			// Set the step snapshot and budget directly without running
			// preparationStep's startup-breadcrumb disk write inside the
			// 200ms budget, so heavy parallel load cannot expire the step
			// before the blocked closure is spawned.
			budget := newPreparationStepBudget(ctx, "acp-setup", 200*time.Millisecond)
			snapshot := status.Borrow()
			snapshot.state = core.HarnessPreparationPreparing{Step: "acp-setup", SinceMs: time.Now().UnixMilli()}
			snapshot.stepDeadline = budget.deadline
			status.SendReplace(snapshot)
			return boundedBlockingPreparationStep(ctx, &budget, func(context.Context) (struct{}, error) {
				<-releaseBlocking
				blockingFinished <- struct{}{}
				return struct{}{}, nil
			})
		})
		return supervised{stop}
	})
	var outcome supervised
	select {
	case <-result.Done():
		outcome, _ = result.Join(context.Background())
	case <-time.After(5 * time.Second):
		t.Fatal("an expired step must not wait for its blocked thread")
	}
	failure := preparationStartupFailure(t, outcome.stop)
	if !strings.Contains(failure.Message, "acp-setup") || !strings.Contains(failure.Message, "200ms deadline") {
		t.Fatalf("%#v", failure)
	}
	select {
	case <-blockingFinished:
		t.Fatal("the blocked thread finished before it was released")
	default:
	}
	startup, err := os.ReadFile(filepath.Join(root, core.WorkerStartupFile))
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		Failure struct {
			Step string `json:"step"`
		} `json:"failure"`
	}
	if err := json.Unmarshal(startup, &recorded); err != nil {
		t.Fatal(err)
	}
	if recorded.Failure.Step != "acp-setup" {
		t.Fatalf("startup record %s", startup)
	}
	close(releaseBlocking)
	testSupportWaitFor("the released blocking step", func() struct{} {
		<-blockingFinished
		return struct{}{}
	})
}

func rawReviewLaunch(t *testing.T, root string) core.WorkerLaunchConfig {
	t.Helper()
	launch := launchConfig(root)
	launch.Cwd = gitRepository(t, root)
	launch.ReviewTrigger = core.ReviewTriggerPush
	launch.SessionID = "preparation-test"
	launch.Environment = map[string]string{core.SessionRawLaunchRecordEnv: "1", "HOME": root, "CODEX_HOME": root}
	return launch
}

func requireNoRawLaunch(t *testing.T, launch core.WorkerLaunchConfig) {
	t.Helper()
	dir := filepath.Join(launch.Cwd, ".git", "mj", "sessions", launch.SessionID)
	entries, err := os.ReadDir(dir)
	if !errors.Is(err, os.ErrNotExist) && (err != nil || len(entries) != 0) {
		t.Fatalf("expected no launch record or temporary file in %s, got %v, %v", dir, entries, err)
	}
}

// A Close accepted during preparation and the Started publication are
// decided under the relay lock, in one order or the other: a sealed relay
// never gets a bridge, and a started bridge's coordinator owns lifecycle
// work the handler then leaves alone. A seal that publishStarted finds
// before the handler has cancelled preparation is still a cancellation, not
// a startup failure that would end the worker mid-Close.
// Hard-won: #1617: a Close racing Started cancelled a coordinator that held it InFlight.
func TestACloseDuringPreparationAndStartedHaveOneOrder(t *testing.T) {
	type order string
	const (
		closeThroughHandler        order = "CloseThroughHandler"
		startedFirst               order = "StartedFirst"
		sealedBeforeHandlerCancels order = "SealedBeforeHandlerCancels"
	)
	for _, order := range []order{closeThroughHandler, startedFirst, sealedBeforeHandlerCancels} {
		t.Run(string(order), func(t *testing.T) {
			root := t.TempDir()
			relay := preparationTestRelay(t, root)
			status := async.NewWatchCell(preparationSnapshot{
				state: core.HarnessPreparationPreparing{Step: "acp-setup", SinceMs: 1},
			})
			cancellation, cancel := context.WithCancel(context.Background())
			defer cancel()
			dispatchWake := newDispatchWakeChannel()
			dispatchWakes := dispatchWake
			commands := newCommandChannel(1)
			services := func() preparedConnectionServices {
				return preparationStartedServices(t, root, relay, commands)
			}
			server := preparationStartControlServer(t, root, relay, dispatchWake, status, cancel)
			// Held as the coordinator would hold it.
			if order == startedFirst {
				if _, err := publishStarted(cancellation, cancel, relay, status, &dispatchWakes, services()); err != nil {
					t.Fatal(err)
				}
			}
			checkpoint := server.request(t, "checkpoint-before-close", core.RelayRequestSubmit{
				CommandID: "close-barrier",
				Command:   core.RelayCommandBeginCheckpoint{},
			})
			if _, ok := checkpoint.Body.(core.RelayResponseBodyOk); !ok {
				t.Fatalf("%#v", checkpoint)
			}
			cursor, ok := runtimeUnixPayload(t, server.request(t, "cursor", core.RelayRequestStatus{})).(core.RelayResponsePayloadStatus)
			if !ok {
				t.Fatal("status unavailable during preparation")
			}
			if order == startedFirst {
				if cursor.State.CheckpointReady != nil {
					t.Fatal("the handler completed a checkpoint the coordinator owns")
				}
				if cancellation.Err() != nil {
					t.Fatal("a started preparation was cancelled")
				}
				_ = closeLocalStreamWrite(server.conn)
				server.abort()
				return
			}
			if cursor.State.CheckpointReady == nil {
				t.Fatal("the handler did not complete the checkpoint during preparation")
			}
			launch := rawReviewLaunch(t, root)
			record, err := prepareRawLaunchBase(cancellation, root, &launch, relay, nil, launchPreparationReads())
			if err != nil || record == nil {
				t.Fatalf("prepare launch record: %v", err)
			}
			relay.Write(func(guard *DurableRelay) { guard.rawLaunch = &pendingRawLaunch{write: record.WriteIfAbsent} })
			setup := preparedAcpSetup{commandsTx: commands, reviewer: services().reviewer}
			closeRequest := core.RelayRequestSubmit{
				CommandID: "close-during-preparation",
				Command: core.RelayCommandClose{
					BarrierCommandID: "close-barrier",
					Expected:         *cursor.State.CheckpointReady,
				},
			}
			if order == closeThroughHandler {
				closed := server.request(t, "close", closeRequest)
				if _, ok := closed.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("%#v", closed)
				}
				if cancellation.Err() == nil {
					t.Fatal("the Close did not cancel preparation")
				}
			} else {
				// Accepted, as by a handler that has not yet taken the lock
				// again to cancel preparation.
				var closed core.RelayResponseEnvelope
				relay.Write(func(guard *DurableRelay) {
					closed = guard.Handle(core.RelayRequestEnvelope{
						ProtocolVersion: core.RelayProtocolVersion,
						RequestID:       "close",
						Request:         closeRequest,
					})
				})
				if _, ok := closed.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("%#v", closed)
				}
				if cancellation.Err() != nil {
					t.Fatal("preparation was cancelled before the handler took the lock again")
				}
			}
			_, stop := supervisePreparation(cancellation, root, relay.preparationWriter, status, func(context.Context) (*startedBridgeTasks, error) {
				return startBridge(cancellation, cancel, &setup, nil, relay, &dispatchWakes, nil, nil, nil, status)
			})
			if stop == nil {
				t.Fatal("a bridge started for a relay a Close had sealed")
			}
			if _, cancelled := stop.(preparationStopCancelled); !cancelled {
				t.Fatalf("%s: %#v", order, stop)
			}
			<-relay.preparationWriter.close()
			requireNoRawLaunch(t, launch)
			snapshot := status.Borrow()
			if !snapshot.isPending() {
				t.Fatal("a sealed relay published Started")
			}
			if dispatchWakes == nil {
				t.Fatal("the sealed relay lost its dispatch wakes")
			}
			_ = closeLocalStreamWrite(server.conn)
			server.abort()
		})
	}
}

func TestCloseDuringPreparationKillsTheFakeHarnessProcessGroup(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	status := async.NewWatchCell(preparationSnapshot{})
	cancellation, cancel := context.WithCancel(context.Background())
	defer cancel()
	dispatchWake := newDispatchWakeChannel()
	server := preparationStartControlServer(t, root, relay, dispatchWake, status, cancel)
	pidPath := filepath.Join(root, "fake-harness.pid")
	type supervised struct{ stop preparationStop }
	prep := core.Spawn(func() supervised {
		_, stop := supervisePreparation(cancellation, root, &preparationGate{}, status, func(ctx context.Context) (struct{}, error) {
			if _, err := preparationStep(ctx, root, status, "harness-resolve", localPreparationStepTimeout); err != nil {
				return struct{}{}, err
			}
			executable, err := os.Executable()
			if err != nil {
				return struct{}{}, err
			}
			child := exec.Command(executable)
			child.Env = append(os.Environ(), fakeHarnessPidFile+"="+pidPath)
			output, err := core.RunBounded(ctx, child, 1024, 120*time.Second)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, errors.New("fake harness unexpectedly exited: " + workFactsExitStatus(output.Status))
		})
		return supervised{stop}
	})
	var pid int
	testSupportWaitFor("the fake harness pid", func() struct{} {
		for {
			text, err := os.ReadFile(pidPath)
			if err == nil {
				if parsed, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
					pid = parsed
					return struct{}{}
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	checkpoint := server.request(t, "checkpoint-before-close", core.RelayRequestSubmit{
		CommandID: "close-barrier",
		Command:   core.RelayCommandBeginCheckpoint{},
	})
	if _, ok := checkpoint.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%#v", checkpoint)
	}
	state, ok := runtimeUnixPayload(t, server.request(t, "checkpoint-cursor", core.RelayRequestStatus{})).(core.RelayResponsePayloadStatus)
	if !ok || state.State.CheckpointReady == nil {
		t.Fatalf("checkpoint status unavailable: %#v", state)
	}
	closed := server.request(t, "close-during-preparation", core.RelayRequestSubmit{
		CommandID: "close-during-preparation",
		Command: core.RelayCommandClose{
			BarrierCommandID: "close-barrier",
			Expected:         *state.State.CheckpointReady,
		},
	})
	if _, ok := closed.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("close did not complete during preparation: %#v", closed.Body)
	}
	completed := server.request(t, "complete-checkpoint", core.RelayRequestSubmit{
		CommandID: "checkpoint-complete",
		Command:   core.RelayCommandCompleteCheckpoint{BarrierCommandID: "close-barrier"},
	})
	if _, ok := completed.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%#v", completed)
	}
	var outcome supervised
	select {
	case <-prep.Done():
		outcome, _ = prep.Join(context.Background())
	case <-time.After(2 * time.Second):
		t.Fatal("close cancels the preparation owner")
	}
	if _, cancelled := outcome.stop.(preparationStopCancelled); !cancelled {
		t.Fatalf("%#v", outcome.stop)
	}
	if preparing, ok := status.Borrow().state.(core.HarnessPreparationPreparing); !ok || preparing.Step != "harness-resolve" {
		t.Fatalf("%#v", status.Borrow().state)
	}
	killed := time.Now().Add(2 * time.Second)
	for testProcessExists(pid) {
		if time.Now().After(killed) {
			t.Fatal("preparation cancellation terminates its process group")
		}
		time.Sleep(10 * time.Millisecond)
	}
	final, ok := runtimeUnixPayload(t, server.request(t, "closed-status", core.RelayRequestStatus{})).(core.RelayResponsePayloadStatus)
	if !ok {
		t.Fatal("closed relay stopped serving")
	}
	if final.State.Execution != core.RelayExecutionStateClosed {
		t.Fatalf("execution %v", final.State.Execution)
	}
	// A sealed relay is not a startup failure; Closed is the fact.
	if _, failed := final.State.HarnessPreparation.(core.HarnessPreparationFailed); failed {
		t.Fatal("a sealed relay reported a startup failure")
	}
	_ = closeLocalStreamWrite(server.conn)
	server.abort()
}

func TestGuardianRelayWakesAndPreservesPendingRequestsAcrossDisconnect(t *testing.T) {
	durable, err := openRelay(t, t.TempDir(), "guardian-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	wake := newDispatchWakeChannel()
	fatal := make(chan error, 1)
	connect := func() (*testStreamConn, *bufio.Reader, *core.JoinHandle[error]) {
		server, client := runtimeUnixStreamPair(t)
		task := core.Spawn(func() error {
			return serveClientWithMemory(context.Background(), server, relay, wake,
				credentialEndpointResult{err: errors.New("no credentials")}, defaultConnectionRuntime(), fatal)
		})
		return client, bufio.NewReader(client), task
	}
	connection, reader, server := connect()
	var state core.RelayOperationalState
	relay.Read(func(observer *DurableRelay) {
		state = observer.OperationalState()
	})
	digest, err := core.RelayStateDigest(&state)
	if err != nil {
		t.Fatal(err)
	}
	runtimeUnixSend(t, connection, "request", core.RelayRequestWaitForChange{AfterOrdinal: state.LatestOrdinal, StateDigest: &digest})

	// Exercise a real reply larger than a pipe buffer, and all four
	// decisions the daemon can make.
	retryReason := "New reply"
	legacyReply := "Yes"
	request := core.GuardianReviewRequest{
		Harness:          core.HarnessKindClaude,
		SessionID:        "guardian-test",
		ToolCallID:       "call",
		Action:           jsonvalue.Object{{Key: "input", Value: strings.Repeat("x", 70_000)}},
		UserInstructions: []string{},
		TrustedUserInputs: []core.TrustedUserInput{{
			ID:          "ask",
			Kind:        core.TrustedUserInputKindUserAnswer,
			Prompt:      "Proceed?",
			Action:      "accept",
			LegacyReply: &legacyReply,
		}},
		PriorReviews: []core.PriorGuardianReview{{
			Tool:          "shell",
			ActionSummary: "make deploy",
			Outcome:       core.OutcomeAllow,
		}},
		RetryReason: &retryReason,
	}
	pending := func() *core.JoinHandle[core.GuardianReviewResult] {
		return core.Spawn(func() core.GuardianReviewResult {
			result, err := relay.guardian.review(context.Background(), request, time.Now().Add(core.GuardianReviewTimeout))
			if err != nil {
				panic(err)
			}
			return result
		})
	}
	first := pending()
	observed, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, connection)).(core.RelayResponsePayloadChangeObserved)
	if !ok || !observed.GuardianQueueChanged {
		t.Fatalf("observed = %#v", observed)
	}
	runtimeUnixSend(t, connection, "request", core.RelayRequestGuardianRequests{})
	queued, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, connection)).(core.RelayResponsePayloadGuardianRequests)
	if !ok || len(queued.Requests) != 1 || !jsonvalue.Equal(queued.Requests[0].Action, request.Action) {
		t.Fatalf("guardian requests = %#v", queued)
	}
	requestID := queued.Requests[0].RequestID
	if !reflect.DeepEqual(queued.Requests[0].TrustedUserInputs, request.TrustedUserInputs) {
		t.Fatalf("trusted user inputs = %#v", queued.Requests[0].TrustedUserInputs)
	}
	if !reflect.DeepEqual(queued.Requests[0].PriorReviews, request.PriorReviews) {
		t.Fatalf("prior reviews = %#v", queued.Requests[0].PriorReviews)
	}
	if !reflect.DeepEqual(queued.Requests[0].RetryReason, request.RetryReason) {
		t.Fatalf("retry reason = %v", queued.Requests[0].RetryReason)
	}
	_ = connection.Close()
	if err, joinErr := server.Join(context.Background()); err != nil || joinErr != nil {
		t.Fatalf("server: %v %v", err, joinErr)
	}
	select {
	case <-first.Done():
		t.Fatal("the review ended with its connection")
	default:
	}

	replacement, replacementReader, server := connect()
	decisions := []core.GuardianReviewOutcome{
		core.GuardianReviewOutcomeAllow{Stage: "utility_llm"},
		core.GuardianReviewOutcomeDeny{Rationale: "risk", RiskLevel: core.RiskLevelHigh,
			UserAuthorization: core.UserAuthorizationLow, Stage: "utility_llm"},
		core.GuardianReviewOutcomeUseAcpFallback{},
		core.GuardianReviewOutcomeAskPerson{Reason: "missing evidence"},
	}
	for index, decision := range decisions {
		reconnecting := index == 0
		task := first
		if !reconnecting {
			task = pending()
		}
		requests := testSupportWaitFor("a pending guardian request", func() []core.GuardianReviewRequest {
			for {
				runtimeUnixSend(t, replacement, "request", core.RelayRequestGuardianRequests{})
				queued, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, replacementReader, replacement)).(core.RelayResponsePayloadGuardianRequests)
				if !ok {
					panic("guardian requests")
				}
				if len(queued.Requests) != 0 {
					return queued.Requests
				}
				time.Sleep(time.Millisecond)
			}
		})
		if len(requests) != 1 {
			t.Fatalf("requests = %#v", requests)
		}
		pendingID := requests[0].RequestID
		if reconnecting && pendingID != requestID {
			t.Fatalf("pending id %s, want %s", pendingID, requestID)
		}
		result := core.GuardianReviewResult{RequestID: pendingID, Decision: decision}
		runtimeUnixSend(t, replacement, "request", core.RelayRequestCompleteGuardianRequest{Result: result})
		if _, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, replacementReader, replacement)).(core.RelayResponsePayloadGuardianRequestCompleted); !ok {
			t.Fatal("completion was not acknowledged")
		}
		answered, joinErr := task.Join(context.Background())
		if joinErr != nil || !reflect.DeepEqual(answered, result) {
			t.Fatalf("review answered %#v (%v), want %#v", answered, joinErr, result)
		}
	}
	_ = replacement.Close()
	if err, joinErr := server.Join(context.Background()); err != nil || joinErr != nil {
		t.Fatalf("server: %v %v", err, joinErr)
	}
	if requests := relay.guardian.Requests(); len(requests) != 0 {
		t.Fatalf("requests left: %#v", requests)
	}
	var latest uint64
	relay.Read(func(observer *DurableRelay) {
		latest = observer.OperationalState().LatestOrdinal
	})
	if latest != state.LatestOrdinal {
		t.Fatalf("guardian traffic journaled events: %d != %d", latest, state.LatestOrdinal)
	}
}

func TestReleasingInPlaceMoveHoldWakesDispatch(t *testing.T) {
	relay := preparationTestRelay(t, t.TempDir())
	var storeID string
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
	})
	server, client := runtimeUnixStreamPair(t)
	wake := newDispatchWakeChannel()
	fatal := make(chan error, 1)
	handler := core.Spawn(func() error {
		return serveClientWithMemory(context.Background(), server, relay, wake,
			credentialEndpointResult{err: errors.New("fixture has no credentials")}, defaultConnectionRuntime(), fatal)
	})
	reader := bufio.NewReader(client)
	request := func(id string, body core.RelayRequest) core.RelayResponseEnvelope {
		runtimeUnixSend(t, client, id, body)
		return runtimeUnixReceive(t, reader, client)
	}
	request("hello", preparationHello())
	if _, ok := runtimeUnixPayload(t, request("hold", core.RelayRequestHoldInPlaceMoveDispatch{
		OperationID: "move", ExpectedStoreID: storeID,
	})).(core.RelayResponsePayloadInPlaceMoveDispatchHeld); !ok {
		t.Fatal("the hold was not taken")
	}
	select {
	case <-wake.receive():
		t.Fatal("taking the hold woke dispatch")
	default:
	}
	if _, ok := runtimeUnixPayload(t, request("release", core.RelayRequestReleaseInPlaceMoveDispatch{
		OperationID: "move", ExpectedStoreID: storeID,
	})).(core.RelayResponsePayloadInPlaceMoveDispatchReleased); !ok {
		t.Fatal("the hold was not released")
	}
	// A continuation can already be pending when the worker releases the
	// hold. The successful reply must wake dispatch before it is written.
	select {
	case <-wake.receive():
	default:
		t.Fatal("releasing the hold did not wake dispatch")
	}
	_ = client.CloseWrite()
	if err, joinErr := handler.Join(context.Background()); err != nil || joinErr != nil {
		t.Fatalf("handler: %v %v", err, joinErr)
	}
}

// seedRetiredLogin writes a retired-logins receipt over 64KiB under root.
func seedRetiredLogin(t *testing.T, root string) core.RetiredLoginSnapshot {
	t.Helper()
	if err := os.Mkdir(filepath.Join(root, "retired-logins"), 0o777); err != nil {
		t.Fatal(err)
	}
	secret, err := json.Marshal(map[string]string{"secret": strings.Repeat("x", 70000)})
	if err != nil {
		t.Fatal(err)
	}
	login := core.RetiredLoginSnapshot{
		ID:                "move",
		ProfileID:         "source",
		Harness:           core.HarnessKindCodex,
		StoreID:           "store",
		LoginRelativePath: "auth.json",
		Bytes:             secret,
	}
	record, err := json.Marshal(retiredLoginRecord{OperationID: "move", StoreID: "store", Login: &login})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "retired-logins/move.json"), record, 0o644); err != nil {
		t.Fatal(err)
	}
	return login
}

func TestInPlaceMoveRetiredLoginsUseOnlyTheConnectionAndAckDurably(t *testing.T) {
	temp := t.TempDir()
	root := temp
	login := seedRetiredLogin(t, root)
	relay := preparationTestRelay(t, root)
	var before core.RelayOperationalState
	relay.Write(func(guard *DurableRelay) {
		before = guard.OperationalState()
	})
	server, client := runtimeUnixStreamPair(t)
	wake := newDispatchWakeChannel()
	fatal := make(chan error, 1)
	credentials := newSharedCredentials(credentialEndpointResult{err: errors.New("no login")})
	handler := core.Spawn(func() error {
		return serveClientWithSharedCredentials(context.Background(), server, relay, wake, credentials, defaultConnectionRuntime(), fatal)
	})
	reader := bufio.NewReader(client)
	if err := os.WriteFile(filepath.Join(root, core.PendingReloadFile), []byte("pending"), 0o644); err != nil {
		t.Fatal(err)
	}
	runtimeUnixSend(t, client, "deferred-retired", core.RelayRequestReadRetiredLogins{After: nil})
	deferred, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadRetiredLogins)
	if !ok || !deferred.Deferred || len(deferred.Logins) != 0 {
		t.Fatalf("a pending reload must defer retired logins: %#v", deferred)
	}
	if err := os.Remove(filepath.Join(root, core.PendingReloadFile)); err != nil {
		t.Fatal(err)
	}
	runtimeUnixSend(t, client, "read-retired", core.RelayRequestReadRetiredLogins{})
	payload, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadRetiredLogins)
	if !ok || !reflect.DeepEqual(payload.Logins, []core.RetiredLoginSnapshot{login}) {
		t.Fatalf("read retired logins = %v", payload.Logins)
	}
	runtimeUnixSend(t, client, "ack-retired", core.RelayRequestAckRetiredLogin{ID: "move", Fingerprint: core.CredentialFingerprint(login.Bytes)})
	if _, ok := runtimeUnixReceive(t, reader, client).Body.(core.RelayResponseBodyOk); !ok {
		t.Fatal("the acknowledgement failed")
	}
	if _, err := os.Stat(filepath.Join(root, "retired-logins/move.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the receipt survived its acknowledgement: %v", err)
	}
	var after core.RelayOperationalState
	relay.Write(func(guard *DurableRelay) {
		after = guard.OperationalState()
	})
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("retired login requests changed relay state:\n%#v\n%#v", after, before)
	}
	if core.RelayRequestSupportedAt(core.RelayRequestReadRetiredLogins{}, 92) {
		t.Fatal("read_retired_logins is supported at protocol 92")
	}
	if core.RelayRequestSupportedAt(core.RelayRequestAckRetiredLogin{ID: "move", Fingerprint: core.CredentialFingerprint(login.Bytes)}, 92) {
		t.Fatal("ack_retired_login is supported at protocol 92")
	}
	_ = client.CloseWrite()
	if err, joinErr := handler.Join(context.Background()); err != nil || joinErr != nil {
		t.Fatalf("handler: %v %v", err, joinErr)
	}
}

func TestInPlaceMoveRetiredListingSerializesWithAckOnAnotherConnection(t *testing.T) {
	root := t.TempDir()
	login := seedRetiredLogin(t, root)
	credentials := newSharedCredentials(credentialEndpointResult{err: errors.New("no login")})
	relay := preparationTestRelay(t, root)
	type connection struct {
		client  *testStreamConn
		reader  *bufio.Reader
		handler *core.JoinHandle[error]
	}
	var connections []connection
	for range 2 {
		server, client := runtimeUnixStreamPair(t)
		wake := newDispatchWakeChannel()
		fatal := make(chan error, 1)
		handler := core.Spawn(func() error {
			return serveClientWithSharedCredentials(context.Background(), server, relay, wake, credentials, defaultConnectionRuntime(), fatal)
		})
		connections = append(connections, connection{client: client, reader: bufio.NewReader(client), handler: handler})
	}
	first, second := connections[0], connections[1]
	_, lease := credentials.read()
	runtimeUnixSend(t, first.client, "ack", core.RelayRequestAckRetiredLogin{ID: "move", Fingerprint: core.CredentialFingerprint(login.Bytes)})
	deadline := time.Now().Add(ioTimeout)
	for {
		if err := first.client.SetReadDeadline(time.Now().Add(time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if _, err := first.reader.Peek(1); err == nil {
			t.Fatal("acknowledgement bypassed an active listing read guard")
		}
		if !credentials.mu.TryRLock() {
			break
		}
		credentials.mu.RUnlock()
		if time.Now().After(deadline) {
			t.Fatal("the acknowledgement never queued for the exclusive guard")
		}
	}
	// The queued exclusive acknowledgement must finish before a new listing
	// can enumerate/open files. This makes unlink/read races impossible
	// rather than relying on repeatedly winning the race.
	runtimeUnixSend(t, second.client, "read", core.RelayRequestReadRetiredLogins{After: nil})
	lease()
	acked := runtimeUnixReceive(t, first.reader, first.client)
	listed := runtimeUnixReceive(t, second.reader, second.client)
	if _, ok := acked.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("acknowledgement %#v", acked.Body)
	}
	page, ok := runtimeUnixPayload(t, listed).(core.RelayResponsePayloadRetiredLogins)
	if !ok || len(page.Logins) != 0 || page.HasMore {
		t.Fatalf("the listing saw an acknowledged receipt: %#v", listed.Body)
	}
	for _, connection := range connections {
		_ = connection.client.CloseWrite()
		if err, joinErr := connection.handler.Join(context.Background()); err != nil || joinErr != nil {
			t.Fatalf("handler: %v %v", err, joinErr)
		}
	}
}

func TestInPlaceMoveHoldDrainsAndBlocksCredentialRequestsUntilReleased(t *testing.T) {
	temp := t.TempDir()
	profile := filepath.Join(temp, "profile")
	if err := os.MkdirAll(profile, 0o777); err != nil {
		t.Fatal(err)
	}
	launch := launchConfig(profile)
	endpoint, endpointErr := credentialEndpoint(&launch)
	credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr})
	login := seedRetiredLogin(t, temp)
	receipt := filepath.Join(temp, "retired-logins/move.json")
	relay := preparationTestRelay(t, temp)
	var storeID string
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
	})
	server, client := runtimeUnixStreamPair(t)
	wake := newDispatchWakeChannel()
	fatal := make(chan error, 1)
	handler := core.Spawn(func() error {
		return serveClientWithSharedCredentials(context.Background(), server, relay, wake, credentials, defaultConnectionRuntime(), fatal)
	})
	reader := bufio.NewReader(client)

	// Hold a read guard simulating an in-flight credential request on
	// another connection. HoldInPlaceMoveDispatch must wait for it to drain
	// before returning InPlaceMoveDispatchHeld.
	_, release := credentials.read()
	runtimeUnixSend(t, client, "hold", core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move-cred", ExpectedStoreID: storeID})
	if err := client.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Peek(1); err == nil {
		t.Fatal("HoldInPlaceMoveDispatch must wait for in-flight credential requests to finish")
	}
	release()
	if _, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadInPlaceMoveDispatchHeld); !ok {
		t.Fatal("the hold was not taken")
	}

	// While the dispatch hold is active, credential RPCs are refused with
	// retryable InvalidState.
	runtimeUnixSend(t, client, "cred-held", core.RelayRequestCredentialState{})
	refused, isError := runtimeUnixReceive(t, reader, client).Body.(core.RelayResponseBodyError)
	if !isError || refused.Error.Code != core.RelayErrorCodeInvalidState || !refused.Error.Retryable {
		t.Fatalf("credential request during the hold = %#v", refused)
	}

	// With no pending-reload WAL, the hold alone defers the retired login
	// listing and refuses its acknowledgement, leaving the receipt on disk.
	if _, err := os.Stat(filepath.Join(temp, core.PendingReloadFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the pending reload record exists: %v", err)
	}
	runtimeUnixSend(t, client, "read-retired-held", core.RelayRequestReadRetiredLogins{})
	deferred, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadRetiredLogins)
	if !ok || !deferred.Deferred || len(deferred.Logins) != 0 || deferred.HasMore {
		t.Fatalf("the hold must defer retired logins: %#v", deferred)
	}
	runtimeUnixSend(t, client, "ack-retired-held", core.RelayRequestAckRetiredLogin{ID: "move", Fingerprint: core.CredentialFingerprint(login.Bytes)})
	if _, isError := runtimeUnixReceive(t, reader, client).Body.(core.RelayResponseBodyError); !isError {
		t.Fatal("the hold must refuse a retired login acknowledgement")
	}
	if _, err := os.Stat(receipt); err != nil {
		t.Fatalf("the receipt did not survive the refused acknowledgement: %v", err)
	}

	// Releasing the dispatch hold re-admits credential RPCs.
	runtimeUnixSend(t, client, "release", core.RelayRequestReleaseInPlaceMoveDispatch{OperationID: "move-cred", ExpectedStoreID: storeID})
	if _, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadInPlaceMoveDispatchReleased); !ok {
		t.Fatal("the hold was not released")
	}
	runtimeUnixSend(t, client, "cred-released", core.RelayRequestCredentialState{})
	if _, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadCredentialState); !ok {
		t.Fatal("credential requests were not re-admitted")
	}
	runtimeUnixSend(t, client, "read-retired-released", core.RelayRequestReadRetiredLogins{})
	listed, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadRetiredLogins)
	if !ok || listed.Deferred || !reflect.DeepEqual(listed.Logins, []core.RetiredLoginSnapshot{login}) {
		t.Fatalf("the released hold must list the retired login: %#v", listed)
	}
	runtimeUnixSend(t, client, "ack-retired-released", core.RelayRequestAckRetiredLogin{ID: "move", Fingerprint: core.CredentialFingerprint(login.Bytes)})
	if _, ok := runtimeUnixReceive(t, reader, client).Body.(core.RelayResponseBodyOk); !ok {
		t.Fatal("the released hold must accept the acknowledgement")
	}
	if _, err := os.Stat(receipt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the receipt survived its acknowledgement: %v", err)
	}
	_ = client.CloseWrite()
	if err, joinErr := handler.Join(context.Background()); err != nil || joinErr != nil {
		t.Fatalf("handler: %v %v", err, joinErr)
	}
}

// Hard-won: #1672: in-place Move restarted the harness without the session Git setup
func TestRestartHarnessInPlacePreservesSessionGitEnvironment(t *testing.T) {
	exerciseGitSetupRestart(t, false)
}

func TestRejectedOptOutRestartPreservesLiveGitSetupAndToken(t *testing.T) {
	exerciseGitSetupRestart(t, true)
}

func exerciseGitSetupRestart(t *testing.T, rejectOptOut bool) {
	t.Helper()
	root := t.TempDir()
	launch := launchConfig(root)
	prepareReloadLaunch(t, root, &launch)
	launch.Cwd = root
	launch.Harness = core.HarnessKindClaude
	launch.Environment = map[string]string{"CLAUDE_CONFIG_DIR": root}
	launch.TargetEnvironment["PATH"] = "/usr/bin:/bin"
	launch.ExcludedEnvironment = append(slices.Clone(launch.ExcludedEnvironment), "MJ_TOOL_CACHE_DIR")
	if runtime.GOOS == "windows" {
		launch.TargetEnvironment["PATH"] = os.Getenv("PATH")
	}
	// The worker pins the session's Git includes to its own saved HOME.
	savedHome := t.TempDir()
	t.Setenv("HOME", savedHome)
	t.Setenv("USERPROFILE", savedHome)
	quotedInclude, err := quoteGitConfigValue(filepath.Join(savedHome, ".gitconfig"))
	if err != nil {
		t.Fatal(err)
	}
	durable, err := openRelay(t, root, launch.SessionID, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	var storeID string
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
	})

	startupConfig := launch
	startupConfig.Environment = maps.Clone(launch.Environment)
	startupConfig.TargetEnvironment = maps.Clone(launch.TargetEnvironment)
	initializeLaunchEnvironment(&startupConfig, root)
	if err := enforceExecutionPolicy(&startupConfig); err != nil {
		t.Fatal(err)
	}
	status := async.NewWatchCell(preparationSnapshot{})
	startup, err := prepareHarnessEnvironment(context.Background(), root, &startupConfig, relay, status, true)
	if err != nil {
		t.Fatal(err)
	}
	defer startup.launch.Release()
	sourceConfig := filepath.Join(startup.gitSetup.path, "gitconfig")
	sourceWrapper := newGithubCliPaths(startup.gitSetup.path).wrapper
	expected := startup.launch.Spec.Environment
	startupPath, _ := core.LookupEnvironment(expected, "PATH")
	expectedPath := filepath.SplitList(startupPath)
	if !slices.Contains(expectedPath, filepath.Join(startup.gitSetup.path, "bin")) {
		t.Fatalf("the accepted Git setup remains on PATH: %q", expectedPath)
	}
	if expected["GIT_CONFIG_GLOBAL"] != sourceConfig {
		t.Fatalf("GIT_CONFIG_GLOBAL = %q, want %q", expected["GIT_CONFIG_GLOBAL"], sourceConfig)
	}
	readFile := func(path string) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	sourceConfigBefore := readFile(sourceConfig)
	if !strings.Contains(string(sourceConfigBefore), quotedInclude) {
		t.Fatal("the session gitconfig does not include the saved home's")
	}
	sourceWrapperBefore := readFile(sourceWrapper)
	if err := publishGitSetup(root, startup.gitSetup); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(root, "github-token")
	// The daemon may have refreshed the original container token since
	// startup.
	if _, err := core.WriteGithubToken(tokenPath, []byte("refreshed-test-token")); err != nil {
		t.Fatal(err)
	}
	tokenBefore := readFile(tokenPath)

	relay.Write(func(guard *DurableRelay) {
		_ = guard.Handle(core.RelayRequestEnvelope{
			RequestID:       "hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move", ExpectedStoreID: storeID},
		})
	})
	endpoint, endpointErr := credentialEndpoint(&launch)
	credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr})
	launch.NoGithubCredentials = rejectOptOut
	commands := newCommandChannel(1)
	type reloaded struct {
		spec, shell map[string]string
	}
	reload := core.Spawn(func() reloaded {
		command := recvTest(commands.rx)
		request, ok := command.(CommandRequestReloadLaunchConfig)
		if !ok {
			panic(fmt.Sprintf("expected a replacement harness launch, got %#v", command))
		}
		if rejectOptOut {
			request.Resolved.answer(ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: "turn active"})
		} else {
			if request.OnRestart == nil {
				panic("the accepted reload has no harness transition")
			}
			if _, err := applyHarnessReloadTransition(context.Background(), relay, &taskMonitors{}, request.OnRestart); err != nil {
				panic(err)
			}
			request.Resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
		}
		if request.SupervisorSpec == nil {
			panic("the replacement harness launch has no supervisor spec")
		}
		if request.Leases != nil {
			request.Leases.Release()
		}
		return reloaded{spec: request.SupervisorSpec.Spec.Environment, shell: request.Environment}
	})
	response := restartHarnessInPlaceResponse(context.Background(), core.RelayRequestEnvelope{
		RequestID:       "reload",
		ProtocolVersion: 90,
		Request: core.RelayRequestRestartHarnessInPlace{
			OperationID: "move", ExpectedStoreID: storeID, LaunchConfig: launch,
		},
	}, commands, relay, credentials, root, &sharedSubagents{}, nil)
	environments, err := reload.Join(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	candidateConfig := environments.spec["GIT_CONFIG_GLOBAL"]
	candidateDir := filepath.Dir(candidateConfig)
	if relative, err := filepath.Rel(root, candidateDir); err != nil || !filepath.IsLocal(relative) {
		t.Fatalf("candidate setup %s is outside %s", candidateDir, root)
	}
	if candidateConfig == sourceConfig {
		t.Fatal("the restart reused the running harness's gitconfig")
	}
	exportEnvironment := map[string]string{}
	if _, err := AttachSessionGitEnvironment(root, exportEnvironment, false); err != nil {
		t.Fatal(err)
	}
	if rejectOptOut {
		if _, refused := response.Body.(core.RelayResponseBodyError); !refused {
			t.Fatalf("response = %#v", response.Body)
		}
		if environments.spec["MJ_GITHUB_CREDENTIALS"] != "disabled" {
			t.Fatalf("MJ_GITHUB_CREDENTIALS = %q", environments.spec["MJ_GITHUB_CREDENTIALS"])
		}
		if _, err := os.Lstat(candidateDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected candidate should be removed: %v", err)
		}
		if exportEnvironment["GIT_CONFIG_GLOBAL"] != sourceConfig {
			t.Fatalf("export GIT_CONFIG_GLOBAL = %q, want %q", exportEnvironment["GIT_CONFIG_GLOBAL"], sourceConfig)
		}
	} else {
		if ok, isOk := response.Body.(core.RelayResponseBodyOk); !isOk || !reflect.DeepEqual(ok.Payload, core.RelayResponsePayload(core.RelayResponsePayloadHarnessRestartedInPlace{})) {
			t.Fatalf("response = %#v", response.Body)
		}
		candidatePath, _ := core.LookupEnvironment(environments.spec, "PATH")
		replacementPath := filepath.SplitList(candidatePath)
		sourceIndex := slices.Index(expectedPath, filepath.Join(filepath.Dir(sourceConfig), "bin"))
		if sourceIndex < 0 {
			t.Fatalf("the accepted Git setup is on PATH: %q", expectedPath)
		}
		if replacementPath[sourceIndex] != filepath.Join(candidateDir, "bin") {
			t.Fatalf("replacement PATH %q does not hold the candidate's bin where the startup PATH held the source's", candidatePath)
		}
		if !slices.Equal(replacementPath[:sourceIndex], expectedPath[:sourceIndex]) {
			t.Fatalf("replacement PATH %q, startup %q", candidatePath, startupPath)
		}
		if !slices.Equal(replacementPath[sourceIndex+1:], expectedPath[sourceIndex+1:]) {
			t.Fatalf("replacement PATH %q, startup %q", candidatePath, startupPath)
		}
		for _, name := range []string{"PATH", "GIT_CONFIG_GLOBAL"} {
			want, wantOK := core.LookupEnvironment(environments.spec, name)
			if got, ok := core.LookupEnvironment(environments.shell, name); ok != wantOK || got != want {
				t.Errorf("shell %s = %q, supervisor %q", name, got, want)
			}
		}
		if !strings.Contains(string(readFile(candidateConfig)), quotedInclude) {
			t.Fatal("the candidate gitconfig does not include the saved home's")
		}
		if exportEnvironment["GIT_CONFIG_GLOBAL"] != candidateConfig {
			t.Fatalf("export GIT_CONFIG_GLOBAL = %q, want %q", exportEnvironment["GIT_CONFIG_GLOBAL"], candidateConfig)
		}
	}
	if !reflect.DeepEqual(readFile(sourceConfig), sourceConfigBefore) {
		t.Fatal("the restart changed the running harness's gitconfig")
	}
	if !reflect.DeepEqual(readFile(sourceWrapper), sourceWrapperBefore) {
		t.Fatal("the restart changed the running harness's gh wrapper")
	}
	if tokenAfter := readFile(tokenPath); !reflect.DeepEqual(tokenAfter, tokenBefore) {
		t.Fatalf("token = %q, want %q", tokenAfter, tokenBefore)
	}
}

func TestRestartRefusesWhileATimedOutPreparationWriterIsLive(t *testing.T) {
	// Rust tracks the blocking work of every step, whether the step itself
	// is a blocking one or an async one that spawns blocking work. Go runs
	// both kinds on goroutines, so the stalled writer is each kind in turn.
	for _, step := range []struct {
		name string
		run  func(ctx context.Context, budget *preparationStepBudget, operation func(context.Context) (struct{}, error)) (struct{}, error)
	}{
		{"blocking step", boundedBlockingPreparationStep[struct{}]},
		{"bounded step", boundedPreparationStep[struct{}]},
		// The step's own goroutine stops waiting when the step times out;
		// the blocking work it started must still hold the gate, as every
		// spawn_blocking inside Rust's track_blocking_work does.
		{"blocking work nested in a bounded step", func(ctx context.Context, budget *preparationStepBudget, operation func(context.Context) (struct{}, error)) (struct{}, error) {
			return boundedPreparationStep(ctx, budget, func(stepCtx context.Context) (struct{}, error) {
				type result struct{ err error }
				nested, err := core.SpawnBlockingIn(stepCtx, func() result {
					_, err := operation(stepCtx)
					return result{err}
				}).Join(stepCtx)
				if err != nil {
					return struct{}{}, err
				}
				return struct{}{}, nested.err
			})
		}},
	} {
		t.Run(step.name, func(t *testing.T) {
			exerciseTimedOutPreparationWriterRefusal(t, step.run)
		})
	}
}

// A failed in-place reload leaves the worker running, so a check stuck on a
// file system that does not answer must hold up neither the next reload nor a
// suspend, which joins the preparation gate.
func TestAWritableDirectoryThatDoesNotRespondReleasesThePreparation(t *testing.T) {
	gate := &preparationGate{}
	writer, refusal := tryAcquirePreparationWriter(gate, "in-place harness restart move-a")
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	answer := make(chan struct{})
	defer close(answer)
	err := preparationWriterTrack(context.Background(), writer, func(prepCtx context.Context) error {
		budget := newPreparationStepBudget(prepCtx, "writable-directories", 50*time.Millisecond)
		_, err := areDirectories(prepCtx, &budget, []string{"/stalled"}, func(string) (os.FileInfo, error) {
			<-answer
			return nil, os.ErrNotExist
		})
		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "/stalled") {
		t.Fatalf("error = %v", err)
	}
	writer.release()
	next, refusal := tryAcquirePreparationWriter(gate, "in-place harness restart move-b")
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	next.release()
	select {
	case <-gate.close():
	case <-time.After(ioTimeout):
		t.Fatal("a suspend waits for the stuck check")
	}
}

// A panic inside a bounded step runs on the step's goroutine. It must fail
// the step as Rust's catch_preparation_panic fails the preparation, not end
// the worker.
func TestAPanicInABoundedPreparationStepFailsTheStep(t *testing.T) {
	budget := newPreparationStepBudget(context.Background(), "login environment", time.Minute)
	_, err := boundedPreparationStep(context.Background(), &budget, func(context.Context) (struct{}, error) {
		panic("boom")
	})
	if err == nil || err.Error() != "harness preparation panicked: boom" {
		t.Fatalf("error = %v", err)
	}
}

func exerciseTimedOutPreparationWriterRefusal(
	t *testing.T,
	runStep func(ctx context.Context, budget *preparationStepBudget, operation func(context.Context) (struct{}, error)) (struct{}, error),
) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	profile := filepath.Join(root, "profile-setting")
	release := make(chan struct{})
	entered := make(chan string, 1)
	ctx := context.Background()
	first, refusal := tryAcquirePreparationWriter(relay.preparationWriter, "in-place harness restart move-a")
	if refusal != nil {
		t.Fatal(refusal.Message)
	}
	attempt := make(chan error, 1)
	go func() {
		attempt <- preparationWriterTrack(ctx, first, func(prepCtx context.Context) error {
			budget := newPreparationStepBudget(prepCtx, "profile", 200*time.Millisecond)
			_, err := runStep(prepCtx, &budget, func(context.Context) (struct{}, error) {
				setup, err := newGitSetup(filepath.Dir(profile))
				if err != nil {
					return struct{}{}, err
				}
				defer setup.remove()
				entered <- setup.path
				<-release
				return struct{}{}, os.WriteFile(profile, []byte("first"), 0o666)
			})
			return err
		})
	}()
	var abandoned string
	select {
	case err := <-attempt:
		t.Fatalf("writer did not start: %v", err)
	case abandoned = <-entered:
	}
	if err := <-attempt; err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("attempt error = %v", err)
	}
	first.release()
	if _, err := os.Stat(abandoned); err != nil {
		t.Fatalf("first writer still owns its files: %v", err)
	}

	var storeID string
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
		_ = guard.Handle(core.RelayRequestEnvelope{
			RequestID:       "hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move-bc", ExpectedStoreID: storeID},
		})
	})
	launch := launchConfig(root)
	prepareReloadLaunch(t, root, &launch)
	launch.Cwd = root
	endpoint, endpointErr := credentialEndpoint(&launch)
	credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr})
	commands := newCommandChannel(1)
	restart := func(requestID string) core.RelayResponseEnvelope {
		return restartHarnessInPlaceResponse(context.Background(), core.RelayRequestEnvelope{
			RequestID:       requestID,
			ProtocolVersion: 90,
			Request: core.RelayRequestRestartHarnessInPlace{
				OperationID: "move-bc", ExpectedStoreID: storeID, LaunchConfig: launch,
			},
		}, commands, relay, credentials, root, &sharedSubagents{}, nil)
	}
	refused := make(chan core.RelayResponseEnvelope, 1)
	go func() { refused <- restart("restart-b") }()
	var response core.RelayResponseEnvelope
	select {
	case response = <-refused:
	case <-time.After(5 * time.Second):
		t.Fatal("restart B must return while the first writer is still blocked")
	}
	failure, ok := response.Body.(core.RelayResponseBodyError)
	if !ok {
		t.Fatalf("expected a refusal while restart A holds the gate: %#v", response.Body)
	}
	if failure.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %v", failure.Error.Code)
	}
	if failure.Error.Retryable {
		t.Fatal("the refusal is retryable")
	}
	message := failure.Error.Message
	if !strings.Contains(message, "restart move-a is already in progress at profile") {
		t.Fatalf("message = %q", message)
	}
	_, started, found := strings.Cut(message, "(started ")
	timestamp, _, closed := strings.Cut(started, ")")
	if !found || !closed {
		t.Fatalf("message = %q", message)
	}
	if _, ok := core.ParseChronoRFC3339(timestamp); !ok {
		t.Fatalf("started %q is not RFC 3339", timestamp)
	}
	if !strings.Contains(message, "Retry after it finishes, or restart the worker or session") {
		t.Fatalf("message = %q", message)
	}
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		t.Fatalf("a refused restart sent %#v", command)
	default:
	}
	if _, err := os.Stat(abandoned); err != nil {
		t.Fatalf("the first writer's generation is gone: %v", err)
	}
	if _, err := os.Lstat(profile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the profile was written before the first writer was released: %v", err)
	}

	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		relay.preparationWriter.mu.Lock()
		held := relay.preparationWriter.activity != nil
		relay.preparationWriter.mu.Unlock()
		if !held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("finishing the first writer must release the gate")
		}
		runtime.Gosched()
	}
	if body, err := os.ReadFile(profile); err != nil || string(body) != "first" {
		t.Fatalf("profile = %q (%v)", body, err)
	}
	if _, err := os.Lstat(abandoned); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first writer must retire its generation: %v", err)
	}

	accepted := core.Spawn(func() struct{} {
		command := recvTest(commands.rx)
		reload, ok := command.(CommandRequestReloadLaunchConfig)
		if !ok {
			panic(fmt.Sprintf("expected restart C to reach the ACP runtime, got %#v", command))
		}
		if reload.OnRestart == nil {
			panic("restart C has no harness transition")
		}
		if _, err := applyHarnessReloadTransition(context.Background(), relay, &taskMonitors{}, reload.OnRestart); err != nil {
			panic(err)
		}
		reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
		if reload.Leases != nil {
			reload.Leases.Release()
		}
		return struct{}{}
	})
	response = restart("restart-c")
	if ok, isOk := response.Body.(core.RelayResponseBodyOk); !isOk || !reflect.DeepEqual(ok.Payload, core.RelayResponsePayload(core.RelayResponsePayloadHarnessRestartedInPlace{})) {
		t.Fatalf("response = %#v", response.Body)
	}
	if _, err := accepted.Join(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// changeWaitPass is the goroutine ID of the release watcher the running
// waitForChange started for its current pass (each pass starts one and joins
// it before the next), or "" when none runs, and whether waitForChange is
// parked in its select. A new watcher ID with the wait parked means the wait
// looked at its inputs again and found nothing to report.
func changeWaitPass() (watcher string, parked bool) {
	buffer := make([]byte, 1<<20)
	n := runtime.Stack(buffer, true)
	for n == len(buffer) {
		buffer = make([]byte, 2*len(buffer))
		n = runtime.Stack(buffer, true)
	}
	const wait = "github.com/BrokkAi/mjolnir/go/internal/worker.waitForChange("
	const created = "created by github.com/BrokkAi/mjolnir/go/internal/worker.waitForChange in goroutine "
	waitGoroutine := ""
	stacks := strings.Split(string(buffer[:n]), "\n\n")
	for _, stack := range stacks {
		header, _, _ := strings.Cut(stack, "\n")
		if strings.Contains(stack, wait) && !strings.Contains(stack, created) {
			id, _, _ := strings.Cut(strings.TrimPrefix(header, "goroutine "), " ")
			waitGoroutine = id
			parked = strings.Contains(header, "[select")
		}
	}
	if waitGoroutine == "" {
		return "", false
	}
	for _, stack := range stacks {
		header, _, _ := strings.Cut(stack, "\n")
		if strings.Contains(stack, created+waitGoroutine+"\n") || strings.HasSuffix(stack, created+waitGoroutine) {
			watcher, _, _ = strings.Cut(strings.TrimPrefix(header, "goroutine "), " ")
		}
	}
	return watcher, parked
}

func TestLiveSyncRefChangeSurvivesBetweenWaitsPerConnection(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	var state core.RelayOperationalState
	relay.Read(func(observer *DurableRelay) {
		state = observer.OperationalState()
	})
	state.HarnessPreparation = nil
	digest, err := core.RelayStateDigest(&state)
	if err != nil {
		t.Fatal(err)
	}
	feed := defaultSubagentFeed()
	ctx := context.Background()
	var guardian, firstConnection, secondConnection uint64
	relay.gitRefChanges.SendModify(func(generation *uint64) { *generation++ })
	gitRefsChanged := func(body core.RelayResponseBody) bool {
		t.Helper()
		ok, isOk := body.(core.RelayResponseBodyOk)
		if !isOk {
			t.Fatalf("expected an observed change, got %#v", body)
		}
		change, isChange := ok.Payload.(core.RelayResponsePayloadChangeObserved)
		if !isChange {
			t.Fatalf("expected an observed change, got %#v", body)
		}
		return change.GitRefsChanged
	}
	legacy, err := waitForChange(ctx, relay, nil, nil, &feed, &guardian, new(uint64), false, state.LatestOrdinal+1, &digest)
	if err != nil {
		t.Fatal(err)
	}
	if gitRefsChanged(legacy) {
		t.Fatalf("a controller that did not negotiate protocol 104 was told of a ref change: %#v", legacy)
	}
	for _, generation := range []*uint64{&firstConnection, &secondConnection} {
		reply, err := waitForChange(ctx, relay, nil, nil, &feed, &guardian, generation, true, state.LatestOrdinal, &digest)
		if err != nil {
			t.Fatal(err)
		}
		if !gitRefsChanged(reply) {
			t.Fatalf("a connection missed the ref change: %#v", reply)
		}
	}
	if firstConnection != 1 || secondConnection != 1 {
		t.Fatalf("generations %d and %d, want 1 and 1", firstConnection, secondConnection)
	}
	relay.gitRefChanges.SendModify(func(generation *uint64) { *generation++ })
	reply, err := waitForChange(ctx, relay, nil, nil, &feed, &guardian, &firstConnection, true, state.LatestOrdinal, &digest)
	if err != nil {
		t.Fatal(err)
	}
	if !gitRefsChanged(reply) {
		t.Fatalf("the first connection missed the second ref change: %#v", reply)
	}
	if firstConnection != 2 {
		t.Fatalf("first connection generation %d, want 2", firstConnection)
	}
}

func TestWaitForChangeSubscribesToLazilyStartedSubagents(t *testing.T) {
	root := t.TempDir()
	durable, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	preparation := async.NewWatchCell(preparationSnapshot{
		services: &preparedConnectionServices{
			commands: newCommandChannel(1),
			quiesce:  newQuiesceQueue(),
			reviewer: &reviewCapture{
				SessionID:             "session-1",
				Cwd:                   root,
				AdditionalDirectories: []string{},
				PrimaryRelay:          relay,
			},
		},
	})
	var state core.RelayOperationalState
	relay.Read(func(observer *DurableRelay) {
		state = observer.OperationalState()
	})
	state.HarnessPreparation = nil
	digest, err := core.RelayStateDigest(&state)
	if err != nil {
		t.Fatal(err)
	}
	feed := defaultSubagentFeed()
	// Acknowledge the durable queue's empty generation without starting a
	// listener, so publication alone does not complete this wait.
	empty, err := SubagentEndpointOpen(root)
	if err != nil {
		t.Fatal(err)
	}
	page, err := feed.Poll(empty, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := feed.Poll(empty, &page.Sequence); err != nil {
		t.Fatal(err)
	}
	if feed.HasUnpolled(empty) {
		t.Fatal("the empty generation is still unpolled")
	}
	guardianGeneration := uint64(0)
	gitRefGeneration := uint64(0)
	type waited struct {
		body core.RelayResponseBody
		err  error
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan waited, 1)
	go func() {
		body, err := waitForChange(ctx, relay, preparation, nil, &feed, &guardianGeneration, &gitRefGeneration, false, state.LatestOrdinal, &digest)
		result <- waited{body, err}
	}()
	var firstPass string
	awaitAbortCondition(t, "the change wait", func() bool {
		var parked bool
		firstPass, parked = changeWaitPass()
		return firstPass != "" && parked
	})
	select {
	case returned := <-result:
		t.Fatalf("wait returned before socket creation: %+v", returned)
	default:
	}
	owner := &sharedSubagents{}
	shutdown := &sharedSubagentsShutdownGuard{owner: owner}
	defer shutdown.Release()
	endpoint, err := owner.ensureServing(core.CurrentRuntime(), root, relay, core.HarnessKindAntigravity, nil, false, preparation)
	if err != nil {
		t.Fatal(err)
	}
	// Consume the publication without a queued request: the wait takes the
	// preparation change, adopts the new endpoint and waits again, which a
	// new pass (a new release watcher) parked in its select shows. Had the
	// publication alone ended the wait, the result would arrive instead.
	awaitAbortCondition(t, "the change wait to take the publication and wait again", func() bool {
		select {
		case returned := <-result:
			t.Fatalf("empty socket publication changed state: %+v", returned)
		default:
		}
		pass, parked := changeWaitPass()
		return pass != "" && pass != firstPass && parked
	})
	select {
	case returned := <-result:
		t.Fatalf("empty socket publication changed state: %+v", returned)
	default:
	}
	if _, err := endpoint.enqueue(core.SubagentToolRequest{
		RequestID:   "lazy-queue",
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionListAgents{},
	}); err != nil {
		t.Fatal(err)
	}
	var observed waited
	select {
	case observed = <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("new endpoint queue must wake the active wait promptly")
	}
	if observed.err != nil {
		t.Fatal(observed.err)
	}
	ok, isOk := observed.body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("%#v", observed.body)
	}
	change, isChange := ok.Payload.(core.RelayResponsePayloadChangeObserved)
	if !isChange || !change.SubagentQueueChanged {
		t.Fatalf("%#v", ok.Payload)
	}
}

// Hard-won: d796c7d91: in-place reload discarded the new MCP registration mode.
func TestRestartHarnessInPlaceLazilyStartsSubagentSocket(t *testing.T) {
	root := t.TempDir()
	durable, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	var storeID string
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
	})
	config := launchConfig(root)
	prepareReloadLaunch(t, root, &config)
	config.Cwd = root
	config.Harness = core.HarnessKindAntigravity
	config.Subagents = core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	config.ReviewTrigger = core.ReviewTriggerPush
	home := filepath.Join(root, "agy-home")
	config.Environment["MJ_ANTIGRAVITY_HOME"] = home
	config.Environment["MJ_SESSION_MESSAGE_MCP"] = "1"
	endpoint, endpointErr := credentialEndpoint(&config)
	credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint, err: endpointErr})
	request := func() core.RelayRequestEnvelope {
		return core.RelayRequestEnvelope{
			RequestID:       "restart",
			ProtocolVersion: 90,
			Request: core.RelayRequestRestartHarnessInPlace{
				OperationID: "move", ExpectedStoreID: storeID, LaunchConfig: config,
			},
		}
	}
	relay.Write(func(guard *DurableRelay) {
		_ = guard.Handle(core.RelayRequestEnvelope{
			RequestID:       "hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move", ExpectedStoreID: storeID},
		})
	})
	shared := &sharedSubagents{}
	shutdown := &sharedSubagentsShutdownGuard{owner: shared}
	defer shutdown.Release()
	commands := newCommandChannel(1)
	preparation := async.NewWatchCell(preparationSnapshot{
		state: core.HarnessPreparationStarted{},
		services: &preparedConnectionServices{
			commands: commands,
			quiesce:  newQuiesceQueue(),
			reviewer: &reviewCapture{
				SessionID:             "session-1",
				Cwd:                   root,
				AdditionalDirectories: []string{},
				PrimaryRelay:          relay,
			},
		},
	})
	// Private bridge resolution must fail before the lazy listener is bound.
	if err := os.WriteFile(filepath.Join(root, ".claude.json"), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	malformed := request()
	restart := malformed.Request.(core.RelayRequestRestartHarnessInPlace)
	restart.LaunchConfig.Harness = core.HarnessKindClaude
	restart.LaunchConfig.BridgeCommand = filepath.Join(root, "missing-reload-bridge")
	malformed.Request = restart
	response := restartHarnessInPlaceResponse(context.Background(), malformed, commands, relay, credentials, root, shared, preparation)
	failure, ok := response.Body.(core.RelayResponseBodyError)
	if !ok {
		t.Fatalf("expected malformed profile failure, got %#v", response.Body)
	}
	if failure.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %v", failure.Error.Code)
	}
	if !strings.Contains(failure.Error.Message, "prepare updated harness launch") {
		t.Fatalf("%+v", failure.Error)
	}
	socketPath := filepath.Join(root, SubagentSocket)
	if _, err := os.Lstat(socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket was bound: %v", err)
	}
	if shared.currentEndpoint() != nil {
		t.Fatal("the owner serves an endpoint")
	}
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		t.Fatalf("the failure sent %#v", command)
	default:
	}
	if err := os.WriteFile(filepath.Join(root, ".claude.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	closed := &sharedSubagents{}
	closed.stop()
	refused := restartHarnessInPlaceResponse(context.Background(), request(), commands, relay, credentials, root, closed, preparation)
	refusal, ok := refused.Body.(core.RelayResponseBodyError)
	if !ok {
		t.Fatalf("expected closed owner refusal, got %#v", refused.Body)
	}
	if refusal.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("code = %v", refusal.Error.Code)
	}
	if !strings.Contains(refusal.Error.Message, "worker is closing") {
		t.Fatalf("%+v", refusal.Error)
	}
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		t.Fatalf("the refusal sent %#v", command)
	default:
	}
	if _, err := os.Lstat(socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refusal bound the socket: %v", err)
	}
	acceptor := core.Spawn(func() (failure error) {
		command := recvTest(commands.rx)
		reload, ok := command.(CommandRequestReloadLaunchConfig)
		if !ok {
			return fmt.Errorf("expected reload, got %#v", command)
		}
		// Answer the reload on every path, as the sender Rust drops when its
		// acceptor panics does, so a failed check fails the restart instead
		// of leaving it waiting.
		defer func() {
			if failure != nil {
				reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: failure.Error()})
			} else {
				reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
			}
		}()
		if reload.Leases != nil {
			defer reload.Leases.Release()
		}
		socket := reload.SubagentMCPSocket
		switch {
		case socket == nil:
			return errors.New("the reload carries no sub-agent socket")
		case socket.ProfileRegistration:
			return errors.New("the reload kept profile registration")
		case socket.Role != core.SubagentMcpRoleParent:
			return fmt.Errorf("role = %v", socket.Role)
		case !socket.ReviewTools:
			return errors.New("the reload dropped the review tools")
		case reload.ManagedSubagent:
			return errors.New("the reload is a managed sub-agent")
		}
		return nil
	})
	changed := preparation.Changed()
	response = restartHarnessInPlaceResponse(context.Background(), request(), commands, relay, credentials, root, shared, preparation)
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("response = %#v", response)
	}
	if err, joinErr := acceptor.Join(context.Background()); joinErr != nil || err != nil {
		t.Fatal(joinErr, err)
	}
	// The test receiver does not apply the committed transition.
	if _, err := os.Lstat(socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket was bound before the reload committed: %v", err)
	}
	if shared.currentEndpoint() == nil {
		t.Fatal("the owner serves no endpoint")
	}
	if services := preparation.Borrow().services; services == nil || services.subagents == nil {
		t.Fatal("the preparation does not publish the started endpoint")
	}
	select {
	case <-changed:
	default:
		t.Fatal("the publication did not notify the preparation's readers")
	}
	shared.stop()
	if _, err := os.Lstat(socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stopping the owner left the socket: %v", err)
	}
}

func TestSubscriptionOnlyEndpointDoesNotExposeSubagentSocket(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	shared := &sharedSubagents{}
	endpoint, err := shared.ensureEndpoint(core.CurrentRuntime(), root, relay, nil, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, SubagentSocket)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a subscription-only endpoint bound the socket: %v", err)
	}
	changed := endpoint.generations().Changed()
	type outcome struct {
		result *core.SubagentToolResult
		err    error
	}
	pending := make(chan outcome, 1)
	caller := endpoint.clone()
	go func() {
		result, err := caller.execute(context.Background(), core.SubagentToolActionSubscribeGithub{Target: subscribeTarget("#42")})
		pending <- outcome{result, err}
	}()
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the queue")
	}
	requests, _ := endpoint.snapshot()
	if len(requests) != 1 {
		t.Fatalf("requests = %v", requests)
	}
	requestID := requests[0].RequestID
	if _, err := endpoint.claimRequests([]string{requestID}); err != nil {
		t.Fatal(err)
	}
	if _, err := endpoint.Complete(core.SubagentToolResult{
		RequestID:     requestID,
		CompletedAtMs: core.EpochMillis(),
		IsError:       false,
		Message:       "{}",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case done := <-pending:
		if done.err != nil || done.result.IsError {
			t.Fatalf("result = %+v, %v", done.result, done.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the subscription never completed")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a subscription bound the socket: %v", err)
	}
	same, err := shared.ensureServing(core.CurrentRuntime(), root, relay, core.HarnessKindClaude, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("serving did not bind the socket: %v", err)
	}
	first, firstResults := same.snapshot()
	second, secondResults := endpoint.snapshot()
	if !reflect.DeepEqual(first, second) || !reflect.DeepEqual(firstResults, secondResults) {
		t.Fatal("serving opened another endpoint")
	}
	if err := shared.closeSocket(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closing the socket left it: %v", err)
	}
	shared.stop()
}

// Hard-won: e2c147489: an in-place profile switch discarded Claude's agent and review tools.
func TestRestartHarnessInPlaceDoesNotOverwriteSupervisorSpecWhenRejected(t *testing.T) {
	root := t.TempDir()
	supervisorPath := filepath.Join(root, "acp-supervisor.json")
	launchPath := filepath.Join(root, "launch.json")
	if err := os.WriteFile(supervisorPath, []byte("original-supervisor-spec"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launchPath, []byte("original-launch-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	durable, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	var storeID string
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
	})

	// No hold active -> rejected without touching acp-supervisor.json or
	// credentials.
	launch := launchConfig(root)
	prepareReloadLaunch(t, root, &launch)
	launch.Cwd = root
	endpoint, endpointErr := credentialEndpoint(&launch)
	initialCredentials := credentialEndpointResult{endpoint: endpoint, err: endpointErr}
	shared := newSharedCredentials(initialCredentials)
	{
		var known *bool
		relay.Write(func(state *DurableRelay) {
			state.SetBackgroundWorkPolicy(BackgroundWorkPolicyAntigravityTasks)
			if err := state.retireHarnessProcessState(); err != nil {

				t.Fatal(err)
			}
			known = state.OperationalState().BackgroundWorkKnown
		})
		if known == nil || *known {
			t.Fatalf("background work known %v, want Some(false)", known)
		}
	}
	commands := newCommandChannel(4)
	restartOn := func(commands *commandChannel, id string, config core.WorkerLaunchConfig) core.RelayResponseEnvelope {
		return restartHarnessInPlaceResponse(context.Background(), core.RelayRequestEnvelope{
			RequestID:       id,
			ProtocolVersion: 90,
			Request: core.RelayRequestRestartHarnessInPlace{
				OperationID: "move-op-1", ExpectedStoreID: storeID, LaunchConfig: config,
			},
		}, commands, relay, shared, root, &sharedSubagents{}, nil)
	}
	restart := func(id string, config core.WorkerLaunchConfig) core.RelayResponseEnvelope {
		return restartOn(commands, id, config)
	}
	unchanged := func() {
		t.Helper()
		if body, _ := os.ReadFile(supervisorPath); string(body) != "original-supervisor-spec" {
			t.Fatalf("acp-supervisor.json = %q", body)
		}
		if body, _ := os.ReadFile(launchPath); string(body) != "original-launch-json" {
			t.Fatalf("launch.json = %q", body)
		}
		if !reflect.DeepEqual(shared.snapshot(), initialCredentials) {
			t.Fatal("the shared credentials changed")
		}
	}
	response := restart("r-restart-unheld", launch)
	if refused, ok := response.Body.(core.RelayResponseBodyError); !ok || refused.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("response = %#v", response.Body)
	}
	unchanged()
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		t.Fatalf("a refused restart sent %#v", command)
	default:
	}

	// Hold active, but ACP rejects the reload -> still does not overwrite
	// acp-supervisor.json.
	relay.Write(func(guard *DurableRelay) {
		guard.Handle(core.RelayRequestEnvelope{
			RequestID:       "r-hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move-op-1", ExpectedStoreID: storeID},
		})
	})
	rejector := core.Spawn(func() struct{} {
		if reload, ok := (recvTest(commands.rx)).(CommandRequestReloadLaunchConfig); ok {
			reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: "turn active"})
		}
		return struct{}{}
	})
	response = restart("r-restart-rejected", launch)
	if _, joinErr := rejector.Join(context.Background()); joinErr != nil {
		t.Fatal(joinErr)
	}
	if refused, ok := response.Body.(core.RelayResponseBodyError); !ok || refused.Error.Code != core.RelayErrorCodeInvalidState {
		t.Fatalf("response = %#v", response.Body)
	}
	unchanged()
	// When ACP accepts the reload, launch.json IS updated, harness_restarted
	// is marked, shared credentials switch to the restarted harness/home, and
	// the reloaded environment merges target_environment + MJ_KEEP_DIR while
	// excluding disallowed keys and preserving the raw launch.json payload.
	okCommands := newCommandChannel(4)
	destHome := filepath.Join(root, "profile")
	if err := os.MkdirAll(destHome, 0o755); err != nil {
		t.Fatal(err)
	}
	type reloadedLaunch struct {
		environment map[string]string
		supervisor  *ReloadSupervisorSpec
		delivered   bool
	}
	acceptor := core.Spawn(func() reloadedLaunch {
		reload, ok := (recvTest(okCommands.rx)).(CommandRequestReloadLaunchConfig)
		if !ok {
			return reloadedLaunch{}
		}
		if reload.OnRestart == nil {
			t.Error("the accepted reload has no harness transition")
		} else if _, err := applyHarnessReloadTransition(context.Background(), relay, &taskMonitors{}, reload.OnRestart); err != nil {
			t.Error(err)
		}
		// Read what the replacement Claude process will read, before
		// acknowledging its startup. A failed check fails the test; the
		// reload is still acknowledged so the restart under test returns.
		readJSON := func(name string) any {
			data, err := os.ReadFile(filepath.Join(destHome, name))
			if err != nil {
				t.Error(err)
				return nil
			}
			var value any
			if err := json.Unmarshal(data, &value); err != nil {
				t.Errorf("%s: %v", name, err)
				return nil
			}
			return value
		}
		at := func(value any, keys ...string) any {
			for _, key := range keys {
				object, _ := value.(map[string]any)
				value = object[key]
			}
			return value
		}
		config := readJSON(".claude.json")
		for _, server := range []string{"mj-agents", "mj-review"} {
			if command := at(config, "mcpServers", server, "command"); command != expectedTestWorker(root) {
				t.Errorf("%s command = %v", server, command)
			}
		}
		if alwaysLoad := at(config, "mcpServers", "mj-agents", "alwaysLoad"); alwaysLoad != true {
			t.Errorf("mj-agents alwaysLoad = %v", alwaysLoad)
		}
		settings := readJSON("settings.json")
		allow, isArray := at(settings, "permissions", "allow").([]any)
		if !isArray {
			t.Errorf("permissions.allow = %v", at(settings, "permissions", "allow"))
		}
		if !slices.Contains(allow, any("Bash(rg)")) {
			t.Errorf("allow lost the profile's own entry: %v", allow)
		}
		for _, tool := range []string{
			"mcp__mj-agents__send_message",
			"mcp__mj-agents__spawn_worker",
			"mcp__mj-review__request_review",
		} {
			if !slices.Contains(allow, any(tool)) {
				t.Errorf("missing %s", tool)
			}
		}
		reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
		return reloadedLaunch{environment: reload.Environment, supervisor: reload.SupervisorSpec, delivered: true}
	})
	destCredBytes := []byte(`{"claudeAiOauth":{"accessToken":"reloaded-tok"}}`)
	destMarker := core.HarnessAuthenticationMarker(core.HarnessKindClaude, destHome)
	if err := os.WriteFile(destMarker, destCredBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	updatedLaunch := launchConfig(destHome)
	updatedLaunch.WindowsWorkerStore = launch.WindowsWorkerStore
	updatedLaunch.TargetEnvironment = maps.Clone(launch.TargetEnvironment)
	updatedLaunch.BridgeCommand = launch.BridgeCommand
	updatedLaunch.Harness = core.HarnessKindClaude
	if err := json.Unmarshal([]byte(`{"mode":"mjolnir"}`), &updatedLaunch.Subagents); err != nil {
		t.Fatal(err)
	}
	updatedLaunch.ReviewTrigger = core.ReviewTriggerPush
	updatedLaunch.HarnessHome = destHome
	updatedLaunch.Environment = map[string]string{"CLAUDE_CONFIG_DIR": destHome}
	updatedLaunch.SessionID = "session-1"
	updatedLaunch.Cwd = root
	reloadedModel := "reloaded-model"
	updatedLaunch.InitialModel = &reloadedModel
	updatedLaunch.TargetEnvironment["MJ_TARGET_MARKER"] = "from-target"
	updatedLaunch.TargetEnvironment[core.FastinoKeyEnvironment] = "secret-fastino"
	updatedLaunch.TargetEnvironment[core.JevProviderEnvironment] = `{"provider":"openai","endpoint":"https://api.openai.com/v1/decisions","model":"gpt-6-luna","api_key":"secret-provider"}`
	updatedLaunch.ExcludedEnvironment = append(updatedLaunch.ExcludedEnvironment, "EXCLUDED_SECRET")
	updatedLaunch.Environment["EXCLUDED_SECRET"] = "must-strip"
	// Profile configurators now run after bridge retirement. Malformed
	// destination configuration is covered by staged post-commit failure.
	if err := os.WriteFile(filepath.Join(destHome, ".claude.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destHome, "settings.json"), []byte(`{"permissions":{"allow":["Bash(rg)"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	steering := true
	relay.Write(func(guard *DurableRelay) {
		guard.SetSteeringSupported(&steering)
	})
	okResponse := restartOn(okCommands, "r-restart-ok", updatedLaunch)
	if accepted, ok := okResponse.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("response = %#v", okResponse.Body)
	} else if _, ok := accepted.Payload.(core.RelayResponsePayloadHarnessRestartedInPlace); !ok {
		t.Fatalf("payload = %#v", accepted.Payload)
	}
	var known *bool
	relay.Write(func(guard *DurableRelay) {
		known = guard.OperationalState().BackgroundWorkKnown
	})
	if known != nil {
		t.Fatalf("background work known %v after the restart, want None", *known)
	}
	reloaded, joinErr := acceptor.Join(context.Background())
	if joinErr != nil {
		t.Fatal(joinErr)
	}
	if !reloaded.delivered {
		t.Fatal("ReloadLaunchConfig delivered")
	}
	refreshed := shared.snapshot()
	if refreshed.err != nil {
		t.Fatalf("reloaded credential endpoint: %v", refreshed.err)
	}
	if refreshed.endpoint.Harness != core.HarnessKindClaude || refreshed.endpoint.Home != destHome || refreshed.endpoint.Marker != destMarker {
		t.Fatalf("refreshed endpoint = %#v", refreshed.endpoint)
	}
	var loginIdentity *ClaudeLoginIdentity
	relay.Read(func(observed *DurableRelay) {
		loginIdentity = observed.loginIdentity
	})
	credState := credentialResponse(context.Background(), core.RelayRequestEnvelope{
		RequestID:       "r-cred-state",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestCredentialState{},
	}, shared.snapshot(), root, loginIdentity)
	if stated, ok := credState.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("credential state = %#v", credState.Body)
	} else if state, ok := stated.Payload.(core.RelayResponsePayloadCredentialState); !ok || !state.Present {
		t.Fatalf("credential state payload = %#v", stated.Payload)
	}
	var loginPath *string
	var steeringSupported *bool
	relay.Write(func(guard *DurableRelay) {
		loginPath = guard.authenticationLoginPath
		steeringSupported = guard.OperationalState().SteeringSupported
	})
	if loginPath == nil || *loginPath != destMarker {
		t.Fatalf("authentication login path = %v", loginPath)
	}
	if steeringSupported == nil || !*steeringSupported {
		t.Fatal("in-place restart into a private staged Claude home must preserve hook-backed steering")
	}
	if marker, ok := reloaded.environment["MJ_TARGET_MARKER"]; !ok || marker != "from-target" {
		t.Fatalf("reloaded MJ_TARGET_MARKER = %q, %v", marker, ok)
	}
	for _, name := range core.JevPrivateEnvironment {
		if _, ok := reloaded.environment[name]; ok {
			t.Fatalf("%s must be stripped from reloaded environment", name)
		}
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	keepSession := "session-1"
	expectedKeep, err := core.SnapshotKeepDir(canonicalRoot, &keepSession)
	if err != nil {
		t.Fatal(err)
	}
	if keep, ok := reloaded.environment[core.SessionKeepDirEnv]; !ok || keep != expectedKeep {
		t.Fatalf("reloaded %s = %q, want %q", core.SessionKeepDirEnv, keep, expectedKeep)
	}
	if reloaded.supervisor == nil {
		t.Fatal("supervisor spec sent")
	}
	spec := reloaded.supervisor.Spec
	if marker, ok := spec.Environment["MJ_TARGET_MARKER"]; !ok || marker != "from-target" {
		t.Fatalf("supervisor MJ_TARGET_MARKER = %q, %v", marker, ok)
	}
	if keep, ok := spec.Environment[core.SessionKeepDirEnv]; !ok || keep != expectedKeep {
		t.Fatalf("supervisor %s = %q, want %q", core.SessionKeepDirEnv, keep, expectedKeep)
	}
	if _, ok := spec.Environment["EXCLUDED_SECRET"]; ok {
		t.Fatal("excluded environment variable must be stripped from supervisor spec")
	}
	persistedBody, err := os.ReadFile(launchPath)
	if err != nil {
		t.Fatal(err)
	}
	var persisted core.WorkerLaunchConfig
	if err := json.Unmarshal(persistedBody, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.InitialModel == nil || *persisted.InitialModel != "reloaded-model" {
		t.Fatalf("persisted initial model = %v", persisted.InitialModel)
	}
	if _, ok := persisted.Environment["MJ_TARGET_MARKER"]; ok {
		t.Fatal("persisted launch.json must keep target_environment separate from environment")
	}
}

func TestInPlaceHarnessRestartGuardClearsReservationWhenCompleteFails(t *testing.T) {
	root := t.TempDir()
	durable, err := openRelay(t, root, "session-1", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	var storeID string
	var decision InPlaceHarnessRestartDecision
	var refusal *core.RelayProtocolError
	relay.Write(func(guard *DurableRelay) {
		storeID = *guard.OperationalState().StoreID
		guard.Handle(core.RelayRequestEnvelope{
			RequestID:       "r-hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         core.RelayRequestHoldInPlaceMoveDispatch{OperationID: "move-op-1", ExpectedStoreID: storeID},
		})
		decision, refusal = guard.admitInPlaceHarnessRestart("move-op-1", storeID)
	})
	if refusal != nil || decision != InPlaceHarnessRestartProceed {
		t.Fatalf("admission = %v %#v", decision, refusal)
	}
	restartGuard := &inPlaceHarnessRestartGuard{relay: relay, operationID: "move-op-1", expectedStoreID: "mismatched-store-id"}
	if restartGuard.complete() == nil {
		t.Fatal("completing against another store succeeded")
	}
	restartGuard.Close()
	// Close must have cleared the in-flight reservation so a retry can
	// proceed.
	relay.Write(func(guard *DurableRelay) {
		decision, refusal = guard.admitInPlaceHarnessRestart("move-op-1", storeID)
	})
	if refusal != nil || decision != InPlaceHarnessRestartProceed {
		t.Fatalf("retry admission = %v %#v", decision, refusal)
	}
}

// One drained queue at a time: the wake is taken only when every queue the
// armed incident depends on is collecting again, and the file is removed
// only after the wake is journaled.
func TestADaemonReturnWakeIsJournaledOnceWhenBothQueuesResume(t *testing.T) {
	temp := t.TempDir()
	durable, err := openRelay(t, temp, "return-wake", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	relay.Write(func(guard *DurableRelay) {
		_, err = guard.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := newPausedClock()
	presence := openDaemonPresenceOn(temp, 45*time.Second, clock)
	endpoint, err := SubagentEndpointOpen(temp)
	if err != nil {
		t.Fatal(err)
	}
	endpoint.presence = presence
	clock.advance(45 * time.Second)
	if seconds, unavailable := presence.checkOrArmQueueUnavailable("spawn_worker"); !unavailable || seconds != 45 {
		t.Fatalf("%d %v", seconds, unavailable)
	}
	presence.armBlockedTool("search_history", false, true)
	noticeFile := filepath.Join(temp, DaemonReturnNoticeFile)
	if _, err := os.Stat(noticeFile); err != nil {
		t.Fatal(err)
	}

	server, client := runtimeUnixStreamPair(t)
	wake := newDispatchWakeChannel()
	fatal := make(chan error, 1)
	runtime := defaultConnectionRuntime()
	runtime.subagents = endpoint
	runtime.presence = presence
	ctx, abort := context.WithCancel(context.Background())
	task := core.Spawn(func() error {
		return serveClientWithMemory(ctx, server, relay, wake,
			credentialEndpointResult{err: errors.New("no credentials")}, runtime, fatal)
	})
	reader := bufio.NewReader(client)

	runtimeUnixSend(t, client, "request", core.RelayRequestPollSubagentQueue{})
	if _, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadSubagentQueue); !ok {
		t.Fatal("a sub-agent queue page")
	}
	if _, err := os.Stat(noticeFile); err != nil {
		t.Fatalf("history is still owed a drain before the wake: %v", err)
	}
	select {
	case <-wake.receive():
		t.Fatal("no wake is due before history resumes")
	default:
	}

	runtimeUnixSend(t, client, "request", core.RelayRequestHistoryRequests{})
	if _, ok := runtimeUnixPayload(t, runtimeUnixReceive(t, reader, client)).(core.RelayResponsePayloadHistoryRequests); !ok {
		t.Fatal("history requests")
	}
	if _, err := os.Stat(noticeFile); err == nil {
		t.Fatal("the flushed incident is removed")
	}
	select {
	case <-wake.receive():
	default:
		t.Fatal("the dispatcher was poked")
	}
	// noticeFlushed runs only after DeliverAgentWake succeeds, so the
	// removed file also proves the wake was journaled.
	client.Close()
	abort()
	_, _ = task.Join(context.Background())
}

// waitForChangeConnection serves one connection with a default runtime and
// builds a change wait at the relay's current state.
func waitForChangeConnection(t *testing.T, name string) (*core.JoinHandle[error], *testStreamConn, core.RelayRequestEnvelope) {
	t.Helper()
	durable, err := openRelay(t, t.TempDir(), name, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	server, client := runtimeUnixStreamPair(t)
	wake := newDispatchWakeChannel()
	fatal := make(chan error, 1)
	task := core.Spawn(func() error {
		return serveClientWithMemory(context.Background(), server, relay, wake,
			credentialEndpointResult{err: errors.New("no credentials")}, defaultConnectionRuntime(), fatal)
	})
	var state core.RelayOperationalState
	relay.Read(func(observer *DurableRelay) {
		state = observer.OperationalState()
	})
	digest, err := core.RelayStateDigest(&state)
	if err != nil {
		t.Fatal(err)
	}
	return task, client, core.RelayRequestEnvelope{
		RequestID:       "wait",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestWaitForChange{
			AfterOrdinal: state.LatestOrdinal,
			StateDigest:  &digest,
		},
	}
}

// A controller that closes while its change wait is held must end the wait
// immediately, and the worker must not try to answer the closed connection.
// Before the EOF select, a wait held the socket for its whole ten-second
// bound after the peer was gone.
func TestWaitForChangeEndsCleanlyWhenTheControllerCloses(t *testing.T) {
	task, client, envelope := waitForChangeConnection(t, "wait-eof")
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
	// Let the worker consume the frame and reach the wait before the peer
	// disappears.
	time.Sleep(50 * time.Millisecond)
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(client).ReadString('\n')
	if err == nil || line != "" {
		t.Fatalf("a clean close must not write the wait response: %q %v", line, err)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("the wait did not end when the controller closed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	defer cancel()
	result, joinErr := task.Join(ctx)
	if joinErr != nil {
		t.Fatal(joinErr)
	}
	if result != nil {
		t.Fatal(result)
	}
}

// A peer that pipelines another request while a wait is held is a protocol
// error, not a second request to serve out of order.
func TestWaitForChangeRejectsAPipelinedRequest(t *testing.T) {
	task, client, envelope := waitForChangeConnection(t, "wait-pipelined")
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, '\n')
	next, err := json.Marshal(core.RelayRequestEnvelope{
		RequestID:       "next",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestStatus{},
	})
	if err != nil {
		t.Fatal(err)
	}
	body = append(append(body, next...), '\n')
	if _, err := client.Write(body); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result, joinErr := task.Join(ctx)
	if joinErr != nil {
		t.Fatal(joinErr)
	}
	if result == nil || !strings.Contains(result.Error(), "received a request before the wait_for_change response") {
		t.Fatalf("a pipelined request is a protocol error: %v", result)
	}
}

// The wake must never invite a blind retry of a call the daemon already
// claimed. Retryable refusals and unknown outcomes stay in separate
// sentences.
func TestDaemonReturnWakeSeparatesRetryableAndUnknownOutcomeTools(t *testing.T) {
	both := DaemonReturnNotice{
		IncidentID:          "incident",
		ArmedAtMs:           1,
		BlockedTools:        []string{"spawn_worker"},
		UnknownOutcomeTools: []string{"send_message"},
		NeedsSubagentQueue:  true,
		NeedsHistoryQueue:   false,
	}
	text := daemonReturnNoticeText(&both)
	if !strings.Contains(text, "returned no result and changed nothing") || !strings.Contains(text, "can now be retried") {
		t.Fatal(text)
	}
	if !strings.Contains(text, "claimed before collection stopped") || !strings.Contains(text, "outcome is unknown") ||
		!strings.Contains(text, "check state") || !strings.Contains(text, "list_agents") {
		t.Fatal(text)
	}
	if strings.Contains(text, "Retry any") {
		t.Fatal(text)
	}
	spawn, send := strings.Index(text, "spawn_worker"), strings.Index(text, "send_message")
	if spawn == -1 || send == -1 || spawn >= send {
		t.Fatalf("the retryable refusal is named before the unknown outcome: %s", text)
	}

	unknownOnly := both
	unknownOnly.BlockedTools = nil
	text = daemonReturnNoticeText(&unknownOnly)
	if !strings.Contains(text, "send_message") {
		t.Fatal(text)
	}
	if strings.Contains(text, "can now be retried") {
		t.Fatal(text)
	}
	if !strings.Contains(text, "before retrying a mutation") {
		t.Fatal(text)
	}
}

func TestControlSocketModeAndLongPathGuardCleanup(t *testing.T) {
	// The test changes the working directory, so it runs alone in a child
	// process of the test binary, as the Rust test runs current_exe.
	if _, inChild := quiesceChildModes(t, "TestControlSocketModeAndLongPathGuardCleanup",
		"MJ_SOCKET_GUARD_TEST_CHILD", "1"); !inChild {
		return
	}
	temp := t.TempDir()
	original, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(temp); err != nil {
		t.Fatal(err)
	}
	// Windows does not remove a process's working directory: leave it
	// before the temporary directory is removed (cleanups run last first).
	t.Cleanup(func() { _ = os.Chdir(original) })
	if err := os.WriteFile("control.sock", []byte("keep"), 0o666); err != nil {
		t.Fatal(err)
	}
	root := temp
	for len(root) < 200 {
		root = filepath.Join(root, "nested-directory-component")
	}
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(root, "control.sock")
	listener, guard, err := publishControlSocket(root, socket)
	if err != nil {
		t.Fatal(err)
	}
	requireOwnerOnly(t, socket, 0o600)
	// The listener and the guard are dropped in Rust's order.
	listener.Close()
	guard.Drop()
	if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket outlived its guard: %v", err)
	}
	if kept, err := os.ReadFile("control.sock"); err != nil || string(kept) != "keep" {
		t.Fatalf("the relative control.sock was touched: %q, %v", kept, err)
	}
}

func TestInitializeLaunchEnvironmentSessionOverridesTarget(t *testing.T) {
	root := t.TempDir()
	config := launchConfig(root)
	config.TargetEnvironment = map[string]string{"PATH": "target"}
	config.Environment = map[string]string{"PATH": "session"}
	initializeLaunchEnvironment(&config, root)
	var paths []string
	for key, value := range config.Environment {
		if strings.EqualFold(key, "PATH") {
			paths = append(paths, value)
		}
	}
	if len(paths) != 1 || paths[0] != "session" {
		t.Fatalf("PATH entries = %v", paths)
	}
}

func TestInitializeLaunchEnvironmentDecodesLegacySettings(t *testing.T) {
	tests := []struct {
		name  string
		json  string
		value string
	}{
		{
			name:  "environment only",
			json:  `{"session_id":"legacy","harness":"codex","bridge_command":"bridge","bridge_args":[],"environment":{"MISE_CONFIG_DIR":"/profile/config"},"cwd":".","execution_policy":true}`,
			value: "/profile/config",
		},
		{
			name:  "older merged target and environment",
			json:  `{"session_id":"legacy","harness":"codex","bridge_command":"bridge","bridge_args":[],"target_environment":{"MISE_CONFIG_DIR":"/target/config"},"environment":{"MISE_CONFIG_DIR":"/profile/config"},"cwd":".","execution_policy":true}`,
			value: "/profile/config",
		},
		{
			name:  "old profile clears target",
			json:  `{"session_id":"legacy","harness":"codex","bridge_command":"bridge","bridge_args":[],"target_environment":{"MISE_CONFIG_DIR":"/target/config"},"environment":{"MISE_CONFIG_DIR":""},"cwd":".","execution_policy":true}`,
			value: "",
		},
		{
			name:  "legacy merged empty values preserve explicit empty",
			json:  `{"session_id":"legacy","harness":"codex","bridge_command":"bridge","bridge_args":[],"target_environment":{"MISE_CONFIG_DIR":""},"environment":{"MISE_CONFIG_DIR":""},"cwd":".","execution_policy":true}`,
			value: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "launch.json")
			if err := os.WriteFile(path, []byte(test.json), 0o600); err != nil {
				t.Fatal(err)
			}
			config, err := core.WorkerLaunchConfigRead(path)
			if err != nil {
				t.Fatal(err)
			}
			initializeLaunchEnvironment(&config, t.TempDir())
			value, ok := core.LookupEnvironment(config.Environment, "MISE_CONFIG_DIR")
			if !ok || value != test.value {
				t.Fatalf("MISE_CONFIG_DIR = %q, present %t; want %q", value, ok, test.value)
			}
		})
	}
}
