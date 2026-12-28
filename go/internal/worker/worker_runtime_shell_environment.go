// Port of mj-worker/src/worker_runtime/shell_environment.rs.

// Session shell hooks and safely published executable wrappers.

package worker

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func shellEnvironmentScript(root string) string {
	return `if [ -n "${MJ_ORIGINAL_BASH_ENV:-}" ] && [ "${MJ_ORIGINAL_BASH_ENV}" != "${BASH_ENV:-}" ] && [ -r "${MJ_ORIGINAL_BASH_ENV}" ]; then
    . "${MJ_ORIGINAL_BASH_ENV}"
fi
if [ -n "${MJ_GITHUB_CLI_BIN:-}" ]; then
    if [ "${MJ_GITHUB_CREDENTIALS:-}" = disabled ]; then
        unset GH_TOKEN GITHUB_TOKEN GH_ENTERPRISE_TOKEN GITHUB_ENTERPRISE_TOKEN
        unset GIT_CONFIG_COUNT GIT_SSH GIT_SSH_COMMAND
        export GIT_CONFIG_PARAMETERS=` + core.PosixQuote(sessionGitConfigParameters(root)) + `
        GH_CONFIG_DIR=` + shellGhConfigWithoutCredentials() + `
        GIT_CONFIG_GLOBAL=$MJ_GITHUB_CLI_BIN/../gitconfig
        GIT_CONFIG_NOSYSTEM=1
        GIT_TERMINAL_PROMPT=0
        GIT_ASKPASS=/bin/false
        export GH_CONFIG_DIR GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM GIT_TERMINAL_PROMPT GIT_ASKPASS
    fi
fi

`
}

// shellGhConfigWithoutCredentials is ghSharedConfigWithoutCredentials as
// shellEnvironmentScript spells it.
func shellGhConfigWithoutCredentials() string {
	if sessionLaunchersArePrograms {
		return "$MJ_GITHUB_CLI_BIN/../gh-without-credentials"
	}
	return ghConfigWithoutCredentials
}

const (
	shellEnvironmentOwned     = "MJ_SESSION_BASH_ENV"
	shellEnvironmentReference = "${MJ_SESSION_BASH_ENV}"
)

// shellEnvironmentConfigureIfNeeded leaves the environment alone when Git
// setup already installed a shell hook, which restores both launcher paths.
func shellEnvironmentConfigureIfNeeded(path string, environment map[string]string) error {
	if configured, _ := core.LookupEnvironment(environment, "BASH_ENV"); configured == shellEnvironmentReference {
		if owned, ok := core.LookupEnvironment(environment, shellEnvironmentOwned); ok {
			if info, err := os.Stat(owned); err == nil && info.Mode().IsRegular() {
				return nil
			}
		}
	}
	return shellEnvironmentConfigure(path, environment)
}

// shellEnvironmentConfigure installs the session's BASH_ENV hook at `path`
// and points BASH_ENV at it through MJ_SESSION_BASH_ENV, keeping a
// user-supplied hook as MJ_ORIGINAL_BASH_ENV.
func shellEnvironmentConfigure(path string, environment map[string]string) error {
	const original = "MJ_ORIGINAL_BASH_ENV"
	const owned = shellEnvironmentOwned
	const reference = shellEnvironmentReference
	if metadata, err := os.Lstat(path); err == nil && core.ModeIsLink(metadata.Mode()) {
		return fmt.Errorf("session shell environment %s is a symbolic link", path)
	}
	if err := core.AtomicWriteExisting(path, []byte(shellEnvironmentScript(filepath.Dir(path))+launcherPathShell())); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	text := path
	// Git preparation and cache preparation can both install this hook. Never
	// chain one generated hook to another: a restart could make a cycle.
	var chosen *string
	if configured, ok := core.LookupEnvironment(environment, "BASH_ENV"); ok {
		ownedValue, hasOwned := core.LookupEnvironment(environment, owned)
		if configured != reference && configured != text && (!hasOwned || ownedValue != configured) {
			chosen = &configured
		}
	}
	if chosen == nil {
		if previous, ok := core.LookupEnvironment(environment, original); ok {
			chosen = &previous
		}
	}
	if chosen != nil {
		applyEnvOverrides(environment, map[string]string{original: *chosen})
	} else {
		removeEnvKey(environment, original)
	}
	applyEnvOverrides(environment, map[string]string{owned: text})
	// Bash expands BASH_ENV before opening it. Indirection prevents dollar
	// signs or command substitutions in a directory name from being expanded.
	applyEnvOverrides(environment, map[string]string{"BASH_ENV": reference})
	return nil
}

// writeExecutable publishes an executable script at `path` without ever
// holding a writable descriptor to it in this process.
func writeExecutable(path string, contents string) error {
	parent := filepath.Dir(path)
	if parent == "" {
		return errors.New("launcher has no parent")
	}
	staging, err := os.MkdirTemp(parent, ".tmp")
	if err != nil {
		return err
	}
	defer core.RemoveAllLeftover(staging, core.LeftoverSecret)
	temporary := filepath.Join(staging, "launcher")
	if runtime.GOOS == "windows" {
		// Windows has no fork: a child inherits only the handles its start
		// names, so no other process can hold this writer, and a Windows
		// host has no /bin/sh to write through.
		if err := os.WriteFile(temporary, []byte(contents), 0o700); err != nil {
			return fmt.Errorf("write launcher %s: %w", path, err)
		}
	} else {
		// Never open an executable for writing in this multithreaded
		// process. An unrelated fork can inherit even a CLOEXEC writer
		// until it execs, making the published launcher fail with ETXTBSY
		// after our own close. This single-threaded shell uses only
		// builtins, so it cannot pass the writer to another process.
		// Reaping it ends every writable description before we publish the
		// inode. Keep the body on stdin, without ARG_MAX.
		script := fmt.Sprintf("umask 077\nprintf '%%s' %s > \"$1\"\n", core.PosixQuote(contents))
		output, err := core.RunWithInput(exec.Command("/bin/sh", "-s", "--", temporary), []byte(script))
		if err != nil {
			return fmt.Errorf("write launcher %s: %w", path, err)
		}
		if !output.Status.Success() {
			return fmt.Errorf("write launcher %s: %s", path, fromUTF8Lossy(output.Stderr))
		}
	}
	if err := os.Chmod(temporary, 0o700); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return fmt.Errorf("publish launcher %s: %w", path, err)
	}
	return nil
}
