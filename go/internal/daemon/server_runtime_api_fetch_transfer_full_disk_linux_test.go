package daemon

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The host's part of a fetch into a container fails: `mktemp`, which answers in
// the host's language, or the spool, which is a link to /dev/full, where every
// write fails for lack of space, or a directory, which cannot be opened. The
// source ends well. Its host names the spool, and does not pass for one whose
// worker is too old for the command.
func TestSameHostFetchIntoAContainerRecordsTheHostsFullSpool(t *testing.T) {
	mktemp, err := exec.LookPath("mktemp")
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct{ spool, message, full string }{
		"directory": {"", "No space left on device", targets.WholeHost},
		"write":     {"ln -s /dev/full", "No space left on device", "/"},
		"open":      {"mkdir", "Is a directory", ""},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			t.Setenv("TMPDIR", core.TemporaryDirectory)
			if test.spool != "" {
				host.SetRoom(t, true)
				bin := t.TempDir()
				core.InstallScriptOnlyFake(bin, "mktemp", `dir=$(`+core.PosixQuote(mktemp)+` "$@") && `+test.spool+` "$dir/spool" && echo "$dir"
`)
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			// More than the pipe to the spool's writer holds.
			source := []string{"head", "-c", "200000", "/dev/zero"}
			command := sameHostFetchCommand(host.SSH, source, host.Container(), []string{"true"})
			output, err := core.ProcessExecutor{}.Execute(&command)
			if err != nil {
				t.Fatal(err)
			}
			_, found, err := sameHostOutcome(output)
			if found || err == nil || output.Status != 125 || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("status %d, found %v, error %v", output.Status, found, err)
			}
			if name != "open" {
				host.CheckRecorded(t, err, test.full)
			}
		})
	}
}
