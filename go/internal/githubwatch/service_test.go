// Port of mj-github-watch/src/service.rs's tests and test-only items.

package githubwatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// pollRepositoryTimelines polls without an anonymous fallback (Rust's
// test-only poll_repository_timelines).
func pollRepositoryTimelines(ctx context.Context, owner, repo string, api *githubAPI, activeWorkersByOwner map[string][]string) error {
	return pollRepositoryTimelinesWithFallback(ctx, owner, repo, api, nil, activeWorkersByOwner)
}

// pollCycle is Rust's test-only poll_cycle: one cycle that remembers no feed
// failures.
func pollCycle(ctx context.Context, host GithubWatchHost, snapshot GithubWatchSnapshot) error {
	return pollCycleWithBackoff(ctx, host, snapshot, map[ownerRepo]feedFailure{}, nil)
}

// alwaysEnabledPollControl is Rust's test-only PollControl::always_enabled.
func alwaysEnabledPollControl() pollControl {
	return newPollControl(func() bool { return true })
}

// newGithubAPI is Rust's test-only GithubApi::new.
func newGithubAPI(base string, token *string) (*githubAPI, error) {
	return newGithubAPIWithControl(base, token, alwaysEnabledPollControl())
}

const isolatedChildEnv = "MJ_GITHUB_WATCH_INTEGRATION_CHILD"

func ptr[T any](value T) *T { return &value }

// must is a fixture step's value; a failed step fails the test.
func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func mustNil(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertEqual[T comparable](t *testing.T, got, want T, message ...any) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", fmt.Sprint(message...), got, want)
	}
}

func assertTrue(t *testing.T, condition bool, message ...any) {
	t.Helper()
	if !condition {
		t.Fatal(message...)
	}
}

func repoCursor(t *testing.T) store.GithubRepoCursor {
	t.Helper()
	return must(store.GithubRepoCursorFor("acme", "repo"))
}

func parseTimestamp(t *testing.T, timestamp string) time.Time {
	t.Helper()
	parsed, ok := core.ParseChronoRFC3339(timestamp)
	if !ok {
		t.Fatalf("invalid timestamp %q", timestamp)
	}
	return parsed
}

// secondsTimestamp is chrono's `to_rfc3339_opts(SecondsFormat::Secs, true)`
// of a UTC time.
func secondsTimestamp(at time.Time) string {
	return at.UTC().Format("2006-01-02T15:04:05Z07:00")
}

// secondTicks is Rust's `start + chrono::Duration::seconds(seconds)` at second
// resolution, written as the tests' `at` closures write it.
func secondTicks(start time.Time) func(seconds int64) string {
	return func(seconds int64) string {
		return secondsTimestamp(start.Add(time.Duration(seconds) * time.Second))
	}
}

// nextWholeSecond is `DateTime::from_timestamp(parsed.timestamp() + 1, 0)`.
func nextWholeSecond(t *testing.T, timestamp string) time.Time {
	t.Helper()
	return time.Unix(parseTimestamp(t, timestamp).Unix()+1, 0).UTC()
}

// runIsolatedChild runs the test alone in a child of this test binary with
// its own store; it is true in that child.
func runIsolatedChild(t *testing.T) bool {
	t.Helper()
	if _, ok := os.LookupEnv(isolatedChildEnv); ok {
		return true
	}
	root := t.TempDir()
	targets.NewIsolatedTest(targets.TestName("mj_github_watch::service::tests", t.Name())).
		Env(isolatedChildEnv, "1").
		IsolatedStore(root).
		Run(t)
	return false
}

func installIsolatedTestWriter(t *testing.T) {
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	})
}

// jsonValueOf is the value serde_json holds for a Go test fixture.
func jsonValueOf(t *testing.T, value any) any {
	t.Helper()
	encoded := must(jsonvalue.Marshal(value))
	return must(jsonvalue.Parse(encoded))
}

func writeJSON(w http.ResponseWriter, value any) {
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encoded)
}

func githubItem(id, number uint64, title, createdAt string, pullRequest bool) map[string]any {
	item := map[string]any{
		"id":         id,
		"number":     number,
		"title":      title,
		"repository": map[string]any{"full_name": "acme/repo"},
		"body":       "item body",
		"user":       map[string]any{"login": "author"},
		"html_url":   fmt.Sprintf("https://github.com/acme/repo/issues/%d", number),
		"created_at": createdAt,
		"updated_at": createdAt,
	}
	if pullRequest {
		item["pull_request"] = map[string]any{"url": "https://api.github.com/repos/acme/repo/pulls/3"}
		item["html_url"] = fmt.Sprintf("https://github.com/acme/repo/pull/%d", number)
	}
	return item
}

func parsedGithubItem(t *testing.T, item map[string]any) store.GithubSeenItem {
	t.Helper()
	parsed, ok := parseGithubItem(jsonValueOf(t, item))
	if !ok {
		t.Fatal("fixture is not a GitHub item")
	}
	return parsed
}

type commentQuery struct {
	number uint64
	since  string
}

type feedMove struct {
	request   int
	index     int
	updatedAt string
}

type bulkFeedMove struct {
	after     int
	indices   []int
	updatedAt string
}

type timelineEvent struct {
	target uint64
	event  map[string]any
}

// fakeGithub is the GitHub REST API the watcher polls in these tests.
type fakeGithub struct {
	t  *testing.T
	mu sync.Mutex

	items              []map[string]any
	timelines          map[uint64][]map[string]any
	reviewComments     map[uint64][]map[string]any
	commentQueries     []commentQuery
	fail               map[uint64]bool
	gone               map[uint64]bool
	feedQueries        []map[string]string
	timelineRequests   []uint64
	observedAt         *string
	moveAfterFeed      *feedMove
	timelineAfterRead  *timelineEvent
	bulkMovesAfterFeed []bulkFeedMove
	failFeedRequest    *int
	pulls              map[uint64]any
	pullRequests       []uint64
	itemRequests       []uint64
}

func newFakeGithub(t *testing.T) *fakeGithub {
	return &fakeGithub{
		t:              t,
		timelines:      map[uint64][]map[string]any{},
		reviewComments: map[uint64][]map[string]any{},
		fail:           map[uint64]bool{},
		gone:           map[uint64]bool{},
		pulls:          map[uint64]any{},
	}
}

// flatQuery is axum's Query<HashMap<String, String>>: the last value of
// each name.
func flatQuery(r *http.Request) map[string]string {
	query := map[string]string{}
	for name, values := range r.URL.Query() {
		query[name] = values[len(values)-1]
	}
	return query
}

// pageOf is `.skip((page - 1) * ITEMS_PER_PAGE).take(ITEMS_PER_PAGE)`.
func pageOf[T any](values []T, query map[string]string) []T {
	page, err := strconv.Atoi(query["page"])
	if err != nil {
		panic(err)
	}
	start := min((page-1)*itemsPerPage, len(values))
	// Never nil: an empty page is `[]`, as Rust's empty Vec.
	return append([]T{}, values[start:min(start+itemsPerPage, len(values))]...)
}

func pathNumber(r *http.Request) uint64 {
	number, err := strconv.ParseUint(r.PathValue("number"), 10, 64)
	if err != nil {
		panic(err)
	}
	return number
}

func (f *fakeGithub) issues(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	query := flatQuery(r)
	f.feedQueries = append(f.feedQueries, query)
	if f.failFeedRequest != nil && *f.failFeedRequest == len(f.feedQueries) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	for name, want := range map[string]string{"state": "all", "sort": "updated", "direction": "asc"} {
		if query[name] != want {
			f.t.Errorf("issues query %s: got %q, want %q", name, query[name], want)
		}
	}
	var items []map[string]any
	for _, item := range f.items {
		// GitHub's `since` includes items updated at exactly that time.
		if !timestampPrecedes(item["updated_at"].(string), query["since"]) {
			items = append(items, item)
		}
	}
	slices.SortStableFunc(items, func(a, b map[string]any) int {
		return strings.Compare(a["updated_at"].(string), b["updated_at"].(string))
	})
	// Encode before the moves below change the items.
	encoded, err := jsonvalue.Marshal(pageOf(items, query))
	if err != nil {
		panic(err)
	}
	if f.moveAfterFeed != nil && f.moveAfterFeed.request == len(f.feedQueries) {
		f.items[f.moveAfterFeed.index]["updated_at"] = f.moveAfterFeed.updatedAt
		f.moveAfterFeed = nil
	}
	request := len(f.feedQueries)
	moves := f.bulkMovesAfterFeed
	f.bulkMovesAfterFeed = nil
	for _, move := range moves {
		if move.after == request {
			for _, index := range move.indices {
				f.items[index]["updated_at"] = move.updatedAt
			}
		} else {
			f.bulkMovesAfterFeed = append(f.bulkMovesAfterFeed, move)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encoded)
}

func (f *fakeGithub) item(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	number := pathNumber(r)
	f.itemRequests = append(f.itemRequests, number)
	if f.fail[number] {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	for _, item := range f.items {
		if itemNumber, ok := item["number"].(uint64); ok && itemNumber == number {
			writeJSON(w, item)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

func (f *fakeGithub) timeline(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	number := pathNumber(r)
	f.timelineRequests = append(f.timelineRequests, number)
	if f.fail[number] {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if f.gone[number] {
		w.WriteHeader(http.StatusGone)
		return
	}
	values := pageOf(f.timelines[number], flatQuery(r))
	if f.observedAt != nil {
		at, ok := core.ParseChronoRFC3339(*f.observedAt)
		if !ok {
			panic("invalid observed time")
		}
		w.Header().Set("Date", at.UTC().Format(http.TimeFormat))
	}
	writeJSON(w, values)
	// Make a new event visible only after taking this response snapshot.
	if f.timelineAfterRead != nil {
		f.timelines[f.timelineAfterRead.target] = append(f.timelines[f.timelineAfterRead.target], f.timelineAfterRead.event)
		f.timelineAfterRead = nil
	}
}

func (f *fakeGithub) pull(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	number := pathNumber(r)
	f.pullRequests = append(f.pullRequests, number)
	pull, ok := f.pulls[number]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeJSON(w, pull)
}

func (f *fakeGithub) reviewCommentsHandler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	number := pathNumber(r)
	query := flatQuery(r)
	f.commentQueries = append(f.commentQueries, commentQuery{number: number, since: query["since"]})
	var comments []map[string]any
	for _, comment := range f.reviewComments[number] {
		if timestampPrecedes(query["since"], comment["updated_at"].(string)) {
			comments = append(comments, comment)
		}
	}
	writeJSON(w, pageOf(comments, query))
}

func startFakeGithub(t *testing.T, fake *fakeGithub) (*githubAPI, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues", fake.issues)
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", fake.item)
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}/timeline", fake.timeline)
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}/comments", fake.reviewCommentsHandler)
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}", fake.pull)
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"login": "watcher-bot"})
	})
	server := httptest.NewServer(mux)
	base := server.URL
	return must(newGithubAPI(base, &base)), server
}

func decodeMailboxEvent(t *testing.T, encoded string) core.MailboxEvent {
	t.Helper()
	var event core.MailboxEvent
	mustNil(t, json.Unmarshal([]byte(encoded), &event))
	return event
}

func seenItems(t *testing.T) []store.GithubSeenItem {
	t.Helper()
	return must(store.LoadGithubSeenItems("acme", "repo"))
}

func pendingMailboxEvents(t *testing.T, limit int) []store.MailboxOutboxEntry {
	t.Helper()
	return must(store.PendingMailboxEvents(limit))
}

func TestGithubRateLimitDeadlineIsSharedAfterFailedRequests(t *testing.T) {
	var accepted atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /retry-after", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.Header().Set("x-ratelimit-remaining", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	mux.HandleFunc("GET /reset", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("x-ratelimit-reset", strconv.FormatInt(time.Now().Unix()+2, 10))
		w.Header().Set("x-ratelimit-remaining", "0")
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("GET /ok", func(w http.ResponseWriter, _ *http.Request) {
		accepted.Add(1)
		writeJSON(w, map[string]any{"ok": true})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	for _, limit := range []struct{ path, token string }{
		{"retry-after", "watch-rate-retry-after-test-token"},
		{"reset", "watch-rate-reset-test-token"},
	} {
		limitedAPI := must(newGithubAPI(server.URL, ptr(limit.token)))
		_, err := limitedAPI.getJSON(context.Background(), limit.path, nil)
		assertTrue(t, err != nil, limit.path, " must fail")
		secondRepositoryAPI := must(newGithubAPI(server.URL, ptr(limit.token)))
		blocked, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		_, err = secondRepositoryAPI.getJSON(blocked, "ok", nil)
		cancel()
		assertTrue(t, errors.Is(err, context.DeadlineExceeded), "the credential deadline must block requests: ", err)
		assertEqual(t, accepted.Load(), 0)
		expires, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err = secondRepositoryAPI.getJSON(expires, "ok", nil)
		cancel()
		if err != nil {
			t.Fatalf("rate-limit deadline expires: %v", err)
		}
		assertEqual(t, accepted.Load(), 1)
		accepted.Store(0)
	}
}

func TestGithubAPIBaseAllowsPlainHTTPOnlyForLoopbackHosts(t *testing.T) {
	_, err := newGithubAPI("http://example.com", ptr("secret"))
	assertTrue(t, err != nil, "plain HTTP to a remote host must be refused")
	for _, base := range []string{"http://127.0.0.1:1234", "http://localhost:1234", "https://api.github.com"} {
		_, err := newGithubAPI(base, nil)
		assertTrue(t, err == nil, base, ": ", err)
	}
}

// Hard-won: review f2c1683: an item moving between offset pages hid its neighbor.
// countingCredentialHost counts the credentials asked for a repository.
type countingCredentialHost struct{ credentials atomic.Int64 }

func (*countingCredentialHost) GithubWatchSnapshot() GithubWatchSnapshot {
	panic("unreachable")
}

func (*countingCredentialHost) GithubEventsEnabled() bool { return true }

func (*countingCredentialHost) GithubTokenForSession(context.Context, string) (*string, error) {
	return nil, nil
}

func (h *countingCredentialHost) GithubTokenForRepository(context.Context, string, string, string) (*string, error) {
	h.credentials.Add(1)
	return ptr("test-token"), nil
}

// Hard-won: #1741: renamed repository feeds failed on every poll.
func TestRedirectedFeedPreservesKeyRefusesOtherOriginAndBacksOff(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	var stolen atomic.Int64
	otherMux := http.NewServeMux()
	otherMux.HandleFunc("GET /stolen", func(w http.ResponseWriter, _ *http.Request) {
		stolen.Add(1)
		writeJSON(w, []any{})
	})
	other := httptest.NewServer(otherMux)
	defer other.Close()
	otherURL := other.URL + "/stolen"
	var failures, metadataRequests atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/acme/old/issues", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/repositories/123/issues", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /repositories/123/issues", func(w http.ResponseWriter, _ *http.Request) {
		item := githubItem(42, 42, "renamed", time.Now().UTC().Format("2006-01-02T15:04:05.999999999-07:00"), false)
		item["repository"] = map[string]any{"full_name": "acme/new"}
		writeJSON(w, []any{item})
	})
	mux.HandleFunc("GET /repositories/123", func(w http.ResponseWriter, _ *http.Request) {
		metadataRequests.Add(1)
		writeJSON(w, map[string]any{"full_name": "acme/new"})
	})
	mux.HandleFunc("GET /repos/acme/cross/issues", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherURL, http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /repos/acme/fail/issues", func(w http.ResponseWriter, _ *http.Request) {
		failures.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	base := server.URL
	api := must(newGithubAPI(base, ptr("secret")))
	cursor := must(store.GithubRepoCursorFor("acme", "old"))
	mustNil(t, recordRepository(context.Background(), "acme", "old", &cursor, api))
	assertEqual(t, len(must(store.LoadGithubSeenItems("acme", "old"))), 1)
	assertTrue(t, len(must(store.LoadGithubSeenItems("acme", "new"))) == 0)
	_, err := api.getJSON(context.Background(), "repos/acme/cross/issues", nil)
	assertTrue(t, err != nil && strings.Contains(err.Error(), "refused GitHub redirect"), err)
	assertEqual(t, stolen.Load(), 0)
	assertEqual(t, metadataRequests.Load(), 0)
	original := must(url.Parse(base + "/repos/acme/old/issues"))
	destination := must(url.Parse(base + "/repositories/123/issues"))
	_, _, name, ok := repositoryRedirectIdentity(original, destination, jsonValueOf(t, []any{map[string]any{"repository": map[string]any{"full_name": "acme/new"}}}))
	assertTrue(t, ok)
	assertEqual(t, name, "acme/new")
	_, _, name, ok = repositoryRedirectIdentity(original, destination, jsonValueOf(t, []any{}))
	assertTrue(t, ok)
	assertEqual(t, name, "repository ID 123")
	session := store.TestSession("backoff", "project")
	session.State = core.SessionStateRunning
	withProjectRepo(&session, "acme", "fail")
	mustNil(t, store.SaveSession(&session))
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	config := core.DefaultGithubWatchConfig()
	config.APIBase = base
	host := &countingCredentialHost{}
	retries := map[ownerRepo]feedFailure{}
	poll := func(config core.GithubWatchConfig) {
		t.Helper()
		mustNil(t, pollCycleWithBackoff(context.Background(), host,
			GithubWatchSnapshot{Enabled: true, Config: config, State: state}, retries, nil))
	}
	poll(config)
	poll(config)
	assertEqual(t, failures.Load(), 1)
	assertEqual(t, host.credentials.Load(), 1)
	key := ownerRepo{Owner: "acme", Repo: "fail"}
	expire := func(count uint32) {
		failure := retries[key]
		failure.count = count
		failure.deadline = time.Now()
		retries[key] = failure
	}
	expire(retries[key].count)
	started := time.Now()
	poll(config)
	finished := time.Now()
	assertEqual(t, retries[key].count, 2)
	assertTrue(t, !retries[key].deadline.Before(started.Add(120*time.Second)) && !retries[key].deadline.After(finished.Add(120*time.Second)))
	expire(100)
	started = time.Now()
	poll(config)
	finished = time.Now()
	assertTrue(t, !retries[key].deadline.Before(started.Add(15*time.Minute)) && !retries[key].deadline.After(finished.Add(15*time.Minute)))
	changed := config
	changed.IntervalSeconds = config.IntervalSeconds + 1
	poll(changed)
	assertEqual(t, failures.Load(), 4)
	assertEqual(t, retries[key].count, 1)
}

func TestWatcherKeysetRecordingKeepsItemsMovingBetweenPages(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	cursor := repoCursor(t)
	start := parseTimestamp(t, cursor.UpdatedAt)
	fake := newFakeGithub(t)
	fake.mu.Lock()
	for n := uint64(1); n <= 201; n++ {
		fake.items = append(fake.items, githubItem(n, n, "synthetic",
			core.FormatChronoRFC3339(start.Add(time.Duration(n)*time.Second)), false))
	}
	fake.moveAfterFeed = &feedMove{request: 1, index: 0, updatedAt: core.FormatChronoRFC3339(start.Add(300 * time.Second))}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	mustNil(t, recordRepository(context.Background(), "acme", "repo", &cursor, api))
	seen := seenItems(t)
	assertEqual(t, len(seen), 201)
	assertTrue(t, slices.ContainsFunc(seen, func(item store.GithubSeenItem) bool { return item.Number == 101 }),
		"the moving item's neighbor must not be skipped")
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, query := range fake.feedQueries {
		assertEqual(t, query["page"], "1")
	}
}

// Hard-won: 5f5e74082: an inclusive `since` refetched a full page straddling two seconds and stopped.
func TestWatcherPagesPastAFullPageThatStraddlesTwoSeconds(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	cursor := repoCursor(t)
	at := secondTicks(nextWholeSecond(t, cursor.UpdatedAt))
	fake := newFakeGithub(t)
	fake.mu.Lock()
	for n := uint64(1); n <= 200; n++ {
		item := githubItem(n, n, "synthetic", at(1), false)
		if n <= 50 {
			item["updated_at"] = at(1)
		} else {
			item["updated_at"] = at(2)
		}
		fake.items = append(fake.items, item)
	}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	mustNil(t, recordRepository(context.Background(), "acme", "repo", &cursor, api))
	assertEqual(t, len(seenItems(t)), 200)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	assertEqual(t, len(fake.feedQueries), 3)
}

type reconciliationRecovery int

const (
	reconciliationRecoveryOldBacklog reconciliationRecovery = iota
	reconciliationRecoveryLongPause
	reconciliationRecoveryFailedPass
)

func checkReconciliationCheckpointRecovery(t *testing.T, scenario reconciliationRecovery) {
	installIsolatedTestWriter(t)
	creator := store.TestSession("creator", "project")
	mustNil(t, store.SaveSession(&creator))
	now := time.Unix(time.Now().Unix(), 0).UTC()
	origin := now.Add(-4 * time.Hour)
	at := secondTicks(origin)
	var tiedAt, movedAt string
	var readAt time.Time
	var prefixCount int
	switch scenario {
	case reconciliationRecoveryOldBacklog:
		tiedAt, movedAt, readAt, prefixCount = at(3600), at(14400), now, 0
	case reconciliationRecoveryLongPause:
		tiedAt, movedAt, readAt, prefixCount = at(1), at(2), origin.Add(10802*time.Second), 0
	case reconciliationRecoveryFailedPass:
		tiedAt, movedAt, readAt, prefixCount = at(5400), at(5401), origin.Add(3*time.Hour), 100
	}
	repoCursor(t)
	mustNil(t, store.SeedGithubRepoStart("acme", "repo", at(0)))
	cursor := repoCursor(t)
	item := parsedGithubItem(t, githubItem(201, 201, "synthetic", tiedAt, false))
	watch := registration("acme", "repo", &creator, 0, item, store.GithubSubscriptionRoleCreator, tiedAt, nil)
	must(store.CommitGithubWatchRegistration(watch))
	fake := newFakeGithub(t)
	fake.mu.Lock()
	// Distinct prefix times let the failing pass commit a useful checkpoint
	// before the timestamp tie containing the skipped item.
	for n := 0; n < prefixCount; n++ {
		fake.items = append(fake.items, githubItem(uint64(1000+n), uint64(1000+n), "prefix", at(int64(3600+n)), false))
	}
	for n := uint64(1); n <= 401; n++ {
		fake.items = append(fake.items, githubItem(n, n, "synthetic", tiedAt, false))
	}
	// Moves land after the tie's second and fourth offset pages. Without a
	// prefix, the first request jumps to the tie and the second rereads it.
	requestOffset := 2
	if prefixCount == 0 {
		requestOffset = 1
	}
	var moved []int
	for index := prefixCount + 1; index < prefixCount+101; index++ {
		moved = append(moved, index)
	}
	fake.bulkMovesAfterFeed = []bulkFeedMove{
		{after: 2 + requestOffset, indices: []int{prefixCount}, updatedAt: movedAt},
		{after: 4 + requestOffset, indices: moved, updatedAt: movedAt},
	}
	fake.observedAt = ptr(core.FormatChronoRFC3339(readAt.Add(30 * time.Second)))
	fake.timelines[201] = []map[string]any{{"event": "commented", "id": 201, "created_at": tiedAt,
		"user": map[string]any{"login": "other"}, "body": "recovered activity"}}
	fake.mu.Unlock()
	feedQueries := func() []map[string]string {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return slices.Clone(fake.feedQueries)
	}
	failFeedRequest := func(request *int) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.failFeedRequest = request
	}
	hasItem201 := func(items []store.GithubSeenItem) bool {
		return slices.ContainsFunc(items, func(item store.GithubSeenItem) bool { return item.Number == 201 })
	}
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	ctx := context.Background()
	mustNil(t, recordRepository(ctx, "acme", "repo", &cursor, api))
	seen := seenItems(t)
	assertEqual(t, len(seen), prefixCount+400)
	assertTrue(t, !hasItem201(seen))
	mustNil(t, pollRepositoryTimelines(ctx, "acme", "repo", api, map[string][]string{}))
	fake.mu.Lock()
	timelineRequests := len(fake.timelineRequests)
	fake.mu.Unlock()
	assertEqual(t, timelineRequests, 0)
	mainCursor := repoCursor(t)
	assertEqual(t, mainCursor.UpdatedAt, movedAt)
	assertEqual(t, mainCursor.ReconciledThrough, at(0))
	if scenario == reconciliationRecoveryFailedPass {
		failFeedRequest(ptr(len(feedQueries()) + 2))
		err := reconcileRepository(ctx, "acme", "repo", api, readAt)
		assertTrue(t, err != nil && strings.Contains(err.Error(), "503"), "error ", err)
		interrupted := repoCursor(t)
		assertEqual(t, interrupted.UpdatedAt, movedAt)
		assertEqual(t, interrupted.ReconciledThrough, at(3699))
		assertTrue(t, !hasItem201(seenItems(t)))
		requests := len(feedQueries())
		failFeedRequest(nil)
		mustNil(t, reconcileRepository(ctx, "acme", "repo", api, readAt.Add(3599*time.Second)))
		assertEqual(t, len(feedQueries()), requests)
		assertEqual(t, repoCursor(t).ReconciledThrough, interrupted.ReconciledThrough)
		readAt = readAt.Add(time.Hour)
		mustNil(t, reconcileRepository(ctx, "acme", "repo", api, readAt))
		assertEqual(t, feedQueries()[requests]["since"], overlapTimestamp(interrupted.ReconciledThrough))
	} else {
		// A new reader and a much later clock model catch-up or process restart.
		mustNil(t, reconcileRepository(ctx, "acme", "repo", api, readAt))
	}
	seen = seenItems(t)
	assertEqual(t, len(seen), prefixCount+401)
	assertTrue(t, hasItem201(seen))
	reconciled := repoCursor(t)
	assertEqual(t, reconciled.UpdatedAt, movedAt)
	expectedThrough := movedAt
	if scenario == reconciliationRecoveryOldBacklog {
		expectedThrough = at(10800)
	}
	reconciledMs, reconciledOK := timestampMillis(reconciled.ReconciledThrough)
	expectedMs, expectedOK := timestampMillis(expectedThrough)
	assertTrue(t, reconciledOK == expectedOK && reconciledMs == expectedMs,
		"reconciled through ", reconciled.ReconciledThrough, ", want ", expectedThrough)
	assertTrue(t, !timestampPrecedes(core.FormatChronoRFC3339(readAt.Add(-time.Hour)), reconciled.ReconciledThrough))
	mustNil(t, pollRepositoryTimelines(ctx, "acme", "repo", api, map[string][]string{}))
	events := pendingMailboxEvents(t, 100)
	assertEqual(t, len(events), 1)
	assertTrue(t, strings.Contains(events[0].EventKey, "#201:comment:201"), events[0].EventKey)
	if scenario == reconciliationRecoveryFailedPass {
		// A full tied page can commit exactly the upper bound before its
		// remaining offset pages fail. Equality must not abandon that tie.
		failFeedRequest(ptr(len(feedQueries()) + 2))
		readAt = readAt.Add(time.Hour)
		assertTrue(t, reconcileRepository(ctx, "acme", "repo", api, readAt) != nil, "the failing pass must fail")
		partialTie := repoCursor(t)
		assertEqual(t, partialTie.ReconciledThrough, partialTie.UpdatedAt)
		requests := len(feedQueries())
		failFeedRequest(nil)
		readAt = readAt.Add(time.Hour)
		mustNil(t, reconcileRepository(ctx, "acme", "repo", api, readAt))
		queries := feedQueries()
		assertTrue(t, len(queries) >= requests+2, "requests ", len(queries))
		assertEqual(t, queries[requests]["since"], overlapTimestamp(partialTie.ReconciledThrough))
	}
}

// Hard-won: review f2c1683: a catch-up tie was already older than the trailing window.
func TestWatcherReconciliationRecoversSkipsInThreeHourOldBacklog(t *testing.T) {
	if runIsolatedChild(t) {
		checkReconciliationCheckpointRecovery(t, reconciliationRecoveryOldBacklog)
	}
}

// Hard-won: review f2c1683: a skipped item aged out while the repository was paused.
func TestWatcherReconciliationRecoversSkipsAfterAThreeHourPause(t *testing.T) {
	if runIsolatedChild(t) {
		checkReconciliationCheckpointRecovery(t, reconciliationRecoveryLongPause)
	}
}

// Hard-won: review f2c1683: a failed pass lost the next hour's recovery opportunity.
func TestWatcherReconciliationResumesFailedPassFromDurableCheckpoint(t *testing.T) {
	if runIsolatedChild(t) {
		checkReconciliationCheckpointRecovery(t, reconciliationRecoveryFailedPass)
	}
}

// subscribeHost is the daemon a subscription test runs against: one state, one
// configuration, and a switch for GitHub events.
type subscribeHost struct {
	state   core.StateState
	config  core.GithubWatchConfig
	enabled bool
}

func (h *subscribeHost) GithubWatchSnapshot() GithubWatchSnapshot {
	return GithubWatchSnapshot{Enabled: h.enabled, Config: h.config, State: h.state}
}

func (h *subscribeHost) GithubEventsEnabled() bool { return h.enabled }

func (*subscribeHost) GithubTokenForSession(context.Context, string) (*string, error) {
	return ptr("test-token"), nil
}

func (*subscribeHost) GithubTokenForRepository(context.Context, string, string, string) (*string, error) {
	return ptr("test-token"), nil
}

func TestSubscribeHydratesAndRegistersWithoutDemotingCreator(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	ctx := context.Background()
	session := store.TestSession("subscribe", "project")
	withProjectRepo(&session, "acme", "repo")
	mustNil(t, store.SaveSession(&session))
	fake := newFakeGithub(t)
	fake.mu.Lock()
	fake.items = append(fake.items,
		githubItem(42, 42, "PR", "2020-01-01T00:00:00Z", true),
		githubItem(43, 43, "Issue", "2020-01-01T00:00:00Z", false))
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	host := &subscribeHost{state: state, config: config, enabled: true}
	for _, target := range []string{
		"https://github.com/Acme/Repo/pull/42",
		"https://github.com/Acme/Repo/pull/42/files",
		"https://github.com/Acme/Repo/pull/42#issuecomment-99",
		"https://github.com/Acme/Repo/pull/42/",
		"Acme/Repo#42",
		"#42",
		"42",
	} {
		result := must(SubscribeSession(ctx, host, session.ID, target))
		assertTrue(t, result.Owner == "acme" && result.Repo == "repo" && result.Number == 42 && result.Kind == "pull_request",
			"subscribed ", target, " as ", result)
		assertTrue(t, result.SubscribedAt >= "2020-01-01T00:00:00Z", "subscribed at ", result.SubscribedAt)
	}
	_, err := SubscribeSession(ctx, host, session.ID, "https://github.com/Acme/Repo/pull/42 extra")
	assertTrue(t, err != nil, "a reference with trailing words subscribed")
	assertEqual(t, must(SubscribeSession(ctx, host, session.ID, "acme/repo#43")).Kind, "issue")
	watches := must(store.LoadGithubWatches("acme", "repo"))
	assertTrue(t, watches[0].RecordedUpdatedAt != nil, "the watch recorded no update time")
	subscriptions := githubSubscriptions(t, 42)
	assertEqual(t, subscriptions[0].Role, store.GithubSubscriptionRoleParticipant)
	fake.mu.Lock()
	fake.timelines[42] = []map[string]any{
		{"event": "commented", "id": 1, "created_at": "2020-01-02T00:00:00Z", "user": map[string]any{"login": "other"}, "body": "old"},
		{"event": "commented", "id": 2, "created_at": "2090-01-01T00:00:00Z", "user": map[string]any{"login": "other"}, "body": "new"},
		{"event": "closed", "id": 3, "created_at": "2090-01-01T00:00:01Z", "actor": map[string]any{"login": "other"}},
	}
	fake.pulls[42] = map[string]any{"merged_at": "2090-01-01T00:00:01Z"}
	fake.observedAt = ptr("2090-01-01T00:00:02Z")
	fake.mu.Unlock()
	seen, ok, err := store.LoadGithubSeenItem("acme", "repo", 42)
	mustNil(t, err)
	assertTrue(t, ok, "the subscribed item was not recorded")
	seen.UpdatedAt = "2090-01-01T00:00:01Z"
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", seen))
	mustNil(t, pollRepositoryTimelines(ctx, "acme", "repo", api, map[string][]string{}))
	events := pendingMailboxEvents(t, 100)
	assertEqual(t, len(events), 2)
	hasEvent := func(contains func(entry store.MailboxOutboxEntry) bool) bool {
		return slices.ContainsFunc(events, contains)
	}
	assertTrue(t, hasEvent(func(entry store.MailboxOutboxEntry) bool { return strings.Contains(entry.EventKey, "comment:2") }), "no new comment")
	assertTrue(t, hasEvent(func(entry store.MailboxOutboxEntry) bool { return strings.Contains(entry.EventJSON, "merged") }), "no merge")
	assertTrue(t, !hasEvent(func(entry store.MailboxOutboxEntry) bool { return strings.Contains(entry.EventKey, "comment:1") }),
		"a comment before the subscription was delivered")
	clear, ok, err := store.LoadSessionClearState(session.ID)
	mustNil(t, err)
	assertTrue(t, ok, "no clear state")
	item, ok, err := store.LoadGithubSeenItem("acme", "repo", 42)
	mustNil(t, err)
	assertTrue(t, ok, "no seen item")
	committed := must(store.CommitGithubWatchRegistration(registration(
		"acme", "repo", &session, clear.ClearOrdinal, item, store.GithubSubscriptionRoleCreator, "2020-01-01T00:00:00Z", nil)))
	assertTrue(t, committed, "the creator subscription was not saved")
	must(SubscribeSession(ctx, host, session.ID, "#42"))
	assertEqual(t, githubSubscriptions(t, 42)[0].Role, store.GithubSubscriptionRoleCreator)
	_, err = SubscribeSession(ctx, host, session.ID, "garbage #42 extra")
	assertTrue(t, err != nil, "garbage subscribed")
	_, err = SubscribeSession(ctx, host, session.ID, "acme/repo#999")
	assertTrue(t, err != nil && strings.Contains(err.Error(), "not found or is not accessible"), "a missing item: ", err)
	assertTrue(t, len(githubSubscriptions(t, 999)) == 0, "a missing item was subscribed")
	ambiguousState := state
	ambiguousSession := ambiguousState.Sessions.GetMut(session.ID)
	ambiguousSession.Project = nil
	ambiguous := &subscribeHost{state: ambiguousState, config: config, enabled: true}
	_, err = SubscribeSession(ctx, ambiguous, session.ID, "#42")
	assertTrue(t, err != nil && strings.Contains(err.Error(), "owner/repo#number"), "an ambiguous repository: ", err)
	// An origin repair on resume rewrites the repository's source and network
	// source and keeps the identity it was accepted with.
	repairedState := state
	repairedSession := repairedState.Sessions.GetMut(session.ID)
	withProjectRepo(repairedSession, "acme", "repo")
	repairedSession.Project.Identities["primary"] = core.RepositoryIdentityGithub{Owner: "acme", Repository: "old"}
	repairedSession.Project.NetworkSources["primary"] = core.NetworkGitSource{FetchURL: "https://github.com/acme/repo.git"}
	repaired := &subscribeHost{state: repairedState, config: config, enabled: true}
	result := must(SubscribeSession(ctx, repaired, session.ID, "#42"))
	assertTrue(t, result.Owner == "acme" && result.Repo == "repo", "a repaired origin subscribed ", result.Owner, "/", result.Repo)
	// A repair off GitHub leaves no GitHub repository to default to.
	repairedSession.Project.Bundle.Repositories[0].Github = nil
	repairedSession.Project.NetworkSources["primary"] = core.NetworkGitSource{FetchURL: "https://gitlab.example/acme/repo.git"}
	_, err = SubscribeSession(ctx, repaired, session.ID, "#42")
	assertTrue(t, err != nil && strings.Contains(err.Error(), "owner/repo#number"), "a repair off GitHub kept a default repository: ", err)
	_, err = SubscribeSession(ctx, host, session.ID, "acme/repo#42 acme/repo#43")
	assertTrue(t, err != nil, "two references subscribed")
	var childMetadata core.SubagentMetadata
	mustNil(t, json.Unmarshal([]byte(fmt.Sprintf(
		`{"kind":"worker","child_session_id":%q,"parent_session_id":"parent","task_name":"task","profile_id":"profile","working_directory":"","request_key":"key","created_at":"2020-01-01T00:00:00Z"}`,
		session.ID)), &childMetadata))
	childState := state
	childState.Subagents.Insert(session.ID, childMetadata)
	child := &subscribeHost{state: childState, config: config, enabled: true}
	_, err = SubscribeSession(ctx, child, session.ID, "42")
	assertTrue(t, err != nil && strings.Contains(err.Error(), "subagents"), "a sub-agent: ", err)
	disabled := &subscribeHost{state: state, config: config, enabled: false}
	_, err = SubscribeSession(ctx, disabled, session.ID, "42")
	assertTrue(t, err != nil, "a disabled watch subscribed")
	optedOutState := state
	optedOutState.Sessions.GetMut(session.ID).NoGithubEvents = true
	optedOut := &subscribeHost{state: optedOutState, config: config, enabled: true}
	_, err = SubscribeSession(ctx, optedOut, session.ID, "42")
	assertTrue(t, err != nil, "a session without GitHub events subscribed")
}

// sessionCredentialHost answers GithubTokenForSession with one token and
// counts the asks; its repository token is the secret that must never
// authorize a subscription.
type sessionCredentialHost struct {
	state        core.StateState
	config       core.GithubWatchConfig
	sessionToken *string
	sessionCalls atomic.Int64
}

func (h *sessionCredentialHost) GithubWatchSnapshot() GithubWatchSnapshot {
	return GithubWatchSnapshot{Enabled: true, Config: h.config, State: h.state}
}

func (*sessionCredentialHost) GithubEventsEnabled() bool { return true }

func (h *sessionCredentialHost) GithubTokenForSession(context.Context, string) (*string, error) {
	h.sessionCalls.Add(1)
	return h.sessionToken, nil
}

func (*sessionCredentialHost) GithubTokenForRepository(context.Context, string, string, string) (*string, error) {
	return ptr("repo-secret"), nil
}

func TestSubscribeUsesSessionCredentialsAndFallsBackOnlyForPublicItems(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	type request struct {
		repo string
		auth *string
	}
	var mu sync.Mutex
	var requests []request
	updatedAt := "2020-01-01T00:00:00Z"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}", func(w http.ResponseWriter, r *http.Request) {
		var auth *string
		if header := r.Header.Get("Authorization"); header != "" {
			auth = &header
		}
		repo := r.PathValue("repo")
		mu.Lock()
		requests = append(requests, request{repo: repo, auth: auth})
		updated := updatedAt
		mu.Unlock()
		number := pathNumber(r)
		switch {
		case (repo == "private" && auth != nil && *auth == "Bearer repo-secret") || (repo == "public" && auth == nil):
			item := githubItem(number, number, "visible", "2020-01-01T00:00:00Z", false)
			item["updated_at"] = updated
			writeJSON(w, item)
		case repo == "public" && auth != nil:
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mux.HandleFunc("GET /repos/{owner}/{repo}/issues/{number}/timeline", func(w http.ResponseWriter, r *http.Request) {
		var auth *string
		if header := r.Header.Get("Authorization"); header != "" {
			auth = &header
		}
		switch repo := r.PathValue("repo"); {
		case repo == "public" && auth == nil:
			writeJSON(w, []map[string]any{{
				"event":      "commented",
				"id":         777,
				"actor":      map[string]any{"login": "bob"},
				"body":       "public follow-up",
				"created_at": "2099-01-01T00:00:00Z",
				"html_url":   "https://github.com/acme/public/issues/12#issuecomment-777",
			}})
		case repo == "public" && auth != nil:
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	for _, check := range []struct {
		id       string
		disabled bool
	}{{"no-credentials", true}, {"scoped-token", false}} {
		session := store.TestSession(check.id, "project")
		session.NoGithubCredentials = check.disabled
		mustNil(t, store.SaveSession(&session))
		state := core.NewStateState()
		state.Sessions.Insert(check.id, session)
		config := core.DefaultGithubWatchConfig()
		config.APIBase = server.URL
		host := &sessionCredentialHost{state: state, config: config, sessionToken: ptr("wrong-scope")}
		_, err := SubscribeSession(context.Background(), host, check.id, "acme/private#11")
		assertTrue(t, err != nil && strings.Contains(err.Error(), "not found or is not accessible with this session's GitHub credentials"),
			"a private item outside the session's credential: ", err)
		assertTrue(t, len(githubSubscriptionsFor(t, "private", 11)) == 0, "a private item was subscribed")
		assertEqual(t, must(SubscribeSession(context.Background(), host, check.id, "acme/public#12")).Number, 12)
		wanted := int64(2)
		if check.disabled {
			wanted = 0
		}
		assertEqual(t, host.sessionCalls.Load(), wanted)
	}
	mu.Lock()
	assertTrue(t, !slices.ContainsFunc(requests, func(seen request) bool { return seen.auth != nil && *seen.auth == "Bearer repo-secret" }),
		"the repository's credential was sent")
	assertTrue(t, slices.ContainsFunc(requests, func(seen request) bool { return seen.repo == "public" && seen.auth == nil }),
		"no unauthenticated fallback")
	assertTrue(t, slices.ContainsFunc(requests, func(seen request) bool {
		return seen.repo == "public" && seen.auth != nil && *seen.auth == "Bearer wrong-scope"
	}), "the session's own credential was not tried first")
	updatedAt = "2099-01-01T00:00:00Z"
	mu.Unlock()
	// Subsequent watch polling uses repository credentials; when that token
	// is rejected on a public repo, polling must fall back anonymously so
	// notifications still arrive.
	live := store.TestSession("scoped-token", "project")
	live.State = core.SessionStateRunning
	pollState := core.NewStateState()
	pollState.Sessions.Insert(live.ID, live)
	pollConfig := core.DefaultGithubWatchConfig()
	pollConfig.APIBase = server.URL
	pollHost := &sessionCredentialHost{state: pollState, config: pollConfig, sessionToken: ptr("wrong-scope")}
	mustNil(t, pollCycle(context.Background(), pollHost, pollHost.GithubWatchSnapshot()))
	assertTrue(t, slices.ContainsFunc(pendingMailboxEvents(t, 100), func(entry store.MailboxOutboxEntry) bool {
		return entry.TargetSessionID == "scoped-token" && strings.Contains(entry.EventKey, "777")
	}), "the public follow-up was not delivered after the repository credential was refused")
	// Durable request timestamps are preserved across daemon handoff replay.
	replayed := must(SubscribeSessionAt(context.Background(), pollHost, "scoped-token", "acme/public#12", ptr(int64(1_700_000_000_999))))
	assertEqual(t, replayed.SubscribedAt, "2023-11-14T22:13:20Z")
}

// githubSubscriptionsFor is a repository's subscriptions to one item.
func githubSubscriptionsFor(t *testing.T, repo string, number int64) []store.GithubWatchSubscription {
	t.Helper()
	return must(store.LoadGithubWatchSubscriptions("acme", repo, number))
}

// testHost is the daemon the scan and poll tests run against.
type testHost struct{}

func (testHost) GithubWatchSnapshot() GithubWatchSnapshot {
	return GithubWatchSnapshot{Enabled: true, Config: core.DefaultGithubWatchConfig(), State: core.NewStateState()}
}

func (testHost) GithubEventsEnabled() bool { return true }

func (testHost) GithubTokenForSession(context.Context, string) (*string, error) {
	return ptr("test-token"), nil
}

func (testHost) GithubTokenForRepository(context.Context, string, string, string) (*string, error) {
	return ptr("test-token"), nil
}

// scopedHost records the repositories it is asked for credentials for and
// gives the right credential only for acme/backend.
type scopedHost struct {
	mu    sync.Mutex
	calls []ownerRepo
}

func (*scopedHost) GithubWatchSnapshot() GithubWatchSnapshot { return testHost{}.GithubWatchSnapshot() }

func (*scopedHost) GithubEventsEnabled() bool { return true }

func (*scopedHost) GithubTokenForSession(context.Context, string) (*string, error) {
	return ptr("test-token"), nil
}

func (h *scopedHost) GithubTokenForRepository(_ context.Context, owner, repo, _ string) (*string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, ownerRepo{Owner: owner, Repo: repo})
	if owner == "acme" && repo == "backend" {
		return ptr("test-token"), nil
	}
	return ptr("wrong-token"), nil
}

func saveTool(t *testing.T, sessionID, command, output, status string) {
	t.Helper()
	saveToolAt(t, sessionID, command, output, status, 1_767_225_601_000)
}

func saveToolAt(t *testing.T, sessionID, command, output, status string, completedAt int64) {
	t.Helper()
	call := must(json.Marshal(map[string]any{
		"toolCallId": "call-1", "title": "Run command", "kind": "execute", "status": status,
		"rawInput": map[string]any{"command": command},
	}))
	tool := &core.TranscriptItem{
		StableID: "tool:1", Position: 1,
		CreatedAtMs: 1_767_225_600_000, LastChangedAtMs: completedAt,
		Body: core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(call),
			TerminalOutputs: []core.TerminalOutputRecord{{
				TerminalID: "call-1", Output: core.NewPackedText(output), Truncated: false, ExitCode: ptr(uint32(0)), Signal: nil,
			}},
			TerminalRefs: []string{},
		},
	}
	mustNil(t, store.SaveMaterializedSession(&core.MaterializedSession{
		SessionID:           sessionID,
		AppliedEventOrdinal: 1,
		AppliedEventDigest:  strings.Repeat("1", 64),
		LastActivityAtMs:    ptr(tool.LastChangedAtMs),
		Execution:           core.MaterializedExecutionStateIdle{},
		Transcript:          []*core.TranscriptItem{tool},
		QueuedPrompts:       []core.MaterializedQueuedPrompt{},
		PendingElicitations: []core.ElicitationRequest{},
	}))
}

func saveTestSession(t *testing.T, id string) core.SessionRecord {
	t.Helper()
	session := store.TestSession(id, "project")
	mustNil(t, store.SaveSession(&session))
	return session
}

func seenGithubItem(t *testing.T, number uint64, title, createdAt string, pullRequest bool) store.GithubSeenItem {
	t.Helper()
	return parsedGithubItem(t, githubItem(number, number, title, createdAt, pullRequest))
}

func scanTestActor(host GithubWatchHost, config core.GithubWatchConfig, control pollControl, actor, owner *core.SessionRecord) error {
	return scanActor(context.Background(), host, &config, control, actor, owner, nil)
}

func githubSubscriptions(t *testing.T, number int64) []store.GithubWatchSubscription {
	t.Helper()
	return must(store.LoadGithubWatchSubscriptions("acme", "repo", number))
}

func hasToolBatch(t *testing.T, sessionID string) bool {
	t.Helper()
	_, ok, err := store.LoadGithubSessionToolBatch(sessionID)
	mustNil(t, err)
	return ok
}

func TestWorkerActionsRegisterOwnerOnExistingAndCreatedItems(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	owner := saveTestSession(t, "owner")
	host := testHost{}
	for _, entry := range []struct {
		actorID   string
		command   string
		number    uint64
		role      store.GithubSubscriptionRole
		hasOutput bool
	}{
		{"worker-pr-create", "gh pr create -R acme/repo", 10, store.GithubSubscriptionRoleCreator, true},
		{"worker-issue-comment", "gh issue comment 11 -R acme/repo --body hello", 11, store.GithubSubscriptionRoleParticipant, true},
		{"worker-issue-create", "gh issue create -R acme/repo", 12, store.GithubSubscriptionRoleCreator, true},
		{"worker-api-create", "gh api repos/acme/repo/issues -f title=hello", 13, store.GithubSubscriptionRoleCreator, true},
		{"worker-review", "gh pr review 14 -R acme/repo --approve", 14, store.GithubSubscriptionRoleParticipant, false},
		{"worker-api-comment", "gh api repos/acme/repo/issues/15/comments -f body=hello", 15, store.GithubSubscriptionRoleParticipant, false},
		{"worker-pr-comment", "gh pr comment 16 -R acme/repo --body hello", 16, store.GithubSubscriptionRoleParticipant, false},
	} {
		actor := saveTestSession(t, entry.actorID)
		pullRequest := strings.HasPrefix(entry.command, "gh pr ")
		path := "issues"
		if pullRequest {
			path = "pull"
		}
		output := ""
		if entry.hasOutput {
			output = fmt.Sprintf("https://github.com/acme/repo/%s/%d", path, entry.number)
		}
		saveTool(t, entry.actorID, entry.command, output, "completed")
		item := seenGithubItem(t, entry.number, "item", "2025-12-01T00:00:00Z", pullRequest)
		mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
		mustNil(t, scanTestActor(host, core.DefaultGithubWatchConfig(), alwaysEnabledPollControl(), &actor, &owner))
		subscribers := githubSubscriptions(t, int64(entry.number))
		assertEqual(t, len(subscribers), 1, entry.actorID)
		assertEqual(t, subscribers[0].SessionID, "owner", entry.actorID)
		assertEqual(t, subscribers[0].Role, entry.role, entry.actorID)
	}
}

func TestOpaqueScriptOutputRegistersMatchingFeedCreation(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := saveTestSession(t, "opaque-create")
	saveTool(t, session.ID, "python open.py", "https://github.com/acme/repo/issues/20", "completed")
	item := seenGithubItem(t, 20, "item", "2026-01-01T00:00:00Z", false)
	item.Author = "watcher-bot"
	fake := newFakeGithub(t)
	response := githubItem(20, 20, "item", "2026-01-01T00:00:00Z", false)
	response["user"] = map[string]any{"login": item.Author}
	fake.mu.Lock()
	fake.items = append(fake.items, response)
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	mustNil(t, scanTestActor(testHost{}, config, alwaysEnabledPollControl(), &session, &session))
	subscriptions := githubSubscriptions(t, 20)
	assertEqual(t, len(subscriptions), 1)
	assertEqual(t, subscriptions[0].Role, store.GithubSubscriptionRoleCreator)
	fake.mu.Lock()
	assertTrue(t, slices.Equal(fake.itemRequests, []uint64{20}), "item requests ", fake.itemRequests)
	fake.mu.Unlock()
	bogus := saveTestSession(t, "opaque-bogus")
	saveTool(t, bogus.ID, "python open.py", "https://github.com/acme/repo/issues/999", "completed")
	mustNil(t, scanTestActor(testHost{}, config, alwaysEnabledPollControl(), &bogus, &bogus))
	assertTrue(t, !hasToolBatch(t, bogus.ID), "a missing opaque item must not hold the scan")
}

func TestUnsettledToolIsRetriedAfterItSettles(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := saveTestSession(t, "settling")
	item := seenGithubItem(t, 10, "item", "2025-12-01T00:00:00Z", true)
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	command := "gh pr create -R acme/repo"
	url := "https://github.com/acme/repo/pull/10"
	host := testHost{}
	saveTool(t, session.ID, command, url, "in_progress")
	mustNil(t, scanTestActor(host, core.DefaultGithubWatchConfig(), alwaysEnabledPollControl(), &session, &session))
	assertTrue(t, len(githubSubscriptions(t, 10)) == 0, "an unsettled tool must not subscribe")
	saveTool(t, session.ID, command, url, "completed")
	mustNil(t, scanTestActor(host, core.DefaultGithubWatchConfig(), alwaysEnabledPollControl(), &session, &session))
	assertEqual(t, len(githubSubscriptions(t, 10)), 1)
}

func TestToolBatchStopsAtUnscannedUnsettledTool(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := saveTestSession(t, "tool-barrier")
	var items []*core.TranscriptItem
	for _, entry := range []struct {
		ordinal uint64
		status  string
	}{{1, "in_progress"}, {6, "completed"}, {8, "in_progress"}, {10, "completed"}} {
		call := must(json.Marshal(map[string]any{
			"toolCallId": fmt.Sprintf("call-%d", entry.ordinal), "title": "Run command", "kind": "execute", "status": entry.status,
			"rawInput": map[string]any{"command": "true"},
		}))
		items = append(items, &core.TranscriptItem{
			StableID: fmt.Sprintf("tool:%d", entry.ordinal), Position: entry.ordinal,
			CreatedAtMs: 1000, LastChangedAtMs: 1000,
			Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(call), TerminalOutputs: []core.TerminalOutputRecord{}, TerminalRefs: []string{}},
		})
	}
	projection := &core.MaterializedSession{
		SessionID: session.ID, AppliedEventOrdinal: 10, AppliedEventDigest: strings.Repeat("1", 64),
		Execution: core.MaterializedExecutionStateIdle{}, Transcript: items,
		QueuedPrompts: []core.MaterializedQueuedPrompt{}, PendingElicitations: []core.ElicitationRequest{},
	}
	mustNil(t, store.SaveMaterializedSession(projection))
	mustNil(t, store.AdvanceGithubToolCursor(session.ID, 5, 0))
	batch, ok, err := store.LoadGithubSessionToolBatch(session.ID)
	mustNil(t, err)
	assertTrue(t, ok, "expected settled tools on both sides of the unsettled barrier")
	assertEqual(t, len(batch.Tools), 2)
	assertEqual(t, batch.Tools[0].UpdateOrdinal, int64(6))
	assertEqual(t, batch.Tools[1].UpdateOrdinal, int64(10))
	assertEqual(t, batch.NextCursorOrdinal, int64(7))
	mustNil(t, store.AdvanceGithubToolCursor(session.ID, batch.NextCursorOrdinal, batch.ClearOrdinal))

	skip := &store.GithubToolScanSkip{ClearOrdinal: batch.ClearOrdinal, Seen: map[string]int64{"tool:10": 10}}
	_, ok, err = store.LoadGithubSessionToolBatchSkipping(session.ID, skip)
	mustNil(t, err)
	assertTrue(t, !ok, "already-scanned tools past the barrier must not be returned again")

	staleSkip := &store.GithubToolScanSkip{ClearOrdinal: batch.ClearOrdinal + 1, Seen: map[string]int64{"tool:10": 10}}
	batch, ok, err = store.LoadGithubSessionToolBatchSkipping(session.ID, staleSkip)
	mustNil(t, err)
	assertTrue(t, ok && len(batch.Tools) == 1 && batch.Tools[0].StableID == "tool:10", "clear ordinal mismatch must ignore skip entries")

	call := must(json.Marshal(map[string]any{"toolCallId": "call-8", "title": "Run command", "kind": "execute", "status": "completed", "rawInput": map[string]any{"command": "true"}}))
	items[2].Body = core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(call), TerminalOutputs: []core.TerminalOutputRecord{}, TerminalRefs: []string{}}
	mustNil(t, store.SaveMaterializedSession(projection))
	batch, ok, err = store.LoadGithubSessionToolBatchSkipping(session.ID, skip)
	mustNil(t, err)
	assertTrue(t, ok, "settling the barrier must return the newly settled tool and advance past skipped tools")
	assertEqual(t, len(batch.Tools), 1)
	assertEqual(t, batch.Tools[0].StableID, "tool:8")
	assertEqual(t, batch.NextCursorOrdinal, int64(10))
}

func TestScanActorDiscoversActionBehindUnsettledToolAndTracksSkip(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := saveTestSession(t, "behind-unsettled")
	item := seenGithubItem(t, 42, "pr", "2025-12-01T00:00:00Z", true)
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	openCall := must(json.Marshal(map[string]any{
		"toolCallId": "call-1", "title": "Run command", "kind": "execute", "status": "in_progress",
		"rawInput": map[string]any{"command": "sleep 60"},
	}))
	doneCall := must(json.Marshal(map[string]any{
		"toolCallId": "call-2", "title": "Run command", "kind": "execute", "status": "completed",
		"rawInput": map[string]any{"command": "gh pr create -R acme/repo"},
	}))
	items := []*core.TranscriptItem{
		{StableID: "tool:1", Position: 1, CreatedAtMs: 1000, LastChangedAtMs: 1000, Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(openCall), TerminalOutputs: []core.TerminalOutputRecord{}, TerminalRefs: []string{}}},
		{StableID: "tool:2", Position: 2, CreatedAtMs: 1000, LastChangedAtMs: 1000, Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(doneCall), TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "call-2", Output: core.NewPackedText("https://github.com/acme/repo/pull/42\n"), ExitCode: ptr(uint32(0))}}, TerminalRefs: []string{}}},
	}
	projection := &core.MaterializedSession{
		SessionID: session.ID, AppliedEventOrdinal: 2, AppliedEventDigest: strings.Repeat("2", 64),
		Execution: core.MaterializedExecutionStateIdle{}, Transcript: items,
		QueuedPrompts: []core.MaterializedQueuedPrompt{}, PendingElicitations: []core.ElicitationRequest{},
	}
	mustNil(t, store.SaveMaterializedSession(projection))
	config := core.DefaultGithubWatchConfig()
	skip := &actorToolScanState{}
	mustNil(t, scanActor(context.Background(), testHost{}, &config, alwaysEnabledPollControl(), &session, &session, skip))
	assertEqual(t, len(githubSubscriptions(t, 42)), 1)
	assertEqual(t, skip.skip.Seen["tool:2"], int64(2))
	_, ok, err := store.LoadGithubSessionToolBatchSkipping(session.ID, &skip.skip)
	mustNil(t, err)
	assertTrue(t, !ok, "second scan should skip already-processed tool past unsettled barrier")

	// Changing defaultRepo context must invalidate cached skip entries.
	skip.defaultRepo = "other/repo"
	skip.skip.Seen["stale"] = 99
	mustNil(t, scanActor(context.Background(), testHost{}, &config, alwaysEnabledPollControl(), &session, &session, skip))
	_, staleKept := skip.skip.Seen["stale"]
	assertTrue(t, !staleKept, "changing defaultRepo must clear cached skip entries")

	settledCall := must(json.Marshal(map[string]any{
		"toolCallId": "call-1", "title": "Run command", "kind": "execute", "status": "completed",
		"rawInput": map[string]any{"command": "sleep 60"},
	}))
	items[0].Body = core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(settledCall), TerminalOutputs: []core.TerminalOutputRecord{}, TerminalRefs: []string{}}
	mustNil(t, store.SaveMaterializedSession(projection))
	mustNil(t, scanActor(context.Background(), testHost{}, &config, alwaysEnabledPollControl(), &session, &session, skip))
	assertEqual(t, len(skip.skip.Seen), 0)
}

// Hard-won: a worker's unsettled tool can post before its owner is notified.
func TestUnsettledWorkerDefersOnlyPossibleEchoUntilNextPoll(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	owner := saveTestSession(t, "owner")
	worker := store.TestSession("worker", "project")
	worker.State = core.SessionStateRunning
	mustNil(t, store.SaveSession(&worker))
	item := seenGithubItem(t, 10, "item", "2025-12-01T00:00:00Z", true)
	item.UpdatedAt = "2026-01-01T00:00:03Z"
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	must(store.CommitGithubWatchRegistration(registration("acme", "repo", &owner, 0, item, store.GithubSubscriptionRoleCreator, item.CreatedAt, nil)))
	command := "gh pr comment 10 -R acme/repo --body hello"
	saveTool(t, worker.ID, command, "", "in_progress")
	fake := newFakeGithub(t)
	fake.mu.Lock()
	fake.timelines[10] = []map[string]any{
		{"event": "commented", "id": 555, "created_at": "2026-01-01T00:00:02Z", "user": map[string]any{"login": "watcher-bot"}, "body": "own"},
		{"event": "commented", "id": 556, "created_at": "2026-01-01T00:00:03Z", "user": map[string]any{"login": "alice"}, "body": "reply"},
	}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	state := core.NewStateState()
	state.Sessions.Insert(owner.ID, owner)
	state.Sessions.Insert(worker.ID, worker)
	var metadata core.SubagentMetadata
	mustNil(t, json.Unmarshal(must(json.Marshal(map[string]any{
		"kind": "worker", "child_session_id": worker.ID, "parent_session_id": owner.ID,
		"task_name": "task", "profile_id": "profile", "working_directory": "/tmp",
		"request_key": "worker", "created_at": "2026-01-01T00:00:00Z", "supervisor": false,
	})), &metadata))
	state.Subagents.Insert(worker.ID, metadata)
	snapshot := GithubWatchSnapshot{Enabled: true, Config: config, State: state}
	before := must(store.LoadGithubWatches("acme", "repo"))[0]
	mustNil(t, pollCycle(context.Background(), testHost{}, snapshot))
	rows := pendingMailboxEvents(t, 100)
	assertEqual(t, len(rows), 1)
	assertTrue(t, strings.Contains(rows[0].EventKey, "comment:556"), rows[0].EventKey)
	after := must(store.LoadGithubWatches("acme", "repo"))[0]
	assertEqual(t, after.TimelineAt, before.TimelineAt)
	assertEqual(t, after.ProcessedAt, before.ProcessedAt)
	saveToolAt(t, worker.ID, command, "https://github.com/acme/repo/pull/10#issuecomment-555", "completed", 1_767_225_604_000)
	mustNil(t, pollCycle(context.Background(), testHost{}, snapshot))
	rows = pendingMailboxEvents(t, 100)
	assertEqual(t, len(rows), 1)
	assertTrue(t, strings.Contains(rows[0].EventKey, "comment:556"), rows[0].EventKey)
	after = must(store.LoadGithubWatches("acme", "repo"))[0]
	assertTrue(t, after.TimelineAt != before.TimelineAt, "the settled tool lets the cursor advance")
}

func withProjectRepo(session *core.SessionRecord, owner, repo string) {
	session.Project = &core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{
			PrimaryRepo: "primary",
			Repositories: []core.ProjectRepository{{
				ID:          "primary",
				Github:      ptr(owner + "/" + repo),
				Destination: "primary",
			}},
		},
		Identities:     map[string]core.RepositoryIdentity{"primary": core.RepositoryIdentityGithub{Owner: owner, Repository: repo}},
		NetworkSources: map[string]core.NetworkGitSource{},
	}
}

func TestStoppedSessionWatchesAreNotPolled(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := store.TestSession("stopped", "project")
	withProjectRepo(&session, "acme", "stopped")
	mustNil(t, store.SaveSession(&session))
	item := parsedGithubItem(t, githubItem(42, 42, "stopped issue", "2026-01-01T00:00:00Z", false))
	mustNil(t, store.UpsertGithubSeenItem("acme", "stopped", item))
	must(store.CommitGithubWatchRegistration(registration("acme", "stopped", &session, 0, item, store.GithubSubscriptionRoleCreator, item.CreatedAt, nil)))
	fake := newFakeGithub(t)
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	mustNil(t, pollCycle(context.Background(), testHost{}, GithubWatchSnapshot{Enabled: true, Config: config, State: state}))
	fake.mu.Lock()
	defer fake.mu.Unlock()
	assertEqual(t, len(fake.itemRequests), 0, "polled stopped-session items ", fake.itemRequests)
	assertEqual(t, len(fake.timelineRequests), 0, "polled stopped-session timelines ", fake.timelineRequests)
	assertEqual(t, len(fake.feedQueries), 0, "polled stopped-session feed ", fake.feedQueries)
}

func TestCrossRepoCommentHydratesOnlyTheItemAndDeliversReplies(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := store.TestSession("cross-repo", "project")
	session.State = core.SessionStateRunning
	mustNil(t, store.SaveSession(&session))
	saveTool(t, session.ID, "gh issue comment 77 -R acme/backend --body hello", "", "completed")
	fake := newFakeGithub(t)
	fake.mu.Lock()
	item := githubItem(77, 77, "old issue", "2025-01-01T00:00:00Z", false)
	item["updated_at"] = "2026-01-02T00:00:00Z"
	fake.items = append(fake.items, item)
	fake.timelines[77] = []map[string]any{{"event": "commented", "id": 88, "created_at": "2026-01-02T00:00:00Z", "user": map[string]any{"login": "other"}, "body": "reply"}}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	host := &scopedHost{}
	mustNil(t, scanTestActor(host, config, alwaysEnabledPollControl(), &session, &session))
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	mustNil(t, pollCycle(context.Background(), host, GithubWatchSnapshot{Enabled: true, Config: config, State: state}))
	fake.mu.Lock()
	assertTrue(t, slices.Equal(fake.itemRequests, []uint64{77, 77}), "item requests ", fake.itemRequests)
	assertEqual(t, len(fake.feedQueries), 0)
	assertTrue(t, slices.Equal(fake.timelineRequests, []uint64{77}), "timeline requests ", fake.timelineRequests)
	fake.mu.Unlock()
	assertEqual(t, len(pendingMailboxEvents(t, 100)), 1)
	host.mu.Lock()
	backend := 0
	for _, call := range host.calls {
		if call.Owner == "acme" && call.Repo == "backend" {
			backend++
		}
	}
	host.mu.Unlock()
	assertTrue(t, backend >= 2, "acme/backend credential requests ", backend)
}

func TestSubscriberReceivesOtherOwnersExactActionDuringOwnTurn(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	a := saveTestSession(t, "creator-a")
	b := saveTestSession(t, "participant-b")
	worker := saveTestSession(t, "worker-a")
	item := seenGithubItem(t, 10, "item", "2025-12-01T00:00:00Z", true)
	item.UpdatedAt = "2026-01-01T00:00:02Z"
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	must(store.CommitGithubWatchRegistration(registration("acme", "repo", &a, 0, item, store.GithubSubscriptionRoleCreator, item.CreatedAt, nil)))
	host := testHost{}
	saveTool(t, b.ID, "gh pr comment 10 -R acme/repo --body hello", "https://github.com/acme/repo/pull/10#issuecomment-300", "completed")
	mustNil(t, scanTestActor(host, core.DefaultGithubWatchConfig(), alwaysEnabledPollControl(), &b, &b))
	saveTool(t, worker.ID, "gh pr comment 10 -R acme/repo --body hello", "https://github.com/acme/repo/pull/10#issuecomment-301", "completed")
	mustNil(t, scanTestActor(host, core.DefaultGithubWatchConfig(), alwaysEnabledPollControl(), &worker, &a))
	mustNil(t, store.SeedGithubTestTurns(b.ID, 1, 2, 1_767_225_600_000))
	fake := newFakeGithub(t)
	fake.mu.Lock()
	fake.timelines[10] = []map[string]any{
		{"event": "commented", "id": 100, "created_at": "2025-12-31T23:59:59Z", "user": map[string]any{"login": "other"}, "body": "history"},
		{"event": "commented", "id": 301, "created_at": "2026-01-01T00:00:01Z", "user": map[string]any{"login": "watcher-bot"}, "body": "a's comment"},
	}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	mustNil(t, pollRepositoryTimelines(context.Background(), "acme", "repo", api, map[string][]string{}))
	rows := pendingMailboxEvents(t, 100)
	assertTrue(t, !slices.ContainsFunc(rows, func(r store.MailboxOutboxEntry) bool {
		return r.TargetSessionID == a.ID && strings.Contains(r.EventKey, "comment:301")
	}), "the creator's own action must not reach it")
	assertTrue(t, !slices.ContainsFunc(rows, func(r store.MailboxOutboxEntry) bool {
		return r.TargetSessionID == b.ID && strings.Contains(r.EventKey, "comment:100")
	}), "history before the participant's subscription must not reach it")
	index := slices.IndexFunc(rows, func(r store.MailboxOutboxEntry) bool {
		return r.TargetSessionID == b.ID && strings.Contains(r.EventKey, "comment:301")
	})
	assertTrue(t, index >= 0, "the participant must receive the other owner's action")
	event := decodeMailboxEvent(t, rows[index].EventJSON)
	assertTrue(t, event.Wake, "the event must wake the participant")
	comment, ok := event.Body.(core.MailboxEventBodyGithubComment)
	assertTrue(t, ok && comment.Recipient == core.LifecycleRecipientInterested, "body ", event.Body)
	fake.mu.Lock()
	assertEqual(t, len(fake.commentQueries), 1)
	fake.mu.Unlock()
}

// Hard-won: review round 1: replies and same-ID reviews must survive a long comment tool.
func TestLongCommentKeepsReplyAndSameIDReview(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := saveTestSession(t, "long-comment")
	item := seenGithubItem(t, 10, "PR", "2025-01-01T00:00:00Z", true)
	item.UpdatedAt = "2026-01-01T00:00:10Z"
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	saveToolAt(t, session.ID, "gh pr comment 10 -R acme/repo --body hello",
		"https://github.com/acme/repo/pull/10#issuecomment-42", "completed", 1_767_225_630_000)
	mustNil(t, scanTestActor(testHost{}, core.DefaultGithubWatchConfig(), alwaysEnabledPollControl(), &session, &session))
	fake := newFakeGithub(t)
	fake.mu.Lock()
	fake.timelines[10] = []map[string]any{
		{"event": "commented", "id": 42, "created_at": "2026-01-01T00:00:01Z", "user": map[string]any{"login": "watcher-bot"}, "body": "own"},
		{"event": "commented", "id": 43, "created_at": "2026-01-01T00:00:10Z", "user": map[string]any{"login": "other"}, "body": "reply"},
		{"event": "reviewed", "id": 42, "submitted_at": "2026-01-01T00:00:10Z", "user": map[string]any{"login": "watcher-bot"}, "body": "review", "state": "APPROVED"},
	}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	mustNil(t, pollRepositoryTimelines(context.Background(), "acme", "repo", api, map[string][]string{}))
	rows := pendingMailboxEvents(t, 100)
	hasKey := func(part string) bool {
		return slices.ContainsFunc(rows, func(r store.MailboxOutboxEntry) bool { return strings.Contains(r.EventKey, part) })
	}
	assertTrue(t, !hasKey("comment:42"), "the session's own comment must not come back")
	assertTrue(t, hasKey("comment:43"), "the reply must be delivered")
	assertTrue(t, hasKey("review:42"), "the review with the same ID must be delivered")
}

func TestClearFencesInflightRegistrationAndOldWorkerAction(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	owner := saveTestSession(t, "cleared-owner")
	worker := saveTestSession(t, "old-worker")
	saveToolAt(t, worker.ID, "gh issue comment 10 -R acme/repo --body old", "https://github.com/acme/repo/issues/10#issuecomment-1", "completed", 1_767_225_630_000)
	item := seenGithubItem(t, 10, "item", "2025-01-01T00:00:00Z", false)
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	// The session subscribes to a query before it clears, in a request that a
	// later daemon may replay.
	subscriber := owner
	withProjectRepo(&subscriber, "acme", "repo")
	fake := newFakeGithub(t)
	fake.mu.Lock()
	for _, number := range []uint64{10, 11} {
		fake.items = append(fake.items, githubItem(number, number, "item", "2025-01-01T00:00:00Z", false))
	}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	state := core.NewStateState()
	state.Sessions.Insert(owner.ID, subscriber)
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	host := &subscribeHost{state: state, config: config, enabled: true}
	ctx := context.Background()
	beforeClear, afterClear := int64(1_767_225_601_000), int64(1_767_225_603_000)
	first := must(SubscribeSessionQuery(ctx, host, owner.ID, "is:issue", false, "made-before", &beforeClear))
	stale := registration("acme", "repo", &owner, 0, item, store.GithubSubscriptionRoleCreator, item.CreatedAt, nil)
	clear := core.MaterializedSessionMutation{
		ClearMailbox: true,
		Transcript: []core.TranscriptMutation{core.TranscriptMutationUpsert{Item: core.TranscriptItem{
			StableID:        core.ContextBoundaryPrefix + "clear",
			Position:        1,
			CreatedAtMs:     1_767_225_602_000,
			LastChangedAtMs: 1_767_225_602_000,
			Body:            core.TranscriptBodySystem{Text: "clear"},
		}}},
	}
	must(store.ApplyProjectionEvent(owner.ID, must(store.ReadProjectionGeneration(owner.ID)), 1, "", strings.Repeat("1", 64), &clear))
	assertTrue(t, !must(store.CommitGithubWatchRegistration(stale)), "a registration from before the clear must be refused")
	mustNil(t, scanTestActor(testHost{}, core.DefaultGithubWatchConfig(), alwaysEnabledPollControl(), &worker, &owner))
	assertTrue(t, len(githubSubscriptions(t, 10)) == 0, "a worker action from before the clear must not subscribe")
	// A request queued before the clear and replayed after it installs
	// nothing, in either form, unless it already made its subscription.
	refused := "this gh_subscribe request was made before the conversation was cleared, so it was not applied; call gh_subscribe again to subscribe"
	_, err := SubscribeSessionQuery(ctx, host, owner.ID, "is:issue", false, "never-made", &beforeClear)
	assertTrue(t, err != nil && err.Error() == refused, "a replayed query request: ", err)
	_, err = SubscribeSessionAt(ctx, host, owner.ID, "acme/repo#11", &beforeClear)
	assertTrue(t, err != nil && err.Error() == refused, "a replayed item request: ", err)
	replayed := must(SubscribeSessionQuery(ctx, host, owner.ID, "is:issue", false, "made-before", &beforeClear))
	assertEqual(t, replayed.SubscriptionID, first.SubscriptionID, "a request that already produced its subscription returns it")
	assertTrue(t, len(must(ListSessionQueries(owner.ID))) == 0)
	assertTrue(t, len(githubSubscriptions(t, 11)) == 0)
	// A request made after the clear is applied.
	must(SubscribeSessionQuery(ctx, host, owner.ID, "is:issue", false, "after", &afterClear))
	must(SubscribeSessionAt(ctx, host, owner.ID, "acme/repo#11", &afterClear))
	assertTrue(t, len(must(ListSessionQueries(owner.ID))) == 1)
	assertTrue(t, len(githubSubscriptions(t, 11)) == 1)
}

func TestTransientHydrationFailureKeepsToolCursorForRetry(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := saveTestSession(t, "hydrate-retry")
	saveTool(t, session.ID, "gh issue comment 77 -R acme/repo --body hi", "", "completed")
	fake := newFakeGithub(t)
	fake.mu.Lock()
	fake.fail[77] = true
	fake.items = append(fake.items, githubItem(77, 77, "old", "2025-01-01T00:00:00Z", false))
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	host := testHost{}
	mustNil(t, scanTestActor(host, config, alwaysEnabledPollControl(), &session, &session))
	assertTrue(t, hasToolBatch(t, session.ID), "a failed hydration must keep the tool for retry")
	fake.mu.Lock()
	delete(fake.fail, 77)
	fake.mu.Unlock()
	mustNil(t, scanTestActor(host, config, alwaysEnabledPollControl(), &session, &session))
	assertEqual(t, len(githubSubscriptions(t, 77)), 1)
}

func TestMissingItemDoesNotWedgeScanAndGoneTimelineDoesNotFail(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := saveTestSession(t, "gone-item")
	saveTool(t, session.ID, "gh issue comment 77 -R acme/repo --body hi", "", "completed")
	fake := newFakeGithub(t)
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	mustNil(t, scanTestActor(testHost{}, config, alwaysEnabledPollControl(), &session, &session))
	assertTrue(t, !hasToolBatch(t, session.ID), "a missing item must not wedge the scan")
	assertTrue(t, len(githubSubscriptions(t, 77)) == 0, "a missing item must not subscribe")
	item := seenGithubItem(t, 78, "gone", "2026-01-01T00:00:00Z", false)
	item.UpdatedAt = "2026-01-02T00:00:00Z"
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	must(store.CommitGithubWatchRegistration(registration("acme", "repo", &session, 0, item, store.GithubSubscriptionRoleCreator, item.CreatedAt, nil)))
	fake.mu.Lock()
	fake.gone[78] = true
	fake.mu.Unlock()
	mustNil(t, pollRepositoryTimelines(context.Background(), "acme", "repo", api, map[string][]string{}))
	assertEqual(t, len(pendingMailboxEvents(t, 100)), 0)
}

func TestDisabledPollDoesNotCommitScannedTool(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	session := saveTestSession(t, "disabled")
	saveTool(t, session.ID, "gh issue comment 10 -R acme/repo --body hi", "", "completed")
	item := seenGithubItem(t, 10, "issue", "2025-01-01T00:00:00Z", false)
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	err := scanTestActor(testHost{}, core.DefaultGithubWatchConfig(), newPollControl(func() bool { return false }), &session, &session)
	assertTrue(t, err != nil && isGithubEventsDisabled(err), "error ", err)
	assertTrue(t, len(githubSubscriptions(t, 10)) == 0, "a disabled poll must not subscribe")
	assertTrue(t, hasToolBatch(t, session.ID), "a disabled poll must keep the tool")
}

// Hard-won: b4476dc76: same-account actions during a session turn were echoed to the actor.
func TestOwnActivityWithoutExactActionUsesTurnWindow(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	owner := saveTestSession(t, "turn-owner")
	item := seenGithubItem(t, 10, "issue", "2025-01-01T00:00:00Z", false)
	item.UpdatedAt = "2026-01-01T00:00:02Z"
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	must(store.CommitGithubWatchRegistration(registration("acme", "repo", &owner, 0, item, store.GithubSubscriptionRoleCreator, item.CreatedAt, nil)))
	mustNil(t, store.SeedGithubTestTurns(owner.ID, 1, 2, 1_767_225_600_000))
	fake := newFakeGithub(t)
	fake.mu.Lock()
	fake.timelines[10] = []map[string]any{{"event": "commented", "id": 301, "created_at": "2026-01-01T00:00:01Z", "user": map[string]any{"login": "watcher-bot"}, "body": "own"}}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	mustNil(t, pollRepositoryTimelines(context.Background(), "acme", "repo", api, map[string][]string{}))
	assertEqual(t, len(pendingMailboxEvents(t, 100)), 0)
}

// Hard-won: 5f5e74082: a merged pull request could appear only as a close in its timeline.
func TestCloseAtMergeTimeIsReportedAsMerge(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	owner := saveTestSession(t, "merge-owner")
	item := seenGithubItem(t, 10, "pull", "2026-01-01T00:00:00Z", true)
	item.UpdatedAt = "2026-01-01T00:00:10Z"
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", item))
	must(store.CommitGithubWatchRegistration(registration("acme", "repo", &owner, 0, item, store.GithubSubscriptionRoleCreator, item.CreatedAt, nil)))
	fake := newFakeGithub(t)
	fake.mu.Lock()
	fake.timelines[10] = []map[string]any{{"event": "closed", "id": 31, "created_at": "2026-01-01T00:00:05Z", "actor": map[string]any{"login": "merger"}}}
	fake.pulls[10] = map[string]any{"merged_at": "2026-01-01T00:00:05Z"}
	fake.mu.Unlock()
	api, server := startFakeGithub(t, fake)
	defer server.Close()
	mustNil(t, pollRepositoryTimelines(context.Background(), "acme", "repo", api, map[string][]string{}))
	rows := pendingMailboxEvents(t, 100)
	event := decodeMailboxEvent(t, rows[0].EventJSON)
	lifecycle, ok := event.Body.(core.MailboxEventBodyGithubPullRequestLifecycle)
	assertTrue(t, ok && lifecycle.Change == core.MailboxPullRequestChangeMerged, "body ", event.Body)
	fake.mu.Lock()
	assertTrue(t, slices.Equal(fake.pullRequests, []uint64{10}), "pull requests ", fake.pullRequests)
	fake.mu.Unlock()
}

// Hard-won: review f2c1683: later review-comment reads must not advance the timeline cursor.
func TestTimelineSourcesKeepIndependentCursorsAndEventIDs(t *testing.T) {
	at := "2026-01-01T00:00:00Z"
	watch := store.GithubItemWatch{
		Owner: "acme", Repo: "repo", Number: 10, Kind: "pull_request", Title: "title", URL: "url",
		CreatedAt: at, TimelineAt: at, TimelineID: 0, ReviewCommentsAt: at, ReviewCommentsID: 0,
		ProcessedAt: at, RecordedUpdatedAt: nil,
	}
	events := []any{
		jsonValueOf(t, map[string]any{"event": "commented", "id": 7, "created_at": "2026-01-01T00:00:01Z", "user": map[string]any{"login": "a"}, "body": "hello"}),
	}
	comments := []any{
		jsonValueOf(t, map[string]any{"id": 9, "created_at": "2026-01-01T00:00:02Z", "updated_at": "2026-01-01T00:00:02Z", "user": map[string]any{"login": "b"}, "body": "review"}),
	}
	mapped := must(mapItemActivity(&watch, events, comments, nil))
	assertEqual(t, mapped.cursorID, 7)
	assertEqual(t, mapped.reviewCommentsID, 9)
	var ids []*int64
	for _, event := range mapped.events {
		ids = append(ids, event.GithubID)
	}
	assertTrue(t, len(ids) == 2 && ids[0] != nil && *ids[0] == 7 && ids[1] != nil && *ids[1] == 9, "event IDs ", ids)
}

func TestOwnershipFollowsWorkerAncestryAndRejectsCyclesAndReviewers(t *testing.T) {
	child := func(id, parent, kind string, orchestrator bool) core.SubagentMetadata {
		var metadata core.SubagentMetadata
		mustNil(t, json.Unmarshal(must(json.Marshal(map[string]any{
			"kind": kind, "child_session_id": id, "parent_session_id": parent,
			"task_name": "task", "profile_id": "profile", "working_directory": "/tmp",
			"request_key": id, "created_at": "2026-01-01T00:00:00Z", "supervisor": orchestrator,
		})), &metadata))
		return metadata
	}
	ownerID := func(state *core.StateState, actor string) string {
		owner, ok := resolveSubscriptionOwner(state, actor)
		if !ok {
			return ""
		}
		return owner.ID
	}
	state := core.NewStateState()
	for _, id := range []string{"root", "orchestrator", "worker", "reviewer", "oracle"} {
		state.Sessions.Insert(id, store.TestSession(id, "project"))
	}
	state.Subagents.Insert("orchestrator", child("orchestrator", "root", "worker", true))
	state.Subagents.Insert("worker", child("worker", "orchestrator", "worker", false))
	state.Subagents.Insert("reviewer", child("reviewer", "root", "reviewer", false))
	assertEqual(t, ownerID(&state, "worker"), "orchestrator")
	state.Subagents.Insert("oracle", child("oracle", "root", "oracle", false))
	assertEqual(t, ownerID(&state, "root"), "root")
	assertEqual(t, ownerID(&state, "orchestrator"), "orchestrator")
	_, ok := resolveSubscriptionOwner(&state, "reviewer")
	assertTrue(t, !ok, "a reviewer has no subscription owner")
	_, ok = resolveSubscriptionOwner(&state, "oracle")
	assertTrue(t, !ok, "an oracle has no subscription owner")
	state.Subagents.GetMut("worker").ParentSessionID = "root"
	assertEqual(t, ownerID(&state, "worker"), "root")
	state.Subagents.GetMut("worker").ParentSessionID = "orchestrator"
	state.Sessions.GetMut("orchestrator").NoGithubEvents = true
	_, ok = resolveSubscriptionOwner(&state, "worker")
	assertTrue(t, !ok, "an owner without GitHub events takes no subscription")
	state.Subagents.GetMut("worker").ParentSessionID = "worker"
	_, ok = resolveSubscriptionOwner(&state, "worker")
	assertTrue(t, !ok, "a cycle has no subscription owner")
}

const (
	queryBefore = "2025-06-01T00:00:00Z"
	queryAfter  = "2090-01-01T00:00:00Z"
)

func queryItem(number uint64, labels []string, createdAt, updatedAt string, pullRequest bool) map[string]any {
	item := githubItem(number, number, fmt.Sprintf("Item %d", number), createdAt, pullRequest)
	item["updated_at"] = updatedAt
	item["state"] = "open"
	entries := []any{}
	for _, name := range labels {
		entries = append(entries, map[string]any{"name": name})
	}
	item["labels"] = entries
	item["assignees"] = []any{}
	return item
}

// queryFixture is a live session in acme/repo whose feed cursor starts after
// the old items, so only items updated later are read by the feed.
type queryFixture struct {
	t       *testing.T
	fake    *fakeGithub
	host    *subscribeHost
	session core.SessionRecord
	server  *httptest.Server
}

func startQueryFixture(t *testing.T, sessionID string) *queryFixture {
	t.Helper()
	cursor := "2026-01-01T00:00:00Z"
	return startQueryFixtureWithCursor(t, sessionID, &cursor)
}

// startQueryFixtureWithCursor: cursor is when the repository was last polled;
// nil if it never was.
func startQueryFixtureWithCursor(t *testing.T, sessionID string, cursor *string) *queryFixture {
	t.Helper()
	session := store.TestSession(sessionID, "project")
	session.State = core.SessionStateRunning
	withProjectRepo(&session, "acme", "repo")
	mustNil(t, store.SaveSession(&session))
	if cursor != nil {
		must(store.GithubRepoCursorFor("acme", "repo"))
		mustNil(t, store.SeedGithubRepoStart("acme", "repo", *cursor))
	}
	fake := newFakeGithub(t)
	api, server := startFakeGithub(t, fake)
	t.Cleanup(server.Close)
	config := core.DefaultGithubWatchConfig()
	config.APIBase = api.base
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	return &queryFixture{t: t, fake: fake, host: &subscribeHost{state: state, config: config, enabled: true}, session: session, server: server}
}

func (f *queryFixture) add(item map[string]any) {
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	f.fake.items = append(f.fake.items, item)
}

func (f *queryFixture) update(number uint64, change func(item map[string]any)) {
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	for _, item := range f.fake.items {
		if item["number"].(uint64) == number {
			change(item)
			return
		}
	}
	f.t.Fatalf("no item %d", number)
}

var queryRequests atomic.Int64

// subscribe is a subscribe request of its own, as each tool call is.
func (f *queryFixture) subscribe(query string, follow bool) GithubQuerySubscribeResult {
	return f.subscribeAs(fmt.Sprintf("request-%d", queryRequests.Add(1)-1), query, follow)
}

// subscribeAs is the delegation request requestID, which a replay repeats.
func (f *queryFixture) subscribeAs(requestID, query string, follow bool) GithubQuerySubscribeResult {
	f.t.Helper()
	return must(SubscribeSessionQuery(context.Background(), f.host, f.session.ID, query, follow, requestID, nil))
}

func (f *queryFixture) poll() {
	f.t.Helper()
	mustNil(f.t, pollCycle(context.Background(), f.host, f.host.GithubWatchSnapshot()))
}

// reported is the numbers of the items reported to the session so far, in
// order.
func (f *queryFixture) reported() []uint64 {
	f.t.Helper()
	type entry struct {
		key    string
		number uint64
	}
	var events []entry
	for _, pending := range pendingMailboxEvents(f.t, 100) {
		if pending.TargetSessionID != f.session.ID || !strings.HasPrefix(pending.EventKey, "github-query:") {
			continue
		}
		event := decodeMailboxEvent(f.t, pending.EventJSON)
		match, ok := event.Body.(core.MailboxEventBodyGithubQueryMatch)
		if !ok {
			f.t.Fatalf("not a query match: %#v", event.Body)
		}
		events = append(events, entry{pending.EventKey, match.Number})
	}
	slices.SortFunc(events, func(a, b entry) int { return strings.Compare(a.key, b.key) })
	numbers := []uint64{}
	for _, e := range events {
		numbers = append(numbers, e.number)
	}
	return numbers
}

func TestQuerySubscriptionReportsEachNewItemOnceWhenItFirstMatches(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	fixture := startQueryFixture(t, "query-new")
	result := fixture.subscribe("is:issue label:bug", false)
	assertEqual(t, result.SubscriptionID, "ghq-1")
	assertEqual(t, result.Repository, "acme/repo")
	assertEqual(t, result.Query, "repo:acme/repo is:issue label:bug")
	assertEqual(t, result.Interpretation, "issues in acme/repo with label \"bug\"")
	// Existing items that match, gain the label, or are edited after
	// subscribing are not new, so they are never reported.
	fixture.add(queryItem(1, []string{"bug"}, queryBefore, "2090-01-01T00:00:01Z", false))
	fixture.add(queryItem(2, []string{"bug"}, queryBefore, "2090-01-01T00:00:02Z", false))
	fixture.poll()
	assertTrue(t, len(fixture.reported()) == 0, "reported ", fixture.reported())
	// A new match is reported once; later changes to it are not.
	fixture.add(queryItem(4, []string{"bug"}, "2090-01-01T00:00:03Z", "2090-01-01T00:00:03Z", false))
	// A new item that does not match when opened and gains the label later is
	// reported at that point.
	fixture.add(queryItem(5, nil, "2090-01-01T00:00:04Z", "2090-01-01T00:00:04Z", false))
	fixture.add(queryItem(6, []string{"bug"}, "2090-01-01T00:00:04Z", "2090-01-01T00:00:04Z", true))
	fixture.poll()
	assertTrue(t, slices.Equal(fixture.reported(), []uint64{4}), "reported ", fixture.reported())
	fixture.update(5, func(item map[string]any) {
		for key := range item {
			delete(item, key)
		}
		for key, value := range queryItem(5, []string{"bug"}, "2090-01-01T00:00:04Z", "2090-01-01T00:00:05Z", false) {
			item[key] = value
		}
	})
	fixture.update(4, func(item map[string]any) { item["updated_at"] = "2090-01-01T00:00:06Z" })
	fixture.poll()
	fixture.poll()
	assertTrue(t, slices.Equal(fixture.reported(), []uint64{4, 5}), "reported ", fixture.reported())
}

func TestParkedTopLevelQuerySubscriptionIsPolledAndWakes(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	fixture := startQueryFixture(t, "parked-query")
	fixture.subscribe("is:issue label:bug", false)
	fixture.session.State = core.SessionStateParked
	mustNil(t, store.SaveSession(&fixture.session))
	fixture.host.state.Sessions.GetMut(fixture.session.ID).State = core.SessionStateParked
	fixture.add(queryItem(1, []string{"bug"}, "2090-01-01T00:00:03Z", "2090-01-01T00:00:03Z", false))
	fixture.poll()
	assertTrue(t, slices.Equal(fixture.reported(), []uint64{1}), "parked top-level query matches ", fixture.reported())
	var wakeKey string
	for _, entry := range pendingMailboxEvents(t, 100) {
		if entry.TargetSessionID == fixture.session.ID && strings.HasPrefix(entry.EventKey, "github-query:") {
			assertTrue(t, entry.Unpark, "GitHub query match cannot wake a parked top-level session")
			wakeKey = entry.EventKey
		}
	}
	assertTrue(t, wakeKey != "", "parked top-level session received no GitHub alert")
	deliverable := must(store.DeliverableMailboxEvents(100))
	assertTrue(t, slices.ContainsFunc(deliverable, func(entry store.MailboxOutboxEntry) bool {
		return entry.EventKey == wakeKey && entry.Unpark
	}), "parked top-level GitHub alert is held: ", deliverable)

	parkedChild := store.TestSession("parked-orchestrator", "project")
	parkedChild.State = core.SessionStateParked
	fixture.host.state.Sessions.Insert(parkedChild.ID, parkedChild)
	fixture.host.state.Subagents.Insert(parkedChild.ID, core.SubagentMetadata{
		Kind: core.SubagentKindWorker, ChildSessionID: parkedChild.ID, ParentSessionID: fixture.session.ID, Orchestrator: true,
	})
	assertTrue(t, !isLiveGithubSession(&fixture.host.state, &parkedChild), "a parked sub-agent was re-enabled for GitHub polling")
}

func TestQuerySubscriptionsCoverOnlyTheSessionsOwnRepositories(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	fixture := startQueryFixture(t, "query-scope")
	for _, query := range []string{
		"repo:other/repo is:issue",
		"https://github.com/other/repo/issues?q=is%3Aissue",
	} {
		_, err := SubscribeSessionQuery(context.Background(), fixture.host, fixture.session.ID, query, false, "refused", nil)
		assertTrue(t, err != nil && err.Error() == "query subscriptions cover this session's GitHub repositories (acme/repo); other/repo is not one of them. Start a session on other/repo to watch it.", err)
	}
	// A session without GitHub credentials is refused too: the feed is read
	// with Mjolnir's own.
	state := fixture.host.state
	record := state.Sessions.GetMut(fixture.session.ID)
	record.NoGithubCredentials = true
	host := &subscribeHost{state: state, config: fixture.host.config, enabled: true}
	_, err := SubscribeSessionQuery(context.Background(), host, fixture.session.ID, "is:issue", false, "refused", nil)
	assertTrue(t, err != nil && strings.HasPrefix(err.Error(),
		"this session was started with --no-github-credentials, so it cannot subscribe to GitHub queries:"), err)
	assertTrue(t, len(must(ListSessionQueries(fixture.session.ID))) == 0)
}

// cutoffOf is the subscription's cutoff, as the store saved it.
func cutoffOf(t *testing.T, fixture *queryFixture) string {
	t.Helper()
	return must(store.ListGithubQuerySubscriptions(fixture.session.ID))[0].CreatedAt
}

// The cutoff is the later of the clock and the feed cursor, and the feed
// reads everything after its cursor, so these three cursors cover the cases.

func TestAnUnpolledRepositoryGetsItsCursorWhenAQuerySubscribes(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	fixture := startQueryFixtureWithCursor(t, "query-unpolled", nil)
	fixture.subscribe("is:issue label:bug", false)
	cutoff := cutoffOf(t, fixture)
	// Subscribing created the cursor, at the cutoff; the first poll does not.
	assertEqual(t, must(store.GithubRepoCursorFor("acme", "repo")).UpdatedAt, cutoff)
	// Created in the cutoff's second, before the first poll.
	fixture.add(queryItem(1, []string{"bug"}, cutoff, cutoff, false))
	fixture.poll()
	assertTrue(t, slices.Equal(fixture.reported(), []uint64{1}), "reported ", fixture.reported())
}

func TestAStaleCursorDoesNotReportItemsCreatedBeforeSubscribing(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	hourAgo := formatSecondsZ(time.Now().Add(-time.Hour))
	fixture := startQueryFixtureWithCursor(t, "query-stale", &hourAgo)
	// The catch-up read returns this one, which existed before subscribing.
	halfHourAgo := formatSecondsZ(time.Now().Add(-30 * time.Minute))
	fixture.add(queryItem(1, []string{"bug"}, halfHourAgo, halfHourAgo, false))
	fixture.subscribe("is:issue label:bug", false)
	cutoff := cutoffOf(t, fixture)
	assertTrue(t, timestampPrecedes(hourAgo, cutoff))
	fixture.add(queryItem(2, []string{"bug"}, cutoff, cutoff, false))
	fixture.poll()
	assertTrue(t, slices.Equal(fixture.reported(), []uint64{2}), "reported ", fixture.reported())
}

func TestACursorAheadOfTheClockSetsTheCutoff(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	// Feed items dated a minute ahead, as with a GitHub clock ahead of ours.
	ahead := formatSecondsZ(time.Now().Add(time.Minute))
	fixture := startQueryFixtureWithCursor(t, "query-ahead", &ahead)
	// Stored by the feed before the subscription, created at the cursor.
	atCutoff := parsedGithubItem(t, queryItem(1, []string{"bug"}, ahead, ahead, false))
	mustNil(t, store.UpsertGithubSeenItem("acme", "repo", atCutoff))
	fixture.subscribe("is:issue label:bug", false)
	assertEqual(t, cutoffOf(t, fixture), ahead)
	fixture.add(queryItem(1, []string{"bug"}, ahead, ahead, false))
	// Created before the cutoff, but returned by the same read.
	before := formatSecondsZ(time.Now().Add(30 * time.Second))
	fixture.add(queryItem(2, []string{"bug"}, before, ahead, false))
	fixture.poll()
	fixture.poll()
	assertTrue(t, slices.Equal(fixture.reported(), []uint64{1}), "the item at the cutoff is reported once by the next read: ", fixture.reported())
}

func TestQuerySubscriptionWithFollowDeliversCommentsOnTheMatch(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	fixture := startQueryFixture(t, "query-follow")
	fixture.subscribe("is:issue label:bug", true)
	fixture.add(queryItem(20, []string{"bug"}, queryAfter, queryAfter, false))
	fixture.poll()
	assertTrue(t, slices.Equal(fixture.reported(), []uint64{20}), "reported ", fixture.reported())
	subscribers := must(store.LoadGithubWatchSubscriptions("acme", "repo", 20))
	assertTrue(t, len(subscribers) == 1)
	assertEqual(t, subscribers[0].SessionID, fixture.session.ID)
	assertEqual(t, subscribers[0].Role, store.GithubSubscriptionRoleParticipant)
	later := "2090-01-01T00:00:10Z"
	commented := "2090-01-01T00:00:20Z"
	fixture.update(20, func(item map[string]any) { item["updated_at"] = later })
	fixture.fake.mu.Lock()
	fixture.fake.timelines[20] = []map[string]any{{"event": "commented", "id": 5, "created_at": commented,
		"user": map[string]any{"login": "other"}, "body": "me too"}}
	fixture.fake.mu.Unlock()
	fixture.poll()
	delivered := false
	for _, entry := range pendingMailboxEvents(t, 100) {
		if entry.TargetSessionID == fixture.session.ID && strings.HasPrefix(entry.EventKey, "github:acme/repo#20:comment:5") {
			delivered = true
		}
	}
	assertTrue(t, delivered, "the comment on the followed match is delivered")
	// Reading the matching item again does not register it again, which would
	// move its timeline cursor back to the item's `updated_at`.
	timelineAt := func() string { return must(store.LoadGithubWatches("acme", "repo"))[0].TimelineAt }
	assertEqual(t, timelineAt(), commented)
	// Read again straight away, before any timeline poll could restore it.
	item := parsedGithubItem(t, queryItem(20, []string{"bug"}, queryAfter, later, false))
	mustNil(t, store.RecordGithubPage("acme", "repo", []store.GithubSeenItem{item}, store.GithubFeedProgressMain{Through: later}, newQueryMatcher()))
	assertEqual(t, timelineAt(), commented)
	assertTrue(t, slices.Equal(fixture.reported(), []uint64{20}), "reported ", fixture.reported())
}

func TestUnsubscribingStopsQueryMatchesAndOnlyTheOwnerCan(t *testing.T) {
	if !runIsolatedChild(t) {
		return
	}
	installIsolatedTestWriter(t)
	fixture := startQueryFixture(t, "query-cancel")
	first := fixture.subscribeAs("request-first", "is:issue label:bug", false)
	// Asking again in another request finds the same one.
	again := fixture.subscribe("is:issue label:bug", false)
	assertEqual(t, again.SubscriptionID, first.SubscriptionID)
	listed := must(ListSessionQueries(fixture.session.ID))
	assertTrue(t, len(listed) == 1)
	assertEqual(t, listed[0].SubscriptionID, first.SubscriptionID)
	assertTrue(t, UnsubscribeSessionQuery("someone-else", first.SubscriptionID) != nil)
	assertTrue(t, UnsubscribeSessionQuery(fixture.session.ID, "ghq-99") != nil)
	assertTrue(t, UnsubscribeSessionQuery(fixture.session.ID, "7") != nil)
	mustNil(t, UnsubscribeSessionQuery(fixture.session.ID, first.SubscriptionID))
	// A replay after a lost reply cancels again and still succeeds, but
	// neither another session nor an id never handed out is cancelled.
	mustNil(t, UnsubscribeSessionQuery(fixture.session.ID, first.SubscriptionID))
	assertTrue(t, UnsubscribeSessionQuery("someone-else", first.SubscriptionID) != nil)
	assertTrue(t, UnsubscribeSessionQuery(fixture.session.ID, "ghq-99") != nil)
	assertTrue(t, len(must(ListSessionQueries(fixture.session.ID))) == 0)
	fixture.add(queryItem(30, []string{"bug"}, queryAfter, queryAfter, false))
	fixture.poll()
	assertTrue(t, len(fixture.reported()) == 0, "reported ", fixture.reported())
	// A replay of the first request, after the daemon handed off before its
	// reply was recorded and the subscription was cancelled, returns the
	// original outcome and creates nothing.
	replayed := fixture.subscribeAs("request-first", "is:issue label:bug", false)
	assertEqual(t, replayed.SubscriptionID, first.SubscriptionID)
	assertTrue(t, len(must(ListSessionQueries(fixture.session.ID))) == 0)
	fixture.add(queryItem(31, []string{"bug"}, queryAfter, queryAfter, false))
	fixture.poll()
	assertTrue(t, len(fixture.reported()) == 0, "reported ", fixture.reported())
	// The id of a cancelled subscription is not reused, and a request of its
	// own for the same query is a new subscription.
	second := fixture.subscribeAs("request-second", "is:issue label:bug", false)
	assertEqual(t, second.SubscriptionID, "ghq-2")
}
