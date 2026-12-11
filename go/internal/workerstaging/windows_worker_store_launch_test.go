package workerstaging

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWindowsLaunchCarriesStagingStoreForEachTarget(t *testing.T) {
	const sessionID = "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	profile := codexLoginProfile(t, filepath.Join(dir, "profile"), "chatgpt")
	project := filepath.Join(dir, "project")
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	config := core.DefaultConfig()
	ssh := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "user@example.test", Os: core.SshHostOsWindows}, Workspace: `C:\workspace\` + sessionID}
	localRoot := filepath.Join(dir, "local-data", "workers", sessionID)
	cases := []struct {
		name    string
		locator core.TargetsTargetLocator
		target  core.TargetLocator
		want    string
	}{
		{"ssh", ssh, core.TargetLocatorSshBare{Host: "user@example.test", Workspace: `C:\workspace\` + sessionID}, WindowsWorkerStoreRoot()},
		{"posix-ssh", core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "user@example.test", Os: core.SshHostOsPosix}, Workspace: "/workspace/" + sessionID}, core.TargetLocatorSshBare{Host: "user@example.test", Workspace: "/workspace/" + sessionID}, ""},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct {
			name    string
			locator core.TargetsTargetLocator
			target  core.TargetLocator
			want    string
		}{"local", core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: localRoot}, core.TargetLocatorLocalBare{WorkerRoot: localRoot}, filepath.Join(filepath.Dir(localRoot), "worker-binaries")})
	}
	for _, check := range cases {
		t.Run(check.name, func(t *testing.T) {
			session := store.CheckpointTestSession(sessionID)
			session.ProjectDirectory = &project
			session.Target = check.target
			launch, _, _, err := WorkerLaunchConfig(&session, &profile, nil, &check.locator, localBareLaunchWorkspace(sessionID), &settings, &config)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(launch)
			if err != nil {
				t.Fatal(err)
			}
			if check.want == "" && bytes.Contains(encoded, []byte("windows_worker_store")) {
				t.Fatalf("POSIX launch contains Windows-only field: %s", encoded)
			}
			var decoded core.WorkerLaunchConfig
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.WindowsWorkerStore != check.want {
				t.Fatalf("launch store = %q, want %q", decoded.WindowsWorkerStore, check.want)
			}
		})
	}
}
