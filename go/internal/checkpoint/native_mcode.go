// Port of mj-checkpoint/src/native/mcode.rs.
//
// Workspace relocation for MiniMax Code's runtime database.

package checkpoint

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// mcodeRelocate records targetCwd as session id's workspace. mcode 0.8.2
// refuses `session/load` when the requested cwd is not the workspace in the
// session's record ("Requested cwd does not match the persisted session
// workspace"), so a restore at a new workspace path rewrites the record's
// columns and the copy inside its JSON. The record's project needs no
// rewrite: mcode moves the session to the project of its new workspace when
// it loads it.
func mcodeRelocate(data []byte, id string, targetCwd string) ([]byte, error) {
	if !utf8.ValidString(targetCwd) {
		return nil, errors.New("MiniMax Code working directory is not UTF-8")
	}
	scratch, err := os.MkdirTemp("", ".tmp*")
	if err != nil {
		return nil, err
	}
	defer core.RemoveAllLeftover(scratch, core.LeftoverScratch)
	path := filepath.Join(scratch, "runtime-state.sqlite")
	if err := os.WriteFile(path, data, 0o666); err != nil {
		return nil, err
	}
	if err := mcodeRelocateFile(path, id, targetCwd); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// mcodeRelocateFile updates the session record of the database at path in
// place and checkpoints the update into the file; the connection is closed
// before it returns, as Rust drops it before reading the file back.
func mcodeRelocateFile(path, id, cwd string) error {
	ctx := context.Background()
	// Foreign keys are enforced, as Rust's bundled SQLite does.
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, "_pragma=foreign_keys(1)"))
	if err != nil {
		return err
	}
	defer db.Close()
	copy, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer copy.Close()
	if _, err := copy.ExecContext(ctx,
		`UPDATE local_runtime_sessions
             SET workspace_dir = ?1, project_workspace_dir = ?1,
                 record_json = json_replace(record_json, '$.workspaceDir', ?1)
             WHERE session_id = ?2`, cwd, id); err != nil {
		return err
	}
	if _, err := copy.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return err
	}
	if err := copy.Close(); err != nil {
		return err
	}
	return db.Close()
}
