//go:build unix && !linux && !darwin

package worker

import "syscall"

func keepS3StatCtimeNs(_ *syscall.Stat_t) (int64, bool) { return 0, false }
