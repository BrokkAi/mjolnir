package anvilclient

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestGrokStoreRotationUnderOrdinaryDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	mode, issuer := "oidc", grokIssuer
	for _, key := range []string{"old-token", "new-token"} {
		entry := grokAuthEntry{key: key, authMode: &mode, oidcIssuer: &issuer}
		if err := writeGrokStore(path, grokAuthStore{{Key: issuer, Value: entry.value()}}); err != nil {
			t.Fatal(err)
		}
		if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
			t.Fatal(err)
		}
		store, err := readGrokStore(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, got, ok := selectGrokEntry(store); !ok || got.key != key {
			t.Fatalf("rotated key = %q, want %q", got.key, key)
		}
	}
}
