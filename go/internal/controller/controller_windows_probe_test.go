package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"testing"
)

func TestSuspensionReopenRejectsWindowsUnboundEvidence(t *testing.T) {
	failure := &core.WorkerHarnessStartupFailure{Message: "harness unavailable"}
	exit := &workerstaging.WorkerExitRecord{Reason: "old failure", HarnessStartupFailure: failure}
	disconnected := sessionruntime.NewRelayTransportDead("disconnected")
	for _, holder := range []string{"held", "free", "missing", "unknown"} {
		probe := &workerstaging.WorkerProbe{Holder: holder, Pids: []uint32{}, Exit: exit}
		if got := suspensionReopenFailure(probe, disconnected); got != nil {
			t.Fatalf("%s reopened from unbound evidence: %+v", holder, got)
		}
	}
	posix := &workerstaging.WorkerProbe{Pids: []uint32{}, Exit: exit}
	if got := suspensionReopenFailure(posix, disconnected); got == nil {
		t.Fatal("POSIX proven failure no longer reopens")
	}
}
