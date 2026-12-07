// Port of mj-controller/src/controller/checkpoint/mirror_source.rs.

// Shared preparation of a published mirror for archive consumers.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type preparedMirrorArchive struct {
	Archive             checkpoint.TransientArchive
	Mailbox             core.CanonicalMailbox
	WorkerFieldsOrdinal uint64
	Frontier            uint64
}

func (c *Controller) mirrorRepositoryTemplates(session *core.SessionRecord, manifest *checkpoint.Manifest, missing []string) (string, []core.RepositoryMetadata, error) {
	panic("unported: mj-controller/src/controller/checkpoint/mirror_source.rs Controller::mirror_repository_templates")
}

func (c *Controller) prepareMirrorArchive(record *core.SessionRecord, selection *restoreSelection, convertingRaw bool, conversionSource *core.NetworkGitSource, syncExclusion *core.ProjectMemorySyncGuard) (preparedMirrorArchive, error) {
	panic("unported: mj-controller/src/controller/checkpoint/mirror_source.rs Controller::prepare_mirror_archive")
}

func (c *Controller) mirrorRepairArchiveSelected(record *core.SessionRecord, generation *selectedMirror, repositoryOnly bool, selection *restoreSelection) (checkpoint.TransientArchive, error) {
	panic("unported: mj-controller/src/controller/checkpoint/mirror_source.rs Controller::mirror_repair_archive_selected")
}

// Select the stored source while publication is excluded and stage a mirror
// as the existing archive format. The returned archive owns its temp files.
func (c *Controller) CheckpointForExport(record *core.SessionRecord, syncExclusion *core.ProjectMemorySyncGuard) (core.SessionRecord, *checkpoint.TransientArchive, error) {
	panic("unported: mj-controller/src/controller/checkpoint/mirror_source.rs Controller::checkpoint_for_export")
}
