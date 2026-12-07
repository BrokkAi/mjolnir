// Port of the inline test module of mj-daemon/src/daemon/startup_followup.rs.

package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Mirrors `validate_identifier` in `mj-worker/src/relay/commands.rs`.
func relayAccepts(commandID string) bool {
	if len(commandID) < 8 || len(commandID) > 128 {
		return false
	}
	for _, character := range commandID {
		isASCIIAlphanumeric := character >= '0' && character <= '9' ||
			character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z'
		if !isASCIIAlphanumeric && character != '-' && character != '_' {
			return false
		}
	}
	return true
}

// Hard-won: 89874f12: the worker rejected colon-delimited startup IDs and retried forever.
func TestStartupStepIdsSatisfyTheWorkerRelayIdentifierRule(t *testing.T) {
	apiStartup, err := core.NewCommandID("api-startup")
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range []string{apiStartup, "subagent-spawn-3d79eb2c70f5f5d16e524b460525d1a7"} {
		for _, key := range []string{"model", "effort", "fast-mode", "prompt"} {
			id := store.StartupStepID(group, key)
			if !relayAccepts(id) {
				t.Fatalf("%s", id)
			}
			if !(strings.HasPrefix(id, group) && strings.HasSuffix(id, key)) {
				t.Fatalf("%s", id)
			}
		}
	}
}
