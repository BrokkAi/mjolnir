// Moving a data directory's store to another PostgreSQL server.

package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/pglocal"
)

// MoveTarget is where a store goes.
type MoveTarget struct {
	// URL is how to connect to the server, and empty for Mjolnir's private one.
	URL string
	// Schema is empty for the instance's own.
	Schema string
}

// CopyInUse is a database that has this very store, which a daemon has run
// there. Replacing it could lose what that daemon wrote.
type CopyInUse struct{ Address, Schema string }

func (e CopyInUse) Error() string { return e.Words().English() }

// Words is the refusal for a person, in any language.
func (e CopyInUse) Words() l10n.Message {
	return l10n.Msg("The database %s already has these sessions, and a daemon has used them there, so nothing was changed. "+
		"Choose an empty database, or drop the schema %s there if you do not need that copy.", e.Address, e.Schema)
}

// Move is a store that is complete in two databases: in the one this process
// runs, which is still the store, and in the one it goes to.
type Move struct {
	from *Owned
	to   *Database
	// leadership keeps daemons off the new copy.
	leadership *leadership
	// Address names the new database for a person, without a password.
	Address string
	// Already is whether the target is the database the store is in.
	Already bool
}

// CheckMoveTarget makes sure that the server of target answers and can hold a
// store. It changes nothing.
func CheckMoveTarget(ctx context.Context, target MoveTarget) (err error) {
	schema := target.Schema
	if schema == "" {
		if schema, err = usualSchema(DatabasePath()); err != nil {
			return err
		}
	}
	database, err := OpenDatabase(ctx, PostgresConfig{URL: target.URL, Schema: schema})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, database.Close()) }()
	if _, found, err := database.readRevision(ctx, database.pool); err != nil || found {
		return err
	}
	_, err = database.whatSchemaNeeds(ctx, database.pool)
	return err
}

// NeedsPassword reports whether a server refused to connect without a
// password, or with the one it got.
func NeedsPassword(err error) bool {
	// A client without a password fails before the server can say so.
	return postgresErrorIs(err, "28P01", "28000") || err != nil && strings.Contains(err.Error(), "failed SASL auth")
}

// DatabaseVariable is the environment variable that chooses the store's
// database, empty when the configuration does.
func DatabaseVariable() string {
	switch {
	case serverAddress() != "":
		return databaseURLEnv
	case os.Getenv(DatabaseURLFileVariable) != "":
		return DatabaseURLFileVariable
	}
	return ""
}

// CopyTo copies this store to target. The store stays where it is until
// Finish; a copy that was cut short is never used, and the next one replaces
// it.
func (o *Owned) CopyTo(ctx context.Context, target MoveTarget, progress func(l10n.Message)) (_ *Move, err error) {
	from := o.database
	directory := dataDirFrom(from.location)
	move := &Move{from: o}
	if target.URL == "" && from.private != nil {
		move.Already, move.Address = true, from.address()
		return move, nil
	}
	if move.to, err = openTarget(ctx, from.location, target, progress); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			move.Release()
		}
	}()
	move.Address = move.to.address()
	here, err := from.storedStore(ctx)
	if err != nil {
		return nil, err
	}
	if move.leadership, err = move.to.lead(ctx, nil); err != nil {
		// Two addresses can name one database.
		if same, sameErr := o.isIn(ctx, move.to, here.id); sameErr == nil && same {
			move.Already, err = true, nil
			return move, nil
		}
		return nil, err
	}
	found, err := move.to.storedStore(ctx)
	if err != nil {
		return nil, err
	}
	switch {
	case found == nil || found.id == here.id && found.importing:
	case found.id != here.id:
		return nil, WrongStore{DataDir: directory, Found: found.id}
	default:
		if err := move.to.emptyForCopy(ctx); err != nil {
			return nil, err
		}
	}
	progress(l10n.Msg("Copying the sessions to the PostgreSQL database %s.", move.Address))
	return move, copyStore(ctx, from, move.to, progress)
}

func openTarget(ctx context.Context, location string, target MoveTarget, progress func(l10n.Message)) (_ *Database, err error) {
	config := PostgresConfig{URL: target.URL, Schema: target.Schema}
	var private *pglocal.Server
	if target.URL == "" {
		if private, err = pglocal.Open(ctx, dataDirFrom(location), progress); err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				err = errors.Join(err, private.Close())
			}
		}()
		if config.URL, err = private.URL(); err != nil {
			return nil, err
		}
		config.Schema = privateSchema()
	}
	if config.Schema == "" {
		if config.Schema, err = usualSchema(location); err != nil {
			return nil, err
		}
	}
	database, err := OpenDatabase(ctx, config)
	if err != nil {
		return nil, err
	}
	database.location, database.private = location, private
	return database, nil
}

// isIn reports whether database is the one this process runs the store in.
func (o *Owned) isIn(ctx context.Context, database *Database, storeID string) (bool, error) {
	var same bool
	err := database.pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mj_metadata, mj_leases
		WHERE store_id = $1 AND kind = 'store' AND id = 'leader' AND mj_leases.owner = $2 AND epoch = $3)`,
		storeID, leaderName(), o.leadership.epoch).Scan(&same)
	if postgresErrorIs(err, "42P01") {
		return false, nil
	}
	return same, err
}

// emptyForCopy makes the store in the database one that waits for records,
// unless a daemon may have written there what is nowhere else.
func (d *Database) emptyForCopy(ctx context.Context) error {
	if err := d.checkRevision(ctx, d.pool); err != nil {
		// A build that knows more has used it. An older one's is brought
		// forward before the copy.
		var mismatch core.StoreSchemaMismatch
		if !errors.As(err, &mismatch) || mismatch.Found > postgresRevision {
			return err
		}
	}
	// The store left here when it is fenced, and never arrived when nobody
	// has led it.
	var spare bool
	if err := d.pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM store_fence)
		OR NOT EXISTS (SELECT 1 FROM mj_leases WHERE kind = 'store' AND id = 'leader' AND owner <> '')`).Scan(&spare); err != nil {
		return err
	}
	if !spare {
		return CopyInUse{Address: d.address(), Schema: d.schema}
	}
	_, err := d.pool.ExecContext(ctx, "UPDATE mj_metadata SET importing = true, updated_at = now()")
	return err
}

// copyStore fills to, which waits for records, with everything in from.
func copyStore(ctx context.Context, from, to *Database, progress func(l10n.Message)) error {
	instance, _ := core.InstanceName()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := from.writeCopy(ctx, writer)
		_ = writer.CloseWithError(err)
		written <- err
	}()
	copied, err := openCopy(reader)
	if err == nil {
		err = to.load(ctx, copied, instance, nil, func(percent int64) {
			progress(l10n.Msg("Copying the sessions to another PostgreSQL database: %d%%", percent))
		})
	}
	// The writer is told too when the reader stopped first.
	_ = reader.CloseWithError(errCopyStopped)
	if failed := <-written; failed != nil && !errors.Is(failed, errCopyStopped) {
		// What the reader says of it repeats this.
		return fmt.Errorf("read the store: %w", failed)
	}
	return err
}

var errCopyStopped = errors.New("the copy of the store ended")

// Finish makes the new database the store. configure makes it the configured
// one, which is what decides; before it the old database is the store, after
// it the new one, whatever is left undone. What stays behind in the old one
// refuses to start.
func (m *Move) Finish(configure func() error) error {
	if m.Already {
		return configure()
	}
	directory := dataDirFrom(m.from.database.location)
	record := func() error { return m.to.record(context.Background(), directory, nil) }
	// A directory without a configured server uses the private one only if
	// its record says so, and a record that says so is no hindrance to a
	// configured one.
	private := m.to.private != nil
	if private {
		if err := record(); err != nil {
			return err
		}
	}
	if err := configure(); err != nil {
		return err
	}
	if !private {
		if err := record(); err != nil {
			return err
		}
	}
	return m.from.fence(m.Address)
}

// fence makes the database of this store refuse to start: the store is at
// destination now.
func (o *Owned) fence(destination string) error {
	// Not through the registry, which would check the directory's record.
	connection, err := o.database.newWriter()
	if err != nil {
		return err
	}
	defer connection.Close()
	return setStoreFence(connection, &StoreFenceRecord{
		Destination:   destination,
		FencedAt:      time.Now().UTC().Format(time.RFC3339),
		FencedHost:    core.LocalHostName(),
		FencedDataDir: dataDirFrom(o.database.location),
	})
}

// upgradeServer moves the store to a private server of a newer major version
// when this release of Mjolnir has one. Without it the store works as before,
// so a failure is only reported, and err is the end of ctx.
func (o *Owned) upgradeServer(ctx context.Context, progress func(l10n.Message)) (upgraded bool, err error) {
	private := o.database.private
	upgraded, err = private.Upgrade(ctx, progress, func(address string) error {
		to, err := OpenDatabase(ctx, PostgresConfig{URL: address, Schema: o.database.schema})
		if err != nil {
			return err
		}
		return errors.Join(copyStore(ctx, o.database, to, progress), to.Close())
	})
	switch {
	case upgraded:
		if err := o.fence(o.database.address()); err != nil {
			slog.Warn("could not mark the replaced PostgreSQL database as unused", "error", err)
		}
		return true, nil
	case ctx.Err() != nil:
		return false, ctx.Err()
	case err != nil:
		slog.Warn("could not upgrade the private PostgreSQL server; the sessions stay in the older one", "error", err)
		return false, nil
	}
	if err := private.RemoveReplaced(); err != nil {
		slog.Warn("could not remove a replaced PostgreSQL database; the next start tries again", "error", err)
	}
	return false, nil
}

// Release lets go of the new database.
func (m *Move) Release() {
	m.leadership.release()
	if m.to != nil {
		_ = m.to.Close()
	}
}

// address names the database for a person, without a password: the directory
// of a private server, or where another server is and the database there.
func (d *Database) address() string {
	if d.private != nil {
		return core.DataLayoutAt(dataDirFrom(d.location)).Postgres()
	}
	return postgresAddress(d.config) + "/" + d.config.Database
}

// DatabaseStatus is what `mj database status` reports of the store.
type DatabaseStatus struct {
	// Presence is what the data directory has. Without PresenceReady there
	// may be no server to say anything about, and then Version is empty.
	Presence Presence
	// Address names the database without a password, and Setting what chose
	// it: a variable, "[database]", or nothing for the private server.
	Address, Setting string
	Private          bool
	Schema           string
	// Version is the server's.
	Version string
	// Revision is the store's schema revision, 0 when there is no store yet.
	Revision int64
	StoreID  string
	// Bytes is how much the store takes on the server.
	Bytes int64
	// Connections is how many the server has open, for everybody, and
	// MaxConnections how many it allows.
	Connections, MaxConnections int64
	// Leader is the daemon that runs the store, empty when none does.
	Leader string
	Fence  *StoreFenceRecord
}

// ReadDatabaseStatus looks at the store of this process's data directory and
// changes nothing.
func ReadDatabaseStatus(ctx context.Context) (DatabaseStatus, error) {
	location := DatabasePath()
	chosen, err := serverFor(dataDirFrom(location))
	if err != nil {
		return DatabaseStatus{}, err
	}
	presence, err := PresenceHere()
	if err != nil {
		return DatabaseStatus{}, err
	}
	status := DatabaseStatus{Presence: presence, Setting: chosen.setting, Private: chosen.url == ""}
	if status.Private && presence != PresenceReady {
		// Looking would set the server up.
		return status, nil
	}
	database, err := databaseAtReporting(ctx, location, false, nil)
	if err != nil {
		return status, err
	}
	status.Address, status.Schema = database.address(), database.schema
	if err := database.pool.QueryRowContext(ctx, "SHOW server_version").Scan(&status.Version); err != nil {
		return status, fmt.Errorf("ask the PostgreSQL server for its version: %w", err)
	}
	if err := database.pool.QueryRowContext(ctx, `SELECT current_setting('max_connections')::bigint, sum(numbackends)
		FROM pg_stat_database`).Scan(&status.MaxConnections, &status.Connections); err != nil {
		return status, fmt.Errorf("ask the PostgreSQL server for its connections: %w", err)
	}
	record, err := readStoreRecord(dataDirFrom(location))
	if err != nil {
		return status, err
	}
	stored, err := database.storedStore(ctx)
	if err != nil {
		return status, err
	}
	if stored != nil {
		status.StoreID = stored.id
	}
	if err := record.refuseOther(dataDirFrom(location), stored); err != nil {
		return status, err
	}
	state, found, err := database.readRevision(ctx, database.pool)
	if err == nil && !found {
		_, err = database.whatSchemaNeeds(ctx, database.pool)
	}
	if err != nil || !found {
		return status, err
	}
	status.Revision = state.revision
	if status.Bytes, err = database.bytes(ctx); err != nil {
		return status, err
	}
	led, err := database.isLed(ctx)
	if err != nil {
		return status, err
	}
	if led {
		status.Leader = database.recordedLeader(ctx)
	}
	status.Fence, err = readStoreFenceAt(location)
	return status, err
}

// Lines is the status for a person.
func (s DatabaseStatus) Lines() []string {
	var lines []string
	if s.Presence == PresenceOld {
		lines = append(lines, l10n.T("The Mjolnir daemon converts the sessions of an earlier release to PostgreSQL when it starts next."))
	}
	if s.Private && s.Version == "" {
		return append(lines, l10n.T("The Mjolnir daemon sets up a private PostgreSQL server when it first starts."))
	}
	if s.Private {
		lines = append(lines, l10n.F("Mjolnir's own PostgreSQL server in %s", s.Address))
	} else {
		lines = append(lines, l10n.F("PostgreSQL database %s, set by %s", s.Address, s.Setting))
	}
	connections := l10n.F("%d of the server's %d connections are open", s.Connections, s.MaxConnections)
	if s.Revision == 0 {
		return append(lines, l10n.F("PostgreSQL %s; schema %s", s.Version, s.Schema), connections,
			l10n.T("It holds no sessions yet. The Mjolnir daemon prepares it when it starts."))
	}
	lines = append(lines,
		l10n.F("PostgreSQL %s; schema %s; store revision %d; %s",
			s.Version, s.Schema, s.Revision, core.FormatBytes(uint64(s.Bytes))), connections)
	if s.Leader == "" {
		lines = append(lines, l10n.T("No daemon is using it."))
	} else {
		lines = append(lines, l10n.F("Used by the Mjolnir daemon %s.", s.Leader))
	}
	if s.Fence != nil {
		lines = append(lines, l10n.F("The store is fenced. %s", s.Fence.Refusal(core.CurrentDataLayout().Root()).Error()))
	}
	return lines
}

// bytes is how much the store takes on the server.
func (d *Database) bytes(ctx context.Context) (size int64, err error) {
	err = d.pool.QueryRowContext(ctx, `SELECT coalesce(sum(pg_total_relation_size(oid)), 0)::bigint
		FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r'`).Scan(&size)
	if err != nil {
		return 0, fmt.Errorf("ask how large the store is: %w", err)
	}
	return size, nil
}

// isLed reports whether a daemon holds the store now.
func (d *Database) isLed(ctx context.Context) (led bool, err error) {
	err = d.pool.QueryRowContext(ctx, `
		WITH leader AS (SELECT `+leadershipKey+` AS key)
		SELECT EXISTS (SELECT 1 FROM pg_locks, leader
			WHERE locktype = 'advisory' AND granted AND objsubid = 1
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
				AND classid = ((key >> 32) & 4294967295)::oid AND objid = (key & 4294967295)::oid)`, d.schema).Scan(&led)
	if err != nil {
		return false, fmt.Errorf("ask whether a daemon runs the store: %w", err)
	}
	return led, nil
}
