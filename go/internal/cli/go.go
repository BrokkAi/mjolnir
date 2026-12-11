// Port of mj-cli/src/go.rs: the arguments of `mj go`, its fast-start
// preparation, and the workspace and recipe the dashboard resolves for it.

package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/spf13/cobra"
)

// goArgs are the arguments of `mj go`.
type goArgs struct {
	// folder is the source folder (defaults to the current directory).
	folder *string
	// path is an explicit project path on the daemon host. Conflicts with
	// folder.
	path *string
	// setup changes the remembered setup for this folder.
	setup bool
	// globalDefault chooses a setup and also makes it the default for other
	// new projects.
	globalDefault bool
}

// bind declares the go arguments on cmd.
func (args *goArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.positional("folder", "Source folder (defaults to the current directory)", storeOptional(&args.folder), pathValue())
	meta.option("path", "Explicit project path on the daemon host", storeOptional(&args.path), conflictsWith("folder"), pathValue())
	meta.flag(&args.setup, "setup", "Change the remembered setup for this folder")
	meta.flag(&args.globalDefault, "global_default", "Choose a setup and also make it the default for other new projects")
	leaf(cmd, run)
}

// goPrepare is go.rs's prepare: the folder `mj go` opens and what is
// remembered for it. It reads the filesystem, so the caller runs it off the
// loop.
func goPrepare(args goArgs) (tui.GoMode, error) {
	path := args.path
	if path == nil {
		path = args.folder
	}
	directory, err := projectDirectory(path, "go")
	if err != nil {
		return tui.GoMode{}, err
	}
	if !stdinAndStdoutAreTerminals() {
		return tui.GoMode{}, l10n.Errorf("mj go needs an interactive terminal")
	}
	preferences, err := core.GoPreferencesLoad(core.GoPreferencesPath())
	if err != nil {
		return tui.GoMode{}, err
	}
	mode := tui.GoMode{
		Recipe:        preferences.Recipe(directory),
		Directory:     directory,
		SaveAsDefault: args.globalDefault,
		Simple:        false,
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

// resolveGoWorkspace is go.rs's resolve_workspace: the workspace the folder
// of mode belongs to, created when it has none.
func resolveGoWorkspace(ctx context.Context, daemon *client.HttpDaemonClient, mode *tui.GoMode) (string, error) {
	workspaces, err := daemon.ListWorkspaces(ctx)
	if err != nil {
		return "", err
	}
	legacyName := core.GoPreferencesWorkspaceName(mode.Directory)
	existing, err := existingDirectoryWorkspace(ctx, workspaces, mode.Directory, mode.WorkspaceID)
	if err != nil {
		return "", err
	}
	base := core.GoPreferencesDirectoryLabel(mode.Directory)
	var taken []string
	for _, entry := range workspaces {
		if existing == nil || existing.ID != entry.ID {
			taken = append(taken, entry.Name)
		}
	}
	name := availableWorkspaceName(base, taken)
	var id string
	if existing != nil {
		if existing.Name == legacyName {
			if err := daemon.RenameWorkspace(ctx, existing.ID, name); err != nil {
				return "", err
			}
		}
		id = existing.ID
	} else {
		created, err := daemon.CreateWorkspace(ctx, name)
		if err != nil {
			return "", err
		}
		id = created.ID
	}
	if mode.WorkspaceID == nil || *mode.WorkspaceID != id {
		mode.LastSessionID = nil
	}
	mode.WorkspaceID = &id
	// Simple mode binds too: the binding holds the workspace and remembered
	// session it reuses, and is stored apart from the folder's Go recipe.
	directory := mode.Directory
	bound, err := core.SpawnBlocking(func() error {
		return core.GoPreferencesBindWorkspace(core.GoPreferencesPath(), directory, id)
	}).Join(ctx)
	if err != nil {
		return "", l10n.Errorf("save project workspace task failed: %w", err)
	}
	if bound != nil {
		return "", bound
	}
	return id, nil
}

// inferredWorkspace is go.rs's inferred_workspace: the id of the workspace
// already serving directory, if there is one.
func inferredWorkspace(ctx context.Context, workspaces []core.WorkspaceRecord, directory string) (*string, error) {
	existing, err := existingDirectoryWorkspace(ctx, workspaces, directory, nil)
	if err != nil || existing == nil {
		return nil, err
	}
	id := existing.ID
	return &id, nil
}

// existingDirectoryWorkspace is the workspace already serving directory:
// the one go.json binds to it (or boundID names), one the first `mj go`
// created under its hashed name, or the one plain `mj` named after the
// folder.
func existingDirectoryWorkspace(ctx context.Context, workspaces []core.WorkspaceRecord, directory string, boundID *string) (*core.WorkspaceRecord, error) {
	type loaded struct {
		preferences core.GoPreferences
		err         error
	}
	read, err := core.SpawnBlocking(func() loaded {
		preferences, err := core.GoPreferencesLoad(core.GoPreferencesPath())
		return loaded{preferences: preferences, err: err}
	}).Join(ctx)
	if err != nil {
		return nil, l10n.Errorf("load project workspace bindings task failed: %w", err)
	}
	if read.err != nil {
		return nil, read.err
	}
	preferences := read.preferences
	if boundID == nil {
		if binding := preferences.Workspace(directory); binding != nil {
			id := binding.WorkspaceID
			boundID = &id
		}
	}
	boundElsewhere := map[string]struct{}{}
	for _, binding := range preferences.Workspaces() {
		if filepath.Clean(binding.Directory) != filepath.Clean(directory) {
			boundElsewhere[binding.WorkspaceID] = struct{}{}
		}
	}
	return directoryWorkspace(
		workspaces,
		boundID,
		core.GoPreferencesWorkspaceName(directory),
		workspaceNameForDirectory(directory),
		boundElsewhere,
	), nil
}

// savedWorkspaceModes is every project folder's remembered fast-start mode.
func savedWorkspaceModes() ([]tui.GoMode, error) {
	preferences, err := core.GoPreferencesLoad(core.GoPreferencesPath())
	if err != nil {
		return nil, err
	}
	var modes []tui.GoMode
	for _, binding := range preferences.Workspaces() {
		workspaceID := binding.WorkspaceID
		var lastSessionID *string
		if binding.LastSessionID != nil {
			id := *binding.LastSessionID
			lastSessionID = &id
		}
		modes = append(modes, tui.GoMode{
			WorkspaceID:   &workspaceID,
			LastSessionID: lastSessionID,
			Directory:     binding.Directory,
			Recipe:        preferences.Recipe(binding.Directory),
			SaveAsDefault: false,
			Simple:        false,
		})
	}
	return modes, nil
}

// resolveGoRecipe is go.rs's resolve_recipe: a saved fast-start recipe made
// ready to launch from directory. Blocking: a container target asks the
// daemon for the directory's quick bundle.
func resolveGoRecipe(config *core.Config, directory string, recipe core.GoRecipe) (core.GoRecipe, error) {
	// The settings key is whatever `[keys]` says it is, so the advice names
	// the binding in force rather than a key that may have been rebound.
	settings := l10n.T("Settings")
	if labels := config.Keybinds().Labels(core.KeyActionOpenSettings); len(labels) > 0 {
		settings = l10n.F("%s Settings", labels[0])
	}
	if _, ok := config.EnabledProfile(recipe.ProfileID); !ok {
		return core.GoRecipe{}, l10n.Errorf(
			"Saved account %s is unavailable. Use Change setup to choose an account, or %s to restore it.",
			core.RustDebugString(recipe.ProfileID), settings)
	}
	target, ok := config.Targets[recipe.TargetID]
	if !ok {
		return core.GoRecipe{}, l10n.Errorf(
			"Saved target %s is unavailable. Use Change setup or %s to restore it.",
			core.RustDebugString(recipe.TargetID), settings)
	}
	switch target.(type) {
	case core.TargetTemplateLocalBare:
		recipe.ProjectDirectory = &directory
	case core.TargetTemplateSshBare:
		if recipe.ProjectDirectory == nil {
			return core.GoRecipe{}, l10n.Errorf("Choose the remote project folder once using Change setup. A local path is not a remote path.")
		}
	default:
		recipe.ProjectDirectory = nil
		if recipe.BundleID == nil {
			// The daemon owns the configuration, and project creation is a
			// configuration write plus a catalog write. Ask it, rather than
			// creating the bundle in this client.
			bundleID, err := quickBundleForDirectory(context.Background(), directory)
			if err != nil {
				return core.GoRecipe{}, err
			}
			recipe.BundleID = &bundleID
		}
		createManagedWorktree := false
		recipe.CreateManagedWorktree = &createManagedWorktree
	}
	return recipe, nil
}

// projectDirectory is go.rs's project_directory: the folder a project command
// works on. Remote paths are opaque client input; only the daemon may inspect
// them.
func projectDirectory(path *string, command string) (string, error) {
	placement, err := core.DaemonConfigLoadPlacement(core.ConfigPath())
	if err != nil {
		return "", err
	}
	if placement.Runtime == core.DaemonRuntimeSsh {
		host := "host"
		if placement.Host != nil {
			host = *placement.Host
		}
		if path == nil {
			return "", l10n.Errorf("SSH daemon launches require an explicit remote path; use `mj %s --path /path/on/%s`", command, host)
		}
		return *path, nil
	}
	var directory string
	if path != nil {
		directory = *path
	} else {
		current, err := os.Getwd()
		if err != nil {
			return "", l10n.Errorf("read current folder: %w", err)
		}
		directory = current
	}
	canonical, err := core.Canonicalize(directory)
	if err != nil {
		return "", l10n.Errorf("open folder %s: %w", directory, err)
	}
	if info, err := os.Stat(canonical); err != nil || !info.IsDir() {
		return "", l10n.Errorf("%s is not a folder", canonical)
	}
	return canonical, nil
}

// directoryWorkspace is the workspace `mj go` opens for a folder, if one
// exists: the workspace go.json binds to the folder, one the first `mj go`
// created under its hashed name, or the one plain `mj` created and named
// after the folder (launch finding R13-10). A workspace bound to another
// folder is never borrowed, and a workspace that is only recent is not taken
// either.
func directoryWorkspace(workspaces []core.WorkspaceRecord, boundID *string, legacyName, dashboardName string, boundElsewhere map[string]struct{}) *core.WorkspaceRecord {
	if boundID != nil {
		for index := range workspaces {
			if workspaces[index].ID == *boundID {
				return &workspaces[index]
			}
		}
	}
	for index := range workspaces {
		if workspaces[index].Name == legacyName {
			return &workspaces[index]
		}
	}
	for index := range workspaces {
		entry := &workspaces[index]
		if strings.EqualFold(entry.Name, dashboardName) {
			if _, elsewhere := boundElsewhere[entry.ID]; !elsewhere {
				return entry
			}
		}
	}
	return nil
}

// availableWorkspaceName is base, or base with the first "(N)" suffix from 2
// that no taken name (compared in lower case) uses.
func availableWorkspaceName(base string, names []string) string {
	taken := map[string]struct{}{}
	for _, name := range names {
		taken[strings.ToLower(name)] = struct{}{}
	}
	if _, used := taken[strings.ToLower(base)]; !used {
		return base
	}
	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s (%d)", base, suffix)
		if _, used := taken[strings.ToLower(candidate)]; !used {
			return candidate
		}
	}
}
