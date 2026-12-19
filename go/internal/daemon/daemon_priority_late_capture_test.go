package daemon

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestPriorityCaptureDoesNotResurrectAfterLateWork(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("capture-race", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	initial := core.NewStateState()
	initial.Sessions.Insert(record.ID, record)
	initial.EnvironmentOwners.Insert(record.ID, record.ID)
	state := testRuntimeStateHolding(t, initial)
	saved, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	state.activity.publish(saved)
	state.ownerField.Lock()
	held := true
	defer func() {
		if held {
			state.ownerField.Unlock()
		}
	}()
	finished := make(chan error, 1)
	go func() { _, err := state.captureRuntime(); finished <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		stacks := strings.Split(string(buf[:n]), "\n\n")
		blocked := false
		for _, stack := range stacks {
			if strings.Contains(stack, "withOwner2") && strings.Contains(stack, "captureRuntime") && strings.Contains(stack, "sync.Mutex.Lock") {
				blocked = true
				break
			}
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("capture did not reach owner lock")
		}
		runtime.Gosched()
	}
	if _, err := state.editActivity(nil, func(s *store.ActivityState) error {
		if s.DismissedReplies == nil {
			s.DismissedReplies = map[string]map[string]struct{}{}
		}
		s.DismissedReplies[record.ID] = map[string]struct{}{"r": {}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{SessionID: record.ID, State: store.WorkCompleteStateOpen, EpisodeID: "ep", ReplyID: "r"}}}); err != nil {
		t.Fatal(err)
	}
	state.ownerField.Unlock()
	held = false
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	history := state.feed.Lock()
	_, visible := history.full.ActivityWork[record.ID]
	state.feed.Unlock()
	if visible {
		t.Fatal("capture sampled pre-dismissal Activity but post-dismissal work, resurrecting the reply")
	}
}
