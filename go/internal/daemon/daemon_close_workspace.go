// Port of mj-daemon/src/daemon/close_workspace.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type workspaceCloseGuard struct {
	state       *RuntimeState
	workspaceID string
}

// Rust: `Drop::drop`.
func (w *workspaceCloseGuard) Drop() {
	closes := w.state.workspaceCloses.Lock()
	defer w.state.workspaceCloses.Unlock()
	delete(*closes, w.workspaceID)
}

// Only roots are submitted: normal close already stops their active children.
func closeRoots(state *core.StateState, workspaceID string) []string {
	active := map[string]struct{}{}
	for session := range state.Sessions.Values() {
		if session.WorkspaceID == workspaceID && session.State.IsActive() {
			active[session.ID] = struct{}{}
		}
	}
	var roots []string
	for id := range active {
		owner, owned := state.EnvironmentOwnerID(id)
		if _, ownerActive := active[owner]; !owned || owner == id || !ownerActive {
			roots = append(roots, id)
		}
	}
	// A BTreeSet iterates in order.
	slices.Sort(roots)
	return roots
}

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
				if recovered := recover(); recovered != nil {
					failure := fmt.Sprintf("session task failed: task panicked: %v", recovered)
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

func (r *RuntimeState) cancelWorkspaceClose(workspaceID string) error {
	closes := r.workspaceCloses.Lock()
	defer r.workspaceCloses.Unlock()
	cancelled, ok := (*closes)[workspaceID]
	if !ok {
		return errors.New("workspace close is no longer running")
	}
	cancelled.Store(true)
	return nil
}

func (r *RuntimeState) CloseWorkspace(ctx context.Context, workspaceID string) error {
	upgradeWork, err := core.UpgradeActivity("workspace close")
	if err != nil {
		return err
	}
	return r.CloseWorkspaceWithAdmission(ctx, workspaceID, upgradeWork)
}

// CloseWorkspaceWithAdmission takes over upgradeWork and releases it.
func (r *RuntimeState) CloseWorkspaceWithAdmission(ctx context.Context, workspaceID string, upgradeWork *core.UpgradeWork) error {
	// Hold handoff admission only while recording intent and dispatching
	// suspends, not while waiting for them to finish.
	defer upgradeWork.Release()
	cancelled := new(atomic.Bool)
	closes := r.workspaceCloses.Lock()
	if _, closing := (*closes)[workspaceID]; closing {
		r.workspaceCloses.Unlock()
		return errors.New("workspace is already closing")
	}
	(*closes)[workspaceID] = cancelled
	r.workspaceCloses.Unlock()
	guard := &workspaceCloseGuard{state: r, workspaceID: workspaceID}
	defer guard.Drop()
	if r.workspaceHasActiveResume(workspaceID) {
		return errors.New("workspace has a session resume in progress")
	}
	type closing struct {
		roots    []string
		sessions []string
	}
	found, err := blocking(ctx, func() (closing, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return closing{}, err
		}
		var sessions []string
		for session := range loaded.State.Sessions.Values() {
			if session.WorkspaceID == workspaceID && session.State.IsActive() {
				sessions = append(sessions, session.ID)
			}
		}
		return closing{roots: closeRoots(&loaded.State, workspaceID), sessions: sessions}, nil
	})
	if err != nil {
		return err
	}
	// Uploads are restartable and must not hold the enclosing admission.
	upgradeWork.Release()
	cache := make(map[string]error)
	prepared := make(map[string]suspendPreparation, len(found.roots))
	prepErrors := make(map[string]error)
	prepControl := NewLifecycleControl()
	prepControl.Cancelled = cancelled
	for _, id := range found.roots {
		value, prepErr := prepareWindowsSuspendTree(ctx, id, &prepControl, cache)
		if isUpgradeHandoffRefusal(prepErr) || errors.Is(prepErr, context.Canceled) {
			return prepErr
		}
		if prepErr != nil {
			prepErrors[id] = prepErr
		} else {
			prepared[id] = value
		}
	}
	upgradeWork, err = core.UpgradeActivity("workspace close")
	if err != nil {
		return err
	}
	defer upgradeWork.Release()
	failures := pmapSessions(ctx, found.roots,
		func(ctx context.Context, sessionID string) error {
			if err := prepErrors[sessionID]; err != nil {
				return err
			}
			ctx = context.WithValue(ctx, suspendPreparationKey{}, prepared[sessionID])
			if cancelled.Load() {
				return errors.New("workspace close cancelled")
			}
			return r.suspendWorkspaceMember(ctx, sessionID)
		},
		upgradeWork.Release,
		func(waitCtx context.Context) struct{} {
			poll := time.NewTicker(100 * time.Millisecond)
			defer poll.Stop()
			for {
				if cancelled.Load() {
					for _, sessionID := range found.sessions {
						if err := r.CancelLifecycleWithIntent(waitCtx, sessionID); err != nil {
							slog.Debug("workspace close cancellation cannot interrupt this session", "session_id", sessionID, "error", errorChainText(err))
						}
					}
				}
				select {
				case <-poll.C:
				case <-waitCtx.Done():
					return struct{}{}
				}
			}
		})
	// Once the person cancels, a session that stopped before its commit
	// did what was asked, and one past it finished. Either way the answer
	// is the cancellation; each session's record says how its own close
	// ended.
	if cancelled.Load() {
		if len(failures) > 0 {
			slog.Info("workspace close was cancelled; these sessions did not stop", "workspace_id", workspaceID, "sessions", strings.Join(failures, "; "))
		}
		return errors.New("Workspace deletion cancelled; workspace and drafts retained. Completed suspensions were not undone.")
	}
	if len(failures) > 0 {
		return fmt.Errorf("Workspace retained; some sessions may already be stopped. Retry to close remaining sessions: %s", strings.Join(failures, "; "))
	}
	// A resumed session may still have its old workspace id in storage.
	// Exclude admission until the deletion transaction has committed.
	admission := r.workspaceResumeGate(workspaceID)
	if _, acquired := admission.TryLock(); !acquired {
		return errors.New("a session resume is in progress; workspace retained, retry closing it")
	}
	defer admission.Unlock()
	if r.workspaceHasActiveResume(workspaceID) {
		return errors.New("workspace has a session resume in progress")
	}
	if _, err := blocking(ctx, func() (struct{}, error) {
		if cancelled.Load() {
			return struct{}{}, errors.New("workspace close cancelled; workspace retained")
		}
		// The transaction rejects new active sessions; insertion triggers
		// reject sessions registered after their workspace disappears.
		return struct{}{}, store.CloseWorkspace(workspaceID)
	}); err != nil {
		return err
	}
	return refreshRuntimeWorkspaces(ctx, r)
}
