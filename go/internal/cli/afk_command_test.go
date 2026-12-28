package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// `mj afk on` and `mj afk off` report the away state the daemon saved, and
// exit without an error, when the runtime feed cannot be read after the save
// (#3267). The stand-in daemon fails the first feed read and answers the
// second with a frame that is not a snapshot.
func TestAfkOnAndOffReportTheSavedStateWhenTheFeedCannotBeRead(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_AFK_FOLLOW_UP_READ") {
		return
	}
	saved := serveAfkStandIn(t)
	for _, step := range []struct {
		command afkCommand
		away    bool
		want    string
	}{
		{afkCommandOn, true, "Operator away: on\n"},
		{afkCommandOff, false, "Operator away: off\n"},
	} {
		var err error
		output := captureStdout(t, func() error {
			err = runDaemonCommand(t.Context(), daemonArgs{command: daemonCommandAfk{command: step.command}})
			return nil
		})
		if err != nil {
			t.Errorf("mj afk exited with %v after the daemon saved away=%t", err, step.away)
		}
		if output != step.want {
			t.Errorf("mj afk printed %q, want %q", output, step.want)
		}
		if got := saved(); len(got) == 0 || got[len(got)-1] != step.away {
			t.Errorf("the daemon saved %v, want it to end with %t", got, step.away)
		}
	}
}

// serveAfkStandIn is a daemon for an isolated child that saves every away
// setting and fails every read of the runtime feed: first with an error,
// then with a frame that is not a snapshot. It returns the settings saved.
func serveAfkStandIn(t *testing.T) func() []bool {
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	// ConnectOrStart checks the recorded daemon against a current store.
	existing := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &existing))
	var mu sync.Mutex
	var saved []bool
	var feedReads int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch request := r.Method + " " + r.URL.Path; request {
		case "PUT /api/v1/operator/away":
			var body struct {
				Away bool `json:"away"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			mu.Lock()
			saved = append(saved, body.Away)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "POST /api/v1/runtime/changes":
			mu.Lock()
			feedReads++
			failed := feedReads%2 == 1
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if failed {
				w.WriteHeader(http.StatusInternalServerError)
				if _, err := io.WriteString(w, `{"error":"runtime feed unavailable"}`); err != nil {
					t.Error(err)
				}
				return
			}
			if _, err := io.WriteString(w, `"ResetRequired"`); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected %s", request)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	serveMetadataControl(t, api.Listener)
	return func() []bool {
		mu.Lock()
		defer mu.Unlock()
		return append([]bool(nil), saved...)
	}
}
