//go:build darwin

package worker

import "syscall"

func keepS3StatCtimeNs(stat *syscall.Stat_t) (int64, bool) { return stat.Ctimespec.Nano(), true }
