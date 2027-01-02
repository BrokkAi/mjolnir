// Port of mj-profile-catalog/src/profile_config.rs.

// Automatically populated profile capabilities, cached for the life of the
// daemon.
//
// Name collisions: the `observation_check` function is ObservationCheckFor
// beside the ObservationCheck type; the `CHOICES` static is choiceCache, its
// `choice_key` function newChoiceKey beside the choiceKey type, and its
// `load`/`store` functions loadChoices/storeChoices (a package-level `store`
// would clash with the store package the tests import).
//
// The `#[cfg(test)]` helper `resolve_cached` belongs in this file's tests.

package profilecatalog

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// ModelSelectionKey identifies one configured model within a harness. An
// empty harness is a legacy unqualified choice; an empty model requests the
// complete model list.
type ModelSelectionKey struct {
	Harness core.HarnessKind
	Model   string
}

func selectionHarness(selection ModelSelectionKey) *core.HarnessKind {
	if selection.Harness == "" {
		return nil
	}
	harness := selection.Harness
	return &harness
}

// SubagentOptions is the pre-session choice of sub-agent models and
// efforts. Pre-session choices use the same enabled-profile set as
// delegation. Discovery remains supervised and cached; independent profiles
// run concurrently.
func SubagentOptions(ctx context.Context, parent string, model *string) (core.SubagentOptions, error) {
	config, err := core.ConfigLoad()
	if err != nil {
		return core.SubagentOptions{}, err
	}
	selection := ModelSelectionKey{}
	if model != nil {
		selection.Model = *model
	}
	return SubagentOptionsWith(ctx, &config, parent, selection, func(ctx context.Context, id string, model *string) (core.ProfileConfig, error) {
		return Discover(ctx, id, model, false)
	})
}

// ValidateSessionSubagentPolicy validates delegation compatibility and
// requires a configured straightforward choice for workers. Only pinned session
// overrides are validated against enabled profiles at launch or move
// admission. Unpinned global `[subagents.*]` choices are resolved at child
// spawn time; subtle and oracle remain optional.
func ValidateSessionSubagentPolicy(ctx context.Context, catalog *ProfileCatalog, config *core.Config, profileID string, policy *core.SubagentPolicy, oracle *core.SubagentChoice) error {
	refuse := func(format l10n.Text, args ...any) error {
		return core.RefusalUnusablef(format, args...).WithCode(core.ChoiceUnavailableCode)
	}
	profile, err := config.NamedProfile(profileID)
	if err != nil {
		return err
	}
	kind := profile.Kind
	// None asks for no Mjolnir sub-agents at all, so any harness accepts it;
	// only a Mjolnir policy needs the delegation tools.
	if !kind.SupportsDelegationTools() && policy.UsesMjolnir() {
		return refuse(
			"%s sessions use their harness's own delegation; Mjolnir sub-agents need a Claude, Codex, DSH, or OpenCode profile",
			kind.DisplayName())
	}
	if policy.IsNative() && !kind.HasNativeSubagents() {
		return core.RefusalUnusablef(
			"%s has no sub-agents of its own, so Native delegation does nothing for it; choose Mjolnir or None",
			kind.DisplayName())
	}
	if !policy.UsesMjolnir() {
		return nil
	}
	if policy.WorkersEnabled() && len(config.Subagents.EffectiveChoices(*policy, core.SubagentTaskTypeStraightforward)) == 0 {
		return refuse("Mjolnir requires [subagents.straightforward] or --subagent-straightforward <MODEL>")
	}
	type pinnedChoice struct {
		taskType core.SubagentTaskType
		choice   *core.SubagentChoice
	}
	var pinned []pinnedChoice
	for _, taskType := range []core.SubagentTaskType{core.SubagentTaskTypeStraightforward, core.SubagentTaskTypeSubtle} {
		if choice := policy.OverrideChoice(taskType); policy.WorkersEnabled() && choice != nil {
			pinned = append(pinned, pinnedChoice{taskType: taskType, choice: choice})
		}
	}
	if policy.OracleEnabled() && oracle != nil {
		pinned = append(pinned, pinnedChoice{taskType: core.SubagentTaskTypeOracle, choice: oracle})
	}
	if len(pinned) == 0 {
		return nil
	}
	models := map[ModelSelectionKey]bool{}
	for _, entry := range pinned {
		key := ModelSelectionKey{Model: entry.choice.Model}
		if entry.choice.Harness != nil {
			key.Harness = *entry.choice.Harness
		}
		models[key] = true
	}
	options, err := catalog.AdmissionOptions(ctx, config, profileID, models)
	if err != nil {
		return err
	}
	for _, entry := range pinned {
		section := "subagents." + entry.taskType.ID()
		key := ModelSelectionKey{Model: entry.choice.Model}
		if entry.choice.Harness != nil {
			key.Harness = *entry.choice.Harness
		}
		offered := options[key]
		if err := offered.Validate(entry.choice); err != nil {
			return refuse("[%s]: %s", section, err.Error())
		}
	}
	return nil
}

// SubagentOptionsWith gathers the sub-agent options of every enabled
// profile through probe, which discovers a profile's choices with model
// selected (nil for the profile's default). Rust's generic `F: Fn(String,
// Option<String>) -> Future<Output = Result<ProfileConfig>>`.
func SubagentOptionsWith(ctx context.Context, config *core.Config, parent string, selection ModelSelectionKey, probe func(ctx context.Context, id string, model *string) (core.ProfileConfig, error)) (core.SubagentOptions, error) {
	if strings.TrimSpace(parent) != "" {
		if _, err := config.NamedProfile(parent); err != nil {
			return core.SubagentOptions{}, err
		}
	}
	harness := selectionHarness(selection)
	candidates := []string{}
	for _, id := range slices.Sorted(maps.Keys(config.Profiles)) {
		profile := config.Profiles[id]
		if profile.Enabled && (harness == nil || profile.Kind == *harness) {
			candidates = append(candidates, id)
		}
	}
	options := core.SubagentOptions{
		Models:      []core.ModelOption{},
		Efforts:     []core.SessionConfigChoice{},
		Unavailable: []string{},
	}
	// Rust's join_all: every profile's default probe runs concurrently, and
	// the results keep the profiles' order.
	type defaultResult struct {
		choices core.ProfileConfig
		err     error
	}
	defaults := make([]defaultResult, len(candidates))
	var waiting sync.WaitGroup
	for index, id := range candidates {
		waiting.Go(func() {
			choices, err := probe(ctx, id, nil)
			if err == nil {
				offer := config.Profiles[id].ModelOffer()
				choices = choices.RestrictedTo(&offer)
			}
			defaults[index] = defaultResult{choices: choices, err: err}
		})
	}
	waiting.Wait()
	catalogs := make([]core.HarnessCatalog, 0, len(candidates))
	for index, id := range candidates {
		if IsStaleConfiguration(defaults[index].err) {
			return core.SubagentOptions{}, defaults[index].err
		}
		if defaults[index].err == nil {
			catalogs = append(catalogs, core.HarnessCatalog{Harness: config.Profiles[id].Kind, Models: defaults[index].choices.Models})
		}
	}
	var identity *string
	if selection.Model != "" {
		resolved := core.ResolveHarnessModelID(catalogs, harness, selection.Model)
		identity = &resolved
	}
	type optionResult struct {
		efforts    []core.SessionConfigChoice
		effortsErr error
		err        error
	}
	results := make([]optionResult, len(candidates))
	for index, id := range candidates {
		waiting.Go(func() {
			result := defaults[index]
			if result.err != nil {
				results[index] = optionResult{err: result.err}
				return
			}
			choices := result.choices
			efforts := []core.SessionConfigChoice{}
			var effortsErr error
			if identity != nil {
				if offer, ok := core.Offer(choices.Models, *identity, selection.Model); ok {
					if choices.Model != nil && *choices.Model == offer.Value && len(choices.Efforts) > 0 {
						efforts = choices.Efforts
					} else {
						value := offer.Value
						specific, err := probe(ctx, id, &value)
						efforts, effortsErr = specific.Efforts, err
					}
				}
			}
			// Spawn gets model availability from the default catalogue.
			// A probe after selecting a model describes its efforts only.
			results[index] = optionResult{efforts: efforts, effortsErr: effortsErr}
		})
	}
	waiting.Wait()
	for index, result := range results {
		id := candidates[index]
		if result.err != nil {
			options.Note(core.DiscoveryBlocker{Profile: id, Kind: core.DiscoveryBlockerFailed, Error: result.err.Error()})
			continue
		}
		if IsStaleConfiguration(result.effortsErr) {
			return core.SubagentOptions{}, result.effortsErr
		}
		if result.effortsErr != nil {
			options.Note(core.DiscoveryBlocker{Profile: id, Kind: core.DiscoveryBlockerFailed, Error: result.effortsErr.Error()})
			continue
		}
		for _, choice := range result.efforts {
			if !slices.ContainsFunc(options.Efforts, func(existing core.SessionConfigChoice) bool {
				return existing.Value == choice.Value
			}) {
				options.Efforts = append(options.Efforts, choice)
			}
		}
	}
	options.Models = core.MergeHarnessChoices(catalogs)
	return options, nil
}

// probeLock serializes the probes of one profile and lets CancelAll stop
// them.
type probeLock struct {
	// gate is tokio's async Mutex: a one-slot semaphore, so a waiter can give
	// up when cancelled.
	gate chan struct{}
	// cancellation is the token CancelAll cancels.
	cancellation context.Context
	cancel       context.CancelFunc
	// holders counts the requests using this lock (Rust: the Arc's strong
	// count), guarded by probes.mu. The registry drops a lock nobody holds,
	// so the next request gets a fresh, uncancelled one.
	holders int
}

func newProbeLock() *probeLock {
	cancellation, cancel := context.WithCancel(context.Background())
	return &probeLock{gate: make(chan struct{}, 1), cancellation: cancellation, cancel: cancel}
}

// CancelAll cancels every profile probe in flight or queued.
func CancelAll() {
	probes.mu.Lock()
	defer probes.mu.Unlock()
	for _, lock := range probes.locks {
		lock.cancel()
	}
}

// probes is Rust's `PROBES`: the probe lock of every profile some request
// holds (Rust: weak references, dropped with their last holder).
var probes struct {
	mu    sync.Mutex
	locks map[string]*probeLock
}

// Discover runs discovery for profileID. A request owns its background job
// independently of the HTTP connection. Concurrent callers serialize by
// profile and reuse the completed cache.
func Discover(ctx context.Context, profileID string, model *string, refresh bool) (core.ProfileConfig, error) {
	return serialized(ctx, profileID, func(cancelled *atomic.Bool) (core.ProfileConfig, error) {
		return discoverBlocking(profileID, model, refresh, cancelled)
	})
}

// AdmissionCapabilities returns unrestricted choices. The caller applies
// the launch profile's offer after resolving the harness default.
func (c *ProfileCatalog) AdmissionCapabilities(ctx context.Context, config *core.Config, id string, model *string, refresh bool) (core.ProfileConfig, error) {
	if !refresh {
		return c.fetchSettled(ctx, config, id, model)
	}
	profile, err := config.NamedProfile(id)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	identity := profile.CapabilitiesKey(id)
	authorized := func() bool {
		in, unlock := c.lock()
		defer unlock()
		return in.readSource(config, id, identity, false) != nil
	}
	return serialized(ctx, id, func(cancelled *atomic.Bool) (core.ProfileConfig, error) {
		if !authorized() {
			return core.ProfileConfig{}, retiredProfile(id)
		}
		discovery, err := discoverWithProvenance(config, id, model, true, cancelled, nil)
		if !authorized() {
			return core.ProfileConfig{}, retiredProfile(id)
		}
		return finishDirectDiscovery(id, discovery, err)
	})
}

func serialized(ctx context.Context, profileID string, job func(cancelled *atomic.Bool) (core.ProfileConfig, error)) (core.ProfileConfig, error) {
	return serializedUntil(ctx, profileID, context.Background(), job)
}

// serializedUntil runs job as profileID's next probe, under a supervisor
// that sets job's cancelled flag when cancellation or CancelAll ends it, or
// when the runtime shuts down, and waits for the job before it releases the
// profile's lock. ctx only abandons the caller's wait; the supervisor and
// its job carry on.
func serializedUntil[T any](ctx context.Context, profileID string, cancellation context.Context, job func(cancelled *atomic.Bool) (T, error)) (T, error) {
	probes.mu.Lock()
	if probes.locks == nil {
		probes.locks = map[string]*probeLock{}
	}
	for id, lock := range probes.locks {
		if lock.holders == 0 {
			lock.cancel()
			delete(probes.locks, id)
		}
	}
	lock := probes.locks[profileID]
	if lock == nil {
		lock = newProbeLock()
		probes.locks[profileID] = lock
	}
	lock.holders++
	probes.mu.Unlock()
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := superviseProbe(lock, cancellation, job)
		probes.mu.Lock()
		lock.holders--
		probes.mu.Unlock()
		done <- result{value: value, err: err}
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// superviseProbe is serializedUntil's supervisor: it takes the profile's
// gate, runs job on its own goroutine, and sets job's cancelled flag when
// cancellation or CancelAll ends it, waiting for job before it releases the
// gate.
func superviseProbe[T any](lock *probeLock, cancellation context.Context, job func(cancelled *atomic.Bool) (T, error)) (T, error) {
	var zero T
	// Rust's biased select: the definition's retirement, then CancelAll,
	// then the gate.
	if cancellation.Err() != nil {
		return zero, errors.New("profile definition retired")
	}
	if lock.cancellation.Err() != nil {
		return zero, errors.New("profile discovery cancelled")
	}
	select {
	case <-cancellation.Done():
		return zero, errors.New("profile definition retired")
	case <-lock.cancellation.Done():
		return zero, errors.New("profile discovery cancelled")
	case lock.gate <- struct{}{}:
	}
	defer func() { <-lock.gate }()
	cancelled := new(atomic.Bool)
	// Rust's CancelOnDrop: the blocking job is told to stop on every exit,
	// before the profile lock is released.
	defer cancelled.Store(true)
	// Rust's runtime shutdown drops this supervisor before it polls a token,
	// and CancelOnDrop still tells the job. A Go supervisor is never dropped,
	// so the shutdown of the process's runtime (core.Shutdown) is watched
	// instead: it sets the flag, and the job, which the runtime tracks as
	// blocking work, ends before the shutdown's wait for blocking work does.
	jobReturned := make(chan struct{})
	defer close(jobReturned)
	go func() {
		if _, err := core.BlockOn(func(ctx context.Context) struct{} {
			select {
			case <-jobReturned:
			case <-ctx.Done():
			}
			return struct{}{}
		}); err != nil {
			cancelled.Store(true)
		}
	}()
	type result struct {
		value T
		err   error
	}
	task := core.SpawnBlocking(func() result {
		value, err := job(cancelled)
		return result{value: value, err: err}
	})
	var outcome result
	var joinErr error
	select {
	case <-cancellation.Done():
		cancelled.Store(true)
		outcome, joinErr = task.Join(context.Background())
	case <-lock.cancellation.Done():
		cancelled.Store(true)
		outcome, joinErr = task.Join(context.Background())
	case <-task.Done():
		outcome, joinErr = task.Join(context.Background())
	}
	if joinErr != nil {
		return zero, fmt.Errorf("profile discovery task panicked: %w", joinErr)
	}
	return outcome.value, outcome.err
}

// ObservationCheck is what a session's worker must show before its observed
// choices are cached.
type ObservationCheck int

const (
	// ObservationCheckProbeBuild: its build matches the local probe binary,
	// so it reports what a probe would.
	ObservationCheckProbeBuild ObservationCheck = iota
	// ObservationCheckNoProbe: none. A caller with no local probe to compare
	// against lets a session's observation stand in for one.
	ObservationCheckNoProbe
)

// ObservationCheckFor is the one decision of whose observations may fill
// the profile cache (Rust: `observation_check`). Where a probe can run, only
// a managed bare worker that matches it may; container and ambient
// installations cannot establish that match. False is Rust's None.
func ObservationCheckFor(target core.TargetLocator) (ObservationCheck, bool) {
	switch target.(type) {
	case core.TargetLocatorLocalBare, core.TargetLocatorSshBare, core.TargetLocatorSshHostBare, core.TargetLocatorAwsEc2:
		return ObservationCheckProbeBuild, true
	default:
	}
	return 0, false
}

// Observe caches the choices a session's worker reports, when check allows
// it. Returns whether anything was cached.
func Observe(ctx context.Context, profileID string, workerBuild string, state core.SharedSnapshot[core.RelayOperationalState], check ObservationCheck) (bool, error) {
	stored := new(atomic.Bool)
	_, err := serialized(ctx, profileID, func(cancelled *atomic.Bool) (core.ProfileConfig, error) {
		config, err := core.ConfigLoad()
		if err != nil {
			return core.ProfileConfig{}, err
		}
		profile, err := config.NamedProfile(profileID)
		if err != nil {
			return core.ProfileConfig{}, err
		}
		operational := state.Get()
		facts := core.AcpSessionFactsFromOperational(profile.Kind, operational.Config, operational.ConfigOptions, operational.Modes)
		var model *string
		if current, ok := facts.CurrentModel(); ok {
			model = &current
		}
		choices := core.ProfileConfig{
			Model:      model,
			Models:     core.SessionConfigChoices(operational.ConfigOptions, "model"),
			Efforts:    core.SessionConfigChoices(operational.ConfigOptions, "effort"),
			ObservedAt: time.Now().Unix(),
		}
		// Worker observations do not carry authentication provenance.
		// Claude's setup-token and login catalogues differ, so only probes
		// may cache it.
		if profile.Kind == core.HarnessKindClaude {
			return choices, nil
		}
		fingerprint := fingerprint(&profile)
		switch check {
		case ObservationCheckProbeBuild:
			executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(30 * time.Second)
			if _, err := workerstaging.WorkerBinaryFor(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, executor); err != nil {
				return core.ProfileConfig{}, err
			}
			if core.WorkerBuildID() != workerBuild {
				return choices, nil
			}
		case ObservationCheckNoProbe:
			// Nothing else will ever fill the profile's default entry, so
			// the first session observed stands in for it.
			if _, ok := loadChoices(profileID, nil, fingerprint); !ok {
				storeChoices(profileID, fingerprint, nil, &choices)
			}
		}
		storeChoices(profileID, fingerprint, choices.Model, &choices)
		stored.Store(true)
		return choices, nil
	})
	if err != nil {
		return false, err
	}
	return stored.Load(), nil
}

// fingerprint is a profile's cache identity, which follows configured
// definitions only. Harness-home files and refreshed credentials do not
// invalidate advertised choices.
func fingerprint(profile *core.HarnessProfile) string {
	return profile.CapabilitiesKey("")
}

func discoverBlocking(profileID string, model *string, refresh bool, cancelled *atomic.Bool) (core.ProfileConfig, error) {
	discovery, err := func() (Discovery, error) {
		if cancelled.Load() {
			return Discovery{}, errors.New("profile discovery cancelled")
		}
		config, err := core.ConfigLoad()
		if err != nil {
			return Discovery{}, err
		}
		return discoverWithProvenance(&config, profileID, model, refresh, cancelled, nil)
	}()
	return finishDirectDiscovery(profileID, discovery, err)
}

// finishDirectDiscovery is the one place a direct discovery reports its
// failure, whether it was returned or hidden by cached choices. The worker's
// diagnostics go to the log here and never into the error a client sees.
func finishDirectDiscovery(profileID string, discovery Discovery, err error) (core.ProfileConfig, error) {
	failure := discovery.Failure
	if err != nil {
		failure = err
	}
	if failure == nil {
		return discovery.Choices, nil
	}
	diagnostics, _, reason := safeDiscoveryFailure(failure)
	if DiscoveryIsUnsupported(reason) {
		// A permanent platform limitation, not a failure.
		slog.Debug("profile discovery unsupported", "profile_id", profileID, "error", reason.Error())
	} else {
		slog.Warn("profile discovery failed", "profile_id", profileID, "error", reason.Error(), "diagnostics", diagnostics)
	}
	if err != nil {
		return core.ProfileConfig{}, reason
	}
	return discovery.Choices, nil
}

// Either worker stream may echo a rejected key. Keep the refusal category
// and a translatable reason, never the original output or wrapped cause.
func safeDiscoveryFailure(err error) (diagnostics string, rejected bool, reason error) {
	// Readiness can name a variable such as invalid_grant. No worker
	// has run, so keep its refusal and the original diagnostic chain.
	readiness, local := errors.AsType[localReadinessError](err)
	if local {
		err = readiness.err
	}
	diagnostics = probeDiagnostics(err)
	if local || !core.TextReportsAuthFailure(err.Error()) && !core.TextReportsAuthFailure(diagnostics) {
		if refusal, ok := core.RefusalOf(err); ok {
			return diagnostics, false, refusal
		}
		return diagnostics, false, err
	}
	words := l10n.Msg("profile authentication failed: sign in again or update the API key")
	if _, ok := core.RefusalOf(err); ok {
		return "", true, core.RefusalPreconditionMsg(words)
	}
	return "", true, l10n.NewError("%s", words)
}

// Discovery is what discovery returned, and whether the harness actually
// ran: a process-cache row younger than the choice lifetime is served
// without launching anything, and its choices may predate the profile
// home's current files. Settled-digest recording and any other answer that
// must describe the home as it is now need Probed.
type Discovery struct {
	Choices core.ProfileConfig
	Probed  bool
	// Failure is the failed probe whose error out-of-date cached choices
	// hide: the catalog and the direct boundary report it, and the choices
	// are still served.
	Failure error
	// The catalog needs the inputs of a failed probe even when stale
	// choices hide its failure. A current cache hit has no probe inputs.
	inputs probeInputs
}

func discoverWithProvenance(config *core.Config, profileID string, model *string, refresh bool, cancelled *atomic.Bool, capture func() probeInputs) (Discovery, error) {
	if cancelled.Load() {
		return Discovery{}, errors.New("profile discovery cancelled")
	}
	profile, err := config.NamedProfile(profileID)
	if err != nil {
		return Discovery{}, err
	}
	fingerprint := fingerprint(&profile)
	var inputs probeInputs
	discovery, err := resolveCachedDiscovery(
		refresh,
		IsCurrent,
		func() (*core.ProfileConfig, error) {
			choices, ok := loadChoices(profileID, model, fingerprint)
			if !ok {
				return nil, nil
			}
			return &choices, nil
		},
		func() (core.ProfileConfig, error) {
			if capture != nil {
				inputs = capture()
			}
			var sites []core.SessionSite
			if profile.Kind == core.HarnessKindRiver {
				sites = config.WithLocalTargets().SessionSites(profile.Kind)
			}
			return probeProfile(profileID, &profile, model, cancelled, sites...)
		},
		func(choices *core.ProfileConfig) error {
			if model == nil || (choices.Model != nil && *choices.Model == *model) {
				storeChoices(profileID, fingerprint, model, choices)
			}
			storeChoices(profileID, fingerprint, choices.Model, choices)
			return nil
		},
	)
	discovery.inputs = inputs
	return discovery, err
}

// ChoicesLifetime is how long discovered choices are served before
// discovery probes again. Providers add and retire models without any
// change Mjolnir can see.
const ChoicesLifetime = 60 * 60 * time.Second

// IsCurrent reports whether choices were observed within ChoicesLifetime.
func IsCurrent(choices *core.ProfileConfig) bool {
	return isCurrentAt(choices, time.Now().Unix())
}

func isCurrentAt(choices *core.ProfileConfig, now int64) bool {
	age := now - choices.ObservedAt
	// Rust's saturating_sub: an overflow clamps instead of wrapping.
	switch {
	case choices.ObservedAt < 0 && age < now:
		age = math.MaxInt64
	case choices.ObservedAt > 0 && age > now:
		age = math.MinInt64
	}
	return age < int64(ChoicesLifetime/time.Second)
}

// resolveCachedDiscovery serves current cached choices, or probes. An
// out-of-date entry is still served when the probe fails, so an offline or
// signed-out provider keeps its last known choices instead of losing them.
// It reports whether the answer came from running the harness (Probed) or
// from a cache row that was read earlier. load answers nil when nothing is
// cached.
func resolveCachedDiscovery(refresh bool, current func(choices *core.ProfileConfig) bool, load func() (*core.ProfileConfig, error), probe func() (core.ProfileConfig, error), save func(choices *core.ProfileConfig) error) (Discovery, error) {
	var cached *core.ProfileConfig
	if !refresh {
		loaded, err := load()
		if err != nil {
			return Discovery{}, err
		}
		cached = loaded
	}
	if cached != nil && current(cached) {
		return Discovery{Choices: cloneChoices(*cached), Probed: false}, nil
	}
	choices, err := probe()
	if err == nil {
		if err := save(&choices); err != nil {
			return Discovery{}, err
		}
		return Discovery{Choices: choices, Probed: true}, nil
	}
	if cached == nil {
		return Discovery{}, err
	}
	return Discovery{Choices: *cached, Probed: false, Failure: err}, nil
}

// DiscoveryUnsupported is discovery that no retry can make succeed, such as
// a machine with no local worker to probe a profile with. The profile's
// capabilities stay unknown; its sessions still offer the harness's own
// choices.
type DiscoveryUnsupported struct{}

func (DiscoveryUnsupported) Error() string {
	return "this machine runs no local Mjolnir worker, so it cannot discover the profile's models and efforts before a session starts"
}

type localReadinessError struct{ err error }

func (e localReadinessError) Error() string { return e.err.Error() }
func (e localReadinessError) Unwrap() error { return e.err }

// probeFailure is a worker failure. It carries the worker's diagnostics
// separately from its client-visible cause.
type probeFailure struct {
	message     string
	diagnostics string
}

func (f *probeFailure) Error() string {
	return "profile discovery failed: " + f.message
}

// probeDiagnostics is the diagnostics of a failure that keeps detail from its
// client-visible message, or "" for any other error: a worker failure's own
// log, or the cause of a readiness refusal, whose words name no host path.
func probeDiagnostics(err error) string {
	var failure *probeFailure
	if errors.As(err, &failure) {
		return failure.diagnostics
	}
	if _, refusal := core.RefusalOf(err); refusal {
		if chain := core.ErrorChain(err); len(chain) > 1 {
			return strings.Join(chain[1:], ": ")
		}
	}
	return ""
}

// DiscoveryIsUnsupported reports whether err is a discovery that no retry
// can make succeed: DiscoveryUnsupported anywhere in its chain.
func DiscoveryIsUnsupported(err error) bool {
	return errors.As(err, new(DiscoveryUnsupported))
}

func probeProfile(profileID string, profile *core.HarnessProfile, model *string, cancelled *atomic.Bool, sites ...core.SessionSite) (core.ProfileConfig, error) {
	executor := core.NewCancellableProcessExecutor(cancelled)
	return probeProfileOn(profileID, profile, model, core.HarnessHostCurrent(), func(timeout time.Duration) core.CommandExecutor {
		return executor.WithDeadline(timeout)
	}, sites...)
}

func probeProfileOn(profileID string, profile *core.HarnessProfile, model *string, host core.HarnessHost, withDeadline func(time.Duration) core.CommandExecutor, sites ...core.SessionSite) (core.ProfileConfig, error) {
	// The probe starts the harness here, so this machine's rules decide what it
	// reads, whatever system the profile's sessions run on.
	profile, err := profile.WithLocalHome()
	if err != nil {
		return core.ProfileConfig{}, err
	}
	site := core.ProfileOnlySite(core.ThisMachineOS())
	environment := profile.EnvironmentAt(site)
	_ = workerstaging.ApplyClaudeSetupToken(environment, profile, core.ClaudeOauthTokenPath(profileID), site)
	if err := profile.EnsureReadyAt(profileID, site); err != nil {
		return core.ProfileConfig{}, localReadinessError{err}
	}
	if profile.Kind == core.HarnessKindRiver {
		return accounts.RiverModels(profile, model, withDeadline(60*time.Second), sites...)
	}
	privateStage, err := core.CreateSecretStaging()
	if err != nil {
		return core.ProfileConfig{}, fmt.Errorf("create private profile discovery directory: %w", err)
	}
	// Rust's TempDir drop. The executor below has waited for the worker, and
	// killed its process group when cancelled, before this removes it.
	defer privateStage.Drop()
	root := privateStage.Path
	// The staged home and the probe spec carry the profile's logins and
	// environment.
	// Muse and OpenCode read `$XDG_CONFIG_HOME/<id>`, so their staged home
	// must carry that leaf name or the harness never sees the staged login.
	home := profile.Kind.HomeFromEnvironment(filepath.Join(root, "profile"))
	if _, err := workerstaging.StageProfileWithCatalog(profileID, profile, core.CanonicalSkillSources(profile.Kind), home, site, workerstaging.CatalogNetwork{}, workerstaging.FetchCatalogOverHTTPS, workerstaging.SharedCatalogCache{}); err != nil {
		return core.ProfileConfig{}, err
	}
	// Claude looks up a different Keychain item under the temporary config
	// directory. Give it the host login just as a session launch does.
	if err := workerstaging.StageClaudeKeychainLogin(profile, host, home, environment, withDeadline(accounts.KeychainReadTimeout)); err != nil {
		return core.ProfileConfig{}, err
	}
	cwd := filepath.Join(root, "workspace")
	if err := os.Mkdir(cwd, 0o777); err != nil {
		return core.ProfileConfig{}, err
	}
	executor := withDeadline(300 * time.Second)
	worker, err := workerstaging.WorkerBinaryFor(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}, executor)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	// Harnesses leave files in their temporary directory: OpenCode's Bun
	// runtime extracts native libraries there on every start and never
	// removes them. One inside the probe's root goes away with the probe.
	temporary := filepath.Join(root, "tmp")
	if err := os.Mkdir(temporary, 0o777); err != nil {
		return core.ProfileConfig{}, err
	}
	if environment == nil {
		environment = map[string]string{}
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		core.SetEnvironmentForTarget(environment, name, temporary, core.ThisMachineOS())
	}
	excludedEnvironment := profile.ExcludeHarnessEnvironment(environment)
	spec := core.ProfileProbeSpec{
		Harness:             profile.Kind,
		ProfileHome:         home,
		Environment:         environment,
		ExcludedEnvironment: excludedEnvironment,
		Cwd:                 cwd,
		Model:               model,
		HarnessRuntime:      core.LocalHarnessRuntime(),
	}
	path := filepath.Join(root, "probe.json")
	body, err := core.SerdeJSON(spec)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	if err := core.AtomicWrite(path, body); err != nil {
		return core.ProfileConfig{}, err
	}
	// The worker ends the probe when its input closes, so a daemon that dies
	// leaves no probe behind.
	command := core.NewCommandSpec(worker, []string{"worker", "discover-config", "--spec", path}).
		WithPurpose("discover profile configuration").
		WithKeepStdinOpen()
	output, err := executor.Execute(&command)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	diagnostics := strings.TrimSpace(core.LossyUTF8(output.Stderr))
	if output.Status == 0 && len(output.Stderr) > 0 {
		slog.Debug("profile discovery worker diagnostics", "harness", profile.Kind, "diagnostics", diagnostics)
	}
	if output.Status != 0 {
		// The worker's stderr is its log, which may hold raw harness output;
		// it stays here. What reaches a client is the cause the worker
		// printed on stdout.
		return core.ProfileConfig{}, &probeFailure{
			message:     discoveryFailureSummary(output.Stdout, output.Stderr),
			diagnostics: diagnostics,
		}
	}
	var choices core.ProfileConfig
	if err := json.Unmarshal(output.Stdout, &choices); err != nil {
		return core.ProfileConfig{}, fmt.Errorf("decode discovered configuration: %w", err)
	}
	return choices, nil
}

// discoveryFailureSummary is the reason a failed discovery worker gives a
// client: the cause it printed on stdout, else the head of its stderr. Either
// way the bridge's raw stderr tail is cut off, as the worker never lets it
// past its own log.
func discoveryFailureSummary(stdout, stderr []byte) string {
	cut := func(bytes []byte) string {
		head, _, _ := strings.Cut(core.LossyUTF8(bytes), core.BridgeStderrContext)
		return strings.TrimSpace(head)
	}
	for _, summary := range []string{cut(stdout), cut(stderr)} {
		if summary != "" {
			return summary
		}
	}
	return "harness exited unexpectedly; check daemon logs"
}

// choiceKey is Rust's `ChoiceKey`: discovered choices by profile, model
// (empty for the profile's default) and definition fingerprint.
type choiceKey struct {
	profile     string
	model       string
	fingerprint string
}

// choiceCache is Rust's `CHOICES`. Its entries live only as long as the
// daemon, so a restart always discovers again. Readers that iterate it sort
// the keys, as Rust's BTreeMap orders them (profile, model, fingerprint).
var choiceCache struct {
	mu      sync.Mutex
	choices map[choiceKey]core.ProfileConfig
}

func newChoiceKey(profile string, model *string, fingerprint string) choiceKey {
	key := choiceKey{profile: profile, fingerprint: fingerprint}
	if model != nil {
		key.model = *model
	}
	return key
}

// AdvertisedModels is each profile's most recently observed model list.
func AdvertisedModels() map[string][]core.SessionConfigChoice {
	choiceCache.mu.Lock()
	defer choiceCache.mu.Unlock()
	keys := slices.SortedFunc(maps.Keys(choiceCache.choices), func(a, b choiceKey) int {
		return cmp.Or(cmp.Compare(a.profile, b.profile), cmp.Compare(a.model, b.model), cmp.Compare(a.fingerprint, b.fingerprint))
	})
	newest := map[string]core.ProfileConfig{}
	for _, key := range keys {
		observed := choiceCache.choices[key]
		entry, ok := newest[key.profile]
		if !ok || observed.ObservedAt > entry.ObservedAt {
			newest[key.profile] = observed
		}
	}
	models := make(map[string][]core.SessionConfigChoice, len(newest))
	for profile, observed := range newest {
		models[profile] = slices.Clone(observed.Models)
	}
	return models
}

// loadChoices is Rust's `load`; false is None.
func loadChoices(profile string, model *string, fingerprint string) (core.ProfileConfig, bool) {
	choiceCache.mu.Lock()
	defer choiceCache.mu.Unlock()
	choices, ok := choiceCache.choices[newChoiceKey(profile, model, fingerprint)]
	return cloneChoices(choices), ok
}

// storeChoices is Rust's `store`.
func storeChoices(profile string, fingerprint string, model *string, choices *core.ProfileConfig) {
	choiceCache.mu.Lock()
	defer choiceCache.mu.Unlock()
	if choiceCache.choices == nil {
		choiceCache.choices = map[choiceKey]core.ProfileConfig{}
	}
	choiceCache.choices[newChoiceKey(profile, model, fingerprint)] = cloneChoices(*choices)
}

// cloneChoices is Rust's `ProfileConfig::clone`: the copy shares no slice
// with the original.
func cloneChoices(choices core.ProfileConfig) core.ProfileConfig {
	choices.Models = slices.Clone(choices.Models)
	choices.Efforts = slices.Clone(choices.Efforts)
	return choices
}
