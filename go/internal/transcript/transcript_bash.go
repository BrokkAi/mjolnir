// Shell parsing for tool-call summaries and GitHub action detection, on the
// pure-Go mvdan.cc/sh bash parser. The Rust crate parses with tree-sitter-bash;
// its summaries are what the tests and goldens here keep.

package transcript

import (
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/core"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/pattern"
	"mvdan.cc/sh/v3/syntax"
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

// shellExecutable reads a literal command without running substitutions or
// matching files. A bracket pattern can span several quoted and unquoted parts.
func shellExecutable(word *syntax.Word, source string) (string, bool) {
	raw := wordText(word, source)
	if raw == "" || isDynamicWord(word) {
		return "", false
	}
	// SplitBraces replaces the word's parts when it finds an expansion.
	probe := *word
	if syntax.SplitBraces(&probe) {
		return "", false
	}
	name, ok := shellLiteralText(word, source)
	if !ok || name == "" {
		return "", false
	}
	// Literal escapes can reveal control bytes or a credential that was
	// invisible in the preview. Only the basename becomes a display label.
	if name != raw {
		base := executableBasename(name)
		if strings.ContainsFunc(base, unicode.IsControl) || core.RedactHistorySecrets(base) != base {
			return "", false
		}
	}
	// A home directory can change the parent, but not a literal basename.
	// Never look up a target user on the machine reading the transcript.
	var config *expand.Config
	if strings.HasPrefix(raw, "~") {
		if !strings.Contains(raw, "/") {
			return "", false
		}
		config = &expand.Config{Env: expand.FuncEnviron(func(key string) string {
			if key == "HOME" || strings.HasPrefix(key, "HOME ") {
				return "/"
			}
			return ""
		})}
	}
	glob, err := expand.Pattern(config, word)
	if err != nil || pattern.HasMeta(glob, 0) {
		return "", false
	}
	return name, true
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
