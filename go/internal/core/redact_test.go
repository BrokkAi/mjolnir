// Port of the tests in mj-core/src/redact.rs.

package core

import (
	"reflect"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

func TestRedactionRemovesTokenRunsAndKeepsOrdinaryText(t *testing.T) {
	got := RedactDiagnosticSecrets("Bearer eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiIxMjM0In0.c2lnbmF0dXJl, key sk-proj-ABCDEFGHIJKLMNOPQRSTUVWX")
	if got != "Bearer [redacted], key [redacted]" {
		t.Fatalf("got %q", got)
	}
	ordinary := "2026-10-05T12:00:00Z WARN codex_login::auth: POST https://auth.openai.com/oauth/token returned 401"
	if got := RedactSecrets(ordinary); got != ordinary {
		t.Fatalf("got %q", got)
	}
}

func TestRedactStructuredCredentials(t *testing.T) {
	for input, want := range map[string]string{
		`AWS_SECRET_ACCESS_KEY=verysecret`:               `AWS_SECRET_ACCESS_KEY=[redacted:secret]`,
		`Authorization: Bearer opaque123456`:             `Authorization: Bearer [redacted:bearer]`,
		`Authorization: Bearer supersecret`:              `Authorization: Bearer [redacted:bearer]`,
		`Basic dXNlcjpwYXNz`:                             `Basic [redacted:basic]`,
		`Use basic authentication in docs`:               `Use basic authentication in docs`,
		`password==expected`:                             `password==expected`,
		`https://user:pass@host/path`:                    `https://user:[redacted:credential]@host/path`,
		`--token abcdefgh`:                               `--token [redacted:secret]`,
		`curl -u user:pass`:                              `curl -u user:[redacted:credential]`,
		`API_KEY="value"`:                                `API_KEY="[redacted:secret]"`,
		`--password=secret`:                              `--password=[redacted:secret]`,
		`--auth-token value`:                             `--auth-token [redacted:secret]`,
		`--user user:pass`:                               `--user user:[redacted:credential]`,
		`API_KEY=sk-abcdef012345678901234567890123`:      `API_KEY=[redacted:openai]`,
		`Bearer sk-abcdef012345678901234567890123`:       `Bearer [redacted:openai]`,
		`PASSWORD=false`:                                 `PASSWORD=false`,
		`TOKEN=call(x)`:                                  `TOKEN=call(x)`,
		`API_KEY=$MY_KEY`:                                `API_KEY=$MY_KEY`,
		`token = foo; password == "bar"; token_count=42`: `token = foo; password == "bar"; token_count=42`,
		`https://example.com/path?x=1`:                   `https://example.com/path?x=1`,
		`gh auth login --with-token`:                     `gh auth login --with-token`,
	} {
		if got := RedactSecrets(input); got != want {
			t.Errorf("%q => %q, want %q", input, got, want)
		}
	}
}

func TestRedactKnownCamelCaseCredentialKeys(t *testing.T) {
	for input, want := range map[string]string{
		`{"accessToken":"access-value"}`:                `{"accessToken":"[redacted:secret]"}`,
		`{"REFRESHTOKEN":"refresh-value"}`:              `{"REFRESHTOKEN":"[redacted:secret]"}`,
		`{"clientSecret":"client-value"}`:               `{"clientSecret":"[redacted:secret]"}`,
		`{"IdToKeN":"id-value"}`:                        `{"IdToKeN":"[redacted:secret]"}`,
		`{"refreshToken":true}`:                         `{"refreshToken":true}`,
		`{"refreshTokenCount":"keep","token_count":42}`: `{"refreshTokenCount":"keep","token_count":42}`,
	} {
		if got := RedactSecrets(input); got != want {
			t.Errorf("%q => %q, want %q", input, got, want)
		}
	}

	for _, key := range []string{"accessToken", "REFRESHTOKEN", "clientSecret", "idToken"} {
		got := RedactJSONValue(map[string]any{key: "opaque-value"}).(map[string]any)
		if got[key] != "[redacted:secret]" {
			t.Errorf("structured key %q => %v", key, got[key])
		}
	}
	for _, key := range []string{"refreshTokenCount", "token_count"} {
		got := RedactJSONValue(map[string]any{key: "keep"}).(map[string]any)
		if got[key] != "keep" {
			t.Errorf("overmatched structured key %q => %v", key, got[key])
		}
	}
}

func TestRedactQuotedCredentialValues(t *testing.T) {
	for input, want := range map[string]string{
		`output {"password":"abc(def)ghi"} done`:                  `output {"password":"[redacted:secret]"} done`,
		`{"api\u005fkey":"abc\"def\\ghi"}`:                        `{"api\u005fkey":"[redacted:secret]"}`,
		`PASSWORD="abc\"def(ghi)" next`:                           `PASSWORD="[redacted:secret]" next`,
		`--token "-secret"`:                                       `--token "[redacted:secret]"`,
		`--user "user:pass(word)"`:                                `--user "user:[redacted:credential]"`,
		`--token 'abc\'def(ghi)' next`:                            `--token '[redacted:secret]' next`,
		`{"token":"sk-abcdef012345678901234567890123-rest!tail"}`: `{"token":"[redacted:secret]"}`,
		`{"message":"ordinary (text)"}`:                           `{"message":"ordinary (text)"}`,
		`{"password":"a\/b\ud83d\ude00"}`:                         `{"password":"[redacted:secret]"}`,
		`{"password":"$money and more"}`:                          `{"password":"[redacted:secret]"}`,
		`{"token":"$ENV"}`:                                        `{"token":"$ENV"}`,
	} {
		if got := RedactSecrets(input); got != want {
			t.Errorf("%q => %q, want %q", input, got, want)
		}
	}
	for _, value := range []string{`abc(def)ghi`, `abc"def\ghi`, `sk-abcdef012345678901234567890123-rest!tail`} {
		got := RedactJSONValue(map[string]any{"password": value}).(map[string]any)["password"]
		if got != "[redacted:secret]" {
			t.Errorf("parsed value %q => %q", value, got)
		}
	}
}

func TestRedactExplicitCredentials(t *testing.T) {
	for input, want := range map[string]string{
		`Authorization: Bearer short`:         `Authorization: Bearer [redacted:bearer]`,
		`curl --user "$USER:examplepassword"`: `curl --user "$USER:[redacted:credential]"`,
		`--user=$USER:examplepassword`:        `--user=$USER:[redacted:credential]`,
		`https://$USER:examplepassword@host`:  `https://$USER:[redacted:credential]@host`,
		`-u $USER:$PASS`:                      `-u $USER:$PASS`,
		`--password=false`:                    `--password=[redacted:secret]`,
		`--password false`:                    `--password [redacted:secret]`,
	} {
		if got := RedactSecrets(input); got != want || RedactSecrets(got) != want {
			t.Errorf("%q => %q, want stable %q", input, got, want)
		}
	}
	for _, key := range []string{"Authorization", "proxy-authorization"} {
		const header = "Bearer exampleopaquetoken"
		got := RedactJSONValue(map[string]any{key: header}).(map[string]any)
		if got[key] != "[redacted:secret]" {
			t.Errorf("parsed header: %v", got)
		}
		text := `stdout {"` + key + `":"` + header + `"}`
		if got := RedactSecrets(text); got != `stdout {"`+key+`":"[redacted:secret]"}` {
			t.Errorf("embedded header: %q", got)
		}
	}
	if got := RedactCommandArgs([]string{"--user", "$USER:examplepassword"}); got[1] != "$USER:[redacted:credential]" {
		t.Errorf("argv username: %q", got)
	}
}

func TestRedactClientSecretAndOAuthFlags(t *testing.T) {
	for input, want := range map[string]string{
		`--client-secret opaque-client-secret`: `--client-secret [redacted:secret]`,
		`--client-secret=opaque-client-secret`: `--client-secret=[redacted:secret]`,
		`--refresh-token opaque-refresh-token`: `--refresh-token [redacted:secret]`,
		`--id-token opaque-id-token`:           `--id-token [redacted:secret]`,
	} {
		if got := RedactSecrets(input); got != want {
			t.Errorf("%q => %q, want %q", input, got, want)
		}
	}

	for _, test := range []struct {
		input, want []string
	}{
		{[]string{"tool", "--client-secret", "opaque client secret"}, []string{"tool", "--client-secret", "[redacted:secret]"}},
		{[]string{"tool", "--client-secret=opaque-client-secret"}, []string{"tool", "--client-secret=[redacted:secret]"}},
		{[]string{"tool", "--refresh-token", "opaque-refresh-token", "--id-token", "opaque-id-token"}, []string{"tool", "--refresh-token", "[redacted:secret]", "--id-token", "[redacted:secret]"}},
	} {
		if got := RedactCommandArgs(test.input); !reflect.DeepEqual(got, test.want) {
			t.Errorf("argv %q => %q, want %q", test.input, got, test.want)
		}
	}
}

func TestRedactCredentialHeaderForms(t *testing.T) {
	const secret = "1234567890abcdef1234567890abcdef"
	for input, want := range map[string]string{
		`curl -H 'X-API-Key: ` + secret + `'`: `curl -H 'X-API-Key: [redacted:secret]'`,
		`X-API-Key: ` + secret:                `X-API-Key: [redacted:secret]`,
		`Authorization: ` + secret:            `Authorization: [redacted:secret]`,
		`Proxy-Authorization: ` + secret:      `Proxy-Authorization: [redacted:secret]`,
		`X-Request-ID: ` + secret:             `X-Request-ID: ` + secret,
	} {
		if got := RedactSecrets(input); got != want {
			t.Errorf("%q => %q, want %q", input, got, want)
		}
	}

	input := []string{"curl", "-H", "X-API-Key: " + secret, "-H", "X-Request-ID: " + secret}
	want := []string{"curl", "-H", "X-API-Key: [redacted:secret]", "-H", "X-Request-ID: " + secret}
	if got := RedactCommandArgs(input); !reflect.DeepEqual(got, want) {
		t.Errorf("argv %q => %q, want %q", input, got, want)
	}
}

func TestRedactAuthorizationHeaderValuesToBoundary(t *testing.T) {
	const value = "Token opaquecredential"
	for input, want := range map[string]string{
		`Authorization: ` + value:                                                 `Authorization: [redacted:secret]`,
		`Proxy-Authorization: ` + value:                                           `Proxy-Authorization: [redacted:secret]`,
		`Authorization: [redacted:secret] opaquecredential`:                       `Authorization: [redacted:secret]`,
		`Authorization: Bearer opaquecredential`:                                  `Authorization: Bearer [redacted:bearer]`,
		`Proxy-Authorization: Basic opaquecredential`:                             `Proxy-Authorization: Basic [redacted:basic]`,
		`curl -H 'Authorization: ` + value + `' --next keep-this-arg`:             `curl -H 'Authorization: [redacted:secret]' --next keep-this-arg`,
		`curl -H 'Proxy-Authorization: ` + value + `' --next keep-this-arg`:       `curl -H 'Proxy-Authorization: [redacted:secret]' --next keep-this-arg`,
		`curl https://example.org -H 'Authorization: ` + value + `'`:              `curl https://example.org -H 'Authorization: [redacted:secret]'`,
		`curl -H 'Accept: application/json' -H 'X-API-Key: opaquecredential'`:     `curl -H 'Accept: application/json' -H 'X-API-Key: [redacted:secret]'`,
		`curl -H 'Authorization: ` + value + `' -H 'X-API-Key: opaquecredential'`: `curl -H 'Authorization: [redacted:secret]' -H 'X-API-Key: [redacted:secret]'`,
	} {
		got := RedactSecrets(input)
		if got != want {
			t.Errorf("RedactSecrets(%q) = %q, want %q", input, got, want)
		}
		if repeated := RedactSecrets(got); repeated != want {
			t.Errorf("repeated RedactSecrets(%q) = %q, want %q", input, repeated, want)
		}
	}

	input := []string{"curl", "-H", "Proxy-Authorization: " + value, "--next", "keep-this-arg"}
	want := []string{"curl", "-H", "Proxy-Authorization: [redacted:secret]", "--next", "keep-this-arg"}
	if got := RedactCommandArgs(input); !reflect.DeepEqual(got, want) {
		t.Errorf("RedactCommandArgs(%q) = %q, want %q", input, got, want)
	}
}

func TestRedactCredentialStringsResemblingScalars(t *testing.T) {
	for _, value := range []string{"true", "FALSE", "0", "1", "null", "nil", "none"} {
		for input, want := range map[string]string{
			`{"password":"` + value + `"}`: `{"password":"[redacted:secret]"}`,
			`--password "` + value + `"`:   `--password "[redacted:secret]"`,
			`TOKEN='` + value + `'`:        `TOKEN='[redacted:secret]'`,
		} {
			if got := RedactSecrets(input); got != want {
				t.Errorf("%q => %q, want %q", input, got, want)
			}
		}
		if got := RedactCommandArgs([]string{"--password", value}); got[1] != "[redacted:secret]" {
			t.Errorf("argv password %q => %q", value, got[1])
		}
	}
	input := `{"password":false,"secret":null,"token":1}`
	if got := RedactSecrets(input); got != input {
		t.Errorf("non-string values changed to %q", got)
	}
}

func TestRedactEmbeddedCredentialArrays(t *testing.T) {
	input := `prefix {"password": ["first secret", ["second\/secret", "$ENV"], {"message":"ordinary", "token":"other secret"}], "message": "keep"} suffix`
	want := `prefix {"password": ["[redacted:secret]",["[redacted:secret]","$ENV"],{"message":"ordinary","token":"[redacted:secret]"}], "message": "keep"} suffix`
	if got := RedactSecrets(input); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	pure := `{"token":["abc(def)","abc\"def"]}`
	if got, want := RedactSecrets(pure), `{"token":["[redacted:secret]","[redacted:secret]"]}`; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRedactCommandArgs(t *testing.T) {
	input := []string{"tool", "--password", "secret with spaces", "--token=abc def", "API_KEY=abc def", "-u", "user:pass with spaces", "--user=user:pass word", "--token", "$ENV", "ordinary"}
	original := append([]string(nil), input...)
	want := []string{"tool", "--password", "[redacted:secret]", "--token=[redacted:secret]", "API_KEY=[redacted:secret]", "-u", "user:[redacted:credential]", "--user=user:[redacted:credential]", "--token", "$ENV", "ordinary"}
	if got := RedactCommandArgs(input); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	if !reflect.DeepEqual(input, original) {
		t.Fatalf("input mutated: %#v", input)
	}
}

func TestRedactCommandArraysInJSON(t *testing.T) {
	args := []any{"tool", "--password", "first second"}
	want := []any{"tool", "--password", "[redacted:secret]"}
	for _, key := range []string{"cmd", "command", "argv"} {
		got := RedactJSONValue(map[string]any{key: args}).(map[string]any)[key]
		if !reflect.DeepEqual(got, want) {
			t.Errorf("map %s: %#v", key, got)
		}
		object := RedactJSONValue(jsonvalue.Object{{Key: key, Value: args}}).(jsonvalue.Object)
		if !reflect.DeepEqual(object[0].Value, want) {
			t.Errorf("object %s: %#v", key, object[0].Value)
		}
		input := `stdout {"` + key + `":["tool","--password","first second"]}`
		expected := `stdout {"` + key + `":["tool","--password","[redacted:secret]"]}`
		if got := RedactSecrets(input); got != expected {
			t.Errorf("text %s: %q", key, got)
		}
	}
	if !reflect.DeepEqual(args, []any{"tool", "--password", "first second"}) {
		t.Fatalf("input mutated: %#v", args)
	}
}
