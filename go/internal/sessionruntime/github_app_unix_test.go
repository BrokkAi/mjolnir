// The `#[cfg(unix)]` test of mj-session-runtime/src/github_app.rs.

//go:build unix

package sessionruntime

import (
	"strings"
	"testing"
)

func TestPrivateKeyPermissionsRequireDaemonOwnershipAndPrivateMode(t *testing.T) {
	const path = "/var/lib/mj/github-app.pem"
	if err := validatePrivateKeyMetadata(path, 1000, 0o100600, 1000); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct{ uid, mode uint32 }{{1000, 0o100640}, {1001, 0o100600}} {
		err := validatePrivateKeyMetadata(path, test.uid, test.mode, 1000)
		if err == nil {
			t.Fatalf("uid %d mode %o was accepted", test.uid, test.mode)
		}
		if !strings.Contains(err.Error(), path) {
			t.Fatal(err)
		}
		if !strings.Contains(err.Error(), "chmod 600") {
			t.Fatal(err)
		}
	}
}
