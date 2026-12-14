package core

import (
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

func TestHistoryFiltersNormalizePlatformPathsAndDayBounds(t *testing.T) {
	for input, want := range map[string]string{
		`/home/me/CaseSensitive/../CaseSensitive/`: `/home/me/CaseSensitive`,
		`c:\work\repo\`:           `C:/work/repo`,
		`C:\work\scratch\..\repo`: `C:/work/repo`,
		`c:/a/./b/../c/`:          `C:/a/c`,
		`C:\..\..\repo`:           `C:/repo`,
		`D:/one/./two//`:          `D:/one/two`,
	} {
		if got := NormalizeProjectPath(input); got != want {
			t.Errorf("NormalizeProjectPath(%q) = %q, want %q", input, got, want)
		}
	}
	if got := ProjectBasename(`c:\work\Repo\`); got != "Repo" {
		t.Fatalf("ProjectBasename = %q", got)
	}
	for _, root := range []string{"C:/", "/"} {
		if got := ProjectBasename(root); got != "" {
			t.Errorf("ProjectBasename(%q) = %q", root, got)
		}
	}
	lower, err := ParseHistoryTimeBound("2026-12-14", false)
	if err != nil || lower.Format(time.RFC3339Nano) != "2026-12-14T00:00:00Z" {
		t.Fatalf("lower = %s, %v", lower.Format(time.RFC3339Nano), err)
	}
	upper, err := ParseHistoryTimeBound("2026-12-14", true)
	if err != nil || upper.Format(time.RFC3339Nano) != "2026-12-14T23:59:59.999999999Z" {
		t.Fatalf("upper = %s, %v", upper.Format(time.RFC3339Nano), err)
	}
	offset, err := ParseHistoryTimeBound("2026-12-14T10:11:12.123456789+02:30", false)
	if err != nil || offset.Format(time.RFC3339Nano) != "2026-12-14T10:11:12.123456789+02:30" {
		t.Fatalf("offset = %s, %v", offset.Format(time.RFC3339Nano), err)
	}
}

func TestRedactJSONValueRedactsKeysWithoutChangingShape(t *testing.T) {
	secret := "sk-abcdef012345678901234567890123"
	input := jsonvalue.Object{
		{Key: secret, Value: []any{secret, int64(7), true, nil}},
		{Key: "ordinary", Value: map[string]any{"nested": secret}},
	}
	got := RedactJSONValue(input).(jsonvalue.Object)
	if got[0].Key != "[redacted:openai]" {
		t.Fatalf("key = %q", got[0].Key)
	}
	values := got[0].Value.([]any)
	if values[0] != "[redacted:openai]" || values[1] != int64(7) || values[2] != true || values[3] != nil {
		t.Fatalf("values = %#v", values)
	}
	nested := got[1].Value.(map[string]any)
	if nested["nested"] != "[redacted:openai]" {
		t.Fatalf("nested = %#v", nested)
	}
}

func TestRedactJSONCredentialValues(t *testing.T) {
	input := map[string]any{"password": "hunter2", "db_password": "p@ss(word)123", "nested": map[string]any{"api_key": "opaque-secret-value", "api-key": []any{"secret-one", "$ENV", false}}, "token": "sk-abcdefghijklmnopqrstuvwxyz123456", "safe": map[string]any{"password": false, "api_key": "$ENV"}}
	got := RedactJSONValue(input).(map[string]any)
	if got["password"] != "[redacted:secret]" || got["db_password"] != "[redacted:secret]" {
		t.Fatalf("password: %#v", got)
	}
	nested := got["nested"].(map[string]any)
	if nested["api_key"] != "[redacted:secret]" {
		t.Fatalf("nested: %#v", got)
	}
	array := nested["api-key"].([]any)
	if array[0] != "[redacted:secret]" || array[1] != "$ENV" || array[2] != false {
		t.Fatalf("array: %#v", array)
	}
	if got["token"] == input["token"] {
		t.Fatalf("token leaked: %#v", got)
	}
	safe := got["safe"].(map[string]any)
	if safe["password"] != false || safe["api_key"] != "$ENV" {
		t.Fatalf("safe: %#v", safe)
	}
}
