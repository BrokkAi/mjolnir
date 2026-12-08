// Rust drops an `IdleWorkspaceLease` on every path that does not hand it on:
// the drop disconnects the lease, which cancels the worker's barrier, and
// gives up its worker permit. The Go lease has no destructor, so a holder
// outside this package that gives up the lease calls Drop. (A lease that was
// released needs no Drop.)

package controller

// Drop is Rust's `Drop` for `IdleWorkspaceLease`. Dropping a lease already
// released or dropped is harmless.
func (i *IdleWorkspaceLease) Drop() {
	dropIdleWorkspaceLease(i)
}
