package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// The dashboard reads the selected session's working context every 5
// seconds in Go mode and each live checkout's git status every minute, for
// as long as a read fails. Each failed read is logged once, with its
// session, by its job, against the session's previous failure of that read,
// which the dashboard keeps: at WARN when it differs from the read before
// it, and at DEBUG when it repeats it. A success makes the next failure
// warn again. Each session and each of the two reads keep their own
// previous failure. A read is logged before the dashboard takes its answer,
// so one whose answer a stopped dashboard never takes is logged too.
func TestAFailedSessionCheckoutReadWarnsOnlyWhenItsFailureChanges(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_SESSION_CHECKOUT_READ") {
		return
	}
	// Reads log from their own goroutines, so the buffer has a lock.
	var (
		logMu  sync.Mutex
		output bytes.Buffer
	)
	logged := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return output.String()
	}
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		logMu.Lock()
		defer logMu.Unlock()
		return output.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(original)

	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	session := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &session))
	// The stand-in answers each read with the answer the step queued for it:
	// a failure naming "a" or "b", or a success.
	var (
		mu      sync.Mutex
		answers = map[string]string{}
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		answer, ok := answers[r.URL.Path]
		delete(answers, r.URL.Path)
		mu.Unlock()
		switch {
		case !ok:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		case answer != "ok":
			http.Error(w, "failure "+answer, http.StatusConflict)
		default:
			var body any = core.SessionGitStatus{Checkout: "/work", Branch: "main"}
			if strings.HasSuffix(r.URL.Path, "/working-context") {
				body = client.SessionWorkingContext{Cwd: "/work", Branch: "main"}
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(body); err != nil {
				t.Error(err)
			}
		}
	}))
	t.Cleanup(api.Close)
	serveMetadataControl(t, api.Listener)

	updates := async.NewUnbounded[dashboardIoUpdate]()
	c := dashboardContext{dashboard: actionsPopulatedDashboard(), dashboardIoTx: updates, gitProbesInFlight: map[string]struct{}{}}
	c.dashboard.BeginGo(tui.GoMode{}, true, nil)
	// The dashboard's own copy of the sessions, which a snapshot replaces.
	c.controller.State = core.NewStateState()
	for _, id := range []string{"session-1", "session-2"} {
		c.controller.State.Sessions.Insert(id, restLiveSession(id, "2026-08-14T00:00:00Z"))
	}
	// read runs one read of session's checkout as the dashboard's tick
	// does, with the daemon giving answer, and applies the read's update.
	// start runs one read of session's checkout as the dashboard's tick
	// does, with the daemon giving answer, and returns the read's update.
	start := func(operation, session, answer string) dashboardIoUpdate {
		t.Helper()
		path := "/api/v1/sessions/" + session + "/git-status"
		if operation == "context" {
			path = "/api/v1/sessions/" + session + "/working-context"
		}
		mu.Lock()
		answers[path] = answer
		mu.Unlock()
		if operation == "context" {
			c.dashboard.SelectActiveSession(session)
			c.goContextRefresh = nil
			c.refreshGoContext()
		} else {
			c.spawnGitProbe(session)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		update, ok := updates.Recv(ctx)
		if !ok {
			t.Fatalf("the %s read of %s did not answer: %s", operation, session, logged())
		}
		return update
	}
	read := func(operation, session, answer string) {
		t.Helper()
		c.applyDashboardIoUpdate(start(operation, session, answer))
	}
	// recorded is the reads of session that hold a failure.
	recorded := func(session string) []string {
		var reads []string
		for read := range c.sessionReadFailures {
			if read.sessionID == session {
				reads = append(reads, read.operation)
			}
		}
		slices.Sort(reads)
		return reads
	}

	read("git", "session-1", "a")
	read("git", "session-1", "a")
	read("git", "session-2", "a")
	read("context", "session-1", "a")
	read("git", "session-1", "b")
	read("git", "session-1", "a")
	read("context", "session-1", "a")
	read("git", "session-1", "ok")
	read("git", "session-1", "a")
	read("git", "session-2", "a")
	read("context", "session-2", "a")
	read("context", "session-1", "b")
	read("context", "session-1", "a")
	read("context", "session-1", "ok")
	read("context", "session-1", "a")
	read("context", "session-2", "a")

	// A snapshot without session-2 forgets its failures. Reads of it that
	// were already running answer after that: they were logged against the
	// failures they started with, and leave nothing behind, since no read of
	// it follows.
	lateGit := start("git", "session-2", "a")
	lateContext := start("context", "session-2", "a")
	if got := recorded("session-2"); len(got) != 2 {
		t.Fatalf("session-2 holds failures of %v, want both reads", got)
	}
	remaining := core.NewStateState().Sessions
	remaining.Insert("session-1", restLiveSession("session-1", "2026-08-14T00:00:00Z"))
	c.applyRuntimeRecords(remaining, c.runtimeSessions, c.controller.State.Subagents, c.controller.State.EnvironmentOwners,
		c.controller.State.LaunchPreferences(), c.controller.State.ContainerSizes)
	if got := recorded("session-2"); len(got) != 0 {
		t.Fatalf("removed session-2 still holds failures of %v", got)
	}
	c.applyDashboardIoUpdate(lateGit)
	c.applyDashboardIoUpdate(lateContext)
	if got := recorded("session-2"); len(got) != 0 {
		t.Fatalf("late answers for removed session-2 left failures of %v", got)
	}
	if got, want := recorded("session-1"), []string{gitStatusLabel, goContextLabel}; !slices.Equal(got, want) {
		t.Fatalf("session-1 holds failures of %v, want %v", got, want)
	}
	// The dashboard stops before it takes the answers of these reads.
	start("git", "session-1", "b")
	start("context", "session-1", "b")

	// Each logged line, shortened to its level, session, read and failure.
	var got []string
	log := logged()
	for line := range strings.Lines(log) {
		operation := "git"
		switch {
		case strings.Contains(line, `operation="reading session working context"`):
			operation = "context"
		case !strings.Contains(line, `operation="reading session git status"`):
			continue
		}
		level, _, _ := strings.Cut(strings.TrimPrefix(line[strings.Index(line, "level="):], "level="), " ")
		session := "none"
		if _, rest, ok := strings.Cut(line, "session_id="); ok {
			session, _, _ = strings.Cut(rest, " ")
		}
		failure := "?"
		for _, name := range []string{"a", "b"} {
			if strings.Contains(line, "failure "+name) {
				failure = name
			}
		}
		got = append(got, fmt.Sprintf("%s %s %s %s", level, session, operation, failure))
	}
	want := []string{
		"WARN session-1 git a",
		"DEBUG session-1 git a",
		"WARN session-2 git a",
		"WARN session-1 context a",
		"WARN session-1 git b",
		"WARN session-1 git a",
		"DEBUG session-1 context a",
		"WARN session-1 git a",
		"DEBUG session-2 git a",
		"WARN session-2 context a",
		"WARN session-1 context b",
		"WARN session-1 context a",
		"WARN session-1 context a",
		"DEBUG session-2 context a",
		"DEBUG session-2 git a",
		"DEBUG session-2 context a",
		"WARN session-1 git b",
		"WARN session-1 context b",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("logged\n%s\nwant\n%s\nlog:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), log)
	}
}

// A failed dashboard read is logged in one place, either by the job that ran
// it or by the dashboard when it takes the answer, never by both. A check the
// person has moved on from is logged by its job alone, and a cancelled one is
// a DEBUG. Project source resolution runs again on each lifecycle change while
// a session stays unresolved, so it follows the checkout reads' rule: a repeat
// of the failure before it is a DEBUG, and a success or a cleared record makes
// the next failure warn again. Its job logs the failure before the answer is
// sent, so an answer that a stopped dashboard never takes is not lost.
func TestADashboardOneShotReadFailureIsLoggedOnce(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_DASHBOARD_ONE_SHOT") {
		return
	}
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	const id = "session-1"
	session := store.CheckpointTestSession(id)
	check(t, store.SaveSessionTo(store.DatabasePath(), &session))
	tracker, _ := client.NewCriticalOperationTracker()
	var succeed, cancelMount atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cancelMount.Load() {
			// Read the POST body so the server can observe the client disconnect.
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			tracker.CancelAll()
			select {
			case <-r.Context().Done():
			case <-t.Context().Done():
			}
			return
		}
		if succeed.Load() {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(core.ProjectSourceIdentity{Key: "repo", Short: "repo", Full: "repo"}); err != nil {
				t.Error(err)
			}
			return
		}
		http.Error(w, "test read failed", http.StatusConflict)
	}))
	t.Cleanup(api.Close)
	serveMetadataControl(t, api.Listener)
	updates := async.NewUnbounded[dashboardIoUpdate]()

	c := dashboardContext{
		dashboardIoTx:          updates,
		criticalOperations:     tracker,
		summaryReads:           newSummaryReads(),
		projectSourcesInFlight: map[string]struct{}{},
	}
	c.controller.State = core.NewStateState()
	live := restLiveSession(id, "2026-08-14T00:00:00Z")
	path := t.TempDir()
	live.ProjectDirectory = &path
	c.controller.State.Sessions.Insert(id, live)
	c.controller.State.EnvironmentOwners.Insert(id, id)
	c.dashboard = tui.NewDashboardState(core.DefaultConfig(), c.controller.State, nil)

	var mu sync.Mutex
	var output bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return output.Write(p)
	}), &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(original)
	// Take each answer through the event loop before starting the next job.
	apply := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		update, ok := updates.Recv(ctx)
		if !ok {
			t.Fatal("dashboard read did not answer")
		}
		c.applyDashboardIoUpdate(update)
	}
	c.summaryReads.reconcile(map[string]uint64{id: 0}, nil, updates)
	apply()
	spawnProfileLoginStatuses(1, updates)
	apply()
	// Outside a launch wizard both preflight answers are stale.
	mount := tui.DashboardActionValidateSessionMounts{TargetTemplateID: "podman"}
	check(t, applyDashboardAction(t.Context(), &c, mount))
	apply()
	// machineRequest translates cancellation to core.ErrOperationCancelled.
	cancelMount.Store(true)
	check(t, applyDashboardAction(t.Context(), &c, mount))
	apply()
	cancelMount.Store(false)
	check(t, startResumeRepositoryPreflight(&c, tui.DashboardActionResumeSession{SessionID: id}))
	apply()

	c.resolveProjectSources()
	apply()
	c.resolveProjectSources()
	apply()
	succeed.Store(true)
	c.resolveProjectSources()
	apply()
	// A fresh dashboard has no resolved source. Keep the failure history.
	c.dashboard = tui.NewDashboardState(core.DefaultConfig(), c.controller.State, nil)
	succeed.Store(false)
	c.resolveProjectSources()
	apply()
	c.clearSessionReadFailures(id)
	c.resolveProjectSources()
	apply()
	want := []string{
		"WARN session-1 load stored session summary",
		"WARN reading profile sign-in status",
		"WARN validating session directories",
		"DEBUG validating session directories",
		"WARN checking checkpoint repositories",
		"WARN session-1 resolving project source",
		"DEBUG session-1 resolving project source",
		"WARN session-1 resolving project source",
		"WARN session-1 resolving project source",
	}
	// cli/browser uses PATH here. Windows uses ShellExecute directly.
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		t.Setenv("PATH", t.TempDir())
		t.Setenv("SSH_TTY", "test")
		c.terminal = &terminalGuard{console: stubBatchConsole{}}
		spawnOpenBrowser("https://example.invalid", "open the account verification page", copiedVerificationLinkNotice(), updates)
		apply()
		want = append(want, "WARN open the account verification page")
	}
	// A dashboard that has stopped never takes these answers, so project
	// source resolution logs in its job, against the failure the dashboard
	// passed it, before the answer is sent: nothing here applies them.
	previous := c.sessionReadFailures[sessionRead{operation: projectSourceLabel, sessionID: id}]
	check(t, spawnProjectSourceResolution(id, previous, updates).join(t.Context()))
	check(t, spawnProjectSourceResolution(id, "", updates).join(t.Context()))
	want = append(want, "DEBUG session-1 resolving project source", "WARN session-1 resolving project source")
	mu.Lock()
	defer mu.Unlock()
	var got []string
	for line := range strings.Lines(output.String()) {
		var record struct {
			Level, Msg, Operation, Error string
			Session                      string `json:"session_id"`
		}
		check(t, json.Unmarshal([]byte(line), &record))
		if record.Error == "" {
			continue
		}
		label := record.Operation
		if label == "" {
			label = record.Msg
		}
		if record.Session != "" {
			label = record.Session + " " + label
		}
		got = append(got, record.Level+" "+label)
	}
	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

type clipboardConsole struct {
	stubBatchConsole
	output bytes.Buffer
}

func (c *clipboardConsole) Writer() io.Writer { return &c.output }

func TestDecisionImageLinkOverSSH(t *testing.T) {
	t.Setenv("SSH_TTY", "test")
	console := &clipboardConsole{}
	c := dashboardContext{dashboard: populatedDashboard(), terminal: &terminalGuard{console: console}}
	link := "https://host.ts.net/#priority/decision:dec_1/a/fit"
	c.openOrCopy(link, "open image", "copied", "opening")
	if got := console.output.String(); got != "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(link))+"\x1b\\" {
		t.Fatalf("clipboard output %q", got)
	}
}
