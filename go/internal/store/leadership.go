// Which daemon a store belongs to.
//
// Any number of daemons can reach a PostgreSQL server, and one of them at a
// time runs a store: it recovers sessions, polls, and serves. That daemon
// holds an advisory lock on a connection of its own, so the server gives the
// store up the moment the daemon's connection ends, however it ended.
//
// The lock says who may start. It cannot stop a daemon that lost its
// connection and has not noticed, so each holder also has a number, its epoch,
// and the server checks it at the start of every write (mj_begin_write). The
// next holder raises the number under the writers' lock; after that, no write
// of the one before it can commit.

package store

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// StoreLedElsewhere is a store that another daemon runs.
type StoreLedElsewhere struct {
	// Holder says which, as that daemon recorded it; empty when it has not.
	Holder string
}

// Words is the refusal for a person, in any language.
func (e StoreLedElsewhere) Words() l10n.Message {
	if e.Holder == "" {
		return l10n.Msg("another Mjolnir daemon is running this store")
	}
	return l10n.Msg("the Mjolnir daemon %s is running this store", e.Holder)
}

func (e StoreLedElsewhere) Error() string { return e.Words().English() }

// leadership is this process's hold on one store.
type leadership struct {
	database *Database
	key      int64
	// epoch is this holder's number, zero until begin.
	epoch int64
	// lost is closed when another daemon has taken the store.
	lost   chan struct{}
	stop   context.CancelFunc
	ended  chan struct{}
	holder *pgx.Conn
}

// leadershipKey is the advisory lock of the store in the schema $1.
const leadershipKey = "hashtextextended('mjolnir daemon ' || $1::text, 0)"

// lead takes the store for this process. When another holds it, waiting is
// told who, and lead waits for it to end; with a nil waiting, lead refuses
// with StoreLedElsewhere.
func (d *Database) lead(ctx context.Context, waiting func(StoreLedElsewhere)) (*leadership, error) {
	l := &leadership{database: d, lost: make(chan struct{})}
	connection, err := l.connect(ctx)
	if err != nil {
		return nil, err
	}
	held, err := l.tryLock(ctx, connection)
	if err == nil && !held {
		elsewhere := StoreLedElsewhere{Holder: d.recordedLeader(ctx)}
		if waiting == nil {
			err = elsewhere
		} else {
			waiting(elsewhere)
			_, err = connection.Exec(ctx, "SELECT pg_advisory_lock($1)", l.key)
		}
	}
	if err != nil {
		closeConnection(connection)
		return nil, err
	}
	l.holder = connection
	return l, nil
}

// connect opens the connection that carries the lock. The server sees a
// closed connection at once, but one whose machine vanished only when the
// network says so, which takes TCP two hours by default. These settings make
// it half a minute, so a replacement daemon does not wait longer than that.
func (l *leadership) connect(ctx context.Context) (*pgx.Conn, error) {
	config := l.database.config.Copy()
	config.RuntimeParams["application_name"] = "mjolnir daemon"
	config.RuntimeParams["tcp_keepalives_idle"] = "15"
	config.RuntimeParams["tcp_keepalives_interval"] = "5"
	config.RuntimeParams["tcp_keepalives_count"] = "3"
	connection, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect to PostgreSQL at %s: %w", postgresAddress(config), err)
	}
	if err := connection.QueryRow(ctx,
		"SELECT "+leadershipKey, l.database.schema).Scan(&l.key); err != nil {
		closeConnection(connection)
		return nil, err
	}
	return connection, nil
}

func (l *leadership) tryLock(ctx context.Context, connection *pgx.Conn) (held bool, err error) {
	if err := connection.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", l.key).Scan(&held); err != nil {
		return false, fmt.Errorf("take the store for this daemon: %w", err)
	}
	return held, nil
}

// closeConnection ends a connection without waiting on a server that may be
// gone: its answer is not needed.
func closeConnection(connection *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = connection.Close(ctx)
}

// begin starts this holder's epoch once the store exists, and watches the
// connection from then on.
func (l *leadership) begin(ctx context.Context) error {
	writer, err := l.database.newWriter()
	if err != nil {
		return err
	}
	defer writer.Close()
	// Begin waits for the writes in progress. The daemon before this one
	// cannot start another: its number is out of date when this commits.
	transaction, err := writer.Begin()
	if err != nil {
		return err
	}
	defer transaction.Rollback() //nolint:errcheck // nothing to undo after Commit
	if err := transaction.QueryRowContext(ctx, `
		INSERT INTO mj_leases AS l (kind, id, owner, epoch, acquired_at, expires_at)
		VALUES ('store', 'leader', $1, 1, now(), 'infinity')
		ON CONFLICT (kind, id) DO UPDATE
			SET owner = excluded.owner, epoch = l.epoch + 1, acquired_at = now()
		RETURNING epoch`, leaderName()).Scan(&l.epoch); err != nil {
		return fmt.Errorf("record which daemon runs the store: %w", err)
	}
	if err := transaction.Commit(); err != nil {
		return err
	}
	l.database.leader = l
	watching, stop := context.WithCancel(context.Background())
	l.stop, l.ended = stop, make(chan struct{})
	go l.watch(watching)
	return nil
}

// leaderName is how a person finds this daemon.
func leaderName() string {
	return fmt.Sprintf("%d on %s", os.Getpid(), core.LocalHostName())
}

// recordedLeader is the daemon that last took the store, empty when unknown.
func (d *Database) recordedLeader(ctx context.Context) string {
	var name string
	if err := d.pool.QueryRowContext(ctx,
		"SELECT owner FROM mj_leases WHERE kind = 'store' AND id = 'leader'").Scan(&name); err != nil {
		return ""
	}
	return name
}

// watch notices when the connection ends, and takes the store again unless
// another daemon has it.
func (l *leadership) watch(ctx context.Context) {
	defer close(l.ended)
	for {
		// Nobody notifies this connection: it waits until it breaks.
		_, err := l.holder.WaitForNotification(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			continue
		}
		slog.Warn("lost the PostgreSQL connection that holds the store; reconnecting", "error", err)
		closeConnection(l.holder)
		if !l.resume(ctx) {
			return
		}
	}
}

// resume takes the lock again after the connection broke. Nothing was written
// meanwhile if the epoch is still this holder's. It reports whether to go on
// watching.
func (l *leadership) resume(ctx context.Context) bool {
	started, wait := time.Now(), 100*time.Millisecond
	for {
		// Nobody but Mjolnir starts its private server again.
		var err error
		if l.database.private != nil {
			err = l.database.private.Ensure(ctx)
		}
		var connection *pgx.Conn
		if err == nil {
			connection, err = l.connect(ctx)
		}
		if err == nil {
			var epoch int64
			var held bool
			// Locked first: the epoch read after it cannot change while the
			// lock is held. Without the lock it may be this process's own
			// broken connection that the server has not given up yet.
			if held, err = l.tryLock(ctx, connection); err == nil {
				err = connection.QueryRow(ctx,
					"SELECT epoch FROM mj_leases WHERE kind = 'store' AND id = 'leader'").Scan(&epoch)
			}
			switch {
			case err == nil && epoch != l.epoch:
				closeConnection(connection)
				slog.Error("another daemon has taken over the store; stopping this one", "daemon", l.database.recordedLeader(ctx))
				close(l.lost)
				return false
			case err == nil && held:
				l.holder = connection
				slog.Info("reconnected the store's PostgreSQL connection", "elapsed", time.Since(started))
				return true
			}
			closeConnection(connection)
		}
		if err != nil && ctx.Err() == nil {
			slog.Debug("the store's PostgreSQL server does not answer yet", "error", err)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		wait = min(2*wait, 5*time.Second)
	}
}

// release gives the store up.
func (l *leadership) release() {
	if l == nil {
		return
	}
	if l.stop != nil {
		l.stop()
		<-l.ended
		l.database.leader = nil
	}
	closeConnection(l.holder)
}

// Owned is the store of a data directory while this process runs it.
type Owned struct {
	database   *Database
	leadership *leadership
	identity   core.InstanceIdentity
}

// TakeStore is TakeStoreAt for this process's own store.
func TakeStore(ctx context.Context, progress func(l10n.Message)) (*Owned, error) {
	return TakeStoreAt(ctx, DatabasePath(), progress)
}

// TakeStoreAt makes this process the one that runs the store at location: it
// waits for a daemon that has it, and then creates, migrates or converts the
// store. progress hears what takes long. With a nil progress, a store that is
// in use or still to be converted is refused instead. The caller holds the
// data directory's controller lock.
func TakeStoreAt(ctx context.Context, location string, progress func(l10n.Message)) (owned *Owned, err error) {
	directory := dataDirFrom(location)
	if err := core.EnsureMayControlStore(directory, "run this store"); err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		return nil, err
	}
	database, err := databaseAtReporting(ctx, location, false, progress)
	if err != nil {
		return nil, err
	}
	var waiting func(StoreLedElsewhere)
	if progress != nil {
		waiting = func(held StoreLedElsewhere) {
			slog.Info("waiting for another daemon to give up the store", "daemon", held.Holder)
			progress(l10n.Msg("Waiting: %s. This one takes over when it stops.", held.Words()))
		}
	}
	leadership, err := database.lead(ctx, waiting)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			leadership.release()
		}
	}()
	// A newer build refuses a fenced store before it migrates it.
	fence, err := readStoreFenceAt(location)
	if err != nil {
		return nil, err
	}
	if fence != nil {
		return nil, fence.Refusal(directory)
	}
	identity, err := database.establish(ctx, directory, progress)
	if err != nil {
		return nil, err
	}
	if err := leadership.begin(ctx); err != nil {
		return nil, err
	}
	owned = &Owned{database: database, leadership: leadership, identity: identity}
	if database.private == nil || progress == nil {
		return owned, nil
	}
	upgraded, err := owned.upgradeServer(ctx, progress)
	if err != nil {
		return nil, err
	}
	if upgraded {
		leadership.release()
		if err := forget(location, database); err != nil {
			slog.Warn("could not stop the replaced PostgreSQL server", "error", err)
		}
		return TakeStoreAt(ctx, location, progress)
	}
	return owned, nil
}

// Identity is what the store's workers are stamped with.
func (o *Owned) Identity() core.InstanceIdentity { return o.identity }

// Lost is closed when another daemon has taken the store from this one, which
// must stop: the server refuses its writes.
func (o *Owned) Lost() <-chan struct{} { return o.leadership.lost }

// Release gives the store up. The writer has stopped before.
func (o *Owned) Release() { o.leadership.release() }
