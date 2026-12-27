//go:build unix

package controller

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// fillingExecutor fills the host's disk just before the command with purpose.
type fillingExecutor struct {
	core.ProcessExecutor
	fill    func()
	purpose string
}

func (e fillingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == e.purpose {
		e.fill()
	}
	return e.ProcessExecutor.Execute(command)
}

func (e fillingExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if command.Purpose == e.purpose {
		e.fill()
	}
	return e.ProcessExecutor.ExecuteWithStdin(command, input)
}

// `git` translates the full disk too (#2621).
func TestGitOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	sha := strings.Repeat("1", 40)
	managed := func(host *targets.FullDiskHost, project string) *core.ManagedWorktree {
		return &core.ManagedWorktree{
			Kind: core.ManagedCheckoutKindClone, Target: core.ManagedWorktreeTargetSsh{Destination: host.SSH.Destination},
			SourceRepository: project, WorktreeRoot: filepath.Join(host.Home, "checkouts", "session"), Branch: "mj/session",
		}
	}
	clone := func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
		checkout := managed(host, project)
		base := store.TestGit(project, []string{"rev-parse", "HEAD"})
		checkout.BaseCommit = &base
		return createManagedClone(executor, checkout, nil)
	}
	// A shallow checkout's clone takes its history from origin.
	shallowClone := func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
		origin := store.TestGit(project, []string{"remote", "get-url", "origin"})
		shallow := project + "-shallow"
		store.TestGit(host.Home, []string{"clone", "--quiet", "--depth=1", "file://" + origin, shallow})
		return clone(executor, host, shallow)
	}
	refresh := func(url string, token *string) func(core.CommandExecutor, *targets.FullDiskHost, string) error {
		return func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			return refreshSourceOrigin(executor, managed(host, project).Target, project, url, core.FixedGithubToken(token))
		}
	}
	token := "token"
	for name, test := range map[string]struct {
		purpose string
		write   func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error
		// wholeHost is for a command that writes the user's repository, whose
		// Git directory can be on another file system.
		wholeHost bool
		// private is for Git that can print a credential: its error and the
		// storage board keep back what it printed.
		private bool
	}{
		"clone cache": {"", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			_, err := loadPackReaderIntoBareRepo(hostCacheTargetSsh{value: *host.SSH}, project, strings.NewReader("pack"), executor)
			return err
		}, false, false},
		"managed clone":                    {"seed independent managed clone", clone, false, false},
		"managed clone's origin":           {"preserve cached origin branches", clone, false, false},
		"managed clone's checkout":         {"select managed clone starting branch", clone, false, false},
		"shallow checkout's managed clone": {"fetch managed clone history from origin", shallowClone, false, false},
		"managed worktree": {"create managed raw-session worktree", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			worktree := managed(host, project)
			worktree.Kind = core.ManagedCheckoutKindWorktree
			return createManagedWorktree(executor, worktree, nil, primaryCheckoutRequirementClean, nil)
		}, true, false},
		"source repository":              {"fetch origin", refresh("file:///origin", nil), true, false},
		"source repository with a token": {"fetch origin", refresh("https://github.com/example/app.git", &token), true, false},
		"new workspace": {"", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			return initializeFreshWorkspace(executor, host.Bare(), targets.FullDiskSession, project, nil, nil)
		}, false, false},
		"exact checkout": {"", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			return initializeWorkspace(executor, host.Bare(), targets.FullDiskSession, project, nil, nil, &core.ExactCheckout{RepositoryID: "app", Commit: sha})
		}, false, false},
		"new project": {"", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			folder := &projectFolder{
				path: filepath.Join(host.Home, "new"), staging: filepath.Join(host.Home, "new", projectStagingPrefix+"1"), ssh: host.SSH,
				git: workerstaging.NewProjectGit(executor, host.SSH), executor: executor, remotes: []string{project},
			}
			return folder.clone("me/app")
		}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			host.SetRoom(t, true)
			origin, project := CommittedRepository(t), filepath.Join(host.Home, "project")
			store.TestGit(host.Home, []string{"clone", "--quiet", origin, project})
			if err := os.Mkdir(filepath.Join(host.Home, "checkouts"), 0o700); err != nil {
				t.Fatal(err)
			}
			filled := false
			fill := func() {
				if !filled {
					host.SetRoom(t, false)
				}
				filled = true
			}
			if test.purpose == "" {
				fill()
			}
			full := host.Home
			if test.wholeHost {
				full = targets.WholeHost
			}
			err := test.write(fillingExecutor{fill: fill, purpose: test.purpose}, host, project)
			if !test.private {
				host.CheckRecorded(t, err, full)
				return
			}
			if err == nil || strings.Contains(err.Error(), "write error") {
				t.Fatalf("error = %v, want a failure that does not repeat what Git printed", err)
			}
			for _, filesystem := range host.CheckHeld(t, full).Filesystems {
				if detail := filesystem.NoSpaceDetail; detail != nil && *detail != "No space left on device" {
					t.Errorf("%s is held for %q, want no word of what Git printed", filesystem.Mount, *detail)
				}
			}
		})
	}
}
