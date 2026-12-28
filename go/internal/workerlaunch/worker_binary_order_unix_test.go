//go:build unix

package workerlaunch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// v2_20LaunchError is what the worker of release 2.20.0 says about launch
// settings: it refused every top-level field it did not know.
func v2_20LaunchError(settings []byte) error {
	known := []string{
		"goal_resume_request", "run_mode", "session_id", "subagent_tools", "review_capture",
		"target_environment", "seed_image_environment", "harness", "harness_home",
		"authentication_marker", "bridge_command", "bridge_args", "harness_runtime",
		"environment", "cwd", "additional_directories", "native_session_id",
		"project_memory", "execution_policy",
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(settings, &fields); err != nil {
		return err
	}
	for field := range fields {
		if !slices.Contains(known, field) {
			return fmt.Errorf("unknown field `%s`", field)
		}
	}
	return nil
}

// Hard-won: #2185: settings were published before the stale worker beside them was replaced.
func TestAFailedStagingLeavesAWorkerThatReadsTheSettingsBesideIt(t *testing.T) {
	const marker = "MJ_TEST_WORKER_BINARY_ORDER"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).
			Env(marker, "1").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	current := workerLaunchReadFile(t, core.FakeWorkerDispatcher())
	const oldWorker = "worker of release 2.20.0"

	const installWorker = "link shared Mjolnir worker into session"
	index := 0
	for _, kind := range []workerstaging.WorkerFilePreparationKind{
		workerstaging.WorkerFilePreparationInstall,
		workerstaging.WorkerFilePreparationRefreshProfile,
	} {
		installFile := "install local worker launch configuration"
		if kind == workerstaging.WorkerFilePreparationRefreshProfile {
			installFile = "install local worker ownership marker"
		}
		for _, failing := range []string{installWorker, installFile} {
			index++
			id := strings.Repeat(fmt.Sprint(index), 32)
			dir := t.TempDir()
			source := filepath.Join(dir, "source")
			workerLaunchMkdirAll(t, source)
			workerLaunchWriteFile(t, filepath.Join(source, "config.toml"), "model = \"new\"\n")
			workerLaunchWriteFile(t, filepath.Join(source, "auth.json"), `{"OPENAI_API_KEY":"test-key"}`)
			config := core.DefaultConfig().WithLocalTargets()
			codex := core.NewHarnessProfile(core.HarnessKindCodex, source)
			config.Profiles["codex"] = codex
			root := filepath.Join(dir, id)
			backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
			session := store.CheckpointTestSession(id)
			session.LastProfile, session.HarnessKind = "codex", core.HarnessKindCodex
			session.NativeSessionID = nil
			session.NoProjectMemory = true
			session.ProjectDirectory = &dir
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
			session.TargetTemplateID = "localhost"
			workerLaunchMust(t, store.SaveSession(&session))
			state := workerLaunchValue[core.StateState](t)(store.LoadState())

			workerPath := filepath.Join(root, "hel")
			settings := filepath.Join(root, "launch.json")
			profile := filepath.Join(targets.TargetProfileHome(&backend, id, &codex), "config.toml")
			oldSettings := fmt.Sprintf(`{"session_id":%q,"run_mode":"harness","harness":"codex","bridge_command":"codex-acp",`+
				`"bridge_args":[],"environment":{},"cwd":%q,"execution_policy":"configured_approvals"}`, id, dir)
			workerLaunchMust(t, v2_20LaunchError([]byte(oldSettings)))
			workerLaunchMkdirAll(t, root)
			workerLaunchMkdirAll(t, filepath.Dir(profile))
			workerLaunchWriteFile(t, workerPath, oldWorker)
			workerLaunchWriteFile(t, settings, oldSettings)
			workerLaunchWriteFile(t, profile, "old profile")

			refused := errors.New("the target refused the command")
			stage := func(fail bool) (staged StagedWorkerProfile, err error) {
				executor := scriptedExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
					if fail && command.Purpose == failing {
						return core.CommandOutput{}, refused
					}
					return core.ProcessExecutor{}.Execute(command)
				}}
				store.WorkerTestScope(context.Background(), id, func(ctx context.Context) struct{} {
					_, staged, err = StageWorkerFilesFor(ctx, &config, &state, id, &backend, root, executor,
						workerstaging.WorkerFilePreparation{Kind: kind}, workerstaging.LaunchHistoryStored{}, nil)
					return struct{}{}
				})
				return staged, err
			}

			if _, err := stage(true); !errors.Is(err, refused) {
				t.Fatalf("kind %v, %s: %v", kind, failing, err)
			}
			if got := string(workerLaunchReadFile(t, settings)); got != oldSettings {
				t.Fatalf("kind %v, %s: settings changed to %s", kind, failing, got)
			}
			if failing == installWorker {
				if got := string(workerLaunchReadFile(t, workerPath)); got != oldWorker {
					t.Fatalf("kind %v: a failed install changed the worker", kind)
				}
				if got := string(workerLaunchReadFile(t, profile)); got != "old profile" {
					t.Fatalf("kind %v: a failed install changed the profile to %q", kind, got)
				}
			} else {
				if !bytes.Equal(workerLaunchReadFile(t, workerPath), current) {
					t.Fatalf("kind %v: the settings were due before the current worker", kind)
				}
				launch := workerLaunchValue[core.WorkerLaunchConfig](t)(core.WorkerLaunchConfigRead(settings))
				if launch.SessionID != id {
					t.Fatalf("kind %v: the current worker read session %q", kind, launch.SessionID)
				}
			}

			staged, err := stage(false)
			workerLaunchMust(t, err)
			if !bytes.Equal(workerLaunchReadFile(t, workerPath), current) {
				t.Fatalf("kind %v, %s: the retry left the old worker", kind, failing)
			}
			if kind == workerstaging.WorkerFilePreparationRefreshProfile {
				if got := string(workerLaunchReadFile(t, settings)); got != oldSettings {
					t.Fatalf("refresh replaced settings before publication: %s", got)
				}
				digest := sha256.Sum256(staged.Settings)
				result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-refresh", core.WorkerBuildID(), staged.Settings, fmt.Sprintf("%x", digest))
				workerLaunchMust(t, err)
				if result != worker.LaunchPublished {
					t.Fatalf("publish refreshed settings: %v", result)
				}
				settings = filepath.Join(root, core.FencedWorkerSettingsFile)
			}
			published := workerLaunchReadFile(t, settings)
			if !bytes.Equal(published, staged.Settings) {
				t.Fatalf("kind %v, %s: the retry published %s", kind, failing, published)
			}
			// The old worker would have refused these settings.
			if err := v2_20LaunchError(published); err == nil {
				t.Fatalf("release 2.20.0 reads the new settings: %s", published)
			}
			workerLaunchValue[core.WorkerLaunchConfig](t)(core.WorkerLaunchConfigRead(settings))
			if got := string(workerLaunchReadFile(t, profile)); !strings.Contains(got, `"new"`) {
				t.Fatalf("kind %v, %s: the retry left profile %q", kind, failing, got)
			}
		}
	}
}

func TestClaudeInstallOverExistingLogin(t *testing.T) {
	const marker = "MJ_TEST_CLAUDE_INSTALL_LOGIN"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).
			Env(marker, "1").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const credentials = `{"claudeAiOauth":{"accessToken":"new","refreshToken":"refresh"}}`
	executor := scriptedExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "security" {
			return core.CommandOutput{Stdout: []byte(credentials)}, nil
		}
		return core.ProcessExecutor{}.Execute(command)
	}}
	bedrock := map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}
	for i, tc := range []struct {
		name                  string
		profileEnv, targetEnv map[string]string
		wantLogin             bool
		switchTo              string
	}{
		{"profile", bedrock, nil, false, ""},
		{"target", nil, bedrock, false, ""},
		{"native", nil, nil, true, ""},
		{"recovery-bedrock", nil, nil, true, "CLAUDE_CODE_USE_BEDROCK"},
		{"recovery-vertex", nil, nil, true, "CLAUDE_CODE_USE_VERTEX"},
		{"recovery-foundry", nil, nil, true, "CLAUDE_CODE_USE_FOUNDRY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := strings.Repeat(fmt.Sprint(i+1), 32)
			dir, source := t.TempDir(), t.TempDir()
			workerLaunchWriteFile(t, filepath.Join(source, ".credentials.json"), credentials)
			config := core.DefaultConfig().WithLocalTargets()
			profile := core.NewHarnessProfile(core.HarnessKindClaude, source)
			profile.Environment = core.EnvironmentFromMap(tc.profileEnv)
			config.Profiles["claude"] = profile
			root := filepath.Join(dir, id)
			backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
			session := store.CheckpointTestSession(id)
			session.LastProfile, session.HarnessKind = "claude", profile.Kind
			session.NativeSessionID = nil
			session.NoProjectMemory = true
			session.ProjectDirectory = &dir
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
			session.TargetTemplateID = "localhost"
			settings := core.TargetRuntimeSettingsFromTemplate(config.Targets["localhost"])
			settings.Environment = tc.targetEnv
			session.TargetRuntime = &settings
			workerLaunchMust(t, store.SaveSession(&session))
			state := workerLaunchValue[core.StateState](t)(store.LoadState())
			home := targets.TargetProfileHome(&backend, id, &profile)
			workerLaunchMkdirAll(t, home)
			login := filepath.Join(home, ".credentials.json")
			workerLaunchWriteFile(t, login, `{"claudeAiOauth":{"accessToken":"old"}}`)
			store.WorkerTestScope(t.Context(), id, func(ctx context.Context) struct{} {
				_, _, err := StageWorkerFilesFor(ctx, &config, &state, id, &backend, root, executor, workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationInstall}, workerstaging.LaunchHistoryStored{}, nil)
				workerLaunchMust(t, err)
				return struct{}{}
			})
			data, err := os.ReadFile(login)
			if tc.wantLogin {
				var got map[string]map[string]string
				workerLaunchMust(t, err)
				workerLaunchMust(t, json.Unmarshal(data, &got))
				if oauth := got["claudeAiOauth"]; len(oauth) != 1 || oauth["accessToken"] != "new" {
					t.Errorf("installed login = %s", data)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Bedrock install left login %s (read error %v)", data, err)
			}
			if tc.switchTo == "" {
				return
			}

			// Recovery and idle upgrades publish new settings without staging
			// the profile again. Start with the real native login installed above.
			profile.Environment = core.EnvironmentFromMap(map[string]string{tc.switchTo: "1"})
			config.Profiles["claude"] = profile
			launch := workerLaunchValue[core.WorkerLaunchConfig](t)(WorkerLaunchConfigForMove(&config, &state, id, &backend, nil))
			if launch.Environment[tc.switchTo] != "1" {
				t.Fatalf("missing %s in recovery settings", tc.switchTo)
			}
			refresh, err := workerstaging.WorkerLaunchRefreshPlan(&backend, id, &launch)
			workerLaunchMust(t, err)
			digest := sha256.Sum256(refresh.Settings)
			result, err := worker.PublishSettingsLaunch(root, 0, "", "worker-owner-recovery", core.WorkerBuildID(), refresh.Settings, fmt.Sprintf("%x", digest))
			workerLaunchMust(t, err)
			if result != worker.LaunchPublished {
				t.Fatalf("publish recovery settings: %v", result)
			}
			if after, err := os.ReadFile(login); err != nil || !bytes.Equal(after, data) {
				t.Errorf("%s recovery publication changed native login (read error %v)", tc.switchTo, err)
			}
		})
	}
}
