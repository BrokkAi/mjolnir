package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const (
	idleParkSweepInterval = time.Minute
	// A refused session is tried again after this, then after twice as long
	// each time, up to the idle limit.
	idleParkFirstRetry = 5 * time.Minute
	// The longest wait when no idle limit is set.
	idleParkUnlimitedRetry = time.Hour
)

// idleParkSweepConfig is what tests replace.
type idleParkSweepConfig struct {
	now func() time.Time
	// limit is IdleParkLimit of the current configuration.
	limit func() (time.Duration, bool, error)
	ask   func(ctx context.Context, sessionID string, since uint64, terms core.IdleParkTerms) (refused string, err error)
	park  func(ctx context.Context, sessionID string, terms core.IdleParkTerms) (refused string, err error)
}

// idleParkEpisode is the wait an attempt belongs to. A new turn starts another.
type idleParkEpisode struct {
	state core.ParkState
	since uint64
}

// idleParkAttempt is what the sweep remembers of a session. It is lost with
// the daemon, which costs at most one early attempt.
type idleParkAttempt struct {
	episode   idleParkEpisode
	inFlight  bool
	next      time.Time
	delay     time.Duration
	errorText string
}

// idleParkCandidate is a session that a request to its worker may park, or
// bring closer to it.
type idleParkCandidate struct {
	id      string
	episode idleParkEpisode
}

// idleParkSweeper parks top-level sessions that nobody uses: it has the agent
// of a session that was idle for the limit asked what it waits for, and parks
// the sessions whose agent waits for nothing. What it reads here only shows
// that a request is worth making. The worker decides.
type idleParkSweeper struct {
	state *RuntimeState
	cfg   idleParkSweepConfig
	wg    sync.WaitGroup
	// mu guards attempts and what they point to.
	mu       sync.Mutex
	attempts map[string]*idleParkAttempt
}

func newIdleParkSweeper(state *RuntimeState) *idleParkSweeper {
	return &idleParkSweeper{
		state: state,
		cfg: idleParkSweepConfig{
			now: time.Now,
			limit: func() (time.Duration, bool, error) {
				config, err := core.ConfigLoad()
				if err != nil {
					return 0, false, err
				}
				limit, on := config.Advanced.IdleParkLimit()
				return limit, on, nil
			},
			ask:  state.askParkQuestion,
			park: state.ParkIdleSession,
		},
		attempts: make(map[string]*idleParkAttempt),
	}
}

func spawnIdleParkSweeper(state *RuntimeState, cancellation context.Context) *core.JoinHandle[struct{}] {
	s := newIdleParkSweeper(state)
	return core.Spawn(func() struct{} {
		timer := time.NewTicker(idleParkSweepInterval)
		defer timer.Stop()
		defer s.wg.Wait()
		reported := ""
		for {
			if err := s.launchSweep(cancellation); err == nil {
				reported = ""
			} else if text := err.Error(); cancellation.Err() == nil && text != reported {
				reported = text
				slog.Warn("could not look for idle sessions to park; will retry every minute", "error", err)
			}
			select {
			case <-cancellation.Done():
				return struct{}{}
			case <-timer.C:
			}
		}
	})
}

// runOnce is one sweep with everything it started.
func (s *idleParkSweeper) runOnce(ctx context.Context) error {
	err := s.launchSweep(ctx)
	s.wg.Wait()
	return err
}

func (s *idleParkSweeper) launchSweep(ctx context.Context) error {
	if core.UpgradeIsDraining() {
		return nil
	}
	type settings struct {
		limit time.Duration
		on    bool
	}
	current, err := blocking(ctx, func() (settings, error) {
		limit, on, err := s.cfg.limit()
		return settings{limit, on}, err
	})
	if err != nil {
		return err
	}
	now := s.cfg.now()
	candidates, running, err := s.state.idleParkCandidates(now, current.limit, current.on)
	if err != nil {
		return err
	}
	longest := idleParkUnlimitedRetry
	if current.on {
		longest = current.limit
	}
	for _, candidate := range s.due(candidates, running, now) {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.process(ctx, candidate, core.IdleParkTerms{MinIdleMs: uint64(current.limit.Milliseconds())}, longest)
		}()
	}
	return nil
}

// idleParkCandidates are the sessions worth a request now. running are all
// top-level sessions that run.
func (r *RuntimeState) idleParkCandidates(now time.Time, limit time.Duration, limited bool) (candidates []idleParkCandidate, running map[string]struct{}, err error) {
	snapshot, err := r.indexedState()
	if err != nil {
		return nil, nil, err
	}
	views := withOwner(r, func(owner *runtimeStateOwner) core.SnapshotMap[string, wiretypes.RuntimeSessionView] {
		return owner.sessions
	})
	running = make(map[string]struct{})
	for record := range snapshot.records(snapshot.indexes.running) {
		if owns, known := snapshot.state.OwnsEnvironment(record.ID); !known || !owns || snapshot.state.Subagents.ContainsKey(record.ID) {
			continue
		}
		running[record.ID] = struct{}{}
		view := views.GetShared(record.ID)
		if view == nil || !view.Connected || view.Operational == nil {
			continue
		}
		worker := view.Operational.Get()
		// An older worker publishes no inquiry, whatever its session did.
		if worker.RelayProtocolVersion == nil || *worker.RelayProtocolVersion < core.RelayIdleParkProtocol {
			continue
		}
		idle := core.NewIdleContext(record.HarnessKind, core.WorkerReplacementIdlePark)
		if !worker.IdleFor(&idle).IsIdle() {
			continue
		}
		var episode idleParkEpisode
		if inquiry := worker.ParkInquiry; inquiry != nil {
			episode = idleParkEpisode{state: inquiry.State, since: inquiry.Since}
		}
		switch episode.state {
		case core.ParkStateDone:
			// The agent said so on the user's word, or was asked: that holds
			// without a limit too.
		case core.ParkStateAsked:
			continue
		default:
			// Without a start the session was idle before its worker opened.
			// The worker knows since when it can say so.
			if !limited || worker.IdleSinceMs != nil && now.Sub(time.UnixMilli(*worker.IdleSinceMs)) < limit {
				continue
			}
		}
		candidates = append(candidates, idleParkCandidate{id: record.ID, episode: episode})
	}
	return candidates, running, nil
}

// due marks and returns the candidates that are neither being handled nor
// waiting for another attempt.
func (s *idleParkSweeper) due(candidates []idleParkCandidate, running map[string]struct{}, now time.Time) []idleParkCandidate {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, attempt := range s.attempts {
		if _, runs := running[id]; !runs && !attempt.inFlight {
			delete(s.attempts, id)
		}
	}
	var due []idleParkCandidate
	for _, candidate := range candidates {
		attempt := s.attempts[candidate.id]
		if attempt != nil && attempt.inFlight {
			continue
		}
		if attempt == nil || attempt.episode != candidate.episode {
			attempt = &idleParkAttempt{episode: candidate.episode}
			s.attempts[candidate.id] = attempt
		}
		if now.Before(attempt.next) {
			continue
		}
		attempt.inFlight = true
		due = append(due, candidate)
	}
	return due
}

func (s *idleParkSweeper) process(ctx context.Context, candidate idleParkCandidate, terms core.IdleParkTerms, longest time.Duration) {
	var refused string
	var err error
	if candidate.episode.state == core.ParkStateWaiting {
		refused, err = s.cfg.ask(ctx, candidate.id, candidate.episode.since, terms)
	} else {
		refused, err = s.cfg.park(ctx, candidate.id, terms)
	}
	// These say that now is the wrong moment, not that something failed.
	if errors.Is(err, sessionruntime.ErrIdleParkUnsupported) || sessionruntime.RelayJobDeferredMarks(err) || isUpgradeHandoffRefusal(err) ||
		errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) {
		refused, err = err.Error(), nil
	}

	s.mu.Lock()
	attempt := s.attempts[candidate.id]
	attempt.inFlight = false
	if refused == "" && err == nil {
		// The worker's next view shows a new episode, or none.
		attempt.next, attempt.delay = time.Time{}, 0
		s.mu.Unlock()
		return
	}
	attempt.delay = min(max(2*attempt.delay, idleParkFirstRetry), longest)
	attempt.next = s.cfg.now().Add(attempt.delay)
	next := attempt.next
	report := err != nil && attempt.errorText != err.Error()
	if err != nil {
		attempt.errorText = err.Error()
	}
	s.mu.Unlock()
	switch {
	case report:
		slog.Warn("could not park an idle session; it keeps running and will be tried again",
			"session_id", candidate.id, "next_retry_at", next, "error", err)
	case err != nil:
		slog.Debug("could not park an idle session again", "session_id", candidate.id, "next_retry_at", next, "error", err)
	default:
		slog.Debug("idle session not parked", "session_id", candidate.id, "question", candidate.episode.state == core.ParkStateWaiting, "reason", refused, "next_retry_at", next)
	}
}

// askParkQuestion has the session's agent asked what it waits for before the
// session is parked. refused says why it was not asked: everything that
// forbids a park forbids the question, whose answer would lead to nothing. The
// question ends nothing, so work that begins after these checks is not harmed.
func (r *RuntimeState) askParkQuestion(ctx context.Context, sessionID string, since uint64, terms core.IdleParkTerms) (refused string, err error) {
	admission, err := core.UpgradeActivityUnlessDraining("question before a park")
	if err != nil {
		return "", err
	}
	defer admission.Release()
	if _, busy := r.sessionLifecycleBusy(sessionID); busy {
		return idleParkOtherOperation, nil
	}
	if refused := r.idleParkRefusal(sessionID); refused != "" {
		return refused, nil
	}
	loaded := WithControllerOf(r, func(current *controller.Controller) controller.Controller {
		return controller.Controller{Config: current.Config, State: current.State}
	})
	session := loaded.State.Sessions.GetShared(sessionID)
	if session == nil || session.State != core.SessionStateRunning {
		return idleParkNotRunning, nil
	}
	refused, err = blocking(ctx, func() (string, error) { return loaded.IdleParkRefusal(session) })
	if err != nil || refused != "" {
		return refused, err
	}
	model := withOwner(r, func(owner *runtimeStateOwner) *string {
		view := owner.sessions.GetShared(sessionID)
		if view == nil || view.Operational == nil {
			return nil
		}
		worker := view.Operational.Get()
		return core.EffectiveSessionConfigFromOperational(worker.Config, worker.ConfigOptions).Model
	})
	if model != nil && loginQuotaExhausted(session.LastProfile, *model) {
		return "its login's quota is used up, so the agent could not answer", nil
	}
	handle, err := r.sessionManager.Session(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return handle.AskParkQuestion(ctx, since, terms)
}
