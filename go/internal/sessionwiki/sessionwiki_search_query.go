// Port of mj-sessionwiki/src/sessionwiki/search_query.rs.
//
// Query syntax shared by live transcript search and its previews.

package sessionwiki

import (
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
)

// queryTerms is Rust's `terms`: SessionWiki's query syntax. Whitespace
// separates required terms, double quotes group a phrase, and doubled quotes
// escape a literal quote. An unfinished phrase consumes the remainder, so
// search works while typing. SessionWiki's parser is private; index
// integration tests protect agreement.
func queryTerms(query string) []string {
	chars := []rune(brokksessionwiki.NFC(query))
	terms := []string{}
	var current strings.Builder
	quoted := false
	for at := 0; at < len(chars); {
		character := chars[at]
		at++
		if character == '"' {
			if quoted && at < len(chars) && chars[at] == '"' {
				at++
				current.WriteRune('"')
			} else {
				pushTerm(&terms, &current)
				quoted = !quoted
			}
		} else if !quoted && unicode.Is(unicode.White_Space, character) {
			pushTerm(&terms, &current)
		} else {
			current.WriteRune(character)
		}
	}
	pushTerm(&terms, &current)
	return terms
}

// pushTerm ends the current term, keeping it only when it is not blank.
func pushTerm(terms *[]string, current *strings.Builder) {
	if strings.TrimSpace(current.String()) != "" {
		*terms = append(*terms, current.String())
	}
	current.Reset()
}

// parsedQuery is a search as SQLite FTS5 runs it: every group must match,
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
	chars := []rune(brokksessionwiki.NFC(raw))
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

// compileGroupFTSMatch is Rust's `compile_group_fts_match`: one group as an
// FTS5 OR of quoted strings, false when the group is empty.
func compileGroupFTSMatch(group []queryAtom) (string, bool) {
	parts := make([]string, 0, len(group))
	for _, atom := range group {
		suffix := ""
		if !atom.phrase && atom.prefix {
			suffix = "*"
		}
		parts = append(parts, `"`+strings.ReplaceAll(atom.raw, `"`, `""`)+`"`+suffix)
	}
	if len(parts) == 0 {
		return "", false
	}
	return "(" + strings.Join(parts, " OR ") + ")", true
}

// compileFTSMatch is Rust's `compile_fts_match`: every group, joined by
// AND, false when there is none.
func compileFTSMatch(groups [][]queryAtom) (string, bool) {
	var parts []string
	for _, group := range groups {
		if part, ok := compileGroupFTSMatch(group); ok {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, " AND "), true
}
