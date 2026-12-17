// Tests of answers written through acp.Responder, which Rust's
// responder.respond(..) returns the write result of: a permission answer the
// peer's transport did not take must not be recorded or reported as sent.

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	acp "github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// responderOutput is the peer's end of a connection: it takes every frame
// the worker writes, or refuses them all.
type responderOutput struct{ refuse bool }

func (o responderOutput) Write(data []byte) (int, error) {
	if o.refuse {
		return 0, errors.New("the peer's transport is gone")
	}
	return len(data), nil
}

func (responderOutput) Close() error { return nil }

// stalledOutput is a harness that stopped reading its stdin: Write waits
// until the output is released or closed, then fails as a closed pipe does.
type stalledOutput struct {
	writing chan struct{}
	freed   chan struct{}
	once    sync.Once
}

func newStalledOutput() *stalledOutput {
	return &stalledOutput{writing: make(chan struct{}, 1), freed: make(chan struct{})}
}

func (o *stalledOutput) Write([]byte) (int, error) {
	select {
	case o.writing <- struct{}{}:
	default:
	}
	<-o.freed
	return 0, io.ErrClosedPipe
}

// release lets the stalled write fail.
func (o *stalledOutput) release() { o.once.Do(func() { close(o.freed) }) }

// Close fails a write in flight, as closing a pipe does.
func (o *stalledOutput) Close() error {
	o.release()
	return nil
}

// recordingOutput is a harness that reads everything and keeps the frames
// in the order they were written.
type recordingOutput struct {
	mu     sync.Mutex
	frames []string
}

func (o *recordingOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			o.frames = append(o.frames, line)
		}
	}
	return len(data), nil
}

func (*recordingOutput) Close() error { return nil }

// index is the position of the first frame containing text, or -1.
func (o *recordingOutput) index(text string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	for position, frame := range o.frames {
		if strings.Contains(frame, text) {
			return position
		}
	}
	return -1
}

// guardianHandler reviews each request with d's guardian and closes returned
// when the review ends.
func guardianHandler(d *bridgeDriver, returned chan struct{}) acp.Handler {
	return func(ctx context.Context, _ string, params json.RawMessage) (any, error) {
		defer close(returned)
		var request schema.RequestPermissionRequest
		if err := json.Unmarshal(params, &request); err != nil {
			return nil, err
		}
		answer, _, _, _, err := d.guardianReview(ctx, d.pending.approvals(), &request, map[string]any{"command": "make deploy"})
		return answer, err
	}
}

// serveRequest delivers one request to handler over a real connection whose
// output is output, and closes the connection when the test ends.
func serveRequest(t *testing.T, handler acp.Handler, output io.WriteCloser, method string, params any) *acp.Connection {
	t.Helper()
	reader, writer := io.Pipe()
	connection := acp.Connect(reader, output, handler, nil)
	t.Cleanup(func() {
		_ = writer.Close()
		_ = connection.Close()
	})
	encoded, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = writer.Write(append(encoded, '\n')) }()
	return connection
}

// A guardian allow is recorded, and its journal slot used, only when the
// peer's transport took the answer; otherwise the review is not remembered
// and the slot goes back (Rust: `answered.is_ok()` in the settle).
func TestAGuardianAllowIsRecordedOnlyWhenItsAnswerIsWritten(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		refuse   bool
		recorded bool
	}{
		{"the peer takes the answer", false, true},
		{"the peer's transport fails", true, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			endpoint := &GuardianEndpoint{}
			events := newRuntimeEventQueue(1)
			d, spec := guardianReservationDriver(t, endpoint, events)
			returned := make(chan struct{})
			handler := func(ctx context.Context, _ string, params json.RawMessage) (any, error) {
				defer close(returned)
				var request schema.RequestPermissionRequest
				if err := json.Unmarshal(params, &request); err != nil {
					return nil, err
				}
				answer, _, _, _, err := d.guardianReview(ctx, d.pending.approvals(), &request, map[string]any{"command": "make deploy"})
				return answer, err
			}
			serveRequest(t, handler, responderOutput{refuse: scenario.refuse}, "session/request_permission", guardianReservationRequest())
			allowGuardianReview(t, endpoint)
			select {
			case <-returned:
			case <-time.After(10 * time.Second):
				t.Fatal("the guardian review did not answer")
			}
			reviews := spec.TurnContext.PriorGuardianReviews()
			if scenario.recorded {
				if len(reviews) != 1 {
					t.Fatalf("recorded %#v", reviews)
				}
				if _, ok := recvTest(events.rx).(core.RuntimeEventGuardianReviewed); !ok {
					t.Fatal("the review's journal entry was not sent")
				}
				return
			}
			if len(reviews) != 0 {
				t.Fatalf("a review the peer never received was recorded: %#v", reviews)
			}
			if free := events.AvailableCapacity(); free != 1 {
				t.Fatalf("the journal slot was not released: %d free", free)
			}
		})
	}
}

// The handoff to the implementing prompt is told whether the plan answer was
// written, so a prompt whose permission response never reached Claude fails
// instead of restoring the mode of a plan Claude was not told it may run.
func TestPlanHandoffReportsWhetherTheAnswerWasWritten(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		refuse    bool
		delivered bool
	}{
		{"the peer takes the answer", false, true},
		{"the peer's transport fails", true, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			spec := acpDriveSpec("plan-responder", core.HarnessKindClaude, core.ExecutionPolicyUnconstrained, "/workspace")
			events := newRuntimeEventQueue(16)
			pending := spec.OperatorAway.pendingForBridgeWithSource(spec.Verdict, spec.TurnContext)
			t.Cleanup(pending.close)
			implementations := newPlanImplementationQueue()
			slot := &PlanImplementationSlot{}
			value, unlock := slot.Lock()
			*value = implementations
			unlock()
			d := &bridgeDriver{
				spec:               &spec,
				events:             RuntimeEventSenderFrom(events),
				bridgeCtx:          context.Background(),
				taskCtx:            context.Background(),
				pending:            &pending,
				enforcement:        sessionEnforcement(&spec),
				planSlot:           slot,
				permissionIDPrefix: toolPermissionIDPrefix + "responder-",
				nativeAgents:       NewShared(NativeAgentRouter{}),
			}
			handler := func(ctx context.Context, _ string, params json.RawMessage) (any, error) {
				var request schema.RequestPermissionRequest
				if err := json.Unmarshal(params, &request); err != nil {
					return nil, err
				}
				plan := planPermissionRecognize(&request, core.HarnessKindClaude)
				if plan == nil {
					return nil, errors.New("not a plan permission request")
				}
				value, err := jsonvalue.Parse(params)
				if err != nil {
					return nil, err
				}
				return d.planReview(ctx, d.pending.approvals(), &request, *plan, value)
			}
			params := planPermission(t, "The approved plan", []string{"exit-plan-auto", "reject"})
			serveRequest(t, handler, responderOutput{refuse: scenario.refuse}, "session/request_permission", params)
			var form core.ElicitationRequest
			for found := false; !found; {
				select {
				case <-events.rx.Ready():
					event, _, _ := events.rx.TryRecv()
					if requested, ok := event.(core.RuntimeEventElicitationRequested); ok {
						form, found = requested.Request, true
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the plan review was not offered")
				}
			}
			if err := resolvePendingElicitation(&pending, form.ID, planImplement()); err != nil {
				t.Fatal(err)
			}
			select {
			case <-implementations.ready():
			case <-time.After(10 * time.Second):
				t.Fatal("no plan implementation was handed off")
			}
			implementation, ok := implementations.take()
			if !ok {
				t.Fatal("the handoff signalled with nothing queued")
			}
			select {
			case delivered, open := <-implementation.permissionSent:
				if !open || delivered != scenario.delivered {
					t.Fatalf("delivered = %t (open %t), want %t", delivered, open, scenario.delivered)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the handoff was never told whether the answer was written")
			}
		})
	}
}

// A guardian answer waits for a harness that stopped reading, and while it
// waits the withdrawal check and presence changes must remain responsive.
// The write is never made under the lock that withdraws turns. When the
// harness gives up, the review is not recorded and its slot goes back.
func TestAGuardianAnswerStalledOnTheHarnessDoesNotHoldTheWithdrawalLock(t *testing.T) {
	endpoint := &GuardianEndpoint{}
	events := newRuntimeEventQueue(1)
	d, spec := guardianReservationDriver(t, endpoint, events)
	returned := make(chan struct{})
	output := newStalledOutput()
	t.Cleanup(output.release)
	serveRequest(t, guardianHandler(d, returned), output, "session/request_permission", guardianReservationRequest())
	allowGuardianReview(t, endpoint)
	select {
	case <-output.writing:
	case <-time.After(10 * time.Second):
		t.Fatal("the guardian's answer was never written")
	}
	operations := make(chan string, 2)
	go func() {
		if _, writing, err := d.pending.beginWithdrawal(nil, "", nil); err != nil || writing == nil {
			t.Errorf("expected a pending write, got %v, %v", writing, err)
		}
		operations <- "beginWithdrawal"
		spec.OperatorAway.set(core.OperatorPresence{Revision: 1})
		operations <- "set"
	}()
	for range 2 {
		select {
		case <-operations:
		case <-time.After(10 * time.Second):
			t.Fatal("a withdrawal waits on the guardian's stalled answer")
		}
	}
	select {
	case <-returned:
		t.Fatal("the review returned before its answer was written")
	default:
	}
	output.release()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the review did not end once the write failed")
	}
	if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 0 {
		t.Fatalf("a review the peer never received was recorded: %#v", reviews)
	}
	if free := events.AvailableCapacity(); free != 1 {
		t.Fatalf("the journal slot was not released: %d free", free)
	}
}

// turnWithdrawn is whether the bridge's turn has been withdrawn.
func turnWithdrawn(d *bridgeDriver) bool {
	state := d.pending.bridge.owner.lockState()
	defer d.pending.bridge.owner.mu.Unlock()
	return state.bridges[d.pending.bridge.id].stop != nil
}

func TestDelayedPromptCancelLeavesTheSuccessorAlone(t *testing.T) {
	for _, change := range []string{"prompt answered", "native successor"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pending := DefaultPendingElicitations()
				spec := acpDriveSpec("codex", core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, "/workspace")
				s := servedSession{spec: &spec, pending: &pending}
				active := make(chan asyncResult[promptAnswer], 1)
				withdrawn, finish := pending.approvals().beginReview().settleAllow(t.Context())
				if withdrawn {
					t.Fatal("the permission must be approved")
				}
				const id = toolPermissionIDPrefix + "delayed"
				answer := pending.approvals().register(pendingTestQuestion(id), "", AwayRequestTool{Value: "command"})
				plan := pending.approvals().register(pendingTestQuestion("plan-review-1"), "", AwayRequestPlan{})
				done := make(chan error, 1)
				go func() {
					_, err := s.cancelPromptTurn(active, id)
					done <- err
				}()
				synctest.Wait()
				if change == "prompt answered" {
					active <- asyncResult[promptAnswer]{}
				} else {
					// The execution update can precede delivery of the prompt reply.
					live, unlock := spec.GoalRecovery.Lock()
					id := "next"
					live.State.Execution = &core.GoalExecution{Version: 1, Status: "running", TurnID: &id}
					unlock()
				}
				finish()
				if err := <-done; !errors.Is(err, errPromptEnded) {
					t.Fatalf("expected a stale stop, got %v", err)
				}
				if acpTestsAnswerState(answer) != "empty" || pending.remove(id) == nil {
					t.Fatal("a stale Cancel claimed or answered the permission")
				}
				if acpTestsAnswerState(plan) != "empty" || pending.remove("plan-review-1") == nil {
					t.Fatal("a stale Cancel closed the plan review")
				}
				if change == "prompt answered" && len(active) != 1 {
					t.Fatal("Stop consumed the prompt response")
				}
				ticket := pending.approvals().beginReview()
				if ticket == nil {
					t.Fatal("Stop withdrew the successor's permissions")
				}
				ticket.Close()
			})
		})
	}
}

func TestPermissionCancelOrdersRepliesOnBothSidesOfStop(t *testing.T) {
	codex, _, _ := bridgePlanRequest(t, core.HarnessKindCodex)
	claude, _, _ := bridgePlanRequest(t, core.HarnessKindClaude)
	allow := core.ElicitationResponse{Action: core.ElicitationResponseAccept,
		Content: map[string]core.ElicitationValue{"choice": core.ElicitationValueString("approve")}}
	const permission = "session/request_permission"
	for _, tc := range []struct {
		name    string
		harness core.HarnessKind
		method  string
		request any
		answer  core.ElicitationResponse
	}{
		{"tool", core.HarnessKindKimi, permission, guardianReservationRequest(), allow},
		{"Codex plan", core.HarnessKindCodex, permission, codex, planImplement()},
		{"Claude plan", core.HarnessKindClaude, permission, claude, planImplement()},
		{"Grok plan", core.HarnessKindGrok, "x.ai/exit_plan_mode", map[string]any{"plan_content": "Build"}, planImplement()},
		{"automatic", core.HarnessKindCodex, permission, guardianReservationRequest(), core.ElicitationResponse{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				events := newRuntimeEventQueue(1)
				d, spec := guardianReservationDriver(t, &GuardianEndpoint{}, events)
				spec.Harness = tc.harness
				automatic := tc.answer.Action == ""
				if automatic {
					spec.ExecutionPolicy = core.ExecutionPolicyUnconstrained
				}
				d.guardian = nil
				d.agentOutputCount = &AgentOutputCount{}
				d.toolContent = &ToolCallContentInput{}
				d.planSlot = &PlanImplementationSlot{}
				d.enforcement = sessionEnforcement(spec)
				output := newStalledOutput()
				serveRequest(t, d.handle, output, tc.method, tc.request)
				var slot *RuntimeEventPermit
				if automatic {
					<-output.writing
				} else {
					<-events.rx.Ready()
					event, _, _ := events.rx.TryRecv()
					form := event.(core.RuntimeEventElicitationRequested).Request
					// Hold the resolution in the worker until Stop has seen
					// the queued approval, before the harness write starts.
					var err error
					slot, err = d.events.Reserve(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if err := d.pending.resolve(form.ID, tc.answer); err != nil {
						slot.Release()
						t.Fatal(err)
					}
				}
				_, writing, err := d.pending.beginWithdrawal(nil, "", nil)
				if slot != nil {
					slot.Release()
				}
				if err != nil || writing == nil || turnWithdrawn(d) {
					t.Fatalf("Stop overtook the approval: %v", err)
				}
				if !automatic {
					<-output.writing
				}
				synctest.Wait()
				select {
				case <-writing:
					t.Fatal("Stop overtook the stalled approval write")
				default:
				}
				output.release()
				<-writing
				stop, waiting, err := d.pending.beginWithdrawal(nil, "", nil)
				if err != nil || waiting != nil || !turnWithdrawn(d) {
					t.Fatalf("failed write did not release Stop: %v", err)
				}
				if !automatic {
					events.rx.TryRecv() // resolution of the first form
				}

				// The same request arriving after Stop must wait, even if
				// the next turn begins before the interrupt is sent.
				late := &recordingOutput{}
				connection := serveRequest(t, d.handle, late, tc.method, tc.request)
				synctest.Wait()
				stop.end()
				synctest.Wait()
				if late.index(`"result"`) >= 0 || events.rx.Len() != 0 {
					t.Error("late request published a form or answered before the interrupt")
				}
				session := servedSession{ctx: t.Context(), connection: connection, sessionID: "session"}
				if err := session.finishCancel(stop); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if late.index("session/cancel") != 0 || late.index(`"cancelled"`) != 1 || events.rx.Len() != 0 {
					t.Fatalf("want only Stop followed by cancellation, got %q and %d events", late.frames, events.rx.Len())
				}
			})
		})
	}
}

// A turn's `session/cancel` follows a verdict that settled before the turn
// was withdrawn: the verdict is stopped between its settlement and its write,
// the cancel starts, and only once the verdict is written may the cancel be.
func TestACancelWaitsForAnApprovedGuardianAnswerBeforeSendingSessionCancel(t *testing.T) {
	endpoint := &GuardianEndpoint{}
	events := newRuntimeEventQueue(1)
	d, spec := guardianReservationDriver(t, endpoint, events)
	settled := make(chan struct{})
	proceed := make(chan struct{})
	var proceedOnce sync.Once
	d.respond = func(ctx context.Context, value any) error {
		close(settled)
		<-proceed
		return respondToRequest(ctx, value)
	}
	returned := make(chan struct{})
	output := &recordingOutput{}
	connection := serveRequest(t, guardianHandler(d, returned), output, "session/request_permission", guardianReservationRequest())
	// Cleanups run last in, first out: the verdict is released before the
	// connection closes, so a failed test does not hang on it.
	t.Cleanup(func() { proceedOnce.Do(func() { close(proceed) }) })
	allowGuardianReview(t, endpoint)
	select {
	case <-settled:
	case <-time.After(10 * time.Second):
		t.Fatal("the guardian's verdict never settled")
	}
	terminals, err := NewTerminalRegistry(d.events)
	if err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan error, 1)
	go func() {
		s := servedSession{ctx: t.Context(), spec: spec, connection: connection, sessionID: "session", terminals: terminals, pending: d.pending}
		_, err := s.cancelPromptTurn(nil, "")
		cancelled <- err
	}()
	select {
	case err := <-cancelled:
		t.Fatalf("the cancel finished before the settled verdict was written: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if turnWithdrawn(d) {
		t.Fatal("the turn was withdrawn before the approved reply was written")
	}
	if at := output.index("session/cancel"); at >= 0 {
		t.Fatalf("session/cancel was written before the verdict: frame %d", at)
	}
	proceedOnce.Do(func() { close(proceed) })
	select {
	case err := <-cancelled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancel did not finish once the verdict was written")
	}
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the review did not end")
	}
	if !turnWithdrawn(d) {
		t.Fatal("the cancel returned without withdrawing the turn")
	}
	verdict, cancel := output.index(`"result"`), output.index("session/cancel")
	if verdict < 0 || cancel < 0 || verdict > cancel {
		t.Fatalf("verdict at frame %d, cancel at frame %d: %q", verdict, cancel, output.frames)
	}
	if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 1 {
		t.Fatalf("the written verdict was not recorded: %#v", reviews)
	}
}

// Closing the connection frees a guardian answer stalled on the harness and
// the cancel that waits for it, so neither outlives the connection.
func TestClosingTheConnectionEndsAStalledGuardianAnswerAndTheCancelWaitingOnIt(t *testing.T) {
	endpoint := &GuardianEndpoint{}
	events := newRuntimeEventQueue(1)
	d, spec := guardianReservationDriver(t, endpoint, events)
	returned := make(chan struct{})
	output := newStalledOutput()
	t.Cleanup(output.release)
	connection := serveRequest(t, guardianHandler(d, returned), output, "session/request_permission", guardianReservationRequest())
	allowGuardianReview(t, endpoint)
	select {
	case <-output.writing:
	case <-time.After(10 * time.Second):
		t.Fatal("the guardian's answer was never written")
	}
	terminals, err := NewTerminalRegistry(d.events)
	if err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan error, 1)
	go func() {
		s := servedSession{ctx: t.Context(), spec: spec, connection: connection, sessionID: "session", terminals: terminals, pending: d.pending}
		_, err := s.cancelPromptTurn(nil, "")
		cancelled <- err
	}()
	select {
	case err := <-cancelled:
		t.Fatalf("the cancel finished while the verdict was still being written: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	_ = connection.Close()
	for _, ended := range []struct {
		name string
		done <-chan struct{}
	}{
		{"the review", returned},
		{"the cancel", func() <-chan struct{} {
			done := make(chan struct{})
			go func() {
				<-cancelled //nolint:errcheck // the closed connection fails its write; only its end is checked
				close(done)
			}()
			return done
		}()},
	} {
		select {
		case <-ended.done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s outlived the closed connection", ended.name)
		}
	}
	if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 0 {
		t.Fatalf("a review the peer never received was recorded: %#v", reviews)
	}
	if free := events.AvailableCapacity(); free != 1 {
		t.Fatalf("the journal slot was not released: %d free", free)
	}
}

// A cancel returns only once the verdict it waited for is in the history, not
// merely on the wire, and a verdict written to a harness that then ended the
// turn does not touch the next request's denial breaker (the epoch is read
// before the write).
func TestAGuardianVerdictIsRecordedBeforeTheCancelReturnsAndSparesTheNextRequestsBreaker(t *testing.T) {
	endpoint := &GuardianEndpoint{}
	events := newRuntimeEventQueue(1)
	d, spec := guardianReservationDriver(t, endpoint, events)
	written := make(chan struct{})
	proceed := make(chan struct{})
	var proceedOnce sync.Once
	d.afterVerdictWritten = func() {
		// A fast harness read the allow, finished the turn and began the
		// next one, whose guardian already denied twice.
		spec.TurnContext.Reset(nil, "the next request")
		spec.TurnContext.RecordGuardianReview(true)
		spec.TurnContext.RecordGuardianReview(true)
		close(written)
		<-proceed
	}
	returned := make(chan struct{})
	connection := serveRequest(t, guardianHandler(d, returned), &recordingOutput{}, "session/request_permission", guardianReservationRequest())
	t.Cleanup(func() { proceedOnce.Do(func() { close(proceed) }) })
	allowGuardianReview(t, endpoint)
	select {
	case <-written:
	case <-time.After(10 * time.Second):
		t.Fatal("the guardian's verdict was never written")
	}
	terminals, err := NewTerminalRegistry(d.events)
	if err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan error, 1)
	go func() {
		s := servedSession{ctx: t.Context(), spec: spec, connection: connection, sessionID: "session", terminals: terminals, pending: d.pending}
		_, err := s.cancelPromptTurn(nil, "")
		cancelled <- err
	}()
	select {
	case err := <-cancelled:
		t.Fatalf("the cancel returned before the written verdict was recorded: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	proceedOnce.Do(func() { close(proceed) })
	select {
	case err := <-cancelled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancel did not return once the verdict was recorded")
	}
	if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 1 {
		t.Fatalf("the cancel returned before the verdict was recorded: %#v", reviews)
	}
	<-returned
	// The stale allow neither reset the new request's streak nor entered its
	// window: one more denial is its third in a row.
	if !spec.TurnContext.RecordGuardianReview(true) {
		t.Fatal("the stale allow cleared the next request's denial streak")
	}
}
