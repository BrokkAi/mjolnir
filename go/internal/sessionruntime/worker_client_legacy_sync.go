package sessionruntime

import "context"

// Old workers send nothing during preparation. A matching hello and
// subsequent Status replies establish worker liveness, though they cannot
// distinguish a stuck Git process from a slow one. Never send another
// request on the bulk connection while its response is outstanding.
type legacySyncObserver struct {
	control *RelayClient
	cancel  context.CancelFunc
	result  chan error
}

// Only one observation runs at a time. Receiving its result transfers
// ownership of control back to the exchange.
func (o *legacySyncObserver) start(ctx context.Context, dial func(context.Context) (*RelayClient, error)) {
	// Dial owns the handshake deadline after SSH acquisition. Status
	// already uses the relay observation deadline.
	probe, cancel := context.WithCancel(ctx)
	o.cancel = cancel
	result := make(chan error, 1)
	o.result = result
	go func() {
		var err error
		if o.control == nil {
			o.control, err = dial(probe)
		} else {
			_, err = o.control.Status(probe)
		}
		if err == nil {
			err = probe.Err()
		}
		cancel()
		result <- err
	}()
}

func (o *legacySyncObserver) close() {
	if o.result != nil {
		o.cancel()
		<-o.result //nolint:errcheck // Join before closing control. The bulk call already has its result.
	}
	if o.control != nil {
		o.control.Close()
	}
}
