// Port of the tests in mj-store/src/database/state_io.rs.

package store

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	connection, err := open(path)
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
            VALUES(?1,?2,?3,?3,?4,'now')`, row[0], pathToBlob(row[1]), pathToBlob(row[2]), string(identity))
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
	database := dtDatabase(t, "windows-project.sqlite3")
	owner := dtMust(startDatabaseWriterAt(database, false))
	defer func() {
		if err := owner.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	identity := dtMust(databaseMarshalJSON(core.RepositoryIdentityGithub{Owner: "acme", Repository: "app"}))
	for _, dir := range []string{`C:\Users\dev\repo`, `\\server\share\repo`, `\\?\C:\deep\repo`, `\\?\UNC\server\share\repo`, `\\server/share/repo`, `\\?\Volume{GUID}\repo`, `\\.\device\repo`} {
		dir := dir
		err := dtWrite(owner.writer, "store_project_location", func(connection *Connection) error {
			_, err := connection.Exec(`INSERT INTO project_locations(host,directory,checkout_root,repository_root,identity_json,seen_at) VALUES(?1,?2,?2,?2,?3,'now')`, "winhost", pathToBlob(dir), string(identity))
			return err
		})
		if err != nil {
			t.Fatalf("publish %q: %v", dir, err)
		}
	}
	state, err := LoadStateFrom(database)
	if err != nil {
		t.Fatal(err)
	}
	got := state.ProjectDirectories("winhost")
	for _, dir := range []string{`C:\Users\dev\repo`, `\\server\share\repo`, `\\?\C:\deep\repo`, `\\?\UNC\server\share\repo`, `\\server/share/repo`, `\\?\Volume{GUID}\repo`, `\\.\device\repo`} {
		if !slices.ContainsFunc(got, func(value string) bool { return core.HostPathEqual(value, dir) }) {
			t.Errorf("location %q missing from %q", dir, got)
		}
	}
}
