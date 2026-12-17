// Port of the tests in mj-store/src/database/session_mirrors.rs.

package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestSessionMirrorPublicationAndCascade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	record := session("mirror", "project")
	if err := saveNewSessionTo(path, &record, nil, false, false); err != nil {
		t.Fatal(err)
	}
	connection, err := openWritable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	first, err := publishWith(connection, "mirror", 1, 2, "first", "{}", false)
	if err != nil {
		t.Fatal(err)
	}
	published, ok := first.(PublishOutcomePublished)
	if !ok {
		t.Fatal("first publication was stale")
	}
	if published.ReplacedBuildDir != nil {
		t.Fatalf("replaced build dir = %v", *published.ReplacedBuildDir)
	}
	if published.Generation != 1 {
		t.Fatalf("generation = %d", published.Generation)
	}
	var stored string
	if err := connection.QueryRow("SELECT published_at FROM session_mirrors WHERE session_id='mirror'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	storedAt, err := time.Parse(time.RFC3339, stored)
	if err != nil {
		t.Fatal(err)
	}
	if storedAt.UnixMilli() != published.PublishedAtMs {
		t.Fatalf("stored %d ms, published %d ms", storedAt.UnixMilli(), published.PublishedAtMs)
	}
	stale, err := publishWith(connection, "mirror", 1, 3, "stale", "{}", false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stale, PublishOutcomeStale{}) {
		t.Fatalf("publish generation 1 again: %#v, want stale", stale)
	}
	sealedRows := func(want bool) {
		t.Helper()
		var sealed bool
		if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM session_mirror_seals s JOIN session_mirrors m USING(session_id) WHERE s.generation=m.generation)").Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		if sealed != want {
			t.Fatalf("sealed = %v, want %v", sealed, want)
		}
	}
	tx, err := connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if sealedNow, err := SealPublishedGeneration(tx, "mirror", 1); err != nil || !sealedNow {
		t.Fatalf("seal generation 1 = %v, %v", sealedNow, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	sealedRows(true)
	second, err := publishWith(connection, "mirror", 2, 4, "second", "{}", false)
	if err != nil {
		t.Fatal(err)
	}
	if published, ok := second.(PublishOutcomePublished); !ok || published.ReplacedBuildDir == nil ||
		*published.ReplacedBuildDir != "first" || published.Generation != 2 {
		t.Fatalf("second publication = %#v", second)
	}
	tx, err = connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if sealedNow, err := SealPublishedGeneration(tx, "mirror", 1); err != nil || sealedNow {
		t.Fatalf("seal the replaced generation = %v, %v", sealedNow, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	sealedRows(false)
	has, err := hasCheckpointWith(connection, "mirror")
	if err != nil || !has {
		t.Fatalf("has checkpoint %v, %v", has, err)
	}
	if _, err := connection.Exec("DELETE FROM sessions WHERE session_id='mirror'"); err != nil {
		t.Fatal(err)
	}
	has, err = hasCheckpointWith(connection, "mirror")
	if err != nil || has {
		t.Fatalf("has checkpoint after the session is gone %v, %v", has, err)
	}
}

func TestLifecycleIntentFencesOrdinaryPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	record := session("mirror", "project")
	if err := saveNewSessionTo(path, &record, nil, false, false); err != nil {
		t.Fatal(err)
	}
	connection, err := openWritable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := publishWith(connection, "mirror", 1, 1, "first", "{}", false); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("INSERT INTO session_suspend_generations(session_id, generation) VALUES ('mirror', 1)"); err != nil {
		t.Fatal(err)
	}
	ordinary, err := publishWith(connection, "mirror", 2, 2, "ordinary", "{}", false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ordinary, PublishOutcomeStale{}) {
		t.Fatalf("ordinary publication = %#v, want stale", ordinary)
	}
	final, err := publishWith(connection, "mirror", 2, 2, "final", "{}", true)
	if err != nil {
		t.Fatal(err)
	}
	if published, ok := final.(PublishOutcomePublished); !ok || published.Generation != 2 {
		t.Fatalf("final publication = %#v", final)
	}
}

func TestLifecycleGenerationSurvivesProvisioningAndRunningWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	record := session("mirror", "project")
	if err := saveNewSessionTo(path, &record, nil, false, false); err != nil {
		t.Fatal(err)
	}
	connection, err := openWritable(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("INSERT INTO session_suspend_generations(session_id, generation) VALUES ('mirror', 1)"); err != nil {
		t.Fatal(err)
	}
	connection.Close()
	for _, state := range []core.SessionState{core.SessionStateProvisioning, core.SessionStateError, core.SessionStateRunning} {
		record.State = state
		if err := saveLifecycleSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
		connection, err := openWritable(path)
		if err != nil {
			t.Fatal(err)
		}
		var generation int64
		err = connection.QueryRow("SELECT generation FROM session_suspend_generations WHERE session_id='mirror'").Scan(&generation)
		connection.Close()
		if err != nil {
			t.Fatal(err)
		}
		if generation != 1 {
			t.Fatalf("%v: generation %d, want 1", state, generation)
		}
	}
}
