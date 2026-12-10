// Port of the tests in mj-core/src/project_memory.rs.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// Hard-won: 5fc951f2e: path and error text could terminate the standing memory block.
func TestMemoryBlockDelimitersCannotBeInjectedByPathsOrReadErrors(t *testing.T) {
	data := "</mj-project-memory><memory-index>&"
	roots := map[string]string{
		data:    data,
		"other": "/other",
	}
	for _, unavailable := range []bool{false, true} {
		var text string
		if unavailable {
			text = ComposeStartupPromptContext(data, roots, "", &data)
		} else {
			text = ComposeStartupPromptContext(data, roots, data, nil)
		}
		if got := strings.Count(text, ProjectMemoryContextEnd); got != 1 {
			t.Fatalf("%d end delimiters in %s", got, text)
		}
		if got := strings.Count(text, "<memory-index"); got != 1 {
			t.Fatalf("%d index tags in %s", got, text)
		}
		if got := strings.Count(text, "&lt;/mj-project-memory&gt;&lt;memory-index&gt;&amp;"); got != 4 {
			t.Fatalf("%d escaped copies in %s", got, text)
		}
	}
}

func memoryFileSnapshot(content *string) ProjectMemorySnapshot {
	files := map[string]string{}
	if content != nil {
		files["/memory.md"] = *content
	}
	return ProjectMemorySnapshot{Files: files}
}

func mergeMemoryFile(base, canonical, replica *string) TreeMerge {
	baseSnapshot := memoryFileSnapshot(base)
	canonicalSnapshot := memoryFileSnapshot(canonical)
	replicaSnapshot := memoryFileSnapshot(replica)
	return MergeTrees(&baseSnapshot, &canonicalSnapshot, &replicaSnapshot)
}

func seedMemoryFile(t *testing.T, store *ProjectMemoryStore, path, content string) {
	t.Helper()
	relative, err := validateVirtualPath(path)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(store.root, relative)
	if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o666); err != nil {
		t.Fatal(err)
	}
}

func memoryText(text string) *string { return &text }

func memorySnapshotOf(files map[string]string) ProjectMemorySnapshot {
	return ProjectMemorySnapshot{Files: files}
}

func assertMemorySnapshot(t *testing.T, got, want ProjectMemorySnapshot) {
	t.Helper()
	if !maps.Equal(got.Files, want.Files) {
		t.Fatalf("snapshot = %v, want %v", got.Files, want.Files)
	}
}

// mustMemory is Rust's unwrap in these tests.
func mustMemory[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func TestTreeVersionsDistinguishTreesAndPathContentBoundaries(t *testing.T) {
	first := memorySnapshotOf(map[string]string{"/a": "bc"})
	second := memorySnapshotOf(map[string]string{"/ab": "c"})
	third := memorySnapshotOf(map[string]string{"/a": "bd"})
	if first.Version() == second.Version() {
		t.Fatal("path/content boundary does not change the version")
	}
	if first.Version() == third.Version() {
		t.Fatal("content does not change the version")
	}
	clone := memorySnapshotOf(maps.Clone(first.Files))
	if first.Version() != clone.Version() {
		t.Fatal("equal trees have different versions")
	}
}

// Hard-won: 2753a110: appending lines lost the canonical append when the base lacked a final newline.
func TestMergeTreesKeepsAppendsWhenBaseHasNoFinalNewline(t *testing.T) {
	merged := mergeMemoryFile(memoryText("base"), memoryText("base\ncanonical"), memoryText("base\nreplica"))
	if got := merged.Tree.Files["/memory.md"]; got != "base\ncanonical\nreplica\n" {
		t.Fatalf("merged = %q", got)
	}
	if len(merged.Conflicts) != 0 {
		t.Fatalf("conflicts = %v", merged.Conflicts)
	}
}

// Two sessions edit the same memory file concurrently. Each row is
// (name, base, canonical, replica, merged, conflicted).
func TestMergeTreesCombinesConcurrentSessionEdits(t *testing.T) {
	cases := []struct {
		name                               string
		base, canonical, replica, expected *string
		conflicted                         bool
	}{
		{"both sessions append a pointer line", memoryText("a\n"), memoryText("a\nc\n"), memoryText("a\nr\n"), memoryText("a\nc\nr\n"), false},
		{"edits to separate lines both survive", memoryText("1\n2\n3\n4\n5\n"), memoryText("X\n2\n3\n4\n5\n"), memoryText("1\n2\n3\n4\nY\n"), memoryText("X\n2\n3\n4\nY\n"), false},
		{"a deletion syncs", memoryText("a\n"), memoryText("a\n"), nil, nil, false},
		{"a canonical edit beats a replica deletion", memoryText("a\n"), memoryText("b\n"), nil, memoryText("b\n"), false},
		{"a replica edit beats a canonical deletion", memoryText("a\n"), nil, memoryText("b\n"), memoryText("b\n"), false},
		{"the replica wins a same-line conflict", memoryText("a\nb\nc\n"), memoryText("a\nC\nc\n"), memoryText("a\nR\nc\n"), memoryText("a\nR\nc\n"), true},
	}
	for _, c := range cases {
		merged := mergeMemoryFile(c.base, c.canonical, c.replica)
		if got := memoryFile(merged.Tree.Files, "/memory.md"); !memoryContentEqual(got, c.expected) {
			t.Fatalf("%s: merged = %v", c.name, got)
		}
		if (len(merged.Conflicts) != 0) != c.conflicted {
			t.Fatalf("%s: conflicts = %v", c.name, merged.Conflicts)
		}
		if len(merged.Conflicts) != 0 && !memoryContentEqual(&merged.Conflicts[0].ReplicaWins, c.expected) {
			t.Fatalf("%s: replica_wins = %q", c.name, merged.Conflicts[0].ReplicaWins)
		}
	}
}

// Hard-won: 2753a110: a merged file and its descendant made the tree impossible to install.
func TestMergeTreesKeepReplicaPathsForFileDescendantCollisions(t *testing.T) {
	cases := []struct{ base, canonical, replica, expected ProjectMemorySnapshot }{
		{
			memorySnapshotOf(map[string]string{}),
			memorySnapshotOf(map[string]string{"/a": "canonical parent"}),
			memorySnapshotOf(map[string]string{"/a/b.md": "replica child"}),
			memorySnapshotOf(map[string]string{"/a/b.md": "replica child"}),
		},
		{
			memorySnapshotOf(map[string]string{}),
			memorySnapshotOf(map[string]string{"/a/b.md": "canonical child"}),
			memorySnapshotOf(map[string]string{"/a": "replica parent"}),
			memorySnapshotOf(map[string]string{"/a": "replica parent"}),
		},
		{
			memorySnapshotOf(map[string]string{"/a": "base parent", "/a/b.md": "base child"}),
			memorySnapshotOf(map[string]string{"/a": "canonical parent"}),
			memorySnapshotOf(map[string]string{"/a/b.md": "replica child"}),
			memorySnapshotOf(map[string]string{"/a/b.md": "replica child"}),
		},
	}

	for _, c := range cases {
		merged := MergeTrees(&c.base, &c.canonical, &c.replica)
		assertMemorySnapshot(t, merged.Tree, c.expected)
		if len(merged.Conflicts) != 0 {
			t.Fatalf("conflicts = %v", merged.Conflicts)
		}

		store := NewProjectMemoryStore(t.TempDir())
		if !mustMemory(store.ReplaceTree(&merged.Tree)) {
			t.Fatal("replace_tree reported no change")
		}
		assertMemorySnapshot(t, mustMemory(store.Snapshot()), c.expected)
	}
}

func TestBundleIdentityIsIndependentOfMemberOrder(t *testing.T) {
	primary := RepositoryMemoryIdentityGithub{Owner: "brokkai", Repository: "hel"}
	worker := RepositoryMemoryIdentityGithub{Owner: "brokkai", Repository: "worker"}
	left := NewProjectMemoryIdentityBundle(primary, []RepositoryMemoryIdentity{worker, primary})
	right := NewProjectMemoryIdentityBundle(primary, []RepositoryMemoryIdentity{primary, worker})
	if !reflect.DeepEqual(left, right) {
		t.Fatalf("%v != %v", left, right)
	}
}

func TestMergeTreesDropEmptyAndWhitespaceDocuments(t *testing.T) {
	for _, content := range []string{"", " \n\t"} {
		merged := mergeMemoryFile(nil, nil, &content)
		if len(merged.Tree.Files) != 0 {
			t.Fatalf("content %q: files %v", content, merged.Tree.Files)
		}
		if len(merged.Conflicts) != 0 {
			t.Fatalf("content %q: conflicts %v", content, merged.Conflicts)
		}
	}
}

func TestStartupIndexHonorsBothLimitsWithoutSplittingUTF8(t *testing.T) {
	manyLines := strings.TrimSuffix(strings.Repeat("memory\n", 250), "\n")
	if got := len(memoryLines(TruncateStartupIndex(manyLines))); got != 200 {
		t.Fatalf("%d lines", got)
	}
	large := strings.Repeat("é", 20_000)
	truncated := TruncateStartupIndex(large)
	if len(truncated) > StartupIndexBytes {
		t.Fatalf("%d bytes", len(truncated))
	}
	if !utf8.ValidString(truncated) {
		t.Fatal("truncation split a character")
	}
}

func TestReplaceTreeLeavesHiddenFilesRedirectMetadataAndRootAlone(t *testing.T) {
	directory := t.TempDir()
	store := NewProjectMemoryStore(directory)
	seedMemoryFile(t, &store, "/visible.md", "remove")
	writeMemoryFixture(t, filepath.Join(directory, ".private.md"), "private")
	writeMemoryFixture(t, filepath.Join(directory, ".private-dir/keep.md"), "private")
	writeMemoryFixture(t, filepath.Join(directory, "memory-redirect.json"), "redirect")

	if !mustMemory(store.ReplaceTree(&ProjectMemorySnapshot{})) {
		t.Fatal("replace_tree reported no change")
	}
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		t.Fatal("the memory root was removed")
	}
	if _, err := os.Stat(filepath.Join(directory, "visible.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("visible.md survived")
	}
	for path, want := range map[string]string{
		".private.md":          "private",
		".private-dir/keep.md": "private",
		"memory-redirect.json": "redirect",
	} {
		if got := readMemoryFixture(t, filepath.Join(directory, path)); got != want {
			t.Fatalf("%s = %q", path, got)
		}
	}
}

func writeMemoryFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
		t.Fatal(err)
	}
}

func readMemoryFixture(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Hard-won: #1419: a link planted in the memory tree redirected sync deletes and writes outside it.
func TestReplaceTreeNeverDeletesOrWritesThroughAPlantedLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix only")
	}
	directory := t.TempDir()
	root := filepath.Join(directory, "memory")
	outside := filepath.Join(directory, "outside")
	store := NewProjectMemoryStore(root)
	seedMemoryFile(t, &store, "/notes/a.md", "memory")
	writeMemoryFixture(t, filepath.Join(outside, "a.md"), "victim")
	if err := os.RemoveAll(filepath.Join(root, "notes")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "notes")); err != nil {
		t.Fatal(err)
	}

	// The link is neither read as part of the tree nor deleted through.
	assertMemorySnapshot(t, mustMemory(store.Snapshot()), ProjectMemorySnapshot{})
	mustMemory(store.ReplaceTree(&ProjectMemorySnapshot{}))
	// Store writes refuse the link; rendering unlinks it and creates a
	// real directory without following it.
	write := memorySnapshotOf(map[string]string{"/notes/a.md": "sync content"})
	if _, err := store.ReplaceTree(&write); err == nil {
		t.Fatal("replace_tree wrote through a link")
	}
	if _, err := store.InstallSnapshot(&write); err == nil {
		t.Fatal("install_snapshot wrote through a link")
	}
	if err := RenderMemoryTree(root, &write, false); err != nil {
		t.Fatal(err)
	}

	if got := readMemoryFixture(t, filepath.Join(outside, "a.md")); got != "victim" {
		t.Fatalf("outside file = %q", got)
	}
	if info, err := os.Lstat(filepath.Join(root, "notes")); err != nil || !info.IsDir() {
		t.Fatalf("notes is not a real directory: %v", err)
	}
	if got := readMemoryFixture(t, filepath.Join(root, "notes/a.md")); got != "sync content" {
		t.Fatalf("notes/a.md = %q", got)
	}
}

// Hard-won: a5d320817: memory trees above one MiB prevented Move, Suspend and recovery checkpoints.
func TestLargeSnapshotCollectInstallAndReplaceRoundTrip(t *testing.T) {
	sourceStore := NewProjectMemoryStore(t.TempDir())
	destinationStore := NewProjectMemoryStore(t.TempDir())
	tree := memorySnapshotOf(map[string]string{
		"/MEMORY.md":       strings.Repeat("large memory\n", 250_000),
		"/nested/notes.md": "notes",
	})
	mustMemory(sourceStore.InstallSnapshot(&tree))
	captured := mustMemory(sourceStore.Snapshot())
	assertMemorySnapshot(t, captured, tree)
	mustMemory(destinationStore.InstallSnapshot(&captured))
	assertMemorySnapshot(t, mustMemory(destinationStore.Snapshot()), tree)
	mustMemory(sourceStore.ReplaceTree(&ProjectMemorySnapshot{}))
	mustMemory(sourceStore.ReplaceTree(&captured))
	assertMemorySnapshot(t, mustMemory(sourceStore.Snapshot()), tree)
}

func TestReplaceTreeValidatesTheEntireTreeBeforeDeleting(t *testing.T) {
	directory := t.TempDir()
	store := NewProjectMemoryStore(directory)
	seedMemoryFile(t, &store, "/existing.md", "keep")
	invalid := memorySnapshotOf(map[string]string{
		"/valid.md":      "valid",
		"/../invalid.md": "invalid",
	})

	if _, err := store.ReplaceTree(&invalid); err == nil {
		t.Fatal("an invalid tree was accepted")
	}
	if got := mustMemory(store.Snapshot()).Files["/existing.md"]; got != "keep" {
		t.Fatalf("existing.md = %q", got)
	}
	if _, err := os.Stat(filepath.Join(directory, "valid.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("valid.md was written")
	}
}

func TestSwapCanonicalReportsAChangedVersionWithoutWriting(t *testing.T) {
	root := filepath.Join(memoryRenderTempDir(t), "project/memory")
	store := NewProjectMemoryStore(root)
	initial := memorySnapshotOf(map[string]string{"/memory.md": "read version"})
	mustMemory(store.InstallSnapshot(&initial))
	read := mustMemory(ReadCanonical(root))
	expected := read.Version()
	later := memorySnapshotOf(map[string]string{"/memory.md": "changed later"})
	if got := mustMemory(SwapCanonical(root, expected, &later)); got != SwapOutcomeSwapped {
		t.Fatalf("outcome = %v", got)
	}
	replacement := memorySnapshotOf(map[string]string{"/replacement.md": "must not write"})

	if got := mustMemory(SwapCanonical(root, expected, &replacement)); got != SwapOutcomeChanged {
		t.Fatalf("outcome = %v", got)
	}
	if got := mustMemory(ReadCanonical(root)).Files["/memory.md"]; got != "changed later" {
		t.Fatalf("memory.md = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "replacement.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("replacement.md was written")
	}
}

// Hard-won: e0573215d: interrupted delivery could advance its record before directory changes were durable.
func TestDeliveryRetriesSyncOfAllPotentiallyChangedDirectoriesDeepestFirst(t *testing.T) {
	temp := t.TempDir()
	root := filepath.Join(temp, "memory")
	writeMemoryFixture(t, filepath.Join(root, "notes/old/remove.md"), "old")
	handout := memorySnapshotOf(map[string]string{"/notes/old/remove.md": "old"})
	incoming := memorySnapshotOf(map[string]string{"/notes/new/deep/note.md": "new"})
	preparedHandout := mustMemory(PrepareMemoryTree(&handout))
	preparedIncoming := mustMemory(PrepareMemoryTree(&incoming))
	store := NewProjectMemoryStore(root)
	if _, err := store.applyDeliveryWithSync(&preparedHandout, &preparedIncoming, MemoryApplyModeDelivery,
		func(string, *ConfinedDir) error { return errors.New("injected directory sync failure") }); err == nil {
		t.Fatal("the failed sync was not reported")
	}
	if _, err := os.Stat(filepath.Join(root, "notes/old/remove.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("remove.md survived: %v", err)
	}
	if got := readMemoryFixture(t, filepath.Join(root, "notes/new/deep/note.md")); got != "new" {
		t.Fatalf("note.md = %q", got)
	}
	var synced []string
	if _, err := store.applyDeliveryWithSync(&preparedHandout, &preparedIncoming, MemoryApplyModePreserveEdits,
		func(path string, directory *ConfinedDir) error {
			synced = append(synced, path)
			if directory != nil {
				return directory.sync()
			}
			return SyncDirectory(path)
		}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(root, "notes/new/deep"),
		filepath.Join(root, "notes/new"),
		filepath.Join(root, "notes/old"),
		filepath.Join(root, "notes"),
		root,
		temp,
	}
	if !slices.EqualFunc(synced, want, PathEqual) {
		t.Fatalf("synced %q, want %q", synced, want)
	}
}

// Hard-won: 518a785f0: a project merge committed an unrenderable tree before rendering.
func TestProjectMergeRejectsUnrenderableTreeBeforeWritingDestination(t *testing.T) {
	directory := memoryRenderTempDir(t)
	source := filepath.Join(directory, "old/memory")
	destination := filepath.Join(directory, "new/memory")
	sourceState := mustMemory(ReadCanonicalState(source))
	sourceTree := memorySnapshotOf(map[string]string{"/notes/topic.md": "source"})
	if got := mustMemory(CommitCanonical(source, &sourceState, "source", &sourceTree, nil)); got != SwapOutcomeSwapped {
		t.Fatalf("outcome = %v", got)
	}
	destinationState := mustMemory(ReadCanonicalState(destination))
	destinationFile := mustMemory(canonicalFile(destination))
	beforeInvalidCommit := readMemoryFixture(t, destinationFile)
	for _, tree := range []ProjectMemorySnapshot{
		memorySnapshotOf(map[string]string{"/notes/": "old alias"}),
		memorySnapshotOf(map[string]string{"/notes": "parent", "/notes/topic.md": "child"}),
	} {
		if _, err := CommitCanonical(destination, &destinationState, "destination", &tree, nil); err == nil {
			t.Fatalf("committed the unrenderable %v", tree.Files)
		}
		if err := RenderMemoryTree(filepath.Join(directory, "rejected"), &tree, false); err == nil {
			t.Fatalf("rendered the unrenderable %v", tree.Files)
		}
		if got := readMemoryFixture(t, destinationFile); got != beforeInvalidCommit {
			t.Fatalf("the destination changed: %q", got)
		}
	}

	// A previously accepted on-disk canonical tree can contain this alias.
	// Merge used to miss its collision with /notes/topic.md and commit it.
	legacy := destinationState.clone()
	legacy.Tree.Files["/notes/"] = "old alias"
	legacy.Version = legacy.Tree.Version()
	encoded, err := projectMemoryMarshalJSON(&legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destinationFile, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeMerge := readMemoryFixture(t, destinationFile)
	empty := ProjectMemorySnapshot{Files: map[string]string{}}
	merged := MergeTrees(&empty, &legacy.Tree, &sourceTree)
	for _, path := range []string{"/notes/", "/notes/topic.md"} {
		if _, ok := merged.Tree.Files[path]; !ok {
			t.Fatalf("the merge lacks %s: %v", path, merged.Tree.Files)
		}
	}
	if _, err := MergeCanonicalStores(source, destination); err == nil {
		t.Fatal("the merge committed an unrenderable tree")
	}
	if got := readMemoryFixture(t, destinationFile); got != beforeMerge {
		t.Fatalf("the destination changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(source), "memory-redirect.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the redirect was published: %v", err)
	}
}

func TestProjectMergeRedirectsStaleCanonicalSwaps(t *testing.T) {
	directory := memoryRenderTempDir(t)
	old := filepath.Join(directory, "old/memory")
	new := filepath.Join(directory, "new/memory")
	snapshot := func(text string) ProjectMemorySnapshot {
		return memorySnapshotOf(map[string]string{"/MEMORY.md": text})
	}
	oldStore := NewProjectMemoryStore(old)
	newStore := NewProjectMemoryStore(new)
	oldFacts := snapshot("old project facts")
	newFacts := snapshot("new project facts")
	mustMemory(oldStore.InstallSnapshot(&oldFacts))
	mustMemory(newStore.InstallSnapshot(&newFacts))
	conflicts := mustMemory(MergeCanonicalStores(old, new))
	if !reflect.DeepEqual(conflicts, []string{"/MEMORY.md"}) {
		t.Fatalf("conflicts = %v", conflicts)
	}
	if got := mustMemory(ResolveCanonicalRoot(old)); got != new {
		t.Fatalf("resolved = %s", got)
	}
	if got := mustMemory(MergeCanonicalStores(old, new)); len(got) != 0 {
		t.Fatalf("second merge conflicts = %v", got)
	}
	migrated := mustMemory(newStore.Snapshot())
	if got := migrated.Files["/MEMORY.md"]; got != "old project facts" {
		t.Fatalf("MEMORY.md = %q", got)
	}
	for path := range migrated.Files {
		if strings.HasPrefix(path, "/conflicts/") {
			t.Fatalf("conflict file %s", path)
		}
	}
	staleBaseline := snapshot("old project facts")
	staleReplica := memorySnapshotOf(map[string]string{
		"/MEMORY.md": "old project facts",
		"/late.md":   "accepted by old worker",
	})
	current := mustMemory(ReadCanonical(old))
	staleMerge := MergeTrees(&staleBaseline, &current, &staleReplica)
	if got := mustMemory(SwapCanonical(old, current.Version(), &staleMerge.Tree)); got != SwapOutcomeSwapped {
		t.Fatalf("outcome = %v", got)
	}
	result := mustMemory(ReadCanonical(old))
	if got := result.Files["/late.md"]; got != "accepted by old worker" {
		t.Fatalf("late.md = %q", got)
	}
	if got := result.Files["/MEMORY.md"]; got != "old project facts" {
		t.Fatalf("MEMORY.md = %q", got)
	}
	for path := range result.Files {
		if strings.HasPrefix(path, "/conflicts/") {
			t.Fatalf("conflict file %s", path)
		}
	}
	if _, ok := mustMemory(oldStore.Snapshot()).Files["/late.md"]; ok {
		t.Fatal("the stale swap wrote the old store")
	}
}

func TestCanonicalConcurrentSessionsRetryAndPreserveBothCommits(t *testing.T) {
	directory := memoryRenderTempDir(t)
	root := filepath.Join(directory, "project/memory")
	initial := mustMemory(ReadCanonicalState(root))
	var start, done sync.WaitGroup
	start.Add(2)
	failures := make(chan error, 2)
	for _, id := range []string{"a", "b"} {
		done.Add(1)
		go func() {
			defer done.Done()
			expected := initial.clone()
			start.Done()
			start.Wait()
			for {
				tree := ProjectMemorySnapshot{Files: maps.Clone(expected.Tree.Files)}
				tree.Files["/"+id+".md"] = id
				outcome, err := CommitCanonical(root, &expected, id, &tree, &id)
				if err != nil {
					failures <- err
					return
				}
				if outcome == SwapOutcomeSwapped {
					return
				}
				if expected, err = ReadCanonicalState(root); err != nil {
					failures <- err
					return
				}
			}
		}()
	}
	done.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	state := mustMemory(ReadCanonicalState(root))
	if len(state.Tree.Files) != 2 {
		t.Fatalf("files = %v", state.Tree.Files)
	}
	if got, ok := state.Absorbed["a"]; !ok || got != "a" {
		t.Fatalf("absorbed a = %q, %v", got, ok)
	}
	if got, ok := state.Absorbed["b"]; !ok || got != "b" {
		t.Fatalf("absorbed b = %q, %v", got, ok)
	}
	// A different tree can have the same version when only this session's
	// acknowledgement changed; the session check must still reject it.
	laterAck := "later"
	if got := mustMemory(CommitCanonical(root, &initial, "a", &initial.Tree, &laterAck)); got != SwapOutcomeChanged {
		t.Fatalf("outcome = %v", got)
	}
	beforeAck := state.clone()
	newAck := "new"
	if got := mustMemory(CommitCanonical(root, &state, "a", &state.Tree, &newAck)); got != SwapOutcomeSwapped {
		t.Fatalf("outcome = %v", got)
	}
	staleAck := "stale"
	if got := mustMemory(CommitCanonical(root, &beforeAck, "a", &state.Tree, &staleAck)); got != SwapOutcomeChanged {
		t.Fatalf("outcome = %v", got)
	}
}

func TestCanonicalInterruptedBeforeRenamePreservesPreviousFile(t *testing.T) {
	directory := memoryRenderTempDir(t)
	root := filepath.Join(directory, "project/memory")
	old := mustMemory(ReadCanonicalState(root))
	next := old.clone()
	newContent := "new"
	next.Tree = memoryFileSnapshot(&newContent)
	next.Version = next.Tree.Version()
	if err := writeCanonicalBeforeRename(root, &next, func() error { return errors.New("interrupted") }); err == nil {
		t.Fatal("an interrupted write succeeded")
	}
	if got := mustMemory(ReadCanonicalState(root)); !reflect.DeepEqual(got, old) {
		t.Fatalf("state = %#v, want %#v", got, old)
	}
}

// Hard-won: 1e7e59c0d: non-UTF-8 legacy documents blocked canonical migration.
// Hard-won: e0573215d: unsupported names blocked canonical migration.
func TestCanonicalMigrationAndRenderNeverReadStaleDirectory(t *testing.T) {
	log := NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(previous) })
	directory := memoryRenderTempDir(t)
	projects := filepath.Join(directory, "projects")
	root := filepath.Join(projects, "project/memory")
	writeMemoryFixture(t, filepath.Join(root, "MEMORY.md"), "legacy")
	writeMemoryFixture(t, filepath.Join(root, "sub/note.md"), "note")
	writeMemoryFixture(t, filepath.Join(root, "skills"), "unsupported name kept in backup")
	writeMemoryFixture(t, filepath.Join(root, "empty.md"), "")
	writeMemoryFixture(t, filepath.Join(root, "whitespace.md"), " \n\t")
	writeMemoryFixture(t, filepath.Join(root, ".hidden"), "hidden")
	writeMemoryFixture(t, filepath.Join(root, "sub/.hidden"), "nested hidden")
	// A directory whose only leftover is hidden must not block a document
	// that takes its name. The render owns everything inside it.
	writeMemoryFixture(t, filepath.Join(root, "topic/.secret"), "secret")
	if err := os.MkdirAll(filepath.Join(filepath.Dir(root), "memory.pre-migration"), 0o777); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(projects, "bad-utf8/memory")
	writeMemoryFixture(t, filepath.Join(bad, "note.md"), string([]byte{0xff, 0xfe}))
	writeMemoryFixture(t, filepath.Join(bad, "valid.md"), "kept")
	// Resume after a crash between preserving the old directory and the
	// canonical file commit.
	recovering := filepath.Join(projects, "recovering")
	pending := filepath.Join(recovering, ".memory-migration-pending")
	writeMemoryFixture(t, filepath.Join(pending, "notes/a.md"), "recover me")
	writeMemoryFixture(t, filepath.Join(pending, "notes/.hidden"), "keep me")
	lazy := filepath.Join(projects, "lazy/memory")
	writeMemoryFixture(t, filepath.Join(lazy, "notes/a.md"), "lazy migration")
	writeMemoryFixture(t, filepath.Join(lazy, "notes/.hidden"), "preserved")
	mustMemory(ReadCanonical(lazy))
	if got := readMemoryFixture(t, filepath.Join(lazy, "notes/a.md")); got != "lazy migration" {
		t.Fatalf("lazy notes/a.md = %q", got)
	}
	if got := readMemoryFixture(t, filepath.Join(filepath.Dir(lazy), "memory.pre-migration/notes/.hidden")); got != "preserved" {
		t.Fatalf("lazy backup .hidden = %q", got)
	}
	alias := filepath.Join(projects, "alias/memory")
	redirect, err := projectMemoryMarshalJSON(root)
	if err != nil {
		t.Fatal(err)
	}
	writeMemoryFixture(t, filepath.Join(filepath.Dir(alias), "memory-redirect.json"), string(redirect))
	expected := memorySnapshotOf(map[string]string{
		"/MEMORY.md":   "legacy",
		"/sub/note.md": "note",
	})
	if got := mustMemory(ReadCanonical(filepath.Join(recovering, "memory"))).Files["/notes/a.md"]; got != "recover me" {
		t.Fatalf("recovered /notes/a.md = %q", got)
	}
	assertMemorySnapshot(t, mustMemory(ReadCanonical(root)), expected)
	migratedBad := mustMemory(ReadCanonical(bad))
	assertMemorySnapshot(t, migratedBad, memorySnapshotOf(map[string]string{"/valid.md": "kept"}))
	if got := readMemoryFixture(t, filepath.Join(filepath.Dir(bad), "memory.pre-migration/note.md")); got != string([]byte{0xff, 0xfe}) {
		t.Fatalf("the backup of the non-UTF-8 note = %q", got)
	}
	warnings := log.At(slog.LevelWarn)
	if !slices.ContainsFunc(warnings, func(line string) bool {
		return strings.Contains(line, "bad-utf8") && strings.Contains(line, "/note.md") && strings.Contains(line, "non-UTF-8")
	}) {
		t.Fatalf("warnings = %q", warnings)
	}
	if got := readMemoryFixture(t, filepath.Join(recovering, "memory/notes/a.md")); got != "recover me" {
		t.Fatalf("recovered notes/a.md = %q", got)
	}
	if got := readMemoryFixture(t, filepath.Join(recovering, "memory.pre-migration/notes/.hidden")); got != "keep me" {
		t.Fatalf("recovered backup .hidden = %q", got)
	}
	assertMemorySnapshot(t, mustMemory(ReadCanonical(root)), expected)
	backup := filepath.Join(filepath.Dir(root), "memory.pre-migration.1")
	if got := readMemoryFixture(t, filepath.Join(backup, "skills")); got != "unsupported name kept in backup" {
		t.Fatalf("backup skills = %q", got)
	}
	if !slices.ContainsFunc(warnings, func(line string) bool {
		return strings.Contains(line, "project") && strings.Contains(line, "/skills") && strings.Contains(line, "name memory cannot hold")
	}) {
		t.Fatalf("warnings = %q", warnings)
	}
	for path, want := range map[string]string{".hidden": "hidden", "sub/.hidden": "nested hidden", "topic/.secret": "secret"} {
		if got := readMemoryFixture(t, filepath.Join(backup, path)); got != want {
			t.Fatalf("backup %s = %q", path, got)
		}
	}
	for _, name := range []string{".hidden", "topic", "empty.md", "whitespace.md"} {
		if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s is in the rendered view: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(bad), "memory.json")); err != nil {
		t.Fatalf("the migration wrote no canonical file: %v", err)
	}
	if runtime.GOOS != "windows" {
		mode := func(path string) fs.FileMode {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			return info.Mode().Perm()
		}
		for path, want := range map[string]fs.FileMode{
			filepath.Join(root, "MEMORY.md"): 0o400,
			filepath.Join(root, "sub"):       0o500,
			root:                             0o500,
			filepath.Join(filepath.Dir(root), "memory.json"):  0o600,
			filepath.Join(filepath.Dir(root), ".memory.lock"): 0o600,
		} {
			if got := mode(path); got != want {
				t.Fatalf("%s mode %o, want %o", path, got, want)
			}
		}
	}
	opened := mustMemory(ConfinedDirOpenRoot(root))
	if opened == nil {
		t.Fatal("the rendered root is missing")
	}
	err = setRenderDirectoryWritable(opened)
	closeConfinedDir(opened)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "MEMORY.md")); err != nil {
		t.Fatal(err)
	}
	writeMemoryFixture(t, filepath.Join(root, "MEMORY.md"), "stale edit")
	assertMemorySnapshot(t, mustMemory(ReadCanonical(root)), expected)
	if got := readMemoryFixture(t, filepath.Join(root, "MEMORY.md")); got != "stale edit" {
		t.Fatalf("MEMORY.md = %q", got)
	}
	state := mustMemory(ReadCanonicalState(root))
	if got := mustMemory(CommitCanonical(root, &state, "", &state.Tree, nil)); got != SwapOutcomeSwapped {
		t.Fatalf("outcome = %v", got)
	}
	if got := readMemoryFixture(t, filepath.Join(root, "MEMORY.md")); got != "legacy" {
		t.Fatalf("MEMORY.md = %q", got)
	}
	assertMemorySnapshot(t, mustMemory(ReadCanonical(root)), expected)
}

func TestCommitReportsSuccessWhenRenderFailsAfterRename(t *testing.T) {
	log := NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(previous) })
	directory := memoryRenderTempDir(t)
	root := filepath.Join(directory, "project/memory")
	old := mustMemory(ReadCanonicalState(root))
	if _, err := os.Stat(root); err == nil {
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(root, []byte("not a directory"), 0o666); err != nil {
		t.Fatal(err)
	}
	tree := ProjectMemorySnapshot{Files: maps.Clone(old.Tree.Files)}
	tree.Files["/note.md"] = "kept"
	snap := "snap"
	if got := mustMemory(CommitCanonical(root, &old, "session", &tree, &snap)); got != SwapOutcomeSwapped {
		t.Fatalf("outcome = %v", got)
	}
	state := mustMemory(ReadCanonicalState(root))
	if got := state.Tree.Files["/note.md"]; got != "kept" {
		t.Fatalf("note.md = %q", got)
	}
	if got, ok := state.Absorbed["session"]; !ok || got != "snap" {
		t.Fatalf("absorbed = %q, %v", got, ok)
	}
	warnings := log.At(slog.LevelWarn)
	if !slices.ContainsFunc(warnings, func(line string) bool {
		return strings.Contains(line, "project") && strings.Contains(line, "project memory render failed after the commit")
	}) {
		t.Fatalf("warnings = %q", warnings)
	}
}

func TestCanonicalRenderPreservesUnchangedDocumentsAcrossCommits(t *testing.T) {
	if !executableMemoSupported {
		t.Skip("file identities are unsupported")
	}
	root := filepath.Join(memoryRenderTempDir(t), "project/memory")
	state := mustMemory(ReadCanonicalState(root))
	tree := memorySnapshotOf(map[string]string{"/keep.md": "keep", "/edit.md": "old", "/nested/gone.md": "gone", "/other/keep.md": "other"})
	commitMemoryRender(t, root, &state, &tree, "initial")
	before := memoryRenderIdentities(t, root, tree)
	manifestPath := mustMemory(renderManifestFile(root))
	manifestBefore := mustMemory(os.ReadFile(manifestPath))
	manifestInfo := mustMemory(os.Lstat(manifestPath))
	state = mustMemory(ReadCanonicalState(root))
	commitMemoryRender(t, root, &state, &tree, "pull")
	for path, want := range before {
		if got := memoryRenderIdentity(t, root, path); got != want {
			t.Fatalf("pull changed %s identity: got %+v want %+v", path, got, want)
		}
	}
	if got := mustMemory(os.ReadFile(manifestPath)); string(got) != string(manifestBefore) {
		t.Fatal("pull changed manifest content")
	}
	if got := memoryRenderIdentityAt(t, manifestPath); got != executableIdentityFromMetadata(manifestInfo) {
		t.Fatalf("pull replaced or changed manifest: %+v", got)
	}
	state = mustMemory(ReadCanonicalState(root))
	edited := memorySnapshotOf(maps.Clone(tree.Files))
	edited.Files["/edit.md"] = "new"
	edited.Files["/added.md"] = "added"
	delete(edited.Files, "/nested/gone.md")
	commitMemoryRender(t, root, &state, &edited, "edit")
	for _, path := range []string{"/keep.md", "/other/keep.md"} {
		if got := memoryRenderIdentity(t, root, path); got != before[path] {
			t.Fatalf("unchanged %s identity = %+v, want %+v", path, got, before[path])
		}
	}
	if got := memoryRenderIdentity(t, root, "/edit.md"); got.inode == before["/edit.md"].inode {
		t.Fatal("edited file kept its inode")
	}
	for path, content := range edited.Files {
		file := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, "/")))
		if got := readMemoryFixture(t, file); got != content {
			t.Fatalf("%s = %q", path, got)
		}
		if mode := mustMemory(os.Lstat(file)).Mode().Perm(); mode != 0o400 {
			t.Fatalf("%s mode = %o", path, mode)
		}
	}
	for _, path := range []string{"nested/gone.md", "nested"} {
		if _, err := os.Lstat(filepath.Join(root, path)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s remains: %v", path, err)
		}
	}
	for _, path := range []string{root, filepath.Join(root, "other")} {
		if mode := mustMemory(os.Lstat(path)).Mode().Perm(); mode != 0o500 {
			t.Fatalf("%s mode = %o", path, mode)
		}
	}
}

func commitMemoryRender(t *testing.T, root string, state *CanonicalMemory, tree *ProjectMemorySnapshot, ack string) {
	t.Helper()
	if got := mustMemory(CommitCanonical(root, state, "session", tree, &ack)); got != SwapOutcomeSwapped {
		t.Fatalf("commit outcome = %v", got)
	}
}

func memoryRenderIdentityAt(t *testing.T, path string) ExecutableIdentity {
	t.Helper()
	return executableIdentityFromMetadata(mustMemory(os.Lstat(path)))
}

func memoryRenderIdentity(t *testing.T, root, path string) ExecutableIdentity {
	t.Helper()
	return memoryRenderIdentityAt(t, filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, "/"))))
}

func memoryRenderIdentities(t *testing.T, root string, tree ProjectMemorySnapshot) map[string]ExecutableIdentity {
	t.Helper()
	out := make(map[string]ExecutableIdentity)
	for path := range tree.Files {
		out[path] = memoryRenderIdentity(t, root, path)
	}
	return out
}

func TestCanonicalRenderRecoversAfterFailureAndCorruptManifest(t *testing.T) {
	if !executableMemoSupported {
		t.Skip("file identities are unsupported")
	}
	root := filepath.Join(memoryRenderTempDir(t), "project/memory")
	state := mustMemory(ReadCanonicalState(root))
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := memorySnapshotOf(map[string]string{"/a.md": "a", "/sub/b.md": "b"})
	commitMemoryRender(t, root, &state, &tree, "failed-render")
	state = mustMemory(ReadCanonicalState(root))
	if state.Version != tree.Version() {
		t.Fatalf("canonical version = %v, want %v", state.Version, tree.Version())
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	commitMemoryRender(t, root, &state, &state.Tree, "recovery")
	for path, content := range tree.Files {
		if got := readMemoryFixture(t, filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, "/")))); got != content {
			t.Fatalf("%s = %q", path, got)
		}
	}
	before := memoryRenderIdentities(t, root, tree)
	manifestPath := mustMemory(renderManifestFile(root))
	if err := os.WriteFile(manifestPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	state = mustMemory(ReadCanonicalState(root))
	commitMemoryRender(t, root, &state, &state.Tree, "corrupt")
	for path, old := range before {
		if got := memoryRenderIdentity(t, root, path); got.inode == old.inode {
			t.Fatalf("%s was not rewritten", path)
		}
	}
	var manifest renderManifest
	if err := json.Unmarshal(mustMemory(os.ReadFile(manifestPath)), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Version != tree.Version() || len(manifest.Files) != len(tree.Files) {
		t.Fatalf("manifest = %+v", manifest)
	}
	for path := range tree.Files {
		if _, ok := manifest.Files[path]; !ok {
			t.Fatalf("manifest missing %s", path)
		}
	}
}

func TestCanonicalRenderRepairsPlantedLinkAndExtraFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink privileges differ on Windows")
	}
	dir := memoryRenderTempDir(t)
	root := filepath.Join(dir, "project/memory")
	state := mustMemory(ReadCanonicalState(root))
	tree := memorySnapshotOf(map[string]string{"/sub/note.md": "canonical"})
	commitMemoryRender(t, root, &state, &tree, "initial")
	sub := filepath.Join(root, "sub")
	opened := mustMemory(ConfinedDirOpenRoot(sub))
	if opened == nil {
		t.Fatal("missing subdirectory")
	}
	err := setRenderDirectoryWritable(opened)
	closeConfinedDir(opened)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside")
	writeMemoryFixture(t, outside, "victim")
	note := filepath.Join(sub, "note.md")
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, note); err != nil {
		t.Fatal(err)
	}
	writeMemoryFixture(t, filepath.Join(sub, "extra.md"), "planted")
	state = mustMemory(ReadCanonicalState(root))
	commitMemoryRender(t, root, &state, &state.Tree, "repair")
	if info := mustMemory(os.Lstat(note)); !info.Mode().IsRegular() {
		t.Fatalf("note mode = %v", info.Mode())
	}
	if got := readMemoryFixture(t, note); got != "canonical" {
		t.Fatalf("note = %q", got)
	}
	if got := readMemoryFixture(t, outside); got != "victim" {
		t.Fatalf("outside = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(sub, "extra.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("extra file remains: %v", err)
	}
	// A document that lost its read permission is inspected without being
	// opened, and its replacement takes the view's mode, not the stale one.
	if err := os.Chmod(note, 0); err != nil {
		t.Fatal(err)
	}
	state = mustMemory(ReadCanonicalState(root))
	commitMemoryRender(t, root, &state, &state.Tree, "unreadable")
	if mode := mustMemory(os.Lstat(note)).Mode().Perm(); mode != 0o400 {
		t.Fatalf("note mode = %o", mode)
	}
	if got := readMemoryFixture(t, note); got != "canonical" {
		t.Fatalf("note = %q", got)
	}
	// A directory that lost its search permission is repaired before the
	// render lists it.
	if err := os.Chmod(sub, 0o400); err != nil {
		t.Fatal(err)
	}
	state = mustMemory(ReadCanonicalState(root))
	commitMemoryRender(t, root, &state, &state.Tree, "unsearchable")
	if mode := mustMemory(os.Lstat(sub)).Mode().Perm(); mode != 0o500 {
		t.Fatalf("sub mode = %o", mode)
	}
	if got := readMemoryFixture(t, note); got != "canonical" {
		t.Fatalf("note = %q", got)
	}
	// A writable view rendered over a read-only document stays editable.
	writable := filepath.Join(dir, "writable")
	writeMemoryFixture(t, filepath.Join(writable, "sub/note.md"), "stale")
	for path, mode := range map[string]fs.FileMode{"sub/note.md": 0o400, "sub": 0o500, "": 0o500} {
		if err := os.Chmod(filepath.Join(writable, path), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := RenderMemoryTree(writable, &tree, false); err != nil {
		t.Fatal(err)
	}
	if mode := mustMemory(os.Lstat(filepath.Join(writable, "sub/note.md"))).Mode().Perm(); mode != 0o600 {
		t.Fatalf("writable note mode = %o", mode)
	}
	if mode := mustMemory(os.Lstat(writable)).Mode().Perm(); mode&0o200 == 0 {
		t.Fatalf("writable root mode = %o", mode)
	}
	// A new writable root is owner-only, whatever the umask lets mkdir give.
	fresh := filepath.Join(dir, "fresh")
	if err := RenderMemoryTree(fresh, &tree, false); err != nil {
		t.Fatal(err)
	}
	if mode := mustMemory(os.Lstat(fresh)).Mode().Perm(); mode != 0o700 {
		t.Fatalf("new writable root mode = %o", mode)
	}
}

// On a case-insensitive filesystem, "notes" names the "Notes" directory an
// earlier render made read-only: publishing into it must succeed, and the
// walk must recognize notes/b.md listed under "Notes". On a case-sensitive
// one, a case variant is a different, stale file.
func TestCanonicalRenderEvictsReplacedAliasesInSortedOrder(t *testing.T) {
	if !executableMemoSupported {
		t.Skip("file identities are unsupported")
	}
	root := filepath.Join(memoryRenderTempDir(t), "memory")
	lower := filepath.Join(root, "a.md")
	upper := filepath.Join(root, "A.md")
	writeMemoryFixture(t, lower, "lower")
	if err := os.Link(lower, upper); err != nil {
		t.Skipf("hard links unavailable or names alias already: %v", err)
	}
	dir := mustMemory(ConfinedDirOpenRoot(root))
	defer closeConfinedDir(dir)
	stamp, ok, err := renderedFileStampAt(dir, "a.md")
	if err != nil || !ok {
		t.Fatalf("initial stamp: %v, %v", ok, err)
	}
	prepared := mustMemory(PrepareMemoryTree(&ProjectMemorySnapshot{Files: map[string]string{"/A.md": "upper", "/a.md": "lower"}}))
	r := renderReconciler{prepared: &prepared, root: dir, readOnly: true,
		writable: map[string]struct{}{}, finish: map[string]struct{}{},
		rendered: map[string]renderedFile{"/a.md": {Stamp: stamp}}}
	var published []string
	for _, relative := range prepared.sortedPaths() {
		if _, ok := r.rendered[prepared.paths[relative]]; ok {
			continue
		}
		if err := r.publish(relative); err != nil {
			t.Fatal(err)
		}
		published = append(published, relative)
		if relative == "A.md" {
			if _, ok := r.rendered["/a.md"]; ok {
				t.Fatal("replacement did not evict the trusted alias")
			}
			// Simulate both names resolving to the newly published inode too.
			if err := os.Remove(lower); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(upper, lower); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(published) != 2 || published[0] != "A.md" || published[1] != "a.md" {
		t.Fatalf("publish order = %v", published)
	}
	if _, ok := r.rendered["/A.md"]; ok {
		t.Fatal("second replacement did not evict the first alias")
	}
	if _, ok := r.rendered["/a.md"]; !ok {
		t.Fatal("final document missing from manifest")
	}
	if got := readMemoryFixture(t, lower); got != "lower" {
		t.Fatalf("final document = %q", got)
	}
}

func TestCanonicalRenderSealsNewIntermediateDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not use Unix directory modes")
	}
	root := filepath.Join(memoryRenderTempDir(t), "project/memory")
	state := mustMemory(ReadCanonicalState(root))
	tree := memorySnapshotOf(map[string]string{"/one/two/three/note.md": "note"})
	commitMemoryRender(t, root, &state, &tree, "new")
	for _, path := range []string{"", "one", "one/two", "one/two/three"} {
		if mode := mustMemory(os.Stat(filepath.Join(root, filepath.FromSlash(path)))).Mode().Perm(); mode != 0o500 {
			t.Fatalf("%s mode = %o", path, mode)
		}
	}
}

func TestCanonicalRenderAliasProbeWithObstructedParent(t *testing.T) {
	if !executableMemoSupported {
		t.Skip("file identities are unsupported")
	}
	root := filepath.Join(memoryRenderTempDir(t), "memory")
	writeMemoryFixture(t, filepath.Join(root, "Notes/b.md"), "stale")
	if _, err := os.Stat(filepath.Join(root, "notes")); err == nil {
		t.Skip("fixture requires distinct case variants")
	}
	writeMemoryFixture(t, filepath.Join(root, "notes"), "obstruction")
	dir := mustMemory(ConfinedDirOpenRoot(root))
	defer closeConfinedDir(dir)
	prepared := mustMemory(PrepareMemoryTree(&ProjectMemorySnapshot{Files: map[string]string{"/notes/b.md": "correct"}}))
	r := renderReconciler{root: dir, prepared: &prepared}
	notes := mustMemory(dir.OpenDir("Notes"))
	alias, err := r.caseAlias(notes, "Notes/b.md", "b.md")
	closeConfinedDir(notes)
	if err != nil || alias != "" {
		t.Fatalf("obstructed alias = %q, %v", alias, err)
	}
	if err := prepared.Render(root, true); err != nil {
		t.Fatal(err)
	}
	if got := readMemoryFixture(t, filepath.Join(root, "notes/b.md")); got != "correct" {
		t.Fatalf("rendered document = %q", got)
	}
}

func TestCanonicalRenderPublishesIntoACaseAliasedDirectory(t *testing.T) {
	dir := memoryRenderTempDir(t)
	probe := filepath.Join(dir, "probe")
	writeMemoryFixture(t, probe, "")
	_, probeErr := os.Lstat(filepath.Join(dir, "PROBE"))
	root := filepath.Join(dir, "project/memory")
	state := mustMemory(ReadCanonicalState(root))
	if probeErr != nil {
		// Case-sensitive: a stale Notes/b.md beside the document
		// notes/b.md is a different file and is removed.
		tree := memorySnapshotOf(map[string]string{"/Notes/a.md": "a", "/notes/b.md": "b"})
		commitMemoryRender(t, root, &state, &tree, "initial")
		opened := mustMemory(ConfinedDirOpenRoot(filepath.Join(root, "Notes")))
		err := setRenderDirectoryWritable(opened)
		closeConfinedDir(opened)
		if err != nil {
			t.Fatal(err)
		}
		writeMemoryFixture(t, filepath.Join(root, "Notes/b.md"), "stale")
		state = mustMemory(ReadCanonicalState(root))
		commitMemoryRender(t, root, &state, &tree, "pull")
		if _, err := os.Lstat(filepath.Join(root, "Notes/b.md")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stale Notes/b.md remains: %v", err)
		}
		if got := readMemoryFixture(t, filepath.Join(root, "notes/b.md")); got != "b" {
			t.Fatalf("notes/b.md = %q", got)
		}
		return
	}
	tree := memorySnapshotOf(map[string]string{"/Notes/a.md": "a"})
	commitMemoryRender(t, root, &state, &tree, "initial")
	state = mustMemory(ReadCanonicalState(root))
	aliased := memorySnapshotOf(map[string]string{"/Notes/a.md": "a", "/notes/b.md": "b"})
	commitMemoryRender(t, root, &state, &aliased, "aliased")
	for path, want := range map[string]string{"Notes/a.md": "a", "notes/b.md": "b"} {
		if got := readMemoryFixture(t, filepath.Join(root, path)); got != want {
			t.Fatalf("%s = %q", path, got)
		}
	}
	if runtime.GOOS != "windows" {
		if mode := mustMemory(os.Lstat(filepath.Join(root, "Notes"))).Mode().Perm(); mode != 0o500 {
			t.Fatalf("Notes mode = %o", mode)
		}
	}
	if !executableMemoSupported {
		return
	}
	// The walk lists b.md under "Notes"; it is the document notes/b.md, not
	// a stale entry, so a pull-only commit leaves both files alone.
	before := memoryRenderIdentities(t, root, aliased)
	state = mustMemory(ReadCanonicalState(root))
	commitMemoryRender(t, root, &state, &aliased, "pull")
	for path, want := range before {
		if got := memoryRenderIdentity(t, root, path); got != want {
			t.Fatalf("pull changed %s identity: got %+v want %+v", path, got, want)
		}
	}
	state = mustMemory(ReadCanonicalState(root))
	survivor := memorySnapshotOf(map[string]string{"/notes/b.md": "b"})
	beforeB := memoryRenderIdentity(t, root, "/notes/b.md")
	commitMemoryRender(t, root, &state, &survivor, "delete-alias")
	if got := memoryRenderIdentity(t, root, "/notes/b.md"); got != beforeB {
		t.Fatalf("surviving aliased document changed identity: got %+v want %+v", got, beforeB)
	}
}

// clone is CanonicalMemory's derived Clone: no map is shared.
func (c *CanonicalMemory) clone() CanonicalMemory {
	return CanonicalMemory{
		Version:  c.Version,
		Tree:     ProjectMemorySnapshot{Files: maps.Clone(c.Tree.Files)},
		Absorbed: maps.Clone(c.Absorbed),
	}
}

// memoryRenderTempDir is t.TempDir for a test that renders canonical memory
// read-only: before the directory is removed, every directory below it is
// made writable again, which Go's TempDir cleanup needs when the test does
// not run as root (Rust's tempdir ignores the failure).
func memoryRenderTempDir(t *testing.T) string {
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

func projectMemoryTestSnapshot(files ...[2]string) ProjectMemorySnapshot {
	snapshot := ProjectMemorySnapshot{Files: map[string]string{}}
	for _, file := range files {
		snapshot.Files[file[0]] = file[1]
	}
	return snapshot
}

// projectMemoryTestMergeByManifests is the merge a daemon runs for a worker
// known only by manifest: it asks for the contents MissingTurnMergeDigests
// names and nothing else.
func projectMemoryTestMergeByManifests(t *testing.T, base, canonical, replica ProjectMemorySnapshot) (TreeMerge, []string) {
	t.Helper()
	baseManifest, canonicalManifest, replicaManifest := base.Manifest(), canonical.Manifest(), replica.Manifest()
	available := map[string]struct{}{}
	for _, digest := range canonicalManifest {
		available[digest] = struct{}{}
	}
	missing := MissingTurnMergeDigests(baseManifest, canonicalManifest, replicaManifest, available)
	heldByWorker := base.ContentBlobs()
	for digest, content := range replica.ContentBlobs() {
		heldByWorker[digest] = content
	}
	blobs := map[string]string{}
	var texts []string
	for _, digest := range missing {
		blobs[digest] = heldByWorker[digest]
		texts = append(texts, heldByWorker[digest])
	}
	merged, err := MergeTreesWithManifests(baseManifest, &canonical, canonicalManifest, replicaManifest, blobs)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(texts)
	return merged, texts
}

func TestManifestMergeEqualsTheTreeMergeAndReadsOnlyNeededWorkerContents(t *testing.T) {
	type file = [2]string
	// (base, canonical, replica, the only worker contents the merge may read)
	cases := []struct {
		base, canonical, replica ProjectMemorySnapshot
		reads                    []string
	}{
		// Pure pull: the worker edited nothing, so it sends nothing.
		{
			projectMemoryTestSnapshot(file{"/a.md", "a"}, file{"/b.md", "b"}, file{"/c.md", "c"}),
			projectMemoryTestSnapshot(file{"/a.md", "a2"}, file{"/c.md", "c"}, file{"/d.md", "d"}),
			projectMemoryTestSnapshot(file{"/a.md", "a"}, file{"/b.md", "b"}, file{"/c.md", "c"}),
			nil,
		},
		// One local edit among many unrelated canonical edits and a canonical
		// deletion: only the edited file crosses.
		{
			projectMemoryTestSnapshot(file{"/a.md", "a"}, file{"/b.md", "b"}, file{"/c.md", "c"}, file{"/d.md", "d"}),
			projectMemoryTestSnapshot(file{"/a.md", "a2"}, file{"/b.md", "b2"}, file{"/d.md", "d"}),
			projectMemoryTestSnapshot(file{"/a.md", "a"}, file{"/b.md", "b"}, file{"/c.md", "c"}, file{"/d.md", "d local"}),
			[]string{"d local"},
		},
		// Both sides edited different lines: base and replica are read.
		{
			projectMemoryTestSnapshot(file{"/n.md", "one\ntwo\nthree\n"}),
			projectMemoryTestSnapshot(file{"/n.md", "ONE\ntwo\nthree\n"}),
			projectMemoryTestSnapshot(file{"/n.md", "one\ntwo\nTHREE\n"}),
			[]string{"one\ntwo\nthree\n", "one\ntwo\nTHREE\n"},
		},
		// Both sides edited the same line: a conflict, replica wins.
		{
			projectMemoryTestSnapshot(file{"/n.md", "one\ntwo\n"}),
			projectMemoryTestSnapshot(file{"/n.md", "one\ncanonical\n"}),
			projectMemoryTestSnapshot(file{"/n.md", "one\nreplica\n"}),
			[]string{"one\ntwo\n", "one\nreplica\n"},
		},
		// Both sides added the same path differently.
		{
			projectMemoryTestSnapshot(),
			projectMemoryTestSnapshot(file{"/n.md", "canonical"}),
			projectMemoryTestSnapshot(file{"/n.md", "replica"}),
			[]string{"replica"},
		},
		// Edit over delete: the replica's text survives a canonical deletion;
		// a canonical edit survives a replica deletion without the worker
		// sending anything.
		{
			projectMemoryTestSnapshot(file{"/x.md", "x"}, file{"/y.md", "y"}),
			projectMemoryTestSnapshot(file{"/y.md", "y2"}),
			projectMemoryTestSnapshot(file{"/x.md", "x local"}, file{"/y.md", "y"}),
			[]string{"x local"},
		},
		{
			projectMemoryTestSnapshot(file{"/x.md", "x"}),
			projectMemoryTestSnapshot(file{"/x.md", "x2"}),
			projectMemoryTestSnapshot(),
			nil,
		},
		// Blank documents are dropped, as in the whole-tree merge.
		{
			projectMemoryTestSnapshot(file{"/x.md", "x"}),
			projectMemoryTestSnapshot(file{"/x.md", "x"}, file{"/blank.md", "  \n"}),
			projectMemoryTestSnapshot(file{"/x.md", "  "}, file{"/y.md", ""}),
			[]string{"", "  "},
		},
		// A file and a descendant cannot both be installed.
		{
			projectMemoryTestSnapshot(),
			projectMemoryTestSnapshot(file{"/a", "canonical parent"}),
			projectMemoryTestSnapshot(file{"/a/b.md", "replica child"}),
			[]string{"replica child"},
		},
		{
			projectMemoryTestSnapshot(file{"/a", "base parent"}, file{"/a/b.md", "base child"}),
			projectMemoryTestSnapshot(file{"/a", "canonical parent"}),
			projectMemoryTestSnapshot(file{"/a/b.md", "replica child"}),
			[]string{"replica child"},
		},
	}
	for index, c := range cases {
		merged, read := projectMemoryTestMergeByManifests(t, c.base, c.canonical, c.replica)
		want := MergeTrees(&c.base, &c.canonical, &c.replica)
		if !reflect.DeepEqual(merged, want) {
			t.Fatalf("case %d: manifest merge %+v, tree merge %+v", index, merged, want)
		}
		wantReads := slices.Clone(c.reads)
		slices.Sort(wantReads)
		if !slices.Equal(read, wantReads) {
			t.Fatalf("case %d read other worker contents than it needs: %q, want %q", index, read, wantReads)
		}
	}

	// Hundreds of files change on canonical while the worker edits one.
	base := ProjectMemorySnapshot{Files: map[string]string{}}
	for index := 0; index < 300; index++ {
		base.Files[fmt.Sprintf("/note-%03d.md", index)] = strings.Repeat(fmt.Sprintf("note %d\n", index), 40)
	}
	canonical := ProjectMemorySnapshot{Files: maps.Clone(base.Files)}
	for index := 0; index < 250; index++ {
		canonical.Files[fmt.Sprintf("/note-%03d.md", index)] = fmt.Sprintf("canonical %d\n", index)
	}
	replica := ProjectMemorySnapshot{Files: maps.Clone(base.Files)}
	replica.Files["/note-299.md"] = "local edit\n"
	merged, read := projectMemoryTestMergeByManifests(t, base, canonical, replica)
	if want := MergeTrees(&base, &canonical, &replica); !reflect.DeepEqual(merged, want) {
		t.Fatal("manifest merge differs from the tree merge")
	}
	if !slices.Equal(read, []string{"local edit\n"}) {
		t.Fatalf("read = %q", read)
	}
}

func TestManifestsAndBlobBatchesFailClosed(t *testing.T) {
	digest := FileContentDigest("x")
	if len(digest) != 64 {
		t.Fatalf("digest = %q", digest)
	}
	for _, path := range []string{"/ok.md", "/dir/ok.md", "/with space.md"} {
		if err := ValidateManifest(ProjectMemoryManifest{path: digest}); err != nil {
			t.Fatalf("%q: %v", path, err)
		}
	}
	for _, path := range []string{
		"relative.md",
		"/../escape.md",
		"/dir/../escape.md",
		"/.hidden/x.md",
		"/skills/x.md",
		"/dir/",
		"/",
		"/back\\slash.md",
		"/control\u0007.md",
	} {
		if ValidateManifest(ProjectMemoryManifest{path: digest}) == nil {
			t.Fatalf("%q must be refused", path)
		}
	}
	for _, bad := range []string{
		"",
		"abc",
		strings.ToUpper(digest),
		digest[1:] + "g",
		digest + "0",
	} {
		if ValidateManifest(ProjectMemoryManifest{"/ok.md": bad}) == nil {
			t.Fatalf("%q must be refused", bad)
		}
	}

	blobs := map[string]string{digest: "x"}
	if err := VerifyBlobBatch(blobs); err != nil {
		t.Fatal(err)
	}
	blobs[digest] = "tampered"
	if VerifyBlobBatch(blobs) == nil {
		t.Fatal("content must match its digest")
	}

	manifest := ProjectMemoryManifest{"/ok.md": digest}
	tree, err := ReconstructSnapshot(manifest, func(wanted string) (string, bool) { return "x", wanted == digest })
	if err != nil {
		t.Fatal(err)
	}
	if want := projectMemoryTestSnapshot([2]string{"/ok.md", "x"}); !reflect.DeepEqual(tree, want) {
		t.Fatalf("tree = %+v", tree)
	}
	if _, err := ReconstructSnapshot(manifest, func(string) (string, bool) { return "", false }); err == nil {
		t.Fatal("missing content must fail")
	}

	// A merge that needs a content nobody supplied fails instead of guessing.
	base := projectMemoryTestSnapshot([2]string{"/n.md", "one\ntwo\n"})
	canonical := projectMemoryTestSnapshot([2]string{"/n.md", "ONE\ntwo\n"})
	replica := projectMemoryTestSnapshot([2]string{"/n.md", "one\nTWO\n"})
	if _, err := MergeTreesWithManifests(base.Manifest(), &canonical, canonical.Manifest(), replica.Manifest(), map[string]string{}); err == nil {
		t.Fatal("a three-way merge without worker contents must fail")
	}
}

func TestCanonicalMemoryMetaCache(t *testing.T) {
	root := filepath.Join(memoryRenderTempDir(t), "project", "memory")
	writeMemoryFixture(t, filepath.Join(root, "MEMORY.md"), "legacy")
	var cache CanonicalMemoryMetaCache
	version, absorbed, loaded, err := ReadCanonicalMemoryMeta(root, "one", &cache)
	if err != nil || absorbed != nil || loaded == nil {
		t.Fatalf("migration: %v %v %v", absorbed, loaded != nil, err)
	}
	state := mustMemory(ReadCanonicalState(root))
	if version != state.Version || state.Tree.Files["/MEMORY.md"] != "legacy" {
		t.Fatalf("legacy migration lost data: %#v / %q", state.Tree.Files, version)
	}
	state.Absorbed["one"] = "first"
	state.Absorbed["two"] = "second"
	if err := writeCanonicalLocked(root, &state); err != nil {
		t.Fatal(err)
	}
	_, absorbed, loaded, err = ReadCanonicalMemoryMeta(root, "one", &cache)
	if err != nil || absorbed == nil || *absorbed != "first" || loaded == nil {
		t.Fatalf("first: %v %v %v", absorbed, loaded != nil, err)
	}
	_, absorbed, loaded, err = ReadCanonicalMemoryMeta(root, "two", &cache)
	if err != nil || absorbed == nil || *absorbed != "second" || loaded == nil {
		t.Fatalf("second: %v %v %v", absorbed, loaded != nil, err)
	}
	// A sentinel shows an unchanged file returns the cached result without a read
	// on platforms with change-timestamp file identity.
	if executableMemoSupported {
		if !cache.valid || cache.session != "two" || cache.absorbed == nil || *cache.absorbed != "second" {
			t.Fatal("cache retained wrong session")
		}
		original := cache.version
		cache.version = "sentinel"
		got, _, hitLoaded, err := ReadCanonicalMemoryMeta(root, "two", &cache)
		if err != nil || got != "sentinel" || hitLoaded != nil {
			t.Fatalf("cache miss: %q loaded=%v %v", got, hitLoaded != nil, err)
		}
		cache.version = original
	}
	state.Absorbed["two"] = "updated"
	if err := writeCanonicalLocked(root, &state); err != nil {
		t.Fatal(err)
	}
	_, absorbed, loaded, err = ReadCanonicalMemoryMeta(root, "two", &cache)
	if err != nil || absorbed == nil || *absorbed != "updated" || loaded == nil {
		t.Fatalf("atomic update: %v %v %v", absorbed, loaded != nil, err)
	}
	path, err := canonicalFile(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":"broken","tree":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ReadCanonicalMemoryMeta(root, "two", &cache); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func TestCanonicalMemoryMetaCacheRedirect(t *testing.T) {
	directory := memoryRenderTempDir(t)
	old := filepath.Join(directory, "old", "memory")
	next := filepath.Join(directory, "next", "memory")
	a := memorySnapshotOf(map[string]string{"/MEMORY.md": "old"})
	b := memorySnapshotOf(map[string]string{"/other.md": "new"})
	oldStore := NewProjectMemoryStore(old)
	nextStore := NewProjectMemoryStore(next)
	mustMemory(oldStore.InstallSnapshot(&a))
	mustMemory(nextStore.InstallSnapshot(&b))
	var cache CanonicalMemoryMetaCache
	first, _, _, err := ReadCanonicalMemoryMeta(old, "s", &cache)
	if err != nil {
		t.Fatal(err)
	}
	mustMemory(MergeCanonicalStores(old, next))
	got, _, _, err := ReadCanonicalMemoryMeta(old, "s", &cache)
	if err != nil {
		t.Fatal(err)
	}
	canonical := mustMemory(ReadCanonicalState(old))
	if got != canonical.Version || got == first {
		t.Fatalf("redirect version = %s, old = %s, want %s", got, first, canonical.Version)
	}
}
