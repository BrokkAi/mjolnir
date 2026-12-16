package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUsageRollupEmptyCollectionsAreNotNull(t *testing.T) {
	for _, value := range []any{UsageRollupReport{}, UsageRollupSession{}, UsageRollupModel{}} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		for _, field := range []string{`"totals":null`, `"sessions":null`, `"by_model":null`, `"exclusions":null`} {
			if strings.Contains(text, field) {
				t.Fatalf("%T: %s", value, text)
			}
		}
	}
}
