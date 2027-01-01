package client

import "testing"

func TestQuitBlockerKeepsOnlyItsOwnSessionLabel(t *testing.T) {
	tracker, _ := NewCriticalOperationTracker()
	guard := tracker.WithSession("Parser", " · 1234abcd").Begin("saving Parser · 1234abcd")
	other := tracker.Begin("updating settings")
	if labels, title, suffix := tracker.BlockersWithSession(); len(labels) != 2 || title != "" || suffix != "" {
		t.Fatalf("multiple blockers have a session: %v %q %q", labels, title, suffix)
	}
	other.Release()
	if labels, title, suffix := tracker.BlockersWithSession(); len(labels) != 1 || title != "Parser" || suffix != " · 1234abcd" {
		t.Fatalf("single blocker lost its session: %v %q %q", labels, title, suffix)
	}
	guard.Release()
	plain := tracker.Begin("saving settings")
	defer plain.Release()
	if _, title, suffix := tracker.BlockersWithSession(); title != "" || suffix != "" {
		t.Fatalf("session leaked to unrelated operation: %q %q", title, suffix)
	}
}
