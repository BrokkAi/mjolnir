package workerstaging

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
)

func TestCatalogFetchRunsPrivatelyOnSessionTarget(t *testing.T) {
	ssh := &core.SshTarget{Destination: "builder"}
	windows := &core.SshTarget{Destination: "win", Os: core.SshHostOsWindows}
	owner := "parent"
	for _, backend := range []core.TargetsTargetLocator{
		{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: "guest"},
		{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "guest"},
		{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: "guest"},
		{Kind: core.TargetsTargetLocatorSshPodman, SSH: ssh, ContainerID: "guest", BorrowedFrom: &owner},
		{Kind: core.TargetsTargetLocatorSshDocker, SSH: ssh, ContainerID: "guest"},
		{Kind: core.TargetsTargetLocatorSshAppleContainer, SSH: ssh, ContainerID: "guest"},
		{Kind: core.TargetsTargetLocatorSshNitro, SSH: ssh, ContainerID: "guest"},
		{Kind: core.TargetsTargetLocatorAwsEc2, SSH: ssh, Region: "west", InstanceID: "i-1"},
		{Kind: core.TargetsTargetLocatorSshHostBare, SSH: ssh},
		{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh},
		{Kind: core.TargetsTargetLocatorSshBare, SSH: windows},
	} {
		name := string(backend.Kind)
		if backend.SSH == windows {
			name += "_windows"
		}
		t.Run(name, func(t *testing.T) {
			root, private := "/root/session", "/private/hel"
			if backend.SSH == windows {
				root, private = "C:/session", "C:/private/hel.exe"
			}
			candidate := WorkerFilePreparation{Kind: WorkerFilePreparationStageCandidate, CatalogWorker: private}
			if backend.SSH == windows {
				candidate.CatalogWorker = ""
				candidate.WindowsMemorySeedRunner = &WindowsStoreRunner{executable: private, locator: &backend, readOnly: true}
			}
			for _, prep := range []WorkerFilePreparation{{Kind: WorkerFilePreparationInstall}, {Kind: WorkerFilePreparationRefreshProfile}, candidate} {
				executable := launchfence.InstalledWorker(&backend, root)
				if prep.Kind == WorkerFilePreparationStageCandidate {
					executable = private
				}
				want := launchfence.Command(&backend, executable, "fetch-codex-catalog")
				const url, key = "https://provider.invalid/models", "test-private-key"
				calls := 0
				executor := &workerTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
					calls++
					if cmd.Program != want.Program || !slices.Equal(cmd.Args, want.Args) || !maps.Equal(cmd.Env, want.Env) || !cmd.SensitiveOutput {
						t.Fatalf("wrong command or output visibility for %s", executable)
					}
					input, ok := cmd.SensitiveStdin()
					var got map[string]string
					wire, err := json.Marshal(cmd)
					if !ok || json.Unmarshal(input, &got) != nil || !maps.Equal(got, map[string]string{"url": url, "api_key": key}) || err != nil || strings.Contains(string(wire), key) {
						t.Fatal("catalog request must travel only on sensitive stdin")
					}
					return core.CommandOutput{Stdout: []byte(zaiCatalog)}, nil
				}}
				body, err := prep.CatalogFetcher(executor, &backend, root)(url, key)
				if err != nil || string(body) != zaiCatalog || calls != 1 {
					t.Fatalf("fetch via %s: %d calls, %v", executable, calls, err)
				}
			}
		})
	}
}

type catalogTestExecutor struct {
	workerTestExecutor
	shutdown bool
}

func (e *catalogTestExecutor) ShutdownInterrupted() bool { return e.shutdown }

func TestCatalogInvalidURLBypassesWarmCache(t *testing.T) {
	remote := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshDocker, SSH: &core.SshTarget{Destination: "host"}, ContainerID: "guest"}
	local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	executor := &catalogTestExecutor{}
	executor.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: core.CodexCatalogInvalidURLExitCode, Stdout: []byte("private stdout"), Stderr: []byte("private stderr")}, nil
	}
	for _, baseURL := range []string{"https://a b/private", "ftp://provider.example/v1", "//provider.example", "http://:8080"} {
		profile := zaiProfile(t, t.TempDir())
		writeFixture(t, filepath.Join(profile.Home, "config.toml"), []byte(strings.Replace(zaiConfig, "https://api.z.ai/api/v1", baseURL, 1)))
		for _, target := range []core.TargetsTargetLocator{local, remote} {
			cache := CatalogCacheFor(&target)
			cache.Store(t.Name(), CatalogCacheKey(baseURL, "coding-plan-key"), zaiCatalog)
			fetch := (WorkerFilePreparation{}).CatalogFetcher(executor, &target, "/session")
			err := StageCodexCatalog(t.Name(), &profile, t.TempDir(), core.ProfileOnlySite(target.HostOS()), fetch, cache)
			if !errors.Is(err, core.ErrCodexCatalogInvalidURL) || err.Error() != `profile "`+t.Name()+`": the model catalog URL is not valid` {
				t.Fatalf("%q on %v: error=%v", baseURL, target.Kind, err)
			}
		}
	}
}

func TestCatalogFallbackRequiresProviderOutageOnSameTarget(t *testing.T) {
	profile := zaiProfile(t, t.TempDir())
	profileID := t.TempDir()
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshDocker, SSH: &core.SshTarget{Destination: "host"}, ContainerID: "guest"}
	output := core.CommandOutput{Stdout: []byte(zaiCatalog)}
	var failure error
	executor := &catalogTestExecutor{}
	executor.execute = func(*core.CommandSpec) (core.CommandOutput, error) { return output, failure }
	stage := func(target core.TargetsTargetLocator) error {
		prep := WorkerFilePreparation{}
		dir := t.TempDir()
		err := StageCodexCatalog(profileID, &profile, dir, core.ProfileOnlySite(target.HostOS()), prep.CatalogFetcher(executor, &target, "/session"), CatalogCacheFor(&target))
		if err == nil {
			catalog := readStagedCatalog(t, dir)
			if !slices.Contains(catalog.Slugs(), "glm-5.3") {
				t.Fatal("missing provider model")
			}
		}
		if err != nil && strings.Contains(err.Error(), "private std") {
			t.Fatalf("helper output leaked: %v", err)
		}
		return err
	}
	if err := stage(backend); err != nil {
		t.Fatal(err)
	}
	// A bad response must fail this launch without evicting the good copy.
	output.Stdout = []byte("private stdout")
	requireErrorContains(t, stage(backend), "parse model catalog")
	output = core.CommandOutput{Status: core.CodexCatalogUnavailableExitCode, Stdout: []byte("provider unavailable"), Stderr: []byte("private stderr")}
	backend.BorrowedFrom = &profileID
	if err := stage(backend); err != nil {
		t.Fatal(err)
	}
	other := backend
	other.ContainerID = "other"
	requireErrorContains(t, stage(other), "no cached copy", "provider unavailable")
	other = backend
	other.Kind = core.TargetsTargetLocatorSshPodman
	requireErrorContains(t, stage(other), "no cached copy", "provider unavailable")
	other = backend
	other.SSH = &core.SshTarget{Destination: "host", SSHArgs: []string{"-p", "2222"}}
	requireErrorContains(t, stage(other), "no cached copy", "provider unavailable")
	executor.cancelled = func() bool { return true }
	if !core.CancellationOnlyError(stage(backend)) {
		t.Fatal("cached catalog hid cancellation")
	}
	executor.cancelled = nil
	executor.shutdown = true
	if stage(backend) == nil {
		t.Fatal("cached catalog hid shutdown")
	}
	executor.shutdown = false
	output.Status = 255
	output.Stdout = []byte("private stdout")
	if !errors.Is(stage(backend), errCatalogHelper) {
		t.Fatal("cached catalog hid failed command")
	}
	for _, failure = range []error{errors.New("transport unavailable"), context.Canceled} {
		output = core.CommandOutput{}
		if err := stage(backend); err == nil || core.CancellationOnlyError(err) != core.CancellationOnlyError(failure) {
			t.Fatalf("catalog staging changed %v to %v", failure, err)
		}
	}
}

func TestCatalogPrewarmUsesOnlyTargetCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer coding-plan-key" {
			t.Error("missing local credential")
		}
		calls.Add(1)
		_, _ = io.WriteString(w, zaiCatalog)
	}))
	defer provider.Close()
	profile := zaiProfile(t, t.TempDir())
	writeFixture(t, filepath.Join(profile.Home, "config.toml"), []byte(strings.ReplaceAll(zaiConfig, "https://api.z.ai/api/v1", provider.URL)))
	config := core.DefaultConfig()
	config.Profiles["glm"] = profile
	local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	prep := WorkerFilePreparation{}
	if err := StageCodexCatalog("glm", &profile, t.TempDir(), core.ProfileOnlySite(local.HostOS()), prep.CatalogFetcher(&workerTestExecutor{}, &local, ""), CatalogCacheFor(&local)); err != nil {
		t.Fatal(err)
	}
	key := CatalogCacheKey(provider.URL, "coding-plan-key")
	if _, ok := (SharedCatalogCache{}).Load("glm", key); !ok {
		t.Fatal("discovery did not share local catalog")
	}
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshDocker{SSH: core.SshConnection{Host: "builder"}})
	session := core.SessionRecord{Target: core.TargetLocatorSshDocker{Host: "builder", ContainerID: "guest"}, TargetRuntime: &runtime}
	backend, err := core.RecordedBackendLocator(session.Target, "", "", &runtime, nil, &config)
	if err != nil {
		t.Fatal(err)
	}
	for _, warm := range []bool{false, true} {
		if warm {
			CatalogCacheFor(&backend).WithEnvironment(t.Name()).Store("glm", key, zaiCatalog)
		}
		offered := false
		stop := errors.New("inspected offer")
		executor := &workerTestExecutor{
			execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if strings.Contains(strings.Join(cmd.Args, " "), "fetch-codex-catalog") {
					t.Fatal("prewarm fetched on target")
				}
				return core.CommandOutput{}, nil
			},
			executeWithStdin: func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
				for _, entry := range input.(*batchInput).manifest.objects {
					if entry.path == StagedCatalogFile {
						offered = true
					}
				}
				return core.CommandOutput{}, stop
			},
		}
		_, err := PrewarmProfileContent(&config, &session, "glm", executor)
		// With no shareable objects, prewarm completes without negotiating.
		if (err != nil && !errors.Is(err, stop)) || offered != warm {
			t.Fatalf("target cache warm=%v, offered=%v: %v", warm, offered, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("wanted only the local GET, got %d", calls.Load())
	}
}

func TestCatalogCacheSeparatesEC2InstancesAtReusedAddress(t *testing.T) {
	target := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAwsEc2, SSH: &core.SshTarget{Destination: "host"}, Region: "west", InstanceID: "i-1"}
	original := CatalogCacheFor(&target)
	target.Region = "east"
	if CatalogCacheFor(&target) == original {
		t.Fatal("region changed without changing catalog scope")
	}
	target.Region, target.InstanceID = "west", "i-2"
	if CatalogCacheFor(&target) == original {
		t.Fatal("instance changed without changing catalog scope")
	}
}

// A live worker can predate the helper. A missing or mismatched preparation
// must fail before the executor sees any credential, even with a warm cache.
func TestCatalogFetchRequiresACompatibleCandidateHelper(t *testing.T) {
	posix := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "host"}}
	win := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "win", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		target *core.TargetsTargetLocator
		runner *WindowsStoreRunner
	}{
		{&posix, nil},
		{&win, nil},
		{&win, &WindowsStoreRunner{locator: &win, executable: "hel.exe"}},
		{&win, &WindowsStoreRunner{locator: &posix, executable: "hel.exe", readOnly: true}},
	} {
		prep := WorkerFilePreparation{Kind: WorkerFilePreparationStageCandidate, WindowsMemorySeedRunner: tc.runner}
		fetch := prep.CatalogFetcher(&workerTestExecutor{}, tc.target, "root")
		if _, err := fetch("https://example.invalid/models", "unused"); !errors.Is(err, errCatalogHelper) {
			t.Fatalf("invalid preparation was not refused: %v", err)
		}
	}
}

func TestCatalogRetirementOnlyTagsEphemeralNetworks(t *testing.T) {
	ssh := &core.SshTarget{Destination: "host"}
	for _, tc := range []struct {
		target core.TargetsTargetLocator
		keep   bool
	}{
		{core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, true},
		{core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}, true},
		{core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshDocker, SSH: ssh, ContainerID: "guest"}, false},
		{core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshNitro, SSH: ssh, ContainerID: "enclave"}, false},
		{core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAwsEc2, SSH: ssh, Region: "west", InstanceID: "i-1"}, false},
	} {
		cache := CatalogCacheFor(&tc.target)
		cache.WithEnvironment(t.Name()).Store(t.Name(), "key", "catalog")
		ForgetCatalogCacheForEnvironment("")
		if body, _ := cache.Load(t.Name(), "key"); body != "catalog" {
			t.Fatalf("%v: missing catalog before retirement", tc.target.Kind)
		}
		ForgetCatalogCacheForEnvironment(t.Name())
		if _, ok := cache.Load(t.Name(), "key"); ok != tc.keep {
			t.Fatalf("%v: cache hit after retirement = %v, want %v", tc.target.Kind, ok, tc.keep)
		}
	}
}
