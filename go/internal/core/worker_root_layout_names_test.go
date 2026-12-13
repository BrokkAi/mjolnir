package core

import (
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// All layout-specific names must flow through WorkerRootLayout.
func TestWorkerRootLayoutNames(t *testing.T) {
	names := []string{"launch.json", "worker-settings.json", "pending-reload.json", "fenced-pending-reload.json", "reload-candidates", "fenced-reload-candidates", "abandoned-reload-candidates", "fenced-abandoned-reload-candidates", "worker-startup.json", "worker-exit.json", "worker-fenced-startup.json", "worker-fenced-exit.json"}
	identifiers := map[string]bool{"FencedWorkerSettingsFile": true, "PendingReloadFile": true, "FencedPendingReloadFile": true, "ReloadCandidatesDir": true, "FencedReloadCandidatesDir": true, "WorkerStartupFile": true, "WorkerExitFile": true, "FencedWorkerStartupFile": true, "FencedWorkerExitFile": true}
	err := filepath.WalkDir("..", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		slash := filepath.ToSlash(path)
		base := filepath.Base(path)
		if strings.HasPrefix(base, "worker_stop") || strings.HasSuffix(slash, "/worker/launch_state.go") || strings.HasSuffix(slash, "/worker/reset_root.go") || strings.HasSuffix(slash, "/sessionruntime/session_manager_legacy_recovery.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fs := token.NewFileSet()
		var allowed [][2]int
		if strings.HasSuffix(slash, "/core/worker_launch.go") || strings.HasSuffix(slash, "/core/relay.go") || strings.HasSuffix(slash, "/worker/worker_runtime_root_owner.go") || strings.HasSuffix(slash, "/targets/targets_worker_daemon.go") {
			parsed, parseErr := parser.ParseFile(token.NewFileSet(), path, data, 0)
			if parseErr != nil {
				return parseErr
			}
			for _, decl := range parsed.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					// Frozen holder/stop/liveness controls read the legacy identity record.
					// Root reset removes legacy inputs regardless of the current layout.
					if (strings.HasSuffix(slash, "/core/worker_launch.go") && d.Name.Name == "WorkerRootLayouts") || (strings.HasSuffix(slash, "/worker/worker_runtime_root_owner.go") && d.Name.Name == "WriteControlIdentity") || (strings.HasSuffix(slash, "/targets/targets_worker_daemon.go") && d.Name.Name == "workerResetPlan") {
						allowed = append(allowed, [2]int{int(d.Pos()) - 1, int(d.End()) - 1})
					}
				case *ast.GenDecl:
					if d.Tok != token.CONST {
						continue
					}
					for _, spec := range d.Specs {
						v := spec.(*ast.ValueSpec)
						if len(v.Names) == 1 && identifiers[v.Names[0].Name] {
							allowed = append(allowed, [2]int{int(v.Pos()) - 1, int(v.End()) - 1})
						}
					}
				}
			}
		}
		file := fs.AddFile(path, fs.Base(), len(data))
		var scan scanner.Scanner
		scan.Init(file, data, nil, 0)
		for {
			pos, tok, lit := scan.Scan()
			if tok == token.EOF {
				break
			}
			line := fs.Position(pos).Line
			exempt := false
			offset := file.Offset(pos)
			for _, span := range allowed {
				if offset >= span[0] && offset < span[1] {
					exempt = true
					break
				}
			}
			if exempt {
				continue
			}
			bad := tok == token.IDENT && identifiers[lit]
			if tok == token.STRING {
				for _, name := range names {
					if strings.Contains(lit, name) {
						bad = true
						break
					}
				}
			}
			if bad {
				t.Errorf("%s:%d: use core.WorkerRootLayout (%s)", slash, line, lit)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
