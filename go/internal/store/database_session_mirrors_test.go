// Port of the tests in mj-store/src/database/session_mirrors.rs.

package store

import (
	"path/filepath"
	"reflect"
	"strings"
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
	connection, err := open(path)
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
	connection, err := open(path)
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
	connection, err := open(path)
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
		connection, err := open(path)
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

func TestPublicationFollowsCurrentRecoveryCopies(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_PUBLICATION_COPY", "publication-copy", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("mirror", "project")
	id := record.ID
	source := core.LocalPathFixture("/srv/project")
	record.Target = nil
	record.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           core.Join(source, ".mj/clones/"+id),
		Branch:                 "main",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             dtPtr(strings.Repeat("1", 40)),
	}
	dtOK(t, SaveSession(&record))
	load := func() *core.SessionRecord {
		t.Helper()
		cached := dtMust(LoadSessionRecord(id))
		durable := dtMust(ReadDurableSessionRecord(id))
		dtEqual(t, cached.RecoverySHA256(), durable.RecoverySHA256())
		dtEqual(t, cached.CurrentPublication(), durable.CurrentPublication())
		return cached
	}
	apply := func(evidence core.PublicationAssessment, want bool) {
		t.Helper()
		dtEqual(t, dtMust(SetPublicationAssessmentIfCurrent(id, &evidence)), want)
		if want {
			current := load().CurrentPublication()
			if current == nil || current.State != evidence.State {
				t.Fatalf("committed publication = %+v, want %v", current, evidence.State)
			}
		}
	}
	// An archive-only verdict must still round-trip with its original digest.
	legacy := core.PublicationAssessment{RecoverySHA256: record.Checkpoint.Sha256, State: core.PublicationStatePublished}
	dtOK(t, committedExecute(writer.Writer(), "restore legacy assessment", func(conn *Connection) error {
		_, err := conn.Exec(`UPDATE sessions SET publication_json=json_object('checkpoint_sha256', ?2, 'state', 'published')
                            WHERE session_id=?1`, id, record.Checkpoint.Sha256)
		return err
	}))
	dtEqual(t, load().RecoveryPublicationState(), core.PublicationStatePublished)
	conditional := core.PublicationAssessment{
		RecoverySHA256: record.Checkpoint.Sha256,
		State:          core.PublicationStateUnknown,
		SourceTags: &core.SourceTagEvidence{
			Repository: source,
			Origin:     "https://github.com/acme/app.git",
			Tags:       map[string]string{"refs/tags/local": strings.Repeat("2", 40)},
		},
	}
	apply(conditional, true)
	restored := load()
	dtEqual(t, restored.CurrentPublication().SourceTags, conditional.SourceTags)
	dtEqual(t, restored.RecoveryPublicationState(), core.PublicationStateUnknown)
	dtTrue(t, restored.CanArchivePublishedWork())
	apply(legacy, true)
	dtMust(PublishGeneration(id, 1, 6, "first", "{}", true))
	if load().CurrentPublication() != nil {
		t.Fatal("an archive verdict must not authorize removal of a new mirror")
	}
	apply(legacy, false)
	first := dtMust(LoadPublishedGeneration(id))
	unsealed := core.PublicationAssessment{RecoverySHA256: first.RecoverySHA256(record.Checkpoint), State: core.PublicationStateUnknown}
	apply(unsealed, true)
	dtOK(t, committedExecute(writer.Writer(), "seal mirror", func(conn *Connection) error {
		_, err := SealPublishedGeneration(conn, id, first.Generation)
		return err
	}))
	if load().CurrentPublication() != nil {
		t.Fatal("sealing must invalidate an earlier assessment")
	}
	apply(unsealed, false)
	sealed := core.PublicationAssessment{RecoverySHA256: load().RecoverySHA256(), State: core.PublicationStatePublished}
	apply(sealed, true)
	// An older archive-only reader checks checkpoint_sha256 against the archive.
	db := dtMust(openReader(DatabasePath()))
	var storedDigest string
	err := db.QueryRow("SELECT json_extract(publication_json, '$.checkpoint_sha256') FROM sessions WHERE session_id=?1", id).Scan(&storedDigest)
	db.Close()
	dtOK(t, err)
	dtEqual(t, storedDigest, sealed.RecoverySHA256)
	if storedDigest == legacy.RecoverySHA256 {
		t.Fatal("an archive-only reader could use the mixed verdict")
	}
	dtMust(PublishGeneration(id, 2, 6, "second", "{}", true))
	if load().CurrentPublication() != nil {
		t.Fatal("the replacement mirror inherited the first mirror's assessment")
	}
	apply(sealed, false)

	second := core.PublicationAssessment{RecoverySHA256: load().RecoverySHA256(), State: core.PublicationStateUnknown, Dirty: true}
	apply(second, true)
	dtOK(t, committedExecute(writer.Writer(), "replace checkpoint", func(conn *Connection) error {
		_, err := conn.Exec("UPDATE session_checkpoints SET sha256=?2 WHERE session_id=?1", id, strings.Repeat("b", 64))
		return err
	}))
	if load().CurrentPublication() != nil {
		t.Fatal("a changed checkpoint inherited an obsolete dirty flag")
	}
	apply(second, false)
	dtOK(t, committedExecute(writer.Writer(), "remove checkpoint", func(conn *Connection) error {
		_, err := conn.Exec("DELETE FROM session_checkpoints WHERE session_id=?1", id)
		return err
	}))
	mirror := dtMust(LoadPublishedGeneration(id))
	onlyMirror := core.PublicationAssessment{RecoverySHA256: mirror.RecoverySHA256(nil), State: core.PublicationStateUnknown}
	apply(onlyMirror, true)
	resumed := load()
	resumed.State = core.SessionStateRunning
	dtOK(t, SaveLifecycleSession(resumed))
	apply(onlyMirror, false)
}

func TestWorkspacePublicationRejectedAfterSourceRepair(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_PUBLICATION_SOURCE", "publication-source", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("workspace", "project")
	project := projectsTestSnapshot("app")
	project.NetworkSources["app"] = core.NetworkGitSource{FetchURL: "https://github.com/acme/app.git"}
	record.Project = &project
	dtOK(t, SaveSession(&record))
	evidence := core.PublicationAssessment{RecoverySHA256: record.PublicationSHA256(), State: core.PublicationStatePublished}
	dtTrue(t, dtMust(SetPublicationAssessmentIfCurrent(record.ID, &evidence)))
	current := dtMust(LoadSessionRecord(record.ID))
	dtTrue(t, current.CanArchivePublishedWork())

	// A source repair leaves the checkpoint intact. An old worker finishing
	// against the original remote must not overwrite the new verdict.
	repaired := projectsTestClone(t, *current.Project)
	repaired.NetworkSources["app"] = core.NetworkGitSource{FetchURL: "https://github.com/acme/moved.git"}
	current.Project = &repaired
	dtOK(t, SaveSession(current))
	current = dtMust(LoadSessionRecord(record.ID))
	dtEqual(t, current.RecoverySHA256(), record.RecoverySHA256())
	if current.CurrentPublication() != nil {
		t.Fatal("a repaired source inherited the old publication verdict")
	}
	fresh := core.PublicationAssessment{RecoverySHA256: current.PublicationSHA256(), State: core.PublicationStateUnknown}
	dtTrue(t, dtMust(SetPublicationAssessmentIfCurrent(record.ID, &fresh)))
	dtEqual(t, dtMust(SetPublicationAssessmentIfCurrent(record.ID, &evidence)), false)
	durable := dtMust(ReadDurableSessionRecord(record.ID))
	dtEqual(t, durable.CurrentPublication(), &fresh)
}
