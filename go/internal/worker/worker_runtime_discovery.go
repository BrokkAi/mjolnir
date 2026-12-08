// Port of mj-worker/src/worker_runtime/discovery.rs.

// A short-lived harness that discovers configuration without a prompt.

//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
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
	environment, err := harnessinstall.WithOverrides(ctx, spec.Environment)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	var managedNode *harnessinstall.ManagedNodeRuntime
	if spec.HarnessRuntime.MayInstall() {
		needed, err := needsNodeRuntime(ctx, spec.Harness, environment)
		if err != nil {
			return core.ProfileConfig{}, err
		}
		if needed {
			managedNode, err = harnessinstall.EnsureNodeRuntimeFor(ctx, spec.Harness, environment)
			if err != nil {
				return core.ProfileConfig{}, fmt.Errorf("prepare Node.js for %s discovery: %w", spec.Harness.DisplayName(), err)
			}
		}
	}
	// The installation leases last until the probe's harness has stopped.
	if managedNode != nil {
		defer managedNode.Release()
	}
	// The probe runs from a staged copy of the profile, like a session, and
	// starts the harness a local session would.
	spec.Harness.ConfigureHomeEnvironment(spec.ProfileHome, environment)
	builtInCommand, builtInArgs := core.FallbackLaunch(spec.Harness, policy)
	located, err := harnessinstall.Locate(ctx, spec.HarnessRuntime, spec.Harness, policy, builtInCommand, builtInArgs, environment)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	var leasePath *string
	if located.Managed != nil {
		leasePath = located.Managed.LeasePath
		defer located.Managed.Release()
	}
	maps.Copy(environment, located.Environment)
	sessionEnvironment := maps.Clone(environment)
	excludeFromHarnessEnvironment(spec.Harness, spec.ExcludedEnvironment, sessionEnvironment, environment)
	for _, name := range spec.ExcludedEnvironment {
		delete(sessionEnvironment, name)
	}
	supervisor := filepath.Join(spec.Cwd, "acp-supervisor.json")
	// The installation leases stay with their defers above, which the probe
	// outlives as Rust's `prepared` does.
	prepared := PreparedHarnessLaunch{
		Spec: AcpSupervisorSpec{
			Command:             located.Command,
			Args:                located.Args,
			Environment:         maps.Clone(environment),
			ExcludedEnvironment: spec.ExcludedEnvironment,
			Cwd:                 spec.Cwd,
			HarnessLease:        leasePath,
		},
		environment: maps.Clone(environment),
	}
	if managedNode != nil {
		prepared.Spec.NodeLease = managedNode.LeasePath()
	}
	setup, err := freezeDiscoveryEntrypoints(ctx, &prepared, sessionEnvironment)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	defer os.RemoveAll(setup)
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
	if spec.Harness == core.HarnessKindMcode {
		// mcode needs its instruction-file argument on the supervised CLI.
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
		os.RemoveAll(setup)
		return "", err
	}
	for name, value := range prepared.Spec.Environment {
		if previous, ok := before[name]; !ok || previous != value {
			sessionEnvironment[name] = value
		}
	}
	return setup, nil
}

// discoveryLaunchSpec is the launch of a throwaway session that never sends
// a prompt: a native session with fresh shared state and nothing to resume.
// Discovery opens a session that never accepts a selector, so there is no
// bridge spec to pin into, except for mcode, whose caller sets it.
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
	commands := make(chan CommandRequest, 8)
	updates := newRuntimeEventQueue(128)
	shutdownContext, shutdown := context.WithCancel(ctx)
	defer shutdown()
	task := core.Spawn(func() error {
		return RunWithShutdown(shutdownContext, launch, commands, RuntimeEventSenderFrom(updates))
	})
	discovery, discoveryErr := func() (core.ProfileConfig, error) {
		timeout := time.NewTimer(240 * time.Second)
		defer timeout.Stop()
		warning := ""
		var initialModels *[]core.SessionConfigChoice
		for {
			var event core.RuntimeEvent
			select {
			case event = <-updates.receiver():
			case <-task.Done():
				// The runtime has stopped: its last events are still queued.
				select {
				case event = <-updates.receiver():
				default:
					return core.ProfileConfig{}, errors.New("discovery harness stopped before reporting choices")
				}
			case <-timeout.C:
				return core.ProfileConfig{}, errors.New("profile discovery timed out")
			case <-ctx.Done():
				return core.ProfileConfig{}, ctx.Err()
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
					return discovered(harness, event.ConfigOptions, models), nil
				}
				initialModels = &models
				select {
				case commands <- CommandRequestSetConfig{RequestID: "discover-model", Key: "model", Value: *value}:
				case <-task.Done():
					return core.ProfileConfig{}, errors.New("channel closed")
				case <-timeout.C:
					return core.ProfileConfig{}, errors.New("profile discovery timed out")
				}
			case core.RuntimeEventConfigApplied:
				if event.RequestID != "discover-model" {
					continue
				}
				var models []core.SessionConfigChoice
				if initialModels != nil {
					models = *initialModels
					initialModels = nil
				}
				return discovered(harness, event.ConfigOptions, models), nil
			case core.RuntimeEventCommandRejected:
				return core.ProfileConfig{}, fmt.Errorf("discover model configuration: %s", event.Message)
			case core.RuntimeEventCommandInterrupted:
				return core.ProfileConfig{}, fmt.Errorf("discover model configuration: %s", event.Message)
			case core.RuntimeEventWarning:
				warning = event.Message
			case core.RuntimeEventSessionFault:
				warning = event.Message
			case core.RuntimeEventStopped:
				return core.ProfileConfig{}, fmt.Errorf("discovery harness stopped: %s", warning)
			default:
			}
		}
	}()
	// Keep draining while the runtime shuts down; it can emit more than one
	// channel's worth of final events. The supervisor owns process cleanup.
	cleanup := func(deadline <-chan time.Time, closing bool) (bool, error) {
		sent := !closing
		for {
			var send chan<- CommandRequest
			if !sent {
				send = commands
			}
			select {
			case send <- CommandRequestClose{RequestID: "discovery-close"}:
				sent = true
			case <-task.Done():
				result, err := task.Join(context.Background())
				if err != nil {
					return true, fmt.Errorf("discovery task panicked: %w", err)
				}
				return true, result
			case <-updates.receiver():
			case <-deadline:
				return false, nil
			}
		}
	}
	closeTimer := time.NewTimer(closeTimeout)
	finished, cleanupErr := cleanup(closeTimer.C, true)
	closeTimer.Stop()
	if !finished {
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
	return preserveDiscovery(discovery, discoveryErr, cleanupErr)
}

// preserveDiscovery is Rust's preserve_discovery over two Results: a
// cleanup failure is logged and never replaces the discovery's own outcome.
func preserveDiscovery(discovery core.ProfileConfig, discoveryErr error, cleanupErr error) (core.ProfileConfig, error) {
	if cleanupErr != nil {
		slog.Warn("profile discovery cleanup failed", "discovery_succeeded", discoveryErr == nil, "error", cleanupErr.Error())
	}
	return discovery, discoveryErr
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
