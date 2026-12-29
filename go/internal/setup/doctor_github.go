// Port of mj-setup/src/doctor/github.rs.

// Whether a bare target's host can reach GitHub with nobody present.
//
// A bare target runs Git as the host's own account. Mjolnir's source fetch
// and publication checks use that account's credentials, and an agent's push
// goes through a generated Git config that includes the account's own
// `~/.gitconfig`. So the host needs a GitHub SSH key, or HTTPS through a
// credential helper together with `insteadOf` rules that send SSH GitHub
// URLs over HTTPS. Doctor reports which one the host has; it changes nothing.
// Its findings are warnings: a host that never uses GitHub needs neither.

package setup

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

var sshProbe = []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=5", "git@github.com"}

// A remote in each spelling Git accepts for GitHub over SSH.
func sshRemotes() []string {
	remotes := make([]string, 0, len(core.GithubSSHRewritePrefixes))
	for _, prefix := range core.GithubSSHRewritePrefixes {
		remotes = append(remotes, prefix+"octocat/hello-world.git")
	}
	return remotes
}

// The command that makes Git send each of those spellings over HTTPS.
func rewriteCommands() []string {
	commands := make([]string, 0, len(core.GithubSSHRewritePrefixes))
	for _, prefix := range core.GithubSSHRewritePrefixes {
		commands = append(commands, "git config --global --add url.https://github.com/.insteadOf "+prefix)
	}
	return commands
}

const fingerprintsURL = "https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints"

// Where a bare target's commands run.
//
//sumtype:decl
type bareHost interface{ isBareHost() }

type bareHostLocal struct{}

type bareHostSsh struct {
	value *core.SshTarget
}

func (bareHostLocal) isBareHost() {}
func (bareHostSsh) isBareHost()   {}

// Rust: `BareHost::location`.
func bareHostLocation(self bareHost) string {
	switch host := self.(type) {
	case bareHostLocal:
		return l10n.T("this machine")
	case bareHostSsh:
		return host.value.Destination
	default:
		panic(fmt.Sprintf("unknown bareHost %T", self))
	}
}

// `args` as a command on the host, with `env` set for it alone.
// Rust: `BareHost::command`.
func bareHostCommand(self bareHost, args []string, env []struct {
	V0 string
	V1 string
}, purpose string) core.CommandSpec {
	switch host := self.(type) {
	case bareHostLocal:
		command := core.NewCommandSpec(args[0], args[1:]).WithLocalSSHCommand().WithPurpose(purpose)
		for _, pair := range env {
			command.Env[pair.V0] = pair.V1
		}
		return command
	case bareHostSsh:
		var remote []string
		if len(env) > 0 {
			remote = append(remote, "env")
		}
		for _, pair := range env {
			remote = append(remote, pair.V0+"="+pair.V1)
		}
		remote = append(remote, args...)
		return strictSSHValidationCommand(host.value, remote, purpose)
	default:
		panic(fmt.Sprintf("unknown bareHost %T", self))
	}
}

// Why `ssh -T git@github.com` did not authenticate.
type sshRefusal struct {
	kind sshFailure
	// What to show the user: the first line OpenSSH printed, or why the
	// probe could not run.
	reported string
}

//sumtype:decl
type githubSsh interface{ isGithubSsh() }

type githubSshAuthenticated struct{}

type githubSshRefused struct {
	value sshRefusal
}

func (githubSshAuthenticated) isGithubSsh() {}
func (githubSshRefused) isGithubSsh()       {}

func probeGithubSSH(host bareHost, executor core.CommandExecutor) githubSsh {
	command := bareHostCommand(host, sshProbe, nil, "check GitHub SSH access")
	output, err := executor.Execute(&command)
	if err != nil {
		kind := sshFailureUnrecognized
		if isCommandTimedOut(err) {
			kind = sshFailureUnreachable
		}
		return githubSshRefused{value: sshRefusal{kind: kind, reported: alternate(err)}}
	}
	stderr := core.LossyUTF8(output.Stderr)
	stdout := core.LossyUTF8(output.Stdout)
	// GitHub greets with exit status 1 even when the key is accepted.
	if strings.Contains(stderr, "successfully authenticated") || strings.Contains(stdout, "successfully authenticated") {
		return githubSshAuthenticated{}
	}
	reported := l10n.T("no output")
	for _, line := range docRustLines(stderr) {
		if line = strings.TrimSpace(line); line != "" {
			reported = line
			break
		}
	}
	return githubSshRefused{value: sshRefusal{kind: classifySSHStderr(stderr), reported: reported}}
}

//sumtype:decl
type httpsCredentials interface{ isHttpsCredentials() }

type httpsCredentialsSupplied struct{}

// No helper answered, or the probe did not finish. Holds only our own
// description: the probe's output can carry a token and is never kept.
type httpsCredentialsUnavailable struct {
	value string
}

func (httpsCredentialsSupplied) isHttpsCredentials()    {}
func (httpsCredentialsUnavailable) isHttpsCredentials() {}

// Ask Git's credential machinery for github.com without ever prompting.
//
// Only the presence of a `password=` line is read from the output. The output
// is a real token, so it is marked sensitive and nothing derived from it is
// kept.
func probeHTTPSCredentials(host bareHost, executor core.CommandExecutor) httpsCredentials {
	command := bareHostCommand(
		host,
		[]string{"git", "credential", "fill"},
		[]bareHostEnv{
			{"GIT_TERMINAL_PROMPT", "0"},
			// A failing askpass makes Git give up instead of prompting.
			{"GIT_ASKPASS", "false"},
			{"GCM_INTERACTIVE", "never"},
		},
		"check GitHub HTTPS credentials",
	).WithSensitiveStdin([]byte("protocol=https\nhost=github.com\n\n"))
	command.SensitiveOutput = true
	output, err := executor.Execute(&command)
	noHelper := l10n.T("no Git credential helper supplies a password for github.com")
	switch {
	case err == nil && output.Status == 0:
		for _, line := range bytes.Split(output.Stdout, []byte("\n")) {
			if rest, ok := bytes.CutPrefix(line, []byte("password=")); ok && len(rest) > 0 {
				return httpsCredentialsSupplied{}
			}
		}
		return httpsCredentialsUnavailable{value: noHelper}
	case err == nil:
		return httpsCredentialsUnavailable{value: noHelper}
	case isCommandTimedOut(err):
		return httpsCredentialsUnavailable{value: l10n.T("`git credential fill` did not answer in time; a credential helper may be waiting for input")}
	default:
		return httpsCredentialsUnavailable{value: l10n.F("could not run `git credential fill`: %s", alternate(err))}
	}
}

// Whether Git on the host sends `remote` over HTTPS, with or without a
// username in the rewritten URL. Local: no network.
func rewritesToHTTPS(host bareHost, remote string, executor core.CommandExecutor) bool {
	command := bareHostCommand(host, []string{"git", "ls-remote", "--get-url", remote}, nil, "check GitHub URL rewriting")
	output, err := executor.Execute(&command)
	return err == nil && output.Status == 0 &&
		strings.HasPrefix(strings.TrimSpace(core.LossyUTF8(output.Stdout)), "https://")
}

// The one check for a bare target's GitHub access.
//
// Git picks the transport per URL spelling: a spelling an `insteadOf` rule
// rewrites goes over HTTPS whatever SSH could do, so the rewrite decides
// which credentials have to work. Every outcome but ready is a warning: a
// target that never touches GitHub works without any of this.
func githubAccessCheck(checkID string, title string, host bareHost, executor core.CommandExecutor) DoctorCheck {
	location := bareHostLocation(host)
	remotesByIndex := sshRemotes()
	var overHTTPS, overSSH []int
	for index := range remotesByIndex {
		if rewritesToHTTPS(host, remotesByIndex[index], executor) {
			overHTTPS = append(overHTTPS, index)
		} else {
			overSSH = append(overSSH, index)
		}
	}
	var refusal *sshRefusal
	if len(overSSH) > 0 {
		if refused, ok := probeGithubSSH(host, executor).(githubSshRefused); ok {
			refusal = &refused.value
		}
	}
	// HTTPS matters for rewritten spellings, and for a host whose SSH fails
	// it tells whether adding the rewrite would be enough.
	var httpsGap *string
	if len(overHTTPS) > 0 || refusal != nil {
		if unavailable, ok := probeHTTPSCredentials(host, executor).(httpsCredentialsUnavailable); ok {
			httpsGap = &unavailable.value
		}
	}
	remotes := func(indexes []int) string {
		names := make([]string, 0, len(indexes))
		for _, index := range indexes {
			names = append(names, remotesByIndex[index])
		}
		return joinAnd(names)
	}
	switch {
	case refusal == nil && httpsGap == nil:
		var route string
		switch {
		case len(overSSH) == 0:
			route = l10n.F("GitHub over HTTPS: Git on %s rewrites SSH GitHub URLs to HTTPS, and a Git credential helper there supplies github.com credentials.", location)
		case len(overHTTPS) == 0:
			route = l10n.F("GitHub over SSH: `ssh -T git@github.com` authenticates noninteractively on %s.", location)
		default:
			route = l10n.F("GitHub over SSH for %s and over HTTPS for %s: on %s, `ssh -T git@github.com` authenticates and a Git credential helper supplies github.com credentials.", remotes(overSSH), remotes(overHTTPS), location)
		}
		return doctorCheckReady(checkID, title, route)
	case refusal == nil:
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("Git on %s rewrites %s to HTTPS, but %s. Mjolnir's source fetch and publication checks there will fail for those GitHub remotes; agents' pushes in a session use the session's synced GitHub token instead.", location, remotes(overHTTPS), *httpsGap),
			l10n.F("On %s, run `gh auth login` then `gh auth setup-git` (it records gh's absolute path, which non-interactive SSH needs when gh is not on PATH). Or, if that host uses a GitHub SSH key, remove the rewrite with `git config --global --unset-all url.https://github.com/.insteadOf`. Rerun `%s` afterwards.", location, core.MjCommand("doctor")),
		)
	case httpsGap == nil:
		fixes := make([]string, 0, len(overSSH))
		for _, index := range overSSH {
			fixes = append(fixes, "`"+rewriteCommands()[index]+"`")
		}
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("A Git credential helper on %s supplies github.com credentials, but Git there does not rewrite %s to HTTPS, and SSH fails: %s. Agents' pushes to SSH GitHub remotes will fail.", location, remotes(overSSH), sshGap(refusal)),
			l10n.F("On %s, run %s, then rerun `%s`.", location, joinAnd(fixes), core.MjCommand("doctor")),
		)
	default:
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("%s cannot reach GitHub noninteractively. SSH: %s. HTTPS: %s.", location, sshGap(refusal), *httpsGap),
			noAccessRemediation(location, refusal.kind, len(overHTTPS) > 0),
		)
	}
}

func sshGap(refusal *sshRefusal) string {
	switch refusal.kind {
	case sshFailureUntrustedHostKey:
		return l10n.F("GitHub's host key is unknown or has changed (%s)", refusal.reported)
	case sshFailureUnauthenticated:
		return l10n.F("GitHub accepted no SSH key (%s)", refusal.reported)
	case sshFailureUnreachable:
		return l10n.F("github.com did not answer (%s)", refusal.reported)
	default:
		return l10n.F("`ssh -T git@github.com` failed (%s)", refusal.reported)
	}
}

// `rewritten`: Git already sends some SSH spelling over HTTPS, so an SSH key
// alone would not fix it.
func noAccessRemediation(location string, ssh sshFailure, rewritten bool) string {
	var sshFix string
	switch ssh {
	case sshFailureUntrustedHostKey:
		sshFix = l10n.F("Trust GitHub's SSH host key on %s: run `ssh -T git@github.com` there by hand, accept the key only if its fingerprint matches %s, and if the key changed run `ssh-keygen -R github.com` first", location, fingerprintsURL)
	case sshFailureUnreachable:
		sshFix = l10n.F("Make sure %s can reach github.com on port 22, then add a GitHub SSH key there", location)
	default:
		sshFix = l10n.F("Add a GitHub SSH key to %s (`ssh-keygen -t ed25519`, then add the public key at https://github.com/settings/keys)", location)
	}
	if rewritten {
		sshFix = l10n.F("%s, and remove the HTTPS rewrite with `git config --global --unset-all url.https://github.com/.insteadOf`", sshFix)
	}
	commands := rewriteCommands()
	scpRewrite, sshRewrite := commands[0], commands[1]
	return l10n.F("%s. Or use HTTPS: on %s, run `gh auth login` then `gh auth setup-git` (it records gh's absolute path, which non-interactive SSH needs when gh is not on PATH), then run `%s` and `%s`. Rerun `%s` afterwards.", sshFix, location, scpRewrite, sshRewrite, core.MjCommand("doctor"))
}

// bareHostEnv is one `(&str, &str)` environment pair of `BareHost::command`.
type bareHostEnv = struct {
	V0 string
	V1 string
}
