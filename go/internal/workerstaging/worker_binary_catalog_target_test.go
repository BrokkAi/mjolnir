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
	"reflect"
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
		{Kind: core.TargetsTargetLocatorLocalBare},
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
				const key = "test-private-key"
				request := core.CodexCatalogRequest{URL: "https://provider.invalid/models", APIKey: key, Environment: map[string]string{"HTTPS_PROXY": "http://test-private-proxy.invalid:3128"}}
				calls := 0
				executor := &workerTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
					calls++
					if cmd.Program != want.Program || !slices.Equal(cmd.Args, want.Args) || !maps.Equal(cmd.Env, want.Env) || !cmd.SensitiveOutput {
						t.Fatalf("wrong command or output visibility for %s", executable)
					}
					input, ok := cmd.SensitiveStdin()
					var got core.CodexCatalogRequest
					wire, err := json.Marshal(cmd)
					if !ok || json.Unmarshal(input, &got) != nil || !reflect.DeepEqual(got, request) || err != nil ||
						strings.Contains(string(wire), key) || strings.Contains(string(wire), "test-private-proxy") {
						t.Fatal("catalog request must travel only on sensitive stdin")
					}
					return core.CommandOutput{Stdout: []byte(zaiCatalog)}, nil
				}}
				body, err := prep.CatalogFetcher(executor, &backend, root)(request)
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
			cache.Store(t.Name(), CatalogCacheKey(baseURL, "coding-plan-key", nil), zaiCatalog)
			fetch := (WorkerFilePreparation{}).CatalogFetcher(executor, &target, "/session")
			err := StageCodexCatalog(t.Name(), &profile, t.TempDir(), core.ProfileOnlySite(target.HostOS()), CatalogNetwork{}, fetch, cache)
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
		err := StageCodexCatalog(profileID, &profile, dir, core.ProfileOnlySite(target.HostOS()), CatalogNetwork{}, prep.CatalogFetcher(executor, &target, "/session"), CatalogCacheFor(&target))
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
	absolute := map[string]string{"SSL_CERT_DIR": "/certs:/extra", "SSL_CERT_FILE": "/etc/ca.pem", "CODEX_CA_CERTIFICATE": "/etc/extra.pem"}
	settings := maps.Clone(absolute)
	settings["ZAI_API_KEY"] = "coding-plan-key"
	profile.Environment = core.EnvironmentFromMap(settings)
	config.Profiles["glm"] = profile
	local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	if err := StageCodexCatalog("glm", &profile, t.TempDir(), core.ProfileOnlySite(local.HostOS()), CatalogNetwork{}, FetchCatalogOverHTTPS, CatalogCacheFor(&local)); err != nil {
		t.Fatal(err)
	}
	key := CatalogCacheKey(provider.URL, "coding-plan-key", nil)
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
			site := core.ProfileOnlySite(backend.HostOS())
			cache := CatalogCacheFor(&backend).WithEnvironment(t.Name())
			if err := StageCodexCatalog("glm", &profile, t.TempDir(), site, CatalogNetworkFor(&profile, site), func(core.CodexCatalogRequest) ([]byte, error) { return []byte(zaiCatalog), nil }, cache); err != nil {
				t.Fatal(err)
			}
			if _, ok := cache.Load("glm", CatalogCacheKey(provider.URL, "coding-plan-key", absolute)); !ok {
				t.Fatal("missing target catalog for absolute CA settings")
			}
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
		if _, err := fetch(core.CodexCatalogRequest{URL: "https://example.invalid/models", APIKey: "unused"}); !errors.Is(err, errCatalogHelper) {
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

// StageCodexCatalog gives every fetch, local or on the target, one request
// with the explicit network settings and nothing else the launch carries.
func TestCatalogRequestCarriesOnlyExplicitNetworkSettings(t *testing.T) {
	secrets := map[string]string{"OPENAI_API_KEY": "unrelated-secret"}
	with := func(settings map[string]string) map[string]string {
		merged := maps.Clone(secrets)
		maps.Copy(merged, settings)
		return merged
	}
	for _, tc := range []struct {
		name            string
		os              core.SshHostOs
		target, profile map[string]string
		want            map[string]string
	}{
		{"profile overrides target per setting", core.ThisMachineOS(),
			with(map[string]string{"HTTPS_PROXY": "http://target.invalid", "NO_PROXY": "target.invalid"}),
			with(map[string]string{"HTTPS_PROXY": "http://profile.invalid"}),
			map[string]string{"HTTPS_PROXY": "http://profile.invalid", "NO_PROXY": "target.invalid"}},
		{"explicit empty clears the target's setting", core.ThisMachineOS(),
			map[string]string{"HTTPS_PROXY": "http://target.invalid"}, map[string]string{"HTTPS_PROXY": ""},
			map[string]string{"HTTPS_PROXY": ""}},
		{"no settings", core.ThisMachineOS(), secrets, secrets, nil},
		{"Windows canonical spelling", core.SshHostOsWindows,
			map[string]string{"HTTPS_PROXY": "http://target.invalid"}, with(map[string]string{"https_proxy": "http://profile.invalid"}),
			map[string]string{"HTTPS_PROXY": "http://profile.invalid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := zaiProfile(t, t.TempDir())
			environment := map[string]string{"ZAI_API_KEY": "coding-plan-key"}
			maps.Copy(environment, tc.profile)
			profile.Environment = core.EnvironmentFromMap(environment)
			var got core.CodexCatalogRequest
			site := core.LaunchSite{OS: tc.os, Environment: tc.target}
			err := StageCodexCatalog(t.Name(), &profile, t.TempDir(), site, CatalogNetworkFor(&profile, site), func(request core.CodexCatalogRequest) ([]byte, error) {
				got = request
				return []byte(zaiCatalog), nil
			}, newIsolatedCatalogCache())
			want := core.CodexCatalogRequest{URL: "https://api.z.ai/api/v1/models", APIKey: "coding-plan-key", Environment: tc.want}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("request %+v (%v), want %+v", got, err, want)
			}
		})
	}
}

// A cached catalog stands in for a failed fetch only under the same key and
// network settings, so rotating a proxy or CA bundle never borrows another
// network's catalog. Keys hold digests, not values.
func TestCatalogCacheIsolatesProxyAndCARotation(t *testing.T) {
	stage := func(settings map[string]string, fetch CatalogFetch, cache CatalogCache) error {
		profile := zaiProfile(t, t.TempDir())
		environment := map[string]string{"ZAI_API_KEY": "coding-plan-key"}
		maps.Copy(environment, settings)
		profile.Environment = core.EnvironmentFromMap(environment)
		site := core.ProfileOnlySite(core.ThisMachineOS())
		return StageCodexCatalog("glm", &profile, t.TempDir(), site, CatalogNetworkFor(&profile, site), fetch, cache)
	}
	served := func(core.CodexCatalogRequest) ([]byte, error) { return []byte(zaiCatalog), nil }
	unreachable := func(core.CodexCatalogRequest) ([]byte, error) { return nil, errors.New("unreachable") }
	cache := newIsolatedCatalogCache()
	original := map[string]string{"HTTPS_PROXY": "http://secret-a.invalid", "SSL_CERT_FILE": "/secret/ca-1.pem"}
	if err := stage(original, served, cache); err != nil {
		t.Fatal(err)
	}
	if err := stage(original, unreachable, cache); err != nil {
		t.Fatalf("same settings lost their cached catalog: %v", err)
	}
	for _, rotated := range []map[string]string{
		{"HTTPS_PROXY": "http://secret-b.invalid", "SSL_CERT_FILE": "/secret/ca-1.pem"},
		{"HTTPS_PROXY": "http://secret-a.invalid", "SSL_CERT_FILE": "/secret/ca-2.pem"},
		nil,
	} {
		err := stage(rotated, unreachable, cache)
		requireErrorContains(t, err, "no cached copy")
		if strings.Contains(err.Error(), "secret") {
			t.Fatalf("error leaks a setting: %v", err)
		}
	}

	const url, key = "https://provider.invalid/v1", "provider-key"
	if CatalogCacheKey(url, key, map[string]string{}) != CatalogCacheKey(url, key, nil) {
		t.Fatal("empty settings changed the key")
	}
	if got := CatalogCacheKey(url, key, original); strings.Contains(got, "secret") || got == CatalogCacheKey(url, key, nil) {
		t.Fatalf("key %s must differ from the one without settings and hold no value", got)
	}
}

func TestCatalogRelativeCABypassesWarmCache(t *testing.T) {
	local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	site := core.ProfileOnlySite(local.HostOS())
	for _, name := range []string{"CODEX_CA_CERTIFICATE", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		for _, source := range []string{"inherited", "explicit"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				profile := zaiProfile(t, t.TempDir())
				path := "private-ca.pem"
				if name == "SSL_CERT_DIR" {
					path = t.TempDir() + string(filepath.ListSeparator) + "private-certs"
				}
				var network CatalogNetwork
				if source == "inherited" {
					t.Setenv(name, path)
				} else {
					profile.Environment = core.EnvironmentFromMap(map[string]string{"ZAI_API_KEY": "coding-plan-key", name: path})
					network = CatalogNetworkFor(&profile, site)
				}
				cache := newIsolatedCatalogCache()
				cache.Store("glm", CatalogCacheKey("https://api.z.ai/api/v1", "coding-plan-key", network.environment), zaiCatalog)
				message := name + " must be an absolute path for model catalog requests"
				executor := &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
					return core.CommandOutput{Status: core.CodexCatalogInvalidConfigExitCode, Stdout: []byte(" " + message + "\n"), Stderr: []byte("private stderr")}, nil
				}}
				helper := (WorkerFilePreparation{}).CatalogFetcher(executor, &local, "/session")
				for route, fetch := range map[string]CatalogFetch{"direct": FetchCatalogOverHTTPS, "helper": helper} {
					err := StageCodexCatalog("glm", &profile, t.TempDir(), site, network, fetch, cache)
					if err == nil || err.Error() != `profile "glm": `+message {
						t.Fatalf("%s: %v", route, err)
					}
				}
			})
		}
	}
}

func TestCatalogInvalidConfigRejectsUnexpectedOutput(t *testing.T) {
	profile := zaiProfile(t, t.TempDir())
	local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	cache := newIsolatedCatalogCache()
	cache.Store("glm", CatalogCacheKey("https://api.z.ai/api/v1", "coding-plan-key", nil), zaiCatalog)
	for _, output := range []string{"", "  \n", "SSL_CERT_FILE must be an absolute path for model catalog requests\nprivate stdout"} {
		executor := &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{Status: core.CodexCatalogInvalidConfigExitCode, Stdout: []byte(output), Stderr: []byte("private stderr")}, nil
		}}
		fetch := (WorkerFilePreparation{}).CatalogFetcher(executor, &local, "/session")
		err := StageCodexCatalog("glm", &profile, t.TempDir(), core.ProfileOnlySite(local.HostOS()), CatalogNetwork{}, fetch, cache)
		if !errors.Is(err, errCatalogHelper) || err.Error() != `profile "glm": `+errCatalogHelper.Error()+": invalid model catalog configuration" {
			t.Fatalf("unexpected diagnostic: %v", err)
		}
	}
}
