package cli

import (
	"errors"
	"strings"
	"testing"
)

func TestFinalCleanupOverlapsAndManagerErrorDoesNotCancelSaves(t *testing.T) {
	savesStarted := make(chan struct{})
	managerStarted := make(chan struct{})
	releaseSaves := make(chan struct{})
	releaseManager := make(chan struct{})
	type result struct {
		saves   timed[error]
		manager timed[error]
	}
	done := make(chan result, 1)
	go func() {
		s, m := overlapFinalCleanup(func() error { close(savesStarted); <-releaseSaves; return nil }, func() error { close(managerStarted); <-releaseManager; return errors.New("manager shutdown failed") })
		done <- result{s, m}
	}()
	<-savesStarted
	<-managerStarted
	close(releaseManager)
	select {
	case <-done:
		t.Fatal("cleanup completed before saves released")
	default:
	}
	close(releaseSaves)
	got := <-done
	if got.saves.output != nil {
		t.Errorf("saves: %v", got.saves.output)
	}
	if got.manager.output == nil || !strings.Contains(got.manager.output.Error(), "manager shutdown failed") {
		t.Errorf("manager: %v", got.manager.output)
	}
	if got.saves.startedAt.After(got.manager.finishedAt) || got.manager.startedAt.After(got.saves.finishedAt) {
		t.Error("cleanup did not overlap")
	}
}
