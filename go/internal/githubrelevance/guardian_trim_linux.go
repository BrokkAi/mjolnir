package githubrelevance

import (
	"log/slog"
	"sync"
	"time"

	"github.com/ebitengine/purego"
)

// mallocTrim is glibc's malloc_trim, or 0 where glibc is not loaded (musl).
// libc stays loaded for the life of the process, so the handle is never
// closed.
var mallocTrim = sync.OnceValue(func() uintptr {
	// RTLD_NOLOAD from glibc's bits/dlfcn.h: do not load glibc on musl.
	const rtldNoLoad = 0x00004
	lib, err := purego.Dlopen("libc.so.6", purego.RTLD_NOW|rtldNoLoad)
	if err != nil {
		slog.Debug("Wolf native memory trim unavailable", "target", "mj_guardian", "error", err.Error())
		return 0
	}
	trim, err := purego.Dlsym(lib, "malloc_trim")
	if err != nil {
		_ = purego.Dlclose(lib)
		slog.Debug("Wolf native memory trim unavailable", "target", "mj_guardian", "error", err.Error())
		return 0
	}
	return trim
})

// trimGuardianNativeMemory returns the native memory glibc keeps after ONNX
// Runtime frees it. With ORT's CPU arena off, model loading and every
// inference free their temporaries to glibc, which keeps them in its arenas
// until malloc_trim.
func trimGuardianNativeMemory() {
	trim := mallocTrim()
	if trim == 0 {
		return
	}
	started := time.Now()
	result, _, _ := purego.SyscallN(trim, 0)
	slog.Debug("Wolf native memory trimmed", "target", "mj_guardian", "elapsed_ms", time.Since(started).Milliseconds(), "result", result)
}
