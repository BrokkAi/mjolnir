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

// admitStartupPrompt sends prompt with queue until the daemon answers it for
// good or settlement ends, and reports each attempt's answer. A failure that
// is not a definite answer is tried again, so it is logged as a retried
// attempt, and once only while it repeats.
func admitStartupPrompt(
	settlement context.Context,
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	sessionID string,
	prompt chat.StartupPrompt,
	queue func(ctx context.Context) error,
) {
	var lastFailure string
	retryAdmission(settlement, func(ctx context.Context) bool {
		definite, aborted, err := awaitSaveAttempt(ctx, label, saveAckTimeout, &lastFailure,
			func(ctx context.Context) (error, error) {
				err := queue(ctx)
				if err != nil && admissionFailureIsDefinite(err) {
					return err, nil
				}
				return nil, err
			})
		if aborted {
			return false
		}
		result, definitelyUnaccepted, terminal := definite, true, true
		if err != nil {
			result, definitelyUnaccepted, terminal = err, false, false
		}
		report(label, updates, dashboardIoUpdate(dashboardIoUpdateStartupPromptQueued{
			sessionID:            sessionID,
			prompt:               prompt,
			err:                  result,
			definitelyUnaccepted: definitelyUnaccepted,
		}))
		return terminal
	})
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
	// recorded is whether the daemon keeps this refusal, so that queueing the
	// prompt again sends nothing. It would take one it has no record of, such as
	// a prompt that was still held, as new.
	recorded bool
	composer chat.ComposerVersion
	// shown is each reason already given for why it did not fit.
	shown []string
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
	// lastFailure is the failure of the query before, which the next one's
	// job logs its own against (spawnRetriedRead); empty after a success.
	lastFailure string
}

// outcomeCheckLabel names the outcome query in the log.
const outcomeCheckLabel = "checking queued prompt outcomes"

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

// heldPrompt is a prompt held for its move's origin.
type heldPrompt struct {
	sessionID string
	waiting   *trackedPromptWaiting
}

// heldPrompts is every held prompt, in the order they were queued.
func (p *startupPrompts) heldPrompts() []heldPrompt {
	var held []heldPrompt
	for _, sessionID := range p.sortedPending() {
		for _, entry := range p.pending[sessionID] {
			if waiting, ok := entry.(*trackedPromptWaiting); ok && waiting.held != nil {
				held = append(held, heldPrompt{sessionID: sessionID, waiting: waiting})
			}
		}
	}
	slices.SortFunc(held, func(a, b heldPrompt) int { return cmp.Compare(a.waiting.order, b.waiting.order) })
	return held
}

// flushHeld queues the held prompts whose move lets them go and refuses those
// whose move ended without them. It reports whether it refused any, which
// leaves something new to draw.
func (p *startupPrompts) flushHeld(state *core.StateState, updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) bool {
	refused := false
	for _, entry := range p.heldPrompts() {
		waiting := entry.waiting
		switch p.originAdmission(entry.sessionID, waiting.prompt.MoveOperationID) {
		case originAdmissionSend:
			delete(p.pending[entry.sessionID], waiting.prompt.CommandID)
			p.enqueue(
				namedSession{name: sessionNoticeName(state, entry.sessionID), id: entry.sessionID},
				waiting.prompt,
				waiting.inheritedDraft,
				updates,
				tracker,
			)
			// The held admission's guard ends once the queued request owns the
			// quit (Rust drops `_held` at the end of this arm).
			waiting.held.guard.Release()
		case originAdmissionRefuse:
			p.refuse(entry.sessionID, waiting, l10n.T("The move ended before this prompt was admitted; its draft is kept."), false, dashboard, chats)
			refused = true
		case originAdmissionHold:
		}
	}
	return refused
}

// retainUnconfirmed saves every prompt that is not settled with its composer's
// draft as the terminal closes. A startup receipt is queued again when the
// session is next opened, so a refused prompt gets one only when the daemon
// would refuse it again. Saving twice changes nothing more.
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
				if !entry.recorded {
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

// cancelUnadmitted refuses every held prompt as the terminal closes.
func (p *startupPrompts) cancelUnadmitted(dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	for _, entry := range p.heldPrompts() {
		p.refuse(entry.sessionID, entry.waiting, l10n.T("The prompt was not admitted before closing this view."), false, dashboard, chats)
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
		admitStartupPrompt(attempts, label, updates, sessionID, prompt, func(ctx context.Context) error {
			daemonClient, err := ConnectOrStart(ctx)
			if err != nil {
				return err
			}
			defer daemonClient.Close()
			return daemonClient.QueueStartupPrompt(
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
		job := spawnAsyncSave(
			nil,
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

// undecided is a tracked prompt whose outcome is not known yet; nil once it
// is, so that a late answer about the prompt says nothing new.
func (p *startupPrompts) undecided(sessionID, commandID string) *trackedPromptWaiting {
	waiting, _ := p.pending[sessionID][commandID].(*trackedPromptWaiting)
	return waiting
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
		task := spawnRetriedRead(
			outcomeCheckLabel,
			updates,
			saveAckTimeout,
			poll.lastFailure,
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
			slog.String("session_id", querySession),
		)
		poll.task = task.abort
	}
}

// outcomes takes the answer of the session's outcome query, whose job has
// logged its failure against the failure of the query before
// (spawnRetriedRead): it keeps the failure the next query is logged
// against, and schedules that query, backing off after a failure. A session
// runs one query at a time (poll.task), so the failure the next one gets is
// this query's.
func (p *startupPrompts) outcomes(sessionID string, err error) {
	poll := p.polls[sessionID]
	if poll == nil {
		return
	}
	poll.lastFailure = attemptFailure(err)
	if poll.task != nil {
		poll.task()
	}
	poll.task = nil
	if err == nil {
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
		waiting := p.undecided(sessionID, commandID)
		if waiting == nil {
			continue
		}
		prompt := waiting.prompt
		var replyResult error
		// The daemon returns no draft for a prompt it saved apart.
		savedApart := false
		switch outcome := outcome.(type) {
		case wiretypes.StartupPromptOutcomeAccepted:
		case wiretypes.StartupPromptOutcomeRefused:
			if outcome.EncodedDraft != "" {
				// The prompt is still here as it was queued, so the daemon's
				// copy of it is not needed.
				p.refuse(sessionID, waiting, outcome.ReasonIn(l10n.Current()), true, dashboard, chats)
				continue
			}
			replyResult, savedApart = errors.New(outcome.ReasonIn(l10n.Current())), true
		case wiretypes.StartupPromptOutcomeWithdrawn:
			replyResult = l10n.Errorf("The reply was withdrawn")
		}
		if finishNotificationReply(dashboard, chats, sessionID, &prompt, replyResult, savedApart) {
			p.settle(sessionID, commandID)
			continue
		}
		switch outcome := outcome.(type) {
		case wiretypes.StartupPromptOutcomeRefused:
			dashboard.SetFailureNotice(l10n.F("Queued prompt not sent. To recover it, open Workspaces and choose Drafts: %s", outcome.ReasonIn(l10n.Current())))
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

// settleInComposer ends a prompt whose text is where it belongs: its preview
// and its saved receipt leave the composer, and nothing tracks it any more.
func (p *startupPrompts) settleInComposer(sessionID, commandID string, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	if active := composerChat(dashboard, chats, sessionID); active != nil {
		active.SettleStartupPreview(commandID)
	} else {
		dashboard.SettleStartupPreview(sessionID, commandID)
	}
	p.settle(sessionID, commandID)
}

// refuse is the one way a waiting prompt becomes refused, whoever decided it:
// the daemon, a failed admission, the end of its move, or the terminal closing.
// The input goes back to the notification card it was typed in or to its
// composer, now or once it fits there. A recalled prompt is in the composer
// already.
func (p *startupPrompts) refuse(sessionID string, waiting *trackedPromptWaiting, reason string, recorded bool, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	prompt := waiting.prompt
	if finishNotificationReply(dashboard, chats, sessionID, &prompt, errors.New(reason), false) {
		p.settle(sessionID, prompt.CommandID)
		return
	}
	if waiting.recalled {
		p.settleReturned(sessionID, prompt.CommandID, reason, dashboard, chats)
		return
	}
	waiting.retire()
	refused := &trackedPromptRefused{
		prompt:         prompt,
		inheritedDraft: waiting.inheritedDraft,
		order:          waiting.order,
		reason:         reason,
		recorded:       recorded,
	}
	p.pending[sessionID][prompt.CommandID] = refused
	p.restoreRefused(sessionID, refused, dashboard, chats)
}

// settleReturned ends a refused prompt whose text is in its composer. The
// notice names the session, which need not be the one on screen.
func (p *startupPrompts) settleReturned(sessionID, commandID, reason string, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) {
	p.settleInComposer(sessionID, commandID, dashboard, chats)
	dashboard.SetFailureNotice(l10n.F("Queued prompt for session %s returned to the draft: %s", dashboard.SessionNoticeTitle(sessionID), reason))
}

// restoreRefused puts a refused prompt back into its composer, which settles
// it, or notes the version it does not fit in. It reports whether there is
// something new to draw: each reason why it does not fit is said once.
func (p *startupPrompts) restoreRefused(sessionID string, refused *trackedPromptRefused, dashboard *tui.DashboardState, chats map[string]*chat.ActiveChat) bool {
	var err error
	if active := composerChat(dashboard, chats, sessionID); active != nil {
		err = active.RestoreStartupPrompt(refused.prompt)
	} else {
		err = dashboard.RestoreStartupPrompt(sessionID, refused.prompt)
	}
	if err == nil {
		p.settleReturned(sessionID, refused.prompt.CommandID, refused.reason, dashboard, chats)
		return true
	}
	refused.composer = sessionComposerVersion(dashboard, chats, sessionID)
	failure := err.Error()
	if slices.Contains(refused.shown, failure) {
		return false
	}
	refused.shown = append(refused.shown, failure)
	dashboard.SetFailureNotice(l10n.F("Could not restore the queued prompt for session %s yet; it remains saved: %s", dashboard.SessionNoticeTitle(sessionID), failure))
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
