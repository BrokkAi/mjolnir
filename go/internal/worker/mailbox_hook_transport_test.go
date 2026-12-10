// Port of the tests in mj-worker/src/mailbox_hook.rs.

package worker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type mailboxTestListener struct {
	listener *core.LocalListener
	guard    *core.SocketGuard
}

func (l *mailboxTestListener) Accept() (net.Conn, error) {
	p, err := l.listener.AcceptPending()
	if err != nil {
		return nil, err
	}
	return p.Finish()
}
func (l *mailboxTestListener) Close() error { err := l.listener.Close(); l.guard.Drop(); return err }
func (l *mailboxTestListener) SetDeadline(deadline time.Time) error {
	return l.listener.SetDeadline(deadline)
}
func mailboxListen(t *testing.T, socket string) *mailboxTestListener {
	t.Helper()
	listener, guard, err := core.BindOwnedLocalListener(socket)
	if err != nil {
		t.Fatal(err)
	}
	return &mailboxTestListener{listener, guard}
}

// mailboxHookServe answers one request per payload on listener, in order, as
// a worker's control socket would, and reports the first failure.
func mailboxHookServe(listener *mailboxTestListener, payloads ...core.RelayResponsePayload) <-chan error {
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			for _, payload := range payloads {
				if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					return err
				}
				stream, err := listener.Accept()
				if err != nil {
					return err
				}
				err = func() error {
					defer stream.Close()
					if err := stream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
						return err
					}
					line, err := bufio.NewReader(stream).ReadBytes('\n')
					if err != nil {
						return err
					}
					var request core.RelayRequestEnvelope
					if err := json.Unmarshal(line, &request); err != nil {
						return err
					}
					response, err := json.Marshal(core.RelayResponseEnvelope{
						RequestID:       request.RequestID,
						ProtocolVersion: request.ProtocolVersion,
						Body:            core.RelayResponseBodyOk{Payload: payload},
					})
					if err != nil {
						return err
					}
					_, err = stream.Write(append(response, '\n'))
					return err
				}()
				if err != nil {
					return err
				}
			}
			return nil
		}()
	}()
	return served
}

// mailboxHookTimingRecord is the one record the hook wrote beside socket.
func mailboxHookTimingRecord(t *testing.T, root string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "mailbox-hook-timing.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestMailboxHookTimingDeadlineAndJSONOutput(t *testing.T) {
	root := core.ShortTempDir(t)
	socket := filepath.Join(root, "control.sock")
	listener := mailboxListen(t, socket)
	defer listener.Close()
	served := mailboxHookServe(listener, core.RelayResponsePayloadMailboxDrained{})
	var output bytes.Buffer
	reader, writer := io.Pipe()
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(writer, `{"padding":"`+strings.Repeat("x", 70*1024)+`"}`)
		_ = writer.Close()
		written <- err
	}()
	if err := mailboxHookRun(socket, "PostToolBatch", HookOutputFormatStandard, reader, &output); err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if output.String() != "{}\n" {
		t.Fatalf("output = %q", output.String())
	}
	record := mailboxHookTimingRecord(t, root)
	if record["outcome"] != "empty" {
		t.Fatalf("outcome %v", record["outcome"])
	}
	if record["stdin_eof_us"].(float64) > record["total_us"].(float64) {
		t.Fatalf("stdin_eof_us %v after total_us %v", record["stdin_eof_us"], record["total_us"])
	}
	for _, name := range []string{"drain_connect_us", "drain_rpc_us", "stdout_flush_us"} {
		if _, ok := record[name].(float64); !ok {
			t.Fatalf("%s = %v", name, record[name])
		}
	}
	if record["ack_connect_us"] != nil {
		t.Fatalf("ack_connect_us = %v", record["ack_connect_us"])
	}
	if _, err := mailboxHookRemaining(time.Now().Add(-time.Second)); err == nil {
		t.Fatal("a deadline in the past has no time remaining")
	}
	if remaining, err := mailboxHookRemaining(time.Now().Add(time.Second)); err != nil || remaining > time.Second {
		t.Fatalf("remaining %v, %v", remaining, err)
	}
}

func TestMailboxHookTimingDeliveredAndAcknowledged(t *testing.T) {
	root := core.ShortTempDir(t)
	socket := filepath.Join(root, "control.sock")
	listener := mailboxListen(t, socket)
	defer listener.Close()
	lease, text := "lease", "message"
	served := mailboxHookServe(listener,
		core.RelayResponsePayloadMailboxDrained{LeaseID: &lease, Text: &text, Count: 1},
		core.RelayResponsePayloadMailboxAcknowledged{Acknowledged: true},
	)
	var output bytes.Buffer
	if err := mailboxHookRun(socket, "PostToolBatch", HookOutputFormatStandard, strings.NewReader("{}"), &output); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	var written map[string]any
	if err := json.Unmarshal(output.Bytes(), &written); err != nil {
		t.Fatal(err)
	}
	if got := written["hookSpecificOutput"].(map[string]any)["additionalContext"]; got != "message" {
		t.Fatalf("additionalContext = %v", got)
	}
	if _, present := written["total_us"]; present {
		t.Fatal("the timing record leaked into the hook's output")
	}
	record := mailboxHookTimingRecord(t, root)
	if record["outcome"] != "delivered" {
		t.Fatalf("outcome %v", record["outcome"])
	}
	if record["delivered_count"] != float64(1) {
		t.Fatalf("delivered_count %v", record["delivered_count"])
	}
	if record["leased"] != true {
		t.Fatalf("leased %v", record["leased"])
	}
	for _, name := range []string{"ack_connect_us", "ack_rpc_us"} {
		if _, ok := record[name].(float64); !ok {
			t.Fatalf("%s = %v", name, record[name])
		}
	}
}

func TestMailboxHookTimingTimeoutFailsOpen(t *testing.T) {
	root := core.ShortTempDir(t)
	socket := filepath.Join(root, "control.sock")
	listener := mailboxListen(t, socket)
	defer listener.Close()
	// The worker holds an incomplete frame until the hook times out.
	served := make(chan error, 1)
	release := make(chan struct{})
	go func() {
		served <- func() error {
			if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			stream, err := listener.Accept()
			if err != nil {
				return err
			}
			defer stream.Close()
			if err := stream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			if _, err := bufio.NewReader(stream).ReadString('\n'); err != nil {
				return err
			}
			if _, err := stream.Write([]byte(" ")); err != nil {
				return err
			}
			<-release
			return nil
		}()
	}()
	var output bytes.Buffer
	timeout := 5 * time.Second
	err := mailboxHookRunWithTimeout(socket, "PostToolBatch", HookOutputFormatStandard,
		strings.NewReader("{}"), &output, timeout)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if output.String() != "{}\n" {
		t.Fatalf("output = %q", output.String())
	}
	record := mailboxHookTimingRecord(t, root)
	if record["outcome"] != "timeout" {
		t.Fatalf("outcome %v", record["outcome"])
	}
	for _, name := range []string{"drain_connect_us", "drain_rpc_us"} {
		if _, ok := record[name].(float64); !ok {
			t.Fatalf("%s = %v", name, record[name])
		}
	}
	if record["total_us"].(float64) < float64(timeout.Microseconds()) {
		t.Fatalf("total_us %v below the timeout", record["total_us"])
	}
	if runtime.GOOS == "windows" {
		t.Run("authentication timeout", func(t *testing.T) {
			root := core.ShortTempDir(t)
			socket := filepath.Join(root, "control.sock")
			listener := mailboxListen(t, socket)
			defer listener.Close()
			if err := listener.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			served := make(chan error, 1)
			go func() {
				pending, err := listener.listener.AcceptPending()
				if err != nil {
					served <- err
					return
				}
				defer pending.Close()
				<-release
				served <- nil
			}()
			var output bytes.Buffer
			err := mailboxHookRunWithTimeout(socket, "PostToolBatch", HookOutputFormatStandard, strings.NewReader("{}"), &output, 5*time.Second)
			close(release)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			if output.String() != "{}\n" {
				t.Fatalf("output = %q", output.String())
			}
			record := mailboxHookTimingRecord(t, root)
			if record["outcome"] != "timeout" {
				t.Fatalf("outcome = %v", record["outcome"])
			}
			if record["drain_connect_us"] == nil || record["drain_rpc_us"] != nil {
				t.Fatalf("timing = %v", record)
			}
		})
	}
}

func TestMailboxHookSlowInputAndOutputDoNotConsumeRPCDeadlines(t *testing.T) {
	root := core.ShortTempDir(t)
	socket := filepath.Join(root, "control.sock")
	listener := mailboxListen(t, socket)
	defer listener.Close()
	lease, text := "lease", "message"
	payloads := []core.RelayResponsePayload{
		core.RelayResponsePayloadMailboxDrained{LeaseID: &lease, Text: &text, Count: 1},
		core.RelayResponsePayloadMailboxAcknowledged{Acknowledged: true},
	}
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			deadline := time.Now().Add(3 * time.Second)
			for _, payload := range payloads {
				if err := listener.SetDeadline(deadline); err != nil {
					return err
				}
				stream, err := listener.Accept()
				if err != nil {
					return err
				}
				err = func() error {
					defer stream.Close()
					if err := stream.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
						return err
					}
					line, err := bufio.NewReader(stream).ReadBytes('\n')
					if err != nil {
						return err
					}
					var request core.RelayRequestEnvelope
					if err := json.Unmarshal(line, &request); err != nil {
						return err
					}
					if _, drain := request.Request.(core.RelayRequestDrainMailbox); drain {
						time.Sleep(20 * time.Millisecond)
					}
					response, err := json.Marshal(core.RelayResponseEnvelope{
						RequestID:       request.RequestID,
						ProtocolVersion: request.ProtocolVersion,
						Body:            core.RelayResponseBodyOk{Payload: payload},
					})
					if err != nil {
						return err
					}
					_, err = stream.Write(append(response, '\n'))
					return err
				}()
				if err != nil {
					return err
				}
			}
			return nil
		}()
	}()
	output := &slowOutput{}
	if err := mailboxHookRunWithTimeout(socket, "PostToolBatch", HookOutputFormatStandard,
		&slowInput{input: strings.NewReader("{}")}, output, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	var written map[string]any
	if err := json.Unmarshal(output.written.Bytes(), &written); err != nil {
		t.Fatal(err)
	}
	if got := written["hookSpecificOutput"].(map[string]any)["additionalContext"]; got != "message" {
		t.Fatalf("additionalContext = %v", got)
	}
	record := mailboxHookTimingRecord(t, root)
	if record["outcome"] != "delivered" {
		t.Fatalf("outcome %v", record["outcome"])
	}
	if _, ok := record["ack_rpc_us"].(float64); !ok {
		t.Fatalf("ack_rpc_us = %v", record["ack_rpc_us"])
	}
}

// slowInput holds back its first read for longer than the hook's timeout.
type slowInput struct {
	input   io.Reader
	delayed bool
}

func (s *slowInput) Read(buffer []byte) (int, error) {
	if !s.delayed {
		s.delayed = true
		time.Sleep(550 * time.Millisecond)
	}
	return s.input.Read(buffer)
}

// slowOutput takes longer than the hook's timeout to finish writing. Rust's
// SlowOutput sleeps in flush; Go's hook writes and has no separate flush.
type slowOutput struct{ written bytes.Buffer }

func (s *slowOutput) Write(buffer []byte) (int, error) {
	n, err := s.written.Write(buffer)
	time.Sleep(550 * time.Millisecond)
	return n, err
}

// Hard-won: eab4bed08: macOS inherited nonblocking mode on the fake Stop socket.
func TestMailboxHookAntigravityStopObservesMainConversationAndStaysPassive(t *testing.T) {
	socket := filepath.Join(core.ShortTempDir(t), "control.sock")
	listener := mailboxListen(t, socket)
	unix := listener
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			if err := unix.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			stream, err := unix.Accept()
			if err != nil {
				return errors.New("no Stop request arrived")
			}
			defer stream.Close()
			// macOS accepted sockets inherit the listener's nonblocking mode
			// in Rust's std; Go's net package always drives them through its
			// poller, so a read deadline is all the stream needs.
			if err := stream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			line, err := bufio.NewReader(stream).ReadBytes('\n')
			if err != nil {
				return err
			}
			var envelope core.RelayRequestEnvelope
			if err := json.Unmarshal(line, &envelope); err != nil {
				return err
			}
			stop, ok := envelope.Request.(core.RelayRequestAntigravityStop)
			if !ok || stop.ConversationID == nil || *stop.ConversationID != "main" ||
				stop.FullyIdle == nil || *stop.FullyIdle ||
				stop.TerminationReason == nil || *stop.TerminationReason != "USER_CANCELED" {
				return errors.New("unexpected Stop request: " + strings.TrimSpace(string(line)))
			}
			response, err := json.Marshal(core.RelayResponseEnvelope{
				RequestID:       envelope.RequestID,
				ProtocolVersion: envelope.ProtocolVersion,
				Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAntigravityStopObserved{}},
			})
			if err != nil {
				return err
			}
			_, err = stream.Write(append(response, '\n'))
			return err
		}()
	}()

	var output bytes.Buffer
	if err := mailboxHookRun(socket, "Stop", HookOutputFormatAntigravity,
		strings.NewReader(`{"conversationId":"main","fullyIdle":false,"terminationReason":"USER_CANCELED"}`), &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != "{}\n" {
		t.Fatalf("output = %q", output.String())
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}

	// A sub-agent's Stop never reaches the worker.
	output.Reset()
	if err := mailboxHookRun(socket, "Stop", HookOutputFormatAntigravity,
		strings.NewReader(`{"conversationId":"main","fullyIdle":true,"agent_id":"subagent"}`), &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != "{}\n" {
		t.Fatalf("output = %q", output.String())
	}
	if err := unix.SetDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	if stream, err := unix.Accept(); err == nil {
		stream.Close()
		t.Fatal("a sub-agent Stop reached the worker")
	} else if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}

	// With no worker listening the hook stays passive.
	listener.Close()
	output.Reset()
	if err := mailboxHookRun(socket, "Stop", HookOutputFormatAntigravity,
		strings.NewReader(`{"conversationId":"main","fullyIdle":false}`), &output); err != nil {
		t.Fatal(err)
	}
	if output.String() != "{}\n" {
		t.Fatalf("output = %q", output.String())
	}
}
