package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type childListBackend struct{ *FakeBackend }

func (*childListBackend) ListSubagents(context.Context, string) ([]core.SubagentRecord, error) {
	return []core.SubagentRecord{{ChildSessionID: spawnedChild, Kind: core.SubagentKindWorker}}, nil
}

// Every route that looks up one session answers from the daemon's newest view
// when the cached watch does not list the session yet (#3367): exactly as it
// answers when the watch lists it. Only configuration checks read the newest
// view even on a hit (#3379).
// A failed read of that view is a 503 with a fixed text, never "unknown
// session", and a session neither view lists is unknown. The fake does not
// advance the watch, so a route that re-reads the watch after the lookup
// fails here.
func TestASessionMissingFromTheCachedViewIsLookedUpInTheDaemonsNewestView(t *testing.T) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	command, err := core.SerdeJSON(core.RelayCommandApplyQueuedFor{ActivePromptID: "p", QueuedCommandID: "q"})
	if err != nil {
		t.Fatal(err)
	}
	upgrade, err := core.SerdeJSON(core.ContainerUpgradeRequest{Selection: core.ContainerUpgradePreview{SessionID: "session-1", RetainedMounts: []string{}}})
	if err != nil {
		t.Fatal(err)
	}
	const s = "/sessions/session-1"
	for _, route := range []struct {
		method, path, body string
		phone              bool
	}{
		{"GET", s, "", false},
		{"POST", s + "/events", `{"key":"","text":"a"}`, false},
		{"POST", s + "/background-tasks/stop", stopTaskBody, true},
		{"POST", s + "/resume", "{}", false},
		{"GET", s + "/notification-message?holder=session-1&request_id=carded&raised_at_ms=42", "", true},
		{"GET", s + "/notification-message?through=5", "", true},
		{"POST", s + "/attachments", "{}", true},
		{"GET", "/conversations/session-1", "", true},
		{"POST", "/conversations/session-1/read", `{"through":1}`, true},
		{"POST", "/preflight/resume", `{"session_id":"session-1","target_id":"podman"}`, true},
		{"POST", "/moves/prepare", `{"session_id":"session-1","clear_resource_allocation":true}`, true},
		{"GET", s + "/client-state", "", true},
		{"PUT", s + "/draft", `{"draft":"a"}`, true},
		{"GET", s + "/prompt-history", "", true},
		{"POST", "/profiles/select", `{"provider":"OpenAI","move_session_id":"session-1"}`, true},
		{"PATCH", s + "/config", `{"key":"model","value":"test"}`, false},
		{"GET", "/events?session_id=session-1&after_seq=9223372036854775808", "", false},
		{"PUT", s + "/files?path=a.txt", "", false},
		{"GET", s + "/elicitations", "", false},
		{"GET", s + "/history", "", false},
		{"GET", s + "/native-agents/a/history", "", false},
		{"GET", s + "/items/a/detail", "", false},
		{"GET", s + "/native-agents/a/items/a/detail", "", false},
		{"GET", s + "/suspend-preflight", "", false},
		{"POST", s + "/suspend", "{}", false},
		{"POST", s + "/interrupt-turn", "", false},
		{"GET", s + "/review", "", false},
		{"GET", s + "/reviews", "", false},
		{"POST", s + "/queued-prompts/clear", `{"command_id":"id"}`, false},
		{"GET", s + "/container-upgrade", "", false},
		{"POST", s + "/prompt", `{"text":"hello"}`, false},
		{"POST", s + "/message", `{"text":"hello","request_id":"x"}`, false},
		{"POST", s + "/wait", `{"timeout_secs":1}`, false},
		{"POST", s + "/subagents", `{"task_name":"probe","instructions":"say ready"}`, false},
		{"GET", s + "/subagents", "", false},
		{"POST", "/actions", `{"action":"open","session_id":"session-1"}`, true},
		{"POST", s + "/restart", "", false},
		{"POST", s + "/destroy", "{}", false},
		{"POST", s + "/review", "{}", false},
		{"DELETE", s + "/container-upgrade", "", false},
		{"POST", s + "/turn-control", string(command), false},
		{"POST", s + "/container-upgrade", string(upgrade), false},
		{"POST", s + "/elicitations/a", `{"action":"cancel"}`, false},
	} {
		t.Run(route.method+route.path, func(t *testing.T) {
			backend := &FakeBackend{}
			server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
			server.actions.Close()
			server.options.SetSubagentBackend(&childListBackend{backend})
			fresh := server.options.SnapshotRx.Borrow()
			stale := fresh
			stale.Sessions = ViewerSessions{}
			if route.path == s+"/subagents" {
				child := *firstSession(&fresh)
				child.ID = spawnedChild
				fresh.Sessions.Push(child)
			}
			headers := map[string]string{"Authorization": apiBearer["Authorization"], "Content-Type": "application/json"}
			if route.phone {
				headers = map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"}
			}
			var status int
			var body string
			for _, mode := range []string{"control", "stale", "child", "failed", "absent"} {
				if mode == "child" && route.path != s+"/subagents" {
					continue
				}
				cached := stale
				if mode == "control" {
					cached = fresh
				}
				if mode == "child" {
					cached = sampleSnapshot()
				}
				server.snapshotTx.SendReplace(cached)
				server.options.browser.Views = func(*wiretypes.RuntimeCursor) (BrowserViews, error) {
					switch mode {
					case "control":
						if route.path != s+"/resume" && route.path != "/preflight/resume" && route.path != "/moves/prepare" {
							t.Error("read on cache hit")
						}
					case "failed":
						return BrowserViews{}, errors.New("private cause")
					case "absent":
						return BrowserViews{Current: &stale}, nil
					}
					return BrowserViews{Current: &fresh}, nil
				}
				response := request(serve(server.options), route.method, "/api/v1"+route.path, headers, route.body)
				got := strings.TrimSpace(response.Body.String())
				switch mode {
				case "control":
					if response.Code == 404 && strings.Contains(got, "unknown session") {
						t.Fatalf("control: the watch lists the session but the route answered %s", got)
					}
					status, body = response.Code, got
					continue
				case "failed":
					status, body = 503, `{"error":"could not read viewer state"}`
				case "absent":
					status, body = 404, `{"error":"unknown session"}`
				}
				if response.Code != status || got != body {
					t.Errorf("%s: got %d %.130s, want %d %.130s", mode, response.Code, got, status, body)
				}
			}
		})
	}
}

// An interrupt looks its session up before it withdraws a held prompt
// (#3367). When the newest view cannot be read for a session the watch does
// not list yet, it answers 503 and the prompt stays held, so asking again
// once the view can be read withdraws it. A session neither view lists still
// has its held prompt withdrawn.
func TestAnInterruptThatCannotReadItsSessionLeavesTheHeldPromptHeld(t *testing.T) {
	server := apiOptionsWithClientState(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		firstSession(snapshot).Capabilities.InterruptTurn = false
	}, absentPreferencesPath(t), nil)
	fresh := server.options.SnapshotRx.Borrow()
	stale := fresh
	stale.Sessions = ViewerSessions{}
	server.snapshotTx.SendReplace(stale)
	newest, viewErr := &fresh, error(nil)
	server.options.browser.Views = func(*wiretypes.RuntimeCursor) (BrowserViews, error) {
		if viewErr != nil {
			return BrowserViews{}, viewErr
		}
		return BrowserViews{Current: newest}, nil
	}
	app := serve(server.options)
	interrupt := func(want int, wantBody string) {
		t.Helper()
		response := request(app, http.MethodPost, "/api/v1/sessions/session-1/interrupt-turn", apiBearer, "")
		if got := strings.TrimSpace(response.Body.String()); response.Code != want || got != wantBody {
			t.Fatalf("interrupt: %d %s, want %d %s", response.Code, got, want, wantBody)
		}
	}
	withdrawn := func(hold *heldPrompt) bool {
		select {
		case <-hold.withdrawnReady():
			return true
		default:
			return false
		}
	}

	hold := server.options.heldPrompts.hold("session-1")
	defer hold.Close()
	viewErr = errors.New("private capture failure")
	interrupt(http.StatusServiceUnavailable, `{"error":"could not read viewer state"}`)
	if withdrawn(hold) {
		t.Fatal("an interrupt that could not read its session withdrew the held prompt")
	}
	viewErr = nil
	interrupt(http.StatusAccepted, "")
	if !withdrawn(hold) {
		t.Fatal("the interrupt asked again did not withdraw the held prompt")
	}

	unknown := server.options.heldPrompts.hold("session-1")
	defer unknown.Close()
	newest = &stale
	interrupt(http.StatusAccepted, "")
	if !withdrawn(unknown) {
		t.Fatal("an interrupt of an unknown session did not withdraw its held prompt")
	}
}
