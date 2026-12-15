package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func (r *RuntimeState) wakeKeepS3Cleanup() {
	if r != nil && r.keepS3CleanupWake != nil {
		r.keepS3CleanupWake.NotifyOne()
	}
}

func (s *ec2ReplacementService) runKeepS3Cleanup() {
	var delay time.Duration
	for s.ctx.Err() == nil {
		waitCtx := s.ctx
		cancel := func() {}
		if delay > 0 {
			waitCtx, cancel = context.WithTimeout(s.ctx, delay)
		}
		err := s.state.keepS3CleanupWake.Notified(waitCtx)
		cancel()
		if s.ctx.Err() != nil {
			return
		}
		if err == nil {
			delay = 0
		}
		drainCtx, cancelDrain := ec2ClaimEIPDrainContext(s.ctx)
		ids, listErr := store.ListRetiredSessionKeepS3()
		retry := listErr != nil
		if listErr != nil && drainCtx.Err() == nil {
			slog.Warn("could not list retired EC2 keep S3 data; retrying", "error", listErr)
		}
		for _, id := range ids {
			if drainCtx.Err() != nil {
				break
			}
			busy, err := s.cfg.keepS3CleanupFunc(drainCtx, id, s.state.sessionManager.SessionGate, s.cfg.executorFactory(drainCtx))
			if busy || err != nil {
				retry = true
			}
			if err != nil && drainCtx.Err() == nil {
				slog.Warn("could not delete retired EC2 keep S3 data; retrying", "session_id", id, "error", err)
			}
		}
		drained := drainCtx.Err() != nil && s.ctx.Err() == nil
		cancelDrain()
		if drained {
			if !core.UpgradeGate().WaitAfterDraining(s.ctx) {
				return
			}
			s.state.wakeKeepS3Cleanup()
			delay = 0
			continue
		}
		if retry {
			if delay == 0 {
				delay = s.cfg.retryBaseBackoff
			} else {
				delay *= 2
				if delay > s.cfg.retryMaxBackoff {
					delay = s.cfg.retryMaxBackoff
				}
			}
		} else {
			delay = 0
		}
	}
}
