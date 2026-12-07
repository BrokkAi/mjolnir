// Test harness shared by the server tests. Port of the helpers at the top of
// mj-server/src/server/tests.rs (sample_config_state, test_options,
// detached_options, cookie, login_cookie) and of mj-server/src/server/api/
// tests.rs (api_options_with_client_state, bearer, json_body), with the
// requests made through net/http/httptest instead of tower's `oneshot`.
//
// A test that needs a stub another unit has not filled yet calls
// `defer skipIfUnported(t)` first: the "unported:" panic of that stub skips the
// test, naming what it needs, and the test runs once the stub is filled.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// skipIfUnported skips the test when it reached a stub that panics with
// "unported:", the declarations-only state of Go code another unit fills.
// Call it as `defer skipIfUnported(t)`.
func skipIfUnported(t *testing.T) {
	t.Helper()
	if recovered := recover(); recovered != nil {
		if text, ok := recovered.(string); ok && strings.HasPrefix(text, "unported:") {
			t.Skipf("needs %s (not yet ported)", strings.TrimPrefix(text, "unported: "))
		}
		panic(recovered)
	}
}

// sampleConfigState is `sample_config_state`: a configuration with a profile
// that holds a secret, a bundle and two targets, and one running session whose
// recorded error names the secret.
func sampleConfigState() (core.Config, core.StateState) {
	profile := core.NewHarnessProfile(core.HarnessKindCodex, "/highly/secret/codex")
	profile.Environment = core.EnvironmentFromMap(map[string]string{"GH_TOKEN": "secret-token"})
	local := "/private/source/hel"
	github := "owner/hel"
	container := core.ContainerTemplate{
		Image:            "secret.registry/image",
		PullPolicy:       core.ImagePullPolicyAuto,
		Environment:      core.EnvironmentFromMap(map[string]string{"TOKEN": "secret-target"}),
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}
	config := core.Config{
		Version:  core.ConfigVersion,
		Profiles: map[string]core.HarnessProfile{"codex-1": profile},
		Bundles: map[string]core.ProjectBundle{
			"hel": {
				PrimaryRepo: "hel",
				Repositories: []core.ProjectRepository{{
					ID:          "hel",
					Github:      &github,
					Local:       &local,
					Destination: "hel",
				}},
			},
		},
		Targets: map[string]core.TargetTemplate{
			"podman": core.TargetTemplateLocalPodman{ContainerTemplate: container},
			"raw":    core.TargetTemplateLocalBare{},
		},
	}
	nativeSession := "native-secret-id"
	acpTitle := "Build Hel"
	lastError := "secret-token at /highly/secret/codex"
	state := core.StateState{Version: core.StateVersion}
	state.EnvironmentOwners = core.NewSnapshotMap[string, string]()
	state.EnvironmentOwners.Insert("session-1", "session-1")
	state.Sessions = core.NewSnapshotMap[string, core.SessionRecord]()
	state.Sessions.Insert("session-1", core.SessionRecord{
		Oracle:           true,
		WorkspaceID:      core.DefaultWorkspaceID,
		ID:               "session-1",
		Title:            "Build Hel",
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex-1",
		BundleID:         "hel",
		TargetTemplateID: "podman",
		State:            core.SessionStateRunning,
		NativeSessionID:  &nativeSession,
		ACPSessionTitle:  &acpTitle,
		CreatedAt:        "now",
		UpdatedAt:        "now",
		LastError:        &lastError,
	})
	return config, state
}

// sampleSnapshot is the projection of the sample (`ViewerSnapshot::from_config_state`
// with revision 1), which another unit builds. While that projection is
// unported, the snapshot is built by hand with what the sample projects for
// the fields the foundation tests read: the one session, the profile, the two
// targets and the bundle.
func sampleSnapshot() (snapshot ViewerSnapshot) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if text, ok := recovered.(string); !ok || !strings.HasPrefix(text, "unported:") {
				panic(recovered)
			}
			snapshot = builtSampleSnapshot()
		}
	}()
	config, state := sampleConfigState()
	return ViewerSnapshotFromConfigState(&config, &state, 1)
}

func builtSampleSnapshot() ViewerSnapshot {
	github := "owner/hel"
	snapshot := ViewerSnapshot{Revision: 1}
	snapshot.Sessions.Rows = core.NewSnapshotMap[string, ViewerSession]()
	snapshot.Sessions.Rows.Insert("session-1", ViewerSession{
		ID:          "session-1",
		WorkspaceID: core.DefaultWorkspaceID,
		Title:       "Build Hel",
		HarnessKind: "codex",
		ProfileID:   "codex-1",
		BundleID:    "hel",
		TargetID:    "podman",
		State:       "running",
		Active:      true,
	})
	snapshot.Profiles = []ViewerProfile{{ID: "codex-1", HarnessKind: "codex"}}
	snapshot.Targets = []ViewerTarget{
		{ID: "podman", Kind: "local-podman", ResourceAllocationKind: core.ResourceAllocationKindContainer},
		{ID: "raw", Kind: "local-bare", RequiresProjectDirectory: true, ResourceAllocationKind: core.ResourceAllocationKindFixed},
	}
	snapshot.Bundles = []ViewerBundle{{
		ID:                "hel",
		PrimaryRepository: "hel",
		Repositories:      []ViewerRepository{{ID: "hel", Github: &github, Destination: "hel"}},
	}}
	return snapshot
}

// anySnapshot is sampleSnapshot, for a test that never reads what the
// projection holds.
func anySnapshot() ViewerSnapshot { return sampleSnapshot() }

const testCookieKey = "01234567890123456789012345678901"

// testBrowserSource is `test_browser_source`.
func testBrowserSource(snapshotRx *sessionruntime.WatchReceiver[ViewerSnapshot]) BrowserSource {
	revisions, rx := sessionruntime.NewWatch(uint64(0))
	return BrowserSource{
		Revisions: rx,
		Views: func(*client.RuntimeCursor) (BrowserViews, error) {
			_ = revisions
			current := snapshotRx.Borrow()
			return BrowserViews{Cursor: client.RuntimeCursor{Incarnation: "test", Sequence: current.Revision}, Current: &current}, nil
		},
	}
}

// testServer is what `app()` and `api_app()` return: the options, the way to
// change the snapshot, and the receiver of the actions the server forwards.
type testServer struct {
	options    ServerOptions
	snapshotTx *sessionruntime.WatchSender[ViewerSnapshot]
	actions    *sessionruntime.MpscReceiver[ControllerRequest]
	// bundles and purges are the calls a FakeBackend forwards for the test to
	// answer (apiOptionsWithClientState).
	bundles *sessionruntime.MpscReceiver[BundleCall]
	purges  *sessionruntime.MpscReceiver[PurgeCall]
}

// newTestOptions is `test_options` over the given snapshot: generated
// credentials, and a gate of its own as `set_upgrade_gate` gives the server.
func newTestOptions(t *testing.T, snapshot ViewerSnapshot) *testServer {
	t.Helper()
	snapshotTx, snapshotRx := sessionruntime.NewWatch(snapshot)
	_, conversationRx := sessionruntime.NewWatch(core.NewSnapshotMap[string, client.WebBrowserTranscript]())
	actionTx, actions := sessionruntime.NewMpsc[ControllerRequest](8)
	options, err := NewServerOptions(
		netip.MustParseAddrPort("127.0.0.1:0"),
		snapshotRx,
		conversationRx,
		ServerRequests{ActionTx: actionTx},
		testBrowserSource(snapshotRx),
	)
	if err != nil {
		t.Fatal(err)
	}
	options.preferencesPath = filepath.Join(t.TempDir(), "go.json")
	options.upgradeGate = core.NewGate()
	options.SetSubagentBackend(&viewerTestBackend{})
	return &testServer{options: options, snapshotTx: snapshotTx, actions: actions}
}

// newTestServer is newTestOptions with `with_test_credentials`.
func newTestServer(t *testing.T, snapshot ViewerSnapshot) *testServer {
	t.Helper()
	server := newTestOptions(t, snapshot)
	server.options = server.options.withTestCredentials("123456", []byte(testCookieKey))
	return server
}

// detachedOptions is `detached_options`: the sample snapshot and generated
// credentials.
func detachedOptions(t *testing.T) ServerOptions {
	t.Helper()
	return newTestOptions(t, anySnapshot()).options
}

// withTestCredentials is `with_test_credentials`.
func (o ServerOptions) withTestCredentials(code string, key []byte) ServerOptions {
	o.viewerCode = code
	o.loginToken = "test-login-token"
	o.cookieKey = key
	o.SecureCookie = false
	o.apiToken = "test-api-token"
	return o
}

// viewerLayersPorted reports whether the viewer's own layers
// (securityHeaders, finalizeStaticETag), which another unit fills, exist yet.
var viewerLayersPorted = sync.OnceValue(func() (ported bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if text, ok := recovered.(string); !ok || !strings.HasPrefix(text, "unported:") {
				panic(recovered)
			}
			ported = false
		}
	}()
	probe := httptest.NewRequest(http.MethodGet, "/", nil)
	next := func(*http.Request) *Response { return NewResponse(http.StatusOK) }
	if _, err := securityHeaders(&serverState{}, probe, next); err != nil {
		return false
	}
	_, err := finalizeStaticETag(&serverState{}, probe, next)
	return err == nil
})

// serve is `router(options)`. While the viewer's layers are unported it serves
// the `/api/v1` routes alone under this unit's layers (the body limit,
// compression and upgrade admission), which is all the API tests read.
func serve(options ServerOptions) http.Handler {
	if viewerLayersPorted() {
		return routesRouter(options)
	}
	state := newServerState(options)
	return NewRouter().
		Nest("/api/v1", router(state)).
		Layer(namedBodyLimit(maxBodyBytes)).
		Layer(compressionLayer).
		Layer(upgradeAdmission(state.upgradeGate)).
		Serve(state)
}

// requireViewerRoutes skips a test that needs the viewer's own routes and
// layers (the login route, the security headers), which another unit fills.
func requireViewerRoutes(t *testing.T) {
	t.Helper()
	if !viewerLayersPorted() {
		t.Skip("needs the viewer's login route and layers (securityHeaders, finalizeStaticETag; not yet ported)")
	}
}

// signedInCookie is `login_cookie`, or `cookie()` while the login route is
// unported: a valid cookie for the test key, which is all those tests use it
// for.
func signedInCookie(t *testing.T, handler http.Handler) string {
	t.Helper()
	if viewerLayersPorted() {
		return loginCookie(t, handler)
	}
	return testCookie()
}

const isolatedStoreChild = "MJ_SERVER_ISOLATED_STORE_CHILD"

// inIsolatedStore runs the named test alone, with a data directory of its own,
// and reports whether this process is that run (`in_isolated_store`).
func inIsolatedStore(t *testing.T, test string) bool {
	t.Helper()
	if _, ok := os.LookupEnv(isolatedStoreChild); ok {
		return true
	}
	targets.NewIsolatedTest(targets.TestName("server::tests", test)).
		Env(isolatedStoreChild, "1").
		IsolatedStore(t.TempDir()).
		Run()
	return false
}

// request makes one request and answers the recorded response.
func request(handler http.Handler, method, target string, headers map[string]string, body string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	httpRequest := httptest.NewRequest(method, target, reader)
	for name, value := range headers {
		httpRequest.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httpRequest)
	return recorder
}

// getWith is a GET with headers.
func getWith(handler http.Handler, target string, headers map[string]string) *httptest.ResponseRecorder {
	return request(handler, http.MethodGet, target, headers, "")
}

// postJSON is a POST with a JSON content type.
func postJSON(handler http.Handler, target string, headers map[string]string, body string) *httptest.ResponseRecorder {
	merged := map[string]string{"Content-Type": "application/json"}
	for name, value := range headers {
		merged[name] = value
	}
	return request(handler, http.MethodPost, target, merged, body)
}

// testCookie is `cookie()`: a valid session cookie for the test server's key,
// without going through the login route.
func testCookie() string {
	return CookieName + "=" + signedCookieValue([]byte(testCookieKey), "test-viewer", nowUnix()+3600)
}

// loginCookie is `login_cookie`: the cookie the login route issues for the
// test code.
func loginCookie(t *testing.T, handler http.Handler) string {
	t.Helper()
	response := postJSON(handler, "/auth/session", nil, `{"code":"123456"}`)
	if response.Code != http.StatusNoContent {
		t.Fatalf("login status = %d, want %d", response.Code, http.StatusNoContent)
	}
	cookie, _, _ := strings.Cut(response.Header().Get("Set-Cookie"), ";")
	return cookie
}

// jsonBody is `json_body`: the response body as a JSON value.
func jsonBody(t *testing.T, response *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatalf("response body %q is not a JSON object: %v", response.Body.String(), err)
	}
	return value
}

// viewerTestBackend is the test fake of `ViewerBackend`: everything not named
// answers as SubagentBackendDefaults does.
type viewerTestBackend struct {
	SubagentBackendDefaults
	settingsReview bool
	guardianGPUs   []core.GuardianGpuDevice
	// The API tests' `FakeBackend`: the login failures it reports, and
	// whether it discovers the fixed profile choices.
	loginErrors        map[string]string
	fixedProfileConfig bool
}

func (b *viewerTestBackend) ProfileLoginErrors() (map[string]string, error) {
	return b.loginErrors, nil
}

// The methods `ViewerBackend` answers "unused" for, and the ones the
// defaults leave to the backend.
var errUnused = errors.New("unused")

func (*viewerTestBackend) SessionHandle(context.Context, string) (*client.SessionHandle, error) {
	return nil, nil
}
func (*viewerTestBackend) Prompt(context.Context, string, string) (uint64, error) {
	return 0, errUnused
}
func (*viewerTestBackend) PromptWithID(context.Context, string, string, *string) (uint64, error) {
	return 0, errUnused
}
func (*viewerTestBackend) SubmitHumanPromptWithID(context.Context, string, string, *string) (uint64, error) {
	return 0, errUnused
}
func (*viewerTestBackend) TurnState(context.Context, string) (*TurnState, error) { return nil, nil }
func (*viewerTestBackend) TurnSummary(context.Context, string, sessionruntime.TurnSpan) (core.TurnSummary, error) {
	return core.TurnSummary{}, errUnused
}
func (*viewerTestBackend) StartFollowup(context.Context, string, store.StartFollowup) error {
	return errUnused
}
func (*viewerTestBackend) StartStatus(context.Context, string) (sessionruntime.StartStatus, error) {
	return nil, nil
}
func (*viewerTestBackend) Transcript(context.Context, string, uint64, int, []core.TranscriptRole, bool) (*core.TranscriptPage, error) {
	return nil, nil
}
func (*viewerTestBackend) Diff(context.Context, string, DiffOptions) (string, error) {
	return "", errUnused
}
func (*viewerTestBackend) ReadFile(context.Context, string, string, checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
	return checkpoint.FetchedPath{}, errUnused
}
func (*viewerTestBackend) PushBranch(context.Context, string, string) (PushedBranch, error) {
	return PushedBranch{}, errUnused
}
func (*viewerTestBackend) ExportPatch(context.Context, string) (ExportPatch, error) {
	return ExportPatch{}, errUnused
}
func (*viewerTestBackend) Bundle(context.Context, string) (BundleExport, error) {
	return BundleExport{}, errUnused
}
func (*viewerTestBackend) SetConfig(context.Context, string, string, string) error { return errUnused }
func (*viewerTestBackend) SubagentHandedBack(context.Context, string) (bool, error) {
	return false, errUnused
}
func (b *viewerTestBackend) ReviewerAutoconfigureCandidates(ctx context.Context) (accounts.SubagentCandidates, error) {
	return DefaultReviewerAutoconfigureCandidates(ctx, b)
}
func (b *viewerTestBackend) ReadContextFile(ctx context.Context, sessionID, path string) ([]byte, error) {
	return DefaultReadContextFile(ctx, b, sessionID, path)
}
func (*viewerTestBackend) UnrestrictedProfileConfig(ctx context.Context, profile string) (core.ProfileConfig, error) {
	return core.ProfileConfig{}, errUnused
}
func (*viewerTestBackend) ReviewerCandidatesForModel(context.Context, string, []string) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, errUnused
}
func (*viewerTestBackend) ReviewerReadyCandidates(context.Context, string) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, errUnused
}

func (b *viewerTestBackend) GuardianStats(context.Context) (core.GuardianStatsResponse, error) {
	return core.GuardianStatsResponse{AvailableGpus: b.guardianGPUs}, nil
}

func (b *viewerTestBackend) ProfileConfig(_ context.Context, _ string, model *string, _ bool) (core.ProfileConfig, error) {
	if b.fixedProfileConfig {
		kimi := "kimi-code/k3"
		return core.ProfileConfig{
			Model:      &kimi,
			Models:     []core.SessionConfigChoice{{Value: "kimi-code/k3", Name: "K3"}},
			Efforts:    []core.SessionConfigChoice{{Value: "high", Name: "High"}},
			ObservedAt: 1,
		}, nil
	}
	if !b.settingsReview {
		return core.ProfileConfig{}, os.ErrInvalid
	}
	value := "claude-sonnet-4.5"
	if model != nil {
		value = *model
	}
	return core.ProfileConfig{
		Model:   model,
		Models:  []core.SessionConfigChoice{{Value: value, Name: "Sonnet 4.5"}},
		Efforts: []core.SessionConfigChoice{{Value: "high", Name: "High"}},
	}, nil
}

// waitFor polls until condition holds, failing the test after the timeout.
func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
