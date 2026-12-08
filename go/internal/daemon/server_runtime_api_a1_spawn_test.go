// Tests of the quota reservation `executeSpawn` holds while it registers a
// child. Rust releases the placement when the reservation's slot drops, which
// every early return and every unwinding does; Go has no destructor, so these
// pin that each exit path of `executeSpawn` gives the placement back and that
// the success path keeps it.

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// reservingExports is `recordingExports` over one telemetry store that outlives
// each call, so a test reads the placement a spawn reserved from the store the
// spawn drew on, and with a registration the test supplies. The fixture's own
// store is new on every call, which hides what a spawn leaves in flight.
type reservingExports struct {
	*recordingExports
	telemetry *accounts.QuotaTelemetryStore
	register  func(context.Context, sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error)
}

func (e *reservingExports) QuotaTelemetryStore() *accounts.QuotaTelemetryStore {
	return e.telemetry
}

func (e *reservingExports) SpawnSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	return e.register(ctx, request)
}

// heldPlacements is how many placements the store counts against its
// profiles: the ones in flight and the ones committed to a session.
func heldPlacements(telemetry *accounts.QuotaTelemetryStore) int {
	held := 0
	for _, placements := range telemetry.Snapshot().RecentPlacements {
		held += len(placements)
	}
	return held
}

// spawnReservationBackend is the selection fixture with the registration the
// test gives it. `register` runs after the spawn has drawn and reserved its
// profile, so it sees the placement in flight.
func spawnReservationBackend(t *testing.T, register func(ctx context.Context, telemetry *accounts.QuotaTelemetryStore, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error)) (*ApiBackend, *accounts.QuotaTelemetryStore) {
	t.Helper()
	backend, exports := selectionBackend(t, sameModels)
	telemetry := accounts.NewQuotaTelemetryStore()
	backend.exports = &reservingExports{
		recordingExports: exports,
		telemetry:        telemetry,
		register: func(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
			if got := heldPlacements(telemetry); got != 1 {
				t.Errorf("%d placements were held while the child registered, want the one the spawn reserved", got)
			}
			return register(ctx, telemetry, request)
		},
	}
	return backend, telemetry
}

func spawnArguments(t *testing.T, mutate func(*core.SubagentToolActionSpawn)) (core.SubagentToolRequest, core.SubagentToolActionSpawn) {
	t.Helper()
	request := spawnWith()
	action, ok := request.Action.(core.SubagentToolActionSpawn)
	if !ok {
		t.Fatalf("the spawn request holds %T", request.Action)
	}
	if mutate != nil {
		mutate(&action)
	}
	request.Action = action
	return request, action
}

// A child that fails to register is not placed anywhere, so the placement the
// spawn reserved for it goes back. A context that ends during registration is
// one such failure.
func TestASpawnWhoseChildFailsToRegisterReleasesItsQuotaReservation(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	backend, telemetry := spawnReservationBackend(t, func(ctx context.Context, _ *accounts.QuotaTelemetryStore, _ sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
		cancel()
		return core.SubagentRecord{}, ctx.Err()
	})
	request, action := spawnArguments(t, nil)

	_, err := backend.executeSpawn(ctx, "parent-1", &request, nil, &action)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the spawn ended with %v, want the registration's cancellation", err)
	}
	if got := heldPlacements(telemetry); got != 0 {
		t.Errorf("%d placements are still held after the spawn failed", got)
	}
}

// A panic while the child registers unwinds through `executeSpawn`, which
// gives the placement back as Rust's drop does at an unwinding.
func TestASpawnWhoseRegistrationPanicsReleasesItsQuotaReservation(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, telemetry := spawnReservationBackend(t, func(context.Context, *accounts.QuotaTelemetryStore, sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
		panic("registration blew up")
	})
	request, action := spawnArguments(t, nil)

	func() {
		defer func() {
			if recovered := recover(); recovered != "registration blew up" {
				t.Errorf("the spawn unwound with %v, want the registration's panic", recovered)
			}
		}()
		_, _ = backend.executeSpawn(t.Context(), "parent-1", &request, nil, &action)
	}()

	if got := heldPlacements(telemetry); got != 0 {
		t.Errorf("%d placements are still held after the spawn unwound", got)
	}
}

// The handoff is built after the profile is drawn, so a source range that
// cannot be read refuses the spawn with the placement still in flight.
func TestASpawnWhoseHandoffCannotBeBuiltReleasesItsQuotaReservation(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, telemetry := spawnReservationBackend(t, func(context.Context, *accounts.QuotaTelemetryStore, sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
		t.Error("the child registered although its handoff could not be built")
		return core.SubagentRecord{}, errors.New("unexpected registration")
	})
	request, action := spawnArguments(t, func(action *core.SubagentToolActionSpawn) {
		action.Files = []core.FileSourceRanges{{File: "../outside.txt", Ranges: []core.LineRange{{Start: 1, End: 1}}}}
	})

	_, err := backend.executeSpawn(t.Context(), "parent-1", &request, nil, &action)

	if err == nil || !strings.Contains(err.Error(), "must be relative and must not contain '..'") {
		t.Fatalf("the spawn ended with %v, want the refusal of the source path", err)
	}
	if got := heldPlacements(telemetry); got != 0 {
		t.Errorf("%d placements are still held after the spawn was refused", got)
	}
}

// The child that registers takes the placement over: it stays counted against
// its profile after the spawn returns, and nothing the spawn does on the way
// out takes it back.
func TestASpawnThatRegistersItsChildKeepsItsQuotaReservation(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, telemetry := spawnReservationBackend(t, func(_ context.Context, _ *accounts.QuotaTelemetryStore, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
		return core.SubagentRecord{
			Kind:            core.SubagentKindWorker,
			ChildSessionID:  "child-1",
			ParentSessionID: request.ParentSessionID,
			TaskName:        request.TaskName,
			ProfileID:       request.ProfileID,
			Model:           request.Model,
			Effort:          request.Effort,
		}, nil
	})
	request, action := spawnArguments(t, nil)

	if _, err := backend.executeSpawn(t.Context(), "parent-1", &request, nil, &action); err != nil {
		t.Fatal(err)
	}

	if got := heldPlacements(telemetry); got != 1 {
		t.Errorf("%d placements are held after the child registered, want the child's one", got)
	}
}
