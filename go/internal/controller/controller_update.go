// Port of mj-controller/src/controller/update.rs.

// Install-aware startup update checks for `mj`.
//
// Mjolnir reaches users through several channels — the curl release
// installer, the npm package, the Homebrew tap, and crates.io — and each
// channel publishes its "latest" somewhere else. This module decides how
// the running binary was installed, asks that channel whether a newer
// release exists, and (in CheckPromptAndApply) asks the user before changing
// anything. npm and Homebrew upgrades delegate to the package manager;
// release installs self-replace; cargo and npx installs only print the
// command, because a live `cargo install` rebuild or a nested `npx` run is
// not something to start from inside mj.

package controller

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/charmbracelet/x/term"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// StartupUpdateNotice is what the startup update check leaves for the
// dashboard's notice bar.
//
//sumtype:decl
type StartupUpdateNotice interface{ isStartupUpdateNotice() }

// StartupUpdateNoticeAvailable says a newer release can be installed.
type StartupUpdateNoticeAvailable struct{ Text string }

// StartupUpdateNoticeFailed says the check or the upgrade failed.
type StartupUpdateNoticeFailed struct{ Text string }

func (StartupUpdateNoticeAvailable) isStartupUpdateNotice() {}
func (StartupUpdateNoticeFailed) isStartupUpdateNotice()    {}

const latestReleaseURL = "https://api.github.com/repos/BrokkAi/mjolnir/releases/latest"

const npmLatestURL = "https://registry.npmjs.org/@brokkai%2Fmjolnir/latest"

const homebrewFormulaURL = "https://raw.githubusercontent.com/BrokkAi/homebrew-tap/main/Formula/mjolnir.rb"

const binName = "mj"

const windowsBinName = "mj.exe"

const voiceWorkerName = "mj-voice-worker"

const updateLockName = ".mj-self-update.lock"

// Shared with install.ps1, which also sweeps these files.
const replacedPrefix = ".mj-replaced-"

const npmManagedEnv = "MJOLNIR_MANAGED_BY_NPM"

const npxManagedEnv = "MJOLNIR_MANAGED_BY_NPX"

const homebrewManagedEnv = "MJOLNIR_MANAGED_BY_HOMEBREW"

const noUpdateCheckEnv = "MJOLNIR_NO_UPDATE_CHECK"

const installScriptURL = "https://raw.githubusercontent.com/BrokkAi/mjolnir/master/install.sh"

// The endpoints a channel consults, grouped so loopback tests can point
// every fetch at a local server instead of the real registries.
type updateSources struct {
	latestRelease   string
	npmLatest       string
	homebrewFormula string
	cargoIndex      string
}

// Rust: `Default::default` for `UpdateSources`.
func defaultUpdateSources() updateSources {
	return updateSources{
		latestRelease:   latestReleaseURL,
		npmLatest:       npmLatestURL,
		homebrewFormula: homebrewFormulaURL,
		cargoIndex:      cargoIndexURL,
	}
}

// How the running `mj` binary was installed. Decides both where the latest
// version is published and who is allowed to replace the binary: package
// managers own their trees, so upgrades there run the manager's own
// command, while a release install can be replaced in place.
//
//sumtype:decl
type InstallMethod interface{ isInstallMethod() }

type InstallMethodNpm struct{}

type InstallMethodNpx struct{}

type InstallMethodHomebrew struct{}

type InstallMethodCargo struct {
	VoiceWorker bool
}

type InstallMethodDirect struct{}

func (InstallMethodNpm) isInstallMethod()      {}
func (InstallMethodNpx) isInstallMethod()      {}
func (InstallMethodHomebrew) isInstallMethod() {}
func (InstallMethodCargo) isInstallMethod()    {}
func (InstallMethodDirect) isInstallMethod()   {}

// installMethodDebug is `InstallMethod`'s derived Debug.
func installMethodDebug(method InstallMethod) string {
	switch method := method.(type) {
	case InstallMethodNpm:
		return "Npm"
	case InstallMethodNpx:
		return "Npx"
	case InstallMethodHomebrew:
		return "Homebrew"
	case InstallMethodCargo:
		return fmt.Sprintf("Cargo { voice_worker: %t }", method.VoiceWorker)
	case InstallMethodDirect:
		return "Direct"
	}
	panic(fmt.Sprintf("unknown install method %T", method))
}

// Detects the install method from the launcher-declared environment
// markers, falling back to executable-path forensics. The markers are
// set by `npm/launcher/mj.js` and the Homebrew formula's wrapper script.
// Rust: `InstallMethod::current`.
func installMethodCurrent() InstallMethod {
	var exe *string
	if executable, err := os.Executable(); err == nil {
		exe = &executable
	}
	return installMethodDetect(os.LookupEnv, exe)
}

// Rust: `InstallMethod::detect`.
func installMethodDetect(env func(string) (string, bool), exe *string) InstallMethod {
	if _, ok := env(npxManagedEnv); ok {
		return InstallMethodNpx{}
	}
	if _, ok := env(npmManagedEnv); ok {
		return InstallMethodNpm{}
	}
	if _, ok := env(homebrewManagedEnv); ok {
		return InstallMethodHomebrew{}
	}
	if exe == nil {
		return InstallMethodDirect{}
	}
	return installMethodFromExe(*exe, core.PackageVersion)
}

// The command a person would run to upgrade through this channel. Used
// verbatim for the notice-only channels and as the basis for the
// delegated upgrade of npm and Homebrew.
// Rust: `InstallMethod::update_command`.
func installMethodUpdateCommand(self InstallMethod) (string, bool) {
	switch self := self.(type) {
	case InstallMethodNpm:
		return "npm install -g @brokkai/mjolnir@latest", true
	case InstallMethodNpx:
		return "npx -y @brokkai/mjolnir@latest", true
	case InstallMethodHomebrew:
		return "brew upgrade --formula brokkai/tap/mjolnir", true
	case InstallMethodCargo:
		if self.VoiceWorker {
			return "cargo install --locked brokk-mjolnir brokk-mj-voice-worker", true
		}
		return "cargo install --locked brokk-mjolnir", true
	case InstallMethodDirect:
		return "", false
	}
	panic(fmt.Sprintf("unknown install method %T", self))
}

// Rust: `InstallMethod::channel_name`.
func installMethodChannelName(self InstallMethod) string {
	switch self.(type) {
	case InstallMethodNpm, InstallMethodNpx:
		return "npm"
	case InstallMethodHomebrew:
		return "Homebrew"
	case InstallMethodCargo:
		return "crates.io"
	case InstallMethodDirect:
		return "GitHub Releases"
	}
	panic(fmt.Sprintf("unknown install method %T", self))
}

func installMethodFromExe(exePath string, currentVersion string) InstallMethod {
	if isHomebrewExecutable(exePath) {
		return InstallMethodHomebrew{}
	}
	if isNpmBundleExecutable(exePath) {
		return InstallMethodNpm{}
	}
	installRoot, ok := cargoInstallRoot(exePath, currentVersion)
	if !ok {
		return InstallMethodDirect{}
	}
	return InstallMethodCargo{
		VoiceWorker: cargoInstallRecorded(installRoot, "brokk-mj-voice-worker", nil, voiceWorkerName),
	}
}

func isHomebrewExecutable(exePath string) bool {
	components := pathTextComponents(exePath)
	for index := 0; index+1 < len(components); index++ {
		if components[index] == "Cellar" && components[index+1] == "mjolnir" {
			return true
		}
	}
	return false
}

// Recognizes an npm bundle binary even when the launcher's marker is
// missing: without this, an env-less npm install would be misread as a
// direct install and the self-replace path would write inside
// `node_modules`, corrupting npm's package database.
func isNpmBundleExecutable(exePath string) bool {
	components := pathTextComponents(exePath)
	for index := 0; index+1 < len(components); index++ {
		if components[index] == "node_modules" && components[index+1] == "@brokkai" {
			return true
		}
	}
	return false
}

func pathTextComponents(exePath string) []string {
	var components []string
	for _, component := range core.PathComponents(exePath) {
		if utf8.ValidString(component) {
			components = append(components, component)
		}
	}
	return components
}

func cargoInstallRoot(exePath string, currentVersion string) (string, bool) {
	canonicalExe, err := core.Canonicalize(exePath)
	if err != nil {
		return "", false
	}
	binDir, ok := core.HostPathParent(canonicalExe)
	if !ok {
		return "", false
	}
	if name, ok := core.HostPathFileName(binDir); !ok || name != "bin" {
		return "", false
	}
	installRoot, ok := core.HostPathParent(binDir)
	if !ok {
		return "", false
	}
	if !cargoInstallRecorded(installRoot, "brokk-mjolnir", &currentVersion, binName) {
		return "", false
	}
	return installRoot, true
}

func cargoInstallRecorded(installRoot string, pkg string, version *string, binaryArg string) bool {
	return cargoJSONInstallRecorded(installRoot, pkg, version, binaryArg) ||
		cargoTOMLInstallRecorded(installRoot, pkg, version, binaryArg)
}

func cargoJSONInstallRecorded(installRoot string, pkg string, version *string, binaryArg string) bool {
	raw, err := os.ReadFile(core.PathPush(installRoot, ".crates2.json"))
	if err != nil || !utf8.Valid(raw) {
		return false
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return false
	}
	installs, ok := manifest["installs"].(map[string]any)
	if !ok {
		return false
	}
	for source, record := range installs {
		if !cargoSourceMatches(source, pkg, version) {
			continue
		}
		recorded, ok := record.(map[string]any)
		if !ok {
			continue
		}
		bins, ok := recorded["bins"].([]any)
		if !ok {
			continue
		}
		names := func(yield func(string) bool) {
			for _, name := range bins {
				if text, ok := name.(string); ok && !yield(text) {
					return
				}
			}
		}
		if cargoBinsContain(names, binaryArg) {
			return true
		}
	}
	return false
}

func cargoTOMLInstallRecorded(installRoot string, pkg string, version *string, binaryArg string) bool {
	raw, err := os.ReadFile(core.PathPush(installRoot, ".crates.toml"))
	if err != nil || !utf8.Valid(raw) {
		return false
	}
	var manifest map[string]any
	if _, err := toml.Decode(string(raw), &manifest); err != nil {
		return false
	}
	installs, ok := manifest["v1"].(map[string]any)
	if !ok {
		return false
	}
	for source, recorded := range installs {
		if !cargoSourceMatches(source, pkg, version) {
			continue
		}
		bins, ok := recorded.([]any)
		if !ok {
			continue
		}
		names := func(yield func(string) bool) {
			for _, name := range bins {
				if text, ok := name.(string); ok && !yield(text) {
					return
				}
			}
		}
		if cargoBinsContain(names, binaryArg) {
			return true
		}
	}
	return false
}

func cargoBinsContain(names iter.Seq[string], binaryArg string) bool {
	for name := range names {
		if name == binaryArg {
			return true
		}
		if stem, ok := strings.CutSuffix(name, ".exe"); ok && stem == binaryArg {
			return true
		}
	}
	return false
}

func cargoSourceMatches(source string, pkg string, version *string) bool {
	rest, ok := strings.CutPrefix(source, pkg)
	if !ok {
		return false
	}
	rest, ok = strings.CutPrefix(rest, " ")
	if !ok {
		return false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return false
	}
	return version == nil || fields[0] == *version
}

// An upgrade that the running process can perform itself: the release
// archive and its checksum sidecar, ready to download.
type updateInfo struct {
	version semverVersion
	tag     string
	// implementation is the build the archive holds: the running one for an
	// upgrade, the other one for a switch.
	implementation core.Implementation
	asset          releaseAsset
	checksumAsset  releaseAsset
}

// What a channel reports. `Managed` upgrades delegate to the package
// manager; `Direct` upgrades replace the running binary from the release
// archive. `Switch` installs the other build because Settings ask for it,
// and `SwitchUnavailable` says why that cannot happen yet.
//
//sumtype:decl
type availableUpdate interface{ isAvailableUpdate() }

type availableUpdateManaged struct {
	version semverVersion
	method  InstallMethod
}

type availableUpdateDirect struct {
	value updateInfo
}

type availableUpdateSwitch struct {
	value updateInfo
}

type availableUpdateSwitchUnavailable struct {
	notice string
}

func (availableUpdateManaged) isAvailableUpdate()           {}
func (availableUpdateDirect) isAvailableUpdate()            {}
func (availableUpdateSwitch) isAvailableUpdate()            {}
func (availableUpdateSwitchUnavailable) isAvailableUpdate() {}

// Rust derives: Debug, Clone, Deserialize, PartialEq, Eq
type gitHubRelease struct {
	TagName string         `json:"tag_name"`
	Assets  []releaseAsset `json:"assets" serde:"default"`
}

func (r *gitHubRelease) UnmarshalJSON(data []byte) error {
	type plain gitHubRelease
	return core.SerdeDecodeStruct(data, (*plain)(r), false)
}

// Rust derives: Debug, Clone, Deserialize, PartialEq, Eq
type releaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

func (a *releaseAsset) UnmarshalJSON(data []byte) error {
	type plain releaseAsset
	return core.SerdeDecodeStruct(data, (*plain)(a), false)
}

// Rust derives: Debug, Deserialize
type npmLatest struct {
	Version string `json:"version"`
}

func (n *npmLatest) UnmarshalJSON(data []byte) error {
	type plain npmLatest
	return core.SerdeDecodeStruct(data, (*plain)(n), false)
}

type platform struct {
	osFamily   string
	arch       string
	rustTarget string
}

// Fetches what the running install's channel offers: the newest release of
// the wanted build when that is not the running one and the channel can
// install it, otherwise an upgrade of the running build, or `None` when the
// channel is not ahead of the running version.
func latestUpdate(ctx context.Context, sources *updateSources, method InstallMethod, running, wanted core.Implementation) (availableUpdate, error) {
	current, err := parseVersion(core.PackageVersion)
	if err != nil {
		return nil, fmt.Errorf("parse current version %s: %w", core.PackageVersion, err)
	}
	if method == (InstallMethodDirect{}) {
		release, err := fetchLatestRelease(ctx, sources)
		if err != nil {
			return nil, fmt.Errorf("fetch latest mj release: %w", err)
		}
		hostPlatform, err := currentPlatform()
		if err != nil {
			return nil, err
		}
		return updateFromRelease(&release, current, &hostPlatform, running, wanted)
	}
	latest, err := fetchLatestManagedVersion(ctx, sources, method)
	if err != nil {
		return nil, err
	}
	if semverCompare(latest, current) > 0 {
		return availableUpdateManaged{version: latest, method: method}, nil
	}
	if wanted != running {
		if !running.CanSwitchTo(wanted) {
			return availableUpdateSwitchUnavailable{notice: oneWaySwitchNotice(running, wanted, current)}, nil
		}
		return availableUpdateSwitchUnavailable{notice: managedSwitchNotice(running, wanted, method)}, nil
	}
	return nil, nil
}

// oneWaySwitchNotice says why an install that runs the Go build stays on it
// when Settings ask for the Rust one (core.Implementation.CanSwitchTo).
func oneWaySwitchNotice(running, wanted core.Implementation, current semverVersion) string {
	return fmt.Sprintf(
		"Settings ask for the %s build, but the move to the %s build is one way: it upgraded the store, "+
			"and the %s build cannot open it. mj %s stays on the %s build; clear Implementation under Settings, Advanced.",
		wanted.Label(), running.Label(), wanted.Label(), current, running.Label())
}

// Why a package-manager install cannot switch builds, and how to get the
// other one. npm and Homebrew own their files, so mj never replaces them.
func managedSwitchNotice(running, wanted core.Implementation, method InstallMethod) string {
	return fmt.Sprintf(
		"Settings ask for the %s build, but this mj came from %s, which installs only the %s build. "+
			"Install the %s build with: curl -fsSL %s | MJOLNIR_IMPLEMENTATION=%s bash",
		wanted.Label(), installMethodChannelName(method), running.Label(), wanted.Label(), installScriptURL,
		string(wanted))
}

// The line printed before a switch downloads anything.
func switchAnnouncement(update *updateInfo, running core.Implementation, currentVersion string) string {
	return fmt.Sprintf("mj: Settings ask for the %s build; replacing mj %s (%s) with mj %s (%s).",
		update.implementation.Label(), currentVersion, running.Label(), update.version, update.implementation.Label())
}

// What a direct install does with the newest release: switch to the wanted
// build when Settings ask for the other one and the release carries it,
// otherwise upgrade the running build. A switch never goes to an older
// release: that would downgrade the daemon and store.
func updateFromRelease(release *gitHubRelease, current semverVersion, platform *platform, running, wanted core.Implementation) (availableUpdate, error) {
	unavailable := ""
	if wanted != running {
		latest, err := parseVersion(release.TagName)
		if err != nil {
			return nil, fmt.Errorf("parse release tag %s: %w", release.TagName, err)
		}
		staying := fmt.Sprintf("mj %s stays on the %s build", current, running.Label())
		if !running.CanSwitchTo(wanted) {
			unavailable = oneWaySwitchNotice(running, wanted, current)
		} else if _, published := releaseArchiveName(wanted, release.TagName, platform); !published {
			unavailable = fmt.Sprintf("Settings ask for the %s build, which is not published for %s/%s; %s.",
				wanted.Label(), platform.osFamily, platform.arch, staying)
		} else if semverCompare(latest, current) < 0 {
			unavailable = fmt.Sprintf("Settings ask for the %s build, but the newest release (%s) is older than this mj; %s.",
				wanted.Label(), release.TagName, staying)
		} else {
			asset, checksumAsset, found, err := releaseArchive(release, wanted, platform)
			if err != nil {
				return nil, err
			}
			if found {
				return availableUpdateSwitch{value: updateInfo{
					version:        latest,
					tag:            release.TagName,
					implementation: wanted,
					asset:          asset,
					checksumAsset:  checksumAsset,
				}}, nil
			}
			unavailable = fmt.Sprintf("Settings ask for the %s build, but release %s has none for %s/%s; %s until a release does.",
				wanted.Label(), release.TagName, platform.osFamily, platform.arch, staying)
		}
	}
	// Upgrading the running build meanwhile keeps it current; the restarted
	// build asks again and reports why the switch is still waiting.
	info, found, err := updateInfoFromRelease(release, current, platform, running)
	if err != nil {
		return nil, err
	}
	if found {
		return availableUpdateDirect{value: info}, nil
	}
	if unavailable != "" {
		return availableUpdateSwitchUnavailable{notice: unavailable}, nil
	}
	return nil, nil
}

func fetchLatestRelease(ctx context.Context, sources *updateSources) (gitHubRelease, error) {
	urlArg := sources.latestRelease
	clientArg, err := httpClient(5 * time.Second)
	if err != nil {
		return gitHubRelease{}, err
	}
	response, err := httpGet(ctx, clientArg, urlArg, nil)
	if err != nil {
		return gitHubRelease{}, fmt.Errorf("GET %s: %w", urlArg, err)
	}
	if isGithubAPIURL(urlArg) {
		if _, limited := core.GithubRateLimitRetryAt(response.StatusCode, response.Header, time.Now().UTC()); limited {
			anonymousStatus := response.StatusCode
			_ = response.Body.Close()
			response, err = retryWithGithubCredential(ctx, clientArg, urlArg, anonymousStatus)
			if err != nil {
				return gitHubRelease{}, err
			}
		}
	}
	body, err := successText(ctx, urlArg, response)
	if err != nil {
		return gitHubRelease{}, err
	}
	var release gitHubRelease
	if err := decodeJSONText(body, &release); err != nil {
		return gitHubRelease{}, fmt.Errorf("parse release body: %w", err)
	}
	return release, nil
}

// Whether `url` is GitHub's API over HTTPS, the only place the user's GitHub
// credential may be sent.
func isGithubAPIURL(urlArg string) bool {
	parsed, err := url.Parse(urlArg)
	return err == nil && parsed.Scheme == "https" && strings.ToLower(parsed.Hostname()) == "api.github.com"
}

// Anonymous GitHub API calls share a limit of 60 an hour per IP address,
// which a shared NAT exhausts quickly. Only a lookup that limit refused
// borrows the credential the daemon uses (`GH_TOKEN`, `GITHUB_TOKEN`, or the
// GitHub CLI login): an ordinary launch never runs `gh`, and a stale token
// cannot break a check that works without one. The token goes in a header
// marked sensitive, never in a URL, an error, or a log line.
func retryWithGithubCredential(ctx context.Context, clientArg *http.Client, urlArg string, anonymousStatus int) (*http.Response, error) {
	credential, ok := sessionruntime.ControllerGithubCredential(ctx)
	if !ok {
		return nil, fmt.Errorf("GitHub's anonymous rate limit is used up; run `gh auth login` or set GH_TOKEN so mj checks with your account (HTTP %s)", updateStatusDisplay(anonymousStatus))
	}
	source := credential.Source
	authorization := "Bearer " + credential.Token
	for index := 0; index < len(authorization); index++ {
		if (authorization[index] < 0x20 && authorization[index] != '\t') || authorization[index] > 0x7e {
			return nil, fmt.Errorf("the GitHub token from %s is not a valid header", source)
		}
	}
	response, err := httpGet(ctx, clientArg, urlArg, http.Header{"Authorization": {authorization}})
	if err != nil {
		return nil, fmt.Errorf("GET %s with the GitHub token from %s: %w", urlArg, source, err)
	}
	status := response.StatusCode
	if status == http.StatusUnauthorized {
		_ = response.Body.Close()
		return nil, fmt.Errorf("GitHub rejected the token from %s; refresh or unset it (HTTP %s)", source, updateStatusDisplay(status))
	}
	if _, limited := core.GithubRateLimitRetryAt(status, response.Header, time.Now().UTC()); limited {
		_ = response.Body.Close()
		return nil, fmt.Errorf("GitHub's rate limit is used up for the token from %s too (HTTP %s)", source, updateStatusDisplay(status))
	}
	return response, nil
}

func fetchLatestManagedVersion(ctx context.Context, sources *updateSources, method InstallMethod) (semverVersion, error) {
	switch method.(type) {
	case InstallMethodNpm, InstallMethodNpx:
		body, err := fetchText(ctx, sources.npmLatest)
		if err != nil {
			return semverVersion{}, fmt.Errorf("fetch latest npm package: %w", err)
		}
		var latest npmLatest
		if err := decodeJSONText(body, &latest); err != nil {
			return semverVersion{}, fmt.Errorf("parse npm metadata: %w", err)
		}
		version, err := parseVersion(latest.Version)
		if err != nil {
			return semverVersion{}, fmt.Errorf("parse latest npm version: %w", err)
		}
		return version, nil
	case InstallMethodHomebrew:
		body, err := fetchText(ctx, sources.homebrewFormula)
		if err != nil {
			return semverVersion{}, fmt.Errorf("fetch Homebrew formula: %w", err)
		}
		return parseHomebrewFormulaVersion(body)
	case InstallMethodCargo:
		// crates.io installs are notice-only, but the notice still needs
		// to know whether anything newer exists. The sparse index lists
		// every published version, yanked ones included-and-skipped.
		body, err := fetchText(ctx, sources.cargoIndex)
		if err != nil {
			return semverVersion{}, fmt.Errorf("fetch crates.io index entry: %w", err)
		}
		return parseCargoIndexVersion(body)
	case InstallMethodDirect:
		return semverVersion{}, errors.New("direct installs use GitHub release metadata")
	}
	panic(fmt.Sprintf("unknown install method %T", method))
}

const cargoIndexURL = "https://index.crates.io/br/ok/brokk-mjolnir"

// userAgentTransport sends every request with the `mj/<version>` user agent.
type userAgentTransport struct {
	base http.RoundTripper
}

func (t userAgentTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("User-Agent", "mj/"+core.PackageVersion)
	return t.base.RoundTrip(request)
}

func httpClient(timeout time.Duration) (*http.Client, error) {
	return &http.Client{Timeout: timeout, Transport: userAgentTransport{base: http.DefaultTransport}}, nil
}

// httpGet sends one GET with extra headers.
func httpGet(ctx context.Context, clientArg *http.Client, urlArg string, headers http.Header) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, urlArg, nil)
	if err != nil {
		return nil, err
	}
	for name, values := range headers {
		request.Header[name] = values
	}
	return clientArg.Do(request)
}

// updateStatusDisplay is reqwest's `StatusCode` Display: the code and the
// http crate's canonical reason, or `<unknown status code>`.
func updateStatusDisplay(status int) string {
	reason := http.StatusText(status)
	switch status {
	case http.StatusNonAuthoritativeInfo:
		reason = "Non Authoritative Information"
	case http.StatusRequestEntityTooLarge:
		reason = "Payload Too Large"
	case http.StatusRequestURITooLong:
		reason = "URI Too Long"
	case http.StatusRequestedRangeNotSatisfiable:
		reason = "Range Not Satisfiable"
	}
	if reason == "" {
		reason = "<unknown status code>"
	}
	return strconv.Itoa(status) + " " + reason
}

func fetchText(ctx context.Context, urlArg string) (string, error) {
	clientArg, err := httpClient(5 * time.Second)
	if err != nil {
		return "", err
	}
	response, err := httpGet(ctx, clientArg, urlArg, nil)
	if err != nil {
		return "", fmt.Errorf("GET %s: %w", urlArg, err)
	}
	return successText(ctx, urlArg, response)
}

func successText(ctx context.Context, urlArg string, response *http.Response) (string, error) {
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return "", fmt.Errorf("GET %s: HTTP %s", urlArg, updateStatusDisplay(response.StatusCode))
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", urlArg, err)
	}
	return core.LossyUTF8(body), nil
}

func parseHomebrewFormulaVersion(formula string) (semverVersion, error) {
	for _, line := range strings.Split(formula, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "version \"")
		if !ok {
			continue
		}
		raw, ok := strings.CutSuffix(rest, "\"")
		if !ok {
			continue
		}
		version, err := parseVersion(raw)
		if err != nil {
			return semverVersion{}, fmt.Errorf("parse Homebrew formula version: %w", err)
		}
		return version, nil
	}
	return semverVersion{}, errors.New("Homebrew formula has no version")
}

func parseCargoIndexVersion(index string) (semverVersion, error) {
	var latest *semverVersion
	for _, line := range strings.Split(index, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry cargoIndexEntry
		if err := decodeJSONText(line, &entry); err != nil {
			return semverVersion{}, fmt.Errorf("parse crates.io index entry: %w", err)
		}
		if entry.Yanked {
			continue
		}
		version, err := parseVersion(entry.Vers)
		if err != nil {
			return semverVersion{}, fmt.Errorf("parse crates.io package version: %w", err)
		}
		if latest == nil || semverCompare(version, *latest) > 0 {
			latest = &version
		}
	}
	if latest == nil {
		return semverVersion{}, errors.New("crates.io index has no published versions")
	}
	return *latest, nil
}

// Rust derives: Debug, Deserialize
type cargoIndexEntry struct {
	Vers   string `json:"vers"`
	Yanked bool   `json:"yanked" serde:"default"`
}

func (c *cargoIndexEntry) UnmarshalJSON(data []byte) error {
	type plain cargoIndexEntry
	return core.SerdeDecodeStruct(data, (*plain)(c), false)
}

func updateInfoFromRelease(release *gitHubRelease, current semverVersion, platform *platform, running core.Implementation) (updateInfo, bool, error) {
	latest, err := parseVersion(release.TagName)
	if err != nil {
		return updateInfo{}, false, fmt.Errorf("parse release tag %s: %w", release.TagName, err)
	}
	if semverCompare(latest, current) <= 0 {
		return updateInfo{}, false, nil
	}
	asset, checksumAsset, found, err := releaseArchive(release, running, platform)
	if err != nil {
		return updateInfo{}, false, err
	}
	if !found {
		// The Go build is published for fewer platforms, and a release can
		// leave it out when it failed its checks. Nothing newer of this
		// build exists, which is not an error.
		slog.Info(fmt.Sprintf("the newest release has no %s build for this platform", running.Label()),
			"release", release.TagName, "os", platform.osFamily, "arch", platform.arch)
		return updateInfo{}, false, nil
	}
	return updateInfo{
		version:        latest,
		tag:            release.TagName,
		implementation: running,
		asset:          asset,
		checksumAsset:  checksumAsset,
	}, true, nil
}

// releaseArchive is the archive of implementation for platform in release
// and its checksum sidecar; found is false when the release does not carry
// that build. The Rust build is published for every platform, so its
// absence is an error; the Go build's is not.
func releaseArchive(release *gitHubRelease, implementation core.Implementation, platform *platform) (asset, checksum releaseAsset, found bool, err error) {
	find := func(name string) (releaseAsset, bool) {
		index := slices.IndexFunc(release.Assets, func(candidate releaseAsset) bool { return candidate.Name == name })
		if index < 0 {
			return releaseAsset{}, false
		}
		return release.Assets[index], true
	}
	name, published := releaseArchiveName(implementation, release.TagName, platform)
	if !published {
		return releaseAsset{}, releaseAsset{}, false, nil
	}
	asset, ok := find(name)
	if !ok {
		if implementation == core.ImplementationRust {
			var available []string
			for _, asset := range release.Assets {
				if !strings.HasSuffix(asset.Name, ".sha256") {
					available = append(available, asset.Name)
				}
			}
			return releaseAsset{}, releaseAsset{}, false, fmt.Errorf("no mj archive found for target %s; available assets: %s", platform.rustTarget, strings.Join(available, ", "))
		}
		return releaseAsset{}, releaseAsset{}, false, nil
	}
	checksumName := name + ".sha256"
	checksum, ok = find(checksumName)
	if !ok {
		return releaseAsset{}, releaseAsset{}, false, fmt.Errorf("release %s is missing required checksum asset %s", release.TagName, checksumName)
	}
	return asset, checksum, true, nil
}

// releaseArchiveName is the name of implementation's archive for platform
// in the release tagged tag; published is false when that build is not
// published for the platform. Rust names end in the Rust target triple. Go
// names carry none, because every Rust updater since 2.0 and `install.sh`
// take the first `brokk-mjolnir-*` asset ending in `-<triple>.tar.gz`: a Go
// archive named that way would turn existing Rust installs into Go ones.
func releaseArchiveName(implementation core.Implementation, tag string, platform *platform) (name string, published bool) {
	switch implementation {
	case core.ImplementationRust:
		return "brokk-mjolnir-" + tag + "-" + platform.rustTarget + platformArchiveExt(platform), true
	case core.ImplementationGo:
		if !implementation.PublishedFor(platform.osFamily, platform.arch) {
			return "", false
		}
		arch := "amd64"
		if platform.arch == "aarch64" {
			arch = "arm64"
		}
		return "brokk-mjolnir-go-" + tag + "-linux-" + arch + ".tar.gz", true
	}
	return "", false
}

func platformArchiveExt(platform *platform) string {
	if platform.osFamily == "windows" {
		return ".zip"
	}
	return ".tar.gz"
}

func currentPlatform() (platform, error) {
	var arch string
	switch runtime.GOARCH {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	default:
		return platform{}, fmt.Errorf("unsupported CPU architecture: %s", rustArchName(runtime.GOARCH))
	}
	var osFamily, rustOS string
	switch runtime.GOOS {
	case "android":
		osFamily, rustOS = "android", "linux-android"
	case "darwin":
		osFamily, rustOS = "macos", "apple-darwin"
	case "linux":
		osFamily, rustOS = "linux", "unknown-linux-gnu"
	case "windows":
		osFamily, rustOS = "windows", "pc-windows-msvc"
	default:
		return platform{}, fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	return platform{osFamily: osFamily, arch: arch, rustTarget: arch + "-" + rustOS}, nil
}

// rustArchName is `std::env::consts::ARCH` for a Go architecture, as the
// unsupported-architecture message names it.
func rustArchName(goarch string) string {
	switch goarch {
	case "386":
		return "x86"
	case "ppc64", "ppc64le":
		return "powerpc64"
	case "mipsle":
		return "mips"
	case "mips64le":
		return "mips64"
	case "loong64":
		return "loongarch64"
	}
	return goarch
}

func parseVersion(raw string) (semverVersion, error) {
	version, err := semverParse(strings.TrimLeft(raw, "v"))
	if err != nil {
		return semverVersion{}, fmt.Errorf("parse version %s: %w", raw, err)
	}
	return version, nil
}

// What the startup check decided. A successful upgrade never produces a
// value: the process re-execs into the new binary.
//
//sumtype:decl
type StartupUpdateOutcome interface{ isStartupUpdateOutcome() }

// The check did not run (debug build, non-interactive, or disabled).
type StartupUpdateOutcomeSkipped struct{}

type StartupUpdateOutcomeUpToDate struct{}

// The channel only allows announcing the upgrade command; the user must
// run it themselves. Carries the announcement.
type StartupUpdateOutcomeNotified struct {
	Value string
}

type StartupUpdateOutcomeDeclined struct{}

// The check, the prompt, or the upgrade failed and this version keeps
// running. Carries the short notice; the full error is in the log.
type StartupUpdateOutcomeFailed struct {
	Value string
}

func (StartupUpdateOutcomeSkipped) isStartupUpdateOutcome()  {}
func (StartupUpdateOutcomeUpToDate) isStartupUpdateOutcome() {}
func (StartupUpdateOutcomeNotified) isStartupUpdateOutcome() {}
func (StartupUpdateOutcomeDeclined) isStartupUpdateOutcome() {}
func (StartupUpdateOutcomeFailed) isStartupUpdateOutcome()   {}

// The bar has one line, so the notice leads with the innermost cause,
// which says what went wrong and what to do; the request chain around it
// goes to the log.
// Rust: `StartupUpdateOutcome::failed`.
func startupUpdateOutcomeFailed(what string, errorArg error) StartupUpdateOutcome {
	chain := core.ErrorChain(errorArg)
	slog.Warn(what+" failed", "error", strings.Join(chain, ": "))
	return StartupUpdateOutcomeFailed{Value: fmt.Sprintf("%s failed: %s. Still running mj %s.", what, chain[len(chain)-1], core.PackageVersion)}
}

// Rust: `StartupUpdateOutcome::dashboard_notice`.
func StartupUpdateOutcomeDashboardNotice(self StartupUpdateOutcome) StartupUpdateNotice {
	switch self := self.(type) {
	case StartupUpdateOutcomeNotified:
		return StartupUpdateNoticeAvailable{Text: self.Value}
	case StartupUpdateOutcomeFailed:
		return StartupUpdateNoticeFailed{Text: self.Value}
	case StartupUpdateOutcomeSkipped, StartupUpdateOutcomeUpToDate, StartupUpdateOutcomeDeclined:
		return nil
	}
	panic(fmt.Sprintf("unknown startup update outcome %T", self))
}

// Checks the running install's channel for a newer release, asks before
// changing anything, and on consent performs the upgrade:
//
//   - npm installs run `npm install -g @brokkai/mjolnir@latest` and Homebrew
//     installs run `brew update` followed by
//     `brew upgrade --formula brokkai/tap/mjolnir`; mj never writes into
//     `node_modules` or the Cellar itself, because those trees belong to the
//     package managers.
//   - release installs download the archive, verify its SHA-256 sidecar,
//     update the controller and every bundled application helper, and restart.
//   - npx and cargo installs are notice-only.
//
// When Settings ask for the other build (`advanced.implementation`), a
// release install switches to that build of the newest release without
// asking, because the setting is the person's answer; the restarted build's
// ordinary startup then replaces the daemon, being the newer file of the
// same release. Package-manager installs say how to install it instead.
//
// Runs on every interactive startup before the daemon or dashboard starts.
// The version fetch is time-boxed, and interactive package-manager runs share
// the terminal like any foreground command, so this must never be called
// from a UI render path.
func CheckPromptAndApply(ctx context.Context) StartupUpdateOutcome {
	// Developers running development builds upgrade those builds themselves.
	if _, disabled := os.LookupEnv(noUpdateCheckEnv); core.IsDevelopmentBuild() ||
		!term.IsTerminal(os.Stdin.Fd()) || !term.IsTerminal(os.Stdout.Fd()) || disabled {
		return StartupUpdateOutcomeSkipped{}
	}
	method := installMethodCurrent()
	wanted := configuredImplementation()
	sources := defaultUpdateSources()
	update, err := latestUpdate(ctx, &sources, method, core.RunningImplementation, wanted)
	if err != nil {
		// A broken check must never keep someone out of mj.
		return startupUpdateOutcomeFailed("Update check", err)
	}
	if update == nil {
		return StartupUpdateOutcomeUpToDate{}
	}
	sshHost, hasSSHHost := configuredSSHDaemonHost()
	var sshHostArg *string
	if hasSSHHost {
		sshHostArg = &sshHost
	}
	switch update := update.(type) {
	case availableUpdateDirect:
		accepted, err := promptForUpdate(update.value.version, InstallMethodDirect{}, sshHostArg)
		if err != nil {
			return startupUpdateOutcomeFailed("Upgrade prompt", err)
		}
		if !accepted {
			return StartupUpdateOutcomeDeclined{}
		}
		// The success path restarts and never returns; reaching the end
		// means the upgrade failed and the current process lives on.
		if err := downloadApplyAndRestart(ctx, &update.value); err != nil {
			return startupUpdateOutcomeFailed("Upgrade", err)
		}
		return StartupUpdateOutcomeSkipped{}
	case availableUpdateSwitch:
		// The setting answers for the build, not for a newer release: a
		// daemon over SSH must be upgraded too before this client can
		// connect to it, so that case asks first as any upgrade does.
		current, err := parseVersion(core.PackageVersion)
		newer := err != nil || semverCompare(update.value.version, current) > 0
		if sshHostArg != nil && newer {
			accepted, err := promptForUpdate(update.value.version, InstallMethodDirect{}, sshHostArg)
			if err != nil {
				return startupUpdateOutcomeFailed("Upgrade prompt", err)
			}
			if !accepted {
				return StartupUpdateOutcomeDeclined{}
			}
		}
		fmt.Println(switchAnnouncement(&update.value, core.RunningImplementation, core.PackageVersion))
		if err := downloadApplyAndRestart(ctx, &update.value); err != nil {
			return startupUpdateOutcomeFailed(fmt.Sprintf("Switching to the %s build", update.value.implementation.Label()), err)
		}
		return StartupUpdateOutcomeSkipped{}
	case availableUpdateSwitchUnavailable:
		return StartupUpdateOutcomeNotified{Value: update.notice}
	case availableUpdateManaged:
		switch update.method.(type) {
		case InstallMethodNpm, InstallMethodHomebrew:
			accepted, err := promptForUpdate(update.version, update.method, sshHostArg)
			if err != nil {
				return startupUpdateOutcomeFailed("Upgrade prompt", err)
			}
			if !accepted {
				return StartupUpdateOutcomeDeclined{}
			}
			target, err := runManagedUpgrade(update.version, update.method)
			if err == nil {
				err = restartCurrentProcess(target)
			}
			if err != nil {
				return startupUpdateOutcomeFailed("Upgrade", err)
			}
			return StartupUpdateOutcomeSkipped{}
		case InstallMethodNpx, InstallMethodCargo:
			notice, ok := managedUpdateNotice(update.version, update.method, core.PackageVersion, sshHostArg)
			if !ok {
				panic("notice-only channels have an update command")
			}
			return StartupUpdateOutcomeNotified{Value: notice}
		case InstallMethodDirect:
			panic("direct installs never report managed updates")
		}
		panic(fmt.Sprintf("unknown install method %T", update.method))
	}
	panic(fmt.Sprintf("unknown update %T", update))
}

// configuredImplementation is the build Settings ask for, or the running
// one when they ask for none. A configuration this cannot read asks for
// none: the ordinary startup that follows reports the mistake, and the check
// must not keep anyone out of mj.
func configuredImplementation() core.Implementation {
	preference, err := core.ImplementationLoadPreference(core.ConfigPath())
	if err != nil {
		slog.Warn("could not read which build Settings ask for; keeping this one",
			"error", strings.Join(core.ErrorChain(err), ": "))
		return core.RunningImplementation
	}
	if preference == nil {
		return core.RunningImplementation
	}
	return *preference
}

func configuredSSHDaemonHost() (string, bool) {
	config, err := core.DaemonConfigLoadPlacement(core.ConfigPath())
	if err != nil {
		return "", false
	}
	if config.Runtime != core.DaemonRuntimeSsh {
		return "", false
	}
	if config.Host != nil {
		if host := strings.TrimSpace(*config.Host); host != "" {
			return host, true
		}
	}
	return "the remote SSH host", true
}

func promptForUpdate(version semverVersion, method InstallMethod, sshHost *string) (bool, error) {
	if _, err := fmt.Print(updatePrompt(version, method, core.PackageVersion, sshHost)); err != nil {
		return false, fmt.Errorf("flush update prompt: %w", err)
	}
	return readUpdateAnswer(bufio.NewReader(os.Stdin), sshHost == nil)
}

func updatePrompt(version semverVersion, method InstallMethod, currentVersion string, sshHost *string) string {
	channel := installMethodChannelName(method)
	announcement := fmt.Sprintf("mj %s is available through %s; current version is %s.", version, channel, currentVersion)
	if sshHost != nil {
		return fmt.Sprintf("%s\nYour daemon runs over SSH on %s, which must also be updated to %s to connect.\nUpgrade this client now? [y/N] ", announcement, *sshHost, version)
	}
	return announcement + " Upgrade now? [Y/n] "
}

func readUpdateAnswer(input *bufio.Reader, defaultYes bool) (bool, error) {
	answer, err := input.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read update prompt answer: %w", err)
	}
	if !utf8.ValidString(answer) {
		return false, fmt.Errorf("read update prompt answer: %w", errors.New("stream did not contain valid UTF-8"))
	}
	return len(answer) != 0 && promptAnswerIsYes(answer, defaultYes), nil
}

func promptAnswerIsYes(answer string, defaultYes bool) bool {
	answer = strings.TrimSpace(answer)
	return (defaultYes && answer == "") || answer == "y" || answer == "Y" || answer == "yes" || answer == "YES"
}

func managedUpdateNotice(version semverVersion, method InstallMethod, currentVersion string, sshHost *string) (string, bool) {
	sshNote := ""
	if sshHost != nil {
		sshNote = fmt.Sprintf(" (your SSH daemon on %s must also run %s)", *sshHost, version)
	}
	command, ok := installMethodUpdateCommand(method)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("mj %s is available through %s; current version is %s. Run: %s%s",
		version, installMethodChannelName(method), currentVersion, command, sshNote), true
}

func npmUpgradeCommand() *exec.Cmd {
	return exec.Command("npm", "install", "-g", "@brokkai/mjolnir@latest")
}

func brewUpdateCommand() *exec.Cmd {
	return exec.Command("brew", "update")
}

func brewUpgradeCommand() *exec.Cmd {
	// A bare `mjolnir` resolves to an unrelated Homebrew cask, so name the
	// tap formula explicitly.
	return exec.Command("brew", "upgrade", "--formula", "brokkai/tap/mjolnir")
}

// Runs the channel's own upgrade command in the foreground with its live
// output on the terminal. `run_inherited` keeps stdin closed so neither
// package manager can stop to ask a question nobody is there to answer.
func runManagedUpgrade(version semverVersion, method InstallMethod) (restartTarget, error) {
	// npm moves and unlinks the old package. Resolve this before the upgrade,
	// while current_exe still identifies the installation's stable path.
	currentExe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve current executable: %w", err)
	}
	restart, err := managedRestartTarget(method, currentExe)
	if err != nil {
		return nil, err
	}
	switch method.(type) {
	case InstallMethodNpm:
		fmt.Println("mj: running npm install -g @brokkai/mjolnir@latest")
		status, err := core.RunInherited(npmUpgradeCommand())
		if err != nil {
			return nil, fmt.Errorf("run npm install -g @brokkai/mjolnir@latest: %w", err)
		}
		if !status.Success() {
			return nil, fmt.Errorf("npm install exited with %s; npm usually explains why above", client.ExitStatusDisplay(status))
		}
	case InstallMethodHomebrew:
		// The version check read the tap formula on GitHub, but the
		// local brew only knows about it after its index refreshes;
		// without `brew update` the upgrade would report "already
		// up-to-date" on a fresh release.
		fmt.Println("mj: running brew update")
		status, err := core.RunInherited(brewUpdateCommand())
		if err != nil {
			return nil, fmt.Errorf("run brew update: %w", err)
		}
		if !status.Success() {
			return nil, fmt.Errorf("brew update exited with %s", client.ExitStatusDisplay(status))
		}
		fmt.Println("mj: running brew upgrade --formula brokkai/tap/mjolnir")
		status, err = core.RunInherited(brewUpgradeCommand())
		if err != nil {
			return nil, fmt.Errorf("run brew upgrade --formula brokkai/tap/mjolnir: %w", err)
		}
		if !status.Success() {
			return nil, fmt.Errorf("brew upgrade exited with %s", client.ExitStatusDisplay(status))
		}
	default:
		return nil, fmt.Errorf("%s installs do not support delegated upgrades", installMethodDebug(method))
	}
	fmt.Printf("mj: upgraded to %s; restarting\n", version)
	return restart, nil
}

// How the process restarts after a successful upgrade.
//
//sumtype:decl
type restartTarget interface{ isRestartTarget() }

// The upgrade replaced the binary file at this exact path, so re-execing
// it loads the new version (direct replacements and npm bundles, whose
// paths survive `npm install -g`).
type restartTargetSameExe struct {
	value string
}

// Homebrew moves the new release into a fresh Cellar directory and
// repoints its wrappers, so re-execing this process's own Cellar path
// would relaunch the old version. Resolving `mj` on `PATH` runs the
// formula's wrapper, which execs the new libexec binary.
type restartTargetWrapper struct{}

func (restartTargetSameExe) isRestartTarget() {}
func (restartTargetWrapper) isRestartTarget() {}

func managedRestartTarget(method InstallMethod, currentExe string) (restartTarget, error) {
	switch method.(type) {
	case InstallMethodNpm:
		return restartTargetSameExe{value: currentExe}, nil
	case InstallMethodHomebrew:
		return restartTargetWrapper{}, nil
	default:
		return nil, fmt.Errorf("%s installs do not support delegated upgrades", installMethodDebug(method))
	}
}

func restartCurrentProcess(target restartTarget) error {
	var program string
	switch target := target.(type) {
	case restartTargetSameExe:
		program = target.value
	case restartTargetWrapper:
		program = binName
	default:
		panic(fmt.Sprintf("unknown restart target %T", target))
	}
	arguments := os.Args[1:]
	if runtime.GOOS != "windows" {
		path, err := exec.LookPath(program)
		if err != nil {
			return fmt.Errorf("exec replacement mj: %w", err)
		}
		return fmt.Errorf("exec replacement mj: %w", syscall.Exec(path, append([]string{program}, arguments...), os.Environ()))
	}
	command := exec.Command(program, arguments...)
	status, err := core.RunInteractive(command)
	if err != nil {
		return fmt.Errorf("run replacement mj: %w", err)
	}
	code := status.ExitCode()
	if code < 0 {
		code = 1
	}
	os.Exit(code)
	return nil
}

func downloadApplyAndRestart(ctx context.Context, update *updateInfo) error {
	fmt.Printf("mj: downloading %s (%s)\n", update.tag, update.asset.Name)
	archive, err := downloadBytes(ctx, update.asset.BrowserDownloadURL)
	if err != nil {
		return fmt.Errorf("download %s: %w", update.asset.Name, err)
	}
	if err := verifyChecksum(ctx, update, archive); err != nil {
		return err
	}
	currentExe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve current executable: %w", err)
	}
	replacement, err := installReleaseArchive(currentExe, update.asset.Name, archive)
	if err != nil {
		return fmt.Errorf("install release bundle: %w", err)
	}
	fmt.Printf("mj: upgraded to %s; restarting\n", update.tag)
	return restartCurrentProcess(restartTargetSameExe{value: replacement})
}

func downloadBytes(ctx context.Context, urlArg string) ([]byte, error) {
	clientArg, err := httpClient(120 * time.Second)
	if err != nil {
		return nil, err
	}
	response, err := httpGet(ctx, clientArg, urlArg, nil)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", urlArg, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, fmt.Errorf("GET %s: HTTP %s", urlArg, updateStatusDisplay(response.StatusCode))
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	return body, nil
}

func verifyChecksum(ctx context.Context, update *updateInfo, archive []byte) error {
	body, err := downloadBytes(ctx, update.checksumAsset.BrowserDownloadURL)
	if err != nil {
		return fmt.Errorf("download %s: %w", update.checksumAsset.Name, err)
	}
	text, err := stringFromUTF8(body)
	if err != nil {
		return fmt.Errorf("checksum file is not utf-8: %w", err)
	}
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return fmt.Errorf("empty checksum file %s", update.checksumAsset.Name)
	}
	expected := fields[0]
	actual := sha256Hex(archive)
	if expected != actual {
		return fmt.Errorf("checksum mismatch for %s: expected %s, got %s", update.asset.Name, expected, actual)
	}
	return nil
}

func sha256Hex(bytesArg []byte) string {
	digest := sha256.Sum256(bytesArg)
	return hex.EncodeToString(digest[:])
}

// Extract the complete application bundle before changing any installed file.
// Companions can be retired in future releases, but mj itself is mandatory.
func installReleaseArchive(currentExe string, archiveName string, archiveBytes []byte) (string, error) {
	targetExe, err := core.Canonicalize(currentExe)
	if err != nil {
		return "", fmt.Errorf("resolve executable target %s: %w", currentExe, err)
	}
	parent, ok := core.HostPathParent(targetExe)
	if !ok {
		return "", fmt.Errorf("executable has no parent: %s", targetExe)
	}
	// Keep the lock file in place so every updater locks the same file.
	lockPath := core.PathPush(parent, updateLockName)
	lockFile, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		return "", fmt.Errorf("open update lock %s: %w", lockPath, err)
	}
	lock, err := core.AcquireFileLockCancellable(lockFile, func() bool { return false })
	if err != nil {
		_ = lockFile.Close()
		return "", fmt.Errorf("acquire update lock %s: %w", lockPath, err)
	}
	defer func() {
		lock.Drop()
		_ = lockFile.Close()
	}()
	sweepReplacedFiles(parent)
	// Keep staging on the destination filesystem for the final renames.
	staging, err := os.MkdirTemp(parent, ".mj-self-update-")
	if err != nil {
		return "", fmt.Errorf("create update staging directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("could not remove the update staging directory", "path", staging, "error", err)
		}
	}()
	binaries, err := stageReleaseArchive(archiveName, archiveBytes, staging)
	if err != nil {
		return "", err
	}
	executableName := binName
	if strings.HasSuffix(archiveName, ".zip") {
		executableName = windowsBinName
	}
	if metadata, err := os.Stat(core.PathPush(staging, executableName)); err != nil || !metadata.Mode().IsRegular() {
		return "", fmt.Errorf("archive did not contain expected binary: %s", executableName)
	}
	isController := func(path string) bool {
		name, ok := core.HostPathFileName(path)
		return ok && name == executableName
	}
	// Replace the controller last, once every packaged companion is installed.
	slices.SortStableFunc(binaries, func(left, right string) int {
		return cmp.Compare(boolOrder(isController(left)), boolOrder(isController(right)))
	})
	stripQuarantine(staging)
	for _, binary := range binaries {
		name, ok := core.HostPathFileName(binary)
		if !ok {
			return "", errors.New("staged binary has no file name")
		}
		target := core.PathPush(parent, name)
		if name == executableName {
			target = targetExe
		}
		if err := replaceInstalledFile(binary, target); err != nil {
			return "", fmt.Errorf("install %s: %w", target, err)
		}
	}
	return targetExe, nil
}

// boolOrder is `bool`'s `Ord`, false first.
func boolOrder(value bool) int {
	if value {
		return 1
	}
	return 0
}

func sweepReplacedFiles(directory string) {
	// Best effort, as in Rust: a directory that cannot be read has nothing
	// to sweep, and a leftover that cannot be removed stays for the next run.
	entries, _ := os.ReadDir(directory)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), replacedPrefix) && entry.Type().IsRegular() {
			// Windows keeps the old image mapped until its last process exits.
			_ = os.Remove(core.PathPush(directory, entry.Name()))
		}
	}
}

// Rust: #[cfg(not(windows))]
func replaceInstalledFile(staged string, target string) error {
	if runtime.GOOS == "windows" {
		return replaceInstalledFileRenameAside(staged, target)
	}
	return os.Rename(staged, target)
}

// Rust also defines `replace_installed_file` under #[cfg(windows)]; one Go declaration covers both.

// Rust: #[cfg(any(windows, test))]
func replaceInstalledFileRenameAside(staged string, target string) error {
	metadata, err := os.Lstat(target)
	switch {
	case err == nil:
		if metadata.IsDir() {
			return fmt.Errorf("%s is a directory", target)
		}
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Rename(staged, target); err != nil {
			return fmt.Errorf("promote staged binary: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("inspect installed binary: %w", err)
	}
	parent, ok := core.HostPathParent(target)
	if !ok {
		return errors.New("installed binary has no parent")
	}
	name, ok := core.HostPathFileName(target)
	if !ok {
		return errors.New("installed binary has no file name")
	}
	aside, err := reserveAsideName(parent, replacedPrefix+name+"-")
	if err != nil {
		return err
	}
	if err := os.Rename(target, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.Rename(staged, target); err != nil {
				return fmt.Errorf("promote staged binary: %w", err)
			}
			return nil
		}
		return fmt.Errorf("move installed binary aside: %w", err)
	}
	if err := os.Rename(staged, target); err != nil {
		if restore := os.Rename(aside, target); restore != nil {
			return fmt.Errorf("promote staged binary and restore %s: %s: %w", aside, core.IOErrorDisplay(restore), err)
		}
		return fmt.Errorf("promote staged binary: %w", err)
	}
	// The old file is only a leftover now: the next update sweeps what
	// cannot go yet.
	_ = os.Remove(aside)
	return nil
}

// reserveAsideName is a name beside the installed binary that nothing else
// uses: the prefix and 32 random alphanumeric characters, reserved by
// creating and removing a placeholder.
func reserveAsideName(parent string, prefix string) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	for {
		random := make([]byte, 32)
		if _, err := rand.Read(random); err != nil {
			return "", fmt.Errorf("reserve name for replaced binary: %w", err)
		}
		for index := range random {
			random[index] = alphabet[int(random[index])%len(alphabet)]
		}
		path := core.PathPush(parent, prefix+string(random))
		placeholder, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reserve name for replaced binary: %w", err)
		}
		if err := placeholder.Close(); err != nil {
			return "", fmt.Errorf("reserve name for replaced binary: %w", err)
		}
		if err := os.Remove(path); err != nil {
			return "", fmt.Errorf("remove placeholder file: %w", err)
		}
		return path, nil
	}
}

func stageReleaseArchive(archiveName string, archiveBytes []byte, directory string) ([]string, error) {
	var binaries []string
	if strings.HasSuffix(archiveName, ".zip") {
		archive, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
		// An insecure name is refused below, with the crate's wording.
		if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
			return nil, fmt.Errorf("open zip archive: %w", err)
		}
		for _, file := range archive.File {
			path, ok := zipEnclosedName(file.Name)
			if !ok {
				return nil, fmt.Errorf("zip entry escapes destination: %s", file.Name)
			}
			isFile := !strings.HasSuffix(file.Name, "/") && !strings.HasSuffix(file.Name, "\\") && file.Mode()&fs.ModeSymlink == 0
			entry, err := file.Open()
			if err != nil {
				return nil, fmt.Errorf("read zip entry: %w", err)
			}
			binary, found, err := stageArchiveBinary(directory, path, isFile, entry)
			_ = entry.Close()
			if err != nil {
				return nil, err
			}
			if found {
				binaries = append(binaries, binary)
			}
		}
		return binaries, nil
	}
	decoder, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return nil, fmt.Errorf("read tar entries: %w", err)
	}
	// Like flate2's GzDecoder, read the first gzip member only.
	decoder.Multistream(false)
	archive := tar.NewReader(decoder)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}
		isFile := header.Typeflag == tar.TypeReg
		binary, found, err := stageArchiveBinary(directory, header.Name, isFile, archive)
		if err != nil {
			return nil, err
		}
		if found {
			binaries = append(binaries, binary)
		}
	}
	return binaries, nil
}

// zipEnclosedName is the zip crate's `ZipFile::enclosed_name`: the entry's
// name when it names a place inside the extraction directory, or false for
// a name with a NUL, an absolute name, or one that climbs out with `..`.
func zipEnclosedName(name string) (string, bool) {
	if strings.Contains(name, "\x00") {
		return "", false
	}
	depth := 0
	for _, component := range core.PathComponentTexts(name) {
		switch {
		case component.Normal:
			depth++
		case component.Text == "..":
			if depth == 0 {
				return "", false
			}
			depth--
		case component.Text == ".":
		default:
			// A prefix or the root: the name is absolute.
			return "", false
		}
	}
	return name, true
}

func stageArchiveBinary(directory string, path string, isFile bool, contents io.Reader) (string, bool, error) {
	name, ok := core.HostPathFileName(path)
	if !ok || !utf8.ValidString(name) {
		return "", false, nil
	}
	stem := strings.TrimSuffix(name, ".exe")
	if stem != binName && stem != voiceWorkerName && stem != "mj-worker" && !strings.HasPrefix(stem, "mj-worker-") {
		return "", false, nil
	}
	if !isFile {
		return "", false, fmt.Errorf("archive binary is not a regular file: %s", path)
	}
	target := core.PathPush(directory, name)
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return "", false, fmt.Errorf("stage %s; each binary must appear only once: %w", name, err)
	}
	size, err := io.Copy(output, contents)
	if err != nil {
		_ = output.Close()
		return "", false, fmt.Errorf("extract %s: %w", name, err)
	}
	if size == 0 {
		_ = output.Close()
		return "", false, fmt.Errorf("archive contained an empty %s binary", name)
	}
	if runtime.GOOS != "windows" {
		if err := output.Chmod(0o755); err != nil {
			_ = output.Close()
			return "", false, fmt.Errorf("chmod %s: %w", name, err)
		}
	}
	if err := output.Close(); err != nil {
		return "", false, fmt.Errorf("extract %s: %w", name, err)
	}
	return target, true, nil
}

// Rust: #[cfg(unix)]
func stripQuarantine(path string) {
	if runtime.GOOS == "darwin" {
		// Downloads inherit a quarantine attribute on macOS; Gatekeeper
		// would refuse to exec the replacement without this.
		_, _ = core.RunInherited(exec.Command("xattr", "-dr", "com.apple.quarantine", path))
	}
}

// Rust also defines `strip_quarantine` under #[cfg(not(unix))]; one Go declaration covers both.
