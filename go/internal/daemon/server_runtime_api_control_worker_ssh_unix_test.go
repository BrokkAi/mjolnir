//go:build !windows

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// On an SSH host the shell, not the daemon, reports a worker that could not
// start, and its status does not say why: a missing `hel` and an installed
// one that cannot start both exit 127. Only a worker that is
// absent, or that rejects the command line with clap's usage error, is
// replaced by the staged control worker; any other failure is the installed
// worker's own and is reported.
func TestAnSSHWorkerCommandStagesOnlyWhenTheRootsWorkerCouldNotRunIt(t *testing.T) {
	home := t.TempDir()
	// The host's sshd runs the command line under sh in the account's home.
	// The fake runs through the checked-in dispatcher: a test never execs a
	// file it has just written (core.InstallFakeCommand).
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDirectory, Directory: core.ShortTempDir(t)})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "ssh", "case \" $* \" in *\" -O check \"*) exit 0 ;; esac\nfor last; do :; done\ncd \""+home+"\" || exit 255\nexec sh -c \"$last\"\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	layout := controller.SessionExportLayout{
		Backend: core.TargetsTargetLocator{
			Kind:      core.TargetsTargetLocatorSshBare,
			SSH:       &core.SshTarget{Destination: "builder", SSHArgs: []string{}},
			Workspace: ".local/share/hel/workspaces/" + workerCommandTestSession,
		},
		PrimaryRepository: "project",
	}
	root, err := core.WorkerRoot(&layout.Backend, workerCommandTestSession)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		// hel is the installed worker's script; empty is no worker.
		hel string
		// dangling installs a `hel` that cannot start: a link to nothing.
		dangling bool
		// reported is what the error says when nothing is staged.
		reported string
	}{
		{name: "absent"},
		{name: "older, without the option", hel: "echo \"error: unexpected argument '--session-git-environment' found\" >&2\nexit 2\n"},
		{name: "older, without the subcommand", hel: "echo \"error: unrecognized subcommand 'bundle'\" >&2\nexit 2\n"},
		{name: "installed, cannot start", dangling: true, reported: "status 127"},
		{name: "installed, crashed", hel: "echo 'panic: boom' >&2\nexit 2\n", reported: "panic: boom"},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := filepath.Join(home, root)
			if err := os.RemoveAll(directory); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			switch {
			case test.dangling:
				if err := os.Symlink(filepath.Join(directory, "missing"), filepath.Join(directory, "hel")); err != nil {
					t.Fatal(err)
				}
			case test.hel != "":
				core.InstallScriptOnlyFake(directory, "hel", test.hel)
			}
			count := new(atomic.Int64)
			stager := controlStager{script: "#!/bin/sh\nprintf 'bundle via %s' \"$0\"\n", staged: count, home: home}
			result, err := workerCommandStaging(t.Context(), layout, workerCommandTestSession, []string{"bundle"}, "session bundle", nil, stager)
			want := int64(1)
			if test.reported == "" {
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasSuffix(string(result), "/hel-control.script") {
					t.Errorf("the staged control worker ran the command: %q", result)
				}
			} else {
				want = 0
				var failed server.ExportErrorFailed
				if !errors.As(err, &failed) || !strings.Contains(err.Error(), test.reported) {
					t.Errorf("the installed worker's failure was not reported as a failure naming %q: %#v", test.reported, err)
				}
			}
			if staged := count.Load(); staged != want {
				t.Errorf("staged = %d, want %d (err %v)", staged, want, err)
			}
		})
	}
}
