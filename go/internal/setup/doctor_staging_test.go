package setup

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDoctorSecretStagingReportsEachLeftoverWithoutRemovingIt(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MJ_DATA_DIR", root)
	executor := core.ProcessExecutor{}
	if checks := secretStagingChecks(executor); len(checks) != 0 {
		t.Fatalf("clean instance: %+v", checks)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("expected unchanged empty data directory, got %v, %v", entries, err)
	}

	parent, err := core.SecretStagingDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	// Legacy staging directories used only MkdirTemp's numeric suffix.
	paths := make([]string, 2)
	for i := range paths {
		paths[i], err = os.MkdirTemp(parent, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(paths)
	checks := secretStagingChecks(executor)
	if len(checks) != len(paths) || checks[0].ID == checks[1].ID {
		t.Fatalf("expected two distinct findings, got %+v", checks)
	}
	for i, path := range paths {
		if checks[i].Status != CheckStatusWarning || checks[i].Detail != path {
			t.Errorf("expected warning for %s, got %+v", path, checks[i])
		}
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}

func TestDoctorSecretStagingReadErrorIsNotACleanResult(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	parent, err := core.SecretStagingDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	checks := secretStagingChecks(core.ProcessExecutor{})
	if len(checks) != 1 || checks[0].Status != CheckStatusWarning || !strings.Contains(checks[0].Detail, parent) {
		t.Fatalf("expected staging read warning for %s, got %+v", parent, checks)
	}
}
