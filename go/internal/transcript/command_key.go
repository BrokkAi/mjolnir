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

// CommandPatternKey only attributes a complete first statement. A later
// statement may be clipped without changing the identity of the first.
func (p *CommandParser) CommandPatternKey(source string) (string, bool) {
	name, ok := p.executable(source, source)
	if !ok {
		return "", false
	}
	return commandBasename(name)
}

// Parse the original syntax because masking a header can consume a closing
// quote. Accept only an executable outside the masked part of the command.
func (p *CommandParser) executable(source, masked string) (string, bool) {
	if p.parser == nil {
		p.parser = syntax.NewParser(syntax.Variant(syntax.LangBash))
	}
	// The clipping marker is display text, never shell source.
	source, clipped := strings.CutSuffix(source, "…")
	file, err := p.parser.Parse(strings.NewReader(source), "")
	if len(file.Stmts) == 0 {
		return "", false
	}
	stmt := file.Stmts[0]
	// A separator at the cut may be only part of an operator such as &&.
	if err != nil || clipped {
		if !stmt.Semicolon.IsValid() || int(stmt.End().Offset()) >= len(source) {
			return "", false
		}
	}
	// Bash accepts an unfinished here-document at EOF. A one-line
	// preview cannot contain the closing line, even in a pipeline.
	for node := range syntax.Preorder(stmt) {
		if r, ok := node.(*syntax.Redirect); ok && (r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc) && !r.ClosePos.IsValid() {
			return "", false
		}
	}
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
	if masked != source {
		// Redacting a leading assignment can move the command word.
		// Require the original word immediately after the masked prefix.
		prefix := core.RedactHistorySecrets(source[:word.Pos().Offset()])
		if !strings.HasPrefix(masked, prefix+wordText(word, source)) {
			return "", false
		}
	}
	return shellExecutable(word, source)
}

func commandBasename(name string) (string, bool) {
	if name == "" || strings.HasSuffix(name, "…") || strings.Contains(name, "[redacted:") {
		return "", false
	}
	base := executableBasename(name)
	// Bare names and POSIX paths carry no evidence of a Windows target.
	if windowsCommandPath(name) {
		base = launcherName(strings.ToLower(base))
	}
	// OneLine collapses whitespace even inside quotes.
	if strings.ContainsFunc(base, unicode.IsSpace) {
		return "", false
	}
	return base, base != ""
}
