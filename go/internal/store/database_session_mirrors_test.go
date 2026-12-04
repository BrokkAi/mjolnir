// Port of the tests in mj-store/src/database/session_mirrors.rs.

package store

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestSessionMirrorPublicationAndCascade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	record := session("mirror", "project")
	if err := saveNewSessionTo(path, &record, nil, false, false); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	first := "first"
	for _, step := range []struct {
		generation, ordinal int64
		build               string
		want                PublishOutcome
	}{
		{1, 2, "first", PublishOutcomePublished{ReplacedBuildDir: nil}},
		{1, 3, "stale", PublishOutcomeStale{}},
		{2, 4, "second", PublishOutcomePublished{ReplacedBuildDir: &first}},
	} {
		got, err := publishWith(connection, "mirror", step.generation, step.ordinal, step.build, "{}")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, step.want) {
			t.Fatalf("publish generation %d: %#v, want %#v", step.generation, got, step.want)
		}
	}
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
