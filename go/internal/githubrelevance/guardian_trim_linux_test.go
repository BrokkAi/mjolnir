package githubrelevance

import (
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ebitengine/purego"
)

// ONNX Runtime frees inference temporaries to glibc, which keeps the pages
// until malloc_trim. The trim must reach glibc through purego and return
// freed memory that sits below a live allocation, where free() cannot.
func TestGuardianNativeMemoryTrimReturnsFreedGlibcHeap(t *testing.T) {
	if mallocTrim() == 0 {
		t.Fatal("glibc malloc_trim is not reachable; the daemon would keep freed inference memory")
	}
	const rtldNoLoad = 0x00004
	lib, err := purego.Dlopen("libc.so.6", purego.RTLD_NOW|rtldNoLoad)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = purego.Dlclose(lib) }()
	symbol := func(name string) uintptr {
		address, err := purego.Dlsym(lib, name)
		if err != nil {
			t.Fatal(err)
		}
		return address
	}
	malloc, free, memset := symbol("malloc"), symbol("free"), symbol("memset")
	// One thread allocates and frees, so every chunk comes from one arena.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// 64 KiB stays below glibc's default 128 KiB mmap threshold, so the
	// chunks come from an arena heap, as ORT's temporaries do.
	const chunk, total = 64 << 10, 256 << 20
	chunks := make([]uintptr, 0, total/chunk)
	// A live 4 KiB pin after each chunk keeps every freed chunk between live
	// allocations, so free() cannot shrink the heap under it even when a pin
	// lands in an older free slot.
	pins := make([]uintptr, 0, total/chunk)
	// Frees the pins, and whatever chunks a failed allocation loop leaves.
	defer func() {
		for _, address := range slices.Concat(chunks, pins) {
			purego.SyscallN(free, address)
		}
	}()
	allocate := func(size uintptr) uintptr {
		address, _, _ := purego.SyscallN(malloc, size)
		if address == 0 {
			t.Fatal("malloc failed")
		}
		return address
	}
	for range total / chunk {
		address := allocate(chunk)
		chunks = append(chunks, address)
		purego.SyscallN(memset, address, 1, chunk)
		pins = append(pins, allocate(4096))
	}
	for _, address := range chunks {
		purego.SyscallN(free, address)
	}
	chunks = nil
	before := anonymousMemory(t)
	trimGuardianNativeMemory()
	after := anonymousMemory(t)
	if returned := before - after; returned < total/2 {
		t.Fatalf("trim returned %d MiB of %d MiB freed (anonymous memory %d -> %d MiB)", returned>>20, total>>20, before>>20, after>>20)
	}
}

// anonymousMemory is resident plus swapped anonymous memory, so proactive
// reclaim that swaps the freed pages out cannot hide what the trim returns.
func anonymousMemory(t *testing.T) int64 {
	t.Helper()
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	resident := false
	for line := range strings.Lines(string(status)) {
		key, value, ok := strings.Cut(line, ":")
		if !ok || (key != "RssAnon" && key != "VmSwap") {
			continue
		}
		kib, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "kB")), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		total += kib << 10
		resident = resident || key == "RssAnon"
	}
	if !resident {
		t.Fatal("RssAnon missing from /proc/self/status")
	}
	return total
}
