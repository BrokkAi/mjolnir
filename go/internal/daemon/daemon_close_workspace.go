package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// pmapSessions runs operation on every id at once and answers the failures
// in the order the operations ended. `dispatched` runs once all of them are
// started, and `whileWaiting` runs beside them until the last one ends (its
// context ends then; Rust's future never completes).
func pmapSessions(ctx context.Context, ids []string, operation func(context.Context, string) error, dispatched func(), whileWaiting func(ctx context.Context) struct{}) []string {
	failures := make(chan *string, len(ids))
	for _, id := range ids {
		go func() {
			// A task that panics is a failure of its session, never a lost one.
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("session task panicked", "session_id", id, "panic", p.Error(), "stack", p.Stack)
					failure := fmt.Sprintf("session task failed: task panicked: %v", p.Value)
					failures <- &failure
				}
			}()
			if err := operation(ctx, id); err != nil {
				failure := fmt.Sprintf("session %s: %s", id, errorChainText(err))
				failures <- &failure
				return
			}
			failures <- nil
		}()
	}
	dispatched()
	waitCtx, stopWaiting := context.WithCancel(ctx)
	var waiting sync.WaitGroup
	waiting.Add(1)
	go func() {
		defer waiting.Done()
		whileWaiting(waitCtx)
	}()
	var collected []string
	for range ids {
		if failure := <-failures; failure != nil {
			collected = append(collected, *failure)
		}
	}
	stopWaiting()
	waiting.Wait()
	return collected
}

func (r *RuntimeState) workspaceResumeGate(workspaceID string) *async.RwLock[struct{}] {
	gates := r.workspaceResumeAdmission.Lock()
	defer r.workspaceResumeAdmission.Unlock()
	gate, ok := (*gates)[workspaceID]
	if !ok {
		gate = async.NewRwLock(struct{}{})
		(*gates)[workspaceID] = gate
	}
	return gate
}

func (r *RuntimeState) CloseWorkspace(ctx context.Context, workspaceID string) error {
	work, err := core.UpgradeActivity("workspace close")
	if err != nil {
		return err
	}
	return r.CloseWorkspaceWithAdmission(ctx, workspaceID, work)
}

func (r *RuntimeState) CloseWorkspaceWithAdmission(ctx context.Context, workspaceID string, work *core.UpgradeWork) error {
	defer work.Release()
	gate := r.workspaceResumeGate(workspaceID)
	if _, ok := gate.TryLock(); !ok {
		return core.RefusalPreconditionf("Another operation on this workspace is in progress. Wait for it to finish, then delete the workspace.")
	}
	defer gate.Unlock()
	_, err := blocking(ctx, func() (struct{}, error) { return struct{}{}, store.CloseWorkspace(workspaceID) })
	if err != nil {
		var missing *store.WorkspaceNotFoundError
		if errors.As(err, &missing) {
			return core.RefusalPreconditionf("This workspace no longer exists. Close this dialog or refresh the workspace list.")
		}
		var open *store.WorkspaceOpenSessionsError
		if !errors.As(err, &open) {
			return err
		}
		names := make([]string, 0, len(open.SessionIDs))
		loaded, loadErr := blocking(ctx, controller.ControllerLoad)
		for _, id := range open.SessionIDs {
			name := core.ShortID(id)
			if loadErr == nil {
				if session, ok := loaded.State.Sessions.Get(id); ok && strings.TrimSpace(session.Title) != "" {
					name = session.Title
				}
			}
			names = append(names, name)
		}
		return core.RefusalPreconditionf("This workspace still has open sessions:\n%s\nSuspend or close them first, then delete the workspace.", strings.Join(names, "\n"))
	}
	return refreshRuntimeWorkspaces(ctx, r)
}
