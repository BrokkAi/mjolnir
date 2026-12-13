package controller

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWakeExitMatchesLaunch(t *testing.T) {
	var exit workerstaging.WorkerExitRecord
	if err := json.Unmarshal([]byte(`{"launch_id":"old","reason":"no space left on device"}`), &exit); err != nil {
		t.Fatal(err)
	}
	if wakeExitMatchesLaunch(&exit, "new") || wakeExitMatchesLaunch(&exit, "") {
		t.Fatal("accepted stale evidence")
	}
	if !wakeExitMatchesLaunch(&exit, "old") {
		t.Fatal("ignored matching evidence")
	}
}
