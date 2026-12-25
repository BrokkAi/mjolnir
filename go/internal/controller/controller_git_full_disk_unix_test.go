//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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
		return createManagedClone(executor, checkout)
	}
	refresh := func(url string, token *string) func(core.CommandExecutor, *targets.FullDiskHost, string) error {
		return func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			return refreshSourceOrigin(executor, managed(host, project).Target, project, url, token)
		}
	}
	token := "token"
	for name, test := range map[string]struct {
		purpose string
		write   func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error
		// wholeHost is for a command that writes the user's repository, whose
		// Git directory can be on another file system.
		wholeHost bool
	}{
		"clone cache": {"", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			_, err := loadPackReaderIntoBareRepo(hostCacheTargetSsh{value: *host.SSH}, project, strings.NewReader("pack"), executor)
			return err
		}, false},
		"managed clone":            {"seed independent managed clone", clone, false},
		"managed clone's origin":   {"preserve cached origin branches", clone, false},
		"managed clone's checkout": {"select managed clone starting branch", clone, false},
		"managed worktree": {"create managed raw-session worktree", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			worktree := managed(host, project)
			worktree.Kind = core.ManagedCheckoutKindWorktree
			return createManagedWorktree(executor, worktree, nil, primaryCheckoutRequirementClean)
		}, true},
		"source repository":              {"fetch origin", refresh("file:///origin", nil), true},
		"source repository with a token": {"fetch origin", refresh("https://github.com/example/app.git", &token), true},
		"new workspace": {"", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			return initializeFreshWorkspace(executor, host.Bare(), targets.FullDiskSession, project, nil, nil)
		}, false},
		"exact checkout": {"", func(executor core.CommandExecutor, host *targets.FullDiskHost, project string) error {
			return initializeWorkspace(executor, host.Bare(), targets.FullDiskSession, project, nil, nil, &core.ExactCheckout{RepositoryID: "app", Commit: sha})
		}, false},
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
			host.CheckRecorded(t, test.write(fillingExecutor{fill: fill, purpose: test.purpose}, host, project), full)
		})
	}
}
