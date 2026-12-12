package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
)

// The desktop app runs `mj update --json` and reads the one line it prints.
// The fixture holds a line per outcome, and the app's own test
// (desktop/test/updates.test.ts) reads the same file, so the two sides cannot
// drift apart unnoticed.
func TestUpdateReportsAreTheLinesTheDesktopAppReads(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "..", "..", "desktop", "test", "fixtures", "mj-update-reports.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var printed []string
	for _, outcome := range []controller.UpdateOutcome{
		controller.UpdateOutcomeUpToDate{},
		controller.UpdateOutcomeUpdated{Latest: "3.5.0"},
		controller.UpdateOutcomeManual{Latest: "3.5.0", Command: "npx -y @brokkai/mjolnir@latest"},
		controller.UpdateOutcomeDevelopmentBuild{},
	} {
		body, err := json.Marshal(updateReportOf(outcome, "3.4.0"))
		if err != nil {
			t.Fatal(err)
		}
		printed = append(printed, string(body))
	}
	if got := strings.Join(printed, "\n") + "\n"; got != string(fixture) {
		t.Fatalf("mj update --json prints:\n%s\nthe desktop app's fixture holds:\n%s", got, fixture)
	}
}
