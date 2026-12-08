package main

import (
	_ "embed"
	"flag"
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"
	"golang.org/x/tools/go/analysis"
)

// baseline lists the switches the port had when the check arrived and that
// still need resolving against their Rust match. A line is the file relative
// to go/, the enclosing function, and the finding, tab-separated. It names
// the missing cases, so adding a variant that a listed switch also misses is
// a new finding. Fixing a listed switch makes its line stale, which is
// reported until the line is removed, so the list only shrinks. Identical
// findings in one function share a line.
//
//go:embed baseline.txt
var baselineText string

const portModule = "github.com/BrokkAi/mjolnir/go"

var baselineWrite = flag.String("baseline-write", "",
	"append every finding's baseline line to this file instead of checking against the baseline (run the binary directly, not through go vet, then sort -u the file)")

var (
	writeMu sync.Mutex
	// "(from /abs/path:line:col)" in gochecksumtype's message moves with
	// unrelated edits.
	fromLocation = regexp.MustCompile(` \(from [^)]*\)`)
)

func baselineEntries() map[string]bool {
	entries := map[string]bool{}
	for line := range strings.SplitSeq(baselineText, "\n") {
		if line != "" {
			entries[line] = true
		}
	}
	return entries
}

// withBaseline runs inner and reports only the findings the baseline does not
// list, plus the baseline lines for this package's files that no longer match
// a finding.
func withBaseline(inner *analysis.Analyzer, entries map[string]bool) *analysis.Analyzer {
	outer := *inner
	outer.Run = func(pass *analysis.Pass) (any, error) {
		var found []analysis.Diagnostic
		innerPass := *pass
		innerPass.Analyzer = inner
		innerPass.Report = func(d analysis.Diagnostic) { found = append(found, d) }
		result, err := inner.Run(&innerPass)
		if err != nil {
			return result, err
		}
		matched := map[string]bool{}
		var lines []string
		for _, d := range found {
			line := baselineLine(pass, d)
			if *baselineWrite != "" {
				lines = append(lines, line)
				continue
			}
			if entries[line] {
				matched[line] = true
				continue
			}
			pass.Report(d)
		}
		if *baselineWrite != "" {
			return result, appendLines(*baselineWrite, lines)
		}
		files := map[string]*ast.File{}
		for _, file := range pass.Files {
			files[relativeFile(pass.Fset.File(file.Pos()).Name())] = file
		}
		for entry := range entries {
			file, ok := files[strings.SplitN(entry, "\t", 2)[0]]
			if ok && !matched[entry] && strings.Contains(entry, "\t"+inner.Name+":") {
				pass.Reportf(file.Package, "stale sumcheck baseline line, remove it from go/scripts/sumcheck/baseline.txt: %q", entry)
			}
		}
		return result, nil
	}
	return &outer
}

func baselineLine(pass *analysis.Pass, d analysis.Diagnostic) string {
	name := pass.Fset.File(d.Pos).Name()
	message := fromLocation.ReplaceAllString(d.Message, "")
	return relativeFile(name) + "\t" + enclosingFunc(pass, d) + "\t" + pass.Analyzer.Name + ": " + message
}

// enclosingFunc names the function declaration holding the finding, with its
// receiver type, or "-" outside any function.
func enclosingFunc(pass *analysis.Pass, d analysis.Diagnostic) string {
	for _, file := range pass.Files {
		if d.Pos < file.Pos() || d.Pos >= file.End() {
			continue
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || d.Pos < fn.Pos() || d.Pos >= fn.End() {
				continue
			}
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				return "(" + types.ExprString(fn.Recv.List[0].Type) + ")." + fn.Name.Name
			}
			return fn.Name.Name
		}
	}
	return "-"
}

// relativeFile is the path below go/ (the directory whose go.mod declares
// portModule, which also holds the voice-worker module), with forward
// slashes, so baseline lines do not depend on the checkout location.
func relativeFile(name string) string {
	for dir := filepath.Dir(name); ; dir = filepath.Dir(dir) {
		if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil && modfile.ModulePath(data) == portModule {
			if rel, err := filepath.Rel(dir, name); err == nil {
				return filepath.ToSlash(rel)
			}
		}
		if filepath.Dir(dir) == dir {
			return filepath.ToSlash(name)
		}
	}
}

func appendLines(path string, lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("open baseline output: %w", err)
	}
	if _, err := file.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		file.Close()
		return fmt.Errorf("write baseline output: %w", err)
	}
	return file.Close()
}
