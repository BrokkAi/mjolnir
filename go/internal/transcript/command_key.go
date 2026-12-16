package transcript

import (
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"mvdan.cc/sh/v3/syntax"
)

// CommandPatternKey reports the first literal command visible in a redacted
// preview. It never interprets arguments or looks through a wrapper.
func CommandPatternKey(source string) (string, bool) {
	// Stop at the command word. Clipping a later argument can leave the
	// statement incomplete without obscuring the command itself.
	var word *syntax.Word
	for candidate, err := range syntax.NewParser(syntax.Variant(syntax.LangBash)).WordsSeq(strings.NewReader(source)) {
		if err != nil {
			return "", false
		}
		raw := wordText(candidate, source)
		if key, _, found := strings.Cut(raw, "="); found && syntax.ValidName(strings.TrimSuffix(key, "+")) {
			continue
		}
		word = candidate
		break
	}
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
