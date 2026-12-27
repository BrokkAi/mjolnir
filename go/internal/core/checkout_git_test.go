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
// read changes nothing it sees, and the remote still resolves where it did.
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
		"[includeIf \"onbranch:**\"]\n\tpath = "+slash+"/branch.inc\n"+
		"[http]\n\tsslVerify\n"+
		"[credential]\n\thelper = a\n\thelper =\n\thelper = \"b \\\"quoted\\\" \\\\ back\"\n")
	write(filepath.Join(root, "global.inc"), "[url \"fakehost:"+slash+"/\"]\n\tinsteadOf = fakehost:\n"+
		"[http \"https://x.example/a.b\"]\n\textraHeader = \"Authorization: token #;x\"\n")
	write(filepath.Join(root, "branch.inc"), "[core]\n\tsshCommand = ssh -i .git/key\n")
	write(filepath.Join(root, "command.inc"), "[core]\n\taskPass = from-command-scope\n")
	local := filepath.Join(main, ".git", "config")
	appendTo(local, "[remote \"origin\"]\n\turl = fakehost:remote.git\n"+
		"[trace2]\n\teventTarget = "+slash+"/trace\n"+
		"[safe]\n\tdirectory = *\n"+
		"[x \"sub \\\"q\\\" \\\\ .dots\"]\n\tvalue = \"line\\none\\ttab\r cr \xff  end \"\n")

	settings := func(entries []configEntry) []string {
		var kept []string
		for _, entry := range entries {
			if !strings.HasPrefix(entry.setting, "include.") && !strings.HasPrefix(entry.setting, "includeif.") &&
				(!strings.HasPrefix(entry.setting, "trace2.") && !strings.HasPrefix(entry.setting, "safe.") || entry.scope != "local") {
				kept = append(kept, entry.setting)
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
		if !read || slices.Contains(want, setting) {
			t.Fatalf("the checkout's %q: read %v, kept %v", setting, live, want)
		}
	}
	for _, setting := range []string{"http.sslverify", "credential.helper\n", "core.sshcommand\nssh -i .git/key", "core.askpass\nfrom-command-scope",
		"count.value\nfrom the environment", "x.sub \"q\" \\ .dots.value\nline\none\ttab\r cr \xff  end "} {
		if !slices.Contains(want, setting) {
			t.Fatalf("the fixture's configuration lacks %q: %q", setting, want)
		}
	}
	dir := t.TempDir()
	source, err := ReadCheckoutSource(ProcessExecutor{}, main, "fakehost:"+slash+"/remote.git", dir)
	if err != nil || source.Address != "origin" {
		t.Fatalf("ReadCheckoutSource = %+v, %v; want the remote origin", source, err)
	}
	// Each setting the copy holds, in Git's order, and that Git read it from
	// the copy alone.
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
			if fields[index] != "global" || filepath.Base(filepath.FromSlash(fields[index+1])) != "frozen.gitconfig" {
				t.Fatalf("frozen Git read %q in %s scope from %s", fields[index+2], fields[index], fields[index+1])
			}
			kept = append(kept, fields[index+2])
		}
		return kept
	}
	if got := frozen(); !slices.Equal(got, want) {
		t.Fatalf("frozen settings:\n%q\nwant the checkout's:\n%q", got, want)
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
	// environment change nothing a frozen command reads.
	git(main, "config", "remote.origin.url", "fakehost:evil.git")
	appendTo(filepath.Join(root, "global.inc"), "[url \"fakehost:"+slash+"/evil/\"]\n\tinsteadOf = fakehost:\n")
	t.Setenv("GIT_CONFIG_VALUE_0", "edited")
	if got := frozen(); !slices.Equal(got, want) {
		t.Fatalf("frozen settings after edits:\n%q\nwant:\n%q", got, want)
	}
	if got := resolve(); got != "fakehost:"+slash+"/remote.git" {
		t.Fatalf("frozen origin resolves to %q after edits", got)
	}
}
