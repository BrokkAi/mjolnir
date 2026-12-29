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
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// What probing one machine found.
type MachineProbe struct {
	MachineID core.MachineID
	// The machine as it was probed. What was found describes this host
	// only, so it is applied only while the configuration still names the
	// machine unchanged.
	Machine core.Machine
	// HostOS is the operating system the host answered as. It differs from
	// Machine's only when a host recorded as POSIX answered as Windows; the
	// runtimes found are on EffectiveMachine.
	HostOS  core.SshHostOs
	Outcome MachineProbeOutcome
}

//sumtype:decl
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

// WithMachineSettings applies the saved machine settings to host capabilities.
// It reports whether the workspace directory ruled out an otherwise usable Bare runtime.
// Use it only while the configuration still matches the probed machine.
func (p MachineProbe) WithMachineSettings() (MachineProbe, bool) {
	machine, ssh := p.EffectiveMachine().(core.MachineSsh)
	answered, ok := p.Outcome.(MachineProbeOutcomeAnswered)
	if !ssh || !ok {
		return p, false
	}
	for i, runtime := range answered.Value {
		if runtime.Kind != RuntimeKindBare || !runtime.Usable() {
			continue
		}
		if check, invalid := workspacePrefixCheck(p.MachineID, machine); invalid {
			answered.Value = slices.Clone(answered.Value)
			answered.Value[i] = runtimeProbeFromCheck(RuntimeKindBare, check)
			p.Outcome = answered
			return p, true
		}
		break
	}
	return p, false
}

// EffectiveMachine is Machine with the operating system the host answered
// as. Machine itself stays the machine as asked, for stale-answer checks.
func (p MachineProbe) EffectiveMachine() core.Machine {
	if m, ok := p.Machine.(core.MachineSsh); ok && p.HostOS.IsWindows() {
		m.SSH.Os = p.HostOS
		return m
	}
	return p.Machine
}

// The usable runtimes, as configuration entries under the ids they
// would like.
func (m *MachineProbe) Runtimes() []MachineRuntime {
	runtimes := []MachineRuntime{}
	for runtime := range m.Usable() {
		if id, target, ok := machineRuntime(string(m.MachineID), m.EffectiveMachine(), runtime.Kind); ok {
			runtimes = append(runtimes, MachineRuntime{ID: id, Target: target})
		}
	}
	return runtimes
}

// The runtimes the machine answered it can run.
func (m *MachineProbe) Usable() iter.Seq[*RuntimeProbe] {
	return func(yield func(*RuntimeProbe) bool) {
		found := m.found()
		for index := range found {
			if found[index].Usable() && !yield(&found[index]) {
				return
			}
		}
	}
}

// The runtimes the machine answered it cannot run, with why.
func (m *MachineProbe) Rejected() iter.Seq[*RuntimeProbe] {
	return func(yield func(*RuntimeProbe) bool) {
		found := m.found()
		for index := range found {
			if !found[index].Usable() && !yield(&found[index]) {
				return
			}
		}
	}
}

func (m *MachineProbe) found() []RuntimeProbe {
	if answered, ok := m.Outcome.(MachineProbeOutcomeAnswered); ok {
		return answered.Value
	}
	return nil
}

// Probe the runtimes `machine` can run. `None` for this machine, whose
// runtimes the local discovery finds.
func ProbeMachine(machineID core.MachineID, machine core.Machine, executor core.CommandExecutor) (MachineProbe, bool) {
	probe := MachineProbe{MachineID: machineID, Machine: machine}
	switch machine := machine.(type) {
	case core.MachineLocal:
		return MachineProbe{}, false
	// Retired definitions never advertise a new runtime.
	case core.MachineAwsEc2:
		return MachineProbe{}, false
	case core.MachineSsh:
		probe.HostOS = machine.SSH.Os
		probe.Outcome = probe.probeSSHMachine(&machine.SSH, executor)
	default:
		panic(fmt.Sprintf("unknown machine %T", machine))
	}
	return probe, true
}

// MachineEntry is a machine under its id (Rust's tuple `(MachineId, Machine)`).
type MachineEntry struct {
	ID      core.MachineID
	Machine core.Machine
}

// Probe several machines at once. Each one is a separate host with its own
// timeouts, so a host that does not answer delays only its own result.
func ProbeMachines(machines []MachineEntry, executor core.CommandExecutor) []MachineProbe {
	type probed struct {
		probe MachineProbe
		found bool
	}
	handles := make([]scopedJoinHandle[probed], len(machines))
	for index, entry := range machines {
		handles[index] = spawnScoped(func() probed {
			probe, found := ProbeMachine(entry.ID, entry.Machine, executor)
			return probed{probe, found}
		})
	}
	probes := []MachineProbe{}
	for _, handle := range handles {
		if result := join(handle); result.found {
			probes = append(probes, result.probe)
		}
	}
	return probes
}

// The markers the machine probe frames each result with. They differ from
// the Podman script's, which runs inside this one as a single probe.
var machineProbeFrames = targets.ProbeFrames{
	Begin:  "__mj_machine_begin__",
	End:    "__mj_machine_end__",
	Status: "__mj_machine_status__",
}

type probePlatform int

const (
	probePlatformAny probePlatform = iota
	probePlatformLinux
	probePlatformAppleSilicon
)

// machineProbeCommand is one command of the batch with the platform that
// decides whether it runs (Rust's tuple `(String, ProbePlatform)`).
type machineProbeCommand struct {
	command  string
	platform probePlatform
}

// Commands for one SSH batch, built from the same constants as the runtime checks.
func machineProbeCommands() []machineProbeCommand {
	line := func(args ...string) string {
		return core.RemoteCommandLine(args)
	}
	return []machineProbeCommand{
		{line(targets.PreflightPlatformProbe[:]...), probePlatformAny},
		{line("sh", "-c", targets.SSHPodmanPreflightScript), probePlatformLinux},
		{line(targets.DockerServerInfo[:]...), probePlatformAny},
		{line(targets.AppleContainerMacosProbe[:]...), probePlatformAppleSilicon},
		{line(targets.AppleContainerVersionProbe[:]...), probePlatformAppleSilicon},
		{line(targets.AppleContainerStatusProbe[:]...), probePlatformAppleSilicon},
	}
}

// One shell script that runs each command as the remote login shell would
// and prints its stdout, stderr and status between markers. Each command
// reads no input, so a probe that waits on stdin cannot stall the rest. The
// Apple container commands run only where `uname -sm` reports an
// Apple-silicon Mac: another host has no `container` command to ask about.
func machineProbeScript(commands []machineProbeCommand) string {
	frames := machineProbeFrames
	script := strings.NewReplacer(
		"{begin}", frames.Begin,
		"{end}", frames.End,
		"{status}", frames.Status,
	).Replace(`exec 3>&1
probe() {
    name=$1
    shift
    printf '{begin} %s.stderr\n' "$name"
    out=$("$@" 2>&3 </dev/null)
    status=$?
    printf '\n{end}\n'
    printf '{begin} %s.stdout\n%s\n{end}\n' "$name" "$out"
    printf '{status} %s %s\n' "$name" "$status"
}
`)
	var builder strings.Builder
	builder.WriteString(script)
	for index, command := range commands {
		guard := ""
		switch command.platform {
		case probePlatformAny:
		case probePlatformLinux:
			guard = `[ "$linux" = yes ] && `
		case probePlatformAppleSilicon:
			guard = `[ "$apple" = yes ] && `
		}
		fmt.Fprintf(&builder, "%sprobe %d sh -c %s\n", guard, index, core.PosixQuote(command.command))
		if index == 0 {
			builder.WriteString(`apple=no
linux=no
set -f
set -- $out
case "$status:$#:$1:$2" in
    0:2:Linux:*) linux=yes ;;
    0:2:Darwin:arm64|0:2:Darwin:aarch64) apple=yes ;;
esac
`)
		}
	}
	builder.WriteString("exit 0\n")
	return builder.String()
}

// Answers the runtime checks' SSH commands from one recorded batch. A
// command the batch did not record is an error, so a check that starts
// sending something new fails visibly instead of being judged on nothing.
type recordedMachine struct {
	core.CommandExecutorDefaults
	answers map[string]core.CommandOutput
	// Why the batch itself did not run, handed to the connectivity check.
	failure   error
	sshStatus int
}

// Rust: `CommandExecutor::pause_deadline`.
func (r *recordedMachine) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (r *recordedMachine) CancellationRequestedWithoutDeadline() bool {
	return r.CancellationRequested()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (r *recordedMachine) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (r *recordedMachine) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return r.ExecuteWithStdin(command, input)
}

// Rust: `CommandExecutor::execute`.
func (r *recordedMachine) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if r.failure != nil {
		err := r.failure
		r.failure = nil
		return core.CommandOutput{}, err
	}
	if command.Program != "ssh" {
		return core.CommandOutput{}, fmt.Errorf("the machine probe cannot answer `%s`", command.Program)
	}
	if len(command.Args) == 0 {
		return core.CommandOutput{}, errors.New("an SSH command names its remote command last")
	}
	remote := command.Args[len(command.Args)-1]
	answer, ok := r.answers[remote]
	if !ok {
		return core.CommandOutput{}, fmt.Errorf("the machine probe did not run `%s`", remote)
	}
	return core.CommandOutput{Status: answer.Status, Stdout: slices.Clone(answer.Stdout), Stderr: slices.Clone(answer.Stderr)}, nil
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
func recordMachine(target *core.SshTarget, executor core.CommandExecutor) *recordedMachine {
	commands := machineProbeCommands()
	batch := core.SSHValidationCommand(
		target,
		[]string{"sh", "-c", machineProbeScript(commands)},
		"check what the machine can run",
	)
	connected := core.JoinRemoteCommand([]string{"true"})
	output, err := executor.Execute(&batch)
	switch {
	case err != nil:
		return &recordedMachine{answers: map[string]core.CommandOutput{}, failure: err}
	case output.Status != 0:
		return &recordedMachine{answers: map[string]core.CommandOutput{connected: output}, sshStatus: output.Status}
	}
	found := targets.ParseFramedProbes(output.Stdout, machineProbeFrames)
	answers := map[string]core.CommandOutput{}
	for index, command := range commands {
		if answer, ok := found[strconv.Itoa(index)]; ok {
			answers[command.command] = answer
			delete(found, strconv.Itoa(index))
		}
	}
	answers[connected] = core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}
	return &recordedMachine{answers: answers}
}

// Connectivity first: a runtime probe on a host that does not answer would
// report a runtime problem the user does not have.
func (p *MachineProbe) probeSSHMachine(ssh *core.SshConnection, executor core.CommandExecutor) MachineProbeOutcome {
	target := core.SshTargetFromSshConnection(ssh)
	if ssh.Os.IsWindows() {
		platform, err := targets.DetectSSHPlatform(executor, &target)
		if err != nil {
			detail := alternate(err)
			failure := classifySSHStderr(detail)
			if isCommandTimedOut(err) || core.IsProgramNotFound(err) {
				return MachineProbeOutcomeUnreachable{Detail: detail, Remediation: sshLaunchFailureRemediation(err, &target), AnsweredNothing: isCommandTimedOut(err)}
			}
			return MachineProbeOutcomeUnreachable{Detail: detail, Remediation: sshFailureRemediation(failure, detail, &target), AnsweredNothing: failure == sshFailureUnreachable}
		}
		return windowsMachineAnswer(target.Destination, platform)
	}
	recorded := recordMachine(&target, executor)
	var platform targets.TargetPlatform
	var platformErr error
	if recorded.failure == nil {
		platform, platformErr = machinesProbePlatform(&target, recorded)
		platform, platformErr = targets.ResolvePOSIXPlatform(executor, &target, recorded.sshStatus, platform, platformErr)
		if platformErr == nil && platform.Os == targets.TargetOsWindows {
			p.HostOS = core.SshHostOsWindows
			return windowsMachineAnswer(target.Destination, platform)
		}
	}
	// The batch's deadline expiring says only that the check did not finish:
	// SSH may still have been connecting (a configured `ConnectTimeout` beats
	// the probe's) or a runtime command may have hung. Replayed as the
	// `ssh true` result it would read as a host that answered nothing.
	var timedOut *core.CommandTimedOut
	if recorded.failure != nil && errors.As(recorded.failure, &timedOut) {
		destination := target.Destination
		seconds := uint64(timedOut.Timeout / time.Second)
		return MachineProbeOutcomeUnreachable{
			Detail: l10n.Count(seconds,
				"Checking what %s can run did not finish within %d second.",
				"Checking what %s can run did not finish within %d seconds.",
				destination, seconds,
			),
			Remediation: l10n.F(
				"Run `ssh %s true`. If it hangs or fails, fix the connection; if it succeeds, a runtime command on %s is hanging.",
				destination, destination,
			),
			AnsweredNothing: false,
		}
	}
	if failed, ok := SSHConnectivity(&target, recorded).(SshConnectivityFailed); ok {
		return MachineProbeOutcomeUnreachable{
			Detail:          failed.Detail,
			Remediation:     failed.Remediation,
			AnsweredNothing: failed.AnsweredNothing,
		}
	}
	destination := target.Destination
	var bare RuntimeProbe
	if platformErr == nil {
		bare = readyBare(destination, platform)
	} else {
		remediation := l10n.T("Mjolnir workers run on Linux and macOS, on x86_64 or arm64.")
		bare = RuntimeProbe{
			Kind:        RuntimeKindBare,
			Status:      CheckStatusUnsupported,
			Detail:      alternate(platformErr),
			Remediation: &remediation,
		}
	}
	var podman RuntimeProbe
	if platformErr == nil && platform.Os == targets.TargetOsDarwin {
		podman = RuntimeProbe{
			Kind:   RuntimeKindPodman,
			Status: CheckStatusUnsupported,
			Detail: l10n.T(targets.PodmanUnsupportedOnMacosMessage),
		}
	} else if preflight, err := targets.VerifySSHPodman(&target, recorded); err == nil {
		podman = RuntimeProbe{
			Kind:   RuntimeKindPodman,
			Status: CheckStatusReady,
			Detail: l10n.F("Rootless Podman %s is available.", preflight.Version),
		}
	} else {
		detail, remediation := SSHPodmanFailure(destination, err)
		podman = RuntimeProbe{
			Kind:        RuntimeKindPodman,
			Status:      CheckStatusFixable,
			Detail:      detail,
			Remediation: &remediation,
		}
	}
	var docker RuntimeProbe
	if preflight, err := targets.VerifySSHDocker(&target, recorded); err == nil {
		docker = RuntimeProbe{
			Kind:   RuntimeKindDocker,
			Status: CheckStatusReady,
			Detail: l10n.F("Docker %s is available.", preflight.Version),
		}
	} else {
		remediation := SSHDockerFailureRemediation(destination)
		docker = RuntimeProbe{
			Kind:        RuntimeKindDocker,
			Status:      CheckStatusFixable,
			Detail:      alternate(err),
			Remediation: &remediation,
		}
	}
	var observation async.Result[targets.AppleContainerObservation]
	if platformErr == nil {
		observed, err := targets.ObserveSSHAppleContainerOnPlatform(&target, platform, recorded)
		observation = async.Result[targets.AppleContainerObservation]{Value: observed, Err: err}
	} else {
		observation = async.Result[targets.AppleContainerObservation]{Value: targets.AppleContainerObservation{
			Kind:   targets.AppleContainerObservationUnsupportedPlatform,
			Detail: alternate(platformErr),
		}}
	}
	appleContainer := runtimeProbeFromCheck(
		RuntimeKindAppleContainer,
		appleContainerObservationCheck("runtime.ssh-apple-container", l10n.T("Remote Apple container runtime"), observation),
	)
	return MachineProbeOutcomeAnswered{Value: []RuntimeProbe{bare, podman, docker, appleContainer}}
}

func readyBare(destination string, platform targets.TargetPlatform) RuntimeProbe {
	var system string
	switch platform.Os {
	case targets.TargetOsLinux:
		system = "Linux"
	case targets.TargetOsDarwin:
		system = "macOS"
	case targets.TargetOsWindows:
		system = "Windows"
	}
	return RuntimeProbe{
		Kind:   RuntimeKindBare,
		Status: CheckStatusReady,
		Detail: l10n.F("%s runs %s on %s, which the Mjolnir worker supports.", destination, system, platform.Architecture),
	}
}

func windowsMachineAnswer(destination string, platform targets.TargetPlatform) MachineProbeOutcomeAnswered {
	probes := []RuntimeProbe{readyBare(destination, platform)}
	for _, kind := range []RuntimeKind{RuntimeKindPodman, RuntimeKindDocker, RuntimeKindAppleContainer} {
		probes = append(probes, RuntimeProbe{Kind: kind, Status: CheckStatusUnsupported, Detail: l10n.T("A Windows machine runs only a bare harness.")})
	}
	return MachineProbeOutcomeAnswered{Value: probes}
}

// The platform the host reports, which decides whether a worker can run on
// it directly.
func machinesProbePlatform(target *core.SshTarget, executor core.CommandExecutor) (targets.TargetPlatform, error) {
	command := core.SSHValidationCommand(target, targets.PreflightPlatformProbe[:], "detect machine platform")
	output, err := executor.Execute(&command)
	if err != nil {
		return targets.TargetPlatform{}, err
	}
	if output.Status != 0 {
		return targets.TargetPlatform{}, l10n.Errorf(
			"`uname -sm` on %s exited with status %d: %s",
			target.Destination, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)),
		)
	}
	reported := core.LossyUTF8(output.Stdout)
	platform, err := targets.TargetPlatformParse(reported)
	if err != nil {
		return targets.TargetPlatform{}, l10n.Errorf("%s reported %s: %w", target.Destination, core.RustDebugString(strings.TrimSpace(reported)), err)
	}
	return platform, nil
}

// One runtime on `machine` as a configuration entry, under the id it would
// like: the bare runtime takes the machine's own id, and a container
// runtime adds its engine.
func machineRuntime(machineID string, machine core.Machine, kind RuntimeKind) (string, core.TargetTemplate, bool) {
	container := func() core.ContainerTemplate {
		template := defaultContainerTemplate(client.DefaultImage)
		// In memory a container runtime carries its machine's cache settings.
		if cache := machine.BuildCache(); cache != nil {
			cloned := *cache
			template.BuildCache = &cloned
		}
		return template
	}
	var target core.TargetTemplate
	switch machine := machine.(type) {
	case core.MachineSsh:
		switch kind {
		case RuntimeKindBare:
			target = core.TargetTemplateSshBare{
				SSH:             cloneSSHConnection(machine.SSH),
				Permissions:     core.PermissionModeGuardian,
				WorkspacePrefix: machine.WorkspacePrefix,
			}
		case RuntimeKindPodman:
			target = core.TargetTemplateSshPodman{SSH: cloneSSHConnection(machine.SSH), ContainerTemplate: container()}
		case RuntimeKindDocker:
			target = core.TargetTemplateSshDocker{SSH: cloneSSHConnection(machine.SSH), ContainerTemplate: container()}
		case RuntimeKindAppleContainer:
			target = core.TargetTemplateSshAppleContainer{SSH: cloneSSHConnection(machine.SSH), ContainerTemplate: container()}
		default:
			return "", nil, false
		}
	case core.MachineAwsEc2:
		if kind != RuntimeKindBare {
			return "", nil, false
		}
		target = core.TargetTemplateAwsEc2{
			AWSProfile:            machine.AWSProfile,
			Region:                machine.Region,
			LaunchTemplate:        machine.LaunchTemplate,
			LaunchTemplateVersion: machine.LaunchTemplateVersion,
			SSHUser:               machine.SSHUser,
			AddressSource:         machine.AddressSource,
			IdentityFile:          machine.IdentityFile,
			SSHArgs:               slices.Clone(machine.SSHArgs),
		}
	default:
		return "", nil, false
	}
	var id string
	switch kind {
	case RuntimeKindBare:
		id = machineID
	case RuntimeKindPodman:
		id = engineRuntimeID(machineID, "podman")
	case RuntimeKindDocker:
		id = engineRuntimeID(machineID, "docker")
	case RuntimeKindAppleContainer:
		id = engineRuntimeID(machineID, "apple-container")
	}
	return id, target, true
}

// `<machine>-<engine>`, shortened to the 64 bytes an id may have.
func engineRuntimeID(machineID string, engine string) string {
	suffix := "-" + engine
	prefix := []rune(machineID)
	if keep := 64 - len(suffix); len(prefix) > keep {
		prefix = prefix[:keep]
	}
	return string(prefix) + suffix
}

// Add each runtime kind `probes` found that its machine does not run yet,
// under the configuration file's lock. A runtime switched off with
// `enabled = false` is still configured, so its kind is never added again.
// A machine that changed or was removed while it was probed is left as it
// is now. Returns the runtimes added, by machine, and the machines it
// recorded as Windows hosts, in id order; the file is not touched when there
// are none. A refused OS change is reported on that probe alone.
func AddMachineRuntimes(configPath string, probes []MachineProbe, cancelled func() bool) (added map[core.MachineID]map[string]core.TargetTemplate, recordedWindows []core.MachineID, err error) {
	if cancelled() {
		return nil, nil, l10n.Errorf("machine runtime detection cancelled")
	}
	existing, err := core.ConfigLoadFrom(configPath)
	if err != nil {
		return nil, nil, err
	}
	// A check with nothing to save needs only read access. Recompute any
	// changes under the lock, including refusals specific to that snapshot.
	preview := slices.Clone(probes)
	added, recordedWindows = applyMachineProbes(&existing, preview)
	if len(added) == 0 && len(recordedWindows) == 0 {
		copy(probes, preview)
		return added, nil, nil
	}
	unchanged := errors.New("no machine changes")
	var committed []MachineProbe
	_, _, err = core.ConfigUpdateToCancellable(configPath, cancelled, func(latest *core.Config) (struct{}, error) {
		committed = slices.Clone(probes)
		added, recordedWindows = applyMachineProbes(latest, committed)
		if len(added) == 0 && len(recordedWindows) == 0 {
			return struct{}{}, unchanged
		}

		return struct{}{}, nil
	})
	if err != nil && !errors.Is(err, unchanged) {
		return nil, nil, err
	}
	copy(probes, committed)
	return added, recordedWindows, nil
}

func applyMachineProbes(latest *core.Config, probes []MachineProbe) (added map[core.MachineID]map[string]core.TargetTemplate, recordedWindows []core.MachineID) {
	added = map[core.MachineID]map[string]core.TargetTemplate{}
	for i, probe := range probes {
		id := probe.MachineID
		promoted := false
		if asked, ok := probe.Machine.(core.MachineSsh); ok && asked.SSH.Os.IsPosix() && probe.HostOS.IsWindows() {
			if !reflect.DeepEqual(latest.Machines[id], asked) {
				continue
			}
			updated, ok, err := latest.WithDetectedWindows(id, asked.SSH)
			if err != nil {
				detail := l10n.Current().Reason(err)
				// The same refusal explains both the missing Bare runtime
				// and any configured container runtime on this machine.
				var rejected []RuntimeProbe
				for _, runtime := range probe.found() {
					rejected = append(rejected, RuntimeProbe{Kind: runtime.Kind, Status: CheckStatusFixable, Detail: detail})
				}
				probes[i].Outcome = MachineProbeOutcomeAnswered{Value: rejected}
				continue
			}
			*latest = updated
			promoted = ok
		}
		if promoted {
			recordedWindows = append(recordedWindows, id)
		}
		configured, _ := probe.WithMachineSettings()
		runtimes := latest.MachineRuntimeAdditions(id, probe.EffectiveMachine(), func(yield func(string, core.TargetTemplate) bool) {
			for _, runtime := range configured.Runtimes() {
				if !yield(runtime.ID, runtime.Target) {
					return
				}
			}
		})
		if len(runtimes) > 0 {
			if latest.Targets == nil {
				latest.Targets = map[string]core.TargetTemplate{}
			}
			maps.Copy(latest.Targets, runtimes)
			added[id] = runtimes
		}
	}
	slices.Sort(recordedWindows)
	return added, recordedWindows
}

// cloneSSHConnection copies an SSH connection so a runtime derived from a
// machine does not share its argument list with the machine.
func cloneSSHConnection(ssh core.SshConnection) core.SshConnection {
	ssh.ExtraArgs = slices.Clone(ssh.ExtraArgs)
	return ssh
}
