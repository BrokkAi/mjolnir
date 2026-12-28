package setup

import (
	"fmt"
	"os"
	"path/filepath"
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
	// The PID has been reused since these owners exited.
	stale := fmt.Sprintf("p%d-1-", os.Getpid())
	paths := make([]string, 2)
	for i := range paths {
		paths[i], err = os.MkdirTemp(parent, stale)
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
		if checks[i].ID != doctorCheckID("staging.unused", path) || checks[i].Status != CheckStatusWarning || checks[i].Detail != path {
			t.Errorf("expected warning for %s, got %+v", path, checks[i])
		}
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}

func TestDoctorCannotVerifyWhoUsesLegacyStaging(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv(core.InstanceEnv, "other")
	// Older daemons write settings in-process without naming the path in argv.
	path := filepath.Join(core.CurrentDataLayout().LegacyStagingDir(), "123456789")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	checks := secretStagingChecks(core.ProcessExecutor{})
	if len(checks) != 1 || checks[0].ID != doctorCheckID("staging.legacy", path) ||
		checks[0].Status != CheckStatusWarning || checks[0].Detail != path {
		t.Fatalf("expected an unverified legacy directory, got %+v", checks)
	}
	check := checks[0]
	if check.Title != "Private files may still be in use" || check.Remediation == nil ||
		!strings.Contains(*check.Remediation, core.MjCommand("daemon restart")) || strings.Contains(*check.Remediation, "Remove") {
		t.Fatalf("expected restart guidance without removal advice, got %q, %v", check.Title, check.Remediation)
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
