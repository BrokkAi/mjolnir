// Linux only: it reads the process table in /proc.

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"weak"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A process the agent started with setsid is ended by stopping the worker and
// is known to nothing but the process table. Over a relay connection, it
// refuses every reservation nobody asked for as long as it lives, and its exit
// allows the next one.
//
// The unrequested reservation without park terms is the request of an
// automatic worker upgrade (WorkerReplacementAutomaticUpgrade) and of a
// sub-agent's park (ParkSubagentWorker): the controller sends both as
// ReserveIdle{Unrequested: true} with a fresh command ID per attempt
// (controller_checkpoint_workspace_lease.go). A reservation somebody asked for
// ends the process by design and is granted.
func TestADetachedProcessRefusesAReservationNobodyAskedForUntilItExits(t *testing.T) {
	for index, row := range []struct {
		name    string
		request func(commandID string) core.RelayRequestReserveIdle
		refused bool
	}{
		{"an idle park", func(commandID string) core.RelayRequestReserveIdle {
			return core.RelayRequestReserveIdle{CommandID: commandID, Park: &core.IdleParkTerms{}}
		}, true},
		{"an automatic upgrade or a sub-agent's park", func(commandID string) core.RelayRequestReserveIdle {
			return core.RelayRequestReserveIdle{CommandID: commandID, Unrequested: true}
		}, true},
		{"a requested replacement", func(commandID string) core.RelayRequestReserveIdle {
			return core.RelayRequestReserveIdle{CommandID: commandID}
		}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			seconds := 301 + index
			session := fmt.Sprintf("park-test-%d-%d", os.Getpid(), index)
			durable := readySuspendRelay(t, t.TempDir())
			observer := workFactsRealObserver(session)
			// Only the marked processes: other tests of this binary start children.
			observer.WorkerPID = 4_000_000_000
			observer.HarnessLaunch = durable.HarnessLaunchClock()
			relay := NewRelayCell(durable)
			defer relay.Close()
			runtime := defaultConnectionRuntime()
			runtime.observer = &observer
			connection := antigravityDispatchServe(t, relay, newDispatchWakeChannel(),
				newSharedCredentials(credentialEndpointResult{err: errors.New("no credentials")}), runtime)
			defer connection.finish(t)
			request := func(commandID string) (*uint64, string) {
				t.Helper()
				return parkAnswer(t, relay, commandID, connection.exchange(t, core.RelayRequestEnvelope{
					RequestID: commandID, ProtocolVersion: core.RelayProtocolVersion,
					Request: row.request(commandID),
				}))
			}

			workFactsLaunchOrphan(t, session, seconds)
			var pid uint32
			deadline := time.Now().Add(20 * time.Second)
			for pid == 0 {
				facts := scanProcesses(&observer)
				if facts.Value != nil && facts.Value.Running == 1 && facts.Value.Shown[0].Command == fmt.Sprintf("sleep %d", seconds) {
					pid = facts.Value.Shown[0].Pid
				} else if time.Now().After(deadline) {
					t.Fatalf("the orphan did not start: %+v", facts)
				} else {
					time.Sleep(20 * time.Millisecond)
				}
			}
			t.Cleanup(func() { workFactsKill(pid) })

			ordinal, refused := request("over-process")
			if !row.refused {
				if ordinal == nil {
					t.Fatalf("refused over a process: %s", refused)
				}
				return
			}
			if ordinal != nil || !strings.Contains(refused, fmt.Sprintf("sleep %d", seconds)) || parkHasBarrier(relay) {
				t.Fatalf("ordinal %v, refused %q", ordinal, refused)
			}
			if err := syscall.Kill(int(pid), 0); err != nil {
				t.Fatalf("the refusal did not leave the process alone: %v", err)
			}
			workFactsKill(pid)
			deadline = time.Now().Add(20 * time.Second)
			for {
				if facts := scanProcesses(&observer); facts.Value != nil && facts.Value.Running == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the orphan did not exit")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if ordinal, refused := request("after-exit"); ordinal == nil {
				t.Fatalf("refused after the process exited: %s", refused)
			}
		})
	}
}

// The harness can restart inside a running worker, which ends only the
// bridge's process group: what the agent detached before the restart is then
// older than the new session. A real bridge runs through a real restart, and
// the process still refuses a park and is still a sub-agent's work, while the
// new bridge and a daemon from before the first launch are not.
func TestADetachedProcessIsStillWorkAfterTheHarnessRestartsInPlace(t *testing.T) {
	relayTestsOwnOrphans(t)
	// Other tests need their orphans to leave this process's tree.
	defer func() {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0); err != nil {
			t.Error(err)
		}
	}()
	temp := t.TempDir()
	session := fmt.Sprintf("park-restart-test-%d", os.Getpid())
	find := func(seconds int) core.ProcessIdentity {
		t.Helper()
		workFactsLaunchOrphan(t, session, seconds)
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			table, err := readTable(session)
			if err != nil {
				t.Fatal(err)
			}
			for index := range table.Rows {
				row := &table.Rows[index]
				if row.Marker != WorkFactsMarkerPresent || row.Zombie || row.Ppid != uint32(os.Getpid()) {
					continue
				}
				if described := table.Reader.describe(row); commandText(described.Command) == fmt.Sprintf("sleep %d", seconds) {
					t.Cleanup(func() { workFactsKill(row.Pid) })
					return core.ProcessIdentity{Pid: row.Pid, Start: described.Identity}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("sleep %d was not adopted by the worker", seconds)
		return core.ProcessIdentity{}
	}
	daemon := find(303)
	// Clearly older than the first launch at the process table's resolution.
	time.Sleep(100 * time.Millisecond)

	restart := filepath.Join(temp, "restart")
	spec := acpTestsSpec(core.HarnessKindClaude, core.TestPython(), temp)
	spec.Args = []string{"-u", "-c", `
import json, os, sys, threading, time
restart = sys.argv[1]
def die():
    while not os.path.exists(restart): time.sleep(0.02)
    os._exit(0)
if not os.path.exists(restart): threading.Thread(target=die, daemon=True).start()
for line in sys.stdin:
    request = json.loads(line)
    if 'method' not in request or 'id' not in request: continue
    result = {'protocolVersion': 1, 'agentCapabilities': {'loadSession': True}} if request['method'] == 'initialize' else {'sessionId': 'scripted', 'modes': {'currentModeId': 'default', 'availableModes': [{'id': 'default', 'name': 'Default'}]}}
    print(json.dumps({'jsonrpc': '2.0', 'id': request['id'], 'result': result}), flush=True)
`, restart}

	durable, err := openRelay(t, filepath.Join(temp, "relay"), session, "test")
	if err != nil {
		t.Fatal(err)
	}
	observer := workFactsRealObserver(session)
	observer.Directory = temp
	durable.SetTurnVerdictHarness(core.HarnessKindClaude)
	observer.HarnessLaunch = durable.HarnessLaunchClock()
	relay := NewRelayCell(durable)
	defer relay.Close()
	owner := weak.Make(relay)
	spec.TerminalOwner = &owner
	events := newRuntimeEventQueue(64)
	shells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(newRuntimeEventQueue(1)))
	coordinating, stopCoordinator := context.WithCancel(context.Background())
	coordinator := make(chan error, 1)
	go func() {
		coordinator <- runRelayCoordinatorWithVerdict(coordinating, relay, runtimeEventReceiverFrom(events),
			newDispatchWakeChannel(), newCommandChannel(1), shells, nil, nil, &observer)
	}()
	runner := acpTestsStartRun(spec, newCommandChannel(1), events)
	defer func() {
		runner.abort()
		if _, err := runner.wait(t, ioTimeout, "the ACP runtime stops"); err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("ACP runtime: %v", err)
		}
		stopCoordinator()
		if err := acpTestsReceive(t, coordinator, ioTimeout, "the coordinator stops"); err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("coordinator: %v", err)
		}
	}()
	launched := func(previous uint32) harnessLaunchRecord {
		t.Helper()
		deadline := time.Now().Add(ioTimeout)
		for time.Now().Before(deadline) {
			if launch := observer.HarnessLaunch.Load(); launch != nil && launch.BridgePID != previous {
				return *launch
			}
			if runner.isFinished() {
				t.Fatalf("the ACP runtime ended: %v", runner.outcome.err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("the harness was not configured")
		return harnessLaunchRecord{}
	}
	first := launched(0)
	orphan := find(304)
	if err := os.WriteFile(restart, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	second := launched(first.BridgePID)
	if second.FirstBeganMs != first.BeganMs || second.BeganMs <= first.ReadyMs {
		t.Fatalf("first launch %+v, second %+v", first, second)
	}

	// Judged by process: the test binary may have other children.
	facts := WorkFactsCapture(context.Background(), &observer).Processes
	if facts.Value == nil {
		t.Fatal(facts.Reason)
	}
	if !slices.Contains(facts.Value.Identities, orphan) {
		t.Fatalf("the restart hid the agent's process: %+v", facts.Value)
	}
	for _, identity := range facts.Value.Identities {
		if identity == daemon || identity.Pid == second.BridgePID {
			t.Fatalf("process %d is reported as the agent's: %+v", identity.Pid, facts.Value)
		}
	}
	// The liveness of a finished turn's work holds while no session is
	// configured, too.
	restarting := observer
	restarting.HarnessLaunch = nil
	for _, observer := range []*WorkObserver{&observer, &restarting} {
		if alive := countAlive(observer, []core.ProcessIdentity{orphan}); alive.Value == nil || *alive.Value != 1 {
			t.Fatalf("alive %+v", alive)
		}
	}

	runtime := defaultConnectionRuntime()
	runtime.observer = &observer
	connection := antigravityDispatchServe(t, relay, newDispatchWakeChannel(),
		newSharedCredentials(credentialEndpointResult{err: errors.New("no credentials")}), runtime)
	defer connection.finish(t)
	// The agent expects nothing more, so only the process can refuse.
	relay.Write(func(owner *DurableRelay) {
		next := relayStagedSnapshot(&owner.snapshot)
		next.RecordParkAnswer("")
		rtNoErr(owner.commitSnapshot(next))
	})
	ordinal, refused := parkAnswer(t, relay, "after-restart", connection.exchange(t, core.RelayRequestEnvelope{
		RequestID: "after-restart", ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestReserveIdle{CommandID: "after-restart", Park: &core.IdleParkTerms{}},
	}))
	if ordinal != nil || !strings.Contains(refused, "still running") || parkHasBarrier(relay) {
		t.Fatalf("ordinal %v, refused %q", ordinal, refused)
	}
}
