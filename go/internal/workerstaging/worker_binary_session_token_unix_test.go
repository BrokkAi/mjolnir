//go:build unix

package workerstaging

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// inputChangingExecutor runs a command on this machine with the standard
// input change makes of the input the command carries, as a connection that
// drops or corrupts it would.
type inputChangingExecutor struct {
	core.ProcessExecutor
	change func([]byte) []byte
}

func (e inputChangingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	input, _ := command.SensitiveStdin()
	changed := command.WithSensitiveStdin(e.change(input))
	return e.ProcessExecutor.Execute(&changed)
}

// A POSIX host installs the session token only when the whole of it arrived,
// as a Windows host's `write-private-file --size` does, and a token as long
// as a token may be reads back from the file it installed (#3218).
func TestASessionTokenIsInstalledOnAPosixHostOnlyWhenAllOfItArrives(t *testing.T) {
	full := strings.Repeat("t", core.MaxGithubTokenBytes)
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	for name, test := range map[string]struct {
		change    func([]byte) []byte
		installed bool
	}{
		"all of it":       {change: func(input []byte) []byte { return input }, installed: true},
		"none of it":      {change: func([]byte) []byte { return nil }},
		"part of it":      {change: func(input []byte) []byte { return input[:len(input)/2] }},
		"all but the end": {change: func(input []byte) []byte { return input[:len(input)-1] }},
		"more than it":    {change: func(input []byte) []byte { return append(input, "extra\n"...) }},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "github-token")
			if _, err := core.WriteGithubToken(path, []byte("previous")); err != nil {
				t.Fatal(err)
			}

			err := WriteSessionGithubToken(full, inputChangingExecutor{change: test.change}, locator, root)

			want := "previous"
			if test.installed {
				want = full
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Error("the install succeeded")
			}
			if _, token, err := core.ReadGithubToken(path); err != nil || token == nil || *token != want {
				t.Errorf("the session's token did not read back as the %d bytes it should hold: %v", len(want), err)
			}
			if leftovers, _ := filepath.Glob(path + ".*"); len(leftovers) != 0 {
				t.Errorf("left %v", leftovers)
			}
		})
	}
}
