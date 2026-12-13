package worker

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestOraclePoolFirstQuestionCommandAcceptedByRelay(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "test"))
	key := core.OraclePoolDispatchKey("owner", "request-with-untrusted/slash", 1)
	commandID := core.GeneratedPromptSubagentSpawnID(core.SubagentKindOracle.StartupRequestKey(key))
	submitRelay(relay, commandID, prompt("Question: test"))
	claimed := rtMust(relay.ClaimPendingCommands(true))
	if len(claimed) != 1 || claimed[0].CommandID != commandID {
		t.Fatalf("claimed = %+v", claimed)
	}
}
