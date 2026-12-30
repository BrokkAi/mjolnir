// Port of mj-session-runtime/src/session_manager/client_backend.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

var (
	_ client.SessionHandleBackend      = (*ClientSessionHandle)(nil)
	_ client.TranscriptHistoryBackend  = (*ClientSessionHandle)(nil)
	_ client.GithubTokenBackend        = (*ClientSessionHandle)(nil)
	_ client.SubagentClaimBackend      = (*ClientSessionHandle)(nil)
	_ client.SessionControlBackend     = (*ClientSessionControl)(nil)
	_ client.ParentMessageRouteBackend = (*ClientSessionControl)(nil)
	_ client.SessionSnapshotBackend    = (*ClientSessionControl)(nil)
	_ client.FindSessionBackend        = (*ClientSessionControl)(nil)
)

// ClientSessionHandle adapts a ManagedSessionHandle to
// client.SessionHandleBackend (and its optional extensions).
type ClientSessionHandle struct {
	Handle *ManagedSessionHandle
}

func (h *ClientSessionHandle) ToolCallDetail(ctx context.Context, stableID string) (core.ToolCallDetailResult, error) {
	sessionID := h.Handle.SessionID
	detail, err := relayBlocking(ctx, "tool detail lookup task failed", func() (core.ToolCallDetailResult, error) {
		return LoadToolCallDetailWithCheckpointFallback(sessionID, stableID)
	})
	// Rust's `.await.context(..)?` names only a failed task, which
	// relayBlocking has already done; the lookup's own error passes through.
	if err != nil {
		return nil, err
	}
	return detail, nil
}

func (h *ClientSessionHandle) TranscriptHistory(ctx context.Context, before *core.TranscriptCursor) (core.TranscriptHistoryPage, error) {
	sessionID := h.Handle.SessionID
	page, err := relayBlocking(ctx, "earlier conversation history task failed", func() (*core.TranscriptHistoryPage, error) {
		page, err := store.LoadTranscriptHistory(sessionID, before, 128)
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, errors.New("session history is unavailable")
		}
		if name := h.Handle.nameHistoryMessages; name != nil {
			if err := name(page.Items); err != nil {
				return nil, err
			}
		}
		return page, nil
	})
	if err != nil {
		return core.TranscriptHistoryPage{}, err
	}
	return *page, nil
}

func (h *ClientSessionHandle) SearchPrompts(ctx context.Context, bundleID string, scope core.HistoryScope, query string, after *core.HistoryCursor, limit int) (core.PromptHistoryPage, error) {
	sessionID := h.Handle.SessionID
	page, err := relayBlocking(ctx, "history search task", func() (core.PromptHistoryPage, error) {
		return store.SearchPromptPage(ctx, sessionID, bundleID, scope, query, after, limit)
	})
	if err != nil {
		return core.PromptHistoryPage{}, err
	}
	return page, nil
}

func (h *ClientSessionHandle) SessionPrompts(ctx context.Context) ([]core.PromptHistoryEntry, error) {
	sessionID := h.Handle.SessionID
	prompts, err := relayBlocking(ctx, "session history task", func() ([]core.PromptHistoryEntry, error) {
		return store.SessionPrompts(ctx, sessionID)
	})
	if err != nil {
		return nil, err
	}
	return prompts, nil
}

// ConfigResult is the outcome of a configuration command: done is false while
// it is pending; otherwise rejection is the reason it was refused, nil when it
// succeeded.
func (h *ClientSessionHandle) ConfigResult(ctx context.Context, commandID string) (rejection *l10n.Message, done bool, err error) {
	sessionID := h.Handle.SessionID
	type outcome struct {
		rejection *l10n.Message
		done      bool
	}
	result, err := relayBlocking(ctx, "read configuration completion task", func() (outcome, error) {
		rejection, done, err := store.LoadConfigResult(sessionID, commandID)
		return outcome{rejection, done}, err
	})
	if err != nil {
		return nil, false, err
	}
	return result.rejection, result.done, nil
}

func (h *ClientSessionHandle) CloneBox() client.SessionHandleBackend {
	return &ClientSessionHandle{Handle: h.Handle.Clone()}
}

func (h *ClientSessionHandle) SessionID() string {
	return h.Handle.SessionID
}

func (h *ClientSessionHandle) View() client.ManagedSessionView {
	return h.Handle.CurrentView()
}

func (h *ClientSessionHandle) IsStopped() bool {
	return h.Handle.IsStopped()
}

func (h *ClientSessionHandle) HasChanged() (bool, error) {
	return h.Handle.HasChanged()
}

func (h *ClientSessionHandle) Changed(ctx context.Context) (client.ManagedSessionView, error) {
	return h.Handle.Changed(ctx)
}

func (h *ClientSessionHandle) EnqueueSubmit(ctx context.Context, commandID string, command core.RelayCommand) (client.PendingRelaySubmit, error) {
	pending, err := h.Handle.EnqueueSubmit(ctx, commandID, command)
	if err != nil {
		return client.PendingRelaySubmit{}, err
	}
	return client.NewPendingRelaySubmit(pending.Wait), nil
}

func (h *ClientSessionHandle) EnqueueSync(ctx context.Context) (client.PendingRelaySync, error) {
	pending, err := h.Handle.EnqueueSync(ctx)
	if err != nil {
		return client.PendingRelaySync{}, err
	}
	return client.NewPendingRelaySync(pending.Wait), nil
}

func (h *ClientSessionHandle) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	return h.Handle.RespondElicitation(ctx, elicitationID, response)
}

func (h *ClientSessionHandle) StopBackgroundTask(ctx context.Context, backgroundTaskID string, ifIdle *core.StopBackgroundTaskIfIdle) error {
	return h.Handle.StopBackgroundTaskIfIdle(ctx, backgroundTaskID, ifIdle)
}

func (h *ClientSessionHandle) SyncGithubToken(ctx context.Context, token *string, writeRoot func(ctx context.Context, admission *core.ForegroundAdmission) error) error {
	return h.Handle.SyncGithubToken(ctx, token, writeRoot)
}

func (h *ClientSessionHandle) ClaimSubagentRequests(ctx context.Context, requestIDs []string) (client.SubagentRequestClaim, error) {
	return h.Handle.ClaimSubagentRequests(ctx, requestIDs)
}

// Reviewer drives the session's reviewer. The role is not routed: this
// handle's actor owns one reviewer connection.
func (h *ClientSessionHandle) Reviewer(ctx context.Context, role *string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	return h.Handle.Reviewer(ctx, action)
}

// ClientSessionControl adapts a SessionManagerControl to
// client.SessionControlBackend.
type ClientSessionControl struct {
	Control SessionManagerControl
}

func (c *ClientSessionControl) ParentMessageRoute(ctx context.Context, sessionID string) (client.ParentMessageRoute, error) {
	reply, response := async.NewOneshot[client.ParentMessageRoute]()
	if err := c.Control.Launches.Send(StartingEventRoute{SessionID: sessionID, Reply: reply}); err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	route, err := response.Recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	return route, nil
}

func (c *ClientSessionControl) Snapshot(ctx context.Context, sessionID string) (core.MaterializedSession, error) {
	handle, err := c.Control.FindSession(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if handle != nil {
		if err := handle.SyncNow(ctx); err != nil {
			return core.MaterializedSession{}, err
		}
		snapshot := handle.CurrentView().Snapshot
		if snapshot == nil {
			return core.MaterializedSession{}, errors.New("session has no transcript yet")
		}
		return snapshot.Materialized, nil
	}
	loaded, err := relayBlocking(ctx, "load reviewer transcript", func() (*core.MaterializedSession, error) {
		return store.LoadMaterializedSession(sessionID)
	})
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if loaded == nil {
		return core.MaterializedSession{}, errors.New("session transcript is unavailable")
	}
	return *loaded, nil
}

func (c *ClientSessionControl) Session(ctx context.Context, sessionID string) (client.SessionHandle, error) {
	handle, err := c.Control.Session(ctx, sessionID)
	if err != nil {
		return client.SessionHandle{}, err
	}
	return handle.Client(), nil
}

func (c *ClientSessionControl) FindSession(ctx context.Context, sessionID string) (*client.SessionHandle, error) {
	handle, err := c.Control.FindSession(ctx, sessionID)
	if err != nil || handle == nil {
		return nil, err
	}
	narrowed := handle.Client()
	return &narrowed, nil
}

// RegisterStartingBlocking is called off the runtime before committing a
// newly addressable child.
func (c SessionManagerControl) RegisterStartingBlocking(sessionID string) (*StartingSessionRegistration, error) {
	reply, response := async.NewOneshot[async.Result[*StartingSessionRegistration]]()
	if err := c.Launches.Send(StartingEventRegister{SessionID: sessionID, Launches: c.Launches, Reply: reply}); err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	registered, err := response.Recv(context.Background())
	if err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	return registered.Value, registered.Err
}

// RestoreStarting restores ownership of an already committed child create
// before serving messages or resuming its launch after daemon replacement.
func (c SessionManagerControl) RestoreStarting(ctx context.Context, sessionID string) error {
	reply, response := async.NewOneshot[error]()
	if err := c.Launches.Send(StartingEventRestore{SessionID: sessionID, Reply: reply}); err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	restored, err := response.Recv(ctx)
	if err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	return restored
}

// Client narrows this controller-owned manager to session lookup for a
// control surface.
func (c SessionManagerControl) Client() client.SessionControl {
	return client.NewSessionControl(&ClientSessionControl{Control: c})
}

func (c SessionManagerControl) Session(ctx context.Context, sessionID string) (*ManagedSessionHandle, error) {
	handle, err := c.FindSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if handle == nil {
		return nil, fmt.Errorf("session %s is not managed", sessionID)
	}
	return handle, nil
}

// FindSession is the session's handle, or nil while it has no actor.
func (c SessionManagerControl) FindSession(ctx context.Context, sessionID string) (*ManagedSessionHandle, error) {
	reply, response := async.NewOneshot[*ManagedSessionHandle]()
	if err := c.Commands.Send(ctx, ManagerCommandSession{SessionID: sessionID, Reply: reply}); err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	// Awaiting a oneshot consumes its receiver in Rust, so giving up closes the
	// reply for the manager, which then sees its caller gone.
	defer response.Drop()
	handle, err := response.Recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	return c.withHistoryNames(handle), nil
}

func (c SessionManagerControl) withHistoryNames(handle *ManagedSessionHandle) *ManagedSessionHandle {
	if handle == nil || c.NameHistoryMessages == nil {
		return handle
	}
	local := *handle
	local.nameHistoryMessages = c.NameHistoryMessages
	return &local
}

// WaitForSessionReady waits until the session manager has a live actor
// matching the session's current target, without polling or a guessed
// timeout.
func (c SessionManagerControl) WaitForSessionReady(ctx context.Context, sessionID string) (*ManagedSessionHandle, error) {
	reply, response := async.NewOneshot[async.Result[*ManagedSessionHandle]]()
	if err := c.Commands.Send(ctx, ManagerCommandWaitForSession{SessionID: sessionID, Reply: reply}); err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	ready, err := response.Recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	return c.withHistoryNames(ready.Value), ready.Err
}

func (c SessionManagerControl) WaitForSession(ctx context.Context, sessionID string, timeout time.Duration) (*ManagedSessionHandle, error) {
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		handle, err := c.Session(bounded, sessionID)
		if err == nil {
			return handle, nil
		}
		slog.Debug("waiting for session actor", "error", err, "session_id", sessionID)
		select {
		case <-time.After(25 * time.Millisecond):
		case <-bounded.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("session %s did not become available within %d seconds", sessionID, int64(timeout/time.Second))
		}
	}
}
