// A stand-in harness: this test binary, installed under a harness's program
// name, answers the Agent Client Protocol as a harness's ACP server does,
// enough for a real worker to open a session and run a prompt.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// standInHarnessProgram is the program a session's worker starts for the
// stand-in: Kimi Code, run from the isolated managed cache seeded by the test.
const standInHarnessProgram = "kimi"

// standInReplyPrefix starts the stand-in's answer to every prompt, which
// then repeats the prompt.
const standInReplyPrefix = "stand-in reply: "

// standInSessionID is the one session the stand-in opens.
const standInSessionID = "stand-in-session"

// recordStandInSession keeps the session's journal where Kimi Code keeps its
// own, under the home the worker gave the harness: an entry in
// session_index.jsonl, and a session directory holding state.json and an
// empty agents/main/wire.jsonl. The worker follows that journal for the
// session's background work. Without it the worker reports the work as
// unknown, and a session whose background work is unknown is not idle.
func recordStandInSession(sessionID string) error {
	if sessionID == "" {
		return errors.New("the request names no session")
	}
	home := os.Getenv("KIMI_CODE_HOME")
	if home == "" {
		return errors.New("the worker gave the harness no KIMI_CODE_HOME")
	}
	if err := os.WriteFile(filepath.Join(home, "stand-in-pids"), []byte(fmt.Sprint(os.Getppid(), " ", os.Getpid())), 0600); err != nil {
		return err
	}
	sessionDir := filepath.Join(home, "sessions", "stand-in", sessionID)
	wireDir := filepath.Join(sessionDir, "agents", "main")
	if err := os.MkdirAll(wireDir, 0o755); err != nil {
		return err
	}
	state, err := json.Marshal(map[string]string{"id": sessionID})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "state.json"), state, 0o644); err != nil {
		return err
	}
	wire, err := os.OpenFile(filepath.Join(wireDir, "wire.jsonl"), os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err := wire.Close(); err != nil {
		return err
	}
	entry, err := json.Marshal(map[string]string{"sessionId": sessionID, "sessionDir": sessionDir})
	if err != nil {
		return err
	}
	entry = append(entry, '\n')
	indexPath := filepath.Join(home, "session_index.jsonl")
	index, err := os.ReadFile(indexPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if bytes.Contains(index, entry) {
		return nil
	}
	file, err := os.OpenFile(indexPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := file.Write(entry); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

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
			if err := recordStandInSession(standInSessionID); err != nil {
				fmt.Fprintf(os.Stderr, "stand-in harness: record the session: %v\n", err)
				return 1
			}
			result = map[string]any{"sessionId": standInSessionID}
		case "session/load":
			// The worker loads the session it opened before; its journal
			// stays, but a home staged anew has none.
			if err := recordStandInSession(request.Params.SessionID); err != nil {
				fmt.Fprintf(os.Stderr, "stand-in harness: record the session: %v\n", err)
				return 1
			}
			result = map[string]any{}
		case "session/prompt":
			var text []string
			for _, block := range request.Params.Prompt {
				if block.Type == "text" {
					text = append(text, block.Text)
				}
			}
			promptText := strings.Join(text, " ")
			if promptText == "start-background-job" {
				// Stay a child of the harness but escape its process group with setsid.
				spec := core.NewCommandSpec("sleep", []string{"300"}).WithoutControllingTerminal()
				job := spec.CaptureCommand(true)
				if err := core.SpawnChild(job); err != nil {
					fmt.Fprintf(os.Stderr, "stand-in harness: start background job: %v\n", err)
					return 1
				}
				if err := os.WriteFile(filepath.Join(os.Getenv("KIMI_CODE_HOME"), "background-pid"), []byte(fmt.Sprint(job.Process.Pid)), 0600); err != nil {
					_ = job.Process.Kill()
					fmt.Fprintf(os.Stderr, "stand-in harness: record background job: %v\n", err)
					return 1
				}
			}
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
