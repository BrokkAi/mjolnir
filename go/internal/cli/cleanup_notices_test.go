package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestCleanupNotices(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_CLEANUP_NOTICES") {
		return
	}
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	// ConnectOrStart needs a current store. The orphan has no session row.
	session := store.CheckpointTestSession("unrelated")
	check(t, store.SaveSessionTo(store.DatabasePath(), &session))

	const warning = "private files\x1b[2J removed"
	const move = "/api/v1/sessions/abc/move-sources"
	const destroy = "/api/v1/recovery/destroy"
	for _, cmd := range []struct{ name, args, path, body, stdout string }{
		{"move", "move-sources --session abc --cleanup op --yes", move, "[]", "[]\n"},
		{"destroy", "recover destroy --session abc --target local --confirm abc", destroy, "{}", "destroyed orphan worker resource \"abc\"\n"},
		{"list", "move-sources --session abc", move, "[]", "[]\n"},
	} {
		cases := []string{"success", "late-error", "feed-unavailable", "feed-lost"}
		if cmd.name == "list" {
			cases = cases[:1]
		}
		for _, result := range cases {
			t.Run(cmd.name+"/"+result, func(t *testing.T) {
				var calls, reads atomic.Int32
				mux := http.NewServeMux()
				mux.HandleFunc("POST "+cmd.path, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					if result == "late-error" {
						http.Error(w, "late failure", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(cmd.body))
				})
				mux.HandleFunc("POST /api/v1/runtime/changes", func(w http.ResponseWriter, r *http.Request) {
					reads.Add(1)
					if result == "feed-unavailable" || result == "feed-lost" && calls.Load() > 0 {
						http.Error(w, "feed unavailable", http.StatusInternalServerError)
						return
					}
					notices := []wiretypes.RuntimeNotice{{ID: 1, SessionID: "abc", Text: "old"}}
					if calls.Load() > 0 {
						notices = append(notices,
							wiretypes.RuntimeNotice{ID: 2, SessionID: "abc", Text: warning},
							wiretypes.RuntimeNotice{ID: 3, SessionID: "other", Text: "other"})
					}
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(wiretypes.RuntimeFrame{
						Kind:       wiretypes.RuntimeFrameSnapshot,
						Cursor:     wiretypes.RuntimeCursor{Incarnation: "test", Sequence: uint64(len(notices))},
						Projection: &wiretypes.RuntimeProjection{Metadata: wiretypes.RuntimeMetadata{Notices: notices}},
					}); err != nil {
						t.Error(err)
					}
				})
				api := httptest.NewServer(withAPIVersion(mux))
				t.Cleanup(api.Close)
				serveMetadataControl(t, api.Listener)
				parsed := mustParse(t, strings.Fields(cmd.args)...)
				var runErr error
				var stdout string
				stderr := capture(t, &os.Stderr, func() error {
					stdout = captureStdout(t, func() error {
						runErr = runCommand(t.Context(), parsed, nil, false, nil, DaemonHooks{})
						return nil
					})
					return nil
				})
				want := cmd.stdout
				if result == "late-error" {
					want = ""
					if runErr == nil || !strings.Contains(runErr.Error(), "late failure") {
						t.Errorf("lost RPC error: %v", runErr)
					}
				} else if runErr != nil {
					t.Error(runErr)
				}
				if stdout != want || calls.Load() != 1 {
					t.Errorf("stdout %q, want %q, calls %d", stdout, want, calls.Load())
				}
				switch {
				case cmd.name == "list":
					if reads.Load() != 0 || stderr != "" {
						t.Errorf("list read feed %d times, stderr %q", reads.Load(), stderr)
					}
				case result == "feed-unavailable" || result == "feed-lost":
					if !strings.Contains(stderr, "feed unavailable") {
						t.Errorf("missing feed error in stderr %q", stderr)
					}
				default:
					if want := core.SanitizeTerminalText(warning) + "\n"; stderr != want {
						t.Errorf("stderr %q, want %q", stderr, want)
					}
				}
			})
		}
	}
}
