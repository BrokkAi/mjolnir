package workerbin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runWindowsProbe reads an exit record independently when requested; a bad
// startup record or inaccessible lock cannot hide the exit diagnostic.
func runWindowsProbe(command workerCommandWindowsProbe) error {
	read := func(name string) (json.RawMessage, error) {
		data, err := os.ReadFile(filepath.Join(command.root, name))
		if errors.Is(err, fs.ErrNotExist) || (err == nil && len(data) == 0) {
			return json.RawMessage("null"), nil
		}
		if err != nil {
			return nil, err
		}
		if !json.Valid(data) {
			return nil, fmt.Errorf("invalid %s", name)
		}
		return json.RawMessage(data), nil
	}
	if command.mode == "exit" {
		data, err := os.ReadFile(filepath.Join(command.root, core.WorkerExitFile))
		if errors.Is(err, fs.ErrNotExist) || (err == nil && len(data) == 0) {
			data, err = []byte("null"), nil
		}
		if err != nil {
			return err
		}
		return writeStdout(data)
	}
	if command.mode != "probe" {
		return fmt.Errorf("unknown probe mode %q", command.mode)
	}
	startup, err := read(core.WorkerStartupFile)
	if err != nil {
		return err
	}
	exit, err := read(core.WorkerExitFile)
	if err != nil {
		return err
	}
	return printJSONLine(struct {
		Startup json.RawMessage `json:"startup"`
		Exit    json.RawMessage `json:"exit"`
		Pids    []uint32        `json:"pids"`
	}{startup, exit, []uint32{}})
}
