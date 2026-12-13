package sessionruntime

import (
	"errors"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestTargetVersionsSkipUnpublishedValues(t *testing.T) {
	watch := async.NewWatchCell([]core.CredentialSyncTarget{{SessionID: "one"}})
	initial, version, _ := watch.Read()
	c := coordinatorLoop{targets: watch, seenTargets: initial, seenTargetsVersion: version}
	if c.targetsChanged() {
		t.Fatal("initial value changed")
	}
	ready, stop := watch.Subscribe()
	defer stop()
	watch.SendReplace([]core.CredentialSyncTarget{{SessionID: "two"}})
	select {
	case <-ready:
	default:
		t.Fatal("publication did not wake subscriber")
	}
	if !c.targetsChanged() || c.seenTargets[0].SessionID != "two" {
		t.Fatal("missed publication")
	}
	if c.targetsChanged() {
		t.Fatal("repeated comparison without publication")
	}
	watch.SendReplace([]core.CredentialSyncTarget{{SessionID: "two"}})
	if c.targetsChanged() {
		t.Fatal("equal publication treated as a change")
	}
}

func TestBackgroundLiveSyncRetryAndFinalBypass(t *testing.T) {
	trigger := "refs_changed"
	a := &sessionActor{}
	complete := func(err error) {
		tx, rx := async.NewOneshot[async.Result[*FinalSyncReceipt]]()
		tx.Send(async.Result[*FinalSyncReceipt]{Err: err})
		a.liveResult = rx
		a.handleMemoryDone(nil)
	}
	complete(errors.New("failed"))
	if a.livePending != nil || a.liveSyncReady(time.Now()) || a.liveFailures != 1 {
		t.Fatal("failure should set backoff without fabricating a pending trigger")
	}
	first := a.liveRetryAt
	a.dropConnection()
	if a.liveFailures != 1 || !a.liveRetryAt.Equal(first) {
		t.Fatal("reconnecting must not reset live sync backoff")
	}
	a.livePending = &trigger
	complete(errors.New("failed again"))
	if a.livePending == nil || a.liveFailures != 2 || !a.liveRetryAt.After(first) {
		t.Fatal("backoff did not increase while keeping pending trigger")
	}
	a.finalPending = []pendingFinalSync{{}}
	if !a.liveSyncReady(time.Now()) {
		t.Fatal("final sync blocked by backoff")
	}
	a.finalPending = nil
	finalReply, _ := async.NewOneshot[async.Result[FinalSyncReceipt]]()
	a.finalActive = finalReply
	a.finalCoversLive = true
	a.finalCoveredPending = a.livePending
	complete(errors.New("final failed"))
	if a.livePending != &trigger {
		t.Fatal("failed final sync dropped pending background trigger")
	}
	finalReply, _ = async.NewOneshot[async.Result[FinalSyncReceipt]]()
	a.finalActive = finalReply
	a.finalCoversLive = true
	a.finalCoveredPending = a.livePending
	complete(nil)
	if a.livePending != nil || a.liveFailures != 0 || !a.liveSyncReady(time.Now()) {
		t.Fatal("successful full final sync did not clear pending background trigger and backoff")
	}
}
