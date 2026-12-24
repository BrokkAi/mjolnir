package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// RecordEc2HostTermination keeps confirmed VM loss after local cleanup.
func RecordEc2HostTermination(record *Ec2Record) error {
	if record == nil || record.Operation == "" || !record.InstanceTerminated {
		return nil
	}
	return store.RecordEc2Termination(store.Ec2TerminatedOperationRecord{
		Operation: record.Operation, InstanceID: aws.ToString(record.InstanceID), Region: record.Region, Account: record.Account, TargetName: record.Target,
	})
}

// ec2PersistConfirmedTermination writes durable SQLite proof before saving
// progress to disk, while still persisting disk progress if SQLite fails so
// AWS confirmation is never lost across a retry or interrupted destroy.
func ec2PersistConfirmedTermination(progress *Ec2Record, root string) error {
	sqlErr := RecordEc2HostTermination(progress)
	if saveErr := progress.Save(root); saveErr != nil {
		return saveErr
	}
	return sqlErr
}

// Ec2CleanupReplacedRecordLocked deletes everything the record owns. The caller owns the
// target lock. Keys and configuration disappear only after cloud cleanup.
func Ec2CleanupReplacedRecordLocked(ctx context.Context, root, configPath string, cloud *Ec2Cloud, record *Ec2Record, retainTombstone bool) error {
	cloud = cloud.withContext(ctx)
	if retainTombstone && !record.ReplacementTombstone {
		record.ReplacementTombstone = true
		if err := record.Save(root); err != nil {
			return err
		}
	}
	directory, err := record.Directory(root)
	if err != nil {
		return err
	}
	clients, err := cloud.clients(cloud.ctx)
	if err != nil {
		return err
	}
	spotRequestResolved := record.SpotRequestResolved
	if record.Spot && record.SpotRequestID == nil {
		requests, err := cloud.SpotRequests(&ec2.DescribeSpotInstanceRequestsInput{Filters: Ec2ManagedFilters(&record.Operation)})
		if err != nil {
			return err
		}
		var ids []string
		for _, request := range requests {
			switch request.State {
			case types.SpotInstanceStateOpen, types.SpotInstanceStateActive:
				id := aws.ToString(request.SpotInstanceRequestId)
				if id == "" {
					return errors.New("spot request has no ID")
				}
				ids = append(ids, id)
			case types.SpotInstanceStateClosed, types.SpotInstanceStateCancelled, types.SpotInstanceStateFailed:
			default:
				return l10n.Errorf("spot request has an unknown state; retain the operation for inspection")
			}
		}
		if len(ids) > 0 {
			if _, err := clients.ec2.CancelSpotInstanceRequests(ctx, &ec2.CancelSpotInstanceRequestsInput{SpotInstanceRequestIds: ids}); err != nil {
				return err
			}
		}
		if record.LaunchUncertain && len(requests) != 0 && !spotRequestResolved {
			updated := *record
			updated.SpotRequestResolved = true
			if err := updated.Save(root); err != nil {
				return err
			}
			spotRequestResolved = true
		}
	}
	instances, err := cloud.Instances()
	if err != nil {
		return err
	}
	if record.LaunchUncertain {
		listed, err := cloud.DescribeInstances(&ec2.DescribeInstancesInput{Filters: []types.Filter{{Name: aws.String("client-token"), Values: []string{record.Operation}}}})
		if err != nil {
			return err
		}
		for _, instance := range listed {
			if !slices.ContainsFunc(instances, func(known types.Instance) bool {
				return known.InstanceId != nil && instance.InstanceId != nil && *known.InstanceId == *instance.InstanceId
			}) {
				instances = append(instances, instance)
			}
		}
	}
	var matches []types.Instance
	for _, instance := range instances {
		if operation, ok := Ec2Tag(instance.Tags, "mj:operation"); ok && operation == record.Operation ||
			record.LaunchUncertain && aws.ToString(instance.ClientToken) == record.Operation {
			matches = append(matches, instance)
		}
	}
	if len(matches) > 1 {
		return l10n.Errorf("operation %s owns more than one VM; inspect its AWS tags before destroying it", record.Operation)
	}
	fmt.Fprintln(os.Stderr, l10n.F("Destroying %s and its sessions, disks, and owned cloud resources.", record.Target))
	// A discovered spot instance names its own request, so cancelling that ID
	// resolves the request even when request tags are missing or not visible.
	progress := *record
	if record.LaunchUncertain && record.Spot && !spotRequestResolved && len(matches) > 0 {
		if id := aws.ToString(matches[0].SpotInstanceRequestId); id != "" {
			progress.SpotRequestID = &id
			progress.SpotRequestResolved = true
			if err := progress.Save(root); err != nil {
				return err
			}
			spotRequestResolved = true
		}
	}
	if record.LaunchUncertain && record.Spot && !spotRequestResolved {
		return l10n.Errorf("launch outcome is uncertain; no spot request was found by operation tags. Retry destroy later, or check AWS and use --forget-uncertain to delete only the local record and keys")
	}
	if record.LaunchUncertain && len(matches) == 0 {
		if record.Spot {
			return l10n.Errorf("launch outcome is uncertain; instance client-token and operation tags and spot request operation tags found no instance. Retry destroy later, or check AWS and use --forget-uncertain to delete only the local record and keys")
		}
		return l10n.Errorf("launch outcome is uncertain; instance client-token and operation tags found no instance. Retry destroy later, or check AWS and use --forget-uncertain to delete only the local record and keys")
	}
	if len(matches) > 0 {
		instance := matches[0]
		if operation, ok := Ec2Tag(instance.Tags, "mj:operation"); !(ok && operation == record.Operation ||
			record.LaunchUncertain && aws.ToString(instance.ClientToken) == record.Operation) {
			return l10n.Errorf("instance ownership does not match provisioning record")
		}
		if err := ec2TerminateRecord(cloud, record, &progress, instance, spotRequestResolved, root); err != nil {
			return err
		}
	} else if record.InstanceID != nil {
		id := *record.InstanceID
		// A saved ID disappearing from tagged inventory does not authorize
		// deleting its key or config while an untagged VM might still run.
		// A terminated VM cannot run, so it does not block cleanup.
		listed, err := cloud.DescribeInstances(&ec2.DescribeInstancesInput{Filters: []types.Filter{{Name: aws.String("instance-id"), Values: []string{id}}}})
		if err != nil {
			return err
		}
		if len(listed) == 0 {
			// EC2's instance inventory is eventually consistent, so a launch
			// this build acknowledged can be absent for a short time. Older
			// records and discovered hosts never had that window: their launch
			// predates this check, so an empty result means EC2 has forgotten
			// a terminated VM and cleanup may finish.
			confirmed := record.InstanceTerminated
			if !confirmed {
				term, found, termErr := store.LoadEc2TerminatedOperation(record.Operation)
				if termErr != nil {
					return termErr
				}
				confirmed = found && term.InstanceID != "" && term.InstanceID == id &&
					(term.Region == "" || term.Region == record.Region) &&
					(term.Account == "" || term.Account == record.Account)
			}
			if (record.LaunchAcknowledged || record.InstanceMissing) && !confirmed {
				if !record.InstanceMissing {
					progress.InstanceMissing = true
					if err := progress.Save(root); err != nil {
						return err
					}
				}
				return l10n.Errorf("saved instance %s is not visible in EC2; a recent launch can be absent from inventory briefly. Retry destroy later, or check AWS and use --forget-uncertain to delete only the local record and keys", id)
			}
			if !progress.InstanceTerminated {
				progress.InstanceTerminated = true
				if err := ec2PersistConfirmedTermination(&progress, root); err != nil {
					return err
				}
			}
		} else {
			// EC2 lists the instance, so it is no longer missing even if its
			// operation tags need attention before cleanup can proceed.
			if record.InstanceMissing {
				progress.InstanceMissing = false
				if err := progress.Save(root); err != nil {
					return err
				}
			}
			if len(listed) != 1 {
				return l10n.Errorf("saved instance %s matched more than one EC2 instance; inspect its AWS tags before destroying it", id)
			}
			instance := listed[0]
			if aws.ToString(instance.InstanceId) != id {
				return l10n.Errorf("EC2 returned an unexpected instance for saved instance %s", id)
			}
			if operation, ok := Ec2Tag(instance.Tags, "mj:operation"); !ok || operation != record.Operation {
				return l10n.Errorf("saved instance %s exists without expected ownership tags; restore its tags before destroying it", id)
			}
			if err := ec2TerminateRecord(cloud, record, &progress, instance, spotRequestResolved, root); err != nil {
				return err
			}
		}
	}
	if err := RecordEc2HostTermination(&progress); err != nil {
		return err
	}
	if progress.SpotRequestID != nil {
		_, err := clients.ec2.CancelSpotInstanceRequests(ctx, &ec2.CancelSpotInstanceRequestsInput{SpotInstanceRequestIds: []string{*progress.SpotRequestID}})
		if err != nil && !Ec2AwsErrorCode(err, "InvalidSpotInstanceRequestID.NotFound") && !Ec2AwsErrorCode(err, "IncorrectState") {
			return err
		}
	}
	instanceID := ""
	if progress.InstanceID != nil {
		instanceID = *progress.InstanceID
	} else if record.InstanceID != nil {
		instanceID = *record.InstanceID
	}
	if progress.EipAllocationPending {
		if _, _, err := ec2ReconcileAddressLocked(cloud, &progress, root, false); err != nil {
			if errors.Is(err, ErrEc2ProvisionUncertainEmpty) {
				return l10n.Errorf("Elastic IP allocation outcome is uncertain for operation %s; inspect AWS before cleanup", record.Operation)
			}
			return err
		}
	}
	if err := ReleaseEc2OperationEIPsForAllocation(ctx, cloud, record.Operation, instanceID, progress.EipAllocationID); err != nil {
		return err
	}
	groups, err := cloud.SecurityGroups(&ec2.DescribeSecurityGroupsInput{Filters: Ec2ManagedFilters(&record.Operation)})
	if err != nil {
		return err
	}
	for _, group := range groups {
		if aws.ToString(group.GroupId) == "" {
			return errors.New("EC2 security group missing ID")
		}
		if _, err := clients.ec2.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: group.GroupId}); err != nil {
			return err
		}
	}
	keys, err := ec2OperationKeyPairs(ctx, clients.ec2, record.Operation)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if aws.ToString(key.KeyPairId) == "" {
			return errors.New("EC2 key pair missing ID")
		}
		if _, err := clients.ec2.DeleteKeyPair(ctx, &ec2.DeleteKeyPairInput{KeyPairId: key.KeyPairId}); err != nil {
			return err
		}
	}
	ec2RetireHostSnapshotCache(filepath.Join(directory, "id_ed25519"))
	if err := ec2RemoveConfiguration(ctx, record, root, configPath); err != nil {
		return err
	}
	if record.ReplacementTombstone {
		if err := Ec2RemoveLocalKeys(directory); err != nil {
			return err
		}
		progress.State = Ec2RecordStateCleanedUp
		return progress.Save(root)
	}
	if _, err := os.Stat(directory); err == nil {
		if err := os.RemoveAll(directory); err != nil {
			return l10n.Errorf("remove local EC2 keys %s: %w", directory, err)
		}
	}
	return nil
}

func Ec2RemoveLocalKeys(directory string) error {
	for _, name := range []string{"id_ed25519", "id_ed25519.pub", "known_hosts", "known_hosts.old"} {
		if err := os.Remove(filepath.Join(directory, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// ec2TerminateRecord terminates an instance the record owns. The confirmed
// termination is saved so a retry never depends on EC2 still listing a
// terminated VM, and a stale missing-inventory observation cannot authorize
// --forget-uncertain.
func ec2TerminateRecord(cloud *Ec2Cloud, record, progress *Ec2Record, instance types.Instance, spotRequestResolved bool, root string) error {
	id := aws.ToString(instance.InstanceId)
	if id == "" {
		return errors.New("EC2 instance missing ID")
	}
	if instance.State == nil || instance.State.Name != types.InstanceStateNameTerminated {
		clients, err := cloud.clients(cloud.ctx)
		if err != nil {
			return err
		}
		if _, err := clients.ec2.TerminateInstances(cloud.ctx, &ec2.TerminateInstancesInput{InstanceIds: []string{id}}); err != nil {
			return err
		}
		if err := cloud.WaitTerminated([]string{id}); err != nil {
			return err
		}
	}
	if record.LaunchUncertain || !record.InstanceTerminated || record.InstanceMissing {
		progress.LaunchUncertain = false
		progress.SpotRequestResolved = spotRequestResolved
		progress.InstanceID = &id
		progress.InstanceTerminated = true
		progress.InstanceMissing = false
		return ec2PersistConfirmedTermination(progress, root)
	}
	return nil
}

// ec2RetireHostSnapshotCache forgets the snapshot cache copies of a
// destroyed VM: they died with it, and the rows would otherwise retry its
// address until they expire. It never fails the destroy: the rows stay for
// the expiry sweep, which backs off the dead host.
func ec2RetireHostSnapshotCache(key string) {
	dataDirectory := core.CurrentDataLayout().Root()
	if err := core.EnsureMayControlStore(dataDirectory, "retire host snapshot cache"); err != nil {
		return
	}
	retired, err := RetireHostSnapshotCacheForSSHIdentity(key)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, l10n.F("Warning: could not forget the destroyed host's snapshot cache copies: %s", err))
	case retired != 0:
		fmt.Fprintln(os.Stderr, l10n.Count(retired, "Forgot %d snapshot cache copy on the destroyed host.", "Forgot %d snapshot cache copies on the destroyed host.", retired))
	}
}

// ec2RemoveConfiguration removes the machine and the targets the record
// created, when they are still the ones its keys reach.
func ec2RemoveConfiguration(ctx context.Context, record *Ec2Record, root, path string) error {
	directory, err := record.Directory(root)
	if err != nil {
		return err
	}
	key := filepath.Join(directory, "id_ed25519")
	machineID, err := core.NewMachineID(record.Target)
	if err != nil {
		return err
	}
	_, _, err = core.ConfigUpdateToCancellable(path, func() bool { return ctx.Err() != nil }, func(config *core.Config) (struct{}, error) {
		machine, ok := config.Machines[machineID].(core.MachineSsh)
		if ok && machine.SSH.IdentityFile != nil && core.HostPathEqual(*machine.SSH.IdentityFile, key) {
			var runtimes []string
			for id := range config.MachineRuntimes(machineID) {
				runtimes = append(runtimes, id)
			}
			for _, id := range runtimes {
				delete(config.Targets, id)
				delete(config.DisabledTargets, id)
			}
			delete(config.Machines, machineID)
		}
		return struct{}{}, nil
	})
	return err
}

// Ec2Destroy disarms and cleans a recorded operation while holding its target lock.
func Ec2Destroy(ctx context.Context, root, configPath, operation string, cloud *Ec2Cloud) error {
	record, found, err := LoadEc2Record(root, operation)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("EC2 operation %s does not exist", operation)
	}
	lock, err := Ec2LockTargetContext(ctx, root, record.Target)
	if err != nil {
		return err
	}
	defer lock.Drop()
	current, found, err := LoadEc2Record(root, operation)
	if err != nil {
		return err
	}
	if !found || current.Target != record.Target {
		return fmt.Errorf("EC2 operation %s changed while waiting for its lock", operation)
	}
	if cloud.Region != nil && *cloud.Region != current.Region {
		return fmt.Errorf("AWS region differs from recorded EC2 host")
	}
	if cloud.AwsProfile != nil && (current.AwsProfile == nil || *cloud.AwsProfile != *current.AwsProfile) {
		return fmt.Errorf("AWS profile differs from recorded EC2 host")
	}
	if current.State != Ec2RecordStateActive {
		current.DestroyRequested = true
		if err := current.Save(root); err != nil {
			return err
		}
		directory, err := current.Directory(root)
		if err != nil {
			return err
		}
		if err := RecordEc2HostTermination(current); err != nil {
			return err
		}
		if current.ReplacementTombstone {
			return Ec2RemoveLocalKeys(directory)
		}
		return os.RemoveAll(directory)
	}
	resolved := NewEc2Cloud(&current.Region, current.AwsProfile, cloud.Executor)
	resolved.loadConfig = cloud.loadConfig
	cloud = resolved.withContext(ctx)
	account, err := cloud.Account(ctx)
	if err != nil {
		return err
	}
	if account != current.Account {
		return fmt.Errorf("AWS account %s differs from recorded account %s", account, current.Account)
	}
	current.DestroyRequested = true
	if err := current.Save(root); err != nil {
		return err
	}
	return Ec2CleanupReplacedRecordLocked(ctx, root, configPath, cloud, current, current.ReplacementTombstone)
}
