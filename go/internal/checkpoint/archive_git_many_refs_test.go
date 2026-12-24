package checkpoint

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// manyRefs is enough refs for their names to outgrow a Windows command line.
const manyRefs = 1500

// windowsCommandLineLimit is the length of the longest command line
// CreateProcess accepts, including its closing NUL.
const windowsCommandLineLimit = 32767

// strictGit runs the system's Git, but refuses a command line Windows cannot
// start and revision input Git before 2.42 refuses, whichever system and Git
// run the tests.
type strictGit struct{}

func (strictGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	line := strings.Join(append([]string{"git"}, HostGitArguments(command.Arguments)...), " ")
	if len(line)+1 > windowsCommandLineLimit {
		return GitOutput{}, fmt.Errorf("run git in %s: the command line has %d characters: The filename or extension is too long", repository, len(line))
	}
	if refusedRevisionInput(command) {
		return GitOutput{Status: 128, Stderr: []byte("fatal: options not supported in --stdin mode\n")}, nil
	}
	return SystemGit{}.Run(repository, command)
}

func gitWithInput(t testing.TB, repository string, input string, arguments ...string) string {
	t.Helper()
	return strings.TrimSpace(string(archiveMust[[]byte](t)(
		gitBytes(SystemGit{}, repository, arguments, []byte(input), "prepare the test repository"))))
}

func createRefs(t testing.TB, repository string, refs map[string]string) {
	t.Helper()
	var transaction strings.Builder
	for _, name := range gitSortedKeys(refs) {
		fmt.Fprintf(&transaction, "create %s %s\n", name, refs[name])
	}
	gitWithInput(t, repository, transaction.String(), "update-ref", "--stdin")
}

// bundledRefs writes the bundle to a file and returns the file and the refs
// the bundle lists.
func bundledRefs(t testing.TB, repository string, bundle []byte) (string, map[string]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "saved.bundle")
	archiveWriteFile(t, path, bundle)
	refs := map[string]string{}
	for _, line := range gitLines(gitLine(repository, "bundle", "list-heads", path)) {
		oid, name, _ := strings.Cut(line, " ")
		refs[name] = oid
	}
	return path, refs
}

func requireRefs(t testing.TB, got map[string]string, want map[string]string) {
	t.Helper()
	for name, oid := range want {
		if got[name] != oid {
			t.Errorf("%s = %q, want %q", name, got[name], oid)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected ref %s", name)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

func TestACloneWithMoreRefsThanFitOnACommandLineIsCaptured(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(origin, "rev-parse", "HEAD")
	source := cloneRepository(t, directory, origin, "source")
	archiveWriteFile(t, filepath.Join(source, "tracked.txt"), []byte("stashed\n"))
	git(source, "stash", "push", "-q")
	commitFile(t, source, "main.txt", []byte("main work\n"), "main work")
	head := gitLine(source, "rev-parse", "HEAD")
	side := gitLine(source, "commit-tree", "HEAD^{tree}", "-p", base, "-m", "side")

	// A tag of the base has no commit to save, but its own object is new.
	git(source, "tag", "-a", "annotated", base, "-m", "annotated")
	// The base has none of these objects.
	blob := gitWithInput(t, source, "tagged blob", "hash-object", "-w", "--stdin")
	refs := map[string]string{
		"refs/tags/--not": side, "refs/heads/-dash": side, "refs/heads/ünï": side,
		"refs/tags/blob": blob, "refs/tags/tree": gitLine(source, "rev-parse", "HEAD^{tree}"),
		"refs/notes/commits": side, "refs/notes/other": head,
	}
	atBase := map[string]string{}
	for index := range manyRefs {
		name := fmt.Sprintf("refs/%s/many/%08d", []string{"heads", "tags", "notes"}[index%3], index)
		switch index % 4 {
		case 0:
			atBase[name] = base
		case 1:
			refs[name] = side
		default:
			refs[name] = head
		}
	}
	createRefs(t, source, refs)
	createRefs(t, source, atBase)
	refs["refs/heads/main"] = head
	refs["refs/tags/annotated"] = gitLine(source, "rev-parse", "refs/tags/annotated")

	snapshot, err := CollectGitSnapshot(strictGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(base),
	})
	if err != nil {
		t.Fatal(err)
	}
	saved := maps.Clone(refs)
	maps.Copy(saved, atBase)
	requireRefs(t, snapshot.Metadata.SavedRefs, saved)

	fresh := cloneRepository(t, directory, origin, "fresh")
	bundle, listed := bundledRefs(t, fresh, snapshot.CommittedBundle)
	bundled := maps.Clone(refs)
	bundled["HEAD"] = head
	for name, oid := range listed {
		if strings.HasPrefix(name, "refs/mj-checkpoint/") && strings.Contains(name, "/stash/") {
			bundled[name] = oid
			if want := gitLine(source, "rev-parse", "refs/stash"); oid != want {
				t.Fatalf("stash = %s, want %s", oid, want)
			}
		}
	}
	if len(bundled) != len(refs)+2 {
		t.Fatal("the bundle does not hold the stash entry")
	}
	// Git leaves out a ref whose commit the base already holds.
	requireRefs(t, listed, bundled)
	git(fresh, "bundle", "verify", bundle)
	git(fresh, "bundle", "unbundle", bundle)
	createRefs(t, fresh, map[string]string{"refs/tags/blob": blob, "refs/heads/side": side, "refs/heads/work": head,
		"refs/tags/annotated": refs["refs/tags/annotated"]})
	git(fresh, "fsck", "--connectivity-only")
}

func TestASessionDeltaWithMoreReviewRefsThanFitOnACommandLineIsCaptured(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked.txt", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	commitFile(t, source, "main.txt", []byte("main work\n"), "main work")
	head := gitLine(source, "rev-parse", "HEAD")
	linked := filepath.Join(source, "linked")
	git(source, "worktree", "add", "-q", "--detach", linked)
	commitFile(t, linked, "linked.txt", []byte("linked work\n"), "linked work")
	linkedHead := gitLine(linked, "rev-parse", "HEAD")
	reviewed := gitLine(source, "commit-tree", "HEAD^{tree}", "-p", "origin/main", "-m", "reviewed")
	refs := map[string]string{}
	for index := range manyRefs {
		refs[fmt.Sprintf("refs/mj/reviewed/%08d", index)] = reviewed
	}
	createRefs(t, source, refs)

	snapshot, err := CollectGitSnapshot(strictGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeSessionDelta{},
	})
	if err != nil {
		t.Fatal(err)
	}
	requireRefs(t, snapshot.Metadata.SavedRefs, refs)
	fresh := cloneRepository(t, directory, origin, "fresh")
	bundle, listed := bundledRefs(t, fresh, snapshot.CommittedBundle)
	bundled := maps.Clone(refs)
	bundled["HEAD"] = head
	for name, oid := range listed {
		if strings.HasPrefix(name, "refs/mj-checkpoint/") && oid == linkedHead {
			bundled[name] = oid
		}
	}
	if len(bundled) != len(refs)+2 {
		t.Fatal("the bundle does not hold the linked worktree's commit")
	}
	requireRefs(t, listed, bundled)
	git(fresh, "bundle", "verify", bundle)
}

// Making thousands of linked worktrees is slow, so this hands their pins
// over directly.
func TestLinkedWorktreePinsThatDoNotFitOnACommandLineAreBundled(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "tracked.txt", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	base := gitLine(source, "rev-parse", "HEAD")
	work := gitLine(source, "commit-tree", "HEAD^{tree}", "-p", base, "-m", "linked work")
	pins := map[string]string{}
	for index := range manyRefs {
		pins[fmt.Sprintf("refs/mj-checkpoint/capture/worktree/%08d", index)] = work
	}
	createRefs(t, source, pins)
	worktrees := make([]preparedWorktree[[]byte], len(pins))
	for _, mode := range []GitHistoryMode{GitHistoryModeSessionDelta{}, GitHistoryModeCloneFrom(base)} {
		history := gitHistorySelection{baseCommit: base}
		if err := includeWorktreeHistory(strictGit{}, source, mode, &history, worktrees, gitSortedKeys(pins)); err != nil {
			t.Fatal(err)
		}
		bundle, err := inlinePayloads{}.git(strictGit{}, source, history.bundle.bundleCommand(), "bundle the pins")
		if err != nil {
			t.Fatal(err)
		}
		path, listed := bundledRefs(t, source, bundle)
		requireRefs(t, listed, pins)
		git(source, "bundle", "verify", path)
	}

	// Git counts no commits for an empty list. That must not pass for a
	// checkout with nothing to save.
	history := gitHistorySelection{baseCommit: base}
	if err := includeWorktreeHistory(strictGit{}, source, GitHistoryModeSessionDelta{}, &history, worktrees, nil); err == nil {
		t.Fatal("linked worktrees without pins were taken for no commits to save")
	}
}

func TestASessionBundleHoldsMoreSelectedRefsThanFitOnACommandLine(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	source := filepath.Join(directory, "source")
	initializeRepository(t, source)
	commitFile(t, source, "tracked.txt", []byte("base\n"), "base")
	base := gitLine(source, "rev-parse", "HEAD")
	commitFile(t, source, "main.txt", []byte("main work\n"), "main work")
	head := gitLine(source, "rev-parse", "HEAD")
	refs := map[string]string{"refs/heads/-dash": head, "refs/tags/--all": head}
	for index := range manyRefs {
		refs[fmt.Sprintf("refs/heads/many/%08d", index)] = head
	}
	createRefs(t, source, refs)
	createRefs(t, source, map[string]string{"refs/heads/unselected": head})

	bundle, exportErr := SessionBundleBytes(strictGit{}, source, &base, nil, false, gitSortedKeys(refs))
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	path, listed := bundledRefs(t, source, bundle)
	refs["HEAD"] = head
	requireRefs(t, listed, refs)
	git(source, "bundle", "verify", path)
}

func TestARebaseOfMoreCommitsThanFitOnACommandLineIsCaptured(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	operationStepOK(t, lab.source, "switch", "-q", "main")
	commitFile(t, lab.source, "a.txt", []byte("main\n"), "main work")
	// Every commit of the topic conflicts with main, so the rebase stops at
	// the first and its todo list names the rest.
	const commits = 900
	var topic strings.Builder
	for index := range commits {
		fmt.Fprintf(&topic, "commit refs/heads/topic\ncommitter Test <test@example.test> %d +0000\ndata 5\ntopic\n", 1700000000+index)
		if index == 0 {
			fmt.Fprintf(&topic, "from %s\n", lab.base)
		}
		content := fmt.Sprintf("topic %08d\n", index)
		fmt.Fprintf(&topic, "M 100644 inline a.txt\ndata %d\n%s\n", len(content), content)
	}
	gitWithInput(t, lab.source, topic.String(), "fast-import", "--quiet")
	operationStepOK(t, lab.source, "switch", "-q", "topic")
	operationStepStops(t, lab.source, "rebase", "main")

	snapshot, err := CollectGitSnapshot(strictGit{}, lab.source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base),
	})
	if err != nil {
		t.Fatal(err)
	}
	fresh := cloneRepository(t, lab.directory, lab.origin, "fresh")
	bundle, listed := bundledRefs(t, fresh, snapshot.CommittedBundle)
	git(fresh, "bundle", "unbundle", bundle)
	for name, oid := range listed {
		if !strings.HasSuffix(name, "/operation/objects") {
			continue
		}
		carried := strings.Fields(gitLine(fresh, "rev-list", "--parents", "-n", "1", oid))[1:]
		for _, commit := range strings.Fields(gitLine(lab.source, "rev-list", lab.base+"..refs/heads/topic")) {
			if !slices.Contains(carried, commit) {
				t.Fatalf("the bundle does not carry commit %s of the rebase", commit)
			}
		}
		// Whoever captures it, the same operation makes the same commit.
		if checked := gitLine(fresh, "cat-file", "commit", oid); !strings.Contains(checked,
			"\nauthor Mjolnir <mjolnir@localhost> 0 +0000\ncommitter Mjolnir <mjolnir@localhost> 0 +0000\n\nMjolnir checkpoint: ") {
			t.Fatalf("unexpected commit text: %s", checked)
		}
		return
	}
	t.Fatal("the bundle does not carry the rebase's commits")
}
