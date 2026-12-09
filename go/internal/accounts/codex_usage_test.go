// Port of the tests in mj-accounts/src/codex_usage.rs that run on every
// platform.

package accounts

import (
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func codexAccountJSON(t *testing.T, text string) any {
	t.Helper()
	value, err := jsonvalue.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestSharedLoginsHashToOneIdentityWithoutStoringTheRawID(t *testing.T) {
	first := codexAccountJSON(t, `{"account": {"type": "chatgpt", "accountId": "acct-123"}}`)
	// A second profile on the same login sees the same stable id, so the
	// two reports coalesce onto one physical account.
	second := codexAccountJSON(t, `{"account": {"type": "chatgpt", "accountId": "acct-123"}}`)
	if !reflect.DeepEqual(accountIdentityHash(first), accountIdentityHash(second)) {
		t.Fatal("one login hashed to two identities")
	}
	byEmail := codexAccountJSON(t, `{"account": {"type": "chatgpt", "email": "owner@example.com"}}`)
	hash := accountIdentityHash(byEmail)
	if hash == nil {
		t.Fatal("email identifies the account")
	}
	if want := wiretypes.HashAccountIdentity(core.HarnessKindCodex, "owner@example.com"); *hash != want {
		t.Fatalf("hash = %s, want %s", *hash, want)
	}
	if strings.Contains(*hash, "owner@example.com") {
		t.Fatalf("hash %q keeps the raw identifier", *hash)
	}
	// Field precedence: a stable account id wins over the email.
	both := codexAccountJSON(t, `{"account": {
		"type": "chatgpt", "accountId": "acct-123", "email": "owner@example.com"
	}}`)
	if !reflect.DeepEqual(accountIdentityHash(both), accountIdentityHash(first)) {
		t.Fatal("the email won over the account id")
	}
	if reflect.DeepEqual(accountIdentityHash(first), accountIdentityHash(codexAccountJSON(t, `{"account": {"type": "chatgpt", "accountId": "acct-456"}}`))) {
		t.Fatal("two accounts hashed alike")
	}
	// No usable identifier: no hash, never a fabricated one.
	if got := accountIdentityHash(codexAccountJSON(t, `{"account": {"type": "chatgpt", "email": "  "}}`)); got != nil {
		t.Fatalf("blank email hashed to %s", *got)
	}
	if got := accountIdentityHash(codexAccountJSON(t, `{"account": {"type": "chatgpt"}}`)); got != nil {
		t.Fatalf("no identifier hashed to %s", *got)
	}
}
