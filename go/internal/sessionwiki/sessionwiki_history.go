// Port of mj-sessionwiki/src/sessionwiki/history.rs.
//
// Bounded, read-only history operations for target-side MCP clients.
//
// JSON values are built in acp-go's jsonvalue representation (`any`): an
// object is a jsonvalue.Object whose members keep the order the Rust
// `json!` literal and later `value[key] = ...` assignments gave them (the
// workspace builds serde_json with preserve_order). The module's functions
// carry the module name, since resolve, query and limit would say nothing in
// this flat package.

package sessionwiki

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// HistoryProjectMatcher returns the retained bundle and whether the session matches.
type HistoryProjectMatcher func(session, project string) (string, bool)

func historyProjectFilter(deps *HistoryDeps, project *string) (func(string, string, bool) (bool, error), error) {
	if project == nil {
		return nil, nil
	}
	match := HistoryProjectMatcher(func(_ string, path string) (string, bool) {
		return "", core.ProjectPathMatches(path, *project)
	})
	if deps != nil && deps.ProjectMatcher != nil {
		var err error
		match, err = deps.ProjectMatcher(*project)
		if err != nil {
			return nil, err
		}
	}
	ambiguity := store.ProjectAmbiguity(*project)
	return func(session, path string, visible bool) (bool, error) {
		bundle, matched := match(session, path)
		if matched && visible {
			return true, ambiguity(bundle)
		}
		return matched, nil
	}, nil
}

// HistoryDeps are daemon-owned services used by history queries.
type HistoryDeps struct {
	WaitForIndex     func(context.Context) error
	ToolDetailLoader func(context.Context, string, string) (core.ToolCallDetailResult, error)
	ProjectMatcher   func(string) (HistoryProjectMatcher, error)
	UsagePricing     func() (store.UsagePricingContext, error)
}

type HistoryDepsHolder struct{ value atomic.Pointer[HistoryDeps] }

func (h *HistoryDepsHolder) Store(deps *HistoryDeps) { h.value.Store(deps) }
func NewHistoryExecutor(holder *HistoryDepsHolder) func(context.Context, core.HistoryRequest, *string) core.HistoryResult {
	return func(ctx context.Context, request core.HistoryRequest, caller *string) core.HistoryResult {
		var deps *HistoryDeps
		if holder != nil {
			deps = holder.value.Load()
		}
		if deps != nil && deps.WaitForIndex != nil {
			waitCtx, cancel := context.WithTimeout(ctx, core.QueryTimeout)
			err := deps.WaitForIndex(waitCtx)
			cancel()
			if err != nil {
				return core.HistoryResultFailed(request.RequestID, err)
			}
		}
		return historyExecuteWith(ctx, historyPermits, request, caller, func(req *core.HistoryRequest, budget *historyQueryBudget, caller *string) (any, error) {
			budget.deps = deps
			return historyQuery(req, budget, caller)
		})
	}
}

// historyWork is Rust's `Work`: one request's query, run under a budget.
type historyWork func(request *core.HistoryRequest, budget *historyQueryBudget, callerSessionID *string) (any, error)

// historyExecuteWith is Rust's `execute_with`: HistoryExecute with its
// permits and work given. A full-text query waits for a tokenizer migration
// before it takes one of the shared permits, so waiting searches never
// starve the other tools.
func historyExecuteWith(ctx context.Context, permits chan struct{}, request core.HistoryRequest, callerSessionID *string, work historyWork) core.HistoryResult {
	id := request.RequestID
	if historyReadsFullText(&request) {
		if err := historyWaitForTokenizerMigration(ctx, core.QueryTimeout); err != nil {
			return core.HistoryResultFailed(id, err)
		}
	}
	value, err := historyRunBounded(ctx, permits, core.QueryTimeout, func(budget historyQueryBudget) (any, error) {
		return work(&request, &budget, callerSessionID)
	})
	if err != nil {
		return core.HistoryResultFailed(id, err)
	}
	encoded, err := jsonvalue.Marshal(value)
	if err != nil || len(encoded) > core.MaxResponseBytes {
		return core.HistoryResultFailed(id, errors.New("history response exceeds its byte budget; narrow the query"))
	}
	return core.HistoryResult{RequestID: id, Value: encoded, IsError: false}
}

// historyBackstop is how long the blocking work may run past the query's
// own deadline before the waiting caller gives up on it. SQLite stops itself
// at the deadline; this only covers work outside SQLite (reading native
// transcripts, say).
const historyBackstop = 5 * time.Second

const historyTimedOut = "history query timed out; retry or narrow the query"

// historyPermits is Rust's PERMITS, the four-permit semaphore that bounds
// concurrent history queries: a token in the channel is a permit taken.
var historyPermits = make(chan struct{}, 4)

// HistoryExecute is Rust's `history::execute`: answer one history request
// within core.QueryTimeout and core.MaxResponseBytes. ctx is the caller's;
// the query runs as blocking work and its answer is dropped when ctx ends
// first. callerSessionID is the Mjolnir session that owns the worker
// asking; the controller supplies it, never the request.
func HistoryExecute(ctx context.Context, request core.HistoryRequest, callerSessionID *string) core.HistoryResult {
	return historyExecuteWith(ctx, historyPermits, request, callerSessionID, historyQuery)
}

// historyQueryBudget is what stops a query: its deadline, or the caller
// going away. ctx ends at the first of the two, so the blocking work frees
// its permit when either fires instead of finishing work nobody will read.
// Rust's CancelOnDrop, which sets cancel when the waiting future is dropped,
// is the caller's context ending in historyRunBounded.
type historyQueryBudget struct {
	deps     *HistoryDeps
	ctx      context.Context
	deadline time.Time
}

// install makes the statements run on conn abort once the budget is spent.
//
// Rust installs a SQLite progress handler on the connection (polled every
// 1000 VM steps). modernc.org/sqlite owns the connection's only
// progress-handler slot and sets it for the statements run with a context,
// interrupting them when that context ends, so the Go budget is a context:
// install begins a read transaction on conn, which database/sql lets run
// statements with a context (store.Connection has no such entry point), and
// returns a store.Queryer that runs every statement with the budget's ctx.
// The driver interrupts the statement that is stepping when ctx ends, and
// database/sql ends a row iteration between steps. A statement prepared
// through the returned Queryer is prepared under ctx but not run under it, so
// the history code runs its statements through Query, QueryRow and Exec. The
// release function rolls the transaction back; call it before closing conn.
func (b *historyQueryBudget) install(conn *store.Connection) (store.Queryer, func(), error) {
	transaction, err := conn.Begin()
	if err != nil {
		return nil, nil, fmt.Errorf("install the history query deadline: %w", err)
	}
	return historyContextQueryer{ctx: b.ctx, transaction: transaction}, func() { transaction.Rollback() }, nil
}

// historyContextQueryer runs every statement under ctx.
type historyContextQueryer struct {
	ctx         context.Context
	transaction *store.Transaction
}

func (q historyContextQueryer) Exec(query string, args ...any) (sql.Result, error) {
	return q.transaction.ExecContext(q.ctx, query, args...)
}

func (q historyContextQueryer) Query(query string, args ...any) (*sql.Rows, error) {
	return q.transaction.QueryContext(q.ctx, query, args...)
}

func (q historyContextQueryer) QueryRow(query string, args ...any) *sql.Row {
	return q.transaction.QueryRowContext(q.ctx, query, args...)
}

func (q historyContextQueryer) Prepare(query string) (*sql.Stmt, error) {
	return q.transaction.PrepareContext(q.ctx, query)
}

// historyRunBounded is Rust's `run_bounded`: run work as blocking work under
// one of permits. The deadline starts once the permit is held, so time spent
// queueing never shortens the query. The work owns the permit and returns it
// the moment work returns, which SQLite forces at the deadline or when ctx
// ends.
func historyRunBounded[T any](ctx context.Context, permits chan struct{}, timeout time.Duration, work func(historyQueryBudget) (T, error)) (T, error) {
	var zero T
	select {
	case permits <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	deadline := time.Now().Add(timeout)
	budgetContext, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		var result outcome
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					result = outcome{err: fmt.Errorf("history query task failed: panic: %v", recovered)}
				}
			}()
			value, err := work(historyQueryBudget{ctx: budgetContext, deadline: deadline})
			result = outcome{value: value, err: err}
		}()
		// The permit goes back the moment work returns, before the waiting
		// caller hears of it.
		<-permits
		done <- result
	}()
	backstop := time.NewTimer(timeout + historyBackstop)
	defer backstop.Stop()
	select {
	case result := <-done:
		if result.err != nil {
			if historyWasInterrupted(result.err) {
				return zero, errors.New(historyTimedOut)
			}
			return zero, result.err
		}
		return result.value, nil
	case <-backstop.C:
		return zero, errors.New(historyTimedOut)
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// historyWasInterrupted is whether err is SQLite's OperationInterrupted: a
// statement the budget's context stopped (the driver reports the context's
// error), or SQLite's own interrupt code.
func historyWasInterrupted(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var failure *sqlite.Error
	return errors.As(err, &failure) && failure.Code()&0xff == sqlite3.SQLITE_INTERRUPT
}

// sessionLookup is how a session id from a client resolves (Rust enum
// SessionLookup). Only sessionLookupResolved has a transcript to read; every
// other variant says what the client can do next.
//
//sumtype:decl
type sessionLookup interface{ isSessionLookup() }

type sessionLookupResolved struct {
	row brokksessionwiki.SessionRow
}

// sessionLookupChildNotIndexed is a sub-agent: its transcript is
// deliberately not indexed.
type sessionLookupChildNotIndexed struct {
	input           string
	childSessionID  string
	parentSessionID string
	reportDir       *string
}

// sessionLookupUnindexedLive is a known top-level session the index has not
// caught up with.
type sessionLookupUnindexedLive struct {
	input     string
	sessionID string
}

type sessionLookupAmbiguous struct {
	input      string
	candidates []ambiguousSession
}

type sessionLookupNotFound struct {
	input string
}

func (sessionLookupResolved) isSessionLookup()        {}
func (sessionLookupChildNotIndexed) isSessionLookup() {}
func (sessionLookupUnindexedLive) isSessionLookup()   {}
func (sessionLookupAmbiguous) isSessionLookup()       {}
func (sessionLookupNotFound) isSessionLookup()        {}

type ambiguousSession struct {
	sessionID string
	title     string
	started   *string
	ended     *string
}

func ambiguousSessionOf(row *brokksessionwiki.SessionRow) ambiguousSession {
	return ambiguousSession{sessionID: row.SessionID, title: row.Title, started: row.Started, ended: row.LastActive}
}

func historyChildReportDir(childSessionID string) *string {
	report, err := store.LoadSubagentReport(childSessionID)
	if err != nil {
		slog.Warn("could not read a sub-agent's report directory", "child_session_id", childSessionID, "error", err.Error())
		return nil
	}
	return report.ReportDir
}

func historyChildNotIndexed(input string, pointer *childPointer) sessionLookup {
	return sessionLookupChildNotIndexed{
		input:           input,
		childSessionID:  pointer.childSessionID,
		parentSessionID: pointer.parentSessionID,
		reportDir:       historyChildReportDir(pointer.childSessionID),
	}
}

// historyFillTimes: sessionwiki's index resolve does not select
// files.ended, leaving SessionRow.LastActive nil. Fill it by primary key
// when absent so session headers and ambiguous-prefix diagnostics show real
// end times, and fill IndexedAt the same way. An index no writer of this
// build has opened has no indexed_at column yet: IndexedAt then stays
// unknown instead of failing the query.
func historyFillTimes(conn store.Queryer, row *brokksessionwiki.SessionRow) error {
	if row.LastActive != nil && row.IndexedAt != nil {
		return nil
	}
	supported, err := brokksessionwiki.FilesHasIndexedAt(conn)
	if err != nil {
		return fmt.Errorf("read session index times: %w", err)
	}
	var ended, indexedAt sql.NullString
	var scanErr error
	if supported {
		scanErr = conn.QueryRow("SELECT ended, indexed_at FROM files WHERE path = ?1", row.Path).Scan(&ended, &indexedAt)
	} else {
		scanErr = conn.QueryRow("SELECT ended FROM files WHERE path = ?1", row.Path).Scan(&ended)
	}
	switch {
	case errors.Is(scanErr, sql.ErrNoRows):
		return nil
	case scanErr != nil:
		return fmt.Errorf("read session index times: %w", scanErr)
	}
	if ended.Valid && row.LastActive == nil {
		row.LastActive = &ended.String
	}
	if indexedAt.Valid && row.IndexedAt == nil {
		row.IndexedAt = &indexedAt.String
	}
	return nil
}

// historyResolveLookup is Rust's `resolve_lookup`: resolve id (a Mjolnir id
// or prefix, or a native UUID) to one visible indexed session. A sub-agent
// never resolves, and a child id never hides a top-level session: children
// are consulted only when no visible row matched.
func historyResolveLookup(conn store.Queryer, id string, visibility *queryVisibility) (sessionLookup, error) {
	if id == "" || len(id) > 256 {
		return nil, errors.New("invalid session id")
	}
	ownership := visibility.ownershipSnapshot()
	if pointer, ok := ownership.exactChildPointer(id); ok {
		return historyChildNotIndexed(id, pointer), nil
	}
	candidates, err := brokksessionwiki.Resolve(conn, id)
	if err != nil {
		return nil, err
	}
	for _, sessionID := range ownership.nativeSessionIDs(id) {
		rows, err := brokksessionwiki.Resolve(conn, sessionID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.SessionID == sessionID {
				candidates = append(candidates, row)
			}
		}
	}
	seen := map[string]struct{}{}
	var visible []brokksessionwiki.SessionRow
	for i := range candidates {
		row := &candidates[i]
		if visibility.isChildLenient(row) {
			continue
		}
		if _, duplicate := seen[row.SessionID]; duplicate {
			continue
		}
		seen[row.SessionID] = struct{}{}
		visible = append(visible, *row)
	}
	resolved := func(index int) (sessionLookup, error) {
		row := visible[index]
		if err := historyFillTimes(conn, &row); err != nil {
			return nil, err
		}
		return sessionLookupResolved{row: row}, nil
	}
	if position := slices.IndexFunc(visible, func(row brokksessionwiki.SessionRow) bool { return row.SessionID == id }); position >= 0 {
		return resolved(position)
	}
	// An exact native UUID outranks other rows that merely share its prefix.
	wanted := core.ASCIILowercase(id)
	exact := func(row brokksessionwiki.SessionRow) bool {
		if native, ok := brokksessionwiki.NativeIDOf(row.Path); ok && native == wanted {
			return true
		}
		owner, ok := ownership.exactNativeSessionID(id)
		return ok && owner == row.SessionID
	}
	if slices.ContainsFunc(visible, exact) {
		visible = slices.DeleteFunc(visible, func(row brokksessionwiki.SessionRow) bool { return !exact(row) })
	}
	if len(visible) > 1 && !slices.ContainsFunc(visible, func(row brokksessionwiki.SessionRow) bool { return !exact(row) }) {
		var preferred []int
		for i, row := range visible {
			if row.Tool == mjolnirTool {
				preferred = append(preferred, i)
			}
		}
		if len(preferred) == 1 {
			return resolved(preferred[0])
		}
	}
	switch len(visible) {
	case 0:
	case 1:
		return resolved(0)
	default:
		candidates := make([]ambiguousSession, 0, len(visible))
		for i := range visible {
			if err := historyFillTimes(conn, &visible[i]); err != nil {
				return nil, err
			}
		}
		for i := range visible {
			candidates = append(candidates, ambiguousSessionOf(&visible[i]))
		}
		return sessionLookupAmbiguous{input: id, candidates: candidates}, nil
	}
	if pointer, ok := ownership.childPointer(id); ok {
		return historyChildNotIndexed(id, pointer), nil
	}
	sessionID, ok := ownership.resolveNativeSessionID(id)
	if !ok {
		sessionID, ok = ownership.knownTopLevel(id)
	}
	if ok {
		return sessionLookupUnindexedLive{input: id, sessionID: sessionID}, nil
	}
	return sessionLookupNotFound{input: id}, nil
}

// historyResolve is Rust's `resolve`: the one visible session id names, or
// an error saying what to do instead.
func historyResolve(conn store.Queryer, id string, visibility *queryVisibility) (*brokksessionwiki.SessionRow, error) {
	lookup, err := historyResolveLookup(conn, id, visibility)
	if err != nil {
		return nil, err
	}
	switch lookup := lookup.(type) {
	case sessionLookupResolved:
		return &lookup.row, nil
	case sessionLookupChildNotIndexed:
		report := "no report directory is recorded for it"
		if lookup.reportDir != nil {
			report = "its report details are in " + *lookup.reportDir
		}
		return nil, fmt.Errorf("session %s is sub-agent %s, whose transcript is not indexed; read its parent session %s instead, and %s",
			core.RustDebugString(lookup.input), lookup.childSessionID, lookup.parentSessionID, report)
	case sessionLookupUnindexedLive:
		if lookup.input == lookup.sessionID {
			return nil, fmt.Errorf("session %s exists but is not in the index", core.RustDebugString(lookup.input))
		}
		return nil, fmt.Errorf("session %s (Mjolnir session %s) exists but is not in the index", core.RustDebugString(lookup.input), lookup.sessionID)
	case sessionLookupAmbiguous:
		listed := make([]string, 0, len(lookup.candidates))
		for _, candidate := range lookup.candidates {
			started, ended := "?", "?"
			if candidate.started != nil {
				started = *candidate.started
			}
			if candidate.ended != nil {
				ended = *candidate.ended
			}
			listed = append(listed, fmt.Sprintf("%s %s (%s to %s)", candidate.sessionID, core.RustDebugString(candidate.title), started, ended))
		}
		return nil, fmt.Errorf("session prefix %s is ambiguous; use one of these ids: %s", core.RustDebugString(lookup.input), strings.Join(listed, "; "))
	case sessionLookupNotFound:
		return nil, fmt.Errorf("session %s was not found in the index (sub-agent and reviewer transcripts are never indexed; if this is a child id, check its parent session or report directory)", core.RustDebugString(lookup.input))
	}
	panic(fmt.Sprintf("unknown session lookup %T", lookup))
}

// historySubstituteSelf replaces the "self" alias with the calling
// session's id. False means the alias was used with no calling session to
// stand for.
func historySubstituteSelf(input string, callerSessionID *string) (string, bool) {
	if core.IsSelfAlias(input) {
		if callerSessionID == nil {
			return "", false
		}
		return *callerSessionID, true
	}
	return input, true
}

// historyLimit is Rust's `limit`: a page size within 1..=100.
func historyLimit(value int) int { return min(max(value, 1), 100) }

// historyBudget is Rust's `budget`: a character budget within 1..=64000.
func historyBudget(value int) int { return min(max(value, 1), 64_000) }

// historyInt is a request's u64 count as Rust's usize (the same width on the
// 64-bit targets Mjolnir builds for), saturating where Go's int is narrower.
func historyInt(value uint64) int { return int(min(value, math.MaxInt)) }

// historyQuery is Rust's `query`: one request against the readable index,
// wrapped with the index state and the coverage note.
func historyQuery(request *core.HistoryRequest, budget *historyQueryBudget, callerSessionID *string) (any, error) {
	if err := request.Query.Validate(); err != nil {
		return nil, err
	}
	connection, err := readableIndex()
	if err != nil {
		return nil, err
	}
	if connection == nil {
		return nil, errors.New(unreadableReason())
	}
	defer connection.Close()
	if _, err := connection.Exec("PRAGMA busy_timeout = 2000"); err != nil {
		return nil, err
	}
	queryer, release, err := budget.install(connection)
	if err != nil {
		return nil, err
	}
	defer release()
	ownership, err := currentSnapshot()
	if err != nil {
		return nil, err
	}
	cache := mjimport.NativeScanCacheShared()
	value, err := historyQueryInForDepsContext(budget.ctx, queryer, request, &ownership, cache, callerSessionID, budget.deps)
	if err != nil {
		return nil, err
	}
	state, err := IndexState().MarshalText()
	if err != nil {
		return nil, err
	}
	// The constant source and coverage prose lives in the `search_history`
	// and `read_session` tool descriptions, so their responses omit it.
	switch request.Query.(type) {
	case core.HistoryQuerySearchHistory, core.HistoryQueryReadSession, core.HistoryQueryQueryActions:
		return jsonvalue.Object{{Key: "data", Value: value}, {Key: "index_state", Value: string(state)}}, nil
	default:
	}
	return jsonvalue.Object{
		{Key: "data", Value: value},
		{Key: "index_state", Value: string(state)},
		{Key: "source", Value: "indexed_snapshot"},
		{Key: "coverage", Value: "Indexed history can lag live sessions. Retained transcripts may omit original timestamps, tool output, or older messages."},
	}, nil
}

// historyQueryInFor is Rust's `query_in_for`: one request against an open
// index, on behalf of callerSessionID.
func historyQueryInFor(conn store.Queryer, request *core.HistoryRequest, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache, callerSessionID *string) (any, error) {
	return historyQueryInForDeps(conn, request, ownership, cache, callerSessionID, nil)
}

func historyQueryInForDeps(conn store.Queryer, request *core.HistoryRequest, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache, callerSessionID *string, deps *HistoryDeps) (any, error) {
	return historyQueryInForDepsContext(context.Background(), conn, request, ownership, cache, callerSessionID, deps)
}

func historyQueryInForDepsContext(ctx context.Context, conn store.Queryer, request *core.HistoryRequest, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache, callerSessionID *string, deps *HistoryDeps) (any, error) {
	visibility := newQueryVisibility(ownership, cache)
	visibility.historyDeps = deps
	value, err := historyRunQueryContext(ctx, conn, request, visibility, callerSessionID)
	if err != nil {
		return nil, err
	}
	notices := visibility.takeNotices()
	if len(notices) > 0 {
		object, ok := value.(jsonvalue.Object)
		if !ok {
			panic(fmt.Sprintf("history answer is %T, not an object", value))
		}
		list := make([]any, len(notices))
		for i, notice := range notices {
			list[i] = notice
		}
		object.Set("notices", list)
		value = object
	}
	return value, nil
}

// historyReadsFullText: only the full-text tools read the FTS table, so
// only they wait for a tokenizer migration. The rest work on a trigram index
// at once.
func historyReadsFullText(request *core.HistoryRequest) bool {
	switch q := request.Query.(type) {
	case core.HistoryQuerySearchHistory:
		return strings.TrimSpace(q.Query) != ""
	case core.HistoryQuerySearchSessions:
		return true
	default:
		return false
	}
}

// historyWaitForTokenizerMigration waits until the index leaves the trigram
// tokenizer, polling with a short blocking probe so no goroutine or
// transaction is held across the sleep.
func historyWaitForTokenizerMigration(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		migrating, err := tokenizerIsMigrating()
		if err != nil {
			return err
		}
		if !migrating {
			return nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return errors.New("session history index is migrating to porter unicode61; retry shortly")
		}
		timer := time.NewTimer(min(remaining, 250*time.Millisecond))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

// historyRunQuery is Rust's `run_query`: one request against an open index
// under one query's visibility.
func historyRunQuery(conn store.Queryer, request *core.HistoryRequest, visibility *queryVisibility, callerSessionID *string) (any, error) {
	return historyRunQueryContext(context.Background(), conn, request, visibility, callerSessionID)
}

func historyRunQueryContext(ctx context.Context, conn store.Queryer, request *core.HistoryRequest, visibility *queryVisibility, callerSessionID *string) (any, error) {
	switch query := request.Query.(type) {
	case core.HistoryQueryQueryActions:
		return historyQueryActions(ctx, conn, visibility.historyDeps, visibility, callerSessionID, &query)
	case core.HistoryQuerySearchHistory:
		var sessionIDs []string
		if query.SessionIDs != nil {
			sessionIDs = *query.SessionIDs
		}
		return searchHistoryExecute(conn, &searchHistoryParams{
			query:   strings.TrimSpace(query.Query),
			project: query.Project, since: query.Since, until: query.Until,
			sessionIDs:      core.MergedSearchHistorySessionIDs(sessionIDs, query.SessionID),
			role:            query.Role,
			order:           query.Order,
			limit:           historyInt(query.Limit),
			contextMessages: historyInt(query.ContextMessages),
			maxChars:        historyInt(query.MaxChars),
			cursor:          query.Cursor,
		}, callerSessionID, visibility)
	case core.HistoryQuerySearchSessions:
		count := historyLimit(historyInt(query.Limit))
		rows, err := queryRowsFrom(conn, query.Query, count, func(string) bool { return false }, true, false, visibility)
		if err != nil {
			return nil, err
		}
		if rows == nil {
			rows = []client.WikiRow{}
		}
		return jsonvalue.Object{{Key: "sessions", Value: rows}, {Key: "limit", Value: count}}, nil
	case core.HistoryQueryGetSessionBrief:
		row, err := historyResolve(conn, query.SessionID, visibility)
		if err != nil {
			return nil, err
		}
		session, err := brokksessionwiki.SessionFromIndex(conn, row)
		if err != nil {
			return nil, err
		}
		budget := historyBudget(historyInt(query.MaxChars))
		text := brokksessionwiki.BriefMarkdown(session, budget, true)
		return jsonvalue.Object{
			{Key: "session_id", Value: row.SessionID},
			{Key: "text", Value: historyTakeChars(text, budget)},
			{Key: "truncated", Value: utf8.RuneCountInString(text) > budget},
		}, nil
	case core.HistoryQueryReadSession:
		target, ok := historySubstituteSelf(query.SessionID, callerSessionID)
		if !ok {
			return nil, errors.New(`session "self" requires a calling session`)
		}
		row, err := historyResolve(conn, target, visibility)
		if err != nil {
			return nil, err
		}
		messages, err := indexedMessagesLoad(conn, row.SessionID)
		if err != nil {
			return nil, err
		}
		if query.Aggregate {
			return historyReadAggregate(conn, visibility.historyDeps, visibility.ownershipSnapshot(), row, messages, &query)
		}
		if query.SliceBegin != nil || query.SliceEnd != nil {
			return historyReadSlice(visibility.ownershipSnapshot(), row, messages, &query)
		}
		page := historyPageRequest{
			start:    historyInt(query.Start),
			offset:   historyInt(query.Offset),
			role:     query.Role,
			count:    historyLimit(historyInt(query.Limit)),
			chars:    historyBudget(historyInt(query.MaxChars)),
			backward: query.Tail || query.Before != nil,
		}
		if query.Before != nil {
			before := historyInt(*query.Before)
			page.before = &before
		}
		if query.MaxMessageChars != nil && *query.MaxMessageChars > 0 {
			perMessage := historyBudget(historyInt(*query.MaxMessageChars))
			page.perMessage = &perMessage
		}
		return historyReadPage(visibility.ownershipSnapshot(), row, messages, &page), nil
	case core.HistoryQuerySearchSession:
		return historySearchSession(conn, &query, visibility)
	}
	panic(fmt.Sprintf("unknown history query %T", request.Query))
}

// historyTakeChars is Rust's `text.chars().take(count).collect::<String>()`.
func historyTakeChars(text string, count int) string {
	for offset := range text {
		if count == 0 {
			return text[:offset]
		}
		count--
	}
	return text
}

// historySearchSession is the SearchSession arm of run_query.
func historySearchSession(conn store.Queryer, query *core.HistoryQuerySearchSession, visibility *queryVisibility) (any, error) {
	row, err := historyResolve(conn, query.SessionID, visibility)
	if err != nil {
		return nil, err
	}
	session, err := brokksessionwiki.SessionFromIndex(conn, row)
	if err != nil {
		return nil, err
	}
	contextMessages := min(historyInt(query.Context), 5)
	opts := defaultGrepOpts()
	opts.contextMessages = contextMessages
	opts.chars = 2000
	found := grepSession(session, query.Query, &opts)
	remaining := historyBudget(historyInt(query.MaxChars))
	start := historyInt(query.Start)
	limit := historyLimit(historyInt(query.Limit))
	hits := []any{}
	var next any
	// `limit` counts matching messages. Context rows ride along, so leading
	// context can never use up the limit before an anchor.
	anchors := 0
	lastAnchor := 0
	for _, hit := range found.hits {
		if hit.i < start {
			continue
		}
		anchor := len(hit.matches) > 0
		pastLimit := anchors == limit && (anchor || hit.omittedBefore > 0 || hit.i > lastAnchor+contextMessages)
		if pastLimit || remaining == 0 {
			next = hit.i
			break
		}
		if anchor {
			anchors++
			lastAnchor = hit.i
		}
		text := historyTakeChars(hit.text, remaining)
		remaining = max(remaining-utf8.RuneCountInString(text), 0)
		matches := []any{}
		for _, match := range hit.matches {
			if match[1] <= len(text) {
				matches = append(matches, []any{match[0], match[1]})
			}
		}
		var timestamp any
		if hit.ts != nil {
			timestamp = historyChronoTimestamp(*hit.ts)
		}
		hits = append(hits, jsonvalue.Object{
			{Key: "i", Value: hit.i},
			{Key: "role", Value: string(hit.role)},
			{Key: "ts", Value: timestamp},
			{Key: "text", Value: text},
			{Key: "matches", Value: matches},
			{Key: "truncated", Value: hit.truncated || len(text) < len(hit.text)},
			{Key: "omitted_before", Value: hit.omittedBefore},
		})
	}
	return jsonvalue.Object{
		{Key: "session_id", Value: row.SessionID},
		{Key: "hits", Value: hits},
		{Key: "next_start", Value: next},
		{Key: "total_messages", Value: len(session.Messages)},
	}, nil
}

// historyChronoTimestamp is how serde writes a chrono DateTime<Utc>: RFC 3339
// with as many fractional digits as the nanoseconds need and a `Z` offset.
func historyChronoTimestamp(t time.Time) string {
	return strings.TrimSuffix(core.FormatChronoRFC3339(t), "+00:00") + "Z"
}

// historyPageRequest is what one read_session page asks for, after
// validation and clamping (Rust's PageRequest).
type historyPageRequest struct {
	start  int
	offset int
	role   *string
	count  int
	chars  int
	// backward: tail, or before was given: page backward from before (or
	// the end).
	backward   bool
	before     *int
	perMessage *int
}

// historyMatchesRole is the single owner of what a role filter admits;
// "dialogue" is user plus assistant.
func historyMatchesRole(filter *string, messageRole string) bool {
	switch {
	case filter == nil:
		return true
	case *filter == "dialogue":
		return messageRole == "user" || messageRole == "assistant"
	}
	return *filter == messageRole
}

// historyTakeMessage slices one message and describes it. next_offset
// appears only when cut.
func historyTakeMessage(message *indexedMessage, skip int, take int) (any, messageExcerpt) {
	part := indexedMessagesExcerpt(message.text, skip, take)
	value := jsonvalue.Object{
		{Key: "i", Value: message.i},
		{Key: "role", Value: message.role},
		{Key: "text", Value: part.text},
		{Key: "offset", Value: part.offset},
		{Key: "text_chars", Value: part.textChars},
		{Key: "truncated", Value: part.nextOffset != nil},
	}
	if part.nextOffset != nil {
		value = append(value, jsonvalue.Member{Key: "next_offset", Value: *part.nextOffset})
	}
	return value, part
}

// historyResponseActive is the header's active flag: answered only for a
// Mjolnir row of a session this daemon holds, where the ownership snapshot
// knows whether it is active (see topLevelSnapshot.sessionActive). Every
// other row omits it.
func historyResponseActive(ownership *topLevelSnapshot, row *brokksessionwiki.SessionRow) (bool, bool) {
	if ownership == nil || row.Tool != mjolnirTool {
		return false, false
	}
	return ownership.sessionActive(row.SessionID)
}

// historySessionResponse is the page envelope: a redacted session header
// plus the page and its cursors.
func historySessionResponse(ownership *topLevelSnapshot, row *brokksessionwiki.SessionRow, totalMessages int, messages []any, next any, earlier any) any {
	value := jsonvalue.Object{
		{Key: "session_id", Value: row.SessionID},
		{Key: "title", Value: brokksessionwiki.Redact(row.Title)},
		{Key: "tool", Value: brokksessionwiki.Redact(row.Tool)},
	}
	if strings.TrimSpace(row.Project) != "" {
		value = append(value, jsonvalue.Member{Key: "project", Value: brokksessionwiki.Redact(row.Project)})
	}
	if row.Started != nil {
		value = append(value, jsonvalue.Member{Key: "started", Value: *row.Started})
	}
	if row.LastActive != nil {
		value = append(value, jsonvalue.Member{Key: "ended", Value: *row.LastActive})
	}
	if row.IndexedAt != nil {
		value = append(value, jsonvalue.Member{Key: "indexed_at", Value: *row.IndexedAt})
	}
	if active, known := historyResponseActive(ownership, row); known {
		value = append(value, jsonvalue.Member{Key: "active", Value: active})
	}
	if messages == nil {
		messages = []any{}
	}
	return append(value,
		jsonvalue.Member{Key: "total_messages", Value: totalMessages},
		jsonvalue.Member{Key: "messages", Value: messages},
		jsonvalue.Member{Key: "next", Value: next},
		jsonvalue.Member{Key: "earlier", Value: earlier},
	)
}

// historyReadPage is Rust's `read_page`: one page of a session's messages.
func historyReadPage(ownership *topLevelSnapshot, row *brokksessionwiki.SessionRow, messages []indexedMessage, request *historyPageRequest) any {
	var matching []*indexedMessage
	for i := range messages {
		if historyMatchesRole(request.role, messages[i].role) {
			matching = append(matching, &messages[i])
		}
	}
	// The first message of a skim page always fits in `chars`.
	var cap *int
	if request.perMessage != nil {
		capped := min(*request.perMessage, request.chars)
		cap = &capped
	}
	var parts historyPageParts
	if request.backward {
		parts = historyBackwardPage(matching, request, cap)
	} else {
		parts = historyForwardPage(matching, request, cap)
	}
	return historySessionResponse(ownership, row, len(messages), parts.page, parts.next, parts.earlier)
}

// historyPageParts is a page, its forward cursor and its earlier cursor
// (Rust's PageParts).
type historyPageParts struct {
	page    []any
	next    any
	earlier any
}

// historyBackwardPage is the newest matching messages before before (or the
// end), in order.
func historyBackwardPage(matching []*indexedMessage, request *historyPageRequest, cap *int) historyPageParts {
	beforeIndex := math.MaxInt
	if request.before != nil {
		beforeIndex = *request.before
	}
	end := sort.Search(len(matching), func(i int) bool { return !(matching[i].i < beforeIndex) })
	if end == 0 {
		return historyPageParts{page: []any{}}
	}
	lastPos := end - 1
	remaining := request.chars
	var next any
	last := matching[lastPos]
	firstTake := remaining
	if cap != nil {
		firstTake = *cap
	}
	value, part := historyTakeMessage(last, 0, firstTake)
	remaining -= utf8.RuneCountInString(part.text)
	selected := []any{value}
	firstPos := lastPos
	if part.nextOffset != nil && cap == nil {
		// An oversized backward message is continued with `limit: 1` so
		// following `next` after `before` never spills into already-read
		// messages.
		next = jsonvalue.Object{{Key: "start", Value: last.i}, {Key: "offset", Value: *part.nextOffset}, {Key: "limit", Value: 1}}
	} else {
		for pos := lastPos - 1; pos >= 0; pos-- {
			if len(selected) == request.count {
				break
			}
			message := matching[pos]
			textChars := utf8.RuneCountInString(message.text)
			wanted := textChars
			if cap != nil {
				wanted = min(textChars, *cap)
			}
			if wanted > remaining {
				break
			}
			value, part := historyTakeMessage(message, 0, wanted)
			remaining -= utf8.RuneCountInString(part.text)
			selected = append(selected, value)
			firstPos = pos
		}
	}
	slices.Reverse(selected)
	var earlier any
	if firstPos > 0 {
		earlier = jsonvalue.Object{{Key: "before", Value: matching[firstPos].i}}
	}
	return historyPageParts{page: selected, next: next, earlier: earlier}
}

// historyForwardPage is the matching messages from start, stopping on
// whole-message boundaries when skimming and inside the first oversized
// message otherwise.
func historyForwardPage(matching []*indexedMessage, request *historyPageRequest, cap *int) historyPageParts {
	pos0 := sort.Search(len(matching), func(i int) bool { return !(matching[i].i < request.start) })
	remaining := request.chars
	page := []any{}
	var next any
	for _, message := range matching[pos0:] {
		if len(page) == request.count || (len(page) != 0 && remaining == 0) {
			next = jsonvalue.Object{{Key: "start", Value: message.i}, {Key: "offset", Value: 0}}
			break
		}
		skip := 0
		if message.i == request.start {
			skip = request.offset
		}
		if cap != nil {
			wanted := min(max(utf8.RuneCountInString(message.text)-skip, 0), *cap)
			if len(page) != 0 && wanted > remaining {
				next = jsonvalue.Object{{Key: "start", Value: message.i}, {Key: "offset", Value: 0}}
				break
			}
			value, part := historyTakeMessage(message, skip, wanted)
			remaining -= utf8.RuneCountInString(part.text)
			page = append(page, value)
		} else {
			value, part := historyTakeMessage(message, skip, remaining)
			remaining -= utf8.RuneCountInString(part.text)
			page = append(page, value)
			if part.nextOffset != nil {
				next = jsonvalue.Object{{Key: "start", Value: message.i}, {Key: "offset", Value: *part.nextOffset}}
				break
			}
		}
	}
	var earlier any
	if len(page) != 0 && pos0 > 0 {
		earlier = jsonvalue.Object{{Key: "before", Value: matching[pos0].i}}
	}
	return historyPageParts{page: page, next: next, earlier: earlier}
}

// resolvePythonSlice normalizes signed bounds before converting them to int.
func resolvePythonSlice(n int, begin, end *int64) (int, int) {
	bound := func(p *int64, fallback int) int {
		if p == nil {
			return fallback
		}
		v := *p
		if v < 0 {
			if v < -int64(n) {
				return 0
			}
			v += int64(n)
		}
		if v > int64(n) {
			return n
		}
		return int(v)
	}
	return bound(begin, 0), bound(end, n)
}

func historyReadSlice(ownership *topLevelSnapshot, row *brokksessionwiki.SessionRow, messages []indexedMessage, query *core.HistoryQueryReadSession) (any, error) {
	matching := make([]*indexedMessage, 0, len(messages))
	for i := range messages {
		if historyMatchesRole(query.Role, messages[i].role) {
			matching = append(matching, &messages[i])
		}
	}
	lo, hi := resolvePythonSlice(len(matching), query.SliceBegin, query.SliceEnd)
	if hi < lo {
		hi = lo
	}
	right := query.Tail || (query.SliceBegin != nil && *query.SliceBegin < 0 && query.SliceEnd == nil) || (query.SliceEnd != nil && *query.SliceEnd < 0)
	if right && hi-lo > 1 && query.Offset != 0 {
		return nil, errors.New("offset cannot be combined with a multi-message tail slice")
	}
	remaining := historyBudget(historyInt(query.MaxChars))
	offset := historyInt(query.Offset)
	var cap *int
	if query.MaxMessageChars != nil && *query.MaxMessageChars > 0 {
		c := min(historyBudget(historyInt(*query.MaxMessageChars)), remaining)
		cap = &c
	}
	page := []any{}
	var next, earlier any
	// Account for the header and JSON escaping as well as message text. Leave
	// the same envelope allowance used by action responses for cursors and
	// the outer index-state wrapper. Marshal each message only once.
	result := historySessionResponse(ownership, row, len(messages), nil, nil, nil).(jsonvalue.Object)
	if query.Role != nil {
		result = append(result, jsonvalue.Member{Key: "filtered_messages", Value: len(matching)})
	}
	result = append(result, jsonvalue.Member{Key: "slice", Value: jsonvalue.Object{{Key: "begin", Value: lo}, {Key: "end", Value: hi}}})
	encoded, err := jsonvalue.Marshal(result)
	if err != nil {
		return nil, err
	}
	bytesLeft := core.MaxResponseBytes - 4096 - len(encoded)
	add := func(value any) (bool, error) {
		encoded, err := jsonvalue.Marshal(value)
		if err != nil {
			return false, err
		}
		// One extra byte covers the comma between array elements.
		if len(encoded)+1 > bytesLeft {
			if len(page) == 0 {
				return false, errors.New("history response exceeds its byte budget; narrow the query")
			}
			return false, nil
		}
		bytesLeft -= len(encoded) + 1
		page = append(page, value)
		return true, nil
	}
	cursor := func(start, end int) jsonvalue.Object {
		return jsonvalue.Object{{Key: "slice_begin", Value: start}, {Key: "slice_end", Value: end}}
	}
	if right {
		first := hi
		for i := hi - 1; i >= lo && i >= 0; i-- {
			skip := 0
			if i == hi-1 {
				skip = offset
			}
			wanted := max(utf8.RuneCountInString(matching[i].text)-skip, 0)
			if cap != nil {
				wanted = min(wanted, *cap)
			}
			if len(page) > 0 && (remaining == 0 || wanted > remaining) {
				break
			}
			take := min(wanted, remaining)
			value, part := historyTakeMessage(matching[i], skip, take)
			added, err := add(value)
			if err != nil {
				return nil, err
			}
			if !added {
				break
			}
			first = i
			remaining -= utf8.RuneCountInString(part.text)
			if part.nextOffset != nil && cap == nil {
				next = append(cursor(i, i+1), jsonvalue.Member{Key: "offset", Value: *part.nextOffset})
				break
			}
		}
		slices.Reverse(page)
		if first > lo && hi > lo {
			// Absolute filtered bounds stay fixed if messages are appended.
			earlier = append(cursor(lo, first), jsonvalue.Member{Key: "tail", Value: true})
		}
	} else {
		for i := lo; i < hi; i++ {
			if len(page) > 0 && remaining == 0 {
				next = cursor(i, hi)
				break
			}
			skip := 0
			if i == lo {
				skip = offset
			}
			wanted := max(utf8.RuneCountInString(matching[i].text)-skip, 0)
			if cap != nil {
				wanted = min(wanted, *cap)
				if len(page) > 0 && wanted > remaining {
					next = cursor(i, hi)
					break
				}
			}
			value, part := historyTakeMessage(matching[i], skip, min(wanted, remaining))
			added, err := add(value)
			if err != nil {
				return nil, err
			}
			if !added {
				next = cursor(i, hi)
				break
			}
			remaining -= utf8.RuneCountInString(part.text)
			if part.nextOffset != nil && cap == nil {
				next = append(cursor(i, hi), jsonvalue.Member{Key: "offset", Value: *part.nextOffset})
				break
			}
		}
	}
	result.Set("messages", page)
	result.Set("next", next)
	result.Set("earlier", earlier)
	return result, nil
}
