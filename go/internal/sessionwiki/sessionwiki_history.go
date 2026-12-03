// Port of mj-sessionwiki/src/sessionwiki/history.rs.
//
// Bounded, read-only history operations for target-side MCP clients.
//
// JSON values are built in acp-go's jsonvalue representation (`any`). The
// module's functions carry the module name, since resolve, query, limit and
// blame would say nothing in this flat package.

package sessionwiki

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// historyWork is Rust's `Work`: one request's query, run under a budget.
type historyWork func(request *core.HistoryRequest, budget *historyQueryBudget, callerSessionID *string) (any, error)

// historyExecuteWith is Rust's `execute_with`: HistoryExecute with its
// permits and work given. A full-text query waits for a tokenizer migration
// before it takes one of the shared permits, so waiting searches never
// starve the other tools.
func historyExecuteWith(ctx context.Context, permits chan struct{}, request core.HistoryRequest, callerSessionID *string, work historyWork) core.HistoryResult {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs execute_with")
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
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs execute")
}

// historyQueryBudget is what stops a query: its deadline, or the caller
// going away. SQLite polls both between VM steps, so the blocking work frees
// its permit when either fires instead of finishing work nobody will read.
// Rust's CancelOnDrop, which sets cancel when the waiting future is dropped,
// is the caller's context ending in historyRunBounded.
type historyQueryBudget struct {
	cancel   *atomic.Bool
	deadline time.Time
}

// install makes conn abort its running statement once the budget is spent.
func (b *historyQueryBudget) install(conn *store.Connection) error {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs QueryBudget::install")
}

// historyRunBounded is Rust's `run_bounded`: run work as blocking work under
// one of permits. The deadline starts once the permit is held, so time spent
// queueing never shortens the query. The work owns the permit and returns it
// the moment work returns, which SQLite forces at the deadline or when ctx
// ends.
func historyRunBounded[T any](ctx context.Context, permits chan struct{}, timeout time.Duration, work func(historyQueryBudget) (T, error)) (T, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs run_bounded")
}

// historyWasInterrupted is whether err is SQLite's OperationInterrupted.
func historyWasInterrupted(err error) bool {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs was_interrupted")
}

// sessionLookup is how a session id from a client resolves (Rust enum
// SessionLookup). Only sessionLookupResolved has a transcript to read; every
// other variant says what the client can do next.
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
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs AmbiguousSession::of")
}

func historyChildReportDir(childSessionID string) *string {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs child_report_dir")
}

func historyChildNotIndexed(input string, pointer *childPointer) sessionLookup {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs child_not_indexed")
}

// historyResolveLookup is Rust's `resolve_lookup`: resolve id (a Mjolnir id
// or prefix, or a native UUID) to one visible indexed session. A sub-agent
// never resolves, and a child id never hides a top-level session: children
// are consulted only when no visible row matched.
func historyResolveLookup(conn store.Queryer, id string, visibility *queryVisibility) (sessionLookup, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs resolve_lookup")
}

// historyResolve is Rust's `resolve`: the one visible session id names, or
// an error saying what to do instead.
func historyResolve(conn store.Queryer, id string, visibility *queryVisibility) (*brokksessionwiki.SessionRow, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs resolve")
}

// historyLimit is Rust's `limit`: a page size within 1..=100.
func historyLimit(value int) int { return min(max(value, 1), 100) }

// historyBudget is Rust's `budget`: a character budget within 1..=64000.
func historyBudget(value int) int { return min(max(value, 1), 64_000) }

// historyQuery is Rust's `query`: one request against the readable index,
// wrapped with the index state and the coverage note.
func historyQuery(request *core.HistoryRequest, budget *historyQueryBudget, callerSessionID *string) (any, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs query")
}

// historyQueryInFor is Rust's `query_in_for`: one request against an open
// index, on behalf of callerSessionID.
func historyQueryInFor(conn store.Queryer, request *core.HistoryRequest, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache, callerSessionID *string) (any, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs query_in_for")
}

// historyReadsFullText: only the full-text tools read the FTS table, so
// only they wait for a tokenizer migration. The rest work on a trigram index
// at once.
func historyReadsFullText(request *core.HistoryRequest) bool {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs reads_full_text")
}

// historyWaitForTokenizerMigration waits until the index leaves the trigram
// tokenizer, polling with a short blocking probe so no goroutine or
// transaction is held across the sleep.
func historyWaitForTokenizerMigration(ctx context.Context, timeout time.Duration) error {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs wait_for_tokenizer_migration")
}

// historyRunQuery is Rust's `run_query`: one request against an open index
// under one query's visibility.
func historyRunQuery(conn store.Queryer, request *core.HistoryRequest, visibility *queryVisibility, callerSessionID *string) (any, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs run_query")
}

// historyReadPage is Rust's `read_page`: one page of a session's messages
// within count messages and chars characters. role nil reads every role.
func historyReadPage(sessionID string, messages []indexedMessage, start int, offset int, role *string, count int, chars int) any {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs read_page")
}

// historyBlame is Rust's `blame`: the sessions Git blame evidence attributes
// each run of lines to.
func historyBlame(conn store.Queryer, evidence *core.BlameEvidence, visibility *queryVisibility) (any, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs blame")
}
