package daemon

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// noSSHExecutor fails the test on any command: a removed machine is never
// contacted.
type noSSHExecutor struct {
	core.CommandExecutorDefaults
	t *testing.T
}

func (e noSSHExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.t.Errorf("a removed machine was sent a command: %v", command.Args)
	return core.CommandOutput{}, io.ErrClosedPipe
}
func (e noSSHExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}
func (e noSSHExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.Execute(command)
}
func (e noSSHExecutor) ExecuteWithStdin(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}
func (e noSSHExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}
func (e noSSHExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return e.Execute(command)
}
func (e noSSHExecutor) CancellationRequestedWithoutDeadline() bool { return false }
func (e noSSHExecutor) PauseDeadline() *core.DeadlinePause         { return core.DeadlinePauseNone() }

// The controller's sweep of expired snapshot copies reaches every client
// through the callback the daemon installs: a machine removed from the
// configuration is forgotten without a command, and the warning becomes one
// global notice, in each client's language, that names only the machine.
func TestRemovedHostSweepNoticeReachesRuntimeAndBrowserLocalized(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	t.Cleanup(state.installRemovedHostNotice())

	const (
		machine     = "removedbox"
		destination = "secretlogin@secret-host.example.test"
		keyPath     = "/home/secretlogin/.ssh/id_secret"
		copyPath    = "/srv/secret-cache/"
	)
	id, err := core.NewMachineID(machine)
	if err != nil {
		t.Fatal(err)
	}
	ssh := core.SshTarget{Destination: destination, SSHArgs: []string{"-i", keyPath, "-p", "2222"}}
	host := controller.HostCacheKey(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: "/work"})
	written := core.FormatChronoRFC3339(time.Now().Add(-49 * time.Hour))
	for _, archive := range []string{"a", "b"} {
		if _, err := store.RecordHostSnapshotCacheEntry(machine, host, archive, copyPath+archive+".hel.zip", written, &id); err != nil {
			t.Fatal(err)
		}
	}

	swept := controller.SweepExpiredHostSnapshotCache(noSSHExecutor{t: t}, time.Now().UTC(), func() bool { return false })
	if swept.Count != 2 {
		t.Fatalf("the sweep forgot %d copies, want 2", swept.Count)
	}
	if left, err := store.ListOverdueHostSnapshotCacheEntries(core.FormatChronoRFC3339(time.Now())); err != nil || len(left) != 0 {
		t.Fatalf("the sweep left rows %+v (error %v)", left, err)
	}

	english := "SSH machine removedbox was removed. 2 expired snapshot copies may remain on it."
	french := "La machine SSH removedbox a été retirée. Il peut y rester 2 copies de snapshot expirées."
	private := []string{destination, "secretlogin", "secret-host", keyPath, "2222", "secret-cache", "ssh:"}
	check := func(surface string, notices []wiretypes.RuntimeNotice) {
		t.Helper()
		if len(notices) != 1 || notices[0].SessionID != "" || notices[0].Text != english {
			t.Fatalf("%s has notices %+v, want one global notice %q", surface, notices, english)
		}
		worded := wiretypes.NoticesIn(notices, l10n.For("fr"))
		if worded[0].Text != french {
			t.Errorf("%s worded the notice %q in French, want %q", surface, worded[0].Text, french)
		}
		encoded, err := json.Marshal(worded)
		if err != nil {
			t.Fatal(err)
		}
		for _, word := range private {
			if strings.Contains(string(encoded), word) {
				t.Errorf("%s notice names %q from the stored host key: %s", surface, word, encoded)
			}
		}
	}
	check("the runtime feed", feedMustChanges(t, state, nil, false).Projection.Metadata.Notices)
	views, err := state.browserViews(nil)
	if err != nil {
		t.Fatal(err)
	}
	check("the browser view", views.Current.Notices)
}
