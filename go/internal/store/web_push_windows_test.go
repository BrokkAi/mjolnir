//go:build windows

package store

import (
	"errors"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func TestVapidLoadSecuresTheReadHandle(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	first, err := VapidLoad()
	if err != nil {
		t.Fatal(err)
	}
	path := core.CurrentDataLayout().WebPushVAPID()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	setACL := func(entries string) {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString("D:P" + entries + "(A;;FA;;;" + user.User.Sid.String() + ")")
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
			nil, nil, acl, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Deny FILE_READ_DATA only. A separate metadata handle could repair
	// the ACL first and make a later read succeed.
	setACL("(D;;0x1;;;WD)")
	if _, err := VapidLoad(); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("expected read access denied, got %v", err)
	}

	setACL("(A;;FR;;;WD)")
	loaded, err := VapidLoad()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Public() != first.Public() {
		t.Fatal("ACL repair rotated the VAPID key")
	}
	if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
		t.Fatal(err)
	}
}
