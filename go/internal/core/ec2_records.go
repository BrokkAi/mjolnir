// Port of mj-core/src/ec2_records.rs.
//
// Reader for the local EC2 provisioning records that `mj ec2 create` writes
// to `<config_dir>/ec2/<operation>/resources.json`.
//
// These records are the only authority for which EC2 instance backs an SSH
// host: a direct Move never asks a remote host about itself (IMDS would be
// answered by whatever the host, or a container on it, chooses to say).

package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Ec2RecordsDir is the directory holding one `<operation>/resources.json`
// record per managed host.
func Ec2RecordsDir() string {
	return CurrentConfigLayout().EC2Dir()
}

// Ec2InstanceRef is the EC2 instance behind a target and where to reach the
// AWS API for it.
type Ec2InstanceRef struct {
	InstanceID string
	Region     string
	// Account is the AWS account the record names, nil for a locator that
	// names none.
	Account    *string
	AwsProfile *string
	Spot       bool
}

// ec2StoredState mirrors `mj ec2`'s record state; legacy records without one
// are active.
type ec2StoredState string

const (
	ec2StoredStatePreparing ec2StoredState = "preparing"
	ec2StoredStateActive    ec2StoredState = "active"
	ec2StoredStateCleanedUp ec2StoredState = "cleaned_up"
)

type ec2StoredRecord struct {
	operation          string
	region             string
	account            *string
	awsProfile         *string
	instanceID         *string
	state              ec2StoredState
	instanceTerminated bool
	spot               bool
}

// decodeEc2StoredRecord reads a record as serde does: operation and region
// are required strings, aws_profile and instance_id may be absent or null,
// state defaults to active, and other members are ignored.
func decodeEc2StoredRecord(data []byte) (ec2StoredRecord, bool) {
	// serde refuses a field given twice; a repeated unknown member is
	// ignored.
	members, err := serdeObjectMembers(data, []string{"operation", "region", "account", "aws_profile", "instance_id", "state", "instance_terminated", "spot"})
	if err != nil || members == nil {
		return ec2StoredRecord{}, false
	}
	required := func(name string) (string, bool) {
		raw, ok := members[name]
		if !ok || string(bytes.TrimSpace(raw)) == "null" {
			return "", false
		}
		var value string
		return value, json.Unmarshal(raw, &value) == nil
	}
	optional := func(name string) (*string, bool) {
		raw, ok := members[name]
		if !ok || string(bytes.TrimSpace(raw)) == "null" {
			return nil, true
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return nil, false
		}
		return &value, true
	}
	var record ec2StoredRecord
	var ok bool
	if record.operation, ok = required("operation"); !ok {
		return ec2StoredRecord{}, false
	}
	if record.region, ok = required("region"); !ok {
		return ec2StoredRecord{}, false
	}
	if record.account, ok = optional("account"); !ok {
		return ec2StoredRecord{}, false
	}
	if record.awsProfile, ok = optional("aws_profile"); !ok {
		return ec2StoredRecord{}, false
	}
	if record.instanceID, ok = optional("instance_id"); !ok {
		return ec2StoredRecord{}, false
	}
	if raw, present := members["instance_terminated"]; present {
		if string(bytes.TrimSpace(raw)) == "null" || json.Unmarshal(raw, &record.instanceTerminated) != nil {
			return ec2StoredRecord{}, false
		}
	}
	if raw, present := members["spot"]; present {
		if string(bytes.TrimSpace(raw)) == "null" || json.Unmarshal(raw, &record.spot) != nil {
			return ec2StoredRecord{}, false
		}
	}
	record.state = ec2StoredStateActive
	if _, present := members["state"]; present {
		state, ok := required("state")
		if !ok {
			return ec2StoredRecord{}, false
		}
		switch ec2StoredState(state) {
		case ec2StoredStatePreparing, ec2StoredStateActive, ec2StoredStateCleanedUp:
			record.state = ec2StoredState(state)
		default:
			return ec2StoredRecord{}, false
		}
	}
	return record, true
}

// LookupEc2HostForLocator is the EC2 instance behind locator, from the local
// records in Ec2RecordsDir.
func LookupEc2HostForLocator(locator *TargetsTargetLocator) (Ec2InstanceRef, bool) {
	ref, ok, _ := LookupEc2HostForLocatorChecked(locator)
	return ref, ok
}
func LookupEc2HostForLocatorIn(locator *TargetsTargetLocator, root string) (Ec2InstanceRef, bool) {
	ref, ok, _ := LookupEc2HostForLocatorCheckedIn(locator, root)
	return ref, ok
}
func LookupEc2HostForLocatorChecked(locator *TargetsTargetLocator) (Ec2InstanceRef, bool, error) {
	return LookupEc2HostForLocatorCheckedIn(locator, Ec2RecordsDir())
}
func LookupEc2HostForLocatorCheckedIn(locator *TargetsTargetLocator, root string) (Ec2InstanceRef, bool, error) {
	if locator == nil {
		return Ec2InstanceRef{}, false, nil
	}
	switch locator.Kind {
	case TargetsTargetLocatorAwsEc2:
		found := Ec2InstanceRef{InstanceID: locator.InstanceID, Region: locator.Region}
		if locator.Profile != "" {
			profile := locator.Profile
			found.AwsProfile = &profile
		}
		return found, true, nil
	case TargetsTargetLocatorSshPodman, TargetsTargetLocatorSshNitro, TargetsTargetLocatorSshBare, TargetsTargetLocatorSshHostBare:
		for _, identity := range SSHIdentityFiles(locator.SSH) {
			found, ok, err := LookupEc2HostForIdentityChecked(identity, root)
			if err != nil || ok {
				return found, ok, err
			}
		}
	default:
		// Other locators name no EC2 host.
	}
	return Ec2InstanceRef{}, false, nil
}

// SSHIdentityFiles is the identity files named by `-i <path>` or `-i<path>`
// in ssh's arguments.
func SSHIdentityFiles(ssh *SshTarget) []string {
	if ssh == nil {
		return nil
	}
	var files []string
	for index := 0; index < len(ssh.SSHArgs); index++ {
		arg := ssh.SSHArgs[index]
		if arg == "-i" {
			if index+1 < len(ssh.SSHArgs) {
				index++
				files = append(files, ssh.SSHArgs[index])
			}
		} else if path, ok := strings.CutPrefix(arg, "-i"); ok && path != "" {
			files = append(files, path)
		}
	}
	return files
}

func ec2ManagedFileOperation(path, recordsRoot, fileName string) ([]string, string, bool) {
	// Paths compare by components, as Rust's Path does: `.` is dropped and
	// `..` is kept, never resolved.
	components := statePathComponents(path)
	if len(components) < 3 || components[len(components)-1] != fileName {
		return nil, "", false
	}
	operation := components[len(components)-2]
	// Only a file directly inside the records root names a record; this also
	// rejects `..` components, which never compare equal to the root.
	if operation == ".." || operation == "/" ||
		!slices.Equal(components[:len(components)-2], statePathComponents(recordsRoot)) {
		return nil, "", false
	}
	return components, operation, true
}

func ec2IdentityOperation(identity, recordsRoot string) ([]string, string, bool) {
	return ec2ManagedFileOperation(identity, recordsRoot, "id_ed25519")
}

// Ec2IdentityOperation identifies the record named by an EC2 identity path.
func Ec2IdentityOperation(identity, recordsRoot string) (string, bool) {
	_, operation, ok := ec2IdentityOperation(identity, recordsRoot)
	return operation, ok
}

// Ec2OperationOfInRoot extracts the EC2 provisioning operation ID when ssh
// uses a managed EC2 identity file or UserKnownHostsFile under recordsRoot.
// It inspects path components only and performs no filesystem I/O.
func Ec2OperationOfInRoot(ssh SshConnection, recordsRoot string) (string, bool) {
	if ssh.IdentityFile != nil && *ssh.IdentityFile != "" {
		if op, ok := Ec2IdentityOperation(*ssh.IdentityFile, recordsRoot); ok {
			return op, true
		}
	}
	if kh := knownHostsFileFromSSHArgs(ssh.ExtraArgs); kh.Kind == KnownHostsFileNamed {
		if _, op, ok := ec2ManagedFileOperation(kh.Paths, recordsRoot, "known_hosts"); ok {
			return op, true
		}
		for _, field := range strings.Fields(kh.Paths) {
			if _, op, ok := ec2ManagedFileOperation(field, recordsRoot, "known_hosts"); ok {
				return op, true
			}
		}
	}
	return "", false
}

// Ec2OperationOf extracts the EC2 provisioning operation ID when ssh uses a
// managed EC2 identity file or UserKnownHostsFile under Ec2RecordsDir(). It
// inspects path components only and performs no filesystem I/O.
func Ec2OperationOf(ssh SshConnection) (string, bool) {
	return Ec2OperationOfInRoot(ssh, Ec2RecordsDir())
}

func IsEc2ManagedIdentityPath(identity, recordsRoot string) bool {
	_, _, ok := ec2IdentityOperation(identity, recordsRoot)
	return ok
}

// LookupEc2HostForIdentity resolves the original identity without refreshing SSH configuration.
func LookupEc2HostForIdentity(identity, root string) (Ec2InstanceRef, bool) {
	ref, ok, _ := LookupEc2HostForIdentityChecked(identity, root)
	return ref, ok
}
func LookupEc2HostForIdentityChecked(identity, root string) (Ec2InstanceRef, bool, error) {
	components, operation, ok := ec2IdentityOperation(identity, root)
	if !ok {
		return Ec2InstanceRef{}, false, nil
	}
	data, err := os.ReadFile(ec2ComponentsPath(components[:len(components)-1]) + string(filepath.Separator) + "resources.json")
	if err != nil {
		return Ec2InstanceRef{}, false, fmt.Errorf("read EC2 record %s: %w", operation, err)
	}
	record, ok := decodeEc2StoredRecord(data)
	if !ok || record.operation != operation || record.state != ec2StoredStateActive || record.instanceID == nil || *record.instanceID == "" {
		return Ec2InstanceRef{}, false, fmt.Errorf("invalid or inactive EC2 record %s", operation)
	}
	return Ec2InstanceRef{InstanceID: *record.instanceID, Region: record.region, Account: record.account, AwsProfile: record.awsProfile, Spot: record.spot}, true, nil
}

// ec2ComponentsPath is the path whose Path::components are components (the
// root as "/"), kept as written: `..` is not resolved.
func ec2ComponentsPath(components []string) string {
	if len(components) > 0 && components[0] == "/" {
		return "/" + strings.Join(components[1:], string(filepath.Separator))
	}
	return strings.Join(components, string(filepath.Separator))
}
