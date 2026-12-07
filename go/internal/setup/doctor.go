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

func harnessChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs harness_checks")
}

// What AWS credentials a Bedrock profile's sessions receive. Without a
// `[profiles.<id>.aws]` role they receive the controller host's own
// credentials; with one, credentials limited to the role, which is tested
// here with a real `AssumeRole` call so a broken trust policy or policy
// shows up before a session fails to start. A target the role cannot apply
// to (raw local, EC2, or one that sets its own AWS credentials) is reported
// by itself with the reason, whether or not another target is scoped.
func awsScopeCheck(id string, profile *core.HarnessProfile, targetsArg map[string]core.TargetTemplate, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs aws_scope_check")
}

// Login failures observed by the running daemon, even when a local file
// still exists and claims hours of lifetime.
func LoginChecks(failures map[string]string) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs login_checks")
}

// The readiness of one profile: its home, and whether it can authenticate.
func harnessProfileCheck(id string, profile *core.HarnessProfile, executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs harness_profile_check")
}

// Probe the same AWS environment the harness uses, without requiring a native
// Claude or Codex login. The CLI is optional for SDK credential chains.
func awsHarnessAuthenticationCheck(id string, profile *core.HarnessProfile, executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs aws_harness_authentication_check")
}

// One sentence saying what a profile is: its harness, where its quota comes
// from, and whether sub-agents may use it. Quota ranking and
// delegation both depend on these, and none of them shows in the profile's
// own table in config.toml.
func profileSummary(profile *core.HarnessProfile) string {
	panic("unported: mj-setup/src/doctor.rs profile_summary")
}

// Where a profile's quota report comes from, in the terms the quota refresh
// uses: a Codex profile reads ChatGPT's quota only through Codex's own
// OpenAI login.
func profileQuotaSource(profile *core.HarnessProfile) string {
	panic("unported: mj-setup/src/doctor.rs profile_quota_source")
}

// The secrets file's permissions, and credentials written into `config.toml`
// as plain text that belong in it instead.
//
// `config.toml` is copied into isolated instances, pasted into bug reports,
// and read by agents diagnosing a setup, so a credential in it travels with
// it. `secrets.toml` beside it is read only when a reference names one of
// its entries and is never copied with the configuration.
func secretChecks(config configStatus, configPath string) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs secret_checks")
}

// A warning naming each literal environment value under `owner` whose
// variable name suggests a credential.
func plainTextCredentialCheck(owner string, environment *core.Environment, secrets string) (DoctorCheck, bool) {
	panic("unported: mj-setup/src/doctor.rs plain_text_credential_check")
}

// Report the shared sub-agent limit and enabled-profile behavior.
func subagentPolicyChecks(config configStatus) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs subagent_policy_checks")
}

// How many sub-agents a session may start, and on which profiles. Whether a
// given session uses Mjolnir sub-agents at all is a per-session choice, not
// a global policy, so this check only describes the shared limits.
func subagentPolicyCheck(config *core.Config) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs subagent_policy_check")
}

// Point an unauthenticated profile at `mj login`, which already knows how to
// sign each harness in.
//
// The program and arguments below are named only for the reader's benefit;
// the actual `mj login` path prefers ACP and uses this CLI command as its
// fallback, so this text should mention both rather than claim only one.
func harnessLoginRemediation(id string, profile *core.HarnessProfile) string {
	panic("unported: mj-setup/src/doctor.rs harness_login_remediation")
}

// Host Podman prerequisites, then one image check per `local-podman` target.
//
// The image checks run only after the host preflight passes, because a broken
// Podman installation already reports its own actionable check.
func podmanChecks(config configStatus, executor core.CommandExecutor, smoke bool, platform *targets.ApplePlatform) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs podman_checks")
}

// An image check for a standard local target the user never configured.
// The dashboard downloads that image itself when it starts, so a missing
// image is a warning rather than a fault.
func builtinImageCheck(config configStatus, targetID string, check DoctorCheck, smoke bool) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs builtin_image_check")
}

// Doctor checks the same target set the dashboard lists: the configured
// targets plus the standard local ones [`Config::with_local_targets`]
// supplies whether or not their engine is installed. A standard target whose
// engine is missing or not running is reported as unavailable, as the
// dashboard's Targets pane marks it, rather than as a fault to fix: nobody
// asked for it. A target the user configured keeps the fixable result; a
// block that only repeats a standard target does not count as configured
// ([`Config::configures_target`]).
func builtinTargetAvailability(check DoctorCheck, explicit bool, engine string, targetID string) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs builtin_target_availability")
}

func podmanCheck(config configStatus, executor core.CommandExecutor, platform *targets.ApplePlatform) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs podman_check")
}

// Probe the local rootless Podman prerequisites and phrase the result as a
// doctor check.
//
// This is the single source of truth for Podman availability wording and
// remediation. Settings runtime discovery calls it directly so its runtime
// list reports the same detail and fix that `mj doctor` would.
func LocalPodmanRuntimeCheck(executor core.CommandExecutor, platform *targets.ApplePlatform) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs local_podman_runtime_check")
}

func localPodmanTargets(config *core.Config) []struct {
	V0 string
	V1 *core.ContainerTemplate
} {
	panic("unported: mj-setup/src/doctor.rs local_podman_targets")
}

func podmanImageChecks(config configStatus, executor core.CommandExecutor, smoke bool) []struct {
	V0 string
	V1 DoctorCheck
} {
	panic("unported: mj-setup/src/doctor.rs podman_image_checks")
}

func podmanImageCheck(id string, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs podman_image_check")
}

// What an image's inspection says about the worker baked into it, as a
// sentence to append, or nothing when the inspection cannot be read.
// Sessions decide by asking the worker itself; this reads the label the
// image build verified against it.
func imageWorkerSummary(inspection []byte) string {
	panic("unported: mj-setup/src/doctor.rs image_worker_summary")
}

func missingImageRemediation(image string) string {
	panic("unported: mj-setup/src/doctor.rs missing_image_remediation")
}

// Host Docker prerequisites, then one image check per `local-docker` target.
func dockerChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs docker_checks")
}

func LocalDockerRuntimeCheck(executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs local_docker_runtime_check")
}

func localDockerTargets(config *core.Config) []struct {
	V0 string
	V1 *core.ContainerTemplate
} {
	panic("unported: mj-setup/src/doctor.rs local_docker_targets")
}

func dockerImageCheck(id string, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs docker_image_check")
}

// The outcome of the shared SSH connectivity probe.
//
// Both SSH-backed checks run this first: an unreachable host makes every
// later probe fail with a misleading message.
type SshConnectivity interface{ isSshConnectivity() }

type SshConnectivityReachable struct{}

type SshConnectivityFailed struct {
	Detail          string
	Remediation     string
	AnsweredNothing bool
}

func (SshConnectivityReachable) isSshConnectivity() {}
func (SshConnectivityFailed) isSshConnectivity()    {}

// Probe `ssh <destination> true` and map any failure to a copy-paste fix.
//
// Hel never generates keys, runs `ssh-copy-id`, or accepts a host key on the
// user's behalf; it only says exactly which command would fix the failure.
func SSHConnectivity(ssh *core.SshTarget, executor core.CommandExecutor) SshConnectivity {
	panic("unported: mj-setup/src/doctor.rs ssh_connectivity")
}

const sshMissingRemediation = "Install an OpenSSH client and put `ssh` on PATH: `sudo apt update && sudo apt install -y openssh-client` (Debian/Ubuntu) or `sudo dnf install -y openssh-clients` (Fedora)."

// What OpenSSH reported, as far as doctor needs to tell the cases apart.
//
// OpenSSH is an external tool, so its wording is the only signal available.
// This is the one place in doctor that reads it; everything downstream works
// from the classification rather than the text.
type sshFailure int

const (
	sshFailureUntrustedHostKey sshFailure = iota
	sshFailureUnauthenticated
	sshFailureClientMissing
	// The host answered nothing at all.
	sshFailureUnreachable
	sshFailureUnrecognized
)

func classifySSHStderr(stderr string) sshFailure {
	panic("unported: mj-setup/src/doctor.rs classify_ssh_stderr")
}

// Nested in `classify_ssh_stderr` in Rust.
var classifySSHStderrUntrustedHostKey = []string{"Host key verification failed", "No ECDSA host key is known", "REMOTE HOST IDENTIFICATION HAS CHANGED"}

// Nested in `classify_ssh_stderr` in Rust.
var classifySSHStderrUnauthenticated = []string{"Permission denied", "Too many authentication failures", "no matching host key", "Authentication failed"}

// Nested in `classify_ssh_stderr` in Rust.
var classifySSHStderrClientMissing = []string{"ssh: command not found", "No such file or directory"}

// Nested in `classify_ssh_stderr` in Rust.
var classifySSHStderrUnreachable = []string{"Connection timed out", "Operation timed out", "No route to host", "Network is unreachable"}

// Map a failure to run `ssh` at all (as opposed to `ssh` exiting nonzero)
// to the command that fixes it.
func sshLaunchFailureRemediation(errorArg error, ssh *core.SshTarget) string {
	panic("unported: mj-setup/src/doctor.rs ssh_launch_failure_remediation")
}

// The host answered nothing: it is asleep, behind a down VPN, or the cloud
// session that exposes it has expired.
func sshUnreachableRemediation(ssh *core.SshTarget) string {
	panic("unported: mj-setup/src/doctor.rs ssh_unreachable_remediation")
}

// Map `ssh -o BatchMode=yes` stderr to the command that fixes it.
func sshFailureRemediation(failure sshFailure, stderr string, ssh *core.SshTarget) string {
	panic("unported: mj-setup/src/doctor.rs ssh_failure_remediation")
}

// The host part of an OpenSSH destination, without any `user@` prefix.
func sshHostOnly(destination string) string {
	panic("unported: mj-setup/src/doctor.rs ssh_host_only")
}

// The identity file provisioning passes, recovered from the built ssh args.
func sshIdentityFile(ssh *core.SshTarget) (string, bool) {
	panic("unported: mj-setup/src/doctor.rs ssh_identity_file")
}

// One check per `ssh-bare` target: can Hel reach the host noninteractively?
// A reachable host also gets its GitHub access check; an unreachable one has
// one problem, not two.
func sshBareChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_bare_checks")
}

// One GitHub access check per local bare target, run on this machine.
func localBareGithubChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs local_bare_github_checks")
}

// The SSH access check, and whether the host answered.
func sshBareCheck(id string, ssh *core.SshTarget, executor core.CommandExecutor) (DoctorCheck, bool) {
	panic("unported: mj-setup/src/doctor.rs ssh_bare_check")
}

// What a failed remote Podman preflight on `destination` says, and the fix.
func SSHPodmanFailure(destination string, errorArg error) (string, string) {
	panic("unported: mj-setup/src/doctor.rs ssh_podman_failure")
}

// The fix for a failed remote Docker preflight on `destination`.
func SSHDockerFailureRemediation(destination string) string {
	panic("unported: mj-setup/src/doctor.rs ssh_docker_failure_remediation")
}

// Two checks per `ssh-podman` target: the same Podman probes run over SSH,
// then the host limits that only bite under provisioning load.
func sshPodmanChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_podman_checks")
}

// The Podman check for one target, paired with whether the host answered SSH
// at all: the caller skips its follow-up probes when it did not.
func sshPodmanCheck(id string, ssh *core.SshTarget, image string, executor core.CommandExecutor, smoke bool) (DoctorCheck, bool) {
	panic("unported: mj-setup/src/doctor.rs ssh_podman_check")
}

func preflightWarningDetails(warnings []targets.ContainerPreflightWarning) string {
	panic("unported: mj-setup/src/doctor.rs preflight_warning_details")
}

func preflightWarningRemediations(warnings []targets.ContainerPreflightWarning) string {
	panic("unported: mj-setup/src/doctor.rs preflight_warning_remediations")
}

// The Podman half of the target's checks, on a host already known reachable.
func sshPodmanRuntimeCheck(checkID string, title string, ssh *core.SshTarget, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_podman_runtime_check")
}

// Host limits that cause provisioning failures under load, read on their own SSH
// round trip so the provisioning preflight never pays for them.
//
// Every crun container takes a session keyring, so `podman run` fails with
// `crun: create keyring` once the login user's keyring quota is exhausted, and
// sshd refuses new connections past `MaxStartups`. `sshd -T` needs root, so the
// directive is read from the config files instead; drop-ins may be unreadable,
// which the script reports rather than guessing. Rootless containers share the
// login user's inotify instances, so Ubuntu's 128 default fails worker bootstrap
// with EMFILE at about 30 containers (#1540).
const sshPodmanHostLimitsScript = `
if [ -r /proc/sys/kernel/keys/maxkeys ]; then
    printf 'keys.max=%s\n' "$(cat /proc/sys/kernel/keys/maxkeys)"
fi
if [ -r /proc/sys/fs/inotify/max_user_instances ]; then
    printf 'inotify.max_user_instances=%s\n' "$(cat /proc/sys/fs/inotify/max_user_instances)"
fi
if [ -r /proc/key-users ]; then
    awk -v uid="$(id -u)" '
        { user = $1; sub(/:$/, "", user) }
        user == uid {
            split($4, quota, "/")
            printf "keys.used=%s\nkeys.quota=%s\n", quota[1], quota[2]
        }
    ' /proc/key-users
fi
unreadable=0
maxstartups=
# A drop-in directory that cannot be listed hides any override it holds.
if [ -d /etc/ssh/sshd_config.d ] && ! [ -r /etc/ssh/sshd_config.d ]; then
    unreadable=1
fi
for file in /etc/ssh/sshd_config /etc/ssh/sshd_config.d/*.conf; do
    [ -e "$file" ] || continue
    if [ -r "$file" ]; then
        match=$(grep -i '^[[:space:]]*maxstartups[[:space:]]' "$file" 2>/dev/null | tail -n 1)
        [ -n "$match" ] && maxstartups=$(printf '%s\n' "$match" | awk '{ print $2 }')
    else
        unreadable=1
    fi
done
[ -n "$maxstartups" ] && printf 'maxstartups=%s\n' "$maxstartups"
[ "$unreadable" = 1 ] && printf 'maxstartups.unreadable=1\n'
exit 0
`

// Keyring use at or above this share of the quota is reported as a warning:
// the remaining headroom is a few concurrent containers, not a comfortable
// margin.
const keyringPressurePercent uint64 = 80

// The fleet template's inotify instance allowance, measured good on morannon.
// Ubuntu's 128 default fails worker bootstrap with EMFILE at about 30
// containers (#1540), so anything below this is reported as low.
const inotifyInstancesHealthy uint64 = 8192

// What `SSH_PODMAN_HOST_LIMITS_SCRIPT` managed to read. Every field is
// optional: an unreadable file is reported, never guessed at.
//
// Rust derives: Debug, Default, PartialEq, Eq
type hostLimits struct {
	keysUsed                *uint64
	keysQuota               *uint64
	keysMax                 *uint64
	inotifyMaxUserInstances *uint64
	maxStartups             *string
	maxStartupsUnreadable   bool
}

func parseHostLimits(stdout []byte) hostLimits {
	panic("unported: mj-setup/src/doctor.rs parse_host_limits")
}

// True when the script produced nothing a reader could act on.
func (h *hostLimits) isEmpty() bool {
	panic("unported: mj-setup/src/doctor.rs HostLimits::is_empty")
}

func (h *hostLimits) keyringIsUnderPressure() bool {
	panic("unported: mj-setup/src/doctor.rs HostLimits::keyring_is_under_pressure")
}

func (h *hostLimits) keyringSentence(destination string) string {
	panic("unported: mj-setup/src/doctor.rs HostLimits::keyring_sentence")
}

func (h *hostLimits) maxStartupsSentence() string {
	panic("unported: mj-setup/src/doctor.rs HostLimits::max_startups_sentence")
}

func (h *hostLimits) inotifySentence(destination string) string {
	panic("unported: mj-setup/src/doctor.rs HostLimits::inotify_sentence")
}

// Report the host limits that made provisioning fail under load. The
// target still works when they cannot be read, so an unreadable host is a
// warning with a manual command, never a `fixable` runtime failure.
func sshPodmanLimitsCheck(id string, ssh *core.SshTarget, executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_podman_limits_check")
}

// One check per host Mjolnir writes to: does the tightest filesystem it
// writes to there have room? The measurement is the daemon capacity
// service's own, and the verdict is the storage owner's rule, so doctor and
// the daemon judge a disk the same way.
func storageChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs storage_checks")
}

// One check per SSH or EC2 machine that no runtime runs on: no session can
// use such a machine, and the check says what probing it found instead.
func machineRuntimeChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs machine_runtime_checks")
}

func machineRuntimeCheck(probe *MachineProbe) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs machine_runtime_check")
}

// One check per `ssh-docker` target: Docker daemon, image, and optional
// remote OverlayFS smoke test, all executed on the SSH host.
func sshDockerChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_docker_checks")
}

func sshDockerCheck(id string, ssh *core.SshTarget, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_docker_check")
}

// One check per `ssh-apple-container` target: the same platform and daemon
// probes the local runtime runs, executed on the SSH host, then the target's
// image and the disposable smoke test.
func sshAppleContainerChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_apple_container_checks")
}

func sshAppleContainerCheck(id string, ssh *core.SshTarget, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_apple_container_check")
}

// One check per `ssh-nitro` target: the host engine's own report (Firecracker,
// the memory pool reserved for sandboxes, the kernel), then the target's image
// and, with `--smoke`, a disposable sandbox.
//
// Doctor only reads. An engine that is not installed yet is not a fault: the
// first launch (or the Targets pane's Test action) installs it.
func sshNitroChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_nitro_checks")
}

func sshNitroCheck(config *core.Config, id string, ssh *core.SshTarget, executor core.CommandExecutor, smoke bool) DoctorCheck {
	panic("unported: mj-setup/src/doctor.rs ssh_nitro_check")
}

// Shared disposable-container identity for every doctor smoke test.
func doctorSmokeID() string {
	panic("unported: mj-setup/src/doctor.rs doctor_smoke_id")
}

func podmanRemediation(errorArg error) string {
	panic("unported: mj-setup/src/doctor.rs podman_remediation")
}

// A Podman failure without its fix, which the check reports separately.
func podmanFailureDetail(errorArg error) string {
	panic("unported: mj-setup/src/doctor.rs podman_failure_detail")
}

// Map a Podman preflight failure to its specific remediation, if one applies.
//
// The preflight reports which postcondition failed on the error itself, so
// the fix is chosen from that probe rather than by matching the message text
// this repository just produced. A failure that is not a probe result, such
// as an unreachable SSH host, has no specific fix here.
func podmanRemediationMatch(errorArg error) (string, bool) {
	panic("unported: mj-setup/src/doctor.rs podman_remediation_match")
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
