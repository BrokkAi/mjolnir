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
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

var sshProbe = []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=5", "git@github.com"}

// A remote in each spelling Git accepts for GitHub over SSH.
func sshRemotes() []string {
	panic("unported: mj-setup/src/doctor/github.rs ssh_remotes")
}

// The command that makes Git send each of those spellings over HTTPS.
func rewriteCommands() []string {
	panic("unported: mj-setup/src/doctor/github.rs rewrite_commands")
}

const fingerprintsURL = "https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints"

// Where a bare target's commands run.
type bareHost interface{ isBareHost() }

type bareHostLocal struct{}

type bareHostSsh struct {
	value *core.SshTarget
}

func (bareHostLocal) isBareHost() {}
func (bareHostSsh) isBareHost()   {}

// Rust: `BareHost::location`.
func bareHostLocation(self bareHost) string {
	panic("unported: mj-setup/src/doctor/github.rs BareHost::location")
}

// `args` as a command on the host, with `env` set for it alone.
// Rust: `BareHost::command`.
func bareHostCommand(self bareHost, args []string, env []struct {
	V0 string
	V1 string
}, purpose string) core.CommandSpec {
	panic("unported: mj-setup/src/doctor/github.rs BareHost::command")
}

// Why `ssh -T git@github.com` did not authenticate.
type sshRefusal struct {
	kind sshFailure
	// What to show the user: the first line OpenSSH printed, or why the
	// probe could not run.
	reported string
}

type githubSsh interface{ isGithubSsh() }

type githubSshAuthenticated struct{}

type githubSshRefused struct {
	value sshRefusal
}

func (githubSshAuthenticated) isGithubSsh() {}
func (githubSshRefused) isGithubSsh()       {}

func probeGithubSSH(host bareHost, executor core.CommandExecutor) githubSsh {
	panic("unported: mj-setup/src/doctor/github.rs probe_github_ssh")
}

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
	panic("unported: mj-setup/src/doctor/github.rs probe_https_credentials")
}

// Whether Git on the host sends `remote` over HTTPS, with or without a
// username in the rewritten URL. Local: no network.
func rewritesToHTTPS(host bareHost, remote string, executor core.CommandExecutor) bool {
	panic("unported: mj-setup/src/doctor/github.rs rewrites_to_https")
}

// The one check for a bare target's GitHub access.
//
// Git picks the transport per URL spelling: a spelling an `insteadOf` rule
// rewrites goes over HTTPS whatever SSH could do, so the rewrite decides
// which credentials have to work. Every outcome but ready is a warning: a
// target that never touches GitHub works without any of this.
func githubAccessCheck(checkID string, title string, host bareHost, executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor/github.rs github_access_check")
}

func sshGap(refusal *sshRefusal) string {
	panic("unported: mj-setup/src/doctor/github.rs ssh_gap")
}

// `rewritten`: Git already sends some SSH spelling over HTTPS, so an SSH key
// alone would not fix it.
func noAccessRemediation(location string, ssh sshFailure, rewritten bool) string {
	panic("unported: mj-setup/src/doctor/github.rs no_access_remediation")
}
