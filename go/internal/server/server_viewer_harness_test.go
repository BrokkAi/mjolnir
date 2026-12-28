// The harness of the viewer tests ported from mj-server/src/server/tests.rs:
// `app()` and its variants, the capturing backend (`ViewerBackend` there), the
// plain cookie of `cookie()` and `post_action`.

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// viewerReceiptCall is the `mark_conversation_read` request a test answers
// (`ReceiptCall`).
type viewerReceiptCall struct {
	sessionID string
	through   uint64
	reply     *oneshotSender[InnerResult[unit, string]]
}

type viewerNewPreflightCall struct {
	additionalMounts []core.AdditionalMount
	reply            *oneshotSender[InnerResult[client.PreflightNew, PreflightFailure]]
}

type viewerCompletePathCall struct {
	prefix string
	reply  *oneshotSender[InnerResult[core.PathCompletion, string]]
}

type viewerResumePreflightCall struct {
	reply *oneshotSender[InnerResult[PreflightResume, PreflightFailure]]
}

type viewerDiscoverProjectsCall struct {
	// ctx ends when the request that asked is abandoned.
	ctx   context.Context
	reply *oneshotSender[InnerResult[core.ProjectDiscovery, PreflightFailureController]]
}

// viewerPreflightCall is Rust's `PreflightCall`: exactly one member is set.
type viewerPreflightCall struct {
	newSession   *viewerNewPreflightCall
	resume       *viewerResumePreflightCall
	completePath *viewerCompletePathCall
	discover     *viewerDiscoverProjectsCall
}

// callBackend is the `ViewerBackend` of tests.rs: a backend whose viewer calls
// are captured on channels a test answers; every other call is the test
// backend's.
type callBackend struct {
	viewerTestBackend
	bundles    *async.MpscSender[BundleCall]
	receipts   *async.MpscSender[viewerReceiptCall]
	preflights *async.MpscSender[viewerPreflightCall]
	// stored is signalled by each stored-state call that reaches the backend.
	stored chan struct{}
}

func (b *callBackend) SaveDraft(context.Context, string, string, string) (InnerResult[unit, string], error) {
	if b.stored == nil {
		return InnerResult[unit, string]{}, apiErrorControllerUnavailable()
	}
	b.stored <- struct{}{}
	return InnerOk[unit, string](unit{}), nil
}

func (b *callBackend) PromptHistory(context.Context, string, string, string) (InnerResult[ViewerPromptHistory, string], error) {
	if b.stored == nil {
		return InnerResult[ViewerPromptHistory, string]{}, apiErrorControllerUnavailable()
	}
	b.stored <- struct{}{}
	return InnerOk[ViewerPromptHistory, string](ViewerPromptHistory{}), nil
}

func (b *callBackend) CreateBundle(ctx context.Context, source string, _ *[]string, discovered, _ bool, admission *core.UpgradeWork) (InnerResult[CreateBundleResponse, BundleFailure], error) {
	defer admission.Release()
	if b.bundles == nil {
		return InnerResult[CreateBundleResponse, BundleFailure]{}, apiErrorControllerUnavailable()
	}
	return captureViewerCall(ctx, *b.bundles, func(reply *oneshotSender[InnerResult[CreateBundleResponse, BundleFailure]]) BundleCall {
		return BundleCall{Source: source, Discovered: discovered, Reply: reply}
	})
}

func (b *callBackend) MarkConversationRead(ctx context.Context, _ string, sessionID string, through uint64) (InnerResult[unit, string], error) {
	if b.receipts == nil {
		return InnerResult[unit, string]{}, apiErrorControllerUnavailable()
	}
	return captureViewerCall(ctx, *b.receipts, func(reply *oneshotSender[InnerResult[unit, string]]) viewerReceiptCall {
		return viewerReceiptCall{sessionID: sessionID, through: through, reply: reply}
	})
}

func (b *callBackend) PreflightNew(ctx context.Context, request client.NewSessionPreflightRequest, _ bool, admission *core.UpgradeWork, _ context.Context) (InnerResult[client.PreflightNew, PreflightFailure], error) {
	defer admission.Release()
	if b.preflights == nil {
		return InnerResult[client.PreflightNew, PreflightFailure]{}, apiErrorControllerUnavailable()
	}
	return captureViewerCall(ctx, *b.preflights, func(reply *oneshotSender[InnerResult[client.PreflightNew, PreflightFailure]]) viewerPreflightCall {
		return viewerPreflightCall{newSession: &viewerNewPreflightCall{additionalMounts: request.AdditionalMounts, reply: reply}}
	})
}

func (b *callBackend) PreflightResume(ctx context.Context, _ string, _ *string, _ string) (InnerResult[PreflightResume, PreflightFailure], error) {
	if b.preflights == nil {
		return InnerResult[PreflightResume, PreflightFailure]{}, apiErrorControllerUnavailable()
	}
	return captureViewerCall(ctx, *b.preflights, func(reply *oneshotSender[InnerResult[PreflightResume, PreflightFailure]]) viewerPreflightCall {
		return viewerPreflightCall{resume: &viewerResumePreflightCall{reply: reply}}
	})
}

func (b *callBackend) CompletePath(ctx context.Context, _ core.CompletionHost, prefix string, _ core.CompletionKind) (InnerResult[core.PathCompletion, string], error) {
	if b.preflights == nil {
		return InnerResult[core.PathCompletion, string]{}, apiErrorControllerUnavailable()
	}
	return captureViewerCall(ctx, *b.preflights, func(reply *oneshotSender[InnerResult[core.PathCompletion, string]]) viewerPreflightCall {
		return viewerPreflightCall{completePath: &viewerCompletePathCall{prefix: prefix, reply: reply}}
	})
}

func (b *callBackend) DiscoverProjects(ctx context.Context, _ core.ProjectDiscoveryRequest, _ bool) (InnerResult[core.ProjectDiscovery, PreflightFailureController], error) {
	if b.preflights == nil {
		return InnerResult[core.ProjectDiscovery, PreflightFailureController]{}, apiErrorControllerUnavailable()
	}
	return captureViewerCall(ctx, *b.preflights, func(reply *oneshotSender[InnerResult[core.ProjectDiscovery, PreflightFailureController]]) viewerPreflightCall {
		return viewerPreflightCall{discover: &viewerDiscoverProjectsCall{ctx: ctx, reply: reply}}
	})
}

// viewerApp is `TestServer`: the router and the channels a test reads.
type viewerApp struct {
	handler    http.Handler
	server     *testServer
	actions    *async.MpscReceiver[ControllerRequest]
	receipts   *async.MpscReceiver[viewerReceiptCall]
	preflights *async.MpscReceiver[viewerPreflightCall]
	bundles    *async.MpscReceiver[BundleCall]
}

// newViewerApp is `app_with_backend`: the sample snapshot adjusted by adjust,
// the conversations the server publishes, and the backend (the capturing one
// when nil).
func newViewerApp(t *testing.T, conversations map[string]client.WebBrowserTranscript, adjust func(*ViewerSnapshot), backend SubagentBackend) viewerApp {
	t.Helper()
	snapshot := sampleSnapshot()
	if adjust != nil {
		adjust(&snapshot)
	}
	server := newTestServer(t, snapshot)
	published := core.NewSnapshotMap[string, client.WebBrowserTranscript]()
	for id, transcript := range conversations {
		published.Insert(id, transcript)
	}
	_, server.options.ConversationRx = async.NewWatch(published)
	receiptTx, receipts := async.NewMpsc[viewerReceiptCall](8)
	preflightTx, preflights := async.NewMpsc[viewerPreflightCall](8)
	bundleTx, bundles := async.NewMpsc[BundleCall](8)
	app := viewerApp{
		server:     server,
		actions:    server.actions,
		receipts:   receipts,
		preflights: preflights,
		bundles:    bundles,
	}
	if backend == nil {
		backend = &callBackend{receipts: &receiptTx, preflights: &preflightTx, bundles: &bundleTx}
	}
	server.options.SetSubagentBackend(backend)
	app.handler = serve(server.options)
	return app
}

// newPlainViewerApp is `app()`.
func newPlainViewerApp(t *testing.T) viewerApp { return newViewerApp(t, nil, nil, nil) }

// newBundleViewerApp is `app_with_bundle_receiver`.
func newBundleViewerApp(t *testing.T) viewerApp {
	t.Helper()
	app := newViewerApp(t, nil, nil, nil)
	bundleTx, bundles := async.NewMpsc[BundleCall](8)
	app.bundles = bundles
	app.server.options.SetSubagentBackend(&callBackend{bundles: &bundleTx})
	app.handler = serve(app.server.options)
	return app
}

// testViewerCookie is `cookie()`: a valid session cookie for the test server's
// key. Most checks are about what an authenticated request does rather than
// about how it authenticated, and going through the login route for each one
// buys nothing.
func testViewerCookie() string {
	return CookieName + "=" + signedCookieValue([]byte(testCookieKey), "test-viewer", nowUnix()+3600)
}

// postAction is `post_action`.
func postAction(handler http.Handler, cookie, body string) *httptest.ResponseRecorder {
	return postJSON(handler, "/api/v1/actions", map[string]string{"Cookie": cookie}, body)
}

// startViewerRequest starts a request on its own goroutine, as the Rust tests spawn
// the future, so the test can answer what the handler asks meanwhile.
func startViewerRequest(handler http.Handler, method, target string, headers map[string]string, body string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- request(handler, method, target, headers, body) }()
	return done
}

// within is how long a test waits for something it expects to happen.
const within = 10 * time.Second

// receive waits for a value, failing the test when it does not come.
func receive[T any](t *testing.T, channel <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(within):
		t.Fatalf("timed out waiting for %s", what)
	}
	panic("unreachable")
}

// receiveCall is `receiver.recv().await.unwrap()`.
func receiveCall[T any](t *testing.T, calls *async.MpscReceiver[T], what string) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	call, ok := calls.Recv(ctx)
	if !ok {
		t.Fatalf("timed out waiting for %s", what)
	}
	return call
}

// noCall is `receiver.try_recv().is_err()`.
func noCall[T any](calls *async.MpscReceiver[T]) bool {
	_, ok, _ := calls.TryRecv()
	return !ok
}

// receiveAction is `actions.recv().await.unwrap()`.
func receiveAction(t *testing.T, actions *async.MpscReceiver[ControllerRequest]) ControllerRequest {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	action, ok := actions.Recv(ctx)
	if !ok {
		t.Fatal("timed out waiting for an action")
	}
	return action
}

// noAction is `actions.try_recv().is_err()`.
func noAction(actions *async.MpscReceiver[ControllerRequest]) bool {
	_, ok, _ := actions.TryRecv()
	return !ok
}

// noValue is `receiver.try_recv().is_err()`.
func noValue[T any](channel <-chan T) bool {
	select {
	case <-channel:
		return false
	default:
		return true
	}
}

// awaitResponse is `response.await.unwrap()` for a spawned request.
func awaitResponse(t *testing.T, done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	return receive(t, done, "the response")
}

// streamRecorder is a response writer for a stream that does not end: it keeps
// what was written and says when the first write came.
type streamRecorder struct {
	mu         sync.Mutex
	header     http.Header
	body       strings.Builder
	firstWrite chan struct{}
	once       sync.Once
}

func newStreamRecorder() *streamRecorder {
	return &streamRecorder{header: http.Header{}, firstWrite: make(chan struct{})}
}

func (r *streamRecorder) Header() http.Header { return r.header }

func (r *streamRecorder) WriteHeader(int) {}

func (r *streamRecorder) Flush() {}

func (r *streamRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.body.Write(p)
	r.mu.Unlock()
	r.once.Do(func() { close(r.firstWrite) })
	return len(p), nil
}

func (r *streamRecorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.String()
}
