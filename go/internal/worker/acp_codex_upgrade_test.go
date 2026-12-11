package worker

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The request is the bridge's recorded v1 async-questions fixture. In
// particular, the choice and its note both belong to the same answer.
func TestCodexAsyncQuestionAnswerDuringAndAfterTurn(t *testing.T) {
	data, err := os.ReadFile("testdata/acp/codex-async-questions-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		ElicitationRequests []map[string]any `json:"elicitationRequests"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "during", true: "after"}[late], func(t *testing.T) {
			client, stream := acpTestsDuplex(64 * 1024)
			answered := make(chan map[string]any, 1)
			go func() {
				bridge := acpTestsBridge(stream)
				var promptID any
				for {
					req, ok := bridge.next(t)
					if !ok {
						return
					}
					id := req["id"]
					if id == "question" {
						answered <- req
						if !late {
							bridge.send(acpTestsResult(promptID, map[string]any{"stopReason": "end_turn"}))
						}
						continue
					}
					switch req["method"] {
					case "initialize":
						bridge.send(acpTestsResult(id, map[string]any{"protocolVersion": 1}))
					case "session/new":
						bridge.send(acpTestsResult(id, map[string]any{"sessionId": "thread-1", "modes": map[string]any{"currentModeId": "agent", "availableModes": []any{map[string]any{"id": "agent", "name": "Agent"}}}}))
					case "session/set_mode":
						bridge.send(acpTestsResult(id, map[string]any{}))
					case "session/prompt":
						promptID = id
						bridge.send(map[string]any{"jsonrpc": "2.0", "id": "question", "method": "elicitation/create", "params": fixture.ElicitationRequests[0]})
						if late {
							bridge.send(acpTestsResult(id, map[string]any{"stopReason": "end_turn"}))
						}
					}
				}
			}()
			requests := newCommandChannel(4)
			queue := newRuntimeEventQueue(64)
			spec := reloadFallbackSpec(core.HarnessKindCodex)
			spec.ResumeSession = nil
			driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, queue, NewShared[*OpenedSession](nil), false)
			sendTestCommand(requests, acpTestsPromptRequest("first", "question"))
			var form *core.ElicitationRequest
			finished := false
			for form == nil || (late && !finished) {
				event := acpTestsExpectEvent(t, queue.rx, driver, 5*time.Second, "question and prompt arrive", "driver stays open")
				switch event := event.(type) {
				case core.RuntimeEventElicitationRequested:
					form = &event.Request
				case core.RuntimeEventPromptFinished:
					finished = true
				default:
				}
			}
			resolved := make(chan error, 1)
			sendTestCommand(requests, CommandRequestResolveElicitation{ElicitationID: form.ID, Response: core.ElicitationResponse{Action: core.ElicitationResponseAccept, Content: map[string]core.ElicitationValue{"question_0": core.ElicitationValueString("Staging"), "question_0_note": core.ElicitationValueString("but only for now"), "question_1": core.ElicitationValueString("Use the new API")}}, Resolved: resolved})
			if err := acpTestsReceive(t, resolved, ioTimeout, "answer resolves"); err != nil {
				t.Fatal(err)
			}
			answer := acpTestsReceive(t, answered, ioTimeout, "bridge receives answer")
			if acpTestsGet(answer, "result", "content", "question_0") != "Staging" || acpTestsGet(answer, "result", "content", "question_0_note") != "but only for now" || acpTestsGet(answer, "result", "content", "question_1") != "Use the new API" {
				t.Fatalf("answer %#v", answer)
			}
			requests.rx.Close()
			driver.waitBriefly(5 * time.Second)
			driver.abort()
			client.Close()
		})
	}
}

func TestCodexManagedModeUsesHumanApproval(t *testing.T) {
	client, stream := acpTestsDuplex(64 * 1024)
	selected := make(chan any, 1)
	go func() {
		bridge := acpTestsBridge(stream)
		for {
			req, ok := bridge.next(t)
			if !ok {
				return
			}
			id := req["id"]
			switch req["method"] {
			case "initialize":
				bridge.send(acpTestsResult(id, map[string]any{"protocolVersion": 1}))
			case "session/new":
				bridge.send(acpTestsResult(id, map[string]any{"sessionId": "managed", "modes": map[string]any{"currentModeId": "workspace-write", "availableModes": []any{map[string]any{"id": "read-only", "name": "Read-only"}, map[string]any{"id": "workspace-write", "name": "Workspace access"}}}}))
			case "session/set_mode":
				selected <- acpTestsGet(req, "params", "modeId")
				bridge.send(acpTestsResult(id, map[string]any{}))
			}
		}
	}()
	requests := newCommandChannel(4)
	queue := newRuntimeEventQueue(64)
	spec := reloadFallbackSpec(core.HarnessKindCodex)
	spec.ResumeSession = nil
	driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, queue, NewShared[*OpenedSession](nil), false)
	var warning string
	for {
		event := acpTestsExpectEvent(t, queue.rx, driver, 5*time.Second, "managed session starts", "driver stays open")
		switch e := event.(type) {
		case core.RuntimeEventWarning:
			warning = e.Message
		case core.RuntimeEventSessionModesConfigured:
			if string(e.Modes.CurrentModeID) != "workspace-write" {
				t.Fatalf("mode %#v", e.Modes)
			}
			if got := acpTestsReceive(t, selected, ioTimeout, "safe mode selected"); got != "workspace-write" {
				t.Fatalf("mode %v", got)
			}
			if warning == "" {
				t.Fatal("missing fallback warning")
			}
			requests.rx.Close()
			driver.waitBriefly(5 * time.Second)
			driver.abort()
			client.Close()
			return
		default:
		}
	}
}
