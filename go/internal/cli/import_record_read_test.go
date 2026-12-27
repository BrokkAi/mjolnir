package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// An import the daemon acknowledged is reported as imported when a read of
// its record fails after it (#3255). Handing the import over reads nothing
// after the acknowledgement, for `mj import` and the dashboard alike. The
// dashboard reads the record to open the resume wizard; when that read
// fails, or the runtime feed never delivers the import's project, it says
// the session was imported and where to open it, and shows no failed import.
func TestAFailedRecordReadAfterAnImportStillReportsTheImport(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_IMPORT_RECORD_READ") {
		return
	}
	serveImportStandIn(t)
	logs := captureLogs(t)
	archive := filepath.Join(t.TempDir(), "archive")
	check(t, os.WriteFile(archive, []byte("archive"), 0o600))
	session := core.SessionRecord{ID: "imported", BundleID: "project", Checkpoint: &core.CheckpointMetadata{ArchivePath: archive}}
	if persisted, err := persistImportedSessionCancellable(session, nil, nil, nil); err != nil || !persisted {
		t.Errorf("handing over the import answered %t, %v; want it persisted", persisted, err)
	}

	const want = "Imported Codex session native-1, but could not open it: "
	c := noticeOperations()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	success := dashboardImportSuccess{
		harness:    "Codex",
		sessionID:  "imported",
		controller: controller.Controller{Config: core.Config{Bundles: map[string]core.ProjectBundle{"project": {PrimaryRepo: "project"}}}},
	}
	spawnImportedSessionApply(success, pendingDashboardImport{nativeSessionID: "native-1"}, c.dashboardIoTx)
	c.applyDashboardIoUpdate(nextUpdate(ctx, t, c))
	checkImportedButUnopened(t, c, want)

	// The record arrived, but the feed did not deliver the project in time.
	c = noticeOperations()
	c.applyDashboardIoUpdate(runtimeWaitExpired(dashboardIoUpdateImportedSessionApplied{applied: importedDashboardSessionApply{
		harness:         "Codex",
		nativeSessionID: "native-1",
		session:         session,
		bundle:          core.ProjectBundle{PrimaryRepo: "project"},
	}}))
	checkImportedButUnopened(t, c, want)

	if output := logs(); strings.Contains(output, "level=ERROR") {
		t.Errorf("an imported session logged an error:\n%s", output)
	}
}

func checkImportedButUnopened(t *testing.T, c *dashboardContext, want string) {
	t.Helper()
	notice, _ := c.dashboard.Notice()
	if !strings.HasPrefix(notice, want) || !strings.HasSuffix(notice, " Open it from Sessions.") {
		t.Errorf("notice %q, want it to start %q and say where to open the session", notice, want)
	}
	if c.dashboard.ModalOpen() {
		t.Error("an imported session opened a dialog; the import failure dialog says it was not imported")
	}
}

// serveImportStandIn is a daemon for an isolated child that accepts an
// import and fails every read of the imported session's record.
func serveImportStandIn(t *testing.T) {
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	t.Cleanup(guard.Drop)
	// ConnectOrStart checks the recorded daemon against a current store.
	existing := store.CheckpointTestSession("session-1")
	check(t, store.SaveSessionTo(store.DatabasePath(), &existing))
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch request := r.Method + " " + r.URL.Path; request {
		case "POST /api/v1/sessions/import":
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusNoContent)
		case "GET /api/v1/sessions/imported/record":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			if _, err := io.WriteString(w, `{"error":"record unavailable"}`); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected %s", request)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	serveMetadataControl(t, api.Listener)
}
