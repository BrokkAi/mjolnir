//go:build unix

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A probe stopped while it prepares its SSH session returns only once that
// preparation has ended: the `ssh` it ran to check or open the shared
// connection has exited. Here that `ssh` never answers, so only the stop
// ends it; it records its end when it is told to stop.
func TestAStoppedResourceProbeReturnsAfterItsSSHPreparationHasEnded(t *testing.T) {
	directory := t.TempDir()
	entered := filepath.Join(directory, "entered")
	exited := filepath.Join(directory, "exited")
	release := filepath.Join(directory, "release")
	bin := filepath.Join(directory, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDirectory, Directory: core.ShortTempDir(t)})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
	core.InstallScriptOnlyFake(bin, "ssh", `#!/bin/sh
exited=`+core.PosixQuote(exited)+`
trap ': > "$exited"; exit 1' TERM
entered=`+core.PosixQuote(entered)+`
: > "$entered"
# It also ends once the test's directory is gone, should the test have
# ended without stopping it.
while [ -e "$entered" ] && [ ! -e `+core.PosixQuote(release)+` ]; do sleep 0.05; done
exit 255
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Whatever happens, the fake ends with the test.
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0o600) })

	target := core.SshTarget{Destination: "stopped-probe.invalid"}
	command := core.SSHCommand(core.SshTrafficClassControl, &target, []string{"true"}).
		WithPurpose("sample deployment host capacity")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	returned := make(chan error, 1)
	go func() {
		_, _, err := runResourceCommand(ctx, &command, &core.SshWalk{})
		returned <- err
	}()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the probe never ran ssh to prepare its session")
		}
	}
	stop()
	select {
	case err := <-returned:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a stopped probe reports %v, want its context's cancellation", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a stopped probe did not return")
	}
	if _, err := os.Stat(exited); err != nil {
		t.Fatalf("the probe returned while the ssh preparing its session was still running: %v", err)
	}
}
