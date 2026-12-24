package core

import (
	"log/slog"
	"sync"
)

// FailureLog reports each distinct failure of one operation once until the
// operation succeeds. A dead host can alternate between two errors, such as
// SSH's own timeout and the probe's, so the last error alone is not enough.
//
// A nil FailureLog reports every failure: its caller does not retry.
type FailureLog struct {
	mu       sync.Mutex
	reported map[string]struct{}
}

// Level is WARN for a failure not yet reported, and DEBUG for a repeat.
func (l *FailureLog) Level(text string) slog.Level {
	if l == nil {
		return slog.LevelWarn
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, known := l.reported[text]; known {
		return slog.LevelDebug
	}
	if l.reported == nil {
		l.reported = map[string]struct{}{}
	}
	l.reported[text] = struct{}{}
	return slog.LevelWarn
}

// Succeeded forgets the reported failures, and says whether there were any.
func (l *FailureLog) Succeeded() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	failed := l.reported != nil
	l.reported = nil
	return failed
}
