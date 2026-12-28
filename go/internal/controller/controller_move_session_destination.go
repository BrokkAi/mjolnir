// Port of mj-controller/src/controller/move_session/destination.rs.

// Cleanup of a recorded EC2 destination; no provisioning or Move recovery.

package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// One bounded cleanup attempt; the daemon retries durable failures with backoff.
//
// Changed from the generated declaration: it takes the context that carries
// the caller's worker permit, which Rust's `retire_owned_environment` finds in
// the task.
func (c *Controller) CleanupPreparedMoveDestination(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) error {
	// Rollback must outlive the Move cancellation, but still stop for daemon
	// shutdown. Keep the worker permit carried by ctx while dropping its deadline.
	ctx = context.WithoutCancel(ctx)
	cleanup := core.NewCleanupTimeout(core.NewShutdownOnly(executor), moveSourceCleanupTimeout)
	if operation.PreparedDestination == nil || !operation.PreparedDestination.OwnsResource() {
		return nil
	}
	destination := *operation.PreparedDestination
	var environment store.EnvironmentRecord
	if adopted, ok := destination.State.(core.PreparedDestinationStateAdopted); ok {
		environments, err := store.WorkerEnvironments(operation.Selection.SessionID)
		if err != nil {
			return err
		}
		// Prefer an unreclaimed owned record over any older reclaimed one at
		// the same target, but fall back to a reclaimed owned record so a retry
		// after retirement committed before the Move update can still persist
		// Released idempotently.
		index := -1
		for i, candidate := range environments {
			stored := candidate.Placement.Target
			if candidate.OwnerSessionID != operation.Selection.SessionID || stored == nil || !stored.SameResource(adopted.Target) {
				continue
			}
			if candidate.Phase != store.EnvironmentPhaseReclaimed {
				index = i
				break
			}
			if index < 0 {
				index = i
			}
		}
		if index < 0 {
			return errors.New("adopted Move destination has no durable environment owner")
		}
		environment = environments[index]
	} else {
		found, err := store.PreparedMoveEnvironment(operation.OperationID)
		if err != nil {
			return err
		}
		if found == nil {
			return errors.New("prepared Move destination has no durable environment owner")
		}
		environment = *found
	}
	if _, _, err := retireOwnedEnvironment(ctx, environment, &c.Config, cleanup, BranchDispositionKeep, CheckoutDispositionRemove); err != nil {
		return err
	}
	operation.PreparedDestination.State = core.PreparedDestinationStateReleased{}
	operation.UpdatedAt = now()
	return store.MarkPreparedMoveDestinationReleased(operation.Selection.SessionID, operation.OperationID, operation.PreparedDestination, operation.UpdatedAt)
}

func destroyPreparedEnvironment(ctx context.Context, authority *reclamation, sessionID string, destination *core.PreparedMoveDestination, executor core.CommandExecutor) (err error) {
	_, adopted := destination.State.(core.PreparedDestinationStateAdopted)
	if !(destination.OwnsResource() && !adopted) {
		return errors.New("adopted destinations must be reclaimed through their worker environment")
	}
	instanceID, ok := destination.InstanceID()
	if !ok {
		var err error
		instanceID, err = pendingInstanceID(ctx, sessionID, destination, executor)
		if err != nil {
			return err
		}
	}
	if err := authority.recordPreparedInstance(instanceID); err != nil {
		return err
	}
	profile, region, err := awsAccess(&destination.Runtime)
	if err != nil {
		return err
	}
	if err := core.RunWithCommandExecutorContext(ctx, executor, "EC2 destination termination", func(ctx context.Context) error {
		return targets.TerminateEc2Instance(ctx, profile, region, instanceID)
	}); err != nil {
		return err
	}
	ctx, finish := core.CommandExecutorCancellationContext(ctx, executor, "EC2 destination termination wait")
	defer finish(&err)
	return NewEc2Cloud(&region, &profile, executor).withContext(ctx).WaitTerminated([]string{instanceID})
}

func argument(args []string, key string) (string, error) {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == key {
			return args[index+1], nil
		}
	}
	return "", fmt.Errorf("persisted EC2 launch lacks %s", key)
}

func awsAccess(runtimeArg *core.TargetRuntimeSettings) (string, string, error) {
	aws, ok := runtimeArg.Connection.(core.TargetConnectionAws)
	if !ok {
		return "", "", errors.New("prepared destination has no AWS access settings")
	}
	return aws.Profile, aws.Region, nil
}

func pendingInstanceID(ctx context.Context, sessionID string, destination *core.PreparedMoveDestination, executor core.CommandExecutor) (_ string, err error) {
	ctx, finish := core.CommandExecutorContext(ctx, executor, "EC2 destination lookup")
	defer finish(&err)
	token, err := argument(destination.LaunchArgs, "--client-token")
	if err != nil {
		return "", err
	}
	profile, region, err := awsAccess(&destination.Runtime)
	if err != nil {
		return "", err
	}
	cloud := NewEc2Cloud(&region, &profile, executor).withContext(ctx)
	instances, err := cloud.DescribeInstances(&ec2.DescribeInstancesInput{Filters: []types.Filter{
		{Name: aws.String("client-token"), Values: []string{token}},
		{Name: aws.String("tag:dev.mj.session"), Values: []string{sessionID}},
		{Name: aws.String("tag:dev.mj.managed"), Values: []string{"true"}},
	}})
	if err != nil {
		return "", err
	}
	var ids []string
	for _, instance := range instances {
		if instance.InstanceId != nil {
			ids = append(ids, *instance.InstanceId)
		}
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("EC2 launch cleanup cannot yet resolve a unique instance for token %s; automatic cleanup will retry", token)
	}
	return ids[0], nil
}
