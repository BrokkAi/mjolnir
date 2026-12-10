package core

import "context"

// processGroupActivity has no process-group counters to read on Windows,
// which runs no live-sync worker; output bytes alone count there.
func processGroupActivity(context.Context, int) map[int]uint64 { return nil }
