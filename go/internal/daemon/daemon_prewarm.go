// Port of mj-daemon/src/daemon/prewarm.rs.

// Reviewer prewarm: stage the shareable content of every profile a reviewer
// may use on each remote host that runs a session, ahead of the review that
// needs it, so a later `request_review` waits for its private bundle only.
//
// The daemon derives what to warm from durable session records, so a new
// daemon starts from the same facts as the one it replaced and holds no
// admission while it works: handoff cancels it, and the next daemon plans
// again from the records. The receiver owns deduplication of overlapping
// content across sessions, aliases and accounts; this only decides when a
// host is offered the content again.
//
// A host is warm for one profile fingerprint and one launch-upload
// generation. Sessions on the host do not matter: the store is the host's.
// A real launch that had to send shared objects advances the generation (its
// host lacked content a prewarm believed present), which makes the host due
// once more. Only a prewarm that finished without failure counts, and a
// failed one waits out a growing delay before the same facts plan it again.

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A host as the receiver sees it: account and connection options, as given.
//
// Rust's key is the tuple (destination, ssh_args); a Go struct holding a
// slice is not comparable, so the key is the tuple's length-prefixed string
// encoding (destination, then each argument).
type hostKey = string

func prewarmHostKey(ssh *core.SshTarget) hostKey {
	var key strings.Builder
	for _, part := range append([]string{ssh.Destination}, ssh.SSHArgs...) {
		key.WriteString(strconv.Itoa(len(part)))
		key.WriteByte(':')
		key.WriteString(part)
	}
	return key.String()
}

func hostLabel(ssh *core.SshTarget) string {
	return fmt.Sprintf("%s %s", ssh.Destination, strings.Join(ssh.SSHArgs, " "))
}

// Delays after the first, second, ... consecutive failure of one host; the
// last repeats. The worker prewarm and the capacity poller share them.
var hostRetryDelays = [6]time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 240 * time.Second, 480 * time.Second, 900 * time.Second}

// What a finished prewarm answered for: the profile set it offered and the
// host's launch-upload generation when it began.
type coverage struct {
	fingerprint string
	generation  uint64
}

type backoff struct {
	fingerprint string
	generation  uint64
	attempts    int
	retryAt     time.Time
}

// Which hosts are warm, failing, or being warmed. Every decision about a host
// is made here.
//
// Rust derives: Default
type ledger struct {
	covered map[hostKey]coverage
	backoff map[hostKey]backoff
	running map[hostKey]struct{}
}

// newLedger is `Ledger::default()`: no host known.
func newLedger() ledger {
	return ledger{
		covered: map[hostKey]coverage{},
		backoff: map[hostKey]backoff{},
		running: map[hostKey]struct{}{},
	}
}

func (l *ledger) isDue(key hostKey, fingerprint string, generation uint64, now time.Time) bool {
	if _, running := l.running[key]; running {
		return false
	}
	facts := func(f string, g uint64) bool { return f == fingerprint && g == generation }
	if covered, ok := l.covered[key]; ok && facts(covered.fingerprint, covered.generation) {
		return false
	}
	// A changed fingerprint or generation is new information that ends
	// the wait.
	waiting, ok := l.backoff[key]
	return !(ok && facts(waiting.fingerprint, waiting.generation) && now.Before(waiting.retryAt))
}

// Record how a prewarm ended. A cancelled one says nothing about the
// host.
func (l *ledger) finish(plan *hostPlan, failed bool, cancelled bool, now time.Time) {
	delete(l.running, plan.key)
	if cancelled {
		return
	}
	if failed {
		attempts := 1
		if previous, ok := l.backoff[plan.key]; ok && previous.fingerprint == plan.fingerprint && previous.generation == plan.generation {
			attempts = previous.attempts + 1
		}
		delay := hostRetryDelays[min(attempts-1, len(hostRetryDelays)-1)]
		delete(l.covered, plan.key)
		l.backoff[plan.key] = backoff{
			fingerprint: plan.fingerprint,
			generation:  plan.generation,
			attempts:    attempts,
			retryAt:     now.Add(delay),
		}
		return
	}
	delete(l.backoff, plan.key)
	l.covered[plan.key] = coverage{fingerprint: plan.fingerprint, generation: plan.generation}
}

// The soonest moment a waiting host may be tried again. A wait that has
// already ended is the planner's to act on, not a reason to wake.
func (l *ledger) nextRetry(now time.Time) (time.Time, bool) {
	var soonest time.Time
	found := false
	for _, waiting := range l.backoff {
		if waiting.retryAt.After(now) && (!found || waiting.retryAt.Before(soonest)) {
			soonest, found = waiting.retryAt, true
		}
	}
	return soonest, found
}

// One host's turn: the session whose record the transfer is staged from, and
// the facts that made the host due.
type hostPlan struct {
	key   hostKey
	label string
	ssh   core.SshTarget
	// A session on the host whose record the transfer is staged from.
	representative string
	fingerprint    string
	// The host's launch-upload generation, read before the prewarm begins so
	// that an upload during it is never taken as covered.
	generation uint64
}

// The hosts that run a running, non-reviewer session and are not warm for
// this fingerprint and generation, or waiting after a failure.
func planHosts(sessions *core.SnapshotMap[string, core.SessionRecord], reviewers map[string]struct{}, ledger *ledger, fingerprint string, now time.Time, generation func(*core.SshTarget) uint64, locate func(*core.SessionRecord) (core.SshTarget, bool)) []hostPlan {
	hosts := map[hostKey]hostPlan{}
	for id, session := range sessions.All() {
		if _, reviewer := reviewers[id]; session.State != core.SessionStateRunning || reviewer {
			continue
		}
		ssh, located := locate(session)
		if !located {
			continue
		}
		key := prewarmHostKey(&ssh)
		if _, planned := hosts[key]; planned {
			continue
		}
		hostGeneration := generation(&ssh)
		if !ledger.isDue(key, fingerprint, hostGeneration, now) {
			continue
		}
		hosts[key] = hostPlan{
			key:            key,
			label:          hostLabel(&ssh),
			ssh:            ssh,
			representative: id,
			fingerprint:    fingerprint,
			generation:     hostGeneration,
		}
	}
	plans := make([]hostPlan, 0, len(hosts))
	for _, plan := range hosts {
		plans = append(plans, plan)
	}
	// Rust's BTreeMap visits the tuple keys in order: destination, then the
	// arguments.
	slices.SortFunc(plans, func(a, b hostPlan) int {
		if byDestination := cmp.Compare(a.ssh.Destination, b.ssh.Destination); byDestination != 0 {
			return byDestination
		}
		return slices.Compare(a.ssh.SSHArgs, b.ssh.SSHArgs)
	})
	return plans
}

type hostResult struct {
	plan     hostPlan
	failures []struct {
		V0 string
		V1 string
	}
	// The daemon stopped the prewarm; it neither warmed nor failed the host.
	cancelled bool
}

// One host's prewarm: every profile in turn, off the runtime. The process
// executor stops on a flag, which the daemon's token sets; the flag's watcher
// ends with the transfer.
func prewarmHost(ctx context.Context, plan hostPlan, session core.SessionRecord, config core.Config, profiles []string, token context.Context) hostResult {
	var stop atomic.Bool
	finished, finish := context.WithCancel(context.Background())
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-token.Done():
			stop.Store(true)
		case <-finished.Done():
		}
	}()
	host := plan.label
	type profileFailure = struct {
		V0 string
		V1 string
	}
	// The blocking work ends at the next profile once the flag is set, so the
	// wait is for work the daemon has already told to stop.
	failures, joinErr := core.SpawnBlocking(func() []profileFailure {
		executor := core.NewCancellableProcessExecutor(&stop)
		var failures []profileFailure
		for _, profile := range profiles {
			// Staging a profile copies its trees and may fetch a catalog, work
			// the process executor cannot interrupt, so a cancelled daemon
			// stops before the next profile rather than after all of them.
			if executor.CancellationRequested() {
				break
			}
			// A profile that cannot launch a reviewer has nothing to warm;
			// readiness reads its files, so it is decided here, off the runtime.
			candidate, enabled := config.EnabledProfile(profile)
			if !enabled || candidate.EnsureReadyAt(profile, core.ProfileOnlySite(plan.ssh.Os)) != nil {
				continue
			}
			outcome, err := workerstaging.PrewarmProfileContent(&config, &session, profile, executor)
			switch {
			case err == nil:
				if skipped, ok := outcome.(workerstaging.PrewarmOutcomeNotApplicable); ok {
					slog.Debug("reviewer profile prewarm skipped", "host", host, "profile_id", profile, "reason", skipped.Reason)
				} else {
					slog.Debug("reviewer profile prewarm finished", "host", host, "profile_id", profile)
				}
			case executor.CancellationRequested():
				slog.Debug("reviewer profile prewarm cancelled", "host", host, "profile_id", profile, "error", errorChainText(err))
				return failures
			default:
				failures = append(failures, profileFailure{profile, errorChainText(err)})
			}
		}
		return failures
	}).Join(context.Background())
	if joinErr != nil {
		failures = []profileFailure{{"", fmt.Sprintf("prewarm task failed: %v", joinErr)}}
	}
	finish()
	<-watcherDone
	return hostResult{plan: plan, failures: failures, cancelled: token.Err() != nil}
}

func prewarmSpawn(state *RuntimeState, cancellation context.Context) *core.JoinHandle[struct{}] {
	return core.Spawn(func() struct{} {
		revisions := state.Revisions()
		defer revisions.Close()
		known := newLedger()
		type failureKey struct {
			host    hostKey
			profile string
		}
		lastFailures := map[failureKey]string{}
		tasks := async.NewJoinSet[hostResult]()
		defer func() {
			tasks.AbortAll()
			for {
				if _, joined := tasks.JoinNext(context.Background()); !joined {
					return
				}
			}
		}()
		// record is what a finished host changes: the ledger and the notices.
		record := func(result hostResult) {
			plan, failures, cancelled := result.plan, result.failures, result.cancelled
			known.finish(&plan, len(failures) > 0, cancelled, time.Now())
			if cancelled {
				return
			}
			// A profile that no longer fails may fail again later
			// with a notice of its own; a clean host has none.
			for key := range lastFailures {
				if key.host == plan.key && !slices.ContainsFunc(failures, func(failure struct{ V0, V1 string }) bool { return failure.V0 == key.profile }) {
					delete(lastFailures, key)
				}
			}
			for _, failure := range failures {
				profile, failureText := failure.V0, failure.V1
				slog.Warn("could not prewarm a reviewer profile", "host", plan.label, "profile_id", profile, "error", failureText)
				key := failureKey{host: plan.key, profile: profile}
				if previous, ok := lastFailures[key]; !ok || previous != failureText {
					state.pushNoticef(plan.representative, "Could not prepare reviewer profile %s on %s: %s", profile, plan.label, failureText)
					lastFailures[key] = failureText
				}
			}
		}
		for {
			config := WithConfigOf(state, func(config *core.Config) core.Config { return *config })
			records := withOwner(state, func(owner *runtimeStateOwner) core.SnapshotMap[string, core.SessionRecord] {
				running := core.NewSnapshotMap[string, core.SessionRecord]()
				for id := range owner.indexes.running.All() {
					child := owner.controller().State.Subagents.GetShared(id)
					if child != nil && child.Kind == core.SubagentKindReviewer {
						continue
					}
					if session, ok := owner.controller().State.Sessions.Get(id); ok {
						running.Insert(id, session)
					}
				}
				return running
			})
			// Every profile a reviewer may be given: the enabled ones. This
			// depends on the configuration alone and does no I/O here; a
			// profile that is not ready is skipped where the work runs, off
			// the runtime. A configuration change is what makes the set new.
			var homes, profiles []string
			for id, profile := range config.EnabledProfiles() {
				homes = append(homes, fmt.Sprintf("%s=%s", id, profile.Home))
				profiles = append(profiles, id)
			}
			fingerprint := strings.Join(homes, ",")
			now := time.Now()
			plans := planHosts(&records, nil, &known, fingerprint, now,
				workerstaging.ProfileUploadGeneration,
				func(session *core.SessionRecord) (core.SshTarget, bool) {
					if session.Target == nil {
						return core.SshTarget{}, false
					}
					backend, err := targets.BackendLocator(session.Target, session, &config)
					if err != nil {
						return core.SshTarget{}, false
					}
					ssh := workerstaging.SharedContentSSH(&backend)
					if ssh == nil {
						return core.SshTarget{}, false
					}
					return *ssh, true
				})
			for _, plan := range plans {
				session, ok := records.Get(plan.representative)
				if !ok {
					continue
				}
				known.running[plan.key] = struct{}{}
				tasks.Spawn(cancellation, func(token context.Context) hostResult {
					return prewarmHost(token, plan, session, config, profiles, token)
				})
			}
			retryAt, hasRetry := known.nextRetry(now)

			// The tasks, the configuration revisions and the retry timer are
			// waited on together; each waiter is joined below, and a result a
			// waiter took is recorded whichever event ended the wait.
			waitCtx, stopWaiting := context.WithCancel(cancellation)
			type joinedTask struct {
				result async.JoinResult[hostResult]
				ok     bool
			}
			joining := !tasks.IsEmpty()
			joinedTasks := make(chan joinedTask, 1)
			if joining {
				go func() {
					result, ok := tasks.JoinNext(waitCtx)
					joinedTasks <- joinedTask{result: result, ok: ok}
				}()
			}
			changes := make(chan error, 1)
			go func() { changes <- revisions.Changed(waitCtx) }()
			var retryTimer *time.Timer
			var retry <-chan time.Time
			if hasRetry {
				// A host that failed is tried again when its wait ends.
				retryTimer = time.NewTimer(time.Until(retryAt))
				retry = retryTimer.C
			}
			var joinedResult *joinedTask
			var changed error
			changedTaken := false
			joinedTaken := !joining
			select {
			case <-cancellation.Done():
			case result := <-joinedTasks:
				joinedTaken = true
				joinedResult = &result
			case changed = <-changes:
				changedTaken = true
			case <-retry:
			}
			stopWaiting()
			if retryTimer != nil {
				retryTimer.Stop()
			}
			if !changedTaken {
				changed = <-changes
			}
			if !joinedTaken {
				result := <-joinedTasks
				joinedResult = &result
			}
			if cancellation.Err() != nil {
				return struct{}{}
			}
			if joinedResult != nil && joinedResult.ok {
				if joinedResult.result.Err != nil {
					slog.Error("reviewer prewarm task stopped", "error", joinedResult.result.Err)
				} else {
					record(joinedResult.result.Value)
				}
			}
			// The feed's sender is gone: nothing more will be planned. The
			// other error is the wait this loop ended itself.
			if errors.Is(changed, async.ErrChannelClosed) {
				return struct{}{}
			}
		}
	})
}
