package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type repairProbeExecutor struct {
	core.ProcessExecutor
	sessionID string
	calls     int
	absent    bool
	purposes  map[string]int
}

func (e *repairProbeExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	e.calls++
	if e.purposes == nil {
		e.purposes = map[string]int{}
	}
	e.purposes[cmd.Purpose]++
	var answer string
	switch cmd.Purpose {
	case "inspect Mjolnir session container":
		answer = fmt.Sprintf(`[{"Config":{"Labels":{"dev.mj.managed":"true","dev.mj.session":%q}},"State":{"Status":"exited","Running":false}}]`, e.sessionID)
	case "probe Mjolnir worker daemon liveness":
		if e.sessionID != "" {
			return core.CommandOutput{Status: 125}, nil
		}
		answer = "alive"
		if e.absent {
			answer = "dead"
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
	}
	return core.CommandOutput{Stdout: []byte(answer)}, nil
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
	session.State = core.SessionStateError
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), id)}
	state.Sessions.Insert(id, session)
	e := new(repairProbeExecutor)
	for _, profile := range []*string{nil, &session.LastProfile} {
		result := runResumePreflightWithExecutor(config, state, id, profile, session.TargetTemplateID, e)
		if _, ok := result.Value.(server.PreflightResumeReady); !ok || e.calls != 0 {
			t.Fatalf("unchanged: %#v, commands=%d", result, e.calls)
		}
	}
	other := "other"
	result := runResumePreflightWithExecutor(config, state, id, &other, session.TargetTemplateID, e)
	unavailable, ok := result.Value.(server.PreflightResumeUnavailable)
	if !ok || e.calls == 0 {
		t.Fatalf("changed: %#v, commands=%d", result, e.calls)
	}
	if spanish := unavailable.Words.In(l10n.For("es")); !strings.Contains(spanish, "perfil "+session.LastProfile+" en el destino "+session.TargetTemplateID) {
		t.Fatalf("Spanish refusal = %q", spanish)
	}

	// A changed profile and target on a conversion plan reaches both the
	// placement rule and the repository check; the environment is probed once.
	absent := &repairProbeExecutor{absent: true}
	runResumePreflightWithExecutor(config, state, id, &other, "podman", absent)
	if absent.calls == 0 {
		t.Fatal("absent environment: no probe ran")
	}
	for purpose, count := range absent.purposes {
		if strings.HasPrefix(purpose, "probe ") && count > 1 {
			t.Fatalf("%q ran %d times in one preflight: %v", purpose, count, absent.purposes)
		}
	}

	// A stopped container must stay stopped while the picker is open.
	session.Target = core.TargetLocatorLocalPodman{ContainerID: id, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	session.TargetTemplateID = "podman"
	session.ProjectDirectory = nil
	state.Sessions.Insert(id, session)
	c := controller.Controller{Config: config, State: state}
	want := "Resume repairs the existing environment. Resume with profile " + session.LastProfile + " on target podman, then use Move to change them."
	for _, tc := range []struct {
		profile *string
		target  string
	}{{&other, "podman"}, {nil, "local-bare"}} {
		tui, web := &repairProbeExecutor{sessionID: id}, &repairProbeExecutor{sessionID: id}
		_, err := c.PreflightResumeRepositorySources(context.Background(), id, tc.profile, tc.target, tui)
		if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Message() != want {
			t.Errorf("TUI target %s: %v", tc.target, err)
		}
		result := runResumePreflightWithExecutor(config, state, id, tc.profile, tc.target, web)
		if refusal, ok := result.Value.(server.PreflightResumeUnavailable); !ok || refusal.Words.In(l10n.For("en")) != want {
			t.Errorf("web target %s: %#v", tc.target, result)
		}
		for surface, probe := range map[string]*repairProbeExecutor{"TUI": tui, "web": web} {
			if probe.calls != 2 || probe.purposes["probe Mjolnir worker daemon liveness"] != 1 || probe.purposes["check for Mjolnir session container"] != 1 {
				t.Errorf("%s target %s: expected only existence and liveness checks, got %v", surface, tc.target, probe.purposes)
			}
		}
	}
}
