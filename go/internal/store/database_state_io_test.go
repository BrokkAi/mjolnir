// Port of the tests in mj-store/src/database/state_io.rs.

package store

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestSingleSessionReadIncludesRelatedRowsAndIgnoresUnrelatedInvalidRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	expected := session("selected", "project")
	if err := SaveSessionTo(path, &expected); err != nil {
		t.Fatal(err)
	}
	unrelated := session("unrelated", "project")
	if err := SaveSessionTo(path, &unrelated); err != nil {
		t.Fatal(err)
	}
	connection, err := openWritable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	// A corrupt unrelated value makes a full-state read fail. A point read
	// must not decode it or any of its related rows.
	if _, err := connection.Exec("UPDATE sessions SET resource_allocation = '[]' WHERE session_id = 'unrelated'"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStateFrom(path); err == nil {
		t.Fatal("a full-state read decoded a corrupt record")
	}
	reader, err := openReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	snapshot, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Rollback()
	selected, err := loadSessionWith(snapshot, "selected", configuredSessionsRoot())
	if err != nil {
		t.Fatal(err)
	}
	if selected == nil || !reflect.DeepEqual(*selected, expected) {
		t.Fatalf("selected = %#v, want %#v", selected, expected)
	}
	missing, err := loadSessionWith(snapshot, "missing", configuredSessionsRoot())
	if err != nil {
		t.Fatal(err)
	}
	if missing != nil {
		t.Fatalf("missing = %#v, want none", missing)
	}
}

func TestReadMountHistoryDeduplicatesLocationsPerHost(t *testing.T) {
	path := dtDatabase(t, "history-dedup.sqlite3")
	dtOK(t, rememberSources(path, "project:local", []string{"/work/a/"}))
	connection := dtOpen(t, path)
	identity := dtMust(databaseMarshalJSON(core.RepositoryIdentityGithub{Owner: "acme", Repository: "app"}))
	for _, row := range [][3]string{{"local", "/one", "/work/a"}, {"local", "/two", "/work/b"}, {"local", "/three", "/work/b/."}, {"remote", "/four", "/work/a"}} {
		dtExec(t, connection, `INSERT INTO project_locations(host,directory,checkout_root,repository_root,identity_json,seen_at)
            VALUES($1,$2,$3,$3,$4,'now')`, row[0], pathToBlob(row[1]), pathToBlob(row[2]), string(identity))
	}
	history := dtMust(readMountHistory(connection))
	if got := history["project:local"]; len(got) != 2 || got[0] != "/work/a/" || !slices.Contains([]string{"/work/b", "/work/b/."}, got[1]) {
		t.Fatalf("local history = %q", got)
	}
	if got := history["project:remote"]; !slices.Equal(got, []string{"/work/a"}) {
		t.Fatalf("remote history = %q", got)
	}
}

func TestWindowsProjectLocationSurvivesWriterPublicationAndReload(t *testing.T) {
	const child = "MJ_TEST_WINDOWS_PROJECT_LOCATION"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::state_io::tests", "TestWindowsProjectLocationSurvivesWriterPublicationAndReload")).Env(child, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	owner := InstallIsolatedTestWriter()
	defer func() {
		if err := owner.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	for i, dir := range []string{`C:\Users\dev\repo`, `C:/Users/dev/repo`} {
		host := fmt.Sprintf("windows-%d", i)
		location := core.ProjectLocation{Host: host, Directory: dir, CheckoutRoot: dir, RepositoryRoot: dir, Identity: core.RepositoryIdentityGithub{Owner: "acme", Repository: "app"}, SeenAt: "now"}
		if err := StoreProjectLocation(&location); err != nil {
			t.Fatalf("store %q: %v", dir, err)
		}
		committed, err := owner.Writer().CommittedState()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(committed.State.ProjectDirectories(host), dir) {
			t.Fatalf("published state missing %q", dir)
		}
		state, err := LoadStateFrom(DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(state.ProjectDirectories(host), dir) {
			t.Fatalf("reloaded state missing %q", dir)
		}
		connection := dtOpen(t, DatabasePath())
		var stored []byte
		if err := connection.QueryRow("SELECT directory FROM project_locations WHERE host = $1", host).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(stored, pathToBlob(dir)) {
			t.Fatalf("stored directory = %q, want %q", blobToPath(stored), dir)
		}
		connection.Close()
	}
	for i, dir := range []string{`\\server\share\repo`, `\\server/share/repo`, `//server\share\repo`, `\\?\C:\repo`, `\\?\Volume{GUID}\repo`, `\\.\C:\repo`} {
		host := fmt.Sprintf("history-%d", i)
		if err := RememberProjectDirectory(host, dir); err != nil {
			t.Fatalf("remember %q: %v", dir, err)
		}
		committed, err := owner.Writer().CommittedState()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(committed.State.ProjectDirectories(host), dir) {
			t.Fatalf("published history missing %q", dir)
		}
		state, err := LoadStateFrom(DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(state.ProjectDirectories(host), dir) {
			t.Fatalf("reloaded history missing %q", dir)
		}
	}
}
