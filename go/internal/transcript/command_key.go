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
			words = skipOptions(words, name)
			if len(words) == 0 {
				return name, true
			}
			continue
		case "git", "gh", "go", "go-dev", "cargo", "docker", "podman", "kubectl", "npm", "pnpm", "yarn", "uv", "pip", "mj", "aws", "gcloud", "az", "systemctl", "mise", "nix", "brew", "apt", "apt-get", "helm", "terraform", "jj", "hg":
			rest := skipOptions(words, name)
			if len(rest) > 0 && subcommand.MatchString(rest[0]) {
				return name + " " + rest[0], true
			}
		}
		return name, true
	}
	return "", false
}

func skipOptions(words []string, name string) []string {
	for len(words) > 0 {
		flag := words[0]
		// Redaction may replace the option together with its argument.
		if flag == "[redacted:credential]" {
			words = words[1:]
			continue
		}
		if !strings.HasPrefix(flag, "-") {
			break
		}
		words = words[1:]
		if flag == "--" {
			break
		}
		// Only look through known options. In particular, command -v and
		// command -V inspect a name without executing it.
		if strings.HasPrefix(flag, "--") && strings.Contains(flag, "=") {
			continue
		}
		switch name + " " + flag {
		case "command -p", "sudo -n", "sudo -E", "sudo -H", "env -i", "time -p",
			"git -p", "git -P", "git --no-pager", "git --paginate", "git --no-optional-locks":
			continue
		case "sudo -u", "sudo -g", "sudo -C", "sudo -p", "sudo -h", "sudo -D", "sudo -R", "sudo -T",
			"sudo --user", "sudo --group", "sudo --chdir", "env -u", "env -C", "env --unset", "env --chdir",
			"nice -n", "nice --adjustment", "time -f", "time -o",
			"git -C", "git -c", "git --git-dir", "git --work-tree", "git --namespace",
			"gh -R", "gh --repo", "go -C", "go-dev -C", "aws --profile", "aws --region",
			"docker --context", "docker -c", "docker --config", "docker -H", "docker --host",
			"kubectl -n", "kubectl --namespace", "kubectl --context", "kubectl --kubeconfig":
			if len(words) > 0 {
				words = words[1:]
			}
		default:
			return nil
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
					text, ok := shellLiteralText(arg, source)
					if !ok {
						text = wordText(arg, source)
					}
					words = append(words, text)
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
