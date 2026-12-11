// Port of the tests in mj-worker/src/worker_runtime/project_memory.rs.

//go:build unix || windows

package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// memoryRecordTempDir is t.TempDir for a test whose canonical memory is
// rendered read-only: before the directory is removed, every directory
// below it is made writable again, which Go's TempDir cleanup needs when the
// test does not run as root (Rust's tempdir ignores the failure).
func memoryRecordTempDir(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	return directory
}

// memoryRecordMust is Rust's unwrap: the value, or the test fails.
func memoryRecordMust[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func memoryRecordWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func memoryRecordSetup(t *testing.T, root string) (core.ProjectMemoryLaunchConfig, string) {
	t.Helper()
	memory := core.ProjectMemoryLaunchConfig{
		ProjectKey:      "test",
		Root:            filepath.Join(root, "replica"),
		BaselineRoot:    filepath.Join(root, "baseline"),
		RepositoryRoots: map[string]string{},
		HistorySocket:   nil,
	}
	canonical := filepath.Join(root, "canonical/memory")
	for _, directory := range []string{memory.Root, memory.BaselineRoot, canonical} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
		memoryRecordWrite(t, filepath.Join(directory, "note.md"), "initial\n")
	}
	if err := recoverProjectMemory(&memory); err != nil {
		t.Fatal(err)
	}
	return memory, canonical
}

func memoryRecordHandout(t *testing.T, memory *core.ProjectMemoryLaunchConfig, canonical string) memoryTurnSnapshot {
	t.Helper()
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	var absorbed *string
	if value, ok := state.Absorbed["session"]; ok {
		absorbed = &value
	}
	snapshot := memoryRecordMust(projectMemorySnapshot(memory, absorbed, state.Version))(t)
	if snapshot == nil {
		t.Fatal("the replica is in sync")
	}
	return *snapshot
}

func memoryRecordCommit(t *testing.T, canonical string, base *core.ProjectMemorySnapshot, id string, replica *core.ProjectMemorySnapshot) core.ProjectMemorySnapshot {
	t.Helper()
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	merged := core.MergeTrees(base, &state.Tree, replica).Tree
	if !maps.Equal(base.Files, replica.Files) {
		if got := memoryRecordMust(core.CommitCanonical(canonical, &state, "session", &merged, &id))(t); got != core.SwapOutcomeSwapped {
			t.Fatalf("commit outcome = %v", got)
		}
	}
	return merged
}

func memoryRecordApply(t *testing.T, memory *core.ProjectMemoryLaunchConfig, id string, tree core.ProjectMemorySnapshot) core.ProjectMemoryDeliveryOutcome {
	t.Helper()
	version := tree.Version()
	return memoryRecordMust(projectMemoryDeliver(memory, id, tree, version, &core.ToolsInFlight{}))(t)
}

func memoryRecordSnapshotOf(t *testing.T, root string) core.ProjectMemorySnapshot {
	t.Helper()
	store := core.NewProjectMemoryStore(root)
	return memoryRecordMust(store.Snapshot())(t)
}

func memoryRecordClone(tree core.ProjectMemorySnapshot) core.ProjectMemorySnapshot {
	return core.ProjectMemorySnapshot{Files: maps.Clone(tree.Files)}
}

func memoryRecordRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func memoryRecordBareConfig(root string) core.ProjectMemoryLaunchConfig {
	return core.ProjectMemoryLaunchConfig{
		ProjectKey:      "test",
		Root:            filepath.Join(root, "replica"),
		BaselineRoot:    filepath.Join(root, "baseline"),
		RepositoryRoots: map[string]string{},
		HistorySocket:   nil,
	}
}

func TestRetiredSeedSweepsCoalesceWhileAWalkerIsActive(t *testing.T) {
	temp := t.TempDir()
	root := filepath.Join(temp, retiredSeedsDir)
	if err := os.MkdirAll(filepath.Join(root, "startup"), 0o777); err != nil {
		t.Fatal(err)
	}
	owner := &retiredSeedSweeper{}
	started := make(chan int64)
	release := make(chan struct{})
	var runs, active atomic.Int64
	callback := func(path string) {
		// Rust asserts on the sweeping thread; a failure there is reported
		// here and the sweep goes on.
		if previous := active.Add(1) - 1; previous != 0 {
			t.Errorf("%d sweeps ran at once", previous+1)
		}
		run := runs.Add(1) - 1
		sweepRetiredMemorySeeds(path)
		started <- run
		if run == 0 {
			<-release
		}
		if previous := active.Add(-1) + 1; previous != 1 {
			t.Errorf("%d sweeps were active when one finished", previous)
		}
	}
	owner.requestWith(root, callback)
	if run := <-started; run != 0 {
		t.Fatalf("first run %d", run)
	}
	if err := os.MkdirAll(filepath.Join(root, "reload"), 0o777); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		owner.requestWith(root, callback)
	}
	release <- struct{}{}
	if run := <-started; run != 1 {
		t.Fatalf("second run %d", run)
	}
	if _, err := os.Stat(filepath.Join(root, "reload")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the reload seed was not swept: %v", err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("%d sweeps", got)
	}
}

// Hard-won: 0d930fcd3: untracked links prevented startup of a legacy replica without a baseline.
func TestLegacyReplicaWithoutBaselineSeedsOnlyTrackedDocuments(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory := memoryRecordBareConfig(temp)
	if err := os.MkdirAll(memory.Root, 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(memory.Root, "note.md"), "tracked")
	outside := filepath.Join(temp, "outside")
	memoryRecordWrite(t, outside, "outside")
	stored, err := core.InstallObstructingLink(outside, filepath.Join(memory.Root, "link.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareProjectMemory(&memory, "session"); err != nil {
		t.Fatal(err)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Base; !maps.Equal(got.Files, map[string]string{"/note.md": "tracked"}) {
		t.Fatalf("base = %v", got.Files)
	}
	if link, err := os.Readlink(filepath.Join(memory.Root, "link.md")); err != nil || link != stored {
		t.Fatalf("link.md = %q, %v", link, err)
	}
	if _, err := os.Lstat(filepath.Join(memory.BaselineRoot, "link.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the baseline copied the link: %v", err)
	}
}

// A seed can be replaced while startup copies it. Both published trees must
// describe the same handout even when the live seed changes between copies.
func TestProjectMemorySeedCopiesOneSnapshotForReplicaAndBaseline(t *testing.T) {
	core.EnableTestHooks()
	temp := memoryRecordTempDir(t)
	memory := memoryRecordBareConfig(temp)
	seed := core.ProjectMemorySeedRoot(memory.BaselineRoot)
	if err := os.MkdirAll(seed, 0o700); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(seed, "note.md"), "initial")
	hooks := t.TempDir()
	t.Setenv("MJ_TEST_HOOK", "memory_seed_replica_copied")
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK_DIR", hooks)
	done := make(chan error, 1)
	go func() { done <- ensureProjectMemoryReplica(&memory) }()
	continued := filepath.Join(hooks, "memory_seed_replica_copied.continue")
	t.Cleanup(func() { _ = os.WriteFile(continued, nil, 0o600) })
	reached := filepath.Join(hooks, "memory_seed_replica_copied.reached")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(reached); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("replica copy returned before hook: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("replica copy did not reach its hook")
		}
		time.Sleep(10 * time.Millisecond)
	}
	memoryRecordWrite(t, filepath.Join(seed, "note.md"), "replacement")
	if err := os.WriteFile(continued, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	replica := memoryRecordMust(snapshotMemoryDocuments(memory.Root))(t)
	baseline := memoryRecordMust(snapshotMemoryDocuments(memory.BaselineRoot))(t)
	if !maps.Equal(replica.Files, baseline.Files) || replica.Files["/note.md"] != "initial" {
		t.Fatalf("seeded replica = %v, baseline = %v", replica.Files, baseline.Files)
	}
}

// Hard-won: 56bbaa82d: a consumed seed prevented restart after the replica was removed.
func TestRestartWithoutSeedRecreatesReplicaFromRecordBase(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory := memoryRecordBareConfig(temp)
	seed := core.ProjectMemorySeedRoot(memory.BaselineRoot)
	if err := os.MkdirAll(seed, 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(seed, "note.md"), "seed version")
	if err := ensureProjectMemoryReplica(&memory); err != nil {
		t.Fatal(err)
	}
	if err := recoverProjectMemory(&memory); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(seed); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the seed survived: %v", err)
	}
	seeded := memoryRecordMust(snapshotMemoryDocuments(memory.Root))(t)
	handout := memoryRecordMust(projectMemorySnapshot(&memory, nil, seeded.Version()))(t)
	if handout == nil {
		t.Fatal("the seeded replica is in sync")
	}
	updated := core.ProjectMemorySnapshot{Files: map[string]string{"/note.md": "record version"}}
	if got := memoryRecordApply(t, &memory, handout.id, memoryRecordClone(updated)); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	if err := os.RemoveAll(memory.Root); err != nil {
		t.Fatal(err)
	}
	if err := ensureProjectMemoryReplica(&memory); err != nil {
		t.Fatal(err)
	}
	if err := recoverProjectMemory(&memory); err != nil {
		t.Fatal(err)
	}
	if got := memoryRecordMust(snapshotMemoryDocuments(memory.Root))(t); !maps.Equal(got.Files, updated.Files) {
		t.Fatalf("replica = %v", got.Files)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Base; !maps.Equal(got.Files, updated.Files) {
		t.Fatalf("record base = %v", got.Files)
	}
	if got := memoryRecordRead(t, filepath.Join(memory.BaselineRoot, "note.md")); got != "seed version" {
		t.Fatalf("baseline note = %q", got)
	}
}

func TestARetiredSeedIsSweptOnTheNextStart(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory := memoryRecordBareConfig(temp)
	var retired []string
	for index := range 3 {
		path := filepath.Join(temp, fmt.Sprintf(".retired-memory-seeds/stale-%d", index))
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
		memoryRecordWrite(t, filepath.Join(path, "note.md"), "stale")
		retired = append(retired, path)
	}
	// A profile entry that merely shares a retired-looking prefix is
	// retained data and must survive.
	retained := filepath.Join(temp, ".hel-memory-seed.retired-backup")
	if err := os.MkdirAll(retained, 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(retained, "note.md"), "keep")
	if err := prepareProjectMemory(&memory, "session"); err != nil {
		t.Fatal(err)
	}
	gone := func() bool {
		for _, path := range retired {
			if projectMemoryPathExists(path) {
				return false
			}
		}
		return true
	}
	for range 200 {
		if gone() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, path := range retired {
		if projectMemoryPathExists(path) {
			t.Fatalf("%s was not swept", path)
		}
	}
	if !projectMemoryPathExists(filepath.Join(retained, "note.md")) {
		t.Fatal("the retained profile entry was swept")
	}
}

func TestARetiredSeedIsNeverReusedAsASeed(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory := memoryRecordBareConfig(temp)
	retired := filepath.Join(temp, ".retired-memory-seeds/stale")
	if err := os.MkdirAll(retired, 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(retired, "note.md"), "retired version")
	if err := ensureProjectMemoryReplica(&memory); err != nil {
		t.Fatal(err)
	}
	if projectMemoryPathExists(filepath.Join(memory.Root, "note.md")) {
		t.Fatal("the sibling retired directory must never be read as a seed")
	}
	if files := memoryRecordMust(loadMemoryRecord(&memory))(t).Base.Files; len(files) != 0 {
		t.Fatalf("base = %v", files)
	}
}

func TestAConsumedSeedIsMovedOutOfTheSeedPath(t *testing.T) {
	temp := memoryRecordTempDir(t)
	seed := filepath.Join(temp, ".hel-memory-seed")
	if err := os.MkdirAll(seed, 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(seed, "note.md"), "seed version")
	if err := retireSeed(seed); err != nil {
		t.Fatal(err)
	}
	if projectMemoryPathExists(seed) {
		t.Fatal("the seed is still at the seed path")
	}
	if info, err := os.Stat(filepath.Join(temp, ".retired-memory-seeds")); err != nil || !info.IsDir() {
		t.Fatalf("no retired seed directory: %v", err)
	}
}

func TestASymlinkedRetiredSeedDirectoryIsNotFollowed(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory := memoryRecordBareConfig(temp)
	outside := filepath.Join(temp, "outside")
	if err := os.MkdirAll(outside, 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(outside, "keep.md"), "keep")
	if err := core.InstallDirectoryLink(outside, filepath.Join(temp, ".retired-memory-seeds")); err != nil {
		t.Fatal(err)
	}
	if err := prepareProjectMemory(&memory, "session"); err != nil {
		t.Fatal(err)
	}
	if !projectMemoryPathExists(filepath.Join(outside, "keep.md")) {
		t.Fatal("the symlinked retired directory was followed")
	}
}

func TestSeedRetirementDoesNotNeedToReadTheProfileDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		return
	}
	temp := memoryRecordTempDir(t)
	profile := filepath.Join(temp, "profile")
	seed := filepath.Join(profile, ".hel-memory-seed")
	if err := os.MkdirAll(seed, 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(seed, "note.md"), "seed version")
	if err := os.Chmod(profile, 0o300); err != nil {
		t.Fatal(err)
	}
	err := retireSeed(seed)
	if chmodErr := os.Chmod(profile, 0o700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if projectMemoryPathExists(seed) {
		t.Fatal("the seed is still at the seed path")
	}
}

func TestMissingReplicaWithoutSeedUsesLegacyBaselineOrEmptyRecord(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		temp := memoryRecordTempDir(t)
		memory := memoryRecordBareConfig(temp)
		if legacy {
			if err := os.MkdirAll(memory.BaselineRoot, 0o777); err != nil {
				t.Fatal(err)
			}
			memoryRecordWrite(t, filepath.Join(memory.BaselineRoot, "legacy.md"), "legacy")
		}
		if err := ensureProjectMemoryReplica(&memory); err != nil {
			t.Fatal(err)
		}
		if err := recoverProjectMemory(&memory); err != nil {
			t.Fatal(err)
		}
		expected := core.ProjectMemorySnapshot{Files: map[string]string{}}
		if legacy {
			expected.Files["/legacy.md"] = "legacy"
		}
		if got := memoryRecordMust(snapshotMemoryDocuments(memory.Root))(t); !maps.Equal(got.Files, expected.Files) {
			t.Fatalf("legacy %t: replica = %v", legacy, got.Files)
		}
		if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Base; !maps.Equal(got.Files, expected.Files) {
			t.Fatalf("legacy %t: record base = %v", legacy, got.Files)
		}
		if info, err := os.Stat(filepath.Join(memory.BaselineRoot, projectMemoryRecordFile)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("legacy %t: no record file: %v", legacy, err)
		}
		canonical := memoryRecordClone(expected)
		canonical.Files["/canonical.md"] = "canonical"
		handout := memoryRecordMust(projectMemorySnapshot(&memory, nil, canonical.Version()))(t)
		if handout == nil {
			t.Fatalf("legacy %t: the replica is in sync", legacy)
		}
		merged := core.MergeTrees(&handout.base, &canonical, &handout.tree).Tree
		if got := memoryRecordApply(t, &memory, handout.id, memoryRecordClone(merged)); got != core.ProjectMemoryDeliveryOutcomeDelivered {
			t.Fatalf("legacy %t: outcome = %v", legacy, got)
		}
		if got := memoryRecordMust(snapshotMemoryDocuments(memory.Root))(t); !maps.Equal(got.Files, merged.Files) {
			t.Fatalf("legacy %t: replica = %v, want %v", legacy, got.Files, merged.Files)
		}
		if got := merged.Files["/canonical.md"]; got != "canonical" {
			t.Fatalf("legacy %t: canonical.md = %q", legacy, got)
		}
	}
}

// Hard-won: 56bbaa82d: delivery deleted nested hidden files and symlinks outside the snapshot.
func TestDeliveryPreservesUntrackedNestedFilesAndSymlinks(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory, canonical := memoryRecordSetup(t, temp)
	nested := filepath.Join(memory.Root, "nested")
	if err := os.MkdirAll(nested, 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(nested, "note.md"), "old")
	memoryRecordWrite(t, filepath.Join(nested, "remove.md"), "remove")
	memoryRecordWrite(t, filepath.Join(nested, ".private"), "hidden data")
	if err := os.Mkdir(filepath.Join(nested, "empty-untracked"), 0o777); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(temp, "outside")
	memoryRecordWrite(t, outside, "outside data")
	stored, err := core.InstallObstructingLink(outside, filepath.Join(nested, "link"))
	if err != nil {
		t.Fatal(err)
	}
	handout := memoryRecordHandout(t, &memory, canonical)
	incoming := memoryRecordClone(handout.tree)
	incoming.Files["/nested/note.md"] = "new"
	incoming.Files["/nested/added.md"] = "added"
	delete(incoming.Files, "/nested/remove.md")
	if got := memoryRecordApply(t, &memory, handout.id, incoming); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	for name, want := range map[string]string{"note.md": "new", "added.md": "added", ".private": "hidden data"} {
		if got := memoryRecordRead(t, filepath.Join(nested, name)); got != want {
			t.Fatalf("%s = %q", name, got)
		}
	}
	if _, err := os.Stat(filepath.Join(nested, "remove.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("remove.md survived: %v", err)
	}
	if info, err := os.Stat(filepath.Join(nested, "empty-untracked")); err != nil || !info.IsDir() {
		t.Fatalf("empty-untracked is gone: %v", err)
	}
	if target, err := os.Readlink(filepath.Join(nested, "link")); err != nil || target != stored {
		t.Fatalf("link = %q, %v", target, err)
	}
	if got := memoryRecordRead(t, outside); got != "outside data" {
		t.Fatalf("outside = %q", got)
	}
}

// Hard-won: 052101acf: a blank file blocked a canonical note indefinitely.
func TestDeliveryOverwritesBlankUntrackedFileWithoutRecordingADeletion(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	memoryRecordWrite(t, filepath.Join(memory.Root, "blank.md"), " \n")
	handout := memoryRecordHandout(t, &memory, canonical)
	incoming := memoryRecordClone(handout.tree)
	incoming.Files["/blank.md"] = "canonical note"
	if got := memoryRecordApply(t, &memory, handout.id, memoryRecordClone(incoming)); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	if got := memoryRecordRead(t, filepath.Join(memory.Root, "blank.md")); got != "canonical note" {
		t.Fatalf("blank.md = %q", got)
	}
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	snapshot := memoryRecordMust(projectMemorySnapshot(&memory, nil, state.Version))(t)
	if snapshot == nil {
		t.Fatal("the replica is in sync")
	}
	if !maps.Equal(snapshot.base.Files, incoming.Files) {
		t.Fatalf("base = %v, want %v", snapshot.base.Files, incoming.Files)
	}
	if !maps.Equal(snapshot.tree.Files, incoming.Files) {
		t.Fatalf("replica = %v, want %v", snapshot.tree.Files, incoming.Files)
	}
	if merged := core.MergeTrees(&snapshot.base, &incoming, &snapshot.tree).Tree; !maps.Equal(merged.Files, incoming.Files) {
		t.Fatalf("merged = %v, want %v", merged.Files, incoming.Files)
	}
}

// Hard-won: 4bbaf2968: an empty directory left by a deleted note blocked a canonical file at that path.
func TestDeliveryReplacesAnEmptyDirectoryAtTheIncomingPath(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	if err := os.Mkdir(filepath.Join(memory.Root, "topic"), 0o777); err != nil {
		t.Fatal(err)
	}
	handout := memoryRecordHandout(t, &memory, canonical)
	incoming := memoryRecordClone(handout.tree)
	incoming.Files["/topic"] = "canonical note"
	if got := memoryRecordApply(t, &memory, handout.id, memoryRecordClone(incoming)); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	if got := memoryRecordRead(t, filepath.Join(memory.Root, "topic")); got != "canonical note" {
		t.Fatalf("topic = %q", got)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Base; !maps.Equal(got.Files, incoming.Files) {
		t.Fatalf("base = %v, want %v", got.Files, incoming.Files)
	}
}

// Hard-won: 7fbe96f3c: filesystem aliases let a base claim a note absent from the replica.
func TestDeliveryVerifiesReplicaAfterAliasingWrites(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	handout := memoryRecordHandout(t, &memory, canonical)
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	incoming := memoryRecordClone(state.Tree)
	// Distinct names keep this simulated alias portable to
	// case-insensitive filesystems.
	incoming.Files["/dropped-alias.md"] = "first"
	incoming.Files["/surviving-alias.md"] = "second"
	if got := memoryRecordMust(core.CommitCanonical(canonical, &state, "other", &incoming, nil))(t); got != core.SwapOutcomeSwapped {
		t.Fatalf("commit outcome = %v", got)
	}
	outcome := memoryRecordMust(projectMemoryDeliverWithApply(&memory, handout.id, memoryRecordClone(incoming), incoming.Version(), &core.ToolsInFlight{},
		func(root string, handout, tree *core.PreparedMemoryTree) (core.MemoryApplyResult, error) {
			store := core.NewProjectMemoryStore(root)
			result, err := store.ApplyDelivery(handout, tree, core.MemoryApplyModeDelivery)
			if err != nil {
				return core.MemoryApplyResult{}, err
			}
			// Simulate a filesystem where both writes address the same file.
			if err := os.Remove(filepath.Join(root, "dropped-alias.md")); err != nil {
				return core.MemoryApplyResult{}, err
			}
			return result, nil
		}))(t)
	if outcome != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", outcome)
	}
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	if _, ok := record.Base.Files["/dropped-alias.md"]; ok {
		t.Fatal("the base claims the aliased note")
	}
	if got := record.Base.Files["/surviving-alias.md"]; got != "second" {
		t.Fatalf("surviving-alias.md = %q", got)
	}
	next := memoryRecordHandout(t, &memory, canonical)
	if _, ok := next.tree.Files["/dropped-alias.md"]; ok {
		t.Fatal("the replica holds the aliased note")
	}
	if merged := memoryRecordCommit(t, canonical, &next.base, next.id, &next.tree); !maps.Equal(merged.Files, incoming.Files) {
		t.Fatalf("merged = %v, want %v", merged.Files, incoming.Files)
	}
	if got := memoryRecordMust(core.ReadCanonicalState(canonical))(t).Tree; !maps.Equal(got.Files, incoming.Files) {
		t.Fatalf("canonical = %v, want %v", got.Files, incoming.Files)
	}
}

// Hard-won: 052101acf: a symlink at an incoming path stopped recovery or deleted canonical memory.
func TestBlockedDeliveryKeepsCanonicalNoteAndStartupRecovers(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory, canonical := memoryRecordSetup(t, temp)
	target := filepath.Join(temp, "outside")
	memoryRecordWrite(t, target, "outside")
	stored, err := core.InstallObstructingLink(target, filepath.Join(memory.Root, "blocked.md"))
	if err != nil {
		t.Fatal(err)
	}
	handout := memoryRecordHandout(t, &memory, canonical)
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	incoming := memoryRecordClone(state.Tree)
	incoming.Files["/blocked.md"] = "canonical note"
	if got := memoryRecordMust(core.CommitCanonical(canonical, &state, "other", &incoming, nil))(t); got != core.SwapOutcomeSwapped {
		t.Fatalf("commit outcome = %v", got)
	}
	if got := memoryRecordApply(t, &memory, handout.id, memoryRecordClone(incoming)); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	if _, ok := record.Base.Files["/blocked.md"]; ok {
		t.Fatal("the base records the blocked note")
	}
	if record.BaseVersion != nil {
		t.Fatalf("base version = %v", *record.BaseVersion)
	}
	for range 2 {
		next := memoryRecordHandout(t, &memory, canonical)
		if _, ok := next.base.Files["/blocked.md"]; ok {
			t.Fatal("the handout base holds the blocked note")
		}
		if _, ok := next.tree.Files["/blocked.md"]; ok {
			t.Fatal("the handout replica holds the blocked note")
		}
		merged := memoryRecordCommit(t, canonical, &next.base, next.id, &next.tree)
		if !maps.Equal(merged.Files, incoming.Files) {
			t.Fatalf("merged = %v, want %v", merged.Files, incoming.Files)
		}
		if got := memoryRecordApply(t, &memory, next.id, merged); got != core.ProjectMemoryDeliveryOutcomeDelivered {
			t.Fatalf("outcome = %v", got)
		}
	}
	replica := memoryRecordHandout(t, &memory, canonical).tree
	record = memoryRecordMust(loadMemoryRecord(&memory))(t)
	pending := memoryRecordClone(incoming)
	record.Incoming = &pending
	if err := record.save(&memory); err != nil {
		t.Fatal(err)
	}
	if err := prepareProjectMemory(&memory, "session"); err != nil {
		t.Fatal(err)
	}
	record = memoryRecordMust(loadMemoryRecord(&memory))(t)
	if record.Incoming != nil {
		t.Fatalf("incoming = %v", record.Incoming)
	}
	if !maps.Equal(record.Base.Files, replica.Files) {
		t.Fatalf("base = %v, want %v", record.Base.Files, replica.Files)
	}
	if link, err := os.Readlink(filepath.Join(memory.Root, "blocked.md")); err != nil || link != stored {
		t.Fatalf("blocked.md link = %q, %v", link, err)
	}
	if got := memoryRecordRead(t, target); got != "outside" {
		t.Fatalf("outside = %q", got)
	}
	if got := memoryRecordMust(core.ReadCanonicalState(canonical))(t).Tree; !maps.Equal(got.Files, incoming.Files) {
		t.Fatalf("canonical = %v, want %v", got.Files, incoming.Files)
	}
}

// Hard-won: 052101acf: replacing a tracked note with a link during recovery deleted canonical memory.
func TestRecoveryOfTrackedNoteObstructedByLinkDoesNotDeleteCanonical(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory, canonical := memoryRecordSetup(t, temp)
	handout := memoryRecordHandout(t, &memory, canonical)
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	incoming := memoryRecordClone(state.Tree)
	incoming.Files["/note.md"] = "canonical update"
	if got := memoryRecordMust(core.CommitCanonical(canonical, &state, "other", &incoming, nil))(t); got != core.SwapOutcomeSwapped {
		t.Fatalf("commit outcome = %v", got)
	}
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	pending := memoryRecordClone(incoming)
	record.Incoming = &pending
	if err := record.save(&memory); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(temp, "outside")
	memoryRecordWrite(t, target, "outside")
	if err := os.Remove(filepath.Join(memory.Root, "note.md")); err != nil {
		t.Fatal(err)
	}
	stored, err := core.InstallObstructingLink(target, filepath.Join(memory.Root, "note.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareProjectMemory(&memory, "session"); err != nil {
		t.Fatal(err)
	}
	next := memoryRecordHandout(t, &memory, canonical)
	if next.id == handout.id {
		t.Fatal("the handout id was reused")
	}
	if _, ok := next.base.Files["/note.md"]; ok {
		t.Fatal("the base holds the obstructed note")
	}
	if _, ok := next.tree.Files["/note.md"]; ok {
		t.Fatal("the replica holds the obstructed note")
	}
	if merged := memoryRecordCommit(t, canonical, &next.base, next.id, &next.tree); !maps.Equal(merged.Files, incoming.Files) {
		t.Fatalf("merged = %v, want %v", merged.Files, incoming.Files)
	}
	if got := memoryRecordMust(core.ReadCanonicalState(canonical))(t).Tree; !maps.Equal(got.Files, incoming.Files) {
		t.Fatalf("canonical = %v, want %v", got.Files, incoming.Files)
	}
	if link, err := os.Readlink(filepath.Join(memory.Root, "note.md")); err != nil || link != stored {
		t.Fatalf("note.md link = %q, %v", link, err)
	}
}

// Hard-won: 052101acf: an I/O failure during pending delivery prevented worker startup.
func TestStartupContinuesAfterRecoveryIOErrorAndSnapshotRetries(t *testing.T) {
	temp := memoryRecordTempDir(t)
	memory, canonical := memoryRecordSetup(t, temp)
	handout := memoryRecordHandout(t, &memory, canonical)
	incoming := memoryRecordClone(handout.tree)
	incoming.Files["/foreign.md"] = "foreign"
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	pending := memoryRecordClone(incoming)
	record.Incoming = &pending
	if err := record.save(&memory); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(memory.Root); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, memory.Root, "not a directory")
	if err := prepareProjectMemory(&memory, "session"); err != nil {
		t.Fatal(err)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Incoming; got == nil || !maps.Equal(got.Files, incoming.Files) {
		t.Fatalf("incoming = %v", got)
	}
	if err := os.Remove(memory.Root); err != nil {
		t.Fatal(err)
	}
	retried := memoryRecordHandout(t, &memory, canonical)
	if !maps.Equal(retried.base.Files, incoming.Files) || !maps.Equal(retried.tree.Files, incoming.Files) {
		t.Fatalf("handout = %v / %v, want %v", retried.base.Files, retried.tree.Files, incoming.Files)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Incoming; got != nil {
		t.Fatalf("incoming = %v", got)
	}
}

func TestDirtyDeliveryMergesEditsWithForeignChangesOnNextRound(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	memoryRecordWrite(t, filepath.Join(memory.Root, "local.md"), "first")
	handout := memoryRecordHandout(t, &memory, canonical)
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	foreign := memoryRecordClone(state.Tree)
	foreign.Files["/foreign.md"] = "other session"
	foreignID := "foreign"
	if got := memoryRecordMust(core.CommitCanonical(canonical, &state, "other", &foreign, &foreignID))(t); got != core.SwapOutcomeSwapped {
		t.Fatalf("foreign commit = %v", got)
	}
	merged := memoryRecordCommit(t, canonical, &handout.base, handout.id, &handout.tree)
	memoryRecordWrite(t, filepath.Join(memory.Root, "later.md"), "second")
	if got := memoryRecordApply(t, &memory, handout.id, merged); got != core.ProjectMemoryDeliveryOutcomeDirty {
		t.Fatalf("outcome = %v", got)
	}
	handout = memoryRecordHandout(t, &memory, canonical)
	merged = memoryRecordCommit(t, canonical, &handout.base, handout.id, &handout.tree)
	if got := memoryRecordApply(t, &memory, handout.id, memoryRecordClone(merged)); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	state = memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	if !maps.Equal(state.Tree.Files, merged.Files) {
		t.Fatalf("canonical = %v, want %v", state.Tree.Files, merged.Files)
	}
	if got := memoryRecordSnapshotOf(t, memory.Root); !maps.Equal(got.Files, merged.Files) {
		t.Fatalf("replica = %v, want %v", got.Files, merged.Files)
	}
	for _, path := range []string{"/local.md", "/later.md", "/foreign.md"} {
		if _, ok := merged.Files[path]; !ok {
			t.Fatalf("merged tree lacks %s: %v", path, merged.Files)
		}
	}
}

func TestLostDeliveryPromotesTheAbsorbedHandout(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	memoryRecordWrite(t, filepath.Join(memory.Root, "note.md"), "edited\n")
	handout := memoryRecordHandout(t, &memory, canonical)
	memoryRecordCommit(t, canonical, &handout.base, handout.id, &handout.tree)
	next := memoryRecordHandout(t, &memory, canonical)
	if !maps.Equal(next.base.Files, handout.tree.Files) {
		t.Fatalf("new base = %v, want %v", next.base.Files, handout.tree.Files)
	}
	if !maps.Equal(next.tree.Files, handout.tree.Files) {
		t.Fatalf("new replica = %v, want %v", next.tree.Files, handout.tree.Files)
	}
	if next.id == handout.id {
		t.Fatal("the handout id was reused")
	}
	if got := memoryRecordApply(t, &memory, next.id, next.tree); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
}

func TestInterruptedCanonicalCommitReusesHandoutWithoutDuplicateEdits(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	memoryRecordWrite(t, filepath.Join(memory.Root, "note.md"), "initial\nnew line\n")
	handout := memoryRecordHandout(t, &memory, canonical)
	before := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	abandoned := core.MergeTrees(&handout.base, &before.Tree, &handout.tree).Tree
	// A crash before rename leaves the canonical state and handout untouched.
	retry := memoryRecordHandout(t, &memory, canonical)
	if retry.id != handout.id {
		t.Fatalf("retry id = %s, want %s", retry.id, handout.id)
	}
	merged := memoryRecordCommit(t, canonical, &retry.base, retry.id, &retry.tree)
	if !maps.Equal(merged.Files, abandoned.Files) {
		t.Fatalf("merged = %v, want %v", merged.Files, abandoned.Files)
	}
	if got := merged.Files["/note.md"]; got != "initial\nnew line\n" {
		t.Fatalf("note.md = %q", got)
	}
}

func TestBlankReplicaDocumentsAreDeletionsInSnapshotAndDelivery(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	memoryRecordWrite(t, filepath.Join(memory.BaselineRoot, "legacy-empty.md"), "  \n")
	memoryRecordWrite(t, filepath.Join(memory.Root, "note.md"), " \n\t")
	memoryRecordWrite(t, filepath.Join(memory.Root, "new-empty.md"), "")
	// Start with a legacy directory baseline so its blank documents are
	// subject to the same rule as files in the live replica.
	if err := os.Remove(filepath.Join(memory.BaselineRoot, projectMemoryRecordFile)); err != nil {
		t.Fatal(err)
	}
	handout := memoryRecordHandout(t, &memory, canonical)
	if _, ok := handout.base.Files["/legacy-empty.md"]; ok {
		t.Fatal("the base holds a blank document")
	}
	for _, path := range []string{"/note.md", "/new-empty.md"} {
		if _, ok := handout.tree.Files[path]; ok {
			t.Fatalf("the handout holds the blank %s", path)
		}
	}
	merged := memoryRecordCommit(t, canonical, &handout.base, handout.id, &handout.tree)
	for path, content := range merged.Files {
		if !core.IsMemoryDocument(content) {
			t.Fatalf("merged %s is blank", path)
		}
	}
	if got := memoryRecordApply(t, &memory, handout.id, memoryRecordClone(merged)); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	if got := memoryRecordMust(snapshotMemoryDocuments(memory.Root))(t); !maps.Equal(got.Files, merged.Files) {
		t.Fatalf("replica = %v, want %v", got.Files, merged.Files)
	}
	if got := memoryRecordRead(t, filepath.Join(memory.Root, "note.md")); got != " \n\t" {
		t.Fatalf("note.md = %q", got)
	}
	if got := memoryRecordRead(t, filepath.Join(memory.Root, "new-empty.md")); got != "" {
		t.Fatalf("new-empty.md = %q", got)
	}
}

func TestStartupFinishesInterruptedDelivery(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	handout := memoryRecordHandout(t, &memory, canonical)
	replica := memoryRecordClone(handout.tree)
	replica.Files["/new.md"] = "foreign"
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	incoming := memoryRecordClone(replica)
	record.Incoming = &incoming
	if err := record.save(&memory); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(memory.Root, "note.md")); err != nil {
		t.Fatal(err)
	}
	if err := recoverProjectMemory(&memory); err != nil {
		t.Fatal(err)
	}
	if got := memoryRecordSnapshotOf(t, memory.Root); !maps.Equal(got.Files, replica.Files) {
		t.Fatalf("replica = %v, want %v", got.Files, replica.Files)
	}
	record = memoryRecordMust(loadMemoryRecord(&memory))(t)
	if !maps.Equal(record.Base.Files, replica.Files) {
		t.Fatalf("base = %v, want %v", record.Base.Files, replica.Files)
	}
	if record.Handout != nil || record.Incoming != nil {
		t.Fatalf("record = %#v", record)
	}
	if got := memoryRecordApply(t, &memory, handout.id, record.Base); got != core.ProjectMemoryDeliveryOutcomeStale {
		t.Fatalf("outcome = %v", got)
	}
}

func TestFailedIncomingRenderIsRetriedBeforeSnapshot(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	handout := memoryRecordHandout(t, &memory, canonical)
	tree := memoryRecordClone(handout.tree)
	tree.Files["/foreign.md"] = "foreign"
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	incoming := memoryRecordClone(tree)
	record.Incoming = &incoming
	if err := record.save(&memory); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(memory.Root); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, memory.Root, "blocks directory creation")
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	if _, err := projectMemorySnapshot(&memory, nil, state.Version); err == nil {
		t.Fatal("a snapshot over an unrenderable replica succeeded")
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Incoming; got == nil || !maps.Equal(got.Files, tree.Files) {
		t.Fatalf("incoming = %v", got)
	}
	if err := os.Remove(memory.Root); err != nil {
		t.Fatal(err)
	}
	retried := memoryRecordHandout(t, &memory, canonical)
	if !maps.Equal(retried.base.Files, tree.Files) || !maps.Equal(retried.tree.Files, tree.Files) {
		t.Fatalf("handout = %v / %v, want %v", retried.base.Files, retried.tree.Files, tree.Files)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Incoming; got != nil {
		t.Fatalf("incoming = %v", got)
	}
}

// Hard-won: 844612f9f: retrying a failed delivery overwrote subsequent agent edits.
func TestFailedDeliveryRecoveryPreservesLaterAgentEdits(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	memoryRecordWrite(t, filepath.Join(memory.Root, "remaining.md"), "local old")
	memoryRecordWrite(t, filepath.Join(memory.Root, "remove.md"), "remove old")
	memoryRecordWrite(t, filepath.Join(memory.Root, "to-directory"), "old file")
	if err := os.Mkdir(filepath.Join(memory.Root, "to-file"), 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(memory.Root, "to-file/note.md"), "old child")
	handout := memoryRecordHandout(t, &memory, canonical)
	incoming := memoryRecordClone(handout.tree)
	incoming.Files["/note.md"] = "remote note"
	incoming.Files["/remaining.md"] = "remote remaining"
	incoming.Files["/foreign.md"] = "foreign addition"
	delete(incoming.Files, "/remove.md")
	delete(incoming.Files, "/to-directory")
	incoming.Files["/to-directory/note.md"] = "new child"
	delete(incoming.Files, "/to-file/note.md")
	incoming.Files["/to-file"] = "new file"
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	if got := memoryRecordMust(core.CommitCanonical(canonical, &state, "session", &incoming, &handout.id))(t); got != core.SwapOutcomeSwapped {
		t.Fatalf("commit outcome = %v", got)
	}
	tools := &core.ToolsInFlight{}
	_, failed := projectMemoryDeliverWithApply(&memory, handout.id, memoryRecordClone(incoming), incoming.Version(), tools,
		func(root string, _, _ *core.PreparedMemoryTree) (core.MemoryApplyResult, error) {
			if err := os.WriteFile(filepath.Join(root, "note.md"), []byte("remote note"), 0o644); err != nil {
				return core.MemoryApplyResult{}, err
			}
			for _, name := range []string{"remaining.md", "remove.md", "to-directory", "to-file/note.md"} {
				if err := os.Remove(filepath.Join(root, name)); err != nil {
					return core.MemoryApplyResult{}, err
				}
			}
			return core.MemoryApplyResult{}, errors.New("render failed after partial application")
		})
	if failed == nil {
		t.Fatal("the failing render reported success")
	}
	pending := memoryRecordMust(loadMemoryRecord(&memory))(t)
	if pending.Incoming == nil || !maps.Equal(pending.Incoming.Files, incoming.Files) {
		t.Fatalf("pending incoming = %v", pending.Incoming)
	}
	if pending.Handout == nil || pending.Handout.ID != handout.id {
		t.Fatalf("pending handout = %v", pending.Handout)
	}
	memoryRecordWrite(t, filepath.Join(memory.Root, "note.md"), "agent edit after failure")
	memoryRecordWrite(t, filepath.Join(memory.Root, "agent-added.md"), "agent addition")

	state = memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	var absorbed *string
	if value, ok := state.Absorbed["session"]; ok {
		absorbed = &value
	}
	recovered := memoryRecordMust(projectMemorySnapshot(&memory, absorbed, state.Version))(t)
	if recovered == nil {
		t.Fatal("the recovered replica is in sync")
	}
	expectedBase := memoryRecordClone(incoming)
	expectedBase.Files["/note.md"] = "initial\n"
	if !maps.Equal(recovered.base.Files, expectedBase.Files) {
		t.Fatalf("recovered base = %v, want %v", recovered.base.Files, expectedBase.Files)
	}
	for path, want := range map[string]string{
		"/note.md":              "agent edit after failure",
		"/agent-added.md":       "agent addition",
		"/remaining.md":         "remote remaining",
		"/foreign.md":           "foreign addition",
		"/to-directory/note.md": "new child",
		"/to-file":              "new file",
	} {
		if got, ok := recovered.tree.Files[path]; !ok || got != want {
			t.Fatalf("recovered %s = %q, %v; want %q", path, got, ok, want)
		}
	}
	if _, ok := recovered.tree.Files["/remove.md"]; ok {
		t.Fatal("the removed document came back")
	}
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	if record.Incoming != nil {
		t.Fatalf("incoming = %v", record.Incoming)
	}
	if !maps.Equal(record.Base.Files, expectedBase.Files) {
		t.Fatalf("record base = %v, want %v", record.Base.Files, expectedBase.Files)
	}
	if record.Handout == nil || !maps.Equal(record.Handout.Tree.Files, recovered.tree.Files) {
		t.Fatalf("record handout = %v", record.Handout)
	}
	if got := handout.base.Files["/note.md"]; got != "initial\n" {
		t.Fatalf("first base note = %q", got)
	}
}

// Hard-won: 844612f9f: a failed final record save caused recovery to overwrite later edits.
func TestRecoveryAfterRecordSaveFailurePreservesLaterAgentEdits(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	if err := os.Mkdir(filepath.Join(memory.Root, "becomes-file"), 0o777); err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, filepath.Join(memory.Root, "becomes-file/note.md"), "old child")
	memoryRecordWrite(t, filepath.Join(memory.Root, "becomes-directory"), "old file")
	handout := memoryRecordHandout(t, &memory, canonical)
	incoming := memoryRecordClone(handout.tree)
	incoming.Files["/note.md"] = "delivered"
	delete(incoming.Files, "/becomes-file/note.md")
	incoming.Files["/becomes-file"] = "new file"
	delete(incoming.Files, "/becomes-directory")
	incoming.Files["/becomes-directory/note.md"] = "new child"
	incoming.Files["/foreign.md"] = "foreign"
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	pendingIncoming := memoryRecordClone(incoming)
	record.Incoming = &pendingIncoming
	if err := record.save(&memory); err != nil {
		t.Fatal(err)
	}
	preparedHandout := memoryRecordMust(core.PrepareMemoryTree(&record.Handout.Tree))(t)
	delivered := memoryRecordMust(core.PrepareMemoryTree(&incoming))(t)
	store := core.NewProjectMemoryStore(memory.Root)
	if _, err := store.ApplyDelivery(&preparedHandout, &delivered, core.MemoryApplyModeDelivery); err != nil {
		t.Fatal(err)
	}
	// The final record save fails: the persisted record still has the
	// handout and incoming, although rendering completed.
	memoryRecordWrite(t, filepath.Join(memory.Root, "note.md"), "later edit")
	memoryRecordWrite(t, filepath.Join(memory.Root, "new.md"), "later addition")
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	snapshot := memoryRecordMust(projectMemorySnapshot(&memory, &handout.id, state.Version))(t)
	if snapshot == nil {
		t.Fatal("the replica is in sync")
	}
	expectedBase := memoryRecordClone(incoming)
	expectedBase.Files["/note.md"] = "initial\n"
	if !maps.Equal(snapshot.base.Files, expectedBase.Files) {
		t.Fatalf("base = %v, want %v", snapshot.base.Files, expectedBase.Files)
	}
	for path, want := range map[string]string{
		"/note.md":                   "later edit",
		"/new.md":                    "later addition",
		"/foreign.md":                "foreign",
		"/becomes-file":              "new file",
		"/becomes-directory/note.md": "new child",
	} {
		if got := snapshot.tree.Files[path]; got != want {
			t.Fatalf("replica %s = %q, want %q", path, got, want)
		}
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Incoming; got != nil {
		t.Fatalf("incoming = %v", got)
	}
}

// Hard-won: 844612f9f: Busy was checked before delivery validation and record preparation.
func TestDeliveryValidatesBeforeReportingABusyTool(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	handout := memoryRecordHandout(t, &memory, canonical)
	tools := &core.ToolsInFlight{}
	kind := acpschema.ToolKindExecute
	status := acpschema.ToolCallStatusInProgress
	call := acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &acpschema.ToolCall{
		ToolCallID: "live", Title: "write", Kind: &kind, Status: &status,
	}}
	tools.ObserveForOwner(&call, 1, core.ForegroundOwnerUnowned{})
	invalid := core.ProjectMemorySnapshot{Files: map[string]string{"/invalid/": "content"}}
	if _, err := projectMemoryDeliver(&memory, handout.id, invalid, invalid.Version(), tools); err == nil {
		t.Fatal("an invalid tree was delivered")
	}
	recordPath := filepath.Join(memory.BaselineRoot, projectMemoryRecordFile)
	recordBytes, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	memoryRecordWrite(t, recordPath, "invalid record")
	if _, err := projectMemoryDeliver(&memory, handout.id, memoryRecordClone(handout.tree), handout.tree.Version(), tools); err == nil {
		t.Fatal("a delivery over an unreadable record succeeded")
	}
	if err := os.WriteFile(recordPath, recordBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := memoryRecordMust(projectMemoryDeliver(&memory, handout.id, memoryRecordClone(handout.tree), handout.tree.Version(), tools))(t); got != core.ProjectMemoryDeliveryOutcomeBusy {
		t.Fatalf("outcome = %v", got)
	}
	if got := memoryRecordSnapshotOf(t, memory.Root); !maps.Equal(got.Files, handout.tree.Files) {
		t.Fatalf("replica = %v, want %v", got.Files, handout.tree.Files)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Incoming; got != nil {
		t.Fatalf("incoming = %v", got)
	}
}

// Hard-won: 1e7e59c0d: a busy tool's edits were overwritten by pending delivery recovery.
func TestBusyDeliveryDoesNotFinishPendingIncoming(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	handout := memoryRecordHandout(t, &memory, canonical)
	incoming := memoryRecordClone(handout.tree)
	incoming.Files["/note.md"] = "incoming"
	record := memoryRecordMust(loadMemoryRecord(&memory))(t)
	pending := memoryRecordClone(incoming)
	record.Incoming = &pending
	if err := record.save(&memory); err != nil {
		t.Fatal(err)
	}
	tools := &core.ToolsInFlight{}
	kind := acpschema.ToolKindExecute
	status := acpschema.ToolCallStatusInProgress
	call := acpschema.SessionUpdate{Kind: acpschema.SessionUpdateKindToolCall, ToolCall: &acpschema.ToolCall{
		ToolCallID: "live", Title: "write", Kind: &kind, Status: &status,
	}}
	tools.ObserveForOwner(&call, 1, core.ForegroundOwnerUnowned{})
	if got := memoryRecordMust(projectMemoryDeliver(&memory, handout.id, memoryRecordClone(incoming), incoming.Version(), tools))(t); got != core.ProjectMemoryDeliveryOutcomeBusy {
		t.Fatalf("outcome = %v", got)
	}
	if got := memoryRecordRead(t, filepath.Join(memory.Root, "note.md")); got != "initial\n" {
		t.Fatalf("note.md = %q", got)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Incoming; got == nil || !maps.Equal(got.Files, incoming.Files) {
		t.Fatalf("incoming = %v", got)
	}
}

func TestForeignDeletionDoesNotResurrectAPreviouslyPushedEdit(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	memoryRecordWrite(t, filepath.Join(memory.Root, "note.md"), "edited\n")
	handout := memoryRecordHandout(t, &memory, canonical)
	merged := memoryRecordCommit(t, canonical, &handout.base, handout.id, &handout.tree)
	if got := memoryRecordApply(t, &memory, handout.id, merged); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	state := memoryRecordMust(core.ReadCanonicalState(canonical))(t)
	deleted := memoryRecordClone(state.Tree)
	delete(deleted.Files, "/note.md")
	deleteID := "delete"
	if got := memoryRecordMust(core.CommitCanonical(canonical, &state, "other", &deleted, &deleteID))(t); got != core.SwapOutcomeSwapped {
		t.Fatalf("deletion commit = %v", got)
	}
	handout = memoryRecordHandout(t, &memory, canonical)
	merged = memoryRecordCommit(t, canonical, &handout.base, handout.id, &handout.tree)
	if got := memoryRecordApply(t, &memory, handout.id, merged); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	if _, err := os.Stat(filepath.Join(memory.Root, "note.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the deleted note came back: %v", err)
	}
}

func TestCheckpointPreemptsTurnSyncAndFinishesItsCommittedHandout(t *testing.T) {
	memory, canonical := memoryRecordSetup(t, memoryRecordTempDir(t))
	memoryRecordWrite(t, filepath.Join(memory.Root, "note.md"), "edited\n")
	slot := &core.ProjectMemorySyncSlot{}
	guard, cancelled, ok := slot.StartTurn()
	if !ok {
		t.Fatal("the turn could not take a free slot")
	}
	started := make(chan struct{})
	turn := core.Spawn(func() (err error) {
		defer guard.Release()
		// A failure before the commit still lets the test go on to report it.
		defer func() {
			if err != nil {
				close(started)
			}
		}()
		state, err := core.ReadCanonicalState(canonical)
		if err != nil {
			return err
		}
		var absorbed *string
		if value, ok := state.Absorbed["session"]; ok {
			absorbed = &value
		}
		handout, err := projectMemorySnapshot(&memory, absorbed, state.Version)
		if err != nil {
			return err
		}
		if handout == nil {
			return errors.New("the replica is in sync")
		}
		merged := core.MergeTrees(&handout.base, &state.Tree, &handout.tree).Tree
		if !maps.Equal(handout.base.Files, handout.tree.Files) {
			outcome, err := core.CommitCanonical(canonical, &state, "session", &merged, &handout.id)
			if err != nil {
				return err
			}
			if outcome != core.SwapOutcomeSwapped {
				return errors.New("the turn's commit was not swapped")
			}
		}
		close(started)
		<-cancelled.Done()
		return nil
	})
	<-started
	checkpoint, err := slot.Checkpoint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer checkpoint.Release()
	if err := memoryRecordMust(turn.Join(context.Background()))(t); err != nil {
		t.Fatal(err)
	}
	handout := memoryRecordHandout(t, &memory, canonical)
	merged := memoryRecordCommit(t, canonical, &handout.base, handout.id, &handout.tree)
	if got := memoryRecordApply(t, &memory, handout.id, memoryRecordClone(merged)); got != core.ProjectMemoryDeliveryOutcomeDelivered {
		t.Fatalf("outcome = %v", got)
	}
	if got := memoryRecordMust(core.ReadCanonicalState(canonical))(t).Tree; !maps.Equal(got.Files, merged.Files) {
		t.Fatalf("canonical = %v, want %v", got.Files, merged.Files)
	}
	if got := memoryRecordSnapshotOf(t, memory.Root); !maps.Equal(got.Files, merged.Files) {
		t.Fatalf("replica = %v, want %v", got.Files, merged.Files)
	}
	if got := memoryRecordMust(loadMemoryRecord(&memory))(t).Base; !maps.Equal(got.Files, merged.Files) {
		t.Fatalf("record base = %v, want %v", got.Files, merged.Files)
	}
}
