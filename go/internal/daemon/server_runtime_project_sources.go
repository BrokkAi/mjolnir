// Port of mj-daemon/src/server_runtime/project_sources.rs.

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Inputs that can change a session's source without changing its ID.
//
// Rust derives: Clone, PartialEq, Eq (see `equal`). `target` is an
// `Option<TargetTemplate>`: a nil interface is `None`; the declaration held
// the interface itself, which is the same.
type projectSourceKey struct {
	directory *string
	worktree  *core.ManagedWorktree
	target    core.TargetTemplate
	fallback  core.ProjectSourceIdentity
}

// equal is the derived `PartialEq` of the key.
func (p *projectSourceKey) equal(other *projectSourceKey) bool {
	return reflect.DeepEqual(p, other)
}

func (p *projectSourceKey) matches(id string, controllerArg *controller.Controller) bool {
	state := &controllerArg.State
	session := state.Sessions.GetShared(id)
	if session == nil {
		return false
	}
	if owns, known := state.OwnsEnvironment(id); !known || !owns {
		return false
	}
	checkout, err := state.Checkout(id)
	if err != nil {
		return false
	}
	if _, found := checkout.ProjectDirectory(); !found {
		return false
	}
	key := projectSourceKeyOf(session, checkout, &controllerArg.Config)
	return p.equal(&key)
}

// Rust: `ProjectSourceKey::of`.
func projectSourceKeyOf(session *core.SessionRecord, checkout core.Checkout, config *core.Config) projectSourceKey {
	var worktree *core.ManagedWorktree
	if managed, ok := checkout.Effective().(core.CheckoutManagedWorktree); ok && managed.Worktree != nil {
		copied := *managed.Worktree
		worktree = &copied
	}
	var directory *string
	if path, found := checkout.ProjectDirectory(); found {
		directory = &path
	}
	return projectSourceKey{
		directory: directory,
		worktree:  worktree,
		target:    config.Targets[session.TargetTemplateID],
		fallback:  session.ProjectSource(config),
	}
}

// Rust's `#[cfg(test)] source` field is kept in every build: it is only a
// copy of the last result, and a field cannot exist in test builds alone.
type projectSourceEntry struct {
	key     projectSourceKey
	source  *core.ProjectSourceIdentity
	retryAt *time.Time
	// The error the last attempt failed with, so a retry that fails the same
	// way is not reported again.
	lastError *string
	cancelled *atomic.Bool
}

type projectSourceResolved struct {
	cancelled *atomic.Bool
	sessionID string
	key       projectSourceKey
	result    sessionruntime.Result[core.ProjectSourceIdentity]
}

// Git/SSH probes run independently of snapshot publication and are bounded
// and cancelled when their inputs disappear or the server shuts down.
//
// Entries are kept per project identity session
// ([`State::project_identity_session`]). Borrowers share the environment
// owner's entry, so they do not probe a copied checkout path after suspend.
//
// Rust derives: Default. Use newPhoneProjectSources: the job set is a
// pointer here. The control loop owns the value and calls Drop when it ends.
type phoneProjectSources struct {
	entries           map[string]projectSourceEntry
	jobs              *sessionruntime.JoinSet[projectSourceResolved]
	records           core.SnapshotMap[string, core.SessionRecord]
	environmentOwners core.SnapshotMap[string, string]
	config            *core.Config
	pending           map[string]struct{}
	retries           map[struct {
		V0 time.Time
		V1 string
	}]struct{}
}

// newPhoneProjectSources is `PhoneProjectSources::default()`.
func newPhoneProjectSources() *phoneProjectSources {
	return &phoneProjectSources{
		entries: map[string]projectSourceEntry{},
		jobs:    sessionruntime.NewJoinSet[projectSourceResolved](),
		pending: map[string]struct{}{},
		retries: map[struct {
			V0 time.Time
			V1 string
		}]struct{}{},
	}
}

type projectSourceRetry = struct {
	V0 time.Time
	V1 string
}

// projectSourceJobLimit is how many probes run at once.
const projectSourceJobLimit = 8

// initialized makes the zero value usable as `Default::default()` is.
func (p *phoneProjectSources) initialized() {
	if p.entries == nil {
		p.entries = map[string]projectSourceEntry{}
	}
	if p.jobs == nil {
		p.jobs = sessionruntime.NewJoinSet[projectSourceResolved]()
	}
	if p.pending == nil {
		p.pending = map[string]struct{}{}
	}
	if p.retries == nil {
		p.retries = map[projectSourceRetry]struct{}{}
	}
}

func (p *phoneProjectSources) synchronize(controllerArg *controller.Controller) {
	p.initialized()
	state := &controllerArg.State
	changed := map[string]struct{}{}
	for id := range p.records.Changes(state.Sessions, deepEqualValues[core.SessionRecord]) {
		changed[id] = struct{}{}
	}
	for id := range p.environmentOwners.Changes(state.EnvironmentOwners, deepEqualValues[string]) {
		changed[id] = struct{}{}
	}
	configChanged := p.config == nil || !reflect.DeepEqual(*p.config, controllerArg.Config)
	if configChanged {
		for id := range state.Sessions.Keys() {
			changed[id] = struct{}{}
		}
	}
	ids := make([]string, 0, len(changed))
	for id := range changed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		var key *projectSourceKey
		if session := state.Sessions.GetShared(id); session != nil {
			if owns, known := state.OwnsEnvironment(id); known && owns {
				if checkout, err := state.Checkout(id); err == nil {
					if _, found := checkout.ProjectDirectory(); found {
						made := projectSourceKeyOf(session, checkout, &controllerArg.Config)
						key = &made
					}
				}
			}
		}
		if held, exists := p.entries[id]; key != nil && exists && held.key.equal(key) {
			entry := held
			if state.Sessions.GetShared(id).State.HasLiveWorker() {
				if previous := p.records.GetShared(id); entry.lastError != nil && entry.retryAt == nil &&
					(previous == nil || !previous.State.HasLiveWorker()) {
					p.pending[id] = struct{}{}
				}
			} else if entry.retryAt != nil {
				deadline := *entry.retryAt
				entry.retryAt = nil
				delete(p.retries, projectSourceRetry{V0: deadline, V1: id})
				delete(p.pending, id)
			}
			p.entries[id] = entry
			continue
		}
		if entry, exists := p.entries[id]; exists {
			delete(p.entries, id)
			entry.cancelled.Store(true)
			if entry.retryAt != nil {
				delete(p.retries, projectSourceRetry{V0: *entry.retryAt, V1: id})
			}
		}
		delete(p.pending, id)
		if key != nil {
			p.pending[id] = struct{}{}
		}
	}
	p.records = state.Sessions
	p.environmentOwners = state.EnvironmentOwners
	if configChanged {
		config := controllerArg.Config
		p.config = &config
	}
	now := time.Now()
	var due []projectSourceRetry
	for retry := range p.retries {
		if !retry.V0.After(now) {
			due = append(due, retry)
		}
	}
	slices.SortFunc(due, func(left, right projectSourceRetry) int {
		if order := left.V0.Compare(right.V0); order != 0 {
			return order
		}
		switch {
		case left.V1 < right.V1:
			return -1
		case left.V1 > right.V1:
			return 1
		}
		return 0
	})
	for _, retry := range due {
		delete(p.retries, retry)
		if entry, exists := p.entries[retry.V1]; exists && entry.retryAt != nil && entry.retryAt.Equal(retry.V0) {
			p.pending[retry.V1] = struct{}{}
		}
	}
	for p.jobs.Len() < projectSourceJobLimit {
		id, found := p.popFirstPending()
		if !found {
			break
		}
		session := state.Sessions.GetShared(id)
		if session == nil {
			continue
		}
		checkout, err := state.Checkout(id)
		if err != nil {
			panic("pending project source has a state record: " + err.Error())
		}
		key := projectSourceKeyOf(session, checkout, &controllerArg.Config)
		cancelled := new(atomic.Bool)
		var lastError *string
		if previous, exists := p.entries[session.ID]; exists {
			lastError = previous.lastError
			delete(p.entries, session.ID)
		}
		p.entries[session.ID] = projectSourceEntry{
			key:       key,
			lastError: lastError,
			cancelled: cancelled,
		}
		sourceState := core.NewStateState()
		sourceState.Sessions.CopyEntry(state.Sessions, id, true)
		sourceState.EnvironmentOwners.CopyEntry(state.EnvironmentOwners, id, true)
		sourceController := controller.Controller{Config: controllerArg.Config, State: sourceState}
		sessionID := session.ID
		p.jobs.Spawn(context.Background(), func(context.Context) projectSourceResolved {
			executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(8 * time.Second)
			source, err := sourceController.ResolveSessionProjectSource(sessionID, executor)
			result := sessionruntime.Result[core.ProjectSourceIdentity]{Value: source}
			if err != nil {
				result.Err = errors.New(errorChainText(err))
			}
			return projectSourceResolved{cancelled: cancelled, sessionID: sessionID, key: key, result: result}
		})
	}
}

// popFirstPending is `BTreeSet::pop_first`: the smallest session id.
func (p *phoneProjectSources) popFirstPending() (string, bool) {
	first, found := "", false
	for id := range p.pending {
		if !found || id < first {
			first, found = id, true
		}
	}
	if found {
		delete(p.pending, first)
	}
	return first, found
}

func (p *phoneProjectSources) complete(resolved projectSourceResolved) (string, resolvedProjectSource, bool) {
	p.initialized()
	entry, exists := p.entries[resolved.sessionID]
	if !exists {
		return "", resolvedProjectSource{}, false
	}
	if !entry.key.equal(&resolved.key) || entry.cancelled != resolved.cancelled {
		return "", resolvedProjectSource{}, false
	}
	if resolved.result.Err == nil {
		source := resolved.result.Value
		entry.source = &source
		entry.lastError = nil
		p.entries[resolved.sessionID] = entry
		return resolved.sessionID, resolvedProjectSource{key: resolved.key, source: source}, true
	}
	text := resolved.result.Err.Error()
	if entry.lastError != nil && *entry.lastError == text {
		slog.Debug("could not resolve web project source", "session_id", resolved.sessionID, "error", text)
	} else {
		slog.Warn("could not resolve web project source", "session_id", resolved.sessionID, "error", text)
	}
	entry.lastError = &text
	// Historical checkouts may have been removed permanently. A
	// stopped record is probed once, then only when its inputs change.
	if record := p.records.GetShared(resolved.sessionID); record != nil && record.State.HasLiveWorker() {
		deadline := time.Now().Add(30 * time.Second)
		entry.retryAt = &deadline
		p.retries[projectSourceRetry{V0: deadline, V1: resolved.sessionID}] = struct{}{}
	}
	p.entries[resolved.sessionID] = entry
	return "", resolvedProjectSource{}, false
}

// Rust: `Drop::drop`. The control loop calls it when it ends, so every probe
// still running stops.
func (p *phoneProjectSources) Drop() {
	for _, entry := range p.entries {
		entry.cancelled.Store(true)
	}
}
