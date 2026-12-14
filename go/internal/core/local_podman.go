// The Podman connection a Windows controller uses.
//
// On native Windows, Podman runs containers in a virtual machine (a "Podman
// machine") and `podman` reaches it through a named connection. A machine
// created rootful makes its root connection the default, so Mjolnir names the
// machine's rootless connection itself, on each Podman command it starts. It
// never sets it in its own environment, which reaches local agents' shells.

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// podmanConnectionVariables are how a person chooses their own Podman engine;
// Mjolnir leaves that choice alone.
var podmanConnectionVariables = []string{"CONTAINER_HOST", "CONTAINER_CONNECTION"}

// PodmanConnectionListArgs lists the connections Podman knows.
var PodmanConnectionListArgs = []string{"system", "connection", "list", "--format", "json"}

// PodmanConnection is one entry of `podman system connection list`.
type PodmanConnection struct {
	Name      string `json:"Name"`
	URI       string `json:"URI"`
	IsMachine bool   `json:"IsMachine"`
	Default   bool   `json:"Default"`
}

// ParsePodmanConnections decodes `podman system connection list --format json`.
func ParsePodmanConnections(data []byte) ([]PodmanConnection, error) {
	var connections []PodmanConnection
	if err := json.Unmarshal(data, &connections); err != nil {
		return nil, fmt.Errorf("decode Podman connection list: %w", err)
	}
	return connections, nil
}

// rootlessMachine is whether the connection is a Podman machine's ordinary
// user, which is its rootless engine.
func (c PodmanConnection) rootlessMachine() bool {
	if !c.IsMachine {
		return false
	}
	parsed, err := url.Parse(c.URI)
	return err == nil && parsed.User != nil && parsed.User.Username() != "root"
}

// RootlessMachineConnection picks the rootless connection of the machine
// `podman` itself would use: the default connection's machine, else the only
// machine there is, else the one Podman creates by default.
func RootlessMachineConnection(connections []PodmanConnection) (string, bool) {
	named := func(name string) bool {
		return slices.ContainsFunc(connections, func(c PodmanConnection) bool { return c.Name == name && c.rootlessMachine() })
	}
	for _, connection := range connections {
		// A machine's root connection is its name followed by "-root".
		if connection.Default && connection.IsMachine {
			if name := strings.TrimSuffix(connection.Name, "-root"); named(name) {
				return name, true
			}
		}
	}
	var rootless []string
	for _, connection := range connections {
		if connection.rootlessMachine() {
			rootless = append(rootless, connection.Name)
		}
	}
	if len(rootless) == 1 {
		return rootless[0], true
	}
	if named("podman-machine-default") {
		return "podman-machine-default", true
	}
	return "", false
}

// podmanChoiceLifetime is how long a choice is reused: a machine that is
// added or removed is noticed within this.
const podmanChoiceLifetime = 10 * time.Second

var podmanChoice struct {
	sync.Mutex
	name    string
	expires time.Time
}

// localPodmanConnectionName is the machine connection for this computer, or
// empty when there is none to choose, so Podman's own default applies. Asking
// Podman is part of starting the command that needs the answer, so it stops
// once cancelled reports true. The lock is not held meanwhile: a Podman that
// does not answer holds up no command but the one that asked.
func localPodmanConnectionName(cancelled func() bool) (string, error) {
	podmanChoice.Lock()
	name, expires := podmanChoice.name, podmanChoice.expires
	podmanChoice.Unlock()
	if time.Now().Before(expires) {
		return name, nil
	}
	ctx, stop := ContextCancelledWhen(context.Background(), cancelled)
	defer stop()
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("list Podman connections: %w", err)
	}
	output, err := Capture(ctx, exec.Command("podman", PodmanConnectionListArgs...))
	if errors.Is(err, exec.ErrNotFound) {
		// The command being started reports the missing Podman itself.
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("list Podman connections: %w", err)
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("list Podman connections: %s: %s", output.Status, strings.TrimSpace(string(output.Stderr)))
	}
	connections, err := ParsePodmanConnections(output.Stdout)
	if err != nil {
		return "", err
	}
	name, _ = RootlessMachineConnection(connections)
	podmanChoice.Lock()
	defer podmanChoice.Unlock()
	podmanChoice.name, podmanChoice.expires = name, time.Now().Add(podmanChoiceLifetime)
	return name, nil
}

// PodmanConnectionChosen is whether environment names the person's own
// Podman engine.
func PodmanConnectionChosen(environment []string) bool {
	return slices.ContainsFunc(environment, func(entry string) bool {
		name, value, _ := strings.Cut(entry, "=")
		return value != "" && slices.ContainsFunc(podmanConnectionVariables, func(variable string) bool { return strings.EqualFold(name, variable) })
	})
}

// ApplyLocalPodmanConnection points a process that drives this computer's
// Podman at the machine's rootless connection. Every place that starts a
// CommandSpec's process calls it, with what cancels that start.
func ApplyLocalPodmanConnection(process *exec.Cmd, command *CommandSpec, cancelled func() bool) {
	if runtime.GOOS != "windows" || !command.drivesLocalPodman() {
		return
	}
	environment := process.Env
	if environment == nil {
		environment = os.Environ()
	}
	if PodmanConnectionChosen(environment) {
		return
	}
	name, err := localPodmanConnectionName(cancelled)
	switch {
	case err != nil:
		if process.Err == nil {
			process.Err = err
		}
	case name != "":
		process.Env = append(slices.Clip(environment), "CONTAINER_CONNECTION="+name)
	}
}

// drivesLocalPodman is whether the command runs Podman on this computer,
// itself or through its host steps.
func (c *CommandSpec) drivesLocalPodman() bool {
	if len(c.windowsHost) > 0 {
		return slices.ContainsFunc(c.windowsHost, HostStep.drivesPodman)
	}
	return isPodmanProgram(c.Program)
}

func isPodmanProgram(program string) bool {
	name := strings.ToLower(filepath.Base(program))
	return strings.TrimSuffix(name, ".exe") == "podman"
}
