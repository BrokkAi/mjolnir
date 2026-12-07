// Port of mj-server/src/server/api/terminal_operations/imports.rs.

package server

import (
	"context"
	"io"
	"os"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	panic("unported: mj-server/src/server/api/terminal_operations/imports.rs prepare")
}

// register commits the prepared import to the store.
func (p *preparedImport) register() error {
	panic("unported: mj-server/src/server/api/terminal_operations/imports.rs PreparedImport::register")
}

// cancelImportPreparation is the flag the preparation goroutine polls; setting
// it (Rust's Drop of `CancelImportPreparation`) stops verification and staging.
type cancelImportPreparation struct{ flag *atomic.Bool }

// Close is Rust's Drop: it sets the flag.
func (c cancelImportPreparation) Close() {
	panic("unported: mj-server/src/server/api/terminal_operations/imports.rs CancelImportPreparation::drop")
}
