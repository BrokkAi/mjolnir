//go:build !windows

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A startup recovery of an interrupted suspend holds the startup admission,
// and the suspend it starts waits for a drain to end before it takes
// admission back after resumable work; the recovery must not hold the gate
// open while it waits for that suspend (#2759).
func TestStartupSuspendRecoveryLetsAHandoffClose(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := runningPhoneSession(t, ctx)
	reached, resume, remove := hookPair(&suspendAfterAcceptanceTestHook)
	defer remove()
	defer close(resume)
	// As runDaemonRuntime does: each recovery task holds a clone of the
	// startup admission, and the daemon gives up its own once it serves.
	startup, err := core.UpgradeStartupRecovery()
	parkedMust(t, err)
	hold := startup.Clone()
	startup.Release()
	recovered := make(chan error, 1)
	go func() {
		defer hold.Release()
		recovered <- state.recoverSuspension(ctx, core.LatchRelaySession, hold)
	}()
	waitHook(t, reached, "recovered Suspend acceptance")
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	if g.TryClose() {
		t.Fatal("gate closed while the recovered Suspend held admission")
	}
	resume <- struct{}{}
	wait, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	if err := g.WaitForResumableWaiterForTest(wait); err != nil {
		t.Fatalf("the recovered Suspend never waited for the drain: %v, blockers %+v", err, g.Blockers())
	}
	// The Suspend now waits for the drain to end, so nothing that waits for
	// the Suspend may hold the gate open. The upgrading client renews the
	// drain every 250 ms, and so does each refusal here, so on a cycle the
	// Suspend keeps waiting for the whole loop.
	closed := g.TryClose()
	for range 12 {
		if closed {
			break
		}
		time.Sleep(250 * time.Millisecond)
		closed = g.TryClose()
	}
	if !closed {
		asked, ask := context.WithCancel(ctx)
		ask() // Answer at once whether the Suspend is still waiting.
		waiting := g.WaitForResumableWaiterForTest(asked) == nil
		t.Fatalf("handoff blocked after 3s of renewals, Suspend still waiting for the drain: %v, blockers %+v", waiting, g.Blockers())
	}
	select {
	case err := <-recovered:
		if !isUpgradeHandoffRefusal(err) {
			t.Fatalf("recovery after the handoff closed = %v, want the handoff refusal", err)
		}
	case <-ctx.Done():
		t.Fatal("recovery never finished after the handoff closed")
	}
}
