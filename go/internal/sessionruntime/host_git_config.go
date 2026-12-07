// Port of mj-session-runtime/src/host_git_config.rs.

// Git author identity and portable session settings from the controller host.

package sessionruntime

import (
	"os/exec"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

// inheritedGitSettings are the Git settings a session inherits from the
// controller host, lower-case as `git config` prints them.
var inheritedGitSettings = []string{
	"diff.algorithm",
	"fetch.prune",
	"fetch.prunetags",
	"init.defaultbranch",
	"merge.conflictstyle",
	"pull.ff",
	"pull.rebase",
	"push.autosetupremote",
	"push.default",
	"rebase.autostash",
	"rerere.autoupdate",
	"rerere.enabled",
	"user.email",
	"user.name",
}

func ControllerGitSettings() (map[string]string, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs controller_git_settings")
}

func inheritedGitSettingsOf(entries gitConfigEntries) map[string]string {
	panic("unported: mj-session-runtime/src/host_git_config.rs inherited_git_settings")
}

// gitConfigEntries is one Git configuration scope: every key with its last
// value, nil for a key written without a value.
type gitConfigEntries = map[string]*string

// hostGitConfig is the host configuration a session sees outside any
// repository: the system file, then the global file, which wins.
type hostGitConfig struct {
	system gitConfigEntries
	global gitConfigEntries
}

func (c *hostGitConfig) merged() gitConfigEntries {
	panic("unported: mj-session-runtime/src/host_git_config.rs HostGitConfig::merged")
}

// readHostGitConfig reads the host's system and global Git configuration.
// nil means Git itself is not installed. git builds a fresh command per call.
func readHostGitConfig(git func() *exec.Cmd) (*hostGitConfig, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs read_host_git_config")
}

// readGitConfigScope: a scope with no configuration file at all is the same
// as one that sets nothing: `--get-regexp` exits 1 for both, while `--list`
// fails on the missing file. nil means Git is not installed.
func readGitConfigScope(git *exec.Cmd, scope string) (gitConfigEntries, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs read_git_config_scope")
}

// parseGitConfigEntries parses `git config --null --get-regexp` output:
// `key\nvalue\0` per entry, or `key\0` for a key written without a value.
func parseGitConfigEntries(output []byte) (gitConfigEntries, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs parse_git_config_entries")
}

// ControllerGitIdentity reads the controller host's Git author identity.
// Blocking: run it from supervised background work, never on a UI loop.
func ControllerGitIdentity() (client.GitIdentity, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs controller_git_identity")
}

// SetControllerGitIdentity writes the author identity into the controller
// host's global Git configuration, creating the file when there is none, and
// returns the identity Git now reports. Blocking, like ControllerGitIdentity.
func SetControllerGitIdentity(name string, email string) (client.GitIdentity, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs set_controller_git_identity")
}

func hostGitIdentity(git func() *exec.Cmd) (client.GitIdentity, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs host_git_identity")
}

func gitIdentityFrom(config *hostGitConfig) client.GitIdentity {
	panic("unported: mj-session-runtime/src/host_git_config.rs git_identity_from")
}

func writeGlobalGitIdentity(git func() *exec.Cmd, name string, email string) (client.GitIdentity, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs write_global_git_identity")
}

// writeGlobalGitSetting sets a global key, or removes it when value is nil.
func writeGlobalGitSetting(git func() *exec.Cmd, key string, value *string) error {
	panic("unported: mj-session-runtime/src/host_git_config.rs write_global_git_setting")
}

func validatedIdentityPart(label string, value string) (string, error) {
	panic("unported: mj-session-runtime/src/host_git_config.rs validated_identity_part")
}
