// Port of mj-github-watch/src/service.rs.

package githubwatch

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

const (
	itemsPerPage                = 100
	mergeCloseToleranceMs int64 = 5_000
	repositoryConcurrency       = 4
	apiTimeout                  = 20 * time.Second
	configRecheckInterval       = 5 * time.Second
	minInterval                 = 10 * time.Second
	maxInterval                 = 60 * 60 * time.Second
)

// githubResponseLimit is the largest GitHub REST API response body read
// (Rust's `8 * 1024 * 1024`, written twice in GithubApi::get).
const githubResponseLimit = 8 * 1024 * 1024

// pollControl is the live "GitHub events enabled" check a poll consults
// before each step (Rust's PollControl, an `Arc<dyn Fn() -> bool>`).
type pollControl struct {
	enabled func() bool
}

func newPollControl(enabled func() bool) pollControl {
	return pollControl{enabled: enabled}
}

func (c pollControl) checkEnabled() error {
	if c.enabled() {
		return nil
	}
	return githubEventsDisabled{}
}

// githubEventsDisabled is the error a poll stops with when GitHub events are
// disabled while it runs.
type githubEventsDisabled struct{}

func (githubEventsDisabled) Error() string { return "GitHub events disabled during poll" }

func isGithubEventsDisabled(err error) bool {
	return errors.As(err, new(githubEventsDisabled))
}

// GithubWatchHost is the daemon capabilities used by the GitHub watch
// service.
type GithubWatchHost interface {
	GithubWatchSnapshot() GithubWatchSnapshot

	// GithubEventsEnabled checks the live setting so disabling delivery
	// stops an in-flight poll.
	GithubEventsEnabled() bool

	// GithubTokenForSession is the GitHub token the session itself may use,
	// nil when it has none. A subscription is authorized by it alone.
	GithubTokenForSession(ctx context.Context, sessionID string) (*string, error)

	// GithubTokenForRepository is the GitHub token for polling owner/repo
	// on behalf of sessionID, nil when the host has none (Rust's
	// `github_token_for_repository`, which has no doc comment).
	GithubTokenForRepository(ctx context.Context, owner, repo, sessionID string) (*string, error)
}

// GithubWatchSnapshot is a single runtime projection of watch settings and
// session state.
type GithubWatchSnapshot struct {
	Enabled bool
	Config  core.GithubWatchConfig
	State   core.StateState
}

// GithubSubscribeResult is the issue or pull request registered for a
// session.
type GithubSubscribeResult struct {
	Owner        string `json:"owner"`
	Repo         string `json:"repo"`
	Number       int64  `json:"number"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	URL          string `json:"url"`
	SubscribedAt string `json:"subscribed_at"`
}

// SubscribeSession hydrates the issue or pull request target names and
// subscribes the session to what happens to it from now on, as a
// participant. It never demotes a subscription the session already holds as
// the item's creator.
func SubscribeSession(ctx context.Context, host GithubWatchHost, sessionID, target string) (GithubSubscribeResult, error) {
	return SubscribeSessionAt(ctx, host, sessionID, target, nil)
}

// SubscribeSessionAt is SubscribeSession for a request the daemon took at
// requestedAtMs (nil, or not positive, for now): a replay after a daemon
// handoff keeps the original subscription cutoff.
func SubscribeSessionAt(ctx context.Context, host GithubWatchHost, sessionID, target string, requestedAtMs *int64) (GithubSubscribeResult, error) {
	snapshot := host.GithubWatchSnapshot()
	session, err := checkedSubscriptionOwner(&snapshot, sessionID)
	if err != nil {
		return GithubSubscribeResult{}, err
	}
	target = strings.TrimSpace(target)
	normalized := target
	if target != "" && !strings.ContainsFunc(target, func(r rune) bool { return r < '0' || r > '9' }) {
		normalized = "#" + target
	}
	references := core.GithubReferences(normalized)
	validReference := len(references) == 1 && references[0].Start == 0 && references[0].Number > 0 && func() bool {
		suffix := normalized[len(references[0].Text):]
		return suffix == "" ||
			(strings.HasPrefix(asciiLowercase(references[0].Text), "https://") &&
				(suffix[0] == '/' || suffix[0] == '?' || suffix[0] == '#') &&
				!strings.ContainsFunc(suffix, unicode.IsSpace))
	}()
	if !validReference {
		return GithubSubscribeResult{}, errors.New("expected one GitHub issue or pull request reference")
	}
	reference := references[0]
	if reference.Number > math.MaxInt64 {
		return GithubSubscribeResult{}, errors.New("GitHub item number is too large")
	}
	number := int64(reference.Number)
	var owner, repo string
	if reference.Owner != nil && reference.Repo != nil {
		owner, repo = asciiLowercase(*reference.Owner), asciiLowercase(*reference.Repo)
	} else {
		repositories := sessionGithubRepositories(session)
		if len(repositories) != 1 {
			return GithubSubscribeResult{}, errors.New("specify owner/repo#number or a full GitHub URL when the session does not have exactly one GitHub repository")
		}
		owner, repo = repositories[0].Owner, repositories[0].Repo
	}
	clear, err := requestClearState(sessionID, requestedAtMs)
	if err != nil {
		return GithubSubscribeResult{}, err
	}
	if clear.beforeClear {
		return GithubSubscribeResult{}, errors.New(requestedBeforeClear)
	}
	// Captured before hydration (preferring the durable request timestamp so
	// a replay after a daemon handoff keeps the original cutoff), so
	// comments or state changes arriving while the GitHub API call is in
	// flight stay eligible on the next poll.
	requestedAtTime := time.Now().UTC()
	if requestedAtMs != nil && *requestedAtMs > 0 {
		// Whole seconds, as the cutoff is written.
		if at := time.UnixMilli(*requestedAtMs - *requestedAtMs%1000).UTC(); at.Year() <= core.ChronoMaxYear {
			requestedAtTime = at
		}
	}
	requestedAt := formatSecondsZ(requestedAtTime)
	control := newPollControl(host.GithubEventsEnabled)
	// The requesting session's own credential authorizes the item: never the
	// repository's. A session without GitHub credentials, or whose
	// credential cannot see the item, reads a public one unauthenticated.
	var token *string
	if !session.NoGithubCredentials {
		token, err = host.GithubTokenForSession(ctx, session.ID)
		if err != nil {
			return GithubSubscribeResult{}, err
		}
	}
	api, err := newGithubAPIWithControl(snapshot.Config.APIBase, token, control)
	if err != nil {
		return GithubSubscribeResult{}, err
	}
	item, err := hydrateItem(ctx, api, owner, repo, number)
	if token != nil && err != nil && isAccessDenied(err) {
		publicAPI, publicErr := newGithubAPIWithControl(snapshot.Config.APIBase, nil, control)
		if publicErr != nil {
			return GithubSubscribeResult{}, publicErr
		}
		item, err = hydrateItem(ctx, publicAPI, owner, repo, number)
	}
	if err != nil {
		if isAccessDenied(err) {
			return GithubSubscribeResult{}, fmt.Errorf("GitHub issue or pull request %s/%s#%d was not found or is not accessible with this session's GitHub credentials", owner, repo, number)
		}
		return GithubSubscribeResult{}, err
	}
	subscribedAt := requestedAt
	// A clock behind the item's creation cannot subscribe before it exists.
	nowMs, nowOK := timestampMillis(requestedAt)
	createdMs, createdOK := timestampMillis(item.CreatedAt)
	if createdOK && (!nowOK || nowMs < createdMs) {
		subscribedAt = item.CreatedAt
	}
	result := GithubSubscribeResult{
		Owner:        owner,
		Repo:         repo,
		Number:       number,
		Kind:         item.Kind,
		Title:        item.Title,
		URL:          item.URL,
		SubscribedAt: subscribedAt,
	}
	reg := registration(owner, repo, session, clear.ordinal, item, store.GithubSubscriptionRoleParticipant, subscribedAt, nil)
	committed, err := blockingDB(func() (bool, error) { return store.CommitGithubWatchRegistration(reg) })
	if err != nil {
		return GithubSubscribeResult{}, err
	}
	if !committed {
		return GithubSubscribeResult{}, errors.New("session was cleared or closed before the subscription could be saved")
	}
	return result, nil
}

const requestedBeforeClear = "this gh_subscribe request was made before the conversation was cleared, so it was not applied; call gh_subscribe again to subscribe"

// requestClear is the clear state a gh_subscribe request registers under, for
// both forms.
type requestClear struct {
	// ordinal is the session's current clear ordinal, which the store
	// re-checks in the transaction that saves the subscription.
	ordinal uint64
	// beforeClear: the request was queued before the session's last /clear. A
	// request replayed by a later daemon must not install a subscription from
	// the cleared conversation.
	beforeClear bool
}

func requestClearState(sessionID string, requestedAtMs *int64) (requestClear, error) {
	type clearState struct {
		state store.SessionClearState
		ok    bool
	}
	clear, err := blockingDB(func() (clearState, error) {
		state, ok, err := store.LoadSessionClearState(sessionID)
		return clearState{state: state, ok: ok}, err
	})
	if err != nil {
		return requestClear{}, err
	}
	if !clear.ok {
		return requestClear{}, errors.New("session not found")
	}
	beforeClear := requestedAtMs != nil && *requestedAtMs > 0 && clear.state.ClearBoundaryMs != nil &&
		*requestedAtMs < *clear.state.ClearBoundaryMs
	return requestClear{ordinal: clear.state.ClearOrdinal, beforeClear: beforeClear}, nil
}

// checkedSubscriptionOwner is the session a subscription may be registered
// for.
func checkedSubscriptionOwner(snapshot *GithubWatchSnapshot, sessionID string) (*core.SessionRecord, error) {
	if !snapshot.Enabled {
		return nil, errors.New("GitHub Watch is disabled in Mjolnir configuration.")
	}
	session := snapshot.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("session not found")
	}
	if session.State == core.SessionStateDestroyedWithDataLoss {
		return nil, errors.New("session was destroyed")
	}
	if session.NoGithubEvents {
		return nil, errors.New("session has --no-github-events enabled")
	}
	if !isSubscriptionOwner(&snapshot.State, session) {
		return nil, errors.New("subagents cannot own GitHub subscriptions")
	}
	return session, nil
}

// GithubQuerySubscribeResult is a query subscription as registered for a
// session.
type GithubQuerySubscribeResult struct {
	// SubscriptionID is `ghq-<id>`; pass it to gh_unsubscribe.
	SubscriptionID string `json:"subscription_id"`
	Repository     string `json:"repository"`
	// Query is the canonical query text, which is what the subscription
	// stores.
	Query          string `json:"query"`
	Interpretation string `json:"interpretation"`
}

// SubscribeSessionQuery subscribes a session to a GitHub search query over
// one of its own GitHub repositories. query is search text or a github.com
// search URL; follow also follows each reported item's comments. Nothing is
// requested from GitHub: the repositories the session lists are already
// polled with its credentials. requestID and requestedAtMs are the
// delegation request's, which a replay of the request repeats.
func SubscribeSessionQuery(ctx context.Context, host GithubWatchHost, sessionID, query string, follow bool, requestID string, requestedAtMs *int64) (GithubQuerySubscribeResult, error) {
	snapshot := host.GithubWatchSnapshot()
	session, err := checkedSubscriptionOwner(&snapshot, sessionID)
	if err != nil {
		return GithubQuerySubscribeResult{}, err
	}
	if session.NoGithubCredentials {
		return GithubQuerySubscribeResult{}, errors.New("this session was started with --no-github-credentials, so it cannot subscribe to GitHub queries: Mjolnir reads the repository with its own GitHub credentials. Start a session without --no-github-credentials to use queries; gh_subscribe(target) still works for public items.")
	}
	repositories := sessionGithubRepositories(session)
	var defaultRepo *DefaultRepo
	if len(repositories) == 1 {
		defaultRepo = &DefaultRepo{Owner: repositories[0].Owner, Repo: repositories[0].Repo}
	}
	parsed, err := ParseGithubQuery(query, defaultRepo)
	if err != nil {
		return GithubQuerySubscribeResult{}, err
	}
	owner, repo := parsed.Owner(), parsed.Repo()
	if !slices.Contains(repositories, ownerRepo{Owner: owner, Repo: repo}) {
		listed := "none"
		if len(repositories) != 0 {
			names := make([]string, 0, len(repositories))
			for _, entry := range repositories {
				names = append(names, entry.Owner+"/"+entry.Repo)
			}
			listed = strings.Join(names, ", ")
		}
		return GithubQuerySubscribeResult{}, fmt.Errorf("query subscriptions cover this session's GitHub repositories (%s); %s/%s is not one of them. Start a session on %s/%s to watch it.",
			listed, owner, repo, owner, repo)
	}
	clear, err := requestClearState(sessionID, requestedAtMs)
	if err != nil {
		return GithubQuerySubscribeResult{}, err
	}
	normalized := parsed.Normalized()
	request := store.NewGithubQuerySubscription{
		SessionID:            sessionID,
		Owner:                owner,
		Repo:                 repo,
		Follow:               follow,
		ClearOrdinal:         clear.ordinal,
		RequestID:            requestID,
		RequestedBeforeClear: clear.beforeClear,
		Query:                normalized,
	}
	saved, err := blockingDB(func() (store.GithubQuerySaved, error) { return store.InsertGithubQuerySubscription(request) })
	if err != nil {
		return GithubQuerySubscribeResult{}, err
	}
	var id int64
	switch saved := saved.(type) {
	case store.GithubQuerySavedSaved:
		id = saved.ID
	case store.GithubQuerySavedSessionCleared:
		return GithubQuerySubscribeResult{}, errors.New("session was cleared or closed before the subscription could be saved")
	case store.GithubQuerySavedRequestedBeforeClear:
		return GithubQuerySubscribeResult{}, errors.New(requestedBeforeClear)
	}
	return GithubQuerySubscribeResult{
		SubscriptionID: fmt.Sprintf("ghq-%d", id),
		Repository:     owner + "/" + repo,
		Query:          normalized,
		Interpretation: parsed.Interpretation(),
	}, nil
}

// GithubQuerySubscriptionView is one session's query subscription.
type GithubQuerySubscriptionView struct {
	SubscriptionID string  `json:"subscription_id"`
	Repository     string  `json:"repository"`
	Query          string  `json:"query"`
	Interpretation *string `json:"interpretation"`
	Follow         bool    `json:"follow"`
}

// ListSessionQueries is the session's query subscriptions, oldest first.
func ListSessionQueries(sessionID string) ([]GithubQuerySubscriptionView, error) {
	subscriptions, err := blockingDB(func() ([]store.GithubQuerySubscription, error) {
		return store.ListGithubQuerySubscriptions(sessionID)
	})
	if err != nil {
		return nil, err
	}
	views := make([]GithubQuerySubscriptionView, 0, len(subscriptions))
	for _, subscription := range subscriptions {
		view := GithubQuerySubscriptionView{
			SubscriptionID: fmt.Sprintf("ghq-%d", subscription.ID),
			Repository:     subscription.Owner + "/" + subscription.Repo,
			Query:          subscription.Query,
			Follow:         subscription.Follow,
		}
		if parsed, err := ParseGithubQuery(subscription.Query, nil); err == nil {
			interpretation := parsed.Interpretation()
			view.Interpretation = &interpretation
		}
		views = append(views, view)
	}
	return views, nil
}

// UnsubscribeSessionQuery cancels one of the session's query subscriptions.
// subscriptionID is the `ghq-<id>` that subscribing returned.
func UnsubscribeSessionQuery(sessionID, subscriptionID string) error {
	trimmed := strings.TrimFunc(subscriptionID, unicode.IsSpace)
	rest, hasPrefix := strings.CutPrefix(trimmed, "ghq-")
	id, parseErr := strconv.ParseInt(rest, 10, 64)
	if !hasPrefix || parseErr != nil {
		return errors.New("expected a subscription id such as ghq-1; gh_subscriptions lists them")
	}
	cancelled, err := blockingDB(func() (bool, error) { return store.DeleteGithubQuerySubscription(sessionID, id) })
	if err != nil {
		return err
	}
	if !cancelled {
		return fmt.Errorf("this session has no GitHub query subscription %s", trimmed)
	}
	return nil
}

// formatSecondsZ is chrono's `to_rfc3339_opts(SecondsFormat::Secs, true)` of
// a UTC time.
func formatSecondsZ(t time.Time) string {
	t = t.UTC()
	return core.FormatChronoYear(t.Year()) + t.Format("-01-02T15:04:05Z")
}

// isSubscriptionOwner is whether session can hold GitHub subscriptions: it
// is not destroyed, takes GitHub events, and is a primary or orchestrator
// session.
func isSubscriptionOwner(state *core.StateState, session *core.SessionRecord) bool {
	return session.State != core.SessionStateDestroyedWithDataLoss &&
		!session.NoGithubEvents &&
		(!state.IsSubagentSession(session.ID) || isOrchestratorSubagent(state, session.ID))
}

// Run is the cancellable periodic poller; it returns once ctx is done (Rust's
// `stop` CancellationToken). Poll progress lives only in the database; a
// replacement daemon can resume from the same repo cursors and event keys.
func Run(ctx context.Context, host GithubWatchHost) error {
	failures := map[ownerRepo]feedFailure{}
	scannedAboveCursor := map[string]*actorToolScanState{}
	var pollFailures uint32
	for {
		delay := configRecheckInterval
		if snapshot := host.GithubWatchSnapshot(); snapshot.Enabled {
			// Clamp the seconds before converting: a Duration overflows
			// where Rust's Duration::from_secs does not.
			seconds := min(snapshot.Config.IntervalSeconds, uint64(maxInterval/time.Second))
			delay = max(time.Duration(seconds)*time.Second, minInterval)
			// A poll that keeps failing waits longer, up to the feeds' ceiling.
			if pollFailures > 0 {
				delay = max(delay, core.BackoffDelay(delay, feedFailureCeiling, pollFailures))
			}
		} else {
			clear(failures)
			clear(scannedAboveCursor)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return nil
		}
		snapshot := host.GithubWatchSnapshot()
		if !snapshot.Enabled {
			clear(failures)
			clear(scannedAboveCursor)
			continue
		}
		err := pollCycleWithBackoff(ctx, host, snapshot, failures, scannedAboveCursor)
		// Ending ctx abandons the cycle, as dropping Rust's future does.
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			pollFailures = 0
		} else if !isGithubEventsDisabled(err) {
			pollFailures = saturatingAddUint32(pollFailures, 1)
			slog.Warn("GitHub poll failed; retrying with backoff", "error", err.Error(), "failures", pollFailures)
		}
	}
}

// bufferUnordered runs work on every item, at most limit at a time, and
// returns the results in completion order (Rust's `stream::iter(..)
// .map(..).buffer_unordered(limit).collect()`). A panic in work reaches the
// caller once every started item has returned.
func bufferUnordered[T, R any](items []T, limit int, work func(T) R) []R {
	type outcome struct {
		result   R
		panicked *async.TaskPanic
	}
	outcomes := make(chan outcome)
	results := make([]R, 0, len(items))
	var panicked *async.TaskPanic
	running := 0
	for len(items) > 0 || running > 0 {
		for running < limit && len(items) > 0 {
			item := items[0]
			items = items[1:]
			running++
			go func() {
				var done outcome
				defer func() {
					done.panicked = async.CapturePanic(recover())
					outcomes <- done
				}()
				done.result = work(item)
			}()
		}
		done := <-outcomes
		running--
		if done.panicked != nil {
			if panicked == nil {
				panicked = done.panicked
			}
			continue
		}
		results = append(results, done.result)
	}
	if panicked != nil {
		panic(panicked)
	}
	return results
}

// feedFailure is a repository feed's backoff after consecutive failures: the
// count, when the feed may be polled again, and the configuration it failed
// under.
type feedFailure struct {
	count    uint32
	deadline time.Time
	config   core.GithubWatchConfig
}

// feedFailureCeiling is the longest a failing feed waits: a quarter-hour
// ceiling limits post-recovery staleness while cutting failing requests
// about 15x relative to the default polling interval.
const feedFailureCeiling = 15 * time.Minute

type actorToolScanState struct {
	skip        store.GithubToolScanSkip
	defaultRepo string
}

func pollCycleWithBackoff(ctx context.Context, host GithubWatchHost, snapshot GithubWatchSnapshot, failures map[ownerRepo]feedFailure, scannedAboveCursor map[string]*actorToolScanState) error {
	config, state := snapshot.Config, &snapshot.State
	repos := sessionsByGithubRepo(state)
	activeWorkersByOwner := map[string][]string{}
	for actor := range state.Sessions.Values() {
		if !actor.State.HasLiveWorker() {
			continue
		}
		if owner, ok := resolveSubscriptionOwner(state, actor.ID); ok && owner.ID != actor.ID {
			activeWorkersByOwner[owner.ID] = append(activeWorkersByOwner[owner.ID], actor.ID)
		}
	}
	liveSubscribers := map[string]struct{}{}
	for session := range state.Sessions.Values() {
		if isLiveGithubSession(state, session) {
			liveSubscribers[session.ID] = struct{}{}
		}
	}
	for owner := range activeWorkersByOwner {
		liveSubscribers[owner] = struct{}{}
	}
	control := newPollControl(host.GithubEventsEnabled)
	// Each stage completes before the next so a tool can see the feed acquired above.
	maps.DeleteFunc(failures, func(key ownerRepo, failure feedFailure) bool {
		_, live := repos[key]
		return !live || failure.config != config
	})
	eligible := slices.DeleteFunc(slices.SortedFunc(maps.Keys(repos), compareOwnerRepo), func(key ownerRepo) bool {
		failure, failed := failures[key]
		return failed && failure.deadline.After(time.Now())
	})
	type feedResult struct {
		key      ownerRepo
		previous *feedFailure
		err      error
	}
	results := bufferUnordered(eligible, repositoryConcurrency, func(key ownerRepo) feedResult {
		var previous *feedFailure
		if failure, failed := failures[key]; failed {
			previous = &failure
		}
		return feedResult{key, previous, func() error {
			owner, repo := key.Owner, key.Repo
			token, err := host.GithubTokenForRepository(ctx, owner, repo, repos[key][0].ID)
			if err != nil {
				return err
			}
			api, err := newGithubAPIWithControl(config.APIBase, token, control)
			if err != nil {
				return err
			}
			cursor, err := blockingDB(func() (store.GithubRepoCursor, error) {
				return store.GithubRepoCursorFor(owner, repo)
			})
			if err != nil {
				return err
			}
			if err := recordRepository(ctx, owner, repo, &cursor, api); err != nil {
				return err
			}
			if err := reconcileRepository(ctx, owner, repo, api, time.Now().UTC()); err != nil {
				if isGithubEventsDisabled(err) {
					return err
				}
				slog.Warn("GitHub reconciliation failed", "error", err.Error())
			}
			return nil
		}()}
	})
	for _, result := range results {
		switch {
		case result.err == nil:
			delete(failures, result.key)
		case isGithubEventsDisabled(result.err):
			return result.err
		default:
			var count uint32
			if result.previous != nil {
				count = result.previous.count
			}
			count = saturatingAddUint32(count, 1)
			// The interval is clamped to [minInterval, maxInterval] first,
			// so the seconds below cannot overflow where a Duration would.
			seconds := max(min(config.IntervalSeconds, uint64(maxInterval/time.Second)), uint64(minInterval/time.Second))
			delay := time.Duration(min(seconds*uint64(count), uint64(feedFailureCeiling/time.Second))) * time.Second
			failures[result.key] = feedFailure{count: count, deadline: time.Now().Add(delay), config: config}
			slog.Warn("GitHub feed failed", "owner", result.key.Owner, "repo", result.key.Repo,
				"error", result.err.Error(), "retry_seconds", uint64(delay/time.Second))
		}
	}
	candidates, err := blockingDB(store.LoadGithubScanCandidateSessions)
	if err != nil {
		slog.Warn("GitHub tool scan failed", "error", err.Error())
	} else {
		var visitedActors map[string]struct{}
		if scannedAboveCursor != nil {
			visitedActors = make(map[string]struct{}, len(candidates))
		}
		for _, id := range slices.Sorted(maps.Keys(candidates)) {
			if ctx.Err() != nil {
				return nil
			}
			actor, ok := state.Sessions.Get(id)
			if !ok || actor.State == core.SessionStateDestroyedWithDataLoss {
				continue
			}
			owner, ok := resolveSubscriptionOwner(state, actor.ID)
			if !ok {
				continue
			}
			var scanned *actorToolScanState
			if scannedAboveCursor != nil {
				visitedActors[actor.ID] = struct{}{}
				scanned = scannedAboveCursor[actor.ID]
				if scanned == nil {
					scanned = &actorToolScanState{}
				}
			}
			err := scanActor(ctx, host, &config, control, &actor, &owner, scanned)
			if scannedAboveCursor != nil {
				if len(scanned.skip.Seen) > 0 {
					scannedAboveCursor[actor.ID] = scanned
				} else {
					delete(scannedAboveCursor, actor.ID)
				}
			}
			if err != nil {
				if isGithubEventsDisabled(err) {
					return err
				}
				slog.Warn("GitHub tool scan failed", "session_id", actor.ID, "error", err.Error())
			}
		}
		for id := range scannedAboveCursor {
			if _, ok := visitedActors[id]; !ok {
				delete(scannedAboveCursor, id)
			}
		}
	}
	watched, err := blockingDB(store.LoadGithubWatchedRepositories)
	if err != nil {
		return err
	}
	timelines := bufferUnordered(watched, repositoryConcurrency, func(watchedRepository store.GithubWatchedRepository) error {
		key := ownerRepo(watchedRepository)
		owner, repo := key.Owner, key.Repo
		sessions, live := repos[key]
		var session string
		if live {
			session = sessions[0].ID
		} else {
			subscribers, err := blockingDB(func() ([]string, error) {
				return store.LoadGithubWatchRepoSessions(owner, repo)
			})
			if err != nil {
				return err
			}
			// Stopped sessions keep their watches, but polling a repository
			// with no live subscriber feeds events to nobody and burns the
			// shared API quota. They catch up from their cursors when they
			// are live again.
			index := slices.IndexFunc(subscribers, func(subscriber string) bool {
				_, liveSubscriber := liveSubscribers[subscriber]
				return liveSubscriber
			})
			if index < 0 {
				return nil
			}
			session = subscribers[index]
		}
		token, err := host.GithubTokenForRepository(ctx, owner, repo, session)
		if err != nil {
			return err
		}
		authenticated := token != nil
		api, err := newGithubAPIWithControl(config.APIBase, token, control)
		if err != nil {
			return err
		}
		if !live {
			// A live session can watch an item in a repository that is not
			// its project: hydrate those items so their timeline polls are
			// re-armed after a read.
			watches, err := blockingDB(func() ([]store.GithubItemWatch, error) {
				return store.LoadGithubWatches(owner, repo)
			})
			if err != nil {
				return err
			}
			for _, watch := range watches {
				_, hydrateErr := hydrateItem(ctx, api, owner, repo, watch.Number)
				// A repository credential the public repository rejects
				// must not silence its notifications: read it anonymously.
				if authenticated && hydrateErr != nil && isAccessDenied(hydrateErr) {
					publicAPI, err := newGithubAPIWithControl(config.APIBase, nil, control)
					if err != nil {
						return err
					}
					_, retryErr := hydrateItem(ctx, publicAPI, owner, repo, watch.Number)
					if retryErr == nil {
						api = publicAPI
						authenticated = false
					}
					hydrateErr = retryErr
				}
				if hydrateErr != nil {
					if isGithubEventsDisabled(hydrateErr) {
						return hydrateErr
					}
					if !isGone(hydrateErr) {
						slog.Warn("GitHub watch refresh failed", "error", hydrateErr.Error(), "number", watch.Number)
					}
				}
			}
		}
		var publicFallback *githubAPI
		if authenticated {
			publicFallback, err = newGithubAPIWithControl(config.APIBase, nil, control)
			if err != nil {
				return err
			}
		}
		return pollRepositoryTimelinesWithFallback(ctx, owner, repo, api, publicFallback, activeWorkersByOwner)
	})
	for _, err := range timelines {
		if err != nil {
			if isGithubEventsDisabled(err) {
				return err
			}
			slog.Warn("GitHub timeline poll failed", "error", err.Error())
		}
	}
	return nil
}

func isOrchestratorSubagent(state *core.StateState, id string) bool {
	subagent, ok := state.Subagents.Get(id)
	return ok && subagent.Kind == core.SubagentKindWorker && subagent.Orchestrator
}

// resolveSubscriptionOwner is the session a tool call by actor subscribes:
// the actor itself, or the nearest orchestrator or primary session above a
// worker sub-agent. False for reviewers, oracles, cycles and sessions that
// take no GitHub events.
func resolveSubscriptionOwner(state *core.StateState, actor string) (core.SessionRecord, bool) {
	id := actor
	visited := map[string]struct{}{}
	for {
		if _, seen := visited[id]; seen {
			return core.SessionRecord{}, false
		}
		visited[id] = struct{}{}
		if sub, ok := state.Subagents.Get(id); ok {
			if sub.Kind != core.SubagentKindWorker {
				return core.SessionRecord{}, false
			}
			if !sub.Orchestrator {
				id = sub.ParentSessionID
				continue
			}
		} else if state.IsSubagentSession(id) {
			return core.SessionRecord{}, false
		}
		session, ok := state.Sessions.Get(id)
		if !ok || !isSubscriptionOwner(state, &session) {
			return core.SessionRecord{}, false
		}
		return session, true
	}
}

// isAccessDenied is whether GitHub refused the credential or hid the item.
func isAccessDenied(err error) bool {
	var status githubHTTPStatus
	return errors.As(err, &status) &&
		(status.status == http.StatusForbidden || status.status == http.StatusNotFound || status.status == http.StatusGone)
}

func isGone(err error) bool {
	var status githubHTTPStatus
	return errors.As(err, &status) && (status.status == http.StatusNotFound || status.status == http.StatusGone)
}

func hydrateItem(ctx context.Context, api *githubAPI, owner, repo string, number int64) (store.GithubSeenItem, error) {
	value, err := api.getJSON(ctx, fmt.Sprintf("repos/%s/%s/issues/%d", owner, repo, number), nil)
	if err != nil {
		return store.GithubSeenItem{}, err
	}
	item, ok := parseGithubItem(value)
	if !ok {
		return store.GithubSeenItem{}, errors.New("invalid GitHub item")
	}
	if err := api.control.checkEnabled(); err != nil {
		return store.GithubSeenItem{}, err
	}
	if _, err := blockingDB(func() (struct{}, error) {
		return struct{}{}, store.UpsertGithubSeenItem(owner, repo, item)
	}); err != nil {
		return store.GithubSeenItem{}, err
	}
	return item, nil
}

// deferTool lowers the scan cursor to just before tool (Rust's
// `deferred.map_or(ordinal - 1, |d| d.min(ordinal - 1))`).
func deferTool(deferred *int64, tool *store.GithubSettledTool) *int64 {
	before := tool.UpdateOrdinal - 1
	if deferred != nil {
		before = min(*deferred, before)
	}
	return &before
}

func scanActor(ctx context.Context, host GithubWatchHost, config *core.GithubWatchConfig, control pollControl, actor *core.SessionRecord, owner *core.SessionRecord, scanned *actorToolScanState) error {
	type clearState struct {
		state store.SessionClearState
		ok    bool
	}
	clear, err := blockingDB(func() (clearState, error) {
		state, ok, err := store.LoadSessionClearState(owner.ID)
		return clearState{state: state, ok: ok}, err
	})
	if err != nil || !clear.ok {
		return err
	}
	actorRepos := sessionGithubRepositories(actor)
	ownerRepos := sessionGithubRepositories(owner)
	var defaultRepo *[2]string
	defaultRepoKey := ""
	if len(actorRepos) == 1 {
		defaultRepo = &[2]string{actorRepos[0].Owner, actorRepos[0].Repo}
	} else if len(ownerRepos) == 1 {
		defaultRepo = &[2]string{ownerRepos[0].Owner, ownerRepos[0].Repo}
	}
	if defaultRepo != nil {
		defaultRepoKey = defaultRepo[0] + "/" + defaultRepo[1]
	}
	var skip *store.GithubToolScanSkip
	if scanned != nil {
		if scanned.defaultRepo != defaultRepoKey {
			scanned.defaultRepo = defaultRepoKey
			scanned.skip.Seen = nil
		}
		skip = &scanned.skip
	}
	type toolBatch struct {
		batch store.GithubToolScanBatch
		ok    bool
	}
	loaded, err := blockingDB(func() (toolBatch, error) {
		batch, ok, err := store.LoadGithubSessionToolBatchSkipping(actor.ID, skip)
		return toolBatch{batch: batch, ok: ok}, err
	})
	if err != nil || !loaded.ok {
		return err
	}
	batch := loaded.batch
	type scannedTool struct {
		id  string
		ord int64
	}
	var completed []scannedTool
	var advancedCursor *int64
	if skip != nil {
		if skip.ClearOrdinal != batch.ClearOrdinal {
			skip.ClearOrdinal = batch.ClearOrdinal
			skip.Seen = nil
		}
		defer func() {
			for _, entry := range completed {
				if advancedCursor != nil && entry.ord <= *advancedCursor {
					continue
				}
				if skip.Seen == nil {
					skip.Seen = map[string]int64{}
				}
				skip.Seen[entry.id] = entry.ord
			}
			if advancedCursor != nil {
				for id, ord := range skip.Seen {
					if ord <= *advancedCursor {
						delete(skip.Seen, id)
					}
				}
			}
		}()
	}
	apis := map[ownerRepo]*githubAPI{}
	repoAPI := func(repoOwner, repo string) (*githubAPI, error) {
		key := ownerRepo{Owner: repoOwner, Repo: repo}
		if api, ok := apis[key]; ok {
			return api, nil
		}
		api, err := makeRepoAPI(ctx, host, config, control, repoOwner, repo, owner)
		if err != nil {
			return nil, err
		}
		apis[key] = api
		return api, nil
	}
	var deferred *int64
	for i := range batch.Tools {
		tool := &batch.Tools[i]
		if actor.ID != owner.ID && clear.state.ClearBoundaryMs != nil && tool.CreatedAtMs < *clear.state.ClearBoundaryMs {
			completed = append(completed, scannedTool{id: tool.StableID, ord: tool.UpdateOrdinal})
			continue
		}
		toolDeferred := false
		extracted := transcript.ExtractGithubToolActions(&tool.Call, tool.TerminalOutputs, defaultRepo)
		for _, action := range extracted.Actions {
			number := int64(action.Number)
			item, err := loadSeenItem(action.Owner, action.Repo, number)
			if err != nil {
				return err
			}
			if item == nil {
				client, err := repoAPI(action.Owner, action.Repo)
				if err != nil {
					return err
				}
				hydrated, err := hydrateItem(ctx, client, action.Owner, action.Repo, number)
				if err != nil {
					if isGone(err) {
						slog.Warn("GitHub item missing or inaccessible; check credential scope", "error", err.Error(), "owner", action.Owner, "repo", action.Repo, "number", number)
						continue
					}
					if isGithubEventsDisabled(err) {
						return err
					}
					slog.Warn("GitHub item hydration deferred", "error", err.Error())
					deferred = deferTool(deferred, tool)
					toolDeferred = true
					break
				}
				item = &hydrated
			}
			role := store.GithubSubscriptionRoleCreator
			if action.Kind == transcript.GithubActionKindComment {
				role = store.GithubSubscriptionRoleParticipant
			}
			subscribedAt := item.CreatedAt
			if role != store.GithubSubscriptionRoleCreator {
				subscribedAt = participantSubscribedAt(tool, item)
			}
			reg := registration(action.Owner, action.Repo, owner, clear.state.ClearOrdinal, *item, role, subscribedAt,
				&store.GithubSelfAction{
					ToolStableID:    tool.StableID,
					GithubEventKind: action.GithubEventKind,
					GithubEventID:   action.GithubEventID,
					StartedAtMs:     tool.CreatedAtMs,
					CompletedAtMs:   tool.LastChangedAtMs,
				})
			if err := control.checkEnabled(); err != nil {
				return err
			}
			committed, err := blockingDB(func() (bool, error) { return store.CommitGithubWatchRegistration(reg) })
			if err != nil {
				return err
			}
			if !committed {
				toolDeferred = true
			}
		}
		for _, candidate := range extracted.OpaqueCandidates {
			number := int64(candidate.Number)
			seen, err := loadSeenItem(candidate.Owner, candidate.Repo, number)
			if err != nil {
				return err
			}
			api, err := repoAPI(candidate.Owner, candidate.Repo)
			if err != nil {
				return err
			}
			var item store.GithubSeenItem
			if seen != nil {
				item = *seen
			} else {
				hydrated, err := hydrateItem(ctx, api, candidate.Owner, candidate.Repo, number)
				if err != nil {
					if isGone(err) {
						slog.Debug("opaque GitHub item missing", "error", err.Error())
						continue
					}
					if isGithubEventsDisabled(err) {
						return err
					}
					slog.Warn("opaque GitHub item hydration deferred", "error", err.Error())
					deferred = deferTool(deferred, tool)
					toolDeferred = true
					continue
				}
				item = hydrated
			}
			createdMs, ok := timestampMillis(item.CreatedAt)
			if !ok || createdMs < core.SaturatingSubInt64(tool.CreatedAtMs, 1000) ||
				createdMs > core.SaturatingAddInt64(tool.LastChangedAtMs, 1000) {
				continue
			}
			login, err := api.credentialLogin(ctx)
			if err != nil {
				return err
			}
			if login != nil && !asciiEqualFold(*login, item.Author) {
				continue
			}
			created, err := blockingDB(func() (bool, error) {
				return store.HasGithubCreatorSubscription(candidate.Owner, candidate.Repo, number)
			})
			if err != nil {
				return err
			}
			if created {
				continue
			}
			reg := registration(candidate.Owner, candidate.Repo, owner, clear.state.ClearOrdinal, item,
				store.GithubSubscriptionRoleCreator, item.CreatedAt, nil)
			if err := control.checkEnabled(); err != nil {
				return err
			}
			committed, err := blockingDB(func() (bool, error) { return store.CommitGithubWatchRegistration(reg) })
			if err != nil {
				return err
			}
			if !committed {
				toolDeferred = true
			}
		}
		if !toolDeferred {
			completed = append(completed, scannedTool{id: tool.StableID, ord: tool.UpdateOrdinal})
		}
	}
	finalCursor := batch.NextCursorOrdinal
	if deferred != nil {
		finalCursor = min(*deferred, batch.NextCursorOrdinal)
	}
	_, err = blockingDB(func() (struct{}, error) {
		return struct{}{}, store.AdvanceGithubToolCursor(actor.ID, finalCursor, batch.ClearOrdinal)
	})
	if err == nil {
		advancedCursor = &finalCursor
	}
	return err
}

// participantSubscribedAt is the whole second the tool started (or last
// changed, if earlier), but never before the item was created.
func participantSubscribedAt(tool *store.GithubSettledTool, item *store.GithubSeenItem) string {
	ms := min(tool.CreatedAtMs, tool.LastChangedAtMs)
	seconds := ms / 1000
	if ms%1000 < 0 {
		seconds--
	}
	if created, ok := timestampMillis(item.CreatedAt); ok && seconds*1000 < created {
		return item.CreatedAt
	}
	return time.Unix(seconds, 0).UTC().Format("2006-01-02T15:04:05Z")
}

// loadSeenItem is the recorded feed item, or nil when the feed has not
// recorded it.
func loadSeenItem(owner, repo string, number int64) (*store.GithubSeenItem, error) {
	type seen struct {
		item store.GithubSeenItem
		ok   bool
	}
	found, err := blockingDB(func() (seen, error) {
		item, ok, err := store.LoadGithubSeenItem(owner, repo, number)
		return seen{item: item, ok: ok}, err
	})
	if err != nil || !found.ok {
		return nil, err
	}
	return &found.item, nil
}

// makeRepoAPI is a client with a credential scoped to the repository.
func makeRepoAPI(ctx context.Context, host GithubWatchHost, config *core.GithubWatchConfig, control pollControl, repoOwner, repo string, session *core.SessionRecord) (*githubAPI, error) {
	token, err := host.GithubTokenForRepository(ctx, repoOwner, repo, session.ID)
	if err != nil {
		return nil, err
	}
	return newGithubAPIWithControl(config.APIBase, token, control)
}

func registration(owner, repo string, session *core.SessionRecord, clearOrdinal uint64, item store.GithubSeenItem, role store.GithubSubscriptionRole, subscribedAt string, selfAction *store.GithubSelfAction) store.GithubWatchRegistration {
	return store.GithubWatchRegistration{
		Owner:        owner,
		Repo:         repo,
		Number:       item.Number,
		SessionID:    session.ID,
		ClearOrdinal: clearOrdinal,
		Role:         role,
		SubscribedAt: subscribedAt,
		Kind:         item.Kind,
		Title:        item.Title,
		URL:          item.URL,
		CreatedAt:    item.CreatedAt,
		SelfAction:   selfAction,
	}
}

// ownerRepo is a GitHub repository as the watcher keys it: Rust's
// `(String, String)` of the lowercased owner and repository. Its fields are
// those of store.GithubWatchedRepository, so either converts to the other.
type ownerRepo struct {
	Owner string
	Repo  string
}

// compareOwnerRepo orders repositories as Rust orders the tuple.
func compareOwnerRepo(a, b ownerRepo) int {
	return cmp.Or(strings.Compare(a.Owner, b.Owner), strings.Compare(a.Repo, b.Repo))
}

// isLiveGithubSession is whether session can be a GitHub delivery target: it
// has a live worker or is a parked top-level session, which an alert starts,
// is a primary or orchestrator session, and was not started with
// `--no-github-events`.
func isLiveGithubSession(state *core.StateState, session *core.SessionRecord) bool {
	parkedTopLevel := session.State == core.SessionStateParked && !state.IsSubagentSession(session.ID)
	return (session.State.HasLiveWorker() || parkedTopLevel) && isSubscriptionOwner(state, session)
}

// sessionsByGithubRepo is the live primary and orchestrator sessions of each
// repository, in session ID order. Rust returns a BTreeMap; callers iterate
// the keys sorted by compareOwnerRepo.
func sessionsByGithubRepo(state *core.StateState) map[ownerRepo][]core.SessionRecord {
	sessionsByRepo := map[ownerRepo][]core.SessionRecord{}
	for session := range state.Sessions.Values() {
		if !isLiveGithubSession(state, session) {
			continue
		}
		for _, repository := range sessionGithubRepositories(session) {
			sessionsByRepo[repository] = append(sessionsByRepo[repository], *session)
		}
	}
	return sessionsByRepo
}

// sessionGithubRepositories is the GitHub repositories a session's project is
// checked out from, as the project records them
// (core.ProjectBundleSnapshot.GithubRepositories), lowercased, sorted and
// without duplicates (Rust's BTreeSet).
func sessionGithubRepositories(session *core.SessionRecord) []ownerRepo {
	repositories := map[ownerRepo]struct{}{}
	for _, repository := range session.Project.GithubRepositories() {
		repositories[ownerRepo{Owner: asciiLowercase(repository.Owner), Repo: asciiLowercase(repository.Repository)}] = struct{}{}
	}
	return slices.SortedFunc(maps.Keys(repositories), compareOwnerRepo)
}

func recordRepository(ctx context.Context, owner, repo string, cursor *store.GithubRepoCursor, api *githubAPI) error {
	return acquireRepository(ctx, owner, repo, cursor.UpdatedAt, nil, api)
}

func reconcileRepository(ctx context.Context, owner, repo string, api *githubAPI, now time.Time) error {
	if ctx.Err() != nil {
		return nil
	}
	if err := api.control.checkEnabled(); err != nil {
		return err
	}
	// Read the writer's current coverage after main acquisition, not its old snapshot.
	cursor, err := blockingDB(func() (store.GithubRepoCursor, error) {
		return store.GithubRepoCursorFor(owner, repo)
	})
	if err != nil {
		return err
	}
	until := core.FormatChronoRFC3339(now.Add(-time.Hour))
	if timestampPrecedes(cursor.UpdatedAt, until) {
		until = cursor.UpdatedAt
	}
	// Equality must replay the boundary: a crash may leave its tie unfinished.
	if timestampPrecedes(until, cursor.ReconciledThrough) {
		return nil
	}
	claimed, err := blockingDB(func() (bool, error) {
		return store.ClaimGithubReconciliation(owner, repo, now.UnixMilli())
	})
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	// Re-read every main-feed range once its item timestamps are an hour old.
	// Page commits retain coverage across pauses, failed requests and crashes.
	// With offset pages, an item can be missed only if moves within its tied
	// second disturb both the main read and the later reconciliation read.
	return acquireRepository(ctx, owner, repo, cursor.ReconciledThrough, &until, api)
}

// acquireRepository records the issues feed from `from`, up to until when it
// is set (a reconciliation pass) or to the newest item otherwise.
func acquireRepository(ctx context.Context, owner, repo, from string, until *string, api *githubAPI) error {
	// GitHub's `since` is inclusive and offset pages are ordered by update
	// time. After a full page, every item older than its last timestamp has
	// been read, so the next read starts at that timestamp. Only a page that
	// holds nothing newer than `since` itself pages forward by offset, so
	// each request either advances `since` or reads deeper into one second.
	newest := from
	since := overlapTimestamp(newest)
	page := 1
	for {
		if ctx.Err() != nil {
			return nil
		}
		response, err := api.getJSON(ctx, fmt.Sprintf("repos/%s/%s/issues", owner, repo), []queryParam{
			{"state", "all"},
			{"sort", "updated"},
			{"direction", "asc"},
			{"since", since},
			{"per_page", strconv.Itoa(itemsPerPage)},
			{"page", strconv.Itoa(page)},
		})
		if err != nil {
			return err
		}
		if err := api.control.checkEnabled(); err != nil {
			return err
		}
		values, ok := jsonArray(response)
		if !ok {
			return errors.New("GitHub issues response is not an array")
		}
		reachedEnd := false
		var last *string
		items := []store.GithubSeenItem{}
		for _, value := range values {
			item, ok := parseGithubItem(value)
			if !ok {
				slog.Warn("GitHub issues feed contains an invalid item; skipping it", "owner", owner, "repo", repo)
				continue
			}
			if until != nil && timestampPrecedes(*until, item.UpdatedAt) {
				reachedEnd = true
				continue
			}
			if timestampPrecedes(newest, item.UpdatedAt) {
				newest = item.UpdatedAt
			}
			if last == nil || timestampPrecedes(*last, item.UpdatedAt) {
				updatedAt := item.UpdatedAt
				last = &updatedAt
			}
			items = append(items, item)
		}
		shortPage := len(values) < itemsPerPage
		// A short page or the first item beyond the bound proves this range
		// complete, including a gap with no items. Otherwise save the newest
		// timestamp; restarting from its overlap rereads its whole second.
		var completedRange *string
		if until != nil && (reachedEnd || shortPage) {
			completedRange = until
		}
		through := newest
		if completedRange != nil {
			through = *completedRange
		}
		var progress store.GithubFeedProgress = store.GithubFeedProgressMain{Through: through}
		if until != nil {
			progress = store.GithubFeedProgressReconciled{Through: through}
		}
		if _, err := blockingDB(func() (struct{}, error) {
			return struct{}{}, store.RecordGithubPage(owner, repo, items, progress, newQueryMatcher())
		}); err != nil {
			return err
		}
		if completedRange != nil || shortPage {
			break
		}
		if last != nil && timestampPrecedes(since, *last) {
			since = *last
			page = 1
		} else {
			page++
		}
	}
	return nil
}

// pollRepositoryTimelines reads the timelines of the repository's watched
// items. activeWorkersByOwner is each subscriber's live workers; it is only
// read.
// pollRepositoryTimelinesWithFallback polls each watched item's timeline
// with api. When the repository's credential is refused, the same call is
// retried anonymously through publicFallback (nil when api already is
// anonymous); once that succeeds the rest of the poll stays anonymous.
func pollRepositoryTimelinesWithFallback(ctx context.Context, owner, repo string, api *githubAPI, publicFallback *githubAPI, activeWorkersByOwner map[string][]string) error {
	watches, err := blockingDB(func() ([]store.GithubItemWatch, error) {
		return store.LoadGithubWatches(owner, repo)
	})
	if err != nil {
		return err
	}
	activeAPI, fallback := api, publicFallback
	for _, watch := range watches {
		if ctx.Err() != nil {
			break
		}
		if err := activeAPI.control.checkEnabled(); err != nil {
			return err
		}
		if watch.RecordedUpdatedAt == nil {
			continue
		}
		if timestampPrecedes(*watch.RecordedUpdatedAt, watch.ProcessedAt) {
			continue
		}
		number := watch.Number
		if timelineBackedOff(owner, repo, number) {
			continue
		}
		polled := pollItemTimeline(ctx, watch, activeAPI, activeWorkersByOwner)
		if polled != nil && isAccessDenied(polled) && fallback != nil {
			retry := pollItemTimeline(ctx, watch, fallback, activeWorkersByOwner)
			if retry == nil {
				activeAPI = fallback
				fallback = nil
			}
			polled = retry
		}
		if err := polled; err != nil {
			if isGithubEventsDisabled(err) {
				return err
			}
			// Ending ctx aborts the poll, as dropping Rust's future does.
			if ctx.Err() != nil {
				break
			}
			delay := timelineFailed(owner, repo, number)
			slog.Warn("GitHub item timeline failed; retrying with backoff", "owner", owner, "repo", repo, "number", number, "error", err.Error(), "retry_seconds", uint64(delay/time.Second))
		} else {
			timelineWorked(owner, repo, number)
		}
	}
	return nil
}

// timelineRetries is each watched item's run of failed timeline polls and when
// it may be polled again. It is a retry delay only: the watches stay in the
// database, so a restarted daemon polls every item once.
var timelineRetries = struct {
	mu    sync.Mutex
	items map[string]timelineRetry
}{items: map[string]timelineRetry{}}

type timelineRetry struct {
	failures uint32
	retryAt  time.Time
}

func timelineKey(owner, repo string, number int64) string {
	return fmt.Sprintf("%s/%s#%d", owner, repo, number)
}

func timelineBackedOff(owner, repo string, number int64) bool {
	timelineRetries.mu.Lock()
	defer timelineRetries.mu.Unlock()
	return timelineRetries.items[timelineKey(owner, repo, number)].retryAt.After(time.Now())
}

// timelineFailed counts one more failed poll of the item and returns how long
// it is left alone, on the same schedule and ceiling as a failing feed.
func timelineFailed(owner, repo string, number int64) time.Duration {
	timelineRetries.mu.Lock()
	defer timelineRetries.mu.Unlock()
	key := timelineKey(owner, repo, number)
	retry := timelineRetries.items[key]
	retry.failures = saturatingAddUint32(retry.failures, 1)
	delay := core.BackoffDelay(minInterval, feedFailureCeiling, retry.failures)
	retry.retryAt = time.Now().Add(delay)
	timelineRetries.items[key] = retry
	return delay
}

func timelineWorked(owner, repo string, number int64) {
	timelineRetries.mu.Lock()
	defer timelineRetries.mu.Unlock()
	delete(timelineRetries.items, timelineKey(owner, repo, number))
}

// fetchedActivity is one item's activity as read from GitHub.
type fetchedActivity struct {
	entries     []any
	comments    []any
	mergedAt    *string
	processedAt string
}

func pollItemTimeline(ctx context.Context, watch store.GithubItemWatch, api *githubAPI, activeWorkersByOwner map[string][]string) error {
	fetch := func() (fetchedActivity, error) {
		entries, processedAt, err := api.arrayPagesObserved(ctx,
			fmt.Sprintf("repos/%s/%s/issues/%d/timeline", watch.Owner, watch.Repo, watch.Number), nil)
		if err != nil {
			return fetchedActivity{}, err
		}
		// A merge that lands commits directly, as Merge Marshall does, leaves
		// only a closed entry in the timeline. Only the pull request itself
		// records that it merged, so read it when such a close appears.
		var mergedAt *string
		if watch.Kind == "pull_request" && hasCloseWithoutMerge(entries, watch.TimelineAt) {
			pull, err := api.getJSON(ctx, fmt.Sprintf("repos/%s/%s/pulls/%d", watch.Owner, watch.Repo, watch.Number), nil)
			if err != nil {
				return fetchedActivity{}, err
			}
			if at, ok := jsonStr(jsonIndex(pull, "merged_at")); ok {
				mergedAt = &at
			}
		}
		comments := []any{}
		if watch.Kind == "pull_request" {
			// Use the stored cursor, before either source advances it.
			comments, err = api.arrayPages(ctx,
				fmt.Sprintf("repos/%s/%s/pulls/%d/comments", watch.Owner, watch.Repo, watch.Number),
				[]queryParam{{"since", overlapTimestamp(watch.ReviewCommentsAt)}})
			if err != nil {
				return fetchedActivity{}, err
			}
		}
		return fetchedActivity{entries: entries, comments: comments, mergedAt: mergedAt, processedAt: processedAt}, nil
	}
	fetched, err := fetch()
	if err != nil {
		var status githubHTTPStatus
		if !errors.As(err, &status) || (status.status != http.StatusNotFound && status.status != http.StatusGone) {
			return fmt.Errorf("GitHub activity %s/%s#%d: %w", watch.Owner, watch.Repo, watch.Number, err)
		}
		fetched = fetchedActivity{entries: []any{}, comments: []any{}, processedAt: status.observedAt}
	}
	mapped, err := mapItemActivity(&watch, fetched.entries, fetched.comments, fetched.mergedAt)
	if err != nil {
		return err
	}
	var login *string
	if slices.ContainsFunc(mapped.events, func(event store.MappedGithubEvent) bool { return event.Author != nil }) {
		if login, err = api.credentialLogin(ctx); err != nil {
			return err
		}
	}
	if err := api.control.checkEnabled(); err != nil {
		return err
	}
	_, err = blockingDB(func() (bool, error) {
		return store.CommitGithubTimeline(watch, store.GithubItemProgress{
			TimelineAt:       mapped.cursorAt,
			TimelineID:       mapped.cursorID,
			ReviewCommentsAt: mapped.reviewCommentsAt,
			ReviewCommentsID: mapped.reviewCommentsID,
			ProcessedAt:      fetched.processedAt,
		}, mapped.events, login, maps.Clone(activeWorkersByOwner))
	})
	return err
}

type timelineMapping struct {
	events           []store.MappedGithubEvent
	cursorAt         string
	cursorID         int64
	reviewCommentsAt string
	reviewCommentsID int64
}

// mapItemActivity: each source owns its cursor. A later comment read cannot
// advance the timeline past an event that appeared after the timeline read.
func mapItemActivity(watch *store.GithubItemWatch, entries []any, comments []any, mergedAt *string) (timelineMapping, error) {
	mapped, err := mapTimeline(watch, entries, &watch.TimelineAt, mergedAt)
	if err != nil {
		return timelineMapping{}, err
	}
	// Apply the stored boundary to update time, replaying ties.
	// A newly published comment can have an older creation time.
	commentsToMap := []any{}
	for _, comment := range comments {
		if at, ok := reviewCommentTimestamp(comment); ok && !timestampPrecedes(at, watch.ReviewCommentsAt) {
			commentsToMap = append(commentsToMap, comment)
		}
	}
	reviewEntries := []any{jsonvalue.Object{
		{Key: "event", Value: "line-commented"},
		{Key: "comments", Value: commentsToMap},
	}}
	reviewMapping, err := mapTimeline(watch, reviewEntries, nil, nil)
	if err != nil {
		return timelineMapping{}, err
	}
	mapped.events = append(mapped.events, reviewMapping.events...)
	for _, comment := range comments {
		timestamp, ok := reviewCommentTimestamp(comment)
		if !ok {
			continue
		}
		id, ok := jsonI64(jsonIndex(comment, "id"))
		if !ok {
			continue
		}
		if _, ok := timestampMillis(timestamp); !ok {
			return timelineMapping{}, errors.New("invalid GitHub review comment timestamp")
		}
		if compareWatermark(timestamp, uint64(id), mapped.reviewCommentsAt, uint64(mapped.reviewCommentsID)) > 0 {
			mapped.reviewCommentsAt = timestamp
			mapped.reviewCommentsID = id
		}
	}
	return mapped, nil
}

// reviewCommentTimestamp is a review comment's update time, or its creation
// time when it has none.
func reviewCommentTimestamp(comment any) (string, bool) {
	if at, ok := jsonStr(jsonIndex(comment, "updated_at")); ok {
		return at, true
	}
	return commentCreationTimestamp(comment)
}

// hasCloseWithoutMerge is whether the timeline has a close after the cursor
// with no merge before it in the same open interval. Only such a close needs
// the pull request's merge time to tell a merge from a close.
func hasCloseWithoutMerge(entries []any, since string) bool {
	merged := false
	for _, entry := range entries {
		event, _ := jsonStr(jsonIndex(entry, "event"))
		switch event {
		case "merged":
			merged = true
		case "reopened":
			merged = false
		case "closed":
			if at, ok := commentCreationTimestamp(entry); !merged && ok && !timestampPrecedes(at, since) {
				return true
			}
		}
	}
	return false
}

// sameMoment: GitHub records the merge time and the closing entry within a
// second or two of each other.
func sameMoment(left, right string) bool {
	leftMs, okLeft := timestampMillis(left)
	rightMs, okRight := timestampMillis(right)
	if !okLeft || !okRight {
		return false
	}
	difference := leftMs - rightMs
	if difference < 0 {
		difference = -difference
	}
	return difference <= mergeCloseToleranceMs
}

// mapTimeline: entry payloads supply actors, comment text, review state and
// event IDs. Watch metadata supplies only the item's identity and display
// title.
func mapTimeline(watch *store.GithubItemWatch, entries []any, since *string, mergedAt *string) (timelineMapping, error) {
	result := timelineMapping{
		events:           []store.MappedGithubEvent{},
		cursorAt:         watch.TimelineAt,
		cursorID:         watch.TimelineID,
		reviewCommentsAt: watch.ReviewCommentsAt,
		reviewCommentsID: watch.ReviewCommentsID,
	}
	merged := false
	repo := fmt.Sprintf("%s/%s", watch.Owner, watch.Repo)
	itemKind := itemKindFromWatch(watch.Kind)
	number := uint64(watch.Number)
	for _, entry := range entries {
		eventType, _ := jsonStr(jsonIndex(entry, "event"))
		// GitHub emits closed after merged, sometimes in a later second.
		// A reopen starts a new lifecycle interval.
		if eventType == "merged" {
			merged = true
		}
		if eventType == "reopened" {
			merged = false
		}
		values := []any{entry}
		if eventType == "line-commented" {
			comments, ok := jsonArray(jsonIndex(entry, "comments"))
			if !ok {
				return timelineMapping{}, errors.New("GitHub line-commented entry has no comments")
			}
			values = comments
		}
		for _, value := range values {
			timestamp, ok := commentCreationTimestamp(value)
			if !ok {
				continue
			}
			id, ok := jsonI64(jsonIndex(value, "id"))
			if !ok {
				continue
			}
			if _, ok := timestampMillis(timestamp); !ok {
				return timelineMapping{}, errors.New("invalid GitHub timeline timestamp")
			}
			if compareWatermark(timestamp, uint64(id), result.cursorAt, uint64(result.cursorID)) > 0 {
				result.cursorAt = timestamp
				result.cursorID = id
			}
			// IDs belong to different GitHub tables. Replay the boundary second
			// and let the outbox deduplicate, so a lower ID cannot hide an event.
			if since != nil && timestampPrecedes(timestamp, *since) {
				continue
			}
			author, _ := jsonStr(jsonIndex(jsonIndex(value, "user"), "login"))
			text, _ := jsonStr(jsonIndex(value, "body"))
			body := truncateUTF8(text, core.MailboxCommentBodyLimit)
			eventRepo := repo
			var suffix string
			var eventBody core.MailboxEventBody
			var filterAuthor string
			lifecycle := false
			switch {
			case eventType == "commented":
				suffix = "comment"
				eventBody = core.MailboxEventBodyGithubComment{
					ItemKind: itemKind, Number: number, Title: watch.Title,
					Author: author, Body: body, Repo: &eventRepo,
					Recipient: core.LifecycleRecipientCreator,
				}
				filterAuthor = author
			case eventType == "reviewed":
				suffix = "review"
				var reviewState *string
				if state, ok := jsonStr(jsonIndex(value, "state")); ok {
					reviewState = &state
				}
				eventBody = core.MailboxEventBodyGithubReview{
					ItemKind: itemKind, Number: number, Title: watch.Title,
					Author: author, Body: body, ReviewState: reviewState, Repo: &eventRepo,
					Recipient: core.LifecycleRecipientCreator,
				}
				filterAuthor = author
			case eventType == "line-commented":
				suffix = "review-comment"
				eventBody = core.MailboxEventBodyGithubReviewComment{
					ItemKind: itemKind, Number: number, Title: watch.Title,
					Author: author, Body: body, Repo: &eventRepo,
					Recipient: core.LifecycleRecipientCreator,
				}
				filterAuthor = author
			case (eventType == "merged" || eventType == "closed" || eventType == "reopened") && watch.Kind == "pull_request":
				if eventType == "closed" && merged {
					continue
				}
				actor, _ := jsonStr(jsonIndex(jsonIndex(value, "actor"), "login"))
				// Compare times so an earlier close, before a reopen and a
				// later merge, still reads as a close.
				var change core.MailboxPullRequestChange
				switch {
				case eventType == "merged":
					suffix, change = "merged", core.MailboxPullRequestChangeMerged
				case eventType == "closed" && mergedAt != nil && sameMoment(*mergedAt, timestamp):
					suffix, change = "merged", core.MailboxPullRequestChangeMerged
				case eventType == "closed":
					suffix, change = "closed", core.MailboxPullRequestChangeClosedWithoutMerging
				default:
					suffix, change = "reopened", core.MailboxPullRequestChangeReopened
				}
				eventBody = core.MailboxEventBodyGithubPullRequestLifecycle{
					Change: change, Number: number, Title: watch.Title, Actor: actor,
					Recipient: core.LifecycleRecipientCreator, Repo: &eventRepo,
				}
				filterAuthor = actor
				lifecycle = true
			default:
				continue
			}
			var eventKind *core.GithubEventKind
			if kind, ok := timelineEventKinds[eventType]; ok {
				eventKind = &kind
			}
			result.events = append(result.events, store.MappedGithubEvent{
				Key:             fmt.Sprintf("github:%s/%s#%d:%s:%d", watch.Owner, watch.Repo, watch.Number, suffix, id),
				Timestamp:       timestamp,
				GithubEventKind: eventKind,
				GithubID:        &id,
				Author:          &filterAuthor,
				Body:            eventBody,
				Lifecycle:       lifecycle,
			})
		}
	}
	return result, nil
}

// timelineEventKinds is the GitHub ID space of each timeline entry that
// carries a comment or review ID.
var timelineEventKinds = map[string]core.GithubEventKind{
	"commented":      core.GithubEventKindComment,
	"reviewed":       core.GithubEventKindReview,
	"line-commented": core.GithubEventKindReviewComment,
}

// parseGithubItem reads one issues-feed entry; false when it has no number
// or timestamps.
func parseGithubItem(value any) (store.GithubSeenItem, bool) {
	number, okNumber := jsonI64(jsonIndex(value, "number"))
	createdAt, okCreated := jsonStr(jsonIndex(value, "created_at"))
	updatedAt, okUpdated := jsonStr(jsonIndex(value, "updated_at"))
	if !okNumber || !okCreated || !okUpdated {
		return store.GithubSeenItem{}, false
	}
	kind := "issue"
	if jsonHas(value, "pull_request") {
		kind = "pull_request"
	}
	title, _ := jsonStr(jsonIndex(value, "title"))
	body, _ := jsonStr(jsonIndex(value, "body"))
	author, _ := jsonStr(jsonIndex(jsonIndex(value, "user"), "login"))
	url, _ := jsonStr(jsonIndex(value, "html_url"))
	var facets *store.GithubItemFacets
	if state, ok := jsonStr(jsonIndex(value, "state")); ok {
		facets = &store.GithubItemFacets{
			Open:      state == "open",
			Labels:    names(jsonIndex(value, "labels"), "name"),
			Assignees: names(jsonIndex(value, "assignees"), "login"),
		}
	}
	return store.GithubSeenItem{Number: number, Kind: kind, Title: title, Body: body, Author: author, URL: url, CreatedAt: createdAt, UpdatedAt: updatedAt, Facets: facets}, true
}

// names is the field of each object in a JSON array; a bare string is its own
// name.
func names(array any, field string) []string {
	entries, ok := array.([]any)
	if !ok {
		return nil
	}
	var collected []string
	for _, entry := range entries {
		if text, ok := jsonStr(entry); ok {
			collected = append(collected, text)
		} else if text, ok := jsonStr(jsonIndex(entry, field)); ok {
			collected = append(collected, text)
		}
	}
	return collected
}

// queryMatcher evaluates stored queries inside the write transaction that
// records an item. Each subscription's text is parsed once. One that no
// longer parses is reported and skipped, never deleted.
type queryMatcher struct {
	parsed map[int64]*GithubQuery
}

func newQueryMatcher() *queryMatcher {
	return &queryMatcher{parsed: map[int64]*GithubQuery{}}
}

func (m *queryMatcher) Matches(subscription *store.GithubQuerySubscription, item *store.GithubSeenItem) *bool {
	query, seen := m.parsed[subscription.ID]
	if !seen {
		parsed, err := ParseGithubQuery(subscription.Query, nil)
		if err != nil {
			slog.Warn("stored GitHub query no longer parses; skipping it",
				"subscription", subscription.ID, "error", err.Error())
		} else {
			query = &parsed
		}
		m.parsed[subscription.ID] = query
	}
	if query == nil {
		return nil
	}
	state := itemState(item)
	if state == nil {
		return nil
	}
	matched := query.Matches(state)
	return &matched
}

// itemState is an item as a query sees it; nil for an item stored without
// its facets.
func itemState(item *store.GithubSeenItem) *GithubItemState {
	if item.Facets == nil {
		return nil
	}
	return &GithubItemState{
		Kind:      itemKindFromWatch(item.Kind),
		Open:      item.Facets.Open,
		Author:    item.Author,
		Labels:    item.Facets.Labels,
		Assignees: item.Facets.Assignees,
		Title:     item.Title,
		Body:      item.Body,
	}
}

func itemKindFromWatch(kind string) core.GithubItemKind {
	if kind == "pull_request" {
		return core.GithubItemKindPullRequest
	}
	return core.GithubItemKindIssue
}

// compareWatermark orders (timestamp, id) watermarks: by instant when both
// timestamps parse, by their text otherwise, then by id.
func compareWatermark(aAt string, aID uint64, bAt string, bID uint64) int {
	a, okA := core.ParseChronoRFC3339(aAt)
	b, okB := core.ParseChronoRFC3339(bAt)
	order := strings.Compare(aAt, bAt)
	if okA && okB {
		order = a.Compare(b)
	}
	return cmp.Or(order, cmp.Compare(aID, bID))
}

func commentCreationTimestamp(comment any) (string, bool) {
	for _, key := range []string{"created_at", "submitted_at", "updated_at"} {
		if at, ok := jsonStr(jsonIndex(comment, key)); ok {
			return at, true
		}
	}
	return "", false
}

func timestampMillis(timestamp string) (int64, bool) {
	parsed, ok := core.ParseChronoRFC3339(timestamp)
	if !ok {
		return 0, false
	}
	return parsed.UnixMilli(), true
}

func timestampPrecedes(timestamp, boundary string) bool {
	parsedTimestamp, okTimestamp := core.ParseChronoRFC3339(timestamp)
	parsedBoundary, okBoundary := core.ParseChronoRFC3339(boundary)
	if okTimestamp && okBoundary {
		return parsedTimestamp.Before(parsedBoundary)
	}
	return timestamp < boundary
}

// overlapTimestamp is one second before timestamp, written with
// milliseconds in timestamp's offset (`Z` for UTC), as chrono's
// `to_rfc3339_opts(SecondsFormat::Millis, true)` writes it; timestamp itself
// when it does not parse.
func overlapTimestamp(timestamp string) string {
	parsed, ok := core.ParseChronoRFC3339(timestamp)
	if !ok {
		return timestamp
	}
	return parsed.Add(-time.Second).Format("2006-01-02T15:04:05.000Z07:00")
}

// truncateUTF8 is text cut to at most maxBytes, at a character boundary.
func truncateUTF8(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	end := maxBytes
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// spawnBlocking runs work as mj_core::runtime::spawn_blocking does and
// reports a panic in it as an error under what, as Rust's
// `.await.context(what)?` reports the task's JoinError.
func spawnBlocking[T any](what string, work func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	joined, err := core.SpawnBlocking(func() outcome {
		value, err := work()
		return outcome{value: value, err: err}
	}).Join(context.Background())
	if err != nil {
		var zero T
		return zero, fmt.Errorf("%s: %w", what, err)
	}
	return joined.value, joined.err
}

func blockingDB[T any](work func() (T, error)) (T, error) {
	return spawnBlocking("GitHub watch database task failed", work)
}

// githubCredentialState is shared by every poll that uses one credential.
type githubCredentialState struct {
	// rateLimitMu guards rateLimitUntil, the moment before which no request
	// is sent with this credential; nil when none is pending (Rust's
	// `tokio::sync::Mutex<Option<Instant>>`).
	rateLimitMu    sync.Mutex
	rateLimitUntil *time.Time
	// login holds the login cache: receiving it locks the cache and sending
	// it back unlocks it. Rust holds a tokio Mutex across the lookup, which
	// a dropped lookup releases; here a waiter whose ctx ends stops waiting.
	login chan *githubLoginCache
}

// newGithubCredentialState is GithubCredentialState's Default.
func newGithubCredentialState() *githubCredentialState {
	login := make(chan *githubLoginCache, 1)
	login <- &githubLoginCache{}
	return &githubCredentialState{login: login}
}

type githubLoginCache struct {
	success             *string
	retryAt             *time.Time
	consecutiveFailures uint8
}

// githubCredentials is the process-wide credential states, keyed by the
// SHA-256 of the credential (Rust's
// `static OnceLock<Mutex<HashMap<[u8; 32], Arc<GithubCredentialState>>>>`).
var githubCredentials = struct {
	sync.Mutex
	states map[[32]byte]*githubCredentialState
}{states: map[[32]byte]*githubCredentialState{}}

// credentialState is the shared state of token's credential; nil is
// anonymous access.
func credentialState(token *string) *githubCredentialState {
	key := credentialKey(token)
	githubCredentials.Lock()
	defer githubCredentials.Unlock()
	state, ok := githubCredentials.states[key]
	if !ok {
		state = newGithubCredentialState()
		githubCredentials.states[key] = state
	}
	return state
}

func credentialKey(token *string) [32]byte {
	digest := sha256.New()
	if token != nil {
		digest.Write([]byte("token\x00"))
		digest.Write([]byte(*token))
	} else {
		digest.Write([]byte("anonymous"))
	}
	var key [32]byte
	copy(key[:], digest.Sum(nil))
	return key
}

// isLoopbackHost: host is the URL's host as url::Url::host_str gives it, so
// an IPv6 address keeps its brackets and never parses here, as in Rust.
func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if asciiEqualFold(host, "localhost") {
		return true
	}
	// Rust's IpAddr parser takes no zone, and an IPv4-mapped IPv6 address is
	// not an IPv6 loopback address.
	address, err := netip.ParseAddr(host)
	return err == nil && address.Zone() == "" && !address.Is4In6() && address.IsLoopback()
}

type githubAPI struct {
	// base is the API base URL without trailing slashes.
	base   string
	client *http.Client
	// headers are the default headers of every request: Accept, User-Agent
	// and, with a credential, Authorization.
	headers    http.Header
	credential *githubCredentialState
	control    pollControl
}

// queryParam is one query pair; requests keep the order given (Rust's
// `&[(&str, String)]`).
type queryParam struct {
	name  string
	value string
}

// newGithubAPIWithControl is GithubApi::new_with_control: HTTPS, or plain
// HTTP to a loopback host; a redirect is followed only within the base URL's
// origin, for api.github.com or a loopback host, from a `/repos/` request;
// requests time out after apiTimeout.
func newGithubAPIWithControl(base string, token *string, control pollControl) (*githubAPI, error) {
	parsed, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("parse GitHub API base URL: %w", err)
	}
	if parsed.Scheme == "" {
		return nil, errors.New("parse GitHub API base URL: relative URL without a base")
	}
	host := urlHostString(parsed)
	if host == "" {
		if specialURLScheme(parsed.Scheme) {
			return nil, errors.New("parse GitHub API base URL: empty host")
		}
		return nil, errors.New("GitHub API base URL has no host")
	}
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !isLoopbackHost(host)) {
		return nil, errors.New("GitHub API base URL must use HTTPS except for loopback HTTP hosts")
	}
	credential := credentialState(token)
	headers := http.Header{}
	headers.Set("Accept", "application/vnd.github+json")
	headers.Set("User-Agent", "mjolnir/"+core.PackageVersion)
	targets.InstallRustlsCryptoProvider()
	allowedHost := asciiEqualFold(host, "api.github.com") || isLoopbackHost(host)
	if token != nil {
		value := "Bearer " + *token
		if !headerValueVisible(value) {
			return nil, errors.New("invalid GitHub credential header: failed to parse header value")
		}
		headers.Set("Authorization", value)
	}
	return &githubAPI{
		base: strings.TrimRight(base, "/"),
		client: &http.Client{
			Timeout: apiTimeout,
			CheckRedirect: func(attempt *http.Request, previous []*http.Request) error {
				if allowedHost && sameOrigin(attempt.URL, parsed) &&
					len(previous) > 0 && strings.HasPrefix(previous[0].URL.EscapedPath(), "/repos/") {
					if slices.ContainsFunc(previous, func(request *http.Request) bool { return request.URL.String() == attempt.URL.String() }) {
						return errors.New("GitHub redirect loop")
					}
					return nil
				}
				return fmt.Errorf("refused GitHub redirect to %s", attempt.URL)
			},
		},
		headers:    headers,
		credential: credential,
		control:    control,
	}, nil
}

// sameOrigin is `url::Url::origin` equality for two http(s) URLs: scheme,
// host and port, with the scheme's default port filled in.
func sameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) &&
		originHost(left) == originHost(right) &&
		originPort(left) == originPort(right)
}

func originHost(parsed *url.URL) string {
	host := parsed.Hostname()
	if address, err := netip.ParseAddr(host); err == nil {
		return address.String()
	}
	return strings.ToLower(host)
}

func originPort(parsed *url.URL) string {
	if port := parsed.Port(); port != "" {
		return port
	}
	if strings.EqualFold(parsed.Scheme, "https") {
		return "443"
	}
	return "80"
}

// urlHostString is url::Url::host_str: an IPv6 address keeps its brackets.
func urlHostString(parsed *url.URL) string {
	host := parsed.Hostname()
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// specialURLScheme: the WHATWG URL parser Rust's url crate implements
// requires a host for these schemes.
func specialURLScheme(scheme string) bool {
	switch scheme {
	case "http", "https", "ws", "wss", "ftp":
		return true
	}
	return false
}

// headerValueVisible is what http::HeaderValue::from_str accepts: visible
// ASCII and tabs.
func headerValueVisible(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; b != '\t' && (b < 32 || b >= 127) {
			return false
		}
	}
	return true
}

func (a *githubAPI) arrayPages(ctx context.Context, path string, query []queryParam) ([]any, error) {
	values, _, err := a.arrayPagesObserved(ctx, path, query)
	return values, err
}

// arrayPagesObserved reads every page of an array resource, with the
// observed time of the first page.
func (a *githubAPI) arrayPagesObserved(ctx context.Context, path string, query []queryParam) ([]any, string, error) {
	var observedAt *string
	values := []any{}
	for page := 1; ; page++ {
		pageQuery := append(slices.Clone(query),
			queryParam{"per_page", strconv.Itoa(itemsPerPage)},
			queryParam{"page", strconv.Itoa(page)})
		response, err := a.get(ctx, path, pageQuery)
		if err != nil {
			return nil, "", err
		}
		if response.notModified {
			return nil, "", errors.New("unexpected 304 response for paged GitHub request")
		}
		if observedAt == nil {
			observedAt = &response.observedAt
		}
		pageValues, ok := jsonArray(response.value)
		if !ok {
			return nil, "", errors.New("GitHub response is not an array")
		}
		values = append(values, pageValues...)
		if len(pageValues) < itemsPerPage {
			break
		}
	}
	return values, *observedAt, nil
}

func (a *githubAPI) getJSON(ctx context.Context, path string, query []queryParam) (any, error) {
	response, err := a.get(ctx, path, query)
	if err != nil {
		return nil, err
	}
	if response.notModified {
		return nil, fmt.Errorf("unexpected 304 for GitHub resource %s", path)
	}
	return response.value, nil
}

// credentialLogin is the credential's GitHub login, cached once known; nil
// while a failed lookup backs off.
func (a *githubAPI) credentialLogin(ctx context.Context) (*string, error) {
	if err := a.control.checkEnabled(); err != nil {
		return nil, err
	}
	var cache *githubLoginCache
	select {
	case cache = <-a.credential.login:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { a.credential.login <- cache }()
	if cache.success != nil {
		login := *cache.success
		return &login, nil
	}
	if cache.retryAt != nil && cache.retryAt.After(time.Now()) {
		return nil, nil
	}
	user, err := a.getJSON(ctx, "user", nil)
	if err := a.control.checkEnabled(); err != nil {
		return nil, err
	}
	var login string
	if err == nil {
		var ok bool
		if login, ok = jsonStr(jsonIndex(user, "login")); !ok || login == "" {
			err = errors.New("GitHub credential response has no login")
		}
	}
	if err == nil {
		cache.success = &login
		cache.retryAt = nil
		cache.consecutiveFailures = 0
		result := login
		return &result, nil
	}
	if isGithubEventsDisabled(err) {
		return nil, err
	}
	// Ending ctx abandons the lookup, as dropping Rust's future does; it is
	// not a failed lookup.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if cache.consecutiveFailures < math.MaxUint8 {
		cache.consecutiveFailures++
	}
	exponent := min(max(cache.consecutiveFailures, 1)-1, 8)
	retryDelay := min(time.Second<<exponent, 5*time.Minute)
	retryAt := time.Now().Add(retryDelay)
	cache.retryAt = &retryAt
	slog.Debug("GitHub credential login is unknown; lookup will retry after backoff",
		"error", err.Error(), "retry_seconds", uint64(retryDelay/time.Second))
	return nil, nil
}

// get sends a GET for path (relative to the base) with query, after any
// rate-limit deadline of the credential (Rust's GithubApi::get, given the
// request the caller built from the same path and query).
func (a *githubAPI) get(ctx context.Context, path string, query []queryParam) (githubResponse, error) {
	if err := a.control.checkEnabled(); err != nil {
		return githubResponse{}, err
	}
	if err := a.waitForRateLimit(ctx); err != nil {
		return githubResponse{}, err
	}
	if err := a.control.checkEnabled(); err != nil {
		return githubResponse{}, err
	}
	target := a.base + "/" + path
	if len(query) > 0 {
		pairs := make([][2]string, len(query))
		for i, pair := range query {
			pairs[i] = [2]string{pair.name, pair.value}
		}
		separator := "?"
		if strings.Contains(target, "?") {
			separator = "&"
		}
		target += separator + core.FormURLEncodePairs(pairs)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return githubResponse{}, fmt.Errorf("build GitHub REST API request: %w", err)
	}
	request.Header = a.headers.Clone()
	original := request.URL.String()
	response, err := a.client.Do(request)
	if err != nil {
		return githubResponse{}, fmt.Errorf("request GitHub REST API: %w", err)
	}
	defer response.Body.Close()
	a.recordRateLimit(response)
	destination := response.Request.URL
	observed := time.Now()
	if date := response.Header.Get("Date"); date != "" && headerValueVisible(date) {
		if parsed, ok := core.ParseChronoRFC2822(date); ok {
			observed = parsed
		}
	}
	// Date may follow the response snapshot, and local clocks may be ahead.
	observedAt := observed.Add(-30 * time.Second).UTC().Format("2006-01-02T15:04:05Z")
	status := response.StatusCode
	if status == http.StatusNotModified {
		return githubResponse{value: nil, notModified: true, observedAt: observedAt}, nil
	}
	if status < 200 || status > 299 {
		return githubResponse{}, githubHTTPStatus{status: status, observedAt: observedAt}
	}
	if response.ContentLength > githubResponseLimit {
		return githubResponse{}, errors.New("GitHub REST API response is larger than 8 MiB")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, githubResponseLimit+1))
	if err != nil {
		return githubResponse{}, fmt.Errorf("read GitHub REST API response: %w", err)
	}
	if len(body) > githubResponseLimit {
		return githubResponse{}, errors.New("GitHub REST API response is larger than 8 MiB")
	}
	value, err := jsonvalue.Parse(body)
	if err != nil {
		return githubResponse{}, fmt.Errorf("decode GitHub REST API response: %w", err)
	}
	if destination.String() != original {
		reportRepositoryRedirect(request.URL, destination, value)
	}
	return githubResponse{value: value, notModified: false, observedAt: observedAt}, nil
}

// urlPathSegments is `url::Url::path_segments`: the percent-encoded path
// after its leading slash, split at slashes.
func urlPathSegments(parsed *url.URL) []string {
	path := parsed.EscapedPath()
	if path == "" {
		return []string{""}
	}
	return strings.Split(strings.TrimPrefix(path, "/"), "/")
}

// repositoryRedirectIdentity is the old `owner/repo`, the numeric repository
// ID and the canonical name of a repository that a `/repos/` request was
// redirected away from; false when the redirect is not one.
func repositoryRedirectIdentity(original, destination *url.URL, value any) (old, id, name string, ok bool) {
	oldSegments := urlPathSegments(original)
	newSegments := urlPathSegments(destination)
	if len(oldSegments) < 3 || oldSegments[0] != "repos" || len(newSegments) < 2 || newSegments[0] != "repositories" || newSegments[1] == "" {
		return "", "", "", false
	}
	for i := 0; i < len(newSegments[1]); i++ {
		if newSegments[1][i] < '0' || newSegments[1][i] > '9' {
			return "", "", "", false
		}
	}
	item := value
	if items, isArray := jsonArray(value); isArray && len(items) > 0 {
		item = items[0]
	}
	if fullName, isString := jsonStr(jsonIndex(jsonIndex(item, "repository"), "full_name")); isString {
		name = fullName
	} else if canonical, found := canonicalRepositoryName(jsonIndex(item, "repository_url")); found {
		name = canonical
	} else {
		name = "repository ID " + newSegments[1]
	}
	return oldSegments[1] + "/" + oldSegments[2], newSegments[1], name, true
}

// canonicalRepositoryName is `owner/repo` from a `repository_url` on
// api.github.com.
func canonicalRepositoryName(value any) (string, bool) {
	text, isString := jsonStr(value)
	if !isString {
		return "", false
	}
	parsed, err := url.Parse(text)
	if err != nil || parsed.Scheme != "https" || strings.ToLower(parsed.Hostname()) != "api.github.com" {
		return "", false
	}
	path := urlPathSegments(parsed)
	if len(path) == 3 && path[0] == "repos" {
		return path[1] + "/" + path[2], true
	}
	return "", false
}

// reportedRedirects are the renames already warned about, once each (Rust's
// `static REPORTED`).
var reportedRedirects = struct {
	sync.Mutex
	seen map[[2]string]struct{}
}{seen: map[[2]string]struct{}{}}

func reportRepositoryRedirect(original, destination *url.URL, value any) {
	old, id, canonical, ok := repositoryRedirectIdentity(original, destination, value)
	if !ok {
		return
	}
	reportedRedirects.Lock()
	_, reported := reportedRedirects.seen[[2]string{old, id}]
	reportedRedirects.seen[[2]string{old, id}] = struct{}{}
	reportedRedirects.Unlock()
	if !reported {
		slog.Warn("GitHub repository renamed; update its remote", "old", old, "canonical", canonical)
	}
}

func (a *githubAPI) waitForRateLimit(ctx context.Context) error {
	for {
		if err := a.control.checkEnabled(); err != nil {
			return err
		}
		a.credential.rateLimitMu.Lock()
		deadline := a.credential.rateLimitUntil
		a.credential.rateLimitMu.Unlock()
		if deadline == nil {
			return nil
		}
		// Recheck enablement while waiting out a long deadline.
		expired := time.NewTimer(time.Until(*deadline))
		recheck := time.NewTimer(configRecheckInterval)
		select {
		case <-expired.C:
			recheck.Stop()
		case <-recheck.C:
			expired.Stop()
			continue
		case <-ctx.Done():
			expired.Stop()
			recheck.Stop()
			return ctx.Err()
		}
		now := time.Now()
		a.credential.rateLimitMu.Lock()
		if current := a.credential.rateLimitUntil; current != nil && !current.After(now) {
			a.credential.rateLimitUntil = nil
		}
		a.credential.rateLimitMu.Unlock()
	}
}

func (a *githubAPI) recordRateLimit(response *http.Response) {
	now := time.Now().UTC()
	retryAt, limited := core.GithubRateLimitRetryAt(response.StatusCode, response.Header, now)
	if !limited {
		return
	}
	delay := max(retryAt.Sub(now), 0)
	next := time.Now().Add(delay)
	a.credential.rateLimitMu.Lock()
	if current := a.credential.rateLimitUntil; current == nil || current.Before(next) {
		a.credential.rateLimitUntil = &next
	}
	a.credential.rateLimitMu.Unlock()
	slog.Warn("GitHub API rate limit reached; polling will back off", "retry_seconds", uint64(delay/time.Second))
}

// githubHTTPStatus is an unsuccessful GitHub response status.
type githubHTTPStatus struct {
	status     int
	observedAt string
}

func (e githubHTTPStatus) Error() string {
	return "GitHub REST API returned " + httpStatusDisplay(e.status)
}

type githubResponse struct {
	observedAt  string
	value       any
	notModified bool
}

// httpStatusDisplay is the Display of an http::StatusCode: the code and its
// canonical reason, which for a few codes is worded differently from
// net/http's. (A copy of worker's verdictStatusDisplay.)
func httpStatusDisplay(status int) string {
	reason := http.StatusText(status)
	switch status {
	case http.StatusNonAuthoritativeInfo:
		reason = "Non Authoritative Information"
	case http.StatusRequestEntityTooLarge:
		reason = "Payload Too Large"
	case http.StatusRequestURITooLong:
		reason = "URI Too Long"
	case http.StatusRequestedRangeNotSatisfiable:
		reason = "Range Not Satisfiable"
	}
	if reason == "" {
		reason = "<unknown status code>"
	}
	return strconv.Itoa(status) + " " + reason
}

// jsonIndex is serde_json's `value[key]` on a jsonvalue value: the member of
// an object, nil (null) for a missing key or any other value.
func jsonIndex(value any, key string) any {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil
	}
	member, _ := object.Get(key)
	return member
}

// jsonHas is serde_json's `value.get(key).is_some()`: true for a member
// holding null too.
func jsonHas(value any, key string) bool {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return false
	}
	_, present := object.Get(key)
	return present
}

// jsonStr is serde_json's Value::as_str.
func jsonStr(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// jsonI64 is serde_json's Value::as_i64: an integer that fits i64.
func jsonI64(value any) (int64, bool) {
	switch number := value.(type) {
	case int64:
		return number, true
	case uint64:
		if number <= 1<<63-1 {
			return int64(number), true
		}
	}
	return 0, false
}

// jsonArray is serde_json's Value::as_array.
func jsonArray(value any) ([]any, bool) {
	values, ok := value.([]any)
	return values, ok
}

// asciiLowercase is Rust's str::to_ascii_lowercase.
// saturatingAddUint32 is u32::saturating_add.
func saturatingAddUint32(left, right uint32) uint32 {
	if sum := left + right; sum >= left {
		return sum
	}
	return math.MaxUint32
}

func asciiLowercase(text string) string {
	lowered := []byte(text)
	for i, b := range lowered {
		if 'A' <= b && b <= 'Z' {
			lowered[i] = b + ('a' - 'A')
		}
	}
	return string(lowered)
}

// asciiEqualFold is Rust's str::eq_ignore_ascii_case.
func asciiEqualFold(left, right string) bool {
	return len(left) == len(right) && asciiLowercase(left) == asciiLowercase(right)
}
