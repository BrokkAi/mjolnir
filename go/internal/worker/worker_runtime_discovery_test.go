// Port of the tests in mj-worker/src/worker_runtime/discovery.rs.
//
// Unix only: a Windows worker does not discover profiles. Its
// DiscoverProfileConfig refuses (worker_runtime_windows.go), and the
// controller probes a profile through a Unix worker (#1232); discovery also
// runs the managed Node.js and harness installs, which Windows lacks (#1792).

//go:build unix

package worker

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func TestDiscoveryFreezesNodeAndProviderInNeutralCwd(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(bin, "dsh-acp")
	provider := filepath.Join(bin, "provider")
	for _, path := range []string{entry, provider} {
		if err := os.WriteFile(path, []byte("#!/usr/bin/env node\n"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	core.InstallFakeCommand(bin, "node", "#!/bin/sh\n[ \"$PWD\" = / ] || exit 1\necho /opt/node/bin/node\n")
	environment := map[string]string{"PATH": bin, "CODEX_PATH": provider}
	sessionEnvironment := maps.Clone(environment)
	prepared := PreparedHarnessLaunch{
		harness:             core.HarnessKindCodex,
		usesBridgeProviders: true,
		managedNode:         &harnessinstall.ManagedNodeRuntime{Node: "/opt/node/bin/node"},
		Spec: AcpSupervisorSpec{
			Command:             entry,
			Args:                []string{},
			Environment:         maps.Clone(environment),
			ExcludedEnvironment: []string{},
			Cwd:                 root,
		},
		environment: environment,
	}
	setup, err := freezeDiscoveryEntrypoints(context.Background(), &prepared, sessionEnvironment)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(setup)
	if prepared.Spec.Command != "/opt/node/bin/node" {
		t.Fatal(prepared.Spec.Command)
	}
	if !slices.Equal(prepared.Spec.Args, []string{entry}) {
		t.Fatal(prepared.Spec.Args)
	}
	frozenProvider, ok := prepared.Spec.Environment["CODEX_PATH"]
	if !ok {
		t.Fatal("no CODEX_PATH")
	}
	if session, ok := sessionEnvironment["CODEX_PATH"]; !ok || session != frozenProvider {
		t.Fatalf("%q, want %q", session, frozenProvider)
	}
	if !core.PathStartsWith(frozenProvider, setup) {
		t.Fatalf("%s is not inside %s", frozenProvider, setup)
	}
	launcher, err := os.ReadFile(frozenProvider)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(launcher), "/opt/node/bin/node") {
		t.Fatal(string(launcher))
	}
}

func TestDiscoveryCleanupErrorsDoNotReplaceResults(t *testing.T) {
	config := discovered(core.HarnessKindKimi, nil, nil)
	if _, err := preserveDiscovery(
		discoveryOutcome{kind: discoveryReady, config: config},
		cleanupResult{err: errors.New("cleanup failure")},
	); err != nil {
		t.Fatal(err)
	}
	_, err := preserveDiscovery(
		discoveryOutcome{kind: discoveryFailed, err: errors.New("original discovery failure")},
		cleanupResult{err: errors.New("cleanup failure")},
	)
	if err == nil || err.Error() != "original discovery failure" {
		t.Fatalf("err = %v", err)
	}
}

// Hard-won: #1801: discovery replaced the bridge's startup error with
// "discovery harness stopped before reporting choices".
func TestDiscoveryReportsBridgeStartupCauseWithoutRawStderr(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "harness.py")
	if err := os.WriteFile(script, []byte("import sys\nsys.stderr.write('token sk-secret-diagnostic\\n')\nsys.stderr.flush()\nsys.exit(3)\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	launch := discoveryLaunchSpec(core.HarnessKindKimi, core.ExecutionPolicyConfiguredApprovals,
		"python3", []string{script}, map[string]string{}, root)
	_, err := discoveryProbe(context.Background(), launch, nil)
	if err == nil {
		t.Fatal("discovery of a bridge that exits at startup succeeded")
	}
	text := err.Error()
	if strings.Contains(text, "stopped before reporting choices") {
		t.Fatal(text)
	}
	if strings.Contains(text, "ACP runtime failed:") {
		t.Fatal(text)
	}
	// Raw bridge stderr is for the log, never the returned error.
	if strings.Contains(text, "ACP bridge stderr") {
		t.Fatal(text)
	}
	if strings.Contains(text, "sk-secret-diagnostic") {
		t.Fatal(text)
	}
	// The runtime may observe the exit itself or see the stream end first;
	// both reports carry the exit status and must name the bridge.
	if !strings.Contains(text, "ACP bridge exited") || !strings.Contains(text, "exit status: 3") {
		t.Fatal(text)
	}
}

const discoveryTestHarness = `
import json, sys, os, time
model = 'default'
def options():
    return [
      {'id':'model_id','name':'Model','category':'model','type':'select', 'currentValue':model,
       'options':[{'value':'default','name':'chosen'},{'value':'chosen','name':'Chosen Model'}]},
      {'id':'thinking','name':'Thinking','category':'thought_level','type':'select',
       'currentValue':'high' if model == 'chosen' else 'low',
       'options':[{'value':x,'name':x} for x in (['high','max'] if model == 'chosen' else ['low'])]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    assert method != 'session/prompt', 'discovery must never spend a turn'
    if ident is None: continue
    if method == 'initialize': result = {'protocolVersion':1}
    elif method == 'session/new': result = {'sessionId':'probe','configOptions':options()}
    elif method == 'session/close' and os.environ.get('HANG_CLOSE'):
        for i in range(300):
            print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'probe','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'x'*1024}}}}), flush=True)
        time.sleep(60)
        continue
    elif method == 'session/set_config_option':
        if os.environ.get('FAIL_CONFIG'):
            print(json.dumps({'jsonrpc':'2.0','id':ident,'error':{'code':-32603,'message':'original model failure'}}), flush=True)
            continue
        assert request['params']['configId'] == 'model_id'
        model = request['params']['value']
        result = {'configOptions':options()}
    else: result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
`

func TestDiscoveryReadsModelSpecificEffortsWithoutSendingAPrompt(t *testing.T) {
	root := t.TempDir()
	script := filepath.Join(root, "harness.py")
	if err := os.WriteFile(script, []byte(discoveryTestHarness), 0o666); err != nil {
		t.Fatal(err)
	}
	launch := discoveryLaunchSpec(core.HarnessKindKimi, core.ExecutionPolicyConfiguredApprovals,
		"python3", []string{script}, map[string]string{}, root)
	ctx := context.Background()
	defaults, err := discoveryProbe(ctx, launch.Clone(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Model == nil || *defaults.Model != "default" {
		t.Fatalf("model = %v", defaults.Model)
	}
	if defaults.Efforts[0].Value != "low" {
		t.Fatalf("efforts = %v", defaults.Efforts)
	}
	chosenModel := "chosen"
	chosen, err := discoveryProbe(ctx, launch.Clone(), &chosenModel)
	if err != nil {
		t.Fatal(err)
	}
	if chosen.Model == nil || *chosen.Model != "chosen" {
		t.Fatalf("model = %v", chosen.Model)
	}
	var efforts []string
	for _, choice := range chosen.Efforts {
		efforts = append(efforts, choice.Value)
	}
	if !slices.Equal(efforts, []string{"high", "max"}) {
		t.Fatalf("efforts = %q", efforts)
	}
	// A display name resolves as sub-agent spawning resolves it.
	fresh := launch.Clone()
	fresh.AcceptedConfig = NewShared(core.AcceptedSessionConfig{})
	namedModel := "chosen model"
	named, err := discoveryProbe(ctx, fresh, &namedModel)
	if err != nil {
		t.Fatal(err)
	}
	if named.Model == nil || *named.Model != "chosen" {
		t.Fatalf("model = %v", named.Model)
	}
	if !reflect.DeepEqual(named.Efforts, chosen.Efforts) {
		t.Fatalf("efforts = %v, want %v", named.Efforts, chosen.Efforts)
	}
	hanging := launch.Clone()
	hanging.AcceptedConfig = NewShared(core.AcceptedSessionConfig{})
	hanging.Environment["HANG_CLOSE"] = "1"
	result, err := discoveryWithin(t, 12*time.Second, func() (core.ProfileConfig, error) {
		return probeWithCloseTimeout(ctx, hanging.Clone(), nil, 200*time.Millisecond)
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Model == nil || *result.Model != "default" {
		t.Fatalf("model = %v", result.Model)
	}
	hanging.Environment["FAIL_CONFIG"] = "1"
	_, err = discoveryWithin(t, 12*time.Second, func() (core.ProfileConfig, error) {
		return probeWithCloseTimeout(ctx, hanging, &chosenModel, 200*time.Millisecond)
	})
	if err == nil || !strings.Contains(err.Error(), "original model failure") {
		t.Fatalf("err = %v", err)
	}
}

// discoveryWithin is Rust's `tokio::time::timeout(limit, future)
// .await.unwrap()`: the call's result, failing the test when it takes
// longer than limit.
func discoveryWithin[T any](t *testing.T, limit time.Duration, call func() (T, error)) (T, error) {
	t.Helper()
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := call()
		done <- outcome{value, err}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-time.After(limit):
		t.Fatalf("timed out after %v", limit)
		panic("unreachable")
	}
}
