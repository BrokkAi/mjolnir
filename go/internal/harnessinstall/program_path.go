// Port of mj-harness-install/src/program_path.rs.

// Finding a program on a PATH value the way the operating system would run
// it.

package harnessinstall

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// defaultPathext is the extensions Windows tries when `PATHEXT` is unset.
const defaultPathext = ".COM;.EXE;.BAT;.CMD"

// namesWithExtensions is the file names to try in each PATH directory, in
// order, for program on a system whose executable extensions are listed in
// pathext (a `;`-separated list such as `.COM;.EXE`). A name that already
// carries an extension is tried as written first, as `CreateProcess` does.
func namesWithExtensions(program, pathext string) []string {
	var names []string
	if filepath.Ext(program) != "" {
		names = append(names, program)
	}
	for _, extension := range executableExtensions(pathext) {
		names = append(names, program+extension)
	}
	return names
}

// executableExtensions is the extensions listed in pathext, each with one
// leading dot, in order.
func executableExtensions(pathext string) []string {
	var extensions []string
	for _, extension := range strings.Split(pathext, ";") {
		extension = strings.TrimSpace(extension)
		if extension == "" {
			continue
		}
		extensions = append(extensions, "."+strings.TrimLeft(extension, "."))
	}
	return extensions
}

// pathext is this machine's `PATHEXT`, or the extensions Windows tries when
// it is unset.
func pathext() string {
	pathext := os.Getenv("PATHEXT")
	if strings.TrimSpace(pathext) == "" {
		return defaultPathext
	}
	return pathext
}

func candidateNames(program string) []string {
	if runtime.GOOS != "windows" {
		return []string{program}
	}
	return namesWithExtensions(program, pathext())
}

// FindProgramOnPath is the first file named program (with the platform's
// executable extensions) in a directory of path, a PATH value. A missing PATH
// (ok false) finds nothing. On Unix this does not check the execute bit.
func FindProgramOnPath(program string, path string, pathOK bool) (string, bool) {
	if !pathOK {
		return "", false
	}
	names := candidateNames(program)
	for _, directory := range filepath.SplitList(path) {
		if runtime.GOOS == "windows" && directory == "" {
			continue
		}
		for _, name := range names {
			candidate := filepath.Join(directory, name)
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				return candidate, true
			}
		}
	}
	return "", false
}

// IsExecutableFile reports whether path is a file this process could run: on
// Unix, one with an execute bit set; on Windows, which has no execute bit,
// one whose extension `PATHEXT` lists (an extensionless shell shim, such as
// npm installs beside `tool.cmd`, does not run there).
func IsExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		extension := filepath.Ext(path)
		for _, executable := range executableExtensions(pathext()) {
			if strings.EqualFold(extension, executable) {
				return true
			}
		}
		return false
	}
	return info.Mode().Perm()&0o111 != 0
}

// FindExecutableOnPath is the program a spawn of program with path as its
// PATH would run: like FindProgramOnPath, but skipping files that are not
// executable, as the system's own search does.
func FindExecutableOnPath(program string, path string, pathOK bool) (string, bool) {
	if !pathOK {
		return "", false
	}
	names := candidateNames(program)
	for _, directory := range filepath.SplitList(path) {
		if runtime.GOOS == "windows" && directory == "" {
			continue
		}
		for _, name := range names {
			if candidate := filepath.Join(directory, name); IsExecutableFile(candidate) {
				return candidate, true
			}
		}
	}
	return "", false
}

// FindAntigravityProgram is an ambient Antigravity CLI (`agy`), including
// its conventional install directory when a login shell has not added that
// directory to PATH.
func FindAntigravityProgram(ctx context.Context, environment map[string]string) (string, bool, error) {
	type found struct {
		path string
		ok   bool
		err  error
	}
	search := make(map[string]string, len(environment))
	for key, value := range environment {
		search[key] = value
	}
	result, err := core.SpawnBlockingIn(ctx, func() found {
		path, pathOK := core.LookupEnvironment(search, "PATH")
		if !pathOK {
			path, pathOK = os.LookupEnv("PATH")
		}
		if program, ok := FindExecutableOnPath("agy", path, pathOK); ok {
			resolved, err := core.Canonicalize(program)
			if err != nil {
				return found{err: fmt.Errorf("resolve Antigravity executable: %w", err)}
			}
			return found{path: resolved, ok: true}
		}
		home, homeOK := core.LookupEnvironment(search, "HOME")
		if !homeOK {
			home, homeOK = core.UserHome()
		}
		if homeOK {
			bin := filepath.Join(core.LocalDirectory(home), ".local/bin")
			if program, ok := FindExecutableOnPath("agy", bin, true); ok {
				resolved, err := core.Canonicalize(program)
				if err != nil {
					return found{err: fmt.Errorf("resolve Antigravity executable: %w", err)}
				}
				return found{path: resolved, ok: true}
			}
		}
		return found{}
	}).Join(ctx)
	if err != nil {
		return "", false, fmt.Errorf("find target Antigravity task failed: %w", err)
	}
	return result.path, result.ok, result.err
}
