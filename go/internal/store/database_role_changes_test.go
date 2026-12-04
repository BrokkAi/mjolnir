// Port of the tests in mj-store/src/database/role_changes.rs.

package store

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRoleAssignmentSyncIsPersistentAndIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "role.sqlite")
	config := core.DefaultConfig()
	snapshot := core.RoleAssignmentSnapshotFromConfig(&config)
	if change, err := SyncRoleAssignmentSnapshotAt(path, &snapshot, 1); err != nil || change != nil {
		t.Fatalf("first sync: %+v, %v", change, err)
	}
	snapshot.Primary = append(snapshot.Primary, core.SubagentChoice{Model: "example"})
	change, err := SyncRoleAssignmentSnapshotAt(path, &snapshot, 2)
	if err != nil {
		t.Fatal(err)
	}
	if change == nil {
		t.Fatal("no change recorded")
	}
	if change.Summary != "Primary: off → example" {
		t.Fatalf("summary %q", change.Summary)
	}
	if again, err := SyncRoleAssignmentSnapshotAt(path, &snapshot, 3); err != nil || again != nil {
		t.Fatalf("repeated sync: %+v, %v", again, err)
	}
	connection, err := openReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	changes, err := loadRoleAssignmentChangesTx(tx, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	if want := []core.RoleAssignmentChange{*change}; !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes %+v, want %+v", changes, want)
	}
}
