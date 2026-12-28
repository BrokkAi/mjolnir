package core

import (
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// ProgramPathCandidates yields the names to inspect for a bare program in
// PATH order, including each executable extension on Windows.
func ProgramPathCandidates(program, path string) iter.Seq[string] {
	return func(yield func(string) bool) {
		names := candidateNames(program)
		for _, directory := range filepath.SplitList(path) {
			if runtime.GOOS == "windows" && directory == "" {
				continue
			}
			for _, name := range names {
				if !yield(filepath.Join(directory, name)) {
					return
				}
			}
		}
	}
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
