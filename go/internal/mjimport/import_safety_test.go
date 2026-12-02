// Port of the tests in mj-import/src/import/safety.rs.

package mjimport

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDshImportHomeMatchesStandaloneAcpEnvironmentAndCwd(t *testing.T) {
	directory := t.TempDir()
	cwd := filepath.Join(directory, "workspace")
	overrideDir := filepath.Join(directory, "custom-acp-home")
	resolve := func(environment *string) string {
		t.Helper()
		home, ok := resolveHarnessConfigHome(core.HarnessKindDsh, environment, func() (string, bool) { return cwd, true })
		if !ok {
			t.Fatal("no DSH home resolved")
		}
		return home
	}
	importTestEqual(t, resolve(&overrideDir), overrideDir)
	importTestEqual(t, resolve(nil), filepath.Join(cwd, ".dsh-acp"))
	empty := ""
	importTestEqual(t, resolve(&empty), filepath.Join(cwd, ".dsh-acp"))
}
