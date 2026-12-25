// Port of mj-setup/src/setup.rs.

// Additive first-run discovery for the dashboard.

package setup

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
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
	switch r {
	case RuntimeKindBare:
		return "bare"
	case RuntimeKindPodman:
		return "podman"
	case RuntimeKindDocker:
		return "docker"
	case RuntimeKindAppleContainer:
		return "apple-container"
	}
	panic(fmt.Sprintf("unknown runtime kind %d", int(r)))
}

func (r RuntimeKind) Label() string { //l10n:ignore a container runtime's name, the same in every language
	switch r {
	case RuntimeKindBare:
		return "Bare"
	case RuntimeKindPodman:
		return "Podman"
	case RuntimeKindDocker:
		return "Docker"
	case RuntimeKindAppleContainer:
		return "Apple container"
	}
	panic(fmt.Sprintf("unknown runtime kind %d", int(r)))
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
	return r.Status == CheckStatusReady || r.Status == CheckStatusWarning
}

// The installed agent homes alone. Callers that only add profiles use this
// without probing unrelated runtimes or remote targets.
func DiscoverProfiles(executor core.CommandExecutor) []DiscoveredHome {
	var home *string
	if userHome, ok := core.UserHome(); ok {
		home = &userHome
	}
	// Rust collects these into a `BTreeMap`, so they come in harness order.
	var overrides []HarnessHomeOverride
	byKind := map[core.HarnessKind]string{}
	for _, kind := range core.HarnessKindAll {
		if !kind.DiscoveredBySetup() {
			continue
		}
		if value, ok := os.LookupEnv(kind.HomeEnv()); ok {
			path := kind.HomeFromEnvironment(value)
			overrides = append(overrides, HarnessHomeOverride{Kind: kind, Path: path})
			byKind[kind] = path
		}
	}
	homes := DiscoverHarnessHomesWithExecutor(home, overrides, executor)
	discoverInstalledHarnesses(home, byKind, &homes, executor, func(key string) bool {
		value, ok := os.LookupEnv(key)
		return ok && utf8.ValidString(value) && strings.TrimSpace(value) != ""
	})
	return homes
}

// The container runtimes on this machine alone, usable or not, so a caller
// can report why an unusable one was skipped.
func DiscoverRuntimes(executor core.CommandExecutor) []RuntimeProbe {
	platform := targets.CurrentApplePlatform(executor)
	return ProbeLocalRuntimes(executor, &platform)
}

// A configuration holding the discovered profiles and nothing else, for
// merging into an existing configuration.
func ProfilesConfig(homes []DiscoveredHome) core.Config {
	return BuildConfig(homes, nil)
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
	return BuildConfig(withoutConventionalDuplicates(existing, homes), nil)
}

func withoutConventionalDuplicates(existing *core.Config, homes []DiscoveredHome) []DiscoveredHome {
	configured := map[core.HarnessKind]struct{}{}
	for _, profile := range existing.Profiles {
		configured[profile.Kind] = struct{}{}
	}
	kept := []DiscoveredHome{}
	for _, home := range homes {
		_, alreadyConfigured := configured[home.Kind]
		if home.CodexProfile != nil || !home.Conventional || !alreadyConfigured {
			kept = append(kept, home)
		}
	}
	return kept
}

// Point each discovered profile of a harness that reads an API key (DSH's
// `DEEPSEEK_API_KEY`) at the secret of that name, when `secrets.toml` beside
// `config_path` defines it. A key exported in Mjolnir's environment needs no
// entry, but one kept only in the secrets file reaches the harness only
// through `KEY = { from_secret = "KEY" }`, and without it the detected
// profile reports itself unauthenticated.
func ReferenceSecretAPIKeys(discovered *core.Config, configPath string) {
	secrets, err := core.LoadSecrets(core.SecretsPathBeside(configPath))
	if err != nil {
		return
	}
	for id, profile := range discovered.Profiles {
		key, ok := profile.Kind.APIKeyVariable()
		if !ok {
			continue
		}
		if _, configured := profile.Environment.Sources()[key]; configured || strings.TrimSpace(secrets[key]) == "" {
			continue
		}
		sources := make(map[string]core.EnvironmentValue, len(profile.Environment.Sources())+1)
		for name, value := range profile.Environment.Sources() {
			sources[name] = value
		}
		sources[key] = core.EnvironmentValueFromSecret{Value: key}
		// Resolve as a load of the saved profile will, so discovery reports
		// the key the profile will run on, such as one saved in DSH.
		core.WithSecretResolver(core.SecretResolverBeside(configPath), func() struct{} {
			profile.Environment = core.EnvironmentFromSources(sources)
			profile.InheritProviderKey()
			return struct{}{}
		})
		discovered.Profiles[id] = profile
	}
}

// Read the concrete `Host` aliases from `~/.ssh/config`.
//
// This is a pure read: setup never runs `ssh` while discovering. `Include`
// directives are deliberately not followed, because resolving them correctly
// means reimplementing OpenSSH's glob and relative-path rules; aliases that
// live in an included file simply are not offered, and the user can still
// type a host by hand.
func DiscoverSSHHosts(home *string) []string {
	if home == nil {
		return []string{}
	}
	contents, err := os.ReadFile(filepath.Join(*home, ".ssh", "config"))
	// `read_to_string` fails on text that is not UTF-8, too.
	if err != nil || !utf8.Valid(contents) {
		return []string{}
	}
	return SSHConfigAliases(string(contents))
}

// Extract the usable `Host` aliases from SSH config text.
//
// Pattern entries (`*`, `?`, `!`) are skipped: they configure other hosts
// rather than naming one Hel could connect to.
func SSHConfigAliases(contents string) []string {
	aliases := []string{}
	for _, line := range docRustLines(contents) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		split := strings.IndexFunc(line, unicode.IsSpace)
		if split < 0 {
			continue
		}
		keyword := line[:split]
		_, size := utf8.DecodeRuneInString(line[split:])
		rest := line[split+size:]
		if !asciiEqualFold(keyword, "host") {
			continue
		}
		for _, alias := range strings.Fields(rest) {
			alias = strings.Trim(alias, `"`)
			if alias == "" || strings.ContainsAny(alias, "*?!") {
				continue
			}
			if !slices.Contains(aliases, alias) {
				aliases = append(aliases, alias)
			}
		}
	}
	return aliases
}

// A newly installed CLI may not create its profile directory until login,
// and a harness that authenticates with an API key needs no CLI at all: the
// key in the environment Mjolnir started with is its installation signal.
// Run these probes through setup's bounded, cancellable executor.
func discoverInstalledHarnesses(userHome *string, overrides map[core.HarnessKind]string, homes *[]DiscoveredHome, executor core.CommandExecutor, apiKeyIsSet func(string) bool) {
	for _, kind := range core.HarnessKindAll {
		if !kind.DiscoveredBySetup() {
			continue
		}
		if slices.ContainsFunc(*homes, func(home DiscoveredHome) bool { return home.Kind == kind }) {
			continue
		}
		var home string
		var conventional bool
		if override, ok := overrides[kind]; ok {
			home, conventional = override, false
		} else if userHome != nil {
			home, conventional = filepath.Join(*userHome, kind.DefaultHomeLeaf()), true
		} else {
			continue
		}
		if envKey, ok := kind.APIKeyVariable(); ok && apiKeyIsSet(envKey) {
			*homes = append(*homes, DiscoveredHome{Kind: kind, Path: home, Conventional: conventional, Authenticated: true})
			continue
		}
		if installed, known := HarnessCLIInstalled(kind, executor); known && installed {
			*homes = append(*homes, DiscoveredHome{Kind: kind, Path: home, Conventional: conventional})
		}
	}
}

// Whether the harness's own command answers on this machine, or `None`
// when the probe could not run (cancelled, timed out). Discovery offers a
// profile for an installed command before its first login, and a
// configured profile without a home is still present while it does.
func HarnessCLIInstalled(kind core.HarnessKind, executor core.CommandExecutor) (bool, bool) {
	probe := core.NewCommandSpec(kind.CLIBinaryName(), []string{"--version"})
	probe.Purpose = "detect installed harness before first login"
	output, err := executor.Execute(&probe)
	if err == nil {
		return output.Status == 0, true
	}
	if targets.IsMissingCommand(err) {
		return false, true
	}
	slog.Debug("installation probe unavailable", "error", alternate(err), "harness", kind.ID())
	return false, false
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
	type candidate struct {
		kind          core.HarnessKind
		path          string
		isDefaultHome bool
	}
	var candidates []candidate
	if home != nil {
		for _, kind := range core.HarnessKindAll {
			if kind.DiscoveredBySetup() {
				candidates = append(candidates, candidate{kind, filepath.Join(*home, kind.DefaultHomeLeaf()), true})
			}
		}
	}
	for _, override := range overrides {
		candidates = append(candidates, candidate{override.Kind, override.Path, false})
	}

	type seenKey struct {
		kind core.HarnessKind
		path string
	}
	seen := map[seenKey]struct{}{}
	homes := []DiscoveredHome{}
	for _, c := range candidates {
		// `HashSet::insert` runs before the directory test, as in Rust's
		// `filter(|..| seen.insert(..) && path.is_dir())`.
		key := seenKey{c.kind, strings.Join(docPathComponents(c.path), "\x00")}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		if info, err := os.Stat(c.path); err != nil || !info.IsDir() {
			continue
		}
		var overlays []string
		if c.kind == core.HarnessKindCodex {
			overlays = core.OverlayNames(c.path)
		}
		profiles := []*string{nil}
		for index := range overlays {
			profiles = append(profiles, &overlays[index])
		}
		for _, codexProfile := range profiles {
			profile := probeProfile(c.kind, c.path, codexProfile)
			homes = append(homes, DiscoveredHome{
				Kind:          c.kind,
				Path:          c.path,
				Conventional:  c.isDefaultHome,
				CodexProfile:  codexProfile,
				Authenticated: accounts.HarnessIsAuthenticatedWith(&profile, core.ProfileOnlySite(core.ThisMachineOS()), c.isDefaultHome, executor),
			})
		}
	}
	return homes
}

// A profile standing in for a home discovery found but the user has not
// configured. It carries only the provider keys a configured profile would
// inherit, so cloud backends must be configured explicitly before their
// authentication can be recognized.
func probeProfile(kind core.HarnessKind, home string, codexProfile *string) core.HarnessProfile {
	profile := core.NewHarnessProfile(kind, home)
	profile.CodexProfile = codexProfile
	profile.InheritProviderKey()
	return profile
}

// Probe the container runtimes setup can configure, reusing the doctor checks
// so an unavailable runtime carries doctor's detail and remediation.
func ProbeLocalRuntimes(executor core.CommandExecutor, platform *targets.ApplePlatform) []RuntimeProbe {
	probes := []RuntimeProbe{
		runtimeProbeFromCheck(RuntimeKindPodman, LocalPodmanRuntimeCheck(executor, platform)),
		runtimeProbeFromCheck(RuntimeKindDocker, LocalDockerRuntimeCheck(executor)),
	}
	if platform.Kind == targets.ApplePlatformMacos {
		probes = append(probes, runtimeProbeFromCheck(RuntimeKindAppleContainer, AppleContainerRuntimeCheck(platform, executor)))
	}
	return probes
}

func runtimeProbeFromCheck(kind RuntimeKind, check DoctorCheck) RuntimeProbe {
	return RuntimeProbe{Kind: kind, Status: check.Status, Detail: check.Detail, Remediation: check.Remediation}
}

// Configuration additions for installed profiles and the current repository.
func BuildConfig(homes []DiscoveredHome, repository *string) core.Config {
	config := core.DefaultConfig()
	for _, home := range homes {
		base := home.Kind.ID()
		if home.CodexProfile != nil {
			base = home.Kind.ID() + "-" + *home.CodexProfile
		}
		id := core.UniqueConfigID(config.Profiles, base)
		profile := core.NewHarnessProfile(home.Kind, home.Path)
		profile.CodexProfile = home.CodexProfile
		config.Profiles[id] = profile
	}

	if repository != nil {
		name, ok := core.ProjectSourceName(*repository)
		if !ok {
			name = "repository"
		}
		repositoryID := configID(name)
		github := *repository
		config.ReplaceBundle("current-repository", core.ProjectBundle{
			PrimaryRepo: repositoryID,
			Repositories: []core.ProjectRepository{{
				ID:          repositoryID,
				Github:      &github,
				Destination: repositoryID,
			}},
		})
	}

	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	return config
}

// The shared setup/startup template for a locally available container engine.
func LocalRuntimeTarget(runtimeArg RuntimeKind, image string) (string, core.TargetTemplate) {
	container := defaultContainerTemplate(strings.TrimSpace(image))
	switch runtimeArg {
	case RuntimeKindBare:
		return "localhost", core.TargetTemplateLocalBare{}
	case RuntimeKindPodman:
		return "podman", core.TargetTemplateLocalPodman{ContainerTemplate: container}
	case RuntimeKindDocker:
		return "docker", core.TargetTemplateLocalDocker{ContainerTemplate: container}
	case RuntimeKindAppleContainer:
		return "apple-container", core.TargetTemplateAppleContainer{ContainerTemplate: container}
	}
	panic(fmt.Sprintf("unknown runtime kind %d", int(runtimeArg)))
}

func configID(value string) string {
	var id strings.Builder
	kept := 0
	for _, character := range value {
		if kept == 64 {
			break
		}
		if (character >= '0' && character <= '9') || (character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') || character == '-' || character == '_' || character == '.' {
			id.WriteRune(character)
			kept++
		}
	}
	result := id.String()
	if result == "" || result == "." || result == ".." {
		result = "repository"
	}
	return result
}

// defaultContainerTemplate is a `ContainerTemplate` holding `image` and the
// defaults of every other field, as the Rust struct literals spell them out.
func defaultContainerTemplate(image string) core.ContainerTemplate {
	return core.ContainerTemplate{
		Image:            image,
		PullPolicy:       core.ImagePullPolicyAuto,
		Environment:      core.NewEnvironment(),
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}
}

// asciiEqualFold is Rust's `eq_ignore_ascii_case`: only A-Z fold.
func asciiEqualFold(left string, right string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := 0; index < len(left); index++ {
		a, b := left[index], right[index]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}
