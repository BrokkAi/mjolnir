//go:build !windows

package workerstaging

import "errors"

func stageLocalWindowsWorker(string, string, string, string, string, []string, bool) error {
	return errors.New("local Windows worker unavailable")
}
func promoteLocalWindowsWorker(string, string) error {
	return errors.New("local Windows worker unavailable")
}
