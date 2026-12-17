// Moving an earlier release's SQLite store into PostgreSQL.
//
// Releases up to 3.13 kept the store in mj.sqlite3 in the data directory. The
// first daemon of a later release copies it, in one transaction: either every
// record is in the new store or none is, and a conversion that stopped starts
// over. The tables have the same names and columns in both, so each is copied
// as it is, and what the new store derives from them is computed again.
//
// The file stays, unchanged but for its own last migration, a conversion
// number, and a fence that stops an older release from writing it again.

package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sqlitedb"
	"github.com/BrokkAi/mjolnir/go/internal/store/sqliteimport"
)

// convertedStoreDestination is where the fence of a converted SQLite store
// says that it went. An older release prints it.
const convertedStoreDestination = "PostgreSQL, by a newer version of Mjolnir on this computer"

// importSQLite copies the SQLite store at path into this database, which has
// no store or one that still waits for an import. The caller owns both.
func (d *Database) importSQLite(ctx context.Context, path string, identity StoreIdentity, progress func(l10n.Message)) error {
	started := time.Now()
	progress(l10n.Msg("Converting the sessions of %s to PostgreSQL. The old file is kept.", path))
	fence, err := sqliteFence(path)
	if err != nil {
		return err
	}
	if fence != nil {
		// It was moved to another computer.
		return fence.Refusal(dataDirFrom(path))
	}
	old, err := sqliteimport.Open(path)
	if err != nil {
		return err
	}
	defer old.Close()
	conversion, err := conversionOf(old, true)
	if err != nil {
		return err
	}
	if err := d.Migrate(ctx, identity); err != nil {
		return err
	}
	connection, err := pgx.ConnectConfig(ctx, d.config)
	if err != nil {
		return err
	}
	defer closeConnection(connection)
	registerStoreTypes(connection.TypeMap())
	transaction, err := connection.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // nothing to undo after Commit
	copied := &sqliteCopy{ctx: ctx, old: old, to: transaction, progress: progress}
	if err := copied.run(); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx,
		"UPDATE mj_metadata SET importing = false, imported_from = $1, imported_at = now(), updated_at = now()", conversion); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return err
	}
	// The planner knows nothing about tables filled in one go until this.
	if _, err := connection.Exec(ctx, "ANALYZE "+strings.Join(copied.filled, ", ")); err != nil {
		slog.Warn("could not gather statistics on the converted store; PostgreSQL does it by itself later", "error", err)
	}
	slog.Info("converted the SQLite store to PostgreSQL", "path", path, "rows", copied.done, "elapsed", time.Since(started))
	return nil
}

// importedFrom reports whether this store's records came from the SQLite
// store at path.
func (d *Database) importedFrom(ctx context.Context, path string) (bool, error) {
	var from *string
	if err := d.pool.QueryRowContext(ctx, "SELECT imported_from FROM mj_metadata").Scan(&from); err != nil {
		return false, fmt.Errorf("read where the store's records came from: %w", err)
	}
	if from == nil {
		return false, nil
	}
	old, err := sqlitedb.Open(path)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", path, err)
	}
	defer old.Close()
	conversion, err := conversionOf(old, false)
	return conversion == *from, err
}

// conversionOf is the number of a SQLite store's conversion, which says later
// that a PostgreSQL store is made from this very file. With begin it gets one
// if it has none.
func conversionOf(old *sqlitedb.Connection, begin bool) (string, error) {
	var tables int
	if err := old.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='postgres_conversion'").Scan(&tables); err != nil {
		return "", fmt.Errorf("look for an earlier conversion: %w", err)
	}
	var id string
	if tables > 0 {
		err := old.QueryRow("SELECT id FROM postgres_conversion").Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return id, err
		}
	}
	if !begin {
		return "", nil
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	id = hex.EncodeToString(random[:])
	if _, err := old.Exec("CREATE TABLE IF NOT EXISTS postgres_conversion(id TEXT NOT NULL)"); err != nil {
		return "", fmt.Errorf("number the conversion: %w", err)
	}
	if _, err := old.Exec("INSERT INTO postgres_conversion(id) VALUES (?)", id); err != nil {
		return "", fmt.Errorf("number the conversion: %w", err)
	}
	return id, nil
}

// sqliteFence is the fence in a SQLite store, nil when it has none.
func sqliteFence(path string) (*StoreFenceRecord, error) {
	old, err := sqlitedb.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer old.Close()
	var tables int
	if err := old.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='store_fence'").Scan(&tables); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if tables == 0 {
		return nil, nil
	}
	return readStoreFence(old)
}

// fenceConvertedSQLite stops older releases from writing a converted store,
// and folds its write-ahead log into the file that is kept.
func fenceConvertedSQLite(path string) error {
	fence, err := sqliteFence(path)
	if err != nil || fence != nil {
		return err
	}
	old, err := sqlitedb.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer old.Close()
	if _, err := old.Exec(`INSERT INTO store_fence(singleton, destination, fenced_at, fenced_host, fenced_data_dir, note)
		VALUES (1, ?, ?, ?, ?, NULL)`, convertedStoreDestination, time.Now().UTC().Format(time.RFC3339),
		core.LocalHostName(), pathToBlob(dataDirFrom(path))); err != nil {
		return fmt.Errorf("fence the converted store %s: %w", path, err)
	}
	if _, err := old.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return fmt.Errorf("fold the write-ahead log of %s into it: %w", path, err)
	}
	return nil
}

// sqliteCopy is one copy of every table, inside one transaction.
type sqliteCopy struct {
	ctx      context.Context
	old      *sqlitedb.Connection
	to       pgx.Tx
	progress func(l10n.Message)
	// total is about how many rows there are to write, and done how many are.
	total, done int64
	reported    time.Time
	orphans     []orphanRule
	// filled is the tables' names as SQL writes them.
	filled []string
}

type copiedTable struct {
	name    string
	columns []copiedColumn
	// counters are the columns that number their rows themselves.
	counters []copiedCounter
}

type copiedColumn struct {
	name string
	oid  uint32
}

type copiedCounter struct {
	column string
	// sequence is the mj_sequences row, empty for an identity column.
	sequence string
}

func (c *sqliteCopy) exec(query string, args ...any) error {
	_, err := c.to.Exec(c.ctx, query, args...)
	return err
}

func quoted(name string) string { return pgx.Identifier{name}.Sanitize() }

func (c *sqliteCopy) run() error {
	tables, err := c.tables()
	if err != nil {
		return err
	}
	// Indexes and foreign keys are made after the rows, which is several
	// times faster than keeping them up to date row by row. No trigger may
	// see a copied row as a change. The rows a new store starts with give way
	// to the old store's own.
	if c.orphans, err = c.orphanRules(); err != nil {
		return err
	}
	restore, err := c.takeDown(tables)
	if err != nil {
		return fmt.Errorf("prepare the new store's tables: %w", err)
	}
	for _, table := range tables {
		var rows int64
		if err := c.old.QueryRow("SELECT count(*) FROM " + quoted(table.name)).Scan(&rows); err != nil {
			return fmt.Errorf("count the rows of %s: %w", table.name, err)
		}
		c.total += rows
		if table.name == "history_messages" {
			c.total += rows
		}
	}
	for _, table := range tables {
		if err := c.copy(table); err != nil {
			return fmt.Errorf("copy the table %s: %w", table.name, err)
		}
	}
	if err := c.indexHistory(); err != nil {
		return fmt.Errorf("index the session history: %w", err)
	}
	if err := c.dropOrphans(); err != nil {
		return fmt.Errorf("look for records whose owner is gone: %w", err)
	}
	for _, statement := range restore {
		if err := c.exec(statement); err != nil {
			return fmt.Errorf("finish the new store's tables: %s: %w", statement, err)
		}
	}
	for _, table := range tables {
		if err := c.continueCounters(table); err != nil {
			return fmt.Errorf("continue the numbering of %s: %w", table.name, err)
		}
	}
	return nil
}

// nextSequence is the default of a column that mj_next_sequence numbers.
var nextSequence = regexp.MustCompile(`^mj_next_sequence\('([^']+)'::text\)$`)

// tables is every table that holds the old store's records.
func (c *sqliteCopy) tables() ([]copiedTable, error) {
	rows, err := c.to.Query(c.ctx, `
		SELECT t.relname::text, a.attname::text, a.atttypid, a.attidentity::text,
			coalesce(pg_get_expr(d.adbin, d.adrelid), '')
		FROM pg_class t JOIN pg_attribute a ON a.attrelid = t.oid
			LEFT JOIN pg_attrdef d ON d.adrelid = t.oid AND d.adnum = a.attnum
		WHERE t.relnamespace = current_schema()::regnamespace AND t.relkind = 'r'
			AND a.attnum > 0 AND NOT a.attisdropped
			AND t.relname NOT LIKE 'mj\_%' AND t.relname <> 'history_message_words'
		ORDER BY t.relname, a.attnum`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []copiedTable
	for rows.Next() {
		var name, identity, initial string
		var column copiedColumn
		if err := rows.Scan(&name, &column.name, &column.oid, &identity, &initial); err != nil {
			return nil, err
		}
		if len(tables) == 0 || tables[len(tables)-1].name != name {
			tables = append(tables, copiedTable{name: name})
		}
		table := &tables[len(tables)-1]
		if identity != "" && column.name == "row_seq" {
			// SQLite's rowid, which numbers the rows in the order they came.
			// The copy reads them in that order.
			continue
		}
		if identity != "" {
			table.counters = append(table.counters, copiedCounter{column: column.name})
		} else if match := nextSequence.FindStringSubmatch(initial); match != nil {
			table.counters = append(table.counters, copiedCounter{column: column.name, sequence: match[1]})
		}
		table.columns = append(table.columns, column)
	}
	return tables, rows.Err()
}

// takeDown drops what a bulk copy does without, empties the tables, and
// returns the statements that put everything back.
func (c *sqliteCopy) takeDown(tables []copiedTable) (restore []string, err error) {
	rows, err := c.to.Query(c.ctx, `
		SELECT format('ALTER TABLE %s DROP CONSTRAINT %I', conrelid::regclass, conname),
			format('ALTER TABLE %s ADD CONSTRAINT %I %s', conrelid::regclass, conname, pg_get_constraintdef(oid)), 1
		FROM pg_constraint WHERE connamespace = current_schema()::regnamespace AND contype = 'f'
		UNION ALL
		SELECT format('DROP INDEX %s', i.indexrelid::regclass), pg_get_indexdef(i.indexrelid), 0
		FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid
		WHERE t.relnamespace = current_schema()::regnamespace AND t.relname NOT LIKE 'mj\_%'
			AND NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conindid = i.indexrelid)
		ORDER BY 3, 2`)
	if err != nil {
		return nil, err
	}
	var drop []string
	for rows.Next() {
		var down, up string
		var order int
		if err := rows.Scan(&down, &up, &order); err != nil {
			rows.Close()
			return nil, err
		}
		drop, restore = append(drop, down), append(restore, up)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A foreign key may rest on an index, so the keys go first. They are last
	// in the list, as they come back.
	slices.Reverse(drop)
	for _, statement := range drop {
		if err := c.exec(statement); err != nil {
			return nil, err
		}
	}
	c.filled = []string{"history_message_words"}
	for _, table := range tables {
		c.filled = append(c.filled, quoted(table.name))
		if err := c.exec("ALTER TABLE " + quoted(table.name) + " DISABLE TRIGGER USER"); err != nil {
			return nil, err
		}
		restore = append(restore, "ALTER TABLE "+quoted(table.name)+" ENABLE TRIGGER USER")
	}
	return restore, c.exec("TRUNCATE " + strings.Join(c.filled, ", "))
}

func (c *sqliteCopy) copy(table copiedTable) error {
	names, read := make([]string, len(table.columns)), make([]string, len(table.columns))
	for i, column := range table.columns {
		names[i], read[i] = column.name, quoted(column.name)
		if table.name == "prompt_history" && column.name == "folded_text" {
			read[i] = "text"
		}
	}
	order := ""
	var withoutRowid int
	if err := c.old.QueryRow("SELECT wr FROM pragma_table_list WHERE schema='main' AND name=?", table.name).Scan(&withoutRowid); err != nil {
		return fmt.Errorf("the old store has no such table: %w", err)
	}
	if withoutRowid == 0 {
		order = " ORDER BY rowid"
	}
	rows, err := c.old.Query("SELECT " + strings.Join(read, ", ") + " FROM " + quoted(table.name) + order)
	if err != nil {
		return err
	}
	defer rows.Close()
	source := &copiedRows{copy: c, rows: rows, table: table, values: make([]any, len(names))}
	count, err := c.to.CopyFrom(c.ctx, pgx.Identifier{table.name}, names, source)
	if err == nil && count != source.read {
		err = fmt.Errorf("PostgreSQL took %d of %d rows", count, source.read)
	}
	return err
}

// copiedRows reads one SQLite table for COPY.
type copiedRows struct {
	copy   *sqliteCopy
	rows   *sql.Rows
	table  copiedTable
	read   int64
	values []any
}

func (r *copiedRows) Next() bool { return r.rows.Next() }

func (r *copiedRows) Values() ([]any, error) {
	targets := make([]any, len(r.values))
	for i := range r.values {
		r.values[i] = nil
		targets[i] = &r.values[i]
	}
	if err := r.rows.Scan(targets...); err != nil {
		return nil, err
	}
	for i, column := range r.table.columns {
		value, err := asColumn(r.values[i], column.oid)
		if err != nil {
			return nil, fmt.Errorf("row %d, column %s: %w", r.read+1, column.name, err)
		}
		if text, ok := value.(string); ok && r.table.name == "prompt_history" && column.name == "folded_text" {
			value = foldPrompt(text)
		}
		r.values[i] = value
	}
	r.read++
	r.copy.advance(1)
	return r.values, nil
}

func (r *copiedRows) Err() error { return r.rows.Err() }

// asColumn is a SQLite value as a PostgreSQL column takes it. SQLite keeps a
// value's own type whatever its column declares, so any type can turn up.
func asColumn(value any, oid uint32) (any, error) {
	switch oid {
	case pgtype.Int8OID:
		switch value := value.(type) {
		case nil, int64:
			return value, nil
		case float64:
			if whole := math.Trunc(value); whole == value && math.Abs(whole) < 1<<63 {
				return int64(whole), nil
			}
		case string:
			if number, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
				return number, nil
			}
		case []byte:
			if number, err := strconv.ParseInt(strings.TrimSpace(string(value)), 10, 64); err == nil {
				return number, nil
			}
		}
	case pgtype.TextOID:
		switch value := value.(type) {
		case nil, string:
			return value, nil
		case []byte:
			return string(value), nil
		case int64:
			return strconv.FormatInt(value, 10), nil
		case float64:
			return strconv.FormatFloat(value, 'g', -1, 64), nil
		}
	case pgtype.ByteaOID:
		switch value := value.(type) {
		case nil:
			return nil, nil
		case []byte:
			return value, nil
		case string:
			return []byte(value), nil
		}
	}
	// The value may be private; its type is not.
	return nil, fmt.Errorf("a %T does not fit", value)
}

// advance counts rows and says now and then how far the copy is.
func (c *sqliteCopy) advance(rows int64) {
	c.done += rows
	if time.Since(c.reported) < time.Second {
		return
	}
	c.reported = time.Now()
	percent := int64(0)
	if c.total > 0 {
		percent = min(100*c.done/c.total, 100)
	}
	c.progress(l10n.Msg("Converting the session store to PostgreSQL: %d%%", percent))
}

// indexHistory computes the words of the retained messages.
func (c *sqliteCopy) indexHistory() error {
	if err := c.exec("CREATE TEMPORARY TABLE mj_copied_words(message_id BIGINT, chunk BIGINT, words TEXT) ON COMMIT DROP"); err != nil {
		return err
	}
	rows, err := c.old.Query("SELECT id, text FROM history_messages")
	if err != nil {
		return err
	}
	defer rows.Close()
	var message int64
	var vectors []string
	chunk := 0
	var failure error
	if _, err := c.to.CopyFrom(c.ctx, pgx.Identifier{"mj_copied_words"}, []string{"message_id", "chunk", "words"},
		pgx.CopyFromFunc(func() ([]any, error) {
			for chunk++; chunk >= len(vectors); chunk = 0 {
				if !rows.Next() {
					return nil, rows.Err()
				}
				var text string
				if failure = rows.Scan(&message, &text); failure != nil {
					return nil, failure
				}
				vectors = historyWordVectors(HistoryWords(storableText(text)))
				c.advance(1)
				if len(vectors) > 0 {
					chunk = 0
					break
				}
			}
			return []any{message, int64(chunk), vectors[chunk]}, nil
		})); err != nil {
		return err
	}
	return c.exec("INSERT INTO history_message_words(message_id, chunk, words) SELECT message_id, chunk, words::tsvector FROM mj_copied_words")
}

// orphanRule removes the rows of table whose foreign key names nothing.
type orphanRule struct{ table, statement string }

// orphanRules are the rules of every foreign key. A key that becomes NULL
// with its owner does so here too.
func (c *sqliteCopy) orphanRules() ([]orphanRule, error) {
	rows, err := c.to.Query(c.ctx, `
		SELECT k.conrelid::regclass::text,
			CASE WHEN k.confdeltype = 'n'
				THEN format('UPDATE %s c SET %s', k.conrelid::regclass, string_agg(format('%I = NULL', a.attname), ', '))
				ELSE format('DELETE FROM %s c', k.conrelid::regclass) END
			|| format(' WHERE %s AND NOT EXISTS (SELECT 1 FROM %s p WHERE %s)',
				string_agg(format('c.%I IS NOT NULL', a.attname), ' AND '), k.confrelid::regclass,
				string_agg(format('p.%I = c.%I', p.attname, a.attname), ' AND '))
		FROM pg_constraint k CROSS JOIN LATERAL unnest(k.conkey, k.confkey) AS pair(child, parent)
			JOIN pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = pair.child
			JOIN pg_attribute p ON p.attrelid = k.confrelid AND p.attnum = pair.parent
		WHERE k.connamespace = current_schema()::regnamespace AND k.contype = 'f'
		GROUP BY k.oid, k.conrelid, k.confrelid, k.confdeltype ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (rule orphanRule, err error) {
		err = row.Scan(&rule.table, &rule.statement)
		return rule, err
	})
}

// dropOrphans removes rows whose owner is gone. SQLite checks foreign keys
// only on connections that ask for it, so an old store can have some;
// nothing reads such a row, and PostgreSQL would refuse the key. The old file
// keeps them.
func (c *sqliteCopy) dropOrphans() error {
	removed := map[string]int64{}
	// Removing a row can leave others without their owner.
	for again := true; again; {
		again = false
		for _, rule := range c.orphans {
			tag, err := c.to.Exec(c.ctx, rule.statement)
			if err != nil {
				return fmt.Errorf("%s: %w", rule.table, err)
			}
			if tag.RowsAffected() > 0 {
				removed[rule.table] += tag.RowsAffected()
				again = true
			}
		}
	}
	for table, rows := range removed {
		slog.Warn("left out records whose owner no longer exists; the old store file keeps them", "table", table, "rows", rows)
	}
	return nil
}

// continueCounters makes a table's next number follow every one the old store
// gave out, those of rows since deleted included.
func (c *sqliteCopy) continueCounters(table copiedTable) error {
	for _, counter := range table.counters {
		var last int64
		if err := c.old.QueryRow(`SELECT max(coalesce((SELECT max(` + quoted(counter.column) + `) FROM ` + quoted(table.name) + `), 0),
			coalesce((SELECT seq FROM sqlite_sequence WHERE name = '` + table.name + `'), 0))`).Scan(&last); err != nil {
			return err
		}
		if last == 0 {
			continue
		}
		var err error
		if counter.sequence != "" {
			err = c.exec(`INSERT INTO mj_sequences AS s (name, value) VALUES ($1, $2)
				ON CONFLICT (name) DO UPDATE SET value = excluded.value`, counter.sequence, last)
		} else {
			err = c.exec("SELECT setval(pg_get_serial_sequence($1, $2), $3)", quoted(table.name), counter.column, last)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
