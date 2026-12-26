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
	codexPlan := core.RelayCommandSetConfig{Key: "collaboration_mode", Value: "plan"}
	leave := core.RelayCommandRestoreExecutionMode{}
	legacy := core.RelayCommandSetSessionMode{ModeID: "plan"}
	for _, tc := range []struct {
		name     string
		commands []core.RelayCommand
		want     string
	}{
		{"Codex", []core.RelayCommand{codexPlan}, "plan"},
		{"SetConfig", []core.RelayCommand{plan}, "plan"},
		{"PlanUnavailable", []core.RelayCommand{codexPlan}, "default"},
		{"PlanRefused", []core.RelayCommand{plan}, "auto"},
		{"PlanNotApplied", []core.RelayCommand{plan}, "auto"},
		{"TransportLost", []core.RelayCommand{plan}, "plan"},
		{"InterruptedOpen", []core.RelayCommand{plan}, "plan"},
		{"GrokTransportLost", []core.RelayCommand{legacy}, "plan"},
		{"GrokJournal", []core.RelayCommand{legacy}, "plan"},
		{"SetSessionModeJournal", []core.RelayCommand{legacy}, "plan"},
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
			if tc.commands[0] == legacy {
				source = strings.ReplaceAll(source, "'configOptions':options()", "'configOptions':options()[1:]")
			}
			harness := core.HarnessKindClaude
			if strings.HasPrefix(tc.name, "Grok") {
				harness = core.HarnessKindGrok
				source = strings.ReplaceAll(source, ",'modes':modes()", "")
			}
			if tc.commands[0] == codexPlan {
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
			journal := t.TempDir()
			relay := sessionConfigOpenRelay(t, journal)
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
			runtime.stop(t)
			m := core.MaterializedSession{AppliedEventDigest: core.RelayEventGenesisDigest}
			project := func() {
				t.Helper()
				for _, event := range journalTestEventsAfter(t, relay, m.AppliedEventOrdinal, m.AppliedEventDigest) {
					p, err := transcript.ProjectRelayEvent(&m, &event)
					runtimeRelayMust(t, err)
					runtimeRelayMust(t, transcript.ApplyCommittedProjectionEvent(&m, &event, p.Mutation))
				}
			}
			if tc.commands[0] == legacy {
				// Legacy modes are recorded in the relay, not the archive (#3128).
				relay.Shutdown()
				relay = sessionConfigOpenRelay(t, journal)
				submit("queued-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("queued")}})
			} else {
				// Keep one dispatch active so the next prompt waits in the captured queue.
				submit("active-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("active")}})
				submit("queued-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("queued")}})
				project()
				snapshot, err := transcript.CanonicalSessionFromMaterialized(&m)
				runtimeRelayMust(t, err)
				if len(snapshot.QueuedPrompts) != 1 || snapshot.QueuedPrompts[0].CommandID != "queued-turn" {
					t.Fatalf("captured queue: %+v", snapshot.QueuedPrompts)
				}
				seed, err := checkpoint.RelaySeedForRestore(&snapshot, spec.Harness, true, checkpoint.QueueRestorePolicyRestore)
				runtimeRelayMust(t, err)
				journal = t.TempDir()
				runtimeRelayWriteSeed(t, journal, seed)
				relay = sessionConfigOpenRelay(t, journal)
			}
			config := core.WorkerLaunchConfig{Harness: spec.Harness}
			start := func(bridge string) {
				t.Helper()
				boot := acceptedConfigForBoot(&config, relay, nil)
				spec.AcceptedConfig = NewShared(boot.AcceptedSessionConfig)
				spec.RestorePlan = boot.restorePlan
				spec.Args = []string{sessionConfigScript(t, root, "restored.py", bridge)}
				runtime = acpFeaturesStart(spec)
			}
			next := func() core.RuntimeEvent {
				t.Helper()
				event := sessionConfigNext(t, runtime.events)
				runtimeRelayMust(t, recordRuntimeEventLocked(relay, inFlight, event, &core.WorkFacts{}))
				return event
			}
			freshOpen := func(bridge, wantWarning string) {
				t.Helper()
				start(bridge)
				warning := ""
				for {
					switch e := next().(type) {
					case core.RuntimeEventWarning:
						if e.Words != nil && strings.HasPrefix(e.Words.English(), "Could not restore Plan mode") {
							warning = e.Words.English()
						}
					case core.RuntimeEventSessionConfigured:
						if (warning == "") != (wantWarning == "") || !strings.Contains(warning, wantWarning) {
							t.Errorf("Plan warning before dispatch = %q, want %q", warning, wantWarning)
						}
						dispatch()
					case core.RuntimeEventPromptFinished:
						runtime.stop(t)
						if got := acceptedConfigForBoot(&config, relay, nil).restorePlan; got != (tc.want == "plan") {
							t.Errorf("journal retained Plan = %t after prompt in %s", got, tc.want)
						}
						got, err := os.ReadFile(log)
						runtimeRelayMust(t, err)
						if strings.TrimSpace(string(got)) != tc.want {
							t.Fatalf("queued prompt ran in %q, want %q", strings.TrimSpace(string(got)), tc.want)
						}
						return
					case core.RuntimeEventStopped:
						t.Fatalf("unexpected bridge stop: %v", <-runtime.done)
					case core.RuntimeEventCommandRejected:
						t.Fatalf("%+v", e)
					default:
					}
				}
			}
			reopen := func() {
				relay.Shutdown()
				relay = sessionConfigOpenRelay(t, journal)
			}
			switch tc.name {
			case "TransportLost", "GrokTransportLost", "InterruptedOpen":
				// Record only the failed restore or the open, leaving the prompt queued.
				broken := source
				if tc.name == "GrokTransportLost" {
					broken = strings.Replace(source, "mode = params['modeId']", "sys.exit(1)", 1)
				} else if tc.name == "TransportLost" {
					broken = strings.Replace(source, "elif key == 'mode':", "elif key == 'mode' and value == 'plan': sys.exit(1)\n        elif key == 'mode':", 1)
				}
				start(broken)
			cut:
				for {
					switch next().(type) {
					case core.RuntimeEventSessionStarted:
						runtime.stop(t)
						if tc.name != "InterruptedOpen" {
							t.Fatal("opened after transport failure")
						}
						break cut
					case core.RuntimeEventStopped:
						if err := <-runtime.done; tc.name == "InterruptedOpen" || err == nil {
							t.Fatalf("unexpected stop: %v", err)
						}
						break cut
					default:
					}
				}
				reopen()
				if !acceptedConfigForBoot(&config, relay, nil).restorePlan {
					t.Error("interrupted restore forgot Plan")
				}
			case "PlanUnavailable", "PlanRefused", "PlanNotApplied", "GrokJournal":
				bridge, warning := source, ""
				switch tc.name {
				case "PlanUnavailable":
					// Permission mode remains available, but Codex no longer exposes collaboration_mode.
					bridge = strings.ReplaceAll(source, "'configOptions':options()", "'configOptions':[o for o in options() if o['id'] != 'collaboration_mode']")
					bridge = strings.ReplaceAll(bridge, "'plan',", "")
					warning = "this session does not offer it"
				case "PlanRefused":
					bridge = strings.NewReplacer("value == 'auto' and REFUSE_AUTO", "value == 'plan'", "Cannot set permission mode to auto: this bridge refuses it", "Plan requires another model").Replace(source)
					warning = "Plan requires another model"
				case "PlanNotApplied":
					bridge = strings.Replace(source, "mode = value", "mode = 'default' if value == 'plan' else value", 1)
					warning = "acknowledged"
				}
				freshOpen(bridge, warning)
				if tc.name == "PlanUnavailable" {
					project()
					if _, ok := m.Configuration.Values["collaboration_mode"]; ok {
						t.Error("projection retained unavailable Plan selector")
					}
				}
				reopen()
				submit("next-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("next")}})
				runtimeRelayMust(t, os.Truncate(log, 0))
			}
			freshOpen(source, "")
		})
	}
}

func TestRemovedPlanOptionDoesNotSurviveBoot(t *testing.T) {
	planOption := func(key string) schema.SessionConfigOption {
		return schema.SessionConfigOption{
			Kind: schema.SessionConfigOptionKindSelect, ID: schema.SessionConfigId(key), Name: "Mode",
			Select: &schema.SessionConfigSelect{
				CurrentValue: "plan",
				Options:      []schema.SessionConfigSelectOption{{Value: "build", Name: "Build"}, {Value: "plan", Name: "Plan"}},
			},
		}
	}
	for _, tc := range []struct {
		name    string
		harness core.HarnessKind
		key     string
		modes   *schema.SessionModeState
	}{
		{"Codex", core.HarnessKindCodex, "collaboration_mode", nil},
		{"OpenCode", core.HarnessKindOpenCode, "mode", nil},
		// Legacy modes reported before the drop are not a fallback.
		{"OpenCodeWithLegacyModes", core.HarnessKindOpenCode, "mode", &schema.SessionModeState{CurrentModeID: "plan"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := sessionConfigOpenRelay(t, t.TempDir())
			config := core.WorkerLaunchConfig{Harness: tc.harness}
			if tc.modes != nil {
				sessionConfigObserve(t, relay, core.RelayObservationSessionModesConfigured{Modes: tc.modes})
			}
			sessionConfigObserve(t, relay, core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{planOption(tc.key)}})
			if !acceptedConfigForBoot(&config, relay, nil).restorePlan {
				t.Fatal("catalogue did not record Plan")
			}
			journalTestSessionUpdate(t, relay, schema.SessionUpdate{
				Kind:               schema.SessionUpdateKindConfigOptionUpdate,
				ConfigOptionUpdate: &schema.ConfigOptionUpdate{ConfigOptions: []schema.SessionConfigOption{}},
			})
			if _, ok := relay.snapshot.Config[tc.key]; ok || acceptedConfigForBoot(&config, relay, nil).restorePlan {
				t.Fatalf("removed %s still restores Plan", tc.key)
			}
		})
	}
}

// A mode no catalogue carried, such as Grok's unadvertised Plan, survives an
// option update.
func TestModeOutsideTheCatalogueSurvivesOptionUpdate(t *testing.T) {
	relay := sessionConfigOpenRelay(t, t.TempDir())
	config := core.WorkerLaunchConfig{Harness: core.HarnessKindGrok}
	sessionConfigObserve(t, relay, core.RelayObservationConfigurationUpdated{Key: "mode", Value: "plan"})
	journalTestSessionUpdate(t, relay, schema.SessionUpdate{
		Kind:               schema.SessionUpdateKindConfigOptionUpdate,
		ConfigOptionUpdate: &schema.ConfigOptionUpdate{ConfigOptions: []schema.SessionConfigOption{}},
	})
	if !acceptedConfigForBoot(&config, relay, nil).restorePlan {
		t.Fatal("an option update dropped a mode the catalogue never carried")
	}
}

// A journal from a build whose catalogue fold mirrored only `mode` can hold a
// Codex SetConfig's collaboration_mode=plan after its catalogue moved on.
func TestOldCodexJournalRestoresPlanFromItsCatalogue(t *testing.T) {
	collaboration := func(value schema.SessionConfigValueId) schema.SessionConfigOption {
		return schema.SessionConfigOption{
			Kind: schema.SessionConfigOptionKindSelect, ID: "collaboration_mode", Name: "Collaboration",
			Select: &schema.SessionConfigSelect{
				CurrentValue: value,
				Options:      []schema.SessionConfigSelectOption{{Value: "default", Name: "Default"}, {Value: "plan", Name: "Plan"}},
			},
		}
	}
	model := schema.SessionConfigOption{
		Kind: schema.SessionConfigOptionKindSelect, ID: "model", Name: "Model",
		Select: &schema.SessionConfigSelect{CurrentValue: "m", Options: []schema.SessionConfigSelectOption{{Value: "m", Name: "M"}}},
	}
	for _, tc := range []struct {
		name    string
		options []schema.SessionConfigOption
		want    bool
	}{
		{"CatalogueDefault", []schema.SessionConfigOption{collaboration("default"), model}, false},
		{"CatalogueWithoutSelector", []schema.SessionConfigOption{model}, false},
		{"CataloguePlan", []schema.SessionConfigOption{collaboration("plan"), model}, true},
		// A seeded restore has no catalogue before its first open.
		{"Seed", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := sessionConfigOpenRelay(t, t.TempDir())
			relay.snapshot.ConfigOptions = tc.options
			relay.snapshot.Config["collaboration_mode"] = "plan"
			config := core.WorkerLaunchConfig{Harness: core.HarnessKindCodex}
			if got := acceptedConfigForBoot(&config, relay, nil).restorePlan; got != tc.want {
				t.Fatalf("restorePlan = %v, want %v", got, tc.want)
			}
		})
	}
}

// A fresh open that did not carry Plan forgets the previous catalogue's Plan
// too, so a stop before the new catalogue arrives cannot restore it.
func TestFreshOpenForgetsThePreviousCataloguePlan(t *testing.T) {
	plan := schema.SessionConfigOption{
		Kind: schema.SessionConfigOptionKindSelect, ID: "collaboration_mode", Name: "Collaboration",
		Select: &schema.SessionConfigSelect{
			CurrentValue: "plan",
			Options:      []schema.SessionConfigSelectOption{{Value: "default", Name: "Default"}, {Value: "plan", Name: "Plan"}},
		},
	}
	model := schema.SessionConfigOption{
		Kind: schema.SessionConfigOptionKindSelect, ID: "model", Name: "Model",
		Select: &schema.SessionConfigSelect{CurrentValue: "m", Options: []schema.SessionConfigSelectOption{{Value: "m", Name: "M"}}},
	}
	for _, tc := range []struct {
		name       string
		savedValue bool
	}{
		{"SavedValueAndCatalogue", true},
		// A journal from a build whose fold mirrored only `mode`.
		{"CatalogueOnly", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := sessionConfigOpenRelay(t, t.TempDir())
			relay.snapshot.ConfigOptions = []schema.SessionConfigOption{plan, model}
			relay.snapshot.Config["model"] = "m"
			if tc.savedValue {
				relay.snapshot.Config["collaboration_mode"] = "plan"
			}
			config := core.WorkerLaunchConfig{Harness: core.HarnessKindCodex}
			if !acceptedConfigForBoot(&config, relay, nil).restorePlan {
				t.Fatal("fixture does not restore Plan")
			}
			runtimeRelayMust(t, recordRuntimeEventLocked(relay, map[string]core.RelayCommand{},
				core.RuntimeEventSessionStarted{NativeSessionID: "fresh"}, &core.WorkFacts{}))
			boot := acceptedConfigForBoot(&config, relay, nil)
			if boot.restorePlan {
				t.Fatal("a stop after a fresh open without Plan restores the previous catalogue's Plan")
			}
			if boot.Model == nil || *boot.Model != "m" || core.FindSessionConfigOption(relay.snapshot.ConfigOptions, "model") == nil {
				t.Fatalf("forgetting the mode dropped the model: %+v %+v", boot.AcceptedSessionConfig, relay.snapshot.ConfigOptions)
			}
		})
	}
}
