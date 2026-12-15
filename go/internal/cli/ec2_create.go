// Port of mj-cli/src/ec2.rs: `mj ec2 create`, which launches a host (Ubuntu
// with rootless Podman, or Amazon Linux with Nitro Sandboxes) and adds an
// SSH machine and target for it. No daemon or dashboard waits on this
// provisioning.

package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

const (
	ec2NVMeCacheDirectory = "/mnt/nvme/mbx"
	ec2EBSCacheDirectory  = "/mnt/ebs/mbx"
	ec2PodmanOSDiskGiB    = 16
	ec2PodmanDataDevice   = "/dev/sdf"
)

// label is how a message names the runtime.
func (r ec2Runtime) label() l10n.Text {
	if r == ec2RuntimeNitro {
		return "Nitro sandbox"
	}
	return "Podman"
}

// ec2Location is a region to try and, when the request names zones in it,
// those zones.
type ec2Location struct {
	region string
	zones  []string
}

// ec2RegionForZone is the region a zone belongs to.
func ec2RegionForZone(zone string) (string, error) {
	// Also handles GovCloud and Local Zones such as us-west-2-lax-1a.
	parts := strings.Split(zone, "-")
	end := slices.IndexFunc(parts, func(part string) bool { return part != "" && part[0] >= '0' && part[0] <= '9' })
	if end < 0 {
		return "", l10n.Errorf("cannot infer region from --zone")
	}
	number := strings.TrimRightFunc(parts[end], func(character rune) bool {
		return character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z'
	})
	return strings.Join(parts[:end], "-") + "-" + number, nil
}

// ec2RegionsAndZones is where to look, in preference order.
func ec2RegionsAndZones(args *ec2CommandCreate) ([]ec2Location, error) {
	var locations []ec2Location
	for _, region := range args.region {
		if !slices.ContainsFunc(locations, func(location ec2Location) bool { return location.region == region }) {
			locations = append(locations, ec2Location{region: region})
		}
	}
	for _, zone := range args.zone {
		region, err := ec2RegionForZone(zone)
		if err != nil {
			return nil, err
		}
		if len(args.region) != 0 && !slices.Contains(args.region, region) {
			return nil, l10n.Errorf("zone %s is outside the requested regions", zone)
		}
		index := slices.IndexFunc(locations, func(location ec2Location) bool { return location.region == region })
		if index < 0 {
			locations = append(locations, ec2Location{region: region})
			index = len(locations) - 1
		}
		if !slices.Contains(locations[index].zones, zone) {
			locations[index].zones = append(locations[index].zones, zone)
		}
	}
	if len(locations) == 0 {
		return nil, l10n.Errorf("pass --zone or --region")
	}
	if args.subnet != nil && (len(locations) != 1 || len(locations[0].zones) != 1) {
		return nil, l10n.Errorf("--subnet requires exactly one --zone in one region")
	}
	return locations, nil
}

// ec2AvailableZones is the ordinary zones of the region that can be used.
func ec2AvailableZones(cloud *ec2Cloud) ([]string, error) {
	response, err := cloud.ec2("describe-availability-zones", ec2Object("Filters", []any{
		ec2Object("Name", "zone-type", "Values", []any{"availability-zone"}),
		ec2Object("Name", "state", "Values", []any{"available"}),
	}))
	if err != nil {
		return nil, err
	}
	listed, err := requiredArray(valueMember(response, "AvailabilityZones"), "AWS returned no AvailabilityZones")
	if err != nil {
		return nil, err
	}
	zones := make([]string, 0, len(listed))
	for _, zone := range listed {
		name, err := requiredString(valueMember(zone, "ZoneName"), "availability zone has no name")
		if err != nil {
			return nil, err
		}
		zones = append(zones, name)
	}
	slices.Sort(zones)
	zones = slices.Compact(zones)
	if len(zones) == 0 {
		return nil, l10n.Errorf("AWS returned no available zones")
	}
	return zones, nil
}

// ec2Placement is one instance type in one zone.
type ec2Placement struct {
	instanceType string
	zone         string
}

// ec2Create launches one host, trying the requested regions, then instance
// types, then zones.
func ec2Create(args ec2CommandCreate, root string) error {
	return ec2CreateContext(context.Background(), args, root)
}

func ec2CreateContext(ctx context.Context, args ec2CommandCreate, root string) error {
	if args.keepBucket != nil {
		off, _, _, err := core.ParseEc2KeepBucket(*args.keepBucket)
		if err != nil {
			return err
		}
		if off && args.keepS3 {
			return l10n.Errorf("--keep-s3 cannot be combined with --keep-bucket off")
		}
	}
	if args.autoReplace && (!args.spot || args.runtime != ec2RuntimePodman) {
		return l10n.Errorf("--auto-replace requires --spot and --runtime podman")
	}
	if args.runtime == ec2RuntimePodman && (args.mbxRemote != nil || args.mbxRemoteRegion != nil) {
		fmt.Fprintln(os.Stderr, l10n.T("Warning: --mbx-remote and --mbx-remote-region apply only to Nitro hosts. Ignoring them for Podman."))
		args.mbxRemote = nil
		args.mbxRemoteRegion = nil
	}
	if args.mbxRemote != nil {
		_, prefix, err := core.MbxS3Location(*args.mbxRemote)
		if err != nil {
			return err
		}
		if strings.ContainsAny(prefix, "*?") || strings.Contains(prefix, "${") {
			return l10n.Errorf("the S3 cache prefix cannot contain IAM wildcards or policy variables")
		}
	} else if args.mbxRemoteRegion != nil {
		return l10n.Errorf("--mbx-remote-region requires --mbx-remote")
	}
	locations, err := ec2RegionsAndZones(&args)
	if err != nil {
		return err
	}
	if args.runtime == ec2RuntimeNitro && args.zfsCache {
		return l10n.Errorf("--zfs-cache is not available for Nitro hosts")
	}
	initial, err := ec2NewRecord("", locations[0].region, args.awsProfile, nil)
	if err != nil {
		return err
	}
	var target string
	if args.name != nil {
		target = *args.name
	} else {
		target = "ec2-" + initial.Operation[:8]
	}
	if err := core.ValidateID("machine", target); err != nil {
		return err
	}
	if target == "local" {
		return l10n.Errorf("local is reserved for this computer")
	}
	if err := os.MkdirAll(root, 0o777); err != nil {
		return err
	}
	// One owner serializes the entire request, including refusal cleanup.
	lock, err := ec2LockTargetContext(ctx, root, target)
	if err != nil {
		return err
	}
	defer func() {
		if lock != nil {
			lock.Drop()
		}
	}()
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	_, machineExists := config.Machines[core.MachineID(target)]
	_, targetExists := config.Targets[target]
	if machineExists || targetExists {
		return l10n.Errorf("machine or target %s already exists", core.RustDebugString(target))
	}
	saved, err := ec2Records(root)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(saved, func(record ec2Record) bool {
		return record.Target == target && record.State != ec2RecordStateCleanedUp
	}) {
		return l10n.Errorf("an earlier create for %s remains; use mj ec2 list, then destroy its operation before retrying", core.RustDebugString(target))
	}
	types := args.instanceType
	if len(args.types) != 0 {
		types = args.types
	}
	var attempts []ec2Attempt
	var lookups controller.Ec2ProvisionLookups
	for _, location := range locations {
		region := location.region
		cloud := newEc2Cloud(ec2AwsArgs{region: &region, awsProfile: args.awsProfile})
		zones, err := func() ([]string, error) {
			instances, err := cloud.instances()
			if err != nil {
				return nil, err
			}
			for _, instance := range instances {
				if found, ok := ec2Tag(instance, "mj:target"); ok && found == target &&
					!valueIs(valueMember(valueMember(instance, "State"), "Name"), "terminated") {
					return nil, l10n.Errorf("managed EC2 host %s already exists in %s", core.RustDebugString(target), region)
				}
			}
			if len(location.zones) == 0 {
				return ec2AvailableZones(cloud)
			}
			return location.zones, nil
		}()
		if err != nil {
			refused, isRefusal := ec2RefusalOf(err, args.spot)
			skip := isRefusal && refused == ec2RefusalRegion
			outcome, reason := "failed", err.Error()
			if skip {
				outcome = "skipped_region"
			}
			attempts = append(attempts, ec2Attempt{Region: region, Outcome: outcome, Reason: &reason})
			record, recordErr := ec2NewRecord(target, region, args.awsProfile, attempts)
			if recordErr != nil {
				return recordErr
			}
			record.State = ec2RecordStateCleanedUp
			if err := ec2SaveAttempt(&record, root); err != nil {
				return err
			}
			ec2ReportAttempts(attempts[len(attempts)-1:])
			if skip {
				continue
			}
			return err
		}
	instanceTypes:
		for _, instanceType := range types {
			for _, zone := range zones {
				zoneName, typeName := zone, instanceType
				attempts = append(attempts, ec2Attempt{
					Region: region, Zone: &zoneName, InstanceType: &typeName, Outcome: "provisioning",
				})
				record, err := ec2NewRecord(target, region, args.awsProfile, attempts)
				if err != nil {
					return err
				}
				record.Spot = args.spot
				if args.autoReplace {
					record.AutoReplace = true
					record.LaunchSpec = &ec2LaunchSpec{
						InstanceTypes: append([]string(nil), types...), Zones: append([]string(nil), location.zones...),
						Runtime: controller.Ec2Runtime(args.runtime), CPUs: *args.cpus, MemoryGiB: *args.memoryGiB, DiskGiB: *args.diskGiB,
						DiskMbps: args.diskMbps, DiskIops: args.diskIops, ZFSCache: args.zfsCache,
						Subnet: args.subnet, SSHCIDR: args.sshCIDR, SpotMaxPrice: args.spotMaxPrice,
					}
				}
				if err := ec2SaveAttempt(&record, root); err != nil {
					return err
				}
				fmt.Fprintln(os.Stderr, l10n.F("Trying %s in %s (%s).", instanceType, zone, region))
				host, err := ec2CreateAttempt(ctx, &args, ec2Placement{instanceType: instanceType, zone: zone}, cloud, &record, root, &lock, &lookups)
				if err == nil {
					// ec2CreateAttempt saves the success before releasing its lock.
					attemptsValue, err := ec2AttemptsValue(record.Attempts)
					if err != nil {
						return err
					}
					host.Set("attempts", attemptsValue)
					if args.json {
						text, err := ec2PrettyJSON(host)
						if err != nil {
							return err
						}
						fmt.Println(text)
					} else {
						fmt.Println(l10n.F("Created %s (%s) at %s in %s (%s, %s).",
							record.Target, ec2TextField(host, "instance_id"), ec2TextField(host, "public_ip"), zone,
							instanceType, region))
						fmt.Println(l10n.F("%s target: %s", args.runtime.label().T(), record.Target))
						fmt.Println(ec2CleanupCommand(&record))
						ec2ReportAttemptsToStdout(record.Attempts)
					}
					return nil
				}
				var advance ec2Refusal
				var advances bool
				if record.InstanceID == nil {
					advance, advances = ec2RefusalOf(err, args.spot)
				}
				if advances || ec2DefinitiveLaunchRejection(err) {
					record.LaunchUncertain = false
				}
				last := &record.Attempts[len(record.Attempts)-1]
				last.Outcome = "failed"
				if advances && advance == ec2RefusalRegion {
					last.Outcome = "skipped_region"
				}
				reason := err.Error()
				last.Reason = &reason
				if err := record.Save(root); err != nil {
					return err
				}
				ec2ReportAttempts(record.Attempts[len(record.Attempts)-1:])
				if !advances {
					return l10n.Errorf("provisioning resources were retained for inspection; %s: %w", ec2CleanupCommand(&record), err)
				}
				if record.State == ec2RecordStateActive {
					if cleanupErr := ec2CleanupRecordContext(ctx, cloud, &record, root); cleanupErr != nil {
						return l10n.Errorf("refusal cleanup failed; %s; no further launches attempted: %w", ec2CleanupCommand(&record), cleanupErr)
					}
				} else {
					directory, err := record.Directory(root)
					if err != nil {
						return err
					}
					if err := os.RemoveAll(directory); err != nil {
						return err
					}
				}
				record.State = ec2RecordStateCleanedUp
				if err := ec2SaveAttempt(&record, root); err != nil {
					return err
				}
				attempts = record.Attempts
				if advance == ec2RefusalRegion {
					break instanceTypes
				}
				if advance == ec2RefusalInstanceType {
					break
				}
			}
		}
	}
	ec2ReportAttempts(attempts)
	return l10n.Errorf("no requested EC2 placement succeeded; all refused attempts were cleaned up (history: %s)", mjCommand("ec2 list"))
}

func ec2AttemptText(attempt *ec2Attempt) string {
	orDash := func(value *string) string {
		if value == nil {
			return "-"
		}
		return *value
	}
	text := fmt.Sprintf("%s / %s / %s: %s", attempt.Region, orDash(attempt.InstanceType), orDash(attempt.Zone), attempt.Outcome)
	if attempt.Reason != nil {
		text += " — " + *attempt.Reason
	}
	return text
}

func ec2ReportAttempts(attempts []ec2Attempt) {
	for index := range attempts {
		fmt.Fprintln(os.Stderr, ec2AttemptText(&attempts[index]))
	}
}

func ec2ReportAttemptsToStdout(attempts []ec2Attempt) {
	for index := range attempts {
		fmt.Println("  " + ec2AttemptText(&attempts[index]))
	}
}

// ec2AttemptsValue is the attempts as the JSON value they serialize to.
func ec2AttemptsValue(attempts []ec2Attempt) (any, error) {
	encoded, err := core.SerdeJSON(attempts)
	if err != nil {
		return nil, err
	}
	return jsonvalue.Parse(encoded)
}

func ec2CreateAttempt(ctx context.Context, args *ec2CommandCreate, placement ec2Placement, cloud *ec2Cloud, record *ec2Record, root string, lock **core.FileLock, lookups *controller.Ec2ProvisionLookups) (jsonvalue.Object, error) {
	spec := record.LaunchSpec
	if spec == nil {
		spec = &controller.Ec2LaunchSpec{Runtime: controller.Ec2Runtime(args.runtime), CPUs: *args.cpus, MemoryGiB: *args.memoryGiB, DiskGiB: *args.diskGiB, DiskMbps: args.diskMbps, DiskIops: args.diskIops, ZFSCache: args.zfsCache, Subnet: args.subnet, SSHCIDR: args.sshCIDR, SpotMaxPrice: args.spotMaxPrice}
	}
	fmt.Fprintln(os.Stderr, l10n.F("Creating %s. Recovery/cleanup: %s", record.Target, ec2CleanupCommand(record)))
	remoteEnabled := false
	var keepS3 *bool
	if args.keepS3 {
		keepS3 = &args.keepS3
	}
	provisioned, err := controller.Ec2ProvisionPlacementLocked(ctx, root, cloud.cloud(), core.ProcessExecutor{}, controller.Ec2ProvisionPlacementOptions{OperationID: record.Operation, TargetName: record.Target, Region: record.Region, AwsProfile: record.AwsProfile, Zone: placement.zone, InstanceType: placement.instanceType, LaunchSpec: spec, AutoReplace: args.autoReplace, Spot: args.spot, MbxRemote: args.mbxRemote, MbxRemoteRegion: args.mbxRemoteRegion, MbxRemoteEnabled: &remoteEnabled, KeepS3: keepS3, KeepBucket: args.keepBucket, Lookups: lookups, Progress: func(message string) { fmt.Fprintln(os.Stderr, message) }})
	if provisioned.Operation != "" {
		*record = provisioned
	}
	if err != nil {
		return nil, err
	}
	id := *record.InstanceID
	host := *record.PublicIP
	platform := *record.Platform
	localNVMe := record.LocalNVMe
	var ssh core.SshConnection
	if args.runtime == ec2RuntimeNitro {
		ssh, err = ec2ConnectionForUser(record, root, host, "ec2-user")
	} else {
		ssh, err = ec2Connection(record, root, host)
	}
	if err != nil {
		return nil, err
	}
	sshTarget := core.SshTargetFromSshConnection(&ssh)
	var cache *core.TargetBuildCache
	if args.runtime == ec2RuntimePodman {
		directory := ec2EBSCacheDirectory
		if localNVMe {
			directory = ec2NVMeCacheDirectory
		}
		cache = &core.TargetBuildCache{Directory: &directory}
	} else if remoteEnabled {
		cache = &core.TargetBuildCache{Remote: args.mbxRemote, RemoteRegion: args.mbxRemoteRegion}
	}
	machine := core.MachineSsh{SSH: ssh, WorkspacePrefix: core.DefaultWorkspacePrefix, TargetBuildCache: cache}
	if err := controller.Ec2RegisterHostLocked(ctx, core.ConfigPath(), record.Target, machine, controller.Ec2Runtime(args.runtime), *args.cpus, *args.memoryGiB, platform, keepS3, args.keepBucket); err != nil {
		return nil, err
	}

	// Provisioning is complete. Image warming owns only its image gate,
	// so destroying the registered host never waits for this download.
	record.Attempts[len(record.Attempts)-1].Outcome = "created"
	if err := record.Save(root); err != nil {
		return nil, err
	}
	if *lock != nil {
		(*lock).Drop()
		*lock = nil
	}
	fmt.Fprintln(os.Stderr, l10n.F("Registered %s target %s.", args.runtime.label().T(), record.Target))
	if config, err := core.ConfigLoad(); err != nil {
		fmt.Fprintln(os.Stderr, l10n.F("Warning: could not plan EC2 image warming: %s\nThe host is registered; the background image refresher can retry.", err))
	} else {
		engineReady := true
		warmingExecutor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
		if args.runtime == ec2RuntimeNitro {
			if err := workerstaging.EnsureMicrovmEngine(&sshTarget, warmingExecutor); err != nil {
				fmt.Fprintln(os.Stderr, l10n.F("Warning: Nitro engine preparation failed: %s. The host is registered.", err))
				engineReady = false
			}
		}
		var warming sync.WaitGroup
		if args.runtime == ec2RuntimePodman {
			warming.Add(1)
			go func() {
				defer warming.Done()
				architecture := "aarch64"
				if platform == "linux/amd64" {
					architecture = "x86_64"
				}
				targetPlatform := targets.TargetPlatform{Os: targets.TargetOsLinux, Architecture: architecture}
				if err := workerstaging.PrestageHostContainerWorker(warmingExecutor, &sshTarget, targetPlatform); err != nil {
					fmt.Fprintln(os.Stderr, l10n.F("Warning: worker pre-stage failed: %s. The host is registered.", err))
				}
			}()
		}
		if engineReady {
			for _, refresh := range targets.ImageRefreshPlanFor(&config, []string{record.Target}, nil).Pulls {
				fmt.Fprintln(os.Stderr, l10n.F("Preloading %s on %s.", refresh.Image, record.Target))
				warming.Add(1)
				go func() {
					defer warming.Done()
					if _, err := daemonfeed.RefreshPreparedHostImage(&refresh, core.ProcessExecutor{}, func(daemonfeed.ImageRefreshReport) {}); err != nil {
						fmt.Fprintln(os.Stderr, l10n.F("Warning: dev image predownload failed for %s: %s. The host is registered; the background image refresher can retry.", refresh.Image, err))
					}
				}()
			}
		}
		warming.Wait()
	}
	return ec2Object(
		"instance_id", id, "target", record.Target, "region", record.Region, "zone", placement.zone,
		"instance_type", placement.instanceType, "public_ip", host, "zfs_cache", localNVMe, "operation", record.Operation,
	), nil
}

// ec2CleanupCommand is the command that destroys the operation's resources.
func ec2CleanupCommand(record *ec2Record) string {
	command := mjCommand(fmt.Sprintf("ec2 destroy %s --region %s", record.Operation, record.Region))
	if record.AwsProfile != nil {
		command += " --aws-profile " + core.PosixQuote(*record.AwsProfile)
	}
	return command
}
