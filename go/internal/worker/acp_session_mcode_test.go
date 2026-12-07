// Port of the mcode_restart_tests of mj-worker/src/acp/session.rs.

package worker

import (
	"encoding/json"
	"testing"

	acp "github.com/BrokkAi/acp-go"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func mcodeTestError(data string) *acp.RPCError {
	return &acp.RPCError{Code: rpcCodeInternalError, Message: "Internal error", Data: json.RawMessage(data)}
}

// Hard-won: #1751: a failed MiniMax prompt left its runtime turn active.
func TestMcodeOnlyRestartsForRecoverableFailuresWithoutPendingInput(t *testing.T) {
	busy := mcodeTestError(`{"code":"local_session_busy","retryable":true,"reason":"turn-wait-timeout"}`)
	if !mcodePromptNeedsRestart(core.HarnessKindMcode, busy, false, false) {
		t.Fatal("a retryable stale turn must restart")
	}
	if mcodePromptNeedsRestart(core.HarnessKindMcode, busy, true, false) {
		t.Fatal("pending input must keep the bridge")
	}
	if mcodePromptNeedsRestart(core.HarnessKindMcode, busy, false, true) {
		t.Fatal("a cancelling turn must keep the bridge")
	}
	if mcodePromptNeedsRestart(core.HarnessKindCodex, busy, false, false) {
		t.Fatal("only MiniMax restarts")
	}
	notRetryable := mcodeTestError(`{"code":"local_session_busy","retryable":false,"reason":"turn-wait-timeout"}`)
	if mcodePromptNeedsRestart(core.HarnessKindMcode, notRetryable, false, false) {
		t.Fatal("a stale turn that is not retryable must keep the bridge")
	}
	decisionBlocked := mcodeTestError(`{"code":"local_session_busy","retryable":true,"reason":"turn-awaiting-decision"}`)
	if mcodePromptNeedsRestart(core.HarnessKindMcode, decisionBlocked, false, false) {
		t.Fatal("a turn awaiting a decision must keep the bridge")
	}
	upstream := mcodeTestError(`"MiniMax Code Runtime failed: BYOK provider minimax_api upstream error: terminated"`)
	if !mcodePromptNeedsRestart(core.HarnessKindMcode, upstream, false, false) {
		t.Fatal("an upstream runtime failure must restart")
	}
	restarted := false
	failed := asyncResult[promptAnswer]{err: busy}
	if !mcodeRestartAfterPrompt(core.HarnessKindMcode, failed, false, false, &restarted) {
		t.Fatal("the first stale turn must restart")
	}
	if mcodeRestartAfterPrompt(core.HarnessKindMcode, failed, false, false, &restarted) {
		t.Fatal("a second stale turn in a row must not restart again")
	}
	if mcodeRestartAfterPrompt(core.HarnessKindMcode, asyncResult[promptAnswer]{err: notRetryable}, false, false, &restarted) {
		t.Fatal("a stale turn that is not retryable must not restart")
	}
	if restarted {
		t.Fatal("a failure that is not a stale turn must clear the restart note")
	}
}
