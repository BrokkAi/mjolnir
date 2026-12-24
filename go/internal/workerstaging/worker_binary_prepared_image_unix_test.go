//go:build unix

package workerstaging

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Without a platform line, the image worker's build must not be read as the
// platform.
func TestPreparedImageWorkerIsFoundWhenUnameFails(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("uname", "echo broken loader >&2; exit 3")
	write("mj-worker", "echo "+core.WorkerBuildID())
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		script := strings.ReplaceAll(command.Args[len(command.Args)-1], "/opt/mjolnir/mj-worker", filepath.Join(dir, "mj-worker"))
		local := core.NewCommandSpec("sh", []string{"-c", script})
		return core.ProcessExecutor{}.Execute(&local)
	}}
	plan := targets.ContainerUpgradeTestPlan("018f9dd2-a3b4-7c8d-9000-0123456789ab")
	install, err := WorkerInstallForPreparedImage(&plan, &plan.Locator, executor)
	if err != nil {
		t.Fatal(err)
	}
	if _, image := install.(WorkerInstallImage); !image {
		t.Fatalf("chose %#v, want the image's worker", install)
	}

	// Only an image whose worker must be replaced needs `uname`. The error, which
	// the daemon logs, then says why it failed.
	write("mj-worker", "echo 1.0.0+"+strings.Repeat("a", 40))
	var missing *targets.MissingImageCommands
	if install, err := WorkerInstallForPreparedImage(&plan, &plan.Locator, executor); !errors.As(err, &missing) || !slices.Equal(missing.Commands, []string{"uname"}) {
		t.Fatalf("chose %#v, %v; want uname reported missing", install, err)
	} else if text := err.Error(); !strings.Contains(text, "broken loader\nuname -sm printed no platform and exited with status 3") {
		t.Fatalf("%q does not say why uname failed", text)
	}
}
