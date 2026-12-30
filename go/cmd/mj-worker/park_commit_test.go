//go:build unix

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// parkingDaemon is one relay connection to a real worker, as the daemon that
// parks its session holds it.
type parkingDaemon struct {
	net.Conn
	lines *bufio.Reader
}

func (p *parkingDaemon) ask(t *testing.T, id string, request core.RelayRequest) core.RelayResponsePayload {
	t.Helper()
	data, err := json.Marshal(core.RelayRequestEnvelope{RequestID: id, ProtocolVersion: core.RelayProtocolVersion, Request: request})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.SetDeadline(time.Now().Add(ioTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Write(append(data, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := p.lines.ReadString('\n')
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	var response core.RelayResponseEnvelope
	if err := json.Unmarshal([]byte(line), &response); err != nil {
		t.Fatal(err)
	}
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("%s answered %#v", id, response.Body)
	}
	return ok.Payload
}

// The daemon that parks a session can go away between the worker's agreement
// and its stop. The worker takes no work any more, so it must not stay. While
// the daemon's connection is open it does stay, because the daemon's stop also
// ends processes that only a running worker can still name. When it ends itself
// it runs that stop on itself, although an upgrade replaced its program. Its
// harness left two processes here in sessions of their own, without the marker
// of the Mjolnir session, which macOS can hide from the worker. One of them
// cleans up when it is asked to end, so it must be asked before it is killed.
func TestAWorkerThatAgreedToAParkEndsOnlyWhenNobodyIsLeftToStopIt(t *testing.T) {
	testParkedWorkerEnds(t, false)
}

// A stop asks the worker and its harness to end at the same time, so the worker
// can notice the harness's end first. It has closed its journal by then, and
// must neither fail on that nor end before it is stopped.
//
// Hard-won: #1187: a parked worker failed when its harness ended before it.
func TestAWorkerThatAgreedToAParkOutlivesItsHarness(t *testing.T) {
	testParkedWorkerEnds(t, true)
}

// testParkedWorkerEnds ends the harness before the stop when harnessEndsFirst.
// Nobody can tell whose the processes it detached are then, so only the worker
// is checked.
func testParkedWorkerEnds(t *testing.T, harnessEndsFirst bool) {
	t.Helper()
	temp := core.ShortTempDir(t)
	root := filepath.Join(temp, "worker")
	script, detachedPid := filepath.Join(temp, "bridge.py"), filepath.Join(temp, "detached.pid")
	cleaner, cleaned := filepath.Join(temp, "cleaner"), filepath.Join(temp, "cleaned")
	if err := os.WriteFile(script, []byte(`import json, os, subprocess, sys, time
cleaner = """import os, signal, sys
def end(*_):
    open("cleaned", "w").close()
    sys.exit(0)
signal.signal(signal.SIGTERM, end)
with open("cleaner", "w") as file:
    file.write(str(os.getpid()))
while True:
    signal.pause()
"""
environment = {name: value for name, value in os.environ.items() if name != "MJ_SESSION_ID"}
detached = subprocess.Popen(["sleep", "600"], start_new_session=True, env=environment,
                            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
subprocess.Popen([sys.executable, "-c", cleaner],
                 cwd=os.path.dirname(sys.argv[1]), start_new_session=True, env=environment,
                 stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
with open(sys.argv[1] + ".new", "w") as file:
    file.write(f"{detached.pid} {os.getpid()}")
os.rename(sys.argv[1] + ".new", sys.argv[1])
# A process that starts within a clock tick of the session's opening counts as
# the agent's work, which forbids the park.
time.sleep(0.2)
for line in sys.stdin:
    request = json.loads(line)
    if request.get("id") is None:
        continue
    result = {"initialize": {"protocolVersion": 1, "agentCapabilities": {}},
              "session/new": {"sessionId": "parked-session", "modes": {"currentModeId": "default",
                              "availableModes": [{"id": "default", "name": "Default"}]}}}.get(request.get("method"), {})
    print(json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": result}), flush=True)
`), 0o600); err != nil {
		t.Fatal(err)
	}
	harnessHome := filepath.Join(temp, "harness-home")
	if err := os.MkdirAll(harnessHome, 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(temp, "launch.json")
	writeJSON(t, config, map[string]any{
		"session_id": stopTestSession, "harness": "claude",
		"bridge_command": "python3", "bridge_args": []string{script, detachedPid},
		"environment": map[string]any{}, "target_environment": map[string]any{"MJ_INSTANCE": "qa-park-commit"},
		"cwd": temp, "execution_policy": "configured_approvals", "harness_home": harnessHome,
	})
	stageWorkers(t, root)
	t.Cleanup(func() {
		if t.Failed() {
			log, _ := os.ReadFile(filepath.Join(root, "worker.log"))
			t.Logf("worker log: %s", log)
		}
	})
	program := filepath.Join(temp, "mj-worker")
	installWorker := func() {
		t.Helper()
		data, err := os.ReadFile(workerExecutable)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(program+".new", data, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(program+".new", program); err != nil {
			t.Fatal(err)
		}
	}
	installWorker()
	running := executeInBackground(core.NewCommandSpec(program, publishTestLaunch(t, root, config)), 3*ioTimeout)
	t.Cleanup(func() {
		// Nothing is left to stop unless the test failed.
		if _, err := runControlScript(core.NewBoundedProcessExecutor(ioTimeout), targets.StopWorkerDaemonScript(root)); err != nil {
			t.Errorf("stop the worker: %v", err)
		}
	})
	var result executed
	received := false
	alive := func(step string) {
		t.Helper()
		if finished(running, &result, &received) {
			log, _ := os.ReadFile(filepath.Join(root, "worker.log"))
			t.Fatalf("the worker ended %s: %v %s; log: %s", step, result.err, result.output.Stderr, log)
		}
	}
	until := func(step string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(ioTimeout); !done(); time.Sleep(20 * time.Millisecond) {
			alive(step)
			if time.Now().After(deadline) {
				t.Fatalf("timed out %s", step)
			}
		}
	}
	connect := func() *parkingDaemon {
		var connection net.Conn
		until("before it served", func() (ok bool) {
			var err error
			connection, err = net.Dial("unix", filepath.Join(root, "control.sock"))
			return err == nil
		})
		return &parkingDaemon{Conn: connection, lines: bufio.NewReader(connection)}
	}
	daemon := connect()
	defer daemon.Close()
	waitFor(t, detachedPid)
	body, err := os.ReadFile(detachedPid)
	if err != nil {
		t.Fatal(err)
	}
	var detached, harness int
	if _, err := fmt.Sscan(string(body), &detached, &harness); err != nil {
		t.Fatal(err)
	}
	cleanup(t, []int{detached}, []string{cleaner})
	until("before it was reserved", func() bool {
		reservation, _ := daemon.ask(t, "reserve", core.RelayRequestReserveIdle{CommandID: "park-command", Park: &core.IdleParkTerms{}}).(core.RelayResponsePayloadIdleReservation)
		return reservation.Ordinal != nil
	})
	var cleanerPid uint32
	until("before the cleaner named itself", func() bool {
		// The file exists before its text does.
		text, err := os.ReadFile(cleaner)
		if err != nil {
			return false
		}
		_, err = fmt.Sscan(string(text), &cleanerPid)
		return err == nil
	})
	var cut *core.RelayCursor
	until("before the reservation was ready", func() bool {
		status, _ := daemon.ask(t, "status", core.RelayRequestStatus{}).(core.RelayResponsePayloadStatus)
		cut = status.State.CheckpointReady
		return cut != nil
	})
	agreed := daemon.ask(t, "commit", core.RelayRequestRequestQuiesce{Park: true, Operation: "park-command", BarrierCommandID: "park-command", Expected: *cut})
	if _, ok := agreed.(core.RelayResponsePayloadQuiesceAccepted); !ok {
		t.Fatalf("the worker did not agree: %#v", agreed)
	}
	// The end of another connection is not the end of the park.
	other := connect()
	other.ask(t, "other", core.RelayRequestStatus{})
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if harnessEndsFirst {
		if err := syscall.Kill(harness, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	alive("while the daemon could still stop it")
	if !harnessEndsFirst && !client.ProcessIsAlive(uint32(detached)) {
		t.Fatal("the detached process ended before the worker did")
	}
	installWorker()
	if err := daemon.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case result = <-running:
	case <-time.After(ioTimeout):
		t.Fatal("the worker stayed although nobody was left to stop it")
	}
	if result.err != nil || result.output.Status != 0 {
		log, _ := os.ReadFile(filepath.Join(root, "worker.log"))
		t.Fatalf("exit %v %s; log: %s", result.err, result.output.Stderr, log)
	}
	if harnessEndsFirst {
		acquireAndRelease(t, root)
		return
	}
	// The worker's stop goes on after the worker has exited, and the cleaner
	// needs a moment to act on its TERM, so wait for both to end.
	for deadline := time.Now().Add(ioTimeout); client.ProcessIsAlive(uint32(detached)) || client.ProcessIsAlive(cleanerPid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a detached process of the session outlived its worker")
		}
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Errorf("the other detached process was not asked to end before it was killed: %v", err)
	}
	acquireAndRelease(t, root)
}
