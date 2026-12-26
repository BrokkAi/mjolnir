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

// treeDigest lists every file under dir with its content.
func treeDigest(t *testing.T, dir string) string {
	t.Helper()
	var digest strings.Builder
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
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
