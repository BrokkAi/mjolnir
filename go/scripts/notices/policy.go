// The dependency-license policy of the Go build: which licenses a module that
// is linked into a released binary may be under. It is deny by default. A
// module's license files must be recognised texts of licenses on the allow
// list, or be named in an exception that says why they are accepted.
//
// The policy came from the Rust build's licenses/deny.toml (cargo-deny), which
// was the only gate on dependency licenses until the Rust source was removed.
// The allow list is that file's, unchanged. Its exceptions named Rust crates
// and none of them is a Go module: the workspace's own GPL-3.0-only packages
// (the Go modules of this repository are the project and are not checked as
// dependencies), the LGPL-3.0-only Anvil client (ported in
// go/internal/anvilclient, no longer a dependency), the MPL-2.0 crates
// option-ext, imbl and imbl-sized-chunks (Go uses the MIT
// github.com/benbjohnson/immutable), Wry's Android-only MPL-2.0 parser crates
// and libbz2-rs-sys under bzip2-1.0.6. The exceptions below are the ones the
// Go modules need.

package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/licensecheck"
)

// allowedLicenses are the SPDX identifiers of the reviewed permissive
// licenses. Reciprocal licenses stay scoped to named exceptions.
var allowedLicenses = []string{
	"0BSD",
	"Apache-2.0",
	"Apache-2.0 WITH LLVM-exception",
	"BSD-2-Clause",
	"BSD-3-Clause",
	"BSL-1.0",
	"CC0-1.0",
	"CDLA-Permissive-2.0",
	"ISC",
	"MIT",
	"MIT-0",
	"Unicode-3.0",
	"Unicode-DFS-2016",
	"Unlicense",
	"Zlib",
}

// minimumCoverage is the share of a license file, in percent, that must be
// the text of known licenses for the file to count as recognised. It is
// deny.toml's confidence-threshold (0.8), which cargo-deny applied when it
// had to identify a license from its text, as this always does: a Go module
// declares no license expression.
const minimumCoverage = 80.0

// exception accepts one license file of one module version that the rule
// rejects. Naming the version means an upgrade of the module brings the file
// back for review.
type exception struct {
	// module is `path@version`.
	module string
	file   string
	// allow are licenses found in the file that are accepted for it alone.
	allow []string
	// unrecognised accepts a file that is not, or is only partly, the text
	// of known licenses. Someone read it; reason says what it is.
	unrecognised bool
	reason       string
}

var exceptions = []exception{
	{
		module: "modernc.org/sqlite@v1.62.0", file: "LICENSE-SQLITE", unrecognised: true,
		reason: "SQLite's dedication of its code to the public domain, which is a statement and not a license text; " +
			"the module is SQLite translated to Go",
	},
	{
		module: "modernc.org/sqlite@v1.62.0", file: "LICENSE-3RD-PARTY.md", unrecognised: true, allow: []string{"MPL-2.0"},
		reason: "the module's inventory of every component in its module graph, with their license texts, and not a " +
			"license of its own. The MPL-2.0 text in it belongs to github.com/hashicorp/golang-lru/v2, which the " +
			"inventory lists under components that are not compiled into anything; a module that is linked is " +
			"checked here by its own files",
	},
	{
		module: "modernc.org/libc@v1.80.1", file: "LICENSE-3RD-PARTY.md", unrecognised: true,
		reason: "notices for the code the module is translated from (Go, musl libc, go-netdb, nixpkgs): BSD-3-Clause " +
			"and MIT texts around musl's own account of its contributors, which also names parts of musl under " +
			"two-clause BSD and MIT-style terms and in the public domain, so under 80% of the file is license text",
	},
	{
		module: "modernc.org/memory@v1.12.1", file: "LICENSE-LOGO", unrecognised: true,
		reason: "one link that credits the source of the project's logo image; no code is under it",
	},
}

// licenseText matches the files of licenseFile that state a license. A NOTICE
// file carries attributions a license asks to be passed on; it is shipped
// with the notices and is not itself a license to judge.
var licenseText = regexp.MustCompile(`(?i)^(un)?(licen[cs]e|copying)([._-].*)?$`)

// judge names the licenses found in one license file of module (a
// `path@version`) and says what, if anything, the policy has against it.
func judge(module, file string, text []byte) (licenses []string, problems []string) {
	coverage := licensecheck.Scan(text)
	for _, match := range coverage.Match {
		if !slices.Contains(licenses, match.ID) {
			licenses = append(licenses, match.ID)
		}
	}
	slices.Sort(licenses)
	var accepted exception
	for _, candidate := range exceptions {
		if candidate.module == module && candidate.file == file {
			accepted = candidate
		}
	}
	if !accepted.unrecognised && (len(licenses) == 0 || coverage.Percent < minimumCoverage) {
		problems = append(problems, fmt.Sprintf(
			"%s of %s is not a recognised license text (%.1f%% of it matches known licenses: %s); "+
				"read it, and if it is acceptable add an exception with the reason to go/scripts/notices/policy.go",
			file, module, coverage.Percent, orNone(licenses)))
	}
	for _, license := range licenses {
		if !slices.Contains(allowedLicenses, license) && !slices.Contains(accepted.allow, license) {
			problems = append(problems, fmt.Sprintf(
				"%s of %s is under %s, which is not on the allow list in go/scripts/notices/policy.go",
				file, module, license))
		}
	}
	return licenses, problems
}

func orNone(licenses []string) string {
	if len(licenses) == 0 {
		return "none"
	}
	return strings.Join(licenses, ", ")
}
