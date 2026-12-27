//go:build linux

package checkpoint

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A ref name, a remote's name and a fetch refspec need not be UTF-8, and
// such names must not stop a session delta from finding origin's refs, nor
// be dropped from the decision. Linux only: Windows passes Git its arguments
// as UTF-16, and macOS refuses such file names.
func TestSessionDeltaFindsOriginsRefsBesideRefNamesThatAreNotUTF8(t *testing.T) {
	// In a UTF-8 locale, Git's regular expressions do not match bytes that
	// are not UTF-8.
	t.Setenv("LC_ALL", "C.UTF-8")
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	base := gitLine(source, "rev-parse", "HEAD")
	commitFile(t, source, "session.txt", []byte("session\n"), "session work")
	head := gitLine(source, "rev-parse", "HEAD")
	git(source, "update-ref", "refs/heads/unrelated-\xff", base)
	git(source, "update-ref", "refs/remotes/other/unrelated-\xff", base)
	// Origin's only evidence for base is a mapping that is not UTF-8.
	git(source, "config", "--add", "remote.origin.fetch", "+refs/heads/caf\xff/*:refs/remotes/origin-caf\xff/*")
	git(source, "update-ref", "refs/remotes/origin-caf\xff/topic", base)
	git(source, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	git(source, "update-ref", "-d", "refs/remotes/origin/main")
	// Another remote, named in bytes that are not UTF-8, also writes under
	// refs/remotes/origin/, so the session's commit there is not origin's.
	git(source, "config", "remote.other-\xff.url", filepath.Join(directory, "elsewhere"))
	git(source, "config", "remote.other-\xff.fetch", "+refs/heads/caf\xff/*:refs/remotes/origin/fork/*")
	git(source, "update-ref", "refs/remotes/origin/fork/topic", head)

	if ok, err := HasOriginRefs(SystemGit{}, source); err != nil || !ok {
		t.Fatalf("HasOriginRefs = %v, %v", ok, err)
	}
	snapshot, err := CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeSessionDelta{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := bundlePrerequisites(t, snapshot.CommittedBundle); !slices.Equal(got, []string{base}) {
		t.Fatalf("snapshot bundle requires %q, want %q", got, base)
	}
	exported, exportErr := SessionBundleBytes(SystemGit{}, source, nil, nil, true, []string{"refs/heads/main"})
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	if got := bundlePrerequisites(t, exported); !slices.Equal(got, []string{base}) {
		t.Fatalf("exported bundle requires %q, want %q", got, base)
	}
}

// A checkpoint records saved ref names and HEAD's branch as JSON text, which
// cannot hold a name that is not UTF-8, so capture refuses such a name by
// name instead of failing on the whole listing. A ref it does not save, such
// as a remote-tracking ref or a review baseline pin, does not stop it
// (#3412). Linux only: Windows passes Git its arguments as UTF-16, and macOS
// refuses such file names.
func TestCheckpointCaptureRefusesSavedRefNamesThatAreNotUTF8(t *testing.T) {
	t.Parallel()
	repository := func(t *testing.T) (string, string) {
		directory := t.TempDir()
		origin := filepath.Join(directory, "origin")
		initializeRepository(t, origin)
		commitFile(t, origin, "base.txt", []byte("base\n"), "base")
		source := cloneRepository(t, directory, origin, "source")
		return source, gitLine(source, "rev-parse", "HEAD")
	}
	clone := func(source string, base string) (RepositorySnapshot, error) {
		return CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
			ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(base),
		})
	}
	for _, name := range []string{"refs/heads/feat-\xff", "refs/tags/v-\xff", "refs/notes/n-\xff", "refs/mj/m-\xff"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source, base := repository(t)
			git(source, "update-ref", name, base)
			_, err := clone(source, base)
			if err == nil || !strings.Contains(err.Error(), "not UTF-8; rename or delete "+core.RustOsStrDebug(name)) {
				t.Fatalf("capture error %v", err)
			}
		})
	}
	// Review refs are saved by every capture, not only a clone's.
	t.Run("review ref", func(t *testing.T) {
		t.Parallel()
		source, _ := repository(t)
		name := "refs/mj/m-\xff"
		git(source, "update-ref", name, "HEAD")
		for _, capture := range []func() (RepositorySnapshot, error){
			func() (RepositorySnapshot, error) {
				return CollectGitSnapshot(SystemGit{}, source, &GitCollectionSpec{
					ID: "repo", RelativeDestination: "repo", History: GitHistoryModeSessionDelta{},
				})
			},
			func() (RepositorySnapshot, error) {
				return CollectGitMetadataSnapshot(SystemGit{}, source, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo"})
			},
		} {
			if _, err := capture(); err == nil || !strings.Contains(err.Error(), "not UTF-8; rename or delete "+core.RustOsStrDebug(name)) {
				t.Fatalf("capture error %v", err)
			}
		}
	})
	// Also when the branch has no commit yet (#3418).
	for name, option := range map[string]string{"HEAD": "-c", "HEAD with no commit": "--orphan"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source, base := repository(t)
			git(source, "switch", "-q", option, "feat-\xff")
			_, err := clone(source, base)
			if err == nil || !strings.Contains(err.Error(), "HEAD names branch "+core.RustOsStrDebug("feat-\xff")) {
				t.Fatalf("capture error %v", err)
			}
		})
	}
	t.Run("not saved", func(t *testing.T) {
		t.Parallel()
		source, base := repository(t)
		for _, name := range []string{"refs/remotes/other/x-\xff", "refs/mj/worktrees/w-\xff/review-baseline"} {
			git(source, "update-ref", name, base)
		}
		snapshot, err := clone(source, base)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[string]string{"refs/heads/main": base}; !maps.Equal(snapshot.Metadata.SavedRefs, want) {
			t.Fatalf("saved refs %q", snapshot.Metadata.SavedRefs)
		}
	})
}

// A restore lists the destination's worktrees to tell whether another one
// holds a saved worktree's branch. A worktree there on a branch whose name is
// not UTF-8, at such a path, with such a lock reason or reached through a
// symbolic ref, cannot hold a saved branch and must not stop the restore
// (#3421).
func TestRestoreIgnoresDestinationWorktreesWithNamesThatAreNotUTF8(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	gitLine(repository, "worktree", "add", "-q", "-b", "lane", ".mj/lanes/a")
	checkpointMust(ExportCheckpoint(&spec))(t)

	root := filepath.Join(temp, "restored")
	checkpointMkdirAll(t, root)
	gitLine(root, "clone", "-q", repository, "app")
	restored := filepath.Join(root, "app")
	other := filepath.Join(temp, "other-\xff")
	gitLine(restored, "worktree", "add", "-q", "-b", "feat-\xff", other)
	gitLine(restored, "worktree", "lock", "--reason", "busy \xff", other)
	gitLine(restored, "symbolic-ref", "refs/heads/alias-\xff", "refs/heads/feat-\xff")
	checkpointNoError(t, RestoreRepositories(archivePath, root, SystemGit{}))
	if got := gitLine(filepath.Join(restored, ".mj/lanes/a"), "branch", "--show-current"); got != "lane" {
		t.Fatalf("lane branch = %q", got)
	}
	if got := gitLine(other, "branch", "--show-current"); got != "feat-\xff" {
		t.Fatalf("other branch = %q", got)
	}
}
