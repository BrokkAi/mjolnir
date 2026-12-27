package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A change the daemon confirmed is reported as made when a read after it
// fails. For a failed read of the stored metadata, the dashboard keeps the
// mount history and container sizes it had (#3244).
func TestAFailedMetadataReadStillReportsTheSavedChange(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_METADATA_RELOAD") {
		return
	}
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	defer guard.Drop()
	session := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &session))

	const metadataRead = "GET /api/v1/sessions/stored-metadata"
	for _, tc := range []struct {
		name, mutation, response, read, want string
		action                               tui.DashboardAction
		// last is the update that ends the change when nothing has to be
		// read after it; nil when the stored metadata is read.
		last func(dashboardIoUpdate) bool
	}{
		{
			name:     "container settings",
			mutation: "PUT /api/v1/sessions/session-1/container-settings",
			response: `{"preview":null}`,
			read:     metadataRead,
			want:     "Container settings saved for session-; applies when it is next recreated.",
		},
		{
			name:     "target rename",
			mutation: "POST /api/v1/setup/targets/rename",
			response: "null",
			read:     metadataRead,
			want:     "Renamed target podman to local.",
			action:   tui.DashboardActionRenameTarget{OldID: "podman", NewID: "local"},
		},
		{
			name:     "spinner style",
			mutation: "POST /api/v1/terminal/spinner-style",
			response: "null",
			read:     "GET /api/v1/setup/configuration",
			// The rest names the key the person's bindings give the palette.
			want:   "Spinner: wave. ",
			action: tui.DashboardActionSaveSpinnerStyle{Style: core.SpinnerStyleWave},
			last: func(update dashboardIoUpdate) bool {
				_, saved := update.(dashboardIoUpdateSpinnerStyleSaved)
				return saved
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answered := make(chan struct{})
			markAnswered := sync.OnceFunc(func() { close(answered) })
			var saved atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch request := r.Method + " " + r.URL.Path; request {
				case tc.mutation:
					if saved.Swap(true) {
						t.Errorf("repeated %s", request)
					}
					w.Header().Set("Content-Type", "application/json")
					if _, err := io.WriteString(w, tc.response); err != nil {
						t.Error(err)
					}
				case tc.read:
					if !saved.Load() {
						t.Errorf("%s before the change", request)
					}
					// Marked before the answer, so the update it causes
					// always sees the mark.
					markAnswered()
					http.Error(w, "read unavailable", http.StatusInternalServerError)
				default:
					t.Errorf("unexpected %s", request)
					http.NotFound(w, r)
				}
			}))
			defer api.Close()
			serveMetadataControl(t, api.Listener)
			c := noticeOperations()
			size := core.HostContainerSize{Cpus: 6, MemoryBytes: 12 << 30}
			c.controller.State.MountHistory.Insert("project:local", []string{"/work/project"})
			c.controller.State.ContainerSizes.Insert("local", size)
			action := tc.action
			if action == nil {
				d := c.dashboard
				verdicts := core.NewSnapshotMap[string, wiretypes.SessionVerdict]()
				verdicts.Insert("session-1", wiretypes.SessionVerdict{ContainerSettings: wiretypes.SessionOfferReady})
				d.SetSessionVerdicts(verdicts)
				d.FocusSessions()
				d.SelectActiveSession("session-1")
				d.DispatchCommand(tui.CommandIdContainerSettings)
				action = d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
				if _, ok := action.(tui.DashboardActionSaveContainerSettings); !ok {
					t.Fatalf("editor returned %#v", action)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			check(t, applyDashboardAction(ctx, c, action))
			// The edit and refresh can arrive together or in separate updates.
			for done := false; !done; {
				update, ok := c.dashboardIoTx.Recv(ctx)
				if !ok {
					notice, _ := c.dashboard.Notice()
					t.Fatalf("waiting for metadata result with notice %q", notice)
				}
				if _, skip := update.(dashboardIoUpdateMountHistory); skip {
					continue
				}
				// Applying the edit may itself start the read.
				select {
				case <-answered:
					done = true
				default:
					done = tc.last != nil && tc.last(update)
				}
				c.applyDashboardIoUpdate(update)
			}
			if got, _ := c.dashboard.Notice(); got != tc.want && (tc.last == nil || !strings.HasPrefix(got, tc.want)) {
				t.Errorf("notice %q, want %q", got, tc.want)
			}
			if tc.action == nil && c.dashboard.ModalOpen() {
				t.Error("saved container settings editor stayed open")
			}
			if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, []string{"/work/project"}) {
				t.Errorf("mount history changed to %v", got)
			}
			if got, _ := c.controller.State.ContainerSizes.Get("local"); got != size {
				t.Errorf("container size changed to %v", got)
			}
		})
	}
}

func serveMetadataControl(t *testing.T, api net.Listener) {
	listener, metadata := fakeDaemon(t, uint32(os.Getpid()))
	writeMetadata(t, &metadata)
	identity := client.DaemonIdentity{InstanceID: "metadata-test", BuildVersion: metadata.BuildVersion, Placement: metadata.Placement}
	check(t, client.WriteAPIEndpoint(&client.APIEndpointMetadata{Address: listenerAddress(api), Token: metadata.Token, Pid: metadata.Pid, InstanceID: identity.InstanceID, ProtocolVersion: metadata.ProtocolVersion}))
	var wg sync.WaitGroup
	t.Cleanup(func() { listener.Close(); wg.Wait() })
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Error(err)
				}
				return
			}
			wg.Go(func() {
				defer conn.Close()
				for {
					req, err := client.ReadFrame[client.RequestEnvelope](conn)
					if err != nil {
						if !errors.Is(err, io.EOF) {
							t.Error(err)
						}
						return
					}
					var reply client.DaemonReply
					switch req.Action.(type) {
					case client.DaemonActionPing:
						reply = client.DaemonReplyPong{}
					case client.DaemonActionIdentity:
						reply = client.DaemonReplyIdentity{Identity: identity}
					default:
						t.Errorf("unexpected control request %T", req.Action)
						return
					}
					answer(t, conn, req, client.DaemonOk(reply))
				}
			})
		}
	})
}

// Reloads of the stored metadata after two changes can answer out of order.
// The snapshot read first must not replace the one read after the second
// change when it arrives last.
func TestAnOlderMetadataReloadDoesNotReplaceANewerOne(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_METADATA_RELOAD_ORDER") {
		return
	}
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	defer guard.Drop()
	// ConnectOrStart checks the recorded daemon against a current store.
	session := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &session))
	snapshot := func(path string) []byte {
		metadata := client.StoredSessionMetadata{MountHistory: core.NewSnapshotMap[string, []string](), ContainerSizes: core.NewSnapshotMap[string, core.HostContainerSize]()}
		metadata.MountHistory.Insert("project:local", []string{path})
		encoded, err := json.Marshal(metadata)
		check(t, err)
		return encoded
	}
	older, newer := snapshot("/older"), snapshot("/newer")
	firstRead := make(chan struct{})
	releaseFirst := make(chan struct{})
	var reads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch request := r.Method + " " + r.URL.Path; request {
		case "POST /api/v1/setup/targets/rename":
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, "null"); err != nil {
				t.Error(err)
			}
		case "GET /api/v1/sessions/stored-metadata":
			body := newer
			if reads.Add(1) == 1 {
				close(firstRead)
				select {
				case <-releaseFirst:
				case <-r.Context().Done():
					return
				}
				body = older
			}
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(body); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected %s", request)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	defer func() {
		select {
		case <-releaseFirst:
		default:
			close(releaseFirst)
		}
	}()
	serveMetadataControl(t, api.Listener)
	c := noticeOperations()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	deliver := func() dashboardIoUpdate {
		t.Helper()
		for {
			update, ok := c.dashboardIoTx.Recv(ctx)
			if !ok {
				t.Fatal("the dashboard received no update")
			}
			if _, skip := update.(dashboardIoUpdateMountHistory); skip {
				continue
			}
			c.applyDashboardIoUpdate(update)
			return update
		}
	}
	rename := func(oldID, newID string) {
		t.Helper()
		check(t, applyDashboardAction(ctx, c, tui.DashboardActionRenameTarget{OldID: oldID, NewID: newID}))
		if update, ok := deliver().(dashboardIoUpdateConfigRename); !ok || update.err != nil {
			t.Fatalf("rename answered %#v", update)
		}
	}
	rename("podman", "local")
	select {
	case <-firstRead:
	case <-ctx.Done():
		t.Fatal("the first rename read no metadata")
	}
	rename("local", "remote")
	// The second read answers first; then the first one.
	deliver()
	close(releaseFirst)
	deliver()
	if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, []string{"/newer"}) {
		t.Fatalf("mount history %v, want the newer snapshot", got)
	}
}
