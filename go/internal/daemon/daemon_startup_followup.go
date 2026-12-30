// Port of mj-daemon/src/daemon/startup_followup.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// startupRejected is a definite answer that a startup step will not be
// taken. Value is the English text the store and the logs keep; words is the
// same reason for a notice each reader's language words.
type startupRejected struct {
	Value string
	words l10n.Message
}

// startupRejection is a rejection whose English text is its words.
func startupRejection(words l10n.Message) *startupRejected {
	return &startupRejected{Value: words.English(), words: words}
}

// within puts the setting that context names in front of the reason.
func (s *startupRejected) within(context l10n.Message) *startupRejected {
	return &startupRejected{Value: context.English() + ": " + s.Value, words: l10n.Msg("%s: %s", context, s.words)}
}

// Rust: `Display::fmt`.
func (s *startupRejected) Error() string {
	return s.Value
}

func (r *RuntimeState) hasPendingStartupWork(ctx context.Context, sessionID string) (bool, error) {
	active := func() bool {
		queues := r.startupPrompts.Lock()
		defer r.startupPrompts.Unlock()
		queue, ok := queues.running[sessionID]
		return ok && queue.cancelCtx.Err() == nil
	}()
	if active {
		return true, nil
	}
	delivery, err := blocking(ctx, func() (*store.StartupDelivery, error) { return store.NextStartupDelivery(sessionID) })
	if err != nil {
		return false, err
	}
	return delivery != nil, nil
}

func (r *RuntimeState) queueAPIFollowup(ctx context.Context, sessionID string, groupID string, followup store.StartFollowup) error {
	entries := store.APIFollowupSteps(groupID, followup)
	steps := make([]struct {
		V0 string
		V1 store.StartupStep
	}, 0, len(entries))
	for _, entry := range entries {
		steps = append(steps, struct {
			V0 string
			V1 store.StartupStep
		}{entry.CommandID, entry.Step})
	}
	// Daemon exit stops and joins every drain. Waiting for readiness is
	// resumable and holds no admission.
	return r.queueStartupStepsWithIDs(ctx, sessionID, steps, &groupID)
}

func (r *RuntimeState) cancelAPIFollowup(ctx context.Context, sessionID string) error {
	r.startupEnqueue.Lock()
	defer r.startupEnqueue.Unlock()
	task := func() *core.JoinHandle[*store.StartupAnswer] {
		queues := r.startupPrompts.Lock()
		defer r.startupPrompts.Unlock()
		queue, ok := queues.running[sessionID]
		if !ok {
			return nil
		}
		queue.cancel()
		task := queue.task
		queue.task = nil
		queues.running[sessionID] = queue
		return task
	}()
	// The worker's answer the drain could not save yet is saved by the
	// cancellation, whose dismissal records the turn it names.
	var held *store.StartupAnswer
	if task != nil {
		joinCtx, stopJoin := context.WithTimeout(ctx, time.Second)
		answer, err := task.Join(joinCtx)
		stopJoin()
		switch {
		case err == nil:
			held = answer
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			// The queue's context is already cancelled, so the drain ends at
			// its next wait; wait for it, as Rust's abort does, so the text it
			// holds reaches the database before the groups are cancelled.
			answer, aborted := task.Join(ctx)
			if aborted != nil {
				return fmt.Errorf("startup cancellation task failed: %w", aborted)
			}
			held = answer
		default:
			return fmt.Errorf("startup cancellation task failed: %w", err)
		}
	}
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.CancelStartupGroups(sessionID, held)
	}); err != nil {
		return err
	}
	queues := r.startupPrompts.Lock()
	delete(queues.running, sessionID)
	r.startupPrompts.Unlock()
	delivery, err := blocking(ctx, func() (*store.StartupDelivery, error) { return store.NextStartupDelivery(sessionID) })
	if err != nil {
		return err
	}
	if delivery != nil {
		r.startPersistedStartupDelivery(delivery.SessionID)
	}
	return nil
}

// One peer message held until startup can take it. The command id is the
// turn id a later delivery uses, so a retry of the same request is the same
// step. `created_at_ms` is the first request's clock; a retry must not
// rewrite it.
type queuedSessionMessage struct {
	RequestID     string
	SenderID      string
	SenderTitle   string
	Text          string
	CreatedAtMs   uint64
	WaitedOnGroup *string
}

func sessionMessageStartupStep(message *queuedSessionMessage) (string, store.StartupStep) {
	return core.GeneratedPromptSessionMessageTurn.CommandID(message.RequestID),
		store.StartupStepSessionMessage{
			SenderID:      message.SenderID,
			SenderTitle:   message.SenderTitle,
			Text:          message.Text,
			CreatedAtMs:   message.CreatedAtMs,
			WaitedOnGroup: message.WaitedOnGroup,
		}
}

// Accept one peer message into the session's startup queue. The row stays
// ungrouped so it cannot become the status `mj wait` reads.
func (r *RuntimeState) queueStartupSessionMessage(ctx context.Context, sessionID string, message queuedSessionMessage) error {
	commandID, step := sessionMessageStartupStep(&message)
	return r.queueStartupStepsWithIDs(ctx, sessionID, []struct {
		V0 string
		V1 store.StartupStep
	}{{commandID, step}}, nil)
}

// configureStartup applies one startup configuration step. delivering says an
// earlier round already handed commandID to the worker, whose reply may have
// been lost after it applied the setting.
//
// Its wait for the session to become ready asks for a store outage first: a
// setting judged on the snapshot from before the outage could be refused for
// something the worker can do by now. This wait holds the delivery gate, so it
// ends with the outage, which the startup queue tries again without using up
// the step's attempts. waitForReadySession does not hold the gate between its
// polls and waits for the outage to end.
func configureStartup(ctx context.Context, handle *client.SessionHandle, commandID string, key string, value string, optional bool, delivering bool) (uint64, bool, error) {
	viewHandle := handle.Clone()
	deadline := time.Now().Add(core.NativeSessionStartupTimeout)
	var operational *core.RelayOperationalState
	for {
		view := viewHandle.View()
		if err := sessionruntime.StoreOutage(view.Error); err != nil {
			return 0, false, err
		}
		if view.Connected && view.Snapshot != nil && view.Snapshot.Operational.Get().NativeSessionIsReady() {
			operational = view.Snapshot.Operational.Get()
			break
		}
		waitCtx, stopWait := context.WithDeadline(ctx, deadline)
		_, err := viewHandle.Changed(waitCtx)
		elapsed := waitCtx.Err() != nil && ctx.Err() == nil
		stopWait()
		if err != nil {
			if elapsed {
				return 0, false, fmt.Errorf("session did not become ready for startup configuration: %w", errors.New("deadline has elapsed"))
			}
			return 0, false, err
		}
	}
	if delivering {
		// The worker's result for this command id decides an earlier round:
		// resubmitting after the worker pruned that receipt would apply this
		// value again over a newer selection.
		rejection, done, err := recordedConfigurationResult(ctx, handle, commandID)
		switch {
		// A stopping daemon is no answer: Rust drops the future instead.
		case err != nil && optional && ctx.Err() == nil:
			slog.Warn("optional startup configuration could not be reconciled", "key", key, "value", value, "error", err)
			return 0, false, nil
		case err != nil:
			return 0, false, err
		case done:
			if reason, rejected := settleConfigurationResult(handle.SessionID(), rejection, optional, key, value); rejected {
				return 0, false, startupRejection(reason)
			}
			return 0, false, nil
		}
	}
	offered := false
	for _, choice := range core.SessionConfigChoices(operational.ConfigOptions, key) {
		if choice.Value == value {
			offered = true
			break
		}
	}
	// Only a first delivery is refused here; a delivering retry the worker
	// has not settled goes back to the worker, which may have queued it
	// before the offered values changed.
	if !offered && !delivering {
		if optional {
			return 0, false, nil
		}
		return 0, false, startupRejection(l10n.Msg("this agent does not offer %s as a %s", value, key))
	}
	// The step's stable command id makes a retry after a daemon restart a
	// duplicate the worker answers with the original acceptance.
	ordinal, err := handle.Submit(ctx, commandID, core.RelayCommandSetConfig{Key: key, Value: value})
	switch {
	case err == nil:
	case ctx.Err() != nil:
		// A stopping daemon is no answer: the next one delivers the step.
		return 0, false, err
	case optional:
		// An optional setting never holds back the steps behind it.
		switch {
		case errors.Is(err, client.Refused{}):
			slog.Warn("optional startup configuration was rejected", "session_id", handle.SessionID(), "key", key, "value", value, "error", err)
		case errors.Is(err, client.DeliveryUnconfirmed{}):
			slog.Warn("optional startup configuration could not be confirmed", "session_id", handle.SessionID(), "key", key, "value", value, "error", err)
		default:
			slog.Warn("optional startup configuration was not delivered", "session_id", handle.SessionID(), "key", key, "value", value, "error", err)
		}
		return 0, false, nil
	case errors.Is(err, client.DeliveryUnconfirmed{}), store.IsLocalFailure(err):
		// A lost acknowledgement leaves the outcome unknown, and a store this
		// daemon cannot read leaves the command undecided: the step stays
		// delivering and the next round settles it.
		return 0, false, err
	default:
		// Any other submit failure is definite: the worker refused the
		// command or never received it.
		return 0, false, &startupRejected{Value: errorChainText(err), words: errorChainWords(err)}
	}
	ordinal, rejection, err := handle.AwaitConfigurationResult(ctx, commandID, ordinal)
	switch {
	case err == nil && rejection == nil:
		return ordinal, true, nil
	case err == nil:
		if reason, rejected := settleConfigurationResult(handle.SessionID(), rejection, optional, key, value); rejected {
			return 0, false, startupRejection(reason)
		}
		return 0, false, nil
	case optional && ctx.Err() == nil:
		slog.Warn("optional startup configuration could not be confirmed", "key", key, "value", value, "error", err)
		return 0, false, nil
	default:
		// Accepted, but its result could not be learned (none arrived in
		// time, or the connection dropped): the worker may still apply it, so
		// the next round settles it from the worker's result.
		var view *client.SessionViewFailed
		if errors.As(err, &view) {
			if outage := sessionruntime.StoreOutage(&view.Cause); outage != nil {
				err = outage
			}
		}
		return 0, false, err
	}
}

// settleConfigurationResult is what the worker's result for a startup setting
// decides. Applied (rejection nil), or an optional setting the worker
// rejected, settles the step; a required setting it rejected fails the
// startup with the worker's reason.
func settleConfigurationResult(sessionID string, rejection *l10n.Message, optional bool, key, value string) (reason l10n.Message, rejected bool) {
	switch {
	case rejection == nil:
		return l10n.Message{}, false
	case optional:
		slog.Warn("optional startup configuration was rejected",
			"session_id", sessionID, "key", key, "value", value, "error", *rejection)
		return l10n.Message{}, false
	default:
		return *rejection, true
	}
}

// recordedConfigurationResult is the worker's projected result for commandID,
// synchronizing once when none has been projected yet.
func recordedConfigurationResult(ctx context.Context, handle *client.SessionHandle, commandID string) (*l10n.Message, bool, error) {
	if rejection, done, err := handle.ConfigResult(ctx, commandID); err != nil || done {
		return rejection, done, err
	}
	if err := handle.SyncNow(ctx); err != nil {
		return nil, false, err
	}
	return handle.ConfigResult(ctx, commandID)
}
