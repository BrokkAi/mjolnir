// Port of mj-cli/src/dashboard/startup_prompts.rs.
//
// Ordered host requests and durable receipts for prompts entered before
// attachment.

package cli

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// finishNotificationReply is the one outcome owner for detached replies,
// including admission failures and durable refusals. The card may no longer
// exist when either arrives. result is nil when the reply was accepted;
// otherwise its text is the failure. savedApart is whether the daemon already
// holds the text as a detached draft, so no composer takes a second copy.
func finishNotificationReply(dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat, sessionID string, prompt *chat.StartupPrompt, result error, savedApart bool) bool {
	settled, recoverableInCard := dashboard.NotificationReplyFinished(sessionID, prompt.CommandID, result)
	if !settled {
		return false
	}
	if result != nil {
		var recovery string
		switch {
		case recoverableInCard:
			recovery = l10n.T("The reply remains in the Notifications pane and this notice.")
		case savedApart:
			recovery = l10n.T("To recover it, open Workspaces and choose Drafts.")
		default:
			var restored *error
			if active := chats[sessionID]; !dashboard.HasStandbyComposer(sessionID) && active != nil {
				if active.Draft() == "" {
					err := active.RestoreStartupPrompt(*prompt)
					restored = &err
				}
			} else if draft, ok := dashboard.StandbyPromptDraft(sessionID); !ok || draft == "" {
				err := dashboard.RestoreStartupPrompt(sessionID, *prompt)
				restored = &err
			}
			switch {
			case restored != nil && *restored == nil:
				recovery = l10n.T("The unsent text is in the session composer; open the session to retry.")
			case restored != nil:
				recovery = l10n.F("Could not restore the composer (%s); copy the unsent text from this notice.", *restored)
			default:
				recovery = l10n.T("The existing composer draft is kept; copy the unsent text from this notice.")
			}
		}
		dashboard.ReportNotificationReplyFailure(sessionID, prompt.Payload.Text, result.Error(), recovery)
	}
	return true
}

// retryAdmission runs attempt until it reports done or settlement ends,
// backing off from one second, doubling to at most thirty, between
// attempts. attempt's context ends with settlement.
func retryAdmission(settlement context.Context, attempt func(ctx context.Context) bool) {
	backoff := time.Second
	for {
		// biased: a settled prompt never starts another attempt.
		if settlement.Err() != nil {
			return
		}
		if attempt(settlement) {
			return
		}
		if settlement.Err() != nil {
			return
		}
		sleep := time.NewTimer(backoff)
		select {
		case <-settlement.Done():
			sleep.Stop()
			return
		case <-sleep.C:
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// admissionFailureIsDefinite reports whether err proves the request was
// not accepted. A conflict describes another immutable request under the
// original ID; it cannot establish that the original request was
// unaccepted.
func admissionFailureIsDefinite(err error) bool {
	if errors.As(err, new(wiretypes.StartupPromptIdentityConflict)) {
		return false
	}
	var refusal client.DaemonRefusal
	return errors.As(err, &refusal) && !refusal.DeliveryUnconfirmed()
}

// saveJob is one ordered startup request (Rust's pinned boxed future).
type saveJob func(ctx context.Context)

// sessionMailboxCapacity is the Rust mailbox channel's bound.
const sessionMailboxCapacity = 64

// sessionMailbox runs one session's startup requests in order on a worker
// of its own, which stops when the mailbox is closed (Rust's
// AbortOnDropHandle).
type sessionMailbox struct {
	sender chan saveJob
	stop   context.CancelFunc
	// workerDone is closed once the worker has returned, whether it was
	// stopped or died: the closed receiver Rust's sender then finds.
	workerDone <-chan struct{}
}

func newSessionMailbox() *sessionMailbox {
	sender := make(chan saveJob, sessionMailboxCapacity)
	ctx, stop := context.WithCancel(context.Background())
	worker := core.Spawn(func() struct{} {
		for {
			select {
			case <-ctx.Done():
				return struct{}{}
			case work := <-sender:
				work(ctx)
			}
		}
	})
	go func() {
		if _, err := worker.Join(context.Background()); err != nil {
			slog.Error("ordered startup request worker failed", "error", err)
		}
	}()
	return &sessionMailbox{sender: sender, stop: stop, workerDone: worker.Done()}
}

// admit queues work without waiting, or fails when the queue is full or
// gone. The error text is tokio's TrySendError display.
func (m *sessionMailbox) admit(work saveJob) error {
	select {
	case <-m.workerDone:
		return l10n.Errorf("startup request queue is unavailable: channel closed")
	default:
	}
	select {
	case m.sender <- work:
		return nil
	default:
		return l10n.Errorf("startup request queue is unavailable: no available capacity")
	}
}

// startupPrompts tracks every prompt queued before its session attached,
// from admission to a durable outcome. The zero value is Rust's Default.
type startupPrompts struct {
	mailboxes          map[string]*sessionMailbox
	pending            map[string]map[string]trackedPrompt
	polls              map[string]*outcomePoll
	nextOrder          uint64
	moves              map[string]moveAdmission
	nextMoveGeneration uint64
}

// heldSave keeps a quit waiting while a prompt is held for its move's
// origin.
type heldSave struct {
	guard *client.CriticalOperationGuard
}

// moveAdmission is the move a session's held prompts wait for.
type moveAdmission struct {
	generation uint64
	phase      moveAdmissionPhase
}

// moveAdmissionPhase is how far a session's move has come.
//
//sumtype:decl
type moveAdmissionPhase interface{ isMoveAdmissionPhase() }

type moveAdmissionPhasePreparing struct{ id *string }

type moveAdmissionPhaseReady struct{ id string }

type moveAdmissionPhaseCompleted struct{ id string }

type moveAdmissionPhaseFailed struct{ id *string }

func (moveAdmissionPhasePreparing) isMoveAdmissionPhase() {}
func (moveAdmissionPhaseReady) isMoveAdmissionPhase()     {}
func (moveAdmissionPhaseCompleted) isMoveAdmissionPhase() {}
func (moveAdmissionPhaseFailed) isMoveAdmissionPhase()    {}

// originAdmission is what a prompt naming a move origin may do now.
type originAdmission uint8

const (
	originAdmissionHold originAdmission = iota
	originAdmissionSend
	originAdmissionRefuse
)

// trackedPrompt is one queued prompt: waiting for its outcome, refused but
// not back in the composer yet, or settled.
//
//sumtype:decl
type trackedPrompt interface{ isTrackedPrompt() }

// trackedPromptWaiting is a prompt still waiting for a durable outcome; the
// map holds it by pointer so it is updated in place.
type trackedPromptWaiting struct {
	prompt         chat.StartupPrompt
	inheritedDraft *string
	recalled       bool
	admissionError *string
	order          uint64
	held           *heldSave
	// settlement ends once the prompt settles (Rust's CancellationToken);
	// settle ends it.
	settlement context.Context
	settle     context.CancelFunc
}

// trackedPromptRefused is a prompt that will not be sent and does not fit in
// the composer. Its outcome is final: it waits only for its composer to move
// on from the version it did not fit in, or for the user to recall it.
type trackedPromptRefused struct {
	prompt         chat.StartupPrompt
	inheritedDraft *string
	order          uint64
	reason         string
	// offered is whether the daemon was asked to queue the prompt, and so
	// knows it was refused. It never heard of one that was still held.
	offered  bool
	composer chat.ComposerVersion
	// failure is why it did not fit, as last shown.
	failure string
}

type trackedPromptSettled struct{}

func (*trackedPromptWaiting) isTrackedPrompt() {}
func (*trackedPromptRefused) isTrackedPrompt() {}
func (trackedPromptSettled) isTrackedPrompt()  {}

// outcomePoll is one session's outcome query and its backoff.
type outcomePoll struct {
	// task stops the query in flight (Rust's AbortOnDropHandle); nil when
	// none runs.
	task    context.CancelFunc
	next    time.Time
	backoff time.Duration
	offset  int
}

// newOutcomePoll is Rust's Default: due now, with a one-second backoff.
func newOutcomePoll() *outcomePoll {
	return &outcomePoll{next: time.Now(), backoff: time.Second}
}

// newSettlement is a fresh CancellationToken.
func newSettlement() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

// moveAdmissionPhaseIdentity is the operation id a phase names, if any.
func moveAdmissionPhaseIdentity(phase moveAdmissionPhase) *string {
	switch phase := phase.(type) {
	case moveAdmissionPhasePreparing:
		return phase.id
	case moveAdmissionPhaseFailed:
		return phase.id
	case moveAdmissionPhaseReady:
		return &phase.id
	case moveAdmissionPhaseCompleted:
		return &phase.id
	}
	return nil
}

func (p *startupPrompts) ensureMoves() {
	if p.moves == nil {
		p.moves = map[string]moveAdmission{}
	}
}

func (p *startupPrompts) setMovePhase(sessionID string, phase moveAdmissionPhase) {
	p.ensureMoves()
	current, exists := p.moves[sessionID]
	changed := false
	if exists {
		old, updated := moveAdmissionPhaseIdentity(current.phase), moveAdmissionPhaseIdentity(phase)
		changed = old != nil && updated != nil && *old != *updated
	}
	var generation uint64
	if changed {
		p.nextMoveGeneration++
		generation = p.nextMoveGeneration
	} else if exists {
		generation = current.generation
	}
	p.moves[sessionID] = moveAdmission{generation: generation, phase: phase}
}

func (p *startupPrompts) beginMove(sessionID string, id *string) {
	p.ensureMoves()
	p.nextMoveGeneration++
	p.moves[sessionID] = moveAdmission{
		generation: p.nextMoveGeneration,
		phase:      moveAdmissionPhasePreparing{id: id},
	}
}

func (p *startupPrompts) prepareMove(sessionID string, id *string) {
	admission, exists := p.moves[sessionID]
	if !exists {
		return
	}
	switch phase := admission.phase.(type) {
	case moveAdmissionPhasePreparing:
		if phase.id == nil {
			p.setMovePhase(sessionID, moveAdmissionPhasePreparing{id: id})
		}
	case moveAdmissionPhaseFailed:
		if phase.id == nil {
			p.setMovePhase(sessionID, moveAdmissionPhaseFailed{id: id})
		}
	default:
	}
}

// moveOrigin is the generation and operation id of a move still preparing
// or ready; false otherwise.
func (p *startupPrompts) moveOrigin(sessionID string) (generation uint64, id *string, ok bool) {
	admission, exists := p.moves[sessionID]
	if !exists {
		return 0, nil, false
	}
	switch phase := admission.phase.(type) {
	case moveAdmissionPhasePreparing:
		return admission.generation, phase.id, true
	case moveAdmissionPhaseReady:
		readyID := phase.id
		return admission.generation, &readyID, true
	default:
	}
	return 0, nil, false
}

// terminalMove is the generation, operation id and success of a move that
// completed or failed; ok is false otherwise.
func (p *startupPrompts) terminalMove(sessionID string) (generation uint64, id *string, completed bool, ok bool) {
	admission, exists := p.moves[sessionID]
	if !exists {
		return 0, nil, false, false
	}
	switch phase := admission.phase.(type) {
	case moveAdmissionPhaseCompleted:
		completedID := phase.id
		return admission.generation, &completedID, true, true
	case moveAdmissionPhaseFailed:
		return admission.generation, phase.id, false, true
	default:
	}
	return 0, nil, false, false
}

// observeMove records a move the daemon reported; terminal is nil while it
// runs, and whether it completed once it ended.
func (p *startupPrompts) observeMove(sessionID string, id string, terminal *bool) {
	if admission, exists := p.moves[sessionID]; exists {
		switch phase := admission.phase.(type) {
		case moveAdmissionPhasePreparing:
			if phase.id == nil || *phase.id != id {
				return
			}
		case moveAdmissionPhaseReady:
			if terminal != nil && phase.id != id {
				return
			}
		case moveAdmissionPhaseCompleted:
			if terminal != nil && phase.id != id {
				return
			}
		case moveAdmissionPhaseFailed:
			if terminal != nil && phase.id != nil && *phase.id != id {
				return
			}
		}
	}
	var state moveAdmissionPhase
	switch {
	case terminal == nil:
		state = moveAdmissionPhaseReady{id: id}
	case *terminal:
		state = moveAdmissionPhaseCompleted{id: id}
	default:
		failedID := id
		state = moveAdmissionPhaseFailed{id: &failedID}
	}
	p.setMovePhase(sessionID, state)
}

func (p *startupPrompts) finishMove(sessionID string, completed *string) {
	var state moveAdmissionPhase
	if completed != nil {
		state = moveAdmissionPhaseCompleted{id: *completed}
	} else {
		_, id, _ := p.moveOrigin(sessionID)
		state = moveAdmissionPhaseFailed{id: id}
	}
	p.setMovePhase(sessionID, state)
}

func (p *startupPrompts) originAdmission(sessionID string, origin *string) originAdmission {
	if origin == nil {
		return originAdmissionSend
	}
	admission, exists := p.moves[sessionID]
	if !exists {
		return originAdmissionHold
	}
	switch phase := admission.phase.(type) {
	case moveAdmissionPhaseReady:
		if phase.id == *origin {
			return originAdmissionSend
		}
	case moveAdmissionPhaseCompleted:
		if phase.id == *origin {
			return originAdmissionSend
		}
	case moveAdmissionPhasePreparing:
		if phase.id == nil || *phase.id == *origin {
			return originAdmissionHold
		}
	default:
	}
	return originAdmissionRefuse
}

// sortedPending is the sessions with tracked prompts in Rust's BTreeMap
// order.
func (p *startupPrompts) sortedPending() []string {
	return sortedKeys(p.pending)
}

func (p *startupPrompts) flushHeld(state *core.StateState, updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker) {
	type readyPrompt struct {
		order     uint64
		sessionID string
		id        string
	}
	var ready []readyPrompt
	refused := map[string]map[string]wiretypes.StartupPromptOutcome{}
	for _, sessionID := range p.sortedPending() {
		entries := p.pending[sessionID]
		for _, id := range sortedKeys(entries) {
			waiting, ok := entries[id].(*trackedPromptWaiting)
			if !ok || waiting.held == nil {
				continue
			}
			switch p.originAdmission(sessionID, waiting.prompt.MoveOperationID) {
			case originAdmissionSend:
				ready = append(ready, readyPrompt{order: waiting.order, sessionID: sessionID, id: id})
			case originAdmissionRefuse:
				if refused[sessionID] == nil {
					refused[sessionID] = map[string]wiretypes.StartupPromptOutcome{}
				}
				refused[sessionID][id] = wiretypes.StartupPromptOutcomeRefused{
					EncodedDraft: waiting.prompt.Payload.EncodeDraft(),
					Reason:       l10n.T("The move ended before this prompt was admitted; its draft is kept."),
				}
			case originAdmissionHold:
			}
		}
	}
	slices.SortStableFunc(ready, func(a, b readyPrompt) int { return cmp.Compare(a.order, b.order) })
	for _, entry := range ready {
		// The entry leaves the map whether or not it still matches, as
		// Rust's `remove` in the scrutinee does.
		entries := p.pending[entry.sessionID]
		removed := entries[entry.id]
		delete(entries, entry.id)
		waiting, ok := removed.(*trackedPromptWaiting)
		if !ok || waiting.held == nil {
			continue
		}
		held := waiting.held
		p.enqueue(
			namedSession{name: sessionNoticeName(state, entry.sessionID), id: entry.sessionID},
			waiting.prompt,
			waiting.inheritedDraft,
			updates,
			tracker,
		)
		// The held admission's guard ends once the queued request owns the
		// quit (Rust drops `_held` at the end of this arm).
		held.guard.Release()
	}
	for _, sessionID := range sortedKeys(refused) {
		report("restoring unadmitted move prompts", updates, dashboardIoUpdate(dashboardIoUpdateStartupPromptOutcomes{
			sessionID: sessionID,
			outcomes:  refused[sessionID],
		}))
	}
}

// retainUnconfirmed saves every prompt that is not settled with its composer's
// draft as the terminal closes. A startup receipt is queued again when the
// session is next opened.
func (p *startupPrompts) retainUnconfirmed(dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	for _, sessionID := range p.sortedPending() {
		entries := p.pending[sessionID]
		for _, id := range sortedKeys(entries) {
			var prompt chat.StartupPrompt
			var inheritedDraft *string
			switch entry := entries[id].(type) {
			case *trackedPromptWaiting:
				prompt, inheritedDraft = entry.prompt, entry.inheritedDraft
			case *trackedPromptRefused:
				prompt, inheritedDraft = entry.prompt, entry.inheritedDraft
				// A receipt saved beside the preview counts as already shown by
				// the session, and the next view of the session drops it. The
				// receipt may be the only copy of this prompt.
				clearFromComposer(sessionID, id, dashboard, chats)
				if !entry.offered {
					// The daemon would take this one as new and send it.
					if active := composerChat(dashboard, chats, sessionID); active != nil {
						active.RetainUnsentPrompt(prompt, entry.reason)
					} else {
						dashboard.RetainUnsentPrompt(sessionID, prompt, entry.reason)
					}
					p.settle(sessionID, id)
					continue
				}
			case trackedPromptSettled:
				continue
			}
			if active := composerChat(dashboard, chats, sessionID); active != nil {
				active.RetainStartupReceipt(prompt, inheritedDraft)
			} else {
				dashboard.RetainStartupReceipt(sessionID, prompt, inheritedDraft)
			}
		}
	}
}

func (p *startupPrompts) cancelUnadmitted(dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	refused := map[string]map[string]wiretypes.StartupPromptOutcome{}
	for _, sessionID := range p.sortedPending() {
		for id, entry := range p.pending[sessionID] {
			waiting, ok := entry.(*trackedPromptWaiting)
			if !ok || waiting.held == nil {
				continue
			}
			if refused[sessionID] == nil {
				refused[sessionID] = map[string]wiretypes.StartupPromptOutcome{}
			}
			refused[sessionID][id] = wiretypes.StartupPromptOutcomeRefused{
				EncodedDraft: waiting.prompt.Payload.EncodeDraft(),
				Reason:       l10n.T("The prompt was not admitted before closing this view."),
			}
		}
	}
	for _, sessionID := range sortedKeys(refused) {
		p.applyOutcomes(sessionID, refused[sessionID], dashboard, chats)
	}
}

func (p *startupPrompts) enqueue(session namedSession, prompt chat.StartupPrompt, inheritedDraft *string, updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker) {
	p.enqueueInner(session, prompt, inheritedDraft, updates, tracker, false)
}

func (p *startupPrompts) resume(session namedSession, prompt chat.StartupPrompt, inheritedDraft *string, updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker) {
	if _, ok := p.pending[session.id][prompt.CommandID]; ok {
		return
	}
	p.enqueueInner(session, prompt, inheritedDraft, updates, tracker, true)
}

// insertPending records a tracked prompt under its session. An entry it
// replaces is dropped, which ends the quit-blocking hold it carried.
func (p *startupPrompts) insertPending(sessionID, commandID string, entry trackedPrompt) {
	if p.pending == nil {
		p.pending = map[string]map[string]trackedPrompt{}
	}
	if p.pending[sessionID] == nil {
		p.pending[sessionID] = map[string]trackedPrompt{}
	}
	if replaced, ok := p.pending[sessionID][commandID].(*trackedPromptWaiting); ok && replaced.held != nil {
		replaced.held.guard.Release()
	}
	p.pending[sessionID][commandID] = entry
}

// release is the end of the tracker's life (Rust's Drop): every mailbox
// worker and outcome query stops, and every held prompt lets go of the quit
// it was holding.
func (p *startupPrompts) release() {
	for _, mailbox := range p.mailboxes {
		mailbox.stop()
	}
	for _, poll := range p.polls {
		if poll.task != nil {
			poll.task()
		}
	}
	for _, entries := range p.pending {
		for _, entry := range entries {
			if waiting, ok := entry.(*trackedPromptWaiting); ok && waiting.held != nil {
				waiting.held.guard.Release()
			}
		}
	}
}

// settledWith ends ctx when either parent does: one attempt runs under both
// the prompt's settlement and the mailbox worker that runs it. The returned
// func releases the link.
func settledWith(settlement, worker context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(settlement)
	unlink := context.AfterFunc(worker, cancel)
	return ctx, func() {
		unlink()
		cancel()
	}
}

// mailbox is the session's mailbox, opened on first use.
func (p *startupPrompts) mailbox(sessionID string) *sessionMailbox {
	if p.mailboxes == nil {
		p.mailboxes = map[string]*sessionMailbox{}
	}
	mailbox := p.mailboxes[sessionID]
	if mailbox == nil {
		mailbox = newSessionMailbox()
		p.mailboxes[sessionID] = mailbox
	}
	return mailbox
}

func (p *startupPrompts) enqueueInner(session namedSession, prompt chat.StartupPrompt, inheritedDraft *string, updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker, recovering bool) {
	sessionID := session.id
	label := l10n.F("queueing a prompt for session %s", session.name)
	guard := tracker.Begin(label)
	encodedDraft := prompt.Payload.EncodeDraft()
	settlement, settle := newSettlement()
	if !recovering && p.originAdmission(sessionID, prompt.MoveOperationID) != originAdmissionSend {
		p.insertPending(sessionID, prompt.CommandID, &trackedPromptWaiting{
			prompt:         prompt,
			inheritedDraft: inheritedDraft,
			order:          p.nextOrder,
			settlement:     settlement,
			settle:         settle,
			held:           &heldSave{guard: guard},
		})
		p.nextOrder++
		return
	}
	mailbox := p.mailbox(sessionID)
	admitted := mailbox.admit(func(worker context.Context) {
		// The guard ends with the job, however the job ends: finished,
		// settled, or dropped with its mailbox.
		defer guard.Release()
		attempts, unlink := settledWith(settlement, worker)
		defer unlink()
		retryAdmission(attempts, func(ctx context.Context) bool {
			// One slot, so the toUpdate below never blocks (Rust's oneshot).
			completed := make(chan bool, 1)
			task := spawnBackgroundAsync(
				label,
				updates,
				saveAckTimeout,
				func(ctx context.Context) (error, error) {
					daemonClient, err := ConnectOrStart(ctx)
					if err != nil {
						return nil, err
					}
					defer daemonClient.Close()
					err = daemonClient.QueueStartupPrompt(
						ctx,
						sessionID,
						prompt.CommandID,
						prompt.Payload.Text,
						prompt.Payload.ContentBlocks(),
						inheritedDraft,
						encodedDraft,
						prompt.MoveOperationID,
						prompt.DismissPriorityItem,
					)
					switch {
					case err == nil:
						return nil, nil
					case admissionFailureIsDefinite(err):
						return err, nil
					default:
						return nil, err
					}
				},
				func(definite error, err error) dashboardIoUpdate {
					result, definitelyUnaccepted, terminal := definite, true, true
					if err != nil {
						result, definitelyUnaccepted, terminal = err, false, false
					}
					completed <- terminal
					return dashboardIoUpdateStartupPromptQueued{
						sessionID:            sessionID,
						prompt:               prompt,
						err:                  result,
						definitelyUnaccepted: definitelyUnaccepted,
					}
				},
			)
			select {
			case <-task.done():
			case <-ctx.Done():
				// Dropping the attempt aborts its task (AbortOnDropHandle).
				task.abort()
				return false
			}
			if err := task.join(context.Background()); err != nil {
				slog.Error("startup admission supervisor failed", "error", err)
			}
			select {
			case terminal := <-completed:
				return terminal
			default:
				return false
			}
		})
	})
	if admitted != nil {
		// The work was never queued, so its guard ends with it.
		guard.Release()
		p.insertPending(sessionID, prompt.CommandID, &trackedPromptWaiting{
			prompt:         prompt,
			inheritedDraft: inheritedDraft,
			order:          p.nextOrder,
			settlement:     settlement,
			settle:         settle,
		})
		p.nextOrder++
		report("queueing startup prompt", updates, dashboardIoUpdate(dashboardIoUpdateStartupPromptQueued{
			sessionID:            sessionID,
			prompt:               prompt,
			err:                  admitted,
			definitelyUnaccepted: true,
		}))
		return
	}
	p.insertPending(sessionID, prompt.CommandID, &trackedPromptWaiting{
		prompt:         prompt,
		inheritedDraft: inheritedDraft,
		order:          p.nextOrder,
		settlement:     settlement,
		settle:         settle,
	})
	p.nextOrder++
}

func (p *startupPrompts) withdraw(session namedSession, prompt chat.StartupPrompt, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat, updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker) {
	sessionID := session.id
	// The daemon has no part in a prompt it never saw or has refused.
	switch entry := p.pending[sessionID][prompt.CommandID].(type) {
	case *trackedPromptWaiting:
		entry.recalled = true
		if entry.held != nil {
			p.settleInComposer(sessionID, prompt.CommandID, dashboard, chats)
			return
		}
	case *trackedPromptRefused:
		p.settleInComposer(sessionID, prompt.CommandID, dashboard, chats)
		return
	case trackedPromptSettled:
	}
	label := l10n.F("withdrawing a prompt for session %s", session.name)
	guard := tracker.Begin(label)
	commandID := prompt.CommandID
	mailbox := p.mailbox(sessionID)
	if err := mailbox.admit(func(worker context.Context) {
		defer guard.Release()
		job := spawnBackgroundAsync(
			label,
			updates,
			saveAckTimeout,
			func(ctx context.Context) (bool, error) {
				daemonClient, err := ConnectOrStart(ctx)
				if err != nil {
					return false, err
				}
				defer daemonClient.Close()
				return daemonClient.WithdrawStartupPrompt(ctx, sessionID, commandID)
			},
			func(withdrawn bool, err error) dashboardIoUpdate {
				return dashboardIoUpdateStartupPromptWithdrawn{
					sessionID: sessionID,
					prompt:    prompt,
					withdrawn: withdrawn,
					err:       err,
				}
			},
		)
		// A dropped mailbox detaches the job rather than aborting it: Rust
		// drops the JoinHandle, which does not abort.
		select {
		case <-job.done():
			if err := job.join(context.Background()); err != nil {
				slog.Error("startup withdrawal supervisor failed", "error", err)
			}
		case <-worker.Done():
		}
	}); err != nil {
		guard.Release()
		report("withdrawing startup prompt", updates, dashboardIoUpdate(dashboardIoUpdateStartupPromptWithdrawn{
			sessionID: sessionID,
			prompt:    prompt,
			err:       err,
		}))
	}
}

// isDecided is whether a tracked prompt's outcome is known, so that a late
// answer about it says nothing new.
func (p *startupPrompts) isDecided(sessionID, commandID string) bool {
	switch p.pending[sessionID][commandID].(type) {
	case trackedPromptSettled, *trackedPromptRefused:
		return true
	case *trackedPromptWaiting:
	}
	return false
}

// admissionFailed records a failed admission. False means admission is
// uncertain or already settled: never create a resendable duplicate.
func (p *startupPrompts) admissionFailed(sessionID, commandID, failure string, definite bool) bool {
	entry, ok := p.pending[sessionID][commandID]
	if !ok {
		return definite
	}
	waiting, ok := entry.(*trackedPromptWaiting)
	if !ok {
		return false
	}
	if definite {
		restore := !waiting.recalled
		waiting.retire()
		p.pending[sessionID][commandID] = trackedPromptSettled{}
		return restore
	}
	waiting.admissionError = &failure
	return false
}

func (p *startupPrompts) withdrawalNeedsReceipt(sessionID, commandID string) bool {
	switch entry := p.pending[sessionID][commandID].(type) {
	case trackedPromptSettled, *trackedPromptRefused:
		return true
	case *trackedPromptWaiting:
		return entry.admissionError != nil
	}
	return false
}

// awaitingOutcome is the session's prompts whose outcome only the daemon
// knows, in order of their ids.
func (p *startupPrompts) awaitingOutcome(sessionID string) []string {
	entries := p.pending[sessionID]
	var ids []string
	for _, id := range sortedKeys(entries) {
		if waiting, ok := entries[id].(*trackedPromptWaiting); ok && waiting.held == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

func (p *startupPrompts) poll(updates *async.Unbounded[dashboardIoUpdate]) {
	now := time.Now()
	for _, sessionID := range p.sortedPending() {
		ids := p.awaitingOutcome(sessionID)
		if len(ids) == 0 {
			continue
		}
		if p.polls == nil {
			p.polls = map[string]*outcomePoll{}
		}
		poll := p.polls[sessionID]
		if poll == nil {
			poll = newOutcomePoll()
			p.polls[sessionID] = poll
		}
		if poll.task != nil || poll.next.After(now) {
			continue
		}
		count := min(len(ids), 128)
		commandIDs := make([]string, 0, count)
		for index := range count {
			commandIDs = append(commandIDs, ids[(poll.offset%len(ids)+index)%len(ids)])
		}
		poll.offset = (poll.offset + len(commandIDs)) % len(ids)
		querySession := sessionID
		task := spawnBackgroundAsync(
			"checking queued prompt outcomes",
			updates,
			saveAckTimeout,
			func(ctx context.Context) (map[string]wiretypes.StartupPromptOutcome, error) {
				daemonClient, err := ConnectOrStart(ctx)
				if err != nil {
					return nil, err
				}
				defer daemonClient.Close()
				return daemonClient.StartupPromptOutcomes(ctx, querySession, commandIDs)
			},
			func(outcomes map[string]wiretypes.StartupPromptOutcome, err error) dashboardIoUpdate {
				return dashboardIoUpdateStartupPromptOutcomes{sessionID: querySession, outcomes: outcomes, err: err}
			},
		)
		poll.task = task.abort
	}
}

func (p *startupPrompts) outcomes(sessionID string, succeeded bool) {
	poll := p.polls[sessionID]
	if poll == nil {
		return
	}
	if poll.task != nil {
		poll.task()
	}
	poll.task = nil
	if succeeded {
		poll.backoff = time.Second
	} else {
		poll.backoff = min(poll.backoff*2, 30*time.Second)
	}
	poll.next = time.Now().Add(poll.backoff)
}

// sessionComposerVersion is the version of the composer that takes a
// session's refused prompts back.
func sessionComposerVersion(dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat, sessionID string) chat.ComposerVersion {
	if version, ok := dashboard.StandbyComposerVersion(sessionID); ok {
		return version
	}
	if active := chats[sessionID]; active != nil {
		return active.ComposerVersion()
	}
	return chat.ComposerVersion{}
}

// composerChat is the open chat whose composer takes a session's refused
// prompts back; nil when that is the standby composer.
func composerChat(dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat, sessionID string) *chat.ActiveChat {
	if dashboard.HasStandbyComposer(sessionID) {
		return nil
	}
	return chats[sessionID]
}

// retryRefused offers each refused prompt to its composer again once that
// composer has changed, and reports whether there is something new to draw.
func (p *startupPrompts) retryRefused(dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) bool {
	changed := false
	for _, sessionID := range p.sortedPending() {
		var refused []*trackedPromptRefused
		for _, entry := range p.pending[sessionID] {
			if entry, ok := entry.(*trackedPromptRefused); ok && entry.composer != sessionComposerVersion(dashboard, chats, sessionID) {
				refused = append(refused, entry)
			}
		}
		slices.SortFunc(refused, func(a, b *trackedPromptRefused) int { return cmp.Compare(a.order, b.order) })
		for _, entry := range refused {
			changed = p.restoreRefused(sessionID, entry, dashboard, chats) || changed
		}
	}
	return changed
}

func (p *startupPrompts) applyOutcomes(sessionID string, outcomes map[string]wiretypes.StartupPromptOutcome, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	// Ordered by admission, then by id as the BTreeMap they came in was.
	ordered := sortedKeys(outcomes)
	slices.SortStableFunc(ordered, func(a, b string) int {
		return cmp.Compare(p.orderOf(sessionID, a), p.orderOf(sessionID, b))
	})
	for _, commandID := range ordered {
		outcome := outcomes[commandID]
		// Only the first outcome counts.
		waiting, ok := p.pending[sessionID][commandID].(*trackedPromptWaiting)
		if !ok {
			continue
		}
		prompt := waiting.prompt
		var replyResult error
		// The daemon returns no draft for a prompt it saved apart.
		savedApart := false
		switch outcome := outcome.(type) {
		case wiretypes.StartupPromptOutcomeAccepted:
		case wiretypes.StartupPromptOutcomeRefused:
			replyResult = errors.New(outcome.Reason)
			savedApart = outcome.EncodedDraft == ""
		case wiretypes.StartupPromptOutcomeWithdrawn:
			replyResult = l10n.Errorf("The reply was withdrawn")
		}
		if finishNotificationReply(dashboard, chats, sessionID, &prompt, replyResult, savedApart) {
			p.settle(sessionID, commandID)
			continue
		}
		switch outcome := outcome.(type) {
		case wiretypes.StartupPromptOutcomeRefused:
			if savedApart {
				dashboard.SetFailureNotice(l10n.F("Queued prompt not sent. To recover it, open Workspaces and choose Drafts: %s", outcome.Reason))
				break
			}
			if !waiting.recalled {
				// The prompt is still here as it was queued, so the daemon's
				// copy of it is not needed.
				p.refuse(sessionID, waiting, outcome.Reason, dashboard, chats)
				continue
			}
			dashboard.SetFailureNotice(l10n.F("Queued prompt returned to the draft: %s", outcome.Reason))
		case wiretypes.StartupPromptOutcomeAccepted:
			if !waiting.recalled {
				break
			}
			// The error these return is only the one they are given.
			if active := composerChat(dashboard, chats, sessionID); active != nil {
				_, _ = active.StartupPromptWithdrawn(prompt, false, nil)
			} else {
				_, _ = dashboard.StartupPromptWithdrawn(sessionID, prompt, false, nil)
			}
		default:
		}
		p.settleInComposer(sessionID, commandID, dashboard, chats)
	}
}

// clearFromComposer removes a prompt's preview and saved receipt from the
// session's composer.
func clearFromComposer(sessionID, commandID string, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	if active := composerChat(dashboard, chats, sessionID); active != nil {
		active.SettleStartupPreview(commandID)
	} else {
		dashboard.SettleStartupPreview(sessionID, commandID)
	}
}

// settleInComposer ends a prompt whose text is where it belongs: its preview
// and its saved receipt leave the composer, and nothing tracks it any more.
func (p *startupPrompts) settleInComposer(sessionID, commandID string, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	clearFromComposer(sessionID, commandID, dashboard, chats)
	p.settle(sessionID, commandID)
}

// refuse takes a prompt that will not be sent and gives it back to its
// composer, now or once it fits there.
func (p *startupPrompts) refuse(sessionID string, waiting *trackedPromptWaiting, reason string, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	offered := waiting.held == nil
	waiting.retire()
	refused := &trackedPromptRefused{
		prompt:         waiting.prompt,
		inheritedDraft: waiting.inheritedDraft,
		order:          waiting.order,
		reason:         reason,
		offered:        offered,
	}
	p.pending[sessionID][waiting.prompt.CommandID] = refused
	p.restoreRefused(sessionID, refused, dashboard, chats)
}

// restoreRefused puts a refused prompt back into its composer, which settles
// it, or notes the version it does not fit in. It reports whether there is
// something new to draw: why it does not fit is said once for each reason.
func (p *startupPrompts) restoreRefused(sessionID string, refused *trackedPromptRefused, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) bool {
	var err error
	if active := composerChat(dashboard, chats, sessionID); active != nil {
		err = active.RestoreStartupPrompt(refused.prompt)
	} else {
		err = dashboard.RestoreStartupPrompt(sessionID, refused.prompt)
	}
	if err == nil {
		p.settleInComposer(sessionID, refused.prompt.CommandID, dashboard, chats)
		dashboard.SetFailureNotice(l10n.F("Queued prompt returned to the draft: %s", refused.reason))
		return true
	}
	refused.composer = sessionComposerVersion(dashboard, chats, sessionID)
	if refused.failure == err.Error() {
		return false
	}
	refused.failure = err.Error()
	dashboard.SetFailureNotice(l10n.F("Could not restore the queued prompt yet; it remains saved: %s", err))
	return true
}

func (p *startupPrompts) orderOf(sessionID, commandID string) uint64 {
	if waiting, ok := p.pending[sessionID][commandID].(*trackedPromptWaiting); ok {
		return waiting.order
	}
	return ^uint64(0)
}

// knownPrompt is a prompt that is still tracked here; ok is false when it is
// unknown or settled.
func (p *startupPrompts) knownPrompt(sessionID, commandID string) (prompt chat.StartupPrompt, ok bool) {
	switch entry := p.pending[sessionID][commandID].(type) {
	case *trackedPromptWaiting:
		return entry.prompt, true
	case *trackedPromptRefused:
		return entry.prompt, true
	case trackedPromptSettled:
	}
	return chat.StartupPrompt{}, false
}

func (p *startupPrompts) settle(sessionID, commandID string) {
	entries := p.pending[sessionID]
	entry, ok := entries[commandID]
	if !ok {
		return
	}
	if waiting, waits := entry.(*trackedPromptWaiting); waits {
		waiting.retire()
	}
	entries[commandID] = trackedPromptSettled{}
}

// retire ends a waiting prompt's settlement and lets go of its held save,
// which is what Rust's replacing the entry with Settled drops.
func (w *trackedPromptWaiting) retire() {
	w.settle()
	if w.held != nil {
		w.held.guard.Release()
	}
}
