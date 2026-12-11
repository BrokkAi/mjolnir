// Command l10ncheck keeps the translation catalogs in step with the source.
//
// A message Mjolnir shows a person is a constant of type l10n.Text
// (go/internal/l10n). This command type-checks the module for Linux, macOS
// and Windows, collects every such constant, and compares the result with
// go/internal/l10n/catalogs: source.json lists every message and the files
// that use it, and each other file is one language's translations of exactly
// those messages.
//
// Usage, from the repository root:
//
//	go -C go/scripts/l10ncheck run . ../..           fail if anything is out of step
//	go -C go/scripts/l10ncheck run . -update ../..   rewrite the catalogs
//
// While converting some packages, -only checks just those, on Linux, in a
// fraction of the time (give -only before the directory):
//
//	go -C go/scripts/l10ncheck run . -only internal/cli,internal/setup -update ../..
//
// A partial run reads and writes only the files of the packages it loaded:
// messages used elsewhere, and in the files of those packages another
// operating system builds, are left as source.json has them. It does not
// verify the drawing table or unused opt-outs. The full run is what CI does.
//
// -update rewrites source.json, adds each new message to every language with
// an empty translation, and removes messages the source no longer has. The
// tests of go/internal/l10n then fail until the empty translations are filled
// in.
//
// It also reports, in either mode:
//
//   - an l10n.Text converted from something that is not a constant, which
//     would be a message no catalog can hold;
//   - a message that is counted in one place (l10n.Count) and plain in
//     another, or counted with two different plurals;
//   - an l10n.F or l10n.Count call whose arguments do not match its format;
//   - forgotten text: a plain string constant a person reads, passed to a
//     call that draws it (the table in drawing.go) in the translated
//     packages. A line that must stay so ends with `//l10n:ignore <why>`.
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	l10nPackage = "github.com/BrokkAi/mjolnir/go/internal/l10n"
	// contextSeparator joins a context and a message, as l10n.Tc does.
	contextSeparator = "\x04"
	catalogDir       = "internal/l10n/catalogs"
	sourceFile       = "source.json"
)

// entry is one message of the source.
type entry struct {
	// counted is whether the message is the singular of an l10n.Count call,
	// and other is that call's plural.
	counted bool
	other   string
	files   map[string]bool
	// plain is whether the message is also used outside l10n.Count.
	plain bool
}

type collector struct {
	module   string
	entries  map[string]*entry
	problems map[string]bool
	// optOuts is each //l10n:ignore comment, by file and line, and whether
	// it excused a literal on some platform.
	optOuts map[string]*bool
	// typed is each package's types as first loaded, which the drawing
	// table is checked against.
	typed map[string]*types.Package
	// loaded is the module-relative path of every file this run read; a
	// partial run changes the catalogs only for these.
	loaded map[string]bool
	// strict also checks the text of the command line (internal/cli).
	strict bool
}

func main() {
	update := flag.Bool("update", false, "rewrite the catalogs instead of reporting differences")
	only := flag.String("only", "", "comma-separated package directories (relative to the module) to check alone, on Linux")
	strict := flag.Bool("strict", false, "also report text the command line (internal/cli) prints or returns untranslated")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: l10ncheck [-update] <module directory>")
		os.Exit(2)
	}
	module, err := filepath.Abs(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	c := &collector{
		module: module, entries: map[string]*entry{}, problems: map[string]bool{},
		optOuts: map[string]*bool{}, typed: map[string]*types.Package{}, loaded: map[string]bool{}, strict: *strict,
	}
	partial := *only != ""
	if partial {
		var patterns []string
		for _, directory := range strings.Split(*only, ",") {
			directory = strings.Trim(strings.TrimSpace(directory), "/")
			patterns = append(patterns, "./"+directory)
		}
		if err := c.load("linux", patterns...); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	} else {
		for _, goos := range []string{"linux", "darwin", "windows"} {
			if err := c.load(goos, "./..."); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		}
		c.verifyDrawing()
		c.unusedOptOuts()
	}
	for key, e := range c.entries {
		if e.counted && e.plain {
			c.problems[fmt.Sprintf("%q is both a counted message and a plain one; give the two uses different text", key)] = true
		}
	}
	if partial {
		if err := c.mergeWithSource(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	differences, err := c.reconcile(*update)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	findings := append(sortedKeys(c.problems), differences...)
	for _, finding := range findings {
		fmt.Println(finding)
	}
	if len(findings) > 0 {
		if len(differences) > 0 {
			fmt.Println("run `go -C go/scripts/l10ncheck run . -update ../..` and translate the new messages")
		}
		os.Exit(1)
	}
}

// load collects the messages of every package as one operating system
// builds it.
func (c *collector) load(goos string, patterns ...string) error {
	loaded, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
			packages.NeedTypes | packages.NeedTypesSizes | packages.NeedSyntax | packages.NeedTypesInfo,
		Dir: c.module,
		Env: append(os.Environ(), "GOOS="+goos, "CGO_ENABLED=0"),
	}, patterns...)
	if err != nil {
		return fmt.Errorf("loading the module for %s: %w", goos, err)
	}
	for _, pkg := range loaded {
		for _, problem := range pkg.Errors {
			return fmt.Errorf("%s does not build for %s: %v", pkg.PkgPath, goos, problem)
		}
		if c.typed[pkg.PkgPath] == nil {
			c.typed[pkg.PkgPath] = pkg.Types
		}
		for _, file := range pkg.Syntax {
			c.file(pkg, file)
		}
	}
	return nil
}

func (c *collector) file(pkg *packages.Package, file *ast.File) {
	position := pkg.Fset.Position(file.Pos())
	path, err := filepath.Rel(c.module, position.Filename)
	if err != nil {
		path = position.Filename
	}
	path = filepath.ToSlash(path)
	c.loaded[path] = true
	c.drawn(pkg, path, file)
	// The arguments an l10n.Count call has already accounted for.
	handled := map[ast.Expr]bool{}
	ast.Inspect(file, func(node ast.Node) bool {
		expression, ok := node.(ast.Expr)
		if !ok {
			return true
		}
		if handled[expression] {
			return false
		}
		if call, ok := expression.(*ast.CallExpr); ok {
			c.call(pkg, path, call, handled)
		}
		value, ok := textConstant(pkg.TypesInfo, expression)
		if !ok {
			return true
		}
		// The empty message is no text: a hidden command's description.
		if value == "" {
			return false
		}
		e := c.entry(value, path)
		e.plain = true
		return false
	})
}

// call handles the calls that say more about a message than its type does.
func (c *collector) call(pkg *packages.Package, path string, call *ast.CallExpr, handled map[ast.Expr]bool) {
	info := pkg.TypesInfo
	at := func() string {
		position := pkg.Fset.Position(call.Pos())
		return fmt.Sprintf("%s:%d", path, position.Line)
	}
	// A conversion: l10n.Text(x).
	if tv, ok := info.Types[call.Fun]; ok && tv.IsType() && isText(tv.Type) && len(call.Args) == 1 {
		if argument := info.Types[call.Args[0]]; argument.Value == nil && pkg.PkgPath != l10nPackage {
			c.problems[fmt.Sprintf("%s: l10n.Text is converted from a value that is not a constant, so no catalog can hold it", at())] = true
		}
		return
	}
	function := callee(info, call)
	if function != nil && function.Pkg() != nil && function.Pkg().Path() != l10nPackage {
		c.formatWrapper(info, call, function, at)
	}
	// The package's own wrappers pass their parameters on.
	if function == nil || function.Pkg() == nil || function.Pkg().Path() != l10nPackage || pkg.PkgPath == l10nPackage {
		return
	}
	switch function.Name() {
	case "Tc", "Fc", "MsgC":
		if len(call.Args) < 2 {
			return
		}
		context := info.Types[call.Args[0]]
		message, isText := textConstant(info, call.Args[1])
		if context.Value == nil || context.Value.Kind() != constant.String || !isText {
			c.problems[fmt.Sprintf("%s: l10n.%s needs its context and message as constants", at(), function.Name())] = true
			return
		}
		name := constant.StringVal(context.Value)
		if name == "" || strings.Contains(name, contextSeparator) {
			c.problems[fmt.Sprintf("%s: the context %q must be a nonempty name", at(), name)] = true
			return
		}
		handled[call.Args[1]] = true
		e := c.entry(name+contextSeparator+message, path)
		e.plain = true
		if function.Name() != "Tc" && !call.Ellipsis.IsValid() {
			if want := argumentCount(message); want != len(call.Args)-2 {
				c.problems[fmt.Sprintf("%s: the format %q takes %d arguments and the call passes %d", at(), message, want, len(call.Args)-2)] = true
			}
		}
	case "F", "Errorf", "Msg":
		if len(call.Args) == 0 {
			return
		}
		if format, ok := textConstant(info, call.Args[0]); ok && !call.Ellipsis.IsValid() {
			if want := argumentCount(format); want != len(call.Args)-1 {
				c.problems[fmt.Sprintf("%s: the format %q takes %d arguments and the call passes %d", at(), format, want, len(call.Args)-1)] = true
			}
		}
	case "Count", "CountMsg":
		if len(call.Args) < 3 {
			return
		}
		one, oneConstant := textConstant(info, call.Args[1])
		other, otherConstant := textConstant(info, call.Args[2])
		if !oneConstant || !otherConstant {
			c.problems[fmt.Sprintf("%s: l10n.Count needs its two forms as constants, so the catalogs can hold the others", at())] = true
			return
		}
		handled[call.Args[1]], handled[call.Args[2]] = true, true
		e := c.entry(one, path)
		if e.counted && e.other != other {
			c.problems[fmt.Sprintf("%s: %q is counted with the plural %q here and %q elsewhere", at(), one, other, e.other)] = true
		}
		e.counted, e.other = true, other
		if !call.Ellipsis.IsValid() {
			for _, format := range []string{one, other} {
				if want := argumentCount(format); want != len(call.Args)-3 {
					c.problems[fmt.Sprintf("%s: the format %q takes %d arguments and the call passes %d", at(), format, want, len(call.Args)-3)] = true
				}
			}
		}
	}
}

// formatWrapper checks a call of a function that takes a message as
// `format l10n.Text` followed by `args ...any` (core.RefusalPreconditionf, the
// server's apiErrorBadRequestf): the arguments must be the ones its format
// formats, as for l10n.F.
func (c *collector) formatWrapper(info *types.Info, call *ast.CallExpr, function *types.Func, at func() string) {
	signature, ok := function.Type().(*types.Signature)
	if !ok || !signature.Variadic() || signature.Params().Len() < 2 || call.Ellipsis.IsValid() {
		return
	}
	last := signature.Params().Len() - 1
	if signature.Params().At(last-1).Name() != "format" || !isText(signature.Params().At(last-1).Type()) {
		return
	}
	if len(call.Args) < last {
		return
	}
	format, constantFormat := textConstant(info, call.Args[last-1])
	if !constantFormat {
		return
	}
	if want := argumentCount(format); want != len(call.Args)-last {
		c.problems[fmt.Sprintf("%s: the format %q takes %d arguments and the call passes %d", at(), format, want, len(call.Args)-last)] = true
	}
}

func (c *collector) entry(key, path string) *entry {
	e := c.entries[key]
	if e == nil {
		e = &entry{files: map[string]bool{}}
		c.entries[key] = e
	}
	e.files[path] = true
	return e
}

// textConstant is the value of an expression that is a constant of type
// l10n.Text.
func textConstant(info *types.Info, expression ast.Expr) (string, bool) {
	tv, ok := info.Types[expression]
	if !ok || tv.Value == nil || !isText(tv.Type) || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

func isText(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	object := named.Obj()
	return object.Name() == "Text" && object.Pkg() != nil && object.Pkg().Path() == l10nPackage
}

// callee is the function a call names, through a generic instantiation too.
func callee(info *types.Info, call *ast.CallExpr) *types.Func {
	fun := ast.Unparen(call.Fun)
	if index, ok := fun.(*ast.IndexExpr); ok {
		fun = index.X
	}
	if index, ok := fun.(*ast.IndexListExpr); ok {
		fun = index.X
	}
	var identifier *ast.Ident
	switch typed := fun.(type) {
	case *ast.Ident:
		identifier = typed
	case *ast.SelectorExpr:
		identifier = typed.Sel
	default:
		return nil
	}
	function, _ := info.Uses[identifier].(*types.Func)
	return function
}

// verb is one formatting directive of a format string: an optional explicit
// argument index, flags, width and precision, then the verb.
var verb = regexp.MustCompile(`%(\[(\d+)\])?[-+# 0]*(\*|\d+)?(\.(\*|\d+))?(\[(\d+)\])?([a-zA-Z%])`)

// argumentCount is how many arguments a format consumes.
func argumentCount(format string) int {
	next, highest := 0, 0
	for _, match := range verb.FindAllStringSubmatch(format, -1) {
		if match[8] == "%" {
			continue
		}
		index := next + 1
		for _, explicit := range []string{match[2], match[7]} {
			if explicit != "" {
				fmt.Sscanf(explicit, "%d", &index) //nolint:errcheck // the pattern matched digits
			}
		}
		if match[3] == "*" || match[5] == "*" {
			index++
		}
		next = index
		highest = max(highest, index)
	}
	return highest
}

// mergeWithSource makes c.entries what a full run would have found, given
// that this run read only some files: the messages source.json records for
// every other file are kept, and those of the files this run read are
// replaced by what it found.
func (c *collector) mergeWithSource() error {
	data, err := os.ReadFile(filepath.Join(c.module, filepath.FromSlash(catalogDir), sourceFile))
	if err != nil {
		return err
	}
	var file struct {
		Messages map[string]recorded            `json:"messages"`
		Contexts map[string]map[string]recorded `json:"contexts"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return fmt.Errorf("%s: %w", sourceFile, err)
	}
	merged := map[string]*entry{}
	keep := func(key string, r recorded) {
		e := &entry{files: map[string]bool{}, counted: r.Other != "", other: r.Other}
		for _, path := range r.In {
			// A file this run read is replaced by what it found; one that no
			// longer exists has no messages.
			if _, err := os.Stat(filepath.Join(c.module, filepath.FromSlash(path))); !c.loaded[path] && err == nil {
				e.files[path] = true
			}
		}
		if len(e.files) > 0 {
			merged[key] = e
		}
	}
	for key, r := range file.Messages {
		keep(key, r)
	}
	for context, messages := range file.Contexts {
		for key, r := range messages {
			keep(context+contextSeparator+key, r)
		}
	}
	for key, found := range c.entries {
		e := merged[key]
		if e == nil {
			merged[key] = found
			continue
		}
		if e.counted != found.counted || e.other != found.other && found.counted {
			c.problems[fmt.Sprintf("%q is counted in one place and plain in another, or counted with two plurals (%q here, %q elsewhere)", key, found.other, e.other)] = true
		}
		for path := range found.files {
			e.files[path] = true
		}
		e.counted, e.other = found.counted || e.counted, cmp.Or(found.other, e.other)
	}
	c.entries = merged
	return nil
}

// recorded is a message as source.json records it.
type recorded struct {
	In    []string `json:"in"`
	Other string   `json:"other"`
}

// reconcile compares the catalogs with the collected messages, or with
// update rewrites them, and returns what differed.
func (c *collector) reconcile(update bool) ([]string, error) {
	directory := filepath.Join(c.module, filepath.FromSlash(catalogDir))
	var differences []string

	source := map[string]any{}
	for key, e := range c.entries {
		described := map[string]any{"in": sortedKeys(e.files)}
		if e.counted {
			described["other"] = e.other
		}
		source[key] = described
	}
	sourceBytes, err := encode(nest(source))
	if err != nil {
		return nil, err
	}
	sourcePath := filepath.Join(directory, sourceFile)
	if existing, err := os.ReadFile(sourcePath); err != nil || !bytes.Equal(existing, sourceBytes) {
		differences = append(differences, catalogDir+"/"+sourceFile+" does not match the messages in the source")
		if update {
			if err := os.WriteFile(sourcePath, sourceBytes, 0o644); err != nil {
				return nil, err
			}
		}
	}

	names, err := filepath.Glob(filepath.Join(directory, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, name := range names {
		if filepath.Base(name) == sourceFile {
			continue
		}
		existing, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		var file struct {
			Language string                    `json:"language"`
			Name     string                    `json:"name"`
			Messages map[string]any            `json:"messages"`
			Contexts map[string]map[string]any `json:"contexts"`
		}
		if err := json.Unmarshal(existing, &file); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if file.Messages == nil {
			file.Messages = map[string]any{}
		}
		for context, messages := range file.Contexts {
			for message, value := range messages {
				file.Messages[context+contextSeparator+message] = value
			}
		}
		messages := map[string]any{}
		var added, removed []string
		for key, e := range c.entries {
			current, present := file.Messages[key]
			_, isForms := current.(map[string]any)
			_, isText := current.(string)
			switch {
			case present && e.counted && isForms, present && !e.counted && isText:
				messages[key] = current
			case e.counted:
				messages[key] = map[string]any{"other": ""}
				added = append(added, key)
			default:
				messages[key] = ""
				added = append(added, key)
			}
		}
		for key := range file.Messages {
			if _, kept := c.entries[key]; !kept {
				removed = append(removed, key)
			}
		}
		catalog := nest(messages)
		catalog["language"], catalog["name"] = file.Language, file.Name
		rewritten, err := encode(catalog)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(existing, rewritten) {
			continue
		}
		label := catalogDir + "/" + filepath.Base(name)
		sort.Strings(added)
		sort.Strings(removed)
		for _, key := range added {
			differences = append(differences, fmt.Sprintf("%s: lacks %s", label, describe(key)))
		}
		for _, key := range removed {
			differences = append(differences, fmt.Sprintf("%s: has %s, which the source no longer has", label, describe(key)))
		}
		if len(added)+len(removed) == 0 {
			differences = append(differences, label+" is not in the canonical layout")
		}
		if update {
			if err := os.WriteFile(name, rewritten, 0o644); err != nil {
				return nil, err
			}
		}
	}
	if update {
		return nil, nil
	}
	return differences, nil
}

// nest is the file form of a set of entries: plain messages under
// "messages", and messages used in a context under "contexts", by context.
func nest(entries map[string]any) map[string]any {
	messages := map[string]any{}
	contexts := map[string]map[string]any{}
	for key, value := range entries {
		context, message, found := strings.Cut(key, contextSeparator)
		if !found {
			messages[key] = value
			continue
		}
		if contexts[context] == nil {
			contexts[context] = map[string]any{}
		}
		contexts[context][message] = value
	}
	return map[string]any{"messages": messages, "contexts": contexts}
}

// describe names a catalog key for a person.
func describe(key string) string {
	if context, message, found := strings.Cut(key, contextSeparator); found {
		return fmt.Sprintf("%q in the context %q", message, context)
	}
	return fmt.Sprintf("%q", key)
}

// encode is the one layout of a catalog file: keys sorted, two-space
// indentation, and text left as written instead of escaped for HTML.
func encode(value map[string]any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func sortedKeys[V any](set map[string]V) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
