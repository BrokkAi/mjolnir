package workerbin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

type windowsProbeRecords struct {
	Startup json.RawMessage `json:"startup"`
	Exit    json.RawMessage `json:"exit"`
	Pids    []uint32        `json:"pids"`
	Holder  string          `json:"holder"`
}

func runWindowsProbe(command workerCommandWindowsProbe) error {
	if command.mode == "staged-login" {
		if command.home == "" {
			return errors.New("staged-login requires --home")
		}
		kind, err := core.ParseHarnessKind(command.harness)
		if err != nil {
			return err
		}
		ownership, login, err := core.ReadStagedLogin(command.root, kind, command.home)
		if err != nil {
			return err
		}
		return writeStdout(append(append(ownership, 0), login...))
	}
	if command.mode == "recovery-markers" {
		markers, err := core.WorkerOwnershipMarkers(command.root)
		if err != nil {
			return err
		}
		var out []byte
		for _, marker := range markers {
			out = append(out, marker...)
			out = append(out, '\n')
		}
		return writeStdout(out)
	}
	if command.mode == "ownership" {
		data, err := core.WorkerRecoveryRecords(command.root)
		if err != nil {
			return err
		}
		return writeStdout(data)
	}
	if command.mode == "claude-jobs" {
		saved, err := worker.HasSavedClaudeJobs(command.root)
		if err != nil {
			return err
		}
		if saved {
			return writeStdout([]byte("present\n"))
		}
		return writeStdout([]byte("absent\n"))
	}
	if command.mode == "directory" {
		present, err := core.DirectoryPresent(command.root)
		if errors.Is(err, core.ErrPathNotDirectory) {
			return writeStdout([]byte("not-directory\n"))
		}
		if err != nil {
			return err
		}
		if present {
			return writeStdout([]byte("present\n"))
		}
		return writeStdout([]byte("absent\n"))
	}

	if command.mode == "settings" || command.mode == "settings-legacy" || command.mode == "settings-fenced" {
		if err := worker.SettleStandaloneRoot(command.root); err != nil {
			return err
		}
		var path string
		var err error
		if command.settingsName != "" {
			path = filepath.Join(command.root, command.settingsName)
		} else if command.mode == "settings" {
			path, err = core.CurrentLocalWorkerSettingsPath(command.root)
		} else {
			path = filepath.Join(command.root, core.CurrentWorkerSettingsName(command.mode == "settings-fenced"))
		}
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return writeStdout(data)
	}
	if command.mode == "exit" || command.mode == "fenced-exit" {
		name := core.WorkerRootLayouts(command.mode == "fenced-exit").ExitEvidence
		if command.exitName != "" {
			name = command.exitName
		}
		data, err := os.ReadFile(filepath.Join(command.root, name))
		if errors.Is(err, fs.ErrNotExist) || (err == nil && len(data) == 0) {
			data, err = []byte("null"), nil
		}
		if err != nil {
			return err
		}
		return writeStdout(data)
	}
	if command.mode == "missing-control" {
		_, err := os.Stat(filepath.Join(command.root, "hel.exe"))
		if err == nil {
			return errors.New("worker executable exists but cannot run")
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("inspect worker executable: %w", err)
		}
		held, err := worker.WorkerRootOwnerIsHeld(command.root)
		if err != nil {
			return err
		}
		if held {
			return writeStdout([]byte("occupied\n"))
		}
		return writeStdout([]byte("missing\n"))
	}
	if command.mode != "probe" && command.mode != "fenced-probe" {
		return fmt.Errorf("unknown probe mode %q", command.mode)
	}
	type result struct {
		records windowsProbeRecords
		err     error
	}
	layout := core.WorkerRootLayouts(command.mode == "fenced-probe")
	startupName, exitName := layout.StartupEvidence, layout.ExitEvidence
	if command.startupName != "" {
		startupName = command.startupName
	}
	if command.exitName != "" {
		exitName = command.exitName
	}
	observed, err := worker.WorkerRootOwnerProbeUnlocked(command.root, func() result {
		startup, exit, err := readRootRecords(command.root, startupName, exitName)
		if err != nil {
			return result{err: err}
		}
		return result{records: windowsProbeRecords{Startup: startup, Exit: exit, Pids: []uint32{}, Holder: "free"}}
	})
	if err != nil {
		return err
	}
	switch observed.Kind {
	case worker.RootLockHeld:
		return printJSONLine(windowsProbeRecords{Startup: json.RawMessage("null"), Exit: json.RawMessage("null"), Pids: []uint32{}, Holder: "held"})
	case worker.RootLockMissing:
		return printJSONLine(windowsProbeRecords{Startup: json.RawMessage("null"), Exit: json.RawMessage("null"), Pids: []uint32{}, Holder: "missing"})
	case worker.RootLockUnlocked:
		if observed.Value.err != nil {
			return observed.Value.err
		}
		return printJSONLine(observed.Value.records)
	default:
		return errors.New("unknown worker lock status")
	}
}

// readRootRecords reads a root's startup and exit records as the worker
// wrote them; a missing or empty record is null. When only the exit record
// fails, the startup record read is still returned with the error.
func readRootRecords(root, startupName, exitName string) (startup, exit json.RawMessage, err error) {
	if startup, err = readRootRecord(root, startupName); err != nil {
		return nil, nil, err
	}
	if exit, err = readRootRecord(root, exitName); err != nil {
		return startup, nil, err
	}
	return startup, exit, nil
}

// invalidRootRecord names a record that is not JSON.
type invalidRootRecord string

func (name invalidRootRecord) Error() string { return "invalid " + string(name) }

func readRootRecord(root, name string) (json.RawMessage, error) {
	data, err := os.ReadFile(filepath.Join(root, name))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(data) == 0) {
		return json.RawMessage("null"), nil
	}
	if err != nil {
		return nil, err
	}
	if !json.Valid(data) {
		return nil, invalidRootRecord(name)
	}
	return data, nil
}
