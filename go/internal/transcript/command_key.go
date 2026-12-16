package transcript

import (
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"mvdan.cc/sh/v3/syntax"
)

// CommandPatternKey reports the first literal executable visible in a saved
// preview. Wrappers keep their own names. Ignore the arguments, which can
// end in the middle of a quoted word when the preview is clipped.
func CommandPatternKey(source string) (string, bool) {
	for word, err := range syntax.NewParser(syntax.Variant(syntax.LangBash)).WordsSeq(strings.NewReader(source)) {
		if err != nil {
			return "", false
		}
		// The statement grammar distinguishes assignments and reserved
		// words from ordinary command names such as ./build=debug.
		raw := wordText(word, source)
		file, err := parseShell(raw)
		if err != nil || len(file.Stmts) != 1 {
			return "", false
		}
		call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
		if !ok {
			return "", false
		}
		if len(call.Args) == 0 {
			continue
		}
		if isDynamicWord(word) {
			return "", false
		}
		for _, part := range word.Parts {
			if lit, ok := part.(*syntax.Lit); ok && strings.ContainsAny(lit.Value, "*?[{~") {
				return "", false
			}
		}
		name, ok := shellLiteralText(word, source)
		if core.IsWindowsAbsolute(raw) {
			name = raw
		}
		if !ok || strings.HasSuffix(name, "…") || strings.Contains(name, "[redacted:") {
			return "", false
		}
		name = executableBasename(name)
		// OneLine collapses whitespace even inside quotes.
		if strings.ContainsFunc(name, unicode.IsSpace) {
			return "", false
		}
		// Keep case-sensitive command names distinct. Windows launcher
		// suffixes identify names that can be folded.
		if lower := strings.ToLower(name); launcherName(lower) != lower {
			name = launcherName(lower)
		}
		return name, name != ""
	}
	return "", false
}
