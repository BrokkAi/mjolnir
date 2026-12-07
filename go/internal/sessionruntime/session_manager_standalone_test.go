// Port of the #[cfg(test)] module guardian_stats_tests of
// mj-session-runtime/src/session_manager/standalone.rs.

package sessionruntime

import (
	"slices"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
)

// guardianRecords collects the records a recorder is given.
type guardianRecords struct {
	mu      sync.Mutex
	records []core.GuardianReviewRecord
}

func (r *guardianRecords) recorder() GuardianStatsRecorder {
	return func(record core.GuardianReviewRecord) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.records = append(r.records, record)
	}
}

func (r *guardianRecords) all() []core.GuardianReviewRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

func TestGuardianTimeoutRecordsOnlyReachedStage2(t *testing.T) {
	records := &guardianRecords{}
	recorder := records.recorder()
	elapsed := uint64(123)
	progress := guardianReviewProgress{
		stage1Status:    core.GuardianStage1StatusEscalatedScore,
		stage1ElapsedMs: &elapsed,
		reachedStage2:   false,
	}
	recordGuardianTimeout(recorder, "session", "request", core.HarnessKindCodex, &progress)
	if got := records.all(); len(got) != 0 {
		t.Fatalf("a review that never reached stage 2 recorded %d timeouts", len(got))
	}
	progress.reachedStage2 = true
	recordGuardianTimeout(recorder, "session", "request", core.HarnessKindCodex, &progress)
	got := records.all()
	if len(got) != 1 {
		t.Fatalf("records %d, want 1", len(got))
	}
	if got[0].Stage != core.GuardianReviewStageStage2 {
		t.Fatalf("stage %v", got[0].Stage)
	}
	if got[0].Outcome != core.GuardianReviewOutcomeKindError {
		t.Fatalf("outcome %v", got[0].Outcome)
	}
	if got[0].Stage1Status != core.GuardianStage1StatusEscalatedScore {
		t.Fatalf("stage 1 status %v", got[0].Stage1Status)
	}
	if got[0].Stage1ElapsedMs == nil || *got[0].Stage1ElapsedMs != 123 {
		t.Fatalf("stage 1 elapsed %v", got[0].Stage1ElapsedMs)
	}
}

func TestGuardianRecordsEachUtilityTerminalOutcome(t *testing.T) {
	records := &guardianRecords{}
	recorder := records.recorder()
	for _, outcome := range []core.Outcome{core.OutcomeAllow, core.OutcomeDeny} {
		utility := mjimport.GuardianUtilityOutcomeReviewed{
			Assessment: core.Assessment{
				RiskLevel:         core.RiskLevelLow,
				UserAuthorization: core.UserAuthorizationUnknown,
				Outcome:           outcome,
				Rationale:         "test",
			},
			ProfileID: "test",
			Model:     "test",
			ElapsedMs: 1,
		}
		latency := uint64(4)
		fields := guardianReviewFields{
			sessionID: "session",
			requestID: "request",
			harness:   core.HarnessKindCodex,
			recorder:  recorder,
			status:    core.GuardianStage1StatusEscalatedScore,
			latency:   &latency,
		}
		score := 0.9
		if _, failure := finishGuardianUtility(utility, fields, &score); failure != nil {
			t.Fatalf("a reviewed assessment failed: %v", failure)
		}
	}
	fields := guardianReviewFields{
		sessionID: "session",
		requestID: "request",
		harness:   core.HarnessKindCodex,
		recorder:  recorder,
		status:    core.GuardianStage1StatusUnavailable,
		latency:   nil,
	}
	if _, failure := finishGuardianUtility(mjimport.GuardianUtilityOutcomeNoUtilityModel{Reason: "none"}, fields, nil); failure != nil {
		t.Fatalf("no utility model failed: %v", failure)
	}
	fields = guardianReviewFields{
		sessionID: "session",
		requestID: "request",
		harness:   core.HarnessKindCodex,
		recorder:  recorder,
		status:    core.GuardianStage1StatusSkipped,
		latency:   nil,
	}
	failed := mjimport.GuardianUtilityOutcomeFailed{Error: core.DaemonGuardianFailure{Kind: core.DaemonGuardianFailureKindTimedOut}}
	if _, failure := finishGuardianUtility(failed, fields, nil); failure == nil {
		t.Fatal("a failed utility review was not an error")
	}
	got := records.all()
	outcomes := make([]core.GuardianReviewOutcomeKind, 0, len(got))
	for _, record := range got {
		outcomes = append(outcomes, record.Outcome)
	}
	want := []core.GuardianReviewOutcomeKind{
		core.GuardianReviewOutcomeKindAllow,
		core.GuardianReviewOutcomeKindDeny,
		core.GuardianReviewOutcomeKindAcpFallback,
		core.GuardianReviewOutcomeKindError,
	}
	if !slices.Equal(outcomes, want) {
		t.Fatalf("outcomes %v, want %v", outcomes, want)
	}
	for _, record := range got {
		if record.Stage != core.GuardianReviewStageStage2 {
			t.Fatalf("stage %v", record.Stage)
		}
	}
	elapsed := make([]*uint64, 0, len(got))
	for _, record := range got {
		elapsed = append(elapsed, record.Stage1ElapsedMs)
	}
	four := uint64(4)
	wantElapsed := []*uint64{&four, &four, nil, nil}
	if !core.ValueEqual(elapsed, wantElapsed) {
		t.Fatalf("stage 1 elapsed %v, want %v", elapsed, wantElapsed)
	}
}
