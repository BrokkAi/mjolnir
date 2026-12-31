// Port of mj-daemon/src/daemon/process.rs: the manager target refresher.

package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// committedReceiver is a clone of the daemon's `watch::Receiver` of committed
// store publications: it remembers the version it has seen, so `changed`
// answers once for each publication.
type committedReceiver struct {
	watch *async.WatchCell[store.CommittedPublication]
	seen  uint64
}

// newCommittedReceiver is `state.committed.as_ref().expect(..).clone()`: a
// receiver that has seen what the watch holds now.
func newCommittedReceiver(watch *async.WatchCell[store.CommittedPublication]) *committedReceiver {
	_, version, _ := watch.Read()
	return &committedReceiver{watch: watch, seen: version}
}

// ready is closed once `changed` would answer: a publication the receiver has
// not seen arrived, or the sender is gone. Call stop when the wait ends.
func (c *committedReceiver) ready() (changed <-chan struct{}, stop func()) {
	subscribed, stopSubscription := c.watch.Subscribe()
	if _, version, closed := c.watch.Read(); version != c.seen || closed {
		stopSubscription()
		return closedSignal, func() {}
	}
	return subscribed, stopSubscription
}

// take is `changed().await` after `ready` fired: whether a publication came
// (and is now seen), and whether the sender is gone.
func (c *committedReceiver) take() (changed bool, closed bool) {
	_, version, senderGone := c.watch.Read()
	if version != c.seen {
		c.seen = version
		return true, false
	}
	return false, senderGone
}

// awaitBlocking is `spawn_blocking(work).await` inside a future that a
// `select!` drops when cancellation fires: it gives up waiting, and the work
// finishes by itself, when cancellation comes first.
func awaitBlocking[T any](cancellation context.Context, work func() T) (value T, joinErr error, cancelled bool) {
	handle := core.SpawnBlocking(work)
	select {
	case <-handle.Done():
		value, joinErr = handle.Join(context.Background())
		return value, joinErr, false
	case <-cancellation.Done():
		var none T
		return none, nil, true
	}
}

// cloneProviderAuthCache is `ProviderAuthCache::clone`.
func cloneProviderAuthCache(cache providerAuthCache) providerAuthCache {
	return providerAuthCache{
		files:   maps.Clone(cache.files),
		schemes: maps.Clone(cache.schemes),
		parses:  cache.parses,
	}
}

func spawnManagerTargetRefresher(targetsArg *async.WatchSender[[]sessiontypes.RelaySessionTarget], cancellation context.Context, state *RuntimeState) *core.JoinHandle[struct{}] {
	return core.Spawn(func() struct{} {
		if state.committed == nil {
			panic("daemon owns the writer")
		}
		committed := newCommittedReceiver(state.committed)
		revisions := state.Revisions()
		defer revisions.Close()
		profileUpdates := state.sessionManager.CredentialWakes.SubscribeProfileUpdates()
		defer profileUpdates.Close()
		refresh, stopRefresh := startInterval(500 * time.Millisecond)
		defer stopRefresh()
		var installed *pollableWorkerInputs
		// installedWithoutStore: a target of the installed inputs lacks its
		// recovery plan because the store failed. Without that plan its actor
		// can neither restart a dead worker nor settle a pending boot, so each
		// tick prepares the targets again until the store answers.
		installedWithoutStore := false
		type credentialKey struct {
			inputs  *pollableWorkerInputs
			schemes map[string]bool
			closing closingSnapshot
			staged  *refresherStagedSources
		}
		var credentialInstalled *credentialKey
		var auth providerAuthCache
		var authProfiles *map[string]core.HarnessProfile
		var snapshot configRefreshSnapshot
		var staged *refresherStagedSources
		removedTasks := async.NewJoinSet[string]()
		defer func() {
			removedTasks.AbortAll()
			for {
				if _, joined := removedTasks.JoinNext(context.Background()); !joined {
					return
				}
			}
		}()
		removedInflight := removedHostRefreshes{}
		// Startup recovery loaded the sessions before this refresher starts.
		// Verify configuration is still readable before using it as evidence.
		startupConfigMatches := func() bool {
			loaded, joinErr := core.SpawnBlocking(func() async.Result[core.Config] {
				config, err := core.ConfigLoad()
				return async.Result[core.Config]{Value: config, Err: err}
			}).Join(context.Background())
			switch {
			case joinErr != nil:
				slog.Error("startup configuration reader panicked", "error", joinErr)
				return false
			case loaded.Err != nil:
				slog.Warn("could not read configuration for startup removed-host observation", "error", loaded.Err)
				return false
			}
			current := withOwner(state, func(owner *runtimeStateOwner) core.Config { return owner.controller().Config })
			return core.ValueEqual(current, loaded.Value)
		}()
		if startupConfigMatches {
			enqueueRemovedHosts(state, removedTasks, removedInflight)
		}
		for {
			if cancellation.Err() != nil {
				return struct{}{}
			}
			type available struct {
				inputs *pollableWorkerInputs
				err    error
			}
			current := withOwner(state, func(owner *runtimeStateOwner) available {
				if err := owner.ensureAvailable(); err != nil {
					return available{err: err}
				}
				return available{inputs: owner.pollableWorkerInputs()}
			})
			if current.err != nil {
				slog.Error("daemon durable state is unavailable; shutting down", "error", current.err)
				cancelToken(cancellation)
				return struct{}{}
			}
			inputs := current.inputs
			workerController := inputs.controller()
			state.sessionManager.UpdateModelPolicies(&workerController.Config, &workerController.State)
			if installed != inputs || installedWithoutStore {
				prepared, joinErr, cancelled := awaitBlocking(cancellation, inputs.prepare)
				if cancelled {
					return struct{}{}
				}
				if joinErr != nil {
					slog.Error("worker target preparation failed", "error", joinErr)
					cancelToken(cancellation)
					return struct{}{}
				}
				refreshed := prepared.targets
				retained := map[string]struct{}{}
				for index := range refreshed {
					retained[refreshed[index].SessionID] = struct{}{}
				}
				type installation struct {
					viewsChanged bool
					current      bool
				}
				outcome := withOwner(state, func(owner *runtimeStateOwner) installation {
					// A lifecycle may have claimed a target while its commands
					// were being prepared. Only the owner can authorize install.
					if owner.pollableWorkerInputs() != inputs {
						return installation{}
					}
					if installed == nil {
						logRelayActorsLaunched(refreshed)
					}
					targetsArg.SendIfModified(func(held *[]sessiontypes.RelaySessionTarget) bool {
						if core.ValueEqual(*held, refreshed) {
							return false
						}
						*held = refreshed
						return true
					})
					// Same lock as the install, so a view is published only
					// while its actor is still wanted.
					state.rejectedLogins.Mu.Lock()
					state.rejectedLogins.Logins.RetainHeldLogins(func(id string) bool {
						_, wanted := retained[id]
						return wanted
					})
					state.rejectedLogins.Mu.Unlock()
					return installation{viewsChanged: owner.installRelaySessions(maps.Clone(retained)), current: true}
				})
				if !outcome.current {
					continue
				}
				if outcome.viewsChanged {
					state.publishRevision()
				}
				state.ReviewHost().RetainSessions(retained)
				installed, installedWithoutStore = inputs, prepared.storeFailed
			}
			// Publish worker targets before probing profile homes for credential sync.
			config := workerController.Config
			if authProfiles == nil || !core.ValueEqual(*authProfiles, config.Profiles) {
				cache := cloneProviderAuthCache(auth)
				profiles := config.Profiles
				refreshedCache, joinErr, cancelled := awaitBlocking(cancellation, func() providerAuthCache {
					cache.refresh(&config)
					return cache
				})
				if cancelled {
					return struct{}{}
				}
				if joinErr != nil {
					slog.Error("provider refresh task stopped", "error", joinErr)
					cancelToken(cancellation)
					return struct{}{}
				}
				auth = refreshedCache
				authProfiles = &profiles
				state.mailboxWake.wakeUnchecked()
			}
			closing := withOwner(state, func(owner *runtimeStateOwner) closingSnapshot {
				return owner.closingSessions()
			})
			if staged == nil || staged.inputs != inputs {
				wakes := state.sessionManager.CredentialWakes
				observed, joinErr, cancelled := awaitBlocking(cancellation, func() sessionruntime.StagedCredentialSessions {
					return inputs.stagedCredentialsWithCache(wakes, cancellation, false)
				})
				if cancelled {
					return struct{}{}
				}
				if joinErr != nil {
					slog.Error("credential staging observation stopped", "error", joinErr)
					cancelToken(cancellation)
					return struct{}{}
				}
				staged = &refresherStagedSources{inputs: inputs, staged: observed}
			}
			stagedNow := staged.staged
			stagedChanged := credentialInstalled == nil || credentialInstalled.staged != staged
			if stagedChanged && credentialInstalled != nil && credentialInstalled.staged != nil && core.ValueEqual(credentialInstalled.staged.staged, stagedNow) {
				credentialInstalled.staged = staged
				stagedChanged = false
			}
			if credentialInstalled == nil ||
				credentialInstalled.inputs != inputs ||
				!maps.Equal(credentialInstalled.schemes, auth.schemes) ||
				!credentialInstalled.closing.equal(closing) ||
				stagedChanged {
				credentialsKey := credentialKey{
					inputs:  inputs,
					schemes: maps.Clone(auth.schemes),
					closing: closing,
					staged:  staged,
				}
				schemes := maps.Clone(auth.schemes)
				stagedCopy := maps.Clone(stagedNow)
				prepared, joinErr, cancelled := awaitBlocking(cancellation, func() []core.CredentialSyncTarget {
					return inputs.prepareCredentials(schemes, stagedCopy)
				})
				if cancelled {
					return struct{}{}
				}
				if joinErr != nil {
					slog.Error("credential target preparation stopped", "error", joinErr)
					cancelToken(cancellation)
					return struct{}{}
				}
				installedNow := withOwner(state, func(owner *runtimeStateOwner) bool {
					return owner.installCredentials(inputs, closing, prepared, state.credentialTargets, state.sessionManager.CredentialWakes)
				})
				if !installedNow {
					continue
				}
				credentialInstalled = &credentialsKey
			}
			committedChanged, stopCommitted := committed.ready()
			var removedReady <-chan struct{}
			if !removedTasks.IsEmpty() {
				removedReady = removedTasks.Ready()
			}
			stopped := func() bool {
				defer stopCommitted()
				select {
				case <-cancellation.Done():
					return true
				case <-removedReady:
					result, joined := removedTasks.TryJoinNext()
					if !joined {
						return false
					}
					id, failed := removedInflight.joined(result)
					if failed {
						slog.Error("removed-host observation stopped", "session_id", id, "error", result.Err)
					}
				case <-committedChanged:
					changed, senderGone := committed.take()
					if senderGone && !changed {
						slog.Error("database publication feed stopped")
						cancelToken(cancellation)
						return true
					}
					if changed {
						state.publishRevision()
					}
				case <-revisions.ChangedReady():
					if err := revisions.Changed(cancellation); err != nil {
						return true
					}
				case <-profileUpdates.ChangedReady():
					if err := profileUpdates.Changed(cancellation); err != nil {
						return true
					}
					staged = nil
				case <-refresh:
					return refreshDaemonConfiguration(cancellation, state, inputs, &auth, &authProfiles, &staged, &snapshot, removedTasks, removedInflight)
				}
				return false
			}()
			if stopped {
				return struct{}{}
			}
		}
	})
}

// refresherStagedSources is the credential sources the refresher observed for
// one set of worker inputs.
type refresherStagedSources struct {
	inputs *pollableWorkerInputs
	staged sessionruntime.StagedCredentialSessions
}

type refreshFile struct {
	path   string
	exists bool
	hash   [sha256.Size]byte
}

// A read failure other than absence must never produce a cache hit.
func readRefreshFile(path string) (refreshFile, []byte, error) {
	data, err := core.ReadSharedFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return refreshFile{path: path}, nil, err
	}
	if err != nil {
		return refreshFile{}, nil, err
	}
	return refreshFile{path: path, exists: true, hash: sha256.Sum256(data)}, data, nil
}

type configRefreshSnapshot struct {
	config, secrets, prefs refreshFile
	installed              core.SharedSnapshot[core.Config]
	recent                 *core.RecentLaunch
}

func (s *configRefreshSnapshot) loadConfig(path string, installed core.SharedSnapshot[core.Config]) (core.Config, error) {
	secrets := core.SecretsPathBeside(path)
	c, cData, cErr := readRefreshFile(path)
	k, kData, kErr := readRefreshFile(secrets)
	if c.path != "" && k.path != "" && c == s.config && k == s.secrets && installed.PtrEq(s.installed) {
		return *installed.Get(), nil
	}
	s.config, s.secrets = refreshFile{}, refreshFile{}
	if c.path == "" {
		return core.Config{}, fmt.Errorf("read Mjolnir config %s: %w", path, cErr)
	}
	resolver := core.SecretResolverFromSecretsBytes(secrets, kData, kErr)
	config, err := core.ConfigLoadFromBytes(path, cData, c.exists, &resolver)
	if err != nil {
		return core.Config{}, err
	}
	if k.path != "" {
		s.config, s.secrets = c, k
	}
	return config.WithLocalTargets(), nil
}

func (s *configRefreshSnapshot) loadRecent(path string, held *core.RecentLaunch) (*core.RecentLaunch, error) {
	file, body, readErr := readRefreshFile(path)
	if file.path != "" && file == s.prefs && held == s.recent {
		return held, nil
	}
	s.prefs = refreshFile{}
	if file.path == "" {
		return nil, fmt.Errorf("read fast-start preferences: %w", readErr)
	}
	preferences, err := core.GoPreferencesLoadBytes(body, file.exists)
	if err != nil {
		return nil, err
	}
	s.prefs = file
	return preferences.Recent, nil
}

// refreshDaemonConfiguration is the `refresh.tick()` arm of the target
// refresher: observe the staged credentials, re-read the configuration and the
// recent launch, and install them. It reports whether the refresher stops.
func refreshDaemonConfiguration(
	cancellation context.Context,
	state *RuntimeState,
	inputs *pollableWorkerInputs,
	auth *providerAuthCache,
	authProfiles **map[string]core.HarnessProfile,
	stagedSources **refresherStagedSources,
	snapshot *configRefreshSnapshot,
	removedTasks *async.JoinSet[string],
	removedInflight removedHostRefreshes,
) (stop bool) {
	wakes := state.sessionManager.CredentialWakes
	observed, joinErr, cancelled := awaitBlocking(cancellation, func() sessionruntime.StagedCredentialSessions {
		return inputs.stagedCredentialsWithCache(wakes, cancellation, true)
	})
	if cancelled {
		return true
	}
	if joinErr != nil {
		slog.Error("credential staging observation stopped", "error", joinErr)
		cancelToken(cancellation)
		return true
	}
	inactivity := state.configMutation.Lock()
	defer state.configMutation.Unlock()
	next := *snapshot
	installed := withOwner(state, func(owner *runtimeStateOwner) core.SharedSnapshot[core.Config] { return owner.configSnapshot })
	cache := cloneProviderAuthCache(*auth)
	type refreshedConfiguration struct {
		config        core.Config
		cache         providerAuthCache
		recentChanged bool
	}
	refreshed, joinErr, cancelled := awaitBlocking(cancellation, func() async.Result[refreshedConfiguration] {
		config, err := next.loadConfig(core.ConfigPath(), installed)
		if err != nil {
			return async.Result[refreshedConfiguration]{Err: err}
		}
		recentChanged, err := func() (bool, error) {
			// Serialize the cache refresh with create's persisted write so
			// a refresh cannot reinstall an older file snapshot.
			state.recentLaunchUpdate.Lock()
			defer state.recentLaunchUpdate.Unlock()
			held := state.recentLaunch.Borrow()
			recent, err := next.loadRecent(core.GoPreferencesPath(), held)
			if err != nil {
				return false, err
			}
			if recent == held {
				next.recent = held
				return false, nil
			}
			changed := state.recentLaunch.SendIfModified(func(held **core.RecentLaunch) bool {
				if sharedValuesEqual(*held, recent) {
					return false
				}
				*held = recent
				return true
			})
			next.recent = state.recentLaunch.Borrow()
			return changed, nil
		}()
		if err != nil {
			return async.Result[refreshedConfiguration]{Err: err}
		}
		cache.refresh(&config)
		return async.Result[refreshedConfiguration]{Value: refreshedConfiguration{config: config, cache: cache, recentChanged: recentChanged}}
	})
	if cancelled {
		return true
	}
	switch {
	case joinErr != nil:
		slog.Error("daemon configuration reader failed", "error", joinErr)
		cancelToken(cancellation)
		return true
	case refreshed.Err != nil:
		slog.Warn("could not refresh daemon configuration", "error", alternateText(refreshed.Err))
		return false
	}
	config, cache, recentChanged := refreshed.Value.config, refreshed.Value.cache, refreshed.Value.recentChanged
	state.configureInactivity(inactivity, config.Advanced.AutoAfkMinutes)
	if *stagedSources == nil || (*stagedSources).inputs != inputs || !core.ValueEqual((*stagedSources).staged, observed) {
		*stagedSources = &refresherStagedSources{inputs: inputs, staged: observed}
	}
	*auth = cache
	profiles := config.Profiles
	*authProfiles = &profiles
	reviewConfig := state.reviewConfig.Lock()
	*reviewConfig = core.DeepClone(config.Review)
	state.reviewConfig.Unlock()
	changed := withOwner(state, func(owner *runtimeStateOwner) bool {
		changed := !core.ValueEqual(owner.controller().Config, config)
		owner.installConfig(config)
		next.installed = owner.configSnapshot
		return changed
	})
	*snapshot = next
	if changed || recentChanged {
		state.publishRevision()
	}
	enqueueRemovedHosts(state, removedTasks, removedInflight)
	return false
}

// startInterval is `tokio::time::interval(period)` with
// `MissedTickBehavior::Delay`: the first tick is ready at once, then one comes
// every period, and a tick the loop was too slow to take is not repeated.
// stop ends the interval.
func startInterval(period time.Duration) (ticks <-chan struct{}, stop func()) {
	out := make(chan struct{}, 1)
	out <- struct{}{}
	ticker := time.NewTicker(period)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ticker.C:
				select {
				case out <- struct{}{}:
				default:
				}
			case <-done:
				ticker.Stop()
				return
			}
		}
	}()
	var stopped bool
	return out, func() {
		if !stopped {
			stopped = true
			close(done)
		}
	}
}
