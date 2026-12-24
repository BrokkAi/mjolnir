//go:build windows

package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

type localRecoveryFixture struct {
	core.CancellableProcessExecutor
	gate            *core.RecoveryGate
	session         string
	probes, digests int
	restarted       bool
	alwaysAlive     bool
	responses       []string
}

// fenceCommand answers the launch control commands of a local worker with the
// functions that worker runs, on the root itself.
func fenceCommand(command *core.CommandSpec, input []byte) (core.CommandOutput, bool, error) {
	if len(command.Args) < 2 || command.Args[0] != "worker" {
		return core.CommandOutput{}, false, nil
	}
	flags := map[string]string{}
	for i := 2; i+1 < len(command.Args); i += 2 {
		flags[command.Args[i]] = command.Args[i+1]
	}
	revision := func() (uint64, error) { return strconv.ParseUint(flags["--expected-revision"], 10, 64) }
	var result worker.LaunchResult
	var err error
	switch command.Args[1] {
	case "build-id":
		return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, true, nil
	case "read-launch":
		record, err := worker.ReadLaunchRecord(flags["--root"])
		if err != nil {
			return core.CommandOutput{}, true, err
		}
		body, err := json.Marshal(record)
		return core.CommandOutput{Stdout: body}, true, err
	case "finish-cutover":
		result, err = worker.FinishCutover(flags["--root"])
	case "revoke-launch":
		var expected uint64
		if expected, err = revision(); err == nil {
			result, err = worker.RevokeLaunch(flags["--root"], expected, worker.LaunchState(flags["--expected-state"]), flags["--operation-id"])
		}
	case "publish-launch":
		var expected uint64
		if expected, err = revision(); err == nil {
			result, err = worker.PublishSettingsLaunch(flags["--root"], expected, worker.LaunchState(flags["--expected-state"]),
				flags["--operation-id"], flags["--build-id"], input, flags["--settings-digest"])
		}
	default:
		return core.CommandOutput{}, false, nil
	}
	return core.CommandOutput{Stdout: []byte(result)}, true, err
}

func (e *localRecoveryFixture) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	body, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	output, known, err := fenceCommand(command, body)
	if !known {
		return core.CommandOutput{}, fmt.Errorf("unexpected local recovery command with input %q", command.Args)
	}
	return output, err
}

func (e *localRecoveryFixture) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if output, known, err := fenceCommand(command, nil); known {
		return output, err
	}
	switch command.Purpose {
	case "probe Mjolnir worker daemon liveness":
		e.probes++
		if len(e.responses) >= e.probes {
			answer := e.responses[e.probes-1]
			if answer == "error" {
				return core.CommandOutput{}, errors.New("test liveness unavailable")
			}
			return core.CommandOutput{Stdout: []byte(answer + "\n")}, nil
		}
		if e.alwaysAlive {
			return core.CommandOutput{Stdout: []byte("alive\n")}, nil
		}
		return core.CommandOutput{Stdout: []byte("dead\n")}, nil
	case "test local installed digest":
		e.digests++
		attempt, refusal := e.gate.TryStart(e.session, core.BackgroundWorkRelayRecovery)
		if refusal != nil {
			return core.CommandOutput{}, errors.New("digest read held admission")
		}
		defer attempt.Release()
		admission := attempt.Admission()
		defer admission.Release()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		owner, err := store.WorkerPermitAcquire(ctx, e.session, admission)
		if err != nil {
			return core.CommandOutput{}, fmt.Errorf("digest read held permit: %w", err)
		}
		owner.Release()
		return core.CommandOutput{Stdout: []byte("old")}, nil
	case "start detached Mjolnir worker":
		e.restarted = true
		return core.CommandOutput{}, nil
	default:
		return core.CommandOutput{}, fmt.Errorf("unexpected local recovery command %q", command.Purpose)
	}
}

func TestLocalWindowsRecoveryPreparesOutsidePermit(t *testing.T) {
	const marker = "MJ_TEST_LOCAL_WINDOWS_RECOVERY"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	root := filepath.Join(t.TempDir(), "workers", id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	oldImage := filepath.Join(t.TempDir(), "old-worker.exe")
	if err := os.WriteFile(oldImage, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(oldImage, filepath.Join(root, "hel.exe")); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "worker.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", source)
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("record: %v", err)
	}
	target := core.TargetLocatorLocalBare{WorkerRoot: root}
	record.Target = target
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	liveness, err := targets.NewWorkerControlPlan("local liveness", []targets.ControlCommand{workerstaging.WorkerLivenessCommand(locator, root)}, locator, id)
	if err != nil {
		t.Fatal(err)
	}
	exit := workerstaging.WorkerExitRecordReadOf(locator, root, core.WorkerRootLayouts(true))
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: *locator, SessionID: id, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test local installed digest")}
	storeRoot, err := workerstaging.StoreRoot(locator, id)
	if err != nil {
		t.Fatal(err)
	}
	launchPath := filepath.Join(root, "launch.json")
	if err := os.WriteFile(launchPath, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	launch := &core.WorkerLaunchConfig{
		SessionID: id, WindowsWorkerStore: storeRoot,
		CPUAccounting: core.CpuAccountingModeProcessTree,
		Subagents:     core.SubagentPolicy{Mode: core.SubagentPolicyNative}, ReviewTrigger: core.ReviewTriggerOff,
		RunMode: core.WorkerRunModeHarness, Harness: core.HarnessKindCodex, HarnessHome: root,
		HarnessRuntime: core.HarnessRuntimePolicyAmbient, ExecutionPolicy: core.ExecutionPolicyUnconstrained,
		ClaudePermissionMode: core.ClaudePermissionModeAuto,
	}
	launchRefresh, err := workerstaging.WorkerLaunchRefreshPlan(locator, id, launch)
	if err != nil {
		t.Fatal(err)
	}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, LivenessProbe: liveness, ExitRecord: &exit, WindowsProbeRoot: root, LaunchLocator: *locator, LaunchRoot: root, BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}, LaunchRefresh: &launchRefresh, Restart: recoveryRestartPlan("restart", core.NewCommandSpec("unused", nil).WithPurpose("test local restart"))}
	gate := core.NewRecoveryGate()
	fixture := &localRecoveryFixture{gate: gate, session: id}
	outcome, err := recoverWorkerForSession(context.Background(), gate, plan, false, &id, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead || fixture.probes != 2 || fixture.digests != 0 || !fixture.restarted {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
	written, err := os.ReadFile(filepath.Join(root, core.FencedWorkerSettingsFile))
	if err != nil {
		t.Fatal(err)
	}
	var actualLaunch struct {
		Store string `json:"windows_worker_store"`
	}
	if err := json.Unmarshal(written, &actualLaunch); err != nil || actualLaunch.Store != storeRoot {
		t.Fatalf("refreshed launch store=%q want=%q err=%v", actualLaunch.Store, storeRoot, err)
	}
	expected, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := workerstore.WindowsFileDigest(filepath.Join(root, "hel.exe"))
	if err != nil || actual != expected {
		t.Fatalf("installed digest %s want %s: %v", actual, expected, err)
	}
}

func TestLocalWindowsRecoveryAliveSkipsPreparation(t *testing.T) {
	const marker = "MJ_TEST_LOCAL_WINDOWS_ALIVE"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	root := filepath.Join(t.TempDir(), "workers", id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hel.exe"), []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	target := core.TargetLocatorLocalBare{WorkerRoot: root}
	record, err := store.ReadDurableSessionRecord(id)
	if err != nil || record == nil {
		t.Fatalf("record: %v", err)
	}
	record.Target = target
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	liveness, err := targets.NewWorkerControlPlan("local liveness", []targets.ControlCommand{workerstaging.WorkerLivenessCommand(locator, root)}, locator, id)
	if err != nil {
		t.Fatal(err)
	}
	refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: *locator, SessionID: id, InstalledDigest: core.NewCommandSpec("unused", nil).WithPurpose("test local installed digest")}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, LivenessProbe: liveness, WindowsProbeRoot: root, BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}}
	gate := core.NewRecoveryGate()
	fixture := &localRecoveryFixture{gate: gate, session: id, alwaysAlive: true}
	outcome, err := recoverWorkerForSession(context.Background(), gate, plan, false, &id, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
		fixture.CancellableProcessExecutor = executor
		return fixture
	})
	if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindAlive || fixture.digests != 0 || fixture.probes != 1 {
		t.Fatalf("outcome=%+v fixture=%+v err=%v", outcome, fixture, err)
	}
	storeRoot, err := workerstaging.StoreRoot(locator, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(storeRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected store preparation: %v", err)
	}
}

// The admitted observation alone decides whether a local store write is needed.
func TestLocalWindowsRecoveryUsesOnlyAdmittedObservation(t *testing.T) {
	const marker = "MJ_TEST_LOCAL_PREFLIGHT_NO_PREPARE"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	for _, tc := range []struct {
		name    string
		answers []string
		unknown bool
	}{
		{"alive", []string{"alive"}, false},
		{"unknown", []string{"error"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "workers", id)
			if err := os.MkdirAll(root, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "hel.exe"), []byte("worker"), 0600); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(t.TempDir(), "worker.exe")
			if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("MJ_WORKER_BINARY", source)
			target := core.TargetLocatorLocalBare{WorkerRoot: root}
			record, err := store.ReadDurableSessionRecord(id)
			if err != nil || record == nil {
				t.Fatalf("record: %v", err)
			}
			record.Target = target
			if err := store.SaveSession(record); err != nil {
				t.Fatal(err)
			}
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
			liveness, err := targets.NewWorkerControlPlan("local liveness", []targets.ControlCommand{workerstaging.WorkerLivenessCommand(locator, root)}, locator, id)
			if err != nil {
				t.Fatal(err)
			}
			refresh := sessiontypes.DeferredWorkerBinaryRefresh{Locator: *locator, SessionID: id}
			plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: target, LivenessProbe: liveness, WindowsProbeRoot: root, BinaryRefresh: sessiontypes.WorkerBinaryRefreshDeferred{Refresh: refresh}}
			gate := core.NewRecoveryGate()
			fixture := &localRecoveryFixture{gate: gate, session: id, responses: tc.answers}
			wraps := 0
			outcome, err := recoverWorkerForSession(context.Background(), gate, plan, false, &id, func(executor core.CancellableProcessExecutor) core.CommandExecutor {
				wraps++
				fixture.CancellableProcessExecutor = executor
				return fixture
			})
			if tc.unknown {
				if err == nil || !strings.Contains(err.Error(), "test liveness unavailable") {
					t.Fatalf("unknown: outcome=%+v err=%v", outcome, err)
				}
			} else if err != nil || outcome.Kind != WorkerRecoveryOutcomeKindAlive {
				t.Fatalf("alive: outcome=%+v err=%v", outcome, err)
			}
			if fixture.probes != 1 || wraps != 1 {
				t.Fatalf("probes=%d executor wraps=%d; preparation may have started", fixture.probes, wraps)
			}
			storeRoot, err := workerstaging.StoreRoot(locator, id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(storeRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("preparation created store: %v", err)
			}
		})
	}
}
