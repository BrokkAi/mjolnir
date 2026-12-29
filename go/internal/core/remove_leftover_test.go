package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLiveClientStagingSurvivesAnOlderDaemonSweep(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MJ_DATA_DIR", root)
	legacy := filepath.Join(root, "staging")
	must(t, os.Mkdir(legacy, 0o700))
	stage, err := CreateSecretStaging()
	must(t, err)
	defer stage.Drop()
	must(t, CheckOwnerOnlyPath(filepath.Dir(stage.Path), 0o700))
	must(t, CheckOwnerOnlyPath(stage.Path, 0o700))
	_, err = InspectSecretStaging()
	must(t, err)
	login := filepath.Join(stage.Path, "login")
	must(t, os.WriteFile(login, []byte("live"), 0o600))

	// Between helper invocations no process names the path in argv.
	// Older daemons remove every such entry, ignoring tags and leases.
	entries, err := os.ReadDir(legacy)
	must(t, err)
	for _, entry := range entries {
		must(t, os.RemoveAll(filepath.Join(legacy, entry.Name())))
	}
	if data, err := os.ReadFile(login); err != nil || string(data) != "live" {
		t.Fatalf("live client login after legacy sweep = %q, %v", data, err)
	}
	if filepath.Dir(filepath.Dir(stage.Path)) != filepath.Join(root, "private-staging") {
		t.Fatalf("unexpected client staging path %s", stage.Path)
	}
}
