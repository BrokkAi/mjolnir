// Part of the port of mj-worker/src/worker_runtime/harness_launch.rs: the
// `target_vendor = "apple"` arm of default_temp_directory. purego calls
// libSystem's confstr without cgo.

package worker

import (
	"unsafe"

	"github.com/ebitengine/purego"
)

// csDarwinUserTempDir is _CS_DARWIN_USER_TEMP_DIR from <unistd.h>.
const csDarwinUserTempDir = 65537

// appleUserTempDirectory is the per-user temporary directory macOS reports
// through confstr, when it reports one.
func appleUserTempDirectory() (string, bool) {
	library, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return "", false
	}
	var confstr func(name int32, buffer unsafe.Pointer, length uintptr) uintptr
	purego.RegisterLibFunc(&confstr, library, "confstr")
	// A null buffer with length zero asks for the required size.
	length := confstr(csDarwinUserTempDir, nil, 0)
	if length == 0 {
		return "", false
	}
	bytes := make([]byte, length)
	// The buffer is writable for exactly length bytes.
	written := confstr(csDarwinUserTempDir, unsafe.Pointer(&bytes[0]), length)
	if written < 1 || written > length {
		return "", false
	}
	return string(bytes[:written-1]), true
}
