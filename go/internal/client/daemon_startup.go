// What a starting daemon is doing, for the client that waits for it.

package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// DaemonStartup is daemon-startup.json: the step a daemon that has not
// published its endpoint is at. Only steps that can take long are written.
type DaemonStartup struct {
	Pid  uint32       `json:"pid"`
	Step l10n.Message `json:"step"`
}

// WriteDaemonStartup says what this daemon is doing.
func WriteDaemonStartup(step l10n.Message) error {
	body, err := json.Marshal(DaemonStartup{Pid: uint32(os.Getpid()), Step: step})
	if err != nil {
		return err
	}
	if err := core.AtomicWrite(core.CurrentDataLayout().DaemonStartup(), body); err != nil {
		return fmt.Errorf("say what the starting daemon does: %w", err)
	}
	return nil
}

// ClearDaemonStartup removes it once the daemon has done its slow steps.
func ClearDaemonStartup() error {
	if err := os.Remove(core.CurrentDataLayout().DaemonStartup()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ReadDaemonStartup is the step of the starting daemon, in this client's
// language, or "" when none is known.
func ReadDaemonStartup() string {
	body, err := os.ReadFile(core.CurrentDataLayout().DaemonStartup())
	if err != nil {
		return ""
	}
	var startup DaemonStartup
	if err := json.Unmarshal(body, &startup); err != nil {
		return ""
	}
	return startup.Step.In(l10n.Current())
}
