package worker

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BurntSushi/toml"
)

// Vibe requires workspace trust to load project instructions. Recompute it
// after a move or a launch reload, using the paths the bridge will actually see.
func stageVibeWorkspaceTrust(spec *LaunchSpec) error {
	home, _ := core.LookupEnvironment(spec.Environment, spec.Harness.HomeEnv())
	if home == "" {
		return nil // A standalone bridge can manage its own home.
	}
	var trusted []string
	for _, directory := range append([]string{spec.Cwd}, spec.AdditionalDirectories...) {
		if !filepath.IsAbs(directory) && directory != spec.Cwd {
			directory = core.Join(spec.Cwd, directory)
		}
		absolute, err := core.AbsolutePath(directory)
		if err != nil {
			return fmt.Errorf("locate Mistral Vibe workspace %q: %w", directory, err)
		}
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			return fmt.Errorf("resolve Mistral Vibe workspace %q: %w", directory, err)
		}
		if !slices.Contains(trusted, resolved) {
			trusted = append(trusted, resolved)
		}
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
