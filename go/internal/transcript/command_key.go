package transcript

import (
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"mvdan.cc/sh/v3/syntax"
)

// CommandParser reuses the shell parser within a single history query.
type CommandParser struct {
	parser *syntax.Parser
}

// CommandPatternKey stops at the first complete command name. Later argv
// entries in retained previews need not be valid shell syntax.
func (p *CommandParser) CommandPatternKey(source string) (string, bool) {
	if p.parser == nil {
		p.parser = syntax.NewParser(syntax.Variant(syntax.LangBash))
	}
	// OneLine separates words with spaces, including inside quoted paths.
	// Let the shell grammar decide when a prefix contains a complete call.
	for end := 0; end <= len(source); end++ {
		if end < len(source) && source[end] != ' ' {
			continue
		}
		// Include the separator so the parser can distinguish an escaped
		// space inside a path from the space after the executable.
		file, err := p.parser.Parse(strings.NewReader(source[:min(end+1, len(source))]), "")
		if len(file.Stmts) == 0 {
			if err != nil && !syntax.IsIncomplete(err) {
				break
			}
			continue
		}
		stmt := file.Stmts[0]
		for {
			binary, ok := stmt.Cmd.(*syntax.BinaryCmd)
			if !ok {
				break
			}
			stmt = binary.X
		}
		if call, ok := stmt.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			if int(call.Args[0].End().Offset()) > end {
				continue
			}
			return executableWord(call.Args[0], source)
		}
		if stmt.Semicolon.IsValid() || len(file.Stmts) > 1 {
			break
		}
	}
	return "", false
}

func executableWord(word *syntax.Word, source string) (string, bool) {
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
	// Bare names and POSIX paths carry no evidence of a Windows target.
	if core.IsWindowsAbsolute(name) {
		base, _ = core.ProjectFileName(name)
		base = launcherName(strings.ToLower(base))
	}
	// OneLine collapses whitespace even inside quotes.
	if strings.ContainsFunc(base, unicode.IsSpace) {
		return "", false
	}
	return base, base != ""
}
