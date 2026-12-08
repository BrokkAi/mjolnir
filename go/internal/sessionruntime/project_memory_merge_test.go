// Port of the #[cfg(test)] module of mj-session-runtime/src/project_memory_merge.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// staticResolver answers every conflict with one output, or one error.
type staticResolver struct {
	output string
	err    string
}

func staticOutput(output string) *staticResolver { return &staticResolver{output: output} }

func unavailableResolver() *staticResolver {
	return &staticResolver{err: "no utility model configured"}
}

func (r *staticResolver) Resolve(context.Context, *core.ConflictedFile) (string, error) {
	if r.err != "" {
		return "", errors.New(r.err)
	}
	return r.output, nil
}

func pmSnapshot(files ...string) core.ProjectMemorySnapshot {
	snapshot := core.ProjectMemorySnapshot{Files: map[string]string{}}
	for i := 0; i < len(files); i += 2 {
		snapshot.Files[files[i]] = files[i+1]
	}
	return snapshot
}

func pmEqualTrees(t *testing.T, got, want core.ProjectMemorySnapshot) {
	t.Helper()
	if !maps.Equal(got.Files, want.Files) {
		t.Fatalf("tree %v, want %v", got.Files, want.Files)
	}
}

func pmInstallInitial(t *testing.T, root string, tree core.ProjectMemorySnapshot) {
	t.Helper()
	empty := core.ProjectMemorySnapshot{}
	outcome, err := core.SwapCanonical(root, empty.Version(), &tree)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != core.SwapOutcomeSwapped {
		t.Fatalf("initial swap outcome %v", outcome)
	}
}

func pmConflictingInputs() (base, canonical, replica core.ProjectMemorySnapshot) {
	return pmSnapshot("/MEMORY.md", "base\n"),
		pmSnapshot("/MEMORY.md", "canonical\n"),
		pmSnapshot("/MEMORY.md", "replica\n")
}

func pmSwapped(t *testing.T, outcome CanonicalSyncOutcome) CanonicalSync {
	t.Helper()
	if outcome.Swapped == nil {
		t.Fatal("canonical sync unexpectedly exhausted retries")
	}
	return *outcome.Swapped
}

// Hard-won: 656a36132 review: checkpoint cancellation detached a started canonical swap and lost its result.
func TestCancellationAwaitsAStartedCanonicalSwapAndReportsItsResult(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("fails=%v", fails), func(t *testing.T) {
			rootDir := writableTempDir(t)
			path := filepath.Join(rootDir, "memory")
			tree := pmSnapshot("/MEMORY.md", "committed before checkpoint returns\n")
			swapped := tree
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan struct{})
			release := make(chan struct{})
			type result struct {
				outcome core.SwapOutcome
				err     error
			}
			finished := make(chan result, 1)
			go func() {
				outcome, err := runCanonicalSwap(ctx, func() (core.SwapOutcome, error) {
					close(started)
					<-release
					if fails {
						return 0, errors.New("controlled swap failure")
					}
					empty := core.ProjectMemorySnapshot{}
					return core.SwapCanonical(path, empty.Version(), &swapped)
				})
				finished <- result{outcome, err}
			}()
			select {
			case <-started:
			case got := <-finished:
				t.Fatalf("swap finished before release: %v", got)
			}
			cancel()
			// The swap is blocked on release, so it can only be pending here.
			select {
			case got := <-finished:
				t.Fatalf("swap finished after cancellation but before release: %v", got)
			default:
			}
			close(release)
			got := <-finished
			if fails {
				if got.err == nil || !strings.Contains(got.err.Error(), "controlled swap failure") {
					t.Fatalf("swap error %v", got.err)
				}
			} else {
				if got.err != nil {
					t.Fatal(got.err)
				}
				if got.outcome != core.SwapOutcomeSwapped {
					t.Fatalf("swap outcome %v", got.outcome)
				}
				committed, err := core.ReadCanonical(path)
				if err != nil {
					t.Fatal(err)
				}
				pmEqualTrees(t, committed, tree)
			}
			// A later swap must not start once cancellation is observed.
			if _, err := runCanonicalSwap(ctx, func() (core.SwapOutcome, error) {
				panic("cancelled swap started")
			}); err == nil {
				t.Fatal("a swap started after cancellation")
			}
		})
	}
}

// Hard-won: P1 blank-document review: replica-wins fallback reinserted blank
// content after merge filtering.
func TestUnavailableUtilityModelAppliesReplicaWinsAndDropsBlankFiles(t *testing.T) {
	ctx := context.Background()
	rootDir := writableTempDir(t)
	memory := filepath.Join(rootDir, "memory")
	base, canonical, replica := pmConflictingInputs()
	pmInstallInitial(t, memory, canonical)
	resolver := unavailableResolver()

	session := NewConflictResolutionSession(ctx)
	turnTree, _, err := session.MergeTurnTree(ctx, &base, &canonical, &replica, resolver)
	session.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := turnTree.Files["/MEMORY.md"]; got != "replica\n" {
		t.Fatalf("turn tree %q", got)
	}

	outcome, err := MergeAndSwapCanonical(ctx, memory, &base, &replica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	result := pmSwapped(t, outcome)
	if got := result.Tree.Files["/MEMORY.md"]; got != "replica\n" {
		t.Fatalf("canonical tree %q", got)
	}
	if result.Resolutions[0].Method != ConflictResolutionMethodReplicaWins {
		t.Fatalf("method %v", result.Resolutions[0].Method)
	}

	emptyRoot := filepath.Join(writableTempDir(t), "memory")
	pmInstallInitial(t, emptyRoot, canonical)
	emptyReplica := pmSnapshot("/MEMORY.md", "")
	session = NewConflictResolutionSession(ctx)
	turnTree, _, err = session.MergeTurnTree(ctx, &base, &canonical, &emptyReplica, resolver)
	session.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, found := turnTree.Files["/MEMORY.md"]; found {
		t.Fatal("a blank replica file was kept in the turn tree")
	}
	outcome, err = MergeAndSwapCanonical(ctx, emptyRoot, &base, &emptyReplica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	result = pmSwapped(t, outcome)
	if _, found := result.Tree.Files["/MEMORY.md"]; found {
		t.Fatal("a blank replica file was kept in the canonical tree")
	}
	stored, err := core.ReadCanonical(emptyRoot)
	if err != nil {
		t.Fatal(err)
	}
	pmEqualTrees(t, stored, result.Tree)
}

func TestInvalidModelOutputStoresReplicaWinsText(t *testing.T) {
	rootDir := writableTempDir(t)
	memory := filepath.Join(rootDir, "memory")
	base, canonical, replica := pmConflictingInputs()
	pmInstallInitial(t, memory, canonical)
	resolver := staticOutput("<<<<<<< canonical\ninvalid\n>>>>>>> replica\n")

	outcome, err := MergeAndSwapCanonical(context.Background(), memory, &base, &replica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	result := pmSwapped(t, outcome)
	if got := result.Tree.Files["/MEMORY.md"]; got != "replica\n" {
		t.Fatalf("canonical tree %q", got)
	}
	if result.Resolutions[0].Method != ConflictResolutionMethodReplicaWins {
		t.Fatalf("method %v", result.Resolutions[0].Method)
	}
}

// concurrentAdditionResolver adds /other.md to the canonical tree during its
// first call, as another session would.
type concurrentAdditionResolver struct {
	root  string
	calls atomic.Int64
}

func (r *concurrentAdditionResolver) Resolve(context.Context, *core.ConflictedFile) (string, error) {
	if r.calls.Add(1) == 1 {
		canonical, err := core.ReadCanonical(r.root)
		if err != nil {
			return "", fmt.Errorf("concurrent canonical edit task failed: %w", err)
		}
		concurrent := core.ProjectMemorySnapshot{Files: maps.Clone(canonical.Files)}
		concurrent.Files["/other.md"] = "concurrent change\n"
		if _, err := core.SwapCanonical(r.root, canonical.Version(), &concurrent); err != nil {
			return "", fmt.Errorf("concurrent canonical edit task failed: %w", err)
		}
	}
	return "resolved conflict\n", nil
}

func TestCanonicalChangeRetriesAndPreservesBothSessionsChanges(t *testing.T) {
	rootDir := writableTempDir(t)
	memory := filepath.Join(rootDir, "memory")
	base, canonical, replica := pmConflictingInputs()
	pmInstallInitial(t, memory, canonical)
	resolver := &concurrentAdditionResolver{root: memory}

	outcome, err := MergeAndSwapCanonical(context.Background(), memory, &base, &replica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	result := pmSwapped(t, outcome)
	if result.Attempts != 2 {
		t.Fatalf("attempts %d", result.Attempts)
	}
	if got := resolver.calls.Load(); got != 1 {
		t.Fatalf("resolver calls %d", got)
	}
	if got := result.Tree.Files["/MEMORY.md"]; got != "resolved conflict\n" {
		t.Fatalf("MEMORY.md %q", got)
	}
	if got := result.Tree.Files["/other.md"]; got != "concurrent change\n" {
		t.Fatalf("other.md %q", got)
	}
}

// Hard-won: 7fbe96f3c: a turn-sync version retry repeated the same model request.
func TestTurnSyncVersionRetryReusesUnchangedConflictResolution(t *testing.T) {
	ctx := context.Background()
	rootDir := writableTempDir(t)
	path := filepath.Join(rootDir, "memory")
	base, canonical, replica := pmConflictingInputs()
	pmInstallInitial(t, path, canonical)
	resolver := &concurrentAdditionResolver{root: path}
	resolutions := NewConflictResolutionSession(ctx)
	defer resolutions.Close()
	first, err := core.ReadCanonicalState(path)
	if err != nil {
		t.Fatal(err)
	}
	merged, _, err := resolutions.MergeTurnTree(ctx, &base, &first.Tree, &replica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	handout := "handout"
	outcome, err := core.CommitCanonical(path, &first, "session", &merged, &handout)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != core.SwapOutcomeChanged {
		t.Fatalf("first commit outcome %v", outcome)
	}
	second, err := core.ReadCanonicalState(path)
	if err != nil {
		t.Fatal(err)
	}
	merged, _, err = resolutions.MergeTurnTree(ctx, &base, &second.Tree, &replica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err = core.CommitCanonical(path, &second, "session", &merged, &handout)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != core.SwapOutcomeSwapped {
		t.Fatalf("second commit outcome %v", outcome)
	}
	if got := resolver.calls.Load(); got != 1 {
		t.Fatalf("resolver calls %d", got)
	}
	if got := merged.Files["/MEMORY.md"]; got != "resolved conflict\n" {
		t.Fatalf("MEMORY.md %q", got)
	}
	if got := merged.Files["/other.md"]; got != "concurrent change\n" {
		t.Fatalf("other.md %q", got)
	}
}

// slowResolver answers after 40 seconds. Rust drops its future at the
// deadline; this one ends when the session cancels its context.
type slowResolver struct{ calls atomic.Int64 }

func (r *slowResolver) Resolve(ctx context.Context, _ *core.ConflictedFile) (string, error) {
	r.calls.Add(1)
	select {
	case <-time.After(40 * time.Second):
		return "model\n", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Hard-won: 7fbe96f3c: version retries restarted the conflict-resolution deadline.
func TestTurnSyncVersionRetriesShareOneConflictDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base, canonical, replica := pmConflictingInputs()
		resolver := &slowResolver{}
		ctx := context.Background()
		start := time.Now()
		resolutions := NewConflictResolutionSession(ctx)
		defer resolutions.Close()
		first, _, err := resolutions.MergeTurnTree(ctx, &base, &canonical, &replica, resolver)
		if err != nil {
			t.Fatal(err)
		}
		if got := first.Files["/MEMORY.md"]; got != "model\n" {
			t.Fatalf("first merge %q", got)
		}
		changed := pmSnapshot("/MEMORY.md", "new canonical\n")
		second, _, err := resolutions.MergeTurnTree(ctx, &base, &changed, &replica, resolver)
		if err != nil {
			t.Fatal(err)
		}
		if got := second.Files["/MEMORY.md"]; got != "replica\n" {
			t.Fatalf("second merge %q", got)
		}
		if got := resolver.calls.Load(); got != 2 {
			t.Fatalf("resolver calls %d", got)
		}
		if got := time.Since(start); got != conflictResolutionTimeout {
			t.Fatalf("elapsed %v, want %v", got, conflictResolutionTimeout)
		}
	})
}

// alwaysChangingResolver changes the canonical tree on every call, so no swap
// ever finds the version it read.
type alwaysChangingResolver struct {
	root  string
	calls atomic.Int64
}

func (r *alwaysChangingResolver) Resolve(context.Context, *core.ConflictedFile) (string, error) {
	index := r.calls.Add(1)
	canonical, err := core.ReadCanonical(r.root)
	if err != nil {
		return "", fmt.Errorf("concurrent canonical edit task failed: %w", err)
	}
	changed := core.ProjectMemorySnapshot{Files: maps.Clone(canonical.Files)}
	changed.Files["/MEMORY.md"] = fmt.Sprintf("canonical %d\n", index)
	if _, err := core.SwapCanonical(r.root, canonical.Version(), &changed); err != nil {
		return "", fmt.Errorf("concurrent canonical edit task failed: %w", err)
	}
	return fmt.Sprintf("model %d\n", index), nil
}

func TestExhaustedCompareAndSwapAttemptsReturnOkOutcome(t *testing.T) {
	rootDir := writableTempDir(t)
	memory := filepath.Join(rootDir, "memory")
	base, canonical, replica := pmConflictingInputs()
	pmInstallInitial(t, memory, canonical)
	resolver := &alwaysChangingResolver{root: memory}

	outcome, err := MergeAndSwapCanonical(context.Background(), memory, &base, &replica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Swapped != nil || outcome.AttemptsExhausted != 3 {
		t.Fatalf("outcome %+v, want attempts exhausted after 3", outcome)
	}
	if got := resolver.calls.Load(); got != 3 {
		t.Fatalf("resolver calls %d", got)
	}
}

// fakeWorker is a worker with a replica and a baseline.
type fakeWorker struct {
	supportsReplace     bool
	replaceOutcome      *core.ReplicaReplaceOutcome
	replaced            int
	installedAdditively int
	baseline            core.ProjectMemorySnapshot
	replica             core.ProjectMemorySnapshot
}

func (w *fakeWorker) SupportsReplace() bool { return w.supportsReplace }

func (w *fakeWorker) ReplaceTree(_ context.Context, expectedReplica core.TreeVersion, tree core.ProjectMemorySnapshot) (core.ReplicaReplaceOutcome, error) {
	w.replaced++
	if w.replaceOutcome != nil && *w.replaceOutcome == core.ReplicaReplaceOutcomeReplicaChanged {
		return core.ReplicaReplaceOutcomeReplicaChanged, nil
	}
	if w.replica.Version() != expectedReplica {
		return core.ReplicaReplaceOutcomeReplicaChanged, nil
	}
	w.baseline = core.ProjectMemorySnapshot{Files: maps.Clone(tree.Files)}
	w.replica = core.ProjectMemorySnapshot{Files: maps.Clone(tree.Files)}
	return core.ReplicaReplaceOutcomeReplaced, nil
}

func (w *fakeWorker) InstallAdditive(_ context.Context, tree core.ProjectMemorySnapshot) error {
	w.installedAdditively++
	if w.baseline.Files == nil {
		w.baseline.Files = map[string]string{}
	}
	if w.replica.Files == nil {
		w.replica.Files = map[string]string{}
	}
	maps.Copy(w.baseline.Files, tree.Files)
	maps.Copy(w.replica.Files, tree.Files)
	return nil
}

func TestOlderWorkerUsesAdditiveInstallPath(t *testing.T) {
	worker := &fakeWorker{}
	empty := core.ProjectMemorySnapshot{}
	outcome, err := InstallWorkerTree(context.Background(), worker, empty.Version(), pmSnapshot("/MEMORY.md", "memory\n"))
	if err != nil {
		t.Fatal(err)
	}
	if outcome != WorkerInstallOutcomeAdditive {
		t.Fatalf("outcome %v", outcome)
	}
	if worker.installedAdditively != 1 {
		t.Fatalf("additive installs %d", worker.installedAdditively)
	}
	if worker.replaced != 0 {
		t.Fatalf("replaces %d", worker.replaced)
	}
}

func TestReplicaChangedDuringReplaceIsReturnedWithoutFallback(t *testing.T) {
	changed := core.ReplicaReplaceOutcomeReplicaChanged
	worker := &fakeWorker{supportsReplace: true, replaceOutcome: &changed}
	empty := core.ProjectMemorySnapshot{}
	outcome, err := InstallWorkerTree(context.Background(), worker, empty.Version(), pmSnapshot("/MEMORY.md", "merged\n"))
	if err != nil {
		t.Fatal(err)
	}
	if outcome != WorkerInstallOutcomeReplicaChanged {
		t.Fatalf("outcome %v", outcome)
	}
	if worker.replaced != 1 {
		t.Fatalf("replaces %d", worker.replaced)
	}
	if worker.installedAdditively != 0 {
		t.Fatalf("additive installs %d", worker.installedAdditively)
	}
}

// Hard-won: 2753a110: the baseline did not advance when the merged tree equalled the replica, resurrecting a deleted line.
func TestUnchangedReplicaDoesNotResurrectADeletedLineAfterSync(t *testing.T) {
	ctx := context.Background()
	rootDir := writableTempDir(t)
	memory := filepath.Join(rootDir, "memory")
	baseline := pmSnapshot("/MEMORY.md", "A\n")
	replica := pmSnapshot("/MEMORY.md", "A\nX\n")
	pmInstallInitial(t, memory, baseline)
	worker := &fakeWorker{supportsReplace: true, baseline: baseline, replica: replica}
	resolver := unavailableResolver()

	firstOutcome, err := MergeAndSwapCanonical(ctx, memory, &worker.baseline, &worker.replica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	first := pmSwapped(t, firstOutcome)
	pmEqualTrees(t, first.Tree, replica)
	installed, ok, err := InstallMergedTree(ctx, worker, &baseline, &replica, first.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || installed != WorkerInstallOutcomeReplaced {
		t.Fatalf("first install %v (installed %v)", installed, ok)
	}
	pmEqualTrees(t, worker.baseline, first.Tree)

	// Another session deletes X from canonical after the first sync.
	swapped, err := core.SwapCanonical(memory, first.Tree.Version(), &baseline)
	if err != nil {
		t.Fatal(err)
	}
	if swapped != core.SwapOutcomeSwapped {
		t.Fatalf("deleting swap outcome %v", swapped)
	}

	secondOutcome, err := MergeAndSwapCanonical(ctx, memory, &worker.baseline, &worker.replica, resolver)
	if err != nil {
		t.Fatal(err)
	}
	second := pmSwapped(t, secondOutcome)
	pmEqualTrees(t, second.Tree, baseline)
	if strings.Contains(second.Tree.Files["/MEMORY.md"], "X") {
		t.Fatal("the deleted line came back")
	}
	baselineBeforeSecondInstall := core.ProjectMemorySnapshot{Files: maps.Clone(worker.baseline.Files)}
	replicaBeforeSecondInstall := core.ProjectMemorySnapshot{Files: maps.Clone(worker.replica.Files)}
	installed, ok, err = InstallMergedTree(ctx, worker, &baselineBeforeSecondInstall, &replicaBeforeSecondInstall, second.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || installed != WorkerInstallOutcomeReplaced {
		t.Fatalf("second install %v (installed %v)", installed, ok)
	}
	stored, err := core.ReadCanonical(memory)
	if err != nil {
		t.Fatal(err)
	}
	pmEqualTrees(t, stored, baseline)
}
