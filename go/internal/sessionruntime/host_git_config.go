// Port of mj-session-runtime/src/host_git_config.rs.

// Git author identity and portable session settings from the controller host.

package sessionruntime

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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
	config, err := readHostGitConfig(func() *exec.Cmd { return exec.Command("git") })
	if err != nil {
		return nil, err
	}
	if config == nil {
		return map[string]string{}, nil
	}
	return inheritedGitSettingsOf(config.merged()), nil
}

func inheritedGitSettingsOf(entries gitConfigEntries) map[string]string {
	settings := map[string]string{}
	for key, value := range entries {
		if !slices.Contains(inheritedGitSettings, key) {
			continue
		}
		// A key with no value is Git's spelling of boolean true.
		if value == nil {
			settings[key] = "true"
		} else {
			settings[key] = *value
		}
	}
	return settings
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
	merged := make(gitConfigEntries, len(c.system)+len(c.global))
	for key, value := range c.system {
		merged[key] = value
	}
	for key, value := range c.global {
		merged[key] = value
	}
	return merged
}

// readHostGitConfig reads the host's system and global Git configuration.
// nil means Git itself is not installed. git builds a fresh command per call.
func readHostGitConfig(git func() *exec.Cmd) (*hostGitConfig, error) {
	system, err := readGitConfigScope(git(), "--system")
	if err != nil {
		return nil, err
	}
	if system == nil {
		return nil, nil
	}
	global, err := readGitConfigScope(git(), "--global")
	if err != nil {
		return nil, err
	}
	if global == nil {
		return nil, nil
	}
	return &hostGitConfig{system: system, global: global}, nil
}

// readGitConfigScope: a scope with no configuration file at all is the same
// as one that sets nothing: `--get-regexp` exits 1 for both, while `--list`
// fails on the missing file. nil means Git is not installed.
func readGitConfigScope(git *exec.Cmd, scope string) (gitConfigEntries, error) {
	git.Args = append(git.Args, "config", scope, "--includes", "--null", "--get-regexp", ".")
	output, err := core.RunWithInput(git, []byte{})
	if err != nil {
		if targets.IsMissingCommand(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read controller Git configuration: %w", err)
	}
	switch output.Status.ExitCode() {
	case 0:
		return parseGitConfigEntries(output.Stdout)
	case 1:
		return gitConfigEntries{}, nil
	default:
		return nil, fmt.Errorf("read controller Git configuration (%s) failed with status %s: %s",
			scope, client.ExitStatusDisplay(output.Status), strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
}

// parseGitConfigEntries parses `git config --null --get-regexp` output:
// `key\nvalue\0` per entry, or `key\0` for a key written without a value.
func parseGitConfigEntries(output []byte) (gitConfigEntries, error) {
	entries := gitConfigEntries{}
	start := 0
	for index := 0; index <= len(output); index++ {
		if index < len(output) && output[index] != 0 {
			continue
		}
		raw := output[start:index]
		start = index + 1
		if len(raw) == 0 {
			continue
		}
		if !utf8.Valid(raw) {
			return nil, errors.New("decode controller Git configuration: invalid UTF-8")
		}
		entry := string(raw)
		key, value := entry, (*string)(nil)
		if before, after, found := strings.Cut(entry, "\n"); found {
			key, value = before, &after
		}
		entries[asciiLower(key)] = value
	}
	return entries, nil
}

// asciiLower is Rust's `to_ascii_lowercase`: only A-Z change.
func asciiLower(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}

// ControllerGitIdentity reads the controller host's Git author identity.
// Blocking: run it from supervised background work, never on a UI loop.
func ControllerGitIdentity() (client.GitIdentity, error) {
	return hostGitIdentity(func() *exec.Cmd { return exec.Command("git") })
}

// SetControllerGitIdentity writes the author identity into the controller
// host's global Git configuration, creating the file when there is none, and
// returns the identity Git now reports. Blocking, like ControllerGitIdentity.
func SetControllerGitIdentity(name string, email string) (client.GitIdentity, error) {
	return writeGlobalGitIdentity(func() *exec.Cmd { return exec.Command("git") }, name, email)
}

func hostGitIdentity(git func() *exec.Cmd) (client.GitIdentity, error) {
	// Without Git there is no identity to set up, and asking for one would
	// only fail on save.
	config, err := readHostGitConfig(git)
	if err != nil {
		return client.GitIdentity{}, err
	}
	if config == nil {
		return client.GitIdentity{}, errors.New("Git is not installed on this host, so sessions have no commit author")
	}
	return gitIdentityFrom(config), nil
}

func gitIdentityFrom(config *hostGitConfig) client.GitIdentity {
	merged := config.merged()
	part := func(key string) *string {
		value := merged[key]
		if value == nil || strings.TrimSpace(*value) == "" {
			return nil
		}
		copied := *value
		return &copied
	}
	perDirectory := false
	for key := range config.global {
		if strings.HasPrefix(key, "includeif.") {
			perDirectory = true
			break
		}
	}
	return client.GitIdentity{
		Name:         part("user.name"),
		Email:        part("user.email"),
		PerDirectory: perDirectory,
	}
}

func writeGlobalGitIdentity(git func() *exec.Cmd, name string, email string) (client.GitIdentity, error) {
	name, err := validatedIdentityPart("name", name)
	if err != nil {
		return client.GitIdentity{}, err
	}
	email, err = validatedIdentityPart("email", email)
	if err != nil {
		return client.GitIdentity{}, err
	}
	if !strings.Contains(email, "@") {
		return client.GitIdentity{}, fmt.Errorf("Git email %s needs an @", core.RustDebugString(email))
	}
	host, err := readHostGitConfig(git)
	if err != nil {
		return client.GitIdentity{}, err
	}
	if host == nil {
		return client.GitIdentity{}, errors.New("Git is not installed on this host")
	}
	previous := host.global
	if err := writeGlobalGitSetting(git, "user.name", &name); err != nil {
		return client.GitIdentity{}, err
	}
	if err := writeGlobalGitSetting(git, "user.email", &email); err != nil {
		// Put the name back so a failed save never leaves a new name
		// beside the old email.
		restored := previous["user.name"]
		if restore := writeGlobalGitSetting(git, "user.name", restored); restore != nil {
			return client.GitIdentity{}, fmt.Errorf("and restoring the previous Git user.name failed: %v: %w", restore, err)
		}
		return client.GitIdentity{}, err
	}
	identity, err := hostGitIdentity(git)
	if err != nil {
		return client.GitIdentity{}, err
	}
	if identity.Name == nil || *identity.Name != name || identity.Email == nil || *identity.Email != email {
		reportedName, reportedEmail := "no name", "no email"
		if identity.Name != nil {
			reportedName = *identity.Name
		}
		if identity.Email != nil {
			reportedEmail = *identity.Email
		}
		return client.GitIdentity{}, fmt.Errorf(
			"Git saved the identity but reports %s <%s>; a system or included setting overrides it",
			reportedName, reportedEmail)
	}
	return identity, nil
}

// writeGlobalGitSetting sets a global key, or removes it when value is nil.
func writeGlobalGitSetting(git func() *exec.Cmd, key string, value *string) error {
	command := git()
	command.Args = append(command.Args, "config", "--global")
	if value != nil {
		command.Args = append(command.Args, "--replace-all", "--", key, *value)
	} else {
		command.Args = append(command.Args, "--unset-all", "--", key)
	}
	output, err := core.RunWithInput(command, []byte{})
	if err != nil {
		return fmt.Errorf("set Git %s: %w", key, err)
	}
	// Exit 5 from --unset-all means the key was already absent.
	unsetAbsent := value == nil && output.Status.ExitCode() == 5
	if !output.Status.Success() && !unsetAbsent {
		return fmt.Errorf("set Git %s failed with status %s: %s",
			key, client.ExitStatusDisplay(output.Status), strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return nil
}

func validatedIdentityPart(label string, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("Git %s cannot be empty", label)
	}
	// Git strips angle brackets and line breaks from author fields, so a
	// value containing them would not be the identity the user typed.
	if strings.ContainsAny(value, "<>") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("Git %s cannot contain angle brackets or control characters", label)
	}
	return value, nil
}
