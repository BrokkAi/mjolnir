// The `#[cfg(unix)]` test of mj-session-runtime/src/github_app.rs.

//go:build unix

package sessionruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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

func TestGithubTokenSyncUnixPath(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	fileDir, dangling, directory, loop := t.TempDir(), t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "loop")
	file := filepath.Join(fileDir, "gh")
	if err := os.WriteFile(file, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(dangling, "gh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, "gh"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}

	nested, repair := danglingGithubParent(t)
	first, second := t.TempDir(), t.TempDir()
	core.InstallFakeCommand(first, "gh", `/bin/rm "$PATH_FIRST_GH" || exit 2
echo 'no oauth token found for github.com' >&2
exit 1`)
	t.Setenv("PATH_FIRST_GH", filepath.Join(first, "gh"))
	core.InstallFakeCommand(second, "gh", `echo 'could not find key "user"' >&2; exit 1`)
	for _, tc := range []struct {
		name, path string
		wantError  bool
	}{
		{"not a directory", file, false},
		{"non-executable", fileDir, true},
		{"dangling symlink", dangling, true},
		{"dangling parent", nested, true},
		{"directory named gh", directory, true},
		{"symlink loop", loop, true},
		{"gh disappears before config", first + ":" + second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", tc.path)
			token, err := githubTokenForSync(t.Context(), "session", core.DefaultGithubConfig())
			if token != nil || (err != nil) != tc.wantError {
				t.Fatalf("token present=%t, err=%v, want error=%t", token != nil, err, tc.wantError)
			}
		})
	}
	repair()
	t.Setenv("PATH", nested)
	if token, err := githubTokenForSync(t.Context(), "session", core.DefaultGithubConfig()); token != nil || err != nil {
		t.Fatalf("repaired parent without gh: token present=%t, err=%v", token != nil, err)
	}
}

func TestPeriodicGithubDanglingTokenPath(t *testing.T) {
	log := globalLogInIsolatedChild(t, t.Name())
	if log == nil {
		return
	}
	path := filepath.Join(t.TempDir(), "pat")
	if err := os.Symlink("missing", path); err != nil {
		t.Fatal(err)
	}
	checkGithubWithdrawal(t, log, &path, func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	})

	nested, repair := danglingGithubParent(t)
	path = filepath.Join(nested, "pat")
	checkGithubWithdrawal(t, log, &path, repair)
}

func danglingGithubParent(t *testing.T) (string, func()) {
	t.Helper()
	root := t.TempDir()
	current := filepath.Join(root, "current")
	if err := os.Symlink("missing", current); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(current, "nested"), func() {
		if err := os.MkdirAll(filepath.Join(root, "missing", "nested"), 0755); err != nil {
			t.Fatal(err)
		}
	}
}
