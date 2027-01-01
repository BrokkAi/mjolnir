// Port of mj-cli/src/dashboard/io/spawn.rs.
//
// The spawn helpers that run the dashboard's background jobs. tokio's
// UnboundedSender is an async.Unbounded; a JoinHandle<()> is a dashboardTask;
// tokio_util's DropGuard is the context.CancelFunc the caller must call
// where Rust drops the guard; Arc<AtomicBool> is *atomic.Bool; a
// tokio::sync::Semaphore shared by Arc is a buffered channel of slots. An
// async Rust job is a func(ctx) here: ctx ends when the job is aborted or
// times out, as dropping the Rust future does. Rust's `T: Send + 'static`
// bounds have no Go counterpart.
//
// Rust's `#[cfg(test)] pub(crate) use mj_client::settings::save::save_at as
// save_setup_at` re-export is not declared: Go tests call client's SaveAt
// directly.

package cli

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cli/browser"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// dashboardTask is a spawned dashboard job, Rust's JoinHandle<()>. Go has no
// task abort or drop: abort ends the context the job runs under, and a job
// checks it before reporting, so an aborted job reports nothing, as a Rust
// task dropped at its next await point does. A holder that Rust wraps in
// AbortOnDropHandle calls abort wherever Rust drops it.
type dashboardTask struct {
	handle *core.JoinHandle[struct{}]
	cancel context.CancelFunc
}

// spawnDashboardTask runs job on its own goroutine under a context that
// abort ends. A panic in job is reported by join, never lost.
func spawnDashboardTask(job func(ctx context.Context)) *dashboardTask {
	ctx, cancel := context.WithCancel(context.Background())
	handle := core.Spawn(func() struct{} {
		defer cancel()
		job(ctx)
		return struct{}{}
	})
	return &dashboardTask{handle: handle, cancel: cancel}
}

// abort is JoinHandle::abort: the job's context ends.
func (t *dashboardTask) abort() { t.cancel() }

// done is closed once the job has returned.
func (t *dashboardTask) done() <-chan struct{} { return t.handle.Done() }

// join is awaiting the JoinHandle: nil once the job returned, the panic it
// died of, or ctx's error when ctx ends first.
func (t *dashboardTask) join(ctx context.Context) error {
	_, err := t.handle.Join(ctx)
	return err
}

// report hands one answer to the dashboard. Nothing closes the dashboard's
// update channels (dashboardIoTx, lifecycleUpdatesTx), so the send cannot
// fail: an answer that arrives after the loop stops waits unread until the
// process exits. A job that needs its failure logged logs it itself.
func report[T any](updates *async.Unbounded[T], update T) {
	_ = updates.Send(update)
}

// jobEffect is what a dashboard job changes. It decides the level the job's
// failure is logged at (logJobFailure).
type jobEffect uint8

const (
	// jobReads saves nothing.
	jobReads jobEffect = iota
	// jobSaves saves or changes something, and nothing tries it again.
	jobSaves
	// jobRetriedSave is one attempt of a save that its caller tries again
	// after a failure.
	jobRetriedSave
	// jobRepeatedSave is a retried attempt of a save that failed as the
	// attempt before it did: nothing has changed since that one was logged.
	jobRepeatedSave
	// jobRepeatedRead is a read its caller tries again that failed as the
	// read before it did.
	jobRepeatedRead
)

func jobWasCancelled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) || core.IsRuntimeShuttingDown(err)
}

// logJobFailure is the one rule for the level of a dashboard job's failure
// (AGENTS.md, Logging). A cancellation and a daemon handoff are expected, so
// neither is ever a WARN or an ERROR; a cancelled save may still have been
// applied, so it is an INFO that says so. A refused save has its answer,
// which the user is shown. A failed read, or a failed attempt that will be
// tried again, is a WARN, and an attempt failing again as the one before it
// did is a DEBUG. Any other failed save leaves the change unconfirmed and
// nothing retries it, so it is an ERROR. attrs name what the operation acts
// on, such as its session.
func logJobFailure(operation string, effect jobEffect, err error, attrs ...slog.Attr) {
	cancelled := jobWasCancelled(err)
	logger := slog.Default()
	if len(attrs) > 0 {
		logger = slog.New(logger.Handler().WithAttrs(attrs))
	}
	// A daemon handing off to its replacement says it did not admit the
	// request; any other 503 leaves the outcome unknown.
	var answer *client.HttpApiError
	switch {
	case err == nil:
	case cancelled && effect == jobSaves:
		logger.Info("dashboard save was cancelled before it was confirmed", "operation", operation, "error", err.Error())
	case cancelled:
		logger.Debug("dashboard background operation cancelled", "operation", operation, "error", err.Error())
	case errors.As(err, &answer) && answer.IsHandoff():
		logger.Debug("dashboard operation was refused during a daemon handoff", "operation", operation, "error", err.Error())
	case effect == jobReads:
		logger.Warn("dashboard background operation failed", "operation", operation, "error", err.Error())
	case effect == jobRepeatedRead:
		logger.Debug("dashboard background operation failed again; retrying", "operation", operation, "error", err.Error())
	case effect == jobRepeatedSave:
		logger.Debug("dashboard save is still not confirmed; retrying", "operation", operation, "error", err.Error())
	case effect == jobRetriedSave:
		logger.Warn("dashboard save was not confirmed; retrying", "operation", operation, "error", err.Error())
	case client.IsConfirmedRefusal(err):
		logger.Debug("dashboard save was refused", "operation", operation, "error", err.Error())
	default:
		logger.Error("dashboard save was not confirmed", "operation", operation, "error", err.Error())
	}
}

// blockingResult turns a finished job into the answer the dashboard shows
// and logs its failure for effect. err is the job's own failure; joinErr is
// a panic in the job, which arrives here as a join error and becomes a
// reported failure, so the screen never waits forever on work that died.
func blockingResult[T any](operation string, effect jobEffect, value T, err, joinErr error) (T, error) {
	value, err = jobResult(operation, value, err, joinErr)
	logJobFailure(operation, effect, err)
	return value, err
}

// jobResult is blockingResult without the log: the answer of a finished
// job, or its failure, which a panic in it becomes.
func jobResult[T any](operation string, value T, err, joinErr error) (T, error) {
	var zero T
	if joinErr != nil {
		err = l10n.Errorf("%s task failed: %w", operation, joinErr)
	}
	if err != nil {
		return zero, err
	}
	return value, nil
}

// taskStatus is how awaiting a spawned job ended.
type taskStatus uint8

const (
	// taskFinished: the job returned, normally or by panicking.
	taskFinished taskStatus = iota //nolint:unused // the zero value names a finished task
	// taskAborted: the awaiting task was aborted first. As in Rust, where
	// the aborted future is dropped at its next await point, nothing is
	// reported.
	taskAborted
	// taskTimedOut: the deadline passed first.
	taskTimedOut
)

// taskOutcome is what awaiting a spawned job produced. joinErr is the panic
// the job died of (tokio's JoinError); err is the job's own failure.
type taskOutcome[T any] struct {
	value   T
	err     error
	joinErr error
	status  taskStatus
}

type taskAnswer[T any] struct {
	value T
	err   error
}

// awaitTask is `AbortOnDropHandle::new(spawn(work)).await`, optionally under
// `tokio::time::timeout`: the work runs as its own task under a context
// that ends when ctx does, when the deadline passes, or when the await ends,
// as dropping the Rust handle aborts the task.
func awaitTask[T any](ctx context.Context, timeout *time.Duration, work func(ctx context.Context) (T, error)) taskOutcome[T] {
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	handle := core.Spawn(func() taskAnswer[T] {
		value, err := work(workCtx)
		return taskAnswer[T]{value: value, err: err}
	})
	var expired <-chan time.Time
	if timeout != nil {
		timer := time.NewTimer(*timeout)
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-handle.Done():
		// An abort that lands together with the answer wins: an aborted
		// Rust task reports nothing.
		if ctx.Err() != nil {
			return taskOutcome[T]{status: taskAborted}
		}
		answer, joinErr := handle.Join(context.Background())
		return taskOutcome[T]{value: answer.value, err: answer.err, joinErr: joinErr}
	case <-ctx.Done():
		return taskOutcome[T]{status: taskAborted}
	case <-expired:
		return taskOutcome[T]{status: taskTimedOut}
	}
}

// awaitBlocking is `spawn_blocking(work).await`. When ctx ends first the
// blocking work still runs to its end, as Rust's does, but nobody waits.
func awaitBlocking[T any](ctx context.Context, work func() (T, error)) taskOutcome[T] {
	handle := core.SpawnBlocking(func() taskAnswer[T] {
		value, err := work()
		return taskAnswer[T]{value: value, err: err}
	})
	select {
	case <-handle.Done():
		// An abort that lands together with the answer wins: an aborted
		// Rust task reports nothing.
		if ctx.Err() != nil {
			return taskOutcome[T]{status: taskAborted}
		}
		answer, joinErr := handle.Join(context.Background())
		return taskOutcome[T]{value: answer.value, err: answer.err, joinErr: joinErr}
	case <-ctx.Done():
		return taskOutcome[T]{status: taskAborted}
	}
}

// blockOnResult is Rust's `mj_core::runtime::block_on(future)?` for a
// future that answers a Result: a runtime that is shutting down fails the
// call, as the `?` on block_on's own result does.
func blockOnResult[T any](future func(ctx context.Context) (T, error)) (T, error) {
	answer, err := core.BlockOn(func(ctx context.Context) taskAnswer[T] {
		value, err := future(ctx)
		return taskAnswer[T]{value: value, err: err}
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return answer.value, answer.err
}

// unit adapts a call that answers only an error to the result shape of the
// spawn helpers.
func unit(err error) (struct{}, error) { return struct{}{}, err }

// logTaskPanic is deferred by a task nobody joins: Rust prints the panic of
// a task whose JoinHandle it dropped, and a Go task would otherwise lose it.
func logTaskPanic(operation string) {
	if recovered := async.CapturePanic(recover()); recovered != nil {
		slog.Error("dashboard background task panicked", "operation", operation, "panic", recovered.Error(), "stack", recovered.Stack)
	}
}

// spawnDetached starts a task whose handle is dropped, as
// `mj_core::runtime::spawn` does when its result is not kept.
func spawnDetached(operation string, job func() struct{}) {
	core.Spawn(func() struct{} {
		defer logTaskPanic(operation)
		return job()
	})
}

// spawnDetachedBlocking is spawnDetached for blocking work
// (`mj_core::runtime::spawn_blocking`).
func spawnDetachedBlocking(operation string, job func() struct{}) {
	core.SpawnBlocking(func() struct{} {
		defer logTaskPanic(operation)
		return job()
	})
}

// spawnIO runs one blocking job off the loop and reports its outcome on the
// dashboard's I/O channel. Errors and panics are formatted once, here, so no
// caller can quietly drop one.
func spawnIO[T any](
	operation string,
	updates *async.Unbounded[dashboardIoUpdate],
	work func() (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) *dashboardTask {
	return spawnDashboardTask(func(ctx context.Context) {
		outcome := awaitBlocking(ctx, work)
		if outcome.status == taskAborted {
			return
		}
		value, err := blockingResult(operation, jobReads, outcome.value, outcome.err, outcome.joinErr)
		report(updates, toUpdate(value, err))
	})
}

// spawnAsyncIO runs one network job off the loop and reports its outcome
// on the dashboard's I/O channel, as spawnIO does for blocking work.
func spawnAsyncIO[T any](
	operation string,
	updates *async.Unbounded[dashboardIoUpdate],
	work func(ctx context.Context) (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) {
	// Rust returns no handle, so nothing can abort this job.
	spawnDashboardTask(func(ctx context.Context) {
		outcome := awaitTask(ctx, nil, work)
		if outcome.status == taskAborted {
			return
		}
		value, err := blockingResult(operation, jobReads, outcome.value, outcome.err, outcome.joinErr)
		report(updates, toUpdate(value, err))
	})
}

// spawnCriticalIO runs blocking work off the event loop and keeps dashboard
// exit pending until it has reached its durable boundary. effect says
// whether the work saves, which decides how a failure is logged.
func spawnCriticalIO[T any](
	effect jobEffect,
	tracker client.CriticalOperationTracker,
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	work func() (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) *dashboardTask {
	guard := tracker.Begin(label)
	return spawnDashboardTask(func(ctx context.Context) {
		defer guard.Release()
		outcome := awaitBlocking(ctx, work)
		if outcome.status == taskAborted {
			return
		}
		value, err := blockingResult(label, effect, outcome.value, outcome.err, outcome.joinErr)
		report(updates, toUpdate(value, err))
	})
}

// spawnAsyncSave runs a job that saves or changes something. A failure the
// daemon did not refuse leaves the change unconfirmed, so it is logged at
// ERROR; a job that saves nothing uses spawnBoundedRead. Network waits must
// not hold a blocking-pool thread: connecting to the daemon itself needs a
// blocking metadata read. Bound acknowledgement waits so a silent daemon
// cannot indefinitely prevent dashboard exit. tracker is nil when the caller
// holds exit itself.
func spawnAsyncSave[T any](
	tracker *client.CriticalOperationTracker,
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	timeout time.Duration,
	work func(ctx context.Context) (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) *dashboardTask {
	var guard *client.CriticalOperationGuard
	if tracker != nil {
		guard = tracker.Begin(label)
	}
	return spawnDashboardTask(func(ctx context.Context) {
		if guard != nil {
			defer guard.Release()
		}
		outcome := awaitTask(ctx, &timeout, work)
		if outcome.status == taskAborted {
			return
		}
		value, err := saveResult(label, timeout, outcome)
		logJobFailure(label, jobSaves, err)
		report(updates, toUpdate(value, err))
	})
}

// awaitSaveAttempt runs one attempt of a save that its caller tries again
// after a failure (retryAdmission), on the caller's goroutine and under ctx,
// which the caller holds exit for. aborted is true when ctx ended first;
// nothing is logged then. A failure is logged by logAttemptFailure against
// lastFailure, the failure of the attempt before this one.
func awaitSaveAttempt[T any](
	ctx context.Context,
	label string,
	timeout time.Duration,
	lastFailure *string,
	work func(ctx context.Context) (T, error),
) (value T, aborted bool, err error) {
	outcome := awaitTask(ctx, &timeout, work)
	if outcome.status == taskAborted {
		return value, true, nil
	}
	value, err = saveResult(label, timeout, outcome)
	logAttemptFailure(label, jobRetriedSave, lastFailure, err)
	return value, false, err
}

// logAttemptFailure logs err, the answer of one attempt of a job that its
// caller tries again after a failure, for effect: jobReads for a read,
// jobRetriedSave for a save. lastFailure is the failure of the attempt before
// this one. A failure that repeats it is logged at DEBUG, since nothing has
// changed since that one was logged, and any other for effect, so a retry
// that keeps failing the same way warns once (AGENTS.md, Logging). A success
// clears lastFailure, so the next failure warns again. The caller runs the
// attempts one after another and keeps lastFailure with them, so it needs no
// lock.
func logAttemptFailure(label string, effect jobEffect, lastFailure *string, err error, attrs ...slog.Attr) {
	before := *lastFailure
	*lastFailure = attemptFailure(err)
	switch {
	case err == nil:
		return
	case before == "" || err.Error() != before:
	case effect == jobReads:
		effect = jobRepeatedRead
	default:
		effect = jobRepeatedSave
	}
	logJobFailure(label, effect, err, attrs...)
}

// attemptFailure is the failure that logAttemptFailure logs the attempt
// after one that answered err against: err's text, or empty after a
// success.
func attemptFailure(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// saveResult is the answer of a save that was not aborted: its own, or the
// failure its deadline or a panic in it leaves.
func saveResult[T any](label string, timeout time.Duration, outcome taskOutcome[T]) (T, error) {
	var zero T
	switch {
	case outcome.status == taskTimedOut:
		return zero, l10n.Errorf(
			"%s: the daemon did not acknowledge the save within %d seconds; it may still complete. Reconnect to verify the saved state",
			label, int64(timeout/time.Second),
		)
	case outcome.joinErr != nil:
		return zero, l10n.Errorf("%s task failed: %w", label, outcome.joinErr)
	}
	return outcome.value, outcome.err
}

func spawnCriticalAsync[T any](
	tracker client.CriticalOperationTracker,
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	timeout time.Duration,
	work func(ctx context.Context) (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) *dashboardTask {
	return spawnAsyncSave(&tracker, label, updates, timeout, work, toUpdate)
}

// loadWorkspaceManagementEntries loads the manager's complete view from the
// daemon: one listing plus one drafts query. The per-workspace snapshot this
// replaced loaded the whole controller once per workspace for session
// previews the manager never shows.
func loadWorkspaceManagementEntries(ctx context.Context, daemonClient *client.HttpDaemonClient) ([]tui.WorkspaceManagementEntry, error) {
	entries, err := workspaceManagementListings(ctx, daemonClient)
	if err != nil {
		return nil, err
	}
	if err := fillWorkspaceManagementDrafts(ctx, daemonClient, entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// workspaceManagementListings is the workspace list alone: names and
// session counts, no drafts.
func workspaceManagementListings(ctx context.Context, daemonClient *client.HttpDaemonClient) ([]tui.WorkspaceManagementEntry, error) {
	listings, err := daemonClient.ListWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	entries := make([]tui.WorkspaceManagementEntry, 0, len(listings))
	for _, listing := range listings {
		entries = append(entries, tui.WorkspaceManagementEntry{Workspace: listing, Drafts: []tui.WorkspaceDraftEntry{}})
	}
	return entries, nil
}

func fillWorkspaceManagementDrafts(ctx context.Context, daemonClient *client.HttpDaemonClient, entries []tui.WorkspaceManagementEntry) error {
	groups, err := daemonClient.ListWorkspaceDrafts(ctx)
	if err != nil {
		return err
	}
	for _, group := range groups {
		index := slices.IndexFunc(entries, func(entry tui.WorkspaceManagementEntry) bool {
			return entry.Workspace.ID == group.WorkspaceID
		})
		if index < 0 {
			continue
		}
		drafts := make([]tui.WorkspaceDraftEntry, 0, len(group.Drafts))
		for _, draft := range group.Drafts {
			drafts = append(drafts, tui.WorkspaceDraftEntry{
				ID:           draft.ID,
				SessionID:    draft.SessionID,
				SessionTitle: draft.SessionTitle,
				Preview:      draft.Preview,
				Source:       draft.Source,
				SavedAt:      draft.SavedAt,
				OwnerPID:     draft.OwnerPid,
			})
		}
		entries[index].Drafts = drafts
	}
	return nil
}

// workspaceManagementAnswer is how the workspace manager's job for generation
// reports its outcome.
func workspaceManagementAnswer(generation uint64) func(workspaceManagementResult, error) dashboardIoUpdate {
	return func(result workspaceManagementResult, err error) dashboardIoUpdate {
		return dashboardIoUpdateWorkspaceManagement{generation: generation, result: result, err: err}
	}
}

func spawnWorkspaceMutation(
	generation uint64,
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
	work func(ctx context.Context) (workspaceMutationResult, error),
) *dashboardTask {
	toUpdate := func(result workspaceMutationResult, err error) dashboardIoUpdate {
		return dashboardIoUpdateWorkspaceMutation{generation: generation, result: result, err: err}
	}
	return spawnCriticalAsync(tracker, label, updates, saveAckTimeout, work, toUpdate)
}

// spawnWorkspaceRefresh reloads the manager's list after a confirmed mutation.
// It is read-only, bounded separately from the mutation, and superseded by
// any later snapshot or mutation.
func spawnWorkspaceRefresh(
	generation, revision uint64,
	after tui.WorkspaceMutation,
	updates *async.Unbounded[dashboardIoUpdate],
) *dashboardTask {
	return spawnBoundedRead("refreshing workspaces", updates, saveAckTimeout,
		func(ctx context.Context) ([]tui.WorkspaceManagementEntry, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) ([]tui.WorkspaceManagementEntry, error) {
				return loadWorkspaceManagementEntries(ctx, api)
			})
		},
		func(entries []tui.WorkspaceManagementEntry, err error) dashboardIoUpdate {
			return dashboardIoUpdateWorkspaceRefresh{
				generation: generation,
				revision:   revision,
				after:      after,
				entries:    entries,
				err:        err,
			}
		})
}

// spawnBoundedRead runs a job that saves nothing, a read or a request the
// daemon may repeat, bounded by timeout. No quit waits for it, and a failure
// is logged once at WARN, with attrs, before answer gets it; a job that
// saves uses spawnAsyncSave, and a read that its caller tries again after a
// failure uses spawnRetriedRead.
func spawnBoundedRead[T any](
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	timeout time.Duration,
	work func(ctx context.Context) (T, error),
	answer func(T, error) dashboardIoUpdate,
	attrs ...slog.Attr,
) *dashboardTask {
	return spawnRetriedRead(label, updates, timeout, "", work, answer, attrs...)
}

// spawnRetriedRead is spawnBoundedRead for one attempt of a read that its
// caller tries again after a failure. lastFailure is the failure of the
// attempt before, which the caller keeps from that attempt's answer
// (attemptFailure) and runs one attempt at a time against. The failure is
// logged against it (logAttemptFailure) before answer gets it, so a failure
// that a stopped dashboard never takes is logged all the same. A zero
// timeout waits for work as long as it runs, for a read whose daemon bounds
// its own commands.
func spawnRetriedRead[T any](
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	timeout time.Duration,
	lastFailure string,
	work func(ctx context.Context) (T, error),
	answer func(T, error) dashboardIoUpdate,
	attrs ...slog.Attr,
) *dashboardTask {
	var deadline *time.Duration
	if timeout > 0 {
		deadline = &timeout
	}
	return spawnDashboardTask(func(ctx context.Context) {
		outcome := awaitTask(ctx, deadline, work)
		if outcome.status == taskAborted {
			return
		}
		var (
			value T
			err   error
		)
		switch outcome.status {
		case taskTimedOut:
			err = l10n.Errorf("the daemon did not answer within %d seconds", int64(timeout/time.Second))
		default:
			value, err = jobResult(label, outcome.value, outcome.err, outcome.joinErr)
		}
		logAttemptFailure(label, jobReads, &lastFailure, err, attrs...)
		report(updates, answer(value, err))
	})
}

func spawnWorkspaceManagementLoad(generation uint64, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	namesUpdates := updates
	return spawnBoundedRead(
		"loading workspaces",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (workspaceManagementResult, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(daemonClient *client.HttpDaemonClient) (workspaceManagementResult, error) {
				entries, err := workspaceManagementListings(ctx, daemonClient)
				if err != nil {
					return workspaceManagementResult{}, err
				}
				// Names first: the dialog opens on this answer while the
				// drafts query runs. The supervised task's own answer carries
				// the details.
				names := slices.Clone(entries)
				report(namesUpdates, dashboardIoUpdate(dashboardIoUpdateWorkspaceManagement{
					generation: generation,
					result:     workspaceManagementResult{entries: &names, detailsPending: true},
				}))
				if err := fillWorkspaceManagementDrafts(ctx, daemonClient, entries); err != nil {
					return workspaceManagementResult{}, err
				}
				return workspaceManagementResult{entries: &entries}, nil
			})
		},
		workspaceManagementAnswer(generation),
	)
}

// spawnWorkspacePaneSizesLoad reads layouts for workspace ids discovered
// after the dashboard opened. Loading is deliberately separate from the
// runtime snapshot so a late result cannot overwrite a pane size the local
// client already edited.
func spawnWorkspacePaneSizesLoad(workspaceIDs []string, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	return spawnBoundedRead(
		"load workspace pane sizes",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (map[string]core.PaneSizes, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (map[string]core.PaneSizes, error) {
				layouts, err := api.WorkspaceLayouts(ctx, workspaceIDs)
				if err != nil {
					return nil, err
				}
				return layouts.PaneSizes, nil
			})
		},
		func(sizes map[string]core.PaneSizes, err error) dashboardIoUpdate {
			return dashboardIoUpdateWorkspacePaneSizes{sizes: sizes, err: err}
		},
	)
}

// spawnWorkspaceLayoutsLoad reads conversation layouts for workspace ids
// discovered after the dashboard opened, for the same reason pane sizes are
// read separately.
func spawnWorkspaceLayoutsLoad(workspaceIDs []string, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	return spawnBoundedRead(
		"load workspace layouts",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (map[string]core.ConversationLayout, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (map[string]core.ConversationLayout, error) {
				layouts, err := api.WorkspaceLayouts(ctx, workspaceIDs)
				if err != nil {
					return nil, err
				}
				return layouts.ConversationLayouts, nil
			})
		},
		func(layouts map[string]core.ConversationLayout, err error) dashboardIoUpdate {
			return dashboardIoUpdateWorkspaceLayouts{layouts: layouts, err: err}
		},
	)
}

func spawnWorkspaceCreate(
	generation uint64,
	name string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) *dashboardTask {
	return spawnWorkspaceMutation(
		generation,
		l10n.T("creating workspace"),
		updates,
		tracker,
		func(ctx context.Context) (workspaceMutationResult, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (workspaceMutationResult, error) {
				workspace, err := api.CreateWorkspace(ctx, name)
				if err != nil {
					return workspaceMutationResult{}, err
				}
				return workspaceMutationResult{mutation: tui.WorkspaceMutationResult{
					Kind:        tui.WorkspaceMutationCreate,
					Created:     &workspace,
					WorkspaceID: workspace.ID,
				}}, nil
			})
		},
	)
}

func spawnWorkspaceRename(
	generation uint64,
	workspaceID string,
	name string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) *dashboardTask {
	return spawnWorkspaceMutation(
		generation,
		l10n.T("renaming workspace"),
		updates,
		tracker,
		func(ctx context.Context) (workspaceMutationResult, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (workspaceMutationResult, error) {
				if err := api.RenameWorkspace(ctx, workspaceID, name); err != nil {
					return workspaceMutationResult{}, err
				}
				return workspaceMutationResult{mutation: tui.WorkspaceMutationResult{
					Kind:        tui.WorkspaceMutationRename,
					WorkspaceID: workspaceID,
					Name:        name,
				}}, nil
			})
		},
	)
}

func spawnWorkspaceClose(generation uint64, workspaceID string, updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker) *dashboardTask {
	return spawnWorkspaceMutation(
		generation,
		l10n.T("Deleting workspace…"),
		updates,
		tracker,
		func(ctx context.Context) (workspaceMutationResult, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (workspaceMutationResult, error) {
				if err := api.CloseWorkspace(ctx, workspaceID); err != nil {
					return workspaceMutationResult{}, err
				}
				return workspaceMutationResult{mutation: tui.WorkspaceMutationResult{
					Kind:        tui.WorkspaceMutationClose,
					WorkspaceID: workspaceID,
				}}, nil
			})
		},
	)
}

func spawnWorkspaceDraftRecovery(
	generation uint64,
	draftID string,
	updates *async.Unbounded[dashboardIoUpdate],
) *dashboardTask {
	return spawnBoundedRead(
		l10n.T("reading workspace draft"),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (workspaceManagementResult, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (workspaceManagementResult, error) {
				recovered, err := api.RecoverDraft(ctx, draftID)
				if err != nil {
					return workspaceManagementResult{}, err
				}
				return workspaceManagementResult{recoveredDraft: &recoveredWorkspaceDraft{
					source:    core.RetiredDetachedDraft{DraftID: draftID, Revision: recovered.Revision},
					sessionID: recovered.SessionID,
					text:      recovered.Text,
				}}, nil
			})
		},
		workspaceManagementAnswer(generation),
	)
}

func spawnWorkspaceDraftsReload(generation uint64, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	return spawnBoundedRead(
		"refreshing workspace drafts",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (workspaceManagementResult, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (workspaceManagementResult, error) {
				entries, err := loadWorkspaceManagementEntries(ctx, api)
				if err != nil {
					return workspaceManagementResult{}, err
				}
				return workspaceManagementResult{entries: &entries}, nil
			})
		},
		workspaceManagementAnswer(generation),
	)
}

func spawnWorkspaceDraftDiscard(
	generation uint64,
	workspaceID string,
	draftID *string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) *dashboardTask {
	return spawnWorkspaceMutation(
		generation,
		l10n.T("discarding workspace drafts"),
		updates,
		tracker,
		func(ctx context.Context) (workspaceMutationResult, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (workspaceMutationResult, error) {
				single := draftID != nil
				count, err := api.DiscardDrafts(ctx, workspaceID, draftID)
				if err != nil {
					return workspaceMutationResult{}, err
				}
				var message string
				switch {
				case single:
					message = l10n.T("Draft discarded.")
				default:
					message = l10n.Count(count, "Discarded %d draft.", "Discarded %d drafts.", count)
				}
				kind := tui.WorkspaceMutationDiscardAll
				if single {
					kind = tui.WorkspaceMutationDiscard
				}
				return workspaceMutationResult{
					mutation: tui.WorkspaceMutationResult{
						Kind:        kind,
						WorkspaceID: workspaceID,
						DraftID:     draftID,
					},
					draftNotice: &message,
				}, nil
			})
		},
	)
}

const saveAckTimeout = 15 * time.Second

// spawnCancellableIO is like spawnCriticalIO, with a cooperative
// cancellation flag for work that can own a subprocess while the dashboard
// is shutting down.
func spawnCancellableIO[T any](
	effect jobEffect,
	tracker client.CriticalOperationTracker,
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	work func(cancelled *atomic.Bool) (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) *dashboardTask {
	_, task := spawnCancellableIOWithToken(effect, tracker, label, updates, work, toUpdate)
	return task
}

func spawnCancellableIOWithToken[T any](
	effect jobEffect,
	tracker client.CriticalOperationTracker,
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	work func(cancelled *atomic.Bool) (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) (*atomic.Bool, *dashboardTask) {
	cancelled := new(atomic.Bool)
	guard := tracker.BeginCancellable(label, cancelled)
	worker := spawnDashboardTask(func(ctx context.Context) {
		defer guard.Release()
		outcome := awaitBlocking(ctx, func() (T, error) { return work(cancelled) })
		if outcome.status == taskAborted {
			return
		}
		value, err := blockingResult(label, effect, outcome.value, outcome.err, outcome.joinErr)
		report(updates, toUpdate(value, err))
	})
	return cancelled, worker
}

// spawnCancellableHTTP runs HTTP work that saves nothing off the event loop,
// holding dashboard exit as a cancellable operation; setting the returned
// flag abandons the work and reports "operation cancelled".
func spawnCancellableHTTP[T any](
	tracker client.CriticalOperationTracker,
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	work func(ctx context.Context) (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) *atomic.Bool {
	cancelled := new(atomic.Bool)
	guard := tracker.BeginCancellable(label, cancelled)
	// Rust returns only the flag, so nothing can abort this job.
	spawnDashboardTask(func(ctx context.Context) {
		defer guard.Release()
		// Dropping the HTTP request on cancellation closes its reply
		// channel, so the daemon can stop any disposable machine work behind
		// it: the work's context ends when this function returns.
		workCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		handle := core.Spawn(func() taskAnswer[T] {
			value, err := work(workCtx)
			return taskAnswer[T]{value: value, err: err}
		})
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		var (
			value T
			err   error
		)
	wait:
		for {
			if cancelled.Load() {
				err = l10n.Errorf("operation cancelled")
				break wait
			}
			select {
			case <-handle.Done():
				answer, joinErr := handle.Join(context.Background())
				value, err = blockingResult(label, jobReads, answer.value, answer.err, joinErr)
				break wait
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
		report(updates, toUpdate(value, err))
	})
	return cancelled
}

// spawnFirstRunSetup discovers and saves first-run configuration without
// blocking terminal input.
func spawnFirstRunSetup(updates *async.Unbounded[dashboardIoUpdate], tracker client.CriticalOperationTracker) *dashboardTask {
	progress := updates
	return spawnCancellableIO(
		// Logged as a read: setup stays due until its automatic
		// configuration is saved, so the next launch tries again.
		jobReads,
		tracker,
		l10n.T("first-run setup"),
		updates,
		func(_ *atomic.Bool) (*[]string, error) {
			// The daemon owns its configuration and its environment. In
			// container placement this discovery runs inside the container,
			// not against the client's host home.
			return blockOnResult(func(ctx context.Context) (*[]string, error) {
				return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (*[]string, error) {
					// The welcome takes the keyboard, so it opens only once the
					// daemon has said this installation needs setup. An
					// existing installation picks up agents installed since
					// its last launch through the startup availability check.
					due, err := daemonClient.FirstRunSetupDue(ctx)
					if err != nil {
						return nil, err
					}
					if !due {
						return nil, nil
					}
					report[dashboardIoUpdate](progress, dashboardIoUpdateFirstRunStarted{})
					// Setup decides again under its lock: another dashboard
					// may have finished it since the daemon answered.
					identity, err := daemonClient.Identity(ctx)
					if err != nil {
						return nil, err
					}
					var projectDirectory *string
					if daemonClient.SharesClientFilesystem(identity) {
						if directory, err := os.Getwd(); err == nil {
							projectDirectory = &directory
						}
					}
					summary, err := daemonClient.RunFirstRunSetup(ctx, projectDirectory)
					if err != nil {
						return nil, err
					}
					if summary == nil {
						return nil, nil
					}
					report[dashboardIoUpdate](progress, dashboardIoUpdateFirstRunConfigured{report: *summary})
					// Setup is saved by now. A daemon handoff abandons the
					// check, so its failure is reported as a check, not as
					// failed setup.
					problems, err := daemonClient.RunDoctor(ctx)
					if err != nil {
						problems = []string{l10n.F("Could not check prerequisites: %s. Run `%s` to check them.", client.FailureText(err), core.MjCommand("doctor"))}
					}
					return &problems, nil
				})
			})
		},
		func(checked *[]string, err error) dashboardIoUpdate {
			update := dashboardIoUpdateFirstRunChecked{err: err}
			if checked != nil {
				update.checked = true
				update.problems = *checked
			}
			return update
		},
	)
}

// spawnAvailabilityCheck asks the daemon to check launch availability.
// Results arrive on the feed.
func spawnAvailabilityCheck(updates *async.Unbounded[dashboardIoUpdate]) {
	spawnBoundedRead(
		"asking the daemon to check availability",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (struct{}, error) {
			return actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (struct{}, error) {
				return unit(api.CheckAvailability(ctx))
			})
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateAvailabilityCheckRequested{err: err}
		},
	)
}

// spawnProfileLoginStatuses reads saved-profile sign-in status off the
// dashboard's loop.
func spawnProfileLoginStatuses(generation uint64, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	return spawnIO(
		"reading profile sign-in status",
		updates,
		func() (client.ProfileLoginStatuses, error) {
			return machineRequest(new(atomic.Bool), func(ctx context.Context, api *client.HttpDaemonClient) (client.ProfileLoginStatuses, error) {
				return api.ProfileLoginStatuses(ctx)
			})
		},
		func(statuses client.ProfileLoginStatuses, err error) dashboardIoUpdate {
			return dashboardIoUpdateProfileLoginStatuses{generation: generation, statuses: statuses, err: err}
		},
	)
}

func spawnSetupDiscovery(
	generation uint64,
	scope tui.DetectScope,
	machines []wiretypes.DaemonPair[core.MachineID, core.Machine],
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) *dashboardTask {
	label := l10n.T("detecting runtimes")
	if scope == tui.DetectScopeProfiles {
		label = l10n.T("detecting agent profiles")
	}
	return spawnCancellableIO(
		jobReads,
		tracker,
		label,
		updates,
		func(cancelled *atomic.Bool) (tui.SetupDetection, error) {
			return machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (tui.SetupDetection, error) {
				return api.DiscoverSetup(ctx, scope, machines)
			})
		},
		func(detection tui.SetupDetection, err error) dashboardIoUpdate {
			return dashboardIoUpdateSetupDiscovered{generation: generation, detection: detection, err: err}
		},
	)
}

func spawnGuardianStats(generation uint64, updates *async.Unbounded[dashboardIoUpdate]) {
	spawnIO(
		"loading Guardian stats",
		updates,
		func() (core.GuardianStatsResponse, error) {
			return machineRequest(new(atomic.Bool), func(ctx context.Context, api *client.HttpDaemonClient) (core.GuardianStatsResponse, error) {
				return api.GuardianStats(ctx)
			})
		},
		func(response core.GuardianStatsResponse, err error) dashboardIoUpdate {
			return dashboardIoUpdateGuardianStats{generation: generation, response: response, err: err}
		},
	)
}

func spawnSetupSave(
	generation uint64,
	original string,
	updated string,
	secrets map[string]string,
	loginProfile *string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) *dashboardTask {
	return spawnCriticalAsync(
		tracker,
		l10n.T("saving setup"),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (client.SetupSaveResult, error) {
			// The daemon checks the edit against the stored sessions it would
			// disturb; only it opens the store.
			return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (client.SetupSaveResult, error) {
				return daemonClient.SaveSetup(ctx, original, updated, secrets)
			})
		},
		func(saved client.SetupSaveResult, err error) dashboardIoUpdate {
			return dashboardIoUpdateSetupSaved{generation: generation, config: saved.Config, receipt: saved.Receipt, err: err, loginProfile: loginProfile}
		},
	)
}

func spawnQuotaPreferredSave(
	profileID string,
	preferred bool,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) *dashboardTask {
	return spawnCriticalAsync(
		tracker,
		l10n.T("saving load-balancing preference"),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (struct{}, error) {
			return actionDaemonRequest(ctx, client.ConnectExisting, func(daemonClient *client.DaemonClient) (struct{}, error) {
				return unit(daemonClient.SetQuotaPreferred(ctx, profileID, preferred))
			})
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateQuotaPreferredSaved{err: err}
		},
	)
}

func spawnSpinnerStyleSave(
	style core.SpinnerStyle,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) *dashboardTask {
	return spawnCriticalIO(
		jobSaves,
		tracker,
		l10n.T("saving spinner style"),
		updates,
		func() (struct{}, error) {
			return blockOnResult(func(ctx context.Context) (struct{}, error) {
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (struct{}, error) {
					return unit(api.SaveSpinnerStyle(ctx, style))
				})
			})
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateSpinnerStyleSaved{style: style, err: err}
		},
	)
}

// spawnProjectSourceResolution resolves one raw checkout's Git origin off
// the event loop. Each session is independent, so callers can launch these
// concurrently and redraw as the answers arrive. A session left unresolved
// is resolved again on the next lifecycle change, so its failure is logged
// against lastFailure, the failure of the attempt before
// (spawnRetriedRead). The dashboard runs one attempt per session at a time
// (projectSourcesInFlight).
func spawnProjectSourceResolution(
	sessionID string,
	lastFailure string,
	updates *async.Unbounded[dashboardIoUpdate],
) *dashboardTask {
	reportedSessionID := sessionID
	return spawnRetriedRead(
		projectSourceLabel,
		updates,
		0,
		lastFailure,
		func(ctx context.Context) (core.ProjectSourceIdentity, error) {
			return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (core.ProjectSourceIdentity, error) {
				return daemonClient.SessionProjectSource(ctx, sessionID)
			})
		},
		func(source core.ProjectSourceIdentity, err error) dashboardIoUpdate {
			return dashboardIoUpdateProjectSource{sessionID: reportedSessionID, source: source, err: err}
		},
		slog.String("session_id", reportedSessionID),
	)
}

// lifecycleOperationRequest is what every session lifecycle operation needs
// to run off the loop.
type lifecycleOperationRequest struct {
	sessionID string
	// sessionName is the session's name as notices give it, for the
	// operation's label.
	sessionName chat.SessionName
	kind        tui.SessionOperationKind
	cancelled   *atomic.Bool
	updates     *async.Unbounded[dashboardLifecycleUpdate]
}

// lifecycleSubmission keeps client ownership until the daemon confirms
// lifecycle admission. Rust shares an `Arc<Mutex<Option<guard>>>` that the
// first release takes; the copies here share one guard, whose Release is
// idempotent, so the first release is the one that counts.
type lifecycleSubmission struct {
	guard *client.CriticalOperationGuard
}

func (s lifecycleSubmission) submit(
	ctx context.Context,
	daemonClient *client.DaemonClient,
	request client.SessionLifecycleRequest,
) (client.LifecycleReceipt, error) {
	return s.submitReceipt(func() (client.LifecycleReceipt, error) {
		return daemonClient.StartSessionLifecycle(ctx, request)
	})
}

// submitReceipt runs request, which submits the lifecycle operation, and
// releases the guard once the daemon has accepted it.
func (s lifecycleSubmission) submitReceipt(
	request func() (client.LifecycleReceipt, error),
) (client.LifecycleReceipt, error) {
	receipt, err := request()
	if err != nil {
		return client.LifecycleReceipt{}, err
	}
	s.release()
	return receipt, nil
}

func (s lifecycleSubmission) release() {
	s.guard.Release()
}

// spawnLifecycleOperation protects submission, then follows daemon-owned
// work without holding quit.
func spawnLifecycleOperation(
	request lifecycleOperationRequest,
	tracker client.CriticalOperationTracker,
	work func(cancelled *atomic.Bool, submission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error),
) {
	sessionID, sessionName, kind, cancelled, updates := request.sessionID, request.sessionName, request.kind, request.cancelled, request.updates
	submission := lifecycleSubmission{guard: trackSession(tracker, sessionName).Begin(
		l10n.F("submitting %s for session %s", strings.ToLower(kind.Label()), sessionName),
	)}
	// Rust returns no handle, so nothing can abort this task.
	spawnDetached("spawnLifecycleOperation", func() struct{} {
		// Failed or panicking submission must report its uncertainty before
		// quit is released; successful submission releases at the receipt.
		outcome := awaitBlocking(context.Background(), func() (daemonfeed.LifecycleSuccess, error) {
			return work(cancelled, submission)
		})
		update := dashboardLifecycleUpdate{sessionID: sessionID, operation: cancelled}
		switch {
		case outcome.joinErr != nil:
			update.failure = &dashboardLifecycleFailure{
				kind:    dashboardLifecycleFailed,
				message: l10n.F("session lifecycle operation task failed: %s", outcome.joinErr.Error()),
			}
		case outcome.err != nil:
			failure := dashboardLifecycleFailureFrom(outcome.err)
			update.failure = &failure
		default:
			update.success = outcome.value
		}
		report(updates, update)
		submission.release()
		return struct{}{}
	})
}

// spawnMaterializedSessionProjection: permits is the projection slots the
// dashboard shares (Rust: Arc<Semaphore>).
func spawnMaterializedSessionProjection(
	projection materializedProjection,
	viewedThroughEventOrdinal uint64,
	previous tui.MaterializedProjectionCache,
	updates *async.Unbounded[dashboardIoUpdate],
	permits chan struct{},
) {
	sessionID := projection.materialized.SessionID
	// Rust returns no handle, so nothing can abort this task.
	spawnDetached("spawnMaterializedSessionProjection", func() struct{} {
		var (
			detail *tui.PreparedMaterializedSessionDetail
			err    error
		)
		// Acquiring a slot waits as long as the others take; the semaphore
		// of Rust's never closes while the dashboard runs.
		permits <- struct{}{}
		outcome := awaitBlocking(context.Background(), func() (tui.PreparedMaterializedSessionDetail, error) {
			return tui.PreparedMaterializedSessionDetailFromAssessedMaterialized(
				projection.materialized,
				projection.assessment,
				viewedThroughEventOrdinal,
				previous,
			), nil
		})
		<-permits
		if outcome.joinErr != nil {
			err = l10n.Errorf("session projection task failed: %w", outcome.joinErr)
		} else {
			prepared := outcome.value
			detail = &prepared
		}
		report[dashboardIoUpdate](updates, dashboardIoUpdateMaterializedSessionProjection{
			sessionID: sessionID,
			detail:    detail,
			err:       err,
		})
		return struct{}{}
	})
}

// spawnStoppedSubagentTranscript loads the stored tail of a stopped
// sub-agent's conversation: as much as a live chat keeps, off the event
// loop.
func spawnStoppedSubagentTranscript(sessionID string, updates *async.Unbounded[dashboardIoUpdate]) {
	reportedSessionID := sessionID
	spawnBoundedRead(
		"load a stopped sub-agent's transcript",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (*core.MaterializedSession, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (*core.MaterializedSession, error) {
				return api.StoredProjectionTail(ctx, sessionID, chat.TailSeedItems)
			})
		},
		func(session *core.MaterializedSession, err error) dashboardIoUpdate {
			return dashboardIoUpdateStoppedSubagentTranscript{sessionID: reportedSessionID, session: session, err: err}
		},
	)
}

// acquirePermit takes one slot of a semaphore made of a buffered channel,
// waiting for one to free up unless ctx ends first.
func acquirePermit(ctx context.Context, permits chan struct{}) bool {
	select {
	case permits <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func spawnNotificationMessageRead(
	request tui.NotificationReadRequest,
	generation uint64,
	permits chan struct{},
	updates *async.Unbounded[dashboardIoUpdate],
) *dashboardTask {
	sessionID := request.SessionID
	source := request.Source
	return spawnDashboardTask(func(ctx context.Context) {
		if !acquirePermit(ctx, permits) {
			return
		}
		defer func() { <-permits }()
		task := spawnBoundedRead(
			"read notification message",
			updates,
			saveAckTimeout,
			func(ctx context.Context) (*string, error) {
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (*string, error) {
					var (
						item client.StoredTranscriptItem
						err  error
					)
					switch source := source.(type) {
					case tui.NotificationReadSourceItem:
						item, err = api.StoredTranscriptItem(ctx, sessionID, source.Value)
					case tui.NotificationReadSourceThrough:
						item, err = api.StoredAgentMessageThrough(ctx, sessionID, source.Value)
					}
					if err != nil {
						return nil, err
					}
					if found, ok := item.(client.StoredTranscriptItemFound); ok {
						if text, ok := core.MaterializedAgentMessageText([]core.TranscriptItem{*found.Item}, found.Item.StableID); ok {
							return &text, nil
						}
					}
					return nil, nil
				})
			},
			func(text *string, err error) dashboardIoUpdate {
				return dashboardIoUpdateNotificationMessageRead{request: request, generation: generation, text: text, err: err}
			},
		)
		superviseSpawned(ctx, task, "notification read supervisor failed")
	})
}

// superviseSpawned waits for a spawned task, aborting it when ctx ends first
// (Rust: `AbortOnDropHandle::new(task).await`) and reporting a panic it died
// of.
func superviseSpawned(ctx context.Context, task *dashboardTask, failure string) {
	err := task.join(ctx)
	if ctx.Err() != nil {
		task.abort()
		return
	}
	if err != nil {
		slog.Error("dashboard task failed", "detail", failure, "error", err.Error())
	}
}

func spawnStoredSessionSummary(
	sessionID string,
	viewedThroughEventOrdinal uint64,
	generation uint64,
	permits chan struct{},
	updates *async.Unbounded[dashboardIoUpdate],
) *dashboardTask {
	reportedSessionID := sessionID
	return spawnDashboardTask(func(ctx context.Context) {
		if !acquirePermit(ctx, permits) {
			return
		}
		defer func() { <-permits }()
		task := spawnBoundedRead(
			"load stored session summary",
			updates,
			saveAckTimeout,
			func(ctx context.Context) (tui.PreparedMaterializedSessionSummary, error) {
				summary, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (*core.MaterializedSessionSummary, error) {
					return api.StoredSessionSummary(ctx, sessionID)
				})
				if err != nil {
					return tui.PreparedMaterializedSessionSummary{}, err
				}
				if summary == nil {
					return tui.PreparedMaterializedSessionSummary{}, l10n.Errorf("session %s has no stored projection", sessionID)
				}
				// Only CPU preparation needs a blocking thread. Acquiring one
				// while awaiting the connection can starve its metadata read.
				prepared := core.SpawnBlocking(func() tui.PreparedMaterializedSessionSummary {
					return tui.PreparedMaterializedSessionSummaryFromMaterialized(*summary, viewedThroughEventOrdinal)
				})
				value, joinErr := prepared.Join(ctx)
				if joinErr != nil {
					return tui.PreparedMaterializedSessionSummary{}, l10n.Errorf("prepare stored session summary task failed: %w", joinErr)
				}
				return value, nil
			},
			func(summary tui.PreparedMaterializedSessionSummary, err error) dashboardIoUpdate {
				return dashboardIoUpdateStoredSessionSummary{sessionID: reportedSessionID, generation: generation, summary: summary, err: err}
			},
			slog.String("session_id", reportedSessionID),
		)
		superviseSpawned(ctx, task, "stored summary supervisor failed")
	})
}

func (c *dashboardContext) spawnLifecycleReload(reload lifecycleReload) {
	c.spawnStoredMetadataRead("reload lifecycle state", func(read storedMetadataRead) dashboardIoUpdate {
		return dashboardIoUpdateLifecycleReloaded{reloaded: &lifecycleReloaded{reload: reload, read: read}}
	})
}

func spawnDashboardRename(
	sessionID string,
	sessionName chat.SessionName,
	title string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	spawnCriticalAsync(
		trackSession(tracker, sessionName),
		l10n.F("renaming session %s", sessionName),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (string, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (string, error) {
				return api.SetSessionTitle(ctx, sessionID, title)
			})
		},
		func(saved string, err error) dashboardIoUpdate {
			if err != nil {
				saved = title
			}
			return dashboardIoUpdateRenameSession{sessionID: sessionID, title: saved, err: err}
		},
	)
}

func spawnDashboardNotificationsIgnored(
	sessionID string,
	sessionName chat.SessionName,
	change core.NotificationIgnoreChange,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	spawnCriticalAsync(
		trackSession(tracker, sessionName),
		l10n.F("changing notification setting for %s", sessionName),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (struct{}, error) {
			return actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (struct{}, error) {
				return unit(api.SetSessionNotificationsIgnored(ctx, sessionID, change))
			})
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateNotificationsIgnored{ignored: change.Ignored, err: err}
		},
	)
}

func spawnDashboardChangeWorkspace(
	sessionID string,
	sessionName chat.SessionName,
	workspaceID string,
	workspaceName string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	spawnCriticalAsync(
		trackSession(tracker, sessionName),
		l10n.F("moving session %s to a workspace", sessionName),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (struct{}, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (struct{}, error) {
				return unit(api.SetSessionWorkspace(ctx, sessionID, workspaceID))
			})
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateChangeWorkspace{sessionID: sessionID, workspaceName: workspaceName, err: err}
		},
	)
}

type configRenameRequest struct {
	what    string
	oldID   string
	newID   string
	profile bool
}

func spawnConfigRename(
	request configRenameRequest,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	what, oldID, newID, profile := request.what, request.oldID, request.newID, request.profile
	spawnCriticalAsync(
		tracker,
		l10n.F("renaming %s", what),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (struct{}, error) {
			return actionDaemonRequest(ctx, client.ConnectExisting, func(daemonClient *client.DaemonClient) (struct{}, error) {
				if profile {
					return unit(daemonClient.RenameProfile(ctx, oldID, newID))
				}
				return unit(daemonClient.RenameTarget(ctx, oldID, newID))
			})
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateConfigRename{what: what, err: err}
		},
	)
}

// spawnStoredMetadataRead reads the stored metadata again after a change
// the daemon has confirmed; applyStoredMetadataRead applies the answer. The
// read is bounded on its own and decides no change's result.
func (c *dashboardContext) spawnStoredMetadataRead(label string, answer func(storedMetadataRead) dashboardIoUpdate) {
	spawnBoundedRead(label, c.dashboardIoTx, saveAckTimeout, storedSessionMetadata, func(metadata client.StoredSessionMetadata, err error) dashboardIoUpdate {
		return answer(storedMetadataRead{metadata: metadata, err: err})
	})
}

// spawnQuotaRefreshRequest asks the daemon, the only process that probes
// quota, to probe now. The request returns once the daemon has accepted it;
// the reports arrive through the runtime feed. The answer names request, and
// the daemon is asked under requestID.
func spawnQuotaRefreshRequest(request *manualQuotaRequest, requestID string, updates *async.Unbounded[dashboardIoUpdate]) {
	spawnRefreshRequest("asking the daemon to refresh quota", updates,
		func(api *client.HttpDaemonClient, ctx context.Context) (*client.QuotaRefreshReceipt, error) {
			return api.RefreshQuota(ctx, requestID)
		},
		func(receipt *client.QuotaRefreshReceipt, err error) dashboardIoUpdate {
			return dashboardIoUpdateQuotaRefreshRequested{request: request, requestID: requestID, receipt: receipt, err: err}
		})
}

func spawnCapacityRefreshRequest(updates *async.Unbounded[dashboardIoUpdate]) {
	spawnRefreshRequest("asking the daemon to refresh capacity", updates,
		func(api *client.HttpDaemonClient, ctx context.Context) (struct{}, error) {
			return struct{}{}, api.RefreshCapacity(ctx)
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateCapacityRefreshRequested{err: err}
		})
}

// spawnRefreshRequest makes one of a Refresh's requests, which are
// independent work: each has its own connection, its own acknowledgement
// deadline and its own answer. The deadline holds even while connecting
// blocks without watching the context, and its expiry counts as no answer
// (daemonAnswered). The daemon's answer is a value, not the task's failure,
// so a daemon that could not be reached is not logged as a failed read; the
// dashboard decides what it means (logRefreshFailure).
func spawnRefreshRequest[T any](
	label string,
	updates *async.Unbounded[dashboardIoUpdate],
	ask func(*client.HttpDaemonClient, context.Context) (T, error),
	toUpdate func(T, error) dashboardIoUpdate,
) {
	type answer struct {
		value T
		err   error
	}
	spawnBoundedRead(label, updates, saveAckTimeout,
		// The answer's error is the daemon's answer, a value; the second fails the task.
		func(ctx context.Context) (answer, error) {
			value, err := actionHTTPRequest(ctx, client.ConnectExisting, func(api *client.HttpDaemonClient) (T, error) {
				return ask(api, ctx)
			})
			return answer{value: value, err: err}, nil
		},
		func(answer answer, failed error) dashboardIoUpdate {
			if failed != nil {
				var none T
				return toUpdate(none, failed)
			}
			return toUpdate(answer.value, answer.err)
		},
	)
}

// daemonAnswered is whether err is a daemon's answer to a request: none, or
// a refusal it sent. Anything else means no daemon answered: it could not be
// reached, the connection dropped, it was shutting down, or it refused with
// 503 while it was being replaced. Treating an unknown failure as unanswered
// costs at most one more read-only request to the next daemon.
func daemonAnswered(err error) bool {
	var refusal *client.HttpApiError
	return err == nil || errors.As(err, &refusal) && refusal.Status != http.StatusServiceUnavailable
}

// logRefreshFailure logs a failed refresh request as what it is. A daemon's
// refusal that is not about the request itself needs a person; a daemon that
// did not answer is the ordinary sign of a stop or a handoff.
func logRefreshFailure(err error) {
	switch {
	case !daemonAnswered(err):
		slog.Debug("no daemon answered a refresh request", "error", err.Error())
	case !client.IsConfirmedRefusal(err):
		slog.Error("the daemon refused a refresh request", "error", err.Error())
	}
}

// spawnQuotaProbeRequest asks the daemon to probe one profile's quota now,
// even a disabled profile's. The request returns once the daemon has
// accepted it; the report arrives through the runtime feed like any other.
// The answer names request, and the daemon is asked under its ID.
func spawnQuotaProbeRequest(progress progressNotice, profileID string, request *quotaProbeRequest, updates *async.Unbounded[dashboardIoUpdate]) {
	requestID := request.id
	spawnRefreshRequest(fmt.Sprintf("asking the daemon to refresh %s's quota", profileID), updates,
		func(api *client.HttpDaemonClient, ctx context.Context) (struct{}, error) {
			return struct{}{}, api.ProbeQuotaProfiles(ctx, []string{profileID}, true, requestID)
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateQuotaProbeRequested{progressNotice: progress, profileID: profileID, request: request, err: err}
		})
}

// containerSettingsRequest is what the container editor asks the
// controller to persist.
type containerSettingsRequest struct {
	resize                *core.MoveSessionRequest
	saveID                uint64
	sessionID             string
	resourceAllocation    *core.SessionResourceAllocation
	additionalMounts      []core.AdditionalMount
	forgottenMountSources []string
}

func spawnDashboardContainerSettings(
	progress progressNotice,
	request containerSettingsRequest,
	sessionName chat.SessionName,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	type result struct {
		preview *core.ContainerUpgradePreview
		notice  string
	}
	spawnCriticalAsync(
		trackSession(tracker, sessionName),
		l10n.F("saving container settings for %s", sessionName.String()),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (result, error) {
			var allocation core.SessionResourceAllocation
			if request.resourceAllocation != nil {
				allocation = *request.resourceAllocation
			}
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (result, error) {
				if request.resize != nil {
					outcome, err := api.MoveSession(ctx, *request.resize)
					if err != nil {
						return result{}, err
					}
					notice, err := resizeNotice(outcome, sessionName.String())
					return result{notice: notice}, err
				}
				preview, err := api.SetSessionContainerSettings(ctx, request.sessionID, allocation, request.additionalMounts, request.forgottenMountSources)
				return result{preview: preview}, err
			})
		},
		func(saved result, err error) dashboardIoUpdate {
			return dashboardIoUpdateContainerSettings{
				progressNotice: progress,
				saveID:         request.saveID,
				sessionID:      request.sessionID,
				resizeNotice:   saved.notice,
				resizeName:     sessionName,
				upgradePreview: saved.preview,
				err:            err,
			}
		},
	)
}

// namedSession is a session by its id and by the name notices give it, for
// background jobs whose label names the session they work on.
type namedSession struct {
	id   string
	name chat.SessionName
}

// trackSession lets a quit notice keep the short ID of the one session a
// job names, should it have to shorten the job's label.
func trackSession(tracker client.CriticalOperationTracker, name chat.SessionName) client.CriticalOperationTracker {
	return tracker.WithSession(name.Title, name.Suffix)
}

// spawnTerminalDraftPersist is one revisioned owner write; the cache
// sequences and coalesces each session.
func spawnTerminalDraftPersist(
	clientID string,
	session namedSession,
	revision uint64,
	draft core.DetachedSessionDraft,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) *dashboardTask {
	sessionID, sessionName := session.id, session.name
	return spawnCriticalAsync(
		trackSession(tracker, sessionName),
		l10n.F("saving draft for %s", sessionName),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (struct{}, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (struct{}, error) {
				return unit(api.PersistTerminalDraft(ctx, clientID, sessionID, uint32(os.Getpid()), revision, draft))
			})
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateTerminalDraft{sessionID: sessionID, revision: revision, err: err}
		},
	)
}

func spawnReadReceiptPersist(
	clientID string,
	workspaceID string,
	session namedSession,
	through uint64,
	retryDelay time.Duration,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	sessionID, sessionName := session.id, session.name
	spawnCriticalAsync(
		trackSession(tracker, sessionName),
		l10n.F("saving read status for %s", sessionName),
		updates,
		saveAckTimeout,
		func(ctx context.Context) (uint64, error) {
			// Give projection persistence or a reconnect time to catch up.
			timer := time.NewTimer(retryDelay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (uint64, error) {
				return api.PersistReadReceipt(ctx, clientID, workspaceID, sessionID, through)
			})
		},
		func(persisted uint64, err error) dashboardIoUpdate {
			return dashboardIoUpdateReadReceipt{sessionID: sessionID, through: persisted, err: err}
		},
	)
}

func spawnClipboardRead(read func() (string, error), progress progressNotice, target tui.DashboardPasteTarget, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	if read == nil {
		read = chat.ReadText
	}
	return spawnIO(
		"read clipboard",
		updates,
		read,
		func(text string, err error) dashboardIoUpdate {
			return dashboardIoUpdateClipboardText{progressNotice: progress, target: target, text: text, err: err}
		},
	)
}

// spawnClipboardWrite writes copied text to the desktop clipboard off the
// render loop.
func spawnClipboardWrite(text string, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	return spawnIO(
		"write clipboard",
		updates,
		func() (struct{}, error) { return unit(chat.WriteText(text)) },
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateClipboardWritten{err: err}
		},
	)
}

// spawnOpenBrowser opens a URL off the render
// loop: the launcher can wait on the browser process.
func spawnOpenBrowser(url, operation, copied string, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	return spawnIO(
		operation,
		updates,
		func() (struct{}, error) { return unit(browser.OpenURL(url)) },
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateBrowserOpened{copied: copied, url: url, err: err}
		},
	)
}

func spawnCreateBundle(
	progress progressNotice,
	requestID uint64,
	sources []string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	spawnAsyncSave(
		&tracker,
		l10n.T("creating project"),
		updates,
		60*time.Second,
		func(ctx context.Context) (createdBundleUpdate, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (createdBundleUpdate, error) {
				created, notice, err := api.CreateProject(ctx, sources)
				if err != nil {
					return createdBundleUpdate{}, err
				}
				return createdBundleUpdate{notice: notice, bundle: created.Project.Bundle, bundleID: created.BundleID}, nil
			})
		},
		func(created createdBundleUpdate, err error) dashboardIoUpdate {
			return dashboardIoUpdateCreatedBundle{progressNotice: progress, requestID: requestID, created: created, err: err}
		},
	)
}

// createProjectWait is longer than the daemon's own limit on the work, so the
// daemon's answer arrives first.
const createProjectWait = 90 * time.Second

func spawnCreateProject(
	progress progressNotice,
	requestID uint64,
	request core.CreateProjectRequest,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	spawnAsyncSave(
		&tracker,
		l10n.T("creating project"),
		updates,
		createProjectWait,
		func(ctx context.Context) (core.CreatedProject, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (core.CreatedProject, error) {
				return api.CreateGithubProject(ctx, request)
			})
		},
		func(created core.CreatedProject, err error) dashboardIoUpdate {
			return createdProjectUpdate(progress, requestID, created, err)
		},
	)
}

// createdProjectUpdate is the daemon's answer to project request requestID as
// the dashboard takes it.
func createdProjectUpdate(progress progressNotice, requestID uint64, created core.CreatedProject, err error) dashboardIoUpdate {
	switch {
	case err != nil:
		return dashboardIoUpdateCreatedProject{progressNotice: progress, requestID: requestID, err: err}
	case created.Project != nil:
		return dashboardIoUpdateCreatedBundle{progressNotice: progress, requestID: requestID, created: createdBundleUpdate{
			bundle: created.Project.Project.Bundle, bundleID: created.Project.BundleID,
		}}
	case created.Directory != nil:
		return dashboardIoUpdateCreatedProject{progressNotice: progress, requestID: requestID, repository: created.Repository, directory: *created.Directory}
	}
	return dashboardIoUpdateCreatedProject{progressNotice: progress, requestID: requestID, err: errors.New("the created project names neither a project nor a directory")} //l10n:ignore internal invariant that never reaches a person
}

func spawnRemoveBundle(
	requestID uint64,
	bundleID string,
	updates *async.Unbounded[dashboardIoUpdate],
	tracker client.CriticalOperationTracker,
) {
	removed := bundleID
	spawnCriticalAsync(
		tracker,
		l10n.T("removing project"),
		updates,
		60*time.Second,
		func(ctx context.Context) (struct{}, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (struct{}, error) {
				return unit(api.RemoveProject(ctx, bundleID))
			})
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateRemovedBundle{requestID: requestID, bundleID: removed, err: err}
		},
	)
}

func spawnImportedSessionApply(
	imported dashboardImportSuccess,
	pending pendingDashboardImport,
	updates *async.Unbounded[dashboardIoUpdate],
) {
	// The import is saved: this only reads the record the resume wizard
	// opens on, and decides nothing about the import.
	spawnBoundedRead(
		"read imported session",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (importedDashboardSessionApply, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (importedDashboardSessionApply, error) {
				published, err := api.SessionRecordWithVerdict(ctx, imported.sessionID)
				if err != nil {
					return importedDashboardSessionApply{}, err
				}
				if published == nil {
					return importedDashboardSessionApply{}, l10n.Errorf("imported session disappeared")
				}
				bundle, ok := imported.controller.Config.Bundles[published.Record.BundleID]
				if !ok {
					return importedDashboardSessionApply{}, errors.New("import worker did not return its session bundle") //l10n:ignore internal invariant that never reaches a person
				}
				delete(imported.controller.Config.Bundles, published.Record.BundleID)
				return importedDashboardSessionApply{
					session: published.Record,
					verdict: published.Verdict,
					bundle:  bundle,
				}, nil
			})
		},
		func(applied importedDashboardSessionApply, err error) dashboardIoUpdate {
			// A failed read still names the session that was imported.
			applied.harness = imported.harness
			applied.unverifiedSources = imported.unverifiedSources
			applied.nativeSessionID = pending.nativeSessionID
			return dashboardIoUpdateImportedSessionApplied{applied: applied, err: err}
		},
	)
}

// spawnResumeCandidates loads the stopped sessions the resume dialog lists.
// The runtime feed carries only live sessions.
func spawnResumeCandidates(discoveryID uint64, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	return spawnBoundedRead(
		"load suspended sessions",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (client.ResumeCandidates, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (client.ResumeCandidates, error) {
				return api.ResumeCandidates(ctx)
			})
		},
		func(candidates client.ResumeCandidates, err error) dashboardIoUpdate {
			return dashboardIoUpdateResumeCandidates{discoveryID: discoveryID, candidates: candidates, err: err}
		},
	)
}

// spawnResumeRecord fetches the whole record of the session picked in the
// resume dialog.
func spawnResumeRecord(sessionID string, updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
	requested := sessionID
	return spawnBoundedRead(
		"load session to resume",
		updates,
		saveAckTimeout,
		func(ctx context.Context) (*client.SessionRecordWithVerdict, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (*client.SessionRecordWithVerdict, error) {
				return api.SessionRecordWithVerdict(ctx, requested)
			})
		},
		func(record *client.SessionRecordWithVerdict, err error) dashboardIoUpdate {
			return dashboardIoUpdateResumeRecord{sessionID: sessionID, record: record, err: err}
		},
	)
}

func spawnCheckpointArchiveSizeRefresh(
	generation uint64,
	targets map[string]string,
	updates *async.Unbounded[dashboardIoUpdate],
) {
	// Rust returns no handle, so nothing can wait on this job.
	spawnDetachedBlocking("spawnCheckpointArchiveSizeRefresh", func() struct{} {
		paths := maps.Clone(targets)
		sizes, err := machineRequest(new(atomic.Bool), func(ctx context.Context, api *client.HttpDaemonClient) (client.ArchiveSizes, error) {
			return api.CheckpointArchiveSizes(ctx, paths)
		})
		if err != nil {
			message := client.FailureText(err)
			sizes = make(client.ArchiveSizes, len(targets))
			for id := range targets {
				sizes[id] = client.DaemonErr[*uint64](message)
			}
		}
		report[dashboardIoUpdate](updates, dashboardIoUpdateCheckpointArchiveSizes{
			generation: generation,
			targets:    targets,
			sizes:      sizes,
		})
		return struct{}{}
	})
}

// goRecipeSave is the fast-start setup a new session saves before it
// registers: Rust's `Option<(PathBuf, GoRecipe, bool)>` argument of
// spawn_dashboard_create_session (directory, recipe, global).
type goRecipeSave struct {
	directory string
	recipe    core.GoRecipe
	global    bool
}

func dashboardCreateRequest(create tui.DashboardActionCreateSession) client.CreateSessionRequest {
	title := ""
	if create.ProfileID != "" {
		title = core.DefaultSessionTitle(create.ProjectDirectory, create.BundleID, create.ProfileID)
	}
	var (
		review   core.SessionReview
		provider core.QuotaProvider
	)
	if create.Review != nil {
		review = *create.Review
	}
	if create.Provider != nil {
		provider = *create.Provider
	}
	var providerOfProfile *string
	if create.ProviderOfProfile != "" {
		providerOfProfile = &create.ProviderOfProfile
	}
	return client.CreateSessionRequest{
		OracleChoice:          create.OracleChoice,
		RememberLaunchChoices: create.ProviderOfProfile == "",
		RememberContainerSize: create.RememberContainerSize,
		Review:                review,
		NoProjectMemory:       create.Carried.NoProjectMemory,
		NoGithubEvents:        create.Carried.NoGithubEvents,
		NoGithubCredentials:   create.Carried.NoGithubCredentials,
		NotificationsIgnored:  false,
		At:                    nil,
		Branch:                nil,
		Base:                  nil,
		NoLaterHistory:        false,
		Subagents:             create.Subagents,
		CreateManagedWorktree: create.CreateManagedWorktree,
		InitialPrompt:         nil,
		WorkspaceID:           create.WorkspaceID,
		ProfileID:             create.ProfileID,
		ProviderOfProfile:     providerOfProfile,
		Provider:              provider,
		BundleID:              create.BundleID,
		ProjectDirectory:      create.ProjectDirectory,
		DirectoryLaunch:       create.BundleID == "" && create.ProjectDirectory != nil,
		TargetTemplateID:      create.TargetTemplateID,
		AdditionalMounts:      create.AdditionalMounts,
		// Local changes are never part of isolated creation;
		// the compatibility field is intentionally ignored.
		ResourceAllocation:   create.ResourceAllocation,
		Title:                title,
		SessionTitleOverride: nil,

		ManagedWorktreeWhenAvailable: create.ManagedWorktreeWhenAvailable,
	}
}

// spawnDashboardCreateSession: registering a session and provisioning it
// are one job with two answers: the dashboard shows the session as soon as
// it exists, then follows the launch, so this stays separate from
// spawnLifecycleOperation. Only the registration holds dashboard exit: once
// the daemon has the record, the launch is the daemon's. goSave is nil when
// no fast-start setup is saved. notice is the launch's progress notice.
func spawnDashboardCreateSession(
	action tui.DashboardAction,
	goSave *goRecipeSave,
	notice chat.NoticeID,
	updates *async.Unbounded[dashboardIoUpdate],
	lifecycleUpdates *async.Unbounded[dashboardLifecycleUpdate],
	tracker client.CriticalOperationTracker,
) {
	cancelled := new(atomic.Bool)
	guard := tracker.BeginCancellable(l10n.T("creating session"), cancelled)
	// Rust returns no handle, so nothing can wait on this job.
	spawnDetachedBlocking("spawnDashboardCreateSession", func() struct{} {
		defer guard.Release()
		retryLaunch := action
		create, ok := action.(tui.DashboardActionCreateSession)
		if !ok {
			return struct{}{}
		}
		registered, err := func() (*registeredDashboardSession, error) {
			if goSave != nil {
				if err := core.GoPreferencesSaveRecipe(core.GoPreferencesPath(), goSave.directory, goSave.recipe, goSave.global); err != nil {
					return nil, l10n.Errorf("save fast-start setup; session has not been started: %w", err)
				}
			}
			// The new-session preflight reads configuration and runs git in
			// the environment that owns the project paths. A client in
			// another placement cannot do that itself.
			if create.ProjectDirectory == nil || create.BundleID == "" {
				repairs, err := blockOnResult(func(ctx context.Context) ([]core.LocalRemoteRepair, error) {
					return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) ([]core.LocalRemoteRepair, error) {
						return daemonClient.NewSessionRemoteRepairs(ctx, create.BundleID, create.TargetTemplateID, create.ProjectDirectory)
					})
				})
				if err != nil {
					return nil, err
				}
				if len(repairs) != 0 {
					report(updates, dashboardIoUpdate(dashboardIoUpdateCreateSession{update: dashboardCreateSessionUpdateRemoteRepair{
						notice:   notice,
						bundleID: create.BundleID,
						repairs:  repairs,
						retry:    action,
					}}))
					return nil, nil
				}
			}
			if cancelled.Load() {
				return nil, l10n.Errorf("operation cancelled")
			}
			registered, err := blockOnResult(func(ctx context.Context) (client.RegisteredSession, error) {
				return actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (client.RegisteredSession, error) {
					return daemonClient.StartCreateSession(ctx, dashboardCreateRequest(create))
				})
			})
			if err != nil {
				return nil, err
			}
			return &registeredDashboardSession{
				retryLaunch: retryLaunch,
				session:     registered.Session,
				cancelled:   cancelled,
			}, nil
		}()
		if err != nil {
			report[dashboardIoUpdate](updates, dashboardIoUpdateCreateSession{update: dashboardCreateSessionUpdateFailed{
				message:     client.FailureText(err),
				retryLaunch: retryLaunch,
				final:       client.IsFinalRefusal(err),
			}})
			return struct{}{}
		}
		if registered == nil {
			return struct{}{}
		}
		report[dashboardIoUpdate](updates, dashboardIoUpdateCreateSession{
			update: dashboardCreateSessionUpdateRegistered{registered: registered},
		})
		guard.Release()
		followDaemonCreation(registered, lifecycleUpdates)
		return struct{}{}
	})
}

// followDaemonCreation reports how a session the daemon has accepted
// finishes launching.
//
// The daemon owns the launch from registration on, and it continues after
// this terminal exits. Callers therefore release their exit guard before
// calling this, so quitting never waits for a launch or its rollback.
func followDaemonCreation(
	registered *registeredDashboardSession,
	lifecycleUpdates *async.Unbounded[dashboardLifecycleUpdate],
) {
	success, err := blockOnResult(func(ctx context.Context) (daemonfeed.LifecycleSuccess, error) {
		return awaitDaemonCreation(ctx, registered.session.ID, registered.cancelled)
	})
	report(lifecycleUpdates, launchEnded(registered, success, err))
}

// launchEnded is the lifecycle update that ends the launch registered with
// the create wait's answer: success, or err when the wait failed. Only an
// answer the daemon coded from the failed session's record says the launch
// failed; any other error (a lost daemon, a failed read, a session destroyed
// since) leaves its outcome unknown.
func launchEnded(registered *registeredDashboardSession, success daemonfeed.LifecycleSuccess, err error) dashboardLifecycleUpdate {
	update := dashboardLifecycleUpdate{sessionID: registered.session.ID, operation: registered.cancelled, launch: registered}
	if err == nil {
		update.success = success
		return update
	}
	var refusal client.DaemonRefusal
	if errors.As(err, &refusal) && refusal.Code == core.CreateRecordKeptCode {
		failure := dashboardLifecycleFailureFrom(err)
		update.failure = &failure
		return update
	}
	slog.Warn("could not learn how a launch ended", "session_id", registered.session.ID, "error", err.Error())
	update.failure = &dashboardLifecycleFailure{kind: dashboardLifecycleObservationUnavailable, message: err.Error()}
	return update
}

// awaitDaemonCreation waits for the daemon to finish creating a session,
// across daemon restarts.
//
// A daemon that stops mid-create does not fail it: the next daemon finishes
// it from its durable record, and any daemon answers `WaitCreateSession`
// from that record. A lost connection therefore means "ask again", never
// "failed". The wait is read-only, so repeating it is safe;
// `StartCreateSession` is never repeated. Each retry follows a lost
// connection and waits a quarter second, and the loop ends with the
// daemon's answer or the caller's cancellation.
func awaitDaemonCreation(ctx context.Context, sessionID string, cancelled *atomic.Bool) (daemonfeed.LifecycleSuccess, error) {
	return followCreateWait(ctx, sessionID, cancelled, func(ctx context.Context) error {
		_, err := actionDaemonRequest(ctx, ConnectOrStart, func(daemonClient *client.DaemonClient) (struct{}, error) {
			return unit(daemonClient.WaitCreateSession(ctx, sessionID))
		})
		return err
	})
}

// followCreateWaitRetryDelay is follow_create_wait's RETRY_DELAY: the pause
// after a lost connection before the wait is asked again.
const followCreateWaitRetryDelay = 250 * time.Millisecond

// followCreateWait is the loop of awaitDaemonCreation, with the way it
// reaches a daemon given, so a test can answer it from a fake daemon.
func followCreateWait(
	ctx context.Context,
	sessionID string,
	cancelled *atomic.Bool,
	wait func(ctx context.Context) error,
) (daemonfeed.LifecycleSuccess, error) {
	// Every wait below, including the connection and the backoff, is watched
	// beside this, so a cancel ends the follow promptly.
	watched, stop := core.ContextCancelledWhen(ctx, cancelled.Load)
	defer stop()
	for {
		// One attempt, with no reconnect inside the client: a daemon that
		// stops drops the connection, and this loop starts the next daemon
		// through `connect`.
		err := wait(watched)
		if err == nil {
			return daemonfeed.LifecycleSuccessCreated{}, nil
		}
		if watched.Err() != nil {
			if cancelled.Load() {
				return nil, l10n.Errorf("operation cancelled")
			}
			return nil, ctx.Err()
		}
		// Only a connection that dropped after the wait was sent means "ask
		// again". A refusal, a failure to connect or start a daemon (which
		// waits out a handoff before it fails) and a protocol mismatch are
		// real answers and end the follow with their own error.
		if !errors.As(err, new(client.DaemonTransportLost)) {
			return nil, err
		}
		slog.Info("lost the daemon while a session was being created; waiting again",
			"session_id", sessionID, "error", err.Error())
		timer := time.NewTimer(followCreateWaitRetryDelay)
		select {
		case <-timer.C:
		case <-watched.Done():
			timer.Stop()
			if cancelled.Load() {
				return nil, l10n.Errorf("operation cancelled")
			}
			return nil, ctx.Err()
		}
	}
}

// supervisedWikiTask keeps each read or follower behind its own join
// boundary. A panic becomes a visible failure without cancelling the
// sibling search; ending ctx still cancels its worker.
func supervisedWikiTask[T any](
	ctx context.Context,
	operation string,
	work func(ctx context.Context) (T, error),
) (T, error) {
	outcome := awaitTask(ctx, nil, work)
	if outcome.status == taskAborted {
		var zero T
		return zero, ctx.Err()
	}
	return blockingResult(operation, jobReads, outcome.value, outcome.err, outcome.joinErr)
}

// sleepOrDone waits for delay, or reports false when ctx ends first.
func sleepOrDone(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// spawnWikiSearch: calling the returned cancel (Rust: dropping the guard)
// cancels debounce and network waits.
func spawnWikiSearch(
	requestID uint64,
	query string,
	userOnly bool,
	mostRecent bool,
	tab client.WikiSearchTab,
	importable []client.WikiNativeKey,
	delay time.Duration,
	updates *async.Unbounded[dashboardIoUpdate],
) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	spawnDetached("spawnWikiSearch", func() struct{} {
		if !sleepOrDone(ctx, delay) {
			return struct{}{}
		}
		liveQuery := query
		live := core.Spawn(func() struct{} {
			result, err := supervisedWikiTask(ctx, "searching live session conversations", func(ctx context.Context) (client.SessionTextSearchPage, error) {
				if strings.TrimSpace(liveQuery) == "" {
					return client.SessionTextSearchPage{}, nil
				}
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (client.SessionTextSearchPage, error) {
					return api.SessionTextSearch(ctx, liveQuery, userOnly)
				})
			})
			if ctx.Err() != nil {
				return struct{}{}
			}
			report[dashboardIoUpdate](updates, dashboardIoUpdateResumeTextMatches{
				requestID: requestID,
				page:      result,
				err:       err,
			})
			return struct{}{}
		})
		if strings.TrimSpace(query) == "" || tab != "" {
			var scope *client.WikiSearchScope
			if tab != "" {
				scope = &client.WikiSearchScope{Tab: tab, Recent: mostRecent}
				if tab == client.WikiSearchTabImport || tab == client.WikiSearchTabArchived {
					scope.Importable = importable
				}
			}
			result, err := supervisedWikiTask(ctx, "searching the session archive", func(ctx context.Context) (client.WikiSearchPage, error) {
				return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (client.WikiSearchPage, error) {
					return api.WikiSearch(ctx, query, wikiSearchLimit, userOnly, scope)
				})
			})
			if ctx.Err() == nil {
				report[dashboardIoUpdate](updates, dashboardIoUpdateWikiRows{
					requestID: requestID,
					page:      result,
					err:       err,
				})
			}
		}
		// The supervisor of the live branch never panics: its job reports
		// its own failure.
		<-live.Done()
		return struct{}{}
	})
	return cancel
}

func spawnWikiSync(dialog bool, episode uint64, updates *async.Unbounded[dashboardIoUpdate]) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	spawnDetached("spawnWikiSync", func() struct{} {
		answers := updates
		_, err := supervisedWikiTask(ctx, "syncing the session index", func(ctx context.Context) (struct{}, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (struct{}, error) {
				return unit(followWikiSync(ctx, api, func(status client.WikiSyncStatus) {
					if ctx.Err() != nil {
						return
					}
					report[dashboardIoUpdate](answers, dashboardIoUpdateWikiSync{
						dialog:  dialog,
						episode: episode,
						status:  status,
					})
				}))
			})
		})
		if ctx.Err() != nil {
			return struct{}{}
		}
		if err != nil {
			report[dashboardIoUpdate](updates, dashboardIoUpdateWikiSync{
				dialog:  dialog,
				episode: episode,
				err:     err,
			})
		}
		return struct{}{}
	})
	return cancel
}

// followWikiSync: one episode belongs to the daemon that accepted its
// request.
func followWikiSync(
	ctx context.Context,
	api *client.HttpDaemonClient,
	answer func(client.WikiSyncStatus),
) error {
	status, err := api.WikiSyncRequest(ctx)
	if err != nil {
		return err
	}
	if status.Target == nil {
		return errors.New("sync request returned no target") //l10n:ignore internal invariant that never reaches a person
	}
	target := *status.Target
	for {
		current := target
		status.Target = &current
		answer(status)
		if status.Finished >= target {
			return nil
		}
		next, err := api.WikiSyncWatch(ctx, status.Epoch, status.Version)
		if err != nil {
			return err
		}
		if next.Epoch != status.Epoch {
			return l10n.Errorf("session index daemon changed; reopen to sync again")
		}
		status = next
	}
}

// spawnSessionsTextSearch searches the conversations of the live sessions
// for the Sessions filter's text, after the typing pause.
//
// The wait and the daemon call are in a task, so the render loop never
// waits on the index. A task whose request id is no longer the newest when
// it wakes stops without asking the daemon, and the dashboard drops an
// answer that names an older request.
func spawnSessionsTextSearch(requestID uint64, query string, updates *async.Unbounded[dashboardIoUpdate]) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	spawnDetached("spawnSessionsTextSearch", func() struct{} {
		if !sleepOrDone(ctx, wikiSearchDebounce) {
			return struct{}{}
		}
		result, err := supervisedWikiTask(ctx, "searching session conversations", func(ctx context.Context) (client.SessionTextSearchPage, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (client.SessionTextSearchPage, error) {
				return api.SessionTextSearch(ctx, query, false)
			})
		})
		if ctx.Err() != nil {
			return struct{}{}
		}
		report[dashboardIoUpdate](updates, dashboardIoUpdateSessionTextMatches{
			requestID: requestID,
			page:      result,
			err:       err,
		})
		return struct{}{}
	})
	return cancel
}

// wikiSearchDebounce is how long the dialog waits after a keystroke before
// asking the index.
const wikiSearchDebounce = 250 * time.Millisecond

// wikiSearchLimit is how many archived sessions one search asks for.
const wikiSearchLimit = 50

// wikiBriefChars is how much of an archived transcript the preview pane
// asks for. It is a few lines tall, so a whole briefing would be wasted
// work.
const wikiBriefChars = 4_000

func spawnWikiBrief(wikiID string, updates *async.Unbounded[dashboardIoUpdate]) {
	spawnDetached("spawnWikiBrief", func() struct{} {
		ctx := context.Background()
		brief, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (string, error) {
			brief, err := api.WikiBrief(ctx, wikiID, wikiBriefChars)
			if err != nil {
				return "", err
			}
			if brief == nil {
				return "", l10n.Errorf("no indexed session %s", wikiID)
			}
			return *brief, nil
		})
		report[dashboardIoUpdate](updates, dashboardIoUpdateWikiBrief{
			wikiID: wikiID,
			brief:  brief,
			err:    err,
		})
		return struct{}{}
	})
}

// wikiHitsContext is how many messages of context the hit preview asks for
// on each side of a matching message: enough to see what the match
// answered.
const wikiHitsContext = 1

// wikiHitsChars is how much of one message the hit preview asks for. The
// pane is scrollable but hit-centred, so a long message is shown around its
// match.
const wikiHitsChars = 2_000

func spawnWikiHits(wikiID string, query string, userOnly bool, updates *async.Unbounded[dashboardIoUpdate]) {
	spawnDetached("spawnWikiHits", func() struct{} {
		ctx := context.Background()
		hits, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (*client.WikiHitTranscript, error) {
			return api.WikiHits(ctx, wikiID, query, wikiHitsContext, wikiHitsChars, userOnly)
		})
		report[dashboardIoUpdate](updates, dashboardIoUpdateWikiHits{
			wikiID:   wikiID,
			query:    query,
			userOnly: userOnly,
			hits:     hits,
			err:      err,
		})
		return struct{}{}
	})
}

// spawnDashboardRestoreSession starts a session from an archived transcript
// and follows it through creation the same way a new session is followed.
func spawnDashboardRestoreSession(
	request client.WikiRestoreRequest,
	retryLaunch tui.DashboardAction,
	updates *async.Unbounded[dashboardIoUpdate],
	lifecycleUpdates *async.Unbounded[dashboardLifecycleUpdate],
	tracker client.CriticalOperationTracker,
) {
	cancelled := new(atomic.Bool)
	guard := tracker.BeginCancellable(l10n.T("restoring archived session"), cancelled)
	// Rust returns no handle, so nothing can wait on this job.
	spawnDetachedBlocking("spawnDashboardRestoreSession", func() struct{} {
		defer guard.Release()
		registered, err := blockOnResult(func(ctx context.Context) (client.RegisteredSession, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (client.RegisteredSession, error) {
				return api.WikiRestore(ctx, request)
			})
		})
		if err != nil {
			report[dashboardIoUpdate](updates, dashboardIoUpdateCreateSession{update: dashboardCreateSessionUpdateFailed{
				message:     client.FailureText(err),
				retryLaunch: retryLaunch,
				final:       client.IsFinalRefusal(err),
			}})
			return struct{}{}
		}
		restored := &registeredDashboardSession{
			retryLaunch: retryLaunch,
			session:     registered.Session,
			cancelled:   cancelled,
		}
		report[dashboardIoUpdate](updates, dashboardIoUpdateCreateSession{
			update: dashboardCreateSessionUpdateRegistered{registered: restored},
		})
		guard.Release()
		followDaemonCreation(restored, lifecycleUpdates)
		return struct{}{}
	})
}

// machineRequest: each disposable read owns a connection. Superseding the
// input closes that connection, allowing the daemon to stop its executor
// and reap its children.
func machineRequest[T any](
	cancelled *atomic.Bool,
	send func(ctx context.Context, http *client.HttpDaemonClient) (T, error),
) (T, error) {
	return blockOnResult(func(ctx context.Context) (T, error) {
		return cancellableRequest(ctx, cancelled, func(ctx context.Context) (T, error) {
			return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (T, error) {
				return send(ctx, api)
			})
		})
	})
}

// cancellableRequest runs request under a context that ends once cancelled
// is set. Only a request that context ended is reported as cancelled: a
// reply or another failure that arrives as the flag is set keeps its own
// error, so a save it leaves unconfirmed is still logged as one.
func cancellableRequest[T any](ctx context.Context, cancelled *atomic.Bool, request func(ctx context.Context) (T, error)) (T, error) {
	requestCtx, stop := core.ContextCancelledWhen(ctx, cancelled.Load)
	defer stop()
	value, err := request(requestCtx)
	if errors.Is(err, context.Canceled) {
		var zero T
		return zero, core.OperationCancelled(l10n.T("machine request cancelled"))
	}
	return value, err
}

// The draw loop only raises the desired frontier. One writer drains it,
// coalescing all draws that arrive during a save.
func (c *dashboardContext) acknowledgeActivity(through uint64) bool {
	r := &c.activityRead
	if through <= r.saved {
		return false
	}
	r.desired = max(r.desired, through)
	if r.failures == 0 {
		c.dashboard.SetActivityReadPending(r.desired)
	}
	if r.inFlight != nil {
		return r.failures == 0
	}
	sent := r.desired
	r.inFlight = &sent
	delay := time.Duration(0)
	if r.failures > 0 {
		delay = 250 * time.Millisecond << min(r.failures-1, 6)
	}
	incarnation := c.dashboard.ActivityIncarnation()
	c.activityReadTask = spawnCriticalAsync(c.criticalOperations, l10n.F("saving read status for %s", l10n.T("Activity")), c.dashboardIoTx, saveAckTimeout+delay, func(ctx context.Context) (uint64, error) {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(delay):
			}
		}
		return actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (uint64, error) {
			result, err := api.MarkActivityRead(ctx, sent, incarnation)
			return result.ReadThroughSeq, err
		})
	}, func(saved uint64, err error) dashboardIoUpdate {
		return dashboardIoUpdateActivityRead{sent: &sent, through: saved, err: err}
	})
	return true
}

func (c *dashboardContext) finishActivityRead(update dashboardIoUpdateActivityRead) {
	r := &c.activityRead
	if update.sent != r.inFlight {
		return
	}
	c.activityReadTask = nil
	r.inFlight = nil
	if update.err != nil {
		if r.failures == 0 {
			c.dashboard.SetNotice(l10n.F("Could not save read status for %s: %s", l10n.T("Activity"), client.FailureText(update.err)))
		}
		r.failures = min(r.failures+1, 7)
		c.dashboard.SetActivityReadPending(r.saved)
	} else {
		r.failures = 0
		r.saved = update.through
		c.dashboard.SetActivityReadPending(r.saved)
	}
	if c.shutdownRequestedAt == nil && r.desired > r.saved {
		c.acknowledgeActivity(r.desired)
	}
}

func (c *dashboardContext) loadDecisionImages() {
	if c.shutdownRequestedAt != nil {
		return
	}
	for _, req := range c.dashboard.TakeDecisionImageRequests() {
		spawnAsyncIO("load decision image", c.dashboardIoTx, func(context.Context) (image.Image, error) {
			return actionHTTPRequest(req.Context, client.ConnectExisting, func(api *client.HttpDaemonClient) (image.Image, error) {
				return req.Load(api)
			})
		}, func(pixels image.Image, err error) dashboardIoUpdate { return dashboardIoUpdateImage{req, pixels, err} })
	}
}
