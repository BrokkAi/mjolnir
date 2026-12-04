// Command fmacheck finds floating-point multiplications that Go may fuse with
// a following addition or subtraction, and with -fix rounds each one.
//
// The Go specification lets the compiler combine x*y + z into one fused
// multiply-add, even across statements, and it does so on arm64 and on amd64
// built with GOAMD64=v3 or later. Rust never contracts: every product is
// rounded before it is added. A Go port that leaves a product unrounded can
// therefore compute a different last bit than the Rust it ports, and that bit
// can move a threshold, a tier, a forecast or a rendered number. An explicit
// conversion to a float type rounds (the specification's own escape), so the
// port wraps every product whose value can reach an addition or subtraction:
// float64(x*y) + z.
//
// A product is left alone when it is a constant, when a float conversion
// already wraps it, or when its value goes straight into a comparison. A
// product that feeds another multiplication or a division is still wrapped:
// the compiler rewrites x*2 as x+x and x/0.5 as x*2, which a product can then
// fuse with. Division by a power of two becomes an exact multiplication, so
// the fused instructions the compiler still emits for x/2 + y change nothing.
//
// Usage, from the repository root:
//
//	go -C go/scripts/fmacheck run . ../..            list unrounded products
//	go -C go/scripts/fmacheck run . -fix ../..       wrap them in place
//
// The listing includes test files; a test's expected values must be computed
// as Rust computes them too.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"os"
	"sort"

	"golang.org/x/tools/go/packages"
)

type site struct {
	file     string
	start    int // byte offsets of the product in the file
	end      int
	typeName string
	line     int
	column   int
}

func isFloat(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsFloat != 0
}

func main() {
	fix := flag.Bool("fix", false, "wrap each unrounded product in a conversion to its own type")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: fmacheck [-fix] <module directory>")
		os.Exit(2)
	}
	cfg := &packages.Config{
		Mode:  packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Tests: true,
		Dir:   flag.Arg(0),
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if packages.PrintErrors(pkgs) > 0 {
		os.Exit(2)
	}
	found := map[string]site{}
	for _, p := range pkgs {
		for _, f := range p.Syntax {
			collect(p, f, found)
		}
	}
	sites := make([]site, 0, len(found))
	for _, s := range found {
		sites = append(sites, s)
	}
	sort.Slice(sites, func(i, j int) bool {
		if sites[i].file != sites[j].file {
			return sites[i].file < sites[j].file
		}
		return sites[i].start < sites[j].start
	})
	if !*fix {
		for _, s := range sites {
			fmt.Printf("%s:%d:%d: unrounded %s product\n", s.file, s.line, s.column, s.typeName)
		}
		if len(sites) > 0 {
			os.Exit(1)
		}
		return
	}
	if err := rewrite(sites); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Printf("wrapped %d products\n", len(sites))
}

func collect(p *packages.Package, f *ast.File, found map[string]site) {
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		product, ok := n.(*ast.BinaryExpr)
		if !ok || product.Op != token.MUL {
			return true
		}
		tv, ok := p.TypesInfo.Types[product]
		if !ok || tv.Value != nil || !isFloat(tv.Type) {
			return true
		}
		parent := len(stack) - 2
		for parent >= 0 {
			if _, paren := stack[parent].(*ast.ParenExpr); !paren {
				break
			}
			parent--
		}
		if parent >= 0 && !fusable(p, stack[parent]) {
			return true
		}
		qualifier := func(other *types.Package) string {
			if other == p.Types {
				return ""
			}
			return other.Name()
		}
		start := p.Fset.Position(product.Pos())
		end := p.Fset.Position(product.End())
		// Nested products can start at one offset (a*b*c is (a*b)*c), so a
		// product is its start and its end.
		key := fmt.Sprintf("%s:%d:%d", start.Filename, start.Offset, end.Offset)
		found[key] = site{
			file:     start.Filename,
			start:    start.Offset,
			end:      end.Offset,
			typeName: types.TypeString(tv.Type, qualifier),
			line:     start.Line,
			column:   start.Column,
		}
		return true
	})
}

// fusable reports whether a product whose value goes straight into parent
// could be fused with an addition or subtraction.
func fusable(p *packages.Package, parent ast.Node) bool {
	switch parent := parent.(type) {
	case *ast.CallExpr:
		if len(parent.Args) == 1 {
			if fun, ok := p.TypesInfo.Types[parent.Fun]; ok && fun.IsType() && isFloat(fun.Type) {
				return false // already rounded by a conversion
			}
		}
	case *ast.BinaryExpr:
		switch parent.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			return false
		}
	}
	return true
}

// rewrite wraps every site, innermost last so the byte offsets of enclosing
// products stay valid, then formats each file.
func rewrite(sites []site) error {
	byFile := map[string][]site{}
	for _, s := range sites {
		byFile[s.file] = append(byFile[s.file], s)
	}
	for file, list := range byFile {
		source, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		type edit struct {
			at   int
			text string
		}
		var edits []edit
		for _, s := range list {
			edits = append(edits, edit{s.start, s.typeName + "("}, edit{s.end, ")"})
		}
		// Apply from the end of the file backwards; at one offset a closing
		// parenthesis goes before an opening one.
		sort.SliceStable(edits, func(i, j int) bool {
			if edits[i].at != edits[j].at {
				return edits[i].at > edits[j].at
			}
			return edits[i].text != ")" && edits[j].text == ")"
		})
		out := source
		for _, e := range edits {
			out = append(out[:e.at:e.at], append([]byte(e.text), out[e.at:]...)...)
		}
		formatted, err := format.Source(out)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if !bytes.Equal(formatted, source) {
			if err := os.WriteFile(file, formatted, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}
