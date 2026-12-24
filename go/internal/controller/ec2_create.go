package controller

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
	records, failures, err := Ec2RecordsTolerant(root)
	if err != nil {
		return err
	}
	for _, failure := range failures {
		slog.Warn("could not scan EC2 record", "operation", failure.Operation, "path", failure.Path, "error", failure.Err)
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
		clients, err := cloud.clients(ctx)
		if err != nil {
			return nil, err
		}
		out, err := clients.ec2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{*spec.Subnet}})
		if err != nil {
			return nil, err
		}
		if len(out.Subnets) != 1 {
			return nil, fmt.Errorf("AWS returned no unique subnet %s", *spec.Subnet)
		}
		if out.Subnets[0].AvailabilityZone == nil {
			return nil, errors.New("subnet has no availability zone")
		}
		zones = []string{*out.Subnets[0].AvailabilityZone}
	} else if len(zones) == 0 {
		var err error
		zones, err = cloud.AvailabilityZones()
		if err != nil {
			return nil, err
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

// ec2PrepareMbxInstanceProfile prepares the shared cache role and profile.
func ec2PrepareMbxInstanceProfile(cloud *Ec2Cloud, identity *sts.GetCallerIdentityOutput, remote string) (string, error) {
	clients, err := cloud.clients(cloud.ctx)
	if err != nil {
		return "", err
	}
	bucket, prefix, err := core.MbxS3Location(remote)
	if err != nil {
		return "", err
	}
	rest, ok := strings.CutPrefix(aws.ToString(identity.Arn), "arn:")
	partition, _, hasPartition := strings.Cut(rest, ":")
	if !ok || !hasPartition {
		return "", l10n.Errorf("AWS identity has no ARN partition")
	}
	digestBytes := sha256.Sum256([]byte(bucket + "/" + prefix))
	digest := core.LowerHex(digestBytes[:])
	name := "mjolnir-nitro-mbx-" + digest[:8]
	description := "Mjolnir Nitro build cache scope " + digest
	trust, err := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect": "Allow", "Principal": map[string]string{"Service": "ec2.amazonaws.com"}, "Action": "sts:AssumeRole",
		}},
	})
	if err != nil {
		return "", err
	}
	role, err := clients.iam.GetRole(cloud.ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	created := false
	if awsOperationCode(err, iam.ServiceID, "GetRole", "NoSuchEntity") {
		_, err = clients.iam.CreateRole(cloud.ctx, &iam.CreateRoleInput{RoleName: aws.String(name), Description: aws.String(description), AssumeRolePolicyDocument: aws.String(string(trust))})
		if awsOperationCode(err, iam.ServiceID, "CreateRole", "EntityAlreadyExists") {
			role, err = clients.iam.GetRole(cloud.ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
		} else {
			created = err == nil
		}
	}
	if err != nil {
		return "", err
	}
	if !created && (role.Role == nil || aws.ToString(role.Role.Description) != description) {
		return "", l10n.Errorf("IAM role %s already exists for a different purpose", name)
	}
	bucketARN := "arn:" + partition + ":s3:::" + bucket
	objectPattern := "*"
	if prefix != "" {
		objectPattern = prefix + "/*"
	}
	policy, err := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]string{"Effect": "Allow", "Action": "s3:GetObject", "Resource": bucketARN + "/" + objectPattern},
			map[string]string{"Effect": "Allow", "Action": "s3:ListBucket", "Resource": bucketARN},
		},
	})
	if err != nil {
		return "", err
	}
	if _, err := clients.iam.PutRolePolicy(cloud.ctx, &iam.PutRolePolicyInput{RoleName: aws.String(name), PolicyName: aws.String("mjolnir-nitro-mbx-read"), PolicyDocument: aws.String(string(policy))}); err != nil {
		return "", err
	}
	lookup := &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(name)}
	profile, err := clients.iam.GetInstanceProfile(cloud.ctx, lookup)
	if awsOperationCode(err, iam.ServiceID, "GetInstanceProfile", "NoSuchEntity") {
		made, createErr := clients.iam.CreateInstanceProfile(cloud.ctx, &iam.CreateInstanceProfileInput{InstanceProfileName: aws.String(name)})
		if awsOperationCode(createErr, iam.ServiceID, "CreateInstanceProfile", "EntityAlreadyExists") {
			profile, err = clients.iam.GetInstanceProfile(cloud.ctx, lookup)
		} else {
			err = createErr
			if err == nil {
				profile = &iam.GetInstanceProfileOutput{InstanceProfile: made.InstanceProfile}
			}
		}
	}
	if err != nil {
		return "", err
	}
	if profile.InstanceProfile != nil && len(profile.InstanceProfile.Roles) == 0 {
		_, err = clients.iam.AddRoleToInstanceProfile(cloud.ctx, &iam.AddRoleToInstanceProfileInput{InstanceProfileName: aws.String(name), RoleName: aws.String(name)})
		if awsOperationCode(err, iam.ServiceID, "AddRoleToInstanceProfile", "LimitExceeded") {
			observed, lookupErr := clients.iam.GetInstanceProfile(cloud.ctx, lookup)
			if lookupErr != nil {
				return "", lookupErr
			}
			if ec2ProfileHasRole(observed.InstanceProfile, name) {
				err = nil
			}
		}
		if err != nil {
			return "", err
		}
	} else if !ec2ProfileHasRole(profile.InstanceProfile, name) {
		return "", l10n.Errorf("IAM instance profile %s has an unexpected role", name)
	}
	return name, nil
}

func ec2ProfileHasRole(profile *iamtypes.InstanceProfile, name string) bool {
	return profile != nil && len(profile.Roles) == 1 && aws.ToString(profile.Roles[0].RoleName) == name
}

func ec2LaunchInstance(ctx context.Context, cloud *Ec2Cloud, request *ec2.RunInstancesInput, profile *string, progress func(string)) (*ec2.RunInstancesOutput, bool, error) {
	clients, err := cloud.clients(ctx)
	if err != nil {
		return nil, false, err
	}
	if profile == nil {
		launched, err := clients.ec2.RunInstances(ctx, request)
		return launched, false, err
	}
	requestCopy := *request
	request = &requestCopy
	request.IamInstanceProfile = &types.IamInstanceProfileSpecification{Name: profile}
	backoff := 250 * time.Millisecond
	for {
		launched, err := clients.ec2.RunInstances(ctx, request)
		if err == nil {
			return launched, true, nil
		}
		operation, failure := ec2Refusal(err)
		switch {
		case operation == "RunInstances" && awsPermissionDenied(failure):
			request.IamInstanceProfile = nil
			instance, retryErr := clients.ec2.RunInstances(ctx, request)
			if retryErr != nil {
				return nil, false, l10n.Errorf("launch with IAM instance profile %s was denied: %s: %w", *profile, err, retryErr)
			}
			ec2Progress(progress, l10n.F("Remote cache is off for this host. AWS denied launch with IAM instance profile %s. Grant iam:PassRole on the role %s to the EC2 provisioning identity: %s", *profile, *profile, err))
			return instance, false, nil
		case operation == "RunInstances" && failure != nil && failure.ErrorCode() == "InvalidParameterValue" && strings.Contains(failure.ErrorMessage(), "Invalid IAM Instance Profile"):
			for {
				ec2Progress(progress, l10n.F("EC2 is waiting for IAM instance profile %s to propagate. Retrying in %s.", *profile, ec2DurationDebug(backoff)))
				timer := time.NewTimer(backoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, false, ctx.Err()
				case <-timer.C:
				}
				backoff = min(backoff*2, 20*time.Second)
				observed, err := clients.iam.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: profile})
				if err == nil {
					if ec2ProfileHasRole(observed.InstanceProfile, *profile) {
						break
					}
					if observed.InstanceProfile != nil && len(observed.InstanceProfile.Roles) == 0 {
						continue
					}
					return nil, false, l10n.Errorf("IAM instance profile %s has an unexpected role", *profile)
				}
				if awsOperationCode(err, iam.ServiceID, "GetInstanceProfile", "NoSuchEntity") {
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

func ec2OperationKeyPairs(ctx context.Context, client *ec2.Client, operation string) ([]types.KeyPairInfo, error) {
	out, err := client.DescribeKeyPairs(ctx, &ec2.DescribeKeyPairsInput{Filters: Ec2ManagedFilters(&operation)})
	if err != nil {
		return nil, err
	}
	if out.KeyPairs == nil {
		return nil, errors.New("EC2 response omitted key pair inventory")
	}
	return out.KeyPairs, nil
}

func ec2ProvisionBody(ctx context.Context, args *ec2ProvisionArgs, placement ec2ProvisionPlacement, cloud *Ec2Cloud, executor core.CommandExecutor, record *Ec2Record, root string, identity *sts.GetCallerIdentityOutput, lookups *Ec2ProvisionLookups) (Ec2Record, error) {
	if lookups == nil {
		lookups = &Ec2ProvisionLookups{}
	}
	clients, err := cloud.clients(ctx)
	if err != nil {
		return Ec2Record{}, err
	}
	if record.InstanceID == nil {
		paginator := ec2.NewDescribeInstanceTypeOfferingsPaginator(clients.ec2, &ec2.DescribeInstanceTypeOfferingsInput{
			LocationType: types.LocationTypeAvailabilityZone,
			Filters: []types.Filter{
				{Name: aws.String("instance-type"), Values: []string{placement.instanceType}},
				{Name: aws.String("location"), Values: []string{placement.zone}},
			},
		})
		offered := false
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return Ec2Record{}, err
			}
			if len(page.InstanceTypeOfferings) != 0 {
				offered = true
				break
			}
		}
		if !offered {
			return Ec2Record{}, Ec2PlacementUnavailable(l10n.F("%s is not offered in %s", placement.instanceType, placement.zone))
		}
	}
	info, err := ec2CachedLookup(&lookups.instanceTypes, cloud, placement.instanceType, func() (*ec2.DescribeInstanceTypesOutput, error) {
		return clients.ec2.DescribeInstanceTypes(ctx, &ec2.DescribeInstanceTypesInput{InstanceTypes: []types.InstanceType{types.InstanceType(placement.instanceType)}})
	})
	if err != nil {
		return Ec2Record{}, err
	}
	if len(info.InstanceTypes) == 0 {
		return Ec2Record{}, l10n.Errorf("AWS returned no instance type")
	}
	instanceType := info.InstanceTypes[0]
	if args.runtime == Ec2Runtime("nitro") && string(instanceType.NitroEnclavesSupport) != "supported" {
		return Ec2Record{}, Ec2PlacementUnavailable(l10n.F("%s does not support Nitro Enclaves", placement.instanceType))
	}
	if instanceType.ProcessorInfo == nil || instanceType.ProcessorInfo.SupportedArchitectures == nil {
		return Ec2Record{}, errors.New("instance type has no CPU architecture")
	}
	architecture := instanceType.ProcessorInfo.SupportedArchitectures
	var amiArchitecture, platform string
	switch {
	case slices.Contains(architecture, types.ArchitectureTypeX8664):
		amiArchitecture, platform = "amd64", "linux/amd64"
	case slices.Contains(architecture, types.ArchitectureTypeArm64):
		amiArchitecture, platform = "arm64", "linux/arm64"
	default:
		return Ec2Record{}, l10n.Errorf("instance type does not support Ubuntu amd64 or arm64")
	}
	storage := instanceType.InstanceStorageInfo
	localNVMe := args.runtime == Ec2Runtime("podman") && storage != nil && storage.TotalSizeInGB != nil && *storage.TotalSizeInGB > 0 && storage.NvmeSupport != "" && string(storage.NvmeSupport) != "unsupported"
	if args.zfsCache && !localNVMe {
		return Ec2Record{}, Ec2PlacementUnavailable(l10n.F("%s has no local NVMe instance storage for --zfs-cache", placement.instanceType))
	}
	id := ""
	remoteEnabled := false
	if record.InstanceID != nil {
		id = *record.InstanceID
	} else {
		subnetInput := &ec2.DescribeSubnetsInput{}
		if args.subnet != nil {
			subnetInput.SubnetIds = []string{*args.subnet}
		} else {
			subnetInput.Filters = []types.Filter{{Name: aws.String("availability-zone"), Values: []string{placement.zone}}, {Name: aws.String("default-for-az"), Values: []string{"true"}}}
		}
		var subnets []types.Subnet
		paginator := ec2.NewDescribeSubnetsPaginator(clients.ec2, subnetInput)
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return Ec2Record{}, err
			}
			subnets = append(subnets, page.Subnets...)
		}
		if len(subnets) == 0 && args.subnet == nil {
			return Ec2Record{}, Ec2PlacementUnavailable(l10n.F("%s has no default subnet; trying the next placement", placement.zone))
		}
		if len(subnets) != 1 {
			return Ec2Record{}, l10n.Errorf("no unique default subnet in %s; pass --subnet", placement.zone)
		}
		if aws.ToString(subnets[0].AvailabilityZone) != placement.zone {
			return Ec2Record{}, l10n.Errorf("--subnet is outside --zone")
		}
		if subnets[0].SubnetId == nil {
			return Ec2Record{}, errors.New("subnet has no ID")
		}
		subnetID := *subnets[0].SubnetId
		if subnets[0].VpcId == nil {
			return Ec2Record{}, errors.New("subnet has no VPC")
		}
		vpc := *subnets[0].VpcId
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
		parameter, err := ec2CachedLookup(&lookups.parameters, cloud, parameterName, func() (*ssm.GetParameterOutput, error) {
			return clients.ssm.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(parameterName)})
		})
		if err != nil {
			return Ec2Record{}, err
		}
		if parameter.Parameter == nil || parameter.Parameter.Value == nil {
			return Ec2Record{}, errors.New("Ubuntu SSM parameter has no image ID")
		}
		ami := *parameter.Parameter.Value
		rootDevice := "/dev/xvda"
		if args.runtime == Ec2Runtime("podman") {
			image, err := ec2CachedLookup(&lookups.images, cloud, ami, func() (*ec2.DescribeImagesOutput, error) {
				return clients.ec2.DescribeImages(ctx, &ec2.DescribeImagesInput{ImageIds: []string{ami}, Owners: []string{"099720109477"}})
			})
			if err != nil {
				return Ec2Record{}, err
			}
			if len(image.Images) == 0 {
				return Ec2Record{}, l10n.Errorf("image is not published by Canonical")
			}
			if image.Images[0].RootDeviceName == nil {
				return Ec2Record{}, errors.New("Ubuntu image has no root device")
			}
			rootDevice = *image.Images[0].RootDeviceName
		}
		var cidr string
		switch {
		case lookups.cidr != nil:
			cidr = *lookups.cidr
		case args.sshCIDR != nil:
			cidr = *args.sshCIDR
		default:
			cidr, err = ec2DiscoverControllerCIDR(ctx)
			if err != nil {
				return Ec2Record{}, err
			}
		}
		lookups.cidr = &cidr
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
		keys, err := ec2OperationKeyPairs(ctx, clients.ec2, record.Operation)
		if err != nil {
			return Ec2Record{}, err
		}
		if len(keys) > 1 {
			return Ec2Record{}, fmt.Errorf("operation %s has multiple key pairs", record.Operation)
		}
		if len(keys) == 0 {
			if _, err := clients.ec2.ImportKeyPair(ctx, &ec2.ImportKeyPairInput{
				KeyName: aws.String(keyName), PublicKeyMaterial: publicKey,
				TagSpecifications: []types.TagSpecification{Ec2Tags(record, types.ResourceTypeKeyPair)},
			}); err != nil {
				return Ec2Record{}, err
			}
		}
		groups, err := cloud.SecurityGroups(&ec2.DescribeSecurityGroupsInput{Filters: Ec2ManagedFilters(&record.Operation)})
		if err != nil {
			return Ec2Record{}, err
		}
		if len(groups) > 1 {
			return Ec2Record{}, fmt.Errorf("operation %s has multiple security groups", record.Operation)
		}
		var groupID *string
		if len(groups) == 1 {
			groupID = groups[0].GroupId
		} else {
			hostKind := "Podman"
			if args.runtime == Ec2Runtime("nitro") {
				hostKind = "Nitro"
			}
			group, err := clients.ec2.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
				GroupName: aws.String(keyName), Description: aws.String(fmt.Sprintf("Mjolnir %s host %s", hostKind, record.Target)),
				VpcId: aws.String(vpc), TagSpecifications: []types.TagSpecification{Ec2Tags(record, types.ResourceTypeSecurityGroup)},
			})
			if err != nil {
				return Ec2Record{}, err
			}
			groupID = group.GroupId
		}
		if groupID == nil {
			return Ec2Record{}, errors.New("AWS returned no security group ID")
		}
		_, err = clients.ec2.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{
			GroupId: groupID, IpPermissions: []types.IpPermission{{
				IpProtocol: aws.String("tcp"), FromPort: aws.Int32(22), ToPort: aws.Int32(22),
				IpRanges: []types.IpRange{{CidrIp: aws.String(cidr)}},
			}},
		})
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
		// EC2's SDK represents these API values as signed 32-bit integers.
		if *args.diskGiB > math.MaxInt32 || args.diskMbps != nil && *args.diskMbps > math.MaxInt32 || args.diskIops != nil && *args.diskIops > math.MaxInt32 {
			return Ec2Record{}, errors.New("EC2 volume settings exceed AWS integer range")
		}
		dataEBS := &types.EbsBlockDevice{VolumeSize: aws.Int32(int32(*args.diskGiB)), VolumeType: types.VolumeTypeGp3, Encrypted: aws.Bool(true), DeleteOnTermination: aws.Bool(true)}
		if args.diskMbps != nil {
			dataEBS.Throughput = aws.Int32(int32(*args.diskMbps))
		}
		if args.diskIops != nil {
			dataEBS.Iops = aws.Int32(int32(*args.diskIops))
		}
		var blockDevices []types.BlockDeviceMapping
		switch args.runtime {
		case Ec2Runtime("podman"):
			blockDevices = []types.BlockDeviceMapping{
				{DeviceName: aws.String(rootDevice), Ebs: &types.EbsBlockDevice{
					VolumeSize: aws.Int32(ec2PodmanOSDiskGiB), VolumeType: types.VolumeTypeGp3,
					Encrypted: aws.Bool(true), DeleteOnTermination: aws.Bool(true),
				}},
				{DeviceName: aws.String(ec2PodmanDataDevice), Ebs: dataEBS},
			}
		case Ec2Runtime("nitro"):
			blockDevices = []types.BlockDeviceMapping{{DeviceName: aws.String(rootDevice), Ebs: dataEBS}}
		}
		metadataOptions := &types.InstanceMetadataOptionsRequest{HttpTokens: types.HttpTokensStateRequired, HttpEndpoint: types.InstanceMetadataEndpointStateEnabled}
		tagSpecifications := []types.TagSpecification{Ec2Tags(record, types.ResourceTypeInstance), Ec2Tags(record, types.ResourceTypeVolume)}
		if args.spot {
			tagSpecifications = append(tagSpecifications, Ec2Tags(record, types.ResourceTypeSpotInstancesRequest))
		}
		if args.runtime == Ec2Runtime("nitro") {
			metadataOptions.HttpPutResponseHopLimit = aws.Int32(1)
		}
		launchRequest := &ec2.RunInstancesInput{
			ImageId: aws.String(ami), InstanceType: types.InstanceType(placement.instanceType),
			MinCount: aws.Int32(1), MaxCount: aws.Int32(1), KeyName: aws.String(keyName),
			ClientToken: aws.String(record.Operation), Placement: &types.Placement{AvailabilityZone: aws.String(placement.zone)},
			NetworkInterfaces: []types.InstanceNetworkInterfaceSpecification{{
				DeviceIndex: aws.Int32(0), SubnetId: aws.String(subnetID), Groups: []string{*groupID},
				AssociatePublicIpAddress: aws.Bool(true), DeleteOnTermination: aws.Bool(true),
			}},
			BlockDeviceMappings: blockDevices, MetadataOptions: metadataOptions,
			UserData: aws.String(base64.StdEncoding.EncodeToString([]byte(bootstrapScript))), TagSpecifications: tagSpecifications,
		}
		if args.spot {
			launchRequest.InstanceMarketOptions = &types.InstanceMarketOptionsRequest{
				MarketType: types.MarketTypeSpot,
				SpotOptions: &types.SpotMarketOptions{
					SpotInstanceType:             types.SpotInstanceTypeOneTime,
					InstanceInterruptionBehavior: types.InstanceInterruptionBehaviorTerminate, MaxPrice: args.spotMaxPrice,
				},
			}
		}
		if args.runtime == Ec2Runtime("nitro") {
			launchRequest.EnclaveOptions = &types.EnclaveOptionsRequest{Enabled: aws.Bool(true)}
		}
		var profile *string
		if args.mbxRemote != nil {
			name, err := ec2PrepareMbxInstanceProfile(cloud, identity, *args.mbxRemote)
			action, failure := awsServiceFailure(err, iam.ServiceID)
			switch {
			case err == nil:
				profile = &name
			case awsPermissionDenied(failure):
				ec2Progress(args.progress, l10n.F("Remote cache is off for this host. AWS denied IAM profile setup (%s). Grant iam:%s to the EC2 provisioning identity.", err, action))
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
		if len(launched.Instances) == 0 || launched.Instances[0].InstanceId == nil {
			return Ec2Record{}, errors.New("AWS launch response has no instance ID")
		}
		launchedInstance := launched.Instances[0]
		id = *launchedInstance.InstanceId
		record.InstanceID = &id
		if record.LaunchSpec != nil {
			record.LaunchSpec.CreatedZone = placement.zone
		}
		// The launch is acknowledged by this build: until termination is confirmed,
		// an empty inventory can be its post-launch consistency window.
		record.LaunchAcknowledged = true
		if args.spot {
			record.SpotRequestID = nil
			record.SpotRequestID = launchedInstance.SpotInstanceRequestId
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
	if waitErr := cloud.WaitRunning([]string{id}); waitErr != nil {
		if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, core.ErrOperationCancelled) || ctx.Err() != nil {
			return Ec2Record{}, waitErr
		}
		if _, authErr := IsEc2AuthError(waitErr); authErr {
			return Ec2Record{}, waitErr
		}
		probe, probeErr := cloud.DescribeInstances(&ec2.DescribeInstancesInput{InstanceIds: []string{id}})
		if probeErr == nil && len(probe) == 1 && aws.ToString(probe[0].InstanceId) == id && probe[0].State != nil && (probe[0].State.Name == types.InstanceStateNameTerminated || probe[0].State.Name == types.InstanceStateNameShuttingDown) {
			return Ec2Record{}, ec2PostLaunchFailure(waitErr)
		}
		return Ec2Record{}, waitErr
	}
	live, err := cloud.DescribeInstances(&ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	if err != nil {
		return Ec2Record{}, err
	}
	if len(live) == 0 || live[0].PublicIpAddress == nil {
		return Ec2Record{}, errors.New("instance has no public IPv4; use a public subnet")
	}
	host := *live[0].PublicIpAddress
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
	allocation, address, err := Ec2AllocateAddressLocked(cloud, record, root)
	if err != nil {
		return Ec2Record{}, err
	}
	host = address
	if _, err := clients.ec2.AssociateAddress(ctx, &ec2.AssociateAddressInput{InstanceId: aws.String(id), AllocationId: aws.String(allocation)}); err != nil {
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

var ErrEc2ProvisionEipDeferred = errors.New("EC2 elastic IP allocation deferred until old host EIP is released")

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
	DeferEipOnLimit                                  bool
	KeepS3                                           *bool
	KeepBucket                                       *string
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
	if opts.Lookups == nil {
		opts.Lookups = &Ec2ProvisionLookups{}
	}
	clients, err := cloud.clients(ctx)
	if err != nil {
		return *record, err
	}
	identity, err := ec2CachedLookup(&opts.Lookups.identities, cloud, "identity", func() (*sts.GetCallerIdentityOutput, error) {
		return clients.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	})
	if err != nil {
		return *record, err
	}
	if identity.Account == nil {
		return *record, errors.New("AWS identity has no account ID")
	}
	account := *identity.Account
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
	var matched *types.Instance
	for _, instance := range instances {
		operation, _ := Ec2Tag(instance.Tags, "mj:operation")
		target, _ := Ec2Tag(instance.Tags, "mj:target")
		terminated := instance.State != nil && instance.State.Name == types.InstanceStateNameTerminated
		if target == opts.TargetName && operation != opts.OperationID && !slices.Contains(opts.ExcludeOperations, operation) && !terminated {
			return *record, fmt.Errorf("managed EC2 host %s already exists in %s", opts.TargetName, opts.Region)
		}
		if operation == opts.OperationID && !terminated {
			if matched != nil {
				return *record, errors.New("multiple instances match EC2 operation")
			}
			copy := instance
			matched = &copy
		}
	}
	if record.InstanceID == nil && matched == nil {
		listed, err := cloud.DescribeInstances(&ec2.DescribeInstancesInput{Filters: []types.Filter{{Name: aws.String("client-token"), Values: []string{opts.OperationID}}}})
		if err != nil {
			return *record, err
		}
		for _, instance := range listed {
			if aws.ToString(instance.ClientToken) == opts.OperationID && (instance.State == nil || instance.State.Name != types.InstanceStateNameTerminated) {
				if matched != nil {
					return *record, errors.New("multiple instances match EC2 client token")
				}
				copy := instance
				matched = &copy
			}
		}
	}
	if record.InstanceID == nil && opts.Spot {
		requests, err := cloud.SpotRequests(&ec2.DescribeSpotInstanceRequestsInput{Filters: Ec2ManagedFilters(&opts.OperationID)})
		if err != nil {
			return *record, err
		}
		if len(requests) > 1 {
			return *record, errors.New("multiple Spot requests match EC2 operation")
		}
		if len(requests) == 1 {
			record.SpotRequestID = requests[0].SpotInstanceRequestId
			if aws.ToString(requests[0].InstanceId) != "" {
				record.InstanceID = requests[0].InstanceId
			}
			if record.InstanceID == nil && matched == nil {
				return *record, ErrEc2ProvisionUncertainEmpty
			}
		}
	}
	if matched != nil && record.InstanceID == nil {
		if matched.InstanceId == nil {
			return *record, errors.New("instance has no ID")
		}
		record.InstanceID = matched.InstanceId
		record.SpotRequestID = matched.SpotInstanceRequestId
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
	_, _, addressErr := ec2ReconcileAddressLocked(cloud, record, root, true)
	if addressErr != nil && (!errors.Is(addressErr, ErrEc2ProvisionUncertainEmpty) || record.EipAllocationPending || record.EipAllocationID != nil) {
		return *record, addressErr
	}
	if record.HostReady {
		return *record, nil
	}
	spec := opts.LaunchSpec
	args := ec2ProvisionArgs{runtime: spec.Runtime, cpus: &spec.CPUs, memoryGiB: &spec.MemoryGiB, diskGiB: &spec.DiskGiB, mbxRemote: opts.MbxRemote, mbxRemoteRegion: opts.MbxRemoteRegion, subnet: spec.Subnet, sshCIDR: spec.SSHCIDR, spotMaxPrice: spec.SpotMaxPrice, diskMbps: spec.DiskMbps, diskIops: spec.DiskIops, zfsCache: spec.ZFSCache, spot: opts.Spot, mbxRemoteEnabled: opts.MbxRemoteEnabled, progress: opts.Progress}
	_, err = ec2ProvisionBody(ctx, &args, ec2ProvisionPlacement{instanceType: opts.InstanceType, zone: opts.Zone}, cloud, executor, record, root, identity, opts.Lookups)
	// AllocateAddress persists a cleared pending flag only on definitive rejection.
	if opts.DeferEipOnLimit && record.InstanceID != nil && record.EipAllocationID == nil && !record.EipAllocationPending && errors.Is(err, ErrEc2ProvisionPostLaunch) && isEc2AddressLimitExceeded(err) {
		return *record, ErrEc2ProvisionEipDeferred
	}
	if err != nil && record.InstanceID == nil && (IsEc2PlacementRefusal(err) || Ec2DefinitiveLaunchRejection(err)) {
		record.LaunchUncertain = false
		if saveErr := record.Save(root); saveErr != nil {
			return *record, saveErr
		}
	}
	return *record, err
}

// Ec2ProvisionLookups caches immutable lookups for one interactive create.
// Replacement attempts omit this cache so each attempt verifies credentials.
type Ec2ProvisionLookups struct {
	instanceTypes map[string]*ec2.DescribeInstanceTypesOutput
	parameters    map[string]*ssm.GetParameterOutput
	images        map[string]*ec2.DescribeImagesOutput
	identities    map[string]*sts.GetCallerIdentityOutput
	cidr          *string
}

func ec2CachedLookup[T any](cache *map[string]T, cloud *Ec2Cloud, key string, lookup func() (T, error)) (T, error) {
	key = aws.ToString(cloud.Region) + "\x00" + key
	if value, ok := (*cache)[key]; ok {
		return value, nil
	}
	value, err := lookup()
	if err != nil {
		return value, err
	}
	if *cache == nil {
		*cache = map[string]T{}
	}
	(*cache)[key] = value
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
	if err := Ec2RegisterHostLocked(ctx, configPath, record.Target, machine, opts.LaunchSpec.Runtime, opts.LaunchSpec.CPUs, opts.LaunchSpec.MemoryGiB, *record.Platform, opts.KeepS3, opts.KeepBucket); err != nil {
		return record, err
	}
	return record, nil
}
