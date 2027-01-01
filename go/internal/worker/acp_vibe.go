package worker

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BurntSushi/toml"
)

const vibeSessionFragment = "# Managed by Mjolnir.\ndisabled_tools = [\"ask_user_question\"]\n"

// Vibe requires workspace trust to load project instructions. Recompute it
// after a move or a launch reload, using the paths the bridge will actually see.
// Vibe resolves Windows junctions, which only core.EvalSymlinks follows.
func stageVibeProfile(spec *LaunchSpec) error {
	home, _ := core.LookupEnvironment(spec.Environment, spec.Harness.HomeEnv())
	if home == "" {
		return nil // A standalone bridge can manage its own home.
	}
	trusted, err := spec.resolvedSessionRoots(nil)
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

	// Vibe appends disabled_tools across layers. Keep our denial separate
	// so a reload can withdraw it without disturbing the user's choices.
	root, ok := spec.workerRoot()
	sessionID, _ := core.LookupEnvironment(spec.Environment, "MJ_SESSION_ID")
	if !ok || !privateStagedHome(root, sessionID, home) {
		return nil
	}
	dir := filepath.Join(home, "config.d")
	path := filepath.Join(dir, "mjolnir-session.toml")
	if !dirOrAbsent(dir) || !regularFileOrAbsent(path) {
		slog.Warn("leaving Mistral Vibe question settings unchanged because the fragment path is in use", "path", path)
		return nil
	}
	// The filename alone does not establish ownership in an existing home.
	fragment, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		if !spec.offersDecisions() {
			return nil
		}
		if err := core.AtomicWrite(path, []byte(vibeSessionFragment)); err != nil {
			return fmt.Errorf("write Mistral Vibe session configuration: %w", err)
		}
	case err != nil:
		slog.Warn("could not check ownership of the Mistral Vibe configuration fragment", "path", path, "error", err)
	case string(fragment) != vibeSessionFragment:
		slog.Warn("preserving a user-supplied Mistral Vibe configuration fragment", "path", path)
	case !spec.offersDecisions():
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove Mistral Vibe session configuration: %w", err)
		}
	}
	return nil
}
