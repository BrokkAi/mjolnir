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
	}
	words := previewWords(source)
	for len(words) > 0 {
		word := words[0]
		words = words[1:]
		if key, _, ok := strings.Cut(word, "="); ok && key != "" {
			continue
		}
		name, ok := normalizeCommandName(word)
		if !ok {
			return "", false
		}
		name = strings.ToLower(executableBasename(name))
		switch name {
		case "env", "time", "command", "nohup", "nice", "sudo":
			words = skipOptions(words, true)
			continue
		case "git", "gh", "go", "go-dev", "cargo", "docker", "podman", "kubectl", "npm", "pnpm", "yarn", "uv", "pip", "mj", "aws", "gcloud", "az", "systemctl", "mise", "nix", "brew", "apt", "apt-get", "helm", "terraform", "jj", "hg":
			rest := skipOptions(words, false)
			if len(rest) > 0 && subcommand.MatchString(rest[0]) {
				return name + " " + rest[0], true
			}
		}
		return name, true
	}
	return "", false
}

func skipOptions(words []string, wrapper bool) []string {
	for len(words) > 0 && strings.HasPrefix(words[0], "-") {
		flag := words[0]
		words = words[1:]
		if flag == "--" {
			break
		}
		value := flag == "-C" || flag == "-n" || (wrapper && flag == "-u")
		if !wrapper {
			switch flag {
			case "-f", "-p", "--namespace", "--context", "--config":
				value = true
			}
		}
		if value && len(words) > 0 {
			words = words[1:]
		}
	}
	return words
}

func previewWords(source string) []string {
	// OneLine can cut off a quote. Keep the parsed prefix when available.
	file, err := parseShell(source)
	var words []string
	if file != nil {
		syntax.Walk(file, func(n syntax.Node) bool {
			if len(words) > 0 {
				return false
			}
			if call, ok := n.(*syntax.CallExpr); ok {
				for _, arg := range call.Args {
					words = append(words, wordText(arg, source))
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
		return strings.Fields(source)
	}
	return words
}
