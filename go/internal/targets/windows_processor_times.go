package targets

import (
	"errors"
	"math"
)

// SYSTEM_PROCESSOR_PERFORMANCE_INFORMATION, in 100 ns units. KernelTime
// includes idle time. DPC and interrupt time are already part of the totals.
type windowsProcessorPerformance struct {
	IdleTime, KernelTime, UserTime, DpcTime, InterruptTime int64
	InterruptCount                                         uint32
	_                                                      uint32
}

type windowsSystemTimes struct {
	idle, kernel, user int64
	cores              uint64
}

// Sum the counters before taking the percentage so each processor contributes
// equally even when the groups have different sizes.
func (s *windowsSystemTimes) addGroup(processors []windowsProcessorPerformance) error {
	for _, p := range processors {
		if p.IdleTime < 0 || p.KernelTime < 0 || p.UserTime < 0 ||
			p.IdleTime > math.MaxInt64-s.idle || p.KernelTime > math.MaxInt64-s.kernel || p.UserTime > math.MaxInt64-s.user {
			return errors.New("invalid Windows processor times")
		}
		s.idle += p.IdleTime
		s.kernel += p.KernelTime
		s.user += p.UserTime
	}
	s.cores += uint64(len(processors))
	return nil
}

func windowsCPUPercent(first, second windowsSystemTimes) (uint8, error) {
	if second.cores != first.cores || second.kernel < first.kernel || second.user < first.user || second.idle < first.idle {
		return 0, errors.New("Windows processor samples are not comparable")
	}
	// Each nonnegative delta fits in int64, so their sum fits in uint64.
	total := uint64(second.kernel-first.kernel) + uint64(second.user-first.user)
	idle := uint64(second.idle - first.idle)
	if idle >= total {
		return 0, nil
	}
	return uint8(float64(float64(total-idle)/float64(total)*100) + 0.5), nil
}
