package core

import "testing"

func TestWorkerRestartNativeReady(t *testing.T) {
	id := new("destination-thread")
	for _, tc := range []struct {
		name  string
		state RelayOperationalState
		want  bool
	}{
		{"failed preparation", RelayOperationalState{NativeSessionID: id, HarnessPreparation: HarnessPreparationFailed{}}, false},
		{"checkpoint only", RelayOperationalState{NativeSessionID: id, CheckpointOnly: true}, false},
		{"closed", RelayOperationalState{NativeSessionID: id, Execution: RelayExecutionStateClosed}, false},
		{"ACP not ready", RelayOperationalState{NativeSessionID: id, ACPReady: new(false)}, false},
		{"ready", RelayOperationalState{NativeSessionID: id, ACPReady: new(true)}, true},
	} {
		if got := WorkerRestartNativeReady(&tc.state); got != tc.want {
			t.Errorf("%s: WorkerRestartNativeReady = %t, want %t", tc.name, got, tc.want)
		}
	}
}
