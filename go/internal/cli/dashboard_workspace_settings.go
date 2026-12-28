// Port of mj-cli/src/dashboard/workspace_settings.rs.
//
// Ordered background saves of dashboard settings.
//
// The dashboard persists workspace support-pane sizes, conversation layouts,
// and the shared sidebar size. They need the same behaviour, so the
// coordinator is generic over the stored value and carries a short setting
// name for its notices.

package cli

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const workspaceSettingsFlushTimeout = 5 * time.Second

const (
	workspaceSettingsPaneSizes = "workspace pane sizes"
	workspaceSettingsLayout    = "workspace layout"
)

// settingSnapshot is one publication to the save task. Its maps are cloned
// from the coordinator's when published and never edited afterwards.
type settingSnapshot[T any] struct {
	requested map[string]T
	baseline  map[string]T
}

// workspaceSettingSaveError is a failed save of one workspace's setting.
// It reads as the save's error, so the log keeps the HTTP status, and names
// the workspace for finishShutdownSave's report.
type workspaceSettingSaveError struct {
	workspaceID string
	err         error
}

func (e *workspaceSettingSaveError) Error() string { return e.err.Error() }

func (e *workspaceSettingSaveError) Unwrap() error { return e.err }

// workspaceSettingPersistence saves the latest requested value of each
// workspace in order, one save at a time.
//
// Rust takes T's Clone, Default and PartialEq from its bounds; Go cannot
// copy, compare or default every T (ConversationLayout holds maps and a
// tree), so the constructor is given clone, zero and equal.
type workspaceSettingPersistence[T any] struct {
	settingName l10n.Text
	requested   map[string]T
	baseline    map[string]T
	// sender is the watch sender; nil once finish dropped it.
	sender *async.WatchSender[settingSnapshot[T]]
	task   *core.JoinHandle[error]
	// abort ends the save task's context (JoinHandle::abort on Drop).
	abort context.CancelFunc
	// failure is what the last save returned, HTTP status included, for
	// finish to return; nil once it was taken.
	failure error
	notices chat.Notices
	clone   func(T) T
	zero    func() T
	equal   func(a, b T) bool
}

// connectExistingHTTP is Rust's
// `crate::daemon::connect_existing().await?.http().await?`: an HTTP client
// of the running daemon, never starting one.
func connectExistingHTTP(ctx context.Context) (*client.HttpDaemonClient, error) {
	daemon, err := client.ConnectExisting(ctx)
	if err != nil {
		return nil, err
	}
	defer daemon.Close()
	return daemon.HTTP(ctx)
}

// copyByValue is Clone for a Copy type.
func copyByValue[T any](value T) T { return value }

// startSidebarSizePersistence is Rust's
// `WorkspaceSettingPersistence::<PaneSize>::start_sidebar_size`.
func startSidebarSizePersistence(initial core.PaneSize, notices chat.Notices) *workspaceSettingPersistence[core.PaneSize] {
	return newWorkspaceSettingPersistence(
		"sidebar size",
		false,
		map[string]core.PaneSize{"global": initial},
		notices,
		copyByValue[core.PaneSize],
		func() core.PaneSize { return core.PaneSizeStandard },
		func(a, b core.PaneSize) bool { return a == b },
		func(ctx context.Context, _ string, size core.PaneSize) error {
			api, err := connectExistingHTTP(ctx)
			if err != nil {
				return err
			}
			return api.SaveSidebarSize(ctx, size)
		},
	)
}

// startPaneSizesPersistence is Rust's
// `WorkspaceSettingPersistence::<PaneSizes>::start_pane_sizes`.
func startPaneSizesPersistence(initial map[string]core.PaneSizes, notices chat.Notices) *workspaceSettingPersistence[core.PaneSizes] {
	return newWorkspaceSettingPersistence(
		workspaceSettingsPaneSizes,
		true,
		initial,
		notices,
		copyByValue[core.PaneSizes],
		core.NewPaneSizes,
		func(a, b core.PaneSizes) bool { return a == b },
		func(ctx context.Context, workspaceID string, sizes core.PaneSizes) error {
			api, err := connectExistingHTTP(ctx)
			if err != nil {
				return err
			}
			return api.SaveWorkspacePaneSizes(ctx, workspaceID, sizes)
		},
	)
}

// startLayoutsPersistence is Rust's
// `WorkspaceSettingPersistence::<ConversationLayout>::start_layouts`.
func startLayoutsPersistence(initial map[string]core.ConversationLayout, notices chat.Notices) *workspaceSettingPersistence[core.ConversationLayout] {
	return newWorkspaceSettingPersistence(
		workspaceSettingsLayout,
		true,
		initial,
		notices,
		cloneConversationLayout,
		core.NewConversationLayout,
		conversationLayoutsEqual,
		func(ctx context.Context, workspaceID string, layout core.ConversationLayout) error {
			api, err := connectExistingHTTP(ctx)
			if err != nil {
				return err
			}
			return api.SaveWorkspaceLayout(ctx, workspaceID, layout)
		},
	)
}

// cloneSettingMap is a BTreeMap clone: a map sharing no value with source.
func cloneSettingMap[T any](source map[string]T, clone func(T) T) map[string]T {
	copied := make(map[string]T, len(source))
	for id, value := range source {
		copied[id] = clone(value)
	}
	return copied
}

// newWorkspaceSettingPersistence is Rust's `with_save`: it starts the one
// save task, which calls save for each workspace whose latest requested
// value differs from what was last saved, or whose last save failed. save
// runs under the task's context, which ends when the task is aborted, so a
// stalled save is dropped as Rust drops its future. perWorkspace says
// whether the keys are workspaces, so a failure at exit names its
// workspace; the sidebar size has one shared key.
func newWorkspaceSettingPersistence[T any](
	settingName l10n.Text,
	perWorkspace bool,
	initial map[string]T,
	notices chat.Notices,
	clone func(T) T,
	zero func() T,
	equal func(a, b T) bool,
	save func(ctx context.Context, workspaceID string, value T) error,
) *workspaceSettingPersistence[T] {
	initialSnapshot := settingSnapshot[T]{
		requested: cloneSettingMap(initial, clone),
		baseline:  cloneSettingMap(initial, clone),
	}
	sender, receiver := async.NewWatch(settingSnapshot[T]{
		requested: cloneSettingMap(initial, clone),
		baseline:  cloneSettingMap(initial, clone),
	})
	reports := notices
	ctx, abort := context.WithCancel(context.Background())
	task := core.Spawn(func() error {
		defer abort()
		// Dropping the receiver is what makes a later publish fail.
		defer receiver.Close()
		persisted := map[string]T{}
		failures := map[string]error{}
		// The initial snapshot is the database baseline. Newly remembered
		// workspaces add their own baseline before their first update.
		for receiver.Changed(ctx) == nil {
			snapshot := receiver.BorrowAndUpdate()
			// A deleted workspace must not keep an old failed save alive
			// until shutdown. The latest snapshot is authoritative for both
			// retry and final-error reporting.
			maps.DeleteFunc(persisted, func(id string, _ T) bool {
				_, kept := snapshot.requested[id]
				return !kept
			})
			maps.DeleteFunc(failures, func(id string, _ error) bool {
				_, kept := snapshot.requested[id]
				return !kept
			})
			for _, workspaceID := range slices.Sorted(maps.Keys(snapshot.requested)) {
				value := snapshot.requested[workspaceID]
				previous, known := persisted[workspaceID]
				if !known {
					baseline, ok := snapshot.baseline[workspaceID]
					if !ok {
						baseline = zero()
					}
					previous = clone(baseline)
					persisted[workspaceID] = previous
				}
				_, retrying := failures[workspaceID]
				if equal(previous, value) && !retrying {
					continue
				}
				err := save(ctx, workspaceID, clone(value))
				if ctx.Err() != nil {
					// Aborted: the save future is dropped before it reports
					// anything.
					return nil
				}
				if err == nil {
					persisted[workspaceID] = clone(value)
					delete(failures, workspaceID)
					continue
				}
				// The workspace may have been deleted while the save was in
				// flight. Do not report that expected failure or make
				// shutdown fail in that case. The log keeps the HTTP status;
				// the notice reads a refusal in the daemon's words.
				if _, present := receiver.Borrow().requested[workspaceID]; present {
					slog.Warn("workspace setting save failed", "setting", string(settingName), "workspace_id", workspaceID, "error", err)
					reports.SetFailure(l10n.F("Could not save %s for %s: %v", settingName.T(), workspaceID, client.FailureText(err)))
					failures[workspaceID] = err
				} else {
					delete(failures, workspaceID)
				}
			}
		}
		if len(failures) == 0 {
			return nil
		}
		// Rust's into_values().next(): the failure of the first workspace,
		// as the save returned it. It was reported above; the caller words
		// it for the person.
		workspaceID := slices.Sorted(maps.Keys(failures))[0]
		if !perWorkspace {
			return failures[workspaceID]
		}
		return &workspaceSettingSaveError{workspaceID: workspaceID, err: failures[workspaceID]}
	})
	return &workspaceSettingPersistence[T]{
		settingName: settingName,
		requested:   initialSnapshot.requested,
		baseline:    initialSnapshot.baseline,
		sender:      sender,
		task:        task,
		abort:       abort,
		notices:     notices,
		clone:       clone,
		zero:        zero,
		equal:       equal,
	}
}

// remember adds a layout loaded for a workspace without treating it as a
// user mutation. A duplicate remember is deliberately ignored so a late load
// cannot reset a layout the user already changed.
func (w *workspaceSettingPersistence[T]) remember(workspaceID string, value T) {
	if _, ok := w.requested[workspaceID]; ok {
		return
	}
	w.requested[workspaceID] = w.clone(value)
	w.baseline[workspaceID] = value
	w.publish()
}

func (w *workspaceSettingPersistence[T]) forget(workspaceID string) {
	_, requestedRemoved := w.requested[workspaceID]
	_, baselineRemoved := w.baseline[workspaceID]
	delete(w.requested, workspaceID)
	delete(w.baseline, workspaceID)
	if requestedRemoved || baselineRemoved {
		w.publish()
	}
}

func (w *workspaceSettingPersistence[T]) update(workspaceID string, value T) {
	if current, ok := w.requested[workspaceID]; ok && w.equal(current, value) {
		return
	}
	// Callers normally remember a lazy-loaded workspace first. A default
	// baseline keeps an unexpected early update deterministic and lets the
	// first non-default choice be persisted rather than discarded.
	if _, ok := w.baseline[workspaceID]; !ok {
		w.baseline[workspaceID] = w.zero()
	}
	w.requested[workspaceID] = w.clone(value)
	w.publish()
}

// publish sends the current snapshot to the save task, or reports that the
// task has stopped.
func (w *workspaceSettingPersistence[T]) publish() {
	if w.sender == nil {
		return
	}
	snapshot := settingSnapshot[T]{
		requested: cloneSettingMap(w.requested, w.clone),
		baseline:  cloneSettingMap(w.baseline, w.clone),
	}
	if w.sender.Send(snapshot) != nil {
		w.notices.SetFailure(l10n.F("Could not save %s: background saver stopped", w.settingName.T()))
	}
}

func (w *workspaceSettingPersistence[T]) isRunning() bool {
	return w.task != nil
}

// wait supervises the save task: it returns once the task ended (after a
// panic, reported to the notices, or a failed final save, which the task
// reported) or ctx ended, and blocks until ctx ends when no task runs.
// Ending early leaves the task for a later wait, as dropping Rust's wait
// future does.
func (w *workspaceSettingPersistence[T]) wait(ctx context.Context) {
	task := w.task
	if task == nil {
		<-ctx.Done()
		return
	}
	// A finished task wins over an ended context.
	select {
	case <-task.Done():
	default:
		select {
		case <-task.Done():
		case <-ctx.Done():
			return
		}
	}
	result, joinErr := task.Join(context.Background())
	if joinErr != nil {
		// The task logged its panic; the notice names the setting, and
		// finish returns the bare cause for its caller to word.
		w.notices.SetFailure(l10n.Errorf("%s save task failed: %w", w.settingName.T(), joinErr).Error())
		result = joinErr
	}
	w.task = nil
	w.failure = result
}

// finish is called after handing back the terminal. Retry unsuccessful
// latest choices, drain every workspace's pending change, and bound the
// flush by workspaceSettingsFlushTimeout. Its error is the cause alone,
// without the setting's name: finishShutdownSave words the sentence.
func (w *workspaceSettingPersistence[T]) finish() error {
	// Rust's finish consumes self, so every exit drops it, which aborts a
	// save task still running.
	defer w.drop()
	if sender := w.sender; sender != nil {
		w.sender = nil
		sender.SendReplace(settingSnapshot[T]{requested: w.requested, baseline: w.baseline})
		w.requested, w.baseline = nil, nil
		sender.Close()
	}
	if w.isRunning() {
		ctx, cancel := context.WithTimeout(context.Background(), workspaceSettingsFlushTimeout)
		defer cancel()
		w.wait(ctx)
		if w.isRunning() {
			return l10n.Errorf(
				"timed out after %d seconds; the latest choice may not have been saved",
				int(workspaceSettingsFlushTimeout/time.Second))
		}
	}
	failure := w.failure
	w.failure = nil
	return failure
}

// drop is Rust's Drop: abort a save task still running.
func (w *workspaceSettingPersistence[T]) drop() {
	if w.task != nil && w.abort != nil {
		w.abort()
	}
}
