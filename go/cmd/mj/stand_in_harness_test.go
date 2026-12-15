// A stand-in harness: this test binary, installed under a harness's program
// name, answers the Agent Client Protocol as a harness's ACP server does,
// enough for a real worker to open a session and run a prompt.

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// standInHarnessProgram is the program a session's worker starts for the
// stand-in: Kimi Code, run from the isolated managed cache seeded by the test.
const standInHarnessProgram = "kimi"

// standInReplyPrefix starts the stand-in's answer to every prompt, which
// then repeats the prompt.
const standInReplyPrefix = "stand-in reply: "

// runningAsStandInHarness is whether this process was started as the
// stand-in harness rather than as the test binary.
func runningAsStandInHarness() bool {
	name := strings.ToLower(filepath.Base(os.Args[0]))
	return strings.TrimSuffix(name, ".exe") == standInHarnessProgram
}

// serveStandInHarness answers ACP requests on input, one JSON-RPC message per
// line, until input ends, and returns the process's exit status.
func serveStandInHarness(input io.Reader, output io.Writer) int {
	encoder := json.NewEncoder(output)
	send := func(message map[string]any) bool {
		message["jsonrpc"] = "2.0"
		return encoder.Encode(message) == nil
	}
	lines := bufio.NewScanner(input)
	lines.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for lines.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"prompt"`
			} `json:"params"`
		}
		if err := json.Unmarshal(lines.Bytes(), &request); err != nil {
			fmt.Fprintf(os.Stderr, "stand-in harness: unreadable message: %v\n", err)
			return 1
		}
		// A notification (such as session/cancel) has no answer, and neither
		// does a response to a request of ours.
		if len(request.ID) == 0 || request.Method == "" {
			continue
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"loadSession": true},
				"authMethods":       []any{},
			}
		case "session/new":
			result = map[string]any{"sessionId": "stand-in-session"}
		case "session/prompt":
			var text []string
			for _, block := range request.Params.Prompt {
				if block.Type == "text" {
					text = append(text, block.Text)
				}
			}
			promptText := strings.Join(text, " ")
			if path, found := strings.CutPrefix(promptText, "write-file "); found {
				path = strings.TrimSpace(path)
				if path == "" || filepath.IsAbs(path) || strings.Contains(path, "..") {
					fmt.Fprintf(os.Stderr, "stand-in harness: invalid write-file path %q\n", path)
					return 1
				}
				if err := os.WriteFile(path, []byte("changed by stand-in\n"), 0o666); err != nil {
					fmt.Fprintf(os.Stderr, "stand-in harness: write-file %s: %v\n", path, err)
					return 1
				}
			}
			if !send(map[string]any{
				"method": "session/update",
				"params": map[string]any{
					"sessionId": request.Params.SessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": standInReplyPrefix + strings.Join(text, " ")},
					},
				},
			}) {
				return 1
			}
			result = map[string]any{"stopReason": "end_turn"}
		default:
			// session/load, session/set_mode, session/set_model and the
			// rest succeed with nothing to say.
			result = map[string]any{}
		}
		if !send(map[string]any{"id": request.ID, "result": result}) {
			return 1
		}
	}
	if err := lines.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "stand-in harness: read: %v\n", err)
		return 1
	}
	return 0
}
