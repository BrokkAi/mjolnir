//go:build !windows

package workerstaging

import "errors"

// publishAndLinkLocalWindowsWorker is unreachable off Windows: only a
// Windows controller has local Windows sessions (the locator's HostOS).
func publishAndLinkLocalWindowsWorker(string, string, string, string) error {
	return errors.New("a local Windows worker store exists only on a Windows controller")
}
