// Port of mj-worker/src/mailbox_hook.rs.

// Harness-hook client for draining the worker-owned session mailbox.

package worker

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// MailboxHookRequest is mailbox_hook::request: let a harness retain leased
// input before acknowledging it. It reads one mailbox drain or
// acknowledgement request from stdin and writes the worker's answer to
// stdout, reusing the same framed IPC, request deadline, and long Unix socket
// path handling as hooks.
func MailboxHookRequest(socket string) error {
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	request, err := core.UnmarshalRelayRequestJSON(input)
	if err != nil {
		return err
	}
	switch request.(type) {
	case core.RelayRequestDrainMailbox, core.RelayRequestAckMailbox:
	default:
		return errors.New("expected a mailbox drain or acknowledgement")
	}
	payload, err := mailboxHookSendRequest(socket, request, time.Now().Add(mailboxHookTimeout()), new(*int64), new(*int64))
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	value, err := jsonvalue.Parse(encoded)
	if err != nil {
		return err
	}
	return mailboxHookWriteOutput(os.Stdout, value)
}

// HookOutputFormat is the output format expected by the calling harness's
// hook contract.
type HookOutputFormat int

const (
	HookOutputFormatStandard HookOutputFormat = iota
	HookOutputFormatAntigravity
)

// MailboxHookRun is mailbox_hook::run: consume one harness hook request,
// write its response, then acknowledge the relay lease. Relay unavailability
// is deliberately fail-open: an unacked lease returns to the mailbox after
// its timeout or a worker restart.
func MailboxHookRun(socket string, hookEvent string) error {
	return MailboxHookRunWithFormat(socket, hookEvent, HookOutputFormatStandard)
}

// MailboxHookRunWithFormat consumes one harness hook request using the
// specified hook output format.
func MailboxHookRunWithFormat(socket string, hookEvent string, format HookOutputFormat) error {
	return mailboxHookRun(socket, hookEvent, format, os.Stdin, os.Stdout)
}

func mailboxHookRun(socket string, hookEvent string, format HookOutputFormat, stdin io.Reader, stdout io.Writer) error {
	return mailboxHookRunWithTimeout(socket, hookEvent, format, stdin, stdout, mailboxHookTimeout())
}

func mailboxHookTimeout() time.Duration {
	return time.Duration(core.MailboxHookRequestTimeoutSecs) * time.Second
}

// mailboxHookTiming is one hook run's timing record, appended as a JSON line
// to the worker root's mailbox-hook-timing.jsonl when the run ends. Rust's
// HookTiming: the unset spans are null.
type mailboxHookTiming struct {
	TsMs           int64  `json:"ts_ms"`
	HookEvent      string `json:"hook_event"`
	Format         string `json:"format"`
	Outcome        string `json:"outcome"`
	DeliveredCount int    `json:"delivered_count"`
	Leased         bool   `json:"leased"`
	StdinEofUs     *int64 `json:"stdin_eof_us"`
	DrainConnectUs *int64 `json:"drain_connect_us"`
	DrainRPCUs     *int64 `json:"drain_rpc_us"`
	StdoutFlushUs  *int64 `json:"stdout_flush_us"`
	AckConnectUs   *int64 `json:"ack_connect_us"`
	AckRPCUs       *int64 `json:"ack_rpc_us"`
	TotalUs        int64  `json:"total_us"`

	start  time.Time
	socket string
}

// finish is Rust's `Drop for HookTiming`: it stamps the total and appends the
// record, best effort and never to stdout or stderr. The file rotates to
// `.1` past 1 MiB.
func (t *mailboxHookTiming) finish() {
	t.TotalUs = time.Since(t.start).Microseconds()
	root, ok := workerRuntimePathParent(t.socket)
	if !ok {
		return
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return
	}
	path := filepath.Join(root, "mailbox-hook-timing.jsonl")
	if info, err := os.Stat(path); err == nil && info.Size() > 1024*1024 {
		_ = os.Rename(path, filepath.Join(root, "mailbox-hook-timing.jsonl.1"))
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer file.Close() //nolint:errcheck // best-effort timing record; the hook must not print, as the write error is dropped too
	line, err := core.SerdeJSON(t)
	if err != nil {
		return
	}
	_, _ = file.Write(append(line, '\n'))
}

// mailboxHookMicros is a span in whole microseconds, Rust's
// `as_micros()`.
func mailboxHookMicros(since time.Time) *int64 {
	micros := time.Since(since).Microseconds()
	return &micros
}

// mailboxHookRemaining is the time left to deadline; a deadline that has
// passed is an error.
func mailboxHookRemaining(deadline time.Time) (time.Duration, error) {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0, errors.New("mailbox hook deadline timed out")
	}
	return remaining, nil
}

// mailboxHookDeadlineStream enforces what is left of a deadline on every
// read and write, so a frame that arrives or leaves in fragments cannot
// outlast it (Rust's DeadlineStream).
type mailboxHookDeadlineStream struct {
	conn     net.Conn
	deadline time.Time
}

// armReadTimeout arms the read deadline with what is left. macOS XNU
// refuses to arm a socket timeout (setsockopt returns EINVAL) once the peer
// has closed, even while reply bytes remain buffered; the read then returns
// them, or EOF, at once, so that refusal is not an error. Go arms its
// deadline in the runtime poller, where that refusal cannot happen, but the
// stream keeps Rust's tolerance for the same state.
func (s mailboxHookDeadlineStream) armReadTimeout() error {
	remaining, err := mailboxHookRemaining(s.deadline)
	if err != nil {
		return err
	}
	if err := s.conn.SetReadDeadline(time.Now().Add(remaining)); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

// armWriteTimeout is armReadTimeout for the write deadline.
func (s mailboxHookDeadlineStream) armWriteTimeout() error {
	remaining, err := mailboxHookRemaining(s.deadline)
	if err != nil {
		return err
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(remaining)); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

func (s mailboxHookDeadlineStream) Read(buffer []byte) (int, error) {
	if err := s.armReadTimeout(); err != nil {
		return 0, err
	}
	return s.conn.Read(buffer)
}

func (s mailboxHookDeadlineStream) Write(buffer []byte) (int, error) {
	if err := s.armWriteTimeout(); err != nil {
		return 0, err
	}
	return s.conn.Write(buffer)
}

// mailboxHookTimedEmpty writes the empty answer with a diagnostic, timing
// the write.
func mailboxHookTimedEmpty(stdout io.Writer, message string, timing *mailboxHookTiming) error {
	start := time.Now()
	err := mailboxHookWriteEmptyWithDiagnostic(stdout, message)
	timing.StdoutFlushUs = mailboxHookMicros(start)
	return err
}

// mailboxHookTimedOutput writes output, timing the write.
func mailboxHookTimedOutput(stdout io.Writer, value any, timing *mailboxHookTiming) error {
	start := time.Now()
	err := mailboxHookWriteOutput(stdout, value)
	timing.StdoutFlushUs = mailboxHookMicros(start)
	return err
}

// mailboxHookIsTimeout is Rust's `is_timeout`: a timed-out or would-block
// I/O error anywhere in the chain, or the deadline's own error.
func mailboxHookIsTimeout(err error) bool {
	var network net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.ETIMEDOUT) ||
		(errors.As(err, &network) && network.Timeout()) ||
		strings.Contains(err.Error(), "deadline timed out")
}

func mailboxHookRunWithTimeout(socket string, hookEvent string, format HookOutputFormat, stdin io.Reader, stdout io.Writer, timeout time.Duration) error {
	start := time.Now()
	timing := &mailboxHookTiming{
		TsMs:      core.EpochMillis(),
		HookEvent: hookEvent,
		Format:    "standard",
		Outcome:   "error",
		start:     start,
		socket:    socket,
	}
	if format == HookOutputFormatAntigravity {
		timing.Format = "antigravity"
	}
	defer timing.finish()
	input, err := io.ReadAll(stdin)
	if err != nil {
		return mailboxHookTimedEmpty(stdout, fmt.Sprintf("could not consume hook input: %s", core.IOErrorDisplay(err)), timing)
	}
	// Input that is not a hook object reads as a hook without an agent: only
	// a read failure is a reason not to drain.
	var hookInput mailboxHookInput
	if json.Unmarshal(input, &hookInput) != nil {
		hookInput = mailboxHookInput{}
	}
	timing.StdinEofUs = mailboxHookMicros(start)
	if isSubagentHookInput(&hookInput) {
		timing.Outcome = "skipped_subagent"
		return mailboxHookTimedOutput(stdout, jsonvalue.Object{}, timing)
	}

	if format == HookOutputFormatAntigravity && hookEvent == "Stop" {
		payload, err := mailboxHookSendRequest(socket, core.RelayRequestAntigravityStop{
			ConversationID:    hookInput.ConversationID,
			FullyIdle:         hookInput.FullyIdle,
			TerminationReason: hookInput.TerminationReason,
		}, time.Now().Add(timeout), &timing.DrainConnectUs, &timing.DrainRPCUs)
		switch {
		case err != nil:
			timing.Outcome = "error"
			if mailboxHookIsTimeout(err) {
				timing.Outcome = "timeout"
			}
			return mailboxHookTimedEmpty(stdout, fmt.Sprintf("could not observe Stop: %v", err), timing)
		default:
			if _, observed := payload.(core.RelayResponsePayloadAntigravityStopObserved); observed {
				timing.Outcome = "stop_observed"
				return mailboxHookTimedOutput(stdout, jsonvalue.Object{}, timing)
			}
			return mailboxHookTimedEmpty(stdout, fmt.Sprintf("worker refused Stop: %s", mailboxHookPayloadDebug(payload)), timing)
		}
	}

	var conversationID *string
	var initialNumSteps *int64
	if format == HookOutputFormatAntigravity {
		conversationID, initialNumSteps = hookInput.ConversationID, hookInput.InitialNumSteps
	}

	text, count, leaseID, err := mailboxHookDrain(socket, hookEvent, conversationID, initialNumSteps, time.Now().Add(timeout), &timing.DrainConnectUs, &timing.DrainRPCUs)
	switch {
	case err != nil:
		timing.Outcome = "error"
		if mailboxHookIsTimeout(err) {
			timing.Outcome = "timeout"
		}
		flush := time.Now()
		result := mailboxHookWriteEmptyWithDiagnostic(stdout, fmt.Sprintf("could not drain mailbox: %v", err))
		timing.StdoutFlushUs = mailboxHookMicros(flush)
		return result
	case text != nil && count > 0 && leaseID != nil:
		output := jsonvalue.Object{
			{Key: "hookSpecificOutput", Value: jsonvalue.Object{
				{Key: "hookEventName", Value: hookEvent},
				{Key: "additionalContext", Value: *text},
			}},
		}
		if format == HookOutputFormatAntigravity {
			output = jsonvalue.Object{
				{Key: "injectSteps", Value: []any{
					jsonvalue.Object{
						{Key: "systemMessage", Value: jsonvalue.Object{
							{Key: "systemMessage", Value: *text},
						}},
					},
				}},
			}
		}
		timing.DeliveredCount = count
		timing.Leased = true
		timing.Outcome = "delivered"
		if err := mailboxHookTimedOutput(stdout, output, timing); err != nil {
			return err
		}
		if err := mailboxHookAcknowledge(socket, *leaseID, time.Now().Add(timeout), &timing.AckConnectUs, &timing.AckRPCUs); err != nil {
			timing.Outcome = "ack_error"
			if mailboxHookIsTimeout(err) {
				timing.Outcome = "ack_timeout"
			}
			core.DiagnosticStderr("Mjolnir mailbox hook: could not acknowledge delivered events: %v", err)
		}
		return nil
	case text == nil && count == 0 && leaseID == nil:
		timing.Outcome = "empty"
		return mailboxHookTimedOutput(stdout, jsonvalue.Object{}, timing)
	default:
		return mailboxHookTimedEmpty(stdout, "worker returned an incomplete mailbox lease", timing)
	}
}

// mailboxHookInput is the part of a harness hook's input the mailbox hook
// reads.
type mailboxHookInput struct {
	AgentID           *string `json:"agent_id"`
	ConversationID    *string `json:"conversationId"`
	InitialNumSteps   *int64  `json:"initialNumSteps"`
	FullyIdle         *bool   `json:"fullyIdle"`
	TerminationReason *string `json:"terminationReason"`
}

// isSubagentHookInput reports whether the hook fired inside a sub-agent,
// which must not drain the parent's mailbox.
func isSubagentHookInput(input *mailboxHookInput) bool {
	return input.AgentID != nil && *input.AgentID != ""
}

// mailboxHookDrain leases the pending mailbox text for hookEvent: the text,
// the event count and the lease id, each absent when there is nothing.
func mailboxHookDrain(socket string, hookEvent string, conversationID *string, initialNumSteps *int64, deadline time.Time, connectUs, rpcUs **int64) (text *string, count int, leaseID *string, err error) {
	if hookEvent != "PostToolUse" && hookEvent != "PostToolBatch" {
		return nil, 0, nil, errors.New("unsupported mailbox hook event")
	}
	payload, err := mailboxHookSendRequest(socket, core.RelayRequestDrainMailbox{
		HookEvent:       hookEvent,
		ConversationID:  conversationID,
		InitialNumSteps: initialNumSteps,
	}, deadline, connectUs, rpcUs)
	if err != nil {
		return nil, 0, nil, err
	}
	drained, ok := payload.(core.RelayResponsePayloadMailboxDrained)
	if !ok {
		return nil, 0, nil, fmt.Errorf("worker refused mailbox hook request: %s", mailboxHookPayloadDebug(payload))
	}
	return drained.Text, drained.Count, drained.LeaseID, nil
}

func mailboxHookAcknowledge(socket string, leaseID string, deadline time.Time, connectUs, rpcUs **int64) error {
	payload, err := mailboxHookSendRequest(socket, core.RelayRequestAckMailbox{LeaseID: leaseID}, deadline, connectUs, rpcUs)
	if err != nil {
		return err
	}
	acknowledged, ok := payload.(core.RelayResponsePayloadMailboxAcknowledged)
	switch {
	case ok && acknowledged.Acknowledged:
		return nil
	case ok:
		return errors.New("worker no longer holds the mailbox lease; it may be delivered again")
	}
	return fmt.Errorf("worker refused mailbox acknowledgement: %s", mailboxHookPayloadDebug(payload))
}

// mailboxHookSendRequest sends one relay request over the worker's control
// socket and returns its payload, all within deadline. The connect and the
// request-and-reply round trip are timed into connectUs and rpcUs.
func mailboxHookSendRequest(socket string, request core.RelayRequest, deadline time.Time, connectUs, rpcUs **int64) (core.RelayResponsePayload, error) {
	if !workerIntegrationRegistrationsReady() {
		return nil, errors.New("mailbox integration is not yet available on Windows workers")
	}
	requestID, err := core.NewSessionID()
	if err != nil {
		return nil, err
	}
	if _, err := mailboxHookRemaining(deadline); err != nil {
		return nil, err
	}
	connect := time.Now()
	// The shared connect helper is blocking; its elapsed time is recorded here.
	stream, err := core.ConnectLocalStreamDeadline(socket, deadline)
	*connectUs = mailboxHookMicros(connect)
	if err != nil {
		return nil, fmt.Errorf("connect to worker control socket %s: %w", socket, err)
	}
	defer stream.Close()
	rpc := time.Now()
	payload, err := func() (core.RelayResponsePayload, error) {
		limited := mailboxHookDeadlineStream{conn: stream, deadline: deadline}
		// Both timeouts are armed right after connect(), before the request
		// is sent.
		if err := limited.armWriteTimeout(); err != nil {
			return nil, err
		}
		if err := limited.armReadTimeout(); err != nil {
			return nil, err
		}
		envelope, err := json.Marshal(core.RelayRequestEnvelope{
			RequestID:       requestID,
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         request,
		})
		if err != nil {
			return nil, err
		}
		if _, err := limited.Write(append(envelope, '\n')); err != nil {
			return nil, err
		}

		var line []byte
		read, complete, err := core.ReadBoundedLine(bufio.NewReader(limited), &line, core.MaxFrameBytes)
		if err != nil {
			return nil, err
		}
		if read == 0 {
			return nil, errors.New("worker closed the mailbox hook connection")
		}
		if !complete {
			return nil, errors.New("worker returned an incomplete mailbox hook frame")
		}
		var response core.RelayResponseEnvelope
		if err := json.Unmarshal(line, &response); err != nil {
			return nil, err
		}
		if response.RequestID != requestID {
			return nil, errors.New("mailbox hook reply identity mismatch")
		}
		if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk {
			return ok.Payload, nil
		}
		return nil, fmt.Errorf("worker refused mailbox hook request: %s", mailboxHookBodyDebug(response.Body))
	}()
	*rpcUs = mailboxHookMicros(rpc)
	return payload, err
}

func mailboxHookWriteOutput(stdout io.Writer, value any) error {
	output, err := jsonvalue.Marshal(value)
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(output, '\n'))
	return err
}

func mailboxHookWriteEmptyWithDiagnostic(stdout io.Writer, message string) error {
	core.DiagnosticStderr("Mjolnir mailbox hook: %s", message)
	return mailboxHookWriteOutput(stdout, jsonvalue.Object{})
}

// mailboxHookBodyDebug renders a relay response body as Rust's `{:?}` shows
// it, for the refusals the mailbox hook client reports.
func mailboxHookBodyDebug(body core.RelayResponseBody) string {
	switch body := body.(type) {
	case core.RelayResponseBodyError:
		detail := "None"
		if body.Error.Detail != nil {
			detail = fmt.Sprintf("Some(%+v)", body.Error.Detail)
		}
		return fmt.Sprintf("Error { error: RelayProtocolError { code: %s, message: %s, retryable: %t, detail: %s } }",
			relayCommandKindDebug(core.RelayCommandKind(body.Error.Code)), mailboxHookDebugString(body.Error.Message), body.Error.Retryable, detail)
	case core.RelayResponseBodyOk:
		return fmt.Sprintf("Ok { payload: %s }", mailboxHookPayloadDebug(body.Payload))
	}
	return fmt.Sprintf("%+v", body)
}

// mailboxHookPayloadDebug names a payload as Rust's `{:?}` does, with its
// fields in Go's form.
func mailboxHookPayloadDebug(payload core.RelayResponsePayload) string {
	name := fmt.Sprintf("%T", payload)
	name = name[strings.LastIndexByte(name, '.')+1:]
	name = strings.TrimPrefix(name, "RelayResponsePayload")
	return name + " " + fmt.Sprintf("%+v", payload)
}

// mailboxHookDebugString is a string as Rust's `{:?}` shows it.
func mailboxHookDebugString(text string) string {
	var quoted strings.Builder
	quoted.WriteByte('"')
	for _, r := range text {
		switch r {
		case '"':
			quoted.WriteString(`\"`)
		case '\\':
			quoted.WriteString(`\\`)
		case '\n':
			quoted.WriteString(`\n`)
		case '\r':
			quoted.WriteString(`\r`)
		case '\t':
			quoted.WriteString(`\t`)
		case 0:
			quoted.WriteString(`\0`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&quoted, `\u{%x}`, r)
			} else {
				quoted.WriteRune(r)
			}
		}
	}
	quoted.WriteByte('"')
	return quoted.String()
}
