package controller

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: faa367b32e: tags copied from the source kept old clones forever.
func TestPublicationSourceTagsRequireAnExactIndependentCopy(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	descriptor := session.ManagedWorktree
	source, clone := descriptor.SourceRepository, descriptor.WorktreeRoot
	store.TestGit(source, []string{"tag", "-a", "keep", "-m", "original"})
	requireNoError(t, createManagedWorktree(&core.ProcessExecutor{}, descriptor, nil, primaryCheckoutRequirementClean, nil))
	tag := store.TestGit(clone, []string{"rev-parse", "refs/tags/keep"})
	// Capture the actual clone, retaining the source path for assessment.
	capture := func() {
		t.Helper()
		copy, worktree := session, *descriptor
		worktree.SourceRepository = clone
		copy.ManagedWorktree = &worktree
		PublicationTestDeltaArchive(t.TempDir(), &copy)
		session.Checkpoint = copy.Checkpoint
	}
	capture()
	checked := checkPublication(t, &session, core.PublicationStateUnknown)
	session.Publication = &checked
	if !RevalidateSourceTags(&session) || checked.SourceTags.Tags["refs/tags/keep"] != tag {
		t.Fatalf("no conditional proof for inherited annotated tag: %+v (%v)", checked, *checked.Reason)
	}
	store.TestGit(source, []string{"tag", "-a", "nested", "keep", "-m", "tag of a tag"})
	nested := store.TestGit(source, []string{"rev-parse", "refs/tags/nested"})
	checked.SourceTags.Tags["refs/tags/nested"] = nested
	if RevalidateSourceTags(&session) {
		t.Fatal("nested annotated tag authorized removal without verifying its final target")
	}
	delete(checked.SourceTags.Tags, "refs/tags/nested")

	store.TestGit(source, []string{"tag", "-f", "-a", "keep", "-m", "other annotation, same commit"})
	if RevalidateSourceTags(&session) {
		t.Fatal("a different annotation on the same commit authorized removal")
	}
	store.TestGit(source, []string{"tag", "-d", "keep"})
	if RevalidateSourceTags(&session) || checkPublication(t, &session, core.PublicationStateUnknown).SourceTags != nil {
		t.Fatal("a tag surviving only in the clone authorized removal")
	}
	store.TestGit(source, []string{"update-ref", "refs/tags/keep", tag})
	store.TestGit(source, []string{"pack-refs", "--all"})
	if !RevalidateSourceTags(&session) {
		t.Fatal("an independently packed tag was missed")
	}
	origin := store.TestGit(source, []string{"remote", "get-url", "origin"})
	store.TestGit(source, []string{"remote", "set-url", "origin", clone})
	if RevalidateSourceTags(&session) {
		t.Fatal("a changed source origin authorized removal")
	}
	store.TestGit(source, []string{"remote", "set-url", "origin", origin})

	store.TestGit(clone, []string{"-c", "user.name=Tests", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "private"})
	capture()
	if checkPublication(t, &session, core.PublicationStateUnknown).SourceTags != nil {
		t.Fatal("a duplicate tag excused an unpushed commit")
	}
	requireNoError(t, os.WriteFile(filepath.Join(clone, "nested", "file.txt"), []byte("uncommitted"), 0o600))
	store.TestGit(clone, []string{"add", "nested/file.txt"})
	capture()
	if checkPublication(t, &session, core.PublicationStateUnpublished).SourceTags != nil {
		t.Fatal("a duplicate tag excused uncommitted work")
	}
}

func TestPublicationSourceTagsRejectBorrowedStorage(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	session := publicationClone(t)
	descriptor := session.ManagedWorktree
	source, clone := descriptor.SourceRepository, descriptor.WorktreeRoot
	store.TestGit(source, []string{"tag", "keep"})
	requireNoError(t, createManagedWorktree(&core.ProcessExecutor{}, descriptor, nil, primaryCheckoutRequirementClean, nil))
	proof := &core.SourceTagEvidence{
		Origin:     store.TestGit(source, []string{"remote", "get-url", "origin"}),
		Repository: source,
		Tags:       map[string]string{"refs/tags/keep": store.TestGit(clone, []string{"rev-parse", "refs/tags/keep"})},
	}
	executor := &core.ProcessExecutor{}
	requireNoError(t, verifySourceTags(executor, descriptor, proof))
	// Another MJ clone can be retired in the very same pass.
	nested := *descriptor
	nested.SourceRepository = clone
	nested.WorktreeRoot = filepath.Join(clone, ".mj", "clones", "nested")
	proof.Repository = clone
	if verifySourceTags(executor, &nested, proof) == nil {
		t.Fatal("the source is itself a managed clone")
	}
	proof.Repository = source
	// The source can resolve every object today while borrowing the
	// clone's storage, which teardown is about to discard.
	alternates := filepath.Join(source, ".git", "objects", "info", "alternates")
	requireNoError(t, os.MkdirAll(filepath.Dir(alternates), 0o755))
	requireNoError(t, os.WriteFile(alternates, []byte(filepath.Join(clone, ".git", "objects")+"\n"), 0o600))
	if verifySourceTags(executor, descriptor, proof) == nil {
		t.Fatal("a source that borrows clone objects authorized removal")
	}
	if runtime.GOOS != "windows" {
		requireNoError(t, os.Remove(alternates))
		// A tag stored inside the clone can still look like a normal
		// direct tag to Git when the source follows a filesystem link.
		loose := filepath.Join(source, ".git", "refs", "tags", "keep")
		inside := filepath.Join(clone, "borrowed-tag")
		requireNoError(t, os.Rename(loose, inside))
		requireNoError(t, os.Symlink(inside, loose))
		store.TestGit(source, []string{"rev-parse", "--verify", "refs/tags/keep"})
		if verifySourceTags(executor, descriptor, proof) == nil {
			t.Fatal("a tag file inside the clone authorized removal")
		}
	}
}
