// The one owner of whether an approval may still be answered: a tool or plan
// approval and a Stop of its turn are ordered here, for every harness.

package worker

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	acp "github.com/BrokkAi/acp-go"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// approvalTurn is the turn an approval request belongs to. The connection's
// reader gives each request the bridge's current turn before its handler
// starts, and the request keeps it, however late the handler runs. A turn is open until a Stop wins and is never opened again: once it is over
// and `session/cancel` is written, the bridge gets a new turn. So a late
// request from a stopped turn cannot be shown or approved in the next one.
//
// The bridge owner's lock guards every field but bridge and closed.
type approvalTurn struct {
	bridge  *PendingBridge
	stopped bool
	// execution is the Codex execution the Stop reached, which can outlast
	// the prompt that started it. nil when none was running.
	execution *string
	// over: the stopped turn has ended. The bridge keeps it until closed.
	over bool
	// writing counts the replies that beat the Stop and are not yet on the
	// wire. written is closed when it returns to zero.
	writing int
	written chan struct{}
	// closed ends once `session/cancel` is written, or the bridge is gone.
	// ACP wants the cancel before the `cancelled` answers.
	closed context.Context
	close  context.CancelFunc
}

func newApprovalTurn(bridge *PendingBridge) *approvalTurn {
	closed, closeTurn := context.WithCancel(context.Background())
	return &approvalTurn{bridge: bridge, closed: closed, close: closeTurn}
}

// approvalTurn is the turn a request that arrives now belongs to.
func (p PendingElicitations) approvalTurn() *approvalTurn {
	p.bridge.owner.mu.Lock()
	defer p.bridge.owner.mu.Unlock()
	return p.bridge.turn
}

// commit decides that one reply is sent; false means the Stop won. The
// caller writes the reply with no lock held, because a write waits for the
// harness to read, and then calls finishWrite. A Stop waits for that.
func (t *approvalTurn) commit(ctx context.Context) bool {
	t.bridge.owner.mu.Lock()
	defer t.bridge.owner.mu.Unlock()
	if t.stopped || ctx.Err() != nil {
		return false
	}
	t.beginWrite()
	return true
}

// beginWrite counts a reply being written. The caller holds the owner's lock.
func (t *approvalTurn) beginWrite() {
	if t.writing == 0 {
		t.written = make(chan struct{})
	}
	t.writing++
}

func (t *approvalTurn) finishWrite() {
	t.bridge.owner.mu.Lock()
	defer t.bridge.owner.mu.Unlock()
	t.writing--
	if t.writing == 0 {
		close(t.written)
	}
}

// awaitCancel reports whether the turn was stopped, once `session/cancel` is
// written.
func (t *approvalTurn) awaitCancel(ctx context.Context) bool {
	t.bridge.owner.mu.Lock()
	stopped := t.stopped
	t.bridge.owner.mu.Unlock()
	if stopped {
		select {
		case <-t.closed.Done():
		case <-ctx.Done():
		}
	}
	return stopped
}

// tryStop stops the bridge's current turn. A reply being written has already
// won, so nothing changes then: the caller waits for written with no lock
// held and makes its whole decision again. form is the permission form whose
// Cancel asked for the Stop, or empty; it is claimed only by a Stop that wins.
func (p PendingElicitations) tryStop(form string, execution *string) (turn *approvalTurn, claimed *PendingElicitation, written <-chan struct{}, err error) {
	state := p.bridge.owner.lockState()
	defer p.bridge.owner.mu.Unlock()
	turn = p.bridge.turn
	index := -1
	if form != "" {
		index = state.acpEntry(p.bridge, form)
		if index < 0 || turn.stopped {
			return nil, nil, nil, core.ElicitationNotPending{ElicitationID: form}
		}
	}
	if turn.writing > 0 {
		return nil, nil, turn.written, nil
	}
	if index >= 0 {
		claimed = state.pending[index]
		state.pending = slices.Delete(state.pending, index, index+1)
	}
	turn.stopped = true
	turn.execution = execution
	return turn, claimed, nil, nil
}

// cancelSent closes the stopped turn's forms and reviews. Questions stay open.
func (t *approvalTurn) cancelSent() {
	state := t.bridge.owner.lockState()
	defer t.bridge.owner.mu.Unlock()
	t.close()
	state.dropPending(func(entry *PendingElicitation) bool { return entry.turn == t })
	t.replaceIfDone()
}

// end says a stopped turn is over. It does nothing for an open turn, nor for
// a Codex execution, whose end the harness reports (endStopped).
func (t *approvalTurn) end() {
	t.bridge.owner.mu.Lock()
	defer t.bridge.owner.mu.Unlock()
	t.over = t.over || t.stopped && t.execution == nil
	t.replaceIfDone()
}

// replaceIfDone gives later requests a new turn once a stopped turn is over
// and its cancel is written: a request before that could still get the
// cancel. The caller holds the owner's lock.
func (t *approvalTurn) replaceIfDone() {
	if t.over && t.closed.Err() != nil && t.bridge.turn == t && !t.bridge.closed {
		t.bridge.turn = newApprovalTurn(t.bridge)
	}
}

// endStopped ends the current turn if it was stopped and is over. A Codex
// execution is over when live no longer runs it, even after its prompt
// answered; any other turn of a prompt is over when the prompt answers.
func (p PendingElicitations) endStopped(live *core.GoalRecoveryContext, promptAnswered bool) {
	p.bridge.owner.mu.Lock()
	defer p.bridge.owner.mu.Unlock()
	turn := p.bridge.turn
	over := promptAnswered
	if over && turn.execution == nil {
		// It was stopped before its execution had started.
		turn.execution = live.PromptExecution
	}
	if turn.execution != nil {
		over = !relayOptionalStringEqual(live.State.RunningTurn(), turn.execution)
	}
	if over && turn.stopped {
		turn.over = true
		turn.replaceIfDone()
	}
}

// approval answers one tool or plan approval request in the turn the reader
// gave it. ask must commit to that turn before it sends anything but
// cancelled.
func (d *bridgeDriver) approval(ctx context.Context, params []byte, cancelled any, ask func(turn *approvalTurn) (any, error)) (any, error) {
	var bound any
	if len(params) > 0 {
		bound, _ = d.approvals.LoadAndDelete(&params[0])
	}
	turn, ok := bound.(*approvalTurn)
	if !ok {
		slog.Error("an approval request reached its handler without a turn; answered cancelled", "harness", d.spec.Harness)
		return cancelled, nil
	}
	if turn.awaitCancel(ctx) {
		return cancelled, nil
	}
	answer, err := ask(turn)
	turn.awaitCancel(ctx)
	if errors.Is(err, errRequestCancelled) {
		return cancelled, nil
	}
	return answer, err
}

// errRequestCancelled answers a request whose form was never shown, or closed
// unanswered.
var errRequestCancelled = &acp.RPCError{Code: rpcCodeRequestCancelled, Message: "Request cancelled"}

// askPerson shows a form and waits for its answer, nil when it closed
// without one. The caller calls done once it has written its reply. A form
// that a Stop or the end of the bridge beat is not shown: room for the event
// comes first, so registering and showing the form are one step to a Stop.
func (d *bridgeDriver) askPerson(ctx context.Context, turn *approvalTurn, form core.ElicitationRequest, agent string, identity AwayRequest) (response PendingAnswer, done func(), err error) {
	room, err := d.events.Reserve(d.taskCtx)
	if err != nil {
		return nil, nil, relayEventChannelError()
	}
	answer := d.pending.register(turn, form, agent, identity, func() { room.Send(core.RuntimeEventElicitationRequested{Request: form}) })
	if answer == nil {
		room.Release()
		return nil, nil, errRequestCancelled
	}
	return awaitElicitationResponse(ctx, d.pending, form.ID, answer, ctx.Done()), answer.Close, nil
}

// bindApproval gives an approval request the current turn. It runs on the
// connection's reader. acp-go hands the observer and the handler the same
// bytes and names no request ID, so their address identifies the request.
func (d *bridgeDriver) bindApproval(params []byte) {
	if len(params) > 0 {
		d.approvals.Store(&params[0], d.pending.approvalTurn())
	}
}
