//go:build !windows

package workerstaging

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
)

func TestFenceDeadWorkerRequiresInstalledFenceWorker(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"pending"}`), 0600); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	for _, old := range []bool{false, true} {
		if old {
			if err := os.WriteFile(filepath.Join(root, "hel"), []byte("#!/bin/sh\necho 'unrecognized subcommand' >&2\nexit 2\n"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		for _, settle := range []func() error{
			func() error { return FenceDeadWorker(context.Background(), nil, core.ProcessExecutor{}, locator, root) },
			func() error {
				return FenceDeadWorkerUsingCandidate(context.Background(), nil, core.ProcessExecutor{}, locator, root, nil)
			},
		} {
			err := settle()
			var install *launchfence.WorkerInstallRequired
			if !errors.As(err, &install) {
				t.Fatalf("old=%v: %v", old, err)
			}
		}
	}
}

func TestInstalledFenceDetectsOldWorkerAndMissingExecutable(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	_, supported, err := ReadInstalledLaunchFence(core.ProcessExecutor{}, locator, root)
	if err != nil || supported {
		t.Fatalf("missing worker: supported %v, error %v", supported, err)
	}
	// This is the clap rejection emitted by the old-worker fixture used in
	// TestProbingStoppingAndClosingARootWithAnOldWorkerRunTheRootsControlWorker.
	old := "#!/bin/sh\necho \"error: unrecognized subcommand '$2'\" >&2\nexit 2\n"
	if err := os.WriteFile(filepath.Join(root, "hel"), []byte(old), 0700); err != nil {
		t.Fatal(err)
	}
	_, supported, err = ReadInstalledLaunchFence(core.ProcessExecutor{}, locator, root)
	if err != nil || supported {
		t.Fatalf("old worker: supported %v, error %v", supported, err)
	}
	// An unrelated CLI failure must not be interpreted as an old worker.
	if err := os.WriteFile(filepath.Join(root, "hel"), []byte("#!/bin/sh\necho broken >&2\nexit 2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, _, err = ReadInstalledLaunchFence(core.ProcessExecutor{}, locator, root)
	if err == nil {
		t.Fatal("unrelated failure treated as legacy")
	}
}

func TestWorkerRootFenceUsesInstalledRecord(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	for _, tc := range []struct {
		script string
		fenced bool
	}{
		{"exit 2", false},
		{"printf '%s' '{\"revision\":0,\"state\":\"\"}'", false},
		{"printf '%s' '{\"revision\":1,\"state\":\"cutover\"}'", true},
	} {
		script := "#!/bin/sh\n" + tc.script + "\n"
		if tc.script == "exit 2" {
			script = "#!/bin/sh\necho 'unrecognized subcommand' >&2\nexit 2\n"
		}
		if err := os.WriteFile(filepath.Join(root, "hel"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if tc.fenced {
			if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600); err != nil {
				t.Fatal(err)
			}
		}
		_, fenced, err := ReadWorkerRootFence(core.ProcessExecutor{}, locator, root)
		if err != nil || fenced != tc.fenced {
			t.Fatalf("%s: fenced=%t err=%v", tc.script, fenced, err)
		}
	}
}

// remoteShellExecutor runs an SSH command's remote command line on this
// machine, as sshd would, with the host's /bin/sh replaced by sh.
type remoteShellExecutor struct {
	core.ProcessExecutor
	sh string
}

func (e remoteShellExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Program != "ssh" {
		panic("unexpected command: " + command.Program)
	}
	line := strings.Replace(command.Args[len(command.Args)-1], core.PosixQuote("/bin/sh"), core.PosixQuote(e.sh), 1)
	local := core.NewCommandSpec("/bin/sh", []string{"-c", line})
	return e.ProcessExecutor.Execute(&local)
}

// Every SSH command runs under the host's /bin/sh, and each shell words a
// failed exec its own way: dash says "not found", bash run as sh says "No
// such file or directory", both in the host's language (#2814).
func TestRemoteFenceFindsAMissingWorkerWhateverShellTheHostRuns(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bashAsSh := filepath.Join(dir, "sh")
	if err := os.Symlink(bash, bashAsSh); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "host"}}
	prepared := filepath.Join(dir, "prepared")
	if err := os.WriteFile(prepared, []byte("#!/bin/sh\necho published\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, sh := range map[string]string{"system sh": "/bin/sh", "bash as sh": bashAsSh} {
		t.Run(name, func(t *testing.T) {
			executor := remoteShellExecutor{sh: sh}
			root := filepath.Join(t.TempDir(), "worker root")
			if _, installed, err := ReadInstalledLaunchFence(executor, locator, root); err != nil || installed {
				t.Fatalf("%s, missing root: installed %v, error %v", sh, installed, err)
			}
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			if _, installed, err := ReadInstalledLaunchFence(executor, locator, root); err != nil || installed {
				t.Fatalf("%s, missing worker: installed %v, error %v", sh, installed, err)
			}
			if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"cutover"}`), 0600); err != nil {
				t.Fatal(err)
			}
			var install *launchfence.WorkerInstallRequired
			if _, err := SettledWorkerRootLayout(executor, locator, root, ""); !errors.As(err, &install) {
				t.Fatalf("%s, cutover without a worker: %v", sh, err)
			}
			if _, err := SettledWorkerRootLayout(executor, locator, root, prepared); err != nil {
				t.Fatalf("%s, cutover with a prepared worker: %v", sh, err)
			}
			// A worker that is installed but cannot start is not a missing one,
			// though both shells report its interpreter as not found.
			if err := os.WriteFile(filepath.Join(root, "hel"), []byte("#!/nonexistent/interpreter\n"), 0700); err != nil {
				t.Fatal(err)
			}
			if _, _, err := ReadInstalledLaunchFence(executor, locator, root); err == nil {
				t.Fatalf("%s: a worker that cannot start was read as missing", sh)
			}
		})
	}
}
