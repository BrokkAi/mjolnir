package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Independent sessions restore in parallel. Only the per-target runner settles
// results, and it drains every worker before relinquishing the replacement.
func (r *RuntimeState) resumeEc2ReplacementSessions(ctx context.Context, row core.Ec2HostReplacementRecord, resume func(context.Context, core.Ec2ResumeCandidate, string, string, string) (ec2HostResumeOutcome, error)) error {
	if row.CompletedNewOperation == nil {
		return errors.New("EC2 replacement has no completed operation")
	}
	targetName, replacementID, completedNewOp := row.TargetName, row.ReplacementID, *row.CompletedNewOperation
	var pending []core.Ec2ResumeCandidate
	seen := make(map[string]bool)
	for _, candidate := range row.SessionsToResume {
		if _, settled := row.ResumedSessions[candidate.SessionID]; settled || seen[candidate.SessionID] {
			continue
		}
		seen[candidate.SessionID] = true
		pending = append(pending, candidate)
	}
	if len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		probe := func() error {
			activity, err := core.UpgradeActivityUnlessDraining("ec2 spot resume probe")
			if err != nil {
				return err
			}
			activity.Release()
			return nil
		}
		if err := probe(); err != nil {
			return err
		}
		type result struct {
			candidate core.Ec2ResumeCandidate
			outcome   ec2HostResumeOutcome
			err       error
		}
		results := make(chan result, len(pending))
		for _, candidate := range pending {
			go func() {
				res := result{candidate: candidate}
				defer func() {
					if p := async.CapturePanic(recover()); p != nil {
						slog.Error("session resume panicked", "session_id", candidate.SessionID, "panic", p.Error(), "stack", p.Stack)
						res.err = fmt.Errorf("session resume panicked: %v", p.Value)
					}
					results <- res
				}()
				if res.err = probe(); res.err == nil {
					res.outcome, res.err = resume(ctx, candidate, targetName, replacementID, completedNewOp)
				}
			}()
		}

		var retryErr, fatalErr error
		var phaseChanged bool
		for range pending {
			res := <-results
			// A settlement error leaves only that candidate pending. A phase
			// change ends our authority to settle the entire batch.
			if phaseChanged {
				continue
			}
			// A cancellation cannot undo a sibling's completed restore.
			interrupted := res.err != nil && (errors.Is(res.err, context.Canceled) ||
				errors.Is(res.err, core.ErrOperationCancelled) || isUpgradeHandoffRefusal(res.err) ||
				core.IsRuntimeShuttingDown(res.err) || ctx.Err() != nil)
			if interrupted {
				if retryErr == nil {
					retryErr = ctx.Err()
					if retryErr == nil {
						retryErr = res.err
					}
				}
				continue
			}
			outcome := res.outcome
			if res.err != nil {
				outcome = "failed"
				words := l10n.Msg("Automatic resume failed: %s", res.err.Error())
				if _, err := r.recordHostReplacementResumeFailure(ctx, res.candidate, words); err != nil {
					fatalErr = errors.Join(fatalErr, err)
					continue
				}
			}
			if outcome != "resumed" && outcome != "skipped" && outcome != "failed" {
				fatalErr = errors.Join(fatalErr, fmt.Errorf("invalid EC2 replacement resume outcome %q", outcome))
				continue
			}
			_, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, core.Ec2ReplacementPhaseResumingSessions, func(current *core.Ec2HostReplacementRecord) error {
				if current.ResumedSessions == nil {
					current.ResumedSessions = make(map[string]string)
				}
				current.ResumedSessions[res.candidate.SessionID] = string(outcome)
				current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
				return nil
			})
			if err != nil {
				fatalErr = errors.Join(fatalErr, err)
				continue
			}
			if !changed {
				phaseChanged = true
				continue
			}

			if outcome != "resumed" {
				r.wakeMailboxChildParent(res.candidate.SessionID)
			}
		}

		if fatalErr != nil {
			return fatalErr
		}
		if phaseChanged {
			return nil
		}
		if retryErr != nil {
			return retryErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	_, _, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, core.Ec2ReplacementPhaseResumingSessions, func(current *core.Ec2HostReplacementRecord) error {
		current.Phase = core.Ec2ReplacementPhaseCleaningOldHost
		current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		return nil
	})
	return err
}
