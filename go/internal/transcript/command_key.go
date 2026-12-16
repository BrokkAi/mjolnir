package transcript

import (
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"mvdan.cc/sh/v3/syntax"
)

// CommandPatternKey reports the first literal command visible in a redacted
// preview. It never interprets arguments or looks through a wrapper.
func CommandPatternKey(source string) (string, bool) {
	file, _ := parseShell(source)
	if file == nil {
		return "", false
	}
	var word *syntax.Word
	syntax.Walk(file, func(node syntax.Node) bool {
		if word != nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.FuncDecl:
			return false
		case *syntax.CallExpr:
			if len(n.Args) != 0 {
				word = n.Args[0]
			}
			return false
		}
		return true
	})
	if word == nil || isDynamicWord(word) {
		return "", false
	}
	name, ok := shellLiteralText(word, source)
	if raw := wordText(word, source); core.IsWindowsAbsolute(raw) {
		// Backslashes in an unquoted drive path are separators.
		name = raw
	}
	if !ok || strings.HasSuffix(name, "…") || strings.Contains(name, "[redacted:") {
		return "", false
	}
	name = launcherName(strings.ToLower(executableBasename(name)))
	return name, name != ""
}
