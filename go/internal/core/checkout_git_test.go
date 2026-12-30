package core

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ReadCheckoutSource freezes what Git reads in the checkout (#3190): the
// settings of every scope and of every file Git includes, conditionally or
// not, and those it takes from its environment, each byte of each value, a
// setting without a value and an empty one that resets a list, but not the
// checkout's settings that Git takes only from protected configuration. A
// command run with the source reads only the copy, so editing a file Git
// read changes nothing it sees, and the remote still resolves where it did;
// a setting on its command line still wins, and Mjolnir still finds the
// checkout's SSH command.
func TestReadCheckoutSourceFreezesTheConfigurationGitReads(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	slash := filepath.ToSlash(root)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	global := filepath.Join(root, "global")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_PARAMETERS", "'include.path'='"+slash+"/command.inc'")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "count.value")
	t.Setenv("GIT_CONFIG_VALUE_0", "from the environment")
	git := func(dir string, args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	main := filepath.Join(root, "main")
	git(root, "init", "-q", main)
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	appendTo := func(path, text string) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err == nil {
			_, err = file.WriteString(text)
			err = errors.Join(err, file.Close())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	write(global, "[include]\n\tpath = global.inc\n"+
		"[http]\n\tsslVerify\n"+
		"[credential]\n\thelper = a\n\thelper =\n\thelper = \"b \\\"quoted\\\" \\\\ back\"\n")
	write(filepath.Join(root, "global.inc"), "[url \"fakehost:"+slash+"/\"]\n\tinsteadOf = fakehost:\n"+
		"[http \"https://x.example/a.b\"]\n\textraHeader = \"Authorization: token #;x\"\n")
	write(filepath.Join(root, "branch.inc"), "[core]\n\tsshCommand = ssh -i .git/key\n")
	write(filepath.Join(root, "command.inc"), "[core]\n\taskPass = from-command-scope\n")
	local := filepath.Join(main, ".git", "config")
	appendTo(local, "[remote \"origin\"]\n\turl = fakehost:remote.git\n"+
		"[includeIf \"onbranch:**\"]\n\tpath = "+slash+"/branch.inc\n"+
		"[mj]\n\tprecedence = checkout\n"+
		"[remote \"dotted.name\"]\n\turl = fakehost:elsewhere.git\n"+
		"[remote \"fetch-only\"]\n\tfetch = +refs/heads/*:refs/remotes/fetch-only/*\n"+
		"[trace2]\n\teventTarget = "+slash+"/trace\n"+
		"[safe]\n\tdirectory = *\n"+
		"[x \"sub \\\"q\\\" \\\\ .dots\"]\n\tvalue = \"line\\none\\ttab\r cr \xff  end \"\n")

	// Each setting the copy should hold, in Git's order, after the scope Git
	// reads it in from the copy: the system's and the user's as the user's,
	// the others as the environment's.
	settings := func(entries []configEntry) []string {
		var kept []string
		for _, entry := range entries {
			if !strings.HasPrefix(entry.setting, "include.") && !strings.HasPrefix(entry.setting, "includeif.") &&
				(!strings.HasPrefix(entry.setting, "trace2.") && !strings.HasPrefix(entry.setting, "safe.") || entry.scope != "local") {
				scope := "command"
				if entry.scope == "system" || entry.scope == "global" {
					scope = "global"
				}
				kept = append(kept, scope+"\x00"+entry.setting)
			}
		}
		return kept
	}
	live, err := listCheckoutConfig(ProcessExecutor{}, main, []string{"-C", main})
	if err != nil {
		t.Fatal(err)
	}
	want := settings(live)
	// The checkout's protected settings are read there but left out of the
	// copy, which Git reads as the user's configuration.
	for _, setting := range []string{"trace2.eventtarget\n" + slash + "/trace", "safe.directory\n*"} {
		read := slices.ContainsFunc(live, func(entry configEntry) bool { return entry.scope == "local" && entry.setting == setting })
		if !read || slices.Contains(want, "command\x00"+setting) {
			t.Fatalf("the checkout's %q: read %v, kept %v", setting, live, want)
		}
	}
	for _, setting := range []string{"global\x00http.sslverify", "global\x00credential.helper\n", "command\x00core.sshcommand\nssh -i .git/key",
		"command\x00core.askpass\nfrom-command-scope", "command\x00count.value\nfrom the environment",
		"command\x00x.sub \"q\" \\ .dots.value\nline\none\ttab\r cr \xff  end "} {
		if !slices.Contains(want, setting) {
			t.Fatalf("the fixture's configuration lacks %q: %q", setting, want)
		}
	}
	// The remotes chosen among are those `git remote` lists.
	listed := strings.Fields(git(main, "remote"))
	if got := configuredRemotes(live); !slices.Equal(got, listed) || len(listed) != 3 {
		t.Fatalf("configured remotes %q, git remote lists %q", got, listed)
	}
	dir := t.TempDir()
	source, err := ReadCheckoutSource(ProcessExecutor{}, main, "fakehost:"+slash+"/remote.git", dir)
	if err != nil || source.Address != "origin" {
		t.Fatalf("ReadCheckoutSource = %+v, %v; want the remote origin", source, err)
	}
	// Each setting the copy holds, in Git's order, after the scope Git read
	// it in; Git read it from the copy alone.
	frozen := func() []string {
		t.Helper()
		command := source.Git("config", "--list", "--show-scope", "--show-origin", "-z")
		output, err := ProcessExecutor{}.Execute(&command)
		if err != nil || output.Status != 0 {
			t.Fatalf("frozen git config: %v %d %s", err, output.Status, output.Stderr)
		}
		fields := strings.Split(string(output.Stdout), "\x00")
		var kept []string
		for index := 0; index+3 < len(fields); index += 3 {
			if fields[index] == "command" && fields[index+1] == "command line:" && fields[index+2] == "include.path\n"+source.Env["GIT_CONFIG_VALUE_0"] {
				continue
			}
			file := map[string]string{"global": "global.gitconfig", "command": "checkout.gitconfig"}[fields[index]]
			if file == "" || filepath.Base(filepath.FromSlash(fields[index+1])) != file {
				t.Fatalf("frozen Git read %q in %s scope from %s", fields[index+2], fields[index], fields[index+1])
			}
			kept = append(kept, fields[index]+"\x00"+fields[index+2])
		}
		return kept
	}
	if got := frozen(); !slices.Equal(got, want) {
		t.Fatalf("frozen settings:\n%q\nwant the checkout's:\n%q", got, want)
	}
	// A setting on the command line still wins over the checkout's, and
	// Mjolnir still finds the checkout's SSH command.
	precedence := source.Git("-c", "mj.precedence=command line", "config", "--get", "mj.precedence")
	if output, err := (ProcessExecutor{}).Execute(&precedence); err != nil || strings.TrimSpace(string(output.Stdout)) != "command line" {
		t.Fatalf("-c mj.precedence: %v %q %s", err, output.Stdout, output.Stderr)
	}
	lookup := source.Git("ls-remote", "--", source.Address)
	if configured, err := gitSSHCommandConfigured(&lookup, ProcessExecutor{}.Execute); err != nil || !configured {
		t.Fatalf("the checkout's core.sshCommand: configured %v, %v", configured, err)
	}
	resolve := func() string {
		t.Helper()
		command := source.Git("ls-remote", "--get-url", "--", source.Address)
		output, err := ProcessExecutor{}.Execute(&command)
		if err != nil || output.Status != 0 {
			t.Fatalf("frozen ls-remote --get-url: %v %d %s", err, output.Status, output.Stderr)
		}
		return strings.TrimSpace(string(output.Stdout))
	}
	if got := resolve(); got != "fakehost:"+slash+"/remote.git" {
		t.Fatalf("frozen origin resolves to %q", got)
	}
	// Edits of the checkout's remote, a file it includes and the
	// environment change nothing a frozen command reads, even with the
	// checkout's Git directory as GIT_COMMON_DIR.
	git(main, "config", "remote.origin.url", "fakehost:evil.git")
	t.Setenv("GIT_COMMON_DIR", filepath.Join(main, ".git"))
	appendTo(filepath.Join(root, "global.inc"), "[url \"fakehost:"+slash+"/evil/\"]\n\tinsteadOf = fakehost:\n")
	t.Setenv("GIT_CONFIG_VALUE_0", "edited")
	if got := frozen(); !slices.Equal(got, want) {
		t.Fatalf("frozen settings after edits:\n%q\nwant:\n%q", got, want)
	}
	if got := resolve(); got != "fakehost:"+slash+"/remote.git" {
		t.Fatalf("frozen origin resolves to %q after edits", got)
	}
}

func TestCheckoutRejectsWhitespaceRemoteNames(t *testing.T) {
	const url = "https://github.com/acme/app.git"
	for setting, value := range map[string]string{"remote.origin\u00a0.url": url, "branch.main.remote": "origin\u00a0"} {
		t.Run(setting, func(t *testing.T) {
			path := initializedTestRepository(t)
			runTestGit(t, path, "remote", "add", "origin", url)
			runTestGit(t, path, "config", setting, value)
			scratch := t.TempDir()
			runTestGit(t, scratch, ScratchCheckoutInitArgs("-q")...)
			source, err := ScratchCheckoutSource(ProcessExecutor{}, path, scratch, url)
			if _, ok := RefusalOf(err); !ok {
				t.Errorf("scratch address = %q, %v, want refusal", source.Address, err)
			}
			source, err = ReadCheckoutSource(ProcessExecutor{}, path, url, t.TempDir())
			if _, ok := RefusalOf(err); !ok {
				t.Errorf("checkout address = %q, %v, want refusal", source.Address, err)
			}
		})
	}
}

// A named ref must come from the endpoint that advertised it, even if the
// user edits Git configuration between discovery and fetch (#3303).
func TestScratchCheckoutSourceKeepsAdvertisedEndpoint(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "global"))
	endpoint := func(message string) string {
		path := initializedTestRepository(t)
		runTestGit(t, path, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "--allow-empty", "-m", message)
		return filepath.ToSlash(path)
	}
	first, second := endpoint("first"), endpoint("second")
	want := strings.TrimSpace(readTestGit(t, first, "rev-parse", "HEAD"))
	path, scratch := initializedTestRepository(t), t.TempDir()
	runTestGit(t, scratch, ScratchCheckoutInitArgs("-q")...)
	runTestGit(t, path, "remote", "add", "origin", first)
	source, err := ScratchCheckoutSource(ProcessExecutor{}, path, scratch, first)
	if err != nil {
		t.Fatal(err)
	}
	const ref = "refs/heads/main"
	advertised, err := runCheckoutGit(ProcessExecutor{}, "advertise", source.Git("ls-remote", "--", source.Address, ref))
	if err != nil || strings.TrimSpace(string(advertised)) != want+"\t"+ref {
		t.Fatalf("ls-remote: %q, %v", advertised, err)
	}
	runTestGit(t, path, "remote", "set-url", "origin", second)
	if _, err := runCheckoutGit(ProcessExecutor{}, "fetch", source.Git("fetch", "--", source.Address, ref)); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(readTestGit(t, scratch, "rev-parse", "FETCH_HEAD")); got != want {
		t.Fatalf("fetched %s, advertised %s", got, want)
	}
}

func TestPublicationProbeRequiresOneActiveOriginURL(t *testing.T) {
	checkout := initializedTestRepository(t)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	probe := PublicationProbe{Repository: checkout, VerifyOnly: true}
	check := func(address string, accepted bool) {
		t.Helper()
		_, err := probe.Run(ProcessExecutor{}, address)
		if (err == nil) != accepted {
			t.Fatalf("verify %q: %v, want accepted=%v", address, err, accepted)
		}
	}
	check("origin", false)
	const first, second = "https://example.org/first", "https://example.org/second"
	runTestGit(t, checkout, "config", "--global", "remote.origin.url", first)
	check(first, false)
	runTestGit(t, checkout, "config", "--global", "--unset", "remote.origin.url")
	runTestGit(t, checkout, "config", "--global", "url."+first+".insteadOf", "alias:repo")
	runTestGit(t, checkout, "remote", "add", "origin", "alias:repo")
	check(first, true)
	runTestGit(t, checkout, "config", "--add", "remote.origin.url", second)
	check(first, false)
}

type publicationObserver struct {
	ProcessExecutor
	advertised bool
}

func (e *publicationObserver) Execute(cmd *CommandSpec) (CommandOutput, error) {
	if slices.Contains(cmd.Args, "ls-remote") && slices.Contains(cmd.Args, "--refs") {
		e.advertised = true
		return CommandOutput{}, nil
	}
	return e.ProcessExecutor.Execute(cmd)
}

func TestPublicationProbeUsesHostOriginList(t *testing.T) {
	const saved, wrong = "https://example.org/saved", "https://example.org/other"
	for _, tc := range []struct {
		name, expected string
		urls           []string
	}{
		{"saved after reset", saved, []string{wrong, "", saved}},
		{"saved before reset", saved, []string{saved, "", wrong}},
		{"leading reset", saved, []string{"", saved}},
		{"repeated URL", saved, []string{saved, "", saved}},
		{"remote name", saved, []string{saved, "", "mirror"}},
		{"literal path", "mirror", []string{saved, "", "mirror"}},
		{"multiple after reset", saved, []string{wrong, "", saved, wrong}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkout := initializedTestRepository(t)
			runTestGit(t, checkout, "remote", "add", "mirror", saved)
			for _, url := range tc.urls {
				runTestGit(t, checkout, "config", "--add", "remote.origin.url", url)
			}
			live := GitOutputLine(readTestGit(t, checkout, "remote", "get-url", "--all", "origin"))
			want := live == tc.expected
			observer := &publicationObserver{}
			_, err := PublicationProbe{Repository: checkout}.Run(observer, tc.expected)
			if (err == nil) != want || observer.advertised != want {
				t.Fatalf("live URLs %q, saved %q: advertised=%v, err=%v", live, tc.expected, observer.advertised, err)
			}
		})
	}
}

func TestVerifiedOriginRefsHonorsServedRepositoryConditionalConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	seed := initializedTestRepository(t)
	runTestGit(t, seed, "-c", "user.name=Git test", "-c", "user.email=git@example.test", "commit", "-q", "--allow-empty", "-m", "visible")
	runTestGit(t, seed, "branch", "hidden")
	served := filepath.Join(root, "served.git")
	runTestGit(t, root, "clone", "-q", "--bare", seed, served)
	servedPhysical, err := Canonicalize(served)
	if err != nil {
		t.Fatal(err)
	}

	global := filepath.Join(root, "global.gitconfig")
	hiddenConfig := filepath.Join(root, "hidden.gitconfig")
	if err := os.WriteFile(global, []byte("[includeIf \"gitdir:"+filepath.ToSlash(servedPhysical)+"/\"]\n\tpath = "+filepath.ToSlash(hiddenConfig)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hiddenConfig, []byte("[uploadpack]\n\thideRefs = refs/heads/hidden\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)

	for name, address := range map[string]string{"path": served, "file": "file:///" + strings.TrimPrefix(filepath.ToSlash(served), "/"), "alias": "alias:repo.git"} {
		t.Run(name, func(t *testing.T) {
			checkout := initializedTestRepository(t)
			runTestGit(t, checkout, "remote", "add", "origin", address)
			// The client's local configuration must not reach the server.
			runTestGit(t, checkout, "config", "uploadpack.hideRefs", "refs/heads/main")
			if name == "alias" {
				// With two upload-pack commands, using the second or failing to
				// restore the global include gives a different advertisement.
				t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "alias.gitconfig"))
				runTestGit(t, checkout, "config", "--global", "include.path", filepath.ToSlash(global))
				runTestGit(t, checkout, "config", "--global", "remote.origin.uploadpack", "git-upload-pack --strict")
				runTestGit(t, checkout, "config", "remote.origin.uploadpack", "git -c uploadpack.hideRefs=refs/heads/main upload-pack")
				runTestGit(t, checkout, "config", "url."+filepath.ToSlash(served)+".insteadOf", address)
			}
			expected := GitOutputLine(readTestGit(t, checkout, "remote", "get-url", "origin"))
			want := readTestGit(t, checkout, "ls-remote", "--refs", "origin")
			got, err := PublicationProbe{Repository: checkout}.Run(ProcessExecutor{}, expected)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Fatalf("publication refs = %q, git ls-remote --refs origin = %q", got, want)
			}
			if strings.Contains(string(got), "refs/heads/hidden") || !strings.Contains(string(got), "refs/heads/main") {
				t.Fatalf("advertised refs = %q, want visible main and hidden branch absent", got)
			}
		})
	}
}
