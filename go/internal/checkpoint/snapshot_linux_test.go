//go:build linux

// Port of the Linux-only test in mj-checkpoint/src/snapshot.rs.

package checkpoint

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
			if inventory, err := WorkspaceInventoryOf(fileGit{}, root.checkout, CheckoutOwnershipManaged()); err == nil || !strings.Contains(err.Error(), "origin dependency") {
				t.Fatalf("an origin in the checkout was accepted: %+v, %v", inventory.OriginsRemovedByTeardown, err)
			}
		})
	}
}

// Ref and remote names need not be UTF-8: the old origin's refs among them
// go, and another remote's under refs/remotes/origin/ stay (#3326). Linux
// only: Windows passes Git its arguments as UTF-16, and macOS refuses such
// file names.
func TestRestoreOverChangedOriginClearsRefNamesThatAreNotUTF8(t *testing.T) {
	// In a UTF-8 locale, Git's regular expressions do not match bytes that
	// are not UTF-8.
	t.Setenv("LC_ALL", "C.UTF-8")
	r := newSnapRepo(t)
	restored := restoreOverChangedOrigin(t, r, func(staging string, base string) {
		snapGit(staging, "update-ref", "refs/remotes/origin/caf\xff", base)
		snapGit(staging, "config", "remote.fork-\xff.url", filepath.Join(filepath.Dir(staging), "fork.git"))
		snapGit(staging, "config", "remote.fork-\xff.fetch", "+refs/heads/*:refs/remotes/origin/fork-\xff/*")
		snapGit(staging, "update-ref", "refs/remotes/origin/fork-\xff/feature", base)
		// A remote without a fetch refspec keeps its refs by its name where
		// origin's refspec does not write.
		snapGit(staging, "remote", "set-branches", "origin", "main")
		snapGit(staging, "config", "remote.origin/urlonly-\xff.url", filepath.Join(filepath.Dir(staging), "urlonly.git"))
		snapGit(staging, "update-ref", "refs/remotes/origin/urlonly-\xff/stale", base)
	})
	if refPresent(restored, "refs/remotes/origin/caf\xff") || refPresent(restored, "refs/remotes/origin/main") {
		t.Error("the old origin's refs survived")
	}
	for _, name := range []string{"refs/remotes/origin/fork-\xff/feature", "refs/remotes/origin/urlonly-\xff/stale"} {
		if !refPresent(restored, name) {
			t.Errorf("another remote's ref %q was removed", name)
		}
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
}

// The commands a refused capture prints keep every stash commit whatever the
// layout: a commit repeated in the entry below or further down, two refused
// entries for one commit, or a tip that Git does not list (#3396). The layouts
// are newest first; a message ending in \xff is not UTF-8.
func TestRefusedStashRepairsKeepEveryCommit(t *testing.T) {
	t.Parallel()
	for _, layout := range []struct {
		name     string
		entries  []string
		unlisted string
		left     int
	}{
		{"repeated below", []string{"A \xff", "A ok", "C \xff"}, "", 2},
		{"refused twice", []string{"A \xff", "A \xff", "B ok"}, "", 2},
		{"repeated further down", []string{"A \xff", "B ok", "A \xff", "C \xff"}, "", 3},
		{"unlisted tip", []string{"A \xff", "B ok"}, "T", 3},
	} {
		t.Run(layout.name, func(t *testing.T) {
			t.Parallel()
			r := newSnapRepo(t)
			commits := map[string]string{}
			for _, key := range []string{"A", "B", "C", "T"} {
				snapMustDo(os.WriteFile(filepath.Join(r.checkout, "file"), []byte(key+"\n"), 0o644))
				commits[key] = snapGit(r.checkout, "stash", "create")
			}
			snapGit(r.checkout, "reset", "--hard", "--quiet")
			for index := len(layout.entries) - 1; index >= 0; index-- {
				key, _, _ := strings.Cut(layout.entries[index], " ")
				snapMustDo(storeStash(fileGit{}, r.checkout, commits[key], layout.entries[index]))
			}
			if layout.unlisted != "" {
				snapMustDo(storeStash(fileGit{}, r.checkout, commits[layout.unlisted], "unlisted"))
				snapGit(r.checkout, "reflog", "delete", "refs/stash@{0}")
			}
			distinct := func(entries []SnapshotStashEntry) []string {
				var keep []string
				for _, entry := range entries {
					keep = append(keep, entry.Commit)
				}
				slices.Sort(keep)
				return slices.Compact(keep)
			}
			var before []SnapshotStashEntry
			for _, entry := range snapMust(namedStash(fileGit{}, r.checkout)) {
				before = append(before, entry.entry)
			}
			_, err := CaptureWorkspaceSnapshot(fileGit{}, r.checkout, CheckoutOwnershipManaged(), filepath.Join(r.temp, "refused"), anyConsent(), nil)
			if err == nil {
				t.Fatal("capture was not refused")
			}
			repaired := runStashRepairs(r.checkout, err)
			if len(repaired) != layout.left || !slices.Equal(distinct(repaired), distinct(before)) {
				t.Fatalf("repaired stash %+v from %+v after %v", repaired, before, err)
			}
			if got := snapMust(readStash(fileGit{}, r.restore(r.capture(CheckoutOwnershipManaged())))); !reflect.DeepEqual(got, repaired) {
				t.Fatalf("restored stash %+v != %+v", got, repaired)
			}
		})
	}
}
