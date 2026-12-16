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
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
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

// SpawnSessionManagerForTest starts a session manager for a test and
// registers a cleanup that synchronously shuts it down and then waits for
// every relay proxy in this process to end. Call it after RelayRootForTest
// (or the test's relay root t.TempDir) so the cleanup runs before the root is
// removed, including when the test fails early.
func SpawnSessionManagerForTest(t testing.TB, ctx context.Context, delegation *DelegationSender, history HistoryExecutor) *SessionManagerChannels {
	t.Helper()
	manager, err := SpawnSessionManagerObserved(ctx, delegation, history)
	if err != nil {
		t.Fatalf("spawn session manager: %v", err)
	}
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := manager.Shutdown.Shutdown(shutdown); err != nil {
			t.Errorf("shut the session manager down: %v", err)
		}
		WaitForRelayProxiesForTest(t)
	})
	return manager
}

// RelayRootForTest returns a temporary relay root and registers a cleanup
// that waits for every relay proxy in this process to end before the root is
// removed, including when the test fails early.
func RelayRootForTest(t testing.TB) string {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() { WaitForRelayProxiesForTest(t) })
	return root
}

// WaitForRelayProxiesForTest waits until every relay proxy and observer this
// process started has ended, reporting an error on t if they outlive a minute.
func WaitForRelayProxiesForTest(t testing.TB) {
	t.Helper()
	ended, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := RelayProxiesEndedForTest(ended); err != nil {
		t.Errorf("relay proxies were still running a minute after the test ended: %v", err)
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
