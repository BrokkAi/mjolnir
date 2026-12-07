// Port of the tests in mj-accounts/src/minimax_usage.rs.

package accounts

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// minimaxBody is the recorded response with its members edited by set.
func minimaxBodyWith(t *testing.T, fixture []byte, edit func(body jsonvalue.Object)) []byte {
	t.Helper()
	value, err := jsonvalue.Parse(fixture)
	if err != nil {
		t.Fatal(err)
	}
	body, ok := value.(jsonvalue.Object)
	if !ok {
		t.Fatal("the fixture is not an object")
	}
	edit(body)
	encoded, err := jsonvalue.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestMinimaxQuotaRealResponseWindowsAndErrors(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "src", "fixtures", "minimax-plan-remains.json"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseMinimaxWindows(fixture)
	if err != nil {
		t.Fatal(err)
	}
	report := minimaxProfileQuota("mcode-test", 0, parsed)
	windows := report.Windows
	if len(windows) != 2 {
		t.Fatalf("windows %+v", windows)
	}
	if windows[0].RemainingPercent == nil || *windows[0].RemainingPercent != 99 {
		t.Fatalf("5H remaining %v", windows[0].RemainingPercent)
	}
	if windows[0].DurationSeconds == nil || *windows[0].DurationSeconds != 18000 {
		t.Fatalf("5H duration %v", windows[0].DurationSeconds)
	}
	if windows[0].ResetsAtEpochSeconds == nil || *windows[0].ResetsAtEpochSeconds != 1796348427 {
		t.Fatalf("5H reset %v", windows[0].ResetsAtEpochSeconds)
	}
	if !windows[0].AppliesToModel("MiniMax-M3.1-Flash") {
		t.Fatal("the five-hour window applies to M3.1")
	}
	if !windows[0].AppliesToModel("MiniMax-M3") {
		t.Fatal("the five-hour window applies to M3")
	}
	if windows[0].AppliesToModel("MiniMax-M4") {
		t.Fatal("the five-hour window does not apply to M4")
	}
	if windows[0].AppliesToModel("m:minimax:MiniMax-M4:v:thinking") {
		t.Fatal("the five-hour window does not apply to M4 thinking")
	}
	if windows[1].DurationSeconds == nil || *windows[1].DurationSeconds != 604800 {
		t.Fatalf("week duration %v", windows[1].DurationSeconds)
	}
	if windows[1].RemainingPercent == nil || *windows[1].RemainingPercent != 99 {
		t.Fatalf("week remaining %v", windows[1].RemainingPercent)
	}
	if windows[1].ResetsAtEpochSeconds == nil || *windows[1].ResetsAtEpochSeconds != 1796926537 {
		t.Fatalf("week reset %v", windows[1].ResetsAtEpochSeconds)
	}
	if windows[1].ModelScope != nil {
		t.Fatalf("week scope %v", *windows[1].ModelScope)
	}
	unlimited := minimaxBodyWith(t, fixture, func(body jsonvalue.Object) {
		remains, _ := body.Get("model_remains")
		row := remains.([]any)[0].(jsonvalue.Object)
		row.Set("current_interval_status", int64(3))
	})
	if windows, err := parseMinimaxWindows(unlimited); err != nil || len(windows) != 1 {
		t.Fatalf("an unlimited window is left out: %+v, %v", windows, err)
	}
	rejected := minimaxBodyWith(t, fixture, func(body jsonvalue.Object) {
		base, _ := body.Get("base_resp")
		baseObject := base.(jsonvalue.Object)
		baseObject.Set("status_code", int64(1004))
	})
	if _, err := parseMinimaxWindows(rejected); err == nil {
		t.Fatal("a service error code is a quota error")
	}
	if _, err := parseMinimaxWindows([]byte(`{"base_resp":{"status_code":0}}`)); err == nil {
		t.Fatal("a body without model_remains is a quota error")
	}
}

// Rust: #[ignore = "requires an M Plan key and network"].
func TestMinimaxQuotaLive(t *testing.T) {
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip("requires an M Plan key and network")
	}
	key, ok := os.LookupEnv("MJ_MINIMAX_TEST_KEY")
	if !ok {
		t.Fatal("set MJ_MINIMAX_TEST_KEY to an M Plan API key")
	}
	windows, err := MinimaxUsageQuery(context.Background(), map[string]string{"MINIMAX_API_KEY": key})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", windows)
}
