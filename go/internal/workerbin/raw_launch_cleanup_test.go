package workerbin

import "testing"

func TestRemoveRawLaunchRecordCommandArguments(t *testing.T) {
	parsed, err := parseCli([]string{"hel", "worker", "remove-raw-launch-record", "--checkout", `C:\repo`, "--session-id", "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	command, ok := parsed.command.(commandWorker).command.(workerCommandRemoveRawLaunchRecord)
	if !ok || command.checkout != `C:\repo` || command.sessionID != "session-1" {
		t.Fatalf("unexpected command: %#v", parsed.command)
	}
}
