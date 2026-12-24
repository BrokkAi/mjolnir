// Port of mj-controller/src/controller/update.rs.

// Install-aware startup update checks for `mj`.
//
// Mjolnir reaches users through several channels — the curl release
// installer, the npm package and the Homebrew tap — and each
// channel publishes its "latest" somewhere else. This module decides how
// the running binary was installed, asks that channel whether a newer
// release exists, and (in CheckPromptAndApply) asks the user before changing
// anything. npm and Homebrew upgrades delegate to the package manager;
// release installs self-replace; npx installs only print the command,
// because a nested `npx` run is not something to start from inside mj.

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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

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

// One release by its tag, which follows the last slash.
const taggedReleaseURL = "https://api.github.com/repos/BrokkAi/mjolnir/releases/tags/"

const npmLatestURL = "https://registry.npmjs.org/@brokkai%2Fmjolnir/latest"

// One published version of the package, which follows the last slash.
const npmVersionURL = "https://registry.npmjs.org/@brokkai%2Fmjolnir/"

// The npm release to install when the caller names none: the dist-tag npm
// resolves to the newest release.
const npmLatestRelease = "latest"

const homebrewFormulaURL = "https://raw.githubusercontent.com/BrokkAi/homebrew-tap/main/Formula/mjolnir.rb"

const binName = "mj"

const windowsBinName = "mj.exe"

const voiceWorkerName = "mj-voice-worker"

// Shared with install.sh and install.ps1, which take the same lock.
const updateLockName = ".mj-self-update.lock"

// Shared with install.ps1, which also sweeps these files.
const replacedPrefix = ".mj-replaced-"

// The directory a release is unpacked in, beside the installed files.
const stagingPrefix = ".mj-self-update-"

const npmManagedEnv = "MJOLNIR_MANAGED_BY_NPM"

const npxManagedEnv = "MJOLNIR_MANAGED_BY_NPX"

const homebrewManagedEnv = "MJOLNIR_MANAGED_BY_HOMEBREW"

const noUpdateCheckEnv = "MJOLNIR_NO_UPDATE_CHECK"

// The endpoints a channel consults, grouped so loopback tests can point
// every fetch at a local server instead of the real registries.
type updateSources struct {
	latestRelease   string
	taggedRelease   string
	npmLatest       string
	npmVersion      string
	homebrewFormula string
}

// forRelease is sources with "latest" replaced by one release, wherever the
// channel can be asked for one. Homebrew cannot: its formula names the one
// version it installs.
func (sources updateSources) forRelease(version semverVersion) updateSources {
	sources.latestRelease = sources.taggedRelease + "v" + version.String()
	sources.npmLatest = sources.npmVersion + version.String()
	return sources
}

// Rust: `Default::default` for `UpdateSources`.
func defaultUpdateSources() updateSources {
	return updateSources{
		latestRelease:   latestReleaseURL,
		taggedRelease:   taggedReleaseURL,
		npmLatest:       npmLatestURL,
		npmVersion:      npmVersionURL,
		homebrewFormula: homebrewFormulaURL,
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

type InstallMethodDirect struct{}

func (InstallMethodNpm) isInstallMethod()      {}
func (InstallMethodNpx) isInstallMethod()      {}
func (InstallMethodHomebrew) isInstallMethod() {}
func (InstallMethodDirect) isInstallMethod()   {}

// installMethodDebug is `InstallMethod`'s derived Debug.
func installMethodDebug(method InstallMethod) string {
	switch method.(type) {
	case InstallMethodNpm:
		return "Npm"
	case InstallMethodNpx:
		return "Npx"
	case InstallMethodHomebrew:
		return "Homebrew"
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
	return installMethodFromExe(*exe)
}

// The command a person would run to upgrade through this channel. Used
// verbatim for the notice-only channels and as the basis for the
// delegated upgrade of npm and Homebrew. npmRelease is the version or
// dist-tag the npm channels install.
// Rust: `InstallMethod::update_command`.
func installMethodUpdateCommand(self InstallMethod, npmRelease string) (string, bool) {
	switch self.(type) {
	case InstallMethodNpm:
		return "npm install -g @brokkai/mjolnir@" + npmRelease, true
	case InstallMethodNpx:
		return "npx -y @brokkai/mjolnir@" + npmRelease, true
	case InstallMethodHomebrew:
		return "brew upgrade --formula brokkai/tap/mjolnir", true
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
	case InstallMethodDirect:
		return "GitHub Releases"
	}
	panic(fmt.Sprintf("unknown install method %T", self))
}

func installMethodFromExe(exePath string) InstallMethod {
	if isHomebrewExecutable(exePath) {
		return InstallMethodHomebrew{}
	}
	if isNpmBundleExecutable(exePath) {
		return InstallMethodNpm{}
	}
	return InstallMethodDirect{}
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

// An upgrade that the running process can perform itself: the release
// archive and its checksum sidecar, ready to download.
type updateInfo struct {
	version       semverVersion
	tag           string
	asset         releaseAsset
	checksumAsset releaseAsset
}

// What a channel reports. `Managed` upgrades delegate to the package
// manager; `Direct` upgrades replace the running binary from the release
// archive.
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

func (availableUpdateManaged) isAvailableUpdate() {}
func (availableUpdateDirect) isAvailableUpdate()  {}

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

// Fetches what the running install's channel offers, or nil when the channel
// is not ahead of the running version.
func latestUpdate(ctx context.Context, sources *updateSources, method InstallMethod) (availableUpdate, error) {
	current, err := parseVersion(core.PackageVersion)
	if err != nil {
		return nil, fmt.Errorf("parse current version %s: %w", core.PackageVersion, err)
	}
	if method == (InstallMethodDirect{}) {
		release, err := fetchLatestRelease(ctx, sources)
		if err != nil {
			return nil, fmt.Errorf("look up the mj release: %w", err)
		}
		hostPlatform, err := currentPlatform()
		if err != nil {
			return nil, err
		}
		info, found, err := updateInfoFromRelease(&release, current, &hostPlatform)
		if err != nil || !found {
			return nil, err
		}
		return availableUpdateDirect{value: info}, nil
	}
	latest, err := fetchLatestManagedVersion(ctx, sources, method)
	if err != nil {
		return nil, err
	}
	if semverCompare(latest, current) > 0 {
		return availableUpdateManaged{version: latest, method: method}, nil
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
			return semverVersion{}, fmt.Errorf("look up the npm package: %w", err)
		}
		var latest npmLatest
		if err := decodeJSONText(body, &latest); err != nil {
			return semverVersion{}, fmt.Errorf("parse npm metadata: %w", err)
		}
		version, err := parseVersion(latest.Version)
		if err != nil {
			return semverVersion{}, fmt.Errorf("parse npm version: %w", err)
		}
		return version, nil
	case InstallMethodHomebrew:
		body, err := fetchText(ctx, sources.homebrewFormula)
		if err != nil {
			return semverVersion{}, fmt.Errorf("fetch Homebrew formula: %w", err)
		}
		return parseHomebrewFormulaVersion(body)
	case InstallMethodDirect:
		return semverVersion{}, errors.New("direct installs use GitHub release metadata")
	}
	panic(fmt.Sprintf("unknown install method %T", method))
}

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

func updateInfoFromRelease(release *gitHubRelease, current semverVersion, platform *platform) (updateInfo, bool, error) {
	latest, err := parseVersion(release.TagName)
	if err != nil {
		return updateInfo{}, false, fmt.Errorf("parse release tag %s: %w", release.TagName, err)
	}
	if semverCompare(latest, current) <= 0 {
		return updateInfo{}, false, nil
	}
	asset, checksumAsset, err := releaseArchive(release, releaseArchiveName(release.TagName, platform), platform)
	if err != nil {
		return updateInfo{}, false, err
	}
	return updateInfo{
		version:       latest,
		tag:           release.TagName,
		asset:         asset,
		checksumAsset: checksumAsset,
	}, true, nil
}

// releaseArchive is the archive called name in release and its checksum
// sidecar. Every release carries the archive of each platform Mjolnir is
// published for, so a release without it is broken, which is an error.
func releaseArchive(release *gitHubRelease, name string, platform *platform) (asset, checksum releaseAsset, err error) {
	find := func(name string) (releaseAsset, bool) {
		index := slices.IndexFunc(release.Assets, func(candidate releaseAsset) bool { return candidate.Name == name })
		if index < 0 {
			return releaseAsset{}, false
		}
		return release.Assets[index], true
	}
	asset, ok := find(name)
	if !ok {
		var available []string
		for _, asset := range release.Assets {
			if !strings.HasSuffix(asset.Name, ".sha256") {
				available = append(available, asset.Name)
			}
		}
		return releaseAsset{}, releaseAsset{}, fmt.Errorf("no mj archive found for target %s; available assets: %s", platform.rustTarget, strings.Join(available, ", "))
	}
	checksumName := name + ".sha256"
	checksum, ok = find(checksumName)
	if !ok {
		return releaseAsset{}, releaseAsset{}, fmt.Errorf("release %s is missing required checksum asset %s", release.TagName, checksumName)
	}
	return asset, checksum, nil
}

// releaseArchiveName is the name of platform's archive in the release tagged
// tag. The name ends in the platform's Rust target triple, as the archives of
// the Rust releases (3.1.0 and older) did: their updaters take the archive of
// that name, which is how those installs move to this build.
func releaseArchiveName(tag string, platform *platform) string {
	return "brokk-mjolnir-" + tag + "-" + platform.rustTarget + platformArchiveExt(platform)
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
	slog.Warn("startup update failed", "operation", what, "error", strings.Join(chain, ": "))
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
//   - npx installs are notice-only.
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
	sources := defaultUpdateSources()
	update, err := latestUpdate(ctx, &sources, method)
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
		replacement, err := downloadAndApply(ctx, &update.value, os.Stdout)
		if err == nil {
			fmt.Printf("mj: upgraded to %s; restarting\n", update.value.tag)
			err = restartCurrentProcess(restartTargetSameExe{value: replacement})
		}
		if err != nil {
			return startupUpdateOutcomeFailed("Upgrade", err)
		}
		return StartupUpdateOutcomeSkipped{}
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
			target, err := runManagedUpgrade(update.method, npmLatestRelease, os.Stdout)
			if err == nil {
				fmt.Printf("mj: upgraded to %s; restarting\n", update.version)
				err = restartCurrentProcess(target)
			}
			if err != nil {
				return startupUpdateOutcomeFailed("Upgrade", err)
			}
			return StartupUpdateOutcomeSkipped{}
		case InstallMethodNpx:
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
	command, ok := installMethodUpdateCommand(method, npmLatestRelease)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("mj %s is available through %s; current version is %s. Run: %s%s",
		version, installMethodChannelName(method), currentVersion, command, sshNote), true
}

func npmUpgradeCommand(release string) *exec.Cmd {
	return exec.Command("npm", "install", "-g", "@brokkai/mjolnir@"+release)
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
// output on output: the terminal, or standard error when standard output is
// kept for a report. Stdin stays closed so neither package manager can stop
// to ask a question nobody is there to answer. npmRelease is the version or
// dist-tag npm installs.
func runManagedUpgrade(method InstallMethod, npmRelease string, output *os.File) (restartTarget, error) {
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
		_, _ = fmt.Fprintf(output, "mj: running npm install -g @brokkai/mjolnir@%s\n", npmRelease)
		status, err := core.RunToFile(npmUpgradeCommand(npmRelease), output)
		if err != nil {
			return nil, fmt.Errorf("run npm install -g @brokkai/mjolnir@%s: %w", npmRelease, err)
		}
		if !status.Success() {
			return nil, fmt.Errorf("npm install exited with %s; npm usually explains why above", client.ExitStatusDisplay(status))
		}
	case InstallMethodHomebrew:
		// The version check read the tap formula on GitHub, but the
		// local brew only knows about it after its index refreshes;
		// without `brew update` the upgrade would report "already
		// up-to-date" on a fresh release.
		_, _ = fmt.Fprintln(output, "mj: running brew update")
		status, err := core.RunToFile(brewUpdateCommand(), output)
		if err != nil {
			return nil, fmt.Errorf("run brew update: %w", err)
		}
		if !status.Success() {
			return nil, fmt.Errorf("brew update exited with %s", client.ExitStatusDisplay(status))
		}
		_, _ = fmt.Fprintln(output, "mj: running brew upgrade --formula brokkai/tap/mjolnir")
		status, err = core.RunToFile(brewUpgradeCommand(), output)
		if err != nil {
			return nil, fmt.Errorf("run brew upgrade --formula brokkai/tap/mjolnir: %w", err)
		}
		if !status.Success() {
			return nil, fmt.Errorf("brew upgrade exited with %s", client.ExitStatusDisplay(status))
		}
	default:
		return nil, fmt.Errorf("%s installs do not support delegated upgrades", installMethodDebug(method))
	}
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

// downloadAndApply installs the release archive over this install, saying
// what it downloads on output. It returns the path of the replaced `mj`.
func downloadAndApply(ctx context.Context, update *updateInfo, output *os.File) (string, error) {
	currentExe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve current executable: %w", err)
	}
	return downloadAndApplyTo(ctx, update, currentExe, output)
}

func downloadAndApplyTo(ctx context.Context, update *updateInfo, currentExe string, output *os.File) (string, error) {
	_, _ = fmt.Fprintf(output, "mj: downloading %s (%s)\n", update.tag, update.asset.Name)
	archive, err := downloadBytes(ctx, update.asset.BrowserDownloadURL)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", update.asset.Name, err)
	}
	if err := verifyChecksum(ctx, update, archive); err != nil {
		return "", err
	}
	replacement, err := installReleaseArchive(ctx, currentExe, update.asset.Name, archive)
	if err != nil {
		return "", fmt.Errorf("install release bundle: %w", err)
	}
	return replacement, nil
}

// UpdateOutcome is what `mj update` did: the same update the startup check
// offers, applied without asking and without restarting anything. The
// desktop app runs it for the release the app itself is from, so the `mj` a
// person uses only through the app moves when they update the app.
//
//sumtype:decl
type UpdateOutcome interface{ isUpdateOutcome() }

// UpdateOutcomeUpToDate says the install's channel offers nothing newer, or
// that this build is already the release asked for or a later one.
type UpdateOutcomeUpToDate struct{}

// UpdateOutcomeUpdated says the files of Latest are installed. The daemon
// that is running is still the build it was started from; the next `mj`
// command that connects replaces it.
type UpdateOutcomeUpdated struct{ Latest string }

// UpdateOutcomeManual says Latest exists and only the person can move to it,
// by running Command: an npx run has no installation to replace, and Homebrew
// installs only the release its formula names, which is not the one asked for.
type UpdateOutcomeManual struct{ Latest, Command string }

// UpdateOutcomeDevelopmentBuild says this is a development build, which its
// developer updates by building it again.
type UpdateOutcomeDevelopmentBuild struct{}

func (UpdateOutcomeUpToDate) isUpdateOutcome()         {}
func (UpdateOutcomeUpdated) isUpdateOutcome()          {}
func (UpdateOutcomeManual) isUpdateOutcome()           {}
func (UpdateOutcomeDevelopmentBuild) isUpdateOutcome() {}

// UpdateNow brings this install to the latest release of the channel it came
// from or, when to names a release, to exactly that one. It never installs a
// release older than this build. What the download or the package manager
// prints goes to output, so standard output stays free for the caller's
// report.
func UpdateNow(ctx context.Context, to *string, output *os.File) (UpdateOutcome, error) {
	var target *semverVersion
	if to != nil {
		version, err := parseVersion(*to)
		if err != nil {
			return nil, err
		}
		target = &version
	}
	if core.IsDevelopmentBuild() {
		return UpdateOutcomeDevelopmentBuild{}, nil
	}
	currentExe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve current executable: %w", err)
	}
	sources := defaultUpdateSources()
	return updateNow(ctx, &sources, installMethodCurrent(), target, currentExe, output)
}

func updateNow(ctx context.Context, sources *updateSources, method InstallMethod, target *semverVersion, currentExe string, output *os.File) (UpdateOutcome, error) {
	npmRelease := npmLatestRelease
	if target != nil {
		current, err := parseVersion(core.PackageVersion)
		if err != nil {
			return nil, fmt.Errorf("parse current version %s: %w", core.PackageVersion, err)
		}
		// Decided before the channel is asked, so a caller that runs this at
		// every start costs no request while there is nothing to do.
		if semverCompare(*target, current) <= 0 {
			return UpdateOutcomeUpToDate{}, nil
		}
		pinned := sources.forRelease(*target)
		sources = &pinned
		npmRelease = target.String()
	}
	update, err := latestUpdate(ctx, sources, method)
	if err != nil {
		return nil, fmt.Errorf("check for an update: %w", err)
	}
	if update == nil {
		if target != nil {
			return nil, fmt.Errorf("%s does not offer mj %s yet", installMethodChannelName(method), target)
		}
		return UpdateOutcomeUpToDate{}, nil
	}
	switch update := update.(type) {
	case availableUpdateDirect:
		if _, err := downloadAndApplyTo(ctx, &update.value, currentExe, output); err != nil {
			return nil, err
		}
		return UpdateOutcomeUpdated{Latest: update.value.version.String()}, nil
	case availableUpdateManaged:
		switch update.method.(type) {
		case InstallMethodNpm, InstallMethodHomebrew:
			if target != nil && semverCompare(update.version, *target) != 0 {
				// Homebrew's formula is at another release. Installing that
				// one is the person's choice, not what was asked for.
				return updateOutcomeManualFor(update, npmRelease), nil
			}
			if _, err := runManagedUpgrade(update.method, npmRelease, output); err != nil {
				return nil, err
			}
			return UpdateOutcomeUpdated{Latest: update.version.String()}, nil
		case InstallMethodNpx:
			return updateOutcomeManualFor(update, npmRelease), nil
		case InstallMethodDirect:
			panic("direct installs never report managed updates")
		}
		panic(fmt.Sprintf("unknown install method %T", update.method))
	}
	panic(fmt.Sprintf("unknown update %T", update))
}

func updateOutcomeManualFor(update availableUpdateManaged, npmRelease string) UpdateOutcomeManual {
	command, ok := installMethodUpdateCommand(update.method, npmRelease)
	if !ok {
		panic("managed channels have an update command")
	}
	return UpdateOutcomeManual{Latest: update.version.String(), Command: command}
}

// SSHDaemonHost is the host the configured daemon runs on over SSH, when it
// does: that host's `mj` has to be updated as well before this one connects.
func SSHDaemonHost() (string, bool) { return configuredSSHDaemonHost() }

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

// acquireUpdateLock waits for the lock that every updater of a directory takes.
// The file stays in place so that all of them lock the same one.
func acquireUpdateLock(ctx context.Context, path string) (*core.FileLock, error) {
	// Never writable by everyone, as install.sh creates it.
	file, refused := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if refused == nil && runtime.GOOS != "windows" {
		// This update can use the file either way.
		if err := shareUpdateLock(file, filepath.Dir(path)); err != nil {
			slog.Warn("other users may be unable to lock the update lock file; continuing", "path", path, "error", err)
		}
	}
	if errors.Is(refused, fs.ErrExist) {
		// For writing where possible: NFS refuses an exclusive lock otherwise.
		file, refused = os.OpenFile(path, os.O_RDWR, 0)
	}
	if errors.Is(refused, fs.ErrPermission) {
		// Another user can have created the file (#2516). It is only locked, so
		// reading is enough. Opening a named pipe to read can wait forever.
		if info, err := os.Stat(path); err == nil {
			refused = fmt.Errorf("%w. If no install or update is running, the owner of the directory can delete this file", refused)
			if info.Mode().IsRegular() {
				if readable, err := os.Open(path); err == nil {
					file = readable
				}
			}
		}
	}
	if file == nil {
		return nil, fmt.Errorf("open update lock %s: %w", path, refused)
	}
	lock, err := core.AcquireFileLockCancellable(file, func() bool { return ctx.Err() != nil })
	if err != nil {
		_ = file.Close()
		if refused != nil && !errors.Is(err, core.ErrOperationCancelled) {
			err = fmt.Errorf("%w; opened read-only: %w", err, refused)
		}
		return nil, fmt.Errorf("acquire update lock %s: %w", path, err)
	}
	return lock, nil
}

// shareUpdateLock gives a new lock file the mode that install.sh creates it
// with, whatever the umask of this user. Everyone can read it, and whoever may
// write the directory by its group can write the file, because NFS locks it only
// for those (#2527). The caller must have created the file: a path that was
// already there can be a link to any file of this user, such as a credential.
func shareUpdateLock(created *os.File, directory string) error {
	mode := fs.FileMode(0o644)
	parent, parentErr := os.Stat(directory)
	if parentErr == nil && parent.Mode().Perm()&0o020 != 0 {
		mode = 0o664
	}
	info, err := created.Stat()
	if err == nil && info.Mode().Perm()&mode != mode {
		err = created.Chmod(info.Mode().Perm() | mode)
	}
	return errors.Join(parentErr, err)
}

// Extract the complete application bundle before changing any installed file.
// Companions can be retired in future releases, but mj itself is mandatory.
func installReleaseArchive(ctx context.Context, currentExe string, archiveName string, archiveBytes []byte) (string, error) {
	targetExe, err := core.Canonicalize(currentExe)
	if err != nil {
		return "", fmt.Errorf("resolve executable target %s: %w", currentExe, err)
	}
	parent, ok := core.HostPathParent(targetExe)
	if !ok {
		return "", fmt.Errorf("executable has no parent: %s", targetExe)
	}
	lock, err := acquireUpdateLock(ctx, core.PathPush(parent, updateLockName))
	if err != nil {
		return "", err
	}
	defer lock.Drop()
	// What an update that was killed unpacked (#2456). Under the lock no other
	// update is using it, and unlike the files swept below it never holds an
	// installed file, so it goes first and leaves its space to this update.
	sweepStagingDirectories(parent)
	// Keep staging on the destination filesystem for the final renames.
	staging, err := os.MkdirTemp(parent, stagingPrefix)
	if err != nil {
		return "", fmt.Errorf("create update staging directory: %w", err)
	}
	defer core.RemoveAllLeftover(staging, core.LeftoverScratch)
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
	files := make([]stagedFile, 0, len(binaries))
	for _, binary := range binaries {
		name, ok := core.HostPathFileName(binary)
		if !ok {
			return "", errors.New("staged binary has no file name")
		}
		target := core.PathPush(parent, name)
		if name == executableName {
			target = targetExe
		}
		files = append(files, stagedFile{staged: binary, target: target})
	}
	if err := replaceInstalledFiles(ctx, files, os.Rename); err != nil {
		return "", err
	}
	// Only now: a leftover can be the one copy of a file that an earlier update
	// could not put back.
	sweepReplacedFiles(parent)
	return targetExe, nil
}

// stagedFile is one unpacked file of a release and the path it is installed at.
type stagedFile struct{ staged, target string }

// replacedFile is an installed file that was replaced and where the old one is
// kept, empty when there was none.
type replacedFile struct{ target, aside string }

// replaceInstalledFiles puts every staged file in its place, or puts the old
// ones back when one cannot be replaced: an `mj` can refuse a worker of another
// release (#2389). The controller must come last. Until it is in place it is
// the old one, so if the process is killed here, updating again repairs the
// install.
func replaceInstalledFiles(ctx context.Context, files []stagedFile, rename func(from, to string) error) error {
	// Ctrl-C between two files would end the process with only some of them
	// replaced. This takes moments, so the signals are dropped until it is done.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, updateHeldSignals...)
	defer signal.Stop(signals)
	// The last point at which the update can be cancelled.
	if err := ctx.Err(); err != nil {
		return err
	}
	replaced := make([]replacedFile, 0, len(files))
	for index, file := range files {
		replace := replaceInstalledFile
		if index == len(files)-1 {
			// Nothing after it can fail, so it never has to be put back. Its
			// old file, if Windows moved it aside, is removed below.
			replace = overwriteInstalledFile
		}
		aside, err := replace(file.staged, file.target, rename)
		if err != nil {
			err = fmt.Errorf("install %s: %w", file.target, err)
			if failures := restoreInstalledFiles(replaced, rename); len(failures) != 0 {
				return fmt.Errorf("%w; files of two releases are installed, run `mj update` again to repair this: %s", err, strings.Join(failures, "; "))
			}
			return err
		}
		replaced = append(replaced, replacedFile{target: file.target, aside: aside})
	}
	// The old files are only leftovers now: the next update sweeps what cannot
	// go yet.
	for _, file := range replaced {
		if file.aside != "" {
			_ = os.Remove(file.aside)
		}
	}
	return nil
}

// restoreInstalledFiles undoes replacements, the latest first. It goes on past
// a file it cannot put back and returns what went wrong with each.
func restoreInstalledFiles(replaced []replacedFile, rename func(from, to string) error) []string {
	var failures []string
	for _, file := range slices.Backward(replaced) {
		var discarded string
		var err error
		if file.aside != "" {
			discarded, err = overwriteInstalledFile(file.aside, file.target, rename)
		} else {
			// Moved before it is removed, because Windows does not remove an
			// executable that something runs.
			discarded = replacedPath(file.target)
			err = core.RetryWhileBusy(func() error { return rename(file.target, discarded) })
			if errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
		}
		if err != nil {
			failures = append(failures, fmt.Sprintf("could not restore %s: %s", file.target, err))
			continue
		}
		if discarded != "" {
			_ = os.Remove(discarded)
		}
	}
	return failures
}

// replacedPath is a new name beside target for a file that is being replaced.
func replacedPath(target string) string {
	return filepath.Join(filepath.Dir(target), replacedPrefix+filepath.Base(target)+"-"+rand.Text())
}

// boolOrder is `bool`'s `Ord`, false first.
func boolOrder(value bool) int {
	if value {
		return 1
	}
	return 0
}

// sweepStagingDirectories removes the staging directories in directory, never
// one that a symbolic link leads to.
func sweepStagingDirectories(directory string) {
	entries, _ := os.ReadDir(directory)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), stagingPrefix) && entry.IsDir() {
			core.RemoveAllLeftover(core.PathPush(directory, entry.Name()), core.LeftoverScratch)
		}
	}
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

// overwriteInstalledFile moves source to target. Windows does not overwrite an
// executable that something runs, so there the file that was at target is moved
// aside, and its new path is returned.
func overwriteInstalledFile(source string, target string, rename func(from, to string) error) (string, error) {
	if runtime.GOOS == "windows" {
		return replaceInstalledFileRenameAside(source, target, rename)
	}
	return "", rename(source, target)
}

// replaceInstalledFile moves staged to target and keeps the old file. It returns
// the old file's path, empty when there was none.
func replaceInstalledFile(staged string, target string, rename func(from, to string) error) (string, error) {
	// With a second link to the old file, one rename replaces it and target is
	// never missing. A symbolic link is moved instead: macOS would link what it
	// leads to.
	if metadata, err := os.Lstat(target); runtime.GOOS != "windows" && err == nil && metadata.Mode().IsRegular() {
		aside := replacedPath(target)
		err := os.Link(target, aside)
		if err == nil {
			if err := rename(staged, target); err != nil {
				_ = os.Remove(aside)
				return "", fmt.Errorf("promote staged binary: %w", err)
			}
			return aside, nil
		}
		// A filesystem without hard links reports either of these.
		if !errors.Is(err, fs.ErrPermission) && !errors.Is(err, errors.ErrUnsupported) {
			return "", fmt.Errorf("keep installed binary: %w", err)
		}
	}
	return replaceInstalledFileRenameAside(staged, target, rename)
}

// replaceInstalledFileRenameAside is replaceInstalledFile with renames alone.
//
// Windows refuses to rename a file another program has open without sharing it
// for deletion, as one that scans new files may (#2282). The whole swap is
// repeated, not a single rename, so that the installed file is in place while
// this waits.
func replaceInstalledFileRenameAside(staged string, target string, rename func(from, to string) error) (string, error) {
	var aside string
	err := core.RetryWhileBusy(func() error {
		var err error
		aside, err = swapInstalledFile(staged, target, rename)
		return err
	})
	return aside, err
}

// swapInstalledFile tries once to move target aside and staged into its place,
// and returns where the old file is, empty when there was none.
// When staged cannot be moved, it puts the old file back before it returns.
func swapInstalledFile(staged string, target string, rename func(from, to string) error) (string, error) {
	metadata, err := os.Lstat(target)
	switch {
	case err == nil:
		if metadata.IsDir() {
			return "", fmt.Errorf("%s is a directory", target)
		}
	case errors.Is(err, fs.ErrNotExist):
		if err := rename(staged, target); err != nil {
			return "", fmt.Errorf("promote staged binary: %w", err)
		}
		return "", nil
	default:
		return "", fmt.Errorf("inspect installed binary: %w", err)
	}
	aside := replacedPath(target)
	if err := rename(target, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if err := rename(staged, target); err != nil {
				return "", fmt.Errorf("promote staged binary: %w", err)
			}
			return "", nil
		}
		return "", fmt.Errorf("move installed binary aside: %w", err)
	}
	if err := rename(staged, target); err != nil {
		if restore := core.RetryWhileBusy(func() error { return rename(aside, target) }); restore != nil {
			// Neither cause is wrapped: a refusal inside this error would have
			// the swap repeated while the installed file is missing.
			return "", fmt.Errorf("promote staged binary and restore %s: %s: %s", aside, core.IOErrorDisplay(restore), core.IOErrorDisplay(err))
		}
		return "", fmt.Errorf("promote staged binary: %w", err)
	}
	return aside, nil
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
