// Port of the tests in mj-core/src/jev.rs.

package core

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

func TestLatestJevHTTPResponseControlsRateLimitObservation(t *testing.T) {
	check := func(want RateLimitKind, limited bool) {
		t.Helper()
		got, ok := CurrentRateLimit()
		if ok != limited || got != want {
			t.Fatalf("current rate limit = %q, %v; want %q, %v", got, ok, want, limited)
		}
	}
	ObserveResponse(http.StatusTooManyRequests, nil, []byte(`{"error":"rate_limited"}`))
	check(RateLimitKindSharedProxy, true)
	ObserveResponse(http.StatusTooManyRequests, nil, nil)
	check(RateLimitKindFastino, true)
	ObserveResponse(http.StatusServiceUnavailable, nil, nil)
	check(RateLimitKindFastino, true)
	epoch := "Thu, 01 Jan 1970 00:00:00 GMT"
	ObserveResponse(http.StatusTooManyRequests, &epoch, nil)
	check("", false)
	ObserveResponse(http.StatusTooManyRequests, nil, nil)
	ObserveResponse(http.StatusNoContent, nil, nil)
	check("", false)
}

// jevBarrierMessage holds the writer until release is closed, after telling
// the test it has entered.
type jevBarrierMessage struct {
	entered chan<- struct{}
	release <-chan struct{}
}

func (jevBarrierMessage) isJevMessage() {}
func (m jevBarrierMessage) serve() {
	close(m.entered)
	<-m.release
}

// jevObservedMessage closes done once the writer has handled every message
// queued before it.
type jevObservedMessage struct{ done chan<- struct{} }

func (jevObservedMessage) isJevMessage() {}
func (m jevObservedMessage) serve()      { close(m.done) }

func jevTestDecision(status string) JevDecision {
	return JevDecision{
		Version:     1,
		ID:          "same",
		SessionID:   "s",
		Kind:        "assessment",
		StartedAtMs: 0,
		UpdatedAtMs: 0,
		Status:      status,
		Owner:       jevOwner(),
	}
}

func TestReopenAndDropBeforeDrainKeepsQueuedRecord(t *testing.T) {
	dir := t.TempDir()
	old, err := DecisionLogOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	old.handle.writer.send(jevBarrierMessage{entered: entered, release: release})
	<-entered
	// Rust drops the log here, which queues its drain while the writer is
	// blocked; Close queues the same flush, and waits for it.
	closed := make(chan struct{}, 2)
	go func() { old.Close(); closed <- struct{}{} }()

	reopened, err := DecisionLogOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := jevTestDecision("consumed")
	reopened.append(&record)
	reopened.handle.writer.send(jevObservedMessage{done: done})
	go func() { reopened.Close(); closed <- struct{}{} }() // Queue the drain after the record.
	close(release)
	<-done
	<-closed
	<-closed
	id := "same"
	page, err := JevRead(dir, "s", &id)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Decisions) == 0 || page.Decisions[0].Status != "consumed" {
		t.Fatalf("decisions = %+v", page.Decisions)
	}
}

func TestReopeningWhileWriterDrainsPreservesRecordOrder(t *testing.T) {
	dir := t.TempDir()
	old, err := DecisionLogOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	oldWriter := old.handle.writer
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	oldWriter.send(jevBarrierMessage{entered: entered, release: release})
	<-entered
	record := jevTestDecision("scheduled")
	old.append(&record)
	oldWriter.send(jevObservedMessage{done: done})
	closed := make(chan struct{}, 2)
	go func() { old.Close(); closed <- struct{}{} }()
	reopened, err := DecisionLogOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	sameWriter := reopened.handle.writer == oldWriter
	record.Status = "consumed"
	reopened.append(&record)
	id := "same"
	if !sameWriter {
		// Flush the second writer before the first may append its old record.
		page, err := JevRead(dir, "s", &id)
		if err != nil {
			t.Fatal(err)
		}
		if page.Decisions[0].Status != "consumed" {
			t.Fatalf("status = %q", page.Decisions[0].Status)
		}
	}
	close(release)
	<-done
	go func() { reopened.Close(); closed <- struct{}{} }()
	<-closed
	<-closed
	page, err := JevRead(dir, "s", &id)
	if err != nil {
		t.Fatal(err)
	}
	if page.Decisions[0].Status != "consumed" {
		t.Fatalf("status = %q", page.Decisions[0].Status)
	}
}

func TestExactInputAndFinalActionAreCorrelatedWithoutExposingInputsInLists(t *testing.T) {
	dir := t.TempDir()
	log, err := DecisionLogOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	attempt := log.Start("s", "activity", "Who needs to act?", "Current conversation and live facts")
	defer attempt.Release()
	input := `{"text":"résumé 🛠","tools_in_flight":["shell"],"omitted":true}`
	answer := "Finished"
	attempt.Update(&answer, json.RawMessage(`{"request":`+input+`}`))
	attempt.Finish("stale", "New output arrived; mj kept the runtime status.")
	list, err := JevRead(dir, "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Decisions) != 1 {
		t.Fatalf("decisions = %d", len(list.Decisions))
	}
	if list.Decisions[0].Technical != nil {
		t.Fatalf("list exposes technical %s", list.Decisions[0].Technical)
	}
	id := attempt.ID()
	detail, err := JevRead(dir, "s", &id)
	if err != nil {
		t.Fatal(err)
	}
	technical, err := jsonvalue.Parse(detail.Decisions[0].Technical)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := technical.(jsonvalue.Object).Get("request")
	want, _ := jsonvalue.Parse([]byte(input))
	if !jsonvalue.Equal(request, want) {
		t.Fatalf("request = %v", request)
	}
	if detail.Decisions[0].Status != "stale" {
		t.Fatalf("status = %q", detail.Decisions[0].Status)
	}
	other, err := JevRead(dir, "other", nil)
	if err != nil || len(other.Decisions) != 0 {
		t.Fatalf("other = %+v, %v", other, err)
	}
}

func TestCancellationRotationRestartAndPartialWritesAreHonest(t *testing.T) {
	dir := t.TempDir()
	log, err := DecisionLogOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	attempt := log.Start("s", "continuation", "Work left?", "Earlier instructions")
	id := attempt.ID()
	// Rust drops the last owner here.
	attempt.Release()
	page, err := JevRead(dir, "s", &id)
	if err != nil {
		t.Fatal(err)
	}
	record := page.Decisions[0]
	if record.Status != "cancelled" {
		t.Fatalf("status = %q", record.Status)
	}
	// Each record occupies its own segment with this deliberately small limit.
	for i := 0; i < 8; i++ {
		record.ID = strconv.Itoa(i)
		if err := jevAppend(dir, &record, 1); err != nil {
			t.Fatal(err)
		}
	}
	page, err = jevReadFiles(dir, "s", nil)
	if err != nil || len(page.Decisions) != 4 {
		t.Fatalf("decisions = %d, %v", len(page.Decisions), err)
	}
	page, err = jevReadFiles(dir, "s", &id)
	if err != nil || len(page.Decisions) != 0 {
		t.Fatalf("decisions = %d, %v", len(page.Decisions), err)
	}
	record.Status = "pending"
	record.Owner = "previous-process"
	if err := jevAppend(dir, &record, jevSegmentBytes); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(jevSegment(dir, 0), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("{broken")); err != nil {
		t.Fatal(err)
	}
	file.Close()
	page, err = jevReadFiles(dir, "s", &record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if page.Decisions[0].Status != "interrupted" {
		t.Fatalf("status = %q", page.Decisions[0].Status)
	}
	if len(page.Warnings) != 1 {
		t.Fatalf("warnings = %q", page.Warnings)
	}
}
