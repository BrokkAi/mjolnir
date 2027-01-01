//go:build unix

package workerlaunch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// #2751. Only the session's host can serve this catalog. The same endpoint
// seen from the daemon traps any local GET, including a fallback attempt.
func TestACodexCatalogIsFetchedOnTheTargetAndNeverByTheDaemon(t *testing.T) {
	const marker = "MJ_TEST_CODEX_CATALOG_ON_TARGET"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).
			Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, name := range core.GithubAuthenticationEnvironment {
		t.Setenv(name, "")
	}
	for i, tc := range []struct {
		name                         string
		targetKey, withheld, builtIn bool
		refresh, installed, refuse   bool
	}{
		{name: "profile key"},
		{name: "target environment key", targetKey: true},
		{name: "install after publication", installed: true},
		{name: "refresh", refresh: true},
		{name: "refresh after publication", refresh: true, installed: true},
		{name: "install refused", refuse: true},
		{name: "refresh refused", refresh: true, installed: true, refuse: true},
		{name: "withheld enterprise token", withheld: true},
		{name: "built-in provider", builtIn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := fmt.Sprintf("synthetic-provider-key-%d", i)
			var local atomic.Int32
			trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				local.Add(1)
				w.WriteHeader(http.StatusTeapot)
			}))
			defer trap.Close()
			config := core.DefaultConfig()
			profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
			ssh := core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}
			template := core.TargetTemplateSshBare{SSH: ssh, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
			config.Targets["winbox"] = template
			runtime := core.TargetRuntimeSettingsFromTemplate(template)
			envKey := "PROXY_API_KEY"
			if tc.withheld {
				envKey = "GH_ENTERPRISE_TOKEN"
			}
			if tc.builtIn {
				workerLaunchWriteFile(t, filepath.Join(profile.Home, "auth.json"), `{"OPENAI_API_KEY":"test-key"}`)
			} else {
				workerLaunchWriteFile(t, filepath.Join(profile.Home, "config.toml"), fmt.Sprintf(`model = "target-only-model"
model_provider = "proxy"
[model_providers.proxy]
name = "Proxy"
base_url = "%s/v1"
env_key = "%s"
wire_api = "responses"
`, trap.URL, envKey))
			}
			if tc.targetKey {
				runtime.Environment = map[string]string{envKey: key}
			} else {
				profile.Environment = core.EnvironmentFromMap(map[string]string{envKey: key})
			}
			config.Profiles["codex"] = profile
			id := fmt.Sprintf("%02d777777777777777777777777777777", i)
			sshTarget := core.SshTargetFromSshConnection(&ssh)
			workspace := workerLaunchValue[string](t)(core.WorkspaceFor(&core.TargetsTargetTemplate{
				Kind: core.TargetsTargetTemplateSshBare, SSH: &sshTarget, WorkspacePrefix: ".local/share/hel/workspaces",
			}, id))
			session := store.CheckpointTestSession(id)
			session.NoProjectMemory, session.NoGithubCredentials = true, tc.withheld
			session.LastProfile, session.HarnessKind = "codex", core.HarnessKindCodex
			session.NativeSessionID = nil
			project := `C:\Users\dev\repo`
			session.ProjectDirectory = &project
			session.TargetTemplateID, session.TargetRuntime = "winbox", &runtime
			session.Target = core.TargetLocatorSshBare{Host: ssh.Host, Workspace: workspace}
			workerLaunchMust(t, store.SaveSession(&session))
			state := workerLaunchValue[core.StateState](t)(store.LoadState())
			backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &sshTarget, Workspace: workspace}
			root := workerLaunchValue[string](t)(core.WorkerRoot(&backend, id))
			prep := workerstaging.WorkerFilePreparation{BinaryInstalled: tc.installed, CacheInstalled: tc.refresh}
			if tc.refresh {
				prep.Kind = workerstaging.WorkerFilePreparationRefreshProfile
			}
			var commands, fetchAt int
			var helperDir string
			host := &windowsLaunchHost{reply: func(cmd *core.CommandSpec) (core.CommandOutput, bool) {
				commands++
				line := strings.Join(cmd.Args, " ")
				if !strings.Contains(line, "fetch-codex-catalog") {
					return core.CommandOutput{}, false
				}
				input, sensitive := cmd.SensitiveStdin()
				var req core.CodexCatalogRequest
				if !sensitive || !cmd.SensitiveOutput || json.Unmarshal(input, &req) != nil ||
					req.URL != trap.URL+"/v1/models" || req.APIKey != key || strings.Contains(line, key) || strings.Contains(line, trap.URL) {
					t.Error("expected admitted key and URL only on private stdin")
				}
				if fetchAt != 0 || (commands == 1) != tc.installed {
					t.Errorf("unexpected helper order, previous fetch %d, command %d", fetchAt, commands)
				}
				fetchAt = commands
				helperDir = req.WorkingDir
				if tc.refuse {
					return core.CommandOutput{Status: core.CodexCatalogUnavailableExitCode, Stdout: []byte("HTTP status 401 Unauthorized")}, true
				}
				return core.CommandOutput{Stdout: []byte(`{"models":[{"slug":"target-only-model"}]}`)}, true
			}}
			err := store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
				_, staged, err := StageWorkerFilesFor(ctx, &config, &state, id, &backend, root, host, prep, workerstaging.LaunchHistoryStored{}, nil)
				if err == nil && !tc.builtIn {
					var launch core.WorkerLaunchConfig
					workerLaunchMust(t, json.Unmarshal(staged.Settings, &launch))
					if helperDir == "" || helperDir != launch.Cwd {
						t.Errorf("catalog working directory = %q, want %q", helperDir, launch.Cwd)
					}
				}
				return err
			})
			if local.Load() != 0 || (fetchAt == 0) != (tc.builtIn || tc.withheld) {
				t.Fatalf("daemon GETs=%d, helper command=%d, launch error=%v", local.Load(), fetchAt, err)
			}
			if tc.refuse || tc.withheld {
				if err == nil || (tc.refuse && fetchAt != commands) || host.archive != nil || host.launch != nil || host.peer != nil {
					t.Fatalf("failed catalog must stop before live changes, fetch=%d commands=%d error=%v", fetchAt, commands, err)
				}
				return
			}
			workerLaunchMust(t, err)
			if !tc.builtIn && !strings.Contains(host.unpackProfile(t)["models.json"], "target-only-model") {
				t.Fatal("target's catalog missing from the staged profile")
			}
		})
	}
}
