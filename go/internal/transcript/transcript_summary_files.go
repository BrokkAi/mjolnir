package transcript

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func summaryFileName(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	switch s {
	case "", "-", ".", "..", "/dev/null", "/dev/stdin", "/dev/stdout", "/dev/stderr", "/dev/tty":
		return "", false
	}
	if len(s) > 4096 || strings.ContainsFunc(s, unicode.IsControl) || strings.Contains(s, "://") || strings.HasPrefix(s, "/dev/fd/") || strings.EqualFold(s, "NUL") {
		return "", false
	}
	if _, secret := redactCommand(s); secret {
		return "", false
	}
	b, ok := core.ProjectFileName(s)
	switch b {
	case "", "-", ".", "..", "*", "**", "?":
		return "", false
	}
	if !ok || utf8.RuneCountInString(b) > 255 || strings.HasSuffix(b, "…") || !balancedFileBraces(b) || strings.ContainsFunc(b, unicode.IsControl) || core.SanitizeTerminalText(b) != b {
		return "", false
	}
	if _, secret := redactCommand(b); secret {
		return "", false
	}
	return b, true
}

var shellFileNameEscaper = strings.NewReplacer(
	" ", `\ `,
	"|", `\|`,
	";", `\;`,
	"&", `\&`,
	"<", `\<`,
	">", `\>`,
	"(", `\(`,
	")", `\)`,
)

func formatShellFileName(base string) string { return shellFileNameEscaper.Replace(base) }

func balancedFileBraces(name string) bool {
	depth := 0
	for _, c := range name {
		switch c {
		case '{':
			depth++
		case '}':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

func formatFileList(files []string, preserveOrder bool) []string {
	if len(files) < 2 {
		return files
	}
	shown := []string{files[0]}
	for _, file := range files[1:] {
		if preserveOrder || file != files[0] {
			shown = append(shown, file)
			break
		}
	}
	if extra := len(files) - len(shown); extra > 0 {
		shown = append(shown, fmt.Sprintf("+%d", extra))
	}
	return shown
}

// Expand one list only. Ranges and products can grow far beyond the input.
func shellWordFileNames(word *syntax.Word, source string) []string {
	probe := syntax.Word{Parts: slices.Clone(word.Parts)}
	if !syntax.SplitBraces(&probe) {
		if name, ok := shellWordFileName(word, source); ok {
			return []string{name}
		}
		return nil
	}
	found := false
	for _, part := range probe.Parts {
		list, ok := part.(*syntax.BraceExp)
		if !ok {
			continue
		}
		if found || list.Sequence || len(list.Elems) < 2 {
			return nil
		}
		found = true
		for _, elem := range list.Elems {
			if len(elem.Parts) == 0 {
				return nil
			}
			for _, item := range elem.Parts {
				if _, nested := item.(*syntax.BraceExp); nested {
					return nil
				}
			}
		}
	}
	var files []string
	for expanded, err := range expand.BracesSeq(nil, &probe) {
		if err != nil {
			return nil
		}
		if name, ok := shellWordFileName(expanded, source); ok {
			files = append(files, name)
		}
	}
	return files
}

func shellWordFileName(word *syntax.Word, source string) (string, bool) {
	var text string
	if !isDynamicWord(word) {
		var ok bool
		text, ok = shellLiteralText(word, source)
		if !ok {
			return "", false
		}
	} else {
		// Only a literal separator after the last expansion guarantees a complete basename.
		var tail strings.Builder
		var visit func([]syntax.WordPart, bool)
		visit = func(parts []syntax.WordPart, quoted bool) {
			for _, part := range parts {
				switch p := part.(type) {
				case *syntax.DblQuoted:
					visit(p.Parts, true)
				case *syntax.Lit:
					if quoted {
						tail.WriteString(unescapeDoubleQuoted(p.Value))
					} else {
						tail.WriteString(unescapeWord(p.Value))
					}
				case *syntax.SglQuoted:
					if s, ok := shellLiteralText(&syntax.Word{Parts: []syntax.WordPart{p}}, source); ok {
						tail.WriteString(s)
					} else {
						tail.Reset()
					}
				default:
					tail.Reset()
				}
			}
		}
		visit(word.Parts, false)
		text = tail.String()
		if windowsCommandPath(wordText(word, source)) {
			text = strings.ReplaceAll(text, `\`, "/")
		}
		if !strings.Contains(text, "/") {
			return "", false
		}
	}
	base, ok := summaryFileName(text)
	return formatShellFileName(base), ok
}

func rawFilePaths(raw json.RawMessage) ([]string, bool) {
	var value any
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return nil, false
	}
	if patch, ok := value.(string); ok {
		return patchPaths(patch), false
	}
	obj, _ := value.(map[string]any)
	for _, key := range []string{"pattern", "query", "url"} {
		if _, ok := obj[key]; ok {
			return nil, true
		}
	}
	for _, key := range []string{"file_path", "filePath", "filepath", "Path", "TargetFile", "AbsolutePath", "notebook_path", "target_path", "targetPath", "filename", "path"} {
		if path, ok := obj[key].(string); ok && strings.TrimSpace(path) != "" {
			return []string{path}, false
		}
	}
	for _, key := range []string{"patch", "input", "body", "diff"} {
		if s, ok := obj[key].(string); ok && strings.Contains(s, "*** ") {
			if paths := patchPaths(s); len(paths) > 0 {
				return paths, false
			}
		}
	}
	return nil, false
}

func patchPaths(patch string) []string {
	patch = strings.TrimSpace(patch)
	headers := []string{"*** Add File: ", "*** Update File: ", "*** Delete File: "}
	if !strings.HasPrefix(patch, "*** Begin Patch") && !slices.ContainsFunc(headers, func(h string) bool { return strings.HasPrefix(patch, h) }) {
		return nil
	}
	headers = append(headers, "*** Move to: ")
	var paths []string
	for line := range strings.SplitSeq(patch, "\n") {
		for _, header := range headers {
			if path, ok := strings.CutPrefix(line, header); ok {
				paths = append(paths, path)
			}
		}
	}
	return paths
}

func looksLikeFilePath(s string, afterVerb bool) bool {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || windowsCommandPath(s) {
		return true
	}
	return !strings.ContainsFunc(s, unicode.IsSpace) && (strings.Contains(s, "/") || afterVerb && strings.ContainsAny(s, `\.`))
}

func filePresentation(title string, kind acp.ToolKind, raw json.RawMessage, locations, diffs []string, previous *core.ToolCallPresentation) core.ToolCallPresentation {
	p := presentationFromTitle(title, kind)
	bounded := p.Source.Text()
	trimmed := strings.TrimSpace(bounded)
	if strings.HasSuffix(trimmed, "?") || kind == acp.ToolKindSearch || kind == acp.ToolKindFetch || kind == acp.ToolKindThink {
		return p
	}
	paths, searchLike := rawFilePaths(raw)
	if searchLike {
		return p
	}
	var label string
	switch kind {
	case acp.ToolKindRead:
		label = "Read"
	case acp.ToolKindEdit:
		label = "Edit"
	case acp.ToolKindMove:
		label = "Move"
	case acp.ToolKindDelete:
		label = "Delete"
	}
	var verb string
	var fallback []string
	if label != "" && looksLikeFilePath(trimmed, false) {
		verb = label
		p.Summary = label
		fallback = []string{trimmed}
	} else {
		var ok bool
		verb, ok = firstMeaningfulToken(bounded)
		if !ok {
			return p
		}
		if rest, ok := strings.CutPrefix(bounded, verb); label != "" && ok && strings.TrimLeftFunc(rest, unicode.IsSpace) != rest && looksLikeFilePath(strings.TrimSpace(rest), true) {
			fallback = []string{strings.TrimSpace(rest)}
		}
	}
	if raw == nil && previous != nil && previous.ToolKind != acp.ToolKindExecute && previous.SourceKind == core.ToolSummarySourceKindRawInput && bounded == verb && strings.HasPrefix(previous.Summary, verb+" ") {
		kept := *previous
		kept.ToolKind = kind
		return kept
	}
	for i, paths := range [][]string{paths, locations, diffs, fallback} {
		var files []string
		var firstPath string
		seen := map[string]bool{}
		for _, path := range paths {
			base, ok := summaryFileName(path)
			if !ok || seen[path] {
				continue
			}
			if len(files) == 0 {
				firstPath = path
			}
			files = append(files, base)
			seen[path] = true
		}
		if len(files) == 0 {
			continue
		}
		if len(files) != 1 || files[0] != verb {
			if bounded == verb {
				p.Source = core.NewPackedText(boundSummarySource(verb + " " + OneLine(core.SanitizeTerminalText(firstPath), commandPreviewLimit)))
			}
			p.Summary = verb + " " + strings.Join(formatFileList(files, false), " ")
			if i == 0 {
				p.SourceKind = core.ToolSummarySourceKindRawInput
			}
		}
		break
	}
	return p
}

func fileRedirects(redirs []*syntax.Redirect, source string) shellCommandToken {
	var token shellCommandToken
	var parts []string
	for _, r := range redirs {
		op := r.Op.String()
		switch r.Op {
		case syntax.DplOut:
			if r.N != nil || isDynamicWord(r.Word) {
				continue
			}
			target, ok := shellLiteralText(r.Word, source)
			if !ok || target == "-" || strings.Trim(target, "0123456789") == "" {
				continue
			}
		case syntax.ClbOut:
			op = ">"
		case syntax.RdrIn, syntax.RdrOut, syntax.AppOut, syntax.RdrInOut, syntax.RdrAll, syntax.AppAll:
		default:
			continue
		}
		name, ok := shellWordFileName(r.Word, source)
		if !ok {
			continue
		}
		if r.N != nil {
			fd := r.N.Value
			if _, err := strconv.Atoi(fd); err != nil {
				continue
			}
			if !(fd == "0" && (op == "<" || op == "<>") || fd == "1" && (op == ">" || op == ">>")) {
				op = fd + op
			}
		}
		if len(parts) == 0 {
			token.start = int(r.Pos().Offset())
		}
		token.end = int(r.End().Offset())
		parts = append(parts, op+" "+name)
		if len(parts) == 2 {
			break
		}
	}
	token.summary = strings.Join(parts, " ")
	return token
}

// Unknown options invalidate the operand list. Their values could otherwise
// be mistaken for files. Long names are space-separated without leading "--".
// Redirect operators (`>`, `<`, etc.) come only from real shell redirections;
// recognized explicit output flags (`-o`/`--output`) keep their `-o` spelling.
type fileOptions struct {
	flags, values, longFlags, longValues string
}

var operandOptions = map[string]fileOptions{
	"rmdir":     {"pv", "", "parents verbose ignore-fail-on-non-empty", ""},
	"gofmt":     {"deslw", "", "", ""},
	"rustfmt":   {"lv", "", "check backup quiet verbose files-with-diff skip-children unstable-features", "edition emit color config-path config file-lines"},
	"cat":       {"AbEenstTuv", "", "number number-nonblank squeeze-blank show-all show-ends show-tabs show-nonprinting", ""},
	"bat":       {"pPnAf", "lLmr", "plain number", "language style theme color paging line-range"},
	"head":      {"qvz", "nc", "quiet silent verbose zero-terminated", "lines bytes"},
	"tail":      {"fFqvz", "ncs", "quiet silent verbose zero-terminated follow retry", "lines bytes sleep-interval pid max-unchanged-stats"},
	"less":      {"FRSXNinQEfK", "xP", "quit-if-one-screen raw-control-chars", ""},
	"more":      {"dfclsu", "n", "", ""},
	"nl":        {"p", "bdfhilnswv", "", ""},
	"tac":       {"br", "s", "before regex", "separator"},
	"wc":        {"clmwL", "", "lines words bytes chars max-line-length", ""},
	"tee":       {"aip", "", "append ignore-interrupts output-error", ""},
	"sort":      {"bcCdfghimMnRrsuVz", "koStT", "numeric-sort reverse unique stable human-numeric-sort version-sort ignore-case", "key output field-separator parallel buffer-size temporary-directory"},
	"uniq":      {"cdiuDz", "fsw", "count repeated unique ignore-case", "skip-fields skip-chars check-chars"},
	"cut":       {"nsz", "bcdf", "complement only-delimited zero-terminated", "bytes characters delimiter fields output-delimiter"},
	"rm":        {"dfiIrvR", "", "force recursive verbose dir interactive", ""},
	"cp":        {"abdfHiLlnpPrRsTuvx", "tS", "archive force interactive no-clobber preserve recursive verbose no-target-directory update", "target-directory suffix"},
	"mv":        {"bfinTuv", "tS", "force interactive no-clobber verbose no-target-directory update", "target-directory suffix"},
	"ln":        {"bdfiLnPrsTv", "tS", "force symbolic relative verbose no-target-directory", "target-directory suffix"},
	"touch":     {"acmh", "drt", "no-create", "date reference time"},
	"stat":      {"LZ", "c", "dereference file-system terse", "format printf"},
	"file":      {"bhiLNz", "Fm", "brief mime mime-type mime-encoding", "separator magic-file"},
	"diff":      {"abBdiNqrstwuyZ", "CIU", "brief recursive unified ignore-all-space", "exclude label"},
	"cmp":       {"bsl", "in", "silent quiet", "bytes ignore-initial"},
	"comm":      {"123z", "", "check-order nocheck-order total", "output-delimiter"},
	"patch":     {"bflNRstuv", "diop", "batch forward reverse silent", "directory input output strip"},
	"unzip":     {"acfjlnopqtuvxZ", "dP", "", ""},
	"gzip":      {"123456789cdfhklLnNqrtv", "S", "stdout decompress force keep quiet recursive test verbose", "suffix"},
	"zstd":      {"0123456789cdfkqlrtv", "oT", "decompress stdout force keep rm quiet test verbose ultra", "output threads"},
	"sha256sum": {"bctwz", "", "binary check text quiet status strict warn zero", ""},
	"shasum":    {"bcptUw", "a", "binary check text quiet status strict warn", "algorithm"},
	"ls":        {"aAbBcCdFfGgGhHiklLmnoNpPqQrRsStuUvxXZ1", "ITw", "all almost-all directory human-readable recursive reverse color", "sort time time-style format"},
	"mkdir":     {"pv", "m", "parents verbose", "mode"},
	"chmod":     {"cfvR", "", "changes quiet silent verbose recursive preserve-root no-preserve-root", "reference"},
	"chown":     {"cfvhRLPH", "", "changes quiet silent verbose recursive dereference no-dereference preserve-root no-preserve-root", "reference from"},
	"bash":      {"euxlpvnfiabhmBCEHPT", "o", "", ""},
	"python":    {"IBuOEsSvqdiPRbx", "WX", "", "check-hash-based-pycs"},
	"node":      {"v", "rC", "test watch inspect inspect-brk no-warnings no-deprecation trace-warnings trace-uncaught enable-source-maps experimental-strip-types experimental-vm-modules", "require import loader env-file conditions max-old-space-size experimental-loader experimental-specifier-resolution input-type"},
	"ruby":      {"wvd", "Ir", "", ""},
	"perl":      {"wTtnp", "IMm", "", ""},
	"php":       {"nq", "dc", "", ""},
	"lua":       {"iv", "l", "", ""},
	"Rscript":   {"v", "", "vanilla verbose no-save no-restore no-init-file no-site-file", ""},
	"grep":      {"EFGPTaciHhIlLnoqrsRUvwxZzby", "efABCmdD", "line-buffered extended-regexp fixed-strings basic-regexp perl-regexp ignore-case invert-match recursive dereference-recursive word-regexp line-regexp count files-with-matches files-without-match line-number with-filename no-filename only-matching quiet silent text null null-data no-messages binary byte-offset no-group-separator color colour", "regexp file include exclude exclude-dir exclude-from binary-files label after-context before-context context max-count directories devices group-separator"},
	"rg":        {"abcFHhiIlLnoNpPqsuUvwxz0S.", "efABCgtTmMdjrE", "files hidden no-mmap no-ignore no-ignore-vcs no-ignore-parent no-ignore-global no-ignore-dot no-ignore-exclude no-ignore-files no-ignore-messages ignore-case case-sensitive smart-case fixed-strings line-number no-line-number with-filename no-filename heading no-heading count count-matches files-with-matches files-without-match only-matching quiet text binary multiline multiline-dotall word-regexp line-regexp invert-match follow pcre2 auto-hybrid-regex json stats vimgrep column byte-offset null null-data trim no-messages no-config no-unicode crlf line-buffered block-buffered search-zip unrestricted pretty passthru", "regexp file after-context before-context context glob iglob type type-not type-add type-clear max-count max-columns max-depth threads replace encoding color colors sort sortr ignore-file engine max-filesize pre pre-glob path-separator regex-size-limit dfa-size-limit"},
	"sed":       {"nErsuz", "efl", "quiet silent regexp-extended posix unbuffered separate null-data sandbox follow-symlinks in-place", "expression file line-length"},
	"awk":       {"bct", "fFvWilE", "traditional posix", "file field-separator assign include load exec"},
	"jq":        {"crRsneSaCMj0", "fL", "compact-output raw-output raw-input slurp null-input exit-status sort-keys monochrome-output color-output join-output tab unbuffered stream seq ascii-output raw-output0", "from-file indent library-path"},
}

// Decode shell literals only for operand parsing. Wrapper commands such
// as ssh and bash -c still need the original argument spelling.
func (a invocationArgument) operandText() string {
	if a.word != nil && a.literal {
		if text, ok := shellLiteralText(a.word, a.source); ok {
			return text
		}
	}
	return a.value
}

func (a invocationArgument) fileNames() []string {
	if a.word != nil {
		return shellWordFileNames(a.word, a.source)
	}
	if b, ok := summaryFileName(a.value); ok {
		return []string{formatShellFileName(b)}
	}
	return nil
}

func invocationFiles(name string, args []invocationArgument) []string {
	if version, ok := strings.CutPrefix(name, "python3."); ok && version != "" && strings.Trim(version, "0123456789") == "" {
		name = "python3"
	}
	script, skip := false, false
	switch name {
	case "batcat":
		name = "bat"
	case "gunzip":
		name = "gzip"
	case "unzstd":
		name = "zstd"
	case "md5sum":
		name = "sha256sum"
	case "sh", "bash", "dash", "zsh":
		name = "bash"
		script = true
	case "python", "python2", "python3", "pypy3":
		name = "python"
		script = true
	case "ruby", "perl", "php", "lua", "Rscript", "node":
		script = true
	case "egrep", "fgrep", "grep":
		name = "grep"
		skip = true
	case "awk", "gawk", "mawk", "nawk":
		name = "awk"
		skip = true
	case "rg", "jq", "sed", "chmod", "chown":
		skip = true
	}
	opts, ok := operandOptions[name]
	if !ok {
		return nil
	}
	// Redaction can remove options or separators and invalidate the grammar.
	for _, a := range args {
		if _, secret := redactCommand(a.value); secret {
			return nil
		}
	}
	hasOutputOption := name == "sort" || name == "zstd" || name == "patch"
	var outputFile string
	recordOutput := func(attached bool, arg invocationArgument, attachedVal string, nextIdx int) {
		outputFile = ""
		if !attached {
			if nextIdx < len(args) {
				if names := args[nextIdx].fileNames(); len(names) == 1 {
					outputFile = names[0]
				}
			}
			return
		}
		if arg.literal {
			if base, ok := summaryFileName(attachedVal); ok {
				outputFile = formatShellFileName(base)
			}
		} else if arg.word != nil {
			if file, ok := shellWordFileName(arg.word, arg.source); ok {
				outputFile = file
			}
		}
	}
	var positional []invocationArgument
	options := true
	for i := 0; i < len(args); i++ {
		a := args[i]
		v := a.operandText()
		if options && v == "--" {
			options = false
			continue
		}
		if options && name == "bash" && strings.HasPrefix(v, "+") {
			if v != "+o" {
				return nil
			}
			i++
			continue
		}
		if options && strings.HasPrefix(v, "--") {
			key, val, attached := strings.Cut(v[2:], "=")
			switch key {
			case "reference", "regexp", "file", "files", "expression", "from-file":
				skip = false
			}
			switch {
			case name == "jq" && slices.Contains([]string{"arg", "argjson", "slurpfile", "rawfile", "argfile"}, key):
				i++
				if !attached {
					i++
				}
			case slices.Contains(strings.Fields(opts.longValues), key):
				if !attached {
					i++
				}
				if hasOutputOption && key == "output" {
					recordOutput(attached, a, val, i)
				}
			case slices.Contains(strings.Fields(opts.longFlags), key):
			default:
				return nil
			}
			continue
		}
		if options && (name == "head" || name == "tail" || name == "grep") && len(v) > 1 && (v[0] == '-' || v[0] == '+' && name != "grep") && strings.Trim(v[1:], "0123456789") == "" {
			continue
		}
		if options && len(v) > 1 && v[0] == '-' {
			if name == "chmod" && skip && strings.Trim(v[1:], "rwxXstugoa,=+-") == "" {
				skip = false
				continue
			}
			for j := 1; j < len(v); j++ {
				flag := v[j]
				if name == "sed" && flag == 'i' {
					// GNU takes an attached suffix; BSD requires a separate argument.
					// When a bare -i is followed by a dot-prefixed non-path token and
					// at least one more argument, consume it regardless of -e/-f order
					// so BSD extensions are not shown as files (preferring omission over
					// mislabeling a suffix, consistent with unknown-option handling).
					if j+1 == len(v) && i+1 < len(args) {
						next := args[i+1].operandText()
						isSuffix := next == "" || (strings.HasPrefix(next, ".") && next != "." && next != ".." && !strings.ContainsAny(next, `/\`) && i+2 < len(args))
						if isSuffix {
							i++
						}
					}
					break
				}
				if strings.IndexByte(opts.flags, flag) >= 0 {
					continue
				}
				if strings.IndexByte(opts.values, flag) < 0 {
					return nil
				}
				if flag == 'E' && name == "awk" || flag == 'f' && (name == "jq" || name == "awk") || (flag == 'e' || flag == 'f') && (name == "grep" || name == "rg" || name == "sed") {
					skip = false
				}
				attached := j+1 < len(v)
				if !attached {
					i++
				}
				if hasOutputOption && flag == 'o' {
					recordOutput(attached, a, v[j+1:], i)
				}
				break
			}
			continue
		}
		if script {
			if v == "-" {
				return nil
			}
			files := a.fileNames()
			return files[:min(len(files), 1)]
		}
		positional = append(positional, a)
	}
	// An explicit pattern option may follow the first file.
	if skip && len(positional) > 0 {
		positional = positional[1:]
	}
	var files []string
	for _, a := range positional {
		if name == "awk" {
			if key, _, ok := strings.Cut(a.operandText(), "="); ok && syntax.ValidName(key) {
				continue
			}
		}
		files = append(files, a.fileNames()...)
	}
	preserveOrder := false
	switch name {
	case "cp", "mv", "ln", "diff", "cmp", "comm":
		preserveOrder = true
	}
	out := formatFileList(files, preserveOrder)
	if outputFile != "" {
		out = append([]string{"-o", outputFile}, out...)
	}
	return out
}
