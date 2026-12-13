package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// resumeEc2ReplacementSessions settles candidates one at a time. The caller
// owns the per-target runner; the row remains resumable on cancellation.
func (r *RuntimeState) resumeEc2ReplacementSessions(ctx context.Context, row core.Ec2HostReplacementRecord, resume func(context.Context, core.Ec2ResumeCandidate, string, string, string) (ec2HostResumeOutcome, error)) error {
	if row.CompletedNewOperation == nil {
		return errors.New("EC2 replacement has no completed operation")
	}
	for _, candidate := range row.SessionsToResume {
		if _, settled := row.ResumedSessions[candidate.SessionID]; settled {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		probe, err := core.UpgradeActivityUnlessDraining("ec2 spot resume probe")
		if err != nil {
			return err
		}
		probe.Release()
		outcome, resumeErr := resume(ctx, candidate, row.TargetName, row.ReplacementID, *row.CompletedNewOperation)
		if errors.Is(resumeErr, context.Canceled) || errors.Is(resumeErr, core.ErrOperationCancelled) || isUpgradeHandoffRefusal(resumeErr) || core.IsRuntimeShuttingDown(resumeErr) || ctx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return resumeErr
		}
		if resumeErr != nil {
			outcome = "failed"
			words := l10n.Msg("Automatic resume failed: %s", resumeErr.Error())
			if _, err := r.recordHostReplacementResumeFailure(ctx, candidate, words); err != nil {
				return err
			}
		}
		if outcome != "resumed" && outcome != "skipped" && outcome != "failed" {
			return fmt.Errorf("invalid EC2 replacement resume outcome %q", outcome)
		}
		updated, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, core.Ec2ReplacementPhaseResumingSessions, func(current *core.Ec2HostReplacementRecord) error {
			if current.ResumedSessions == nil {
				current.ResumedSessions = make(map[string]string)
			}
			current.ResumedSessions[candidate.SessionID] = string(outcome)
			current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			return nil
		})
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		row = updated
		if outcome != "resumed" {
			r.wakeMailboxChildParent(candidate.SessionID)
		}
	}
	_, _, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, core.Ec2ReplacementPhaseResumingSessions, func(current *core.Ec2HostReplacementRecord) error {
		current.Phase = core.Ec2ReplacementPhaseCleaningOldHost
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		return nil
	})
	return err
}
