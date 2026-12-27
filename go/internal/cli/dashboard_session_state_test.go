package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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
// session, by the dashboard that keeps the session's previous failure of
// that read: at WARN when it differs from the read before it, and at DEBUG
// when it repeats it. A success makes the next failure warn again. Each
// session and each of the two reads keep their own previous failure.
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
	// were already running answer after that: they are logged, as new
	// failures, and leave nothing behind, since no read of it follows.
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
		"WARN session-2 git a",
		"WARN session-2 context a",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("logged\n%s\nwant\n%s\nlog:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), log)
	}
}
