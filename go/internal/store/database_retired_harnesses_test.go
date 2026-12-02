// Port of the tests in mj-store/src/database/retired_harnesses.rs.

package store

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRetiredHarnessDeletionRespectsChildrenAndOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	parent, child := subagentPair(t, path)
	connection := dtMust(open(path))
	defer connection.Close()

	if dtMust(retiredRemoveSessionWith(connection, path, child.ID, true)) {
		t.Fatal("a supported-harness child was removed")
	}
	if retired := dtMust(retiredReadSessions(connection, nil)); len(retired) != 0 {
		t.Fatalf("retired sessions = %+v", retired)
	}
	dtExec(t, connection, "UPDATE sessions SET harness_kind='retired-harness' WHERE session_id=?1", parent.ID)
	_, err := retiredDestroyOrderWith(connection, parent.ID)
	if err == nil || !strings.Contains(err.Error(), child.ID) {
		t.Fatalf("destroy order error = %v", err)
	}
	dtExec(t, connection, "UPDATE sessions SET harness_kind='retired-harness' WHERE session_id=?1", child.ID)
	if order := dtMust(retiredDestroyOrderWith(connection, parent.ID)); !reflect.DeepEqual(order, []string{child.ID, parent.ID}) {
		t.Fatalf("destroy order = %v", order)
	}
	capacities := dtMust(loadRetiredContainerAllocationsWith(connection))
	childCapacity, ok := capacities.Get(child.ID)
	if !ok {
		t.Fatal("the retired child has no capacity entry")
	}
	if len(childCapacity) != 0 {
		t.Fatalf("child capacity = %+v", childCapacity)
	}
	retired := dtMust(retiredReadSessions(connection, nil))
	if len(retired) != 2 {
		t.Fatalf("retired sessions = %+v", retired)
	}
	if retired[0].SessionID != parent.ID {
		t.Fatalf("first retired session = %s", retired[0].SessionID)
	}
	environment := retired[0].OwnedEnvironment
	if environment == nil {
		t.Fatal("the retired parent owns no environment")
	}
	if environment.OwnerSessionID != parent.ID {
		t.Fatalf("environment owner = %s", environment.OwnerSessionID)
	}
	if retired[1].SessionID != child.ID {
		t.Fatalf("second retired session = %s", retired[1].SessionID)
	}
	if retired[1].OwnedEnvironment != nil {
		t.Fatalf("child environment = %+v", retired[1].OwnedEnvironment)
	}

	_, err = retiredRemoveSessionWith(connection, path, parent.ID, true)
	if err == nil || !strings.Contains(err.Error(), child.ID) {
		t.Fatalf("strict parent removal error = %v", err)
	}
	if dtMust(retiredRemoveSessionWith(connection, path, parent.ID, false)) {
		t.Fatal("a parent with children was removed")
	}
	if !dtMust(retiredRemoveSessionWith(connection, path, child.ID, true)) {
		t.Fatal("the retired child was not removed")
	}
	_, err = retiredRemoveSessionWith(connection, path, parent.ID, true)
	if err == nil || !strings.Contains(err.Error(), "unreclaimed environment") {
		t.Fatalf("unreclaimed removal error = %v", err)
	}
	dtExec(t, connection, "UPDATE environments SET phase='reclaimed' WHERE environment_id=?1", environment.ID)
	if !dtMust(retiredRemoveSessionWith(connection, path, parent.ID, true)) {
		t.Fatal("the retired parent was not removed")
	}
	if retired := dtMust(retiredReadSessions(connection, nil)); len(retired) != 0 {
		t.Fatalf("retired sessions after removal = %+v", retired)
	}
}
