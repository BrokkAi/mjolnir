// Port of mj-controller/src/controller/update.rs (only the startup notice
// the dashboard shows so far).

package controller

import (
	"bufio"
	"context"
	"io"
	"iter"
	"net/http"
	"os/exec"
	"time"
)

// StartupUpdateNotice is what the startup update check leaves for the
// dashboard's notice bar.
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

const replacedPrefix = ".mj-replaced-"

const npmManagedEnv = "MJOLNIR_MANAGED_BY_NPM"

const npxManagedEnv = "MJOLNIR_MANAGED_BY_NPX"

const homebrewManagedEnv = "MJOLNIR_MANAGED_BY_HOMEBREW"

const noUpdateCheckEnv = "MJOLNIR_NO_UPDATE_CHECK"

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
	panic("unported: mj-controller/src/controller/update.rs UpdateSources::default")
}

// How the running `mj` binary was installed. Decides both where the latest
// version is published and who is allowed to replace the binary: package
// managers own their trees, so upgrades there run the manager's own
// command, while a release install can be replaced in place.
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

// Detects the install method from the launcher-declared environment
// markers, falling back to executable-path forensics. The markers are
// set by `npm/launcher/mj.js` and the Homebrew formula's wrapper script.
// Rust: `InstallMethod::current`.
func installMethodCurrent() InstallMethod {
	panic("unported: mj-controller/src/controller/update.rs InstallMethod::current")
}

// Rust: `InstallMethod::detect`.
func installMethodDetect(env func(string) (string, bool), exe *string) InstallMethod {
	panic("unported: mj-controller/src/controller/update.rs InstallMethod::detect")
}

// The command a person would run to upgrade through this channel. Used
// verbatim for the notice-only channels and as the basis for the
// delegated upgrade of npm and Homebrew.
// Rust: `InstallMethod::update_command`.
func installMethodUpdateCommand(self InstallMethod) (string, bool) {
	panic("unported: mj-controller/src/controller/update.rs InstallMethod::update_command")
}

// Rust: `InstallMethod::channel_name`.
func installMethodChannelName(self InstallMethod) string {
	panic("unported: mj-controller/src/controller/update.rs InstallMethod::channel_name")
}

func installMethodFromExe(exePath string, currentVersion string) InstallMethod {
	panic("unported: mj-controller/src/controller/update.rs install_method_from_exe")
}

func isHomebrewExecutable(exePath string) bool {
	panic("unported: mj-controller/src/controller/update.rs is_homebrew_executable")
}

// Recognizes an npm bundle binary even when the launcher's marker is
// missing: without this, an env-less npm install would be misread as a
// direct install and the self-replace path would write inside
// `node_modules`, corrupting npm's package database.
func isNpmBundleExecutable(exePath string) bool {
	panic("unported: mj-controller/src/controller/update.rs is_npm_bundle_executable")
}

func pathTextComponents(exePath string) []string {
	panic("unported: mj-controller/src/controller/update.rs path_text_components")
}

func cargoInstallRoot(exePath string, currentVersion string) (string, bool) {
	panic("unported: mj-controller/src/controller/update.rs cargo_install_root")
}

func cargoInstallRecorded(installRoot string, pkg string, version *string, binaryArg string) bool {
	panic("unported: mj-controller/src/controller/update.rs cargo_install_recorded")
}

func cargoJSONInstallRecorded(installRoot string, pkg string, version *string, binaryArg string) bool {
	panic("unported: mj-controller/src/controller/update.rs cargo_json_install_recorded")
}

func cargoTOMLInstallRecorded(installRoot string, pkg string, version *string, binaryArg string) bool {
	panic("unported: mj-controller/src/controller/update.rs cargo_toml_install_recorded")
}

func cargoBinsContain(names iter.Seq[string], binaryArg string) bool {
	panic("unported: mj-controller/src/controller/update.rs cargo_bins_contain")
}

func cargoSourceMatches(source string, pkg string, version *string) bool {
	panic("unported: mj-controller/src/controller/update.rs cargo_source_matches")
}

// An upgrade that the running process can perform itself: the release
// archive and its checksum sidecar, ready to download.
type updateInfo struct {
	version       string
	tag           string
	asset         releaseAsset
	checksumAsset releaseAsset
}

// What a channel reports. `Managed` upgrades delegate to the package
// manager; `Direct` upgrades replace the running binary from the release
// archive.
type availableUpdate interface{ isAvailableUpdate() }

type availableUpdateManaged struct {
	version string
	method  InstallMethod
}

type availableUpdateDirect struct {
	value updateInfo
}

func (availableUpdateManaged) isAvailableUpdate() {}
func (availableUpdateDirect) isAvailableUpdate()  {}

// Rust derives: Debug, Clone, Deserialize, PartialEq, Eq
type gitHubRelease struct {
	tagName string         `json:"tag_name"`
	assets  []releaseAsset `json:"assets"` // serde(default)
}

// Rust derives: Debug, Clone, Deserialize, PartialEq, Eq
type releaseAsset struct {
	name               string `json:"name"`
	browserDownloadURL string `json:"browser_download_url"`
}

// Rust derives: Debug, Deserialize
type npmLatest struct {
	version string `json:"version"`
}

type platform struct {
	osFamily   string
	arch       string
	rustTarget string
}

// Fetches the newest release the running install's channel publishes, or
// `None` when the channel is not ahead of the running version.
func latestUpdate(ctx context.Context, sources *updateSources, method InstallMethod) (availableUpdate, error) {
	panic("unported: mj-controller/src/controller/update.rs latest_update")
}

func fetchLatestRelease(ctx context.Context, sources *updateSources) (gitHubRelease, error) {
	panic("unported: mj-controller/src/controller/update.rs fetch_latest_release")
}

// Whether `url` is GitHub's API over HTTPS, the only place the user's GitHub
// credential may be sent.
func isGithubAPIURL(urlArg string) bool {
	panic("unported: mj-controller/src/controller/update.rs is_github_api_url")
}

// Anonymous GitHub API calls share a limit of 60 an hour per IP address,
// which a shared NAT exhausts quickly. Only a lookup that limit refused
// borrows the credential the daemon uses (`GH_TOKEN`, `GITHUB_TOKEN`, or the
// GitHub CLI login): an ordinary launch never runs `gh`, and a stale token
// cannot break a check that works without one. The token goes in a header
// marked sensitive, never in a URL, an error, or a log line.
func retryWithGithubCredential(ctx context.Context, clientArg *http.Client, urlArg string, anonymousStatus int) (*http.Response, error) {
	panic("unported: mj-controller/src/controller/update.rs retry_with_github_credential")
}

func fetchLatestManagedVersion(ctx context.Context, sources *updateSources, method InstallMethod) (string, error) {
	panic("unported: mj-controller/src/controller/update.rs fetch_latest_managed_version")
}

const cargoIndexURL = "https://index.crates.io/br/ok/brokk-mjolnir"

func httpClient(timeout time.Duration) (*http.Client, error) {
	panic("unported: mj-controller/src/controller/update.rs http_client")
}

func fetchText(ctx context.Context, urlArg string) (string, error) {
	panic("unported: mj-controller/src/controller/update.rs fetch_text")
}

func successText(ctx context.Context, urlArg string, response *http.Response) (string, error) {
	panic("unported: mj-controller/src/controller/update.rs success_text")
}

func parseHomebrewFormulaVersion(formula string) (string, error) {
	panic("unported: mj-controller/src/controller/update.rs parse_homebrew_formula_version")
}

func parseCargoIndexVersion(index string) (string, error) {
	panic("unported: mj-controller/src/controller/update.rs parse_cargo_index_version")
}

// Rust derives: Debug, Deserialize
type cargoIndexEntry struct {
	vers   string `json:"vers"`
	yanked bool   `json:"yanked"` // serde(default)
}

func updateInfoFromRelease(release *gitHubRelease, current string, platform *platform) (updateInfo, bool, error) {
	panic("unported: mj-controller/src/controller/update.rs update_info_from_release")
}

func selectMjAsset(assets []releaseAsset, platform *platform) (releaseAsset, error) {
	panic("unported: mj-controller/src/controller/update.rs select_mj_asset")
}

func isMjArchive(name string) bool {
	panic("unported: mj-controller/src/controller/update.rs is_mj_archive")
}

func platformArchiveExt(platform *platform) string {
	panic("unported: mj-controller/src/controller/update.rs platform_archive_ext")
}

func currentPlatform() (platform, error) {
	panic("unported: mj-controller/src/controller/update.rs current_platform")
}

func parseVersion(raw string) (string, error) {
	panic("unported: mj-controller/src/controller/update.rs parse_version")
}

// What the startup check decided. A successful upgrade never produces a
// value: the process re-execs into the new binary.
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
	panic("unported: mj-controller/src/controller/update.rs StartupUpdateOutcome::failed")
}

// Rust: `StartupUpdateOutcome::dashboard_notice`.
func StartupUpdateOutcomeDashboardNotice(self StartupUpdateOutcome) StartupUpdateNotice {
	panic("unported: mj-controller/src/controller/update.rs StartupUpdateOutcome::dashboard_notice")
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
// Runs on every interactive startup before the daemon or dashboard starts.
// The version fetch is time-boxed, and interactive package-manager runs share
// the terminal like any foreground command, so this must never be called
// from a UI render path.
func CheckPromptAndApply(ctx context.Context) StartupUpdateOutcome {
	panic("unported: mj-controller/src/controller/update.rs check_prompt_and_apply")
}

func configuredSSHDaemonHost() (string, bool) {
	panic("unported: mj-controller/src/controller/update.rs configured_ssh_daemon_host")
}

func promptForUpdate(version string, method InstallMethod, sshHost *string) (bool, error) {
	panic("unported: mj-controller/src/controller/update.rs prompt_for_update")
}

func updatePrompt(version string, method InstallMethod, currentVersion string, sshHost *string) string {
	panic("unported: mj-controller/src/controller/update.rs update_prompt")
}

func readUpdateAnswer(input *bufio.Reader, defaultYes bool) (bool, error) {
	panic("unported: mj-controller/src/controller/update.rs read_update_answer")
}

func promptAnswerIsYes(answer string, defaultYes bool) bool {
	panic("unported: mj-controller/src/controller/update.rs prompt_answer_is_yes")
}

func managedUpdateNotice(version string, method InstallMethod, currentVersion string, sshHost *string) (string, bool) {
	panic("unported: mj-controller/src/controller/update.rs managed_update_notice")
}

func npmUpgradeCommand() *exec.Cmd {
	panic("unported: mj-controller/src/controller/update.rs npm_upgrade_command")
}

func brewUpdateCommand() *exec.Cmd {
	panic("unported: mj-controller/src/controller/update.rs brew_update_command")
}

func brewUpgradeCommand() *exec.Cmd {
	panic("unported: mj-controller/src/controller/update.rs brew_upgrade_command")
}

// Runs the channel's own upgrade command in the foreground with its live
// output on the terminal. `run_inherited` keeps stdin closed so neither
// package manager can stop to ask a question nobody is there to answer.
func runManagedUpgrade(version string, method InstallMethod) (restartTarget, error) {
	panic("unported: mj-controller/src/controller/update.rs run_managed_upgrade")
}

// How the process restarts after a successful upgrade.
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
	panic("unported: mj-controller/src/controller/update.rs managed_restart_target")
}

func restartCurrentProcess(target restartTarget) error {
	panic("unported: mj-controller/src/controller/update.rs restart_current_process")
}

func downloadApplyAndRestart(ctx context.Context, update *updateInfo) error {
	panic("unported: mj-controller/src/controller/update.rs download_apply_and_restart")
}

func downloadBytes(ctx context.Context, urlArg string) ([]byte, error) {
	panic("unported: mj-controller/src/controller/update.rs download_bytes")
}

func verifyChecksum(ctx context.Context, update *updateInfo, archive []byte) error {
	panic("unported: mj-controller/src/controller/update.rs verify_checksum")
}

func sha256Hex(bytesArg []byte) string {
	panic("unported: mj-controller/src/controller/update.rs sha256_hex")
}

// Extract the complete application bundle before changing any installed file.
// Companions can be retired in future releases, but mj itself is mandatory.
func installReleaseArchive(currentExe string, archiveName string, archiveBytes []byte) (string, error) {
	panic("unported: mj-controller/src/controller/update.rs install_release_archive")
}

func sweepReplacedFiles(directory string) {
	panic("unported: mj-controller/src/controller/update.rs sweep_replaced_files")
}

// Rust: #[cfg(not(windows))]
func replaceInstalledFile(staged string, target string) error {
	panic("unported: mj-controller/src/controller/update.rs replace_installed_file")
}

// Rust also defines `replace_installed_file` under #[cfg(windows)]; one Go declaration covers both.

// Rust: #[cfg(any(windows, test))]
func replaceInstalledFileRenameAside(staged string, target string) error {
	panic("unported: mj-controller/src/controller/update.rs replace_installed_file_rename_aside")
}

func stageReleaseArchive(archiveName string, archiveBytes []byte, directory string) ([]string, error) {
	panic("unported: mj-controller/src/controller/update.rs stage_release_archive")
}

func stageArchiveBinary(directory string, path string, isFile bool, contents io.Reader) (string, bool, error) {
	panic("unported: mj-controller/src/controller/update.rs stage_archive_binary")
}

// Rust: #[cfg(unix)]
func stripQuarantine(path string) {
	panic("unported: mj-controller/src/controller/update.rs strip_quarantine")
}

// Rust also defines `strip_quarantine` under #[cfg(not(unix))]; one Go declaration covers both.
