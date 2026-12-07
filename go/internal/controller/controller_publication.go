// Port of mj-controller/src/controller/publication.rs.

// Publication evidence for a verified clone checkpoint.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The assessors below read the legacy capture fields, which an OriginDelta
// archive leaves empty. Judging one by them could call unpushed edits or
// stashes published and let archival delete their only copy.
func requireLegacyCapture(manifest *core.ArchiveManifest) error {
	panic("unported: mj-controller/src/controller/publication.rs require_legacy_capture")
}

func RefreshStoppedClonePublicationForWorktree(session *core.SessionRecord, checkout *core.ManagedWorktree) (core.PublicationAssessment, bool) {
	panic("unported: mj-controller/src/controller/publication.rs refresh_stopped_clone_publication_for_worktree")
}

func refreshStoppedClonePublicationInner(checkout *core.ManagedWorktree, checkpointArg *core.CheckpointMetadata, result *core.PublicationAssessment) error {
	panic("unported: mj-controller/src/controller/publication.rs refresh_stopped_clone_publication_inner")
}

func checkpointHasFileChanges(manifest *core.ArchiveManifest, repository *core.RepositoryManifest) bool {
	panic("unported: mj-controller/src/controller/publication.rs checkpoint_has_file_changes")
}
