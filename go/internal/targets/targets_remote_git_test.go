// Port of the tests in mj-targets/src/targets/remote_git.rs.

package targets

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// `cmd.exe` expands `%NAME%` even inside double quotes, and Git formats such
// as `--format=%(objectname)` contain `%`; PowerShell's single quotes are
// literal.
func TestGitOnAWindowsHostRunsDirectlyUnlessCmdWouldExpandOrAnEnvironmentIsSet(t *testing.T) {
	ssh := &core.SshTarget{Destination: "dev@win.test", SSHArgs: nil, Os: core.SshHostOsWindows}
	git := func(args ...string) *core.CommandSpec {
		command := core.NewCommandSpec("git", args)
		return &command
	}
	last := func(command core.CommandSpec) string { return command.Args[len(command.Args)-1] }
	script := func(command core.CommandSpec) string {
		decoded, err := core.DecodePowershellCommand(last(command))
		if err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	direct := windowsGitCommand(ssh, git("-C", `C:\work\repo`, "status"))
	if want := `"git" "-C" "C:\work\repo" "status"`; last(direct) != want {
		t.Fatalf("%q != %q", last(direct), want)
	}

	format := script(windowsGitCommand(ssh, git("for-each-ref", "--format=%(objectname)", "refs/remotes/origin")))
	if !strings.Contains(format, "$__psi.FileName = 'git'") {
		t.Fatal(format)
	}
	if !strings.Contains(format, `$__psi.Arguments = '"for-each-ref" "--format=%(objectname)" "refs/remotes/origin"'`) {
		t.Fatal(format)
	}

	withEnv := git("config", "--list")
	withEnv.Env = map[string]string{"GIT_CONFIG_NOSYSTEM": "1"}
	envScript := script(windowsGitCommand(ssh, withEnv))
	if !strings.Contains(envScript, "$env:GIT_CONFIG_NOSYSTEM = '1'; $__psi = New-Object") {
		t.Fatal(envScript)
	}
	if !strings.Contains(envScript, `$__psi.Arguments = '"config" "--list"'`) {
		t.Fatal(envScript)
	}

	// A trailing `\`, an empty argument and a `"` are what `cmd.exe` cannot
	// carry or PowerShell's own call would mangle: they are started with
	// `ProcessStartInfo`, quoted as the runtime reads them, and run.
	odd := windowsGitCommand(ssh, git("log", `C:\work\repo\`, "", `a"b`))
	if err := odd.RefuseUnsupportedHost(core.SshHostOsWindows); err != nil {
		t.Fatal(err)
	}
	oddScript := script(odd)
	if !strings.Contains(oddScript, `$__psi.Arguments = '"log" "C:\work\repo\\" "" "a\"b"'`) {
		t.Fatal(oddScript)
	}
	// A trailing `\` is doubled on the direct route too, and a drive root keeps its `\`.
	root := windowsGitCommand(ssh, git("-C", `C:\`, "status"))
	if want := `"git" "-C" "C:\\" "status"`; last(root) != want {
		t.Fatalf("%q != %q", last(root), want)
	}
}
