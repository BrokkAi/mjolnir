package server

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestRecoverUnreadableCredentialWithoutWriteDAC(t *testing.T) {
	// OWNER RIGHTS suppresses the owner's implicit WRITE_DAC. Grant DELETE
	// and all of FILE_GENERIC_READ except FILE_READ_DATA.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;0x130088;;;OW)")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		size int
		load func(string) ([]byte, error)
	}{
		{"APIToken", 2 * apiTokenBytes, func(path string) ([]byte, error) {
			token, err := LoadOrCreateAPIToken(path)
			return []byte(token), err
		}},
		{"CookieKey", targets.CookieKeyBytes, targets.LoadOrCreateCookieKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "credential")
			old := bytes.Repeat([]byte("a"), tc.size)
			if err := core.AtomicWrite(path, old); err != nil {
				t.Fatal(err)
			}
			if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
				nil, nil, acl, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.ReadFile(path); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Fatalf("read before recovery = %v, want access denied", err)
			}
			if err := core.RestrictExistingPrivateFile(path); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Fatalf("restrict before recovery = %v, want access denied", err)
			}

			got, err := tc.load(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.size || bytes.Equal(got, old) {
				t.Fatalf("expected a fresh %d-byte credential", tc.size)
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(saved, got) {
				t.Fatal("persisted credential differs from returned value")
			}
			if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
}
