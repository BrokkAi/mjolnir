// Port of mj-controller/src/controller/worktree.rs.

// Managed worktrees and raw-to-workspace project conversion.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// The persisted checkout intent; materialization may run alongside worker setup.
type preparedManagedCheckout struct {
	worktree core.ManagedWorktree
	upstream *string
}

func (p *preparedManagedCheckout) Execute(executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/worktree.rs PreparedManagedCheckout::execute")
}

// Keep recovery data when neither the checkout nor its retained branch
// can hold the session's work. Run under archive lifecycle ownership.
func (c *Controller) GuardStoppedArchiveRecovery(sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::guard_stopped_archive_recovery")
}

// Inspect in a supervised worker, never on a UI event loop.
func (c *Controller) ManagedWorktreeOptions(targetID string, directory string, executor core.CommandExecutor) (core.ManagedWorktreeOptions, error) {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::managed_worktree_options")
}

// Resolve first so validation, review, and launch use the same path.
func (c *Controller) ResolveProjectDirectory(targetID string, directory string, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::resolve_project_directory")
}

// [`Self::resolve_project_directory`], also saying whether the directory
// is a plain folder without Git commits rather than a committed checkout.
func (c *Controller) ResolveAndClassifyProjectDirectory(targetID string, directory string, executor core.CommandExecutor) (string, bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::resolve_and_classify_project_directory")
}

// Verify a bare project before leaving the project-directory dialog.
func (c *Controller) ValidateProjectDirectory(targetID string, directory string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::validate_project_directory")
}

// Validate an existing host-bare checkout on its actual SSH host; it may
// be a plain directory, just like the original local-bare checkout.
func (c *Controller) validateExistingProjectDirectory(session *core.SessionRecord, targetID string, directory string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::validate_existing_project_directory")
}

// Verify a bare project, and say whether it is a plain folder. Only a
// local target accepts one; a remote bare project must be a repository.
func (c *Controller) classifyProjectDirectory(targetID string, directory string, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::classify_project_directory")
}

// Resolves a session's canonical project without doing process work on a
// UI loop. Raw checkouts use their Git origin when available, then their
// canonical Git root or local directory.
func (c *Controller) ResolveSessionProjectSource(sessionID string, executor core.CommandExecutor) (core.ProjectSourceIdentity, error) {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::resolve_session_project_source")
}

// Resolve the checkout a bundle session is moving into, and check that it
// is free, before the session record names it.
func (c *Controller) planWorkspaceToRaw(session *core.SessionRecord, targetID string, originDelta bool, executor core.CommandExecutor) (workspaceToRawConversion, error) {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::plan_workspace_to_raw")
}

func (c *Controller) planManagedRawWorktree(sessionID string, executor core.CommandExecutor) (preparedManagedCheckout, bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs Controller::plan_managed_raw_worktree")
}

// A directory alone is not a checkout: it may have been recreated empty, or
// Git may walk upward into an unrelated repository. Verify both its root and
// its checked-out branch before treating it as recovery data.
func archiveHasSessionCheckout(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs archive_has_session_checkout")
}

type rawProjectInspection struct {
	sourceProjectDirectory string
	sourceRepository       string
	primaryCheckout        bool
	upstream               *string
}

func managedCloneStartingBranch(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string, selected *string) (string, bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs managed_clone_starting_branch")
}

// Bring the source's cached `origin` branches up to date before a new clone
// takes its starting commit from them, as a person fetches before branching.
// The fetch lands in the source repository rather than the clone because
// clone recovery requires the session's base commit there.
func refreshSourceOrigin(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string) error {
	panic("unported: mj-controller/src/controller/worktree.rs refresh_source_origin")
}

// Run a network Git command against `origin`. A host can hold an HTTPS
// credential for GitHub, such as a GitHub CLI login, without an SSH key;
// sessions there push over HTTPS. So when a GitHub SSH origin fails, the
// command runs once more over HTTPS with the host's own credential helpers.
func originNetworkGitStdout(class core.SshTrafficClass, executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string, originURL string, args []string, purpose string) (string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs origin_network_git_stdout")
}

func sourceFetchLock(target core.ManagedWorktreeTarget, repository string) *Mutex[struct{}] {
	panic("unported: mj-controller/src/controller/worktree.rs source_fetch_lock")
}

// Nested in `source_fetch_lock` in Rust.
// unported value: OnceLock::new()
var sourceFetchLockLOCKS sessionruntime.OnceLock[Mutex[map[string]*Mutex[struct{}]]]

// A Git command that contacts the remote, which must fail rather than wait
// for credentials no one is present to give. Over SSH the far side has no
// terminal, so Git cannot prompt there.
func managedNetworkGitCommand(class core.SshTrafficClass, target core.ManagedWorktreeTarget, directory string, args []string, purpose string) core.CommandSpec {
	panic("unported: mj-controller/src/controller/worktree.rs managed_network_git_command")
}

func managedGitCommand(class core.SshTrafficClass, target core.ManagedWorktreeTarget, directory string, args []string, purpose string) core.CommandSpec {
	panic("unported: mj-controller/src/controller/worktree.rs managed_git_command")
}

func commandStdout(output core.CommandOutput, purpose string) (string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs command_stdout")
}

func managedGitStdout(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory string, args []string, purpose string) (string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs managed_git_stdout")
}

// An absolute path Git printed on `target`: canonical on this machine, so it
// compares equal to every other local repository path, and kept as POSIX
// text on a remote one.
func gitOutputPath(target core.ManagedWorktreeTarget, path string) (string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs git_output_path")
}

// Resolve a checkout's stable repository root, collapsing linked worktrees
// onto the main worktree when Git exposes the shared `.git` directory.
func resolveGitRoot(target core.ManagedWorktreeTarget, directory string, executor core.CommandExecutor) (string, bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs resolve_git_root")
}

// Inspect a local launch directory using the same Git error handling and
// linked-worktree identity as existing sessions.
func LocalProjectRepository(directory string, executor core.CommandExecutor) (string, bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs local_project_repository")
}

// Which checkout each still-empty target repository is seeded from, or `None`
// when this connect must not seed at all. A converting resume carries the
// session's own checkout; every other seed comes from the bundle's local path.
// Reshape a raw session's record for the workspace target it is moving into.
func applyRawToWorkspace(record *core.SessionRecord, conversion *rawToWorkspaceConversion) error {
	panic("unported: mj-controller/src/controller/worktree.rs apply_raw_to_workspace")
}

// A resume that changes how a session is represented, resolved before the
// session record or the configuration changes.
type resumeConversion interface{ isResumeConversion() }

type resumeConversionRawToWorkspace struct {
	value *rawToWorkspaceConversion
}

type resumeConversionWorkspaceToRaw struct {
	value workspaceToRawConversion
}

func (resumeConversionRawToWorkspace) isResumeConversion() {}
func (resumeConversionWorkspaceToRaw) isResumeConversion() {}

// Rust: `ResumeConversion::raw_to_workspace`.
func worktreeResumeConversionRawToWorkspace(self resumeConversion) *rawToWorkspaceConversion {
	panic("unported: mj-controller/src/controller/worktree.rs ResumeConversion::raw_to_workspace")
}

// Rust: `ResumeConversion::workspace_to_raw`.
func worktreeResumeConversionWorkspaceToRaw(self resumeConversion) *workspaceToRawConversion {
	panic("unported: mj-controller/src/controller/worktree.rs ResumeConversion::workspace_to_raw")
}

// Everything a workspace-to-raw resume needs. The worktree does not exist yet:
// the record names it first, so a failure cleans it up through the same path
// as a new raw session's.
type workspaceToRawConversion struct {
	worktree core.ManagedWorktree
	// The first move retires this session's checkout but deliberately keeps
	// its `mj/<session>` branch for source recovery. Reattach that branch on
	// the return move instead of trying to create it a second time.
	reuseExistingBranch bool
}

// Reshape a bundle session's record for the checkout it is moving into. The
// bundle stays: it still describes the repository the checkout came from.
func applyWorkspaceToRaw(record *core.SessionRecord, conversion *workspaceToRawConversion) {
	panic("unported: mj-controller/src/controller/worktree.rs apply_workspace_to_raw")
}

// Everything a raw-to-workspace transition needs before the session record
// changes. The accepted bundle remains the session's bundle.
type rawToWorkspaceConversion struct {
	// The checkout whose branch, head commit, and dirty state move into the
	// target. For a managed session this is the session's own worktree, not
	// the user's primary checkout.
	checkout string
	// The repository in the accepted bundle that corresponds to this checkout.
	repositoryID string
	// The accepted repository's target layout.
	destination string
	// The accepted bundle snapshot, retained if the older record had only a
	// configuration-backed definition.
	project core.ProjectBundleSnapshot
	// The network source the workspace target will use. Configured GitHub
	// sources remain authoritative; local-source bundles use the live
	// checkout's resolved remote.
	source core.NetworkGitSource
	// Removed once the target holds the checkout, and only then.
	retire *core.ManagedWorktree
}

// Explain why a recorded remote checkout cannot be converted yet.
func remoteRawRecoveryRefusal(session *core.SessionRecord, checkout core.Checkout, reason string) string {
	panic("unported: mj-controller/src/controller/worktree.rs remote_raw_recovery_refusal")
}

// Plan a raw-to-workspace transition from an `OriginDelta` archive without
// touching the (possibly retired or deleted) local checkout on disk.
func planRawToWorkspaceFromOriginDelta(session *core.SessionRecord, archiveManifest *core.ArchiveManifest, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	panic("unported: mj-controller/src/controller/worktree.rs plan_raw_to_workspace_from_origin_delta")
}

func planRawToWorkspaceFromMetadata(session *core.SessionRecord, metadata *core.RepositoryMetadata, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	panic("unported: mj-controller/src/controller/worktree.rs plan_raw_to_workspace_from_metadata")
}

// Resolve a history-only mirror's recorded network source without probing its checkout.
func historyOnlyMirrorSource(session *core.SessionRecord, config *core.Config, repositoryID string) (core.NetworkGitSource, bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs history_only_mirror_source")
}

// Plan a fresh workspace from the recorded origin of a history-only mirror.
func planRawHistoryOnlyMirror(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	panic("unported: mj-controller/src/controller/worktree.rs plan_raw_history_only_mirror")
}

// Resolve a raw session's accepted project and plan its checkout transition.
// Reads Git; changes neither the record nor configuration.
func planRawToWorkspaceForSession(session *core.SessionRecord, checkout core.Checkout, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	panic("unported: mj-controller/src/controller/worktree.rs plan_raw_to_workspace_for_session")
}

func acceptedProjectSnapshot(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) (core.ProjectBundleSnapshot, error) {
	panic("unported: mj-controller/src/controller/worktree.rs accepted_project_snapshot")
}

func planRawToWorkspaceWithCheckout(checkout core.Checkout, project *core.ProjectBundleSnapshot, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	panic("unported: mj-controller/src/controller/worktree.rs plan_raw_to_workspace_with_checkout")
}

type legacyRawConversionSnapshot struct {
	repository     checkpoint.RepositorySnapshot
	untrackedPaths []string
	packDir        string
}

// Capture an untouched legacy raw checkout using Milestone 1's
// `capture_workspace_snapshot` (`CheckoutOwnership::Raw { launch: None }`,
// `UntrackedConsent::Any`). Returns the origin-delta `RepositorySnapshot`
// (whose pack file lives in `_pack_dir`) and the list of untracked paths that
// remain in the untouched raw checkout for the resume notice.
func captureLegacyRawCheckoutSnapshot(checkout string, repositoryID string, source *core.NetworkGitSource, destination string, git checkpoint.GitCommandRunner) (legacyRawConversionSnapshot, error) {
	panic("unported: mj-controller/src/controller/worktree.rs capture_legacy_raw_checkout_snapshot")
}

func rawConversionPreviewWithCheckout(session *core.SessionRecord, conversion *rawToWorkspaceConversion, executor core.CommandExecutor) (core.RawConversionPreview, error) {
	panic("unported: mj-controller/src/controller/worktree.rs raw_conversion_preview_with_checkout")
}

// The conversion snapshot carries each gitlink as the commit it points to,
// so uncommitted work in a submodule would not arrive. A gitlink with no
// `.gitmodules` entry never blocks the move; it is logged because its files
// stay behind.
func rejectDirtySubmodulesForMove(git checkpoint.GitCommandRunner, checkout string) error {
	panic("unported: mj-controller/src/controller/worktree.rs reject_dirty_submodules_for_move")
}

// Runs checkpoint Git policy through the owning command executor, retaining
// cancellation and the source target's filesystem namespace.
type executorGit[E any] struct {
	executor E
	location executorGitLocation
}

type executorGitLocation interface{ isExecutorGitLocation() }

type executorGitLocationLocal struct{}

type executorGitLocationSession struct {
	backend *core.TargetsTargetLocator
	id      string
}

func (executorGitLocationLocal) isExecutorGitLocation()   {}
func (executorGitLocationSession) isExecutorGitLocation() {}

// Rust: `ExecutorGit::local`.
func executorGitLocal[E any](executor E) executorGit[E] {
	panic("unported: mj-controller/src/controller/worktree.rs ExecutorGit::local")
}

// Rust: `ExecutorGit::for_session`.
func executorGitForSession[E any](executor E, backend *core.TargetsTargetLocator, id string) executorGit[E] {
	panic("unported: mj-controller/src/controller/worktree.rs ExecutorGit::for_session")
}

// Rust: `GitCommandRunner::run`.
func (e *executorGit[E]) Run(repository string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	panic("unported: mj-controller/src/controller/worktree.rs ExecutorGit::run")
}

// Commits the conversion archive has to carry. A checkout whose origin refs
// are missing even after a repair fetch reports nothing rather than counting
// its entire history as unpushed.
func unpushedCommitCount(executor core.CommandExecutor, checkout string) (uint64, error) {
	panic("unported: mj-controller/src/controller/worktree.rs unpushed_commit_count")
}

func originRefsAvailable(executor core.CommandExecutor, checkout string) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs origin_refs_available")
}

func originRefsListed(executor core.CommandExecutor, checkout string) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs origin_refs_listed")
}

// Rust derives: Debug, Default, Clone, Copy, PartialEq, Eq
type dirtyFileCounts struct {
	stagedFiles    uint64
	unstagedFiles  uint64
	untrackedFiles uint64
}

// Count what `git status` reports, one entry per path. A rename's second
// record names the original path, so it is consumed rather than counted.
func worktreeDirtyFileCounts(executor core.CommandExecutor, checkout string) (dirtyFileCounts, error) {
	panic("unported: mj-controller/src/controller/worktree.rs dirty_file_counts")
}

// How much untracked content the conversion archive has to carry. `git status`
// collapses an untracked directory into one entry, so the bytes come from the
// file list instead.
func untrackedBytes(executor core.CommandExecutor, checkout string) (uint64, error) {
	panic("unported: mj-controller/src/controller/worktree.rs untracked_bytes")
}

// Where a checkout stands: its head commit and, unless detached, its branch.
type checkoutPosition struct {
	headCommit string
	branch     *string
}

func readCheckoutPosition(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory string, fullBranchRef bool) (checkoutPosition, error) {
	panic("unported: mj-controller/src/controller/worktree.rs read_checkout_position")
}

// The commit the session branch was created at, as the base for diffs and
// checkpoint bundles. Prefers the recorded base; sessions created before it
// was recorded fall back to the branch reflog, like `branch_creation_commit`
// in mj-checkpoint. A reflog that has expired leaves only the live head,
// which yields an empty bundle rather than a failed checkpoint.
func managedWorktreeBaseCommit(worktree *core.ManagedWorktree, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs managed_worktree_base_commit")
}

func rawCheckoutPositionWithCheckout(session *core.SessionRecord, checkout core.Checkout, config *core.Config, projectDirectory string, fullBranchRef bool, executor core.CommandExecutor) (checkoutPosition, error) {
	panic("unported: mj-controller/src/controller/worktree.rs raw_checkout_position_with_checkout")
}

// One conversation line for a raw session whose checkout moved on while the
// session was stopped. `None` when the checkout is where the checkpoint left
// it, or when the checkpoint recorded no repository to compare against.
//
// This reports; it never reconciles. The working tree is the truth.
func rawCheckoutDivergenceNotice(directory string, recorded *core.RepositoryMetadata, live *checkoutPosition) (string, bool) {
	panic("unported: mj-controller/src/controller/worktree.rs raw_checkout_divergence_notice")
}

func checkoutPositionText(headCommit string, branch *string) string {
	panic("unported: mj-controller/src/controller/worktree.rs checkout_position_text")
}

// Everything [`inspect_raw_project`] asks of a remote project, in one SSH
// round trip. The directory is a positional argument, never script text. A
// required answer that fails ends the script, since the rest could only
// repeat the failure; the upstream is asked only for a named branch.
const rawProjectProbes = `probe toplevel git -C "$1" rev-parse --show-toplevel || exit 0
probe prefix git -C "$1" rev-parse --show-prefix || exit 0
probe git_dir git -C "$1" rev-parse --absolute-git-dir || exit 0
probe common_git_dir git -C "$1" rev-parse --path-format=absolute --git-common-dir || exit 0
if probe branch git -C "$1" symbolic-ref --quiet --short HEAD && [ -n "$out" ]; then
    probe upstream git -C "$1" for-each-ref --format='%(upstream:short)' "refs/heads/$out"
fi
exit 0
`

func inspectRawProjectOverSSH(executor core.CommandExecutor, target core.ManagedWorktreeTarget, selected string) (rawProjectInspection, error) {
	panic("unported: mj-controller/src/controller/worktree.rs inspect_raw_project_over_ssh")
}

// Nested in `inspect_raw_project_over_ssh` in Rust.
const inspectRawProjectOverSSHPURPOSE = "inspect raw project Git state"

// Nested in `inspect_raw_project_over_ssh` in Rust.
func inspectRawProjectOverSSHAnswer(probes map[string]core.CommandOutput, name string, purpose string) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/worktree.rs inspect_raw_project_over_ssh::answer")
}

func inspectRawProject(executor core.CommandExecutor, target core.ManagedWorktreeTarget, selected string) (rawProjectInspection, error) {
	panic("unported: mj-controller/src/controller/worktree.rs inspect_raw_project")
}

// Whether the checkout lives under its source repository, where the exclusion
// of `.mj/clones/` belongs. A checkout built elsewhere (an export's scratch
// directory) must leave the user's repository configuration alone.
func managedCheckoutIsInsideSource(checkout *core.ManagedWorktree) bool {
	panic("unported: mj-controller/src/controller/worktree.rs managed_checkout_is_inside_source")
}

func ensureManagedWorktreeExcluded(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string, kind core.ManagedCheckoutKind) error {
	panic("unported: mj-controller/src/controller/worktree.rs ensure_managed_worktree_excluded")
}

// Nested in `ensure_managed_worktree_excluded` in Rust.
const ensureManagedWorktreeExcludedSCRIPT = `set -eu
exclude=$1
entry=$2
mkdir -p "$(dirname "$exclude")"
touch "$exclude"
if ! grep -Fqx "$entry" "$exclude"; then
  if [ -s "$exclude" ] && [ "$(tail -c 1 "$exclude" | wc -l)" -eq 0 ]; then printf '\n' >>"$exclude"; fi
  printf '# Hel managed worktrees\n%s\n' "$entry" >>"$exclude"
fi`

func managedWorktreeCheckoutExists(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs managed_worktree_checkout_exists")
}

// Whether a managed worktree's checkout holds work that removing it would
// destroy. A checkout that is already gone holds nothing.
//
// This asks the session's own worktree the porcelain question
// [`create_managed_worktree`] asks of the primary checkout.
func managedWorktreeCheckoutIsDirty(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs managed_worktree_checkout_is_dirty")
}

// Whether a new managed worktree needs the primary checkout to be clean.
type primaryCheckoutRequirement int

const (
	// A new raw session starts from the primary checkout's HEAD, so work that
	// is only in its working tree would be silently left behind.
	primaryCheckoutRequirementClean primaryCheckoutRequirement = iota
	// A session moving out of its target replaces the worktree's contents from
	// its checkpoint, so the primary checkout's own changes are beside the
	// point.
	primaryCheckoutRequirementAny
)

func createManagedWorktree(executor core.CommandExecutor, worktree *core.ManagedWorktree, upstream *string, requirement primaryCheckoutRequirement) error {
	panic("unported: mj-controller/src/controller/worktree.rs create_managed_worktree")
}

type cloneSeedMode interface{ isCloneSeedMode() }

type cloneSeedModeFreshBranch struct{}

type cloneSeedModeFreshHead struct{}

// Apply the snapshot with `git`, which carries the caller's cancellation.
type cloneSeedModeLocalSnapshot struct {
	snapshot *checkpoint.WorkspaceSnapshot
	git      checkpoint.GitCommandRunner
}

type cloneSeedModeRemoteSnapshot struct {
	objectFormat string
	originURL    *string
}

func (cloneSeedModeFreshBranch) isCloneSeedMode()    {}
func (cloneSeedModeFreshHead) isCloneSeedMode()      {}
func (cloneSeedModeLocalSnapshot) isCloneSeedMode()  {}
func (cloneSeedModeRemoteSnapshot) isCloneSeedMode() {}

// Rust: `CloneSeedMode::snapshot_object_format`.
func cloneSeedModeSnapshotObjectFormat(self cloneSeedMode) (string, bool) {
	panic("unported: mj-controller/src/controller/worktree.rs CloneSeedMode::snapshot_object_format")
}

// Rust: `CloneSeedMode::snapshot_origin_url`.
func cloneSeedModeSnapshotOriginURL(self cloneSeedMode) (string, bool) {
	panic("unported: mj-controller/src/controller/worktree.rs CloneSeedMode::snapshot_origin_url")
}

// Rust: `CloneSeedMode::local_snapshot`.
func worktreeCloneSeedModeLocalSnapshot(self cloneSeedMode) (*checkpoint.WorkspaceSnapshot, checkpoint.GitCommandRunner, bool) {
	panic("unported: mj-controller/src/controller/worktree.rs CloneSeedMode::local_snapshot")
}

// Rust: `CloneSeedMode::is_fresh_branch`.
func cloneSeedModeIsFreshBranch(self cloneSeedMode) bool {
	panic("unported: mj-controller/src/controller/worktree.rs CloneSeedMode::is_fresh_branch")
}

type managedCloneRestoreOutcome interface{ isManagedCloneRestoreOutcome() }

// Snapshot was applied directly into the local managed clone.
type managedCloneRestoreOutcomeRestoredLocally struct {
	value []string
}

// Empty clone was seeded on the remote SSH target; the target worker
// must run `restore_repositories` during `restore_into_target`.
type managedCloneRestoreOutcomeSeededForRemoteRestore struct{}

func (managedCloneRestoreOutcomeRestoredLocally) isManagedCloneRestoreOutcome()        {}
func (managedCloneRestoreOutcomeSeededForRemoteRestore) isManagedCloneRestoreOutcome() {}

// Move's keep stream arrives before the clone exists. Its sibling staging
// path belongs to the same checkout and is reclaimed with it on rollback.
func managedCloneMoveKeepStage(worktree *core.ManagedWorktree) string {
	panic("unported: mj-controller/src/controller/worktree.rs managed_clone_move_keep_stage")
}

func publishManagedCloneMoveKeep(worktree *core.ManagedWorktree, sessionID string) error {
	panic("unported: mj-controller/src/controller/worktree.rs publish_managed_clone_move_keep")
}

func createManagedClone(executor core.CommandExecutor, checkout *core.ManagedWorktree) error {
	panic("unported: mj-controller/src/controller/worktree.rs create_managed_clone")
}

func createManagedCloneWithSnapshot(executor core.CommandExecutor, checkout *core.ManagedWorktree, mode cloneSeedMode) ([]string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs create_managed_clone_with_snapshot")
}

func copyClonePushConfiguration(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string) error {
	panic("unported: mj-controller/src/controller/worktree.rs copy_clone_push_configuration")
}

func copySourceOriginRefs(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string) error {
	panic("unported: mj-controller/src/controller/worktree.rs copy_source_origin_refs")
}

func copyCloneLocalGitPreferences(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string) error {
	panic("unported: mj-controller/src/controller/worktree.rs copy_clone_local_git_preferences")
}

func cloneLocalPreference(key string) bool {
	panic("unported: mj-controller/src/controller/worktree.rs clone_local_preference")
}

// Recreate a retired checkout from the session branch. Returns whether this
// call created it, so a failed resume can put the session back into its
// stopped, checkout-free state.
func restoreManagedCloneOriginDelta(executor core.CommandExecutor, worktree *core.ManagedWorktree, archive string, manifest *core.ArchiveManifest) (managedCloneRestoreOutcome, error) {
	panic("unported: mj-controller/src/controller/worktree.rs restore_managed_clone_origin_delta")
}

// Upgrade a legacy linked-worktree record to a fresh independent managed clone
// under `<source_repository>/.mj/clones/<session_id>`. The project's
// subdirectory follows from the descriptor, so the record stores no path.
func upgradeLegacyWorktreeToClone(worktree *core.ManagedWorktree, sessionID string) core.ManagedWorktree {
	panic("unported: mj-controller/src/controller/worktree.rs upgrade_legacy_worktree_to_clone")
}

// Resume a legacy `ManagedCheckoutKind::Worktree` archive into a fresh
// independent managed clone:
//  1. Clone `metadata.origin` (or `source_repository` when `origin` is empty).
//  2. If `base_commit` is missing from that clone, fetch it once from
//     `source_repository` on the original target.
//  3. Apply the archived legacy delta and check out the saved commit on the
//     saved branch name, or as a detached HEAD (with a notice) on collision.
func restoreLegacyWorktreeAsManagedClone(executor core.CommandExecutor, checkout *core.ManagedWorktree, archive string, manifest *core.ArchiveManifest, cancel checkpoint.ArchivePurgeCancel) ([]string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs restore_legacy_worktree_as_managed_clone")
}

func restoreManagedCloneFreshHead(executor core.CommandExecutor, worktree *core.ManagedWorktree) (string, bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs restore_managed_clone_fresh_head")
}

func restoreManagedWorktree(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs restore_managed_worktree")
}

func ensureManagedWorktreeAvailable(executor core.CommandExecutor, worktree *core.ManagedWorktree) error {
	panic("unported: mj-controller/src/controller/worktree.rs ensure_managed_worktree_available")
}

// Check whether the deterministic branch left by this session's earlier
// raw-to-workspace move can be reattached. A branch with this session's id is
// session-owned, but an active checkout elsewhere is still a collision: the
// restore must not make one branch belong to two worktrees.
func retainedManagedWorktreeBranchAvailable(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs retained_managed_worktree_branch_available")
}

// Preserve the ref that a return-to-local restore is about to reset. The
// retained `mj/<session>` branch is the source-recovery point; keeping a
// second ref makes a later commit on that branch recoverable as well.
func preserveRetainedManagedWorktreeBranch(executor core.CommandExecutor, worktree *core.ManagedWorktree) (string, error) {
	panic("unported: mj-controller/src/controller/worktree.rs preserve_retained_managed_worktree_branch")
}

// Whether retiring a managed clone still depends on its launch commit in
// `source_repository`.
//
// Legacy checkpoints resume a clone by re-cloning `source_repository` and
// selecting `base_commit`, so retiring the clone requires that commit to
// remain reachable there. `OriginDelta` checkpoints seed from `origin` and
// carry every other required object in their pack, and permanent destroys or
// rollbacks do not retain a legacy recovery checkpoint, so they do not depend
// on `source_repository`.
type cloneRetirementPrerequisite int

const (
	cloneRetirementPrerequisiteLegacySourceCommit cloneRetirementPrerequisite = iota
	cloneRetirementPrerequisiteNone
)

func cloneRetirementPrerequisiteForCheckpoint(checkpointArg *core.CheckpointMetadata) cloneRetirementPrerequisite {
	panic("unported: mj-controller/src/controller/worktree.rs clone_retirement_prerequisite_for_checkpoint")
}

// Remove a managed worktree's checkout and keep its branch.
//
// A session that moved into a target still checkpoints as a delta against
// `hel/<session>`, so deleting that branch could let the commits those deltas
// depend on be collected. The checkout itself is dirty by design; its dirty
// state has already been carried into the target.
func retireManagedWorktree(authority *checkoutRemoval, executor core.CommandExecutor, worktree *core.ManagedWorktree, prerequisite cloneRetirementPrerequisite) error {
	panic("unported: mj-controller/src/controller/worktree.rs retire_managed_worktree")
}

// Remove the checkout and its own registration without pruning sibling
// worktrees. Returns whether the repository is still there to act on at all.
//
// Every caller has stopped the session's worker first, so once the checkout
// is gone nothing can build in it again, and mbx is told to drop its build
// state for that path.
func removeManagedWorktreeCheckout(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs remove_managed_worktree_checkout")
}

// Nested in `remove_managed_worktree_checkout` in Rust.
const removeManagedWorktreeCheckoutREMOVECLONE = `
owner=$(id -u) || exit
find -P "$1" -type d -user "$owner" ! -perm -0200 -exec chmod -- u+w {} + &&
    exec rm -rf -- "$1"
`

// Canonicalize as much of `path` as exists on disk so missing checkouts under
// symlinked parents (such as `/var` vs `/private/var`) compare equal.
func canonicalizeMissingPath(path string) string {
	panic("unported: mj-controller/src/controller/worktree.rs canonicalize_missing_path")
}

// Remove only the single `<common_dir>/worktrees/<name>` admin directory whose
// `gitdir` points at `worktree.worktree_root/.git`, without running
// repository-wide `git worktree prune`. Keeps locked registrations untouched.
func removeMissingLinkedWorktreeAdmin(executor core.CommandExecutor, worktree *core.ManagedWorktree) error {
	panic("unported: mj-controller/src/controller/worktree.rs remove_missing_linked_worktree_admin")
}

// Nested in `remove_missing_linked_worktree_admin` in Rust.
const removeMissingLinkedWorktreeAdminSCRIPT = `set -eu
src="$1"
target="$2"
common=$(git -C "$src" rev-parse --git-common-dir)
case "$common" in
  /*) ;;
  *) common="$src/$common" ;;
esac
wt_dir="$common/worktrees"
[ -d "$wt_dir" ] || exit 0
norm_path() {
  p="$1"
  suffix=""
  while [ -n "$p" ] && [ "$p" != "/" ] && [ ! -d "$p" ]; do
    base=$(basename "$p")
    suffix="/$base$suffix"
    p=$(dirname "$p")
  done
  if [ -d "$p" ]; then
    p=$(cd "$p" 2>/dev/null && pwd -P) || p="$p"
  fi
  case "$p" in
    /) printf '%s' "${suffix:-/}" ;;
    *) printf '%s%s' "$p" "$suffix" ;;
  esac
}
norm_target=$(norm_path "$target")
for admin in "$wt_dir"/*; do
  [ -d "$admin" ] && [ -f "$admin/gitdir" ] || continue
  IFS= read -r gd < "$admin/gitdir" || [ -n "$gd" ] || continue
  [ -n "$gd" ] || continue
  case "$gd" in
    /*) ;;
    *) gd="$admin/$gd" ;;
  esac
  parent=$(dirname "$gd")
  if [ "$(norm_path "$parent")" = "$norm_target" ]; then
    if [ -e "$admin/locked" ]; then
      printf 'LOCKED\n'
      exit 0
    fi
    rm -rf -- "$admin"
    exit 0
  fi
done
`

// Whether the session branch is contained in a branch that is not a Mjolnir
// session branch, so deleting it loses no commits. `Ok(None)` means the
// source repository is gone and there is nothing to answer about.
//
// This is git's own meaning of "merged": the branch tip is an ancestor of
// another ref. A squash merge or a rebase rewrites the commits, so it does
// not count and the branch is kept.
func managedBranchIsMerged(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs managed_branch_is_merged")
}

func managedWorktreeBranchExists(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	panic("unported: mj-controller/src/controller/worktree.rs managed_worktree_branch_exists")
}

// A ref that proves the session branch's commits live somewhere else: any
// branch outside `refs/heads/mj/`, including a remote-tracking branch, since
// work merged upstream and fetched is merged. A remote's symbolic `HEAD` is
// not a branch of its own and never counts.
func containingRefIsNotASession(reference string) bool {
	panic("unported: mj-controller/src/controller/worktree.rs containing_ref_is_not_a_session")
}

// Remove a managed worktree's checkout, and its branch only when the caller
// asks for that. The branch can hold work the user still wants, so deleting
// it is always an explicit decision; see [`BranchDisposition`].
func cleanupManagedWorktree(authority *checkoutRemoval, executor core.CommandExecutor, worktree *core.ManagedWorktree, branch BranchDisposition) error {
	panic("unported: mj-controller/src/controller/worktree.rs cleanup_managed_worktree")
}

// Retained branch metadata is independent of a reclaimed checkout path.
// Git refuses deleting a branch which a replacement checkout has in use.
func cleanupManagedWorktreeBranch(executor core.CommandExecutor, worktree *core.ManagedWorktree, branch BranchDisposition) error {
	panic("unported: mj-controller/src/controller/worktree.rs cleanup_managed_worktree_branch")
}

func removeEmptyManagedWorktreeDirectories(executor core.CommandExecutor, worktree *core.ManagedWorktree) error {
	panic("unported: mj-controller/src/controller/worktree.rs remove_empty_managed_worktree_directories")
}
