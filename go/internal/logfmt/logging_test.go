// Tests of the Go-only crate-target table in logging.go, and that its Rust
// debug quoting matches core's.

package logfmt

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Every Mjolnir package logs under the crate name Rust gives the code it
// ports; a package missing from the table would log under its Go name
// instead, which no RUST_LOG directive written for the Rust build selects.
func TestEveryGoPackageLogsUnderItsRustCrateName(t *testing.T) {
	root := filepath.Join("..", "..")
	found := 0
	for _, parent := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, parent), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				return nil
			}
			name := entry.Name()
			if path != filepath.Join(root, parent) &&
				(name == "testdata" || name == "assets" || name == "data" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			files, err := filepath.Glob(filepath.Join(path, "*.go"))
			if err != nil {
				return err
			}
			production := false
			for _, file := range files {
				production = production || !strings.HasSuffix(file, "_test.go")
			}
			if !production {
				return nil
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			found++
			local := filepath.ToSlash(relative)
			if _, ok := goPackageCrates[local]; !ok {
				t.Errorf("%s has no Rust crate in goPackageCrates", local)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found < len(goPackageCrates)/2 {
		t.Fatalf("found only %d packages under internal and cmd; the walk is not reaching them", found)
	}
	// mj-cli is the binary `mj`: its records are `mj::...`, not `mj_cli`.
	for function, crate := range map[string]string{
		"github.com/BrokkAi/mjolnir/go/internal/cli.run":                   "mj",
		"github.com/BrokkAi/mjolnir/go/internal/mjimport.(*Importer).Run":  "mj_import",
		"github.com/BrokkAi/mjolnir/go/internal/workerstaging.stageWorker": "mj_worker_staging",
		"github.com/BrokkAi/mjolnir/go/internal/logfmt.Handle":             "mj_worker",
	} {
		if got := goPackageCrate(function); got != crate {
			t.Errorf("%s logs under %q, want %q", function, got, crate)
		}
	}
}

// logfmt imports only the standard library, so it keeps its own copy of
// core's Rust Debug quoting; the copies must agree on every scalar value.
func TestRustDebugStringMatchesCore(t *testing.T) {
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		text := "a" + string(r) + "b"
		if got, want := rustDebugString(text), core.RustDebugString(text); got != want {
			t.Fatalf("U+%04X: logfmt quotes %s, core quotes %s", r, got, want)
		}
	}
	for _, text := range []string{"\xff", "\xc3", "a\xe2\x82b", "\xed\xa0\x80"} {
		if got, want := rustDebugString(text), core.RustDebugString(text); got != want {
			t.Fatalf("%q: logfmt quotes %s, core quotes %s", text, got, want)
		}
	}
}
