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
	"bytes"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Why a checkpoint could not be exported.
//
//sumtype:decl
type CheckpointExportError interface{ isCheckpointExportError() }

// The checkpoint cannot produce this export, and the caller can act on
// the reason.
type CheckpointExportErrorRefused struct {
	Words l10n.Message
}

// Reading or restoring the checkpoint failed.
type CheckpointExportErrorFailed struct {
	Value error
}

func (CheckpointExportErrorRefused) isCheckpointExportError() {}
func (CheckpointExportErrorFailed) isCheckpointExportError()  {}

// Both variants are `error`s in Go, so a function returns them as the error
// it fails with and a caller finds the variant with errors.As. Rust's enum has
// no Display; a refusal reads as its reason and a failure as its cause.
func (e CheckpointExportErrorRefused) Error() string { return e.Words.English() }
func (e CheckpointExportErrorFailed) Error() string  { return e.Value.Error() }
func (e CheckpointExportErrorFailed) Unwrap() error  { return e.Value }

// Rust: `From::from` for `CheckpointExportError`.
func CheckpointExportErrorFromError(errorArg error) CheckpointExportError {
	return CheckpointExportErrorFailed{Value: errorArg}
}

// Rust: `From::from` for `CheckpointExportError`.
func CheckpointExportErrorFromSessionExportError(errorArg checkpoint.SessionExportError) CheckpointExportError {
	switch errorArg := errorArg.(type) {
	case checkpoint.SessionExportErrorRefused:
		return CheckpointExportErrorRefused{Words: errorArg.Words}
	case checkpoint.SessionExportErrorFailed:
		return CheckpointExportErrorFailed{Value: errorArg.Err}
	}
	panic(fmt.Sprintf("unknown session export error %T", errorArg))
}

// exportFailed is `CheckpointExportError::Failed(error)` as the error a
// function returns.
func exportFailed(err error) error {
	return CheckpointExportErrorFailed{Value: err}
}

// exportRefused is `CheckpointExportError::Refused(reason)` as the error a
// function returns.
func exportRefused(format l10n.Text, args ...any) error {
	return CheckpointExportErrorRefused{Words: l10n.Msg(format, args...)}
}

// sessionExportFailure is the `?` that turns a SessionExportError into a
// CheckpointExportError, or nil when the export succeeded.
func sessionExportFailure(err checkpoint.SessionExportError) error {
	if err == nil {
		return nil
	}
	return CheckpointExportErrorFromSessionExportError(err).(error)
}

// Whether an export must come from the stored checkpoint because the session
// has no checkout to read. A stopped session can keep a locator while its
// cleanup is deferred; its checkpoint is still the only copy of its work.
func ExportReadsCheckpoint(record *core.SessionRecord) bool {
	return record.Target == nil || record.State == core.SessionStateStopped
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

// Close removes the scratch directory, as Rust drops its `TempDir`. The owner
// of a checkout calls it once it is done with the checkout.
func (s *ScratchCheckout) Close() error {
	if s.directory == "" {
		return nil
	}
	return os.RemoveAll(s.directory)
}

// discard is Close for an owner that cannot return its error. Nothing sweeps
// the system temporary directory, so a checkout left behind is logged.
func (s *ScratchCheckout) discard() {
	if err := s.Close(); err != nil {
		slog.Warn("could not remove a scratch export checkout; it stays on disk", "path", s.directory, "error", err.Error())
	}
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
	prepared, err := verifyCheckpoint(record, executor)
	if err != nil {
		return ScratchCheckout{}, err
	}
	return materializeVerified(record, executor, &prepared)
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
	sessionID := record.ID
	stored := record.Checkpoint
	if stored == nil {
		return verifiedCheckpoint{}, exportRefused("session %s has no checkpoint to export from", sessionID)
	}
	if info, err := os.Stat(stored.ArchivePath); err != nil || !info.Mode().IsRegular() {
		return verifiedCheckpoint{}, exportRefused("the checkpoint archive for session %s is missing", sessionID)
	}
	cancel := checkpoint.ArchivePurgeCancel(executor.CancellationRequested)
	verified, err := verifyResumeCheckpointUnless(sessionID, stored, cancel)
	if err != nil {
		return verifiedCheckpoint{}, exportFailed(err)
	}
	primary, err := primaryRepository(&verified.Manifest)
	if err != nil {
		return verifiedCheckpoint{}, err
	}
	if primary.Metadata.PlainDirectory {
		return verifiedCheckpoint{}, exportRefused("this session's project is a directory without a committed Git checkout, so its checkpoint holds no Git work to export")
	}
	return verifiedCheckpoint{verified: verified, primary: *primary, cancel: cancel}, nil
}

// scratchGitExecutor runs every Git command of a scratch checkout with
// core.autocrlf=false. The checkpoint carries each file the session changed
// as its bytes on disk (raw_worktree.go in checkpoint), and the scratch
// checkout stands in for the session's own, so it must hold and read those
// bytes. This host's core.autocrlf, true by default in Git for Windows and
// input by choice elsewhere, would read a restored CRLF file as LF, so the
// patch lost the line endings the session wrote. The repository's own
// attributes still apply, as they do in the session's checkout.
type scratchGitExecutor struct {
	core.CommandExecutor
}

func scratchGitCommand(command *core.CommandSpec) *core.CommandSpec {
	if command.Program != "git" {
		return command
	}
	unconverted := *command
	unconverted.Args = append([]string{"-c", "core.autocrlf=false"}, command.Args...)
	return &unconverted
}

func (e scratchGitExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.CommandExecutor.Execute(scratchGitCommand(command))
}

func (e scratchGitExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.CommandExecutor.ExecuteCleanup(scratchGitCommand(command))
}

func (e scratchGitExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, timeout time.Duration) (core.CommandOutput, error) {
	return e.CommandExecutor.ExecuteCleanupWithTimeout(scratchGitCommand(command), timeout)
}

func (e scratchGitExecutor) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	return core.ExecuteCommandToFile(e.CommandExecutor, scratchGitCommand(command), output)
}

func materializeVerified(record *core.SessionRecord, executor core.CommandExecutor, checkpointArg *verifiedCheckpoint) (ScratchCheckout, error) {
	executor = scratchGitExecutor{executor}
	verified := &checkpointArg.verified
	primary := &checkpointArg.primary
	originDelta := primary.Metadata.OriginDelta
	switch {
	case originDelta != nil && originDelta.HistoryCutoff:
		return ScratchCheckout{}, exportRefused("this session's checkpoint covers a history-cutoff checkout, which cannot be rebuilt outside its workspace without fetching later history; resume the session and export from there")
	case originDelta != nil && originDelta.OriginURL == nil:
		return ScratchCheckout{}, exportRefused("this session's checkpoint has no Git origin to rebuild its work from: the raw checkout stayed in place on its original target, so resume the session there and export from it")
	case originDelta == nil && len(verified.Manifest.Repositories) != 1:
		return ScratchCheckout{}, exportRefused("this older checkpoint holds several repositories and cannot be rebuilt for export; resume the session and export from there")
	}
	// Restore reads one repository, so give it a manifest that names only the
	// primary. The payload list stays whole; the restore looks payloads up by
	// path and role.
	manifest := verified.Manifest
	manifest.Repositories = []core.RepositoryManifest{*primary}

	directory, err := os.MkdirTemp("", "mj-export-")
	if err != nil {
		return ScratchCheckout{}, exportFailed(fmt.Errorf("create the scratch checkout directory: %w", err))
	}
	kept := false
	defer func() {
		if !kept {
			_ = os.RemoveAll(directory)
		}
	}()
	topLevel := filepath.Join(directory, "checkout")
	worktree := scratchWorktree(record, directory, topLevel, &primary.Metadata)
	var restoreErr error
	if originDelta != nil {
		outcome, err := restoreManagedCloneOriginDelta(executor, &worktree, verified.ArchivePath, &manifest)
		switch {
		case err != nil:
			restoreErr = err
		default:
			if _, restored := outcome.(managedCloneRestoreOutcomeRestoredLocally); !restored {
				restoreErr = errors.New("the scratch checkout was seeded for a remote restore")
			}
		}
	} else {
		_, restoreErr = restoreLegacyWorktreeAsManagedClone(executor, &worktree, verified.ArchivePath, &manifest, checkpointArg.cancel)
	}
	if restoreErr != nil {
		return ScratchCheckout{}, exportFailed(fmt.Errorf("rebuild the session's checkout from its checkpoint on this host; if its origin or source repository is not reachable from here, resume the session and export from there: %w", restoreErr))
	}
	var recordedBase *string
	if record.ManagedWorktree != nil && record.ManagedWorktree.BaseCommit != nil {
		base := *record.ManagedWorktree.BaseCommit
		recordedBase = &base
	}
	kept = true
	return ScratchCheckout{
		directory:    directory,
		TopLevel:     topLevel,
		Metadata:     primary.Metadata,
		RecordedBase: recordedBase,
	}, nil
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
	scratch, err := MaterializeScratchCheckout(record, executor)
	if err != nil {
		return CheckpointPatch{}, err
	}
	defer scratch.discard()
	patch, err := patchFromScratch(&scratch, executor)
	if err != nil {
		return CheckpointPatch{}, exportFailed(err)
	}
	return patch, nil
}

// The launch bases a scratch checkout offers, best first: the one the session
// record names, then the one the checkpoint recorded.
func baseCandidates(scratch *ScratchCheckout) iter.Seq[string] {
	return func(yield func(string) bool) {
		if scratch.RecordedBase != nil && !yield(*scratch.RecordedBase) {
			return
		}
		if scratch.Metadata.BaseCommit != "" {
			yield(scratch.Metadata.BaseCommit)
		}
	}
}

func patchFromScratch(scratch *ScratchCheckout, executor core.CommandExecutor) (CheckpointPatch, error) {
	git := executorGitLocal(scratchGitExecutor{executor})
	var unavailable *string
	for base := range baseCandidates(scratch) {
		available, err := checkpoint.ManagedBaseIsAvailable(&git, scratch.TopLevel, base)
		if err != nil {
			return CheckpointPatch{}, err
		}
		if available {
			candidate := base
			patch, exportErr := checkpoint.SessionDiffPatchBytes(&git, scratch.TopLevel, &candidate, nil)
			if exportErr != nil {
				return CheckpointPatch{}, errors.New(exportErr.Error())
			}
			return CheckpointPatch{Bytes: patch, Notice: nil}, nil
		}
		if unavailable == nil {
			missing := base
			unavailable = &missing
		}
	}
	head, err := checkpoint.HeadCommit(&git, scratch.TopLevel)
	if err != nil {
		return CheckpointPatch{}, err
	}
	patch, exportErr := checkpoint.SessionDiffPatchBytes(&git, scratch.TopLevel, &head, nil)
	if exportErr != nil {
		return CheckpointPatch{}, errors.New(exportErr.Error())
	}
	reason := "this checkpoint records no launch base"
	if unavailable != nil {
		reason = fmt.Sprintf("the session's launch base %s is not in the restored repository", *unavailable)
	}
	savedHead := scratch.Metadata.HeadCommit
	if savedHead == "" {
		savedHead = "HEAD"
	}
	notice := fmt.Sprintf("%s, so the patch holds the uncommitted tracked changes relative to saved HEAD %s; unpushed commits are in `mj export --kind bundle`, and commits already pushed are on origin", reason, savedHead)
	return CheckpointPatch{Bytes: patch, Notice: &notice}, nil
}

// A session's committed history as a native Git bundle.
type CheckpointBundle struct {
	// The id of the repository the bundle holds.
	Repository string
	Bytes      []byte
}

const noCommitsRefusal l10n.Text = "no commits beyond the session base; use `mj export --kind patch` for uncommitted edits"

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
	stored, err := verifyCheckpoint(record, executor)
	if err != nil {
		return CheckpointBundle{}, err
	}
	if stored.primary.Metadata.OriginDelta == nil {
		return storedBundle(&stored, executor)
	}
	scratch, err := materializeVerified(record, executor, &stored)
	if err != nil {
		return CheckpointBundle{}, err
	}
	defer scratch.discard()
	// The refs the session saved, in the name order of Rust's BTreeMap. An
	// empty selection is still a selection: it bundles nothing but HEAD.
	selectedRefs := []string{}
	if delta := scratch.Metadata.OriginDelta; delta != nil {
		for _, name := range slices.Sorted(maps.Keys(delta.Refs)) {
			if strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/") {
				selectedRefs = append(selectedRefs, name)
			}
		}
	}
	git := executorGitLocal(scratchGitExecutor{executor})
	var base *string
	for candidate := range baseCandidates(&scratch) {
		available, err := checkpoint.ManagedBaseIsAvailable(&git, scratch.TopLevel, candidate)
		if err != nil {
			return CheckpointBundle{}, exportFailed(err)
		}
		if available {
			chosen := candidate
			base = &chosen
			break
		}
	}
	data, exportErr := checkpoint.SessionBundleBytes(&git, scratch.TopLevel, base, nil, base == nil, selectedRefs)
	if exportErr != nil {
		return CheckpointBundle{}, sessionExportFailure(exportErr)
	}
	return CheckpointBundle{Repository: scratch.Metadata.ID, Bytes: data}, nil
}

// The committed bundle an older checkpoint stored for its primary repository.
func storedBundle(checkpointArg *verifiedCheckpoint, executor core.CommandExecutor) (CheckpointBundle, error) {
	primary := &checkpointArg.primary
	refusal := func() error { return exportRefused(noCommitsRefusal) }
	if primary.CommittedBundlePath == "" {
		return CheckpointBundle{}, refusal()
	}
	role := core.PayloadRole{Kind: core.PayloadRoleGitBundle, RepositoryID: primary.Metadata.ID}
	var descriptor *core.PayloadDescriptor
	for index := range checkpointArg.verified.Manifest.Payloads {
		payload := &checkpointArg.verified.Manifest.Payloads[index]
		if payload.Path == primary.CommittedBundlePath && payload.Role == role {
			descriptor = payload
			break
		}
	}
	if descriptor == nil {
		return CheckpointBundle{}, exportFailed(errors.New("the checkpoint's committed bundle payload is missing"))
	}
	reader, err := checkpoint.CheckpointPayloadReaderOpen(checkpointArg.verified.ArchivePath)
	if err != nil {
		return CheckpointBundle{}, exportFailed(err)
	}
	defer reader.Close() //nolint:errcheck // read-only handle
	var data bytes.Buffer
	if err := reader.CopyPayloadUnless(descriptor, &data, executor.CancellationRequested); err != nil {
		return CheckpointBundle{}, exportFailed(fmt.Errorf("read the checkpoint's committed bundle: %w", err))
	}
	if data.Len() == 0 {
		return CheckpointBundle{}, refusal()
	}
	return CheckpointBundle{Repository: primary.Metadata.ID, Bytes: data.Bytes()}, nil
}

func primaryRepository(manifest *core.ArchiveManifest) (*core.RepositoryManifest, error) {
	for index := range manifest.Repositories {
		if manifest.Repositories[index].Metadata.ID == manifest.Bundle.PrimaryRepository {
			return &manifest.Repositories[index], nil
		}
	}
	return nil, exportFailed(fmt.Errorf("the checkpoint has no repository %s", core.RustDebugString(manifest.Bundle.PrimaryRepository)))
}

// The checkout record the resume code restores into, placed in the scratch
// directory on this host. The session's own source repository seeds it only
// when that repository is on this host; a path on another machine names
// nothing here, so it is replaced by one that does not exist and the origin
// seeds the checkout.
func scratchWorktree(record *core.SessionRecord, directory string, topLevel string, metadata *core.RepositoryMetadata) core.ManagedWorktree {
	var recorded *core.ManagedWorktree
	if record.ManagedWorktree != nil {
		if _, local := record.ManagedWorktree.Target.(core.ManagedWorktreeTargetLocal); local {
			recorded = record.ManagedWorktree
		}
	}
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: "",
		SourceRepository:       filepath.Join(directory, "no-local-source"),
		WorktreeRoot:           topLevel,
		Branch:                 "",
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	if recorded != nil {
		worktree.SourceProjectDirectory = recorded.SourceProjectDirectory
		worktree.SourceRepository = recorded.SourceRepository
	}
	if metadata.Branch != nil {
		worktree.Branch = *metadata.Branch
	}
	if record.ManagedWorktree != nil && record.ManagedWorktree.BaseCommit != nil {
		base := *record.ManagedWorktree.BaseCommit
		worktree.BaseCommit = &base
	}
	return worktree
}
