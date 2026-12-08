// Port of mj-github-watch/src/query.rs.
//
// GitHub search queries matched locally against issue and pull request state.
//
// The parser accepts the subset of GitHub's issue search syntax that can be
// decided from one item's own state (kind, open or closed, author, labels,
// assignees, title and body). Everything else is refused by name so that no
// term is ever dropped silently. Nothing here touches the network or the
// database.

package githubwatch

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const supportedTerms = "repo:owner/name, is:issue, is:pr, is:open, is:closed, type:issue, " +
	"type:pr, state:open, state:closed, author:, assignee:, label:, no:label, no:assignee, " +
	"in:title, in:body, sort: (ignored), and plain words or \"quoted phrases\" " +
	"(-author:, -assignee: and -label: may be negated)"

// GithubItemState is one item's state as seen by a query.
type GithubItemState struct {
	Kind      core.GithubItemKind
	Open      bool
	Author    string
	Labels    []string
	Assignees []string
	Title     string
	Body      string
}

// GithubQuery is a parsed query. The stored form is Normalized, which parses
// back to an equal query.
type GithubQuery struct {
	owner      string
	repo       string
	kind       *core.GithubItemKind
	open       *bool
	author     *string
	notAuthors []string
	// labels: every entry must be satisfied; an entry is satisfied by any of
	// its labels.
	labels      [][]string
	notLabels   []string
	noLabel     bool
	assignee    *string
	notAssignee []string
	noAssignee  bool
	inTitle     bool
	inBody      bool
	// text: each term is the words of one bare word or quoted phrase, as
	// written.
	text        [][]string
	sortIgnored []string
}

type queryBuilder struct {
	repo        *[2]string
	kind        *core.GithubItemKind
	open        *bool
	author      *string
	notAuthors  []string
	labels      [][]string
	notLabels   []string
	noLabel     bool
	assignee    *string
	notAssignee []string
	noAssignee  bool
	inTitle     bool
	inBody      bool
	inSeen      bool
	text        [][]string
	sortIgnored []string
}

// DefaultRepo is a repository a query without a repo: term falls back to.
type DefaultRepo struct {
	Owner string
	Repo  string
}

// ParseGithubQuery parses search text or a GitHub search URL. defaultRepo
// names the repository to use when the query has no `repo:` term and the URL
// has none.
func ParseGithubQuery(input string, defaultRepo *DefaultRepo) (GithubQuery, error) {
	input = strings.TrimFunc(input, unicode.IsSpace)
	if input == "" {
		return GithubQuery{}, errors.New("the GitHub query is empty")
	}
	var builder queryBuilder
	var impliedKind *core.GithubItemKind
	var urlRepo *[2]string
	text := input
	if strings.HasPrefix(input, "http://") || strings.HasPrefix(input, "https://") {
		searchText, repo, kind, err := readSearchURL(input)
		if err != nil {
			return GithubQuery{}, err
		}
		text, urlRepo, impliedKind = searchText, repo, kind
	}
	tokens, err := tokenize(text)
	if err != nil {
		return GithubQuery{}, err
	}
	for _, token := range tokens {
		if err := builder.term(token); err != nil {
			return GithubQuery{}, err
		}
	}
	if urlRepo != nil {
		if builder.repo != nil && !(asciiEqualFold(builder.repo[0], urlRepo[0]) && asciiEqualFold(builder.repo[1], urlRepo[1])) {
			return GithubQuery{}, fmt.Errorf("the URL searches %s/%s but the query says repo:%s/%s; use one repository",
				urlRepo[0], urlRepo[1], builder.repo[0], builder.repo[1])
		}
		builder.repo = urlRepo
	}
	if builder.kind == nil {
		builder.kind = impliedKind
	}
	if builder.repo == nil {
		if defaultRepo == nil {
			return GithubQuery{}, errors.New("add repo:owner/name; this session does not have exactly one GitHub repository")
		}
		builder.repo = &[2]string{defaultRepo.Owner, defaultRepo.Repo}
	}
	return builder.finish(), nil
}

// readSearchURL is the search text, the repository the URL path names, and
// the kind it implies.
//
// Go: the url crate's parser is not available, so this reads the parts of
// the WHATWG URL a github.com search URL has: the host, the path segments
// with dot segments resolved and non-ASCII and unsafe bytes percent-encoded,
// and the form-encoded query. A host or port the url crate rejects is
// reported with its error text for the common cases (empty host, invalid
// port number, invalid domain character).
func readSearchURL(input string) (string, *[2]string, *core.GithubItemKind, error) {
	// WHATWG: tabs and newlines are removed anywhere in the input.
	input = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(input)
	if fragment := strings.IndexByte(input, '#'); fragment >= 0 {
		input = input[:fragment]
	}
	query := ""
	if mark := strings.IndexByte(input, '?'); mark >= 0 {
		input, query = input[:mark], input[mark+1:]
	}
	// A special scheme treats a backslash in the path as a slash.
	input = strings.ReplaceAll(input, "\\", "/")
	_, afterScheme, _ := strings.Cut(input, "://")
	authority, path := afterScheme, ""
	if slash := strings.IndexByte(afterScheme, '/'); slash >= 0 {
		authority, path = afterScheme[:slash], afterScheme[slash:]
	}
	host, err := urlHost(authority)
	if err != nil {
		return "", nil, nil, fmt.Errorf("invalid URL: %w", err)
	}
	if host != "github.com" && host != "www.github.com" {
		return "", nil, nil, errors.New("only github.com search URLs are supported")
	}
	var segments []string
	for _, segment := range searchURLPathSegments(path) {
		if segment != "" {
			segments = append(segments, segment)
		}
	}
	var repo *[2]string
	var section string
	switch len(segments) {
	case 1:
		section = segments[0]
	case 3:
		repo, section = &[2]string{segments[0], segments[1]}, segments[2]
	default:
		return "", nil, nil, errors.New("expected a GitHub search URL such as https://github.com/owner/repo/issues?q=... or https://github.com/issues?q=...")
	}
	var implied core.GithubItemKind
	switch section {
	case "issues":
		implied = core.GithubItemKindIssue
	case "pulls":
		implied = core.GithubItemKindPullRequest
	default:
		return "", nil, nil, fmt.Errorf("expected a GitHub search URL ending in /issues or /pulls, not /%s", section)
	}
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		if formURLDecode(name) == "q" {
			return formURLDecode(value), repo, &implied, nil
		}
	}
	return "", nil, nil, errors.New("the GitHub search URL has no q parameter")
}

// urlHost is the host `Url::host_str` reports for an authority: no userinfo,
// no port, ASCII-lowercase.
func urlHost(authority string) (string, error) {
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	host, port := authority, ""
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return "", errors.New("invalid IPv6 address")
		}
		host = authority[:end+1]
		rest := authority[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", errors.New("invalid domain character")
			}
			port = rest[1:]
		}
	} else if colon := strings.LastIndexByte(authority, ':'); colon >= 0 {
		host, port = authority[:colon], authority[colon+1:]
	}
	if host == "" {
		return "", errors.New("empty host")
	}
	if port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil || strings.TrimLeft(port, "0123456789") != "" {
			return "", errors.New("invalid port number")
		}
	}
	if strings.ContainsAny(host, " #%/:<>?@[\\]^|") && !strings.HasPrefix(host, "[") {
		return "", errors.New("invalid domain character")
	}
	return asciiLowercase(host), nil
}

// searchURLPathSegments are the percent-encoded segments of a URL path after dot
// segments are resolved, as Url::path_segments reports them.
func searchURLPathSegments(path string) []string {
	if path == "" {
		return nil
	}
	var resolved []string
	for _, segment := range strings.Split(path[1:], "/") {
		switch strings.ToLower(segment) {
		case ".", "%2e":
			continue
		case "..", ".%2e", "%2e.", "%2e%2e":
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			continue
		}
		resolved = append(resolved, percentEncodePathSegment(segment))
	}
	return resolved
}

// percentEncodePathSegment applies the WHATWG path percent-encode set: C0
// controls, space, `"`, `#`, `<`, `>`, `?`, “ ` “, `{`, `}`, DEL and every
// non-ASCII byte.
func percentEncodePathSegment(segment string) string {
	var out strings.Builder
	for index := 0; index < len(segment); index++ {
		b := segment[index]
		if b <= 0x20 || b >= 0x7F || strings.IndexByte("\"#<>?`{}", b) >= 0 {
			fmt.Fprintf(&out, "%%%02X", b)
		} else {
			out.WriteByte(b)
		}
	}
	return out.String()
}

// formURLDecode is url::form_urlencoded::parse's decoding of one name or
// value: `+` is a space and `%XX` is a byte, with invalid UTF-8 replaced.
func formURLDecode(text string) string {
	text = strings.ReplaceAll(text, "+", " ")
	decoded := make([]byte, 0, len(text))
	for index := 0; index < len(text); index++ {
		if text[index] == '%' && index+2 < len(text) && isHexDigit(text[index+1]) && isHexDigit(text[index+2]) {
			value, _ := strconv.ParseUint(text[index+1:index+3], 16, 8)
			decoded = append(decoded, byte(value))
			index += 2
			continue
		}
		decoded = append(decoded, text[index])
	}
	return core.LossyUTF8(decoded)
}

func isHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

// tokenize splits on whitespace outside double quotes. Tokens keep their
// quotes.
func tokenize(text string) ([]string, error) {
	var tokens []string
	var current strings.Builder
	quoted := false
	for _, ch := range text {
		switch {
		case ch == '"':
			quoted = !quoted
			current.WriteRune(ch)
		case unicode.IsSpace(ch) && !quoted:
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(ch)
		}
	}
	if quoted {
		return nil, errors.New("the GitHub query has an unterminated double quote")
	}
	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}
	return tokens, nil
}

func unsupported(term string) error {
	return fmt.Errorf("unsupported search term `%s`; supported terms: %s", term, supportedTerms)
}

// unquote is the text between a leading and a trailing double quote, when it
// holds no other quote.
func unquote(value string) (string, bool) {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return "", false
	}
	inner := value[1 : len(value)-1]
	if strings.Contains(inner, "\"") {
		return "", false
	}
	return inner, true
}

// valueList splits a qualifier value on commas outside quotes and removes the
// quotes.
func valueList(term, value string) ([]string, error) {
	var items []string
	var current strings.Builder
	quoted := false
	for _, ch := range value {
		switch {
		case ch == '"':
			quoted = !quoted
		case ch == ',' && !quoted:
			items = append(items, current.String())
			current.Reset()
		default:
			current.WriteRune(ch)
		}
	}
	items = append(items, current.String())
	for _, item := range items {
		if strings.TrimFunc(item, unicode.IsSpace) == "" {
			return nil, fmt.Errorf("the term `%s` has an empty value", term)
		}
	}
	for index, item := range items {
		items[index] = strings.TrimFunc(item, unicode.IsSpace)
	}
	return items, nil
}

func login(term, value string) (string, error) {
	items, err := valueList(term, value)
	if err != nil {
		return "", err
	}
	if len(items) != 1 {
		return "", fmt.Errorf("the term `%s` takes one login, not a list", term)
	}
	name := items[0]
	if strings.HasPrefix(name, "@") {
		return "", fmt.Errorf("unsupported search term `%s`; @me and @-prefixed names are not supported, use the login", term)
	}
	if !validLogin(name) {
		return "", fmt.Errorf("the term `%s` needs a GitHub login: letters, digits and hyphens, optionally ending in [bot], or app/<name>", term)
	}
	return name, nil
}

func isASCIIAlphanumeric(c rune) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// validLogin is GitHub login syntax: letters, digits and hyphens, optionally
// ending in `[bot]`, or `app/<slug>`.
func validLogin(login string) bool {
	name := func(text string) bool {
		first, _ := utf8.DecodeRuneInString(text)
		return text != "" && isASCIIAlphanumeric(first) &&
			!strings.ContainsFunc(text, func(c rune) bool { return !(isASCIIAlphanumeric(c) || c == '-') })
	}
	if slug, ok := strings.CutPrefix(login, "app/"); ok {
		return name(slug)
	}
	return name(strings.TrimSuffix(login, "[bot]"))
}

// validRepositoryPart: repository owners and names use these characters only.
func validRepositoryPart(text string) bool {
	return text != "" && !strings.ContainsFunc(text, func(c rune) bool {
		return !(isASCIIAlphanumeric(c) || c == '-' || c == '_' || c == '.')
	})
}

// isAlphanumeric is Rust's char::is_alphanumeric: Alphabetic or Numeric.
func isAlphanumeric(c rune) bool {
	return unicode.IsLetter(c) || unicode.IsNumber(c) || unicode.Is(unicode.Other_Alphabetic, c)
}

// words are the words of text, split on anything that is not a letter or
// digit, in the spelling given. Case is folded only when words are compared:
// lowercasing first can create characters, such as the combining mark in
// `İ`, that split the word when the text is tokenized again.
func words(text string) []string {
	var out []string
	for _, word := range strings.FieldsFunc(text, func(c rune) bool { return !isAlphanumeric(c) }) {
		out = append(out, word)
	}
	return out
}

func folded(words []string) []string {
	out := make([]string, len(words))
	for index, word := range words {
		out[index] = strToLowercase(word)
	}
	return out
}

func containsRun(haystack, needle []string) bool {
	if len(needle) == 0 {
		return false
	}
	for start := 0; start+len(needle) <= len(haystack); start++ {
		if slices.Equal(haystack[start:start+len(needle)], needle) {
			return true
		}
	}
	return false
}

func (b *queryBuilder) term(token string) error {
	negated, rest := false, token
	if stripped, ok := strings.CutPrefix(token, "-"); ok && stripped != "" {
		negated, rest = true, stripped
	}
	// `review-requested:alice` is a qualifier GitHub knows and we refuse,
	// not three words of text.
	end := strings.IndexByte(rest, ':')
	if end <= 0 || strings.ContainsFunc(rest[:end], func(c rune) bool {
		return !(isASCIIAlphanumeric(c) || c == '-' || c == '_')
	}) {
		return b.freeText(token, negated, rest)
	}
	name := asciiLowercase(rest[:end])
	value := rest[end+1:]
	if value == "" {
		return fmt.Errorf("the term `%s` has an empty value", token)
	}
	if negated && name != "author" && name != "assignee" && name != "label" {
		return unsupported(token)
	}
	switch name {
	case "repo":
		if inner, ok := unquote(value); ok {
			value = inner
		}
		owner, repo, ok := strings.Cut(value, "/")
		if !ok {
			return fmt.Errorf("the term `%s` must name a repository as repo:owner/name", token)
		}
		if !validRepositoryPart(owner) || !validRepositoryPart(repo) {
			return fmt.Errorf("the term `%s` must name a repository as repo:owner/name", token)
		}
		if old := b.repo; old != nil {
			if !(asciiEqualFold(old[0], owner) && asciiEqualFold(old[1], repo)) {
				return fmt.Errorf("only one repo: term is supported; this query names %s/%s and %s/%s", old[0], old[1], owner, repo)
			}
		}
		b.repo = &[2]string{owner, repo}
	case "is", "type", "state":
		return b.kindOrState(token, name, value)
	case "author":
		who, err := login(token, value)
		if err != nil {
			return err
		}
		if negated {
			b.notAuthors = append(b.notAuthors, who)
		} else {
			if b.author != nil && !asciiEqualFold(*b.author, who) {
				return errors.New("only one author: term is supported; use -author: to exclude others")
			}
			b.author = &who
		}
	case "assignee":
		who, err := login(token, value)
		if err != nil {
			return err
		}
		if negated {
			b.notAssignee = append(b.notAssignee, who)
		} else {
			if b.assignee != nil && !asciiEqualFold(*b.assignee, who) {
				return errors.New("only one assignee: term is supported; use -assignee: to exclude others")
			}
			b.assignee = &who
		}
	case "label":
		labels, err := valueList(token, value)
		if err != nil {
			return err
		}
		if negated {
			b.notLabels = append(b.notLabels, labels...)
		} else {
			b.labels = append(b.labels, labels)
		}
	case "no":
		switch asciiLowercase(value) {
		case "label":
			b.noLabel = true
		case "assignee":
			b.noAssignee = true
		default:
			return unsupported(token)
		}
	case "sort":
		b.sortIgnored = append(b.sortIgnored, value)
	case "in":
		b.inSeen = true
		places, err := valueList(token, value)
		if err != nil {
			return err
		}
		for _, place := range places {
			switch asciiLowercase(place) {
			case "title":
				b.inTitle = true
			case "body":
				b.inBody = true
			case "comments":
				return errors.New("matching text in comments is not supported yet (BrokkAi/mjolnir#1836)")
			default:
				return unsupported(token)
			}
		}
	default:
		return unsupported(token)
	}
	return nil
}

func (b *queryBuilder) kindOrState(token, name, value string) error {
	value = asciiLowercase(value)
	var kind *core.GithubItemKind
	if name == "is" || name == "type" {
		switch value {
		case "issue":
			issue := core.GithubItemKindIssue
			kind = &issue
		case "pr":
			pull := core.GithubItemKindPullRequest
			kind = &pull
		}
	}
	if kind != nil {
		if b.kind != nil && *b.kind != *kind {
			return fmt.Errorf("the query asks for both issues and pull requests; `%s` conflicts with the earlier kind", token)
		}
		b.kind = kind
		return nil
	}
	var open bool
	switch {
	case (name == "is" || name == "state") && value == "open":
		open = true
	case (name == "is" || name == "state") && value == "closed":
		open = false
	default:
		return unsupported(token)
	}
	if b.open != nil && *b.open != open {
		return fmt.Errorf("the query asks for both open and closed items; `%s` conflicts with the earlier state", token)
	}
	b.open = &open
	return nil
}

func (b *queryBuilder) freeText(token string, negated bool, rest string) error {
	if negated {
		return unsupported(token)
	}
	phrase := rest
	if inner, ok := unquote(rest); ok {
		phrase = inner
	} else if strings.Contains(rest, "\"") {
		return unsupported(token)
	} else if rest == "OR" || rest == "AND" || rest == "NOT" || strings.ContainsAny(rest, "()") {
		return unsupported(token)
	}
	found := words(phrase)
	if len(found) == 0 {
		return fmt.Errorf("the search text `%s` has no letters or digits to match", token)
	}
	b.text = append(b.text, found)
	return nil
}

func (b *queryBuilder) finish() GithubQuery {
	if b.repo == nil {
		panic("the repository is resolved before finishing")
	}
	inTitle, inBody := true, true
	if b.inSeen {
		inTitle, inBody = b.inTitle, b.inBody
	}
	return GithubQuery{
		owner:       asciiLowercase(b.repo[0]),
		repo:        asciiLowercase(b.repo[1]),
		kind:        b.kind,
		open:        b.open,
		author:      b.author,
		notAuthors:  b.notAuthors,
		labels:      b.labels,
		notLabels:   b.notLabels,
		noLabel:     b.noLabel,
		assignee:    b.assignee,
		notAssignee: b.notAssignee,
		noAssignee:  b.noAssignee,
		inTitle:     inTitle,
		inBody:      inBody,
		text:        b.text,
		sortIgnored: b.sortIgnored,
	}
}

// isAuthor is whether the feed's login is the author a query names.
// GitHub's search names an app `app/<slug>`, while the feed reports its bot
// login `<slug>[bot]`.
func isAuthor(wanted, login string) bool {
	if len(wanted) >= 4 && asciiEqualFold(wanted[:4], "app/") {
		slug, ok := strings.CutSuffix(login, "[bot]")
		return ok && asciiEqualFold(slug, wanted[4:])
	}
	return asciiEqualFold(wanted, login)
}

func has(list []string, name string) bool {
	return slices.ContainsFunc(list, func(item string) bool { return asciiEqualFold(item, name) })
}

// quoteIfNeeded is a label as `Normalized` writes it: quoted whenever bare
// text would be read differently, such as a space, comma or colon, a leading
// `-`, or a reserved operator word. Parsing never produces a label with a
// quote in it.
func quoteIfNeeded(value string) string {
	if strings.ContainsFunc(value, func(c rune) bool { return unicode.IsSpace(c) || c == ',' || c == ':' || c == '(' || c == ')' }) ||
		strings.HasPrefix(value, "-") || value == "OR" || value == "AND" || value == "NOT" {
		return "\"" + value + "\""
	}
	return value
}

// Owner is the repository owner, lowercase as the watcher stores it.
func (q *GithubQuery) Owner() string { return q.owner }

// Repo is the repository name, lowercase as the watcher stores it.
func (q *GithubQuery) Repo() string { return q.repo }

// Matches is whether the query selects the item.
func (q *GithubQuery) Matches(item *GithubItemState) bool {
	if q.kind != nil && *q.kind != item.Kind || q.open != nil && *q.open != item.Open {
		return false
	}
	if q.author != nil && !isAuthor(*q.author, item.Author) ||
		slices.ContainsFunc(q.notAuthors, func(author string) bool { return isAuthor(author, item.Author) }) {
		return false
	}
	allLabels := true
	for _, anyOf := range q.labels {
		if !slices.ContainsFunc(anyOf, func(label string) bool { return has(item.Labels, label) }) {
			allLabels = false
			break
		}
	}
	if !allLabels ||
		slices.ContainsFunc(q.notLabels, func(label string) bool { return has(item.Labels, label) }) ||
		(q.noLabel && len(item.Labels) != 0) {
		return false
	}
	if q.assignee != nil && !has(item.Assignees, *q.assignee) ||
		slices.ContainsFunc(q.notAssignee, func(assignee string) bool { return has(item.Assignees, assignee) }) ||
		(q.noAssignee && len(item.Assignees) != 0) {
		return false
	}
	if len(q.text) == 0 {
		return true
	}
	var title, body []string
	if q.inTitle {
		title = folded(words(item.Title))
	}
	if q.inBody {
		body = folded(words(item.Body))
	}
	for _, term := range q.text {
		term := folded(term)
		if !(containsRun(title, term) || containsRun(body, term)) {
			return false
		}
	}
	return true
}

// Normalized is a canonical query text that parses back to an equal query.
func (q *GithubQuery) Normalized() string {
	terms := []string{"repo:" + q.owner + "/" + q.repo}
	if q.kind != nil {
		switch *q.kind {
		case core.GithubItemKindIssue:
			terms = append(terms, "is:issue")
		case core.GithubItemKindPullRequest:
			terms = append(terms, "is:pr")
		}
	}
	if q.open != nil {
		if *q.open {
			terms = append(terms, "is:open")
		} else {
			terms = append(terms, "is:closed")
		}
	}
	if q.author != nil {
		terms = append(terms, "author:"+*q.author)
	}
	for _, author := range q.notAuthors {
		terms = append(terms, "-author:"+author)
	}
	for _, anyOf := range q.labels {
		quoted := make([]string, len(anyOf))
		for index, label := range anyOf {
			quoted[index] = quoteIfNeeded(label)
		}
		terms = append(terms, "label:"+strings.Join(quoted, ","))
	}
	for _, label := range q.notLabels {
		terms = append(terms, "-label:"+quoteIfNeeded(label))
	}
	if q.noLabel {
		terms = append(terms, "no:label")
	}
	if q.assignee != nil {
		terms = append(terms, "assignee:"+*q.assignee)
	}
	for _, assignee := range q.notAssignee {
		terms = append(terms, "-assignee:"+assignee)
	}
	if q.noAssignee {
		terms = append(terms, "no:assignee")
	}
	switch {
	case q.inTitle && q.inBody:
	case q.inTitle:
		terms = append(terms, "in:title")
	case q.inBody:
		terms = append(terms, "in:body")
	default:
		terms = append(terms, "in:")
	}
	for _, term := range q.text {
		// A lone operator word would read as an operator, so it is quoted.
		if len(term) == 1 && term[0] != "OR" && term[0] != "AND" && term[0] != "NOT" {
			terms = append(terms, term[0])
		} else {
			terms = append(terms, "\""+strings.Join(term, " ")+"\"")
		}
	}
	return strings.Join(terms, " ")
}

// Interpretation is a plain-English sentence for what the query selects.
func (q *GithubQuery) Interpretation() string {
	var text strings.Builder
	if q.open != nil {
		if *q.open {
			text.WriteString("open ")
		} else {
			text.WriteString("closed ")
		}
	}
	switch {
	case q.kind == nil:
		text.WriteString("issues and pull requests")
	case *q.kind == core.GithubItemKindIssue:
		text.WriteString("issues")
	case *q.kind == core.GithubItemKindPullRequest:
		text.WriteString("pull requests")
	}
	text.WriteString(" in " + q.owner + "/" + q.repo)
	if q.author != nil {
		text.WriteString(" by " + *q.author)
	}
	if len(q.notAuthors) > 0 {
		text.WriteString(" not by " + strings.Join(q.notAuthors, ", "))
	}
	if q.assignee != nil {
		text.WriteString(" assigned to " + *q.assignee)
	}
	if len(q.notAssignee) > 0 {
		text.WriteString(" not assigned to " + strings.Join(q.notAssignee, ", "))
	}
	if q.noAssignee {
		text.WriteString(" with no assignee")
	}
	quoted := func(label string) string { return "\"" + label + "\"" }
	for _, anyOf := range q.labels {
		labels := make([]string, len(anyOf))
		for index, label := range anyOf {
			labels[index] = quoted(label)
		}
		text.WriteString(" with label " + strings.Join(labels, " or "))
	}
	if len(q.notLabels) > 0 {
		labels := make([]string, len(q.notLabels))
		for index, label := range q.notLabels {
			labels[index] = quoted(label)
		}
		text.WriteString(" without label " + strings.Join(labels, " or "))
	}
	if q.noLabel {
		text.WriteString(" with no label")
	}
	if len(q.text) > 0 {
		terms := make([]string, len(q.text))
		for index, term := range q.text {
			terms[index] = "\"" + strings.Join(term, " ") + "\""
		}
		var place string
		switch {
		case q.inTitle && q.inBody:
			place = "the title or body"
		case q.inTitle:
			place = "the title"
		case q.inBody:
			place = "the body"
		default:
			place = "nothing"
		}
		text.WriteString(", containing " + strings.Join(terms, " and ") + " in " + place)
	}
	if len(q.sortIgnored) > 0 {
		sorts := make([]string, len(q.sortIgnored))
		for index, sort := range q.sortIgnored {
			sorts[index] = "sort:" + sort
		}
		text.WriteString(" (" + strings.Join(sorts, ", ") + " ignored)")
	}
	return text.String()
}

// strToLowercase is Rust's str::to_lowercase: each character's full
// lowercase mapping, where U+0130 becomes two characters and a capital sigma
// ending a word becomes the final sigma.
//
// Go: core has no exported copy of this; brokksessionwiki and sessionwiki each
// keep a private one.
func strToLowercase(text string) string {
	runes := []rune(text)
	var lowered strings.Builder
	for i, character := range runes {
		switch {
		case character == 0x130:
			lowered.WriteString("i̇")
		case character == 'Σ':
			if caseIgnorableThenCased(runes[:i], true) && !caseIgnorableThenCased(runes[i+1:], false) {
				lowered.WriteRune('ς')
			} else {
				lowered.WriteRune('σ')
			}
		default:
			lowered.WriteRune(unicode.ToLower(character))
		}
	}
	return lowered.String()
}

// caseIgnorableThenCased is whether the first character that is not
// case-ignorable is cased, looking backwards through runes when backwards.
func caseIgnorableThenCased(runes []rune, backwards bool) bool {
	for i := range runes {
		character := runes[i]
		if backwards {
			character = runes[len(runes)-1-i]
		}
		if isCaseIgnorable(character) {
			continue
		}
		return unicode.IsLower(character) || unicode.IsUpper(character) || unicode.IsTitle(character) ||
			unicode.Is(unicode.Other_Lowercase, character) || unicode.Is(unicode.Other_Uppercase, character)
	}
	return false
}

// isCaseIgnorable is the Unicode Case_Ignorable property: the Word_Break
// classes MidLetter, MidNumLet and Single_Quote, and the general categories
// Mn, Me, Cf, Lm and Sk.
func isCaseIgnorable(character rune) bool {
	switch character {
	case '\'', '.', ':', 0xB7, 0x387, 0x55F, 0x5F4, 0x2018, 0x2019, 0x2024, 0x2027, 0xFE13, 0xFE52, 0xFE55, 0xFF07, 0xFF0E, 0xFF1A:
		return true
	}
	return unicode.In(character, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}
