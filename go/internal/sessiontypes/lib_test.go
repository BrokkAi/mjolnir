// Port of mj-session-types/src/lib.rs (its `cfg(test)` part).

package sessiontypes

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust: `#[cfg(test)] mj_core::enable_test_fixtures_on_startup!();`.
func init() { core.EnableTestFixtures() }

// The reason is attached without the operation that failed: a Close (a
// parent agent's MCP close, for example) and a temporary stop carry the same
// reasons as Suspend. Its words must be true for all of them (#2874).
func TestLifecycleFailureReasonWordsNameNoOperation(t *testing.T) {
	for reason := LifecycleFailureReasonWorkerContact; reason <= LifecycleFailureReasonHarnessUnavailable; reason++ {
		if words := reason.Words().English(); strings.Contains(strings.ToLower(words), "suspen") {
			t.Errorf("reason %d names Suspend: %q", int(reason), words)
		}
	}
}
