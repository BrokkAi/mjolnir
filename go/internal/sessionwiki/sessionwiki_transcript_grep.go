// Port of mj-sessionwiki/src/sessionwiki/transcript_grep.rs.
//
// Serves Mjolnir preview passages and history tools; this is not part of
// upstream SessionWiki.

package sessionwiki

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
)

// grepOpts is how much of a session a transcript search returns.
type grepOpts struct {
	// contextMessages is the messages of context kept on each side of a
	// matching message.
	contextMessages int
	// chars is the characters kept per message, windowed around its first
	// match with a quarter of the budget as lead-in. Zero keeps the whole
	// message.
	chars int
	// maxMatches stops after this many matching messages; nil returns all of
	// them.
	maxMatches *int
	// anchorRoles is the roles whose messages may anchor a hit. Other roles
	// may still appear as context around a hit.
	anchorRoles []brokksessionwiki.Role
}

// defaultGrepOpts is Rust's GrepOpts::default.
func defaultGrepOpts() grepOpts {
	return grepOpts{
		anchorRoles: []brokksessionwiki.Role{
			brokksessionwiki.RoleUser, brokksessionwiki.RoleAssistant, brokksessionwiki.RoleTool,
		},
	}
}

// grepHit is one message returned by a transcript search.
type grepHit struct {
	i    int
	role brokksessionwiki.Role
	ts   *time.Time
	// text is the redacted, NFC-normalized, trimmed, and optionally windowed
	// message text.
	text string
	// matches are byte ranges of matches in text; empty for context
	// messages.
	matches   [][2]int
	truncated bool
	// omittedBefore is the number of messages skipped before this passage
	// group.
	omittedBefore int
}

type grepResult struct {
	hits         []grepHit
	omittedAfter int
}

// grepSession is the matching messages of session and their surrounding
// context.
func grepSession(session *brokksessionwiki.Session, pattern string, opts *grepOpts) grepResult {
	terms := queryTerms(pattern)
	needles := make([]string, len(terms))
	for i, term := range terms {
		needles[i] = strToLowercase(term)
	}
	if len(needles) == 0 || len(session.Messages) == 0 {
		return grepResult{}
	}
	texts := make([]string, len(session.Messages))
	for i := range session.Messages {
		texts[i] = brokksessionwiki.Redact(brokksessionwiki.NFC(strings.TrimSpace(session.Messages[i].Text)))
	}
	found := make([][][2]int, len(texts))
	for i, text := range texts {
		if slices.Contains(opts.anchorRoles, session.Messages[i].Role) {
			found[i] = matchesIn(text, needles)
		}
	}

	last := len(texts) - 1
	limit := math.MaxInt
	if opts.maxMatches != nil {
		limit = *opts.maxMatches
	}
	var groups [][2]int
	taken := 0
	for index := 0; index < len(texts) && taken < limit; index++ {
		if len(found[index]) == 0 {
			continue
		}
		taken++
		start := max(index-opts.contextMessages, 0)
		end := min(index+opts.contextMessages, last)
		if n := len(groups); n > 0 && start <= groups[n-1][1]+1 {
			groups[n-1][1] = max(groups[n-1][1], end)
		} else {
			groups = append(groups, [2]int{start, end})
		}
	}
	if len(groups) == 0 {
		return grepResult{}
	}

	var hits []grepHit
	previousEnd := last
	for groupIndex, group := range groups {
		start, end := group[0], group[1]
		omitted := start
		if groupIndex > 0 {
			omitted = start - previousEnd - 1
		}
		for index := start; index <= end; index++ {
			text, matches, truncated := excerpt(texts[index], found[index], opts.chars)
			hit := grepHit{
				i:         index,
				role:      session.Messages[index].Role,
				ts:        session.Messages[index].Ts,
				text:      text,
				matches:   matches,
				truncated: truncated,
			}
			if index == start {
				hit.omittedBefore = omitted
			}
			hits = append(hits, hit)
		}
		previousEnd = end
	}
	return grepResult{hits: hits, omittedAfter: last - previousEnd}
}

// matchesIn is the ranges of every term, only when all terms occur in this
// message.
func matchesIn(text string, needles []string) [][2]int {
	var lowered strings.Builder
	lowered.Grow(len(text))
	origin := make([]int, 0, len(text)+1)
	for index, character := range text {
		before := lowered.Len()
		lowered.WriteString(charToLowercase(character))
		for range lowered.Len() - before {
			origin = append(origin, index)
		}
	}
	origin = append(origin, len(text))
	loweredText := lowered.String()

	var hits [][2]int
	for _, needle := range needles {
		from := 0
		before := len(hits)
		for {
			offset := strings.Index(loweredText[from:], needle)
			if offset < 0 {
				break
			}
			start := from + offset
			from = start + len(needle)
			begin := origin[start]
			end := origin[from]
			if end <= begin {
				_, width := utf8.DecodeRuneInString(text[begin:])
				end = begin + width
			}
			hits = append(hits, [2]int{begin, end})
		}
		if len(hits) == before {
			return [][2]int{}
		}
	}
	slices.SortFunc(hits, func(left, right [2]int) int {
		return cmp.Or(cmp.Compare(left[0], right[0]), cmp.Compare(left[1], right[1]))
	})
	merged := [][2]int{}
	for _, hit := range hits {
		if n := len(merged); n > 0 && hit[0] <= merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], hit[1])
		} else {
			merged = append(merged, hit)
		}
	}
	return merged
}

// charToLowercase is Rust's char::to_lowercase: the full lowercase mapping
// of one character, where U+0130 becomes two characters, and no context (a
// capital sigma is always the medial one).
func charToLowercase(character rune) string {
	if character == 'İ' {
		return "i̇"
	}
	return string(unicode.ToLower(character))
}

// excerpt caps one message around its first match and rebases the match
// ranges.
func excerpt(text string, hits [][2]int, chars int) (string, [][2]int, bool) {
	total := utf8.RuneCountInString(text)
	if chars == 0 || total <= chars {
		return text, append([][2]int{}, hits...), false
	}
	first := 0
	if len(hits) > 0 {
		first = utf8.RuneCountInString(text[:hits[0][0]])
	}
	windowStart := min(max(first-chars/4, 0), total-chars)
	begin := byteOfChar(text, windowStart)
	end := byteOfChar(text, windowStart+chars)
	kept := [][2]int{}
	for _, hit := range hits {
		start := max(hit[0], begin)
		stop := min(hit[1], end)
		if start < stop {
			kept = append(kept, [2]int{start - begin, stop - begin})
		}
	}
	return text[begin:end], kept, true
}

// byteOfChar is the byte offset of character charIndex in text, or its
// length past the end.
func byteOfChar(text string, charIndex int) int {
	index := 0
	for offset := range text {
		if index == charIndex {
			return offset
		}
		index++
	}
	return len(text)
}
