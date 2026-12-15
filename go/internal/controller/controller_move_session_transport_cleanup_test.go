package controller

import (
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDirectCleanupOverlapsGrantReleaseAndJoins(t *testing.T) {
	store := NewInMemoryGrantStore()
	client := newFakeEc2Client()
	manager := NewEc2GrantManager(&store, client, "daemon-a", ec2FastConfig())
	key := Ec2GrantKeySSH("sg-1", "10.0.0.5/32")
	ec2MustAcquire(t, &manager, ec2TestTarget(key), "op-1")

	releaseStarted := make(chan struct{})
	unblock := make(chan struct{})
	var unblockOnce sync.Once
	client.state.With(func(state *fakeEc2State) {
		state.onDescribe = func() {
			close(releaseStarted)
			<-unblock
		}
	})
	commands := make(chan string, 2)
	executor := &transportTestExecutor{run: func(command *core.CommandSpec) (core.CommandOutput, error) {
		commands <- command.Purpose
		return core.CommandOutput{}, nil
	}}
	source, destination, _ := midfailFixture(t.TempDir())
	guard := directTransferCleanup[*transportTestExecutor, *InMemoryGrantStore, *fakeEc2Client]{
		executor: executor, operationID: "op-1", ec2Grants: &manager, ec2Key: &key,
		initiatorHost: source, receiverHost: destination,
		authorizedKeyInstalled: true, stageFiles: []string{"key", "known_hosts"},
	}
	done := make(chan struct{})
	go func() { guard.Drop(); close(done) }()
	t.Cleanup(func() {
		unblockOnce.Do(func() { close(unblock) })
		<-done
	})
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	wait(releaseStarted, "grant release")
	for _, want := range []string{"remove temporary Move authorized_keys entry", "remove temporary Move SSH key and known_hosts"} {
		select {
		case got := <-commands:
			if got != want {
				t.Fatalf("cleanup command = %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s while grant release was blocked", want)
		}
	}
	select {
	case <-done:
		t.Fatal("cleanup returned before grant release finished")
	default:
	}
	unblockOnce.Do(func() { close(unblock) })
	wait(done, "cleanup completion")
	if got := client.revokeCalls(); got != 1 {
		t.Fatalf("revoke calls = %d, want 1", got)
	}
}
