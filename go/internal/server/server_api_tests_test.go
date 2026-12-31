// Port of the options, profile configuration and login error tests of
// mj-server/src/server/api/tests.rs. The tests that go on to start a session
// run as far as the start route, which another unit fills, and then skip.

package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

var sampleSecrets = []string{
	"/highly/secret/codex",
	"secret-token",
	"secret.registry/image",
	"secret-target",
	"/private/source/hel",
	"native-secret-id",
}

// apiBearer is `bearer`: the API token the test server holds.
var apiBearer = map[string]string{"Authorization": "Bearer test-api-token"}

// startRequest is `start_request`.
func startRequest(app http.Handler, body string) *httptest.ResponseRecorder {
	headers := map[string]string{"Content-Type": "application/json"}
	for name, value := range apiBearer {
		headers[name] = value
	}
	return request(app, http.MethodPost, "/api/v1/sessions", headers, body)
}

func TestOptionsListWhatACallerMayLaunchWithoutLeakingConfiguration(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		snapshot.Bundles[0].DefaultContainerSize = &core.HostContainerSize{Cpus: 8, MemoryBytes: 16 * 1024 * 1024 * 1024}
	})

	response := getWith(app, "/api/v1/options", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	if got := response.Header().Get(APIVersionHeader); got != APIVersion {
		t.Fatalf("%s = %q, want %q", APIVersionHeader, got, APIVersion)
	}
	text := response.Body.String()
	for _, secret := range sampleSecrets {
		if strings.Contains(text, secret) {
			t.Fatalf("the launch options published %s", secret)
		}
	}
	body := mustParse(t, text)

	if got := mustMarshal(t, valueMember(body, "revision")); got != "1" {
		t.Fatalf("revision = %s, want 1", got)
	}
	profiles := valueMember(body, "profiles").([]any)
	if valueMember(profiles[0], "id") != "codex-1" || valueMember(profiles[0], "harness") != "codex" {
		t.Fatalf("profiles = %v", profiles)
	}
	bundles := valueMember(body, "bundles").([]any)
	if valueMember(bundles[0], "id") != "hel" {
		t.Fatalf("bundles = %v", bundles)
	}
	bundleSize := valueMember(bundles[0], "default_container_size")
	if bundleSize == nil {
		t.Fatalf("bundles[0] has no default_container_size: %v", bundles[0])
	}
	if got := mustMarshal(t, valueMember(bundleSize, "cpus")); got != "8" {
		t.Fatalf("default_container_size.cpus = %s, want 8", got)
	}
	if got := mustMarshal(t, valueMember(bundleSize, "memory_bytes")); got != "17179869184" {
		t.Fatalf("default_container_size.memory_bytes = %s, want 17179869184", got)
	}
	repositories := valueMember(bundles[0], "repositories").([]any)
	if valueMember(repositories[0], "github") != "owner/hel" {
		t.Fatalf("repositories = %v", repositories)
	}

	var raw any
	for _, target := range valueMember(body, "targets").([]any) {
		if valueMember(target, "id") == "raw" {
			raw = target
		}
	}
	if raw == nil {
		t.Fatalf("no raw target in %s", text)
	}
	if valueMember(raw, "kind") != "local-bare" {
		t.Fatalf("kind = %v", valueMember(raw, "kind"))
	}
	if valueMember(raw, "requires_project_directory") != true {
		t.Fatal("raw does not require a project directory")
	}
	// No host reading covers this target in this test. An unchecked target is
	// unknown, not unavailable: nothing has said it is broken.
	if valueMember(raw, "availability") != "unknown" {
		t.Fatalf("availability = %v, want unknown", valueMember(raw, "availability"))
	}
	if valueMember(raw, "host") != nil || valueMember(raw, "unavailable_reason") != nil {
		t.Fatalf("raw = %v", raw)
	}

	// Nothing has been saved as this instance's default.
	if valueMember(body, "default") != nil {
		t.Fatalf("default = %v", valueMember(body, "default"))
	}
}

// Hard-won: ba563efa: options said Docker was ready while doctor and the dashboard found no engine.
func TestOptionsPublishTheDaemonVerdictsWithoutClassifyingHostCapacity(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		snapshot.Profiles[0].Availability = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "Codex is not installed here."}
		podman := &snapshot.Targets[0]
		podman.Availability = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "Start Podman and try again."}
		docker := *podman
		docker.ID = "docker"
		docker.Kind = "local-docker"
		docker.RuntimeMissing = true
		docker.Availability = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "Docker is not installed on this host"}
		snapshot.Targets = append(snapshot.Targets, docker)
		for _, entry := range []struct {
			id, kind     string
			availability wiretypes.AvailabilityVerdict
		}{
			{"apple", "apple-container", wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictAvailable}},
			{"remote-apple", "ssh-apple-container", wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictAvailable}},
			{"broken-apple", "ssh-apple-container", wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "Apple container check exited with status 64."}},
		} {
			apple := snapshot.Targets[0]
			apple.ID = entry.id
			apple.Kind = entry.kind
			apple.Availability = entry.availability
			snapshot.Targets = append(snapshot.Targets, apple)
		}
		one := uint8(20)
		sampled := uint64(1)
		snapshot.Capacity = []ViewerTargetCapacity{{
			ID:                    "local",
			Label:                 "local",
			TargetIDs:             []string{"docker", "podman", "raw"},
			CPUPercent:            &one,
			SampledAtEpochSeconds: &sampled,
		}}
	})
	response := getWith(app, "/api/v1/options", apiBearer)
	body := mustParse(t, response.Body.String())
	targets := valueMember(body, "targets").([]any)
	target := func(id string) any {
		for _, candidate := range targets {
			if valueMember(candidate, "id") == id {
				return candidate
			}
		}
		t.Fatalf("no target %s", id)
		return nil
	}

	if valueMember(target("docker"), "availability") != "unavailable" ||
		valueMember(target("docker"), "unavailable_reason") != "Docker is not installed on this host" ||
		valueMember(target("docker"), "runtime_missing") != true {
		t.Fatalf("docker = %v", target("docker"))
	}
	if valueMember(target("podman"), "availability") != "unavailable" ||
		valueMember(target("podman"), "unavailable_reason") != "Start Podman and try again." {
		t.Fatalf("podman = %v", target("podman"))
	}
	if _, present := target("podman").(jsonvalue.Object).Get("runtime_missing"); present {
		t.Fatal("podman publishes runtime_missing")
	}
	for _, id := range []string{"apple", "remote-apple"} {
		if valueMember(target(id), "availability") != "ready" || valueMember(target(id), "unavailable_reason") != nil {
			t.Fatalf("%s = %v", id, target(id))
		}
	}
	if valueMember(target("broken-apple"), "availability") != "unavailable" ||
		valueMember(target("broken-apple"), "unavailable_reason") != "Apple container check exited with status 64." {
		t.Fatalf("broken-apple = %v", target("broken-apple"))
	}
	if valueMember(target("raw"), "availability") != "unknown" {
		t.Fatalf("raw = %v", target("raw"))
	}
	// The previous CLI strictly decodes each profile in the stable options
	// response, even when a daemon has probed its availability.
	var legacy struct {
		ID      string `json:"id"`
		Harness string `json:"harness"`
	}
	if err := core.SerdeDecodeStruct([]byte(mustMarshal(t, valueMember(body, "profiles").([]any)[0])), &legacy, true); err != nil {
		t.Fatal(err)
	}
	if legacy.ID != "codex-1" || legacy.Harness != "codex" {
		t.Fatalf("legacy = %+v", legacy)
	}

	started := startRequest(app, `{"profile_id":"codex-1","target_id":"docker","bundle_id":"hel"}`)
	if started.Code != http.StatusBadRequest {
		t.Fatalf("start = %d, want 400", started.Code)
	}
	if !strings.Contains(started.Body.String(), "Docker is not installed on this host") {
		t.Fatalf("start = %s", started.Body.String())
	}
}

// A target the daemon has no worker binary for is refused at admission with the
// reason, before anything is launched (RVE-2); a target it does have one for is
// admitted.
// Hard-won: a95e5e66: launch admission accepted targets that could not supply a worker.
func TestNamingATargetWithNoWorkerBinaryIsRefusedWithTheReason(t *testing.T) {
	snapshot := sampleSnapshot()
	server := newTestServer(t, snapshot)
	server.options.SetSubagentBackend(&FakeBackend{})
	server.options.SetWorkerSourceCheck(func(target, _ string) error {
		if target != "podman" {
			return nil
		}
		return core.RefusalUnusable("podman requires a worker for aarch64 (Darwin). Set MJ_WORKER_DIR.").Final()
	})
	app := serve(server.options)
	response := startRequest(app, `{"profile_id":"codex-1","target_id":"podman","bundle_id":"hel"}`)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	body := jsonBody(t, response)
	if body["error"] != "podman requires a worker for aarch64 (Darwin). Set MJ_WORKER_DIR." || body["final"] != true {
		t.Fatalf("refusal = %v", body)
	}
	if _, ok, _ := server.actions.TryRecv(); ok {
		t.Fatal("nothing was launched")
	}
}

type recoveringDockerInfo struct {
	core.ProcessExecutor
	probes int
	t      *testing.T
}

func (f *recoveringDockerInfo) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if cmd.Program != "docker" || len(cmd.Args) == 0 || cmd.Args[0] != "info" {
		f.t.Errorf("unexpected platform probe: %s %v", cmd.Program, cmd.Args)
	}
	f.probes++
	if f.probes > 1 {
		return core.CommandOutput{Stdout: []byte("amd64\n")}, nil
	}
	return core.CommandOutput{Status: 1, Stderr: []byte("cannot connect to /private/engine.sock")}, nil
}

func TestNewProjectImagePlatformFailureIsLocalizedBeforeDispatch(t *testing.T) {
	config, state := sampleConfigState()
	config.Targets["desktop"] = core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{Image: "default:latest"}}
	config.Images.Bundles = map[string]map[string]string{"hel": {"linux/amd64": "custom:new"}}
	worker := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(worker, workerstaging.StampedWorker([]byte("worker")), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", worker)
	engine := &recoveringDockerInfo{t: t}
	c := controller.Controller{Config: config}
	server := newTestServer(t, ViewerSnapshotFromConfigState(&config, &state, 1))
	server.options.SetSubagentBackend(&FakeBackend{})
	server.options.SetWorkerSourceCheck(func(target, bundle string) error {
		return c.CheckLaunchWorkerSource(target, bundle, engine)
	})
	headers := map[string]string{"Authorization": apiBearer["Authorization"], "Content-Type": "application/json", "Accept-Language": "fr"}
	app := serve(server.options)
	const body = `{"profile_id":"codex-1","target_id":"desktop","bundle_id":"hel"}`
	response := request(app, http.MethodPost, "/api/v1/sessions", headers, body)
	message, _ := jsonBody(t, response)["error"].(string)
	if response.Code != http.StatusConflict ||
		!strings.Contains(message, "architecture de l'image pour Docker") || !strings.Contains(message, "démarrez") ||
		strings.Contains(response.Body.String(), "engine.sock") {
		t.Fatalf("New = %d %s", response.Code, response.Body)
	}
	if _, ok, _ := server.actions.TryRecv(); ok {
		t.Fatal("New dispatched despite the failed image platform probe")
	}

	// After Docker starts, the worker check must reuse the project image probe.
	started, action := startSessionAwaitingAction(t, app, server, body)
	action.Reply.Send(acceptedSession("session-2"))
	if got := started.Await(t); got.Code != http.StatusCreated || engine.probes != 2 {
		t.Fatalf("retry = %d %s, got %d probes, want one per request", got.Code, got.Body, engine.probes)
	}
}

func TestWorkerSourceFailureKeepsPrivatePathsOutOfNewButMoveReachesDaemon(t *testing.T) {
	snapshot := sampleSnapshot()
	firstSession(&snapshot).Capabilities.MoveSession = true
	server := newTestServer(t, snapshot)
	server.options.SetSubagentBackend(&FakeBackend{})
	server.options.SetWorkerSourceCheck(func(target, bundle string) error {
		if target != "podman" || bundle != "hel" {
			t.Errorf("worker check got target=%q bundle=%q", target, bundle)
		}
		return &os.PathError{Op: "open", Path: "/private/worker-cache", Err: os.ErrPermission}
	})
	app := serve(server.options)
	response := startRequest(app, `{"profile_id":"codex-1","target_id":"podman","bundle_id":"hel"}`)
	if response.Code != http.StatusInternalServerError || jsonBody(t, response)["error"] != "the controller could not start this action" || strings.Contains(response.Body.String(), "worker-cache") {
		t.Fatalf("new response = %d %s", response.Code, response.Body)
	}

	done := startViewerRequest(app, http.MethodPost, "/api/v1/actions", map[string]string{"Cookie": loginCookie(t, app), "Content-Type": "application/json"}, confirmedMoveBody)
	moveRequest := receiveAction(t, server.actions)
	move, ok := moveRequest.Action.(ControllerActionMove)
	if !ok || move.Request.Preparation.Selection.TargetTemplateID == nil || *move.Request.Preparation.Selection.TargetTemplateID != "podman" {
		t.Fatalf("action = %#v, want Move to current target podman", moveRequest.Action)
	}
	moveRequest.Reply.Send(AcceptedOutcome())
	if result := awaitResponse(t, done); result.Code != http.StatusAccepted {
		t.Fatalf("move response = %d %s, want daemon acceptance", result.Code, result.Body)
	}
}

// A failed launch's Resume that names another target is the daemon's to
// refuse, and the daemon decides before anything contacts a host (#3400): the
// web action must not ask the requested host for its worker first.
func TestARetryNamingAnotherTargetReachesTheDaemonBeforeAnyHostIsAsked(t *testing.T) {
	probed := make(chan string, 1)
	app, server := apiAppWithWorkerCheck(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		config, state := sampleConfigState()
		config.Targets["builder"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "builder.test"}, WorkspacePrefix: "workspaces"}
		record := state.Sessions.GetMut("session-1")
		record.State = core.SessionStateError
		record.NativeSessionID = nil
		record.LastError = ptr("worker bootstrap failed")
		*snapshot = ViewerSnapshotFromConfigState(&config, &state, 1)
		if !firstSession(snapshot).FailedLaunchRetry {
			t.Fatal("the failed launch is not retryable")
		}
	}, "", func(target, _ string) error {
		probed <- target
		return core.RefusalUnusable("the requested host has no worker")
	})
	headers := map[string]string{"Content-Type": "application/json"}
	for name, value := range apiBearer {
		headers[name] = value
	}
	done := startViewerRequest(app, http.MethodPost, "/api/v1/sessions/session-1/resume", headers, `{"target_id":"builder"}`)

	action := receiveAction(t, server.actions)
	resume, ok := action.Action.(ControllerActionResume)
	if !ok || resume.TargetID != "builder" {
		t.Fatalf("action = %#v, want a resume on builder", action.Action)
	}
	refusal, _ := core.RefusalOf(core.RefusalPreconditionf("Retry launch uses the session's stored launch request. Retry without changing its settings.").Final())
	action.Reply.Send(ActionOutcomeRefused{Refusal: refusal})
	response := promptResponseWithin(t, done, 5*time.Second, "the refused retry did not answer")
	if response.Code != http.StatusConflict || jsonBody(t, response)["error"] != refusal.Message() {
		t.Fatalf("response = %d %s, want the daemon's 409", response.Code, response.Body)
	}
	select {
	case target := <-probed:
		t.Fatalf("the web action asked %s for its worker before the daemon decided", target)
	default:
	}
}

func TestOptionsReportTheSavedDefaultAndPublishOnlyItsTwoIdentifiers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.json")
	bundle := "hel"
	directory := "/private/project"
	if err := core.GoPreferencesSaveRecipe(path, directory, core.GoRecipe{
		ProfileID:        "codex-1",
		TargetID:         "podman",
		BundleID:         &bundle,
		ProjectDirectory: &directory,
	}, true); err != nil {
		t.Fatal(err)
	}

	snapshot := sampleSnapshot()
	server := newTestServer(t, snapshot)
	server.options.SetSubagentBackend(&FakeBackend{})
	server.options.SetPreferencesPath(path)
	app := serve(server.options)
	response := getWith(app, "/api/v1/options", apiBearer)
	body := mustParse(t, response.Body.String())

	saved := valueMember(body, "default")
	if valueMember(saved, "profile_id") != "codex-1" || valueMember(saved, "target_id") != "podman" {
		t.Fatalf("default = %v", saved)
	}
	// A saved recipe also carries a bundle and a project directory. Those are
	// per-project choices and must not travel as part of the default.
	if got := len(saved.(jsonvalue.Object)); got != 2 {
		t.Fatalf("default has %d members, want 2", got)
	}
	if strings.Contains(response.Body.String(), "/private/project") {
		t.Fatal("the saved project directory was published")
	}
}

// A disabled profile is not in the served list, but `with_disabled` still
// discovers it: the read answers what the harness advertises.
func TestProfileConfigWithDisabledDiscoversProfilesTheSnapshotOmits(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	const path = "/api/v1/profiles/retired/config"
	refused := getWith(app, path, apiBearer)
	if refused.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", refused.Code)
	}
	answered := getWith(app, path+"?with_disabled=true", apiBearer)
	if answered.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", answered.Code, answered.Body.String())
	}
	if got := valueMember(mustParse(t, answered.Body.String()), "model"); got != "kimi-code/k3" {
		t.Fatalf("model = %v, want kimi-code/k3", got)
	}
}

// A discovery failure the person can fix keeps its refusal status and reason;
// any other discovery failure is the harness being unavailable.
// Hard-won: #1801: every discovery failure, refusals included, was answered 503.
func TestProfileDiscoveryRefusalsKeepTheirStatusAndOtherFailuresAreUnavailable(t *testing.T) {
	refusal := func() error {
		return core.RefusalPrecondition(
			"profile \"dsh\": DSH profile patch /home/a/cordis.patch.yml is not valid YAML at line 2, column 8",
		)
	}
	internal := func() error { return errors.New("ACP bridge exited with exit status: 3") }
	for _, tc := range []struct {
		failure  func() error
		status   int
		expected string
	}{
		{refusal, http.StatusConflict, "is not valid YAML at line 2"},
		{internal, http.StatusServiceUnavailable, "profile discovery failed: ACP bridge exited"},
	} {
		backend := &FakeBackend{profileDiscoveryFailure: tc.failure}
		app, server := apiApp(t, backend, nil)
		config := getWith(app, "/api/v1/profiles/codex-1/config?with_disabled=true", apiBearer)
		if config.Code != tc.status {
			t.Fatalf("status = %d, want %d: %s", config.Code, tc.status, config.Body.String())
		}
		body, _ := jsonBody(t, config)["error"].(string)
		if !strings.Contains(body, tc.expected) {
			t.Fatal(body)
		}
		wantCount := 0
		if tc.status == http.StatusServiceUnavailable {
			wantCount = 1
		}
		if got := strings.Count(body, "profile discovery failed"); got != wantCount {
			t.Fatalf("%d x discovery prefix in %s", got, body)
		}

		start := startRequest(app, startBody(`,"model":"luna","effort":"high"`))
		if start.Code != tc.status {
			t.Fatalf("start status = %d, want %d", start.Code, tc.status)
		}
		body, _ = jsonBody(t, start)["error"].(string)
		if !strings.Contains(body, tc.expected) {
			t.Fatal(body)
		}
		if !noAction(server.actions) {
			t.Fatal("nothing was launched")
		}
	}
}

func TestProfileDiscoveryAuthFailureIsLocalizedFreshAndCached(t *testing.T) {
	const key = "sk-Q7x"
	var probes atomic.Int64
	catalog := profilecatalog.BuildProfileCatalog(t.Context(), func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			probes.Add(1)
			return core.ProfileConfig{}, errors.New("401 Unauthorized: Incorrect API key provided: " + key)
		}
	}, nil)
	// A disabled profile waits for the first request to start discovery.
	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	profile.Enabled = false
	config.Profiles = map[string]core.HarnessProfile{"retired": profile}
	catalog.Sync(&config)
	app, _ := apiApp(t, &FakeBackend{profileDiscoveryFailure: func() error {
		_, err := catalog.UnrestrictedCapabilities(t.Context(), "retired")
		return err
	}}, nil)
	for _, tc := range []struct{ language, reason string }{
		{"fr", "échec de l’authentification du profil"},
		{"es", "falló la autenticación del perfil"},
	} {
		headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": tc.language}
		response := getWith(app, "/api/v1/profiles/retired/config?with_disabled=true", headers)
		body, _ := jsonBody(t, response)["error"].(string)
		if response.Code != http.StatusServiceUnavailable || !strings.Contains(body, tc.reason) || strings.Contains(response.Body.String(), key) {
			t.Errorf("%s: HTTP %d: %s", tc.language, response.Code, response.Body.String())
		}
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("got %d probes, want one shared by both requests", got)
	}
}

func TestRefusedProfileLoginErrorsAreAuthenticatedAndProjectedIntoSessions(t *testing.T) {
	failure := wiretypes.RefusedLoginMessage("claude")
	app, _ := apiApp(t, &FakeBackend{loginErrors: map[string]l10n.Message{
		"claude": wiretypes.RefusedLoginWords("claude"),
		"codex":  wiretypes.ExpiredLoginWords("codex", 2),
	}}, func(snapshot *ViewerSnapshot) {
		ids := slices.Collect(snapshot.Sessions.Rows.Keys())
		for _, id := range ids {
			snapshot.Sessions.Rows.GetMut(id).ProfileID = "claude"
		}
	})
	const loginErrors = "/api/v1/profiles/login-errors"
	if denied := getWith(app, loginErrors, nil); denied.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", denied.Code)
	}
	for _, path := range []string{loginErrors, "/api/v1/sessions", "/api/v1/sessions/session-1"} {
		response := getWith(app, path, apiBearer)
		if response.Code != http.StatusOK {
			t.Fatalf("%s = %d", path, response.Code)
		}
		value := mustParse(t, response.Body.String())
		switch {
		case strings.HasSuffix(path, "login-errors"):
			if valueMember(value, "claude") != failure {
				t.Fatalf("%s = %v", path, value)
			}
			// Sessions waiting on the expired login are counted, in the
			// language of the request.
			const waiting = "login expired; 2 sessions are waiting for it; run `mj login --profile codex`"
			if valueMember(value, "codex") != waiting {
				t.Fatalf("%s = %v", path, value)
			}
			french := mustParse(t, getWith(app, path, map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": "fr"}).Body.String())
			if got, _ := valueMember(french, "codex").(string); got != "connexion expirée ; 2 sessions l'attendent ; exécutez `mj login --profile codex`" {
				t.Fatalf("%s in French = %q", path, got)
			}
		default:
			if sessions, ok := valueMember(value, "sessions").([]any); ok {
				if len(sessions) == 0 {
					t.Fatalf("%s lists no sessions", path)
				}
				for _, session := range sessions {
					if valueMember(session, "profile_login_error") != failure {
						t.Fatalf("%s: %v", path, session)
					}
				}
			} else if valueMember(value, "profile_login_error") != failure {
				t.Fatalf("%s = %v", path, value)
			}
		}
	}
}

// A directory's project can override the target's missing custom worker with a release.
func TestWorkerCheckWaitsForDirectoryBundle(t *testing.T) {
	server := newTestServer(t, sampleSnapshot())
	const missing = "missing custom worker"
	server.options.SetWorkerSourceCheck(func(string, string) error { return core.RefusalUnusable(missing) })
	state := newServerState(server.options)
	dir := t.TempDir()
	for name, action := range map[string]ControllerActionNew{
		"unbound": {TargetID: "podman", DirectoryLaunch: true, ProjectDirectory: &dir},
		"saved":   {TargetID: "podman", BundleID: "hel"},
		"bare":    {TargetID: "raw", ProjectDirectory: &dir},
	} {
		t.Run(name, func(t *testing.T) {
			action.ProfileID = "codex-1"
			launch, err := state.sessionLaunch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = launch.validate(t.Context(), action)
			if name == "unbound" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), missing) {
				t.Fatalf("expected missing worker refusal, got %v", err)
			}
		})
	}
}
