package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// failFirstStop stands in for the installed worker program: its first stop
// fails without touching the worker, as when the target refuses one command.
// Everything else is the real program.
const failFirstStop = `#!/bin/sh
if [ "$1 $2" = "worker stop" ] && [ "$3" != "--help" ] && [ ! -e "$0.stop-failed" ]; then
    : > "$0.stop-failed"
    echo "the first stop fails" >&2
    exit 1
fi
exec "$0.real" "$@"
`

// The worker agrees to a park, its stop fails, and nobody is left to stop it:
// it ends itself under a record that still says running. Recovery owns dead
// workers, so the session must not stay like that, and it must answer again.
func TestASessionRecoversWhenTheStopOfItsParkFails(t *testing.T) {
	t.Parallel()
	session := startStandInSession(t, "park-stop-failure", "\n[advanced]\nidle_park_after_minutes = 1\n", nil)
	program := filepath.Join(session.workerRoot, "hel")
	if err := os.Rename(program, program+".real"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, program, []byte(failFirstStop), 0o755)

	// The daemon looks for sessions that were idle for a minute once a minute,
	// and a refused attempt waits another minute or more.
	waitUntil(t, time.Now().Add(3*localSessionWait), 100*time.Millisecond, func() bool {
		return exists(program + ".stop-failed")
	}, "the session was not parked")
	waitUntil(t, time.Now().Add(localSessionWait), 50*time.Millisecond, func() bool {
		return !client.ProcessIsAlive(session.pid)
	}, "the worker %d agreed to a park, was not stopped, and stayed", session.pid)
	first := session.pid

	settled := ""
	waitUntil(t, time.Now().Add(localSessionWait), 100*time.Millisecond, func() bool {
		state, idle, _ := session.view()
		if state == "parked" {
			settled = "parked"
			return true
		}
		if state != "running" || !idle {
			return false
		}
		body, err := os.ReadFile(filepath.Join(session.workerRoot, core.WorkerStartupFile))
		var record struct {
			Pid uint32 `json:"pid"`
		}
		if err != nil || json.Unmarshal(body, &record) != nil || record.Pid == 0 || record.Pid == first || !client.ProcessIsAlive(record.Pid) {
			return false
		}
		settled = "running"
		return true
	}, "nobody recovered the session after its worker ended")
	t.Logf("recovery left the session %s", settled)

	output := session.mj("prompt", "--session", session.ID, "--timeout", "180", "--json", "are you there")
	var waited struct {
		Outcome      string  `json:"outcome"`
		FinalMessage *string `json:"final_message"`
	}
	if err := json.Unmarshal(output.Stdout, &waited); err != nil || waited.Outcome != "finished" || waited.FinalMessage == nil ||
		!strings.Contains(*waited.FinalMessage, standInReplyPrefix+"are you there") {
		t.Fatalf("the recovered session did not answer: %v, %s\n%s\n%s", err, output.Status, output.Stdout, output.Stderr)
	}
	session.pid = workerPID(t, session.workerRoot)
}
