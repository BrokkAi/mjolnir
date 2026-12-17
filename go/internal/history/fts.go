// Port of mj-sessionwiki/src/sessionwiki/search_query.rs.
//
// Query syntax shared by live transcript search and its previews.

package history

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// parsedQuery is a search of the retained messages: every group must match,
// and a group matches when any of its atoms does.
type parsedQuery struct {
	groups       [][]queryAtom
	ignoredTerms []string
}

// queryAtom is a phrase (Rust QueryAtom::Phrase) or a term, matched as a
// prefix when it ended with `*` (QueryAtom::Term).
type queryAtom struct {
	phrase bool
	raw    string
	prefix bool
}

// searchIsAlphanumeric is Rust's char::is_alphanumeric.
func searchIsAlphanumeric(c rune) bool {
	return unicode.In(c, unicode.L, unicode.Nl, unicode.Other_Alphabetic, unicode.Nd, unicode.No)
}

func searchHasAlphanumeric(text string) bool {
	return strings.ContainsFunc(text, searchIsAlphanumeric)
}

// parseQuery is Rust's `parse_query`.
func parseQuery(raw string) parsedQuery {
	type token struct {
		text   string
		quoted bool
	}
	chars := []rune(norm.NFC.String(raw))
	isSpace := func(c rune) bool { return unicode.Is(unicode.White_Space, c) }
	var tokens []token
	for at := 0; at < len(chars); {
		c := chars[at]
		at++
		if isSpace(c) {
			continue
		}
		if c == '|' {
			tokens = append(tokens, token{"|", false})
			continue
		}
		quoted := c == '"'
		var text strings.Builder
		if quoted {
			for at < len(chars) {
				c := chars[at]
				at++
				if c == '"' {
					if at < len(chars) && chars[at] == '"' {
						at++
						text.WriteRune('"')
					} else {
						break
					}
				} else {
					text.WriteRune(c)
				}
			}
		} else {
			text.WriteRune(c)
			for at < len(chars) && !isSpace(chars[at]) && chars[at] != '|' && chars[at] != '"' {
				text.WriteRune(chars[at])
				at++
			}
		}
		tokens = append(tokens, token{text.String(), quoted})
	}
	parsed := parsedQuery{groups: [][]queryAtom{}, ignoredTerms: []string{}}
	alternative := false
	for i, tok := range tokens {
		var next *token
		if i+1 < len(tokens) {
			next = &tokens[i+1]
		}
		if !tok.quoted && (tok.text == "OR" || tok.text == "|") && len(parsed.groups) > 0 &&
			next != nil && searchHasAlphanumeric(next.text) && (next.quoted || (next.text != "OR" && next.text != "|")) {
			alternative = true
			continue
		}
		if !tok.quoted && tok.text == "OR" && len(parsed.groups) > 0 && next != nil && !searchHasAlphanumeric(next.text) {
			continue
		}
		if !searchHasAlphanumeric(tok.text) {
			parsed.ignoredTerms = append(parsed.ignoredTerms, tok.text)
			continue
		}
		var atom queryAtom
		if tok.quoted {
			atom = queryAtom{phrase: true, raw: tok.text}
		} else {
			atom = queryAtom{raw: strings.TrimRight(tok.text, "*"), prefix: strings.HasSuffix(tok.text, "*")}
		}
		if alternative {
			last := len(parsed.groups) - 1
			parsed.groups[last] = append(parsed.groups[last], atom)
		} else {
			parsed.groups = append(parsed.groups, []queryAtom{atom})
		}
		alternative = false
	}
	return parsed
}

// textMatch finds and marks the messages a parsed query asks for. PostgreSQL
// selects them by their indexed words; the marks are found here, with the
// same words (store.HistoryWords).
type textMatch struct {
	groups [][]wordPhrase
}

// wordPhrase is consecutive words, the last of which may be a prefix.
type wordPhrase struct {
	words  []string
	prefix bool
}

// compileMatch turns parsed groups into words. An atom without any is
// ignored; ok is false when nothing is left to search for.
func compileMatch(groups [][]queryAtom) (match textMatch, ok bool) {
	for _, group := range groups {
		var phrases []wordPhrase
		for _, atom := range group {
			phrase := wordPhrase{prefix: !atom.phrase && atom.prefix}
			for _, word := range store.HistoryWords(atom.raw) {
				phrase.words = append(phrase.words, word.Text)
			}
			if len(phrase.words) > 0 {
				phrases = append(phrases, phrase)
			}
		}
		if len(phrases) > 0 {
			match.groups = append(match.groups, phrases)
		}
	}
	return match, len(match.groups) > 0
}

// tsquery is the phrase as a tsquery literal. Words hold letters and numbers
// only, so nothing needs escaping.
func (p wordPhrase) tsquery() string {
	q := "'" + strings.Join(p.words, "'<->'") + "'"
	if p.prefix {
		q += ":*"
	}
	return q
}

// windows splits a phrase that one index row need not hold into overlapping
// phrases that it must.
func (p wordPhrase) windows() []wordPhrase {
	const size = store.MaxHistoryPhraseWords
	var out []wordPhrase
	for start := 0; ; start += size / 2 {
		if start+size >= len(p.words) {
			return append(out, wordPhrase{p.words[start:], p.prefix})
		}
		out = append(out, wordPhrase{words: p.words[start : start+size]})
	}
}

// where is a condition on message ID column id. Words of one message can be
// in several index rows, so each group is looked up on its own.
func (m textMatch) where(id string) (string, []any) {
	var args []any
	has := func(query string) string {
		args = append(args, query)
		return id + " IN (SELECT message_id FROM history_message_words WHERE words @@ ?::tsquery)"
	}
	groups := make([]string, len(m.groups))
	for i, group := range m.groups {
		var short, any []string
		for _, phrase := range group {
			windows := phrase.windows()
			if len(windows) == 1 {
				short = append(short, phrase.tsquery())
				continue
			}
			all := make([]string, len(windows))
			for j, window := range windows {
				all[j] = has(window.tsquery())
			}
			any = append(any, "("+strings.Join(all, " AND ")+")")
		}
		if len(short) > 0 {
			any = append(any, has(strings.Join(short, "|")))
		}
		groups[i] = "(" + strings.Join(any, " OR ") + ")"
	}
	return strings.Join(groups, " AND "), args
}

// anyWord and all are the whole query as tsquery literals: the index rows
// that hold part of a match, and what ranks them.
func (m textMatch) anyWord() string { return m.tsquery("|") }
func (m textMatch) all() string     { return m.tsquery("&") }
func (m textMatch) tsquery(join string) string {
	groups := make([]string, len(m.groups))
	for i, group := range m.groups {
		phrases := make([]string, len(group))
		for j, phrase := range group {
			phrases[j] = "(" + phrase.tsquery() + ")"
		}
		groups[i] = "(" + strings.Join(phrases, "|") + ")"
	}
	return strings.Join(groups, join)
}

// wordHit is one place where a phrase of the query occurs: words [at, end).
type wordHit struct{ phrase, at, end int }

func (m textMatch) hits(words []store.HistoryWord) []wordHit {
	var hits []wordHit
	id := 0
	for _, group := range m.groups {
		for _, phrase := range group {
			for at := 0; at+len(phrase.words) <= len(words); at++ {
				if phrase.matchesAt(words[at:]) {
					hits = append(hits, wordHit{id, at, at + len(phrase.words)})
				}
			}
			id++
		}
	}
	slices.SortStableFunc(hits, func(a, b wordHit) int { return cmp.Compare(a.at, b.at) })
	return hits
}

func (p wordPhrase) matchesAt(words []store.HistoryWord) bool {
	last := len(p.words) - 1
	for i, word := range p.words {
		if p.prefix && i == last {
			return strings.HasPrefix(words[i].Text, word)
		}
		if words[i].Text != word {
			return false
		}
	}
	return true
}

// spans are the byte ranges of text that the query matches. Overlapping ones
// are merged.
func (m textMatch) spans(text string) [][2]int {
	words := store.HistoryWords(text)
	var spans [][2]int
	end := 0
	for _, hit := range m.hits(words) {
		if len(spans) > 0 && hit.at < end {
			if hit.end > end {
				end = hit.end
				spans[len(spans)-1][1] = words[end-1].End
			}
			continue
		}
		end = hit.end
		spans = append(spans, [2]int{words[hit.at].Start, words[end-1].End})
	}
	return spans
}

// marked is text with open and shut around every match.
func (m textMatch) marked(text, open, shut string) string {
	var out strings.Builder
	at := 0
	for _, span := range m.spans(text) {
		out.WriteString(text[at:span[0]] + open + text[span[0]:span[1]] + shut)
		at = span[1]
	}
	out.WriteString(text[at:])
	return out.String()
}

const snippetWords = 20

// snippet is the stretch of snippetWords words that shows the most of the
// query, preferring one that starts a sentence. The choice is that of
// SQLite's snippet(), which wrote these before.
func (m textMatch) snippet(text string) string {
	words := store.HistoryWords(text)
	if len(words) <= snippetWords {
		return text
	}
	hits := m.hits(words)
	// score is how much of the query the stretch from word at shows, and the
	// start that centres those matches.
	score := func(at int) (points, centred int) {
		seen := map[int]bool{}
		first, last := -1, 0
		for _, hit := range hits {
			if hit.at < at || hit.at >= at+snippetWords {
				continue
			}
			if seen[hit.phrase] {
				points++
			} else {
				points += 1000
			}
			seen[hit.phrase] = true
			if first < 0 {
				first = hit.at
			}
			last = hit.end
		}
		return points, max(0, min(first-(snippetWords-(last-first))/2, len(words)-snippetWords))
	}
	sentences := sentenceStarts(text, words)
	best, start := 0, 0
	for _, hit := range hits {
		if points, centred := score(hit.at); points > best {
			best, start = points, centred
		}
		i, _ := slices.BinarySearch(sentences, hit.at+1)
		sentence := sentences[i-1]
		if sentence == hit.at {
			continue
		}
		points, _ := score(sentence)
		points += 100
		if sentence == 0 {
			points += 20
		}
		if points > best {
			best, start = points, sentence
		}
	}
	end := start + snippetWords
	out := text[words[start].Start:]
	if start == 0 {
		out = text
	}
	if end < len(words) {
		out = out[:len(out)-(len(text)-words[end-1].End)] + "…"
	}
	if start > 0 {
		out = "…" + out
	}
	return out
}

// sentenceStarts are the words after a full stop or a colon and white space,
// and the first word.
func sentenceStarts(text string, words []store.HistoryWord) []int {
	starts := []int{0}
	for i, word := range words[1:] {
		before := strings.TrimRight(text[:word.Start], " \t\r\n")
		if len(before) < word.Start && (strings.HasSuffix(before, ".") || strings.HasSuffix(before, ":")) {
			starts = append(starts, i+1)
		}
	}
	return starts
}
