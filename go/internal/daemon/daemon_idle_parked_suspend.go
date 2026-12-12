package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const (
	idleParkedOrchestratorSuspendAfter = 24 * time.Hour
	idleParkedSweepInterval            = 5 * time.Minute
	idleParkedInitialBackoff           = 15 * time.Minute
	idleParkedMaxBackoff               = 24 * time.Hour
	idleParkedSuspendedParentBackoff   = time.Hour
)

type idleParkedSuspendConfig struct {
	now                 func() time.Time
	threshold, interval time.Duration
}
type idleParkedCandidate struct {
	id, parentID, taskName, episode string
	windows                         bool
}
type idleParkedKey struct{ id, episode string }
type idleParkedRetry struct {
	next       time.Time
	delay      time.Duration
	suppressed bool
}
type idleParkedSuspender struct {
	state   *RuntimeState
	cfg     idleParkedSuspendConfig
	retries map[idleParkedKey]idleParkedRetry
	windows map[idleParkedKey]bool
}

func spawnIdleParkedOrchestratorSuspender(state *RuntimeState, cancellation context.Context) *core.JoinHandle[struct{}] {
	s := &idleParkedSuspender{state: state, cfg: idleParkedSuspendConfig{now: time.Now, threshold: idleParkedOrchestratorSuspendAfter, interval: idleParkedSweepInterval}, retries: make(map[idleParkedKey]idleParkedRetry), windows: make(map[idleParkedKey]bool)}
	return core.Spawn(func() struct{} {
		timer := time.NewTicker(s.cfg.interval)
		defer timer.Stop()
		for {
			if err := s.runOnce(cancellation); err != nil && cancellation.Err() == nil {
				slog.Warn("idle parked orchestrator sweep failed; will retry", "error", err)
			}
			select {
			case <-cancellation.Done():
				return struct{}{}
			case <-timer.C:
			}
		}
	})
}

func (s *idleParkedSuspender) runOnce(ctx context.Context) error {
	if core.UpgradeIsDraining() {
		return nil
	}
	now := s.cfg.now()
	candidates, err := blocking(ctx, func() ([]idleParkedCandidate, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		var out []idleParkedCandidate
		for id, record := range loaded.State.Sessions.All() {
			if record.State != core.SessionStateParked || record.Target == nil {
				continue
			}
			meta := loaded.State.Subagents.GetShared(id)
			if meta == nil {
				continue
			}
			owns, known := loaded.State.OwnsEnvironment(id)
			if !known || !owns {
				continue
			}
			since, episode, ok := core.ParkedSince(record, meta.ParkedAt)
			if !ok || now.Sub(since) < s.cfg.threshold {
				continue
			}
			out = append(out, idleParkedCandidate{id: id, parentID: meta.ParentSessionID, taskName: meta.TaskName, episode: episode, windows: loaded.EnsureSupportedOnWindowsTarget(id, nil, "suspend") != nil})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
		return out, nil
	})
	if err != nil {
		return err
	}
	if s.retries == nil {
		s.retries = make(map[idleParkedKey]idleParkedRetry)
	}
	if s.windows == nil {
		s.windows = make(map[idleParkedKey]bool)
	}
	present := make(map[idleParkedKey]bool, len(candidates))
	for _, c := range candidates {
		present[idleParkedKey{c.id, c.episode}] = true
	}
	for key := range s.retries {
		if !present[key] {
			delete(s.retries, key)
		}
	}
	for key := range s.windows {
		if !present[key] {
			delete(s.windows, key)
		}
	}
	for _, c := range candidates {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return ctx.Err()
		}
		key := idleParkedKey{c.id, c.episode}
		if c.windows {
			if !s.windows[key] {
				slog.Debug("idle parked orchestrator is on a Windows target", "session_id", c.id, "episode", c.episode)
				s.windows[key] = true
			}
			continue
		}
		blockedKey := core.SubagentAutoSuspendBlockedKey(c.parentID, c.id, c.episode)
		exists, err := blocking(ctx, func() (bool, error) { return store.MailboxEventExists(blockedKey) })
		if err != nil {
			s.backoff(key, now, err)
			continue
		}
		if exists {
			delete(s.retries, key)
			continue
		}
		retry := s.retries[key]
		if retry.suppressed || now.Before(retry.next) {
			continue
		}
		startedAt := time.Now()
		started, err := s.state.startIdleParkedSuspend(ctx, c.id, c.episode)
		if err == nil {
			var result daemonLifecycleResult
			result, err = waitStartedLifecycle(ctx, started)
			if done, ok := result.(daemonLifecycleResultDone); ok && done.idleSkipped {
				continue
			}
			if _, deferred := result.(daemonLifecycleResultDeferredCleanup); deferred && err == nil {
				continue
			}
		}
		if err == nil {
			delete(s.retries, key)
			slog.Info("auto-suspended idle parked orchestrator", "session_id", c.id, "parent_session_id", c.parentID, "episode", c.episode, "elapsed", time.Since(startedAt))
			continue
		}
		var deferred *idleAutoSuspendDeferred
		if errors.As(err, &deferred) || errors.Is(err, store.ErrIdleParkedNotEligible) || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) || isUpgradeHandoffRefusal(err) {
			slog.Debug("idle parked auto-suspend deferred", "session_id", c.id, "error", err)
			continue
		}
		if isIdleSuspendRefusal(err) {
			disposition, notifyErr := s.notifyParent(ctx, c, blockedKey, errorChainText(err), now)
			if notifyErr != nil {
				s.backoff(key, now, notifyErr)
				continue
			}
			switch disposition {
			case core.RecipientDispositionLive:
				delete(s.retries, key)
			case core.RecipientDispositionResumable:
				s.retries[key] = idleParkedRetry{next: now.Add(idleParkedSuspendedParentBackoff)}
				slog.Debug("idle parked suspend notice deferred until parent resumes", "session_id", c.id, "parent_session_id", c.parentID)
			case core.RecipientDispositionClosedForGood:
				s.retries[key] = idleParkedRetry{suppressed: true}
				slog.Debug("idle parked suspend notice suppressed for closed parent", "session_id", c.id, "parent_session_id", c.parentID)
			}
			continue
		}
		s.backoff(key, now, err)
	}
	return nil
}

func (s *idleParkedSuspender) backoff(key idleParkedKey, now time.Time, err error) {
	entry := s.retries[key]
	if entry.delay == 0 {
		entry.delay = idleParkedInitialBackoff
	} else {
		entry.delay *= 2
		if entry.delay > idleParkedMaxBackoff {
			entry.delay = idleParkedMaxBackoff
		}
	}
	entry.next = now.Add(entry.delay)
	s.retries[key] = entry
	slog.Warn("could not auto-suspend idle parked orchestrator; will retry after backoff", "session_id", key.id, "next_retry_at", entry.next, "error", err)
}

func (s *idleParkedSuspender) notifyParent(ctx context.Context, c idleParkedCandidate, key, reason string, now time.Time) (core.RecipientDisposition, error) {
	snapshot, err := blocking(ctx, func() (store.ActorSubmissionSnapshot, error) { return store.ActorSubmissionCheck(c.parentID, nil) })
	if err != nil {
		return core.RecipientDispositionResumable, err
	}
	disposition := core.RecipientDispositionOf(snapshot.State, snapshot.CloseKind, nil, snapshot.Archived, snapshot.IsSubagent, snapshot.ResumeWithParent)
	if disposition != core.RecipientDispositionLive {
		return disposition, nil
	}
	event := core.MailboxEvent{Key: key, Source: "mjolnir", Wake: true, CreatedAtMs: uint64(now.UnixMilli()), Body: core.MailboxEventBodyPlainText{Text: core.SubagentAutoSuspendBlockedMessage(c.taskName, c.id, reason)}}
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		return disposition, err
	}
	enqueued, err := blocking(ctx, func() (store.Enqueued, error) {
		return store.EnqueueMailboxEvent(key, c.parentID, string(encoded), true, false)
	})
	if err != nil {
		return disposition, err
	}
	switch v := enqueued.(type) {
	case store.EnqueuedInserted, store.EnqueuedAlreadyQueued:
	case store.EnqueuedTargetGone:
		return core.RecipientDispositionClosedForGood, nil
	case store.EnqueuedFailed:
		return disposition, fmt.Errorf("enqueue parent notice: %s", v.Value)
	}
	slog.Info("notified parent that idle parked orchestrator could not auto-suspend", "session_id", c.id, "parent_session_id", c.parentID)
	return disposition, nil
}
