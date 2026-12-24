// Port of mj-worker/src/worker_runtime/discovery.rs.

// A short-lived harness that discovers configuration without a prompt.

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// DiscoverProfileConfig starts the profile's harness without a prompt and
// reports the models and efforts it offers.
func DiscoverProfileConfig(ctx context.Context, spec core.ProfileProbeSpec) (core.ProfileConfig, error) {
	policy := core.ExecutionPolicyConfiguredApprovals
	// Discovery probes a fresh target before any session launch exists.
	// Resolve the account's login environment first so nvm/Homebrew Node
	// installations and the cache root (`HOME` or `XDG_CACHE_HOME`) are
	// visible to the system-or-managed Node decision.
	environment, err := loginEnvironmentWith(ctx, spec.Environment)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	if key, path, ok := core.LookupEnvironmentKey(environment, "PATH"); ok {
		cwd, err := filepath.Abs(spec.Cwd)
		if err != nil {
			return core.ProfileConfig{}, err
		}
		path, err = resolveRelativePathEntries(path, cwd)
		if err != nil {
			return core.ProfileConfig{}, err
		}
		applyEnvOverrides(environment, map[string]string{key: path})
	}
	prepared := PreparedHarnessLaunch{harness: spec.Harness, usesBridgeProviders: true}
	defer prepared.Release()
	var managedNode *harnessinstall.ManagedNodeRuntime
	if spec.HarnessRuntime.MayInstall() {
		needed, err := needsNodeRuntime(ctx, spec.Harness, environment)
		if err != nil {
			return core.ProfileConfig{}, err
		}
		if needed {
			managedNode, err = harnessinstall.SelectNodeRuntimeFor(ctx, spec.Harness, environment, spec.HarnessRuntime, harnessinstall.NodeToolchain, true)
			if err != nil {
				return core.ProfileConfig{}, fmt.Errorf("prepare Node.js for %s discovery: %w", spec.Harness.DisplayName(), err)
			}
		}
	}
	// The prepared launch owns leases acquired both here and after resolution.
	prepared.managedNode = managedNode
	// The probe runs from a staged copy of the profile, like a session, and
	// starts the harness a local session would.
	miseData := accountMiseData(core.ThisMachineOS(), spec.Harness, environment, environment, harnessinstall.ContainerHome())
	spec.Harness.ConfigureHomeEnvironment(spec.ProfileHome, environment)
	applyEnvOverrides(environment, miseData)
	builtInCommand, builtInArgs := core.FallbackLaunch(spec.Harness, policy)
	located, err := harnessinstall.LocateWithNode(ctx, spec.HarnessRuntime, spec.Harness, policy, builtInCommand, builtInArgs, environment, managedNode)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	if located.Node != nil {
		prepared.managedNode = located.Node
		managedNode = located.Node
	}
	var leasePath *string
	if located.Managed != nil {
		leasePath = located.Managed.LeasePath
		prepared.managed = located.Managed
	}
	applyEnvOverrides(environment, located.Environment)
	sessionEnvironment := maps.Clone(environment)
	excludeFromHarnessEnvironment(spec.Harness, spec.ExcludedEnvironment, sessionEnvironment, environment)
	for _, name := range spec.ExcludedEnvironment {
		removeEnvKey(sessionEnvironment, name)
	}
	supervisor := filepath.Join(spec.Cwd, "acp-supervisor.json")
	// The installation leases stay with their defers above, which the probe
	// outlives as Rust's `prepared` does.
	prepared.Spec = AcpSupervisorSpec{
		Command:             located.Command,
		Args:                located.Args,
		Environment:         maps.Clone(environment),
		ExcludedEnvironment: spec.ExcludedEnvironment,
		Cwd:                 spec.Cwd,
		HarnessLease:        leasePath,
	}
	prepared.environment = maps.Clone(environment)
	if managedNode != nil {
		prepared.Spec.NodeLease = managedNode.LeasePath()
	}
	command := prepared.Spec.Command
	if !filepath.IsAbs(command) && len(workerRuntimePathComponents(command)) > 1 {
		command = filepath.Join(spec.Cwd, command)
	}
	command, err = resolveCommand(command, prepared.environment)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	prepared.Spec.Command = command
	if err := prepareNodeEntrypoints(ctx, &prepared, spec.HarnessRuntime); err != nil {
		return core.ProfileConfig{}, err
	}
	setup, err := freezeDiscoveryEntrypoints(ctx, &prepared, sessionEnvironment)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	defer core.RemoveAllLeftover(setup, core.LeftoverScratch)
	if err := prepared.Spec.writeSpec(supervisor); err != nil {
		return core.ProfileConfig{}, err
	}
	worker, err := os.Executable()
	if err != nil {
		return core.ProfileConfig{}, err
	}
	launch := discoveryLaunchSpec(spec.Harness, policy, worker, []string{
		"--login-environment-ready",
		"worker",
		"acp-supervisor",
		"--spec",
		supervisor,
	}, sessionEnvironment, spec.Cwd)
	if spec.Harness == core.HarnessKindMcode || spec.Harness == core.HarnessKindOpenCode {
		// mcode needs its instruction-file argument on the supervised CLI, and
		// OpenCode's login import on Windows runs the supervised executable.
		launch.BridgeSpecPath = &supervisor
	}
	return discoveryProbe(ctx, launch, spec.Model)
}

// freezeDiscoveryEntrypoints freezes the probe's Node and provider
// entrypoints as a session launch does, and gives the session environment
// every value the freeze changed. The returned setup directory holds the
// launchers; the caller removes it when the probe is done.
func freezeDiscoveryEntrypoints(ctx context.Context, prepared *PreparedHarnessLaunch, sessionEnvironment map[string]string) (string, error) {
	setup, err := os.MkdirTemp(prepared.Spec.Cwd, ".tmp")
	if err != nil {
		return "", err
	}
	before := maps.Clone(prepared.Spec.Environment)
	if err := freezeNodeEntrypoints(ctx, setup, prepared); err != nil {
		core.RemoveAllLeftover(setup, core.LeftoverScratch)
		return "", err
	}
	for name, value := range prepared.Spec.Environment {
		if previous, ok := core.LookupEnvironment(before, name); !ok || previous != value {
			applyEnvOverrides(sessionEnvironment, map[string]string{name: value})
		}
	}
	return setup, nil
}

// discoveryLaunchSpec is the launch of a throwaway session that never sends
// a prompt: a native session with fresh shared state and nothing to resume.
// Discovery opens a session that never accepts a selector, so there is no
// bridge spec to pin into, except for mcode and OpenCode, whose caller sets it.
func discoveryLaunchSpec(harness core.HarnessKind, policy core.ExecutionPolicy, command string, args []string, environment map[string]string, cwd string) LaunchSpec {
	return LaunchSpec{
		LoginIdentity:         &ClaudeLoginIdentity{},
		OperatorAway:          &OperatorAway{},
		GoalRecovery:          NewShared(core.GoalRecoveryContext{}),
		Command:               command,
		Args:                  args,
		Environment:           environment,
		Cwd:                   cwd,
		AdditionalDirectories: []string{},
		ExtraMCPServers:       []ReviewerMcpServer{},
		SubagentPolicy:        core.SubagentPolicy{Mode: core.SubagentPolicyNative},
		NativeSessionHistory:  NativeSessionHistoryLoadBeforeReplace,
		AcceptedConfig:        NewShared(core.AcceptedSessionConfig{}),
		Harness:               harness,
		ExecutionPolicy:       policy,
		Discovery:             true,
		ACPActivity:           core.NewAcpActivityClock(),
		StepClock:             &core.StepClock{},
		ToolsInFlight:         &core.ToolsInFlight{},
		TurnContext:           &transcript.TurnContext{},
	}
}

func discoveryProbe(ctx context.Context, launch LaunchSpec, model *string) (core.ProfileConfig, error) {
	return probeWithCloseTimeout(ctx, launch, model, 15*time.Second)
}

func probeWithCloseTimeout(ctx context.Context, launch LaunchSpec, model *string, closeTimeout time.Duration) (core.ProfileConfig, error) {
	harness := launch.Harness
	// At most the model request and the close are ever queued, so a send
	// never finds the channel full.
	commands := newCommandChannel(8)
	updates := newRuntimeEventQueue(128)
	shutdownContext, shutdown := context.WithCancel(ctx)
	defer shutdown()
	task := core.Spawn(func() error {
		return RunWithShutdown(shutdownContext, launch, commands.rx, RuntimeEventSenderFrom(updates))
	})
	discovery := func() discoveryOutcome {
		timeout := time.NewTimer(240 * time.Second)
		defer timeout.Stop()
		warning := ""
		fault := ""
		var initialModels *[]core.SessionConfigChoice
		for {
			var event core.RuntimeEvent
			stopped := discoveryOutcome{kind: discoveryHarnessStopped, warning: warning, fault: fault}
			select {
			case <-updates.rx.Ready():
				var ok bool
				if event, ok, _ = updates.rx.TryRecv(); !ok {
					return stopped
				}
			case <-task.Done():
				// The runtime has stopped: its last events are still queued.
				var ok bool
				if event, ok, _ = updates.rx.TryRecv(); !ok {
					return stopped
				}
			case <-timeout.C:
				return discoveryOutcome{kind: discoveryFailed, err: errors.New("profile discovery timed out")}
			case <-ctx.Done():
				return discoveryOutcome{kind: discoveryFailed, err: ctx.Err()}
			}
			switch event := event.(type) {
			case core.RuntimeEventSessionConfigured:
				if initialModels != nil {
					continue
				}
				models := core.SessionConfigChoices(event.ConfigOptions, "model")
				// An advertised value is probed as given: the daemon passes
				// values it already resolved. Any other request resolves as
				// sub-agent spawning resolves it, so a name or family reports
				// the efforts of the model it runs.
				var value *string
				if model != nil {
					for _, choice := range models {
						if choice.Value == *model {
							advertised := choice.Value
							value = &advertised
							break
						}
					}
					if value == nil {
						if offer, ok := core.ModelCatalogResolve(models, *model); ok {
							resolved := offer.Value
							value = &resolved
						}
					}
				}
				if value == nil {
					return discoveryOutcome{kind: discoveryReady, config: discovered(harness, event.ConfigOptions, models)}
				}
				initialModels = &models
				if err := commands.TrySend(CommandRequestSetConfig{RequestID: "discover-model", Key: "model", Value: *value}); err != nil {
					return discoveryOutcome{kind: discoveryFailed, err: fmt.Errorf("request the model configuration: %w", err)}
				}
			case core.RuntimeEventConfigApplied:
				if event.RequestID != "discover-model" {
					continue
				}
				var models []core.SessionConfigChoice
				if initialModels != nil {
					models = *initialModels
				}
				return discoveryOutcome{kind: discoveryReady, config: discovered(harness, event.ConfigOptions, models)}
			case core.RuntimeEventCommandRejected:
				return discoveryOutcome{kind: discoveryFailed, err: fmt.Errorf("discover model configuration: %s", event.Message)}
			case core.RuntimeEventCommandInterrupted:
				return discoveryOutcome{kind: discoveryFailed, err: fmt.Errorf("discover model configuration: %s", event.Message)}
			case core.RuntimeEventWarning:
				warning = event.Message
			case core.RuntimeEventSessionFault:
				fault = event.Message
			case core.RuntimeEventStopped:
				return discoveryOutcome{kind: discoveryHarnessStopped, warning: warning, fault: fault}
			default:
			}
		}
	}()
	// Keep draining while the runtime shuts down; it can emit more than one
	// channel's worth of final events. The supervisor owns process cleanup.
	cleanup := func(deadline <-chan time.Time, closing bool) (bool, error) {
		sent := !closing
		for {
			// Tried again after every event, so a send that fails is not lost.
			if !sent && commands.TrySend(CommandRequestClose{RequestID: "discovery-close"}) == nil {
				sent = true
			}
			select {
			case <-task.Done():
				result, err := task.Join(context.Background())
				if err != nil {
					return true, fmt.Errorf("discovery task panicked: %w", err)
				}
				return true, result
			case <-updates.rx.Ready():
				// Dropped. This queue is local and never closed, so Ready
				// is closed only while an event is queued, and taking it
				// ends the wake.
				updates.rx.TryRecv()
			case <-deadline:
				return false, nil
			}
		}
	}
	closeTimer := time.NewTimer(closeTimeout)
	finished, cleanupErr := cleanup(closeTimer.C, true)
	closeTimer.Stop()
	result := cleanupResult{err: cleanupErr}
	if !finished {
		result.timedOut = true
		shutdown()
		// Closing the transport lets the supervisor terminate its process
		// group.
		stopTimer := time.NewTimer(10 * time.Second)
		finished, stopped := cleanup(stopTimer.C, false)
		stopTimer.Stop()
		switch {
		case finished && stopped == nil:
			cleanupErr = errors.New("profile discovery close timed out; harness terminated")
		case finished:
			cleanupErr = fmt.Errorf("terminate profile discovery after close timeout: %w", stopped)
		default:
			// Go cannot abort the task; it was told to stop and is left to
			// finish on its own.
			cleanupErr = errors.New("profile discovery forced shutdown timed out")
		}
	}
	result.err = cleanupErr
	return preserveDiscovery(discovery, result)
}

type discoveryOutcomeKind int

const (
	discoveryReady discoveryOutcomeKind = iota
	discoveryFailed
	// discoveryHarnessStopped: the harness exited or closed its event
	// stream first. The real cause is whatever the runtime task returned,
	// so it is read from cleanup. fault is the runtime's report of its own
	// failure; when cleanup returns the failure itself, this repeats it.
	discoveryHarnessStopped
)

// discoveryOutcome is how the discovery conversation with the harness ended.
type discoveryOutcome struct {
	kind    discoveryOutcomeKind
	config  core.ProfileConfig
	err     error
	warning string
	fault   string
}

// cleanupResult is how shutting the harness down ended: the runtime task's
// result (an error is the harness's own failure), or, when timedOut, the
// error describing the harness that did not close in time and was
// terminated.
type cleanupResult struct {
	timedOut bool
	err      error
}

// preserveDiscovery is Rust's preserve_discovery: a cleanup failure is
// logged and never replaces the discovery's own outcome, except that a
// harness that stopped first reports the cause its runtime returned.
func preserveDiscovery(discovery discoveryOutcome, cleanup cleanupResult) (core.ProfileConfig, error) {
	warnCleanup := func(discoverySucceeded bool, err error) {
		slog.Warn("profile discovery cleanup failed", "discovery_succeeded", discoverySucceeded, "error", err.Error())
	}
	switch discovery.kind {
	case discoveryReady:
		if cleanup.err != nil {
			warnCleanup(true, cleanup.err)
		}
		return discovery.config, nil
	case discoveryFailed:
		if cleanup.err != nil {
			warnCleanup(false, cleanup.err)
		}
		return core.ProfileConfig{}, discovery.err
	case discoveryHarnessStopped:
		if !cleanup.timedOut && cleanup.err != nil {
			// The bridge's raw stderr is for the log; the caller gets the
			// cause alone.
			core.DiagnosticStderr("%s", WorkerExitReason(cleanup.err))
			reason := WorkerExitCause(cleanup.err)
			if discovery.warning != "" && !strings.Contains(reason, discovery.warning) {
				reason = discovery.warning + ": " + reason
			}
			return core.ProfileConfig{}, errors.New(reason)
		}
		if cleanup.timedOut && cleanup.err != nil {
			warnCleanup(false, cleanup.err)
		}
		detail := discovery.fault
		if detail == "" {
			detail = discovery.warning
		}
		if detail == "" {
			return core.ProfileConfig{}, errors.New("discovery harness stopped before reporting choices")
		}
		return core.ProfileConfig{}, fmt.Errorf("discovery harness stopped before reporting choices: %s", detail)
	}
	panic(fmt.Sprintf("unclassified discovery outcome %d", discovery.kind))
}

func discovered(harness core.HarnessKind, options []schema.SessionConfigOption, models []core.SessionConfigChoice) core.ProfileConfig {
	facts := core.AcpSessionFactsFromOperational(harness, map[string]string{}, options, nil)
	var model *string
	if current, ok := facts.CurrentModel(); ok {
		model = &current
	}
	if models == nil {
		models = []core.SessionConfigChoice{}
	}
	return core.ProfileConfig{
		Model:      model,
		Models:     models,
		Efforts:    core.SessionConfigChoices(options, "effort"),
		ObservedAt: time.Now().Unix(),
	}
}
