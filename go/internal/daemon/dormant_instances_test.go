package daemon

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func dormantInstanceLayout(t *testing.T) core.DataLayout {
	t.Helper()
	layout := core.DataLayoutAt(t.TempDir())
	for _, path := range []string{layout.DaemonStartLock(), layout.DaemonStoreFenceLock(), layout.ControllerLock()} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return layout
}

func TestDormantInstanceReadsLegacyStoreAndRejectsReadErrors(t *testing.T) {
	layout := dormantInstanceLayout(t)
	probe := func(context.Context, core.DataLayout) (uint64, error) { return 42, nil }
	if err := os.WriteFile(layout.Database(), []byte("invalid SQLite database"), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := withDormantInstance(t.Context(), layout, probe); err == nil || n != 0 {
		t.Fatalf("malformed database: bytes=%d err=%v", n, err)
	}
	if err := os.Remove(layout.Database()); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenConnection(layout.Database())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE sessions (id TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if n, err := withDormantInstance(t.Context(), layout, probe); err != nil || n != 42 {
		t.Fatalf("store predating store_fence: bytes=%d err=%v", n, err)
	}
	if _, err := db.Exec("CREATE TABLE store_fence (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if n, err := withDormantInstance(t.Context(), layout, probe); err == nil || n != 0 {
		t.Fatalf("unreadable fence: bytes=%d err=%v", n, err)
	}
}

func TestDormantInstanceExcludesStartupAndDaemonOwnership(t *testing.T) {
	layout := dormantInstanceLayout(t)
	locks := []string{layout.DaemonStartLock(), layout.DaemonStoreFenceLock(), layout.ControllerLock()}
	probe := func(context.Context, core.DataLayout) (uint64, error) {
		for _, path := range locks {
			lock, ok, err := core.TryAcquireFileLock(path)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				lock.Drop()
				t.Fatalf("collection left %s unlocked", path)
			}
		}
		return 42, nil
	}
	checkSkipped := func() {
		t.Helper()
		if n, err := withDormantInstance(t.Context(), layout, probe); err == nil || n != 0 {
			t.Fatalf("unexpected collection: bytes=%d err=%v", n, err)
		}
	}
	checkSkipped() // No database.
	if err := os.Mkdir(layout.Database(), 0700); err != nil {
		t.Fatal(err)
	}
	checkSkipped()
	if err := os.Remove(layout.Database()); err != nil {
		t.Fatal(err)
	}
	fence := &store.StoreFenceRecord{Destination: "ssh://destination", FencedAt: "2026-11-25T00:00:00Z", FencedHost: "source", FencedDataDir: layout.Root()}
	if err := store.SetStoreFenceFile(layout.Database(), fence); err != nil {
		t.Fatal(err)
	}
	checkSkipped()
	if err := store.ClearStoreFenceFile(layout.Database(), fence); err != nil {
		t.Fatal(err)
	}
	for _, path := range locks {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		checkSkipped()
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing lock %s was created: %v", path, err)
		}
		lock, ok, err := core.TryAcquireFileLock(path)
		if err != nil || !ok {
			t.Fatalf("hold %s: %v", path, err)
		}
		checkSkipped()
		lock.Drop()
	}
	for _, path := range []string{layout.DaemonJSON(), layout.DaemonContainer(), layout.APIEndpoint()} {
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		checkSkipped()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := withDormantInstance(t.Context(), layout, probe); err != nil || n != 42 {
		t.Fatalf("idle collection: bytes=%d err=%v", n, err)
	}

	// Keep the writer open so the new fence is visible only through the WAL.
	db, err := store.OpenConnection(layout.Database())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA wal_autocheckpoint = 0"); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode=%q err=%v", mode, err)
	}
	if n, err := withDormantInstance(t.Context(), layout, probe); err != nil || n != 42 {
		t.Fatalf("open WAL store: bytes=%d err=%v", n, err)
	}
	if err := store.SetStoreFence(db, fence); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(layout.Database() + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("expected live WAL: info=%v err=%v", info, err)
	}
	checkSkipped()
}
