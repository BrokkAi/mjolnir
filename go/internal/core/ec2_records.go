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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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

func ec2IdentityOperation(identity, recordsRoot string) ([]string, string, bool) {
	// Paths compare by components, as Rust's Path does: `.` is dropped and
	// `..` is kept, never resolved.
	components := statePathComponents(identity)
	if len(components) < 3 || components[len(components)-1] != "id_ed25519" {
		return nil, "", false
	}
	operation := components[len(components)-2]
	// Only a key directly inside the records root names a record; this also
	// rejects `..` components, which never compare equal to the root.
	if operation == ".." || operation == "/" ||
		!slices.Equal(components[:len(components)-2], statePathComponents(recordsRoot)) {
		return nil, "", false
	}
	return components, operation, true
}

// Ec2IdentityOperation identifies the record named by an EC2 identity path.
func Ec2IdentityOperation(identity, recordsRoot string) (string, bool) {
	_, operation, ok := ec2IdentityOperation(identity, recordsRoot)
	return operation, ok
}

// ValidEc2OperationID is whether op can name a provisioning record: 32 hex
// digits, as every create generates.
func ValidEc2OperationID(op string) bool {
	return len(op) == 32 && isSSHASCIIHex(op)
}

// Ec2RecordOperation is the operation of a managed key that a provisioning
// record can exist for, or empty. Ec2IdentityOperation names the placement a
// key identifies, whatever its directory is called; replacement acts only on
// operations that can have a record, so every replacement input converts a
// key here.
func Ec2RecordOperation(identity, recordsRoot string) string {
	if op, ok := Ec2IdentityOperation(identity, recordsRoot); ok && ValidEc2OperationID(op) {
		return op
	}
	return ""
}

// Ec2OperationOf extracts the EC2 provisioning operation ID when ssh uses a
// managed EC2 identity file under Ec2RecordsDir(). The managed key path is the
// sole definition of EC2 operation identity across the resolver, admission,
// destroy, swap, and replacement; replacing the key file in place preserves it,
// while pointing identity_file elsewhere treats the machine as plain SSH. It
// inspects path components only and performs no filesystem I/O.
func Ec2OperationOf(ssh SshConnection) (string, bool) {
	if ssh.IdentityFile == nil || *ssh.IdentityFile == "" {
		return "", false
	}
	return Ec2IdentityOperation(*ssh.IdentityFile, Ec2RecordsDir())
}

// Ec2ManagedBinding is the configured host of a managed EC2 lineage: the
// enabled Podman template of that name and the machine it resolves to, which
// both use the managed key of Operation.
type Ec2ManagedBinding struct {
	MachineID MachineID
	Machine   MachineSsh
	Template  TargetTemplateSshPodman
	Operation string
}

// Ec2ManagedBinding resolves the host a lineage is configured on. The
// lineage names the template; the machine is whichever one the template
// reaches, so a renamed machine is followed. It reports false when the
// template is missing, disabled or not an SSH Podman template, when no SSH
// machine holds its connection, or when the machine and the template do not
// share one managed key under recordsRoot. It performs no I/O.
func (c Config) Ec2ManagedBinding(lineage, recordsRoot string) (Ec2ManagedBinding, bool) {
	template, ok := c.Targets[lineage].(TargetTemplateSshPodman)
	if _, disabled := c.DisabledTargets[lineage]; !ok || disabled {
		return Ec2ManagedBinding{}, false
	}
	machineID, ok := c.TemplateMachineID(lineage)
	if !ok {
		return Ec2ManagedBinding{}, false
	}
	machine, ok := c.Machines[machineID].(MachineSsh)
	if !ok || machine.SSH.IdentityFile == nil || template.SSH.IdentityFile == nil || !HostPathEqual(*machine.SSH.IdentityFile, *template.SSH.IdentityFile) {
		return Ec2ManagedBinding{}, false
	}
	operation := Ec2RecordOperation(*machine.SSH.IdentityFile, recordsRoot)
	if operation == "" {
		return Ec2ManagedBinding{}, false
	}
	return Ec2ManagedBinding{MachineID: machineID, Machine: machine, Template: template, Operation: operation}, true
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

// ErrEc2RecordInactive marks an EC2 record that was read and names no active
// instance: it is still being prepared or was cleaned up.
var ErrEc2RecordInactive = errors.New("EC2 record is not active")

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
	if !ok || record.operation != operation {
		return Ec2InstanceRef{}, false, fmt.Errorf("invalid EC2 record %s", operation)
	}
	if record.state != ec2StoredStateActive {
		return Ec2InstanceRef{}, false, fmt.Errorf("EC2 record %s: %w", operation, ErrEc2RecordInactive)
	}
	if record.instanceID == nil || *record.instanceID == "" {
		return Ec2InstanceRef{}, false, fmt.Errorf("invalid EC2 record %s", operation)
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

func Ec2RuntimeOperation(runtime *TargetRuntimeSettings) string {
	if runtime != nil {
		if ssh, ok := runtime.Connection.(TargetConnectionSsh); ok {
			op, _ := Ec2OperationOf(ssh.SSH)
			return op
		}
	}
	return ""
}

func (c *Config) Ec2TargetOperation(targetTemplateID string) string {
	if t := c.Targets[targetTemplateID]; t != nil {
		if ssh := t.SSHConnection(); ssh != nil {
			op, _ := Ec2OperationOf(*ssh)
			return op
		}
	}
	return ""
}

func Ec2ReplacingRefusal(target string) error {
	return RefusalPreconditionMsg(l10n.Msg("EC2 host replacement for target %s is in progress; retry shortly or choose another target", target))
}

func Ec2DestroyingRefusal(target string) error {
	if target == "" {
		return RefusalPreconditionf("EC2 host is being destroyed; choose another target.").Final()
	}
	return RefusalPreconditionf("EC2 host %s is being destroyed; choose another target.", target).Final()
}

func Ec2TerminatedRefusal(target string) Refusal {
	return RefusalPreconditionf("target %s EC2 Spot host was terminated or replaced; choose another target such as localhost", target).Final()
}
