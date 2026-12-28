// Test of mj-session-runtime/src/session_manager/tests.rs that exercises
// recovery.rs against the durable worker restart intent, in an isolated
// store.

//go:build unix

package sessionruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type fencedRestartExecutor struct {
	proposed       string
	includedReload string
	ctExecutor
	live     bool
	startErr error
	recheck  func(*worker.LaunchRecord)
	commands []string
	record   worker.LaunchRecord
}

func newFencedRestartExecutor(live bool) *fencedRestartExecutor {
	e := &fencedRestartExecutor{live: live}
	e.execute = func(c *core.CommandSpec) (core.CommandOutput, error) {
		switch {
		case strings.Contains(strings.Join(c.Args, " "), "finish-cutover"):
			e.commands = append(e.commands, "settle")
			if e.startErr != nil && e.recheck == nil && slices.Contains(e.commands, "start") {
				return core.CommandOutput{Stdout: []byte(worker.LaunchOccupied)}, nil
			}
			return core.CommandOutput{Stdout: []byte(worker.LaunchPublished)}, nil
		case c.Program == "probe":
			e.commands = append(e.commands, "probe")
			if e.live {
				return core.CommandOutput{Stdout: []byte("alive")}, nil
			}
			return core.CommandOutput{Stdout: []byte("dead")}, nil
		case strings.Contains(strings.Join(c.Args, " "), "read-launch"):
			e.commands = append(e.commands, "read-launch")
			record := e.record
			if e.recheck != nil && slices.Contains(e.commands, "start") {
				e.recheck(&record)
			}
			b, _ := json.Marshal(record)
			return core.CommandOutput{Stdout: b}, nil
		case strings.Contains(strings.Join(c.Args, " "), "build-id"):
			e.commands = append(e.commands, "build-id")
			return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
		case strings.Contains(strings.Join(c.Args, " "), "revoke-launch"):
			e.commands = append(e.commands, "revoke-launch")
			return core.CommandOutput{Stdout: []byte(worker.LaunchAlreadyAccepted)}, nil
		case c.Purpose == "start detached Mjolnir worker":
			if !strings.Contains(strings.Join(c.Args, " "), e.record.OperationID) || !strings.Contains(strings.Join(c.Args, " "), "--launch-revision") {
				return core.CommandOutput{}, fmt.Errorf("missing launch identity: %v", c.Args)
			}
			e.commands = append(e.commands, "start")
			return core.CommandOutput{}, e.startErr
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command: %s %v", c.Program, c.Args)
		}
	}
	return e
}
func (e *fencedRestartExecutor) ExecuteWithStdin(c *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	b, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	want := e.proposed
	if want == "" {
		want = "{}"
	}
	if string(b) != want {
		return core.CommandOutput{}, fmt.Errorf("unexpected settings %q", b)
	}
	digest := sha256.Sum256(b)
	foundDigest := false
	for i, arg := range c.Args {
		if arg == "--settings-digest" && i+1 < len(c.Args) && c.Args[i+1] == hex.EncodeToString(digest[:]) {
			foundDigest = true
		}
	}
	if !foundDigest {
		return core.CommandOutput{}, fmt.Errorf("missing settings digest: %v", c.Args)
	}
	e.commands = append(e.commands, "publish-launch")
	for i, arg := range c.Args {
		if arg == "--operation-id" && i+1 < len(c.Args) {
			e.record.OperationID = c.Args[i+1]
		}
	}
	if e.record.OperationID == "" {
		return core.CommandOutput{}, fmt.Errorf("missing operation: %v", c.Args)
	}
	e.record.Revision = 1
	e.record.State = worker.LaunchPending
	e.record.BuildID = core.WorkerBuildID()
	e.record.BootInputs = "/boot"
	e.record.IncludedReloadID = e.includedReload
	return core.CommandOutput{Stdout: []byte("published")}, nil
}

func TestRecoveryOccupiedAfterFailedStartPreservesIntent(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		read                              int
		unrelated, sameRevision, accepted bool
	}{
		{name: "occupied"},
		{name: "accepted", read: 1, accepted: true},
		{name: "accepted after settle", read: 2, accepted: true},
		{name: "unrelated operation", read: 1, unrelated: true},
		{name: "same revision", read: 1, sameRevision: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !ownedRecoveryChild(t) {
				return
			}
			id := core.LeasedRelaySession
			plan := probeAndRestartPlan()
			plan.SourceTarget = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), id)}
			fixture := newOwnedRecoveryFixture(t, plan)
			fixture.plan.LaunchRefresh.Settings = []byte("{}")
			executor := newFencedRestartExecutor(false)
			startErr := errors.New("lost start acknowledgement")
			executor.startErr = startErr
			reads := 0
			if tc.read != 0 {
				executor.recheck = func(record *worker.LaunchRecord) {
					reads++
					if reads < tc.read {
						return
					}
					record.State = worker.LaunchAccepted
					if tc.unrelated {
						record.OperationID += "-other"
					}
					if !tc.sameRevision {
						record.Revision++
					}
				}
			}
			outcome, err := RecoverWorkerControlled(context.Background(), fixture.plan, true, &id, executor)
			failure := workerStartFailure(err)
			if failure == nil || !errors.Is(err, startErr) || strings.Count(strings.Join(executor.commands, " "), "start") != 1 || reads != tc.read {
				t.Fatalf("recovery = %+v, %v after %v", outcome, err, executor.commands)
			}
			if failure.Accepted != tc.accepted {
				t.Errorf("Accepted = %v, want %v", failure.Accepted, tc.accepted)
			}
			if occupied := workerstaging.ErrWorkerLaunchOccupied; tc.read == 0 && (errors.Is(err, occupied) || !strings.Contains(err.Error(), occupied.Error())) {
				t.Errorf("lost occupancy detail or wrapped occupancy: %v", err)
			}
			if intent, err := store.LoadWorkerRestart(id); err != nil || intent == nil || intent.OperationID != executor.record.OperationID {
				t.Fatalf("restart intent = %+v, %v, want operation %s", intent, err, executor.record.OperationID)
			}

			var a sessionActor
			wait := a.recordRecoveryFailure(err)
			if a.launch.attempted.count != 1 || strings.Contains(a.recoveryDetail.English(), startErr.Error()) || wait != a.restartCooldown() {
				t.Fatalf("failed dispatch: %+v, %v, %s", a.launch, wait, a.recoveryDetail)
			}
			var want backoffStreak
			if tc.accepted {
				want = a.launch.attempted
			}
			a.launch.changePlan()
			if a.launch.attempted != want {
				t.Errorf("after plan change: %+v, want streak %+v", a.launch, want)
			}
			a.launch.confirm()
			if a.launch.confirmed != want || a.launch.attempted != want {
				t.Errorf("after plan change and sync: %+v, want streak %+v", a.launch, want)
			}
		})
	}
}

func TestDurableWorkerRestartNeverKillsALiveReplacementAndFencesOldCompletion(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_DURABLE_RESTART_TEST_CHILD") {
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	stored := state.Sessions.GetShared(core.LeasedRelaySession)
	if stored == nil {
		t.Fatal("the leased relay session is not registered")
	}
	record := *stored
	root := filepath.Join(t.TempDir(), core.LeasedRelaySession)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	target := core.TargetLocatorLocalBare{WorkerRoot: root}
	record.Target = target
	record.State = core.SessionStateRunning
	prior := "prior-native"
	record.NativeSessionID = &prior
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	plan := probeAndRestartPlan()
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"operation_id":"replacement","state":"accepted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plan.SourceTarget = target
	plan.LaunchRoot = root
	plan.LaunchLocator = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	plan.LaunchRefresh = &sessiontypes.WorkerLaunchRefreshPlan{Settings: []byte("{}")}
	id := record.ID
	intent := store.WorkerRestartIntent{
		OperationID:  "replacement",
		Target:       target,
		DesiredBuild: core.WorkerBuildID(),
	}
	runBlocking := func(work func(ctx context.Context) error) error {
		_, err := store.WorkerTestRunBlocking(ctx, id, "test intent", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, work(ctx)
		})
		return err
	}
	mustRun := func(work func(ctx context.Context) error) {
		t.Helper()
		if err := runBlocking(work); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(func(ctx context.Context) error { return store.BeginWorkerRestart(ctx, id, &intent) })
	swapping, awaiting := store.WorkerRestartPhaseSwapping, store.WorkerRestartPhaseAwaitingReadiness
	for _, phase := range []*store.WorkerRestartPhase{nil, &swapping, &awaiting} {
		if phase != nil {
			mustRun(func(ctx context.Context) error {
				return store.AdvanceWorkerRestart(ctx, id, intent.OperationID, *phase)
			})
		}
		executor := newFencedRestartExecutor(true)
		outcome, err := RecoverWorkerControlled(ctx, plan, true, &id, executor)
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Kind != WorkerRecoveryOutcomeKindStarting {
			t.Fatalf("outcome = %+v", outcome)
		}
		wantCommands := []string{"probe"}
		if got, want := executor.commands, wantCommands; !reflect.DeepEqual(got, want) {
			t.Fatalf("commands = %v, want %v", got, want)
		}
	}
	// An old attempt cannot erase a newer replacement's ownership.
	mustRun(func(ctx context.Context) error { return store.FinishWorkerRestart(ctx, id, "previous-attempt") })
	if got, err := store.LoadWorkerRestart(id); err != nil || !reflect.DeepEqual(got, &intent) {
		t.Fatalf("restart intent = %+v, %v; want %+v", got, err, intent)
	}
	executor := newFencedRestartExecutor(false)
	outcome, err := RecoverWorkerControlled(ctx, plan, true, &id, executor)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Kind != WorkerRecoveryOutcomeKindRestartedDead {
		t.Fatalf("outcome = %+v", outcome)
	}
	if got, want := executor.commands, []string{"probe", "read-launch", "revoke-launch", "read-launch", "revoke-launch", "build-id", "read-launch", "publish-launch", "read-launch", "settle", "read-launch", "start"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("commands = %v, want %v", got, want)
	}
	stale := intent
	stale.Target = core.TargetLocatorLocalBare{WorkerRoot: "/another-worker"}
	if err := runBlocking(func(ctx context.Context) error { return store.BeginWorkerRestart(ctx, id, &stale) }); err == nil {
		t.Fatal("a restart on another target replaced the intent")
	}
	mustRun(func(ctx context.Context) error { return store.FinishWorkerRestart(ctx, id, intent.OperationID) })
	replacement, err := store.LoadWorkerRestart(id)
	if err != nil || replacement == nil {
		t.Fatalf("no replacement intent: %v, %v", replacement, err)
	}
	if replacement.OperationID == intent.OperationID {
		t.Fatalf("the replacement kept operation %s", replacement.OperationID)
	}
	if phase, err := store.WorkerRestartPhaseOf(id); err != nil || phase == nil || *phase != store.WorkerRestartPhaseAwaitingReadiness {
		t.Fatalf("phase = %v, %v", phase, err)
	}
	// Conditional claim cannot overwrite this boot, even on the same target.
	if err := runBlocking(func(ctx context.Context) error { return store.BeginWorkerRestart(ctx, id, &intent) }); err == nil {
		t.Fatal("a conditional claim overwrote the replacement's boot")
	}
	if got, err := store.LoadWorkerRestart(id); err != nil || !reflect.DeepEqual(got, replacement) {
		t.Fatalf("restart intent = %+v, %v; want %+v", got, err, replacement)
	}
	// A first hello without native readiness cannot complete the handoff.
	snapshot := *smViewAtOrdinal(0).Snapshot
	build := core.WorkerBuildID()
	snapshot.WorkerBuild = &build
	observer, err := store.WorkerTestObservation(ctx, id)
	if err != nil || observer == nil {
		t.Fatalf("no observer: %v, %v", observer, err)
	}
	if _, err := store.ObserveWorkerRestartOutcome(observer, record.Target, &snapshot, nil); err != nil {
		t.Fatal(err)
	}
	if intent, err := store.LoadWorkerRestart(id); err != nil || intent == nil {
		t.Fatalf("the handoff completed on a first hello: %v, %v", intent, err)
	}
	observer.Release()
	operational := snapshot.Operational.IntoInner()
	operational.CheckpointOnly = true
	snapshot.Operational = core.NewSharedSnapshot(operational)
	checkpointOwner, err := store.WorkerTestPermit(ctx, id, "checkpoint")
	if err != nil || checkpointOwner == nil {
		t.Fatalf("no checkpoint owner: %v, %v", checkpointOwner, err)
	}
	// Even a nested observation cannot acquire an active owner's swap.
	nested, err := store.WorkerTestObservation(checkpointOwner.ScopeBlocking(ctx), id)
	if err != nil {
		t.Fatal(err)
	}
	if nested != nil {
		t.Fatal("a nested observation acquired an active owner's swap")
	}
	if intent, err := store.LoadWorkerRestart(id); err != nil || intent == nil {
		t.Fatalf("the intent is gone: %v, %v", intent, err)
	}
	checkpointOwner.Release()
	observer, err = store.WorkerTestObservation(ctx, id)
	if err != nil || observer == nil {
		t.Fatalf("no observer: %v, %v", observer, err)
	}
	operational = snapshot.Operational.IntoInner()
	replacementNative, unrelated := "replacement-native", "unrelated-native"
	operational.NativeSessionID = &replacementNative
	operational.ReplacedUnusedNativeSessionID = &unrelated
	snapshot.Operational = core.NewSharedSnapshot(operational)
	if _, err := store.ObserveWorkerRestartOutcome(observer, record.Target, &snapshot, nil); err != nil {
		t.Fatal(err)
	}
	observer.Release()
	if intent, err := store.LoadWorkerRestart(id); err != nil || intent != nil {
		t.Fatalf("the intent survived the completed handoff: %v, %v", intent, err)
	}
	final, err := store.LoadSessionRecord(id)
	if err != nil || final == nil {
		t.Fatalf("no session record: %v, %v", final, err)
	}
	if final.NativeSessionID == nil || *final.NativeSessionID != "replacement-native" {
		t.Fatalf("native session = %v", final.NativeSessionID)
	}
}

func TestCommittedReloadSupersedesRestartAWS(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_COMMITTED_RELOAD_AWS") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	id := core.LeasedRelaySession
	session, err := store.ReadDurableSessionRecord(id)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), id)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	target := core.TargetLocatorLocalBare{WorkerRoot: root}
	session.Target = target
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	settings := func(profile string, managed, targetOnly bool, reload *string) []byte {
		launch := core.WorkerLaunchConfig{Harness: core.HarnessKindCodex, HarnessHome: "/profile", AcceptedReloadOperationID: reload, Environment: map[string]string{}}
		if managed {
			workerstaging.ApplyAwsLaunchEnvironment(launch.Environment, launch.HarnessHome, &core.AwsCredentialSource{Environment: map[string]string{"AWS_PROFILE": profile}}, core.SshHostOsPosix)
		} else if targetOnly {
			launch.TargetEnvironment = map[string]string{"AWS_PROFILE": profile}
		} else if profile != "" {
			launch.Environment["AWS_PROFILE"] = profile
		}
		data, err := json.Marshal(launch)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	proposed := "proposed"
	move := "move"
	for _, tc := range []struct {
		name, profile, wantPin, provider string
		targetOnly, retry                bool
		reload                           *string
	}{
		{"managed switch", "committed", "committed", core.LaunchCodexAWS, false, false, &move},
		{"clear", "", "", core.LaunchExternal, false, false, &move},
		{"target AWS_PROFILE", "external", "", core.LaunchExternal, true, false, &move},
		{"unmanaged AWS_PROFILE", "external", "", core.LaunchExternal, false, false, &move},
		{"retry committed switch", "committed", "committed", core.LaunchCodexAWS, false, true, &move},
		{"retry ordinary launch", "", "proposed", core.LaunchExternal, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := newFencedRestartExecutor(false)
			executor.proposed = string(settings(proposed, true, false, nil))
			executor.includedReload = move
			if err := os.WriteFile(filepath.Join(root, core.FencedWorkerSettingsFile), settings(tc.profile, tc.provider == core.LaunchCodexAWS, tc.targetOnly, tc.reload), 0600); err != nil {
				t.Fatal(err)
			}
			aws, err := store.WorkerTestRunBlocking(context.Background(), id, "launch after Move", executor, func(ctx context.Context) (core.WorkerAWS, error) {
				owner, err := store.Require(ctx, id)
				if err != nil {
					return core.WorkerAWS{}, err
				}
				pin := &proposed
				if tc.retry {
					if err := owner.BeginRestart(ctx, target, ""); err != nil {
						return core.WorkerAWS{}, err
					}
					if err := store.AdvanceWorkerRestart(ctx, id, owner.BootID(), store.WorkerRestartPhaseSwapping); err != nil {
						return core.WorkerAWS{}, err
					}
					if err := store.RecordWorkerRestartAWS(ctx, id, owner.BootID(), &pin, core.LaunchExternal); err != nil {
						return core.WorkerAWS{}, err
					}
					executor.record = worker.LaunchRecord{Revision: 2, State: worker.LaunchPending, OperationID: owner.BootID(), BuildID: core.WorkerBuildID(), BootInputs: "/boot", IncludedReloadID: move}
				}
				if err := workerstaging.StartWorkerDurablyWithAwsProfile(ctx, owner, target, executor, &locator, root, &core.GithubConfig{}, &pin, []byte(executor.proposed)); err != nil {
					return core.WorkerAWS{}, err
				}
				return store.ActivateWorkerRestart(ctx, id, owner.BootID(), &core.RelayOperationalState{NativeSessionID: new("destination-thread")}, nil)
			})
			if err != nil {
				t.Fatal(err)
			}
			if aws.LaunchedAwsProvider == nil || *aws.LaunchedAwsProvider != tc.provider {
				t.Errorf("expected provider %q", tc.provider)
			}
			if aws.StagedAwsProfile == nil {
				if tc.wantPin != "" {
					t.Errorf("missing staged AWS profile, want %q", tc.wantPin)
				}
			} else if tc.wantPin == "" || *aws.StagedAwsProfile != tc.wantPin {
				t.Errorf("staged AWS profile = %q, want %q", *aws.StagedAwsProfile, tc.wantPin)
			}
		})
	}
}
