package workerstaging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestDormantWorkerCachesPreserveOfflineRestart(t *testing.T) {
	layout := core.DataLayoutAt(filepath.Join(t.TempDir(), "instances", "asleep"))
	cache := layout.PinnedWorkersDir()
	store, _ := storeDirectory(cache)
	session := layout.WorkerRoot("testsession")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	controller := filepath.Join(t.TempDir(), "mj")
	source := filepath.Join(filepath.Dir(controller), nativeWorkerName())
	writeFixture(t, source, StampedWorker([]byte("offline")))
	snapshot := WorkerBinarySourceSnapshotCapture(cache, func(_ string, req WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
		if req != WorkerBinaryRequirementLocalHost {
			return nil, errors.New("unavailable target")
		}
		return WorkerBinaryAvailabilityLocal{Path: source, Source: "installed"}, nil
	})
	key := WorkerBinarySourceKey{Arch: rustArch(), Requirement: WorkerBinaryRequirementLocalHost}
	pin := snapshot.Entries[key].Availability.(WorkerBinaryAvailabilityLocal).Path
	must(os.Remove(source))
	publish := func(label string) string {
		src := filepath.Join(t.TempDir(), label)
		writeFixture(t, src, StampedWorker([]byte(label)))
		path, err := CopyWorkerSourceToCache(src, cache)
		must(err)
		return path
	}
	putStore := func(pin string) string {
		path := filepath.Join(store, filepath.Base(filepath.Dir(pin)), pinnedWorkerFileName())
		writeFixture(t, path, []byte(readFixture(t, pin)))
		return path
	}
	required := putStore(pin)
	old := publish("obsolete")
	obsolete := putStore(old)
	then := time.Now().Add(-48 * time.Hour)
	must(os.Chtimes(obsolete, then, then))
	linked := publish("linked")
	linkedStore := filepath.Join(store, strings.Repeat("c", 64), pinnedWorkerFileName())
	writeFixture(t, linkedStore, StampedWorker([]byte("store link")))
	must(os.Chtimes(linkedStore, then, then))
	makeFixtureDir(t, session)
	must(os.Link(linkedStore, filepath.Join(session, pinnedWorkerFileName())))
	must(os.Link(linked, filepath.Join(session, "another-link")))
	sentinels := []string{filepath.Join(session, "journal"), filepath.Join(layout.ProfilesDir(), "profile"), filepath.Join(layout.SessionsDir(), "archive"), filepath.Join(layout.ProjectsDir(), "checkout")}
	for _, path := range sentinels {
		writeFixture(t, path, []byte("untouched"))
	}
	want := uint64(len(readFixture(t, obsolete)))
	skipped := func(ctx context.Context) {
		t.Helper()
		n, err := CollectDormantWorkerBinaries(ctx, layout)
		if err == nil || n != 0 || !fixtureExists(obsolete) {
			t.Fatalf("busy or ambiguous instance was collected: %d %v", n, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	skipped(ctx)
	owner, err := worker.WorkerRootOwnerAcquire(session)
	must(err)
	skipped(t.Context())
	owner.Release()
	upload := filepath.Join(store, ".upload-pending")
	makeFixtureDir(t, upload)
	skipped(t.Context())
	must(os.Remove(upload))
	for _, expected := range []uint64{want, 0} {
		got, err := CollectDormantWorkerBinaries(t.Context(), layout)
		must(err)
		if got != expected || fixtureExists(obsolete) {
			t.Fatalf("reclaimed %d bytes, want %d", got, expected)
		}
		for _, path := range []string{pin, old, required, linked, linkedStore} {
			if !fixtureExists(path) {
				t.Fatalf("lost %s", path)
			}
		}
		for _, path := range sentinels {
			if readFixture(t, path) != "untouched" {
				t.Fatalf("modified %s", path)
			}
		}
	}
	fresh := WorkerBinarySourceSnapshotCapture(cache, func(arch string, req WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
		return workerBinaryPrerequisiteWithCache(arch, req, controller, isFile, core.VerifyWorkerBuild, &cache)
	})
	if got, err := fresh.Resolve(key.Arch, key.Requirement); err != nil || got != (WorkerBinaryAvailabilityLocal{Path: pin, Source: pinnedWorkerCacheSource}) {
		t.Fatalf("offline restart: %#v %v", got, err)
	}
}

// A legacy instance has no authoritative snapshot. Its store can still
// shed old, single-link binaries without opening a pin lock.
func TestDormantLegacyCachePreservesUnknownPins(t *testing.T) {
	layout := core.DataLayoutAt(t.TempDir())
	cache := layout.PinnedWorkersDir()
	store, _ := storeDirectory(cache)
	unindexed := filepath.Join(cache, strings.Repeat("a", 64), pinnedWorkerFileName())
	writeFixture(t, unindexed, StampedWorker([]byte("remote worker")))
	file := filepath.Join(store, strings.Repeat("b", 64), pinnedWorkerFileName())
	writeFixture(t, file, []byte("obsolete"))
	stamp := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(file, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	n, err := CollectDormantWorkerBinaries(t.Context(), layout)
	if err != nil || n != uint64(len("obsolete")) || fixtureExists(file) || !fixtureExists(unindexed) || fixtureExists(filepath.Join(cache, pinnedCacheLock)) {
		t.Fatalf("uncertain pin inventory: reclaimed %d bytes, err=%v", n, err)
	}
}

func TestDormantStoreRetiredFile(t *testing.T) {
	layout := core.DataLayoutAt(t.TempDir())
	store, _ := storeDirectory(layout.PinnedWorkersDir())
	file := filepath.Join(store, ".retired-worker")
	writeFixture(t, file, []byte("recent"))
	if n, err := CollectDormantWorkerBinaries(t.Context(), layout); err != nil || n != 0 || !fixtureExists(file) {
		t.Fatalf("recent retired file: reclaimed %d bytes, err=%v", n, err)
	}
}
