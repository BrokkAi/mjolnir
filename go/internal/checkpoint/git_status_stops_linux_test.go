//go:build linux

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Git's trace gives a folder whose name is not UTF-8 as its bytes, which
// the JSON decoder replaces with U+FFFD, so the status that stopped in such
// a submodule is still matched to it, and the repository Git cannot read
// inside it is named (#3292). Linux only: macOS refuses such file names.
func TestAStatusNamesWhatStopsItInASubmoduleWhoseNameIsNotUTF8(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	upstream := newSnapRepo(t)
	r := newSnapRepo(t)
	const name = "sub-\xff\xfe"
	snapGit(r.checkout, "submodule", "add", upstream.origin, name)
	snapGit(r.checkout, "commit", "-m", "submodule")
	repositoryInPlaceOfAFile(name, "f")(t, r.checkout)
	packedRefs := filepath.Join(r.checkout, name, "f", ".git", "packed-refs")
	t.Cleanup(func() { snapMustDo(os.Chmod(packedRefs, 0o644)) })
	snapMustDo(os.Chmod(packedRefs, 0))
	want := []string{name + "/f"}
	if got, err := GitStatusStops(SystemGit{}, r.checkout); err != nil || !slices.Equal(got, want) {
		t.Errorf("stops %q, error %v, want %q", got, err, want)
	}
	_, err := statusDirty(fileGit{}, r.checkout, []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}, false, "status")
	problem, refused := errors.AsType[*unreadableCheckoutError](err)
	if refused {
		problem = snapMust(problem.from(r.checkout))
	}
	if !refused || !slices.Equal(problem.Folders, want) {
		t.Errorf("status: error %v, want a refusal naming %q", err, want)
	}
}
