//go:build unix

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Git that reaches a checkout's accepted source runs with that checkout's own
// configuration (#3131), wherever the checkout keeps it: an include relative
// to .git/config, or a linked worktree's config.worktree. A command that only
// reads runs in the checkout, and a fetch writes into a scratch repository
// and nothing into the checkout. The accepted URL is what `remote get-url`
// printed, already rewritten by an insteadOf rule whose result it matches
// again, so only asking the remote by name reaches the source. Each SSH
// command is relative to the root Git runs it from, and none is in the
// user's configuration, so success also shows that UnattendedNetworkGit read
// it rather than setting its own. Unix only: the SSH command is a shell
// script.
func TestCheckoutSourceReachesTheSourceWithTheCheckoutsConfiguration(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_SSH_COMMAND", "")
	if err := os.Unsetenv("GIT_SSH_COMMAND"); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	sshScript := []byte("#!/bin/sh\nfor last; do :; done\nexec sh -c \"$last\"\n")
	git(root, "init", "-q", "--bare", "remote.git")
	git(filepath.Join(root, "remote.git"), "config", "uploadpack.allowAnySHA1InWant", "true")
	main := filepath.Join(root, "main")
	git(root, "init", "-q", main)
	git(main, "commit", "-q", "--allow-empty", "-m", "one")
	git(main, "remote", "add", "origin", "fakehost:remote.git")
	// The main worktree keeps its settings in a file .git/config includes by
	// a relative path, and is named by a subdirectory.
	if err := os.WriteFile(filepath.Join(main, ".git", "fake-ssh"), sshScript, 0o755); err != nil {
		t.Fatal(err)
	}
	include := filepath.Join(main, ".git", "transport.inc")
	git(main, "config", "--file", include, "core.sshCommand", ".git/fake-ssh")
	git(main, "config", "--file", include, "ssh.variant", "simple")
	git(main, "config", "--file", include, "url.fakehost:"+root+"/.insteadOf", "fakehost:")
	git(main, "config", "include.path", "transport.inc")
	git(main, "push", "-q", "origin", "HEAD:refs/heads/main")
	head := git(main, "rev-parse", "HEAD")
	accepted := RedactOriginCredentials(git(main, "remote", "get-url", "origin"))
	subdirectory := filepath.Join(main, "sub", "dir")
	if err := os.MkdirAll(subdirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	// A linked worktree overrides the SSH command in its config.worktree.
	// Only it reads that file: `.git/fake-ssh` does not exist from its root,
	// and `./fake-ssh` does not exist from the main worktree's.
	linked := filepath.Join(root, "linked")
	git(main, "worktree", "add", "-q", linked)
	git(main, "config", "extensions.worktreeConfig", "true")
	git(linked, "config", "--worktree", "core.sshCommand", "./fake-ssh")
	if err := os.WriteFile(filepath.Join(linked, "fake-ssh"), sshScript, 0o755); err != nil {
		t.Fatal(err)
	}

	executor := ProcessExecutor{}
	run := func(args ...string) CommandOutput {
		t.Helper()
		command, err := UnattendedRemoteGit(accepted, args, executor)
		if err != nil {
			t.Fatal(err)
		}
		output, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	for _, tc := range []struct{ name, path string }{
		{"main worktree subdirectory", subdirectory},
		{"linked worktree", linked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := treeDigest(t, main)
			read, err := ReadCheckoutSource(executor, tc.path, accepted)
			if err != nil || read.Address != "origin" {
				t.Fatalf("ReadCheckoutSource = %+v, %v; want the remote origin", read, err)
			}
			if output := run(slices.Concat(read.Args, []string{"ls-remote", "--", read.Address, "refs/heads/main"})...); output.Status != 0 || !strings.HasPrefix(string(output.Stdout), head) {
				t.Fatalf("ls-remote exited with %d: %s%s", output.Status, output.Stdout, output.Stderr)
			}
			scratch := filepath.Join(t.TempDir(), "scratch.git")
			git(root, "init", "-q", "--bare", scratch)
			write, err := ScratchCheckoutSource(executor, tc.path, scratch, accepted)
			if err != nil || write.Address != "origin" {
				t.Fatalf("ScratchCheckoutSource = %+v, %v; want the remote origin", write, err)
			}
			if output := run(slices.Concat(write.Args, []string{"fetch", "--no-tags", "--depth=1", "--filter=blob:none", "--refmap=", "--", write.Address, head})...); output.Status != 0 {
				t.Fatalf("fetch exited with %d: %s", output.Status, output.Stderr)
			}
			git(scratch, "cat-file", "-e", head+"^{commit}")
			if git(scratch, "rev-parse", "--is-bare-repository") != "true" {
				t.Error("the checkout's core.bare overrode the scratch repository's")
			}
			if treeDigest(t, main) != before {
				t.Error("the fetch changed the checkout")
			}
		})
	}
	// Among several remotes that resolve to the source, the one the source
	// is read from wins: the current branch's remote, then origin.
	git(main, "remote", "add", "alpha", "fakehost:remote.git")
	for _, want := range []string{"origin", "alpha"} {
		if want == "alpha" {
			git(main, "config", "branch."+git(main, "branch", "--show-current")+".remote", "alpha")
		}
		if source, err := ReadCheckoutSource(executor, main, accepted); err != nil || source.Address != want {
			t.Errorf("ReadCheckoutSource with remotes alpha and origin = %+v, %v; want %s", source, err, want)
		}
	}
	bare := filepath.Join(root, "bare.git")
	git(root, "clone", "-q", "--bare", filepath.Join(root, "remote.git"), bare)
	plain := filepath.Join(root, "plain")
	if err := os.Mkdir(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{bare, plain, filepath.Join(root, "missing"), ""} {
		if source, err := ReadCheckoutSource(executor, path, accepted); err != nil || source.Checkout != "" || source.Args != nil || source.Address != accepted {
			t.Errorf("ReadCheckoutSource(%q) = %+v, %v; want no checkout", path, source, err)
		}
	}
}

// Git evaluates conditional includes against the checkout's Git directory
// and branch, even when the network command writes into scratch (#3189).
func TestScratchCheckoutSourceConditionalIncludes(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_SSH_COMMAND", "")
	if err := os.Unsetenv("GIT_SSH_COMMAND"); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"global", "global insensitive", "local", "branch", "unborn", "linked", "detached", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			global := filepath.Join(root, "gitconfig")
			t.Setenv("GIT_CONFIG_GLOBAL", global)
			git := func(dir string, args ...string) string {
				t.Helper()
				output, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, output)
				}
				return strings.TrimSpace(string(output))
			}
			remote := filepath.Join(root, "remote.git")
			git(root, "init", "-q", "--bare", remote)
			main := filepath.Join(root, `main "checkout"`)
			git(root, "init", "-q", "-b", "feature/x", main)
			git(main, "commit", "-q", "--allow-empty", "-m", "one")
			git(main, "push", "-q", remote, "HEAD:refs/heads/main")
			head := git(main, "rev-parse", "HEAD")
			checkout := main
			file := global
			condition := "gitdir:" + main + "/"
			switch mode {
			case "global insensitive":
				condition = "gitdir/i:" + strings.ToUpper(main) + "/"
			case "local":
				file = filepath.Join(main, ".git", "config")
				condition = "gitdir:" + filepath.Join(main, ".git")
			case "branch":
				condition = "onbranch:feature/**"
			case "unborn":
				checkout = filepath.Join(root, "empty")
				git(root, "init", "-q", checkout)
				git(checkout, "symbolic-ref", "HEAD", "refs/heads/new")
				condition = "onbranch:new"
			case "linked":
				checkout = filepath.Join(root, "linked")
				git(main, "worktree", "add", "-q", checkout)
				git(main, "config", "extensions.worktreeConfig", "true")
				dir := git(checkout, "rev-parse", "--absolute-git-dir")
				file = filepath.Join(dir, "config.worktree")
				condition = "gitdir:" + dir
			case "symlink":
				dir := filepath.Join(root, "moved.git")
				if err := os.Rename(filepath.Join(main, ".git"), dir); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dir, filepath.Join(main, ".git")); err != nil {
					t.Fatal(err)
				}
				file = filepath.Join(main, ".git", "config")
				condition = "gitdir:" + dir
			case "detached":
				git(main, "checkout", "-q", "--detach")
				condition = "onbranch:**"
			}
			if err := os.WriteFile(filepath.Join(checkout, "fake-ssh"), []byte("#!/bin/sh\nfor last; do :; done\nexec sh -c \"$last\"\n"), 0755); err != nil {
				t.Fatal(err)
			}
			included := filepath.Join(root, `conditional "file"`)
			// The kernel must follow .git before resolving .. to reach root.
			path := included
			if mode == "symlink" {
				path = "../" + filepath.Base(included)
			}
			git(checkout, "config", "--file", file, "includeIf."+condition+".path", path)
			transport := filepath.Join(root, "transport")
			if mode == "detached" {
				git(checkout, "config", "--file", included, "url.wrong:.insteadOf", "alias:remote.git")
				git(checkout, "config", "include.path", transport)
			} else {
				git(checkout, "config", "--file", included, "include.path", "transport")
			}
			git(checkout, "config", "--file", transport, "core.sshCommand", "./fake-ssh")
			git(checkout, "config", "--file", transport, "ssh.variant", "simple")
			git(checkout, "config", "--file", transport, "url.fakehost:"+root+"/.insteadOf", "alias:")
			git(checkout, "remote", "add", "origin", "alias:remote.git")
			accepted := "fakehost:" + remote
			if got := git(checkout, "remote", "get-url", "origin"); got != accepted {
				t.Fatalf("origin = %s", got)
			}
			scratch := filepath.Join(t.TempDir(), "scratch.git")
			git(root, "init", "-q", "--bare", scratch)
			before := treeDigest(t, root)
			source, err := ScratchCheckoutSource(ProcessExecutor{}, checkout, scratch, accepted)
			if err != nil || source.Address != "origin" || source.Checkout != git(checkout, "rev-parse", "--show-toplevel") {
				t.Fatalf("ScratchCheckoutSource = %+v, %v; want origin in %s", source, err, checkout)
			}
			if got := git(root, slices.Concat(source.Args, []string{"ls-remote", "--", source.Address, "refs/heads/main"})...); !strings.HasPrefix(got, head) {
				t.Fatalf("ls-remote = %s; want %s", got, head)
			}
			if treeDigest(t, root) != before {
				t.Fatal("the probe changed the checkout")
			}
		})
	}
}

// A fetch reads the checkout's configuration only when one of the
// checkout's remotes, read where the fetch runs, resolves to the accepted
// URL (#3131). Otherwise the scratch repository keeps its own configuration
// and Git sends the URL where it would without the checkout: a rule the
// checkout's configuration supplies cannot redirect it, and a rule in the
// user's configuration still applies.
func TestScratchCheckoutSourceLeavesAnUnmatchedURLWhereGitWouldSendIt(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	global := filepath.Join(root, "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	git := func(dir string, args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	executor := ProcessExecutor{}
	scratchFor := func(t *testing.T, checkout, accepted string) CheckoutSource {
		t.Helper()
		scratch := filepath.Join(t.TempDir(), "scratch.git")
		git(root, "init", "-q", "--bare", scratch)
		originalHead := git(scratch, "symbolic-ref", "HEAD")
		own, err := os.ReadFile(filepath.Join(scratch, "config"))
		if err != nil {
			t.Fatal(err)
		}
		source, err := ScratchCheckoutSource(executor, checkout, scratch, accepted)
		if err != nil {
			t.Fatal(err)
		}
		if source.Checkout != "" || !slices.Equal(source.Args, []string{"-C", scratch}) || source.Address != accepted {
			t.Fatalf("ScratchCheckoutSource = %+v; want Git in scratch alone with %s", source, accepted)
		}
		if config, err := os.ReadFile(filepath.Join(scratch, "config")); err != nil || string(config) != string(own) {
			t.Fatalf("scratch configuration = %q, %v; want its own %q", config, err, own)
		}
		if got := git(scratch, "symbolic-ref", "HEAD"); got != originalHead {
			t.Errorf("scratch HEAD = %s, want %s", got, originalHead)
		}
		return source
	}

	t.Run("a rule only the checkout supplies", func(t *testing.T) {
		checkout := filepath.Join(root, "unmatched")
		git(root, "init", "-q", checkout)
		git(checkout, "remote", "add", "origin", "https://example.invalid/app.git")
		git(checkout, "config", "url.https://elsewhere.invalid/.insteadOf", "fakehost:")
		accepted := "fakehost:" + root + "/remote.git"
		source := scratchFor(t, checkout, accepted)
		if got := git(source.Args[1], "ls-remote", "--get-url", "--", source.Address); got != accepted {
			t.Errorf("Git sends the accepted URL to %s", got)
		}
	})
	t.Run("global override changes order", func(t *testing.T) {
		checkout := filepath.Join(root, "override")
		git(root, "init", "-q", "-b", "topic/test", checkout)
		const accepted = "fakehost:remote.git"
		git(checkout, "remote", "add", "origin", accepted)
		included := filepath.Join(root, "ssh.inc")
		git(root, "config", "--file", included, "core.sshCommand", "first")
		config := filepath.Join(root, "override.gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", config)
		git(root, "config", "--file", config, "includeIf.gitdir:"+checkout+"/.path", included)
		git(root, "config", "--file", config, "core.sshCommand", "last")
		scratchFor(t, checkout, accepted)
	})
	for _, order := range []string{"username first", "username last"} {
		t.Run("credential "+order, func(t *testing.T) {
			checkout := filepath.Join(root, order)
			git(root, "init", "-q", "-b", "topic/test", checkout)
			const accepted = "https://example.invalid/app.git"
			git(checkout, "remote", "add", "origin", accepted)
			included := filepath.Join(checkout, "username.inc")
			git(root, "config", "--file", included, "credential.username", "alice")
			config := filepath.Join(checkout, "global")
			t.Setenv("GIT_CONFIG_GLOBAL", config)
			// The username determines which subsequent helpers match.
			include := func() { git(root, "config", "--file", config, "includeIf.gitdir:"+checkout+"/.path", included) }
			if order == "username first" {
				include()
			}
			git(root, "config", "--file", config, "credential.https://alice@example.invalid.helper", "!echo password=x")
			if order == "username first" {
				scratchFor(t, checkout, accepted)
				return
			}
			include()
			scratch := filepath.Join(t.TempDir(), "scratch.git")
			git(root, "init", "-q", "--bare", scratch)
			source, err := ScratchCheckoutSource(executor, checkout, scratch, accepted)
			if err != nil || source.Checkout != checkout || source.Address != "origin" {
				t.Fatalf("ScratchCheckoutSource = %+v, %v; want origin in %s", source, err, checkout)
			}
		})
	}
	t.Run("a rule in the user's configuration", func(t *testing.T) {
		git(root, "config", "--file", global, "url.git@github.com:.insteadOf", "https://github.com/")
		checkout := filepath.Join(root, "github")
		git(root, "init", "-q", checkout)
		git(checkout, "remote", "add", "origin", "git@github.com:o/r.git")
		const accepted = "https://github.com/o/r.git"
		source := scratchFor(t, checkout, accepted)
		if got := git(source.Args[1], "ls-remote", "--get-url", "--", source.Address); got != "git@github.com:o/r.git" {
			t.Errorf("Git sends the accepted URL to %s, want the user's rewrite", got)
		}
	})
}

// treeDigest lists every file under dir with its content.
func treeDigest(t *testing.T, dir string) string {
	t.Helper()
	var digest strings.Builder
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			digest.WriteString(path + "\x00" + target + "\x00")
			return err
		}
		content, err := os.ReadFile(path)
		digest.WriteString(path + "\x00" + string(content) + "\x00")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return digest.String()
}
