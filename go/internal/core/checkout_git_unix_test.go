//go:build unix

package core

import (
	"bytes"
	"log/slog"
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
	run := func(command CommandSpec) CommandOutput {
		t.Helper()
		command, err := UnattendedRemoteGit(accepted, command, executor)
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
			read, err := ReadCheckoutSource(executor, tc.path, accepted, t.TempDir())
			if err != nil || read.Address != "origin" {
				t.Fatalf("ReadCheckoutSource = %+v, %v; want the remote origin", read, err)
			}
			if output := run(read.Git("ls-remote", "--", read.Address, "refs/heads/main")); output.Status != 0 || !strings.HasPrefix(string(output.Stdout), head) {
				t.Fatalf("ls-remote exited with %d: %s%s", output.Status, output.Stdout, output.Stderr)
			}
			scratch := filepath.Join(t.TempDir(), "scratch.git")
			git(root, "init", "-q", "--bare", scratch)
			write, err := ScratchCheckoutSource(executor, tc.path, scratch, accepted)
			if err != nil || write.Address != "origin" {
				t.Fatalf("ScratchCheckoutSource = %+v, %v; want the remote origin", write, err)
			}
			if output := run(write.Git("fetch", "--no-tags", "--depth=1", "--filter=blob:none", "--refmap=", "--", write.Address, head)); output.Status != 0 {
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
		if source, err := ReadCheckoutSource(executor, main, accepted, t.TempDir()); err != nil || source.Address != want {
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
		dir := t.TempDir()
		if source, err := ReadCheckoutSource(executor, path, accepted, dir); err != nil || source.Checkout != "" || !slices.Equal(source.Args, []string{"--git-dir=" + dir}) || source.Address != accepted {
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
	for _, mode := range []string{"global", "global insensitive", "local", "branch", "unborn", "linked", "detached", "symlink", "hasconfig"} {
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
			if mode == "hasconfig" {
				// Before the gitdir: rule, a rule that holds only once the
				// checkout's remote is read supplies the SSH variant.
				variant := filepath.Join(root, "variant")
				git(checkout, "config", "--file", variant, "ssh.variant", "simple")
				content, err := os.ReadFile(global)
				if err != nil {
					t.Fatal(err)
				}
				rule := "[includeIf \"hasconfig:remote.*.url:alias:remote.git\"]\n\tpath = " + variant + "\n"
				if err := os.WriteFile(global, []byte(rule+string(content)), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				git(checkout, "config", "--file", transport, "ssh.variant", "simple")
			}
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

// A file that a gitdir: rule adds is included only when scratch then reads
// the checkout's configuration in the checkout's order (#3189); the commit
// identity, which a fetch never reads, does not count. Otherwise scratch
// reads the checkout's own files with its own HEAD, as in #3131, so the
// checkout's transport works as it did there and no setting is applied out
// of the checkout's order, and one warning names the checkout without any
// value.
func TestScratchCheckoutSourceWhenAConditionalFileCannotKeepItsOrder(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_SSH_COMMAND", "")
	if err := os.Unsetenv("GIT_SSH_COMMAND"); err != nil {
		t.Fatal(err)
	}
	const secret = "SECRET-SENTINEL"
	const helper = "credential.https://alice@example.invalid.helper"
	for _, test := range []struct {
		name string
		// earlier and later are global settings around the conditional
		// include of conditional; rewrite puts the checkout's insteadOf
		// rule in the conditional file.
		earlier, conditional, later [][2]string
		rewrite                     bool
		// onbranch, when set, puts the includes and the later settings in
		// the checkout's own config, after an include under this
		// condition of a file whose SSH command fails, which the
		// conditional file overrides in the checkout.
		onbranch string
		// outcome is "all" when every file applies, "3131" when scratch
		// reads the checkout's own files as in #3131. absent is a
		// variable that must not have the conditional file's value.
		outcome, absent string
		// scratchOnly makes the gitdir: rule match scratch, not the
		// checkout.
		scratchOnly bool
	}{
		{name: "identity", conditional: [][2]string{{"user.email", "work@" + secret}}, later: [][2]string{{"user.email", "home@example.invalid"}}, outcome: "all"},
		{name: "identity and transport", conditional: [][2]string{{"user.email", "work@" + secret}}, later: [][2]string{{"user.email", "home@example.invalid"}}, rewrite: true, outcome: "all"},
		{name: "another variable", conditional: [][2]string{{"diff.tool", secret}}, later: [][2]string{{"diff.tool", "meld"}}, outcome: "3131", absent: "diff.tool"},
		{name: "credential username first", conditional: [][2]string{{"credential.username", secret}}, later: [][2]string{{helper, "!echo password=x"}}, outcome: "3131", absent: "credential.username"},
		{name: "credential username last", earlier: [][2]string{{helper, "!echo password=x"}}, conditional: [][2]string{{"credential.username", "alice"}}, outcome: "all"},
		{name: "a file only scratch reads", conditional: [][2]string{{"diff.tool", secret}}, scratchOnly: true, outcome: "3131"},
		{name: "an overridden branch include", conditional: [][2]string{{"core.sshCommand", ".git/fake-ssh"}, {"diff.tool", secret}}, later: [][2]string{{"diff.tool", "meld"}}, onbranch: "onbranch:feature", outcome: "3131", absent: "diff.tool"},
	} {
		t.Run(test.name, func(t *testing.T) {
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
			checkout := filepath.Join(root, "checkout")
			git(root, "init", "-q", checkout)
			git(checkout, "commit", "-q", "--allow-empty", "-m", "one")
			git(checkout, "push", "-q", remote, "HEAD:refs/heads/main")
			head := git(checkout, "rev-parse", "HEAD")
			if err := os.WriteFile(filepath.Join(checkout, ".git", "fake-ssh"), []byte("#!/bin/sh\nfor last; do :; done\nexec sh -c \"$last\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			git(checkout, "config", "core.sshCommand", ".git/fake-ssh")
			git(checkout, "config", "ssh.variant", "simple")
			git(checkout, "remote", "add", "origin", "alias:remote.git")
			if test.onbranch == "onbranch:feature" {
				git(checkout, "checkout", "-q", "-b", "feature")
			}
			included := filepath.Join(root, "conditional")
			for _, setting := range test.conditional {
				git(root, "config", "--file", included, "--add", setting[0], setting[1])
			}
			rewrite := []string{"url.fakehost:" + root + "/.insteadOf", "alias:"}
			if test.rewrite {
				git(root, "config", "--file", included, rewrite[0], rewrite[1])
			} else {
				git(checkout, "config", rewrite[0], rewrite[1])
			}
			scratchDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			scratch := filepath.Join(scratchDir, "scratch.git")
			git(root, "init", "-q", "--bare", scratch)
			condition := "gitdir:" + checkout + "/"
			if test.scratchOnly {
				condition = "gitdir:" + scratchDir + "/"
			}
			file := global
			ran := filepath.Join(root, "bad-ssh-ran")
			if test.onbranch != "" {
				file = filepath.Join(checkout, ".git", "config")
				if err := os.WriteFile(filepath.Join(checkout, ".git", "bad-ssh"), []byte("#!/bin/sh\n: > '"+ran+"'\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				branch := filepath.Join(root, "branch")
				git(root, "config", "--file", branch, "core.sshCommand", ".git/bad-ssh")
				git(root, "config", "--file", file, "includeIf."+test.onbranch+".path", branch)
			}
			for _, setting := range test.earlier {
				git(root, "config", "--file", file, "--add", setting[0], setting[1])
			}
			git(root, "config", "--file", file, "includeIf."+condition+".path", included)
			for _, setting := range test.later {
				git(root, "config", "--file", file, "--add", setting[0], setting[1])
			}
			accepted := git(checkout, "remote", "get-url", "origin")
			if accepted != "fakehost:"+remote {
				t.Fatalf("origin = %s", accepted)
			}
			own, err := os.ReadFile(filepath.Join(scratch, "config"))
			if err != nil {
				t.Fatal(err)
			}
			ownHead := git(scratch, "symbolic-ref", "HEAD")
			before := treeDigest(t, root)
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			source, err := ScratchCheckoutSource(ProcessExecutor{}, checkout, scratch, accepted)
			slog.SetDefault(previous)
			if err != nil {
				t.Fatal(err)
			}
			if treeDigest(t, root) != before {
				t.Fatal("the probe changed the checkout")
			}
			if strings.Contains(logs.String(), secret) {
				t.Errorf("the log holds a configuration value:\n%s", logs.String())
			}
			warning := map[string]string{"3131": "Git evaluates them in the scratch repository instead"}[test.outcome]
			if got, want := strings.Count(logs.String(), "level=WARN"), min(len(warning), 1); got != want || !strings.Contains(logs.String(), warning) {
				t.Errorf("log = %q; want %d warning %q", logs.String(), want, warning)
			}
			if test.outcome == "3131" {
				if got := git(scratch, "symbolic-ref", "HEAD"); got != ownHead {
					t.Errorf("scratch HEAD = %s, want its own %s", got, ownHead)
				}
				config, err := os.ReadFile(filepath.Join(scratch, "config"))
				if err != nil || !strings.HasSuffix(string(config), string(own)) || !strings.Contains(string(config), filepath.Join(checkout, ".git", "config")) || strings.Contains(string(config), included) {
					t.Errorf("scratch configuration = %q, %v; want the checkout's own files and then its own", config, err)
				}
			}
			if source.Checkout != checkout || source.Address != "origin" {
				t.Fatalf("ScratchCheckoutSource = %+v; want origin in %s", source, checkout)
			}
			if got := git(root, slices.Concat(source.Args, []string{"ls-remote", "--", source.Address, "refs/heads/main"})...); !strings.HasPrefix(got, head) {
				t.Fatalf("ls-remote = %s; want %s", got, head)
			}
			if _, err := os.Stat(ran); !os.IsNotExist(err) {
				t.Errorf("the SSH command that the checkout overrides ran: %v", err)
			}
			if test.absent != "" {
				// Exits 1 when the variable is not set at all.
				output, _ := exec.Command("git", slices.Concat(source.Args, []string{"config", "--get-all", test.absent})...).Output()
				if strings.Contains(string(output), secret) {
					t.Errorf("%s = %q in scratch; the conditional file applied out of order", test.absent, output)
				}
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
