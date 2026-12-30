//go:build !windows

package daemon

import (
	"context"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The destination host reports one machine with 16 GiB, of which 80% is usable.
// The Move reserves 8 GiB, so a second 8 GiB launch fits only once the Move's
// reservation ends.
const (
	moveCapacityFingerprint = "destination-machine"
	moveCapacityHost        = 16 << 30
)

var moveCapacitySize = container(4, 8<<30)

// moveCapacityWatch checks that a cross-target Move to a container target
// keeps the one reservation it was admitted with until the Move ends.
type moveCapacityWatch struct {
	t         *testing.T
	ctx       context.Context
	state     *RuntimeState
	sessionID string
	targetID  string
	host      string
	log       func(string) []byte
	first     *containerCapacityReservation
}

// newMoveCapacityWatch makes state follow the store and gives it a capacity feed
// that reports the destination host. A nil watch, for a test without a Move, checks nothing.
func newMoveCapacityWatch(t *testing.T, ctx context.Context, state *RuntimeState, sessionID, targetID, host string, read func(string) []byte) *moveCapacityWatch {
	t.Helper()
	// Admission reads the committed store, which the bare runtime does not follow.
	followActiveTestStore(t, state)
	probes, _ := async.NewWatch(capacityProbeSet{})
	readings, states := async.NewWatch(capacityReadings{})
	refresh, _ := async.NewWatch(uint64(0))
	if !state.capacity.Set(capacityFeed{targets: probes.Subscribe(), states: states, refresh: refresh}) {
		t.Fatal("the capacity feed was already set")
	}
	refreshProbeTargets(state, probes, readings, nil)
	taken := capacityReadings{}
	usage := core.DeploymentCapacityUsage{MemoryTotalBytes: moveCapacityHost, LogicalCores: 8, MachineFingerprint: moveCapacityFingerprint}
	for _, target := range probes.Borrow().targets {
		taken[target.ID] = capacityReadingWith(target, usage)
	}
	readings.SendReplace(taken)
	return &moveCapacityWatch{t: t, ctx: ctx, state: state, sessionID: sessionID, targetID: targetID, host: host, log: read}
}

// competing launches a container as large as the Move's on the destination.
func (w *moveCapacityWatch) competing() (containerAdmission, error) {
	return w.state.admitContainerLaunch(w.ctx, containerLaunch{targetID: w.targetID, allocation: moveCapacitySize})
}

// holds checks that the Move still owns its reservation, unchanged since the
// last check, and that a competing launch is refused beside it.
func (w *moveCapacityWatch) holds() {
	if w == nil {
		return
	}
	w.t.Helper()
	reservation, held := w.state.containerCapacityReservations()[w.sessionID]
	if !held {
		w.t.Fatalf("the Move's capacity reservation was released early: %s", w.log("log"))
	}
	if reservation.placement.MachineFingerprint != moveCapacityFingerprint ||
		reservation.placement.HostID != core.SSHCapacityHostID(w.host) ||
		reservation.leases < 1 || !reflect.DeepEqual(reservation.allocation, moveCapacitySize) {
		w.t.Fatalf("reservation = %+v", reservation)
	}
	if w.first == nil {
		w.first = &reservation
	} else if !w.first.equal(&reservation) {
		w.t.Fatalf("reservation changed from %+v to %+v", *w.first, reservation)
	}
	admission, err := w.competing()
	if err == nil {
		admission.Drop()
		w.t.Fatal("a competing launch fit beside the Move's reservation")
	}
	if refusal, ok := core.RefusalOf(err); !ok {
		w.t.Fatalf("competing launch: %v", err)
	} else if code, coded := refusal.Code(); !coded || code != capacityExceededCode {
		w.t.Fatalf("competing launch refused with %q, want %s: %v", code, capacityExceededCode, err)
	}
}

// released checks, as soon as the Move has returned, that nothing of its
// reservation remains: the host fits the competing launch, which takes the
// create admission lock only if the Move gave it back.
func (w *moveCapacityWatch) released() {
	if w == nil {
		return
	}
	w.t.Helper()
	if w.first == nil {
		w.t.Fatal("the Move never held a capacity reservation")
	}
	if reservation, held := w.state.containerCapacityReservations()[w.sessionID]; held {
		w.t.Fatalf("the finished Move still holds %+v", reservation)
	}
	admission, err := w.competing()
	if err != nil {
		w.t.Fatalf("a launch after the Move was refused: %v", err)
	}
	admission.Drop()
}
