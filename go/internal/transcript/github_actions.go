// Port of mj-transcript/src/github_actions.rs.

// Detect GitHub writes in completed tool calls.

package transcript

import (
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// GithubActionKind is what a tool call did to a GitHub issue or pull
// request.
type GithubActionKind int

const (
	GithubActionKindCreate GithubActionKind = iota
	GithubActionKindComment
)

// DetectedGithubAction is one issue or pull request a tool call created or
// commented on; GithubEventKind and GithubEventID are the comment or review
// the call wrote, nil when unknown.
type DetectedGithubAction struct {
	Owner           string
	Repo            string
	Number          uint64
	Kind            GithubActionKind
	GithubEventKind *core.GithubEventKind
	GithubEventID   *int64
}

// OpaqueGithubURLCandidate is an issue or pull request an opaque tool call
// printed, which it may have written to.
type OpaqueGithubURLCandidate struct {
	Owner  string
	Repo   string
	Number uint64
}

// ToolGithubActions is what a completed tool call did on GitHub. The zero
// value is Rust's Default.
type ToolGithubActions struct {
	Actions          []DetectedGithubAction
	OpaqueCandidates []OpaqueGithubURLCandidate
}

// githubRepo is Rust's `(String, String)` repository, lowercased.
type githubRepo struct{ owner, repo string }

// githubItem is Rust's `(String, String, u64)` item, lowercased.
type githubItem struct {
	owner, repo string
	number      uint64
}

// githubEvent is Rust's `(GithubEventKind, i64)`: a comment or review in
// its own ID space.
type githubEvent struct {
	kind core.GithubEventKind
	id   int64
}

// githubURL is one URL's item, the comment or review it anchors and the
// kind of item its path names (Rust's Url).
type githubURL struct {
	item     githubItem
	event    *githubEvent
	itemKind core.GithubItemKind
}

// githubTarget is the item a command names: explicit when its repository
// was given, inferred when it is the session checkout's guess (Rust's
// Target::Explicit and Target::InferredRepo).
type githubTarget struct {
	item     githubItem
	explicit bool
}

func githubActionsRepo(text string) (githubRepo, bool) {
	owner, repo, ok := strings.Cut(text, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return githubRepo{}, false
	}
	return githubRepo{asciiLower(owner), asciiLower(repo)}, true
}

func githubActionsItem(owner, repo string, number uint64) githubItem {
	return githubItem{asciiLower(owner), asciiLower(repo), number}
}

func githubActionsURLs(text string) []githubURL {
	var urls []githubURL
	for _, found := range core.GithubURLAnchors(text) {
		if found.Reference.Owner == nil || found.Reference.Repo == nil {
			continue
		}
		var event *githubEvent
		switch anchor := found.Anchor.(type) {
		case core.GithubURLAnchorIssueComment:
			event = &githubEvent{core.GithubEventKindComment, anchor.ID}
		case core.GithubURLAnchorPullRequestReview:
			event = &githubEvent{core.GithubEventKindReview, anchor.ID}
		case core.GithubURLAnchorReviewComment:
			event = &githubEvent{core.GithubEventKindReviewComment, anchor.ID}
		}
		itemKind := core.GithubItemKindPullRequest
		if strings.Contains(asciiLower(found.Reference.Text), "/issues/") {
			itemKind = core.GithubItemKindIssue
		}
		urls = append(urls, githubURL{
			item:     githubActionsItem(*found.Reference.Owner, *found.Reference.Repo, found.Reference.Number),
			event:    event,
			itemKind: itemKind,
		})
	}
	return urls
}

// githubOutputAuthoritativeURLs is the URLs in a JSON output's URL fields,
// and in a GraphQL response's data apart from its text fields, so links in a
// body or title never become write targets.
func githubOutputAuthoritativeURLs(output any, hasOutput bool, texts []string) []githubURL {
	var found []githubURL
	var graphql func(value any)
	graphql = func(value any) {
		switch value := value.(type) {
		case jsonvalue.Object:
			for _, member := range value {
				switch member.Key {
				case "body", "bodyText", "bodyHTML", "title":
					continue
				case "html_url", "url":
					if text, ok := member.Value.(string); ok {
						found = append(found, githubActionsURLs(text)...)
					}
				default:
					graphql(member.Value)
				}
			}
		case []any:
			for _, value := range value {
				graphql(value)
			}
		}
	}
	collect := func(value any) {
		if _, ok := value.(jsonvalue.Object); !ok {
			return
		}
		for _, key := range []string{"html_url", "issue_url", "pull_request_url", "url"} {
			if text, ok := githubJSONString(githubJSONGet(value, key)); ok {
				found = append(found, githubActionsURLs(text)...)
			}
		}
		if data, ok := githubJSONGet(value, "data"); ok {
			graphql(data)
		}
	}
	if hasOutput {
		collect(output)
	}
	for _, text := range texts {
		if value, err := jsonvalue.Parse([]byte(text)); err == nil {
			collect(value)
		}
	}
	return found
}

// githubOutputStandaloneURLs is the URLs that stand alone on a line of a
// non-JSON output, as `gh` prints what it wrote.
func githubOutputStandaloneURLs(texts []string) []githubURL {
	var found []githubURL
	for _, text := range texts {
		if _, err := jsonvalue.Parse([]byte(text)); err == nil {
			continue
		}
		for _, line := range rustLines(text) {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "https://github.com/") || strings.HasPrefix(line, "https://api.github.com/") {
				found = append(found, githubActionsURLs(line)...)
			}
		}
	}
	return found
}

func githubActionsAdd(result *ToolGithubActions, item githubItem, kind GithubActionKind, event *githubEvent) {
	for index := range result.Actions {
		existing := &result.Actions[index]
		if existing.Owner == item.owner && existing.Repo == item.repo && existing.Number == item.number {
			if kind == GithubActionKindCreate {
				existing.Kind = kind
				existing.GithubEventKind = nil
				existing.GithubEventID = nil
			} else if existing.Kind == GithubActionKindComment && existing.GithubEventID == nil && event != nil {
				eventKind, id := event.kind, event.id
				existing.GithubEventKind = &eventKind
				existing.GithubEventID = &id
			}
			return
		}
	}
	action := DetectedGithubAction{Owner: item.owner, Repo: item.repo, Number: item.number, Kind: kind}
	if event != nil {
		eventKind, id := event.kind, event.id
		action.GithubEventKind = &eventKind
		action.GithubEventID = &id
	}
	result.Actions = append(result.Actions, action)
}

// githubShellCommands walks simple commands, including scripts passed to an
// interpreter inside a list.
func githubShellCommands(source string, out *[][]string) {
	root, ok := parseShell(source)
	if !ok {
		return
	}
	githubShellWalk(root, source, out)
}

func githubShellWalk(node shellNode, source string, out *[][]string) {
	if node.Kind() == "command" {
		var words []string
		for index := range node.NamedChildCount() {
			child, _ := node.NamedChild(index)
			switch child.Kind() {
			case "variable_assignment":
				words = append(words, nodeText(child, source))
			case "command_name":
				if name, ok := child.NamedChild(0); ok {
					if text, ok := shellLiteralText(name, source); ok {
						words = append(words, text)
					}
				}
			case "number":
				// Bash's grammar tokenizes bare numeric arguments separately
				// from words; they are literal shell arguments too.
				words = append(words, nodeText(child, source))
			default:
				if text, ok := shellLiteralText(child, source); ok {
					words = append(words, text)
				}
			}
		}
		if len(words) > 0 {
			*out = append(*out, words)
		}
		return
	}
	for index := range node.NamedChildCount() {
		child, _ := node.NamedChild(index)
		githubShellWalk(child, source, out)
	}
}

// githubJSONValue is a raw JSON value as Rust's Option<serde_json::Value>:
// false when absent, null or unreadable.
func githubJSONValue(raw []byte) (any, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	value, err := jsonvalue.Parse(raw)
	if err != nil || value == nil {
		return nil, false
	}
	return value, true
}

// githubJSONGet is serde_json's Value::get with a key: the member of an
// object, false for anything else.
func githubJSONGet(value any, key string) (any, bool) {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// githubJSONU64 is serde_json's Value::as_u64.
func githubJSONU64(value any, ok bool) (uint64, bool) {
	if !ok {
		return 0, false
	}
	switch number := value.(type) {
	case int64:
		if number >= 0 {
			return uint64(number), true
		}
	case uint64:
		return number, true
	}
	return 0, false
}

// githubJSONI64 is serde_json's Value::as_i64.
func githubJSONI64(value any, ok bool) (int64, bool) {
	if number, isInt := value.(int64); ok && isInt {
		return number, true
	}
	return 0, false
}

// githubJSONString is serde_json's Value::as_str.
func githubJSONString(value any, ok bool) (string, bool) {
	if text, isString := value.(string); ok && isString {
		return text, true
	}
	return "", false
}

func githubInputCommands(call *acp.ToolCall) [][]string {
	input, hasInput := githubJSONValue(call.RawInput)
	var command any
	found := false
	if hasInput {
		for _, key := range []string{"command", "cmd", "CommandLine"} {
			if command, found = githubJSONGet(input, key); found {
				break
			}
		}
	}
	if !found {
		if output, ok := githubJSONValue(call.RawOutput); ok {
			command, found = githubJSONGet(output, "command")
		}
	}
	var commands [][]string
	switch command := command.(type) {
	case []any:
		if !found {
			break
		}
		words := make([]string, 0, len(command))
		for _, word := range command {
			text, ok := word.(string)
			if !ok {
				return commands
			}
			words = append(words, text)
		}
		commands = append(commands, words)
	case string:
		if !found {
			break
		}
		githubShellCommands(command, &commands)
	default:
		githubShellCommands(call.Title, &commands)
	}
	return commands
}

func githubMethod(args []string, gh bool) bool {
	var explicit *string
	data := false
	for index, arg := range args {
		if arg == "-X" || arg == "--method" || arg == "--request" {
			explicit = nil
			if index+1 < len(args) {
				value := asciiUpper(args[index+1])
				explicit = &value
			}
		} else if value, ok := strings.CutPrefix(arg, "--method="); ok {
			upper := asciiUpper(value)
			explicit = &upper
		} else if value, ok := strings.CutPrefix(arg, "--request="); ok {
			upper := asciiUpper(value)
			explicit = &upper
		} else if strings.HasPrefix(arg, "-X") && len(arg) > 2 {
			upper := asciiUpper(arg[2:])
			explicit = &upper
		}
		var sendsData bool
		if gh {
			sendsData = slices.Contains([]string{"-f", "-F", "--field", "--raw-field", "--input"}, arg) ||
				strings.HasPrefix(arg, "--field=") ||
				strings.HasPrefix(arg, "--raw-field=") ||
				strings.HasPrefix(arg, "--input=") ||
				((strings.HasPrefix(arg, "-f") || strings.HasPrefix(arg, "-F")) && len(arg) > 2)
		} else {
			sendsData = slices.Contains([]string{"-d", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--json"}, arg) ||
				strings.HasPrefix(arg, "--data=") ||
				strings.HasPrefix(arg, "--json=") ||
				(strings.HasPrefix(arg, "-d") && len(arg) > 2)
		}
		if sendsData {
			data = true
		}
	}
	if explicit == nil {
		return data
	}
	return *explicit == "POST"
}

func githubExplicitNonReadMethod(args []string) bool {
	for index, arg := range args {
		var value string
		var ok bool
		if arg == "-X" || arg == "--method" || arg == "--request" {
			if index+1 < len(args) {
				value, ok = args[index+1], true
			}
		} else if value, ok = strings.CutPrefix(arg, "--method="); ok {
		} else if value, ok = strings.CutPrefix(arg, "--request="); ok {
		} else if rest, isX := strings.CutPrefix(arg, "-X"); isX && rest != "" {
			value, ok = rest, true
		}
		if ok {
			return !strings.EqualFold(value, "GET") && !strings.EqualFold(value, "HEAD")
		}
	}
	return false
}

// githubSelectRepo is the repository a gh command acts on, and whether the
// command chose it (a flag or GH_REPO) rather than the session's default.
func githubSelectRepo(args []string, envRepo *githubRepo, fallback *githubRepo) (*githubRepo, bool) {
	parse := func(text string) *githubRepo {
		if repo, ok := githubActionsRepo(text); ok {
			return &repo
		}
		return nil
	}
	for index, arg := range args {
		if arg == "-R" || arg == "--repo" {
			if index+1 < len(args) {
				return parse(args[index+1]), true
			}
			return nil, true
		}
		if value, ok := strings.CutPrefix(arg, "--repo="); ok {
			return parse(value), true
		}
		if value, ok := strings.CutPrefix(arg, "-R"); ok && value != "" {
			return parse(value), true
		}
	}
	if envRepo != nil {
		return envRepo, true
	}
	if fallback != nil {
		copied := *fallback
		return &copied, false
	}
	return nil, false
}

// githubEndpoint is a REST endpoint's action, the item it targets, its
// repository and the kind of event it writes (Rust's EndpointTarget).
type githubEndpoint struct {
	kind     GithubActionKind
	target   *githubTarget
	repo     *githubRepo
	event    *core.GithubEventKind
	expected *core.GithubItemKind
}

func githubEndpointOf(args []string, fallback *githubRepo, fallbackExplicit bool) (githubEndpoint, bool) {
	for _, arg := range args {
		path := strings.TrimPrefix(arg, "https://api.github.com/")
		path = strings.TrimLeft(path, "/")
		path, _, _ = strings.Cut(path, "?")
		parts := strings.Split(path, "/")
		if len(parts) < 4 || parts[0] != "repos" || (parts[3] != "issues" && parts[3] != "pulls") {
			continue
		}
		placeholder := func(text string) bool {
			return text == ":owner" || text == ":repo" || text == "{owner}" || text == "{repo}"
		}
		var resolved *githubRepo
		if placeholder(parts[1]) || placeholder(parts[2]) {
			if fallback != nil {
				copied := *fallback
				resolved = &copied
			}
		} else if repo, ok := githubActionsRepo(parts[1] + "/" + parts[2]); ok {
			resolved = &repo
		}
		if len(parts) == 4 {
			expected := core.GithubItemKindPullRequest
			if parts[3] == "issues" {
				expected = core.GithubItemKindIssue
			}
			return githubEndpoint{kind: GithubActionKindCreate, repo: resolved, expected: &expected}, true
		}
		if len(parts) >= 6 && (parts[5] == "comments" || parts[5] == "reviews") {
			var item *githubItem
			if resolved != nil {
				if number, ok := githubParseU64(parts[4]); ok {
					found := githubActionsItem(resolved.owner, resolved.repo, number)
					item = &found
				}
			}
			var event core.GithubEventKind
			switch {
			case parts[3] == "issues" && parts[5] == "comments":
				event = core.GithubEventKindComment
			case parts[3] == "pulls" && parts[5] == "comments":
				event = core.GithubEventKindReviewComment
			case parts[3] == "pulls" && parts[5] == "reviews":
				event = core.GithubEventKindReview
			default:
				continue
			}
			explicit := !(placeholder(parts[1]) || placeholder(parts[2])) || fallbackExplicit
			var target *githubTarget
			if item != nil {
				target = &githubTarget{item: *item, explicit: explicit}
			}
			return githubEndpoint{kind: GithubActionKindComment, target: target, repo: resolved, event: &event}, true
		}
	}
	return githubEndpoint{}, false
}

// githubParseU64 is Rust's `str::parse::<u64>`: decimal digits after an
// optional `+`.
func githubParseU64(text string) (uint64, bool) {
	digits := strings.TrimPrefix(text, "+")
	if digits == "" || strings.ContainsFunc(digits, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, false
	}
	number, err := strconv.ParseUint(digits, 10, 64)
	return number, err == nil
}

func githubOutputField[T any](output any, hasOutput bool, texts []string, key string, read func(any, bool) (T, bool)) (T, bool) {
	if hasOutput {
		if value, ok := read(githubJSONGet(output, key)); ok {
			return value, true
		}
	}
	for _, text := range texts {
		parsed, err := jsonvalue.Parse([]byte(text))
		if err != nil {
			continue
		}
		if value, ok := read(githubJSONGet(parsed, key)); ok {
			return value, true
		}
	}
	var zero T
	return zero, false
}

func githubInputTarget(input any, ok bool) *githubItem {
	if !ok {
		return nil
	}
	owner, ok := githubJSONString(githubJSONGet(input, "owner"))
	if !ok {
		return nil
	}
	repo, ok := githubJSONString(githubJSONGet(input, "repo"))
	if !ok {
		return nil
	}
	for _, key := range []string{"issue_number", "pull_number", "number"} {
		if number, ok := githubJSONU64(githubJSONGet(input, key)); ok {
			item := githubActionsItem(owner, repo, number)
			return &item
		}
	}
	return nil
}

func githubInputRepo(input any, ok bool) *githubRepo {
	if !ok {
		return nil
	}
	owner, ok := githubJSONString(githubJSONGet(input, "owner"))
	if !ok {
		return nil
	}
	repo, ok := githubJSONString(githubJSONGet(input, "repo"))
	if !ok {
		return nil
	}
	if parsed, ok := githubActionsRepo(owner + "/" + repo); ok {
		return &parsed
	}
	return nil
}

func githubLastSegment(name string) string {
	if index := strings.LastIndex(name, "__"); index >= 0 {
		return name[index+2:]
	}
	return name
}

func githubMCPKind(name string) (GithubActionKind, bool) {
	switch githubLastSegment(name) {
	case "create_issue", "create_pull_request":
		return GithubActionKindCreate, true
	case "add_issue_comment",
		"create_issue_comment",
		"create_pull_request_review",
		"add_pull_request_review_comment",
		"add_comment_to_pending_review",
		"create_and_submit_pull_request_review":
		return GithubActionKindComment, true
	}
	return 0, false
}

func githubMCPEventKind(name string) (core.GithubEventKind, bool) {
	switch githubLastSegment(name) {
	case "add_issue_comment", "create_issue_comment":
		return core.GithubEventKindComment, true
	case "create_pull_request_review", "create_and_submit_pull_request_review":
		return core.GithubEventKindReview, true
	case "add_pull_request_review_comment", "add_comment_to_pending_review":
		return core.GithubEventKindReviewComment, true
	}
	return "", false
}

func githubMCPRead(name string) bool {
	name = githubLastSegment(name)
	for _, prefix := range []string{"get_", "list_", "search_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

type githubScan struct {
	outputURLs             []githubURL
	output                 any
	hasOutput              bool
	texts                  []string
	fallback               *githubRepo
	result                 ToolGithubActions
	opaque                 bool
	failed                 bool
	phase                  GithubActionKind
	explicitCommentTargets []githubItem
}

func (s *githubScan) record(kind GithubActionKind, target *githubTarget, fallbackRepo *githubRepo, defaultEventKind *core.GithubEventKind, expectedItemKind *core.GithubItemKind) {
	if kind != s.phase {
		return
	}
	if target != nil && target.explicit && kind == GithubActionKindComment {
		s.explicitCommentTargets = append(s.explicitCommentTargets, target.item)
	}
	valid := func(url githubURL) bool {
		if kind != GithubActionKindCreate {
			return true
		}
		return url.event == nil &&
			(expectedItemKind == nil || *expectedItemKind == url.itemKind) &&
			!slices.Contains(s.explicitCommentTargets, url.item)
	}
	auth := slices.DeleteFunc(githubOutputAuthoritativeURLs(s.output, s.hasOutput, s.texts), func(url githubURL) bool { return !valid(url) })
	standalone := slices.DeleteFunc(githubOutputStandaloneURLs(s.texts), func(url githubURL) bool { return !valid(url) })
	both := slices.Concat(auth, standalone)
	var fallbackEvent *githubEvent
	if defaultEventKind != nil {
		if id, ok := githubOutputField(s.output, s.hasOutput, s.texts, "id", githubJSONI64); ok {
			fallbackEvent = &githubEvent{*defaultEventKind, id}
		}
	}
	eventFor := func(target githubItem) *githubEvent {
		if kind != GithubActionKindComment {
			return nil
		}
		for _, url := range both {
			if url.item == target && url.event != nil {
				return url.event
			}
		}
		return fallbackEvent
	}
	confirmed := func(target githubItem) bool {
		if kind == GithubActionKindCreate {
			return slices.ContainsFunc(both, func(url githubURL) bool { return url.item == target })
		}
		return slices.ContainsFunc(both, func(url githubURL) bool { return url.item == target && url.event != nil }) ||
			(fallbackEvent != nil && slices.ContainsFunc(auth, func(url githubURL) bool { return url.item == target }))
	}
	var targets []githubItem
	switch {
	case target != nil && target.explicit:
		targets = append(targets, target.item)
	case target != nil:
		guessed := target.item
		var matching []githubURL
		for _, url := range both {
			if url.item.number == guessed.number {
				matching = append(matching, url)
			}
		}
		found := -1
		if kind == GithubActionKindComment {
			found = slices.IndexFunc(matching, func(url githubURL) bool { return url.event != nil })
		}
		if found < 0 && len(matching) > 0 {
			found = 0
		}
		if found >= 0 {
			targets = append(targets, matching[found].item)
		} else {
			targets = append(targets, guessed)
		}
	case len(auth) > 0:
		for _, url := range auth {
			targets = append(targets, url.item)
		}
	default:
		var number uint64
		hasNumber := false
		if !s.failed && fallbackRepo != nil {
			number, hasNumber = githubOutputField(s.output, s.hasOutput, s.texts, "number", githubJSONU64)
		}
		if hasNumber {
			item := githubItem{fallbackRepo.owner, fallbackRepo.repo, number}
			if kind != GithubActionKindCreate || !slices.Contains(s.explicitCommentTargets, item) {
				targets = append(targets, item)
			}
		} else {
			for _, url := range standalone {
				targets = append(targets, url.item)
			}
		}
	}
	for _, target := range targets {
		if s.failed && !confirmed(target) {
			continue
		}
		if kind == GithubActionKindCreate && !confirmed(target) &&
			slices.ContainsFunc(s.result.Actions, func(action DetectedGithubAction) bool {
				return action.Owner == target.owner && action.Repo == target.repo &&
					action.Number == target.number && action.Kind == GithubActionKindComment
			}) {
			continue
		}
		githubActionsAdd(&s.result, target, kind, eventFor(target))
	}
}

func (s *githubScan) command(words []string, inherited *githubRepo) {
	index := 0
	env := inherited
	for index < len(words) {
		word := words[index]
		if word == "env" {
			index++
			continue
		}
		key, value, ok := strings.Cut(word, "=")
		if !ok {
			break
		}
		if key == "GH_REPO" {
			env = nil
			if repo, ok := githubActionsRepo(value); ok {
				env = &repo
			}
		}
		index++
	}
	if index >= len(words) {
		return
	}
	executable := words[index]
	name := executable[strings.LastIndex(executable, "/")+1:]
	args := words[index+1:]
	switch name {
	case "sh", "bash", "dash", "zsh":
		position := slices.IndexFunc(args, func(arg string) bool {
			return arg == "--command" ||
				(strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg[1:], "c"))
		})
		if position >= 0 && position+1 < len(args) {
			var commands [][]string
			githubShellCommands(args[position+1], &commands)
			for _, command := range commands {
				s.command(command, env)
			}
			return
		}
		s.opaque = true
		return
	case "cd", "export", "echo", "printf", "true", "pwd", "test", "[":
		return
	case "git", "rg", "grep", "cat", "head", "tail", "ls", "find", "sed", "awk", "jq":
		return
	case "gh":
		s.gh(args, env)
		return
	case "curl":
		if !githubMethod(args, false) {
			s.opaque = s.opaque || githubExplicitNonReadMethod(args)
			return
		}
		if endpoint, ok := githubEndpointOf(args, s.fallback, false); ok {
			s.record(endpoint.kind, endpoint.target, endpoint.repo, endpoint.event, endpoint.expected)
		} else {
			s.opaque = true
		}
		return
	}
	s.opaque = true
}

func (s *githubScan) gh(args []string, env *githubRepo) {
	selected, selectedExplicit := githubSelectRepo(args, env, s.fallback)
	first, second := "", ""
	if len(args) > 0 {
		first = args[0]
	}
	if len(args) > 1 {
		second = args[1]
	}
	if (first == "pr" || first == "issue") && (second == "create" || second == "comment" || second == "review") {
		if slices.ContainsFunc(args, func(arg string) bool {
			return arg == "--web" || arg == "-w" || arg == "--help" || arg == "-h" ||
				(second == "create" && arg == "--dry-run")
		}) {
			return
		}
		kind := GithubActionKindComment
		if second == "create" {
			kind = GithubActionKindCreate
		}
		var target *githubTarget
		for j := 2; j < len(args); {
			arg := args[j]
			if strings.HasPrefix(arg, "-") {
				switch arg {
				case "-R", "--repo", "-b", "--body", "-F", "--body-file", "--title", "-t",
					"--assignee", "-a", "--label", "-l", "--milestone", "-m", "--reviewer", "-r",
					"--base", "-B", "--head", "-H", "--template", "-T":
					j += 2
				default:
					j++
				}
				continue
			}
			if urls := githubActionsURLs(arg); len(urls) > 0 {
				target = &githubTarget{item: urls[0].item, explicit: true}
			} else if number, ok := githubParseU64(arg); ok && selected != nil {
				target = &githubTarget{item: githubActionsItem(selected.owner, selected.repo, number), explicit: selectedExplicit}
			}
			if target != nil {
				break
			}
			j++
		}
		if kind == GithubActionKindCreate {
			target = nil
		}
		var event *core.GithubEventKind
		switch second {
		case "comment":
			eventKind := core.GithubEventKindComment
			event = &eventKind
		case "review":
			eventKind := core.GithubEventKindReview
			event = &eventKind
		}
		var expected *core.GithubItemKind
		if kind == GithubActionKindCreate {
			itemKind := core.GithubItemKindIssue
			if first == "pr" {
				itemKind = core.GithubItemKindPullRequest
			}
			expected = &itemKind
		}
		s.record(kind, target, selected, event, expected)
		return
	}
	if first == "api" {
		if !githubMethod(args[1:], true) {
			s.opaque = s.opaque || githubExplicitNonReadMethod(args[1:])
			return
		}
		graph := slices.ContainsFunc(args, func(arg string) bool {
			return arg == "graphql" || strings.HasSuffix(arg, "/graphql")
		})
		if graph {
			joined := strings.Join(args, " ")
			var kind GithubActionKind
			switch {
			case strings.Contains(joined, "createIssue") || strings.Contains(joined, "createPullRequest"):
				kind = GithubActionKindCreate
			case strings.Contains(joined, "addComment") || strings.Contains(joined, "addPullRequestReview"):
				kind = GithubActionKindComment
			default:
				s.opaque = true
				return
			}
			var event *core.GithubEventKind
			switch {
			case strings.Contains(joined, "addPullRequestReviewThreadReply"):
				eventKind := core.GithubEventKindReviewComment
				event = &eventKind
			case strings.Contains(joined, "addPullRequestReview"):
				eventKind := core.GithubEventKindReview
				event = &eventKind
			case strings.Contains(joined, "addComment"):
				eventKind := core.GithubEventKindComment
				event = &eventKind
			}
			var expected *core.GithubItemKind
			switch {
			case strings.Contains(joined, "createPullRequest"):
				itemKind := core.GithubItemKindPullRequest
				expected = &itemKind
			case strings.Contains(joined, "createIssue"):
				itemKind := core.GithubItemKindIssue
				expected = &itemKind
			}
			s.record(kind, nil, selected, event, expected)
		} else if endpoint, ok := githubEndpointOf(args, selected, selectedExplicit); ok {
			s.record(endpoint.kind, endpoint.target, endpoint.repo, endpoint.event, endpoint.expected)
		} else {
			s.opaque = true
		}
		return
	}
	readOnly := false
	switch first {
	case "pr":
		readOnly = slices.Contains([]string{"view", "list", "diff", "checks", "status", "checkout"}, second)
	case "issue":
		readOnly = slices.Contains([]string{"view", "list", "status"}, second)
	case "repo", "release":
		readOnly = second == "view" || second == "list"
	case "search", "run", "workflow":
		readOnly = true
	}
	if readOnly {
		return
	}
	s.opaque = true
}

// ExtractGithubToolActions is the GitHub writes a completed tool call made;
// defaultRepo is the session's repository, nil when unknown.
func ExtractGithubToolActions(call *acp.ToolCall, terminalOutputs []core.TerminalOutputRecord, defaultRepo *[2]string) ToolGithubActions {
	status := toolCallStatus(call)
	if status != acp.ToolCallStatusCompleted && status != acp.ToolCallStatusFailed {
		return ToolGithubActions{}
	}
	output, hasOutput := githubJSONValue(call.RawOutput)
	var rawOutput []byte
	if hasOutput {
		rawOutput = call.RawOutput
	}
	texts := ToolContentDetails(call.Content, terminalOutputs, rawOutput, core.ToolStatusOf(toolCallStatus(call)))
	if hasOutput {
		if text, ok := output.(string); ok {
			texts = append(texts, text)
		} else if encoded, err := jsonvalue.Marshal(output); err == nil {
			texts = append(texts, string(encoded))
		}
	}
	var outputURLs []githubURL
	for _, text := range texts {
		outputURLs = append(outputURLs, githubActionsURLs(text)...)
	}
	scan := githubScan{
		outputURLs: outputURLs,
		output:     output,
		hasOutput:  hasOutput,
		texts:      texts,
		failed: status == acp.ToolCallStatusFailed ||
			slices.ContainsFunc(terminalOutputs, func(record core.TerminalOutputRecord) bool {
				return record.ExitCode != nil && *record.ExitCode != 0
			}),
		phase: GithubActionKindComment,
	}
	if defaultRepo != nil {
		scan.fallback = &githubRepo{asciiLower(defaultRepo[0]), asciiLower(defaultRepo[1])}
	}
	toolName := call.Title
	if call.Name != nil {
		toolName = *call.Name
	}
	input, hasInput := githubJSONValue(call.RawInput)
	for _, phase := range []GithubActionKind{GithubActionKindComment, GithubActionKindCreate} {
		scan.phase = phase
		name := toolName
		kind, isMCP := githubMCPKind(toolName)
		if !isMCP {
			name = call.Title
			kind, isMCP = githubMCPKind(call.Title)
		}
		if isMCP {
			var expected *core.GithubItemKind
			switch githubLastSegment(name) {
			case "create_issue":
				itemKind := core.GithubItemKindIssue
				expected = &itemKind
			case "create_pull_request":
				itemKind := core.GithubItemKindPullRequest
				expected = &itemKind
			}
			var target *githubTarget
			if kind == GithubActionKindComment {
				if item := githubInputTarget(input, hasInput); item != nil {
					target = &githubTarget{item: *item, explicit: true}
				}
			}
			repo := githubInputRepo(input, hasInput)
			if repo == nil && scan.fallback != nil {
				copied := *scan.fallback
				repo = &copied
			}
			var event *core.GithubEventKind
			if eventKind, ok := githubMCPEventKind(toolName); ok {
				event = &eventKind
			} else if eventKind, ok := githubMCPEventKind(call.Title); ok {
				event = &eventKind
			}
			scan.record(kind, target, repo, event, expected)
		} else if !githubMCPRead(toolName) {
			commands := githubInputCommands(call)
			if len(commands) == 0 {
				scan.opaque = true
			}
			for _, command := range commands {
				scan.command(command, nil)
			}
		}
	}
	if scan.opaque {
		for _, url := range scan.outputURLs {
			candidate := OpaqueGithubURLCandidate{Owner: url.item.owner, Repo: url.item.repo, Number: url.item.number}
			if !slices.ContainsFunc(scan.result.Actions, func(action DetectedGithubAction) bool {
				return action.Owner == candidate.Owner && action.Repo == candidate.Repo && action.Number == candidate.Number
			}) && !slices.Contains(scan.result.OpaqueCandidates, candidate) {
				scan.result.OpaqueCandidates = append(scan.result.OpaqueCandidates, candidate)
			}
		}
	}
	return scan.result
}

// asciiLower is Rust's str::to_ascii_lowercase.
func asciiLower(text string) string {
	return strings.Map(func(c rune) rune {
		if 'A' <= c && c <= 'Z' {
			return c + 'a' - 'A'
		}
		return c
	}, text)
}

// asciiUpper is Rust's str::to_ascii_uppercase.
func asciiUpper(text string) string {
	return strings.Map(func(c rune) rune {
		if 'a' <= c && c <= 'z' {
			return c - 'a' + 'A'
		}
		return c
	}, text)
}
