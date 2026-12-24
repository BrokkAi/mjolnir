// Port of mj-worker/src/acp/session_config_tests.rs: its #[cfg(unix)]
// tests.

//go:build unix || windows

package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// Codex reads its model out of the bridge environment at startup, so the
// pin has to carry the value this session holds at *this* launch. A session
// that accepts its model after the worker started -- which every session
// created with an explicit model does -- resumed every later bridge on the
// profile default while the supervisor spec was written once and never
// updated.
//
// Hard-won: 21f785d: A resumed Codex session reverted an accepted model to the profile default.
func TestACodexBridgeRestartStartsOnAModelAcceptedAfterTheWorkerDid(t *testing.T) {
	root := t.TempDir()
	specPath := filepath.Join(root, "acp-supervisor.json")
	launches := filepath.Join(root, "launched-on.txt")
	script := sessionConfigScript(t, root, "codex_like.py", `
import json, os, sys
spec = json.load(open(sys.argv[1]))
pinned = spec['environment'].get('CODEX_CONFIG')
with open(sys.argv[2], 'a', newline='\n') as log:
    log.write((json.loads(pinned)['model'] if pinned else 'unpinned') + '\n')
model = 'default'
def options():
    return [{'id':'model','name':'Model','category':'model','type':'select',
             'currentValue':model,
             'options':[{'value':x,'name':x} for x in ['default','chosen']]}]
for line in sys.stdin:
    request = json.loads(line)
    method, ident = request.get('method'), request.get('id')
    if ident is None: continue
    params = request.get('params', {})
    if method == 'initialize': result = {'protocolVersion':1}
    elif method in ('session/new','session/load'):
        result = {'sessionId':'native','configOptions':options(),
                  'modes':{'currentModeId':'agent',
                           'availableModes':[{'id':'agent','name':'Agent'}]}}
    elif method == 'session/set_config_option':
        model = params['value']
        result = {'configOptions':options()}
    elif method == 'session/prompt':
        if params['prompt'][0]['text'] == 'restart': os._exit(0)
        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'ok'}}}}), flush=True)
        result = {'stopReason':'end_turn'}
    else: result = {}
    print(json.dumps({'jsonrpc':'2.0','id':ident,'result':result}), flush=True)
`)
	supervisor := AcpSupervisorSpec{
		Command:             core.TestPython(),
		Args:                []string{script},
		Environment:         map[string]string{},
		ExcludedEnvironment: []string{},
		Cwd:                 root,
	}
	if err := supervisor.writeSpec(specPath); err != nil {
		t.Fatal(err)
	}

	spec := sessionConfigLaunch(root, script, core.AcceptedSessionConfig{})
	spec.Harness = core.HarnessKindCodex
	spec.NativeSessionHistory = NativeSessionHistoryMayHaveHistory
	spec.BridgeSpecPath = &specPath
	spec.Args = []string{script, specPath, launches}
	runtime := acpFeaturesStart(spec)
	sessionConfigConfigured(t, runtime.events)

	sendTestCommand(runtime.commands, CommandRequestSetConfig{RequestID: "choose", Key: "model", Value: "chosen"})
	for {
		event := sessionConfigNext(t, runtime.events)
		if applied, ok := event.(core.RuntimeEventConfigApplied); ok && applied.RequestID == "choose" {
			break
		}
		if rejected, ok := event.(core.RuntimeEventCommandRejected); ok {
			t.Fatal(rejected.Message)
		}
	}

	sessionConfigPrompt(runtime.commands, "restart")
	sessionConfigConfigured(t, runtime.events)
	runtime.stop(t)

	launched, err := os.ReadFile(launches)
	if err != nil {
		t.Fatal(err)
	}
	if string(launched) != "unpinned\nchosen\n" {
		t.Fatalf("the replacement bridge must start on the accepted model: %q", launched)
	}
}

// Hard-won: ba25f84: adoption hid a model-recovery form still owned by the command loop.
func TestWorkerOwnedModelRecoverySurvivesAdoptionUntilAnswerOrBridgeExit(t *testing.T) {
	for _, answer := range []bool{true, false} {
		root := t.TempDir()
		relay, err := openRelay(t, filepath.Join(root, "relay"), "model-recovery-cut", "test")
		if err != nil {
			t.Fatal(err)
		}
		spec := sessionConfigLaunch(root, sessionConfigDroppedModelHarness(t, root),
			core.AcceptedSessionConfig{Model: sessionConfigString("withdrawn-model")})
		spec.OperatorAway = relay.operatorAway
		spec.OperatorAway.set(core.OperatorPresence{Away: true, Revision: 1})
		saved := spec.AcceptedConfig
		runtime := acpFeaturesStart(spec)
		request := sessionConfigRecoveryQuestion(t, runtime.events)
		sessionConfigObserve(t, relay, core.RelayObservationElicitationRequested{Request: request})
		cut, err := relay.LiveSessionBaseline()
		if err != nil {
			t.Fatal(err)
		}
		if len(cut.Questions) != 1 || cut.Questions[0].ID != request.ID {
			t.Fatalf("questions %+v", cut.Questions)
		}
		// The daemon reads the cut from its JSON.
		var read core.LiveSessionBaseline
		if encoded, err := json.Marshal(cut); err != nil {
			t.Fatal(err)
		} else if err := json.Unmarshal(encoded, &read); err != nil {
			t.Fatal(err)
		}
		adopted, err := transcript.MaterializedSessionFromLiveBaseline(&read)
		if err != nil {
			t.Fatal(err)
		}
		if len(adopted.PendingElicitations) != 1 || adopted.PendingElicitations[0].ID != request.ID {
			t.Fatalf("pending %+v", adopted.PendingElicitations)
		}
		// The words were on an event the adoption does not replay.
		french := l10n.For("fr")
		if shown := adopted.QuestionsIn(french).PendingElicitations[0]; *shown.Title != french.T("Choose a replacement") ||
			*shown.Title == *request.Title || shown.Message == request.Message || *shown.Description == *request.Description {
			t.Fatalf("the adopted question reads in French %+v", shown)
		}
		if answer {
			sessionConfigAnswerRecovery(t, runtime.commands, request.ID, core.ElicitationResponse{
				Action:  core.ElicitationResponseAccept,
				Content: map[string]core.ElicitationValue{"model": core.ElicitationValueString("chosen")},
			})
			if model := sessionConfigModel(saved); model != "chosen" {
				t.Fatalf("model %s", model)
			}
			// The owner retires it before its resolved event needs replaying.
			baseline, err := relay.LiveSessionBaseline()
			if err != nil {
				t.Fatal(err)
			}
			if len(baseline.Questions) != 0 {
				t.Fatalf("questions %+v", baseline.Questions)
			}
		}
		runtime.commands.rx.Close()
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for {
				select {
				case <-runtime.events.Ready():
					runtime.events.TryRecv()
				case <-time.After(time.Second):
					return
				}
			}
		}()
		runtime.await(t)
		<-drained
		baseline, err := relay.LiveSessionBaseline()
		if err != nil {
			t.Fatal(err)
		}
		if len(baseline.Questions) != 0 {
			t.Fatalf("questions %+v", baseline.Questions)
		}
	}
}

func TestAntigravityUnofferedAutoSelectsProtectiveModeOrReportsFailure(t *testing.T) {
	for _, scenario := range []struct{ offerDefault, discovery bool }{{true, false}, {false, false}, {false, true}} {
		root := t.TempDir()
		script := sessionConfigScript(t, root, "modes.py", `
import json, sys
modes = ['default', 'accept-edits', 'plan'] if sys.argv[1] == 'yes' else ['accept-edits', 'plan']
for line in sys.stdin:
    req = json.loads(line)
    if 'id' not in req: continue
    method = req.get('method')
    result = {}
    if method == 'initialize': result = {'protocolVersion': 1}
    elif method == 'session/new':
        result = {'sessionId':'native', 'modes':{'currentModeId':modes[0], 'availableModes':[{'id':m,'name':m} for m in modes]}}
    elif method == 'session/set_mode': assert req['params']['modeId'] == 'default'
    print(json.dumps({'jsonrpc':'2.0','id':req['id'],'result':result}), flush=True)
`)
		spec := sessionConfigLaunch(root, script, core.AcceptedSessionConfig{})
		spec.Harness = core.HarnessKindAntigravity
		spec.Environment["MJ_ANTIGRAVITY_HOME"] = root
		spec.ResumeSession = nil
		spec.Discovery = scenario.discovery
		if scenario.offerDefault {
			spec.Args = append(spec.Args, "yes")
		} else {
			spec.Args = append(spec.Args, "no")
		}
		runtime := acpFeaturesStart(spec)
		var warning, fault, mode *string
	events:
		for {
			switch event := sessionConfigNext(t, runtime.events).(type) {
			case core.RuntimeEventWarning:
				message := event.Message
				warning = &message
			case core.RuntimeEventSessionFault:
				message := event.Message
				fault = &message
			case core.RuntimeEventSessionModesConfigured:
				mode = nil
				if event.Modes != nil {
					current := string(event.Modes.CurrentModeID)
					mode = &current
				}
				if scenario.offerDefault {
					break events
				}
			case core.RuntimeEventSessionConfigured:
				if scenario.discovery {
					break events
				}
			case core.RuntimeEventStopped:
				break events
			default:
			}
		}
		switch {
		case scenario.offerDefault:
			if mode == nil || *mode != "default" {
				t.Fatalf("mode %v, fault %v, warning %v", mode, fault, warning)
			}
			if warning == nil {
				t.Fatal("no fallback notice")
			}
			for _, part := range []string{"auto", "default", "does not offer"} {
				if !strings.Contains(*warning, part) {
					t.Fatalf("warning %q lacks %q", *warning, part)
				}
			}
		case scenario.discovery:
			if fault != nil {
				t.Fatalf("a discovery probe faulted: %s", *fault)
			}
		default:
			if fault == nil {
				t.Fatal("no visible failure")
			}
			if !strings.Contains(*fault, "does not offer the auto mode") {
				t.Fatalf("fault %q", *fault)
			}
		}
		runtime.commands.rx.Close()
		select {
		case err := <-runtime.done:
			if (err == nil) != (scenario.offerDefault || scenario.discovery) {
				t.Fatalf("offerDefault %v, discovery %v: the runtime ended with %v", scenario.offerDefault, scenario.discovery, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the runtime did not stop")
		}
	}
}
