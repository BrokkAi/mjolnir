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

func TestRecoverCredentialWithoutWriteDAC(t *testing.T) {
	// OWNER RIGHTS suppresses the owner's implicit WRITE_DAC. Both masks
	// grant DELETE and differ only in FILE_READ_DATA.
	for _, access := range []struct {
		name, mask string
		readable   bool
	}{
		{"Readable", "0x130089", true},
		{"Unreadable", "0x130088", false},
	} {
		sd, err := windows.SecurityDescriptorFromString("D:P(A;;" + access.mask + ";;;OW)")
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
			t.Run(tc.name+"/"+access.name, func(t *testing.T) {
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
				applied, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
					windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
				if err != nil || applied == nil {
					t.Fatalf("get credential security descriptor: %v", err)
				}
				t.Logf("credential before recovery: %s", applied.String())

				// os.ReadFile uses backup semantics, which can bypass the DACL
				// when the test process has SeBackupPrivilege enabled.
				raw, err := core.ReadSharedFile(path)
				if access.readable {
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(raw, old) {
						t.Fatal("read before recovery returned different bytes")
					}
				} else if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
					t.Fatalf("read before recovery = %v, want access denied", err)
				}
				if _, err := core.ReadOwnerOnlyFile(path); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
					t.Fatalf("owner-only read before recovery = %v, want access denied", err)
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
				again, err := tc.load(path)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(again, got) {
					t.Fatal("second load changed the recovered credential")
				}
			})
		}
	}
}
