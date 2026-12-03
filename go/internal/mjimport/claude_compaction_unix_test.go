//go:build unix

// Port of the Unix tests in mj-import/src/claude_compaction.rs.

package mjimport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// claudeStub is a stand-in for the CLI. It records what it was given in
// `$STUB_RECORDS/<STUB_NAME>.*` and answers as `$STUB_MODE` says.
const claudeStub = `#!/bin/sh
dir="$STUB_RECORDS/$STUB_NAME"
mkdir -p "$dir"
echo run >> "$dir/runs"
printf '%s\n' "$@" > "$dir/args"
env | sort > "$dir/env"
pwd > "$dir/cwd"
ls -A . > "$dir/cwd_listing"
if [ -f "$CLAUDE_CONFIG_DIR/.credentials.json" ]; then
  cp "$CLAUDE_CONFIG_DIR/.credentials.json" "$dir/credentials.json"
  if [ -n "$(find "$CLAUDE_CONFIG_DIR/.credentials.json" -perm 600)" ]; then echo 600 > "$dir/credentials_mode"; fi
fi
echo "$CLAUDE_CONFIG_DIR" > "$dir/config_dir"
case "$STUB_MODE" in
  echo)
    cat > "$dir/stdin"
    wc -c < "$dir/stdin" | tr -d ' ' > "$dir/stdin_bytes"
    head -c 200000 /dev/zero | tr '\0' e >&2
    printf 'summary from %s\n' "$STUB_NAME"
    ;;
  unauthenticated)
    cat > /dev/null
    echo 'Not logged in · Please run /login'
    exit 1
    ;;
  oversize)
    cat > /dev/null
    echo 'Prompt is too long'
    exit 1
    ;;
  empty)
    cat > /dev/null
    ;;
  hang)
    cat > /dev/null
    sleep 60 &
    echo "$$ $!" > "$STUB_RECORDS/hang_pids"
    wait
    ;;
esac
`

type claudeStubFixture struct {
	t    *testing.T
	root string
}

func newClaudeStubFixture(t *testing.T) *claudeStubFixture {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "claude-stub"), []byte(claudeStub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "records"), 0o777); err != nil {
		t.Fatal(err)
	}
	return &claudeStubFixture{t: t, root: root}
}

func (f *claudeStubFixture) candidate(name string, mode string, auth claudeAuth) claudeCandidate {
	environment := map[string]string{
		"STUB_RECORDS": filepath.Join(f.root, "records"),
		"STUB_NAME":    name,
		"STUB_MODE":    mode,
	}
	if auth.strippedLogin == nil {
		environment["ANTHROPIC_API_KEY"] = "key-for-" + name
	}
	return claudeCandidate{
		profileID:   name,
		environment: environment,
		auth:        auth,
		chooseModel: true,
		pageBytes:   64 * 1024,
	}
}

func (f *claudeStubFixture) backend(candidates []claudeCandidate, ctx context.Context) *ClaudePrintCompactionBackend {
	host := map[string]string{
		"PATH":                    os.Getenv("PATH"),
		"ANTHROPIC_API_KEY":       "daemon-key",
		"ANTHROPIC_AUTH_TOKEN":    "daemon-token",
		"CLAUDE_CODE_OAUTH_TOKEN": "daemon-oauth",
		"CLAUDE_CONFIG_DIR":       "/daemon/claude",
		"HOME":                    "/daemon/home",
		"LANG":                    "C.UTF-8",
	}
	return newClaudePrintCompactionBackend(ctx, filepath.Join(f.root, "claude-stub"), host, map[string]string{}, candidates, nil)
}

func (f *claudeStubFixture) record(name string, file string) string {
	f.t.Helper()
	body, err := os.ReadFile(filepath.Join(f.root, "records", name, file))
	if err != nil {
		f.t.Fatalf("%s/%s: %v", name, file, err)
	}
	return string(body)
}

func (f *claudeStubFixture) hasRecord(name string) bool {
	_, err := os.Stat(filepath.Join(f.root, "records", name))
	return err == nil
}

func TestARequestRunsInAPrivateSandboxWithAStrippedLoginAndNoAmbientCredentials(t *testing.T) {
	fixture := newClaudeStubFixture(t)
	canonical := filepath.Join(fixture.root, "canonical.credentials.json")
	if err := os.WriteFile(canonical, claudeTestLogin(t, claudeNowMs()+3_600_000), 0o600); err != nil {
		t.Fatal(err)
	}
	canonicalBytes, err := os.ReadFile(canonical)
	if err != nil {
		t.Fatal(err)
	}
	stripped, err := claudeStageableLogin(canonicalBytes, claudeNowMs())
	if err != nil {
		t.Fatal(err)
	}
	backend := fixture.backend([]claudeCandidate{
		fixture.candidate("oauth", "echo", claudeAuthStrippedLogin(stripped)),
	}, context.Background())

	// Past both pipe buffers: the stub answers 200 KB on stderr before it
	// finishes reading this.
	prompt := strings.Repeat("p", 300*1024)
	summary, err := backend.Compact(context.Background(), prompt)
	if err != nil {
		t.Fatal(err)
	}

	if summary != "summary from oauth" {
		t.Fatalf("summary %q", summary)
	}
	if got := strings.TrimSpace(fixture.record("oauth", "stdin_bytes")); got != "307200" {
		t.Fatalf("stdin bytes %s", got)
	}
	var credentials map[string]map[string]any
	if err := json.Unmarshal([]byte(fixture.record("oauth", "credentials.json")), &credentials); err != nil {
		t.Fatal(err)
	}
	if _, ok := credentials["claudeAiOauth"]["refreshToken"]; ok {
		t.Fatal("the staged login carries the refresh token")
	}
	if got := strings.TrimSpace(fixture.record("oauth", "credentials_mode")); got != "600" {
		t.Fatalf("credentials mode %s", got)
	}
	canonicalAfter, err := os.ReadFile(canonical)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(canonicalAfter), "sk-ant-ort01-refresh") {
		t.Fatal("the canonical login keeps its refresh token")
	}
	environment := fixture.record("oauth", "env")
	for _, ambient := range []string{"daemon-key", "daemon-token", "daemon-oauth", "/daemon/"} {
		if strings.Contains(environment, ambient) {
			t.Fatalf("%s leaked:\n%s", ambient, environment)
		}
	}
	if !strings.Contains(environment, "LANG=C.UTF-8") {
		t.Fatalf("LANG missing:\n%s", environment)
	}
	if !strings.Contains(environment, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1") {
		t.Fatalf("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC missing:\n%s", environment)
	}
	if listing := fixture.record("oauth", "cwd_listing"); listing != "" {
		t.Fatalf("cwd listing %q", listing)
	}
	configDir := fixture.record("oauth", "config_dir")
	if _, err := os.Stat(strings.TrimSpace(configDir)); err == nil {
		t.Fatal("the sandbox is removed after the request")
	}
	args := fixture.record("oauth", "args")
	if !strings.Contains(args, "--model\nhaiku\n") {
		t.Fatal(args)
	}
	if !strings.Contains(args, "--tools\n\n") {
		t.Fatal(args)
	}
	if strings.Contains(args, "--bare") {
		t.Fatal(args)
	}
}

func TestFailoverSkipsAFailedProfileButAnOversizePageIsLeftForSplitting(t *testing.T) {
	ctx := context.Background()
	fixture := newClaudeStubFixture(t)
	backend := fixture.backend([]claudeCandidate{
		fixture.candidate("first", "unauthenticated", claudeAuthEnvironment),
		fixture.candidate("second", "echo", claudeAuthEnvironment),
	}, ctx)
	for _, prompt := range []string{"one", "two"} {
		summary, err := backend.Compact(ctx, prompt)
		if err != nil {
			t.Fatal(err)
		}
		if summary != "summary from second" {
			t.Fatalf("summary %q", summary)
		}
	}
	if runs := strings.Count(fixture.record("first", "runs"), "\n"); runs != 1 {
		t.Fatalf("the failed profile ran once and stays disabled: %d runs", runs)
	}
	if runs := strings.Count(fixture.record("second", "runs"), "\n"); runs != 2 {
		t.Fatalf("second ran %d times", runs)
	}

	fixture = newClaudeStubFixture(t)
	backend = fixture.backend([]claudeCandidate{
		fixture.candidate("big", "oversize", claudeAuthEnvironment),
		fixture.candidate("spare", "echo", claudeAuthEnvironment),
	}, ctx)
	_, err := backend.Compact(ctx, "page")
	if err == nil {
		t.Fatal("an oversize page succeeded")
	}
	if got := backend.ClassifyFailure(err); got != CompactionFailureOversize {
		t.Fatalf("%v: %v", got, err)
	}
	if fixture.hasRecord("spare") {
		t.Fatal("an oversize page does not move to the next profile")
	}
	// The profile is still enabled, so a smaller page reaches it again.
	_, err = backend.Compact(ctx, "smaller")
	if err == nil {
		t.Fatal("an oversize page succeeded")
	}
	if got := backend.ClassifyFailure(err); got != CompactionFailureOversize {
		t.Fatalf("%v: %v", got, err)
	}
	if runs := strings.Count(fixture.record("big", "runs"), "\n"); runs != 2 {
		t.Fatalf("big ran %d times", runs)
	}

	fixture = newClaudeStubFixture(t)
	backend = fixture.backend([]claudeCandidate{
		fixture.candidate("blank", "empty", claudeAuthEnvironment),
		fixture.candidate("broken", "unauthenticated", claudeAuthEnvironment),
	}, ctx)
	_, err = backend.Compact(ctx, "page")
	if err == nil {
		t.Fatal("every profile failed, yet the compaction succeeded")
	}
	if got := backend.ClassifyFailure(err); got != CompactionFailureFatal {
		t.Fatalf("%v: %v", got, err)
	}
	if message := err.Error(); !strings.Contains(message, "blank") || !strings.Contains(message, "Not logged in") {
		t.Fatal(message)
	}
}

func TestCancellationStopsTheCLIProcessGroupAndReachesTheCallerAsAnError(t *testing.T) {
	fixture := newClaudeStubFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backend := fixture.backend([]claudeCandidate{
		fixture.candidate("slow", "hang", claudeAuthEnvironment),
	}, ctx)
	snapshot := oneExchangeSnapshot()
	pidFile := filepath.Join(fixture.root, "records/hang_pids")
	type outcome struct {
		handoff string
		err     error
	}
	result := make(chan outcome, 1)
	go func() {
		handoff, err := summarizeOrRecent(ctx, "cancelled-session", snapshot, 64*1024, backend, backend.PageBytes(), nil)
		result <- outcome{handoff, err}
	}()
	deadline := time.Now().Add(20 * time.Second)
	var pids []int
	for {
		if body, err := os.ReadFile(pidFile); err == nil {
			pids = pids[:0]
			for _, field := range strings.Fields(string(body)) {
				if pid, err := strconv.Atoi(field); err == nil {
					pids = append(pids, pid)
				}
			}
			if len(pids) == 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("cancellation must not wait for the CLI's sleep")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case got := <-result:
		if got.err == nil {
			t.Fatalf("a cancelled handoff is an error, not the recent transcript: %q", got.handoff)
		}
	case <-time.After(time.Until(deadline)):
		t.Fatal("cancellation must not wait for the CLI's sleep")
	}
	claudeWaitUntilGone(t, pids)
}

// claudeProcessIsRunning is whether a process is still running. An orphan
// in a PID namespace can stay a zombie for a while; it is gone for this
// purpose.
func claudeProcessIsRunning(pid int) bool {
	if runtime.GOOS == "linux" {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return false
		}
		// The comm field can contain spaces and parentheses; the state is
		// the first letter after the last ')'.
		end := strings.LastIndexByte(string(stat), ')')
		if end < 0 {
			return false
		}
		fields := strings.Fields(string(stat[end+1:]))
		return len(fields) != 0 && fields[0][0] != 'Z'
	}
	// Signal 0 is an existence probe that sends no signal.
	return syscall.Kill(pid, 0) == nil
}

func claudeWaitUntilGone(t *testing.T, pids []int) {
	t.Helper()
	for _, pid := range pids {
		deadline := time.Now().Add(10 * time.Second)
		for claudeProcessIsRunning(pid) {
			if time.Now().After(deadline) {
				t.Fatalf("process %d survived", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func claudeRecordedPids(t *testing.T, path string) []int {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, field := range strings.Fields(string(body)) {
		if pid, err := strconv.Atoi(field); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func TestAStalledCLIIsKilledAtTheRequestTimeoutAndTheNextProfileAnswers(t *testing.T) {
	fixture := newClaudeStubFixture(t)
	backend := fixture.backend([]claudeCandidate{
		fixture.candidate("stalled", "hang", claudeAuthEnvironment),
		fixture.candidate("next", "echo", claudeAuthEnvironment),
	}, context.Background())
	// Long enough for the stub shell to start and record its pids.
	backend.requestTimeout = 2 * time.Second

	type outcome struct {
		summary string
		err     error
	}
	result := make(chan outcome, 1)
	go func() {
		summary, err := backend.Compact(context.Background(), "page")
		result <- outcome{summary, err}
	}()
	var got outcome
	select {
	case got = <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("the timeout must end the stalled request")
	}
	if got.err != nil {
		t.Fatal(got.err)
	}

	if got.summary != "summary from next" {
		t.Fatalf("summary %q", got.summary)
	}
	pids := claudeRecordedPids(t, filepath.Join(fixture.root, "records/hang_pids"))
	if len(pids) != 2 {
		t.Fatalf("pids %v", pids)
	}
	claudeWaitUntilGone(t, pids)
	// The stalled profile is retired for the rest of the compaction.
	summary, err := backend.Compact(context.Background(), "again")
	if err != nil {
		t.Fatal(err)
	}
	if summary != "summary from next" {
		t.Fatalf("summary %q", summary)
	}
	if runs := strings.Count(fixture.record("stalled", "runs"), "\n"); runs != 1 {
		t.Fatalf("stalled ran %d times", runs)
	}
}

func TestAFailingCLILeavesTheHandoffWithTheRecentTranscript(t *testing.T) {
	fixture := newClaudeStubFixture(t)
	backend := fixture.backend([]claudeCandidate{
		fixture.candidate("broken", "unauthenticated", claudeAuthEnvironment),
	}, context.Background())
	snapshot := oneExchangeSnapshot()
	handoff, err := summarizeOrRecent(context.Background(), "failing-session", snapshot, 64*1024, backend, backend.PageBytes(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := RenderRecentSnapshot(snapshot, 64*1024); handoff != want {
		t.Fatalf("handoff %q, want %q", handoff, want)
	}
}

// claudeInstalledPinnedCLI is the pinned Claude Code, when this host has
// installed it.
func claudeInstalledPinnedCLI() (string, bool) {
	root, err := core.ManagedHarnessCacheRoot(os.Getenv("XDG_CACHE_HOME"), os.Getenv("HOME"))
	if err != nil {
		return "", false
	}
	cli := core.Join(core.ManagedHarnessInstallDir(root, core.HarnessKindClaude), "node_modules/.bin/claude")
	if _, err := os.Stat(cli); err != nil {
		return "", false
	}
	return cli, true
}

// claudeSeenRequest is what the fake Anthropic API saw.
type claudeSeenRequest struct {
	headers http.Header
	body    map[string]any
}

func claudeFakeAnthropic(t *testing.T) (string, func() []claudeSeenRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []claudeSeenRequest
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", func(writer http.ResponseWriter, request *http.Request) {
		raw, err := io.ReadAll(request.Body)
		if err != nil {
			panic(err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			panic(err)
		}
		model, err := json.Marshal(body["model"])
		if err != nil {
			panic(err)
		}
		mu.Lock()
		seen = append(seen, claudeSeenRequest{headers: request.Header.Clone(), body: body})
		mu.Unlock()
		events := [][2]string{
			{"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":` + string(model) + `,"content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"fake summary"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`},
			{"message_stop", `{"type":"message_stop"}`},
		}
		var stream strings.Builder
		for _, event := range events {
			fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", event[0], event[1])
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, stream.String())
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL, func() []claudeSeenRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]claudeSeenRequest(nil), seen...)
	}
}

// The real pinned CLI, against a local Anthropic API, with an API key and
// then with a stripped native login.
func TestThePinnedCLISummarizesThroughALocalAPIWithAKeyAndWithAStrippedLogin(t *testing.T) {
	cli, ok := claudeInstalledPinnedCLI()
	if !ok {
		// Rust returns here as well (eprintln and return).
		t.Log("skipped: the pinned Claude Code is not installed on this host")
		return
	}
	baseURL, requests := claudeFakeAnthropic(t)
	host := map[string]string{}
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok {
			host[name] = value
		}
	}
	withKey := map[string]string{
		"ANTHROPIC_BASE_URL": baseURL,
		"ANTHROPIC_API_KEY":  "sk-ant-" + "test-synthetic",
	}
	// Claude Code reads the metadata fields of a real login; a document
	// with only the access token reads as "Not logged in".
	login, err := json.Marshal(map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":      "sk-ant-" + "oat01-synthetic",
			"refreshToken":     "sk-ant-" + "ort01-synthetic",
			"expiresAt":        claudeNowMs() + 3_600_000,
			"scopes":           []string{"user:inference", "user:profile"},
			"subscriptionType": "max",
			"rateLimitTier":    "default_claude_max_5x",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stripped, err := claudeStageableLogin(login, claudeNowMs())
	if err != nil {
		t.Fatal(err)
	}
	candidate := func(id string, environment map[string]string, auth claudeAuth) claudeCandidate {
		return claudeCandidate{
			profileID:   id,
			environment: environment,
			auth:        auth,
			chooseModel: true,
			pageBytes:   claudeDefaultPageBytes,
		}
	}
	backend := newClaudePrintCompactionBackend(context.Background(), cli, host, map[string]string{}, []claudeCandidate{
		candidate("key", withKey, claudeAuthEnvironment),
		candidate("login", map[string]string{"ANTHROPIC_BASE_URL": baseURL}, claudeAuthStrippedLogin(stripped)),
	}, nil)

	// 5,000 canaries are about 180 KB, past every pipe buffer on the way in.
	var prompt strings.Builder
	for index := range 5_000 {
		fmt.Fprintf(&prompt, "canary-%05d-%s\n", index, strings.Repeat("x", 24))
	}
	if prompt.Len() <= 128*1024 {
		t.Fatalf("prompt of %d bytes", prompt.Len())
	}
	summary, err := backend.Compact(context.Background(), prompt.String())
	if err != nil {
		t.Fatal(err)
	}
	if summary != "fake summary" {
		t.Fatalf("summary %q", summary)
	}
	// Disable the key profile, as a rejected key would, to reach the login.
	backend.disable(0)
	summary, err = backend.Compact(context.Background(), prompt.String())
	if err != nil {
		t.Fatal(err)
	}
	if summary != "fake summary" {
		t.Fatalf("summary %q", summary)
	}

	seen := requests()
	if len(seen) != 2 {
		t.Fatalf("%d requests", len(seen))
	}
	if got := seen[0].headers.Get("x-api-key"); got != "sk-ant-"+"test-synthetic" {
		t.Fatalf("x-api-key %q", got)
	}
	if got := seen[1].headers.Get("authorization"); got != "Bearer sk-ant-"+"oat01-synthetic" {
		t.Fatalf("authorization %q", got)
	}
	for _, request := range seen {
		model, ok := request.body["model"].(string)
		if !ok || !strings.HasPrefix(model, "claude-haiku") {
			t.Fatalf("model %v", request.body["model"])
		}
		tools, err := json.Marshal(request.body["tools"])
		if err != nil {
			t.Fatal(err)
		}
		if string(tools) != "[]" {
			t.Fatalf("tools %s", tools)
		}
		messages, err := json.Marshal(request.body["messages"])
		if err != nil {
			t.Fatal(err)
		}
		text := string(messages)
		if !strings.Contains(text, "canary-00000-") || !strings.Contains(text, "canary-04999-") {
			t.Fatal("the prompt's ends did not arrive")
		}
		arrived := 0
		for index := range 5_000 {
			if strings.Contains(text, fmt.Sprintf("canary-%05d-", index)) {
				arrived++
			}
		}
		if arrived != 5_000 {
			t.Fatalf("the whole prompt arrived intact: %d of 5000 canaries", arrived)
		}
		if _, ok := request.body["mcp_servers"]; ok {
			t.Fatal("the request carries MCP servers")
		}
	}
}
