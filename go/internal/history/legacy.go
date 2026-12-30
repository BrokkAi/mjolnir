package history

// Older workers use literal substring matches with byte spans, message
// indices as continuations, and a separate Markdown brief.
import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
)

func (r reader) legacySession(key string) (*nativeparser.Session, error) {
	id, err := r.resolve(key)
	if err != nil {
		return nil, err
	}
	return readSession(r.db, id)
}

func (r reader) legacyBrief(q core.HistoryQueryGetSessionBrief) (object, error) {
	s, err := r.legacySession(q.SessionID)
	if err != nil {
		return nil, err
	}
	budget := int(min(max(q.MaxChars, 1), 64000))
	text := nativeparser.BriefMarkdown(s, budget, true)
	cut := byteOfChar(text, budget)
	return object{"session_id": s.ID, "text": text[:cut], "truncated": cut < len(text)}, nil
}

var literalTerms = regexp.MustCompile(`"(?:[^"]|"")*"?|[^"\s\p{Z}]+`)

func literalSpans(text string, terms []*regexp.Regexp) [][2]int {
	var spans [][2]int
	for _, term := range terms {
		matches := term.FindAllStringIndex(text, -1)
		if len(matches) == 0 {
			return nil
		}
		for _, m := range matches {
			spans = append(spans, [2]int{m[0], m[1]})
		}
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	out := spans[:0]
	for _, span := range spans {
		if n := len(out); n != 0 && span[0] <= out[n-1][1] {
			out[n-1][1] = max(out[n-1][1], span[1])
		} else {
			out = append(out, span)
		}
	}
	return out
}

func (r reader) legacySearch(q core.HistoryQuerySearchSession) (object, error) {
	s, err := r.legacySession(q.SessionID)
	if err != nil {
		return nil, err
	}
	var terms []*regexp.Regexp
	for _, raw := range literalTerms.FindAllString(nativeparser.NFC(q.Query), -1) {
		if rest, quoted := strings.CutPrefix(raw, `"`); quoted {
			raw = strings.ReplaceAll(strings.TrimSuffix(rest, `"`), `""`, `"`)
		}
		if strings.TrimSpace(raw) != "" {
			terms = append(terms, regexp.MustCompile("(?i)"+regexp.QuoteMeta(raw)))
		}
	}
	radius := int(min(q.Context, 5))
	limit := int(min(max(q.Limit, 1), 100))
	budget := int(min(max(q.MaxChars, 1), 64000))
	spans := make([][][2]int, len(s.Messages))
	include := make([]bool, len(s.Messages))
	for i, m := range s.Messages {
		text := nativeparser.Redact(core.SanitizeTerminalText(nativeparser.NFC(strings.TrimSpace(m.Text))))
		s.Messages[i].Text = text
		spans[i] = literalSpans(text, terms)
		if len(spans[i]) > 0 {
			for j := max(0, i-radius); j <= min(i+radius, len(include)-1); j++ {
				include[j] = true
			}
		}
	}
	hits := []object{}
	var next any
	previous, last := -1, -1
	for i, m := range s.Messages {
		if !include[i] {
			continue
		}
		omitted := i - previous - 1
		previous = i
		if uint64(i) < q.Start {
			continue
		}
		anchor := len(spans[i]) > 0
		if budget == 0 || limit == 0 && (anchor || omitted > 0 || i > last+radius) {
			next = i
			break
		}
		if anchor {
			limit--
			last = i
		}
		text, matches, truncated := excerpt(m.Text, spans[i], 2000)
		cut := byteOfChar(text, budget)
		budget -= utf8.RuneCountInString(text[:cut])
		for len(matches) > 0 && matches[len(matches)-1][1] > cut {
			matches = matches[:len(matches)-1]
		}
		hits = append(hits, object{"i": i, "role": m.Role, "ts": m.Ts, "text": text[:cut], "matches": matches, "truncated": truncated || cut < len(text), "omitted_before": omitted})
	}
	return object{"session_id": s.ID, "total_messages": len(s.Messages), "hits": hits, "next_start": next}, nil
}

// Older workers address the original transcript, including messages
// excluded by role. Convert the one absolute boundary to a filtered row
// position before passing the range to the shared page reader.
func (r reader) legacyWindow(id string, q core.HistoryQueryReadSession, filtered int64) (object, int64, int64, error) {
	var title, tool, project string
	var start, end *int64
	var total int64
	err := r.db.QueryRow(`SELECT title,tool,project,started_at_ms,ended_at_ms,
 (SELECT count(*) FROM history_messages WHERE session_id=s.session_id)
 FROM `+sessions+` WHERE s.session_id=?`, id).Scan(&title, &tool, &project, &start, &end, &total)
	if err != nil {
		return nil, 0, 0, err
	}
	result := object{"session_id": id, "title": core.RedactHistorySecrets(title), "tool": tool, "project": core.RedactHistorySecrets(project), "started": stamp(start), "ended": stamp(end), "total_messages": total, "next": nil, "earlier": nil}
	bound := q.Start
	if q.Before != nil {
		bound = *q.Before
	}
	pos := int64(min(bound, uint64(total)))
	if q.Role != nil && pos > 0 {
		var f filter
		f.role(q.Role)
		err = r.db.QueryRow(`SELECT count(*) FROM (SELECT role FROM history_messages WHERE session_id=? ORDER BY sort_pos,item_key LIMIT ?) m WHERE 1`+f.sql, append([]any{id, pos}, f.args...)...).Scan(&pos)
	}
	if q.Before != nil {
		return result, 0, pos, err
	}
	return result, pos, filtered, err
}
