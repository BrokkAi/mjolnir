package githubrelevance

import (
	"log/slog"
	"time"

	"github.com/ebitengine/purego"
)

func trimGuardianNativeMemory() {
	// RTLD_NOLOAD from glibc's bits/dlfcn.h: do not load glibc on musl.
	const rtldNoLoad = 0x00004
	lib, err := purego.Dlopen("libc.so.6", purego.RTLD_NOW|rtldNoLoad)
	if err != nil {
		slog.Debug("Wolf native memory trim unavailable", "target", "mj_guardian", "error", err.Error())
		return
	}
	defer func() { _ = purego.Dlclose(lib) }()
	trim, err := purego.Dlsym(lib, "malloc_trim")
	if err != nil {
		slog.Debug("Wolf native memory trim unavailable", "target", "mj_guardian", "error", err.Error())
		return
	}
	started := time.Now()
	result, _, _ := purego.SyscallN(trim, 0)
	slog.Debug("Wolf native memory trimmed", "target", "mj_guardian", "elapsed_ms", time.Since(started).Milliseconds(), "result", result)
}
