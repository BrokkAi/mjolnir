// Port of mj-github-relevance/src/onnx_runtime.rs.

// Shared verified asset and ONNX Runtime preparation for Guardian.

package githubrelevance

import "time"

// FailureKind is why a preparation failed.
type FailureKind string

const (
	FailureKindDownload     FailureKind = "Download"
	FailureKindVerification FailureKind = "Verification"
	FailureKindLoad         FailureKind = "Load"
	// FailureKindWindowsRuntimeMissing is cfg(windows) in Rust.
	FailureKindWindowsRuntimeMissing FailureKind = "WindowsRuntimeMissing"
)

// RuntimeNotice is a diagnostic the runtime preparation reports; Guardian
// logs it.
//
//sumtype:decl
type RuntimeNotice interface {
	isRuntimeNotice()
}

type RuntimeNoticePlatformUnsupported struct{}

type RuntimeNoticeWindowsRuntimeMissing struct {
	Missing []string
}

type RuntimeNoticeCudaLibrariesMissing struct {
	Missing []string
}

func (RuntimeNoticePlatformUnsupported) isRuntimeNotice()   {}
func (RuntimeNoticeWindowsRuntimeMissing) isRuntimeNotice() {}
func (RuntimeNoticeCudaLibrariesMissing) isRuntimeNotice()  {}

// Notice receives the runtime preparation's notices on background work.
type Notice = func(RuntimeNotice)

// preparationFailure keeps structured diagnostics for a failed preparation.
type preparationFailure struct {
	kind       FailureKind
	cause      string
	retryAfter *time.Duration
	// notice is announced when the failure is recorded; nil for none.
	notice RuntimeNotice
}

// preparationFailureError is PreparationFailure::error.
func preparationFailureError(kind FailureKind, err error, retryAfter *time.Duration) error {
	return &preparationFailure{kind: kind, cause: err.Error(), retryAfter: retryAfter}
}

func (f *preparationFailure) Error() string {
	return f.cause
}
