// Port of mj-core/src/daemon_exit.rs.

// Exit status captured by the daemon's detached parent.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
)

const (
	DaemonExitSchema         uint32 = 1
	StoreOwnedExitCode       int32  = 75
	SupersededLaunchExitCode int32  = 76
)

// SupersededDaemonLaunch is the error of a daemon launch that another launch
// replaced; callers recognize it with errors.As.
type SupersededDaemonLaunch struct{}

func (SupersededDaemonLaunch) Error() string { return "daemon launch was superseded" }

// DaemonLaunch is the current daemon's launch identity, separate from legacy
// daemon.json.
type DaemonLaunch struct {
	Pid      uint32  `json:"pid"`
	LaunchID string  `json:"launch_id"`
	LogFile  *string `json:"log_file,omitempty"`
}

func (l *DaemonLaunch) UnmarshalJSON(data []byte) error {
	type plain DaemonLaunch
	return SerdeDecodeStruct(data, (*plain)(l), false)
}

// ValidLaunchID reports whether id is a daemon launch ID: 64 hexadecimal
// digits.
func ValidLaunchID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for index := 0; index < len(id); index++ {
		c := id[index]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

// DaemonExitRecord is the exit of one daemon process, as its waiter saw it.
type DaemonExitRecord struct {
	Schema     uint32  `json:"schema"`
	Pid        uint32  `json:"pid"`
	WaiterPid  *uint32 `json:"waiter_pid,omitempty"`
	LaunchID   *string `json:"launch_id,omitempty"`
	LogFile    *string `json:"log_file,omitempty"`
	ExitedAt   string  `json:"exited_at"`
	ExitCode   *int32  `json:"exit_code"`
	Signal     *int32  `json:"signal"`
	SignalName *string `json:"signal_name"`
	CoreDumped *bool   `json:"core_dumped"`
}

// UnmarshalJSON applies serde's defaults: schema defaults to
// DaemonExitSchema, pid is required, and unknown fields are ignored.
func (r *DaemonExitRecord) UnmarshalJSON(data []byte) error {
	var wire struct {
		Schema     *uint32 `json:"schema"`
		Pid        *uint32 `json:"pid"`
		WaiterPid  *uint32 `json:"waiter_pid"`
		LaunchID   *string `json:"launch_id"`
		LogFile    *string `json:"log_file"`
		ExitedAt   string  `json:"exited_at"`
		ExitCode   *int32  `json:"exit_code"`
		Signal     *int32  `json:"signal"`
		SignalName *string `json:"signal_name"`
		CoreDumped *bool   `json:"core_dumped"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Pid == nil {
		return errors.New("missing field `pid`")
	}
	*r = DaemonExitRecord{
		Schema:     DaemonExitSchema,
		Pid:        *wire.Pid,
		WaiterPid:  wire.WaiterPid,
		LaunchID:   wire.LaunchID,
		LogFile:    wire.LogFile,
		ExitedAt:   wire.ExitedAt,
		ExitCode:   wire.ExitCode,
		Signal:     wire.Signal,
		SignalName: wire.SignalName,
		CoreDumped: wire.CoreDumped,
	}
	if wire.Schema != nil {
		r.Schema = *wire.Schema
	}
	return nil
}

func DaemonExitsDir(dataDir string) string {
	return DataLayoutAt(dataDir).DaemonExitsDir()
}

// DaemonLaunchExitRecordPath is where the exit record of the launch with
// launchID lives.
func DaemonLaunchExitRecordPath(exitDir, launchID string) (string, error) {
	if !ValidLaunchID(launchID) {
		return "", errors.New("invalid daemon exit launch ID")
	}
	return filepath.Join(exitDir, "launch-"+launchID+".json"), nil
}

func WriteDaemonExitRecord(exitDir string, record *DaemonExitRecord) (string, error) {
	if err := CreateOwnerOnlyDirectory(exitDir); err != nil {
		return "", err
	}
	var path string
	if record.LaunchID != nil {
		launchPath, err := DaemonLaunchExitRecordPath(exitDir, *record.LaunchID)
		if err != nil {
			return "", err
		}
		path = launchPath
	} else {
		path = filepath.Join(exitDir, strconv.FormatUint(uint64(record.Pid), 10)+".json")
	}
	body, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	if err := AtomicWriteExisting(path, body); err != nil {
		return "", err
	}
	return path, nil
}

func ReadDaemonExitRecord(path string) (DaemonExitRecord, error) {
	// The record is replaced by rename while clients read it, so the reader
	// must not hold it in a way that refuses the replacement.
	file, err := openForReading(path)
	if err != nil {
		return DaemonExitRecord{}, fmt.Errorf("read %s: %w", path, err)
	}
	body, err := io.ReadAll(file)
	_ = file.Close()
	if err != nil {
		return DaemonExitRecord{}, fmt.Errorf("read %s: %w", path, err)
	}
	var record DaemonExitRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return DaemonExitRecord{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return record, nil
}

func FormatExitReason(record *DaemonExitRecord) string {
	if record.Signal != nil {
		signal := *record.Signal
		core := ""
		if record.CoreDumped != nil && *record.CoreDumped {
			core = ", core dumped"
		}
		switch {
		case record.SignalName != nil:
			return fmt.Sprintf("terminated by signal %s (%d%s)", *record.SignalName, signal, core)
		case core == "":
			return fmt.Sprintf("terminated by signal %d", signal)
		default:
			return fmt.Sprintf("terminated by signal %d (core dumped)", signal)
		}
	}
	if record.ExitCode != nil {
		return fmt.Sprintf("exited with status %d", *record.ExitCode)
	}
	return "exited with an unknown status"
}
