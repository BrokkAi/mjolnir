//go:build unix

package checkpoint

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Git prints each path it is asked for as it is, followed by one line feed.
// A checkout whose directory name holds a line break or ends in a space or a
// line break is still one path, so the readers of `rev-parse` ask for one
// path per call, or split a batch only when its line feeds prove it safe, and
// remove only that line feed (#3297). Unix only: Windows
// file names cannot hold a line break.
func TestGitPathReadersKeepLineBreaksAndTrailingSpaces(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(directory string, arguments ...string) string {
		t.Helper()
		out, err := gitBytes(SystemGit{}, directory, arguments, nil, "git "+strings.Join(arguments, " "))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(string(out), "\n")
	}
	main := filepath.Join(base, "app\nmain ")
	nested := filepath.Join(main, "sub\ndir")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	git(main, "init", "-q", "-b", "main")
	git(main, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-q", "--allow-empty", "-m", "base")
	linked := filepath.Join(base, "side\n")
	git(main, "worktree", "add", "-q", "--detach", linked)
	bare := filepath.Join(base, "bare\nrepo ")
	git(base, "init", "-q", "--bare", bare)

	for _, row := range []struct{ directory, topLevel, subdirectory string }{
		{main, main, ""},
		{nested, main, "sub\ndir"},
		{linked, linked, ""},
	} {
		location, err := locateCheckout(SystemGit{}, row.directory)
		if err != nil {
			t.Errorf("locate %q: %v", row.directory, err)
			continue
		}
		subdirectory := ""
		if location.subdirectory != nil {
			subdirectory = *location.subdirectory
		}
		if location.topLevel != row.topLevel || subdirectory != row.subdirectory {
			t.Errorf("%q is in checkout %q below %q, want %q below %q",
				row.directory, location.topLevel, subdirectory, row.topLevel, row.subdirectory)
		}
	}

	for _, directory := range []string{main, linked, bare} {
		wantGitDir := git(directory, "rev-parse", "--absolute-git-dir")
		wantCommon := git(directory, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if gitDir, commonDir, err := gitDirectories(SystemGit{}, directory); err != nil {
			t.Errorf("Git directories of %q: %v", directory, err)
		} else if gitDir != wantGitDir || commonDir != wantCommon {
			t.Errorf("%q has Git directories %q and %q, want %q and %q", directory, gitDir, commonDir, wantGitDir, wantCommon)
		}
		// The scratch locations sit in the Git directory itself, which for a
		// bare repository is the directory with the trailing space.
		index, err := scratchIndexCreate(SystemGit{}, directory)
		if err != nil {
			t.Errorf("scratch index in %q: %v", directory, err)
		} else {
			if filepath.Dir(index.path) != wantGitDir {
				t.Errorf("scratch index %q is not in %q", index.path, wantGitDir)
			}
			index.close()
		}
		quarantine, err := objectQuarantineCreate(SystemGit{}, directory)
		if err != nil {
			t.Errorf("object quarantine in %q: %v", directory, err)
		} else {
			if filepath.Dir(quarantine.directory) != wantGitDir {
				t.Errorf("object quarantine %q is not in %q", quarantine.directory, wantGitDir)
			}
			quarantine.close()
		}
	}

	// One line feed per name proves no path holds a line break, so an
	// ordinary checkout is located by one process; a name with line breaks
	// is asked for once per name after that one.
	ordinary := filepath.Join(base, "ordinary")
	git(base, "init", "-q", "-b", "main", ordinary)
	names := []string{"HEAD", "objects", "rebase-merge"}
	for _, row := range []struct {
		checkout string
		runs     int
	}{
		{ordinary, 1},
		{main, 1 + len(names)},
	} {
		runner := &gitPathRunCounter{}
		located, err := gitPaths(runner, row.checkout, names)
		if err != nil {
			t.Errorf("locate Git entries of %q: %v", row.checkout, err)
			continue
		}
		if len(located) != len(names) {
			t.Errorf("located %d of %d Git entries of %q", len(located), len(names), row.checkout)
		}
		for index, entry := range located {
			if want := filepath.Join(row.checkout, ".git", names[index]); entry[0] != names[index] || entry[1] != want {
				t.Errorf("%s of %q is at %q, want %q", names[index], row.checkout, entry[1], want)
			}
		}
		if runner.gitPathRuns != row.runs {
			t.Errorf("locating Git entries of %q ran %d rev-parse processes, want %d", row.checkout, runner.gitPathRuns, row.runs)
		}
	}
	if located, err := gitPaths(&gitPathRunCounter{}, main, nil); err != nil || located != nil {
		t.Errorf("no names located %v, %v, want nothing", located, err)
	}

	// A shallow origin makes the reader ask for its `shallow` file too.
	head := git(main, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(main, ".git", "shallow"), []byte(head+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	providers, err := localOriginObjectProviders(SystemGit{}, base, main)
	if err != nil {
		t.Errorf("inspect the object storage of %q: %v", main, err)
	} else if providers.repository != main || !slices.Contains(providers.providers, filepath.Join(main, ".git", "objects")) ||
		providers.shallow == nil || *providers.shallow != filepath.Join(main, ".git", "shallow") {
		t.Errorf("object storage of %q is %+v", main, providers)
	}
}

// gitPathRunCounter counts the `rev-parse --git-path` processes it runs.
type gitPathRunCounter struct {
	SystemGit
	gitPathRuns int
}

func (g *gitPathRunCounter) Run(repository string, command *GitCommand) (GitOutput, error) {
	arguments := gitSubcommand(command)
	if len(arguments) > 0 && arguments[0] == "rev-parse" && slices.Contains(arguments, "--git-path") {
		g.gitPathRuns++
	}
	return g.SystemGit.Run(repository, command)
}

func TestBundleKeepsLineBreaksInCommonDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	common := filepath.Join(root, "common\ndir\n")
	snapGit(root, "init", "-b", "main", "--separate-git-dir", common, repo)
	// Git strips trailing line breaks from a gitfile. Point it at the
	// directory's "." entry so the source checkout itself is usable.
	snapMustDo(os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: "+common+"/.\n"), 0o644))
	snapGit(repo, "commit", "--allow-empty", "-m", "base")
	snapGit(repo, "tag", "base")
	frozen := snapMust(freezeCheckout(fileGit{}, repo))
	defer frozen.index.remove()
	head := frozen.head.Commit
	snapGit(repo, "commit", "--allow-empty", "-m", "tip")
	tip := snapGit(repo, "rev-parse", "HEAD")
	revisions := checkpointRevisions(head, map[string]string{"refs/bisect/bad": tip})
	revisions.branchesAndTags = true
	bundle := snapMust(collectBundle(frozen, revisions, inlinePayloads{}))
	_, listed := bundledRefs(t, repo, bundle)
	requireRefs(t, listed, map[string]string{
		"HEAD": head, "refs/heads/main": tip, "refs/tags/base": head, "refs/bisect/bad": tip,
	})
	if got := snapGit(repo, "rev-parse", "HEAD"); got != tip {
		t.Fatalf("source HEAD = %s, want %s", got, tip)
	}
	if gitSucceeds(t, repo, "show-ref", "--verify", "--quiet", "refs/bisect/bad") {
		t.Fatal("bundle created a bisect ref in the source repository")
	}
}
