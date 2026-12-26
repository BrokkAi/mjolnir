package transcript

import (
	"math"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
// and whether it takes a value. Ambiguous flags (-a, -c, -e, -l, -m, -r, -s,
// --comment) are dispatched by verb so unknown or mismatched forms fail closed.
func ghItemOptionArity(verb, key string) (takesValue, known bool) {
	switch key {
	case "-c":
		switch verb {
		case "view", "review", "develop":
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
		case "close", "lock":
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
	case "-e":
		switch verb {
		case "comment":
			return false, true
		case "diff":
			return true, true
		}
		return false, false
	case "-a":
		return false, verb == "review"
	case "-s":
		return false, verb == "merge"
	case "-l":
		return false, verb == "develop"
	case "-w", "--web", "--comments", "--checkout", "--list", "-d", "--draft", "--delete-branch",
		"--squash", "--rebase", "--merge", "--auto", "--disable-auto", "--admin", "--approve",
		"--request-changes", "--edit-last", "--delete-last", "--create-if-none", "--remove-milestone",
		"--remove-parent", "--remove-type", "--remove-body", "--recurse-submodules", "-f", "--force",
		"--detach", "--watch", "--fail-fast", "--required", "--name-only", "--patch",
		"--allow-escape-sequences", "--undo", "--yes", "--confirm", "--editor", "--help":
		return false, true
	case "-R", "--repo", "--hostname", "--json", "-q", "--jq", "-t", "--template", "-b", "--body", "-F",
		"--body-file", "--attach", "--title", "--add-label", "--remove-label", "--add-assignee",
		"--remove-assignee", "--add-reviewer", "--remove-reviewer", "--add-project", "--remove-project",
		"--add-blocked-by", "--remove-blocked-by", "--add-blocking", "--remove-blocking",
		"--add-sub-issue", "--remove-sub-issue", "--parent", "--type", "--milestone", "--reason",
		"--duplicate-of", "--subject", "-A", "--author-email", "--match-head-commit", "-B", "--base",
		"--branch", "--branch-repo", "-n", "--name", "--worktree", "--exclude", "--color", "-i",
		"--interval":
		return true, true
	}
	return false, false
}

func consumeGhOption(verb string, args []invocationArgument) (ok bool, rest []invocationArgument) {
	arg := args[0].value
	rest = args[1:]
	key, _, eq := strings.Cut(arg, "=")
	shortAttached := len(arg) > 2 && arg[1] != '-' && arg[2] != '='
	if shortAttached {
		key = arg[:2]
	}
	takesValue, known := ghItemOptionArity(verb, key)
	if shortAttached {
		return known && takesValue, rest
	}
	if eq {
		return known, rest
	}
	if !known || !takesValue {
		return known, rest
	}
	if len(rest) == 0 {
		return false, nil
	}
	return true, rest[1:]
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
			ok, rest := consumeGhOption(verb, args)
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
