// Port of mj-controller/src/controller/checkpoint/layout.rs.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Whether a bare session's project is a plain folder rather than a Git
// checkout, as recorded when the project was accepted.
func isPlainProjectDirectory(session *core.SessionRecord) bool {
	panic("unported: mj-controller/src/controller/checkpoint/layout.rs is_plain_project_directory")
}

func applyCutoffPolicy(repositories []checkpoint.CheckpointRepositorySpec, session *core.SessionRecord, owner *core.SessionRecord) error {
	panic("unported: mj-controller/src/controller/checkpoint/layout.rs apply_cutoff_policy")
}

func (c *Controller) LiveSyncInputs(sessionID string, executor core.CommandExecutor, repositories *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
	panic("unported: mj-controller/src/controller/checkpoint/layout.rs Controller::live_sync_inputs")
}

// Resolve live sync inputs using the same target layout as suspend.
func (c *Controller) LiveSyncRepositories(sessionID string, executor core.CommandExecutor) ([]core.SyncRepository, error) {
	panic("unported: mj-controller/src/controller/checkpoint/layout.rs Controller::live_sync_repositories")
}

// Select reports attached to this exact environment, including reports
// left by borrowers stopped before the checkpoint.
func (c *Controller) checkpointReportDirectories(sessionID string) ([]string, error) {
	panic("unported: mj-controller/src/controller/checkpoint/layout.rs Controller::checkpoint_report_directories")
}

// Where a session's repositories live on its target, and what each one
// contributes to an export.
//
// A checkpoint and a diff, a file read or a branch push all need the same
// answers - which target, which directory, which repository is the
// primary - so they are derived once here rather than restated wherever a
// caller reaches the target.
func (c *Controller) SessionExportLayout(sessionID string, executor core.CommandExecutor) (SessionExportLayout, error) {
	panic("unported: mj-controller/src/controller/checkpoint/layout.rs Controller::session_export_layout")
}
