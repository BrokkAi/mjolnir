// Port of mj-cli/src/ec2.rs: `mj ec2 list`, `destroy` and `tune`, and the
// cleanup that deletes a host's cloud resources, keys and configuration.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// ec2PrettyJSON is serde_json::to_string_pretty of a Value.
func ec2PrettyJSON(value any) (string, error) {
	compact, err := jsonvalue.Marshal(value)
	if err != nil {
		return "", err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		return "", err
	}
	return pretty.String(), nil
}

// The states and the note the inventory makes up for a row it has no instance
// for. They are the text of the JSON form, which stays English; the table
// words them through ec2DisplayState and ec2DisplayDiscovery.
const (
	ec2StateInventoryUnavailable = "inventory unavailable"
	ec2StateIncomplete           = "incomplete or no longer in AWS inventory"
	ec2StateAttemptsCleanedUp    = "attempts cleaned up"
	ec2StateUncertainLaunch      = "uncertain launch"
	ec2StateInstanceNotVisible   = "instance not visible; retry destroy"

	ec2DiscoveryOnDemand = "list searched instance operation tags; destroy searches instance client-token and operation tags"
	ec2DiscoverySpot     = "list searched instance operation tags; destroy searches instance client-token and operation tags, and spot request operation tags"
)

// ec2DisplayState is a row's state as the table words it: a state the
// inventory made up in the person's language, one of EC2's own as EC2 names
// it.
func ec2DisplayState(state string) string {
	switch state {
	case ec2StateInventoryUnavailable:
		return l10n.T("inventory unavailable")
	case ec2StateIncomplete:
		return l10n.T("incomplete or no longer in AWS inventory")
	case ec2StateAttemptsCleanedUp:
		return l10n.T("attempts cleaned up")
	case ec2StateUncertainLaunch:
		return l10n.T("uncertain launch")
	case ec2StateInstanceNotVisible:
		return l10n.T("instance not visible; retry destroy")
	}
	return state
}

// ec2DisplayDiscovery is the note on how an uncertain launch is looked for,
// as the table words it.
func ec2DisplayDiscovery(discovery string) string {
	switch discovery {
	case ec2DiscoveryOnDemand:
		return l10n.T("list searched instance operation tags; destroy searches instance client-token and operation tags")
	case ec2DiscoverySpot:
		return l10n.T("list searched instance operation tags; destroy searches instance client-token and operation tags, and spot request operation tags")
	}
	return discovery
}

// ec2TextField is the text of a member of a row, or `-`.
func ec2TextField(value any, key string) string {
	if text, ok := valueString(valueMember(value, key)); ok {
		return text
	}
	return "-"
}

// ec2Optional is `json!(option)`.
func ec2Optional(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// ec2Inventory is every managed host the AWS inventory and the local
// records know of, and whether every region could be read.
func ec2Inventory(args ec2CommandList, root string) ([]jsonvalue.Object, bool, error) {
	saved, err := ec2Records(root)
	if err != nil {
		return nil, false, err
	}
	var regions []*string
	if args.aws.region != nil {
		regions = append(regions, args.aws.region)
	} else {
		known := map[string]struct{}{}
		for index := range saved {
			record := &saved[index]
			if !ec2SameProfile(record.AwsProfile, args.aws.awsProfile) {
				continue
			}
			known[record.Region] = struct{}{}
			for _, attempt := range record.Attempts {
				known[attempt.Region] = struct{}{}
			}
		}
		names := make([]string, 0, len(known))
		for name := range known {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			regions = append(regions, &name)
		}
		if len(regions) == 0 {
			regions = append(regions, nil)
		}
	}
	var rows []jsonvalue.Object
	complete := true
	for _, region := range regions {
		options := args.aws
		options.region = region
		cloud := newEc2Cloud(options)
		instances, err := cloud.Instances()
		if err != nil {
			// A region not opted in must not hide hosts in other regions.
			// Other inventory errors remain visible and fail the command.
			if refused, isRefusal := ec2RefusalOf(err, false); !isRefusal || refused != ec2RefusalRegion {
				complete = false
			}
			rows = append(rows, ec2Object("region", ec2Optional(region), "state", ec2StateInventoryUnavailable, "error", err.Error()))
			continue
		}
		for _, instance := range instances {
			market := "on-demand"
			if instance.InstanceLifecycle == types.InstanceLifecycleTypeSpot {
				market = "spot"
			}
			target, hasTarget := ec2Tag(instance.Tags, "mj:target")
			operation, hasOperation := ec2Tag(instance.Tags, "mj:operation")
			rows = append(rows, ec2Object(
				"instance_id", ec2Optional(instance.InstanceId),
				"target", ec2Optional(ec2Present(target, hasTarget)),
				"operation", ec2Optional(ec2Present(operation, hasOperation)),
				"state", ec2InstanceState(instance),
				"instance_type", ec2Enum(string(instance.InstanceType)),
				"zone", ec2InstanceZone(instance),
				"public_ip", ec2Optional(instance.PublicIpAddress),
				"region", ec2Optional(region),
				"market", market,
			))
		}
	}
	for index := range saved {
		record := &saved[index]
		if args.aws.region != nil && *args.aws.region != record.Region || !ec2SameProfile(args.aws.awsProfile, record.AwsProfile) {
			continue
		}
		existing := slices.IndexFunc(rows, func(row jsonvalue.Object) bool {
			return valueIs(valueMember(row, "operation"), record.Operation)
		})
		inInventory := existing >= 0
		if !inInventory {
			state := ec2StateIncomplete
			if record.State == ec2RecordStateCleanedUp {
				state = ec2StateAttemptsCleanedUp
			}
			rows = append(rows, ec2Object(
				"instance_id", ec2Optional(record.InstanceID), "target", record.Target, "operation", record.Operation,
				"state", state, "region", record.Region,
			))
			existing = len(rows) - 1
		}
		row := &rows[existing]
		market := "on-demand"
		if record.Spot {
			market = "spot"
		}
		row.Set("market", market)
		if record.LaunchUncertain {
			row.Set("state", ec2StateUncertainLaunch)
			row.Set("client_token", record.Operation)
			discovery := ec2DiscoveryOnDemand
			if record.Spot {
				discovery = ec2DiscoverySpot
			}
			row.Set("discovery", discovery)
		} else if record.InstanceMissing && !inInventory {
			row.Set("state", ec2StateInstanceNotVisible)
		}
		attempts, err := ec2AttemptsValue(record.Attempts)
		if err != nil {
			return nil, false, err
		}
		row.Set("attempts", attempts)
	}
	return rows, complete, nil
}

// ec2Present is the text when found, or no text.
func ec2Present(text string, found bool) *string {
	if !found {
		return nil
	}
	return &text
}

func ec2SameProfile(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// ec2List prints the inventory.
func ec2List(args ec2CommandList, root string) error {
	rows, complete, err := ec2Inventory(args, root)
	if err != nil {
		return err
	}
	if args.json {
		values := make([]any, len(rows))
		for index, row := range rows {
			values[index] = row
		}
		text, err := ec2PrettyJSON(values)
		if err != nil {
			return err
		}
		fmt.Println(text)
	} else {
		fmt.Println(strings.Join([]string{
			l10n.T("TARGET"), l10n.T("INSTANCE"), l10n.T("TYPE"), l10n.T("ZONE"), l10n.T("REGION"),
			l10n.T("MARKET"), l10n.T("STATE"), l10n.T("PUBLIC IP"), l10n.T("OPERATION"),
		}, "\t"))
		for _, row := range rows {
			printReportLine(fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s",
				ec2TextField(row, "target"),
				ec2TextField(row, "instance_id"),
				ec2TextField(row, "instance_type"),
				ec2TextField(row, "zone"),
				ec2TextField(row, "region"),
				ec2TextField(row, "market"),
				ec2DisplayState(ec2TextField(row, "state")),
				ec2TextField(row, "public_ip"),
				ec2TextField(row, "operation")))
			if token, ok := valueString(valueMember(row, "client_token")); ok {
				printReportLine("  " + l10n.F("Client token: %s; discovery: %s", token, ec2DisplayDiscovery(ec2TextField(row, "discovery"))))
			}
			if message, ok := valueString(valueMember(row, "error")); ok {
				fmt.Printf("  %s\n", core.VisibleReport(message))
			}
			if attempts, ok := valueArray(valueMember(row, "attempts")); ok {
				for _, value := range attempts {
					encoded, err := jsonvalue.Marshal(value)
					if err != nil {
						return err
					}
					var attempt ec2Attempt
					if err := json.Unmarshal(encoded, &attempt); err != nil {
						return err
					}
					fmt.Printf("  %s\n", ec2AttemptText(&attempt))
				}
			}
		}
	}
	if !complete {
		return l10n.Errorf("some regions could not be inventoried; see inventory errors above")
	}
	return nil
}

// ec2ExactRecord bypasses unrelated records only for a present operation ID.
func ec2ExactRecord(root, host string) (*ec2Record, bool, error) {
	probe := ec2Record{Operation: host}
	dir, err := probe.Directory(root)
	if err != nil {
		return nil, false, nil
	}
	if _, err := os.Stat(filepath.Join(dir, "resources.json")); err != nil {
		return nil, false, nil
	}
	record, found, err := controller.LoadEc2Record(root, host)
	return record, found, err
}

// ec2FindRecord is the one record the selector names.
func ec2FindRecord(root, host string) (*ec2Record, error) {
	if record, found, err := ec2ExactRecord(root, host); err != nil || found {
		return record, err
	}
	saved, err := ec2Records(root)
	if err != nil {
		return nil, err
	}
	for index := range saved {
		if saved[index].Operation == host {
			return &saved[index], nil
		}
	}
	var matches []*ec2Record
	for index := range saved {
		if !saved[index].MatchesSelector(host) {
			continue
		}
		matches = append(matches, &saved[index])
	}
	if len(matches) == 0 {
		return nil, nil
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return nil, err
	}
	machine, ok := config.Machines[core.MachineID(host)].(core.MachineSsh)
	if ok && machine.SSH.IdentityFile != nil {
		for _, record := range matches {
			directory, err := record.Directory(root)
			if err != nil {
				return nil, err
			}
			if record.Target == host && core.HostPathEqual(*machine.SSH.IdentityFile, filepath.Join(directory, "id_ed25519")) {
				for _, other := range matches {
					if other != record && other.State != ec2RecordStateCleanedUp {
						fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Another operation remains; clean it up with %s.", core.MjCommand(fmt.Sprintf("ec2 destroy %s --region %s", other.Operation, other.Region)))))
					}
				}
				return record, nil
			}
		}
	}
	return nil, l10n.Errorf("multiple provisioning records match %s; use an operation ID", host)
}

// ec2HostLocation is what destroy learns about its selector before it waits
// for the target's lock.
type ec2HostLocation struct {
	target string
	// instance is needed only for managed hosts without a local record.
	// Local discovery retains no record snapshot across the wait for the
	// target lock.
	instance *types.Instance
}

func ec2LocateHost(args ec2CommandDestroy, root string) (ec2HostLocation, error) {
	if record, found, err := ec2ExactRecord(root, args.host); err != nil {
		return ec2HostLocation{}, err
	} else if found {
		return ec2HostLocation{target: record.Target}, nil
	}
	saved, err := ec2Records(root)
	if err != nil {
		return ec2HostLocation{}, err
	}
	for index := range saved {
		if saved[index].Operation == args.host {
			return ec2HostLocation{target: saved[index].Target}, nil
		}
	}
	var matched []*ec2Record
	for index := range saved {
		if saved[index].MatchesSelector(args.host) {
			matched = append(matched, &saved[index])
		}
	}
	if len(matched) > 0 {
		record := matched[0]
		// Saving a replacement can briefly expose both history and its new
		// operation. Discovery needs only their common lock name.
		for _, other := range matched[1:] {
			if other.Target != record.Target {
				return ec2HostLocation{}, l10n.Errorf("multiple targets match %s; use an operation ID", args.host)
			}
		}
		return ec2HostLocation{target: record.Target}, nil
	}
	cloud := newEc2Cloud(args.aws)
	instances, err := cloud.Instances()
	if err != nil {
		return ec2HostLocation{}, err
	}
	var candidates, live []*types.Instance
	for i := range instances {
		instance := &instances[i]
		target, _ := ec2Tag(instance.Tags, "mj:target")
		operation, _ := ec2Tag(instance.Tags, "mj:operation")
		if aws.ToString(instance.InstanceId) == args.host || target == args.host || operation == args.host {
			candidates = append(candidates, instance)
			if !ec2InstanceTerminated(*instance) {
				live = append(live, instance)
			}
		}
	}
	if len(live) > 0 {
		candidates = live
	}
	if len(candidates) > 1 {
		return ec2HostLocation{}, l10n.Errorf("multiple VMs match %s; use an instance or operation ID", args.host)
	}
	if len(candidates) == 0 {
		return ec2HostLocation{}, l10n.Errorf("no mj-managed host or local provisioning operation matches %s", core.RustDebugString(args.host))
	}
	target, ok := ec2Tag(candidates[0].Tags, "mj:target")
	if !ok {
		return ec2HostLocation{}, l10n.Errorf("managed instance has no target tag")
	}
	return ec2HostLocation{target: target, instance: candidates[0]}, nil
}

func ec2Destroy(args ec2CommandDestroy, root string) error {
	return ec2DestroyContext(context.Background(), args, root)
}

func ec2DestroyContext(ctx context.Context, args ec2CommandDestroy, root string) error {
	location, err := ec2LocateHost(args, root)
	if err != nil {
		return err
	}
	return ec2DestroyLocatedContext(ctx, args, root, location)
}

func ec2DestroyLocated(args ec2CommandDestroy, root string, location ec2HostLocation) error {
	return ec2DestroyLocatedContext(context.Background(), args, root, location)
}

func ec2DestroyLocatedContext(ctx context.Context, args ec2CommandDestroy, root string, location ec2HostLocation) error {
	// Only the owner of this lock chooses which operation the selector means.
	// A capacity search can replace its record while destroy waits for it.
	lock, err := ec2LockTargetContext(ctx, root, location.target)
	if err != nil {
		return err
	}
	defer lock.Drop()
	saved, err := ec2FindRecord(root, args.host)
	if err != nil {
		return err
	}
	if saved == nil && location.instance == nil {
		return l10n.Errorf("provisioning operation %s no longer exists", core.RustDebugString(args.host))
	}
	if saved != nil && saved.Target != location.target {
		return l10n.Errorf("EC2 selector changed targets while waiting for its lock")
	}
	if saved != nil && (args.forgetUncertain || saved.State != ec2RecordStateActive) {
		warnEc2RecordsOwner(root)
	}
	if args.forgetUncertain {
		if saved == nil {
			return l10n.Errorf("--forget-uncertain requires a local record")
		}
		if !saved.LaunchUncertain && !saved.InstanceMissing && !saved.EipAllocationPending {
			return l10n.Errorf("--forget-uncertain applies only to an uncertain launch or an instance EC2 did not list")
		}
		if saved.InstanceMissing && !saved.LaunchUncertain {
			if err := ec2EnsureInstanceNotRunning(saved, args.aws); err != nil {
				return err
			}
			instanceID := "-"
			if saved.InstanceID != nil {
				instanceID = *saved.InstanceID
			}
			printReportLine(l10n.F("Forgot local operation %s and its keys; EC2 does not list instance %s as running, and AWS resources and configuration were not deleted.",
				saved.Operation, instanceID))
		} else {
			printReportLine(l10n.F("Forgot local operation %s and its keys; AWS resources and configuration were not checked or deleted.", saved.Operation))
		}
		saved.DestroyRequested = true
		if err := saved.Save(root); err != nil {
			return err
		}
		directory, err := saved.Directory(root)
		if err != nil {
			return err
		}
		return os.RemoveAll(directory)
	}
	if saved != nil && saved.State != ec2RecordStateActive {
		if (args.aws.region != nil && *args.aws.region != saved.Region) || (args.aws.awsProfile != nil && !ec2SameProfile(args.aws.awsProfile, saved.AwsProfile)) {
			return l10n.Errorf("AWS region/profile differs from the saved host; use the recorded region/profile")
		}
		if err := controller.Ec2DestroyInactiveLocked(root, saved); err != nil {
			return err
		}
		printReportLine(l10n.Fc("EC2 host", "Destroyed %s.", saved.Target))
		return nil
	}
	options := args.aws
	if saved != nil {
		if options.region == nil {
			region := saved.Region
			options.region = &region
		}
		if options.awsProfile == nil {
			options.awsProfile = saved.AwsProfile
		}
		if options.region == nil || *options.region != saved.Region || !ec2SameProfile(options.awsProfile, saved.AwsProfile) {
			return l10n.Errorf("AWS region/profile differs from the saved host; use the recorded region/profile")
		}
	}
	cloud := newEc2Cloud(options)
	account, err := cloud.Account(ctx)
	if err != nil {
		return err
	}
	var record ec2Record
	if saved != nil {
		if saved.Account != account {
			return l10n.Errorf("AWS account %s differs from the host's account %s; select its original credentials", account, saved.Account)
		}
		record = *saved
	} else {
		if location.instance == nil {
			return l10n.Errorf("managed host disappeared before teardown")
		}
		instance := location.instance
		operation, ok := ec2Tag(instance.Tags, "mj:operation")
		if !ok {
			return l10n.Errorf("managed instance has no operation tag")
		}
		if options.region == nil {
			return l10n.Errorf("pass --region when destroying a host with no local record")
		}
		record = ec2Record{
			Account:    account,
			Operation:  operation,
			Target:     location.target,
			Region:     *options.region,
			AwsProfile: options.awsProfile,
			Spot:       instance.InstanceLifecycle == types.InstanceLifecycleTypeSpot,
			State:      ec2RecordStateActive,
			Attempts:   []ec2Attempt{},
		}
		record.InstanceID = instance.InstanceId
		record.SpotRequestID = instance.SpotInstanceRequestId
	}
	terminated := record.InstanceTerminated || (saved == nil && ec2InstanceTerminated(*location.instance))
	if err := ec2BeginDestroy(&record, root, terminated, args.force); err != nil {
		return err
	}
	if err := controller.Ec2CleanupDestroyLocked(ctx, root, core.ConfigPath(), cloud, &record, args.force); err != nil {
		return err
	}
	printReportLine(l10n.Fc("EC2 host", "Destroyed %s.", record.Target))
	return nil
}

// ec2EnsureInstanceNotRunning refuses to forget an acknowledged instance EC2
// still lists. Inventory can catch up between a failed destroy and an
// immediate --forget-uncertain, and forgetting would delete the only local
// record and key of a running VM.
func ec2EnsureInstanceNotRunning(record *ec2Record, args ec2AwsArgs) error {
	if record.InstanceID == nil {
		return nil
	}
	id := *record.InstanceID
	differs := l10n.Errorf("AWS region/profile differs from the saved host; use the recorded region/profile")
	if args.region != nil && *args.region != record.Region {
		return differs
	}
	if args.awsProfile != nil && !ec2SameProfile(args.awsProfile, record.AwsProfile) {
		return differs
	}
	region := record.Region
	cloud := newEc2Cloud(ec2AwsArgs{region: &region, awsProfile: record.AwsProfile})
	account, err := cloud.Account(context.Background())
	if err != nil {
		return err
	}
	if account != record.Account {
		return l10n.Errorf("AWS account %s differs from the host's account %s; select its original credentials", account, record.Account)
	}
	instances, err := cloud.DescribeInstances(&ec2.DescribeInstancesInput{Filters: []types.Filter{{Name: aws.String("instance-id"), Values: []string{id}}}})
	if err != nil {
		return err
	}
	for _, instance := range instances {
		if !ec2InstanceTerminated(instance) {
			return l10n.Errorf("EC2 still lists instance %s; run destroy without --forget-uncertain", id)
		}
	}
	return nil
}

func ec2CleanupRecordContext(ctx context.Context, cloud *controller.Ec2Cloud, record *ec2Record, root string) error {
	return controller.Ec2CleanupReplacedRecordLocked(ctx, root, core.ConfigPath(), cloud, record)
}

// ec2Tune re-applies the tuning the bootstrap installs to a host that
// already exists: the kernel limits land from the same script, over SSH,
// with sudo.
func ec2Tune(args ec2CommandTune) error {
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	machine, ok := config.Machines[core.MachineID(args.host)].(core.MachineSsh)
	if !ok {
		return l10n.Errorf("no ssh machine named %s; check the name with `%s`", core.RustDebugString(args.host), core.MjCommand("ec2 list"))
	}
	ssh := machine.SSH
	fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Applying mj's kernel limits to %s (%s).", args.host, ssh.Host)))
	if _, err := ec2ExecuteSSH(&ssh, "sudo bash -s", []byte(ec2SysctlScript)); err != nil {
		return err
	}
	readback, err := ec2ExecuteSSH(&ssh,
		"printf 'fs.inotify.max_user_instances='; cat /proc/sys/fs/inotify/max_user_instances;"+
			"printf 'kernel.keys.maxkeys='; cat /proc/sys/kernel/keys/maxkeys", nil)
	if err != nil {
		return err
	}
	stdout := core.LossyUTF8(readback.Stdout)
	value := func(key string) string {
		for _, line := range rustLines(stdout) {
			if rest, found := strings.CutPrefix(line, key); found {
				return rest
			}
		}
		return "?"
	}
	fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("%s now allows %s inotify instances and %s kernel keys per user.",
		args.host, value("fs.inotify.max_user_instances="), value("kernel.keys.maxkeys="))))
	return nil
}

func ec2Enum(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func ec2InstanceState(instance types.Instance) any {
	if instance.State == nil {
		return nil
	}
	return ec2Enum(string(instance.State.Name))
}
func ec2InstanceZone(instance types.Instance) any {
	if instance.Placement == nil {
		return nil
	}
	return ec2Optional(instance.Placement.AvailabilityZone)
}
func ec2InstanceTerminated(instance types.Instance) bool {
	return instance.State != nil && instance.State.Name == types.InstanceStateNameTerminated
}

// Under the target lock, publish either a SQLite claim or a pre-startup
// record before a first daemon can start accepting sessions.
func ec2BeginDestroy(record *ec2Record, root string, terminated, force bool) error {
	if _, err := record.Directory(root); err != nil {
		return err
	}
	warnEc2RecordsOwner(root)
	fence, err := controller.AcquireDaemonStoreFence()
	if err != nil {
		return err
	}
	defer fence.Drop()
	if !terminated {
		if err := ec2ClaimDestroy(record, force); err != nil {
			return err
		}
	}
	record.DestroyRequested = true
	return record.Save(root)
}

func ec2ClaimDestroy(record *ec2Record, force bool) error {
	blocking, err := store.ClaimEc2Destroy(record.Operation, record.InstanceID, record.Target, force)
	if err != nil {
		if force {
			free, probeErr := controller.ControllerStoreGuardLockIsFree()
			if probeErr != nil {
				return probeErr
			}
			if !free {
				return l10n.Errorf("Cannot block new sessions on %s (%s) while the daemon owns the store. Retry after the database is available. Error: %w", record.Target, record.Operation, err)
			}
			fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Warning: could not block new sessions on %s (%s). Continuing with --force: %s", record.Target, record.Operation, err)))
			return nil
		}
		return l10n.Errorf("Cannot check sessions on %s (%s). Pass --force to destroy anyway. Error: %w", record.Target, record.Operation, err)
	}
	if len(blocking) == 0 {
		return nil
	}
	var lines []string
	for _, s := range blocking {
		state := s.State.Words().In(l10n.Current())
		if s.State == core.SessionStateClosing {
			state = l10n.T("suspending")
		}
		lines = append(lines, fmt.Sprintf("  %s  %s  %s", core.ShortID(s.SessionID), state, s.Title))
	}
	return l10n.Errorf("Cannot destroy %s (%s). Sessions still on this host: %d\n%s\nSuspend or move these sessions first, or pass --force to destroy anyway.", record.Target, record.Operation, len(lines), strings.Join(lines, "\n"))
}
