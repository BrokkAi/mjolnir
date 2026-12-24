// Port of mj-core/src/subagent/status.rs.
//
// Pure child state and finish identity projections.

package core

import "fmt"

// Start is how a child's first prompt stands. A nil Start is Rust's None.
//
//sumtype:decl
type Start interface {
	isStart()
}

// StartPending: the first prompt has not been submitted yet.
type StartPending struct{}

// StartSubmitted: the first prompt was accepted as turn TurnID.
type StartSubmitted struct{ TurnID uint64 }

// StartFailed: the first prompt failed with Message.
type StartFailed struct{ Message string }

func (StartPending) isStart()   {}
func (StartSubmitted) isStart() {}
func (StartFailed) isStart()    {}

// ReportView is the report the reader loaded for a child.
//
//sumtype:decl
type ReportView interface {
	isReportView()
}

// ReportViewUnloaded: the report was not loaded.
type ReportViewUnloaded struct{}

// ReportViewAbsent: the child has no report.
type ReportViewAbsent struct{}

// ReportViewPresent: the child has a report; View is its text, nil for none
// (Rust's Present(Option<&str>)).
type ReportViewPresent struct{ View *string }

func (ReportViewUnloaded) isReportView() {}
func (ReportViewAbsent) isReportView()   {}
func (ReportViewPresent) isReportView()  {}

// ProgressFailure is the state and reason of a child's failure.
type ProgressFailure struct {
	State  string
	Reason string
}

// Progress is what is known of a child's turns and report.
type Progress struct {
	// FinishedSpan is Rust's Option<(u64, u64)>: the start position and
	// completion ordinal of the last finished turn.
	FinishedSpan         *[2]uint64
	LastCompletedOrdinal *uint64
	Report               ReportState
	AwaitedOrdinal       *uint64
	Answer               *MaterializedTurnOutcome
	WaitingForWorker     bool
	Failure              *ProgressFailure
	WakeError            bool
	ReportView           ReportView
}

// AwaitingPrompt: no recorded completion is distinct from an answered prompt.
// A newer accepted prompt also stays outstanding until its own outcome
// arrives. submitted is Rust's Option<u64>.
func (p *Progress) AwaitingPrompt(submitted *uint64) bool {
	if p.LastCompletedOrdinal == nil {
		return true
	}
	ordinals := make([]uint64, 0, 2)
	if p.AwaitedOrdinal != nil {
		ordinals = append(ordinals, *p.AwaitedOrdinal)
	}
	if submitted != nil {
		ordinals = append(ordinals, *submitted)
	}
	for _, ordinal := range ordinals {
		if p.Answer == nil || !p.Answer.Answers(ordinal) {
			return true
		}
	}
	return false
}

// FinishIdentity is finish_identity: output is Rust's Option<&str>.
func FinishIdentity(state string, output *string, progress *Progress) SubagentFinishIdentity {
	if !progress.WakeError && progress.FinishedSpan != nil {
		return SubagentFinishIdentity{
			Kind:             SubagentFinishIdentityTurn,
			StartPosition:    progress.FinishedSpan[0],
			CompletedOrdinal: progress.FinishedSpan[1],
			State:            state,
		}
	}
	return SubagentFinishIdentity{
		Kind:                 SubagentFinishIdentityTerminal,
		State:                state,
		Detail:               cloneStringPtr(output),
		LastCompletedOrdinal: progress.LastCompletedOrdinal,
	}
}

// ChildStatus is a child's state, the output its parent reads, and whether
// the child is done.
type ChildStatus struct {
	State  string
	Output *string
	Done   bool
}

// SubagentStatusFor is subagent_status (the name SubagentStatus is taken). An admitted close owns the child until
// it stops; an idle stored summary alone cannot establish that its newest
// prompt was answered. record, summary, start and finishedTurnMessage are
// Rust's Options.
func SubagentStatusFor(
	record *SessionRecord,
	summary *MaterializedSessionSummary,
	start Start,
	finishedTurnMessage *string,
	closing bool,
	progress *Progress,
) ChildStatus {
	return SubagentStatusForObserved(record, summary, start, finishedTurnMessage, closing, progress, false)
}
func SubagentStatusForObserved(record *SessionRecord, summary *MaterializedSessionSummary, start Start, finishedTurnMessage *string, closing bool, progress *Progress, autoSuspended bool) ChildStatus {
	if autoSuspended && !closing && record != nil {
		copy := *record
		copy.State = SessionStateParked
		record = &copy
	}
	if record != nil && record.State == SessionStateStartupCleanup {
		return ChildStatus{"stopping", cloneStringPtr(record.LastError), false}
	}
	if closing && record != nil && record.State != SessionStateStopped {
		return ChildStatus{"stopping", nil, false}
	}
	if record != nil && record.IsCleanlyStopped() {
		return ChildStatus{"stopped", nil, true}
	}
	var recordedCause *string
	if record != nil && record.State == SessionStateError {
		recordedCause = cloneStringPtr(record.LastError)
	}
	if failed, ok := start.(StartFailed); ok {
		message := failed.Message
		if recordedCause != nil {
			message = *recordedCause
		}
		return ChildStatus{"error", &message, true}
	}
	if record != nil && record.State == SessionStateParked && progress.WakeError && progress.Failure != nil {
		reason := progress.Failure.Reason
		return ChildStatus{progress.Failure.State, &reason, true}
	}
	_, startPending := start.(StartPending)
	var lifecycle *SessionState
	if record != nil {
		lifecycle = &record.State
	}
	idle := func(summary *MaterializedSessionSummary) bool {
		_, executionIdle := summary.Execution.(MaterializedExecutionStateIdle)
		return (lifecycle != nil && *lifecycle == SessionStateParked) || executionIdle
	}
	var submitted *uint64
	if status, ok := start.(StartSubmitted); ok {
		turnID := status.TurnID
		submitted = &turnID
	}
	awaitingPrompt := progress.AwaitingPrompt(submitted)
	switch {
	case lifecycle == nil:
		return ChildStatus{"stopped", nil, true}
	case *lifecycle == SessionStateError:
		return ChildStatus{"error", recordedCause, true}
	case *lifecycle == SessionStateLost && startPending:
		// The startup queue settles the first input of a lost child as failed,
		// and that failure is the one finish its parent is told.
		return ChildStatus{"stopping", nil, false}
	case *lifecycle == SessionStateLost:
		return ChildStatus{"lost", nil, true}
	case *lifecycle == SessionStateStopped || *lifecycle == SessionStateDestroyedWithDataLoss:
		return ChildStatus{"stopped", nil, true}
	case *lifecycle == SessionStateClosing || *lifecycle == SessionStateDestroying:
		return ChildStatus{"stopping", nil, false}
	case *lifecycle == SessionStateProvisioning && (summary == nil || startPending):
		return ChildStatus{"preparing", nil, false}
	case startPending:
		return ChildStatus{"running", nil, false}
	}
	if summary == nil {
		return ChildStatus{"preparing", nil, false}
	}
	if !idle(summary) {
		return ChildStatus{"running", cloneStringPtr(summary.LastAgentMessage), false}
	}
	reportOwed := false
	switch progress.Report.(type) {
	case ReportStatePending, ReportStateHeld:
		reportOwed = true
	case ReportStateDelivered, ReportStateFallback:
	}
	if progress.WaitingForWorker || awaitingPrompt || reportOwed {
		return ChildStatus{"running", cloneStringPtr(summary.LastAgentMessage), false}
	}
	_, present := progress.ReportView.(ReportViewPresent)
	if delivered, ok := progress.Report.(ReportStateDelivered); present && progress.Failure != nil {
		reason := progress.Failure.Reason
		return ChildStatus{progress.Failure.State, &reason, true}
	} else if ok {
		message := delivered.Message
		return ChildStatus{"completed", &message, true}
	}
	if progress.Failure != nil {
		reason := progress.Failure.Reason
		return ChildStatus{progress.Failure.State, &reason, true}
	}
	var output *string
	switch view := progress.ReportView.(type) {
	case ReportViewPresent:
		output = cloneStringPtr(view.View)
	case ReportViewAbsent:
	case ReportViewUnloaded:
		if finishedTurnMessage != nil {
			output = cloneStringPtr(finishedTurnMessage)
		} else {
			output = cloneStringPtr(summary.LastAgentMessage)
		}
	default:
		panic(fmt.Sprintf("unclassified report view %T", view))
	}
	return ChildStatus{"completed", output, true}
}

// InputStatus is input_status: failed deliveries describe messages and do not
// rewrite child state.
func InputStatus(record *SessionRecord, current ChildStatus, pending bool) ChildStatus {
	return InputStatusObserved(record, current, pending, false)
}
func InputStatusObserved(record *SessionRecord, current ChildStatus, pending bool, autoSuspended bool) ChildStatus {
	if current.State == "stopping" || current.State == "stopped" ||
		!(autoSuspended || (record != nil && record.State.CanReceiveChildWork())) {
		return current
	}
	if pending {
		return ChildStatus{"running", nil, false}
	}
	return current
}
