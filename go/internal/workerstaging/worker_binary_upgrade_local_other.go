//go:build !windows

package workerstaging

import (
	"errors"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func installLocalWindowsWorkerAt(core.CommandExecutor, string, string, string, string, string, []string, bool) error {
	return errors.New("local Windows worker unavailable")
}
func promoteLocalWindowsWorker(string, string) error {
	return errors.New("local Windows worker unavailable")
}

func localWindowsFileDigest(string, core.CommandExecutor) (string, error) {
	return "", errors.New("local Windows worker unavailable")
}

func removeLocalWindowsWorkerPin(string) error {
	return errors.New("local Windows worker unavailable")
}
