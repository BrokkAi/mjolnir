// Port of mj-session-runtime/src/session_manager/stand_in.rs.

// The parent half of the stand-in leased relay: a relay target that runs this
// test binary again as the relay (`worker.ServeLeasedRelay`). mj-daemon's
// tests use it through the `test-support` feature. Unix only.
//
// The test binary serves the relay from `TestLeasedRelayChildServesStdio`
// (lib_test.go), the Go name of the Rust test
// `stand_in_relay::leased_relay_child_serves_stdio`; every test binary that
// starts one defines it.

package sessionruntime

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// LeasedRelayChildTest is the Go test the stand-in child runs; it calls the
// worker's ServeLeasedRelay.
const LeasedRelayChildTest = "TestLeasedRelayChildServesStdio"

// LeasedRelayTarget is a relay target served by this test binary over stdio.
func LeasedRelayTarget(relayRoot string) sessiontypes.RelaySessionTarget {
	// `RelayClient` parses every stdout line as JSON, so the test framework's
	// own progress lines are dropped before they reach the protocol reader.
	script := fmt.Sprintf("\"$0\" -test.run '^%s$' -test.v | grep --line-buffered '^{'", LeasedRelayChildTest)
	executable, err := os.Executable()
	if err != nil {
		panic(fmt.Sprintf("locate the test binary: %v", err))
	}
	spec := core.NewCommandSpec("sh", []string{"-c", script, executable}).WithPurpose("test leased relay")
	spec.Env[core.LeasedRelayRoot] = relayRoot
	if value, ok := os.LookupEnv(core.DropAdmissionOpenReply); ok {
		spec.Env[core.DropAdmissionOpenReply] = value
	}
	return sessiontypes.RelaySessionTarget{
		SessionID:      core.LeasedRelaySession,
		Spec:           spec,
		WorkerRecovery: nil,
		ProjectMemory:  nil,
	}
}

// RegisterLeasedRelaySession registers the session the projection writes to.
// `ApplyProjectionEvent` rejects events for sessions the controller database
// does not know.
func RegisterLeasedRelaySession() {
	err := store.SaveSession(&core.SessionRecord{
		Oracle:             true,
		WorkspaceID:        core.DefaultWorkspaceID,
		ID:                 core.LeasedRelaySession,
		Title:              "leased relay",
		HarnessKind:        core.HarnessKindCodex,
		LastProfile:        "codex",
		BundleID:           "project",
		TargetTemplateID:   "podman",
		AdditionalMounts:   []core.AdditionalMount{},
		State:              core.SessionStateRunning,
		CreatedAt:          "2026-08-12T00:00:00Z",
		UpdatedAt:          "2026-08-12T00:00:00Z",
		ResourceAllocation: nil,
	})
	if err != nil {
		panic(fmt.Sprintf("register the test session: %v", err))
	}
}

// actorClockSkew is how far a test has moved the clock the actor judges a
// legacy worker's harness startup by.
var actorClockSkew atomic.Int64

// actorNow is the actor's clock reading for the legacy harness startup
// deadline.
func actorNow() time.Time {
	return time.Now().Add(time.Duration(actorClockSkew.Load()))
}

// AdvanceActorClockForTest moves the actor's startup-deadline clock forward,
// as `tokio::time::advance` does under a paused clock in the Rust tests. A
// synctest bubble cannot do this here: the relay's pipes and child process
// are not durably blocking, so a bubble holding a connected stand-in relay
// never lets its clock run. The returned function undoes the advance.
func AdvanceActorClockForTest(by time.Duration) (restore func()) {
	actorClockSkew.Add(int64(by))
	return func() { actorClockSkew.Add(-int64(by)) }
}
