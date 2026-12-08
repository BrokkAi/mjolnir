// Port of the tests in mj-build-id/src/lib.rs.

package buildid

import (
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust enables shared test fixtures at test-binary startup
// (enable_test_fixtures_on_startup!); the Go test binary does it here.
// Runtime test hooks stay off unless a test enables them.
func init() { core.EnableTestFixtures() }

func TestTestStartupEnablesTheFallbackIdentityWithoutRuntimeHooks(t *testing.T) {
	if !core.TestFixturesEnabled() {
		t.Fatal("a test binary must enable the shared test fixtures")
	}
	if identity := core.WorkerBuildID(); !strings.HasSuffix(identity, "+"+strings.Repeat("0", 40)) {
		t.Fatalf("worker build id %q is not the fallback test identity", identity)
	}
	if core.TestHooksEnabled() {
		t.Fatal("runtime test hooks are enabled without an opt-in")
	}
}

func TestWorkerBuildStampRejectsMissingOrMismatchedLiteral(t *testing.T) {
	configureWorkerBuildTestIdentity(t)
	wantPanic := "this build carries no worker stamp for " + WorkerBuildID() + "; build it with go/scripts/build.sh"
	cases := []struct {
		name    string
		literal string
	}{
		{name: "empty", literal: ""},
		{name: "mismatched", literal: workerStampPrefix + "wrong\x00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if got := recover(); got != wantPanic {
					t.Fatalf("panic = %v, want %q", got, wantPanic)
				}
			}()
			WorkerBuildStamp(tc.literal)
		})
	}
}

func TestWorkerBuildStampReturnsMatchingLiteral(t *testing.T) {
	configureWorkerBuildTestIdentity(t)
	want := workerStampPrefix + WorkerBuildID() + "\x00"
	if got := WorkerBuildStamp(want); got != want {
		t.Fatalf("WorkerBuildStamp() = %q, want %q", got, want)
	}
}

func configureWorkerBuildTestIdentity(t *testing.T) {
	t.Helper()
	prevRevision := buildRevision
	prevInputs := workerInputsID
	prevResolved := resolved
	t.Cleanup(func() {
		buildRevision = prevRevision
		workerInputsID = prevInputs
		resolved = prevResolved
	})
	buildRevision = strings.Repeat("a", 40)
	workerInputsID = strings.Repeat("b", 40)
	resolved = sync.OnceValue(resolveIdentity)
}
