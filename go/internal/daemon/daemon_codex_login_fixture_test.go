package daemon

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// codexLoginFile is a Codex ChatGPT `auth.json` whose access token is a JWT
// carrying tag and expiring at expiresAtMs (to the second), holding
// refreshToken: "" is a session's copy, which carries none (#1874). The same
// arguments write the same file.
func codexLoginFile(t *testing.T, tag string, expiresAtMs int64, refreshToken string) []byte {
	t.Helper()
	segment := func(value any) string {
		encoded, err := jsonvalue.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(encoded)
	}
	accessToken := segment(jsonvalue.Object{{Key: "alg", Value: "RS256"}, {Key: "typ", Value: "JWT"}}) + "." +
		segment(jsonvalue.Object{{Key: "exp", Value: expiresAtMs / 1000}, {Key: "sub", Value: tag}}) + ".signature-is-never-checked"
	body, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "auth_mode", Value: "chatgpt"},
		{Key: "tokens", Value: jsonvalue.Object{
			{Key: "access_token", Value: accessToken},
			{Key: "refresh_token", Value: refreshToken},
			{Key: "id_token", Value: "id"},
			{Key: "account_id", Value: "account"},
		}},
		{Key: "last_refresh", Value: core.FormatChronoRFC3339(time.UnixMilli(expiresAtMs).Add(-time.Hour).UTC())},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}
