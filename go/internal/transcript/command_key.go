package transcript

import (
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

var subcommand = regexp.MustCompile("^[a-zA-Z][a-zA-Z0-9_-]*$")

// CommandPatternKey extracts a best-effort group from a bounded, redacted preview.
func CommandPatternKey(source string) (string, bool) {
	if script, ok := wrappedShellScript(source); ok {
		source = script
	} else if prefix, cut := strings.CutSuffix(source, "…"); cut {
		// OneLine can remove the closing quote of a Codex shell wrapper.
		for _, quote := range []string{"'", `"`} {
			if script, ok := wrappedShellScript(prefix + quote); ok {
				source = script
				break
			}
		}
	}
	words := previewWords(source)
	for len(words) > 0 {
		word := words[0]
		words = words[1:]
		if key, _, ok := strings.Cut(word.value, "="); ok && key != "" {
			continue
		}
		name, ok := normalizeCommandName(word.value)
		if !ok || !word.literal {
			return "", false
		}
		name = strings.ToLower(executableBasename(name))
		switch name {
		case "env", "time", "command", "nohup", "nice", "sudo":
			words = skipOptions(words, name)
			if len(words) == 0 {
				return name, true
			}
			continue
		case "git", "gh", "go", "go-dev", "cargo", "docker", "podman", "kubectl", "npm", "pnpm", "yarn", "uv", "pip", "mj", "aws", "gcloud", "az", "systemctl", "mise", "nix", "brew", "apt", "apt-get", "helm", "terraform", "jj", "hg":
			rest := skipOptions(words, name)
			if len(rest) > 0 && rest[0].literal && subcommand.MatchString(rest[0].value) {
				return name + " " + rest[0].value, true
			}
		}
		return name, true
	}
	return "", false
}

func skipOptions(words []invocationArgument, name string) []invocationArgument {
	if name == "go-dev" {
		name = "go"
	}
	for len(words) > 0 && words[0].literal {
		flag := words[0].value
		if flag == "--" {
			return words[1:]
		}
		// Redaction may replace the option together with its argument.
		if flag == "[redacted:credential]" {
			words = words[1:]
			continue
		}
		if !strings.HasPrefix(flag, "-") {
			break
		}
		n, ok := knownOptionArguments(name, nil, words, 0)
		if !ok {
			return nil
		}
		words = words[n:]
	}
	return words
}

func previewWords(source string) []invocationArgument {
	// OneLine can cut off a quote. Keep the parsed prefix when available.
	file, err := parseShell(source)
	var words []invocationArgument
	if file != nil {
		syntax.Walk(file, func(n syntax.Node) bool {
			if len(words) > 0 {
				return false
			}
			if call, ok := n.(*syntax.CallExpr); ok {
				for _, arg := range call.Args {
					text, ok := shellLiteralText(arg, source)
					if !ok {
						text = wordText(arg, source)
					}
					words = append(words, invocationArgument{value: text, literal: ok && !isDynamicWord(arg)})
				}
				return false
			}
			return true
		})
	}
	if len(words) == 0 && err != nil {
		if end := strings.IndexAny(source, ";|&"); end >= 0 {
			source = source[:end]
		}
		for _, word := range strings.Fields(source) {
			words = append(words, invocationArgument{value: stripMatchingQuotes(word), literal: !strings.ContainsAny(word, "$`")})
		}
	}
	return words
}
