// Port of the tests in mj-core/src/redact.rs.

package core

import "testing"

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
