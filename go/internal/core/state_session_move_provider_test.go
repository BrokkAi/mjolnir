package core

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestMoveSessionRequestExpectedProviderWire(t *testing.T) {
	base := `{"preparation":{"selection":{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null},"source_profile_id":"p","source_target_template_id":"t","cross_harness":false,"active":false,"queued_commands":[],"fingerprint":"f","operation_id":"op"},"queue":null,"acknowledge_interruption":false`
	for _, tc := range []struct {
		name, suffix string
		want         QuotaProvider
	}{
		{"legacy", `}`, nil},
		{"null", `,"expected_provider":null}`, nil},
		{"built-in", `,"expected_provider":"OpenAI"}`, QuotaProviderOpenAI{}},
		{"other", `,"expected_provider":{"Other":"proxy.example"}}`, QuotaProviderOther{Value: "proxy.example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request MoveSessionRequest
			if err := json.Unmarshal([]byte(base+tc.suffix), &request); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(request.ExpectedProvider, tc.want) {
				t.Fatalf("provider = %#v, want %#v", request.ExpectedProvider, tc.want)
			}
			encoded, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == nil && strings.Contains(string(encoded), "expected_provider") {
				t.Fatalf("legacy request gained provider field: %s", encoded)
			}
			var decoded MoveSessionRequest
			if err := json.Unmarshal(encoded, &decoded); err != nil || !reflect.DeepEqual(decoded.ExpectedProvider, tc.want) {
				t.Fatalf("round trip = %#v, %v", decoded.ExpectedProvider, err)
			}
		})
	}
	for _, suffix := range []string{`,"expected_provider":"unknown"}`, `,"unknown":true}`, `,"expected_provider":{"Other":42}}`} {
		var request MoveSessionRequest
		if err := json.Unmarshal([]byte(base+suffix), &request); err == nil {
			t.Fatalf("accepted %s", suffix)
		}
	}
}
