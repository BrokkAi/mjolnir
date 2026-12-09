// The notice-router test helpers of mj-cli/src/daemon.rs, which Rust declares
// `#[cfg(test)]` at the top of the module, outside its Linux and macOS test
// module, because the tests of api_client.rs use them on every platform.

package cli

import "sync"

// noticeTestLock serializes the tests that touch the process-wide notice
// router (Rust's NOTICE_TEST_LOCK).
var noticeTestLock sync.Mutex

// captureNoticeStderr collects what the router would write to stderr.
func captureNoticeStderr() {
	terminalNotices.mu.Lock()
	defer terminalNotices.mu.Unlock()
	captured := []string{}
	terminalNotices.stderr = &captured
}

// takeNoticeStderr is what the router would have written to stderr since
// captureNoticeStderr, and stops collecting it.
func takeNoticeStderr() []string {
	terminalNotices.mu.Lock()
	defer terminalNotices.mu.Unlock()
	taken := *terminalNotices.stderr
	terminalNotices.stderr = nil
	return taken
}
