package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestReadLaunchConfigSelectsRootState(t *testing.T) {
	root := t.TempDir()
	legacy := []byte(`{"session_id":"legacy","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	fenced := []byte(`{"session_id":"fenced","harness":"codex","bridge_command":"codex-acp","bridge_args":[],"environment":{},"cwd":"/workspace","execution_policy":"configured_approvals"}`)
	// Compare returned bytes: callers must publish precisely the settings read.
	for name, body := range map[string][]byte{"launch.json": legacy, core.FencedWorkerSettingsFile: fenced} {
		if err := os.WriteFile(filepath.Join(root, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	for _, tc := range []struct {
		fenced bool
		want   string
	}{{false, string(legacy)}, {true, string(fenced)}} {
		if tc.fenced {
			if err := os.WriteFile(filepath.Join(root, worker.WorkerLaunchStateFile), []byte(`{}`), 0600); err != nil {
				t.Fatal(err)
			}
		}
		_, got, err := readLaunchConfig(&backend, "session", root, core.ProcessExecutor{})
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Fatalf("got %s, want %s", got, tc.want)
		}
	}
}
