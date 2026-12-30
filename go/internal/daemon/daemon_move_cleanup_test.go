package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestMoveCleanupAcrossPreparation(t *testing.T) {
	for _, mode := range []string{"settled", "preparation failure"} {
		t.Run(mode, func(t *testing.T) {
			if !startupPromptTestStore(t) {
				return
			}
			state := testRuntimeState(t)
			const id = "move-cleanup"
			const fingerprint = "SHA256:AbC+123/xyz"
			identity := filepath.Join(core.Ec2RecordsDir(), strings.Repeat("b", 32), "id_ed25519")
			var cleanup lifecycleCleanup
			var gotFingerprint string
			var sequence atomic.Int32
			checkOrder := func(name string, want int32) {
				if got := sequence.Add(1); got != want {
					t.Errorf("%s cleanup ran at step %d, want %d", name, got, want)
				}
			}
			start := lifecycleStartRequest("", nil, nil)
			start.onExit = cleanup.release
			held := func() bool {
				return withOwner(state, func(o *runtimeStateOwner) bool {
					return o.containerReservations[id].leases == 1 && o.preSwapAdmissions[identity] == 1
				})
			}
			ctx, cancel := context.WithTimeout(t.Context(), lifecycleRegistryTestTimeout)
			defer cancel()
			watch, err := state.admitLifecycle(ctx, id, lifecycleKindMove, start, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
				cleanup.add(func() { checkOrder("retry", 3) })
				lease := state.installContainerCapacityReservation(id, containerCapacityReservation{
					placement: core.ContainerPlacement{HostID: "destination", Connection: "ssh", MachineFingerprint: fingerprint},
				})
				cleanup.add(func() {
					lease.Drop()
					checkOrder("capacity", 2)
				})
				release, err := state.acquireRecordedEc2AdmissionGuard(identity, "destination")
				if err != nil {
					return nil, err
				}
				cleanup.add(func() {
					release()
					checkOrder("ec2", 1)
				})
				request := &lifecyclePreparation{
					prepare: func(context.Context, *atomic.Bool) (*controller.PreparedWorker, error) {
						if !held() {
							return nil, errors.New("lost Move guards during preparation")
						}
						if mode == "preparation failure" {
							return nil, errors.New("staging failed")
						}
						return nil, nil
					},
				}
				// Without a settlement callback a preparation error ends the runner directly.
				if mode == "settled" {
					request.settle = func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission, *controller.PreparedWorker) (daemonLifecycleResult, error) {
						if !held() {
							return nil, errors.New("lost Move guards before settlement")
						}
						executor := newDaemonStageReportingExecutor(core.ProcessExecutor{}, state, id)
						gotFingerprint = executor.ReserveMoveDestination()
						return daemonLifecycleResultDone{}, nil
					}
				}
				return nil, request
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = waitLifecycleOutcome(ctx, watch)
			if mode == "settled" && err != nil {
				t.Fatal(err)
			}
			if mode == "preparation failure" && (err == nil || !strings.Contains(err.Error(), "staging failed")) {
				t.Fatalf("expected staging failure, got %v", err)
			}
			if mode == "settled" && gotFingerprint != fingerprint {
				t.Errorf("destination fingerprint = %q, want %q", gotFingerprint, fingerprint)
			}
			if got := sequence.Load(); got != 3 {
				t.Errorf("cleanup steps at publication = %d, want 3", got)
			}
			cleanup.add(func() { checkOrder("late", 4) })
			if got := sequence.Load(); got != 4 {
				t.Errorf("cleanup steps after late registration = %d, want 4", got)
			}
			if withOwner(state, func(o *runtimeStateOwner) bool {
				_, reserved := o.containerReservations[id]
				return reserved || o.preSwapAdmissions[identity] != 0
			}) {
				t.Error("Move guards still held after result publication")
			}
		})
	}
}
