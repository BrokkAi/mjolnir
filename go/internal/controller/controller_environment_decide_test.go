// Decisions of the retained environment from its facts.

package controller

import (
	"errors"
	"fmt"
	"testing"
)

// The lifecycle asks whether a worker runs; a preflight cannot, so it decides
// both ways and trusts only what they agree on.
func TestResumeEnvironmentDecisionsAgreeWithoutLiveness(t *testing.T) {
	for _, recovery := range []string{"partial", "checkout-partial", "recoverable", "nothing", "absent", "garbage"} {
		for _, checkout := range []bool{false, true} {
			for _, native := range []bool{false, true} {
				for _, engine := range []bool{false, true} {
					for _, nativeSession := range []bool{false, true} {
						name := fmt.Sprintf("recovery=%s checkout=%v native=%v engine=%v nativeSession=%v", recovery, checkout, native, engine, nativeSession)
						nativeAsked := 0
						facts := &resumeFacts{
							checkout:      checkout,
							recovery:      recovery,
							engine:        engine,
							nativeSession: nativeSession,
							nativeHome:    func() (bool, error) { nativeAsked++; return native, nil },
						}
						live, liveErr := decideResumeEnvironment(true, facts)
						if liveErr != nil || nativeAsked != 0 {
							t.Fatalf("%s: a live worker's decision = %v, %v after %d native lookups", name, live, liveErr, nativeAsked)
						}
						dead, deadErr := decideResumeEnvironment(false, facts)
						if recovery == "garbage" {
							// Only a live worker never reads the recovery answer.
							if deadErr == nil {
								t.Fatalf("%s: an unreadable recovery answer decided %v", name, dead)
							}
							continue
						}
						if deadErr != nil {
							t.Fatalf("%s: %v", name, deadErr)
						}
						if nativeAsked > 1 {
							t.Fatalf("%s: the native home was asked %d times", name, nativeAsked)
						}
						if placementOf(dead) == resumePlacementAbsent && engine {
							t.Fatalf("%s: a container's environment is never absent", name)
						}
						// Liveness decides only a target holding nothing at all.
						nothingRetained := !checkout && !native && !engine && (recovery == "nothing" || recovery == "absent")
						if differs := placementOf(live) != placementOf(dead); differs != nothingRetained {
							t.Fatalf("%s: live %v and dead %v differ=%v, want %v", name, live, dead, differs, nothingRetained)
						}
						if nothingRetained && (placementOf(live) != resumePlacementRepairMissingCheckout || placementOf(dead) != resumePlacementAbsent) {
							t.Fatalf("%s: live %v, dead %v", name, live, dead)
						}
					}
				}
			}
		}
	}
	// A native home that cannot be read decides nothing, whatever the worker does.
	failing := &resumeFacts{recovery: "nothing", nativeHome: func() (bool, error) { return false, errors.New("unreadable") }}
	if _, err := decideResumeEnvironment(false, failing); err == nil {
		t.Fatal("an unreadable native home decided")
	}
}
