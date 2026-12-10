// A managed Codex child's new session is titled with its task name
// before its first prompt; a bridge that refuses the rename does not
// fail the session, and one that never answers it does not block the
// prompt either.

package worker

import (
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type codexRenameRecord struct {
	mu               sync.Mutex
	initializeParams map[string]any
	renameParams     map[string]any
	initializeSeen   bool
	renameSeen       bool
}

func (r *codexRenameRecord) snapshot() (initializeParams, renameParams map[string]any, initializeSeen, renameSeen bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.initializeParams, r.renameParams, r.initializeSeen, r.renameSeen
}

// codexRenameBridge is a scripted Codex bridge: it answers initialize
// and session/new, records any _session/rename (answering it, rejecting
// it as an older bridge would, or never answering it at all), answers
// every other request empty, and ends prompts at once.
func codexRenameBridge(t *testing.T, stream io.ReadWriter, observed chan<- string, record *codexRenameRecord, rejectRename, answerRename bool) {
	bridge := acpTestsBridge(stream)
	for {
		request, ok := bridge.next(t)
		if !ok {
			return
		}
		method, _ := request["method"].(string)
		if method == "" {
			continue
		}
		observed <- method
		if method == "_session/rename" && !answerRename {
			record.mu.Lock()
			record.renameParams, _ = request["params"].(map[string]any)
			record.renameSeen = true
			record.mu.Unlock()
			continue
		}
		id := request["id"]
		params, _ := request["params"].(map[string]any)
		var response any
		switch method {
		case "initialize":
			record.mu.Lock()
			record.initializeParams = params
			record.initializeSeen = true
			record.mu.Unlock()
			response = acpTestsResult(id, map[string]any{"protocolVersion": 1})
		case "session/new":
			response = acpTestsResult(id, map[string]any{
				"sessionId": "scripted",
				"modes": map[string]any{
					"currentModeId": "default",
					"availableModes": []any{
						map[string]any{"id": "default", "name": "Default"},
						map[string]any{"id": "auto", "name": "Auto"},
						map[string]any{"id": "agent", "name": "Agent"},
					},
				},
			})
		case "_session/rename":
			record.mu.Lock()
			record.renameParams = params
			record.renameSeen = true
			record.mu.Unlock()
			if rejectRename {
				response = map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error":   map[string]any{"code": -32601, "message": "method not found"},
				}
			} else {
				response = acpTestsResult(id, map[string]any{})
			}
		case "session/prompt":
			response = acpTestsResult(id, map[string]any{"stopReason": "end_turn"})
		default:
			response = acpTestsResult(id, map[string]any{})
		}
		if !bridge.send(response) {
			return
		}
	}
}

func TestANewCodexChildSessionIsTitledBeforeItsFirstPrompt(t *testing.T) {
	for _, check := range []struct {
		name         string
		reject       bool
		answerRename bool
	}{
		{name: "accepted", answerRename: true},
		{name: "rejected rename is fail-open", reject: true, answerRename: true},
		// A bridge that never answers the rename must not hold startup:
		// the first prompt still follows the rename frame.
		{name: "unanswered rename does not block the prompt"},
	} {
		t.Run(check.name, func(t *testing.T) {
			client, bridgeStream := acpTestsDuplex(64 * 1024)
			observed := make(chan string, 256)
			record := &codexRenameRecord{}
			go codexRenameBridge(t, bridgeStream, observed, record, check.reject, check.answerRename)
			defer func() {
				if err := bridgeStream.Close(); err != nil {
					t.Logf("close fake bridge stream: %v", err)
				}
			}()
			requests := newCommandChannel(4)
			eventsQueue := newRuntimeEventQueue(64)
			spec := acpTestsSpec(core.HarnessKindCodex, "scripted", acpTestsCurrentDir(t))
			spec.ManagedSubagent = true
			taskName := "fix the parser"
			spec.TaskName = &taskName
			driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
			defer driver.abort()
			sendTestCommand(requests, acpTestsPromptRequest("prompt-1", "build it"))
			var methods []string
			deadline := time.After(5 * time.Second)
			for !slices.Contains(methods, "session/prompt") {
				select {
				case method := <-observed:
					methods = append(methods, method)
				case <-deadline:
					t.Fatalf("the prompt must reach the bridge; methods so far %v", methods)
				}
			}
			renameAt := slices.Index(methods, "_session/rename")
			promptAt := slices.Index(methods, "session/prompt")
			if renameAt < 0 || promptAt < 0 || renameAt > promptAt {
				t.Fatalf("methods %v: rename must precede the first prompt", methods)
			}
			initializeParams, renameParams, initializeSeen, renameSeen := record.snapshot()
			if !initializeSeen || !renameSeen {
				t.Fatalf("initialize seen %v, rename seen %v", initializeSeen, renameSeen)
			}
			if got, _ := renameParams["sessionId"].(string); got != "scripted" {
				t.Fatalf("rename sessionId %q, params %v", got, renameParams)
			}
			if got, _ := renameParams["title"].(string); got != "fix the parser" {
				t.Fatalf("rename title %q, params %v", got, renameParams)
			}
			// The bridge only enables _session/rename for a client that
			// declared the sessionIndex AIR capability.
			capabilities, _ := acpTestsGet(initializeParams, "clientCapabilities", "_meta", "jetbrains", "air", "capabilities").([]any)
			if !slices.ContainsFunc(capabilities, func(value any) bool { return value == "sessionIndex" }) {
				t.Fatalf("initialize capabilities %v lack sessionIndex", capabilities)
			}
		})
	}
}
