// Port of mj-targets/src/targets/recovery.rs.

package targets

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ProvisionOnLocatorPlan is the clone/bootstrap commands for AWS once the
// exact instance ID and address are known.
func ProvisionOnLocatorPlan(locator *core.TargetsTargetLocator, sessionID string, bundle *core.ProjectBundleSpec, githubToken core.GithubTokenSource) (core.CommandPlan, error) {
	if err := bundle.Validate(); err != nil {
		return core.CommandPlan{}, err
	}
	if err := core.VerifyLocator(locator, sessionID); err != nil {
		return core.CommandPlan{}, err
	}
	if core.IsBorrowed(locator) {
		return core.CommandPlan{}, errors.New("refusing to operate on a target borrowed from another session; act on the owning session instead")
	}
	if locator.Kind != core.TargetsTargetLocatorAwsEc2 {
		return core.CommandPlan{}, errors.New("post-launch provisioning is only required for AWS")
	}
	ssh, workspace := locator.SSH, locator.Workspace
	commands := []core.CommandSpec{
		core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"mkdir", "-p", workspace}).
			WithPurpose("create EC2 session workspace").
			WithStage(core.ProvisionStage{Kind: core.ProvisionStageCloning}),
	}
	commands = append(commands, InstallGitPlan(ExecutionBoundarySsh{SSH: ssh}).Commands...)
	clones, err := CloneCommands(bundle, workspace, githubToken, func(args []string) core.CommandSpec {
		return core.SSHCommandOwned(core.SshTrafficClassBulk, ssh, core.InEnglish(args)).WithWritesPath(workspace)
	})
	if err != nil {
		return core.CommandPlan{}, err
	}
	commands = append(commands, clones...)
	return core.CommandPlan{
		Description: "initialize EC2 session " + sessionID,
		Commands:    commands,
	}, nil
}

// RecoverCheckoutPlan reconstructs repositories without creating or retiring
// their target.
func RecoverCheckoutPlan(
	locator *core.TargetsTargetLocator,
	sessionID string,
	bundle *core.ProjectBundleSpec,
	workspace string,
	githubToken core.GithubTokenSource,
	existingRepositories map[string]struct{},
) (core.CommandPlan, error) {
	if err := bundle.Validate(); err != nil {
		return core.CommandPlan{}, err
	}
	if err := core.VerifyLocator(locator, sessionID); err != nil {
		return core.CommandPlan{}, err
	}
	if core.IsBorrowed(locator) {
		return core.CommandPlan{}, errors.New("recover the owning session's checkout first")
	}
	missing := core.ProjectBundleSpec{Primary: bundle.Primary, Repositories: []core.RepositorySpec{}}
	for _, repository := range bundle.Repositories {
		if _, exists := existingRepositories[repository.Destination]; !exists {
			missing.Repositories = append(missing.Repositories, repository)
		}
	}
	commands, err := CloneCommands(&missing, workspace, githubToken, func(args []string) core.CommandSpec {
		command := core.LocatorCommand(core.SshTrafficClassBulk, locator, core.InEnglishAt(locator, args)).
			WithWritesPathAt(locator, workspace)
		if locator.Kind == core.TargetsTargetLocatorLocalBare {
			command = checkoutStepOnThisMachine(command)
		}
		return command
	})
	if err != nil {
		return core.CommandPlan{}, err
	}
	return core.CommandPlan{Description: "reconstruct missing checkout in staging", Commands: commands}, nil
}

func ReconnectPlan(locator *core.TargetsTargetLocator, sessionID string) (core.CommandPlan, error) {
	return relayProxyPlan(locator, sessionID, core.SshTrafficClassControl)
}

// BulkRelayCommand is the relay connection bulk relay transactions (project
// memory, skills, attachments and live baselines) share, so large frames do
// not queue ahead of Control RPCs.
func BulkRelayCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	plan, err := relayProxyPlan(locator, sessionID, core.SshTrafficClassBulk)
	if err != nil {
		return core.CommandSpec{}, err
	}
	if len(plan.Commands) == 0 {
		return core.CommandSpec{}, errors.New("bulk relay plan is empty")
	}
	return plan.Commands[0], nil
}

// ProjectMemoryRelayCommand is the Bulk relay connection for a
// project-memory transaction.
func ProjectMemoryRelayCommand(locator *core.TargetsTargetLocator, sessionID string) (core.CommandSpec, error) {
	return BulkRelayCommand(locator, sessionID)
}

func relayProxyPlan(locator *core.TargetsTargetLocator, sessionID string, class core.SshTrafficClass) (core.CommandPlan, error) {
	if err := core.VerifyLocator(locator, sessionID); err != nil {
		return core.CommandPlan{}, err
	}
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return core.CommandPlan{}, err
	}
	if windows, ok := WindowsTargetOf(locator); ok {
		return core.CommandPlan{
			Description: "reconnect Mjolnir session " + sessionID,
			Commands: []core.CommandSpec{
				windows.ProxyCommand(class, root).
					WithPurpose("connect to Mjolnir worker").
					WithStage(core.ProvisionStage{Kind: core.ProvisionStageStarting}),
			},
		}, nil
	}
	binary := root + "/hel"
	command := core.LocatorCommand(class, locator, []string{binary, "worker", "proxy", "--root", root}).
		WithPurpose("connect to Mjolnir worker").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageStarting})
	return core.CommandPlan{
		Description: "reconnect Mjolnir session " + sessionID,
		Commands:    []core.CommandSpec{command},
	}, nil
}

// TargetRecoveryPlan describes safe recovery for a container that belongs to
// an active session; nil means no plan. The
// inspect command is deliberately separate from `exec`: a host crash can
// leave the container present but stopped, where `exec` cannot distinguish
// that state from other transport failures.
func TargetRecoveryPlan(locator *core.TargetsTargetLocator, sessionID string) (*core.TargetRecoveryPlan, error) {
	if err := core.VerifyLocator(locator, sessionID); err != nil {
		return nil, err
	}
	// Nothing to recover at the target level for a borrowed worker; the
	// owning session recovers the target. Reporting no plan keeps the child's
	// liveness probe and worker restart working.
	if core.IsBorrowed(locator) {
		return nil, nil
	}
	return containerRecoveryPlan(locator, sessionID), nil
}

// containerRecoveryPlan is the plan for the container that ownerID's label
// names; nil when the target is not a container this plan can inspect.
func containerRecoveryPlan(locator *core.TargetsTargetLocator, ownerID string) *core.TargetRecoveryPlan {
	endpoint, ok := locator.ContainerEndpoint()
	if !ok {
		return nil
	}
	containerID := endpoint.ContainerID
	var exists, inspect, start core.CommandSpec
	var probe, stop *core.CommandSpec
	switch endpoint.Engine {
	case "podman":
		exists = core.NewCommandSpec("sh", []string{
			"-c",
			resourceExistsScript + fmt.Sprintf(`container=$1
session=$2
resource_exists podman container "$container" || exit
[ "$mj_state" = removing ] || exit 0
`+podmanOwnedContainerExists+` || {
    [ "$?" -eq 1 ] && exit %d
    exit 125
}
[ "$mj_state" = removing ] || exit 0
exit %d
`, core.ContainerExistsOwnerMismatch, core.ContainerExistsRemovalInterrupted),
			"mj-podman-exists",
			containerID, ownerID,
		}).
			WithPurpose("check for Mjolnir session container").
			WithWindowsHostSteps(core.HostContainerExists{Engine: "podman", Container: containerID, Session: ownerID})
		inspect = core.NewCommandSpec("podman", []string{"container", "inspect", containerID}).
			WithPurpose("inspect Mjolnir session container")
		probeCmd := core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", ":"}).
			WithPurpose("probe running Mjolnir session container")
		probe = &probeCmd
		stopCmd := endpoint.HostCommand(core.SshTrafficClassControl,
			core.NewCommandSpec("podman", []string{"stop", "--time", "0", containerID}).
				WithPurpose("stop stale Mjolnir session container"))
		stop = &stopCmd
		start = core.NewCommandSpec("podman", []string{"start", containerID}).
			WithPurpose("start stopped Mjolnir session container")
	case "docker":
		exists = core.NewCommandSpec("sh", []string{
			"-c",
			resourceExistsScript + `resource_exists docker container "$1"`,
			"mj-docker-exists",
			containerID,
		}).WithPurpose("check for Mjolnir Docker session container").
			WithWindowsHostSteps(core.HostContainerExists{Engine: "docker", Container: containerID})
		inspect = core.NewCommandSpec("docker", []string{"container", "inspect", containerID}).
			WithPurpose("inspect Mjolnir Docker session container")
		start = core.NewCommandSpec("docker", []string{"start", containerID}).
			WithPurpose("start stopped Mjolnir Docker session container")
	case "container":
		return nil
	case core.MicrovmEngine:
		exists = core.EngineCommand(core.MicrovmEngine, []string{"container", "exists", containerID}).
			WithPurpose("check for remote Mjolnir session sandbox")
		inspect = core.EngineCommand(core.MicrovmEngine, []string{"container", "inspect", containerID}).
			WithPurpose("inspect remote Mjolnir session sandbox")
		start = core.EngineCommand(core.MicrovmEngine, []string{"start", containerID}).
			WithPurpose("start stopped remote Mjolnir session sandbox")
	default:
		panic("unknown container engine")
	}
	exists = endpoint.HostCommand(core.SshTrafficClassControl, exists)
	inspect = endpoint.HostCommand(core.SshTrafficClassControl, inspect)
	start = endpoint.HostCommand(core.SshTrafficClassControl, start)
	return &core.TargetRecoveryPlan{
		Exists:       exists,
		Inspect:      inspect,
		Probe:        probe,
		Stop:         stop,
		Start:        start,
		SessionID:    ownerID,
		ContainerKey: containerRecoveryKey(endpoint),
	}
}

func containerRecoveryKey(endpoint core.ContainerEndpoint) string {
	var b strings.Builder
	b.WriteString(endpoint.Engine)
	b.WriteByte(0)
	if endpoint.SSH != nil {
		b.WriteString(endpoint.SSH.Destination)
		for _, arg := range endpoint.SSH.SSHArgs {
			b.WriteByte(0)
			b.WriteString(arg)
		}
	}
	b.WriteByte(0)
	b.WriteString(endpoint.ContainerID)
	return b.String()
}

func recoveryLockKey(plan *core.TargetRecoveryPlan) string {
	if plan.ContainerKey != "" {
		return plan.ContainerKey
	}
	if plan.SessionID != "" {
		return "session\x00" + plan.SessionID
	}
	return ""
}

type containerRecoveryLockEntry struct {
	ch   chan struct{}
	refs int
}

var (
	containerRecoveryLockMu    sync.Mutex
	containerRecoveryLockTable = map[string]*containerRecoveryLockEntry{}
)

// acquireContainerRecoveryLock serializes target recovery observations and
// transitions per shared container so concurrent wakes or recoveries on the
// same container cannot observe a stale state and stop a freshly restarted one.
func acquireContainerRecoveryLock(key string, executor core.CommandExecutor) (func(), error) {
	if key == "" {
		return func() {}, nil
	}
	if executor.CancellationRequested() {
		return nil, core.OperationCancelled("container recovery cancelled")
	}

	containerRecoveryLockMu.Lock()
	entry := containerRecoveryLockTable[key]
	if entry == nil {
		entry = &containerRecoveryLockEntry{ch: make(chan struct{}, 1)}
		entry.ch <- struct{}{}
		containerRecoveryLockTable[key] = entry
	}
	entry.refs++
	containerRecoveryLockMu.Unlock()

	releaseRef := func() {
		containerRecoveryLockMu.Lock()
		entry.refs--
		if entry.refs == 0 && containerRecoveryLockTable[key] == entry {
			delete(containerRecoveryLockTable, key)
		}
		containerRecoveryLockMu.Unlock()
	}

	select {
	case <-entry.ch:
		return func() {
			entry.ch <- struct{}{}
			releaseRef()
		}, nil
	default:
	}

	pause := executor.PauseDeadline()
	defer pause.End()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if executor.CancellationRequestedWithoutDeadline() {
			releaseRef()
			return nil, core.OperationCancelled("container recovery cancelled")
		}
		select {
		case <-entry.ch:
			if executor.CancellationRequestedWithoutDeadline() {
				entry.ch <- struct{}{}
				releaseRef()
				return nil, core.OperationCancelled("container recovery cancelled")
			}
			return func() {
				entry.ch <- struct{}{}
				releaseRef()
			}, nil
		case <-ticker.C:
		}
	}
}

// ParkedContainer is the container a parked session's worker runs in, its
// own or one it borrows. No worker of it runs while it is parked, so nothing
// else restarts the container when it stops.
type ParkedContainer struct {
	owner    string
	endpoint core.ContainerEndpoint
	// plan is nil for an Apple container, which has no inspection plan.
	plan *core.TargetRecoveryPlan
}

// ParkedContainerOf is the container behind locator; nil for a bare target.
func ParkedContainerOf(locator *core.TargetsTargetLocator, sessionID string) (*ParkedContainer, error) {
	if err := core.VerifyLocator(locator, sessionID); err != nil {
		return nil, err
	}
	endpoint, ok := locator.ContainerEndpoint()
	if !ok {
		return nil, nil
	}
	owner := sessionID
	if locator.BorrowedFrom != nil {
		owner = *locator.BorrowedFrom
	}
	return &ParkedContainer{owner: owner, endpoint: endpoint, plan: containerRecoveryPlan(locator, owner)}, nil
}

// ContainerCheck distinguishes evidence of retention from checks before
// entering a container, with or without permission to start it.
type ContainerCheck int

const (
	CheckRetention ContainerCheck = iota
	CheckBeforeExec
	StartIfStopped
)

// Availability only reports an owned container as reachable.
func (p *ParkedContainer) Availability(executor core.CommandExecutor, check ContainerCheck) (TargetAvailability, error) {
	if p.plan == nil {
		return p.appleContainerAvailability(executor, check)
	}
	presence, err := p.presence(executor)
	if err != nil || presence != TargetAvailabilityReachable {
		return presence, err
	}
	if check != StartIfStopped {
		if _, err := inspectRecoveryTarget(executor, p.plan); err != nil {
			return 0, err
		}
		return TargetAvailabilityReachable, nil
	}
	outcome, err := EnsureRecoveryTargetRunning(executor, p.plan)
	if errors.Is(err, ErrContainerRemovalInterrupted) || outcome == core.TargetRecoveryOutcomeMissing {
		return TargetAvailabilityMissing, nil
	}
	return TargetAvailabilityReachable, err
}

// ConfirmedMissing needs only negative evidence. A failed checkout read
// must not wait for a recovery lock or an inspection of a present target.
func (p *ParkedContainer) ConfirmedMissing(executor core.CommandExecutor) (bool, error) {
	presence, err := p.presence(executor)
	return err == nil && presence == TargetAvailabilityMissing, err
}

// ErrContainerOwnerMismatch means the engine answered but its ownership
// filter excluded the named container.
var ErrContainerOwnerMismatch = errors.New("the container does not belong to this session")

func recoveryTargetExistence(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) (core.CommandOutput, error) {
	output, err := executor.Execute(&plan.Exists)
	if err != nil {
		return output, fmt.Errorf("check whether container session target exists: %w", err)
	}
	if output.Status == core.ContainerExistsOwnerMismatch {
		return output, ErrContainerOwnerMismatch
	}
	return output, nil
}

func (p *ParkedContainer) presence(executor core.CommandExecutor) (TargetAvailability, error) {
	if p.plan == nil {
		return p.appleContainerAvailability(executor, CheckRetention)
	}
	output, err := recoveryTargetExistence(executor, p.plan)
	if err != nil {
		return 0, err
	}
	switch {
	case output.Status == 0:
		return TargetAvailabilityReachable, nil
	case output.Status == 1, output.Status == core.ContainerExistsRemovalInterrupted:
		return TargetAvailabilityMissing, nil
	case output.Status == 125, output.Status == 255 && p.endpoint.SSH != nil:
		return TargetAvailabilityUnreachable, nil
	default:
		return 0, fmt.Errorf("could not confirm retained target availability before Restart (status %d): %s",
			output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
}

// StateWithoutExec checks ownership and engine state without entering a
// running container. Resume preflight needs only evidence of retention.
func (p ParkedContainer) StateWithoutExec(executor core.CommandExecutor) (ContainerState, error) {
	if p.plan != nil {
		plan := *p.plan
		plan.Probe = nil
		p.plan = &plan
	}
	return p.State(executor)
}

// State inspects the container without starting it. It serializes behind any
// in-flight recovery of the same container so callers do not observe the
// transient states of stale-container reconciliation. A container whose stop
// was interrupted counts as stopped: Start finishes the stop. As with any
// stopped container, the caller may start it only while it owns the session's
// lifecycle, which excludes a stop by Mjolnir that is still running.
func (p *ParkedContainer) State(executor core.CommandExecutor) (ContainerState, error) {
	if p.plan == nil {
		return p.appleContainerState(executor)
	}
	unlock, err := acquireContainerRecoveryLock(recoveryLockKey(p.plan), executor)
	if err != nil {
		return 0, err
	}
	defer unlock()
	return recoveryTargetState(executor, p.plan)
}

// Start starts the container when it is stopped.
func (p *ParkedContainer) Start(executor core.CommandExecutor) error {
	if p.plan != nil {
		outcome, err := EnsureRecoveryTargetRunning(executor, p.plan)
		if err == nil && outcome == core.TargetRecoveryOutcomeMissing {
			return errors.New("the container disappeared before it was started")
		}
		return err
	}
	availability, err := p.appleContainerAvailability(executor, StartIfStopped)
	if err == nil && availability != TargetAvailabilityReachable {
		return errors.New("the container became unavailable before it was started")
	}
	return err
}

// ContainerState is what an inspection found.
type ContainerState int

const (
	ContainerStateMissing ContainerState = iota
	// ContainerStateRemovalInterrupted: Podman still lists the container, but
	// its files may be gone.
	ContainerStateRemovalInterrupted
	ContainerStateStopped
	ContainerStateRunning
	// Apple is still stopping the container. It cannot be entered or started.
	ContainerStateStopping
)

var ErrContainerStopping = errors.New("the container is stopping. Wait for it to stop and try again")

// recoveryInspectState distinguishes a cleanly stopped container from one
// whose engine database still says "running" after conmon died without writing
// an exit file.
type recoveryInspectState int

const (
	recoveryInspectMissing recoveryInspectState = iota
	recoveryInspectRemovalInterrupted
	recoveryInspectStopped
	// recoveryInspectStopping is a Podman container whose stop was interrupted
	// or is made by someone else. It never runs again by itself, and Podman
	// refuses to start it until the stop is finished.
	recoveryInspectStopping
	recoveryInspectStaleRunning
	recoveryInspectRunning
)

// ErrContainerRemovalInterrupted reports a container that Mjolnir neither
// starts nor removes by itself. Finishing the removal can lose files, so it
// needs the user's Resume or Destroy.
var ErrContainerRemovalInterrupted = errors.New("the removal of this session's container was interrupted, so files in it may be gone; Mjolnir kept what is left of it")

// EnsureRecoveryTargetRunning starts a confirmed stopped container target
// and verifies it reached `running`. Missing or foreign containers,
// transport failures, and transitional states fail without running the
// start command. When Podman still reports "running" for a container whose
// conmon died prematurely, or "stopping" after an interrupted stop, it
// reconciles the state via Stop first. The caller owns the session's lifecycle,
// so no stop by Mjolnir is still running.
func EnsureRecoveryTargetRunning(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) (core.TargetRecoveryOutcome, error) {
	if plan == nil {
		return core.TargetRecoveryOutcomeNotRequired, nil
	}
	unlock, err := acquireContainerRecoveryLock(recoveryLockKey(plan), executor)
	if err != nil {
		return 0, err
	}
	defer unlock()
	state, err := recoveryTargetDetailedState(executor, plan)
	if err != nil {
		return 0, err
	}
	switch state {
	case recoveryInspectMissing:
		return core.TargetRecoveryOutcomeMissing, nil
	case recoveryInspectRemovalInterrupted:
		return 0, ErrContainerRemovalInterrupted
	case recoveryInspectRunning:
		return core.TargetRecoveryOutcomeAlreadyRunning, nil
	case recoveryInspectStaleRunning, recoveryInspectStopping:
		if err := reconcileStaleRunningTarget(executor, plan); err != nil {
			return 0, err
		}
	case recoveryInspectStopped:
	}
	output, err := executor.Execute(&plan.Start)
	if err != nil {
		return 0, err
	}
	if _, err := core.CheckedCommandOutput(&plan.Start, output); err != nil {
		return 0, fmt.Errorf("start confirmed stopped container session target: %w", err)
	}
	after, err := inspectRecoveryTarget(executor, plan)
	if err != nil {
		return 0, fmt.Errorf("verify container session target after starting it: %w", err)
	}
	if after != "running" {
		return 0, fmt.Errorf("container session target reported %s after start", core.RustDebugString(after))
	}
	if plan.Probe != nil {
		probed, err := probeRecoveryTarget(executor, plan.Probe)
		if err != nil {
			return 0, fmt.Errorf("verify container session target after starting it: %w", err)
		}
		if probed != recoveryInspectRunning {
			return 0, errors.New("container session target reported running after start but is not accepting exec")
		}
	}
	return core.TargetRecoveryOutcomeStarted, nil
}

// recoveryTargetState checks that the container exists and belongs to the
// plan's session, and fails for a state that cannot be started. A stale
// reported-running or a stopping Podman container maps to
// ContainerStateStopped without mutating it so callers decide whether to start
// it.
func recoveryTargetState(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) (ContainerState, error) {
	state, err := recoveryTargetDetailedState(executor, plan)
	if err != nil {
		return 0, err
	}
	switch state {
	case recoveryInspectMissing:
		return ContainerStateMissing, nil
	case recoveryInspectRemovalInterrupted:
		return ContainerStateRemovalInterrupted, nil
	case recoveryInspectRunning:
		return ContainerStateRunning, nil
	default:
		return ContainerStateStopped, nil
	}
}

func recoveryTargetDetailedState(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) (recoveryInspectState, error) {
	existence, err := recoveryTargetExistence(executor, plan)
	if err != nil {
		return 0, err
	}
	switch existence.Status {
	case 0:
	case 1:
		// Podman existence plans report 1 only from a successful engine
		// listing; `podman exists` itself also returns 1 when its rootless
		// runtime is broken (#1708). SSH preserves the remote status.
		return recoveryInspectMissing, nil
	case core.ContainerExistsRemovalInterrupted:
		return recoveryInspectRemovalInterrupted, nil
	default:
		if _, err := core.CheckedCommandOutput(&plan.Exists, existence); err != nil {
			return 0, fmt.Errorf("check whether container session target exists: %w", err)
		}
		panic("unreachable: a successful checked command has status zero")
	}
	status, err := inspectRecoveryTarget(executor, plan)
	if err != nil {
		return 0, err
	}
	// Every other engine finishes a stop by itself.
	if status == "stopping" && plan.Stop != nil {
		return recoveryInspectStopping, nil
	}
	switch status {
	case "running":
		if plan.Probe == nil {
			return recoveryInspectRunning, nil
		}
		return probeRecoveryTarget(executor, plan.Probe)
	case "created", "initialized", "stopped", "exited":
		return recoveryInspectStopped, nil
	case "paused", "removing", "stopping", "unknown":
		return 0, fmt.Errorf("refusing to start container session target in %s state", core.RustDebugString(status))
	}
	return 0, fmt.Errorf("container session target reported unexpected state %s", core.RustDebugString(status))
}

var ociContainerNotRunningPattern = regexp.MustCompile(`^(?i)(?:the\s+)?container\s+(?:[` + "`" + `'"][0-9a-zA-Z_.-]+[` + "`" + `'"]|mj-[0-9a-zA-Z_.-]+|[0-9a-f]{12,64})\s+is not running$`)

// extractPodmanOCIRuntimeMessage extracts the OCI runtime diagnostic from one
// Podman CLI stderr line. Podman's libpod getOCIRuntimeError formats
// "<runtime>: <msg>: OCI runtime error" and cmd/podman's formatError reorders
// it to "Error: OCI runtime error: <runtime>: <msg>". Anchoring to Podman's
// OCI runtime error envelope ensures unrelated SSH or transport diagnostics
// (such as an identity-file path containing "container not running") never
// trigger a destructive Stop.
func extractPodmanOCIRuntimeMessage(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", false
	}
	const ociTag = "OCI runtime error"
	body := strings.TrimPrefix(line, "Error: ")
	var rest string
	switch {
	case strings.HasPrefix(body, ociTag+": "):
		rest = strings.TrimSpace(strings.TrimPrefix(body, ociTag+": "))
		rest = strings.TrimSpace(strings.TrimSuffix(rest, ": "+ociTag))
	case strings.HasSuffix(body, ": "+ociTag):
		rest = strings.TrimSpace(strings.TrimSuffix(body, ": "+ociTag))
	default:
		return "", false
	}
	runtimeName, msg, ok := strings.Cut(rest, ": ")
	if !ok || runtimeName == "" || strings.ContainsAny(runtimeName, " \t") {
		return "", false
	}
	return strings.TrimSpace(msg), true
}

func isOciDeadContainerMessage(msg string) bool {
	lower := strings.ToLower(msg)
	lower = strings.TrimPrefix(lower, "runc ")
	lower = strings.TrimPrefix(lower, "exec failed: ")
	switch lower {
	case "cannot exec in a stopped container",
		"cannot exec in a container that has stopped",
		"cannot exec in a stopped state",
		"container not running":
		return true
	}
	return ociContainerNotRunningPattern.MatchString(msg)
}

// isOciContainerNotRunning reports whether a failed `podman exec` stderr
// carries a Podman OCI runtime diagnostic (crun/runc) proving the container
// process is dead while Podman's DB still reports "running" (for example after
// conmon died without writing an exit file). Generic Podman state errors such
// as "can only create exec sessions on running containers: container state
// improper" and non-OCI SSH/transport errors return false so recovery never
// force-stops a live or paused container.
func isOciContainerNotRunning(stderr string) bool {
	for _, line := range strings.Split(stderr, "\n") {
		msg, ok := extractPodmanOCIRuntimeMessage(line)
		if ok && isOciDeadContainerMessage(msg) {
			return true
		}
	}
	return false
}

func probeRecoveryTarget(executor core.CommandExecutor, probe *core.CommandSpec) (recoveryInspectState, error) {
	output, err := executor.Execute(probe)
	if err != nil {
		return 0, fmt.Errorf("probe running container session target: %w", err)
	}
	if output.Status == 0 {
		return recoveryInspectRunning, nil
	}
	if isOciContainerNotRunning(core.LossyUTF8(output.Stderr)) {
		return recoveryInspectStaleRunning, nil
	}
	if _, err := core.CheckedCommandOutput(probe, output); err != nil {
		return 0, fmt.Errorf("probe running container session target: %w", err)
	}
	panic("unreachable: a successful checked command has status zero")
}

// reconcileStaleRunningTarget runs `podman stop --time 0` to make Podman check
// conmon liveness, clean up stale runtime mounts/network, and transition the
// container out of its stuck "running" or "stopping" state. It keeps the
// container's files. Podman exits nonzero with
// ErrConmonDead ("conmon exited prematurely") even after reconciling the state,
// so the post-stop inspection decides whether Start may proceed.
func reconcileStaleRunningTarget(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) error {
	if plan.Stop == nil {
		return errors.New("container session target reported running but is not running")
	}
	stopOutput, err := executor.Execute(plan.Stop)
	if err != nil {
		return fmt.Errorf("stop stale running container session target: %w", err)
	}
	afterStop, err := inspectRecoveryTarget(executor, plan)
	if err != nil {
		if _, stopErr := core.CheckedCommandOutput(plan.Stop, stopOutput); stopErr != nil {
			return fmt.Errorf("stop stale running container session target: %w (re-inspect: %v)", stopErr, err)
		}
		return fmt.Errorf("verify container session target after stopping stale state: %w", err)
	}
	switch afterStop {
	case "created", "initialized", "stopped", "exited":
		if stopOutput.Status != 0 {
			slog.Warn("reconciled stale running container before start",
				"session_id", plan.SessionID, "status", stopOutput.Status,
				"stderr", strings.TrimSpace(core.LossyUTF8(stopOutput.Stderr)))
		}
		return nil
	case "paused", "removing", "stopping", "unknown":
		return fmt.Errorf("refusing to start container session target in %s state", core.RustDebugString(afterStop))
	default:
		if _, stopErr := core.CheckedCommandOutput(plan.Stop, stopOutput); stopErr != nil {
			return fmt.Errorf("stop stale running container session target (still %s): %w", core.RustDebugString(afterStop), stopErr)
		}
		return fmt.Errorf("stale container session target still reported %s after stop", core.RustDebugString(afterStop))
	}
}

func inspectRecoveryTarget(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) (string, error) {
	output, err := executor.Execute(&plan.Inspect)
	if err != nil {
		return "", err
	}
	output, err = core.CheckedCommandOutput(&plan.Inspect, output)
	if err != nil {
		return "", fmt.Errorf("inspect container session target for recovery: %w", err)
	}
	var values []any
	if err := json.Unmarshal(output.Stdout, &values); err != nil {
		return "", fmt.Errorf("parse container target inspection: %w", err)
	}
	if len(values) != 1 {
		return "", fmt.Errorf("container inspection returned %d targets instead of one", len(values))
	}
	target := values[0]
	labels, _ := recoveryJSONPointer(target, "Config", "Labels").(map[string]any)
	if err := checkContainerOwnership(labels, plan.SessionID); err != nil {
		return "", err
	}
	state, ok := recoveryJSONPointer(target, "State", "Status").(string)
	if !ok {
		return "", errors.New("container session target inspection has no state")
	}
	return state, nil
}

// recoveryJSONPointer is serde_json's Value::pointer over object keys: the value at
// path, or nil when a step is missing or not an object.
func recoveryJSONPointer(value any, path ...string) any {
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value, ok = object[key]
		if !ok {
			return nil
		}
	}
	return value
}
