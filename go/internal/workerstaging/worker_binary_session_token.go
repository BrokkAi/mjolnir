// Port of mj-worker-staging/src/worker_binary/session_token.rs.

// The session GitHub token a person configured for their sessions: reading
// it on the controller's machine and installing it beside a worker.

package workerstaging

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// ConfiguredSessionGithubToken reads the controller-side override afresh;
// missing is an error when configured. False when none is configured.
func ConfiguredSessionGithubToken(github *core.GithubConfig) (string, bool, error) {
	if github.SessionTokenPath == nil {
		return "", false, nil
	}
	path, err := core.ExpandLocal(*github.SessionTokenPath)
	if err != nil {
		return "", false, fmt.Errorf("resolve [github] session_token_path: %w", err)
	}
	read := func() (string, error) {
		info, err := os.Stat(path)
		if err != nil {
			return "", rustIOError(err)
		}
		if !info.Mode().IsRegular() {
			return "", errors.New("session token must be a regular file")
		}
		file, err := os.Open(path)
		if err != nil {
			return "", rustIOError(err)
		}
		defer file.Close() //nolint:errcheck // read-only handle
		bytes, err := io.ReadAll(io.LimitReader(file, core.MaxGithubTokenBytes+1))
		if err != nil {
			return "", rustIOError(err)
		}
		return core.ValidateGithubToken(bytes)
	}
	token, err := read()
	if err != nil {
		return "", false, fmt.Errorf("read [github] session_token_path %s: %w", path, err)
	}
	return token, true, nil
}

// sessionGithubTokenInstallScript is how WriteSessionGithubToken installs
// the token on a POSIX host. It installs the file only when its input is as
// long as the token it was sent, as `write-private-file --size` does, so
// input cut short by a dropped connection leaves the old token in place.
const sessionGithubTokenInstallScript = `export LC_ALL=C
set -eu
umask 077
root=$1
size=$2
path=$root/github-token
if [ -L "$path" ] || { [ -e "$path" ] && [ ! -f "$path" ]; }; then
    echo 'session GitHub token is not a regular file' >&2; exit 1
fi
[ -d "$root" ] || { echo 'session worker root is missing' >&2; exit 1; }
temporary=$(mktemp "$root/github-token.XXXXXXXX")
trap 'rm -f -- "$temporary"' EXIT
cat > "$temporary"
actual=$(wc -c < "$temporary")
if [ "$((actual + 0))" -ne "$size" ]; then
    echo 'session GitHub token input did not arrive whole' >&2; exit 1
fi
mv -f -- "$temporary" "$path"
`

// InstallConfiguredSessionGithubToken refreshes the override before a
// worker starts, including retained workers. Lifecycle ownership excludes
// periodic reconciliation while this runs.
func InstallConfiguredSessionGithubToken(github *core.GithubConfig, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) error {
	token, ok, err := ConfiguredSessionGithubToken(github)
	if err != nil || !ok {
		return err
	}
	return WriteSessionGithubToken(token, executor, locator, workerRoot)
}

// WriteSessionGithubToken writes a GitHub token beside a worker whose root
// must already exist. The caller owns where the token came from; a retained
// session with no live actor still receives a renewed App token this way.
// A Windows host has no POSIX shell, so there the worker's own
// `write-private-file` replaces the file, as it does `launch.json`.
func WriteSessionGithubToken(token string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) error {
	body := []byte(token + "\n")
	// A token is a few bytes and a session waits on it, so it must not queue
	// behind bulk transfers to the same target.
	var command core.CommandSpec
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		command = windows.WorkerCommand(core.SshTrafficClassControl, workerRoot, []string{
			"write-private-file", "--path", windows.WorkerFile(workerRoot, "github-token"), "--size", strconv.Itoa(len(body)),
		})
	} else {
		command = core.LocatorCommand(core.SshTrafficClassControl, locator, []string{
			"sh", "-c", sessionGithubTokenInstallScript, "mj-session-github-token", workerRoot, strconv.Itoa(len(body)),
		}).WithWritesPathAt(locator, workerRoot+"/github-token")
	}
	_, err := targets.ExecuteChecked(executor, command.WithPurpose("install configured session GitHub token").WithSensitiveStdin(body))
	return err
}
