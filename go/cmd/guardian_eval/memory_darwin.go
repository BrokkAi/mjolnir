//go:build darwin

package main

import (
	"fmt"
	"github.com/ebitengine/purego"
	"os"
)

func hostMemory() (string, uint64, error) {
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return "", 0, err
	}
	defer purego.Dlclose(lib) //nolint:errcheck // release library handle
	var proc func(int32, int32, *[512]byte) int32
	purego.RegisterLibFunc(&proc, lib, "proc_pid_rusage")
	var info [512]byte
	if proc(int32(os.Getpid()), 4, &info) != 0 {
		return "", 0, fmt.Errorf("proc_pid_rusage failed")
	}
	// ri_phys_footprint follows UUID and seven uint64 fields in rusage_info_v4.
	var value uint64
	for i := range 8 {
		value |= uint64(info[72+i]) << (8 * i)
	}
	return "host_phys_footprint_added_at_load_mib", value, nil
}
