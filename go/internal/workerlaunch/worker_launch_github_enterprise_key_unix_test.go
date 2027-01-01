//go:build unix

package workerlaunch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A session with GitHub credentials turned off has the worker remove all four
// GitHub token variables from the harness (core.GithubAuthenticationEnvironment),
// so a Codex custom provider whose env_key is one of the two enterprise
// variables has no key to read. The launch must refuse that profile and must
// not send the token to the provider's /models. A session with GitHub
// credentials keeps both: it is how a GitHub Enterprise provider is used.
// #3378. The catalog is fetched through `worker fetch-codex-catalog` on the
// session's target, local bare sessions included (#2751).
func TestACredentialFreeSessionNeverSendsAnEnterpriseGithubTokenToTheProviderCatalog(t *testing.T) {
	const marker = "MJ_TEST_CREDENTIAL_FREE_ENTERPRISE_KEY"
	if _, ok := os.LookupEnv(marker); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).
			Env(marker, "1").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	for _, name := range core.GithubAuthenticationEnvironment {
		t.Setenv(name, "")
	}
	for _, name := range core.CodexCredentialEnvironment {
		t.Setenv(name, "")
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()

	const catalog = `{"models":[{"slug":"m1","supported_reasoning_levels":["low","high"]}]}`
	index := 0
	for _, envKey := range []string{"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		for _, noGithubCredentials := range []bool{true, false} {
			index++
			name := envKey + " with GitHub credentials"
			if noGithubCredentials {
				name = envKey + " without GitHub credentials"
			}
			var mutex sync.Mutex
			var sent []string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mutex.Lock()
				sent = append(sent, r.Header.Get("Authorization"))
				mutex.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(catalog))
			}))
			t.Cleanup(provider.Close)

			id := strings.Repeat(string(rune('a'+index)), 32)
			dir := t.TempDir()
			source := filepath.Join(dir, "source")
			workerLaunchMkdirAll(t, source)
			workerLaunchWriteFile(t, filepath.Join(source, "config.toml"),
				"model = \"m1\"\nmodel_provider = \"proxy\"\n\n[model_providers.proxy]\nname = \"Proxy\"\n"+
					"base_url = \""+provider.URL+"/v1\"\nenv_key = \""+envKey+"\"\nwire_api = \"responses\"\n")
			config := core.DefaultConfig().WithLocalTargets()
			codex := core.NewHarnessProfile(core.HarnessKindCodex, source)
			codex.Environment = core.EnvironmentFromMap(map[string]string{envKey: "ghes_secret_" + id})
			config.Profiles["codex"] = codex
			root := filepath.Join(dir, id)
			workerLaunchMkdirAll(t, root)
			backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
			session := store.CheckpointTestSession(id)
			session.LastProfile, session.HarnessKind = "codex", core.HarnessKindCodex
			session.NativeSessionID = nil
			session.NoProjectMemory = true
			session.NoGithubCredentials = noGithubCredentials
			session.ProjectDirectory = &dir
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
			session.TargetTemplateID = "localhost"
			workerLaunchMust(t, store.SaveSession(&session))
			state := workerLaunchValue[core.StateState](t)(store.LoadState())

			executor := &catalogHelperExecutor{}
			err := store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
				_, _, err := StageWorkerFilesFor(ctx, &config, &state, id, &backend, root, executor,
					workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationInstall}, workerstaging.LaunchHistoryStored{}, nil)
				return err
			})
			mutex.Lock()
			got := append([]string(nil), sent...)
			mutex.Unlock()
			if noGithubCredentials {
				if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition {
					t.Errorf("%s: the launch must refuse the profile with a precondition refusal, got %v", name, err)
				} else if message := refusal.Message(); strings.Contains(message, envKey) || !strings.Contains(message, "`env_key`") || !strings.Contains(message, "withholds GitHub credentials") ||
					strings.Contains(message, "from_env") || strings.Contains(message, "ghes_secret") {
					t.Errorf("%s: the refusal must explain the env_key policy without the variable, value or a from_env workaround: %s", name, message)
				}
				if len(got) != 0 || executor.fetches != 0 {
					t.Errorf("%s: the launch sent %q (%d helper runs) to the provider's /models, but the worker removes the variable from the harness", name, got, executor.fetches)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: the launch refused a profile whose session holds GitHub credentials: %v", name, err)
			}
			if executor.fetches != 1 {
				t.Errorf("%s: the catalog was fetched by the target's helper %d times, want once", name, executor.fetches)
			}
			if want := []string{"Bearer ghes_secret_" + id}; len(got) != 1 || got[0] != want[0] {
				t.Errorf("%s: /models received %q, want %q", name, got, want)
			}
		}
	}
}

// catalogHelperExecutor runs a session's commands on this machine, as a local
// bare target does, and answers the catalog helper with the request the
// daemon sent it on standard input: the fake worker installed in the root is a
// script and cannot make the HTTP request itself.
type catalogHelperExecutor struct {
	core.ProcessExecutor
	fetches int
}

func (e *catalogHelperExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if !slices.Contains(command.Args, "fetch-codex-catalog") {
		return e.ProcessExecutor.Execute(command)
	}
	e.fetches++
	input, sensitive := command.SensitiveStdin()
	var request core.CodexCatalogRequest
	if !sensitive || !command.SensitiveOutput || json.Unmarshal(input, &request) != nil {
		return core.CommandOutput{}, errors.New("the catalog request must travel on private standard input")
	}
	body, err := request.Fetch()
	if err != nil {
		return core.CommandOutput{}, err
	}
	return core.CommandOutput{Stdout: body}, nil
}
