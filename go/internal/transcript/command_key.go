package transcript

import (
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"mvdan.cc/sh/v3/syntax"
)

// CommandPatternKey reports the first literal executable visible in a saved
// preview. Wrappers keep their own names and arguments stay uninterpreted.
func CommandPatternKey(source string) (string, bool) {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	if strings.HasSuffix(source, "…") {
		// The preview may end inside a quoted argument. Only accept a
		// command word whose entire source span was actually recorded.
		syntax.RecoverErrors(len(source))(parser)
	}
	file, _ := parser.Parse(strings.NewReader(source), "")
	if len(file.Stmts) == 0 {
		return "", false
	}
	stmt := file.Stmts[0]
	for {
		binary, ok := stmt.Cmd.(*syntax.BinaryCmd)
		if !ok {
			break
		}
		stmt = binary.X
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return "", false
	}
	word := call.Args[0]
	raw := wordText(word, source)
	if raw == "" || isDynamicWord(word) {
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
	base := executableBasename(name)
	// OneLine collapses whitespace even inside quotes.
	if strings.ContainsFunc(base, unicode.IsSpace) {
		return "", false
	}
	// Bare names and POSIX paths carry no evidence of a Windows target.
	if core.IsWindowsAbsolute(name) {
		base = launcherName(strings.ToLower(base))
	}
	return base, base != ""
}
