//go:build !windows

package controller

import (
	"bufio"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestInterruptRunningTurnCancellation(t *testing.T) {
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		// Runs last: a dropped connection's reaper polls its proxy, and the
		// bubble advances time for it only while this function still runs.
		defer func() { requireNoError(t, sessionruntime.RelayProxiesEndedForTest(t.Context())) }()
		installIsolatedWriter(t)
		sessionruntime.RegisterLeasedRelaySession()
		relay, err := worker.DurableRelayOpen(t.TempDir(), core.LeasedRelaySession, "test")
		requireNoError(t, err)
		defer relay.Shutdown()
		_, err = relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()})
		requireNoError(t, err)
		// "held": the account becomes held during the sync, which stops the
		// interrupt as a cancel does.
		for _, stage := range []string{"lease", "sync", "reply", "held"} {
			testInterruptCancellation(t, stage, relay)
		}
	})
}

func testInterruptCancellation(t *testing.T, stage string, relay *worker.DurableRelay) {
	const id = core.LeasedRelaySession
	ctx := t.Context()
	executor := &syncSwapExecutor{}
	var armed, submitted, held atomic.Bool
	syncing := make(chan struct{})
	resume := make(chan struct{})
	const program = "test-interrupt-relay"
	registration := targets.RegisterInProcessProxy(program, func(_ func(string) (string, bool), stdin io.Reader, stdout, _ io.Writer, killed <-chan struct{}) {
		reader := bufio.NewReader(stdin)
		for {
			request, err := core.ReadRelayFrame(reader)
			if err != nil || request == nil {
				return
			}
			if submit, ok := request.Request.(core.RelayRequestSubmit); ok {
				if _, ok := submit.Command.(core.RelayCommandCancelTurn); ok {
					submitted.Store(true)
					return
				}
			}
			response := relay.Handle(*request)
			if _, ok := request.Request.(core.RelayRequestSetOperatorAway); ok {
				response.Body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: relay.OperationalState()}}
			}
			if armed.Swap(false) {
				close(syncing)
				select {
				case <-resume:
				case <-killed:
					return
				}
			}
			if core.WriteRelayFrame(stdout, response) != nil {
				return
			}
		}
	})
	defer registration.Unregister()
	spec := core.NewCommandSpec(program, nil)
	conn, err := sessionruntime.ConnectCommand(ctx, &spec, id)
	requireNoError(t, err)
	if conn.Snapshot().Operational.Get().Execution != core.RelayExecutionStateRunning {
		t.Fatal("expected running turn")
	}
	admission := store.SessionAdmission(id)
	defer admission.Release()
	tx, rx := async.NewMpsc[sessionruntime.ActorCommand](1)
	handle := &sessionruntime.ManagedSessionHandle{SessionID: id, Commands: tx, Releases: async.NewUnbounded[sessionruntime.ReturnedConnection]()}
	done := make(chan error, 1)
	swap := workerSwap{purpose: workerSwapPurposeRestart, accountHolds: func(string) (l10n.Message, bool) { return l10n.Message{}, held.Load() }}
	go func() { done <- interruptRunningTurn(ctx, &admission, handle, executor, swap, "codex") }()
	cmd, ok := rx.Recv(ctx)
	if !ok {
		t.Fatal("missing lease request")
	}
	lease := cmd.(sessionruntime.ActorCommandLease)
	defer lease.Admission.Release()
	// Let the poller start before cancelling. Virtual time only advances when
	// all goroutines block, so the reply case beats the next poll.
	synctest.Wait()
	if stage == "lease" {
		executor.cancelled.Store(true)
		<-time.After(time.Second)
	} else {
		armed.Store(true)
	}
	grant := &sessionruntime.ManagedSessionLease{SessionID: id, LeaseID: new(uint64), Connection: conn, Releases: handle.Releases}
	// Only the lease case should have abandoned the receiver.
	if !lease.Reply.Send(async.Result[*sessionruntime.ManagedSessionLease]{Value: grant}) {
		if stage != "lease" {
			t.Errorf("%s: lease abandoned before sync", stage)
		}
		conn.Close()
	} else {
		if stage == "lease" {
			t.Error("lease wait did not stop on cancellation")
		}
		if stage != "lease" {
			<-syncing
			if stage == "held" {
				held.Store(true)
			} else {
				executor.cancelled.Store(true)
			}
			if stage == "sync" {
				<-time.After(time.Second)
			}
			close(resume)
		}
		returned, _ := handle.Releases.Recv(ctx)
		if (returned.Connection != nil) != (stage == "reply" || stage == "held") {
			t.Errorf("%s: returned healthy connection=%v", stage, returned.Connection != nil)
		}
		if returned.Connection != nil {
			returned.Connection.Close()
		}
	}
	err = <-done
	stopped := errors.Is(err, core.ErrOperationCancelled)
	if stage == "held" {
		stopped = isAccountHold(err)
	}
	if submitted.Load() || !stopped {
		t.Errorf("%s: CancelTurn submitted=%v, error=%v", stage, submitted.Load(), err)
	} else {
		t.Log(stage, err)
	}
}
