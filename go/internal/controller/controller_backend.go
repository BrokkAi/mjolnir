// Port of mj-controller/src/controller/backend.rs.

// Backend target, locator, and capacity conversion for provisioned sessions.

package controller

import (
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Inspect the actual execution checkout in a background worker.
func (c *Controller) SessionWorkingContext(sessionID string, executor core.CommandExecutor) (string, string, error) {
	panic("unported: mj-controller/src/controller/backend.rs Controller::session_working_context")
}

// The session checkout's branch, distance from upstream, and changed
// files, read with the target's own `git`. Builds on
// [`Self::session_working_context`], so it works wherever that does: a
// local checkout, a container, or an SSH host.
func (c *Controller) SessionGitStatus(sessionID string, executor core.CommandExecutor) (core.SessionGitStatus, error) {
	panic("unported: mj-controller/src/controller/backend.rs Controller::session_git_status")
}

func (c *Controller) ReconnectCommand(sessionID string) (core.CommandSpec, error) {
	panic("unported: mj-controller/src/controller/backend.rs Controller::reconnect_command")
}

// The directories the live sessions on one target write to.
func (c *Controller) sessionStoragePaths(targetID string) []string {
	panic("unported: mj-controller/src/controller/backend.rs Controller::session_storage_paths")
}

func (c *Controller) DeploymentCapacityTargets() []core.DeploymentCapacityTarget {
	panic("unported: mj-controller/src/controller/backend.rs Controller::deployment_capacity_targets")
}

// Nested in `deployment_capacity_targets` in Rust.
type deploymentCapacityTargetsHostProbes = struct {
	V0 []string
	V1 []struct {
		V0 core.SshTarget
		V1 []string
		V2 bool
		V3 []string
	}
}

// The full check behind the Targets pane's Test action.
func (c *Controller) TestTarget(targetID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/backend.rs Controller::test_target")
}

// The check a session wizard runs before it offers a target: the same
// one a launch runs, worded for a launch that has not happened yet.
func (c *Controller) CheckTargetReadiness(targetID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/backend.rs Controller::check_target_readiness")
}

func (c *Controller) configuredTarget(targetID string) (core.TargetTemplate, error) {
	panic("unported: mj-controller/src/controller/backend.rs Controller::configured_target")
}

// When a target is checked, which decides how its refusal ends.
type targetCheck int

const (
	// Before anything is launched: the session wizard's target row, the
	// Targets pane.
	targetCheckBeforeLaunch targetCheck = iota
	// Inside a launch, resume, or move, whose failure the launch-failure
	// dialog reports with its Retry launch button.
	targetCheckLaunch
)

// The clause that points at the failure dialog's Retry launch. Before a
// launch there is no such dialog to point at (launch finding R6-3).
func (t targetCheck) thenRetry() string {
	panic("unported: mj-controller/src/controller/backend.rs TargetCheck::then_retry")
}

// The directories Mjolnir writes to on an SSH host for one target, relative
// to the SSH user's home where they live there: worker roots, the upload
// staging and binary caches, and the workspace prefix or the container
// engine's storage. Each is measured at its nearest existing ancestor.
func sshStoragePaths(template core.TargetTemplate) []string {
	panic("unported: mj-controller/src/controller/backend.rs ssh_storage_paths")
}

// A target's configured mbx cache directory, when it names one.
func buildCacheDirectory(template core.TargetTemplate) (string, bool) {
	panic("unported: mj-controller/src/controller/backend.rs build_cache_directory")
}

// The paths the local probe measures for one local target.
func localStoragePaths(template core.TargetTemplate, mbxPaths []string) []string {
	panic("unported: mj-controller/src/controller/backend.rs local_storage_paths")
}

func pushUnique(paths *[]string, more []string) {
	panic("unported: mj-controller/src/controller/backend.rs push_unique")
}

// Check a target before a launch, resume, or move uses it.
//
// An SSH host's Podman or Docker runtime is verified by first-run setup, `mj doctor`,
// and the Targets pane's Test action; here it is assumed to still be as
// they left it, and only the host's reachability is checked. That probe
// joins an open shared connection, so it usually costs one SSH channel.
func preflightTarget(template core.TargetTemplate, executor core.CommandExecutor, check targetCheck) (targets.CgroupCapabilities, bool, error) {
	panic("unported: mj-controller/src/controller/backend.rs preflight_target")
}

// [`preflight_target`] for a launch that is about to create `target`.
//
// An SSH Podman host that will be asked which limits its engine can enforce
// answers that in the same SSH command as the reachability check, so the
// launch pays one round trip for both.
func preflightLaunchTarget(template core.TargetTemplate, target *core.TargetsTargetTemplate, executor core.CommandExecutor) (targets.CgroupCapabilities, bool, error) {
	panic("unported: mj-controller/src/controller/backend.rs preflight_launch_target")
}

// Check that a target's host and runtime can run sessions.
func verifyTarget(template core.TargetTemplate, executor core.CommandExecutor, check targetCheck) (targets.CgroupCapabilities, bool, error) {
	panic("unported: mj-controller/src/controller/backend.rs verify_target")
}

func verifySSHConnectivity(ssh *core.SshTarget, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/backend.rs verify_ssh_connectivity")
}

func backendSessionBundle(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) (core.ProjectBundleSpec, error) {
	panic("unported: mj-controller/src/controller/backend.rs backend_session_bundle")
}

func applySessionHistoryCutoff(session *core.SessionRecord, config *core.Config, spec *core.ProjectBundleSpec) error {
	panic("unported: mj-controller/src/controller/backend.rs apply_session_history_cutoff")
}

func sessionCheckoutDestination(session *core.SessionRecord, config *core.Config, repositoryID string) (string, error) {
	panic("unported: mj-controller/src/controller/backend.rs session_checkout_destination")
}

// The history a session created with `no_later_history` starts with: its
// exact checkout and the launch base, which must then be a commit ID.
func sessionHistoryCutoff(session *core.SessionRecord) (core.HistoryCutoff, bool, error) {
	panic("unported: mj-controller/src/controller/backend.rs session_history_cutoff")
}

func backendBundleWithSources(bundle *core.ProjectBundle, sources *map[string]core.NetworkGitSource, executor core.CommandExecutor) (core.ProjectBundleSpec, error) {
	panic("unported: mj-controller/src/controller/backend.rs backend_bundle_with_sources")
}

// Per-session credential policy applied while creating a container.
//
// Rust derives: Debug, Clone, Copy, Default
type containerOverrides struct {
	NoGithubCredentials bool
}

// Rust: `ContainerOverrides::for_session`.
func containerOverridesForSession(session *core.SessionRecord) containerOverrides {
	panic("unported: mj-controller/src/controller/backend.rs ContainerOverrides::for_session")
}

// Resolve the project assignment before preflight, creation, or recreation.
// A target without project images does not require an additional host probe.
func SessionTarget(config *core.Config, bundleID string, targetID string, executor core.CommandExecutor) (core.TargetTemplate, error) {
	panic("unported: mj-controller/src/controller/backend.rs session_target")
}

func backendTarget(template core.TargetTemplate, allocation core.SessionResourceAllocation, overrides containerOverrides) (core.TargetsTargetTemplate, error) {
	panic("unported: mj-controller/src/controller/backend.rs backend_target")
}

func configureGithubTokenEnvironment(target *core.TargetsTargetTemplate) bool {
	panic("unported: mj-controller/src/controller/backend.rs configure_github_token_environment")
}

func useGithubHTTPSURLs(bundle *core.ProjectBundleSpec) {
	panic("unported: mj-controller/src/controller/backend.rs use_github_https_urls")
}

// The container engine's `--env` arguments for the template's environment.
//
// Only literal entries become arguments. A value that comes from a reference
// (`from_env`, `from_secret`) would be recorded by the engine in the
// container's configuration, where `inspect` and a later upgrade can read it
// and a rotated secret could never replace it. Referenced values reach the
// worker, the harness, and its shells through the session's `0600`
// `launch.json` instead (see `TargetRuntimeSettings::launch_environment`).
func containerEnvironment(container *core.ContainerTemplate, overrides containerOverrides) []string {
	panic("unported: mj-controller/src/controller/backend.rs container_environment")
}

func backendContainer(container *core.ContainerTemplate, allocation core.SessionResourceAllocation, overrides containerOverrides) core.TargetsContainerTemplate {
	panic("unported: mj-controller/src/controller/backend.rs backend_container")
}

// How long a freshly launched EC2 instance may take to accept SSH.
const awsSSHReadyTimeout time.Duration = 300 * time.Second

const awsSSHReadyRetryDelay time.Duration = 3 * time.Second

// Poll a remote host until it accepts SSH, or until the deadline passes.
//
// `now` and `sleep` are injected so tests can drive the deadline without
// waiting in real time.
func waitForSSHReady(executor core.CommandExecutor, probe *core.CommandSpec, timeout time.Duration, now func() time.Time, sleep func(time.Duration)) error {
	panic("unported: mj-controller/src/controller/backend.rs wait_for_ssh_ready")
}

// Wait for a newly provisioned EC2 host using the same readiness policy as
// session-owned instances. Call from supervised blocking work.
func WaitForEC2SSH(executor core.CommandExecutor, ssh *core.SshTarget) error {
	panic("unported: mj-controller/src/controller/backend.rs wait_for_ec2_ssh")
}

// Wait until a rebooting EC2 host answers SSH from a boot other than
// `previous_boot_id`, so an answer from the old boot, just before it goes
// down, cannot pass for the new one. Call from supervised blocking work.
func WaitForEC2Reboot(executor core.CommandExecutor, ssh *core.SshTarget, previousBootID string) error {
	panic("unported: mj-controller/src/controller/backend.rs wait_for_ec2_reboot")
}

func locatorAfterProvisionNamed(canonical core.TargetTemplate, backend *core.TargetsTargetTemplate, sessionID string, firstOutput *core.CommandOutput, executor core.CommandExecutor, name string) (core.TargetLocator, error) {
	panic("unported: mj-controller/src/controller/backend.rs locator_after_provision_named")
}
