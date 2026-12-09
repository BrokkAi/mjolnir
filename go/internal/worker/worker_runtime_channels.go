// Part of the port of mj-worker/src/worker_runtime/unix.rs: the bounded
// tokio mpsc channels it creates between the relay and the ACP runtime, the
// ACP command channel and the runtime event channel. They live outside the
// Unix build because the ACP runtime sends runtime events on every platform.

package worker

import (
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// channelPair is both ends of one async.Mpsc for the code that creates the
// channel and hands the ends out: the embedded sender is the sending end and
// rx the receiving end, which has one owner.
type channelPair[T any] struct {
	async.MpscSender[T]
	rx *async.MpscReceiver[T]
}

func newChannelPair[T any](capacity int, onDrop func(T)) *channelPair[T] {
	tx, rx := async.NewMpscWithDrop(capacity, onDrop)
	return &channelPair[T]{MpscSender: tx, rx: rx}
}

// runtimeEventQueue is the runtime event channel (Rust: mpsc::channel of
// RuntimeEvent with capacity acpEventChannelCapacity). The ACP runtime, its
// terminals and the user shells send on it; the relay coordinator receives
// from rx.
type runtimeEventQueue = channelPair[core.RuntimeEvent]

func newRuntimeEventQueue(capacity int) *runtimeEventQueue {
	return newChannelPair[core.RuntimeEvent](capacity, nil)
}
