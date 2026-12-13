package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ec2DescribeListed is the instances a describe-instances call with the
// filters lists, or an error when its answer lacks a list.
func ec2DescribeListed(cloud *Ec2Cloud, filters []any) ([]any, error) {
	response, err := cloud.Ec2("describe-instances", Ec2Object("Filters", filters))
	if err != nil {
		return nil, err
	}
	reservations, err := RequiredArray(ValueMember(response, "Reservations"), "AWS returned no Reservations")
	if err != nil {
		return nil, err
	}
	var listed []any
	for _, reservation := range reservations {
		instances, err := RequiredArray(ValueMember(reservation, "Instances"), "AWS returned no Instances")
		if err != nil {
			return nil, err
		}
		listed = append(listed, instances...)
	}
	return listed, nil
}

// ec2CleanupRecord deletes everything the record owns. The caller owns the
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
	spotRequestResolved := record.SpotRequestResolved
	if record.Spot && record.SpotRequestID == nil {
		answer, err := cloud.Ec2("describe-spot-instance-requests", Ec2Object("Filters", Ec2ManagedFilters(&record.Operation)))
		if err != nil {
			return err
		}
		requests, err := RequiredArray(ValueMember(answer, "SpotInstanceRequests"), "AWS returned no SpotInstanceRequests")
		if err != nil {
			return err
		}
		for _, request := range requests {
			state, _ := ValueString(ValueMember(request, "State"))
			switch state {
			case "open", "active", "closed", "cancelled", "failed":
			default:
				return l10n.Errorf("spot request has an unknown state; retain the operation for inspection")
			}
		}
		var ids []any
		for _, request := range requests {
			if ValueIs(ValueMember(request, "State"), "open") || ValueIs(ValueMember(request, "State"), "active") {
				id, err := RequiredString(ValueMember(request, "SpotInstanceRequestId"), "spot request has no ID")
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			if _, err := cloud.Ec2("cancel-spot-instance-requests", Ec2Object("SpotInstanceRequestIds", ids)); err != nil {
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
		listed, err := ec2DescribeListed(cloud, []any{Ec2Object("Name", "client-token", "Values", []any{record.Operation})})
		if err != nil {
			return err
		}
		for _, instance := range listed {
			if !slices.ContainsFunc(instances, func(known any) bool {
				return jsonvalue.Equal(ValueMember(known, "InstanceId"), ValueMember(instance, "InstanceId"))
			}) {
				instances = append(instances, instance)
			}
		}
	}
	var matches []any
	for _, instance := range instances {
		if operation, ok := Ec2Tag(instance, "mj:operation"); ok && operation == record.Operation ||
			record.LaunchUncertain && ValueIs(ValueMember(instance, "ClientToken"), record.Operation) {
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
		if id, ok := ValueString(ValueMember(matches[0], "SpotInstanceRequestId")); ok {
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
		if operation, ok := Ec2Tag(instance, "mj:operation"); !(ok && operation == record.Operation ||
			record.LaunchUncertain && ValueIs(ValueMember(instance, "ClientToken"), record.Operation)) {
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
		listed, err := ec2DescribeListed(cloud, []any{Ec2Object("Name", "instance-id", "Values", []any{id})})
		if err != nil {
			return err
		}
		if len(listed) == 0 {
			// EC2's instance inventory is eventually consistent, so a launch
			// this build acknowledged can be absent for a short time. Older
			// records and discovered hosts never had that window: their launch
			// predates this check, so an empty result means EC2 has forgotten
			// a terminated VM and cleanup may finish.
			if (record.LaunchAcknowledged || record.InstanceMissing) && !record.InstanceTerminated {
				if !record.InstanceMissing {
					progress.InstanceMissing = true
					if err := progress.Save(root); err != nil {
						return err
					}
				}
				return l10n.Errorf("saved instance %s is not visible in EC2; a recent launch can be absent from inventory briefly. Retry destroy later, or check AWS and use --forget-uncertain to delete only the local record and keys", id)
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
			if operation, ok := Ec2Tag(instance, "mj:operation"); !ok || operation != record.Operation {
				return l10n.Errorf("saved instance %s exists without expected ownership tags; restore its tags before destroying it", id)
			}
			if err := ec2TerminateRecord(cloud, record, &progress, instance, spotRequestResolved, root); err != nil {
				return err
			}
		}
	}
	if progress.SpotRequestID != nil {
		_, err := cloud.Ec2("cancel-spot-instance-requests", Ec2Object("SpotInstanceRequestIds", []any{*progress.SpotRequestID}))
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
		request := Ec2Object("Filters", Ec2ManagedFilters(&record.Operation))
		if progress.EipAllocationID != nil {
			request = Ec2Object("AllocationIds", []any{*progress.EipAllocationID})
		}
		result, err := cloud.Ec2("describe-addresses", request)
		if err != nil {
			return err
		}
		addresses, err := RequiredArray(ValueMember(result, "Addresses"), "AWS returned no Addresses")
		if err != nil {
			return err
		}
		if len(addresses) == 0 {
			return l10n.Errorf("Elastic IP allocation outcome is uncertain for operation %s; inspect AWS before cleanup", record.Operation)
		}
	}
	if err := ReleaseEc2OperationEIPs(ctx, cloud, record.Operation, instanceID); err != nil {
		return err
	}
	if progress.EipAllocationPending {
		progress.EipAllocationPending = false
		if err := progress.Save(root); err != nil {
			return err
		}
	}
	groups, err := cloud.Ec2("describe-security-groups", Ec2Object("Filters", Ec2ManagedFilters(&record.Operation)))
	if err != nil {
		return err
	}
	listedGroups, err := RequiredArray(ValueMember(groups, "SecurityGroups"), "AWS returned no SecurityGroups")
	if err != nil {
		return err
	}
	for _, group := range listedGroups {
		if _, err := cloud.Ec2("delete-security-group", Ec2Object("GroupId", ValueMember(group, "GroupId"))); err != nil {
			return err
		}
	}
	keys, err := cloud.Ec2("describe-key-pairs", Ec2Object("Filters", Ec2ManagedFilters(&record.Operation)))
	if err != nil {
		return err
	}
	listedKeys, err := RequiredArray(ValueMember(keys, "KeyPairs"), "AWS returned no KeyPairs")
	if err != nil {
		return err
	}
	for _, key := range listedKeys {
		if _, err := cloud.Ec2("delete-key-pair", Ec2Object("KeyPairId", ValueMember(key, "KeyPairId"))); err != nil {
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
func ec2TerminateRecord(cloud *Ec2Cloud, record, progress *Ec2Record, instance any, spotRequestResolved bool, root string) error {
	if !ValueIs(ValueMember(ValueMember(instance, "State"), "Name"), "terminated") {
		instanceIDs := []any{ValueMember(instance, "InstanceId")}
		if _, err := cloud.Ec2("terminate-instances", Ec2Object("InstanceIds", instanceIDs)); err != nil {
			return err
		}
		if _, err := cloud.Call("ec2", []string{"wait", "instance-terminated"}, Ec2Object("InstanceIds", instanceIDs)); err != nil {
			return err
		}
	}
	if record.LaunchUncertain || !record.InstanceTerminated || record.InstanceMissing {
		progress.LaunchUncertain = false
		progress.SpotRequestResolved = spotRequestResolved
		progress.InstanceID = nil
		if id, ok := ValueString(ValueMember(instance, "InstanceId")); ok {
			progress.InstanceID = &id
		}
		progress.InstanceTerminated = true
		progress.InstanceMissing = false
		return progress.Save(root)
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
	cloudCopy := *cloud
	if cloudCopy.Region != nil && *cloudCopy.Region != current.Region {
		return fmt.Errorf("AWS region differs from recorded EC2 host")
	}
	if cloudCopy.AwsProfile != nil && (current.AwsProfile == nil || *cloudCopy.AwsProfile != *current.AwsProfile) {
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
		if current.ReplacementTombstone {
			return Ec2RemoveLocalKeys(directory)
		}
		return os.RemoveAll(directory)
	}
	cloudCopy.Region = &current.Region
	cloudCopy.AwsProfile = current.AwsProfile
	cloud = &cloudCopy
	cloud = cloud.withContext(ctx)
	identity, err := cloud.Call("sts", []string{"get-caller-identity"}, Ec2Object())
	if err != nil {
		return err
	}
	account, err := RequiredString(ValueMember(identity, "Account"), "AWS identity has no account ID")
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
