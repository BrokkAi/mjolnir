//go:build unix

package sessionruntime

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

const smReconnectProxyLockEnv = "MJ_TEST_PROXY_LOCK"

func smFlockRetry(fd int, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// smHoldReconnectProxyLock acquires a shared flock on the test's lock file so
// the parent test can wait until every stand-in relay subprocess has exited.
// The kernel releases the lock as soon as the process terminates, even after
// SIGKILL or when a container PID 1 leaves the child as an unreaped zombie.
func smHoldReconnectProxyLock(t *testing.T) func() {
	t.Helper()
	lockPath := os.Getenv(smReconnectProxyLockEnv)
	if lockPath == "" {
		return func() {}
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := smFlockRetry(int(file.Fd()), syscall.LOCK_SH); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	return func() {
		_ = file.Close()
	}
}

func smTrackReconnectProxies(t *testing.T, target *sessiontypes.RelaySessionTarget) func() {
	t.Helper()
	lockPath := filepath.Join(t.TempDir(), "proxies.lock")
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	target.Spec.Env[smReconnectProxyLockEnv] = lockPath
	return func() {
		waitFile, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
		if err != nil {
			t.Errorf("open reconnect proxy lock: %v", err)
			return
		}
		defer waitFile.Close()
		smEventually(t, 30*time.Second, "relay proxies exited", func() bool {
			err := smFlockRetry(int(waitFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				return true
			}
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				return false
			}
			t.Fatalf("acquire reconnect proxy lock: %v", err)
			return false
		})
	}
}
