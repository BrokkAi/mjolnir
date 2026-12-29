// Port of mj-targets/src/targets/recovery.rs.

package targets

import (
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

// TargetRecoveryPlan describes recovery for a session's own container.
// A host crash can leave it present but stopped. Inspect the engine state
// before entering it because a failed exec alone cannot prove that state.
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
	var args []string
	switch endpoint.Engine {
	case "podman":
		args = []string{"container", "ls", "--all", "--no-trunc", "--format", "json"}
	case "docker":
		args = []string{"container", "ls", "--all", "--no-trunc", "--format", "{{.ID}} {{.Names}}"}
	case "container":
		return nil
	case core.MicrovmEngine:
		args = []string{"container", "exists", endpoint.ContainerID}
	default:
		panic("unknown container engine")
	}
	return &core.TargetRecoveryPlan{
		Endpoint:     endpoint,
		Exists:       recoveryCommand(endpoint, "check for", args...),
		SessionID:    ownerID,
		ContainerKey: containerRecoveryKey(endpoint),
	}
}

func recoveryCommand(endpoint core.ContainerEndpoint, action string, args ...string) core.CommandSpec {
	subject := "Mjolnir session container"
	switch endpoint.Engine {
	case "docker":
		subject = "Mjolnir Docker session container"
	case core.MicrovmEngine:
		subject = "remote Mjolnir session sandbox"
	}
	return endpoint.HostCommand(core.SshTrafficClassControl,
		core.EngineCommand(endpoint.Engine, args).WithPurpose(action+" "+subject))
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
	var missing bool
	var err error
	switch check {
	case CheckRetention:
		var observed *recoveryObservation
		observed, err = observeRecoveryTarget(executor, p.plan)
		missing = observed == nil
	case CheckBeforeExec:
		var state ContainerState
		state, err = p.stateWithProbe(executor, true)
		missing = state == ContainerStateMissing || state == ContainerStateRemovalInterrupted
		if err == nil && !missing && state != ContainerStateRunning {
			return 0, errors.New("the session container is not running. Start the owning session before trying again")
		}
	case StartIfStopped:
		var outcome core.TargetRecoveryOutcome
		outcome, err = EnsureRecoveryTargetRunning(executor, p.plan)
		missing = outcome == core.TargetRecoveryOutcomeMissing
	default:
		panic("unknown container check")
	}
	switch {
	case errors.Is(err, errContainerUnreachable):
		return TargetAvailabilityUnreachable, nil
	case errors.Is(err, ErrContainerRemovalInterrupted):
		return TargetAvailabilityMissing, nil
	case err != nil:
		return 0, err
	case missing:
		return TargetAvailabilityMissing, nil
	default:
		return TargetAvailabilityReachable, nil
	}
}

// ConfirmedMissing needs only negative evidence. A failed checkout read
// must not wait for a recovery lock or an inspection of a present target.
func (p *ParkedContainer) ConfirmedMissing(executor core.CommandExecutor) (bool, error) {
	if p.plan == nil {
		state, err := p.appleContainerState(executor)
		return err == nil && state == ContainerStateMissing, err
	}
	row, err := findRecoveryTarget(executor, p.plan)
	if errors.Is(err, ErrContainerRemovalInterrupted) {
		return true, nil
	}
	return row == nil && err == nil, err
}

// StateWithoutExec checks ownership and engine state without entering a
// running container. Resume preflight needs only evidence of retention.
func (p *ParkedContainer) StateWithoutExec(executor core.CommandExecutor) (ContainerState, error) {
	return p.stateWithProbe(executor, false)
}

// State inspects the container without starting it. It serializes behind any
// in-flight recovery of the same container so callers do not observe the
// transient states of stale-container reconciliation. A container whose stop
// was interrupted counts as stopped: Start finishes the stop. As with any
// stopped container, the caller may start it only while it owns the session's
// lifecycle, which excludes a stop by Mjolnir that is still running.
func (p *ParkedContainer) State(executor core.CommandExecutor) (ContainerState, error) {
	return p.stateWithProbe(executor, p.endpoint.Engine == "podman")
}

func (p *ParkedContainer) stateWithProbe(executor core.CommandExecutor, probe bool) (ContainerState, error) {
	state, err := p.checkState(executor, probe, false)
	if errors.Is(err, ErrContainerNeedsRecovery) {
		// Start reconciles an interrupted stop for admitted callers.
		return ContainerStateStopped, nil
	}
	return state, err
}

// PrepareForWorkerStaging may start a cleanly stopped owned container.
// Keep inspection and start under the same recovery lock. Finishing a
// stop or reconciling stale state requires admission.
func (p *ParkedContainer) PrepareForWorkerStaging(executor core.CommandExecutor, mayStart bool) (ContainerState, error) {
	return p.checkState(executor, p.endpoint.Engine == "podman", mayStart)
}

func (p *ParkedContainer) checkState(executor core.CommandExecutor, probe, mayStart bool) (ContainerState, error) {
	if p.plan == nil {
		return p.appleContainerState(executor)
	}
	unlock, err := acquireContainerRecoveryLock(recoveryLockKey(p.plan), executor)
	if err != nil {
		return 0, err
	}
	defer unlock()
	observed, err := observeRecoveryTarget(executor, p.plan)
	switch {
	case errors.Is(err, ErrContainerRemovalInterrupted):
		return ContainerStateRemovalInterrupted, nil
	case err != nil:
		return 0, err
	case observed == nil:
		return ContainerStateMissing, nil
	}
	state, err := observed.runtimeState(executor, probe)
	if err != nil {
		return 0, err
	}
	if state == recoveryInspectRunning {
		return ContainerStateRunning, nil
	}
	if state != recoveryInspectStopped {
		return 0, ErrContainerNeedsRecovery
	}
	if !mayStart {
		return ContainerStateStopped, nil
	}
	if _, err := observed.startStopped(executor, p.plan); err != nil {
		return 0, err
	}
	return ContainerStateRunning, nil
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

// ErrContainerNeedsRecovery requires the session owner to finish a Podman
// stop or reconcile a stale running state before staging can continue.
var ErrContainerNeedsRecovery = errors.New("the container needs recovery before worker preparation")

var ErrContainerStopping = errors.New("the container is stopping. Wait for it to stop and try again")

// recoveryInspectState distinguishes a cleanly stopped container from one
// whose engine database still says "running" after conmon died without writing
// an exit file.
type recoveryInspectState int

const (
	recoveryInspectStopped recoveryInspectState = iota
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
// reconciles the state with a Podman stop first. The caller owns the session's lifecycle,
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
	observed, err := observeRecoveryTarget(executor, plan)
	if err != nil {
		return 0, err
	}
	if observed == nil {
		return core.TargetRecoveryOutcomeMissing, nil
	}
	podman := observed.Engine == "podman"
	state, err := observed.runtimeState(executor, podman)
	if err != nil {
		return 0, err
	}
	switch state {
	case recoveryInspectRunning:
		return core.TargetRecoveryOutcomeAlreadyRunning, nil
	case recoveryInspectStaleRunning, recoveryInspectStopping:
		if err := observed.reconcileStaleRunningTarget(executor, plan); err != nil {
			return 0, err
		}
	case recoveryInspectStopped:
	}
	return observed.startStopped(executor, plan)
}

func (o *recoveryObservation) startStopped(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) (core.TargetRecoveryOutcome, error) {
	start := recoveryCommand(o.ContainerEndpoint, "start stopped", "start", o.ContainerID)
	output, err := executor.Execute(&start)
	if err != nil {
		return 0, err
	}
	if _, err := core.CheckedCommandOutput(&start, output); err != nil {
		return 0, fmt.Errorf("start confirmed stopped container session target: %w", err)
	}
	after, err := inspectRecoveryTarget(executor, plan, o.ContainerID)
	if err != nil {
		return 0, fmt.Errorf("verify container session target after starting it: %w", err)
	}
	if after.status != "running" {
		return 0, fmt.Errorf("container session target reported %s after start", core.RustDebugString(after.status))
	}
	if o.Engine == "podman" {
		probed, err := after.probe(executor)
		if err != nil {
			return 0, fmt.Errorf("verify container session target after starting it: %w", err)
		}
		if probed != recoveryInspectRunning {
			return 0, errors.New("container session target reported running after start but is not accepting exec")
		}
	}
	return core.TargetRecoveryOutcomeStarted, nil
}

func (o *recoveryObservation) runtimeState(executor core.CommandExecutor, probe bool) (recoveryInspectState, error) {
	// Every other engine finishes a stop by itself.
	if o.status == "stopping" && o.Engine == "podman" {
		return recoveryInspectStopping, nil
	}
	switch o.status {
	case "running":
		if !probe {
			return recoveryInspectRunning, nil
		}
		return o.probe(executor)
	case "created", "initialized", "stopped", "exited":
		return recoveryInspectStopped, nil
	case "paused", "removing", "stopping", "unknown":
		return 0, fmt.Errorf("refusing to start container session target in %s state", core.RustDebugString(o.status))
	}
	return 0, fmt.Errorf("container session target reported unexpected state %s", core.RustDebugString(o.status))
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

func (o *recoveryObservation) probe(executor core.CommandExecutor) (recoveryInspectState, error) {
	args := []string{"true"}
	if o.Engine == "podman" {
		args = []string{"sh", "-c", ":"}
	}
	probe := o.ExecCommand(core.SshTrafficClassControl, args).WithPurpose("probe running Mjolnir session container")
	output, err := executor.Execute(&probe)
	if err != nil {
		return 0, fmt.Errorf("probe running container session target: %w", err)
	}
	if output.Status == 0 {
		return recoveryInspectRunning, nil
	}
	if o.Engine == "podman" && isOciContainerNotRunning(core.LossyUTF8(output.Stderr)) {
		return recoveryInspectStaleRunning, nil
	}
	if _, err := core.CheckedCommandOutput(&probe, output); err != nil {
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
func (o *recoveryObservation) reconcileStaleRunningTarget(executor core.CommandExecutor, plan *core.TargetRecoveryPlan) error {
	stop := recoveryCommand(o.ContainerEndpoint, "stop stale", "stop", "--time", "0", o.ContainerID)
	stopOutput, err := executor.Execute(&stop)
	if err != nil {
		return fmt.Errorf("stop stale running container session target: %w", err)
	}
	afterStop, err := inspectRecoveryTarget(executor, plan, o.ContainerID)
	if err != nil {
		if _, stopErr := core.CheckedCommandOutput(&stop, stopOutput); stopErr != nil {
			return fmt.Errorf("stop stale running container session target: %w (re-inspect: %v)", stopErr, err)
		}
		return fmt.Errorf("verify container session target after stopping stale state: %w", err)
	}
	switch afterStop.status {
	case "created", "initialized", "stopped", "exited":
		if stopOutput.Status != 0 {
			slog.Warn("reconciled stale running container before start",
				"session_id", plan.SessionID, "status", stopOutput.Status,
				"stderr", strings.TrimSpace(core.LossyUTF8(stopOutput.Stderr)))
		}
		return nil
	case "paused", "removing", "stopping", "unknown":
		return fmt.Errorf("refusing to start container session target in %s state", core.RustDebugString(afterStop.status))
	default:
		if _, stopErr := core.CheckedCommandOutput(&stop, stopOutput); stopErr != nil {
			return fmt.Errorf("stop stale running container session target (still %s): %w", core.RustDebugString(afterStop.status), stopErr)
		}
		return fmt.Errorf("stale container session target still reported %s after stop", core.RustDebugString(afterStop.status))
	}
}
