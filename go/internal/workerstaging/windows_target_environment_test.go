package workerstaging

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestStagedTargetEnvironmentRespectsTargetKeyCase(t *testing.T) {
	const sessionID = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name                  string
		targetOS              core.SshHostOs
		targetKey, profileKey string
		wantCount             int
	}{
		{"windows target Path", core.SshHostOsWindows, "Path", "PATH", 1},
		{"windows target PATH", core.SshHostOsWindows, "PATH", "Path", 1},
		{"posix distinct", core.SshHostOsPosix, "Path", "PATH", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			profile := codexLoginProfile(t, filepath.Join(dir, "profile"), "chatgpt")
			profile.Environment = core.EnvironmentFromMap(map[string]string{tc.profileKey: "profile-bin"})
			settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
			settings.Environment = map[string]string{tc.targetKey: "target-bin"}
			locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: tc.targetOS}, Workspace: "workspace/" + sessionID}
			project := "/repo"
			session := store.CheckpointTestSession(sessionID)
			session.ProjectDirectory = &project
			session.Target = core.TargetLocatorSshBare{Host: "test", Workspace: "workspace/" + sessionID}
			config := core.DefaultConfig()
			launch, _, _, err := WorkerLaunchConfig(&session, &profile, nil, &locator, localBareLaunchWorkspace(sessionID), &settings, &config)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for name := range launch.Environment {
				if strings.EqualFold(name, "PATH") {
					count++
				}
			}
			if count != tc.wantCount || launch.Environment[tc.profileKey] != "profile-bin" && launch.Environment[tc.targetKey] != "profile-bin" {
				t.Fatalf("launch PATH entries = %v", launch.Environment)
			}
			if tc.wantCount == 2 && launch.Environment[tc.targetKey] != "target-bin" {
				t.Fatalf("POSIX target PATH lost: %v", launch.Environment)
			}
		})
	}
}
