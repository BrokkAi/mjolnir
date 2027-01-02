//go:build linux

package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A local bare session reloads in place through the same private catalog
// worker as a remote one: the daemon never makes the catalog request itself
// (#2751). The resident worker keeps its file, the pin is never promoted, and
// closing the preparation removes it.
func TestInPlaceMoveOfALocalBareSessionPreparesAPrivateCatalogWorker(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = core.LatchRelaySession
	dir := t.TempDir()
	root := filepath.Join(dir, "workers", id)
	fencedMustNoError(t, "create worker root", os.MkdirAll(root, 0o700))
	fencedMustNoError(t, "install stale worker", os.WriteFile(filepath.Join(root, "hel"), []byte("stale"), 0o600))
	data := pinLocalWorker(t)
	ctl, session := sshRecordedSource(t, dir)
	ctl.Config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	session.TargetTemplateID, session.TargetRuntime = "localhost", nil
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	fencedSaveSession(t, session)
	operation := controller.InPlaceOperation(&ctl, controller.InPlaceDestinationProfile)

	prepared := ctl.PrepareMoveWorker(t.Context(), &operation, core.ProcessExecutor{})
	if prepared.Err != nil || prepared.Candidate == nil {
		t.Fatalf("preparation: %v candidate=%v", prepared.Err, prepared.Candidate != nil)
	}
	pins, err := filepath.Glob(filepath.Join(root, "hel.prepared-*"))
	fencedMustNoError(t, "list prepared workers", err)
	if len(pins) != 1 {
		t.Fatalf("worker pins: %v", pins)
	}
	if pinned, err := os.ReadFile(pins[0]); err != nil || !bytes.Equal(pinned, data) {
		t.Fatalf("the pin differs from the source: %v", err)
	}
	executable, err := prepared.Candidate.Executable()
	fencedMustNoError(t, "pin executable", err)
	if executable != pins[0] {
		t.Fatalf("executable = %q, want %q", executable, pins[0])
	}
	if installed, err := os.ReadFile(filepath.Join(root, "hel")); err != nil || string(installed) != "stale" {
		t.Fatalf("the resident worker was replaced: %v", err)
	}
	prepared.Close()
	pins, err = filepath.Glob(filepath.Join(root, "hel.prepared-*"))
	fencedMustNoError(t, "list prepared workers", err)
	if len(pins) != 0 {
		t.Fatalf("closing left pins: %v", pins)
	}
}

// pinLocalWorker makes the daemon's pinned worker for this machine a
// file whose build stamp the preparation accepts.
func pinLocalWorker(t *testing.T) []byte {
	t.Helper()
	data := append(bytes.Repeat([]byte{7}, 4096), core.WorkerBuildStamp()...)
	source := filepath.Join(t.TempDir(), "source")
	fencedMustNoError(t, "write worker", os.WriteFile(source, data, 0o600))
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: arch, Requirement: workerstaging.WorkerBinaryRequirementLocalHost}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	return data
}
