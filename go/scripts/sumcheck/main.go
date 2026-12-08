// Command sumcheck gives the Go port the exhaustiveness checks that Rust's
// match gives Mjolnir: adding a variant must flag every switch that does not
// decide what to do with it.
//
// The port spells a Rust enum in one of two ways, and each has its checker:
//
//   - A fieldless enum is a named integer or string type with constants.
//     exhaustive (github.com/nishanths/exhaustive) checks every expression
//     switch over such a type.
//   - An enum with data is a sealed interface (one with an unexported marker
//     method) and one type per variant. gochecksumtype
//     (github.com/alecthomas/go-check-sumtype) checks every type switch over
//     an interface marked //sumtype:decl, and sealeddecl requires that marker
//     on every sealed interface so none is left unchecked.
//
// A default case satisfies both checkers, as Rust's `_` arm does, unless the
// default does nothing but panic. Port a Rust match that names its variants by
// naming them in the cases, and a `_` arm, `if let` or `matches!` with a
// default case.
//
// Usage, from go/ (and again from go/voice-worker, a separate module):
//
//	go -C scripts/sumcheck build -o "$tmp/sumcheck" . && go vet -vettool="$tmp/sumcheck" ./...
//
// To add missing //sumtype:decl markers, run the built binary from go/ with
// `-exhaustive=false -sumtype=false -fix ./...`.
//
// baseline.txt lists the switches the port had when this check arrived; see
// baseline.go. Remove a line when its switch is fixed. To regenerate it,
// empty the file, run the built binary with `-baseline-write=<absolute path
// of baseline.txt> ./...` from go/ and from go/voice-worker, then
// `LC_ALL=C sort -u -o` the file.
package main

import (
	gochecksumtype "github.com/alecthomas/go-check-sumtype"
	"github.com/nishanths/exhaustive/passes/exhaustive"
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/BrokkAi/mjolnir/go/scripts/sumcheck/sealeddecl"
)

func main() {
	// A default case stands for Rust's `_` arm (gochecksumtype's own default).
	if err := exhaustive.Analyzer.Flags.Set("d", "true"); err != nil {
		panic(err)
	}
	entries := baselineEntries()
	multichecker.Main(
		withBaseline(exhaustive.Analyzer, entries),
		withBaseline(gochecksumtype.Analyzer, entries),
		sealeddecl.Analyzer,
	)
}
