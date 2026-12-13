// Port of mj-core/src/state/handback_machine/projection_model.rs.
//
// The core child projection against lagging stored turn facts and a live close.

package core

import (
	"encoding/json"
	"fmt"
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"reflect"
	"sync"
	"testing"
)

type projImage struct {
	newest              uint64
	answered            uint64
	closing             bool
	queued              bool
	failedDelivery      bool
	reminder            bool
	retry               bool
	daemonPredictsRetry bool
}

type projAction int

const (
	projActionAccept projAction = iota
	projActionComplete
	projActionClose
	projActionQueue
	projActionFailDelivery
	projActionReminder
	projActionArmRetry
	projActionPredictRetry
)

type projMutant int

const (
	projMutantNone projMutant = iota
	projMutantIgnoreNewest
	projMutantForgetStartedPrompt
	projMutantTreatUnknownAsEmpty
	projMutantCloseDoesNotOwn
	projMutantQueuedHidesClose
	projMutantFailedMessageChangesChild
	projMutantLoseReminderIdentity
	projMutantIgnoreWorkerRetry
	projMutantPredictWorkerRetry
)

type projectionModel struct {
	mutant projMutant
}

var projRecord = sync.OnceValue(func() SessionRecord {
	var record SessionRecord
	text := `{"id":"s","title":"session","harness_kind":"codex","last_profile":"p","bundle_id":"b","target_template_id":"t","state":"running","created_at":"now","updated_at":"now"}`
	if err := json.Unmarshal([]byte(text), &record); err != nil {
		panic(err)
	}
	return record
})

func projSummary() MaterializedSessionSummary {
	return MaterializedSessionSummary{
		SessionID:                         "s",
		AppliedEventOrdinal:               1,
		Execution:                         MaterializedExecutionStateIdle{},
		AgentMessageLatestContentOrdinals: []uint64{},
		InterruptionEventOrdinals:         []uint64{},
	}
}

func hbU64(value uint64) *uint64 { return &value }

func (m projectionModel) outcome(s projImage) *MaterializedTurnOutcome {
	if s.answered == 0 {
		return nil
	}
	outcome := &MaterializedTurnOutcome{
		CommandID:         "turn",
		TurnStartPosition: hbU64(1),
		CompletedOrdinal:  s.answered + 1,
		Outcome:           TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	if s.reminder && m.mutant != projMutantLoseReminderIdentity {
		outcome.CommandID = HandbackReminderCommandID(s.answered)
	}
	if !s.reminder {
		outcome.AnsweredThrough = hbU64(s.answered)
		outcome.AcceptedOrdinal = hbU64(s.answered)
	}
	return outcome
}

func (m projectionModel) handedBack(s projImage) bool {
	report := SubagentReport{}
	if s.newest > 0 {
		report.AwaitedOrdinal = hbU64(s.newest)
	}
	return HasHandedBack(false, &report, false, m.outcome(s), &Liveness{Known: true}, 0)
}

func (m projectionModel) project(s projImage, failed bool) ChildStatus {
	record := projRecord()
	summary := projSummary()
	answer := m.outcome(s)
	var lastCompleted *uint64
	if s.answered > 0 || m.mutant == projMutantTreatUnknownAsEmpty {
		lastCompleted = hbU64(1)
	}
	var awaited *uint64
	if !(s.newest == 0 ||
		m.mutant == projMutantIgnoreNewest ||
		(m.mutant == projMutantForgetStartedPrompt && s.newest == 2 && s.answered == 1)) {
		awaited = hbU64(s.newest)
	}
	report := SubagentReport{}
	if s.newest > 0 {
		report.AwaitedOrdinal = hbU64(s.newest)
	}
	liveness := Liveness{Known: true}
	reportState := ReportStateOf(false, &report, answer, &liveness, nil, 0)
	progress := Progress{
		LastCompletedOrdinal: lastCompleted,
		Report:               reportState,
		AwaitedOrdinal:       awaited,
		Answer:               answer,
		WaitingForWorker: (s.retry && m.mutant != projMutantIgnoreWorkerRetry) ||
			(s.daemonPredictsRetry && m.mutant == projMutantPredictWorkerRetry),
		ReportView: ReportViewUnloaded{},
	}
	closing := s.closing && m.mutant != projMutantCloseDoesNotOwn
	projected := SubagentStatusFor(&record, &summary, nil, nil, closing, &progress)
	if failed && m.mutant == projMutantFailedMessageChangesChild {
		return ChildStatus{State: "failed", Done: true}
	}
	if s.queued && m.mutant == projMutantQueuedHidesClose {
		return ChildStatus{State: "running"}
	}
	return InputStatus(&record, projected, s.queued)
}

func (m projectionModel) InitStates() []projImage {
	var states []projImage
	for _, ordinal := range []uint64{0, 1} {
		states = append(states, projImage{newest: ordinal, answered: ordinal})
	}
	return states
}

func (m projectionModel) Actions(s projImage) []projAction {
	var out []projAction
	if s.newest < 2 {
		out = append(out, projActionAccept)
	}
	if s.answered < s.newest {
		out = append(out, projActionComplete)
	}
	if !s.closing {
		out = append(out, projActionClose)
	}
	if !s.queued {
		out = append(out, projActionQueue)
	}
	if !s.failedDelivery {
		out = append(out, projActionFailDelivery)
	}
	if s.answered > 0 && !s.reminder {
		out = append(out, projActionReminder)
	}
	if s.answered > 0 && !s.retry {
		out = append(out, projActionArmRetry)
	}
	if !s.daemonPredictsRetry {
		out = append(out, projActionPredictRetry)
	}
	return out
}

func (m projectionModel) NextState(s projImage, action projAction) (projImage, bool) {
	n := s
	switch action {
	case projActionAccept:
		n.newest = 2
	case projActionComplete:
		n.answered = s.newest
	case projActionClose:
		n.closing = true
	case projActionQueue:
		n.queued = true
	case projActionFailDelivery:
		n.failedDelivery = true
	case projActionReminder:
		n.reminder = true
	case projActionArmRetry:
		n.retry = true
	case projActionPredictRetry:
		n.daemonPredictsRetry = true
	}
	return n, true
}

func (s projImage) Clone() projImage { return s }

func (s projImage) Key() string {
	return fmt.Sprintf("newest=%d answered=%d\nclosing=%t queued=%t failed=%t\nreminder=%t retry=%t predicted=%t\n", s.newest, s.answered, s.closing, s.queued, s.failedDelivery, s.reminder, s.retry, s.daemonPredictsRetry)
}

func (m projectionModel) Name() string { return "projection" }

func (m projectionModel) Moves(s projImage) iter.Seq2[string, projImage] {
	return func(yield func(string, projImage) bool) {
		for _, action := range m.Actions(s) {
			next, ok := m.NextState(s, action)
			if ok && !yield(fmt.Sprintf("action %d", action), next) {
				return
			}
		}
	}
}

func projInvariant(sys *modelcheck.System[projImage], name string, ok func(projImage) bool) {
	sys.Invariant(name, func(s projImage) error {
		if !ok(s) {
			return fmt.Errorf("%s failed", name)
		}
		return nil
	})
}

func (m projectionModel) system() *modelcheck.System[projImage] {
	sys := modelcheck.New(m.InitStates()...).Actor(m)
	projInvariant(sys, "newest_prompt_owed", func(s projImage) bool {
		return s.closing || s.newest == 0 || s.answered >= s.newest || !m.project(s, s.failedDelivery).Done
	})
	projInvariant(sys, "unknown_is_not_empty", func(s projImage) bool {
		return s.closing || s.newest != 0 || !m.project(s, s.failedDelivery).Done
	})
	projInvariant(sys, "answered_turn_can_finish", func(s projImage) bool {
		return s.closing || s.queued || s.retry || s.answered == 0 || s.answered < s.newest ||
			m.project(s, s.failedDelivery).Done
	})
	projInvariant(sys, "worker_retry_holds_completion", func(s projImage) bool {
		return s.closing || !s.retry || !m.project(s, s.failedDelivery).Done
	})
	projInvariant(sys, "status_and_handed_back_agree", func(s projImage) bool {
		return s.closing || s.queued || s.retry || m.handedBack(s) == m.project(s, false).Done
	})
	projInvariant(sys, "close_owns_child", func(s projImage) bool {
		return !s.closing || m.project(s, s.failedDelivery).State == "stopping"
	})
	projInvariant(sys, "failed_delivery_does_not_change_state", func(s projImage) bool {
		return !s.failedDelivery || reflect.DeepEqual(m.project(s, true), m.project(s, false))
	})
	return sys.Acyclic("acyclic")
}

// projViewHasFinished reuses the same production projection when a process
// model supplies a lagging view (Rust: view_has_finished).
func projViewHasFinished(newest, answered uint64) bool {
	return projectionModel{mutant: projMutantNone}.project(projImage{newest: newest, answered: answered}, false).Done
}

func TestChildProjectionProperties(t *testing.T) {
	t.Parallel()
	model := projectionModel{mutant: projMutantNone}
	res := model.system().Check(t, modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
}

func projCaught(t *testing.T, mutant projMutant, property string) {
	t.Helper()
	res := (projectionModel{mutant: mutant}).system().Explore(modelcheck.Options{})
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	if v, ok := res.Violation(property); !ok {
		t.Fatalf("mutant survived %s", property)
	} else {
		t.Log(modelcheck.FormatViolation(v))
	}
}

func TestNewestAcceptedPromptIsIgnoredMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantIgnoreNewest, "newest_prompt_owed")
}

func TestUnstartedChildIsTreatedAsFinishedMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantTreatUnknownAsEmpty, "unknown_is_not_empty")
}

func TestAdmittedCloseDoesNotOwnChildMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantCloseDoesNotOwn, "close_owns_child")
}

func TestQueuedMessageHidesClosingStateMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantQueuedHidesClose, "close_owns_child")
}

func TestFailedDeliveryRewritesChildStateMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantFailedMessageChangesChild, "failed_delivery_does_not_change_state")
}

func TestReminderTurnLosesOriginalAnswerMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantLoseReminderIdentity, "answered_turn_can_finish")
}

func TestWorkerRetryIsIgnoredMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantIgnoreWorkerRetry, "worker_retry_holds_completion")
}

func TestDaemonPredictsWorkerRetryMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantPredictWorkerRetry, "answered_turn_can_finish")
}

func TestStartedPromptRemovedFromOutstandingMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantForgetStartedPrompt, "newest_prompt_owed")
}

func TestStatusDisagreesWhenNewestIsIgnoredMutant(t *testing.T) {
	t.Parallel()
	projCaught(t, projMutantIgnoreNewest, "status_and_handed_back_agree")
}
