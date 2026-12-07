// Port of mj-setup/src/doctor.rs (the SSH connectivity, SSH-target, host-limit, storage, nitro and Apple container checks).

package setup

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/bits"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
	destination := ssh.Destination
	command := core.SSHConnectivityProbe(ssh)
	output, err := executor.Execute(&command)
	if err != nil {
		return SshConnectivityFailed{
			Detail:          fmt.Sprintf("Could not run `ssh %s true`: %s", destination, errAlternate(err)),
			Remediation:     sshLaunchFailureRemediation(err, ssh),
			AnsweredNothing: isCommandTimedOut(err),
		}
	}
	if output.Status != 0 {
		stderr := strings.TrimSpace(core.LossyUTF8(output.Stderr))
		failure := classifySSHStderr(stderr)
		return SshConnectivityFailed{
			Detail:          fmt.Sprintf("`ssh %s true` failed: %s", destination, stderr),
			Remediation:     sshFailureRemediation(failure, stderr, ssh),
			AnsweredNothing: failure == sshFailureUnreachable,
		}
	}
	return SshConnectivityReachable{}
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
	reported := func(signatures []string) bool {
		return slices.ContainsFunc(signatures, func(text string) bool { return strings.Contains(stderr, text) })
	}
	switch {
	case reported(classifySSHStderrUntrustedHostKey):
		return sshFailureUntrustedHostKey
	case reported(classifySSHStderrUnauthenticated):
		return sshFailureUnauthenticated
	case reported(classifySSHStderrClientMissing):
		return sshFailureClientMissing
	case reported(classifySSHStderrUnreachable):
		return sshFailureUnreachable
	default:
		return sshFailureUnrecognized
	}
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
	if isCommandTimedOut(errorArg) {
		return sshUnreachableRemediation(ssh)
	}
	if targets.IsMissingCommand(errorArg) {
		return sshMissingRemediation
	}
	return fmt.Sprintf("Run `ssh %s true` by hand and resolve the error it reports: %s", ssh.Destination, errAlternate(errorArg))
}

// The host answered nothing: it is asleep, behind a down VPN, or the cloud
// session that exposes it has expired.
func sshUnreachableRemediation(ssh *core.SshTarget) string {
	host := sshHostOnly(ssh.Destination)
	return fmt.Sprintf("Check that %s is up and reachable from this machine: wake it, bring up the VPN, or refresh the cloud session that exposes it, then run `ssh %s true` by hand.", host, ssh.Destination)
}

// Map `ssh -o BatchMode=yes` stderr to the command that fixes it.
func sshFailureRemediation(failure sshFailure, stderr string, ssh *core.SshTarget) string {
	destination := ssh.Destination
	switch failure {
	case sshFailureUntrustedHostKey:
		host := sshHostOnly(destination)
		return fmt.Sprintf("Add the host key with `ssh-keyscan -H %s >> ~/.ssh/known_hosts`. Verify the fingerprint out of band before trusting it; if the key changed, remove the stale entry with `ssh-keygen -R %s` first.", host, host)
	case sshFailureUnauthenticated:
		if identity, ok := sshIdentityFile(ssh); ok {
			return fmt.Sprintf("Install your public key on the host with `ssh-copy-id -i %s.pub %s`.", identity, destination)
		}
		return fmt.Sprintf("Install your public key on the host with `ssh-copy-id %s`.", destination)
	case sshFailureClientMissing:
		return sshMissingRemediation
	case sshFailureUnreachable:
		return sshUnreachableRemediation(ssh)
	default:
		return fmt.Sprintf("Run `ssh %s true` by hand and resolve the error it reports: %s", destination, stderr)
	}
}

// The host part of an OpenSSH destination, without any `user@` prefix.
func sshHostOnly(destination string) string {
	if index := strings.LastIndex(destination, "@"); index >= 0 {
		return destination[index+1:]
	}
	return destination
}

// The identity file provisioning passes, recovered from the built ssh args.
func sshIdentityFile(ssh *core.SshTarget) (string, bool) {
	position := slices.Index(ssh.SSHArgs, "-i")
	if position < 0 || position+1 >= len(ssh.SSHArgs) {
		return "", false
	}
	return ssh.SSHArgs[position+1], true
}

// One check per `ssh-bare` target: can Hel reach the host noninteractively?
// A reachable host also gets its GitHub access check; an unreachable one has
// one problem, not two.
func sshBareChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	found := []DoctorCheck{}
	for _, id := range sortedTargetIDs(loaded) {
		bare, ok := loaded.Targets[id].(core.TargetTemplateSshBare)
		if !ok {
			continue
		}
		ssh := core.SshTargetFromSshConnection(&bare.SSH)
		check, reachable := sshBareCheck(id, &ssh, executor)
		found = append(found, check)
		if reachable {
			found = append(found, githubAccessCheck(
				"github.ssh-bare."+id,
				"GitHub access from target "+id,
				bareHostSsh{value: &ssh},
				executor,
			))
		}
	}
	return found
}

// One GitHub access check per local bare target, run on this machine.
func localBareGithubChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	// `localhost` is usually a default target rather than a saved one.
	withLocal := loaded.WithLocalTargets()
	found := []DoctorCheck{}
	for _, id := range sortedTargetIDs(&withLocal) {
		if _, ok := withLocal.Targets[id].(core.TargetTemplateLocalBare); !ok {
			continue
		}
		found = append(found, githubAccessCheck(
			"github.local-bare."+id,
			"GitHub access from target "+id,
			bareHostLocal{},
			executor,
		))
	}
	return found
}

// The SSH access check, and whether the host answered.
func sshBareCheck(id string, ssh *core.SshTarget, executor core.CommandExecutor) (DoctorCheck, bool) {
	checkID := "runtime.ssh-bare." + id
	title := "SSH access for target " + id
	switch connectivity := SSHConnectivity(ssh, executor).(type) {
	case SshConnectivityReachable:
		return doctorCheckReady(
			checkID,
			title,
			fmt.Sprintf("`ssh %s true` succeeds noninteractively from this host.", ssh.Destination),
		), true
	case SshConnectivityFailed:
		return DoctorCheckFixable(checkID, title, connectivity.Detail, connectivity.Remediation), false
	default:
		panic(fmt.Sprintf("unknown SshConnectivity %T", connectivity))
	}
}

// What a failed remote Podman preflight on `destination` says, and the fix.
func SSHPodmanFailure(destination string, errorArg error) (string, string) {
	var remediation string
	if matched, ok := podmanRemediationMatch(errorArg); ok {
		remediation = fmt.Sprintf("On %s: %s See %s.", destination, matched, targets.PodmanDocumentationURL)
	} else {
		remediation = fmt.Sprintf("Verify `ssh %s` succeeds noninteractively from this host, then install rootless Podman 4.0 or newer there. See %s.", destination, targets.PodmanDocumentationURL)
	}
	return podmanFailureDetail(errorArg), remediation
}

// The fix for a failed remote Docker preflight on `destination`.
func SSHDockerFailureRemediation(destination string) string {
	return fmt.Sprintf("Verify `ssh %s` succeeds noninteractively from this host, then install and start Docker Engine there; make sure `docker info` succeeds for the configured SSH user.", destination)
}

// Two checks per `ssh-podman` target: the same Podman probes run over SSH,
// then the host limits that only bite under provisioning load.
func sshPodmanChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	found := []DoctorCheck{}
	for _, id := range sortedTargetIDs(loaded) {
		podman, ok := loaded.Targets[id].(core.TargetTemplateSshPodman)
		if !ok {
			continue
		}
		ssh := core.SshTargetFromSshConnection(&podman.SSH)
		check, reachable := sshPodmanCheck(id, &ssh, podman.ContainerTemplate.Image, executor, smoke)
		probeLimits := reachable && check.Status != CheckStatusUnsupported
		found = append(found, check)
		if probeLimits {
			found = append(found, sshPodmanLimitsCheck(id, &ssh, executor))
		}
	}
	return found
}

// The Podman check for one target, paired with whether the host answered SSH
// at all: the caller skips its follow-up probes when it did not.
func sshPodmanCheck(id string, ssh *core.SshTarget, image string, executor core.CommandExecutor, smoke bool) (DoctorCheck, bool) {
	checkID := "runtime.ssh-podman." + id
	title := "Remote Podman for target " + id
	// Connectivity first: a remote Podman probe on an unreachable host reports
	// a Podman problem the user does not have.
	if failed, ok := SSHConnectivity(ssh, executor).(SshConnectivityFailed); ok {
		return DoctorCheckFixable(checkID, title, failed.Detail, failed.Remediation), false
	}
	return sshPodmanRuntimeCheck(checkID, title, ssh, image, executor, smoke), true
}

func preflightWarningDetails(warnings []targets.ContainerPreflightWarning) string {
	details := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		details = append(details, warning.Detail)
	}
	return strings.Join(details, " ")
}

func preflightWarningRemediations(warnings []targets.ContainerPreflightWarning) string {
	remediations := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		remediations = append(remediations, warning.Remediation)
	}
	return strings.Join(remediations, " ")
}

// The Podman half of the target's checks, on a host already known reachable.
func sshPodmanRuntimeCheck(checkID string, title string, ssh *core.SshTarget, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	destination := ssh.Destination
	preflight, err := targets.VerifySSHPodman(ssh, executor)
	if err != nil {
		var unsupported targets.PodmanUnsupportedOnMacos
		if errors.As(err, &unsupported) {
			return doctorCheckUnsupported(checkID, title, errOuter(err))
		}
		detail, remediation := SSHPodmanFailure(destination, err)
		return DoctorCheckFixable(checkID, title, detail, remediation)
	}
	if !smoke && len(preflight.Warnings) > 0 {
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("Remote rootless Podman %s is available via %s, but %s", preflight.Version, destination, preflightWarningDetails(preflight.Warnings)),
			preflightWarningRemediations(preflight.Warnings),
		)
	}
	if !smoke {
		return doctorCheckReady(
			checkID,
			title,
			fmt.Sprintf("Remote rootless Podman %s is available via %s. Run `mj doctor --json --smoke` to verify the image end to end.", preflight.Version, destination),
		)
	}

	target := smokeTarget(core.TargetsTargetTemplateSshPodman, ssh, image)
	_, err = targets.RunSetupSmokeTest(&target, doctorSmokeID(), executor)
	switch {
	case err == nil && len(preflight.Warnings) > 0:
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("Disposable run/exec/remove smoke test passed for image %s on %s, but %s", image, destination, preflightWarningDetails(preflight.Warnings)),
			preflightWarningRemediations(preflight.Warnings),
		)
	case err == nil:
		return doctorCheckReady(
			checkID,
			title,
			fmt.Sprintf("Disposable run/exec/remove smoke test passed for image %s on %s.", image, destination),
		)
	default:
		return DoctorCheckFixable(
			checkID,
			title,
			fmt.Sprintf("Disposable run/exec/remove smoke test failed for image %s on %s: %s", image, destination, errAlternate(err)),
			fmt.Sprintf("Fix the configured image or Podman runtime on %s, then run `mj doctor --json --smoke` again.", destination),
		)
	}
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
	var limits hostLimits
	for _, line := range docLines(core.LossyUTF8(stdout)) {
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(name) {
		case "keys.used":
			limits.keysUsed = parseU64(value)
		case "keys.quota":
			limits.keysQuota = parseU64(value)
		case "keys.max":
			limits.keysMax = parseU64(value)
		case "inotify.max_user_instances":
			limits.inotifyMaxUserInstances = parseU64(value)
		case "maxstartups":
			if value != "" {
				limits.maxStartups = &value
			}
		case "maxstartups.unreadable":
			limits.maxStartupsUnreadable = value == "1"
		}
	}
	return limits
}

// True when the script produced nothing a reader could act on.
func (h *hostLimits) isEmpty() bool {
	return h.keysUsed == nil &&
		h.keysQuota == nil &&
		h.keysMax == nil &&
		h.inotifyMaxUserInstances == nil &&
		h.maxStartups == nil &&
		!h.maxStartupsUnreadable
}

func (h *hostLimits) keyringIsUnderPressure() bool {
	if h.keysUsed == nil || h.keysQuota == nil || *h.keysQuota == 0 {
		return false
	}
	return saturatingMul(*h.keysUsed, 100) >= saturatingMul(*h.keysQuota, keyringPressurePercent)
}

func (h *hostLimits) keyringSentence(destination string) string {
	if h.keysUsed == nil || h.keysQuota == nil {
		return fmt.Sprintf("The kernel keyring quota for the login user on %s could not be read.", destination)
	}
	system := ""
	if h.keysMax != nil {
		system = fmt.Sprintf(", and `kernel.keys.maxkeys` is %d", *h.keysMax)
	}
	return fmt.Sprintf("The login user on %s holds %d of its %d kernel keyring quota%s.", destination, *h.keysUsed, *h.keysQuota, system)
}

func (h *hostLimits) maxStartupsSentence() string {
	switch {
	case h.maxStartups != nil:
		return fmt.Sprintf("sshd MaxStartups is %s.", *h.maxStartups)
	case h.maxStartupsUnreadable:
		return "sshd MaxStartups is not set in a readable sshd_config file, so sshd's default applies unless an unreadable drop-in overrides it."
	default:
		return "sshd MaxStartups is not set in sshd_config, so sshd's default applies."
	}
}

func (h *hostLimits) inotifySentence(destination string) string {
	if h.inotifyMaxUserInstances != nil {
		return fmt.Sprintf("`fs.inotify.max_user_instances` on %s is %d.", destination, *h.inotifyMaxUserInstances)
	}
	return fmt.Sprintf("The inotify instance limit on %s could not be read.", destination)
}

// Report the host limits that made provisioning fail under load. The
// target still works when they cannot be read, so an unreadable host is a
// warning with a manual command, never a `fixable` runtime failure.
func sshPodmanLimitsCheck(id string, ssh *core.SshTarget, executor core.CommandExecutor) DoctorCheck {
	checkID := "runtime.ssh-podman." + id + ".limits"
	title := "Host limits for target " + id
	destination := ssh.Destination
	manual := func() string {
		return fmt.Sprintf("Read them by hand on %s: `cat /proc/key-users /proc/sys/kernel/keys/maxkeys /proc/sys/fs/inotify/max_user_instances` and `grep -ri maxstartups /etc/ssh/sshd_config /etc/ssh/sshd_config.d`.", destination)
	}
	command := core.SSHValidationCommand(
		ssh,
		[]string{"sh", "-c", sshPodmanHostLimitsScript},
		"read ssh-podman host limits",
	)
	var limits hostLimits
	output, err := executor.Execute(&command)
	switch {
	case err == nil && output.Status == 0:
		limits = parseHostLimits(output.Stdout)
	case err == nil:
		stderr := strings.TrimSpace(core.LossyUTF8(output.Stderr))
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("Could not read the kernel keyring quota, inotify instance limit, or sshd MaxStartups from %s: %s", destination, stderr),
			manual(),
		)
	default:
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("Could not read the kernel keyring quota, inotify instance limit, or sshd MaxStartups from %s: %s", destination, errOuter(err)),
			manual(),
		)
	}
	if limits.isEmpty() {
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("%s reported no readable kernel keyring, inotify, or sshd limits.", destination),
			manual(),
		)
	}
	detail := fmt.Sprintf("%s %s %s", limits.keyringSentence(destination), limits.maxStartupsSentence(), limits.inotifySentence(destination))
	if limits.inotifyMaxUserInstances != nil && *limits.inotifyMaxUserInstances < inotifyInstancesHealthy {
		max := *limits.inotifyMaxUserInstances
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("%s Rootless containers share the login user's inotify instances; the Ubuntu default of 128 fails worker bootstrap with `Too many open files` at about 30 containers.", detail),
			fmt.Sprintf("Raise `fs.inotify.max_user_instances` and `user.max_inotify_instances` from %d to %d with sysctl on %s; hosts mj makes get /etc/sysctl.d/90-mj-limits.conf from `mj ec2 create` or `mj ec2 tune`.", max, inotifyInstancesHealthy, destination),
		)
	}
	if limits.keyringIsUnderPressure() {
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("%s Every container takes a session keyring, so `podman run` fails with `crun: create keyring` once the quota is gone.", detail),
			fmt.Sprintf("Raise `kernel.keys.maxkeys` and `kernel.keys.maxbytes` with sysctl on %s, and close finished sessions promptly.", destination),
		)
	}
	return doctorCheckReady(checkID, title, detail)
}

// One check per host Mjolnir writes to: does the tightest filesystem it
// writes to there have room? The measurement is the daemon capacity
// service's own, and the verdict is the storage owner's rule, so doctor and
// the daemon judge a disk the same way.
func storageChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	ctl := controller.Controller{Config: *loaded, State: core.StateState{}}
	// measure is one host's check, or false when the host is left to its
	// access check.
	measure := func(target core.DeploymentCapacityTarget) (DoctorCheck, bool) {
		checkID := "storage." + target.ID
		title := "Free space on " + target.Host
		unmeasured := func(detail string, remediation string) (DoctorCheck, bool) {
			return doctorCheckWarning(checkID, title, "Could not measure free space: "+detail, remediation), true
		}
		var home *string
		var filesystems []core.FilesystemSpace
		if target.Local {
			measuredHome, measured, err := targets.MeasureLocalStorage(target.LocalStoragePaths, executor)
			if err != nil {
				return unmeasured(errAlternate(err), "Check that `df` runs here.")
			}
			home, filesystems = measuredHome, measured
		} else {
			if len(target.Probes) == 0 {
				return DoctorCheck{}, false
			}
			probe := target.Probes[0]
			output, err := executor.Execute(&probe)
			switch {
			case err != nil:
				return unmeasured(errAlternate(err), "Check that the host is reachable and `df` runs on it.")
			case output.Status == 0:
				home, filesystems = core.ParseStorageLines(output.Stdout)
			// An unreachable host is reported by its access check.
			case probe.SSHDestination != nil && output.Status == 255:
				return DoctorCheck{}, false
			default:
				return unmeasured(strings.TrimSpace(core.LossyUTF8(output.Stderr)), "Check that `df` runs on the host.")
			}
		}
		view := core.TargetStorageViewEvaluate(target.Host, home, filesystems, nil, func(*core.FilesystemSpace) *string { return nil }, nil)
		// Every filesystem, with its free space and root reserve, one
		// per line; the check takes the worst one's status.
		lines := strings.Join(view.FilesystemLines(), "; ")
		flagged := func(condition core.StorageCondition) string {
			var mounts []string
			for _, filesystem := range view.Filesystems {
				if filesystem.Condition == condition {
					mounts = append(mounts, filesystem.Mount)
				}
			}
			return strings.Join(mounts, ", ")
		}
		worst := view.Worst()
		if worst == nil {
			return doctorCheckWarning(
				checkID,
				title,
				"The probe reported no filesystem.",
				"Check that `df -Pk` runs on the host.",
			), true
		}
		switch worst.Condition {
		case core.StorageConditionOk:
			return doctorCheckReady(checkID, title, lines+"."), true
		case core.StorageConditionLow:
			return doctorCheckWarning(
				checkID,
				title,
				fmt.Sprintf("Disk low on %s: %s.", flagged(core.StorageConditionLow), lines),
				fmt.Sprintf("Free space on %s before it fills up.", target.Host),
			), true
		default:
			return DoctorCheckFixable(
				checkID,
				title,
				fmt.Sprintf("Disk full on %s: %s. Mjolnir refuses writes there, and sessions that write there wait instead of restarting.", flagged(core.StorageConditionFull), lines),
				fmt.Sprintf("Free at least %s on %s of %s.", core.FormatBytes(core.WriteReserveBytes), flagged(core.StorageConditionFull), target.Host),
			), true
		}
	}
	found := []DoctorCheck{}
	for _, target := range ctl.DeploymentCapacityTargets() {
		if target.Kind != core.DeploymentCapacityKindHost {
			continue
		}
		if check, ok := measure(target); ok {
			found = append(found, check)
		}
	}
	return found
}

// One check per SSH or EC2 machine that no runtime runs on: no session can
// use such a machine, and the check says what probing it found instead.
func machineRuntimeChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	found := []DoctorCheck{}
	for id, machine := range loaded.MachinesWithoutRuntimes() {
		probe, ok := ProbeMachine(id, machine, executor)
		if !ok {
			continue
		}
		found = append(found, machineRuntimeCheck(&probe))
	}
	return found
}

func machineRuntimeCheck(probe *MachineProbe) DoctorCheck {
	id := probe.MachineID
	checkID := fmt.Sprintf("machine.%s", id)
	title := fmt.Sprintf("Runtimes for machine %s", id)
	missing := fmt.Sprintf("Machine %s has no runtime, so no session can run there", id)
	switch outcome := probe.Outcome.(type) {
	case MachineProbeOutcomeUnreachable:
		reason := "its SSH check failed"
		if outcome.AnsweredNothing {
			reason = "it did not answer"
		}
		return DoctorCheckFixable(
			checkID,
			title,
			fmt.Sprintf("%s, and %s: %s", missing, reason, outcome.Detail),
			outcome.Remediation,
		)
	case MachineProbeOutcomeAnswered:
		if len(probe.Runtimes()) == 0 {
			var found []string
			var remediations []string
			for runtime := range probe.Rejected() {
				detail := strings.TrimSpace(runtime.Detail)
				stop := "."
				if strings.HasSuffix(detail, ".") {
					stop = ""
				}
				found = append(found, fmt.Sprintf("%s: %s%s", runtime.Kind.Label(), detail, stop))
				if runtime.Remediation != nil {
					remediations = append(remediations, strings.TrimSpace(*runtime.Remediation))
				}
			}
			return DoctorCheckFixable(
				checkID,
				title,
				fmt.Sprintf("%s, and it can run none. %s", missing, strings.Join(found, " ")),
				strings.Join(remediations, " "),
			)
		}
		var kinds []string
		for runtime := range probe.Usable() {
			kinds = append(kinds, runtime.Kind.Label())
		}
		return DoctorCheckFixable(
			checkID,
			title,
			fmt.Sprintf("%s. It can run these runtimes: %s.", missing, strings.Join(kinds, ", ")),
			"Start `mj` to add them.",
		)
	default:
		panic(fmt.Sprintf("unknown MachineProbeOutcome %T", outcome))
	}
}

// One check per `ssh-docker` target: Docker daemon, image, and optional
// remote OverlayFS smoke test, all executed on the SSH host.
func sshDockerChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	found := []DoctorCheck{}
	for _, id := range sortedTargetIDs(loaded) {
		docker, ok := loaded.Targets[id].(core.TargetTemplateSshDocker)
		if !ok {
			continue
		}
		ssh := core.SshTargetFromSshConnection(&docker.SSH)
		found = append(found, sshDockerCheck(id, &ssh, docker.ContainerTemplate.Image, executor, smoke))
	}
	return found
}

func sshDockerCheck(id string, ssh *core.SshTarget, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	checkID := "runtime.ssh-docker." + id
	title := "Remote Docker for target " + id
	destination := ssh.Destination
	if failed, ok := SSHConnectivity(ssh, executor).(SshConnectivityFailed); ok {
		return DoctorCheckFixable(checkID, title, failed.Detail, failed.Remediation)
	}

	preflight, err := targets.VerifySSHDocker(ssh, executor)
	if err != nil {
		return DoctorCheckFixable(checkID, title, errAlternate(err), SSHDockerFailureRemediation(destination))
	}

	if smoke {
		target := smokeTarget(core.TargetsTargetTemplateSshDocker, ssh, image)
		var check DoctorCheck
		mode, err := targets.RunSetupSmokeTest(&target, doctorSmokeID(), executor)
		if err == nil {
			var detail string
			if mode != nil && mode.ReadOnly {
				detail = fmt.Sprintf("Remote Docker %s is available via %s; disposable run/exec/remove and read-only attachment smoke test passed for image %s. %s.", preflight.Version, destination, image, mode.Reason)
			} else {
				detail = fmt.Sprintf("Remote Docker %s is available via %s; disposable run/exec/remove and remote OverlayFS attachment smoke test passed for image %s.", preflight.Version, destination, image)
			}
			check = doctorCheckReady(checkID, title, detail)
		} else {
			check = DoctorCheckFixable(
				checkID,
				title,
				fmt.Sprintf("Disposable run/exec/remove smoke test failed for image %s on %s: %s", image, destination, errAlternate(err)),
				fmt.Sprintf("Fix the configured image or Docker runtime on %s, then run `mj doctor --json --smoke` again.", destination),
			)
		}
		return check.withPreflightWarnings(preflight.Warnings)
	}

	imageCommand := core.SSHCommand(
		core.SshTrafficClassControl,
		ssh,
		[]string{"docker", "image", "inspect", image},
	).WithPurpose("check remote Docker image presence")
	var check DoctorCheck
	output, err := executor.Execute(&imageCommand)
	switch {
	case err == nil && output.Status == 0:
		check = doctorCheckReady(
			checkID,
			title,
			fmt.Sprintf("Remote Docker %s is available via %s; image %s is present.%s Run `mj doctor --json --smoke` to verify remote attachments.", preflight.Version, destination, image, imageWorkerSummary(output.Stdout)),
		)
	case err == nil:
		check = DoctorCheckFixable(
			checkID,
			title,
			fmt.Sprintf("Image %s is not present in remote Docker storage on %s: %s", image, destination, strings.TrimSpace(core.LossyUTF8(output.Stderr))),
			fmt.Sprintf("Pull it on %s with `ssh %s docker pull %s`, or run `mj doctor --json --smoke`.", destination, destination, image),
		)
	default:
		check = DoctorCheckFixable(
			checkID,
			title,
			fmt.Sprintf("Could not inspect remote Docker image %s on %s: %s", image, destination, errOuter(err)),
			fmt.Sprintf("Verify `ssh %s docker info` succeeds, then pull %s on that host.", destination, image),
		)
	}
	return check.withPreflightWarnings(preflight.Warnings)
}

// One check per `ssh-apple-container` target: the same platform and daemon
// probes the local runtime runs, executed on the SSH host, then the target's
// image and the disposable smoke test.
func sshAppleContainerChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	found := []DoctorCheck{}
	for _, id := range sortedTargetIDs(loaded) {
		apple, ok := loaded.Targets[id].(core.TargetTemplateSshAppleContainer)
		if !ok {
			continue
		}
		ssh := core.SshTargetFromSshConnection(&apple.SSH)
		found = append(found, sshAppleContainerCheck(id, &ssh, apple.ContainerTemplate.Image, executor, smoke))
	}
	return found
}

func sshAppleContainerCheck(id string, ssh *core.SshTarget, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	checkID := "runtime.ssh-apple-container." + id
	title := "Remote Apple container for target " + id
	destination := ssh.Destination
	if failed, ok := SSHConnectivity(ssh, executor).(SshConnectivityFailed); ok {
		return DoctorCheckFixable(checkID, title, failed.Detail, failed.Remediation)
	}

	observation, err := targets.ObserveSSHAppleContainer(ssh, executor)
	check := appleContainerObservationCheck(checkID, title, sessionruntime.Result[targets.AppleContainerObservation]{Value: observation, Err: err})
	if (check.Status != CheckStatusReady && check.Status != CheckStatusWarning) ||
		(!smoke && check.Status == CheckStatusWarning) {
		return check
	}

	if smoke {
		target := smokeTarget(core.TargetsTargetTemplateSshAppleContainer, ssh, image)
		if err := appleContainerSmokeTest(ssh, &target, executor); err != nil {
			return DoctorCheckFixable(
				checkID,
				title,
				fmt.Sprintf("Disposable run/exec/remove smoke test failed for image %s on %s: %s", image, destination, errAlternate(err)),
				fmt.Sprintf("Fix the configured image or Apple container runtime on %s, then run `mj doctor --json --smoke` again.", destination),
			)
		}
		return doctorCheckReady(
			checkID,
			title,
			fmt.Sprintf("Apple container on %s passed the disposable run/exec/remove smoke test for image %s.", destination, image),
		)
	}

	// Apple's `container` CLI has no `--format` on `image inspect`, so the
	// exit status is what says the image is present.
	imageCommand := core.SSHCommand(
		core.SshTrafficClassControl,
		ssh,
		[]string{"container", "image", "inspect", image},
	).WithPurpose("check remote Apple container image presence")
	output, err := executor.Execute(&imageCommand)
	switch {
	case err == nil && output.Status == 0:
		return doctorCheckReady(
			checkID,
			title,
			fmt.Sprintf("%s Image %s is present on %s. Run `mj doctor --json --smoke` to verify a disposable run.", check.Detail, image, destination),
		)
	case err == nil:
		return DoctorCheckFixable(
			checkID,
			title,
			fmt.Sprintf("Image %s is not present in Apple container storage on %s: %s", image, destination, strings.TrimSpace(core.LossyUTF8(output.Stderr))),
			fmt.Sprintf("Pull it on %s with `ssh %s container image pull %s`, or run `mj doctor --json --smoke`.", destination, destination, image),
		)
	default:
		return DoctorCheckFixable(
			checkID,
			title,
			fmt.Sprintf("Could not inspect remote Apple container image %s on %s: %s", image, destination, errOuter(err)),
			fmt.Sprintf("Verify `ssh %s container system status` succeeds, then pull %s on that host.", destination, image),
		)
	}
}

// One check per `ssh-nitro` target: the host engine's own report (Firecracker,
// the memory pool reserved for sandboxes, the kernel), then the target's image
// and, with `--smoke`, a disposable sandbox.
//
// Doctor only reads. An engine that is not installed yet is not a fault: the
// first launch (or the Targets pane's Test action) installs it.
func sshNitroChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	found := []DoctorCheck{}
	for _, id := range sortedTargetIDs(loaded) {
		nitro, ok := loaded.Targets[id].(core.TargetTemplateSshNitro)
		if !ok {
			continue
		}
		ssh := core.SshTargetFromSshConnection(&nitro.SSH)
		found = append(found, sshNitroCheck(loaded, id, &ssh, executor, smoke))
	}
	return found
}

func sshNitroCheck(config *core.Config, id string, ssh *core.SshTarget, executor core.CommandExecutor, smoke bool) DoctorCheck {
	checkID := "runtime.ssh-nitro." + id
	title := "Nitro sandboxes for target " + id
	destination := ssh.Destination
	if failed, ok := SSHConnectivity(ssh, executor).(SshConnectivityFailed); ok {
		return DoctorCheckFixable(checkID, title, failed.Detail, failed.Remediation)
	}
	preflight, err := targets.VerifySSHNitro(ssh, executor)
	if err != nil {
		var remediation string
		var unavailable targets.NitroEngineUnavailable
		if errors.As(err, &unavailable) {
			remediation = fmt.Sprintf("Start a session on target %s, or use Test in the Targets pane: the first use installs the sandbox engine on %s.", id, destination)
		} else {
			remediation = "Fix the host as the message says, or recreate it with `mj ec2 create --runtime nitro`."
		}
		return DoctorCheckFixable(checkID, title, errAlternate(err), remediation)
	}
	var crane string
	switch info := preflight.Info; {
	case info.CranePath != nil && info.CraneVersion != nil:
		crane = fmt.Sprintf("crane %s at %s", *info.CraneVersion, *info.CranePath)
	case info.CranePath != nil:
		crane = fmt.Sprintf("crane at %s (version unavailable)", *info.CranePath)
	default:
		crane = "crane is missing"
	}
	detail := []string{preflight.Summary(), crane}
	var platform *string
	if preflight.Info.Architecture != nil {
		canonical := core.CanonicalImagePlatform(*preflight.Info.Architecture)
		platform = &canonical
	}
	images := targets.EffectiveTargetImages(config, id, platform)
	if smoke {
		image := images[0]
		target := smokeTarget(core.TargetsTargetTemplateSshNitro, ssh, image)
		if _, err := targets.RunSetupSmokeTest(&target, doctorSmokeID(), executor); err != nil {
			return DoctorCheckFixable(
				checkID,
				title,
				fmt.Sprintf("Disposable run/exec/remove smoke test failed for image %s on %s: %s", image, destination, errAlternate(err)),
				fmt.Sprintf("Fix the configured image or the sandbox engine on %s, then run `mj doctor --json --smoke` again.", destination),
			)
		}
		detail = append(detail, fmt.Sprintf("disposable run/exec/remove smoke test passed for image %s", image))
	}
	missing := false
	for _, image := range images {
		imageCommand := core.SSHEngineCommand(
			core.SshTrafficClassControl,
			ssh,
			core.MicrovmEngine,
			[]string{"image", "inspect", "--format", "{{.Id}}", image},
		).WithPurpose("check remote Nitro sandbox image presence")
		output, err := executor.Execute(&imageCommand)
		switch {
		case err == nil && output.Status == 0:
			detail = append(detail, fmt.Sprintf("image %s is present", image))
		case err == nil && output.Status != 255 && strings.Contains(core.LossyUTF8(output.Stderr), "image not known"):
			missing = true
			detail = append(detail, fmt.Sprintf("image %s will download on first use", image))
		case err == nil:
			return DoctorCheckFixable(
				checkID,
				title,
				fmt.Sprintf("Could not inspect Nitro sandbox image %s on %s: %s", image, destination, strings.TrimSpace(core.LossyUTF8(output.Stderr))),
				fmt.Sprintf("Verify `ssh %s` succeeds, then run `mj doctor` again.", destination),
			)
		default:
			return DoctorCheckFixable(
				checkID,
				title,
				fmt.Sprintf("Could not inspect Nitro sandbox image %s on %s: %s", image, destination, errOuter(err)),
				fmt.Sprintf("Verify `ssh %s` succeeds, then run `mj doctor` again.", destination),
			)
		}
	}
	if !smoke {
		detail = append(detail, "run `mj doctor --json --smoke` to verify a disposable sandbox")
	}
	text := strings.Join(detail, "; ") + "."
	switch {
	case preflight.Info.CranePath == nil:
		return DoctorCheckFixable(checkID, title, text, fmt.Sprintf("Install crane on %s.", destination))
	case missing:
		return doctorCheckWarning(checkID, title, text, "Start a session for the project to download its image.")
	default:
		return doctorCheckReady(checkID, title, text)
	}
}

// Shared disposable-container identity for every doctor smoke test.
func doctorSmokeID() string {
	return fmt.Sprintf("doctor-%d-%x", os.Getpid(), time.Now().UnixNano())
}

func podmanRemediation(errorArg error) string {
	fix, ok := podmanRemediationMatch(errorArg)
	if !ok {
		fix = "Install Podman with `sudo apt update && sudo apt install -y podman uidmap` (Debian/Ubuntu) or `sudo dnf install -y podman shadow-utils` (Fedora)."
	}
	return fmt.Sprintf("%s See %s.", fix, targets.PodmanDocumentationURL)
}

// A Podman failure without its fix, which the check reports separately.
func podmanFailureDetail(errorArg error) string {
	if observation, ok := targets.PodmanProbeObservation(errorArg); ok {
		return observation
	}
	return errAlternate(errorArg)
}

// Map a Podman preflight failure to its specific remediation, if one applies.
//
// The preflight reports which postcondition failed on the error itself, so
// the fix is chosen from that probe rather than by matching the message text
// this repository just produced. A failure that is not a probe result, such
// as an unreachable SSH host, has no specific fix here.
func podmanRemediationMatch(errorArg error) (string, bool) {
	postcondition, ok := targets.FailedPodmanPostcondition(errorArg)
	if !ok {
		return "", false
	}
	return postcondition.Remediation(), true
}

// errAlternate is anyhow's `{error:#}`: the error and its causes, joined by
// ": ".
func errAlternate(err error) string {
	return strings.Join(core.ErrorChain(err), ": ")
}

// errOuter is anyhow's `{error}`: the outermost message alone.
func errOuter(err error) string {
	return core.ErrorChain(err)[0]
}

// isCommandTimedOut is `error.downcast_ref::<CommandTimedOut>().is_some()`.
func isCommandTimedOut(err error) bool {
	var timedOut *core.CommandTimedOut
	return errors.As(err, &timedOut)
}

// docLines is Rust's `str::lines`: lines split on `\n`, each without a
// trailing `\r`, and no empty last line after a final newline.
func docLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// parseU64 is `value.parse::<u64>().ok()`: decimal digits with an optional
// leading `+`.
func parseU64(value string) *uint64 {
	if len(value) > 1 {
		value = strings.TrimPrefix(value, "+")
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return nil
	}
	return &parsed
}

// saturatingMul is `u64::saturating_mul`.
func saturatingMul(left uint64, right uint64) uint64 {
	high, low := bits.Mul64(left, right)
	if high != 0 {
		return math.MaxUint64
	}
	return low
}

// readableConfig is Rust's `let Ok(config) = config else { ... }`: the
// configuration, or false when the checks have none to read.
func readableConfig(config configStatus) (*core.Config, bool) {
	if config.Err != nil || config.Value == nil {
		return nil, false
	}
	return config.Value, true
}

// sortedTargetIDs is the iteration order of a `BTreeMap<String, _>` of
// targets: by id.
func sortedTargetIDs(config *core.Config) []string {
	return slices.Sorted(maps.Keys(config.Targets))
}

// smokeTarget is the runtime target a doctor smoke test runs on `image`: the
// kind's container template with only the image set.
func smokeTarget(kind core.TargetsTargetTemplateKind, ssh *core.SshTarget, image string) core.TargetsTargetTemplate {
	return core.TargetsTargetTemplate{
		Kind: kind,
		SSH:  ssh,
		Container: &core.TargetsContainerTemplate{
			Image:            image,
			PullPolicy:       core.ImagePullPolicyAuto,
			ExtraRunArgs:     []string{},
			WorkspaceStorage: core.TargetsPodmanWorkspaceStorage{},
		},
	}
}
