//go:build unix

// Port of the Unix-only tests in mj-accounts/src/quota/tests.rs.

package accounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// managedCodexCacheRoot is where a test's managed-install `codex
// app-server` stand-in lives.
func managedCodexCacheRoot(directory string) string {
	return filepath.Join(directory, "managed-cache")
}

// fakeCodexAppServer installs a managed-install `codex app-server` stand-in
// that logs each request line, so a test can assert the exact protocol
// exchange.
func fakeCodexAppServer(directory, script string) (map[string]string, string) {
	installFakeManagedCodex(managedCodexCacheRoot(directory), script)
	log := filepath.Join(directory, "requests.jsonl")
	environment := map[string]string{
		"PATH":                 directory,
		"CODEX_USAGE_TEST_LOG": log,
		"CODEX_AUTH_FILE":      filepath.Join(directory, "auth.json"),
	}
	return environment, log
}

// writeCodexAuth writes a Codex `auth.json` whose access token is a JWT
// expiring expiresIn from now, last refreshed refreshedAgo before now.
func writeCodexAuth(t *testing.T, home string, expiresIn, refreshedAgo time.Duration) {
	t.Helper()
	writeCodexLogin(t, home, expiresIn, refreshedAgo, "chatgpt", "refresh")
}

// writeCodexLogin is writeCodexAuth for a login of authMode holding
// refreshToken: "" is a session copy, which carries none (#1874).
func writeCodexLogin(t *testing.T, home string, expiresIn, refreshedAgo time.Duration, authMode, refreshToken string) {
	t.Helper()
	now := time.Now().UTC()
	expiry := now.Add(expiresIn).Unix()
	segment := func(value any) string {
		encoded, err := jsonvalue.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(encoded)
	}
	accessToken := segment(jsonvalue.Object{{Key: "alg", Value: "RS256"}, {Key: "typ", Value: "JWT"}}) + "." +
		segment(jsonvalue.Object{{Key: "exp", Value: expiry}}) + ".signature-is-never-checked"
	body, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "auth_mode", Value: authMode},
		{Key: "tokens", Value: jsonvalue.Object{
			{Key: "access_token", Value: accessToken},
			{Key: "refresh_token", Value: refreshToken},
			{Key: "id_token", Value: "id"},
			{Key: "account_id", Value: "account"},
		}},
		{Key: "last_refresh", Value: core.FormatChronoRFC3339(now.Add(-refreshedAgo))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), body, 0o666); err != nil {
		t.Fatal(err)
	}
}

func codexRequestLog(t *testing.T, log string) []any {
	t.Helper()
	text, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	var messages []any
	for _, line := range claudeLines(string(text)) {
		message, err := jsonvalue.Parse([]byte(line))
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		messages = append(messages, message)
	}
	return messages
}

// codexQuotaRequest is the request production builds for a native-login Codex
// profile at directory, so it carries whatever the constructor captures of the
// login (the account it names) rather than a literal that omits it.
func codexQuotaRequest(directory string, environment map[string]string) QuotaRefreshRequest {
	profile := core.HarnessProfile{
		Enabled:     true,
		Kind:        core.HarnessKindCodex,
		Home:        directory,
		Environment: core.EnvironmentFromMap(environment),
	}
	return QuotaRefreshRequestForProfile("codex", &profile, directory)
}

// codexStarts is how many times the fake app-server has started. Each start
// appends a line to `<request log>.starts`.
func codexStarts(log string) int {
	text, err := os.ReadFile(log + ".starts")
	if err != nil {
		return 0
	}
	return len(claudeLines(string(text)))
}

func pollCodexProfile(ctx context.Context, directory string, environment map[string]string) QuotaRefreshOutcome {
	root := managedCodexCacheRoot(directory)
	outcome, codexClient := refreshProfileWithGate(ctx, slog.Default(), codexQuotaRequest(directory, environment), nil, &root, core.NewGate())
	if codexClient != nil {
		codexClient.Shutdown(ctx, slog.Default())
	}
	return outcome
}

// codexMessage reads a pointer out of one logged request.
func codexMessage(message any, pointer string) any {
	value, _ := quotaJSONPointer(message, pointer)
	return value
}

// Hard-won: c94c68c0: host and container could spend the same Codex refresh token and kill a live turn
func TestExpiredCodexLoginIsRenewedOnceBeforeQuotaRead(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, -time.Minute, 2*time.Hour)
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
read_and_log() {
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
case "$line" in *'"refreshToken":true'*)
    echo '{"tokens":{"access_token":"rotated","refresh_token":"next","account_id":"account"},"last_refresh":"2099-01-01T00:00:00Z"}' > "$CODEX_AUTH_FILE" ;;
esac
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_and_log
printf '%s\n' '{"id":3,"result":{"rateLimitResetCredits":{"availableCount":1},"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300},"credits":{"hasCredits":true,"unlimited":false,"balance":"12.75"}}}}'
read_and_log
printf '%s\n' '{"id":4,"result":{"account":{"type":"chatgpt"}}}'
read_and_log
printf '%s\n' '{"id":5,"result":{"rateLimits":{"primary":{"usedPercent":26,"windowDurationMins":300}}}}'
`)

	root := managedCodexCacheRoot(directory)
	request := codexQuotaRequest(directory, environment)
	gate := core.NewGate()
	outcome, client := refreshProfileWithGate(t.Context(), slog.Default(), request, nil, &root, gate)
	defer func() {
		if client != nil {
			client.Shutdown(t.Context(), slog.Default())
		}
	}()

	if outcome.Report.Error != nil {
		t.Fatalf("error = %q", *outcome.Report.Error)
	}
	if outcome.Report.BankedResets == nil || *outcome.Report.BankedResets != 1 {
		t.Fatalf("banked resets = %v", outcome.Report.BankedResets)
	}
	if want := wiretypes.NewPaidCreditsLimited(12.75); outcome.Report.PaidCredits == nil || !jsonvalue.Equal(outcome.Report.PaidCredits.Balance, want.Balance) || outcome.Report.PaidCredits.Kind != want.Kind {
		t.Fatalf("paid credits = %#v", outcome.Report.PaidCredits)
	}
	if window := outcome.Report.FiveHourWindow(); window == nil || *window.RemainingPercent != 75 {
		t.Fatalf("five hour = %#v", window)
	}
	facts, err := readCodexGrant(environment["CODEX_AUTH_FILE"], nil)
	if err != nil || !outcome.CredentialsChanged || facts.accessToken == nil || *facts.accessToken != "rotated" {
		t.Fatalf("renewal: changed=%v, error=%v", outcome.CredentialsChanged, err)
	}

	messages := codexRequestLog(t, log)
	if len(messages) != 7 || codexMessage(messages[2], "/params/refreshToken") != true || codexMessage(messages[5], "/params/refreshToken") != false {
		t.Fatalf("expected one renewal then a read: %v", messages)
	}
	for i, method := range []string{"initialize", "initialized", "account/read", "initialize", "initialized", "account/read", "account/rateLimits/read"} {
		if got := codexMessage(messages[i], "/method"); got != method {
			t.Fatalf("message %d = %v, want %s", i, got, method)
		}
	}
	original := client
	outcome, client = refreshProfileWithGate(t.Context(), slog.Default(), request, client, &root, gate)
	if outcome.Report.Error != nil || client == nil || client != original {
		t.Fatal("the next poll must reuse the app-server")
	}
}

// Hard-won: #1485: separate daemons could concurrently spend one Codex refresh token
func TestCodexQuotaProcessesShareRefreshOwnershipAndRecheckExpiry(t *testing.T) {
	const childHome = "MJ_CODEX_QUOTA_TRANSACTION_HOME"
	const childEnvironment = "MJ_CODEX_QUOTA_TRANSACTION_ENV"
	if home, ok := os.LookupEnv(childHome); ok {
		var environment map[string]string
		if err := json.Unmarshal([]byte(os.Getenv(childEnvironment)), &environment); err != nil {
			t.Fatal(err)
		}
		outcome := checkCodexGrant(t.Context(), home, environment, nil)
		if !isRenewed(outcome) {
			t.Fatalf("check = %#v", outcome)
		}
		return
	}

	// A short directory: the control socket's path must fit sun_path.
	directory, err := os.MkdirTemp("", "codex-quota")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	unrelated := t.TempDir()
	writeCodexAuth(t, directory, 600*time.Second, 3_000*time.Second)
	writeCodexAuth(t, unrelated, 10*3_600*time.Second, 3_600*time.Second)
	// The first app-server stops inside its refresh RPC. The socket gives
	// the parent ownership of the interleaving; no live provider is
	// contacted.
	socketPath := filepath.Join(directory, "refresh.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	script := `#!/usr/bin/python3
import json, os, socket, sys
for line in sys.stdin:
    message = json.loads(line)
    with open(os.environ['CODEX_USAGE_TEST_LOG'], 'a') as log:
        log.write(line)
    method = message.get('method')
    if method == 'initialized':
        continue
    if method == 'account/read':
        if message['params']['refreshToken']:
            with socket.socket(socket.AF_UNIX) as control:
                control.connect(os.environ['CODEX_REFRESH_SOCKET'])
                control.sendall(b'R')
                assert control.recv(1) == b'G'
            with open(os.environ['CODEX_FRESH_AUTH']) as source:
                fresh = source.read()
            with open(os.environ['CODEX_AUTH_FILE'], 'w') as target:
                target.write(fresh)
        result = {'account': {'type': 'chatgpt'}}
    elif method == 'account/rateLimits/read':
        result = {'rateLimits': {'primary': {'usedPercent': 25, 'windowDurationMins': 300}}}
    else:
        result = {}
    print(json.dumps({'id': message['id'], 'result': result}), flush=True)
`
	// Fake commands are read by /bin/sh, so invoke Python explicitly rather
	// than relying on the source file's shebang.
	pythonScript := filepath.Join(directory, "quota-server.py")
	if err := os.WriteFile(pythonScript, []byte(script), 0o666); err != nil {
		t.Fatal(err)
	}
	launcher := "exec /usr/bin/python3 " + core.PosixQuote(pythonScript) + " \"$@\"\n"
	environment, firstLog := fakeCodexAppServer(directory, launcher)
	environment["CODEX_REFRESH_SOCKET"] = socketPath
	environment["CODEX_FRESH_AUTH"] = filepath.Join(unrelated, "auth.json")
	encoded, err := json.Marshal(environment)
	if err != nil {
		t.Fatal(err)
	}
	isolated := targets.NewIsolatedTest(targets.TestName("quota::tests", "TestCodexQuotaProcessesShareRefreshOwnershipAndRecheckExpiry")).
		Env(childHome, directory).
		Env(childEnvironment, string(encoded)).
		IsolatedStore(filepath.Join(directory, "child-instance"))
	childDone := make(chan async.Result[core.ProcessOutput], 1)
	go func() {
		output, err := isolated.Output()
		childDone <- async.Result[core.ProcessOutput]{Value: output, Err: err}
	}()
	accepted := make(chan net.Conn, 1)
	go func() {
		connection, err := listener.Accept()
		if err == nil {
			accepted <- connection
		}
	}()
	var control net.Conn
	select {
	case control = <-accepted:
	case first := <-childDone:
		t.Fatalf("first quota process exited before its refresh: %v\n%s\n%s", first.Err, first.Value.Stdout, first.Value.Stderr)
	case <-time.After(20 * time.Second):
		t.Fatal("first process entered its refresh")
	}
	defer control.Close()
	signal := make([]byte, 1)
	if _, err := control.Read(signal); err != nil || signal[0] != 'R' {
		t.Fatalf("signal = %q, %v", signal, err)
	}

	secondLog := filepath.Join(directory, "second.jsonl")
	environment["CODEX_USAGE_TEST_LOG"] = secondLog
	second := make(chan QuotaRefreshOutcome, 1)
	go func() { second <- pollCodexProfile(t.Context(), directory, environment) }()
	// Poll the contender while the first process is paused before writing.
	select {
	case <-second:
		t.Fatal("the contender finished while the first process held the login")
	case <-time.After(250 * time.Millisecond):
	}
	if _, err := os.Stat(secondLog); err == nil {
		t.Fatal("waiting must precede app-server RPCs")
	}

	unrelatedEnvironment, _ := fakeCodexAppServer(unrelated, launcher)
	independent := make(chan QuotaRefreshOutcome, 1)
	go func() { independent <- pollCodexProfile(t.Context(), unrelated, unrelatedEnvironment) }()
	select {
	case outcome := <-independent:
		if outcome.Report.Error != nil {
			t.Fatalf("independent error = %q", *outcome.Report.Error)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a different credential home must not wait")
	}

	if _, err := control.Write([]byte("G")); err != nil {
		t.Fatal(err)
	}
	select {
	case outcome := <-second:
		if outcome.Report.Error != nil || outcome.Report.FiveHourWindow() == nil {
			t.Fatalf("second check = %#v", outcome.Report)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the waiting probe resumes after the first transaction")
	}
	first := <-childDone
	if output := first.Value; first.Err != nil || output.Status == nil || !output.Status.Success() {
		t.Fatalf("first quota process failed: %v\n%s\n%s", first.Err, output.Stdout, output.Stderr)
	}
	rotations := func(log string) int {
		count := 0
		for _, message := range codexRequestLog(t, log) {
			if codexMessage(message, "/params/refreshToken") == true {
				count++
			}
		}
		return count
	}
	if count := rotations(firstLog); count != 1 {
		t.Fatalf("first rotations = %d", count)
	}
	if count := rotations(secondLog); count != 0 {
		t.Fatalf("second rotations = %d", count)
	}
}

func TestACodexLoginFarFromExpiryIsPolledWithoutARotation(t *testing.T) {
	directory := t.TempDir()
	// Ten hours left on an eleven-hour token: outside both margins.
	writeCodexAuth(t, directory, 10*3_600*time.Second, 3_600*time.Second)
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
echo started >> "$CODEX_USAGE_TEST_LOG.starts"
read_and_log() {
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_and_log
printf '%s\n' '{"id":3,"result":{"rateLimits":{"planType":"pro","primary":{"usedPercent":25,"windowDurationMins":300}}}}'
`)

	outcome := pollCodexProfile(t.Context(), directory, environment)

	if outcome.Report.Error != nil {
		t.Fatalf("error = %q", *outcome.Report.Error)
	}
	if outcome.Report.MonthlyPriceUsd == nil || *outcome.Report.MonthlyPriceUsd != 200 {
		t.Fatalf("price = %v", outcome.Report.MonthlyPriceUsd)
	}
	if len(outcome.Report.Windows) != 1 {
		t.Fatalf("expected one quota window: %#v", outcome.Report.Windows)
	}
	if window := outcome.Report.Windows[0]; window.Used != nil || window.Limit != nil {
		t.Fatalf("window = %#v", window)
	}
	if outcome.CredentialsChanged {
		t.Fatal("credentials changed")
	}

	messages := codexRequestLog(t, log)
	if codexStarts(log) != 1 || len(messages) != 4 {
		t.Fatalf("%d messages", len(messages))
	}
	if codexMessage(messages[0], "/method") != "initialize" || codexMessage(messages[1], "/method") != "initialized" ||
		codexMessage(messages[2], "/params/refreshToken") != false || codexMessage(messages[3], "/method") != "account/rateLimits/read" {
		t.Fatalf("messages = %v", messages)
	}
}

func TestACodexAppServerWithoutTheRefreshFlagStillReportsQuota(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, 600*time.Second, 3_000*time.Second)
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
read_and_log() {
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
case "$line" in *'"refreshToken":true'*) echo '{"id":2,"error":{"code":-32601,"message":"unknown parameter"}}'; exit ;; esac
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
read_and_log
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":40,"windowDurationMins":300}}}}'
`)

	const reason = "installed Codex does not support login renewal"
	check := checkCodexGrant(t.Context(), directory, environment, nil)
	if failed, ok := check.(GrantCheckFailed); !ok || !strings.Contains(failed.Detail, reason) {
		t.Fatalf("unsupported renewal: %#v", check)
	}
	if got := pollCodexProfile(t.Context(), directory, environment); got.Report.Error == nil || !strings.Contains(*got.Report.Error, reason) {
		t.Fatalf("an unsupported renewal must stop the poll: %#v", got.Report)
	}
	for _, message := range codexRequestLog(t, log) {
		if codexMessage(message, "/method") == "account/rateLimits/read" {
			t.Fatal("quota read after unsupported renewal")
		}
	}
	writeCodexAuth(t, directory, 10*time.Hour, time.Hour)
	outcome := pollCodexProfile(t.Context(), directory, environment)

	if outcome.Report.Error != nil {
		t.Fatalf("error = %q", *outcome.Report.Error)
	}
	if window := outcome.Report.FiveHourWindow(); window == nil || *window.RemainingPercent != 60 {
		t.Fatalf("five hour = %#v", window)
	}
}

// Hard-won: 7f4649508: re-preparing Codex rejected a healthy cached client after its CLI disappeared.
func TestCachedCodexKeepsPollingAfterItsLauncherDisappears(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, 36_000*time.Second, 3_600*time.Second)
	script := `#!/bin/sh
id=0
while IFS= read -r line; do
    case "$line" in
        *'"method":"initialized"'*) continue ;;
    esac
    id=$((id + 1))
    case "$line" in
        *'"method":"account/read"'*) result='{"account":{"type":"chatgpt"}}' ;;
        *'"method":"account/rateLimits/read"'*) result='{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300}}}' ;;
        *) result='{}' ;;
    esac
    printf '{"id":%s,"result":%s}\n' "$id" "$result"
done
`
	core.InstallFakeCommand(directory, "codex", script)
	request := codexQuotaRequest(directory, map[string]string{
		"PATH": directory,
		// If lookup is retried after the executable disappears, preparation
		// fails deterministically without touching the host cache or
		// network.
		"XDG_CACHE_HOME": "relative-cache-is-unusable",
	})
	first, codexClient := refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, nil, nil)
	if first.Report.Error != nil {
		t.Fatalf("error = %q", *first.Report.Error)
	}
	if codexClient == nil {
		t.Fatal("the first poll caches its app-server")
	}
	if err := os.Remove(filepath.Join(directory, "codex")); err != nil {
		t.Fatal(err)
	}
	second, codexClient := refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, codexClient, nil)
	// Stop the child even if the assertion below detects the regression.
	if codexClient == nil {
		t.Fatal("cached app-server survives")
	}
	codexClient.Shutdown(t.Context(), slog.Default())
	if second.Report.Error != nil {
		t.Fatalf("error = %q", *second.Report.Error)
	}
	if window := second.Report.FiveHourWindow(); window == nil || *window.RemainingPercent != 75 {
		t.Fatalf("five hour = %#v", window)
	}
	// Hard-won: ce1937477: a fresh installation failure lost its actionable cause in the quota report.
	unavailable, codexClient := refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, nil, nil)
	if codexClient != nil {
		t.Fatal("no client without a launcher")
	}
	if unavailable.Report.Error == nil {
		t.Fatal("the stopped client cannot serve this poll")
	}
	failure := *unavailable.Report.Error
	if !strings.Contains(failure, "could not prepare the pinned harness") ||
		!strings.Contains(failure, "managed harness cache root must be absolute") {
		t.Fatalf("error = %q", failure)
	}
}

// Hard-won: 7f4649508: an ambient CLI's non-UTF-8 directory was replaced before process startup.
func TestInheritedNativePathReportsANonUTF8QuotaHarness(t *testing.T) {
	// macOS filesystems reject the non-UTF-8 directory name this fixture
	// needs.
	if runtime.GOOS == "darwin" {
		t.Skip("macOS filesystems reject non-UTF-8 names")
	}
	const childHome = "MJ_NATIVE_QUOTA_PATH_HOME"
	if home, ok := os.LookupEnv(childHome); ok {
		request := codexQuotaRequest(home, map[string]string{"XDG_CACHE_HOME": "relative-cache-is-unusable"})
		outcome, codexClient := refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, nil, nil)
		if codexClient != nil {
			t.Fatal("no client from a path CommandSpec cannot carry")
		}
		if outcome.Report.Error == nil {
			t.Fatal("native path cannot enter CommandSpec")
		}
		failure := *outcome.Report.Error
		if !strings.Contains(failure, "quota harness path is not UTF-8:") || !strings.Contains(failure, "bin-") {
			t.Fatalf("error = %q", failure)
		}
		return
	}
	directory := t.TempDir()
	writeCodexAuth(t, directory, 36_000*time.Second, 3_600*time.Second)
	bin := filepath.Join(directory, "bin-\xff")
	if err := os.Mkdir(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(bin, "codex", `#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 1
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300}}}}'
IFS= read -r line
`)
	targets.NewIsolatedTest(targets.TestName("quota::tests", "TestInheritedNativePathReportsANonUTF8QuotaHarness")).
		Env(childHome, directory).
		Env("PATH", bin).
		IsolatedStore(filepath.Join(directory, "child-instance")).
		Run(t)
}

// TestACachedAppServerStopsWhenTheProfileLeavesTheChatgptLogin: a profile
// switched off the ChatGPT login stops the app-server cached for it instead
// of handing it back to be kept until the daemon exits.
func TestACachedAppServerStopsWhenTheProfileLeavesTheChatgptLogin(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, 10*3_600*time.Second, 3_600*time.Second)
	environment, _ := fakeCodexAppServer(directory, `#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 1
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":9,"windowDurationMins":300}}}}'
IFS= read -r line
`)
	request := codexQuotaRequest(directory, environment)
	root := managedCodexCacheRoot(directory)
	first, codexClient := refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, nil, &root)
	if first.Report.Error != nil {
		t.Fatalf("error = %q", *first.Report.Error)
	}
	if codexClient == nil {
		t.Fatal("the ChatGPT poll caches its app-server")
	}

	switched := request
	switched.CodexSource = core.CodexQuotaSourceUsagePriced{Provider: "ollama"}
	second, codexClient := refreshProfileWithCacheRoot(t.Context(), slog.Default(), switched, codexClient, &root)
	if !second.Report.IsUsagePriced() {
		t.Fatalf("report = %#v", second.Report)
	}
	if codexClient != nil {
		t.Fatal("the unused app-server is stopped")
	}
}

// TestAFailedRotationInANewAppServerEndsThePoll: a rotation that fails in an
// app-server this poll started ends the poll: starting another one for the
// quota read would repeat the failure (#1224).
func TestAFailedRotationInANewAppServerEndsThePoll(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, -time.Minute, 2*time.Hour)
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
printf 'start\n' >> "$CODEX_USAGE_TEST_LOG.starts"
read_and_log() {
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"id":2,"result":{"account":null}}'
IFS= read -r line
`)

	gate := core.NewGate()
	gate.BeginDraining()
	root := managedCodexCacheRoot(directory)
	deferred, client := refreshProfileWithGate(t.Context(), slog.Default(), codexQuotaRequest(directory, environment), nil, &root, gate)
	if client != nil || deferred.CredentialsChanged || deferred.Report.Error == nil || !strings.Contains(*deferred.Report.Error, "deferred") {
		t.Fatalf("expected deferral without renewal: %#v", deferred)
	}
	// Shutdown can stop the child before it logs the initialized notification.
	duringDrain := codexRequestLog(t, log)
	if codexStarts(log) != 1 || len(duringDrain) < 1 || len(duringDrain) > 2 || codexMessage(duringDrain[0], "/method") != "initialize" ||
		(len(duringDrain) == 2 && codexMessage(duringDrain[1], "/method") != "initialized") {
		t.Fatalf("unexpected request during drain: %v", duringDrain)
	}

	outcome := pollCodexProfile(t.Context(), directory, environment)

	if outcome.Report.Error == nil || *outcome.Report.Error != "could not refresh the Codex login: not signed in with ChatGPT" {
		t.Fatalf("error = %v", outcome.Report.Error)
	}
	if starts := codexStarts(log); starts != 2 {
		t.Fatalf("starts = %d", starts)
	}
	messages := codexRequestLog(t, log)[len(duringDrain):]
	if len(messages) != 3 || codexMessage(messages[2], "/params/refreshToken") != true {
		t.Fatalf("messages = %v", messages)
	}
}

// TestAFailedRotationInACachedAppServerRecoversInTheSamePoll: the #1224
// case: a cached app-server whose rotation fails stays signed out until it
// restarts. The poll replaces it and reads the quota with the new one,
// which reads the credential file again.
//
// Hard-won: 4de4844fb: cached rotation recovery reused a disappeared CLI instead of preparing its replacement.
func TestAFailedRotationInACachedAppServerRecoversInTheSamePoll(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, 10*3_600*time.Second, 3_600*time.Second)
	script := `#!/bin/sh
starts="$CODEX_USAGE_TEST_LOG.starts"
started_before=no
[ -e "$starts" ] && started_before=yes
printf 'start\n' >> "$starts"
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 1
if [ "$started_before" = no ]; then
    printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":10,"windowDurationMins":300}}}}'
    IFS= read -r line || exit 1
    echo "ERROR codex_login::auth::manager: Failed to refresh token status=401 Unauthorized" >&2
    printf '%s\n' '{"id":4,"result":{"account":null}}'
else
    printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":29,"windowDurationMins":10080}}}}'
fi
IFS= read -r line
`
	environment, log := fakeCodexAppServer(directory, script)
	replacementBin := filepath.Join(directory, "replacement-bin")
	if err := os.Mkdir(replacementBin, 0o777); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(directory, "codex", script)
	environment["PATH"] = strings.Join([]string{directory, replacementBin}, string(os.PathListSeparator))
	environment["XDG_CACHE_HOME"] = "relative-cache-is-unusable"

	first, codexClient := refreshProfileWithCacheRoot(t.Context(), slog.Default(), codexQuotaRequest(directory, environment), nil, nil)
	if first.Report.Error != nil {
		t.Fatalf("error = %q", *first.Report.Error)
	}
	if codexClient == nil {
		t.Fatal("the first poll caches its app-server")
	}

	if err := os.Remove(filepath.Join(directory, "codex")); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(replacementBin, "codex", script)
	second, codexClient := refreshProfileWithCacheRoot(t.Context(), slog.Default(), codexQuotaRequest(directory, environment), codexClient, nil)
	if codexClient != nil {
		codexClient.Shutdown(t.Context(), slog.Default())
	}

	if second.Report.Error != nil {
		t.Fatalf("error = %q", *second.Report.Error)
	}
	if window := second.Report.WeeklyWindow(); window == nil || *window.RemainingPercent != 71 {
		t.Fatalf("weekly = %#v", window)
	}
	if starts := codexStarts(log); starts != 2 {
		t.Fatalf("starts = %d", starts)
	}
}

func TestAnUnreachableGrokReportsTheFailureInsteadOfAZeroReading(t *testing.T) {
	directory := t.TempDir()
	core.InstallFakeCommand(directory, "grok", "#!/bin/sh\nexit 1\n")

	outcome, _ := refreshProfileWithCacheRoot(t.Context(), slog.Default(), QuotaRefreshRequest{
		ProfileID:   "grok",
		Harness:     core.HarnessKindGrok,
		AuthScheme:  core.AuthSchemeNativeLogin{},
		SourceHome:  directory,
		Environment: map[string]string{"PATH": directory},
		Cwd:         directory,
		CodexSource: core.CodexQuotaSourceChatGptLogin{},
	}, nil, nil)
	report := outcome.Report

	if len(report.Windows) != 0 {
		t.Fatalf("windows = %#v", report.Windows)
	}
	if report.Error == nil || *report.Error != "grok agent stdio exited before answering the usage request" {
		t.Fatalf("error = %v", report.Error)
	}
}

func processIsGone(pid int) bool {
	// Signal 0 only probes whether the process exists.
	return syscall.Kill(pid, 0) != nil
}

func probeManagedCodex(t *testing.T, quotas *QuotaManager) (*ProbeResult, int) {
	t.Helper()
	directory := t.TempDir()
	pidFile := filepath.Join(directory, "codex.pid")
	// A `codex app-server` stand-in: answer one quota refresh, then stay
	// alive on stdin the way the real one does between refreshes. The
	// managed launcher runs the script directly, so `$$` is the spawned
	// process.
	installFakeManagedCodex(managedCodexCacheRoot(directory), `#!/bin/sh
printf '%s\n' "$$" > "$CODEX_QUOTA_TEST_PID"
IFS= read -r line || exit 0
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 0
IFS= read -r line || exit 0
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 0
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300}}}}'
while IFS= read -r line; do :; done
`)
	request := QuotaRefreshRequest{
		ProfileID:  "codex-1",
		Harness:    core.HarnessKindCodex,
		AuthScheme: core.AuthSchemeNativeLogin{},
		SourceHome: directory,
		Environment: map[string]string{
			"PATH":                 directory,
			"CODEX_QUOTA_TEST_PID": pidFile,
		},
		Cwd:         directory,
		CodexSource: core.CodexQuotaSourceChatGptLogin{},
	}

	root := managedCodexCacheRoot(directory)
	quotas.cacheRoot = &root
	result := quotas.StartProbe(request)(t.Context())
	t.Cleanup(func() { result.Discard(t.Context()) })
	if report := result.Outcome.Report; report.Error != nil {
		t.Fatalf("the stand-in app-server must answer the quota query: %q", *report.Error)
	}
	text, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	if processIsGone(pid) {
		t.Fatal("the app-server exited before the probe result was applied")
	}
	return &result, pid
}

func TestDiscardStopsCodexClientOnPanicBeforeTransfer(t *testing.T) {
	result, pid := probeManagedCodex(t, &QuotaManager{})
	func() {
		defer func() {
			if got := recover(); got != "before transfer" {
				t.Fatalf("unexpected panic: %v", got)
			}
		}()
		defer result.Discard(t.Context())
		panic("before transfer")
	}()
	if result.client != nil || !processIsGone(pid) {
		t.Fatal("discard must release and stop the unclaimed app-server")
	}
	result.Discard(t.Context())
	if result.Outcome.Report.ProfileID != "codex-1" {
		t.Fatal("repeated discard lost the probe outcome")
	}
}

func TestDroppingAProfileFromTheConfigurationStopsItsCodexQuotaClient(t *testing.T) {
	var quotas QuotaManager
	defer quotas.Shutdown(t.Context())
	result, pid := probeManagedCodex(t, &quotas)
	quotas.FinishProbe(result)
	if result.client != nil {
		t.Fatal("the result retained the transferred client")
	}
	result.Discard(t.Context())
	if processIsGone(pid) {
		t.Fatal("discard stopped the app-server after transfer to the manager")
	}

	// The profile leaves the configuration, so the next batch no longer
	// carries it.
	quotas.RefreshProfiles(t.Context(), nil, func(QuotaRefreshOutcome) {})

	if !processIsGone(pid) {
		t.Fatal("a profile removed from the configuration must not leave its `codex app-server` child running")
	}
}

func TestCodexRetriesRefusedRenewalOnlyAfterRefreshTokenChanges(t *testing.T) {
	// Codex 0.177.1 returns the same null account for rejected grants and
	// transient failures. Only diagnostics from this renewal distinguish them.
	const manager = "ERROR codex_login::auth::manager: Failed to refresh token"
	const unknown = "\nWARN codex_login::auth::manager: Encountered unknown response while refreshing token"
	const badRequest = manager + " status=400 Bad Request"
	const unauthorized = manager + " status=401 Unauthorized"
	for _, tc := range []struct {
		name       string
		diagnostic string
		refused    bool
	}{
		{"bad request", badRequest, true},
		{"recognized unauthorized", unauthorized, true},
		{"already used", manager + ": Your access token could not be refreshed because your refresh token was already used. Please log out and sign in again.", true},
		{"gateway unauthorized", unauthorized + unknown, false},
		{"non-oauth bad request", badRequest + unknown, false},
		{"forbidden", manager + " status=403 Forbidden", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			environment, log := fakeCodexAppServer(directory, `#!/bin/sh
echo started >> "$CODEX_USAGE_TEST_LOG.starts"
id=0
while IFS= read -r line; do
    printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
    case "$line" in
        *'"method":"initialized"'*) continue ;;
    esac
    id=$((id + 1))
    case "$line" in
        *'"refreshToken":true'*)
            printf '%s\n' "$RENEWAL_ERROR" >&2
            result='{"account":null,"requiresOpenaiAuth":true}' ;;
        *'"method":"account/read"'*)
            result='{"account":{"type":"chatgpt"}}' ;;
        *'"method":"account/rateLimits/read"'*) result='{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300}}}' ;;
        *) result='{}' ;;
    esac
    printf '{"id":%s,"result":%s}\n' "$id" "$result"
done
`)
			environment["RENEWAL_ERROR"] = tc.diagnostic
			writeCodexAuth(t, directory, 10*time.Minute, 50*time.Minute)
			for i := 0; i < 2; i++ {
				checkCodexGrant(t.Context(), directory, environment, nil)
			}
			want := 2
			if tc.refused {
				want = 1
			}
			if starts := codexStarts(log); starts != want {
				t.Fatalf("starts %d want %d", starts, want)
			}
			replaceRefreshToken(t, environment["CODEX_AUTH_FILE"], "refresh")
			checkCodexGrant(t.Context(), directory, environment, nil)
			if starts := codexStarts(log); starts != want+1 {
				t.Fatalf("replacement starts %d", starts)
			}
		})
	}
}

func TestImplicitCodexRefreshRefusalStopsQuotaPollsUntilTheGrantChanges(t *testing.T) {
	directory := t.TempDir()
	// No JWT expiry for the daemon to rotate proactively. App-server can
	// still refresh on startup or while answering the quota probe.
	path := filepath.Join(directory, "auth.json")
	if err := os.WriteFile(path, []byte(`{"tokens":{"access_token":"opaque","refresh_token":"original"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
echo started >> "$CODEX_USAGE_TEST_LOG.starts"
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
echo "ERROR codex_login::auth::manager: Failed to refresh token: Your access token could not be refreshed because your refresh token was revoked. Please log out and sign in again." >&2
printf '%s\n' '{"id":2,"result":{"account":null,"requiresOpenaiAuth":true}}'
`)
	for i, want := range []int{1, 1, 2} {
		if i == 2 {
			replaceRefreshToken(t, path, "original")
		}
		outcome := pollCodexProfile(t.Context(), directory, environment)
		if outcome.Report.Error == nil || !strings.HasSuffix(*outcome.Report.Error, "not signed in with ChatGPT") {
			t.Fatalf("poll %d: error = %v", i, outcome.Report.Error)
		}
		if got := codexStarts(log); got != want {
			t.Fatalf("poll %d: got %d app-server starts, want %d", i, got, want)
		}
	}
	for _, request := range codexRequestLog(t, log) {
		if codexMessage(request, "/params/refreshToken") != false {
			t.Fatal("expected an ordinary quota read without proactive rotation")
		}
	}
}

func TestRateLimitsReadImplicitRefreshRefusalStopsQuotaPollsUntilTheGrantChanges(t *testing.T) {
	const manager = "ERROR codex_login::auth::manager: Failed to refresh token"
	const unknown = "\nWARN codex_login::auth::manager: Encountered unknown response while refreshing token"
	for _, tc := range []struct {
		name       string
		diagnostic string
		refused    bool
	}{
		{"already used sentence", manager + ": Your access token could not be refreshed because your refresh token was already used. Please log out and sign in again.", true},
		{"recognized unauthorized", manager + " status=401 Unauthorized", true},
		{"bad request with generic sentence", manager + " status=400 Bad Request\n" + manager + ": Your access token could not be refreshed. Please log out and sign in again.", true},
		{"generic sentence alone", manager + ": Your access token could not be refreshed. Please log out and sign in again.", false},
		{"gateway unauthorized", manager + " status=401 Unauthorized" + unknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "auth.json")
			if err := os.WriteFile(path, []byte(`{"tokens":{"access_token":"opaque","refresh_token":"original"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			environment, log := fakeCodexAppServer(directory, `#!/bin/sh
echo started >> "$CODEX_USAGE_TEST_LOG.starts"
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt","planType":"plus"}}}'
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
printf '%s\n' "$RL_ERROR" >&2
printf '%s\n' '{"id":3,"error":{"code":-32603,"message":"failed to fetch codex rate limits: 401 Unauthorized"}}'
`)
			environment["RL_ERROR"] = tc.diagnostic
			wantStarts := []int{1, 1, 2}
			if !tc.refused {
				wantStarts = []int{1, 2, 3}
			}
			for i, want := range wantStarts {
				if i == 2 {
					replaceRefreshToken(t, path, "original")
				}
				outcome := pollCodexProfile(t.Context(), directory, environment)
				if outcome.Report.Error == nil {
					t.Fatalf("poll %d: expected error", i)
				}
				if got := codexStarts(log); got != want {
					t.Fatalf("poll %d: got %d app-server starts, want %d", i, got, want)
				}
			}
		})
	}
}

func TestStaleCachedCodexRefusalSentenceDoesNotPoisonReplacementGrant(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, 10*time.Hour, time.Hour)
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
echo started >> "$CODEX_USAGE_TEST_LOG.starts"
first=0
if [ ! -f "$CODEX_USAGE_TEST_LOG.first" ]; then
    first=1
    : > "$CODEX_USAGE_TEST_LOG.first"
fi
id=0
call=0
while IFS= read -r line; do
    case "$line" in
        *'"method":"initialized"'*) continue ;;
    esac
    id=$((id + 1))
    case "$line" in
        *'"method":"initialize"'*)
            printf '{"id":%s,"result":{}}\n' "$id" ;;
        *'"refreshToken":true'*)
            printf '%s\n' '{"auth_mode":"chatgpt","tokens":{"access_token":"rotated","refresh_token":"grant-b","account_id":"account"}}' > "$CODEX_AUTH_FILE"
            printf '{"id":%s,"result":{"account":{"type":"chatgpt"}}}\n' "$id" ;;
        *'"method":"account/read"'*)
            printf '{"id":%s,"result":{"account":{"type":"chatgpt"}}}\n' "$id" ;;
        *'"method":"account/rateLimits/read"'*)
            call=$((call + 1))
            if [ "$first" -eq 1 ] && [ "$call" -eq 1 ]; then
                # Implicit refresh refusal logged during an earlier succeeding call on grant A.
                echo "ERROR codex_login::auth::manager: Failed to refresh token: Your access token could not be refreshed because your refresh token was already used. Please log out and sign in again." >&2
                printf '{"id":%s,"result":{"rateLimits":{"primary":{"usedPercent":20,"windowDurationMins":300}}}}\n' "$id"
            elif [ "$first" -eq 1 ]; then
                # Later unrelated failure on the same cached process after grant B was adopted.
                printf '{"id":%s,"error":{"code":-32603,"message":"temporary backend outage"}}\n' "$id"
            else
                printf '{"id":%s,"result":{"rateLimits":{"primary":{"usedPercent":30,"windowDurationMins":300}}}}\n' "$id"
            fi ;;
        *) printf '{"id":%s,"result":{}}\n' "$id" ;;
    esac
done
`)
	request := codexQuotaRequest(directory, environment)
	root := managedCodexCacheRoot(directory)
	var client *CodexUsageClient
	defer func() {
		if client != nil {
			client.Shutdown(t.Context(), slog.Default())
		}
	}()

	// Poll 1: succeeds on grant A while logging an implicit refusal sentence.
	outcome, client := refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, client, &root)
	if outcome.Report.Error != nil || client == nil {
		t.Fatalf("poll 1: err=%v client=%v", outcome.Report.Error, client)
	}
	// The grant refresher rotates A to B outside the cached process.
	writeCodexAuth(t, directory, 10*time.Minute, 50*time.Minute)
	if got := checkCodexGrant(t.Context(), directory, environment, nil); !isRenewed(got) {
		t.Fatalf("%#v", got)
	}
	outcome, client = refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, client, &root)
	if outcome.Report.Error != nil {
		t.Fatalf("poll 2 must succeed on fresh confirmation of grant B, got %q", *outcome.Report.Error)
	}
	if codexStarts(log) != 3 {
		t.Fatalf("expected fresh confirmation process, got %d starts", codexStarts(log))
	}
	// Poll 3: grant B stays usable.
	outcome, client = refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, client, &root)
	if outcome.Report.Error != nil {
		t.Fatalf("poll 3: grant B was poisoned: %q", *outcome.Report.Error)
	}
}

func TestCodexMidRPCSwapDoesNotPoisonNewGrant(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "auth.json")
	if err := os.WriteFile(path, []byte(`{"tokens":{"access_token":"opaque","refresh_token":"grant-a"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
echo started >> "$CODEX_USAGE_TEST_LOG.starts"
first=0
if [ ! -f "$CODEX_USAGE_TEST_LOG.first" ]; then
    first=1
    : > "$CODEX_USAGE_TEST_LOG.first"
fi
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
if [ "$first" -eq 1 ]; then
    # Simulate a native Codex login saving valid grant-b before grant-a's refusal returns.
    printf '%s\n' '{"tokens":{"access_token":"opaque","refresh_token":"grant-b"}}' > "$CODEX_AUTH_FILE"
    echo "ERROR codex_login::auth::manager: Failed to refresh token status=401 Unauthorized" >&2
    printf '%s\n' '{"id":2,"result":{"account":null,"requiresOpenaiAuth":true}}'
    exit 0
fi
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
IFS= read -r line || exit 1
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":15,"windowDurationMins":300}}}}'
`)
	first := pollCodexProfile(t.Context(), directory, environment)
	if first.Report.Error == nil {
		t.Fatal("first poll should report grant-a's failure")
	}
	second := pollCodexProfile(t.Context(), directory, environment)
	if second.Report.Error != nil {
		t.Fatalf("second poll must succeed with newly saved grant-b, got %q", *second.Report.Error)
	}
	if codexStarts(log) != 2 {
		t.Fatalf("got %d starts, want 2", codexStarts(log))
	}
}
