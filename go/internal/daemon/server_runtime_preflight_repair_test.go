package daemon

import (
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
	calls    int
	absent   bool
	purposes map[string]int
}

func (e *repairProbeExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	e.calls++
	if e.purposes == nil {
		e.purposes = map[string]int{}
	}
	e.purposes[cmd.Purpose]++
	var answer string
	switch cmd.Purpose {
	case "probe Mjolnir worker daemon liveness":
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
}
