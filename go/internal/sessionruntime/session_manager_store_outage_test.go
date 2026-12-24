//go:build unix

package sessionruntime

import (
	"bytes"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type smLockedLog struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *smLockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *smLockedLog) count(level, message string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	found := 0
	for _, line := range strings.Split(l.text.String(), "\n") {
		if strings.Contains(line, "level="+level+" ") && strings.Contains(line, message) {
			found++
		}
	}
	return found
}

// smRefuseInserts makes every insert into one store table fail, while reads
// still work, until the returned function is called.
func smRefuseInserts(t *testing.T, table string) (repair func()) {
	t.Helper()
	run := func(statement string) {
		t.Helper()
		database, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		if _, err := database.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	run("CREATE TRIGGER refuse_inserts BEFORE INSERT ON " + table + " BEGIN INSERT INTO missing_table VALUES (1); END")
	return func() {
		t.Helper()
		run("DROP TRIGGER refuse_inserts")
	}
}

func TestAStoreOutageIsNotAnUnreachableWorker(t *testing.T) {
	const child = "MJ_TEST_STORE_OUTAGE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestAStoreOutageIsNotAnUnreachableWorker")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	smRemoveTempDirsAfterRelayProxies(t)
	logs := &smLockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	defer func() {
		if t.Failed() {
			t.Log(logs.text.String())
		}
	}()
	target := LeasedRelayTarget(root)
	target.WorkerRecovery = &sessiontypes.WorkerRecoveryPlan{}

	waitFor := func(t *testing.T, actor *smActorChannels, what string, done func(client.ManagedSessionView) bool) client.ManagedSessionView {
		t.Helper()
		var view client.ManagedSessionView
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if view = actor.view.Borrow(); done(view) {
				return view
			}
		}
		t.Fatalf("no %s; view connected=%v error=%+v", what, view.Connected, view.Error)
		return view
	}
	live := func(view client.ManagedSessionView) bool {
		return view.Connected && view.Error == nil && view.Snapshot != nil
	}
	failed := func(view client.ManagedSessionView) bool { return view.Error != nil }

	for _, table := range []string{"worker_restart_intents", "materialized_sessions"} {
		t.Run("attached "+table, func(t *testing.T) {
			actor := smStartActorWithReconnect(t, target, 20*time.Millisecond)
			var notified atomic.Int32
			actor.sender.SessionUnreachable.Set(func(string) { notified.Add(1) })
			before := waitFor(t, actor, "live view", live)
			warned := logs.count("WARN", "store fails")
			repair := smBreakTable(t, table)
			repair = sync.OnceFunc(repair)
			defer repair()
			view := waitFor(t, actor, "failure", failed)
			if view.Error.Kind != "store_failed" || !view.Connected || view.ConnectionGeneration != before.ConnectionGeneration {
				t.Errorf("view = kind %s connected %v generation %d (was %d): %s", view.Error.Kind, view.Connected, view.ConnectionGeneration, before.ConnectionGeneration, view.Error.Message)
			}
			time.Sleep(500 * time.Millisecond)
			if n := logs.count("WARN", "worker is unreachable"); n != 0 {
				t.Errorf("%d warnings that the worker is unreachable", n)
			}
			if n := logs.count("WARN", "store fails") - warned; n != 1 {
				t.Errorf("%d warnings about the store, want 1", n)
			}
			if notified.Load() != 0 {
				t.Error("the session was reported as unreachable to the host owner")
			}
			// Commands leave the connection alone as well.
			reply, answer := async.NewOneshot[error]()
			if err := actor.commands.Send(t.Context(), ActorCommandSync{Reply: reply}); err != nil {
				t.Fatal(err)
			}
			if err, _ := answer.Recv(t.Context()); !store.IsLocalFailure(err) {
				t.Errorf("sync = %v, want the store's failure", err)
			}
			repair()
			after := waitFor(t, actor, "live view after the repair", live)
			if after.ConnectionGeneration != before.ConnectionGeneration {
				t.Error("the worker was reconnected")
			}
		})
	}
	t.Run("events that cannot be saved", func(t *testing.T) {
		actor := smStartActorWithReconnect(t, target, 20*time.Millisecond)
		before := waitFor(t, actor, "live view", live)
		repair := sync.OnceFunc(smRefuseInserts(t, "materialized_transcript_items"))
		defer repair()
		reply, answer := async.NewOneshot[SubmitReply]()
		if err := actor.commands.Send(t.Context(), ActorCommandSubmit{QueuedAt: time.Now(), CommandID: "unsaved-prompt", Command: smPrompt("unsaved"), Reply: reply}); err != nil {
			t.Fatal(err)
		}
		ordinal, err := PendingRelaySubmit{Response: answer}.Wait(t.Context())
		if err != nil {
			t.Fatalf("the worker did not take the prompt: %v", err)
		}
		if view := waitFor(t, actor, "failure", failed); view.Error.Kind != "store_failed" || !view.Connected {
			t.Errorf("view = %s connected %v: %s", view.Error.Kind, view.Connected, view.Error.Message)
		}
		repair()
		after := waitFor(t, actor, "saved prompt", func(view client.ManagedSessionView) bool {
			return live(view) && view.Snapshot.Materialized.AppliedEventOrdinal >= ordinal
		})
		if after.ConnectionGeneration != before.ConnectionGeneration {
			t.Error("the worker was reconnected")
		}
	})
	// The prompt above keeps the worker at work, so without an outage every
	// command brings the next sync to within 150 ms.
	t.Run("commands during the backoff", func(t *testing.T) {
		actor := smStartActorWithReconnect(t, target, time.Hour)
		waitFor(t, actor, "live view", live)
		const failure = "session sync could not use the daemon's store"
		failures := logs.count("DEBUG", failure)
		repair := sync.OnceFunc(smBreakTable(t, "worker_restart_intents"))
		defer repair()
		for end := time.Now().Add(15 * time.Second); logs.count("DEBUG", failure) == failures; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("no sync failed")
			}
		}
		for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			reply, answer := async.NewOneshot[error]()
			if err := actor.commands.Send(t.Context(), ActorCommandSync{Reply: reply}); err != nil {
				t.Fatal(err)
			}
			if err, _ := answer.Recv(t.Context()); !store.IsLocalFailure(err) {
				t.Fatalf("sync = %v, want the store's failure", err)
			}
		}
		if n := logs.count("DEBUG", failure) - failures; n != 1 {
			t.Errorf("the actor synced %d times by itself, want 1 until the backoff ends", n)
		}
	})
	t.Run("not attached yet", func(t *testing.T) {
		repair := sync.OnceFunc(smBreakTable(t, "worker_restart_intents"))
		defer repair()
		actor := smStartActorWithReconnect(t, target, 20*time.Millisecond)
		view := waitFor(t, actor, "failure", failed)
		if view.Error.Kind != "store_failed" || view.Connected {
			t.Errorf("view = %s connected %v", view.Error.Kind, view.Connected)
		}
		repair()
		waitFor(t, actor, "live view after the repair", live)
	})
	t.Run("lost worker", func(t *testing.T) {
		gone := target
		gone.WorkerRecovery = nil
		gone.Spec.Program, gone.Spec.Args = "sh", []string{"-c", "exit 1"}
		actor := smStartActorWithReconnect(t, gone, 20*time.Millisecond)
		if view := waitFor(t, actor, "failure", failed); view.Error.Kind != "unreachable" {
			t.Errorf("view = %s, want unreachable", view.Error.Kind)
		}
	})
}
