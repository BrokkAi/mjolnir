//go:build !windows

package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// An in-place Move to a custom Codex provider on a POSIX host whose installed
// worker is not current prepares a private pin for the catalog fetch. The
// resident worker keeps its file, the pin is never promoted, and closing the
// preparation removes it.
func TestInPlaceMovePreparesAPrivateCatalogWorkerWithoutPromotingIt(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = core.LatchRelaySession
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	root := ".local/share/hel/workers/" + id
	data := pinUploadedWorker(t)
	installWorkerOrderingRemote(t, dir, root)
	fencedMustNoError(t, "release upload", os.WriteFile(path("upload.release"), nil, 0600))
	ctl, session := sshRecordedSource(t, dir)
	fencedSaveSession(t, session)
	operation := controller.InPlaceOperation(&ctl, controller.InPlaceDestinationProfile)

	prepared := ctl.PrepareMoveWorker(t.Context(), &operation, core.ProcessExecutor{})
	if prepared.Err != nil || prepared.Candidate == nil {
		t.Fatalf("preparation: %v candidate=%v", prepared.Err, prepared.Candidate != nil)
	}
	pins, err := filepath.Glob(path(root + "/hel.prepared-*"))
	fencedMustNoError(t, "list prepared workers", err)
	if len(pins) != 1 {
		t.Fatalf("worker pins: %v", pins)
	}
	if uploaded, err := os.ReadFile(pins[0]); err != nil || !bytes.Equal(uploaded, data) {
		t.Fatalf("the pin differs from the source: %v", err)
	}
	executable, err := prepared.Candidate.Executable()
	fencedMustNoError(t, "pin executable", err)
	if executable != root+"/"+filepath.Base(pins[0]) {
		t.Fatalf("executable = %q", executable)
	}
	if installed, err := os.ReadFile(path(root + "/hel")); err != nil || string(installed) != "stale" {
		t.Fatalf("the resident worker was replaced: %v", err)
	}
	if _, err := os.Stat(path("promote")); !os.IsNotExist(err) {
		t.Fatalf("the pin was promoted: %v", err)
	}
	prepared.Close()
	pins, err = filepath.Glob(path(root + "/hel.prepared-*"))
	fencedMustNoError(t, "list prepared workers", err)
	if len(pins) != 0 {
		t.Fatalf("closing left pins: %v", pins)
	}
}
