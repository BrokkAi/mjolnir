// Port of the tests in mj-worker-review/src/capture.rs (push_tests).

package workerreview

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// versionGit reports a fixed `git version` and runs every other command
// with the host's Git.
type versionGit struct {
	version string
}

func (g versionGit) Run(root string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	if len(command.Arguments) == 1 && command.Arguments[0] == "version" {
		return checkpoint.GitOutput{Status: 0, Stdout: []byte("git version " + g.version + "\n")}, nil
	}
	return checkpoint.SystemGit{}.Run(root, command)
}

// pushTestRepository is push_tests::repository: a temporary directory
// holding a bare origin.git and its clone, checkout, with one pushed commit
// on main and origin's HEAD set. It is a copy of pushTestTemplate.
func pushTestRepository(t *testing.T) string {
	t.Helper()
	pushTestTemplate.once.Do(func() {
		pushTestTemplate.dir, pushTestTemplate.err = pushTestNewRepository()
	})
	if pushTestTemplate.err != nil {
		t.Fatal(pushTestTemplate.err)
	}
	temp := core.ShortTempDir(t)
	// The host's Git template can hold symbolic links; CopyFS copies them as
	// links.
	if err := os.CopyFS(temp, os.DirFS(pushTestTemplate.dir)); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(temp, "checkout")
	testsGit(root, "remote", "set-url", "origin", filepath.Join(temp, "origin.git"))
	// The copies have new inodes and times, so the index's cached stat data
	// no longer matches them until Git looks again.
	testsGit(root, "update-index", "-q", "--refresh")
	return temp
}

// pushTestTemplate is the repository every pushTestRepository copies. It is
// made once per test process, because creating it starts eight Git processes
// and dominated this package's test time; TestMain removes it.
var pushTestTemplate struct {
	once sync.Once
	dir  string
	err  error
}

func pushTestNewRepository() (string, error) {
	temp, err := os.MkdirTemp("", "mj")
	if err != nil {
		return "", err
	}
	origin := filepath.Join(temp, "origin.git")
	root := filepath.Join(temp, "checkout")
	if err := os.Mkdir(origin, 0o777); err != nil {
		return "", err
	}
	testsGit(origin, "init", "--bare", "-q", "-b", "main")
	testsGit(temp, "clone", "-q", origin, root)
	testsGit(root, "config", "user.name", "Review Test")
	testsGit(root, "config", "user.email", "review@example.test")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("base\n"), 0o666); err != nil {
		return "", err
	}
	testsGit(root, "add", "tracked.txt")
	testsGit(root, "commit", "-qm", "base")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "remote", "set-head", "origin", "main")
	return temp, nil
}

// pushTestCommit is push_tests::commit: it writes text to tracked.txt,
// commits it and returns the new HEAD.
func pushTestCommit(t *testing.T, root, text string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte(text+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "add", "tracked.txt")
	testsGit(root, "commit", "-qm", text)
	return testsGit(root, "rev-parse", "HEAD")
}

func pushTestCapture(t *testing.T, root, start string) PushCapture {
	t.Helper()
	capture, err := CapturePushableCommits(checkpoint.SystemGit{}, root, start)
	if err != nil {
		t.Fatal(err)
	}
	return capture
}

func pushTestWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o666); err != nil {
		t.Fatal(err)
	}
}

func pushTestRecordReviewed(t *testing.T, root, tree, commit string) {
	t.Helper()
	if err := checkpoint.RecordReviewedTree(checkpoint.SystemGit{}, root, tree, commit); err != nil {
		t.Fatal(err)
	}
}

// pushTestAmendLater amends HEAD with a committer date far in the future.
func pushTestAmendLater(t *testing.T, root string) {
	t.Helper()
	amended, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{
		Arguments: []string{"commit", "--amend", "--no-edit", "-q"},
		Env:       [][2]string{{"GIT_COMMITTER_DATE", "2030-01-01T00:00:00Z"}},
	})
	if err != nil || amended.Status != 0 {
		t.Fatalf("amend: %v %+v", err, amended)
	}
}

// pushTestMergeStatus runs `git merge main` and returns its exit status.
func pushTestMergeStatus(t *testing.T, root string) int {
	t.Helper()
	output, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{Arguments: []string{"merge", "main"}})
	if err != nil {
		t.Fatal(err)
	}
	return output.Status
}

func pushTestFilePaths(capture PushCapture) []string {
	var paths []string
	for _, file := range capture.Delta.Files {
		paths = append(paths, file.Path)
	}
	return paths
}

func pushTestBaseCommit(base PushBase) string {
	if commit := base.BaseCommit(); commit != nil {
		return *commit
	}
	return "<none>"
}

func TestPushCaptureRefusesDirtyTrackedPathsAndIgnoresUntracked(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	head := testsGit(root, "rev-parse", "HEAD")
	pushTestWrite(t, filepath.Join(root, "untracked"), "ignored")
	if patch := pushTestCapture(t, root, head).Delta.Patch; patch != "" {
		t.Fatalf("patch %q", patch)
	}
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	testsGit(root, "mv", "tracked.txt", "renamed with spaces.txt")
	pushTestWrite(t, filepath.Join(root, "renamed with spaces.txt"), "unstaged")
	if gotHead, gotTree, err := CaptureOverrideTree(checkpoint.SystemGit{}, root); err != nil || gotHead != head || gotTree != tree {
		t.Fatalf("override: %q %q %v", gotHead, gotTree, err)
	}
	_, err := CapturePushableCommits(checkpoint.SystemGit{}, root, head)
	var dirty PushCaptureRefusalDirtyTracked
	if !errors.As(err, &dirty) || !slices.Equal(dirty.Files, []string{"renamed with spaces.txt"}) {
		t.Fatalf("got %v", err)
	}
}

func TestOverrideCaptureOnUnbornBranch(t *testing.T) {
	root := t.TempDir()
	testsGit(root, "init", "-q")
	if _, _, err := CaptureOverrideTree(checkpoint.SystemGit{}, root); !errors.Is(err, PushCaptureRefusalNoHead{}) {
		t.Fatalf("unborn: %v", err)
	}
}

func TestPushCaptureUsesOriginDefaultMergeBaseAndSharedDiffSummary(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	base := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	head := pushTestCommit(t, root, "feature")
	capture := pushTestCapture(t, root, head)
	if want := (PushBaseMergeBase{DefaultBranch: "refs/remotes/origin/main", Commit: base}); capture.Base != PushBase(want) {
		t.Fatalf("base %#v", capture.Base)
	}
	if capture.HeadCommit != head {
		t.Fatalf("head %s", capture.HeadCommit)
	}
	if baseline := capture.Delta.BaselineTree; baseline == nil || *baseline != testsGit(root, "rev-parse", base+"^{tree}") {
		t.Fatalf("baseline %v", baseline)
	}
	if !strings.Contains(capture.Delta.Patch, "+feature") {
		t.Fatal(capture.Delta.Patch)
	}
	if capture.Delta.ChangedLines != 2 {
		t.Fatalf("changed lines %d", capture.Delta.ChangedLines)
	}
	if capture.Delta.Files[0].Path != "tracked.txt" {
		t.Fatalf("files %+v", capture.Delta.Files)
	}
}

func TestPushCaptureUsesReviewedDescendantAndHandlesHeadAsBase(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	reviewed := pushTestCommit(t, root, "reviewed")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)
	if got := testsGit(root, "rev-parse", "refs/mj/reviewed/"+tree); got != reviewed {
		t.Fatalf("reviewed ref %s", got)
	}
	empty := pushTestCapture(t, root, start)
	if empty.Base != PushBase(PushBaseReviewPoint{Commit: reviewed}) {
		t.Fatalf("base %#v", empty.Base)
	}
	if empty.Delta.Patch != "" || len(empty.Delta.Files) != 0 || empty.Delta.ChangedLines != 0 {
		t.Fatalf("delta %+v", empty.Delta)
	}
	pushTestCommit(t, root, "later")
	if got := pushTestBaseCommit(pushTestCapture(t, root, start).Base); got != reviewed {
		t.Fatalf("base %s", got)
	}
}

// An overridden tree is pushable but is not a review point, so the next
// review still covers the whole change.
func TestPushCaptureIgnoresOverriddenCommitsAsABase(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	overridden := pushTestCommit(t, root, "overridden")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := checkpoint.RecordOverriddenTree(checkpoint.SystemGit{}, root, tree, overridden); err != nil {
		t.Fatal(err)
	}
	pushTestCommit(t, root, "fix")
	capture := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(capture.Base); got != start {
		t.Fatalf("the base stays at the merge base, not the overridden commit: %s", got)
	}
	if !strings.Contains(capture.Delta.Patch, "+overridden") && !strings.Contains(capture.Delta.Patch, "+fix") {
		t.Fatal(capture.Delta.Patch)
	}
	if listed := testsGit(root, "for-each-ref", "refs/mj/reviewed/"); listed != "" {
		t.Fatal(listed)
	}
}

func TestSetReviewBaseAcceptsReviewedAndOverriddenTreesAndRefusesOthers(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	reviewed := pushTestCommit(t, root, "reviewed")
	reviewedTree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, reviewedTree, reviewed)
	pushTestCommit(t, root, "overridden")
	// Review points are ordered by committer date, which has one-second
	// resolution; give the overridden commit a clearly later one.
	pushTestAmendLater(t, root)
	overridden := testsGit(root, "rev-parse", "HEAD")
	overriddenTree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := checkpoint.RecordOverriddenTree(checkpoint.SystemGit{}, root, overriddenTree, overridden); err != nil {
		t.Fatal(err)
	}
	unreviewed := pushTestCommit(t, root, "unreviewed")

	refused := func(revision, want string) {
		t.Helper()
		_, _, err := SetReviewBase(checkpoint.SystemGit{}, root, revision)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", revision, err)
		}
	}
	refused(unreviewed, "call request_review first")
	refused("no-such-revision", "is not a commit")
	refused("--output=x", "is not a commit")
	if listed := testsGit(root, "for-each-ref", "refs/mj/reviewed/"); len(captureLines(listed)) != 1 {
		t.Fatal(listed)
	}

	// A rejected explicit-ref write must not promote an overridden tree.
	testsGit(root, "update-ref", "refs/mj/push-base", reviewed)
	refused(overridden, "set the review base")
	if listed := testsGit(root, "for-each-ref", "--format=%(objectname)", "refs/mj/reviewed/"); listed != reviewed {
		t.Fatal(listed)
	}
	testsGit(root, "update-ref", "-d", "refs/mj/push-base")

	// Any revision works: HEAD~1 is the overridden commit. It becomes a
	// review point and the next capture starts there.
	commit, tree, err := SetReviewBase(checkpoint.SystemGit{}, root, "HEAD~1")
	if err != nil || commit != overridden || tree != overriddenTree {
		t.Fatalf("%s %s %v", commit, tree, err)
	}
	if got := testsGit(root, "rev-parse", "refs/mj/reviewed/"+overriddenTree); got != overridden {
		t.Fatal(got)
	}
	if got := pushTestBaseCommit(pushTestCapture(t, root, start).Base); got != overridden {
		t.Fatal(got)
	}
	// An abbreviated hash names a reviewed commit as well.
	if commit, _, err := SetReviewBase(checkpoint.SystemGit{}, root, reviewed[:10]); err != nil || commit != reviewed {
		t.Fatalf("%s %v", commit, err)
	}
}

func TestPushCaptureOrdersReviewedAncestorsByAncestry(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	pushTestCommit(t, root, "reviewed with later clock")
	pushTestAmendLater(t, root)
	newerDate := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, newerDate)
	later := pushTestCommit(t, root, "reviewed with earlier clock")
	tree = testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, later)
	if got := pushTestBaseCommit(pushTestCapture(t, root, start).Base); got != later {
		t.Fatal(got)
	}
	pushTestAmendLater(t, root)
	later = testsGit(root, "rev-parse", "HEAD")
	pushTestRecordReviewed(t, root, tree, later)
	if got := pushTestBaseCommit(pushTestCapture(t, root, start).Base); got != later {
		t.Fatal(got)
	}
	testsGit(root, "checkout", "-qb", "sibling", start)
	sibling := pushTestCommit(t, root, "not an ancestor")
	tree = testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, sibling)
	testsGit(root, "checkout", "-q", "feature")
	if got := pushTestBaseCommit(pushTestCapture(t, root, start).Base); got != later {
		t.Fatal(got)
	}
}

func TestPushCaptureIgnoresReviewedHistoryBeforeCurrentMergeBase(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	old := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, old)
	testsGit(root, "checkout", "-qb", "feature")
	pushTestCommit(t, root, "feature before rebase")
	testsGit(root, "checkout", "-q", "main")
	pushTestWrite(t, filepath.Join(root, "default-only"), "advance default\n")
	testsGit(root, "add", "default-only")
	testsGit(root, "commit", "-qm", "advance default")
	mb := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-q", "feature")
	testsGit(root, "rebase", "main")
	if got := pushTestBaseCommit(pushTestCapture(t, root, old).Base); got != mb {
		t.Fatal(got)
	}
}

func TestPushCaptureUsesReviewedMergeTreeForRenames(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	pushTestWrite(t, filepath.Join(root, "tracked.txt"), "reviewed edit\n")
	testsGit(root, "add", "tracked.txt")
	testsGit(root, "commit", "-qm", "reviewed edit")
	reviewed := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)

	testsGit(root, "checkout", "-q", "main")
	testsGit(root, "mv", "tracked.txt", "renamed.txt")
	testsGit(root, "commit", "-qm", "rename upstream file")
	mb := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-q", "feature")
	testsGit(root, "merge", "-q", "main")

	captured := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(captured.Base); got != reviewed {
		t.Fatal(got)
	}
	if !slices.Equal(captured.Delta.MergedIn, []string{mb}) {
		t.Fatal(captured.Delta.MergedIn)
	}
	if captured.Delta.Patch != "" || len(captured.Delta.Files) != 0 {
		t.Fatal(captured.Delta.Patch)
	}
}

func TestPushCaptureOldGitRecordsMergedWorkWithoutReview(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	reviewed := pushTestCommit(t, root, "reviewed")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)
	testsGit(root, "checkout", "-q", "main")
	pushTestWrite(t, filepath.Join(root, "upstream-only"), "upstream\n")
	testsGit(root, "add", "upstream-only")
	testsGit(root, "commit", "-qm", "upstream change")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-q", "feature")
	testsGit(root, "merge", "-q", "main")

	captured, err := CapturePushableCommits(versionGit{"2.34.1"}, root, start)
	if err != nil {
		t.Fatal(err)
	}
	if baseline := captured.Delta.BaselineTree; baseline == nil || *baseline != captured.Delta.CurrentTree {
		t.Fatalf("baseline %v current %s", baseline, captured.Delta.CurrentTree)
	}
	if captured.Delta.Patch != "" {
		t.Fatal(captured.Delta.Patch)
	}
	if warning := captured.Delta.PushReviewWarning; warning == nil || !strings.Contains(*warning, "Git 2.34.1") {
		t.Fatal(warning)
	}
	newGit, err := CapturePushableCommits(versionGit{"2.39.5"}, root, start)
	if err != nil {
		t.Fatal(err)
	}
	expected := testsGit(root, "merge-tree", "--write-tree", "--allow-unrelated-histories",
		reviewed, testsGit(root, "rev-parse", "main"))
	if baseline := newGit.Delta.BaselineTree; baseline == nil || *baseline != expected {
		t.Fatalf("baseline %v, want %s", baseline, expected)
	}
	if newGit.Delta.PushReviewWarning != nil {
		t.Fatal(*newGit.Delta.PushReviewWarning)
	}
}

func TestPushCaptureMergesUnrelatedReviewedAndDefaultHistories(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	reviewed := pushTestCommit(t, root, "reviewed")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)
	testsGit(root, "checkout", "--orphan", "new-main")
	testsGit(root, "rm", "-qrf", ".")
	pushTestWrite(t, filepath.Join(root, "upstream-only"), "upstream\n")
	testsGit(root, "add", "upstream-only")
	testsGit(root, "commit", "-qm", "new upstream root")
	testsGit(root, "branch", "-f", "main")
	testsGit(root, "push", "-qf", "origin", "main")
	testsGit(root, "checkout", "-q", "feature")
	testsGit(root, "merge", "-q", "--allow-unrelated-histories", "main")
	captured := pushTestCapture(t, root, start)
	if _, ok := captured.Base.(PushBaseMergedReviewPoint); !ok {
		t.Fatalf("base %#v", captured.Base)
	}
	if captured.Delta.Patch != "" || captured.Delta.PushReviewWarning != nil {
		t.Fatalf("%+v", captured.Delta)
	}
}

func TestPushCaptureUsesMergedReviewBaselineAndKeepsLaterEdits(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	reviewed := pushTestCommit(t, root, "reviewed")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)
	if _, _, err := SetReviewBase(checkpoint.SystemGit{}, root, reviewed); err != nil {
		t.Fatal(err)
	}

	testsGit(root, "checkout", "-q", "main")
	pushTestWrite(t, filepath.Join(root, "upstream-only"), "upstream\n")
	testsGit(root, "add", "upstream-only")
	testsGit(root, "commit", "-qm", "upstream change")
	mb := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-q", "feature")
	testsGit(root, "merge", "-q", "main")

	merged := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(merged.Base); got != reviewed {
		t.Fatal(got)
	}
	if !slices.Equal(merged.Delta.MergedIn, []string{mb}) {
		t.Fatal(merged.Delta.MergedIn)
	}
	if merged.Delta.Patch != "" || len(merged.Delta.Files) != 0 {
		t.Fatal(merged.Delta.Patch)
	}

	pushTestCommit(t, root, "post-merge edit")
	later := pushTestCapture(t, root, start)
	if !slices.Equal(later.Delta.MergedIn, []string{mb}) {
		t.Fatal(later.Delta.MergedIn)
	}
	if !strings.Contains(later.Delta.Patch, "+post-merge edit") {
		t.Fatal(later.Delta.Patch)
	}
}

func TestPushCaptureMarksConflictsInMergedReviewBaseline(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	pushTestWrite(t, filepath.Join(root, "tracked.txt"), "branch resolution\n")
	pushTestWrite(t, filepath.Join(root, "branch-only"), "reviewed elsewhere\n")
	testsGit(root, "add", "tracked.txt", "branch-only")
	testsGit(root, "commit", "-qm", "reviewed branch change")
	reviewed := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)

	testsGit(root, "checkout", "-q", "main")
	pushTestWrite(t, filepath.Join(root, "tracked.txt"), "upstream resolution\n")
	pushTestWrite(t, filepath.Join(root, "upstream-only"), "upstream\n")
	testsGit(root, "add", "tracked.txt", "upstream-only")
	testsGit(root, "commit", "-qm", "upstream conflict change")
	mb := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "push", "-q", "origin", "main")
	upstreamTree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, upstreamTree, mb)
	testsGit(root, "checkout", "-q", "feature")
	if pushTestMergeStatus(t, root) == 0 {
		t.Fatal("the merge did not conflict")
	}
	pushTestWrite(t, filepath.Join(root, "tracked.txt"), "hand resolved\n")
	testsGit(root, "add", "tracked.txt")
	testsGit(root, "commit", "-qm", "resolve merge")

	captured := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(captured.Base); got != reviewed {
		t.Fatal(got)
	}
	if !slices.Equal(captured.Delta.MergedIn, []string{mb}) {
		t.Fatal(captured.Delta.MergedIn)
	}
	if !strings.Contains(captured.Delta.Patch, "hand resolved") {
		t.Fatal(captured.Delta.Patch)
	}
	// Only the hand resolution is new: the base holds both sides inside
	// conflict markers, and neither side's other files.
	if files := pushTestFilePaths(captured); !slices.Equal(files, []string{"tracked.txt"}) {
		t.Fatal(files)
	}
	if !strings.Contains(captured.Delta.Patch, "-<<<<<<<") {
		t.Fatal(captured.Delta.Patch)
	}
}

func TestPushCaptureShowsNonTextConflictsResolvedToTheMergeTreeSide(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	pushTestWrite(t, filepath.Join(root, "image.bin"), "\x00base")
	pushTestWrite(t, filepath.Join(root, "kept.txt"), "base\n")
	testsGit(root, "add", "image.bin", "kept.txt")
	testsGit(root, "commit", "-qm", "shared files")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-qb", "feature")
	pushTestWrite(t, filepath.Join(root, "image.bin"), "\x00branch")
	pushTestWrite(t, filepath.Join(root, "kept.txt"), "branch edit\n")
	testsGit(root, "add", "image.bin", "kept.txt")
	testsGit(root, "commit", "-qm", "reviewed branch change")
	reviewed := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)

	testsGit(root, "checkout", "-q", "main")
	pushTestWrite(t, filepath.Join(root, "image.bin"), "\x00upstream")
	pushTestWrite(t, filepath.Join(root, "upstream-only"), "upstream\n")
	testsGit(root, "add", "image.bin", "upstream-only")
	testsGit(root, "rm", "-q", "kept.txt")
	testsGit(root, "commit", "-qm", "upstream conflicting change")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-q", "feature")
	if pushTestMergeStatus(t, root) == 0 {
		t.Fatal("the merge did not conflict")
	}
	// Keep the branch's side of both conflicts: the version merge-tree
	// itself writes for a binary and a modify/delete conflict.
	testsGit(root, "checkout", "--ours", "--", "image.bin")
	testsGit(root, "add", "image.bin", "kept.txt")
	testsGit(root, "commit", "-qm", "resolve merge")

	captured := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(captured.Base); got != reviewed {
		t.Fatal(got)
	}
	if files := pushTestFilePaths(captured); !slices.Equal(files, []string{"image.bin", "kept.txt"}) {
		t.Fatalf("%v\n%s", files, captured.Delta.Patch)
	}
}

// Hard-won: 9be41400f: macOS rejects the non-UTF-8 filesystem fixture.
func TestPushCaptureShowsConflictedPathsThatAreNotUtf8(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("macOS and Windows cannot create arbitrary non-UTF-8 file names")
	}
	name := "image-\xff.bin"
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	pushTestWrite(t, filepath.Join(root, name), "\x00base")
	testsGit(root, "add", "-A")
	testsGit(root, "commit", "-qm", "shared file")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-qb", "feature")
	pushTestWrite(t, filepath.Join(root, name), "\x00branch")
	testsGit(root, "commit", "-qam", "reviewed branch change")
	reviewed := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)
	testsGit(root, "checkout", "-q", "main")
	pushTestWrite(t, filepath.Join(root, name), "\x00upstream")
	testsGit(root, "commit", "-qam", "upstream conflicting change")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-q", "feature")
	if pushTestMergeStatus(t, root) == 0 {
		t.Fatal("the merge did not conflict")
	}
	pushTestWrite(t, filepath.Join(root, name), "\x00branch")
	testsGit(root, "add", "-A")
	testsGit(root, "commit", "-qm", "resolve merge")

	captured := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(captured.Base); got != reviewed {
		t.Fatal(got)
	}
	if len(captured.Delta.Files) != 1 {
		t.Fatal(captured.Delta.Patch)
	}
}

func TestPushCaptureShowsSubmoduleChangesThatDiffSettingsIgnore(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	testsGit(root, "update-index", "--add", "--cacheinfo", "160000,"+start+",vendored")
	testsGit(root, "commit", "-qm", "point at a submodule commit")
	// Set after the commit: older Git refuses to commit a change it ignores.
	testsGit(root, "config", "diff.ignoreSubmodules", "all")

	captured := pushTestCapture(t, root, start)
	if files := pushTestFilePaths(captured); !slices.Equal(files, []string{"vendored"}) {
		t.Fatalf("%v\n%s", files, captured.Delta.Patch)
	}
	if !strings.Contains(captured.Delta.Patch, "Subproject commit") {
		t.Fatal(captured.Delta.Patch)
	}
}

// Each setting is one a person uses to read diffs, and each alone changed the
// patch that reviewers read. diff.orderFile also reordered the file counts.
//
// Hard-won: #2342: the review's patch followed the user's diff settings, so a textconv driver hid a file's contents and color codes made the diffstat count nothing.
func TestPushCaptureIsTheSameWhateverTheDiffConfiguration(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	lines := "1\n2\n3\n4\n5\n6\n7\n8\n9\n"
	pushTestWrite(t, filepath.Join(root, ".gitattributes"), "*.x diff=custom\n")
	pushTestWrite(t, filepath.Join(root, "edited.txt"), lines)
	pushTestWrite(t, filepath.Join(root, "old.txt"), lines+"moved\n")
	testsGit(root, "add", ".")
	testsGit(root, "commit", "-qm", "files")
	testsGit(root, "push", "-q", "origin", "main")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	pushTestWrite(t, filepath.Join(root, "edited.txt"), strings.Replace(lines, "5", "five", 1))
	pushTestWrite(t, filepath.Join(root, "new.x"), "one\ntwo\nthree\n")
	testsGit(root, "mv", "old.txt", "renamed.txt")
	testsGit(root, "add", ".")
	testsGit(root, "update-index", "--add", "--cacheinfo", "160000,"+start+",vendored")
	testsGit(root, "commit", "-qm", "feature")
	// Git reports a submodule without its directory as deleted.
	if err := os.Mkdir(filepath.Join(root, "vendored"), 0o777); err != nil {
		t.Fatal(err)
	}
	order := filepath.Join(temp, "order")
	pushTestWrite(t, order, "vendored\nrenamed.txt\n")

	plain := pushTestCapture(t, root, start).Delta
	if files := len(plain.Files); files != 4 || plain.ChangedLines != 6 || !strings.Contains(plain.Patch, "rename from old.txt") {
		t.Fatalf("%d files, %d changed lines:\n%s", files, plain.ChangedLines, plain.Patch)
	}
	for _, setting := range [][2]string{
		{"diff.custom.textconv", "git hash-object"},
		{"color.ui", "always"},
		{"color.diff", "always"},
		{"diff.noprefix", "true"},
		{"diff.context", "0"},
		{"diff.submodule", "log"},
		{"diff.submodule", "diff"},
		{"diff.renames", "false"},
		{"diff.orderFile", order},
	} {
		t.Run(setting[0]+"="+filepath.Base(setting[1]), func(t *testing.T) {
			testsGit(root, "config", setting[0], setting[1])
			defer testsGit(root, "config", "--unset", setting[0])
			if got := pushTestCapture(t, root, start).Delta; !reflect.DeepEqual(got, plain) {
				t.Errorf("captured %+v\n%s\nwithout the setting %+v\n%s", got.Files, got.Patch, plain.Files, plain.Patch)
			}
		})
	}
}

// Cancelling the recording of a session's start while Git holds the ref's lock
// must not leave the lock behind, or the session's next launch fails (#2487).
func TestCancellingTheSessionStartLeavesNoRefLock(t *testing.T) {
	checkSessionStartCancellation(t, "", func(_, _ string, cancel context.CancelFunc, result <-chan error) error {
		cancel()
		return waitForStartCancellation(t, result)
	})
}

func checkSessionStartCancellation(t *testing.T, beforeHeld string, interrupt func(string, string, context.CancelFunc, <-chan error) error) {
	t.Helper()
	// The host's configuration could name another hooks directory.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := filepath.Join(pushTestRepository(t), "checkout")
	// Git runs this hook while it holds the locks of the refs it updates.
	hook, held := filepath.Join(root, ".git/hooks/reference-transaction"), filepath.Join(root, "held")
	script := `#!/bin/sh
[ "$1" != aborted ] || exec sleep 60
[ "$1" = prepared ] || exit 0
` + beforeHeld + `
echo "$PPID" > held
exec sleep 60
`
	if err := os.MkdirAll(filepath.Dir(hook), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	git := checkpoint.SystemGit{Context: t.Context()}
	reference, err := sessionStartRef(git, root, "session")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := EnsureSessionStartHead(checkpoint.SystemGit{Context: ctx}, root, "session")
		result <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	var pid string
	for {
		if data, err := os.ReadFile(held); err == nil && strings.HasSuffix(string(data), "\n") {
			pid = strings.TrimSpace(string(data))
			break
		}
		select {
		case err := <-result:
			t.Fatalf("Git ended before it took the lock: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("Git never took the lock")
		}
	}
	lock := filepath.Join(root, ".git", reference+".lock")
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("the hook runs without the lock: %v", err)
	}
	if err := interrupt(pid, lock, cancel, result); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", err)
	}
	if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected lock removal after cancellation, stat %s: %v", lock, err)
	}
	if head, err := SessionStartHead(git, root, "session"); err != nil || head != nil {
		t.Fatalf("expected no start ref after cancellation, got %v, %v", head, err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho veto-start >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureSessionStartHead(git, root, "session"); err == nil || !strings.Contains(err.Error(), "veto-start") {
		t.Fatalf("expected hook veto, got %v", err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if head, err := EnsureSessionStartHead(git, root, "session"); err != nil || head == nil {
		t.Fatalf("the next launch cannot record its start: %v", err)
	}
}

func waitForStartCancellation(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("cancellation never finished")
		return nil
	}
}

func pushTestStartHead(t *testing.T, get func(checkpoint.GitCommandRunner, string, string) (*string, error), root, session string) string {
	t.Helper()
	head, err := get(checkpoint.SystemGit{}, root, session)
	if err != nil {
		t.Fatal(err)
	}
	if head == nil {
		return "<none>"
	}
	return *head
}

// Hard-won: f92186373: a first manual review with no recorded start
// pinned the current HEAD and reported the session's commits as reviewed.
func TestAReviewWithoutARecordedStartNeverReportsEarlierCommitsAsReviewed(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	mainCommit := testsGit(root, "rev-parse", "HEAD")
	pushTestCommit(t, root, "on main")
	testsGit(root, "push", "-q", "origin", "main")
	if _, err := ReviewStartHead(checkpoint.SystemGit{}, root, "unpinned"); err == nil || !strings.Contains(err.Error(), "No starting point was recorded") {
		t.Fatal(err)
	}
	head := testsGit(root, "rev-parse", "HEAD")
	if got := pushTestStartHead(t, SessionStartHead, root, "unpinned"); got != head {
		t.Fatalf("later reviews start at the commit recorded now: %s", got)
	}

	reviewed := testsGit(root, "rev-parse", "HEAD")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)
	pushTestCommit(t, root, "after a review")
	testsGit(root, "push", "-q", "origin", "main")
	if got := pushTestStartHead(t, ReviewStartHead, root, "reviewed"); got != reviewed {
		t.Fatalf("an earlier reviewed commit bounds the work after it: %s", got)
	}
	if got := pushTestStartHead(t, SessionStartHead, root, "reviewed"); got != "<none>" {
		t.Fatal(got)
	}

	testsGit(root, "checkout", "-qb", "feature", mainCommit)
	pushTestCommit(t, root, "on a branch")
	if got := pushTestStartHead(t, ReviewStartHead, root, "branch"); got != mainCommit {
		t.Fatalf("a branch is bounded by its merge base with the default branch: %s", got)
	}
	if got := pushTestStartHead(t, SessionStartHead, root, "branch"); got != "<none>" {
		t.Fatal(got)
	}
}

func TestPushCaptureOnDefaultBranchUsesSessionStart(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	pushTestCommit(t, root, "later")
	testsGit(root, "push", "-q", "origin", "main")
	if base := pushTestCapture(t, root, start).Base; base != PushBase(PushBaseSessionStart{Commit: start}) {
		t.Fatalf("%#v", base)
	}
}

func TestPushCaptureWithoutDefaultBranchUsesSessionStart(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "remote", "remove", "origin")
	testsGit(root, "branch", "-m", "topic")
	pushTestCommit(t, root, "later")
	if base := pushTestCapture(t, root, start).Base; base != PushBase(PushBaseSessionStart{Commit: start}) {
		t.Fatalf("%#v", base)
	}
}

func TestPushCaptureWithoutOriginHeadPrefersRemoteMainFromLocalMaster(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	testsGit(root, "branch", "master", start)
	testsGit(root, "checkout", "-q", "master")
	reviewed := pushTestCommit(t, root, "reviewed on master")
	reviewedTree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, reviewedTree, reviewed)
	testsGit(root, "checkout", "-q", "main")
	pushTestWrite(t, filepath.Join(root, "upstream-only"), "upstream\n")
	testsGit(root, "add", "upstream-only")
	testsGit(root, "commit", "-qm", "advance upstream")
	mb := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-q", "master")
	testsGit(root, "merge", "-q", "origin/main")

	captured := pushTestCapture(t, root, start)
	want := PushBaseMergedReviewPoint{Commit: reviewed, MergeBase: mb, DefaultBranch: "refs/remotes/origin/main"}
	if captured.Base != PushBase(want) {
		t.Fatalf("%#v", captured.Base)
	}
	if !slices.Equal(captured.Delta.MergedIn, []string{mb}) {
		t.Fatal(captured.Delta.MergedIn)
	}
	if captured.Delta.Patch != "" {
		t.Fatal(captured.Delta.Patch)
	}
}

func TestSessionStartPinSurvivesRestartAndWorktreeMoves(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	ensure := func(root string) string {
		t.Helper()
		return pushTestStartHead(t, EnsureSessionStartHead, root, "session")
	}
	recorded := func(root string) string {
		t.Helper()
		return pushTestStartHead(t, SessionStartHead, root, "session")
	}

	start := testsGit(root, "rev-parse", "HEAD")
	if got := recorded(root); got != "<none>" {
		t.Fatal(got)
	}
	ensure(root)
	pushTestCommit(t, root, "later")
	if got := ensure(root); got != start {
		t.Fatal(got)
	}
	if got := recorded(root); got != start {
		t.Fatal(got)
	}
	ensure(root)
	if got := recorded(root); got != start {
		t.Fatal(got)
	}
	moved := filepath.Join(temp, "moved")
	testsGit(temp, "clone", "-q", root, moved)
	if got := recorded(moved); got != "<none>" {
		t.Fatal(got)
	}
	movedHead := testsGit(moved, "rev-parse", "HEAD")
	if got := ensure(moved); got != movedHead {
		t.Fatal(got)
	}
	ensure(moved)
	if got := ensure(moved); got != movedHead {
		t.Fatal(got)
	}
	linked := filepath.Join(temp, "linked")
	testsGit(root, "worktree", "add", "-qb", "linked", linked)
	linkedHead := testsGit(linked, "rev-parse", "HEAD")
	ensure(linked)
	if got := recorded(linked); got != linkedHead {
		t.Fatal(got)
	}
	if recorded(root) == recorded(linked) {
		t.Fatal("the main and linked worktrees share a start")
	}
	// An old advancing baseline cannot reveal its original start commit.
	reference, err := sessionStartRef(checkpoint.SystemGit{}, root, "session")
	if err != nil {
		t.Fatal(err)
	}
	testsGit(root, "update-ref", "-d", reference)
	restoredHead := testsGit(root, "rev-parse", "HEAD")
	ensure(root)
	if got := ensure(root); got != restoredHead {
		t.Fatal(got)
	}
}

func TestEnsuringSessionStartWaitsForAnUnbornHeadToBeCommitted(t *testing.T) {
	root := t.TempDir()
	testsGit(root, "init", "-q", "-b", "main")
	testsGit(root, "config", "user.name", "Review Test")
	testsGit(root, "config", "user.email", "review@example.test")
	if got := pushTestStartHead(t, EnsureSessionStartHead, root, "session"); got != "<none>" {
		t.Fatal(got)
	}
	head := pushTestCommit(t, root, "first commit")
	if got := pushTestStartHead(t, EnsureSessionStartHead, root, "session"); got != head {
		t.Fatal(got)
	}
	pushTestCommit(t, root, "later commit")
	if got := pushTestStartHead(t, EnsureSessionStartHead, root, "session"); got != head {
		t.Fatal(got)
	}
}

// pushTestOriginID is origin_url_id(..).unwrap().
func pushTestOriginID(t *testing.T, root string) string {
	t.Helper()
	id, err := originURLID(checkpoint.SystemGit{}, root)
	if err != nil {
		t.Fatal(err)
	}
	if id == nil {
		t.Fatal("origin has no stackable URL identity")
	}
	return *id
}

func pushTestRecordScoped(t *testing.T, root, tree, commit string, id *string) {
	t.Helper()
	if err := RecordReviewBaseWithScope(checkpoint.SystemGit{}, root, tree, commit, id); err != nil {
		t.Fatal(err)
	}
}

// pushTestStatus runs git without asserting success and returns its status.
func pushTestStatus(t *testing.T, root string, args ...string) int {
	t.Helper()
	output, err := checkpoint.SystemGit{}.Run(root, &checkpoint.GitCommand{Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return output.Status
}

func pushTestCaptureWithMode(t *testing.T, root, start string, mode ReviewBaseMode) PushCapture {
	t.Helper()
	capture, err := CapturePushableCommitsWithMode(checkpoint.SystemGit{}, root, start, mode)
	if err != nil {
		t.Fatal(err)
	}
	return capture
}

func pushTestRecordStackedOverridden(t *testing.T, root, tree, commit, id string) error {
	t.Helper()
	if err := checkpoint.ValidateReviewRemoteID(id); err != nil {
		return err
	}
	return checkpoint.PinReviewTree(checkpoint.SystemGit{}, root, "refs/mj/overridden-stacked/"+id+"/"+tree, commit)
}

func TestStackedCaptureUsesPrerequisiteEvenWhenTrackingItAndAfterItAdvances(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	initial := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feat-a")
	a1 := pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "feat-a")
	// A same-named tag must not change the branch, and trimming its
	// nonbreaking space would mistake it for the default branch.
	const branch = "main\u00a0"
	testsGit(root, "checkout", "-qb", branch, "origin/feat-a")
	testsGit(root, "tag", branch)
	empty := pushTestCapture(t, root, initial)
	if got := pushTestBaseCommit(empty.Base); got != a1 {
		t.Fatal(got)
	}
	if empty.Delta.Patch != "" {
		t.Fatal(empty.Delta.Patch)
	}
	if empty.Stacked == nil {
		t.Fatal("the empty capture is not stacked")
	}
	b1 := pushTestCommit(t, root, "child")
	child := pushTestCapture(t, root, initial)
	if got := pushTestBaseCommit(child.Base); got != a1 {
		t.Fatal(got)
	}
	if child.Stacked == nil {
		t.Fatal("the child capture is not stacked")
	}
	testsGit(root, "checkout", "-q", "feat-a")
	pushTestCommit(t, root, "advanced prerequisite")
	testsGit(root, "push", "-q", "origin", "feat-a")
	testsGit(root, "checkout", "-q", branch)
	advanced := pushTestCapture(t, root, initial)
	if got := pushTestBaseCommit(advanced.Base); got != a1 {
		t.Fatal(got)
	}
	if advanced.Stacked == nil {
		t.Fatal("the advanced capture is not stacked")
	}
	defaultMode := pushTestCaptureWithMode(t, root, initial, ReviewBaseModeDefault)
	if got := pushTestBaseCommit(defaultMode.Base); got != initial {
		t.Fatal(got)
	}
	if defaultMode.Stacked != nil {
		t.Fatal("the default-mode capture is stacked")
	}
	tree := testsGit(root, "rev-parse", b1+"^{tree}")
	id := pushTestOriginID(t, root)
	pushTestRecordScoped(t, root, tree, b1, &id)
	b2 := pushTestCommit(t, root, "follow up")
	follow := pushTestCapture(t, root, initial)
	if got := pushTestBaseCommit(follow.Base); got != b1 {
		t.Fatal(got)
	}
	if follow.Stacked == nil {
		t.Fatal("the follow-up capture is not stacked")
	}
	if follow.HeadCommit != b2 {
		t.Fatal(follow.HeadCommit)
	}
	full := pushTestCaptureWithMode(t, root, initial, ReviewBaseModeDefault)
	if got := pushTestBaseCommit(full.Base); got != initial {
		t.Fatal(got)
	}
	if full.Stacked != nil {
		t.Fatal("the full capture is stacked")
	}
}

func TestWorktreeFullBaseSurvivesAnEquivalentReviewInAnotherWorktree(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	main := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature-one")
	c1 := pushTestCommit(t, root, "same tree")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := RecordReviewBase(checkpoint.SystemGit{}, root, tree, c1); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(temp, "other-worktree")
	testsGit(root, "worktree", "add", "-q", "-b", "feature-two", other, main)
	pushTestWrite(t, filepath.Join(other, "tracked.txt"), "same tree\n")
	testsGit(other, "add", "tracked.txt")
	testsGit(other, "commit", "-qm", "different commit")
	c2 := testsGit(other, "rev-parse", "HEAD")
	if c1 == c2 {
		t.Fatal("the commits are the same")
	}
	if testsGit(other, "rev-parse", "HEAD^{tree}") != tree {
		t.Fatal("the trees differ")
	}
	if err := RecordReviewBase(checkpoint.SystemGit{}, other, tree, c2); err != nil {
		t.Fatal(err)
	}
	pushTestCommit(t, root, "followup")
	result := pushTestCapture(t, root, main)
	if result.Base != PushBase(PushBaseReviewPoint{Commit: c1}) {
		t.Fatalf("%#v", result.Base)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
	testsGit(root, "update-ref", "refs/remotes/origin/prerequisite", c1)
	result = pushTestCapture(t, root, main)
	if got := pushTestBaseCommit(result.Base); got != c1 {
		t.Fatal(got)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
}

func TestIncomparableFullAndStackedSelectedBasesDoNotChooseAWinner(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	main := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "full-branch")
	full := pushTestCommit(t, root, "full review")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := RecordReviewBase(checkpoint.SystemGit{}, root, tree, full); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "checkout", "-qb", "stacked-branch", main)
	stacked := pushTestCommit(t, root, "stacked review")
	tree = testsGit(root, "rev-parse", "HEAD^{tree}")
	id := pushTestOriginID(t, root)
	pushTestRecordScoped(t, root, tree, stacked, &id)
	refs, err := reviewedRefs(checkpoint.SystemGit{}, root, nil, &id)
	if err != nil {
		t.Fatal(err)
	}
	if refs.selected != nil {
		t.Fatal(*refs.selected)
	}
	chosen, err := selectReviewedAncestor(checkpoint.SystemGit{}, root, &refs)
	if err != nil {
		t.Fatal(err)
	}
	if chosen != nil {
		t.Fatal(*chosen)
	}
}

func TestStackedSelectedBaseDoesNotOverwriteFullSelectedBase(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	main := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	full := pushTestCommit(t, root, "full review")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := RecordReviewBase(checkpoint.SystemGit{}, root, tree, full); err != nil {
		t.Fatal(err)
	}
	stacked := pushTestCommit(t, root, "stacked review")
	tree = testsGit(root, "rev-parse", "HEAD^{tree}")
	id := pushTestOriginID(t, root)
	pushTestRecordScoped(t, root, tree, stacked, &id)
	pushTestCommit(t, root, "followup")
	result := pushTestCaptureWithMode(t, root, main, ReviewBaseModeDefault)
	if result.Base != PushBase(PushBaseReviewPoint{Commit: full}) {
		t.Fatalf("%#v", result.Base)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
}

func TestRelativeRemoteURLDisablesStackedCapture(t *testing.T) {
	for _, test := range []struct {
		url      string
		expected bool
	}{
		{"git@github.com:org/repo.git", true},
		{"https://example.com/repo", true},
		{"file:///tmp/repo", true},
		{"/tmp/repo", true},
		{"C:/repo", true},
		{"C:\\repo", true},
		{"file://rel", false},
		{"./origin.git", false},
		{"../origin.git", false},
		{"origin.git", false},
		{"sub/origin.git", false},
		{"C:repo.git", false},
		{"", false},
	} {
		if got := isNonRelativeRemoteURL(test.url); got != test.expected {
			t.Fatalf("%q: %v", test.url, got)
		}
	}
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	main := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feat-a")
	pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "feat-a")
	testsGit(root, "checkout", "-qb", "feat-b", "origin/feat-a")
	pushTestCommit(t, root, "child")
	testsGit(root, "remote", "set-url", "origin", "../origin.git")
	result := pushTestCapture(t, root, main)
	if got := pushTestBaseCommit(result.Base); got != main {
		t.Fatal(got)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
}

func TestInvalidRemoteHeadDisablesStackedCaptureEvenWithMainRef(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feat-a")
	pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "feat-a")
	testsGit(root, "checkout", "-qb", "feat-b", "origin/feat-a")
	pushTestCommit(t, root, "child")
	// An empty target is Rust's `None`: the remote HEAD is deleted.
	for _, target := range []string{"", "refs/remotes/origin/missing", "refs/heads/main"} {
		if target != "" {
			testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", target)
		} else {
			testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
		}
		result := pushTestCapture(t, root, start)
		if got := pushTestBaseCommit(result.Base); got != start {
			t.Fatal(got)
		}
		if result.Stacked != nil {
			t.Fatal("the capture is stacked")
		}
	}
}

func TestNonUtf8BranchAndRemoteRefsDoNotBlockCapture(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("macOS and Windows cannot pass arbitrary non-UTF-8 ref names; Linux covers these paths")
	}
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	main := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feat-a")
	prerequisite := pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "feat-a")
	if status := pushTestStatus(t, root, "checkout", "-qb", "feature-\xff"); status != 0 {
		t.Fatal(status)
	}
	pushTestCommit(t, root, "child")
	for _, mode := range []ReviewBaseMode{ReviewBaseModeAuto, ReviewBaseModeDefault} {
		capture := pushTestCaptureWithMode(t, root, prerequisite, mode)
		if got := pushTestBaseCommit(capture.Base); got != main {
			t.Fatal(got)
		}
		if capture.Stacked != nil {
			t.Fatal("the capture is stacked")
		}
	}
	testsGit(root, "checkout", "-qb", "utf8-feature", prerequisite)
	pushTestCommit(t, root, "normal child")
	remote := "refs/remotes/origin/invalid-\xff"
	if status := pushTestStatus(t, root, "update-ref", remote, prerequisite); status != 0 {
		t.Fatal(status)
	}
	if status := pushTestStatus(t, root, "symbolic-ref", "refs/remotes/origin/HEAD", remote); status != 0 {
		t.Fatal(status)
	}
	result := pushTestCapture(t, root, prerequisite)
	if got := pushTestBaseCommit(result.Base); got != main {
		t.Fatal(got)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
	testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	result = pushTestCapture(t, root, main)
	if got := pushTestBaseCommit(result.Base); got != prerequisite {
		t.Fatal(got)
	}
	if result.Stacked == nil {
		t.Fatal("the capture is not stacked")
	}
}

func TestInvalidRemoteHeadUsesMainEvenWhenSessionStartedOnPrerequisite(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	main := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feat-a")
	sessionStart := pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "feat-a")
	testsGit(root, "checkout", "-qb", "feat-b", "origin/feat-a")
	pushTestCommit(t, root, "child")
	for _, target := range []string{"refs/remotes/origin/missing", "refs/heads/feat-a"} {
		testsGit(root, "symbolic-ref", "refs/remotes/origin/HEAD", target)
		for _, mode := range []ReviewBaseMode{ReviewBaseModeAuto, ReviewBaseModeDefault} {
			result := pushTestCaptureWithMode(t, root, sessionStart, mode)
			if got := pushTestBaseCommit(result.Base); got != main {
				t.Fatal(got)
			}
			if result.Stacked != nil {
				t.Fatal("the capture is stacked")
			}
			if !strings.Contains(result.Delta.Patch, "+child") {
				t.Fatal(result.Delta.Patch)
			}
		}
	}
}

func TestOverriddenRevertWithReviewedTreeRemainsUnbaselined(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	reviewed := pushTestCommit(t, root, "reviewed")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)
	pushTestCommit(t, root, "changed")
	testsGit(root, "revert", "--no-edit", "HEAD")
	overridden := testsGit(root, "rev-parse", "HEAD")
	if err := checkpoint.RecordOverriddenTree(checkpoint.SystemGit{}, root, tree, overridden); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "push", "-q", "origin", "HEAD:refs/heads/automerge/batch")
	pushTestCommit(t, root, "followup")
	result := pushTestCapture(t, root, start)
	got := pushTestBaseCommit(result.Base)
	if got == overridden {
		t.Fatal(got)
	}
	if got != reviewed {
		t.Fatal(got)
	}
}

func TestTrunkWithoutRemoteHeadDisablesStackedCapture(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "prerequisite")
	pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "HEAD:refs/heads/trunk")
	testsGit(root, "checkout", "-qb", "feature", "origin/trunk")
	pushTestCommit(t, root, "child")
	testsGit(root, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	testsGit(root, "update-ref", "-d", "refs/remotes/origin/main")
	result := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(result.Base); got != start {
		t.Fatal(got)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
}

func TestFreshStackMergedWithNewDefaultKeepsPrerequisiteBoundary(t *testing.T) {
	for _, reviewedChild := range []bool{false, true} {
		temp := pushTestRepository(t)
		root := filepath.Join(temp, "checkout")
		start := testsGit(root, "rev-parse", "HEAD")
		testsGit(root, "checkout", "-qb", "feat-a")
		pushTestWrite(t, filepath.Join(root, "a-only"), "prerequisite\n")
		testsGit(root, "add", "a-only")
		testsGit(root, "commit", "-qm", "prerequisite")
		a1 := testsGit(root, "rev-parse", "HEAD")
		testsGit(root, "push", "-q", "origin", "feat-a")
		testsGit(root, "checkout", "-qb", "feat-b", "origin/feat-a")
		pushTestWrite(t, filepath.Join(root, "b-only"), "child\n")
		pushTestWrite(t, filepath.Join(root, "tracked.txt"), "child side\n")
		testsGit(root, "add", "b-only", "tracked.txt")
		testsGit(root, "commit", "-qm", "child")
		b1 := testsGit(root, "rev-parse", "HEAD")
		if reviewedChild {
			tree := testsGit(root, "rev-parse", "HEAD^{tree}")
			id := pushTestOriginID(t, root)
			pushTestRecordScoped(t, root, tree, b1, &id)
		}
		testsGit(root, "checkout", "-q", "main")
		pushTestWrite(t, filepath.Join(root, "m-only"), "default\n")
		pushTestWrite(t, filepath.Join(root, "tracked.txt"), "default side\n")
		testsGit(root, "add", "m-only", "tracked.txt")
		testsGit(root, "commit", "-qm", "default advance")
		m1 := testsGit(root, "rev-parse", "HEAD")
		testsGit(root, "push", "-q", "origin", "main")
		testsGit(root, "checkout", "-q", "feat-b")
		if pushTestStatus(t, root, "merge", "origin/main") == 0 {
			t.Fatal("the merge did not conflict")
		}
		pushTestWrite(t, filepath.Join(root, "tracked.txt"), "resolved\n")
		testsGit(root, "add", "tracked.txt")
		testsGit(root, "commit", "-qm", "resolve")
		result := pushTestCapture(t, root, start)
		expected := a1
		if reviewedChild {
			expected = b1
		}
		if got := pushTestBaseCommit(result.Base); got != expected {
			t.Fatal(got)
		}
		if !slices.Equal(result.Delta.MergedIn, []string{m1}) {
			t.Fatal(result.Delta.MergedIn)
		}
		if result.Stacked == nil {
			t.Fatal("the capture is not stacked")
		}
		files := pushTestFilePaths(result)
		if slices.Contains(files, "a-only") || slices.Contains(files, "m-only") {
			t.Fatal(files)
		}
		if slices.Contains(files, "b-only") == reviewedChild {
			t.Fatal(files)
		}
		if !strings.Contains(result.Delta.Patch, "+resolved") {
			t.Fatal(result.Delta.Patch)
		}
		if !reviewedChild {
			old, err := CapturePushableCommits(versionGit{"2.38.0"}, root, start)
			if err != nil {
				t.Fatal(err)
			}
			if got := pushTestBaseCommit(old.Base); got != m1 {
				t.Fatal(got)
			}
			if old.Stacked != nil {
				t.Fatal("the old-Git capture is stacked")
			}
			if old.Delta.PushReviewWarning != nil {
				t.Fatal(*old.Delta.PushReviewWarning)
			}
			if !strings.Contains(old.Delta.Patch, "+child") || !strings.Contains(old.Delta.Patch, "+resolved") {
				t.Fatal(old.Delta.Patch)
			}
		}
	}
}

func TestStackedBaselineIsNotReusedAfterOriginURLChanges(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feat-a")
	prerequisite := pushTestCommit(t, root, "prerequisite")
	testsGit(root, "push", "-q", "origin", "feat-a")
	testsGit(root, "checkout", "-qb", "feat-b", "origin/feat-a")
	b1 := pushTestCommit(t, root, "child")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	id := pushTestOriginID(t, root)
	pushTestRecordScoped(t, root, tree, b1, &id)
	pushTestCommit(t, root, "followup")
	newOrigin := filepath.Join(temp, "another.git")
	testsGit(temp, "init", "--bare", "-q", "-b", "main", newOrigin)
	testsGit(root, "push", "-q", newOrigin, "refs/heads/main:refs/heads/main", "refs/heads/feat-a:refs/heads/feat-a")
	testsGit(root, "remote", "set-url", "origin", newOrigin)
	testsGit(root, "fetch", "-q", "--prune", "origin")
	testsGit(root, "remote", "set-head", "origin", "--auto")
	result := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(result.Base); got != prerequisite {
		t.Fatal(got)
	}
	if result.Stacked == nil {
		t.Fatal("the capture is not stacked")
	}
	_, _, err := SetReviewBase(checkpoint.SystemGit{}, root, b1)
	if err == nil || !strings.Contains(err.Error(), "different remote URL") || !strings.Contains(err.Error(), `base: "default"`) {
		t.Fatal(err)
	}
	third := filepath.Join(temp, "third.git")
	testsGit(temp, "init", "--bare", "-q", "-b", "main", third)
	testsGit(root, "push", "-q", third, "refs/heads/main:refs/heads/main")
	testsGit(root, "remote", "set-url", "origin", third)
	testsGit(root, "fetch", "-q", "--prune", "origin")
	testsGit(root, "remote", "set-head", "origin", "--auto")
	result = pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(result.Base); got != start {
		t.Fatal(got)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
	testsGit(root, "remote", "remove", "origin")
	_, _, err = SetReviewBase(checkpoint.SystemGit{}, root, b1)
	if err == nil || !strings.Contains(err.Error(), "different remote URL") || !strings.Contains(err.Error(), `base: "default"`) {
		t.Fatal(err)
	}
	_, _, err = SetReviewBase(checkpoint.SystemGit{}, root, "HEAD")
	if err == nil || !strings.Contains(err.Error(), "call request_review first") {
		t.Fatal(err)
	}
}

func TestRevertedRemoteTreeDoesNotInheritAFullReviewReceipt(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feat-a")
	reviewed := pushTestCommit(t, root, "reviewed")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, reviewed)
	pushTestCommit(t, root, "later change")
	testsGit(root, "revert", "--no-edit", "HEAD")
	reverted := testsGit(root, "rev-parse", "HEAD")
	if reviewed == reverted {
		t.Fatal("the revert is the reviewed commit")
	}
	if testsGit(root, "rev-parse", "HEAD^{tree}") != tree {
		t.Fatal("the revert changed the tree")
	}
	testsGit(root, "push", "-q", "origin", "feat-a")
	testsGit(root, "checkout", "-qb", "feat-b", "origin/feat-a")
	pushTestCommit(t, root, "child")
	result := pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(result.Base); got != reverted {
		t.Fatal(got)
	}
	if result.Stacked == nil {
		t.Fatal("the capture is not stacked")
	}
}

func TestStackedConflictReviewsOnlyTheResolutionWithBothReceiptTiers(t *testing.T) {
	for _, reviewPrerequisite := range []bool{false, true} {
		temp := pushTestRepository(t)
		root := filepath.Join(temp, "checkout")
		start := testsGit(root, "rev-parse", "HEAD")
		testsGit(root, "checkout", "-qb", "feat-a")
		a1 := pushTestCommit(t, root, "prerequisite")
		testsGit(root, "push", "-q", "origin", "feat-a")
		testsGit(root, "checkout", "-qb", "feat-b", "origin/feat-a")
		b1 := pushTestCommit(t, root, "branch change")
		bTree := testsGit(root, "rev-parse", "HEAD^{tree}")
		pushTestRecordReviewed(t, root, bTree, b1)
		testsGit(root, "checkout", "-q", "feat-a")
		a2 := pushTestCommit(t, root, "prerequisite change")
		aTree := testsGit(root, "rev-parse", "HEAD^{tree}")
		testsGit(root, "push", "-q", "origin", "feat-a")
		if reviewPrerequisite {
			pushTestRecordReviewed(t, root, aTree, a2)
		}
		testsGit(root, "checkout", "-q", "feat-b")
		if pushTestStatus(t, root, "merge", "origin/feat-a") == 0 {
			t.Fatal("the merge did not conflict")
		}
		pushTestWrite(t, filepath.Join(root, "tracked.txt"), "resolved\n")
		testsGit(root, "add", "tracked.txt")
		testsGit(root, "commit", "-qm", "resolve")
		captured := pushTestCapture(t, root, start)
		if merged, ok := captured.Base.(PushBaseMergedReviewPoint); !ok || merged.Commit != b1 || merged.MergeBase != a2 {
			t.Fatalf("%#v", captured.Base)
		}
		if (captured.Stacked != nil) == reviewPrerequisite {
			t.Fatal(captured.Stacked)
		}
		if !strings.Contains(captured.Delta.Patch, "+resolved") {
			t.Fatal(captured.Delta.Patch)
		}
		if len(captured.Delta.Files) != 1 {
			t.Fatal(captured.Delta.Files)
		}
		old, err := CapturePushableCommits(versionGit{"2.38.0"}, root, start)
		if err != nil {
			t.Fatal(err)
		}
		if mergeBase, ok := old.Base.(PushBaseMergeBase); !ok || mergeBase.Commit != a2 {
			t.Fatalf("%#v", old.Base)
		}
		if old.Delta.PushReviewWarning != nil {
			t.Fatal(*old.Delta.PushReviewWarning)
		}
		if !strings.Contains(old.Delta.Patch, "+resolved") {
			t.Fatal(old.Delta.Patch)
		}
		if a1 == a2 {
			t.Fatal("the prerequisite did not change")
		}
	}
}

func TestMultipleBoundariesRequireAReviewedPointCoveringTheOthers(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feat-a")
	pushTestCommit(t, root, "prerequisite")
	a2 := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "push", "-q", "origin", "feat-a")
	testsGit(root, "checkout", "-q", "main")
	pushTestWrite(t, filepath.Join(root, "default-only"), "default\n")
	testsGit(root, "add", "default-only")
	testsGit(root, "commit", "-qm", "advance default")
	m1 := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-qb", "feat-b", start)
	testsGit(root, "merge", "-q", "--no-edit", "origin/main")
	b1 := pushTestCommit(t, root, "branch change")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	pushTestRecordReviewed(t, root, tree, b1)
	if pushTestStatus(t, root, "merge", "origin/feat-a") == 0 {
		t.Fatal("the merge did not conflict")
	}
	pushTestWrite(t, filepath.Join(root, "tracked.txt"), "resolved\n")
	testsGit(root, "add", "tracked.txt")
	testsGit(root, "commit", "-qm", "resolve")
	result := pushTestCapture(t, root, start)
	if merged, ok := result.Base.(PushBaseMergedReviewPoint); !ok || merged.Commit != b1 || merged.MergeBase != a2 {
		t.Fatalf("%#v", result.Base)
	}
	if result.Stacked == nil {
		t.Fatal("the capture is not stacked")
	}
	if !strings.Contains(result.Delta.Patch, "+resolved") {
		t.Fatal(result.Delta.Patch)
	}
	if len(result.Delta.Files) != 1 {
		t.Fatal(result.Delta.Files)
	}

	// Two independently published feature tips without a review point covering
	// the other boundary cannot establish a safe stacked base.
	testsGit(root, "checkout", "-qb", "feat-c", start)
	pushTestWrite(t, filepath.Join(root, "third-only"), "third\n")
	testsGit(root, "add", "third-only")
	testsGit(root, "commit", "-qm", "third")
	testsGit(root, "push", "-q", "origin", "feat-c")
	testsGit(root, "checkout", "-qb", "unreviewed", start)
	testsGit(root, "merge", "-q", "--no-edit", "origin/feat-a")
	testsGit(root, "merge", "-q", "--no-edit", "origin/feat-c")
	result = pushTestCapture(t, root, start)
	if got := pushTestBaseCommit(result.Base); got != start {
		t.Fatal(got)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
	if m1 == start {
		t.Fatal("the default branch did not advance")
	}
}

func TestPublishedBatchContainingUnbaselinedOverrideDoesNotHideIt(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	initial := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	b1 := pushTestCommit(t, root, "overridden")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := checkpoint.RecordOverriddenTree(checkpoint.SystemGit{}, root, tree, b1); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "push", "-q", "origin", "HEAD:refs/heads/automerge/batch-1")
	pushTestCommit(t, root, "later")
	result := pushTestCapture(t, root, initial)
	if got := pushTestBaseCommit(result.Base); got != initial {
		t.Fatal(got)
	}
	if result.Stacked != nil {
		t.Fatal("the capture is stacked")
	}
	if !strings.Contains(result.Delta.Patch, "+later") {
		t.Fatal(result.Delta.Patch)
	}
}

func TestStackedOverrideBaselineStaysStackedAndCannotHideFullBaseline(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	testsGit(root, "checkout", "-qb", "feature")
	full := pushTestCommit(t, root, "full")
	fullTree := testsGit(root, "rev-parse", "HEAD^{tree}")
	if err := RecordReviewBase(checkpoint.SystemGit{}, root, fullTree, full); err != nil {
		t.Fatal(err)
	}
	stacked := pushTestCommit(t, root, "stacked")
	tree := testsGit(root, "rev-parse", "HEAD^{tree}")
	for _, invalid := range []string{"", "../other", "ABC", "bad/ref"} {
		if err := RecordReviewBaseWithScope(checkpoint.SystemGit{}, root, tree, stacked, &invalid); err == nil {
			t.Fatalf("%q was accepted as a review remote identity", invalid)
		}
		if err := pushTestRecordStackedOverridden(t, root, tree, stacked, invalid); err == nil {
			t.Fatalf("%q was accepted as an override remote identity", invalid)
		}
	}
	id := pushTestOriginID(t, root)
	if err := pushTestRecordStackedOverridden(t, root, tree, stacked, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SetReviewBase(checkpoint.SystemGit{}, root, stacked); err != nil {
		t.Fatal(err)
	}
	if got := testsGit(root, "rev-parse", "refs/mj/reviewed-stacked/"+id+"/"+tree); got != stacked {
		t.Fatal(got)
	}
	if pushTestStatus(t, root, "show-ref", "--verify", "--quiet", "refs/mj/reviewed/"+tree) == 0 {
		t.Fatal("the stacked baseline was recorded as a full review")
	}
	_, _, found, err := LaterReviewBase(checkpoint.SystemGit{}, root, full)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Fatal("a later review base was found")
	}
}

func TestCommitLandedOnRemoteDefaultTracksDirectAndMergedPushes(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	earlier := pushTestCommit(t, root, "earlier")
	landed := pushTestCommit(t, root, "landed")
	testsGit(root, "push", "-q", "origin", "main")
	// Re-reviewing HEAD right after pushing (when capture falls back to the
	// session-start base) still includes the landed commit, so declines stay.
	sameHead := pushTestCaptureWithMode(t, root, start, ReviewBaseModeAuto)
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, landed, sameHead); err != nil || ok {
		t.Fatalf("a capture still containing the landed commit must not reset it: %v %v", ok, err)
	}
	// Re-reviewing an ancestor of the landed commit from session start also keeps declines.
	earlierCapture := PushCapture{Base: PushBaseSessionStart{Commit: start}, HeadCommit: earlier}
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, landed, earlierCapture); err != nil || ok {
		t.Fatalf("a capture covering an ancestor of the landed commit must not reset it: %v %v", ok, err)
	}
	// Once HEAD moves past the landed commit, capture excludes it and resets.
	pushTestCommit(t, root, "after")
	afterCapture := pushTestCaptureWithMode(t, root, start, ReviewBaseModeAuto)
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, landed, afterCapture); err != nil || !ok {
		t.Fatalf("a landed commit excluded by the next capture resets: %v %v", ok, err)
	}
	// A merge pushed to the default branch contains the merged commit.
	testsGit(root, "checkout", "-qb", "feature")
	feature := pushTestCommit(t, root, "feature")
	testsGit(root, "push", "-q", "origin", "feature")
	testsGit(root, "checkout", "-q", "main")
	testsGit(root, "merge", "-q", "--no-ff", "-m", "merge feature", "feature")
	testsGit(root, "push", "-q", "origin", "main")
	pushTestCommit(t, root, "after merge")
	afterMerge := pushTestCaptureWithMode(t, root, start, ReviewBaseModeAuto)
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, feature, afterMerge); err != nil || !ok {
		t.Fatalf("a merged commit excluded by the next capture resets: %v %v", ok, err)
	}
	// Continuing on the merged feature branch with a new commit also resets.
	testsGit(root, "checkout", "-q", "feature")
	pushTestCommit(t, root, "next on feature")
	nextOnFeature := pushTestCaptureWithMode(t, root, start, ReviewBaseModeAuto)
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, feature, nextOnFeature); err != nil || !ok {
		t.Fatalf("a merged commit excluded on its own branch resets: %v %v", ok, err)
	}
	// A sibling commit B sharing commit `earlier` with `landed` (both already on
	// origin/main) must not reset when capture falls back to `start` before
	// `earlier`, because the diff still includes `earlier`.
	testsGit(root, "checkout", "-qb", "sibling", earlier)
	if err := os.WriteFile(filepath.Join(root, "sibling.txt"), []byte("sibling\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testsGit(root, "add", "sibling.txt")
	testsGit(root, "commit", "-qm", "sibling")
	sibling := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-q", "main")
	testsGit(root, "merge", "-q", "--no-ff", "-m", "merge sibling", "sibling")
	testsGit(root, "push", "-q", "origin", "main")
	testsGit(root, "checkout", "-q", sibling)
	siblingCapture := pushTestCaptureWithMode(t, root, start, ReviewBaseModeAuto)
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, landed, siblingCapture); err != nil || ok {
		t.Fatalf("a merged sibling sharing commits after base must not reset: %v %v", ok, err)
	}
	// Adding a new commit on top of sibling advances the base to sibling
	// (which contains `earlier`), so the next capture resets cleanly.
	pushTestCommit(t, root, "after sibling")
	afterSibling := pushTestCaptureWithMode(t, root, start, ReviewBaseModeAuto)
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, landed, afterSibling); err != nil || !ok {
		t.Fatalf("a new commit past the merged sibling resets: %v %v", ok, err)
	}
}

func TestCommitLandedOnRemoteDefaultIgnoresFeatureBranchPushes(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	start := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "checkout", "-qb", "feature")
	feature := pushTestCommit(t, root, "feature only")
	testsGit(root, "push", "-q", "origin", "feature")
	// Someone else advances the default branch with unrelated history.
	testsGit(root, "checkout", "-q", "main")
	pushTestCommit(t, root, "unrelated")
	testsGit(root, "push", "-q", "origin", "main")
	next := pushTestCommit(t, root, "next unrelated")
	capture := PushCapture{Base: PushBaseMergeBase{Commit: start}, HeadCommit: next}
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, feature, capture); err != nil || ok {
		t.Fatalf("a feature-branch push has not landed on the default branch: %v %v", ok, err)
	}
}

func TestCommitLandedOnRemoteDefaultRequiresConfirmedOriginHead(t *testing.T) {
	// A local-only repository with refs/heads/main has no origin/HEAD.
	local := t.TempDir()
	testsGit(local, "init", "-q", "-b", "main")
	testsGit(local, "config", "user.name", "Review Test")
	testsGit(local, "config", "user.email", "review@example.test")
	commit := pushTestCommit(t, local, "local only")
	afterLocal := pushTestCommit(t, local, "after local")
	localCapture := PushCapture{Base: PushBaseMergeBase{Commit: commit}, HeadCommit: afterLocal}
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, local, commit, localCapture); err != nil || ok {
		t.Fatalf("a local refs/heads/main is not a remote landing: %v %v", ok, err)
	}
	// When origin/HEAD is unset, pushing to origin/main must not be guessed as
	// landing on the remote's default branch (e.g. a trunk-default repository).
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	testsGit(root, "remote", "set-head", "origin", "-d")
	onMain := pushTestCommit(t, root, "on main without origin HEAD")
	testsGit(root, "push", "-q", "origin", "main")
	afterMain := pushTestCommit(t, root, "after main")
	mainCapture := PushCapture{Base: PushBaseMergeBase{Commit: onMain}, HeadCommit: afterMain}
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, onMain, mainCapture); err != nil || ok {
		t.Fatalf("unset origin/HEAD must not guess origin/main: %v %v", ok, err)
	}
}

func TestCommitLandedOnRemoteDefaultRejectsInvalidRevisions(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	head := testsGit(root, "rev-parse", "HEAD")
	capture := PushCapture{Base: PushBaseMergeBase{Commit: head}, HeadCommit: head}
	for _, revision := range []string{"", "--all", strings.Repeat("0", 40)} {
		ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, revision, capture)
		if err != nil || ok {
			t.Fatalf("%q is not a landed commit: %v %v", revision, ok, err)
		}
	}
}

func TestCommitLandedOnRemoteDefaultFollowsANonStandardRemoteHead(t *testing.T) {
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	root := filepath.Join(temp, "checkout")
	if err := os.Mkdir(origin, 0o777); err != nil {
		t.Fatal(err)
	}
	testsGit(origin, "init", "--bare", "-q", "-b", "develop")
	testsGit(temp, "clone", "-q", origin, root)
	testsGit(root, "config", "user.name", "Review Test")
	testsGit(root, "config", "user.email", "review@example.test")
	start := pushTestCommit(t, root, "start")
	commit := pushTestCommit(t, root, "base")
	testsGit(root, "push", "-q", "origin", "develop")
	testsGit(root, "remote", "set-head", "origin", "develop")
	pushTestCommit(t, root, "after develop")
	developCapture := pushTestCaptureWithMode(t, root, start, ReviewBaseModeAuto)
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, commit, developCapture); err != nil || !ok {
		t.Fatalf("origin/develop is the default branch: %v %v", ok, err)
	}
	testsGit(root, "checkout", "-qb", "main")
	other := pushTestCommit(t, root, "not the default")
	testsGit(root, "push", "-q", "origin", "main")
	afterOther := pushTestCommit(t, root, "after main")
	otherCapture := PushCapture{Base: PushBaseMergeBase{Commit: other}, HeadCommit: afterOther}
	if ok, err := CommitLandedOnRemoteDefault(checkpoint.SystemGit{}, root, other, otherCapture); err != nil || ok {
		t.Fatalf("origin/main is not this remote's default branch: %v %v", ok, err)
	}
}

// refWriteGit reports each update-ref just before it starts.
type refWriteGit struct {
	starting chan<- struct{}
}

func (g refWriteGit) Run(root string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	if command.Arguments[0] == "update-ref" {
		g.starting <- struct{}{}
	}
	return checkpoint.SystemGit{Context: context.Background()}.Run(root, command)
}

// Another process that holds the lock of a reftable repository's refs, which
// is one lock for all of them, must not make a launch fail (#2495).
func TestTheSessionStartWaitsForAnotherProcessToReleaseTheRefLock(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := filepath.Join(t.TempDir(), "checkout")
	git := checkpoint.SystemGit{}
	version, err := CheckedGit(git, "", []string{"version"})
	if err != nil {
		t.Fatal(err)
	}
	// Git has the setting since 2.47. An older Git runs the same steps on the
	// files format, where the other process holds the lock of its own ref only.
	format := []string{}
	if parsed, ok := core.ParseGitVersion(string(version)); ok && slices.Compare(parsed[:], []uint32{2, 47, 0}) >= 0 {
		format = []string{"--ref-format=reftable"}
	}
	testsGit("", append(append([]string{"init", "-q"}, format...), root)...)
	testsGit(root, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "base")
	linked := filepath.Join(filepath.Dir(root), "linked")
	testsGit(root, "worktree", "add", "-q", "--detach", linked)

	// The other process prepares a transaction in a linked worktree, which
	// takes the lock, and holds it until it is told to commit.
	holder := exec.Command("git", "-C", linked, "update-ref", "--stdin")
	input, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = input.Close()
		_ = holder.Wait()
	}()
	if _, err := io.WriteString(input, "start\ncreate refs/heads/other HEAD\nprepare\n"); err != nil {
		t.Fatal(err)
	}
	answers := bufio.NewReader(output)
	for _, want := range []string{"start: ok\n", "prepare: ok\n"} {
		if answer, err := answers.ReadString('\n'); err != nil || answer != want {
			t.Fatalf("the other process answered %q, %v; want %q", answer, err, want)
		}
	}
	starting, result := make(chan struct{}, 1), make(chan error, 1)
	go func() {
		head, err := EnsureSessionStartHead(refWriteGit{starting}, root, "session")
		if err == nil && head == nil {
			err = errors.New("no start was recorded")
		}
		result <- err
	}()
	select {
	case <-starting:
	case err := <-result:
		t.Fatalf("no start was written: %v", err)
	}
	// Time for Git to start, and well over the 100 ms that it waits by default.
	time.Sleep(time.Second)
	if _, err := io.WriteString(input, "commit\n"); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("the launch cannot record its start: %v", err)
	}
	if start, err := SessionStartHead(git, root, "session"); err != nil || start == nil {
		t.Fatalf("the start was not recorded: %v, %v", start, err)
	}
}

// answeringGit ends every command with one recorded failure.
type answeringGit struct{ stderr string }

func (g answeringGit) Run(string, *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	return checkpoint.GitOutput{Status: 128, Stderr: []byte(g.stderr)}, nil
}

// A workspace directory whose repository is out of reach must not be taken for
// one that has nothing to review, whichever Git reports it.
func TestAMissingRepositoryIsAnErrorAndAPlainDirectoryIsNot(t *testing.T) {
	for stderr, wantError := range map[string]bool{
		"fatal: not a git repository (or any of the parent directories): .git\n": false,
		"fatal: not a git repository: /unmounted\n":                              true,
		"fatal: gitfile does not point to a valid repository: /project/.git\n":   true,
	} {
		root, found, err := RepositoryRoot(answeringGit{stderr}, t.TempDir())
		if found || (err != nil) != wantError {
			t.Errorf("%q: root = %q, %v, %v", stderr, root, found, err)
		}
	}
}

// warningCount counts the records at WARN or above.
type warningCount struct {
	mu    sync.Mutex
	count int
}

func (w *warningCount) Enabled(context.Context, slog.Level) bool { return true }
func (w *warningCount) Handle(_ context.Context, record slog.Record) error {
	if record.Level >= slog.LevelWarn {
		w.mu.Lock()
		w.count++
		w.mu.Unlock()
	}
	return nil
}
func (w *warningCount) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warningCount) WithGroup(string) slog.Handler      { return w }

// A worker that stops cancels the review capture it was running. Discovery
// then ends without a warning, as AGENTS.md asks of an expected
// cancellation, and probes no further root.
func TestACancelledRepositoryDiscoveryEndsWithoutAWarning(t *testing.T) {
	warnings := &warningCount{}
	previous := slog.Default()
	slog.SetDefault(slog.New(warnings))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	discovered := DiscoverRepositories(checkpoint.SystemGit{Context: ctx}, []string{t.TempDir(), t.TempDir()})
	if len(discovered) != 0 {
		t.Fatalf("a cancelled discovery found %v", discovered)
	}
	warnings.mu.Lock()
	defer warnings.mu.Unlock()
	if warnings.count != 0 {
		t.Fatalf("a cancelled discovery logged %d warnings", warnings.count)
	}
}

// A review capture's look at a workspace directory runs under the request's
// context: when the context ends, RepositoryRoot returns without waiting for
// a stat that the directory's file system does not answer (#3027).
func TestRepositoryRootCancelsDuringStalledReviewRead(t *testing.T) {
	root := t.TempDir()

	entered, stall, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	repositoryRootStat = func(string) (os.FileInfo, error) {
		defer close(finished)
		close(entered)
		<-stall
		return nil, errors.New("late read failure")
	}
	// The abandoned read ends before the test does.
	t.Cleanup(func() {
		close(stall)
		select {
		case <-entered:
			<-finished
		default:
		}
		repositoryRootStat = os.Stat
	})
	result := make(chan error, 1)
	go func() {
		_, _, err := RepositoryRoot(checkpoint.SystemGit{Context: ctx}, root)
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("returned before the read: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("read never started")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation waited for the stalled read")
	}
}

// Origin's fetch refspecs, not the path refs/remotes/origin/, tell which
// remote-tracking refs hold origin's branches. A checkout that fetches origin
// elsewhere leaves stale refs, and a cached HEAD naming one, at the path
// (#3013).
func TestCaptureReadsOriginsDefaultBranchThroughItsFetchRefspecs(t *testing.T) {
	temp := pushTestRepository(t)
	root := filepath.Join(temp, "checkout")
	initial := testsGit(root, "rev-parse", "HEAD")
	testsGit(root, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/custom/*")
	testsGit(root, "checkout", "-qb", "upstream")
	upstream := pushTestCommit(t, root, "upstream")
	testsGit(root, "push", "-q", "origin", "upstream:main")
	testsGit(root, "fetch", "-q", "origin")
	testsGit(root, "checkout", "-qb", "feature", "refs/remotes/custom/main")
	pushTestCommit(t, root, "session")
	capture := pushTestCapture(t, root, initial)
	if want := (PushBaseMergeBase{DefaultBranch: "refs/remotes/custom/main", Commit: upstream}); capture.Base != PushBase(want) {
		t.Fatalf("base %#v, want %#v", capture.Base, want)
	}
	if capture.Stacked != nil {
		t.Fatal("origin's cached HEAD names a ref origin no longer fetches, yet the capture is stacked")
	}
}
