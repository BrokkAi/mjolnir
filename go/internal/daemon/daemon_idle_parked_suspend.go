package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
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
	idleParkedBlockedRecheckInterval   = 24 * time.Hour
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
	next  time.Time
	delay time.Duration
}
type idleParkedSuspender struct {
	state    *RuntimeState
	cfg      idleParkedSuspendConfig
	mu       sync.Mutex
	retries  map[idleParkedKey]idleParkedRetry
	windows  map[idleParkedKey]bool
	inFlight map[string]struct{}
	wg       sync.WaitGroup
}

func spawnIdleParkedOrchestratorSuspender(state *RuntimeState, cancellation context.Context) *core.JoinHandle[struct{}] {
	s := &idleParkedSuspender{
		state:    state,
		cfg:      idleParkedSuspendConfig{now: time.Now, threshold: idleParkedOrchestratorSuspendAfter, interval: idleParkedSweepInterval},
		retries:  make(map[idleParkedKey]idleParkedRetry),
		windows:  make(map[idleParkedKey]bool),
		inFlight: make(map[string]struct{}),
	}
	return core.Spawn(func() struct{} {
		timer := time.NewTicker(s.cfg.interval)
		defer timer.Stop()
		defer s.wg.Wait()
		for {
			if err := s.launchSweep(cancellation); err != nil && cancellation.Err() == nil {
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
	err := s.launchSweep(ctx)
	s.wg.Wait()
	return err
}

func (s *idleParkedSuspender) launchSweep(ctx context.Context) error {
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
	var toLaunch []idleParkedCandidate
	s.mu.Lock()
	if s.retries == nil {
		s.retries = make(map[idleParkedKey]idleParkedRetry)
	}
	if s.windows == nil {
		s.windows = make(map[idleParkedKey]bool)
	}
	if s.inFlight == nil {
		s.inFlight = make(map[string]struct{})
	}
	present := make(map[idleParkedKey]bool, len(candidates))
	for _, c := range candidates {
		present[idleParkedKey{c.id, c.episode}] = true
	}
	for key := range s.retries {
		if _, active := s.inFlight[key.id]; !active && !present[key] {
			delete(s.retries, key)
		}
	}
	for key := range s.windows {
		if _, active := s.inFlight[key.id]; !active && !present[key] {
			delete(s.windows, key)
		}
	}
	for _, c := range candidates {
		key := idleParkedKey{c.id, c.episode}
		if c.windows {
			if !s.windows[key] {
				slog.Debug("idle parked orchestrator is on a Windows target", "session_id", c.id, "episode", c.episode)
				s.windows[key] = true
			}
			continue
		}
		if _, active := s.inFlight[c.id]; active {
			continue
		}
		if retry := s.retries[key]; now.Before(retry.next) {
			continue
		}
		s.inFlight[c.id] = struct{}{}
		toLaunch = append(toLaunch, c)
	}
	s.mu.Unlock()
	for index, c := range toLaunch {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			s.mu.Lock()
			for _, skipped := range toLaunch[index:] {
				delete(s.inFlight, skipped.id)
			}
			s.mu.Unlock()
			return ctx.Err()
		}
		s.wg.Add(1)
		go func(candidate idleParkedCandidate) {
			defer s.wg.Done()
			defer s.finishInFlight(candidate.id)
			s.processCandidate(ctx, candidate, now)
		}(c)
	}
	return nil
}

func (s *idleParkedSuspender) finishInFlight(id string) {
	s.mu.Lock()
	delete(s.inFlight, id)
	s.mu.Unlock()
}

func (s *idleParkedSuspender) processCandidate(ctx context.Context, c idleParkedCandidate, now time.Time) {
	key := idleParkedKey{c.id, c.episode}
	blockedKey := core.SubagentAutoSuspendBlockedKey(c.parentID, c.id, c.episode)
	startedAt := time.Now()
	started, err := s.state.startIdleParkedSuspend(ctx, c.id, c.episode)
	if err == nil {
		var result daemonLifecycleResult
		result, err = waitStartedLifecycle(ctx, started)
		if done, ok := result.(daemonLifecycleResultDone); ok && done.idleSkipped {
			return
		}
		if _, deferred := result.(daemonLifecycleResultDeferredCleanup); deferred && err == nil {
			return
		}
	}
	if err == nil {
		s.clearRetry(key)
		slog.Info("auto-suspended idle parked orchestrator", "session_id", c.id, "parent_session_id", c.parentID, "episode", c.episode, "elapsed", time.Since(startedAt))
		return
	}
	var deferred *idleAutoSuspendDeferred
	if errors.As(err, &deferred) || errors.Is(err, store.ErrIdleParkedNotEligible) || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) || isUpgradeHandoffRefusal(err) {
		slog.Debug("idle parked auto-suspend deferred", "session_id", c.id, "error", err)
		return
	}
	if isIdleSuspendRefusal(err) {
		exists, checkErr := blocking(ctx, func() (bool, error) { return store.MailboxEventExists(blockedKey) })
		if checkErr != nil {
			s.backoff(key, now, checkErr)
			return
		}
		if exists {
			s.setRetry(key, idleParkedRetry{next: now.Add(idleParkedBlockedRecheckInterval)})
			slog.Debug("idle parked orchestrator still refused auto-suspend; parent already notified", "session_id", c.id, "parent_session_id", c.parentID)
			return
		}
		disposition, notifyErr := s.notifyParent(ctx, c, blockedKey, errorChainText(err), now)
		if notifyErr != nil {
			s.backoff(key, now, notifyErr)
			return
		}
		switch disposition {
		case core.RecipientDispositionLive:
			s.setRetry(key, idleParkedRetry{next: now.Add(idleParkedBlockedRecheckInterval)})
		case core.RecipientDispositionResumable:
			s.setRetry(key, idleParkedRetry{next: now.Add(idleParkedSuspendedParentBackoff)})
			slog.Debug("idle parked suspend notice deferred until parent resumes", "session_id", c.id, "parent_session_id", c.parentID)
		case core.RecipientDispositionClosedForGood:
			s.setRetry(key, idleParkedRetry{next: now.Add(idleParkedBlockedRecheckInterval)})
			slog.Debug("idle parked suspend notice skipped for closed parent", "session_id", c.id, "parent_session_id", c.parentID)
		}
		return
	}
	s.backoff(key, now, err)
}

func (s *idleParkedSuspender) setRetry(key idleParkedKey, retry idleParkedRetry) {
	s.mu.Lock()
	if s.retries == nil {
		s.retries = make(map[idleParkedKey]idleParkedRetry)
	}
	s.retries[key] = retry
	s.mu.Unlock()
}

func (s *idleParkedSuspender) clearRetry(key idleParkedKey) {
	s.mu.Lock()
	delete(s.retries, key)
	s.mu.Unlock()
}

func (s *idleParkedSuspender) backoff(key idleParkedKey, now time.Time, err error) {
	s.mu.Lock()
	if s.retries == nil {
		s.retries = make(map[idleParkedKey]idleParkedRetry)
	}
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
	s.mu.Unlock()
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
