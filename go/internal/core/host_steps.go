// The Windows form of the host scripts.
//
// The commands that drive a container engine run on the computer that runs it,
// as POSIX sh scripts. A Windows controller driving its own computer has no sh,
// so such a command also carries the same work as a list of steps, which
// Windows PowerShell runs with assets/host-steps.ps1. Every SSH host still runs
// the script. The steps travel as JSON data, so none of their values is ever
// read as script.

package core

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
)

//go:embed assets/host-steps.ps1
var windowsHostScript string

const (
	windowsHostScriptVariable = "MJ_HOST_SCRIPT"
	windowsHostStepsVariable  = "MJ_HOST_STEPS"
)

// windowsHostBootstrap runs the script from the environment. A command line
// ends at 32,767 characters on Windows, which the encoded script would exceed.
const windowsHostBootstrap = `$ProgressPreference = 'SilentlyContinue'; $s = $env:MJ_HOST_SCRIPT; Remove-Item Env:MJ_HOST_SCRIPT; & ([ScriptBlock]::Create($s))`

// HostStep is one step of assets/host-steps.ps1. Each type below is the data of
// one of its functions.
//
//sumtype:decl
type HostStep interface {
	hostOp() string
	drivesPodman() bool
}

// HostLaunch creates a session's container and the storage it owns, and removes
// them again if a later part of the launch fails.
type HostLaunch struct {
	// Engine is `podman` or `docker`, as in every step that drives one.
	Engine    string `json:"engine"`
	Session   string `json:"session"`
	Container string `json:"container"`
	// Volume is the session's workspace volume, when it has one.
	Volume          string `json:"volume,omitempty"`
	TemporaryVolume string `json:"temporaryVolume,omitempty"`
	// Helper is the host workspace helper and Resource what it manages.
	Helper   []string `json:"helper,omitempty"`
	Resource string   `json:"resource,omitempty"`
	// Image, when set, must already be here: an absent one ends the launch with
	// MissingStatus and MissingMarker before anything is created.
	Image         string `json:"image,omitempty"`
	MissingStatus int    `json:"missingStatus,omitempty"`
	MissingMarker string `json:"missingMarker,omitempty"`
	// Run is the engine's arguments that create the container.
	Run []string `json:"run"`
	// ExecUser, when set, is the user that makes /tmp usable in a container
	// that has the temporary volume; empty is the container's own user.
	ExecUser string `json:"execUser,omitempty"`
}

// HostInitHome makes the container user's home directory exist.
type HostInitHome struct {
	Engine    string `json:"engine"`
	Container string `json:"container"`
}

// HostContainerExists ends with status 0 when the container exists, 1 when it
// does not, 125 when the engine cannot say, and
// ContainerExistsRemovalInterrupted.
type HostContainerExists struct {
	Session   string `json:"session,omitempty"`
	Engine    string `json:"engine"`
	Container string `json:"container"`
}

// HostStopContainer stops a session's container, if it is still there.
type HostStopContainer struct {
	Engine    string `json:"engine"`
	Session   string `json:"session"`
	Container string `json:"container"`
}

// HostRemoveContainer removes a session's container, if it is still there.
type HostRemoveContainer struct {
	Engine    string `json:"engine"`
	Session   string `json:"session"`
	Container string `json:"container"`
	// OnlyInterrupted leaves the container alone unless an earlier removal of
	// it was interrupted.
	OnlyInterrupted bool `json:"onlyInterrupted,omitempty"`
}

// HostRemoveVolume removes a volume this session owns; What names it in the
// refusal to remove anyone else's.
type HostRemoveVolume struct {
	Engine  string `json:"engine"`
	Session string `json:"session"`
	Volume  string `json:"volume"`
	What    string `json:"what"`
}

// HostRemoveWorkspace destroys a workspace that a host helper manages.
type HostRemoveWorkspace struct {
	Helper   []string `json:"helper"`
	Resource string   `json:"resource"`
}

// HostRemoveTree removes a directory of this computer, if it is there.
type HostRemoveTree struct {
	Path string `json:"path"`
}

// HostConfirmAbsent ends with status 0 when nothing of the session is left, 1
// when something is, and 2 when the engine or the helper cannot say.
type HostConfirmAbsent struct {
	Engine          string   `json:"engine"`
	Container       string   `json:"container"`
	TemporaryVolume string   `json:"temporaryVolume"`
	Volume          string   `json:"volume,omitempty"`
	Helper          []string `json:"helper,omitempty"`
	Resource        string   `json:"resource,omitempty"`
}

// HostRequireDirectory ends with status 1 unless the directory exists.
type HostRequireDirectory struct {
	Path string `json:"path"`
}

// HostReadSecrets reads one line of standard input into each named environment
// variable, for the steps after it.
type HostReadSecrets struct {
	Names []string `json:"names"`
}

// HostExec runs a program and ends with its status.
type HostExec struct {
	Run []string `json:"run"`
}

func (HostLaunch) hostOp() string           { return "launch" }
func (HostInitHome) hostOp() string         { return "init-home" }
func (HostContainerExists) hostOp() string  { return "exists" }
func (HostStopContainer) hostOp() string    { return "stop" }
func (HostRemoveContainer) hostOp() string  { return "remove-container" }
func (HostRemoveVolume) hostOp() string     { return "remove-volume" }
func (HostRemoveWorkspace) hostOp() string  { return "remove-host-workspace" }
func (HostRemoveTree) hostOp() string       { return "remove-tree" }
func (HostConfirmAbsent) hostOp() string    { return "confirm-absent" }
func (HostRequireDirectory) hostOp() string { return "require-directory" }
func (HostReadSecrets) hostOp() string      { return "read-secrets" }
func (HostExec) hostOp() string             { return "exec" }

func (s HostLaunch) drivesPodman() bool          { return isPodmanProgram(s.Engine) }
func (s HostInitHome) drivesPodman() bool        { return isPodmanProgram(s.Engine) }
func (s HostContainerExists) drivesPodman() bool { return isPodmanProgram(s.Engine) }
func (s HostStopContainer) drivesPodman() bool   { return isPodmanProgram(s.Engine) }
func (s HostRemoveContainer) drivesPodman() bool { return isPodmanProgram(s.Engine) }
func (s HostRemoveVolume) drivesPodman() bool    { return isPodmanProgram(s.Engine) }

// A workspace helper may drive Podman, the only engine that has them.
func (HostRemoveWorkspace) drivesPodman() bool  { return true }
func (HostRemoveTree) drivesPodman() bool       { return false }
func (s HostConfirmAbsent) drivesPodman() bool  { return isPodmanProgram(s.Engine) }
func (HostRequireDirectory) drivesPodman() bool { return false }
func (HostReadSecrets) drivesPodman() bool      { return false }
func (s HostExec) drivesPodman() bool {
	return len(s.Run) > 0 && isPodmanProgram(s.Run[0])
}

// encodeHostSteps is the value of MJ_HOST_STEPS.
func encodeHostSteps(steps []HostStep) string {
	type wire struct {
		Op   string   `json:"op"`
		Args HostStep `json:"args"`
	}
	entries := make([]wire, len(steps))
	for index, step := range steps {
		entries[index] = wire{Op: step.hostOp(), Args: step}
	}
	data, err := json.Marshal(struct {
		Steps       []wire   `json:"steps"`
		ContainerSh []string `json:"containerSh"`
	}{entries, InContainerArgs([]string{"sh", "-c"})})
	if err != nil {
		// Steps hold only strings, numbers and lists of them.
		panic(fmt.Sprintf("encode host steps: %v", err))
	}
	return string(data)
}

// WithWindowsHostSteps says what a Windows controller runs in place of this
// command's script.
func (c CommandSpec) WithWindowsHostSteps(steps ...HostStep) CommandSpec {
	c.windowsHost = steps
	return c
}

// WindowsHostSteps is what a Windows controller runs in place of this command,
// for a command composed of others.
func (c *CommandSpec) WindowsHostSteps() []HostStep {
	return slices.Clone(c.windowsHost)
}

// OnThisHost is the command as this computer starts it: with its secret
// environment in place, without bashOptionVariables (see WithoutBashOptions),
// and, on Windows, its host steps instead of its script. Every place that
// starts a CommandSpec's process calls it.
func (c *CommandSpec) OnThisHost() *CommandSpec {
	steps := runtime.GOOS == "windows" && len(c.windowsHost) > 0
	local := c.Clone()
	if local.Env == nil {
		local.Env = map[string]string{}
	}
	for name, value := range local.sensitiveEnv {
		local.Env[name] = string(value.bytes)
	}
	local.sensitiveEnv = nil
	for _, name := range bashOptionVariables {
		RemoveEnvironmentForTarget(local.Env, name, ThisMachineOS())
		if !slices.Contains(local.EnvRemove, name) {
			local.EnvRemove = append(local.EnvRemove, name)
		}
	}
	if steps {
		local.Program = "powershell.exe"
		local.Args = []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", windowsHostBootstrap}
		local.arg0 = nil
		local.Env[windowsHostScriptVariable] = windowsHostScript
		local.Env[windowsHostStepsVariable] = encodeHostSteps(c.windowsHost)
	}
	return &local
}
