package controller

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDirectMoveGrantsKeepEachAttemptsMachineIDs(t *testing.T) {
	sourceID, destID := core.MachineID("source"), core.MachineID("destination")
	src := directMoveSource{backend: transportSSHBare("user@source"), machineID: &sourceID}
	dest := transportSSHBare("user@destination")
	peer := DirectPeerConfig{OperationID: "move", SourceAddress: "192.0.2.1", DestinationAddress: "192.0.2.2"}
	op := core.MoveOperation{GrantedKeys: []core.GrantedMoveKey{{Host: "old", MachineID: directStringPointer("old-machine")}}}
	appendDirectMoveGrants(&op, &peer, &src, &destID, &dest, "/worker")
	keys := op.GrantedKeys
	if len(keys) != 3 {
		t.Fatalf("got %d grants, want one carried and two new", len(keys))
	}
	for i, want := range []string{"old-machine", "source", "destination"} {
		if id := keys[i].MachineID; id == nil || *id != want {
			t.Errorf("grant for %s = %+v, want machine %s", keys[i].Host, keys[i], want)
		}
	}
	src.backend.Kind = core.TargetsTargetLocatorAwsEc2
	src.machineID = nil
	appendDirectMoveGrants(&op, &peer, &src, &destID, &dest, "/worker")
	if op.GrantedKeys[3].MachineID != nil {
		t.Error("legacy EC2 grant acquired a machine ID")
	}
}
