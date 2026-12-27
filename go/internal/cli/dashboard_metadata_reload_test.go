package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A change the daemon confirmed is reported as made when a read after it
// fails. For a failed read of the stored metadata after a container
// settings save, the dashboard keeps the mount history and container sizes
// it had, the log has one WARN and no unconfirmed save, and the editor
// waits for the read. A rename and a spinner style save read nothing after
// them (#3244).
func TestAFailedMetadataReadStillReportsTheSavedChange(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_METADATA_RELOAD") {
		return
	}
	daemon := newMetadataStandIn(t)
	for _, tc := range []struct {
		name, mutation, response, want string
		action                         tui.DashboardAction
		// rereads is whether the stored metadata is read after the change;
		// the stand-in refuses a read after any other.
		rereads bool
		// prefix is whether want starts the notice rather than being all of it.
		prefix bool
	}{
		{
			name:     "container settings",
			mutation: "PUT /api/v1/sessions/session-1/container-settings",
			response: `{"preview":null}`,
			want:     "Container settings saved for session-; applies when it is next recreated.",
			rereads:  true,
		},
		{
			name:     "target rename",
			mutation: "POST /api/v1/setup/targets/rename",
			response: "null",
			want:     "Renamed target podman to local.",
			action:   tui.DashboardActionRenameTarget{OldID: "podman", NewID: "local"},
		},
		{
			name:     "profile rename",
			mutation: "POST /api/v1/setup/profiles/rename",
			response: "null",
			want:     "Renamed profile codex-1 to codex-2.",
			action:   tui.DashboardActionRenameProfile{OldID: "codex-1", NewID: "codex-2"},
		},
		{
			// Saving the spinner style reads nothing after it.
			name:     "spinner style",
			mutation: "POST /api/v1/terminal/spinner-style",
			response: "null",
			// The rest names the key the person's bindings give the palette.
			want:   "Spinner: wave. ",
			prefix: true,
			action: tui.DashboardActionSaveSpinnerStyle{Style: core.SpinnerStyleWave},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon.mutations = map[string]string{tc.mutation: tc.response}
			// The cases after the first read nothing; a read one of them
			// started anyway reaches the stand-in during it or a later one.
			daemon.readsRefused.Store(!tc.rereads)
			logs := captureLogs(t)
			c := noticeOperations()
			size := core.HostContainerSize{Cpus: 6, MemoryBytes: 12 << 30}
			c.controller.State.MountHistory.Insert("project:local", []string{"/work/project"})
			c.controller.State.ContainerSizes.Insert("local", size)
			action := tc.action
			if action == nil {
				action = openContainerEditorAndSave(t, c.dashboard)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			check(t, applyDashboardAction(ctx, c, action))
			c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
			if tc.rereads {
				read := daemon.nextRead(ctx, t)
				if tc.action == nil {
					if !c.dashboard.ModalOpen() {
						t.Error("the container editor closed before the metadata read ended")
					}
					if notice, _ := c.dashboard.Notice(); notice == tc.want {
						t.Error("the save was reported before the metadata read ended")
					}
				}
				read.fail()
				c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
			}
			if got, _ := c.dashboard.Notice(); got != tc.want && (!tc.prefix || !strings.HasPrefix(got, tc.want)) {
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
			output := logs()
			if strings.Contains(output, "level=ERROR") || strings.Contains(output, "save was not confirmed") {
				t.Errorf("a confirmed change logged an error:\n%s", output)
			}
			wantWarnings := 0
			if tc.rereads {
				wantWarnings = 1
			}
			if got := strings.Count(output, "level=WARN"); got != wantWarnings {
				t.Errorf("%d warnings, want %d:\n%s", got, wantWarnings, output)
			}
		})
	}
}

// A lifecycle result that a newer operation on the session replaced is
// dropped with the metadata read after it. That read can predate a
// snapshot the dashboard took since, here after a container settings save,
// which it must not replace.
func TestAReplacedLifecycleResultDropsItsMetadata(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_METADATA_RELOAD_REPLACED") {
		return
	}
	daemon := newMetadataStandIn(t)
	daemon.mutations = map[string]string{"PUT /api/v1/sessions/session-1/container-settings": `{"preview":null}`}
	c := noticeOperations()
	c.controller.State.MountHistory.Insert("project:local", []string{"/work/project"})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	suspend := c.beginLifecycleOperation("session-1", tui.SessionOperationKindSuspending)
	reload, current := c.takeLifecycleUpdate(dashboardLifecycleUpdate{
		sessionID: "session-1",
		operation: suspend.cancelled,
		success:   daemonfeed.LifecycleSuccessClosed{},
	})
	if !current {
		t.Fatal("the suspension's end was superseded")
	}
	c.spawnLifecycleReload(reload)
	lifecycleRead := daemon.nextRead(ctx, t)
	// A container settings save and its read complete while the
	// suspension's read is held.
	check(t, applyDashboardAction(ctx, c, openContainerEditorAndSave(t, c.dashboard)))
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	newer := metadataSnapshot(2)
	daemon.nextRead(ctx, t).answer(t, newer)
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	c.beginLifecycleOperation("session-1", tui.SessionOperationKindDestroying)
	lifecycleRead.answer(t, metadataSnapshot(1))
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	wantPaths, _ := newer.MountHistory.Get("project:local")
	wantSize, _ := newer.ContainerSizes.Get("local")
	if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, wantPaths) {
		t.Errorf("mount history %v, want the save's %v", got, wantPaths)
	}
	if got, _ := c.controller.State.ContainerSizes.Get("local"); got != wantSize {
		t.Errorf("container size %v, want the save's %v", got, wantSize)
	}
	if notice, _ := c.dashboard.Notice(); strings.Contains(notice, "Suspended") {
		t.Errorf("the replaced suspension was reported: %q", notice)
	}
	if kind, ok := c.dashboard.SessionOperationKind("session-1"); !ok || kind != tui.SessionOperationKindDestroying {
		t.Errorf("operation overlay %v (%t), want the newer Destroying", kind, ok)
	}
}

// metadataSnapshot is stored metadata that names n in both maps.
func metadataSnapshot(n int) client.StoredSessionMetadata {
	metadata := client.StoredSessionMetadata{MountHistory: core.NewSnapshotMap[string, []string](), ContainerSizes: core.NewSnapshotMap[string, core.HostContainerSize]()}
	metadata.MountHistory.Insert("project:local", []string{"/snapshot/" + string(rune('0'+n))})
	metadata.ContainerSizes.Insert("local", core.HostContainerSize{Cpus: uint64(n), MemoryBytes: uint64(n) << 30})
	return metadata
}

// openContainerEditorAndSave opens session-1's container editor and saves it.
func openContainerEditorAndSave(t *testing.T, d *tui.DashboardState) tui.DashboardAction {
	t.Helper()
	verdicts := core.NewSnapshotMap[string, wiretypes.SessionVerdict]()
	verdicts.Insert("session-1", wiretypes.SessionVerdict{ContainerSettings: wiretypes.SessionOfferReady})
	d.SetSessionVerdicts(verdicts)
	d.FocusSessions()
	d.SelectActiveSession("session-1")
	d.DispatchCommand(tui.CommandIdContainerSettings)
	action := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if _, ok := action.(tui.DashboardActionSaveContainerSettings); !ok {
		t.Fatalf("editor returned %#v", action)
	}
	return action
}

// nextUpdate is the next finished job's report, after the recent projects
// refresh an action may start first.
func nextUpdate(ctx context.Context, t *testing.T, c *dashboardContext) dashboardIoUpdate {
	t.Helper()
	for {
		update, ok := c.dashboardIoTx.Recv(ctx)
		if !ok {
			notice, _ := c.dashboard.Notice()
			t.Fatalf("no update arrived; notice %q", notice)
		}
		if _, skip := update.(dashboardIoUpdateMountHistory); !skip {
			return update
		}
	}
}

// captureLogs collects what is logged until the test ends.
func captureLogs(t *testing.T) func() string {
	var mu sync.Mutex
	var output bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return output.Write(p)
	}), nil)))
	t.Cleanup(func() { slog.SetDefault(original) })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return output.String()
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

// metadataStandIn is a daemon for an isolated child: it owns the store,
// answers the changes in mutations, and holds each read of the stored
// metadata until the test answers it.
type metadataStandIn struct {
	mutations    map[string]string
	readsRefused atomic.Bool
	reads        chan heldMetadataRead
}

// heldMetadataRead is one read of the stored metadata waiting for its answer:
// a body, or nil for a failure.
type heldMetadataRead chan []byte

func (r heldMetadataRead) fail() { r <- nil }

func (r heldMetadataRead) answer(t *testing.T, metadata client.StoredSessionMetadata) {
	encoded, err := json.Marshal(metadata)
	check(t, err)
	r <- encoded
}

func newMetadataStandIn(t *testing.T) *metadataStandIn {
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	// ConnectOrStart checks the recorded daemon against a current store.
	session := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &session))
	daemon := &metadataStandIn{reads: make(chan heldMetadataRead)}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := r.Method + " " + r.URL.Path
		if response, ok := daemon.mutations[request]; ok {
			w.Header().Set("Content-Type", "application/json")
			if _, err := io.WriteString(w, response); err != nil {
				t.Error(err)
			}
			return
		}
		if request != "GET /api/v1/sessions/stored-metadata" || daemon.readsRefused.Load() {
			t.Errorf("unexpected %s", request)
			http.NotFound(w, r)
			return
		}
		held := make(heldMetadataRead, 1)
		select {
		case daemon.reads <- held:
		case <-r.Context().Done():
			return
		}
		var body []byte
		select {
		case body = <-held:
		case <-r.Context().Done():
			return
		}
		if body == nil {
			http.Error(w, "read unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(api.Close)
	serveMetadataControl(t, api.Listener)
	return daemon
}

// nextRead is the next read of the stored metadata to reach the daemon.
func (d *metadataStandIn) nextRead(ctx context.Context, t *testing.T) heldMetadataRead {
	t.Helper()
	select {
	case read := <-d.reads:
		return read
	case <-ctx.Done():
		t.Fatal("the stored metadata was not read")
		return nil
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
