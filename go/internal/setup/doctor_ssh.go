// Port of mj-setup/src/doctor.rs (the SSH connectivity, SSH-target, host-limit, storage, nitro and Apple container checks).

package setup

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/bits"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The outcome of the shared SSH connectivity probe.
//
// Both SSH-backed checks run this first: an unreachable host makes every
// later probe fail with a misleading message.
//
//sumtype:decl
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
			Detail:          l10n.F("Could not run `ssh %s true`: %s", destination, alternate(err)),
			Remediation:     sshLaunchFailureRemediation(err, ssh),
			AnsweredNothing: isCommandTimedOut(err),
		}
	}
	if output.Status != 0 {
		stderr := strings.TrimSpace(core.LossyUTF8(output.Stderr))
		failure := classifySSHStderr(stderr)
		return SshConnectivityFailed{
			Detail:          l10n.F("`ssh %s true` failed: %s", destination, stderr),
			Remediation:     sshFailureRemediation(failure, stderr, ssh),
			AnsweredNothing: failure == sshFailureUnreachable,
		}
	}
	return SshConnectivityReachable{}
}

// sshReachability is the one owner, for one doctor run, of whether each SSH
// connection reaches its host (#3240). The access checks ask it, and the
// first question about a connection runs SSHConnectivity; every later one,
// from another target on the same connection or from a check that would
// probe through it, gets that answer. Connections are told apart as the capacity planner tells them
// apart (targets.SSHTargetsEqual) and by the OS their probe is built for, not
// by target or check.
type sshReachability struct {
	executor core.CommandExecutor
	lock     sync.Mutex
	asked    []*sshConnectionAnswer
}

type sshConnectionAnswer struct {
	ssh    core.SshTarget
	once   sync.Once
	answer SshConnectivity
}

func newSSHReachability(executor core.CommandExecutor) *sshReachability {
	return &sshReachability{executor: executor}
}

// connectivity is whether ssh reaches its host, probed on the first question.
func (r *sshReachability) connectivity(ssh *core.SshTarget) SshConnectivity {
	r.lock.Lock()
	entry := r.find(*ssh)
	if entry == nil {
		entry = &sshConnectionAnswer{ssh: *ssh}
		r.asked = append(r.asked, entry)
	}
	r.lock.Unlock()
	return entry.get(r.executor)
}

// reportedUnreachable is whether an access check found that ssh does not
// reach its host. A connection no check asked about has not been reported.
func (r *sshReachability) reportedUnreachable(ssh core.SshTarget) bool {
	r.lock.Lock()
	entry := r.find(ssh)
	r.lock.Unlock()
	if entry == nil {
		return false
	}
	_, failed := entry.get(r.executor).(SshConnectivityFailed)
	return failed
}

// targetUnreachable is whether target's SSH connection does not reach its
// host. Every SSH target doctor checks has an access check that reports this
// answer, so a check that would probe through the connection probes nothing
// and says so with sshAccessFailedCheck instead (#3245). It asks rather than
// reading a reported answer, so it holds wherever doctor runs the check.
func (r *sshReachability) targetUnreachable(target core.TargetTemplate) bool {
	connection := target.SSHConnection()
	if connection == nil {
		return false
	}
	ssh := core.SshTargetFromSshConnection(connection)
	_, failed := r.connectivity(&ssh).(SshConnectivityFailed)
	return failed
}

// sshAccessCheckID is the ID of target id's SSH access check.
func sshAccessCheckID(id string, target core.TargetTemplate) string {
	var kind string
	switch target.(type) {
	case core.TargetTemplateSshBare:
		kind = "runtime.ssh-bare"
	case core.TargetTemplateSshPodman:
		kind = "runtime.ssh-podman"
	case core.TargetTemplateSshDocker:
		kind = "runtime.ssh-docker"
	case core.TargetTemplateSshAppleContainer:
		kind = "runtime.ssh-apple-container"
	case core.TargetTemplateSshNitro:
		kind = "runtime.ssh-nitro"
	case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker,
		core.TargetTemplateAppleContainer, core.TargetTemplateAwsEc2:
		panic(fmt.Sprintf("target %s of kind %T has no SSH access check", id, target))
	}
	return doctorCheckID(kind, id)
}

// sshAccessFailedCheck is a check that probed nothing because the SSH access
// check of its target failed. It is not a pass, and it points to that check
// rather than repeating its error.
func sshAccessFailedCheck(checkID, title, accessCheckID string) DoctorCheck {
	return doctorCheckUnsupported(checkID, title, l10n.F("Not checked because the SSH access check `%s` failed.", accessCheckID))
}

// find is the entry for ssh, or nil. The caller holds r.lock.
func (r *sshReachability) find(ssh core.SshTarget) *sshConnectionAnswer {
	// The probe's command depends on the host's OS as configured, so two
	// targets that configure it differently do not share an answer.
	index := slices.IndexFunc(r.asked, func(entry *sshConnectionAnswer) bool {
		return targets.SSHTargetsEqual(entry.ssh, ssh)
	})
	if index < 0 {
		return nil
	}
	return r.asked[index]
}

// get is the connection's answer. Whoever asks first probes; anyone asking
// meanwhile waits for that probe.
func (a *sshConnectionAnswer) get(executor core.CommandExecutor) SshConnectivity {
	a.once.Do(func() { a.answer = SSHConnectivity(&a.ssh, executor) })
	return a.answer
}

const sshMissingRemediation l10n.Text = "Install an OpenSSH client and put `ssh` on PATH: `sudo apt update && sudo apt install -y openssh-client` (Debian/Ubuntu) or `sudo dnf install -y openssh-clients` (Fedora)."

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
	if core.IsProgramNotFound(errorArg) {
		return l10n.T(sshMissingRemediation)
	}
	return l10n.F("Run `ssh %s true` by hand and resolve the error it reports: %s", ssh.Destination, alternate(errorArg))
}

// The host answered nothing: it is asleep, behind a down VPN, or the cloud
// session that exposes it has expired.
func sshUnreachableRemediation(ssh *core.SshTarget) string {
	host := sshHostOnly(ssh.Destination)
	return l10n.F("Check that %s is up and reachable from this machine: wake it, bring up the VPN, or refresh the cloud session that exposes it, then run `ssh %s true` by hand.", host, ssh.Destination)
}

// Map `ssh -o BatchMode=yes` stderr to the command that fixes it.
func sshFailureRemediation(failure sshFailure, stderr string, ssh *core.SshTarget) string {
	destination := ssh.Destination
	switch failure {
	case sshFailureUntrustedHostKey:
		host := sshHostOnly(destination)
		return l10n.F("Add the host key with `ssh-keyscan -H %s >> ~/.ssh/known_hosts`. Verify the fingerprint out of band before trusting it; if the key changed, remove the stale entry with `ssh-keygen -R %s` first.", host, host)
	case sshFailureUnauthenticated:
		if identity, ok := sshIdentityFile(ssh); ok {
			return l10n.F("Install your public key on the host with `ssh-copy-id -i %s.pub %s`.", identity, destination)
		}
		return l10n.F("Install your public key on the host with `ssh-copy-id %s`.", destination)
	case sshFailureClientMissing:
		return l10n.T(sshMissingRemediation)
	case sshFailureUnreachable:
		return sshUnreachableRemediation(ssh)
	default:
		return l10n.F("Run `ssh %s true` by hand and resolve the error it reports: %s", destination, stderr)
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
func sshBareChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor) []DoctorCheck {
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
		check, reachable := sshBareCheck(id, &ssh, reachability)
		found = append(found, check)
		// A Windows session has no `gh` rules to check.
		if reachable && !ssh.Os.IsWindows() {
			found = append(found, githubAccessCheck(
				doctorCheckID("github.ssh-bare", id),
				l10n.F("GitHub access from target %s", id),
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
	for id, target := range withLocal.EnabledTargets() {
		if _, ok := target.(core.TargetTemplateLocalBare); !ok {
			continue
		}
		found = append(found, githubAccessCheck(
			doctorCheckID("github.local-bare", id),
			l10n.F("GitHub access from target %s", id),
			bareHostLocal{},
			executor,
		))
	}
	return found
}

// The SSH access check, and whether the host answered.
func sshBareCheck(id string, ssh *core.SshTarget, reachability *sshReachability) (DoctorCheck, bool) {
	checkID := doctorCheckID("runtime.ssh-bare", id)
	title := l10n.F("SSH access for target %s", id)
	switch connectivity := reachability.connectivity(ssh).(type) {
	case SshConnectivityReachable:
		return doctorCheckReady(
			checkID,
			title,
			l10n.F("`ssh %s true` succeeds noninteractively from this host.", ssh.Destination),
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
		remediation = l10n.F("On %s: %s See %s.", destination, matched, targets.PodmanDocumentationURL)
	} else {
		remediation = l10n.F("Verify `ssh %s` succeeds noninteractively from this host, then install rootless Podman 4.0 or newer there. See %s.", destination, targets.PodmanDocumentationURL)
	}
	return podmanFailureDetail(errorArg), remediation
}

// The fix for a failed remote Docker preflight on `destination`.
func SSHDockerFailureRemediation(destination string) string {
	return l10n.F("Verify `ssh %s` succeeds noninteractively from this host, then install and start Docker Engine there; make sure `docker info` succeeds for the configured SSH user.", destination)
}

// Two checks per `ssh-podman` target: the same Podman probes run over SSH,
// then the host limits that only bite under provisioning load.
func sshPodmanChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor, smoke bool) []DoctorCheck {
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
		check, reachable := sshPodmanCheck(id, &ssh, podman.ContainerTemplate.Image, reachability, executor, smoke)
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
func sshPodmanCheck(id string, ssh *core.SshTarget, image string, reachability *sshReachability, executor core.CommandExecutor, smoke bool) (DoctorCheck, bool) {
	checkID := doctorCheckID("runtime.ssh-podman", id)
	title := l10n.F("Remote Podman for target %s", id)
	// Connectivity first: a remote Podman probe on an unreachable host reports
	// a Podman problem the user does not have.
	if failed, ok := reachability.connectivity(ssh).(SshConnectivityFailed); ok {
		return DoctorCheckFixable(checkID, title, failed.Detail, failed.Remediation), false
	}
	return sshPodmanRuntimeCheck(checkID, title, ssh, image, executor, smoke), true
}

func preflightWarningDetails(warnings []targets.ContainerPreflightWarning) string {
	details := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		details = append(details, warning.Detail.In(l10n.Current()))
	}
	return strings.Join(details, " ")
}

func preflightWarningRemediations(warnings []targets.ContainerPreflightWarning) string {
	remediations := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		remediations = append(remediations, warning.Remediation.In(l10n.Current()))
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
			return doctorCheckUnsupported(checkID, title, l10n.T(targets.PodmanUnsupportedOnMacosMessage))
		}
		detail, remediation := SSHPodmanFailure(destination, err)
		return DoctorCheckFixable(checkID, title, detail, remediation)
	}
	if !smoke && len(preflight.Warnings) > 0 {
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("Remote rootless Podman %s is available via %s, but %s", preflight.Version, destination, preflightWarningDetails(preflight.Warnings)),
			preflightWarningRemediations(preflight.Warnings),
		)
	}
	if !smoke {
		return doctorCheckReady(
			checkID,
			title,
			l10n.F("Remote rootless Podman %s is available via %s. Run `%s` to verify the image end to end.", preflight.Version, destination, doctorSmokeCommand()),
		)
	}

	target := smokeTarget(core.TargetsTargetTemplateSshPodman, ssh, image)
	_, err = targets.RunSetupSmokeTest(&target, doctorSmokeID(), executor)
	switch {
	case err == nil && len(preflight.Warnings) > 0:
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("Disposable run/exec/remove smoke test passed for image %s on %s, but %s", image, destination, preflightWarningDetails(preflight.Warnings)),
			preflightWarningRemediations(preflight.Warnings),
		)
	case err == nil:
		return doctorCheckReady(
			checkID,
			title,
			l10n.F("Disposable run/exec/remove smoke test passed for image %s on %s.", image, destination),
		)
	default:
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Disposable run/exec/remove smoke test failed for image %s on %s: %s", image, destination, alternate(err)),
			l10n.F("Fix the configured image or Podman runtime on %s, then run `%s` again.", destination, doctorSmokeCommand()),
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
	for _, line := range docRustLines(core.LossyUTF8(stdout)) {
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
		return l10n.F("The kernel keyring quota for the login user on %s could not be read.", destination)
	}
	if h.keysMax != nil {
		return l10n.F("The login user on %s holds %d of its %d kernel keyring quota, and `kernel.keys.maxkeys` is %d.", destination, *h.keysUsed, *h.keysQuota, *h.keysMax)
	}
	return l10n.F("The login user on %s holds %d of its %d kernel keyring quota.", destination, *h.keysUsed, *h.keysQuota)
}

func (h *hostLimits) maxStartupsSentence() string {
	switch {
	case h.maxStartups != nil:
		return l10n.F("sshd MaxStartups is %s.", *h.maxStartups)
	case h.maxStartupsUnreadable:
		return l10n.T("sshd MaxStartups is not set in a readable sshd_config file, so sshd's default applies unless an unreadable drop-in overrides it.")
	default:
		return l10n.T("sshd MaxStartups is not set in sshd_config, so sshd's default applies.")
	}
}

func (h *hostLimits) inotifySentence(destination string) string {
	if h.inotifyMaxUserInstances != nil {
		return l10n.F("`fs.inotify.max_user_instances` on %s is %d.", destination, *h.inotifyMaxUserInstances)
	}
	return l10n.F("The inotify instance limit on %s could not be read.", destination)
}

// Report the host limits that made provisioning fail under load. The
// target still works when they cannot be read, so an unreadable host is a
// warning with a manual command, never a `fixable` runtime failure.
func sshPodmanLimitsCheck(id string, ssh *core.SshTarget, executor core.CommandExecutor) DoctorCheck {
	checkID := doctorCheckID("runtime.ssh-podman.limits", id)
	title := l10n.F("Host limits for target %s", id)
	destination := ssh.Destination
	manual := func() string {
		return l10n.F("Read them by hand on %s: `cat /proc/key-users /proc/sys/kernel/keys/maxkeys /proc/sys/fs/inotify/max_user_instances` and `grep -ri maxstartups /etc/ssh/sshd_config /etc/ssh/sshd_config.d`.", destination)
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
			l10n.F("Could not read the kernel keyring quota, inotify instance limit, or sshd MaxStartups from %s: %s", destination, stderr),
			manual(),
		)
	default:
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("Could not read the kernel keyring quota, inotify instance limit, or sshd MaxStartups from %s: %s", destination, errOuter(err)),
			manual(),
		)
	}
	if limits.isEmpty() {
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("%s reported no readable kernel keyring, inotify, or sshd limits.", destination),
			manual(),
		)
	}
	detail := strings.Join([]string{limits.keyringSentence(destination), limits.maxStartupsSentence(), limits.inotifySentence(destination)}, " ")
	if limits.inotifyMaxUserInstances != nil && *limits.inotifyMaxUserInstances < inotifyInstancesHealthy {
		max := *limits.inotifyMaxUserInstances
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("%s Rootless containers share the login user's inotify instances; the Ubuntu default of 128 fails worker bootstrap with `Too many open files` at about 30 containers.", detail),
			l10n.F("Raise `fs.inotify.max_user_instances` and `user.max_inotify_instances` from %d to %d with sysctl on %s; hosts mj makes get /etc/sysctl.d/90-mj-limits.conf from `%s` or `%s`.", max, inotifyInstancesHealthy, destination, core.MjCommand("ec2 create"), core.MjCommand("ec2 tune")),
		)
	}
	if limits.keyringIsUnderPressure() {
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("%s Every container takes a session keyring, so `podman run` fails with `crun: create keyring` once the quota is gone.", detail),
			l10n.F("Raise `kernel.keys.maxkeys` and `kernel.keys.maxbytes` with sysctl on %s, and close finished sessions promptly.", destination),
		)
	}
	return doctorCheckReady(checkID, title, detail)
}

// One check per host Mjolnir writes to: does the tightest filesystem it
// writes to there have room? The measurement is the daemon capacity
// service's own, through every connection that reaches the host, each read
// against its own home and merged for display the way the daemon merges
// them (core.HostStorageViews), and the verdict is the storage owner's rule,
// so doctor and the daemon judge a disk the same way. A connection the
// access checks found unreachable (reachability) is already reported, so it
// is not probed again; the check names it as unmeasured.
func storageChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	state := core.StateState{}
	// measure is one host's check, or false when the host is left to its
	// access checks.
	measure := func(target core.DeploymentCapacityTarget) (DoctorCheck, bool) {
		checkID := doctorCheckID("storage", target.ID)
		title := l10n.F("Free space on %s", target.Host)
		// views are one per connection that answered, each judged against
		// that connection's own home, as on the daemon's board.
		views := []core.TargetStorageView{}
		evaluate := func(connection string, home *string, measured []core.FilesystemSpace) {
			view := core.TargetStorageViewEvaluate(target.Host, home, measured, nil, func(*core.FilesystemSpace) *string { return nil }, nil)
			view.Connection = connection
			views = append(views, view)
		}
		// failures name each connection that did not measure its paths,
		// and remediations say what to check.
		var failures, remediations []string
		unmeasured := func(clause string, remediation string) {
			failures = append(failures, clause)
			if !slices.Contains(remediations, remediation) {
				remediations = append(remediations, remediation)
			}
		}
		if target.Local {
			measuredHome, measured, err := targets.MeasureLocalStorage(target.LocalStoragePaths, executor)
			if err != nil {
				return doctorCheckWarning(checkID, title, l10n.F("Could not measure free space: %s", alternate(err)), l10n.T("Check that `df` runs here.")), true
			}
			evaluate("", measuredHome, measured)
		} else {
			// The host has a storage probe per connection, each measuring the
			// paths that connection reads (targets.DeploymentCapacityTargets).
			// The access checks already reported each connection that does
			// not reach the host; probing it would repeat their error and
			// wait out another deadline. Its paths still go unmeasured,
			// which the check says. A host none of whose connections
			// reaches it is left to those checks.
			skipped := make([]bool, len(target.StorageProbes))
			probed := 0
			for index := range target.StorageProbes {
				skipped[index] = reachability.reportedUnreachable(target.StorageProbes[index].SSHSession.Target)
				if !skipped[index] {
					probed++
				}
			}
			if probed == 0 {
				return DoctorCheck{}, false
			}
			// Every probe runs at once, as the daemon runs them, so one
			// that hangs costs the others nothing; the answers are
			// read in probe order.
			type answer struct {
				output core.CommandOutput
				// sample is a Windows connection's measurement, which
				// core.MeasureWindowsSSHStorage makes in two commands.
				sample *core.HostStorageSample
				err    error
			}
			handles := make([]scopedJoinHandle[answer], len(target.StorageProbes))
			for index := range target.StorageProbes {
				if skipped[index] {
					continue
				}
				probe := &target.StorageProbes[index]
				handles[index] = spawnScoped(func() answer {
					if probe.IsWindowsCommand() {
						sample, err := core.MeasureWindowsSSHStorage(probe, executor.Execute)
						return answer{sample: &sample, err: err}
					}
					output, err := executor.Execute(probe)
					return answer{output: output, err: err}
				})
			}
			destinations := make([]string, len(target.StorageProbes))
			for index := range target.StorageProbes {
				destinations[index] = target.Host
				if destination := target.StorageProbes[index].SSHDestination; destination != nil {
					destinations[index] = *destination
				}
			}
			for index := range target.StorageProbes {
				probe := &target.StorageProbes[index]
				// A connection is named by its destination, and by the
				// targets that use it where another connection shares the
				// destination. Its `ssh` arguments stay out: they can hold
				// secrets.
				destination := destinations[index]
				shared := slices.Contains(destinations[:index], destination) || slices.Contains(destinations[index+1:], destination)
				if shared {
					if ids := targets.ConnectionTargetIDs(&target, loaded, probe.SSHSession.Target); len(ids) != 0 {
						destination = fmt.Sprintf("%s (%s)", destination, strings.Join(ids, ", "))
					}
				}
				if skipped[index] {
					unmeasured(l10n.F("Free space through %s was not measured because its SSH access check failed", destination), l10n.T("Fix the failed SSH access check for this host first."))
					continue
				}
				fail := func(detail, remediation string) {
					if probe.IsWindowsCommand() {
						// The measurement runs Git for Windows' own tools.
						command := destinations[index] + " git --version"
						remediation = l10n.F("Verify `ssh %s` succeeds, then run `%s` again.", command, core.MjCommand("doctor"))
					}
					unmeasured(l10n.F("Could not measure free space through %s: %s", destination, detail), remediation)
				}
				answer := join(handles[index])
				output, err := answer.output, answer.err
				switch {
				case err != nil:
					fail(alternate(err), l10n.T("Check that the host is reachable and `df` runs on it."))
				case answer.sample != nil:
					if len(answer.sample.Filesystems) == 0 {
						fail(l10n.T("The probe reported no filesystem."), l10n.T("Check that `df -Pk` runs on the host."))
						break
					}
					evaluate(probe.StorageConnection(), answer.sample.Home, answer.sample.Filesystems)
					// Name the connection without exposing private paths.
					if len(answer.sample.UnmeasuredPaths) > 0 {
						unmeasured(l10n.F("Some configured paths through %s were not measured", destination), l10n.T("Check the configured drives and shares under that login."))
					}
				case output.Status == 0:
					// Each connection's paths are read against its own home,
					// as on the daemon's storage board.
					measuredHome, measured := core.ParseStorageLines(output.Stdout)
					if len(measured) == 0 {
						fail(l10n.T("The probe reported no filesystem."), l10n.T("Check that `df -Pk` runs on the host."))
						break
					}
					evaluate(probe.StorageConnection(), measuredHome, measured)
				default:
					detail := strings.TrimSpace(core.LossyUTF8(output.Stderr))
					if detail == "" {
						detail = l10n.F("the probe exited with status %d", output.Status)
					}
					remediation := l10n.T("Check that `df` runs on the host.")
					// `ssh` itself failed after the connection's access
					// check passed: it dropped since.
					if probe.SSHDestination != nil && output.Status == core.SSHTransportExitStatus {
						remediation = l10n.T("Check that the host is reachable and `df` runs on it.")
					}
					fail(detail, remediation)
				}
			}
		}
		if len(views) == 0 {
			if len(failures) == 0 {
				return DoctorCheck{}, false
			}
			return doctorCheckWarning(checkID, title, joinClauses(failures), strings.Join(remediations, " ")), true
		}
		check := storageVerdict(checkID, title, target.Host, *core.HostStorageViews(views, []string{target.Host})[0])
		// The paths the others measured still count, and the connections
		// that failed are named beside them.
		if len(failures) != 0 {
			if check.Status == CheckStatusReady {
				check.Status = CheckStatusWarning
			}
			check.Detail += " " + joinClauses(failures)
			if check.Remediation != nil {
				remediations = slices.Insert(remediations, 0, *check.Remediation)
			}
			remediation := strings.Join(remediations, " ")
			check.Remediation = &remediation
		}
		return check, true
	}
	found := []DoctorCheck{}
	for _, target := range targets.DeploymentCapacityTargets(loaded, &state, buildcache.LocalStoragePaths) {
		if target.StorageWarning != nil {
			slog.Warn("local mbx configuration could not be read; omitting mbx paths from local disk capacity", "error", *target.StorageWarning)
		}
		if target.Kind != core.DeploymentCapacityKindHost {
			continue
		}
		if check, ok := measure(target); ok {
			found = append(found, check)
		}
	}
	return found
}

// storageVerdict is the check for a host whose storage reads as view.
func storageVerdict(checkID string, title string, host string, view core.TargetStorageView) DoctorCheck {
	// Every filesystem, with its free space and root reserve, one
	// per line; the check takes the worst one's status.
	lines := joinClauses(view.FilesystemLines())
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
			l10n.T("The probe reported no filesystem."),
			l10n.T("Check that `df -Pk` runs on the host."),
		)
	}
	switch worst.Condition {
	case core.StorageConditionOk:
		return doctorCheckReady(checkID, title, lines+".")
	case core.StorageConditionLow:
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("Disk low on %s: %s.", flagged(core.StorageConditionLow), lines),
			l10n.F("Free space on %s before it fills up.", host),
		)
	default:
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Disk full on %s: %s. Mjolnir refuses writes there, and sessions that write there wait instead of restarting.", flagged(core.StorageConditionFull), lines),
			l10n.F("Free at least %s on %s of %s.", core.FormatBytes(core.WriteReserveBytes), flagged(core.StorageConditionFull), host),
		)
	}
}

func workspacePrefixCheck(id core.MachineID, machine core.MachineSsh) (DoctorCheck, bool) {
	err := machine.WorkspacePrefixError(id)
	if err == nil {
		return DoctorCheck{}, false
	}
	return DoctorCheckFixable(
		doctorCheckID("machine.workspace", string(id)),
		l10n.T("Workspace directory for bare runtimes"),
		l10n.Current().Reason(err),
		l10n.T("Change the workspace directory in Settings › Machines."),
	), true
}

// Check saved workspace directories even on machines discovery cannot probe.
// Use the original configuration because a switched-off runtime still belongs to its machine.
func machineRuntimeChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	found := []DoctorCheck{}
	for _, id := range slices.Sorted(maps.Keys(loaded.Machines)) {
		if machine, ok := loaded.Machines[id].(core.MachineSsh); ok {
			if check, invalid := workspacePrefixCheck(id, machine); invalid {
				found = append(found, check)
			}
		}
	}
	for id, machine := range loaded.MachinesWithoutRuntimes() {
		probe, ok := ProbeMachine(id, machine, executor)
		if !ok {
			continue
		}
		configured, _ := probe.WithMachineSettings()
		found = append(found, machineRuntimeCheck(configured))
	}
	return found
}

func machineRuntimeCheck(probe MachineProbe) DoctorCheck {
	id := probe.MachineID
	checkID := doctorCheckID("machine", string(id))
	title := l10n.F("Runtimes for machine %s", id)
	switch outcome := probe.Outcome.(type) {
	case MachineProbeOutcomeUnreachable:
		detail := l10n.F("Machine %s has no runtime, so no session can run there, and its SSH check failed: %s", id, outcome.Detail)
		if outcome.AnsweredNothing {
			detail = l10n.F("Machine %s has no runtime, so no session can run there, and it did not answer: %s", id, outcome.Detail)
		}
		return DoctorCheckFixable(
			checkID,
			title,
			detail,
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
				found = append(found, l10n.F("%s: %s", runtime.Kind.Label(), detail)+stop)
				if runtime.Remediation != nil {
					remediations = append(remediations, strings.TrimSpace(*runtime.Remediation))
				}
			}
			return DoctorCheckFixable(
				checkID,
				title,
				l10n.F("Machine %s has no runtime, so no session can run there, and it can run none. %s", id, strings.Join(found, " ")),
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
			l10n.F("Machine %s has no runtime, so no session can run there. It can run these runtimes: %s.", id, strings.Join(kinds, ", ")),
			l10n.F("Start `%s` to add them.", core.MjCommand("")),
		)
	default:
		panic(fmt.Sprintf("unknown MachineProbeOutcome %T", outcome))
	}
}

// One check per `ssh-docker` target: Docker daemon, image, and optional
// remote OverlayFS smoke test, all executed on the SSH host.
func sshDockerChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor, smoke bool) []DoctorCheck {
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
		found = append(found, sshDockerCheck(id, &ssh, docker.ContainerTemplate.Image, reachability, executor, smoke))
	}
	return found
}

func sshDockerCheck(id string, ssh *core.SshTarget, image string, reachability *sshReachability, executor core.CommandExecutor, smoke bool) DoctorCheck {
	checkID := doctorCheckID("runtime.ssh-docker", id)
	title := l10n.F("Remote Docker for target %s", id)
	destination := ssh.Destination
	if failed, ok := reachability.connectivity(ssh).(SshConnectivityFailed); ok {
		return DoctorCheckFixable(checkID, title, failed.Detail, failed.Remediation)
	}

	preflight, err := targets.VerifySSHDocker(ssh, executor)
	if err != nil {
		return DoctorCheckFixable(checkID, title, alternate(err), SSHDockerFailureRemediation(destination))
	}

	if smoke {
		target := smokeTarget(core.TargetsTargetTemplateSshDocker, ssh, image)
		var check DoctorCheck
		mode, err := targets.RunSetupSmokeTest(&target, doctorSmokeID(), executor)
		if err == nil {
			var detail string
			if mode != nil && mode.ReadOnly {
				detail = l10n.F("Remote Docker %s is available via %s; disposable run/exec/remove and read-only attachment smoke test passed for image %s. %s.", preflight.Version, destination, image, mode.Reason)
			} else {
				detail = l10n.F("Remote Docker %s is available via %s; disposable run/exec/remove and remote OverlayFS attachment smoke test passed for image %s.", preflight.Version, destination, image)
			}
			check = doctorCheckReady(checkID, title, detail)
		} else {
			check = DoctorCheckFixable(
				checkID,
				title,
				l10n.F("Disposable run/exec/remove smoke test failed for image %s on %s: %s", image, destination, alternate(err)),
				l10n.F("Fix the configured image or Docker runtime on %s, then run `%s` again.", destination, doctorSmokeCommand()),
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
			withSentence(
				withSentence(
					l10n.F("Remote Docker %s is available via %s; image %s is present.", preflight.Version, destination, image),
					imageWorkerSummary(output.Stdout),
				),
				l10n.F("Run `%s` to verify remote attachments.", doctorSmokeCommand()),
			),
		)
	case err == nil:
		check = DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Image %s is not present in remote Docker storage on %s: %s", image, destination, strings.TrimSpace(core.LossyUTF8(output.Stderr))),
			l10n.F("Pull it on %s with `ssh %s docker pull %s`, or run `%s`.", destination, destination, image, doctorSmokeCommand()),
		)
	default:
		check = DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Could not inspect remote Docker image %s on %s: %s", image, destination, errOuter(err)),
			l10n.F("Verify `ssh %s docker info` succeeds, then pull %s on that host.", destination, image),
		)
	}
	return check.withPreflightWarnings(preflight.Warnings)
}

// One check per `ssh-apple-container` target: the same platform and daemon
// probes the local runtime runs, executed on the SSH host, then the target's
// image and the disposable smoke test.
func sshAppleContainerChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor, smoke bool) []DoctorCheck {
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
		found = append(found, sshAppleContainerCheck(id, &ssh, apple.ContainerTemplate.Image, reachability, executor, smoke))
	}
	return found
}

func sshAppleContainerCheck(id string, ssh *core.SshTarget, image string, reachability *sshReachability, executor core.CommandExecutor, smoke bool) DoctorCheck {
	checkID := doctorCheckID("runtime.ssh-apple-container", id)
	title := l10n.F("Remote Apple container for target %s", id)
	destination := ssh.Destination
	if failed, ok := reachability.connectivity(ssh).(SshConnectivityFailed); ok {
		return DoctorCheckFixable(checkID, title, failed.Detail, failed.Remediation)
	}

	observation, err := targets.ObserveSSHAppleContainer(ssh, executor)
	check := appleContainerObservationCheck(checkID, title, async.Result[targets.AppleContainerObservation]{Value: observation, Err: err})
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
				l10n.F("Disposable run/exec/remove smoke test failed for image %s on %s: %s", image, destination, alternate(err)),
				l10n.F("Fix the configured image or Apple container runtime on %s, then run `%s` again.", destination, doctorSmokeCommand()),
			)
		}
		return doctorCheckReady(
			checkID,
			title,
			l10n.F("Apple container on %s passed the disposable run/exec/remove smoke test for image %s.", destination, image),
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
			l10n.F("%s Image %s is present on %s. Run `%s` to verify a disposable run.", check.Detail, image, destination, doctorSmokeCommand()),
		)
	case err == nil:
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Image %s is not present in Apple container storage on %s: %s", image, destination, strings.TrimSpace(core.LossyUTF8(output.Stderr))),
			l10n.F("Pull it on %s with `ssh %s container image pull %s`, or run `%s`.", destination, destination, image, doctorSmokeCommand()),
		)
	default:
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Could not inspect remote Apple container image %s on %s: %s", image, destination, errOuter(err)),
			l10n.F("Verify `ssh %s container system status` succeeds, then pull %s on that host.", destination, image),
		)
	}
}

// One check per `ssh-nitro` target: the host engine's own report (Firecracker,
// the memory pool reserved for sandboxes, the kernel), then the target's image
// and, with `--smoke`, a disposable sandbox.
//
// Doctor only reads. An engine that is not installed yet is not a fault: the
// first launch (or the Targets pane's Test action) installs it.
func sshNitroChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor, smoke bool) []DoctorCheck {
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
		found = append(found, sshNitroCheck(loaded, id, &ssh, reachability, executor, smoke))
	}
	return found
}

func sshNitroCheck(config *core.Config, id string, ssh *core.SshTarget, reachability *sshReachability, executor core.CommandExecutor, smoke bool) DoctorCheck {
	checkID := doctorCheckID("runtime.ssh-nitro", id)
	title := l10n.F("Nitro sandboxes for target %s", id)
	destination := ssh.Destination
	if failed, ok := reachability.connectivity(ssh).(SshConnectivityFailed); ok {
		return DoctorCheckFixable(checkID, title, failed.Detail, failed.Remediation)
	}
	preflight, err := targets.VerifySSHNitro(ssh, executor)
	if err != nil {
		var remediation string
		var unavailable targets.NitroEngineUnavailable
		if errors.As(err, &unavailable) {
			remediation = l10n.F("Start a session on target %s, or use Test in the Targets pane: the first use installs the sandbox engine on %s.", id, destination)
		} else {
			remediation = l10n.F("Fix the host as the message says, or recreate it with `%s`.", core.MjCommand("ec2 create --runtime nitro"))
		}
		return DoctorCheckFixable(checkID, title, alternate(err), remediation)
	}
	var crane string
	switch info := preflight.Info; {
	case info.CranePath != nil && info.CraneVersion != nil:
		crane = l10n.F("crane %s at %s", *info.CraneVersion, *info.CranePath)
	case info.CranePath != nil:
		crane = l10n.F("crane at %s (version unavailable)", *info.CranePath)
	default:
		crane = l10n.T("crane is missing")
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
				l10n.F("Disposable run/exec/remove smoke test failed for image %s on %s: %s", image, destination, alternate(err)),
				l10n.F("Fix the configured image or the sandbox engine on %s, then run `%s` again.", destination, doctorSmokeCommand()),
			)
		}
		detail = append(detail, l10n.F("disposable run/exec/remove smoke test passed for image %s", image))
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
			detail = append(detail, l10n.F("image %s is present", image))
		case err == nil && output.Status != 255 && strings.Contains(core.LossyUTF8(output.Stderr), "image not known"):
			missing = true
			detail = append(detail, l10n.F("image %s will download on first use", image))
		default:
			var reason string
			if err != nil {
				reason = errOuter(err)
			} else {
				reason = strings.TrimSpace(core.LossyUTF8(output.Stderr))
			}
			return DoctorCheckFixable(
				checkID,
				title,
				l10n.F("Could not inspect Nitro sandbox image %s on %s: %s", image, destination, reason),
				l10n.F("Verify `ssh %s` succeeds, then run `%s` again.", destination, core.MjCommand("doctor")),
			)
		}
	}
	if !smoke {
		detail = append(detail, l10n.F("run `%s` to verify a disposable sandbox", doctorSmokeCommand()))
	}
	text := joinClauses(detail) + "."
	switch {
	case preflight.Info.CranePath == nil:
		return DoctorCheckFixable(checkID, title, text, l10n.F("Install crane on %s.", destination))
	case missing:
		return doctorCheckWarning(checkID, title, text, l10n.T("Start a session for the project to download its image."))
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
		fix = l10n.T("Install Podman with `sudo apt update && sudo apt install -y podman uidmap` (Debian/Ubuntu) or `sudo dnf install -y podman shadow-utils` (Fedora).")
	}
	return l10n.F("%s See %s.", fix, targets.PodmanDocumentationURL)
}

// A Podman failure without its fix, which the check reports separately.
func podmanFailureDetail(errorArg error) string {
	if observation, ok := targets.PodmanProbeObservation(errorArg); ok {
		return observation
	}
	return alternate(errorArg)
}

// Map a Podman preflight failure to its specific remediation, if one applies.
//
// The preflight reports which postcondition failed on the error itself, so
// the fix is chosen from that probe rather than by matching the message text
// this repository just produced. A failure that is not a probe result, such
// as an unreachable SSH host, has no specific fix here.
func podmanRemediationMatch(errorArg error) (string, bool) {
	return targets.PodmanProbeRemediation(errorArg)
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
