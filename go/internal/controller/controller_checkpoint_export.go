// Port of mj-controller/src/controller/checkpoint/export.rs.

// Export a stopped session's Git work from its checkpoint.
//
// A stopped session has no checkout to read. The checkpoint holds its work as
// a delta against `origin` (or, for older archives, as a bundle and patches),
// so the work is rebuilt in a scratch checkout on the daemon's host with the
// same seeding and restore code a resume uses, and read from there with the
// same Git commands a live export runs. The scratch checkout is a directory
// that disappears with its [`ScratchCheckout`]. Every kind of export of a
// stopped session starts from that one scratch checkout.

package controller

import (
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Why a checkpoint could not be exported.
type CheckpointExportError interface{ isCheckpointExportError() }

// The checkpoint cannot produce this export, and the caller can act on
// the reason.
type CheckpointExportErrorRefused struct {
	Value string
}

// Reading or restoring the checkpoint failed.
type CheckpointExportErrorFailed struct {
	Value error
}

func (CheckpointExportErrorRefused) isCheckpointExportError() {}
func (CheckpointExportErrorFailed) isCheckpointExportError()  {}

// Rust: `From::from` for `CheckpointExportError`.
func CheckpointExportErrorFromError(errorArg error) CheckpointExportError {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs CheckpointExportError::from")
}

// Rust: `From::from` for `CheckpointExportError`.
func CheckpointExportErrorFromSessionExportError(errorArg checkpoint.SessionExportError) CheckpointExportError {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs CheckpointExportError::from")
}

// Whether an export must come from the stored checkpoint because the session
// has no checkout to read. A stopped session can keep a locator while its
// cleanup is deferred; its checkpoint is still the only copy of its work.
func ExportReadsCheckpoint(record *core.SessionRecord) bool {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs export_reads_checkpoint")
}

// A session's primary repository rebuilt from its checkpoint in a temporary
// non-bare checkout. The directory is removed when this is dropped.
type ScratchCheckout struct {
	directory string
	// The top level of the restored checkout. Whole-checkout exports run
	// here: the subdirectory the session worked in is not restored when it
	// held nothing Git tracks.
	TopLevel string
	Metadata core.RepositoryMetadata
	// The launch base the session record names, when it names one.
	RecordedBase *string
}

// Verify the session's stored checkpoint and restore its primary repository
// into a scratch checkout.
//
// Seeding is the resume's: the session's own source repository when it is on
// this host and uses the same object format, otherwise a clone of the origin
// the checkpoint names. A checkpoint that cannot be rebuilt here is refused,
// and the refusal says how to get the work another way.
//
// Every phase stops when the executor reports cancellation: archive
// verification, pack spooling and each Git command run through it. The
// executor is cloned into the archive reader's cancellation probe.
func MaterializeScratchCheckout(record *core.SessionRecord, executor core.CommandExecutor) (ScratchCheckout, error) {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs materialize_scratch_checkout")
}

// A stored checkpoint whose archive has been read and checked, with its
// primary repository.
type verifiedCheckpoint struct {
	verified verifiedResumeArchive
	primary  core.RepositoryManifest
	// Stops archive reads when the export is cancelled.
	cancel checkpoint.ArchivePurgeCancel
}

func verifyCheckpoint(record *core.SessionRecord, executor core.CommandExecutor) (verifiedCheckpoint, error) {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs verify_checkpoint")
}

func materializeVerified(record *core.SessionRecord, executor core.CommandExecutor, checkpointArg *verifiedCheckpoint) (ScratchCheckout, error) {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs materialize_verified")
}

// A patch of the session's tracked work and what it is relative to.
//
// Rust derives: Debug, Clone, Default
type CheckpointPatch struct {
	Bytes []byte
	// Set when the patch is not relative to the session's launch base.
	Notice *string
}

// The patch a live export would produce, rebuilt from the stored checkpoint.
//
// The base is the one the live export compares against: the base the session
// record names, else the base the checkpoint recorded. A checkpoint that
// recorded neither is compared with its saved `HEAD`, and the notice says so
// because commits the session made are then not in the patch.
func ExportCheckpointPatch(record *core.SessionRecord, executor core.CommandExecutor) (CheckpointPatch, error) {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs checkpoint_patch")
}

// The launch bases a scratch checkout offers, best first: the one the session
// record names, then the one the checkpoint recorded.
func baseCandidates(scratch *ScratchCheckout) iter.Seq[string] {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs base_candidates")
}

func patchFromScratch(scratch *ScratchCheckout, executor core.CommandExecutor) (CheckpointPatch, error) {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs patch_from_scratch")
}

// A session's committed history as a native Git bundle.
type CheckpointBundle struct {
	// The id of the repository the bundle holds.
	Repository string
	Bytes      []byte
}

const noCommitsRefusal = "no commits beyond the session base; use `mj export --kind patch` for uncommitted edits"

// The bundle a live export would produce, from the stored checkpoint.
//
// An older checkpoint carries its committed bundle, which is read as it is:
// that needs neither `origin` nor a checkout, and works for a checkpoint of
// several repositories. A newer one holds only a delta against `origin`, so
// its work is rebuilt in a scratch checkout. The base is chosen as the
// patch's is; a checkpoint with no usable launch base bundles what `origin`
// does not have. Only the branches and tags the session saved are bundled,
// not what the seed repository has gained since. A session with no commits
// beyond that base is refused, pointing at the patch export for its edits.
func ExportCheckpointBundle(record *core.SessionRecord, executor core.CommandExecutor) (CheckpointBundle, error) {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs checkpoint_bundle")
}

// The committed bundle an older checkpoint stored for its primary repository.
func storedBundle(checkpointArg *verifiedCheckpoint, executor core.CommandExecutor) (CheckpointBundle, error) {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs stored_bundle")
}

func primaryRepository(manifest *core.ArchiveManifest) (*core.RepositoryManifest, error) {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs primary_repository")
}

// The checkout record the resume code restores into, placed in the scratch
// directory on this host. The session's own source repository seeds it only
// when that repository is on this host; a path on another machine names
// nothing here, so it is replaced by one that does not exist and the origin
// seeds the checkout.
func scratchWorktree(record *core.SessionRecord, directory string, topLevel string, metadata *core.RepositoryMetadata) core.ManagedWorktree {
	panic("unported: mj-controller/src/controller/checkpoint/export.rs scratch_worktree")
}
