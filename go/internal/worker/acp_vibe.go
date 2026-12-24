package worker

import (
	"bytes"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BurntSushi/toml"
)

// Vibe requires workspace trust to load project instructions. Recompute it
// after a move or a launch reload, using the paths the bridge will actually see.
// Vibe resolves Windows junctions, which only core.EvalSymlinks follows.
func stageVibeWorkspaceTrust(spec *LaunchSpec) error {
	home, _ := core.LookupEnvironment(spec.Environment, spec.Harness.HomeEnv())
	if home == "" {
		return nil // A standalone bridge can manage its own home.
	}
	trusted, err := vibeWorkspaceRoots(spec)
	if err != nil {
		return err
	}
	var body bytes.Buffer
	if err := toml.NewEncoder(&body).Encode(map[string][]string{"trusted": trusted}); err != nil {
		return fmt.Errorf("encode Mistral Vibe workspace trust: %w", err)
	}
	if err := core.AtomicWrite(filepath.Join(home, "trusted_folders.toml"), body.Bytes()); err != nil {
		return fmt.Errorf("write Mistral Vibe workspace trust: %w", err)
	}
	return nil
}

// vibeWorkspaceRoots are the session's workspace directories as Vibe resolves
// them, the working directory first.
func vibeWorkspaceRoots(spec *LaunchSpec) ([]string, error) {
	resolve := func(directory string) (string, error) {
		absolute, err := core.AbsolutePath(directory)
		if err != nil {
			return "", err
		}
		return core.EvalSymlinks(absolute)
	}
	cwd, err := resolve(spec.Cwd)
	if err != nil {
		return nil, fmt.Errorf("resolve Mistral Vibe workspace %q: %w", spec.Cwd, err)
	}
	roots := []string{cwd}
	for _, directory := range spec.AdditionalDirectories {
		path := directory
		if !filepath.IsAbs(path) {
			path = core.Join(spec.Cwd, path)
		}
		resolved, err := resolve(path)
		if err != nil {
			slog.Warn("Mistral Vibe will not read instructions in an unresolved additional workspace directory",
				"directory", directory, "error", err)
			continue
		}
		if !slices.Contains(roots, resolved) {
			roots = append(roots, resolved)
		}
	}
	return roots, nil
}
