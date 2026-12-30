package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type HistorySource struct {
	ID, Tool, Harness, Root, Path, Token, Native, Title, Project, Target, Profile string
	Start, End, Archived                                                          *int64
	Messages                                                                      []HistoryMessage
}

func historyWrite(ctx context.Context, label string, fn func(Queryer) error) error {
	_, err := submitDatabaseWrite(label, func(c *Connection) (unitResult, error) {
		if err := ctx.Err(); err != nil {
			return unitResult{}, err
		}
		tx, err := c.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		if err := fn(tx.WithContext(ctx)); err != nil {
			return unitResult{}, err
		}
		return unitResult{}, tx.Commit()
	})
	return err
}
func importParent(q Queryer, s *HistorySource, source string) error {
	_, err := q.Exec(`INSERT INTO history_sessions(session_id,source,tool,harness,root_key,source_key,change_token,native_id,title,project,target,profile,started_at_ms,ended_at_ms,archived_at_ms,sort_at_ms)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,coalesce(?13,?14,0))
 ON CONFLICT(session_id) DO UPDATE SET source=excluded.source,root_key=excluded.root_key,source_key=excluded.source_key,change_token=excluded.change_token,
 title=excluded.title,project=excluded.project,started_at_ms=excluded.started_at_ms,ended_at_ms=excluded.ended_at_ms,archived_at_ms=excluded.archived_at_ms
 WHERE history_sessions.source=excluded.source OR (history_sessions.source='legacy_wiki' AND excluded.source='native')`, s.ID, source, s.Tool, s.Harness, s.Root, s.Path, s.Token, s.Native, core.SanitizeAndRedactHistory(s.Title), s.Project, s.Target, s.Profile, s.Start, s.End, s.Archived)
	return err
}

func NativeHistoryID(harness, nativeID string) string {
	return "native-" + harness + "-" + base64.RawURLEncoding.EncodeToString([]byte(nativeID))
}

// One source of managed identities for the poll snapshot and the final
// writer check. An adoption can commit between discovery and parsing.
const historyOwners = `SELECT CASE WHEN harness='muse-native' THEN 'muse' ELSE harness END AS kind,native_id FROM (
 SELECT harness,native_id FROM history_native_ownership
 UNION ALL SELECT harness_kind,native_session_id FROM sessions WHERE native_session_id IS NOT NULL
 UNION ALL SELECT harness_kind,native_session_id FROM session_native_conversations
)`

func NativeHistoryOwners(q Queryer) (map[string]bool, error) {
	rows, err := q.Query(historyOwners)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owned := map[string]bool{}
	for rows.Next() {
		var harness, native string
		if err := rows.Scan(&harness, &native); err != nil {
			return nil, err
		}
		owned[NativeHistoryID(harness, native)] = true
	}
	return owned, rows.Err()
}

func nativeOwned(q Queryer, s *HistorySource) (bool, error) {
	var owned bool
	err := q.QueryRow("SELECT EXISTS(SELECT 1 FROM ("+historyOwners+") WHERE kind=? AND native_id=?)", s.Harness, s.Native).Scan(&owned)
	return owned, err
}

// The single native poller owns these rows until adoption. Diff on a read
// snapshot so an append never makes the writer walk the whole transcript.
// A later result can change an earlier action even in an append-only file.
func nativeChanges(ctx context.Context, s *HistorySource) (string, error) {
	var changes []HistoryMessage
	present := make([]bool, len(s.Messages))
	unchanged := make([]bool, len(s.Messages))
	err := WithHistoryReadTx(ctx, func(q Queryer) error {
		rows, err := q.Query(`SELECT m.item_key,m.sort_pos,m.role,m.created_at_ms,m.text,
 a.message_id IS NOT NULL,coalesce(a.stable_id,''),coalesce(a.tool_name,''),coalesce(a.status,''),a.exit_code,
 nullif(a.signal,''),a.duration_ms,coalesce(a.command_preview,''),coalesce(a.error_snippet,''),a.params_json
 FROM history_messages m LEFT JOIN history_actions a ON a.message_id=m.id WHERE m.session_id=?`, s.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var old HistoryMessage
			var a HistoryAction
			var action bool
			var params []byte
			if err := rows.Scan(&old.Key, &old.Position, &old.Role, &old.Created, &old.Text, &action, &a.StableID, &a.Name, &a.Status, &a.Exit, &a.Signal, &a.Duration, &a.Preview, &a.Snippet, &params); err != nil {
				return err
			}
			if old.Position == 0 || old.Position > uint64(len(s.Messages)) {
				// An empty message removes the obsolete position.
				changes = append(changes, HistoryMessage{Key: old.Key})
				continue
			}
			if action {
				a.Params = params
				old.Action = &a
			}
			i := old.Position - 1
			present[i] = true
			unchanged[i] = reflect.DeepEqual(old, storedMessage(s.Messages[i]))
		}
		return rows.Err()
	})
	if err != nil {
		return "", err
	}
	for i, m := range s.Messages {
		if unchanged[i] {
			continue
		}
		m = storedMessage(m)
		if strings.TrimSpace(m.Text) == "" {
			if !present[i] {
				continue
			}
			m.Text = ""
			m.Action = nil
		}
		changes = append(changes, m)
	}
	if len(changes) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(changes)
	return string(raw), err
}

func UpsertPolledNativeSession(ctx context.Context, s *HistorySource) error {
	changes, err := nativeChanges(ctx, s)
	if err != nil {
		return err
	}
	return historyWrite(ctx, "index native history", func(q Queryer) error {
		owned, err := nativeOwned(q, s)
		if err != nil {
			return err
		}
		if owned {
			_, err = q.Exec("DELETE FROM history_sessions WHERE session_id=? AND source='native'", s.ID)
			return err
		}
		if err := importParent(q, s, "native"); err != nil || changes == "" {
			return err
		}
		// Bulk statements keep SQLite from flushing the FTS5
		// index at per-message statement savepoints. Publish the source token,
		// messages and action identities atomically, even on replacement.
		if _, err := q.Exec(`DELETE FROM history_messages WHERE session_id=?1 AND item_key IN
 (SELECT value->>'Key' FROM json_each(?2) WHERE value->>'Text'='')`, s.ID, changes); err != nil {
			return err
		}
		if _, err := q.Exec(`INSERT INTO history_messages(session_id,item_key,sort_pos,role,created_at_ms,text)
 SELECT ?1,value->>'Key',value->>'Position',value->>'Role',value->>'Created',value->>'Text'
 FROM json_each(?2) WHERE value->>'Text'<>''
 ON CONFLICT(session_id,item_key) DO UPDATE SET sort_pos=excluded.sort_pos,role=excluded.role,
 created_at_ms=excluded.created_at_ms,text=excluded.text`, s.ID, changes); err != nil {
			return err
		}
		// Native keys are positions. A changed position may be a new call.
		if _, err := q.Exec(`DELETE FROM history_actions WHERE message_id IN (
 SELECT m.id FROM json_each(?2) d CROSS JOIN history_messages m
 WHERE m.session_id=?1 AND m.item_key=d.value->>'Key')`, s.ID, changes); err != nil {
			return err
		}
		_, err = q.Exec(`INSERT INTO history_actions(action_key,session_id,message_id,stable_id,tool_name,status,is_error,exit_code,signal,duration_ms,started_at_ms,command_preview,error_snippet,params_json)
 SELECT lower(hex(randomblob(16))),?1,m.id,d.value->>'$.Action.StableID',d.value->>'$.Action.Name',
 d.value->>'$.Action.Status',(d.value->>'$.Action.Status')='failed',d.value->>'$.Action.Exit',
 coalesce(d.value->>'$.Action.Signal',''),d.value->>'$.Action.Duration',m.created_at_ms,
 d.value->>'$.Action.Preview',d.value->>'$.Action.Snippet',d.value->'$.Action.Params'
 FROM json_each(?2) d CROSS JOIN history_messages m WHERE m.session_id=?1 AND m.item_key=d.value->>'Key'
 AND json_type(d.value,'$.Action')='object'`, s.ID, changes)
		return err
	})
}

// ReconcileNativeSources acts on identities after all readers have
// reported. Missing and ignored IDs come only from the native poll.
func ReconcileNativeSources(ctx context.Context, missing, ignored []string) error {
	if len(missing)+len(ignored) == 0 {
		return nil
	}
	return historyWrite(ctx, "reconcile native history", func(q Queryer) error {
		if len(ignored) > 0 {
			ids, err := json.Marshal(ignored)
			if err != nil {
				return err
			}
			if _, err := q.Exec(`DELETE FROM history_sessions WHERE source='native' AND session_id IN (SELECT value FROM json_each(?))`, string(ids)); err != nil {
				return err
			}
		}
		if len(missing) == 0 {
			return nil
		}
		ids, err := json.Marshal(missing)
		if err != nil {
			return err
		}
		_, err = q.Exec(`UPDATE history_sessions SET archived_at_ms=? WHERE source='native' AND archived_at_ms IS NULL AND session_id IN (SELECT value FROM json_each(?))`, time.Now().UnixMilli(), string(ids))
		return err
	})
}

func legacyTime(s *string) *int64 {
	if s == nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *s)
	if err != nil {
		// The archive writer also used SQLite datetime('now'), in UTC.
		t, err = time.Parse(time.DateTime, *s)
		if err != nil {
			return nil
		}
	}
	ms := t.UnixMilli()
	return &ms
}

// ImportLegacyHistory never opens the legacy store for writing. The archive
// is the durable part, the old files and FTS tables were disposable caches.
func ImportLegacyHistory(ctx context.Context, resolve func(string, string, *string, *string) (core.HarnessKind, string, bool)) error {
	var done bool
	var after string
	if err := WithHistoryReadTx(ctx, func(q Queryer) error {
		return q.QueryRow(`SELECT EXISTS(SELECT 1 FROM history_meta WHERE key='legacy_complete'),coalesce((SELECT value FROM history_meta WHERE key='legacy_after'),'')`).Scan(&done, &after)
	}); err != nil || done {
		return err
	}
	path, err := core.SessionIndexDBPath()
	if err != nil {
		return err
	}
	finish := func() error {
		return historyWrite(ctx, "finish legacy history", func(q Queryer) error {
			_, err := q.Exec("INSERT OR IGNORE INTO history_meta VALUES('legacy_complete','1')")
			return err
		})
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return finish()
	} else if err != nil {
		return err
	}
	old, err := OpenConnectionReadOnly(path)
	if err != nil {
		return err
	}
	defer old.Close()
	rows, err := old.conn.QueryContext(ctx, `SELECT session_id,path,tool,project,title,started,ended,archived_at,transcript,
 (SELECT group_concat(tag,char(10)) FROM tags t WHERE t.session_id=a.session_id)
 FROM archive a WHERE kind='main' AND session_id>? ORDER BY session_id`, after)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var s HistorySource
		var start, end, tags *string
		var archive, raw string
		if err := rows.Scan(&s.ID, &s.Path, &s.Tool, &s.Project, &s.Title, &start, &end, &archive, &raw, &tags); err != nil {
			return err
		}
		original := s.ID
		if s.Tool == "mjolnir" {
			if !core.PathEqual(filepath.Dir(s.Path), core.CurrentDataLayout().SessionsDir()) {
				// A host move kept the original archive paths. The destination
				// still owns the archived session's context after destroy.
				var local bool
				err := WithHistoryReadTx(ctx, func(q Queryer) error {
					return q.QueryRow("SELECT EXISTS(SELECT 1 FROM session_contexts WHERE session_id=?)", s.ID).Scan(&local)
				})
				if err != nil {
					return err
				}
				if !local {
					continue
				}
			}
		} else if kind, native, ok := resolve(s.Tool, s.Path, nil, nil); ok {
			s.Native = native
			s.Harness = kind.ID()
			s.ID = NativeHistoryID(s.Harness, native)
		} else {
			s.ID = NativeHistoryID("legacy", s.ID)
		}
		s.Start, s.End, s.Archived = legacyTime(start), legacyTime(end), legacyTime(&archive)
		if s.Archived == nil {
			slog.Error("skipped legacy session with invalid archive timestamp", "session_id", original)
			continue
		}
		if tags != nil {
			for _, tag := range strings.Split(*tags, "\n") {
				key, v, _ := strings.Cut(tag, ":")
				switch key {
				case "mj-harness":
					s.Harness = v
				case "mj-target":
					s.Target = v
				case "mj-profile":
					s.Profile = v
				}
			}
		}
		s.Messages, err = legacyMessages(raw)
		if err != nil {
			slog.Error("skipped invalid legacy transcript", "session_id", original, "error", err)
			continue
		}
		if err := importLegacyRecord(ctx, &s, original); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return finish()
}

// Decode before writing so a malformed tail cannot leave a partial archive.
func legacyMessages(raw string) ([]HistoryMessage, error) {
	var tuples [][]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &tuples); err != nil {
		return nil, err
	}
	messages := make([]HistoryMessage, 0, len(tuples))
	for i, t := range tuples {
		if len(t) < 2 {
			return nil, errors.New("incomplete legacy message")
		}
		m := HistoryMessage{Key: strconv.Itoa(i), Position: uint64(i + 1)}
		if err := json.Unmarshal(t[0], &m.Role); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(t[1], &m.Text); err != nil {
			return nil, err
		}
		if m.Role != "user" && m.Role != "assistant" {
			m.Role = "tool"
			// RenderSummary wrote "→ kind(title) ⇒ result". Parse only the
			// header, then withhold the whole row, including any error text.
			header, _, _ := strings.Cut(strings.TrimSpace(m.Text), ") ⇒ ")
			name, description, _ := strings.Cut(strings.TrimPrefix(header, "→"), "(")
			if protectedLegacyTitle(name) || protectedLegacyTitle(description) {
				m.Text = "[protected tool]"
			}
		}
		messages = append(messages, m)
	}
	return messages, nil
}

// The archive writer put the original title inside kind(description)
// and collapsed the double spaces in DSH's MCP titles.
func protectedLegacyTitle(title string) bool {
	name, _, _ := strings.Cut(title, "(")
	if core.IsLegacyPrivateTool(strings.TrimSpace(name)) || core.IsProtectedMjolnirMCPToolName(title) {
		return true
	}
	words := strings.Fields(title)
	return len(words) >= 2 && words[0] == "mcp" && core.IsProtectedMjolnirMCPServer(words[1])
}

func importLegacyRecord(ctx context.Context, s *HistorySource, original string) error {
	const batch = 500
	for first := 0; first < len(s.Messages); first += batch {
		end := min(first+batch, len(s.Messages))
		if err := historyWrite(ctx, "import legacy history", func(q Queryer) error {
			if s.Native != "" {
				owned, err := nativeOwned(q, s)
				if err != nil || owned {
					return err
				}
			}
			var source string
			err := q.QueryRow(`SELECT source FROM history_sessions WHERE session_id=?1 UNION ALL SELECT 'owned' FROM sessions WHERE session_id=?1 UNION ALL SELECT 'owned' FROM subagent_accounting WHERE child_session_id=?1`, s.ID).Scan(&source)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if source != "" && source != "legacy_wiki" {
				return nil
			}
			if first == 0 {
				if err := importParent(q, s, "legacy_wiki"); err != nil {
					return err
				}
			}
			for _, m := range s.Messages[first:end] {
				if err := writeHistoryMessage(q, s.ID, m); err != nil {
					return err
				}
			}
			if end == len(s.Messages) {
				_, err := q.Exec("INSERT INTO history_meta VALUES('legacy_after',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", original)
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
