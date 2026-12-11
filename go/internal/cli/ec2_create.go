// Port of mj-cli/src/ec2.rs: `mj ec2 create`, which launches a host (Ubuntu
// with rootless Podman, or Amazon Linux with Nitro Sandboxes) and adds an
// SSH machine and target for it. No daemon or dashboard waits on this
// provisioning.

package cli

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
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

// ec2CreateLookups holds answers that stay the same across the attempts of
// one create invocation; resources remain attempt-owned.
type ec2CreateLookups struct {
	aws  map[ec2LookupKey]any
	cidr *string
}

type ec2LookupKey struct {
	region    string
	operation string
	input     string
}

func (l *ec2CreateLookups) call(cloud *ec2Cloud, service, operation string, input any) (any, error) {
	encoded, err := jsonvalue.Marshal(input)
	if err != nil {
		return nil, err
	}
	region := ""
	if cloud.options.region != nil {
		region = *cloud.options.region
	}
	key := ec2LookupKey{region: region, operation: service + ":" + operation, input: string(encoded)}
	if value, found := l.aws[key]; found {
		return value, nil
	}
	value, err := cloud.call(service, []string{operation}, input)
	if err != nil {
		return nil, err
	}
	if l.aws == nil {
		l.aws = map[ec2LookupKey]any{}
	}
	l.aws[key] = value
	return value, nil
}

// ec2Create launches one host, trying the requested regions, then instance
// types, then zones.
func ec2Create(args ec2CommandCreate, root string) error {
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
	lock, err := ec2LockTarget(root, target)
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
	var lookups ec2CreateLookups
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
				if err := ec2SaveAttempt(&record, root); err != nil {
					return err
				}
				fmt.Fprintln(os.Stderr, l10n.F("Trying %s in %s (%s).", instanceType, zone, region))
				host, err := ec2CreateAttempt(&args, ec2Placement{instanceType: instanceType, zone: zone}, cloud, &record, root, &lock, &lookups)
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
				if err := record.save(root); err != nil {
					return err
				}
				ec2ReportAttempts(record.Attempts[len(record.Attempts)-1:])
				if !advances {
					return l10n.Errorf("provisioning resources were retained for inspection; %s: %w", ec2CleanupCommand(&record), err)
				}
				if record.State == ec2RecordStateActive {
					if cleanupErr := ec2CleanupRecord(cloud, &record, root); cleanupErr != nil {
						return l10n.Errorf("refusal cleanup failed; %s; no further launches attempted: %w", ec2CleanupCommand(&record), cleanupErr)
					}
				} else {
					directory, err := record.directory(root)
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

// ec2GetOrCreateIAM is the IAM resource, and whether this call created it.
func ec2GetOrCreateIAM(cloud *ec2Cloud, get, create string, lookup, request any) (any, bool, error) {
	found, err := cloud.call("iam", []string{get}, lookup)
	if err != nil && ec2AwsErrorCode(err, "NoSuchEntity") {
		created, err := cloud.call("iam", []string{create}, request)
		// A create for another target can share this role.
		if err != nil && ec2AwsErrorCode(err, "EntityAlreadyExists") {
			existing, err := cloud.call("iam", []string{get}, lookup)
			return existing, false, err
		}
		return created, err == nil, err
	}
	return found, false, err
}

// ec2PrepareMbxInstanceProfile is the IAM instance profile that lets a
// Nitro host read the S3 build cache, created when it does not exist.
func ec2PrepareMbxInstanceProfile(cloud *ec2Cloud, identity any, remote string) (string, error) {
	bucket, prefix, err := core.MbxS3Location(remote)
	if err != nil {
		return "", err
	}
	arn, _ := valueString(valueMember(identity, "Arn"))
	rest, hasPrefix := strings.CutPrefix(arn, "arn:")
	partition, _, hasPartition := strings.Cut(rest, ":")
	if !hasPrefix || !hasPartition {
		return "", l10n.Errorf("AWS identity has no ARN partition")
	}
	digestBytes := sha256.Sum256([]byte(bucket + "/" + prefix))
	digest := core.LowerHex(digestBytes[:])
	name := "mjolnir-nitro-mbx-" + digest[:8]
	description := "Mjolnir Nitro build cache scope " + digest
	trust, err := jsonvalue.Marshal(ec2Object(
		"Version", "2012-10-17",
		"Statement", []any{ec2Object(
			"Effect", "Allow",
			"Principal", ec2Object("Service", "ec2.amazonaws.com"),
			"Action", "sts:AssumeRole",
		)},
	))
	if err != nil {
		return "", err
	}
	role, created, err := ec2GetOrCreateIAM(cloud, "get-role", "create-role",
		ec2Object("RoleName", name),
		ec2Object(
			"RoleName", name,
			"Description", description,
			"AssumeRolePolicyDocument", string(trust),
		))
	if err != nil {
		return "", err
	}
	// CreateRole's response omits the description, so only a role that
	// already existed is checked against it.
	if !created && !valueIs(valueMember(valueMember(role, "Role"), "Description"), description) {
		return "", l10n.Errorf("IAM role %s already exists for a different purpose", name)
	}
	bucketARN := "arn:" + partition + ":s3:::" + bucket
	objectPattern := "*"
	if prefix != "" {
		objectPattern = prefix + "/*"
	}
	// S3 checks bucket-level ListBucket when deciding the status of a
	// missing GetObject. A conditional list grant can turn a miss into 403.
	policy, err := jsonvalue.Marshal(ec2Object(
		"Version", "2012-10-17",
		"Statement", []any{
			ec2Object("Effect", "Allow", "Action", "s3:GetObject", "Resource", bucketARN+"/"+objectPattern),
			ec2Object("Effect", "Allow", "Action", "s3:ListBucket", "Resource", bucketARN),
		},
	))
	if err != nil {
		return "", err
	}
	if _, err := cloud.call("iam", []string{"put-role-policy"}, ec2Object(
		"RoleName", name,
		"PolicyName", "mjolnir-nitro-mbx-read",
		"PolicyDocument", string(policy),
	)); err != nil {
		return "", err
	}
	lookup := ec2Object("InstanceProfileName", name)
	profile, _, err := ec2GetOrCreateIAM(cloud, "get-instance-profile", "create-instance-profile", lookup, lookup)
	if err != nil {
		return "", err
	}
	roles, hasRoles := valueArray(valueMember(valueMember(profile, "InstanceProfile"), "Roles"))
	if hasRoles && len(roles) == 0 {
		if err := func() error {
			_, err := cloud.call("iam", []string{"add-role-to-instance-profile"},
				ec2Object("InstanceProfileName", name, "RoleName", name))
			if err == nil {
				return nil
			}
			// A concurrent create can have added the same role already.
			if !ec2AwsErrorCode(err, "LimitExceeded") {
				return err
			}
			observed, lookupErr := cloud.call("iam", []string{"get-instance-profile"}, lookup)
			if lookupErr != nil {
				return lookupErr
			}
			if !ec2ProfileHasRole(observed, name) {
				return err
			}
			return nil
		}(); err != nil {
			return "", err
		}
	} else if !ec2ProfileHasRole(profile, name) {
		return "", l10n.Errorf("IAM instance profile %s has an unexpected role", name)
	}
	return name, nil
}

// ec2ProfileHasRole is whether the instance profile holds exactly the role
// of that name.
func ec2ProfileHasRole(profile any, name string) bool {
	roles, ok := valueArray(valueMember(valueMember(profile, "InstanceProfile"), "Roles"))
	return ok && len(roles) == 1 && valueIs(valueMember(roles[0], "RoleName"), name)
}

// ec2LaunchInstance runs the instance, with the IAM instance profile when
// there is one, and reports whether it launched with it.
func ec2LaunchInstance(cloud *ec2Cloud, request jsonvalue.Object, profile *string) (any, bool, error) {
	if profile == nil {
		launched, err := cloud.ec2("run-instances", request)
		return launched, false, err
	}
	request = request.Clone()
	request.Set("IamInstanceProfile", ec2Object("Name", *profile))
	backoff := 250 * time.Millisecond
	for {
		launched, err := cloud.ec2("run-instances", request)
		if err == nil {
			return launched, true, nil
		}
		switch {
		case ec2AwsPermissionDenied(err):
			// A RunInstances denial can encode the missing action. Only a
			// successful launch without the profile isolates the denial.
			request.SwapDelete("IamInstanceProfile")
			instance, retryErr := cloud.ec2("run-instances", request)
			if retryErr != nil {
				return nil, false, l10n.Errorf("launch with IAM instance profile %s was denied: %s: %w", *profile, err, retryErr)
			}
			fmt.Fprintln(os.Stderr, l10n.F("Remote cache is off for this host. AWS denied launch with IAM instance profile %s. Grant iam:PassRole on the role %s to the EC2 provisioning identity: %s", *profile, *profile, err))
			return instance, false, nil
		case ec2AwsErrorCode(err, "InvalidParameterValue") && strings.Contains(err.Error(), "Invalid IAM Instance Profile"):
			lookup := ec2Object("InstanceProfileName", *profile)
			for {
				fmt.Fprintln(os.Stderr, l10n.F("EC2 is waiting for IAM instance profile %s to propagate. Retrying in %s.", *profile, ec2DurationDebug(backoff)))
				time.Sleep(backoff)
				// The AWS CLI's standard retry behavior caps backoff at 20s.
				backoff = min(backoff*2, 20*time.Second)
				observed, err := cloud.call("iam", []string{"get-instance-profile"}, lookup)
				if err == nil {
					if ec2ProfileHasRole(observed, *profile) {
						break
					}
					if roles, ok := valueArray(valueMember(valueMember(observed, "InstanceProfile"), "Roles")); ok && len(roles) == 0 {
						continue
					}
					return nil, false, l10n.Errorf("IAM instance profile %s has an unexpected role", *profile)
				}
				if ec2AwsErrorCode(err, "NoSuchEntity") {
					continue
				}
				return nil, false, err
			}
		default:
			return nil, false, err
		}
	}
}

// ec2DurationDebug is Rust's Debug form of a Duration, as the retry notice
// prints it: whole seconds or milliseconds with a unit.
func ec2DurationDebug(duration time.Duration) string {
	if duration >= time.Second {
		return strconv.FormatFloat(duration.Seconds(), 'f', -1, 64) + "s"
	}
	return strconv.FormatInt(duration.Milliseconds(), 10) + "ms"
}

// ec2CloudInitWait waits for cloud-init, and says why when it failed rather
// than leaving a later symptom to be reported.
const ec2CloudInitWait = `cloud-init status --wait; status=$?; if [ "$status" -ne 0 ]; then sudo -n tail -100 /var/log/cloud-init-output.log >&2; exit "$status"; fi`

// ec2NitroVerifyCommand checks the Nitro host after its reboot.
const ec2NitroVerifyCommand = `set -eu; version=$(uname -r | cut -d- -f1); printf '%s\n' "$version" | awk -F. '{ if (($1*1000000+$2*1000+$3) < (6*1000000+18*1000+51)) exit 1 }' || { echo 'Nitro host kernel must be at least 6.18.51' >&2; exit 1; }; sudo dmesg | grep -F 'nitro_enclaves: CMA pool' || { echo 'Nitro Enclaves CMA pool was not initialized' >&2; exit 1; }`

// ec2CreateAttempt launches one placement, waits for it to be usable and
// registers it as a machine and target. The caller's lock is released once
// the host is registered.
func ec2CreateAttempt(
	args *ec2CommandCreate,
	placement ec2Placement,
	cloud *ec2Cloud,
	record *ec2Record,
	root string,
	lock **core.FileLock,
	lookups *ec2CreateLookups,
) (jsonvalue.Object, error) {
	offerings, err := cloud.ec2("describe-instance-type-offerings", ec2Object(
		"LocationType", "availability-zone",
		"Filters", []any{
			ec2Object("Name", "instance-type", "Values", []any{placement.instanceType}),
			ec2Object("Name", "location", "Values", []any{placement.zone}),
		},
	))
	if err != nil {
		return nil, err
	}
	offered, err := requiredArray(valueMember(offerings, "InstanceTypeOfferings"), "AWS returned no InstanceTypeOfferings")
	if err != nil {
		return nil, err
	}
	if len(offered) == 0 {
		return nil, ec2PlacementUnavailable(l10n.F("%s is not offered in %s", placement.instanceType, placement.zone))
	}
	info, err := lookups.call(cloud, "ec2", "describe-instance-types", ec2Object("InstanceTypes", []any{placement.instanceType}))
	if err != nil {
		return nil, err
	}
	types, _ := valueArray(valueMember(info, "InstanceTypes"))
	if len(types) == 0 {
		return nil, l10n.Errorf("AWS returned no instance type")
	}
	instanceType := types[0]
	if args.runtime == ec2RuntimeNitro && !valueIs(valueMember(instanceType, "NitroEnclavesSupport"), "supported") {
		return nil, ec2PlacementUnavailable(l10n.F("%s does not support Nitro Enclaves", placement.instanceType))
	}
	architecture, err := requiredArray(valueMember(valueMember(instanceType, "ProcessorInfo"), "SupportedArchitectures"), "instance type has no CPU architecture")
	if err != nil {
		return nil, err
	}
	var amiArchitecture, platform string
	switch {
	case slices.ContainsFunc(architecture, func(value any) bool { return valueIs(value, "x86_64") }):
		amiArchitecture, platform = "amd64", "linux/amd64"
	case slices.ContainsFunc(architecture, func(value any) bool { return valueIs(value, "arm64") }):
		amiArchitecture, platform = "arm64", "linux/arm64"
	default:
		return nil, l10n.Errorf("instance type does not support Ubuntu amd64 or arm64")
	}
	storage := valueMember(instanceType, "InstanceStorageInfo")
	storageSize, hasStorage := valueUnsigned(valueMember(storage, "TotalSizeInGB"))
	nvmeSupport, hasNvme := valueString(valueMember(storage, "NvmeSupport"))
	localNVMe := args.runtime == ec2RuntimePodman && hasStorage && storageSize > 0 && hasNvme && nvmeSupport != "unsupported"
	if args.zfsCache && !localNVMe {
		return nil, ec2PlacementUnavailable(l10n.F("%s has no local NVMe instance storage for --zfs-cache", placement.instanceType))
	}
	var subnetAnswer any
	if args.subnet != nil {
		subnetAnswer, err = cloud.ec2("describe-subnets", ec2Object("SubnetIds", []any{*args.subnet}))
	} else {
		subnetAnswer, err = cloud.ec2("describe-subnets", ec2Object("Filters", []any{
			ec2Object("Name", "availability-zone", "Values", []any{placement.zone}),
			ec2Object("Name", "default-for-az", "Values", []any{"true"}),
		}))
	}
	if err != nil {
		return nil, err
	}
	subnets, err := requiredArray(valueMember(subnetAnswer, "Subnets"), "AWS returned no Subnets")
	if err != nil {
		return nil, err
	}
	if len(subnets) == 0 && args.subnet == nil {
		return nil, ec2PlacementUnavailable(l10n.F("%s has no default subnet; trying the next placement", placement.zone))
	}
	if len(subnets) != 1 {
		return nil, l10n.Errorf("no unique default subnet in %s; pass --subnet", placement.zone)
	}
	if !valueIs(valueMember(subnets[0], "AvailabilityZone"), placement.zone) {
		return nil, l10n.Errorf("--subnet is outside --zone")
	}
	subnetID, err := requiredString(valueMember(subnets[0], "SubnetId"), "subnet has no ID")
	if err != nil {
		return nil, err
	}
	vpc, err := requiredString(valueMember(subnets[0], "VpcId"), "subnet has no VPC")
	if err != nil {
		return nil, err
	}
	ssmArchitecture := amiArchitecture
	if amiArchitecture == "amd64" {
		ssmArchitecture = "x86_64"
	}
	var parameterName string
	switch args.runtime {
	case ec2RuntimePodman:
		parameterName = fmt.Sprintf("/aws/service/canonical/ubuntu/server/24.04/stable/current/%s/hvm/ebs-gp3/ami-id", amiArchitecture)
	case ec2RuntimeNitro:
		parameterName = fmt.Sprintf("/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-6.18-%s", ssmArchitecture)
	}
	parameter, err := lookups.call(cloud, "ssm", "get-parameter", ec2Object("Name", parameterName))
	if err != nil {
		return nil, err
	}
	ami, err := requiredString(valueMember(valueMember(parameter, "Parameter"), "Value"), "Ubuntu SSM parameter has no image ID")
	if err != nil {
		return nil, err
	}
	rootDevice := "/dev/xvda"
	if args.runtime == ec2RuntimePodman {
		image, err := lookups.call(cloud, "ec2", "describe-images", ec2Object(
			"ImageIds", []any{ami},
			"Owners", []any{"099720109477"},
		))
		if err != nil {
			return nil, err
		}
		images, _ := valueArray(valueMember(image, "Images"))
		if len(images) == 0 {
			return nil, l10n.Errorf("image is not published by Canonical")
		}
		rootDevice, err = requiredString(valueMember(images[0], "RootDeviceName"), "Ubuntu image has no root device")
		if err != nil {
			return nil, err
		}
	}
	var cidr string
	switch {
	case lookups.cidr != nil:
		cidr = *lookups.cidr
	case args.sshCIDR != nil:
		cidr = *args.sshCIDR
	default:
		cidr, err = ec2DiscoverControllerCIDR()
		if err != nil {
			return nil, err
		}
	}
	lookups.cidr = &cidr
	identity, err := lookups.call(cloud, "sts", "get-caller-identity", ec2Object())
	if err != nil {
		return nil, err
	}
	account, err := requiredString(valueMember(identity, "Account"), "AWS identity has no account ID")
	if err != nil {
		return nil, err
	}
	record.Account = account
	record.State = ec2RecordStateActive
	if err := record.save(root); err != nil {
		return nil, err
	}
	directory, err := record.directory(root)
	if err != nil {
		return nil, err
	}
	fmt.Fprintln(os.Stderr, l10n.F("Creating %s. Recovery/cleanup: %s", record.Target, ec2CleanupCommand(record)))
	key := filepath.Join(directory, "id_ed25519")
	if _, err := ec2Checked(exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key), nil); err != nil {
		return nil, err
	}
	keyName := "mj-ec2-" + record.Operation
	publicKey, err := os.ReadFile(filepath.Join(directory, "id_ed25519.pub"))
	if err != nil {
		return nil, err
	}
	if _, err := cloud.ec2("import-key-pair", ec2Object(
		"KeyName", keyName,
		"PublicKeyMaterial", base64.StdEncoding.EncodeToString(publicKey),
		"TagSpecifications", []any{ec2Tags(record, "key-pair")},
	)); err != nil {
		return nil, err
	}
	hostKind := "Podman"
	if args.runtime == ec2RuntimeNitro {
		hostKind = "Nitro"
	}
	group, err := cloud.ec2("create-security-group", ec2Object(
		"GroupName", keyName,
		"Description", fmt.Sprintf("Mjolnir %s host %s", hostKind, record.Target),
		"VpcId", vpc,
		"TagSpecifications", []any{ec2Tags(record, "security-group")},
	))
	if err != nil {
		return nil, err
	}
	groupID, err := requiredString(valueMember(group, "GroupId"), "AWS returned no security group ID")
	if err != nil {
		return nil, err
	}
	if _, err := cloud.ec2("authorize-security-group-ingress", ec2Object(
		"GroupId", groupID,
		"IpPermissions", []any{ec2Object(
			"IpProtocol", "tcp",
			"FromPort", int64(22),
			"ToPort", int64(22),
			"IpRanges", []any{ec2Object("CidrIp", cidr)},
		)},
	)); err != nil {
		return nil, err
	}
	var bootstrapScript string
	switch args.runtime {
	case ec2RuntimePodman:
		bootstrapScript = ec2Bootstrap(localNVMe)
	case ec2RuntimeNitro:
		bootstrapScript = ec2NitroBootstrap(amiArchitecture)
	}
	dataEBS := ec2Object(
		"VolumeSize", int64(*args.diskGiB),
		"VolumeType", "gp3",
		"Encrypted", true,
		"DeleteOnTermination", true,
	)
	// AWS owns gp3 limits and the size/IOPS/throughput ratios, including
	// regional differences; omitted performance settings use its defaults.
	if args.diskMbps != nil {
		dataEBS.Set("Throughput", int64(*args.diskMbps))
	}
	if args.diskIops != nil {
		dataEBS.Set("Iops", int64(*args.diskIops))
	}
	var blockDevices []any
	switch args.runtime {
	case ec2RuntimePodman:
		blockDevices = []any{
			ec2Object(
				"DeviceName", rootDevice,
				"Ebs", ec2Object(
					"VolumeSize", int64(ec2PodmanOSDiskGiB),
					"VolumeType", "gp3",
					"Encrypted", true,
					"DeleteOnTermination", true,
				),
			),
			ec2Object("DeviceName", ec2PodmanDataDevice, "Ebs", dataEBS),
		}
	case ec2RuntimeNitro:
		blockDevices = []any{ec2Object("DeviceName", rootDevice, "Ebs", dataEBS)}
	}
	metadataOptions := ec2Object("HttpTokens", "required", "HttpEndpoint", "enabled")
	tagSpecifications := []any{ec2Tags(record, "instance"), ec2Tags(record, "volume")}
	if args.spot {
		tagSpecifications = append(tagSpecifications, ec2Tags(record, "spot-instances-request"))
	}
	if args.runtime == ec2RuntimeNitro {
		metadataOptions.Set("HttpPutResponseHopLimit", int64(1))
	}
	launchRequest := ec2Object(
		"ImageId", ami, "InstanceType", placement.instanceType, "MinCount", int64(1), "MaxCount", int64(1),
		"KeyName", keyName, "ClientToken", record.Operation, "Placement", ec2Object("AvailabilityZone", placement.zone),
		"NetworkInterfaces", []any{ec2Object(
			"DeviceIndex", int64(0), "SubnetId", subnetID, "Groups", []any{groupID},
			"AssociatePublicIpAddress", true, "DeleteOnTermination", true,
		)},
		"BlockDeviceMappings", blockDevices,
		"MetadataOptions", metadataOptions,
		"UserData", base64.StdEncoding.EncodeToString([]byte(bootstrapScript)),
		"TagSpecifications", tagSpecifications,
	)
	if args.spot {
		options := ec2Object("SpotInstanceType", "one-time", "InstanceInterruptionBehavior", "terminate")
		if args.spotMaxPrice != nil {
			options.Set("MaxPrice", *args.spotMaxPrice)
		}
		launchRequest.Set("InstanceMarketOptions", ec2Object("MarketType", "spot", "SpotOptions", options))
	}
	if args.runtime == ec2RuntimeNitro {
		launchRequest.Set("EnclaveOptions", ec2Object("Enabled", true))
	}
	var profile *string
	if args.mbxRemote != nil {
		name, err := ec2PrepareMbxInstanceProfile(cloud, identity, *args.mbxRemote)
		switch {
		case err == nil:
			profile = &name
		case ec2AwsPermissionDenied(err):
			var failure *ec2AwsFailure
			errors.As(err, &failure)
			var action strings.Builder
			for _, part := range strings.Split(failure.operation, "-") {
				if part == "" {
					continue
				}
				action.WriteString(strings.ToUpper(part[:1]))
				action.WriteString(part[1:])
			}
			fmt.Fprintln(os.Stderr, l10n.F("Remote cache is off for this host. AWS denied IAM profile setup (%s). Grant iam:%s to the EC2 provisioning identity.", err, action.String()))
		default:
			return nil, err
		}
	}
	record.LaunchUncertain = true
	if err := record.save(root); err != nil {
		return nil, err
	}
	launched, remoteEnabled, err := ec2LaunchInstance(cloud, launchRequest, profile)
	if err != nil {
		return nil, err
	}
	launchedInstance := valueElement(valueMember(launched, "Instances"), 0)
	id, err := requiredString(valueMember(launchedInstance, "InstanceId"), "AWS launch response has no instance ID")
	if err != nil {
		return nil, err
	}
	record.InstanceID = &id
	// The launch is acknowledged by this build: until termination is confirmed,
	// an empty inventory can be its post-launch consistency window.
	record.LaunchAcknowledged = true
	if args.spot {
		record.SpotRequestID = nil
		if requestID, ok := valueString(valueMember(launchedInstance, "SpotInstanceRequestId")); ok {
			record.SpotRequestID = &requestID
		}
	}
	record.LaunchUncertain = args.spot && record.SpotRequestID == nil
	if err := record.save(root); err != nil {
		return nil, err
	}
	if record.LaunchUncertain {
		return nil, l10n.Errorf("AWS launch response omitted the Spot request ID; retain the operation for recovery")
	}
	fmt.Fprintln(os.Stderr, l10n.F("Launched %s; waiting for EC2 running state and cloud-init.", id))
	if _, err := cloud.call("ec2", []string{"wait", "instance-running"}, ec2Object("InstanceIds", []any{id})); err != nil {
		return nil, err
	}
	live, err := cloud.ec2("describe-instances", ec2Object("InstanceIds", []any{id}))
	if err != nil {
		return nil, err
	}
	liveInstance := valueElement(valueMember(valueElement(valueMember(live, "Reservations"), 0), "Instances"), 0)
	host, err := requiredString(valueMember(liveInstance, "PublicIpAddress"), "instance has no public IPv4; use a public subnet")
	if err != nil {
		return nil, err
	}
	connect := func(address string) (core.SshConnection, error) {
		if args.runtime == ec2RuntimeNitro {
			return ec2ConnectionForUser(record, root, address, "ec2-user")
		}
		return ec2Connection(record, root, address)
	}
	ssh, err := connect(host)
	if err != nil {
		return nil, err
	}
	sshTarget := core.SshTargetFromSshConnection(&ssh)
	if err := controller.WaitForEC2SSH(core.ProcessExecutor{}, &sshTarget); err != nil {
		return nil, err
	}
	var verifyCommand string
	if args.runtime == ec2RuntimeNitro {
		// The bootstrap puts the enclave memory pool on the kernel command
		// line; it takes effect at the next boot. The reboot is issued here,
		// not by the bootstrap, so the wait can tell the new boot from the
		// old one instead of racing the shutdown.
		output, err := ec2ExecuteSSH(&ssh, ec2CloudInitWait+"; cat /proc/sys/kernel/random/boot_id", nil)
		if err != nil {
			return nil, err
		}
		lines := rustLines(core.LossyUTF8(output.Stdout))
		bootID := ""
		if len(lines) > 0 {
			bootID = strings.TrimSpace(lines[len(lines)-1])
		}
		if bootID == "" {
			return nil, l10n.Errorf("the host did not report its boot ID")
		}
		if _, err := ec2ExecuteSSH(&ssh, "sudo systemctl --no-block reboot", nil); err != nil {
			return nil, err
		}
		fmt.Fprintln(os.Stderr, l10n.F("Rebooting %s to reserve the Nitro Enclaves memory pool.", id))
		if err := controller.WaitForEC2Reboot(core.ProcessExecutor{}, &sshTarget, bootID); err != nil {
			return nil, err
		}
		verifyCommand = ec2NitroVerifyCommand
	} else {
		verifyCommand = ec2CloudInitWait + "; podman info --format '{{.Host.Security.Rootless}}:{{.Store.GraphDriverName}}'"
	}
	output, err := ec2ExecuteSSH(&ssh, verifyCommand, nil)
	if err != nil {
		return nil, err
	}
	if args.runtime == ec2RuntimePodman {
		overlay := slices.ContainsFunc(rustLines(core.LossyUTF8(output.Stdout)), func(line string) bool {
			return strings.TrimSpace(line) == "true:overlay"
		})
		if !overlay {
			return nil, l10n.Errorf("Podman did not report rootless overlay operation")
		}
	}
	// Attach the persistent address after cloud-init's package downloads
	// finish: associating an EIP replaces the auto-assigned public IPv4 and
	// drops in-flight outbound connections from apt-get/dnf.
	address, err := cloud.ec2("allocate-address", ec2Object(
		"Domain", "vpc", "TagSpecifications", []any{ec2Tags(record, "elastic-ip")},
	))
	if err != nil {
		return nil, err
	}
	allocation, err := requiredString(valueMember(address, "AllocationId"), "AWS returned no Elastic IP allocation ID")
	if err != nil {
		return nil, err
	}
	host, err = requiredString(valueMember(address, "PublicIp"), "AWS returned no Elastic IP address")
	if err != nil {
		return nil, err
	}
	if _, err := cloud.ec2("associate-address", ec2Object("InstanceId", id, "AllocationId", allocation)); err != nil {
		return nil, err
	}
	ssh, err = connect(host)
	if err != nil {
		return nil, err
	}
	sshTarget = core.SshTargetFromSshConnection(&ssh)
	if err := controller.WaitForEC2SSH(core.ProcessExecutor{}, &sshTarget); err != nil {
		return nil, err
	}
	var cache *core.TargetBuildCache
	switch {
	case args.runtime == ec2RuntimePodman:
		directory := ec2EBSCacheDirectory
		if localNVMe {
			directory = ec2NVMeCacheDirectory
		}
		cache = &core.TargetBuildCache{Directory: &directory}
	case remoteEnabled:
		cache = &core.TargetBuildCache{Remote: args.mbxRemote, RemoteRegion: args.mbxRemoteRegion}
	}
	machine := core.MachineSsh{SSH: ssh, WorkspacePrefix: core.DefaultWorkspacePrefix, TargetBuildCache: cache}
	if args.runtime == ec2RuntimePodman {
		fmt.Fprintln(os.Stderr, l10n.T("Installing mj's pinned mbx on the new host."))
		if _, err := buildcache.InstallMbx(machine, core.ProcessExecutor{}); err != nil {
			return nil, err
		}
	}
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		_, machineExists := config.Machines[core.MachineID(record.Target)]
		_, targetExists := config.Targets[record.Target]
		if machineExists || targetExists {
			return struct{}{}, l10n.Errorf("machine or target %s was added concurrently; the VM is retained", core.RustDebugString(record.Target))
		}
		machineID, err := core.NewMachineID(record.Target)
		if err != nil {
			return struct{}{}, err
		}
		if config.Machines == nil {
			config.Machines = map[core.MachineID]core.Machine{}
		}
		if config.Targets == nil {
			config.Targets = map[string]core.TargetTemplate{}
		}
		if config.DisabledTargets == nil {
			config.DisabledTargets = map[string]struct{}{}
		}
		config.Machines[machineID] = machine
		cpus := strconv.FormatUint(uint64(*args.cpus), 10)
		memory := strconv.FormatUint(uint64(*args.memoryGiB), 10) + "g"
		container := core.ContainerTemplate{
			Image:            core.DefaultSessionImage,
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         &platform,
			CPUs:             &cpus,
			Memory:           &memory,
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		}
		switch args.runtime {
		case ec2RuntimePodman:
			config.Targets[record.Target] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: container}
		case ec2RuntimeNitro:
			config.Targets[record.Target] = core.TargetTemplateSshNitro{SSH: ssh, ContainerTemplate: container}
		}
		// A configured disabled kind suppresses runtime discovery, so a
		// Podman or Nitro host never acquires a second, usable bare target.
		prefix := []rune(record.Target)
		if len(prefix) > 60 {
			prefix = prefix[:60]
		}
		raw := core.UniqueConfigID(config.Targets, string(prefix)+"-raw")
		config.Targets[raw] = core.TargetTemplateSshBare{
			SSH:             machine.SSH,
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: machine.WorkspacePrefix,
		}
		config.DisabledTargets[raw] = struct{}{}
		return struct{}{}, nil
	}); err != nil {
		return nil, err
	}
	// Provisioning is complete. Image warming owns only its image gate,
	// so destroying the registered host never waits for this download.
	record.Attempts[len(record.Attempts)-1].Outcome = "created"
	if err := record.save(root); err != nil {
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
		if args.runtime == ec2RuntimeNitro {
			if err := workerstaging.EnsureMicrovmEngine(&sshTarget, core.ProcessExecutor{}); err != nil {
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
				if err := workerstaging.PrestageHostContainerWorker(core.ProcessExecutor{}, &sshTarget, targetPlatform); err != nil {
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

// ec2DiscoverControllerCIDR is this controller's public IPv4 as a /32.
func ec2DiscoverControllerCIDR() (string, error) {
	// reqwest's blocking client times a request out after 30 seconds.
	httpClient := http.Client{Timeout: 30 * time.Second}
	response, err := httpClient.Get("https://checkip.amazonaws.com")
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		kind := "client"
		if response.StatusCode >= 500 {
			kind = "server"
		}
		return "", fmt.Errorf("HTTP status %s error (%s) for url (https://checkip.amazonaws.com/)", kind, response.Status) //l10n:ignore library-style HTTP status cause, as the HTTP client words it
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	address, err := netip.ParseAddr(strings.TrimSpace(string(body)))
	if err != nil || !address.Is4() {
		return "", l10n.Errorf("discover controller public IPv4; alternatively pass --ssh-cidr: %w", errors.New("invalid IPv4 address syntax")) //l10n:ignore the wrapped cause is a parser's message, as net/netip words it
	}
	return address.String() + "/32", nil
}

// ec2CleanupCommand is the command that destroys the operation's resources.
func ec2CleanupCommand(record *ec2Record) string {
	command := mjCommand(fmt.Sprintf("ec2 destroy %s --region %s", record.Operation, record.Region))
	if record.AwsProfile != nil {
		command += " --aws-profile " + core.PosixQuote(*record.AwsProfile)
	}
	return command
}
