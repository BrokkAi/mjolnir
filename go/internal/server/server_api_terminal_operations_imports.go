// Port of mj-server/src/server/api/terminal_operations/imports.rs.

package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	mjtranscript "github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// preparedImport is a session bundle read from the request body, verified and
// staged, ready to register.
type preparedImport struct {
	session      *core.SessionRecord
	bundle       *client.ImportedBundle
	materialized core.MaterializedSession
	// staged is the temporary file holding the bundle's payload.
	staged *os.File
}

// prepareImport reads the body, verifies it and stages its payload. The
// preparation owns its files until verification and staging stop (see
// cancelImportPreparation).
func prepareImport(ctx context.Context, body io.Reader) (*preparedImport, error) {
	reader := &importBodyReader{ctx: ctx, body: body}
	var headerLength [4]byte
	if _, err := io.ReadFull(reader, headerLength[:]); err != nil {
		return nil, ApiFailureBadRequestf("read import header length: %s", ioErrorText(err))
	}
	length := binary.BigEndian.Uint32(headerLength[:])
	if uint64(length) > client.MaxFrameBytes {
		return nil, ApiFailureBadRequestf("import header exceeds the daemon frame limit")
	}
	header := make([]byte, length)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, ApiFailureBadRequestf("read import header: %s", ioErrorText(err))
	}
	var metadata client.ImportSessionMetadata
	err := core.SerdeJSONValueError(header)
	if err == nil {
		err = metadata.UnmarshalJSON(header)
	}
	if err != nil {
		return nil, ApiFailureBadRequestf("decode import header: %v", err)
	}
	session, bundle := metadata.Session, metadata.Bundle
	if session.ID == "" {
		return nil, ApiFailureBadRequestf("invalid imported session id")
	}
	for _, character := range session.ID {
		if !('a' <= character && character <= 'z' || 'A' <= character && character <= 'Z' || '0' <= character && character <= '9' || character == '-') {
			return nil, ApiFailureBadRequestf("invalid imported session id")
		}
	}

	layout := core.CurrentDataLayout()
	if err := core.CreateOwnerOnlyDirectory(layout.UploadsDir()); err != nil {
		return nil, fmt.Errorf("create import upload directory: %w", err)
	}
	uploaded, err := core.CreateOwnerOnlyTemp(layout.UploadsDir(), ".tmp")
	if err != nil {
		return nil, fmt.Errorf("create import upload: %w", err)
	}
	// The uploaded copy is only the input of the verification: it goes away
	// whatever the outcome, as a dropped NamedTempFile does.
	defer core.RemoveLeftover(uploaded.Name(), core.LeftoverScratch)
	if _, err := io.Copy(uploaded, reader); err != nil {
		uploaded.Close() //nolint:errcheck // already failing; the earlier error is reported
		return nil, fmt.Errorf("stream import upload: %w", err)
	}
	if err := uploaded.Close(); err != nil {
		return nil, fmt.Errorf("flush import upload: %w", err)
	}

	// The preparation owns its files until verification and staging stop; the
	// request ending (Rust: the future being dropped) stops them.
	stopped := &atomic.Bool{}
	cancel := cancelImportPreparation{flag: stopped}
	defer cancel.Close()
	stopOnCancel := context.AfterFunc(ctx, cancel.Close)
	defer stopOnCancel()

	verified, err := checkpoint.VerifyArchiveStreamingCancellable(uploaded.Name(), stopped)
	if err != nil {
		return nil, err
	}
	if session.Checkpoint == nil {
		return nil, errors.New("imported session has no checkpoint")
	}
	if verified.ArchiveSha256 != session.Checkpoint.Sha256 {
		return nil, errors.New("import archive digest mismatch")
	}
	materialized, err := mjtranscript.MaterializedSessionFromCanonical(session.ID, &verified.CanonicalSession)
	if err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(layout.SessionsDir()); err != nil {
		return nil, fmt.Errorf("create session archive directory: %w", err)
	}
	staged, err := core.CreateOwnerOnlyTemp(layout.SessionsDir(), ".tmp")
	if err != nil {
		return nil, fmt.Errorf("create staged import archive: %w", err)
	}
	fail := func(err error) (*preparedImport, error) {
		staged.Close() //nolint:errcheck // already failing; the earlier error is reported
		core.RemoveLeftover(staged.Name(), core.LeftoverScratch)
		return nil, err
	}
	input, err := os.Open(uploaded.Name())
	if err != nil {
		return fail(err)
	}
	defer input.Close() //nolint:errcheck // read-only handle
	buffer := make([]byte, 64*1024)
	for {
		if stopped.Load() {
			return fail(errors.New("import preparation cancelled"))
		}
		count, readErr := input.Read(buffer)
		if count > 0 {
			if _, err := staged.Write(buffer[:count]); err != nil {
				return fail(err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fail(readErr)
		}
	}
	if err := staged.Sync(); err != nil {
		return fail(fmt.Errorf("sync imported archive: %w", err))
	}
	return &preparedImport{session: &session, bundle: bundle, materialized: materialized, staged: staged}, nil
}

// discard removes the staged archive of an import that was never registered
// (Rust drops the NamedTempFile). It does nothing once register has run.
func (p *preparedImport) discard() {
	if p.staged == nil {
		return
	}
	p.staged.Close() //nolint:errcheck // discarded import: the staged file is removed next
	core.RemoveLeftover(p.staged.Name(), core.LeftoverScratch)
	p.staged = nil
}

// importBodyReader reads the import body and stops once the request's
// context ends. It has no Rust counterpart: Rust drops the preparation
// future, which stops its reads.
type importBodyReader struct {
	ctx  context.Context
	body io.Reader
}

func (r *importBodyReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.body == nil {
		return 0, io.EOF
	}
	return r.body.Read(p)
}

// ioErrorText is how Rust's `io::Error` reads for the failures of a body: an
// early end is "unexpected end of file".
func ioErrorText(err error) string {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "unexpected end of file"
	}
	return err.Error()
}

// register commits the prepared import to the store.
func (p *preparedImport) register() error {
	session, bundle, materialized, staged := p.session, p.bundle, p.materialized, p.staged
	// Registering consumes the staged file, whatever the outcome.
	p.staged = nil
	if session.Checkpoint == nil {
		staged.Close() //nolint:errcheck // already failing; the earlier error is reported
		core.RemoveLeftover(staged.Name(), core.LeftoverScratch)
		return errors.New("imported session has no checkpoint")
	}
	destination := filepath.Join(core.CurrentDataLayout().SessionsDir(), session.ID+".hel.zip")
	session.Checkpoint.ArchivePath = destination
	// persist_noclobber: the archive appears at its destination only when
	// nothing is there yet.
	linkErr := os.Link(staged.Name(), destination)
	staged.Close() //nolint:errcheck // synced and checked in preparation; closing loses nothing
	core.RemoveLeftover(staged.Name(), core.LeftoverScratch)
	if linkErr != nil {
		return linkErr
	}
	registered := func() error {
		// The session is recorded before the config lock is released.
		// RemoveBundle reads the sessions under the same lock, so it either
		// removes the project before the import checks it, or sees the
		// imported session and refuses. A session in a project directory
		// does not keep its project from removal (BundleUsers), so it needs
		// no check. Lock order is config lock, then the SQLite writer.
		if bundle != nil && bundle.BundleID != session.BundleID {
			return core.RefusalUnusablef("The import names project %s for a session recorded under project %s, so no session was created.",
				core.RustDebugString(bundle.BundleID), core.RustDebugString(session.BundleID))
		}
		if bundle == nil && (session.BundleID == "" || session.ProjectDirectory != nil) {
			return store.SaveImportedSession(session, &materialized)
		}
		fresh, guard, err := core.ConfigLoadLocked()
		if err != nil {
			return err
		}
		defer guard.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		bundleID, want := session.BundleID, (*core.ProjectBundle)(nil)
		if bundle != nil {
			want = &bundle.Bundle
		} else if session.Project != nil {
			want = &session.Project.Bundle
		}
		existing, found := fresh.Bundles[bundleID]
		switch {
		case !found && bundle == nil:
			return core.RefusalPreconditionf(
				"Project %s was removed while the session was being imported, so no session was created.", core.RustDebugString(bundleID))
		case !found:
			if _, _, err := core.ConfigUpdateLocked(guard, func(config *core.Config) (struct{}, error) {
				config.ReplaceBundle(bundleID, *want)
				return struct{}{}, nil
			}); err != nil {
				return err
			}
		case want != nil && !existing.SameRepositoryDefinition(*want):
			// An older client omits cpus/memory; that is not a change.
			// Repository identity decides, and the configured entry (with
			// its sizing) is kept untouched.
			return fmt.Errorf("bundle %s changed during import; retry the import", core.RustDebugString(bundleID))
		}
		return store.SaveImportedSession(session, &materialized)
	}()
	if registered != nil {
		if err := os.Remove(destination); err != nil {
			return fmt.Errorf("remove failed import archive: %w", err)
		}
	}
	return registered
}

// cancelImportPreparation is the flag the preparation goroutine polls; setting
// it (Rust's Drop of `CancelImportPreparation`) stops verification and staging.
type cancelImportPreparation struct{ flag *atomic.Bool }

// Close is Rust's Drop: it sets the flag.
func (c cancelImportPreparation) Close() {
	c.flag.Store(true)
}
