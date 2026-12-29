// Port of mj-setup/src/doctor/sshd.rs (`checks` is sshdChecks and `check` is sshdCheck here).

// Effective host SSH limits; inspection never changes the host.

package setup

import (
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func sshdChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor) []DoctorCheck {
	loaded, ok := readableConfig(config)
	if !ok {
		return []DoctorCheck{}
	}
	found := []DoctorCheck{}
	for _, id := range sortedTargetIDs(loaded) {
		var connection core.SshConnection
		switch target := loaded.Targets[id].(type) {
		case core.TargetTemplateSshBare:
			connection = target.SSH
		case core.TargetTemplateSshPodman:
			connection = target.SSH
		case core.TargetTemplateSshDocker:
			connection = target.SSH
		case core.TargetTemplateSshAppleContainer:
			connection = target.SSH
		case core.TargetTemplateSshNitro:
			connection = target.SSH
		default:
			continue
		}
		ssh := core.SshTargetFromSshConnection(&connection)
		// The limits come from `sshd -T`, which a Windows host lacks.
		if ssh.Os.IsWindows() {
			continue
		}
		if target := loaded.Targets[id]; reachability.targetUnreachable(target) {
			found = append(found, sshAccessFailedCheck(doctorCheckID("sshd", id), l10n.F("SSH server limits for target %s", id), sshAccessCheckID(id, target)))
			continue
		}
		found = append(found, sshdCheck(id, &ssh, executor))
	}
	return found
}

func sshdCheck(id string, ssh *core.SshTarget, executor core.CommandExecutor) DoctorCheck {
	command := strictSSHValidationCommand(
		ssh,
		[]string{
			"sh",
			"-c",
			// SSH supplies the addresses of this connection, including multiplexed channels.
			`set -eu; set -- $SSH_CONNECTION; sudo -n sshd -T -C "user=$(id -un),addr=$1,host=$1,laddr=$3,lport=$4"`,
		},
		"check effective SSH server limits",
	)
	var values *effectiveSSHDLimits
	if output, err := executor.Execute(&command); err == nil && output.Status == 0 {
		values = parseEffectiveSSHDLimits(core.LossyUTF8(output.Stdout))
	}
	checkID := doctorCheckID("sshd", id)
	title := l10n.F("SSH server limits for target %s", id)
	if values == nil {
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("Effective SSH server limits on %s are unknown; passwordless `sudo -n sshd -T` could not read them.", ssh.Destination),
			l10n.T(`In an SSH connection to the host, run `+"`"+`set -- $SSH_CONNECTION; sudo sshd -T -C "user=$(id -un),addr=$1,host=$1,laddr=$3,lport=$4"`+"`"+` and check MaxSessions and MaxStartups; mj recommends 200 and 100:30:300 respectively.`),
		)
	}
	detail := l10n.F("MaxSessions %d, MaxStartups %s. Mj multiplexes worker relay sessions over shared SSH connections.", values.sessions, values.startups)
	if values.useDNS {
		detail += "\n" + l10n.T("Host-based Match rules were evaluated against the client address and may differ because UseDNS is enabled.")
	}
	lowSessions := values.sessions < 200
	lowStartups := values.start < 100 || values.rate > 30 || values.full < 300
	if !lowSessions && !lowStartups {
		return doctorCheckReady(checkID, title, detail)
	}
	content := "# mj multiplexes worker relay sessions over shared SSH connections.\n# OpenSSH defaults (MaxSessions 10, MaxStartups 10:30:100) refuse relay sessions at about 40 containers.\n"
	if lowSessions {
		content += "MaxSessions 200\n"
	}
	if lowStartups {
		content += "MaxStartups 100:30:300\n"
	}
	return doctorCheckWarning(
		checkID,
		title,
		detail,
		// The lines are a file's contents, which stay as they are.
		l10n.F("On the host, put these lines in /etc/ssh/sshd_config.d/60-mj-mux.conf:\n%s\nThis works only if sshd_config includes sshd_config.d/*.conf (most Linux distributions do). Otherwise add the settings to sshd_config itself. Run `sudo sshd -t` to validate before reloading. On Linux with systemd, reload with `sudo systemctl reload \"$(systemctl show -p Id --value sshd.service)\"`. On macOS, launchd starts sshd for each new connection, so reconnect to apply the settings. Reconnect existing SSH masters, then rerun `%s` to verify the effective values.", strings.TrimSuffix(content, "\n"), core.MjCommand("doctor")),
	)
}

// effectiveSSHDLimits is what `sshd -T` reported that the check judges: the
// closure of Rust's `check` that parses it, as a value.
type effectiveSSHDLimits struct {
	sessions uint32
	// startups is `maxstartups`'s value as printed, trimmed.
	startups string
	start    uint32
	rate     uint32
	full     uint32
	useDNS   bool
}

// parseEffectiveSSHDLimits reads `maxsessions` and `maxstartups` from
// `sshd -T` output; nil when either is missing or malformed.
func parseEffectiveSSHDLimits(text string) *effectiveSSHDLimits {
	lines := docRustLines(text)
	// The first line carrying a key decides, even when its value is bad.
	firstWithPrefix := func(key string) (string, bool) {
		for _, line := range lines {
			if rest, ok := strings.CutPrefix(line, key); ok {
				return rest, true
			}
		}
		return "", false
	}
	sessionsText, ok := firstWithPrefix("maxsessions ")
	if !ok {
		return nil
	}
	sessions, ok := parseU32(strings.TrimSpace(sessionsText))
	if !ok {
		return nil
	}
	startups, ok := firstWithPrefix("maxstartups ")
	if !ok {
		return nil
	}
	var parts []uint32
	for _, part := range strings.Split(strings.TrimSpace(startups), ":") {
		parsed, ok := parseU32(part)
		if !ok {
			return nil
		}
		parts = append(parts, parsed)
	}
	limits := &effectiveSSHDLimits{sessions: sessions, startups: strings.TrimSpace(startups)}
	switch len(parts) {
	case 1:
		limits.start, limits.rate, limits.full = parts[0], 0, parts[0]
	case 3:
		limits.start, limits.rate, limits.full = parts[0], parts[1], parts[2]
	default:
		return nil
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "usedns yes" {
			limits.useDNS = true
			break
		}
	}
	return limits
}

// parseU32 is `value.parse::<u32>()`: decimal digits with an optional
// leading `+`.
func parseU32(value string) (uint32, bool) {
	if len(value) > 1 {
		value = strings.TrimPrefix(value, "+")
	}
	parsed, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(parsed), true
}
