// Port of mj-session-runtime/src/session_manager/standalone.rs: the guardian
// review a connection runs for its worker, and the tool-detail hydration of a
// projection page.

package sessionruntime

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func executeGuardianReview(ctx context.Context, request core.GuardianReviewRequest, classifier GuardianStage1, recorder GuardianStatsRecorder) core.GuardianReviewResult {
	slog.Info("daemon guardian started reviewing a permission request",
		"target", "mj_guardian",
		"session_id", request.SessionID,
		"tool_call_id", request.ToolCallID,
		"request_id", request.RequestID)
	// The review's own cancellation ends with it, as Rust's drop guard does.
	runCtx, cancel := context.WithTimeout(ctx, core.GuardianReviewTimeout)
	defer cancel()
	progress := &guardianProgressSlot{}
	decision, failure := runGuardianReview(runCtx, &request, classifier, recorder, progress)
	if runCtx.Err() != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		progress.mu.Lock()
		reached := progress.value
		progress.mu.Unlock()
		recordGuardianTimeout(recorder, request.SessionID, request.RequestID, request.Harness, reached)
		timedOut := newDaemonFailure(core.DaemonGuardianFailure{Kind: core.DaemonGuardianFailureKindTimedOut})
		decision, failure = nil, &timedOut
	}
	if failure != nil {
		reason := failure.kind.AsStr()
		attributes := []any{
			"target", "mj_guardian",
			"session_id", request.SessionID,
			"tool_call_id", request.ToolCallID,
			"request_id", request.RequestID,
			"reason", reason,
		}
		if failure.configLocation != nil {
			attributes = append(attributes, "config_line", failure.configLocation[0], "config_column", failure.configLocation[1])
		}
		slog.Warn("daemon guardian review failed", attributes...)
		decision = core.GuardianReviewOutcomeAskPerson{Reason: reason}
	}
	return core.GuardianReviewResult{RequestID: request.RequestID, Decision: decision}
}

// guardianReviewProgress is how far one guardian review got.
type guardianReviewProgress struct {
	stage1Status    core.GuardianStage1Status
	stage1ElapsedMs *uint64
	reachedStage2   bool
}

// guardianReviewFields are the per-request fields every guardian record
// carries.
type guardianReviewFields struct {
	sessionID string
	requestID string
	harness   core.HarnessKind
	recorder  GuardianStatsRecorder
	status    core.GuardianStage1Status
	latency   *uint64
}

func recordGuardianTimeout(recorder GuardianStatsRecorder, sessionID string, requestID string, harness core.HarnessKind, progress *guardianReviewProgress) {
	if recorder != nil && progress != nil && progress.reachedStage2 {
		recorder(core.GuardianReviewRecord{
			SessionID:       sessionID,
			RequestID:       requestID,
			CreatedAtMs:     time.Now().UnixMilli(),
			Harness:         harness,
			Stage:           core.GuardianReviewStageStage2,
			Outcome:         core.GuardianReviewOutcomeKindError,
			Stage1Status:    progress.stage1Status,
			Stage1ElapsedMs: progress.stage1ElapsedMs,
		})
	}
}

// daemonFailure is a guardian failure with the config location (line and
// column) it came from, when one is known.
type daemonFailure struct {
	kind           core.DaemonGuardianFailure
	configLocation *[2]int
}

func newDaemonFailure(kind core.DaemonGuardianFailure) daemonFailure {
	return daemonFailure{kind: kind}
}

// guardianProgressSlot is Rust's `Arc<std::sync::Mutex<Option<GuardianReviewProgress>>>`.
type guardianProgressSlot struct {
	mu    sync.Mutex
	value *guardianReviewProgress
}

func (s *guardianProgressSlot) set(progress guardianReviewProgress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.value = &progress
}

func runGuardianReview(ctx context.Context, request *core.GuardianReviewRequest, classifier GuardianStage1, recorder GuardianStatsRecorder, progress *guardianProgressSlot) (core.GuardianReviewOutcome, *daemonFailure) {
	config, err := relayBlocking(ctx, "config load task failed", func() (core.Config, error) {
		return core.ConfigLoad()
	})
	if err != nil {
		var kind core.DaemonGuardianFailureKind
		var location *[2]int
		var loadError core.ConfigLoadError
		var pathError *fs.PathError
		switch {
		case errors.As(err, &loadError):
			switch loadError.(type) {
			case *core.ConfigLoadErrorToml:
				kind = core.DaemonGuardianFailureKindConfigInvalidToml
			case *core.ConfigLoadErrorSchema:
				kind = core.DaemonGuardianFailureKindConfigInvalidSchema
			default:
				kind = core.DaemonGuardianFailureKindConfigNeedsUpgrade
			}
			location = loadError.SourceLocation()
		case errors.As(err, &pathError):
			kind = core.DaemonGuardianFailureKindConfigUnreadable
		default:
			kind = core.DaemonGuardianFailureKindConfigLoadFailed
		}
		return nil, &daemonFailure{kind: core.DaemonGuardianFailure{Kind: kind}, configLocation: location}
	}
	if !config.Guardian.Enabled {
		return core.GuardianReviewOutcomeAskPerson{Reason: core.GuardianDisabledReason}, nil
	}
	var stage1Score *float64
	status := core.GuardianStage1StatusDisabled
	if config.Guardian.LocalClassifier {
		status = core.GuardianStage1StatusUnavailable
	}
	var latency *uint64
	progress.set(guardianReviewProgress{stage1Status: status, stage1ElapsedMs: latency, reachedStage2: false})
	if config.Guardian.LocalClassifier && classifier != nil {
		verdict := classifier.Classify(ctx, request)
		switch verdict.Kind {
		case GuardianStage1VerdictKindScored:
			localAllow := verdict.UnsafeProb >= 0 && verdict.UnsafeProb <= core.WolfStage1AllowThreshold
			slog.Info("Wolf Defender Jev scored a permission request",
				"target", "mj_guardian",
				"stage", "stage1_wolf",
				"unsafe_prob", verdict.UnsafeProb,
				"threshold", core.WolfStage1AllowThreshold,
				"tokens", verdict.Tokens,
				"elapsed_ms", verdict.ElapsedMs,
				"local_allow", localAllow)
			score := verdict.UnsafeProb
			stage1Score = &score
			elapsed := verdict.ElapsedMs
			latency = &elapsed
			status = core.GuardianStage1StatusEscalatedScore
			if localAllow {
				if recorder != nil {
					recorder(core.GuardianReviewRecord{
						SessionID:       request.SessionID,
						RequestID:       request.RequestID,
						CreatedAtMs:     time.Now().UnixMilli(),
						Harness:         request.Harness,
						Stage:           core.GuardianReviewStageLocal,
						Outcome:         core.GuardianReviewOutcomeKindAllow,
						Stage1Status:    core.GuardianStage1StatusAllow,
						Stage1ElapsedMs: latency,
					})
				}
				return core.GuardianReviewOutcomeAllow{Stage: "stage1_wolf", Stage1Score: stage1Score}, nil
			}
		case GuardianStage1VerdictKindEscalated:
			status = core.GuardianStage1StatusSkipped
			slog.Debug("Wolf skipped Stage 1 inference", "target", "mj_guardian", "reason", string(verdict.Escalated))
		case GuardianStage1VerdictKindOverflow:
			status = core.GuardianStage1StatusOverflow
			slog.Debug("Wolf case token limit exceeded", "target", "mj_guardian", "tokens", verdict.Tokens)
		case GuardianStage1VerdictKindUnavailable:
			status = core.GuardianStage1StatusUnavailable
			slog.Debug("Wolf classifier unavailable", "target", "mj_guardian", "reason", verdict.Reason)
		}
	}
	progress.set(guardianReviewProgress{stage1Status: status, stage1ElapsedMs: latency, reachedStage2: true})
	return finishGuardianUtility(
		mjimport.ReviewGuardianWithUtility(ctx, &config, request),
		guardianReviewFields{
			sessionID: request.SessionID,
			requestID: request.RequestID,
			harness:   request.Harness,
			recorder:  recorder,
			status:    status,
			latency:   latency,
		},
		stage1Score,
	)
}

func finishGuardianUtility(utility mjimport.GuardianUtilityOutcome, fields guardianReviewFields, stage1Score *float64) (core.GuardianReviewOutcome, *daemonFailure) {
	record := func(outcome core.GuardianReviewOutcomeKind) {
		if fields.recorder == nil {
			return
		}
		fields.recorder(core.GuardianReviewRecord{
			SessionID:       fields.sessionID,
			RequestID:       fields.requestID,
			CreatedAtMs:     time.Now().UnixMilli(),
			Harness:         fields.harness,
			Stage:           core.GuardianReviewStageStage2,
			Outcome:         outcome,
			Stage1Status:    fields.status,
			Stage1ElapsedMs: fields.latency,
		})
	}
	var decision core.GuardianReviewOutcome
	switch utility := utility.(type) {
	case mjimport.GuardianUtilityOutcomeReviewed:
		assessment := utility.Assessment
		stage := "utility_llm"
		switch assessment.EnforcedOutcome() {
		case core.OutcomeAllow:
			decision = core.GuardianReviewOutcomeAllow{Stage: stage, Stage1Score: stage1Score}
		case core.OutcomeDeny:
			decision = core.GuardianReviewOutcomeDeny{
				Rationale:         assessment.Rationale,
				RiskLevel:         assessment.RiskLevel,
				UserAuthorization: assessment.UserAuthorization,
				Stage:             stage,
				Stage1Score:       stage1Score,
			}
		}
	case mjimport.GuardianUtilityOutcomeNoUtilityModel:
		decision = core.GuardianReviewOutcomeUseAcpFallback{Stage1Score: stage1Score}
	case mjimport.GuardianUtilityOutcomeFailed:
		record(core.GuardianReviewOutcomeKindError)
		failure := newDaemonFailure(utility.Error)
		return nil, &failure
	}
	var outcome core.GuardianReviewOutcomeKind
	switch decision.(type) {
	case core.GuardianReviewOutcomeAllow:
		outcome = core.GuardianReviewOutcomeKindAllow
	case core.GuardianReviewOutcomeDeny:
		outcome = core.GuardianReviewOutcomeKindDeny
	case core.GuardianReviewOutcomeUseAcpFallback:
		outcome = core.GuardianReviewOutcomeKindAcpFallback
	default:
		outcome = core.GuardianReviewOutcomeKindError
	}
	record(outcome)
	return decision, nil
}

// temporarilyHydratedItems maps an item's stable id to the compact and the
// hydrated copies of a transcript item.
type temporarilyHydratedItems map[string][2]*core.TranscriptItem

// hydrateReferencedToolDetails supplies full inputs only to mutations that
// can depend on them. Restore the compact copy after projection if no
// observation actually changed the item.
func hydrateReferencedToolDetails(projection *core.MaterializedSession, events []core.RelayEvent) (temporarilyHydratedItems, error) {
	hydrated := temporarilyHydratedItems{}
	trimmed := false
	for _, item := range projection.Transcript {
		if core.TranscriptBodyDetailTrimmed(item.Body) {
			trimmed = true
			break
		}
	}
	if !trimmed {
		return hydrated, nil
	}
	references, err := transcript.HistoricalReferencesOf(events)
	if err != nil {
		return nil, err
	}
	ids := map[string]struct{}{}
	for _, id := range references.IDs {
		ids[id] = struct{}{}
	}
	if len(references.Terminals) != 0 {
		index := transcript.NewProjectionIndex(projection)
		for _, terminal := range references.Terminals {
			for _, item := range index.TerminalReferrers(terminal) {
				ids[item.StableID] = struct{}{}
			}
		}
	}
	for index, item := range projection.Transcript {
		if !core.TranscriptBodyDetailTrimmed(item.Body) {
			continue
		}
		if _, referenced := ids[item.StableID]; !referenced {
			continue
		}
		body, err := store.ReadStoredToolDetail(projection.SessionID, item)
		if err != nil {
			slog.Warn("could not hydrate trimmed tool detail before relay update",
				"session_id", projection.SessionID, "stable_id", item.StableID, "error", err.Error())
			continue
		}
		if body == nil {
			continue
		}
		full := *item
		if compactTool, ok := item.Body.(core.TranscriptBodyTool); ok && compactTool.Presentation != nil {
			if hydratedTool, ok := body.(core.TranscriptBodyTool); ok {
				presentation := core.DefaultToolCallPresentation()
				if hydratedTool.Presentation != nil {
					presentation = *hydratedTool.Presentation
				}
				presentation.RetainedParams = compactTool.Presentation.RetainedParams
				if presentation.ExitCode == nil {
					presentation.ExitCode = compactTool.Presentation.ExitCode
				}
				if presentation.Signal == nil {
					presentation.Signal = compactTool.Presentation.Signal
				}
				if compactTool.Presentation.DurationMs != nil {
					duration := *compactTool.Presentation.DurationMs
					presentation.DurationMs = &duration
				}
				if compactTool.Presentation.CommandPreview != nil {
					preview := *compactTool.Presentation.CommandPreview
					presentation.CommandPreview = &preview
				}
				hydratedTool.Presentation = &presentation
				body = hydratedTool
			}
		}
		full.Body = body
		hydrated[item.StableID] = [2]*core.TranscriptItem{item, &full}
		projection.Transcript[index] = &full
	}
	return hydrated, nil
}
