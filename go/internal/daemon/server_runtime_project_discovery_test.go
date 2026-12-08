package daemon

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func TestProjectDiscoveryCancelsWorkAndKeepsUpgradeAdmissionUntilItExits(t *testing.T) {
	for _, stop := range []string{"disconnect", "shutdown", "abort"} {
		t.Run(stop, func(t *testing.T) {
			gate := core.NewGate()
			termination, terminate := context.WithCancel(context.Background())
			defer terminate()
			slots := controller.NewSemaphore(1)
			slot, ok := slots.TryAcquire()
			if !ok {
				t.Fatal("the semaphore has a free permit")
			}
			disconnect, disconnected := sessionruntime.NewOneshot[struct{}]()
			// The receiver resolves when the sender is dropped.
			disconnectedSignal := make(chan struct{})
			go func() {
				_, _ = disconnected.Recv(context.Background())
				close(disconnectedSignal)
			}()
			started := make(chan struct{})
			cancelledSignal := make(chan struct{})
			release := make(chan struct{})
			// The job is the task the request runs on: aborting it drops the
			// discovery future, as ending the context here does.
			jobContext, abort := context.WithCancel(context.Background())
			defer abort()
			jobDone := make(chan error, 1)
			go func() {
				discoveryContext, dropDiscovery := context.WithCancel(context.Background())
				defer dropDiscovery()
				discovery := make(chan error, 1)
				go func() {
					_, err := discoverWith(
						discoveryContext,
						slot,
						core.ProjectDiscoveryRequestGithub{Query: ""},
						gate,
						func(_ core.ProjectDiscoveryRequest, cancelled *atomic.Bool) (core.ProjectDiscovery, error) {
							close(started)
							deadline := time.Now().Add(3 * time.Second)
							for !cancelled.Load() {
								if !time.Now().Before(deadline) {
									t.Error("work was not cancelled")
									break
								}
								time.Sleep(time.Millisecond)
							}
							close(cancelledSignal)
							select {
							case <-release:
							case <-time.After(3 * time.Second):
								t.Error("the work was not released")
							}
							return core.ProjectDiscovery{}, discoveryFailure("cancelled")
						},
					)
					discovery <- err
				}()
				select {
				case <-discovery:
					t.Error("discovery completed before cancellation")
					jobDone <- nil
				case <-disconnectedSignal:
					jobDone <- nil
				case <-termination.Done():
					jobDone <- nil
				case <-jobContext.Done():
					jobDone <- jobContext.Err()
				}
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("the discovery work did not start")
			}
			if labels := gate.ActiveLabels(); !slices.Equal(labels, []string{"project discovery"}) {
				t.Fatalf("active labels = %v", labels)
			}
			if gate.TryClose() {
				t.Fatal("the gate closed while discovery holds admission")
			}
			switch stop {
			case "disconnect":
				disconnect.Drop()
			case "shutdown":
				terminate()
			case "abort":
				abort()
			}
			select {
			case <-cancelledSignal:
			case <-time.After(3 * time.Second):
				t.Fatal("the work was not cancelled")
			}
			if gate.TryClose() {
				t.Fatalf("%s released upgrade ownership before blocking work exited", stop)
			}
			if got := slots.AvailablePermits(); got != 0 {
				t.Fatalf("available permits = %d, want 0", got)
			}
			close(release)
			select {
			case err := <-jobDone:
				if stop == "abort" {
					if err == nil {
						t.Fatal("an aborted job reports its cancellation")
					}
				} else if err != nil {
					t.Fatalf("job = %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the job did not finish")
			}
			deadline := time.Now().Add(3 * time.Second)
			for !gate.TryClose() || slots.AvailablePermits() == 0 {
				if !time.Now().Before(deadline) {
					t.Fatal("the gate or the slot was not released")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestProjectDiscoveryDoesNotStartAbandonedOrUpgradeRejectedRequests(t *testing.T) {
	for _, closed := range []bool{false, true} {
		gate := core.NewGate()
		slot, ok := controller.NewSemaphore(1).TryAcquire()
		if !ok {
			t.Fatal("the semaphore has a free permit")
		}
		if !closed {
			if !gate.TryClose() {
				t.Fatal("an idle gate closes")
			}
		}
		// A future dropped before its first poll is a context that has ended.
		ctx, drop := context.WithCancel(context.Background())
		if closed {
			drop()
		}
		_, err := discoverWith(
			ctx,
			slot,
			core.ProjectDiscoveryRequestGithub{Query: ""},
			gate,
			func(core.ProjectDiscoveryRequest, *atomic.Bool) (core.ProjectDiscovery, error) {
				panic("request must not start")
			},
		)
		if closed {
			if labels := gate.ActiveLabels(); len(labels) != 0 {
				t.Fatalf("active labels = %v", labels)
			}
		} else {
			if err == nil || !strings.Contains(err.Error(), "upgrade") {
				t.Fatalf("err = %v, want one naming the upgrade", err)
			}
		}
		drop()
	}
}
