// Command gotypes lists the type declarations of every non-test Go file under
// a root directory, with struct fields and tags, methods, constants and the
// string literals inside marshalling code, as JSON on stdout. It uses only
// go/parser; it never type-checks or builds the packages it reads.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type Field struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Tag      string `json:"tag"`
	Embedded bool   `json:"embedded"`
}

// MarshalField is one member a serdeObject-style MarshalJSON writes:
// object.field("k", v) always, object.fieldUnless(cond, "k", v) when !cond.
type MarshalField struct {
	Key  string `json:"key"`
	Mode string `json:"mode"`
	Cond string `json:"cond,omitempty"`
}

type Const struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
	Expr  string `json:"expr"`
}

type Type struct {
	Name          string         `json:"name"`
	Dir           string         `json:"dir"`
	File          string         `json:"file"`
	Line          int            `json:"line"`
	Kind          string         `json:"kind"`
	Alias         bool           `json:"alias,omitempty"`
	Generic       bool           `json:"generic,omitempty"`
	Underlying    string         `json:"underlying,omitempty"`
	Fields        []Field        `json:"fields,omitempty"`
	Methods       []string       `json:"methods,omitempty"`
	Consts        []Const        `json:"consts,omitempty"`
	Literals      []string       `json:"literals,omitempty"`
	IfaceMeths    []string       `json:"iface_methods,omitempty"`
	Markers       []string       `json:"markers,omitempty"`
	DecodeCalls   []string       `json:"decode_calls,omitempty"`
	Refs          []string       `json:"refs,omitempty"`
	AnonFields    []Field        `json:"anon_fields,omitempty"`
	MarshalFields []MarshalField `json:"marshal_fields,omitempty"`
	OmitKeys      []string       `json:"omit_keys,omitempty"`
	MarshalAnon   []Field        `json:"marshal_anon,omitempty"`
	MarshalRefs   []string       `json:"marshal_refs,omitempty"`
	MarshalPlain  bool           `json:"marshal_plain,omitempty"`
}

var funcName = regexp.MustCompile(`(?i)(json|marshal|toml|text|serde|decode|encode|string|parse|variant|wire)`)

func main() {
	root := os.Args[1]
	fset := token.NewFileSet()
	types_ := map[string]*Type{} // key dir + "." + name
	methodLits := map[string]map[string]bool{}
	funcLits := map[string]map[string]bool{} // dir -> func name -> literals joined later
	type fn struct {
		dir, name string
		lits      []string
	}
	var funcs []fn
	var order []string
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			base := info.Name()
			if base == "testdata" || base == "vendor" || base == "parity" || base == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			fmt.Fprintln(os.Stderr, "parse:", err)
			return nil
		}
		dir, _ := filepath.Rel(root, filepath.Dir(path))
		rel, _ := filepath.Rel(root, path)
		ast.Inspect(f, func(n ast.Node) bool {
			if st, ok := n.(*ast.StructType); ok {
				var keys []string
				for _, fl := range st.Fields.List {
					if fl.Tag == nil {
						continue
					}
					tag, _ := strconv.Unquote(fl.Tag.Value)
					for _, k := range []string{"json", "toml"} {
						if i := strings.Index(tag, k+`:"`); i >= 0 {
							name := strings.Split(tag[i+len(k)+2:], `"`)[0]
							name = strings.Split(name, ",")[0]
							if name != "" && name != "-" {
								keys = append(keys, name)
							}
						}
					}
				}
				if len(keys) > 0 {
					anonStructs = append(anonStructs, AnonStruct{dir, rel, fset.Position(st.Pos()).Line, keys})
				}
			}
			return true
		})
		fileLits[rel] = map[string]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING {
				if s, err := strconv.Unquote(bl.Value); err == nil && len(s) > 0 && len(s) <= 60 && !strings.ContainsAny(s, "\n\t ") {
					fileLits[rel][s] = true
				}
			}
			return true
		})
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok == token.TYPE {
					for _, spec := range d.Specs {
						ts := spec.(*ast.TypeSpec)
						t := &Type{Name: ts.Name.Name, Dir: dir, File: rel, Line: fset.Position(ts.Pos()).Line, Alias: ts.Assign.IsValid(), Generic: ts.TypeParams != nil}
						switch x := ts.Type.(type) {
						case *ast.StructType:
							t.Kind = "struct"
							for _, fl := range x.Fields.List {
								tag := ""
								if fl.Tag != nil {
									tag, _ = strconv.Unquote(fl.Tag.Value)
								}
								ty := types.ExprString(fl.Type)
								if len(fl.Names) == 0 {
									t.Fields = append(t.Fields, Field{Name: strings.TrimLeft(ty, "*"), Type: ty, Tag: tag, Embedded: true})
								}
								for _, n := range fl.Names {
									t.Fields = append(t.Fields, Field{Name: n.Name, Type: ty, Tag: tag})
								}
							}
						case *ast.InterfaceType:
							t.Kind = "interface"
							for _, m := range x.Methods.List {
								for _, n := range m.Names {
									t.IfaceMeths = append(t.IfaceMeths, n.Name)
								}
							}
						default:
							t.Kind = "named"
							t.Underlying = types.ExprString(ts.Type)
						}
						key := dir + "\x00" + t.Name
						if _, dup := types_[key]; !dup {
							types_[key] = t
							order = append(order, key)
						}
					}
				}
				if d.Tok == token.CONST {
					collectConsts(d, types_, dir)
				}
			case *ast.FuncDecl:
				var lits []string
				if d.Body != nil && funcName.MatchString(d.Name.Name) {
					ast.Inspect(d.Body, func(n ast.Node) bool {
						if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING {
							if s, err := strconv.Unquote(bl.Value); err == nil {
								lits = append(lits, s)
							}
						}
						return true
					})
				}
				var calls []string
				if d.Body != nil {
					ast.Inspect(d.Body, func(n ast.Node) bool {
						call, ok := n.(*ast.CallExpr)
						if !ok {
							return true
						}
						name := types.ExprString(call.Fun)
						lname := strings.ToLower(name)
						switch {
						case strings.HasSuffix(name, "DisallowUnknownFields"):
							calls = append(calls, "DisallowUnknownFields")
						case strings.Contains(lname, "strict") || (strings.Contains(lname, "decode") && len(call.Args) >= 2 && types.ExprString(call.Args[len(call.Args)-1]) == "true") || strings.Contains(lname, "rejectunknown") || strings.Contains(lname, "disallow") || strings.Contains(lname, "deny"):
							last := ""
							if len(call.Args) > 0 {
								last = types.ExprString(call.Args[len(call.Args)-1])
							}
							calls = append(calls, name+"("+last+")")
						}
						return true
					})
				}
				if d.Recv != nil && len(d.Recv.List) == 1 {
					rt := types.ExprString(d.Recv.List[0].Type)
					rt = strings.TrimLeft(rt, "*")
					if i := strings.Index(rt, "["); i >= 0 {
						rt = rt[:i]
					}
					key := dir + "\x00" + rt
					if methodLits[key] == nil {
						methodLits[key] = map[string]bool{}
					}
					for _, l := range lits {
						methodLits[key][l] = true
					}
					pendingMethods = append(pendingMethods, [2]string{key, d.Name.Name})
					if strings.HasPrefix(d.Name.Name, "Marshal") && d.Body != nil {
						ast.Inspect(d.Body, func(n ast.Node) bool {
							if ds, ok := n.(*ast.DeclStmt); ok {
								if gd, ok := ds.Decl.(*ast.GenDecl); ok && gd.Tok == token.TYPE {
									marshalPlain[key] = true
								}
							}
							return true
						})
						bi := scanBody(d.Body)
						marshalAnon[key] = append(marshalAnon[key], bi.anon...)
						if marshalIdents[key] == nil {
							marshalIdents[key] = map[string]bool{}
						}
						for id := range bi.idents {
							marshalIdents[key][id] = true
						}
						ast.Inspect(d.Body, func(n ast.Node) bool {
							call, ok := n.(*ast.CallExpr)
							if !ok {
								return true
							}
							if strings.Contains(strings.ToLower(types.ExprString(call.Fun)), "omit") {
								for _, a := range call.Args {
									if bl, ok := a.(*ast.BasicLit); ok && bl.Kind == token.STRING {
										if v, err := strconv.Unquote(bl.Value); err == nil {
											if omitKeys[key] == nil {
												omitKeys[key] = map[string]bool{}
											}
											omitKeys[key][v] = true
										}
									}
								}
							}
							return true
						})
						marshalFields[key] = append(marshalFields[key], collectMembers(d.Body)...)
					}
					methodBody[key] = mergeBody(methodBody[key], scanBody(d.Body))
					if methodCalls[key] == nil {
						methodCalls[key] = map[string]bool{}
					}
					for _, c := range calls {
						methodCalls[key][c] = true
					}
				} else {
					funcs = append(funcs, fn{dir, d.Name.Name, lits})
					funcBodies = append(funcBodies, struct {
						dir, name string
						info      *bodyInfo
					}{dir, d.Name.Name, scanBody(d.Body)})
					funcCalls = append(funcCalls, struct {
						dir, name string
						calls     []string
					}{dir, d.Name.Name, calls})
				}
			}
		}
		return nil
	})
	_ = funcLits
	for _, pc := range pendingConsts {
		if t := types_[pc.dir+"\x00"+pc.typ]; t != nil {
			t.Consts = append(t.Consts, pc.c)
		}
	}
	for _, pm := range pendingMethods {
		if t := types_[pm[0]]; t != nil {
			t.Methods = append(t.Methods, pm[1])
			if strings.HasPrefix(pm[1], "is") || strings.HasPrefix(pm[1], "Is") {
				t.Markers = append(t.Markers, pm[1])
			}
		}
	}
	out := make([]*Type, 0, len(order))
	for _, key := range order {
		t := types_[key]
		lits := map[string]bool{}
		for l := range methodLits[key] {
			lits[l] = true
		}
		// Free functions whose name mentions the type (UnmarshalFooJSON, fooNames).
		for _, f := range funcs {
			if related(f.dir, f.name, t) {
				for _, l := range f.lits {
					lits[l] = true
				}
			}
		}
		for l := range lits {
			if len(l) <= 80 {
				t.Literals = append(t.Literals, l)
			}
		}
		calls := map[string]bool{}
		for c := range methodCalls[key] {
			calls[c] = true
		}
		for _, f := range funcCalls {
			if related(f.dir, f.name, t) {
				for _, c := range f.calls {
					calls[c] = true
				}
			}
		}
		for c := range calls {
			t.DecodeCalls = append(t.DecodeCalls, c)
		}
		sort.Strings(t.DecodeCalls)
		t.MarshalFields = marshalFields[key]
		t.MarshalAnon = marshalAnon[key]
		t.MarshalPlain = marshalPlain[key]
		for id := range marshalIdents[key] {
			if id != t.Name && types_[t.Dir+"\x00"+id] != nil && types_[t.Dir+"\x00"+id].Kind == "struct" {
				t.MarshalRefs = append(t.MarshalRefs, id)
			}
		}
		sort.Strings(t.MarshalRefs)
		for k := range omitKeys[key] {
			t.OmitKeys = append(t.OmitKeys, k)
		}
		sort.Strings(t.OmitKeys)
		bi := mergeBody(nil, &bodyInfo{idents: map[string]bool{}})
		if m := methodBody[key]; m != nil {
			bi = mergeBody(bi, m)
		}
		for _, f := range funcBodies {
			if related(f.dir, f.name, t) {
				bi = mergeBody(bi, f.info)
			}
		}
		for id := range bi.idents {
			if id != t.Name && types_[t.Dir+"\x00"+id] != nil && types_[t.Dir+"\x00"+id].Kind == "struct" {
				t.Refs = append(t.Refs, id)
			}
		}
		sort.Strings(t.Refs)
		t.AnonFields = bi.anon
		sort.Strings(t.Literals)
		sort.Strings(t.Methods)
		out = append(out, t)
	}
	files := map[string][]string{}
	for f, set := range fileLits {
		for l := range set {
			files[f] = append(files[f], l)
		}
		sort.Strings(files[f])
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	enc.Encode(map[string]any{"types": out, "file_literals": files, "anon_structs": anonStructs})
}

var pendingMethods [][2]string

// AnonStruct is any struct type with json tags, named or not, anywhere in a
// file; Rust function-local serde types have no top-level Go counterpart.
type AnonStruct struct {
	Dir  string   `json:"dir"`
	File string   `json:"file"`
	Line int      `json:"line"`
	Keys []string `json:"keys"`
}

var anonStructs []AnonStruct

// related reports whether a package-level function is part of t's wire
// code: it names t and a marshalling-ish word.
func related(dir, name string, t *Type) bool {
	return dir == t.Dir && len(t.Name) >= 4 && funcName.MatchString(name) &&
		strings.Contains(strings.ToLower(name), strings.ToLower(t.Name))
}

type bodyInfo struct {
	idents map[string]bool
	anon   []Field
}

var methodBody = map[string]*bodyInfo{}
var marshalFields = map[string][]MarshalField{}
var omitKeys = map[string]map[string]bool{}
var marshalAnon = map[string][]Field{}
var marshalPlain = map[string]bool{}
var marshalIdents = map[string]map[string]bool{}
var funcBodies = []struct {
	dir, name string
	info      *bodyInfo
}{}

func scanBody(body *ast.BlockStmt) *bodyInfo {
	bi := &bodyInfo{idents: map[string]bool{}}
	if body == nil {
		return bi
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			bi.idents[x.Name] = true
		case *ast.StructType:
			for _, fl := range x.Fields.List {
				tag := ""
				if fl.Tag != nil {
					tag, _ = strconv.Unquote(fl.Tag.Value)
				}
				ty := types.ExprString(fl.Type)
				if len(fl.Names) == 0 {
					bi.anon = append(bi.anon, Field{Name: strings.TrimLeft(ty, "*"), Type: ty, Tag: tag, Embedded: true})
				}
				for _, nm := range fl.Names {
					bi.anon = append(bi.anon, Field{Name: nm.Name, Type: ty, Tag: tag})
				}
			}
		}
		return true
	})
	return bi
}

func mergeBody(dst, src *bodyInfo) *bodyInfo {
	if dst == nil {
		dst = &bodyInfo{idents: map[string]bool{}}
	}
	for k := range src.idents {
		dst.idents[k] = true
	}
	dst.anon = append(dst.anon, src.anon...)
	return dst
}

var fileLits = map[string]map[string]bool{}
var methodCalls = map[string]map[string]bool{}
var funcCalls = []struct {
	dir, name string
	calls     []string
}{}

func collectConsts(d *ast.GenDecl, ts map[string]*Type, dir string) {
	var lastType string
	var lastExprs []ast.Expr
	for idx, spec := range d.Specs {
		vs := spec.(*ast.ValueSpec)
		if vs.Type != nil {
			lastType = types.ExprString(vs.Type)
			lastExprs = vs.Values
		} else if len(vs.Values) > 0 {
			lastType = ""
			lastExprs = vs.Values
		}
		for i, n := range vs.Names {
			c := Const{Name: n.Name}
			typ := lastType
			if i < len(lastExprs) {
				c.Expr = types.ExprString(lastExprs[i])
				c.Value = evalConst(lastExprs[i], idx)
				if call, ok := lastExprs[i].(*ast.CallExpr); ok && lastType == "" && len(call.Args) == 1 {
					typ = types.ExprString(call.Fun)
					c.Value = evalConst(call.Args[0], idx)
				}
			}
			if typ != "" {
				pendingConsts = append(pendingConsts, pendingConst{dir, typ, c})
			}
		}
	}
}

type pendingConst struct {
	dir, typ string
	c        Const
}

var pendingConsts []pendingConst

func evalConst(e ast.Expr, iota int) any {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			s, err := strconv.Unquote(x.Value)
			if err == nil {
				return s
			}
		}
		if x.Kind == token.INT {
			n, err := strconv.ParseInt(x.Value, 0, 64)
			if err == nil {
				return n
			}
		}
	case *ast.Ident:
		if x.Name == "iota" {
			return int64(iota)
		}
	case *ast.ParenExpr:
		return evalConst(x.X, iota)
	case *ast.BinaryExpr:
		l, r := evalConst(x.X, iota), evalConst(x.Y, iota)
		li, lok := l.(int64)
		ri, rok := r.(int64)
		if lok && rok {
			switch x.Op {
			case token.ADD:
				return li + ri
			case token.SUB:
				return li - ri
			case token.SHL:
				return li << uint(ri)
			case token.MUL:
				return li * ri
			}
		}
	}
	return nil
}

// collectMembers lists the members a hand-written marshaller writes, from
// serdeObject calls (field, fieldUnless, member), jsonvalue.Member and
// transcriptMember literals, and Object.Set calls. A member under an if,
// switch, case or loop is "conditional"; fieldUnless is "unless".
func collectMembers(body *ast.BlockStmt) []MarshalField {
	var out []MarshalField
	depth := 0
	lit := func(e ast.Expr) (string, bool) {
		bl, ok := e.(*ast.BasicLit)
		if !ok || bl.Kind != token.STRING {
			return "", false
		}
		v, err := strconv.Unquote(bl.Value)
		return v, err == nil
	}
	mode := func() string {
		if depth > 0 {
			return "conditional"
		}
		return "always"
	}
	var walk func(n ast.Node)
	walk = func(n ast.Node) {
		if n == nil {
			return
		}
		switch x := n.(type) {
		case *ast.IfStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SelectStmt:
			depth++
			ast.Inspect(n, func(c ast.Node) bool {
				if c == nil || c == n {
					return true
				}
				switch c.(type) {
				case *ast.IfStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SelectStmt:
					walk(c)
					return false
				}
				visit(c, mode, lit, &out)
				return true
			})
			depth--
			_ = x
			return
		}
		visit(n, mode, lit, &out)
		ast.Inspect(n, func(c ast.Node) bool {
			if c == nil || c == n {
				return true
			}
			switch c.(type) {
			case *ast.IfStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SelectStmt:
				walk(c)
				return false
			}
			visit(c, mode, lit, &out)
			return true
		})
	}
	walk(body)
	return out
}

func visit(n ast.Node, mode func() string, lit func(ast.Expr) (string, bool), out *[]MarshalField) {
	switch x := n.(type) {
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if !ok {
			return
		}
		switch sel.Sel.Name {
		case "field", "member":
			if len(x.Args) >= 1 {
				if k, ok := lit(x.Args[0]); ok {
					*out = append(*out, MarshalField{Key: k, Mode: mode()})
				}
			}
		case "fieldUnless":
			if len(x.Args) >= 2 {
				if k, ok := lit(x.Args[1]); ok {
					*out = append(*out, MarshalField{Key: k, Mode: "unless", Cond: types.ExprString(x.Args[0])})
				}
			}
		case "Set":
			if len(x.Args) >= 1 {
				if k, ok := lit(x.Args[0]); ok {
					*out = append(*out, MarshalField{Key: k, Mode: mode()})
				}
			}
		}
	case *ast.CompositeLit:
		name := ""
		if x.Type != nil {
			name = types.ExprString(x.Type)
		}
		if !(strings.HasSuffix(name, "Member") || strings.HasSuffix(name, "transcriptMember") || (x.Type == nil && len(x.Elts) == 2)) {
			return
		}
		for i, el := range x.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Key" {
					if k, ok := lit(kv.Value); ok {
						*out = append(*out, MarshalField{Key: k, Mode: mode()})
					}
				}
			} else if i == 0 {
				if k, ok := lit(el); ok {
					*out = append(*out, MarshalField{Key: k, Mode: mode()})
				}
			}
		}
	}
}
