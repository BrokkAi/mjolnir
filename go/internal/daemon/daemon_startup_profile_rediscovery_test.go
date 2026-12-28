package daemon

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A refused required startup setting re-probes the session's profile, so the
// next placement stops choosing a profile whose provider withdrew the model.
// The reviewer case is the one a downgrade hit: the failed child's cleanup
// deleted its record before its queue settled the refusal, and the queue's
// remembered profile still names what to re-probe.
func TestRefusedStartupModelConfigurationRediscoversProfileBeforeNextSelection(t *testing.T) {
	t.Run("projected refusal", func(t *testing.T) { testRefusedStartupRediscovery(t, true) })
	t.Run("record deleted before a receipt", func(t *testing.T) { testRefusedStartupRediscovery(t, false) })
}

func testRefusedStartupRediscovery(t *testing.T, projected bool) {
	if !startupPromptTestStore(t) {
		return
	}
	const id, model = "session-1", "gpt-6.2-sol"
	manager := newTestRemoteManager(t, id)
	state := testRuntimeStateWithManager(t, manager)
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateParked)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	relation := runtimeTestSubagent(id, parent.ID)
	relation.ProfileID = "codex5"
	// A projected refusal is read from a stopped worker's receipt; otherwise
	// the worker is still starting when the drain begins to wait.
	sessionState := core.SessionStateError
	if !projected {
		sessionState = core.SessionStateRunning
	}
	session := runtimeTestSession(id, core.DefaultWorkspaceID, sessionState)
	session.LastProfile = "codex5"
	if err := store.SaveSubagentSession(&session, &relation); err != nil {
		t.Fatal(err)
	}
	if err := state.ReloadController(t.Context()); err != nil {
		t.Fatal(err)
	}
	var downgraded atomic.Bool
	probe := func(profile string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			choices := profilecatalog.TestChoices(profile)
			if profile != "codex5" || !downgraded.Load() {
				choices.Models = append(choices.Models, core.SessionConfigChoice{Value: model, Name: model})
			}
			return choices, nil
		}
	}
	catalog := profilecatalog.BuildProfileCatalog(t.Context(), probe, func(profile, _ string) profilecatalog.ProbeRun { return probe(profile) })
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("catalog already installed")
	}
	published := make(chan struct{}, 1)
	catalog.SetPublisher(func() {
		select {
		case published <- struct{}{}:
		default:
		}
	})
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "codex5", Kind: core.HarnessKindCodex}, {ID: "codex6", Kind: core.HarnessKindCodex}})
	catalog.SyncNow(t.Context(), &config)
	candidates := func() []string {
		profiles, err := catalog.ReadyCandidates(model)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, profile := range profiles {
			ids = append(ids, profile.ID)
		}
		slices.Sort(ids)
		return ids
	}
	if got := candidates(); !slices.Equal(got, []string{"codex5", "codex6"}) {
		t.Fatalf("before refusal: candidates for %s = %v", model, got)
	}

	downgraded.Store(true)
	group := core.GeneratedPromptSubagentSpawnID(relation.Kind.StartupRequestKey(relation.RequestKey))
	const commandID = "required-model"
	payload, err := core.SerdeJSON(store.StartupStepConfigure{Key: "model", Value: model})
	if err != nil {
		t.Fatal(err)
	}
	steps, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: id, CommandID: commandID, GroupID: &group, StepJSON: string(payload), Phase: "pending"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var reason string
	drained := make(chan error, 1)
	if projected {
		// The worker has already stopped. Project its rejected SetConfig
		// receipt before draining the seeded child startup queue.
		generation, err := store.ReadProjectionGeneration(id)
		if err != nil {
			t.Fatal(err)
		}
		reason = "this agent does not offer " + model + " as a model"
		mutation := core.MaterializedSessionMutation{ConfigResults: []core.MaterializedConfigResult{{ConfigID: commandID, Value: &reason}}}
		if _, err := store.ApplyProjectionEvent(id, generation, 1, core.RelayEventGenesisDigest, strings.Repeat("2", 64), &mutation); err != nil {
			t.Fatal(err)
		}
		drained <- state.drainStartupStep(ctx, id, "codex5", ctx, &steps[0], &startupRetry{})
	} else {
		// The worker dies without a receipt, and the failed child's cleanup
		// deletes its record while the drain waits for one. The queue's
		// remembered profile (startPersistedStartupDelivery) still names it.
		go func() { drained <- state.drainStartupStep(ctx, id, "codex5", ctx, &steps[0], &startupRetry{}) }()
		for {
			delivery, err := store.LoadStartupDelivery(commandID)
			if err != nil {
				t.Fatal(err)
			}
			if delivery != nil && delivery.Phase == "delivering" {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("the drain never claimed the step")
			case <-time.After(10 * time.Millisecond):
			}
		}
		if err := store.DeleteSession(id); err != nil {
			t.Fatal(err)
		}
		if err := state.ReloadController(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, found := state.SessionRecord(id); found {
			t.Fatal("the deleted record is still loaded")
		}
	}
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	// Deleting the record removes its startup rows too.
	if saved, err := store.LoadStartupDelivery(commandID); projected && (err != nil || saved == nil || saved.Error == nil || !strings.Contains(*saved.Error, reason)) {
		t.Fatalf("expected model refusal, got %+v (%v)", saved, err)
	}

	deadline := time.After(3 * time.Second)
	key := config.Profiles["codex5"].CapabilitiesKey("codex5")
	for {
		got := candidates()
		choices := catalog.Snapshot().Get().Profiles[key].Choices
		if choices.Kind == core.CapabilityStateReady && slices.Equal(got, []string{"codex6"}) && !slices.ContainsFunc(choices.Value.Models, func(choice core.SessionConfigChoice) bool { return choice.Value == model }) {
			return
		}
		select {
		case <-published:
		case <-deadline:
			t.Fatalf("after refusal: candidates for %s = %v, want [codex6]; codex5 default choices = %+v", model, got, choices)
		}
	}
}
