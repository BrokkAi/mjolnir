//go:build unix

package checkpoint

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestGitStatusNamesTheSubmodulesGitCannotRead(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	committed := func(directory string) {
		t.Helper()
		snapMustDo(os.MkdirAll(directory, 0o755))
		snapMustDo(os.WriteFile(filepath.Join(directory, "file"), []byte("one\n"), 0o644))
		snapGit(directory, "init", "--initial-branch=main")
		snapGit(directory, "add", ".")
		snapGit(directory, "commit", "-m", "base")
	}
	upstream := filepath.Join(t.TempDir(), "upstream")
	committed(upstream)
	snapGit(upstream, "pack-refs", "--all")
	for _, test := range []struct {
		state string
		// What to make unreadable, from the checkout.
		unreadable []string
		// The folder of the checkout the session works in.
		folder string
		// What else the checkout has.
		setup func(t *testing.T, checkout string)
		// The checkout's folder name, when not "checkout".
		name string
		want []string
	}{
		{state: "symlink to checkout", setup: func(t *testing.T, checkout string) {
			path := filepath.Join(checkout, "sub")
			snapMustDo(os.RemoveAll(path))
			snapMustDo(os.Symlink("..", path))
		}},
		{state: "checkout ending in carriage return", name: "checkout\r", unreadable: []string{"sub/.git"}, want: []string{"sub"}},
		{state: "unreadable .git file", unreadable: []string{"sub/.git"}, want: []string{"sub"}},
		{state: "unreadable packed-refs holding the branch", unreadable: []string{".git/modules/sub/packed-refs"}, want: []string{"sub"}},
		{state: "unreadable Git directory", unreadable: []string{".git/modules/sub"}, want: []string{"sub"}},
		{state: "unreadable nested .git file", unreadable: []string{"sub/inner/.git"}, want: []string{"sub/inner"}},
		{state: "two unreadable .git files", unreadable: []string{"sub/.git", "other/.git"}, want: []string{"other", "sub"}},
		{state: "unreadable .git file seen from a folder", unreadable: []string{"sub/.git"}, folder: "dir", want: []string{"sub"}},
		// Git's own stops, which a submodule's would hide.
		{state: "unreadable index", unreadable: []string{".git/index", "sub/.git"}},
		{state: "unreadable packed-refs of the checkout", unreadable: []string{".git/packed-refs", "sub/.git"}},
		{state: "unreadable .git file in a checkout whose name ends in a newline", unreadable: []string{"sub/.git"}, name: "checkout\n", want: []string{"sub"}},
		{state: "failing clean filter on a tracked file", unreadable: []string{"sub/.git"}, setup: failingCleanFilter(".")},
		{state: "failing clean filter in a readable submodule", setup: failingCleanFilter("sub")},
		{state: "failing clean filter in a submodule beside an unreadable .git file", unreadable: []string{"sub/inner/.git"}, setup: failingCleanFilter("sub")},
		// A submodule's own failure is not a submodule Git cannot read (#3292).
		{state: "status setting Git refuses in a submodule", setup: refusedStatusSetting("sub")},
		{state: "status setting Git refuses in a submodule above an unreadable .git file", unreadable: []string{"sub/inner/.git"}, setup: refusedStatusSetting("sub")},
		{state: "ignore setting Git refuses for a submodule above an unreadable .git file", unreadable: []string{"sub/inner/.git"}, setup: refusedIgnoreSetting(".", "sub")},
		// Git reads a submodule's ignore setting before its Git directory and
		// the status it starts there (#3394).
		{state: "unreadable index of a submodule", unreadable: []string{".git/modules/sub/index"}, want: []string{"sub"}},
		{state: "unreadable index of a submodule whose ignore setting Git refuses", unreadable: []string{".git/modules/sub/index"}, setup: refusedIgnoreSetting(".", "sub")},
		{state: "unreadable HEAD of a submodule whose ignore setting Git refuses", unreadable: []string{".git/modules/sub/HEAD"}, setup: refusedIgnoreSetting(".", "sub")},
		{state: "unreadable index of a nested submodule whose ignore setting Git refuses", unreadable: []string{".git/modules/sub/modules/inner/index"}, setup: refusedIgnoreSetting("sub", "inner")},
		{state: "repository in place of a file in a submodule", unreadable: []string{"sub/f/.git/packed-refs"}, setup: repositoryInPlaceOfAFile("sub", "f"), want: []string{"sub/f"}},
	} {
		t.Run(test.state, func(t *testing.T) {
			checkout := filepath.Join(t.TempDir(), "checkout")
			committed(checkout)
			snapMustDo(os.Mkdir(filepath.Join(checkout, "dir"), 0o755))
			snapMustDo(os.WriteFile(filepath.Join(checkout, "dir", "file"), []byte("one\n"), 0o644))
			snapGit(checkout, "submodule", "add", upstream, "sub")
			snapGit(checkout, "submodule", "add", upstream, "other")
			snapGit(filepath.Join(checkout, "sub"), "submodule", "add", upstream, "inner")
			snapGit(filepath.Join(checkout, "sub"), "commit", "-m", "inner")
			snapGit(filepath.Join(checkout, "sub"), "pack-refs", "--all")
			snapGit(checkout, "add", ".")
			snapGit(checkout, "commit", "-m", "submodules")
			snapGit(checkout, "pack-refs", "--all")
			if test.setup != nil {
				test.setup(t, checkout)
			}
			if test.name != "" {
				// Git's submodule command takes no such folder; Git reads one.
				renamed := filepath.Join(filepath.Dir(checkout), test.name)
				snapMustDo(os.Rename(checkout, renamed))
				checkout = renamed
			}
			for _, path := range test.unreadable {
				path = filepath.Join(checkout, path)
				snapMustDo(os.Chmod(path, 0))
				t.Cleanup(func() { snapMustDo(os.Chmod(path, 0o755)) })
			}
			got, err := GitStatusStops(SystemGit{}, filepath.Join(checkout, test.folder))
			if err != nil || !slices.Equal(got, test.want) {
				t.Fatalf("stops %q, error %v, want %q", got, err, test.want)
			}
		})
	}
}

// failingCleanFilter makes Git stop with its own error at the tracked file
// of the repository at path in the checkout, which it compares before any
// submodule there: the file keeps its size and gets an older time, so Git
// must filter it to compare it.
func failingCleanFilter(path string) func(t *testing.T, checkout string) {
	return func(t *testing.T, checkout string) {
		t.Helper()
		repository := filepath.Join(checkout, path)
		attributes := filepath.Join(t.TempDir(), "attributes")
		snapMustDo(os.WriteFile(attributes, []byte("/file filter=broken\n"), 0o644))
		snapGit(repository, "config", "core.attributesFile", attributes)
		snapGit(repository, "config", "filter.broken.clean", "false")
		snapGit(repository, "config", "filter.broken.required", "true")
		file := filepath.Join(repository, "file")
		snapMustDo(os.WriteFile(file, []byte("two\n"), 0o644))
		old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		snapMustDo(os.Chtimes(file, old, old))
	}
}

// refusedStatusSetting makes Git stop with its own error at every status
// of the repository at path in the checkout.
func refusedStatusSetting(path string) func(t *testing.T, checkout string) {
	return func(t *testing.T, checkout string) {
		snapGit(filepath.Join(checkout, path), "config", "status.showUntrackedFiles", "bogus")
	}
}

// refusedIgnoreSetting makes Git stop with its own error where the
// repository at path in the checkout compares its submodule name.
func refusedIgnoreSetting(path string, name string) func(t *testing.T, checkout string) {
	return func(t *testing.T, checkout string) {
		snapGit(filepath.Join(checkout, path), "config", "submodule."+name+".ignore", "bogus")
	}
}

// repositoryInPlaceOfAFile replaces the tracked file name of the repository
// at path in the checkout with a repository whose HEAD is on a packed
// branch.
func repositoryInPlaceOfAFile(path string, name string) func(t *testing.T, checkout string) {
	return func(t *testing.T, checkout string) {
		repository := filepath.Join(checkout, path)
		location := filepath.Join(repository, name)
		snapMustDo(os.WriteFile(location, []byte("tracked\n"), 0o644))
		snapGit(repository, "add", name)
		snapGit(repository, "commit", "-m", name)
		snapMustDo(os.Remove(location))
		snapGit(repository, "init", "--initial-branch=main", location)
		snapMustDo(os.WriteFile(filepath.Join(location, "inner"), []byte("inner\n"), 0o644))
		snapGit(location, "add", "inner")
		snapGit(location, "commit", "-m", "inner")
		snapGit(location, "pack-refs", "--all")
	}
}
