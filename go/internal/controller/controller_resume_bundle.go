// Port of mj-controller/src/controller/resume.rs (the checkpoint bundle
// probes against a configured source, raw-recovery credentials, and the
// conversion archive).

// The second half of resume.rs begins here: probing that a configured source
// still supplies a checkpoint's base commit, and the archive a converting
// resume provisions from.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func checkpointBundleImportCommand(repository string, bundle string) core.CommandSpec {
	panic("unported: mj-controller/src/controller/resume.rs checkpoint_bundle_import_command")
}

func fetchSourceCommit(executor core.CommandExecutor, repository string, configured *core.ProjectRepository, acceptedSource *core.NetworkGitSource, commit string, githubToken *string) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs fetch_source_commit")
}

func sourceDoesNotHaveCommit(stderr string) bool {
	panic("unported: mj-controller/src/controller/resume.rs source_does_not_have_commit")
}

func checkedPreflightGit(executor core.CommandExecutor, command core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs checked_preflight_git")
}

// Resolve GitHub credentials against the selected origin without touching the
// lost checkout. This context is transient and is never persisted.
func rawRecoveryCredentialState(session *core.SessionRecord, conversion *rawToWorkspaceConversion) (core.StateState, error) {
	panic("unported: mj-controller/src/controller/resume.rs raw_recovery_credential_state")
}

// Verify that a legacy linked-worktree archive's base commit / bundle
// prerequisites are available on its network origin before accepting a
// cross-target (`RawToWorkspace`) resume. If the starting commit exists only
// in `source_repository` on the original target, refuse with the ExecPlan's
// exact guidance.
func ensureLegacyWorktreeCrossTargetBaseOnOrigin(previous *core.SessionRecord, worktree *core.ManagedWorktree, archivePath string, archiveManifest *core.ArchiveManifest, executor core.CommandExecutor, githubToken *string) error {
	panic("unported: mj-controller/src/controller/resume.rs ensure_legacy_worktree_cross_target_base_on_origin")
}

// What the conversation is told when a local session moves into a target.
func conversionNotice(targetID string, checkout string, branch *string, retire *core.ManagedWorktree) string {
	panic("unported: mj-controller/src/controller/resume.rs conversion_notice")
}

// The archive a converting resume provisions and restores from: the previous
// archive's session, conversation, and native state, with the host checkout's
// snapshot as its only repository.
//
// The snapshot carries network provenance, so this archive is what lets the
// destination clone a real remote and later checkpoint like any other
// isolated session.
func conversionCheckpoint(previousArchive string, snapshot checkpoint.RepositorySnapshot, output string) (core.CheckpointMetadata, error) {
	panic("unported: mj-controller/src/controller/resume.rs conversion_checkpoint")
}
