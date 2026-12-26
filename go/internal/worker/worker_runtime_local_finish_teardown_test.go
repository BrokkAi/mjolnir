//go:build unix || windows

package worker

import (
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/BrokkAi/acp-go/schema"
)

func TestLocalFinishWriterTeardown(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		name := "cancel pending parent acknowledgement"
		if sealed {
			name = "refuse after join"
		}
		t.Run(name, func(t *testing.T) {
			pair := newWorkerPair(t, peerTestInstance)
			endpoint, relay := localReportChildEndpoint(t, pair)
			writers := endpoint.writers
			step, _ := delayedPeerStep()
			parent := spawnTestPeer(t, pair.parentRoot, peerTestParentID, step)
			if sealed {
				writers.join()
			}
			endpoint.clone().spawnLocalFinish(localReportReportable())
			if !sealed {
				parent.nextAttempt(t)
				writers.join()
			}
			// The last guard queues a detached release. Read behind it, while the
			// parent still withholds its ACK. Neither case may claim delivery.
			relay.Read(func(owner *DurableRelay) {
				if len(owner.locallyReportedFinishes()) != 0 {
					t.Error("recorded delivery without an acknowledgement")
				}
			})
			gate := relay.mutationGate
			gate.mu.Lock()
			defer gate.mu.Unlock()
			if gate.inFlight != 0 {
				t.Errorf("%d mutation(s) still admitted after join", gate.inFlight)
			}
		})
	}
}

func TestTerminalAnnouncementRefusesClosedRelay(t *testing.T) {
	owner := acpTestsRelayCell(t, t.TempDir(), "closed-terminal")
	owner.Close()
	defer runtime.KeepAlive(owner)
	ref := weak.Make(owner)
	events, _ := newRuntimeEventChannel(1)
	driver := bridgeDriver{
		spec:      &LaunchSpec{TerminalOwner: &ref},
		bridgeCtx: t.Context(),
		events:    events,
		terminals: rtMust(NewTerminalRegistry(events)),
	}
	_, err := driver.createTerminal(t.Context(), schema.CreateTerminalRequest{Command: "unused"})
	if err == nil || !strings.Contains(acpErrorDisplay(err), RelayWriterClosed{}.Error()) {
		t.Fatalf("terminal announcement error = %v", err)
	}
}
