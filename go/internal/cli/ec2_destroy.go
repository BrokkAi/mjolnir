// Port of mj-cli/src/ec2.rs: `mj ec2 list`, `destroy` and `tune`, and the
// cleanup that deletes a host's cloud resources, keys and configuration.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
		instances, err := cloud.instances()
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
			if valueIs(valueMember(instance, "InstanceLifecycle"), "spot") {
				market = "spot"
			}
			target, hasTarget := ec2Tag(instance, "mj:target")
			operation, hasOperation := ec2Tag(instance, "mj:operation")
			rows = append(rows, ec2Object(
				"instance_id", valueMember(instance, "InstanceId"),
				"target", ec2Optional(ec2Present(target, hasTarget)),
				"operation", ec2Optional(ec2Present(operation, hasOperation)),
				"state", valueMember(valueMember(instance, "State"), "Name"),
				"instance_type", valueMember(instance, "InstanceType"),
				"zone", valueMember(valueMember(instance, "Placement"), "AvailabilityZone"),
				"public_ip", valueMember(instance, "PublicIpAddress"),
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
			fmt.Printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				ec2TextField(row, "target"),
				ec2TextField(row, "instance_id"),
				ec2TextField(row, "instance_type"),
				ec2TextField(row, "zone"),
				ec2TextField(row, "region"),
				ec2TextField(row, "market"),
				ec2DisplayState(ec2TextField(row, "state")),
				ec2TextField(row, "public_ip"),
				ec2TextField(row, "operation"))
			if token, ok := valueString(valueMember(row, "client_token")); ok {
				fmt.Println("  " + l10n.F("Client token: %s; discovery: %s", token, ec2DisplayDiscovery(ec2TextField(row, "discovery"))))
			}
			if message, ok := valueString(valueMember(row, "error")); ok {
				fmt.Printf("  %s\n", message)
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

// ec2FindRecord is the one record the selector names.
func ec2FindRecord(root, host string) (*ec2Record, error) {
	saved, err := ec2Records(root)
	if err != nil {
		return nil, err
	}
	var found *ec2Record
	for index := range saved {
		if !saved[index].matchesSelector(host) {
			continue
		}
		if found != nil {
			return nil, l10n.Errorf("multiple provisioning records match %s; use an operation ID", host)
		}
		found = &saved[index]
	}
	return found, nil
}

// ec2HostLocation is what destroy learns about its selector before it waits
// for the target's lock.
type ec2HostLocation struct {
	target string
	// instance is needed only for managed hosts without a local record.
	// Local discovery retains no record snapshot across the wait for the
	// target lock.
	instance any
}

func ec2LocateHost(args ec2CommandDestroy, root string) (ec2HostLocation, error) {
	saved, err := ec2Records(root)
	if err != nil {
		return ec2HostLocation{}, err
	}
	var matched []*ec2Record
	for index := range saved {
		if saved[index].matchesSelector(args.host) {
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
	instances, err := cloud.instances()
	if err != nil {
		return ec2HostLocation{}, err
	}
	var candidates, live []any
	for _, instance := range instances {
		target, _ := ec2Tag(instance, "mj:target")
		operation, _ := ec2Tag(instance, "mj:operation")
		if valueIs(valueMember(instance, "InstanceId"), args.host) || target == args.host || operation == args.host {
			candidates = append(candidates, instance)
			if !valueIs(valueMember(valueMember(instance, "State"), "Name"), "terminated") {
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
	target, ok := ec2Tag(candidates[0], "mj:target")
	if !ok {
		return ec2HostLocation{}, l10n.Errorf("managed instance has no target tag")
	}
	return ec2HostLocation{target: target, instance: candidates[0]}, nil
}

func ec2Destroy(args ec2CommandDestroy, root string) error {
	location, err := ec2LocateHost(args, root)
	if err != nil {
		return err
	}
	return ec2DestroyLocated(args, root, location)
}

func ec2DestroyLocated(args ec2CommandDestroy, root string, location ec2HostLocation) error {
	// Only the owner of this lock chooses which operation the selector means.
	// A capacity search can replace its record while destroy waits for it.
	lock, err := ec2LockTarget(root, location.target)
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
	if args.forgetUncertain {
		if saved == nil {
			return l10n.Errorf("--forget-uncertain requires a local record")
		}
		if !saved.LaunchUncertain && !saved.InstanceMissing {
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
			fmt.Println(l10n.F("Forgot local operation %s and its keys; EC2 does not list instance %s as running, and AWS resources and configuration were not deleted.",
				saved.Operation, instanceID))
		} else {
			fmt.Println(l10n.F("Forgot local operation %s and its keys; AWS resources and configuration were not checked or deleted.", saved.Operation))
		}
		directory, err := saved.directory(root)
		if err != nil {
			return err
		}
		return os.RemoveAll(directory)
	}
	if saved != nil && saved.State != ec2RecordStateActive {
		directory, err := saved.directory(root)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(directory); err != nil {
			return err
		}
		fmt.Println(l10n.Fc("EC2 host", "Destroyed %s.", saved.Target))
		return nil
	}
	cloud := newEc2Cloud(args.aws)
	if saved != nil {
		if cloud.options.region == nil {
			region := saved.Region
			cloud.options.region = &region
		}
		if cloud.options.awsProfile == nil {
			cloud.options.awsProfile = saved.AwsProfile
		}
		if cloud.options.region == nil || *cloud.options.region != saved.Region || !ec2SameProfile(cloud.options.awsProfile, saved.AwsProfile) {
			return l10n.Errorf("AWS region/profile differs from the saved host; use the recorded region/profile")
		}
	}
	identity, err := cloud.call("sts", []string{"get-caller-identity"}, ec2Object())
	if err != nil {
		return err
	}
	account, err := requiredString(valueMember(identity, "Account"), "AWS identity has no account ID")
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
		operation, ok := ec2Tag(instance, "mj:operation")
		if !ok {
			return l10n.Errorf("managed instance has no operation tag")
		}
		if cloud.options.region == nil {
			return l10n.Errorf("pass --region when destroying a host with no local record")
		}
		record = ec2Record{
			Account:    account,
			Operation:  operation,
			Target:     location.target,
			Region:     *cloud.options.region,
			AwsProfile: cloud.options.awsProfile,
			Spot:       valueIs(valueMember(instance, "InstanceLifecycle"), "spot"),
			State:      ec2RecordStateActive,
			Attempts:   []ec2Attempt{},
		}
		if instanceID, ok := valueString(valueMember(instance, "InstanceId")); ok {
			record.InstanceID = &instanceID
		}
		if requestID, ok := valueString(valueMember(instance, "SpotInstanceRequestId")); ok {
			record.SpotRequestID = &requestID
		}
	}
	if err := ec2CleanupRecord(cloud, &record, root); err != nil {
		return err
	}
	fmt.Println(l10n.Fc("EC2 host", "Destroyed %s.", record.Target))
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
	identity, err := cloud.call("sts", []string{"get-caller-identity"}, ec2Object())
	if err != nil {
		return err
	}
	account, err := requiredString(valueMember(identity, "Account"), "AWS identity has no account ID")
	if err != nil {
		return err
	}
	if account != record.Account {
		return l10n.Errorf("AWS account %s differs from the host's account %s; select its original credentials", account, record.Account)
	}
	response, err := cloud.ec2("describe-instances", ec2Object("Filters", []any{
		ec2Object("Name", "instance-id", "Values", []any{id}),
	}))
	if err != nil {
		return err
	}
	reservations, err := requiredArray(valueMember(response, "Reservations"), "AWS returned no Reservations")
	if err != nil {
		return err
	}
	for _, reservation := range reservations {
		instances, err := requiredArray(valueMember(reservation, "Instances"), "AWS returned no Instances")
		if err != nil {
			return err
		}
		for _, instance := range instances {
			if !valueIs(valueMember(valueMember(instance, "State"), "Name"), "terminated") {
				return l10n.Errorf("EC2 still lists instance %s; run destroy without --forget-uncertain", id)
			}
		}
	}
	return nil
}

// ec2DescribeListed is the instances a describe-instances call with the
// filters lists, or an error when its answer lacks a list.
func ec2DescribeListed(cloud *ec2Cloud, filters []any) ([]any, error) {
	response, err := cloud.ec2("describe-instances", ec2Object("Filters", filters))
	if err != nil {
		return nil, err
	}
	reservations, err := requiredArray(valueMember(response, "Reservations"), "AWS returned no Reservations")
	if err != nil {
		return nil, err
	}
	var listed []any
	for _, reservation := range reservations {
		instances, err := requiredArray(valueMember(reservation, "Instances"), "AWS returned no Instances")
		if err != nil {
			return nil, err
		}
		listed = append(listed, instances...)
	}
	return listed, nil
}

// ec2CleanupRecord deletes everything the record owns. The caller owns the
// target lock. Keys and configuration disappear only after cloud cleanup.
func ec2CleanupRecord(cloud *ec2Cloud, record *ec2Record, root string) error {
	directory, err := record.directory(root)
	if err != nil {
		return err
	}
	spotRequestResolved := record.SpotRequestResolved
	if record.Spot && record.SpotRequestID == nil {
		answer, err := cloud.ec2("describe-spot-instance-requests", ec2Object("Filters", ec2ManagedFilters(&record.Operation)))
		if err != nil {
			return err
		}
		requests, err := requiredArray(valueMember(answer, "SpotInstanceRequests"), "AWS returned no SpotInstanceRequests")
		if err != nil {
			return err
		}
		for _, request := range requests {
			state, _ := valueString(valueMember(request, "State"))
			switch state {
			case "open", "active", "closed", "cancelled", "failed":
			default:
				return l10n.Errorf("spot request has an unknown state; retain the operation for inspection")
			}
		}
		var ids []any
		for _, request := range requests {
			if valueIs(valueMember(request, "State"), "open") || valueIs(valueMember(request, "State"), "active") {
				id, err := requiredString(valueMember(request, "SpotInstanceRequestId"), "spot request has no ID")
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 {
			if _, err := cloud.ec2("cancel-spot-instance-requests", ec2Object("SpotInstanceRequestIds", ids)); err != nil {
				return err
			}
		}
		if record.LaunchUncertain && len(requests) != 0 && !spotRequestResolved {
			updated := *record
			updated.SpotRequestResolved = true
			if err := updated.save(root); err != nil {
				return err
			}
			spotRequestResolved = true
		}
	}
	instances, err := cloud.instances()
	if err != nil {
		return err
	}
	if record.LaunchUncertain {
		listed, err := ec2DescribeListed(cloud, []any{ec2Object("Name", "client-token", "Values", []any{record.Operation})})
		if err != nil {
			return err
		}
		for _, instance := range listed {
			if !slices.ContainsFunc(instances, func(known any) bool {
				return jsonvalue.Equal(valueMember(known, "InstanceId"), valueMember(instance, "InstanceId"))
			}) {
				instances = append(instances, instance)
			}
		}
	}
	var matches []any
	for _, instance := range instances {
		if operation, ok := ec2Tag(instance, "mj:operation"); ok && operation == record.Operation ||
			record.LaunchUncertain && valueIs(valueMember(instance, "ClientToken"), record.Operation) {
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
		if id, ok := valueString(valueMember(matches[0], "SpotInstanceRequestId")); ok {
			progress.SpotRequestID = &id
			progress.SpotRequestResolved = true
			if err := progress.save(root); err != nil {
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
		if operation, ok := ec2Tag(instance, "mj:operation"); !(ok && operation == record.Operation ||
			record.LaunchUncertain && valueIs(valueMember(instance, "ClientToken"), record.Operation)) {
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
		listed, err := ec2DescribeListed(cloud, []any{ec2Object("Name", "instance-id", "Values", []any{id})})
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
					if err := progress.save(root); err != nil {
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
				if err := progress.save(root); err != nil {
					return err
				}
			}
			if len(listed) != 1 {
				return l10n.Errorf("saved instance %s matched more than one EC2 instance; inspect its AWS tags before destroying it", id)
			}
			instance := listed[0]
			if operation, ok := ec2Tag(instance, "mj:operation"); !ok || operation != record.Operation {
				return l10n.Errorf("saved instance %s exists without expected ownership tags; restore its tags before destroying it", id)
			}
			if err := ec2TerminateRecord(cloud, record, &progress, instance, spotRequestResolved, root); err != nil {
				return err
			}
		}
	}
	if progress.SpotRequestID != nil {
		_, err := cloud.ec2("cancel-spot-instance-requests", ec2Object("SpotInstanceRequestIds", []any{*progress.SpotRequestID}))
		if err != nil && !ec2AwsErrorCode(err, "InvalidSpotInstanceRequestID.NotFound") && !ec2AwsErrorCode(err, "IncorrectState") {
			return err
		}
	}
	addresses, err := cloud.ec2("describe-addresses", ec2Object("Filters", ec2ManagedFilters(&record.Operation)))
	if err != nil {
		return err
	}
	listedAddresses, err := requiredArray(valueMember(addresses, "Addresses"), "AWS returned no Addresses")
	if err != nil {
		return err
	}
	for _, address := range listedAddresses {
		if association, ok := valueString(valueMember(address, "AssociationId")); ok {
			if _, err := cloud.ec2("disassociate-address", ec2Object("AssociationId", association)); err != nil {
				return err
			}
		}
		if _, err := cloud.ec2("release-address", ec2Object("AllocationId", valueMember(address, "AllocationId"))); err != nil {
			return err
		}
	}
	groups, err := cloud.ec2("describe-security-groups", ec2Object("Filters", ec2ManagedFilters(&record.Operation)))
	if err != nil {
		return err
	}
	listedGroups, err := requiredArray(valueMember(groups, "SecurityGroups"), "AWS returned no SecurityGroups")
	if err != nil {
		return err
	}
	for _, group := range listedGroups {
		if _, err := cloud.ec2("delete-security-group", ec2Object("GroupId", valueMember(group, "GroupId"))); err != nil {
			return err
		}
	}
	keys, err := cloud.ec2("describe-key-pairs", ec2Object("Filters", ec2ManagedFilters(&record.Operation)))
	if err != nil {
		return err
	}
	listedKeys, err := requiredArray(valueMember(keys, "KeyPairs"), "AWS returned no KeyPairs")
	if err != nil {
		return err
	}
	for _, key := range listedKeys {
		if _, err := cloud.ec2("delete-key-pair", ec2Object("KeyPairId", valueMember(key, "KeyPairId"))); err != nil {
			return err
		}
	}
	ec2RetireHostSnapshotCache(filepath.Join(directory, "id_ed25519"))
	if err := ec2RemoveConfiguration(record, root, core.ConfigPath()); err != nil {
		return err
	}
	if _, err := os.Stat(directory); err == nil {
		if err := os.RemoveAll(directory); err != nil {
			return l10n.Errorf("remove local EC2 keys %s: %w", directory, err)
		}
	}
	return nil
}

// ec2TerminateRecord terminates an instance the record owns. The confirmed
// termination is saved so a retry never depends on EC2 still listing a
// terminated VM, and a stale missing-inventory observation cannot authorize
// --forget-uncertain.
func ec2TerminateRecord(cloud *ec2Cloud, record, progress *ec2Record, instance any, spotRequestResolved bool, root string) error {
	if !valueIs(valueMember(valueMember(instance, "State"), "Name"), "terminated") {
		instanceIDs := []any{valueMember(instance, "InstanceId")}
		if _, err := cloud.ec2("terminate-instances", ec2Object("InstanceIds", instanceIDs)); err != nil {
			return err
		}
		if _, err := cloud.call("ec2", []string{"wait", "instance-terminated"}, ec2Object("InstanceIds", instanceIDs)); err != nil {
			return err
		}
	}
	if record.LaunchUncertain || !record.InstanceTerminated || record.InstanceMissing {
		progress.LaunchUncertain = false
		progress.SpotRequestResolved = spotRequestResolved
		progress.InstanceID = nil
		if id, ok := valueString(valueMember(instance, "InstanceId")); ok {
			progress.InstanceID = &id
		}
		progress.InstanceTerminated = true
		progress.InstanceMissing = false
		return progress.save(root)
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
	retired, err := controller.RetireHostSnapshotCacheForSSHIdentity(key)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, l10n.F("Warning: could not forget the destroyed host's snapshot cache copies: %s", err))
	case retired != 0:
		fmt.Fprintln(os.Stderr, l10n.Count(retired, "Forgot %d snapshot cache copy on the destroyed host.", "Forgot %d snapshot cache copies on the destroyed host.", retired))
	}
}

// ec2RemoveConfiguration removes the machine and the targets the record
// created, when they are still the ones its keys reach.
func ec2RemoveConfiguration(record *ec2Record, root, path string) error {
	directory, err := record.directory(root)
	if err != nil {
		return err
	}
	key := filepath.Join(directory, "id_ed25519")
	machineID, err := core.NewMachineID(record.Target)
	if err != nil {
		return err
	}
	_, _, err = core.ConfigUpdateTo(path, func(config *core.Config) (struct{}, error) {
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
		return l10n.Errorf("no ssh machine named %s; check the name with `mj ec2 list`", core.RustDebugString(args.host))
	}
	ssh := machine.SSH
	fmt.Fprintln(os.Stderr, l10n.F("Applying mj's kernel limits to %s (%s).", args.host, ssh.Host))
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
	fmt.Fprintln(os.Stderr, l10n.F("%s now allows %s inotify instances and %s kernel keys per user.",
		args.host, value("fs.inotify.max_user_instances="), value("kernel.keys.maxkeys=")))
	return nil
}
