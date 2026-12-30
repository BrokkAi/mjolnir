//go:build !windows

package controller

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestParentDirectoryReceiptReplacesLocalFile(t *testing.T) {
	root := t.TempDir()
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	path := filepath.Join(root, parentRecoverySpecName)
	old := filepath.Join(root, "old")
	requireNoError(t, os.WriteFile(path, []byte("committed"), 0o600))
	requireNoError(t, os.Link(path, old))
	requireNoError(t, uploadParentDirectoryReceipt(core.ProcessExecutor{}, &locator, core.LatchRelaySession, root, parentRecoverySpecName, []byte("candidate")))
	if string(tbReadFile(t, old)) != "committed" || string(tbReadFile(t, path)) != "candidate" {
		t.Fatal("the local receipt must be replaced without truncating the old file")
	}
}

func TestParentDirectoryReceiptSurvivesShortTransfer(t *testing.T) {
	const session = "0123456789abcdef0123456789abcdef"
	const name = parentRecoverySpecName
	committed := []byte("committed")
	body := bytes.Repeat([]byte("new receipt "), 1<<14)
	worker, err := os.Executable()
	requireNoError(t, err)
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })

	for _, kind := range []core.TargetsTargetLocatorKind{core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare} {
		t.Run(string(kind), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			locator := core.TargetsTargetLocator{Kind: kind, SSH: &core.SshTarget{Destination: "user@build"}}
			if kind == core.TargetsTargetLocatorSshBare {
				locator.Workspace = "/work/" + session
			} else {
				locator.DataRoot = filepath.Join(home, "data")
			}
			root, err := core.WorkerRoot(&locator, session)
			requireNoError(t, err)
			// SshBare's root is relative to the user's home: the command and
			// the path must both resolve there, unexpanded.
			local := filepath.Join(home, root)
			if filepath.IsAbs(root) {
				local = root
			}
			requireNoError(t, os.MkdirAll(local, 0o700))
			// TestMain runs the actual worker write-private-file command.
			requireNoError(t, os.Symlink(worker, filepath.Join(local, "hel")))
			requireNoError(t, os.WriteFile(filepath.Join(local, name), committed, 0o600))
			fakeSSH := func(pipe string) {
				bin := t.TempDir()
				core.InstallScriptOnlyFake(bin, "ssh", "for last; do :; done\ncd \"$HOME\" || exit\n"+pipe+"sh -c \"$last\"\n")
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			// Drain the sender but deliver only the first five bytes.
			fakeSSH("(head -c 5; cat >/dev/null) | ")
			if err := uploadParentDirectoryReceipt(core.ProcessExecutor{}, &locator, session, root, name, body); err == nil {
				t.Fatal("short transfer succeeded")
			} else if !strings.Contains(err.Error(), "private file input length 5, expected") {
				t.Fatalf("short transfer failed for another reason: %v", err)
			}
			if !bytes.Equal(tbReadFile(t, filepath.Join(local, name)), committed) {
				t.Fatal("short transfer changed the committed receipt")
			}
			entries, err := os.ReadDir(local)
			requireNoError(t, err)
			if len(entries) != 2 {
				t.Fatalf("expected only hel and the committed receipt, found %v", entries)
			}

			fakeSSH("")
			requireNoError(t, uploadParentDirectoryReceipt(core.ProcessExecutor{}, &locator, session, root, name, body))
			if got := tbReadFile(t, filepath.Join(local, name)); !bytes.Equal(got, body) {
				t.Fatal("receipt not replaced")
			}
			requireNoError(t, core.CheckOwnerOnlyPath(filepath.Join(local, name), 0o600))
		})
	}
}
