//go:build linux

package checkpoint

import (
	"path/filepath"
	"slices"
	"testing"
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
