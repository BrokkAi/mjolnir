// Port of mj-cli/src/ec2.rs: the local provisioning record of `mj ec2`, the
// directory that holds the keys of each operation, and the lock that makes
// one request the only owner of a target.

package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ec2Record is the local record of one create. AWS tags own cloud
// inventory; this owns the keys and the recovery after an interrupted
// create.
type ec2Record struct {
	Operation  string  `json:"operation"`
	Target     string  `json:"target"`
	Region     string  `json:"region"`
	Account    string  `json:"account"`
	AwsProfile *string `json:"aws_profile"`
	InstanceID *string `json:"instance_id"`
	Spot       bool    `json:"spot,omitempty"`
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
	State              ec2RecordState `json:"state"`
	Attempts           []ec2Attempt   `json:"attempts"`
}

// ec2RecordState is how far a create got.
type ec2RecordState string

const (
	ec2RecordStatePreparing ec2RecordState = "preparing"
	// ec2RecordStateActive is the state of older records, which may already
	// own resources even without a saved instance ID.
	ec2RecordStateActive    ec2RecordState = "active"
	ec2RecordStateCleanedUp ec2RecordState = "cleaned_up"
)

func (s *ec2RecordState) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch state := ec2RecordState(text); state {
	case ec2RecordStatePreparing, ec2RecordStateActive, ec2RecordStateCleanedUp:
		*s = state
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `preparing`, `active`, `cleaned_up`", text) //l10n:ignore serde-style cause of the sentence that names the record file
}

// ec2Attempt is one placement a create tried.
type ec2Attempt struct {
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
			return fmt.Errorf("missing field `%s`", name) //l10n:ignore serde-style cause of the sentence that names the record file
		}
		return nil
	}
	if string(bytes.TrimSpace(raw)) == "null" && !nullable {
		return fmt.Errorf("invalid type: null for field `%s`", name) //l10n:ignore serde-style cause of the sentence that names the record file
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("field `%s`: %w", name, err) //l10n:ignore serde-style cause of the sentence that names the record file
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
		return nil, fmt.Errorf("invalid type: null, expected struct %s", what) //l10n:ignore serde-style cause of the sentence that names the record file
	}
	return members, nil
}

// UnmarshalJSON reads the record as serde does: operation, target, region
// and account are required, the rest default.
func (r *ec2Record) UnmarshalJSON(data []byte) error {
	members, err := ec2DecodeObject(data, "Record")
	if err != nil {
		return err
	}
	record := ec2Record{State: ec2RecordStateActive, Attempts: []ec2Attempt{}}
	for _, decode := range []error{
		ec2DecodeMember(members, "operation", &record.Operation, true, false),
		ec2DecodeMember(members, "target", &record.Target, true, false),
		ec2DecodeMember(members, "region", &record.Region, true, false),
		ec2DecodeMember(members, "account", &record.Account, true, false),
		ec2DecodeMember(members, "aws_profile", &record.AwsProfile, false, true),
		ec2DecodeMember(members, "instance_id", &record.InstanceID, false, true),
		ec2DecodeMember(members, "spot", &record.Spot, false, false),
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
		record.Attempts = []ec2Attempt{}
	}
	*r = record
	return nil
}

// UnmarshalJSON reads an attempt as serde does: region and outcome are
// required.
func (a *ec2Attempt) UnmarshalJSON(data []byte) error {
	members, err := ec2DecodeObject(data, "Attempt")
	if err != nil {
		return err
	}
	var attempt ec2Attempt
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

func (r *ec2Record) matchesSelector(host string) bool {
	return r.Target == host || r.Operation == host || r.InstanceID != nil && *r.InstanceID == host
}

// directory is where the operation keeps its keys, under the records root.
func (r *ec2Record) directory(root string) (string, error) {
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

func (r *ec2Record) save(root string) error {
	directory, err := r.directory(root)
	if err != nil {
		return err
	}
	body, err := core.SerdeJSONPretty(r)
	if err != nil {
		return err
	}
	return core.AtomicWrite(filepath.Join(directory, "resources.json"), body)
}

// ec2Records is every record under root.
func ec2Records(root string) ([]ec2Record, error) {
	// Rust's `!root.exists()`: any failure to look counts as absent.
	if _, err := os.Stat(root); err != nil {
		return nil, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var records []ec2Record
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name(), "resources.json")
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var record ec2Record
		if err := json.Unmarshal(body, &record); err != nil {
			return nil, l10n.Errorf("read %s: %w", path, err)
		}
		directory, err := record.directory(root)
		if err != nil {
			return nil, err
		}
		if filepath.Join(directory, "resources.json") != path {
			return nil, l10n.Errorf("EC2 record has mismatched operation ID")
		}
		records = append(records, record)
	}
	return records, nil
}

// ec2NewRecord is a record for a create about to try a placement.
func ec2NewRecord(target, region string, profile *string, attempts []ec2Attempt) (ec2Record, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ec2Record{}, l10n.Errorf("generate EC2 operation ID: %w", err)
	}
	return ec2Record{
		Operation:  core.LowerHex(random[:]),
		Target:     target,
		Region:     region,
		AwsProfile: profile,
		State:      ec2RecordStatePreparing,
		Attempts:   append([]ec2Attempt{}, attempts...),
	}, nil
}

// ec2SaveAttempt saves the record of a placement about to be tried and
// supersedes the history of earlier completed cleanups of the target.
func ec2SaveAttempt(record *ec2Record, root string) error {
	directory, err := record.directory(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return err
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return err
	}
	if err := record.save(root); err != nil {
		return err
	}
	// A completed cleanup owns no keys or cloud resources. Supersede its
	// history only after the replacement has been saved under the target lock.
	saved, err := ec2Records(root)
	if err != nil {
		return err
	}
	for index := range saved {
		old := &saved[index]
		if old.Target == record.Target && old.Operation != record.Operation && old.State == ec2RecordStateCleanedUp {
			oldDirectory, err := old.directory(root)
			if err != nil {
				return err
			}
			if err := os.RemoveAll(oldDirectory); err != nil {
				return err
			}
		}
	}
	return nil
}

// ec2LockTarget waits for the exclusive lock of one target, so a single
// request owns it from its first check to its last change.
func ec2LockTarget(root, target string) (*core.FileLock, error) {
	if err := core.ValidateID("EC2 target", target); err != nil {
		return nil, err
	}
	locks := filepath.Join(root, "locks")
	if err := os.MkdirAll(locks, 0o777); err != nil {
		return nil, err
	}
	path := filepath.Join(locks, target+".lock")
	// Created with the default mode, never truncated.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	return core.AcquireFileLockBlocking(path)
}

func ec2Connection(record *ec2Record, root, host string) (core.SshConnection, error) {
	return ec2ConnectionForUser(record, root, host, "ubuntu")
}

// ec2ConnectionForUser is how to reach the host with the keys of the
// operation.
func ec2ConnectionForUser(record *ec2Record, root, host, user string) (core.SshConnection, error) {
	directory, err := record.directory(root)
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

// ec2ExecuteSSH runs a script on the host, with input on its stdin.
func ec2ExecuteSSH(ssh *core.SshConnection, script string, input []byte) (core.CommandOutput, error) {
	target := core.SshTargetFromSshConnection(ssh)
	command := core.SSHCommandOwned(core.SshTrafficClassControl, &target, []string{"sh", "-c", script}).
		WithPurpose("run EC2 host bootstrap command")
	var output core.CommandOutput
	var err error
	if len(input) == 0 {
		output, err = core.ProcessExecutor{}.Execute(&command)
	} else {
		output, err = core.ProcessExecutor{}.ExecuteWithStdin(&command, bytes.NewReader(input))
	}
	if err != nil {
		return core.CommandOutput{}, err
	}
	return core.CheckedCommandOutput(&command, output)
}
