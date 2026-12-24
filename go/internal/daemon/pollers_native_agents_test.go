// Port of the inline test module `tests` of
// mj-daemon/src/pollers/native_agents.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func nativeAgentTestView(child string, generation, ordinal uint64) core.NativeAgentView {
	agent := core.NativeAgent{
		OwnerSessionID: "owner",
		SessionID:      child,
		Name:           child,
		Task:           "Inspect",
		State:          core.NativeAgentStateRunning,
	}
	projection := core.MaterializedSessionEmpty(agent.ViewID())
	projection.AppliedEventOrdinal = ordinal
	projection.AppliedEventDigest = fmt.Sprintf("digest-%d", ordinal)
	return core.NativeAgentView{
		GenerationOrdinal: generation,
		Agent:             agent,
		Projection:        projection,
	}
}

// update is `NativeAgentLoader::update` (test only): the summaries keyed by
// their view ids.
func (n *nativeAgentLoader) update(summaries ...core.NativeAgentSummary) {
	var snapshot core.SnapshotMap[string, core.NativeAgentSummary]
	for _, summary := range summaries {
		agent := summary.Agent
		snapshot.Insert(agent.ViewID(), summary)
	}
	n.UpdateSnapshot(snapshot)
}

func nativeAgentSummaryOf(view core.NativeAgentView) core.NativeAgentSummary {
	return core.NativeAgentSummaryOf(&view)
}

func answerWith(view core.NativeAgentView) func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error) {
	return func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error) { return view, nil }
}

func nextWithin(t *testing.T, loader *nativeAgentLoader, load func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	loader.nextWith(ctx, load)
	if ctx.Err() != nil {
		t.Fatal("the loader did not settle a read")
	}
}

func TestUnchangedViewsAreCachedAndChangedOrReplayedViewsReload(t *testing.T) {
	loader := &nativeAgentLoader{}
	original := nativeAgentTestView("child", 1, 2)
	loader.update(nativeAgentSummaryOf(original))
	nextWithin(t, loader, answerWith(original))
	if got := loader.viewList(); len(got) != 1 || !deepEqualValues(&got[0], &original) {
		t.Fatalf("views = %v", got)
	}
	loader.update(nativeAgentSummaryOf(original))
	if loader.HasWork() {
		t.Fatal("an unchanged summary scheduled a read")
	}

	changed := nativeAgentTestView("child", 1, 3)
	loader.update(nativeAgentSummaryOf(changed))
	nextWithin(t, loader, answerWith(changed))
	if got := loader.viewList(); len(got) != 1 || !deepEqualValues(&got[0], &changed) {
		t.Fatalf("views = %v", got)
	}

	replayed := nativeAgentTestView("child", 4, 5)
	loader.update(nativeAgentSummaryOf(replayed))
	if got := loader.viewList(); len(got) != 0 {
		t.Fatalf("a replay kept the old generation's view: %v", got)
	}
	nextWithin(t, loader, answerWith(replayed))
	if got := loader.viewList(); len(got) != 1 || !deepEqualValues(&got[0], &replayed) {
		t.Fatalf("views = %v", got)
	}
	loader.update()
	if got := loader.viewList(); len(got) != 0 {
		t.Fatalf("a removed child kept its view: %v", got)
	}
	if loader.HasWork() {
		t.Fatal("a removed child left work")
	}
}

func TestFailedReadsKeepLastGoodViewAndRecoverWithoutHidingTheErrorEarly(t *testing.T) {
	loader := &nativeAgentLoader{}
	original := nativeAgentTestView("child", 1, 2)
	loader.update(nativeAgentSummaryOf(original))
	nextWithin(t, loader, answerWith(original))
	changed := nativeAgentTestView("child", 1, 3)
	loader.update(nativeAgentSummaryOf(changed))
	nextWithin(t, loader, func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error) {
		return core.NativeAgentView{}, errors.New("read failed")
	})
	if got := loader.viewList(); len(got) != 1 || !deepEqualValues(&got[0], &original) {
		t.Fatalf("a failed read replaced the last good view: %v", got)
	}
	if message, failed := loader.Error(); !failed || !strings.Contains(message, "read failed") {
		t.Fatalf("error = %q %v", message, failed)
	}
	if loader.HasWork() {
		t.Fatal("a failed read was retried before the next poll")
	}
	loader.update(nativeAgentSummaryOf(changed))
	if _, failed := loader.Error(); !failed {
		t.Fatal("the error was hidden before the retry")
	}
	nextWithin(t, loader, answerWith(changed))
	if message, failed := loader.Error(); failed {
		t.Fatalf("error = %q", message)
	}
	if got := loader.viewList(); len(got) != 1 || !deepEqualValues(&got[0], &changed) {
		t.Fatalf("views = %v", got)
	}
}

func TestSlowReadsAreBoundedAndCannotResurrectRemovedChildren(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		loader := &nativeAgentLoader{}
		var summaries []core.NativeAgentSummary
		for id := 0; id < 6; id++ {
			summaries = append(summaries, nativeAgentSummaryOf(nativeAgentTestView(fmt.Sprint(id), 1, 2)))
		}
		loader.update(summaries...)
		var started atomic.Int64
		release := make(chan struct{}, 16)
		defer close(release)
		load := func(_ context.Context, summary core.NativeAgentSummary) (core.NativeAgentView, error) {
			started.Add(1)
			<-release
			return nativeAgentTestView(summary.Agent.SessionID, 1, 2), nil
		}
		// Cancelling the wait does not cancel or duplicate its owned readers.
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		loader.nextWith(ctx, load)
		cancel()
		if ctx.Err() == nil {
			t.Fatal("the wait ended before its deadline")
		}
		if got := started.Load(); got != 4 {
			t.Fatalf("started = %d", got)
		}
		loader.update()
		for range 4 {
			release <- struct{}{}
		}
		for loader.HasWork() {
			nextWithin(t, loader, load)
		}
		if got := loader.viewList(); len(got) != 0 {
			t.Fatalf("a removed child was resurrected: %v", got)
		}
		if got := started.Load(); got != 4 {
			t.Fatalf("started = %d", got)
		}
	})
}

func TestASlowChildDoesNotDelayAReadySibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		loader := &nativeAgentLoader{}
		defer loader.Close()
		loader.update(
			nativeAgentSummaryOf(nativeAgentTestView("slow", 1, 2)),
			nativeAgentSummaryOf(nativeAgentTestView("ready", 1, 2)),
		)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		loader.nextWith(ctx, func(taskCtx context.Context, summary core.NativeAgentSummary) (core.NativeAgentView, error) {
			if summary.Agent.SessionID == "slow" {
				<-taskCtx.Done()
				return core.NativeAgentView{}, taskCtx.Err()
			}
			return nativeAgentTestView(summary.Agent.SessionID, 1, 2), nil
		})
		if ctx.Err() != nil {
			t.Fatal("a slow child delayed its ready sibling")
		}
		if got := loader.viewList(); len(got) != 1 || got[0].Agent.SessionID != "ready" {
			t.Fatalf("views = %v", got)
		}
	})
}

func TestReadPanicsAreReportedAndRetryable(t *testing.T) {
	loader := &nativeAgentLoader{}
	original := nativeAgentTestView("child", 1, 2)
	loader.update(nativeAgentSummaryOf(original))
	nextWithin(t, loader, func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error) {
		panic("reader panic")
	})
	if message, failed := loader.Error(); !failed || !strings.Contains(message, "reader panic") {
		t.Fatalf("error = %q %v", message, failed)
	}
	if loader.HasWork() {
		t.Fatal("a panicked read was retried before the next poll")
	}
	loader.update(nativeAgentSummaryOf(original))
	nextWithin(t, loader, answerWith(nativeAgentTestView("child", 1, 2)))
	if message, failed := loader.Error(); failed {
		t.Fatalf("error = %q", message)
	}
}

func TestLaggingProjectionRetriesButPersistentMismatchIsReported(t *testing.T) {
	expected := nativeAgentSummaryOf(nativeAgentTestView("child", 1, 3))
	reads := 0
	result, err := convergeNativeProjection(context.Background(), &expected, func(context.Context) (core.NativeAgentView, bool, error) {
		reads++
		ordinal := uint64(3)
		if reads == 1 {
			ordinal = 2
		}
		return nativeAgentTestView("child", 1, ordinal), true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Projection.AppliedEventOrdinal != 3 {
		t.Fatalf("ordinal = %d", result.Projection.AppliedEventOrdinal)
	}
	if reads != 2 {
		t.Fatalf("reads = %d", reads)
	}
	_, err = convergeNativeProjection(context.Background(), &expected, func(context.Context) (core.NativeAgentView, bool, error) {
		return nativeAgentTestView("child", 1, 2), true, nil
	})
	if err == nil || !strings.Contains(err.Error(), "did not converge") {
		t.Fatalf("error = %v", err)
	}
	newer, err := convergeNativeProjection(context.Background(), &expected, func(context.Context) (core.NativeAgentView, bool, error) {
		return nativeAgentTestView("child", 1, 4), true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if newer.Projection.AppliedEventOrdinal != 4 {
		t.Fatalf("ordinal = %d", newer.Projection.AppliedEventOrdinal)
	}
}

func TestReplayDuringAnInflightReadDiscardsTheOldGeneration(t *testing.T) {
	loader := &nativeAgentLoader{}
	loader.update(nativeAgentSummaryOf(nativeAgentTestView("child", 1, 2)))
	release := make(chan struct{}, 1)
	load := func(context.Context, core.NativeAgentSummary) (core.NativeAgentView, error) {
		<-release
		return nativeAgentTestView("child", 1, 2), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	loader.nextWith(ctx, load)
	cancel()
	if ctx.Err() == nil {
		t.Fatal("the read finished before it was released")
	}
	loader.update(nativeAgentSummaryOf(nativeAgentTestView("child", 4, 5)))
	release <- struct{}{}
	nextWithin(t, loader, load)
	if got := loader.viewList(); len(got) != 0 {
		t.Fatalf("a replay kept the old generation's view: %v", got)
	}
	nextWithin(t, loader, answerWith(nativeAgentTestView("child", 4, 5)))
	if got := loader.viewList(); len(got) != 1 || got[0].GenerationOrdinal != 4 {
		t.Fatalf("views = %v", got)
	}
}
