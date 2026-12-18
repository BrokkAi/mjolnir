package worker

import (
	"errors"
	"testing"
)

// Both signals are ready when the loop wakes; the answer may win its select.
func TestPlanApprovalAtPromptEndWithBothReady(t *testing.T) {
	q := newPlanImplementationQueue()
	if err := q.send(PlanImplementation{plan: "approved"}); err != nil {
		t.Fatal(err)
	}
	answered := make(chan struct{}, 1)
	answered <- struct{}{}
	select {
	case <-q.ready():
	default:
		t.Fatal("approval not ready")
	}
	select {
	case <-answered:
	default:
		t.Fatal("answer not ready")
	}
	plan := q.atPromptEnd(false)
	if plan == nil || plan.plan != "approved" {
		t.Fatalf("plan = %#v", plan)
	}
	if err := q.send(PlanImplementation{plan: "next"}); err != nil {
		t.Fatalf("continuing turn rejected approval: %v", err)
	}
	if plan := q.atPromptEnd(false); plan == nil || plan.plan != "next" {
		t.Fatalf("next plan = %#v", plan)
	}
	if q.atPromptEnd(false) != nil {
		t.Fatal("unexpected plan")
	}
	if err := q.send(PlanImplementation{}); !errors.Is(err, errPlanImplementationClosed) {
		t.Fatalf("send after turn end: %v", err)
	}
}

func TestPlanApprovalRacingPromptEnd(t *testing.T) {
	for range 1000 {
		q := newPlanImplementationQueue()
		start := make(chan struct{})
		sent := make(chan error, 1)
		go func() { <-start; sent <- q.send(PlanImplementation{plan: "approved"}) }()
		close(start)
		plan := q.atPromptEnd(false)
		err := <-sent
		if err == nil && (plan == nil || plan.plan != "approved") {
			t.Fatal("accepted approval was lost")
		}
		if err != nil && (!errors.Is(err, errPlanImplementationClosed) || plan != nil) {
			t.Fatalf("plan=%#v err=%v", plan, err)
		}
	}
}

func TestPlanApprovalCancellationClosesAndReportsPending(t *testing.T) {
	q := newPlanImplementationQueue()
	if err := q.send(PlanImplementation{plan: "approved"}); err != nil {
		t.Fatal(err)
	}
	if n := q.close(); n != 1 {
		t.Fatalf("pending approvals = %d", n)
	}
	if err := q.send(PlanImplementation{}); !errors.Is(err, errPlanImplementationClosed) {
		t.Fatalf("send after cancel: %v", err)
	}
	if plan := q.atPromptEnd(false); plan != nil {
		t.Fatalf("cancelled approval returned: %#v", plan)
	}
}

func TestPlanApprovalRemainsOpenForContinuingTurn(t *testing.T) {
	q := newPlanImplementationQueue()
	if plan := q.atPromptEnd(true); plan != nil {
		t.Fatalf("unexpected plan: %#v", plan)
	}
	if err := q.send(PlanImplementation{plan: "next"}); err != nil {
		t.Fatal(err)
	}
	if plan := q.atPromptEnd(false); plan == nil || plan.plan != "next" {
		t.Fatalf("plan = %#v", plan)
	}
}
