// Port of the tests in mj-worker/src/worker_runtime/subagents/replies.rs.

//go:build unix || windows

package worker

import (
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A reply's body goes once the caller is gone and the daemon has acknowledged
// the completion, in either order. The caller leaving never deletes it, so a
// repeat of the request gets the first answer until then; when the daemon was
// first, its next connection acknowledges the completion again.
func TestReplyRetirementRequiresBothReceiptsAndSurvivesReopen(t *testing.T) {
	for _, callerFirst := range []bool{false, true} {
		directory := t.TempDir()
		endpoint, err := SubagentEndpointOpen(directory)
		subagentsMust(t, err)
		request := core.SubagentToolRequest{RequestID: "durable-operation", CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}}
		_, err = endpoint.enqueue(request)
		subagentsMust(t, err)
		result := core.SubagentToolResult{
			RequestID:     request.RequestID,
			CompletedAtMs: 2,
			IsError:       false,
			Message:       strings.Repeat("reply", 20_000),
		}
		ids := []string{request.RequestID}
		_, err = endpoint.Complete(result)
		subagentsMust(t, err)
		if callerFirst {
			endpoint.callerLeft(request.RequestID)
		} else {
			subagentsMust(t, endpoint.acknowledgeReplies(ids))
			if _, err := os.Stat(endpoint.resultPath(request.RequestID)); err != nil {
				t.Fatalf("a waiting caller lost its reply: %v", err)
			}
			endpoint.callerLeft(request.RequestID)
		}
		endpoint, err = SubagentEndpointOpen(directory)
		subagentsMust(t, err)
		cached, err := endpoint.enqueue(request)
		subagentsMust(t, err)
		if cached == nil || *cached != result {
			t.Fatalf("cached = %v", cached)
		}
		duplicate := result
		duplicate.Message = "duplicate must not replace the reply"
		_, err = endpoint.Complete(duplicate)
		subagentsMust(t, err)
		cached, err = endpoint.enqueue(request)
		subagentsMust(t, err)
		if cached == nil || *cached != result {
			t.Fatalf("cached = %v", cached)
		}
		connection := defaultSubagentFeed()
		page, err := connection.Poll(endpoint, nil)
		subagentsMust(t, err)
		_, err = connection.Poll(endpoint, &page.Sequence)
		subagentsMust(t, err)
		if _, err := os.Stat(endpoint.resultPath(request.RequestID)); err == nil {
			t.Fatal("an acknowledged reply body is retired")
		}
		endpoint, err = SubagentEndpointOpen(directory)
		subagentsMust(t, err)
		retired, err := endpoint.enqueue(request)
		subagentsMust(t, err)
		if retired == nil || !strings.Contains(retired.Message, "already completed") {
			t.Fatalf("retired = %v", retired)
		}
		if queued, _ := endpoint.snapshot(); len(queued) != 0 {
			t.Fatal("a retired reply must never requeue the operation")
		}
	}
}
