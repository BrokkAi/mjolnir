//go:build linux

package checkpoint

import (
	"path/filepath"
	"slices"
	"testing"
)

// A ref name need not be UTF-8, and one that is not origin's must not stop a
// session delta from finding origin's refs. Linux only: Windows passes Git
// its arguments as UTF-16, and macOS refuses such file names.
func TestSessionDeltaFindsOriginsRefsBesideRefNamesThatAreNotUTF8(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	commitFile(t, origin, "base.txt", []byte("base\n"), "base")
	source := cloneRepository(t, directory, origin, "source")
	base := gitLine(source, "rev-parse", "HEAD")
	commitFile(t, source, "session.txt", []byte("session\n"), "session work")
	git(source, "update-ref", "refs/heads/unrelated-\xff", base)
	git(source, "update-ref", "refs/remotes/other/unrelated-\xff", base)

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
