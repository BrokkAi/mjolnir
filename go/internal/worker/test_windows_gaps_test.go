package worker

import (
	"runtime"
	"testing"
)

// The features a Windows worker lacks today, each with the issue that adds
// it. A test of one of them skips with its reason on Windows, so the
// Windows lane names the test and the issue; elsewhere it runs.
const (
	windowsLacksInPlaceReload      = "#1794: a Windows worker does not reload its harness in place or switch its profile"
	windowsLacksClientTerminals    = "#1797: a Windows worker runs no ACP client terminals; they need Unix process groups (terminal_windows.go)"
	windowsLacksCheckpointAndMove  = "#1795: a Windows worker does not checkpoint, suspend or move live"
	windowsLacksReviewGate         = "#1796: a Windows worker has no pre-push review gate or review capture"
	windowsLacksGhRules            = "#1796: a Windows worker stages no gh rules into a harness profile"
	windowsHasNoBashLoginShell     = "the test drives /bin/bash -l with a .bash_profile; a Windows session's shells are PowerShell and cmd.exe, which the launchers serve (worker_launchers_test.go)"
	windowsShellFakeReordersPath   = "the fake git is a sh script, and the MSYS shell puts Git's own bin ahead of it on PATH, so the real git is found first and nothing recurses (TestGitLauncherStopsWhenTheGitOnPathRunsItAgain covers the launcher)"
	windowsLacksOwnerOnlyModes     = "#1788: Windows has no owner-only file modes; an owner-only ACL is #1788"
	windowsPosixIntegrationFixture = "the fixture uses a POSIX fake bridge or Unix-domain socket; native Windows integrations use real harnesses and local streams"
	windowsLacksHarnessResolution  = "#1792: a Windows worker runs the harness command it finds on PATH; it probes no built-in bridge's version and selects no Node or image runtime (prepareWindowsLaunch)"
	windowsLacksToolCaches         = "a Windows worker links no shared build-tool caches (supportsToolCache): their launchers are POSIX scripts"
	windowsLacksNativeDsh          = "#1825: a Windows worker does not launch DSH"
	windowsLacksNativeAntigravity  = "#1825: a Windows worker does not launch Antigravity, and Windows does not remove the open database files this test removes under it"
	windowsKeepsOpenFiles          = "Windows does not remove a file another handle holds open, so a root cannot be removed under a live relay"
)

// testHasOwnerOnlyModes reports whether files here have POSIX modes, so a
// test asserts an owner-only mode only where one exists (Windows: #1788).
func testHasOwnerOnlyModes() bool { return runtime.GOOS != "windows" }

// skipOnWindows skips t on Windows for reason, one of the gaps above.
func skipOnWindows(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}
