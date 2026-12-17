//go:build unix

package pglocal

import (
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

// Root may use the store of another user, as with sudo, and that user can go on
// with it afterwards.
func TestRootLeavesAnotherUsersServerToThatUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can run as another user")
	}
	account, err := user.Lookup("daemon")
	if err != nil {
		t.Skip("there is no user \"daemon\"")
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := os.Chown(dataDir, uid, uid); err != nil {
		t.Fatal(err)
	}
	server := openForTest(t, dataDir)
	if got := query(t, server, "SELECT 'ready'"); got != "ready" {
		t.Fatalf("got %q", got)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dataDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if status := info.Sys().(*syscall.Stat_t); status.Uid != uint32(uid) {
			t.Errorf("%s belongs to %d", path, status.Uid)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
