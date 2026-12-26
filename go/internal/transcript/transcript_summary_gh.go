package transcript

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"mvdan.cc/sh/v3/syntax"
)

func ghItemVerb(verb string) bool {
	switch verb {
	case "view", "comment", "edit", "close", "reopen", "merge", "review", "checks", "diff", "checkout",
		"ready", "revert", "update-branch", "develop", "pin", "unpin", "lock", "unlock", "transfer",
		"delete":
		return true
	}
	return false
}

// ghItemOptionArity reports whether a gh issue/pr subcommand option is known
// and whether it takes a value. Ambiguous flags (-a, -c, -m, -r, --comment)
// are dispatched by verb so unknown or mismatched forms fail closed.
func ghItemOptionArity(verb, key string) (takesValue, known bool) {
	if verb == "create" {
		switch key {
		case "--draft", "-d", "--web", "-w", "--fill", "-f", "--fill-first", "--fill-verbose",
			"--no-maintainer-edit", "--editor", "-e", "--dry-run":
			return false, true
		case "--title", "-t", "-R", "--repo", "--hostname", "-b", "--body", "-F", "--body-file", "-a",
			"--assignee", "-l", "--label", "-m", "--milestone", "-r", "--reviewer", "-B", "--base", "-H",
			"--head", "-T", "--template", "-p", "--project", "--recover":
			return true, true
		}
		return false, false
	}
	switch key {
	case "-c":
		switch verb {
		case "view", "review":
			return false, true
		case "close", "reopen":
			return true, true
		}
		return false, false
	case "--comment":
		switch verb {
		case "review":
			return false, true
		case "close", "reopen":
			return true, true
		}
		return false, false
	case "-r":
		switch verb {
		case "review", "merge":
			return false, true
		case "close", "edit":
			return true, true
		}
		return false, false
	case "-m":
		switch verb {
		case "merge":
			return false, true
		case "edit":
			return true, true
		}
		return false, false
	case "-a":
		switch verb {
		case "review":
			return false, true
		case "edit":
			return true, true
		}
		return false, false
	case "-s":
		return false, verb == "merge"
	case "-w", "--web", "--comments", "-d", "--draft", "--delete-branch", "--squash", "--rebase",
		"--merge", "--auto", "--disable-auto", "--admin", "--approve", "--request-changes",
		"--edit-last", "--create-if-none", "--remove-milestone", "--remove-body", "--recurse-submodules",
		"-f", "--force", "--detach", "--watch", "--fail-fast", "--required", "--name-only", "--patch",
		"--undo", "--yes", "--confirm", "-e", "--editor":
		return false, true
	case "-R", "--repo", "--hostname", "--json", "-q", "--jq", "-t", "--template", "-b", "--body", "-F",
		"--body-file", "--title", "--add-label", "--remove-label", "--add-assignee", "--remove-assignee",
		"--add-reviewer", "--remove-reviewer", "--add-project", "--remove-project", "--milestone",
		"--reason", "--subject", "--author-email", "--match-head-commit", "-B", "--base", "--branch",
		"--checkout-repo", "--name", "--issue-repo", "--color", "-i", "--interval", "--repo-name",
		"--destination-repo":
		return true, true
	}
	return false, false
}

func consumeGhOption(verb string, args []invocationArgument) (key, value string, valueLiteral, hasValue, ok bool, rest []invocationArgument) {
	arg := args[0].value
	rest = args[1:]
	key, value, attached := strings.Cut(arg, "=")
	if len(arg) > 2 && arg[1] != '-' && arg[2] != '=' {
		key, value, attached = arg[:2], arg[2:], true
	}
	takesValue, known := ghItemOptionArity(verb, key)
	if attached {
		return key, value, true, true, known && takesValue, rest
	}
	if !known || !takesValue {
		return key, "", false, false, known, rest
	}
	if len(rest) == 0 {
		return
	}
	return key, rest[0].value, rest[0].literal, true, true, rest[1:]
}

// Never guess whether an unfamiliar option consumes the next number.
func ghItemTargetFromArgs(verb string, args []invocationArgument) (uint64, bool) {
	for len(args) > 0 && args[0].literal {
		arg := args[0].value
		if arg == "--" {
			if len(args) < 2 || !args[1].literal {
				return 0, false
			}
			arg = args[1].value
		} else if strings.HasPrefix(arg, "-") {
			_, _, _, _, ok, rest := consumeGhOption(verb, args)
			if !ok {
				return 0, false
			}
			args = rest
			continue
		}
		if ref, ok := core.ParseGithubSubscribeTarget(arg); ok && ref.Number > 0 && ref.Number <= math.MaxInt64 {
			return ref.Number, true
		}
		break
	}
	return 0, false
}

// ghViewOutputFormatted reports whether a `gh issue|pr view` command uses
// --jq/-q or --template/-t, whose transformed output may not represent the
// item's own title or number.
func ghViewOutputFormatted(args []invocationArgument) bool {
	for len(args) > 0 {
		if !args[0].literal {
			return true
		}
		arg := args[0].value
		if arg == "--" {
			break
		}
		if !strings.HasPrefix(arg, "-") {
			args = args[1:]
			continue
		}
		key, _, _, _, ok, rest := consumeGhOption("view", args)
		if !ok || key == "-q" || key == "--jq" || key == "-t" || key == "--template" {
			return true
		}
		args = rest
	}
	return false
}

func ghCreateTitle(args []invocationArgument) string {
	var title string
	for len(args) > 0 {
		if !args[0].literal || !strings.HasPrefix(args[0].value, "-") {
			return ""
		}
		if args[0].value == "--" {
			break
		}
		key, value, literal, _, ok, rest := consumeGhOption("create", args)
		if !ok {
			return ""
		}
		if key == "--title" || key == "-t" {
			title = ""
			if literal {
				title = value
			}
		}
		args = rest
	}
	return title
}

func ghSingleItemCommand(source toolSummarySource) (kind, verb string, argvNumber uint64, argvTitle string, ok bool) {
	var args []invocationArgument
	switch src := displaySource(source).(type) {
	case toolSummarySourceShell:
		if !strings.Contains(src.script, "gh") {
			return
		}
		script := src.script
		if inner, wrapped := wrappedShellScript(boundSummarySource(script)); wrapped {
			script = inner
		}
		file, err := parseShell(script)
		if err != nil || len(file.Stmts) != 1 {
			return
		}
		stmt := file.Stmts[0]
		cmd, simple := stmt.Cmd.(*syntax.CallExpr)
		if !simple || len(cmd.Assigns) != 0 || stmt.Negated || stmt.Background || stmt.Coprocess || len(stmt.Redirs) != 0 {
			return
		}
		for _, word := range cmd.Args {
			value, literal := shellLiteralText(word, script)
			literal = literal && !isDynamicWord(word)
			args = append(args, invocationArgument{value: value, literal: literal})
		}
	case toolSummarySourceArgv:
		for _, word := range src.words {
			args = append(args, invocationArgument{value: word, literal: true})
		}
	}
	if len(args) < 3 || !args[0].literal || executableBasename(args[0].value) != "gh" {
		return
	}
	args = args[1:]
	for _, dest := range []*string{&kind, &verb} {
		for len(args) > 0 && args[0].literal && strings.HasPrefix(args[0].value, "-") {
			n, known := knownOptionArguments("gh", nil, args, 0)
			if !known {
				return
			}
			args = args[n:]
		}
		if len(args) == 0 || !args[0].literal {
			return
		}
		*dest = args[0].value
		args = args[1:]
	}
	if kind != "issue" && kind != "pr" {
		return
	}
	switch verb {
	case "view":
		if ghViewOutputFormatted(args) {
			return
		}
		argvNumber, _ = ghItemTargetFromArgs(verb, args)
	case "create":
		argvTitle = ghCreateTitle(args)
	default:
		return
	}
	ok = true
	return
}

func ghJSONNumber(value any) uint64 {
	n, _ := value.(float64)
	if n >= 1 && n == math.Trunc(n) && n < 1<<63 {
		return uint64(n)
	}
	return 0
}

func ghOutputTexts(call *acp.ToolCall, terminalOutputs []core.TerminalOutputRecord) []string {
	var texts []string
	var raw any
	if json.Unmarshal(call.RawOutput, &raw) == nil {
		switch v := raw.(type) {
		case string:
			texts = append(texts, boundSummarySource(v))
		case map[string]any:
			for _, key := range []string{"stdout", "output", "text"} {
				if s, ok := v[key].(string); ok {
					texts = append(texts, boundSummarySource(s))
				}
			}
			texts = append(texts, boundSummarySource(string(call.RawOutput)))
		}
	}
	for _, s := range callContentTexts(call.Content) {
		texts = append(texts, boundSummarySource(s))
	}
	for _, record := range terminalOutputs {
		if !record.Truncated && (record.ExitCode == nil || *record.ExitCode == 0) && record.Signal == nil {
			texts = append(texts, boundSummarySource(record.Output.Text()))
		}
	}
	return texts
}

func ghViewResult(text string) (number uint64, title string) {
	var obj map[string]any
	if json.Unmarshal([]byte(text), &obj) == nil {
		title, _ = obj["title"].(string)
		return ghJSONNumber(obj["number"]), title
	}
	for i, line := range strings.SplitN(text, "\n", 41) {
		if i == 40 || strings.TrimSpace(line) == "--" {
			break
		}
		key, value, _ := strings.Cut(line, ":\t")
		switch key {
		case "title":
			title = strings.TrimSpace(value)
		case "number":
			if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 63); err == nil {
				number = n
			}
		}
	}
	return
}

func ghCreatedNumber(text, kind string) uint64 {
	if json.Valid([]byte(text)) {
		return 0
	}
	path := "issues"
	if kind == "pr" {
		path = "pull"
	}
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "https://github.com/") {
			continue
		}
		ref, ok := core.ParseGithubSubscribeTarget(line)
		if ok && ref.Number <= math.MaxInt64 && ref.Text == line && strings.HasSuffix(line, "/"+path+"/"+strconv.FormatUint(ref.Number, 10)) {
			return ref.Number
		}
	}
	return 0
}

func ghExecuteOutputPresentation(call *acp.ToolCall, terminalOutputs []core.TerminalOutputRecord, source toolSummarySource, sourceKind core.ToolSummarySourceKind, kind acp.ToolKind, fallbackTitle string) (core.ToolCallPresentation, bool) {
	var empty core.ToolCallPresentation
	if kind != acp.ToolKindExecute || ToolOutputIsError(call, terminalOutputs) || (call.RawOutput == nil && len(call.Content) == 0 && len(terminalOutputs) == 0) {
		return empty, false
	}
	itemKind, verb, argvNumber, argvTitle, ok := ghSingleItemCommand(source)
	if !ok {
		return empty, false
	}
	for _, text := range ghOutputTexts(call, terminalOutputs) {
		var number uint64
		var title string
		if verb == "view" {
			number, title = ghViewResult(text)
			if argvNumber != 0 {
				if number != 0 && number != argvNumber {
					continue
				}
				number = argvNumber
			}
		} else {
			number = ghCreatedNumber(text, itemKind)
			title = argvTitle
		}
		title = safeLabel(title, 80)
		if number == 0 || (argvNumber != 0 && title == "") {
			continue
		}
		summary := fmt.Sprintf("gh %s %s %s", itemKind, verb, core.FormatGithubItemTitle(nil, number, title, 80))
		if _, secret := redactCommand(summary); secret {
			return empty, false
		}
		p := presentationFromSource(source, sourceKind, kind, fallbackTitle)
		p.Summary = OneLine(summary, commandPreviewLimit)
		p.SourceKind = core.ToolSummarySourceKindRawOutput
		return p, true
	}
	return empty, false
}
