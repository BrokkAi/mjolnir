// Package sealeddecl requires a //sumtype:decl directive on every sealed
// interface, so gochecksumtype checks its type switches.
//
// The port spells a Rust enum with data as an interface with an unexported
// marker method and one type per variant. gochecksumtype checks a type switch
// only when the interface carries //sumtype:decl; without this check a new
// sealed interface would silently go unchecked.
package sealeddecl

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const directive = "//sumtype:decl"

var Analyzer = &analysis.Analyzer{
	Name: "sealeddecl",
	Doc:  "require //sumtype:decl on every interface with an unexported method",
	Run:  run,
}

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts := spec.(*ast.TypeSpec)
				if ts.TypeParams != nil || ts.Assign.IsValid() || !sealed(pass, ts) {
					continue
				}
				if gen.Lparen.IsValid() {
					// gochecksumtype reads the directive from the declaration's
					// doc comment, which a grouped declaration shares.
					pass.Reportf(ts.Pos(), "sealed interface %s must be declared on its own with a %s directive", ts.Name.Name, directive)
					continue
				}
				if hasDirective(gen.Doc) {
					continue
				}
				pass.Report(analysis.Diagnostic{
					Pos:     ts.Pos(),
					Message: "sealed interface " + ts.Name.Name + " lacks a " + directive + " directive",
					SuggestedFixes: []analysis.SuggestedFix{{
						Message:   "add " + directive,
						TextEdits: []analysis.TextEdit{insertion(gen)},
					}},
				})
			}
		}
	}
	return nil, nil
}

// sealed reports whether the type is an interface with an unexported method,
// which only types in its own package can implement.
func sealed(pass *analysis.Pass, ts *ast.TypeSpec) bool {
	obj := pass.TypesInfo.Defs[ts.Name]
	if obj == nil {
		return false
	}
	iface, ok := obj.Type().Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for method := range iface.Methods() {
		if !method.Exported() {
			return true
		}
	}
	return false
}

func hasDirective(doc *ast.CommentGroup) bool {
	if doc == nil {
		return false
	}
	for _, c := range doc.List {
		if strings.HasPrefix(c.Text, directive) {
			return true
		}
	}
	return false
}

// insertion puts the directive as the last line of the doc comment, separated
// by a blank comment line, or as the whole doc comment when there is none.
func insertion(gen *ast.GenDecl) analysis.TextEdit {
	if gen.Doc == nil {
		return analysis.TextEdit{Pos: gen.Pos(), End: gen.Pos(), NewText: []byte(directive + "\n")}
	}
	end := gen.Doc.End()
	return analysis.TextEdit{Pos: end, End: end, NewText: []byte("\n//\n" + directive)}
}
