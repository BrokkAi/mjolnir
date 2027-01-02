// Port of the tests in mj-cli/src/api_client.rs.

package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// seenRequests is what a canned server recorded, in order.
type seenRequests struct {
	mu      sync.Mutex
	entries []string
}

func (s *seenRequests) push(entry string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, entry)
}

func (s *seenRequests) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.entries...)
}

func sampleSession(id string) map[string]any {
	return map[string]any{
		"id":           id,
		"workspace_id": "workspace-1",
		"title":        "a session",
		"harness_kind": "claude",
		"profile_id":   "profile-1",
		"target_id":    "target-1",
		"bundle_id":    "bundle-1",
		"state":        "Running",
		"lifecycle":    "live",
		"chat_phase":   "idle",
		"is_idle":      true,
		"has_error":    false,
		"created_at":   "2026-09-11T00:00:00Z",
		"updated_at":   "2026-09-11T00:00:01Z",
	}
}

func writeTestJSON(t *testing.T, w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		t.Errorf("encode canned response: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(body); err != nil {
		t.Errorf("write canned response: %v", err)
	}
}

// withVersion stamps every response with version, as the Rust tests'
// middleware does; nil stamps nothing.
func withVersion(version *string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if version != nil {
			w.Header().Set(server.APIVersionHeader, *version)
		}
		next.ServeHTTP(w, r)
	})
}

func recordAuthorization(seen *seenRequests, r *http.Request) {
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		seen.push(values[0])
	}
}

// serveAPI is a canned server standing in for the daemon: it records what
// the client sent and stamps whichever contract version the test is about.
func serveAPI(t *testing.T, versionHeader *string) (string, *seenRequests) {
	t.Helper()
	seen := &seenRequests{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		recordAuthorization(seen, r)
		writeTestJSON(t, w, http.StatusOK, map[string]any{"sessions": []any{sampleSession("session-1")}})
	})
	mux.HandleFunc("GET /api/v1/sessions/{session_id}", func(w http.ResponseWriter, r *http.Request) {
		recordAuthorization(seen, r)
		writeTestJSON(t, w, http.StatusOK, sampleSession(r.PathValue("session_id")))
	})
	mux.HandleFunc("GET /api/v1/sessions/{session_id}/files", func(w http.ResponseWriter, r *http.Request) {
		recordAuthorization(seen, r)
		seen.push("path=" + r.URL.Query().Get("path"))
		w.Header().Set("Content-Type", "application/octet-stream")
		switch r.URL.Query().Get("path") {
		case "network/README.md":
			w.Header().Set(server.FetchedPathHeader, core.FormURLEncode("//server/share/README.md"))
			w.Header().Set(server.FetchedOSHeader, "windows")
		case "other/README.md":
			w.Header().Set(server.FetchedPathHeader, core.FormURLEncode("/README.md"))
			w.Header().Set(server.FetchedOSHeader, "plan9")
		default:
			// A daemon that predates the target system header sends none.
			w.Header().Set(server.FetchedPathHeader, "%2Fworkspace%2Fdocs%2FREADME.md")
		}
		if _, err := w.Write([]byte("file bytes")); err != nil {
			t.Errorf("write canned file: %v", err)
		}
	})
	mux.HandleFunc("GET /api/v1/sessions/{session_id}/diff", func(w http.ResponseWriter, r *http.Request) {
		recordAuthorization(seen, r)
		// axum's Query<Vec<(String, String)>>: every pair, in order.
		var query [][2]string
		for _, pair := range strings.Split(r.URL.RawQuery, "&") {
			if pair == "" {
				continue
			}
			key, value, _ := strings.Cut(pair, "=")
			decodedKey, err := url.QueryUnescape(key)
			if err != nil {
				t.Errorf("decode query key %q: %v", key, err)
			}
			decodedValue, err := url.QueryUnescape(value)
			if err != nil {
				t.Errorf("decode query value %q: %v", value, err)
			}
			query = append(query, [2]string{decodedKey, decodedValue})
		}
		if slices.Contains(query, [2]string{"json", "true"}) {
			for _, pair := range query {
				seen.push(pair[0] + "=" + pair[1])
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"diff": "+task work\n", "base": strings.Repeat("a", 40), "head": strings.Repeat("c", 40),
				"head_descends_from_base": false,
			})
			return
		}
		writeTestJSON(t, w, http.StatusConflict, map[string]any{"error": "no session base recorded"})
	})
	listening := httptest.NewServer(withVersion(versionHeader, mux))
	t.Cleanup(listening.Close)
	return listening.URL, seen
}

// The daemon words its answers in the language the client states, so the
// commands people run (and not the ones agents run, which are English) say
// theirs on every request.
func TestTheApiClientStatesTheLanguageOfThePersonItServes(t *testing.T) {
	var sent atomic.Pointer[string]
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/usage/report", func(w http.ResponseWriter, r *http.Request) {
		language := r.Header.Get("Accept-Language")
		sent.Store(&language)
		body, err := core.SerdeJSON(core.SessionUsageReport{CostUsdTicks: core.KnownCost(0)})
		if err != nil {
			t.Errorf("encode report: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	listening := httptest.NewServer(withVersion(pointer("1"), mux))
	t.Cleanup(listening.Close)
	api, err := newAPIClient(listening.URL, "secret-token")
	check(t, err)
	t.Cleanup(func() { l10n.Configure("") })
	for _, test := range []struct{ configured, want string }{{"fr", "fr"}, {"en", ""}} {
		l10n.Configure(test.configured)
		_, err := api.usageReport(t.Context(), &core.SessionUsageQuery{})
		check(t, err)
		if got := sent.Load(); got == nil || *got != test.want {
			t.Errorf("with %q the request states %v, want %q", test.configured, got, test.want)
		}
	}
}

// The client serializer and the server's Axum extractor share this query:
// the client writes what serde_urlencoded writes, and the query decodes back
// to the same value.
func TestUsageReportQueryRoundTripsThroughHttpFormEncoding(t *testing.T) {
	var raw atomic.Pointer[string]
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/usage/report", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.RawQuery
		raw.Store(&query)
		body, err := core.SerdeJSON(core.SessionUsageReport{CostUsdTicks: core.KnownCost(0)})
		if err != nil {
			t.Errorf("encode report: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	listening := httptest.NewServer(withVersion(pointer("1"), mux))
	t.Cleanup(listening.Close)
	client, err := newAPIClient(listening.URL, "secret-token")
	check(t, err)
	empty := core.NewUsageHours()
	pair := core.NewUsageHours(0, 7_200_001)
	provider, profile := "Anthropic", "claude 2"
	for _, hours := range []struct {
		set      *core.UsageHours
		provider *string
		profile  *string
		wire     string
	}{
		{nil, nil, nil, "hour_start_ms=3600000&include_suspended=false"},
		{&empty, nil, nil, "hour_start_ms=3600000&hour_starts_ms=&include_suspended=false"},
		{&pair, &provider, &profile, "profile=claude+2&provider=Anthropic&hour_start_ms=3600000&hour_starts_ms=0%2C7200001&include_suspended=false"},
	} {
		hour := int64(3_600_000)
		query := core.SessionUsageQuery{Profile: hours.profile, Provider: hours.provider, HourStartMs: &hour, HourStartsMs: hours.set}
		_, err := client.usageReport(t.Context(), &query)
		check(t, err)
		sent := raw.Load()
		if sent == nil || *sent != hours.wire {
			t.Fatalf("query %v, want %q", sent, hours.wire)
		}
		values, err := url.ParseQuery(*sent)
		check(t, err)
		var decoded core.SessionUsageQuery
		if values.Has("profile") {
			profile := values.Get("profile")
			decoded.Profile = &profile
		}
		if values.Has("provider") {
			provider := values.Get("provider")
			decoded.Provider = &provider
		}
		if values.Has("hour_start_ms") {
			start, err := strconv.ParseInt(values.Get("hour_start_ms"), 10, 64)
			check(t, err)
			decoded.HourStartMs = &start
		}
		if values.Has("hour_starts_ms") {
			starts, err := core.ParseUsageHours(values.Get("hour_starts_ms"))
			check(t, err)
			decoded.HourStartsMs = &starts
		}
		decoded.IncludeSuspended, err = strconv.ParseBool(values.Get("include_suspended"))
		check(t, err)
		if !reflect.DeepEqual(decoded, query) {
			t.Fatalf("decoded %+v, want %+v", decoded, query)
		}
	}
}

func TestDiffMetadataRequestsEncodeTheRevisionAndPreserveResolvedCommits(t *testing.T) {
	url, seen := serveAPI(t, pointer("1"))
	client, err := newAPIClient(url, "secret-token")
	check(t, err)
	body, err := client.diff(t.Context(), "session-1", pointer("HEAD@{1}"), []string{"-leading", "src/file & notes"}, true)
	check(t, err)
	var diff checkpoint.SessionDiff
	check(t, json.Unmarshal([]byte(body), &diff))
	expected := checkpoint.SessionDiff{
		Diff:                 "+task work\n",
		Base:                 strings.Repeat("a", 40),
		Head:                 strings.Repeat("c", 40),
		HeadDescendsFromBase: pointer(false),
	}
	if !reflect.DeepEqual(diff, expected) {
		t.Fatalf("diff = %#v, want %#v", diff, expected)
	}
	if got := seen.snapshot(); !slices.Equal(got, []string{
		"Bearer secret-token",
		"base=HEAD@{1}",
		"json=true",
		"path=-leading",
		"path=src/file & notes",
	}) {
		t.Fatalf("seen = %q", got)
	}

	// A worker from before the field answers without it, and the absence
	// reads as "unknown" rather than failing the whole decode.
	var older checkpoint.SessionDiff
	check(t, json.Unmarshal([]byte(`{"diff":"+task work\n","base":"aaaa","head":"cccc"}`), &older))
	if older.HeadDescendsFromBase != nil {
		t.Fatalf("head_descends_from_base = %v, want none", *older.HeadDescendsFromBase)
	}
}

func TestEveryCallCarriesTheBearerTokenAndReadsTheTypedResponse(t *testing.T) {
	url, seen := serveAPI(t, pointer("1"))
	client, err := newAPIClient(url, "secret-token")
	check(t, err)

	sessions, err := client.sessionsInWorkspace(t.Context(), nil, true)
	check(t, err)
	if sessions.Sessions[0].ID != "session-1" {
		t.Fatalf("first session = %q", sessions.Sessions[0].ID)
	}
	session, err := client.sessionIfKnown(t.Context(), "session-2")
	check(t, err)
	if session == nil {
		t.Fatal("the route answers with the session")
	}
	if session.ID != "session-2" {
		t.Fatalf("session = %q", session.ID)
	}
	fetched, err := client.fetch(t.Context(), "session-1", "docs/README.md", false)
	check(t, err)
	defer fetched.Close()
	if fetched.Kind != checkpoint.FetchedKindFile {
		t.Fatalf("kind = %q", fetched.Kind)
	}
	if fetched.Path != "/workspace/docs/README.md" {
		t.Fatalf("path = %q", fetched.Path)
	}
	bytes, err := io.ReadAll(fetched.Reader())
	check(t, err)
	if string(bytes) != "file bytes" {
		t.Fatalf("bytes = %q", bytes)
	}
	if fetched.SourceOS != core.SshHostOsPosix {
		t.Fatalf("a daemon without the header means POSIX, got %q", fetched.SourceOS)
	}
	// The target's system comes with its path, whatever form the path takes.
	network, err := client.fetch(t.Context(), "session-1", "network/README.md", false)
	check(t, err)
	defer network.Close()
	if network.SourceOS != core.SshHostOsWindows || network.Path != "//server/share/README.md" {
		t.Fatalf("network fetch = %q on %q", network.Path, network.SourceOS)
	}
	if _, err := client.fetch(t.Context(), "session-1", "other/README.md", false); err == nil || !strings.Contains(err.Error(), "plan9") {
		t.Fatalf("an unknown target system must be named, got %v", err)
	}

	entries := seen.snapshot()
	authenticated := 0
	for _, entry := range entries {
		if entry == "Bearer secret-token" {
			authenticated++
		}
	}
	if authenticated != 5 {
		t.Fatalf("every call authenticates: %q", entries)
	}
	if !slices.Contains(entries, "path=docs/README.md") {
		t.Fatalf("the file path reaches the server as a query: %q", entries)
	}

	// A refusal reaches the caller as the reason the API gave it.
	_, err = client.diff(t.Context(), "session-1", nil, []string{}, false)
	if err == nil || !strings.Contains(err.Error(), "no session base recorded") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// A 429 is sent before the daemon admits anything, so the client sends the
// request again until it is admitted, and gives up with the daemon's own
// reason once its time runs out.
// Hard-won: b6e05b62: a 429 refusal for an unaccepted lifecycle request made sequential session creation fail.
func TestABusyDaemonIsRetriedUntilItAdmitsTheRequest(t *testing.T) {
	var refusals struct {
		sync.Mutex
		left uint64
	}
	refusals.left = 2
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/prompt", func(w http.ResponseWriter, r *http.Request) {
		refusals.Lock()
		defer refusals.Unlock()
		if refusals.left > 0 {
			refusals.left--
			writeTestJSON(t, w, http.StatusTooManyRequests, map[string]any{
				"error":           "at its concurrent action limit",
				"running_actions": 4,
				"action_limit":    4,
			})
			return
		}
		writeTestJSON(t, w, http.StatusAccepted, map[string]any{"turn_id": 7})
	})
	listening := httptest.NewServer(withVersion(pointer("1"), mux))
	defer listening.Close()
	client, err := newAPIClient(listening.URL, "secret-token")
	check(t, err)
	var notices seenRequests
	client.waitNotice = notices.push
	client.busyRetry = busyRetry{
		firstDelay: 10 * time.Millisecond,
		maxDelay:   20 * time.Millisecond,
		limit:      5 * time.Second,
	}

	response, err := client.prompt(t.Context(), "session-1", "hello")
	check(t, err)
	if response.TurnID != 7 {
		t.Fatalf("turn_id = %d", response.TurnID)
	}
	refusals.Lock()
	left := refusals.left
	refusals.Unlock()
	if left != 0 {
		t.Fatalf("refusals left = %d", left)
	}
	// Two refusals were retried, and the person saw one line about them.
	if got := notices.snapshot(); !slices.Equal(got, []string{
		"Waiting for the daemon: 4 of 4 actions are in use (sessions still starting). Retrying until one frees up.",
	}) {
		t.Fatalf("notices = %q", got)
	}
	if got := waitingNotice(nil); got != "Waiting for the daemon: all of its actions are in use (sessions still starting). Retrying until one frees up." {
		t.Fatalf("notice without counts = %q", got)
	}

	refusals.Lock()
	refusals.left = ^uint64(0)
	refusals.Unlock()
	client.busyRetry.limit = 50 * time.Millisecond
	_, err = client.prompt(t.Context(), "session-1", "hello")
	if err == nil || !strings.Contains(err.Error(), "concurrent action limit") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBusyRetryNoticesFollowTerminalOwnership(t *testing.T) {
	noticeTestLock.Lock()
	defer noticeTestLock.Unlock()
	captureNoticeStderr()
	var refusals struct {
		sync.Mutex
		left int
	}
	refusals.left = 1
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/prompt", func(w http.ResponseWriter, r *http.Request) {
		refusals.Lock()
		defer refusals.Unlock()
		if refusals.left > 0 {
			refusals.left--
			writeTestJSON(t, w, http.StatusTooManyRequests, map[string]any{
				"error":           "at its concurrent action limit",
				"running_actions": 4,
				"action_limit":    4,
			})
			return
		}
		writeTestJSON(t, w, http.StatusAccepted, map[string]any{"turn_id": 7})
	})
	listening := httptest.NewServer(withVersion(pointer("1"), mux))
	defer listening.Close()
	client, err := newAPIClient(listening.URL, "secret-token")
	check(t, err)
	client.busyRetry = busyRetry{
		firstDelay: 10 * time.Millisecond,
		maxDelay:   20 * time.Millisecond,
		limit:      5 * time.Second,
	}
	owner := claimTerminalNotices()
	defer owner.Close()
	notices := chat.NewNotices()
	routeNoticesToDashboard(notices)
	_, err = client.prompt(t.Context(), "session-1", "hello")
	check(t, err)
	if got, ok := notices.Current(); !ok || !strings.Contains(got, "Waiting for the daemon") {
		t.Fatalf("dashboard notice %q (%t)", got, ok)
	}
	owner.Close()
	refusals.Lock()
	refusals.left = 1
	refusals.Unlock()
	_, err = client.prompt(t.Context(), "session-1", "hello")
	check(t, err)
	stderr := takeNoticeStderr()
	if len(stderr) != 1 || !strings.Contains(stderr[0], "Waiting for the daemon") {
		t.Fatalf("stderr %q", stderr)
	}
}

// A suspend answers with how many sub-agents it stops and a warning for the
// ones still at work. An older daemon answers with no body, which reads as
// no warning; it still gets the acknowledgement it requires.
func TestASuspendReadsTheSubAgentWarningAndAnEmptyAnswerAsNone(t *testing.T) {
	warning, err := json.Marshal(map[string]any{
		"session_id":                "session-1",
		"stopped_subagents":         2,
		"subagents_not_handed_back": 1,
		"warning":                   "1 sub-agent has not handed back; suspending stops it",
	})
	check(t, err)
	var answers struct {
		sync.Mutex
		stack []string
	}
	answers.stack = []string{"", string(warning)}
	bodies := &seenRequests{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sessions/{session_id}/suspend", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read suspend body: %v", err)
		}
		bodies.push(string(body))
		answers.Lock()
		answer := answers.stack[len(answers.stack)-1]
		answers.stack = answers.stack[:len(answers.stack)-1]
		answers.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		if _, err := w.Write([]byte(answer)); err != nil {
			t.Errorf("write suspend answer: %v", err)
		}
	})
	listening := httptest.NewServer(withVersion(pointer("1"), mux))
	defer listening.Close()
	client, err := newAPIClient(listening.URL, "secret-token")
	check(t, err)

	warned, err := client.suspend(t.Context(), "session-1", &core.SuspendConsent{})
	check(t, err)
	if warned.StoppedSubagents != 2 || warned.SubagentsNotHandedBack != 1 {
		t.Fatalf("warned = %+v", warned)
	}
	if warned.Warning == nil || *warned.Warning != "1 sub-agent has not handed back; suspending stops it" {
		t.Fatalf("warning = %v", warned.Warning)
	}
	older, err := client.suspend(t.Context(), "session-1", &core.SuspendConsent{
		DiscardUntracked: true,
		Interrupt:        true,
	})
	check(t, err)
	if older.SessionID != "session-1" {
		t.Fatalf("session_id = %q", older.SessionID)
	}
	if older.Warning != nil {
		t.Fatalf("warning = %q, want none", *older.Warning)
	}
	sent := bodies.snapshot()
	var first, second map[string]any
	check(t, json.Unmarshal([]byte(sent[0]), &first))
	if first["discard_untracked"] != "None" || first["abort_operations"] != "None" || first["without_checkpoint"] != false {
		t.Fatalf("first body = %v", first)
	}
	if _, present := first["interrupt"]; present {
		t.Fatalf("first body = %v, want no interrupt", first)
	}
	check(t, json.Unmarshal([]byte(sent[1]), &second))
	if second["discard_untracked"] != "Any" || second["abort_operations"] != "None" || second["without_checkpoint"] != false {
		t.Fatalf("second body = %v", second)
	}
	if second["interrupt"] != true {
		t.Fatalf("second body = %v", second)
	}
}

func TestApiProbeSucceedsWithoutReadingAToken(t *testing.T) {
	url, seen := serveAPI(t, pointer("1"))
	plain, err := httpClient(nil, nil)
	check(t, err)
	check(t, probeAPI(t.Context(), plain, url))
	if got := seen.snapshot(); len(got) != 0 {
		t.Fatalf("the support probe must not need authentication: %q", got)
	}
	url, _ = serveAPI(t, pointer("2"))
	if err := probeAPI(t.Context(), plain, url); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("unexpected error: %v", err)
	}
	empty := httptest.NewServer(http.NewServeMux())
	defer empty.Close()
	if err := probeAPI(t.Context(), plain, empty.URL); err == nil || !strings.Contains(err.Error(), "mj daemon restart") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAResponseWithoutThisContractVersionIsRefused(t *testing.T) {
	url, _ := serveAPI(t, nil)
	client, err := newAPIClient(url, "secret-token")
	check(t, err)
	_, err = client.sessionsInWorkspace(t.Context(), nil, true)
	if err == nil || !strings.Contains(err.Error(), server.APIVersionHeader) {
		t.Fatalf("unexpected error: %v", err)
	}

	url, _ = serveAPI(t, pointer("2"))
	client, err = newAPIClient(url, "secret-token")
	check(t, err)
	_, err = client.sessionsInWorkspace(t.Context(), nil, true)
	if err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// selfSignedCertificate is rcgen's self-signed certificate for 127.0.0.1
// with a P-256 key, marked `CA:TRUE` when certificateAuthority, as
// `openssl req -x509` makes by default and as the lab does.
func selfSignedCertificate(t *testing.T, certificateAuthority bool) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "rcgen self signed cert"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	if certificateAuthority {
		template.IsCA = true
		template.BasicConstraintsValid = true
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	check(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	check(t, err)
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certificatePEM, keyPEM)
	check(t, err)
	return pair, certificatePEM
}

// serveHTTPS serves the API's unauthenticated probe over HTTPS with a
// generated self-signed certificate; it returns the URL, the certificate's
// pin, the listener's address and what the server saw.
func serveHTTPS(t *testing.T, authority string, certificateAuthority bool) (string, string, netip.AddrPort, *seenRequests) {
	t.Helper()
	certificate, certificatePEM := selfSignedCertificate(t, certificateAuthority)
	pin, err := server.ServedCertificateSha256(certificatePEM)
	check(t, err)
	seen := &seenRequests{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		authorization := ""
		if values := r.Header.Values("Authorization"); len(values) > 0 {
			authorization = values[0]
		}
		seen.push("host=" + r.Host + ";authorization=" + authorization)
		if authorization == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"sessions": []any{sampleSession("session-1")}})
	})
	address := "127.0.0.1:0"
	if strings.HasPrefix(authority, "[") {
		address = "[::1]:0"
	}
	listener, err := net.Listen("tcp", address)
	check(t, err)
	listening := httptest.NewUnstartedServer(withVersion(pointer(server.APIVersion), mux))
	listening.Listener.Close()
	listening.Listener = listener
	listening.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	listening.StartTLS()
	t.Cleanup(listening.Close)
	local := netip.MustParseAddrPort(listener.Addr().String())
	return fmt.Sprintf("https://%s:%d", authority, local.Port()), pin, local, seen
}

// Hard-won: 374b1915: the CLI rejected the viewer certificate that its daemon publishes and pins.
func TestTheCliReachesAViewerServingASelfSignedCaCertificateByItsPin(t *testing.T) {
	url, pin, _, _ := serveHTTPS(t, "127.0.0.1", true)
	plain, err := httpClient(nil, nil)
	check(t, err)
	err = probeAPI(t.Context(), plain, url)
	// The platform verifier words the rejection per platform: rustls says
	// "invalid peer certificate", crypto/tls says it failed to verify the
	// certificate.
	if err == nil || !strings.Contains(err.Error(), "failed to verify certificate") {
		t.Fatalf("unexpected error: %v", err)
	}
	pinned, err := httpClient(&pin, nil)
	check(t, err)
	check(t, probeAPI(t.Context(), pinned, url))
}

func TestTheCliReachesAViewerServingASelfSignedLeafCertificateByItsPin(t *testing.T) {
	url, pin, _, _ := serveHTTPS(t, "127.0.0.1", false)
	pinned, err := httpClient(&pin, nil)
	check(t, err)
	check(t, probeAPI(t.Context(), pinned, url))
}

func TestTheCliRefusesACertificateOtherThanThePinnedOne(t *testing.T) {
	url, _, _, _ := serveHTTPS(t, "127.0.0.1", true)
	other := strings.Repeat("0", 64)
	pinned, err := httpClient(&other, nil)
	check(t, err)
	if err := probeAPI(t.Context(), pinned, url); err == nil {
		t.Fatal("the probe accepted a certificate other than the pinned one")
	}
}

// Hard-won: #1440: CLI API requests used public DNS for an advertised Tailscale hostname instead of the local daemon listener.
func TestPinnedApiRequestsRouteAnUnresolvableAuthorityToTheLocalSocket(t *testing.T) {
	const authority = "viewer-does-not-resolve.invalid"
	viewerURL, pin, address, seen := serveHTTPS(t, authority, false)
	routedURL, resolver, err := routeViewerToLocalSocket(viewerURL, address)
	check(t, err)
	routed, err := url.Parse(routedURL)
	check(t, err)
	if routed.Hostname() != authority {
		t.Fatalf("routed host = %q", routed.Hostname())
	}
	if routed.Port() != fmt.Sprint(address.Port()) {
		t.Fatalf("routed port = %q", routed.Port())
	}
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	proxyURL, err := url.Parse("http://" + proxyListener.Addr().String())
	check(t, err)
	var proxyWasUsed atomic.Bool
	proxyDone := make(chan struct{})
	go func() {
		defer close(proxyDone)
		accepted := make(chan struct{})
		go func() {
			if connection, err := proxyListener.Accept(); err == nil {
				connection.Close()
				close(accepted)
			}
		}()
		select {
		case <-accepted:
			proxyWasUsed.Store(true)
		case <-time.After(300 * time.Millisecond):
		}
		proxyListener.Close()
	}()
	routedHTTP, err := buildHTTPClient(&pin, resolver, http.ProxyURL(proxyURL))
	check(t, err)
	check(t, probeAPI(t.Context(), routedHTTP, routedURL))
	client := apiClientWithHTTP(routedURL, "secret-token", routedHTTP)
	response, err := client.sessionsInWorkspace(t.Context(), nil, true)
	check(t, err)
	if response.Sessions[0].ID != "session-1" {
		t.Fatalf("session = %q", response.Sessions[0].ID)
	}
	<-proxyDone
	if proxyWasUsed.Load() {
		t.Fatal("the API request went through the proxy")
	}
	if got := seen.snapshot(); !slices.Equal(got, []string{
		fmt.Sprintf("host=%s:%d;authorization=", authority, address.Port()),
		fmt.Sprintf("host=%s:%d;authorization=Bearer secret-token", authority, address.Port()),
	}) {
		t.Fatalf("seen = %q", got)
	}

	wrongPin := strings.Repeat("0", 64)
	wrongHTTP, err := httpClient(&wrongPin, resolver)
	check(t, err)
	if err := probeAPI(t.Context(), wrongHTTP, routedURL); err == nil {
		t.Fatal("a wrong pin was accepted")
	}
}

func TestPinnedApiRequestReachesAnIpv6ListenerAdvertisedAsWildcard(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("this host cannot listen on the IPv6 loopback, as the Rust test returns early")
	}
	probe.Close()
	viewerURL, pin, address, _ := serveHTTPS(t, "[::]", false)
	routedURL, resolver, err := routeViewerToLocalSocket(viewerURL, address)
	check(t, err)
	if !strings.HasPrefix(routedURL, "https://[::1]:") {
		t.Fatalf("routed URL = %q", routedURL)
	}
	if resolver != nil {
		t.Fatalf("resolver = %+v, want none", *resolver)
	}
	pinned, err := httpClient(&pin, resolver)
	check(t, err)
	check(t, probeAPI(t.Context(), pinned, routedURL))
	specificURL, resolver, err := routeViewerToLocalSocket(fmt.Sprintf("https://[::1]:%d", address.Port()), address)
	check(t, err)
	if resolver != nil {
		t.Fatalf("resolver = %+v, want none", *resolver)
	}
	pinned, err = httpClient(&pin, resolver)
	check(t, err)
	check(t, probeAPI(t.Context(), pinned, specificURL))
	if _, _, err := routeViewerToLocalSocket(fmt.Sprintf("https://[::2]:%d", address.Port()), address); err == nil {
		t.Fatal("a viewer address other than the listener's was routed")
	}
}

func TestApiProbeDoesNotFollowRedirects(t *testing.T) {
	var visited atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/visited")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("GET /visited", func(w http.ResponseWriter, r *http.Request) {
		visited.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	listening := httptest.NewServer(mux)
	defer listening.Close()

	plain, err := httpClient(nil, nil)
	check(t, err)
	if err := probeAPI(t.Context(), plain, listening.URL); err == nil {
		t.Fatal("the probe accepted a redirect")
	}
	if got := visited.Load(); got != 0 {
		t.Fatalf("visited = %d", got)
	}
}

func TestCancelNewRequiresAnExplicitOutcome(t *testing.T) {
	if !refused("cancel-new", "--json") {
		t.Fatal("cancel-new accepted a missing command ID")
	}
	cmd := mustParse(t, "cancel-new", "--command-id", "build.1", "--json").(commandCancelNew)
	if !cmd.json || cmd.commandID != "build.1" || commandName(cmd) != "cancel-new" {
		t.Fatalf("cancel-new flags: %+v", cmd)
	}

	for _, tc := range []struct {
		response string
		valid    bool
	}{
		{`{"command_id":"build.1","outcome":"cancelled","session_id":null,"session_status":null}`, true},
		{`{"command_id":"build.1","outcome":"created","session_id":"s1","session_status":"available"}`, true},
		{`{"command_id":"build.1","outcome":"created","session_id":"s1","session_status":"destroyed"}`, true},
		{`{"command_id":"build.1","outcome":"created","session_id":"s1","session_status":"exported"}`, true},
		{`null`, false},
		{`{"command_id":"other","outcome":"cancelled","session_id":null,"session_status":null}`, false},
		{`{"command_id":"build.1","outcome":"cancelled"}`, false},
		{`{"command_id":"build.1","outcome":"cancelled","session_id":"s1","session_status":null}`, false},
		{`{"command_id":"build.1","outcome":"created","session_id":null,"session_status":"available"}`, false},
		{`{"command_id":"build.1","outcome":"created","session_id":"s1","session_status":"unknown"}`, false},
		{`{"command_id":"build.1","outcome":"unknown","session_id":null,"session_status":null}`, false},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/v1/sessions/cancel-new", func(w http.ResponseWriter, r *http.Request) {
			if body, err := io.ReadAll(r.Body); err != nil || string(body) != `{"command_id":"build.1"}` {
				t.Errorf("cancel-new body = %s: %v", body, err)
			}
			writeTestJSON(t, w, http.StatusOK, json.RawMessage(tc.response))
		})
		listening := httptest.NewServer(withVersion(pointer(server.APIVersion), mux))
		client, err := newAPIClient(listening.URL, "test")
		check(t, err)
		answer, err := client.cancelNew(t.Context(), cmd.commandID)
		listening.Close()
		if (err == nil) != tc.valid {
			t.Fatalf("response %s: got %+v, %v", tc.response, answer, err)
		}
		if tc.valid {
			body, err := core.SerdeJSON(answer)
			if err != nil || string(body) != tc.response {
				t.Fatalf("response %s became %s: %v", tc.response, body, err)
			}
		}
	}
}

func TestRecoveryControlsPreserveCommandIdsInHttpRequests(t *testing.T) {
	var requests struct {
		sync.Mutex
		bodies []any
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		var body any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		requests.Lock()
		requests.bodies = append(requests.bodies, body)
		requests.Unlock()
		w.Header().Set(server.APIVersionHeader, server.APIVersion)
		writeTestJSON(t, w, http.StatusOK, map[string]any{"turn_id": 17})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sessions/s1/prompt", handler)
	mux.HandleFunc("POST /api/v1/sessions/s1/queued-prompts/clear", handler)
	listening := httptest.NewServer(mux)
	defer listening.Close()
	client, err := newAPIClient(listening.URL, "test")
	check(t, err)
	clear, err := client.promptWithID(t.Context(), "s1", "/clear", pointer("attempt-1-clear"))
	check(t, err)
	queue, err := client.clearQueue(t.Context(), "s1", pointer("attempt-1-queue"))
	check(t, err)
	if clear.TurnID != 17 || queue.TurnID != 17 {
		t.Fatalf("turn ids = %d, %d", clear.TurnID, queue.TurnID)
	}
	expected := []any{
		map[string]any{"text": "/clear", "command_id": "attempt-1-clear"},
		map[string]any{"command_id": "attempt-1-queue"},
	}
	requests.Lock()
	defer requests.Unlock()
	if !reflect.DeepEqual(requests.bodies, expected) {
		t.Fatalf("requests = %v, want %v", requests.bodies, expected)
	}
}

// routeViewerToLocalSocket (Rust: #[cfg(test)]) preserves a DNS authority for HTTP Host and TLS
// SNI while sending the connection to the daemon-published local listener.
func routeViewerToLocalSocket(viewerURL string, localAddress netip.AddrPort) (string, *viewerResolver, error) {
	parsed, err := url.Parse(viewerURL)
	if err != nil || parsed.Scheme == "" || !parsed.IsAbs() {
		if err == nil {
			err = errors.New("relative URL without a base")
		}
		return "", nil, fmt.Errorf("parse web viewer URL: %w", err)
	}
	normalizeViewerURL(parsed)
	port, ok := urlPortOrKnownDefault(parsed)
	if !ok {
		return "", nil, errors.New("web viewer URL has no known port")
	}
	if port != localAddress.Port() {
		return "", nil, fmt.Errorf("web viewer URL port %d does not match its local listener port %d", port, localAddress.Port())
	}
	host := parsed.Hostname()
	if host == "" {
		return "", nil, errors.New("web viewer URL has no host")
	}
	local := localAddress.Addr()
	var resolver *viewerResolver
	if ip, err := netip.ParseAddr(host); err == nil && !strings.Contains(host, "%") {
		switch {
		case ip.Is4() && ip.IsUnspecified():
			if !local.Is4() {
				return "", nil, errors.New("web viewer wildcard host and local listener use different address families")
			}
			setURLIPHost(parsed, local)
		case ip.Is6() && ip.IsUnspecified():
			if !local.Is6() {
				return "", nil, errors.New("web viewer wildcard host and local listener use different address families")
			}
			setURLIPHost(parsed, local)
		default:
			if local != ip {
				return "", nil, errors.New("web viewer URL address does not match its local listener address")
			}
		}
	} else {
		resolver = &viewerResolver{host: host, address: localAddress}
	}
	return parsed.String(), resolver, nil
}

// urlSpecialPorts are the url crate's default ports of the special schemes.
var urlSpecialPorts = map[string]uint16{"http": 80, "https": 443, "ws": 80, "wss": 443, "ftp": 21}

// normalizeViewerURL serializes a parsed URL as the url crate does: a lower
// case domain, no default port, `/` for an empty path of a special scheme,
// and an IPv6 host in its canonical form.
func normalizeViewerURL(parsed *url.URL) {
	host := parsed.Hostname()
	port := parsed.Port()
	if defaultPort, special := urlSpecialPorts[strings.ToLower(parsed.Scheme)]; special {
		if port == strconv.Itoa(int(defaultPort)) {
			port = ""
		}
		if parsed.Path == "" && parsed.Opaque == "" {
			parsed.Path = "/"
		}
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
		if ip.Is6() {
			host = "[" + host + "]"
		}
	} else {
		host = strings.ToLower(host)
	}
	if port != "" {
		parsed.Host = host + ":" + port
	} else {
		parsed.Host = host
	}
}

// urlPortOrKnownDefault is the url crate's `port_or_known_default`.
func urlPortOrKnownDefault(parsed *url.URL) (uint16, bool) {
	if text := parsed.Port(); text != "" {
		port, err := strconv.ParseUint(text, 10, 16)
		if err != nil {
			return 0, false
		}
		return uint16(port), true
	}
	port, ok := urlSpecialPorts[strings.ToLower(parsed.Scheme)]
	return port, ok
}

// setURLIPHost is the url crate's `set_ip_host`, keeping the port.
func setURLIPHost(parsed *url.URL, ip netip.Addr) {
	host := ip.String()
	if ip.Is6() {
		host = "[" + host + "]"
	}
	if port := parsed.Port(); port != "" {
		parsed.Host = host + ":" + port
	} else {
		parsed.Host = host
	}
}

// The mj message command lost the recipient title in the strict JSON response.
func TestMessageReceiptReadsRecipientTitleOutsideStrictJSON(t *testing.T) {
	daemon := httptest.NewServer(withVersion(pointer(server.APIVersion), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Mj-Session-Title", "Caf%C3%A9%20+%20QA")
		writeTestJSON(t, w, http.StatusAccepted, server.SessionMessageResponse{SessionID: "recipient", Via: "mailbox"})
	})))
	defer daemon.Close()
	api, err := newAPIClient(daemon.URL, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := api.message(t.Context(), "recipient", &server.SessionMessageRequest{SenderSessionID: pointer("sender"), RequestID: "request-1", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.SessionTitle == nil || *receipt.SessionTitle != "Café + QA" {
		t.Fatalf("missing or incorrect title in %+v", receipt)
	}
	if got, err := json.Marshal(receipt); err != nil || string(got) != `{"session_id":"recipient","via":"mailbox"}` {
		t.Fatalf("JSON receipt = %s, %v", got, err)
	}
}

func TestProbeAPIStatusAdviceNamesInstance(t *testing.T) {
	t.Setenv("MJ_INSTANCE", "-work")
	err := probeAPI(t.Context(), http.DefaultClient, "://invalid")
	if err == nil || !strings.Contains(err.Error(), "`mj --instance=-work daemon status`") {
		t.Fatalf("unexpected probe error: %v", err)
	}
}
