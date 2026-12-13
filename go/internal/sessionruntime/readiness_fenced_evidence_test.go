package sessionruntime

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestReadinessFencedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		hopeless bool
		step     bool
	}{
		{"stale", "new", false, false},
		{"matching", "old", true, false},
		{"unknown", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe workerstaging.WorkerProbe
			if err := json.Unmarshal([]byte(`{"holder":"free","pids":[],"startup":{"launch_id":"old","step":"checkout"},"exit":{"launch_id":"old","reason":"no space left on device"}}`), &probe); err != nil {
				t.Fatal(err)
			}
			probe.KeepLaunchEvidence(tc.id)
			got := verdict(&probe)
			if got.Hopeless != tc.hopeless || (got.Step != nil) != tc.step {
				t.Fatalf("verdict = %+v", got)
			}
		})
	}
}
