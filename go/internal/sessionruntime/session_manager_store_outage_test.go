//go:build unix

package sessionruntime

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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

// smRefuseWrites makes every statement of one kind (INSERT, UPDATE) on one
// store table fail, while reads still work, until the returned function is
// called.
func smRefuseWrites(t *testing.T, statement, table string) (repair func()) {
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
	run("CREATE TRIGGER refuse_writes BEFORE " + statement + " ON " + table + " BEGIN INSERT INTO missing_table VALUES (1); END")
	return func() {
		t.Helper()
		run("DROP TRIGGER refuse_writes")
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
			if view.Error.Kind != "store_failed" || view.Connected || view.Snapshot == nil {
				t.Errorf("view = kind %s connected %v snapshot %v: %s", view.Error.Kind, view.Connected, view.Snapshot != nil, view.Error.Message)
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
		repair := sync.OnceFunc(smRefuseWrites(t, "INSERT", "materialized_transcript_items"))
		defer repair()
		reply, answer := async.NewOneshot[SubmitReply]()
		if err := actor.commands.Send(t.Context(), ActorCommandSubmit{QueuedAt: time.Now(), CommandID: "unsaved-prompt", Command: smPrompt("unsaved"), Reply: reply}); err != nil {
			t.Fatal(err)
		}
		ordinal, err := PendingRelaySubmit{Response: answer}.Wait(t.Context())
		if err != nil {
			t.Fatalf("the worker did not take the prompt: %v", err)
		}
		if view := waitFor(t, actor, "failure", failed); view.Error.Kind != "store_failed" || view.Connected {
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

// Every command and event that can publish a view runs here during an outage,
// each on its own, so a view that was wrong for a moment cannot be missed.
func TestNoViewIsHealthyDuringAStoreOutage(t *testing.T) {
	const child = "MJ_TEST_STORE_OUTAGE_VIEWS"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestNoViewIsHealthyDuringAStoreOutage")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	logs := &smLockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)
	relayRoot := smRelayRoot(t)
	actor, views := smActorWithoutLoop(t.Context(), t, relayRoot)
	const answered = 30 * time.Second
	_, actor.workerRecovery = async.NewWatch(&sessiontypes.WorkerRecoveryPlan{})

	// breakSync stops every complete sync, which reads this table for a worker
	// that can be restarted. A submission's own catch-up still works.
	breakSync := func(t *testing.T) (repair func()) {
		t.Helper()
		repair = sync.OnceFunc(smBreakTable(t, "worker_restart_intents"))
		t.Cleanup(repair)
		return repair
	}
	syncNow := func() error {
		reply, response := async.NewOneshot[error]()
		actor.handleCommand(ActorCommandSync{Reply: reply})
		return smMustRecv(t, response, answered, "the sync was answered")
	}
	// The stand-in worker refuses the request itself.
	stopTask := func() error {
		reply, response := async.NewOneshot[error]()
		actor.handleCommand(ActorCommandStopBackgroundTask{BackgroundTaskID: "task", Reply: reply})
		return smMustRecv(t, response, answered, "the operation was answered")
	}
	lease := func() error {
		reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
		actor.handleCommand(ActorCommandLease{Returns: actor.releases, Admission: store.RelayAdmission(core.LeasedRelaySession), Reply: reply, Mode: LeaseModeNormal{}})
		return smMustRecv(t, response, answered, "the lease request was answered").Err
	}
	submit := func(t *testing.T, text string) uint64 {
		t.Helper()
		reply, response := async.NewOneshot[SubmitReply]()
		actor.handleCommand(ActorCommandSubmit{QueuedAt: time.Now(), CommandID: smNewCommandID(t, "prompt"), Command: smPrompt(text), Reply: reply})
		answer := smMustRecv(t, response, answered, "the submission was answered")
		if answer.Failure != nil {
			t.Fatalf("submission = %+v", answer.Failure)
		}
		return answer.Ordinal
	}
	deliverMail := func(event core.MailboxEvent) SubmitReply {
		reply, response := async.NewOneshot[SubmitReply]()
		actor.handleCommand(ActorCommandSubmit{QueuedAt: time.Now(), CommandID: store.MailboxCommandID(event.Key), Command: core.RelayCommandDeliverMailboxEvent{Event: event}, Reply: reply})
		return smMustRecv(t, response, answered, "the mail was answered")
	}
	installContext := func() error {
		reply, response := async.NewOneshot[error]()
		actor.handleCommand(ActorCommandInstallPromptContext{Text: "context", Reply: reply})
		return smMustRecv(t, response, answered, "the context was answered")
	}
	requireOutage := func(t *testing.T, after string) {
		t.Helper()
		view := views.Borrow()
		if view.Connected || view.Snapshot == nil || view.Error == nil || view.Error.Kind != "store_failed" {
			t.Fatalf("after %s: view connected %v error %+v, want the store's failure", after, view.Connected, view.Error)
		}
		if actor.connection == nil {
			t.Fatalf("after %s: the worker's connection was dropped", after)
		}
	}
	requireLive := func(t *testing.T, after string) client.ManagedSessionView {
		t.Helper()
		view := views.Borrow()
		if !view.Connected || view.Snapshot == nil || view.Error != nil {
			t.Fatalf("after %s: view connected %v error %+v, want a live view", after, view.Connected, view.Error)
		}
		return view
	}
	reports := func() [2]int {
		return [2]int{logs.count("WARN", "the daemon's store fails"), logs.count("INFO", "the daemon's store works again")}
	}
	requireReports := func(t *testing.T, before [2]int, failed, recovered int) {
		t.Helper()
		if now := reports(); now[0]-before[0] != failed || now[1]-before[1] != recovered {
			t.Fatalf("%d warnings and %d recoveries, want %d and %d", now[0]-before[0], now[1]-before[1], failed, recovered)
		}
	}
	requireLocal := func(t *testing.T, what string, err error) {
		t.Helper()
		if !store.IsLocalFailure(err) {
			t.Fatalf("%s = %v, want the store's failure", what, err)
		}
	}

	// These submissions sync before they send anything, and no tick follows.
	t.Run("mail", func(t *testing.T) {
		logged := reports()
		event := smMailboxEvent(t, "mail-during-outage", "mail")
		repair := breakSync(t)
		for range 2 {
			if answer := deliverMail(event); answer.Failure == nil || !answer.Failure.localStore || answer.Failure.Failure.Unconfirmed {
				t.Fatalf("answer = %+v, want the store's failure before anything was sent", answer)
			}
			requireOutage(t, "mail")
		}
		requireReports(t, logged, 1, 0)
		repair()
		if answer := deliverMail(event); answer.Failure != nil {
			t.Fatalf("mail after the outage = %+v", answer.Failure)
		}
		requireLive(t, "delivered mail")
		requireReports(t, logged, 1, 1)
	})
	t.Run("context without a connection", func(t *testing.T) {
		logged := reports()
		repair := breakSync(t)
		actor.dropConnection()
		if err := installContext(); err == nil {
			t.Fatal("the context was installed without a sync")
		}
		if view := views.Borrow(); view.Connected || view.Error == nil || view.Error.Kind != "store_failed" {
			t.Fatalf("view connected %v error %+v, want the store's failure", view.Connected, view.Error)
		}
		repair()
		if err := installContext(); err != nil {
			t.Fatal(err)
		}
		requireLive(t, "installed context")
		requireReports(t, logged, 1, 1)
	})
	// A submission's check is not a sync, and a complete sync does not read
	// what it reads. The view stays as current as it was, however often it
	// fails.
	t.Run("submission check", func(t *testing.T) {
		logged := reports()
		repair := sync.OnceFunc(smBreakTable(t, "subagent_sessions"))
		defer repair()
		for range 2 {
			reply, response := async.NewOneshot[SubmitReply]()
			actor.handleCommand(ActorCommandSubmit{QueuedAt: time.Now(), CommandID: "unchecked", Command: smPrompt("unchecked"), Reply: reply})
			if answer := smMustRecv(t, response, answered, "the submission was answered"); answer.Failure == nil || !answer.Failure.localStore {
				t.Fatalf("answer = %+v, want the store's failure", answer)
			}
			requireLive(t, "a failed check")
			actor.handle(evTick{})
			requireLive(t, "a tick")
		}
		requireReports(t, logged, 0, 0)
	})
	t.Run("one outage", func(t *testing.T) {
		before, logged := requireLive(t, "the first tick"), reports()
		repair := breakSync(t)
		requireLocal(t, "sync", syncNow())
		requireOutage(t, "a failed sync")
		actor.handle(evPolicy{})
		requireOutage(t, "a policy change")
		if err := installContext(); err != nil {
			t.Fatal(err)
		}
		requireOutage(t, "installing context")
		ordinal := submit(t, "during the outage")
		requireOutage(t, "a submission")
		if applied := actor.connection.Materialized.AppliedEventOrdinal; applied < ordinal {
			t.Fatalf("applied %d, want the catch-up to reach %d", applied, ordinal)
		}
		requireLocal(t, "stopping a task", stopTask())
		requireOutage(t, "a relay operation")
		requireLocal(t, "lease", lease())
		requireOutage(t, "a lease request")
		actor.handle(evTick{})
		requireOutage(t, "a tick")
		requireReports(t, logged, 1, 0)
		repair()
		if err := syncNow(); err != nil {
			t.Fatal(err)
		}
		after := requireLive(t, "a complete sync")
		if after.ConnectionGeneration != before.ConnectionGeneration {
			t.Error("the worker was reconnected")
		}
		// The submission caught up by itself, so this sync had nothing new.
		if applied := after.Snapshot.Materialized.AppliedEventOrdinal; applied < ordinal {
			t.Errorf("the view ends at %d, before the submission at %d", applied, ordinal)
		}
		requireReports(t, logged, 1, 1)
	})
	for _, first := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"tick", func(*testing.T) { actor.handle(evTick{}) }},
		{"relay operation", func(t *testing.T) { requireLocal(t, "stopping a task", stopTask()) }},
		{"lease request", func(t *testing.T) { requireLocal(t, "lease", lease()) }},
		{"unverified lease request", func(t *testing.T) {
			reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
			actor.handleCommand(ActorCommandLease{Returns: actor.releases, Admission: store.RelayAdmission(core.LeasedRelaySession), Reply: reply, Mode: LeaseModeIdleReplacementUnverified{Harness: core.HarnessKindCodex, Replacement: core.WorkerReplacementAutomaticUpgrade}})
			requireLocal(t, "unverified lease", smMustRecv(t, response, answered, "the lease request was answered").Err)
		}},
	} {
		t.Run("begins and ends without a sync command: "+first.name, func(t *testing.T) {
			logged := reports()
			repair := breakSync(t)
			first.run(t)
			requireOutage(t, first.name)
			repair()
			actor.handle(evTick{})
			requireLive(t, "a complete tick")
			requireReports(t, logged, 1, 1)
		})
	}
	t.Run("submission that cannot be saved", func(t *testing.T) {
		logged := reports()
		repair := sync.OnceFunc(smRefuseWrites(t, "UPDATE", "materialized_sessions"))
		defer repair()
		ordinal := submit(t, "unsaved")
		requireOutage(t, "a failed catch-up")
		repair()
		actor.handle(evTick{})
		if applied := requireLive(t, "a complete tick").Snapshot.Materialized.AppliedEventOrdinal; applied < ordinal {
			t.Errorf("the view ends at %d, before the submission at %d", applied, ordinal)
		}
		requireReports(t, logged, 1, 1)
	})
	// A lost connection says nothing about the store.
	t.Run("connection lost during the outage", func(t *testing.T) {
		before, logged := requireLive(t, "the last outage"), reports()
		repair := breakSync(t)
		requireLocal(t, "sync", syncNow())
		repair()
		actor.connection.Client.Close()
		actor.handle(evTick{})
		if actor.connection != nil {
			t.Fatal("the lost connection was kept")
		}
		if views.Borrow().Connected {
			t.Fatal("the view is connected without a connection")
		}
		requireReports(t, logged, 1, 0)
		repair = breakSync(t)
		requireLocal(t, "sync", syncNow())
		requireReports(t, logged, 1, 0)
		repair()
		actor.handle(evTick{})
		if after := requireLive(t, "a new connection"); after.ConnectionGeneration == before.ConnectionGeneration {
			t.Error("the lost connection's generation was kept")
		}
		requireReports(t, logged, 1, 1)
	})

	// A lessee advances the borrowed connection while the daemon's store fails.
	// Only a complete sync, which also reads the worker's restart, shows that
	// the store works, so returning the lease must not publish the connection
	// as current.
	t.Run("returned lease during a store failure", func(t *testing.T) {
		before, logged := requireLive(t, "the last subtest"), reports()
		reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
		actor.handleCommand(ActorCommandLease{Returns: actor.releases, Admission: store.RelayAdmission(core.LeasedRelaySession), Reply: reply, Mode: LeaseModeNormal{}})
		held := smMustRecv(t, response, answered, "the lease request was answered")
		if held.Err != nil {
			t.Fatal(held.Err)
		}
		lease := held.Value
		generation := lease.ConnectionMut().ConnectionGeneration()
		repair := breakSync(t)
		ordinal, err := lease.ConnectionMut().Submit(t.Context(), smNewCommandID(t, "prompt"), smPrompt("lessee"))
		if err != nil {
			t.Fatalf("the lessee's own sync does not read the worker's restart: %v", err)
		}
		lease.Release()
		returned, ok, _ := actor.releases.TryRecv()
		if !ok {
			t.Fatal("the lease was not returned")
		}
		actor.handle(evReturned{returned: &returned})
		if view := views.Borrow(); view.Connected && view.Error == nil && view.Snapshot.Materialized.AppliedEventOrdinal >= ordinal {
			t.Errorf("after the return: view connected at %d without an error, before %d, while every complete sync fails", view.Snapshot.Materialized.AppliedEventOrdinal, before.Snapshot.Materialized.AppliedEventOrdinal)
		}
		actor.handle(evTick{})
		requireOutage(t, "a tick after the return")
		requireReports(t, logged, 1, 0)
		repair()
		actor.handle(evTick{})
		after := requireLive(t, "a complete tick")
		if after.ConnectionGeneration != generation || after.Snapshot.Materialized.AppliedEventOrdinal < ordinal {
			t.Errorf("view at generation %d, ordinal %d, want generation %d and at least %d", after.ConnectionGeneration, after.Snapshot.Materialized.AppliedEventOrdinal, generation, ordinal)
		}
		requireReports(t, logged, 1, 1)
	})
	// An owed repair of the worker's sub-agent admission after a Move runs
	// inside the complete sync, so a failure of the daemon's own store keeps the
	// connection, shows as an outage, and is retried by the tick alone.
	admission := func(t *testing.T) (open bool, calls int) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(relayRoot, "subagent-admission.json")); err != nil {
			return false, 0
		}
		return smAdmissionState(t, relayRoot)
	}
	for _, repairing := range []struct {
		name string
		run  func(t *testing.T, breakStore func())
	}{
		{"gate reopened", func(_ *testing.T, breakStore func()) {
			// The Move's gate hold deferred the repair; the gate reopens.
			busy := core.RefusalCauseSessionHeld
			actor.repairWaiting = &busy
			breakStore()
			actor.handle(evRepairGate{ready: true})
		}},
		{"returned lease", func(t *testing.T, breakStore func()) {
			reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
			actor.handleCommand(ActorCommandLease{Returns: actor.releases, Admission: store.RelayAdmission(core.LeasedRelaySession), Reply: reply, Mode: LeaseModeNormal{}})
			held := smMustRecv(t, response, answered, "the lease request was answered")
			if held.Err != nil {
				t.Fatal(held.Err)
			}
			// The Move's gate hold deferred the repair, so the return retries it.
			busy := core.RefusalCauseSessionHeld
			actor.repairWaiting = &busy
			breakStore()
			held.Value.Release()
			returned, ok, _ := actor.releases.TryRecv()
			if !ok {
				t.Fatal("the lease was not returned")
			}
			actor.handle(evReturned{returned: &returned})
		}},
	} {
		t.Run("repair after a Move: "+repairing.name, func(t *testing.T) {
			before, logged := requireLive(t, "the last subtest"), reports()
			_, calls := admission(t)
			var repair func()
			repairing.run(t, func() { repair = sync.OnceFunc(smBreakTable(t, "subagent_sessions")) })
			defer repair()
			if actor.connection == nil || actor.connection.ConnectionGeneration() != before.ConnectionGeneration {
				t.Errorf("after the repair: the worker's healthy connection was dropped")
			}
			view := views.Borrow()
			if view.Connected || view.Error == nil || view.Error.Kind != "store_failed" {
				t.Fatalf("after the repair: view connected %v error %+v, want the store's failure", view.Connected, view.Error)
			}
			// Only the tick retries, on the outage's backoff, and the repair
			// stays owed.
			for range 3 {
				if actor.repairWakeArmed() {
					t.Fatal("the gate wakes the actor during an outage")
				}
				actor.handle(evTick{})
				requireOutage(t, "a tick that fails to repair")
				if actor.repairWaiting == nil {
					t.Fatal("the repair was forgotten while it failed")
				}
			}
			requireReports(t, logged, 1, 0)
			if _, now := admission(t); now != calls {
				t.Fatalf("the worker's admission was set %d times, want the %d before", now, calls)
			}
			repair()
			actor.handle(evTick{})
			after := requireLive(t, "a complete tick")
			if after.ConnectionGeneration != before.ConnectionGeneration {
				t.Error("the worker was reconnected")
			}
			if actor.repairWaiting != nil {
				t.Error("the repair is still owed after it ran")
			}
			if open, now := admission(t); !open || now != calls+1 {
				t.Errorf("admission open %v after %d calls, want open after %d", open, now, calls+1)
			}
			requireReports(t, logged, 1, 1)
		})
	}
}

// A suspend syncs again after it reserves the worker. When the store ends that
// sync, the suspend gives its connection up, as after any other failure.
func TestAStoreOutageThatEndsASuspendIsShownAtOnce(t *testing.T) {
	const child = "MJ_TEST_STORE_OUTAGE_SUSPEND"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestAStoreOutageThatEndsASuspendIsShownAtOnce")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smRegisterLatchSession(t)
	current := core.RelayProtocolVersion
	actor := smStartActor(t, smLatchTarget(t, t.TempDir(), &current))
	live := func() bool {
		view := actor.view.Borrow()
		return view.Connected && view.Error == nil && view.Snapshot != nil
	}
	smEventually(t, 30*time.Second, "a live view", live)
	handle := &ManagedSessionHandle{SessionID: core.LatchRelaySession, Commands: actor.commands, Releases: actor.releases, View: actor.view}
	admission := smEnterSuspend(t)
	defer admission.Release()
	repair := sync.OnceFunc(smRefuseWrites(t, "UPDATE", "materialized_sessions"))
	defer repair()
	if _, err := handle.LeaseConnectionForIdleSuspend(t.Context(), admission, "barrier-command"); !store.IsLocalFailure(err) {
		t.Fatalf("suspend = %v, want the store's failure", err)
	}
	if view := actor.view.Borrow(); view.Connected || view.Error == nil || view.Error.Kind != "store_failed" {
		t.Fatalf("view connected %v error %+v, want the store's failure", view.Connected, view.Error)
	}
	repair()
	smEventually(t, 30*time.Second, "a live view after the repair", live)
}

// A wakeup that frees a held-back worker recovery (the owner of a refused
// recovery leaves, the disk has room again, a new recovery plan) brings the
// next sync forward, except while the store's outage owns it: a sync then would
// only find the store failing again. The wakeup still clears what held the
// recovery back, so the first sync after the outage recovers at once.
func TestRecoveryWakeupsKeepTheStoreOutageBackoff(t *testing.T) {
	const child = "MJ_TEST_STORE_OUTAGE_RECOVERY_WAKEUPS"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestRecoveryWakeupsKeepTheStoreOutageBackoff")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	type wakeup struct {
		name string
		// hold sets what a failed recovery leaves behind; held reports
		// whether it is still set.
		hold func(a *sessionActor)
		held func(a *sessionActor) bool
		wake func(a *sessionActor, recovery *async.WatchSender[*sessiontypes.WorkerRecoveryPlan])
	}
	wakeups := []wakeup{
		{
			name: "owner of a refused recovery releases it",
			hold: func(a *sessionActor) {
				a.recoveryWaiting = &recoveryWait{kind: core.BackgroundWorkRelayRecovery, refusal: &core.RecoveryRefusal{Cause: core.RefusalCauseSessionHeld}}
			},
			held: func(a *sessionActor) bool { return a.recoveryWaiting != nil },
			wake: func(a *sessionActor, _ *async.WatchSender[*sessiontypes.WorkerRecoveryPlan]) {
				if a.handle(evOwnerChanged{ready: true}) {
					t.Fatal("the actor stopped")
				}
			},
		},
		{
			name: "disk has room again",
			hold: func(a *sessionActor) {
				host := "host"
				a.storageWait = &host
			},
			held: func(a *sessionActor) bool { return a.storageWait != nil },
			wake: func(a *sessionActor, _ *async.WatchSender[*sessiontypes.WorkerRecoveryPlan]) { a.handleStorage() },
		},
		{
			name: "new recovery plan after a probe",
			hold: func(a *sessionActor) { a.lastRecoveryProbe = time.Now() },
			held: func(a *sessionActor) bool { return !a.lastRecoveryProbe.IsZero() },
			wake: func(a *sessionActor, recovery *async.WatchSender[*sessiontypes.WorkerRecoveryPlan]) {
				plan := smRecoveryPlan()
				plan.LivenessProbe = smControlPlan(core.NewCommandSpec("printf", []string{a.lastRecoveryProbe.String()}))
				recovery.SendReplace(plan)
				a.applyRecoveryUpdate()
			},
		},
	}
	for _, wakeup := range wakeups {
		t.Run(wakeup.name, func(t *testing.T) {
			target := sessiontypes.RelaySessionTarget{SessionID: core.LeasedRelaySession, Spec: core.NewCommandSpec("sh", []string{"-c", "exit 1"})}
			recovery, recoveryRx := async.NewWatch[*sessiontypes.WorkerRecoveryPlan](nil)
			_, commandsRx := async.NewMpsc[ActorCommand](1)
			_, retirementRx := async.NewWatch(false)
			viewTx := async.NewWatchCell(client.ManagedSessionView{})
			updates, _ := CoalescedUpdateChannel()
			a := newSessionActor(t.Context(), target, NewActorCommandQueue(commandsRx, target.SessionID), async.NewUnbounded[ReturnedConnection](), retirementRx, viewTx, updates, recoveryRx)
			defer a.stopStorage()
			// Every backoff is at its 30 second ceiling, far from a sync now.
			a.reconnectInterval = time.Hour
			// The worker was already unreachable before the store failed.
			a.failures = unreachableFailureThreshold
			a.unreachable, a.unreachableWarned = true, true

			wakeup.hold(a)
			if a.tickFailed(&store.LocalFailure{Cause: errors.New("disk I/O error")}) {
				t.Fatal("the actor stopped")
			}
			outage := a.schedule.deadline
			wakeup.wake(a, recovery)
			if a.schedule.deadline.Before(outage) {
				t.Errorf("the wakeup brought the next sync forward by %v during the store's outage", outage.Sub(a.schedule.deadline))
			}
			if wakeup.held(a) {
				t.Error("the wakeup did not clear what held the recovery back")
			}

			// The store works again, but the worker still does not answer: its
			// own backoff owns the next sync, and a wakeup brings it forward.
			if a.tickFailed(errors.New("relay connect failed")) {
				t.Fatal("the actor stopped")
			}
			if a.storeFailures == 0 {
				t.Fatal("a failure of the worker ended the store's outage")
			}
			wakeup.hold(a)
			wakeup.wake(a, recovery)
			if wait := time.Until(a.schedule.deadline); wait > time.Second {
				t.Errorf("after the store's failure the wakeup left the next sync %v away", wait)
			}
		})
	}
}

func TestRecoveryWaitFollowsRefusedPreparation(t *testing.T) {
	const child = "MJ_TEST_RECOVERY_WAIT_PREPARATION"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestRecoveryWaitFollowsRefusedPreparation")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	plan := &sessiontypes.WorkerRecoveryPlan{WindowsProbeLocator: locator, WindowsProbeRoot: "worker"}
	target := sessiontypes.RelaySessionTarget{SessionID: id, WorkerRecovery: plan}
	recovery, rx := async.NewWatch(plan)
	_, commands := async.NewMpsc[ActorCommand](1)
	_, retirement := async.NewWatch(false)
	view := async.NewWatchCell(client.ManagedSessionView{})
	updates, _ := CoalescedUpdateChannel()
	a := newSessionActor(t.Context(), target, NewActorCommandQueue(commands, id), async.NewUnbounded[ReturnedConnection](), retirement, view, updates, rx)
	defer a.stopStorage()
	a.failures, a.unreachableWarned = unreachableFailureThreshold, true
	a.reconnectInterval = time.Hour
	gate := updates.SessionGate
	holder, refusal := gate.TryStart(id, core.BackgroundWorkWorkerPreparation)
	if refusal != nil {
		t.Fatal(refusal)
	}
	release := sync.OnceFunc(holder.Release)
	defer release()
	if gate.BackgroundRefusal(id, core.BackgroundWorkRelayRecovery) != nil {
		t.Fatal("fixture blocks relay recovery")
	}
	outcome, err := recoverWorkerForSession(t.Context(), gate, *plan, false, &id, func(e core.CancellableProcessExecutor) core.CommandExecutor {
		return &missingWindowsRecoverySource{CancellableProcessExecutor: e}
	})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindAdmissionRefused {
		t.Fatalf("recovery = %+v, %v", outcome, err)
	}
	a.recoveryWaiting = outcome.AdmissionRefused
	if a.recoveryWaiting.kind != core.BackgroundWorkWorkerPreparation {
		t.Fatalf("refused work = %v", a.recoveryWaiting.kind)
	}
	a.tickFailed(errors.New("relay connect failed"))
	if failure := view.Borrow().Error; failure == nil || !strings.Contains(failure.Message, "Waiting for") {
		t.Errorf("retry lost preparation holder: %+v", failure)
	}
	a.schedule.after(100 * time.Millisecond)
	if event := a.nextEvent(); event != (evTick{}) {
		t.Fatalf("unexpected wake before preparation released: %+v", event)
	}
	a.schedule.after(time.Second)
	recovery.SendReplace(smRecoveryPlan())
	if event := a.nextEvent(); event != (evRecovery{}) {
		t.Fatalf("plan change did not wake blocked actor: %+v", event)
	}
	a.applyRecoveryUpdate()
	if a.recoveryWaiting != nil || a.schedule.deadline.After(time.Now()) {
		t.Error("replacement plan still deferred")
	}
	_, a.recoveryWaiting = tryRecovery(gate, id, core.BackgroundWorkWorkerPreparation)
	if a.stillWanted(evOwnerChanged{ready: true, wait: outcome.AdmissionRefused}) {
		t.Fatal("old wake would clear the new wait")
	}
	a.schedule.after(time.Second)
	release()
	event := a.nextEvent()
	if _, ok := event.(evOwnerChanged); !ok || a.handle(event) || a.recoveryWaiting != nil {
		t.Fatalf("release event = %+v", event)
	}
}

func TestHarnessFailureRetriesWarnOnlyWhenTheErrorChanges(t *testing.T) {
	const child = "MJ_TEST_HARNESS_FAILURE_RETRIES"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestHarnessFailureRetriesWarnOnlyWhenTheErrorChanges")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	logs := &smLockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	a := sessionActor{
		ctx:    t.Context(),
		target: sessiontypes.RelaySessionTarget{SessionID: core.LeasedRelaySession},
		connection: &StandaloneSession{
			Client: &RelayClient{protocolVersion: core.RelayProtocolVersion},
			Operational: core.NewSharedSnapshot(core.RelayOperationalState{
				HarnessPreparation: core.HarnessPreparationFailed{Step: "install", Error: "unavailable"},
			}),
		},
		updates: CoalescedUpdateSender{HarnessFailure: &async.OnceLock[HarnessFailureHandler]{}},
	}
	var calls int
	var applied bool
	var writeErr error
	a.updates.HarnessFailure.Set(func(context.Context, string, HarnessStartupFailure) (bool, error) {
		calls++
		return applied, writeErr
	})
	tick := func(err error, accept bool, wantCalls, wantWarnings, wantDebug int) {
		t.Helper()
		writeErr, applied = err, accept
		a.tickSucceeded(tickSync{})
		warnings := logs.count("WARN", `msg="could not record harness failure; retrying after a later successful sync"`)
		debug := logs.count("DEBUG", `msg="harness failure write still fails; retrying after a later successful sync"`)
		if calls != wantCalls || warnings != wantWarnings || debug != wantDebug {
			t.Errorf("writes, warnings, debug retries = %d, %d, %d; want %d, %d, %d", calls, warnings, debug, wantCalls, wantWarnings, wantDebug)
		}
	}
	tick(errors.New("read only"), false, 1, 1, 0)
	tick(errors.New("read only"), false, 2, 1, 1)
	tick(errors.New("read only"), false, 3, 1, 2)
	tick(errors.New("disk full"), false, 4, 2, 2)
	tick(nil, false, 5, 2, 2) // Rejected, still watching.
	tick(errors.New("disk full"), false, 6, 3, 2)
	tick(nil, true, 7, 3, 2)
	tick(nil, true, 7, 3, 2) // Applied, no further writes.
	a.harnessReadiness.LostContact()
	tick(errors.New("disk full"), false, 8, 4, 2)
	// A handoff refusal is expected: DEBUG, and the next real error warns.
	tick(core.UpgradeHandoffWaitingRefusal(), false, 9, 4, 2)
	tick(errors.New("disk full"), false, 10, 5, 2)
	if n := logs.count("DEBUG", `msg="harness failure write stopped by shutdown or handoff; retrying after a later successful sync"`); n != 1 {
		t.Errorf("stopped writes logged at DEBUG = %d, want 1", n)
	}
}

func TestFullDiskWarnsOncePerWait(t *testing.T) {
	const child = "MJ_TEST_FULL_DISK_LOG"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFullDiskWarnsOncePerWait")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	logs := &smLockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(previous)
	plan := smRecoveryPlan()
	paths := core.SessionStoragePathsOf(plan.SourceTarget, core.LeasedRelaySession, "", nil)
	targets.ObserveNoSpaceOn(paths.Host, "", paths.All(), "No space left on device", uint64(time.Now().Unix()))
	const warning = `msg="relay worker is unreachable on a full disk; waiting for space before recovery"`
	_, problem, full := restartStorageProblem(plan)
	if !full {
		t.Fatal("the storage owner does not say the disk is full")
	}
	// The view a person reads says why recovery waits and nothing of the
	// transport failure; the daemon log keeps that error.
	wantView := problem + "; the relay worker will not be restarted until space is freed"
	// waitThreeTicks runs three failing ticks on a fresh actor, after
	// prepare, and returns the full-disk WARNs they logged and the host waited on.
	waitThreeTicks := func(prepare func(*sessionActor)) (int, string) {
		t.Helper()
		target := sessiontypes.RelaySessionTarget{SessionID: core.LeasedRelaySession, WorkerRecovery: plan, Spec: core.NewCommandSpec("sh", []string{"-c", "exit 1"})}
		_, recoveryRx := async.NewWatch(plan)
		_, commandsRx := async.NewMpsc[ActorCommand](1)
		_, retirementRx := async.NewWatch(false)
		viewTx := async.NewWatchCell(client.ManagedSessionView{})
		updates, _ := CoalescedUpdateChannel()
		a := newSessionActor(t.Context(), target, NewActorCommandQueue(commandsRx, target.SessionID), async.NewUnbounded[ReturnedConnection](), retirementRx, viewTx, updates, recoveryRx)
		defer a.stopStorage()
		a.failures = unreachableFailureThreshold - 1
		prepare(a)
		before := logs.count("WARN", warning)
		for i := 0; i < 3; i++ {
			if !a.tickWanted() || a.targetMissing() || a.handleTick() || a.storageWait == nil {
				t.Fatalf("tick %d did not wait on storage: %s", i, logs.text.String())
			}
			if view := a.viewTx.Borrow(); view.Error == nil || view.Error.Message != wantView {
				t.Fatalf("tick %d view error = %+v, want %q", i, view.Error, wantView)
			}
		}
		return logs.count("WARN", warning) - before, *a.storageWait
	}
	n, host := waitThreeTicks(func(*sessionActor) {})
	if n != 1 {
		t.Fatalf("got %d warnings during one storage wait, want 1:\n%s", n, logs.text.String())
	}
	if logs.count("WARN", warning+" session_id="+core.LeasedRelaySession+" host="+host+" error=") != 1 {
		t.Fatalf("the full-disk warning does not carry the transport error:\n%s", logs.text.String())
	}
	// A recovery that found the disk full has already warned and left the
	// wait set; the reconnects that follow must not warn again.
	if n, _ := waitThreeTicks(func(a *sessionActor) { a.storageWait = &host }); n != 0 {
		t.Fatalf("got %d warnings after recovery started the storage wait, want 0:\n%s", n, logs.text.String())
	}
}
