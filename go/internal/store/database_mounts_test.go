package store

import (
	"runtime"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust reads the catalog's checkout roots into the project history unless
// `paths.contains(&checkout_root)`, which is PathBuf equality: a launch
// remembered as `/work/proj/` and the catalog's `/work/proj` are one entry.
func TestProjectHistoryTreatsATrailingSlashAsTheCatalogCheckoutRoot(t *testing.T) {
	path := dtDatabase(t, "history.sqlite3")
	dtOK(t, rememberSources(path, "project:local", []string{"/work/proj/"}))
	connection := dtOpen(t, path)
	identity := dtMust(databaseMarshalJSON(core.RepositoryIdentityGithub{Owner: "acme", Repository: "app"}))
	dtExec(t, connection, `INSERT INTO project_locations(host,directory,checkout_root,repository_root,identity_json,seen_at)
        VALUES('local',?1,?1,?1,?2,'now')`, pathToBlob("/work/proj"), string(identity))
	history := dtMust(readMountHistory(connection))
	if got := history["project:local"]; !slices.Equal(got, []string{"/work/proj/"}) {
		t.Fatalf("project history = %q, want the one remembered directory", got)
	}
}

func TestRememberProjectHistoryUsesHostPathEquality(t *testing.T) {
	path := dtDatabase(t, "remember.sqlite3")
	dtOK(t, rememberSources(path, "project:local", []string{"/work/proj/"}))
	dtOK(t, rememberSources(path, "project:local", []string{"/work//proj/."}))
	connection := dtOpen(t, path)
	history := dtMust(readMountHistory(connection))
	if got := history["project:local"]; !slices.Equal(got, []string{"/work//proj/."}) {
		t.Fatalf("history = %q", got)
	}
}

func TestRememberWindowsProjectHistoryKeepsDistinctPrefixes(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows host paths")
	}
	if !core.HostPathEqual(`C:\work\repo`, `C:/work/repo`) {
		t.Fatal("Windows root separators should compare equal")
	}
	if !core.HostPathEqual(`\\server\share\repo`, `//server/share/repo`) {
		t.Fatal("Windows UNC separators should compare equal")
	}
	path := dtDatabase(t, "windows-history.sqlite3")
	dtOK(t, rememberSources(path, "project:local", []string{`\\server\share\repo`, `\server\share\repo`}))
	connection := dtOpen(t, path)
	history := dtMust(readMountHistory(connection))
	if got := history["project:local"]; !slices.Equal(got, []string{`\\server\share\repo`, `\server\share\repo`}) {
		t.Fatalf("history = %q", got)
	}
}
