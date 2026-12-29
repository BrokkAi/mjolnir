//go:build unix

package sessionruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestRecoveryFencedPendingAndAccepted(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_FENCED_RECOVERY_CHILD") {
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
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(session); err != nil {
		t.Fatal(err)
	}
	plan := sessiontypes.WorkerRecoveryPlan{SourceTarget: session.Target, Storage: core.SessionStoragePathsOf(session.Target, id, "", nil), LaunchRoot: root, LaunchLocator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}}
	ctx := context.Background()
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte("test-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(core.ConfigPath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(core.ConfigPath(), []byte(fmt.Sprintf("version = 25\n[github]\nsession_token_path = %q\n", tokenPath)), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(f func(context.Context) error) {
		t.Helper()
		_, err := store.WorkerTestRunBlocking(ctx, id, "test recovery", core.ProcessExecutor{}, func(ctx context.Context) (struct{}, error) { return struct{}{}, f(ctx) })
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name                string
		state               worker.LaunchState
		live, build, revoke string
		wantStart           int
		wantKind            *WorkerRecoveryOutcomeKind
		wantIntent          bool
		refuse              bool
		interruptedReset    bool
		full                bool
		badPlacement        bool
		// deferred runs recovery with the restart backoff not yet ended.
		deferred         bool
		missingWorkspace bool
	}{
		{name: "placement changed", state: worker.LaunchPending, live: "dead", build: core.WorkerBuildID(), badPlacement: true, wantIntent: true},
		{name: "full disk waits", state: worker.LaunchPending, live: "dead", build: core.WorkerBuildID(), full: true, wantKind: kindPtr(WorkerRecoveryOutcomeKindStorageFull), wantIntent: true},
		{name: "pending redispatch", state: worker.LaunchPending, live: "dead", build: core.WorkerBuildID(), wantStart: 1, wantKind: kindPtr(WorkerRecoveryOutcomeKindRedispatchedPending), wantIntent: true},
		{name: "pending redispatch waits for the restart backoff", state: worker.LaunchPending, live: "dead", build: core.WorkerBuildID(), deferred: true, wantKind: kindPtr(WorkerRecoveryOutcomeKindRestartDeferred), wantIntent: true},
		{name: "pending missing workspace during the restart backoff", state: worker.LaunchPending, live: "dead", build: core.WorkerBuildID(), deferred: true, missingWorkspace: true, wantKind: kindPtr(WorkerRecoveryOutcomeKindWorkspaceMissing), wantIntent: true},
		{name: "interrupted reset", state: worker.LaunchPending, live: "dead", build: core.WorkerBuildID(), interruptedReset: true},
		{name: "pending starting redispatch", state: worker.LaunchPending, live: "starting", build: core.WorkerBuildID(), wantStart: 1, wantKind: kindPtr(WorkerRecoveryOutcomeKindRedispatchedPending), wantIntent: true},
		{name: "pending starting waits for the restart backoff", state: worker.LaunchPending, live: "starting", build: core.WorkerBuildID(), deferred: true, wantKind: kindPtr(WorkerRecoveryOutcomeKindRestartDeferred), wantIntent: true},
		{name: "admission refuses", state: worker.LaunchPending, live: "dead", build: core.WorkerBuildID(), revoke: string(worker.LaunchDidRevoke), refuse: true},
		{name: "pending occupied", state: worker.LaunchPending, live: "alive", build: core.WorkerBuildID(), wantKind: kindPtr(WorkerRecoveryOutcomeKindStarting), wantIntent: true},
		{name: "accepted occupied", state: worker.LaunchAccepted, live: "alive", wantKind: kindPtr(WorkerRecoveryOutcomeKindStarting), wantIntent: true},
		{name: "accepted dead", state: worker.LaunchAccepted, live: "dead", revoke: string(worker.LaunchAlreadyAccepted)},
		{name: "accepted stale probe", state: worker.LaunchAccepted, live: "dead", revoke: string(worker.LaunchOccupied), wantKind: kindPtr(WorkerRecoveryOutcomeKindAlive), wantIntent: true},
		{name: "pending wrong build", state: worker.LaunchPending, live: "dead", build: "different", revoke: string(worker.LaunchDidRevoke)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.refuse {
				if err := os.Remove(tokenPath); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := os.WriteFile(tokenPath, []byte("test-token"), 0600); err != nil {
						t.Error(err)
					}
				}()
			}
			if tc.full {
				paths := plan.Storage
				targets.ObserveNoSpaceOn(paths.Host, "", paths.All(), "No space left on device", uint64(time.Now().Unix()-60))
				defer targets.RecordSamples([]core.HostStorageSample{targets.TestStorageSample(paths.Host, 40<<30, 40<<30)}, uint64(time.Now().Unix())+1)
			}
			intent := store.WorkerRestartIntent{OperationID: "worker-owner-original", Target: session.Target}
			run(func(ctx context.Context) error {
				if err := store.BeginWorkerRestart(ctx, id, &intent); err != nil {
					return err
				}
				if err := store.AdvanceWorkerRestart(ctx, id, intent.OperationID, store.WorkerRestartPhaseSwapping); err != nil {
					return err
				}
				return store.AdvanceWorkerRestart(ctx, id, intent.OperationID, store.WorkerRestartPhaseAwaitingReadiness)
			})
			record := worker.LaunchRecord{Revision: 4, OperationID: intent.OperationID, State: tc.state, BuildID: core.WorkerBuildID(), BootInputs: root + "/boot"}
			writeRecord := func() {
				t.Helper()
				body, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			writeRecord()
			if tc.interruptedReset {
				marker, err := json.Marshal(worker.RootReset{Mode: "fresh", ExpectedRevision: record.Revision, ExpectedState: record.State, ResetRevision: record.Revision + 1})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "worker-reset.json"), marker, 0600); err != nil {
					t.Fatal(err)
				}
			}
			starts := 0
			installed := false
			executor := &ctExecutor{}
			executor.execute = func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				args := strings.Join(cmd.Args, " ")
				switch {
				case strings.Contains(args, "finish-cutover"):
					result, err := worker.FinishCutover(root)
					if err != nil {
						return core.CommandOutput{}, err
					}
					record, err = worker.ReadLaunchRecord(root)
					return core.CommandOutput{Stdout: []byte(result)}, err
				case strings.Contains(args, "read-launch"):
					body, _ := json.Marshal(record)
					return core.CommandOutput{Stdout: body}, nil
				case strings.Contains(args, "build-id"):
					return core.CommandOutput{Stdout: []byte(tc.build)}, nil
				case strings.Contains(args, "revoke-launch"):
					if !strings.Contains(args, "--expected-revision 4") || !strings.Contains(args, "--operation-id "+intent.OperationID) {
						return core.CommandOutput{}, fmt.Errorf("incorrect revocation: %s", args)
					}
					return core.CommandOutput{Stdout: []byte(tc.revoke)}, nil
				case cmd.Purpose == "start detached Mjolnir worker":
					if !installed {
						return core.CommandOutput{}, fmt.Errorf("dispatched before token installation")
					}
					if !strings.Contains(args, intent.OperationID) || !strings.Contains(args, "--launch-revision") {
						return core.CommandOutput{}, fmt.Errorf("wrong launch: %s", args)
					}
					starts++
					record.State = worker.LaunchAccepted
					writeRecord()
					return core.CommandOutput{}, nil
				case cmd.Purpose == "install configured session GitHub token":
					installed = true
					return core.CommandOutput{}, nil
				default:
					return core.CommandOutput{}, fmt.Errorf("unexpected command %s %s", cmd.Program, args)
				}
			}
			run(func(ctx context.Context) error {
				selectedPlan := plan
				if tc.badPlacement {
					selectedPlan.LaunchLocator.WorkerRoot = filepath.Join(root, "other")
				}
				if tc.missingWorkspace {
					selectedPlan.Workspace = &sessiontypes.WorkerWorkspace{Target: core.ManagedWorktreeTargetLocal{}, Directory: filepath.Join(root, "missing workspace")}
				}
				outcome, err := resumeRecoveryLaunch(ctx, &selectedPlan, id, session.UpdatedAt, executor, tc.live, !tc.deferred, nil)
				if tc.badPlacement {
					if err == nil {
						return fmt.Errorf("expected placement refusal")
					}
					return nil
				}
				if tc.refuse {
					if err == nil {
						return fmt.Errorf("expected admission refusal")
					}
					return nil
				}
				if err != nil {
					return err
				}
				if tc.wantKind == nil && outcome != nil || tc.wantKind != nil && (outcome == nil || outcome.Kind != *tc.wantKind) {
					return fmt.Errorf("outcome = %+v", outcome)
				}
				if tc.missingWorkspace && outcome.ObservedRevision != session.UpdatedAt {
					return fmt.Errorf("missing workspace revision = %q, want %q", outcome.ObservedRevision, session.UpdatedAt)
				}
				return nil
			})
			if starts != tc.wantStart {
				t.Fatalf("starts = %d, want %d", starts, tc.wantStart)
			}
			if tc.deferred && installed {
				t.Fatal("credentials installed for a launch the restart backoff deferred")
			}
			if tc.full {
				if installed {
					t.Fatal("credentials installed while storage was full")
				}
				paths := core.SessionStoragePathsOf(plan.SourceTarget, id, "", nil)
				targets.RecordSamples([]core.HostStorageSample{targets.TestStorageSample(paths.Host, 40<<30, 40<<30)}, uint64(time.Now().Unix())+1)
				run(func(ctx context.Context) error {
					outcome, err := resumeRecoveryLaunch(ctx, &plan, id, session.UpdatedAt, executor, tc.live, true, nil)
					if err != nil {
						return err
					}
					if outcome == nil || outcome.Kind != WorkerRecoveryOutcomeKindRedispatchedPending || starts != 1 || !installed {
						return fmt.Errorf("recovery after storage returned: outcome=%+v starts=%d installed=%v", outcome, starts, installed)
					}
					return nil
				})
			}
			if tc.wantStart == 1 {
				run(func(ctx context.Context) error {
					_, err := resumeRecoveryLaunch(ctx, &plan, id, session.UpdatedAt, executor, "alive", true, nil)
					return err
				})
				if starts != 1 {
					t.Fatalf("accepted launch dispatched again: %d", starts)
				}
			}
			stored, err := store.LoadWorkerRestart(id)
			if err != nil || (stored != nil) != tc.wantIntent {
				t.Fatalf("intent = %+v, %v", stored, err)
			}
			if stored != nil {
				run(func(ctx context.Context) error { return store.FinishWorkerRestart(ctx, id, intent.OperationID) })
			}
		})
	}
}

func kindPtr(k WorkerRecoveryOutcomeKind) *WorkerRecoveryOutcomeKind { return &k }
