// Tests of answers written through acp.Responder, which Rust's
// responder.respond(..) returns the write result of: a permission answer the
// peer's transport did not take must not be recorded or reported as sent.

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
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
// until release is closed, then fails as a closed pipe does.
type stalledOutput struct {
	writing chan struct{}
	release chan struct{}
}

func (o stalledOutput) Write([]byte) (int, error) {
	select {
	case o.writing <- struct{}{}:
	default:
	}
	<-o.release
	return 0, io.ErrClosedPipe
}

func (stalledOutput) Close() error { return nil }

// serveRequest delivers one request to handler over a real connection whose
// output is output, and closes the connection when the test ends.
func serveRequest(t *testing.T, handler acp.Handler, output io.WriteCloser, method string, params any) {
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
				answer, _, _, _, err := d.guardianReview(ctx, &request, map[string]any{"command": "make deploy"})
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
				if _, ok := (<-events.receiver()).(core.RuntimeEventGuardianReviewed); !ok {
					t.Fatal("the review's journal entry was not sent")
				}
				return
			}
			if len(reviews) != 0 {
				t.Fatalf("a review the peer never received was recorded: %#v", reviews)
			}
			if free := events.availableCapacity(); free != 1 {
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
				return d.planReview(ctx, &request, *plan, value)
			}
			params := planPermission(t, "The approved plan", []string{"exit-plan-auto", "reject"})
			serveRequest(t, handler, responderOutput{refuse: scenario.refuse}, "session/request_permission", params)
			var form core.ElicitationRequest
			for found := false; !found; {
				select {
				case event := <-events.receiver():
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
// waits a cancel, a withdrawal and a presence change must still go through:
// the write is never made under the lock that withdraws turns. When the
// harness gives up, the review is not recorded and its slot goes back.
func TestAGuardianAnswerStalledOnTheHarnessDoesNotHoldTheWithdrawalLock(t *testing.T) {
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
		answer, _, _, _, err := d.guardianReview(ctx, &request, map[string]any{"command": "make deploy"})
		return answer, err
	}
	output := stalledOutput{writing: make(chan struct{}, 1), release: make(chan struct{})}
	serveRequest(t, handler, output, "session/request_permission", guardianReservationRequest())
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(output.release) }) }
	t.Cleanup(release)
	allowGuardianReview(t, endpoint)
	select {
	case <-output.writing:
	case <-time.After(10 * time.Second):
		t.Fatal("the guardian's answer was never written")
	}
	operations := make(chan string, 3)
	go func() {
		d.pending.beginWithdrawal()
		operations <- "beginWithdrawal"
		d.pending.withdrawToolPermissions()
		operations <- "withdrawToolPermissions"
		spec.OperatorAway.set(core.OperatorPresence{Revision: 1})
		operations <- "set"
	}()
	for range 3 {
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
	release()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the review did not end once the write failed")
	}
	if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 0 {
		t.Fatalf("a review the peer never received was recorded: %#v", reviews)
	}
	if free := events.availableCapacity(); free != 1 {
		t.Fatalf("the journal slot was not released: %d free", free)
	}
}
