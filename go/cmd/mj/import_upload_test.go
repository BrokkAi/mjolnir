// Port of mj-cli/tests/import_upload.rs.
//
// Native history belongs to the client; durable imported sessions belong to
// the daemon.

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// runChecked runs command and returns what it printed, failing the test with
// what it said when it did not succeed.
func runChecked(t testing.TB, command *exec.Cmd) string {
	t.Helper()
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("%v: %s\n%s", command.Args, output.Status, output.Stderr)
	}
	return string(output.Stdout)
}

func TestCliImportUploadsClientHistoryToSeparateDaemonStore(t *testing.T) {
	t.Parallel()
	// The daemon storage below removes root after it stops the daemon that
	// owns it; newTempRoot covers a test that fails before there is one.
	root := newTempRoot(t, "mj-import-upload-")
	home := filepath.Join(root, "client-home")
	// The client home is reached through a symlink, as macOS reaches its
	// temporary directories through /var -> /private/var: the recorded session
	// and the configured project keep the linked spelling while Git reports
	// the physical one, and the import must treat them as one place.
	physical := filepath.Join(root, "client-home-physical")
	if err := os.Mkdir(physical, 0o777); err != nil {
		t.Fatal(err)
	}
	// Hard-won: 9913663aa: the import refused its own project as outside the recorded root behind a symlink.
	if err := core.InstallDirectoryLink(physical, home); err != nil {
		t.Fatal(err)
	}
	clientData := filepath.Join(root, "client-data")
	daemonData := filepath.Join(root, "daemon-data")
	daemonConfig := filepath.Join(root, "daemon-config")
	clientConfig := filepath.Join(root, "client-config")
	for _, path := range []string{home, clientData, daemonData, daemonConfig, clientConfig} {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	// This pre-SSH connector checks the client store's schema for host placement.
	// It is independent of the daemon store and receives no imported archives.
	state := core.NewStateState()
	if err := store.SaveStateTo(filepath.Join(clientData, "mj.sqlite3"), &state); err != nil {
		t.Fatal(err)
	}
	isolation := agentIsolationUnder(t, home)
	customHome := filepath.Join(home, "custom-codex")
	config := core.DefaultConfig()
	config.Phone.Bind = "127.0.0.1:0"
	config.Phone.TailscaleDetect = false
	if err := config.SaveTo(filepath.Join(clientConfig, "config.toml")); err != nil {
		t.Fatal(err)
	}
	config.Profiles["custom"] = core.NewHarnessProfile(core.HarnessKindCodex, customHome)
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	existingLocal := filepath.Join(home, "project")
	config.Bundles["existing"] = core.ProjectBundle{
		PrimaryRepo: "repo",
		Repositories: []core.ProjectRepository{{
			ID:          "repo",
			Local:       &existingLocal,
			Github:      nil,
			Destination: "repo",
			GitRef:      nil,
		}},
	}
	if err := config.SaveTo(filepath.Join(daemonConfig, "config.toml")); err != nil {
		t.Fatal(err)
	}
	storage := newDaemonStorage(t, root, daemonConfig, daemonData)
	command := func(data, config string, arguments ...string) *exec.Cmd {
		cmd := mjCommand(t, append([]string{"--instance", "import-upload"}, arguments...)...)
		isolation.apply(cmd)
		ownTestDaemons(cmd)
		setEnv(cmd, "MJ_DATA_DIR", data)
		setEnv(cmd, "MJ_CONFIG_DIR", config)
		setEnv(cmd, "MJOLNIR_NO_UPDATE_CHECK", "1")
		return cmd
	}
	runChecked(t, command(daemonData, daemonConfig, "sessions"))
	if !storage.waitUntilOwned(time.Now().Add(30 * time.Second)) {
		t.Fatal("no daemon owned the store")
	}
	copyFile := func(from, to string) {
		t.Helper()
		contents, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, contents, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(filepath.Join(daemonData, "daemon.json"), filepath.Join(clientData, "daemon.json"))
	copyFile(filepath.Join(daemonData, "api-token"), filepath.Join(clientData, "api-token"))
	endpointPath := client.APIEndpointPathIn(daemonData)
	deadline := time.Now().Add(30 * time.Second)
	var endpoint *client.APIEndpointMetadata
	for endpoint == nil {
		published, err := client.ReadAPIEndpointFrom(endpointPath)
		if err != nil {
			t.Fatal(err)
		}
		if published != nil {
			endpoint = published
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("daemon did not publish its HTTP endpoint")
		}
		time.Sleep(50 * time.Millisecond)
	}
	copyFile(endpointPath, client.APIEndpointPathIn(clientData))
	ctx := context.Background()
	http, err := client.NewHttpDaemonClient("http://"+endpoint.Address.String(), endpoint.Token)
	if err != nil {
		t.Fatal(err)
	}
	// A history-only import scans the daemon's profile even before the
	// first workspace exists. It must wait for searchable results.
	rollout := filepath.Join(customHome, "sessions", "2026", "05", "06", "rollout-2026-05-06T12-00-00-019eb9b2-1466-7e93-8b85-5b596295e96b.jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o700); err != nil {
		t.Fatal(err)
	}
	copyFile(filepath.Join("..", "..", "internal", "mjimport", "nativeparser", "testdata", "codex", "rollout-2026-05-06T12-00-00-text-results.jsonl"), rollout)
	scan := func() *exec.Cmd { return command(clientData, clientConfig, "import", "--all", "--history-only") }
	runChecked(t, scan())
	page, err := http.WikiSearch(ctx, "synthetic", 10, true, nil)
	if err != nil || len(page.Rows) != 1 || page.Rows[0].NativeID == nil || page.Rows[0].HelSessionID != nil {
		t.Fatalf("expected searchable native history, got %+v, %v", page.Rows, err)
	}
	if workspaces, err := http.ListWorkspaces(ctx); err != nil || len(workspaces) != 0 {
		t.Fatalf("workspaces after indexing: %+v, %v", workspaces, err)
	}
	if err := os.WriteFile(rollout, []byte("incomplete"), 0o600); err != nil {
		t.Fatal(err)
	}
	failed, err := core.RunWithInput(scan(), nil)
	if err != nil || failed.Status.Success() || !strings.Contains(string(failed.Stderr), "Index sync failed") {
		t.Fatalf("damaged transcript: %v, %s, %v", failed.Status, failed.Stderr, err)
	}
	if err := os.Remove(rollout); err != nil {
		t.Fatal(err)
	}

	if _, err := http.CreateWorkspace(ctx, "imports"); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(home, "project")
	if err := os.Mkdir(source, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"commit", "--allow-empty", "-m", "base"},
	} {
		git := exec.Command("git", append([]string{"-C", source}, args...)...)
		setEnv(git, "GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
		runChecked(t, git)
	}
	nativeID := "11111111-2222-4333-8444-555555555555"
	native := filepath.Join(home, ".codex/sessions/2026/09/13/rollout.jsonl")
	if err := os.MkdirAll(filepath.Dir(native), 0o777); err != nil {
		t.Fatal(err)
	}
	var records strings.Builder
	for _, record := range []map[string]any{
		{"timestamp": "2026-09-13T12:00:00Z", "type": "session_meta", "payload": map[string]any{"id": nativeID, "cwd": source, "history_mode": "paginated"}},
		{"timestamp": "2026-09-13T12:00:01Z", "type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "UserMessage", "content": []any{map[string]any{"type": "text", "text": "import from client"}}}}},
	} {
		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		records.Write(encoded)
		records.WriteString("\n")
	}
	if err := os.WriteFile(native, []byte(records.String()), 0o666); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(storage.path(), "daemon-project")
	output := runChecked(t, command(clientData, clientConfig, "import", "codex", "--latest", "--bundle", "existing", "--path", destination))
	if !strings.Contains(output, "Imported") {
		t.Fatalf("output %q does not report the import", output)
	}
	if exists(filepath.Join(clientData, "sessions")) {
		t.Fatal("the client store kept the imported archive")
	}
	archives := daemonArchives(t, daemonData)
	if len(archives) != 1 {
		t.Fatalf("daemon archives %v, want one", archives)
	}
	archive, err := checkpoint.ReadArchiveVerified(archives[0])
	if err != nil {
		t.Fatal(err)
	}
	if origin := archive.Manifest.Repositories[0].Metadata.Origin; origin != destination {
		t.Fatalf("archive origin %q, want %q", origin, destination)
	}
	id := archive.Manifest.Session.ID
	output = runChecked(t, command(clientData, clientConfig, "sessions", "--session", id, "--json"))
	if !strings.Contains(output, id) {
		t.Fatalf("sessions output %q does not name %s", output, id)
	}
	record, err := http.SessionRecord(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if record == nil {
		t.Fatalf("the daemon has no record of %s", id)
	}
	if record.ProjectDirectory == nil || *record.ProjectDirectory != destination {
		t.Fatalf("project directory %v, want %q", record.ProjectDirectory, destination)
	}
	if record.Checkpoint == nil || record.Checkpoint.ArchivePath != archives[0] {
		t.Fatalf("checkpoint %+v, want archive %q", record.Checkpoint, archives[0])
	}
	if local := record.Project.Bundle.Repositories[0].Local; local == nil || *local != destination {
		t.Fatalf("project repository %v, want %q", local, destination)
	}
	saved, err := core.ConfigLoadFrom(filepath.Join(daemonConfig, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if local := saved.Bundles[archive.Manifest.Bundle.ID].Repositories[0].Local; local == nil || *local != destination {
		t.Fatalf("imported bundle repository %v, want %q", local, destination)
	}
	if local := saved.Bundles["existing"].Repositories[0].Local; local == nil || *local != source {
		t.Fatalf("existing bundle repository %v, want %q", local, source)
	}
	if err := os.MkdirAll(filepath.Join(customHome, "sessions/2026/09/13"), 0o777); err != nil {
		t.Fatal(err)
	}
	// Joined by component, so it is spelled with this host's separator, as
	// the import reports the path it found.
	customNative := customHome
	for _, part := range []string{"sessions", "2026", "09", "13", "rollout.jsonl"} {
		customNative = filepath.Join(customNative, part)
	}
	if err := os.Rename(native, customNative); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, ".codex")); err != nil {
		t.Fatal(err)
	}
	output = runChecked(t, command(clientData, clientConfig, "import", "codex", "--session", nativeID, "--profile", "custom", "--path", destination))
	if !strings.Contains(output, customNative) {
		t.Fatalf("output %q does not name %s", output, customNative)
	}
	if count := len(daemonArchives(t, daemonData)); count != 2 {
		t.Fatalf("daemon archives %d, want 2", count)
	}
	if exists(filepath.Join(clientData, "sessions")) {
		t.Fatal("the client store kept an imported archive")
	}
}

// daemonArchives are the archives under the daemon's sessions directory.
func daemonArchives(t testing.TB, data string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(data, "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	var archives []string
	for _, entry := range entries {
		archives = append(archives, filepath.Join(data, "sessions", entry.Name()))
	}
	return archives
}
