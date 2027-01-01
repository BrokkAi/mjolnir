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

	"github.com/BrokkAi/mjolnir/go/internal/chat"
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
			want:     "Container settings saved for session-.",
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
	if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, wantPaths) {
		t.Errorf("mount history %v, want the save's %v", got, wantPaths)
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
	metadata.MountHistory.Insert("local", []string{"/snapshot/" + string(rune('0'+n))})
	metadata.ContainerSizes.Insert("local", core.HostContainerSize{Cpus: uint64(n), MemoryBytes: uint64(n) << 30})
	return metadata
}

// openContainerEditorAndSave opens session-1's container editor, answers
// its own read of the remembered directories with none, and saves it.
func openContainerEditorAndSave(t *testing.T, d *tui.DashboardState) tui.DashboardAction {
	t.Helper()
	load, ok := openMetadataEditor(d).(tui.DashboardActionLoadContainerHistory)
	if !ok {
		t.Fatal("the container editor did not read the remembered directories")
	}
	d.ContainerHistoryLoaded(load.LoadID, core.NewSnapshotMap[string, []string](), nil)
	return saveMetadataEditor(t, d)
}

// openMetadataEditor opens session-1's container editor and
// returns the action the command asks for, the read of its history.
func openMetadataEditor(d *tui.DashboardState) tui.DashboardAction {
	verdicts := core.NewSnapshotMap[string, wiretypes.SessionVerdict]()
	verdicts.Insert("session-1", wiretypes.SessionVerdict{ContainerSettings: wiretypes.SessionOfferReady})
	d.SetSessionVerdicts(verdicts)
	d.FocusSessions()
	d.SelectActiveSession("session-1")
	return d.DispatchCommand(tui.CommandIdContainerSettings)
}

// saveMetadataEditor presses Enter in the open container editor, which must save.
func saveMetadataEditor(t *testing.T, d *tui.DashboardState) tui.DashboardAction {
	t.Helper()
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
	puts         chan []string
	mutations    map[string]string
	readsRefused atomic.Bool
	reads        chan heldMetadataRead
}

// heldMetadataRead is one read of the stored metadata waiting for its answer:
// a body, or nil for a failure.
type heldMetadataRead chan metadataResponse

type metadataResponse struct {
	body     []byte
	revision string
}

func (r heldMetadataRead) fail() { r <- metadataResponse{} }

func (r heldMetadataRead) answer(t *testing.T, metadata client.StoredSessionMetadata) {
	r.answerAt(t, metadata, "")
}

func (r heldMetadataRead) answerAt(t *testing.T, metadata client.StoredSessionMetadata, revision string) {
	encoded, err := json.Marshal(metadata)
	check(t, err)
	r <- metadataResponse{encoded, revision}
}

func newMetadataStandIn(t *testing.T) *metadataStandIn {
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	// ConnectOrStart checks the recorded daemon against a current store.
	session := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &session))
	daemon := &metadataStandIn{puts: make(chan []string, 2), reads: make(chan heldMetadataRead)}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := r.Method + " " + r.URL.Path
		if response, ok := daemon.mutations[request]; ok {
			if r.Method == "PUT" {
				var body struct {
					History []string `json:"forgotten_mount_sources"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				daemon.puts <- body.History
			}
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
		var response metadataResponse
		select {
		case response = <-held:
		case <-r.Context().Done():
			return
		}
		if response.revision != "" {
			w.Header().Set("Mjolnir-Store-Revision", response.revision)
		}
		if response.body == nil {
			http.Error(w, "read unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(response.body); err != nil {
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

// The container editor lists, and so can forget, the history the daemon
// holds when it is opened, not the dashboard's copy, after a container settings save and
// after a lifecycle operation whose metadata read failed, and each failed
// read logs one WARN (#3247).
func TestContainerMetadataAfterChange(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_METADATA_CHANGE") {
		return
	}
	daemon := newMetadataStandIn(t)
	daemon.mutations = map[string]string{"PUT /api/v1/sessions/session-1/container-settings": `{"preview":null}`, "POST /api/v1/projects": "{}"}
	for _, lifecycle := range []bool{false, true} {
		name := "save"
		if lifecycle {
			name = "lifecycle"
		}
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			c := noticeOperations()
			c.controller.State.Sessions.Insert("session-1", core.SessionRecord{ID: "session-1", WorkspaceID: core.DefaultWorkspaceID, TargetTemplateID: "podman", State: core.SessionStateRunning})
			// save opens the editor, answers its read with snapshot n, saves,
			// and ends the read after the save with reloaded.
			save := func(n int, reloaded func(heldMetadataRead)) []string {
				check(t, applyDashboardAction(ctx, c, openMetadataEditor(c.dashboard)))
				daemon.nextRead(ctx, t).answer(t, metadataSnapshot(n))
				c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
				forgetOnlySuggestion(c.dashboard)
				check(t, applyDashboardAction(ctx, c, saveMetadataEditor(t, c.dashboard)))
				c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
				reloaded(daemon.nextRead(ctx, t))
				c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
				select {
				case paths := <-daemon.puts:
					return paths
				default:
					t.Fatal("missing PUT")
					return nil
				}
			}
			warnings := 1
			if lifecycle {
				op := c.beginLifecycleOperation("session-1", tui.SessionOperationKindSuspending)
				reload, _ := c.takeLifecycleUpdate(dashboardLifecycleUpdate{sessionID: "session-1", operation: op.cancelled, success: daemonfeed.LifecycleSuccessClosed{}})
				c.spawnLifecycleReload(reload)
				daemon.nextRead(ctx, t).fail()
				c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
			} else {
				save(1, heldMetadataRead.fail)
				if notice, _ := c.dashboard.Notice(); notice != "Container settings saved for session-." {
					t.Errorf("notice %q", notice)
				}
			}
			if got := save(3, func(read heldMetadataRead) { read.answer(t, metadataSnapshot(3)) }); !slices.Equal(got, []string{"/snapshot/3"}) {
				t.Errorf("PUT forgotten_mount_sources %v, want /snapshot/3", got)
			}
			if got := strings.Count(logs(), "level=WARN"); got != warnings {
				t.Errorf("%d warnings, want %d: %s", got, warnings, logs())
			}
		})
	}
}

// Refreshing projects without a daemon to answer logs the failure once, as
// the refresh's own, and the picker reports it (#3356).
func TestRefreshingProjectsWithoutADaemonLogsOneWarning(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_PROJECT_REFRESH_NO_DAEMON") {
		return
	}
	logs := captureLogs(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c := noticeOperations()
	check(t, applyDashboardAction(ctx, c, tui.DashboardActionRefreshProjects{}))
	applyUntilProjectCatalog(ctx, t, c)
	if notice, _ := c.dashboard.Notice(); !strings.HasPrefix(notice, "Project discovery failed: ") {
		t.Errorf("notice %q, want the refresh's failure", notice)
	}
	var warnings []string
	for line := range strings.Lines(logs()) {
		if strings.Contains(line, "level=WARN") {
			warnings = append(warnings, line)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `msg="dashboard background operation failed" operation="refreshing projects"`) {
		t.Errorf("logged %q, want one WARN for the refresh", warnings)
	}
}

// A refresh whose read of the recent project directories fails ends with
// that failure, logged once, and asks for no discovery (#3356). A daemon
// handing off is no failure here: the client sends the read again.
func TestAFailedRecentProjectsReadEndsTheRefresh(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_PROJECT_REFRESH_FAILED_READ") {
		return
	}
	// The stand-in answers no discovery: a request for one fails the test.
	daemon := newMetadataStandIn(t)
	logs := captureLogs(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c := noticeOperations()
	c.controller.State.MountHistory.Insert("project:local", []string{"/work/project"})
	check(t, applyDashboardAction(ctx, c, tui.DashboardActionRefreshProjects{}))
	daemon.nextRead(ctx, t).fail()
	applyUntilProjectCatalog(ctx, t, c)
	if notice, _ := c.dashboard.Notice(); !strings.HasPrefix(notice, "Project discovery failed: ") {
		t.Errorf("notice %q, want the refresh's failure", notice)
	}
	if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, []string{"/work/project"}) {
		t.Errorf("project history changed to %v", got)
	}
	if got := strings.Count(logs(), "level=WARN"); got != 1 {
		t.Errorf("%d warnings, want 1:\n%s", got, logs())
	}
}

// applyUntilProjectCatalog applies each update the dashboard receives up to
// and including the project refresh's answer.
func applyUntilProjectCatalog(ctx context.Context, t *testing.T, c *dashboardContext) {
	t.Helper()
	for {
		update, ok := c.dashboardIoTx.Recv(ctx)
		if !ok {
			notice, _ := c.dashboard.Notice()
			t.Fatalf("the refresh did not answer; notice %q", notice)
		}
		c.applyDashboardIoUpdate(update)
		if _, done := update.(dashboardIoUpdateProjectCatalog); done {
			return
		}
	}
}

// openWizardWithMetadata opens the new session wizard and answers its read
// of the stored metadata with metadata, then applies the read and the
// project discovery that follows it.
func openWizardWithMetadata(ctx context.Context, t *testing.T, c *dashboardContext, daemon *metadataStandIn, metadata client.StoredSessionMetadata) {
	t.Helper()
	c.dashboard.DispatchCommand(tui.CommandIdNewSessionWizard)
	action, ok := c.dashboard.TakeMountHistoryRefresh()
	if !ok {
		n, _ := c.dashboard.Notice()
		t.Fatalf("the wizard did not ask for the stored metadata; modal %v notice %q", c.dashboard.ModalOpen(), n)
	}
	check(t, applyDashboardAction(ctx, c, action))
	daemon.nextRead(ctx, t).answer(t, metadata)
	// The read is published before discovery starts, and nextUpdate
	// skips it.
	read, ok := c.dashboardIoTx.Recv(ctx)
	if _, isRead := read.(dashboardIoUpdateMountHistory); !ok || !isRead {
		t.Fatalf("got %#v, want the wizard's read", read)
	}
	c.applyDashboardIoUpdate(read)
	catalog, ok := nextUpdate(ctx, t, c).(dashboardIoUpdateProjectCatalog)
	if !ok {
		t.Fatal("project discovery did not answer")
	}
	c.applyDashboardIoUpdate(catalog)
}

// The container editor's read, answered after the editor closed, changes
// nothing the dashboard holds: a wizard opened since has read the stored
// metadata and merged a discovered project into it, and the late answer
// must not replace the history or the container sizes (#3247).
func TestALateContainerEditorReadLeavesTheDashboardMetadataAlone(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_METADATA_LATE_EDITOR_READ") {
		return
	}
	daemon := newMetadataStandIn(t)
	discovered, err := json.Marshal(core.ProjectCatalogView{
		Locations: []core.ProjectLocation{{
			Host: "local", Directory: "/discovered", CheckoutRoot: "/discovered", RepositoryRoot: "/discovered",
			Identity: core.RepositoryIdentityGithub{Owner: "acme", Repository: "app"}, SeenAt: "now",
		}},
		Status: core.ProjectCatalogStatus{State: core.ProjectCatalogStateReady},
	})
	check(t, err)
	daemon.mutations = map[string]string{"POST /api/v1/projects": string(discovered)}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c := noticeOperations()
	c.controller.State.Sessions.Insert("session-1", core.SessionRecord{ID: "session-1", WorkspaceID: core.DefaultWorkspaceID, TargetTemplateID: "podman", State: core.SessionStateRunning})
	wantSize := core.HostContainerSize{Cpus: 6, MemoryBytes: 12 << 30}
	c.controller.State.ContainerSizes.Insert("local", wantSize)
	check(t, applyDashboardAction(ctx, c, openMetadataEditor(c.dashboard)))
	editorRead := daemon.nextRead(ctx, t)
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEsc})
	if c.dashboard.ModalOpen() {
		t.Fatal("Esc did not close the waiting container editor")
	}
	openWizardWithMetadata(ctx, t, c, daemon, metadataSnapshot(2))
	wantProject := []string{"/snapshot/2", "/discovered"}
	if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, wantProject) {
		t.Fatalf("project history after the wizard %v, want %v", got, wantProject)
	}
	editorRead.answer(t, metadataSnapshot(1))
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, wantProject) {
		t.Errorf("project history %v, want the wizard's %v", got, wantProject)
	}
	if got, _ := c.controller.State.MountHistory.Get("local"); !slices.Equal(got, []string{"/snapshot/2"}) {
		t.Errorf("mount history %v, want the wizard's [/snapshot/2]", got)
	}
	if got, _ := c.controller.State.ContainerSizes.Get("local"); got != wantSize {
		t.Errorf("container size %v, want the one held before, %v", got, wantSize)
	}
}

// The container sizes the dashboard holds, and the default size its wizard
// shows, come from the runtime feed alone. A failed read of the stored
// metadata cannot leave them stale, and no read, whenever its answer arrives,
// can put an older size back; mount history, in turn, comes from the reads.
// A feed update leaves a size the person typed in the wizard alone and moves
// one the wizard only shows. An update without sizes says the daemon
// remembers none (every daemon sends the field, so absent means none).
func TestContainerSizesComeFromTheRuntimeFeedAlone(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_METADATA_WIZARD_SIZES") {
		return
	}
	daemon := newMetadataStandIn(t)
	daemon.mutations = map[string]string{"PUT /api/v1/sessions/session-1/container-settings": `{"preview":null}`, "POST /api/v1/projects": "{}"}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c := retirementDashboard()
	// A save republishes the controller's configuration, which must be the
	// dashboard's, with its profiles.
	c.controller.Config = *c.dashboard.Config()
	record := core.SessionRecord{ID: "session-1", WorkspaceID: core.DefaultWorkspaceID, TargetTemplateID: "podman", State: core.SessionStateRunning}
	feed := func(sizes ...core.HostContainerSize) {
		update := retirementUpdate(record, nil)
		update.ContainerSizes = core.NewSnapshotMap[string, core.HostContainerSize]()
		for _, size := range sizes {
			update.ContainerSizes.Insert("local", size)
		}
		c.applyRuntimeState(update)
	}
	held := func(want core.HostContainerSize, when string) {
		t.Helper()
		if got, _ := c.controller.State.ContainerSizes.Get("local"); got != want {
			t.Errorf("container size %v %s, want %v", got, when, want)
		}
	}
	first := core.HostContainerSize{Cpus: 6, MemoryBytes: 12 << 30}
	second := core.HostContainerSize{Cpus: 8, MemoryBytes: 16 << 30}
	third := core.HostContainerSize{Cpus: 10, MemoryBytes: 20 << 30}
	feed(first)
	held(first, "after the feed")

	// A lifecycle operation whose metadata read fails changes no size, and
	// the feed that follows still does.
	suspend := c.beginLifecycleOperation("session-1", tui.SessionOperationKindSuspending)
	reload, _ := c.takeLifecycleUpdate(dashboardLifecycleUpdate{sessionID: "session-1", operation: suspend.cancelled, success: daemonfeed.LifecycleSuccessClosed{}})
	c.spawnLifecycleReload(reload)
	daemon.nextRead(ctx, t).fail()
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	held(first, "after the failed lifecycle read")
	feed(second)
	held(second, "after the feed that followed the failed read")

	// A container settings save and the read after it replace the history and
	// leave the size alone; so does a wizard's read, answered later.
	check(t, applyDashboardAction(ctx, c, openMetadataEditor(c.dashboard)))
	daemon.nextRead(ctx, t).answer(t, metadataSnapshot(3))
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	check(t, applyDashboardAction(ctx, c, saveMetadataEditor(t, c.dashboard)))
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	<-daemon.puts
	daemon.nextRead(ctx, t).answer(t, metadataSnapshot(4))
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	if got, _ := c.controller.State.MountHistory.Get("local"); !slices.Equal(got, []string{"/snapshot/4"}) {
		t.Errorf("mount history after the save %v, want the saved [/snapshot/4]", got)
	}
	held(second, "after the read after a save")
	openWizardWithMetadata(ctx, t, c, daemon, metadataSnapshot(2))
	if got, _ := c.controller.State.MountHistory.Get("local"); !slices.Equal(got, []string{"/snapshot/2"}) {
		t.Errorf("mount history after the wizard %v, want its [/snapshot/2]", got)
	}
	held(second, "after the wizard's read")

	// The wizard shows the feed's size as it is now, and keeps a typed one.
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	shown := func(want string) {
		t.Helper()
		if got := wizardSizeRow(c.dashboard); got != want {
			t.Errorf("the wizard shows %q, want %q", got, want)
		}
	}
	shown("podman local Podman 8 16")
	feed()
	held(core.HostContainerSize{}, "after a feed without sizes")
	shown("podman local Podman 4 8")
	feed(third)
	shown("podman local Podman 10 20")
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
	// Typing goes in after the shown CPU count.
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: '3', Text: "3"})
	shown("podman local Podman 103 20")
	feed(first)
	held(first, "after the feed that followed the edit")
	shown("podman local Podman 103 20")
}

// wizardSizeRow is the open new-session wizard's target row, as the target
// step draws it with its size fields, spaces collapsed.
func wizardSizeRow(d *tui.DashboardState) string {
	terminal := newDashboardTerminal(120, 40)
	terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, d, nil, nil, false) })
	for y := range terminal.height {
		var line strings.Builder
		for x := range terminal.width {
			line.WriteString(terminal.symbol(x, y))
		}
		if _, row, found := strings.Cut(line.String(), "podman  local Podman"); found {
			return "podman local Podman " + strings.Join(strings.Fields(strings.Split(row, "│")[0]), " ")
		}
	}
	return ""
}

// The suspension stays current throughout. Its read starts first,
// but either read can have taken the newer snapshot.
func TestOverlappingMetadataReads(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_OVERLAPPING_METADATA") {
		return
	}
	daemon := newMetadataStandIn(t)
	catalog, err := json.Marshal(core.ProjectCatalogView{Status: core.ProjectCatalogStatus{State: core.ProjectCatalogStateReady}})
	check(t, err)
	daemon.mutations = map[string]string{"PUT /api/v1/sessions/session-1/container-settings": `{"preview":null}`, "POST /api/v1/projects": string(catalog)}
	for _, tc := range []struct {
		name, lifecycle, other string
		picker, lifecycleFirst bool
		want                   int
	}{
		{"settings", "1:9", "1:12", false, false, 2},
		{"earlier request took newer snapshot", "1:13", "1:12", false, false, 1},
		{"late settings", "1:13", "1:12", false, true, 1},
		{"late picker", "1:13", "1:12", true, true, 1},
		{"picker", "1:11", "1:12", true, false, 2},
		{"daemon replacement", "1:99", "2:0", true, false, 2},
		{"legacy handoff", "", "2:0", true, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			c := noticeOperations()
			assertHistory := func(n int) {
				t.Helper()
				want, _ := metadataSnapshot(n).MountHistory.Get("project:local")
				if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, want) {
					t.Errorf("project history %v, want %v", got, want)
				}
			}
			if tc.lifecycle == "1:99" {
				check(t, applyDashboardAction(ctx, c, tui.DashboardActionRefreshProjects{}))
				daemon.nextRead(ctx, t).answerAt(t, metadataSnapshot(3), "1:98")
				applyUntilProjectCatalog(ctx, t, c)
				assertHistory(3)
			}
			op := c.beginLifecycleOperation("session-1", tui.SessionOperationKindSuspending)
			reload, _ := c.takeLifecycleUpdate(dashboardLifecycleUpdate{sessionID: "session-1", operation: op.cancelled, success: daemonfeed.LifecycleSuccessClosed{}})
			c.spawnLifecycleReload(reload)
			first := daemon.nextRead(ctx, t)
			if tc.picker {
				check(t, applyDashboardAction(ctx, c, tui.DashboardActionRefreshProjects{}))
			} else {
				check(t, applyDashboardAction(ctx, c, openContainerEditorAndSave(t, c.dashboard)))
				c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
				<-daemon.puts
			}
			second := daemon.nextRead(ctx, t)
			finishLifecycle := func() {
				first.answerAt(t, metadataSnapshot(1), tc.lifecycle)
				c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
			}
			if tc.lifecycleFirst {
				finishLifecycle()
				assertHistory(1)
			}
			second.answerAt(t, metadataSnapshot(2), tc.other)
			if tc.picker {
				applyUntilProjectCatalog(ctx, t, c)
			} else {
				c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
			}
			if !tc.lifecycleFirst {
				assertHistory(2)
				finishLifecycle()
			}
			assertHistory(tc.want)
		})
	}
}

// An equal reply must preserve locations the picker added after startup.
func TestStartupRevisionProtectsDiscoveredProjects(t *testing.T) {
	metadata := metadataSnapshot(1)
	metadata.Revision = client.StoreRevision{Generation: 3, Sequence: 12}
	loaded := loadedDashboardFromDaemon("default", "client", client.DashboardStartup{Metadata: metadata})
	c := noticeOperations()
	c.controller.State = loaded.controller.State
	c.storeRevision = loaded.storeRevision
	c.applyDashboardIoUpdate(dashboardIoUpdateProjectCatalog{catalog: core.ProjectCatalogView{
		Locations: []core.ProjectLocation{{Host: "local", CheckoutRoot: "/discovered"}},
		Status:    core.ProjectCatalogStatus{State: core.ProjectCatalogStateReady},
	}})
	c.applyDashboardIoUpdate(dashboardIoUpdateMountHistory{metadata: metadata})
	if got, _ := c.controller.State.MountHistory.Get("project:local"); !slices.Equal(got, []string{"/snapshot/1", "/discovered"}) {
		t.Fatalf("duplicate startup snapshot replaced discovered projects: %v", got)
	}
}

func forgetOnlySuggestion(d *tui.DashboardState) {
	// Tab past CPU, memory, source, destination and access to forget the suggestion.
	for range 5 {
		d.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
	}
	d.HandleKey(tea.KeyPressMsg{Code: tea.KeyDelete})
	// Removing the last suggestion focuses Source. Return to Memory to save.
	d.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
}

func TestContainerEditorUsesNewerHistoryReceivedWhileLoading(t *testing.T) {
	c := noticeOperations()
	load, ok := openMetadataEditor(c.dashboard).(tui.DashboardActionLoadContainerHistory)
	if !ok {
		t.Fatal("expected the editor to read mount history")
	}
	older, newer := metadataSnapshot(1), metadataSnapshot(2)
	older.Revision = client.StoreRevision{Generation: 1, Sequence: 99}
	newer.Revision = client.StoreRevision{Generation: 2}
	c.applyStoredMetadataRead(storedMetadataRead{metadata: newer})
	c.applyDashboardIoUpdate(dashboardIoUpdateContainerHistory{loadID: load.LoadID, read: storedMetadataRead{metadata: older}})
	forgetOnlySuggestion(c.dashboard)
	save := saveMetadataEditor(t, c.dashboard).(tui.DashboardActionSaveContainerSettings)
	if !slices.Equal(save.ForgottenMountSources, []string{"/snapshot/2"}) {
		t.Fatalf("forgot %v, want the newer suggestion", save.ForgottenMountSources)
	}
}

func TestMoveResizeJSONAndDashboardNotice(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_MOVE_RESIZE") {
		return
	}
	daemon := newMetadataStandIn(t)
	const prepare = `{"container_resize":true,"selection":{"session_id":"session-1"}}`
	var preparation core.MovePreparation
	check(t, json.Unmarshal([]byte(prepare), &preparation))
	for _, tc := range []struct {
		outcome, notice string
	}{
		{"completed", "Container settings saved for build."},
		{"interrupted", "The resize was accepted and will continue when the daemon resumes."},
		{"container-resize-deferred", "Size saved for the next container."},
		{"failed", ""},
		{"lost reply", ""},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			reply := `{"operation_id":"op","session_id":"session-1","outcome":"` + tc.outcome + `"}`
			if tc.outcome == "lost reply" {
				reply = "{" // Response cut off before the outcome.
			}
			daemon.mutations = map[string]string{
				"POST /api/v1/moves/prepare":                     prepare,
				"POST /api/v1/sessions/session-1/lifecycle/move": reply,
			}
			cpus, memory := uint64(6), uint64(12)
			var moveErr error
			output := captureStdout(t, func() error {
				moveErr = moveSession(ctx, moveArgs{session: "session-1", yes: true, json: true, cpus: &cpus, memoryGiB: &memory})
				return nil
			})
			if (moveErr == nil) != (tc.notice != "") {
				t.Fatalf("move error %v, output %q", moveErr, output)
			}
			if tc.outcome == "lost reply" {
				if output != "" {
					t.Errorf("unknown outcome printed %q", output)
				}
				return
			}
			var got core.MoveOutcome
			check(t, json.Unmarshal([]byte(output), &got))
			if got.Outcome != tc.outcome || got.OperationID != "op" {
				t.Errorf("move rewrote the daemon reply: %s", output)
			}
			if tc.notice == "" {
				return
			}
			c := noticeOperations()
			spawnDashboardContainerSettings(progressNotice{}, containerSettingsRequest{
				sessionID: "session-1", resize: &core.MoveSessionRequest{Preparation: preparation},
			}, chat.SessionName{Title: "build"}, c.dashboardIoTx, c.criticalOperations)
			update := nextUpdate(ctx, t, c).(dashboardIoUpdateContainerSettings)
			check(t, update.err)
			c.applyDashboardIoUpdate(update)
			daemon.nextRead(ctx, t).fail()
			c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
			if got, _ := c.dashboard.Notice(); got != tc.notice {
				t.Errorf("notice %q, want %q", got, tc.notice)
			}
		})
	}
}
