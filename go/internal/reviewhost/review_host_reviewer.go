// Port of mj-review-host/src/review_host/reviewer.rs.

package reviewhost

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// ReviewerAction runs one reviewer action for a running review.
//
// A foreground operation can hold the session's worker for a few seconds
// while a review runs: an export's checkpoint, a recovery copy that started
// just before the review's hold, a move. The worker then refuses or cancels
// the reviewer action, which did nothing, so the review waits that operation
// out and asks again instead of failing (3444, 2026-10-04: an export's
// checkpoint refused the follow-up review's reviewer launch). Preparation has
// the same rule (afterBackgroundWork); this covers the running review. Any
// other error, or one that outlasts LifecycleWait, is returned.
func ReviewerAction(ctx context.Context, control sessionruntime.SessionManagerControl, sessionID string, role *string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	handle, err := control.Session(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(LifecycleWait)
	changes := control.SessionGate.Subscribe()
	for {
		markSeen(changes)
		outcome, err := handle.Reviewer(ctx, action)
		if err != nil && accounts.PreemptedByLifecycle(err.Error()) && time.Now().Before(deadline) {
			slog.Info("a running review waits for another operation on the session",
				"session_id", sessionID, "operation", action.OperationName(), "reason", err.Error())
			waiting, stop := context.WithDeadline(ctx, deadline)
			waited := control.SessionGate.WaitForLeaseReturn(waiting, sessionID, changes)
			stop()
			if waited != nil {
				return nil, err
			}
			continue
		}
		return outcome, err
	}
}

// LifecycleWait is how long a running review's reviewer action waits out a
// foreground operation holding the session before the review reports the
// refusal.
const LifecycleWait = 300 * time.Second

// PreparationStages is the step of review preparation in progress.
//
// Each step logs when it starts and ends with its duration, so a slow
// preparation names the step it spent its time in, and a cancellation says
// which step it interrupted (#1503).
type PreparationStages struct {
	mu      sync.Mutex
	current *preparationStageEntry
}

// preparationStageEntry is the step in progress and when it started (Rust's
// `Option<(&'static str, Instant)>`).
type preparationStageEntry struct {
	stage   string
	started time.Time
}

// enter starts stage; the returned guard logs its end when released, which
// includes a cancellation ending the step.
func (p *PreparationStages) enter(sessionID string, stage string) *preparationStage {
	started := time.Now()
	p.mu.Lock()
	p.current = &preparationStageEntry{stage: stage, started: started}
	p.mu.Unlock()
	slog.Debug("review preparation stage started", "session_id", sessionID, "stage", stage)
	return &preparationStage{sessionID: sessionID, stage: stage, started: started}
}

// Cancelled is the refusal for a preparation cancelled now, naming the step it
// stopped.
func (p *PreparationStages) Cancelled() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		return "review preparation cancelled"
	}
	return fmt.Sprintf("review preparation cancelled while %s (after %d s)", p.current.stage, int64(time.Since(p.current.started)/time.Second))
}

// preparationStage is the guard of one step: Rust's `PreparationStage`, which
// logs when dropped. Release it on every path out of the step (defer).
type preparationStage struct {
	sessionID string
	stage     string
	started   time.Time
}

// release is Rust's Drop: it logs that the stage ended.
func (g *preparationStage) release() {
	slog.Debug("review preparation stage ended", "session_id", g.sessionID, "stage", g.stage, "elapsed_ms", time.Since(g.started).Milliseconds())
}

// ReviewScope is which repositories a review covers, as its requester asked.
// Sealed: one struct per variant.
//
//sumtype:decl
type ReviewScope interface{ isReviewScope() }

// ReviewScopeWorkingDirectory is the repository that contains the session's
// working directory: the agent's `request_review` without `paths`.
type ReviewScopeWorkingDirectory struct{}

// ReviewScopePaths is the worktrees an agent named, reviewed together.
type ReviewScopePaths struct{ Paths []string }

// ReviewScopeWorkspace is every workspace repository: a person's `/review`,
// `mj review start` or `POST /review`, which name no repository.
type ReviewScopeWorkspace struct{}

func (ReviewScopeWorkingDirectory) isReviewScope() {}
func (ReviewScopePaths) isReviewScope()            {}
func (ReviewScopeWorkspace) isReviewScope()        {}

// CaptureScope is the repositories a review captures, for the worker's
// `CaptureDelta`. nil asks the worker for every workspace repository. The
// worker resolves `.` against the working directory. A worker older than
// worktree review cannot take a scope: it captures every repository for a
// request that names none, and refuses explicit paths. The error is a
// StartRefusal.
func CaptureScope(scope ReviewScope, protocol uint32) (*[]string, error) {
	scoped := protocol >= core.RelayWorktreeReviewProtocol
	switch scope := scope.(type) {
	case ReviewScopeWorkspace:
		return nil, nil
	case ReviewScopeWorkingDirectory:
		if scoped {
			return &[]string{"."}, nil
		}
		return nil, nil
	case ReviewScopePaths:
		if scoped {
			paths := slices.Clone(scope.Paths)
			return &paths, nil
		}
	}
	return nil, StartRefusal("the session's worker predates worktree review; restart the session")
}

// prepareBlocking is `spawn_blocking(work).await` for a preparation step: a
// failure to run the work is a refusal that says preparation stopped, and the
// work's own error is the refusal as it stands.
func prepareBlocking(ctx context.Context, work func() error) error {
	failure, err := core.SpawnBlocking(work).Join(ctx)
	if err != nil {
		return StartRefusal(fmt.Sprintf("preparing review: %s", err))
	}
	if failure != nil {
		return StartRefusal(failure.Error())
	}
	return nil
}

// connectedView is the session's view once the daemon has connected to its
// worker. Until the daemon's first attach ends, for example just after a daemon
// restart, the view is still connecting and the worker may be fine, so this
// waits for the attach, which ends connected or with an error. The view's
// connectivity and sessionruntime.StoreOutage decide each case; only a worker
// that really cannot be reached needs a Resume.
//
// The wait has a bound of its own, as each step of preparation does (#1503):
// the requester stops waiting for the reply without cancelling preparation,
// and an attach that has not ended by then would open a review long after the
// requester left.
func connectedView(ctx context.Context, handle *sessionruntime.ManagedSessionHandle) (client.ManagedSessionView, error) {
	waiting, stop := context.WithTimeout(ctx, ConnectionWait)
	defer stop()
	view := handle.CurrentView()
	for {
		if outage := sessionruntime.StoreOutage(view.Error); outage != nil {
			return view, StartRefusal(fmt.Sprintf("%s; request the review again once the database works", outage))
		}
		switch view.Connectivity() {
		case client.RelayConnected:
			return view, nil
		case client.RelayUnreachable:
			return view, StartRefusal("this session is not connected; resume it before requesting review")
		case client.RelayConnecting:
		}
		next, err := handle.Changed(waiting)
		if ctx.Err() != nil {
			// The caller words a cancellation by the stage it stopped.
			return view, ctx.Err()
		}
		if waiting.Err() != nil {
			return view, StartRefusal("Mjolnir is still connecting to the session's worker; request the review again in a moment")
		}
		if err != nil {
			// The session's actor retired: the session stopped, or a new actor
			// took over after a change of its target.
			return view, StartRefusal("Mjolnir stopped connecting to this session before it connected; request the review again, and resume the session if it has stopped")
		}
		view = next
	}
}

// Prepare gathers everything a review needs that only the database and the
// worker can answer. chainHeads is the commit each tracked review chain last
// reported; the worker checks whether it landed on the remote default branch.
//
// The caller cancels preparation by cancelling ctx. The error is a
// StartRefusal, or ctx's error once ctx is cancelled.
func Prepare(ctx context.Context, control sessionruntime.SessionManagerControl, environment ReviewEnvironment, sessionID string, config core.ReviewConfig, stages *PreparationStages, scope ReviewScope, defaultBase bool, chainHeads map[string]string) (prepared Prepared, failure error) {
	{
		stage := stages.enter(sessionID, "checking the session's project source")
		err := prepareBlocking(ctx, func() error { return environment.ReviewRefusal(sessionID) })
		stage.release()
		if err != nil {
			return Prepared{}, err
		}
	}
	stage := stages.enter(sessionID, "looking up the session")
	handle, err := control.Session(ctx, sessionID)
	stage.release()
	if err != nil {
		return Prepared{}, StartRefusal(fmt.Sprintf("%s; resume the session before requesting review", err))
	}
	// Capture actions and primary prompt submissions are serialized by the
	// same session actor. Anything accepted before the admission hold is
	// reflected here; anything after it was refused by the actor.
	stage = stages.enter(sessionID, "waiting for Mjolnir to connect to the session's worker")
	view, err := connectedView(ctx, handle)
	stage.release()
	if err != nil {
		return Prepared{}, err
	}
	snapshot := view.Snapshot
	var protocol uint32
	if version := snapshot.Operational.Get().RelayProtocolVersion; version != nil {
		protocol = *version
	}
	if protocol < core.RelayPushReviewProtocol {
		return Prepared{}, StartRefusal("the session's worker predates push review; restart the session")
	}
	repositories, err := CaptureScope(scope, protocol)
	if err != nil {
		return Prepared{}, err
	}
	// The capture and the reviewer choice share one bound on waiting for
	// background work.
	deadline := time.Now().Add(BackgroundWorkWait)
	// Keep recovery copies and worker upgrades from interrupting reviewers. A
	// copy already running is waited for, not preempted.
	stage = stages.enter(sessionID, "waiting for background work on the session")
	background, err := HoldBackgroundWork(ctx, environment, sessionID, deadline)
	stage.release()
	if err != nil {
		return Prepared{}, err
	}
	// Whatever returns without a Prepared lets go of the hold, as Rust's drop
	// does.
	defer func() {
		if failure != nil && background != nil {
			background.Release()
		}
	}()
	// Capture committed work before choosing reviewers. Matching trees need no
	// reviewer, and capture refusals go straight back to the caller.
	stage = stages.enter(sessionID, "capturing the change set through the worker")
	outcome, err := afterBackgroundWork(ctx, control.SessionGate, sessionID, deadline, func(ctx context.Context) (client.ReviewerOutcome, error) {
		action := client.ReviewerActionCaptureDelta{
			Repositories: repositories,
			DefaultBase:  defaultBase && protocol >= core.RelayStackedReviewProtocol,
		}
		// An older worker cannot decode the field, so it is sent only to one
		// that reports the heads back.
		if protocol >= core.RelayReviewLandingProtocol && len(chainHeads) > 0 {
			action.ChainHeads = chainHeads
		}
		return handle.Reviewer(ctx, action)
	})
	stage.release()
	if err != nil {
		return Prepared{}, StartRefusal(err.Error())
	}
	delta, isDelta := outcome.(client.ReviewerOutcomeDelta)
	if !isDelta {
		return Prepared{}, StartRefusal(Unexpected(async.Result[client.ReviewerOutcome]{Value: outcome}))
	}
	captured := delta.Repositories
	landed := map[string]string{}
	for _, root := range delta.LandedRoots {
		if head := chainHeads[root]; head != "" {
			landed[root] = head
		}
	}
	if len(captured) == 0 || !slices.ContainsFunc(captured, func(delta core.RepoDelta) bool { return !sameOptional(delta.BaseCommit, delta.HeadCommit) }) {
		message := "nothing to review because base == HEAD"
		if slices.ContainsFunc(captured, func(delta core.RepoDelta) bool { return delta.Stacked != nil }) {
			message = "nothing to review because base == HEAD; pass base: \"default\" to review against the default branch"
		}
		return Prepared{}, StartRefusal(message)
	}
	if review.TreesUnchanged(captured) {
		return Prepared{
			Seed:     SeedFromSession(&snapshot.Materialized),
			Protocol: protocol,
			// No reviewer process starts for a turn with nothing to review.
			Reviewers:  []ReviewerIdentity{{}},
			Captured:   captured,
			Landed:     landed,
			Background: background,
		}, nil
	}
	stage = stages.enter(sessionID, "choosing reviewers")
	reviewers, err := afterBackgroundWork(ctx, control.SessionGate, sessionID, deadline, func(ctx context.Context) ([]core.ResolvedReviewSettings, error) {
		return environment.Resolve(ctx, handle, config)
	})
	stage.release()
	if err != nil {
		return Prepared{}, StartRefusal(err.Error())
	}
	// Each reviewer holds a placement reserved for its child. Whatever
	// returns without the reviewers in a Prepared gives the placements back,
	// as Rust's drop of the vector does; a panic counts as such a return.
	reviewersHandedOn := false
	defer func() {
		if !reviewersHandedOn {
			for index := range reviewers {
				reviewers[index].Reservation.Release()
			}
		}
	}()
	stage = stages.enter(sessionID, "checking reviewer profiles")
	defer stage.release()
	for index := range reviewers {
		profile := reviewers[index].Profile
		if err := prepareBlocking(ctx, func() error { return environment.Check(sessionID, profile) }); err != nil {
			return Prepared{}, err
		}
	}
	// The writer is an aid: any trouble choosing it leaves the review to run
	// without a brief and tells the requester, instead of refusing the review.
	var briefWriter *ReviewerIdentity
	var briefSkipped *string
	if config.BriefWriter != nil {
		if choice := config.BriefWriter.Choice(); choice != nil {
			chosenStage := stages.enter(sessionID, "choosing the brief writer")
			defer chosenStage.release()
			writer, err := environment.ResolveChoice(ctx, *choice)
			if err == nil {
				profile := writer.Profile
				checked, joined := core.SpawnBlocking(func() error { return environment.Check(sessionID, profile) }).Join(ctx)
				switch {
				case joined != nil:
					err = fmt.Errorf("checking the brief writer: %w", joined)
				case checked != nil:
					err = checked
				}
			}
			if err != nil {
				// A writer that will not run gives its placement back (a
				// writer that failed to resolve holds none).
				writer.Reservation.Release()
				reason := err.Error()
				briefSkipped = &reason
			} else {
				briefWriter = &writer
			}
		}
	}
	reviewersHandedOn = true
	return Prepared{
		Seed:         SeedFromSession(&snapshot.Materialized),
		Protocol:     protocol,
		Reviewers:    slices.Clone(reviewers),
		BriefWriter:  briefWriter,
		BriefSkipped: briefSkipped,
		Captured:     captured,
		Landed:       landed,
		Background:   background,
	}, nil
}

// sameOptional is Rust's equality of two `Option<String>`.
func sameOptional(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// BackgroundWorkWait is how long a review waits for other work holding its
// session, such as the automatic recovery copy the same finished turn starts,
// before it gives up.
const BackgroundWorkWait = 120 * time.Second

// ConnectionWait is how long a review waits for the daemon's first attach to
// the session's worker. It is the same length as BackgroundWorkWait, the
// longest a review already waits for its session.
const ConnectionWait = BackgroundWorkWait

// HoldBackgroundWork holds the session's background work off its worker until
// the returned hold is released, waiting until deadline for work already
// running. Everything in the review host that sends reviewer work to the
// worker takes this first: the worker refuses that work while a recovery copy
// holds its checkpoint barrier, and only the gate behind this hold knows
// whether one is running. The hold is nil when the environment holds nothing;
// the error is a StartRefusal.
func HoldBackgroundWork(ctx context.Context, environment ReviewEnvironment, sessionID string, deadline time.Time) (BackgroundHold, error) {
	waiting, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	hold := environment.HoldBackgroundWork(waiting, sessionID, deadline)
	if waiting.Err() != nil {
		if hold != nil {
			hold.Release()
		}
		return nil, StartRefusal(fmt.Sprintf("waiting for background work on session %s exceeded the review preparation deadline", sessionID))
	}
	return hold, nil
}

// afterBackgroundWork runs one step of review preparation, trying again while
// a lifecycle operation holds the session.
//
// The review's background hold keeps recovery copies and worker upgrades from
// starting, but a foreground lifecycle operation (a suspend, a move) can
// still refuse or cancel the capture or the reviewer choice. The step tries
// again until deadline instead of giving up. Cancelling the review cancels
// ctx. The error is the step's own, a message.
func afterBackgroundWork[T any](ctx context.Context, gate *core.RecoveryGate, sessionID string, deadline time.Time, step func(ctx context.Context) (T, error)) (T, error) {
	attempt := 0
	changes := gate.Subscribe()
	for {
		markSeen(changes)
		attempt++
		value, err := step(ctx)
		if err != nil && accounts.PreemptedByLifecycle(err.Error()) && time.Now().Before(deadline) {
			slog.Info("code review waits for another operation on the session",
				"session_id", sessionID, "attempt", attempt, "reason", err.Error())
			waiting, stop := context.WithDeadline(ctx, deadline)
			waited := gate.WaitForLeaseReturn(waiting, sessionID, changes)
			stop()
			if waited != nil {
				return value, err
			}
			continue
		}
		return value, err
	}
}

// StartRefusalNotice is the transcript line a review that could not start
// leaves behind. The refusal alone ("session is reserved for a lifecycle
// operation") did not say that it was about the review, or what happens to the
// change (I1-14).
func StartRefusalNotice(reason string) string {
	// Internal lifecycle refusals name the actor's mechanism, not anything a
	// person did (I1-14, I2-9).
	if accounts.PreemptedByLifecycle(reason) {
		reason = "another operation was using the session"
	}
	return fmt.Sprintf("Review did not start: %s. Commit tracked changes and request review again.", reason)
}

// ResolutionNotice is the transcript line a resolution leaves behind, when it
// adds information; false when it adds none.
func ResolutionNotice(phase core.TurnReviewPhase, lastVerdict core.ReviewVerdict) (l10n.Message, bool) {
	resolved, isResolved := phase.(core.TurnReviewPhaseResolved)
	if !isResolved {
		return l10n.Message{}, false
	}
	switch resolved.Resolution {
	case core.ResolutionCompleted:
		if failed, isFailed := lastVerdict.(core.ReviewVerdictFailed); isFailed {
			return l10n.Msg("Review failed: %s", failed.Message()), true
		}
		return l10n.Message{}, false
	default:
		switch verdict := lastVerdict.(type) {
		case core.ReviewVerdictClean:
			return l10n.Msg("Review cancelled: stopped waiting for approval recording. The worker may already have recorded approval; if it did, the push is allowed. Otherwise, request review again."), true
		case core.ReviewVerdictFailed:
			return l10n.Msg("Review failed: %s. The change stays unreviewed", verdict.Message().WithQuotes(shortFailureReason)), true
		default:
			return l10n.Msg("Review cancelled"), true
		}
	}
}

// shortFailureReason is the first line of an error a failure quotes, cut to 160
// characters.
func shortFailureReason(quoted string) string {
	line, _, _ := strings.Cut(quoted, "\n")
	line = strings.TrimSuffix(line, "\r")
	if runes := []rune(line); len(runes) > 160 {
		return string(runes[:160]) + "…"
	}
	return line
}

// SeedFromSession is the review's task and user messages from the session
// transcript: the latest user prompt is the task, and every user message since
// the last context boundary is intent. Delivered decision responses quote the
// agent-written card for reference; only the selection and note are user-authored.
// Declined findings for captured repositories are added when the review starts.
func SeedFromSession(session *core.MaterializedSession) core.TurnReviewSeed {
	task := ""
	latestDecision := ""
	userMessages := []core.UserMessage{}
	var contextStart uint64
	for _, item := range session.Transcript {
		if core.IsContextBoundary(item.StableID) {
			contextStart = max(contextStart, item.Position)
		}
	}
	for _, item := range session.Transcript {
		if contextStart != 0 && item.Position <= contextStart {
			continue
		}
		if msg, ok := item.Body.(core.TranscriptBodyMessage); ok && msg.Event != nil && msg.Event.IsDecisionResponse() {
			if raw, ok := msg.Event.MessageText(); ok {
				if text := strings.TrimSpace(raw); text != "" {
					userMessages = append(userMessages, core.UserMessagePrompt(text))
					latestDecision = text
				}
			}
		}
		user, isUser := item.Body.(core.TranscriptBodyUser)
		if !isUser {
			continue
		}
		text := strings.TrimSpace(core.MaterializedContentText(user.Content))
		if text == "" {
			continue
		}
		stableID := item.StableID
		if !core.IsUserAuthoredMessage(&stableID, text) {
			continue
		}
		task = text
		// Reviewers need the complete chronological user history to tell a
		// current steering prompt from an earlier requirement. `task`
		// separately identifies the latest outer prompt.
		userMessages = append(userMessages, core.UserMessagePrompt(text))
	}
	if task == "" {
		task = latestDecision
	}
	return core.TurnReviewSeed{
		Task:         task,
		UserMessages: userMessages,
		Declined:     []core.ReviewOverride{},
	}
}
