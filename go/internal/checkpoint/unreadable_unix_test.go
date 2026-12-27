//go:build unix

package checkpoint

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// otherUserGitEnvironment is environment for Git run as another user: none
// of the variables through which Git reads configuration, which can name
// files only this user can read (#2884), and no global or system file.
func otherUserGitEnvironment(environment []string) []string {
	environment = slices.DeleteFunc(slices.Clone(environment), func(variable string) bool {
		return strings.HasPrefix(variable, "GIT_CONFIG=") || strings.HasPrefix(variable, "GIT_CONFIG_")
	})
	return append(environment, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
}

func TestTheOtherUserGetsNoGitConfigurationFromTheEnvironment(t *testing.T) {
	kept := []string{"XDG_CONFIG_HOME=/x", "HOME=/home/me", "PATH=/bin", "GIT_CONFIGURATOR=1"}
	environment := append([]string{"GIT_CONFIG=/f", "GIT_CONFIG_GLOBAL=/f", "GIT_CONFIG_SYSTEM=/f", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_PARAMETERS='include.path=/f'", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=include.path", "GIT_CONFIG_VALUE_0=/f"}, kept...)
	want := append(slices.Clone(kept), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	if got := otherUserGitEnvironment(environment); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// rerunUnprivileged runs the test again as an unprivileged user when root
// runs it, since root can search any folder. It reports whether it did.
func rerunUnprivileged(t *testing.T) bool {
	t.Helper()
	if os.Geteuid() != 0 || os.Getenv("MJ_TEST_UNPRIVILEGED") != "" {
		return false
	}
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
	cmd.Env = append(otherUserGitEnvironment(os.Environ()), "MJ_TEST_UNPRIVILEGED=1", "HOME="+home, "TMPDIR="+tmp, "XDG_CONFIG_HOME=/dev/null/none")
	output := snapMust(core.RunWithInput(cmd, nil))
	t.Logf("%s%s", output.Stdout, output.Stderr)
	if !output.Status.Success() {
		t.Fatal(output.Status)
	}
	return true
}

func TestCheckpointUnreadableFolders(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name, folder  string
		tracked, edit bool
		extra         string
	}{
		{name: "deprecated config", extra: "config"},
		{name: "noisy filter and untracked", extra: "filter", edit: true, folder: "u"},
		{name: "unreadable tracked file", extra: "file"},
		{name: "uninitialized submodule", extra: "deinit", folder: "u"},
		{name: "initialized submodule untracked", extra: "module", folder: "sub/u"},
		{name: "raw untracked", extra: "raw", folder: "u"},
		{name: "raw tracked", extra: "raw", folder: "d", tracked: true},
		{name: "noisy filter", extra: "filter"},
		{name: "noisy filter edited", extra: "filter", edit: true},
		{name: "tracked", folder: "d", tracked: true},
		{name: "submodule", folder: "d", tracked: true, extra: "sub"},
		{name: "untracked", folder: "u"},
		{name: "nested", folder: "u/sub"},
		{name: "autocrlf", edit: true},
		{name: "beside", folder: "u", edit: true},
		{name: "beside removed index files", folder: "u", edit: true, extra: "removed"},
		{name: "also unlistable tracked directory", folder: "u", extra: "d"},
		{name: "also unreadable ignore file", folder: "u", extra: ".gitignore"},
		{name: "unreadable ignored folder", extra: "ignored"},
		{name: "unlistable ignored folder holding tracked files", extra: "ignored-tracked"},
		{name: "unreadable nested uninitialized submodule", extra: "vendor"},
		{name: "uninitialized submodule below a folder that cannot be searched", extra: "vendor-parent"},
		{name: "tracked folder replaced by a link to an unreadable folder", extra: "linked"},
		{name: "unreadable folder named like a pattern", extra: "pattern"},
		{name: "unlistable folder named like pathspec magic", extra: "magic"},
		{name: "ignored tree too deep to walk", extra: "deep"},
		{name: "unlistable checkout", extra: "root"},
		{name: "unlistable submodule checkout", extra: "module-root"},
		{name: "tracked file replaced by a folder holding an unreadable folder", extra: "replaced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			switch tc.extra {
			case "config":
				snapGit(r.checkout, "config", "core.fsyncObjectFiles", "true")
			case "vendor", "vendor-parent":
				module := newSnapRepo(t)
				snapGit(r.checkout, "submodule", "add", module.origin, "vendor/sub")
				snapGit(r.checkout, "commit", "-m", "nested submodule")
				snapGit(r.checkout, "submodule", "deinit", "-f", "--", "vendor/sub")
				// Retained module metadata has its own unconditional blocker.
				snapMustDo(os.RemoveAll(filepath.Join(r.checkout, ".git/modules/vendor")))
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "vendor", "sub", "left"), []byte("untracked"), 0644))
				locked, mode := filepath.Join(r.checkout, "vendor", "sub"), os.FileMode(0)
				if tc.extra == "vendor-parent" {
					locked, mode = filepath.Join(r.checkout, "vendor"), 0o600
				}
				t.Cleanup(func() { snapMustDo(os.Chmod(locked, 0755)) })
				snapMustDo(os.Chmod(locked, mode))
			case "linked":
				snapGit(r.checkout, "config", "filter.noisy.clean", "echo filter-diagnostic >&2; cat")
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".gitattributes"), []byte("file filter=noisy\n"), 0644))
				tracked := filepath.Join(r.checkout, "t")
				snapMustDo(os.Mkdir(tracked, 0755))
				snapMustDo(os.WriteFile(filepath.Join(tracked, "f"), []byte("tracked"), 0644))
				snapGit(r.checkout, "add", ".gitattributes", "t")
				snapGit(r.checkout, "commit", "-m", "tracked folder")
				hidden := filepath.Join(t.TempDir(), "hidden")
				snapMustDo(os.MkdirAll(hidden, 0755))
				snapMustDo(os.WriteFile(filepath.Join(hidden, "f"), []byte("elsewhere"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(hidden, 0755)) })
				snapMustDo(os.Chmod(hidden, 0o600))
				snapMustDo(os.RemoveAll(tracked))
				snapMustDo(os.Symlink(hidden, tracked))
				stamp := time.Unix(1, 0)
				snapMustDo(os.Chtimes(filepath.Join(r.checkout, "file"), stamp, stamp))
			case "ignored-tracked":
				// The warning makes the scan check whether Git skipped a folder.
				snapGit(r.checkout, "config", "core.fsyncObjectFiles", "true")
				dir := filepath.Join(r.checkout, "x")
				snapMustDo(os.Mkdir(dir, 0755))
				snapMustDo(os.WriteFile(filepath.Join(dir, "a"), []byte("tracked"), 0644))
				snapGit(r.checkout, "add", "x/a")
				snapGit(r.checkout, "commit", "-m", "tracked in an ignored folder")
				snapMustDo(os.WriteFile(filepath.Join(dir, "new"), []byte("ignored"), 0644))
				exclude := filepath.Join(r.checkout, ".git", "info", "exclude")
				snapMustDo(os.MkdirAll(filepath.Dir(exclude), 0755))
				snapMustDo(os.WriteFile(exclude, []byte("x/\n"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
				snapMustDo(os.Chmod(dir, 0100))
			case "magic":
				snapGit(r.checkout, "config", "core.fsyncObjectFiles", "true")
				dir := filepath.Join(r.checkout, ":(weird)cache")
				snapMustDo(os.Mkdir(dir, 0755))
				snapMustDo(os.WriteFile(filepath.Join(dir, "f"), []byte("tracked"), 0644))
				snapGit(r.checkout, "add", "--", "./:(weird)cache/f")
				snapGit(r.checkout, "commit", "-m", "tracked in a folder named like pathspec magic")
				snapMustDo(os.WriteFile(filepath.Join(dir, "new"), []byte("untracked"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
				snapMustDo(os.Chmod(dir, 0100))
			case "deep":
				// Git does not enter the ignored tree, whose paths are longer
				// than the system accepts.
				snapGit(r.checkout, "config", "core.fsyncObjectFiles", "true")
				exclude := filepath.Join(r.checkout, ".git", "info", "exclude")
				snapMustDo(os.MkdirAll(filepath.Dir(exclude), 0755))
				snapMustDo(os.WriteFile(exclude, []byte("node_modules/\n"), 0644))
				snapMustDo(os.MkdirAll(filepath.Join(r.checkout, "x", "node_modules"), 0755))
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "x", "a"), []byte("untracked"), 0644))
				fd := snapMust(unix.Open(filepath.Join(r.checkout, "x", "node_modules"), unix.O_RDONLY|unix.O_DIRECTORY, 0))
				for range 30 {
					snapMustDo(unix.Mkdirat(fd, strings.Repeat("0", 200), 0755))
					next := snapMust(unix.Openat(fd, strings.Repeat("0", 200), unix.O_RDONLY|unix.O_DIRECTORY, 0))
					snapMustDo(unix.Close(fd))
					fd = next
				}
				snapMustDo(unix.Close(fd))
			case "root":
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "new"), []byte("untracked"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(r.checkout, 0755)) })
				snapMustDo(os.Chmod(r.checkout, 0100))
			case "replaced":
				file := filepath.Join(r.checkout, "file")
				snapMustDo(os.Remove(file))
				locked := filepath.Join(file, "locked")
				snapMustDo(os.MkdirAll(locked, 0755))
				snapMustDo(os.WriteFile(filepath.Join(locked, "new"), []byte("only copy"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(locked, 0755)) })
				snapMustDo(os.Chmod(locked, 0))
			case "module-root":
				sub := addSubmodule(r, newSnapRepo(t))
				snapMustDo(os.WriteFile(filepath.Join(sub, "new"), []byte("untracked"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(sub, 0755)) })
				snapMustDo(os.Chmod(sub, 0100))
			case "ignored", "pattern":
				// The warning makes the scan check whether Git skipped a folder.
				snapGit(r.checkout, "config", "core.fsyncObjectFiles", "true")
				exclude := filepath.Join(r.checkout, ".git", "info", "exclude")
				snapMustDo(os.MkdirAll(filepath.Dir(exclude), 0755))
				snapMustDo(os.WriteFile(exclude, []byte("ignored_sub/\n"), 0644))
				name := "ignored_sub"
				if tc.extra == "pattern" {
					// Read as a pattern, this name would match the ignored one.
					name = "[i]gnored_sub"
				}
				dir := filepath.Join(r.checkout, "x", name)
				snapMustDo(os.MkdirAll(dir, 0755))
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "x", "a"), []byte("untracked"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
				snapMustDo(os.Chmod(dir, 0))
			case "file":
				file := filepath.Join(r.checkout, "file")
				snapMustDo(os.WriteFile(file, []byte("unreadable edit\n"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(file, 0644)) })
				snapMustDo(os.Chmod(file, 0))
			case "deinit", "module":
				sub := addSubmodule(r, newSnapRepo(t))
				if tc.extra == "deinit" {
					snapGit(r.checkout, "submodule", "deinit", "-f", "--", "sub")
					// Retained module metadata has its own unconditional blocker.
					snapMustDo(os.RemoveAll(filepath.Join(r.checkout, ".git/modules/sub")))
					snapMustDo(os.WriteFile(filepath.Join(sub, "left"), []byte("untracked"), 0644))
				}
			case "filter":
				snapGit(r.checkout, "config", "filter.noisy.clean", "echo filter-diagnostic >&2; cat")
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".gitattributes"), []byte("file filter=noisy\n"), 0644))
				snapGit(r.checkout, "add", ".gitattributes")
				snapGit(r.checkout, "commit", "-m", "enable clean filter")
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
				repo := r
				if tc.extra == "sub" {
					repo = newSnapRepo(t)
				}
				checkout := repo.checkout
				dir := filepath.Join(checkout, tc.folder)
				snapMustDo(os.MkdirAll(dir, 0755))
				file := filepath.Join(dir, "new")
				mode := os.FileMode(0)
				if tc.tracked {
					snapMustDo(os.WriteFile(file, []byte("base\n"), 0644))
					snapGit(checkout, "add", tc.folder)
					snapGit(checkout, "commit", "-m", "tracked")
					if tc.extra == "sub" {
						snapGit(checkout, "push", "origin", "main")
						dir = filepath.Join(addSubmodule(r, repo), tc.folder)
						file = filepath.Join(dir, "new")
					}
					mode = 0600
				}
				snapMustDo(os.WriteFile(file, []byte("changed\n"), 0644))
				t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
				snapMustDo(os.Chmod(dir, mode))
			}
			if tc.edit {
				if tc.extra != "filter" {
					snapGit(r.checkout, "config", "core.autocrlf", "true")
				}
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("different\n"), 0644))
			}
			if tc.extra == "filter" {
				// Force Git to compare the contents even for the unchanged file.
				stamp := time.Unix(1, 0)
				snapMustDo(os.Chtimes(filepath.Join(r.checkout, "file"), stamp, stamp))
			}
			if tc.extra == "raw" {
				raw := CheckoutOwnershipRaw(nil)
				withOrigin := snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, raw))
				snapGit(r.checkout, "remote", "remove", "origin")
				inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: raw}}
				inventories, err := SessionInventory(fileGit{}, inputs)
				if err != nil {
					t.Fatalf("retained preview: %v", err)
				}
				kept := inventories["root"]
				if !kept.InPlaceOnly || len(kept.Blockers) != 0 {
					t.Fatalf("retained checkout blockers: %v", kept.Blockers)
				}
				if tc.tracked {
					if len(withOrigin.Blockers) != 1 || withOrigin.Blockers[0].Kind.refusedKind() != "unreadable_checkout" || len(kept.Notices) == 0 {
						t.Fatalf("raw blockers %v, notices %v", withOrigin.Blockers, kept.Notices)
					}
				} else {
					for _, inv := range []WorkspaceInventory{withOrigin, kept} {
						if len(inv.Blockers) != 0 || len(inv.Untracked) != 1 || inv.Untracked[0].Path != "./" {
							t.Fatalf("raw blockers %v, untracked %v", inv.Blockers, inv.Untracked)
						}
					}
				}
				return
			}
			inv := snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged()))
			capture := func(consent CaptureConsent) (WorkspaceSnapshot, error) {
				return CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "pack"), consent, nil)
			}
			if tc.extra == "vendor" || tc.extra == "vendor-parent" || tc.extra == "linked" || tc.extra == "root" || tc.extra == "module-root" || tc.extra == "replaced" {
				var got []string
				for _, item := range inv.Untracked {
					got = append(got, item.Path)
				}
				var want []string
				switch tc.extra {
				case "linked":
					want = []string{"t"}
				case "root", "replaced":
					want = []string{"./"}
				case "module-root":
					want = []string{"sub/"}
				}
				if tc.extra == "vendor" || tc.extra == "vendor-parent" {
					// The gitlink itself is a tracked path Git cannot look up,
					// or a folder that may hide a checked-out submodule.
					folder := map[string]string{"vendor": "vendor/sub", "vendor-parent": "vendor"}[tc.extra]
					if len(inv.Blockers) != 1 || !slices.Equal(inv.Blockers[0].Paths, []Scoped[string]{scoped(core.DefaultCheckoutKey(), folder)}) {
						t.Fatalf("blockers %v", inv.Blockers)
					}
					if _, ok := refusedAs[SnapshotRefusedUnreadableCheckout](func() error { _, err := capture(anyConsent()); return err }()); !ok {
						t.Fatal("captured a gitlink Git cannot look up")
					}
					return
				}
				if len(inv.Blockers) != 0 || !slices.Equal(got, want) {
					t.Fatalf("blockers %v, untracked %q, want %q", inv.Blockers, got, want)
				}
				if _, ok := refusedAs[SnapshotRefusedUntracked](func() error { _, err := capture(CaptureConsent{}); return err }()); !ok {
					t.Fatal("captured without consent")
				}
				if tc.extra == "root" || tc.extra == "replaced" {
					noProgress := func(GitSnapshotProgress) error { return nil }
					_, err := collectUntrackedTar[[]byte](fileGit{}, r.checkout, UntrackedFilesInclude, nil, noProgress, inlinePayloads{})
					if problem, ok := errors.AsType[*unreadableCheckoutError](err); !ok || !slices.Equal(problem.Folders, []string{"./"}) {
						t.Fatalf("untracked tar error = %v", err)
					}
				}
				snapMust(capture(anyConsent()))
				snapMust(CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil))
				return
			}
			if tc.extra == "ignored" || tc.extra == "pattern" || tc.extra == "ignored-tracked" || tc.extra == "magic" || tc.extra == "deep" {
				var got []string
				for _, item := range inv.Untracked {
					got = append(got, item.Path)
				}
				want, folders := []string{"x/a"}, []string(nil)
				if tc.extra == "ignored-tracked" {
					want = nil
				}
				if tc.extra == "pattern" {
					want, folders = []string{"./", "x/a"}, []string{"./"}
				}
				if tc.extra == "magic" {
					want, folders = []string{"./"}, []string{"./"}
				}
				if len(inv.Blockers) != 0 || !slices.Equal(got, want) {
					t.Fatalf("blockers %v, untracked %q, want %q", inv.Blockers, got, want)
				}
				noProgress := func(GitSnapshotProgress) error { return nil }
				_, err := collectUntrackedTar[[]byte](fileGit{}, r.checkout, UntrackedFilesInclude, nil, noProgress, inlinePayloads{})
				if folders == nil && err != nil {
					t.Fatalf("untracked tar: %v", err)
				}
				if problem, ok := errors.AsType[*unreadableCheckoutError](err); folders != nil && (!ok || !slices.Equal(problem.Folders, folders)) {
					t.Fatalf("untracked tar error = %v, want folders %q", err, folders)
				}
				return
			}
			if tc.extra == "file" {
				if _, err := capture(anyConsent()); err == nil {
					t.Fatal("captured unreadable tracked file")
				}
				return
			}
			if tc.tracked {
				if len(inv.Blockers) != 1 || inv.Blockers[0].Kind.refusedKind() != "unreadable_checkout" {
					t.Fatalf("blockers %v", inv.Blockers)
				}
				key := core.DefaultCheckoutKey()
				if tc.extra == "sub" {
					key.CheckoutPath = "sub"
				}
				blocker := inv.Blockers[0]
				if len(blocker.Paths) != 1 || blocker.Paths[0] != scoped(key, "d") {
					t.Fatalf("paths %#v, want d in %#v", blocker.Paths, key)
				}
				if _, err := capture(anyConsent()); err == nil {
					t.Fatal("capture succeeded")
				} else if _, ok := refusedAs[SnapshotRefusedUnreadableCheckout](err); !ok {
					t.Fatal(err)
				}
				// Only managed live captures inspect initialized submodules.
				_, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, tc.extra == "sub")
				if _, ok := errors.AsType[*unreadableCheckoutError](err); !ok {
					t.Fatalf("live capture error = %v, want unreadable checkout", err)
				}
				return
			}
			if len(inv.Blockers) != 0 {
				t.Fatalf("blockers %v", inv.Blockers)
			}
			checkRestore := func(snapshot WorkspaceSnapshot, name string) {
				t.Helper()
				restored := r.provision(name)
				snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))
				want := string(snapMust(os.ReadFile(filepath.Join(r.checkout, "file"))))
				if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); snapshot.Metadata.HasUncommittedState != tc.edit || got != want {
					t.Fatalf("%s dirty=%t restored file=%q", name, snapshot.Metadata.HasUncommittedState, got)
				}
			}
			if tc.folder == "u" && tc.extra == "" {
				_, err := collectUntrackedTar[[]byte](fileGit{}, r.checkout, UntrackedFilesInclude, nil, nil, inlinePayloads{})
				if problem, ok := errors.AsType[*unreadableCheckoutError](err); !ok || !slices.Equal(problem.Folders, []string{"./"}) {
					t.Fatalf("untracked tar error = %v", err)
				}
			}
			if tc.extra == "module" {
				inspection := snapMust(InspectSubmodules(fileGit{}, r.checkout))
				if !slices.Equal(inspection.Dirty, []string{"sub"}) {
					t.Fatalf("dirty modules %v", inspection.Dirty)
				}
				snapMust(CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true))
			}
			if tc.edit && tc.folder != "" || tc.extra == "filter" || tc.extra == "config" {
				live, err := CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil)
				if err != nil {
					t.Errorf("live capture: %v", err)
				} else {
					checkRestore(live, "live-restored")
				}
			}
			if tc.folder != "" {
				// Consent names the checkout Git could not list completely.
				if tc.extra == "removed" {
					return
				}
				want := []string{"./"}
				switch tc.extra {
				case "module":
					want = []string{"sub/"}
				case ".gitignore":
					want = []string{"./", ".gitignore"}
				case "deinit":
					want = []string{"./", "sub/", "sub/left"}
				}
				var got []string
				for _, item := range inv.Untracked {
					got = append(got, item.Path)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("untracked %q, want %q", got, want)
				}
				_, err := capture(CaptureConsent{})
				items, ok := refusedAs[SnapshotRefusedUntracked](err)
				if !ok || len(items) != len(want) {
					t.Fatalf("without consent: %v", err)
				}
				for i, item := range items {
					if item.Path != want[i] {
						t.Fatalf("consent %v, want %q", items, want)
					}
				}
			} else if len(inv.Untracked) != 0 {
				t.Fatalf("unexpected untracked %v", inv.Untracked)
			}
			snapshot, err := capture(CaptureConsent{Untracked: tc.folder != ""})
			if err != nil {
				t.Fatal(err)
			}
			if tc.extra == "filter" {
				checkRestore(snapshot, "workspace-restored")
			}
			if tc.edit && !snapshot.Metadata.HasUncommittedState {
				t.Fatal("lost edit")
			}
		})
	}
}

// unsearchableDuringGit runs fileGit with folder unsearchable while each
// command that match accepts runs, as if its mode changed while Git ran and
// changed back before the next command.
type unsearchableDuringGit struct {
	folder string
	match  func(repository string, arguments string) bool
}

func (g unsearchableDuringGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	if !g.match(repository, " "+strings.Join(command.Arguments, " ")+" ") {
		return fileGit{}.Run(repository, command)
	}
	snapMustDo(os.Chmod(g.folder, 0))
	defer func() { snapMustDo(os.Chmod(g.folder, 0o755)) }()
	return fileGit{}.Run(repository, command)
}

// A folder can become searchable after a scan skipped it and before the scan
// checks why Git warned (#2881).
func TestScanAfterAFolderBecomesSearchable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	setup := func(t *testing.T) (*snapRepo, string) {
		r := newSnapRepo(t)
		dir := filepath.Join(r.checkout, "d")
		snapMustDo(os.Mkdir(dir, 0o755))
		snapMustDo(os.WriteFile(filepath.Join(dir, "f"), []byte("base\n"), 0o644))
		snapGit(r.checkout, "add", "d")
		snapGit(r.checkout, "commit", "-m", "tracked folder")
		snapGit(r.checkout, "push", "origin", "main")
		t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0o755)) })
		return r, dir
	}
	during := func(folder string, command string) unsearchableDuringGit {
		return unsearchableDuringGit{folder: folder, match: func(_ string, arguments string) bool {
			return strings.Contains(arguments, command)
		}}
	}
	scan := " diff.autoRefreshIndex=true "
	capture := func(runner GitCommandRunner, r *snapRepo) (WorkspaceSnapshot, error) {
		return CaptureWorkspaceSnapshot(runner, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "pack"), anyConsent(), nil)
	}
	restore := func(snapshot WorkspaceSnapshot, r *snapRepo) string {
		restored := r.provision("restored")
		snapMust(RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored))
		return restored
	}
	t.Run("changed tracked file", func(t *testing.T) {
		r, dir := setup(t)
		snapMustDo(os.WriteFile(filepath.Join(dir, "f"), []byte("changed\n"), 0o644))
		restored := restore(snapMust(capture(during(dir, scan), r)), r)
		if got := string(snapMust(os.ReadFile(filepath.Join(restored, "d", "f")))); got != "changed\n" {
			t.Fatalf("restored d/f = %q", got)
		}
	})
	t.Run("tracked folder replaced by a link", func(t *testing.T) {
		r, dir := setup(t)
		// The file behind the link holds the same bytes, so only the link
		// makes it gone.
		real := filepath.Join(r.checkout, "real")
		snapMustDo(os.Rename(dir, real))
		snapMustDo(os.Symlink("real", dir))
		restored := restore(snapMust(capture(during(real, scan), r)), r)
		if _, err := os.Lstat(filepath.Join(restored, "d", "f")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("restored a tracked file Git counts as gone: %v", err)
		}
	})
	t.Run("submodule replaced by a file", func(t *testing.T) {
		r, _ := setup(t)
		snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, "vendor/sub")
		snapGit(r.checkout, "commit", "-m", "submodule")
		sub := filepath.Join(r.checkout, "vendor", "sub")
		snapMustDo(os.RemoveAll(sub))
		// Retained module metadata has its own unconditional blocker.
		snapMustDo(os.RemoveAll(filepath.Join(r.checkout, ".git", "modules", "vendor")))
		snapMustDo(os.WriteFile(sub, []byte("file\n"), 0o644))
		vendor := filepath.Join(r.checkout, "vendor")
		t.Cleanup(func() { snapMustDo(os.Chmod(vendor, 0o755)) })
		restored := restore(snapMust(capture(during(vendor, scan), r)), r)
		if got, err := os.ReadFile(filepath.Join(restored, "vendor", "sub")); err != nil || string(got) != "file\n" {
			t.Fatalf("restored vendor/sub = %q, %v", got, err)
		}
	})
	t.Run("repository in place of a tracked file", func(t *testing.T) {
		r, dir := setup(t)
		file := filepath.Join(dir, "f")
		snapMustDo(os.Remove(file))
		snapMustDo(os.Mkdir(file, 0o755))
		snapGit(file, "init", "--quiet")
		inventory := snapMust(WorkspaceInventoryOf(during(dir, " --diff-filter=DTU "), r.checkout, CheckoutOwnershipManaged()))
		if !slices.ContainsFunc(inventory.Untracked, func(item UntrackedPath) bool { return item.Path == "d/f/" }) {
			t.Fatalf("untracked %v, want d/f/", inventory.Untracked)
		}
	})
	t.Run("raw checkout kept in place", func(t *testing.T) {
		r, dir := setup(t)
		snapGit(r.checkout, "remote", "remove", "origin")
		snapMustDo(os.WriteFile(filepath.Join(dir, "f"), []byte("changed\n"), 0o644))
		inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: CheckoutOwnershipRaw(nil)}}
		snapshot := snapMust(CaptureSessionSnapshot(during(dir, " status --porcelain --untracked-files=no "), inputs, SessionCaptureConsent{}))
		if !snapshot.Repositories["root"].Metadata.HasUncommittedState {
			t.Fatal("a checkout with a changed tracked file was called clean")
		}
	})
	t.Run("changed submodule in a raw checkout", func(t *testing.T) {
		r, _ := setup(t)
		module := newSnapRepo(t)
		snapGit(r.checkout, "submodule", "add", module.origin, "vendor/sub")
		snapGit(r.checkout, "commit", "-m", "submodule")
		snapGit(r.checkout, "remote", "remove", "origin")
		snapMustDo(os.WriteFile(filepath.Join(r.checkout, "vendor", "sub", "file"), []byte("changed\n"), 0o644))
		vendor := filepath.Join(r.checkout, "vendor")
		t.Cleanup(func() { snapMustDo(os.Chmod(vendor, 0o755)) })
		runner := unsearchableDuringGit{folder: vendor, match: func(repository string, arguments string) bool {
			return repository == r.checkout && strings.Contains(arguments, " status --porcelain ")
		}}
		inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: CheckoutOwnershipRaw(nil)}}
		snapshot := snapMust(CaptureSessionSnapshot(runner, inputs, SessionCaptureConsent{}))
		if !snapshot.Repositories["root"].Metadata.HasUncommittedState {
			t.Fatal("a checkout whose submodule has a change was called clean")
		}
	})
	t.Run("new file in a submodule", func(t *testing.T) {
		module, folder := setup(t)
		r := newSnapRepo(t)
		sub := addSubmodule(r, module)
		folder = filepath.Join(sub, filepath.Base(folder))
		snapMustDo(os.WriteFile(filepath.Join(folder, "new"), []byte("untracked\n"), 0o644))
		t.Cleanup(func() { snapMustDo(os.Chmod(folder, 0o755)) })
		runner := unsearchableDuringGit{folder: folder, match: func(repository string, arguments string) bool {
			return repository == sub && strings.Contains(arguments, " status --porcelain ")
		}}
		if inspection := snapMust(InspectSubmodules(runner, r.checkout)); !slices.Equal(inspection.Dirty, []string{"sub"}) {
			t.Fatalf("dirty submodules %v", inspection.Dirty)
		}
	})
	t.Run("removed file left on disk", func(t *testing.T) {
		r, dir := setup(t)
		snapGit(r.checkout, "rm", "--cached", "-q", "--", "d/f")
		_, err := capture(during(dir, " --literal-pathspecs ls-files --others -z "), r)
		if _, ok := errors.AsType[*unreadableCheckoutError](err); !ok {
			t.Fatalf("capture error = %v, want an unreadable checkout", err)
		}
	})
}

// Status skips a submodule marked skip-worktree, so the check of each
// submodule after a warning skips it too (#2881).
func TestStatusAfterAWarningSkipsAHiddenSubmodule(t *testing.T) {
	r := newSnapRepo(t)
	sub := addSubmodule(r, newSnapRepo(t))
	snapGit(r.checkout, "update-index", "--skip-worktree", "sub")
	snapMustDo(os.WriteFile(filepath.Join(sub, "file"), []byte("changed\n"), 0o644))
	// Git warns about this setting on every command.
	snapGit(r.checkout, "config", "core.fsyncObjectFiles", "true")
	arguments := []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}
	if dirty, err := statusDirty(fileGit{}, r.checkout, arguments, false, "inspect tracked state"); dirty || err != nil {
		t.Fatalf("dirty = %t, error = %v", dirty, err)
	}
}

// A submodule whose folder cannot be searched may hold changes, so the
// submodule checks must not take it as never checked out (#2899).
func TestSubmoduleChecksReportAnUnsearchableSubmoduleFolder(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct{ name, path, folder string }{
		{name: "submodule folder", path: "sub", folder: "sub"},
		{name: "folder above the submodule", path: "vendor/sub", folder: "vendor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, tc.path)
			snapGit(r.checkout, "commit", "-m", "submodule")
			snapGit(r.checkout, "push", "origin", "main")
			sub := filepath.Join(r.checkout, tc.path)
			snapMustDo(os.WriteFile(filepath.Join(sub, "file"), []byte("uncommitted\n"), 0644))
			dir := filepath.Join(r.checkout, tc.folder)
			t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
			snapMustDo(os.Chmod(dir, 0600))
			unreadable := func(what string, err error) {
				t.Helper()
				problem, ok := errors.AsType[*unreadableCheckoutError](err)
				if !ok || !slices.Equal(problem.Folders, []string{tc.folder}) {
					t.Errorf("%s: error %v, want %s named unreadable", what, err, tc.folder)
				}
			}
			inspection, err := InspectSubmodules(fileGit{}, r.checkout)
			unreadable("submodule inspection", err)
			if err == nil {
				t.Logf("submodule inspection: dirty %q", inspection.Dirty)
			}
			unreadable("dirty submodule check", rejectDirtySubmodules(fileGit{}, r.checkout))
			_, err = inspectSnapshotSubmodules(fileGit{}, r.checkout, CheckoutKey{}, nil, true)
			unreadable("snapshot submodule inspection", err)
			inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			if err != nil {
				t.Errorf("inventory: %v", err)
			} else if len(inv.Blockers) != 1 || inv.Blockers[0].Kind.refusedKind() != "unreadable_checkout" ||
				!slices.Equal(inv.Blockers[0].Paths, []Scoped[string]{scoped(core.DefaultCheckoutKey(), tc.folder)}) {
				// The submodule's Git directory is not unsupported state:
				// removing it would delete the submodule's repository.
				t.Errorf("inventory blockers %v", inv.Blockers)
			}
			_, err = CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
			unreadable("live capture", err)
			// The retained-files preview of a checkout that stays in place
			// names the folder it could not search, and names it only once.
			snapGit(r.checkout, "remote", "remove", "origin")
			inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: CheckoutOwnershipRaw(nil)}}
			kept := snapMust(SessionInventory(fileGit{}, inputs))["root"]
			named := slices.DeleteFunc(slices.Clone(kept.Notices), func(notice string) bool {
				return !strings.Contains(notice, fmt.Sprintf("Git could not read %q", []string{tc.folder}))
			})
			if !kept.InPlaceOnly || len(named) != 1 {
				t.Errorf("retained preview notices %q, want %s named once", kept.Notices, tc.folder)
			}
		})
	}
}

// While a submodule's folder, or the folder of the submodule holding it,
// cannot be searched, nobody can tell which Git directory the submodule
// uses, and removing it would delete the submodule's repository. The
// structure audit leaves unclaimed Git directories to the unreadable
// blocker until the folder can be searched, then reports the retained one.
func TestStructureAuditLeavesTheGitDirectoryOfAnUnsearchableSubmodule(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		folder, key, name string
		renamed           bool
	}{
		{folder: "outer", key: "", name: "outer"},
		{folder: "outer", key: "", name: "outer", renamed: true},
		{folder: "outer/inner", key: "outer", name: "inner"},
		{folder: "wt/outer", key: "wt", name: "outer"},
		{folder: "wt/outer/inner", key: "wt/outer", name: "inner"},
		{folder: "vendor/lib", key: "", name: "vendor/lib"},
	} {
		t.Run(fmt.Sprintf("%s renamed=%t", tc.folder, tc.renamed), func(t *testing.T) {
			r := newSnapRepo(t)
			outer := newSnapRepo(t)
			snapGit(outer.checkout, "submodule", "add", newSnapRepo(t).origin, "inner")
			snapGit(outer.checkout, "commit", "-m", "inner")
			snapGit(outer.checkout, "push", "origin", "main")
			snapGit(r.checkout, "submodule", "add", outer.origin, "outer")
			snapGit(r.checkout, "submodule", "update", "--init", "--recursive")
			snapGit(r.checkout, "commit", "-m", "outer")
			snapGit(r.checkout, "push", "origin", "main")
			// Git keeps the worktree's submodules below .git/worktrees/wt.
			worktree := filepath.Join(r.checkout, "wt")
			snapGit(r.checkout, "worktree", "add", "--detach", worktree)
			snapGit(worktree, "submodule", "update", "--init", "--recursive")
			// Git keeps these below the folder .git/modules/vendor.
			for _, path := range []string{"vendor/lib", "vendor/old"} {
				snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, path)
				snapGit(r.checkout, "commit", "-m", path)
				snapGit(r.checkout, "push", "origin", "main")
			}
			snapGit(r.checkout, "submodule", "deinit", "-f", "--", "vendor/old")
			if tc.renamed {
				// The Git directory keeps the name the submodule had.
				snapGit(r.checkout, "config", "--file", ".gitmodules", "--rename-section", "submodule.outer", "submodule.renamed")
				snapGit(r.checkout, "commit", "-am", "rename")
			}
			dir := filepath.Join(r.checkout, tc.folder)
			t.Cleanup(func() { snapMustDo(os.Chmod(dir, 0755)) })
			snapMustDo(os.Chmod(dir, 0600))
			root := snapMust(filepath.EvalSymlinks(r.checkout)) + string(filepath.Separator)
			blockers := func() []string {
				var got []string
				for _, blocker := range snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())).Blockers {
					for _, path := range blocker.Paths {
						got = append(got, fmt.Sprintf("%s %s:%s", blocker.Kind.refusedKind(), path.Checkout.CheckoutPath, strings.TrimPrefix(path.Value, root)))
					}
				}
				return got
			}
			if got, want := blockers(), []string{fmt.Sprintf("unreadable_checkout %s:%s", tc.key, tc.name)}; !slices.Equal(got, want) {
				t.Errorf("blockers %q, want %q", got, want)
			}
			snapMustDo(os.Chmod(dir, 0755))
			if got, want := blockers(), []string{"unrepresented_git_state :.git/modules/vendor/old"}; !slices.Equal(got, want) {
				t.Errorf("blockers once searchable %q, want %q", got, want)
			}
		})
	}
}

// While a folder that cannot be searched hides a linked worktree inside the
// checkout, nobody can tell whether the worktree is still there, and it may
// hold work. That folder blocks capture as unreadable, together with any other
// unreadable folder, rather than the registration being called
// unrepresented, whose remedy deletes the worktree. A worktree outside the
// checkout, or one whose folder is gone, is still unrepresented.
func TestALinkedWorktreeInAFolderThatCannotBeSearchedIsUnreadable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name, worktree, locked                      string
		mode                                        os.FileMode
		submodule, link, tracked, external, removed bool
	}{
		{name: "listable worktree folder", worktree: "wt", locked: "wt", mode: 0o600},
		{name: "unlistable worktree folder", worktree: "wt", locked: "wt", mode: 0},
		{name: "folder holding the worktree", worktree: "lanes/wt", locked: "lanes", mode: 0o600},
		{name: "worktree with a submodule", worktree: "wt", locked: "wt", mode: 0o600, submodule: true},
		{name: "worktree .git linked through a folder that cannot be searched", worktree: "wt", mode: 0o600, link: true},
		{name: "beside an unreadable tracked folder", worktree: "wt", locked: "wt", mode: 0o600, tracked: true},
		{name: "external worktree", mode: 0o600, external: true},
		{name: "removed worktree", worktree: "wt", removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			if tc.submodule {
				snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, "sub")
				snapGit(r.checkout, "commit", "-m", "sub")
				snapGit(r.checkout, "push", "origin", "main")
			}
			worktree := filepath.Join(r.checkout, tc.worktree)
			locked := filepath.Join(r.checkout, tc.locked)
			if tc.external {
				worktree = filepath.Join(t.TempDir(), "external")
				locked = worktree
			}
			snapMustDo(os.MkdirAll(filepath.Dir(worktree), 0o755))
			snapGit(r.checkout, "worktree", "add", "--detach", worktree)
			if tc.submodule {
				// Git keeps the worktree's submodule below .git/worktrees/wt.
				snapGit(worktree, "submodule", "update", "--init")
			}
			if tc.link {
				locked = filepath.Join(t.TempDir(), "gitfile")
				snapMustDo(os.Mkdir(locked, 0o755))
				gitFile := filepath.Join(worktree, ".git")
				snapMustDo(os.WriteFile(filepath.Join(locked, "git"), snapMust(os.ReadFile(gitFile)), 0o644))
				snapMustDo(os.Remove(gitFile))
				snapMustDo(os.Symlink(filepath.Join(locked, "git"), gitFile))
			}
			snapMustDo(os.WriteFile(filepath.Join(worktree, "work"), []byte("unsaved"), 0o644))
			folders := []string{tc.worktree}
			if tc.locked != "" {
				folders = []string{tc.locked}
			}
			if tc.tracked {
				tracked := filepath.Join(r.checkout, "d")
				snapMustDo(os.Mkdir(tracked, 0o755))
				snapMustDo(os.WriteFile(filepath.Join(tracked, "f"), []byte("tracked"), 0o644))
				snapGit(r.checkout, "add", "d")
				snapGit(r.checkout, "commit", "-m", "tracked folder")
				t.Cleanup(func() { snapMustDo(os.Chmod(tracked, 0o755)) })
				snapMustDo(os.Chmod(tracked, 0o600))
				folders = append([]string{"d"}, folders...)
			}
			if tc.removed {
				snapMustDo(os.RemoveAll(worktree))
			} else {
				t.Cleanup(func() { snapMustDo(os.Chmod(locked, 0o755)) })
				snapMustDo(os.Chmod(locked, tc.mode))
			}
			root := snapMust(filepath.EvalSymlinks(r.checkout)) + string(filepath.Separator)
			inventory := func() WorkspaceInventory {
				return snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged()))
			}
			blockers := func(inv WorkspaceInventory) []string {
				var got []string
				for _, blocker := range inv.Blockers {
					for _, path := range blocker.Paths {
						got = append(got, fmt.Sprintf("%s %s", blocker.Kind.refusedKind(), strings.TrimPrefix(path.Value, root)))
					}
				}
				return got
			}
			live := func() error {
				_, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
				return err
			}
			export := func() error {
				_, err := CollectGitSnapshot(fileGit{}, r.checkout, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{}})
				return err
			}
			if tc.external || tc.removed {
				want := []string{"unrepresented_git_state " + strings.TrimPrefix(worktree, root)}
				if got := blockers(inventory()); !slices.Equal(got, want) {
					t.Fatalf("blockers %q, want %q", got, want)
				}
				return
			}
			var want []string
			for _, folder := range folders {
				want = append(want, "unreadable_checkout "+folder)
			}
			if got := blockers(inventory()); !slices.Equal(got, want) {
				t.Errorf("blockers %q, want %q", got, want)
			}
			hidden := folders[len(folders)-1]
			for name, capture := range map[string]func() error{"live capture": live, "export": export} {
				if problem, ok := errors.AsType[*unreadableCheckoutError](capture()); !ok || !slices.Contains(problem.Folders, hidden) {
					t.Errorf("%s error = %v, want folder %s unreadable", name, problem, hidden)
				}
			}
			snapMustDo(os.Chmod(locked, 0o755))
			if tc.tracked {
				snapMustDo(os.Chmod(filepath.Join(r.checkout, "d"), 0o755))
			}
			if inv := inventory(); len(inv.Blockers) != 0 || len(inv.Worktrees) != 1 || inv.Worktrees[0].Path != tc.worktree {
				t.Fatalf("once searchable: blockers %q, worktrees %v", blockers(inv), inv.Worktrees)
			}
		})
	}
}

// A linked worktree registered below a folder that was later replaced by a
// symbolic link lives where the link leads, and Git, looking at the checkout,
// does not follow the link. When a folder on the way there cannot be searched,
// it blocks capture as unreadable only when it is in the checkout; a folder
// outside is never named as the checkout's. The worktree is then outside the
// checkout in effect and, like an external worktree that cannot be read, is
// unrepresented. The other worktrees are still inventoried either way.
func TestALinkedWorktreeBehindALinkToAFolderThatCannotBeSearched(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name                             string
		mode                             os.FileMode
		external, link, inside, dangling bool
		// hidden is the folder named unreadable when the refusal is in the
		// checkout; empty when it is outside.
		hidden string
		// lockWorktree makes the worktree itself, not the folder holding
		// it, unsearchable.
		lockWorktree bool
	}{
		{name: "link to a folder outside", mode: 0o600, link: true},
		{name: "link to an unlistable folder outside", mode: 0, link: true},
		{name: "link to a folder in the checkout", mode: 0o600, link: true, inside: true, hidden: "moved"},
		{name: "link to a folder in the checkout holding an unsearchable worktree", mode: 0o600, link: true, inside: true, hidden: "moved/wt", lockWorktree: true},
		{name: "dangling link", link: true, dangling: true},
		{name: "external worktree below a link", mode: 0o600, external: true, link: true},
		{name: "external worktree below a folder", mode: 0o600, external: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			outside := t.TempDir()
			base := r.checkout
			if tc.external {
				base = outside
			}
			parent := filepath.Join(base, "lanes")
			snapMustDo(os.Mkdir(parent, 0o755))
			worktree := filepath.Join(parent, "wt")
			snapGit(r.checkout, "worktree", "add", "--detach", worktree)
			snapMustDo(os.WriteFile(filepath.Join(worktree, "work"), []byte("unsaved"), 0o644))
			snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, "ok"))
			locked := parent
			if tc.link {
				locked = filepath.Join(outside, "moved")
				if tc.inside {
					locked = filepath.Join(r.checkout, "moved")
				}
				snapMustDo(os.Rename(parent, locked))
				// Export refuses a link with an absolute target.
				snapMustDo(os.Symlink(snapMust(filepath.Rel(filepath.Dir(parent), locked)), parent))
				if tc.lockWorktree {
					locked = filepath.Join(locked, "wt")
				}
			}
			if tc.dangling {
				snapMustDo(os.RemoveAll(locked))
			} else {
				t.Cleanup(func() { snapMustDo(os.Chmod(locked, 0o755)) })
				snapMustDo(os.Chmod(locked, tc.mode))
			}
			root := snapMust(filepath.EvalSymlinks(r.checkout)) + string(filepath.Separator)
			inventory := func() WorkspaceInventory {
				inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
				if err != nil {
					t.Fatalf("inventory: %v", err)
				}
				return inv
			}
			report := func(inv WorkspaceInventory) (blockers []string, worktrees []string) {
				for _, blocker := range inv.Blockers {
					for _, path := range blocker.Paths {
						blockers = append(blockers, fmt.Sprintf("%s %s", blocker.Kind.refusedKind(), strings.TrimPrefix(path.Value, root)))
					}
				}
				for _, nested := range inv.Worktrees {
					worktrees = append(worktrees, nested.Path)
				}
				return blockers, worktrees
			}
			live := func() error {
				_, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
				return err
			}
			export := func() error {
				_, err := CollectGitSnapshot(fileGit{}, r.checkout, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{}})
				return err
			}
			blockers, worktrees := report(inventory())
			if tc.hidden != "" {
				if want := []string{"unreadable_checkout " + tc.hidden}; !slices.Equal(blockers, want) {
					t.Errorf("blockers %q, want %q", blockers, want)
				}
				for name, capture := range map[string]func() error{"live capture": live, "export": export} {
					if problem, ok := errors.AsType[*unreadableCheckoutError](capture()); !ok || !slices.Equal(problem.Folders, []string{tc.hidden}) {
						t.Errorf("%s error = %v, want folder %s unreadable", name, problem, tc.hidden)
					}
				}
			} else {
				if want := []string{"unrepresented_git_state " + strings.TrimPrefix(worktree, root)}; !slices.Equal(blockers, want) {
					t.Errorf("blockers %q, want %q", blockers, want)
				}
				// Export takes only the worktrees in the checkout, and this one
				// is not; it refuses no more than the link out of the checkout.
				want := "<nil>"
				if !tc.external {
					want = "symlink 'lanes' escapes the repository"
				}
				if got := fmt.Sprint(export()); got != want {
					t.Errorf("export error %s, want %s", got, want)
				}
				snapshot, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
				if err != nil {
					t.Fatalf("live capture: %v", err)
				}
				omitted := fmt.Sprintf("Commits reachable only from external linked worktree %s were omitted.", worktree)
				if slices.Contains(snapshot.Metadata.Notices, omitted) == tc.dangling {
					t.Errorf("live capture notices %q, want omitted worktree noted unless it is gone", snapshot.Metadata.Notices)
				}
			}
			if !slices.Contains(worktrees, "ok") {
				t.Errorf("worktrees %q, want ok inventoried", worktrees)
			}
			if tc.dangling {
				return
			}
			snapMustDo(os.Chmod(locked, 0o755))
			blockers, worktrees = report(inventory())
			want := "moved/wt"
			if !tc.inside {
				want = ".mj/worktrees/external-"
			}
			if len(blockers) != 0 || len(worktrees) != 2 || !strings.HasPrefix(worktrees[0], want) || worktrees[1] != "ok" {
				t.Fatalf("once searchable: blockers %q, worktrees %q", blockers, worktrees)
			}
		})
	}
}

// Launch settings that cannot be looked up are not missing settings:
// capture and restore must report the failure rather than pass over the
// session's project memory.
func TestProjectMemoryLaunchSettingsBehindAFolderThatCannotBeSearched(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	temp := t.TempDir()
	relay, hidden := filepath.Join(temp, "relay"), filepath.Join(temp, "hidden")
	home, workspace := filepath.Join(temp, "home"), filepath.Join(temp, "workspace")
	for _, path := range []string{relay, hidden, home, workspace} {
		snapMustDo(os.Mkdir(path, 0o700))
	}
	settings := filepath.Join(hidden, "launch.json")
	snapMustDo(os.WriteFile(settings, []byte(`{"project_memory":{"root":"`+filepath.Join(home, "memory")+`"}}`), 0o600))
	snapMustDo(os.Symlink(settings, filepath.Join(relay, "launch.json")))
	t.Cleanup(func() { snapMustDo(os.Chmod(hidden, 0o700)) })
	snapMustDo(os.Chmod(hidden, 0))

	roots, err := projectMemoryRoots(&CheckpointRestoreSpec{RelayRoot: relay, HarnessHome: home})
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("restore: roots %v, error %v; want a permission error", roots, err)
	}
	artifacts, _, err := CollectCheckpointSupplementalArtifacts(relay, home, workspace, nil)
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("capture: artifacts %v, error %v; want a permission error", artifactPaths(artifacts), err)
	}
}

// A linked worktree in the checkout whose .git cannot be read, itself or
// where its link leads, holds work Git cannot attribute: it blocks capture as
// unreadable, rather than being dropped from live capture and called
// unrepresented, whose remedy deletes it. Only a worktree in the checkout is
// named; one outside stays unrepresented, and the other worktrees are still
// inventoried. Readable content that is not a .git file is not unreadable.
func TestALinkedWorktreeWhoseGitFileCannotBeReadIsUnreadable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		// worktree is the registered path in the checkout, or below the
		// outside folder when external is set.
		worktree string
		// link replaces the worktree's .git with a link to a copy, in the
		// checkout or outside it.
		link, linkInside bool
		// moved replaces the folder holding the worktree with a link to
		// "moved" in the checkout.
		moved    bool
		external bool
		// garbage replaces the .git with readable content Git rejects.
		garbage bool
		// hidden is the folder named unreadable; empty when none is.
		hidden string
	}{
		{name: "unreadable .git", worktree: "wt", hidden: "wt"},
		{name: ".git linked to an unreadable file outside", worktree: "wt", link: true, hidden: "wt"},
		{name: ".git linked to an unreadable file in the checkout", worktree: "wt", link: true, linkInside: true, hidden: "wt"},
		{name: "behind a link in the checkout", worktree: "lanes/wt", moved: true, hidden: "moved/wt"},
		{name: "external worktree", worktree: "wt", external: true},
		{name: "readable .git that is not a .git file", worktree: "wt", garbage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			outside := t.TempDir()
			base := r.checkout
			if tc.external {
				base = outside
			}
			worktree := filepath.Join(base, tc.worktree)
			snapMustDo(os.MkdirAll(filepath.Dir(worktree), 0o755))
			snapGit(r.checkout, "worktree", "add", "--detach", worktree)
			snapMustDo(os.WriteFile(filepath.Join(worktree, "work"), []byte("unsaved"), 0o644))
			snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, "ok"))
			gitFile := filepath.Join(worktree, ".git")
			content := snapMust(os.ReadFile(gitFile))
			locked := gitFile
			if tc.moved {
				parent := filepath.Dir(worktree)
				moved := filepath.Join(r.checkout, "moved")
				snapMustDo(os.Rename(parent, moved))
				// Export refuses a link with an absolute target.
				snapMustDo(os.Symlink("moved", parent))
				locked = filepath.Join(moved, "wt", ".git")
			}
			if tc.link {
				locked = filepath.Join(outside, "gitfile")
				target := locked
				if tc.linkInside {
					// Git skips the folder of another worktree, so the copy
					// sits in the worktree itself.
					locked = filepath.Join(worktree, "gitfile")
					target = "gitfile"
				}
				snapMustDo(os.WriteFile(locked, content, 0o644))
				snapMustDo(os.Remove(gitFile))
				snapMustDo(os.Symlink(target, gitFile))
			}
			if tc.garbage {
				snapMustDo(os.WriteFile(gitFile, []byte("garbage\n"), 0o644))
			} else {
				t.Cleanup(func() { snapMustDo(os.Chmod(locked, 0o644)) })
				snapMustDo(os.Chmod(locked, 0))
			}
			root := snapMust(filepath.EvalSymlinks(r.checkout)) + string(filepath.Separator)
			inventory := func() WorkspaceInventory {
				inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
				if err != nil {
					t.Fatalf("inventory: %v", err)
				}
				return inv
			}
			report := func(inv WorkspaceInventory) (blockers []string, worktrees []string) {
				for _, blocker := range inv.Blockers {
					for _, path := range blocker.Paths {
						blockers = append(blockers, fmt.Sprintf("%s %s", blocker.Kind.refusedKind(), strings.TrimPrefix(path.Value, root)))
					}
				}
				for _, nested := range inv.Worktrees {
					worktrees = append(worktrees, nested.Path)
				}
				return blockers, worktrees
			}
			live := func() (WorkspaceSnapshot, error) {
				return CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
			}
			export := func() error {
				_, err := CollectGitSnapshot(fileGit{}, r.checkout, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{}})
				return err
			}
			blockers, worktrees := report(inventory())
			switch {
			case tc.hidden != "":
				if want := []string{"unreadable_checkout " + tc.hidden}; !slices.Equal(blockers, want) {
					t.Errorf("blockers %q, want %q", blockers, want)
				}
				_, liveErr := live()
				for name, err := range map[string]error{"live capture": liveErr, "export": export()} {
					if problem, ok := errors.AsType[*unreadableCheckoutError](err); !ok || !slices.Equal(problem.Folders, []string{tc.hidden}) {
						t.Errorf("%s error = %v, want folder %s unreadable", name, err, tc.hidden)
					}
				}
			case tc.external:
				if want := []string{"unrepresented_git_state " + worktree}; !slices.Equal(blockers, want) {
					t.Errorf("blockers %q, want %q", blockers, want)
				}
				if err := export(); err != nil {
					t.Errorf("export: %v", err)
				}
				snapshot, err := live()
				if err != nil {
					t.Fatalf("live capture: %v", err)
				}
				omitted := fmt.Sprintf("Commits reachable only from external linked worktree %s were omitted.", worktree)
				if !slices.Contains(snapshot.Metadata.Notices, omitted) {
					t.Errorf("live capture notices %q, want the omitted worktree noted", snapshot.Metadata.Notices)
				}
			default:
				if slices.ContainsFunc(blockers, func(blocker string) bool { return strings.HasPrefix(blocker, "unreadable_checkout") }) {
					t.Errorf("blockers %q, want none unreadable", blockers)
				}
				if _, err := live(); errors.As(err, new(*unreadableCheckoutError)) {
					t.Errorf("live capture error = %v, want none unreadable", err)
				}
			}
			if !slices.Contains(worktrees, "ok") {
				t.Errorf("worktrees %q, want ok inventoried", worktrees)
			}
			if tc.garbage {
				snapMustDo(os.WriteFile(gitFile, content, 0o644))
			} else {
				snapMustDo(os.Chmod(locked, 0o644))
			}
			blockers, worktrees = report(inventory())
			want := tc.hidden
			switch {
			case tc.external:
				want = ".mj/worktrees/external-"
			case tc.hidden == "":
				want = tc.worktree
			}
			others := slices.DeleteFunc(slices.Clone(worktrees), func(path string) bool { return path == "ok" })
			if len(blockers) != 0 || len(worktrees) != 2 || len(others) != 1 || !strings.HasPrefix(others[0], want) {
				t.Fatalf("once readable: blockers %q, worktrees %q", blockers, worktrees)
			}
		})
	}
}

// A linked worktree registration in the checkout's Git directory that cannot
// be read hides whether it is a worktree, and where; `git worktree list`
// leaves it out, so the worktree may hold work. Inside the checkout the
// registration, or the worktrees folder when that is what cannot be read, is
// unreadable, and the other worktrees are still inventoried. A Git directory
// outside the checkout is never named as the checkout's: the registration is
// refused plainly. An entry Git does not take as a registration, such as a
// stray file or a link that leads to no folder, blocks nothing. Git follows
// an entry that is a link, and so does the inventory; the entry is the
// folder it names.
func TestALinkedWorktreeRegistrationThatCannotBeReadIsUnreadable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		// locked is what is made unreadable, relative to the Git directory.
		locked string
		mode   os.FileMode
		// link replaces gitdir with a link to a copy outside.
		link bool
		// stray writes locked as a file instead of changing a registration.
		stray bool
		// folder replaces locked with a folder, and loop with a link to
		// itself. Git skips the registration, which is unrepresented.
		folder bool
		loop   bool
		// linked moves wt's registration "inside" the Git directory, to
		// regs/wt, or "outside" the checkout, and links its entry there.
		linked string
		// orphan adds a module Git directory nothing claims to wt's
		// registration, where the link leads.
		orphan bool
		// links are more entries in the worktrees folder, as name and
		// target of a link.
		links [][2]string
		// unrepresented is the folder named unrepresented Git state; empty
		// when none is.
		unrepresented string
		// outside keeps the Git directory outside the checkout.
		outside bool
		// own captures the linked worktree wt instead of the checkout.
		own bool
		// hidden is the folder named unreadable; empty when none is.
		hidden string
		// okHidden is whether the healthy worktree ok is hidden too.
		okHidden bool
	}{
		{name: "unreadable gitdir", locked: "worktrees/wt/gitdir", hidden: ".git/worktrees/wt"},
		{name: "gitdir linked to an unreadable file outside", locked: "worktrees/wt/gitdir", link: true, hidden: ".git/worktrees/wt"},
		{name: "unlistable registration", locked: "worktrees/wt", hidden: ".git/worktrees/wt"},
		{name: "unsearchable registration", locked: "worktrees/wt", mode: 0o600, hidden: ".git/worktrees/wt"},
		{name: "unlistable worktrees folder", locked: "worktrees", hidden: ".git/worktrees", okHidden: true},
		{name: "unsearchable worktrees folder", locked: "worktrees", mode: 0o600, hidden: ".git/worktrees", okHidden: true},
		{name: "stray unreadable file", locked: "worktrees/.DS_Store", stray: true},
		{name: "gitdir is a folder", locked: "worktrees/wt/gitdir", folder: true, unrepresented: ".git/worktrees/wt"},
		{name: "linked registration with an unreadable gitdir", locked: "worktrees/wt/gitdir", linked: "inside", hidden: ".git/worktrees/wt"},
		{name: "linked registration outside that cannot be searched", locked: "worktrees/wt", mode: 0o600, linked: "outside", hidden: ".git/worktrees/wt"},
		{name: "link to a registration through a folder that cannot be searched", locked: "regs", mode: 0o600, linked: "inside", hidden: ".git/worktrees/wt"},
		{name: "linked registration of the captured linked worktree", locked: "worktrees/wt/gitdir", linked: "inside", own: true},
		{name: "linked registration outside with an orphan module", locked: "worktrees/wt/modules", mode: 0o755, linked: "outside", orphan: true},
		{name: "linked registration outside with modules that cannot be read", locked: "worktrees/wt/modules", linked: "outside", orphan: true},
		{name: "linked registration whose gitdir is a link loop", locked: "worktrees/wt/gitdir", linked: "inside", loop: true, unrepresented: ".git/worktrees/wt"},
		{name: "links to no registration", locked: "worktrees/.DS_Store", stray: true, links: [][2]string{{"loop", "loop"}, {"ghost", "missing"}, {"file", "../HEAD"}, {"through", "../HEAD/child"}, {"up", ".."}}},
		{name: "link to a folder with no gitdir", locked: "worktrees/.DS_Store", stray: true, links: [][2]string{{"self", "."}}, unrepresented: ".git/worktrees/self"},
		{name: "Git directory outside the checkout", locked: "worktrees/wt/gitdir", outside: true},
		{name: "registration of the captured linked worktree", locked: "worktrees/wt/gitdir", own: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r *snapRepo
			gitDir := ""
			if tc.outside {
				temp := t.TempDir()
				gitDir = filepath.Join(temp, "git")
				r = newSnapRepoIn(temp, "sha1", "--separate-git-dir="+gitDir)
			} else {
				r = newSnapRepo(t)
				gitDir = filepath.Join(r.checkout, ".git")
			}
			worktree := filepath.Join(r.checkout, "wt")
			snapGit(r.checkout, "worktree", "add", "--detach", worktree)
			snapMustDo(os.WriteFile(filepath.Join(worktree, "work"), []byte("unsaved"), 0o644))
			snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, "ok"))
			if tc.linked != "" {
				entry := filepath.Join(gitDir, "worktrees", "wt")
				moved := filepath.Join(gitDir, "regs", "wt")
				if tc.linked == "outside" {
					moved = filepath.Join(t.TempDir(), "wt")
				}
				snapMustDo(os.MkdirAll(filepath.Dir(moved), 0o755))
				snapMustDo(os.Rename(entry, moved))
				// Git finds the common directory from where the link leads.
				snapMustDo(os.WriteFile(filepath.Join(moved, "commondir"), []byte(gitDir+"\n"), 0o644))
				snapMustDo(os.Symlink(moved, entry))
				if tc.orphan {
					snapMustDo(os.MkdirAll(filepath.Join(moved, "modules", "orphan"), 0o755))
				}
			}
			for _, link := range tc.links {
				snapMustDo(os.Symlink(link[1], filepath.Join(gitDir, "worktrees", link[0])))
			}
			locked := filepath.Join(gitDir, tc.locked)
			restore := os.FileMode(0o755)
			switch {
			case tc.stray:
				snapMustDo(os.WriteFile(locked, nil, 0o644))
			case tc.link:
				copied := filepath.Join(t.TempDir(), "gitdir")
				snapMustDo(os.WriteFile(copied, snapMust(os.ReadFile(locked)), 0o644))
				snapMustDo(os.Remove(locked))
				snapMustDo(os.Symlink(copied, locked))
				locked = copied
			}
			if info := snapMust(os.Stat(locked)); info.Mode().IsRegular() {
				restore = 0o644
			}
			readable := func() { snapMustDo(os.Chmod(locked, restore)) }
			if tc.folder || tc.loop {
				content := snapMust(os.ReadFile(locked))
				snapMustDo(os.Remove(locked))
				if tc.folder {
					snapMustDo(os.Mkdir(locked, 0o755))
				} else {
					snapMustDo(os.Symlink(filepath.Base(locked), locked))
				}
				readable = func() {
					snapMustDo(os.RemoveAll(locked))
					snapMustDo(os.WriteFile(locked, content, 0o644))
				}
			} else {
				snapMustDo(os.Chmod(locked, tc.mode))
			}
			if len(tc.links) > 0 {
				readable = func() {
					snapMustDo(os.Chmod(locked, restore))
					for _, link := range tc.links {
						if err := os.Remove(filepath.Join(gitDir, "worktrees", link[0])); !errors.Is(err, fs.ErrNotExist) {
							snapMustDo(err)
						}
					}
				}
			}
			t.Cleanup(readable)
			checkout, trees := r.checkout, []string{"ok", "wt"}
			if tc.own {
				checkout, trees = worktree, nil
			}
			root := snapMust(filepath.EvalSymlinks(checkout)) + string(filepath.Separator)
			inventory := func() (WorkspaceInventory, error) {
				return WorkspaceInventoryOf(fileGit{}, checkout, CheckoutOwnershipManaged())
			}
			report := func(inv WorkspaceInventory) (blockers []string, worktrees []string) {
				for _, blocker := range inv.Blockers {
					for _, path := range blocker.Paths {
						blockers = append(blockers, fmt.Sprintf("%s %s", blocker.Kind.refusedKind(), strings.TrimPrefix(path.Value, root)))
					}
				}
				for _, nested := range inv.Worktrees {
					worktrees = append(worktrees, nested.Path)
				}
				return blockers, worktrees
			}
			live := func() error {
				_, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
				return err
			}
			export := func() error {
				_, err := CollectGitSnapshot(fileGit{}, checkout, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{}})
				return err
			}
			inv, inventoryErr := inventory()
			switch {
			case tc.outside:
				for name, err := range map[string]error{"inventory": inventoryErr, "live capture": live(), "export": export()} {
					if err == nil || errors.As(err, new(*unreadableCheckoutError)) || !strings.Contains(err.Error(), filepath.Join("worktrees", "wt")) {
						t.Errorf("%s error = %v, want the outside registration refused plainly", name, err)
					}
				}
			case tc.unrepresented != "":
				blockers, worktrees := report(inv)
				wantTrees := trees
				if tc.folder || tc.loop {
					wantTrees = []string{"ok"}
				}
				if want := []string{"unrepresented_git_state " + tc.unrepresented}; inventoryErr != nil || !slices.Equal(blockers, want) || !slices.Equal(worktrees, wantTrees) {
					t.Errorf("inventory blockers %q, worktrees %q, error %v, want %q and %q", blockers, worktrees, inventoryErr, want, wantTrees)
				}
				if err := live(); err != nil {
					t.Errorf("live capture: %v", err)
				}
				// Git takes wt for a repository of its own, which export
				// refuses as it always has.
				if err := export(); errors.As(err, new(*unreadableCheckoutError)) {
					t.Errorf("export error = %v, want none unreadable", err)
				}
			case tc.hidden != "":
				blockers, worktrees := report(inv)
				if want := []string{"unreadable_checkout " + tc.hidden}; inventoryErr != nil || !slices.Equal(blockers, want) {
					t.Errorf("inventory blockers %q, error %v, want %q", blockers, inventoryErr, want)
				} else if slices.Contains(worktrees, "ok") == tc.okHidden {
					t.Errorf("worktrees %q, want ok inventoried: %v", worktrees, !tc.okHidden)
				}
				for name, err := range map[string]error{"live capture": live(), "export": export()} {
					if problem, ok := errors.AsType[*unreadableCheckoutError](err); !ok || !slices.Equal(problem.Folders, []string{tc.hidden}) {
						t.Errorf("%s error = %v, want folder %s unreadable", name, err, tc.hidden)
					}
				}
			default:
				if inventoryErr != nil {
					t.Fatalf("inventory: %v", inventoryErr)
				}
				if blockers, worktrees := report(inv); len(blockers) != 0 || !slices.Equal(worktrees, trees) {
					t.Errorf("blockers %q, worktrees %q, want none and %q", blockers, worktrees, trees)
				}
				for name, err := range map[string]error{"live capture": live(), "export": export()} {
					if err != nil {
						t.Errorf("%s: %v", name, err)
					}
				}
			}
			readable()
			inv, err := inventory()
			if err != nil {
				t.Fatalf("once readable: inventory: %v", err)
			}
			if blockers, worktrees := report(inv); len(blockers) != 0 || !slices.Equal(worktrees, trees) {
				t.Fatalf("once readable: blockers %q, worktrees %q", blockers, worktrees)
			}
		})
	}
}

// A worktrees folder that can be listed but not searched hides nothing when
// the listing shows no folder or link in it: a stray file there is not a
// registration and blocks nothing.
func TestAWorktreesFolderThatCannotBeSearchedHidesNoStrayFile(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	r := newSnapRepo(t)
	folder := filepath.Join(r.checkout, ".git", "worktrees")
	snapMustDo(os.Mkdir(folder, 0o755))
	snapMustDo(os.WriteFile(filepath.Join(folder, ".DS_Store"), nil, 0o644))
	t.Cleanup(func() { snapMustDo(os.Chmod(folder, 0o755)) })
	snapMustDo(os.Chmod(folder, 0o600))
	inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
	if err != nil || len(inv.Blockers) != 0 {
		t.Errorf("inventory blockers %+v, error %v, want none", inv.Blockers, err)
	}
	if _, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true); err != nil {
		t.Errorf("live capture: %v", err)
	}
	if _, err := CollectGitSnapshot(fileGit{}, r.checkout, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{}}); err != nil {
		t.Errorf("export: %v", err)
	}
}

// A worktree registration in a submodule's Git directory that cannot be read
// hides whether, and where, the submodule has a linked worktree that may hold
// work. Inside the checkout it is unreadable, as the checkout's own are, and
// the other worktrees, the submodule's included, are still inventoried. Live
// capture and export never capture a submodule's worktrees, readable or not,
// so they are unaffected.
func TestASubmoduleWorktreeRegistrationThatCannotBeReadIsUnreadable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		// locked is what is made unreadable, relative to the submodule's
		// Git directory.
		locked string
		mode   os.FileMode
		// hidden is the folder named unreadable.
		hidden string
		// otherHidden is whether the submodule's healthy worktree is hidden
		// too.
		otherHidden bool
	}{
		{name: "unreadable gitdir", locked: "worktrees/lane/gitdir", hidden: ".git/modules/sub/worktrees/lane"},
		{name: "unsearchable registration", locked: "worktrees/lane", mode: 0o600, hidden: ".git/modules/sub/worktrees/lane"},
		{name: "unlistable worktrees folder", locked: "worktrees", hidden: ".git/modules/sub/worktrees", otherHidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			module := newSnapRepo(t)
			snapGit(r.checkout, "-c", "protocol.file.allow=always", "submodule", "add", module.origin, "sub")
			snapGit(r.checkout, "commit", "-m", "registered submodule")
			snapGit(r.checkout, "push", "origin", "main")
			sub := filepath.Join(r.checkout, "sub")
			for _, name := range []string{"lane", "other"} {
				snapGit(sub, "worktree", "add", "--detach", filepath.Join(sub, name))
			}
			snapMustDo(os.WriteFile(filepath.Join(sub, "lane", "work"), []byte("unsaved"), 0o644))
			snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, "ok"))
			locked := filepath.Join(r.checkout, ".git", "modules", "sub", tc.locked)
			restore := os.FileMode(0o755)
			if snapMust(os.Stat(locked)).Mode().IsRegular() {
				restore = 0o644
			}
			readable := func() { snapMustDo(os.Chmod(locked, restore)) }
			t.Cleanup(readable)
			snapMustDo(os.Chmod(locked, tc.mode))
			root := snapMust(filepath.EvalSymlinks(r.checkout)) + string(filepath.Separator)
			check := func(when string, want []string) {
				t.Helper()
				inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
				if err != nil {
					t.Fatalf("%s: inventory: %v", when, err)
				}
				var blockers, worktrees []string
				for _, blocker := range inv.Blockers {
					for _, path := range blocker.Paths {
						blockers = append(blockers, fmt.Sprintf("%s %s", blocker.Kind.refusedKind(), strings.TrimPrefix(path.Value, root)))
					}
				}
				for _, nested := range inv.Worktrees {
					worktrees = append(worktrees, nested.Path)
				}
				slices.Sort(blockers)
				if !slices.Equal(blockers, want) || !slices.Equal(worktrees, []string{"ok"}) {
					t.Errorf("%s: blockers %q, worktrees %q, want %q and ok", when, blockers, worktrees, want)
				}
			}
			want := []string{"unreadable_checkout " + tc.hidden}
			if !tc.otherHidden {
				want = append(want, "unrepresented_git_state sub/other")
			}
			check("unreadable", want)
			_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "managed.pack"), anyConsent(), nil)
			if refused, ok := refusedAs[SnapshotRefusedUnreadableCheckout](err); !ok || !slices.Equal(refused.Folders, []string{tc.hidden}) {
				t.Errorf("managed capture error = %v, want folder %s unreadable", err, tc.hidden)
			}
			if _, err := CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true); err != nil {
				t.Errorf("live capture: %v", err)
			}
			if _, err := CollectGitSnapshot(fileGit{}, r.checkout, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{}}); err != nil {
				t.Errorf("export: %v", err)
			}
			readable()
			check("once readable", []string{"unrepresented_git_state sub/lane", "unrepresented_git_state sub/other"})
		})
	}
}

// A checked-out submodule whose .git Git cannot read, itself or where its
// link leads, may hold work Git cannot see: every check names the submodule
// unreadable rather than failing with Git's error (#2973), as when its folder
// cannot be searched (#2899). A .git folder Git cannot read as a repository
// is unreadable too, and so is the Git directory a readable .git file names
// (#3047). A dangling .git link is a submodule never checked out.
func TestASubmoduleWhoseGitCannotBeReadIsUnreadable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		// link replaces sub/.git with a link to a copy: outside the checkout,
		// below a folder outside it, or in the submodule.
		link, linkBelow, linkInside bool
		// folder replaces sub/.git with the submodule's Git directory, as a
		// submodule cloned before Git kept them in .git/modules.
		folder bool
		// gitdir keeps the .git file and locks the Git directory it names,
		// .git/modules/sub, or what locked names in it. hop moves the Git
		// directory outside and names it through a link followed by "..",
		// which the system resolves where the link leads.
		gitdir, hop bool
		// locked is made unreadable with mode, relative to the .git folder
		// when folder is set and to the Git directory when gitdir is.
		locked string
		mode   os.FileMode
		// dangling replaces sub/.git with a link to nothing.
		dangling bool
		// head packs the submodule's refs and leaves HEAD on the packed
		// branch ("packed"), on a loose symbolic ref to it ("symref"), as
		// a link to it ("link"), or detached ("detached"). Git then reads
		// packed-refs to resolve HEAD, except when detached, and stops the
		// checkout's own scans where it cannot (#3107).
		head string
		// shared splits the Git directory as a linked worktree's admin
		// folder is (#3057): HEAD and the index stay, and a commondir file
		// names .git/modules/common, which holds the rest. It writes the
		// name "relative", "absolute", from a file a commondir link leads
		// to through a folder that cannot be searched ("link"), relative
		// to a folder below one that cannot be searched ("below"), or
		// through a folder that cannot be searched and then "..", which
		// Git strips from the name without searching it, after a folder
		// ("dotdot") or after a link to one ("linkdotdot"), or "relative"
		// ended by a NUL in a sparse file larger than Git's .git file limit
		// ("nul").
		shared string
		// inCommon takes locked relative to the common folder.
		inCommon bool
		// stops is whether Git cannot find the common folder, which stops
		// the checkout's own scans too.
		stops bool
		// readable is whether Git reads the Git directory although the
		// system cannot follow the path as it is written.
		readable bool
		// worktreeConfig sets extensions.worktreeConfig in the common
		// folder's config, through which Git also reads config.worktree in
		// the Git directory (#3175): "true" with repository format 1,
		// "valueless" as a key with no value with format 0, "false", only
		// in a file the config includes ("include"), which Git's check of
		// the repository's format does not read, or not at all ("unset").
		// locked "config.worktree" creates that file; with no locked file,
		// Git finds none to read.
		worktreeConfig string
	}{
		{name: "unreadable .git file"},
		{name: ".git linked to an unreadable file outside", link: true},
		{name: ".git linked to a file below a folder that cannot be searched", link: true, linkBelow: true},
		{name: ".git linked to an unreadable file in the submodule", link: true, linkInside: true},
		{name: "unlistable .git folder", folder: true},
		{name: "unsearchable .git folder", folder: true, mode: 0o600},
		{name: ".git folder whose HEAD cannot be read", folder: true, locked: "HEAD"},
		{name: ".git folder whose objects cannot be searched", folder: true, locked: "objects"},
		{name: ".git folder whose refs cannot be searched", folder: true, locked: "refs"},
		{name: ".git folder whose config cannot be read", folder: true, locked: "config"},
		{name: ".git folder whose index cannot be read", folder: true, locked: "index"},
		{name: ".git folder whose packed-refs cannot be read", folder: true, locked: "packed-refs"},
		{name: ".git folder whose packed-refs holding HEAD cannot be read", folder: true, locked: "packed-refs", head: "packed"},
		{name: ".git folder whose packed-refs holding HEAD through a symbolic ref cannot be read", folder: true, locked: "packed-refs", head: "symref"},
		{name: ".git folder whose packed-refs holding HEAD through a link cannot be read", folder: true, locked: "packed-refs", head: "link"},
		{name: ".git folder whose packed-refs cannot be read with HEAD detached", folder: true, locked: "packed-refs", head: "detached"},
		{name: "unlistable Git directory named by the .git file", gitdir: true},
		{name: "unsearchable Git directory named by the .git file", gitdir: true, mode: 0o600},
		{name: "Git directory named by the .git file below a folder that cannot be searched", gitdir: true, locked: ".."},
		{name: "Git directory named by the .git file below a folder that can be listed but not searched", gitdir: true, locked: "..", mode: 0o600},
		{name: "Git directory named by the .git file whose HEAD cannot be read", gitdir: true, locked: "HEAD"},
		{name: "Git directory named by the .git file whose objects cannot be searched", gitdir: true, locked: "objects"},
		{name: "Git directory named by the .git file whose refs cannot be searched", gitdir: true, locked: "refs"},
		{name: "Git directory named by the .git file whose config cannot be read", gitdir: true, locked: "config"},
		{name: "Git directory named by the .git file whose index cannot be read", gitdir: true, locked: "index"},
		{name: "Git directory named by the .git file whose packed-refs cannot be read", gitdir: true, locked: "packed-refs"},
		{name: "Git directory named by the .git file whose packed-refs holding HEAD cannot be read", gitdir: true, locked: "packed-refs", head: "packed"},
		{name: "Git directory named by the .git file whose packed-refs holding HEAD through a symbolic ref cannot be read", gitdir: true, locked: "packed-refs", head: "symref"},
		{name: "Git directory named by the .git file whose packed-refs holding HEAD through a link cannot be read", gitdir: true, locked: "packed-refs", head: "link"},
		{name: "Git directory named by the .git file whose packed-refs cannot be read with HEAD detached", gitdir: true, locked: "packed-refs", head: "detached"},
		{name: "Git directory named by a linked .git file, which cannot be searched", gitdir: true, link: true},
		{name: "Git directory named by an absolute .git file, which cannot be searched", gitdir: true, locked: "."},
		{name: "Git directory named through a link and then ..", gitdir: true, hop: true},
		{name: "dangling .git link", dangling: true},
		{name: "split Git directory named by the .git file whose commondir cannot be read", gitdir: true, shared: "relative", locked: "commondir", stops: true},
		{name: "split .git folder whose commondir cannot be read", folder: true, shared: "relative", locked: "commondir", stops: true},
		{name: "split Git directory named by the .git file whose commondir links through a folder that cannot be searched", gitdir: true, shared: "link", stops: true},
		{name: "split Git directory named by the .git file whose commondir names a folder below one that cannot be searched", gitdir: true, shared: "below", stops: true},
		{name: "split .git folder whose commondir names a folder below one that can be listed but not searched", folder: true, shared: "below", mode: 0o600, stops: true},
		{name: "split Git directory named by the .git file whose index cannot be read", gitdir: true, shared: "relative", locked: "index"},
		{name: "unlistable common folder of a split Git directory named by the .git file", gitdir: true, shared: "absolute", inCommon: true},
		{name: "unsearchable common folder of a split .git folder", folder: true, shared: "absolute", inCommon: true, mode: 0o600},
		{name: "common objects of a split Git directory named by the .git file cannot be searched", gitdir: true, shared: "relative", inCommon: true, locked: "objects"},
		{name: "common refs of a split .git folder cannot be searched", folder: true, shared: "relative", inCommon: true, locked: "refs"},
		{name: "common config of a split Git directory named by the .git file cannot be read", gitdir: true, shared: "relative", inCommon: true, locked: "config"},
		{name: "common packed-refs of a split Git directory named by the .git file cannot be read", gitdir: true, shared: "relative", inCommon: true, locked: "packed-refs"},
		{name: "common packed-refs holding HEAD of a split Git directory named by the .git file cannot be read", gitdir: true, shared: "relative", inCommon: true, locked: "packed-refs", head: "packed"},
		{name: "common packed-refs holding HEAD through a symbolic ref of a split .git folder cannot be read", folder: true, shared: "absolute", inCommon: true, locked: "packed-refs", head: "symref"},
		{name: "common packed-refs of a split Git directory named by the .git file cannot be read with HEAD detached", gitdir: true, shared: "relative", inCommon: true, locked: "packed-refs", head: "detached"},
		{name: "common objects of a split Git directory named by a large commondir ended by a NUL cannot be searched", gitdir: true, shared: "nul", inCommon: true, locked: "objects"},
		{name: "commondir through a folder that cannot be searched and then ..", gitdir: true, shared: "dotdot", readable: true},
		{name: "commondir through a link to a folder that cannot be searched and then ..", folder: true, shared: "linkdotdot", readable: true},
		{name: ".git folder whose config.worktree cannot be read", folder: true, locked: "config.worktree", worktreeConfig: "valueless"},
		{name: "Git directory named by the .git file whose config.worktree cannot be read", gitdir: true, locked: "config.worktree", worktreeConfig: "true"},
		{name: "split Git directory named by the .git file whose config.worktree cannot be read", gitdir: true, shared: "relative", locked: "config.worktree", worktreeConfig: "true"},
		{name: "split .git folder whose config.worktree cannot be read", folder: true, shared: "absolute", locked: "config.worktree", worktreeConfig: "valueless"},
		{name: "config.worktree that cannot be read with extensions.worktreeConfig false", gitdir: true, locked: "config.worktree", worktreeConfig: "false", readable: true},
		{name: "config.worktree that cannot be read without extensions.worktreeConfig", gitdir: true, shared: "relative", locked: "config.worktree", worktreeConfig: "unset", readable: true},
		{name: "config.worktree that cannot be read with extensions.worktreeConfig only in an included file", folder: true, locked: "config.worktree", worktreeConfig: "include", readable: true},
		{name: "no config.worktree with extensions.worktreeConfig", gitdir: true, shared: "relative", worktreeConfig: "true", readable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			sub := addSubmodule(r, newSnapRepo(t))
			snapMustDo(os.WriteFile(filepath.Join(sub, "file"), []byte("uncommitted\n"), 0o644))
			gitFile := filepath.Join(sub, ".git")
			locked := gitFile
			gitDir := filepath.Join(r.checkout, ".git", "modules", "sub")
			switch {
			case tc.gitdir:
				switch {
				case tc.hop:
					// Read without the link, the path names .git/sub, which
					// does not exist.
					outside := t.TempDir()
					snapMustDo(os.Mkdir(filepath.Join(outside, "hop"), 0o755))
					snapMustDo(os.Symlink(filepath.Join(outside, "hop"), filepath.Join(r.checkout, ".git", "hop")))
					moved := filepath.Join(outside, "sub")
					snapMustDo(os.Rename(gitDir, moved))
					snapGit(r.checkout, "config", "--file", filepath.Join(moved, "config"), "--unset", "core.worktree")
					snapMustDo(os.WriteFile(gitFile, []byte("gitdir: ../.git/hop/../sub\n"), 0o644))
					gitDir = moved
				case tc.link:
					// Git reads the relative gitdir from the folder holding
					// the link, not from the folder holding the file.
					copied := filepath.Join(t.TempDir(), "gitfile")
					snapMustDo(os.WriteFile(copied, snapMust(os.ReadFile(gitFile)), 0o644))
					snapMustDo(os.Remove(gitFile))
					snapMustDo(os.Symlink(copied, gitFile))
				case tc.locked == ".":
					snapMustDo(os.WriteFile(gitFile, []byte("gitdir: "+gitDir+"\r\n"), 0o644))
				}
				locked = filepath.Join(gitDir, tc.locked)
			case tc.link:
				outside := t.TempDir()
				folder := outside
				if tc.linkBelow {
					folder = filepath.Join(outside, "locked")
					snapMustDo(os.Mkdir(folder, 0o755))
				}
				copied := filepath.Join(folder, "gitfile")
				target := copied
				if tc.linkInside {
					copied = filepath.Join(sub, "gitfile")
					target = "gitfile"
				}
				// The copy keeps the relative gitdir, which Git reads from
				// the folder holding the link.
				snapMustDo(os.WriteFile(copied, snapMust(os.ReadFile(gitFile)), 0o644))
				snapMustDo(os.Remove(gitFile))
				snapMustDo(os.Symlink(target, gitFile))
				locked = copied
				if tc.linkBelow {
					locked = folder
				}
			case tc.folder:
				snapMustDo(os.Remove(gitFile))
				snapMustDo(os.Rename(gitDir, gitFile))
				snapGit(r.checkout, "config", "--file", filepath.Join(gitFile, "config"), "--unset", "core.worktree")
				gitDir = gitFile
				locked = filepath.Join(gitFile, tc.locked)
			case tc.dangling:
				snapMustDo(os.Remove(gitFile))
				snapMustDo(os.Symlink("missing", gitFile))
				locked = ""
			}
			if tc.shared != "" {
				common := filepath.Join(r.checkout, ".git", "modules", "common")
				snapMustDo(os.Rename(gitDir, common))
				if !tc.folder {
					snapGit(r.checkout, "config", "--file", filepath.Join(common, "config"), "--unset", "core.worktree")
				}
				snapMustDo(os.Mkdir(gitDir, 0o755))
				for _, name := range []string{"HEAD", "index"} {
					snapMustDo(os.Rename(filepath.Join(common, name), filepath.Join(gitDir, name)))
				}
				locked = filepath.Join(gitDir, tc.locked)
				if tc.inCommon {
					locked = filepath.Join(common, tc.locked)
				}
				name := snapMust(filepath.Rel(gitDir, common)) + "\n"
				outside := t.TempDir()
				switch tc.shared {
				case "absolute":
					name = common + "\r\n"
				case "link":
					hidden := filepath.Join(outside, "hidden")
					snapMustDo(os.Mkdir(hidden, 0o755))
					snapMustDo(os.WriteFile(filepath.Join(hidden, "commondir"), []byte(name), 0o644))
					snapMustDo(os.Symlink(filepath.Join(hidden, "commondir"), filepath.Join(gitDir, "commondir")))
					locked = hidden
				case "below":
					locked = filepath.Join(outside, "locked")
					snapMustDo(os.Mkdir(locked, 0o755))
					moved := filepath.Join(locked, "common")
					snapMustDo(os.Rename(common, moved))
					name = snapMust(filepath.Rel(gitDir, moved)) + "\n"
				case "dotdot":
					locked = filepath.Join(gitDir, "hidden")
					snapMustDo(os.Mkdir(locked, 0o755))
					name = "hidden/../" + name
				case "linkdotdot":
					locked = filepath.Join(outside, "inner")
					snapMustDo(os.Mkdir(locked, 0o755))
					moved := filepath.Join(outside, "common")
					snapMustDo(os.Rename(common, moved))
					snapMustDo(os.Symlink("inner", filepath.Join(outside, "link")))
					name = filepath.Join(outside, "link") + "/../common\n"
				}
				if tc.shared == "nul" {
					name = strings.TrimSuffix(name, "\n") + "\x00"
				}
				if tc.shared != "link" {
					snapMustDo(os.WriteFile(filepath.Join(gitDir, "commondir"), []byte(name), 0o644))
				}
				if tc.shared == "nul" {
					snapMustDo(os.Truncate(filepath.Join(gitDir, "commondir"), 2*gitFileMaxBytes))
				}
			}
			if tc.worktreeConfig != "" {
				config := filepath.Join(gitDir, "config")
				if tc.shared != "" {
					config = filepath.Join(r.checkout, ".git", "modules", "common", "config")
				}
				appendConfig := func(text string) {
					file := snapMust(os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0))
					_, err := file.WriteString(text)
					snapMustDo(errors.Join(err, file.Close()))
				}
				switch tc.worktreeConfig {
				case "true":
					snapGit(r.checkout, "config", "--file", config, "core.repositoryformatversion", "1")
					snapGit(r.checkout, "config", "--file", config, "extensions.worktreeConfig", "true")
				case "valueless":
					snapGit(r.checkout, "config", "--file", config, "core.repositoryformatversion", "0")
					appendConfig("[extensions]\n\tworktreeConfig\n")
				case "false":
					snapGit(r.checkout, "config", "--file", config, "extensions.worktreeConfig", "false")
				case "include":
					included := filepath.Join(filepath.Dir(config), "included")
					snapMustDo(os.WriteFile(included, []byte("[extensions]\n\tworktreeConfig = true\n"), 0o644))
					snapGit(r.checkout, "config", "--file", config, "include.path", included)
				}
				if tc.locked == "config.worktree" {
					snapMustDo(os.WriteFile(locked, nil, 0o644))
				} else {
					locked = ""
				}
			}
			if tc.head != "" {
				branch := snapGit(sub, "symbolic-ref", "HEAD")
				snapGit(sub, "pack-refs", "--all")
				switch tc.head {
				case "symref":
					snapGit(sub, "symbolic-ref", "refs/heads/alias", branch)
					snapGit(sub, "symbolic-ref", "HEAD", "refs/heads/alias")
				case "link":
					snapMustDo(os.Remove(filepath.Join(gitDir, "HEAD")))
					snapMustDo(os.Symlink(branch, filepath.Join(gitDir, "HEAD")))
				case "detached":
					snapGit(sub, "checkout", "--detach")
				}
			}
			restore := func() {}
			if locked != "" {
				mode := snapMust(os.Stat(locked)).Mode().Perm()
				restore = func() { snapMustDo(os.Chmod(locked, mode)) }
				t.Cleanup(restore)
				snapMustDo(os.Chmod(locked, tc.mode))
			}
			readable := tc.dangling || tc.readable
			unreadable := func(what string, err error) {
				t.Helper()
				problem, ok := errors.AsType[*unreadableCheckoutError](err)
				switch {
				case readable && ok:
					t.Errorf("%s: error %v, want none unreadable", what, err)
				case !readable && (!ok || !slices.Equal(problem.Folders, []string{"sub"})):
					t.Errorf("%s: error %v, want sub named unreadable", what, err)
				}
			}
			_, err := InspectSubmodules(fileGit{}, r.checkout)
			unreadable("submodule inspection", err)
			unreadable("dirty submodule check", rejectDirtySubmodules(fileGit{}, r.checkout))
			_, err = inspectSnapshotSubmodules(fileGit{}, r.checkout, CheckoutKey{}, nil, true)
			unreadable("snapshot submodule inspection", err)
			unreadableBlockers := func() []string {
				t.Helper()
				inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
				if err != nil {
					t.Errorf("inventory: %v", err)
				}
				var blockers []string
				for _, blocker := range inv.Blockers {
					if blocker.Kind.refusedKind() == "unreadable_checkout" {
						for _, path := range blocker.Paths {
							blockers = append(blockers, path.Value)
						}
					}
				}
				return blockers
			}
			want := []string{"sub"}
			if readable {
				want = nil
			}
			if got := unreadableBlockers(); !slices.Equal(got, want) {
				t.Errorf("inventory unreadable blockers %q, want %q", got, want)
			}
			_, err = CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
			unreadable("live capture", err)
			// Export leaves submodules to the dirty submodule check before
			// it, but Git cannot scan the checkout past an unreadable .git
			// file.
			_, err = CollectGitSnapshot(fileGit{}, r.checkout, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeNoBundle{}})
			if err != nil {
				unreadable("export", err)
			}
			// Git cannot compare the index with the disk past a .git file it
			// cannot open. It compares past a readable .git file without
			// reading the Git directory it names, and stops where it reads
			// HEAD from a packed-refs it cannot read. A scan Git stops at sub
			// alone names it; a scan that fails otherwise keeps Git's
			// failure (#3252).
			stopsScans := tc.stops || tc.head != "" && tc.head != "detached" || !tc.folder && !tc.gitdir && !tc.dangling && !tc.linkBelow
			_, err = gitScanTracked(fileGit{}, r.checkout, &GitCommand{Arguments: []string{"diff-files", "--raw", "-z", "--ignore-submodules=all"}}, "scan")
			_, refused := errors.AsType[*unreadableCheckoutError](err)
			switch {
			case stopsScans && !refused:
				t.Errorf("tracked scan: error %v, want sub refused", err)
			case !stopsScans && err != nil:
				t.Errorf("tracked scan: %v", err)
			}
			_, err = gitScanTracked(fileGit{}, r.checkout, &GitCommand{Arguments: []string{"diff-files", "--no-such-option"}}, "probe")
			if _, refused := errors.AsType[*unreadableCheckoutError](err); refused || err == nil {
				t.Errorf("tracked scan with an option Git refuses: error %v, want Git's failure", err)
			}
			if !readable {
				// The retained-files preview of a checkout that stays in
				// place names the submodule it could not read, and still
				// lists the checkout's own untracked files.
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "parent-note.txt"), []byte("kept\n"), 0o644))
				snapGit(r.checkout, "remote", "rename", "origin", "kept")
				inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: CheckoutOwnershipRaw(nil)}}
				inventories, err := SessionInventory(fileGit{}, inputs)
				if err != nil {
					t.Fatalf("retained preview: %v", err)
				}
				kept := inventories["root"]
				named := slices.DeleteFunc(slices.Clone(kept.Notices), func(notice string) bool {
					return !strings.Contains(notice, "sub/.git: ") || !strings.Contains(notice, "permission denied")
				})
				if !kept.InPlaceOnly || len(named) != 1 {
					t.Errorf("retained preview notices %q, want sub named once", kept.Notices)
				}
				if !slices.ContainsFunc(kept.Untracked, func(path UntrackedPath) bool { return path.Path == "parent-note.txt" }) {
					t.Errorf("retained preview untracked %v, want parent-note.txt", kept.Untracked)
				}
				snapGit(r.checkout, "remote", "rename", "kept", "origin")
				restore()
				if got := unreadableBlockers(); len(got) != 0 {
					t.Errorf("once readable: unreadable blockers %q", got)
				}
			}
		})
	}
}

// gitRealpath resolves a commondir name as Git does (#3057): it follows a
// link before the ".." after it, and removes ".." as text, without
// searching the folder it leaves, where the system would refuse.
func TestGitRealpathFollowsEachLinkBeforeRemovingDotDot(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	root := snapMust(filepath.EvalSymlinks(t.TempDir()))
	for _, folder := range []string{"a/b/c", "hidden", "target/inner", "d"} {
		snapMustDo(os.MkdirAll(filepath.Join(root, folder), 0o755))
	}
	for link, target := range map[string]string{
		"relative":       "a/b/c",
		"absolute":       filepath.Join(root, "a/b/c"),
		"chain":          "relative",
		"a/up":           "../target/inner",
		"toHidden":       "hidden",
		"loop":           "loop2",
		"loop2":          "loop",
		"hidden/insider": "../d",
	} {
		snapMustDo(os.Symlink(target, filepath.Join(root, link)))
	}
	hidden := filepath.Join(root, "hidden")
	snapMustDo(os.Chmod(hidden, 0))
	t.Cleanup(func() { snapMustDo(os.Chmod(hidden, 0o755)) })
	for _, tc := range []struct {
		path, want string
		// fails is the error the lookup wraps, when it fails.
		fails error
	}{
		{path: "relative/../c", want: "a/b/c"},
		{path: "absolute/../../b", want: "a/b"},
		{path: "chain/../c", want: "a/b/c"},
		{path: "a/up/../inner/./", want: "target/inner"},
		{path: "hidden/../d", want: "d"},
		{path: "toHidden/../d", want: "d"},
		{path: "hidden/insider", fails: fs.ErrPermission},
		{path: "missing/../d", fails: fs.ErrNotExist},
		{path: "loop/../d"},
	} {
		got, err := gitRealpath(root + "/" + tc.path)
		switch {
		case tc.want == "" && tc.fails == nil && (err == nil || errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist)):
			t.Errorf("%s: got %q, %v, want a failure of its own", tc.path, got, err)
		case tc.fails != nil && !errors.Is(err, tc.fails):
			t.Errorf("%s: got %q, %v, want %v", tc.path, got, err, tc.fails)
		case tc.want != "" && (err != nil || got != filepath.Join(root, tc.want)):
			t.Errorf("%s: got %q, %v, want %q", tc.path, got, err, filepath.Join(root, tc.want))
		}
	}
	t.Chdir(root)
	if got, err := gitRealpath("chain/../c"); err != nil || got != filepath.Join(root, "a/b/c") {
		t.Errorf("relative path: got %q, %v", got, err)
	}
}

// While one submodule's Git directory cannot be read, the structure audit
// still reports the Git state of a submodule beside it that can be read.
func TestAnUnreadableSubmoduleLeavesItsSiblingsGitStateReported(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	r := newSnapRepo(t)
	addSubmodule(r, newSnapRepo(t))
	snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, "lib")
	snapGit(r.checkout, "commit", "-m", "lib")
	modules := filepath.Join(r.checkout, ".git", "modules")
	head := snapGit(filepath.Join(r.checkout, "lib"), "rev-parse", "HEAD")
	snapMustDo(os.WriteFile(filepath.Join(modules, "lib", "shallow"), []byte(head+"\n"), 0o644))
	locked := filepath.Join(modules, "sub")
	t.Cleanup(func() { snapMustDo(os.Chmod(locked, 0o755)) })
	snapMustDo(os.Chmod(locked, 0))
	root := snapMust(filepath.EvalSymlinks(r.checkout)) + string(filepath.Separator)
	var got []string
	for _, blocker := range snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())).Blockers {
		for _, path := range blocker.Paths {
			got = append(got, blocker.Kind.refusedKind()+" "+strings.TrimPrefix(path.Value, root))
		}
	}
	if want := []string{"unreadable_checkout sub", "unrepresented_git_state .git/modules/lib/shallow"}; !slices.Equal(got, want) {
		t.Errorf("blockers %q, want %q", got, want)
	}
}

// A submodule whose .git Git cannot read is named unreadable however deep it
// sits below the checkout whose status Git runs, not only as one of its
// gitlinks: that status runs another in every submodule below (#3009).
func TestADeeplyNestedSubmoduleWhoseGitCannotBeReadIsUnreadable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	// nest builds root/sub/inner/deep. When unregistered, sub records inner
	// with no .gitmodules entry, so only Git's status in sub looks into it.
	nest := func(t *testing.T, unregistered bool) (*snapRepo, string) {
		deep := newSnapRepo(t)
		inner := newSnapRepo(t)
		snapGit(inner.checkout, "submodule", "add", deep.origin, "deep")
		snapGit(inner.checkout, "commit", "-m", "deep")
		snapGit(inner.checkout, "push", "origin", "main")
		sub := newSnapRepo(t)
		if unregistered {
			snapGit(sub.checkout, "clone", inner.origin, "inner")
			snapGit(sub.checkout, "add", "inner")
		} else {
			snapGit(sub.checkout, "submodule", "add", inner.origin, "inner")
		}
		snapGit(sub.checkout, "commit", "-m", "inner")
		snapGit(sub.checkout, "push", "origin", "main")
		r := newSnapRepo(t)
		addSubmodule(r, sub)
		if unregistered {
			snapGit(r.checkout, "submodule", "update", "--init")
			snapGit(filepath.Join(r.checkout, "sub"), "clone", inner.origin, "inner")
			snapGit(filepath.Join(r.checkout, "sub", "inner"), "submodule", "update", "--init")
		} else {
			snapGit(r.checkout, "submodule", "update", "--init", "--recursive")
		}
		return r, filepath.Join(r.checkout, "sub", "inner", "deep")
	}
	for _, tc := range []struct {
		name string
		// link replaces deep/.git with a link to an unreadable copy; folder
		// replaces it with an unlistable Git directory, inner's when middle
		// is set. gitdir keeps the .git file and locks the Git directory it
		// names, or the folder holding that directory when holding is set.
		link, folder, gitdir, holding, middle, unregistered bool
	}{
		{name: "unreadable .git file"},
		{name: ".git linked to an unreadable file", link: true},
		{name: "unlistable .git folder", folder: true},
		{name: "unlistable .git folder one level down", folder: true, middle: true},
		{name: "unlistable Git directory named by the .git file", gitdir: true},
		{name: "unlistable Git directory named by the .git file one level down", gitdir: true, middle: true},
		{name: "Git directory named by the .git file below a folder that cannot be searched", gitdir: true, holding: true},
		{name: "below a gitlink with no .gitmodules entry", unregistered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := nest(t, tc.unregistered)
			// Work in every submodule that the checks could stop at.
			for _, module := range []string{"sub", "sub/inner", "sub/inner/deep"} {
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, module, "file"), []byte("uncommitted\n"), 0o644))
			}
			holder, module, modules := "sub/inner", "deep", filepath.Join(".git", "modules", "sub", "modules", "inner", "modules", "deep")
			if tc.middle {
				holder, module, modules = "sub", "inner", filepath.Join(".git", "modules", "sub", "modules", "inner")
			}
			gitFile := filepath.Join(r.checkout, holder, module, ".git")
			locked := gitFile
			switch {
			case tc.link:
				locked = filepath.Join(t.TempDir(), "gitfile")
				snapMustDo(os.WriteFile(locked, snapMust(os.ReadFile(gitFile)), 0o644))
				snapMustDo(os.Remove(gitFile))
				snapMustDo(os.Symlink(locked, gitFile))
			case tc.folder:
				snapMustDo(os.Remove(gitFile))
				snapMustDo(os.Rename(filepath.Join(r.checkout, modules), gitFile))
				snapGit(r.checkout, "config", "--file", filepath.Join(gitFile, "config"), "--unset", "core.worktree")
			case tc.gitdir:
				locked = filepath.Join(r.checkout, modules)
				if tc.holding {
					locked = filepath.Dir(locked)
				}
			}
			mode := snapMust(os.Stat(locked)).Mode().Perm()
			t.Cleanup(func() { snapMustDo(os.Chmod(locked, mode)) })
			snapMustDo(os.Chmod(locked, 0))
			unreadable := func(what string, err error) {
				t.Helper()
				problem, ok := errors.AsType[*unreadableCheckoutError](err)
				if !ok || !checkpointPathEqual(problem.Checkout, filepath.Join(r.checkout, holder)) || !slices.Equal(problem.Folders, []string{module}) {
					t.Errorf("%s: error %v, want %s/%s named unreadable", what, err, holder, module)
				}
			}
			_, err := InspectSubmodules(fileGit{}, r.checkout)
			unreadable("submodule inspection", err)
			unreadable("dirty submodule check", rejectDirtySubmodules(fileGit{}, r.checkout))
			_, err = inspectSnapshotSubmodules(fileGit{}, r.checkout, CheckoutKey{}, nil, true)
			unreadable("snapshot submodule inspection", err)
			inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			if err != nil {
				t.Fatalf("inventory: %v", err)
			}
			// Each path is named from the checkout that holds it.
			var blockers []string
			for _, blocker := range inv.Blockers {
				if blocker.Kind.refusedKind() == "unreadable_checkout" {
					for _, path := range blocker.Paths {
						blockers = append(blockers, gitJoin(path.Checkout.CheckoutPath, path.Value))
					}
				}
			}
			if want := []string{holder + "/" + module}; !slices.Equal(blockers, want) {
				t.Errorf("inventory unreadable blockers %q, want %q", blockers, want)
			}
			// Live capture does not look inside a gitlink with no
			// .gitmodules entry.
			if !tc.unregistered {
				_, err = CaptureLiveWorkspaceSnapshotWithCutoff(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil, nil, false, true)
				unreadable("live capture", err)
			}
		})
	}
	// Once readable, work two levels down still makes each submodule above
	// it dirty.
	t.Run("readable", func(t *testing.T) {
		r, deep := nest(t, false)
		snapMustDo(os.WriteFile(filepath.Join(deep, "file"), []byte("uncommitted\n"), 0o644))
		want := []string{"sub", "sub/inner", "sub/inner/deep"}
		if inspection := snapMust(InspectSubmodules(fileGit{}, r.checkout)); !slices.Equal(inspection.Dirty, want) {
			t.Errorf("dirty submodules %q, want %q", inspection.Dirty, want)
		}
		var dirty []string
		for _, path := range snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())).DirtySubmodules {
			dirty = append(dirty, path.Value)
		}
		if !slices.Equal(dirty, want) {
			t.Errorf("inventory dirty submodules %q, want %q", dirty, want)
		}
	})
}

// The inventory names every folder below the checkout that Git cannot read,
// in the checkout and in each of its submodules at any depth, in one
// blocker, so fixing one does not uncover the next (#3110).
func TestTheInventoryNamesEveryUnreadableFolderBelowTheCheckout(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		unreadableSubmodules
		// packed are submodules whose HEAD is on a branch in a packed-refs
		// Git cannot read, which also stops the checkout's own scan (#3107).
		packed []string
	}{
		{name: "sibling submodules", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub-a", "sub-b"}, locked: []string{"sub-a/secret", "sub-b/secret"}}},
		{name: "nested and sibling submodules", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, nested: []string{"a"}, locked: []string{"a/nested/secret", "b/secret"}}},
		{name: "checkout and submodules", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub-a", "sub-b"}, locked: []string{"secret", "sub-a/secret", "sub-b/secret"}}},
		{name: "submodule git file and sibling submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, locked: []string{"b/secret"}, gitFiles: []string{"a"}}},
		{name: "sibling submodules whose HEAD is in a packed-refs Git cannot read", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub-a", "sub-b"}}, packed: []string{"sub-a", "sub-b"}},
		{name: "submodule whose HEAD is in a packed-refs Git cannot read and sibling submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, locked: []string{"b/secret"}}, packed: []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, want := tc.build(t)
			for _, path := range tc.packed {
				snapGit(filepath.Join(r.checkout, path), "pack-refs", "--all")
				packedRefs := filepath.Join(r.checkout, ".git", "modules", path, "packed-refs")
				t.Cleanup(func() { snapMustDo(os.Chmod(packedRefs, 0o644)) })
				snapMustDo(os.Chmod(packedRefs, 0))
				want = append(want, path)
				slices.Sort(want)
			}
			inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			if err != nil {
				t.Fatalf("inventory: %v", err)
			}
			var blockers [][]string
			for _, blocker := range inv.Blockers {
				problem, ok := blocker.Kind.(SnapshotRefusedUnreadableCheckout)
				if !ok {
					continue
				}
				var named []string
				for _, path := range blocker.Paths {
					named = append(named, gitJoin(path.Checkout.CheckoutPath, path.Value))
				}
				blockers = append(blockers, named)
				// Git names each file from the checkout it scans, so each
				// line names the submodule it came from.
				lines := strings.Split(problem.Problems, "\n")
				if len(slices.Compact(slices.Sorted(slices.Values(lines)))) != len(lines) {
					t.Errorf("inventory problems %q repeat a line", problem.Problems)
				}
			}
			if len(blockers) != 1 || !slices.Equal(blockers[0], want) {
				t.Errorf("inventory unreadable blockers %q, want one naming %q", blockers, want)
			}
		})
	}
}

// The submodule checks name every folder below the checkout that Git cannot
// read, in each submodule at any depth, in one refusal, as the inventory
// does (#3150).
func TestTheSubmoduleChecksNameEveryUnreadableFolderBelowTheCheckout(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		unreadableSubmodules
	}{
		{name: "submodule folders that cannot be searched", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub-a", "sub-b"}, locked: []string{"sub-a", "sub-b"}}},
		{name: "folders in sibling submodules", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub-a", "sub-b"}, locked: []string{"sub-a/secret", "sub-b/secret"}}},
		{name: "folders in nested and sibling submodules", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, nested: []string{"a"}, locked: []string{"a/nested/secret", "b/secret"}}},
		{name: "git files at two depths", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, nested: []string{"b"}, gitFiles: []string{"a", "b/nested"}}},
		{name: "git files below sibling submodules", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, nested: []string{"a", "b"}, gitFiles: []string{"a/nested", "b/nested"}}},
		// Git cannot compare the trees that hold these folders (#3181).
		{name: "folder beside a nested git file", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, gitFiles: []string{"a/nested"}, locked: []string{"a/secret"}}},
		{name: "git file and folder in a sibling submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, gitFiles: []string{"a"}, locked: []string{"b/secret"}}},
		{name: "folders in a submodule and its nested submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, locked: []string{"a/secret", "a/nested/secret"}}},
		{name: "distinct folders at two depths", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, locked: []string{"a/secret", "a/nested/other"}}},
		{name: "untracked folder in nested submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, locked: []string{"a/secret"}, untracked: []string{"a/nested/other"}}},
		{name: "folders in checkout and submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, locked: []string{"secret", "a/other"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, want := tc.build(t)
			root := snapMust(filepath.EvalSymlinks(r.checkout))
			owners := make(map[string][]string)
			rootFolder := false
			for _, folder := range tc.locked {
				if tc.isModule(folder) {
					continue
				}
				base := filepath.Base(folder)
				owner := filepath.Dir(folder)
				rootFolder = rootFolder || owner == "."
				owners[base] = append(owners[base], owner)
			}
			for _, folder := range tc.untracked {
				owners[filepath.Base(folder)] = nil
				dirty, err := statusDirty(fileGit{}, filepath.Join(r.checkout, filepath.Dir(folder)), submoduleStatus, true, "inspect untracked folder")
				t.Logf("untracked %s: dirty = %t, err = %v", folder, dirty, err)
				if !dirty || err != nil {
					t.Errorf("untracked %s: want dirty without refusal", folder)
				}
			}
			named := func(what string, err error) {
				t.Helper()
				problem, ok := errors.AsType[*unreadableCheckoutError](err)
				if !ok {
					t.Errorf("%s: error %v, want %q named unreadable", what, err, want)
					return
				}
				if problem, err = problem.from(root); err != nil {
					t.Errorf("%s: %v", what, err)
					return
				}
				t.Logf("%s: %q\n%s", what, problem.Folders, problem.Problems)
				if !slices.Equal(problem.Folders, want) {
					t.Errorf("%s: unreadable %q, want %q", what, problem.Folders, want)
				}
				lines := problemLines(problem.Problems)
				if len(slices.Compact(slices.Sorted(slices.Values(lines)))) != len(lines) {
					t.Errorf("%s: problems %q repeat a line", what, problem.Problems)
				}
				for _, line := range lines {
					owner, rest, _ := strings.Cut(line, ": ")
					if strings.HasPrefix(rest, "nested: ") {
						owner += "/nested"
					}
					if !tc.isModule(owner) {
						owner = "."
					}
					for base, allowed := range owners {
						if strings.Contains(line, base+"/") && !slices.Contains(allowed, owner) {
							t.Errorf("%s: wrong checkout for %s in %q", what, base, line)
						}
					}
				}
			}
			_, err := statusDirty(fileGit{}, r.checkout, submoduleStatus, true, "inspect submodules")
			named("status", err)
			if rootFolder {
				arguments := []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}
				_, err = statusDirty(fileGit{}, r.checkout, arguments, false, "inspect tracked state")
				named("tracked status", err)
				return
			}
			_, err = InspectSubmodules(fileGit{}, r.checkout)
			named("submodule inspection", err)
			named("dirty submodule check", rejectDirtySubmodules(fileGit{}, r.checkout))
		})
	}
}

// Where Git cannot compare a submodule, the paths it would not look up,
// those marked skip-worktree or assume-unchanged, are not looked up in its
// place, so a folder that hides only those is not refused (#3181).
func TestTheSubmoduleChecksSkipHiddenPathsWhereGitCannotCompare(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, flag := range []string{"--skip-worktree", "--assume-unchanged"} {
		t.Run(flag, func(t *testing.T) {
			r, _ := unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, gitFiles: []string{"a/nested"}, locked: []string{"a/secret"}}.build(t)
			secret := filepath.Join(r.checkout, "a", "secret")
			snapMustDo(os.Chmod(secret, 0o755))
			snapGit(filepath.Join(r.checkout, "a"), "update-index", flag, "secret/file")
			snapMustDo(os.Chmod(secret, 0))
			want := []string{"a/nested"}
			root := snapMust(filepath.EvalSymlinks(r.checkout))
			named := func(what string, err error) {
				t.Helper()
				problem, ok := errors.AsType[*unreadableCheckoutError](err)
				if !ok {
					t.Errorf("%s: error %v, want %q named unreadable", what, err, want)
					return
				}
				if problem, err = problem.from(root); err != nil || !slices.Equal(problem.Folders, want) {
					t.Errorf("%s: unreadable %v (%v), want %q", what, problem, err, want)
				}
			}
			_, err := InspectSubmodules(fileGit{}, r.checkout)
			named("submodule inspection", err)
			_, err = statusDirty(fileGit{}, r.checkout, submoduleStatus, true, "inspect submodules")
			named("status", err)
		})
	}
}

// A change in one submodule does not hide a folder Git cannot read in
// another, whether the checkout's own status lists the change or only the
// check of each submodule finds it (#3150), nor in a submodule below it
// (#3181). The status and the inventory report both at once.
func TestStatusNamesAnUnreadableFolderBesideAChangedSubmodule(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		unreadableSubmodules
		// changed is the submodule whose tracked file changes.
		changed string
		// hidden is whether the submodule's own configuration hides the
		// change, an untracked file, from the status Git runs in it, and
		// so from the inventory's status of it.
		hidden bool
	}{
		{name: "change the status lists", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub-a", "sub-b"}, locked: []string{"sub-b/secret"}}, changed: "sub-a"},
		{name: "change hidden from the status", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub-a", "sub-b"}, locked: []string{"sub-b/secret"}}, changed: "sub-a", hidden: true},
		{name: "change above a folder in a nested submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, locked: []string{"a/nested/secret"}}, changed: "a"},
		{name: "change beside a folder in the same submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, locked: []string{"a/secret"}}, changed: "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, want := tc.build(t)
			sub := filepath.Join(r.checkout, tc.changed)
			if tc.hidden {
				snapMustDo(os.WriteFile(filepath.Join(sub, "new"), []byte("untracked\n"), 0o644))
				snapGit(sub, "config", "status.showUntrackedFiles", "no")
			} else {
				snapMustDo(os.WriteFile(filepath.Join(sub, "file"), []byte("changed\n"), 0o644))
			}
			arguments := []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}
			dirty, err := statusDirty(fileGit{}, r.checkout, arguments, false, "inspect tracked state")
			problem, ok := errors.AsType[*unreadableCheckoutError](err)
			if !ok {
				t.Fatalf("dirty = %t, error = %v, want %q named unreadable", dirty, err, want)
			}
			if problem, err = problem.from(snapMust(filepath.EvalSymlinks(r.checkout))); err != nil || !slices.Equal(problem.Folders, want) {
				t.Errorf("unreadable %v (%v), want %q", problem, err, want)
			}
			if !dirty {
				t.Errorf("status found no change beside %q", want)
			}
			if tc.hidden {
				return
			}
			inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			if err != nil {
				t.Fatalf("inventory: %v", err)
			}
			var dirtyModules, unreadable []string
			for _, blocker := range inv.Blockers {
				for _, path := range blocker.Paths {
					switch blocker.Kind.refusedKind() {
					case "dirty_submodule":
						dirtyModules = append(dirtyModules, gitJoin(path.Checkout.CheckoutPath, path.Value))
					case "unreadable_checkout":
						unreadable = append(unreadable, gitJoin(path.Checkout.CheckoutPath, path.Value))
					}
				}
			}
			if !slices.Equal(dirtyModules, []string{tc.changed}) || !slices.Equal(unreadable, want) {
				t.Errorf("inventory dirty submodules %q and unreadable folders %q, want %q and %q", dirtyModules, unreadable, []string{tc.changed}, want)
			}
		})
	}
}

// unreadableSubmodules is a checkout whose submodules hold folders and .git
// files Git cannot read.
type unreadableSubmodules struct {
	// modules are the checkout's submodules; nested are those among them
	// that hold a submodule "nested".
	modules, nested []string
	// locked names submodules or tracked folders that Git cannot search.
	// untracked folders are also inaccessible but should not be refused.
	locked, untracked []string
	// gitFiles are submodules whose .git file Git cannot open.
	gitFiles []string
}

func (u unreadableSubmodules) isModule(folder string) bool {
	parent, nested := strings.CutSuffix(folder, "/nested")
	return slices.Contains(u.modules, folder) || nested && slices.Contains(u.nested, parent)
}

// build returns the checkout and the sorted folders the scans should refuse.
func (u unreadableSubmodules) build(t *testing.T) (*snapRepo, []string) {
	t.Helper()
	repository := func(path string) *snapRepo {
		repo := newSnapRepo(t)
		for _, folder := range u.locked {
			name := filepath.Base(folder)
			if u.isModule(folder) || folder != gitJoin(path, name) {
				continue
			}
			snapMustDo(os.Mkdir(filepath.Join(repo.checkout, name), 0o755))
			snapMustDo(os.WriteFile(filepath.Join(repo.checkout, name, "file"), []byte("tracked\n"), 0o644))
			snapGit(repo.checkout, "add", name)
			snapGit(repo.checkout, "commit", "-m", name)
			snapGit(repo.checkout, "push", "origin", "main")
		}
		return repo
	}
	r := repository("")
	for _, path := range u.modules {
		module := repository(path)
		if slices.Contains(u.nested, path) {
			snapGit(module.checkout, "submodule", "add", repository(gitJoin(path, "nested")).origin, "nested")
			snapGit(module.checkout, "commit", "-m", "nested")
			snapGit(module.checkout, "push", "origin", "main")
		}
		snapGit(r.checkout, "submodule", "add", module.origin, path)
		snapGit(r.checkout, "commit", "-m", path)
	}
	snapGit(r.checkout, "submodule", "update", "--init", "--recursive")
	snapGit(r.checkout, "push", "origin", "main")
	for _, path := range u.gitFiles {
		gitFile := filepath.Join(r.checkout, path, ".git")
		t.Cleanup(func() { snapMustDo(os.Chmod(gitFile, 0o644)) })
		snapMustDo(os.Chmod(gitFile, 0))
	}
	for _, path := range u.untracked {
		folder := filepath.Join(r.checkout, path)
		snapMustDo(os.Mkdir(folder, 0o755))
		snapMustDo(os.WriteFile(filepath.Join(folder, "file"), []byte("untracked\n"), 0o644))
	}
	for _, path := range slices.Concat(u.locked, u.untracked) {
		folder := filepath.Join(r.checkout, path)
		t.Cleanup(func() { snapMustDo(os.Chmod(folder, 0o755)) })
		snapMustDo(os.Chmod(folder, 0))
	}
	return r, slices.Sorted(slices.Values(slices.Concat(u.locked, u.gitFiles)))
}

// Whether a gitlink's packed-refs that Git cannot read stops the checkout's
// scans is Git's answer, not a guess (#3107): one the submodule checks never
// name, as it is not registered, is refused only when Git stops at it, and a
// checkout whose index or diff configuration Git refuses keeps Git's failure.
func TestGitDecidesWhetherAGitlinksUnreadablePackedRefsStopsTheScans(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		// packed leaves the gitlink's HEAD on a packed branch.
		packed bool
		// sibling adds a gitlink beside it whose packed-refs Git cannot
		// read either, on a loose branch.
		sibling bool
		// broken is what of the checkout Git refuses: its "index", or
		// its "diff configuration", which only comparisons read.
		broken string
		// inherited is a global pathspec setting in the environment, which
		// Git refuses beside --literal-pathspecs.
		inherited string
	}{
		{name: "unregistered gitlink on a packed branch", packed: true},
		{name: "unregistered gitlink on a loose branch"},
		{name: "unregistered gitlinks on a packed and a loose branch", packed: true, sibling: true},
		{name: "unregistered gitlink on a loose branch with case-insensitive pathspecs inherited", inherited: "GIT_ICASE_PATHSPECS"},
		{name: "unregistered gitlink on a loose branch with glob pathspecs inherited", inherited: "GIT_GLOB_PATHSPECS"},
		{name: "checkout index Git cannot read", packed: true, broken: "index"},
		{name: "unregistered gitlink on a loose branch with diff configuration Git refuses", broken: "diff configuration"},
		{name: "unregistered gitlink on a packed branch with diff configuration Git refuses", packed: true, broken: "diff configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.inherited != "" {
				t.Setenv(tc.inherited, "1")
			}
			r := newSnapRepo(t)
			gitlinks := []string{"inner"}
			if tc.sibling {
				gitlinks = append(gitlinks, "loose")
			}
			for _, link := range gitlinks {
				snapGit(r.checkout, "clone", newSnapRepo(t).origin, link)
				snapGit(r.checkout, "add", link)
			}
			snapGit(r.checkout, "commit", "-m", "gitlinks")
			for _, link := range gitlinks {
				if tc.packed && link == "inner" {
					snapGit(filepath.Join(r.checkout, link), "pack-refs", "--all")
				}
				packedRefs := filepath.Join(r.checkout, link, ".git", "packed-refs")
				t.Cleanup(func() { snapMustDo(os.Chmod(packedRefs, 0o644)) })
				snapMustDo(os.Chmod(packedRefs, 0))
			}
			switch tc.broken {
			case "index":
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".git", "index"), []byte("not an index"), 0o644))
			case "diff configuration":
				snapGit(r.checkout, "config", "diff.renameLimit", "abc")
			}
			_, err := gitScanTracked(fileGit{}, r.checkout, &GitCommand{Arguments: []string{"diff-files", "--raw", "-z", "--ignore-submodules=all"}}, "scan")
			problem, refused := errors.AsType[*unreadableCheckoutError](err)
			switch {
			case tc.broken != "" && (refused || err == nil):
				t.Errorf("scan: error %v, want Git's failure", err)
			case tc.broken == "" && tc.packed && (!refused || !slices.Equal(problem.Folders, []string{"inner"})):
				t.Errorf("scan: error %v, want inner refused", err)
			case tc.broken == "" && !tc.packed && err != nil:
				t.Errorf("scan: %v", err)
			}
			if tc.broken != "" {
				return
			}
			inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			if err != nil {
				t.Fatalf("inventory: %v", err)
			}
			var unreadable []string
			for _, blocker := range inv.Blockers {
				if blocker.Kind.refusedKind() == "unreadable_checkout" {
					for _, path := range blocker.Paths {
						unreadable = append(unreadable, path.Value)
					}
				}
			}
			var want []string
			if tc.packed {
				want = []string{"inner"}
			}
			if !slices.Equal(unreadable, want) {
				t.Errorf("inventory unreadable blockers %q, want %q", unreadable, want)
			}
		})
	}
}

// When Git cannot scan a kept checkout past the unreadable .git files of two
// submodules, the retained-files preview names each submodule once.
func TestTheRetainedPreviewNamesEachUnreadableSubmoduleOnce(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	r := newSnapRepo(t)
	for _, path := range []string{"one", "two"} {
		snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, path)
		snapGit(r.checkout, "commit", "-m", path)
	}
	for _, path := range []string{"one", "two"} {
		gitFile := filepath.Join(r.checkout, path, ".git")
		t.Cleanup(func() { snapMustDo(os.Chmod(gitFile, 0o644)) })
		snapMustDo(os.Chmod(gitFile, 0))
	}
	snapGit(r.checkout, "remote", "remove", "origin")
	inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: CheckoutOwnershipRaw(nil)}}
	inventories, err := SessionInventory(fileGit{}, inputs)
	if err != nil {
		t.Fatalf("retained preview: %v", err)
	}
	notices := inventories["root"].Notices
	for _, path := range []string{"one", "two"} {
		named := slices.DeleteFunc(slices.Clone(notices), func(notice string) bool {
			return !strings.Contains(notice, path+"/.git: permission denied")
		})
		if len(named) != 1 {
			t.Errorf("notices %q, want %s named once", notices, path)
		}
	}
}

// Git's checks open HEAD in a .git folder, but a pipe there would block the
// check until something writes to it, so only a regular file is opened.
func TestASubmoduleGitFolderWhoseHEADIsAPipeIsCheckedPromptly(t *testing.T) {
	for _, link := range []bool{false, true} {
		t.Run(fmt.Sprintf("link=%t", link), func(t *testing.T) {
			checkout := t.TempDir()
			gitDir := filepath.Join(checkout, "sub", ".git")
			for _, folder := range []string{"objects", "refs"} {
				snapMustDo(os.MkdirAll(filepath.Join(gitDir, folder), 0o755))
			}
			head := filepath.Join(gitDir, "HEAD")
			if link {
				snapMustDo(unix.Mkfifo(filepath.Join(checkout, "pipe"), 0o644))
				snapMustDo(os.Symlink(filepath.Join(checkout, "pipe"), head))
			} else {
				snapMustDo(unix.Mkfifo(head, 0o644))
			}
			done := make(chan error, 1)
			go func() {
				checkedOut, err := submoduleCheckedOut(fileGit{}, checkout, "sub")
				if err == nil && !checkedOut {
					err = errors.New("not checked out")
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the check blocked on the pipe")
			}
		})
	}
}

// A linked worktree's .git is a file, so an independent repository that now
// stands at a registered worktree's path is not the worktree, even when Git
// cannot read its .git folder: it does not block capture as unreadable.
func TestAnUnreadableRepositoryAtAStaleWorktreePathIsNotUnreadable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, locked := range []string{"", "HEAD", "objects", "refs"} {
		t.Run("locked "+locked, func(t *testing.T) {
			r := newSnapRepo(t)
			worktree := filepath.Join(r.checkout, "wt")
			snapGit(r.checkout, "worktree", "add", "--detach", worktree)
			snapGit(r.checkout, "worktree", "add", "--detach", filepath.Join(r.checkout, "ok"))
			snapMustDo(os.RemoveAll(worktree))
			snapMustDo(os.Mkdir(worktree, 0o755))
			snapGit(worktree, "init", "-q")
			path := filepath.Join(worktree, ".git", locked)
			t.Cleanup(func() { snapMustDo(os.Chmod(path, 0o755)) })
			snapMustDo(os.Chmod(path, 0))
			if _, err := discoverLinkedWorktrees(fileGit{}, r.checkout); errors.As(err, new(*unreadableCheckoutError)) {
				t.Errorf("discovery: %v", err)
			}
			inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			if err != nil {
				t.Fatalf("inventory: %v", err)
			}
			for _, blocker := range inv.Blockers {
				if blocker.Kind.refusedKind() == "unreadable_checkout" {
					t.Errorf("inventory blocker %v", blocker)
				}
			}
			if !slices.ContainsFunc(inv.Worktrees, func(nested NestedInventory) bool { return nested.Path == "ok" }) {
				t.Errorf("worktrees %v, want ok inventoried", inv.Worktrees)
			}
		})
	}
}

// Git does not look up a gitlink marked skip-worktree or assume-unchanged,
// so its unreadable .git file neither blocks a scan or a status of the
// checkout nor hides why a scan failed. A conflicted gitlink is looked up,
// so a scan or a status that stops at its unreadable .git file refuses it.
func TestAnUnreadableGitFileBlocksOnlyTheScansGitMakesOfIt(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name    string
		mark    string
		refused bool
	}{
		{name: "compared gitlink", refused: true},
		{name: "conflicted gitlink", mark: "conflict", refused: true},
		{name: "skip-worktree gitlink", mark: "--skip-worktree"},
		{name: "assume-unchanged gitlink", mark: "--assume-unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			sub := addSubmodule(r, newSnapRepo(t))
			switch tc.mark {
			case "":
			case "conflict":
				head := snapGit(sub, "rev-parse", "HEAD")
				var stages strings.Builder
				fmt.Fprintf(&stages, "0 %s 0\tsub\n", strings.Repeat("0", len(head)))
				for stage := 1; stage <= 3; stage++ {
					fmt.Fprintf(&stages, "160000 %s %d\tsub\n", head, stage)
				}
				output := snapMust(fileGit{}.Run(r.checkout, &GitCommand{Arguments: []string{"update-index", "--index-info"}, Stdin: []byte(stages.String())}))
				if output.Status != 0 {
					t.Fatalf("conflict the gitlink: %s", output.Stderr)
				}
			default:
				snapGit(r.checkout, "update-index", tc.mark, "sub")
			}
			gitFile := filepath.Join(sub, ".git")
			t.Cleanup(func() { snapMustDo(os.Chmod(gitFile, 0o644)) })
			snapMustDo(os.Chmod(gitFile, 0))
			scan := func(arguments ...string) error {
				_, err := gitScanTracked(fileGit{}, r.checkout, &GitCommand{Arguments: arguments}, "probe")
				return err
			}
			for _, arguments := range [][]string{
				{"diff-files", "--raw", "-z", "--no-renames", "--ignore-submodules=all", "--diff-filter=DTU"},
				{"diff-files", "--no-such-option"},
			} {
				err := scan(arguments...)
				problem, refused := errors.AsType[*unreadableCheckoutError](err)
				// Git refuses the invalid option before it compares
				// anything, and its failure stands (#3252).
				invalid := arguments[1] == "--no-such-option"
				switch {
				case invalid && (refused || err == nil):
					t.Errorf("%q: error %v, want Git's failure", arguments, err)
				case invalid:
				case tc.refused && (!refused || !slices.Equal(problem.Folders, []string{"sub"})):
					t.Errorf("%q: error %v, want sub refused", arguments, err)
				case !tc.refused && err != nil:
					t.Errorf("%q: %v", arguments, err)
				}
			}
			// A status that compares submodules looks up the same gitlinks
			// (#3292).
			_, err := statusDirty(fileGit{}, r.checkout, []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}, false, "status")
			problem, refused := errors.AsType[*unreadableCheckoutError](err)
			switch {
			case tc.refused && (!refused || !slices.Equal(problem.Folders, []string{"sub"})):
				t.Errorf("status: error %v, want sub refused", err)
			case !tc.refused && err != nil:
				t.Errorf("status: %v", err)
			}
		})
	}
}

// A submodule's worktree registration that is a link is followed to find the
// worktree, which is unrepresented. What is behind the link is scanned only
// when teardown removes it too: outside the checkout it removes only the link.
func TestASubmoduleWorktreeRegistrationLinkIsScannedOnlyWhereTeardownReaches(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		mode os.FileMode
		// inside moves the registration to .git/regs/lane, which teardown
		// removes with the link, so what is behind the link is scanned.
		inside bool
	}{
		{name: "orphan module behind the link", mode: 0o755},
		{name: "modules behind the link cannot be read"},
		{name: "orphan module behind a link inside the checkout", mode: 0o755, inside: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			module := newSnapRepo(t)
			snapGit(r.checkout, "-c", "protocol.file.allow=always", "submodule", "add", module.origin, "sub")
			snapGit(r.checkout, "commit", "-m", "registered submodule")
			snapGit(r.checkout, "push", "origin", "main")
			sub := filepath.Join(r.checkout, "sub")
			snapGit(sub, "worktree", "add", "--detach", filepath.Join(sub, "lane"))
			moduleGitDir := filepath.Join(r.checkout, ".git", "modules", "sub")
			entry := filepath.Join(moduleGitDir, "worktrees", "lane")
			moved := filepath.Join(t.TempDir(), "lane")
			if tc.inside {
				moved = filepath.Join(r.checkout, ".git", "regs", "lane")
				snapMustDo(os.MkdirAll(filepath.Dir(moved), 0o755))
			}
			snapMustDo(os.Rename(entry, moved))
			snapMustDo(os.WriteFile(filepath.Join(moved, "commondir"), []byte(moduleGitDir+"\n"), 0o644))
			snapMustDo(os.Symlink(moved, entry))
			modules := filepath.Join(moved, "modules")
			snapMustDo(os.MkdirAll(filepath.Join(modules, "orphan"), 0o755))
			t.Cleanup(func() { snapMustDo(os.Chmod(modules, 0o755)) })
			snapMustDo(os.Chmod(modules, tc.mode))
			inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			if err != nil {
				t.Fatalf("inventory: %v", err)
			}
			root := snapMust(filepath.EvalSymlinks(r.checkout)) + string(filepath.Separator)
			var blockers []string
			for _, blocker := range inv.Blockers {
				for _, path := range blocker.Paths {
					blockers = append(blockers, fmt.Sprintf("%s %s", blocker.Kind.refusedKind(), strings.TrimPrefix(path.Value, root)))
				}
			}
			want := []string{"unrepresented_git_state sub/lane"}
			if tc.inside {
				want = []string{"unrepresented_git_state .git/regs/lane/modules/orphan", "unrepresented_git_state sub/lane"}
			}
			slices.Sort(blockers)
			if !slices.Equal(blockers, want) {
				t.Errorf("blockers %q, want %q", blockers, want)
			}
		})
	}
}

// While Git cannot compare the index with the disk, past a folder it cannot
// search or a submodule .git file it cannot open, the retained-files preview
// of a checkout that stays in place still lists the repositories standing
// where the index holds a file, as it does once Git can compare.
func TestTheRetainedPreviewListsRepositoriesInPlaceOfFilesGitCannotCompare(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, locked := range []string{"folder", "git file"} {
		t.Run(locked, func(t *testing.T) {
			r := newSnapRepo(t)
			snapMustDo(os.Mkdir(filepath.Join(r.checkout, "d"), 0o755))
			snapMustDo(os.WriteFile(filepath.Join(r.checkout, "d", "tracked"), nil, 0o644))
			snapGit(r.checkout, "add", "d")
			lock := filepath.Join(r.checkout, "d")
			mode := os.FileMode(0o600)
			if locked == "git file" {
				snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, "sub")
				lock, mode = filepath.Join(r.checkout, "sub", ".git"), 0
			}
			var want []string
			for _, flag := range []string{"visible", "assume-unchanged", "skip-worktree"} {
				sub := flag + "-sub"
				snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, sub)
				paths := []string{sub}
				for _, kind := range []string{"file", "link"} {
					for _, layout := range []string{"directory", "separate"} {
						name := flag + "-" + kind + "-" + layout
						path := filepath.Join(r.checkout, name)
						if kind == "link" {
							snapMustDo(os.Symlink("target", path))
						} else {
							snapMustDo(os.WriteFile(path, nil, 0o644))
						}
						paths = append(paths, name)
						want = append(want, name+"/")
					}
				}
				snapGit(r.checkout, append([]string{"add"}, paths...)...)
				if flag != "visible" {
					snapGit(r.checkout, append([]string{"update-index", "--" + flag}, paths...)...)
				}
			}
			snapGit(r.checkout, "commit", "-m", "tracked files")
			for _, dir := range want {
				name := strings.TrimSuffix(dir, "/")
				path := filepath.Join(r.checkout, name)
				snapMustDo(os.Remove(path))
				if strings.HasSuffix(name, "separate") {
					snapGit(r.checkout, "init", "-q", "--separate-git-dir", t.TempDir(), path)
				} else {
					snapGit(r.checkout, "init", "-q", path)
				}
			}
			slices.Sort(want)
			original := snapMust(os.Lstat(lock)).Mode().Perm()
			restore := func() { snapMustDo(os.Chmod(lock, original)) }
			t.Cleanup(restore)
			snapMustDo(os.Chmod(lock, mode))
			managed := snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged()))
			if !slices.ContainsFunc(managed.Blockers, func(blocker InventoryBlocker) bool {
				return blocker.Kind.refusedKind() == "unreadable_checkout"
			}) {
				t.Errorf("managed blockers %v, want unreadable_checkout", managed.Blockers)
			}
			snapGit(r.checkout, "remote", "rename", "origin", "kept")
			preview := func() ([]string, []string) {
				inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: CheckoutOwnershipRaw(nil)}}
				kept := snapMust(SessionInventory(fileGit{}, inputs))["root"]
				if !kept.InPlaceOnly {
					t.Fatalf("checkout not kept in place: %+v", kept)
				}
				var paths []string
				for _, path := range kept.Untracked {
					paths = append(paths, path.Path)
				}
				return paths, kept.Notices
			}
			got, notices := preview()
			restore()
			readable, _ := preview()
			if len(notices) == 0 || !slices.Equal(got, want) || !slices.Equal(readable, want) {
				t.Errorf("unreadable %q (notices %q), readable %q, want %q", got, notices, readable, want)
			}
		})
	}
}

// When every tracked entry in a folder that cannot be searched is marked
// skip-worktree or assume-unchanged, Git looks none of them up and compares
// the checkout without a warning, yet a repository can stand in place of any
// of them. The retained-files preview and the inventory name each such
// folder, as Git names a folder it cannot search, together with the folders
// and submodules Git or the submodule checks could not read. A hidden entry
// that is gone, or that lies behind a file or a symbolic link, names nothing.
func TestAFolderOfHiddenIndexEntriesThatCannotBeSearchedIsUnreadable(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, mode := range []os.FileMode{0o600, 0} {
		for _, other := range []string{"alone", "with folder", "with git file", "with git folder"} {
			t.Run(fmt.Sprintf("%04o %s", mode, other), func(t *testing.T) {
				r := newSnapRepo(t)
				hidden := map[string]string{
					"skip/file":              "skip-worktree",
					"assume/repository":      "assume-unchanged",
					"outer/inner/repository": "skip-worktree",
					"deep/inner/file":        "assume-unchanged",
					"gone/file":              "skip-worktree",
					"filed/file":             "assume-unchanged",
					"linked/file":            "skip-worktree",
				}
				for path, flag := range hidden {
					snapMustDo(os.MkdirAll(filepath.Dir(filepath.Join(r.checkout, path)), 0o755))
					snapMustDo(os.WriteFile(filepath.Join(r.checkout, path), nil, 0o644))
					snapGit(r.checkout, "add", path)
					snapGit(r.checkout, "update-index", "--"+flag, path)
				}
				locks := map[string]os.FileMode{"skip": mode, "assume": mode, "outer": mode, "deep/inner": mode}
				switch other {
				case "with folder":
					snapMustDo(os.Mkdir(filepath.Join(r.checkout, "plain"), 0o755))
					snapMustDo(os.WriteFile(filepath.Join(r.checkout, "plain", "file"), nil, 0o644))
					snapGit(r.checkout, "add", "plain")
					locks["plain"] = mode
				case "with git file":
					snapGit(r.checkout, "submodule", "add", newSnapRepo(t).origin, "sub")
					locks["sub/.git"] = 0
				case "with git folder":
					origin := newSnapRepo(t).origin
					snapGit(r.checkout, "clone", "-q", origin, "sub")
					snapGit(r.checkout, "submodule", "add", origin, "sub")
					locks["sub/.git"] = 0
				}
				snapGit(r.checkout, "commit", "-m", "hidden entries")
				for _, path := range []string{"assume/repository", "outer/inner/repository"} {
					snapMustDo(os.Remove(filepath.Join(r.checkout, path)))
					snapGit(r.checkout, "init", "-q", filepath.Join(r.checkout, path))
				}
				snapMustDo(os.Remove(filepath.Join(r.checkout, "gone", "file")))
				snapMustDo(os.RemoveAll(filepath.Join(r.checkout, "filed")))
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "filed"), nil, 0o644))
				outside := t.TempDir()
				snapMustDo(os.WriteFile(filepath.Join(outside, "file"), nil, 0o644))
				snapMustDo(os.RemoveAll(filepath.Join(r.checkout, "linked")))
				snapMustDo(os.Symlink(outside, filepath.Join(r.checkout, "linked")))
				locks[outside] = mode
				var want []string
				for path, locked := range locks {
					if !filepath.IsAbs(path) {
						want = append(want, strings.TrimSuffix(path, "/.git"))
						path = filepath.Join(r.checkout, path)
					}
					original := snapMust(os.Lstat(path)).Mode().Perm()
					t.Cleanup(func() { snapMustDo(os.Chmod(path, original)) })
					snapMustDo(os.Chmod(path, locked))
				}
				slices.Sort(want)

				inventory := snapMust(WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged()))
				var refused []string
				for _, blocker := range inventory.Blockers {
					if problem, ok := blocker.Kind.(SnapshotRefusedUnreadableCheckout); ok {
						refused = append(refused, problem.Folders...)
						lines := strings.Split(problem.Problems, "\n")
						if len(slices.Compact(slices.Sorted(slices.Values(lines)))) != len(lines) {
							t.Errorf("inventory problems %q repeat a line", problem.Problems)
						}
					}
				}
				if !slices.Equal(refused, want) {
					t.Errorf("inventory refuses folders %q, want %q", refused, want)
				}
				_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipRaw(nil), filepath.Join(r.temp, "raw.pack"), anyConsent(), nil)
				if problem, ok := refusedAs[SnapshotRefusedUnreadableCheckout](err); !ok || !slices.Equal(problem.Folders, want) {
					t.Errorf("raw capture error %v, want folders %q unreadable", err, want)
				}

				snapGit(r.checkout, "remote", "rename", "origin", "kept")
				preview := func() ([]string, []string) {
					inputs := []RepositoryInput{{ID: "root", Checkout: r.checkout, Ownership: CheckoutOwnershipRaw(nil)}}
					kept := snapMust(SessionInventory(fileGit{}, inputs))["root"]
					if !kept.InPlaceOnly {
						t.Fatalf("checkout not kept in place: %+v", kept)
					}
					var paths []string
					for _, path := range kept.Untracked {
						paths = append(paths, path.Path)
					}
					return paths, kept.Notices
				}
				_, notices := preview()
				for _, folder := range append(slices.Clone(want), "gone", "filed", "linked") {
					named := slices.DeleteFunc(slices.Clone(notices), func(notice string) bool {
						return !strings.Contains(notice, fmt.Sprintf("%q", folder))
					})
					wanted := 0
					if slices.Contains(want, folder) {
						wanted = 1
					}
					if len(named) != wanted {
						t.Errorf("preview notices %q name %q %d times, want %d", notices, folder, len(named), wanted)
					}
				}
				for path := range locks {
					if !filepath.IsAbs(path) {
						path = filepath.Join(r.checkout, path)
					}
					snapMustDo(os.Chmod(path, 0o755))
				}
				paths, notices := preview()
				unreadable := slices.ContainsFunc(notices, func(notice string) bool { return strings.HasPrefix(notice, "Git could not read") })
				if !slices.Contains(paths, "assume/repository/") || !slices.Contains(paths, "outer/inner/repository/") || unreadable {
					t.Errorf("readable preview %q (notices %q), want both repositories and nothing unreadable", paths, notices)
				}
			})
		}
	}
}

// The session diffs compare the working tree, so Git stops at a submodule
// whose .git file it cannot open or whose HEAD is in a packed-refs it cannot
// read (#3169). Each diff refuses the submodules its comparison reaches,
// named together, and a selection that leaves them out is still diffed.
func TestSessionDiffsRefuseTheUnreadableSubmodulesTheyCompare(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name     string
		gitFiles []string
		// packed are submodules whose HEAD is on a branch in a packed-refs
		// Git cannot read.
		packed []string
	}{
		{name: "submodule git file", gitFiles: []string{"sub-a"}},
		{name: "submodule packed-refs", packed: []string{"sub-a"}},
		{name: "submodule git file and packed-refs in a folder", gitFiles: []string{"sub-a"}, packed: []string{"dir/sub-b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := unreadableSubmodules{modules: []string{"dir/sub-b", "sub-a"}, gitFiles: tc.gitFiles}.build(t)
			for _, path := range tc.packed {
				snapGit(filepath.Join(r.checkout, path), "pack-refs", "--all")
				packedRefs := filepath.Join(r.checkout, ".git", "modules", path, "packed-refs")
				t.Cleanup(func() { snapMustDo(os.Chmod(packedRefs, 0o644)) })
				snapMustDo(os.Chmod(packedRefs, 0))
			}
			unreadable := slices.Sorted(slices.Values(slices.Concat(tc.gitFiles, tc.packed)))
			base := snapGit(r.checkout, "rev-parse", "HEAD")
			snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("edited\n"), 0o644))
			check := func(surface string, diff string, err error, want []string) {
				t.Helper()
				refusal, refused := err.(SessionExportErrorRefused)
				problem, named := errors.AsType[*unreadableCheckoutError](err)
				switch {
				case len(want) == 0 && err != nil:
					t.Errorf("%s: %v", surface, err)
				case len(want) == 0 && !strings.Contains(diff, "+edited"):
					t.Errorf("%s: diff %q, want the edit to file", surface, diff)
				case len(want) != 0 && (!refused || !named || !slices.Equal(problem.Folders, want)):
					t.Errorf("%s: error %T %v, want a refusal naming %q", surface, err, err, want)
				case len(want) != 0 && slices.ContainsFunc(want, func(link string) bool { return !strings.Contains(refusal.Error(), link) }):
					t.Errorf("%s: refusal %q does not name each of %q", surface, refusal.Error(), want)
				}
			}
			summary, err := SessionDiffDetails(fileGit{}, r.checkout, &base, nil, nil)
			check("summary", summary.Diff, err, unreadable)
			patch, err := SessionDiffPatch(fileGit{}, r.checkout, &base, nil)
			check("patch", patch, err, unreadable)
			patchBytes, err := SessionDiffPatchBytes(fileGit{}, r.checkout, &base, nil)
			check("patch bytes", string(patchBytes), err, unreadable)
			for _, selected := range [][]string{{"file"}, {"sub-a"}, {"dir"}, {"file", "dir/sub-b"}, {"."}} {
				var want []string
				for _, link := range unreadable {
					if slices.ContainsFunc(selected, func(path string) bool { return path == "." || checkpointPathStartsWith(link, path) }) {
						want = append(want, link)
					}
				}
				if len(want) == 0 && !slices.Contains(selected, "file") {
					continue
				}
				selection, err := SessionDiffDetails(fileGit{}, r.checkout, &base, nil, selected)
				check(fmt.Sprintf("selection %q", selected), selection.Diff, err, want)
			}
		})
	}
}

// Comparing the index with the disk, Git also resolves the HEAD of a
// repository that stands where the index holds a file, and stops where it
// cannot open that repository's .git file or reads its HEAD from a
// packed-refs it cannot read (#3170). The scans, the status checks, the
// inventory and the session diffs refuse each such repository they reach,
// named from the checkout, when nothing else stops Git, and compare one Git
// does not stop at as before. A status runs another in each submodule, so
// a repository in a submodule is named by that submodule's own status, as
// the inventory runs it.
func TestTheScansRefuseARepositoryInPlaceOfAFileWhereGitStops(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		// paths are the tracked files repositories replace, from the
		// checkout; those in "sub" are tracked in a submodule there.
		paths []string
		// kind is the tracked entry: a "file", an "executable" or a "link".
		kind string
		// gitFile gives the repository a .git file naming its Git directory.
		gitFile bool
		// lock is what of the repository Git cannot read: its "packed-refs"
		// with HEAD on a packed branch, its packed-refs with HEAD "detached",
		// or its ".git file".
		lock string
		// flag is the index flag of the tracked file.
		flag string
		// broken is something else that stops comparisons: "diff"
		// configuration in the top checkout stops every comparison,
		// "status" configuration in the checkout that tracks the file stops
		// only status, and a required clean "filter" that fails on file,
		// edited to the same size, stops status and the session diffs.
		broken string
		// stops is whether Git stops at the repository.
		stops bool
	}{
		{name: "file whose repository's packed-refs holding HEAD cannot be read", paths: []string{"f"}, kind: "file", lock: "packed-refs", stops: true},
		{name: "files whose repositories' packed-refs holding HEAD cannot be read", paths: []string{"f", "z"}, kind: "file", lock: "packed-refs", stops: true},
		{name: "executable in a folder whose separate Git directory's packed-refs holding HEAD cannot be read", paths: []string{"d/e/f"}, kind: "executable", gitFile: true, lock: "packed-refs", stops: true},
		{name: "link whose repository's .git file cannot be read", paths: []string{"f"}, kind: "link", gitFile: true, lock: ".git file", stops: true},
		{name: "file in a submodule whose repository's packed-refs holding HEAD cannot be read", paths: []string{"sub/f"}, kind: "file", lock: "packed-refs", stops: true},
		{name: "file whose repository's packed-refs cannot be read with HEAD detached", paths: []string{"f"}, kind: "file", lock: "detached"},
		{name: "skip-worktree file whose repository's packed-refs holding HEAD cannot be read", paths: []string{"f"}, kind: "file", lock: "packed-refs", flag: "skip-worktree"},
		{name: "assume-unchanged file whose repository's packed-refs holding HEAD cannot be read", paths: []string{"f"}, kind: "file", lock: "packed-refs", flag: "assume-unchanged"},
		{name: "file whose repository Git can read", paths: []string{"f"}, kind: "file"},
		{name: "file whose repository's packed-refs holding HEAD cannot be read with diff configuration Git refuses", paths: []string{"f"}, kind: "file", lock: "packed-refs", broken: "diff"},
		{name: "file in a submodule whose repository's packed-refs holding HEAD cannot be read with diff configuration Git refuses", paths: []string{"sub/f"}, kind: "file", lock: "packed-refs", broken: "diff"},
		{name: "file whose repository's packed-refs holding HEAD cannot be read with status configuration Git refuses", paths: []string{"f"}, kind: "file", lock: "packed-refs", broken: "status", stops: true},
		{name: "file in a submodule whose repository's packed-refs holding HEAD cannot be read with status configuration Git refuses there", paths: []string{"sub/f"}, kind: "file", lock: "packed-refs", broken: "status", stops: true},
		{name: "file whose repository's packed-refs holding HEAD cannot be read with a clean filter that fails", paths: []string{"f"}, kind: "file", lock: "packed-refs", broken: "filter", stops: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSnapRepo(t)
			checkout, prefix := r.checkout, ""
			inSubmodule := strings.HasPrefix(tc.paths[0], "sub/")
			if inSubmodule {
				r, _ = unreadableSubmodules{modules: []string{"sub"}}.build(t)
				checkout, prefix = filepath.Join(r.checkout, "sub"), "sub/"
			}
			var paths []string
			for _, path := range tc.paths {
				path = strings.TrimPrefix(path, prefix)
				paths = append(paths, path)
				location := filepath.Join(checkout, path)
				snapMustDo(os.MkdirAll(filepath.Dir(location), 0o755))
				switch tc.kind {
				case "link":
					snapMustDo(os.Symlink("file", location))
				case "executable":
					snapMustDo(os.WriteFile(location, []byte("tracked\n"), 0o755))
				default:
					snapMustDo(os.WriteFile(location, []byte("tracked\n"), 0o644))
				}
			}
			snapGit(checkout, append([]string{"add"}, paths...)...)
			snapGit(checkout, "commit", "-m", "tracked")
			if inSubmodule {
				snapGit(r.checkout, "add", "sub")
				snapGit(r.checkout, "commit", "-m", "sub")
			}
			if tc.flag != "" {
				snapGit(checkout, append([]string{"update-index", "--" + tc.flag}, paths...)...)
			}
			for _, path := range paths {
				location := filepath.Join(checkout, path)
				snapMustDo(os.Remove(location))
				gitDir := filepath.Join(location, ".git")
				if tc.gitFile {
					gitDir = filepath.Join(t.TempDir(), "repository.git")
					snapGit(checkout, "init", "--separate-git-dir", gitDir, location)
				} else {
					snapGit(checkout, "init", location)
				}
				snapMustDo(os.WriteFile(filepath.Join(location, "inner"), []byte("inner\n"), 0o644))
				snapGit(location, "add", "inner")
				snapGit(location, "commit", "-m", "inner")
				var lock string
				switch tc.lock {
				case "packed-refs", "detached":
					snapGit(location, "pack-refs", "--all")
					if tc.lock == "detached" {
						snapGit(location, "checkout", "--detach")
					}
					lock = filepath.Join(gitDir, "packed-refs")
				case ".git file":
					lock = filepath.Join(location, ".git")
				}
				if lock != "" {
					t.Cleanup(func() { snapMustDo(os.Chmod(lock, 0o644)) })
					snapMustDo(os.Chmod(lock, 0))
				}
			}
			base := snapGit(r.checkout, "rev-parse", "HEAD")
			edit := "edited\n"
			switch tc.broken {
			case "filter":
				// Status compares the content of a changed file of the same
				// size, so it runs the filter too.
				edit = "first\nsecond\nTHIRD\n"
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".git", "info", "attributes"), []byte("file filter=x\n"), 0o644))
				snapGit(r.checkout, "config", "filter.x.clean", "false")
				snapGit(r.checkout, "config", "filter.x.required", "true")
			}
			snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte(edit), 0o644))
			if tc.broken == "filter" {
				// An old time differs from the index's without making file
				// racily clean, so diff-files does not compare its content.
				old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
				snapMustDo(os.Chtimes(filepath.Join(r.checkout, "file"), old, old))
			}
			switch tc.broken {
			case "diff":
				snapGit(r.checkout, "config", "diff.renameLimit", "abc")
			case "status":
				snapGit(checkout, "config", "status.showUntrackedFiles", "bogus")
			}
			// failing is whether Git fails at the setting it refuses before
			// it reaches the repository, which the surface must report.
			check := func(surface string, err error, want []string, failing bool) {
				t.Helper()
				problem, refused := errors.AsType[*unreadableCheckoutError](err)
				if refused {
					problem = snapMust(problem.from(r.checkout))
				}
				switch {
				case failing && (refused || err == nil):
					t.Errorf("%s: error %v, want Git's failure", surface, err)
				case failing:
				case want == nil && err != nil:
					t.Errorf("%s: %v", surface, err)
				case want != nil && (!refused || !slices.Equal(problem.Folders, want)):
					t.Errorf("%s: error %T %v, want a refusal naming %q", surface, err, err, want)
				}
			}
			// No diff from the top checkout names a repository in a
			// submodule, which it does not compare. A status runs another
			// there, which names it (#3292).
			var compared, statused []string
			if tc.stops && !inSubmodule {
				compared = tc.paths
			}
			if tc.stops {
				statused = tc.paths
			}
			_, err := gitScanTracked(fileGit{}, r.checkout, &GitCommand{Arguments: []string{"diff-files", "--raw", "-z", "--ignore-submodules=all"}}, "scan")
			check("scan", err, compared, tc.broken == "diff")
			_, err = statusDirty(fileGit{}, r.checkout, []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}, false, "status")
			check("status", err, statused, tc.broken != "")
			if tc.broken == "diff" {
				return
			}
			var unreadable []string
			inv, err := WorkspaceInventoryOf(fileGit{}, r.checkout, CheckoutOwnershipManaged())
			for _, blocker := range inv.Blockers {
				if blocker.Kind.refusedKind() == "unreadable_checkout" {
					for _, path := range blocker.Paths {
						unreadable = append(unreadable, gitJoin(path.Checkout.CheckoutPath, path.Value))
					}
				}
			}
			if tc.broken == "" && (err != nil || !slices.Equal(unreadable, statused)) {
				t.Errorf("inventory unreadable blockers %q (error %v), want %q", unreadable, err, statused)
			}
			// edit is how a diff shows the edit to file, and failing is
			// whether the diff compares file, whose filter fails.
			filtered := tc.broken == "filter"
			diffed := func(surface string, diff string, edit string, err error, want []string, failing bool) {
				t.Helper()
				check(surface, err, want, failing)
				if _, refused := err.(SessionExportErrorRefused); want != nil && !failing && !refused {
					t.Errorf("%s: error %T, want a refusal", surface, err)
				}
				if want == nil && !failing && !strings.Contains(diff, edit) {
					t.Errorf("%s: diff %q, want the edit to file", surface, diff)
				}
			}
			summary, err := SessionDiffDetails(fileGit{}, r.checkout, &base, nil, nil)
			diffed("summary", summary.Diff, " file | ", err, compared, filtered)
			patch, err := SessionDiffPatch(fileGit{}, r.checkout, &base, nil)
			diffed("patch", patch, "+edited", err, compared, filtered)
			patchBytes, err := SessionDiffPatchBytes(fileGit{}, r.checkout, &base, nil)
			diffed("patch bytes", string(patchBytes), "+edited", err, compared, filtered)
			others, err := SessionDiffDetails(fileGit{}, r.checkout, &base, nil, []string{"file"})
			diffed("selection of another file", others.Diff, "+edited", err, nil, filtered)
			if compared != nil {
				_, err := SessionDiffDetails(fileGit{}, r.checkout, &base, nil, []string{"file", tc.paths[0]})
				diffed("selection of one repository", "", "", err, tc.paths[:1], filtered)
				_, err = SessionDiffDetails(fileGit{}, r.checkout, &base, nil, tc.paths[:1])
				diffed("selection of the repository alone", "", "", err, tc.paths[:1], false)
			}
		})
	}
}

// A status that compares submodules can also stop in one, where no path
// from the top can be left out, so a repository in place of a file is named
// only when the status of everything else finishes, in the checkout and in
// each submodule where the status stopped. Otherwise Git's failure stands,
// whichever of the two Git reached first (#3170, #3292).
func TestStatusNamesARepositoryInPlaceOfAFileOnlyWhenNothingElseStopsIt(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		// nested gives the submodule "sub" a submodule "sub/nested".
		nested bool
		// inPlace are the tracked files, from the checkout, that
		// repositories whose packed-refs holding HEAD Git cannot read
		// replace.
		inPlace []string
		// broken is the submodule, from the checkout, whose status setting
		// Git refuses.
		broken string
		// want are the repositories named, or nil for Git's failure.
		want []string
	}{
		{name: "repositories around a submodule", nested: true, inPlace: []string{"f", "z"}, want: []string{"f", "z"}},
		{name: "repository before a submodule whose status setting Git refuses", inPlace: []string{"f"}, broken: "sub"},
		{name: "submodule whose status setting Git refuses before a repository", inPlace: []string{"z"}, broken: "sub"},
		{name: "repository beside a submodule that holds another", inPlace: []string{"f", "sub/f"}, want: []string{"f", "sub/f"}},
		{name: "submodule whose status setting Git refuses above a repository in its own submodule", nested: true, inPlace: []string{"sub/nested/f"}, broken: "sub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := unreadableSubmodules{modules: []string{"sub"}}
			if tc.nested {
				u.nested = []string{"sub"}
			}
			r, _ := u.build(t)
			for _, path := range tc.inPlace {
				checkout, name := r.checkout, path
				if index := strings.LastIndexByte(path, '/'); index >= 0 {
					checkout, name = filepath.Join(r.checkout, path[:index]), path[index+1:]
				}
				location := filepath.Join(checkout, name)
				snapMustDo(os.WriteFile(location, []byte("tracked\n"), 0o644))
				snapGit(checkout, "add", name)
				snapGit(checkout, "commit", "-m", name)
				snapMustDo(os.Remove(location))
				snapGit(checkout, "init", location)
				snapMustDo(os.WriteFile(filepath.Join(location, "inner"), []byte("inner\n"), 0o644))
				snapGit(location, "add", "inner")
				snapGit(location, "commit", "-m", "inner")
				snapGit(location, "pack-refs", "--all")
				packedRefs := filepath.Join(location, ".git", "packed-refs")
				t.Cleanup(func() { snapMustDo(os.Chmod(packedRefs, 0o644)) })
				snapMustDo(os.Chmod(packedRefs, 0))
			}
			if tc.broken != "" {
				snapGit(filepath.Join(r.checkout, tc.broken), "config", "status.showUntrackedFiles", "bogus")
			}
			_, err := statusDirty(fileGit{}, r.checkout, []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}, false, "status")
			problem, refused := errors.AsType[*unreadableCheckoutError](err)
			switch {
			case tc.want == nil && (refused || err == nil):
				t.Errorf("status: error %v, want Git's failure", err)
			case tc.want != nil && (!refused || !slices.Equal(problem.Folders, tc.want)):
				t.Errorf("status: error %v, want a refusal naming %q", err, tc.want)
			}
		})
	}
}

// Asking where a comparison that stopped stops can fail on its own, here
// at a tracked path too long to look up. Git's failure, from a setting it
// refuses before it looks at any path, stands (#3170).
func TestAComparisonThatStoppedKeepsGitsFailureWhenAskingWhereFails(t *testing.T) {
	r := newSnapRepo(t)
	blob := snapGit(r.checkout, "hash-object", "-w", "file")
	long := strings.Repeat("n", 300)
	snapGit(r.checkout, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+long)
	snapGit(r.checkout, "config", "diff.renameLimit", "abc")
	_, err := gitScanTracked(fileGit{}, r.checkout, &GitCommand{Arguments: []string{"diff-files", "--raw", "-z", "--ignore-submodules=all"}}, "scan")
	if err == nil || !strings.Contains(err.Error(), "diff.renamelimit") {
		t.Errorf("scan: error %v, want Git's failure at the setting", err)
	}
}

// A submodule Git cannot read does not hide another failure that stops the
// same comparison: Git's own failure stands, and the submodule is named
// only when the comparison of everything except it finishes (#3252).
func TestAnUnreadableSubmoduleDoesNotHideAnotherGitFailure(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		// lock is what of the submodule "sub" Git cannot read: its ".git
		// file", or the "packed-refs" holding its HEAD.
		lock string
		// broken is what else stops Git: "diff" configuration stops every
		// comparison, and a required clean "filter" that fails on file
		// stops the session diffs.
		broken string
	}{
		{name: "git file with diff configuration Git refuses", lock: ".git file", broken: "diff"},
		{name: "git file with a clean filter that fails", lock: ".git file", broken: "filter"},
		{name: "packed-refs with a clean filter that fails", lock: "packed-refs", broken: "filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := unreadableSubmodules{modules: []string{"sub"}}
			if tc.lock == ".git file" {
				u.gitFiles = []string{"sub"}
			}
			r, _ := u.build(t)
			if tc.lock == "packed-refs" {
				snapGit(filepath.Join(r.checkout, "sub"), "pack-refs", "--all")
				packedRefs := filepath.Join(r.checkout, ".git", "modules", "sub", "packed-refs")
				t.Cleanup(func() { snapMustDo(os.Chmod(packedRefs, 0o644)) })
				snapMustDo(os.Chmod(packedRefs, 0))
			}
			base := snapGit(r.checkout, "rev-parse", "HEAD")
			switch tc.broken {
			case "diff":
				snapGit(r.checkout, "config", "diff.renameLimit", "abc")
			case "filter":
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, ".git", "info", "attributes"), []byte("file filter=x\n"), 0o644))
				snapGit(r.checkout, "config", "filter.x.clean", "false")
				snapGit(r.checkout, "config", "filter.x.required", "true")
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("edited\n"), 0o644))
			}
			check := func(surface string, err error) {
				t.Helper()
				if _, refused := errors.AsType[*unreadableCheckoutError](err); refused || err == nil {
					t.Errorf("%s: error %v, want Git's failure", surface, err)
				}
			}
			switch tc.broken {
			case "diff":
				_, err := gitScanTracked(fileGit{}, r.checkout, &GitCommand{Arguments: []string{"diff-files", "--raw", "-z", "--ignore-submodules=all"}}, "scan")
				check("scan", err)
				if err != nil && !strings.Contains(err.Error(), "diff.renamelimit") {
					t.Errorf("scan: error %v, want Git's failure at the setting", err)
				}
			case "filter":
				_, err := SessionDiffDetails(fileGit{}, r.checkout, &base, nil, nil)
				check("summary", err)
				_, err = SessionDiffPatchBytes(fileGit{}, r.checkout, &base, nil)
				check("patch", err)
				_, err = SessionDiffDetails(fileGit{}, r.checkout, &base, nil, []string{"file", "sub"})
				check("selection", err)
			}
		})
	}
}

// A comparison that stops at both a submodule whose .git file Git cannot
// open and a repository in place of a file whose packed-refs holding HEAD
// Git cannot read names both, once the comparison with both left out
// finishes (#3252).
func TestAComparisonNamesAnUnreadableSubmoduleAndARepositoryInPlaceOfAFileTogether(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	r, _ := unreadableSubmodules{modules: []string{"sub"}}.build(t)
	location := filepath.Join(r.checkout, "f")
	snapMustDo(os.WriteFile(location, []byte("tracked\n"), 0o644))
	snapGit(r.checkout, "add", "f")
	snapGit(r.checkout, "commit", "-m", "f")
	base := snapGit(r.checkout, "rev-parse", "HEAD")
	snapMustDo(os.Remove(location))
	snapGit(r.checkout, "init", location)
	snapMustDo(os.WriteFile(filepath.Join(location, "inner"), []byte("inner\n"), 0o644))
	snapGit(location, "add", "inner")
	snapGit(location, "commit", "-m", "inner")
	snapGit(location, "pack-refs", "--all")
	packedRefs := filepath.Join(location, ".git", "packed-refs")
	t.Cleanup(func() { snapMustDo(os.Chmod(packedRefs, 0o644)) })
	snapMustDo(os.Chmod(packedRefs, 0))
	gitFile := filepath.Join(r.checkout, "sub", ".git")
	t.Cleanup(func() { snapMustDo(os.Chmod(gitFile, 0o644)) })
	snapMustDo(os.Chmod(gitFile, 0))
	want := []string{"f", "sub"}
	check := func(surface string, err error) {
		t.Helper()
		if problem, refused := errors.AsType[*unreadableCheckoutError](err); !refused || !slices.Equal(problem.Folders, want) {
			t.Errorf("%s: error %v, want a refusal naming %q", surface, err, want)
		}
	}
	_, err := gitScanTracked(fileGit{}, r.checkout, &GitCommand{Arguments: []string{"diff-files", "--raw", "-z", "--ignore-submodules=all"}}, "scan")
	check("scan", err)
	_, err = SessionDiffDetails(fileGit{}, r.checkout, &base, nil, nil)
	check("summary", err)
	_, err = SessionDiffPatchBytes(fileGit{}, r.checkout, &base, nil)
	check("patch", err)
}

// A status that compares submodules names the submodules Git cannot read
// only when they explain where it stopped, at every level: in each
// repository it reached, the status limited to each one stops and the
// status of everything else finishes. Otherwise Git's failure stands. A
// submodule in a folder Git cannot search, which Git skips without a word,
// is named even when the status finishes, beside the change it found
// (#3292).
func TestAStatusThatComparesSubmodulesNamesOnlyTheSubmodulesThatStopIt(t *testing.T) {
	if rerunUnprivileged(t) {
		return
	}
	for _, tc := range []struct {
		name string
		unreadableSubmodules
		// broken is the checkout, from the top ("." for the top itself),
		// whose status setting Git refuses.
		broken string
		// ignoreBroken is a submodule, from the top, whose ignore setting
		// in its checkout Git refuses.
		ignoreBroken string
		// inPlace is a tracked file, from the top, that a repository whose
		// packed-refs holding HEAD Git cannot read replaces.
		inPlace string
		// edited changes a tracked file of the top checkout.
		edited bool
		// ignoring is the checkout, from the top, whose configuration
		// ignores its submodules.
		ignoring string
		// overriding runs the status with submoduleStatus, whose -c
		// settings Git passes on to the status of each submodule, where
		// they override ignoring.
		overriding bool
		// want are the folders named, or nil for Git's failure.
		want []string
	}{
		{name: "git file", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub"}, gitFiles: []string{"sub"}}, want: []string{"sub"}},
		{name: "git file with status configuration Git refuses", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub"}, gitFiles: []string{"sub"}}, broken: "."},
		{name: "nested git file", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, gitFiles: []string{"a/nested"}}, want: []string{"a/nested"}},
		{name: "nested git file with status configuration Git refuses in its submodule", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, gitFiles: []string{"a/nested"}}, broken: "a"},
		{name: "repository in place of a file in a nested submodule its submodule ignores under a setting passed on", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}}, inPlace: "a/nested/f", ignoring: "a", overriding: true, want: []string{"a/nested/f"}},
		{name: "nested git file with status configuration Git refuses in a sibling", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, nested: []string{"a"}, gitFiles: []string{"a/nested"}}, broken: "b"},
		{name: "git files at two depths", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, nested: []string{"b"}, gitFiles: []string{"a", "b/nested"}}, want: []string{"a", "b/nested"}},
		{name: "git file beside a submodule folder Git cannot search", unreadableSubmodules: unreadableSubmodules{modules: []string{"a", "b"}, gitFiles: []string{"a"}, locked: []string{"b"}}, want: []string{"a", "b"}},
		{name: "submodule folder Git cannot search beside a change", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub"}, locked: []string{"sub"}}, edited: true, want: []string{"sub"}},
		{name: "repository in place of a file in a nested submodule whose ignore setting Git refuses", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}}, ignoreBroken: "a/nested", inPlace: "a/nested/f"},
		// The comparison overrides the setting, and so does the question
		// whether Git accepts it (#3394).
		{name: "git file whose ignore setting Git refuses under the comparison's own", unreadableSubmodules: unreadableSubmodules{modules: []string{"sub"}, gitFiles: []string{"sub"}}, ignoreBroken: "sub", want: []string{"sub"}},
		// Git opens the .git file first, but whether it did cannot be
		// told apart from a stop at the setting, so Git's failure stands.
		{name: "nested git file whose ignore setting Git refuses", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, gitFiles: []string{"a/nested"}}, ignoreBroken: "a/nested"},
		{name: "nested submodule folder Git cannot search", unreadableSubmodules: unreadableSubmodules{modules: []string{"a"}, nested: []string{"a"}, locked: []string{"a/nested"}}, want: []string{"a/nested"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := tc.build(t)
			if tc.broken != "" {
				snapGit(filepath.Join(r.checkout, tc.broken), "config", "status.showUntrackedFiles", "bogus")
			}
			if tc.edited {
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte("edited\n"), 0o644))
			}
			if tc.inPlace != "" {
				repositoryInPlaceOfAFile(filepath.Dir(tc.inPlace), filepath.Base(tc.inPlace))(t, r.checkout)
				packedRefs := filepath.Join(r.checkout, tc.inPlace, ".git", "packed-refs")
				t.Cleanup(func() { snapMustDo(os.Chmod(packedRefs, 0o644)) })
				snapMustDo(os.Chmod(packedRefs, 0))
			}
			if tc.ignoring != "" {
				snapGit(filepath.Join(r.checkout, tc.ignoring), "config", "diff.ignoreSubmodules", "all")
			}
			if tc.ignoreBroken != "" {
				snapGit(filepath.Join(r.checkout, filepath.Dir(tc.ignoreBroken)), "config", "submodule."+filepath.Base(tc.ignoreBroken)+".ignore", "bogus")
			}
			arguments := []string{"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none"}
			if tc.overriding {
				arguments = submoduleStatus
			}
			dirty, err := statusDirty(fileGit{}, r.checkout, arguments, false, "status")
			problem, refused := errors.AsType[*unreadableCheckoutError](err)
			if refused {
				problem = snapMust(problem.from(snapMust(filepath.EvalSymlinks(r.checkout))))
			}
			switch {
			case tc.want == nil && (refused || err == nil):
				t.Errorf("status: error %v, want Git's failure", err)
			case tc.want != nil && (!refused || !slices.Equal(problem.Folders, tc.want)):
				t.Errorf("status: error %v, want a refusal naming %q", err, tc.want)
			case dirty != tc.edited:
				t.Errorf("status: dirty %t with %v, want %t", dirty, err, tc.edited)
			}
		})
	}
}
