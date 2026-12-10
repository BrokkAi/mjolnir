// Port of the `atomic_suspend_stand_in_case` tests of
// mj-daemon/src/daemon/tests.rs (22761-22865, dmn-t). The helper and the
// suspend hooks are in daemon_tests_atomic_suspend_test.go.
// `suspend_error_owner_refuses_live_monitor` and `suspend_dead_error_owner`
// belong to the suspend-recovery tests.

package daemon

import "testing"

func TestSuspendRefusesReservationSpoiledBeforeIntent(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "spoiled")
}

// Hard-won: #1765: a sealed borrower relay must not be reserved again during recovery.
func TestSuspendSealedBorrowerCloseRecovery(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "borrow-sealed")
}

// Hard-won: #1765: Closing rejects startup work before teardown.
func TestCloseRejectsStartupPromptAfterClosing(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "closing")
}

// Hard-won: #1765: startup work admitted after preflight must prevent suspend.
func TestCloseRefusesStartupPromptArrivingAfterPreflight(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "startup")
}

// Hard-won: #1765: mail arriving after preflight must refuse the atomic Closing intent.
func TestCloseRefusesMailArrivingBeforeIntent(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "late-mail")
}

// Hard-won: #1765: mail admitted during reservation must prevent suspend.
func TestCloseRefusesMailArrivingAfterBarrier(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "mail")
}

// Hard-won: #1765: untracked refusal must not stop the worker or leak the barrier.
func TestCloseRefusesUntrackedWithHeldBarrier(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "untracked")
}

// Hard-won: #1765: an Error borrower with a live monitor must not be interrupted.
func TestCloseRefusesErrorBorrowerLiveMonitor(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "borrow-monitor")
}

// Hard-won: #1765: a live monitor must survive a refused suspend.
func TestCloseRefusesLiveMonitorWithoutDisconnecting(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "monitor")
}

// Hard-won: #1765: interrupt consent does not discard untracked files.
func TestCloseInterruptStillRequiresUntrackedConsent(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "interrupt")
}

// Hard-won: #1765: shown unreadable consent refuses before Closing or worker stop.
func TestSuspendUnreadableShownConsentRefusesBeforeStop(t *testing.T) {
	atomicSuspendStandInCase(t, "unreadable")
}

// Rust: close_child_keeps_permanent_fence_after_suspension_acceptance. The Go name is
// shorter: the stand-in's control socket lives under a directory named after the
// test, and a unix socket path is limited to 108 bytes.
func TestCloseChildKeepsPermanentFenceAfterAcceptance(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "child-closing")
}

func TestLegacyManagedSuspendConfirmsIdleAfterPreflight(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "legacy-confirm")
}
