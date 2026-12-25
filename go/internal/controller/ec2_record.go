// Port of mj-cli/src/ec2.rs: the local provisioning record of `mj ec2`, the
// directory that holds the keys of each operation, and the lock that makes
// one request the only owner of a target.

package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Ec2Record is the local record of one create. AWS tags own cloud
// inventory; this owns the keys and the recovery after an interrupted
// create.
type Ec2Record struct {
	Operation            string         `json:"operation"`
	Target               string         `json:"target"`
	Region               string         `json:"region"`
	Account              string         `json:"account"`
	AwsProfile           *string        `json:"aws_profile"`
	InstanceID           *string        `json:"instance_id"`
	Spot                 bool           `json:"spot,omitempty"`
	DestroyRequested     bool           `json:"destroy_requested,omitempty"`
	ReplacementJobID     *string        `json:"replacement_job_id,omitempty"`
	AutoReplace          bool           `json:"auto_replace,omitempty"`
	EipAllocationPending bool           `json:"eip_allocation_pending,omitempty"`
	EipAllocationID      *string        `json:"eip_allocation_id,omitempty"`
	LaunchSpec           *Ec2LaunchSpec `json:"launch_spec,omitempty"`
	PublicIP             *string        `json:"public_ip,omitempty"`
	Platform             *string        `json:"platform,omitempty"`
	LocalNVMe            bool           `json:"local_nvme,omitempty"`
	HostReady            bool           `json:"host_ready,omitempty"`
	// LaunchUncertain is a launch that may have started an instance whose
	// ID is not known.
	LaunchUncertain     bool    `json:"launch_uncertain,omitempty"`
	SpotRequestResolved bool    `json:"spot_request_resolved,omitempty"`
	SpotRequestID       *string `json:"spot_request_id,omitempty"`
	// InstanceTerminated is durable even after EC2 stops listing the
	// instance.
	InstanceTerminated bool `json:"instance_terminated,omitempty"`
	// InstanceMissing is that EC2 did not list the acknowledged instance ID
	// on a destroy attempt.
	InstanceMissing bool `json:"instance_missing,omitempty"`
	// LaunchAcknowledged is that this build acknowledged the launch that
	// saved InstanceID, so an empty inventory can be its post-launch
	// consistency window. Older records and discovered hosts default to
	// false: an older record's launch predates this check, and a discovered
	// host has no local record to retain.
	LaunchAcknowledged bool           `json:"launch_acknowledged,omitempty"`
	State              Ec2RecordState `json:"state"`
	Attempts           []Ec2Attempt   `json:"attempts"`
}

type Ec2Runtime string

type Ec2LaunchSpec struct {
	InstanceTypes []string   `json:"instance_types"`
	Zones         []string   `json:"zones,omitempty"`
	Runtime       Ec2Runtime `json:"runtime"`
	CPUs          uint32     `json:"cpus"`
	MemoryGiB     uint32     `json:"memory_gib"`
	DiskGiB       uint32     `json:"disk_gib"`
	DiskMbps      *uint32    `json:"disk_mbps,omitempty"`
	DiskIops      *uint32    `json:"disk_iops,omitempty"`
	ZFSCache      bool       `json:"zfs_cache,omitempty"`
	Subnet        *string    `json:"subnet,omitempty"`
	SSHCIDR       *string    `json:"ssh_cidr,omitempty"`
	SpotMaxPrice  *string    `json:"spot_max_price,omitempty"`
	CreatedZone   string     `json:"created_zone,omitempty"`
}

// Ec2RecordState is how far a create got.
type Ec2RecordState string

const (
	Ec2RecordStatePreparing Ec2RecordState = "preparing"
	// Ec2RecordStateActive is the state of older records, which may already
	// own resources even without a saved instance ID.
	Ec2RecordStateActive    Ec2RecordState = "active"
	Ec2RecordStateCleanedUp Ec2RecordState = "cleaned_up"
)

func (s *Ec2RecordState) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch state := Ec2RecordState(text); state {
	case Ec2RecordStatePreparing, Ec2RecordStateActive, Ec2RecordStateCleanedUp:
		*s = state
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `preparing`, `active`, `cleaned_up`", text)
}

// Ec2Attempt is one placement a create tried.
type Ec2Attempt struct {
	Region       string  `json:"region"`
	Zone         *string `json:"zone"`
	InstanceType *string `json:"instance_type"`
	Outcome      string  `json:"outcome"`
	Reason       *string `json:"reason"`
}

// ec2DecodeMember reads the member name of a JSON object as serde reads a
// field: a missing required field is an error, as is null where the field
// is not an Option, and a missing optional field keeps target.
func ec2DecodeMember[T any](members map[string]json.RawMessage, name string, target *T, required, nullable bool) error {
	raw, present := members[name]
	if !present {
		if required {
			return fmt.Errorf("missing field `%s`", name)
		}
		return nil
	}
	if string(bytes.TrimSpace(raw)) == "null" && !nullable {
		return fmt.Errorf("invalid type: null for field `%s`", name)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("field `%s`: %w", name, err)
	}
	return nil
}

// ec2DecodeObject is the members of a JSON object.
func ec2DecodeObject(data []byte, what string) (map[string]json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, err
	}
	if members == nil {
		return nil, fmt.Errorf("invalid type: null, expected struct %s", what)
	}
	return members, nil
}

// UnmarshalJSON reads the record as serde does: operation, target, region
// and account are required, the rest default.
func (r *Ec2Record) UnmarshalJSON(data []byte) error {
	members, err := ec2DecodeObject(data, "Record")
	if err != nil {
		return err
	}
	record := Ec2Record{State: Ec2RecordStateActive, Attempts: []Ec2Attempt{}}
	for _, decode := range []error{
		ec2DecodeMember(members, "operation", &record.Operation, true, false),
		ec2DecodeMember(members, "target", &record.Target, true, false),
		ec2DecodeMember(members, "region", &record.Region, true, false),
		ec2DecodeMember(members, "account", &record.Account, true, false),
		ec2DecodeMember(members, "aws_profile", &record.AwsProfile, false, true),
		ec2DecodeMember(members, "instance_id", &record.InstanceID, false, true),
		ec2DecodeMember(members, "spot", &record.Spot, false, false),
		ec2DecodeMember(members, "destroy_requested", &record.DestroyRequested, false, false),
		ec2DecodeMember(members, "replacement_job_id", &record.ReplacementJobID, false, true),
		ec2DecodeMember(members, "auto_replace", &record.AutoReplace, false, false),
		ec2DecodeMember(members, "eip_allocation_pending", &record.EipAllocationPending, false, false),
		ec2DecodeMember(members, "eip_allocation_id", &record.EipAllocationID, false, true),
		ec2DecodeMember(members, "launch_spec", &record.LaunchSpec, false, true),
		ec2DecodeMember(members, "public_ip", &record.PublicIP, false, true),
		ec2DecodeMember(members, "platform", &record.Platform, false, true),
		ec2DecodeMember(members, "local_nvme", &record.LocalNVMe, false, false),
		ec2DecodeMember(members, "host_ready", &record.HostReady, false, false),
		ec2DecodeMember(members, "launch_uncertain", &record.LaunchUncertain, false, false),
		ec2DecodeMember(members, "spot_request_resolved", &record.SpotRequestResolved, false, false),
		ec2DecodeMember(members, "spot_request_id", &record.SpotRequestID, false, true),
		ec2DecodeMember(members, "instance_terminated", &record.InstanceTerminated, false, false),
		ec2DecodeMember(members, "instance_missing", &record.InstanceMissing, false, false),
		ec2DecodeMember(members, "launch_acknowledged", &record.LaunchAcknowledged, false, false),
		ec2DecodeMember(members, "state", &record.State, false, false),
		ec2DecodeMember(members, "attempts", &record.Attempts, false, false),
	} {
		if decode != nil {
			return decode
		}
	}
	if record.Attempts == nil {
		record.Attempts = []Ec2Attempt{}
	}
	*r = record
	return nil
}

// UnmarshalJSON reads an attempt as serde does: region and outcome are
// required.
func (a *Ec2Attempt) UnmarshalJSON(data []byte) error {
	members, err := ec2DecodeObject(data, "Attempt")
	if err != nil {
		return err
	}
	var attempt Ec2Attempt
	for _, decode := range []error{
		ec2DecodeMember(members, "region", &attempt.Region, true, false),
		ec2DecodeMember(members, "zone", &attempt.Zone, false, true),
		ec2DecodeMember(members, "instance_type", &attempt.InstanceType, false, true),
		ec2DecodeMember(members, "outcome", &attempt.Outcome, true, false),
		ec2DecodeMember(members, "reason", &attempt.Reason, false, true),
	} {
		if decode != nil {
			return decode
		}
	}
	*a = attempt
	return nil
}

func (r *Ec2Record) MatchesSelector(host string) bool {
	return r.Target == host || r.Operation == host || r.InstanceID != nil && *r.InstanceID == host
}

// directory is where the operation keeps its keys, under the records root.
func (r *Ec2Record) Directory(root string) (string, error) {
	if len(r.Operation) != 32 || !ec2AllHexDigits(r.Operation) {
		return "", l10n.Errorf("invalid managed EC2 operation ID %s", core.RustDebugString(r.Operation))
	}
	return filepath.Join(root, r.Operation), nil
}

func ec2AllHexDigits(text string) bool {
	for index := 0; index < len(text); index++ {
		character := text[index]
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f' || character >= 'A' && character <= 'F') {
			return false
		}
	}
	return true
}

func (r *Ec2Record) Save(root string) error {
	directory, err := r.Directory(root)
	if err != nil {
		return err
	}
	body, err := core.SerdeJSONPretty(r)
	if err != nil {
		return err
	}
	return core.AtomicWrite(filepath.Join(directory, "resources.json"), body)
}

// Ec2RecordError identifies an unreadable operation record.
type Ec2RecordError struct {
	Operation, Path string
	Err             error
}

// Ec2RecordsTolerant returns readable records and individual record failures.
func Ec2RecordsTolerant(root string) ([]Ec2Record, []Ec2RecordError, error) {
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, err
	}
	var records []Ec2Record
	var failures []Ec2RecordError
	for _, entry := range entries {
		if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		path := filepath.Join(root, entry.Name(), "resources.json")
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			failures = append(failures, Ec2RecordError{entry.Name(), path, err})
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil {
			failures = append(failures, Ec2RecordError{entry.Name(), path, err})
			continue
		}
		var record Ec2Record
		if err := json.Unmarshal(body, &record); err != nil {
			failures = append(failures, Ec2RecordError{entry.Name(), path, l10n.Errorf("read %s: %w", path, err)})
			continue
		}
		directory, err := record.Directory(root)
		if err == nil && filepath.Join(directory, "resources.json") != path {
			err = l10n.Errorf("EC2 record has mismatched operation ID")
		}
		if err != nil {
			failures = append(failures, Ec2RecordError{entry.Name(), path, err})
			continue
		}
		records = append(records, record)
	}
	return records, failures, nil
}

// Ec2Records requires every operation record to be readable.
func Ec2Records(root string) ([]Ec2Record, error) {
	records, failures, err := Ec2RecordsTolerant(root)
	if err != nil {
		return nil, err
	}
	if len(failures) > 0 {
		return nil, failures[0].Err
	}
	return records, nil
}

// LoadEc2Record loads a single operation's durable provisioning record.
func LoadEc2Record(root, operation string) (*Ec2Record, bool, error) {
	probe := Ec2Record{Operation: operation}
	dir, err := probe.Directory(root)
	if err != nil {
		return nil, false, err
	}
	body, err := os.ReadFile(filepath.Join(dir, "resources.json"))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var record Ec2Record
	if err := json.Unmarshal(body, &record); err != nil {
		return nil, false, err
	}
	if record.Operation != operation {
		return nil, false, l10n.Errorf("EC2 record has mismatched operation ID")
	}
	return &record, true, nil
}

// LoadActiveEc2RecordForTarget finds the active operation owning an identity.
func LoadActiveEc2RecordForTarget(root, targetName, identityPath string) (*Ec2Record, bool, error) {
	operation, ok := core.Ec2IdentityOperation(identityPath, root)
	if !ok {
		return nil, false, nil
	}
	record, found, err := LoadEc2Record(root, operation)
	if err != nil {
		return nil, false, err
	}
	if found && record.Target == targetName && record.State == Ec2RecordStateActive {
		return record, true, nil
	}
	return nil, false, nil
}

// Ec2NewRecord is a record for a create about to try a placement.
func Ec2NewRecord(target, region string, profile *string, attempts []Ec2Attempt) (Ec2Record, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return Ec2Record{}, l10n.Errorf("generate EC2 operation ID: %w", err)
	}
	return Ec2Record{
		Operation:  core.LowerHex(random[:]),
		Target:     target,
		Region:     region,
		AwsProfile: profile,
		State:      Ec2RecordStatePreparing,
		Attempts:   append([]Ec2Attempt{}, attempts...),
	}, nil
}

// Ec2SaveAttempt saves the record of a placement about to be tried and
// supersedes the history of earlier completed cleanups of the target.
func Ec2SaveAttempt(record *Ec2Record, root string) error {
	directory, err := record.Directory(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return err
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return err
	}
	if err := record.Save(root); err != nil {
		return err
	}
	// A completed cleanup owns no keys or cloud resources. Supersede its
	// history only after the replacement has been saved under the target lock.
	saved, err := Ec2Records(root)
	if err != nil {
		return err
	}
	for index := range saved {
		old := &saved[index]
		if old.Target == record.Target && old.Operation != record.Operation && old.State == Ec2RecordStateCleanedUp {
			if err := Ec2RemoveInactiveRecordLocked(root, old); err != nil {
				return err
			}
		}
	}
	return nil
}

func ec2TargetLockPath(root, target string) (string, error) {
	if err := core.ValidateID("EC2 target", target); err != nil {
		return "", err
	}
	locks := filepath.Join(root, "locks")
	if err := os.MkdirAll(locks, 0o777); err != nil {
		return "", err
	}
	return filepath.Join(locks, target+".lock"), nil
}

// Ec2TryLockTarget skips targets already owned by another operation.
func Ec2TryLockTarget(root, target string) (*core.FileLock, bool, error) {
	path, err := ec2TargetLockPath(root, target)
	if err != nil {
		return nil, false, err
	}
	return core.TryAcquireFileLock(path)
}

// Ec2LockTargetContext waits for exclusive ownership of one target.
func Ec2LockTargetContext(ctx context.Context, root, target string) (*core.FileLock, error) {
	path, err := ec2TargetLockPath(root, target)
	if err != nil {
		return nil, err
	}
	// Created with the default mode, never truncated.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, err
	}
	lock, err := core.AcquireFileLockCancellable(file, func() bool { return ctx.Err() != nil })
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return lock, nil
}

func Ec2Connection(record *Ec2Record, root, host string) (core.SshConnection, error) {
	return Ec2ConnectionForUser(record, root, host, "ubuntu")
}

// Ec2ConnectionForUser is how to reach the host with the keys of the
// operation.
func Ec2ConnectionForUser(record *Ec2Record, root, host, user string) (core.SshConnection, error) {
	directory, err := record.Directory(root)
	if err != nil {
		return core.SshConnection{}, err
	}
	identity := filepath.Join(directory, "id_ed25519")
	return core.SshConnection{
		Host:         host,
		User:         &user,
		IdentityFile: &identity,
		ExtraArgs: []string{
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=accept-new",
			"-o", "UserKnownHostsFile=" + filepath.Join(directory, "known_hosts"),
		},
	}, nil
}

// Ec2ExecuteSSH runs a script on the host, with input on its stdin.
func Ec2ExecuteSSH(executor core.CommandExecutor, ssh *core.SshConnection, script string, input []byte) (core.CommandOutput, error) {
	target := core.SshTargetFromSshConnection(ssh)
	command := core.SSHCommandOwned(core.SshTrafficClassControl, &target, []string{"sh", "-c", script}).
		WithPurpose("run EC2 host bootstrap command")
	var output core.CommandOutput
	var err error
	if len(input) == 0 {
		output, err = executor.Execute(&command)
	} else {
		output, err = executor.ExecuteWithStdin(&command, bytes.NewReader(input))
	}
	if err != nil {
		return core.CommandOutput{}, err
	}
	return core.CheckedCommandOutput(&command, output)
}

// CheckEc2RecordsOwner warns when stores share provisioning records but
// keep separate termination histories. Callers can still clean up hosts.
func CheckEc2RecordsOwner(root string) error {
	// Startup and create can run before the database or EC2 directory exists.
	path, err := filepath.Abs(store.DatabasePath())
	if err != nil {
		return err
	}
	current := canonicalizeMissingPath(path)
	marker := filepath.Join(root, core.Ec2OwnerFile)
	if body, err := os.ReadFile(marker); err == nil && core.HostPathEqual(strings.TrimSpace(string(body)), current) {
		return nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	lock, err := core.AcquireFileLockBlocking(filepath.Join(root, core.Ec2OwnerLockFile))
	if err != nil {
		return err
	}
	defer lock.Drop()
	body, err := os.ReadFile(marker)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		owner := strings.TrimSpace(string(body))
		if owner != "" {
			if core.HostPathEqual(owner, current) {
				return nil
			}
			if info, err := os.Stat(owner); err == nil {
				if here, err := os.Stat(current); err == nil && os.SameFile(info, here) {
					return nil
				}
			}
			return l10n.NewError("EC2 records in %s belong to store %s. The current store %s keeps separate termination history. Give each store its own MJ_CONFIG_DIR, unset MJ_CONFIG_DIR and use mj --instance, or remove %s if that store was retired.", root, owner, current, marker)
		}
	}
	return core.AtomicWrite(marker, []byte(current))
}
