// Copying a whole store from one PostgreSQL database to another: to another
// server, to a newer version of the private one, or to another computer.
//
// The copy is a stream, so it can go to a file or straight into the other
// database. It holds PostgreSQL's own text form of every row, which every
// version reads. A store is complete in it or not at all: the last line says
// so, and the database that receives it commits once.

package store

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// storeCopyFormat is the stream's first line. A change of the format gets
// another one.
const storeCopyFormat = "mjolnir store copy 1\n"

// storeCopyHeader follows it, as one line of JSON.
type storeCopyHeader struct {
	// Revision is the schema revision the rows have.
	Revision int64                 `json:"revision"`
	StoreID  string                `json:"store_id"`
	Owner    core.InstanceIdentity `json:"owner"`
	Tables   []storeCopyTable      `json:"tables"`
}

// storeCopyTable is one table, in the order their rows follow. The rows are
// chunks, each after its length in four bytes; a length of zero ends them.
type storeCopyTable struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	// Bytes is about how much the rows are, to say how far a copy is.
	Bytes int64 `json:"bytes"`
	// Counters are the columns the database numbers, and the last number it
	// gave out.
	Counters map[string]int64 `json:"counters,omitempty"`
}

// storeCopyEnd is the last line.
const storeCopyEnd = "complete\n"

// tablesNotCopied belong to a database rather than to the store in it: who
// runs it, how it was made, and the changes its readers have still to see.
// mj_sequences is copied, so that numbers already given out are not given out
// again.
var tablesNotCopied = []string{"mj_metadata", "mj_schema_migrations", "mj_leases", "mj_change_outbox"}

// writeCopy writes the whole store to out, as it is at one moment.
func (d *Database) writeCopy(ctx context.Context, out io.Writer) error {
	connection, err := pgx.ConnectConfig(ctx, d.config)
	if err != nil {
		return fmt.Errorf("connect to PostgreSQL at %s: %w", postgresAddress(d.config), err)
	}
	defer closeConnection(connection)
	transaction, err := connection.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer transaction.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // it only read
	var header storeCopyHeader
	if err := transaction.QueryRow(ctx, "SELECT revision, store_id, owner FROM mj_metadata").Scan(&header.Revision, &header.StoreID, &header.Owner); err != nil {
		return fmt.Errorf("read the store's identity: %w", err)
	}
	if header.Tables, err = tablesToCopy(ctx, transaction); err != nil {
		return fmt.Errorf("list the store's tables: %w", err)
	}
	line, err := json.Marshal(header)
	if err != nil {
		return err
	}
	buffered := bufio.NewWriterSize(out, 256*1024)
	if _, err := buffered.WriteString(storeCopyFormat); err != nil {
		return err
	}
	if _, err := buffered.Write(append(line, '\n')); err != nil {
		return err
	}
	for _, table := range header.Tables {
		if _, err := connection.PgConn().CopyTo(ctx, chunkWriter{buffered},
			"COPY "+table.statement()+" TO STDOUT"); err != nil {
			return fmt.Errorf("copy the table %s: %w", table.Name, err)
		}
		if err := binary.Write(buffered, binary.BigEndian, uint32(0)); err != nil {
			return err
		}
	}
	if _, err := buffered.WriteString(storeCopyEnd); err != nil {
		return err
	}
	return buffered.Flush()
}

func (t storeCopyTable) statement() string {
	columns := make([]string, len(t.Columns))
	for i, column := range t.Columns {
		columns[i] = quoted(column)
	}
	return quoted(t.Name) + "(" + strings.Join(columns, ", ") + ")"
}

func tablesToCopy(ctx context.Context, from pgx.Tx) ([]storeCopyTable, error) {
	rows, err := from.Query(ctx, `
		SELECT t.relname::text, array_agg(a.attname::text ORDER BY a.attnum), pg_relation_size(t.oid),
			array_remove(array_agg(CASE WHEN a.attidentity <> '' THEN a.attname::text END), NULL)
		FROM pg_class t JOIN pg_attribute a ON a.attrelid = t.oid
		WHERE t.relnamespace = current_schema()::regnamespace AND t.relkind = 'r'
			AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated = '' AND t.relname <> ALL($1)
		GROUP BY t.oid, t.relname ORDER BY t.relname`, tablesNotCopied)
	if err != nil {
		return nil, err
	}
	var tables []storeCopyTable
	var numbered [][]string
	for rows.Next() {
		var table storeCopyTable
		var counters []string
		if err := rows.Scan(&table.Name, &table.Columns, &table.Bytes, &counters); err != nil {
			rows.Close()
			return nil, err
		}
		tables, numbered = append(tables, table), append(numbered, counters)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, counters := range numbered {
		for _, column := range counters {
			var sequence string
			if err := from.QueryRow(ctx, "SELECT pg_get_serial_sequence($1, $2)", quoted(tables[i].Name), column).Scan(&sequence); err != nil {
				return nil, err
			}
			var last int64
			var used bool
			if err := from.QueryRow(ctx, "SELECT last_value, is_called FROM "+sequence).Scan(&last, &used); err != nil {
				return nil, err
			}
			if !used {
				continue
			}
			if tables[i].Counters == nil {
				tables[i].Counters = map[string]int64{}
			}
			tables[i].Counters[column] = last
		}
	}
	return tables, nil
}

// chunkWriter writes what COPY sends as chunks.
type chunkWriter struct{ out *bufio.Writer }

func (w chunkWriter) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if err := binary.Write(w.out, binary.BigEndian, uint32(len(data))); err != nil {
		return 0, err
	}
	return w.out.Write(data)
}

// chunkReader reads the chunks of one table, and ends with them.
type chunkReader struct {
	in      io.Reader
	left    uint32
	ended   bool
	arrived func(bytes int64)
}

func (r *chunkReader) Read(into []byte) (int, error) {
	for r.left == 0 {
		if r.ended {
			return 0, io.EOF
		}
		if err := binary.Read(r.in, binary.BigEndian, &r.left); err != nil {
			return 0, cutShort(err)
		}
		r.ended = r.left == 0
	}
	read, err := r.in.Read(into[:min(len(into), int(r.left))])
	r.left -= uint32(read)
	r.arrived(int64(read))
	return read, cutShort(err)
}

// cutShort tells the end of the stream from the end of a table.
func cutShort(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// storeCopy is a copy that is being read.
type storeCopy struct {
	header storeCopyHeader
	stream *bufio.Reader
}

// openCopy reads what a copy that writeCopy made says of itself.
func openCopy(in io.Reader) (*storeCopy, error) {
	copied := &storeCopy{stream: bufio.NewReaderSize(in, 256*1024)}
	if format, err := copied.stream.ReadString('\n'); err != nil || format != storeCopyFormat {
		return nil, errors.Join(errors.New("this is not a copy of a Mjolnir store that this version reads"), cutShort(err))
	}
	line, err := copied.stream.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("read the copy of the store: %w", cutShort(err))
	}
	if err := json.Unmarshal(line, &copied.header); err != nil {
		return nil, fmt.Errorf("read the copy of the store: %w", err)
	}
	if revision := copied.header.Revision; revision > postgresRevision {
		return nil, core.StoreSchemaMismatch{Found: revision, Supported: postgresRevision,
			Reason: core.StoreSchemaMismatchReasonIncompatible{MinimumCompatible: revision}}
	}
	return copied, nil
}

// load fills this database's store, which has none or one that still waits
// for its records, from a copy. finish, which may be nil, runs in the
// transaction that commits the records and makes the store usable; progress
// hears percentages.
func (d *Database) load(ctx context.Context, copied *storeCopy, instance string, finish func(pgx.Tx) error, progress func(percent int64)) error {
	started, header := time.Now(), copied.header
	identity := StoreIdentity{StoreID: header.StoreID, Owner: header.Owner, Instance: instance, Importing: true, revision: header.Revision}
	if err := d.Migrate(ctx, identity); err != nil {
		return err
	}
	connection, err := pgx.ConnectConfig(ctx, d.config)
	if err != nil {
		return fmt.Errorf("connect to PostgreSQL at %s: %w", postgresAddress(d.config), err)
	}
	defer closeConnection(connection)
	transaction, err := connection.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // nothing to undo after Commit
	load := &bulkLoad{ctx: ctx, to: transaction, progress: progress}
	if err := load.copied(copied.stream, header); err != nil {
		return err
	}
	// Another process may have filled it since, or a store with another
	// identity may be waiting here.
	tag, err := transaction.Exec(ctx,
		"UPDATE mj_metadata SET importing = false, updated_at = now() WHERE importing AND store_id = $1", header.StoreID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("the database to copy into holds another store")
	}
	// Whoever led a store here before did not lead this one, and must not
	// write it.
	if _, err := transaction.Exec(ctx,
		"UPDATE mj_leases SET owner = '', epoch = epoch + 1 WHERE kind = 'store' AND id = 'leader'"); err != nil {
		return err
	}
	if finish != nil {
		if err := finish(transaction); err != nil {
			return err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return err
	}
	load.analyze(connection)
	slog.Info("copied the store into another PostgreSQL database", "bytes", load.done, "elapsed", time.Since(started))
	// The rows came at the revision the other store had.
	identity.Importing, identity.revision = false, 0
	return d.Migrate(ctx, identity)
}

// copied fills the tables from the stream.
func (l *bulkLoad) copied(stream *bufio.Reader, header storeCopyHeader) error {
	here, err := tablesToCopy(l.ctx, l.to)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, table := range here {
		known[table.statement()] = true
	}
	var names []string
	for _, table := range header.Tables {
		// The names go into statements.
		if !known[table.statement()] {
			return fmt.Errorf("the copy of the store has a table %q that its revision does not", table.Name)
		}
		names = append(names, table.Name)
		l.total += table.Bytes
	}
	if len(header.Tables) != len(here) {
		return fmt.Errorf("the copy of the store has %d tables instead of %d", len(header.Tables), len(here))
	}
	restore, err := l.takeDown(names)
	if err != nil {
		return fmt.Errorf("prepare the new store's tables: %w", err)
	}
	for _, table := range header.Tables {
		rows := &chunkReader{in: stream, arrived: l.advance}
		if _, err := l.to.Conn().PgConn().CopyFrom(l.ctx, rows, "COPY "+table.statement()+" FROM STDIN"); err != nil {
			return fmt.Errorf("fill the table %s: %w", table.Name, err)
		}
		for column, last := range table.Counters {
			if err := l.exec("SELECT setval(pg_get_serial_sequence($1, $2), $3)", quoted(table.Name), column, last); err != nil {
				return fmt.Errorf("continue the numbering of %s: %w", table.Name, err)
			}
		}
	}
	end := make([]byte, len(storeCopyEnd))
	if _, err := io.ReadFull(stream, end); err != nil || string(end) != storeCopyEnd {
		return errors.Join(errors.New("the copy of the store is not complete"), err)
	}
	return l.restore(restore)
}
