package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// An agent that waits for something keeps its session for another whole
// interval. One that then says nothing loses its worker, also when the limit
// was turned off meanwhile.
func TestIdleParkSweepAsksAgainAfterAnAnswerAndParksOnSilence(t *testing.T) {
	if !inIsolatedLiveParentTest(t, "idle_park_sweep") {
		return
	}
	installIsolatedWriter(t)
	dir := liveTestDirectory(t)
	id := core.LatchRelaySession
	relayRoot := filepath.Join(dir, "relay", id)
	liveMust(t, os.MkdirAll(relayRoot, 0o777))
	seedLiveSession(t, dir, relayRoot)
	liveMust(t, os.WriteFile(filepath.Join(relayRoot, "park-processes"), []byte("0"), 0o600))
	answer := filepath.Join(relayRoot, "park-waiting-for")
	liveMust(t, os.WriteFile(answer, []byte("the nightly build"), 0o600))
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		config.Bundles["project"] = store.LocalBundle(dir)
		return struct{}{}, nil
	})
	liveMust(t, err)
	record := store.CheckpointTestSession(id)
	record.TargetTemplateID = "local"
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: relayRoot}
	record.ProjectDirectory = &dir
	liveMust(t, store.SaveSession(&record))
	daemon := startPre128HandoffDaemon(t, relayRoot, false)

	const limit = time.Hour
	offset, limited := time.Duration(0), true
	// The worker has the real clock, so it gets an interval of its own.
	workerLimit := limit
	var asked []string
	sweeper := newIdleParkSweeper(daemon.state)
	sweeper.cfg.now = func() time.Time { return time.Now().Add(offset) }
	sweeper.cfg.limit = func() (time.Duration, bool, error) {
		if !limited {
			return 0, false, nil
		}
		return limit, true, nil
	}
	sweeper.cfg.ask = func(ctx context.Context, sessionID string, since uint64, _ core.IdleParkTerms) (string, error) {
		refused, err := daemon.state.askParkQuestion(ctx, sessionID, since, core.IdleParkTerms{MinIdleMs: uint64(workerLimit.Milliseconds())})
		asked = append(asked, fmt.Sprintf("%s %v", refused, err))
		return refused, err
	}
	park, parkRefused := sweeper.cfg.park, ""
	sweeper.cfg.park = func(ctx context.Context, sessionID string, terms core.IdleParkTerms) (string, error) {
		var err error
		parkRefused, err = park(ctx, sessionID, terms)
		return parkRefused, err
	}
	inquiry := func() core.ParkInquiry {
		view := withOwner(daemon.state, func(owner *runtimeStateOwner) *core.ParkInquiry {
			if view := owner.sessions.GetShared(id); view != nil && view.Operational != nil {
				return view.Operational.Get().ParkInquiry
			}
			return nil
		})
		if view == nil {
			return core.ParkInquiry{}
		}
		return *view
	}
	published := func(state core.ParkState, waitingFor string, after uint64) uint64 {
		t.Helper()
		waitPre128Condition(t, 10*time.Second, "the inquiry "+string(state), func() bool {
			// A worker reports a change at once. This stand-in does not, and the
			// next sync of a quiet session can be ten seconds away.
			liveMust(t, daemon.handle.SyncNow(t.Context()))
			current := inquiry()
			return current.State == state && current.WaitingFor == waitingFor && (after == 0 || current.Since > after)
		}, func() string { return fmt.Sprintf("%+v; asked %q", inquiry(), asked) })
		return inquiry().Since
	}
	sweep := func(questions int, when string) {
		t.Helper()
		liveMust(t, sweeper.runOnce(t.Context()))
		if len(asked) != questions {
			t.Fatalf("%s: asked %d times, want %d: %q", when, len(asked), questions, asked)
		}
	}

	published(core.ParkStateWaiting, "", 0)
	sweep(1, "the view does not say since when it is idle")
	if !strings.Contains(asked[0], "has been idle for") {
		t.Fatalf("the worker did not refuse an early question: %q", asked)
	}
	workerLimit = 0
	sweep(1, "right after the refusal")
	offset = idleParkFirstRetry + time.Second
	sweep(2, "at the first retry")
	first := published(core.ParkStateWaiting, "the nightly build", 1)
	sweep(2, "right after the answer")
	offset += limit - 10*time.Minute
	sweep(2, "before another whole interval")
	liveMust(t, os.Remove(answer))
	offset += 15 * time.Minute
	sweep(3, "after another whole interval")
	published(core.ParkStateDone, "", first)

	limited = false
	dropped := make(chan struct{})
	go func() {
		defer close(dropped)
		for t.Context().Err() == nil {
			if current, ok, err := store.LoadSessionState(id); err == nil && ok && current == core.SessionStateParked {
				daemon.channels.Targets.SendReplace([]sessiontypes.RelaySessionTarget{})
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	// The first try can meet another operation of the session, such as the live
	// sync after the turn. The sweep then tries again later. A quiet session is
	// synced every ten seconds, so the wait spans several of those.
	waitPre128Condition(t, 40*time.Second, "the park", func() bool {
		sweep(3, "when nothing keeps the session")
		offset += limit
		current, _, err := store.LoadSessionState(id)
		liveMust(t, err)
		return current == core.SessionStateParked
	}, func() string { return fmt.Sprintf("refused because %q", parkRefused) })
	<-dropped
}

// What the sweep requests follows from the published view alone, so views are
// all this test needs: whom it leaves alone, and how it retries.
func TestIdleParkSweepPicksSessionsAndBacksOff(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	ids := []string{"asked", "done", "never-prompted", "old-worker", "recent", "waiting"}
	relays := map[string]struct{}{}
	for _, id := range ids {
		saveTopLevel(t, id, core.SessionStateRunning)
		relays[id] = struct{}{}
	}
	state := testRuntimeStateLoadingTheStore(t)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(relays)
		return struct{}{}
	})
	start := time.Now()
	const limit = 45 * time.Minute
	publish := func(id string, protocol uint32, idleSince time.Time, inquiry *core.ParkInquiry) {
		t.Helper()
		snapshot := core.NewRelaySnapshot(id)
		worker := snapshot.OperationalState()
		since := idleSince.UnixMilli()
		worker.RelayProtocolVersion, worker.IdleSinceMs, worker.ParkInquiry = &protocol, &since, inquiry
		worker.Goal.Known, worker.Goal.Execution = true, &core.GoalExecution{Version: 1, Status: "idle"}
		if err := state.publishSession(t.Context(), id, client.ManagedSessionView{
			Connected: true, Snapshot: &core.ManagedSessionSnapshot{Operational: core.NewSharedSnapshot(worker)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	long := start.Add(-limit)
	waiting := &core.ParkInquiry{State: core.ParkStateWaiting, Since: 7}
	publish("asked", core.RelayIdleParkProtocol, long, &core.ParkInquiry{State: core.ParkStateAsked, Since: 7})
	publish("done", core.RelayIdleParkProtocol, start, &core.ParkInquiry{State: core.ParkStateDone, Since: 7})
	publish("never-prompted", core.RelayIdleParkProtocol, long, nil)
	publish("old-worker", core.RelayIdleParkProtocol-1, long, nil)
	publish("recent", core.RelayIdleParkProtocol, start, waiting)
	publish("waiting", core.RelayIdleParkProtocol, long, waiting)

	now, limited := start, false
	var mu sync.Mutex
	var requests []string
	request := func(kind string) func(id string, terms core.IdleParkTerms) (string, error) {
		return func(id string, terms core.IdleParkTerms) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			requests = append(requests, fmt.Sprintf("%s %s %d", kind, id, terms.MinIdleMs/60_000))
			return "busy", nil
		}
	}
	sweeper := newIdleParkSweeper(state)
	sweeper.cfg = idleParkSweepConfig{
		now: func() time.Time { return now },
		limit: func() (time.Duration, bool, error) {
			if !limited {
				return 0, false, nil
			}
			return limit, true, nil
		},
		ask: func(_ context.Context, id string, since uint64, terms core.IdleParkTerms) (string, error) {
			return request(fmt.Sprintf("ask@%d", since))(id, terms)
		},
		park: func(_ context.Context, id string, terms core.IdleParkTerms) (string, error) {
			return request("park")(id, terms)
		},
	}
	sweep := func() []string {
		t.Helper()
		requests = nil
		if err := sweeper.runOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		slices.Sort(requests)
		return requests
	}
	expect := func(when string, want ...string) {
		t.Helper()
		if got := sweep(); !slices.Equal(got, want) {
			t.Fatalf("%s: requests %q, want %q", when, got, want)
		}
	}

	expect("without a limit", "park done 0")
	limited = true
	expect("with a limit", "ask@7 waiting 45", "park never-prompted 45")

	// Every request is refused. Only "waiting" is left to look at.
	for _, id := range []string{"done", "never-prompted", "recent"} {
		publish(id, core.RelayIdleParkProtocol, start, &core.ParkInquiry{State: core.ParkStateAsked})
	}
	var waits []int
	for minute, last := 1, 0; minute <= 170; minute++ {
		now = start.Add(time.Duration(minute) * time.Minute)
		if len(sweep()) > 0 {
			waits = append(waits, minute-last)
			last = minute
		}
	}
	if want := []int{5, 10, 20, 40, 45, 45}; !slices.Equal(waits, want) {
		t.Fatalf("minutes between the attempts: %v, want %v", waits, want)
	}
	// A turn ended while the longest wait ran.
	publish("waiting", core.RelayIdleParkProtocol, now.Add(-limit), &core.ParkInquiry{State: core.ParkStateWaiting, Since: 9})
	expect("after a new turn", "ask@9 waiting 45")
	now = now.Add(idleParkFirstRetry)
	core.UpgradeGate().BeginDraining()
	expect("while the daemon is replaced")
	core.UpgradeGate().ExpireDrainForTest()
	expect("at the first retry", "ask@9 waiting 45")
}

// Hard-won: 5c511bda05: a session with an open decision card was asked whether it could be parked
//
// The agent is not asked about a session that could not be parked, nor when it
// cannot answer. A question that got past these checks would fail here: the
// sessions have no worker.
func TestAgentIsNotAskedWhenItsSessionCannotBeParkedOrItsQuotaIsUsedUp(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	failed := saveTopLevel(t, "failed", core.SessionStateRunning)
	failure := "the push was rejected"
	failed.LastError = &failure
	if err := store.SaveSession(&failed); err != nil {
		t.Fatal(err)
	}
	quota := saveTopLevel(t, "quota", core.SessionStateRunning)
	saveTopLevel(t, "input", core.SessionStateRunning)
	saveTopLevel(t, "deciding", core.SessionStateRunning)
	if _, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: "deciding", RequestID: "card", Proposal: core.DecisionProposalInput{
		Headline: "Ship it?", Options: []core.DecisionOption{{ID: "ship", Label: "Ship"}},
	}}); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(map[string]struct{}{"quota": {}})
		return struct{}{}
	})
	snapshot := core.NewRelaySnapshot("quota")
	snapshot.Config["model"] = "luna"
	if err := state.publishSession(t.Context(), "quota", client.ManagedSessionView{
		Connected: true, Snapshot: &core.ManagedSessionSnapshot{Operational: core.NewSharedSnapshot(snapshot.OperationalState())},
	}); err != nil {
		t.Fatal(err)
	}
	health := accounts.ProfileHealthShared()
	health.Lock()
	health.Health.Record(quota.LastProfile, "luna", accounts.ProfileFaultQuotaExhausted, &core.TurnDiagnostic{Message: "quota exhausted"}, time.Now())
	health.Unlock()
	defer state.HoldSessionInput("input")()
	for id, reason := range map[string]string{"failed": "holds a failure", "input": "input for it", "deciding": "decision is open", "quota": "quota is used up"} {
		refused, err := state.askParkQuestion(t.Context(), id, 1, core.IdleParkTerms{})
		if err != nil || !strings.Contains(refused, reason) {
			t.Errorf("%s: refused %q, %v; want %q", id, refused, err, reason)
		}
	}
}
