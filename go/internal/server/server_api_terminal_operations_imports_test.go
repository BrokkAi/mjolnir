// An integration test of the session import route: the checkpoint archive
// format and the store against the reader of api/terminal_operations/imports.rs.
// It runs in an isolated store (inIsolatedStore): the import writes the
// archive under the data directory and the session into the database.

package server

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	mjtranscript "github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// importBody is the body `mj` sends: the length of the JSON header as a
// big-endian u32, the header, then the archive.
func importBody(t *testing.T, metadata client.ImportSessionMetadata, archive []byte) string {
	t.Helper()
	header, err := core.SerdeJSON(metadata)
	if err != nil {
		t.Fatal(err)
	}
	length := make([]byte, 4)
	binary.BigEndian.PutUint32(length, uint32(len(header)))
	return string(bytes.Join([][]byte{length, header, archive}, nil))
}

func TestImportRegistersAVerifiedArchiveAndRefusesWhatDoesNotVerify(t *testing.T) {
	if !inIsolatedStore(t, "TestImportRegistersAVerifiedArchiveAndRefusesWhatDoesNotVerify") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()

	config := core.DefaultConfig()
	config.ReplaceBundle("project", store.LocalBundle(t.TempDir()))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	// The archive of a stopped session, as `mj export` makes it.
	projection := core.MaterializedSessionEmpty("imported-1")
	projection.AppliedEventOrdinal = 1
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	lastActivity := int64(100)
	projection.LastActivityAtMs = &lastActivity
	canonical, err := mjtranscript.CanonicalSessionFromMaterialized(&projection)
	if err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(t.TempDir(), "source.hel.zip")
	verified, err := checkpoint.WriteArchiveAtomic(archivePath, &checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID: "imported-1", Title: "Imported", HarnessKind: core.HarnessKindCodex, ProfileID: "codex",
			NativeSessionID: "native", CreatedAt: "2026-08-09T10:00:00Z", CheckpointedAt: "2026-08-09T10:05:00Z",
			HelVersion: "0.1.0", RelayVersion: "0.1.0", AdapterVersion: "0.1.0",
		},
		Target:           core.TargetManifest{TemplateID: "local", TargetKind: "local_bare", Details: map[string]string{}},
		Bundle:           core.BundleManifest{ID: "project", PrimaryRepository: "project"},
		CanonicalSession: canonical,
		NativeArtifacts:  []core.NativeArtifact{},
		Repositories:     []checkpoint.RepositorySnapshot{},
	})
	if err != nil {
		t.Fatal(err)
	}
	archive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	record := func(id, sha string) client.ImportSessionMetadata {
		session := store.TestSession(id, "project")
		session.Checkpoint = &core.CheckpointMetadata{ArchivePath: archivePath, Sha256: sha, CreatedAt: "2026-08-09T10:05:00Z", EventFrontier: 1}
		return client.ImportSessionMetadata{Session: session}
	}

	dashboard := &terminalRecorder{profileBackend: &profileBackend{}}
	backend := &FakeBackend{dashboardBackend: dashboard}
	server := apiOptionsWithClientState(t, backend, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	terminal := map[string]string{"Authorization": "Bearer terminal-token", "Content-Type": "application/octet-stream"}
	post := func(body string) (int, string) {
		response := request(app, http.MethodPost, "/api/v1/sessions/import", terminal, body)
		return response.Code, strings.TrimSpace(response.Body.String())
	}
	leftovers := func() []string {
		t.Helper()
		var names []string
		for _, directory := range []string{core.CurrentDataLayout().UploadsDir(), core.CurrentDataLayout().SessionsDir()} {
			entries, err := os.ReadDir(directory)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				names = append(names, filepath.Base(directory)+"/"+entry.Name())
			}
		}
		return names
	}

	// What does not verify is refused and leaves no file behind.
	for _, refusal := range []struct {
		name   string
		body   string
		status int
		text   string
	}{
		{"a digest the archive does not have", importBody(t, record("imported-1", strings.Repeat("0", 64)), archive), 500, "import archive digest mismatch"},
		{"an id that is not a session id", importBody(t, record("bad/id", verified.ArchiveSha256), archive), 400, "invalid imported session id"},
		{"a body that ends in the length", "\x00\x00", 400, "read import header length: unexpected end of file"},
		{"a header larger than a frame", string([]byte{0xff, 0xff, 0xff, 0xff}), 400, "import header exceeds the daemon frame limit"},
		{"a header that is not JSON", "\x00\x00\x00\x03abc", 400, "decode import header"},
	} {
		status, body := post(refusal.body)
		if status != refusal.status || !strings.Contains(body, refusal.text) {
			t.Fatalf("%s: status = %d, body = %s; want %d containing %q", refusal.name, status, body, refusal.status, refusal.text)
		}
		if names := leftovers(); len(names) != 0 {
			t.Fatalf("%s left files behind: %v", refusal.name, names)
		}
	}
	if calls := dashboard.calls.All(); len(calls) != 0 {
		t.Fatalf("a refused import reached the backend: %v", calls)
	}

	// A verified archive is installed under its session id and registered.
	status, body := post(importBody(t, record("imported-1", verified.ArchiveSha256), archive))
	if status != http.StatusOK || body != "{}" {
		t.Fatalf("status = %d, body = %s", status, body)
	}
	installed := filepath.Join(core.CurrentDataLayout().SessionsDir(), "imported-1.hel.zip")
	if content, err := os.ReadFile(installed); err != nil || !bytes.Equal(content, archive) {
		t.Fatalf("the installed archive differs from the upload: %v", err)
	}
	if got, want := dashboard.calls.All(), []string{"refresh_imported_session"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("backend calls = %v, want %v", got, want)
	}
	registered, err := store.LoadMaterializedSession("imported-1")
	if err != nil || registered == nil {
		t.Fatalf("the session was not registered: %v, %v", registered, err)
	}
	if labels := backend.gate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("the answered import still holds admissions: %v", labels)
	}

	// An older client that omits cpus/memory imports against an otherwise
	// identical configured bundle that has a size: accepted, and the
	// configured sizing is kept.
	bundleCPUs, bundleMemory := "20", "64g"
	repositoryGithub := "example/project"
	configuredBundle := core.ProjectBundle{
		PrimaryRepo: "project",
		Repositories: []core.ProjectRepository{{
			ID:          "project",
			Github:      &repositoryGithub,
			Destination: "project",
		}},
		CPUs:   &bundleCPUs,
		Memory: &bundleMemory,
	}
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.ReplaceBundle("project", configuredBundle)
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	older := record("imported-2", verified.ArchiveSha256)
	older.Bundle = &client.ImportedBundle{
		BundleID: "project",
		Bundle: core.ProjectBundle{
			PrimaryRepo: "project",
			Repositories: []core.ProjectRepository{{
				ID:          "project",
				Github:      &repositoryGithub,
				Destination: "project",
			}},
		},
	}
	status, body = post(importBody(t, older, archive))
	if status != http.StatusOK || body != "{}" {
		t.Fatalf("sizeless import against a sized bundle: status = %d, body = %s", status, body)
	}
	reloaded, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if entry := reloaded.Bundles["project"]; entry.CPUs == nil || *entry.CPUs != "20" || entry.Memory == nil || *entry.Memory != "64g" {
		t.Fatalf("configured bundle sizing = %v/%v, want the configured 20/64g kept", entry.CPUs, entry.Memory)
	}

	// The same session again does not replace what is installed, and its
	// staged copy does not stay.
	status, body = post(importBody(t, record("imported-1", verified.ArchiveSha256), archive))
	if status != http.StatusInternalServerError {
		t.Fatalf("a second import: status = %d, body = %s", status, body)
	}
	if got, want := leftovers(), []string{"sessions/imported-1.hel.zip", "sessions/imported-2.hel.zip"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("files after the second import = %v, want %v", got, want)
	}
}

func stageProjectImport(t *testing.T) *preparedImport {
	t.Helper()
	dir := core.CurrentDataLayout().SessionsDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	staged, err := os.CreateTemp(dir, "import")
	if err != nil {
		t.Fatal(err)
	}
	session := store.TestSession("imported", "project")
	session.Checkpoint.EventFrontier = 0
	github := "owner/project"
	return &preparedImport{
		session: &session, staged: staged, materialized: core.MaterializedSessionEmpty(session.ID),
		bundle: &client.ImportedBundle{BundleID: "project", Bundle: core.ProjectBundle{
			PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Destination: "project", Github: &github}},
		}},
	}
}

func TestImportRefusesMismatchedProjectMetadata(t *testing.T) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()

	p := stageProjectImport(t)
	p.bundle.BundleID = "other"
	err := p.register()
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindUnusable {
		t.Errorf("expected unusable project refusal, got %v", err)
	}
	assertImportNotRecorded(t, p)
}

func TestImportRefusesAnExistingProjectRemovedBeforeRegistration(t *testing.T) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()

	p := stageProjectImport(t)
	config := core.DefaultConfig()
	config.ReplaceBundle(p.session.BundleID, p.bundle.Bundle)
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	github := *p.bundle.Bundle.Repositories[0].Github
	p.session.Project = &core.ProjectBundleSnapshot{Bundle: p.bundle.Bundle, Identities: map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityFromRemote(github)}, NetworkSources: map[string]core.NetworkGitSource{}}
	// The CLI omits bundle metadata when the destination already has the project.
	p.bundle = nil
	if _, err := controller.RemoveBundle(p.session.BundleID); err != nil {
		t.Fatal(err)
	}
	err := p.register()
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "was removed while the session was being imported") {
		t.Errorf("expected project removal refusal, got %v", err)
	}
	assertImportNotRecorded(t, p)
}

func assertImportNotRecorded(t *testing.T, p *preparedImport) {
	t.Helper()
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if state.Sessions.Len() != 0 {
		t.Error("refused import recorded a session")
	}
	if _, err := os.Stat(p.session.Checkpoint.ArchivePath); !os.IsNotExist(err) {
		t.Errorf("expected archive cleanup, stat returned %v", err)
	}
}

func TestImportKeepsItsBundleUntilTheSessionIsRecorded(t *testing.T) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	p := stageProjectImport(t)
	// Hold the writer ahead of SaveImportedSession. RemoveBundle reads the
	// committed sessions before it queues its own catalog write.
	release := make(chan struct{})
	barrier, err := store.DatabaseWriterEnqueue(t.Context(), writer.Writer(), "hold import", struct{}{}, func(*store.Connection) (struct{}, error) {
		<-release
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	imported := make(chan error, 1)
	go func() { imported <- p.register() }()
	// ConfigLoad reads the published file without taking the config lock.
	deadline := time.After(10 * time.Second)
	for {
		current, err := core.ConfigLoad()
		if err != nil {
			close(release)
			t.Fatal(err)
		}
		if _, ok := current.Bundles["project"]; ok {
			break
		}
		select {
		case err := <-imported:
			close(release)
			t.Fatalf("import returned before publishing project: %v", err)
		case <-deadline:
			close(release)
			t.Fatal("import did not publish project")
		case <-time.After(time.Millisecond):
		}
	}
	// Both operations need the writer to finish. Give removal time to read
	// the sessions first if the import released the config lock too early.
	// A late read is also safe, since it sees the committed session.
	time.AfterFunc(250*time.Millisecond, func() { close(release) })
	_, removalErr := controller.RemoveBundle("project")
	if reply, err := barrier.Finish(); err != nil || reply.Err != nil {
		t.Fatalf("writer barrier: %v %v", err, reply.Err)
	}
	if err := <-imported; err != nil {
		t.Fatal(err)
	}
	err = removalErr
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), p.session.ListedTitle()) {
		t.Errorf("expected removal refusal naming imported session, got %v", err)
	}
	current, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := current.Bundles["project"]; !ok {
		t.Error("imported session lost its project")
	}
}
