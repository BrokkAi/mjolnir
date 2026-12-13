package core

import (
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
		file := fs.AddFile(path, fs.Base(), len(data))
		var scan scanner.Scanner
		scan.Init(file, data, nil, 0)
		for {
			pos, tok, lit := scan.Scan()
			if tok == token.EOF {
				break
			}
			line := fs.Position(pos).Line
			if strings.HasSuffix(slash, "/core/worker_launch.go") && (line < 80 || line >= 1450 && line <= 1480) {
				continue
			}
			if strings.HasSuffix(slash, "/core/relay.go") && line >= 475 && line <= 496 {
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
