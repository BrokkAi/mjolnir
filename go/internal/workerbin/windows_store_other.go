//go:build !windows

package workerbin

import "errors"

func windowsWorkerStore(workerCommandWindowsStore) error {
	return errors.New("Windows worker store operation on a non-Windows host")
}
