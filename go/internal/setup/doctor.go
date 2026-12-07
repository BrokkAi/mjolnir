// Port of mj-setup/src/doctor.rs.

// Actionable host and configuration prerequisite checks.

package setup

import (
	"io"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

const smokeTestImage = "ubuntu:24.04"

// The official signed package Apple publishes for its container runtime.
const AppleContainerInstallURL = "https://github.com/apple/container#initial-install"

// How long a single prerequisite probe may take before doctor reports it as a
// fixable check instead of waiting for it.
//
// Every probe outside the opt-in smoke tests is a local or short network call,
// so this only ever fires for a wedged runtime socket, a blackholed network,
// or a credential helper waiting on something that will never arrive.
const ProbeTimeout time.Duration = 15 * time.Second

// The executor `mj doctor` and first-run setup run their prerequisite probes
// through: one deadline per probe, so a wedged runtime cannot hang the run.
func ProbeExecutor() core.BoundedProcessExecutor {
	panic("unported: mj-setup/src/doctor.rs probe_executor")
}

// Rust: #[serde(rename_all = "lowercase")]
type CheckStatus string

const (
	CheckStatusReady       CheckStatus = "ready"
	CheckStatusWarning     CheckStatus = "warning"
	CheckStatusFixable     CheckStatus = "fixable"
	CheckStatusUnsupported CheckStatus = "unsupported"
)

func (c CheckStatus) Label() string {
	panic("unported: mj-setup/src/doctor.rs CheckStatus::label")
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize
type DoctorCheck struct {
	ID          string      `json:"id"`
	Title       string      `json:"title"`
	Status      CheckStatus `json:"status"`
	Detail      string      `json:"detail"`
	Remediation *string     `json:"remediation"`
}

// Rust: `DoctorCheck::ready`.
func doctorCheckReady(id string, title string, detail string) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs DoctorCheck::ready")
}

// Rust: `DoctorCheck::warning`.
func doctorCheckWarning(id string, title string, detail string, remediation string) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs DoctorCheck::warning")
}

func (d *DoctorCheck) withPreflightWarnings(warnings []targets.ContainerPreflightWarning) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs DoctorCheck::with_preflight_warnings")
}

// Rust: `DoctorCheck::fixable`.
func DoctorCheckFixable(id string, title string, detail string, remediation string) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs DoctorCheck::fixable")
}

// Rust: `DoctorCheck::unsupported`.
func doctorCheckUnsupported(id string, title string, detail string) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs DoctorCheck::unsupported")
}

type DoctorOptions struct {
	Smoke bool
}

type InstructionsPlatform int

const (
	InstructionsPlatformLinux InstructionsPlatform = iota
	InstructionsPlatformMacos
)

func RunCurrent(options DoctorOptions) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs run_current")
}

func RunWith(executor core.CommandExecutor, applePlatform targets.ApplePlatform, options DoctorOptions) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs run_with")
}

// The same checks as [`run_with`], against an explicit configuration file.
//
// First-run setup uses this to report on the configuration it just wrote, so a
// first run ends with exactly the summary and remediations `mj doctor`
// would print.
func RunWithConfigPath(configPath string, executor core.CommandExecutor, applePlatform targets.ApplePlatform, options DoctorOptions) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs run_with_config_path")
}

func gitChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs git_checks")
}

// [`ssh_validation_command`] that, like the connectivity probe, never accepts
// a new host key, even when the target normally uses accept-new.
func strictSSHValidationCommand(ssh *core.SshTarget, remoteArgs []string, purpose string) core.CommandSpec {
	panic("unported: mj-setup/src/doctor.rs strict_ssh_validation_command")
}

func gitVersionCheck(id string, location string, command core.CommandSpec, executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs git_version_check")
}

func buildCacheChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs build_cache_checks")
}

func remoteBuildCacheChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs remote_build_cache_checks")
}

func nitroRemoteCacheProbe(ssh *core.SshTarget, remote string, region *string, namespace string, executor core.CommandExecutor) (bool, string, error) {
	panic("unported: mj-setup/src/doctor.rs nitro_remote_cache_probe")
}

// Report removed workspaces whose mbx build output Mjolnir could not release.
// Nothing is reported when every recent release succeeded.
func buildCacheReleaseCheck(failures []buildcache.ReleaseFailure) (DoctorCheck, bool) {
	panic("unported: mj-setup/src/doctor.rs build_cache_release_check")
}

func retiredHarnessSessionsCheck() (DoctorCheck, bool) {
	panic("unported: mj-setup/src/doctor.rs retired_harness_sessions_check")
}

// Nested in `retired_harness_sessions_check` in Rust.
const retiredHarnessSessionsCheckID = "store.retired_harnesses"

// Nested in `retired_harness_sessions_check` in Rust.
const retiredHarnessSessionsCheckTitle = "Retired-harness sessions"

// Report the environment a session worker on this machine starts from.
//
// Show the shell, how long its startup took, and the Node tools a session will
// find. A missing Node runtime is not fatal: the worker installs its pinned
// Node distribution with curl before a Node-based harness starts. Doctor only
// warns when neither a complete system runtime nor the downloader is present.
// Rust: #[cfg(unix)]
func sessionEnvironmentCheck() (DoctorCheck, bool) {
	panic("unported: mj-setup/src/doctor.rs session_environment_check")
}

// Rust also defines `session_environment_check` under #[cfg(not(unix))]; one Go declaration covers both.

// Rust: #[cfg(unix)]
func sessionEnvironmentCheckFrom(shell string, environment map[string]string, elapsed time.Duration) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs session_environment_check_from")
}

// Rust: #[cfg(unix)]
func resolveOnPath(path string, name string) (string, bool) {
	panic("unported: mj-setup/src/doctor.rs resolve_on_path")
}

// Rust: #[cfg(unix)]
func joinEnglish(items []string) string {
	panic("unported: mj-setup/src/doctor.rs join_english")
}

func harnessDiscoveryCheck(config configStatus, executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs harness_discovery_check")
}

func harnessDiscoveryCheckFrom(discovered []DiscoveredHome, hasConfiguredProfiles bool, settingsKey string) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs harness_discovery_check_from")
}

// The key that opens Settings, as the help overlay labels it (`ctrl+b s`
// by default). Without a readable configuration the default bindings apply.
func settingsKey(config *core.Config) string {
	panic("unported: mj-setup/src/doctor.rs settings_key")
}

func AllReady(checks []DoctorCheck) bool {
	panic("unported: mj-setup/src/doctor.rs all_ready")
}

func RenderHuman(checks []DoctorCheck, output io.Writer) error {
	panic("unported: mj-setup/src/doctor.rs render_human")
}

func SetupInstructions(platform InstructionsPlatform) string {
	panic("unported: mj-setup/src/doctor.rs setup_instructions")
}

// Why `mj doctor` has no configuration for the checks that need one.
//
// The cases call for different advice, so every dependent check is told
// which one it is: a file this build cannot read because a newer Mjolnir
// wrote it is not broken, and telling the user to fix or replace it would
// destroy that build's settings; a file that does not exist yet has nothing
// to fix (R14-3).
type configGap interface{ isConfigGap() }

// A newer Mjolnir wrote the file; the value is the version it carries.
type configGapNewerVersion struct {
	value uint32
}

// There is no file yet. The first `mj` that adds an agent profile writes it.
type configGapMissing struct{}

// The file is not valid Mjolnir TOML.
type configGapUnreadable struct{}

func (configGapNewerVersion) isConfigGap() {}
func (configGapMissing) isConfigGap()      {}
func (configGapUnreadable) isConfigGap()   {}

// What a dependent check waits for, completing "cannot be checked
// until ...".
// Rust: `ConfigGap::awaited`.
func configGapAwaited(self configGap) string {
	panic("unported: mj-setup/src/doctor.rs ConfigGap::awaited")
}

// The fix for a check that waits for a configuration it can read.
//
// It names plain `mj doctor`: the checks are the same in the human and
// the JSON report, and a person reading the human one has no use for
// `--json` (R14-3).
// Rust: `ConfigGap::remediation`.
func configGapRemediation(self configGap) string {
	panic("unported: mj-setup/src/doctor.rs ConfigGap::remediation")
}

// What a dependent check works from: the loaded configuration, or why there
// is none.
type configStatus = sessionruntime.Result[*core.Config]

// What a check reports when the configuration came from a newer Mjolnir.
//
// Nothing about the check can be evaluated, and nothing the user does to
// `config.toml` would help, so the check skips and names the one real fix.
func newerConfigSkip(id string, title string, version uint32) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs newer_config_skip")
}

func configurationChecks(path string) (sessionruntime.Result[core.Config], []DoctorCheck) {
	panic("unported: mj-setup/src/doctor.rs configuration_checks")
}

// Whether the running daemon is this build.
//
// Two Mjolnir builds carry the same version string, so the version line in
// `mj daemon status` cannot answer it. A daemon left over from before a
// rebuild keeps serving the old code, and, when its executable was unlinked
// by the rebuild, also loses every portable worker source it would have
// pinned. Both are invisible without this check.
func daemonBuildCheck() DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs daemon_build_check")
}

// Nested in `daemon_build_check` in Rust.
const daemonBuildCheckID = "daemon.build"

// Nested in `daemon_build_check` in Rust.
const daemonBuildCheckTitle = "Daemon build"

// Whether a new session would run the worker binary as it is on disk now.
//
// The daemon copies each worker it can find into a content-addressed cache
// when it starts and serves that copy for the rest of its life, so rebuilding
// `mj-worker` does not reach a running daemon. Nothing else reports this, and
// the digests are what make it checkable at all: two worker builds differ by
// content, not by name or version.
func workerFreshnessChecks(config configStatus) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs worker_freshness_checks")
}

// The architectures this configuration needs a portable Linux worker for.
func containerWorkerArchitectures(config configStatus) []string {
	panic("unported: mj-setup/src/doctor.rs container_worker_architectures")
}

// Container platforms name architectures the way Docker does; worker files
// are named the way Rust target triples do.
func normalizedWorkerArchitecture(platformArch string) string {
	panic("unported: mj-setup/src/doctor.rs normalized_worker_architecture")
}

// The digests the daemon's immutable worker cache holds.
//
// Each daemon start removes the pins its snapshot does not use, but a start
// that found the cache busy keeps older ones, so this is reported rather than
// judged.
func pinnedWorkerDigests() []string {
	panic("unported: mj-setup/src/doctor.rs pinned_worker_digests")
}

// Whether a worker file was written after the daemon started.
//
// The daemon copies the file it finds at startup, so a later modification is
// exactly the case where the running daemon serves older content.
func workerChangedSinceDaemonStart(path string, startedAt string) (bool, error) {
	panic("unported: mj-setup/src/doctor.rs worker_changed_since_daemon_start")
}

// The targets the build-cache and worker-binary checks cover: every target
// the user configured, plus each standard local target
// ([`Config::with_local_targets`]) whose engine check in `engine_checks`
// passed. That is the set a new session can use. With no target blocks in
// config.toml, the built-in `podman` target on a host with working Podman
// still needs a worker (launch finding R5-2). A standard target whose
// engine is unavailable is shown as unavailable and needs none.
func offeredTargets(config *core.Config, engineChecks []*DoctorCheck) core.Config {
	panic("unported: mj-setup/src/doctor.rs offered_targets")
}

func workerBinaryChecks(config configStatus) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs worker_binary_checks")
}

// One worker check per bare SSH target: the worker the host's own platform
// needs, which the daemon refuses a launch without (RVE-2). A macOS host
// needs a Darwin worker, not the Linux one a container check looks for.
func sshBareWorkerChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_bare_worker_checks")
}

// One worker-binary check. `known_arch` is the architecture the target kind
// itself fixes, such as Apple container's Apple-silicon-only images; `None`
// takes it from the container's `platform`, else this machine's.
func workerBinaryCheckOn(id string, container *core.ContainerTemplate, knownArch *string) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs worker_binary_check_on")
}

func workerSourceCheck(checkID string, title string, triple string, source sessionruntime.Result[workerstaging.WorkerBinaryAvailability]) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs worker_source_check")
}

func containerArchitecture(platform *string) (string, error) {
	panic("unported: mj-setup/src/doctor.rs container_architecture")
}

func appleContainerImage(config configStatus) string {
	panic("unported: mj-setup/src/doctor.rs apple_container_image")
}

// Platform support and daemon readiness shared by setup and doctor.
func AppleContainerRuntimeCheck(platform *targets.ApplePlatform, executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs apple_container_runtime_check")
}

func appleContainerObservationCheck(id string, title string, observation sessionruntime.Result[targets.AppleContainerObservation]) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs apple_container_observation_check")
}

func AppleContainerCheck(platform *targets.ApplePlatform, executor core.CommandExecutor, smoke bool, image string) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs apple_container_check")
}

func appleContainerSmokeTest(ssh *core.SshTarget, target *core.TargetsTargetTemplate, executor core.CommandExecutor) error {
	panic("unported: mj-setup/src/doctor.rs apple_container_smoke_test")
}

// What one repository still holds from a Mjolnir review capture.
//
// Rust derives: Debug, Default, PartialEq, Eq
type ReviewResidue struct {
	// Durable `refs/mj/*` refs and legacy `refs/hel/*` refs in the repository.
	Refs []string
	// Scratch index files left in the Git directory by an interrupted capture.
	ScratchIndexes []string
}

func (r *ReviewResidue) isEmpty() bool {
	panic("unported: mj-setup/src/doctor.rs ReviewResidue::is_empty")
}

// Read what a repository still holds from Mjolnir's review captures.
//
// Releases before this one staged the whole working tree into the user's own
// object store and pinned it with two refs, and a capture that was killed
// partway left its scratch index behind. Linked worktrees pin their baselines
// under `refs/mj/worktrees/` (formerly `refs/hel/worktrees/`). Review
// residue is the user's to remove, so this only reads. The managed base is
// retained state and must stay rooted for Git GC.
func DoctorReviewResidue(repository string) ReviewResidue {
	panic("unported: mj-setup/src/doctor.rs review_residue")
}

// Appends every loose ref stored under `directory`, named from `prefix`.
func looseRefs(directory string, prefix string, refs *[]string) {
	panic("unported: mj-setup/src/doctor.rs loose_refs")
}

// The repositories a person works in by hand, where review leftovers are
// worth reporting.
//
// These are the configured bundle repositories and the directories sessions
// started with `--project-directory` use. A session's own managed checkout
// (`<repository>/.mj/clones/<id>` or `<repository>/.mj/worktrees/<id>`) is
// Mjolnir's working state, not a leftover, so it is never reported. Neither is
// a repository a live session is working in, because its refs are in use; a
// linked worktree shares its refs with the repository it came from, so a live
// worktree session keeps that repository out too.
func reviewResidueRepositoriesForState(configured []string, state *core.StateState) []string {
	panic("unported: mj-setup/src/doctor.rs review_residue_repositories_for_state")
}

// Whether `path` is at or under `<repository>/.mj/clones/<id>` or
// `<repository>/.mj/worktrees/<id>`.
func isInsideManagedCheckout(path string) bool {
	panic("unported: mj-setup/src/doctor.rs is_inside_managed_checkout")
}

// Report Mjolnir's own leftovers in the repositories the configuration names.
//
// This deletes nothing. Removing refs and running `git gc` in someone else's
// repository without asking is the same mistake as writing to it without
// asking, which is what left this residue in the first place.
func reviewResidueChecks(config configStatus) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs review_residue_checks")
}
