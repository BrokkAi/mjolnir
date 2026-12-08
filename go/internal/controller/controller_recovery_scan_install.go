// Go-only companion to controller/recovery_scan.rs: Rust drops an
// `AdoptionInstall` to give up what it holds, and Go releases it by name.

package controller

// Release gives up the foreground admission and the upgrade hold an adoption's
// installation carries, in the order Rust drops the fields. It does nothing
// for a nil install and when called again.
func (a *AdoptionInstall) Release() {
	if a == nil {
		return
	}
	a.session.Release()
	a.handoff.Release()
}
