package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func seedService(t *testing.T) (*continuationService, *sessionruntime.RemoteSessionManagerChannels) {
	t.Helper()
	record := runtimeTestSession("one", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	remote := continuationRemote(t)
	tx, _ := sessionruntime.CoalescedUpdateChannel()
	return &continuationService{
		environment: continuationEnvironment(remote), tx: tx, gate: core.NewGate(), ctx: t.Context(),
		admissionDeferred: map[string]*string{},
		pending:           map[string]*pending{},
		latest:            map[string]client.ManagedSessionView{},
		retryAfter:        map[string]quotaRetry{},
		jobs:              async.NewJoinSet[continuationJob](),
		seedJobs:          async.NewJoinSet[seedResult](),
		seedAfter:         map[string]time.Time{},
		seedInFlight:      map[string]uint64{},
		seedRefused:       map[string]seedFrontier{},
		assessed:          map[string]uint64{},
		rechecks:          map[string]struct{}{},
		actionRecheck:     map[string]time.Time{},
	}, remote
}

func seedUpdate(t *testing.T, image bool) sessionruntime.SessionManagerUpdate {
	t.Helper()
	view := continuationTestView("one", false)
	view.Snapshot.Operational.Mut().RelayProtocolVersion = new(uint32(core.Protocol))
	view.Snapshot.Operational.Mut().AssessmentContext = nil
	m := &view.Snapshot.Materialized
	m.Transcript[0].LatestContentEventOrdinal = nil
	m.AppliedEventOrdinal, m.AppliedEventDigest = 3, strings.Repeat("b", 64)
	if image {
		m.AppliedEventOrdinal, m.AppliedEventDigest = 2, strings.Repeat("a", 64)
		m.Transcript[0].StableID = "user:image"
		m.Transcript[0].Body = core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"image","data":"not-text"}`)}}
	}
	if err := store.SaveMaterializedSession(m); err != nil {
		t.Fatal(err)
	}
	return sessionruntime.SessionManagerUpdate{SessionID: "one", View: view}
}

func joinSeed(t *testing.T, s *continuationService) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result, ok := s.seedJobs.JoinNext(ctx)
	if !ok {
		t.Fatal("expected a completed seed")
	}
	s.handleSeedResult(result)
}

func answerSeed(t *testing.T, s *continuationService, remote *sessionruntime.RemoteSessionManagerChannels, req sessionruntime.RemoteSessionRequest, failure *client.SubmitFailure) {
	t.Helper()
	submit := continuationSubmit(t, req, "authorization seed")
	if _, ok := submit.Command.(core.RelayCommandSeedAssessmentContext); !ok {
		t.Fatalf("command = %T", submit.Command)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 4, Failure: failure})
	if failure == nil {
		req, _ = continuationRequest(t, remote, 3*time.Second)
		sync, ok := req.(sessionruntime.RemoteSessionRequestSync)
		if !ok {
			t.Fatalf("sync = %T", req)
		}
		sync.Reply.Send(nil)
	}
	joinSeed(t, s)
}

func TestARefusedAuthorizationSeedWaitsForTheTranscriptToMove(t *testing.T) {
	if !isolatedTestStore(t, continuationTestsModule) {
		return
	}
	s, remote := seedService(t)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(old) })
	checkWarnings := func(n int) {
		t.Helper()
		if strings.Count(logs.String(), `level=WARN msg="Jev authorization seed`) != n {
			t.Fatalf("want %d seed warnings, got %s", n, &logs)
		}
	}
	update := seedUpdate(t, true)
	s.handleUpdate(update)
	joinSeed(t, s)
	checkWarnings(1)
	if req, ok := continuationRequest(t, remote, time.Millisecond); ok {
		t.Fatalf("unexpected request %T", req)
	}
	if !strings.Contains(logs.String(), "non-text context") {
		t.Fatal(logs.String())
	}
	s.seedAfter["one"] = time.Time{}
	s.handleUpdate(update)
	s.handleTick()
	if !s.seedJobs.IsEmpty() {
		joinSeed(t, s)
		t.Fatalf("retried a refused seed on an unchanged transcript: %s", &logs)
	}
	checkWarnings(1)

	answer := func(failure *client.SubmitFailure) {
		t.Helper()
		if s.seedJobs.Len() != 1 {
			t.Fatal("expected one seed job")
		}
		req, _ := continuationRequest(t, remote, 3*time.Second)
		if req == nil {
			joinSeed(t, s)
			t.Fatal(logs.String())
		}
		answerSeed(t, s, remote, req, failure)
	}
	s.seedAfter["one"] = time.Now().Add(time.Hour)
	update = seedUpdate(t, false)
	if err := remote.Publisher.Publish(t.Context(), "one", update.View); err != nil {
		t.Fatal(err)
	}
	s.handleUpdate(update)
	if !s.seedJobs.IsEmpty() {
		t.Fatal("transcript change bypassed seed backoff")
	}
	s.seedAfter["one"] = time.Time{}
	s.handleUpdate(update)
	answer(nil)
	checkWarnings(1)

	s.seedAfter["one"] = time.Time{}
	s.handleUpdate(update)
	answer(&client.SubmitFailure{Message: "lost connection"})
	checkWarnings(2)
	if strings.Count(logs.String(), "seed unavailable") != 1 {
		t.Fatal(logs.String())
	}
	s.handleUpdate(update)
	if !s.seedJobs.IsEmpty() {
		t.Fatal("retried before transient backoff expired")
	}
	s.seedAfter["one"] = time.Time{}
	s.handleUpdate(update)
	answer(nil)
	checkWarnings(2)
}

func TestSeedRefusalSurvivesReconnectButExpiresWithAssessmentOrSession(t *testing.T) {
	if !isolatedTestStore(t, continuationTestsModule) {
		return
	}
	s, _ := seedService(t)
	update := seedUpdate(t, true)
	refuse := func() {
		t.Helper()
		s.handleUpdate(update)
		joinSeed(t, s)
		if _, found := s.seedRefused["one"]; !found {
			t.Fatal("expected a recorded refusal")
		}
	}
	assessed := update
	snapshot := *update.View.Snapshot
	snapshot.Operational.Mut().AssessmentContext = &core.ContextHistory{}
	assessed.View.Snapshot = &snapshot

	// The assessment arrives before the service consumes the refusal.
	s.handleUpdate(update)
	s.handleUpdate(assessed)
	joinSeed(t, s)
	if _, found := s.seedRefused["one"]; found {
		t.Fatal("recorded a stale refusal")
	}

	s.seedAfter["one"] = time.Time{}
	refuse()
	s.handleUpdate(assessed)
	s.seedAfter["one"] = time.Time{}
	refuse()

	live := s.environment.live
	s.environment.live = func() liveSessions { return continuationLiveSessions() }
	s.handleTick()
	if _, found := s.seedRefused["one"]; found {
		t.Fatal("retained refusal for departed session")
	}
	s.environment.live = live
	refuse()

	update.View.ConnectionGeneration++
	s.seedAfter["one"] = time.Time{}
	s.handleUpdate(update)
	if !s.seedJobs.IsEmpty() {
		t.Fatal("reconnect retried the same refused transcript")
	}
}

func TestSeedBackoffExpiringDuringSubmitDoesNotStartAnotherSeed(t *testing.T) {
	if !isolatedTestStore(t, continuationTestsModule) {
		return
	}
	s, remote := seedService(t)
	update := seedUpdate(t, false)
	if err := remote.Publisher.Publish(t.Context(), "one", update.View); err != nil {
		t.Fatal(err)
	}
	s.handleUpdate(update)
	req, ok := continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("expected seed submission")
	}
	s.seedAfter["one"] = time.Time{}
	s.handleUpdate(update)
	s.handleTick()
	if got := s.seedJobs.Len(); got != 1 {
		t.Fatalf("got %d jobs while awaiting Submit, want one", got)
	}
	answerSeed(t, s, remote, req, nil)
	if len(s.seedInFlight) != 0 {
		t.Fatalf("completed seed still in flight: %v", s.seedInFlight)
	}
}
