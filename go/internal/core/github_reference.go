// Port of mj-core/src/github_reference.rs.

// GitHub references shared by transcript readers.

package core

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type GithubReference struct {
	Owner  *string
	Repo   *string
	Number uint64
	Text   string
	// Byte offset of `Text` in the parsed string.
	Start int
}

var githubReferencePattern = regexp.MustCompile(`(?i)https://(?:github\.com/|api\.github\.com/repos/)([a-z0-9_-]+)/([a-z0-9_.-]+)/(?:issues|pulls?)/([0-9]+)|(?:([a-z0-9_-]+)/([a-z0-9_.-]+))?#([0-9]+)`)

func GithubReferences(text string) []GithubReference {
	var references []GithubReference
	for _, capture := range githubReferencePattern.FindAllStringSubmatchIndex(text, -1) {
		start, end := capture[0], capture[1]
		boundary := func(c rune) bool {
			return rustIsAlphanumeric(c) || c == '_' || c == '/' || c == '#' || c == '-'
		}
		if before, size := utf8.DecodeLastRuneInString(text[:start]); size > 0 && boundary(before) {
			continue
		}
		if after, size := utf8.DecodeRuneInString(text[end:]); size > 0 && (rustIsAlphanumeric(after) || after == '_') {
			continue
		}
		group := func(index int) *string {
			if capture[2*index] < 0 {
				return nil
			}
			value := text[capture[2*index]:capture[2*index+1]]
			return &value
		}
		owner, repo, number := 4, 5, 6
		if capture[6] >= 0 {
			owner, repo, number = 1, 2, 3
		}
		digits := group(number)
		if digits == nil {
			continue
		}
		parsed, err := strconv.ParseUint(*digits, 10, 64)
		if err != nil {
			continue
		}
		references = append(references, GithubReference{
			Owner:  group(owner),
			Repo:   group(repo),
			Number: parsed,
			Text:   text[start:end],
			Start:  start,
		})
	}
	return references
}

// ParseGithubSubscribeTarget parses one GitHub issue or pull request reference
// accepted by `gh_subscribe`: a bare positive number, `#number`,
// `owner/repo#number`, or an `https://github.com/...` /
// `https://api.github.com/repos/...` URL with an optional non-whitespace
// path, query, or fragment suffix.
func ParseGithubSubscribeTarget(target string) (GithubReference, bool) {
	target = strings.TrimSpace(target)
	normalized := target
	if target != "" && !strings.ContainsFunc(target, func(r rune) bool { return r < '0' || r > '9' }) {
		normalized = "#" + target
	}
	references := GithubReferences(normalized)
	if len(references) != 1 || references[0].Start != 0 || references[0].Number == 0 {
		return GithubReference{}, false
	}
	suffix := normalized[len(references[0].Text):]
	if suffix != "" &&
		(!strings.HasPrefix(ASCIILowercase(references[0].Text), "https://") ||
			(suffix[0] != '/' && suffix[0] != '?' && suffix[0] != '#') ||
			strings.ContainsFunc(suffix, unicode.IsSpace)) {
		return GithubReference{}, false
	}
	return references[0], true
}

// GithubURLAnchor is the comment or review a GitHub URL's fragment names.
//
//sumtype:decl
type GithubURLAnchor interface{ isGithubURLAnchor() }

type GithubURLAnchorIssueComment struct{ ID int64 }
type GithubURLAnchorPullRequestReview struct{ ID int64 }
type GithubURLAnchorReviewComment struct{ ID int64 }

func (GithubURLAnchorIssueComment) isGithubURLAnchor()      {}
func (GithubURLAnchorPullRequestReview) isGithubURLAnchor() {}
func (GithubURLAnchorReviewComment) isGithubURLAnchor()     {}

// GithubURLAnchorReference is one `https://` reference of text and the
// anchor its fragment names, nil when it names none.
type GithubURLAnchorReference struct {
	Reference GithubReference
	Anchor    GithubURLAnchor
}

// githubURLAnchorPattern is Rust's
// `(?i)^#(issuecomment-|pullrequestreview-|discussion_r)([0-9]+)(?:\b|$)`
// without the boundary, which GithubURLAnchors checks with Unicode word
// characters as Rust's regex does (RE2's \b is ASCII only).
var githubURLAnchorPattern = regexp.MustCompile(`(?i)^#(issuecomment-|pullrequestreview-|discussion_r)([0-9]+)`)

// GithubURLAnchors is each `https://` GitHub reference of text with the
// comment or review its fragment names.
func GithubURLAnchors(text string) []GithubURLAnchorReference {
	var anchors []GithubURLAnchorReference
	for _, reference := range GithubReferences(text) {
		if !strings.HasPrefix(ASCIILowercase(reference.Text), "https://") {
			continue
		}
		suffix := text[reference.Start+len(reference.Text):]
		var anchor GithubURLAnchor
		if capture := githubURLAnchorPattern.FindStringSubmatch(suffix); capture != nil {
			next, size := utf8.DecodeRuneInString(suffix[len(capture[0]):])
			boundary := size == 0 || !rustIsWordCharacter(next)
			if id, err := strconv.ParseInt(capture[2], 10, 64); boundary && err == nil {
				switch ASCIILowercase(capture[1]) {
				case "issuecomment-":
					anchor = GithubURLAnchorIssueComment{ID: id}
				case "pullrequestreview-":
					anchor = GithubURLAnchorPullRequestReview{ID: id}
				case "discussion_r":
					anchor = GithubURLAnchorReviewComment{ID: id}
				}
			}
		}
		anchors = append(anchors, GithubURLAnchorReference{Reference: reference, Anchor: anchor})
	}
	return anchors
}

// rustIsWordCharacter is a word character of Rust's Unicode regex \b:
// Alphabetic, a mark, a decimal digit, connector punctuation or a join
// control.
func rustIsWordCharacter(c rune) bool {
	return unicode.In(c, unicode.L, unicode.Nl, unicode.Other_Alphabetic, unicode.M, unicode.Nd, unicode.Pc, unicode.Join_Control)
}

// rustIsAlphanumeric is Rust's `char::is_alphanumeric`: the Unicode
// Alphabetic or Numeric property.
func rustIsAlphanumeric(c rune) bool {
	return unicode.In(c, unicode.L, unicode.Nl, unicode.Other_Alphabetic, unicode.Nd, unicode.No)
}

// FormatGithubItemTitle formats a GitHub issue or pull request as "#42 (title)"
// with an optional repository prefix. A zero number returns an empty string.
// Only the first line is shown, without terminal controls, limited to
// maxTitleRunes (default 80). Empty titles omit the parentheses.
func FormatGithubItemTitle(repo *string, number uint64, title string, maxTitleRunes int) string {
	if number == 0 {
		return ""
	}
	prefix := ""
	if repo != nil {
		prefix = strings.TrimSpace(SanitizeTerminalLine(*repo))
	}
	ref := fmt.Sprintf("%s#%d", prefix, number)
	if maxTitleRunes <= 0 {
		maxTitleRunes = 80
	}
	line := truncatedFirstLine(strings.ReplaceAll(SanitizeTerminalText(title), "\t", " "), maxTitleRunes)
	if line == "" {
		return ref
	}
	return ref + " (" + line + ")"
}
