// Port of the tests in mj-core/src/worktree_observation.rs.

package core

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func worktreeObservationGit(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{
		"-C", directory,
		"-c", "user.name=Test",
		"-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false",
	}, args...)...)
	output, err := Capture(context.Background(), command)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatal(string(output.Stderr))
	}
	return strings.TrimSpace(string(output.Stdout))
}

func worktreeObservationCanonical(t *testing.T, path string) string {
	t.Helper()
	canonical, err := Canonicalize(path)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func TestSpawnCaptureReadsTheRequestedCheckoutAndItsLinkedWorktree(t *testing.T) {
	// The reason checked below is Git's own message, in English only when
	// Git is asked for it.
	t.Setenv("LC_ALL", "C")
	temp := t.TempDir()
	name := "repo 東京"
	if runtime.GOOS != "windows" {
		name = "repo\n東京"
	}
	repo := filepath.Join(temp, name)
	if err := os.Mkdir(repo, 0o777); err != nil {
		t.Fatal(err)
	}
	worktreeObservationGit(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "tracked"), []byte("original"), 0o666); err != nil {
		t.Fatal(err)
	}
	worktreeObservationGit(t, repo, "add", ".")
	worktreeObservationGit(t, repo, "commit", "-qm", "Starting commit")
	sha := worktreeObservationGit(t, repo, "rev-parse", "HEAD")
	before := EpochMillis()
	capture := CaptureSpawn(context.Background(), repo)
	if capture.ObservedAtMs < before {
		t.Fatalf("observed at %d, before %d", capture.ObservedAtMs, before)
	}
	tree := capture.Worktree.Known()
	if tree == nil {
		t.Fatalf("worktree unavailable: %s", capture.Worktree.Reason)
	}
	if tree.Head == nil || tree.Head.Sha != sha {
		t.Fatalf("head %+v, want %s", tree.Head, sha)
	}
	if tree.Branch == nil || *tree.Branch != "main" {
		t.Fatalf("branch %v", tree.Branch)
	}
	if tree.Changed != 0 || tree.Modified != 0 || tree.Untracked != 0 {
		t.Fatalf("counts %d %d %d", tree.Changed, tree.Modified, tree.Untracked)
	}
	repository := capture.Repository.Known()
	if repository == nil {
		t.Fatalf("repository unavailable: %s", capture.Repository.Reason)
	}
	if worktreeObservationCanonical(t, repository.TopLevel) != worktreeObservationCanonical(t, repo) {
		t.Fatalf("top level %q, want %q", repository.TopLevel, repo)
	}
	if repository.LinkedWorktree {
		t.Fatal("the main checkout is a linked worktree")
	}

	// Preserve old serialized bytes because relay event digests cover them.
	oldHead := `{"sha":"` + sha + `","subject":{"status":"known","value":"Old subject"}}`
	var decoded HeadCommit
	if err := json.Unmarshal([]byte(oldHead), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Sha != sha {
		t.Fatalf("sha %q", decoded.Sha)
	}
	reencoded, err := SerdeJSON(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if string(reencoded) != oldHead {
		t.Fatalf("reencoded %s, want %s", reencoded, oldHead)
	}
	encodedTree, err := SerdeJSON(tree)
	if err != nil {
		t.Fatal(err)
	}
	var historical map[string]json.RawMessage
	if err := json.Unmarshal(encodedTree, &historical); err != nil {
		t.Fatal(err)
	}
	historical["head"] = reencoded
	historicalBytes, err := json.Marshal(historical)
	if err != nil {
		t.Fatal(err)
	}
	var historicalFacts WorktreeFacts
	if err := json.Unmarshal(historicalBytes, &historicalFacts); err != nil {
		t.Fatal(err)
	}
	known := ObservedKnown(historicalFacts)
	if strings.Contains(strings.Join(RenderWorktreePart(&known), "\n"), "Old subject") {
		t.Fatal("the rendering shows a collected subject")
	}
	// The deployed older parent's HEAD decoder requires this field. A fixed
	// unavailable marker keeps completion delivery compatible.
	type legacyHeadCommit struct {
		Sha     string           `json:"sha"`
		Subject Observed[string] `json:"subject"`
	}
	headBytes, err := SerdeJSON(tree.Head)
	if err != nil {
		t.Fatal(err)
	}
	var oldParent legacyHeadCommit
	if err := SerdeDecodeStruct(headBytes, &oldParent, false); err != nil {
		t.Fatal(err)
	}
	if oldParent.Sha != sha {
		t.Fatalf("sha %q", oldParent.Sha)
	}
	if oldParent.Subject.Known() != nil || !strings.Contains(oldParent.Subject.Reason, "not collected") {
		t.Fatalf("subject %+v", oldParent.Subject)
	}

	// A real oversized subject used to overflow the spawn socket frame. HEAD
	// now comes solely from status, so subject size cannot affect it.
	message := filepath.Join(temp, "commit-message")
	if err := os.WriteFile(message, []byte(strings.Repeat("x", RelayCommandByteBudget+1)), 0o666); err != nil {
		t.Fatal(err)
	}
	worktreeObservationGit(t, repo, "commit", "--allow-empty", "-q", "-F", message)
	largeSubject := CaptureSpawn(context.Background(), repo)
	largeTree := largeSubject.Worktree.Known()
	if largeTree == nil || largeTree.Head == nil {
		t.Fatalf("large subject capture %+v", largeSubject.Worktree)
	}
	if want := worktreeObservationGit(t, repo, "rev-parse", "HEAD"); largeTree.Head.Sha != want {
		t.Fatalf("head %q, want %q", largeTree.Head.Sha, want)
	}
	encodedLarge, err := SerdeJSON(largeSubject)
	if err != nil {
		t.Fatal(err)
	}
	if len(encodedLarge) >= RelayCommandByteBudget {
		t.Fatalf("a capture takes %d bytes", len(encodedLarge))
	}

	linkedName := "linked checkout"
	if runtime.GOOS != "windows" {
		linkedName = "linked checkout\n"
	}
	linked := filepath.Join(temp, linkedName)
	worktreeObservationGit(t, repo, "worktree", "add", "-q", "-b", "child", linked)
	worktreeObservationGit(t, linked, "commit", "--allow-empty", "-qm", "Child commit")
	if err := os.WriteFile(filepath.Join(linked, "tracked"), []byte("changed"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(linked, "nested"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, "nested", "new"), []byte("untracked"), 0o666); err != nil {
		t.Fatal(err)
	}
	capture = CaptureSpawn(context.Background(), filepath.Join(linked, "nested"))
	tree = capture.Worktree.Known()
	if tree == nil {
		t.Fatalf("worktree unavailable: %s", capture.Worktree.Reason)
	}
	if tree.Head == nil || tree.Head.Sha == sha {
		t.Fatalf("head %+v", tree.Head)
	}
	if tree.Branch == nil || *tree.Branch != "child" {
		t.Fatalf("branch %v", tree.Branch)
	}
	if tree.Changed != 2 || tree.Modified != 1 || tree.Untracked != 1 {
		t.Fatalf("counts %d %d %d", tree.Changed, tree.Modified, tree.Untracked)
	}
	repository = capture.Repository.Known()
	if repository == nil {
		t.Fatalf("repository unavailable: %s", capture.Repository.Reason)
	}
	if worktreeObservationCanonical(t, repository.TopLevel) != worktreeObservationCanonical(t, linked) {
		t.Fatalf("top level %q, want %q", repository.TopLevel, linked)
	}
	if !repository.LinkedWorktree {
		t.Fatal("the linked checkout is not a linked worktree")
	}
	worktreeObservationGit(t, linked, "checkout", "--detach", "-q")
	detached := CaptureSpawn(context.Background(), linked).Worktree.Known()
	if detached == nil || detached.Branch != nil {
		t.Fatalf("detached capture %+v", detached)
	}

	// macOS filesystems reject invalid UTF-8 names with EILSEQ.
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		nonUTF8 := filepath.Join(temp, "repo-\xff")
		if err := os.Mkdir(nonUTF8, 0o777); err != nil {
			t.Fatal(err)
		}
		worktreeObservationGit(t, nonUTF8, "init", "-q")
		if reason := CaptureSpawn(context.Background(), nonUTF8).Repository; reason.Known() != nil || !strings.Contains(reason.Reason, "not UTF-8") {
			t.Fatalf("repository %+v", reason)
		}
	}
	outside := CaptureSpawn(context.Background(), temp)
	if outside.Worktree.Known() != nil || !strings.Contains(outside.Worktree.Reason, "not a git repository") {
		t.Fatalf("worktree %+v", outside.Worktree)
	}
	if outside.Repository.Known() != nil {
		t.Fatalf("repository %+v", outside.Repository)
	}
}

func TestWorktreeStatusIncludesDirtySubmodulesConfiguredToBeIgnored(t *testing.T) {
	temp := t.TempDir()
	parent := filepath.Join(temp, "parent")
	child := filepath.Join(temp, "child")
	for _, directory := range []string{parent, child} {
		if err := os.Mkdir(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}

	worktreeObservationGit(t, child, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(child, "tracked"), []byte("original"), 0o666); err != nil {
		t.Fatal(err)
	}
	worktreeObservationGit(t, child, "add", ".")
	worktreeObservationGit(t, child, "commit", "-qm", "Child baseline")

	worktreeObservationGit(t, parent, "init", "-q", "-b", "main")
	worktreeObservationGit(t, parent, "-c", "protocol.file.allow=always", "submodule", "add", "-q", child, "sub")
	worktreeObservationGit(t, parent, "config", "submodule.sub.ignore", "all")
	worktreeObservationGit(t, parent, "add", ".")
	worktreeObservationGit(t, parent, "commit", "-qm", "Parent baseline")

	observe := func() WorktreeFacts {
		t.Helper()
		observed := ReadWorktree(context.Background(), &ObserverChildren{}, "git", parent)
		facts := observed.Known()
		if facts == nil {
			t.Fatalf("worktree unavailable: %s", observed.Reason)
		}
		return *facts
	}
	clean := observe()
	if clean.Changed != 0 || clean.Modified != 0 || clean.Untracked != 0 {
		t.Fatalf("clean counts %d %d %d", clean.Changed, clean.Modified, clean.Untracked)
	}

	if err := os.WriteFile(filepath.Join(parent, "sub", "tracked"), []byte("modified"), 0o666); err != nil {
		t.Fatal(err)
	}
	modified := observe()
	if modified.Changed != 1 || modified.Modified != 1 || modified.Untracked != 0 {
		t.Fatalf("modified counts %d %d %d", modified.Changed, modified.Modified, modified.Untracked)
	}
	if modified.Shown[0].Status != "M" || modified.Shown[0].Path != "sub" {
		t.Fatalf("shown %+v", modified.Shown[0])
	}

	worktreeObservationGit(t, filepath.Join(parent, "sub"), "checkout", "--", "tracked")
	if err := os.WriteFile(filepath.Join(parent, "sub", "untracked"), []byte("new"), 0o666); err != nil {
		t.Fatal(err)
	}
	untracked := observe()
	if untracked.Changed != 1 || untracked.Modified != 1 || untracked.Untracked != 0 {
		t.Fatalf("untracked counts %d %d %d", untracked.Changed, untracked.Modified, untracked.Untracked)
	}
	if untracked.Shown[0].Status != "M" || untracked.Shown[0].Path != "sub" {
		t.Fatalf("shown %+v", untracked.Shown[0])
	}

	if err := os.Remove(filepath.Join(parent, "sub", "untracked")); err != nil {
		t.Fatal(err)
	}
	worktreeObservationGit(t, filepath.Join(parent, "sub"), "commit", "--allow-empty", "-qm", "New child HEAD")
	newHead := observe()
	if newHead.Changed != 1 || newHead.Modified != 1 || newHead.Untracked != 0 {
		t.Fatalf("new head counts %d %d %d", newHead.Changed, newHead.Modified, newHead.Untracked)
	}
	if newHead.Shown[0].Status != "M" || newHead.Shown[0].Path != "sub" {
		t.Fatalf("shown %+v", newHead.Shown[0])
	}
}
