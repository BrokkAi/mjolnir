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
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type startupRejected struct {
	Value string
}

// Rust: `Display::fmt`.
func (s *startupRejected) Error() string {
	return s.Value
}

func (r *RuntimeState) hasPendingStartupWork(ctx context.Context, sessionID string) (bool, error) {
	active := func() bool {
		queues := r.startupPrompts.Lock()
		defer r.startupPrompts.Unlock()
		queue, ok := (*queues)[sessionID]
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
	// The daemon's startup owner cancels and joins every drain during
	// handoff. Waiting for readiness is resumable and holds no admission.
	return r.queueStartupStepsWithIDs(ctx, sessionID, steps, &groupID, context.Background())
}

func (r *RuntimeState) cancelAPIFollowup(ctx context.Context, sessionID string) error {
	r.startupEnqueue.Lock()
	defer r.startupEnqueue.Unlock()
	task := func() *core.JoinHandle[struct{}] {
		queues := r.startupPrompts.Lock()
		defer r.startupPrompts.Unlock()
		queue, ok := (*queues)[sessionID]
		if !ok {
			return nil
		}
		queue.cancel()
		task := queue.task
		queue.task = nil
		(*queues)[sessionID] = queue
		return task
	}()
	if task != nil {
		joinCtx, stopJoin := context.WithTimeout(ctx, time.Second)
		_, err := task.Join(joinCtx)
		stopJoin()
		switch {
		case err == nil:
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			// The queue's context is already cancelled, so the drain ends at
			// its next wait; wait for it, as Rust's abort does, so the text it
			// holds reaches the database before the groups are cancelled.
			if _, aborted := task.Join(ctx); aborted != nil {
				return fmt.Errorf("startup cancellation task failed: %w", aborted)
			}
		default:
			return fmt.Errorf("startup cancellation task failed: %w", err)
		}
	}
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.CancelStartupGroups(sessionID)
	}); err != nil {
		return err
	}
	queues := r.startupPrompts.Lock()
	delete(*queues, sessionID)
	r.startupPrompts.Unlock()
	delivery, err := blocking(ctx, func() (*store.StartupDelivery, error) { return store.NextStartupDelivery(sessionID) })
	if err != nil {
		return err
	}
	if delivery != nil {
		r.startPersistedStartupDelivery(*delivery, context.Background())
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
	}{{commandID, step}}, nil, context.Background())
}

func configureStartup(ctx context.Context, handle *client.SessionHandle, commandID string, key string, value string, optional bool) (uint64, bool, error) {
	viewHandle := handle.Clone()
	deadline := time.Now().Add(core.NativeSessionStartupTimeout)
	for {
		view := viewHandle.View()
		if view.Connected && view.Snapshot != nil && view.Snapshot.Operational.Get().NativeSessionIsReady() {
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
	snapshot := handle.View().Snapshot
	if snapshot == nil {
		return 0, false, errors.New("session configuration is unavailable")
	}
	offered := false
	for _, choice := range core.SessionConfigChoices(snapshot.Operational.Get().ConfigOptions, key) {
		if choice.Value == value {
			offered = true
			break
		}
	}
	if !offered {
		if optional {
			return 0, false, nil
		}
		return 0, false, &startupRejected{Value: fmt.Sprintf("this agent does not offer %s as a %s", value, key)}
	}
	// The step's stable command id makes a retry after a daemon restart a
	// duplicate the worker answers with the original acceptance.
	ordinal, err := handle.SetConfigWithID(ctx, commandID, key, value)
	var unconfirmed client.DeliveryUnconfirmed
	switch {
	case err == nil:
		return ordinal, true, nil
	case optional:
		slog.Warn("optional startup configuration did not settle", "key", key, "value", value, "error", err)
		return 0, false, nil
	case errors.As(err, &unconfirmed):
		// A lost acknowledgement for a required setting is uncertain; retain the step for retry under its original ID.
		return 0, false, err
	default:
		return 0, false, &startupRejected{Value: errorChainText(err)}
	}
}
