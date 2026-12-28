//go:build unix

package core

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Git prints each path it is asked for on a line of its own, byte for byte, so
// a directory name that holds a line break, or ends in one, in a carriage
// return or in a space, is still one path (#3277). Every reader of a local checkout resolves it: a
// bundle's local source, a bare session's directory and a container
// session's project directory, and the readers of a checkout's top level
// (#3297). Unix only: Windows file names cannot hold a line break or a
// carriage return.
func TestCheckoutPathsWithLineBreaksAndTrailingSpacesResolve(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base, err := Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(base, "app\nmain ")
	nested := filepath.Join(main, "sub\ndir")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "tracked"), []byte("clean"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, main, "init", "-q", "-b", "main")
	runTestGit(t, main, "add", ".")
	runTestGit(t, main, "-c", "user.name=Hel Test", "-c", "user.email=hel@example.test", "commit", "-qm", "base")
	runTestGit(t, main, "remote", "add", "origin", "https://example.com/team/app.git")
	linked := filepath.Join(base, "side\n")
	runTestGit(t, main, "worktree", "add", "-q", "--detach", linked)
	carriage := filepath.Join(base, "side\r")
	runTestGit(t, main, "worktree", "add", "-q", "--detach", carriage)
	// A bare repository called .git has no main working tree, so its
	// worktree stands for itself.
	bare := filepath.Join(base, "bare\nrepo", ".git")
	runTestGit(t, base, "clone", "-q", "--bare", main, bare)
	runTestGit(t, bare, "remote", "set-url", "origin", "https://example.com/team/app.git")
	bareLinked := filepath.Join(base, "bare\nrepo", "side\n\n")
	runTestGit(t, bare, "worktree", "add", "-q", "--detach", bareLinked)

	for _, row := range []struct{ directory, checkout, repository string }{
		{main, main, main},
		{nested, main, main},
		{linked, linked, main},
		{carriage, carriage, main},
		{bareLinked, bareLinked, bareLinked},
	} {
		resolved, err := ResolveDirectory(row.directory, nil, ProcessExecutor{})
		if err != nil {
			t.Fatalf("resolve %q: %v", row.directory, err)
		}
		if resolved.CheckoutRoot != row.checkout || resolved.RepositoryRoot != row.repository {
			t.Errorf("%q resolved to checkout %q and repository %q, want %q and %q",
				row.directory, resolved.CheckoutRoot, resolved.RepositoryRoot, row.checkout, row.repository)
		}
		local, err := ResolveLocalDirectory(row.directory, ProcessExecutor{})
		if err != nil {
			t.Fatalf("resolve local %q: %v", row.directory, err)
		}
		if local.IsPlain() || local.CheckoutRoot != row.checkout || local.RepositoryRoot != row.repository {
			t.Errorf("local %q resolved to %#v", row.directory, local)
		}
		if top, err := findCheckout(ProcessExecutor{}, row.directory); err != nil || top != row.checkout {
			t.Errorf("%q has checkout %q (%v), want %q", row.directory, top, err, row.checkout)
		}
		if repository, err := CanonicalRepository(row.directory); err != nil || repository != row.repository {
			t.Errorf("%q has canonical repository %q (%v), want %q", row.directory, repository, err, row.repository)
		}
		if top, _, err := locateSessionKeep(context.Background(), row.directory, "session", func(string) {}); err != nil || top != row.checkout {
			t.Errorf("%q keeps its session files in %q (%v), want %q", row.directory, top, err, row.checkout)
		}
		source, _, err := DiscoverCheckoutSource(row.directory, ProcessExecutor{})
		if err != nil {
			t.Fatalf("discover the source of %q: %v", row.directory, err)
		}
		if want := "https://example.com/team/app.git"; source != want {
			t.Errorf("%q has source %q, want %q", row.directory, source, want)
		}
	}
}
