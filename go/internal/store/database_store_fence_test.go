// Tests from mj-store/src/database/store_fence.rs.

package store

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestAFenceCanBeSetReplacedAndCleared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	connection, err := openWritableIgnoringFence(path)
	if err != nil {
		t.Fatal(err)
	}
	if fence, err := readStoreFence(connection); err != nil || fence != nil {
		t.Fatalf("fence %v, %v", fence, err)
	}
	note := "test"
	record := StoreFenceRecord{
		Destination:   "ssh://b",
		FencedAt:      "2026-11-25T00:00:00Z",
		FencedHost:    "a",
		FencedDataDir: "/srv/mj",
		Note:          &note,
	}
	if err := setStoreFence(connection, &record); err != nil {
		t.Fatal(err)
	}
	if fence, err := readStoreFence(connection); err != nil || fence == nil || !reflect.DeepEqual(*fence, record) {
		t.Fatalf("fence %+v, %v", fence, err)
	}
	if _, err := openWritable(path); err == nil {
		t.Fatal("a fenced store opens for writing")
	}
	if removed, err := clearStoreFence(connection); err != nil || !removed {
		t.Fatalf("clear %v, %v", removed, err)
	}
	if fence, err := readStoreFence(connection); err != nil || fence != nil {
		t.Fatalf("fence %v, %v", fence, err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	writer, err := openWritable(path)
	if err != nil {
		t.Fatal(err)
	}
	writer.Close()
}
