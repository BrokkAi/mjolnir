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
"repo clone") exec git clone -q "$repository" "$4" ;;
*) exit 2 ;;
esac
`

// standInSSH runs the remote command line on this computer, as sshd does.
const standInSSH = `#!/bin/sh
case " $* " in *' -O check '*|*' ControlMaster=yes '*) exit 0 ;; esac
for line; do :; done
exec sh -c "$line"
`

// A created repository cannot be taken back, so whatever fails around its
// creation must leave a request that can be finished.
func TestCreateProjectClonesANewRepositoryAndCanGoOnAfterAFailure(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	programs, github, projects := filepath.Join(root, "bin"), filepath.Join(root, "github"), filepath.Join(root, "projects")
	for _, directory := range []string{programs, github, projects} {
		requireNoError(t, os.Mkdir(directory, 0o755))
	}
	for name, script := range map[string]string{"gh": standInGh, "ssh": standInSSH} {
		requireNoError(t, os.WriteFile(filepath.Join(programs, name), []byte(script), 0o755))
	}
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GITHUB_ROOT", github)
	gitConfig := filepath.Join(root, "gitconfig")
	requireNoError(t, os.WriteFile(gitConfig, []byte("[url \"file://"+github+"/\"]\n\tinsteadOf = https://github.com/\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("LC_ALL", "C")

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

		// A filled folder is refused before GitHub is asked for anything.
		before := calls()
		refused(core.CreateProjectRequest{Repository: "other", TargetID: target, Directory: folder}, "", "already has something in it")
		if after := calls(); after != before {
			t.Fatalf("%s: GitHub was asked: %s", target, strings.TrimPrefix(after, before))
		}

		// A failed clone leaves a repository that the next request takes.
		blocked := filepath.Join(projects, target+"-file")
		requireNoError(t, os.WriteFile(blocked, nil, 0o644))
		request = core.CreateProjectRequest{Repository: "late-" + target, TargetID: target, Directory: filepath.Join(blocked, "new")}
		if target == "here" {
			refused(request, "", "Could not check")
			request.Directory = filepath.Join(projects, "dangling")
			requireNoError(t, os.Symlink(filepath.Join(root, "nowhere", "deep"), request.Directory))
		}
		refused(request, core.GithubRepositoryExistsCode, "could not be cloned")
		request.Directory = filepath.Join(projects, target, "late")
		refused(request, core.GithubRepositoryExistsCode, "already exists on GitHub")
		request.UseExisting = true
		created, err = create(request)
		requireNoError(t, err)
		if created.Repository != "me/late-"+target {
			t.Fatalf("%s: took %+v", target, created)
		}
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
}
