//go:build unix

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// standInGh is a GitHub that keeps its repositories as bare Git repositories
// in $GITHUB_ROOT/<owner>/<name>.git. A bare name belongs to `me`.
const standInGh = `#!/bin/sh
echo "$*" >>"$GITHUB_ROOT/calls"
name=$3
case $name in */*) ;; *) name=me/$name ;; esac
repository=$GITHUB_ROOT/$name.git
case "$1 $2" in
"repo create")
	if [ -e "$repository" ]; then
		echo "HTTP 422: Repository creation failed. name already exists on this account" >&2
		exit 1
	fi
	git init -q --bare -b main "$repository" || exit 1
	tree=$(git -C "$repository" mktree </dev/null)
	commit=$(git -C "$repository" -c user.name=me -c user.email=me@example.invalid commit-tree -m "Initial commit" "$tree") || exit 1
	git -C "$repository" update-ref refs/heads/main "$commit"
	echo "https://github.com/$name"
	;;
"repo view") [ -e "$repository" ] || exit 1; echo "$name" ;;
"repo clone")
	mkdir "$4" && echo partial >"$4/partial" || exit 1
	[ ! -e "$GITHUB_ROOT/offline" ] || exit 1
	[ ! -p "$GITHUB_ROOT/gate" ] || cat "$GITHUB_ROOT/gate"
	rm "$4/partial" && exec git clone -q "$repository" "$4" ;;
"api user") echo me ;;
*) exit 2 ;;
esac
`

// standInSSH runs the remote command line on this computer, as sshd does,
// with the host's own Git first on PATH and what $HOST_EXPORTS names (one
// NAME=value) exported, as the host's login files may do.
const standInSSH = `#!/bin/sh
case " $* " in *' -O check '*|*' ControlMaster=yes '*) exit 0 ;; esac
for line; do :; done
PATH=$HOST_BIN:$PATH
export PATH
[ -z "$HOST_EXPORTS" ] || exec /usr/bin/env "$HOST_EXPORTS" sh -c "$line"
exec sh -c "$line"
`

// standInHostGit signs in to GitHub with the login that $GITHUB_ROOT/login
// names, https or ssh, and answers as GitHub and Git do.
const standInHostGit = `#!/bin/sh
for url; do case $url in https://github.com/*|git@github.com:*) break ;; esac; done
case $url in
https://github.com/*) login=https name=${url#https://github.com/} ;;
git@github.com:*) login=ssh name=${url#git@github.com:} ;;
*) exec "$REAL_GIT" "$@" ;;
esac
echo "$login" >>"$GITHUB_ROOT/tried"
if ! grep -q "$login" "$GITHUB_ROOT/login"; then
	echo "fatal: could not read Username for 'https://github.com': terminal prompts disabled" >&2
	exit 128
fi
if [ ! -e "$GITHUB_ROOT/$name" ]; then
	echo "remote: Repository not found." >&2
	exit 128
fi
case $1 in
ls-remote) exit 0 ;;
clone)
	for folder; do :; done
	mkdir "$folder" && echo partial >"$folder/partial" || exit 1
	[ ! -e "$GITHUB_ROOT/offline" ] || exit 1
	[ ! -p "$GITHUB_ROOT/gate" ] || cat "$GITHUB_ROOT/gate"
	rm "$folder/partial" && exec "$REAL_GIT" clone -q "$GITHUB_ROOT/$name" "$folder" ;;
esac
exit 2
`

// A created repository cannot be taken back, so whatever fails around its
// creation must leave a request that can be finished.
func TestCreateProjectClonesANewRepositoryAndCanGoOnAfterAFailure(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	programs, hostPrograms := filepath.Join(root, "bin"), filepath.Join(root, "hostbin")
	github, projects := filepath.Join(root, "github"), filepath.Join(root, "projects")
	for _, directory := range []string{programs, hostPrograms, github, projects} {
		requireNoError(t, os.Mkdir(directory, 0o755))
	}
	for path, script := range map[string]string{
		filepath.Join(programs, "gh"): standInGh, filepath.Join(programs, "ssh"): standInSSH, filepath.Join(hostPrograms, "git"): standInHostGit,
	} {
		requireNoError(t, os.WriteFile(path, []byte(script), 0o755))
	}
	git, err := exec.LookPath("git")
	requireNoError(t, err)
	t.Setenv("REAL_GIT", git)
	t.Setenv("HOST_BIN", hostPrograms)
	offline, login := filepath.Join(github, "offline"), filepath.Join(github, "login")
	requireNoError(t, os.WriteFile(login, []byte("ssh"), 0o644))
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GITHUB_ROOT", github)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("LC_ALL", "C")
	// The host's ls quotes names (#2613).
	t.Setenv("QUOTING_STYLE", "shell-always")

	controller := ConfigOnlyController(core.Config{Targets: map[string]core.TargetTemplate{
		"here":  core.TargetTemplateLocalBare{},
		"there": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "me@builder.invalid"}},
		"box":   core.TargetTemplateLocalDocker{},
	}})
	create := func(request core.CreateProjectRequest) (core.CreatedProject, error) {
		executor := core.CancellableProcessExecutorWithTimeout(30 * time.Second)
		return controller.CreateProjectRepository(request, &executor)
	}
	calls := func() string {
		text, err := os.ReadFile(filepath.Join(github, "calls"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(text)
	}
	refused := func(request core.CreateProjectRequest, code, words string) {
		t.Helper()
		created, err := create(request)
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("created %+v, error %v, want a refusal", created, err)
		}
		if got, _ := refusal.Code(); got != code || !strings.Contains(refusal.Message(), words) {
			t.Fatalf("refusal %q (code %q), want %q (code %q)", refusal.Message(), got, words, code)
		}
	}
	// refusedBefore is refused before anything is created on GitHub.
	refusedBefore := func(request core.CreateProjectRequest, words string) {
		t.Helper()
		before := calls()
		refused(request, "", words)
		if asked := strings.TrimPrefix(calls(), before); strings.Contains(asked, "repo create") {
			t.Fatalf("GitHub was asked: %s", asked)
		}
	}

	for _, target := range []string{"here", "there"} {
		folder := filepath.Join(projects, target, "it's new")
		request := core.CreateProjectRequest{Repository: target, TargetID: target, Directory: folder}
		created, err := create(request)
		requireNoError(t, err)
		if created.Repository != "me/"+target || created.Directory == nil || *created.Directory != folder {
			t.Fatalf("%s: created %+v", target, created)
		}
		subject, err := exec.Command("git", "-C", folder, "log", "--format=%s", "origin/main").CombinedOutput()
		if err != nil || strings.TrimSpace(string(subject)) != "Initial commit" {
			t.Fatalf("%s: log %q, %v", target, subject, err)
		}

		// Nothing but the clone is left in the folder.
		entries, err := os.ReadDir(folder)
		requireNoError(t, err)
		if len(entries) != 1 || entries[0].Name() != ".git" {
			t.Fatalf("%s: folder holds %v", target, entries)
		}

		refusedBefore(core.CreateProjectRequest{Repository: "other", TargetID: target, Directory: folder}, "already has something in it")
		refusedBefore(core.CreateProjectRequest{Repository: "other", TargetID: target, Directory: `C:\work\other`}, "Enter an absolute path")
		for _, name := range []string{"\n", "*", ".[!.]*"} {
			odd, err := os.MkdirTemp(projects, "odd")
			requireNoError(t, err)
			requireNoError(t, os.WriteFile(filepath.Join(odd, name), nil, 0o644))
			refusedBefore(core.CreateProjectRequest{Repository: "other", TargetID: target, Directory: odd}, "already has something in it")
		}
		blocked := filepath.Join(projects, target+"-file")
		requireNoError(t, os.WriteFile(blocked, nil, 0o644))
		refusedBefore(core.CreateProjectRequest{Repository: "other", TargetID: target, Directory: filepath.Join(blocked, "new")}, "Could not check")

		// A clone that is cut off leaves a repository and a folder that the
		// next request takes, also when the cleanup could not run.
		request = core.CreateProjectRequest{Repository: "late-" + target, TargetID: target, Directory: filepath.Join(projects, target, "late")}
		slashed := request
		slashed.Directory += "/"
		requireNoError(t, os.WriteFile(offline, nil, 0o644))
		refused(request, core.GithubRepositoryExistsCode, "could not be cloned")
		requireNoError(t, os.Remove(offline))
		if entries, err = os.ReadDir(request.Directory); err != nil || len(entries) != 0 {
			t.Fatalf("%s: the failed clone left %v, %v", target, entries, err)
		}
		requireNoError(t, os.MkdirAll(filepath.Join(request.Directory, projectStagingPrefix+"cut", "project"), 0o755))
		refused(request, core.GithubRepositoryExistsCode, "already exists on GitHub")
		slashed.UseExisting = true
		created, err = create(slashed)
		requireNoError(t, err)
		if created.Repository != "me/late-"+target {
			t.Fatalf("%s: took %+v", target, created)
		}
		if entries, err = os.ReadDir(request.Directory); err != nil || len(entries) != 1 {
			t.Fatalf("%s: folder holds %v, %v", target, entries, err)
		}
	}

	// A machine that cannot sign in to GitHub could never clone the result.
	requireNoError(t, os.WriteFile(login, []byte("none"), 0o644))
	refusedBefore(core.CreateProjectRequest{Repository: "other", TargetID: "there", Directory: filepath.Join(projects, "unreachable")}, "could not sign in to GitHub")

	// The first of two requests for a folder keeps it.
	requireNoError(t, os.WriteFile(login, []byte("https"), 0o644))
	tried := filepath.Join(github, "tried")
	requireNoError(t, os.Remove(tried))
	for _, target := range []string{"here", "there"} {
		gate := filepath.Join(github, "gate")
		requireNoError(t, exec.Command("mkfifo", gate).Run())
		request := core.CreateProjectRequest{Repository: "shared-" + target, TargetID: target, Directory: filepath.Join(projects, target, "shared")}
		first := make(chan error, 1)
		go func() {
			_, err := create(request)
			first <- err
		}()
		// Opening the gate waits for the first clone to reach it.
		opened, err := os.OpenFile(gate, os.O_WRONLY, 0)
		requireNoError(t, err)
		second := request
		second.UseExisting = true
		refused(second, "", "already being created")
		requireNoError(t, opened.Close())
		requireNoError(t, <-first)
		requireNoError(t, os.Remove(gate))
		requireNoError(t, exec.Command("git", "-C", request.Directory, "rev-parse", "HEAD").Run())
	}

	// A machine that HTTPS works on is not asked for SSH, which can hang there.
	if used, err := os.ReadFile(tried); err != nil || strings.Contains(string(used), "ssh") {
		t.Fatalf("logins tried: %q, %v", used, err)
	}

	// An isolated target needs only the repository.
	created, err := create(core.CreateProjectRequest{Repository: "acme/tool", Public: true})
	requireNoError(t, err)
	if created.Repository != "acme/tool" || created.Directory != nil {
		t.Fatalf("created %+v", created)
	}
	if !strings.HasSuffix(calls(), "repo create acme/tool --public --add-readme\n") {
		t.Fatalf("calls:\n%s", calls())
	}
	refused(core.CreateProjectRequest{Repository: "tool", TargetID: "box", Directory: "/work/tool"}, "", "clones the repository itself")
	refused(core.CreateProjectRequest{Repository: "--public"}, "", "Enter a repository name")

	// A machine whose sh is bash and whose environment exports bash's
	// options still gets the whole clone: with noglob the clone's files were
	// left behind while the script reported success.
	bash, err := exec.LookPath("bash")
	requireNoError(t, err)
	bashAsSh := filepath.Join(root, "bash-as-sh")
	requireNoError(t, os.Mkdir(bashAsSh, 0o755))
	requireNoError(t, os.Symlink(bash, filepath.Join(bashAsSh, "sh")))
	t.Setenv("PATH", bashAsSh+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, exported := range []struct{ name, value string }{
		{"BASHOPTS", "failglob:nullglob:dotglob:nocaseglob"},
		{"SHELLOPTS", "noglob:nounset:errexit:pipefail:noclobber"},
	} {
		t.Setenv(exported.name, exported.value)
		t.Setenv("HOST_EXPORTS", exported.name+"="+exported.value)
		for _, target := range []string{"here", "there"} {
			folder := filepath.Join(projects, target, "with-"+exported.name)
			_, err := create(core.CreateProjectRequest{Repository: target + "-" + exported.name, TargetID: target, Directory: folder})
			requireNoError(t, err)
			entries, err := os.ReadDir(folder)
			requireNoError(t, err)
			if len(entries) != 1 || entries[0].Name() != ".git" {
				t.Fatalf("%s with %s=%s: folder holds %v", target, exported.name, exported.value, entries)
			}
		}
		requireNoError(t, os.Unsetenv(exported.name))
	}
}
