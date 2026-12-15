//go:build linux

package worker

import "syscall"

func keepS3StatCtimeNs(stat *syscall.Stat_t) (int64, bool) { return stat.Ctim.Nano(), true }
