// Port of mj-setup/src/setup.rs.

// Additive first-run discovery for the dashboard.

package setup

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type DiscoveredHome struct {
	Kind core.HarnessKind
	Path string
	// The harness's conventional home rather than one named by its own home
	// variable. Automatic detection leaves a conventional home alone once
	// that harness already has a profile: a managed launch can create the
	// directory without the user installing a second copy.
	Conventional bool
	// A Codex profile overlay in this home, `<path>/<name>.config.toml`.
	// Every overlay is offered as a profile of its own beside the home.
	CodexProfile  *string
	Authenticated bool
}

type RuntimeKind int

const (
	// The harness runs directly on the machine, under a worker.
	RuntimeKindBare RuntimeKind = iota
	RuntimeKindPodman
	RuntimeKindDocker
	RuntimeKindAppleContainer
)

// The kind as a runtime stores it, as `runtime_kind_name` answers for a
// configured runtime.
func (r RuntimeKind) Name() string {
	panic("unported: mj-setup/src/setup.rs RuntimeKind::name")
}

func (r RuntimeKind) Label() string {
	panic("unported: mj-setup/src/setup.rs RuntimeKind::label")
}

type RuntimeProbe struct {
	Kind   RuntimeKind
	Status CheckStatus
	Detail string
	// The fix `mj doctor` would print for this runtime, carried through so
	// setup never invents its own remediation wording.
	Remediation *string
}

// A warning means sessions start with a caveat (for example unenforced
// cpu limits), so the runtime is offered. `mj doctor` reports the
// caveat, and each launch posts it as a notice (`verify_target`).
func (r *RuntimeProbe) Usable() bool {
	panic("unported: mj-setup/src/setup.rs RuntimeProbe::usable")
}

// The installed agent homes alone. Callers that only add profiles use this
// without probing unrelated runtimes or remote targets.
func DiscoverProfiles(executor core.CommandExecutor) []DiscoveredHome {
	panic("unported: mj-setup/src/setup.rs discover_profiles")
}

// The container runtimes on this machine alone, usable or not, so a caller
// can report why an unusable one was skipped.
func DiscoverRuntimes(executor core.CommandExecutor) []RuntimeProbe {
	panic("unported: mj-setup/src/setup.rs discover_runtimes")
}

// A configuration holding the discovered profiles and nothing else, for
// merging into an existing configuration.
func ProfilesConfig(homes []DiscoveredHome) core.Config {
	panic("unported: mj-setup/src/setup.rs profiles_config")
}

// The profiles automatic detection may add to `existing`.
//
// A harness's conventional home is created by the harness itself, including
// when Mjolnir's managed installation starts it. Once that harness has a
// profile, such a directory is not evidence of a second installation the
// user chose, so automatic detection leaves it alone. A home named by the
// harness's own environment variable, or a Codex profile overlay, is still a
// distinct installation and may add a profile. Explicit detection keeps
// using [`profiles_config`] so it can import another installation.
func AutomaticProfilesConfig(existing *core.Config, homes []DiscoveredHome) core.Config {
	panic("unported: mj-setup/src/setup.rs automatic_profiles_config")
}

func withoutConventionalDuplicates(existing *core.Config, homes []DiscoveredHome) []DiscoveredHome {
	panic("unported: mj-setup/src/setup.rs without_conventional_duplicates")
}

// Point each discovered profile of a harness that reads an API key (DSH's
// `DEEPSEEK_API_KEY`) at the secret of that name, when `secrets.toml` beside
// `config_path` defines it. A key exported in Mjolnir's environment needs no
// entry, but one kept only in the secrets file reaches the harness only
// through `KEY = { from_secret = "KEY" }`, and without it the detected
// profile reports itself unauthenticated.
func ReferenceSecretAPIKeys(discovered *core.Config, configPath string) {
	panic("unported: mj-setup/src/setup.rs reference_secret_api_keys")
}

// Read the concrete `Host` aliases from `~/.ssh/config`.
//
// This is a pure read: setup never runs `ssh` while discovering. `Include`
// directives are deliberately not followed, because resolving them correctly
// means reimplementing OpenSSH's glob and relative-path rules; aliases that
// live in an included file simply are not offered, and the user can still
// type a host by hand.
func DiscoverSSHHosts(home *string) []string {
	panic("unported: mj-setup/src/setup.rs discover_ssh_hosts")
}

// Extract the usable `Host` aliases from SSH config text.
//
// Pattern entries (`*`, `?`, `!`) are skipped: they configure other hosts
// rather than naming one Hel could connect to.
func SSHConfigAliases(contents string) []string {
	panic("unported: mj-setup/src/setup.rs ssh_config_aliases")
}

// A newly installed CLI may not create its profile directory until login,
// and a harness that authenticates with an API key needs no CLI at all: the
// key in the environment Mjolnir started with is its installation signal.
// Run these probes through setup's bounded, cancellable executor.
func discoverInstalledHarnesses(userHome *string, overrides map[core.HarnessKind]string, homes *[]DiscoveredHome, executor core.CommandExecutor, apiKeyIsSet func(string) bool) {
	panic("unported: mj-setup/src/setup.rs discover_installed_harnesses")
}

// Whether the harness's own command answers on this machine, or `None`
// when the probe could not run (cancelled, timed out). Discovery offers a
// profile for an installed command before its first login, and a
// configured profile without a home is still present while it does.
func HarnessCLIInstalled(kind core.HarnessKind, executor core.CommandExecutor) (bool, bool) {
	panic("unported: mj-setup/src/setup.rs harness_cli_installed")
}

// HarnessHomeOverride is a home a harness's own environment variable names
// (Rust's tuple `(HarnessKind, PathBuf)`). Rust takes any iterator of these,
// and `discover_profiles` passes a `BTreeMap`, so its entries come in
// harness order.
type HarnessHomeOverride struct {
	Kind core.HarnessKind
	Path string
}

func DiscoverHarnessHomesWithExecutor(home *string, overrides []HarnessHomeOverride, executor core.CommandExecutor) []DiscoveredHome {
	panic("unported: mj-setup/src/setup.rs discover_harness_homes_with_executor")
}

// A profile standing in for a home discovery found but the user has not
// configured. It carries only the provider keys a configured profile would
// inherit, so cloud backends must be configured explicitly before their
// authentication can be recognized.
func probeProfile(kind core.HarnessKind, home string, codexProfile *string) core.HarnessProfile {
	panic("unported: mj-setup/src/setup.rs probe_profile")
}

// Probe the container runtimes setup can configure, reusing the doctor checks
// so an unavailable runtime carries doctor's detail and remediation.
func ProbeLocalRuntimes(executor core.CommandExecutor, platform *targets.ApplePlatform) []RuntimeProbe {
	panic("unported: mj-setup/src/setup.rs probe_local_runtimes")
}

func runtimeProbeFromCheck(kind RuntimeKind, check DoctorCheck) RuntimeProbe {
	panic("unported: mj-setup/src/setup.rs runtime_probe_from_check")
}

// Configuration additions for installed profiles and the current repository.
func BuildConfig(homes []DiscoveredHome, repository *string) core.Config {
	panic("unported: mj-setup/src/setup.rs build_config")
}

// The shared setup/startup template for a locally available container engine.
func LocalRuntimeTarget(runtimeArg RuntimeKind, image string) (string, core.TargetTemplate) {
	panic("unported: mj-setup/src/setup.rs local_runtime_target")
}

func configID(value string) string {
	panic("unported: mj-setup/src/setup.rs config_id")
}
