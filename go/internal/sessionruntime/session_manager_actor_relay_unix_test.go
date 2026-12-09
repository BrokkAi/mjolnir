//go:build unix

package sessionruntime

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

func smTrackReconnectProxies(t *testing.T, target *sessiontypes.RelaySessionTarget) func() {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "proxies")
	target.Spec.Env["MJ_TEST_PROXY_PIDS"] = pidFile
	target.Spec.Args[1] = `printf '%s\n' "$$" >> "$MJ_TEST_PROXY_PIDS"; ` + target.Spec.Args[1]
	return func() {
		smEventually(t, 30*time.Second, "relay proxies exited", func() bool {
			data, err := os.ReadFile(pidFile)
			if err != nil {
				return os.IsNotExist(err)
			}
			for _, line := range strings.Fields(string(data)) {
				pid, err := strconv.Atoi(line)
				if err != nil {
					return false
				}
				process, err := os.FindProcess(pid)
				if err != nil {
					return false
				}
				err = process.Signal(syscall.Signal(0))
				_ = process.Release()
				if !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
					return false
				}
			}
			return true
		})
	}
}
