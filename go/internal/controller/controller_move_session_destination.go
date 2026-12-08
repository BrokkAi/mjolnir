// Port of mj-controller/src/controller/move_session/destination.rs.

// Cleanup of a recorded EC2 destination; no provisioning or Move recovery.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// One bounded cleanup attempt; the daemon retries durable failures with backoff.
//
// Changed from the generated declaration: it takes the context that carries
// the caller's worker permit, which Rust's `retire_owned_environment` finds in
// the task.
func (c *Controller) CleanupPreparedMoveDestination(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) error {
	cleanup := &moveCleanupExecutor{inner: executor}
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
		index := slices.IndexFunc(environments, func(environment store.EnvironmentRecord) bool {
			stored := environment.Placement.Target
			return stored != nil && stored.SameResource(adopted.Target)
		})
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
	return store.SaveMoveOperation(operation)
}

func destroyPreparedEnvironment(authority *reclamation, sessionID string, destination *core.PreparedMoveDestination, executor core.CommandExecutor) error {
	_, adopted := destination.State.(core.PreparedDestinationStateAdopted)
	if !(destination.OwnsResource() && !adopted) {
		return errors.New("adopted destinations must be reclaimed through their worker environment")
	}
	instanceID, ok := destination.InstanceID()
	if !ok {
		var err error
		instanceID, err = pendingInstanceID(sessionID, destination, executor)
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
	terminate, err := targets.TerminateEc2InstanceCommand(profile, region, instanceID)
	if err != nil {
		return err
	}
	if _, err := targets.ExecuteChecked(executor, terminate); err != nil {
		return err
	}
	_, err = targets.ExecuteChecked(executor, core.NewCommandSpec("aws", []string{
		"--profile", profile,
		"--region", region,
		"ec2",
		"wait",
		"instance-terminated",
		"--instance-ids",
		instanceID,
	}).WithPurpose("confirm EC2 Move destination termination"))
	return err
}

// moveCleanupExecutor runs cleanup commands through the inner executor's
// cleanup path. Like the Rust wrapper it forwards only what that lists, so
// the trait defaults hold for the rest: cancellation is not requested,
// notices are dropped and streamed stdin is refused.
//
// Changed from the generated declaration: it is not generic; the field is the
// inner `core.CommandExecutor`, and it embeds `core.CommandExecutorDefaults`
// so it implements that interface.
type moveCleanupExecutor struct {
	core.CommandExecutorDefaults
	inner core.CommandExecutor
}

// Rust: `CommandExecutor::execute_to_file`.
func (m *moveCleanupExecutor) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	return core.ExecuteCommandToFile(m.inner, command, output)
}

// Rust: `CommandExecutor::pause_deadline`.
func (m *moveCleanupExecutor) PauseDeadline() *core.DeadlinePause {
	return m.inner.PauseDeadline()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (m *moveCleanupExecutor) CancellationRequestedWithoutDeadline() bool {
	return m.inner.CancellationRequestedWithoutDeadline()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (m *moveCleanupExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return m.inner.ExecuteWithoutDeadline(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (m *moveCleanupExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return m.inner.ExecuteWithStdinWithoutDeadline(command, input)
}

// Rust: `CommandExecutor::execute`.
func (m *moveCleanupExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return m.inner.ExecuteCleanup(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup`.
func (m *moveCleanupExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return m.Execute(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup_with_timeout`.
func (m *moveCleanupExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return m.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (m *moveCleanupExecutor) ShutdownInterrupted() bool {
	return m.inner.ShutdownInterrupted()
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

func pendingInstanceID(sessionID string, destination *core.PreparedMoveDestination, executor core.CommandExecutor) (string, error) {
	token, err := argument(destination.LaunchArgs, "--client-token")
	if err != nil {
		return "", err
	}
	profile, region, err := awsAccess(&destination.Runtime)
	if err != nil {
		return "", err
	}
	output, err := targets.ExecuteChecked(executor, core.NewCommandSpec("aws", []string{
		"--profile",
		profile,
		"--region",
		region,
		"ec2",
		"describe-instances",
		"--filters",
		fmt.Sprintf("Name=client-token,Values=%s", token),
		fmt.Sprintf("Name=tag:dev.mj.session,Values=%s", sessionID),
		"Name=tag:dev.mj.managed,Values=true",
		"--output",
		"json",
	}).WithPurpose("reconcile EC2 Move launch acknowledgement"))
	if err != nil {
		return "", err
	}
	var parsed any
	if err := json.Unmarshal(output.Stdout, &parsed); err != nil {
		return "", err
	}
	var ids []string
	if object, ok := parsed.(map[string]any); ok {
		reservations, _ := object["Reservations"].([]any)
		for _, reservation := range reservations {
			reservation, _ := reservation.(map[string]any)
			instances, _ := reservation["Instances"].([]any)
			for _, instance := range instances {
				instance, _ := instance.(map[string]any)
				if id, ok := instance["InstanceId"].(string); ok {
					ids = append(ids, id)
				}
			}
		}
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("EC2 launch cleanup cannot yet resolve a unique instance for token %s; automatic cleanup will retry", token)
	}
	return ids[0], nil
}
