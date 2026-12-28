// Port of mj-harness-install/src/program_path.rs.

// Finding a program on a PATH value the way the operating system would run
// it.

package harnessinstall

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// FindProgramOnPath is the first file named program (with the platform's
// executable extensions) in a directory of path, a PATH value. A missing PATH
// (ok false) finds nothing. On Unix this does not check the execute bit.
func FindProgramOnPath(program string, path string, pathOK bool) (string, bool) {
	if !pathOK {
		return "", false
	}
	for candidate := range core.ProgramPathCandidates(program, path) {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, true
		}
	}
	return "", false
}

// FindExecutableOnPath is the program a spawn of program with path as its
// PATH would run: like FindProgramOnPath, but skipping files that are not
// executable, as the system's own search does.
func FindExecutableOnPath(program string, path string, pathOK bool) (string, bool) {
	if !pathOK {
		return "", false
	}
	for candidate := range core.ProgramPathCandidates(program, path) {
		if core.IsExecutableFile(candidate) {
			return candidate, true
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
