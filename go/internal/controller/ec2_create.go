package controller

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"fmt"
	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Ec2PrepareInertAttemptLocked creates the durable attempt before its job links it.
// The caller holds the target lock.
func Ec2PrepareInertAttemptLocked(root, operation, targetName, region, account string, awsProfile *string, jobID string, spec *Ec2LaunchSpec) (Ec2Record, error) {
	record := Ec2Record{Operation: operation, Target: targetName, Region: region, Account: account, AwsProfile: awsProfile, ReplacementJobID: &jobID, LaunchSpec: spec, Spot: true, AutoReplace: true, State: Ec2RecordStatePreparing, Attempts: []Ec2Attempt{}}
	dir, err := record.Directory(root)
	if err != nil {
		return Ec2Record{}, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return Ec2Record{}, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return Ec2Record{}, err
	}
	if err := record.Save(root); err != nil {
		// Leave an unrecognized directory for inspection if writing failed.
		return Ec2Record{}, err
	}
	return record, nil
}

// Ec2SweepUnlinkedInertAttemptsLocked removes only untouched attempts owned by
// this job and not linked by the durable job record. The caller holds the lock.
func Ec2SweepUnlinkedInertAttemptsLocked(root, targetName, jobID string, linkedOperation *string) error {
	records, err := Ec2Records(root)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Target != targetName || record.ReplacementJobID == nil || *record.ReplacementJobID != jobID || linkedOperation != nil && record.Operation == *linkedOperation || record.State != Ec2RecordStatePreparing || record.InstanceID != nil || record.SpotRequestID != nil || record.LaunchUncertain || record.LaunchAcknowledged || record.EipAllocationPending || record.EipAllocationID != nil || record.PublicIP != nil || record.Platform != nil || record.LocalNVMe || len(record.Attempts) != 0 || record.HostReady || record.DestroyRequested || record.InstanceTerminated || record.InstanceMissing || record.SpotRequestResolved || record.ReplacementTombstone {
			continue
		}
		dir, err := record.Directory(root)
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if len(entries) != 1 || entries[0].Name() != "resources.json" || !entries[0].Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, "resources.json")); err != nil {
			return err
		}
		if err := os.Remove(dir); err != nil {
			return err
		}
	}
	return nil
}

// Ec2BuildReplacementPlacements constructs the same-region search order.
func Ec2BuildReplacementPlacements(ctx context.Context, cloud *Ec2Cloud, spec *Ec2LaunchSpec) ([]core.Ec2PlacementAttempt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if spec == nil || len(spec.InstanceTypes) == 0 {
		return nil, fmt.Errorf("EC2 launch spec has no instance types")
	}
	cloud = cloud.withContext(ctx)
	zones := slices.Clone(spec.Zones)
	if spec.Subnet != nil {
		answer, err := cloud.Ec2("describe-subnets", Ec2Object("SubnetIds", []any{*spec.Subnet}))
		if err != nil {
			return nil, err
		}
		subnets, err := RequiredArray(ValueMember(answer, "Subnets"), "AWS returned no Subnets")
		if err != nil {
			return nil, err
		}
		if len(subnets) != 1 {
			return nil, fmt.Errorf("AWS returned no unique subnet %s", *spec.Subnet)
		}
		zone, err := RequiredString(ValueMember(subnets[0], "AvailabilityZone"), "subnet has no availability zone")
		if err != nil {
			return nil, err
		}
		zones = []string{zone}
	} else if len(zones) == 0 {
		answer, err := cloud.Ec2("describe-availability-zones", Ec2Object("Filters", []any{Ec2Object("Name", "zone-type", "Values", []any{"availability-zone"}), Ec2Object("Name", "state", "Values", []any{"available"})}))
		if err != nil {
			return nil, err
		}
		listed, err := RequiredArray(ValueMember(answer, "AvailabilityZones"), "AWS returned no AvailabilityZones")
		if err != nil {
			return nil, err
		}
		for _, item := range listed {
			zone, err := RequiredString(ValueMember(item, "ZoneName"), "availability zone has no name")
			if err != nil {
				return nil, err
			}
			zones = append(zones, zone)
		}
		slices.Sort(zones)
		zones = slices.Compact(zones)
	}
	if len(zones) == 0 {
		return nil, fmt.Errorf("AWS returned no available zones")
	}
	if spec.Subnet == nil && spec.CreatedZone != "" && slices.Contains(zones, spec.CreatedZone) {
		zones = slices.DeleteFunc(zones, func(zone string) bool { return zone == spec.CreatedZone })
		zones = append(zones, spec.CreatedZone)
	}
	var placements []core.Ec2PlacementAttempt
	for _, instanceType := range spec.InstanceTypes {
		for _, zone := range zones {
			placements = append(placements, core.Ec2PlacementAttempt{Zone: zone, InstanceType: instanceType})
		}
	}
	return placements, nil
}

// IsEc2PlacementRefusal reports a classified Spot placement refusal.
func IsEc2PlacementRefusal(err error) bool { _, ok := Ec2RefusalOf(err, true); return ok }

const (
	ec2NVMeCacheDirectory = "/mnt/nvme/mbx"
	ec2EBSCacheDirectory  = "/mnt/ebs/mbx"
	ec2PodmanOSDiskGiB    = 16
	ec2PodmanDataDevice   = "/dev/sdf"
)

func ec2Progress(progress func(string), message string) {
	if progress != nil {
		progress(message)
	}
}

type ec2ProvisionArgs struct {
	runtime                                                   Ec2Runtime
	cpus, memoryGiB, diskGiB                                  *uint32
	mbxRemote, mbxRemoteRegion, subnet, sshCIDR, spotMaxPrice *string
	diskMbps, diskIops                                        *uint32
	zfsCache, spot                                            bool
	mbxRemoteEnabled                                          *bool
	progress                                                  func(string)
}
type ec2ProvisionPlacement struct{ instanceType, zone string }

func ec2GenerateKey(executor core.CommandExecutor, key string) (core.CommandOutput, error) {
	command := core.NewCommandSpec("ssh-keygen", []string{"-q", "-t", "ed25519", "-N", "", "-f", key})
	output, err := executor.Execute(&command)
	if err != nil {
		return output, err
	}
	return core.CheckedCommandOutput(&command, output)
}

// ec2GetOrCreateIAM is the IAM resource, and whether this call created it.
func ec2GetOrCreateIAM(cloud *Ec2Cloud, get, create string, lookup, request any) (any, bool, error) {
	found, err := cloud.Call("iam", []string{get}, lookup)
	if err != nil && Ec2AwsErrorCode(err, "NoSuchEntity") {
		created, err := cloud.Call("iam", []string{create}, request)
		// A create for another target can share this role.
		if err != nil && Ec2AwsErrorCode(err, "EntityAlreadyExists") {
			existing, err := cloud.Call("iam", []string{get}, lookup)
			return existing, false, err
		}
		return created, err == nil, err
	}
	return found, false, err
}

// ec2PrepareMbxInstanceProfile is the IAM instance profile that lets a
// Nitro host read the S3 build cache, created when it does not exist.
func ec2PrepareMbxInstanceProfile(cloud *Ec2Cloud, identity any, remote string) (string, error) {
	bucket, prefix, err := core.MbxS3Location(remote)
	if err != nil {
		return "", err
	}
	arn, _ := ValueString(ValueMember(identity, "Arn"))
	rest, hasPrefix := strings.CutPrefix(arn, "arn:")
	partition, _, hasPartition := strings.Cut(rest, ":")
	if !hasPrefix || !hasPartition {
		return "", l10n.Errorf("AWS identity has no ARN partition")
	}
	digestBytes := sha256.Sum256([]byte(bucket + "/" + prefix))
	digest := core.LowerHex(digestBytes[:])
	name := "mjolnir-nitro-mbx-" + digest[:8]
	description := "Mjolnir Nitro build cache scope " + digest
	trust, err := jsonvalue.Marshal(Ec2Object(
		"Version", "2012-10-17",
		"Statement", []any{Ec2Object(
			"Effect", "Allow",
			"Principal", Ec2Object("Service", "ec2.amazonaws.com"),
			"Action", "sts:AssumeRole",
		)},
	))
	if err != nil {
		return "", err
	}
	role, created, err := ec2GetOrCreateIAM(cloud, "get-role", "create-role",
		Ec2Object("RoleName", name),
		Ec2Object(
			"RoleName", name,
			"Description", description,
			"AssumeRolePolicyDocument", string(trust),
		))
	if err != nil {
		return "", err
	}
	// CreateRole's response omits the description, so only a role that
	// already existed is checked against it.
	if !created && !ValueIs(ValueMember(ValueMember(role, "Role"), "Description"), description) {
		return "", l10n.Errorf("IAM role %s already exists for a different purpose", name)
	}
	bucketARN := "arn:" + partition + ":s3:::" + bucket
	objectPattern := "*"
	if prefix != "" {
		objectPattern = prefix + "/*"
	}
	// S3 checks bucket-level ListBucket when deciding the status of a
	// missing GetObject. A conditional list grant can turn a miss into 403.
	policy, err := jsonvalue.Marshal(Ec2Object(
		"Version", "2012-10-17",
		"Statement", []any{
			Ec2Object("Effect", "Allow", "Action", "s3:GetObject", "Resource", bucketARN+"/"+objectPattern),
			Ec2Object("Effect", "Allow", "Action", "s3:ListBucket", "Resource", bucketARN),
		},
	))
	if err != nil {
		return "", err
	}
	if _, err := cloud.Call("iam", []string{"put-role-policy"}, Ec2Object(
		"RoleName", name,
		"PolicyName", "mjolnir-nitro-mbx-read",
		"PolicyDocument", string(policy),
	)); err != nil {
		return "", err
	}
	lookup := Ec2Object("InstanceProfileName", name)
	profile, _, err := ec2GetOrCreateIAM(cloud, "get-instance-profile", "create-instance-profile", lookup, lookup)
	if err != nil {
		return "", err
	}
	roles, hasRoles := ValueArray(ValueMember(ValueMember(profile, "InstanceProfile"), "Roles"))
	if hasRoles && len(roles) == 0 {
		if err := func() error {
			_, err := cloud.Call("iam", []string{"add-role-to-instance-profile"},
				Ec2Object("InstanceProfileName", name, "RoleName", name))
			if err == nil {
				return nil
			}
			// A concurrent create can have added the same role already.
			if !Ec2AwsErrorCode(err, "LimitExceeded") {
				return err
			}
			observed, lookupErr := cloud.Call("iam", []string{"get-instance-profile"}, lookup)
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
	roles, ok := ValueArray(ValueMember(ValueMember(profile, "InstanceProfile"), "Roles"))
	return ok && len(roles) == 1 && ValueIs(ValueMember(roles[0], "RoleName"), name)
}

// ec2LaunchInstance runs the instance, with the IAM instance profile when
// there is one, and reports whether it launched with it.
func ec2LaunchInstance(ctx context.Context, cloud *Ec2Cloud, request jsonvalue.Object, profile *string, progress func(string)) (any, bool, error) {
	if profile == nil {
		launched, err := cloud.Ec2("run-instances", request)
		return launched, false, err
	}
	request = request.Clone()
	request.Set("IamInstanceProfile", Ec2Object("Name", *profile))
	backoff := 250 * time.Millisecond
	for {
		launched, err := cloud.Ec2("run-instances", request)
		if err == nil {
			return launched, true, nil
		}
		switch {
		case Ec2AwsPermissionDenied(err):
			// A RunInstances denial can encode the missing action. Only a
			// successful launch without the profile isolates the denial.
			request.SwapDelete("IamInstanceProfile")
			instance, retryErr := cloud.Ec2("run-instances", request)
			if retryErr != nil {
				return nil, false, l10n.Errorf("launch with IAM instance profile %s was denied: %s: %w", *profile, err, retryErr)
			}
			ec2Progress(progress, l10n.F("Remote cache is off for this host. AWS denied launch with IAM instance profile %s. Grant iam:PassRole on the role %s to the EC2 provisioning identity: %s", *profile, *profile, err))
			return instance, false, nil
		case Ec2AwsErrorCode(err, "InvalidParameterValue") && strings.Contains(err.Error(), "Invalid IAM Instance Profile"):
			lookup := Ec2Object("InstanceProfileName", *profile)
			for {
				ec2Progress(progress, l10n.F("EC2 is waiting for IAM instance profile %s to propagate. Retrying in %s.", *profile, ec2DurationDebug(backoff)))
				timer := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, false, ctx.Err()
				case <-timer.C:
				}
				// The AWS CLI's standard retry behavior caps backoff at 20s.
				backoff = min(backoff*2, 20*time.Second)
				observed, err := cloud.Call("iam", []string{"get-instance-profile"}, lookup)
				if err == nil {
					if ec2ProfileHasRole(observed, *profile) {
						break
					}
					if roles, ok := ValueArray(ValueMember(ValueMember(observed, "InstanceProfile"), "Roles")); ok && len(roles) == 0 {
						continue
					}
					return nil, false, l10n.Errorf("IAM instance profile %s has an unexpected role", *profile)
				}
				if Ec2AwsErrorCode(err, "NoSuchEntity") {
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

func ec2ProvisionBody(ctx context.Context, args *ec2ProvisionArgs, placement ec2ProvisionPlacement, cloud *Ec2Cloud, executor core.CommandExecutor, record *Ec2Record, root string, identity any, lookups *Ec2ProvisionLookups) (Ec2Record, error) {
	if record.InstanceID == nil {
		offerings, err := cloud.Ec2("describe-instance-type-offerings", Ec2Object(
			"LocationType", "availability-zone",
			"Filters", []any{
				Ec2Object("Name", "instance-type", "Values", []any{placement.instanceType}),
				Ec2Object("Name", "location", "Values", []any{placement.zone}),
			},
		))
		if err != nil {
			return Ec2Record{}, err
		}
		offered, err := RequiredArray(ValueMember(offerings, "InstanceTypeOfferings"), "AWS returned no InstanceTypeOfferings")
		if err != nil {
			return Ec2Record{}, err
		}
		if len(offered) == 0 {
			return Ec2Record{}, Ec2PlacementUnavailable(l10n.F("%s is not offered in %s", placement.instanceType, placement.zone))
		}
	}
	info, err := lookups.call(cloud, "ec2", "describe-instance-types", Ec2Object("InstanceTypes", []any{placement.instanceType}))
	if err != nil {
		return Ec2Record{}, err
	}
	types, _ := ValueArray(ValueMember(info, "InstanceTypes"))
	if len(types) == 0 {
		return Ec2Record{}, l10n.Errorf("AWS returned no instance type")
	}
	instanceType := types[0]
	if args.runtime == Ec2Runtime("nitro") && !ValueIs(ValueMember(instanceType, "NitroEnclavesSupport"), "supported") {
		return Ec2Record{}, Ec2PlacementUnavailable(l10n.F("%s does not support Nitro Enclaves", placement.instanceType))
	}
	architecture, err := RequiredArray(ValueMember(ValueMember(instanceType, "ProcessorInfo"), "SupportedArchitectures"), "instance type has no CPU architecture")
	if err != nil {
		return Ec2Record{}, err
	}
	var amiArchitecture, platform string
	switch {
	case slices.ContainsFunc(architecture, func(value any) bool { return ValueIs(value, "x86_64") }):
		amiArchitecture, platform = "amd64", "linux/amd64"
	case slices.ContainsFunc(architecture, func(value any) bool { return ValueIs(value, "arm64") }):
		amiArchitecture, platform = "arm64", "linux/arm64"
	default:
		return Ec2Record{}, l10n.Errorf("instance type does not support Ubuntu amd64 or arm64")
	}
	storage := ValueMember(instanceType, "InstanceStorageInfo")
	storageSize, hasStorage := ValueUnsigned(ValueMember(storage, "TotalSizeInGB"))
	nvmeSupport, hasNvme := ValueString(ValueMember(storage, "NvmeSupport"))
	localNVMe := args.runtime == Ec2Runtime("podman") && hasStorage && storageSize > 0 && hasNvme && nvmeSupport != "unsupported"
	if args.zfsCache && !localNVMe {
		return Ec2Record{}, Ec2PlacementUnavailable(l10n.F("%s has no local NVMe instance storage for --zfs-cache", placement.instanceType))
	}
	id := ""
	remoteEnabled := false
	if record.InstanceID != nil {
		id = *record.InstanceID
	} else {
		var subnetAnswer any
		if args.subnet != nil {
			subnetAnswer, err = cloud.Ec2("describe-subnets", Ec2Object("SubnetIds", []any{*args.subnet}))
		} else {
			subnetAnswer, err = cloud.Ec2("describe-subnets", Ec2Object("Filters", []any{
				Ec2Object("Name", "availability-zone", "Values", []any{placement.zone}),
				Ec2Object("Name", "default-for-az", "Values", []any{"true"}),
			}))
		}
		if err != nil {
			return Ec2Record{}, err
		}
		subnets, err := RequiredArray(ValueMember(subnetAnswer, "Subnets"), "AWS returned no Subnets")
		if err != nil {
			return Ec2Record{}, err
		}
		if len(subnets) == 0 && args.subnet == nil {
			return Ec2Record{}, Ec2PlacementUnavailable(l10n.F("%s has no default subnet; trying the next placement", placement.zone))
		}
		if len(subnets) != 1 {
			return Ec2Record{}, l10n.Errorf("no unique default subnet in %s; pass --subnet", placement.zone)
		}
		if !ValueIs(ValueMember(subnets[0], "AvailabilityZone"), placement.zone) {
			return Ec2Record{}, l10n.Errorf("--subnet is outside --zone")
		}
		subnetID, err := RequiredString(ValueMember(subnets[0], "SubnetId"), "subnet has no ID")
		if err != nil {
			return Ec2Record{}, err
		}
		vpc, err := RequiredString(ValueMember(subnets[0], "VpcId"), "subnet has no VPC")
		if err != nil {
			return Ec2Record{}, err
		}
		ssmArchitecture := amiArchitecture
		if amiArchitecture == "amd64" {
			ssmArchitecture = "x86_64"
		}
		var parameterName string
		switch args.runtime {
		case Ec2Runtime("podman"):
			parameterName = fmt.Sprintf("/aws/service/canonical/ubuntu/server/24.04/stable/current/%s/hvm/ebs-gp3/ami-id", amiArchitecture)
		case Ec2Runtime("nitro"):
			parameterName = fmt.Sprintf("/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-6.18-%s", ssmArchitecture)
		}
		parameter, err := lookups.call(cloud, "ssm", "get-parameter", Ec2Object("Name", parameterName))
		if err != nil {
			return Ec2Record{}, err
		}
		ami, err := RequiredString(ValueMember(ValueMember(parameter, "Parameter"), "Value"), "Ubuntu SSM parameter has no image ID")
		if err != nil {
			return Ec2Record{}, err
		}
		rootDevice := "/dev/xvda"
		if args.runtime == Ec2Runtime("podman") {
			image, err := lookups.call(cloud, "ec2", "describe-images", Ec2Object(
				"ImageIds", []any{ami},
				"Owners", []any{"099720109477"},
			))
			if err != nil {
				return Ec2Record{}, err
			}
			images, _ := ValueArray(ValueMember(image, "Images"))
			if len(images) == 0 {
				return Ec2Record{}, l10n.Errorf("image is not published by Canonical")
			}
			rootDevice, err = RequiredString(ValueMember(images[0], "RootDeviceName"), "Ubuntu image has no root device")
			if err != nil {
				return Ec2Record{}, err
			}
		}
		var cidr string
		switch {
		case lookups != nil && lookups.cidr != nil:
			cidr = *lookups.cidr
		case args.sshCIDR != nil:
			cidr = *args.sshCIDR
		default:
			cidr, err = ec2DiscoverControllerCIDR(ctx)
			if err != nil {
				return Ec2Record{}, err
			}
		}
		if lookups != nil {
			lookups.cidr = &cidr
		}
		record.State = Ec2RecordStateActive
		if err := record.Save(root); err != nil {
			return Ec2Record{}, err
		}
		directory, err := record.Directory(root)
		if err != nil {
			return Ec2Record{}, err
		}

		key := filepath.Join(directory, "id_ed25519")
		if _, err := os.Stat(key); errors.Is(err, os.ErrNotExist) {
			if _, err := ec2GenerateKey(executor, key); err != nil {
				return Ec2Record{}, err
			}
		} else if err != nil {
			return Ec2Record{}, err
		}
		keyName := "mj-ec2-" + record.Operation
		publicKey, err := os.ReadFile(filepath.Join(directory, "id_ed25519.pub"))
		if err != nil {
			return Ec2Record{}, err
		}
		keysAnswer, err := cloud.Ec2("describe-key-pairs", Ec2Object("Filters", Ec2ManagedFilters(&record.Operation)))
		if err != nil {
			return Ec2Record{}, err
		}
		keys, err := RequiredArray(ValueMember(keysAnswer, "KeyPairs"), "AWS returned no KeyPairs")
		if err != nil {
			return Ec2Record{}, err
		}
		if len(keys) > 1 {
			return Ec2Record{}, fmt.Errorf("operation %s has multiple key pairs", record.Operation)
		}
		if len(keys) == 0 {
			if _, err := cloud.Ec2("import-key-pair", Ec2Object("KeyName", keyName, "PublicKeyMaterial", base64.StdEncoding.EncodeToString(publicKey), "TagSpecifications", []any{Ec2Tags(record, "key-pair")})); err != nil {
				return Ec2Record{}, err
			}
		}
		groupsAnswer, err := cloud.Ec2("describe-security-groups", Ec2Object("Filters", Ec2ManagedFilters(&record.Operation)))
		if err != nil {
			return Ec2Record{}, err
		}
		groups, err := RequiredArray(ValueMember(groupsAnswer, "SecurityGroups"), "AWS returned no SecurityGroups")
		if err != nil {
			return Ec2Record{}, err
		}
		if len(groups) > 1 {
			return Ec2Record{}, fmt.Errorf("operation %s has multiple security groups", record.Operation)
		}
		var group any
		if len(groups) == 1 {
			group = groups[0]
		} else {
			hostKind := "Podman"
			if args.runtime == Ec2Runtime("nitro") {
				hostKind = "Nitro"
			}
			group, err = cloud.Ec2("create-security-group", Ec2Object("GroupName", keyName, "Description", fmt.Sprintf("Mjolnir %s host %s", hostKind, record.Target), "VpcId", vpc, "TagSpecifications", []any{Ec2Tags(record, "security-group")}))
			if err != nil {
				return Ec2Record{}, err
			}
		}
		groupID, err := RequiredString(ValueMember(group, "GroupId"), "AWS returned no security group ID")
		if err != nil {
			return Ec2Record{}, err
		}
		_, err = cloud.Ec2("authorize-security-group-ingress", Ec2Object("GroupId", groupID, "IpPermissions", []any{Ec2Object("IpProtocol", "tcp", "FromPort", int64(22), "ToPort", int64(22), "IpRanges", []any{Ec2Object("CidrIp", cidr)})}))
		if err != nil && !Ec2AwsErrorCode(err, "InvalidPermission.Duplicate") {
			return Ec2Record{}, err
		}
		var bootstrapScript string
		switch args.runtime {
		case Ec2Runtime("podman"):
			bootstrapScript = Ec2Bootstrap(localNVMe)
		case Ec2Runtime("nitro"):
			bootstrapScript = Ec2NitroBootstrap(amiArchitecture)
		}
		dataEBS := Ec2Object(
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
		case Ec2Runtime("podman"):
			blockDevices = []any{
				Ec2Object(
					"DeviceName", rootDevice,
					"Ebs", Ec2Object(
						"VolumeSize", int64(ec2PodmanOSDiskGiB),
						"VolumeType", "gp3",
						"Encrypted", true,
						"DeleteOnTermination", true,
					),
				),
				Ec2Object("DeviceName", ec2PodmanDataDevice, "Ebs", dataEBS),
			}
		case Ec2Runtime("nitro"):
			blockDevices = []any{Ec2Object("DeviceName", rootDevice, "Ebs", dataEBS)}
		}
		metadataOptions := Ec2Object("HttpTokens", "required", "HttpEndpoint", "enabled")
		tagSpecifications := []any{Ec2Tags(record, "instance"), Ec2Tags(record, "volume")}
		if args.spot {
			tagSpecifications = append(tagSpecifications, Ec2Tags(record, "spot-instances-request"))
		}
		if args.runtime == Ec2Runtime("nitro") {
			metadataOptions.Set("HttpPutResponseHopLimit", int64(1))
		}
		launchRequest := Ec2Object(
			"ImageId", ami, "InstanceType", placement.instanceType, "MinCount", int64(1), "MaxCount", int64(1),
			"KeyName", keyName, "ClientToken", record.Operation, "Placement", Ec2Object("AvailabilityZone", placement.zone),
			"NetworkInterfaces", []any{Ec2Object(
				"DeviceIndex", int64(0), "SubnetId", subnetID, "Groups", []any{groupID},
				"AssociatePublicIpAddress", true, "DeleteOnTermination", true,
			)},
			"BlockDeviceMappings", blockDevices,
			"MetadataOptions", metadataOptions,
			"UserData", base64.StdEncoding.EncodeToString([]byte(bootstrapScript)),
			"TagSpecifications", tagSpecifications,
		)
		if args.spot {
			options := Ec2Object("SpotInstanceType", "one-time", "InstanceInterruptionBehavior", "terminate")
			if args.spotMaxPrice != nil {
				options.Set("MaxPrice", *args.spotMaxPrice)
			}
			launchRequest.Set("InstanceMarketOptions", Ec2Object("MarketType", "spot", "SpotOptions", options))
		}
		if args.runtime == Ec2Runtime("nitro") {
			launchRequest.Set("EnclaveOptions", Ec2Object("Enabled", true))
		}
		var profile *string
		if args.mbxRemote != nil {
			name, err := ec2PrepareMbxInstanceProfile(cloud, identity, *args.mbxRemote)
			switch {
			case err == nil:
				profile = &name
			case Ec2AwsPermissionDenied(err):
				var failure *Ec2AwsFailure
				errors.As(err, &failure)
				var action strings.Builder
				for _, part := range strings.Split(failure.Operation, "-") {
					if part == "" {
						continue
					}
					action.WriteString(strings.ToUpper(part[:1]))
					action.WriteString(part[1:])
				}
				ec2Progress(args.progress, l10n.F("Remote cache is off for this host. AWS denied IAM profile setup (%s). Grant iam:%s to the EC2 provisioning identity.", err, action.String()))
			default:
				return Ec2Record{}, err
			}
		}
		record.LaunchUncertain = true
		if err := record.Save(root); err != nil {
			return Ec2Record{}, err
		}
		launched, remote, err := ec2LaunchInstance(ctx, cloud, launchRequest, profile, args.progress)
		if err != nil {
			return Ec2Record{}, err
		}
		remoteEnabled = remote
		if args.mbxRemoteEnabled != nil {
			*args.mbxRemoteEnabled = remote
		}
		launchedInstance := ValueElement(ValueMember(launched, "Instances"), 0)
		id, err = RequiredString(ValueMember(launchedInstance, "InstanceId"), "AWS launch response has no instance ID")
		if err != nil {
			return Ec2Record{}, err
		}
		record.InstanceID = &id
		if record.LaunchSpec != nil {
			record.LaunchSpec.CreatedZone = placement.zone
		}
		// The launch is acknowledged by this build: until termination is confirmed,
		// an empty inventory can be its post-launch consistency window.
		record.LaunchAcknowledged = true
		if args.spot {
			record.SpotRequestID = nil
			if requestID, ok := ValueString(ValueMember(launchedInstance, "SpotInstanceRequestId")); ok {
				record.SpotRequestID = &requestID
			}
		}
		record.LaunchUncertain = args.spot && record.SpotRequestID == nil
		if err := record.Save(root); err != nil {
			return Ec2Record{}, err
		}
		if record.LaunchUncertain {
			return Ec2Record{}, l10n.Errorf("AWS launch response omitted the Spot request ID; retain the operation for recovery")
		}

	}
	ec2Progress(args.progress, l10n.F("Launched %s; waiting for EC2 running state and cloud-init.", id))
	if _, err := cloud.Call("ec2", []string{"wait", "instance-running"}, Ec2Object("InstanceIds", []any{id})); err != nil {
		return Ec2Record{}, err
	}
	live, err := cloud.Ec2("describe-instances", Ec2Object("InstanceIds", []any{id}))
	if err != nil {
		return Ec2Record{}, err
	}
	liveInstance := ValueElement(ValueMember(ValueElement(ValueMember(live, "Reservations"), 0), "Instances"), 0)
	host, err := RequiredString(ValueMember(liveInstance, "PublicIpAddress"), "instance has no public IPv4; use a public subnet")
	if err != nil {
		return Ec2Record{}, err
	}
	connect := func(address string) (core.SshConnection, error) {
		if args.runtime == Ec2Runtime("nitro") {
			return Ec2ConnectionForUser(record, root, address, "ec2-user")
		}
		return Ec2Connection(record, root, address)
	}
	ssh, err := connect(host)
	if err != nil {
		return Ec2Record{}, ec2PostLaunchFailure(err)
	}
	sshTarget := core.SshTargetFromSshConnection(&ssh)
	if err := WaitForEC2SSH(executor, &sshTarget); err != nil {
		return Ec2Record{}, ec2PostLaunchFailure(err)
	}
	var verifyCommand string
	if args.runtime == Ec2Runtime("nitro") {
		// The bootstrap puts the enclave memory pool on the kernel command
		// line; it takes effect at the next boot. The reboot is issued here,
		// not by the bootstrap, so the wait can tell the new boot from the
		// old one instead of racing the shutdown.
		output, err := Ec2ExecuteSSH(executor, &ssh, ec2CloudInitWait+"; cat /proc/sys/kernel/random/boot_id", nil)
		if err != nil {
			return Ec2Record{}, ec2PostLaunchFailure(err)
		}
		lines := strings.Split(strings.TrimSpace(core.LossyUTF8(output.Stdout)), "\n")
		bootID := ""
		if len(lines) > 0 {
			bootID = strings.TrimSpace(lines[len(lines)-1])
		}
		if bootID == "" {
			return Ec2Record{}, ec2PostLaunchFailure(l10n.Errorf("the host did not report its boot ID"))
		}
		if _, err := Ec2ExecuteSSH(executor, &ssh, "sudo systemctl --no-block reboot", nil); err != nil {
			return Ec2Record{}, ec2PostLaunchFailure(err)
		}
		ec2Progress(args.progress, l10n.F("Rebooting %s to reserve the Nitro Enclaves memory pool.", id))
		if err := WaitForEC2Reboot(executor, &sshTarget, bootID); err != nil {
			return Ec2Record{}, ec2PostLaunchFailure(err)
		}
		verifyCommand = ec2NitroVerifyCommand
	} else {
		verifyCommand = ec2CloudInitWait + "; podman info --format '{{.Host.Security.Rootless}}:{{.Store.GraphDriverName}}'"
	}
	output, err := Ec2ExecuteSSH(executor, &ssh, verifyCommand, nil)
	if err != nil {
		return Ec2Record{}, ec2PostLaunchFailure(err)
	}
	if args.runtime == Ec2Runtime("podman") {
		overlay := slices.ContainsFunc(strings.Split(core.LossyUTF8(output.Stdout), "\n"), func(line string) bool {
			return strings.TrimSpace(line) == "true:overlay"
		})
		if !overlay {
			return Ec2Record{}, ec2PostLaunchFailure(l10n.Errorf("Podman did not report rootless overlay operation"))
		}
	}
	// Attach the persistent address after cloud-init's package downloads
	// finish: associating an EIP replaces the auto-assigned public IPv4 and
	// drops in-flight outbound connections from apt-get/dnf.
	allocation, address, err := ec2ProvisionAddress(cloud, record, root)
	if err != nil {
		return Ec2Record{}, err
	}
	host = address
	if _, err := cloud.Ec2("associate-address", Ec2Object("InstanceId", id, "AllocationId", allocation)); err != nil {
		return Ec2Record{}, ec2PostLaunchFailure(err)
	}
	ssh, err = connect(host)
	if err != nil {
		return Ec2Record{}, ec2PostLaunchFailure(err)
	}
	sshTarget = core.SshTargetFromSshConnection(&ssh)
	if err := WaitForEC2SSH(executor, &sshTarget); err != nil {
		return Ec2Record{}, ec2PostLaunchFailure(err)
	}
	var cache *core.TargetBuildCache
	switch {
	case args.runtime == Ec2Runtime("podman"):
		directory := ec2EBSCacheDirectory
		if localNVMe {
			directory = ec2NVMeCacheDirectory
		}
		cache = &core.TargetBuildCache{Directory: &directory}
	case remoteEnabled:
		cache = &core.TargetBuildCache{Remote: args.mbxRemote, RemoteRegion: args.mbxRemoteRegion}
	}
	machine := core.MachineSsh{SSH: ssh, WorkspacePrefix: core.DefaultWorkspacePrefix, TargetBuildCache: cache}
	if args.runtime == Ec2Runtime("podman") {
		ec2Progress(args.progress, l10n.T("Installing mj's pinned mbx on the new host."))
		if _, err := buildcache.InstallMbx(machine, executor); err != nil {
			return Ec2Record{}, ec2PostLaunchFailure(err)
		}
	}
	record.Platform = &platform
	record.LocalNVMe = localNVMe
	record.HostReady = true
	if err := record.Save(root); err != nil {
		return Ec2Record{}, err
	}

	return *record, nil
}

// ec2DiscoverControllerCIDR is this controller's public IPv4 as a /32.
func ec2DiscoverControllerCIDR(ctx context.Context) (string, error) {
	// reqwest's blocking client times a request out after 30 seconds.
	httpClient := http.Client{Timeout: 30 * time.Second}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://checkip.amazonaws.com", nil)
	if err != nil {
		return "", err
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		kind := "client"
		if response.StatusCode >= 500 {
			kind = "server"
		}
		return "", fmt.Errorf("HTTP status %s error (%s) for url (https://checkip.amazonaws.com/)", kind, response.Status)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", err
	}
	address, err := netip.ParseAddr(strings.TrimSpace(string(body)))
	if err != nil || !address.Is4() {
		return "", l10n.Errorf("discover controller public IPv4; alternatively pass --ssh-cidr: %w", errors.New("invalid IPv4 address syntax"))
	}
	return address.String() + "/32", nil
}

// ErrEc2ProvisionPostLaunch identifies a failure on a confirmed instance that
// is safe for the replacement supervisor to clean up.
var ErrEc2ProvisionPostLaunch = errors.New("EC2 host provisioning failed after launch")

func ec2PostLaunchFailure(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) {
		return err
	}
	if _, ok := IsEc2AuthError(err); ok {
		return err
	}
	return fmt.Errorf("%w: %w", ErrEc2ProvisionPostLaunch, err)
}

// ErrEc2ProvisionUncertainEmpty requires inspection instead of repeating a
// non-idempotent AWS operation whose response was lost.
var ErrEc2ProvisionUncertainEmpty = errors.New("EC2 provisioning outcome is uncertain and inventory is empty")

// Ec2ProvisionPlacementOptions describes one durable placement attempt.
type Ec2ProvisionPlacementOptions struct {
	OperationID, TargetName, Region, ExpectedAccount string
	AwsProfile, ReplacementJobID                     *string
	ExcludeOperations                                []string
	Zone, InstanceType                               string
	LaunchSpec                                       *Ec2LaunchSpec
	AutoReplace, Spot                                bool
	MbxRemote, MbxRemoteRegion                       *string
	MbxRemoteEnabled                                 *bool
	ConfigPath                                       string
	Progress                                         func(string)
	Lookups                                          *Ec2ProvisionLookups
}

// Ec2ProvisionPlacementLocked provisions one placement while the caller owns
// the target lock. Existing durable IDs remain authoritative during recovery.
func Ec2ProvisionPlacementLocked(ctx context.Context, root string, cloud *Ec2Cloud, executor core.CommandExecutor, opts Ec2ProvisionPlacementOptions) (Ec2Record, error) {
	if err := ctx.Err(); err != nil {
		return Ec2Record{}, err
	}
	if executor == nil {
		executor = core.ProcessExecutor{}
	}
	copyCloud := *cloud
	copyCloud.Executor = executor
	cloud = copyCloud.withContext(ctx)
	executor = cloud.Executor
	if executor.CancellationRequested() {
		return Ec2Record{}, core.ErrOperationCancelled
	}
	opts.Spot = opts.Spot || opts.AutoReplace || opts.ReplacementJobID != nil
	if opts.LaunchSpec == nil {
		return Ec2Record{}, errors.New("EC2 launch spec is required")
	}
	record, found, err := LoadEc2Record(root, opts.OperationID)
	if err != nil {
		return Ec2Record{}, err
	}
	if !found && opts.ReplacementJobID != nil {
		return Ec2Record{}, fmt.Errorf("replacement attempt %s is missing", opts.OperationID)
	}
	if !found {
		record = &Ec2Record{Operation: opts.OperationID, Target: opts.TargetName, Region: opts.Region, AwsProfile: opts.AwsProfile, State: Ec2RecordStatePreparing, Attempts: []Ec2Attempt{}}
	}
	if record.Target != opts.TargetName || record.Region != opts.Region || found && record.ReplacementJobID != nil && (opts.ReplacementJobID == nil || *record.ReplacementJobID != *opts.ReplacementJobID) {
		return Ec2Record{}, errors.New("EC2 attempt does not match target or region")
	}
	identity, err := opts.Lookups.call(cloud, "sts", "get-caller-identity", Ec2Object())
	if err != nil {
		return *record, err
	}
	account, err := RequiredString(ValueMember(identity, "Account"), "AWS identity has no account ID")
	if err != nil {
		return *record, err
	}
	if opts.ExpectedAccount != "" && account != opts.ExpectedAccount {
		return *record, l10n.Errorf("AWS account %s differs from expected account %s", account, opts.ExpectedAccount)
	}
	if record.Account != "" && record.Account != account {
		return *record, l10n.Errorf("AWS caller account does not match EC2 host record")
	}
	instances, err := cloud.Instances()
	if err != nil {
		return *record, err
	}
	var matched any
	for _, instance := range instances {
		operation, _ := Ec2Tag(instance, "mj:operation")
		target, _ := Ec2Tag(instance, "mj:target")
		if target == opts.TargetName && operation != opts.OperationID && !slices.Contains(opts.ExcludeOperations, operation) && !ValueIs(ValueMember(ValueMember(instance, "State"), "Name"), "terminated") {
			return *record, fmt.Errorf("managed EC2 host %s already exists in %s", opts.TargetName, opts.Region)
		}
		if operation == opts.OperationID && !ValueIs(ValueMember(ValueMember(instance, "State"), "Name"), "terminated") {
			if matched != nil {
				return *record, errors.New("multiple instances match EC2 operation")
			}
			matched = instance
		}
	}
	if record.InstanceID == nil && matched == nil {
		listed, err := ec2DescribeListed(cloud, []any{Ec2Object("Name", "client-token", "Values", []any{opts.OperationID})})
		if err != nil {
			return *record, err
		}
		for _, instance := range listed {
			if ValueIs(ValueMember(instance, "ClientToken"), opts.OperationID) && !ValueIs(ValueMember(ValueMember(instance, "State"), "Name"), "terminated") {
				if matched != nil {
					return *record, errors.New("multiple instances match EC2 client token")
				}
				matched = instance
			}
		}
	}
	if record.InstanceID == nil && opts.Spot {
		result, err := cloud.Ec2("describe-spot-instance-requests", Ec2Object("Filters", Ec2ManagedFilters(&opts.OperationID)))
		if err != nil {
			return *record, err
		}
		requests, err := RequiredArray(ValueMember(result, "SpotInstanceRequests"), "AWS returned no SpotInstanceRequests")
		if err != nil {
			return *record, err
		}
		if len(requests) > 1 {
			return *record, errors.New("multiple Spot requests match EC2 operation")
		}
		if len(requests) == 1 {
			if id, ok := ValueString(ValueMember(requests[0], "SpotInstanceRequestId")); ok {
				record.SpotRequestID = &id
			}
			if id, ok := ValueString(ValueMember(requests[0], "InstanceId")); ok && id != "" {
				record.InstanceID = &id
			}
			if record.InstanceID == nil && matched == nil {
				return *record, ErrEc2ProvisionUncertainEmpty
			}
		}
	}
	if matched != nil && record.InstanceID == nil {
		id, err := RequiredString(ValueMember(matched, "InstanceId"), "instance has no ID")
		if err != nil {
			return *record, err
		}
		record.InstanceID = &id
		if id, ok := ValueString(ValueMember(matched, "SpotInstanceRequestId")); ok {
			record.SpotRequestID = &id
		}
	}
	if record.LaunchUncertain && record.InstanceID == nil {
		return *record, ErrEc2ProvisionUncertainEmpty
	}
	record.Account = account
	record.Spot = opts.Spot
	record.AutoReplace = opts.AutoReplace
	record.ReplacementJobID = opts.ReplacementJobID
	if record.LaunchSpec == nil {
		copySpec := *opts.LaunchSpec
		record.LaunchSpec = &copySpec
	}
	if record.InstanceID != nil {
		record.LaunchUncertain = false
		record.LaunchSpec.CreatedZone = opts.Zone
	}
	dir, err := record.Directory(root)
	if err != nil {
		return *record, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return *record, err
	}
	if err := record.Save(root); err != nil {
		return *record, err
	}
	_, _, addressErr := ec2ReconcileProvisionAddress(cloud, record, root)
	if addressErr != nil && (!errors.Is(addressErr, ErrEc2ProvisionUncertainEmpty) || record.EipAllocationPending || record.EipAllocationID != nil) {
		return *record, addressErr
	}
	if record.HostReady {
		return *record, nil
	}
	spec := opts.LaunchSpec
	args := ec2ProvisionArgs{runtime: spec.Runtime, cpus: &spec.CPUs, memoryGiB: &spec.MemoryGiB, diskGiB: &spec.DiskGiB, mbxRemote: opts.MbxRemote, mbxRemoteRegion: opts.MbxRemoteRegion, subnet: spec.Subnet, sshCIDR: spec.SSHCIDR, spotMaxPrice: spec.SpotMaxPrice, diskMbps: spec.DiskMbps, diskIops: spec.DiskIops, zfsCache: spec.ZFSCache, spot: opts.Spot, mbxRemoteEnabled: opts.MbxRemoteEnabled, progress: opts.Progress}
	_, err = ec2ProvisionBody(ctx, &args, ec2ProvisionPlacement{instanceType: opts.InstanceType, zone: opts.Zone}, cloud, executor, record, root, identity, opts.Lookups)
	if err != nil && record.InstanceID == nil && (IsEc2PlacementRefusal(err) || Ec2DefinitiveLaunchRejection(err)) {
		record.LaunchUncertain = false
		if saveErr := record.Save(root); saveErr != nil {
			return *record, saveErr
		}
	}
	return *record, err
}

func ec2ReconcileProvisionAddress(cloud *Ec2Cloud, record *Ec2Record, root string) (string, string, error) {
	request := Ec2Object("Filters", Ec2ManagedFilters(&record.Operation))
	if record.EipAllocationID != nil {
		request = Ec2Object("AllocationIds", []any{*record.EipAllocationID})
	}
	result, err := cloud.Ec2("describe-addresses", request)
	if err != nil {
		return "", "", err
	}
	addresses, err := RequiredArray(ValueMember(result, "Addresses"), "AWS returned no Addresses")
	if err != nil {
		return "", "", err
	}
	if len(addresses) > 1 {
		return "", "", fmt.Errorf("operation %s owns multiple Elastic IPs", record.Operation)
	}
	if len(addresses) == 0 {
		if record.EipAllocationID != nil && record.PublicIP != nil {
			record.EipAllocationPending = false
			if err := record.Save(root); err != nil {
				return "", "", err
			}
			return *record.EipAllocationID, *record.PublicIP, nil
		}
		return "", "", ErrEc2ProvisionUncertainEmpty
	}
	id, err := RequiredString(ValueMember(addresses[0], "AllocationId"), "AWS returned no Elastic IP allocation ID")
	if err != nil {
		return "", "", err
	}
	if record.EipAllocationID != nil && *record.EipAllocationID != id {
		return "", "", errors.New("Elastic IP allocation does not match saved ID")
	}
	ip, err := RequiredString(ValueMember(addresses[0], "PublicIp"), "AWS returned no Elastic IP address")
	if err != nil {
		return "", "", err
	}
	record.EipAllocationID = &id
	record.PublicIP = &ip
	record.EipAllocationPending = false
	if err := record.Save(root); err != nil {
		return "", "", err
	}
	return id, ip, nil
}
func ec2ProvisionAddress(cloud *Ec2Cloud, record *Ec2Record, root string) (string, string, error) {
	id, ip, err := ec2ReconcileProvisionAddress(cloud, record, root)
	if err == nil {
		return id, ip, nil
	}
	if !errors.Is(err, ErrEc2ProvisionUncertainEmpty) || record.EipAllocationPending || record.EipAllocationID != nil {
		return "", "", err
	}
	record.EipAllocationPending = true
	if err := record.Save(root); err != nil {
		return "", "", err
	}
	answer, err := cloud.Ec2("allocate-address", Ec2Object("Domain", "vpc", "TagSpecifications", []any{Ec2Tags(record, "elastic-ip")}))
	if err != nil {
		return "", "", err
	}
	id, err = RequiredString(ValueMember(answer, "AllocationId"), "AWS returned no Elastic IP allocation ID")
	if err != nil {
		return "", "", err
	}
	ip, err = RequiredString(ValueMember(answer, "PublicIp"), "AWS returned no Elastic IP address")
	if err != nil {
		return "", "", err
	}
	record.EipAllocationID = &id
	record.PublicIP = &ip
	record.EipAllocationPending = false
	if err := record.Save(root); err != nil {
		return "", "", err
	}
	return id, ip, nil
}

// Ec2ProvisionLookups caches immutable lookups for one interactive create.
// Replacement attempts omit this cache so each attempt verifies credentials.
type Ec2ProvisionLookups struct {
	values map[string]any
	cidr   *string
}

func (l *Ec2ProvisionLookups) call(cloud *Ec2Cloud, service, operation string, input any) (any, error) {
	if l == nil {
		return cloud.Call(service, []string{operation}, input)
	}
	body, err := jsonvalue.Marshal(input)
	if err != nil {
		return nil, err
	}
	region := ""
	if cloud.Region != nil {
		region = *cloud.Region
	}
	key := region + "\x00" + service + "\x00" + operation + "\x00" + string(body)
	if value, ok := l.values[key]; ok {
		return value, nil
	}
	value, err := cloud.Call(service, []string{operation}, input)
	if err != nil {
		return nil, err
	}
	if l.values == nil {
		l.values = map[string]any{}
	}
	l.values[key] = value
	return value, nil
}

// Ec2Create owns the target lock for a single placement.
func Ec2Create(ctx context.Context, root string, cloud *Ec2Cloud, executor core.CommandExecutor, opts Ec2ProvisionPlacementOptions) (Ec2Record, error) {
	lock, err := Ec2LockTargetContext(ctx, root, opts.TargetName)
	if err != nil {
		return Ec2Record{}, err
	}
	defer lock.Drop()
	var remoteEnabled bool
	if opts.MbxRemoteEnabled == nil {
		opts.MbxRemoteEnabled = &remoteEnabled
	}
	record, err := Ec2ProvisionPlacementLocked(ctx, root, cloud, executor, opts)
	if err != nil {
		return record, err
	}
	if record.PublicIP == nil || record.Platform == nil {
		return record, errors.New("ready EC2 host is missing its address or platform")
	}
	var ssh core.SshConnection
	if opts.LaunchSpec.Runtime == Ec2Runtime("nitro") {
		ssh, err = Ec2ConnectionForUser(&record, root, *record.PublicIP, "ec2-user")
	} else {
		ssh, err = Ec2Connection(&record, root, *record.PublicIP)
	}
	if err != nil {
		return record, err
	}
	var cache *core.TargetBuildCache
	if opts.LaunchSpec.Runtime == Ec2Runtime("podman") {
		directory := ec2EBSCacheDirectory
		if record.LocalNVMe {
			directory = ec2NVMeCacheDirectory
		}
		cache = &core.TargetBuildCache{Directory: &directory}
	} else if *opts.MbxRemoteEnabled {
		cache = &core.TargetBuildCache{Remote: opts.MbxRemote, RemoteRegion: opts.MbxRemoteRegion}
	}
	machine := core.MachineSsh{SSH: ssh, WorkspacePrefix: core.DefaultWorkspacePrefix, TargetBuildCache: cache}
	configPath := opts.ConfigPath
	if configPath == "" {
		configPath = core.ConfigPath()
	}
	if err := Ec2RegisterHostLocked(ctx, configPath, record.Target, machine, opts.LaunchSpec.Runtime, opts.LaunchSpec.CPUs, opts.LaunchSpec.MemoryGiB, *record.Platform); err != nil {
		return record, err
	}
	return record, nil
}
