package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// scriptedContainer is the container a preflight finds under a session's name.
type scriptedContainer struct {
	// status is the engine's state: "running" or "exited".
	status string
	// owner is the session its ownership label names.
	owner string
}

// repairProbeExecutor answers a preflight's commands from a script and counts
// them by purpose. A nil container is a bare target.
type repairProbeExecutor struct {
	core.ProcessExecutor
	name      string
	container *scriptedContainer
	absent    bool
	// oldWorker: the installed worker has no liveness command (status 78).
	oldWorker          bool
	liveness, recovery string
	stagingAttempts    int
	calls              int
	purposes           map[string]int
}

// RunStagedControlCommand yields before trying to stage even if preparation fails.
func (e *repairProbeExecutor) YieldAdmissionIfResumable() bool {
	e.stagingAttempts++
	return false
}

func (e *repairProbeExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	e.calls++
	if e.purposes == nil {
		e.purposes = map[string]int{}
	}
	e.purposes[cmd.Purpose]++
	var answer string
	switch cmd.Purpose {
	case "check for Mjolnir session container":
		answer = string(podmanTestListing(e.name, e.container.owner, e.container.status))
	case "probe Mjolnir worker daemon liveness":
		if e.oldWorker {
			return core.CommandOutput{Status: 78}, nil
		}
		answer = "alive"
		if e.absent {
			answer = "dead"
		}
		if e.liveness != "" {
			answer = e.liveness
		}
	case "probe retained environment directory":
		answer = "present"
		if e.absent {
			answer = "absent"
		}
	case "probe Mjolnir worker root":
		answer = "recoverable"
		if e.absent {
			answer = "absent"
		}
		if e.recovery != "" {
			answer = e.recovery
		}
	}
	return core.CommandOutput{Stdout: []byte(answer)}, nil
}

// unexpected lists the commands that ran although the scenario allows only the allowed purposes.
func (e *repairProbeExecutor) unexpected(allowed ...string) []string {
	var found []string
	for purpose := range e.purposes {
		if !slices.Contains(allowed, purpose) {
			found = append(found, purpose)
		}
	}
	return found
}

func TestResumePreflightProbesOnlyChangedPlacement(t *testing.T) {
	const child = "MJ_TEST_REPAIR_WEB_PREFLIGHT"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(serverRuntimeTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	checkout, _, _ := controller.CheckoutWithNetworkRemote(t)
	config, state, id := phoneRawMirrorSession(t, checkout, controller.FixtureFetchURL, true)
	session := *state.Sessions.GetShared(id)
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	session.State = core.SessionStateError
	workerRoot := filepath.Join(t.TempDir(), id)
	if err := os.Mkdir(workerRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	// Local Windows answers liveness without invoking the executor when
	// the worker binary is absent. Only its presence matters here.
	if err := os.WriteFile(targets.WindowsTarget{}.WorkerBinary(workerRoot), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	state.Sessions.Insert(id, session)
	e := new(repairProbeExecutor)
	for _, profile := range []*string{nil, &session.LastProfile} {
		result := runResumePreflightWithExecutor(t.Context(), config, state, id, profile, session.TargetTemplateID, false, e)
		if _, ok := result.Value.(server.PreflightResumeReady); !ok || e.calls != 0 {
			t.Fatalf("unchanged: %#v, commands=%d", result, e.calls)
		}
	}
	// Resume refuses a turned-off target before it looks at the session's
	// environment, so the preflight says so without probing it (#3265).
	turnedOff := config
	turnedOff.DisabledTargets = map[string]struct{}{session.TargetTemplateID: {}}
	result := runResumePreflightWithExecutor(t.Context(), turnedOff, state, id, nil, session.TargetTemplateID, false, e)
	if off, ok := result.Value.(server.PreflightResumeUnavailable); !ok || e.calls != 0 || !strings.Contains(off.Words.English(), "is turned off") {
		t.Fatalf("turned off: %#v, commands=%d", result, e.calls)
	}
	other := "other"
	result = runResumePreflightWithExecutor(t.Context(), config, state, id, &other, session.TargetTemplateID, false, e)
	unavailable, ok := result.Value.(server.PreflightResumeUnavailable)
	if !ok || e.calls == 0 {
		t.Fatalf("changed: %#v, commands=%d", result, e.calls)
	}
	if spanish := unavailable.Words.In(l10n.For("es")); !strings.Contains(spanish, "perfil "+session.LastProfile+" en el destino "+session.TargetTemplateID) {
		t.Fatalf("Spanish refusal = %q", spanish)
	}

	// Local bare and Podman cross OS boundaries on Windows. Admission
	// refuses these changes before either surface can probe the source.
	checkCrossOS := func(profile *string, target string, tui, web *repairProbeExecutor) bool {
		t.Helper()
		if !core.ThisMachineOS().IsWindows() || target == session.TargetTemplateID {
			return false
		}
		c := controller.Controller{Config: config, State: state}
		_, err := c.PreflightResumeRepositorySources(context.Background(), id, profile, target, tui)
		result := runResumePreflightWithExecutor(t.Context(), config, state, id, profile, target, false, web)
		if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || !strings.Contains(refusal.Message(), "#1957") || tui.calls != 0 {
			t.Errorf("TUI target %s: %v, commands=%d", target, err, tui.calls)
		}
		if refusal, ok := result.Value.(server.PreflightResumeUnavailable); !ok || !strings.Contains(refusal.Words.English(), "#1957") || web.calls != 0 {
			t.Errorf("web target %s: %#v, commands=%d", target, result, web.calls)
		}
		return true
	}

	// A changed profile and target on a conversion plan reaches both the
	// placement rule and the repository check; they share one classification.
	// Local Windows checks checkout directories directly, so keep the real
	// filesystem in sync with the scripted directory answers.
	missingCheckout := filepath.Join(t.TempDir(), "missing")
	session.ProjectDirectory = &missingCheckout
	state.Sessions.Insert(id, session)
	absent := &repairProbeExecutor{absent: true}
	if !checkCrossOS(&other, "podman", &repairProbeExecutor{absent: true}, absent) {
		runResumePreflightWithExecutor(t.Context(), config, state, id, &other, "podman", false, absent)
		// The initial checkout check found nothing. Only a single lifecycle
		// classification should run across the refusal and source checks.
		if count := absent.purposes["probe Mjolnir worker daemon liveness"]; count != 1 {
			t.Errorf("expected one bare-target classification, got %v", absent.purposes)
		}
	}

	// A container refusal must never enter the container.
	name, err := core.ResourceName(id)
	resumeMust(t, err)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	session.TargetTemplateID = "podman"
	session.ProjectDirectory = nil
	state.Sessions.Insert(id, session)
	c := controller.Controller{Config: config, State: state}
	want := "Resume repairs the existing environment. Resume with profile " + session.LastProfile + " on target podman, then use Move to change them."
	host := []string{"check for Mjolnir session container"}
	for _, tc := range []struct {
		name      string
		container scriptedContainer
		absent    bool
		refused   bool
		allowed   []string
	}{
		{"stopped", scriptedContainer{"exited", id}, false, true, host},
		{"running, checkout present", scriptedContainer{"running", id}, false, true, host},
		{"running, checkout missing", scriptedContainer{"running", id}, true, true, host},
		{"foreign, stopped", scriptedContainer{"exited", "another-session"}, false, false, host},
		{"foreign, running", scriptedContainer{"running", "another-session"}, false, false, host},
	} {
		for _, change := range []struct {
			profile *string
			target  string
		}{{&other, "podman"}, {nil, "local-bare"}} {
			tui := &repairProbeExecutor{name: name, container: &tc.container, absent: tc.absent}
			web := &repairProbeExecutor{name: name, container: &tc.container, absent: tc.absent}
			if checkCrossOS(change.profile, change.target, tui, web) {
				continue
			}
			_, err := c.PreflightResumeRepositorySources(context.Background(), id, change.profile, change.target, tui)
			result := runResumePreflightWithExecutor(t.Context(), config, state, id, change.profile, change.target, false, web)
			if tc.refused {
				if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Message() != want {
					t.Errorf("%s, TUI target %s: %v", tc.name, change.target, err)
				}
				if refusal, ok := result.Value.(server.PreflightResumeUnavailable); !ok || refusal.Words.In(l10n.For("en")) != want {
					t.Errorf("%s, web target %s: %#v", tc.name, change.target, result)
				}
			} else {
				if err != nil {
					t.Errorf("%s, TUI target %s refused: %v", tc.name, change.target, err)
				}
				if _, ok := result.Value.(server.PreflightResumeReady); !ok {
					t.Errorf("%s, web target %s refused: %#v", tc.name, change.target, result)
				}
			}
			for surface, probe := range map[string]*repairProbeExecutor{"TUI": tui, "web": web} {
				if extra := probe.unexpected(tc.allowed...); len(extra) != 0 {
					t.Errorf("%s, %s target %s ran %v beyond %v", tc.name, surface, change.target, extra, tc.allowed)
				}
			}
		}
	}

	// A bare target's old worker answers liveness 78 and still holds the
	// environment, so the changed placement is refused without asking.
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	retained := filepath.Join(workerRoot, session.Project.Bundle.Primary().Destination)
	if err := os.MkdirAll(retained, 0o755); err != nil {
		t.Fatal(err)
	}
	session.TargetTemplateID = "local-bare"
	state.Sessions.Insert(id, session)
	c = controller.Controller{Config: config, State: state}
	bare := []string{"probe retained target before Restart", "probe retained environment directory", "probe Mjolnir worker root"}
	for _, change := range []struct {
		profile *string
		target  string
	}{{&other, "local-bare"}, {nil, "podman"}} {
		tui, web := &repairProbeExecutor{oldWorker: true}, &repairProbeExecutor{oldWorker: true}
		if checkCrossOS(change.profile, change.target, tui, web) {
			continue
		}
		_, err := c.PreflightResumeRepositorySources(context.Background(), id, change.profile, change.target, tui)
		result := runResumePreflightWithExecutor(t.Context(), config, state, id, change.profile, change.target, false, web)
		if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || !strings.HasPrefix(refusal.Message(), "Resume repairs the existing environment.") {
			t.Errorf("old worker, TUI target %s: %v", change.target, err)
		}
		if _, ok := result.Value.(server.PreflightResumeUnavailable); !ok {
			t.Errorf("old worker, web target %s: %#v", change.target, result)
		}
		for surface, probe := range map[string]*repairProbeExecutor{"TUI": tui, "web": web} {
			if extra := probe.unexpected(bare...); len(extra) != 0 {
				t.Errorf("old worker, %s target %s ran %v beyond %v", surface, change.target, extra, bare)
			}
		}
	}

	if err := os.Remove(retained); err != nil {
		t.Fatal(err)
	}
	const probeLive = "probe Mjolnir worker daemon liveness"
	bare = append(bare, probeLive)
	want = "Resume repairs the existing environment. Resume with profile " + session.LastProfile + " on target local-bare, then use Move to change them."
	for _, tc := range []struct {
		name, recovery, liveness string
		refused                  bool
	}{
		{"old worker with retained relay", "recoverable", "", true},
		{"old worker with partial checkout", "checkout-partial", "", true},
		{"live worker", "absent", "alive", true},
		{"starting worker", "absent", "starting", true},
		{"old worker without retention", "absent", "", false},
	} {
		newProbe := func() *repairProbeExecutor {
			return &repairProbeExecutor{absent: true, oldWorker: tc.liveness == "", liveness: tc.liveness, recovery: tc.recovery}
		}
		tui, web := newProbe(), newProbe()
		resultTUI, err := c.PreflightResumeRepositorySources(t.Context(), id, &other, "local-bare", tui)
		result := runResumePreflightWithExecutor(t.Context(), config, state, id, &other, "local-bare", false, web)
		if tc.refused {
			if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Message() != want {
				t.Errorf("%s, TUI: %v", tc.name, err)
			}
			if refusal, ok := result.Value.(server.PreflightResumeUnavailable); !ok || refusal.Words.English() != want {
				t.Errorf("%s, web: %#v", tc.name, result)
			}
		} else {
			if _, ok := resultTUI.(core.ResumeRepositorySourcePreflightReady); err != nil || !ok {
				t.Errorf("%s, TUI: %#v, %v", tc.name, resultTUI, err)
			}
			if _, ok := result.Value.(server.PreflightResumeReady); !ok {
				t.Errorf("%s, web: %#v", tc.name, result)
			}
		}
		for surface, probe := range map[string]*repairProbeExecutor{"TUI": tui, "web": web} {
			count := probe.purposes[probeLive]
			if probe.stagingAttempts != 0 || count > 1 || (!tc.refused && count != 1) || len(probe.unexpected(bare...)) != 0 {
				t.Errorf("%s, %s: staging attempts=%d, commands=%v", tc.name, surface, probe.stagingAttempts, probe.purposes)
			}
		}
	}
	refusalOnly := &repairProbeExecutor{oldWorker: true, absent: true}
	if _, err := c.PreflightResumeRepair(t.Context(), id, &other, "local-bare", refusalOnly); err != nil || refusalOnly.stagingAttempts != 0 || refusalOnly.purposes[probeLive] > 1 || len(refusalOnly.unexpected(bare...)) != 0 {
		t.Errorf("missing bare checkout, refusal only: %v, staging attempts=%d, commands=%v", err, refusalOnly.stagingAttempts, refusalOnly.purposes)
	}
	missing := &repairProbeExecutor{oldWorker: true, absent: true}
	resultTUI, err := c.PreflightResumeRepositorySources(context.Background(), id, nil, "local-bare", missing)
	ready, ok := resultTUI.(core.ResumeRepositorySourcePreflightReady)
	if err != nil || !ok || ready.Value.CheckpointSha256 != "" || len(ready.Value.Repositories) != 0 || missing.stagingAttempts != 0 || missing.purposes[probeLive] > 1 || len(missing.unexpected(bare...)) != 0 {
		t.Errorf("missing bare checkout with old worker: %#v, %v, staging attempts=%d, commands=%v", resultTUI, err, missing.stagingAttempts, missing.purposes)
	}
}
