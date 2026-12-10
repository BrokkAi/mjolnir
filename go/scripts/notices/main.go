// Command notices writes the third-party notices of the Go build of Mjolnir
// for the release archive: the Go standard library's license, then the
// license files of every module linked into the given binaries, verbatim.
//
// It reads each binary's module list from the build information the Go
// linker records (the list `go version -m` prints), so it names exactly the
// modules that were linked, and it finds their files in the module cache
// with `go mod download -json`, which the build has already filled.
//
// It is also the gate on dependency licenses (policy.go). A module without a
// license file at its root, or with one the policy does not accept, is an
// error, so a release never ships one silently. With -check it applies the
// same policy to the modules named on standard input, one `path@version` a
// line, and writes no notices: scripts/check-licenses.sh feeds it the modules
// of every released platform, and CI runs that on every check-in.
//
// Usage: go run ./scripts/notices <title> <binary>...
//
//	go run ./scripts/notices -check < modules
package main

import (
	"bufio"
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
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
	args := os.Args[1:]
	var err error
	switch {
	case len(args) == 1 && args[0] == "-check":
		err = check(os.Stdin, os.Stdout)
	case len(args) >= 2 && !strings.HasPrefix(args[0], "-"):
		err = run(args[0], args[1:])
	default:
		fmt.Fprintln(os.Stderr, "usage: notices <title> <binary>...\n       notices -check < modules")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "notices:", err)
		os.Exit(1)
	}
}

// module is a module path and version; two binaries of different modules (mj
// and the voice worker) may link two versions of one module.
type module struct{ path, version string }

func (m module) String() string { return m.path + "@" + m.version }

// moduleFile is one license or notice file of a module.
type moduleFile struct {
	name string
	text []byte
	// licenses are the licenses found in a file that states one (licenseText).
	licenses []string
}

func run(title string, binaries []string) error {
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
	files, err := accepted(modules)
	if err != nil {
		return err
	}
	for _, m := range modules {
		for _, file := range files[m] {
			section(&out, m.path+" "+m.version, file.name, file.text)
		}
	}
	_, err = os.Stdout.Write(out.Bytes())
	return err
}

// check applies the policy to the modules named in input, one `path@version`
// a line, and reports the licenses it found in each.
func check(input io.Reader, report io.Writer) error {
	seen := map[module]bool{}
	var modules []module
	lines := bufio.NewScanner(input)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if line == "" {
			continue
		}
		path, version, ok := strings.Cut(line, "@")
		if !ok || path == "" || version == "" {
			return fmt.Errorf("%q is not a module as path@version", line)
		}
		if m := (module{path, version}); !seen[m] {
			seen[m] = true
			modules = append(modules, m)
		}
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("read the module list: %w", err)
	}
	if len(modules) == 0 {
		return fmt.Errorf("the module list is empty")
	}
	files, err := accepted(modules)
	if err != nil {
		return err
	}
	for _, m := range modules {
		for _, file := range files[m] {
			if licenseText.MatchString(file.name) {
				if _, err := fmt.Fprintf(report, "%s\t%s\t%s\n", m, file.name, orNone(file.licenses)); err != nil {
					return err
				}
			}
		}
	}
	_, err = fmt.Fprintf(report, "%d modules: every license file is accepted by the policy\n", len(modules))
	return err
}

// accepted sorts modules and returns each one's license and notice files from
// the module cache. It fails, naming every finding, when a module has no file
// that states a license or the policy rejects one that does.
func accepted(modules []module) (map[module][]moduleFile, error) {
	slices.SortFunc(modules, func(a, b module) int {
		return strings.Compare(a.String(), b.String())
	})
	queries := make([]string, len(modules))
	for i, m := range modules {
		queries[i] = m.String()
	}
	dirs, err := moduleDirs(queries)
	if err != nil {
		return nil, err
	}
	files := map[module][]moduleFile{}
	var problems []string
	for _, m := range modules {
		dir := dirs[m.String()]
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("list %s %s: %w", m.path, m.version, err)
		}
		licensed := false
		for _, entry := range entries {
			if entry.IsDir() || !licenseFile.MatchString(entry.Name()) {
				continue
			}
			text, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				return nil, fmt.Errorf("read %s of %s %s: %w", entry.Name(), m.path, m.version, err)
			}
			file := moduleFile{name: entry.Name(), text: text}
			if licenseText.MatchString(entry.Name()) {
				licensed = true
				var found []string
				file.licenses, found = judge(m.String(), entry.Name(), text)
				problems = append(problems, found...)
			}
			files[m] = append(files[m], file)
		}
		if !licensed {
			problems = append(problems, fmt.Sprintf("%s has no license file at its root", m))
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("the dependency-license policy rejects:\n  %s", strings.Join(problems, "\n  "))
	}
	return files, nil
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
