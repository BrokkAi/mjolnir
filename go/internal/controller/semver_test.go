// Go-only: checks semver.go against what Rust's `semver` crate (1.0.28, the
// version Cargo.lock pins) printed for the same inputs.

package controller

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// TestSemverMatchesTheCrateOnParsingAndOrdering compares semverParse, String
// and semverCompare with testdata/semver/version-parse-and-order.txt, which a
// small Rust program wrote by running `semver::Version::parse` and `cmp` on
// these inputs: the message of each refusal, the pre-release and build
// metadata of each accepted version, and the ordering of a list that mixes
// pre-releases and build metadata.
func TestSemverMatchesTheCrateOnParsingAndOrdering(t *testing.T) {
	inputs := []string{
		"", "1", "1.", "1.2", "1.2.", "1.2.3", "01.2.3", "1.02.3", "1.2.03", "1.2.3-", "1.2.3+", "1.2.3-+x",
		"1.2.3-alpha", "1.2.3-alpha.1", "1.2.3-01", "1.2.3-0", "1.2.3-a..b", "1.2.3-a.", "1.2.3+build.5", "1.2.3+a..b",
		"1.2.3x", "1.2.3 ", " 1.2.3", "1.2.3-rc.1+b", "1.2.3-rc.1+", "x.2.3", "1.x.3", "1.2.x", "1..3", "1.2.3.4",
		"18446744073709551615.0.0", "18446744073709551616.0.0", "1.2.3-é", "1.2.3+é", "1.2.3-a_b", "é", "1.é.3", "'", "1.'.3",
		"1.2.3-0.0", "1.2.3-00", "1.2.3+00", "1.2.3--", "1.2.3+-", "\\", "1.\x00.3", "1.2.3\x00",
	}
	var rendered strings.Builder
	for _, input := range inputs {
		version, err := semverParse(input)
		if err != nil {
			fmt.Fprintf(&rendered, "%s => err %s\n", core.RustDebugString(input), err)
			continue
		}
		fmt.Fprintf(&rendered, "%s => ok %s pre=%s build=%s\n", core.RustDebugString(input), version,
			core.RustDebugString(version.pre), core.RustDebugString(version.build))
	}
	ordered := []string{
		"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1",
		"1.0.0", "1.0.0+a", "1.0.0+b", "1.0.0+b.1", "1.0.0+1", "1.0.0+01", "1.0.0+2", "1.0.1", "1.1.0", "2.0.0",
	}
	for _, left := range ordered {
		fmt.Fprintf(&rendered, "%s ", left)
		for _, right := range ordered {
			switch order := semverCompare(mustSemver(t, left), mustSemver(t, right)); {
			case order < 0:
				rendered.WriteByte('<')
			case order > 0:
				rendered.WriteByte('>')
			default:
				rendered.WriteByte('=')
			}
		}
		rendered.WriteByte('\n')
	}
	expected, err := os.ReadFile("testdata/semver/version-parse-and-order.txt")
	requireNoError(t, err)
	if rendered.String() != string(expected) {
		t.Fatalf("semver output differs from the crate's:\n%s\nwant:\n%s", rendered.String(), expected)
	}
}
