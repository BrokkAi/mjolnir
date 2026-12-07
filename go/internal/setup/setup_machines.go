// Port of mj-setup/src/setup/machines.rs.

// The runtimes a machine can run, found by asking the machine.
//
// A machine is only a host: sessions run on its runtimes, so a machine with
// none never appears as a session target. Saving a machine, starting the
// dashboard, and Settings' Detect runtimes both probe the machine
// here and add what it runs. `mj doctor` probes a machine the same way to
// say why it still has no runtime.

package setup

import (
	"io"
	"iter"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// What probing one machine found.
type MachineProbe struct {
	MachineID core.MachineID
	// The machine as it was probed. What was found describes this host
	// only, so it is applied only while the configuration still names the
	// machine unchanged.
	Machine core.Machine
	Outcome MachineProbeOutcome
}

type MachineProbeOutcome interface{ isMachineProbeOutcome() }

// The machine answered: each runtime it could run, usable or not.
type MachineProbeOutcomeAnswered struct {
	Value []RuntimeProbe
}

// The SSH check failed, so nothing is known about what it runs.
type MachineProbeOutcomeUnreachable struct {
	Detail      string
	Remediation string
	// True only when the host answered nothing at all.
	AnsweredNothing bool
}

func (MachineProbeOutcomeAnswered) isMachineProbeOutcome()    {}
func (MachineProbeOutcomeUnreachable) isMachineProbeOutcome() {}

// MachineRuntime is one runtime of a machine as a configuration entry,
// under the id it would like (Rust's tuple `(String, TargetTemplate)`).
type MachineRuntime struct {
	ID     string
	Target core.TargetTemplate
}

// The usable runtimes, as configuration entries under the ids they
// would like.
func (m *MachineProbe) Runtimes() []MachineRuntime {
	panic("unported: mj-setup/src/setup/machines.rs MachineProbe::runtimes")
}

// The runtimes the machine answered it can run.
func (m *MachineProbe) Usable() iter.Seq[*RuntimeProbe] {
	panic("unported: mj-setup/src/setup/machines.rs MachineProbe::usable")
}

// The runtimes the machine answered it cannot run, with why.
func (m *MachineProbe) Rejected() iter.Seq[*RuntimeProbe] {
	panic("unported: mj-setup/src/setup/machines.rs MachineProbe::rejected")
}

func (m *MachineProbe) found() []RuntimeProbe {
	panic("unported: mj-setup/src/setup/machines.rs MachineProbe::found")
}

// Probe the runtimes `machine` can run. `None` for this machine, whose
// runtimes the local discovery finds.
func ProbeMachine(machineID core.MachineID, machine core.Machine, executor core.CommandExecutor) (MachineProbe, bool) {
	panic("unported: mj-setup/src/setup/machines.rs probe_machine")
}

// MachineEntry is a machine under its id (Rust's tuple `(MachineId, Machine)`).
type MachineEntry struct {
	ID      core.MachineID
	Machine core.Machine
}

// Probe several machines at once. Each one is a separate host with its own
// timeouts, so a host that does not answer delays only its own result.
func ProbeMachines(machines []MachineEntry, executor core.CommandExecutor) []MachineProbe {
	panic("unported: mj-setup/src/setup/machines.rs probe_machines")
}

// The markers the machine probe frames each result with. They differ from
// the Podman script's, which runs inside this one as a single probe.
// unported value: ProbeFrames { begin: "__mj_machine_begin__", end: "__mj_machine_end__", status: "__mj_machine_status__", }
var machineProbeFrames targets.ProbeFrames

type probePlatform int

const (
	probePlatformAny probePlatform = iota
	probePlatformLinux
	probePlatformAppleSilicon
)

// Commands for one SSH batch, built from the same constants as the runtime checks.
func machineProbeCommands() []struct {
	V0 string
	V1 probePlatform
} {
	panic("unported: mj-setup/src/setup/machines.rs machine_probe_commands")
}

// One shell script that runs each command as the remote login shell would
// and prints its stdout, stderr and status between markers. Each command
// reads no input, so a probe that waits on stdin cannot stall the rest. The
// Apple container commands run only where `uname -sm` reports an
// Apple-silicon Mac: another host has no `container` command to ask about.
func machineProbeScript(commands []struct {
	V0 string
	V1 probePlatform
}) string {
	panic("unported: mj-setup/src/setup/machines.rs machine_probe_script")
}

// Answers the runtime checks' SSH commands from one recorded batch. A
// command the batch did not record is an error, so a check that starts
// sending something new fails visibly instead of being judged on nothing.
type recordedMachine struct {
	core.CommandExecutorDefaults
	answers map[string]core.CommandOutput
	// Why the batch itself did not run, handed to the connectivity check.
	failure error
}

// Rust: `CommandExecutor::pause_deadline`.
func (r *recordedMachine) PauseDeadline() *core.DeadlinePause {
	panic("unported: mj-setup/src/setup/machines.rs RecordedMachine::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (r *recordedMachine) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-setup/src/setup/machines.rs RecordedMachine::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (r *recordedMachine) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-setup/src/setup/machines.rs RecordedMachine::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (r *recordedMachine) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-setup/src/setup/machines.rs RecordedMachine::execute_with_stdin_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (r *recordedMachine) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-setup/src/setup/machines.rs RecordedMachine::execute")
}

// ExecuteCleanup is the Rust trait default: Execute.
func (r *recordedMachine) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

// ExecuteCleanupWithTimeout is the Rust trait default: ExecuteCleanup.
func (r *recordedMachine) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return r.ExecuteCleanup(command)
}

var _ core.CommandExecutor = (*recordedMachine)(nil)

// Run every runtime check against the host in one SSH call, then judge the
// answers with the checks a launch uses.
func recordMachine(target *core.SshTarget, executor core.CommandExecutor) recordedMachine {
	panic("unported: mj-setup/src/setup/machines.rs record_machine")
}

// Connectivity first: a runtime probe on a host that does not answer would
// report a runtime problem the user does not have.
func probeSSHMachine(ssh *core.SshConnection, executor core.CommandExecutor) MachineProbeOutcome {
	panic("unported: mj-setup/src/setup/machines.rs probe_ssh_machine")
}

// The platform the host reports, which decides whether a worker can run on
// it directly.
func machinesProbePlatform(target *core.SshTarget, executor core.CommandExecutor) (targets.TargetPlatform, error) {
	panic("unported: mj-setup/src/setup/machines.rs probe_platform")
}

// One runtime on `machine` as a configuration entry, under the id it would
// like: the bare runtime takes the machine's own id, and a container
// runtime adds its engine.
func machineRuntime(machineID string, machine core.Machine, kind RuntimeKind) (string, core.TargetTemplate, bool) {
	panic("unported: mj-setup/src/setup/machines.rs machine_runtime")
}

// `<machine>-<engine>`, shortened to the 64 bytes an id may have.
func engineRuntimeID(machineID string, engine string) string {
	panic("unported: mj-setup/src/setup/machines.rs engine_runtime_id")
}

// Add each runtime kind `probes` found that its machine does not run yet,
// under the configuration file's lock. A runtime switched off with
// `enabled = false` is still configured, so its kind is never added again.
// A machine that changed or was removed while it was probed is left as it
// is now. Returns the runtimes added, by machine; the file is not touched
// when there are none.
func AddMachineRuntimes(configPath string, probes []MachineProbe, cancelled func() bool) (map[core.MachineID]map[string]core.TargetTemplate, error) {
	panic("unported: mj-setup/src/setup/machines.rs add_machine_runtimes")
}
