//go:build linux

// Port of the Linux-only test in mj-checkpoint/src/snapshot.rs.

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Hard-won: #1635: snapshot packing failed with EXDEV when repository and capture directory were on different filesystems.
func TestSnapshotAndEstimatePackAcrossDifferentFilesystems(t *testing.T) {
	t.Parallel()
	device := func(path string) (uint64, bool) {
		info, err := os.Stat(path)
		if err != nil {
			return 0, false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		return uint64(stat.Dev), ok && info.IsDir()
	}
	systemTemp := os.TempDir()
	systemDev, _ := device(systemTemp)
	var other string
	for _, candidate := range []string{"/dev/shm", "/var/tmp", "/tmp"} {
		dev, ok := device(candidate)
		if !ok || dev == systemDev {
			continue
		}
		created, err := os.MkdirTemp(candidate, "mj-snapshot-exdev-")
		if err == nil {
			other = created
			break
		}
	}
	if other == "" {
		t.Logf("skipping cross-filesystem snapshot test: no writable mount distinct from %s", systemTemp)
		return
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	if dev, _ := device(other); dev == systemDev {
		t.Fatal("other mount shares the system temp device")
	}

	origin := filepath.Join(other, "origin.git")
	checkout := filepath.Join(other, "checkout")
	snapGit(other, "init", "--bare", "--initial-branch=main", origin)
	snapGit(other, "clone", origin, checkout)
	snapMustDo(os.WriteFile(filepath.Join(checkout, "file"), []byte("origin\n"), 0o644))
	snapGit(checkout, "add", "file")
	snapGit(checkout, "commit", "-m", "base")
	snapGit(checkout, "push", "origin", "main")
	captureDir := snapMust(os.MkdirTemp(systemTemp, ".tmp"))
	t.Cleanup(func() { os.RemoveAll(captureDir) })
	otherDev, _ := device(other)
	captureDev, _ := device(captureDir)
	if otherDev == captureDev {
		t.Fatal("capture directory shares the repository device")
	}
	packBase := filepath.Join(captureDir, "snapshot")
	clean := snapMust(CaptureWorkspaceSnapshot(fileGit{}, checkout, CheckoutOwnershipManaged(), packBase, anyConsent(), nil))
	if clean.Pack != nil {
		t.Fatal("clean capture has a pack")
	}
	for _, entry := range snapMust(os.ReadDir(captureDir)) {
		if extension, ok := checkpointExtension(entry.Name()); ok && extension == "pack" {
			t.Fatalf("pack left behind: %s", entry.Name())
		}
	}
	if total := snapMust(EstimateDelta(fileGit{}, checkout, CheckoutOwnershipManaged(), nil)).TotalBytes; total == nil || *total != 0 {
		t.Fatalf("clean estimate %v", total)
	}

	snapMustDo(os.WriteFile(filepath.Join(checkout, "committed"), []byte("committed change\n"), 0o644))
	snapGit(checkout, "add", "committed")
	snapGit(checkout, "commit", "-m", "committed change")
	snapMustDo(os.WriteFile(filepath.Join(checkout, "file"), []byte("working change\n"), 0o644))
	estimate := snapMust(EstimateDelta(fileGit{}, checkout, CheckoutOwnershipManaged(), nil))
	snapshot := snapMust(CaptureWorkspaceSnapshot(fileGit{}, checkout, CheckoutOwnershipManaged(), packBase, anyConsent(), nil))
	packLen := uint64(snapMust(os.Stat(*snapshot.Pack)).Size())
	if *estimate.TotalBytes != packLen {
		t.Fatalf("estimate %d != pack %d", *estimate.TotalBytes, packLen)
	}

	root := &snapRepo{temp: other, origin: origin, checkout: checkout}
	restored := root.restore(snapshot)
	if snapGit(restored, "rev-parse", "HEAD^{tree}") != snapGit(root.checkout, "rev-parse", "HEAD^{tree}") {
		t.Fatal("restored tree differs")
	}
	if got := string(snapMust(os.ReadFile(filepath.Join(restored, "file")))); got != "working change\n" {
		t.Fatalf("file %q", got)
	}
	snapGit(restored, "fsck", "--full")
}

// Only Linux file systems hold a name that is not UTF-8.
//
// Hard-won: #2488: a submodule cloned from a path that is not UTF-8 stopped every suspend.
func TestASubmoduleCloneFromAPathThatIsNotUTF8IsSuspended(t *testing.T) {
	t.Parallel()
	for name, initialized := range map[string]bool{"initialized": true, "not initialized": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, module := newSnapRepo(t), newSnapRepo(t)
			prepare := func(origin string) {
				snapGit(module.temp, "clone", "--bare", module.origin, origin)
				snapGit(root.checkout, "submodule", "add", "--force", origin, "sub")
				snapGit(root.checkout, "commit", "-m", "submodule")
				if !initialized {
					snapGit(root.checkout, "submodule", "deinit", "-f", "sub")
					snapMustDo(os.RemoveAll(filepath.Join(root.checkout, ".git/modules")))
				}
			}
			prepare(filepath.Join(module.temp, "origin-\xff.git"))
			restored := root.restore(root.capture(CheckoutOwnershipManaged()))
			if got := checkpointExists(filepath.Join(restored, "sub/file")); got != initialized {
				t.Fatalf("restored submodule files = %t", got)
			}

			// Suspend deletes the checkout, and this origin with it.
			snapGit(root.checkout, "rm", "-f", "sub")
			snapMustDo(os.RemoveAll(filepath.Join(root.checkout, ".git/modules")))
			snapMustDo(os.WriteFile(filepath.Join(root.checkout, ".git/info/exclude"), []byte("mirror-*\n"), 0o644))
			prepare(filepath.Join(root.checkout, "mirror-\xff.git"))
			_, err := WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged())
			diagnostic := requireCheckpointRefusal(t, err).Unwrap().Error()
			mirror := filepath.Join(snapMust(core.Canonicalize(root.checkout)), "mirror-\xff.git")
			if !strings.Contains(diagnostic, "origin dependency") || !strings.Contains(diagnostic, strconv.Quote(mirror)) {
				t.Fatalf("missing private dependency path in %q", diagnostic)
			}
			scope := core.CheckoutKey{RepositoryID: "project"}.ScopedPath(".gitmodules")
			if initialized {
				scope = core.CheckoutKey{RepositoryID: "project", CheckoutPath: "sub"}.ScopedPath("origin")
			}
			requireScopedPreflightRefusal(t, root.checkout, scope, "UTF-8", root.temp, "mirror-")
		})
	}
}

// Linux only. Windows passes arguments as UTF-16 and macOS refuses these file names.
func TestRestoreOverChangedOriginClearsRefNamesThatAreNotUTF8(t *testing.T) {
	// In a UTF-8 locale, Git's regular expressions do not match bytes that
	// are not UTF-8.
	t.Setenv("LC_ALL", "C.UTF-8")
	r := newSnapRepo(t)
	restored := restoreOverChangedOrigin(t, r, func(staging string, base string) {
		snapGit(staging, "update-ref", "refs/remotes/origin/caf\xff", base)
		snapGit(staging, "remote", "set-branches", "origin", "main")
	})
	if refPresent(restored, "refs/remotes/origin/caf\xff") || refPresent(restored, "refs/remotes/origin/main") {
		t.Error("the old origin's refs survived")
	}
}

// A remote-tracking ref and an origin branch whose names are not UTF-8 are
// only compared and handed back to Git, so capture keeps them as bytes and
// still excludes what origin has (#3327).
func TestCaptureExcludesOriginRefsWhoseNamesAreNotUTF8(t *testing.T) {
	t.Parallel()
	r := newSnapRepo(t)
	r.commit("published\n")
	published := snapGit(r.checkout, "rev-parse", "HEAD")
	snapGit(r.checkout, "push", "origin", "HEAD:refs/heads/feat-\xff")
	snapGit(r.checkout, "fetch", "origin")
	snapGit(r.checkout, "update-ref", "refs/remotes/upstream/feat-\xff", published)
	r.commit("session work\n")

	snapshot := r.capture(CheckoutOwnershipManaged())
	if !slices.Contains(snapshot.Metadata.Prerequisites, published) {
		t.Fatalf("origin's branch was not excluded: prerequisites %q", snapshot.Metadata.Prerequisites)
	}
	if got := string(snapMust(os.ReadFile(filepath.Join(r.restore(snapshot), "file")))); got != "session work\n" {
		t.Fatalf("restored file %q", got)
	}

	// Offline, origin's tracking ref tells what origin has.
	offline := filepath.Join(r.temp, "offline.git")
	snapMustDo(os.Rename(r.origin, offline))
	defer func() { snapMustDo(os.Rename(offline, r.origin)) }()
	stale := snapMust(CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "offline-snapshot"), anyConsent(), nil))
	if !slices.Contains(stale.Metadata.Prerequisites, published) {
		t.Fatalf("origin's tracking ref was not excluded offline: prerequisites %q", stale.Metadata.Prerequisites)
	}
}

// A snapshot records saved ref names as JSON text, which cannot hold a name
// that is not UTF-8, so capture refuses one it would save by name instead of
// recording a different name (#3327).
func TestCaptureRefusesSavedRefNamesThatAreNotUTF8(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"refs/heads/feat-\xff", "refs/tags/v-\xff", "refs/notes/n-\xff", "refs/mj/m-\xff"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			snapGit(r.checkout, "update-ref", name, "HEAD")
			_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil)
			if err == nil || !strings.Contains(err.Error(), "not UTF-8; rename or delete "+core.RustOsStrDebug(name)) {
				t.Fatalf("capture error %v", err)
			}
		})
	}
	t.Run("raw launch", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		snapGit(r.checkout, "branch", "feat-\xff")
		snapMustDo(RecordLaunchIfAbsent(fileGit{}, r.checkout, "session-a"))
		launch := snapMust(ReadLaunchRecord(fileGit{}, r.checkout, "session-a"))
		for name := range launch.Refs {
			if strings.ContainsRune(name, '\uFFFD') || !utf8.ValidString(name) {
				t.Fatalf("launch record holds %q", name)
			}
		}
		_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipRaw(launch), filepath.Join(r.temp, "snapshot"), anyConsent(), nil)
		if err == nil || !strings.Contains(err.Error(), core.RustOsStrDebug("refs/heads/feat-\xff")) {
			t.Fatalf("capture error %v", err)
		}
	})
	t.Run("HEAD", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		snapGit(r.checkout, "switch", "-c", "feat-\xff")
		_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil)
		if err == nil || !strings.Contains(err.Error(), core.RustOsStrDebug("refs/heads/feat-\xff")) {
			t.Fatalf("capture error %v", err)
		}
	})
	// A session can start on a branch with no commit yet; capture refuses the
	// name, and a submodule on one is refused as having no commit (#3418).
	t.Run("HEAD with no commit", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		snapGit(r.checkout, "switch", "--orphan", "feat-\xff")
		if err := RecordLaunchIfAbsent(fileGit{}, r.checkout, "session-a"); err != nil {
			t.Errorf("launch record error %v", err)
		}
		_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil)
		if err == nil || !strings.Contains(err.Error(), "HEAD names branch "+core.RustOsStrDebug("refs/heads/feat-\xff")) {
			t.Errorf("capture error %v", err)
		}

		r = newSnapRepo(t)
		snapGit(addSubmodule(r, newSnapRepo(t)), "switch", "--orphan", "feat-\xff")
		_, err = CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "snapshot"), anyConsent(), nil)
		if err == nil || !strings.Contains(err.Error(), "submodule workspace:sub is on a branch with no commit") {
			t.Errorf("submodule capture error %v", err)
		}
	})
	// The refusal names the linked worktree whose HEAD it is, or `git branch
	// -m` in the workspace renames another branch (#3411).
	t.Run("linked worktree HEAD", func(t *testing.T) {
		t.Parallel()
		r := newSnapRepo(t)
		snapGit(r.checkout, "worktree", "add", "-b", "feat-\xff", filepath.Join(r.checkout, ".mj", "lanes", "l"))
		// A session capture also names the repository; a live capture is of
		// one checkout.
		captures := map[string]struct {
			checkout string
			capture  func() error
		}{
			"managed": {".mj/lanes/l of repository workspace", func() error {
				_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "managed"), anyConsent(), nil)
				return err
			}},
			"raw": {".mj/lanes/l of repository workspace", func() error {
				_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipRaw(nil), filepath.Join(r.temp, "raw"), anyConsent(), nil)
				return err
			}},
			"live": {".mj/lanes/l", func() error {
				_, err := CaptureLiveWorkspaceSnapshot(fileGit{}, r.checkout, filepath.Join(r.temp, "live"), nil, nil)
				return err
			}},
		}
		for name, test := range captures {
			err := test.capture()
			if err == nil || !strings.Contains(err.Error(), "in checkout "+test.checkout+", HEAD names branch "+core.RustOsStrDebug("refs/heads/feat-\xff")) {
				t.Errorf("%s capture error %v", name, err)
			}
		}
	})
}

// Hard-won: #2316: replacing the live index during the copy gave old
// entries a newer timestamp, hiding an unstaged edit of the same size.
func TestPrivateIndexKeepsEditWhenIndexReplacedDuringCopy(t *testing.T) {
	t.Parallel()
	checkout := newSnapRepo(t).checkout
	snapGit(checkout, "config", "core.checkStat", "minimal")
	snapGit(checkout, "config", "core.trustctime", "false")
	file := filepath.Join(checkout, "file")
	// Keep the entry at least as new as the pipe even if writing updates
	// the pipe's timestamp before the reader stats its open handle.
	tick := time.Now().Truncate(time.Second).Add(time.Hour)
	for _, contents := range []string{"stage\n", "dirty\n"} {
		snapMustDo(os.WriteFile(file, []byte(contents), 0o644))
		snapMustDo(os.Chtimes(file, time.Time{}, tick))
		if contents == "stage\n" {
			snapGit(checkout, "add", "file")
		}
	}
	index := filepath.Join(checkout, ".git", "index")
	data := snapMust(os.ReadFile(index))
	replacement := index + ".lock"
	snapMustDo(os.Rename(index, replacement))
	snapMustDo(os.Chtimes(replacement, time.Time{}, tick.Add(time.Second)))
	// A FIFO holds the copy open until the replacement has landed.
	snapMustDo(syscall.Mkfifo(index, 0600))
	done := make(chan error, 1)
	go func() {
		writer, err := os.OpenFile(index, os.O_WRONLY, 0)
		if err == nil {
			if err = os.Rename(replacement, index); err == nil {
				_, err = writer.Write(data)
			}
			if closeErr := writer.Close(); err == nil {
				err = closeErr
			}
		}
		done <- err
	}()
	copied := snapMust(privateIndex(fileGit{}, checkout))
	defer copied.remove()
	snapMustDo(<-done)
	out := snapMust(gitSuccess(fileGit{}, checkout, &GitCommand{Arguments: []string{"diff", "--name-only"}, Env: [][2]string{{"GIT_INDEX_FILE", copied.path}}}, "diff private index"))
	if strings.TrimSpace(string(out)) != "file" {
		t.Fatalf("git diff --name-only = %q, want file", out)
	}
}

// Linux permits paths that Git can track but a checkpoint cannot encode.
func TestSuspendPreflightScopesNonUTF8CheckoutPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ kind, lane, path, action string }{
		{"worktree", "", "lane-\xff", "Move or recreate the worktree"},
		{"submodule", "", "lib-\xff", "stage the change"},
		{"nested submodule", "lane", "lib-\xff", "stage the change"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			t.Parallel()
			root := newSnapRepoIn(core.ShortTempDir(t), "sha1").checkout
			if tc.lane != "" {
				snapGit(root, "worktree", "add", "--detach", tc.lane, "HEAD")
			}
			if tc.kind == "worktree" {
				snapGit(root, "worktree", "add", "--detach", tc.path, "HEAD")
			} else {
				module := newSnapRepoIn(core.ShortTempDir(t), "sha1")
				snapGit(filepath.Join(root, tc.lane), "submodule", "add", "--name", "lib", module.origin, tc.path)
			}
			key := core.CheckoutKey{RepositoryID: "project", CheckoutPath: tc.lane}
			_, err := SuspendPreflight(&core.WorkerSuspendPreflightSpec{
				Repositories: []core.WorkerPreflightRepo{
					{ID: "first", Path: newSnapRepoIn(core.ShortTempDir(t), "sha1").checkout},
					{ID: key.RepositoryID, Path: root},
				},
			}, SystemGit{})
			var refusal core.Refusal
			if !errors.As(err, &refusal) || refusal.Kind() != core.RefusalKindPrecondition {
				t.Fatalf("expected a repairable path error, got %q", err)
			}
			if cause := refusal.Unwrap(); cause == nil || !strings.Contains(cause.Error(), tc.path) {
				t.Errorf("missing private path diagnostic: %q", cause)
			}
			if !strings.Contains(refusal.Message(), tc.action) {
				t.Errorf("missing repair instruction %q in %q", tc.action, refusal.Message())
			}
			want := key.ScopedPath(tc.path)
			seen := map[string]bool{}
			for _, language := range []l10n.Language{"en", "es", "fr", "pt-BR"} {
				message := refusal.MessageIn(l10n.For(language))
				if !utf8.ValidString(message) || strings.Contains(message, root) || seen[message] {
					t.Errorf("unsafe or untranslated %s message: %q", language, message)
				}
				seen[message] = true
				if !strings.Contains(message, want) || !strings.Contains(message, "UTF-8") {
					t.Errorf("%s message should explain how to fix %q: %q", language, want, message)
				}
			}
		})
	}
}
