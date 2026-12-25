//go:build unix

package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCheckpointUnreadableFolders(t *testing.T) {
	if os.Geteuid() == 0 && os.Getenv("MJ_TEST_UNPRIVILEGED") == "" {
		dir := snapMust(os.MkdirTemp("", "checkpoint-"))
		t.Cleanup(func() { snapMustDo(os.RemoveAll(dir)) })
		snapMustDo(os.Chmod(dir, 0755))
		binary := filepath.Join(dir, "test")
		snapMustDo(os.WriteFile(binary, snapMust(os.ReadFile(snapMust(os.Executable()))), 0755))
		snapMustDo(os.Chmod(binary, 0755))
		home, tmp := filepath.Join(dir, "home"), filepath.Join(dir, "tmp")
		for _, path := range []string{home, tmp} {
			snapMustDo(os.Mkdir(path, 0700))
			snapMustDo(os.Chmod(path, os.ModeSticky|0777))
		}
		cmd := exec.Command(binary, "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Dir = dir
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		cmd.Env = append(os.Environ(), "MJ_TEST_UNPRIVILEGED=1", "HOME="+home, "TMPDIR="+tmp, "GIT_CONFIG_GLOBAL=/dev/null", "XDG_CONFIG_HOME=/dev/null/none")
		output := snapMust(core.RunWithInput(cmd, nil))
		t.Logf("%s%s", output.Stdout, output.Stderr)
		if !output.Status.Success() {
			t.Fatal(output.Status)
		}
		return
	}
	for _, tc := range []struct {
		name, folder  string
		tracked, edit bool
		extra         string
	}{
		{name: "tracked", folder: "d", tracked: true},
		{name: "untracked", folder: "u"},
		{name: "nested", folder: "u/sub"},
		{name: "autocrlf", edit: true},
		{name: "beside", folder: "u", edit: true},
		{name: "beside removed index files", folder: "u", edit: true, extra: "removed"},
		{name: "also unlistable tracked directory", folder: "u", extra: "d"},
		{name: "also unreadable ignore file", folder: "u", extra: ".gitignore"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			switch tc.extra {
			case "d":
				dir := filepath.Join(r.checkout, "d")
				snapMustDo(os.Mkdir(dir, 0755))
				snapMustDo(os.WriteFile(filepath.Join(dir, "tracked"), []byte("tracked"), 0644))
				snapGit(r.checkout, "add", "d/tracked")
				snapMustDo(os.WriteFile(filepath.Join(dir, "new"), []byte("untracked"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
				snapMustDo(os.Chmod(dir, 0100))
			case ".gitignore":
				ignore := filepath.Join(r.checkout, ".gitignore")
				snapMustDo(os.WriteFile(ignore, []byte("ignored"), 0))
				t.Cleanup(func() { snapMustDo(os.Chmod(ignore, 0644)) })
			case "removed":
				// Force multiple literal pathspec batches with files left on disk.
				for i := 0; i < 100; i++ {
					name := fmt.Sprintf("removed-%d-%s", i, strings.Repeat("x", 170))
					snapMustDo(os.WriteFile(filepath.Join(r.checkout, name), []byte("left"), 0644))
				}
				snapGit(r.checkout, "add", ".")
				snapGit(r.checkout, "commit", "-m", "add files")
				snapGit(r.checkout, "rm", "--cached", "--", "removed-*")
			}
			if tc.folder != "" {
				dir := filepath.Join(r.checkout, tc.folder)
				snapMustDo(os.MkdirAll(dir, 0755))
				file := filepath.Join(dir, "new")
				mode := os.FileMode(0)
				if tc.tracked {
					snapMustDo(os.WriteFile(file, []byte("base\n"), 0644))
					snapGit(r.checkout, "add", tc.folder)
					snapGit(r.checkout, "commit", "-m", "tracked")
					mode = 0600
				}
				snapMustDo(os.WriteFile(file, []byte("changed\n"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
				snapMustDo(os.Chmod(dir, mode))
			}
			if tc.edit {
				snapGit(r.checkout, "config", "core.autocrlf", "true")
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("different\n"), 0644))
			}
			inv := snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged()))
			capture := func(consent CaptureConsent) (WorkspaceSnapshot, error) {
				return CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "pack"), consent, nil)
			}
			if tc.tracked || tc.extra == "d" || tc.extra == ".gitignore" {
				if len(inv.Blockers) != 1 || inv.Blockers[0].Kind.refusedKind() != "unreadable_checkout" {
					t.Fatalf("blockers %v", inv.Blockers)
				}
				if _, err := capture(anyConsent()); err == nil {
					t.Fatal("capture succeeded")
				} else if _, ok := refusedAs[SnapshotRefusedUnreadableCheckout](err); !ok {
					t.Fatal(err)
				}
				if !tc.tracked {
					return
				}
				_, err := CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil)
				if _, ok := errors.AsType[*unreadableCheckoutError](err); !ok {
					t.Fatalf("live capture error = %v, want unreadable checkout", err)
				}
				return
			}
			if len(inv.Blockers) != 0 {
				t.Fatalf("blockers %v", inv.Blockers)
			}
			if tc.edit && tc.folder != "" {
				live := snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil))
				restored := r.provision("live-restored")
				snapMust(RestoreWorkspaceSnapshot(fileGit{}, live, restored))
				if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); !live.Metadata.HasUncommittedState || got != "different\n" {
					t.Fatalf("live dirty=%t restored file=%q", live.Metadata.HasUncommittedState, got)
				}
			}
			if tc.folder != "" {
				// Even when only u/sub is unreadable, consent names u/.
				if tc.extra == "removed" {
					return
				}
				if len(inv.Untracked) != 1 || inv.Untracked[0].Path != "u/" {
					t.Fatalf("untracked %v", inv.Untracked)
				}
				_, err := capture(CaptureConsent{})
				if items, ok := refusedAs[SnapshotRefusedUntracked](err); !ok || len(items) != 1 || items[0].Path != "u/" {
					t.Fatalf("without consent: %v", err)
				}
			}
			snapshot, err := capture(CaptureConsent{Untracked: tc.folder != ""})
			if err != nil {
				t.Fatal(err)
			}
			if tc.edit && !snapshot.Metadata.HasUncommittedState {
				t.Fatal("lost edit")
			}
		})
	}
}
