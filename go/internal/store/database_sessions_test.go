// Port of the tests in mj-store/src/database/sessions.rs.

package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// loadedSession unwraps a session read the test expects to find; a
// failure panics, failing the test.
func loadedSession(record *core.SessionRecord, err error) core.SessionRecord {
	if err != nil {
		panic(err)
	}
	if record == nil {
		panic("session record is missing")
	}
	return *record
}

func TestClosingConsentReadsLegacyRowsAndRoundTripsAcceptedOrigins(t *testing.T) {
	legacyRecord, err := decodeClosingConsent(`{"consent":{"discard_untracked":{"Shown":[
 {"KeepDirFile":{"checkout":{"repository_id":"workspace","checkout_path":""},"path":"a","identity":"abc"}},
 {"KeepDirFile":{"checkout":{"repository_id":"workspace","checkout_path":""},"path":"b","identity":"xyz"}},
 {"Path":{"checkout":{"repository_id":"workspace","checkout_path":""},"path":"file","identity":"abc"}}
 ]},"abort_operations":{"Shown":[]}}}`)
	if err != nil {
		t.Fatal(err)
	}
	encodedConsent, err := databaseMarshalJSON(legacyRecord)
	if err != nil || !strings.Contains(string(encodedConsent), `"discard_untracked":"Any"`) || !strings.Contains(string(encodedConsent), `"abort_operations":"None"`) {
		t.Fatalf("re-encoded %s: %v", encodedConsent, err)
	}
	for _, invalid := range []string{`true`, `null`, `"Shown"`, `{"Shown":null}`, `{"Shown":{}}`, `{"Shown":[],"Other":[]}`} {
		if _, err := decodeClosingConsent(`{"discard_untracked":` + invalid + `}`); err == nil {
			t.Fatalf("accepted invalid consent %s", invalid)
		}
	}
	for _, legacy := range []string{"{}", `{"without_checkpoint":true}`} {
		decoded, err := decodeClosingConsent(legacy)
		if err != nil {
			t.Fatal(err)
		}
		if len(decoded.AcceptedOrigins) != 0 {
			t.Fatalf("%s: accepted origins %v", legacy, decoded.AcceptedOrigins)
		}
		var consent core.SuspendConsent
		if err := json.Unmarshal([]byte(legacy), &consent); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(decoded.Consent, &consent) {
			t.Fatalf("%s: consent %+v, want %+v", legacy, decoded.Consent, &consent)
		}
	}
	record := closingConsentRecord{
		Consent: &core.SuspendConsent{},
		AcceptedOrigins: map[string]core.AcceptedOrigin{
			"repo": {Kind: core.AcceptedOriginKindURL, URL: "https://example.test/repo"},
		},
	}
	encoded, err := databaseMarshalJSON(record)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeClosingConsent(string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.Consent, record.Consent) {
		t.Fatalf("consent %+v", decoded.Consent)
	}
	if !reflect.DeepEqual(decoded.AcceptedOrigins, record.AcceptedOrigins) {
		t.Fatalf("accepted origins %+v, want %+v", decoded.AcceptedOrigins, record.AcceptedOrigins)
	}
	var strict core.SuspendConsent
	if json.Unmarshal([]byte(`{"accepted_origins":{}}`), &strict) == nil {
		t.Fatal("a bare consent accepted an unknown member")
	}
}

// A local bare session's worker root and project are paths on this machine:
// on Windows, drive paths under the data layout's workers directory, which the
// store must record and read back and cleanup must accept as the session's. A
// root that is relative, that climbs out with `..`, or that is rooted on
// whichever drive is current (`\workers\<id>` on Windows) is refused.
func TestALocalBareSessionRecordsThisMachinesOwnPaths(t *testing.T) {
	layout := core.DataLayoutAt(filepath.Join(t.TempDir(), "Données d'application", "mjolnir"))
	project := filepath.Join(t.TempDir(), "mon projet")
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("local-paths", "project")
	record.State = core.SessionStateDisconnected
	record.NativeSessionID = nil
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	record.TargetRuntime = &settings
	record.ProjectDirectory = &project
	root := layout.WorkerRoot(record.ID)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded := loadedSession(loadSessionWith(connection, record.ID, configuredSessionsRoot()))
	connection.Close()
	if !reflect.DeepEqual(loaded.Target, record.Target) || loaded.ProjectDirectory == nil || *loaded.ProjectDirectory != project {
		t.Fatalf("read back %#v in %v, want %#v in %q", loaded.Target, loaded.ProjectDirectory, record.Target, project)
	}
	if err := core.VerifyLocator(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}, record.ID); err != nil {
		t.Fatal(err)
	}

	separator := string(filepath.Separator)
	unsafe := []string{
		filepath.Join("workers", record.ID),
		layout.WorkersDir() + separator + ".." + separator + record.ID,
	}
	if runtime.GOOS == "windows" {
		unsafe = append(unsafe, `\workers\`+record.ID)
	}
	for _, root := range unsafe {
		refused := record
		refused.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
		if err := SaveSessionTo(path, &refused); err == nil {
			t.Fatalf("the store recorded the local bare worker root %q", root)
		}
		if err := core.VerifyLocator(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}, record.ID); err == nil {
			t.Fatalf("cleanup accepted the local bare worker root %q", root)
		}
	}
}

func TestAdoptionCutIsRejectedIfProjectionWasReplacedWhileWaiting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adoption-generation.sqlite3")
	record := session("adoption-generation", "project")
	record.State = core.SessionStateDisconnected
	record.NativeSessionID = nil
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/adoption-generation")}
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	projection := core.MaterializedSessionEmpty(record.ID)
	snapshot := core.NewRelaySnapshot(record.ID)
	baseline := core.LiveSessionBaseline{
		DeliveredInitialPrompts: []core.LiveQueuedCommand{},
		State:                   snapshot.OperationalState(),
		Queue:                   []core.LiveQueuedCommand{},
		Questions:               []core.ElicitationRequest{},
	}
	if err := SaveMaterializedSessionTo(path, &projection); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	expectedGeneration := uint64(0)
	_, err = installAdoptedSessionWith(connection, record, &AdoptionCut{Projection: projection, Baseline: baseline},
		&expectedGeneration, "2030-01-01T00:00:00Z")
	var superseded *ProjectionSupersededError
	if !errors.As(err, &superseded) {
		t.Fatalf("install = %v, want a superseded projection", err)
	}
}

func TestAdoptionRebuildsAMissingProjectionRowForAnExistingSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adoption-missing-projection.sqlite3")
	record := session("adoption-missing-projection", "project")
	record.State = core.SessionStateDisconnected
	record.NativeSessionID = nil
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/adoption-missing-projection")}
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Exec("DELETE FROM materialized_sessions WHERE session_id = ?1", record.ID); err != nil {
		t.Fatal(err)
	}
	snapshot := core.NewRelaySnapshot(record.ID)
	state := snapshot.OperationalState()
	state.LatestOrdinal = 4
	state.LatestDigest = EventDigest(4)
	baseline := core.LiveSessionBaseline{
		DeliveredInitialPrompts: []core.LiveQueuedCommand{},
		State:                   state,
		Queue:                   []core.LiveQueuedCommand{},
		Questions:               []core.ElicitationRequest{},
	}
	projection := core.MaterializedSessionEmpty(record.ID)
	projection.AppliedEventOrdinal = 4
	projection.AppliedEventDigest = EventDigest(4)
	if _, err := installAdoptedSessionWith(connection, record, &AdoptionCut{Projection: projection, Baseline: baseline},
		nil, "2030-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	var ordinal, generation uint64
	if err := connection.QueryRow("SELECT applied_event_ordinal, projection_generation FROM materialized_sessions WHERE session_id = ?1", record.ID).
		Scan(&ordinal, &generation); err != nil {
		t.Fatal(err)
	}
	if ordinal != 4 || generation != 0 {
		t.Fatalf("(%d, %d), want (4, 0)", ordinal, generation)
	}
}

// A retry repeats the workspace guess of the adoption that installed the
// record, as the daemon's published state gives it. The saves in between carry
// records that do not know the guess, and another adoption of the same path
// must not replace it (#2482).
func TestAdoptionKeepsTheWorkspaceGuessItInstalledWith(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_ADOPTION_GUESS", "adoption-guess", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	install := func(record core.SessionRecord) core.SessionRecord {
		t.Helper()
		accepted := dtMust(EnqueueAdoptedSession(t.Context(), record, nil, nil, "2030-01-01T00:00:00Z", struct{}{}))
		reply := dtMust(accepted.Finish())
		dtOK(t, reply.Err)
		return reply.Value
	}
	for id, guess := range map[string]string{"guessed": "/srv/guessed", "recorded": ""} {
		record := session(id, "project")
		record.State = core.SessionStateDisconnected
		record.NativeSessionID = nil
		record.Checkpoint = nil
		record.Target = core.TargetLocatorSshBare{Host: "box.test", Workspace: "/srv/" + id}
		record.AdoptedWorkspaceGuess = guess
		published := func(after string) core.SessionRecord {
			t.Helper()
			committed := dtMust(WriterCommittedState())
			if committed == nil {
				t.Fatal("the writer publishes no state")
			}
			current, _ := committed.State.Sessions.Get(id)
			if current.AdoptedWorkspaceGuess != guess {
				t.Fatalf("after %s the published guess is %q, want %q", after, current.AdoptedWorkspaceGuess, guess)
			}
			return current
		}
		installed := install(record)
		dtEqual(t, installed.AdoptedWorkspaceGuess, guess)
		published("the installation")

		unaware := installed
		unaware.AdoptedWorkspaceGuess = ""
		dtOK(t, SaveSession(&unaware))
		published("a session save")
		failed := dtMust(RecordAdoptionFailureIfCurrent(&installed, "unreachable", "2030-01-01T00:00:01Z"))
		if failed == nil || failed.LastError == nil || *failed.LastError != "unreachable" {
			t.Fatalf("recorded failure: %+v", failed)
		}

		other := published("a failed attachment")
		other.AdoptedWorkspaceGuess = "/srv/another"
		dtEqual(t, install(other).AdoptedWorkspaceGuess, guess)
		published("the retry")
	}
}

// The unguarded catch-up must not resurrect a lifecycle that won before
// publication.
func TestAdoptionConnectionPublicationDoesNotResurrectAStoppedWorker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adoption-race.sqlite3")
	expected := session("adoption-owner", "project")
	expected.State = core.SessionStateDisconnected
	expected.NativeSessionID = nil
	expected.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/" + expected.ID)}
	if err := SaveSessionTo(path, &expected); err != nil {
		t.Fatal(err)
	}
	stopped := expected
	stopped.State = core.SessionStateStopped
	stopped.Target = nil
	if err := SaveSessionTo(path, &stopped); err != nil {
		t.Fatal(err)
	}
	opened, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	stopped = loadedSession(loadSessionWith(opened, expected.ID, configuredSessionsRoot()))
	opened.Close()
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	late := "late-native"
	if _, err := publishAdoptionConnectedWith(connection, &expected, &late, "2030-01-01T00:00:00Z"); err == nil {
		t.Fatal("a late adoption publication resurrected a stopped worker")
	}
	if current := loadedSession(loadSessionWith(connection, expected.ID, configuredSessionsRoot())); !reflect.DeepEqual(current, stopped) {
		t.Fatalf("session = %#v, want %#v", current, stopped)
	}
}

// The session actor settles a worker's harness failure while an adoption of
// that worker may still be attaching. The adoption's late writes must leave
// the settled record as it is.
func TestLateAdoptionWritesPreserveASettledHarnessFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adoption-settled.sqlite3")
	expected := session("adoption-owner", "project")
	expected.State = core.SessionStateDisconnected
	expected.NativeSessionID = nil
	expected.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/" + expected.ID)}
	if err := SaveSessionTo(path, &expected); err != nil {
		t.Fatal(err)
	}
	failed := expected
	cause := "harness preparation failed"
	failed.State = core.SessionStateError
	failed.LastError = &cause
	if err := SaveSessionTo(path, &failed); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	settled := loadedSession(loadSessionWith(connection, expected.ID, configuredSessionsRoot()))
	native := "late-native"
	if _, err := publishAdoptionConnectedWith(connection, &expected, &native, "2030-01-01T00:00:00Z"); err == nil {
		t.Fatal("a late adoption publication revived a failed session")
	}
	if _, err := recordAdoptionFailureIfCurrentTo(path, &expected, "orphan adoption failed", "2030-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if current := loadedSession(loadSessionWith(connection, expected.ID, configuredSessionsRoot())); !reflect.DeepEqual(current, settled) {
		t.Fatalf("session = %#v, want %#v", current, settled)
	}
}

func TestSessionMirrorLossWritersPreserveCheckpoints(t *testing.T) {
	for _, kind := range []string{"none", "mirror", "legacy"} {
		path := filepath.Join(t.TempDir(), "store.sqlite")
		record := session("session", "project")
		record.State = core.SessionStateDisconnected
		record.NativeSessionID = nil
		record.Checkpoint = nil
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
		connection, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		exec := func(query string) {
			t.Helper()
			if _, err := connection.Exec(query); err != nil {
				t.Fatalf("%s: %v\n%s", kind, err, query)
			}
		}
		if kind == "mirror" {
			exec("INSERT INTO session_mirrors (session_id,generation,capture_ordinal,published_at,build_dir,manifest_json) VALUES ('session', 1, 1, '2026-01-01T00:00:00Z', 'build', '{}')")
		} else if kind == "legacy" {
			exec("INSERT INTO session_checkpoints(session_id, archive_path, sha256, created_at, event_frontier) VALUES ('session', CAST('archive' AS BLOB), 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'now', 1)")
		}
		lost := record
		lost.State = core.SessionStateLost
		lost.Target = nil
		saved, err := saveLostIfNoCheckpointWith(connection, &lost)
		if err != nil {
			t.Fatal(err)
		}
		if saved != (kind == "none") {
			t.Fatalf("%s: saved %v", kind, saved)
		}
		var state string
		if err := connection.QueryRow("SELECT state FROM sessions WHERE session_id='session'").Scan(&state); err != nil {
			t.Fatal(err)
		}
		wantState := "disconnected"
		if kind == "none" {
			wantState = "lost"
		}
		if state != wantState {
			t.Fatalf("%s: state %q, want %q", kind, state, wantState)
		}
		exec("UPDATE sessions SET state='disconnected' WHERE session_id='session'")
		expected := core.SessionStateError
		if kind == "none" {
			expected = core.SessionStateLost
		}
		marked, changed, err := markSessionTargetMissingTo(path, "session", "absent", "now")
		if err != nil {
			t.Fatal(err)
		}
		if !changed || marked != expected {
			t.Fatalf("%s: marked %q (changed %v), want %q", kind, marked, changed, expected)
		}
		exec("UPDATE sessions SET state='disconnected' WHERE session_id='session'")
		current := loadedSession(loadSessionWith(connection, "session", configuredSessionsRoot()))
		refused, err := refuseAdoptionWith(connection, &current, "absent", "now")
		if err != nil {
			t.Fatal(err)
		}
		if refused.State != expected {
			t.Fatalf("%s: refused state %q, want %q", kind, refused.State, expected)
		}
	}
}

// Hard-won: b8acf76: a legacy refusal rewrote concurrent title/notification edits from a stale record.
func TestLegacyAdoptionRefusalPreservesConcurrentEditsAndResourceOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-adoption.sqlite3")
	expected := session("legacy-owner", "project")
	expected.State = core.SessionStateDisconnected
	expected.NativeSessionID = nil
	expected.Checkpoint = nil
	diagnosis := "previous diagnosis"
	expected.LastError = &diagnosis
	expected.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/" + expected.ID)}
	if err := SaveSessionTo(path, &expected); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Exec("UPDATE sessions SET title='concurrent edit', notifications_ignored=1 WHERE session_id=?1", expected.ID); err != nil {
		t.Fatal(err)
	}
	refused, err := refuseAdoptionWith(connection, &expected, "legacy refusal", "2030-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if refused.Title != "concurrent edit" {
		t.Fatalf("title = %q", refused.Title)
	}
	if !refused.NotificationsIgnored {
		t.Fatal("the refusal reverted the notification choice")
	}
	if refused.State != core.SessionStateLost {
		t.Fatalf("state = %v, want lost", refused.State)
	}
	if refused.Target != nil {
		t.Fatal("the refusal kept the worker")
	}
	if refused.LastError == nil || *refused.LastError != "previous diagnosis\nlegacy refusal" {
		t.Fatalf("last error = %v", refused.LastError)
	}
	// A later lifecycle owner cannot be detached by the same stale refusal.
	stopped := refused
	stopped.State = core.SessionStateStopped
	if err := SaveSessionTo(path, &stopped); err != nil {
		t.Fatal(err)
	}
	stopped = loadedSession(loadSessionWith(connection, expected.ID, configuredSessionsRoot()))
	if _, err := refuseAdoptionWith(connection, &expected, "late refusal", "2030-01-01T00:00:01Z"); err == nil {
		t.Fatal("a stale refusal detached a later owner")
	}
	if current := loadedSession(loadSessionWith(connection, expected.ID, configuredSessionsRoot())); !reflect.DeepEqual(current, stopped) {
		t.Fatalf("session = %#v, want %#v", current, stopped)
	}
}

// Hard-won: de056ae: a late adoption failure overwrote a successful worker connection.
func TestAStaleAdoptionFailurePreservesTheConnectedOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adoption.sqlite3")
	stale := session("adoption-owner", "project")
	stale.State = core.SessionStateDisconnected
	stale.NativeSessionID = nil
	if err := SaveSessionTo(path, &stale); err != nil {
		t.Fatal(err)
	}
	surviving := "surviving-native"
	if _, err := markSessionWorkerConnectedTo(path, stale.ID, &surviving, "2030-01-01T00:00:00Z", false); err != nil {
		t.Fatal(err)
	}
	current := loadedSession(recordAdoptionFailureIfCurrentTo(path, &stale, "late failure", "2030-01-01T00:00:01Z"))
	if current.State != core.SessionStateRunning {
		t.Fatalf("state = %v, want running", current.State)
	}
	if current.NativeSessionID == nil || *current.NativeSessionID != "surviving-native" {
		t.Fatalf("native session = %v", current.NativeSessionID)
	}
	if current.LastError != nil {
		t.Fatalf("last error = %q", *current.LastError)
	}
	saved, err := LoadStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := *saved.Sessions.Index(stale.ID); !reflect.DeepEqual(got, current) {
		t.Fatalf("saved = %#v, want %#v", got, current)
	}
	// Hard-won: 3210bf3: a captured failure owner must not outlive identity changes.
	for _, field := range []string{"profile", "target"} {
		changed := stale
		diagnosis := "new owner's diagnosis"
		changed.LastError = &diagnosis
		switch field {
		case "profile":
			changed.LastProfile += "-new"
		case "target":
			changed.TargetTemplateID += "-new"
		}
		if err := SaveSessionTo(path, &changed); err != nil {
			t.Fatal(err)
		}
		state, err := LoadStateFrom(path)
		if err != nil {
			t.Fatal(err)
		}
		expected := *state.Sessions.Index(stale.ID)
		actual := loadedSession(recordAdoptionFailureIfCurrentTo(path, &stale, "stale refusal", "2030-01-01T00:00:02Z"))
		if !reflect.DeepEqual(actual, expected) {
			t.Fatalf("%s change: session = %#v, want %#v", field, actual, expected)
		}
	}
}

// Hard-won: #1538: a resume save overwrote a Container settings edit made while it provisioned
func TestResumeAndRollbackPreserveEditsCommittedAfterTheirSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resume.sqlite3")
	original := session("resume-owner", "project")
	if err := SaveSessionTo(path, &original); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Exec(`UPDATE sessions SET session_title_override = 'renamed during resume',
                 acp_session_title = 'new worker title', draft_input = 'new draft',
                 archived = 1, viewed_through_event_ordinal = 99 WHERE session_id = ?1`, original.ID); err != nil {
		t.Fatal(err)
	}
	provisioning := original
	provisioning.State = core.SessionStateProvisioning
	provisioning.Target = nil
	resumed := "resumed-native"
	provisioning.NativeSessionID = &resumed
	provisioning.AdditionalMounts = nil
	if err := saveResumedSessionTo(path, &provisioning, nil); err != nil {
		t.Fatal(err)
	}
	current := loadedSession(loadSessionWith(connection, original.ID, configuredSessionsRoot()))
	if current.State != core.SessionStateProvisioning {
		t.Fatalf("state = %v, want provisioning", current.State)
	}
	if !reflect.DeepEqual(current.NativeSessionID, provisioning.NativeSessionID) {
		t.Fatalf("native session = %v", current.NativeSessionID)
	}
	if !reflect.DeepEqual(current.AdditionalMounts, original.AdditionalMounts) {
		t.Fatalf("mounts = %#v, want %#v", current.AdditionalMounts, original.AdditionalMounts)
	}
	if current.SessionTitleOverride == nil || *current.SessionTitleOverride != "renamed during resume" {
		t.Fatalf("title override = %v", current.SessionTitleOverride)
	}
	if current.ACPSessionTitle == nil || *current.ACPSessionTitle != "new worker title" {
		t.Fatalf("ACP title = %v", current.ACPSessionTitle)
	}
	if current.DraftInput != "new draft" {
		t.Fatalf("draft = %q", current.DraftInput)
	}
	if !current.Archived {
		t.Fatal("archive choice was reverted")
	}
	if current.ViewedThroughEventOrdinal != 99 {
		t.Fatalf("viewed through = %d, want 99", current.ViewedThroughEventOrdinal)
	}

	var allocation core.SessionResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 16 << 30}
	mounts := []core.AdditionalMount{{
		Source:      "/new/source",
		Destination: "/new/destination",
		Access:      core.MountAccessRo,
	}}
	if _, err := setSessionContainerSettingsTo(path, original.ID, &ValidatedContainerSettings{
		Change:   core.ContainerSettingsChange{ResourceAllocation: allocation, Mounts: mounts},
		Baseline: ContainerSettingsBaselineOf(&current),
	}, "2026-11-13T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	// The converted-checkpoint publication still holds the provisioning snapshot.
	provisioning.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "converted.hel.zip",
		Sha256:        strings.Repeat("c", 64),
		CreatedAt:     "2026-11-13T00:01:00Z",
		EventFrontier: 1,
	}
	if err := saveResumedSessionTo(path, &provisioning, nil); err != nil {
		t.Fatal(err)
	}
	converted := loadedSession(loadSessionWith(connection, original.ID, configuredSessionsRoot()))
	if !reflect.DeepEqual(converted.ResourceAllocation, allocation) {
		t.Fatalf("allocation = %#v, want %#v", converted.ResourceAllocation, allocation)
	}
	if !reflect.DeepEqual(converted.AdditionalMounts, mounts) {
		t.Fatalf("mounts = %#v, want %#v", converted.AdditionalMounts, mounts)
	}

	// Failure restores a snapshot captured before those independent edits.
	if err := saveResumedSessionTo(path, &original, nil); err != nil {
		t.Fatal(err)
	}
	rolledBack := loadedSession(loadSessionWith(connection, original.ID, configuredSessionsRoot()))
	if rolledBack.State != original.State {
		t.Fatalf("state = %v, want %v", rolledBack.State, original.State)
	}
	if !reflect.DeepEqual(rolledBack.AdditionalMounts, mounts) {
		t.Fatalf("mounts = %#v, want %#v", rolledBack.AdditionalMounts, mounts)
	}
	if !reflect.DeepEqual(rolledBack.ResourceAllocation, allocation) {
		t.Fatalf("allocation = %#v, want %#v", rolledBack.ResourceAllocation, allocation)
	}
	if !reflect.DeepEqual(rolledBack.SessionTitleOverride, current.SessionTitleOverride) {
		t.Fatalf("title override = %v", rolledBack.SessionTitleOverride)
	}
	if !reflect.DeepEqual(rolledBack.ACPSessionTitle, current.ACPSessionTitle) {
		t.Fatalf("ACP title = %v", rolledBack.ACPSessionTitle)
	}
	if rolledBack.DraftInput != current.DraftInput {
		t.Fatalf("draft = %q", rolledBack.DraftInput)
	}
	if rolledBack.Archived != current.Archived {
		t.Fatal("archive choice was reverted")
	}
	if rolledBack.ViewedThroughEventOrdinal != 99 {
		t.Fatalf("viewed through = %d, want 99", rolledBack.ViewedThroughEventOrdinal)
	}
}

// setSessionACPTitleAtProjectionTest is Rust's
// set_session_acp_title_at_projection_test.
func setSessionACPTitleAtProjectionTest(connection Queryer, sessionID string, ordinal uint64, digest string, title *string) error {
	generation, err := generationWith(connection, sessionID)
	if err != nil {
		return err
	}
	return setSessionACPTitleAtProjectionWith(connection, sessionID, generation, ordinal, digest, title)
}

func markSessionTargetMissingTo(path string, sessionID string, detail string, updatedAt string) (core.SessionState, bool, error) {
	return markSessionTargetMissingIfCurrentTo(path, sessionID, detail, updatedAt, nil, "")
}

func markSessionTargetMissingIfCurrentTo(path, sessionID, detail, updatedAt string, observedUpdatedAt *string, extraState core.SessionState) (core.SessionState, bool, error) {
	connection, err := open(path)
	if err != nil {
		return "", false, err
	}
	defer connection.Close()
	return markSessionTargetMissingWith(connection, sessionID, detail, updatedAt, observedUpdatedAt, extraState, core.SessionFailureTargetMissing)
}

func TestMarkRemovedHostSessionMissingIfCurrent(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_REMOVED_HOST", "removed-host", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("parent")
	dtOK(t, SaveSession(&parent))
	const now = "2026-12-15T00:00:00Z"
	for _, id := range []string{"moving", "checkpoint", "no-copy"} {
		child := CheckpointTestSession(id)
		child.State = core.SessionStateParked
		if id == "checkpoint" {
			child.Checkpoint = session(id, "project").Checkpoint
		}
		relation := testSubagent(parent.ID, id)
		dtOK(t, SaveSubagentSession(&child, &relation))
		dtEqual(t, dtMarked(MarkSessionTargetMissingIfCurrent(id, "missing", now, child.UpdatedAt)), (*core.SessionState)(nil))
		dtEqual(t, dtMarked(MarkRemovedHostSessionMissingIfCurrent(id, "removed", now, "stale")), (*core.SessionState)(nil))
		if id == "moving" {
			move := moveTestOperation(&child)
			dtOK(t, SaveMoveOperation(&move))
			dtEqual(t, dtMarked(MarkRemovedHostSessionMissingIfCurrent(id, "removed", now, child.UpdatedAt)), (*core.SessionState)(nil))
			dtEqual(t, loadedSession(ReadDurableSessionRecord(id)).State, core.SessionStateParked)
			continue
		}
		dtEqual(t, dtMarked(MarkRemovedHostSessionMissingIfCurrent(id, "removed", now, child.UpdatedAt)), dtPtr(core.SessionStateLost))
		saved := loadedSession(ReadDurableSessionRecord(id))
		dtEqual(t, saved.Checkpoint, child.Checkpoint)
		dtEqual(t, saved.DismissedFailure, core.FailureIdentityOf(&saved))
		report := SubagentFinishReport{
			Identity: core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTerminal},
			Report:   core.SubagentFinishedReport{ChildSessionID: id},
		}
		dtOK(t, EnqueueSubagentReportsWithLocallyReported(parent.ID, []SubagentFinishReport{report}, nil, LocalFinishReconcile{}))
	}
	dtEqual(t, len(dtMust(PendingMailboxEvents(10))), 0)

	// A top-level session has no parent that was told, so its loss follows the
	// rule of a running one and stays visible.
	for id, want := range map[string]core.SessionState{
		"lead-moving": core.SessionStateParked, "lead-checkpoint": core.SessionStateError, "lead-no-copy": core.SessionStateLost,
	} {
		lead := CheckpointTestSession(id)
		lead.State = core.SessionStateParked
		lead.Checkpoint = nil
		if id == "lead-checkpoint" {
			lead.Checkpoint = session(id, "project").Checkpoint
		}
		dtOK(t, SaveSession(&lead))
		if id == "lead-moving" {
			move := moveTestOperation(&lead)
			move.OperationID = "lead-move"
			dtOK(t, SaveMoveOperation(&move))
		}
		marked := dtMarked(MarkRemovedHostSessionMissingIfCurrent(id, "removed", now, lead.UpdatedAt))
		saved := loadedSession(ReadDurableSessionRecord(id))
		dtEqual(t, saved.State, want, id)
		if want == core.SessionStateParked {
			dtEqual(t, marked, (*core.SessionState)(nil), id)
			continue
		}
		dtEqual(t, marked, dtPtr(want), id)
		dtEqual(t, saved.LastError, dtPtr("removed"), id)
		dtEqual(t, saved.DismissedFailure, (*core.FailureIdentity)(nil), id)
	}

	// Hard-won: #2418: a failed start on a removed host was cleaned up forever.
	launch := CheckpointTestSession("launch")
	launch.State = core.SessionStateProvisioning
	dtOK(t, SaveSession(&launch))
	launch.State = core.SessionStateStartupCleanup
	launch.SetLastFailure("", "launch failed")
	dtOK(t, SaveLifecycleSession(&launch))
	connection := dtMust(open(DatabasePath()))
	defer connection.Close()
	dtMust(connection.Exec("INSERT OR REPLACE INTO session_create_intents(session_id, operation_id, remember_launch_choices, created_at) VALUES ('launch', 'create-launch', 0, ?1)", now))
	dtEqual(t, dtMarked(MarkRemovedHostSessionMissingIfCurrent("launch", "removed", now, launch.UpdatedAt)), dtPtr(core.SessionStateLost))
	dtEqual(t, dtMust(HasSessionCreateIntent("launch")), false)
	dtEqual(t, dtMust(SessionCreateEnd("launch")), CreateEnd(CreateEndFailed{Message: "launch failed\nremoved", Missing: false}))
	// A create whose record is gone left no session behind.
	dtEqual(t, dtMust(SessionCreateEnd("never-kept")), CreateEnd(CreateEndFailed{Message: "session never-kept no longer exists", Missing: true}))

	round, _, err := OpenOraclePoolRound(parent.ID, "question", []core.SubagentChoice{{Model: "first"}})
	dtOK(t, err)
	oracle := CheckpointTestSession("oracle")
	oracle.State = core.SessionStateParked
	relation := testSubagent(parent.ID, oracle.ID)
	relation.Kind = core.SubagentKindOracle
	relation.RequestKey = round.Members[0].DispatchKey
	dtOK(t, SaveSubagentSession(&oracle, &relation))
	dtEqual(t, dtMarked(MarkRemovedHostSessionMissingIfCurrent(oracle.ID, "removed", now, oracle.UpdatedAt)), dtPtr(core.SessionStateLost))
	entries := dtMust(PendingMailboxEvents(10))
	if len(entries) != 1 || !strings.Contains(entries[0].EventJSON, "the oracle stopped") {
		t.Fatalf("outstanding oracle question after retirement: %+v", entries)
	}
}

func TestLostSessionBlocksDiscardWithRecoveryCopy(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_LOST_COPY", "lost-copy", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, tc := range []struct {
		id         string
		state      core.SessionState
		mirror     bool
		checkpoint bool
		want       bool
	}{
		{id: "mirror", state: core.SessionStateLost, mirror: true, want: true},
		{id: "checkpoint", state: core.SessionStateLost, checkpoint: true, want: true},
		{id: "neither", state: core.SessionStateLost, want: false},
		{id: "destroyed-mirror", state: core.SessionStateDestroyedWithDataLoss, mirror: true, want: false},
	} {
		child := session(tc.id, "project")
		child.State = tc.state
		child.Target = nil
		if !tc.checkpoint {
			child.Checkpoint = nil
		}
		dtOK(t, SaveSession(&child))
		if tc.mirror {
			dtMust(PublishGeneration(tc.id, 1, 1, "build", MirrorManifestSHA256([]byte("{}")), false))
		}
		if keep := dtMust(LostSessionBlocksDiscard(tc.id)); keep != tc.want {
			t.Fatalf("%s blocks discard = %t, want %t", tc.id, keep, tc.want)
		}
	}
}

// A final capture of a Suspend accepted without origins records the origins
// its passing preflight observed, once: what it records first stays, and the
// consent it was accepted with is kept. A session without a stored consent, or
// no longer Closing, records nothing.
func TestFinalCaptureRecordsOriginsOnlyForAnAcceptanceThatRecordedNone(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	observed := map[string]core.AcceptedOrigin{"repo": {Kind: core.AcceptedOriginKindURL, URL: "/source/repo"}}
	other := map[string]core.AcceptedOrigin{"repo": {Kind: core.AcceptedOriginKindNoOrigin}}
	none := map[string]core.AcceptedOrigin{}

	record := session("history-only", "project")
	record.State = core.SessionStateRunning
	dtOK(t, SaveSession(&record))
	historyOnly := &core.SuspendConsent{HistoryOnly: true}
	dtOK(t, SaveSuspensionIntentWithOrigins(&record, nil, historyOnly, none, false, nil, core.CloseKindSuspend))
	full := &core.SuspendConsent{Interrupt: true}
	dtOK(t, SaveSuspensionIntentWithOrigins(&record, nil, full, none, false, nil, core.CloseKindSuspend))
	dtEqual(t, dtMust(RecordClosingAcceptedOriginsIfUnset(record.ID, observed)), observed)
	dtEqual(t, dtMust(RecordClosingAcceptedOriginsIfUnset(record.ID, other)), observed)
	dtEqual(t, dtMust(LoadClosingAcceptedOrigins(record.ID)), observed)
	dtEqual(t, *dtMust(LoadClosingConsent(record.ID)), *full)

	recorded := session("recorded", "project")
	recorded.State = core.SessionStateRunning
	dtOK(t, SaveSession(&recorded))
	dtOK(t, SaveSuspensionIntentWithOrigins(&recorded, nil, full, other, false, nil, core.CloseKindSuspend))
	dtEqual(t, dtMust(RecordClosingAcceptedOriginsIfUnset(recorded.ID, observed)), other)

	noConsent := session("no-consent", "project")
	noConsent.State = core.SessionStateClosing
	dtOK(t, SaveSession(&noConsent))
	dtEqual(t, dtMust(RecordClosingAcceptedOriginsIfUnset(noConsent.ID, observed)), none)
	if consent := dtMust(LoadClosingConsent(noConsent.ID)); consent != nil {
		t.Fatalf("a session without a stored consent gained one: %+v", consent)
	}

	running := session("running", "project")
	running.State = core.SessionStateRunning
	dtOK(t, SaveSession(&running))
	dtEqual(t, dtMust(RecordClosingAcceptedOriginsIfUnset(running.ID, observed)), none)
	dtEqual(t, dtMust(RecordClosingAcceptedOriginsIfUnset("unknown", observed)), none)
}

// The origins a Suspend records are decided once, by the acceptance that
// moves the session to Closing. A repeated Suspend of the Closing session
// records no origins of its own (it may not probe them), and neither its
// empty map nor any map it passes replaces the first acceptance's. Once the
// acceptance is rolled back, the next one decides again.
func TestRepeatedSuspendKeepsTheOriginsItsFirstAcceptanceRecorded(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	first := map[string]core.AcceptedOrigin{"repo": {Kind: core.AcceptedOriginKindURL, URL: "https://example.test/repo"}}
	other := map[string]core.AcceptedOrigin{"repo": {Kind: core.AcceptedOriginKindNoOrigin}}
	for _, tc := range []struct {
		name     string
		id       string
		accepted map[string]core.AcceptedOrigin
		repeated map[string]core.AcceptedOrigin
		state    core.SessionState
		moving   bool
		entered  bool
	}{
		{"origins recorded, repeat records none", "repeat-none", first, map[string]core.AcceptedOrigin{}, core.SessionStateRunning, false, true},
		{"origins recorded, repeat passes others", "repeat-others", first, other, core.SessionStateRunning, false, true},
		{"no origins recorded, repeat passes some", "unrecorded", map[string]core.AcceptedOrigin{}, other, core.SessionStateRunning, false, true},
		{"parked owner", "parked", first, other, core.SessionStateParked, false, true},
		{"failed owner", "failed", first, nil, core.SessionStateError, false, false},
		{"lost owner", "lost", first, nil, core.SessionStateLost, false, false},
		{"failed owner with unresolved move", "moving", first, other, core.SessionStateError, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := session(tc.id, "project")
			record.State = tc.state
			dtOK(t, SaveSession(&record))
			if tc.moving {
				move := moveTestOperation(&record)
				dtOK(t, SaveMoveOperation(&move))
			}
			consent := &core.SuspendConsent{}
			save := func(origins map[string]core.AcceptedOrigin) SuspensionIntent {
				return dtMust(SaveSuspensionIntentWithOriginsWithCommit(&record, nil, consent, origins, false, nil, core.CloseKindSuspend, nil))
			}
			intent := save(tc.accepted)
			dtEqual(t, intent.Previous.State, tc.state)
			dtEqual(t, intent.EnteredClosing, tc.entered)
			if !tc.entered {
				dtEqual(t, loadedSession(LoadSessionRecord(record.ID)).State, tc.state)
				dtEqual(t, dtMust(LoadClosingAcceptedOrigins(record.ID)), tc.accepted)
				return
			}
			dtEqual(t, loadedSession(LoadSessionRecord(record.ID)).State, core.SessionStateClosing)
			dtEqual(t, save(tc.repeated).EnteredClosing, false)
			if got := dtMust(LoadClosingAcceptedOrigins(record.ID)); !reflect.DeepEqual(got, tc.accepted) {
				t.Fatalf("accepted origins after a repeated Suspend %+v, want the first acceptance's %+v", got, tc.accepted)
			}
			dtOK(t, RollbackSuspensionAcceptance(&intent.Previous, false))
			dtEqual(t, loadedSession(LoadSessionRecord(record.ID)).State, tc.state)
			dtOK(t, SaveSuspensionIntentWithOrigins(&record, nil, consent, other, false, nil, core.CloseKindSuspend))
			if got := dtMust(LoadClosingAcceptedOrigins(record.ID)); !reflect.DeepEqual(got, other) {
				t.Fatalf("accepted origins after a fresh acceptance %+v, want %+v", got, other)
			}
		})
	}
}

// A Suspend's intent on an Error or Lost session must keep the failure it
// shows: a Destruction failure is how an interrupted destroy is told apart,
// and the close can still roll back to the failure it started from.
func TestSuspendIntentKeepsTheFailureOfAnErrorOrLostSession(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, tc := range []struct {
		name  string
		state core.SessionState
		kind  core.SessionFailureKind
	}{
		{"error after a failed destroy", core.SessionStateError, core.SessionFailureDestruction},
		{"lost after a failed close", core.SessionStateLost, core.SessionFailureClose},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := session("failure-"+string(tc.state), "project")
			record.State = tc.state
			record.SetLastFailure(tc.kind, "the failure to keep")
			dtOK(t, SaveSession(&record))
			consent := &core.SuspendConsent{}
			save := func() {
				t.Helper()
				dtOK(t, SaveSuspensionIntentWithOrigins(&record, nil, consent, nil, false, nil, core.CloseKindSuspend))
			}
			expect := func(state core.SessionState) {
				t.Helper()
				got := loadedSession(LoadSessionRecord(record.ID))
				dtEqual(t, got.State, state)
				dtEqual(t, got.LastError, dtPtr("the failure to keep"))
				dtEqual(t, got.FailureKind(), tc.kind)
			}
			save()
			expect(tc.state)
			// The close then moves the row to Closing, and a repeated Suspend
			// of that close keeps the failure too.
			closing := loadedSession(LoadSessionRecord(record.ID))
			closing.State = core.SessionStateClosing
			dtOK(t, SaveLifecycleSession(&closing))
			expect(core.SessionStateClosing)
			save()
			expect(core.SessionStateClosing)
		})
	}
}

// The store records which state a close was accepted from, so a close that
// stops before it seals the relay can go back to that state, and nowhere else.
func TestSuspendIntentRecordsTheStateTheCloseWasAcceptedFrom(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, tc := range []struct {
		name    string
		state   core.SessionState
		moving  bool
		consent *core.SuspendConsent
		// source is the state the Closing row must report it came from; a
		// Closing row with no recorded source reports Closing.
		source core.SessionState
	}{
		{"running", core.SessionStateRunning, false, &core.SuspendConsent{}, core.SessionStateClosing},
		{"parked owner", core.SessionStateParked, false, &core.SuspendConsent{}, core.SessionStateParked},
		{"failed owner", core.SessionStateError, false, &core.SuspendConsent{}, core.SessionStateError},
		{"lost owner", core.SessionStateLost, false, &core.SuspendConsent{}, core.SessionStateLost},
		{"lost owner without consent", core.SessionStateLost, false, nil, core.SessionStateLost},
		{"failed owner with unresolved move", core.SessionStateError, true, &core.SuspendConsent{}, core.SessionStateClosing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := session("source-"+strings.ReplaceAll(tc.name, " ", "-"), "project")
			record.State = tc.state
			dtOK(t, SaveSession(&record))
			if tc.moving {
				move := moveTestOperation(&record)
				dtOK(t, SaveMoveOperation(&move))
			}
			save := func() {
				t.Helper()
				dtOK(t, SaveSuspensionIntentWithOrigins(&record, nil, tc.consent, nil, false, nil, core.CloseKindSuspend))
			}
			save()
			got := loadedSession(LoadSessionRecord(record.ID))
			if got.State != core.SessionStateClosing {
				// A failed or lost owner stays as it is until the close
				// publishes Closing, as prepareCheckpointStop does.
				dtEqual(t, got.StateBeforeClose(), tc.state)
				got.State = core.SessionStateClosing
				dtOK(t, SaveLifecycleSession(&got))
				got = loadedSession(LoadSessionRecord(record.ID))
			}
			dtEqual(t, got.State, core.SessionStateClosing)
			dtEqual(t, got.StateBeforeClose(), tc.source)
			// A repeated Suspend of the Closing row keeps the first source.
			save()
			repeated := loadedSession(LoadSessionRecord(record.ID))
			dtEqual(t, repeated.StateBeforeClose(), tc.source)
			// A row that leaves Closing forgets it.
			got = loadedSession(LoadSessionRecord(record.ID))
			got.State = core.SessionStateRunning
			dtOK(t, SaveLifecycleSession(&got))
			got = loadedSession(LoadSessionRecord(record.ID))
			dtEqual(t, got.CloseSource, core.SessionState(""))
			dtTrue(t, dtMust(LoadClosingConsent(record.ID)) == nil)
		})
	}
}

func TestClosingCancelRequested(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	r := session("cancel", "project")
	r.State = core.SessionStateClosing
	dtOK(t, SaveSession(&r))
	stale := r
	stale.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/other")}
	dtOK(t, RecordClosingCancelRequested(&stale))
	stale = r
	stale.Checkpoint = &core.CheckpointMetadata{}
	dtOK(t, RecordClosingCancelRequested(&stale))
	dtTrue(t, !dtMust(LoadClosingCancelRequested(r.ID)))
	dtOK(t, RecordClosingCancelRequested(&r))
	dtTrue(t, dtMust(LoadClosingCancelRequested(r.ID)))
	dtTrue(t, dtMust(LoadClosingConsent(r.ID)) == nil)
	origins := map[string]core.AcceptedOrigin{"repo": {Kind: core.AcceptedOriginKindNoOrigin}}
	dtEqual(t, dtMust(RecordClosingAcceptedOriginsIfUnset(r.ID, origins)), map[string]core.AcceptedOrigin{})
	full := &core.SuspendConsent{Interrupt: true}
	dtOK(t, SaveSuspensionIntentWithOrigins(&r, nil, full, nil, false, nil, core.CloseKindSuspend))
	dtEqual(t, dtMust(RecordClosingAcceptedOriginsIfUnset(r.ID, origins)), origins)
	dtOK(t, SaveSuspensionIntentWithOrigins(&r, nil, nil, nil, false, nil, core.CloseKindSuspend))
	dtTrue(t, dtMust(LoadClosingCancelRequested(r.ID)))
	dtEqual(t, dtMust(LoadClosingAcceptedOrigins(r.ID)), origins)
	dtEqual(t, dtMust(LoadClosingConsent(r.ID)), full)
	r.State = core.SessionStateRunning
	dtOK(t, SaveSession(&r))
	dtOK(t, RecordClosingCancelRequested(&r))
	dtTrue(t, !dtMust(LoadClosingCancelRequested(r.ID)))
}

func TestStoppedSuspendRetainsOnlyOriginalDiscardConsent(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()

	confirmed := &core.SuspendConsent{WithoutCheckpoint: true, ConfirmNoCheckpoint: true}
	unconfirmed := &core.SuspendConsent{WithoutCheckpoint: true}
	for _, tc := range []struct {
		id       string
		accepted *core.SuspendConsent
		retry    *core.SuspendConsent
		want     *core.SuspendConsent
	}{
		{"resume", confirmed, unconfirmed, confirmed},
		{"cleanup", confirmed, nil, confirmed},
		{"unconfirmed", unconfirmed, confirmed, nil},
	} {
		record := session(tc.id, "project")
		record.State = core.SessionStateRunning
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/workers/" + tc.id)}
		dtOK(t, SaveSession(&record))
		dtOK(t, SaveSuspensionIntent(&record, nil, tc.accepted))
		record.State = core.SessionStateStopped
		dtOK(t, SaveSuspendedSession(&record))
		dtOK(t, RecordClosingCancelRequested(&record))
		dtTrue(t, !dtMust(LoadClosingCancelRequested(record.ID)))
		dtOK(t, SaveSession(&record))
		dtOK(t, SaveLifecycleSession(&record))
		dtOK(t, SaveSuspensionIntent(&record, nil, tc.retry))
		dtEqual(t, dtMust(LoadClosingConsent(record.ID)), tc.want, tc.id)

		if tc.id == "cleanup" {
			record.Target = nil
			dtOK(t, SaveLifecycleSession(&record))
		} else {
			record.State = core.SessionStateRunning
			dtOK(t, SaveSession(&record))
		}
		dtTrue(t, dtMust(LoadClosingConsent(record.ID)) == nil)
	}
}
