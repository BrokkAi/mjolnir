// Port of the inline test module of mj-daemon/src/daemon/terminal_streams.rs.

package daemon

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// startAdoptionDelivery runs sendAdoptionResult on its own goroutine and
// reports when it returns; the Rust tests poll the same future once.
func startAdoptionDelivery(
	output sessionruntime.MpscSender[*ndjsonLineLine],
	cancellation context.Context,
	event client.AdoptionEvent,
	admission *core.UpgradeWork,
	acknowledged *sessionruntime.OneshotSender[struct{}],
) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		sendAdoptionResult(context.Background(), output, cancellation, event, admission, acknowledged)
	}()
	return done
}

func adoptionDeliveryFinished(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// Rust drops the last clone of the encoded bytes after Hyper has written
// them; a Go writer owns a line from the moment it takes it from the stream
// until it asks for the next, so the test releases the line it took where
// Rust drops its clones.
func TestInstalledAcknowledgesAfterTheLastDeliveryBufferReleasesAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := core.NewGate()
		admission, err := gate.EnterUnlessDraining("adoption install")
		if err != nil {
			t.Fatal(err)
		}
		output, rx := sessionruntime.NewMpsc[*ndjsonLineLine](1)
		ack, delivered := sessionruntime.NewOneshot[struct{}]()
		event := client.AdoptionEventInstalled{SessionID: "worker"}
		done := startAdoptionDelivery(output, context.Background(), event, admission, ack)
		synctest.Wait()
		if adoptionDeliveryFinished(done) {
			t.Fatal("the delivery finished before the line was taken")
		}

		encoded, queued, _ := rx.TryRecv()
		if !queued || encoded.err != nil {
			t.Fatalf("the installed line was not queued whole: %v, %v", queued, encoded)
		}
		synctest.Wait()
		if adoptionDeliveryFinished(done) {
			t.Fatal("the delivery finished while the line was still being written")
		}
		if _, pending, _ := delivered.TryRecv(); !pending {
			t.Fatal("the installation was acknowledged while the line was still being written")
		}
		encoded.acknowledged.Drop()

		synctest.Wait()
		if !adoptionDeliveryFinished(done) {
			t.Fatal("the delivery did not finish after the line was released")
		}
		if _, pending, err := delivered.TryRecv(); pending || err != nil {
			t.Fatalf("the installation was not acknowledged: pending %v, %v", pending, err)
		}
		if !gate.TryClose() {
			t.Fatal("the admission was not released")
		}
	})
}

func TestAdoptionDrainReleasesInstalledAdmissionWithoutAReader(t *testing.T) {
	for _, fillQueueFirst := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			gate := core.NewGate()
			admission, err := gate.EnterUnlessDraining("adoption install")
			if err != nil {
				t.Fatal(err)
			}
			token, cancelToken := context.WithCancel(context.Background())
			defer cancelToken()
			control := adoptionCancellation{token: token, cancelToken: cancelToken, processes: new(atomic.Bool)}
			output, rx := sessionruntime.NewMpsc[*ndjsonLineLine](1)
			defer rx.Close()
			if fillQueueFirst {
				if err := output.TrySend(&ndjsonLineLine{bytes: []byte("waiting")}); err != nil {
					t.Fatal(err)
				}
			}
			ack, delivered := sessionruntime.NewOneshot[struct{}]()
			event := client.AdoptionEventInstalled{SessionID: "worker"}
			done := startAdoptionDelivery(output, control.token, event, admission, ack)
			synctest.Wait()
			if adoptionDeliveryFinished(done) {
				t.Fatal("the delivery finished without a reader")
			}
			// The queue holds one line: the filler, or the installed line.
			if err := output.TrySend(&ndjsonLineLine{}); !errors.Is(err, sessionruntime.ErrChannelFull) {
				t.Fatalf("the queue was not full: %v", err)
			}
			if labels := gate.ActiveLabels(); !slices.Equal(labels, []string{"adoption install"}) {
				t.Fatalf("active labels %v", labels)
			}

			gate.BeginDraining()
			control.cancelWhenStopping(context.Background(), gate)
			synctest.Wait()
			// A drain must release installation without a polling reader.
			if !adoptionDeliveryFinished(done) {
				t.Fatal("draining must release installation without a polling reader")
			}
			if _, pending, err := delivered.TryRecv(); pending || err != nil {
				t.Fatalf("the installation was not acknowledged: pending %v, %v", pending, err)
			}
			if !control.processes.Load() {
				t.Fatal("draining did not stop the adoption's processes")
			}
			if err := output.TrySend(&ndjsonLineLine{}); !errors.Is(err, sessionruntime.ErrChannelFull) {
				t.Fatalf("the response body remained unpolled, yet the queue changed: %v", err)
			}
			if !gate.TryClose() {
				t.Fatal("the admission was not released")
			}
		})
	}
}
