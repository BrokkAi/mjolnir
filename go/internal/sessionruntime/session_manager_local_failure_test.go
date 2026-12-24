//go:build unix

package sessionruntime

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// smBreakTable makes every read of one store table fail until the returned
// function is called.
func smBreakTable(t *testing.T, table string) (repair func()) {
	t.Helper()
	rename := func(from, to string) {
		t.Helper()
		database, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		if _, err := database.Exec("ALTER TABLE " + from + " RENAME TO " + to); err != nil {
			t.Fatal(err)
		}
	}
	rename(table, "unreadable_"+table)
	return func() {
		t.Helper()
		rename("unreadable_"+table, table)
	}
}

// smRequireFailure checks the three separate facts of a failed submission:
// whether it may have been delivered, whether it was refused, and whether the
// daemon's own store failed.
func smRequireFailure(t *testing.T, err error, unconfirmed, refused, local bool) {
	t.Helper()
	if err == nil {
		t.Fatal("the submission was accepted")
	}
	if got := errors.Is(err, client.DeliveryUnconfirmed{}); got != unconfirmed {
		t.Errorf("unconfirmed = %v, want %v: %v", got, unconfirmed, err)
	}
	if got := errors.Is(err, client.Refused{}); got != refused {
		t.Errorf("refused = %v, want %v: %v", got, refused, err)
	}
	if got := store.IsLocalFailure(err); got != local {
		t.Errorf("local store failure = %v, want %v: %v", got, local, err)
	}
}

func TestAFailedStoreReadIsNoAnswerToASubmission(t *testing.T) {
	const child = "MJ_TEST_SUBMISSION_LOCAL_FAILURE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestAFailedStoreReadIsNoAnswerToASubmission")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	smRemoveTempDirsAfterRelayProxies(t)
	starts := filepath.Join(root, "starts")
	target := LeasedRelayTarget(root)
	target.Spec.Env[core.StandInRelayStarts] = starts
	// Only a session whose worker can be restarted has a restart to read.
	target.WorkerRecovery = &sessiontypes.WorkerRecoveryPlan{}
	submit := func(ctx context.Context, target sessiontypes.RelaySessionTarget, connection **StandaloneSession, commandID, text string) (uint64, error) {
		t.Helper()
		updates, _ := CoalescedUpdateChannel()
		viewTx, _ := async.NewWatch(client.ManagedSessionView{})
		reply, response := async.NewOneshot[SubmitReply]()
		var repairWaiting *core.RefusalCause
		DeliverSubmit(ctx, &target, connection, DeferredSubmit{
			QueuedAt: time.Now(), CommandID: commandID, Command: smPrompt(text), Reply: reply,
		}, viewTx, updates, &repairWaiting)
		return PendingRelaySubmit{Response: response}.Wait(t.Context())
	}
	accept := func(connection **StandaloneSession, commandID, text string) uint64 {
		t.Helper()
		ordinal, err := submit(t.Context(), target, connection, commandID, text)
		if err != nil {
			t.Fatalf("submit %s with the store repaired: %v", commandID, err)
		}
		return ordinal
	}

	t.Run("connecting", func(t *testing.T) {
		repair := smBreakTable(t, "worker_restart_intents")
		var connection *StandaloneSession
		_, err := submit(t.Context(), target, &connection, "connecting", "hello")
		smRequireFailure(t, err, false, false, true)
		if _, err := os.Stat(starts); !os.IsNotExist(err) {
			t.Errorf("the worker was dialled without knowing whether it is restarting: %v", err)
		}
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = submit(cancelled, target, &connection, "connecting", "hello")
		smRequireFailure(t, err, false, false, false)
		repair()
		accept(&connection, "connecting", "hello")

		// A live connection is kept when the check before a send fails.
		live := connection
		repair = smBreakTable(t, "subagent_sessions")
		_, err = submit(t.Context(), target, &connection, "checking", "hello again")
		smRequireFailure(t, err, false, false, true)
		if connection != live {
			t.Error("a failed check dropped the connection")
		}
		repair()
		accept(&connection, "checking", "hello again")

		// The worker's own answer is a refusal.
		_, err = submit(t.Context(), target, &connection, "checking", "something else")
		smRequireFailure(t, err, false, true, false)
		if err := connection.Detach(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unreachable worker", func(t *testing.T) {
		unreachable := target
		unreachable.Spec = core.NewCommandSpec("sh", []string{"-c", "exit 1"})
		var connection *StandaloneSession
		_, err := submit(t.Context(), unreachable, &connection, "unreachable", "hello")
		smRequireFailure(t, err, false, false, false)
	})

	t.Run("missing tables", func(t *testing.T) {
		var connection *StandaloneSession
		met, err := store.MeetMissingTables(func() (bool, error) {
			_, err := submit(t.Context(), target, &connection, "missing-tables", "hello")
			if err != nil && (errors.Is(err, client.DeliveryUnconfirmed{}) || errors.Is(err, client.Refused{})) {
				t.Errorf("a submission that was never sent = %v", err)
			}
			return err == nil, err
		})
		if err != nil {
			t.Fatal(err)
		}
		// The last one is written when a new connection saves what the worker
		// has, and a failed write is no answer either.
		for _, table := range []string{"worker_restart_intents", "subagent_sessions", "materialized_sessions", "operator_away_workers"} {
			if !slices.Contains(met, table) {
				t.Errorf("the submission did not need %s, only %q", table, met)
			}
		}
		// The catch-up after the acceptance also met a missing table, which
		// leaves the connection open.
		if connection == nil {
			t.Fatal("a failed catch-up dropped the connection")
		}
		if err := connection.Detach(t.Context()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("reconnecting after a send", func(t *testing.T) {
		WaitForRelayProxiesForTest(t)
		opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
		if err != nil {
			t.Fatal(err)
		}
		relayClient, accepted := smLoseSubmitReply(t, opened)
		connection, err := connectStandaloneInner(t.Context(), &target, relayClient, nil)
		if err != nil {
			t.Fatal(err)
		}
		repair := smBreakTable(t, "worker_restart_intents")
		_, err = submit(t.Context(), target, &connection, "sent-and-lost", "sent once")
		smRequireFailure(t, err, true, false, true)
		ordinal := <-accepted
		if ordinal == 0 {
			t.Fatal("the worker never accepted the command")
		}
		repair()
		if again := accept(&connection, "sent-and-lost", "sent once"); again != ordinal {
			t.Errorf("the retry was accepted at %d, want the first acceptance at %d", again, ordinal)
		}
		if err := connection.Detach(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

// smLoseSubmitReply serves relay until the first submission, which it accepts
// and then hangs up on without answering. The channel delivers the acceptance,
// after relay is closed, or zero when the client hung up first.
func smLoseSubmitReply(t *testing.T, relay *worker.DurableRelay) (*RelayClient, <-chan uint64) {
	t.Helper()
	controller, peer := bufferedDuplex(t)
	accepted := make(chan uint64, 1)
	go func(peer net.Conn) {
		var ordinal uint64
		defer func() {
			relay.Shutdown()
			accepted <- ordinal
			peer.Close()
		}()
		reader := bufio.NewReader(peer)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var request core.RelayRequestEnvelope
			if err := json.Unmarshal(line, &request); err != nil {
				t.Errorf("decode relay request: %v", err)
				return
			}
			response := relay.Handle(request)
			if _, away := request.Request.(core.RelayRequestSetOperatorAway); away {
				// A live transport answers this one, not the journal.
				response.Body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: relay.OperationalState()}}
			}
			if _, isSubmit := request.Request.(core.RelayRequestSubmit); isSubmit {
				if _, ok := response.Body.(core.RelayResponseBodyOk); ok {
					ordinal = relay.LatestOrdinal()
				} else {
					t.Errorf("the relay refused the submission: %+v", response.Body)
				}
				return
			}
			if err := core.WriteRelayFrame(peer, response); err != nil {
				return
			}
		}
	}(peer)
	return duplexRelayClient(controller, core.LeasedRelaySession), accepted
}
