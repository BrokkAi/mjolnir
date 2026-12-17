// Port of the `#[cfg(test)]` module of mj-controller/src/migrate/mod.rs.

package controller

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sqlitedb"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestFencedMemoryCaptureUsesFinalSnapshotAndSkipsMissingIdentity(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	sourceData := core.LocalPathFixture("/old-data")
	requireNoError(t, os.MkdirAll(filepath.Join(data, "sessions"), 0o777))
	path := filepath.Join(data, "mj.sqlite3")
	fence := store.StoreFenceRecord{
		Destination:   "destination",
		FencedAt:      "now",
		FencedHost:    "source",
		FencedDataDir: sourceData,
		Note:          nil,
	}
	gone := store.TestSession("gone", "removed-bundle")
	gone.Checkpoint = nil
	gone.Target = core.TargetLocatorLocalBare{WorkerRoot: core.DataLayoutAt(sourceData).WorkerRoot("gone")}
	goneProject := filepath.Join(root, "project-gone")
	gone.ProjectDirectory = &goneProject
	requireNoError(t, store.SaveSessionTo(path, &gone))
	config := core.DefaultConfig()
	if _, err := CaptureFencedPinnedMemoryKeys(path, &fence, &config); err == nil {
		t.Fatal("an unfenced store was captured")
	}
	connection, err := sqlitedb.Open(path)
	requireNoError(t, err)
	_, err = connection.Exec("PRAGMA foreign_keys=ON; DELETE FROM sessions WHERE session_id='gone';")
	requireNoError(t, err)
	requireNoError(t, connection.Close())
	fresh := gone
	fresh.ID = "fresh"
	fresh.Target = core.TargetLocatorLocalBare{WorkerRoot: core.DataLayoutAt(sourceData).WorkerRoot("fresh")}
	freshProject := filepath.Join(root, "project-fresh")
	fresh.ProjectDirectory = &freshProject
	requireNoError(t, store.SaveSessionTo(path, &fresh))
	pinned := fresh
	pinned.ID = "pinned"
	pinned.Target = core.TargetLocatorLocalBare{WorkerRoot: core.DataLayoutAt(sourceData).WorkerRoot("pinned")}
	requireNoError(t, store.SaveSessionTo(path, &pinned))
	missing := fresh
	missing.ID = "missing"
	missing.Target = core.TargetLocatorLocalBare{WorkerRoot: core.DataLayoutAt(sourceData).WorkerRoot("missing")}
	missing.ProjectDirectory = nil
	requireNoError(t, store.SaveSessionTo(path, &missing))
	connection, err = sqlitedb.Open(path)
	requireNoError(t, err)
	requireNoError(t, store.PinSessionMemoryKeyWith(connection, "pinned", strings.Repeat("b", 64)))
	requireNoError(t, store.SetStoreFence(connection, &fence))
	mismatch := fence
	mismatch.FencedHost = "wrong"
	if _, err := CaptureFencedPinnedMemoryKeys(path, &mismatch, &config); err == nil {
		t.Fatal("a mismatched fence was captured")
	}
	keys, err := CaptureFencedPinnedMemoryKeys(path, &fence, &config)
	requireNoError(t, err)
	names := make([]string, 0, len(keys))
	for name := range keys {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"fresh", "pinned"}) {
		t.Fatalf("keys for %q, want [fresh pinned]", names)
	}
	identity, err := core.ProjectMemoryIdentityForLegacySession(&fresh, fresh.RecordCheckout(), nil, nil)
	requireNoError(t, err)
	expected, err := core.ProjectMemoryIdentityKey(identity)
	requireNoError(t, err)
	if keys["fresh"] != expected {
		t.Fatalf("fresh key = %q, want %q", keys["fresh"], expected)
	}
	if keys["pinned"] != strings.Repeat("b", 64) {
		t.Fatalf("pinned key = %q", keys["pinned"])
	}
	requireNoError(t, connection.Close())
	if runtime.GOOS == "windows" {
		// A Windows controller is not a migration source or receiver
		// (`mj migrate` refuses there), and the rewrite records the source's
		// data root as a host-bare target, which is the source host's POSIX
		// path. The rewrite itself runs on Unix here and, over rows spelled
		// as a source machine wrote them, in the store's rewrite tests.
		return
	}
	sourceMachine, err := core.NewMachineID("source")
	requireNoError(t, err)
	spec := store.MigrationRewriteSpec{
		ExpectedFence: fence,
		OldDataRoot:   sourceData,
		NewDataRoot:   filepath.Join(root, "new-data"),
		OldConfigRoot: filepath.Join(root, "old-config"),
		NewConfigRoot: filepath.Join(root, "new-config"),
		OldHome:       filepath.Join(root, "old-home"),
		NewHome:       filepath.Join(root, "new-home"),
		SourceSSH: core.SshConnection{
			Host:         "source",
			User:         nil,
			IdentityFile: nil,
			ExtraArgs:    nil,
		},
		SourceMachineID: sourceMachine,
		SourceTemplates: store.SourceTemplateMap{
			"local": {"local-bare": "source-bare"},
		},
		PinnedMemoryKeys:  keys,
		StagedSessionsDir: filepath.Join(data, "sessions"),
	}
	summary, err := store.ApplyStoreMigration(path, &spec)
	requireNoError(t, err)
	if summary.PinnedMemoryKeys != 2 {
		t.Fatalf("pinned memory keys = %d, want 2", summary.PinnedMemoryKeys)
	}
}
