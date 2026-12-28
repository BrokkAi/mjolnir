// Port of the `build_pin_tests` module of
// mj-worker-staging/src/worker_binary/binary_source.rs.

package workerstaging

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestBuildPinCaptureDoesNotRegisterUnscopedOverrideOrCacheSources(t *testing.T) {
	directory := t.TempDir()
	worker := filepath.Join(directory, "override-worker")
	writeFixture(t, worker, []byte("override"+core.WorkerBuildStamp()))
	for _, source := range []string{workerBinaryOverrideSource, pinnedWorkerCacheSource} {
		cache := filepath.Join(directory, source)
		snapshot := WorkerBinarySourceSnapshotCapture(cache, func(string, WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
			return WorkerBinaryAvailabilityLocal{Path: worker, Source: source}, nil
		})
		for key, result := range snapshot.Entries {
			if result.Availability == nil {
				t.Fatalf("%#v", result)
			}
			if _, err := os.Stat(buildPinEntry(cache, core.WorkerBuildID(), key.Arch, key.Requirement)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s (%s) has a build pin: %v", key.Arch, key.Requirement, err)
			}
			if path, ok, err := lookupBuildPinnedWorker(cache, core.WorkerBuildID(), key.Arch, key.Requirement, isFile, core.VerifyWorkerBuild); err != nil || ok {
				t.Fatalf("expected no pin, got %q, %v", path, err)
			}
		}
	}
}

func TestBuildPinSurvivesInstallReplacementAndRejectsCorruption(t *testing.T) {
	directory := t.TempDir()
	cache := filepath.Join(directory, "cache")
	controller := filepath.Join(directory, "mj")
	worker := filepath.Join(directory, nativeWorkerName())
	writeFixture(t, controller, []byte("controller"))
	stamp := core.WorkerBuildStamp()
	a := "worker A" + stamp
	b := "worker B" + stamp
	writeFixture(t, worker, []byte(a))
	arch := rustArch()
	requirement := WorkerBinaryRequirementLocalHost
	snapshot := WorkerBinarySourceSnapshotCapture(cache, func(_ string, req WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
		if req != requirement {
			return nil, errors.New("unavailable target")
		}
		return WorkerBinaryAvailabilityLocal{Path: worker, Source: "installed"}, nil
	})
	captured, ok := snapshot.Entries[WorkerBinarySourceKey{Arch: arch, Requirement: requirement}].Availability.(WorkerBinaryAvailabilityLocal)
	if !ok {
		t.Fatal("worker not pinned")
	}
	pinned := captured.Path
	writeFixture(t, worker, []byte(b))
	verifyBuild := func(build string) func(path string) error {
		return func(path string) error {
			contents, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if !bytes.Equal(contents, []byte(build)) {
				return errors.New("different build")
			}
			return nil
		}
	}
	verifyA := verifyBuild(a)
	lookup := func() (WorkerBinaryAvailability, error) {
		return workerBinaryPrerequisiteWithCache(arch, requirement, controller, isFile, verifyA, &cache)
	}
	fromCache := WorkerBinaryAvailabilityLocal{Path: pinned, Source: pinnedWorkerCacheSource}
	if got, err := lookup(); err != nil || got != fromCache {
		t.Fatalf("lookup = %#v, %v", got, err)
	}
	fresh := WorkerBinarySourceSnapshotCapture(cache, func(candidateArch string, req WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
		return workerBinaryPrerequisiteWithCache(candidateArch, req, controller, isFile, verifyA, &cache)
	})
	if got := fresh.Entries[WorkerBinarySourceKey{Arch: arch, Requirement: requirement}]; got != (WorkerBinarySourceResult{Availability: fromCache}) {
		t.Fatalf("fresh = %#v", got)
	}
	// A daemon with B's verifier prefers the installed B even while A is
	// pinned.
	verifyB := verifyBuild(b)
	newer, err := workerBinaryPrerequisiteWithCache(arch, requirement, controller, isFile, verifyB, &cache)
	if err != nil {
		t.Fatal(err)
	}
	if local, ok := newer.(WorkerBinaryAvailabilityLocal); !ok || local.Path != worker {
		t.Fatalf("newer = %#v", newer)
	}
	if path, ok, err := lookupBuildPinnedWorker(cache, "different-build", arch, requirement, isFile, verifyA); err != nil || ok {
		t.Fatalf("expected no pin, got %q, %v", path, err)
	}
	if path, ok, err := lookupBuildPinnedWorker(cache, core.WorkerBuildID(), arch, WorkerBinaryRequirementPortableLinux, isFile, verifyA); err != nil || ok {
		t.Fatalf("expected no pin, got %q, %v", path, err)
	}
	portableCache := filepath.Join(directory, "portable-cache")
	WorkerBinarySourceSnapshotCapture(portableCache, func(_ string, req WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
		if req != WorkerBinaryRequirementPortableLinux {
			return nil, errors.New("unavailable target")
		}
		return WorkerBinaryAvailabilityLocal{Path: worker, Source: "installed portable"}, nil
	})
	if path, ok, err := lookupBuildPinnedWorker(portableCache, core.WorkerBuildID(), arch, requirement, isFile, verifyB); err != nil || ok {
		t.Fatalf("expected no pin, got %q, %v", path, err)
	}
	portablePin, ok, err := lookupBuildPinnedWorker(portableCache, core.WorkerBuildID(), arch, WorkerBinaryRequirementPortableLinux, isFile, verifyB)
	if err != nil || !ok {
		t.Fatalf("expected a portable pin, got %v", err)
	}
	if err := os.Remove(controller); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, worker, []byte(a))
	got, err := workerBinaryPrerequisiteWithCache(arch, WorkerBinaryRequirementPortableLinux, controller, isFile, verifyB, &portableCache)
	if err != nil {
		t.Fatal(err)
	}
	if want := (WorkerBinaryAvailabilityLocal{Path: portablePin, Source: pinnedWorkerCacheSource}); got != want {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	// A stamp verifier can still succeed after unrelated bytes are corrupted.
	writeFixture(t, pinned, []byte("corrupted"+stamp))
	if path, ok, err := lookupBuildPinnedWorker(cache, core.WorkerBuildID(), arch, requirement, isFile, core.VerifyWorkerBuild); err != nil || ok {
		t.Fatalf("expected no pin, got %q, %v", path, err)
	}
}
