package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type legacyRecoveryContextKey struct{}

// waitForLegacyRecoveryLaunch is the one-time cutover wait for an old boot.
// It is the only recovery wait that reads the old worker's untagged evidence.
func waitForLegacyRecoveryLaunch(ctx context.Context, plan *sessiontypes.WorkerRecoveryPlan, id string, executor core.CommandExecutor) (waited, ready bool, err error) {
	intent, err := store.LoadWorkerRestart(id)
	if err != nil || intent == nil || !reflect.DeepEqual(intent.Target, plan.SourceTarget) {
		return false, false, err
	}
	phase, err := store.WorkerRestartPhaseOf(id)
	if err != nil || phase == nil || *phase != store.WorkerRestartPhaseAwaitingReadiness {
		return false, false, err
	}
	// A fenced daemon records its build before publishing and entering this
	// phase. An empty desired build here therefore belongs to an older boot.
	if intent.DesiredBuild == core.WorkerBuildID() {
		return false, false, nil
	}
	untimed := core.NewWithoutDeadline(executor)
	defer untimed.End()
	executor = untimed
	layout, err := launchfence.ReadLayout(executor, &plan.LaunchLocator, plan.LaunchRoot)
	if err != nil {
		return false, false, err
	}
	if layout.RequireLaunchID {
		return false, false, nil
	}
	commandPlan, err := targets.ReconnectPlan(&plan.LaunchLocator, id)
	if err != nil {
		return false, false, err
	}
	if len(commandPlan.Commands) == 0 {
		return false, false, errors.New("worker reconnect plan is empty")
	}
	spec := commandPlan.Commands[0]
	connection := &startingWorkerConnection[*RelayClient]{
		connect: func(ctx context.Context, spec core.CommandSpec, sessionID string) (*RelayClient, error) {
			return ConnectRelayClient(ctx, &spec, sessionID)
		},
		spec: &spec, sessionID: id, locator: &plan.LaunchLocator, workerRoot: plan.LaunchRoot,
	}
	waitCtx := ctx
	if token, ok := ctx.Value(legacyRecoveryContextKey{}).(context.Context); ok {
		waitCtx = token
	}
	relay, err := connectToStartingWorker(waitCtx, connection, executor, workerStartupConnectTimeout)
	if err == nil {
		relay.Close()
		return true, true, nil
	}
	if waitCtx.Err() != nil {
		return false, false, waitCtx.Err()
	}
	if executor.CancellationRequested() || errors.Is(err, core.ErrOperationCancelled) {
		return false, false, core.ErrOperationCancelled
	}
	var failure WorkerStartupFailure
	if !errors.As(err, &failure) {
		return false, false, fmt.Errorf("wait for legacy worker: %w", err)
	}
	return true, false, nil
}

func legacyDeadWorkerStartupFailure(plan *sessiontypes.WorkerRecoveryPlan, id string, executor core.CommandExecutor) (*core.WorkerHarnessStartupFailure, error) {
	probe, err := workerstaging.DiagnoseWorkerEvidence(executor, &plan.LaunchLocator, plan.LaunchRoot, id)
	if err != nil {
		return nil, err
	}
	if probe.Alive() || probe.Exit == nil {
		return nil, nil
	}
	var workspace *string
	if directory, found := planWorkspace(plan); found {
		workspace = &directory
	}
	paths := core.SessionStoragePathsOf(plan.SourceTarget, id, workspace)
	return reportDeadWorkerStartupFailure(probe.Exit, paths.Host, paths), nil
}
