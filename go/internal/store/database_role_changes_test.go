// Port of the tests in mj-store/src/database/role_changes.rs.

package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// syncRoleAssignmentsOn runs the role sync as a job of owner's write lane.
func syncRoleAssignmentsOn(owner *DatabaseWriterOwner, snapshot *core.RoleAssignmentSnapshot, nowMs int64) (*core.RoleAssignmentChange, error) {
	return DatabaseWriterExecute(owner.Writer(), "sync_role_assignments", func(connection *Connection) (*core.RoleAssignmentChange, error) {
		return syncRoleAssignmentSnapshotOn(connection, snapshot, nowMs)
	})
}

func TestRoleAssignmentSyncIsPersistentAndIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "role.sqlite")
	owner := dtMust(startDatabaseWriterAt(path, false))
	defer owner.Shutdown()
	config := core.DefaultConfig()
	snapshot := core.RoleAssignmentSnapshotFromConfig(&config)
	if change, err := syncRoleAssignmentsOn(owner, &snapshot, 1); err != nil || change != nil {
		t.Fatalf("first sync: %+v, %v", change, err)
	}
	snapshot.Primary = append(snapshot.Primary, core.SubagentChoice{Model: "example"})
	change, err := syncRoleAssignmentsOn(owner, &snapshot, 2)
	if err != nil {
		t.Fatal(err)
	}
	if change == nil {
		t.Fatal("no change recorded")
	}
	if change.Summary != "Primary: off → example" {
		t.Fatalf("summary %q", change.Summary)
	}
	if again, err := syncRoleAssignmentsOn(owner, &snapshot, 3); err != nil || again != nil {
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

// Hard-won: #1984: the role sync opened its own writer outside the write lane
// and failed with SQLITE_BUSY whenever another write held the lock.
func TestRoleAssignmentSyncWaitsBehindAHeldWriteLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The writer's replies travel on channels of the bubble, so it is
		// installed in it.
		owner := dtMust(startDatabaseWriterAt(filepath.Join(t.TempDir(), "role.sqlite"), true))
		defer owner.Shutdown()
		held := make(chan struct{})
		release := make(chan struct{})
		holding := make(chan error, 1)
		go func() {
			_, err := DatabaseWriterExecute(owner.Writer(), "test hold of the write lane", func(*Connection) (struct{}, error) {
				close(held)
				<-release
				return struct{}{}, nil
			})
			holding <- err
		}()
		<-held
		config := core.DefaultConfig()
		snapshot := core.RoleAssignmentSnapshotFromConfig(&config)
		syncing := make(chan error, 1)
		go func() {
			_, err := SyncRoleAssignmentSnapshot(&snapshot, 1)
			syncing <- err
		}()
		synctest.Wait()
		select {
		case err := <-syncing:
			t.Fatalf("the sync finished while the write lane was held: %v", err)
		default:
		}
		close(release)
		if err := <-holding; err != nil {
			t.Fatalf("hold the write lane: %v", err)
		}
		if err := <-syncing; err != nil {
			t.Fatalf("the sync after the lane was released: %v", err)
		}
	})
}
