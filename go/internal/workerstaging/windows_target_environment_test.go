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

func TestWindowsStagingKeepsMuseSandboxAndExcludesMixedCaseCredentials(t *testing.T) {
	const sessionID = "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	project := "/repo"
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}, Workspace: "workspace/" + sessionID}
	session := store.CheckpointTestSession(sessionID)
	session.ProjectDirectory = &project
	session.Target = core.TargetLocatorSshBare{Host: "test", Workspace: "workspace/" + sessionID}
	session.NoGithubCredentials = true
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	settings.ExecutionPolicy = core.ExecutionPolicyConfiguredApprovals
	settings.Environment = map[string]string{"Muse_Serve_Args": "--other", "openai_api_key": "target-secret", "Gh_ToKeN": "target-token"}
	config := core.DefaultConfig()
	muse := core.NewHarnessProfile(core.HarnessKindMuse, filepath.Join(dir, "muse"))
	muse.Environment = core.EnvironmentFromMap(map[string]string{"MUSE_SERVE_ARGS": "--disable-sandbox --keep"})
	launch, _, _, err := WorkerLaunchConfig(&session, &muse, nil, &locator, localBareLaunchWorkspace(sessionID), &settings, &config)
	if err != nil {
		t.Fatal(err)
	}
	_, args, found := core.LookupEnvironmentKeyForTarget(launch.Environment, "MUSE_SERVE_ARGS", core.SshHostOsWindows)
	if !found || strings.Contains(args, "--disable-sandbox") || !strings.Contains(args, "--keep") {
		t.Fatalf("unsafe Muse args: %q", args)
	}
	if _, _, found := core.LookupEnvironmentKeyForTarget(launch.Environment, "GH_TOKEN", core.SshHostOsWindows); found {
		t.Fatal("mixed-case GitHub token remained")
	}
	codex := codexLoginProfile(t, filepath.Join(dir, "codex"), "chatgpt")
	codex.Environment = core.EnvironmentFromMap(map[string]string{"OPENAI_API_KEY": "profile-secret"})
	launch, _, _, err = WorkerLaunchConfig(&session, &codex, nil, &locator, localBareLaunchWorkspace(sessionID), &settings, &config)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, found := core.LookupEnvironmentKeyForTarget(launch.Environment, "OPENAI_API_KEY", core.SshHostOsWindows); found {
		t.Fatal("mixed-case OpenAI credential remained")
	}
}

func TestMusePolicyUsesTargetKeyRules(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target core.SshHostOs
		want   string
	}{
		{"Windows", core.SshHostOsWindows, "--keep"},
		{"POSIX", core.SshHostOsPosix, "--disable-sandbox --keep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			environment := map[string]string{"Muse_Serve_Args": "--disable-sandbox --keep"}
			if err := core.HarnessKindMuse.ConfigureExecutionEnvironmentForTarget(core.ExecutionPolicyConfiguredApprovals, environment, tc.target); err != nil {
				t.Fatal(err)
			}
			if got := environment["Muse_Serve_Args"]; got != tc.want {
				t.Fatalf("Muse args = %q, want %q", got, tc.want)
			}
		})
	}
}
