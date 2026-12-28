// Port of the tests of mj-worker-mcp/src/mcp_stdio.rs (`cfg(all(test, unix))`).

package workermcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// mcpHangGuard is only a guard against a hang, never a deadline a result is
// judged by, so it can be as generous as a loaded machine needs.
const mcpHangGuard = 120 * time.Second

// mcpSharedWriter collects everything the server writes, so a test can read
// it after Serve has consumed the writer.
type mcpSharedWriter struct {
	mu     sync.Mutex
	buffer []byte
}

func (w *mcpSharedWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buffer = append(w.buffer, data...)
	return len(data), nil
}

// serveASlowCall serves one request with a fixed number of progress ticks,
// independent of scheduler delays, and returns everything the server wrote.
func serveASlowCall(t *testing.T, request string, interval time.Duration, ticks uint64) []map[string]any {
	t.Helper()
	output := &mcpSharedWriter{}
	err := Serve(strings.NewReader(request+"\n"), output, MCPServer{
		Name: "test",
		Tools: []any{jsonvalue.Object{
			{Key: "name", Value: "slow"},
			{Key: "inputSchema", Value: jsonvalue.Object{{Key: "type", Value: "object"}}},
		}},
		ProgressInterval: interval,
		Call: func(_ any, _ bool, progress *Progress) (any, bool, error) {
			total := uint64(60)
			for tick := range ticks {
				time.Sleep(progress.Interval())
				progress.Notify(tick, &total, "still working")
			}
			return jsonvalue.Object{{Key: "done", Value: true}}, false, nil
		},
	})
	if err != nil {
		t.Fatalf("the server serves the request: %v", err)
	}
	return mcpWrittenLines(t, output)
}

func mcpWrittenLines(t *testing.T, output *mcpSharedWriter) []map[string]any {
	t.Helper()
	output.mu.Lock()
	defer output.mu.Unlock()
	var lines []map[string]any
	for _, line := range strings.Split(string(output.buffer), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(line), &value); err != nil {
			t.Fatalf("each line is one JSON message: %v", err)
		}
		lines = append(lines, value)
	}
	return lines
}

// mcpField follows path through decoded JSON objects.
func mcpField(value any, path ...string) any {
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

// Hard-won: da95decb: long sub-agent waits exceeded the MCP client silence limit without progress.
func TestACallWithAProgressTokenGetsProgressLinesBeforeItsResponse(t *testing.T) {
	lines := serveASlowCall(t,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow","arguments":{},"_meta":{"progressToken":"tok-7"}}}`,
		20*time.Millisecond, 3)
	var notifications []map[string]any
	for _, line := range lines {
		if line["method"] == "notifications/progress" {
			notifications = append(notifications, line)
		}
	}
	if len(notifications) < 2 {
		t.Fatalf("a slow call must report more than once: %v", lines)
	}
	if mcpField(notifications[0], "params", "progressToken") != "tok-7" ||
		mcpField(notifications[0], "params", "total") != 60.0 ||
		mcpField(notifications[0], "params", "message") != "still working" {
		t.Fatalf("%v", notifications[0])
	}
	if mcpField(lines[len(lines)-1], "result", "structuredContent", "done") != true {
		t.Fatalf("the response must come last: %v", lines)
	}
}

func TestACallWithoutAProgressTokenIsAnsweredWithNoNotifications(t *testing.T) {
	lines := serveASlowCall(t,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow","arguments":{}}}`,
		20*time.Millisecond, 3)
	for _, line := range lines {
		if line["method"] != nil {
			t.Fatalf("a client that asked for no progress must be sent none: %v", lines)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("%v", lines)
	}
}

// mcpFakeWorker accepts one connection, reads the request line, then runs
// answer on the stream and holds it open until the client goes away.
func mcpFakeWorker(t *testing.T, socket string, answer func(net.Conn)) {
	t.Helper()
	listener := listenLocal(t, socket)
	t.Cleanup(func() { listener.Close() })
	go func() {
		stream, err := listener.Accept()
		if err != nil {
			return
		}
		defer stream.Close()
		reader := bufio.NewReader(stream)
		if _, err := reader.ReadString('\n'); err != nil {
			return
		}
		answer(stream)
		// Holds the stream until the client hangs up; that read's result carries nothing.
		_, _ = stream.Read(make([]byte, 1))
	}()
}

// Hard-won: ff3d662a: a lost worker reply after daemon restart left MCP calls blocked forever.
func TestSocketRequestReportsAMissingReplyWithinTheTimeout(t *testing.T) {
	socket := filepath.Join(core.ShortTempDir(t), "worker.sock")
	// The worker never replies. It reports the event that proves the timeout
	// fired instead of racing a wall clock: the client hung up, having been
	// sent nothing.
	hungUp := make(chan bool, 1)
	mcpFakeWorker(t, socket, func(stream net.Conn) {
		read, err := stream.Read(make([]byte, 1))
		hungUp <- read == 0 && errors.Is(err, io.EOF)
	})

	reply, err := SocketRequest[any](socket, jsonvalue.Object{{Key: "ping", Value: true}}, "test", 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	// A nil reply comes only from the read-timeout arm; a closed socket or an
	// unreadable reply is an error instead.
	if reply != nil {
		t.Fatalf("reply = %v", *reply)
	}
	select {
	case ended := <-hungUp:
		if !ended {
			t.Fatal("the call must drop the connection once the reply timeout passes")
		}
	case <-time.After(mcpHangGuard):
		t.Fatal("the call must drop the connection once the reply timeout passes")
	}
}

func TestSocketRequestReportsAClosedSocketAsAnError(t *testing.T) {
	socket := filepath.Join(core.ShortTempDir(t), "worker.sock")
	listener := listenLocal(t, socket)
	defer listener.Close()
	go func() {
		stream, err := listener.Accept()
		if err != nil {
			return
		}
		// Waits for the request; the client's result below shows whether it arrived.
		_, _ = bufio.NewReader(stream).ReadString('\n')
		// Drop without answering.
		stream.Close()
	}()

	_, err := SocketRequest[any](socket, jsonvalue.Object{{Key: "ping", Value: true}}, "test", 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "closed without a reply") {
		t.Fatalf("error = %v", err)
	}
}

// Claude Code rejects a whole reply whose structured content is not an object,
// and its agent then takes the call for failed.
func TestOnlyAnObjectIsSentAsStructuredContent(t *testing.T) {
	for _, check := range []struct {
		result     any
		text       string
		structured any
	}{
		{"Recorded. It keeps running.", "Recorded. It keeps running.", nil},
		{"{not JSON", "{not JSON", nil},
		{[]any{"one"}, "[\n  \"one\"\n]", nil},
		{jsonvalue.Object{{Key: "done", Value: true}}, "{\n  \"done\": true\n}", map[string]any{"done": true}},
	} {
		output := &mcpSharedWriter{}
		if err := Serve(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":{}}}`+"\n"), output, MCPServer{
			Name:  "test",
			Tools: []any{jsonvalue.Object{{Key: "name", Value: "tool"}, {Key: "inputSchema", Value: jsonvalue.Object{{Key: "type", Value: "object"}}}}},
			Call:  func(any, bool, *Progress) (any, bool, error) { return check.result, false, nil },
		}); err != nil {
			t.Fatal(err)
		}
		lines := mcpWrittenLines(t, output)
		reply, _ := mcpField(lines[len(lines)-1], "result").(map[string]any)
		structured, sent := reply["structuredContent"]
		content, _ := reply["content"].([]any)
		if len(content) != 1 || mcpField(content[0], "text") != check.text || sent != (check.structured != nil) || !reflect.DeepEqual(structured, check.structured) {
			t.Errorf("%v is sent as %v", check.result, reply)
		}
	}
}

func TestSubagentCancellationReachesTheRightCall(t *testing.T) {
	const input = `{"id":1,"method":"tools/call"}
{"method":"notifications/cancelled","params":{"requestId":1}}
`
	// Hold the input open until the notification cancels both phases.
	reader, writer := io.Pipe()
	defer reader.Close()
	err := Serve(io.MultiReader(strings.NewReader(input), reader), io.Discard, MCPServer{
		Call: func(_ any, _ bool, progress *Progress) (any, bool, error) {
			defer writer.Close()
			for _, done := range []<-chan struct{}{progress.ctx.Done(), progress.retryCtx.Done()} {
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("call did not receive cancellation")
				}
			}
			return nil, false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSocketRequestUntilStalledSetup(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stream, peer := net.Pipe()
				defer peer.Close()
				release := make(chan struct{})
				started := make(chan struct{})
				deadline := time.Now().Add(time.Second)
				result := make(chan error, 1)
				go func() {
					_, err := socketRequestUntil[any](ctx, "socket", nil, "test", deadline, func(string, time.Time) (net.Conn, error) {
						close(started)
						<-release
						return stream, nil
					})
					result <- err
				}()
				<-started
				if want == context.Canceled {
					cancel()
				} else {
					time.Sleep(time.Until(deadline))
				}
				synctest.Wait()
				select {
				case err := <-result:
					var unsent requestNotSentError
					if !errors.As(err, &unsent) || !errors.Is(err, want) {
						t.Errorf("got %T %v, want requestNotSentError wrapping %v", err, err, want)
					}
				default:
					t.Error("still waiting for setup")
				}
				close(release)
				synctest.Wait()
				if err := peer.SetReadDeadline(time.Now()); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					t.Fatal(err)
				}
				if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
					t.Errorf("late connection left open: read returned %v", err)
				}
			})
		})
	}
}

func TestSocketRequestTimeoutPolicies(t *testing.T) {
	for _, policy := range []string{"per operation", "absolute"} {
		t.Run(policy, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const timeout = time.Second
				start := time.Now()
				var wg sync.WaitGroup
				defer wg.Wait()
				connect := func(_ string, by time.Time) (net.Conn, error) {
					if policy == "per operation" && by.Sub(start) != ConnectTimeout {
						t.Errorf("connect budget = %v, want %v", by.Sub(start), ConnectTimeout)
					}
					time.Sleep(400 * time.Millisecond)
					client, server := net.Pipe()
					wg.Go(func() {
						defer server.Close()
						if _, err := bufio.NewReader(server).ReadString('\n'); err != nil {
							t.Errorf("read request: %v", err)
							return
						}
						for _, part := range []string{"tr", "ue\n"} {
							time.Sleep(800 * time.Millisecond)
							if _, err := io.WriteString(server, part); err != nil {
								if policy != "absolute" || !errors.Is(err, io.ErrClosedPipe) {
									t.Errorf("write reply: %v", err)
								}
								return
							}
						}
					})
					return client, nil
				}
				if policy == "absolute" {
					reply, err := socketRequestUntil[bool](context.Background(), "socket", nil, "test", start.Add(timeout), connect)
					if reply != nil || err != nil || time.Since(start) != timeout {
						t.Fatalf("expected timeout after %v, got %v, %v after %v", timeout, reply, err, time.Since(start))
					}
					return
				}
				reply, err := socketRequestWithTimeout[bool]("socket", nil, "test", timeout, connect)
				if err != nil || reply == nil || !*reply {
					t.Fatalf("expected true, got %v, %v after %v", reply, err, time.Since(start))
				}
			})
		})
	}
}
