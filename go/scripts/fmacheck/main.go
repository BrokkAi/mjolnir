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
//	go -C go/scripts/fmacheck run . -fix ../..       round them in place
//
// It also lists a float `x *= y`, whose product x holds unrounded; -fix
// rewrites it as x = T(x * y) when x is a name or a field, and leaves an
// indexed or computed target for a hand fix.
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
	// assign marks a float `x *= y`; replacement, when set, is the whole
	// statement rewritten as x = T(x * y).
	assign      bool
	replacement string
}

func isFloat(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsFloat != 0
}

func main() {
	fix := flag.Bool("fix", false, "round each unrounded product with a conversion to its own type")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: fmacheck [-fix] <module directory>")
		os.Exit(2)
	}
	sites, err := load(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *fix {
		// Each pass rewrites what it can and reloads; a pass that rewrites
		// nothing leaves only sites that need a hand fix, so the loop ends.
		total := 0
		for len(sites) > 0 {
			applied, err := rewrite(sites)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			if applied == 0 {
				break
			}
			total += applied
			if sites, err = load(flag.Arg(0)); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		}
		fmt.Printf("rounded %d products\n", total)
	}
	for _, s := range sites {
		what := "product"
		if s.assign {
			what = "*= (write x = T(x * y))"
		}
		fmt.Printf("%s:%d:%d: unrounded %s %s\n", s.file, s.line, s.column, s.typeName, what)
	}
	if len(sites) > 0 {
		os.Exit(1)
	}
}

// load type-checks the module, tests included, and returns every unrounded
// product in file order.
func load(dir string) ([]site, error) {
	cfg := &packages.Config{
		Mode:  packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Tests: true,
		Dir:   dir,
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		return nil, err
	}
	if packages.PrintErrors(pkgs) > 0 {
		return nil, fmt.Errorf("%s does not type-check", dir)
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
	return sites, nil
}

func collect(p *packages.Package, f *ast.File, found map[string]site) {
	var stack []ast.Node
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		if assign, ok := n.(*ast.AssignStmt); ok && assign.Tok == token.MUL_ASSIGN {
			collectMulAssign(p, assign, found)
			return true
		}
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
		start := p.Fset.Position(product.Pos())
		end := p.Fset.Position(product.End())
		// Nested products can start at one offset (a*b*c is (a*b)*c), so a
		// product is its start and its end.
		key := fmt.Sprintf("%s:%d:%d", start.Filename, start.Offset, end.Offset)
		found[key] = site{
			file:     start.Filename,
			start:    start.Offset,
			end:      end.Offset,
			typeName: types.TypeString(tv.Type, qualifier(p)),
			line:     start.Line,
			column:   start.Column,
		}
		return true
	})
}

func qualifier(p *packages.Package) types.Qualifier {
	return func(other *types.Package) string {
		if other == p.Types {
			return ""
		}
		return other.Name()
	}
}

// collectMulAssign flags a float `x *= y`: the product is stored unrounded in
// x and can fuse with a later x + z. -fix rewrites it as x = T(x * y) when x
// is a name or a field of one, which evaluates the same way twice; any other
// target (an index or a call) is listed for a hand fix.
func collectMulAssign(p *packages.Package, assign *ast.AssignStmt, found map[string]site) {
	if len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return
	}
	tv, ok := p.TypesInfo.Types[assign.Lhs[0]]
	if !ok || !isFloat(tv.Type) {
		return
	}
	start := p.Fset.Position(assign.Pos())
	end := p.Fset.Position(assign.End())
	key := fmt.Sprintf("%s:%d:%d", start.Filename, start.Offset, end.Offset)
	s := site{
		file:     start.Filename,
		start:    start.Offset,
		end:      end.Offset,
		typeName: types.TypeString(tv.Type, qualifier(p)),
		line:     start.Line,
		column:   start.Column,
		assign:   true,
	}
	if simpleTarget(assign.Lhs[0]) {
		var target, factor bytes.Buffer
		format.Node(&target, p.Fset, assign.Lhs[0])
		format.Node(&factor, p.Fset, assign.Rhs[0])
		operand := factor.String()
		if _, binary := assign.Rhs[0].(*ast.BinaryExpr); binary {
			// x *= a*b is x * (a*b), never (x*a)*b.
			operand = "(" + operand + ")"
		}
		s.replacement = fmt.Sprintf("%s = %s(%s * %s)", target.String(), s.typeName, target.String(), operand)
	}
	found[key] = s
}

// simpleTarget reports whether evaluating e twice is the same as once.
func simpleTarget(e ast.Expr) bool {
	switch e := e.(type) {
	case *ast.Ident:
		return true
	case *ast.SelectorExpr:
		return simpleTarget(e.X)
	case *ast.ParenExpr:
		return simpleTarget(e.X)
	}
	return false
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

// rewrite rounds the sites it can and returns how many it rounded. In a file
// with unrounded products it wraps those (a product nested in another
// starts or ends at the same offset, so all edits go in from the end of the
// file backwards); a `*=` statement is replaced on a later pass, once its
// operands hold no unrounded product, because a replacement covers the whole
// statement.
func rewrite(sites []site) (int, error) {
	byFile := map[string][]site{}
	for _, s := range sites {
		byFile[s.file] = append(byFile[s.file], s)
	}
	applied := 0
	for file, list := range byFile {
		source, err := os.ReadFile(file)
		if err != nil {
			return 0, err
		}
		type edit struct {
			at   int
			text string
		}
		var edits []edit
		var replacements []site
		for _, s := range list {
			if !s.assign {
				edits = append(edits, edit{s.start, s.typeName + "("}, edit{s.end, ")"})
			} else if s.replacement != "" {
				replacements = append(replacements, s)
			}
		}
		out := source
		if len(edits) > 0 {
			// At one offset a closing parenthesis goes before an opening one.
			sort.SliceStable(edits, func(i, j int) bool {
				if edits[i].at != edits[j].at {
					return edits[i].at > edits[j].at
				}
				return edits[i].text != ")" && edits[j].text == ")"
			})
			for _, e := range edits {
				out = append(out[:e.at:e.at], append([]byte(e.text), out[e.at:]...)...)
			}
			applied += len(edits) / 2
		} else {
			sort.Slice(replacements, func(i, j int) bool { return replacements[i].start > replacements[j].start })
			for _, r := range replacements {
				out = append(out[:r.start:r.start], append([]byte(r.replacement), out[r.end:]...)...)
			}
			applied += len(replacements)
		}
		formatted, err := format.Source(out)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", file, err)
		}
		if !bytes.Equal(formatted, source) {
			if err := os.WriteFile(file, formatted, 0o644); err != nil {
				return 0, err
			}
		}
	}
	return applied, nil
}
