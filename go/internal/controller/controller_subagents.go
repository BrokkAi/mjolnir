// Port of mj-controller/src/controller/subagents.rs.

// Registration and ownership rules for child sessions on a parent's target.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type OrchestratorPlacement struct {
	TargetID   string
	BundleID   string
	Project    *core.ProjectBundleSnapshot
	Directory  *string
	Allocation core.SessionResourceAllocation
}

// Creates a report directory on a target and prints its absolute path.
//
// `$1` is the directory, which may be relative to the login home the way an
// SSH or EC2 workspace is. `$2`, when not empty, is a repository whose
// `info/exclude` must list [`mj_core::subagent::PROJECT_REPORT_ROOT_DIR`], so a
// report root inside a bare project never shows in `git status`. A directory
// that is not a repository has no status to keep clean. The absolute path is
// what the parent and child are told, because neither runs in the login home.
const prepareReportDirScript = `set -eu
cd
mkdir -p -- "$1"
if [ -n "$2" ] && exclude=$(git -C "$2" rev-parse --git-path info/exclude 2>/dev/null); then
  case "$exclude" in /*) ;; *) exclude="$2/$exclude" ;; esac
  line="/$3/"
  if ! grep -qxF -- "$line" "$exclude" 2>/dev/null; then
    mkdir -p -- "$(dirname -- "$exclude")"
    if [ -s "$exclude" ] && [ -n "$(tail -c 1 -- "$exclude")" ]; then
      printf '
' >> "$exclude"
    fi
    printf '%s
' "$line" >> "$exclude"
  fi
fi
cd -- "$1"
pwd -P
`

// The argv that runs [`PREPARE_REPORT_DIR_SCRIPT`] for `directory`, adding
// the exclude line to `exclude_in` when given.
func prepareReportDirArgv(directory string, excludeIn *string) []string {
	panic("unported: mj-controller/src/controller/subagents.rs prepare_report_dir_argv")
}

// Run [`PREPARE_REPORT_DIR_SCRIPT`] on `backend` and return the absolute
// directory it printed.
func prepareReportDir(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, excludeIn *string) (string, error) {
	panic("unported: mj-controller/src/controller/subagents.rs prepare_report_dir")
}

const removeReportDirsScript = `set -eu
cd
root=$1
shift
case "$root" in /*) ;; *) root="$(pwd -P)/$root" ;; esac
if [ -L "$root" ]; then echo 'refusing a symlinked report root' >&2; exit 1; fi
case "$root" in
*/.mj/agents)
    if [ -L "${root%/agents}" ]; then echo 'refusing a symlinked report root' >&2; exit 1; fi ;;
esac
[ -e "$root" ] || exit 0
cd -- "$root"
status=0
for child do
    case "$child" in ''|*[!0123456789abcdefABCDEF]*) echo 'invalid report child id' >&2; exit 1;; esac
    rm -rf -- "$child" || status=1
done
# A shared bare-project root survives while anyone else's reports remain.
name=${root##*/}
cd ..
remaining=$(ls -A -- "$name")
if [ -z "$remaining" ]; then
    rmdir -- "$name"
fi
exit "$status"
`

// A pre-close snapshot survives the cascade deleting the children's rows.
type subagentReportCleanup struct {
	backend   core.TargetsTargetLocator
	sessionID string
	root      string
	childIDs  []string
}

func (s *subagentReportCleanup) execute(executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/subagents.rs SubagentReportCleanup::execute")
}

func cleanupOwnedReports(authority *reclamation, backend *core.TargetsTargetLocator, sessionID string, reports []struct {
	V0 string
	V1 string
}, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/subagents.rs cleanup_owned_reports")
}

func validateReportRoot(root string) error {
	panic("unported: mj-controller/src/controller/subagents.rs validate_report_root")
}

// Prepare the shared report directory before registering a child.
func (c *Controller) PrepareSubagentReportRoot(parentSessionID string, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/subagents.rs Controller::prepare_subagent_report_root")
}

// Create a registered child's own report directory on its target. A
// child registered without one has nothing to create.
func (c *Controller) prepareSubagentReportDir(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/subagents.rs Controller::prepare_subagent_report_dir")
}

// Store-only fixtures have no launching daemon. Production must register
// with the manager first, or sends can misclassify a starting child.
func (c *Controller) RegisterSubagent(request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	panic("unported: mj-controller/src/controller/subagents.rs Controller::register_subagent")
}

// Register managed launches before the committed relation becomes addressable.
func (c *Controller) RegisterSubagentWithManager(request sessiontypes.RegisterSubagentRequest, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, error) {
	panic("unported: mj-controller/src/controller/subagents.rs Controller::register_subagent_with_manager")
}

func (c *Controller) RegisterOrchestratorWithManager(request sessiontypes.RegisterSubagentRequest, placement OrchestratorPlacement, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, error) {
	panic("unported: mj-controller/src/controller/subagents.rs Controller::register_orchestrator_with_manager")
}

func (c *Controller) registerSubagentInner(request sessiontypes.RegisterSubagentRequest, placement *OrchestratorPlacement, manager *sessionruntime.SessionManagerControl) (core.SubagentRecord, error) {
	panic("unported: mj-controller/src/controller/subagents.rs Controller::register_subagent_inner")
}

// Count workers borrowing the owner's environment and each live
// orchestrator owning a separate environment directly under that owner.
// A parked worker holds no slot. Skip the child being restarted.
func (c *Controller) EnsureSubagentSlotAvailable(parentSessionID string, starting *string) error {
	panic("unported: mj-controller/src/controller/subagents.rs Controller::ensure_subagent_slot_available")
}

func ensureSubagentSlotAvailable(state *core.StateState, parentSessionID string, starting *string, maximum int) error {
	panic("unported: mj-controller/src/controller/subagents.rs ensure_subagent_slot_available")
}

// Older daemons registered children before saving their initial input. A
// replay of a still-provisioning registration completes that old transaction
// boundary before any worker can start. Existing groups retain their payload.
func RecoverRegisteredSubagentStartup(relation *core.SubagentRecord, fastMode bool) error {
	panic("unported: mj-controller/src/controller/subagents.rs recover_registered_subagent_startup")
}

func initialStartupDeliveries(relation *core.SubagentRecord, fastMode bool) ([]store.StartupDelivery, error) {
	panic("unported: mj-controller/src/controller/subagents.rs initial_startup_deliveries")
}

// One child that holds processes on its parent's target, as a cap refusal
// names it.
type liveSubagent struct {
	childSessionID string
	title          string
	state          string
}

// The word a cap refusal uses for a live child's state. An idle child is
// told apart from a working one, because only an idle child can be closed
// without losing work.
func liveSubagentState(session *core.SessionRecord) string {
	panic("unported: mj-controller/src/controller/subagents.rs live_subagent_state")
}

// The refusal a parent model reads when it asks for one child too many: how
// many are live, the maximum, which ones they are, and how a slot frees up.
func slotRefusal(live []liveSubagent, maximum int) string {
	panic("unported: mj-controller/src/controller/subagents.rs slot_refusal")
}

// What a parent's record keeps about a child its suspend stops: the child's
// listed title, one line of its task, and whether it had handed back.
func StoppedSubagent(state *core.StateState, childSessionID string, liveness *core.Liveness) (core.StoppedSubagent, error) {
	panic("unported: mj-controller/src/controller/subagents.rs stopped_subagent")
}

func siblingPath(path string, parentID string, childID string) (string, error) {
	panic("unported: mj-controller/src/controller/subagents.rs sibling_path")
}

func borrowedLocator(target core.TargetLocator, parentID string, childID string) (core.TargetLocator, error) {
	panic("unported: mj-controller/src/controller/subagents.rs borrowed_locator")
}

// Whether a child can be given the `handback` tool: it can whenever its
// harness receives Mjolnir's delegation tools. Other harnesses keep reporting
// through their last message.
func childGetsHandbackTool(harness core.HarnessKind) bool {
	panic("unported: mj-controller/src/controller/subagents.rs child_gets_handback_tool")
}

// A parent may delegate to Mjolnir children only if its own stored choice
// says so; historical records without a policy use native delegation. A parent
// using its harness's native delegation never received the Mjolnir tools, so
// a request from it is stale.
func ensureParentMayDelegate(parent *core.SessionRecord) error {
	panic("unported: mj-controller/src/controller/subagents.rs ensure_parent_may_delegate")
}

// Where a parent's children keep their report directories, before the target
// resolves it, and the repository whose `info/exclude` must list it.
func subagentReportRoot(parent *core.SessionRecord, backend *core.TargetsTargetLocator, checkout core.Checkout) (string, *string) {
	panic("unported: mj-controller/src/controller/subagents.rs subagent_report_root")
}
