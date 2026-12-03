// Tests of the Go-only crate-target table in logging.go.

package workerbin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every Mjolnir package logs under the crate name Rust gives the code it
// ports; a package missing from the table would log under its Go name
// instead, which no RUST_LOG directive written for the Rust build selects.
func TestEveryGoPackageLogsUnderItsRustCrateName(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, parent := range []string{"internal", "cmd"} {
		entries, err := os.ReadDir(filepath.Join(root, parent))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			files, err := filepath.Glob(filepath.Join(root, parent, entry.Name(), "*.go"))
			if err != nil {
				t.Fatal(err)
			}
			production := false
			for _, file := range files {
				production = production || !strings.HasSuffix(file, "_test.go")
			}
			if !production {
				continue
			}
			local := parent + "/" + entry.Name()
			if _, ok := goPackageCrates[local]; !ok {
				t.Errorf("%s has no Rust crate in goPackageCrates", local)
			}
		}
	}
	// mj-cli is the binary `mj`: its records are `mj::...`, not `mj_cli`.
	for function, crate := range map[string]string{
		"github.com/BrokkAi/mjolnir/go/internal/cli.run":                   "mj",
		"github.com/BrokkAi/mjolnir/go/internal/mjimport.(*Importer).Run":  "mj_import",
		"github.com/BrokkAi/mjolnir/go/internal/workerstaging.stageWorker": "mj_worker_staging",
	} {
		if got := goPackageCrate(function); got != crate {
			t.Errorf("%s logs under %q, want %q", function, got, crate)
		}
	}
}
