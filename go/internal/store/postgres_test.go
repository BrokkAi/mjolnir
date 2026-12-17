package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/store/storetest"
)

// rawStore is the store's schema seen through a plain connection, as psql
// would see it.
func rawStore(t *testing.T, config store.PostgresConfig) *sql.DB {
	t.Helper()
	pool, err := sql.Open("pgx", config.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	// One connection, so the search path set on it stays.
	pool.SetMaxOpenConns(1)
	mustExec(t, pool, "SET search_path = "+config.Schema+", pg_temp")
	return pool
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func mustExec(t *testing.T, on execer, query string, args ...any) {
	t.Helper()
	if _, err := on.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryStrings(t *testing.T, on querier, query string, args ...any) []string {
	t.Helper()
	rows, err := on.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return values
}

func migratedStore(t *testing.T) (store.PostgresConfig, *sql.DB) {
	t.Helper()
	config := storetest.Config(t)
	if err := storetest.Connect(t, config).Migrate(context.Background(), store.StoreIdentity{StoreID: "test-store"}); err != nil {
		t.Fatal(err)
	}
	return config, rawStore(t, config)
}

func addSession(t *testing.T, on execer, id string) {
	t.Helper()
	mustExec(t, on, "INSERT INTO workspaces VALUES ('default', 'Default', 'default', '', '') ON CONFLICT DO NOTHING")
	mustExec(t, on, "INSERT INTO session_contexts(session_id, bundle_id, created_at) VALUES ($1, 'b', '')", id)
	mustExec(t, on, `INSERT INTO sessions(session_id, title, harness_kind, last_profile, target_template_id, state, updated_at)
		VALUES ($1, 't', 'codex', 'p', 'local', 'running', '')`, id)
}

// Several daemons may start against one empty database at once.
func TestConcurrentMigrationsCreateOneStore(t *testing.T) {
	config := storetest.Config(t)
	const starters = 8
	databases := make([]*store.Database, starters)
	for i := range databases {
		databases[i] = storetest.Connect(t, config)
	}
	failures := make([]error, starters)
	var wait sync.WaitGroup
	for i, database := range databases {
		wait.Go(func() {
			failures[i] = database.Migrate(context.Background(),
				store.StoreIdentity{StoreID: core.InstanceIdentity(fmt.Sprintf("store-%d", i))})
		})
	}
	wait.Wait()
	if err := errors.Join(failures...); err != nil {
		t.Fatal(err)
	}
	raw := rawStore(t, config)
	if got := queryStrings(t, raw, "SELECT revision::text FROM mj_schema_migrations"); !slices.Equal(got, []string{"1"}) {
		t.Errorf("applied revisions = %q, want one", got)
	}
	owner := queryStrings(t, raw, "SELECT store_id FROM mj_metadata")
	if err := databases[0].Migrate(context.Background(), store.StoreIdentity{StoreID: "latecomer"}); err != nil {
		t.Fatal(err)
	}
	if got := queryStrings(t, raw, "SELECT store_id FROM mj_metadata"); len(got) != 1 || !slices.Equal(got, owner) {
		t.Errorf("store_id = %q after a later start, want %q", got, owner)
	}
}

func TestStoreFromNewerBuildIsUsedOnlyWhenItSaysSo(t *testing.T) {
	config, raw := migratedStore(t)
	database := storetest.Connect(t, config)
	ctx := context.Background()

	mustExec(t, raw, "UPDATE mj_metadata SET revision = 1000")
	if err := errors.Join(database.CheckSchema(ctx), database.Migrate(ctx, store.StoreIdentity{StoreID: "x"})); err != nil {
		t.Errorf("a newer store that still admits this build: %v", err)
	}

	mustExec(t, raw, "UPDATE mj_metadata SET minimum_compatible_revision = 1000")
	for name, err := range map[string]error{
		"CheckSchema": database.CheckSchema(ctx),
		"Migrate":     database.Migrate(ctx, store.StoreIdentity{StoreID: "x"}),
	} {
		var mismatch core.StoreSchemaMismatch
		if !errors.As(err, &mismatch) || mismatch.Reason != (core.StoreSchemaMismatchReasonIncompatible{MinimumCompatible: 1000}) {
			t.Errorf("%s on an incompatible newer store = %v", name, err)
		}
	}
	if got := queryStrings(t, raw, "SELECT revision::text FROM mj_metadata"); !slices.Equal(got, []string{"1000"}) {
		t.Errorf("revision = %q, want it unchanged", got)
	}
}

func TestMigrateRefusesSchemaHoldingSomethingElse(t *testing.T) {
	config := storetest.Config(t)
	raw := rawStore(t, config)
	mustExec(t, raw, "CREATE SCHEMA "+config.Schema)
	mustExec(t, raw, "CREATE TABLE payroll (id BIGINT)")
	err := storetest.Connect(t, config).Migrate(context.Background(), store.StoreIdentity{StoreID: "test-store"})
	var foreign store.ForeignPostgresSchema
	if !errors.As(err, &foreign) {
		t.Fatalf("Migrate = %v, want ForeignPostgresSchema", err)
	}
	if got := queryStrings(t, raw, "SELECT tablename::text FROM pg_tables WHERE schemaname = $1", config.Schema); !slices.Equal(got, []string{"payroll"}) {
		t.Errorf("tables = %q, want only the one that was there", got)
	}
}

// On a server somebody else runs, the role Mjolnir gets often may not create
// anything. What Mjolnir then asks an administrator to run has to be enough.
func TestWhatAnAdministratorIsAskedToRunIsEnough(t *testing.T) {
	for name, beforehand := range map[string]string{
		"no schema":                       "",
		"a schema the role may not write": "CREATE SCHEMA %s",
	} {
		t.Run(name, func(t *testing.T) {
			config := storetest.Config(t)
			administrator := rawStore(t, config)
			role := config.Schema + "_role"
			if _, err := administrator.Exec("CREATE ROLE " + role + " NOLOGIN"); err != nil {
				t.Skipf("the test database's role may not create roles: %v", err)
			}
			t.Cleanup(func() {
				mustExec(t, administrator, "DROP OWNED BY "+role+" CASCADE")
				mustExec(t, administrator, "DROP ROLE "+role)
			})
			mustExec(t, administrator, "GRANT "+role+" TO CURRENT_USER")
			if beforehand != "" {
				mustExec(t, administrator, fmt.Sprintf(beforehand, config.Schema))
			}
			address, err := url.Parse(config.URL)
			if err != nil {
				t.Fatal(err)
			}
			query := address.Query()
			query.Set("role", role)
			address.RawQuery = query.Encode()
			target := store.MoveTarget{URL: address.String(), Schema: config.Schema}

			var needed store.AdministratorNeeded
			if err := store.CheckMoveTarget(context.Background(), target); !errors.As(err, &needed) || needed.Role != role {
				t.Fatalf("CheckMoveTarget = %v, want AdministratorNeeded", err)
			}
			mustExec(t, administrator, needed.Statements)
			if err := store.CheckMoveTarget(context.Background(), target); err != nil {
				t.Fatalf("after %s: %v", needed.Statements, err)
			}
			limited := storetest.Connect(t, store.PostgresConfig{URL: target.URL, Schema: config.Schema})
			if err := limited.Migrate(context.Background(), store.StoreIdentity{StoreID: "test-store"}); err != nil {
				t.Fatalf("after %s: %v", needed.Statements, err)
			}
		})
	}
}

func TestConnectionErrorsDoNotRevealThePassword(t *testing.T) {
	const password = "hunter2-secret"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for name, url := range map[string]string{
		"unreachable":  "postgres://mj:" + password + "@127.0.0.1:1/mj?sslmode=disable",
		"bad port":     "postgres://mj:" + password + "@127.0.0.1:notaport/mj",
		"not a URL":    "password = " + password + " host",
		"password key": "host=127.0.0.1 port=1 password=" + password + " sslmode=bogus",
	} {
		config := store.PostgresConfig{URL: url, Schema: "mj"}
		_, err := store.OpenDatabase(ctx, config)
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%v %+v %#v", config, config, config)} {
			if strings.Contains(text, password) {
				t.Errorf("%s: the password appears in %q", name, text)
			}
		}
	}
}

func TestInstancesNeverShareASchema(t *testing.T) {
	long := strings.Repeat("a", 80)
	seen := map[string]string{}
	for _, instance := range []string{"", "mj", "a-b", "a_b", "A_b", "a.b", "é", long, long + "b", "a_b_0"} {
		schema := store.PostgresSchemaFor(instance)
		if previous, taken := seen[schema]; taken {
			t.Errorf("instances %q and %q share schema %s", previous, instance, schema)
		}
		seen[schema] = instance
		if len(schema) > 63 {
			t.Errorf("schema %s is cut by PostgreSQL", schema)
		}
	}
}

// A reader that resumes after the last event it saw must not miss one that
// was numbered earlier and committed later.
func TestEventNumbersBecomeVisibleInOrder(t *testing.T) {
	config, raw := migratedStore(t)
	addSession(t, raw, "s")
	const insert = "INSERT INTO api_events(session_id, recorded_at_ms, body) VALUES ('s', 0, '{}') RETURNING seq"

	other := rawStore(t, config)
	first, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback()
	var firstSeq int64
	if err := first.QueryRow(insert).Scan(&firstSeq); err != nil {
		t.Fatal(err)
	}
	second := make(chan int64, 1)
	go func() {
		var seq int64
		if err := other.QueryRow(insert).Scan(&seq); err != nil {
			t.Error(err)
		}
		second <- seq
	}()
	// The second writer must be waiting for the first, not numbered past it.
	watcher := rawStore(t, config)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		waiting := queryStrings(t, watcher, `SELECT pid::text FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query = $1`, insert)
		if len(waiting) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second writer never waited for the first")
		}
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if seq := <-second; seq != firstSeq+1 {
		t.Errorf("second event is %d after %d", seq, firstSeq)
	}

	// Deleting the newest event must not let its number be used again.
	mustExec(t, other, "DELETE FROM api_events")
	var after int64
	if err := other.QueryRow(insert).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != firstSeq+2 {
		t.Errorf("event after pruning is %d, want %d", after, firstSeq+2)
	}
}

// PostgreSQL reads nothing from a document holding one of these escapes, and
// recorded tool output holds them.
func TestStoredJSONWithUnrepresentableEscapesIsReadable(t *testing.T) {
	_, raw := migratedStore(t)
	for _, test := range []struct{ document, want string }{
		{`{"a":"x\u0000\u0000y"}`, "x\ufffd\ufffdy"},
		{`{"a":"C:\\u0000"}`, `C:\u0000`},
		{`{"a":"\\\u0000"}`, "\\\ufffd"},
		{`{"a":"\ud83d."}`, "\ufffd."},
		{`{"a":"\ude00"}`, "\ufffd"},
		{`{"a":"\ud83d\ude00"}`, "\U0001f600"},
		{`{"a":"\uD83D\uD83D\uDE00"}`, "\ufffd\U0001f600"},
	} {
		if got := queryStrings(t, raw, "SELECT mj_json($1) ->> 'a'", test.document); !slices.Equal(got, []string{test.want}) {
			t.Errorf("mj_json(%s) = %q, want %q", test.document, got, test.want)
		}
	}
}

// The store's triggers keep these true whichever statement writes the row.
func TestSchemaTriggers(t *testing.T) {
	_, raw := migratedStore(t)
	for _, id := range []string{"parent", "child", "gone"} {
		addSession(t, raw, id)
	}
	expect := func(what, query string, want ...string) {
		t.Helper()
		if got := queryStrings(t, raw, query); !slices.Equal(got, want) {
			t.Errorf("%s: %s = %q, want %q", what, query, got, want)
		}
	}

	if _, err := raw.Exec("INSERT INTO session_contexts(session_id, bundle_id, created_at, workspace_id) VALUES ('x', 'b', '', 'nowhere')"); err == nil {
		t.Error("a session context in an unknown workspace was stored")
	}

	const prompt = "INSERT INTO prompt_history(session_id, submitted_at, text, folded_text) VALUES ($1, '', 'hi', 'hi')"
	mustExec(t, raw, prompt, "parent")
	mustExec(t, raw, prompt, "child")
	mustExec(t, raw, "INSERT INTO subagent_accounting VALUES ('child', 'parent', 'task')")
	mustExec(t, raw, `INSERT INTO subagent_sessions(child_session_id, parent_session_id, request_key, record_json)
		VALUES ('child', 'parent', 'k', '{"kind":"oracle"}')`)
	mustExec(t, raw, prompt, "child")
	expect("a child has no prompt history", "SELECT session_id FROM prompt_history", "parent")
	expect("accounting follows the record", "SELECT kind FROM subagent_accounting", "oracle")
	mustExec(t, raw, `UPDATE subagent_sessions SET record_json = '{}'`)
	expect("accounting falls back to worker", "SELECT kind FROM subagent_accounting", "worker")

	// Each source of a child's report advances its mark once.
	mark := func() (seq int64) {
		t.Helper()
		if err := raw.QueryRow("SELECT input_seq FROM subagent_report_marks WHERE child_session_id = 'child'").Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}
	for _, change := range []string{
		"INSERT INTO materialized_sessions(session_id) VALUES ('child')",
		"UPDATE materialized_sessions SET last_activity_at_ms = 1",
		"INSERT INTO materialized_queued_prompts VALUES ('child', 0, 'c', '[]', 0)",
		"DELETE FROM materialized_queued_prompts",
		"INSERT INTO session_turn_usage VALUES ('child', 'c', 1, NULL, '{}')",
		"INSERT INTO subagent_handbacks(child_session_id) VALUES ('child')",
		"INSERT INTO subagent_turn_handbacks VALUES ('child', 'c', 'm', 0)",
		"INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, created_at) VALUES ('e', 'child', '{}', 0, '')",
		"INSERT INTO mailbox_delivery_state(session_id, event_key, updated_at_ms) VALUES ('child', 'e', 0)",
		"INSERT INTO startup_steps(session_id, command_id, step_json) VALUES ('child', 'c', '{}')",
		"UPDATE sessions SET title = 'new' WHERE session_id = 'child'",
	} {
		before := mark()
		mustExec(t, raw, change)
		if after := mark(); after != before+1 {
			t.Errorf("%s moved the report mark by %d", change, after-before)
		}
	}

	mustExec(t, raw, "UPDATE sessions SET dismissed_failure_json = '{}' WHERE session_id = 'parent'")
	mustExec(t, raw, "UPDATE sessions SET state = state WHERE session_id = 'parent'")
	expect("the same state keeps a dismissal", "SELECT dismissed_failure_json || failure_generation FROM sessions WHERE session_id = 'parent'", "{}0")
	mustExec(t, raw, "UPDATE sessions SET last_error = 'again' WHERE session_id = 'parent'")
	expect("a new error ends it", "SELECT COALESCE(dismissed_failure_json, 'none') || failure_generation FROM sessions WHERE session_id = 'parent'", "none1")

	mustExec(t, raw, `INSERT INTO session_moves VALUES ('parent', 'op', '{"cancellation_requested":true}', NULL, 'op')`)
	mustExec(t, raw, `UPDATE session_moves SET operation_json = '{"cancellation_requested":true,"n":1}'`)
	expect("a cancelled move keeps its close", "SELECT COALESCE(close_requested_operation_id, 'none') FROM session_moves", "op")
	mustExec(t, raw, `UPDATE session_moves SET operation_json = '{"cancellation_requested":false}'`)
	expect("a live move drops it", "SELECT COALESCE(close_requested_operation_id, 'none') FROM session_moves", "none")

	for _, native := range []string{"one", "two", "one", "three"} {
		mustExec(t, raw, "UPDATE sessions SET native_session_id = $1 WHERE session_id = 'parent'", native)
	}
	expect("conversations in the order they were left",
		"SELECT native_session_id FROM session_native_conversations ORDER BY released_seq", "two", "one")

	mustExec(t, raw, "UPDATE sessions SET project_directory = '/src' WHERE session_id = 'parent'")
	mustExec(t, raw, "UPDATE sessions SET project_directory = '/src' WHERE session_id = 'parent'")
	expect("a directory is discovered once", "SELECT session_id FROM project_discovery_changes", "parent")

	const subscribe = "INSERT INTO github_watch_subscriptions VALUES ('o', 'r', 1, 'gone', 'author', '')"
	mustExec(t, raw, subscribe)
	mustExec(t, raw, "INSERT INTO github_watch_items(owner, repo, number, kind, title, url, created_at) VALUES ('o', 'r', 1, 'pr', '', '', '')")
	mustExec(t, raw, "INSERT INTO environments(environment_id, owner_session_id, phase, placement_json) VALUES ('env', 'gone', 'reclaimed', '{}')")
	mustExec(t, raw, "INSERT INTO environment_bindings VALUES ('parent', 'env')")
	mustExec(t, raw, "UPDATE sessions SET state = 'destroyed-with-data-loss' WHERE session_id = 'gone'")
	mustExec(t, raw, subscribe)
	expect("a destroyed session watches nothing", "SELECT session_id FROM github_watch_subscriptions")
	expect("an item nobody watches goes", "SELECT url FROM github_watch_items")
	mustExec(t, raw, "DELETE FROM sessions WHERE session_id = 'gone'")
	expect("a bound environment outlives its owner", "SELECT environment_id FROM environments", "env")
	mustExec(t, raw, "DELETE FROM environment_bindings")
	expect("an unbound one does not", "SELECT environment_id FROM environments")
}

// The writer validates what capture collects, so a transaction's changes must
// all be there before it commits, and a rolled-back one must leave none.
func TestCaptureCollectsWhatATransactionChanges(t *testing.T) {
	_, raw := migratedStore(t)
	addSession(t, raw, "s")
	mustExec(t, raw, "INSERT INTO materialized_sessions(session_id) VALUES ('s')")
	mustExec(t, raw, "INSERT INTO native_agents VALUES ('s', 'c', 0, '{}')")
	mustExec(t, raw, `CREATE TEMPORARY TABLE mj_changed (kind TEXT, key TEXT, PRIMARY KEY(kind, key)) ON COMMIT DELETE ROWS`)
	mustExec(t, raw, "SET mj.capture = on")

	const collected = "SELECT kind || ' ' || key FROM pg_temp.mj_changed ORDER BY 1"
	changes := func(end func(*sql.Tx) error, statements ...string) []string {
		t.Helper()
		transaction, err := raw.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer transaction.Rollback()
		for _, statement := range statements {
			mustExec(t, transaction, statement)
		}
		keys := queryStrings(t, transaction, collected)
		if err := end(transaction); err != nil {
			t.Fatal(err)
		}
		if left := queryStrings(t, raw, collected); len(left) != 0 {
			t.Errorf("%q left behind after the transaction ended", left)
		}
		return keys
	}
	if got := changes((*sql.Tx).Commit, "UPDATE materialized_sessions SET last_activity_at_ms = 5, configuration_json = '{\"a\":1}'"); len(got) != 0 {
		t.Errorf("an unpublished column was captured: %q", got)
	}
	if got := changes((*sql.Tx).Commit,
		"INSERT INTO api_events(session_id, recorded_at_ms, body) VALUES ('s', 0, '{\"type\":\"progress\"}')"); len(got) != 0 {
		t.Errorf("an ordinary event was captured: %q", got)
	}
	if got := changes((*sql.Tx).Rollback,
		"INSERT INTO api_events(session_id, recorded_at_ms, body) VALUES ('s', 0, '{\"type\":\"input_required\"}')"); !slices.Equal(got, []string{"turn s"}) {
		t.Errorf("a raised form captured %q", got)
	}
	if got := changes((*sql.Tx).Commit,
		"INSERT INTO project_locations VALUES ('h', '/a', '/a', '/a', '{}', '')",
		"UPDATE operator_away SET revision=revision+1"); !slices.Equal(got, []string{"mount_history project:h", "operator_away 1"}) {
		t.Errorf("captured %q", got)
	}
	// Rows a foreign key removes count too.
	want := []string{`native_agent ["s", "c"]`, "session s", "turn s"}
	if got := changes((*sql.Tx).Commit, "DELETE FROM sessions WHERE session_id = 's'"); !slices.Equal(got, want) {
		t.Errorf("deleting a session captured %q, want %q", got, want)
	}
}
