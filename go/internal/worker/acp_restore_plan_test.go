package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func planRecoveryQuestionID(t *testing.T, request core.ElicitationRequest) string {
	t.Helper()
	if !strings.HasPrefix(request.ID, core.PlanRecoveryID) || len(request.Fields) != 1 {
		t.Fatalf("unexpected Plan question: %+v", request)
	}
	field := request.Fields[0]
	kind, ok := field.Kind.(core.ElicitationFieldKindSingleSelect)
	if field.ID != "action" || !field.Required || !ok || len(kind.Options) != 2 || kind.Options[0].Value != "retry" || kind.Options[1].Value != "continue" {
		t.Fatalf("unexpected Plan choice: %+v", field)
	}
	return request.ID
}

func planRecoveryChoice(choice string) core.ElicitationResponse {
	return core.ElicitationResponse{Action: core.ElicitationResponseAccept, Content: map[string]core.ElicitationValue{"action": core.ElicitationValueString(choice)}}
}

func TestFreshNativeRestorePlanBeforeQueuedPrompt(t *testing.T) {
	plan := core.RelayCommandSetConfig{Key: "mode", Value: "plan"}
	codexPlan := core.RelayCommandSetConfig{Key: "collaboration_mode", Value: "plan"}
	leave := core.RelayCommandRestoreExecutionMode{}
	legacy := core.RelayCommandSetSessionMode{ModeID: "plan"}
	model := core.RelayCommandSetConfig{Key: "model", Value: "sonnet"}
	for _, tc := range []struct {
		name     string
		commands []core.RelayCommand
		want     string
	}{
		{"Codex", []core.RelayCommand{codexPlan}, "plan"},
		{"SetConfig", []core.RelayCommand{plan}, "plan"},
		// The bridge is sent the listed value a request matches without regard
		// to case, and the archive must keep that value.
		{"CodexOtherCase", []core.RelayCommand{core.RelayCommandSetConfig{Key: "collaboration_mode", Value: "PLAN"}}, "plan"},
		{"PlanUnavailable", []core.RelayCommand{codexPlan}, "default"},
		{"PlanUnavailableResume", []core.RelayCommand{codexPlan}, "default"},
		{"CodexStaleAnswer", []core.RelayCommand{codexPlan}, "plan"},
		{"KimiStaleAnswer", []core.RelayCommand{plan}, "plan"},
		{"PlanRefused", []core.RelayCommand{plan}, "auto"},
		{"PlanNotApplied", []core.RelayCommand{plan}, "auto"},
		{"TransportLost", []core.RelayCommand{plan}, "plan"},
		{"InterruptedOpen", []core.RelayCommand{plan}, "plan"},
		{"GrokTransportLost", []core.RelayCommand{legacy}, "plan"},
		{"GrokJournal", []core.RelayCommand{legacy}, "plan"},
		{"SetSessionModeIncompleteSelector", []core.RelayCommand{legacy}, "plan"},
		{"SetSessionModeJournal", []core.RelayCommand{legacy}, "plan"},
		// A model change replaces a catalogue that never offered a mode.
		{"SetSessionModeThenModel", []core.RelayCommand{legacy, model}, "plan"},
		{"GrokThenModel", []core.RelayCommand{legacy, model}, "plan"},
		{"LeaveSessionMode", []core.RelayCommand{legacy, model, leave}, "auto"},
		{"GrokLeave", []core.RelayCommand{legacy, model, core.RelayCommandSetSessionMode{ModeID: "default"}}, "default"},
		{"RestoreExecutionMode", []core.RelayCommand{plan, leave}, "auto"},
		{"ReenterPlan", []core.RelayCommand{plan, leave, plan}, "plan"},
		// The catalogue a SetConfig reply carries decides the mode, whatever
		// was requested: a dropped selector leaves none, with or without a
		// notification that dropped it first, and a substitute stands.
		{"DroppedSelector", []core.RelayCommand{plan}, "default"},
		{"CodexDroppedSelector", []core.RelayCommand{codexPlan}, "default"},
		{"DroppedSelectorAnnounced", []core.RelayCommand{plan}, "default"},
		{"CodexDroppedSelectorAnnounced", []core.RelayCommand{codexPlan}, "default"},
		{"Substitute", []core.RelayCommand{plan}, "auto"},
		{"ClaudeUnchanged", []core.RelayCommand{plan}, "auto"},
		{"CodexSubstituteCanonical", []core.RelayCommand{codexPlan}, "default"},
		{"CodexSubstitute", []core.RelayCommand{core.RelayCommandSetConfig{Key: codexPlan.Key, Value: " PLAN "}}, "default"},
		{"CodexSubstituteAlias", []core.RelayCommand{core.RelayCommandSetConfig{Key: codexPlan.Key, Value: "Design first"}}, "default"},
		{"CodexDroppedSelectorTwice", []core.RelayCommand{codexPlan}, "default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			log := filepath.Join(root, "mode")
			source := strings.NewReplacer("__REFUSE_AUTO__", "False", "__RESUME_PLAN__", "False", "elif method == 'session/prompt':", fmt.Sprintf(`elif method == 'session/set_mode':
        mode = params['modeId']
    elif method == 'session/prompt':
        with open(%q,'a') as f: print(mode,file=f)`, log)).Replace(sessionConfigClaudeModeSource)
			if tc.name == "SetSessionModeIncompleteSelector" {
				source = strings.Replace(source, "['default','acceptEdits','plan','auto']", "['default','acceptEdits','auto']", 1)
			} else if tc.commands[0] == legacy {
				source = strings.ReplaceAll(source, "'configOptions':options()", "'configOptions':options()[1:]")
			}
			harness := core.HarnessKindClaude
			if strings.HasPrefix(tc.name, "Grok") {
				harness = core.HarnessKindGrok
				source = strings.ReplaceAll(source, ",'modes':modes()", "")
			}
			if strings.HasPrefix(tc.name, "DroppedSelector") || tc.name == "KimiStaleAnswer" {
				// Claude's Mode selector carries the execution policy, so it
				// cannot go away. Kimi's carries only the mode.
				harness = core.HarnessKindKimi
				if tc.name == "DroppedSelector" {
					source = strings.ReplaceAll(source, ",'modes':modes()", "")
				}
			}
			key := harness.PlanSelectorKey()
			if command, ok := tc.commands[0].(core.RelayCommandSetConfig); ok && command.Key == codexPlan.Key {
				harness, key = core.HarnessKindCodex, codexPlan.Key
				source = codexPlanSource(source)
			}
			staleAnswer := strings.HasSuffix(tc.name, "StaleAnswer")
			if staleAnswer {
				source = stalePlanAnswerSource(source)
			}
			// The failed entry reports this value before Continue, "" for none.
			captured, checkCapture := map[string]string{
				"CodexDroppedSelectorTwice": "", "CodexSubstituteAlias": "acceptEdits",
				"DroppedSelector": "", "CodexDroppedSelector": "",
				"DroppedSelectorAnnounced": "", "CodexDroppedSelectorAnnounced": "",
				"Substitute": "acceptEdits", "CodexSubstitute": "acceptEdits", "CodexSubstituteCanonical": "acceptEdits",
				"ClaudeUnchanged": "auto",
			}[tc.name]
			set := fmt.Sprintf("elif key == '%s':\n            mode = value", key)
			switch strings.TrimPrefix(tc.name, "Codex") {
			case "DroppedSelector", "DroppedSelectorAnnounced", "DroppedSelectorTwice":
				// Enter Plan but omit the selector. Only an explicit exit can
				// change the mode the bridge will use for the live prompt.
				dropped := set + "\n            DROP = key if value == 'plan' else None"
				if tc.name == "CodexDroppedSelectorTwice" {
					dropped = set + "\n            DROP = key if value == 'plan' or first_exit else None\n            if value != 'plan': first_exit = False"
					source = "first_exit = True\n" + source
				}
				if strings.HasSuffix(tc.name, "Announced") {
					dropped += "\n            if DROP: notify({'sessionUpdate':'config_option_update','configOptions':options()})"
				}
				source = strings.NewReplacer(set, dropped, "def options():", `DROP = None
def options():
    return [o for o in all_options() if o['id'] != DROP]
def all_options():`).Replace(source)
			case "ClaudeUnchanged":
				source = strings.Replace(source, set, set+" if value != 'plan' else mode", 1)
			case "Substitute", "SubstituteAlias", "SubstituteCanonical":
				if tc.name == "CodexSubstituteAlias" {
					source = strings.Replace(source, "'value':x,'name':x", "'value':x,'name':'Design first' if x == 'plan' else x", 1)
				}
				source = strings.Replace(source, set, fmt.Sprintf("elif key == '%s':\n            mode = %q if value == 'plan' else value", key, captured), 1)
			}
			spec := sessionConfigLaunch(root, sessionConfigScript(t, root, "plan.py", source), core.AcceptedSessionConfig{})
			spec.Harness = harness
			spec.ResumeSession = nil
			journal := t.TempDir()
			relay := sessionConfigOpenRelay(t, journal)
			config := core.WorkerLaunchConfig{Harness: spec.Harness}
			runtimeRelayMust(t, relay.AdoptLaunch(&config))
			runtime := acpFeaturesStart(spec)
			inFlight := map[string]core.RelayCommand{}
			next := func() core.RuntimeEvent {
				t.Helper()
				event := sessionConfigNext(t, runtime.events)
				runtimeRelayMust(t, recordRuntimeEventLocked(relay, inFlight, event, &core.WorkFacts{}))
				return event
			}
			wait := func(id string) {
				t.Helper()
				for {
					event := next()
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
					case core.RuntimeEventPromptFinished:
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
			assertHeld := func() {
				t.Helper()
				claims, err := relay.ClaimPendingCommands(true)
				runtimeRelayMust(t, err)
				if len(claims) != 0 {
					t.Fatalf("claimed %s before Plan recovery", claims[0].CommandID)
				}
			}
			continueWithoutPlan := func(question string) {
				t.Helper()
				assertHeld()
				sessionConfigAnswerRecovery(t, runtime.commands, question, planRecoveryChoice("continue"))
			}
			checkLivePrompt := func(want string) {
				t.Helper()
				dispatch()
				wait("live-prompt")
				got, err := os.ReadFile(log)
				runtimeRelayMust(t, err)
				if strings.TrimSpace(string(got)) != want {
					t.Fatalf("live prompt ran in %q, want %q", got, want)
				}
				runtimeRelayMust(t, os.Truncate(log, 0))
			}
			for i, command := range tc.commands {
				id := fmt.Sprintf("change-%d", i)
				submit(id, command)
				dispatch()
				if checkCapture || staleAnswer {
					submit("live-prompt", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("live-prompt")}})
				}
				if !checkCapture {
					wait(id)
					if staleAnswer {
						checkLivePrompt("plan")
					}
					continue
				}
				configured, rejected := false, false
				question := ""
			recovery:
				for {
					switch e := next().(type) {
					case core.RuntimeEventSessionConfigured:
						got := core.ConfigCurrentValue(e.ConfigOptions, key)
						if (got == nil) != (captured == "") || got != nil && *got != captured {
							t.Fatalf("expected %s=%q in %+v", key, captured, e.ConfigOptions)
						}
						configured = true
					case core.RuntimeEventCommandRejected:
						if !configured || e.RequestID != id {
							t.Fatalf("unexpected rejection before catalogue or for wrong command: %+v", e)
						}
						rejected = true
						assertHeld()
					case core.RuntimeEventElicitationRequested:
						if !rejected {
							t.Fatal("asked before rejecting unconfirmed Plan")
						}
						question = planRecoveryQuestionID(t, e.Request)
						if tc.name == "CodexDroppedSelectorTwice" {
							resolved := make(chan error, 1)
							sendTestCommand(runtime.commands, CommandRequestResolveElicitation{ElicitationID: question, Response: planRecoveryChoice("continue"), Resolved: resolved})
							select {
							case err := <-resolved:
								if err == nil || !strings.Contains(strings.ToLower(err.Error()), "mode") {
									t.Fatalf("expected a mode error for unconfirmed exit, got %v", err)
								}
							case <-time.After(10 * time.Second):
								t.Fatal("no recovery response")
							}
							if relay.savedPlan(harness) != core.AskPlan {
								t.Fatal("unconfirmed exit cleared Plan recovery")
							}
						}
						continueWithoutPlan(question)
					case core.RuntimeEventConfigApplied:
						if question == "" || e.Key != key || e.Value != tc.want {
							t.Fatalf("unexpected Plan recovery config: %+v", e)
						}
						captured = e.Value
					case core.RuntimeEventElicitationResolved:
						if question == "" || e.ElicitationID != question || e.Action != "accept" {
							t.Fatalf("unexpected resolution %+v", e)
						}
						break recovery
					case core.RuntimeEventStopped:
						t.Fatalf("unexpected event during Plan recovery: %+v", e)
					default:
					}
				}
				if captured == "" || captured == "plan" {
					t.Fatalf("no confirmed execution mode after Continue: %q", captured)
				}
				checkLivePrompt(captured)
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
			// Keep one dispatch active so the next prompt waits in the captured queue.
			submit("active-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("active")}})
			submit("queued-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("queued")}})
			project()
			assertProjectedModes(t, relay, &m)
			if checkCapture {
				relayValue, inRelay := relay.snapshot.Config[key]
				projected, inProjection := m.Configuration.Values[key]
				if inRelay != (captured != "") || relayValue != captured {
					t.Errorf("relay %s = %q (%t), want %q", key, relayValue, inRelay, captured)
				}
				if inProjection != (captured != "") || (inProjection && projected != captured) {
					t.Errorf("projected %s = %v (%t), want %q", key, projected, inProjection, captured)
				}
			}
			snapshot, err := transcript.CanonicalSessionFromMaterialized(&m)
			runtimeRelayMust(t, err)
			if len(snapshot.QueuedPrompts) != 1 || snapshot.QueuedPrompts[0].CommandID != "queued-turn" {
				t.Fatalf("captured queue: %+v", snapshot.QueuedPrompts)
			}
			seed, err := checkpoint.RelaySeedForRestore(&snapshot, spec.Harness, true, checkpoint.QueueRestorePolicyRestore)
			runtimeRelayMust(t, err)
			if _, seeded := seed.AcceptedConfig[key]; checkCapture && seeded {
				t.Errorf("restore seed carries %s=%q", key, seed.AcceptedConfig[key])
			}
			journal = t.TempDir()
			runtimeRelayWriteSeed(t, journal, seed)
			relay = sessionConfigOpenRelay(t, journal)
			start := func(bridge string) {
				t.Helper()
				boot := acceptedConfigForBoot(&config, relay, spec.ResumeSession)
				spec.AcceptedConfig = NewShared(boot.AcceptedSessionConfig)
				spec.RestorePlan = boot.restorePlan
				spec.Args = []string{sessionConfigScript(t, root, "restored.py", bridge)}
				runtime = acpFeaturesStart(spec)
			}
			freshOpen := func(bridge, wantWarning string) {
				t.Helper()
				start(bridge)
				warning, question := "", ""
				var wantPlan core.PlanRequirement
				if tc.want == "plan" {
					wantPlan = core.RestorePlan
				}
				if wantWarning != "" {
					wantPlan = core.AskPlan
					if strings.HasPrefix(tc.name, "PlanUnavailable") {
						wantPlan = core.AskPlanUnavailable
					}
				}
				for {
					switch e := next().(type) {
					case core.RuntimeEventSessionStarted:
						if e.Resumed != (spec.ResumeSession != nil) || e.Resumed && e.NativeSessionID != *spec.ResumeSession {
							t.Fatalf("unexpected native open: %+v", e)
						}
						if e.Plan != wantPlan {
							t.Errorf("started with Plan %q, want %q", e.Plan, wantPlan)
						}
					case core.RuntimeEventElicitationRequested:
						question = planRecoveryQuestionID(t, e.Request)
					case core.RuntimeEventWarning:
						if e.Words != nil && strings.HasPrefix(e.Words.English(), "Could not restore Plan mode") {
							warning = e.Words.English()
						}
					case core.RuntimeEventSessionConfigured:
						if (warning == "") != (wantWarning == "") || !strings.Contains(warning, wantWarning) {
							t.Errorf("Plan warning before dispatch = %q, want %q", warning, wantWarning)
						}
						if (question != "") != (wantWarning != "" || spec.ResumeSession != nil) {
							t.Fatalf("question %q for warning %q", question, warning)
						}
						if question != "" {
							if got := acceptedConfigForBoot(&config, relay, spec.ResumeSession).restorePlan; got != wantPlan {
								t.Fatalf("unanswered Plan = %q", got)
							}
							if tc.name == "PlanUnavailableResume" && spec.ResumeSession == nil {
								assertHeld()
								runtime.stop(t)
								relay.Shutdown()
								relay = sessionConfigOpenRelay(t, journal)
								spec.ResumeSession = sessionConfigString("replacement")
								warning, wantWarning, question = "", "", ""
								start(bridge)
								continue
							}
							if tc.name == "PlanRefused" {
								for _, answer := range []core.ElicitationResponse{{Action: core.ElicitationResponseDecline}, planRecoveryChoice("retry")} {
									resolved := make(chan error, 1)
									sendTestCommand(runtime.commands, CommandRequestResolveElicitation{ElicitationID: question, Response: answer, Resolved: resolved})
									select {
									case err := <-resolved:
										if err == nil {
											t.Fatalf("unexpected success for %+v", answer)
										}
									case <-time.After(10 * time.Second):
										t.Fatal("no recovery response")
									}
								}
							}
							continueWithoutPlan(question)
							continue
						}
						dispatch()
					case core.RuntimeEventElicitationResolved:
						if e.ElicitationID != question || e.Action != "accept" {
							t.Fatalf("unexpected resolution %+v", e)
						}
						wantPlan = ""
						dispatch()
					case core.RuntimeEventPromptFinished:
						runtime.stop(t)
						if got := acceptedConfigForBoot(&config, relay, nil).restorePlan; got != wantPlan {
							t.Errorf("journal retained Plan = %q after prompt in %s", got, tc.want)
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
				if acceptedConfigForBoot(&config, relay, nil).restorePlan != core.RestorePlan {
					t.Error("interrupted restore forgot Plan")
				}
			case "PlanUnavailable", "PlanUnavailableResume", "PlanRefused", "PlanNotApplied", "GrokJournal":
				bridge, warning := source, ""
				switch tc.name {
				case "PlanUnavailable", "PlanUnavailableResume":
					// Permission mode remains available, but Codex no longer exposes collaboration_mode.
					bridge = strings.ReplaceAll(source, "'configOptions':options()", "'configOptions':[o for o in options() if o['id'] != 'collaboration_mode']")
					bridge = strings.ReplaceAll(bridge, "'plan',", "")
					bridge = strings.NewReplacer("RESUME_PLAN = False", "RESUME_PLAN = True", "mode = 'plan'", "assert params['sessionId'] == session").Replace(bridge)
					warning = "this session does not offer it"
				case "PlanRefused":
					bridge = strings.NewReplacer("value == 'auto' and REFUSE_AUTO", "value == 'plan'", "Cannot set permission mode to auto: this bridge refuses it", "Plan requires another model").Replace(source)
					warning = "Plan requires another model"
				case "PlanNotApplied":
					bridge = strings.Replace(source, "mode = value", "mode = 'default' if value == 'plan' else value", 1)
					warning = "acknowledged"
				}
				freshOpen(bridge, warning)
				spec.ResumeSession = nil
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
			if acceptedConfigForBoot(&config, relay, nil).restorePlan != core.RestorePlan {
				t.Fatal("catalogue did not record Plan")
			}
			journalTestSessionUpdate(t, relay, schema.SessionUpdate{
				Kind:               schema.SessionUpdateKindConfigOptionUpdate,
				ConfigOptionUpdate: &schema.ConfigOptionUpdate{ConfigOptions: []schema.SessionConfigOption{}},
			})
			if _, ok := relay.snapshot.Config[tc.key]; ok || acceptedConfigForBoot(&config, relay, nil).restorePlan != "" {
				t.Fatalf("removed %s still restores Plan", tc.key)
			}
			assertProjectedModes(t, relay, projectJournal(t, relay))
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
	if acceptedConfigForBoot(&config, relay, nil).restorePlan != core.RestorePlan {
		t.Fatal("an option update dropped a mode the catalogue never carried")
	}
	assertProjectedModes(t, relay, projectJournal(t, relay))
}

// projectJournal is the transcript projection of relay's whole journal, which
// archives and mirror captures are built from.
func projectJournal(t *testing.T, relay *DurableRelay) *core.MaterializedSession {
	t.Helper()
	m := core.MaterializedSession{AppliedEventDigest: core.RelayEventGenesisDigest}
	for _, event := range journalTestEventsAfter(t, relay, m.AppliedEventOrdinal, m.AppliedEventDigest) {
		p, err := transcript.ProjectRelayEvent(&m, &event)
		runtimeRelayMust(t, err)
		runtimeRelayMust(t, transcript.ApplyCommittedProjectionEvent(&m, &event, p.Mutation))
	}
	return &m
}

// assertProjectedModes checks that the projection, and the projection a
// daemon adopting the live worker builds, hold the mode keys the relay
// snapshot resolved, and no others (#3128, #3196).
func assertProjectedModes(t *testing.T, relay *DurableRelay, m *core.MaterializedSession) {
	t.Helper()
	adopted, err := transcript.MaterializedSessionFromLiveBaseline(&core.LiveSessionBaseline{State: relay.OperationalState()})
	runtimeRelayMust(t, err)
	for _, key := range core.SessionModeKeys {
		want, ok := relay.snapshot.Config[key]
		if got, projected := m.Configuration.Values[key]; projected != ok || (ok && got != want) {
			t.Errorf("projected %s = %v (%t), relay holds %q (%t)", key, got, projected, want, ok)
		}
		if got, projected := adopted.Configuration.Values[key]; projected != ok || (ok && got != want) {
			t.Errorf("adopted %s = %v (%t), relay holds %q (%t)", key, got, projected, want, ok)
		}
	}
}

func planSelector(key, value string) schema.SessionConfigOption {
	return schema.SessionConfigOption{
		Kind: schema.SessionConfigOptionKindSelect, ID: schema.SessionConfigId(key), Name: "Mode",
		Select: &schema.SessionConfigSelect{
			CurrentValue: schema.SessionConfigValueId(value),
			Options:      []schema.SessionConfigSelectOption{{Value: "default", Name: "Default"}, {Value: "plan", Name: "Plan"}},
		},
	}
}

// A stale report must not change the worker or its readers, including the
// journal projection.
func TestClaudePlanSelectorWinsAgainstStaleCurrentModeUpdate(t *testing.T) {
	for _, tc := range []struct{ selector, notification string }{
		{"plan", "default"},
		{"default", "plan"},
	} {
		t.Run(tc.selector+"-then-"+tc.notification, func(t *testing.T) {
			relay := sessionConfigOpenRelay(t, t.TempDir())
			sessionConfigObserve(t, relay, core.RelayObservationSessionConfigured{
				ConfigOptions: []schema.SessionConfigOption{planSelector("mode", tc.selector)},
			})
			journalTestSessionUpdate(t, relay, schema.SessionUpdate{
				Kind:              schema.SessionUpdateKindCurrentModeUpdate,
				CurrentModeUpdate: &schema.CurrentModeUpdate{CurrentModeID: schema.SessionModeId(tc.notification)},
			})
			state := relay.OperationalState()
			facts := core.AcpSessionFactsFromOperational(core.HarnessKindClaude, state.Config, state.ConfigOptions, state.Modes)
			wantPlan := tc.selector == "plan"
			saved := relay.savedPlan(core.HarnessKindClaude)
			if state.Config["mode"] != tc.selector || facts.PlanModeActive() != wantPlan || (saved == core.RestorePlan) != wantPlan {
				t.Errorf("selector %q, folded mode %q, Plan active %t, saved %q", tc.selector, state.Config["mode"], facts.PlanModeActive(), saved)
			}
			assertProjectedModes(t, relay, projectJournal(t, relay))
		})
	}
}

func TestOldJournalSetSessionModeWithIncompleteSelector(t *testing.T) {
	for _, name := range []string{"ExplicitUpdate", "CompletionOnly"} {
		t.Run(name, func(t *testing.T) {
			relay := sessionConfigOpenRelay(t, t.TempDir())
			selector := planSelector("mode", "default")
			selector.Select.Options = []schema.SessionConfigSelectOption{{Value: "default", Name: "Default"}}
			sessionConfigObserve(t, relay, core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{selector}})
			earlier := relay.snapshot.ConfigOptions
			check := func(stage string, want core.PlanRequirement) {
				t.Helper()
				if got := relay.savedPlan(core.HarnessKindClaude); got != want {
					t.Errorf("%s: saved Plan = %q, want %q", stage, got, want)
				}
				wantChoices := []schema.SessionConfigSelectOption{{Value: "default", Name: "Default"}}
				if earlier[0].Select.CurrentValue != "default" || !reflect.DeepEqual(relay.snapshot.ConfigOptions[0].Select.Options, wantChoices) {
					t.Errorf("%s: mutated earlier selector or changed choices", stage)
				}
			}
			runtimeRelayTestsSubmit(t, relay, "session-mode-1", core.RelayCommandSetSessionMode{ModeID: "plan"})
			if len(journalTestClaim(t, relay)) != 1 {
				t.Fatal("expected mode command")
			}
			sessionConfigObserve(t, relay, core.RelayObservationSessionModesConfigured{Modes: &schema.SessionModeState{CurrentModeID: "plan"}})
			if name == "ExplicitUpdate" {
				sessionConfigObserve(t, relay, core.RelayObservationConfigurationUpdated{Key: "mode", Value: "plan"})
				check("before completion", core.RestorePlan)
			}
			journalTestComplete(t, relay, "session-mode-1", core.RelayCommandOutcomeSessionModeSet{})
			check("completion", core.RestorePlan)
			journalTestSessionUpdate(t, relay, schema.SessionUpdate{
				Kind:              schema.SessionUpdateKindCurrentModeUpdate,
				CurrentModeUpdate: &schema.CurrentModeUpdate{CurrentModeID: "default"},
			})
			check("stale notification", core.RestorePlan)
			sessionConfigObserve(t, relay, core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{selector}})
			check("replacement catalogue", "")
		})
	}
}

// A journal from a build whose catalogue fold mirrored only `mode` can hold a
// Codex SetConfig's collaboration_mode=plan after its catalogue moved on.
func TestOldCodexJournalRestoresPlanFromItsCatalogue(t *testing.T) {
	model := schema.SessionConfigOption{
		Kind: schema.SessionConfigOptionKindSelect, ID: "model", Name: "Model",
		Select: &schema.SessionConfigSelect{CurrentValue: "m", Options: []schema.SessionConfigSelectOption{{Value: "m", Name: "M"}}},
	}
	for _, tc := range []struct {
		name    string
		options []schema.SessionConfigOption
		want    string
	}{
		{"CatalogueDefault", []schema.SessionConfigOption{planSelector("collaboration_mode", "default"), model}, "default"},
		{"CatalogueWithoutSelector", []schema.SessionConfigOption{model}, ""},
		{"CataloguePlan", []schema.SessionConfigOption{planSelector("collaboration_mode", "plan"), model}, "plan"},
		// A seeded restore has no catalogue before its first open.
		{"Seed", nil, "plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := sessionConfigOpenRelay(t, t.TempDir())
			sessionConfigObserve(t, relay, core.RelayObservationSessionConfigured{ConfigOptions: tc.options})
			relay.snapshot.ApplyConfigurationUpdated("collaboration_mode", "plan")
			config := core.WorkerLaunchConfig{Harness: core.HarnessKindCodex}
			wantPlan := tc.want == "plan"
			if got := acceptedConfigForBoot(&config, relay, nil).restorePlan; (got == core.RestorePlan) != wantPlan {
				t.Fatalf("restorePlan = %v, want Plan %t", got, wantPlan)
			}
			adopted, err := transcript.MaterializedSessionFromLiveBaseline(&core.LiveSessionBaseline{State: relay.OperationalState()})
			runtimeRelayMust(t, err)
			value, exists := adopted.Configuration.Values["collaboration_mode"].(string)
			if value != tc.want || exists != (tc.want != "") {
				t.Errorf("adopted collaboration_mode = %v (%t), want %q", value, exists, tc.want)
			}
			facts := core.AcpSessionFactsFromOperational(core.HarnessKindCodex, relay.snapshot.Config, relay.snapshot.ConfigOptions, relay.snapshot.Modes)
			wantActive := wantPlan && len(tc.options) != 0
			if facts.PlanModeActive() != wantActive {
				t.Errorf("adopted ACP facts PlanModeActive = %t, want %t", facts.PlanModeActive(), wantActive)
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
		name        string
		savedValue  bool
		legacyModes bool
	}{
		{"SavedValueAndCatalogue", true, false},
		// A journal from a build whose fold mirrored only `mode`.
		{"CatalogueOnly", false, false},
		// The previous session's legacy mode list still says Plan after the
		// fresh open forgets the mode.
		{"LegacyModes", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := sessionConfigOpenRelay(t, t.TempDir())
			if tc.legacyModes {
				sessionConfigObserve(t, relay, core.RelayObservationSessionModesConfigured{Modes: &schema.SessionModeState{
					CurrentModeID:  "plan",
					AvailableModes: []schema.SessionMode{{ID: "default", Name: "Default"}, {ID: "plan", Name: "Plan"}},
				}})
				if relay.snapshot.Config["mode"] != "plan" {
					t.Fatalf("legacy modes did not record Plan: %+v", relay.snapshot.Config)
				}
			}
			relay.snapshot.ConfigOptions = []schema.SessionConfigOption{plan, model}
			relay.snapshot.Config["model"] = "m"
			if tc.savedValue {
				relay.snapshot.Config["collaboration_mode"] = "plan"
			}
			config := core.WorkerLaunchConfig{Harness: core.HarnessKindCodex}
			if acceptedConfigForBoot(&config, relay, nil).restorePlan != core.RestorePlan {
				t.Fatal("fixture does not restore Plan")
			}
			runtimeRelayMust(t, recordRuntimeEventLocked(relay, map[string]core.RelayCommand{},
				core.RuntimeEventSessionStarted{NativeSessionID: "fresh"}, &core.WorkFacts{}))
			boot := acceptedConfigForBoot(&config, relay, nil)
			if boot.restorePlan != "" {
				t.Fatal("a stop after a fresh open without Plan restores the previous catalogue's Plan")
			}
			if boot.Model == nil || *boot.Model != "m" || core.FindSessionConfigOption(relay.snapshot.ConfigOptions, "model") == nil {
				t.Fatalf("forgetting the mode dropped the model: %+v %+v", boot.AcceptedSessionConfig, relay.snapshot.ConfigOptions)
			}
			adopted, err := transcript.MaterializedSessionFromLiveBaseline(&core.LiveSessionBaseline{State: relay.OperationalState()})
			runtimeRelayMust(t, err)
			for _, key := range core.SessionModeKeys {
				if value, ok := adopted.Configuration.Values[key]; ok {
					t.Errorf("adoption after a fresh open without Plan restores %s = %v", key, value)
				}
			}
		})
	}
}

// Codex and Kimi apply the change but return the previous catalogue.
// The prompt log reads the live mode independently of that reply.
func stalePlanAnswerSource(source string) string {
	return strings.NewReplacer(
		"elif method == 'session/set_config_option':", "elif method == 'session/set_config_option':\n        answer = options()",
		"if error is None:\n            result = {'configOptions':options()}", "if error is None:\n            result = {'configOptions':answer}",
	).Replace(source)
}

func codexPlanSource(source string) string {
	// Codex exposes an independent agent permission mode alongside Plan.
	return strings.NewReplacer(
		"'id':'mode','name':'Mode','category':'mode'", `'id':'mode','name':'Permissions','category':'mode','type':'select','currentValue':'agent',
       'options':[{'value':'agent','name':'Agent'}]},
      {'id':'collaboration_mode','name':'Collaboration'`,
		"key == 'mode'", "key == 'collaboration_mode'",
		"elif key == 'model':", "elif key == 'mode': assert value == 'agent'\n        elif key == 'model':",
	).Replace(source)
}

// A restart must honor even a mode change answered just before exit.
// The prompt waits in the relay until the next bridge is configured.
func TestPlanAcrossBridgeRestart(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		harness                              core.HarnessKind
		boot, refuse, leave, used, immediate bool
	}{
		{name: "EnterThenExit", harness: core.HarnessKindCodex, immediate: true},
		{name: "LeaveThenExit", harness: core.HarnessKindCodex, immediate: true, leave: true},
		{name: "User", harness: core.HarnessKindCodex},
		{name: "Boot", harness: core.HarnessKindCodex, boot: true},
		{name: "Leave", harness: core.HarnessKindCodex, leave: true},
		{name: "LiveRefused", harness: core.HarnessKindCodex, refuse: true},
		{name: "Refused", harness: core.HarnessKindCodex, boot: true, refuse: true},
		{name: "MissingClaude", harness: core.HarnessKindClaude},
		{name: "Used", harness: core.HarnessKindCodex, used: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			exit := filepath.Join(root, "exit")
			log := filepath.Join(root, "requests")
			key := tc.harness.PlanSelectorKey()
			source := strings.NewReplacer("__REFUSE_AUTO__", "False", "__RESUME_PLAN__", map[bool]string{true: "True", false: "False"}[tc.used],
				"def options():", fmt.Sprintf(`import os, time, threading
exit_file = %q
first = not os.path.exists(exit_file)
def crash():
    while not os.path.exists(exit_file): time.sleep(0.01)
    os._exit(1)
if first: threading.Thread(target=crash,daemon=True).start()
if first or RESUME_PLAN: session = 'original'
def record(message):
    with open(%q,'a',newline='') as f: print(message,file=f)
def options():`, exit, log),
				"if RESUME_PLAN:", "record('load ' + params['sessionId'])\n        if RESUME_PLAN:",
				"key, value = params['configId'], params['value']", fmt.Sprintf(`key, value = params['configId'], params['value']
        if key == %q and value != 'auto': record(params['sessionId'] + ' ' + value)`, key),
				"elif method == 'session/prompt':", `elif method == 'session/prompt':
        record(params['sessionId'] + ' prompt ' + mode)`,
			).Replace(sessionConfigClaudeModeSource)
			if tc.harness == core.HarnessKindCodex {
				source = codexPlanSource(source)
			}
			if tc.immediate {
				value := "plan"
				if tc.leave {
					value = "default"
				}
				source += fmt.Sprintf(`    if first and method == 'session/set_config_option' and value == %q:
        open(exit_file, 'w').close()
        os._exit(1)
`, value)
			}
			if tc.refuse {
				source = strings.Replace(source, "value == 'auto' and REFUSE_AUTO", "value == 'plan' and first", 1)
			}
			relay := sessionConfigOpenRelay(t, t.TempDir())
			defer relay.Shutdown()
			if tc.boot {
				relay.snapshot.Config[key] = "plan"
			}
			config := core.WorkerLaunchConfig{Harness: tc.harness}
			runtimeRelayMust(t, relay.AdoptLaunch(&config))
			boot := acceptedConfigForBoot(&config, relay, nil)
			spec := sessionConfigLaunch(root, sessionConfigScript(t, root, "restart.py", source), boot.AcceptedSessionConfig)
			spec.Harness = tc.harness
			spec.ResumeSession = nil
			spec.RestorePlan = boot.restorePlan
			cell := NewRelayCell(relay)
			defer cell.Close()
			owner := weak.Make(cell)
			spec.TerminalOwner = &owner
			configuration := sessionConfigurationReady
			runtime := acpFeaturesStart(spec)
			defer runtime.stop(t)
			inFlight := map[string]core.RelayCommand{}
			submit := func(id string, c core.RelayCommand) {
				refusal, err := RelayWriteResult(cell, func(r *DurableRelay) (*core.RelayProtocolError, error) {
					_, refusal, err := r.submitCommand(id, c)
					return refusal, err
				})
				if err != nil || refusal != nil {
					t.Fatalf("%v %v", err, refusal)
				}
			}
			dispatch := func() {
				claimed, err := RelayWriteResult(cell, func(r *DurableRelay) ([]core.ClaimedRelayCommand, error) { return r.ClaimPendingCommands(true) })
				if err != nil || len(claimed) != 1 {
					t.Fatalf("claims %v: %v", claimed, err)
				}
				inFlight[claimed[0].CommandID] = claimed[0].Command
				sendTestCommand(runtime.commands, acpCommand(&claimed[0]))
			}
			opened := 0
			warned := false
			question := ""
			wait := func(id string) {
				t.Helper()
				for {
					event := sessionConfigNext(t, runtime.events)
					_, err := observeAndRecord(t.Context(), cell, inFlight, event, nil, nil, &configuration, nil, &taskMonitors{}, nil, nil, nil)
					runtimeRelayMust(t, err)
					switch e := event.(type) {
					case core.RuntimeEventSessionStarted:
						opened++
						if opened == 2 {
							var want core.PlanRequirement
							if tc.refuse {
								want = core.AskPlan
							} else if !tc.used && !tc.leave {
								want = core.RestorePlan
							}
							if e.Resumed != tc.used || e.Plan != want {
								t.Errorf("replacement resumed=%v Plan=%q, want resumed=%v Plan=%q", e.Resumed, e.Plan, tc.used, want)
							}
						}
					case core.RuntimeEventElicitationRequested:
						question = planRecoveryQuestionID(t, e.Request)
						if id == "change-plan" && tc.refuse {
							return
						}
					case core.RuntimeEventElicitationResolved:
						if e.ElicitationID != id || e.Action != "accept" {
							t.Fatalf("unexpected resolution %+v", e)
						}
						return
					case core.RuntimeEventWarning:
						if e.Words != nil && strings.HasPrefix(e.Words.English(), "Could not restore Plan mode") {
							warned = true
						}
					case core.RuntimeEventSessionConfigured:
						if id == "" {
							return
						}
					case core.RuntimeEventConfigApplied:
						if e.RequestID == id {
							return
						}
					case core.RuntimeEventPromptFinished:
						if e.RequestID == id {
							return
						}
					case core.RuntimeEventCommandRejected:
						if !tc.refuse || id != "change-plan" || e.RequestID != id {
							t.Fatalf("unexpected %+v", event)
						}
					case core.RuntimeEventStopped:
						t.Fatalf("unexpected %+v", event)
					default:
					}
				}
			}
			wait("")
			if warned != (tc.refuse && tc.boot) {
				t.Fatalf("restore warning = %v", warned)
			}
			change := func(value string) {
				submit("change-"+value, core.RelayCommandSetConfig{Key: key, Value: value})
				dispatch()
				if !tc.immediate || tc.leave && value == "plan" {
					wait("change-" + value)
				}
			}
			if !tc.boot {
				change("plan")
			}
			want := "original plan\n"
			if tc.leave {
				change("default")
				want += "original default\n"
			}
			prompt := core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("queued-turn")}}
			if tc.used {
				submit("first-turn", prompt)
				dispatch()
				wait("first-turn")
				want += "original prompt plan\n"
			}
			if (question != "") != tc.refuse {
				t.Fatalf("unexpected initial question %q", question)
			}
			question = ""
			submit("queued-turn", prompt)
			if !tc.immediate {
				runtimeRelayMust(t, os.WriteFile(exit, nil, 0600))
			}
			wait("")
			if (question != "") != tc.refuse {
				t.Fatalf("unexpected replacement question %q", question)
			}
			if tc.refuse {
				claimed, err := RelayWriteResult(cell, func(r *DurableRelay) ([]core.ClaimedRelayCommand, error) { return r.ClaimPendingCommands(true) })
				if err != nil || len(claimed) != 0 {
					t.Fatalf("claims before retry: %v: %v", claimed, err)
				}
				sessionConfigAnswerRecovery(t, runtime.commands, question, planRecoveryChoice("retry"))
				wait(question)
			}
			dispatch()
			wait("queued-turn")
			if tc.used || tc.harness == core.HarnessKindClaude {
				want += "load original\n"
			}
			switch {
			case tc.used:
				want += "original prompt plan\n"
			case tc.leave:
				want += "replacement prompt default\n"
			default:
				want += "replacement plan\nreplacement prompt plan\n"
			}
			got, err := os.ReadFile(log)
			runtimeRelayMust(t, err)
			if string(got) != want {
				t.Errorf("bridge requests:\n%sWant:\n%s", got, want)
			}
		})
	}
}

// A catalogue replacement held behind a ready checkpoint barrier restates the
// mode it would wipe only when it is journaled: nothing passes the cut while
// it waits, and the replay restates the mode it then wipes.
func TestHeldOptionUpdateRestatesTheModeWhenReplayed(t *testing.T) {
	relay := holdConfigured(t, t.TempDir())
	sessionConfigObserve(t, relay, core.RelayObservationConfigurationUpdated{Key: "mode", Value: "plan"})
	cut := readyCheckpoint(relay, "held-catalogue")
	model := schema.SessionConfigOption{
		Kind: schema.SessionConfigOptionKindSelect, ID: "model", Name: "Model",
		Select: &schema.SessionConfigSelect{CurrentValue: "m", Options: []schema.SessionConfigSelectOption{{Value: "m", Name: "M"}}},
	}
	journalTestSessionUpdate(t, relay, schema.SessionUpdate{
		Kind:               schema.SessionUpdateKindConfigOptionUpdate,
		ConfigOptionUpdate: &schema.ConfigOptionUpdate{ConfigOptions: []schema.SessionConfigOption{model}},
	})
	if relay.LatestOrdinal() != cut.Ordinal {
		t.Fatalf("latest ordinal %d passed the cut %d", relay.LatestOrdinal(), cut.Ordinal)
	}
	assertProjectedModes(t, relay, projectJournal(t, relay))
	if _, err := relay.appendRelayEvent(nil, core.RelayObservationSessionRestarted{}); err != nil {
		t.Fatal(err)
	}
	events := holdJournal(t, relay)
	update := slices.IndexFunc(events, func(event core.RelayEvent) bool {
		observed, ok := event.Observation.(core.RelayObservationSessionUpdate)
		return ok && observed.Update.ConfigOptionUpdate != nil
	})
	if update < 0 || update+1 >= len(events) ||
		events[update+1].Observation != (core.RelayObservationConfigurationUpdated{Key: "mode", Value: "plan"}) {
		t.Fatalf("the replayed option update at %d is not followed by its restatement: %+v", update, events)
	}
	assertProjectedModes(t, relay, projectJournal(t, relay))
}

func TestPlanAtBootWithoutNativeContinuity(t *testing.T) {
	for _, tc := range []struct {
		name                string
		source, destination core.HarnessKind
	}{
		{"SameHarness", core.HarnessKindCodex, core.HarnessKindCodex},
		{"DifferentSelector", core.HarnessKindCopilot, core.HarnessKindCodex},
		{"DifferentValue", core.HarnessKindCodex, core.HarnessKindCopilot},
	} {
		check := func(t *testing.T, relay *DurableRelay, launch core.WorkerLaunchConfig) {
			t.Helper()
			runtimeRelayMust(t, relay.AdoptLaunch(&launch))
			boot := acceptedConfigForBoot(&launch, relay, nil)
			if boot.restorePlan != core.RestorePlan || boot.Model != nil || boot.Effort != nil {
				t.Fatalf("want only Plan at boot, got %+v", boot)
			}
		}
		t.Run("Restore/"+tc.name, func(t *testing.T) {
			var snapshot core.CanonicalSessionSnapshot
			snapshot.EventFrontierDigest = core.RelayEventGenesisDigest
			snapshot.Session.Configuration.Values = map[string]any{
				tc.source.PlanSelectorKey(): tc.source.PlanModeID(),
				"model":                     "old-model",
				"effort":                    "high",
			}
			seed, err := checkpoint.RelaySeedForRestore(&snapshot, tc.source, false, checkpoint.QueueRestorePolicyDefer)
			runtimeRelayMust(t, err)
			root := t.TempDir()
			runtimeRelayWriteSeed(t, root, seed)
			relay := rtMust(openRelayForHarness(t, root, "0123456789abcdef0123456789abcdef", "test", tc.destination, nil))
			check(t, relay, core.WorkerLaunchConfig{Harness: tc.destination})
		})
		t.Run("ParkedMove/"+tc.name, func(t *testing.T) {
			relay := sessionConfigOpenRelay(t, t.TempDir())
			runtimeRelayMust(t, relay.AdoptLaunch(&core.WorkerLaunchConfig{Harness: tc.source}))
			runtimeRelaySessionOpened(t, relay, "previous", true)
			sessionConfigObserve(t, relay, core.RelayObservationConfigurationUpdated{
				Key: tc.source.PlanSelectorKey(), Value: tc.source.PlanModeID(),
			})
			launch := core.WorkerLaunchConfig{
				Harness: tc.destination,
				ParkedMove: &core.ParkedMoveLaunch{
					OperationID:            "move",
					DiscardNativeSessionID: runtimeRelayString("previous"),
				},
			}
			check(t, relay, launch)
		})
	}
}

func TestPlanRecoveryContinueAfterNativeResumeInPlan(t *testing.T) {
	for _, tc := range []struct {
		harness           core.HarnessKind
		want              string
		staleAnswer, move bool
	}{
		{core.HarnessKindClaude, "auto", false, false},
		{core.HarnessKindCodex, "default", false, false},
		{core.HarnessKindCodex, "default", true, false},
		{core.HarnessKindKimi, "default", true, false},
		{core.HarnessKindCodex, "default", false, true},
	} {
		name := string(tc.harness) + "/" + tc.want
		if tc.move {
			name += "/Move"
		}
		if tc.staleAnswer {
			name += "/StaleAnswer"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			log := filepath.Join(root, "prompt-mode")
			// Unless testing a stale reply, refuse the first exit.
			source := strings.NewReplacer(
				"__RESUME_PLAN__", "True", "__REFUSE_AUTO__", "True",
				"value == 'auto' and REFUSE_AUTO:", "value != 'plan' and REFUSE_AUTO:\n            REFUSE_AUTO = value != 'default'",
				"Cannot set permission mode to auto", "Cannot leave Plan",
				"elif method == 'session/prompt':", fmt.Sprintf(`elif method == 'session/prompt':
        with open(%q,'a') as f: print(mode,file=f)`, log),
			).Replace(sessionConfigClaudeModeSource)
			if tc.staleAnswer {
				source = strings.Replace(source, "REFUSE_AUTO = True", "REFUSE_AUTO = False", 1)
				source = stalePlanAnswerSource(source)
			}
			if tc.harness == core.HarnessKindCodex {
				source = codexPlanSource(source)
			}
			relay := sessionConfigOpenRelay(t, t.TempDir())
			config := core.WorkerLaunchConfig{Harness: tc.harness}
			runtimeRelayMust(t, relay.AdoptLaunch(&config))
			pending := core.AskPlan
			if tc.harness == core.HarnessKindClaude {
				// When a native load regains support the old no-attempt
				// evidence must be retired before the question is answerable.
				pending = core.AskPlanUnavailable
			}
			sessionConfigObserve(t, relay, core.RelayObservationConfigurationUpdated{Key: core.PlanRecoveryID, Value: string(pending)})
			if _, refusal, err := relay.submitCommand("queued-prompt", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("queued-prompt")}}); err != nil || refusal != nil {
				t.Fatalf("submit: %v %v", err, refusal)
			}
			missingControls := tc.move
			open := func() *acpFeaturesRuntime {
				bridge := source
				if missingControls {
					bridge = strings.ReplaceAll(source, "'configOptions':options()", "'configOptions':[o for o in options() if o['id'] != 'collaboration_mode']")
				}
				boot := acceptedConfigForBoot(&config, relay, sessionConfigString("native"))
				spec := sessionConfigLaunch(root, sessionConfigScript(t, root, "continue.py", bridge), boot.AcceptedSessionConfig)
				spec.Harness, spec.RestorePlan = tc.harness, boot.restorePlan
				return acpFeaturesStart(spec)
			}
			runtime := open()
			defer func() { runtime.stop(t) }()
			inFlight := map[string]core.RelayCommand{}
			question := ""
			key := tc.harness.PlanSelectorKey()
			for {
				event := sessionConfigNext(t, runtime.events)
				runtimeRelayMust(t, recordRuntimeEventLocked(relay, inFlight, event, &core.WorkFacts{}))
				switch e := event.(type) {
				case core.RuntimeEventSessionStarted:
					if !e.Resumed || e.Plan != core.AskPlan || relay.savedPlan(tc.harness) != core.AskPlan {
						t.Fatalf("unexpected open: %+v", e)
					}
				case core.RuntimeEventElicitationRequested:
					if question != "" {
						t.Fatal("replaced the recovery question")
					}
					question = planRecoveryQuestionID(t, e.Request)
					if strings.Contains(e.Request.Message, "Move session") != missingControls {
						t.Errorf("unexpected recovery guidance %q", e.Request.Message)
					}
				case core.RuntimeEventSessionConfigured:
					if question == "" || !missingControls && relay.snapshot.Config[key] != "plan" {
						t.Fatalf("expected recovery in Plan, got %q %+v", question, relay.snapshot.Config)
					}
					answer := planRecoveryChoice("continue")
					if tc.staleAnswer {
						sessionConfigAnswerRecovery(t, runtime.commands, question, answer)
						continue
					}
					expectRefusal := func(choice string) {
						t.Helper()
						resolved := make(chan error, 1)
						sendTestCommand(runtime.commands, CommandRequestResolveElicitation{ElicitationID: question, Response: planRecoveryChoice(choice), Resolved: resolved})
						select {
						case err := <-resolved:
							if err == nil {
								t.Fatalf("accepted %s without confirming the mode", choice)
							}
							if missingControls && !strings.Contains(err.Error(), "Move session") {
								t.Errorf("missing recovery path: %v", err)
							}
						case <-time.After(10 * time.Second):
							t.Fatal("no recovery response")
						}
						claims, err := relay.ClaimPendingCommands(true)
						runtimeRelayMust(t, err)
						if len(claims) != 0 || relay.savedPlan(tc.harness) != core.AskPlan {
							t.Fatalf("unconfirmed exit released recovery: %+v", claims)
						}
					}
					expectRefusal("continue")
					if missingControls {
						expectRefusal("retry")
						// Move with Start selected carries the pending decision and
						// the queued prompt to a profile with working Plan controls.
						relay = moveHeldPlanSession(t, relay)
						runtime.stop(t)
						missingControls, question = false, ""
						runtime = open()
						continue
					}
					sessionConfigAnswerRecovery(t, runtime.commands, question, answer)
				case core.RuntimeEventElicitationResolved:
					if e.ElicitationID != question || e.Action != "accept" || relay.savedPlan(tc.harness) != "" {
						t.Fatalf("unexpected resolution %+v, config %+v", e, relay.snapshot.Config)
					}
					claims, err := relay.ClaimPendingCommands(true)
					runtimeRelayMust(t, err)
					if len(claims) != 1 || claims[0].CommandID != "queued-prompt" {
						t.Fatalf("claims after Continue: %+v", claims)
					}
					inFlight["queued-prompt"] = claims[0].Command
					sendTestCommand(runtime.commands, acpCommand(&claims[0]))
				case core.RuntimeEventPromptFinished:
					got, err := os.ReadFile(log)
					runtimeRelayMust(t, err)
					if strings.TrimSpace(string(got)) != tc.want {
						t.Fatalf("prompt mode %q, want %q", got, tc.want)
					}
					return
				case core.RuntimeEventStopped, core.RuntimeEventCommandRejected:
					t.Fatalf("unexpected event: %+v", event)
				default:
				}
			}
		})
	}
}

func moveHeldPlanSession(t *testing.T, relay *DurableRelay) *DurableRelay {
	t.Helper()
	// The scripted Codex bridge does not report native goal inventory.
	relay.snapshot.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
	relay.setAcpReady(true)
	if !relay.safeToMove(core.HarnessKindCodex, core.MovePurposeManual, nil, nil) {
		ctx := core.NewMoveIdleContext(core.HarnessKindCodex, core.MovePurposeManual)
		state := relay.OperationalState()
		t.Fatalf("manual Move blocked: %v", state.IdleFor(&ctx).Reasons())
	}
	snapshot, err := transcript.CanonicalSessionFromMaterialized(projectJournal(t, relay))
	runtimeRelayMust(t, err)
	seed, err := checkpoint.RelaySeedForRestore(&snapshot, core.HarnessKindCodex, true, checkpoint.QueueRestorePolicyRestore)
	runtimeRelayMust(t, err)
	journal := t.TempDir()
	runtimeRelayWriteSeed(t, journal, seed)
	moved := sessionConfigOpenRelay(t, journal)
	rtNoClaims(t, moved)
	return moved
}

func TestPlanRecoveryWithoutExitControl(t *testing.T) {
	for _, tc := range []struct {
		name             string
		harness          core.HarnessKind
		restart, applied bool
		wantLog          string
	}{
		{"MissingSelector", core.HarnessKindCodex, false, false, "prompt default\n"},
		{"MissingSelectorResume", core.HarnessKindCodex, true, false, "load replacement\nprompt default\n"},
		{"LegacyDefault", core.HarnessKindKimi, false, false, "load native\nprompt default\n"},
		{"AppliedThenOmitted", core.HarnessKindCodex, false, true, "set plan\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, journal := t.TempDir(), t.TempDir()
			log := filepath.Join(root, "requests")
			source := strings.NewReplacer(
				"__REFUSE_AUTO__", "False", "__RESUME_PLAN__", "True",
				"mode = 'plan'", "mode = 'default'",
				"if method == 'initialize':", fmt.Sprintf(`def record(message):
        with open(%q,'a',newline='') as f: print(message,file=f)
    if method == 'session/load': record('load ' + params['sessionId'])
    if method == 'session/set_mode': record('set ' + params['modeId'])
    if method == 'session/set_config_option' and params["configId"] in ("mode","collaboration_mode") and params["value"] != "agent":
        record('set ' + params['value'])
    if method == 'session/prompt': record('prompt ' + mode)
    if method == 'initialize':`, log),
			).Replace(sessionConfigClaudeModeSource)
			config := core.WorkerLaunchConfig{Harness: tc.harness}
			relay := sessionConfigOpenRelay(t, journal)
			if tc.harness == core.HarnessKindKimi {
				source = strings.ReplaceAll(source, "'configOptions':options(),'modes':modes()", "'modes':{'currentModeId':mode,'availableModes':[]}")
				config.NativeSessionID = sessionConfigString("native")
			} else {
				source = codexPlanSource(strings.ReplaceAll(source, ",'modes':modes()", ""))
				// Only the negative control offers entry. Its successful RPC
				// changes the live mode but omits the selector from the reply.
				condition := "False"
				if tc.applied {
					condition = "mode != 'plan'"
					source = strings.Replace(source, "['default','acceptEdits','plan','auto']", "['other','plan']", 1)
					source = strings.Replace(source, "model, mode = 'default', 'default'", "model, mode = 'default', 'other'", 1)
				}
				source = strings.ReplaceAll(source, "'configOptions':options()", "'configOptions':[o for o in options() if o['id'] != 'collaboration_mode' or "+condition+"]")
			}
			runtimeRelayMust(t, relay.AdoptLaunch(&config))
			if tc.harness == core.HarnessKindKimi {
				sessionConfigObserve(t, relay, core.RelayObservationConfigurationUpdated{Key: core.PlanRecoveryID, Value: string(core.AskPlan)})
			}
			script := sessionConfigScript(t, root, "no-exit.py", source)
			submit := func(id string, command core.RelayCommand) {
				t.Helper()
				if _, refusal, err := relay.submitCommand(id, command); err != nil || refusal != nil {
					t.Fatalf("submit %s: %v %v", id, err, refusal)
				}
			}
			prompt := core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("queued-turn")}}
			if tc.harness == core.HarnessKindKimi {
				submit("queued-turn", prompt)
			}
			run := func(stopAtQuestion bool) {
				t.Helper()
				resume := selectResumeSession(&config, relay)
				boot := acceptedConfigForBoot(&config, relay, resume)
				spec := sessionConfigLaunch(root, script, boot.AcceptedSessionConfig)
				spec.Harness, spec.ResumeSession, spec.RestorePlan = tc.harness, resume, boot.restorePlan
				runtime := acpFeaturesStart(spec)
				defer runtime.stop(t)
				inFlight := map[string]core.RelayCommand{}
				claim := func(id string) {
					t.Helper()
					claims, err := relay.ClaimPendingCommands(true)
					runtimeRelayMust(t, err)
					if id == "" && len(claims) == 0 {
						return
					}
					if id == "" || len(claims) != 1 || claims[0].CommandID != id {
						t.Fatalf("expected claim %q, got %+v", id, claims)
					}
					inFlight[id] = claims[0].Command
					sendTestCommand(runtime.commands, acpCommand(&claims[0]))
				}
				question := ""
				initial := true
				for {
					event := sessionConfigNext(t, runtime.events)
					runtimeRelayMust(t, recordRuntimeEventLocked(relay, inFlight, event, &core.WorkFacts{}))
					switch e := event.(type) {
					case core.RuntimeEventSessionStarted:
						if e.Resumed != (resume != nil) || e.Resumed && e.NativeSessionID != *resume {
							t.Fatalf("unexpected open %+v", e)
						}
						continue
					case core.RuntimeEventSessionConfigured:
						if !initial { // A failed switch may publish a new catalogue.
							continue
						}
						initial = false
						if resume == nil {
							submit("enter-plan", core.RelayCommandSetConfig{Key: "collaboration_mode", Value: "plan"})
							claim("enter-plan")
							submit("queued-turn", prompt)
							continue
						}
						if question == "" {
							t.Fatal("missing recovery on load")
						}
					case core.RuntimeEventElicitationRequested:
						question = planRecoveryQuestionID(t, e.Request)
						if resume != nil { // Wait for load configuration.
							continue
						}
					case core.RuntimeEventCommandRejected:
						if e.RequestID != "enter-plan" {
							t.Fatalf("unexpected rejection %+v", e)
						}
						continue
					case core.RuntimeEventElicitationResolved:
						if e.ElicitationID != question || relay.savedPlan(tc.harness) != "" {
							t.Fatalf("unexpected resolution %+v", e)
						}
						claim("queued-turn")
						continue
					case core.RuntimeEventPromptFinished:
						if e.RequestID != "queued-turn" {
							t.Fatalf("unexpected prompt %+v", e)
						}
						claim("")
						return
					case core.RuntimeEventStopped:
						t.Fatal("bridge stopped")
					default:
						continue
					}
					claim("")
					want := core.AskPlanUnavailable
					if tc.applied || tc.harness == core.HarnessKindKimi {
						want = core.AskPlan
					}
					if got := relay.savedPlan(tc.harness); got != want {
						t.Errorf("pending Plan = %q, want %q", got, want)
					}
					if stopAtQuestion {
						return
					}
					if tc.applied {
						resolved := make(chan error, 1)
						sendTestCommand(runtime.commands, CommandRequestResolveElicitation{ElicitationID: question, Response: planRecoveryChoice("continue"), Resolved: resolved})
						select {
						case err := <-resolved:
							if err == nil || relay.savedPlan(tc.harness) != core.AskPlan {
								t.Fatalf("unconfirmed exit cleared recovery: %v", err)
							}
						case <-time.After(10 * time.Second):
							t.Fatal("no recovery response")
						}
						claim("")
						return
					}
					sessionConfigAnswerRecovery(t, runtime.commands, question, planRecoveryChoice("continue"))
				}
			}
			if tc.restart {
				run(true)
				relay.Shutdown()
				relay = sessionConfigOpenRelay(t, journal)
				if relay.savedPlan(tc.harness) != core.AskPlanUnavailable {
					t.Error("journal lost no-attempt evidence")
				}
			}
			run(false)
			got, err := os.ReadFile(log)
			runtimeRelayMust(t, err)
			if string(got) != tc.wantLog {
				t.Fatalf("bridge requests %q, want %q", got, tc.wantLog)
			}
		})
	}
}

func TestReopenPreFoldedPlanWithIncompleteSelector(t *testing.T) {
	const harness = core.HarnessKindClaude
	selector := planSelector("mode", "default")
	selector.Select.Options = []schema.SessionConfigSelectOption{{Value: "default", Name: "Default"}}
	modeList := []schema.SessionMode{{ID: "default", Name: "Default"}, {ID: "plan", Name: "Plan"}}
	modes := func(current string) *schema.SessionModeState {
		return &schema.SessionModeState{CurrentModeID: schema.SessionModeId(current), AvailableModes: modeList}
	}
	currentModeUpdate := func(mode string) core.RelayObservation {
		return core.RelayObservationSessionUpdate{Update: schema.SessionUpdate{
			Kind:              schema.SessionUpdateKindCurrentModeUpdate,
			CurrentModeUpdate: &schema.CurrentModeUpdate{CurrentModeID: schema.SessionModeId(mode)},
		}}
	}
	check := func(t *testing.T, relay *DurableRelay, stage, want string, requirement core.PlanRequirement) {
		t.Helper()
		if got := relay.savedPlan(harness); got != requirement {
			t.Errorf("%s: saved Plan = %q, want %q", stage, got, requirement)
		}
		if got, ok := relay.snapshot.ConfigInUse("mode"); got != want || ok != (want != "") {
			t.Errorf("%s: mode in use = %q (%t), want %q", stage, got, ok, want)
		}
		state := relay.OperationalState()
		adopted, err := transcript.MaterializedSessionFromLiveBaseline(&core.LiveSessionBaseline{State: state})
		runtimeRelayMust(t, err)
		if got, ok := adopted.Configuration.Values["mode"].(string); got != want || ok != (want != "") {
			t.Errorf("%s: baseline mode = %q (%t), want %q", stage, got, ok, want)
		}
		active := want == "plan"
		facts := core.AcpSessionFactsFromOperational(harness, state.Config, state.ConfigOptions, state.Modes)
		if facts.PlanModeActive() != active {
			t.Errorf("%s: ACP facts Plan active = %t", stage, facts.PlanModeActive())
		}
		surface := core.AcpSessionSurfaceFromConfiguration(adopted.Configuration.Values)
		surface.SetHarnessKind(harness)
		surface.SetConfigOptions(state.ConfigOptions)
		surface.AdoptOperationalModes(state.Config, state.Modes)
		if surface.PlanModeActive() != active {
			t.Errorf("%s: adopted Plan active = %t", stage, surface.PlanModeActive())
		}
		surface.SetHarnessKind(harness)
		if surface.PlanModeActive() != active {
			t.Errorf("%s: refreshed Plan active = %t", stage, surface.PlanModeActive())
		}
	}
	for _, tc := range []struct {
		name  string
		first core.RelayObservation
	}{
		{"SessionModesConfiguredPlan", core.RelayObservationSessionModesConfigured{Modes: modes("plan")}},
		{"SessionModesConfiguredDefault", core.RelayObservationSessionModesConfigured{Modes: modes("default")}},
		{"CurrentModePlan", currentModeUpdate("plan")},
		{"CurrentModeDefault", currentModeUpdate("default")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			relay := sessionConfigOpenRelay(t, root)
			runtimeRelayTestsSubmit(t, relay, "active-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("active")}})
			runtimeRelayTestsSubmit(t, relay, "queued-turn", core.RelayCommandPrompt{Prompt: []schema.ContentBlock{acpFeaturesText("queued")}})
			// Write the old fold directly. No mode command receipt survives to replay.
			relay.snapshot.Config["mode"] = "plan"
			relay.snapshot.ConfigOptions = []schema.SessionConfigOption{selector}
			relay.snapshot.Modes = modes("plan")
			runtimeRelayMust(t, relay.persistSnapshot())
			relay.Shutdown()
			relay = sessionConfigOpenRelay(t, root)
			if q := relay.snapshot.QueuedPrompts; len(q) != 1 || q[0].CommandID != "queued-turn" {
				t.Fatalf("reopened queue = %+v", q)
			}
			oldSelector := relay.snapshot.ConfigOptions
			check(t, relay, "reopen", "plan", core.RestorePlan)
			if oldSelector[0].Select.CurrentValue != "default" {
				t.Fatalf("reopened selector = %q, want default", oldSelector[0].Select.CurrentValue)
			}
			sessionConfigObserve(t, relay, tc.first)
			check(t, relay, "first event", "plan", core.RestorePlan)
			if oldSelector[0].Select.CurrentValue != "default" || relay.snapshot.ConfigOptions[0].Select.CurrentValue != "plan" {
				t.Errorf("first event selector = %q, old selector = %q; want a copied plan selector and unchanged default", relay.snapshot.ConfigOptions[0].Select.CurrentValue, oldSelector[0].Select.CurrentValue)
			}

			sessionConfigObserve(t, relay, core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{selector}})
			check(t, relay, "replacement", "default", "")
			sessionConfigObserve(t, relay, currentModeUpdate("plan"))
			check(t, relay, "stale Plan after replacement", "default", "")
			sessionConfigObserve(t, relay, core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}})
			check(t, relay, "drop", "", "")
		})
	}
}
