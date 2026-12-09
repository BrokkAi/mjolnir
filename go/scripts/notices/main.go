// Command notices writes the third-party notices of the Go build of Mjolnir
// for the release archive: the Go standard library's license, then the
// license files of every module linked into the given binaries, verbatim.
//
// It reads each binary's module list from the build information the Go
// linker records (the list `go version -m` prints), so it names exactly the
// modules that were linked, and it finds their files in the module cache
// with `go mod download -json`, which the build has already filled. A module
// without a license file at its root is an error, so a release never ships
// one silently.
//
// Usage: go run ./scripts/notices <title> <binary>...
package main

import (
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// licenseFile is a file at a module's root that holds its license or
// notices: LICENSE, LICENCE, COPYING, NOTICE and UNLICENSE, with any suffix
// (LICENSE.md, LICENSE-APACHE, COPYING.txt).
var licenseFile = regexp.MustCompile(`(?i)^(un)?(licen[cs]e|copying|notice)([._-].*)?$`)

const rule = "================================================================================"

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: notices <title> <binary>...")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

func run(title string, binaries []string) error {
	// A module path and version; two binaries of different modules (mj and
	// the voice worker) may link two versions of one module.
	type module struct{ path, version string }
	linked := map[module]bool{}
	toolchain := ""
	for _, binary := range binaries {
		info, err := buildinfo.ReadFile(binary)
		if err != nil {
			return fmt.Errorf("read build information of %s: %w", binary, err)
		}
		if toolchain == "" {
			toolchain = info.GoVersion
		} else if toolchain != info.GoVersion {
			return fmt.Errorf("%s was built with %s, the others with %s", binary, info.GoVersion, toolchain)
		}
		for _, dep := range info.Deps {
			if dep.Replace != nil {
				dep = dep.Replace
			}
			linked[module{dep.Path, dep.Version}] = true
		}
	}

	var out bytes.Buffer
	fmt.Fprintf(&out, "%s\n\n", title)
	out.WriteString("The Go build is linked from the Go standard library and the Go modules\n" +
		"below. Each section names a module and its version and gives its license\n" +
		"files as the module publishes them.\n")

	goroot, err := goOutput("env", "GOROOT")
	if err != nil {
		return err
	}
	license, err := os.ReadFile(filepath.Join(strings.TrimSpace(goroot), "LICENSE"))
	if err != nil {
		return fmt.Errorf("read the Go standard library's license: %w", err)
	}
	section(&out, "Go standard library and runtime "+toolchain, "LICENSE", license)

	modules := make([]module, 0, len(linked))
	for m := range linked {
		modules = append(modules, m)
	}
	slices.SortFunc(modules, func(a, b module) int {
		return strings.Compare(a.path+"@"+a.version, b.path+"@"+b.version)
	})
	queries := make([]string, len(modules))
	for i, m := range modules {
		queries[i] = m.path + "@" + m.version
	}
	dirs, err := moduleDirs(queries)
	if err != nil {
		return err
	}
	var unlicensed []string
	for _, m := range modules {
		path, version, dir := m.path, m.version, dirs[m.path+"@"+m.version]
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("list %s %s: %w", path, version, err)
		}
		found := false
		for _, entry := range entries {
			if entry.IsDir() || !licenseFile.MatchString(entry.Name()) {
				continue
			}
			text, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				return fmt.Errorf("read %s of %s %s: %w", entry.Name(), path, version, err)
			}
			section(&out, path+" "+version, entry.Name(), text)
			found = true
		}
		if !found {
			unlicensed = append(unlicensed, path+" "+version)
		}
	}
	if len(unlicensed) > 0 {
		return fmt.Errorf("no license file at the root of %s", strings.Join(unlicensed, ", "))
	}
	_, err = os.Stdout.Write(out.Bytes())
	return err
}

func section(out *bytes.Buffer, heading, file string, text []byte) {
	fmt.Fprintf(out, "\n%s\n%s (%s)\n%s\n\n", rule, heading, file, rule)
	out.Write(bytes.TrimRight(text, "\n"))
	out.WriteString("\n")
}

// moduleDirs finds each path@version query's directory in the module cache
// with one `go mod download -json`, which answers with one object per module.
func moduleDirs(queries []string) (map[string]string, error) {
	output, err := goOutput(append([]string{"mod", "download", "-json"}, queries...)...)
	if err != nil {
		return nil, err
	}
	dirs := map[string]string{}
	decoder := json.NewDecoder(strings.NewReader(output))
	for decoder.More() {
		var module struct {
			Path, Version, Dir, Error string
		}
		if err := decoder.Decode(&module); err != nil {
			return nil, fmt.Errorf("read go mod download's answer: %w", err)
		}
		if module.Error != "" || module.Dir == "" {
			return nil, fmt.Errorf("locate %s %s in the module cache: %s", module.Path, module.Version, module.Error)
		}
		dirs[module.Path+"@"+module.Version] = module.Dir
	}
	for _, query := range queries {
		if dirs[query] == "" {
			return nil, fmt.Errorf("go mod download did not answer for %s", query)
		}
	}
	return dirs, nil
}

func goOutput(args ...string) (string, error) {
	command := exec.Command("go", args...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(output), nil
}
