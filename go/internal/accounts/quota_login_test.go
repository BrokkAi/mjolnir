package accounts

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Fixtures only: no real login, token or address appears here.

type quotaLoginFixture struct {
	name  string
	group string // logins in one group must share a cache key; groups must differ
	body  any    // a string is written as is; nil removes the file
}

// quotaLoginKeys writes each login over one home and profile, as a sign-in
// would, and checks the cache key the request gets.
func quotaLoginKeys(t *testing.T, kind core.HarnessKind, logins []quotaLoginFixture) {
	t.Helper()
	home := t.TempDir()
	profile := core.HarnessProfile{Enabled: true, Kind: kind, Home: home}
	marker := core.HarnessAuthenticationMarker(kind, home)
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	keys, firstOfKey := map[string]string{}, map[string]string{}
	for _, login := range logins {
		body, isText := login.body.(string)
		if !isText && login.body != nil {
			encoded, err := json.Marshal(login.body)
			if err != nil {
				t.Fatal(err)
			}
			body = string(encoded)
		}
		if login.body == nil {
			_ = os.Remove(marker)
		} else if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		request := QuotaRefreshRequestForProfile("profile", &profile, home)
		key := request.CacheIdentity()
		if want, seen := keys[login.group]; seen && want != key {
			t.Errorf("%s: want the key of group %q", login.name, login.group)
		}
		keys[login.group] = key
		if other, seen := firstOfKey[key]; seen && other != login.group {
			t.Errorf("%s: group %q shares a key with group %q", login.name, login.group, other)
		}
		firstOfKey[key] = login.group
	}
}

func quotaLoginJWT(claims map[string]any) string {
	payload, _ := json.Marshal(claims)
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".c2ln"
}

func TestCodexQuotaKeyFollowsTheChatGPTAccountNotTheTokens(t *testing.T) {
	jwt := func(id string) string {
		return quotaLoginJWT(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": id}})
	}
	chatGPT := func(tokens map[string]any) any { return map[string]any{"auth_mode": "chatgpt", "tokens": tokens} }
	member := func(account, userID, sub, email string) string {
		return quotaLoginJWT(map[string]any{
			"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account, "chatgpt_user_id": userID},
			"sub":                         sub, "email": email,
		})
	}
	quotaLoginKeys(t, core.HarnessKindCodex, []quotaLoginFixture{
		{"account A", "A", chatGPT(map[string]any{"account_id": "acct-A", "access_token": "1"})},
		{"rotated tokens", "A", chatGPT(map[string]any{"account_id": "acct-A", "access_token": "2", "refresh_token": "3"})},
		{"ID token claim", "A", chatGPT(map[string]any{"id_token": jwt("acct-A")})},
		{"access token claim", "A", chatGPT(map[string]any{"access_token": jwt("acct-A")})},
		{"blank account_id", "A", chatGPT(map[string]any{"account_id": " ", "id_token": jwt("acct-A")})},
		{"malformed ID token", "A", chatGPT(map[string]any{"id_token": "a.b", "access_token": jwt("acct-A")})},
		{"account_id over claim", "A", chatGPT(map[string]any{"account_id": "acct-A", "id_token": jwt("acct-B")})},
		{"ID token over access token", "A", chatGPT(map[string]any{"id_token": jwt("acct-A"), "access_token": jwt("acct-B")})},
		{"account B", "B", chatGPT(map[string]any{"account_id": "acct-B"})},
		{"IDs are case sensitive", "C", chatGPT(map[string]any{"account_id": "ACCT-A"})},
		// Workspace members can have independent allowances.
		{"member by user ID", "A/u1", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "u1", "s1", "one@example.invalid")})},
		{"user ID from the access token", "A/u1", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "", "s9", "x@example.invalid"), "access_token": member("", "u1", "s8", "")})},
		{"account from a claim, rotated tokens", "A/u1", chatGPT(map[string]any{"id_token": member("acct-A", "u1", "", ""), "access_token": "2", "refresh_token": "3"})},
		{"ID token user over access token user", "A/u1", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "u1", "other", ""), "access_token": member("", "u2", "", "")})},
		{"other user ID", "A/u2", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "u2", "s1", "one@example.invalid")})},
		{"member by sub", "A/s1", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "", "s1", "one@example.invalid")})},
		{"sub from the access token", "A/s1", chatGPT(map[string]any{"account_id": "acct-A", "access_token": member("", "", "s1", "")})},
		{"ID token sub over access token sub", "A/s1", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "", "s1", ""), "access_token": member("", "", "s2", "")})},
		{"other sub", "A/s2", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "", "s2", "")})},
		{"member by email", "A/e1", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "", "", " One@Example.INVALID ")})},
		{"same email, other case", "A/e1", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "", "", "one@example.invalid")})},
		{"other email", "A/e2", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "", "", "two@example.invalid")})},
		{"malformed email", "A", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "", "", "nonsense")})},
		{"user ID is case sensitive", "A/U1", chatGPT(map[string]any{"account_id": "acct-A", "id_token": member("", "U1", "", "")})},
		{"same member, other workspace", "B/u1", chatGPT(map[string]any{"account_id": "acct-B", "id_token": member("", "u1", "", "")})},
		// A user ID alone keeps its own scope; sub or email alone cannot.
		{"user ID without a workspace", "user u1", chatGPT(map[string]any{"id_token": member("", "u1", "s1", "one@example.invalid")})},
		{"same user ID from the access token", "user u1", chatGPT(map[string]any{"access_token": member("", "u1", "", "")})},
		{"other user ID without a workspace", "user u2", chatGPT(map[string]any{"id_token": member("", "u2", "", "")})},
		{"user ID equal to an account ID", "user acct-A", chatGPT(map[string]any{"id_token": member("", "acct-A", "", "")})},
		{"no tokens", "unknown", chatGPT(map[string]any{})},
		{"sub only", "unknown", chatGPT(map[string]any{"id_token": quotaLoginJWT(map[string]any{"sub": "u"})})},
		{"email only", "unknown", chatGPT(map[string]any{"id_token": member("", "", "", "one@example.invalid")})},
		{"blank claim", "unknown", chatGPT(map[string]any{"id_token": jwt("")})},
		{"unsigned token", "unknown", chatGPT(map[string]any{"id_token": strings.TrimSuffix(jwt("acct-A"), "c2ln")})},
		{"malformed header", "unknown", chatGPT(map[string]any{"id_token": "!" + jwt("acct-A")})},
		{"malformed signature", "unknown", chatGPT(map[string]any{"id_token": jwt("acct-A") + "!"})},
		{"API key login", "unknown", map[string]any{"auth_mode": "apikey", "tokens": map[string]any{"account_id": "acct-A"}}},
		{"no file", "unknown", nil},
		{"unreadable", "unreadable", "{"},
		{"empty", "unreadable", ""},
		{"not an object", "unreadable", "[]"},
		{"account A again", "A", chatGPT(map[string]any{"account_id": "acct-A"})},
	})
}

func TestAntigravityQuotaKeyFollowsTheNormalizedEmail(t *testing.T) {
	legacy := func(email string) string { return quotaLoginJWT(map[string]any{"email": email}) }
	quotaLoginKeys(t, core.HarnessKindAntigravity, []quotaLoginFixture{
		{"stored email", "A", map[string]any{"id_token_email": "Person@Example.INVALID", "token": map[string]any{"access_token": "1"}}},
		{"rotated tokens", "A", map[string]any{"id_token_email": "person@example.invalid", "token": map[string]any{"access_token": "2"}}},
		{"padded email", "A", map[string]any{"id_token_email": "  person@example.invalid\n"}},
		{"legacy ID token", "A", map[string]any{"id_token": legacy("PERSON@example.invalid")}},
		{"blank email, legacy token", "A", map[string]any{"id_token_email": " ", "id_token": legacy("person@example.invalid")}},
		{"email over legacy token", "A", map[string]any{"id_token_email": "person@example.invalid", "id_token": legacy("b@example.invalid")}},
		{"other email", "B", map[string]any{"id_token_email": "b@example.invalid"}},
		{"no identity", "unknown", map[string]any{"auth_method": "oauth", "token": map[string]any{"access_token": "1"}}},
		{"no domain", "unknown", map[string]any{"id_token_email": "person@"}},
		{"two at signs", "unknown", map[string]any{"id_token_email": "a@b@example.invalid"}},
		{"space in email", "unknown", map[string]any{"id_token_email": "per son@example.invalid"}},
		{"malformed email, good legacy", "unknown", map[string]any{"id_token_email": "nonsense", "id_token": legacy("person@example.invalid")}},
		{"legacy token without email", "unknown", map[string]any{"id_token": quotaLoginJWT(map[string]any{"sub": "u"})}},
		{"non-string email", "unknown", map[string]any{"id_token_email": 7}},
		{"unreadable", "unreadable", "not json"},
		// A removed login is neither the unidentified account nor unreadable.
		{"signed out", "signed out", nil},
		{"signed out again", "signed out", nil},
		{"email A again", "A", map[string]any{"id_token_email": "person@example.invalid"}},
	})
}

func TestQuotaKeyIgnoresTheLoginForOtherHarnessesAndCodexSources(t *testing.T) {
	login := map[string]any{"tokens": map[string]any{"account_id": "acct-A"}, "id_token_email": "a@example.invalid"}
	other := map[string]any{"tokens": map[string]any{"account_id": "acct-B"}, "id_token_email": "b@example.invalid"}
	for _, kind := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindGrok, core.HarnessKindKimi, core.HarnessKindMuse, core.HarnessKindMcode} {
		quotaLoginKeys(t, kind, []quotaLoginFixture{{"A", "same", login}, {"B", "same", other}, {"none", "same", nil}})
	}
	// A provider-backed Codex profile measures that provider's key, not the login.
	home := t.TempDir()
	provider := quotaZaiProfile(t, home, "https://example.invalid/v1")
	marker := core.HarnessAuthenticationMarker(core.HarnessKindCodex, home)
	var keys []string
	for _, body := range []string{`{"tokens":{"account_id":"acct-A"}}`, `{"tokens":{"account_id":"acct-B"}}`} {
		if err := os.WriteFile(marker, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		request := QuotaRefreshRequestForProfile("custom", &provider, home)
		keys = append(keys, request.CacheIdentity())
	}
	if keys[0] != keys[1] {
		t.Fatal("a provider source must not key on the ChatGPT login")
	}
}
