// Port of mj-setup/src/doctor.rs (the harness, secret, sub-agent policy, Podman and Docker checks).

package setup

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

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
