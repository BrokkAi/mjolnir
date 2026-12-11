package workerstaging

import (
	"maps"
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

func TestEnvironmentLayersChooseLookupWinner(t *testing.T) {
	for _, tc := range []struct {
		name          string
		target        core.SshHostOs
		base, profile map[string]string
		want          map[string]string
	}{
		{"windows same layer", core.SshHostOsWindows, nil, map[string]string{"PATH": "upper", "Path": "mixed"}, map[string]string{"Path": "mixed"}},
		{"windows both layers", core.SshHostOsWindows, map[string]string{"PATH": "base-upper", "Path": "base-mixed"}, map[string]string{"PATH": "profile-upper", "Path": "profile-mixed"}, map[string]string{"Path": "profile-mixed"}},
		{"windows overriding spelling", core.SshHostOsWindows, map[string]string{"PATH": "base"}, map[string]string{"PATH": "profile-upper", "Path": "profile-mixed"}, map[string]string{"Path": "profile-mixed"}},
		{"posix distinct", core.SshHostOsPosix, map[string]string{"PATH": "base"}, map[string]string{"PATH": "upper", "Path": "mixed"}, map[string]string{"PATH": "upper", "Path": "mixed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			core.ApplyEnvironmentForTarget(got, tc.base, tc.target)
			core.ApplyEnvironmentForTarget(got, tc.profile, tc.target)
			if !maps.Equal(got, tc.want) {
				t.Fatalf("environment = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWindowsStagedProfileSelectsOnePathFromDuplicateSpellings(t *testing.T) {
	const sessionID = "0123456789abcdef0123456789abcdef"
	profile := codexLoginProfile(t, filepath.Join(t.TempDir(), "profile"), "chatgpt")
	profile.Environment = core.EnvironmentFromMap(map[string]string{"PATH": "profile-upper", "Path": "profile-mixed"})
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	settings.Environment = map[string]string{"PATH": "target-upper", "Path": "target-mixed"}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}, Workspace: "workspace/" + sessionID}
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
	for key := range launch.Environment {
		if strings.EqualFold(key, "PATH") {
			count++
		}
	}
	if _, value, found := core.LookupEnvironmentKeyForTarget(launch.Environment, "PATH", core.SshHostOsWindows); count != 1 || !found || value != "profile-mixed" {
		t.Fatalf("staged PATH = %v", launch.Environment)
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
		key    string
		want   string
	}{
		{"Windows", core.SshHostOsWindows, "MUSE_SERVE_ARGS", "--keep"},
		{"POSIX", core.SshHostOsPosix, "Muse_Serve_Args", "--disable-sandbox --keep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			environment := map[string]string{"Muse_Serve_Args": "--disable-sandbox --keep"}
			if err := core.HarnessKindMuse.ConfigureExecutionEnvironmentForTarget(core.ExecutionPolicyConfiguredApprovals, environment, tc.target); err != nil {
				t.Fatal(err)
			}
			if got := environment[tc.key]; got != tc.want {
				t.Fatalf("Muse args = %q, want %q", got, tc.want)
			}
		})
	}
}
