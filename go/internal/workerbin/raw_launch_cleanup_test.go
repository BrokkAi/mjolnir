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

func TestWindowsCleanupCommandArguments(t *testing.T) {
	parsed, err := parseCli([]string{"hel", "worker", "windows-cleanup", "--root", `C:\worker`, "--stop", "--path", `C:\worker`, "--path", `C:\notice`, "--path", `.\-work\session-1`})
	if err != nil {
		t.Fatal(err)
	}
	command, ok := parsed.command.(commandWorker).command.(workerCommandWindowsCleanup)
	if !ok || command.root != `C:\worker` || !command.stop || len(command.paths) != 3 || command.paths[1] != `C:\notice` || command.paths[2] != `.\-work\session-1` {
		t.Fatalf("unexpected command: %#v", parsed.command)
	}
}
