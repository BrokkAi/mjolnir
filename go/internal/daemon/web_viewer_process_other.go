//go:build !linux && !darwin

// Port of mj-daemon/src/web_viewer.rs: sysinfo's process table where
// Mjolnir has no reader for it. Every process reads as gone, so a listener
// inspection lists nothing here.

package daemon

func readListenerProcess(uint32) (listenerProcess, bool) { return listenerProcess{}, false }
