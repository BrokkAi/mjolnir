// Port of the #[cfg(test)] items of mj-controller/src/controller/checkpoint/mirror_source.rs.

package controller

import (
	"encoding/json"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Rust: `Controller::mirror_repair_archive`, a test-only entry the repair
// tests call with a stored generation.
func (c *Controller) mirrorRepairArchive(record *core.SessionRecord, generation *store.SessionMirrorRecord, repositoryOnly bool) (checkpoint.TransientArchive, error) {
	var manifest checkpoint.Manifest
	data, digest, err := generation.ReadManifest()
	if err != nil {
		return checkpoint.TransientArchive{}, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return checkpoint.TransientArchive{}, err
	}
	directory := core.CurrentDataLayout().SessionMirrorBuildDir(record.ID, "")
	verified, err := checkpoint.VerifyPublishedMirror(directory, manifest)
	if err != nil {
		return checkpoint.TransientArchive{}, err
	}
	selected := newSelectedMirror(generation, digest)
	selection := restoreSelection{
		Source:              restoreSourceMirror{value: selected},
		MissingRepositories: nil,
		Failures:            nil,
		Archive:             nil,
		Mirror:              verified,
		MirrorFields:        nil,
	}
	return c.mirrorRepairArchiveSelected(record, &selected, repositoryOnly, &selection)
}
