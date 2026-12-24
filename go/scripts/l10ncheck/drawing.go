package main

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/tools/go/packages"
)

// modulePath is the import path of the main module.
var modulePath = strings.TrimSuffix(l10nPackage, "/internal/l10n")

// drawingScope is the packages whose text is translated, and in each the
// files whose drawing calls are checked: in internal/client only the
// settings descriptors and formatters the terminal shows.
var drawingScope = map[string]func(file string) bool{
	modulePath + "/internal/chat":  func(string) bool { return true },
	modulePath + "/internal/tui":   func(string) bool { return true },
	modulePath + "/internal/cli":   func(string) bool { return true },
	modulePath + "/internal/setup": func(string) bool { return true },
	// What the daemon sends a client in words: refusals, failures, notices.
	modulePath + "/internal/server":         func(string) bool { return true },
	modulePath + "/internal/daemon":         func(string) bool { return true },
	modulePath + "/internal/controller":     func(string) bool { return true },
	modulePath + "/internal/core":           func(string) bool { return true },
	modulePath + "/internal/sessionruntime": func(string) bool { return true },
	modulePath + "/internal/targets":        func(string) bool { return true },
	modulePath + "/internal/store":          func(string) bool { return true },
	modulePath + "/internal/buildcache":     func(string) bool { return true },
	modulePath + "/internal/profilecatalog": func(string) bool { return true },
	modulePath + "/internal/client": func(file string) bool {
		name := path.Base(file)
		return strings.HasPrefix(name, "settings") || strings.HasSuffix(name, "_format.go")
	},
}

// drawing is every call that draws a string as interface text, with what
// holds the text: the parameters of a function or method
// ("chat.ChatState.SetNotice"), the fields of a struct ("chat.ButtonSpec"),
// or, naming nothing, the operand of a conversion to a type that is drawn
// ("tui.PaletteLineHeading"). A plain string constant there is text nobody
// marked for translation. A []string parameter is checked element by element
// when it is written as a literal.
var drawing = map[string][]string{
	// Text, lines and spans, which everything else is drawn with.
	"chat.RawText":         {"content"},
	"chat.RawLine":         {"content"},
	"chat.StyledLine":      {"content"},
	"chat.RawSpan":         {"content"},
	"chat.StyledSpan":      {"content"},
	"chat.Span":            {"Content"},
	"chat.Hints":           {"text"},
	"chat.BufferSetString": {"text"},
	"chat.EntryVisual":     {"label"},

	// Notices and errors shown in the footer or a dialog.
	"chat.ChatState.SetNotice":                {"notice"},
	"chat.ChatState.setConnectionNotice":      {"text"},
	"chat.Notices.Set":                        {"notice"},
	"chat.Notices.SetFailure":                 {"notice"},
	"chat.Notices.Replace":                    {"replacement"},
	"tui.DashboardState.SetNotice":            {"notice"},
	"tui.DashboardState.SetFailureNotice":     {"notice"},
	"tui.DashboardState.ReplaceNotice":        {"replacement"},
	"tui.DashboardState.ReportOpening":        {"text"},
	"tui.DashboardState.SyncOpening":          {"text"},
	"tui.DashboardState.ShowLaunchFailure":    {"message"},
	"tui.DashboardState.ShowImportFailure":    {"message"},
	"tui.DashboardState.ShowCloseFailure":     {"message"},
	"tui.DashboardState.ReportOpenFailure":    {"errorText"},
	"tui.DashboardState.ApplyWebError":        {"message"},
	"tui.WorkspaceManager.setError":           {"message"},
	"tui.LoginPane.Status":                    {"status"},
	"tui.DashboardState.WorkspaceDraftNotice": {"message"},

	// Controls.
	"chat.ButtonSpec":              {"Label"},
	"chat.DialogAction":            {"Label"},
	"chat.ButtonRender":            {"label"},
	"chat.ButtonRenderAligned":     {"label"},
	"chat.ButtonRowRenderInert":    {"labels"},
	"chat.ButtonColumnRenderInert": {"labels"},
	"chat.CheckboxRender":          {"label"},
	"chat.ComboBoxRender":          {"title"},
	"chat.TabStripRender":          {"tabs"},
	"chat.TabStripRenderEnabled":   {"tabs"},
	"chat.elicitationAction":       {"label"},
	"chat.configPickerItemOption":  {"label"},
	"chat.taskStopRow":             {"label"},
	"tui.setupButton":              {"label"},
	"tui.KeyHint":                  {"label"},
	"tui.keyHintPlain":             {"label"},
	"tui.keyHintAlt":               {"label"},

	// Dialog and popup titles, and field labels.
	"chat.DismissibleModalTitle":      {"title"},
	"chat.AutocompletePopupRender":    {"title"},
	"chat.newConfigPicker":            {"title"},
	"tui.dismissibleModalTitle":       {"title"},
	"tui.renderTextPrompt":            {"header", "title"},
	"tui.renderLaunching":             {"title"},
	"tui.renderManagerNameView":       {"label"},
	"tui.dropdownPopup":               {"title"},
	"tui.DashboardState.showPaneMenu": {"title"},
	"tui.PaletteLineHeading":          nil,
	"tui.containerRowField":           {"label"},
	"client.SettingsRow":              {"Label", "Help"},
	"client.SettingsAction":           {"Label"},
	"client.AddEntry":                 {"Label", "Prompt"},

	// The command line: what it prints, and the sentence of its errors.
	"cli.printLines": {"lines"},
	"cli.UsageError": {"Message"},

	// The doctor's checks: what a check says in `mj doctor`'s report, which
	// is worded in the language of whoever runs it, and the reasons its
	// machine and profile probes carry to the dashboard.
	"setup.DoctorCheck":                    {"Title", "Detail", "Remediation"},
	"setup.doctorCheckReady":               {"title", "detail"},
	"setup.doctorCheckWarning":             {"title", "detail", "remediation"},
	"setup.DoctorCheckFixable":             {"title", "detail", "remediation"},
	"setup.doctorCheckUnsupported":         {"title", "detail"},
	"setup.newerConfigSkip":                {"title"},
	"setup.workerSourceCheck":              {"title"},
	"setup.appleContainerObservationCheck": {"title"},
	"setup.githubAccessCheck":              {"title"},
	"setup.gitVersionCheck":                {"location"},
	"setup.notChecked":                     {"reason"},
	"setup.CatalogsNotChecked":             {"Value"},
	"setup.httpsCredentialsUnavailable":    {"value"},
	"setup.SshConnectivityFailed":          {"Detail", "Remediation"},
	"setup.MachineProbeOutcomeUnreachable": {"Detail", "Remediation"},
	"setup.RuntimeProbe":                   {"Detail"},
	"setup.ProfilePresenceFailure":         {"Detail", "BrowserReason"},

	// What the daemon answers a client with: a refusal, an API failure and a
	// notice are sentences the client's language words, so they are made with
	// the f constructors (core.RefusalPreconditionf, server.ApiFailureConflictf,
	// ...) or, for a notice, with a l10n.Message.
	"core.RefusalPrecondition":             {"message"},
	"core.RefusalUnusable":                 {"message"},
	"server.apiErrorBadRequest":            {"message"},
	"server.apiErrorNotFound":              {"message"},
	"server.newApiError":                   {"message"},
	"server.NewApiFailure":                 {"message"},
	"server.ApiFailureBadRequest":          {"message"},
	"server.ApiFailureConflict":            {"message"},
	"server.ApiFailureNotFound":            {"message"},
	"server.ApiFailureUnavailable":         {"message"},
	"daemon.RuntimeState.pushNotice":       {"text"},
	"daemon.RuntimeState.PushNotice":       {"message"},
	"daemon.ApiBackend.PushNotice":         {"message"},
	"daemon.RuntimeState.pushPublicNotice": {"text"},
}

// libraryDrawing is the standard library calls the command line (and only
// it) prints or builds a sentence with. A variadic parameter is checked for
// every argument it receives. Text that is not for a person (JSON for a
// program, a file's contents, a log line, an agent's prompt, an invariant
// that never reaches anyone) ends its line with //l10n:ignore <why>.
var libraryDrawing = map[string][]string{
	"fmt.Print":      {"a"},
	"fmt.Println":    {"a"},
	"fmt.Printf":     {"format"},
	"fmt.Fprint":     {"a"},
	"fmt.Fprintln":   {"a"},
	"fmt.Fprintf":    {"format"},
	"fmt.Errorf":     {"format"},
	"errors.New":     {"text"},
	"io.WriteString": {"s"},
}

// libraryScope is the package whose calls to libraryDrawing are checked.
const libraryScope = "/internal/cli"

// unconverted is the packages of the drawing scope whose text is not all
// translated yet, which a run reports only with -strict.
var unconverted = map[string]bool{}

// optOut is the comment that excuses a literal on its line from the check.
const optOut = "//l10n:ignore"

// keyName is a key or a chord as the interface names it, which stays as it
// is in every language ("Enter", "q", "ctrl+b", "Alt+Enter", "Alt+↑").
var keyName = regexp.MustCompile(`^(?i:(?:(?:ctrl|alt|shift|cmd|meta|super)[+-])*(?:enter|esc|tab|space|backspace|delete|del|insert|home|end|pgup|pgdn|pageup|pagedown|up|down|left|right|f\d{1,2}|\S))$`)

// readable is whether a literal is text a person reads. What is not: a
// literal with no letter outside its format directives (a glyph, spaces,
// punctuation, "%s"), and a key name alone.
func readable(literal string) bool {
	if !strings.ContainsFunc(verb.ReplaceAllString(literal, ""), unicode.IsLetter) {
		return false
	}
	return !keyName.MatchString(strings.TrimSpace(literal))
}

// drawn reports the plain string constants a file passes to a drawing call.
func (c *collector) drawn(pkg *packages.Package, filePath string, file *ast.File) {
	inScope := drawingScope[pkg.PkgPath]
	if inScope == nil || !inScope(filePath) {
		return
	}
	// Packages are converted a package at a time;
	// until a package is done a run checks its text only when asked
	// (-strict).
	if unconverted[pkg.PkgPath] && !c.strict {
		return
	}
	info := pkg.TypesInfo
	excused := map[int]bool{}
	for _, group := range file.Comments {
		for _, comment := range group.List {
			reason, found := strings.CutPrefix(comment.Text, optOut)
			if !found {
				continue
			}
			line := pkg.Fset.Position(comment.Pos()).Line
			at := fmt.Sprintf("%s:%d", filePath, line)
			excused[line] = true
			if strings.TrimSpace(reason) == "" {
				c.problems[fmt.Sprintf("%s: %s needs a reason after it", at, optOut)] = true
			}
			if c.optOuts[at] == nil {
				c.optOuts[at] = new(bool)
			}
		}
	}
	check := func(what string, expression ast.Expr) {
		if literal, ok := expression.(*ast.CompositeLit); ok {
			if _, isSlice := types.Unalias(info.TypeOf(literal)).Underlying().(*types.Slice); isSlice {
				for _, element := range literal.Elts {
					c.reportDrawn(pkg, filePath, excused, what, element)
				}
			}
			return
		}
		c.reportDrawn(pkg, filePath, excused, what, expression)
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncDecl:
			c.describing(pkg, filePath, excused, node)
		case *ast.AssignStmt:
			// A literal assigned to a field the table names as drawn, after
			// the struct was made (reading.Detail = "unsupported").
			for index, target := range node.Lhs {
				selector, isSelector := target.(*ast.SelectorExpr)
				if !isSelector || index >= len(node.Rhs) || len(node.Lhs) != len(node.Rhs) {
					continue
				}
				selection := info.Selections[selector]
				if selection == nil || selection.Kind() != types.FieldVal {
					continue
				}
				owner := baseNamed(selection.Recv())
				if owner == nil {
					continue
				}
				key := drawingKey(owner.Origin().Obj(), "")
				if slices.Contains(drawing[key], selector.Sel.Name) {
					check(key+"."+selector.Sel.Name, node.Rhs[index])
				}
			}
		case *ast.CallExpr:
			if tv, ok := info.Types[node.Fun]; ok && tv.IsType() {
				named, isNamed := types.Unalias(tv.Type).(*types.Named)
				if !isNamed || len(node.Args) != 1 {
					return true
				}
				key := drawingKey(named.Obj(), "")
				if names, listed := drawing[key]; listed && names == nil {
					check(key, node.Args[0])
				}
				return true
			}
			function := callee(info, node)
			if function == nil {
				return true
			}
			function = function.Origin()
			signature := function.Type().(*types.Signature)
			if function.Pkg() != nil && strings.HasSuffix(pkg.PkgPath, libraryScope) {
				libraryKey := function.Pkg().Path() + "." + function.Name()
				for _, name := range libraryDrawing[libraryKey] {
					for index := range signature.Params().Len() {
						if signature.Params().At(index).Name() != name {
							continue
						}
						last := index
						if signature.Variadic() && index == signature.Params().Len()-1 && !node.Ellipsis.IsValid() {
							last = len(node.Args) - 1
						}
						for argument := index; argument <= last && argument < len(node.Args); argument++ {
							check(libraryKey, node.Args[argument])
						}
					}
				}
			}
			receiver := ""
			if signature.Recv() != nil {
				receiver = baseTypeName(signature.Recv().Type())
			}
			key := drawingKey(function, receiver)
			for _, name := range drawing[key] {
				for index := range signature.Params().Len() {
					if signature.Params().At(index).Name() == name && index < len(node.Args) {
						check(key, node.Args[index])
					}
				}
			}
		case *ast.CompositeLit:
			named, ok := types.Unalias(info.TypeOf(node)).(*types.Named)
			if !ok {
				return true
			}
			key := drawingKey(named.Origin().Obj(), "")
			names := drawing[key]
			structure, isStruct := named.Underlying().(*types.Struct)
			if len(names) == 0 || !isStruct {
				return true
			}
			for index, element := range node.Elts {
				field, value := "", element
				if pair, keyed := element.(*ast.KeyValueExpr); keyed {
					if identifier, ok := pair.Key.(*ast.Ident); ok {
						field = identifier.Name
					}
					value = pair.Value
				} else if index < structure.NumFields() {
					field = structure.Field(index).Name()
				}
				for _, name := range names {
					if field == name {
						check(key+"."+name, value)
					}
				}
			}
		}
		return true
	})
}

// describingName is the name of a method or function whose result is text
// about a value, which some surface prints later: String, Label, Describe…
// and Display…. The drawing calls cannot see that text, because it is built
// here and drawn elsewhere.
func describingName(name string) bool {
	return name == "String" || name == "Label" || strings.HasPrefix(name, "Describe") || strings.HasPrefix(name, "Display")
}

// describing reports the plain text a describing method or function returns:
// each returned string constant, the constant format of a returned
// fmt.Sprintf, and the constant operands of a returned concatenation. A
// String method of a value that is only logged or stored opts out on the
// line of its declaration, with the reason.
func (c *collector) describing(pkg *packages.Package, filePath string, excused map[int]bool, declaration *ast.FuncDecl) {
	if declaration.Body == nil || !describingName(declaration.Name.Name) {
		return
	}
	function, _ := pkg.TypesInfo.Defs[declaration.Name].(*types.Func)
	if function == nil {
		return
	}
	signature := function.Type().(*types.Signature)
	if signature.Results().Len() == 0 {
		return
	}
	if basic, ok := signature.Results().At(0).Type().(*types.Basic); !ok || basic.Kind() != types.String {
		return
	}
	// An opt-out on the line of the declaration excuses the whole body: a
	// String method for logs has one reason, not one per case.
	declared := pkg.Fset.Position(declaration.Pos()).Line
	if excused[declared] {
		*c.optOuts[fmt.Sprintf("%s:%d", filePath, declared)] = true
		return
	}
	what := declaration.Name.Name
	if signature.Recv() != nil {
		what = baseTypeName(signature.Recv().Type()) + "." + what
	}
	what = path.Base(pkg.PkgPath) + "." + what
	var operands func(expression ast.Expr)
	operands = func(expression ast.Expr) {
		switch expression := expression.(type) {
		case *ast.ParenExpr:
			operands(expression.X)
			return
		case *ast.BinaryExpr:
			if tv, ok := pkg.TypesInfo.Types[expression]; !ok || tv.Value == nil {
				operands(expression.X)
				operands(expression.Y)
				return
			}
		}
		c.reportDrawn(pkg, filePath, excused, what, expression)
	}
	ast.Inspect(declaration.Body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if len(node.Results) > 0 {
				operands(node.Results[0])
			}
		}
		return true
	})
}

// baseNamed is the named type of a value or a pointer to one.
func baseNamed(t types.Type) *types.Named {
	if pointer, ok := types.Unalias(t).(*types.Pointer); ok {
		t = pointer.Elem()
	}
	named, _ := types.Unalias(t).(*types.Named)
	return named
}

// reportDrawn reports expression if it is a plain string constant a person
// reads (or the constant format of a fmt.Sprintf that builds one) and its line
// does not opt out.
func (c *collector) reportDrawn(pkg *packages.Package, filePath string, excused map[int]bool, what string, expression ast.Expr) {
	if call, ok := expression.(*ast.CallExpr); ok {
		// fmt.Sprintf("... %s", x) as the text: the format is the message.
		if function := callee(pkg.TypesInfo, call); function != nil && function.Pkg() != nil &&
			function.Pkg().Path() == "fmt" && function.Name() == "Sprintf" && len(call.Args) > 0 {
			expression = call.Args[0]
		}
	}
	tv, ok := pkg.TypesInfo.Types[expression]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String || isText(tv.Type) {
		return
	}
	literal := constant.StringVal(tv.Value)
	if !readable(literal) {
		return
	}
	line := pkg.Fset.Position(expression.Pos()).Line
	at := fmt.Sprintf("%s:%d", filePath, line)
	if excused[line] {
		*c.optOuts[at] = true
		return
	}
	c.problems[fmt.Sprintf("%s: %s draws %q untranslated; write it as l10n.T(…), or end the line with %s <why>", at, what, literal, optOut)] = true
}

// unusedOptOuts is each opt-out that excused nothing on any platform.
func (c *collector) unusedOptOuts() {
	for at, used := range c.optOuts {
		if !*used {
			c.problems[fmt.Sprintf("%s: %s excuses nothing on its line; remove it", at, optOut)] = true
		}
	}
}

// drawingKey names a function, method or type as the drawing table does:
// its package's last element, the receiver's type for a method, and the name.
func drawingKey(object types.Object, receiver string) string {
	if object.Pkg() == nil || drawingScope[object.Pkg().Path()] == nil {
		return ""
	}
	key := path.Base(object.Pkg().Path()) + "."
	if receiver != "" {
		key += receiver + "."
	}
	return key + object.Name()
}

// baseTypeName is the name of a receiver's type, without a pointer or type
// arguments.
func baseTypeName(t types.Type) string {
	if pointer, ok := types.Unalias(t).(*types.Pointer); ok {
		t = pointer.Elem()
	}
	if named, ok := types.Unalias(t).(*types.Named); ok {
		return named.Obj().Name()
	}
	return ""
}

// verifyDrawing reports each entry of the drawing table that no longer names
// a function, method or type with those parameters or fields, so renaming a
// drawing call cannot switch its check off unnoticed.
func (c *collector) verifyDrawing() {
	keys := make([]string, 0, len(drawing))
	for key := range drawing {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if problem := c.resolveDrawing(key, drawing[key]); problem != "" {
			c.problems[fmt.Sprintf("go/scripts/l10ncheck: the drawing table's %s %s", key, problem)] = true
		}
	}
}

func (c *collector) resolveDrawing(key string, names []string) string {
	parts := strings.Split(key, ".")
	pkg := c.typed[modulePath+"/internal/"+parts[0]]
	if pkg == nil || len(parts) < 2 || len(parts) > 3 {
		return "names no package of the drawing scope"
	}
	object := pkg.Scope().Lookup(parts[1])
	if len(parts) == 3 {
		if object == nil {
			return "names no type " + parts[1]
		}
		object, _, _ = types.LookupFieldOrMethod(types.NewPointer(object.Type()), true, pkg, parts[2])
	}
	var have []string
	switch object := object.(type) {
	case *types.Func:
		parameters := object.Type().(*types.Signature).Params()
		for index := range parameters.Len() {
			have = append(have, parameters.At(index).Name())
		}
	case *types.TypeName:
		if structure, ok := object.Type().Underlying().(*types.Struct); ok && names != nil {
			for index := range structure.NumFields() {
				have = append(have, structure.Field(index).Name())
			}
		} else if names != nil {
			return "is not a struct, so it has no fields"
		}
	default:
		return "names nothing"
	}
	for _, name := range names {
		if !slices.Contains(have, name) {
			return "has no parameter or field " + name
		}
	}
	return ""
}
