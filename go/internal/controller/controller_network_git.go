// Port of mj-controller/src/controller/network_git.rs.

// Git initialization for independent, network-backed session checkouts.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Restores and retained profile switches share the launch cutoff policy.
// This runs after checkpoint restoration and before starting the worker.
func (c *Controller) verifyHistoryCutoffWorkspace(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/network_git.rs Controller::verify_history_cutoff_workspace")
}

// Fresh workspaces start at the remote's advertised default branch. A
// matching marker makes retries harmless without resetting session work.
func (c *Controller) initializeNetworkWorkspaces(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/network_git.rs Controller::initialize_network_workspaces")
}

func initializeWorkspace(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, launchBase *string, launchBranch *string, checkout *core.ExactCheckout) error {
	panic("unported: mj-controller/src/controller/network_git.rs initialize_workspace")
}

// Every question a fresh workspace asks before it is written, answered by one
// command. Directory, branch and base reach the script as positional
// arguments, never as shell text. A completed marker ends the script at once,
// so a retry costs this one command.
const freshWorkspaceProbes = `probe marker git -C "$1" config --local --get mj.remoteWorkspace
case $? in 1) ;; *) exit 0 ;; esac
probe default_ref git -C "$1" symbolic-ref --quiet refs/remotes/origin/HEAD || exit 0
if [ "$2" = 1 ]; then
    probe check_branch git -C "$1" check-ref-format --branch "$3" || exit 0
    branch=$3
else
    case "$out" in
        refs/remotes/origin/*) branch=${out#refs/remotes/origin/} ;;
        *) branch= ;;
    esac
fi
[ -n "$branch" ] || exit 0
probe branch_tip git -C "$1" rev-parse --verify "refs/remotes/origin/${branch}^{commit}" || exit 0
if [ "$4" = 1 ]; then
    probe base git -C "$1" rev-parse --verify --end-of-options "${5}^{commit}" || exit 0
fi
probe local_branch git -C "$1" show-ref --verify --quiet "refs/heads/${branch}"
exit 0
`

// One probe command, then one write command.
func initializeFreshWorkspace(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, launchBase *string, launchBranch *string) error {
	panic("unported: mj-controller/src/controller/network_git.rs initialize_fresh_workspace")
}

// Nested in `initialize_fresh_workspace` in Rust.
const initializeFreshWorkspacePURPOSE = "initialize network session Git checkout"

func gitArgv(directory string, arguments []string) []string {
	panic("unported: mj-controller/src/controller/network_git.rs git_argv")
}

func configureWorkspace(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, base string) error {
	panic("unported: mj-controller/src/controller/network_git.rs configure_workspace")
}

// The writes that mark a workspace complete, ready to follow other steps in
// one command.
func configureWorkspaceSteps(directory string, base string) ([]core.CommandStep, error) {
	panic("unported: mj-controller/src/controller/network_git.rs configure_workspace_steps")
}

func runSteps(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, steps []core.CommandStep) error {
	panic("unported: mj-controller/src/controller/network_git.rs run_steps")
}

// The markers [`configure_workspace`] writes, without the `origin` settings:
// a checkout without later history has no remote, and naming one would make
// `git remote` list it.
func configureWorkspaceWithoutOrigin(checked func([]string) (string, error), launchHead *string, base string) error {
	panic("unported: mj-controller/src/controller/network_git.rs configure_workspace_without_origin")
}

func prepareExactCheckout(git func([]string) (core.CommandOutput, error), checked func([]string) (string, error), sessionID string, checkout *core.ExactCheckout) error {
	panic("unported: mj-controller/src/controller/network_git.rs prepare_exact_checkout")
}

// Resume uses archived network provenance, never the current host checkout.
func manifestHasHistoryCutoffOriginDelta(manifest *core.ArchiveManifest) bool {
	panic("unported: mj-controller/src/controller/network_git.rs manifest_has_history_cutoff_origin_delta")
}

func checkpointHasHistoryCutoffOriginDelta(session *core.SessionRecord) (bool, error) {
	panic("unported: mj-controller/src/controller/network_git.rs checkpoint_has_history_cutoff_origin_delta")
}

func checkpointBundle(session *core.SessionRecord, config *core.Config) (core.ProjectBundleSpec, error) {
	panic("unported: mj-controller/src/controller/network_git.rs checkpoint_bundle")
}

func bundleFromManifestForSession(manifest *core.ArchiveManifest, session *core.SessionRecord, config *core.Config) (core.ProjectBundleSpec, error) {
	panic("unported: mj-controller/src/controller/network_git.rs bundle_from_manifest_for_session")
}
