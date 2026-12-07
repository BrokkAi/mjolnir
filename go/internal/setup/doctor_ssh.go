// Port of mj-setup/src/doctor.rs (the SSH connectivity, SSH-target, host-limit, storage, nitro and Apple container checks).

package setup

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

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
