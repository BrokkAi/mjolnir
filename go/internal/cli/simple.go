// Port of mj-cli/src/simple.rs: the arguments of `mj simple` and the
// preparation of the deliberately small terminal workflow.

package cli

import (
	"context"
	"sync/atomic"

	"github.com/spf13/cobra"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// simpleTargetID is the built-in target `mj simple` runs on.
const simpleTargetID = "localhost"

// simpleArgs are the arguments of `mj simple`.
type simpleArgs struct {
	// folder is the source folder (defaults to the current directory).
	folder *string
	// path is an explicit project path on the daemon host. Conflicts with
	// folder.
	path *string
}

// bind declares the simple arguments on cmd.
func (args *simpleArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.positional("folder", "Source folder (defaults to the current directory)", storeOptional(&args.folder), pathValue())
	meta.option("path", "Explicit project path on the daemon host", storeOptional(&args.path), conflictsWith("folder"), pathValue())
	leaf(cmd, run)
}

// simplePrepare is simple.rs's prepare: the folder `mj simple` opens and the
// fixed recipe it launches with. It reads the filesystem and asks the daemon
// for its configuration, so the caller runs it off the loop.
func simplePrepare(ctx context.Context, args simpleArgs) (tui.GoMode, error) {
	path := args.path
	if path == nil {
		path = args.folder
	}
	directory, err := projectDirectory(path, "simple")
	if err != nil {
		return tui.GoMode{}, err
	}
	if !stdinAndStdoutAreTerminals() {
		return tui.GoMode{}, l10n.Errorf("mj simple needs an interactive terminal")
	}
	connected, err := ConnectOrStart(ctx)
	if err != nil {
		return tui.GoMode{}, err
	}
	config, err := connected.Config(ctx)
	connected.Close()
	if err != nil {
		return tui.GoMode{}, err
	}
	preferences, err := core.GoPreferencesLoad(core.GoPreferencesPath())
	if err != nil {
		return tui.GoMode{}, err
	}
	saved := preferences.Recipe(directory)
	var profileID string
	if saved != nil {
		if _, enabled := config.EnabledProfile(saved.ProfileID); enabled {
			profileID = saved.ProfileID
		}
	}
	if profileID == "" {
		found := false
		for id := range config.EnabledProfiles() {
			profileID, found = id, true
			break
		}
		if !found {
			return tui.GoMode{}, l10n.Errorf("mj simple needs an enabled agent profile; add one in Settings → Agent Profiles and enable it first")
		}
	}
	target, ok := config.Targets[simpleTargetID]
	if !ok {
		return tui.GoMode{}, l10n.Errorf("mj simple requires the built-in `%s` target; it is unavailable in this configuration", simpleTargetID)
	}
	if _, local := target.(core.TargetTemplateLocalBare); !local {
		return tui.GoMode{}, l10n.Errorf("mj simple requires `%s` to be a local bare target", simpleTargetID)
	}

	projectDirectory := directory
	createManagedWorktree := true
	recipe := core.GoRecipe{
		ProfileID:             profileID,
		TargetID:              simpleTargetID,
		ProjectDirectory:      &projectDirectory,
		CreateManagedWorktree: &createManagedWorktree,
		AdditionalMounts:      []core.AdditionalMount{},
	}
	if saved != nil {
		recipe.Subagents = saved.Subagents
	}
	mode := tui.GoMode{
		Recipe:    &recipe,
		Directory: directory,
		Simple:    true,
	}
	if binding := preferences.Workspace(directory); binding != nil {
		workspaceID := binding.WorkspaceID
		mode.WorkspaceID = &workspaceID
		if binding.LastSessionID != nil {
			lastSessionID := *binding.LastSessionID
			mode.LastSessionID = &lastSessionID
		}
	}
	return mode, nil
}

// simpleCheckout is the checkout of one simple-mode launch: the
// conversation's own worktree when the folder can have one. The daemon
// refuses a worktree for a folder in which it finds no Git commit (a plain
// folder, a repository before its first commit, or a host without Git), so
// such a conversation works in the folder directly and GoLaunchAction says
// so. The daemon's project check, the one the New session wizard asks,
// decides which folders those are. It runs at every launch, so the first
// commit gives the next conversation its own worktree.
func simpleCheckout(cancelled *atomic.Bool, recipe core.GoRecipe) (core.GoRecipe, error) {
	if recipe.ProjectDirectory == nil {
		return recipe, nil
	}
	directory := *recipe.ProjectDirectory
	preflight, err := machineRequest(cancelled, func(ctx context.Context, api *client.HttpDaemonClient) (client.PreflightNew, error) {
		return api.ValidateProjectDirectory(ctx, recipe.TargetID, directory)
	})
	if err != nil {
		return core.GoRecipe{}, err
	}
	create := preflight.ManagedWorktree.Available
	recipe.CreateManagedWorktree = &create
	return recipe, nil
}
