package history

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// WikiIndexer keeps only the watch contract used by connected clients.
// All work is restartable from the source tokens in mj.sqlite3.
type WikiSyncState = client.WikiSyncStatus
type WikiIndexer struct{ inner *poller }
type poller struct {
	mu      sync.Mutex
	updates *async.WatchCell[WikiSyncState]
	notify  chan struct{}
}

func SpawnWikiIndexer() WikiIndexer {
	epoch, err := core.NewSessionID()
	if err != nil {
		panic(err)
	}
	return WikiIndexer{&poller{updates: async.NewWatchCell(WikiSyncState{Epoch: epoch}), notify: make(chan struct{}, 1)}}
}
func InertWikiIndexer() WikiIndexer        { return SpawnWikiIndexer() }
func (w WikiIndexer) State() WikiSyncState { return w.inner.updates.Borrow() }
func (w WikiIndexer) Status() client.WikiStatus {
	state := client.WikiIndexStateIndexing
	if w.State().Successful != 0 {
		state = client.WikiIndexStateReady
	}
	return client.WikiStatus{State: state}
}
func (w WikiIndexer) update(fn func(*WikiSyncState)) WikiSyncState {
	w.inner.mu.Lock()
	defer w.inner.mu.Unlock()
	s := w.State()
	fn(&s)
	s.Version++
	w.inner.updates.SendReplace(s)
	return s
}
func (w WikiIndexer) RequestSync(_ bool) uint64 {
	s := w.update(func(s *WikiSyncState) { s.Requested = s.Started + 1 })
	select {
	case w.inner.notify <- struct{}{}:
	default:
	}
	return s.Requested
}
func (w WikiIndexer) SyncNow(ctx context.Context, full bool) error {
	return w.waitCovered(ctx, w.RequestSync(full))
}
func (w WikiIndexer) WatchAfter(ctx context.Context, epoch string, after uint64, recordWait func(time.Duration)) (WikiSyncState, error) {
	for {
		changed, stop := w.inner.updates.Subscribe()
		state := w.inner.updates.Borrow()
		if state.Epoch != epoch || state.Version > after {
			stop()
			return state, nil
		}
		waitStarted := time.Now()
		select {
		case <-changed:
			recordWait(time.Since(waitStarted))
			stop()
		case <-ctx.Done():
			recordWait(time.Since(waitStarted))
			stop()
			return WikiSyncState{}, ctx.Err()
		}
	}
}
func (w WikiIndexer) waitCovered(ctx context.Context, target uint64) error {
	for {
		changed, stop := w.inner.updates.Subscribe()
		state := w.inner.updates.Borrow()
		if state.Finished >= target {
			stop()
			if state.Successful >= target {
				return nil
			}
			if failed, ok := state.Outcome.(client.WikiSyncOutcomeFailed); ok {
				return errors.New(failed.Reason)
			}
			return fmt.Errorf("SessionWiki generation %d finished without covering target %d", state.Finished, target)
		}
		select {
		case <-changed:
			stop()
		case <-ctx.Done():
			stop()
			return ctx.Err()
		}
	}
}

func (w WikiIndexer) RunWarm(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	w.RequestSync(true)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.RequestSync(true)
			continue
		case <-w.inner.notify:
		}
		if s := w.State(); s.Requested <= s.Finished {
			continue
		}
		w.update(func(s *WikiSyncState) { s.Started = s.Requested; s.Running = &client.WikiSyncProgress{Phase: "native"} })
		err := poll(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Error("history import failed", "error", err)
		}
		w.update(func(s *WikiSyncState) {
			s.Running = nil
			s.Finished = s.Started
			if err != nil {
				s.Outcome = client.WikiSyncOutcomeFailed{Reason: err.Error()}
			} else {
				s.Successful = s.Started
				s.Outcome = client.WikiSyncOutcomeSucceeded{}
			}
		})
	}
}
func poll(ctx context.Context) error {
	if err := core.ReachTestHook("sessionwiki_sync_pass"); err != nil {
		return err
	}
	if err := store.ImportLegacyHistory(ctx, nativeparser.ResolveWikiNative); err != nil {
		return err
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	known := map[string]string{}
	err = store.WithHistoryReadTx(ctx, func(q store.Queryer) error {
		rows, err := q.Query("SELECT root_key,source_key,change_token FROM history_sessions WHERE source='native' AND archived_at_ms IS NULL")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var root, key, token string
			if err := rows.Scan(&root, &key, &token); err != nil {
				return err
			}
			known[root+"\x00"+key] = token
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	for _, a := range nativeAdapters(&config) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := pollAdapter(ctx, a, known); err != nil {
			return err
		}
	}
	return nil
}

func pollAdapter(ctx context.Context, a nativeparser.Adapter, known map[string]string) error {
	kind, ok := harnessForTool(a.Name())
	if !ok {
		return nil
	}
	root, ok := a.Root()
	if !ok {
		return nil
	}
	root = fmt.Sprintf("%T/%s", a, root)
	type entry struct {
		path, token string
		db          bool
	}
	var entries []entry
	incomplete := false
	if shared := a.Store(); shared != nil {
		incomplete = shared.HadError
		for _, k := range shared.Keys {
			entries = append(entries, entry{k.Key, strconv.FormatInt(k.Token, 10), true})
		}
	}
	files := a.Discover()
	incomplete = incomplete || files.HadError
	for _, path := range files.Files {
		info, err := os.Stat(path)
		if err != nil {
			incomplete = true
			continue
		}
		entries = append(entries, entry{path, fmt.Sprintf("%d-%d", info.ModTime().UnixNano(), info.Size()), false})
	}
	seen := make([]string, 0, len(entries))
	for _, e := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		seen = append(seen, e.path)
		if known[root+"\x00"+e.path] == e.token {
			continue
		}
		if !e.db && (kind == core.HarnessKindClaude || kind == core.HarnessKindCodex) {
			eligible, err := mjimport.NativeScanCacheShared().IndexEligible(kind, e.path)
			if err != nil || !eligible {
				continue
			}
		}
		native, ok, definitive := nativeparser.NativeIDDefinitive(a, e.path)
		if !ok || !definitive || native == "" {
			continue
		}
		parse := nativeparser.ParseSession
		if e.db {
			parse = nativeparser.ParseSessionKey
		}
		session, err := parse(a, e.path)
		if err != nil || session == nil || session.Subagent || len(session.Messages) == 0 {
			continue
		}
		id := store.NativeHistoryID(kind.ID(), native)
		source := store.HistorySource{ID: id, Native: native, Harness: kind.ID(), Tool: a.Name(), Project: session.Project, Title: session.Title, Root: root, Path: e.path, Token: e.token, Start: millis(session.Started), End: millis(session.Ended)}
		for i, m := range session.Messages {
			row := store.HistoryMessage{Key: strconv.Itoa(i), Position: uint64(i + 1), Text: m.Text, Role: string(m.Role), Created: millis(m.Ts)}
			if ev, ok := m.Tool.(*nativeparser.ToolEventSummary); ok {
				summary := ev.Summary
				args, err := jsonvalue.Marshal(summary.Args)
				if err != nil {
					return err
				}
				call := acp.ToolCall{Title: summary.Name, RawInput: args}
				name, protected := transcript.HistoryToolName(&call)
				action := &store.HistoryAction{Name: name, Status: "unsettled"}
				if summary.IsError != nil {
					action.Status = "completed"
					if *summary.IsError {
						action.Status = "failed"
						if !protected && summary.Output != nil {
							action.Snippet, _ = transcript.ToolErrorSnippet(*summary.Output)
						}
					}
				}
				if strings.HasPrefix(name, "spawn_") {
					action.Params = core.HistorySpawnParams(args)
				}
				if protected || strings.HasPrefix(name, "spawn_") {
					row.Text = name + " " + action.Status
				} else if preview := transcript.ToolCommandPreview(&call); preview != nil {
					action.Preview = *preview
				}
				row.Action = action
			}
			source.Messages = append(source.Messages, row)
		}
		if err := store.UpsertPolledNativeSession(ctx, &source); err != nil {
			return err
		}
	}
	if incomplete {
		return nil
	}
	return store.MarkMissingNativeArchived(ctx, root, seen)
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
	var adapters []nativeparser.Adapter
	for _, profile := range config.EnabledProfiles() {
		kind := profile.Kind
		if kind.IsMuse() {
			kind = core.HarnessKindMuse
		}
		// A second adapter for the same home would only walk it twice.
		key := identity{kind: kind, home: strings.Join(core.PathComponents(profile.Home), "\x00")}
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
			adapters = append(adapters,
				nativeparser.CodexInHome(home),
				nativeparser.CodexArchivedIn(home),
				nativeparser.CodexHistoryInHome(home),
			)
		case core.HarnessKindClaude:
			adapters = append(adapters, nativeparser.ClaudeCodeInHome(home))
		case core.HarnessKindKimi:
			adapters = append(adapters, nativeparser.KimiCodeInHome(home))
		// Earlier mj Grok/Muse keys used the configured home spelling,
		// including symlinks. Keep those IDs and reconciliation scopes.
		case core.HarnessKindGrok:
			adapters = append(adapters, nativeparser.GrokBuildInHome(home).KeepConfiguredPaths())
		case core.HarnessKindMuse, core.HarnessKindMuseNative:
			// Share the import root, including native Windows separators.
			root, err := checkpoint.MuseSessionsRoot(home)
			if err != nil {
				panic("Muse always has a nested data directory: " + err.Error())
			}
			adapters = append(adapters, nativeparser.MuseInSessionsRoot(root).KeepConfiguredPaths())
		case core.HarnessKindDsh:
			adapters = append(adapters, nativeparser.DshInHome(home))
		case core.HarnessKindOpenCode, core.HarnessKindMcode:
		case core.HarnessKindAntigravity:
			adapters = append(adapters, nativeparser.AntigravityCLIInHome(home))
		default:
			panic(fmt.Sprintf("unknown harness kind %q", string(profile.Kind)))
		}
	}
	for _, adapter := range nativeparser.All() {
		if kind, ok := harnessForTool(adapter.Name()); ok && kind == core.HarnessKindOpenCode {
			adapters = append(adapters, adapter)
		}
	}
	return adapters
}

func (w WikiIndexer) Watch() *async.WatchCell[WikiSyncState] { return w.inner.updates }
