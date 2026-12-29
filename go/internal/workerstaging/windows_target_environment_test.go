package workerstaging

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestStagedTargetEnvironmentRespectsTargetKeyCase(t *testing.T) {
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
			launch := stagedEnvironmentLaunch(t, tc.targetOS,
				map[string]string{tc.targetKey: "target-bin"},
				map[string]string{tc.profileKey: "profile-bin"})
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

func stagedEnvironmentLaunch(t *testing.T, targetOS core.SshHostOs, targetEnv, profileEnv map[string]string) core.WorkerLaunchConfig {
	t.Helper()
	const sessionID = "0123456789abcdef0123456789abcdef"
	profile := codexLoginProfile(t, filepath.Join(t.TempDir(), "profile"), "chatgpt")
	profile.Environment = core.EnvironmentFromMap(profileEnv)
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	settings.Environment = targetEnv
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: targetOS}, Workspace: "workspace/" + sessionID}
	project := "/repo"
	if targetOS.IsWindows() {
		project = "C:/repo"
	}
	session := store.CheckpointTestSession(sessionID)
	session.ProjectDirectory = &project
	session.Target = core.TargetLocatorSshBare{Host: "test", Workspace: "workspace/" + sessionID}
	config := core.DefaultConfig()
	launch, _, _, err := WorkerLaunchConfig(&session, &profile, nil, &locator, localBareLaunchWorkspace(sessionID), &settings, &config)
	if err != nil {
		t.Fatal(err)
	}
	return launch
}

func TestStagedMiseConfigDirRoundTrip(t *testing.T) {
	const key = "MISE_CONFIG_DIR"
	for _, platform := range []struct {
		name      string
		os        core.SshHostOs
		targetKey string
	}{
		{"posix", core.SshHostOsPosix, key},
		{"windows", core.SshHostOsWindows, "Mise_Config_Dir"},
	} {
		for _, tc := range []struct {
			name, target string
			profile      map[string]string
		}{
			{"absent profile", "", nil},
			{"empty profile", "", map[string]string{key: ""}},
			{"custom profile", "", map[string]string{key: "profile-dir"}},
			{"custom target empty profile", "target-dir", map[string]string{key: ""}},
		} {
			t.Run(platform.name+"/"+tc.name, func(t *testing.T) {
				target := map[string]string{platform.targetKey: tc.target}
				launch := stagedEnvironmentLaunch(t, platform.os, target, tc.profile)
				data, err := EncodeWorkerLaunchSettings(&launch)
				if err != nil {
					t.Fatal(err)
				}
				var got core.WorkerLaunchConfig
				if err := json.Unmarshal(data, &got); err != nil {
					t.Fatal(err)
				}
				check := func(layer string, env, want map[string]string) {
					t.Helper()
					entries := map[string]string{}
					for k, v := range env {
						if strings.EqualFold(k, key) {
							entries[k] = v
						}
					}
					if !maps.Equal(entries, want) {
						t.Errorf("%s MISE_CONFIG_DIR entries = %q, want %q", layer, entries, want)
					}
				}
				check("target_environment", got.TargetEnvironment, target)
				check("environment", got.Environment, tc.profile)
			})
		}
	}
}

func TestWindowsStagedProfileSelectsOnePathFromDuplicateSpellings(t *testing.T) {
	launch := stagedEnvironmentLaunch(t, core.SshHostOsWindows,
		map[string]string{"PATH": "target-upper", "Path": "target-mixed"},
		map[string]string{"PATH": "profile-upper", "Path": "profile-mixed"})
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

func TestStagedProjectToolsRoots(t *testing.T) {
	const key = core.SessionProjectToolsRoots
	forged := map[string]string{key: "forged"}
	posix := stagedEnvironmentLaunch(t, core.SshHostOsPosix, forged, forged)
	for _, layer := range []map[string]string{posix.Environment, posix.TargetEnvironment} {
		if _, found := layer[key]; found {
			t.Fatal("bare POSIX launch enabled project tools")
		}
	}

	launch := stagedEnvironmentLaunch(t, core.SshHostOsWindows,
		map[string]string{strings.ToLower(key): "target"},
		map[string]string{strings.ToLower(key): "profile"})
	if _, _, found := core.LookupEnvironmentKeyForTarget(launch.TargetEnvironment, key, core.SshHostOsWindows); found {
		t.Fatal("target supplied project tools roots")
	}
	if _, found := launch.Environment[strings.ToLower(key)]; found {
		t.Fatal("profile supplied project tools roots")
	}
	const want = `["C:\\repo"]`
	if got := launch.Environment[key]; got != want {
		t.Fatalf("project tools roots = %s, want %s", got, want)
	}
}
