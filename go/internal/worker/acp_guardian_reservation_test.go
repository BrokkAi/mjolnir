// Go-only test of the guardian review's event slot reservation, which stands
// in for Rust's Sender::reserve before the verdict is settled
// (mj-worker/src/acp/drive.rs, the guardian arm of `permission`).

package worker

import (
	"context"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type guardianReservationOutcome struct {
	answer   any
	answered bool
	err      error
}

// guardianReservationDriver is a bridge driver with a guardian that reviews
// through endpoint and reports to events, without a harness connection.
func guardianReservationDriver(t *testing.T, endpoint *GuardianEndpoint, events *runtimeEventQueue) (*bridgeDriver, *LaunchSpec) {
	t.Helper()
	spec := silentBridgeSpec(core.StallPolicy{})
	spec.Harness = core.HarnessKindKimi
	spec.ExecutionPolicy = core.ExecutionPolicyConfiguredApprovals
	spec.ApprovalChoices = core.DefaultApprovalChoices()
	spec.Cwd = t.TempDir()
	pending := spec.OperatorAway.pendingForBridgeWithSource(spec.Verdict, spec.TurnContext)
	t.Cleanup(pending.close)
	guardian := guardianForLaunch(&spec, endpoint)
	if guardian == nil {
		t.Fatal("the launch has no Mjolnir guardian")
	}
	return &bridgeDriver{
		spec:               &spec,
		events:             RuntimeEventSenderFrom(events),
		bridgeCtx:          context.Background(),
		taskCtx:            context.Background(),
		guardian:           guardian,
		pending:            &pending,
		permissionIDPrefix: core.ToolPermissionIDPrefix + "reservation-",
		nativeAgents:       NewShared(NativeAgentRouter{}),
	}, &spec
}

// stopTestTurn stops the bridge's current turn, which no reply may be holding.
func stopTestTurn(t *testing.T, pending *PendingElicitations) *approvalTurn {
	t.Helper()
	turn, _, written, err := pending.tryStop("", nil)
	if err != nil || written != nil {
		t.Fatalf("the turn did not stop: reply being written %t, error %v", written != nil, err)
	}
	return turn
}

func guardianReservationRequest() *schema.RequestPermissionRequest {
	title := "make deploy"
	return &schema.RequestPermissionRequest{
		SessionID: "session",
		ToolCall:  schema.ToolCallUpdate{ToolCallID: "call-deploy", Title: &title},
		Options: []schema.PermissionOption{
			{OptionID: "approve", Name: "Approve once", Kind: schema.PermissionOptionKindAllowOnce},
			{OptionID: "reject", Name: "Reject", Kind: schema.PermissionOptionKindRejectOnce},
		},
	}
}

func startGuardianReservationReview(d *bridgeDriver) <-chan guardianReservationOutcome {
	done := make(chan guardianReservationOutcome, 1)
	go func() {
		answer, _, _, answered, err := d.guardianReview(context.Background(), d.pending.approvalTurn(), guardianReservationRequest(),
			map[string]any{"command": "make deploy"})
		done <- guardianReservationOutcome{answer: answer, answered: answered, err: err}
	}()
	return done
}

func awaitGuardianReservationOutcome(t *testing.T, done <-chan guardianReservationOutcome) guardianReservationOutcome {
	t.Helper()
	select {
	case outcome := <-done:
		return outcome
	case <-time.After(10 * time.Second):
		t.Fatal("the guardian review did not answer")
		return guardianReservationOutcome{}
	}
}

// awaitReservationWait waits until a sender is waiting for room in a
// bounded channel. Nothing else in this test reserves, so that sender is the
// guardian review.
func awaitReservationWait(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	buffer := make([]byte, 1<<20)
	for {
		stacks := string(buffer[:runtime.Stack(buffer, true)])
		if strings.Contains(stacks, "async.MpscSender[...].Reserve(") && strings.Contains(stacks, ").guardianReview(") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the guardian review never waited for an event slot")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func allowGuardianReview(t *testing.T, endpoint *GuardianEndpoint) {
	t.Helper()
	request := guardianWaitForRequest(t, endpoint)
	endpoint.Complete(core.GuardianReviewResult{
		RequestID: request.RequestID,
		Decision:  core.GuardianReviewOutcomeAllow{Stage: "utility_llm"},
	})
}

// A verdict is recorded only once its journal entry has a slot in the
// relay's event queue, and every reserved slot is used or given back: a
// withdrawal while the queue is full, a withdrawal the settle finds, and a
// stopped coordinator all answer without recording the review.
func TestAGuardianVerdictIsRecordedOnlyWithItsEventSlot(t *testing.T) {
	cancelled := cancelledPermissionResponse()

	t.Run("withdrawn while the queue is full", func(t *testing.T) {
		endpoint := &GuardianEndpoint{}
		events := newRuntimeEventQueue(1)
		if err := events.TrySend(core.RuntimeEventNotice{Message: "queued"}); err != nil {
			t.Fatal(err)
		}
		d, spec := guardianReservationDriver(t, endpoint, events)
		done := startGuardianReservationReview(d)
		allowGuardianReview(t, endpoint)
		awaitReservationWait(t)
		stopTestTurn(t, d.pending).cancelSent()
		outcome := awaitGuardianReservationOutcome(t, done)
		if outcome.err != nil || !outcome.answered || !reflect.DeepEqual(outcome.answer, cancelled) {
			t.Fatalf("answer %#v, answered %t, error %v", outcome.answer, outcome.answered, outcome.err)
		}
		if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 0 {
			t.Fatalf("recorded %#v", reviews)
		}
		if available := events.AvailableCapacity(); available != 0 {
			t.Fatalf("%d slots free, want 0", available)
		}
		if queued := events.rx.Len(); queued != 1 {
			t.Fatalf("%d events queued, want only the one already there", queued)
		}
	})

	t.Run("the settle finds the turn withdrawn", func(t *testing.T) {
		endpoint := &GuardianEndpoint{}
		events := newRuntimeEventQueue(1)
		d, spec := guardianReservationDriver(t, endpoint, events)
		done := startGuardianReservationReview(d)
		request := guardianWaitForRequest(t, endpoint)
		// Stopped, but session/cancel is not sent yet, so the review has not
		// been told: only the commit sees it.
		stopTestTurn(t, d.pending)
		endpoint.Complete(core.GuardianReviewResult{
			RequestID: request.RequestID,
			Decision:  core.GuardianReviewOutcomeAllow{Stage: "utility_llm"},
		})
		outcome := awaitGuardianReservationOutcome(t, done)
		if outcome.err != nil || !outcome.answered || !reflect.DeepEqual(outcome.answer, cancelled) {
			t.Fatalf("answer %#v, answered %t, error %v", outcome.answer, outcome.answered, outcome.err)
		}
		if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 0 {
			t.Fatalf("recorded %#v", reviews)
		}
		if queued := events.rx.Len(); queued != 0 {
			t.Fatalf("%d events queued", queued)
		}
		// The reserved slot was given back.
		if available := events.AvailableCapacity(); available != 1 {
			t.Fatalf("%d slots free, want 1", available)
		}
	})

	t.Run("the coordinator stopped", func(t *testing.T) {
		endpoint := &GuardianEndpoint{}
		events := newRuntimeEventQueue(1)
		d, spec := guardianReservationDriver(t, endpoint, events)
		done := startGuardianReservationReview(d)
		request := guardianWaitForRequest(t, endpoint)
		events.rx.Drop()
		endpoint.Complete(core.GuardianReviewResult{
			RequestID: request.RequestID,
			Decision:  core.GuardianReviewOutcomeAllow{Stage: "utility_llm"},
		})
		outcome := awaitGuardianReservationOutcome(t, done)
		if outcome.err == nil || !reflect.DeepEqual(outcome.err, error(relayEventChannelError())) {
			t.Fatalf("answer %#v, error %v; want the relay event channel error", outcome.answer, outcome.err)
		}
		if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 0 {
			t.Fatalf("recorded %#v", reviews)
		}
	})

	t.Run("control: a verdict with a slot is recorded", func(t *testing.T) {
		endpoint := &GuardianEndpoint{}
		events := newRuntimeEventQueue(1)
		d, spec := guardianReservationDriver(t, endpoint, events)
		done := startGuardianReservationReview(d)
		allowGuardianReview(t, endpoint)
		outcome := awaitGuardianReservationOutcome(t, done)
		if outcome.err != nil || !outcome.answered || reflect.DeepEqual(outcome.answer, cancelled) {
			t.Fatalf("answer %#v, answered %t, error %v", outcome.answer, outcome.answered, outcome.err)
		}
		if reviews := spec.TurnContext.PriorGuardianReviews(); len(reviews) != 1 {
			t.Fatalf("recorded %#v", reviews)
		}
		if _, ok := recvTest(events.rx).(core.RuntimeEventGuardianReviewed); !ok {
			t.Fatal("the review's journal entry was not sent")
		}
	})
}
