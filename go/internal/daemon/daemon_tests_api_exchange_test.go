// Port of mj-daemon/src/daemon/tests.rs, lines 17526 to 17938 (dmn-t): the
// authenticated control-boundary exchange golden, its `remove_host_docker`
// helper, and the superseded machine completion that must reap its SSH proxy.

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Exercise the real authenticated control boundary: these directories exist
// only in the server fixture, never in client-side interpretation.
//
// Hard-won: #1514: one archive metadata error discarded readable sizes in the batch.
func TestDaemonAPIExchange(t *testing.T) {
	const child = "MJ_TEST_DAEMON_API_EXCHANGE"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		// Keep probes isolated, but give macOS version detection a stable answer.
		// Apple container discovery is intentionally specific to the host OS.
		bin := filepath.Join(directory, "bin")
		if err := os.MkdirAll(bin, 0o777); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			core.InstallScriptOnlyFake(bin, "sw_vers", "#!/bin/sh\nprintf '25.0\\n'\n")
		}
		isolated := targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "machine-exchange").
			Env("PATH", bin).
			Env("HOME", filepath.Join(directory, "home")).
			Env("USERPROFILE", filepath.Join(directory, "home")).
			IsolatedStore(directory)
		for _, kind := range core.HarnessKindAll {
			isolated = isolated.Env(kind.HomeEnv(), filepath.Join(directory, "absent-home"))
			if key, ok := kind.APIKeyVariable(); ok {
				isolated = isolated.Env(key, "")
			}
		}
		runIsolatedChild(t, isolated)
		return
	}

	root := t.TempDir()
	serverRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(serverRoot, "server-only-project")
	if err := os.Mkdir(project, 0o777); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(serverRoot, "daemon-only.tar")
	if err := os.WriteFile(archive, []byte("daemon archive bytes"), 0o666); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	agent := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(serverRoot, "profile"))
	if err := json.Unmarshal([]byte(`{"DAEMON_TEST_KEY": {"from_secret": "missing-test-key"}}`), &agent.Environment); err != nil {
		t.Fatal(err)
	}
	config.Profiles["agent"] = agent
	readyHome := filepath.Join(serverRoot, "ready-profile")
	if err := os.Mkdir(readyHome, 0o777); err != nil {
		t.Fatal(err)
	}
	ready := core.NewHarnessProfile(core.HarnessKindCodex, readyHome)
	if err := json.Unmarshal([]byte(`{"DAEMON_TEST_KEY": {"from_secret": "daemon-only-key"}}`), &ready.Environment); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(core.CurrentConfigLayout().Root(), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core.CurrentConfigLayout().Root(), "secrets.toml"),
		[]byte(`daemon-only-key = "daemon-secret-value"`), 0o666); err != nil {
		t.Fatal(err)
	}
	config.Profiles["ready"] = ready
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: core.NewStateState()})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unsupportedMachine := core.MachineAwsEc2{
		Region:         "test-region",
		LaunchTemplate: "test-template",
		SSHUser:        "test",
		AddressSource:  core.AwsAddressSourcePublicDNS,
		SSHArgs:        []string{},
	}
	clientRoot := t.TempDir()
	clientConfigPath := filepath.Join(clientRoot, "config", "config.toml")
	if err := os.MkdirAll(filepath.Dir(clientConfigPath), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(clientRoot, "data"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clientConfigPath, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	clientConfig, err := core.ConfigLoadFrom(clientConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(clientConfig.Profiles) != 0 {
		t.Fatalf("the client's configuration holds profiles: %v", clientConfig.Profiles)
	}
	api := startTestDashboardHTTPAPIOn(t, state, listener)
	// request is `serde_json::to_value(request).unwrap()`.
	request := func(body any) any {
		encoded, err := core.SerdeJSON(body)
		if err != nil {
			t.Fatal(err)
		}
		value, err := jsonvalue.Parse(encoded)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	type action struct {
		path string
		body any
	}
	actions := []action{
		{"/api/v1/machines/build-cache/preview", request(client.PreviewBuildCacheRequest{Machine: unsupportedMachine})},
		{"/api/v1/machines/build-cache/install", request(client.InstallMbxRequest{Machine: unsupportedMachine})},
		{"/api/v1/archives/sizes", request(client.CheckpointArchiveSizesRequest{Paths: map[string]string{
			"archived":   archive,
			"unreadable": archive + "/invalid\x00archive",
			"missing":    filepath.Join(serverRoot, "missing.tar"),
		}})},
		{"/api/v1/machines/targets/test", request(client.TestTargetRequest{TargetID: "missing"})},
		{"/api/v1/profiles/login-statuses", nil},
		{"/api/v1/terminal/availability/check", nil},
		{"/api/v1/setup/discover", request(client.DiscoverSetupRequest{
			Scope:    client.DetectScopeProfiles,
			Machines: []wiretypes.DaemonPair[core.MachineID, core.Machine]{},
		})},
		{"/api/v1/setup/discover", request(client.DiscoverSetupRequest{
			Scope:    client.DetectScopeRuntimes,
			Machines: []wiretypes.DaemonPair[core.MachineID, core.Machine]{},
		})},
		{"/api/v1/projects/directories/check", request(client.CheckProjectDirectoriesRequest{
			Paths: []string{project, filepath.Join(serverRoot, "absent")},
		})},
		{"/api/v1/setup/path/resolve", request(client.ResolveSetupPathRequest{
			Machine: core.MachineLocal{},
			Source:  project,
		})},
		{"/api/v1/mounts/source/validate", request(client.ValidateMountSourceRequest{
			TargetID: "missing",
			Source:   project,
		})},
		{"/api/v1/mounts/session/validate", request(client.ValidateSessionMountsRequest{
			TargetID: "missing",
			Mounts: []core.AdditionalMount{{
				Source:      project,
				Destination: "/project",
				Access:      core.MountAccessRo,
			}},
		})},
		{"/api/v1/machines/container-path/resolve", request(client.ResolveContainerPathRequest{
			TargetID: "local",
			Source:   project,
		})},
		{"/api/v1/projects/directory/validate", request(client.ValidateProjectDirectoryRequest{
			TargetID:  "local",
			Directory: project,
		})},
		{"/api/v1/machines/container-path/resolve", request(client.ResolveContainerPathRequest{
			TargetID: "missing",
			Source:   project,
		})},
		{"/api/v1/terminal/spinner-style", request(client.SaveSpinnerStyleRequest{Style: core.SpinnerStyleWave})},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	exchange := []any{}
	for _, action := range actions {
		var raw json.RawMessage
		var err error
		if action.body != nil {
			raw, err = client.HttpPostJSON[json.RawMessage](ctx, api.HTTP, action.path, action.body)
		} else {
			raw, err = client.HttpPostEmpty[json.RawMessage](ctx, api.HTTP, action.path)
		}
		var reply jsonvalue.Object
		if err != nil {
			var failure *client.HttpApiError
			if !errors.As(err, &failure) {
				t.Fatalf("%s: the daemon's answer is not an API error: %v", action.path, err)
			}
			reply = jsonvalue.Object{{Key: "Err", Value: failure.Message}}
		} else {
			value, err := jsonvalue.Parse(raw)
			if err != nil {
				t.Fatalf("%s: the reply is not JSON: %v", action.path, err)
			}
			reply = jsonvalue.Object{{Key: "Ok", Value: value}}
		}
		// Embedded NUL is invalid on every host; only OS diagnostic wording varies.
		if strings.HasSuffix(action.path, "/sizes") {
			sizes, isObject := reply[0].Value.(jsonvalue.Object)
			if reply[0].Key != "Ok" || !isObject {
				t.Fatalf("the archive sizes reply is not Ok: %v", reply)
			}
			unreadable, found := sizes.Get("unreadable")
			unreadableObject, isObject := unreadable.(jsonvalue.Object)
			if !found || !isObject {
				t.Fatalf("the archive sizes reply has no unreadable entry: %v", sizes)
			}
			message, found := unreadableObject.Get("Err")
			text, isText := message.(string)
			if !found || !isText || !strings.HasPrefix(text, "read ") {
				t.Fatalf("the unreadable archive's error = %v, want one starting with \"read \"", message)
			}
			unreadableObject.Set("Err", "<archive metadata error>")
		}
		exchange = append(exchange, jsonvalue.Object{
			{Key: "path", Value: action.path},
			{Key: "request", Value: action.body},
			{Key: "reply", Value: reply},
		})
	}
	api.Stop(t)
	// Windows resolves a bare `docker` through its system directories before
	// PATH, so this fixture cannot hide a Docker the host installed. Leave the
	// host's Docker out there; Linux and macOS keep its isolated answer.
	if runtime.GOOS == "windows" {
		for _, entry := range exchange {
			removeHostDocker(&entry)
		}
	}
	compact, err := jsonvalue.Marshal(exchange)
	if err != nil {
		t.Fatal(err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		t.Fatal(err)
	}
	// Normalize JSON's escaped Windows separators before replacing roots.
	slashed := func(path string) string { return strings.ReplaceAll(path, `\`, "/") }
	rendered := strings.ReplaceAll(pretty.String(), `\\`, "/")
	rendered = strings.ReplaceAll(rendered, slashed(core.CurrentConfigLayout().Root()), "<daemon-config>")
	rendered = strings.ReplaceAll(rendered, slashed(serverRoot), "<server>")
	rendered = strings.ReplaceAll(rendered, slashed(filepath.Dir(serverRoot)), "<server-parent>")
	// Windows has its own runtime answers: no local bare target, and Podman
	// only through WSL2.
	if runtime.GOOS == "windows" {
		core.AssertGolden(t, "testdata", "daemon-api-exchange-windows", rendered)
	} else {
		core.AssertPlatformGolden(t, "testdata", "daemon-api-exchange", rendered)
	}
}

// removeHostDocker is `remove_host_docker`: it drops Docker discovery results
// that depend on this test host.
func removeHostDocker(value *any) {
	switch node := (*value).(type) {
	case jsonvalue.Object:
		for index := range node {
			switch node[index].Key {
			case "rejected_runtimes":
				if rejected, isArray := node[index].Value.([]any); isArray {
					kept := rejected[:0:0]
					for _, entry := range rejected {
						if kind, _ := runtimeKind(entry); kind != "docker" {
							kept = append(kept, entry)
						}
					}
					node[index].Value = kept
				}
			case "targets":
				if members, isObject := node[index].Value.(jsonvalue.Object); isObject {
					kept := members[:0:0]
					for _, target := range members {
						if kind, _ := runtimeKind(target.Value); kind != "local-docker" {
							kept = append(kept, target)
						}
					}
					node[index].Value = kept
				}
			}
		}
		for index := range node {
			removeHostDocker(&node[index].Value)
		}
	case []any:
		for index := range node {
			removeHostDocker(&node[index])
		}
	}
}

// runtimeKind is `value["kind"]` for a JSON value that may hold no such
// member, which serde_json reads as null: a string kind, and whether the
// member is one.
func runtimeKind(value any) (string, bool) {
	object, isObject := value.(jsonvalue.Object)
	if !isObject {
		return "", false
	}
	member, found := object.Get("kind")
	kind, isString := member.(string)
	return kind, found && isString
}

// Real OpenSSH is held in a proxy command. Closing a superseded completion
// must reap that command even after it emits more than a pipe buffer.
func TestSupersededMachineCompletionClosesConnectionAndReapsSSH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	if !startupPromptTestStore(t) {
		return
	}
	root := t.TempDir()
	started := filepath.Join(root, "started")
	script := filepath.Join(root, "proxy.sh")
	if err := os.WriteFile(script, []byte(
		"head -c 131072 /dev/zero >&2\nprintf '%s' $$ > "+core.PosixQuote(started)+"\nexec /bin/sleep 600\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	api := startTestHTTPAPI(t, testRuntimeState(t))
	machine := core.MachineSsh{
		SSH: core.SshConnection{
			Host: "machine-cancellation.invalid",
			ExtraArgs: []string{
				"-o",
				"ProxyCommand=sh " + core.PosixQuote(script),
				"-o",
				"ControlMaster=no",
				"-o",
				"ControlPath=none",
			},
		},
		WorkspacePrefix: "work",
	}
	requestCtx, abort := context.WithCancel(t.Context())
	defer abort()
	requestEnded := make(chan error, 1)
	go func() {
		_, err := api.HTTP.ResolveSetupPath(requestCtx, machine, "~/projects")
		requestEnded <- err
	}()
	startedPID, startedErr := func() (uint32, error) {
		deadline := time.After(30 * time.Second)
		for {
			if text, err := os.ReadFile(started); err == nil {
				if pid, err := strconv.ParseUint(string(text), 10, 32); err == nil {
					return uint32(pid), nil
				}
			}
			select {
			case <-deadline:
				return 0, errors.New("OpenSSH proxy never started")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	abort()
	select {
	case err := <-requestEnded:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the aborted request ended with %v, want a cancellation", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the aborted request did not end")
	}
	if startedErr != nil {
		t.Fatal(startedErr)
	}
	reaped := func() error {
		deadline := time.After(30 * time.Second)
		for client.ProcessIsAlive(startedPID) {
			select {
			case <-deadline:
				return errors.New("superseded completion left its SSH proxy alive")
			case <-time.After(10 * time.Millisecond):
			}
		}
		return nil
	}()
	api.Stop(t)
	if reaped != nil {
		t.Fatal(reaped)
	}
}
