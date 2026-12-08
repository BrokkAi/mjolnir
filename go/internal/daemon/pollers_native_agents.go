// Port of mj-daemon/src/pollers/native_agents.rs.

// Native transcript loading never delays the shared runtime subscription.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// RuntimeFeedHealth is what failed in the last runtime feed refresh and
// native agent load.
type RuntimeFeedHealth struct {
	RefreshError *string
	NativeError  *string
}

// Error is the refresh error, else the native agent error.
func (h RuntimeFeedHealth) Error() *string {
	if h.RefreshError != nil {
		return h.RefreshError
	}
	return h.NativeError
}

// nativeAgentReaders is how many native agents are read at once (Rust's
// `while self.tasks.len() < 4`): independent reads overlap without flooding
// SQLite.
const nativeAgentReaders = 4

// nativeAgentFailure is a failed read: the summary it was for and what went
// wrong (Rust's `(NativeAgentSummary, String)`).
type nativeAgentFailure struct {
	summary core.NativeAgentSummary
	message string
}

// nativeAgentRead is what one reader task reports: the agent, the summary it
// read for, and the view or the error (Rust's tuple).
type nativeAgentRead struct {
	id        string
	requested core.NativeAgentSummary
	result    sessionruntime.Result[core.NativeAgentView]
}

// nativeAgentLoader keeps one view per native agent the daemon published a
// summary for, reading a view again only when its summary moved. The zero
// value is Rust's Default. One goroutine owns it, the one that calls its
// methods.
type nativeAgentLoader struct {
	desired  core.SnapshotMap[string, core.NativeAgentSummary]
	views    core.SnapshotMap[string, core.NativeAgentView]
	failures map[string]nativeAgentFailure
	// retry, active and pendingField are sets of agent ids; Rust iterates
	// them in key order, so Go does too.
	retry        map[string]struct{}
	active       map[string]struct{}
	pendingField map[string]struct{}
	// tasks is nil until the first read starts. A panicking reader replaces
	// it, as Rust replaces its JoinSet.
	tasks *nativeAgentTasks
}

// nativeAgentCompletion is one reader finishing: what it read, or the panic
// that ended it.
type nativeAgentCompletion struct {
	read     nativeAgentRead
	panicked error
}

// nativeAgentTasks is the reads in flight (Rust's JoinSet). Its results queue
// has a readiness channel, so the poller waits for a finished read in the
// same select as its other sources. Dropping the set aborts what is left:
// the reads see their context end, and what they report later is never read.
type nativeAgentTasks struct {
	ctx     context.Context
	cancel  context.CancelFunc
	running int
	results *core.Unbounded[nativeAgentCompletion]
}

func newNativeAgentTasks() *nativeAgentTasks {
	ctx, cancel := context.WithCancel(context.Background())
	return &nativeAgentTasks{ctx: ctx, cancel: cancel, results: core.NewUnbounded[nativeAgentCompletion]()}
}

// spawn starts one read on its own goroutine; a panic in it is reported as the
// read's completion instead of ending the process.
func (t *nativeAgentTasks) spawn(work func(ctx context.Context) nativeAgentRead) {
	t.running++
	go func() {
		var completion nativeAgentCompletion
		defer func() {
			if recovered := recover(); recovered != nil {
				completion = nativeAgentCompletion{panicked: fmt.Errorf("task panicked: %v", recovered)}
			}
			_ = t.results.Send(completion)
		}()
		completion.read = work(t.ctx)
	}()
}

// join waits for the next read to finish; false when ctx ended first.
func (t *nativeAgentTasks) join(ctx context.Context) (nativeAgentCompletion, bool) {
	completion, ok := t.results.Recv(ctx)
	if ok {
		t.running--
	}
	return completion, ok
}

// tryJoin is join without waiting.
func (t *nativeAgentTasks) tryJoin() (nativeAgentCompletion, bool) {
	completion, ok, _ := t.results.TryRecv()
	if ok {
		t.running--
	}
	return completion, ok
}

func (n *nativeAgentLoader) taskSet() *nativeAgentTasks {
	if n.tasks == nil {
		n.tasks = newNativeAgentTasks()
	}
	return n.tasks
}

// Close aborts the reads still running, as dropping the loader does in Rust.
func (n *nativeAgentLoader) Close() {
	if n.tasks != nil {
		n.tasks.cancel()
		n.tasks = nil
	}
}

// ensure makes the sets of a zero loader usable.
func (n *nativeAgentLoader) ensure() {
	if n.failures == nil {
		n.failures = map[string]nativeAgentFailure{}
	}
	if n.retry == nil {
		n.retry = map[string]struct{}{}
	}
	if n.active == nil {
		n.active = map[string]struct{}{}
	}
	if n.pendingField == nil {
		n.pendingField = map[string]struct{}{}
	}
}

func (n *nativeAgentLoader) UpdateSnapshot(summaries core.SnapshotMap[string, core.NativeAgentSummary]) {
	n.ensure()
	for id, summary := range n.desired.Changes(summaries, deepEqualValues[core.NativeAgentSummary]) {
		view := n.views.GetShared(id)
		if summary != nil && (view == nil || !summary.IsSatisfiedBy(view)) {
			n.pendingField[id] = struct{}{}
		} else {
			delete(n.pendingField, id)
		}
		if summary == nil || (view != nil && summary.GenerationOrdinal != view.GenerationOrdinal) {
			n.views.Remove(id)
		}
		delete(n.failures, id)
	}
	n.desired = summaries
	// A subsequent successful poll gives transient read failures another try.
	for id, failure := range n.failures {
		desired := n.desired.GetShared(id)
		if desired == nil || !deepEqualValues(desired, &failure.summary) {
			delete(n.failures, id)
		}
	}
	n.retry = map[string]struct{}{}
	for id := range n.failures {
		n.retry[id] = struct{}{}
	}
}

// views is the views read so far (Rust's `#[cfg(test)] views`).
func (n *nativeAgentLoader) viewList() []core.NativeAgentView {
	var views []core.NativeAgentView
	for _, view := range n.views.All() {
		views = append(views, *view)
	}
	return views
}

func (n *nativeAgentLoader) ViewsSnapshot() core.SnapshotMap[string, core.NativeAgentView] {
	return n.views
}

// Error is the first failure's message in key order.
func (n *nativeAgentLoader) Error() (string, bool) {
	if len(n.failures) == 0 {
		return "", false
	}
	first := slices.Min(slices.Collect(maps.Keys(n.failures)))
	return n.failures[first].message, true
}

func (n *nativeAgentLoader) pending() (string, core.NativeAgentSummary, bool) {
	for _, id := range slices.Sorted(maps.Keys(n.pendingField)) {
		summary := n.desired.GetShared(id)
		if summary == nil {
			continue
		}
		if _, active := n.active[id]; active {
			continue
		}
		_, failed := n.failures[id]
		if _, retrying := n.retry[id]; failed && !retrying {
			continue
		}
		if view := n.views.GetShared(id); view != nil && summary.IsSatisfiedBy(view) {
			continue
		}
		return id, *summary, true
	}
	return "", core.NativeAgentSummary{}, false
}

func (n *nativeAgentLoader) HasWork() bool {
	if n.tasks != nil && n.tasks.running > 0 {
		return true
	}
	_, _, ok := n.pending()
	return ok
}

func (n *nativeAgentLoader) Next(ctx context.Context) {
	n.nextWith(ctx, loadNativeProjection)
}

// nextWith starts reads for pending agents, up to the limit, and settles the
// first one to finish. It is cancel-safe: when ctx ends first, the reads it
// started keep running and are settled by a later call.
func (n *nativeAgentLoader) nextWith(ctx context.Context, load func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error)) {
	n.startReads(load)
	if completion, ok := n.tasks.join(ctx); ok {
		n.settle(completion)
	}
}

// Ready is closed once a read has finished and waits to be settled. A
// control loop that selects over several sources waits on it, then calls
// Settle.
func (n *nativeAgentLoader) Ready() <-chan struct{} {
	return n.taskSet().results.Ready()
}

// StartReads starts the reads of pending agents, up to the limit.
func (n *nativeAgentLoader) StartReads() {
	n.startReads(loadNativeProjection)
}

// Settle takes the finished read Ready announced, if one still waits.
func (n *nativeAgentLoader) Settle() {
	if completion, ok := n.taskSet().tryJoin(); ok {
		n.settle(completion)
	}
}

func (n *nativeAgentLoader) startReads(load func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error)) {
	n.ensure()
	tasks := n.taskSet()
	for tasks.running < nativeAgentReaders {
		id, summary, ok := n.pending()
		if !ok {
			break
		}
		n.active[id] = struct{}{}
		delete(n.retry, id)
		// The read does not belong to the caller's ctx: the loader owns it
		// until it is settled or the loader is closed.
		tasks.spawn(func(taskCtx context.Context) nativeAgentRead {
			view, err := load(taskCtx, summary)
			return nativeAgentRead{id: id, requested: summary, result: sessionruntime.Result[core.NativeAgentView]{Value: view, Err: err}}
		})
	}
}

// settle folds one finished read into the loader.
func (n *nativeAgentLoader) settle(completed nativeAgentCompletion) {
	if completed.panicked != nil {
		// A panic is reported for every affected read and retried on the next poll.
		slog.Warn("native projection task failed", "error", completed.panicked)
		n.Close()
		active := n.active
		n.active = map[string]struct{}{}
		for id := range active {
			if summary := n.desired.GetShared(id); summary != nil {
				n.failures[id] = nativeAgentFailure{
					summary: *summary,
					message: fmt.Sprintf("Native agent reader failed: %s", completed.panicked),
				}
			}
		}
		return
	}
	read := completed.read
	delete(n.active, read.id)
	desired := n.desired.GetShared(read.id)
	if desired == nil {
		return
	}
	// Old work must never resurrect a deleted child or an earlier replay.
	if desired.GenerationOrdinal != read.requested.GenerationOrdinal {
		return
	}
	switch {
	case read.result.Err == nil && desired.IsSatisfiedBy(&read.result.Value):
		delete(n.failures, read.id)
		delete(n.pendingField, read.id)
		n.views.Insert(read.id, read.result.Value)
	case read.result.Err == nil:
		// The next read follows the newer published fingerprint.
	case deepEqualValues(desired, &read.requested):
		message := fmt.Sprintf("Could not refresh native agent %s: %s", desired.Agent.Name, strings.Join(core.ErrorChain(read.result.Err), ": "))
		slog.Warn(message, "id", read.id)
		n.failures[read.id] = nativeAgentFailure{summary: read.requested, message: message}
	default:
		slog.Debug("newer native publication superseded a failed read", "id", read.id, "error", read.result.Err)
	}
}

func loadNativeProjection(ctx context.Context, summary core.NativeAgentSummary) (core.NativeAgentView, error) {
	return convergeNativeProjection(ctx, &summary, func(ctx context.Context) (core.NativeAgentView, bool, error) {
		owner := summary.Agent.OwnerSessionID
		child := summary.Agent.SessionID
		view, err := nativeRead(ctx, func() (*core.NativeAgentView, error) {
			return store.LoadNativeAgentView(owner, child, 200)
		})
		if err != nil || view == nil {
			return core.NativeAgentView{}, false, err
		}
		return *view, true, nil
	})
}

// convergeNativeProjection reads until the stored projection reaches the
// summary, for a bounded number of tries: the daemon publishes a projection
// before the store may show it.
func convergeNativeProjection(ctx context.Context, summary *core.NativeAgentSummary, read func(context.Context) (core.NativeAgentView, bool, error)) (core.NativeAgentView, error) {
	for attempt := uint8(0); attempt <= projectionConvergenceRetries; attempt++ {
		view, found, err := read(ctx)
		if err != nil {
			return core.NativeAgentView{}, err
		}
		if found && summary.IsSatisfiedBy(&view) {
			return view, nil
		}
		if attempt < projectionConvergenceRetries {
			select {
			case <-time.After(projectionConvergenceRetryDelay):
			case <-ctx.Done():
				return core.NativeAgentView{}, ctx.Err()
			}
		}
	}
	return core.NativeAgentView{}, fmt.Errorf("stored projection did not converge to generation %d at event %d",
		summary.GenerationOrdinal, summary.ProjectionOrdinal)
}

// nativeRead runs one blocking projection read behind the shared reader
// limit, so a burst of agents cannot flood SQLite or leave an unbounded
// number of blocking reads behind a cancelled caller.
func nativeRead[T any](ctx context.Context, read func() (T, error)) (T, error) {
	permit, err := projectionReaders.Acquire(ctx)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("native projection readers stopped: %w", err)
	}
	type outcome struct {
		value T
		err   error
	}
	joined, err := core.SpawnBlockingIn(ctx, func() outcome {
		defer permit.Release()
		value, err := read()
		if err != nil {
			slog.Warn("native projection read failed", "error", strings.Join(core.ErrorChain(err), ": "))
		}
		return outcome{value, err}
	}).Join(ctx)
	if err != nil {
		var zero T
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return zero, fmt.Errorf("native projection reader panicked: %w", err)
	}
	return joined.value, joined.err
}

func LoadNativeAgentHistory(ctx context.Context, owner string, child string, before *client.DaemonPair[uint64, string]) (core.NativeAgentHistoryPage, error) {
	var cursor *core.TranscriptCursor
	if before != nil {
		cursor = &core.TranscriptCursor{Position: before.First, StableID: before.Second}
	}
	return nativeRead(ctx, func() (core.NativeAgentHistoryPage, error) {
		return store.NativeAgentHistory(owner, child, cursor)
	})
}

// joinBlocking runs work on a blocking task and waits for it, as
// `spawn_blocking(work).await??` does: a panic in the work is the error.
func joinBlocking[T any](ctx context.Context, work func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	joined, err := core.SpawnBlockingIn(ctx, func() outcome {
		value, err := work()
		return outcome{value, err}
	}).Join(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	return joined.value, joined.err
}
