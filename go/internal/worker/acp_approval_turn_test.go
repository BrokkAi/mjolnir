// Tests of the order between a Stop and the approvals of the turn it stops,
// over a real ACP connection. Channels decide every ordering.

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	acp "github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// approvalKind is one way an approval gets its answer.
type approvalKind struct {
	name    string
	harness core.HarnessKind
	policy  core.ExecutionPolicy
	method  string
	params  func(t *testing.T) any
	// guardian: Mjolnir's guardian allows it. form: a person does, with this.
	guardian bool
	form     *core.ElicitationResponse
	// approved is in the approving reply. Continuing a Claude plan in bypass
	// mode answers `cancelled` and hands the plan to the prompt instead.
	approved string
}

func approvalKinds() []approvalKind {
	implement := planImplement()
	allow := core.ElicitationResponse{Action: core.ElicitationResponseAccept,
		Content: map[string]core.ElicitationValue{"choice": core.ElicitationValueString("allow")}}
	tool := func(call map[string]any) func(*testing.T) any {
		return func(*testing.T) any {
			call["toolCallId"] = "call"
			return map[string]any{"sessionId": "session", "toolCall": call, "options": []any{
				map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
				map[string]any{"optionId": "reject", "name": "Reject", "kind": "reject_once"},
			}}
		}
	}
	deploy := tool(map[string]any{"title": "make deploy", "kind": "execute", "rawInput": map[string]any{"command": "make deploy"}})
	configured, unconstrained := core.ExecutionPolicyConfiguredApprovals, core.ExecutionPolicyUnconstrained
	const permission = "session/request_permission"
	return []approvalKind{
		{name: "manual tool", harness: core.HarnessKindKimi, policy: configured, method: permission, params: deploy, form: &allow, approved: `"allow"`},
		{name: "guardian", harness: core.HarnessKindKimi, policy: configured, method: permission, params: deploy, guardian: true, approved: `"allow"`},
		{name: "yolo", harness: core.HarnessKindKimi, policy: unconstrained, method: permission, params: deploy, approved: `"allow"`},
		{name: "owned mcp", harness: core.HarnessKindDsh, policy: configured, method: permission,
			params: tool(map[string]any{"title": "mcp  mj-agents  handback"}), approved: `"allow"`},
		{name: "gh", harness: core.HarnessKindKimi, policy: configured, method: permission,
			params: tool(map[string]any{"title": "gh", "kind": "execute", "rawInput": map[string]any{"command": "gh pr view 1"}}), approved: `"allow"`},
		{name: "codex plan", harness: core.HarnessKindCodex, policy: configured, method: permission, form: &implement, approved: `"implement_plan"`,
			params: func(t *testing.T) any { params, _, _ := bridgePlanRequest(t, core.HarnessKindCodex); return params }},
		{name: "claude plan", harness: core.HarnessKindClaude, policy: unconstrained, method: permission, form: &implement, approved: `"exit-plan-bypass"`,
			params: func(t *testing.T) any { params, _, _ := bridgePlanRequest(t, core.HarnessKindClaude); return params }},
		{name: "claude plan continued in bypass", harness: core.HarnessKindClaude, policy: unconstrained, method: permission, form: &implement, approved: `"cancelled"`,
			params: func(t *testing.T) any { return planPermission(t, "The plan", []string{"exit-plan-auto", "reject"}) }},
		{name: "grok plan", harness: core.HarnessKindGrok, policy: configured, method: "_x.ai/exit_plan_mode", form: &implement, approved: `"approved"`,
			params: func(*testing.T) any { return map[string]any{"sessionId": "session", "plan": "The plan"} }},
	}
}

// approvalPeer is a session whose harness is the test: it writes requests to
// a real connection and reads the frames the worker writes back.
type approvalPeer struct {
	t        *testing.T
	kind     approvalKind
	d        *bridgeDriver
	s        *servedSession
	queue    *runtimeEventQueue
	endpoint *GuardianEndpoint
	input    *io.PipeWriter
	nextID   int
}

// startApprovalPeer connects a bridge for kind to output. handle, when not
// nil, runs before each approval's handler does.
func startApprovalPeer(t *testing.T, kind approvalKind, output io.WriteCloser, handle func()) *approvalPeer {
	t.Helper()
	spec := acpDriveSpec("approvals", kind.harness, kind.policy, t.TempDir())
	spec.ApprovalChoices = core.DefaultApprovalChoices()
	queue := newRuntimeEventQueue(64)
	events := RuntimeEventSenderFrom(queue)
	pending := spec.OperatorAway.pendingForBridgeWithSource(spec.Verdict, spec.TurnContext)
	plans := newPlanImplementationQueue()
	slot := &PlanImplementationSlot{}
	value, unlock := slot.Lock()
	*value = plans
	unlock()
	p := &approvalPeer{t: t, kind: kind, queue: queue, endpoint: &GuardianEndpoint{}}
	p.d = &bridgeDriver{
		spec: &spec, events: events, bridgeCtx: context.Background(), taskCtx: context.Background(),
		agentOutputCount: &AgentOutputCount{}, lastAgentMessage: &LastAgentMessage{}, liveToolCalls: NewShared(map[string]struct{}{}),
		toolContent: &pendingToolCalls{}, pending: &pending, bridgeElicitationID: "bridge",
		permissionIDPrefix: core.ToolPermissionIDPrefix + "bridge-", enforcement: sessionEnforcement(&spec),
		// What Mjolnir's own server's tools are titled on DSH.
		ownedMcp: OwnedMcpApprovals{titles: []string{"mcp  mj-agents  handback"}},
		planSlot: slot, nativeAgents: NewShared(NativeAgentRouter{}),
		liveHistoryEnabled: &atomic.Bool{},
	}
	p.d.liveHistoryEnabled.Store(true)
	if kind.harness != core.HarnessKindDsh {
		p.d.ownedMcp = OwnedMcpApprovals{}
	}
	if kind.guardian {
		p.d.guardian = guardianForLaunch(&spec, p.endpoint)
	}
	reader, writer := io.Pipe()
	p.input = writer
	handler := func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if handle != nil && method == kind.method {
			handle()
		}
		return p.d.handle(ctx, method, params)
	}
	boundary := newResponseTap(ByteStreams{Incoming: reader, Outgoing: output})
	connection := acp.Connect(boundary.incoming(), boundary.outgoing(), handler, p.d.notify, acp.WithRequestObserver(p.d.observeRequest))
	p.s = &servedSession{ctx: t.Context(), spec: &spec, events: events, connection: connection, boundary: boundary,
		sessionID: "session", pending: &pending, terminals: rtMust(NewTerminalRegistry(events)), planSlot: slot,
		agentOutputCount: p.d.agentOutputCount, lastAgentMessage: p.d.lastAgentMessage, goalControls: newPendingControls(t.Context())}
	t.Cleanup(func() {
		pending.close()
		_ = writer.Close()
		_ = output.Close()
		_ = connection.Close()
	})
	return p
}

func (p *approvalPeer) send(frame map[string]any) {
	p.t.Helper()
	frame["jsonrpc"] = "2.0"
	encoded, err := json.Marshal(frame)
	rtNoErr(err)
	rtMust(p.input.Write(append(encoded, '\n')))
}

// request asks for the kind's approval and returns the request's ID. Every
// request carries the same bytes but for that ID.
func (p *approvalPeer) request() int {
	p.t.Helper()
	p.nextID++
	p.send(map[string]any{"id": p.nextID, "method": p.kind.method, "params": p.kind.params(p.t)})
	return p.nextID
}

// awaitForm is the next form shown.
func (p *approvalPeer) awaitForm() core.ElicitationRequest {
	p.t.Helper()
	for {
		awaitApproval(p.t, "no form was shown", p.queue.rx.Ready())
		event, _, _ := p.queue.rx.TryRecv()
		if requested, ok := event.(core.RuntimeEventElicitationRequested); ok {
			return requested.Request
		}
	}
}

// approve gives the approval asked for last its answer, when its kind needs
// one.
func (p *approvalPeer) approve() {
	p.t.Helper()
	switch {
	case p.kind.guardian:
		allowGuardianReview(p.t, p.endpoint)
	case p.kind.form != nil:
		rtNoErr(p.d.pending.resolve(p.awaitForm().ID, *p.kind.form))
	}
}

// ask opens an ordinary question, which no Stop may close.
func (p *approvalPeer) ask() {
	p.t.Helper()
	p.d.pending.register(nil, afkQuestion("question", "Which one?"), "", AwayRequestQuestion{}, func() {})
}

func (p *approvalPeer) questionOpen() bool {
	_, open := p.d.spec.OperatorAway.liveQuestions()["question"]
	return open
}

// approvalFrames reads what the worker writes to the harness.
type approvalFrames struct {
	t     *testing.T
	lines chan string
}

func readApprovalFrames(t *testing.T, stdin io.Reader) *approvalFrames {
	frames := &approvalFrames{t: t, lines: make(chan string, 64)}
	go func() {
		defer close(frames.lines)
		buffered := bufio.NewReader(stdin)
		for {
			line, err := buffered.ReadString('\n')
			if err != nil {
				return
			}
			frames.lines <- line
		}
	}()
	return frames
}

func (f *approvalFrames) next() string {
	f.t.Helper()
	select {
	case line, ok := <-f.lines:
		if !ok {
			f.t.Fatal("the worker closed the harness's input")
		}
		return line
	case <-time.After(10 * time.Second):
		f.t.Fatal("the worker wrote nothing")
	}
	return ""
}

func (f *approvalFrames) expectCancel() {
	f.t.Helper()
	if line := f.next(); !strings.Contains(line, `"session/cancel"`) {
		f.t.Fatalf("wrote %s, want session/cancel", line)
	}
}

// expectReply reads the reply to request id and checks that it holds text.
func (f *approvalFrames) expectReply(id int, text string) {
	f.t.Helper()
	line := f.next()
	var reply struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	rtNoErr(json.Unmarshal([]byte(line), &reply))
	if reply.ID != id || !strings.Contains(string(reply.Result), text) {
		f.t.Fatalf("wrote %s, want the reply to %d with %s", line, id, text)
	}
}

func awaitApproval[T any](t *testing.T, what string, done <-chan T) T {
	t.Helper()
	select {
	case value := <-done:
		return value
	case <-time.After(10 * time.Second):
		t.Fatal(what)
		panic("unreachable")
	}
}

// A request the harness sent before a Stop belongs to the stopped turn even
// when its handler starts late: before session/cancel is written, or after
// the next turn has already asked for the very same approval.
func TestALateApprovalOfAStoppedTurnIsCancelledForEveryKind(t *testing.T) {
	for _, kind := range approvalKinds() {
		for _, handlerStarts := range []string{"before session/cancel", "in the next turn"} {
			t.Run(kind.name+"/"+handlerStarts, func(t *testing.T) {
				stdin, output := io.Pipe()
				entered, delayed := make(chan struct{}, 1), make(chan struct{})
				resume := sync.OnceFunc(func() { close(delayed) })
				var requests atomic.Uint64
				p := startApprovalPeer(t, kind, output, func() {
					if requests.Add(1) == 1 {
						entered <- struct{}{}
						<-delayed
					}
				})
				t.Cleanup(resume)
				frames := readApprovalFrames(t, stdin)
				p.ask()
				late := p.request()
				awaitApproval(t, "the handler did not start", entered)

				stopped, err := p.s.stopTurn(turnStop{})
				rtNoErr(err)
				if handlerStarts == "before session/cancel" {
					resume()
				}
				rtNoErr(p.s.sendCancel(stopped))
				frames.expectCancel()
				if handlerStarts == "before session/cancel" {
					frames.expectReply(late, `"cancelled"`)
				}
				next := p.request()
				p.approve()
				frames.expectReply(next, kind.approved)
				if handlerStarts == "in the next turn" {
					resume()
					frames.expectReply(late, `"cancelled"`)
				}

				rtEqual(t, p.questionOpen(), true)
				for {
					event, ok, _ := p.queue.rx.TryRecv()
					if !ok {
						break
					}
					if requested, shown := event.(core.RuntimeEventElicitationRequested); shown {
						t.Fatalf("the stopped turn's approval was shown: %#v", requested.Request)
					}
				}
			})
		}
	}
}

// firstWriteOutput tells the test when the first write has started.
type firstWriteOutput struct {
	io.WriteCloser
	once    sync.Once
	writing chan struct{}
}

func (o *firstWriteOutput) Write(data []byte) (int, error) {
	o.once.Do(func() { close(o.writing) })
	return o.WriteCloser.Write(data)
}

// A reply that won is on the wire before session/cancel, for every kind, even
// when the harness has stopped reading and its input pipe is full. Until the
// reply is written the Stop holds no lock and changes nothing.
func TestAnApprovedReplyIsWrittenBeforeTheCancelForEveryKind(t *testing.T) {
	for _, kind := range approvalKinds() {
		t.Run(kind.name, func(t *testing.T) {
			stdin, pipe, err := os.Pipe()
			rtNoErr(err)
			t.Cleanup(func() { _ = stdin.Close() })
			output := &firstWriteOutput{WriteCloser: pipe, writing: make(chan struct{})}
			p := startApprovalPeer(t, kind, output, nil)
			committed := make(chan struct{})
			p.d.respond = func(ctx context.Context, value any) error {
				close(committed)
				return respondToRequest(ctx, value)
			}
			p.ask()
			// More than a pipe holds, so every later frame waits behind it.
			filled := make(chan error, 1)
			go func() {
				filled <- p.s.connection.Notify(context.Background(), "filler", map[string]any{"text": strings.Repeat("x", 256*1024)})
			}()
			awaitApproval(t, "the filler was not written", output.writing)

			id := p.request()
			p.approve()
			awaitApproval(t, "the approval did not commit", committed)
			_, _, written, err := p.d.pending.tryStop("", nil)
			rtNoErr(err)
			if written == nil {
				t.Fatal("a stop overtook the approved reply")
			}
			cancelled := make(chan error, 1)
			go func() { cancelled <- p.s.cancelTurn(turnStop{}) }()

			frames := readApprovalFrames(t, stdin)
			if line := frames.next(); !strings.Contains(line, `"filler"`) {
				t.Fatalf("wrote %.80s first", line)
			}
			frames.expectReply(id, kind.approved)
			frames.expectCancel()
			rtNoErr(awaitApproval(t, "the filler did not finish", filled))
			rtNoErr(awaitApproval(t, "the cancel did not finish", cancelled))
			rtEqual(t, p.questionOpen(), true)
		})
	}
}

// Stop closes the plan forms of its turn as it closes tool permission forms.
func TestAStopClosesOpenToolAndPlanForms(t *testing.T) {
	for _, kind := range approvalKinds() {
		if kind.form == nil {
			continue
		}
		t.Run(kind.name, func(t *testing.T) {
			stdin, output := io.Pipe()
			p := startApprovalPeer(t, kind, output, nil)
			frames := readApprovalFrames(t, stdin)
			p.ask()
			id := p.request()
			form := p.awaitForm()
			stopped, err := p.s.stopTurn(turnStop{})
			rtNoErr(err)
			if err := p.d.pending.resolve(form.ID, *kind.form); err == nil {
				t.Fatal("a stopped turn's form was answered")
			}
			// A handler that was past its first check when the Stop won shows
			// nothing either.
			if _, _, err := p.d.askPerson(t.Context(), stopped.turn, form, "", AwayRequestPlan{}); err != errRequestCancelled {
				t.Fatalf("a form of a stopped turn was not refused: %v", err)
			}
			if event, shown, _ := p.queue.rx.TryRecv(); shown {
				t.Fatalf("a form of a stopped turn was shown: %#v", event)
			}
			rtNoErr(p.s.sendCancel(stopped))
			frames.expectCancel()
			frames.expectReply(id, `"cancelled"`)
			rtEqual(t, p.questionOpen(), true)
		})
	}
}

// A form waits for room in the relay's event queue. When a Stop wins while it
// waits, the form is not shown once there is room.
func TestAFormThatWaitedForRoomIsNotShownAfterAStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdin, output := io.Pipe()
		p := startApprovalPeer(t, approvalKinds()[0], output, nil)
		frames := readApprovalFrames(t, stdin)
		filler := 0
		for ; p.s.events.TrySend(core.RuntimeEventWarning{}) == nil; filler++ {
		}
		id := p.request()
		synctest.Wait() // until the handler waits for room
		rtNoErr(p.s.cancelTurn(turnStop{}))
		frames.expectCancel()
		for ; filler > 0; filler-- {
			p.queue.rx.TryRecv()
		}
		frames.expectReply(id, `"cancelled"`)
		if event, sent, _ := p.queue.rx.TryRecv(); sent {
			t.Fatalf("the stopped turn's form was reported: %#v", event)
		}
	})
}

// A Codex execution can outlast the prompt that was stopped. Suspend, Move
// and Restart stop it too, and its late approvals stay cancelled until the
// harness says, on the same stream, that it has ended. The end may come before
// session/cancel is written; a request before the cancel is cancelled too.
func TestAStoppedCodexExecutionKeepsItsApprovalsCancelledPastItsPrompt(t *testing.T) {
	kind := approvalKinds()[0]
	kind.harness = core.HarnessKindCodex
	for _, successor := range []bool{false, true} {
		stdin, output := io.Pipe()
		started := make(chan struct{}, 8)
		p := startApprovalPeer(t, kind, output, func() { started <- struct{}{} })
		frames := readApprovalFrames(t, stdin)
		execution := func(status, id string) {
			p.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "session",
				"update": map[string]any{"sessionUpdate": "session_info_update", "_meta": map[string]any{
					"execution": map[string]any{"version": 1, "status": status, "turnId": id}}}}})
		}
		execution("running", "first")
		// The reply shows that the reader has applied the execution.
		open := p.request()
		p.approve()
		frames.expectReply(open, kind.approved)

		stopped, err := p.s.stopTurn(turnStop{})
		rtNoErr(err)
		rtNoErr(p.s.sendCancel(stopped))
		frames.expectCancel()
		live, unlock := p.d.spec.GoalRecovery.Lock()
		p.d.pending.endStopped(live, true) // the prompt answered
		unlock()
		p.d.pending.approvalTurn().end() // the next prompt started
		frames.expectReply(p.request(), `"cancelled"`)

		if successor {
			execution("running", "second")
		} else {
			execution("idle", "first")
		}
		next := p.request()
		p.approve()
		frames.expectReply(next, kind.approved)
		for len(started) > 0 {
			<-started
		}

		execution("running", "third")
		between := p.request()
		p.approve()
		frames.expectReply(between, kind.approved)
		<-started
		stopped, err = p.s.stopTurn(turnStop{})
		rtNoErr(err)
		execution("idle", "third")
		early := p.request()
		awaitApproval(t, "the handler did not start", started)
		rtNoErr(p.s.sendCancel(stopped))
		frames.expectCancel()
		frames.expectReply(early, `"cancelled"`)
		next = p.request()
		p.approve()
		frames.expectReply(next, kind.approved)

		// Stopped before Codex says which execution the prompt started.
		recovery := func(change func(*core.GoalRecoveryContext)) {
			live, unlock := p.d.spec.GoalRecovery.Lock()
			defer unlock()
			change(live)
		}
		recovery((*core.GoalRecoveryContext).PromptSent)
		stopped, err = p.s.stopTurn(turnStop{})
		rtNoErr(err)
		rtNoErr(p.s.sendCancel(&stoppedTurn{turn: stopped.turn}))
		frames.expectCancel()
		execution("running", "fourth")
		frames.expectReply(p.request(), `"cancelled"`)
		recovery(func(live *core.GoalRecoveryContext) { p.d.pending.endStopped(live, true) })
		frames.expectReply(p.request(), `"cancelled"`)
		execution("idle", "fourth")
		next = p.request()
		p.approve()
		frames.expectReply(next, kind.approved)
	}
}

// Suspend, Move and Restart stop a turn the harness started itself. The relay
// says when it ended; until then its late approvals are cancelled.
func TestAStoppedAutonomousTurnKeepsItsApprovalsCancelledUntilItSettles(t *testing.T) {
	kind := approvalKinds()[0]
	kind.harness = core.HarnessKindClaude
	durable := runtimeRelayOpen(t, t.TempDir(), "1.0.0")
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	rtMust(durable.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
	relay := newTestRelayCell(t, durable)
	owner := weak.Make(relay)
	stdin, output := io.Pipe()
	p := startApprovalPeer(t, kind, output, nil)
	p.d.spec.TerminalOwner = &owner
	frames := readApprovalFrames(t, stdin)
	if _, _, err := p.s.command(CommandRequestCancel{RequestID: "suspend"}); err != nil {
		t.Fatal(err)
	}
	frames.expectCancel()
	frames.expectReply(p.request(), `"cancelled"`)
	relay.Write(func(relay *DurableRelay) { rtNoErr(relay.settleHarnessTurn(nil, "end_turn")) })
	next := p.request()
	p.approve()
	frames.expectReply(next, kind.approved)
}

// An interrupt names a turn, and the turn is over at its last prompt's
// answer, where the harness sent it, not where the session loop reads it. The
// answer here comes while the loop waits for an approved reply to be written.
// The turn goes on when a steering prompt is unanswered or the reply approved
// a plan that Mjolnir implements with another prompt.
func TestAnInterruptIsRefusedOnceTheHarnessAnsweredTheTurnsLastPrompt(t *testing.T) {
	for _, test := range []struct {
		name, kind       string
		steered, refused bool
	}{
		{name: "last prompt", kind: "yolo", refused: true},
		{name: "steered", kind: "yolo", steered: true},
		{name: "approved plan", kind: "claude plan continued in bypass"},
	} {
		t.Run(test.name, func(t *testing.T) {
			kinds := approvalKinds()
			kind := kinds[slices.IndexFunc(kinds, func(kind approvalKind) bool { return kind.name == test.kind })]
			stdin, output := io.Pipe()
			p := startApprovalPeer(t, kind, output, nil)
			requests, received := async.NewMpsc[CommandRequest](4)
			p.s.requests, p.s.steeringSupported, p.s.usePromptSteering = received, true, true
			p.s.opened, p.s.mcodeStaleTurnRestarted = NewShared[*OpenedSession](nil), new(bool)
			finished := make(chan error, 1)
			text := []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "work"}}}
			go func() {
				_, _, err := p.s.prompt("turn", text)
				finished <- err
			}()
			frames := bufio.NewReader(stdin)
			read := func(want string) (id int) {
				t.Helper()
				silent := time.AfterFunc(10*time.Second, func() { _ = stdin.Close() })
				line, _ := frames.ReadString('\n')
				silent.Stop()
				var frame struct{ ID int }
				_ = json.Unmarshal([]byte(line), &frame)
				if !strings.Contains(line, want) {
					t.Fatalf("wrote %q, want %s", line, want)
				}
				return frame.ID
			}
			answer := func(id int) {
				p.send(map[string]any{"id": id, "result": map[string]any{"stopReason": "end_turn"}})
				// The pipe takes a second frame once the reader is done with the first.
				p.send(map[string]any{"method": "_nothing"})
			}
			prompt, steer := read("session/prompt"), 0
			if test.steered {
				rtNoErr(requests.Send(t.Context(), CommandRequestSteer{RequestID: "steer", ActivePromptID: "turn",
					SteeringPrompt: core.ClaimedSteeringPrompt{QueuedCommandID: "queued", Prompt: text}}))
				steer = read("session/prompt")
			}
			committed := make(chan struct{})
			p.d.respond = func(ctx context.Context, value any) error {
				close(committed)
				return respondToRequest(ctx, value)
			}
			p.request()
			p.approve()
			awaitApproval(t, "the approval did not commit", committed)
			rtNoErr(requests.Send(t.Context(), CommandRequestCancelTurnFor{RequestID: "stop", ActivePromptID: "turn"}))
			for received.Len() > 0 {
				time.Sleep(time.Millisecond)
			}
			answer(prompt)
			read(kind.approved)
			if !test.refused {
				read("session/cancel")
			}
			for decided := false; !decided; {
				awaitApproval(t, "the interrupt was not answered", p.queue.rx.Ready())
				event, _, _ := p.queue.rx.TryRecv()
				if rejected, ok := event.(core.RuntimeEventCommandRejected); ok {
					rtEqual(t, rejected.RequestID, "stop")
					rtEqual(t, rejected.Reason, core.OutcomeReasonAdmissionRejected)
					decided = test.refused
				} else if _, ok := event.(core.RuntimeEventCancelApplied); ok {
					decided = !test.refused
				}
			}
			if test.steered {
				read("session/cancel") // repeated for the prompt that took over
				answer(steer)
			}
			if p.d.pending.approvalTurn().stopped {
				t.Fatal("the harness ended the turn and its approvals are still cancelled")
			}
			rtNoErr(awaitApproval(t, "the turn did not finish", finished))
		})
	}
}

// The stall watchdog gives a prompt up and keeps the session. Its answer can
// still come, or never. Neither may count for a later prompt.
func TestAPromptGivenUpUnansweredIsForgotten(t *testing.T) {
	// On virtual time the watchdog cannot fire before the prompt is written.
	synctest.Test(t, func(t *testing.T) {
		stdin, output := io.Pipe()
		p := startApprovalPeer(t, approvalKinds()[2], output, nil)
		frames := readApprovalFrames(t, stdin)
		requests, received := async.NewMpsc[CommandRequest](4)
		p.s.requests, p.s.opened, p.s.mcodeStaleTurnRestarted = received, NewShared[*OpenedSession](nil), new(bool)
		finished := make(chan error, 1)
		start := func() (id int) {
			go func() {
				_, _, err := p.s.prompt("turn", []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "work"}}})
				finished <- err
			}()
			for line := ""; !strings.Contains(line, `"session/prompt"`); {
				line = frames.next()
				var frame struct{ ID int }
				rtNoErr(json.Unmarshal([]byte(line), &frame))
				id = frame.ID
			}
			return id
		}
		silence := time.Millisecond
		p.d.spec.StallPolicy = &core.StallPolicy{Silence: &silence}
		late := start()
		rtNoErr(awaitApproval(t, "the watchdog did not give the prompt up", finished))
		rtEqual(t, len(p.s.boundary.watching), 0)

		p.d.spec.StallPolicy = nil
		open := start()
		p.send(map[string]any{"id": late, "result": map[string]any{"stopReason": "end_turn"}})
		p.send(map[string]any{"method": "_nothing"}) // the reader is done with the answer
		rtNoErr(requests.Send(t.Context(), CommandRequestCancelTurnFor{RequestID: "stop", ActivePromptID: "turn"}))
		for line := ""; !strings.Contains(line, `"session/cancel"`); {
			line = frames.next()
		}
		p.send(map[string]any{"id": open, "result": map[string]any{"stopReason": "cancelled"}})
		rtNoErr(awaitApproval(t, "the stopped turn did not finish", finished))
	})
}

// A goal control still running when the command loop returns sends nothing
// on the bridge's events afterwards: not a rejection the harness answers
// late, not a resume queued behind another, not a resume waiting for room.
// Otherwise its event can land after HarnessRestarting.
func TestGoalControlsSendNothingAfterTheCommandLoopReturns(t *testing.T) {
	for _, stage := range []string{"peer rejection", "queued resume", "full queue"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stdin, output := io.Pipe()
				p := startApprovalPeer(t, approvalKinds()[0], output, nil)
				frames := readApprovalFrames(t, stdin)
				relay := &RelayCell{}
				defer runtime.KeepAlive(relay)
				owner := weak.Make(relay)
				p.s.spec.TerminalOwner = &owner
				p.s.spec.GoalRecovery = NewShared(core.GoalRecoveryContext{
					State: core.GoalState{Capability: &core.GoalCapability{
						Version: 1, ControlMethod: "_session/goal", Actions: []string{"resume", "pause"},
					}},
				})
				requests, received := async.NewMpsc[CommandRequest](2)
				p.s.requests = received
				if stage == "full queue" {
					p.queue = newRuntimeEventQueue(1)
					p.s.events = RuntimeEventSenderFrom(p.queue)
					rtNoErr(p.s.events.TrySend(core.RuntimeEventWarning{}))
				}
				done := make(chan error, 1)
				go func() { _, err := p.s.serve(); done <- err }()
				resume := func(id string) {
					rtNoErr(requests.Send(t.Context(), CommandRequestGoalControl{RequestID: id, Action: core.GoalControlActionResume}))
				}
				var release func()
				if stage == "full queue" {
					resume("first")
					release = func() { p.queue.rx.TryRecv() }
				} else {
					resume("first")
					event, _ := p.queue.rx.Recv(t.Context())
					applied := event.(core.RuntimeEventNativeGoalResumeSent).Applied
					if stage == "queued resume" {
						resume("second")
						// A send racing cancellation may already be queued before serve returns.
						release = func() { p.queue.rx.TryRecv(); applied.Acknowledge() }
					} else {
						applied.Acknowledge()
						var frame struct {
							ID     json.RawMessage
							Method string
						}
						rtNoErr(json.Unmarshal([]byte(frames.next()), &frame))
						if frame.Method != "_session/goal" {
							t.Fatalf("unexpected request %s", frame.Method)
						}
						release = func() {
							p.send(map[string]any{"id": frame.ID, "error": map[string]any{"code": -32602, "message": "invalid params"}})
						}
					}
				}
				synctest.Wait()
				received.Close()
				rtNoErr(<-done)
				release()
				synctest.Wait()
				if event, ok, _ := p.queue.rx.TryRecv(); ok {
					t.Errorf("late event %T", event)
				}
			})
		})
	}
}
