// Shell parsing for tool-call summaries and GitHub action detection, on the
// pure-Go mvdan.cc/sh bash parser. The Rust crate parses with tree-sitter-bash;
// its summaries are what the tests and goldens here keep.

package transcript

import (
	"strings"

	"mvdan.cc/sh/v3/pattern"
	"mvdan.cc/sh/v3/syntax"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// parseShell parses source as bash. On a syntax error the file holds the
// statements read before it, alongside the error.
func parseShell(source string) (*syntax.File, error) {
	return syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(source), "")
}

// sourceSpan slices source between two parser positions, returning false when
// either position is invalid or out of bounds (which can happen on a partial
// AST returned alongside a syntax error).
func sourceSpan(source string, start, end syntax.Pos) (string, bool) {
	if !start.IsValid() || !end.IsValid() {
		return "", false
	}
	lo, hi := start.Offset(), end.Offset()
	if lo > hi || hi > uint(len(source)) {
		return "", false
	}
	return source[lo:hi], true
}

// wordText is the source text a word spans.
func wordText(word *syntax.Word, source string) string {
	text, _ := sourceSpan(source, word.Pos(), word.End())
	return text
}

// shellExecutable reads a literal command word without expanding it. Check
// unquoted parts before unescaping so quoted and escaped wildcards stay literal.
func shellExecutable(word *syntax.Word, source string) (string, bool) {
	raw := wordText(word, source)
	if raw == "" || strings.HasPrefix(raw, "~") || isDynamicWord(word) {
		return "", false
	}
	// SplitBraces replaces the word's parts when it finds an expansion.
	probe := *word
	if syntax.SplitBraces(&probe) {
		return "", false
	}
	for _, part := range word.Parts {
		if lit, ok := part.(*syntax.Lit); ok && pattern.HasMeta(lit.Value, 0) {
			return "", false
		}
	}
	if core.IsWindowsAbsolute(raw) {
		// Preserve unquoted drive paths before shell unescaping removes separators.
		return raw, true
	}
	name, ok := shellLiteralText(word, source)
	return name, ok && name != ""
}

// isNonCommandBuiltin reports shell builtins that tree-sitter-bash parses as
// dedicated syntax nodes (test_command, unset_command) rather than simple
// commands, so neither summaries nor the GitHub scanner treat them as steps.
func isNonCommandBuiltin(name string) bool {
	return name == "[" || name == "unset"
}

// isDynamicWord is whether a word holds an expansion, so its text is not what
// the program receives.
func isDynamicWord(word *syntax.Word) bool {
	dynamic := false
	syntax.Walk(word, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ArithmExp:
			dynamic = true
		}
		return !dynamic
	})
	return dynamic
}
