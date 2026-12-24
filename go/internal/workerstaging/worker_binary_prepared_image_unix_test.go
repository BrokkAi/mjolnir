//go:build unix

package workerstaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Without a platform line, the image worker's build must not be read as the
// platform.
func TestPreparedImageWorkerIsFoundWhenUnameFails(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"uname": "exit 1", "mj-worker": "echo " + core.WorkerBuildID()} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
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
}
