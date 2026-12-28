// Port of the test-only helpers of mj-worker/src/acp/drive.rs, and the
// shared fixtures of the drive tests (plan_tests.rs, claude_result_tests.rs,
// session_directories_tests.rs): tokio's in-memory duplex stream, a default
// launch, and a probe that plays the agent's side of one ACP connection.

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// drive runs one bridge's protocol over transport. Tests own their
// connection registry here; production holds it through process teardown.
func drive(ctx context.Context, transport ByteStreams, spec LaunchSpec, requests *commandChannel, events *runtimeEventQueue, opened *Shared[*OpenedSession], replacingPreviousBridge bool) (SessionRestart, error) {
	var firstReplacedUnusedNativeSessionID *string
	var pendingReloadAck *reloadAck
	mcodeStaleTurnRestarted := false
	return driveBridge(ctx, transport, spec, requests, events, opened, BridgeSessionOpen{
		replacingPreviousBridge:            replacingPreviousBridge,
		replaceUnusedCodexThread:           shouldReplaceUnusedCodexThread(&spec),
		firstReplacedUnusedNativeSessionID: &firstReplacedUnusedNativeSessionID,
		pendingReloadAck:                   &pendingReloadAck,
		mcodeStaleTurnRestarted:            &mcodeStaleTurnRestarted,
	})
}

func driveBridge(ctx context.Context, transport ByteStreams, spec LaunchSpec, requests *commandChannel, events *runtimeEventQueue, opened *Shared[*OpenedSession], sessionOpen BridgeSessionOpen) (SessionRestart, error) {
	guardian := guardianForLaunch(&spec, nil)
	terminals, err := NewTerminalRegistry(RuntimeEventSenderFrom(events))
	if err != nil {
		return nil, err
	}
	restart, err := driveWithTerminals(ctx, transport, spec, requests.rx, RuntimeEventSenderFrom(events), opened, sessionOpen,
		BridgeOwned{terminals: terminals, guardian: guardian}, nil)
	if guardian != nil {
		guardian.shutdown(context.WithoutCancel(ctx))
	}
	return restart, err
}

// acpDrivePipe is one direction of an in-memory duplex stream: a buffer of
// at most capacity bytes, whose writer waits for room and whose reader waits
// for data.
type acpDrivePipe struct {
	mu           sync.Mutex
	changed      *sync.Cond
	buffer       []byte
	capacity     int
	writerClosed bool
	readerClosed bool
	held         bool
}

func newACPDrivePipe(capacity int) *acpDrivePipe {
	pipe := &acpDrivePipe{capacity: capacity}
	pipe.changed = sync.NewCond(&pipe.mu)
	return pipe
}

func (p *acpDrivePipe) read(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for (len(p.buffer) == 0 || p.held) && !p.writerClosed && !p.readerClosed {
		p.changed.Wait()
	}
	if p.readerClosed {
		return 0, io.ErrClosedPipe
	}
	if len(p.buffer) == 0 {
		return 0, io.EOF
	}
	n := copy(data, p.buffer)
	p.buffer = p.buffer[n:]
	p.changed.Broadcast()
	return n, nil
}

func (p *acpDrivePipe) write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	written := 0
	for written < len(data) {
		for len(p.buffer) >= p.capacity && !p.readerClosed && !p.writerClosed {
			p.changed.Wait()
		}
		if p.readerClosed || p.writerClosed {
			return written, io.ErrClosedPipe
		}
		room := min(p.capacity-len(p.buffer), len(data)-written)
		p.buffer = append(p.buffer, data[written:written+room]...)
		written += room
		p.changed.Broadcast()
	}
	return written, nil
}

// hold stops the reader from taking data until it is released, as a process
// that stops reading its stdin does; the writer then fills the buffer and waits.
func (p *acpDrivePipe) hold(held bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held = held
	p.changed.Broadcast()
}

// full reports whether the buffer has no room left.
func (p *acpDrivePipe) full() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.buffer) >= p.capacity
}

func (p *acpDrivePipe) closeWriter() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writerClosed = true
	p.changed.Broadcast()
}

func (p *acpDrivePipe) closeReader() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readerClosed = true
	p.changed.Broadcast()
}

// acpDriveStream is one end of tokio::io::duplex: it reads what the other
// end writes. Closing it closes both directions, as dropping a DuplexStream
// does.
type acpDriveStream struct {
	in  *acpDrivePipe
	out *acpDrivePipe
}

func (s *acpDriveStream) Read(data []byte) (int, error)  { return s.in.read(data) }
func (s *acpDriveStream) Write(data []byte) (int, error) { return s.out.write(data) }
func (s *acpDriveStream) Close() error {
	s.in.closeReader()
	s.out.closeWriter()
	return nil
}

// readHalf and writeHalf are tokio::io::split's halves: closing one closes
// only its own direction.
func (s *acpDriveStream) readHalf() io.ReadCloser   { return acpDriveReadHalf{s} }
func (s *acpDriveStream) writeHalf() io.WriteCloser { return acpDriveWriteHalf{s} }

type acpDriveReadHalf struct{ stream *acpDriveStream }

func (h acpDriveReadHalf) Read(data []byte) (int, error) { return h.stream.in.read(data) }
func (h acpDriveReadHalf) Close() error {
	h.stream.in.closeReader()
	return nil
}

type acpDriveWriteHalf struct{ stream *acpDriveStream }

func (h acpDriveWriteHalf) Write(data []byte) (int, error) { return h.stream.out.write(data) }
func (h acpDriveWriteHalf) Close() error {
	h.stream.out.closeWriter()
	return nil
}

// acpDriveDuplex is tokio::io::duplex(capacity).
func acpDriveDuplex(capacity int) (*acpDriveStream, *acpDriveStream) {
	forward, backward := newACPDrivePipe(capacity), newACPDrivePipe(capacity)
	return &acpDriveStream{in: backward, out: forward}, &acpDriveStream{in: forward, out: backward}
}

// clientTransport is the client side of a duplex as the runtime's
// transport.
func (s *acpDriveStream) clientTransport() ByteStreams {
	return NewByteStreams(s.writeHalf(), s.readHalf())
}

// acpDriveSpec is the LaunchSpec the drive tests start from: a native
// subagent policy, no memory, no relay owner, classification off and no
// stall bound but the one from the environment.
func acpDriveSpec(command string, harness core.HarnessKind, policy core.ExecutionPolicy, cwd string) LaunchSpec {
	return LaunchSpec{
		LoginIdentity:         &ClaudeLoginIdentity{},
		OperatorAway:          &OperatorAway{},
		GoalRecovery:          NewShared(core.GoalRecoveryContext{}),
		Command:               command,
		Args:                  []string{},
		Environment:           map[string]string{},
		Cwd:                   cwd,
		AdditionalDirectories: []string{},
		SubagentPolicy:        core.SubagentPolicy{Mode: core.SubagentPolicyNative},
		NativeSessionHistory:  NativeSessionHistoryLoadBeforeReplace,
		AcceptedConfig:        NewShared(core.AcceptedSessionConfig{}),
		Harness:               harness,
		ExecutionPolicy:       policy,
		ACPActivity:           core.NewAcpActivityClock(),
		StepClock:             &core.StepClock{},
		ToolsInFlight:         &core.ToolsInFlight{},
		TurnContext:           &transcript.TurnContext{},
		Verdict:               VerdictSourceDisabled{},
	}
}

// acpProbe plays the agent's side of one ACP connection the runtime drives,
// in the test's hands: a real ACP transport with no fake behind it.
type acpProbe struct {
	t            *testing.T
	operatorAway *OperatorAway
	input        chan string
	inputClosed  chan struct{}
	output       io.WriteCloser
	agentStream  *acpDriveStream
	commands     *commandChannel
	eventQueue   *runtimeEventQueue
	events       *async.MpscReceiver[core.RuntimeEvent]
	driverDone   chan acpProbeOutcome
	cancel       context.CancelFunc
}

type acpProbeOutcome struct {
	restart SessionRestart
	err     error
}

// startACPProbe drives spec over a duplex of capacity bytes and returns the
// probe holding the agent's side.
func startACPProbe(t *testing.T, spec LaunchSpec, capacity int) *acpProbe {
	t.Helper()
	client, agent := acpDriveDuplex(capacity)
	ctx, cancel := context.WithCancel(context.Background())
	probe := &acpProbe{
		t:            t,
		operatorAway: spec.OperatorAway,
		input:        make(chan string, 1024),
		inputClosed:  make(chan struct{}),
		output:       agent.writeHalf(),
		agentStream:  agent,
		commands:     newCommandChannel(16),
		eventQueue:   newRuntimeEventQueue(128),
		driverDone:   make(chan acpProbeOutcome, 1),
		cancel:       cancel,
	}
	probe.events = probe.eventQueue.rx
	go func() {
		defer close(probe.inputClosed)
		lines := bufio.NewReaderSize(agent.readHalf(), 64*1024)
		for {
			line, err := lines.ReadString('\n')
			if line != "" {
				probe.input <- strings.TrimRight(line, "\r\n")
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		restart, err := drive(ctx, client.clientTransport(), spec, probe.commands, probe.eventQueue, NewShared[*OpenedSession](nil), false)
		probe.driverDone <- acpProbeOutcome{restart: restart, err: err}
	}()
	// Rust's Drop aborts the driver.
	t.Cleanup(func() {
		cancel()
		agent.Close()
	})
	return probe
}

// message is the next frame the runtime sent, decoded.
func (p *acpProbe) message() map[string]any {
	p.t.Helper()
	select {
	case line := <-p.input:
		return p.decodeMessage(line)
	case <-p.inputClosed:
		select {
		case line := <-p.input:
			return p.decodeMessage(line)
		default:
		}
		p.t.Fatal("ACP closed unexpectedly")
	case <-time.After(5 * time.Second):
		p.t.Fatal("ACP message timed out")
	}
	return nil
}

// decodeMessage decodes one frame, keeping numbers as their JSON text so a
// request id is answered exactly as it was sent.
func (p *acpProbe) decodeMessage(line string) map[string]any {
	p.t.Helper()
	decoder := json.NewDecoder(strings.NewReader(line))
	decoder.UseNumber()
	var message map[string]any
	if err := decoder.Decode(&message); err != nil {
		p.t.Fatalf("decode ACP message %q: %v", line, err)
	}
	return message
}

// noMessage asserts nothing reaches the agent for a moment.
func (p *acpProbe) noMessage(wait time.Duration) {
	p.t.Helper()
	select {
	case line := <-p.input:
		p.t.Fatalf("unexpected ACP message to the agent: %s", line)
	case <-time.After(wait):
	}
}

func (p *acpProbe) send(message any) {
	p.t.Helper()
	encoded, err := jsonvalue.Marshal(message)
	if err != nil {
		p.t.Fatalf("encode %v: %v", message, err)
	}
	if _, err := p.output.Write(append(encoded, '\n')); err != nil {
		p.t.Fatalf("write to the runtime: %v", err)
	}
}

func (p *acpProbe) result(request map[string]any, result any) {
	p.t.Helper()
	p.send(map[string]any{"jsonrpc": "2.0", "id": request["id"], "result": result})
}

// refuse answers a mode request the way Claude Code refuses Auto.
func (p *acpProbe) refuse(request map[string]any) {
	p.t.Helper()
	p.send(map[string]any{"jsonrpc": "2.0", "id": request["id"], "error": map[string]any{
		"code": -32603, "message": "Internal error",
		"data": map[string]any{"details": "Cannot set permission mode: this bridge refuses it"},
	}})
}

func (p *acpProbe) event() core.RuntimeEvent {
	p.t.Helper()
	select {
	case <-p.events.Ready():
		event, _, _ := p.events.TryRecv()
		return event
	case <-time.After(5 * time.Second):
		p.t.Fatal("runtime event timed out")
	}
	return nil
}

// command sends the runtime a command.
func (p *acpProbe) command(request CommandRequest) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.commands.Send(ctx, request); err != nil {
		p.t.Fatal("the runtime takes no commands")
	}
}

// resolve answers elicitation id and returns the runtime's verdict on the
// answer.
func (p *acpProbe) resolve(id string, response core.ElicitationResponse) error {
	p.t.Helper()
	resolved := make(chan error, 1)
	p.command(CommandRequestResolveElicitation{ElicitationID: id, Response: response, Resolved: resolved})
	select {
	case outcome := <-resolved:
		return outcome
	case <-time.After(5 * time.Second):
		p.t.Fatal("the elicitation answer was not resolved")
	}
	return nil
}

// opened waits until the runtime's command loop takes commands, which it
// does only once the open has published every startup event. It consumes
// no event. Rust's tests run on a current-thread runtime, where the open
// resumes after the agent's last startup reply before the handler for the
// agent's next message runs; Go runs both at once, so without this barrier
// a startup event such as SessionStarted can land between the events of
// the agent's next request.
func (p *acpProbe) opened() {
	p.t.Helper()
	if p.resolve("startup-barrier", core.ElicitationResponse{Action: core.ElicitationResponseCancel}) == nil {
		p.t.Fatal("the startup barrier must not answer a pending form")
	}
}

// noFinish drains events for a moment and requires that no prompt
// finishes.
func (p *acpProbe) noFinish(wait time.Duration) {
	p.t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case <-p.events.Ready():
			event, _, _ := p.events.TryRecv()
			if _, finished := event.(core.RuntimeEventPromptFinished); finished {
				p.t.Fatalf("no prompt may finish yet: %#v", event)
			}
		case <-deadline:
			return
		}
	}
}

// outcome waits for the runtime to stop and returns what it stopped with.
func (p *acpProbe) outcome() (SessionRestart, error) {
	p.t.Helper()
	select {
	case outcome := <-p.driverDone:
		return outcome.restart, outcome.err
	case <-time.After(5 * time.Second):
		p.t.Fatal("the runtime did not stop")
	}
	return nil, nil
}

// jsonString is a decoded JSON member as a string, empty when it is not
// one.
func jsonString(value any) string {
	text, _ := value.(string)
	return text
}

// jsonAt is the member under keys, through nested decoded objects.
func jsonAt(value any, keys ...string) any {
	for _, key := range keys {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

// decodeJSONValue decodes text as a generic JSON value (Rust's
// serde_json::Value as the tests read it).
func decodeJSONValue(t *testing.T, text []byte) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(text, &value); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	return value
}

// jsonEqual compares two generic JSON values as serde_json's Value equality
// does: object members by key, whatever their order.
func jsonEqual(a, b any) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false
	}
	var x, y any
	if json.Unmarshal(left, &x) != nil || json.Unmarshal(right, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// textPrompt is a prompt of one text block.
func textPrompt(text string) []schema.ContentBlock {
	return []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}}
}

// capturedFrameInput is a bridge's stdout whose reader has already taken the
// last frame the bridge wrote but has not yet returned it: the first Read
// waits for deliver and then returns the frame, whatever closed meanwhile.
// Later reads fail once the input is closed.
type capturedFrameInput struct {
	frame   []byte
	deliver chan struct{}
	closed  chan struct{}
	once    sync.Once
	taken   bool
}

func (c *capturedFrameInput) Read(data []byte) (int, error) {
	if !c.taken {
		<-c.deliver
		c.taken = true
		return copy(data, c.frame), nil
	}
	<-c.closed
	return 0, io.ErrClosedPipe
}

func (c *capturedFrameInput) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// A notification the dead bridge sent before it ended is queued before the
// driver returns, so before the worker reports the bridge retired and
// restarts it (#3173). The driver returning first let the old bridge change
// the session's mode after the restart.
func TestDriverReturnsOnlyAfterTheDeadBridgesLastNotificationIsQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame, err := json.Marshal(acpTestsUpdate("dead", map[string]any{
			"sessionUpdate": "current_mode_update",
			"currentModeId": "plan",
		}))
		if err != nil {
			t.Fatal(err)
		}
		input := &capturedFrameInput{
			frame:   append(frame, '\n'),
			deliver: make(chan struct{}),
			closed:  make(chan struct{}),
		}
		events := newRuntimeEventQueue(16)
		spec := acpDriveSpec("dead-bridge", core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, "/workspace")
		ctx, stop := context.WithCancel(t.Context())
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			_, _ = drive(ctx, NewByteStreams(responderOutput{}, input), spec, newCommandChannel(1), events,
				NewShared[*OpenedSession](nil), false)
			// What the worker queues once the driver returns: the retirement,
			// then HarnessRestarting.
			if err := RuntimeEventSenderFrom(events).Send(context.Background(),
				core.RuntimeEventBridgeRetired{TerminalConnectionID: "retired"}); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		// The bridge is gone: the driver stops while its reader still holds
		// the bridge's last frame.
		stop()
		synctest.Wait()
		close(input.deliver)
		<-returned
		synctest.Wait()
		retired, updated := false, false
		for {
			event, ok, _ := events.rx.TryRecv()
			if !ok {
				break
			}
			if _, ok := event.(core.RuntimeEventBridgeRetired); ok {
				retired = true
			}
			if update, ok := event.(core.RuntimeEventSessionUpdate); ok {
				updated = true
				if retired {
					t.Fatalf("the dead bridge's %s was queued after the bridge retired", string(update.Update))
				}
			}
		}
		if !retired || !updated {
			t.Fatalf("retired %v, update queued %v: want both", retired, updated)
		}
	})
}

// Waiting for the reader never waits for the relay: a reader whose last
// notification found the event queue full gives up when the bridge ends, and
// the driver returns without anything draining the queue.
func TestDriverReturnsWhileTheDeadBridgesReaderWaitsForAFullEventQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame, err := json.Marshal(acpTestsUpdate("dead", map[string]any{
			"sessionUpdate": "current_mode_update",
			"currentModeId": "plan",
		}))
		if err != nil {
			t.Fatal(err)
		}
		input := &capturedFrameInput{
			frame:   append(frame, '\n'),
			deliver: make(chan struct{}),
			closed:  make(chan struct{}),
		}
		events := newRuntimeEventQueue(1)
		filler := core.RuntimeEventWarning{Message: "the relay is not reading"}
		if err := RuntimeEventSenderFrom(events).TrySend(filler); err != nil {
			t.Fatal(err)
		}
		spec := acpDriveSpec("dead-bridge", core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, "/workspace")
		ctx, stop := context.WithCancel(t.Context())
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			_, _ = drive(ctx, NewByteStreams(responderOutput{}, input), spec, newCommandChannel(1), events,
				NewShared[*OpenedSession](nil), false)
		}()
		synctest.Wait()
		// The reader takes the bridge's last frame and waits for room.
		close(input.deliver)
		synctest.Wait()
		stop()
		synctest.Wait()
		select {
		case <-returned:
		default:
			t.Fatal("the driver waits for the relay to make room")
		}
		if queued := events.rx.Len(); queued != 1 {
			t.Fatalf("%d events queued, want only the one already there", queued)
		}
	})
}

// delegatingChildDriver is a managed sub-agent's bridge driver with only what
// its form elicitations need.
func delegatingChildDriver(t *testing.T, bridgeCtx context.Context, events *RuntimeEventSender) *bridgeDriver {
	t.Helper()
	spec := acpDriveSpec("child", core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, t.TempDir())
	spec.ManagedSubagent = true
	pending := spec.OperatorAway.pendingForBridgeWithSource(spec.Verdict, spec.TurnContext)
	return &bridgeDriver{
		spec: &spec, events: events, bridgeCtx: bridgeCtx, taskCtx: context.WithoutCancel(bridgeCtx),
		pending: &pending, bridgeElicitationID: "bridge", nativeAgents: NewShared(NativeAgentRouter{}),
	}
}

var delegatedQuestionParams = json.RawMessage(`{"sessionId":"child-session","mode":"form","message":"Which file?",` +
	`"requestedSchema":{"type":"object","properties":{"file":{"type":"string","title":"File"}}}}`)

// drainRuntimeEvents takes every queued event, applying each.
func drainRuntimeEvents(rx *runtimeEventReceiver) []core.RuntimeEvent {
	var events []core.RuntimeEvent
	for {
		event, ok := rx.tryRecv()
		if !ok {
			return events
		}
		rx.applied()
		events = append(events, event)
	}
}

// A sub-agent question delegated to the parent is recorded as a question
// shown and closed, or not at all (#3198). The question found room for its
// first event only; the bridge then ended while it waited for room for the
// second, and the relay kept a question card nothing would resolve.
func TestDelegatedQuestionIsRecordedWholeOrNotAtAll(t *testing.T) {
	var queued []core.RuntimeEvent
	synctest.Test(t, func(t *testing.T) {
		events, rx := newRuntimeEventChannel(2)
		bridgeCtx, endBridge := context.WithCancel(t.Context())
		d := delegatingChildDriver(t, bridgeCtx, events)
		answer, err := d.extRequest(bridgeCtx, "elicitation/create", delegatedQuestionParams)
		if err != nil || !reflect.DeepEqual(answer, jsonvalue.Object{{Key: "action", Value: "cancel"}}) {
			t.Fatalf("delegated question answered %v, %v; want cancel", answer, err)
		}
		queued = drainRuntimeEvents(rx)
		// One slot left, and the bridge ends while the next question waits for
		// the relay to make more room.
		if err := events.TrySend(core.RuntimeWarningOf(l10n.Msg("filler"))); err != nil {
			t.Fatal(err)
		}
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			_, _ = d.extRequest(bridgeCtx, "elicitation/create", delegatedQuestionParams)
		}()
		synctest.Wait()
		endBridge()
		<-returned
		queued = append(queued, drainRuntimeEvents(rx)...)
	})
	durable, err := openRelay(t, t.TempDir(), "delegated-question", "test")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	for _, event := range queued {
		if _, err := recordRuntimeEvent(relay, map[string]core.RelayCommand{}, event); err != nil {
			t.Fatal(err)
		}
	}
	open := RelayReadValue(relay, func(guard *DurableRelay) []string {
		return slices.Collect(maps.Keys(guard.snapshot.PendingElicitations))
	})
	if len(open) != 0 {
		t.Fatalf("questions %v were shown and never resolved", open)
	}
	// The live bridge's question reached the journal, shown and then closed.
	var journal []core.RelayEvent
	relay.Write(func(guard *DurableRelay) {
		journal, err = guard.EventsAfter(0, core.RelayEventGenesisDigest)
	})
	if err != nil {
		t.Fatal(err)
	}
	var shown, closed bool
	for _, event := range journal {
		if requested, ok := event.Observation.(core.RelayObservationElicitationRequested); ok && requested.Request.ID == "elicitation-bridge-1" {
			shown = true
		}
		if resolved, ok := event.Observation.(core.RelayObservationElicitationResolved); ok && resolved.ElicitationID == "elicitation-bridge-1" {
			closed = shown && resolved.Action == "cancel"
		}
	}
	if !shown || !closed {
		t.Fatalf("the live question was journaled shown %v, then closed with cancel %v; want both", shown, closed)
	}
}

// A request handler the dead bridge started can run after the worker retired
// the bridge (#3198); the delegated question it records then would be the
// next bridge's.
func TestDelegatedQuestionFromARetiredBridgeIsNotRecorded(t *testing.T) {
	events, rx := newRuntimeEventChannel(16)
	bridgeCtx, endBridge := context.WithCancel(t.Context())
	d := delegatingChildDriver(t, bridgeCtx, events.forBridge())
	// What driveWithTerminals does on its way out, then what the worker
	// queues once it returned.
	endBridge()
	d.pending.close()
	retired := core.RuntimeEventBridgeRetired{TerminalConnectionID: "retired"}
	if err := events.Send(t.Context(), retired); err != nil {
		t.Fatal(err)
	}
	_, answerErr := d.extRequest(bridgeCtx, "elicitation/create", delegatedQuestionParams)
	if queued := drainRuntimeEvents(rx); !reflect.DeepEqual(queued, []core.RuntimeEvent{retired}) {
		t.Fatalf("queued %#v; want only BridgeRetired", queued)
	}
	if answerErr == nil {
		t.Fatal("a retired bridge's question was answered")
	}
}

// A plan review's ID names the bridge that raised it, as a form's does
// (#3208). A dead bridge's request handler can report its review closed after
// the worker has restarted the harness; if the next bridge's first review had
// the same ID, that late answer would close the review the new bridge still
// waits on.
func TestARetiredBridgesLatePlanAnswerLeavesTheNextBridgesReviewOpen(t *testing.T) {
	raw, err := json.Marshal(planPermission(t, "The approved plan", []string{"exit-plan-auto", "reject"}))
	if err != nil {
		t.Fatal(err)
	}
	var request schema.RequestPermissionRequest
	if err := json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	plan := planPermissionRecognize(&request, core.HarnessKindClaude)
	if plan == nil {
		t.Fatal("not a plan permission request")
	}
	value, err := jsonvalue.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Both bridges belong to one worker: one presence owner, one event queue.
	spec := acpDriveSpec("plan-bridges", core.HarnessKindClaude, core.ExecutionPolicyUnconstrained, t.TempDir())
	var deadRequested, deadResolved, liveRequested core.RuntimeEvent
	synctest.Test(t, func(t *testing.T) {
		events, rx := newRuntimeEventChannel(16)
		// openReview starts a bridge and its first plan review, and returns
		// what the worker does to the bridge on its way out.
		openReview := func(bridgeID string) (core.RuntimeEvent, func() []core.RuntimeEvent) {
			bridgeCtx, endBridge := context.WithCancel(t.Context())
			pending := spec.OperatorAway.pendingForBridgeWithSource(spec.Verdict, spec.TurnContext)
			d := &bridgeDriver{
				spec: &spec, events: events.forBridge(), bridgeCtx: bridgeCtx, taskCtx: context.WithoutCancel(bridgeCtx),
				pending: &pending, enforcement: sessionEnforcement(&spec), planSlot: &PlanImplementationSlot{},
				bridgeElicitationID: bridgeID, permissionIDPrefix: core.ToolPermissionIDPrefix + bridgeID + "-",
				nativeAgents: NewShared(NativeAgentRouter{}),
			}
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				_, _ = d.planReview(bridgeCtx, pending.approvalTurn(), &request, *plan, value)
			}()
			synctest.Wait()
			queued := drainRuntimeEvents(rx)
			if len(queued) != 1 {
				t.Fatalf("bridge %s queued %#v; want its plan review", bridgeID, queued)
			}
			return queued[0], func() []core.RuntimeEvent {
				endBridge()
				pending.close()
				<-returned
				return drainRuntimeEvents(rx)
			}
		}
		var retire func() []core.RuntimeEvent
		deadRequested, retire = openReview("dead-bridge")
		closed := retire()
		if len(closed) != 1 {
			t.Fatalf("the dead bridge queued %#v; want its review closed", closed)
		}
		deadResolved = closed[0]
		liveRequested, retire = openReview("live-bridge")
		retire()
	})
	durable, err := openRelay(t, t.TempDir(), "plan-bridges", "test")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	record := func(event core.RuntimeEvent) {
		t.Helper()
		if _, err := recordRuntimeEvent(relay, map[string]core.RelayCommand{}, event); err != nil {
			t.Fatal(err)
		}
	}
	// The worker restarts the harness while the dead bridge's handler is
	// still on its way to report the review closed.
	record(deadRequested)
	relay.Write(func(guard *DurableRelay) {
		_, err = guard.RecordObservation(core.RelayObservationSessionRestarted{})
	})
	if err != nil {
		t.Fatal(err)
	}
	record(liveRequested)
	record(deadResolved)
	live := liveRequested.(core.RuntimeEventElicitationRequested).Request.ID
	if !core.IsPlanReviewID(live) {
		t.Fatalf("%s is not a plan review ID", live)
	}
	open := RelayReadValue(relay, func(guard *DurableRelay) []string {
		return slices.Collect(maps.Keys(guard.snapshot.PendingElicitations))
	})
	if !reflect.DeepEqual(open, []string{live}) {
		t.Fatalf("open questions %v after the dead bridge closed %s; want the live bridge's %s",
			open, deadResolved.(core.RuntimeEventElicitationResolved).ElicitationID, live)
	}
}
