// Standalone parser; run from this module with go run . -- <files...>.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"strings"
)

type Rec struct {
	File      string `json:"file"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Owner     string `json:"owner"`
	Line      int    `json:"line"`
	End       int    `json:"end"`
	BodyLines int    `json:"body_lines"`
	Delegate  bool   `json:"delegate"`
	Value     string `json:"value,omitempty"`
	BodyHash  string `json:"body_hash,omitempty"`
}

func main() {
	enc := json.NewEncoder(os.Stdout)
	failed := false
	for _, path := range os.Args[1:] {
		if path == "--" {
			continue
		}
		fs := token.NewFileSet()
		f, e := parser.ParseFile(fs, path, nil, 0)
		if e != nil {
			fmt.Fprintln(os.Stderr, path, e)
			failed = true
			continue
		}
		emit := func(r Rec) { r.File = path; enc.Encode(r) }
		for _, d := range f.Decls {
			switch v := d.(type) {
			case *ast.FuncDecl:
				owner := ""
				if v.Recv != nil && len(v.Recv.List) > 0 {
					t := v.Recv.List[0].Type
					if p, ok := t.(*ast.StarExpr); ok {
						t = p.X
					}
					switch x := t.(type) {
					case *ast.Ident:
						owner = x.Name
					case *ast.IndexListExpr:
						if n, ok := x.X.(*ast.Ident); ok {
							owner = n.Name
						}
					case *ast.IndexExpr:
						if n, ok := x.X.(*ast.Ident); ok {
							owner = n.Name
						}
					}
				}
				start, end := fs.Position(v.Pos()).Line, fs.Position(v.End()).Line
				bl := 0
				bodyHash := ""
				deleg := false
				if v.Body != nil {
					var buf bytes.Buffer
					if err := format.Node(&buf, fs, v.Body); err != nil {
						fmt.Fprintln(os.Stderr, path, err)
						failed = true
						continue
					}
					bodyHash = fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
					bl = fs.Position(v.Body.Rbrace).Line - fs.Position(v.Body.Lbrace).Line + 1
					if len(v.Body.List) == 1 {
						switch x := v.Body.List[0].(type) {
						case *ast.ReturnStmt:
							if len(x.Results) == 1 {
								_, deleg = x.Results[0].(*ast.CallExpr)
							}
						case *ast.ExprStmt:
							_, deleg = x.X.(*ast.CallExpr)
						}
					}
				}
				emit(Rec{Kind: "fn", Name: v.Name.Name, Owner: owner, Line: start, End: end, BodyLines: bl, Delegate: deleg, BodyHash: bodyHash})
			case *ast.GenDecl:
				for _, s := range v.Specs {
					switch x := s.(type) {
					case *ast.TypeSpec:
						emit(Rec{Kind: "type", Name: x.Name.Name, Line: fs.Position(x.Pos()).Line, End: fs.Position(x.End()).Line})
					case *ast.ValueSpec:
						for i, n := range x.Names {
							value := ""
							if i < len(x.Values) {
								if b, ok := x.Values[i].(*ast.BasicLit); ok {
									value = strings.Trim(b.Value, "\"`")
								}
							}
							emit(Rec{Kind: v.Tok.String(), Name: n.Name, Line: fs.Position(n.Pos()).Line, End: fs.Position(n.End()).Line, Value: value})
						}
					}
				}
			}
		}
	}
	if failed {
		os.Exit(1)
	}
}
