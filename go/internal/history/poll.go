package history

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// One goroutine runs both jobs. Each has its own watch epoch so that a
// native scan cannot replace the archive result seen by ordinary searches.
type WikiIndexer struct {
	archive, native *async.WatchCell[SyncRequest]
}

func newSyncWatch(requested uint64) *async.WatchCell[SyncRequest] {
	epoch, err := core.NewSessionID()
	if err != nil {
		panic(err)
	}
	return async.NewWatchCell(SyncRequest{WikiSyncStatus: client.WikiSyncStatus{Epoch: epoch, Requested: requested}})
}

func SpawnWikiIndexer() WikiIndexer {
	return WikiIndexer{archive: newSyncWatch(1), native: newSyncWatch(0)}
}

func InertWikiIndexer() WikiIndexer { return SpawnWikiIndexer() }

func (w WikiIndexer) Status() client.WikiStatus {
	switch outcome := w.archive.Borrow().Outcome.(type) {
	case client.WikiSyncOutcomeSucceeded:
		return client.WikiStatus{State: client.WikiIndexStateReady}
	case client.WikiSyncOutcomeFailed:
		return client.WikiStatus{State: client.WikiIndexStateIndexing, Error: outcome.Reason}
	default:
		return client.WikiStatus{State: client.WikiIndexStateIndexing}
	}
}

// SyncRequest takes a snapshot for the web viewer. A waiting CLI also
// holds the completion of the exact native pass it joined, even after
// another pass replaces the latest snapshot.
type SyncRequest struct {
	client.WikiSyncStatus
	pass *nativePass
}

type nativePass struct {
	done   chan struct{}
	result client.WikiSyncStatus
}

func (s SyncRequest) WaitNative(ctx context.Context) (client.WikiSyncStatus, error) {
	select {
	case <-s.pass.done:
		result := s.pass.result
		result.Target = s.Target
		return result, nil
	case <-ctx.Done():
		return client.WikiSyncStatus{}, ctx.Err()
	}
}

func (w WikiIndexer) RequestSync(native bool) SyncRequest {
	var status SyncRequest
	if native {
		// Join an active or queued scan under the same lock that publishes
		// completion. Only the first request after completion wakes the loop.
		w.native.SendIfModified(func(s *SyncRequest) bool {
			start := s.Requested == s.Finished
			if start {
				s.pass = &nativePass{done: make(chan struct{})}
				s.Requested++
				s.Version++
			}
			status = *s
			return start
		})
	} else {
		status = w.archive.Borrow()
	}
	target := status.Requested
	status.Target = &target
	return status
}

func (w WikiIndexer) WatchAfter(ctx context.Context, epoch string, after uint64, recordWait func(time.Duration)) (client.WikiSyncStatus, error) {
	watch := w.archive
	if epoch == w.native.Borrow().Epoch {
		watch = w.native
	}
	for {
		changed, stop := watch.Subscribe()
		state := watch.Borrow()
		if state.Epoch != epoch || state.Version > after {
			stop()
			return state.WikiSyncStatus, nil
		}
		waitStarted := time.Now()
		select {
		case <-changed:
			recordWait(time.Since(waitStarted))
			stop()
		case <-ctx.Done():
			recordWait(time.Since(waitStarted))
			stop()
			return client.WikiSyncStatus{}, ctx.Err()
		}
	}
}

func (w WikiIndexer) RunWarm(ctx context.Context) {
	importArchive := func(ctx context.Context) error {
		return store.ImportLegacyHistory(ctx, nativeparser.ResolveWikiNative)
	}
	runHistoryPass(ctx, w.archive, "archive", importArchive)
	for ctx.Err() == nil {
		changed := w.native.Changed()
		if s := w.native.Borrow(); s.Requested == s.Finished {
			select {
			case <-ctx.Done():
				return
			case <-changed:
				continue
			}
		}
		if _, failed := w.archive.Borrow().Outcome.(client.WikiSyncOutcomeFailed); failed {
			runHistoryPass(ctx, w.archive, "archive", importArchive)
		}
		runHistoryPass(ctx, w.native, "native", pollNative)
	}
}

func runHistoryPass(ctx context.Context, watch *async.WatchCell[SyncRequest], phase string, run func(context.Context) error) {
	if ctx.Err() != nil {
		return
	}
	// Only RunWarm starts a pass. Until it publishes Finished, requests
	// join this generation and leave the watch unchanged.
	s := watch.Borrow()
	s.Requested = s.Finished + 1
	s.Started = s.Requested
	s.Running = &client.WikiSyncProgress{Phase: phase}
	s.Version++
	watch.SendReplace(s)
	err := core.ReachTestHook("sessionwiki_sync_pass")
	if err == nil {
		err = run(ctx)
	}
	if ctx.Err() != nil {
		return
	}
	s.Running = nil
	s.Finished = s.Started
	if err != nil {
		if previous, failed := s.Outcome.(client.WikiSyncOutcomeFailed); !failed || previous.Reason != err.Error() {
			slog.Warn("history refresh incomplete, retry on explicit sync", "phase", phase, "error", err)
		}
		s.Outcome = client.WikiSyncOutcomeFailed{Reason: err.Error()}
	} else {
		s.Successful = s.Started
		s.Outcome = client.WikiSyncOutcomeSucceeded{}
	}
	s.Version++
	watch.SendReplace(s)
	if s.pass != nil {
		s.pass.result = s.WikiSyncStatus
		close(s.pass.done)
	}
}

func pollNative(ctx context.Context) error {
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	return pollAdapters(ctx, nativeAdapters(&config))
}

type indexedSource struct{ id, token string }
type nativeEntry struct {
	path, token string
	db          bool
}

var grokAgentHostRootPrefix = fmt.Sprintf("%T/", (*nativeparser.GrokBuildAgentHost)(nil))

type pollSnapshot struct {
	known          map[string]map[string]indexedSource
	owned, claimed map[string]bool
	grokAgentHost  map[string]bool
	inventoried    map[string]map[string]bool
	uncertain      map[string]bool
	ignored        []string
}

func pollAdapters(ctx context.Context, adapters []nativeparser.Adapter) error {
	p := pollSnapshot{
		known:         make(map[string]map[string]indexedSource),
		claimed:       make(map[string]bool),
		grokAgentHost: make(map[string]bool),
		inventoried:   make(map[string]map[string]bool),
		uncertain:     make(map[string]bool),
	}
	err := store.WithHistoryReadTx(ctx, func(q store.Queryer) error {
		var err error
		p.owned, err = store.NativeHistoryOwners(q)
		if err != nil {
			return err
		}
		rows, err := q.Query("SELECT root_key,source_key,change_token,session_id,archived_at_ms IS NOT NULL FROM history_sessions WHERE source='native'")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var root, key, token, id string
			var archived bool
			if err := rows.Scan(&root, &key, &token, &id, &archived); err != nil {
				return err
			}
			if strings.HasPrefix(root, grokAgentHostRootPrefix) {
				p.grokAgentHost[id] = true
			}
			if archived {
				continue
			}
			if p.known[root] == nil {
				p.known[root] = make(map[string]indexedSource)
			}
			p.known[root][key] = indexedSource{id, token}
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, a := range adapters {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := p.pollAdapter(ctx, a); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", a.Name(), err))
		}
	}
	// Only now can we tell a disappearance from a move to a different
	// reader. Even an incomplete read at the new path keeps the old row live.
	var absent []string
	for tool, ids := range p.inventoried {
		if p.uncertain[tool] {
			continue
		}
		for id := range ids {
			if !p.claimed[id] {
				absent = append(absent, id)
			}
		}
	}
	failures = append(failures, store.ReconcileNativeSources(ctx, absent, p.ignored))
	return errors.Join(failures...)
}

func (p *pollSnapshot) pollAdapter(ctx context.Context, a nativeparser.Adapter) error {
	kind, ok := harnessForTool(a.Name())
	if !ok {
		return nil
	}
	root, ok := a.Root()
	if !ok {
		return nil
	}
	_, rootErr := os.Stat(root)
	root = fmt.Sprintf("%T/%s", a, root)
	var entries []nativeEntry
	incomplete := rootErr != nil
	if shared := a.Store(); shared != nil {
		incomplete = incomplete || shared.HadError
		for _, k := range shared.Keys {
			entries = append(entries, nativeEntry{k.Key, strconv.FormatInt(k.Token, 10), true})
		}
	} else {
		// A shared store supersedes files left behind by a native migration.
		files := a.Discover()
		incomplete = incomplete || files.HadError
		for _, path := range files.Files {
			info, err := os.Stat(path)
			if err != nil {
				incomplete = true
				continue
			}
			entries = append(entries, nativeEntry{path, fmt.Sprintf("%d-%d", info.ModTime().UnixNano(), info.Size()), false})
		}
	}
	previous := p.known[root]
	if p.inventoried[a.Name()] == nil {
		p.inventoried[a.Name()] = map[string]bool{}
	}
	var failures []error
	// A missing root is a gap only while it still holds rows no other root
	// has taken over. Grok 2.0 is polled before 1.0, so once it has claimed
	// every migrated session, deleting the old `sessions` directory is not one.
	if incomplete && (p.holdsUnclaimed(previous) || !errors.Is(rootErr, os.ErrNotExist)) {
		p.uncertain[a.Name()] = true
		failures = append(failures, fmt.Errorf("incomplete native inventory at %s", root))
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Choose the first source for a native ID before parsing. A cached or
		// partially written rollout still takes precedence over SQLite.
		old := previous[e.path]
		if old.token == e.token && !p.owned[old.id] {
			p.claimed[old.id] = true
			continue
		}
		if err := p.refresh(ctx, a, kind, root, e, old); err != nil {
			// An unreadable source without a known identity may be a move
			// from any other root of this harness. Keep those rows until retry.
			if old.id != "" {
				p.claimed[old.id] = true
			} else {
				p.uncertain[a.Name()] = true
			}
			failures = append(failures, fmt.Errorf("%s: %w", e.path, err))
		}
	}
	for _, old := range previous {
		if incomplete {
			p.claimed[old.id] = true
		} else {
			p.inventoried[a.Name()][old.id] = true
		}
	}
	return errors.Join(failures...)
}

// holdsUnclaimed is whether any of an adapter's previously indexed sources
// names a session that no adapter polled so far has claimed.
func (p *pollSnapshot) holdsUnclaimed(previous map[string]indexedSource) bool {
	for _, old := range previous {
		if !p.claimed[old.id] {
			return true
		}
	}
	return false
}

func (p *pollSnapshot) refresh(ctx context.Context, a nativeparser.Adapter, kind core.HarnessKind, root string, e nativeEntry, old indexedSource) error {
	native, child := nativeparser.HistoryIdentity(a, e.path)
	if native == "" {
		return errors.New("could not read native session identity")
	}
	id := store.NativeHistoryID(kind.ID(), native)
	if p.owned[id] {
		p.ignored = append(p.ignored, id)
		return nil
	}
	// Once Grok 2.0 has indexed a session, never let its stale pre-migration
	// 1.0 shadow reclaim or overwrite the row (even after deletion/archival).
	if _, legacy := a.(*nativeparser.GrokBuild); legacy && p.grokAgentHost[id] {
		return nil
	}
	if p.claimed[id] {
		return nil
	}
	p.claimed[id] = true
	if child {
		p.ignored = append(p.ignored, id)
		return nil
	}
	// SQLite is a fallback. A damaged, newly moved rollout may
	// still own this thread even if its header could not be read.
	if _, fallback := a.(*nativeparser.CodexHistory); fallback && p.uncertain[a.Name()] && p.inventoried[a.Name()][id] {
		return nil
	}
	session, err := nativeparser.ParseHistory(ctx, a, e.path, e.db)
	if err != nil {
		return err
	}
	if session == nil || session.Incomplete {
		return errors.New("incomplete native transcript")
	}
	// Header discovery can skip owned sources, but it cannot authorize
	// a write. Bind the actual transcript to the identity read with it.
	if session.ObservedID != nil && *session.ObservedID != native {
		return errors.New("native session identity changed during refresh")
	}
	if session.Subagent {
		p.ignored = append(p.ignored, id)
		return nil
	}
	if len(session.Messages) == 0 {
		if old.id != "" {
			return errors.New("previously indexed transcript is empty")
		}
		return nil
	}
	source := store.HistorySource{ID: id, Native: native, Harness: kind.ID(), Tool: a.Name(), Project: session.Project, Title: session.Title, Root: root, Path: e.path, Token: e.token, Start: millis(session.Started), End: millis(session.Ended)}
	for i, m := range session.Messages {
		row := store.HistoryMessage{Key: strconv.Itoa(i), Position: uint64(i + 1), Text: m.Text, Role: string(m.Role), Created: millis(m.Ts)}
		if ev, ok := m.Tool.(*nativeparser.ToolEventSummary); ok {
			tool, err := ev.Summary.CompactNativeTool(i)
			if err != nil {
				return err
			}
			compact, err := store.HistoryItem(&core.TranscriptItem{Body: tool})
			if err != nil {
				return err
			}
			row.Action, row.Text = compact.Action, compact.Text
		}
		source.Messages = append(source.Messages, row)
	}
	return store.UpsertPolledNativeSession(ctx, &source)
}
func millis(t *time.Time) *int64 {
	if t == nil {
		return nil
	}
	v := t.UnixMilli()
	return &v
}
func nativeAdapters(config *core.Config) []nativeparser.Adapter {
	// Two profiles may share one home, and two harnesses may share one home
	// path without sharing sessions. Both Muse adapters read the same native
	// session root, so they share one identity. A home is compared by its path
	// components, as Rust's Path is.
	type identity struct {
		kind core.HarnessKind
		home string
	}
	seen := map[identity]struct{}{}
	var adapters, archived, legacyGrok, databases []nativeparser.Adapter
	for _, profile := range config.EnabledProfiles() {
		kind := profile.Kind
		if kind.IsMuse() {
			kind = core.HarnessKindMuse
		}
		// A second adapter for the same home would only walk it twice.
		key := identity{kind: kind, home: strings.Join(core.PathComponents(profile.Home), "\x00")}
		if kind == core.HarnessKindOpenCode {
			// All enabled OpenCode profiles share one store on this host.
			key.home = ""
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		home := profile.Home
		switch profile.Kind {
		// Codex moves an archived thread's rollout to `archived_sessions`,
		// and may keep a thread only in its history database after the
		// rollout is gone. Each place needs its own adapter.
		case core.HarnessKindCodex:
			adapters = append(adapters, nativeparser.CodexInHome(home))
			archived = append(archived, nativeparser.CodexArchivedIn(home))
			databases = append(databases, nativeparser.CodexHistoryInHome(home))
		case core.HarnessKindClaude:
			adapters = append(adapters, nativeparser.ClaudeCodeInHome(home))
		case core.HarnessKindKimi:
			adapters = append(adapters, nativeparser.KimiCodeInHome(home))
		// Earlier mj Grok/Muse keys used the configured home spelling,
		// including symlinks. Keep those IDs and reconciliation scopes.
		// Grok 2.0 migrates 1.0 sessions in place under the same ID and may
		// leave the 1.0 copy behind, so every 2.0 store runs before any 1.0
		// store across all configured homes.
		case core.HarnessKindGrok:
			adapters = append(adapters, nativeparser.GrokBuildAgentHostInHome(home).KeepConfiguredPaths())
			legacyGrok = append(legacyGrok, nativeparser.GrokBuildInHome(home).KeepConfiguredPaths())
		case core.HarnessKindMuse, core.HarnessKindMuseNative:
			// Share the import root, including native Windows separators.
			root, err := checkpoint.MuseSessionsRoot(home)
			if err != nil {
				panic("Muse always has a nested data directory: " + err.Error())
			}
			adapters = append(adapters, nativeparser.MuseInSessionsRoot(root).KeepConfiguredPaths())
		case core.HarnessKindDsh:
			adapters = append(adapters, nativeparser.DshInHome(home))
		case core.HarnessKindOpenCode:
			adapters = append(adapters, nativeparser.OpenCodeDefault())
		// No native reader reads MiniMax Code or Copilot CLI sessions yet.
		case core.HarnessKindMcode, core.HarnessKindCopilot, core.HarnessKindVibe:
		case core.HarnessKindAntigravity:
			adapters = append(adapters, nativeparser.AntigravityCLIInHome(home))
		default:
			panic(fmt.Sprintf("unknown harness kind %q", string(profile.Kind)))
		}
	}
	return append(append(append(adapters, archived...), legacyGrok...), databases...)
}
