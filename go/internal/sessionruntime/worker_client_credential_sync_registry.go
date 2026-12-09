// Port of the sharing of `Arc<std::sync::Mutex<RejectedLogins>>` in
// mj-controller/src/worker_client/credential_sync.rs.

package sessionruntime

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Lock takes the registry's lock and returns the guarded logins, as Rust's
// `Mutex::lock` does. The daemon shares one registry between its policy, its
// backend and the credential sync coordinator, which sessionruntime cannot
// share as an `async.Mutex` (the controller package imports this one).
// The caller must Unlock.
func (d *DeliveryRegistry) Lock() *core.RejectedLogins {
	d.Mu.Lock()
	return &d.Logins
}

// Unlock releases the lock taken by Lock.
func (d *DeliveryRegistry) Unlock() { d.Mu.Unlock() }
