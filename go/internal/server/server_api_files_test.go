// Port of the tests of mj-server/src/server/api/tests.rs that exercise the
// file, export and elicitation handlers of api/files.rs, and of the
// import acknowledgement of api/terminal_operations.rs.
//
// A Rust `app.oneshot(request)` is a handler call on the test goroutine; a
// request whose body never ends, or that must be bounded by a timeout, runs on
// a goroutine of its own (serveWithin).

package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// jsonAPIHeaders is the API bearer and a JSON content type.
var jsonAPIHeaders = map[string]string{"Authorization": "Bearer test-api-token", "Content-Type": "application/json"}

// fetchedFixture is `FetchedPath::from_reader(kind, path, bytes, tempfile())`.
func fetchedFixture(t *testing.T, kind checkpoint.FetchedKind, path string, payload []byte) *checkpoint.FetchedPath {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "payload")
	if err != nil {
		t.Fatal(err)
	}
	fetched, err := checkpoint.FetchedPathFromReader(kind, path, bytes.NewReader(payload), file)
	if err != nil {
		t.Fatal(err)
	}
	// The backend serves copies (copyFetchedPath), so nothing else closes
	// the source, and Windows cannot remove a directory holding an open file.
	t.Cleanup(func() { _ = fetched.Close() })
	return fetched
}

// serveWithin runs one request on a goroutine and fails the test when it does
// not finish in time (`tokio::time::timeout`). A panic of the handler is
// raised on the test goroutine.
func serveWithin(t *testing.T, handler http.Handler, httpRequest *http.Request, limit time.Duration, what string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		handler.ServeHTTP(recorder, httpRequest)
	}()
	select {
	case recovered := <-done:
		if recovered != nil {
			panic(recovered)
		}
	case <-time.After(limit):
		t.Fatal(what)
	}
	return recorder
}

// putRequest is a PUT with the API bearer and a body of unknown length unless
// the test sets Content-Length.
func putRequest(target string, body io.Reader) *http.Request {
	httpRequest := httptest.NewRequest(http.MethodPut, target, body)
	httpRequest.Header.Set("Authorization", "Bearer test-api-token")
	return httpRequest
}

func idleLiveSession(snapshot *ViewerSnapshot) {
	session := firstSession(snapshot)
	session.IsIdle = true
	session.Lifecycle = sessionruntime.ViewerLifecycleCategoryLive
}

const globalLogChild = "MJ_GLOBAL_LOG_TEST_CHILD"

// globalLogInIsolatedChild installs handler as the default log handler in a
// child running only the named test, and reports whether this process is that
// child (`global_log_in_isolated_child`). The parent returns false after the
// child passes.
func globalLogInIsolatedChild(t *testing.T, module, test string, handler slog.Handler) bool {
	t.Helper()
	if _, ok := os.LookupEnv(globalLogChild); !ok {
		targets.NewIsolatedTest(targets.TestName(module, test)).
			Env(globalLogChild, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return false
	}
	slog.SetDefault(slog.New(handler))
	return true
}

// lockedLog is the log the test reads while handler goroutines may still write.
type lockedLog struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lockedLog) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text.Reset()
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// Hard-won: suspend checkpoint errors reached the terminal as 500 without a daemon log entry.
func TestTerminalSuspendInternalFailureIsLoggedWithRequestContext(t *testing.T) {
	log := &lockedLog{}
	logText := log.String
	// An internal failure is logged at Warn. The request log line of any
	// request that takes over 250 ms (a cold first request on a loaded
	// machine) is Info, and says nothing about a refusal.
	handler := slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelWarn})
	if !globalLogInIsolatedChild(t, "server::api::tests", "TestTerminalSuspendInternalFailureIsLoggedWithRequestContext", handler) {
		return
	}

	backend := &FakeBackend{profileBackend: true}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	terminal := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/json"}
	refused := request(app, http.MethodPost, "/api/v1/sessions/lifecycle/start", terminal,
		`{"operation":"suspend","options":{"session_id":"refused"}}`)
	if refused.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", refused.Code, refused.Body.String())
	}
	if got := logText(); got != "" {
		t.Fatalf("a refusal was logged: %s", got)
	}
	response := request(app, http.MethodPost, "/api/v1/sessions/lifecycle/start", terminal,
		`{"operation":"suspend","options":{"session_id":"session-1"}}`)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["error"]; got != "list structural Git state: not a directory" {
		t.Fatalf("error = %v", got)
	}
	wait := request(app, http.MethodPost, "/api/v1/sessions/lifecycle/wait", terminal,
		`{"session_id":"session-2","operation_id":"operation-1"}`)
	if wait.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", wait.Code, wait.Body.String())
	}
	sync := request(app, http.MethodPost, "/api/v1/sessions/session-3/sync",
		map[string]string{"Authorization": "Bearer terminal-token"}, "")
	if sync.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", sync.Code, sync.Body.String())
	}
	logged := logText()
	if got := strings.Count(logged, "HTTP API internal error"); got != 3 {
		t.Fatalf("internal error log entries = %d, want 3: %s", got, logged)
	}
	// slog's text handler writes `key=value`, quoting only values that need it;
	// tracing's fmt layer writes the span fields as `session_id="session-1"`.
	for _, expected := range []string{
		"level=WARN",
		"method=POST",
		"path=/api/v1/sessions/lifecycle/start",
		"session_id=session-1",
		"status=500",
		`error="list structural Git state: not a directory"`,
	} {
		if !strings.Contains(logged, expected) {
			t.Fatalf("missing %s: %s", expected, logged)
		}
	}
	var waitLine, syncLine string
	for _, line := range strings.Split(logged, "\n") {
		if waitLine == "" && strings.Contains(line, "/api/v1/sessions/lifecycle/wait") {
			waitLine = line
		}
		if syncLine == "" && strings.Contains(line, "sync fixture failed") {
			syncLine = line
		}
	}
	if !strings.Contains(waitLine, "session_id=session-2") {
		t.Fatalf("the wait entry lacks its session: %q", waitLine)
	}
	if !strings.Contains(syncLine, "/api/v1/sessions/session-3/sync") {
		t.Fatalf("the sync entry lacks its path: %q", syncLine)
	}
}

// A client that disconnects from an admitted mutation is not a daemon failure,
// and the failure the mutation later returns is logged with the request's
// context even though nobody is waiting for it. Rust's admitted task runs in
// the request span, so it logs its own failure.
func TestAdmittedMutationFailureAfterDisconnectIsLoggedWithRequestContext(t *testing.T) {
	log := &lockedLog{}
	if !globalLogInIsolatedChild(t, "server::api::tests", "TestAdmittedMutationFailureAfterDisconnectIsLoggedWithRequestContext", slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelWarn})) {
		return
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseMutation := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseMutation()
	state := &serverState{upgradeGate: core.NewGate()}
	app := NewRouter().
		Route(http.MethodPost, "/probe", func(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
			recordRequestSession(ctx, "session-1")
			return runAdmittedMutation(ctx, state, "probe", func(ctx context.Context) (*Response, error) {
				close(started)
				<-release
				return nil, errors.New("probe fixture failed")
			})
		}).
		Layer(requestTraceLayer).
		Serve(state)

	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	httpRequest := httptest.NewRequest(http.MethodPost, "/probe", nil).WithContext(ctx)
	served := make(chan struct{})
	go func() {
		defer close(served)
		app.ServeHTTP(httptest.NewRecorder(), httpRequest)
	}()
	select {
	case <-started:
	case <-served:
		t.Fatal("probe request exited before entering admitted mutation")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for probe request to enter admitted mutation")
	}
	disconnect()
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		releaseMutation()
		select {
		case <-served:
		case <-time.After(2 * time.Second):
		}
		t.Fatal("timed out waiting for probe request to exit after disconnect")
	}
	if got := log.String(); got != "" {
		t.Fatalf("the disconnect was logged: %s", got)
	}

	// The mutation keeps running without its caller, and its failure is logged
	// once, with the request's context, when it ends.
	releaseMutation()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(log.String(), "HTTP API internal error") {
		if time.Now().After(deadline) {
			t.Fatalf("the admitted failure was never logged: %q", log.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	logged := log.String()
	if got := strings.Count(logged, "HTTP API internal error"); got != 1 {
		t.Fatalf("internal error log entries = %d, want 1: %s", got, logged)
	}
	for _, expected := range []string{
		"level=WARN",
		"method=POST",
		"path=/probe",
		"session_id=session-1",
		"status=500",
		`error="probe fixture failed"`,
	} {
		if !strings.Contains(logged, expected) {
			t.Fatalf("missing %s: %s", expected, logged)
		}
	}
}

// wikiFailureBackend answers the SessionWiki reads: "disconnect" waits for the
// request to end and returns its context error, as a backend does when the
// client goes away; any other value fails for a real reason.
type wikiFailureBackend struct {
	*FakeBackend
	started chan struct{}
}

func (b *wikiFailureBackend) answer(ctx context.Context, which string) error {
	if which != "disconnect" {
		return errors.New("wiki index unreadable")
	}
	b.started <- struct{}{}
	<-ctx.Done()
	return ctx.Err()
}

func (b *wikiFailureBackend) WikiSyncWatch(ctx context.Context, epoch string, after uint64) (client.WikiSyncStatus, error) {
	return client.WikiSyncStatus{}, b.answer(ctx, epoch)
}

func (b *wikiFailureBackend) WikiSearch(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error) {
	return client.WikiSearchPage{}, b.answer(ctx, query)
}

type wikiOrderBackend struct {
	*FakeBackend
	status     client.WikiStatus
	recent     []bool
	tabs       []client.WikiSearchTab
	importable [][]client.WikiNativeKey
}

func (b *wikiOrderBackend) WikiSearch(ctx context.Context, query string, limit int, userOnly bool, recent bool, tab client.WikiSearchTab, importable ...[]client.WikiNativeKey) (client.WikiSearchPage, error) {
	b.recent = append(b.recent, recent)
	b.tabs = append(b.tabs, tab)
	if len(importable) != 0 {
		b.importable = append(b.importable, importable[0])
	}
	row := client.WikiRow{ID: "row"}
	if tab != "" {
		ended := "2026-01-01"
		row.Ended = &ended
	}
	return client.WikiSearchPage{Rows: []client.WikiRow{row}, Status: b.status}, nil
}

func TestWikiSearchPartialResultsForOlderDashboard(t *testing.T) {
	backend := &wikiOrderBackend{FakeBackend: &FakeBackend{}, status: client.WikiStatus{State: client.WikiIndexStateIndexing, Error: "unreadable archive"}}
	app := NewRouter().Route(http.MethodGet, "/wiki/search", wikiSearch).Serve(&serverState{subagent: backend})
	for _, tc := range []struct{ query, want string }{
		{"", ""},
		{"?archive_error=true", backend.status.Error},
	} {
		response := httptest.NewRecorder()
		app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/wiki/search"+tc.query, nil))
		var page client.WikiSearchPage
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Rows) != 1 || page.Rows[0].ID != "row" || page.Status.Error != tc.want {
			t.Fatalf("partial response: %s, %v", response.Body, err)
		}
		// The older dashboard accepts only the state field and known values.
		if tc.query == "" && !reflect.DeepEqual(jsonBody(t, response)["status"], map[string]any{"state": "indexing"}) {
			t.Fatalf("incompatible status: %s", response.Body)
		}
	}
}

func TestWikiSearchOrderIsRankUnlessRecentIsRequested(t *testing.T) {
	backend := &wikiOrderBackend{FakeBackend: &FakeBackend{}}
	state := &serverState{upgradeGate: core.NewGate(), subagent: backend, shutdown: context.Background()}
	app := NewRouter().Route(http.MethodGet, "/wiki/search", wikiSearch).Route(http.MethodPost, "/wiki/search", wikiSearch, disableBodyLimit).Layer(namedBodyLimit(maxBodyBytes)).Serve(state)
	for _, target := range []string{
		"/wiki/search?q=needle",
		"/wiki/search?q=needle&order=recent&tab=suspended",
		"/wiki/search?q=needle&tab=import",
		"/wiki/search?q=needle&tab=archived",
	} {
		response := httptest.NewRecorder()
		app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", target, response.Code, response.Body.String())
		}
		var page struct {
			Rows []json.RawMessage `json:"rows"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(target, "tab=") {
			if !bytes.Contains(page.Rows[0], []byte(`"ended":"2026-01-01"`)) {
				t.Fatalf("tabbed response: %s", response.Body.String())
			}
		} else {
			var old struct {
				ID           string  `json:"id"`
				Tool         string  `json:"tool"`
				Project      string  `json:"project"`
				Title        string  `json:"title"`
				Started      *string `json:"started"`
				Msgs         int64   `json:"msgs"`
				Preview      *string `json:"preview"`
				Archived     bool    `json:"archived"`
				NativeID     *string `json:"native_id"`
				Snippet      *string `json:"snippet"`
				HelSessionID *string `json:"hel_session_id"`
				Target       *string `json:"target"`
				Profile      *string `json:"profile"`
				Harness      *string `json:"harness"`
			}
			decoder := json.NewDecoder(bytes.NewReader(page.Rows[0]))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&old); err != nil {
				t.Fatalf("legacy response: %v", err)
			}
		}
	}
	if !reflect.DeepEqual(backend.recent, []bool{false, true, false, false}) {
		t.Fatalf("recent flags = %v, want [false true false false]", backend.recent)
	}
	for i, membership := range backend.importable {
		if membership != nil {
			t.Fatalf("GET %d supplied membership: %+v", i, membership)
		}
	}
	wantTabs := []client.WikiSearchTab{"", client.WikiSearchTabSuspended, client.WikiSearchTabImport, client.WikiSearchTabArchived}
	if !reflect.DeepEqual(backend.tabs, wantTabs) {
		t.Fatalf("tabs = %v, want %v", backend.tabs, wantTabs)
	}
	posted := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/wiki/search?q=needle&tab=import", strings.NewReader(`{"importable":[{"harness":"codex","native_id":"native-one"}]}`))
	request.Header.Set("Content-Type", "application/json")
	app.ServeHTTP(posted, request)
	if posted.Code != http.StatusOK || len(backend.importable) != 5 || !reflect.DeepEqual(backend.importable[4], []client.WikiNativeKey{{Harness: core.HarnessKindCodex, NativeID: "native-one"}}) {
		t.Fatalf("posted identities: status %d, values %+v", posted.Code, backend.importable)
	}
	for _, body := range []string{`{"importable":[]}`, `{}`} {
		emptyImport := httptest.NewRequest(http.MethodPost, "/wiki/search?q=needle&tab=import", strings.NewReader(body))
		emptyImport.Header.Set("Content-Type", "application/json")
		emptyImportResponse := httptest.NewRecorder()
		app.ServeHTTP(emptyImportResponse, emptyImport)
		if emptyImportResponse.Code != http.StatusOK || backend.importable[len(backend.importable)-1] == nil || len(backend.importable[len(backend.importable)-1]) != 0 {
			t.Fatalf("empty POST %s membership: %+v", body, backend.importable)
		}
	}
	keys := make([]client.WikiNativeKey, 50_000)
	for i := range keys {
		keys[i] = client.WikiNativeKey{Harness: core.HarnessKindCodex, NativeID: fmt.Sprintf("%036d", i)}
	}
	largeBody, err := json.Marshal(struct {
		Importable []client.WikiNativeKey `json:"importable"`
	}{keys})
	if err != nil {
		t.Fatal(err)
	}
	if len(largeBody) <= 3*1024*1024 {
		t.Fatalf("fixture only %d bytes", len(largeBody))
	}
	largeRequest := httptest.NewRequest(http.MethodPost, "/wiki/search?q=needle&tab=archived", bytes.NewReader(largeBody))
	largeRequest.Header.Set("Content-Type", "application/json")
	largeResponse := httptest.NewRecorder()
	app.ServeHTTP(largeResponse, largeRequest)
	if largeResponse.Code != http.StatusOK || len(backend.importable[len(backend.importable)-1]) != len(keys) {
		t.Fatalf("large Import set: status %d, %s", largeResponse.Code, largeResponse.Body.String())
	}
	emptyRequest := httptest.NewRequest(http.MethodPost, "/wiki/search?q=needle&tab=suspended", strings.NewReader(`{}`))
	emptyRequest.Header.Set("Content-Type", "application/json")
	emptyResponse := httptest.NewRecorder()
	app.ServeHTTP(emptyResponse, emptyRequest)
	if emptyResponse.Code != http.StatusOK {
		t.Fatalf("empty suspended body: %d %s", emptyResponse.Code, emptyResponse.Body.String())
	}
	response := httptest.NewRecorder()
	app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/wiki/search?q=needle&order=recent", nil))
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "recent order requires a search tab") {
		t.Fatalf("recent without tab: status = %d: %s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/wiki/search?q=needle&tab=unknown", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("unknown tab: status = %d: %s", response.Code, response.Body.String())
	}
}

// A client that disconnects during a SessionWiki sync watch or search is not a
// daemon failure, even though its handler words the backend's error into a
// message; a real backend failure is still logged with the request's context.
func TestSessionWikiDisconnectIsNotAnInternalFailureButABackendErrorIs(t *testing.T) {
	log := &lockedLog{}
	if !globalLogInIsolatedChild(t, "server::api::tests", "TestSessionWikiDisconnectIsNotAnInternalFailureButABackendErrorIs", slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelWarn})) {
		return
	}
	backend := &wikiFailureBackend{FakeBackend: &FakeBackend{}, started: make(chan struct{}, 1)}
	state := &serverState{upgradeGate: core.NewGate(), subagent: backend, shutdown: context.Background()}
	app := NewRouter().
		Route(http.MethodGet, "/wiki/sync/watch", wikiSyncWatch).
		Route(http.MethodGet, "/wiki/search", wikiSearch).
		Layer(requestTraceLayer).
		Serve(state)

	for _, target := range []string{"/wiki/sync/watch?after=0&epoch=", "/wiki/search?q="} {
		ctx, disconnect := context.WithCancel(context.Background())
		httpRequest := httptest.NewRequest(http.MethodGet, target+"disconnect", nil).WithContext(ctx)
		served := make(chan struct{})
		go func() {
			defer close(served)
			app.ServeHTTP(httptest.NewRecorder(), httpRequest)
		}()
		select {
		case <-backend.started:
		case <-served:
			t.Fatalf("%s: request exited before reaching the wiki backend", target)
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: timed out waiting for the wiki backend to start", target)
		}
		disconnect()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: timed out waiting for the cancelled request to finish", target)
		}
		if got := log.String(); got != "" {
			t.Fatalf("%s: the disconnect was logged: %s", target, got)
		}

		response := getWith(app, target+"broken", nil)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("%s: status = %d, want 500: %s", target, response.Code, response.Body.String())
		}
		logged := log.String()
		path, _, _ := strings.Cut(target, "?")
		for _, expected := range []string{
			"level=WARN",
			"msg=\"HTTP API internal error\"",
			"method=GET",
			"path=" + path,
			"status=500",
			"wiki index unreadable",
		} {
			if !strings.Contains(logged, expected) {
				t.Fatalf("%s: missing %s: %s", target, expected, logged)
			}
		}
		if got := strings.Count(logged, "HTTP API internal error"); got != 1 {
			t.Fatalf("%s: internal error log entries = %d, want 1: %s", target, got, logged)
		}
		log.Reset()
	}
}

// The automatic primary profile selection of `POST /api/v1/actions` makes its
// failure with ApiFailureFromError before the viewer action maps it to the
// ApiError it answers with, so the failure is logged at its creation and the
// response keeps its message.
func TestAutomaticPrimarySelectionFailureIsLoggedAndKeepsItsResponse(t *testing.T) {
	log := &lockedLog{}
	if !globalLogInIsolatedChild(t, "server::api::tests", "TestAutomaticPrimarySelectionFailureIsLoggedAndKeepsItsResponse", slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelWarn})) {
		return
	}
	// The fake reports no session profile candidates, an untyped failure.
	backend := &FakeBackend{subagentConfiguration: &core.SubagentConfig{
		Primary: []core.SubagentChoice{{Model: "kimi-code/k3"}, {Model: "codex/gpt-5"}},
	}}
	app, _ := apiApp(t, backend, nil)
	response := postJSON(app, "/api/v1/actions", apiBearer, `{"action":"new","bundle_id":"b","target_id":"t"}`)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["error"]; got != "session profile candidates are unavailable" {
		t.Fatalf("error = %v", got)
	}
	logged := log.String()
	if got := strings.Count(logged, "HTTP API internal error"); got != 1 {
		t.Fatalf("internal error log entries = %d, want 1: %s", got, logged)
	}
	for _, expected := range []string{
		"level=WARN",
		"method=POST",
		"path=/api/v1/actions",
		"status=500",
		`error="session profile candidates are unavailable"`,
	} {
		if !strings.Contains(logged, expected) {
			t.Fatalf("missing %s: %s", expected, logged)
		}
	}
}

func TestImportAcknowledgementKeepsAdmissionWithItsResponseBytes(t *testing.T) {
	gate := core.NewGate()
	admission, err := gate.EnterUnlessDraining("import registration")
	if err != nil {
		t.Fatal(err)
	}
	response := importAcknowledgement(admission)
	if response.Status != http.StatusOK {
		t.Fatalf("status = %d", response.Status)
	}
	if gate.TryClose() {
		t.Fatal("the response holds the admission before its bytes are written")
	}

	bytesRead, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(bytesRead) != "{}" {
		t.Fatalf("body = %q", bytesRead)
	}
	if gate.TryClose() {
		t.Fatal("reading the bytes does not release the admission: the writer has not finished with them")
	}

	// Closing the body is the writer finishing with the bytes.
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if !gate.TryClose() {
		t.Fatal("the admission is released with the body")
	}
}

// xorshift is the noise generator of the large-file test: incompressible input
// keeps the gzip encoder from reading the whole artifact before emitting its
// first frame.
func noisePayload(length int) []byte {
	noise := uint64(0x2545_f491_4f6c_dd1d)
	payload := make([]byte, length)
	for i := range payload {
		noise ^= noise << 13
		noise ^= noise >> 7
		noise ^= noise << 17
		payload[i] = byte(noise)
	}
	return payload
}

// Hard-won: #1544: normal EOF on shutdown could publish a truncated gzip download.
func TestTheFileRouteServesFilesAndZippedDirectoriesWithThePathTheyResolvedTo(t *testing.T) {
	fetch := func(kind checkpoint.FetchedKind, path string, payload []byte) (http.Handler, *FakeBackend) {
		backend := &FakeBackend{file: fetchedFixture(t, kind, path, payload)}
		app, _ := apiApp(t, backend, nil)
		return app, backend
	}
	get := func(app http.Handler, path string) *httptest.ResponseRecorder {
		return getWith(app, "/api/v1/sessions/session-1/files?path="+core.FormURLEncode(path), apiBearer)
	}

	app, backend := fetch(checkpoint.FetchedKindFile, "/workspace/app/README.md", []byte("file bytes"))
	response := get(app, "README.md")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	if got := response.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("content type = %q", got)
	}
	if got := response.Header().Get("Content-Length"); got != "10" {
		t.Fatalf("content length = %q", got)
	}
	resolved, ok := DecodeFetchedPath([]byte(response.Header().Get(FetchedPathHeader)))
	if !ok || resolved != "/workspace/app/README.md" {
		t.Fatalf("resolved path = %q, %v", resolved, ok)
	}
	if got := response.Body.String(); got != "file bytes" {
		t.Fatalf("body = %q", got)
	}
	if got := response.Header().Get(FetchedOSHeader); got != "posix" {
		t.Fatalf("target system = %q", got)
	}

	// A Windows target says so, also for a path written with slashes.
	windowsApp, windowsBackend := fetch(checkpoint.FetchedKindFile, "//server/share/README.md", []byte("share bytes"))
	windowsBackend.file.SourceOS = core.SshHostOsWindows
	response = get(windowsApp, `\\server\share\README.md`)
	if got := response.Header().Get(FetchedOSHeader); got != "windows" {
		t.Fatalf("target system = %q", got)
	}
	if resolved, ok := DecodeFetchedPath([]byte(response.Header().Get(FetchedPathHeader))); !ok || resolved != "//server/share/README.md" {
		t.Fatalf("resolved path = %q, %v", resolved, ok)
	}

	// Incompressible input keeps the gzip encoder from reading the whole
	// artifact before emitting its first frame.
	payload := noisePayload(256 * 1024)
	largeApp, _ := fetch(checkpoint.FetchedKindFile, "/tmp/large.bin", payload)
	response = get(largeApp, "/tmp/large.bin")
	if got := response.Header().Get("Content-Length"); got != strconv.Itoa(len(payload)) {
		t.Fatalf("content length = %q", got)
	}
	if !bytes.Equal(response.Body.Bytes(), payload) {
		t.Fatal("the large body differs")
	}

	// A slow download must release the server on shutdown, not retain its
	// remaining payload or keep daemon replacement waiting for a consumer.
	streamingBackend := &FakeBackend{file: fetchedFixture(t, checkpoint.FetchedKindFile, "/tmp/large.bin", payload)}
	streamApp, _ := apiApp(t, streamingBackend, nil)
	stream := openStream(t, streamApp, "/api/v1/sessions/session-1/files?path=/tmp/large.bin", map[string]string{
		"Authorization":   "Bearer test-api-token",
		"Accept-Encoding": "gzip",
	})
	if got := stream.header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("content encoding = %q", got)
	}
	if got := stream.header.Get("Content-Length"); got != "" {
		t.Fatalf("a compressed body has no content length, got %q", got)
	}
	if first := stream.next(t); len(first) >= len(payload) {
		t.Fatalf("the first frame is %d bytes of %d", len(first), len(payload))
	}
	streamingBackend.cancelShutdown()
	stream.rest(t)
	if !stream.aborted.Load() {
		t.Fatal("shutdown must fail a gzip body, not finish a partial download normally")
	}

	// Manual restart has no upgrade gate closure. An interrupted preparation
	// still tells a CLI GET that it is safe to reconnect and repeat the read.
	pendingBackend := &FakeBackend{filePending: true}
	pendingApp, _ := apiApp(t, pendingBackend, nil)
	pendingBackend.cancelShutdown()
	response = get(pendingApp, "/tmp/large.bin")
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	if got := jsonBody(t, response)["code"]; got != DaemonHandoffCode {
		t.Fatalf("code = %v", got)
	}
	probe := getWith(pendingApp, "/api/v1/sessions", nil)
	if probe.Code != http.StatusServiceUnavailable {
		t.Fatalf("probe status = %d, want 503", probe.Code)
	}
	if got := probe.Header().Get(UpgradeHeader); got != "pending" {
		t.Fatalf("fresh unauthenticated probes must not identify a shutting-down daemon as healthy: %s = %q", UpgradeHeader, got)
	}

	// A `..` names a sibling repository in a multi-repo bundle, and an
	// absolute path names a report directory or scratch outside the agent's
	// directory. Only the daemon and the target know what each may reach, so
	// both are passed on rather than refused here (#1079, #1327).
	for _, path := range []string{"../lib/README.md", "/workspace/.mj-agents/c1/report.md"} {
		if got := get(app, path).Code; got != http.StatusOK {
			t.Fatalf("%s: status = %d", path, got)
		}
	}
	for _, path := range []string{"", "a\x00b"} {
		if got := get(app, path).Code; got != http.StatusBadRequest {
			t.Fatalf("%q: status = %d, want 400", path, got)
		}
	}
	wantPaths := []fakeFilePath{
		{Path: "README.md", Mode: checkpoint.FetchMode{}},
		{Path: "../lib/README.md", Mode: checkpoint.FetchMode{}},
		{Path: "/workspace/.mj-agents/c1/report.md", Mode: checkpoint.FetchMode{}},
	}
	if got := backend.filePaths.All(); !reflect.DeepEqual(got, wantPaths) {
		t.Fatalf("an empty path is not sent to the backend: %+v", got)
	}

	// `list=true` asks the target for a listing, which answers JSON.
	app, backend = fetch(checkpoint.FetchedKindListing, "/tmp/probes", []byte("{}"))
	response = getWith(app, "/api/v1/sessions/session-1/files?path=/tmp/probes&list=true", apiBearer)
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content type = %q", got)
	}
	if got, want := backend.filePaths.All(), []fakeFilePath{{Path: "/tmp/probes", Mode: checkpoint.FetchMode{List: true}}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("paths = %+v", got)
	}

	// A directory arrives as a zip archive. The resolved path is not header
	// text as it stands, so it travels encoded and decodes to what it was.
	const directory = "/tmp/rust veto/é&x=1%2F\xff"
	app, backend = fetch(checkpoint.FetchedKindDirectory, directory, []byte("PK zip"))
	response = get(app, " /tmp/rust veto\xff ")
	if got := backend.filePaths.All(); len(got) != 1 || got[0].Path != " /tmp/rust veto\xff " {
		t.Fatalf("the path lost bytes: %+v", got)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	if got := response.Header().Get("Content-Type"); got != "application/zip" {
		t.Fatalf("content type = %q", got)
	}
	resolved, ok = DecodeFetchedPath([]byte(response.Header().Get(FetchedPathHeader)))
	if !ok || resolved != directory {
		t.Fatalf("resolved path = %q, %v", resolved, ok)
	}
}

func TestDiffRoutePreservesRepeatedPathsAndExportServesPatchBytesWithANotice(t *testing.T) {
	notice := "relative to saved HEAD\r\nx-injected: 1 é"
	diff := `{"diff":"+new\n","base":"aaaa","head":"bbbb","tracked_files":[{"path":"tracked","insertions":1,"deletions":0,"binary":false}],"untracked_files":["new.txt"],"untracked_total":1}`
	backend := &FakeBackend{
		diff: &diff,
		patch: &ExportPatch{
			Bytes:  []byte("diff --git a/f b/f\n+caf\xe9 \xff\n"),
			Notice: &notice,
		},
	}
	app, _ := apiApp(t, backend, nil)
	response := getWith(app, "/api/v1/sessions/session-1/diff?base=HEAD%5E&json=true&path=-literal&path=src%2Ffile+%26+notes&path=", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	tracked, _ := body["tracked_files"].([]any)
	if len(tracked) != 1 || tracked[0].(map[string]any)["path"] != "tracked" {
		t.Fatalf("tracked files = %v", body["tracked_files"])
	}
	if untracked, _ := body["untracked_files"].([]any); len(untracked) != 1 || untracked[0] != "new.txt" {
		t.Fatalf("untracked files = %v", body["untracked_files"])
	}
	if body["untracked_total"] != float64(1) {
		t.Fatalf("untracked total = %v", body["untracked_total"])
	}

	response = postJSON(app, "/api/v1/sessions/session-1/export", apiBearer, `{"kind":"patch"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d", response.Code)
	}
	if got := response.Header().Get("Content-Type"); got != "text/x-diff" {
		t.Fatalf("content type = %q", got)
	}
	if got := response.Header().Get(ExportNoticeHeader); got != "relative to saved HEAD??x-injected: 1 ?" {
		t.Fatalf("notice = %q", got)
	}
	if got := response.Header().Get("x-injected"); got != "" {
		t.Fatalf("the notice split the response: x-injected = %q", got)
	}
	if got, want := response.Body.Bytes(), []byte("diff --git a/f b/f\n+caf\xe9 \xff\n"); !bytes.Equal(got, want) {
		t.Fatalf("patch bytes = %q", got)
	}
	if got := backend.patchRequests.All(); !reflect.DeepEqual(got, []string{"session-1"}) {
		t.Fatalf("patch requests = %v", got)
	}
	base := "HEAD^"
	want := []DiffOptions{{Base: &base, JSON: true, Paths: []string{"-literal", "src/file & notes", ""}}}
	if got := backend.diffOptions.All(); !reflect.DeepEqual(got, want) {
		t.Fatalf("diff options = %+v", got)
	}
}

// shutdownInterruptsAnExport drives one export whose backend work never ends
// until the shutdown cancels it.
func shutdownInterruptsAnExport(t *testing.T, kind string, configure func(backend *FakeBackend, dropped *atomic.Bool), requested func(backend *FakeBackend) bool) {
	t.Helper()
	dropped := &atomic.Bool{}
	backend := &FakeBackend{}
	configure(backend, dropped)
	app, _ := apiApp(t, backend, nil)
	exported := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/export", jsonAPIHeaders, `{"kind":"`+kind+`"}`)
	waitFor(t, "the export to reach the backend", func() bool { return requested(backend) })
	if dropped.Load() {
		t.Fatal("the export's work ended before the shutdown")
	}
	backend.cancelShutdown()
	response := awaitResponse(t, exported)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	if got := jsonBody(t, response)["code"]; got != DaemonHandoffCode {
		t.Fatalf("code = %v", got)
	}
	if !dropped.Load() {
		t.Fatal("the export's work must be dropped, not left running")
	}
}

func TestShutdownInterruptsAPatchExportAndDropsItsWork(t *testing.T) {
	shutdownInterruptsAnExport(t, "patch",
		func(backend *FakeBackend, dropped *atomic.Bool) { backend.patchPending = dropped },
		func(backend *FakeBackend) bool { return backend.patchRequests.Len() > 0 })
}

func TestShutdownInterruptsABundleExportAndDropsItsWork(t *testing.T) {
	shutdownInterruptsAnExport(t, "bundle",
		func(backend *FakeBackend, dropped *atomic.Bool) { backend.bundlePending = dropped },
		func(backend *FakeBackend) bool { return backend.bundleRequests.Len() > 0 })
}

func TestAnEmptyBundleIsRefusedRatherThanServedAsAnEmptyFile(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := postJSON(app, "/api/v1/sessions/session-1/export", apiBearer, `{"kind":"bundle"}`)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", response.Code)
	}
	if got := jsonBody(t, response)["error"]; got != "no commits beyond the session base" {
		t.Fatalf("error = %v", got)
	}

	app, _ = apiApp(t, &FakeBackend{bundleFails: true}, nil)
	response = postJSON(app, "/api/v1/sessions/session-1/export", apiBearer, `{"kind":"bundle"}`)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}
	if got := jsonBody(t, response)["error"]; got != "checkpoint storage failed" {
		t.Fatalf("error = %v", got)
	}
}

func TestBundleExportDistinguishesDeferralFromFailure(t *testing.T) {
	for _, fails := range []bool{false, true} {
		app, _ := apiApp(t, &FakeBackend{bundleFails: fails}, nil)
		response := postJSON(app, "/api/v1/sessions/session-1/export", apiBearer, `{"kind":"bundle"}`)
		want := http.StatusConflict
		if fails {
			want = http.StatusInternalServerError
		}
		if response.Code != want {
			t.Fatalf("fails=%v: status = %d, want %d", fails, response.Code, want)
		}
	}
}

func TestMissingTargetAccessReturnsActionableConflictForBranchAndBundleExports(t *testing.T) {
	for _, body := range []string{`{"kind":"bundle"}`, `{"kind":"branch","branch":"saved-work"}`} {
		app, _ := apiApp(t, &FakeBackend{targetAccessMissing: true}, nil)
		response := postJSON(app, "/api/v1/sessions/session-1/export", apiBearer, body)
		if response.Code != http.StatusConflict {
			t.Fatalf("%s: status = %d, want 409: %s", body, response.Code, response.Body.String())
		}
		message, _ := jsonBody(t, response)["error"].(string)
		if !strings.Contains(message, "session-1") || !strings.Contains(message, "podman") || !strings.Contains(message, "Restore") {
			t.Fatalf("%s: %s", body, message)
		}
	}
}

func TestFileUploadAcceptsLargeBinaryBodiesAndRejectsUnsafePathsAndLimits(t *testing.T) {
	backend := &FakeBackend{}
	app, server := apiApp(t, backend, idleLiveSession)
	payload := make([]byte, 3*1024*1024)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	response := serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=input/data.bin&overwrite=true", bytes.NewReader(payload)), within, "the upload did not finish")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["bytes"]; got != float64(len(payload)) {
		t.Fatalf("bytes = %v", got)
	}
	writes := backend.fileWrites.All()
	if len(writes) == 0 || writes[0].Path != "input/data.bin" || !bytes.Equal(writes[0].Bytes, payload) || !writes[0].Overwrite {
		t.Fatalf("the first write is not the upload: %d writes", len(writes))
	}
	// As with reads, how far `..` may climb depends on the session's layout, so
	// only an absolute or empty path is refused here (#1079).
	for _, path := range []string{"/absolute", ""} {
		response := serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path="+path, strings.NewReader("bad")), within, "the refusal did not finish")
		if response.Code != http.StatusBadRequest {
			t.Fatalf("path %q: status = %d, want 400", path, response.Code)
		}
	}
	// Invalid Content-Length header is rejected with 400.
	badLength := putRequest("/api/v1/sessions/session-1/files?path=badlen", strings.NewReader("bad"))
	badLength.Header.Set("Content-Length", "not-a-number")
	if response := serveWithin(t, app, badLength, within, "the refusal did not finish"); response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	// Payloads over 16 MiB are streamed without a 413 cap (#1613).
	over16MiB := int(checkpoint.MaxSessionFileBytes) + 1
	large := putRequest("/api/v1/sessions/session-1/files?path=large", bytes.NewReader(make([]byte, over16MiB)))
	large.Header.Set("Content-Length", strconv.Itoa(over16MiB))
	response = serveWithin(t, app, large, within, "the large upload did not finish")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["bytes"]; got != float64(over16MiB) {
		t.Fatalf("bytes = %v", got)
	}
	server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) { firstSession(snapshot).IsIdle = false })
	response = serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=busy", strings.NewReader("bad")), within, "the refusal did not finish")
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", response.Code)
	}
	if got := backend.fileWrites.Len(); got != 2 {
		t.Fatalf("%d writes, want 2", got)
	}
}

// currentVMRSSKiB is the process's resident set from /proc, or false where
// there is none.
func currentVMRSSKiB() (uint64, bool) {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(status), "\n") {
		if rest, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				return 0, false
			}
			value, err := strconv.ParseUint(fields[0], 10, 64)
			return value, err == nil
		}
	}
	return 0, false
}

// patternBody is an upload body generated on the fly: total bytes in chunks
// of chunk bytes, every chunk filled with fill(index), each also fed to hash.
type patternBody struct {
	chunk, total int
	fill         func(index int) byte
	hash         io.Writer
	sent         int
}

// Read fills p itself, so the body allocates nothing per chunk and the
// upload's memory is the server's alone.
func (b *patternBody) Read(p []byte) (int, error) {
	if b.sent >= b.total {
		return 0, io.EOF
	}
	value := b.fill(b.sent / b.chunk)
	count := min(len(p), b.chunk-b.sent%b.chunk, b.total-b.sent)
	for i := range count {
		p[i] = value
	}
	if b.hash != nil {
		_, _ = b.hash.Write(p[:count]) // a hash's Write never fails
	}
	b.sent += count
	return count, nil
}

// failingBody yields one chunk and then a failure, as a client that
// disconnects mid-stream.
type failingBody struct {
	first []byte
	err   error
}

func (b *failingBody) Read(p []byte) (int, error) {
	if len(b.first) > 0 {
		count := copy(p, b.first)
		b.first = b.first[count:]
		return count, nil
	}
	return 0, b.err
}

// Hard-won: #1613: PUT /api/v1/sessions/{id}/files must stream files > 16 MiB end-to-end with bounded memory and reject mid-stream errors without publishing.
func TestStreamingFileUploadHandles200MibBoundedRssAndTruncationSafety(t *testing.T) {
	// VmRSS measures the whole process, including any other tests running in it.
	if runtime.GOOS == "linux" && !inIsolatedStore(t, "TestStreamingFileUploadHandles200MibBoundedRssAndTruncationSafety") {
		return
	}
	workspace := t.TempDir()
	backend := &FakeBackend{fileWriteRoot: &workspace}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) { firstSession(snapshot).IsIdle = true })

	// 1. Stream 200 MiB on the fly (never allocating 200 MiB in RAM) and verify
	//    exact byte count, SHA-256, and bounded process RSS.
	const totalBytes = 200 * 1024 * 1024
	const chunkSize = 64 * 1024
	expectedHash := sha256.New()
	body := &patternBody{chunk: chunkSize, total: totalBytes, fill: func(index int) byte { return byte((index * 31) % 251) }, hash: expectedHash}
	// A first request loads what every request uses once (the interface
	// catalogs, about 16 MB of allocations); measure from after it, so the
	// growth is the large upload's own.
	warm := serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=warm.bin", strings.NewReader("warm")), within, "the warm-up upload did not finish")
	if warm.Code != http.StatusOK {
		t.Fatalf("warm-up status = %d: %s", warm.Code, warm.Body.String())
	}
	rssBefore, haveRSS := currentVMRSSKiB()

	upload := putRequest("/api/v1/sessions/session-1/files?path=big/200mib.bin", body)
	upload.Header.Set("Content-Length", strconv.Itoa(totalBytes))
	response := serveWithin(t, app, upload, 2*time.Minute, "the 200 MiB upload did not finish")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["bytes"]; got != float64(totalBytes) {
		t.Fatalf("bytes = %v", got)
	}
	if after, ok := currentVMRSSKiB(); haveRSS && ok {
		var deltaMiB uint64
		if after > rssBefore {
			deltaMiB = (after - rssBefore) / 1024
		}
		t.Logf("200 MiB streaming upload VmRSS: before=%d KiB, after=%d KiB, delta=%d MiB", rssBefore, after, deltaMiB)
		if deltaMiB >= 64 {
			t.Fatalf("200 MiB streaming upload grew VmRSS by %d MiB (before=%d KiB, after=%d KiB)", deltaMiB, rssBefore, after)
		}
	}

	destination := filepath.Join(workspace, "big/200mib.bin")
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != totalBytes {
		t.Fatalf("size = %d", info.Size())
	}
	file, err := os.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	actualHash := sha256.New()
	if _, err := io.Copy(actualHash, file); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if !bytes.Equal(actualHash.Sum(nil), expectedHash.Sum(nil)) {
		t.Fatal("the stored file differs from the upload")
	}

	// 2. Chunked upload (no Content-Length) > 64 KiB (pipe buffer boundary).
	chunked := &patternBody{chunk: 64 * 1024, total: 4 * 64 * 1024, fill: func(index int) byte { return byte(index + 1) }}
	response = serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=chunked.bin", chunked), within, "the chunked upload did not finish")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if got := jsonBody(t, response)["bytes"]; got != float64(256*1024) {
		t.Fatalf("bytes = %v", got)
	}
	if info, err := os.Stat(filepath.Join(workspace, "chunked.bin")); err != nil || info.Size() != 256*1024 {
		t.Fatalf("chunked.bin: %v, %v", info, err)
	}

	// 3. Mid-stream body error (both with Content-Length and chunked) must NOT
	//    publish a partial file or leave a `.tmp` file behind.
	for _, failing := range []struct {
		name    string
		withLen bool
	}{{"err-len.bin", true}, {"err-chunked.bin", false}} {
		broken := &failingBody{first: bytes.Repeat([]byte{0xaa}, 64*1024), err: errors.New("simulated mid-stream disconnect")}
		httpRequest := putRequest("/api/v1/sessions/session-1/files?path="+failing.name, broken)
		if failing.withLen {
			httpRequest.Header.Set("Content-Length", strconv.Itoa(128*1024))
		}
		response := serveWithin(t, app, httpRequest, within, "the broken upload did not finish")
		if response.Code >= 200 && response.Code < 300 {
			t.Fatalf("%s: status = %d", failing.name, response.Code)
		}
		if _, err := os.Stat(filepath.Join(workspace, failing.name)); err == nil {
			t.Fatalf("%s was published", failing.name)
		}
	}
	entries, err := os.ReadDir(workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file: %s", entry.Name())
		}
	}

	// 4. Overwrite=false vs overwrite=true and symlink refusal on the streaming path.
	response = serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=chunked.bin", strings.NewReader("nope")), within, "the refusal did not finish")
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", response.Code)
	}
	response = serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=chunked.bin&overwrite=true", strings.NewReader("replaced")), within, "the overwrite did not finish")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if content, err := os.ReadFile(filepath.Join(workspace, "chunked.bin")); err != nil || string(content) != "replaced" {
		t.Fatalf("chunked.bin = %q, %v", content, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(workspace, "chunked.bin"), filepath.Join(workspace, "link.bin")); err != nil {
			t.Fatal(err)
		}
		response = serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=link.bin&overwrite=true", strings.NewReader("escape")), within, "the symlink refusal did not finish")
		if response.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409", response.Code)
		}
		if content, err := os.ReadFile(filepath.Join(workspace, "chunked.bin")); err != nil || string(content) != "replaced" {
			t.Fatalf("chunked.bin = %q, %v", content, err)
		}
	}
}

func TestPausedStreamingUploadUnblocksOnEarlyRejectAndAbort(t *testing.T) {
	// 1. Paused body + early rejection (existing destination without overwrite)
	//    must answer 409 immediately instead of waiting for more body bytes.
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "exists.bin"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	backend := &FakeBackend{fileWriteRoot: &workspace}
	app, _ := apiApp(t, backend, func(snapshot *ViewerSnapshot) { firstSession(snapshot).IsIdle = true })
	// The body never produces anything, as `stream::pending()`.
	paused, pausedWriter := io.Pipe()
	t.Cleanup(func() { pausedWriter.Close() })
	response := serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=exists.bin", paused), 5*time.Second,
		"early reject must not wait for paused upload body")
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", response.Code, response.Body.String())
	}
	if content, err := os.ReadFile(filepath.Join(workspace, "exists.bin")); err != nil || string(content) != "keep" {
		t.Fatalf("exists.bin = %q, %v", content, err)
	}

	// 2. Client sends one chunk then pauses while the backend's workspace
	//    barrier fails and aborts the upload body; the blocked reader must
	//    wake immediately instead of wedging the transfer.
	backend = &FakeBackend{abortUploadAfterReadStarts: true}
	app, _ = apiApp(t, backend, func(snapshot *ViewerSnapshot) { firstSession(snapshot).IsIdle = true })
	stalled, stalledWriter := io.Pipe()
	t.Cleanup(func() { stalledWriter.Close() })
	go func() {
		// One chunk, then nothing: the pipe is held open until cleanup.
		_, _ = stalledWriter.Write([]byte("partial"))
	}()
	response = serveWithin(t, app, putRequest("/api/v1/sessions/session-1/files?path=stalled.bin", stalled), 5*time.Second,
		"aborted upload must unblock paused reader and finish promptly")
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", response.Code, response.Body.String())
	}
}

func TestStructuredInputsAreListedValidatedAndForwarded(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).PendingElicitations = []core.ElicitationRequest{inputRequest(t)}
	})
	response := getWith(app, "/api/v1/sessions/session-1/elicitations", apiBearer)
	var listed []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil || len(listed) == 0 {
		t.Fatalf("body = %s: %v", response.Body.String(), err)
	}
	if listed[0]["id"] != "question-1" {
		t.Fatalf("id = %v", listed[0]["id"])
	}
	response = postJSON(app, "/api/v1/sessions/session-1/elicitations/question-1", apiBearer, `{"action":"accept","content":{}}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	if action, ok, _ := server.actions.TryRecv(); ok {
		t.Fatalf("a refused answer reached the controller: %+v", action.Action)
	}
	forwarded := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/elicitations/question-1", jsonAPIHeaders,
		`{"action":"accept","content":{"name":"example"}}`)
	action, ok := server.actions.Recv(contextWithin(t))
	if !ok {
		t.Fatal("the answer never reached the controller")
	}
	respond, isRespond := action.Action.(ControllerActionRespondElicitation)
	if !isRespond || respond.ElicitationID != "question-1" {
		t.Fatalf("action = %#v", action.Action)
	}
	action.Reply.Send(ActionOutcomeAccepted{})
	if response := awaitResponse(t, forwarded); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

// contextWithin is a context that ends when the test's wait time does.
func contextWithin(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	t.Cleanup(cancel)
	return ctx
}

func TestExportRefusalIsWordedInTheRequestsLanguage(t *testing.T) {
	words := l10n.Msg("session %s has no live target; resume it first", "session-1")
	app, _ := apiApp(t, &FakeBackend{}, nil)
	for _, language := range []string{"en", "fr", "es", "pt-BR"} {
		headers := map[string]string{"Authorization": "Bearer test-api-token", "Accept-Language": language}
		response := getWith(app, "/api/v1/sessions/session-1/files?path=README.md", headers)
		var body struct{ Error string }
		want := words.In(l10n.For(l10n.FromAcceptLanguage(language)))
		if response.Code != http.StatusConflict || json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Error != want || (language == "fr" && body.Error == words.English()) {
			t.Errorf("%s: got %d %s, want localized conflict %q", language, response.Code, response.Body, want)
		}
	}
}

func TestExportRecoveryNoticesUseTheRequestLanguage(t *testing.T) {
	recovery := l10n.Msg("session %s has no live target; resume it first", "session-1")
	base := "relative to saved HEAD"
	data := []byte{0, 0xff, 0x42}
	app, _ := apiApp(t, &FakeBackend{
		patch:  &ExportPatch{Bytes: data, Notice: &base, RecoveryNotice: recovery},
		bundle: &BundleExport{Repository: "repo", Bytes: data, RecoveryNotice: recovery},
	}, nil)
	headers := map[string]string{"Authorization": "Bearer test-api-token", "Accept-Language": "es"}
	translated := recovery.In(l10n.For(l10n.FromAcceptLanguage("es")))
	for _, kind := range []string{"patch", "bundle"} {
		response := postJSON(app, "/api/v1/sessions/session-1/export", headers, `{"kind":"`+kind+`"}`)
		if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), data) {
			t.Fatalf("%s: status %d, bytes %q", kind, response.Code, response.Body.Bytes())
		}
		want := translated
		if kind == "patch" {
			want += " " + base
		} else if got := response.Header().Get("Content-Disposition"); got != `attachment; filename="session-1-repo.bundle"` {
			t.Errorf("bundle disposition = %q", got)
		}
		values := response.Header().Values(ExportNoticeHeader)
		if len(values) != 1 || !strings.HasPrefix(values[0], "=?utf-8?") {
			t.Fatalf("%s: expected one MIME-encoded notice, got %q", kind, values)
		}
		if got, err := (&mime.WordDecoder{}).DecodeHeader(values[0]); err != nil || got != want {
			t.Errorf("%s: notice %q, error %v, want %q", kind, got, err, want)
		}
	}
}
