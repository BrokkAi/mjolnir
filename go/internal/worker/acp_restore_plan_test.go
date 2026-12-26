package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func TestFreshNativeRestorePlanBeforeQueuedPrompt(t *testing.T) {
	plan := core.RelayCommandSetConfig{Key: "mode", Value: "plan"}
	leave := core.RelayCommandRestoreExecutionMode{}
	for _, tc := range []struct {
		name     string
		commands []core.RelayCommand
		want     string
	}{
		{"Codex", []core.RelayCommand{core.RelayCommandSetConfig{Key: "collaboration_mode", Value: "plan"}}, "plan"},
		{"SetConfig", []core.RelayCommand{plan}, "plan"},
		{"PlanUnavailable", []core.RelayCommand{plan}, "auto"},
		{"PlanRefused", []core.RelayCommand{plan}, ""},
		{"SetSessionMode", []core.RelayCommand{core.RelayCommandSetSessionMode{ModeID: "plan"}}, "plan"},
		{"RestoreExecutionMode", []core.RelayCommand{plan, leave}, "auto"},
		{"ReenterPlan", []core.RelayCommand{plan, leave, plan}, "plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			log := filepath.Join(root, "mode")
			source := strings.NewReplacer("__REFUSE_AUTO__", "False", "__RESUME_PLAN__", "False", "elif method == 'session/prompt':", fmt.Sprintf(`elif method == 'session/set_mode':
        mode = params['modeId']
    elif method == 'session/prompt':
        with open(%q,'a') as f: print(mode,file=f)`, log)).Replace(sessionConfigClaudeModeSource)
			if tc.name == "SetSessionMode" {
				source = strings.ReplaceAll(source, "'configOptions':options()", "'configOptions':options()[1:]")
			}
			harness := core.HarnessKindClaude
			if tc.name == "Codex" {
				harness = core.HarnessKindCodex
				// Codex exposes an independent agent permission mode alongside Plan.
				source = strings.NewReplacer(
					"'id':'mode','name':'Mode','category':'mode'", `'id':'mode','name':'Permissions','category':'mode','type':'select','currentValue':'agent',
       'options':[{'value':'agent','name':'Agent'}]},
      {'id':'collaboration_mode','name':'Collaboration'`,
					"key == 'mode'", "key == 'collaboration_mode'",
					"elif key == 'model':", "elif key == 'mode': assert value == 'agent'\n        elif key == 'model':",
				).Replace(source)
			}
			spec := sessionConfigLaunch(root, sessionConfigScript(t, root, "plan.py", source), core.AcceptedSessionConfig{})
			spec.Harness = harness
			spec.ResumeSession = nil
			relay := sessionConfigOpenRelay(t, t.TempDir())
			runtime := acpFeaturesStart(spec)
			inFlight := map[string]core.RelayCommand{}
			wait := func(id string) {
				for {
					event := sessionConfigNext(t, runtime.events)
					runtimeRelayMust(t, recordRuntimeEventLocked(relay, inFlight, event, &core.WorkFacts{}))
					switch e := event.(type) {
					case core.RuntimeEventSessionConfigured:
						if id == "" {
							return
						}
					case core.RuntimeEventConfigApplied:
						if e.RequestID == id {
							return
						}
					case core.RuntimeEventSessionModeApplied:
						if e.RequestID == id {
							return
						}
					case core.RuntimeEventStopped:
						runtime.await(t)
						t.Fatal("unexpected bridge stop")
					case core.RuntimeEventCommandRejected:
						t.Fatalf("%+v", event)
					default:
					}
				}
			}
			wait("")
			submit := func(id string, command core.RelayCommand) {
				if _, refusal, err := relay.submitCommand(id, command); err != nil || refusal != nil {
					t.Fatalf("%v %v", err, refusal)
				}
			}
			dispatch := func() {
				claimed, err := relay.ClaimPendingCommands(true)
				if err != nil || len(claimed) != 1 {
					t.Fatalf("claims %v: %v", claimed, err)
				}
				inFlight[claimed[0].CommandID] = claimed[0].Command
				sendTestCommand(runtime.commands, acpCommand(&claimed[0]))
			}
			for i, command := range tc.commands {
				id := fmt.Sprintf("change-%d", i)
				submit(id, command)
				dispatch()
				wait(id)
			}
			// Keep one dispatch active so the next prompt waits in the captured queue.
			submit("active-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("active")}})
			submit("queued-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("queued")}})
			runtime.stop(t)
			m := core.MaterializedSession{AppliedEventDigest: core.RelayEventGenesisDigest}
			for _, event := range runtimeRelayEvents(t, relay) {
				p, err := transcript.ProjectRelayEvent(&m, &event)
				runtimeRelayMust(t, err)
				runtimeRelayMust(t, transcript.ApplyCommittedProjectionEvent(&m, &event, p.Mutation))
			}
			snapshot, err := transcript.CanonicalSessionFromMaterialized(&m)
			runtimeRelayMust(t, err)
			if len(snapshot.QueuedPrompts) != 1 || snapshot.QueuedPrompts[0].CommandID != "queued-turn" {
				t.Fatalf("captured queue: %+v", snapshot.QueuedPrompts)
			}
			seed, err := checkpoint.RelaySeedForRestore(&snapshot, spec.Harness, true, checkpoint.QueueRestorePolicyRestore)
			runtimeRelayMust(t, err)
			dest := t.TempDir()
			runtimeRelayWriteSeed(t, dest, seed)
			relay = sessionConfigOpenRelay(t, dest)
			config := core.WorkerLaunchConfig{Harness: spec.Harness}
			spec.ResumeSession = selectResumeSession(&config, relay)
			boot := acceptedConfigForBoot(&config, relay, spec.ResumeSession)
			spec.AcceptedConfig = NewShared(boot.AcceptedSessionConfig)
			spec.RestorePlan = boot.restorePlan
			// Only the destination bridge lacks or refuses the saved selection.
			switch tc.name {
			case "PlanUnavailable":
				source = strings.ReplaceAll(source, "'plan',", "")
			case "PlanRefused":
				source = strings.Replace(source, "value == 'auto' and REFUSE_AUTO", "value == 'plan'", 1)
			}
			spec.Args = []string{sessionConfigScript(t, dest, "restored.py", source)}
			runtime = acpFeaturesStart(spec)
			warned := false
			for {
				switch e := sessionConfigNext(t, runtime.events).(type) {
				case core.RuntimeEventWarning:
					if e.Words != nil && strings.HasPrefix(e.Words.English(), "Could not restore Plan mode because this session does not offer it.") {
						warned = true
					}
				case core.RuntimeEventSessionConfigured:
					if tc.name == "PlanRefused" {
						runtime.stop(t)
						t.Fatal("refusal released the queued prompt")
					}
					if tc.name == "PlanUnavailable" && !warned {
						t.Error("missing localized Plan warning before dispatch")
					}
					runtimeRelayMust(t, recordRuntimeEventLocked(relay, inFlight, e, &core.WorkFacts{}))
					dispatch()
				case core.RuntimeEventPromptFinished:
					runtime.stop(t)
					got, err := os.ReadFile(log)
					runtimeRelayMust(t, err)
					if strings.TrimSpace(string(got)) != tc.want {
						t.Fatalf("queued prompt ran in %q, want %q", strings.TrimSpace(string(got)), tc.want)
					}
					return
				case core.RuntimeEventStopped:
					err := <-runtime.done
					if tc.name != "PlanRefused" || err == nil || !strings.Contains(err.Error(), "restore Plan mode") {
						t.Fatalf("unexpected bridge stop: %v", err)
					}
					if got, err := os.ReadFile(log); !os.IsNotExist(err) {
						t.Fatalf("prompt log after refusal = %q, %v", got, err)
					}
					return
				case core.RuntimeEventCommandRejected:
					t.Fatalf("%+v", e)
				default:
				}
			}
		})
	}
}
