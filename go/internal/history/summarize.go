package history

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

type metrics struct{ count, failed, measured, sum, max int64 }

func (m *metrics) add(bad bool, duration *int64) {
	m.count++
	if bad {
		m.failed++
	}
	if duration != nil && *duration >= 0 {
		m.measured++
		m.sum += *duration
		m.max = max(m.max, *duration)
	}
}
func (m metrics) object(label string) object {
	out := object{label: m.count, "failed": m.failed, "measured": m.measured, "total_duration_ms": nil, "max_duration_ms": nil}
	if m.measured > 0 {
		out["total_duration_ms"], out["max_duration_ms"] = m.sum, m.max
	}
	return out
}

type groupKey struct {
	kind, key, signal, snippet string
	exit                       int64
	hasExit                    bool
}

func (a actionRow) group(by string, commands map[string]string) groupKey {
	switch by {
	case "session":
		return groupKey{kind: by, key: a.session}
	case "command":
		// Previews also contain file paths and search patterns.
		switch strings.ToLower(a.name) {
		case "bash", "sh", "shell", "command", "run_command", "exec_command", "shell_command", "exec", "terminal", "execute":
			if a.preview == "" {
				break
			}
			key, seen := commands[a.preview]
			if !seen {
				key, _ = transcript.CommandPatternKey(a.preview)
				commands[a.preview] = key
			}
			if key != "" {
				return groupKey{kind: by, key: key}
			}
		}
	case "error":
		snippet := []rune(strings.TrimSpace(a.snippet))
		k := groupKey{kind: by, key: a.name, signal: a.signal, snippet: string(snippet[:min(len(snippet), 160)])}
		if a.exit != nil {
			k.hasExit = true
			k.exit = *a.exit
		}
		return k
	}
	return groupKey{kind: "tool", key: a.name}
}
func (k groupKey) display() string {
	if k.kind != "error" {
		return k.key
	}
	exit := "null"
	if k.hasExit {
		exit = fmt.Sprint(k.exit)
	}
	return fmt.Sprintf("%q exit=%s signal=%q %q", k.key, exit, k.signal, k.snippet)
}

type actionGroup struct {
	metrics
	id           groupKey
	label        string
	picks, extra []sampleKey
}
type sampleKey struct {
	key, preview string
	rank         int64
}

// Rows arrive newest first. Keep stable ties and a second queue for
// repeats so count-based samples show distinct commands before duplicates.
func (g *actionGroup) sample(a actionRow, order string, n int) {
	if n == 0 {
		return
	}
	s := sampleKey{key: a.Key}
	switch order {
	case "failed":
		if a.bad {
			s.rank = 1
		}
	case "duration":
		s.rank = -1
		if a.Duration != nil {
			s.rank = *a.Duration
		}
	default:
		if len(g.picks) == n {
			return
		}
		s.preview = a.preview
		if strings.TrimSpace(a.preview) == "" || slices.ContainsFunc(g.picks, func(p sampleKey) bool { return p.preview == a.preview }) {
			if len(g.extra) < n {
				g.extra = append(g.extra, s)
			}
			return
		}
	}
	i := 0
	for i < len(g.picks) && g.picks[i].rank >= s.rank {
		i++
	}
	if i < n {
		g.picks = slices.Insert(g.picks, i, s)
		g.picks = g.picks[:min(n, len(g.picks))]
	}
}

func (r reader) summarizeActions(q core.HistoryQuerySummarizeActions) (object, error) {
	by, order := "tool", "count"
	if q.GroupBy != nil {
		by = *q.GroupBy
	}
	if q.SortBy != nil {
		order = *q.SortBy
	}
	result := object{"group_by": by, "sort_by": order}
	f, err := r.actionScope(core.HistoryQueryListActions{SessionIDs: q.SessionIDs, Project: q.Project, Since: q.Since, Until: q.Until, IncludeSelf: q.IncludeSelf, Tool: q.Tool, Text: q.Text, FailedOnly: q.FailedOnly || by == "error", ExitCode: q.ExitCode, MinDurationMs: q.MinDurationMs}, result)
	if err != nil {
		return nil, err
	}
	fields := "a.action_key,a.session_id,a.tool_name,a.is_error,a.duration_ms"
	if by == "command" || q.Samples > 0 && order == "count" {
		fields += ",a.command_preview"
	} else {
		fields += ",''"
	}
	if by == "error" {
		fields += ",a.exit_code,a.signal,a.error_snippet"
	} else {
		fields += ",NULL,'',''"
	}
	sql := "SELECT " + fields + actionTables + f.sql
	if q.Samples > 0 {
		sql += " ORDER BY a.started_at_ms DESC,a.action_key DESC"
	}
	rows, err := r.db.Query(sql, f.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var total metrics
	commands := map[string]string{}
	groups := map[groupKey]*actionGroup{}
	var winners []*actionGroup
	for rows.Next() {
		var a actionRow
		if err := rows.Scan(&a.Key, &a.session, &a.name, &a.bad, &a.Duration, &a.preview, &a.exit, &a.signal, &a.snippet); err != nil {
			return nil, err
		}
		k := a.group(by, commands)
		g := groups[k]
		if g == nil {
			g = &actionGroup{id: k, label: k.display()}
			groups[k] = g
			winners = append(winners, g)
		}
		total.add(a.bad, a.Duration)
		g.add(a.bad, a.Duration)
		g.sample(a, order, int(q.Samples))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	score := func(g *actionGroup) int64 {
		switch order {
		case "failed":
			return g.failed
		case "duration":
			if g.measured == 0 {
				return -1
			}
			return g.sum
		}
		return g.count
	}
	slices.SortFunc(winners, func(a, b *actionGroup) int {
		return cmp.Or(cmp.Compare(score(b), score(a)), cmp.Compare(a.label, b.label), cmp.Compare(a.id.kind, b.id.kind))
	})
	for k, v := range total.object("total") {
		result[k] = v
	}
	result["total_groups"] = len(groups)
	out := []object{}
	for _, g := range winners[:min(len(winners), int(q.Limit))] {
		item := g.object("count")
		item["key"] = g.label
		switch by {
		case "command":
			item["kind"] = g.id.kind
		case "session":
			h, err := r.header(g.id.key)
			if err != nil {
				return nil, err
			}
			for _, k := range []string{"title", "project", "harness"} {
				item[k] = h[k]
			}
		case "error":
			item["tool_name"], item["exit_code"], item["signal"], item["error_snippet"] = g.id.key, nil, g.id.signal, g.id.snippet
			if g.id.hasExit {
				item["exit_code"] = g.id.exit
			}
		}
		if q.Samples > 0 {
			picks := append(g.picks, g.extra...)
			samples := []object{}
			for _, p := range picks[:min(len(picks), int(q.Samples))] {
				var a actionRow
				var retained, warm bool
				if err := r.db.QueryRow("SELECT "+actionFields+",a.params_json IS NOT NULL,s.archived_at_ms IS NULL AND s.source='mjolnir'"+actionTables+" AND a.action_key=?", p.key).Scan(append(a.fields(), &retained, &warm)...); err != nil {
					return nil, err
				}
				sample, err := r.actionObject(a)
				if err != nil {
					return nil, err
				}
				availability(sample, retained, warm)
				if by == "error" {
					delete(sample, "error_snippet")
				}
				samples = append(samples, sample)
			}
			item["samples"] = samples
		}
		out = append(out, item)
	}
	result["groups"] = out
	if responseSize(result, r.relay) > core.MaxResponseBytes {
		return nil, core.RefusalUnusable("summary exceeds response budget, reduce limit or samples")
	}
	return result, nil
}
