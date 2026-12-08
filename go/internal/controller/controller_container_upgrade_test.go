// Go-only: container_upgrade.rs has no tests of its own. This covers the one
// piece the port had to build differently: `while_upgrade_active`, whose
// `tokio::select!` against a sleep becomes a goroutine and a ticker.

package controller

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWhileUpgradeActiveCancelsAndAwaitsTheWaitWhenHandoffInterruptsIt(t *testing.T) {
	var interrupted atomic.Bool
	executor := &ctlTestExecutor{cancelled: interrupted.Load}
	observed := make(chan struct{})
	proceed := make(chan struct{})
	returned := make(chan error, 1)
	go func() {
		_, err := whileUpgradeActive(context.Background(), core.CommandExecutor(executor), func(ctx context.Context) (int, error) {
			interrupted.Store(true)
			<-ctx.Done()
			close(observed)
			<-proceed
			return 0, ctx.Err()
		})
		returned <- err
	}()
	<-observed
	// A wait that keeps running after its cancellation must not outlive the
	// call: the call returns only once the wait has.
	for range 100 {
		runtime.Gosched()
		select {
		case err := <-returned:
			t.Fatalf("whileUpgradeActive returned %v before its wait had finished", err)
		default:
		}
	}
	close(proceed)
	err := <-returned
	if err == nil || err.Error() != "container upgrade interrupted; retained intent will recover" {
		t.Fatalf("interrupted wait returned %v", err)
	}
}

func TestWhileUpgradeActiveKeepsTheResultOfAWaitThatFinishedFirst(t *testing.T) {
	executor := &ctlTestExecutor{}
	value, err := whileUpgradeActive(context.Background(), core.CommandExecutor(executor), func(ctx context.Context) (string, error) {
		return "ready", nil
	})
	if err != nil || value != "ready" {
		t.Fatalf("whileUpgradeActive = %q, %v", value, err)
	}
}
